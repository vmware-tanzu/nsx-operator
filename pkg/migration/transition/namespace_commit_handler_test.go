/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

type workflowCleanupStub struct {
	check  func(string) (bool, error)
	delete func(string) error
}

func (s workflowCleanupStub) CheckWorkflowForCommit(_ context.Context, id string) (bool, error) {
	return s.check(id)
}

func (s workflowCleanupStub) DeleteWorkflow(_ context.Context, id string) error {
	return s.delete(id)
}

func TestValidateCommitWorkflowIDs(t *testing.T) {
	ids, err := validateCommitWorkflowIDs([]api.NSXWorkflowStatus{
		{VDNName: "vdn-b", WorkflowID: "workflow-b"},
		{VDNName: "vdn-a", WorkflowID: "workflow-a"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"workflow-a", "workflow-b"}, ids)

	tests := []struct {
		name      string
		workflows []api.NSXWorkflowStatus
		wantError string
	}{
		{
			name:      "no recorded workflows",
			workflows: nil,
			wantError: "no recorded NSX workflows",
		},
		{
			name:      "missing VDN name",
			workflows: []api.NSXWorkflowStatus{{WorkflowID: "workflow-a"}},
			wantError: "incomplete workflow identity",
		},
		{
			name:      "missing workflow ID",
			workflows: []api.NSXWorkflowStatus{{VDNName: "vdn-a"}},
			wantError: "incomplete workflow identity",
		},
		{
			name: "duplicate workflow ID",
			workflows: []api.NSXWorkflowStatus{
				{VDNName: "vdn-a", WorkflowID: "workflow-a"},
				{VDNName: "vdn-b", WorkflowID: "workflow-a"},
			},
			wantError: "duplicate workflow ID",
		},
		{
			name: "too many workflows",
			workflows: func() []api.NSXWorkflowStatus {
				workflows := make([]api.NSXWorkflowStatus, 1001)
				for i := range workflows {
					workflows[i] = api.NSXWorkflowStatus{
						VDNName:    "vdn-" + strconv.Itoa(i),
						WorkflowID: "workflow-" + strconv.Itoa(i),
					}
				}
				return workflows
			}(),
			wantError: "exceeds the workflow limit",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := validateCommitWorkflowIDs(test.workflows)
			require.ErrorContains(t, err, test.wantError)
		})
	}
}

func TestNamespaceCommitRejectsEmptyWorkflowListDuringPreflightAndResume(t *testing.T) {
	handler := NamespaceCommitHandler{Workflows: workflowCleanupStub{}}
	for _, irreversibleAction := range []string{"", string(api.ActionCommit)} {
		t.Run("checkpoint="+irreversibleAction, func(t *testing.T) {
			status := &api.TransitionStatus{IrreversibleAction: irreversibleAction}
			req := Request{Stage: Namespaces, Object: &api.NamespaceNetworkTransition{}, Action: api.ActionCommit, Status: status}
			_, err := handler.Reconcile(context.Background(), req)
			require.ErrorContains(t, err, "no recorded NSX workflows")
		})
	}
}

type commitFixture struct {
	client  client.Client
	batch   *api.NamespaceNetworkTransition
	handler NamespaceCommitHandler
}

func newCommitFixture(t *testing.T, workflows WorkflowCleanup) commitFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2},
		Spec: api.NamespaceNetworkTransitionSpec{
			TransitionSpec: api.TransitionSpec{Action: api.ActionCommit},
			Namespaces:     []string{"tenant"},
		},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{
				LastAction:       api.ActionCommit,
				ActionState:      api.ActionStateRunning,
				ActionGeneration: 2,
				NSXWorkflows: []api.NSXWorkflowStatus{
					{VDNName: "vdn-b", WorkflowID: "workflow-b"},
					{VDNName: "vdn-a", WorkflowID: "workflow-a"},
				},
			},
			NamespaceStatuses: []api.NamespaceStatus{{Name: "tenant", Phase: api.PhaseCompleted}},
		},
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(batch).WithObjects(batch).Build()
	require.NoError(t, reader.Get(context.Background(), client.ObjectKeyFromObject(batch), batch))
	return commitFixture{client: reader, batch: batch, handler: NamespaceCommitHandler{Reader: reader, Workflows: workflows}}
}

