// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

func TestNamespaceRollbackWaitsForRestorationAndOwnedBackingCleanup(t *testing.T) {
	ctx := context.Background()
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 3},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateFailed, ActionGeneration: 2},
		},
	}
	batch.Status.NSXWorkflows = []api.NSXWorkflowStatus{{VDNName: "owner", WorkflowIDs: []string{"group-b", "group-a"}}}
	setWorkflowPlanCheckpoint(&batch.Status.TransitionStatus, 2, false)
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	other := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "other-batch"},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "owner", WorkflowIDs: []string{"group-a"}}}},
		},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(other).Build()
	restored, cleaned := false, false
	cleanupCalls := 0
	handler := NamespaceRollbackHandler{
		Reader: reader,
		Restore: handlerFunc(func(context.Context, Request) (Result, error) {
			if restored {
				return Result{Outcome: OutcomeSucceeded}, nil
			}
			return Result{Outcome: OutcomeInProgress}, nil
		}),
		ReconcileBacking: func(_ context.Context, request *api.NamespaceNetworkTransition, ids []string) (bool, error) {
			cleanupCalls++
			require.Same(t, batch, request)
			require.Equal(t, []string{"group-a", "group-b"}, ids)
			return cleaned, nil
		},
	}
	engine := Engine{Enabled: true, Handlers: map[Key]Handler{{Namespaces, api.ActionRollback}: handler}}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionRollback, Generation: batch.Generation, Status: &batch.Status.TransitionStatus}

	result, err := engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	_, err = engine.Reconcile(ctx, req)
	require.ErrorContains(t, err, `workflow "group-a" is still referenced by namespace transition "other-batch"`)
	require.NoError(t, reader.Delete(ctx, other))
	result, err = engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.False(t, batch.Status.RollbackComplete)
	require.Zero(t, cleanupCalls)
	restored = true
	_, err = engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, cleanupCalls)
	require.False(t, batch.Status.RollbackComplete)

	cleaned = true
	result, err = engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.True(t, batch.Status.RollbackComplete)
	require.False(t, NamespaceBatchUnresolved(batch))
}

func TestNamespaceRollbackAfterCommitPreflightFailure(t *testing.T) {
	ctx := context.Background()
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 4},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{
				LastAction: api.ActionCommit, ActionState: api.ActionStateFailed, ActionGeneration: 3, ObservedGeneration: 3,
			},
		},
	}
	batch.Status.NSXWorkflows = []api.NSXWorkflowStatus{{VDNName: "owner", WorkflowIDs: []string{"workflow"}}}
	setWorkflowPlanCheckpoint(&batch.Status.TransitionStatus, 2, false)
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	handler := NamespaceRollbackHandler{
		Reader: fake.NewClientBuilder().WithScheme(scheme).Build(),
		Restore: handlerFunc(func(context.Context, Request) (Result, error) {
			return Result{Outcome: OutcomeSucceeded}, nil
		}),
		ReconcileBacking: func(_ context.Context, _ *api.NamespaceNetworkTransition, ids []string) (bool, error) {
			require.Equal(t, []string{"workflow"}, ids)
			return true, nil
		},
	}
	engine := Engine{Enabled: true, Handlers: map[Key]Handler{{Namespaces, api.ActionRollback}: handler}}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionRollback, Generation: batch.Generation, Status: &batch.Status.TransitionStatus}

	result, err := engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.False(t, batch.Status.RollbackComplete)
	result, err = engine.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.True(t, batch.Status.RollbackComplete)
	require.False(t, NamespaceBatchUnresolved(batch))
}
