/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

type workflowDeleterFunc func(context.Context, string) error

func verifiedWorkflowCommit(context.Context, *api.NamespaceNetworkTransition, []string) error {
	return nil
}

func (f workflowDeleterFunc) DeleteWorkflow(ctx context.Context, id string) error {
	return f(ctx, id)
}

func TestVDNWorkflowIDs(t *testing.T) {
	ids, err := vdnWorkflowIDs([]api.NSXWorkflowStatus{
		{VDNName: "vdn-b", WorkflowID: "workflow-b"},
		{VDNName: "vdn-a", WorkflowIDs: []string{"workflow-c", "workflow-a"}},
		{VDNName: "vdn-alias", WorkflowIDs: []string{"workflow-a"}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"workflow-a", "workflow-b", "workflow-c"}, ids)

	tests := []struct {
		name      string
		workflows []api.NSXWorkflowStatus
		wantError string
	}{

		{
			name:      "missing VDN name",
			workflows: []api.NSXWorkflowStatus{{WorkflowIDs: []string{"workflow-a"}}},
			wantError: "incomplete workflow identity",
		},
		{
			name:      "missing workflow ID",
			workflows: []api.NSXWorkflowStatus{{VDNName: "vdn-a"}},
			wantError: "incomplete workflow identity",
		},
		{
			name: "too many workflows",
			workflows: func() []api.NSXWorkflowStatus {
				workflows := make([]api.NSXWorkflowStatus, 1001)
				for i := range workflows {
					workflows[i] = api.NSXWorkflowStatus{
						VDNName:     "vdn-" + strconv.Itoa(i),
						WorkflowIDs: []string{"workflow-" + strconv.Itoa(i)},
					}
				}
				return workflows
			}(),
			wantError: "exceeds the workflow limit",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := vdnWorkflowIDs(test.workflows)
			require.ErrorContains(t, err, test.wantError)
		})
	}
}

func TestNamespaceCommitRejectsEmptyWorkflowListDuringPreflightAndResume(t *testing.T) {
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch"},
		Spec: api.NamespaceNetworkTransitionSpec{
			TransitionSpec: api.TransitionSpec{Action: api.ActionCommit},
			Namespaces:     []string{"tenant"},
		},
	}
	deleted := false
	handler := NamespaceCommitHandler{Workflows: workflowDeleterFunc(func(context.Context, string) error {
		deleted = true
		return nil
	})}

	for _, irreversibleAction := range []string{"", string(api.ActionCommit)} {
		t.Run("checkpoint="+irreversibleAction, func(t *testing.T) {
			status := &api.TransitionStatus{IrreversibleAction: irreversibleAction}
			req := Request{Stage: Namespaces, Object: batch, Action: api.ActionCommit, Status: status}
			_, err := handler.Reconcile(context.Background(), req)
			require.ErrorContains(t, err, "no recorded NSX workflows")
			require.False(t, deleted, "must not report success or delete anything without recorded workflows")
		})
	}
}

func TestNamespaceCommitCheckpointsBeforeDeletingRecordedWorkflows(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch"},
		Spec: api.NamespaceNetworkTransitionSpec{
			TransitionSpec: api.TransitionSpec{Action: api.ActionCommit},
			Namespaces:     []string{"tenant-a", "tenant-b"},
		},
		Status: &api.NamespaceNetworkTransitionStatus{NamespaceStatuses: []api.NamespaceStatus{{Name: "tenant-a", Phase: "Completed"}, {Name: "tenant-b", Phase: "Completed"}}},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(batch).Build()
	status := &api.TransitionStatus{
		NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "vdn-b", WorkflowIDs: []string{"workflow-b"}}, {VDNName: "vdn-a", WorkflowIDs: []string{"workflow-a"}}},
	}
	var deleted []string
	handler := NamespaceCommitHandler{Reader: reader, VerifyWorkflowCommit: verifiedWorkflowCommit, Workflows: workflowDeleterFunc(func(_ context.Context, id string) error {
		deleted = append(deleted, id)
		return nil
	})}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionCommit, Generation: 2, Status: status}
	result, err := handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeCheckpointIrreversible, result.Outcome)
	require.Empty(t, deleted, "preflight must return before the engine persists PONR")

	status.IrreversibleAction = string(api.ActionCommit)
	result, err = handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Equal(t, []string{"workflow-a", "workflow-b"}, deleted)
}

