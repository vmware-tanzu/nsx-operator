/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vmapi "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
)

func TestNamespaceStagingGateRefreshesLiveInventory(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, api.AddToScheme, vpc.AddToScheme, netop.AddToScheme, vmapi.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	registerProviderSupervisorNamespaces(scheme)
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	batch.Status.ObservedGeneration = req.Generation
	fixture := newProviderFixture("tenant")
	fixture.useVDS()
	fixture.ns.UID = "tenant-uid"
	reader := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch, fixture.ns, fixture.supervisor).Build()
	gate := NamespaceStagingGate{Observer: reservation.StagingObserver{Reader: reader}}

	ready, _, _, err := gate.VerifyStagedReservations(ctx, req, batch)
	require.NoError(t, err)
	require.True(t, ready)

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "new-workload", Namespace: "tenant", UID: "pod-uid"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.10"}}
	require.NoError(t, reader.Create(ctx, pod))
	ready, reason, message, err := gate.VerifyStagedReservations(ctx, req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Equal(t, "StagingReservationsPending", reason)
	require.Contains(t, message, "WorkloadInterfaceCoverageUnresolved")
}

func TestStagingGateSkipsSwitchedNamespaceAndChecksPendingMembers(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, api.AddToScheme, vpc.AddToScheme, netop.AddToScheme, vmapi.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	registerProviderSupervisorNamespaces(scheme)
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	batch.Spec.Namespaces = []string{"tenant", "second"}
	batch.Status.ObservedGeneration = req.Generation
	meta.SetStatusCondition(&batch.Status.Conditions, metav1.Condition{Type: namespaceSourceValidatedCondition, Status: metav1.ConditionTrue, Reason: "SourceVerified", Message: "verified", ObservedGeneration: req.Generation})
	switched, pending := newProviderFixture("tenant"), newProviderFixture("second")
	pending.useVDS()
	switched.ns.UID, pending.ns.UID = "tenant-uid", "second-uid"
	firstPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "migrated", Namespace: "tenant", UID: "pod-a"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.10"}}
	secondPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "second", UID: "pod-b"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.11"}}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch, switched.ns, switched.supervisor, pending.ns, pending.supervisor, firstPod, secondPod).Build()
	gate := NamespaceStagingGate{Observer: reservation.StagingObserver{Reader: reader}}
	ready, _, message, err := gate.VerifyStagedReservations(ctx, req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Contains(t, message, "second/pending")
	require.NoError(t, reader.Delete(ctx, secondPod))
	ready, _, _, err = gate.VerifyStagedReservations(ctx, req, batch)
	require.NoError(t, err)
	require.True(t, ready, "already switched members no longer depend on consumed staging reservations")
}
