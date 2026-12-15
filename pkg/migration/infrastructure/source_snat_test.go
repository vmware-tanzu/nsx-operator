/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package infrastructure

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
)

type fixedSourceNetwork struct {
	key client.ObjectKey
	err error
}

func (source fixedSourceNetwork) ForBacking(context.Context, string) (client.ObjectKey, error) {
	return source.key, source.err
}

func TestNetOperatorSNATTrustsUserIPWhenNoManagedNetworkExists(t *testing.T) {
	resource := evaluationTransition()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(resource).Build()
	service := NetOperatorSNAT{Client: kubeClient, Reader: kubeClient, Networks: fixedSourceNetwork{err: fmt.Errorf("%w: backend", ErrNoManagedSourceNetwork)}}
	accepted, ready, err := service.Ensure(context.Background(), resource, inspection.LBSNATDecision{Selection: inspection.UseConfiguredLBSNATIP, IPAddress: "192.0.2.40", AllocationSource: "backend"})
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, "192.0.2.40", accepted.IPAddress)
	require.Nil(t, accepted.AllocationRef)
}

func TestNetOperatorSNATReusesReadySourceAllocation(t *testing.T) {
	ctx := context.Background()
	resource := evaluationTransition()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	network := &netop.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "vmware-system-netop", Name: "flb-backend", UID: "backend-uid"}, Spec: netop.NetworkSpec{Type: netop.NetworkTypeVDS}}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(resource, &netop.IPAddressAllocation{}).WithObjects(resource, network).Build()
	service := NetOperatorSNAT{Client: kubeClient, Reader: kubeClient, Networks: fixedSourceNetwork{key: client.ObjectKey{Namespace: "vmware-system-netop", Name: "flb-backend"}}}
	decision := inspection.LBSNATDecision{Selection: inspection.AllocateFromBackendNetwork, AllocationSource: "dvportgroup-1"}

	allocation, ready, err := service.Ensure(ctx, resource, decision)
	require.NoError(t, err)
	require.False(t, ready)
	require.Empty(t, allocation.IPAddress)
	var allocations netop.IPAddressAllocationList
	require.NoError(t, kubeClient.List(ctx, &allocations))
	require.Len(t, allocations.Items, 1)
	stored := &allocations.Items[0]
	require.Equal(t, "flb-backend", stored.Spec.PoolRef.Name)
	require.Equal(t, string(resource.UID), stored.Labels[sourceSNATOwnerLabel])
	stored.Status.IPAddress = "192.0.2.10"
	stored.Status.Conditions = []netop.IPAddressAllocationCondition{{Type: netop.IPAddressAllocationReady, Status: corev1.ConditionTrue}}
	require.NoError(t, kubeClient.Status().Update(ctx, stored))

	allocation, ready, err = service.Ensure(ctx, resource, decision)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, "192.0.2.10", allocation.IPAddress)
	require.Equal(t, stored.Name, allocation.AllocationRef.Name)
	resource.Status.LBSNATIPAllocations = []api.IPAllocationStatus{allocation}
	reuse := inspection.LBSNATDecision{
		Selection: inspection.ReuseAcceptedLBSNATIP, IPAddress: allocation.IPAddress, AllocationRef: allocation.AllocationRef,
	}
	conflicting := inspection.LBSNATDecision{Selection: inspection.UseConfiguredLBSNATIP, IPAddress: "192.0.2.11"}
	_, ready, err = service.Ensure(ctx, resource, conflicting)
	require.ErrorContains(t, err, "conflicts with the accepted source reservation")
	require.False(t, ready)
	allocation, ready, err = service.Ensure(ctx, resource, reuse)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, "192.0.2.10", allocation.IPAddress)
	require.NoError(t, kubeClient.List(ctx, &allocations))
	require.Len(t, allocations.Items, 1)

	stored.Status.IPAddress = "192.0.2.11"
	require.NoError(t, kubeClient.Status().Update(ctx, stored))
	_, ready, err = service.Ensure(ctx, resource, reuse)
	require.ErrorContains(t, err, "accepted LB SNAT source allocation changed address")
	require.False(t, ready)

	stored.Status.IPAddress = "192.0.2.10"
	stored.Status.Conditions = nil
	require.NoError(t, kubeClient.Status().Update(ctx, stored))
	_, ready, err = service.Ensure(ctx, resource, reuse)
	require.ErrorContains(t, err, "accepted LB SNAT source allocation is no longer Ready")
	require.False(t, ready)

	stored.Labels[sourceSNATOwnerLabel] = "different-transition"
	require.NoError(t, kubeClient.Update(ctx, stored))
	_, ready, err = service.Ensure(ctx, resource, reuse)
	require.ErrorContains(t, err, "source allocation is not owned by this transition")
	require.False(t, ready)
}