func TestNamespaceCommitRequiresLiveDependencyVerification(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch"},
		Spec:       api.NamespaceNetworkTransitionSpec{Namespaces: []string{"tenant"}},
		Status:     &api.NamespaceNetworkTransitionStatus{NamespaceStatuses: []api.NamespaceStatus{{Name: "tenant", Phase: "Completed"}}},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(batch).Build()
	deleted := 0
	handler := NamespaceCommitHandler{Reader: reader, Workflows: workflowDeleterFunc(func(context.Context, string) error {
		deleted++
		return nil
	})}
	status := &api.TransitionStatus{NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "vdn", WorkflowIDs: []string{"workflow"}}}}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionCommit, Generation: 2, Status: status}
	_, err := handler.Reconcile(ctx, req)
	require.ErrorIs(t, err, errWorkflowCommitVerificationUnavailable)
	require.ErrorAs(t, err, new(terminalFailure))
	require.Empty(t, status.IrreversibleAction)
	require.Zero(t, deleted)

	dependent := errors.New("backing is still needed by another consumer")
	handler.VerifyWorkflowCommit = func(context.Context, *api.NamespaceNetworkTransition, []string) error { return dependent }
	_, err = handler.Reconcile(ctx, req)
	require.ErrorIs(t, err, dependent)
	require.Empty(t, status.IrreversibleAction)
	require.Zero(t, deleted)

	handler.VerifyWorkflowCommit = verifiedWorkflowCommit
	result, err := handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeCheckpointIrreversible, result.Outcome)
	status.IrreversibleAction = string(api.ActionCommit)
	handler.VerifyWorkflowCommit = func(context.Context, *api.NamespaceNetworkTransition, []string) error { return dependent }
	_, err = handler.Reconcile(ctx, req)
	require.ErrorIs(t, err, dependent, "dependencies must be rechecked after the irreversible checkpoint")
	require.Zero(t, deleted)
	handler.VerifyWorkflowCommit = verifiedWorkflowCommit
	result, err = handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Equal(t, 1, deleted)
}

func TestNamespaceCommitFailureResumesWithSameWorkflowIdentities(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch"},
		Spec: api.NamespaceNetworkTransitionSpec{
			TransitionSpec: api.TransitionSpec{Action: api.ActionCommit},
			Namespaces:     []string{"tenant"},
		},
		Status: &api.NamespaceNetworkTransitionStatus{NamespaceStatuses: []api.NamespaceStatus{{Name: "tenant", Phase: "Completed"}}},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(batch).Build()
	status := &api.TransitionStatus{
		NSXWorkflows:       []api.NSXWorkflowStatus{{VDNName: "vdn-a", WorkflowIDs: []string{"workflow-a"}}, {VDNName: "vdn-b", WorkflowIDs: []string{"workflow-b"}}},
		IrreversibleAction: string(api.ActionCommit),
	}
	failure := errors.New("NSX temporarily unavailable")
	failSecond := true
	var calls []string
	handler := NamespaceCommitHandler{Reader: reader, VerifyWorkflowCommit: verifiedWorkflowCommit, Workflows: workflowDeleterFunc(func(_ context.Context, id string) error {
		calls = append(calls, id)
		if id == "workflow-b" && failSecond {
			return failure
		}
		return nil
	})}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionCommit, Generation: 2, Status: status}
	_, err := handler.Reconcile(ctx, req)
	require.ErrorIs(t, err, failure)
	require.Equal(t, string(api.ActionCommit), status.IrreversibleAction, "handler cannot clear the persisted point of no return")

	failSecond = false
	result, err := handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Equal(t, []string{"workflow-a", "workflow-b", "workflow-a", "workflow-b"}, calls, "retry uses the same persisted identities")
}

func TestNamespaceCommitRejectsSharedWorkflowAndIncompleteBatch(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch"},
		Spec: api.NamespaceNetworkTransitionSpec{
			TransitionSpec: api.TransitionSpec{Action: api.ActionCommit},
			Namespaces:     []string{"tenant"},
		},
		Status: &api.NamespaceNetworkTransitionStatus{NamespaceStatuses: []api.NamespaceStatus{{Name: "tenant", Phase: "Completed"}}},
	}
	shared := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "other-batch"},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"other"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "shared-vdn", WorkflowIDs: []string{"workflow-a", "workflow-c"}}},
		}},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(batch, shared).Build()
	deleted := 0
	handler := NamespaceCommitHandler{Reader: reader, VerifyWorkflowCommit: verifiedWorkflowCommit, Workflows: workflowDeleterFunc(func(context.Context, string) error { deleted++; return nil })}
	status := &api.TransitionStatus{NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "vdn-a", WorkflowIDs: []string{"workflow-a"}}}}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionCommit, Generation: 2, Status: status}
	_, err := handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "still referenced by namespace transition")
	require.Empty(t, status.IrreversibleAction)
	require.Zero(t, deleted)

	shared.Status.LastAction = api.ActionEvaluate
	shared.Status.RollbackComplete = true
	require.NoError(t, reader.Update(ctx, shared))
	result, err := handler.Reconcile(ctx, req)
	require.NoError(t, err, "a queued Execute must not retain a rolled-back workflow")
	require.Equal(t, OutcomeCheckpointIrreversible, result.Outcome)

	shared.Status.LastAction = api.ActionExecute
	shared.Status.ActionGeneration = 3
	shared.Status.RollbackComplete = false
	shared.Status.NSXWorkflows = []api.NSXWorkflowStatus{{VDNName: "vdn-b", WorkflowIDs: []string{"workflow-b"}}}
	require.NoError(t, reader.Update(ctx, shared))
	result, err = handler.Reconcile(ctx, req)
	require.NoError(t, err, "the current VDN workflow list contains no shared handle")
	require.Equal(t, OutcomeCheckpointIrreversible, result.Outcome)

	shared.Status.NSXWorkflows[0] = api.NSXWorkflowStatus{VDNName: "vdn-b", WorkflowID: "workflow-a"}
	require.NoError(t, reader.Update(ctx, shared))
	_, err = handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "still referenced by namespace transition", "a current shared handle must block Commit")

	batch.Status.NamespaceStatuses[0].Phase = "Failed"
	_, err = handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "has not completed verified network execution")
	require.Empty(t, status.IrreversibleAction)
	require.Zero(t, deleted)
}

