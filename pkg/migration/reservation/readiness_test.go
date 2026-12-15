// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vmapi "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

const targetPath = "/orgs/default/projects/project/vpcs/vpc/subnets/target"
const lbVPCPath = "/orgs/default/projects/project/vpcs/lb"

type fakeVIPAllocations []model.VpcIpAddressAllocation

func (f fakeVIPAllocations) ListVIPAllocations(context.Context, string) ([]model.VpcIpAddressAllocation, error) {
	return f, nil
}

func realizedVIP(vip VIP) model.VpcIpAddressAllocation {
	return model.VpcIpAddressAllocation{
		Path: ptr.To(vip.Frontend.VPCPath + "/ip-address-allocations/vip"), AllocationIps: ptr.To(vip.IP),
		IpBlock: ptr.To("/orgs/default/projects/project/infra/ip-blocks/frontend"),
		UsedFor: []string{model.VpcIpAddressAllocation_USED_FOR_FRONTEND},
		Tags: []model.Tag{
			{Scope: ptr.To(nsx.TagScopeIPAddressAllocationCRUID), Tag: ptr.To(string(vip.UID))},
			{Scope: ptr.To(nsx.TagScopeNamespace), Tag: ptr.To(vip.Allocation.Namespace)},
			{Scope: ptr.To(nsx.TagScopeIPAddressAllocationCRName), Tag: ptr.To(vip.Allocation.Name)},
		},
	}
}

func reservationClient(t *testing.T, objects ...client.Object) *fake.ClientBuilder {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	require.NoError(t, vmapi.AddToScheme(scheme))
	require.NoError(t, vpc.AddToScheme(scheme))
	link := &unstructured.Unstructured{}
	link.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind("VDNSubnetLink"))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithIndex(link, linkSourceVDNName, func(obj client.Object) []string {
		name, _, _ := unstructured.NestedString(obj.(*unstructured.Unstructured).Object, "spec", "sourceVDN", "name")
		return []string{name}
	})
}

func linkedVDN(source SourceNetwork) (*netop.VSphereDistributedNetwork, *unstructured.Unstructured) {
	vdn := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: source.VDN, UID: source.VDNUID}}
	vdn.Spec.PortGroupID = "dvportgroup-100"
	link := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"sourceVDN":  map[string]any{"name": source.VDN},
			"subnetPath": targetPath,
			"dvpgMappings": []any{
				map[string]any{"portGroupID": "dvportgroup-100", "portSettingPath": targetPath + "/port-settings/first"},
			},
		},
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "Ready", "status": "True", "observedGeneration": int64(1)},
		}},
	}}
	link.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind("VDNSubnetLink"))
	link.SetName(source.VDN + "-link")
	link.SetGeneration(1)
	link.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: netop.SchemeGroupVersion.String(), Kind: sourceVDNKind, Name: vdn.Name, UID: vdn.UID}})
	return vdn, link
}

