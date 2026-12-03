// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vmapi "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
	vmcommon "github.com/vmware-tanzu/vm-operator/api/v1alpha2/common"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

func TestCheckNamespacesBlocksMissingWorkloadInterfaces(t *testing.T) {
	ctx := context.Background()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: namespace.Name, UID: "pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.10"}}
	vm := &vmapi.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: namespace.Name, UID: "vm-uid"}}
	vm.Spec.Network = &vmapi.VirtualMachineNetworkSpec{Interfaces: []vmapi.VirtualMachineNetworkInterfaceSpec{
		{Name: "eth0", Network: &vmcommon.PartialObjectRef{TypeMeta: metav1.TypeMeta{Kind: "Network"}, Name: "vlan"}},
	}}
	disabled := &vmapi.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "offline", Namespace: namespace.Name, UID: "offline-vm"}}
	disabled.Spec.Network = &vmapi.VirtualMachineNetworkSpec{Disabled: true}
	pending := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: namespace.Name, UID: "pending-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodPending}}
	kube := reservationClient(t, namespace, pod, pending, vm, disabled).Build()
	blockers, err := CheckNamespaces(ctx, kube, []string{namespace.Name}, StagingReferences{})
	require.NoError(t, err)
	require.ElementsMatch(t, []Blocker{
		{client.ObjectKeyFromObject(pod), "WorkloadInterfaceCoverageUnresolved"},
		{client.ObjectKeyFromObject(pending), "WorkloadInterfaceCoverageUnresolved"},
		{client.ObjectKeyFromObject(vm), "WorkloadInterfaceCoverageUnresolved"},
	}, blockers)
}

func TestCheckNamespacesRejectsSameNameNamespaceReplacement(t *testing.T) {
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "original"}}
	reads := 0
	reader := reservationClient(t, ns).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, underlying client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := underlying.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if observed, ok := obj.(*corev1.Namespace); ok && key.Name == ns.Name {
				reads++
				if reads == 2 {
					observed.UID = "replacement"
				}
			}
			return nil
		},
	}).Build()

	blockers, err := CheckNamespaces(ctx, reader, []string{ns.Name}, StagingReferences{})
	require.NoError(t, err)
	require.Equal(t, []Blocker{{Resource: client.ObjectKeyFromObject(ns), Reason: "SourceNamespaceChanged"}}, blockers)
}