func TestNetOperatorSNATReservesConfiguredAddressOnlyForCurrentEvaluate(t *testing.T) {
	ctx := t.Context()
	resource := evaluationTransition()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	network := &netop.Network{
		ObjectMeta: metav1.ObjectMeta{Namespace: "vmware-system-netop", Name: "flb-backend", UID: "backend-uid"},
		Spec:       netop.NetworkSpec{Type: netop.NetworkTypeVDS},
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&netop.IPAddressAllocation{}).WithObjects(resource, network).Build()
	service := NetOperatorSNAT{Client: kubeClient, Reader: kubeClient, Networks: fixedSourceNetwork{key: client.ObjectKeyFromObject(network)}}
	decision := inspection.LBSNATDecision{Selection: inspection.UseConfiguredLBSNATIP, IPAddress: "192.0.2.40", AllocationSource: "dvportgroup-1"}

	stale := resource.DeepCopy()
	stale.Generation--
	_, ready, err := service.Ensure(ctx, stale, decision)
	require.ErrorContains(t, err, "source reservation requires the current Evaluate request")
	require.False(t, ready)
	var allocations netop.IPAddressAllocationList
	require.NoError(t, kubeClient.List(ctx, &allocations))
	require.Empty(t, allocations.Items)

	_, ready, err = service.Ensure(ctx, resource, decision)
	require.NoError(t, err)
	require.False(t, ready)
	require.NoError(t, kubeClient.List(ctx, &allocations))
	require.Len(t, allocations.Items, 1)
	stored := &allocations.Items[0]
	require.Equal(t, decision.IPAddress, stored.Spec.RequestedIP)
	stored.Status.IPAddress = "192.0.2.41"
	stored.Status.Conditions = []netop.IPAddressAllocationCondition{{Type: netop.IPAddressAllocationReady, Status: corev1.ConditionTrue}}
	require.NoError(t, kubeClient.Status().Update(ctx, stored))
	_, ready, err = service.Ensure(ctx, resource, decision)
	require.ErrorContains(t, err, "source allocation returned an unexpected IPv4 address")
	require.False(t, ready)
}

func TestNetOperatorSNATTriesNextVIPWhenFirstIsUnavailable(t *testing.T) {
	ctx := context.Background()
	resource := evaluationTransition()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	network := &netop.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "vmware-system-netop", Name: "flb-frontend", UID: "frontend-uid"}, Spec: netop.NetworkSpec{Type: netop.NetworkTypeVDS}}
	var created []string
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(resource, &netop.IPAddressAllocation{}).WithObjects(resource, network).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				created = append(created, obj.(*netop.IPAddressAllocation).Spec.RequestedIP)
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(resource), resource))
	service := NetOperatorSNAT{Client: kubeClient, Reader: kubeClient, Networks: fixedSourceNetwork{key: client.ObjectKey{Namespace: "vmware-system-netop", Name: "flb-frontend"}}}
	decision := inspection.LBSNATDecision{Selection: inspection.AllocateFromVIPRange, AllocationSource: "dvportgroup-2", VIPRanges: []inspection.VIPRange{{Address: "192.0.2.100", Count: 2}}}

	_, ready, err := service.Ensure(ctx, resource, decision)
	require.NoError(t, err)
	require.False(t, ready)
	var allocations netop.IPAddressAllocationList
	require.NoError(t, kubeClient.List(ctx, &allocations))
	require.Len(t, allocations.Items, 1)
	first := &allocations.Items[0]
	require.Equal(t, "192.0.2.100", first.Spec.RequestedIP)
	first.Status.Conditions = []netop.IPAddressAllocationCondition{{Type: netop.IPAddressAllocationFail, Status: corev1.ConditionTrue, Reason: netop.IPAddressAllocationConditionFailureReasonCannotAllocIP}}
	require.NoError(t, kubeClient.Status().Update(ctx, first))

	_, ready, err = service.Ensure(ctx, resource, decision)
	require.NoError(t, err)
	require.False(t, ready)
	require.NoError(t, kubeClient.List(ctx, &allocations))
	require.Empty(t, allocations.Items)

	// A fresh reconcile resumes from the persisted cursor after deleting the
	// failed allocation, even though its former address is no longer listed.
	resource = &api.ControlPlaneNetworkTransition{}
	require.NoError(t, kubeClient.Get(ctx, client.ObjectKey{Name: api.ControlPlaneNetworkTransitionName}, resource))
	_, ready, err = service.Ensure(ctx, resource, decision)
	require.NoError(t, err)
	require.False(t, ready)
	require.NoError(t, kubeClient.List(ctx, &allocations))
	require.Len(t, allocations.Items, 1)
	second := &allocations.Items[0]
	require.Equal(t, "192.0.2.101", second.Spec.RequestedIP)
	second.Status.Conditions = first.Status.Conditions
	require.NoError(t, kubeClient.Status().Update(ctx, second))
	_, ready, err = service.Ensure(ctx, resource, decision)
	require.NoError(t, err)
	require.False(t, ready)
	_, ready, err = service.Ensure(ctx, resource, decision)
	require.ErrorContains(t, err, "no free IPv4 address remains")
	require.False(t, ready)
	require.NoError(t, kubeClient.List(ctx, &allocations))
	require.Empty(t, allocations.Items)

	// A VIP that becomes free is usable after a complete scan, at the same generation.
	require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(resource), resource))
	_, ready, err = service.Ensure(ctx, resource, decision)
	require.NoError(t, err)
	require.False(t, ready)
	require.Equal(t, []string{"192.0.2.100", "192.0.2.101", "192.0.2.100"}, created)
	require.NoError(t, kubeClient.List(ctx, &allocations))
	require.Len(t, allocations.Items, 1)
	retried := &allocations.Items[0]
	retried.Status.IPAddress = "192.0.2.100"
	retried.Status.Conditions = []netop.IPAddressAllocationCondition{{Type: netop.IPAddressAllocationReady, Status: corev1.ConditionTrue}}
	require.NoError(t, kubeClient.Status().Update(ctx, retried))
	accepted, ready, err := service.Ensure(ctx, resource, decision)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, "192.0.2.100", accepted.IPAddress)
}