func TestReservationBarrier(t *testing.T) {
	ref := types.NamespacedName{Namespace: StagingNamespace, Name: "interface-1"}
	w := Workload{Reservation: ref, UID: "reservation-uid", Source: SourceNetwork{VDN: "source", VDNUID: "source-uid"}, IPs: []string{"192.0.2.10"}}
	vdn, link := linkedVDN(w.Source)
	subnet := &vpc.Subnet{
		ObjectMeta: metav1.ObjectMeta{Namespace: StagingNamespace, Name: "target-alias", Annotations: map[string]string{nsx.AnnotationAssociatedResource: "project:vpc:target"}},
		Status:     vpc.SubnetStatus{Shared: true, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}},
	}
	other := subnet.DeepCopy()
	other.Name = "same-subnet-id-but-different-vpc"
	other.Annotations[nsx.AnnotationAssociatedResource] = "project:other:target"
	unshared := subnet.DeepCopy()
	unshared.Name = "unshared"
	unshared.Status.Shared = false
	obj := &vpc.SubnetIPReservation{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name, UID: w.UID}, Spec: vpc.SubnetIPReservationSpec{Subnet: subnet.Name, ReservedIPs: w.IPs}, Status: vpc.SubnetIPReservationStatus{IPs: w.IPs, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}}}
	for _, tc := range []struct {
		name   string
		change func(*vpc.SubnetIPReservation)
		reason string
	}{
		{"ready IPv4 on a shared alias", func(*vpc.SubnetIPReservation) {}, ""},
		{"allocated by count", func(o *vpc.SubnetIPReservation) {
			o.Spec.ReservedIPs = nil
			o.Spec.NumberOfIPs = 1
		}, ""},
		{"allocated by count with the wrong address", func(o *vpc.SubnetIPReservation) {
			o.Spec.ReservedIPs = nil
			o.Spec.NumberOfIPs = 1
			o.Status.IPs = []string{"192.0.2.11"}
		}, "ReservationAddressMismatch"},
		{"wrong requested count", func(o *vpc.SubnetIPReservation) {
			o.Spec.ReservedIPs = nil
			o.Spec.NumberOfIPs = 2
		}, "ReservationSpecMismatch"},
		{"exact host prefixes", func(o *vpc.SubnetIPReservation) {
			o.Spec.ReservedIPs = []string{"192.0.2.10/32"}
			o.Status.IPs = []string{"192.0.2.10/32"}
		}, ""},
		{"wrong subnet backing", func(o *vpc.SubnetIPReservation) { o.Spec.Subnet = other.Name }, "StagingSubnetBackingMismatch"},
		{"subnet share is pending", func(o *vpc.SubnetIPReservation) { o.Spec.Subnet = unshared.Name }, "StagingSubnetNotReady"},
		{"missing subnet", func(o *vpc.SubnetIPReservation) { o.Spec.Subnet = "missing" }, "StagingSubnetMissing"},
		{"missing address", func(o *vpc.SubnetIPReservation) { o.Status.IPs = nil }, "ReservationAddressMismatch"},
		{"recreated object", func(o *vpc.SubnetIPReservation) { o.UID = "replacement" }, "ReservationIdentityChanged"},
		{"pending", func(o *vpc.SubnetIPReservation) { o.Status.Conditions = nil }, "ReservationNotReady"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := obj.DeepCopy()
			tc.change(o)
			reader := reservationClient(t, o, vdn, link, subnet, other, unshared).Build()
			blockers, err := Check(context.Background(), reader, Inventory{Workloads: []Workload{w}})
			require.NoError(t, err)
			if tc.reason == "" {
				require.Empty(t, blockers)
				return
			}
			require.Equal(t, []Blocker{{Resource: ref, Reason: tc.reason}}, blockers)
		})
	}
	reader := reservationClient(t, vdn, link).Build()
	blockers, err := Check(context.Background(), reader, Inventory{Workloads: []Workload{w}})
	require.NoError(t, err)
	require.Equal(t, []Blocker{{Resource: ref, Reason: "ReservationMissing"}}, blockers)
}

func TestVDNSubnetLinkReadiness(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(vdn *netop.VSphereDistributedNetwork, link *unstructured.Unstructured) []client.Object
		reason string
	}{
		{"missing", func(vdn *netop.VSphereDistributedNetwork, _ *unstructured.Unstructured) []client.Object {
			return []client.Object{vdn}
		}, "VDNSubnetLinkMissing"},
		{"previous generation", func(vdn *netop.VSphereDistributedNetwork, link *unstructured.Unstructured) []client.Object {
			link.SetGeneration(2)
			return []client.Object{vdn, link}
		}, "VDNSubnetLinkNotReady"},
		{"same-name recreated VDN after discovery", func(vdn *netop.VSphereDistributedNetwork, link *unstructured.Unstructured) []client.Object {
			vdn.UID = "replacement"
			return []client.Object{vdn, link}
		}, "SourceVDNChanged"},
		{"link owned by old VDN", func(vdn *netop.VSphereDistributedNetwork, link *unstructured.Unstructured) []client.Object {
			owners := link.GetOwnerReferences()
			owners[0].UID = "old-source"
			link.SetOwnerReferences(owners)
			return []client.Object{vdn, link}
		}, "VDNSubnetLinkMissing"},
		{"multiple links for the live VDN", func(vdn *netop.VSphereDistributedNetwork, link *unstructured.Unstructured) []client.Object {
			other := link.DeepCopy()
			other.SetName("duplicate-link")
			return []client.Object{vdn, link, other}
		}, "VDNSubnetLinkAmbiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := SourceNetwork{VDN: "vdn", VDNUID: "live-source"}
			vdn, link := linkedVDN(source)
			reader := reservationClient(t, tc.change(vdn, link)...).Build()
			want := Workload{Reservation: types.NamespacedName{Namespace: StagingNamespace, Name: "reservation"}, UID: "reservation-uid", Source: source, IPs: []string{"192.0.2.10"}}
			blockers, err := Check(context.Background(), reader, Inventory{Workloads: []Workload{want}})
			require.NoError(t, err)
			require.Equal(t, []Blocker{{Resource: types.NamespacedName{Name: source.VDN}, Reason: tc.reason}}, blockers)
		})
	}
}

