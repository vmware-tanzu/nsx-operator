// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vmapi "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestDiscoverNamespaceInventory(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := netop.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, vmapi.AddToScheme(scheme))
	objects := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}},
		&netop.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "original-network", UID: "network"}, Spec: netop.NetworkSpec{Type: netop.NetworkTypeVDS, ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: "vdn"}}},
		&netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn", UID: "vdn-uid"}},
		&netop.NetworkInterface{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "nic", UID: "nic-uid"}, Spec: netop.NetworkInterfaceSpec{NetworkName: "original-network"}, Status: netop.NetworkInterfaceStatus{Conditions: []netop.NetworkInterfaceCondition{{Type: netop.NetworkInterfaceReady, Status: corev1.ConditionTrue}}, IPConfigs: []netop.IPConfig{{IP: "192.0.2.10", IPFamily: corev1.IPv4Protocol}}}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "lb", UID: "service"}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer}, Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "192.0.2.20"}}}}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "outside", Name: "lb", UID: "outside"}, Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer}},
	}
	for _, tc := range []struct {
		name   string
		change func([]client.Object)
		issues int
	}{
		{"complete", func([]client.Object) {}, 0},
		{"hostname cannot prove VIP", func(o []client.Object) {
			o[4].(*corev1.Service).Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{Hostname: "lb.example"}}
		}, 1},
		{"unassigned interface", func(o []client.Object) { o[3].(*netop.NetworkInterface).Status.IPConfigs = nil }, 1},
		{"legacy interface with assigned IPv4", func(o []client.Object) {
			o[2].(*netop.VSphereDistributedNetwork).Spec.IPAssignmentMode = netop.IPAssignmentModeDHCP
		}, 0},
		{"DHCP lease with reported IPv4", func(o []client.Object) {
			o[3].(*netop.NetworkInterface).Status.IPAssignmentMode = netop.NetworkInterfaceIPAssignmentModeDHCP
		}, 0},
		{"static IPv4 with IPv6 excluded", func(o []client.Object) {
			nic := o[3].(*netop.NetworkInterface)
			nic.Status.IPAssignmentMode = netop.NetworkInterfaceIPAssignmentModeStaticPool
			nic.Status.IPv6AssignmentMode = netop.NetworkInterfaceIPAssignmentModeStaticPool
			nic.Status.IPConfigs = append(nic.Status.IPConfigs, netop.IPConfig{IP: "2001:db8::10", IPFamily: corev1.IPv6Protocol})
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copyObjects := make([]client.Object, len(objects))
			for i, o := range objects {
				copyObjects[i] = o.DeepCopyObject().(client.Object)
			}
			tc.change(copyObjects)
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(copyObjects...).Build()
			got, err := DiscoverNamespaces(context.Background(), reader, []string{"tenant"})
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Issues) != tc.issues || len(got.Interfaces) != 1 {
				t.Fatalf("inventory=%+v", got)
			}
			if got.Interfaces[0].Network.Name != "original-network" || got.Interfaces[0].VDNUID != "vdn-uid" {
				t.Fatalf("source identity lost: %+v", got.Interfaces)
			}
			if tc.name == "static IPv4 with IPv6 excluded" && (len(got.Interfaces[0].IPs) != 1 || got.Interfaces[0].IPs[0] != "192.0.2.10") {
				t.Fatalf("IPv6 address included: %+v", got.Interfaces)
			}
			if tc.name == "complete" && (len(got.VIPs) != 1 || got.VIPs[0].IP != "192.0.2.20") {
				t.Fatalf("VIP inventory=%+v", got.VIPs)
			}
			// A fresh discovery must observe address changes rather than reuse a snapshot.
			nic := copyObjects[3].(*netop.NetworkInterface)
			nic.Status.IPAssignmentMode = netop.NetworkInterfaceIPAssignmentModeStaticPool
			nic.Status.IPv6AssignmentMode = netop.NetworkInterfaceIPAssignmentModeNone
			nic.Status.IPConfigs = []netop.IPConfig{{IP: "192.0.2.11", IPFamily: corev1.IPv4Protocol}}
			if err := reader.Update(context.Background(), nic); err != nil {
				t.Fatal(err)
			}
			got, err = DiscoverNamespaces(context.Background(), reader, []string{"tenant"})
			if err != nil || got.Interfaces[0].IPs[0] != "192.0.2.11" {
				t.Fatalf("stale inventory=%+v err=%v", got, err)
			}
			// DHCP with no observed IPv4 lease must hold the cutover gate.
			nic.Status.IPAssignmentMode = netop.NetworkInterfaceIPAssignmentModeDHCP
			nic.Status.IPv6AssignmentMode = netop.NetworkInterfaceIPAssignmentModeStaticPool
			nic.Status.IPConfigs = []netop.IPConfig{{IP: "2001:db8::10", IPFamily: corev1.IPv6Protocol}}
			if err := reader.Update(context.Background(), nic); err != nil {
				t.Fatal(err)
			}
			got, err = DiscoverNamespaces(context.Background(), reader, []string{"tenant"})
			require.NoError(t, err)
			require.Contains(t, got.Issues, Blocker{Resource: client.ObjectKeyFromObject(nic), Reason: "InterfaceAddressesUnresolved"})
		})
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	for _, batch := range [][]string{nil, {"tenant", "tenant"}, {"missing"}} {
		if _, err := DiscoverNamespaces(context.Background(), reader, batch); err == nil {
			t.Fatalf("accepted unresolved scope %v", batch)
		}
	}
}

