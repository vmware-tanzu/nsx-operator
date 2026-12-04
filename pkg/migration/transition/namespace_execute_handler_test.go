// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"errors"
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

func TestNamespaceExecuteWaitsForReservationCoverageBeforeHandoff(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, api.AddToScheme, vpc.AddToScheme, netop.AddToScheme, vmapi.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2}}
	batch.Spec.Action = api.ActionExecute
	batch.Spec.Namespaces = []string{"tenant", "second-tenant"}
	status := &api.TransitionStatus{LastAction: api.ActionExecute, ActionGeneration: 2, ObservedGeneration: 2, ActionState: api.ActionStateRunning}
	batch.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: *status}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "tenant", UID: "pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.10"}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch, pod,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "second-tenant"}}).Build()
	handoffs := 0
	state := NamespaceCutoverState{Prepared: true}
	handler := NamespaceExecuteHandler{
		Staging: reservation.StagingObserver{Reader: kube},
		ReadState: func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
			return state, nil
		},
		Cutover: handlerFunc(func(context.Context, Request) (Result, error) {
			handoffs++
			return Result{Outcome: OutcomeInProgress}, nil
		}),
	}
	engine := Engine{Enabled: true, Handlers: map[Key]Handler{{Namespaces, api.ActionExecute}: handler}}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionExecute, Generation: batch.Generation, Status: status}
	result, err := engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Equal(t, 0, handoffs)
	require.Equal(t, "ReservationsPending", meta.FindStatusCondition(status.Conditions, "StagedReservationsReady").Reason)

	require.NoError(t, kube.Delete(ctx, pod))
	_, err = engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, handoffs)
	require.True(t, meta.IsStatusConditionTrue(status.Conditions, "StagedReservationsReady"))

	state.SwitchingNamespaces = []string{"tenant"}
	require.NoError(t, kube.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "post-switch", Namespace: "tenant", UID: "new-pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.11"}}))
	_, err = engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 2, handoffs, "resume follows observed switch state")

	require.NoError(t, kube.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "before-switch", Namespace: "second-tenant", UID: "pending-pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.12"}}))
	_, err = engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 2, handoffs, "a started switch never bypasses the gate for another namespace")

	cause := errors.New("frontend VPC is unavailable")
	handler.ReadState = func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
		return NamespaceCutoverState{}, cause
	}
	engine.Handlers[Key{Namespaces, api.ActionExecute}] = handler
	_, err = engine.Reconcile(ctx, req)
	require.ErrorIs(t, err, cause)
	stage := meta.FindStatusCondition(status.Conditions, "StagedReservationsReady")
	require.Equal(t, "PreparationCheckFailed", stage.Reason)
	ready := meta.FindStatusCondition(status.Conditions, "Ready")
	require.Equal(t, "ActionFailed", ready.Reason)
	require.ErrorContains(t, err, "verifying provider and preparation state")
	require.Contains(t, ready.Message, cause.Error())
	require.Equal(t, 2, handoffs)

	require.NoError(t, kube.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "before-switch", Namespace: "second-tenant"}}))
	handler.ReadState = func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
		// Invalidate the checkpoint after the initial read but before handoff.
		batch.Status.ActionGeneration = 1
		require.NoError(t, kube.Status().Update(ctx, batch))
		return state, nil
	}
	_, err = handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "has no active checkpoint")
	require.False(t, meta.IsStatusConditionTrue(status.Conditions, "StagedReservationsReady"))
	require.Equal(t, 2, handoffs, "a stale checkpoint cannot resume provider cutover")
}