func TestVIPReservation(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, vpc.AddToScheme(scheme))
	vip := VIP{Allocation: types.NamespacedName{Namespace: StagingNamespace, Name: "vip"}, UID: "allocation-uid", Frontend: VIPFrontend{VPCPath: lbVPCPath, IPBlock: "project:frontend"}, IP: "192.0.2.20"}
	obj := &vpc.IPAddressAllocation{
		ObjectMeta: metav1.ObjectMeta{Namespace: vip.Allocation.Namespace, Name: vip.Allocation.Name, UID: vip.UID},
		Spec:       vpc.IPAddressAllocationSpec{IPBlockName: vip.Frontend.IPBlock, UsedFor: vpc.UsedForLBFrontend, AllocationIPs: vip.IP},
		Status: vpc.IPAddressAllocationStatus{
			AllocationIPs: "192.0.2.20/32",
			Conditions:    []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}},
		},
	}
	for _, tc := range []struct {
		name   string
		change func(*vpc.IPAddressAllocation)
		reason string
	}{
		{"exact host prefix", func(*vpc.IPAddressAllocation) {}, ""},
		{"single address allocated by size", func(o *vpc.IPAddressAllocation) {
			o.Spec.AllocationIPs = ""
			o.Spec.AllocationSize = 1
		}, ""},
		{"multiple addresses requested", func(o *vpc.IPAddressAllocation) {
			o.Spec.AllocationIPs = ""
			o.Spec.AllocationSize = 2
		}, "VIPAllocationSpecMismatch"},
		{"wrong IPBlock", func(o *vpc.IPAddressAllocation) { o.Spec.IPBlockName = "other" }, "VIPAllocationSpecMismatch"},
		{"wrong address", func(o *vpc.IPAddressAllocation) { o.Status.AllocationIPs = "192.0.2.21" }, "VIPAllocationAddressMismatch"},
		{"range includes VIP", func(o *vpc.IPAddressAllocation) { o.Status.AllocationIPs = "192.0.2.20/30" }, "VIPAllocationAddressMismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := obj.DeepCopy()
			tc.change(o)
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(o).Build()
			blockers, err := Check(context.Background(), reader, Inventory{VIPs: []VIP{vip}, VIPAllocations: fakeVIPAllocations{realizedVIP(vip)}})
			require.NoError(t, err)
			if tc.reason == "" {
				require.Empty(t, blockers)
				return
			}
			require.Equal(t, []Blocker{{Resource: vip.Allocation, Reason: tc.reason}}, blockers)
		})
	}
	wrong := realizedVIP(vip)
	wrong.Path = ptr.To(lbVPCPath + "-other/ip-address-allocations/vip")
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).Build()
	blockers, err := Check(context.Background(), reader, Inventory{VIPs: []VIP{vip}, VIPAllocations: fakeVIPAllocations{wrong}})
	require.NoError(t, err)
	require.Equal(t, []Blocker{{Resource: vip.Allocation, Reason: "VIPAllocationBackingMismatch"}}, blockers)

	for _, blockName := range []string{":frontend", "  : frontend  "} {
		t.Run("global IPBlock "+blockName, func(t *testing.T) {
			globalVIP := vip
			globalVIP.Frontend.IPBlock = blockName
			globalAllocation := obj.DeepCopy()
			globalAllocation.Spec.IPBlockName = blockName
			backing := realizedVIP(globalVIP)
			backing.IpBlock = ptr.To("/infra/ip-blocks/frontend")
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(globalAllocation).Build()
			blockers, err := Check(context.Background(), reader, Inventory{VIPs: []VIP{globalVIP}, VIPAllocations: fakeVIPAllocations{backing}})
			require.NoError(t, err)
			require.Empty(t, blockers)
		})
	}
}

func TestConflictingReservations(t *testing.T) {
	first := SourceNetwork{VDN: "source-first", VDNUID: "source-first-uid"}
	second := SourceNetwork{VDN: "source-second", VDNUID: "source-second-uid"}
	firstVDN, firstLink := linkedVDN(first)
	secondVDN, secondLink := linkedVDN(second)
	reader := reservationClient(t, firstVDN, firstLink, secondVDN, secondLink).Build()
	workloads := []Workload{
		{Reservation: types.NamespacedName{Namespace: StagingNamespace, Name: "first"}, UID: "first", Source: first, IPs: []string{"192.0.2.10"}},
		{Reservation: types.NamespacedName{Namespace: StagingNamespace, Name: "second"}, UID: "second", Source: second, IPs: []string{"192.0.2.10"}},
	}
	_, err := Check(context.Background(), reader, Inventory{Workloads: workloads})
	require.ErrorContains(t, err, "first and vmware-system-net-staging/second both claim 192.0.2.10 on Subnet "+targetPath)

	vips := []VIP{
		{Allocation: workloads[0].Reservation, UID: "first", Frontend: VIPFrontend{VPCPath: lbVPCPath, IPBlock: "project:frontend-a"}, IP: "192.0.2.20"},
		{Allocation: workloads[1].Reservation, UID: "second", Frontend: VIPFrontend{VPCPath: lbVPCPath, IPBlock: "project:frontend-b"}, IP: "192.0.2.20"},
	}
	_, err = Check(context.Background(), reader, Inventory{VIPs: vips})
	require.ErrorContains(t, err, "first and vmware-system-net-staging/second both claim 192.0.2.20 on the shared LB VPC")
}