func (f commitFixture) reconcile(ctx context.Context) (Result, error) {
	req := Request{Stage: Namespaces, Object: f.batch, Action: api.ActionCommit, Generation: f.batch.Generation, Status: &f.batch.Status.TransitionStatus}
	return f.handler.Reconcile(ctx, req)
}

func (f commitFixture) checkpoint(t *testing.T, ctx context.Context) {
	t.Helper()
	result, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeCheckpointIrreversible, result.Outcome)
	f.batch.Status.IrreversibleAction = string(api.ActionCommit)
	require.NoError(t, f.client.Status().Update(ctx, f.batch))
}

func TestNamespaceCommitCheckpointsAndResumesAfterLostDeleteResponse(t *testing.T) {
	ctx := context.Background()
	lostResponse := errors.New("lost delete response")
	live := map[string]bool{"workflow-a": true, "workflow-b": true}
	var deletes []string
	f := newCommitFixture(t, workflowCleanupStub{
		check: func(id string) (bool, error) { return live[id], nil },
		delete: func(id string) error {
			deletes = append(deletes, id)
			delete(live, id)
			if id == "workflow-b" {
				return lostResponse
			}
			return nil
		},
	})
	f.checkpoint(t, ctx)
	require.NotEmpty(t, f.batch.Status.Commit.WorkflowScopeDigest)
	require.Empty(t, deletes)

	result, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Contains(t, f.batch.Status.Commit.CompletedWorkflowIDs, "workflow-a")
	require.NoError(t, f.client.Status().Update(ctx, f.batch))

	_, err = f.reconcile(ctx)
	require.ErrorIs(t, err, lostResponse)
	require.NotContains(t, f.batch.Status.Commit.CompletedWorkflowIDs, "workflow-b")

	require.NoError(t, f.client.Get(ctx, client.ObjectKeyFromObject(f.batch), f.batch))
	result, err = f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Contains(t, f.batch.Status.Commit.CompletedWorkflowIDs, "workflow-b")
	require.Equal(t, []string{"workflow-a", "workflow-b"}, deletes)
}

func TestNamespaceCommitRechecksConsumersAfterCheckpoint(t *testing.T) {
	ctx := context.Background()
	for _, owner := range []string{"another namespace batch", "infrastructure"} {
		t.Run(owner, func(t *testing.T) {
			var deleted []string
			f := newCommitFixture(t, workflowCleanupStub{
				check:  func(string) (bool, error) { return true, nil },
				delete: func(id string) error { deleted = append(deleted, id); return nil },
			})
			f.checkpoint(t, ctx)
			result, err := f.reconcile(ctx)
			require.NoError(t, err)
			require.Equal(t, OutcomeInProgress, result.Outcome)
			require.NoError(t, f.client.Status().Update(ctx, f.batch))

			status := api.TransitionStatus{
				NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "shared-vdn", WorkflowID: "workflow-b"}},
			}
			var consumer client.Object
			switch owner {
			case "infrastructure":
				consumer = &api.ControlPlaneNetworkTransition{
					ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName},
					Status:     &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: status},
				}
			default:
				consumer = &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "other-batch", UID: "other-uid"}}
			}
			require.NoError(t, f.client.Create(ctx, consumer))
			if batch, ok := consumer.(*api.NamespaceNetworkTransition); ok {
				batch.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: status}
				require.NoError(t, f.client.Status().Update(ctx, batch))
			}
			_, err = f.reconcile(ctx)
			require.ErrorContains(t, err, "still referenced")
			require.ErrorContains(t, err, consumer.GetName())
			require.Equal(t, []string{"workflow-a"}, deleted)
		})
	}
}

func TestNamespaceCommitBlocksUnverifiedSharedConsumers(t *testing.T) {
	ctx := context.Background()
	var deleted []string
	f := newCommitFixture(t, workflowCleanupStub{check: func(string) (bool, error) { return true, nil }, delete: func(id string) error { deleted = append(deleted, id); return nil }})
	f.checkpoint(t, ctx)
	other := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid"}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"other-namespace"}}}
	require.NoError(t, f.client.Create(ctx, other))
	_, err := f.reconcile(ctx)
	require.ErrorContains(t, err, "cannot verify shared workflow consumers")
	require.Empty(t, deleted)
	other.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateRunning}}
	require.NoError(t, f.client.Status().Update(ctx, other))
	_, err = f.reconcile(ctx)
	require.ErrorContains(t, err, "cannot verify shared workflow consumers")
	require.Empty(t, deleted)
}