func TestCheckNamespacesRefreshesVIPs(t *testing.T) {
	ctx := context.Background()
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: tenant.Name, Name: "lb", UID: "service-uid"},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
	}
	vip := SourceVIP{Service: client.ObjectKeyFromObject(service), UID: service.UID, IP: "192.0.2.20"}
	ref := StagedReservation{Resource: types.NamespacedName{Namespace: StagingNamespace, Name: "vip"}, UID: "vip-uid"}
	frontend := VIPFrontend{VPCPath: lbVPCPath, IPBlock: "project:frontend"}
	allocation := &vpc.IPAddressAllocation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ref.Resource.Namespace, Name: ref.Resource.Name, UID: ref.UID,
			Annotations: map[string]string{StagingSourceAnnotation: `{"kind":"Service","namespace":"tenant","name":"lb","uid":"service-uid"}`}},
		Spec:   vpc.IPAddressAllocationSpec{IPBlockName: frontend.IPBlock, UsedFor: vpc.UsedForLBFrontend, AllocationIPs: vip.IP},
		Status: vpc.IPAddressAllocationStatus{AllocationIPs: vip.IP, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}},
	}
	config := &vpc.VPCNetworkConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "staging-config"},
		Spec: vpc.VPCNetworkConfigurationSpec{LoadBalancerVPC: frontend.VPCPath}}
	stagingNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: StagingNamespace,
		Annotations: map[string]string{nsx.AnnotationVPCNetworkConfig: config.Name}}}
	kube := reservationClient(t, tenant, allocation, stagingNamespace, config).Build()
	observer := StagingObserver{
		Reader: kube, Frontend: frontend,
		VIPAllocations: fakeVIPAllocations{realizedVIP(VIP{Allocation: ref.Resource, UID: ref.UID, Frontend: frontend, IP: vip.IP})},
	}
	check := func() []Blocker {
		staging, err := observer.Observe(ctx, []string{tenant.Name})
		require.NoError(t, err)
		blockers, err := CheckNamespaces(ctx, kube, []string{tenant.Name}, staging)
		require.NoError(t, err)
		return blockers
	}
	require.Empty(t, check())
	require.NoError(t, kube.Create(ctx, service))
	service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: vip.IP}}
	require.NoError(t, kube.Status().Update(ctx, service))
	require.Empty(t, check())
	require.Empty(t, check(), "retry reuses the staged allocation")

	refs, err := observer.Observe(ctx, []string{tenant.Name})
	require.NoError(t, err)
	original := allocation.Annotations[StagingSourceAnnotation]
	allocation.Annotations[StagingSourceAnnotation] = `{"kind":"Service","namespace":"tenant","name":"lb","uid":"service-uid","vip":"192.0.2.21"}`
	require.NoError(t, kube.Update(ctx, allocation))
	blockers, err := CheckNamespaces(ctx, kube, []string{tenant.Name}, refs)
	require.NoError(t, err)
	require.Equal(t, []Blocker{{ref.Resource, "VIPAllocationIdentityChanged"}}, blockers)
	allocation.Annotations[StagingSourceAnnotation] = original
	require.NoError(t, kube.Update(ctx, allocation))

	refs.VIPAllocations = listVIPFunc(func(ctx context.Context, path string) ([]model.VpcIpAddressAllocation, error) {
		service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.21"}}
		require.NoError(t, kube.Status().Update(ctx, service))
		return observer.VIPAllocations.ListVIPAllocations(ctx, path)
	})
	blockers, err = CheckNamespaces(ctx, kube, []string{tenant.Name}, refs)
	require.NoError(t, err)
	require.Equal(t, []Blocker{{Reason: "SourceInventoryChanged"}}, blockers)
	require.Equal(t, []Blocker{{Resource: vip.Service, Reason: "VIPAllocationMissing"}}, check())

	require.NoError(t, kube.Delete(ctx, service))
	require.Empty(t, check())
	require.NoError(t, kube.Get(ctx, ref.Resource, &vpc.IPAddressAllocation{}), "Net Operator controls staging cleanup")

	replacement := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: service.Namespace, Name: service.Name, UID: "replacement-service-uid"},
		Spec:       service.Spec,
	}
	require.NoError(t, kube.Create(ctx, replacement))
	replacement.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: vip.IP}}
	require.NoError(t, kube.Status().Update(ctx, replacement))
	require.Equal(t, []Blocker{{Resource: vip.Service, Reason: "VIPAllocationMissing"}}, check())
}

type listVIPFunc func(context.Context, string) ([]model.VpcIpAddressAllocation, error)

func (f listVIPFunc) ListVIPAllocations(ctx context.Context, path string) ([]model.VpcIpAddressAllocation, error) {
	return f(ctx, path)
}

func TestGuestIPMustMatchTheVMInterfaceNetwork(t *testing.T) {
	vm := &vmapi.VirtualMachine{}
	vm.Spec.Network = &vmapi.VirtualMachineNetworkSpec{}
	vm.Status.Network = &vmapi.VirtualMachineNetworkStatus{}
	var nics []netop.NetworkInterface
	for name, ip := range map[string]string{"blue": "192.0.2.10", "green": "192.0.2.20"} {
		vm.Spec.Network.Interfaces = append(vm.Spec.Network.Interfaces, vmapi.VirtualMachineNetworkInterfaceSpec{
			Name: name, Network: &vmcommon.PartialObjectRef{TypeMeta: metav1.TypeMeta{Kind: "Network"}, Name: name},
		})
		vm.Status.Network.Interfaces = append(vm.Status.Network.Interfaces, vmapi.VirtualMachineNetworkInterfaceStatus{Name: name,
			IP: &vmapi.VirtualMachineNetworkInterfaceIPStatus{Addresses: []vmapi.VirtualMachineNetworkInterfaceIPAddrStatus{{Address: ip + "/24"}}}})
		nics = append(nics, netop.NetworkInterface{Spec: netop.NetworkInterfaceSpec{NetworkName: name},
			Status: netop.NetworkInterfaceStatus{IPConfigs: []netop.IPConfig{{IP: ip, IPFamily: corev1.IPv4Protocol}}}})
	}
	require.True(t, vmInterfacesCovered(vm, nics))
	first := &vm.Status.Network.Interfaces[0]
	name := first.Name
	first.Name = ""
	require.False(t, vmInterfacesCovered(vm, nics), "an unidentified address on two different networks is ambiguous")
	first.Name = name
	vm.Status.Network.Interfaces[0].IP, vm.Status.Network.Interfaces[1].IP = vm.Status.Network.Interfaces[1].IP, vm.Status.Network.Interfaces[0].IP
	require.False(t, vmInterfacesCovered(vm, nics))
}