func TestIPv6OutsideMigrationScope(t *testing.T) {
	if validIPs([]string{"2001:db8::1"}) || validIPs([]string{"192.0.2.10", "2001:db8::1"}) {
		t.Fatal("accepted IPv6 migration input")
	}
}

func TestExactReservationAddressSet(t *testing.T) {
	expected := []string{"192.0.2.5", "192.0.2.4", "192.0.2.7", "192.0.2.6"}
	for _, tc := range []struct {
		name string
		ips  []string
		want bool
	}{
		{"entire CIDR", []string{"192.0.2.4/30"}, true},
		{"mixed encodings", []string{"192.0.2.7", "192.0.2.4-192.0.2.5", "192.0.2.6/32"}, true},
		{"covering CIDR contains extra addresses", []string{"192.0.2.0/29"}, false},
		{"partial range", []string{"192.0.2.4-192.0.2.6"}, false},
		{"reversed range", []string{"192.0.2.7-192.0.2.4"}, false},
		{"overlapping ranges", []string{"192.0.2.4-192.0.2.6", "192.0.2.6-192.0.2.7"}, false},
		{"all IPv4 addresses", []string{"0.0.0.0/0"}, false},
		{"IPv6 CIDR", []string{"2001:db8::/64"}, false},
		{"IPv4-mapped IPv6 CIDR", []string{"::ffff:192.0.2.4/126"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, matchesReservationIPs(tc.ips, expected))
		})
	}
}

func TestReservationGateChecksCurrentMultiDVPGLink(t *testing.T) {
	ctx := context.Background()
	source := SourceNetwork{VDN: "vdn", VDNUID: "vdn-uid"}
	vdn, link := linkedVDN(source)
	workload := Workload{Reservation: types.NamespacedName{Namespace: StagingNamespace, Name: "reservation"},
		UID: "reservation", Source: source, IPs: []string{"192.0.2.10"},
		owner: stagingSource{Kind: "NetworkInterface", Namespace: "tenant", Name: "nic", UID: "nic-uid"}}
	// The pinned typed fake would drop spec.portGroupIDs on conversion. Serve
	// the same unstructured wire object that a direct API reader would receive.
	wire := &unstructured.Unstructured{}
	wire.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind(sourceVDNKind))
	wire.SetName(source.VDN)
	wire.SetUID(source.VDNUID)
	require.NoError(t, unstructured.SetNestedStringSlice(wire.Object, []string{vdn.Spec.PortGroupID, "dvportgroup-200"}, "spec", "portGroupIDs"))
	require.NoError(t, unstructured.SetNestedField(wire.Object, vdn.Spec.PortGroupID, "spec", "portGroupID"))
	reader := reservationClient(t, link).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, underlying client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if vdnObject, ok := obj.(*unstructured.Unstructured); ok && vdnObject.GetKind() == sourceVDNKind {
				*vdnObject = *wire.DeepCopy()
				return nil
			}
			return underlying.Get(ctx, key, obj, opts...)
		},
	}).Build()
	check := func(ref types.NamespacedName, reason string) {
		t.Helper()
		blockers, err := Check(ctx, reader, Inventory{Workloads: []Workload{workload}})
		require.NoError(t, err)
		require.Equal(t, []Blocker{{ref, reason}}, blockers)
	}
	check(types.NamespacedName{Name: source.VDN}, "VDNSubnetLinkMappingsMismatch")

	entries, _, err := unstructured.NestedSlice(link.Object, "spec", "dvpgMappings")
	require.NoError(t, err)
	entries = append(entries, map[string]any{"dvpgID": "dvportgroup-200", "portSettingPath": targetPath + "/port-settings/second"})
	require.NoError(t, unstructured.SetNestedSlice(link.Object, entries, "spec", "dvpgMappings"))
	require.NoError(t, reader.Update(ctx, link))
	check(types.NamespacedName{Name: source.VDN}, "VDNSubnetLinkMappingsMismatch")

	second := entries[1].(map[string]any)
	second["portGroupID"] = second["dvpgID"]
	delete(second, "dvpgID")
	require.NoError(t, unstructured.SetNestedSlice(link.Object, entries, "spec", "dvpgMappings"))
	require.NoError(t, reader.Update(ctx, link))
	iface := types.NamespacedName{Namespace: workload.owner.Namespace, Name: workload.owner.Name}
	check(iface, "InterfaceDVPGUnresolved")
	workload.PortGroupID = "dvportgroup-other"
	check(iface, "InterfaceDVPGUnresolved")
	workload.PortGroupID = "dvportgroup-200"
	check(workload.Reservation, "ReservationMissing")
}