func TestCompletedIndependentBatchesCanCommitInEitherOrder(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	batch := func(name, namespace, vdn, workflow string) *api.NamespaceNetworkTransition {
		return &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Generation: 1}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{namespace}}, Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, Phase: api.PhaseCompleted, NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: vdn, WorkflowID: workflow}}}}}
	}
	a := batch("a", "ns-a", "vdn-a", "workflow-a")
	b := batch("b", "ns-b", "vdn-b", "workflow-b")
	v1 := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn-a"}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "dvpg-1"}}
	v2 := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn-b"}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "dvpg-2"}}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b, v1, v2).Build()
	require.NoError(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}))
	require.NoError(t, checkWorkflowConsumers(ctx, reader, b, []string{"workflow-b"}))
	v2.Spec.PortGroupID = "dvpg-1"
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b, v1, v2).Build()
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}), "share DVPG")
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, b, []string{"workflow-b"}), "share DVPG")
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b, v1).Build()
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}), "vdn-b")
	v2.Spec.PortGroupID = ""
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b, v1, v2).Build()
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}), "no available DVPG identity")
	b.Status.NSXWorkflows[0].VDNName = "vdn-a"
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b).Build()
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}), "VDN")
}

func TestNamespaceCommitAllowsMetadataOnlyChange(t *testing.T) {
	ctx := context.Background()
	var deleted []string
	f := newCommitFixture(t, workflowCleanupStub{check: func(string) (bool, error) { return true, nil }, delete: func(id string) error { deleted = append(deleted, id); return nil }})
	f.checkpoint(t, ctx)
	var live api.NamespaceNetworkTransition
	require.NoError(t, f.client.Get(ctx, client.ObjectKeyFromObject(f.batch), &live))
	live.Labels = map[string]string{"review": "approved"}
	require.NoError(t, f.client.Update(ctx, &live))
	_, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"workflow-a"}, deleted)
}

func TestNamespaceCommitRejectsInvalidPreflight(t *testing.T) {
	ctx := context.Background()
	var deleted []string
	f := newCommitFixture(t, workflowCleanupStub{
		check:  func(id string) (bool, error) { return id == "workflow-a", nil },
		delete: func(id string) error { deleted = append(deleted, id); return nil },
	})
	result, err := f.reconcile(ctx)
	require.ErrorContains(t, err, `workflow "workflow-b" is missing before the Commit checkpoint`)
	require.Empty(t, result.Outcome)
	require.Empty(t, f.batch.Status.IrreversibleAction)
	require.Nil(t, f.batch.Status.Commit)
	require.Empty(t, deleted)

	f.batch.Status.NamespaceStatuses[0].Phase = "Failed"
	require.NoError(t, f.client.Status().Update(ctx, f.batch))
	_, err = f.reconcile(ctx)
	require.ErrorContains(t, err, "has not completed verified network execution")
}

func TestNamespaceCommitRejectsChangedCleanupIntent(t *testing.T) {
	ctx := context.Background()
	f := newCommitFixture(t, workflowCleanupStub{check: func(string) (bool, error) { return true, nil }})
	f.checkpoint(t, ctx)
	f.batch.Status.NSXWorkflows[0].WorkflowID = "replaced-id"
	require.NoError(t, f.client.Status().Update(ctx, f.batch))

	_, err := f.reconcile(ctx)
	require.ErrorContains(t, err, "workflow identities differ from the persisted cleanup intent")
}

func TestNamespaceCommitUpgradesLegacyCheckpointBeforeResuming(t *testing.T) {
	ctx := context.Background()
	f := newCommitFixture(t, workflowCleanupStub{check: func(string) (bool, error) { return false, nil }})
	f.batch.Status.IrreversibleAction = string(api.ActionCommit)
	require.NoError(t, f.client.Status().Update(ctx, f.batch))

	result, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.NotEmpty(t, f.batch.Status.Commit.WorkflowScopeDigest)
	require.Empty(t, f.batch.Status.Commit.CompletedWorkflowIDs)
	require.NoError(t, f.client.Status().Update(ctx, f.batch))

	result, err = f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Contains(t, f.batch.Status.Commit.CompletedWorkflowIDs, "workflow-a")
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
		{name: "commit complete", batch: completedCommit, inUse: false},
		{name: "commit checkpoint missing", batch: missingCommitCheckpoint, inUse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.inUse, namespaceBatchStillUsesWorkflow(tc.batch))
		})
	}
}