func TestNamespaceBatchStillUsesWorkflow(t *testing.T) {
	base := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Generation: 4},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction:         api.ActionRollback,
			ActionState:        api.ActionStateRunning,
			Phase:              api.PhaseRollingBack,
			ActionGeneration:   4,
			ObservedGeneration: 4,
		}},
	}
	completedRollback := base.DeepCopy()
	completedRollback.Status.RollbackComplete = true
	completedRollback.Status.ActionState = api.ActionStateSucceeded
	completedRollback.Status.Phase = api.PhaseRolledBack
	evaluatingAfterRollback := completedRollback.DeepCopy()
	evaluatingAfterRollback.Spec.Action = api.ActionEvaluate
	evaluatingAfterRollback.Generation++
	newExecute := completedRollback.DeepCopy()
	newExecute.Spec.Action = api.ActionExecute
	newExecute.Generation++
	waitingExecute := completedRollback.DeepCopy()
	waitingExecute.Spec.Action = api.ActionExecute
	waitingExecute.Generation++
	waitingExecute.Status.LastAction = api.ActionEvaluate
	completedCommit := base.DeepCopy()
	completedCommit.Spec.Action = api.ActionCommit
	completedCommit.Status.LastAction = api.ActionCommit
	completedCommit.Status.IrreversibleAction = string(api.ActionCommit)
	completedCommit.Status.ActionState = api.ActionStateSucceeded
	completedCommit.Status.Phase = api.PhaseCommitted
	missingCommitCheckpoint := completedCommit.DeepCopy()
	missingCommitCheckpoint.Status.IrreversibleAction = ""

	for _, tc := range []struct {
		name  string
		batch *api.NamespaceNetworkTransition
		inUse bool
	}{
		{name: "rollback in progress", batch: base, inUse: true},
		{name: "verified rollback", batch: completedRollback, inUse: false},
		{name: "evaluate after rollback", batch: evaluatingAfterRollback, inUse: false},
		{name: "new execute after rollback", batch: newExecute, inUse: true},
		{name: "queued Execute with only a post-rollback Evaluate checkpoint", batch: waitingExecute, inUse: false},
		{name: "commit complete", batch: completedCommit, inUse: false},
		{name: "commit checkpoint missing", batch: missingCommitCheckpoint, inUse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.inUse, namespaceBatchStillUsesWorkflow(tc.batch))
		})
	}
}

func TestNamespaceCommitAcceptsVerifiedPlanCheckpoint(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	for _, tc := range []struct {
		name       string
		generation int64
		verified   bool
		wantIDs    []string
		wantError  bool
	}{
		{name: "reused backing", generation: 4, verified: true},
		{name: "grouped workflows", generation: 4, verified: true, wantIDs: []string{"group-a", "group-b"}},
		{name: "unverified", generation: 4, wantError: true},
		{name: "stale verification", generation: 2, verified: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := &api.NamespaceNetworkTransition{
				ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 5},
				Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionCommit}, Namespaces: []string{"tenant"}},
				Status: &api.NamespaceNetworkTransitionStatus{
					NamespaceStatuses: []api.NamespaceStatus{{Name: "tenant", Phase: "Completed"}},
				},
			}
			setWorkflowPlanCheckpoint(&batch.Status.TransitionStatus, tc.generation, tc.verified)
			if len(tc.wantIDs) != 0 {
				batch.Status.NSXWorkflows = []api.NSXWorkflowStatus{{VDNName: "vdn", WorkflowIDs: tc.wantIDs}}
			}
			h := NamespaceCommitHandler{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(batch).Build(), VerifyWorkflowCommit: verifiedWorkflowCommit}
			var deleted []string
			if len(tc.wantIDs) > 0 {
				h.Workflows = workflowDeleterFunc(func(_ context.Context, id string) error {
					deleted = append(deleted, id)
					return nil
				})
			}
			req := Request{Stage: Namespaces, Object: batch, Action: api.ActionCommit, Generation: batch.Generation, Status: &batch.Status.TransitionStatus}
			result, err := h.Reconcile(ctx, req)
			if tc.wantError {
				require.ErrorContains(t, err, "requires workflow preparation from the preceding Execute")
				return
			}
			require.NoError(t, err)
			require.Equal(t, OutcomeCheckpointIrreversible, result.Outcome)
			require.Empty(t, deleted)
			req.Status.IrreversibleAction = string(api.ActionCommit)
			result, err = h.Reconcile(ctx, req)
			require.NoError(t, err)
			require.Equal(t, OutcomeSucceeded, result.Outcome)
			require.Equal(t, tc.wantIDs, deleted)
		})
	}
}