func TestNetOperatorSNATReusesConfiguredCheckpointOnlyWhenItMatches(t *testing.T) {
	resource := evaluationTransition()
	resource.Spec.NetworkConfiguration = &api.ControlPlaneNetworkConfiguration{LBSNATIPs: []string{"192.0.2.10"}}
	resource.Status.LBSNATIPAllocations = []api.IPAllocationStatus{{IPAddress: "192.0.2.10"}}
	kubeClient := fake.NewClientBuilder().Build()
	service := NetOperatorSNAT{Client: kubeClient, Reader: kubeClient}
	decision := inspection.LBSNATDecision{Selection: inspection.ReuseAcceptedLBSNATIP, IPAddress: "192.0.2.10"}

	accepted, ready, err := service.Ensure(t.Context(), resource, decision)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, "192.0.2.10", accepted.IPAddress)

	resource.Spec.NetworkConfiguration.LBSNATIPs[0] = "192.0.2.11"
	_, ready, err = service.Ensure(t.Context(), resource, decision)
	require.ErrorContains(t, err, "configured LB SNAT address does not match the accepted address")
	require.False(t, ready)
}

func TestNetOperatorSNATRetriesFailedBackendAllocations(t *testing.T) {
	for _, decision := range []inspection.LBSNATDecision{
		{Selection: inspection.AllocateFromBackendNetwork, AllocationSource: "backend"},
		{Selection: inspection.UseConfiguredLBSNATIP, AllocationSource: "backend", IPAddress: "192.0.2.10"},
	} {
		t.Run(string(decision.Selection), func(t *testing.T) {
			ctx := t.Context()
			resource := evaluationTransition()
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			require.NoError(t, netop.AddToScheme(scheme))
			network := &netop.Network{
				ObjectMeta: metav1.ObjectMeta{Namespace: "vmware-system-netop", Name: "backend", UID: "backend-uid"},
				Spec:       netop.NetworkSpec{Type: netop.NetworkTypeVDS},
			}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&netop.IPAddressAllocation{}).WithObjects(resource, network).Build()
			service := NetOperatorSNAT{Client: kubeClient, Reader: kubeClient, Networks: fixedSourceNetwork{key: client.ObjectKeyFromObject(network)}}
			_, ready, err := service.Ensure(ctx, resource, decision)
			require.NoError(t, err)
			require.False(t, ready)

			var allocations netop.IPAddressAllocationList
			require.NoError(t, kubeClient.List(ctx, &allocations))
			require.Len(t, allocations.Items, 1)
			failed := &allocations.Items[0]
			failed.Status.Conditions = []netop.IPAddressAllocationCondition{{
				Type: netop.IPAddressAllocationFail, Status: corev1.ConditionTrue, Reason: netop.IPAddressAllocationConditionFailureReasonCannotAllocIP,
			}}
			require.NoError(t, kubeClient.Status().Update(ctx, failed))
			_, ready, err = service.Ensure(ctx, resource, decision)
			require.Error(t, err)
			require.False(t, ready)
			require.NoError(t, kubeClient.List(ctx, &allocations))
			require.Empty(t, allocations.Items)

			_, ready, err = service.Ensure(ctx, resource, decision)
			require.NoError(t, err)
			require.False(t, ready)
			require.NoError(t, kubeClient.List(ctx, &allocations))
			require.Len(t, allocations.Items, 1)
			retried := &allocations.Items[0]
			require.Equal(t, failed.Name, retried.Name)
			retried.Status.IPAddress = "192.0.2.10"
			retried.Status.Conditions = []netop.IPAddressAllocationCondition{{Type: netop.IPAddressAllocationReady, Status: corev1.ConditionTrue}}
			require.NoError(t, kubeClient.Status().Update(ctx, retried))
			accepted, ready, err := service.Ensure(ctx, resource, decision)
			require.NoError(t, err)
			require.True(t, ready)
			require.Equal(t, "192.0.2.10", accepted.IPAddress)
		})
	}
}
