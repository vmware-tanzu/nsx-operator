// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

func TestCheckNamespacesRefreshesVIPs(t *testing.T) {
	ctx := context.Background()
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: tenant.Name, Name: "lb", UID: "service-uid"},
		Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
	}
	vip := SourceVIP{Service: client.ObjectKeyFromObject(service), UID: service.UID, IP: "192.0.2.20"}
	ref := StagedReservation{Resource: types.NamespacedName{Namespace: StagingNamespace, Name: "vip"}, UID: "vip-uid"}
	const block = "frontend"
	allocation := &vpc.IPAddressAllocation{
		ObjectMeta: metav1.ObjectMeta{Namespace: ref.Resource.Namespace, Name: ref.Resource.Name, UID: ref.UID},
		Spec:       vpc.IPAddressAllocationSpec{IPBlockName: block, UsedFor: vpc.UsedForLBFrontend, AllocationIPs: vip.IP},
		Status:     vpc.IPAddressAllocationStatus{AllocationIPs: vip.IP, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}},
	}
	kube := reservationClient(t, tenant, allocation).Build()
	staging := StagingReferences{VIPs: map[SourceVIP]StagedVIP{vip: {StagedReservation: ref, IPBlock: block}}}
	check := func() []Blocker {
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
}
