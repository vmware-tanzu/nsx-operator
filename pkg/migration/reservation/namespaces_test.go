// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	vmapi "github.com/vmware-tanzu/vm-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

func TestCheckNamespacesBlocksMissingWorkloadInterfaces(t *testing.T) {
	ctx := context.Background()
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: namespace.Name, UID: "pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.10"}}
	vm := &vmapi.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: "vm", Namespace: namespace.Name, UID: "vm-uid"}}
	vm.Spec.NetworkInterfaces = []vmapi.VirtualMachineNetworkInterface{{NetworkType: "vsphere-distributed", NetworkName: "vlan"}}
	kube := reservationClient(t, namespace, pod, vm).Build()
	blockers, err := CheckNamespaces(ctx, kube, []string{namespace.Name}, StagingReferences{})
	require.NoError(t, err)
	require.ElementsMatch(t, []Blocker{
		{client.ObjectKeyFromObject(pod), "WorkloadInterfaceCoverageUnresolved"},
		{client.ObjectKeyFromObject(vm), "WorkloadInterfaceCoverageUnresolved"},
	}, blockers)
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

	service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.21"}}
	require.NoError(t, kube.Status().Update(ctx, service))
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
