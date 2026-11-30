/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package migration

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/controllers"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
)

func TestRegisterMigrationControllers(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		scheme := runtime.NewScheme()
		require.NoError(t, api.AddToScheme(scheme))
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		reader := fake.NewClientBuilder().WithScheme(scheme).Build()
		engine := &transition.Engine{Enabled: enabled}
		var registered []string
		require.NoError(t, registerControllers(c, reader, engine, func(r *controllers.Reconciler) error {
			require.Same(t, c, r.Client)
			require.Same(t, reader, r.APIReader)
			require.Same(t, engine, r.Engine)
			require.Equal(t, enabled, r.Engine.Enabled)
			switch r.Stage {
			case transition.Infrastructure:
				registered = append(registered, "controlplane")
			case transition.Namespaces:
				registered = append(registered, "namespace")
			default:
				t.Fatalf("unexpected stage: %s", r.Stage)
			}
			return nil
		}))
		require.Equal(t, []string{"controlplane", "namespace"}, registered)
		failure := errors.New("controller registration failed")
		calls := 0
		err := registerControllers(c, reader, engine, func(*controllers.Reconciler) error { calls++; return failure })
		require.ErrorIs(t, err, failure)
		require.Equal(t, 1, calls, "do not continue after failed registration")
	}
}

func TestNewEngineRegistersNamespaceCommitHandler(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	deler := workflowDeleterForTest(func(context.Context, string) error { return nil })
	engine := newEngine(reader, deler)
	commit := engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionCommit}]
	require.IsType(t, &transition.NamespaceCommitHandler{}, commit)
	require.NotContains(t, engine.Handlers, transition.Key{Stage: transition.Infrastructure, Action: api.ActionFinalize})
	require.NotContains(t, engine.Handlers, transition.Key{Stage: transition.Namespaces, Action: api.ActionRollback})
}

func TestRegisteredCommitRecoversFromPartialCleanup(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2},
		Spec: api.NamespaceNetworkTransitionSpec{
			TransitionSpec: api.TransitionSpec{Action: api.ActionCommit}, Namespaces: []string{"tenant"},
		},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{
				LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, Phase: api.PhaseCompleted,
				NSXWorkflows: []api.NSXWorkflowStatus{
					{VDNName: "vdn-a", WorkflowID: "workflow-a"},
					{VDNName: "vdn-b", WorkflowID: "workflow-b"},
				},
			},
			NamespaceStatuses: []api.NamespaceStatus{{Name: "tenant", Phase: api.PhaseCompleted}},
		},
	}
	infra := &api.ControlPlaneNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 1},
		Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, Phase: "InfraTransitionComplete",
			Conditions: []metav1.Condition{{Type: "InfraTransitionComplete", Status: metav1.ConditionTrue, Reason: "ActionCompleted"}},
		}},
	}
	writeFailure := errors.New("status write failed")
	rejectWrite := false
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch, infra).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if rejectWrite {
				return writeFailure
			}
			return c.SubResource(subresource).Update(ctx, obj, opts...)
		}}).Build()
	key := client.ObjectKeyFromObject(batch)
	workflow := &workflowForTest{live: map[string]bool{"workflow-a": true, "workflow-b": true}}
	r := &controllers.Reconciler{Client: c, APIReader: c, Engine: newEngine(c, workflow), Stage: transition.Namespaces}
	reconcile := func() error {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		return err
	}
	require.NoError(t, reconcile()) // Persist the requested action.
	rejectWrite = true
	require.ErrorIs(t, reconcile(), writeFailure) // Lose the irreversible checkpoint write.
	require.Empty(t, workflow.deletes)
	rejectWrite = false
	require.NoError(t, reconcile())
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, string(api.ActionCommit), batch.Status.IrreversibleAction)
	require.NotEmpty(t, batch.Status.Commit.WorkflowScopeDigest)
	require.Empty(t, workflow.deletes)

	require.NoError(t, reconcile())
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, api.PhaseCommitting, batch.Status.Phase)
	require.Equal(t, []string{"workflow-a"}, batch.Status.Commit.CompletedWorkflowIDs)
	require.Equal(t, []string{"workflow-a"}, workflow.deletes)

	deleteFailure := errors.New("workflow-b delete failed")
	workflow.deleteErrors = map[string]error{"workflow-b": deleteFailure}
	require.ErrorIs(t, reconcile(), deleteFailure)
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, api.PhaseCommitting, batch.Status.Phase)
	require.Equal(t, api.ActionStateFailed, batch.Status.ActionState)
	require.Equal(t, []string{"workflow-a"}, batch.Status.Commit.CompletedWorkflowIDs)
	require.True(t, workflow.live["workflow-b"])
	require.Equal(t, []string{"workflow-a", "workflow-b"}, workflow.deletes)

	delete(workflow.deleteErrors, "workflow-b")
	r.Engine = newEngine(c, workflow) // Resume from the persisted partial failure.
	rejectWrite = true
	require.ErrorIs(t, reconcile(), writeFailure) // B is gone, but its outcome was not persisted.
	require.False(t, workflow.live["workflow-b"])
	require.Equal(t, []string{"workflow-a", "workflow-b", "workflow-b"}, workflow.deletes)
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, []string{"workflow-a"}, batch.Status.Commit.CompletedWorkflowIDs)
	rejectWrite = false
	r.Engine = newEngine(c, workflow) // Resume from stored status with a new engine instance.
	require.NoError(t, reconcile())
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, api.PhaseCommitted, batch.Status.Phase)
	require.Equal(t, []string{"workflow-a", "workflow-b"}, batch.Status.Commit.CompletedWorkflowIDs)
	require.Equal(t, []string{"workflow-a", "workflow-b", "workflow-b"}, workflow.deletes)
}

type workflowForTest struct {
	live         map[string]bool
	deletes      []string
	deleteErrors map[string]error
}

func (w *workflowForTest) CheckWorkflowForCommit(_ context.Context, id string) (bool, error) {
	return w.live[id], nil
}

func (w *workflowForTest) DeleteWorkflow(_ context.Context, id string) error {
	w.deletes = append(w.deletes, id)
	if err := w.deleteErrors[id]; err != nil {
		return err
	}
	delete(w.live, id)
	return nil
}

func TestSetupWithManagerWiresReaderClientAndEngine(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	mgr := testManager{client: c, reader: reader}
	var registered []transition.Stage

	err := setupWithManager(mgr, func(r *controllers.Reconciler) error {
		require.Same(t, c, r.Client)
		require.Same(t, reader, r.APIReader)
		require.True(t, r.Engine.Enabled)
		handler, ok := r.Engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionCommit}].(*transition.NamespaceCommitHandler)
		require.True(t, ok)
		require.Same(t, reader, handler.Reader)
		require.NotNil(t, handler.Workflows)
		registered = append(registered, r.Stage)
		return nil
	})

	require.NoError(t, err)
	require.Equal(t, []transition.Stage{transition.Infrastructure, transition.Namespaces}, registered)
}

type testManager struct {
	ctrl.Manager
	client client.Client
	reader client.Reader
}

func (m testManager) GetClient() client.Client { return m.client }

func (m testManager) GetAPIReader() client.Reader { return m.reader }

type workflowDeleterForTest func(context.Context, string) error

func (workflowDeleterForTest) CheckWorkflowForCommit(context.Context, string) (bool, error) {
	return true, nil
}

func (f workflowDeleterForTest) DeleteWorkflow(ctx context.Context, id string) error {
	return f(ctx, id)
}