func TestDiscoverLegacyAllocation(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	require.NoError(t, vmapi.AddToScheme(scheme))
	ref := types.NamespacedName{Namespace: "tenant", Name: "standalone"}
	networkRef := types.NamespacedName{Namespace: ref.Namespace, Name: "original-network"}
	group := netop.GroupName
	allocation := &netop.IPAddressAllocation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name, UID: "allocation-uid"},
		Spec: netop.IPAddressAllocationSpec{
			PoolRef: corev1.TypedLocalObjectReference{APIGroup: &group, Kind: "Network", Name: networkRef.Name},
		},
		Status: netop.IPAddressAllocationStatus{
			IPAddress:  "192.0.2.30",
			Conditions: []netop.IPAddressAllocationCondition{{Type: netop.IPAddressAllocationReady, Status: corev1.ConditionTrue}},
		},
	}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ref.Namespace}},
		&netop.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: networkRef.Namespace, Name: networkRef.Name, UID: "network-uid"},
			Spec: netop.NetworkSpec{Type: netop.NetworkTypeVDS, ProviderRef: netop.NetworkProviderReference{
				APIGroup: group, Kind: "VSphereDistributedNetwork", Name: "vdn",
			}},
		},
		&netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn", UID: "vdn-uid"}},
		allocation,
	).Build()

	initial, err := DiscoverNamespaces(ctx, kube, []string{ref.Namespace})
	require.NoError(t, err)
	require.Empty(t, initial.Issues)
	require.Empty(t, initial.Interfaces)
	require.Equal(t, []SourceAllocation{{
		Allocation: ref, UID: "allocation-uid", IP: "192.0.2.30",
		SourceNetwork: SourceNetwork{Network: networkRef, NetworkUID: "network-uid", VDN: "vdn", VDNUID: "vdn-uid"},
	}}, initial.Allocations)

	allocation.Status.Conditions = nil
	require.NoError(t, kube.Update(ctx, allocation))
	pending, err := DiscoverNamespaces(ctx, kube, []string{ref.Namespace})
	require.NoError(t, err)
	require.Equal(t, []Blocker{{Resource: ref, Reason: "SourceAllocationNotReady"}}, pending.Issues)

	require.NoError(t, kube.Delete(ctx, allocation))
	current, err := DiscoverNamespaces(ctx, kube, []string{ref.Namespace})
	require.NoError(t, err)
	require.Empty(t, current.Allocations)
	require.Empty(t, current.Issues)
}

func TestDiscoverNamespacesContinuesPastMissingSourceReferences(t *testing.T) {
	ctx := context.Background()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	network := func(name, vdn string) *netop.Network {
		return &netop.Network{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: name, UID: types.UID(name)},
			Spec: netop.NetworkSpec{Type: netop.NetworkTypeVDS, ProviderRef: netop.NetworkProviderReference{
				APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: vdn,
			}},
		}
	}
	iface := func(name, networkName string) *netop.NetworkInterface {
		return &netop.NetworkInterface{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name, Name: name, UID: types.UID(name)},
			Spec:       netop.NetworkInterfaceSpec{NetworkName: networkName},
			Status: netop.NetworkInterfaceStatus{
				IPConfigs:  []netop.IPConfig{{IP: "192.0.2.10", IPFamily: corev1.IPv4Protocol}},
				Conditions: []netop.NetworkInterfaceCondition{{Type: netop.NetworkInterfaceReady, Status: corev1.ConditionTrue}},
			},
		}
	}
	missingNetwork := iface("missing-network", "deleted-network")
	missingVDN := iface("missing-vdn", "dangling-network")
	healthy := iface("healthy", "live-network")
	reader := reservationClient(t, namespace, missingNetwork, missingVDN, healthy,
		network("dangling-network", "deleted-vdn"), network("live-network", "live-vdn"),
		&netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "live-vdn", UID: "live-vdn"}},
	).Build()

	inventory, err := DiscoverNamespaces(ctx, reader, []string{namespace.Name})
	require.NoError(t, err)
	require.Equal(t, []Blocker{
		{client.ObjectKeyFromObject(missingNetwork), "SourceNetworkUnresolved"},
		{client.ObjectKeyFromObject(missingVDN), "SourceVDNUnresolved"},
	}, inventory.Issues)
	require.Len(t, inventory.Interfaces, 1)
	require.Equal(t, client.ObjectKeyFromObject(healthy), inventory.Interfaces[0].Interface)
}
