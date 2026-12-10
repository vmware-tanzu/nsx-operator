/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package controllers

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
)

func TestReconcileStatus(t *testing.T) {
	for _, stage := range []transition.Stage{transition.Infrastructure, transition.Namespaces} {
		t.Run(string(stage), func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			infrastructure := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 1},
				Spec: api.ControlPlaneNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate}}}
			namespaces := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 1},
				Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate}, Namespaces: []string{"tenant"}}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(infrastructure, namespaces).WithObjects(infrastructure, namespaces).Build()
			r := Reconciler{Client: c, Engine: &transition.Engine{}, Stage: stage}
			name := api.ControlPlaneNetworkTransitionName
			var obj client.Object = &api.ControlPlaneNetworkTransition{}
			if stage == transition.Namespaces {
				name = "batch"
				obj = &api.NamespaceNetworkTransition{}
			}
			request := ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}
			_, err := r.Reconcile(context.Background(), request)
			require.NoError(t, err)
			require.NoError(t, c.Get(context.Background(), request.NamespacedName, obj))
			var status *api.TransitionStatus
			switch resource := obj.(type) {
			case *api.ControlPlaneNetworkTransition:
				status = &resource.Status.TransitionStatus
				require.Equal(t, infrastructure.Spec, resource.Spec)
			case *api.NamespaceNetworkTransition:
				status = &resource.Status.TransitionStatus
				require.Equal(t, namespaces.Spec, resource.Spec)
			}
			require.NotNil(t, status)
			require.Equal(t, "FeatureDisabled", meta.FindStatusCondition(status.Conditions, "Ready").Reason)
			version := obj.GetResourceVersion()
			_, err = r.Reconcile(context.Background(), request)
			require.NoError(t, err)
			require.NoError(t, c.Get(context.Background(), request.NamespacedName, obj))
			require.Equal(t, version, obj.GetResourceVersion(), "unchanged status must not produce a write loop")
			_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "deleted"}})
			require.NoError(t, err)
		})
	}
}

type workflowDeleteRecorder struct {
	deleted []string
}

func (recorder *workflowDeleteRecorder) DeleteWorkflow(_ context.Context, id string) error {
	recorder.deleted = append(recorder.deleted, id)
	return nil
}

func TestNamespaceWorkflowCleanupFinalizer(t *testing.T) {
	t.Run("adds finalizer before normal reconciliation", func(t *testing.T) {
		ctx := context.Background()
		scheme := runtime.NewScheme()
		require.NoError(t, api.AddToScheme(scheme))
		batch := &api.NamespaceNetworkTransition{
			ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 1},
			Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate}},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch).Build()
		r := Reconciler{Client: c, Engine: &transition.Engine{}, Stage: transition.Namespaces}
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: batch.Name}})
		require.NoError(t, err)
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: batch.Name}, batch))
		require.Contains(t, batch.Finalizers, api.NamespaceWorkflowCleanupFinalizer)
	})

	tests := []struct {
		name        string
		action      api.Action
		phase       string
		state       api.ActionState
		lastAction  api.Action
		workflows   []api.NSXWorkflowStatus
		wantDeleted []string
	}{
		{
			name:       "empty Evaluate checkpoint",
			action:     api.ActionEvaluate,
			workflows:  nil,
			lastAction: "",
		},
		{
			name:        "failed Evaluate deletes recorded workflow",
			action:      api.ActionEvaluate,
			phase:       api.PhaseEvaluationFailed,
			state:       api.ActionStateFailed,
			lastAction:  api.ActionEvaluate,
			workflows:   []api.NSXWorkflowStatus{{VDNName: "vdn-a", WorkflowID: "workflow-a"}},
			wantDeleted: []string{"workflow-a"},
		},
		{
			name:        "successful Evaluate deletes recorded workflow",
			action:      api.ActionEvaluate,
			phase:       api.PhaseEvaluated,
			state:       api.ActionStateSucceeded,
			lastAction:  api.ActionEvaluate,
			workflows:   []api.NSXWorkflowStatus{{VDNName: "vdn-a", WorkflowID: "workflow-a"}},
			wantDeleted: []string{"workflow-a"},
		},
		{
			name:       "successful Rollback retains recorded workflow",
			action:     api.ActionRollback,
			phase:      api.PhaseRolledBack,
			state:      api.ActionStateSucceeded,
			lastAction: api.ActionRollback,
			workflows:  []api.NSXWorkflowStatus{{VDNName: "vdn-a", WorkflowID: "workflow-a"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			deleting := metav1.NewTime(time.Now())
			batch := &api.NamespaceNetworkTransition{
				ObjectMeta: metav1.ObjectMeta{
					Name: "batch", Generation: 1, DeletionTimestamp: &deleting,
					Finalizers: []string{api.NamespaceWorkflowCleanupFinalizer},
				},
				Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: tc.action}},
				Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
					Phase: tc.phase, LastAction: tc.lastAction, ActionState: tc.state,
					ActionGeneration: 1, ObservedGeneration: 1, NSXWorkflows: tc.workflows,
				}},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch).Build()
			recorder := &workflowDeleteRecorder{}
			r := Reconciler{
				Client: c, Engine: &transition.Engine{WorkflowDeleter: recorder}, Stage: transition.Namespaces,
			}
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: batch.Name}})
			require.NoError(t, err)
			require.Equal(t, tc.wantDeleted, recorder.deleted)
			var persisted api.NamespaceNetworkTransition
			err = c.Get(ctx, types.NamespacedName{Name: batch.Name}, &persisted)
			if err == nil {
				require.NotContains(t, persisted.Finalizers, api.NamespaceWorkflowCleanupFinalizer)
			}
		})
	}
}

func TestNamespaceInfrastructureGate(t *testing.T) {
	for _, state := range []api.ActionState{"", api.ActionStateRunning, api.ActionStateFailed, api.ActionStateSucceeded} {
		ready := state == api.ActionStateSucceeded
		name := string(state)
		if name == "" {
			name = "missing status"
		}
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			infrastructure := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 3}}
			if state != "" {
				infrastructure.Status = &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{Phase: "InfraTransitionComplete", LastAction: api.ActionExecute, ActionState: state, ActionGeneration: 3,
					Conditions: []metav1.Condition{{Type: "InfraTransitionComplete", Status: metav1.ConditionTrue, Reason: "ActionCompleted", LastTransitionTime: metav1.Now()}}}}
			}
			batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 1}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate}}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(infrastructure, batch).Build()
			r := Reconciler{Client: c, Engine: &transition.Engine{Enabled: true}, Stage: transition.Namespaces}
			result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "batch"}})
			require.NoError(t, err)
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "batch"}, batch))
			reason := "InfrastructureNotReady"
			if ready {
				reason = "Stage1Incomplete"
			}
			require.Equal(t, reason, meta.FindStatusCondition(batch.Status.Conditions, "Ready").Reason)
			require.Positive(t, result.RequeueAfter)
		})
	}
}

func TestNamespaceExecuteValidatesMembersBeforeDispatch(t *testing.T) {
	ctx := context.Background()
	scheme := preflightTestScheme(t)
	infra := readyStage1Transition()
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 3},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"tenant"}},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded, ActionGeneration: 2},
		}}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "namespace-uid", Finalizers: []string{"test.example/retain"}}}
	deps := preflightDependencyObjects(false)
	objects := []client.Object{infra, batch, namespace}
	objects = append(objects, deps...)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(infra, batch).WithObjects(objects...).Build()
	key := types.NamespacedName{Name: batch.Name}
	calls := 0
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
		{Stage: transition.Namespaces, Action: api.ActionExecute}: actionHandlerFunc(func(_ context.Context, req transition.Request) (transition.Result, error) {
			calls++
			return transition.Result{Outcome: transition.OutcomeInProgress, RequeueAfter: time.Second}, nil
		}),
	}}
	r := Reconciler{Client: c, APIReader: c, Engine: engine, Stage: transition.Namespaces, TopologyDiscoverer: emptyTopologyDiscoverer()}

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "the first reconcile persists Running before dispatch")
	require.Zero(t, calls)
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, api.ActionExecute, batch.Status.LastAction)
	require.Equal(t, api.ActionStateRunning, batch.Status.ActionState)

	// The restarted controller re-reads the namespace members from the API.
	r = Reconciler{Client: c, APIReader: c, Engine: engine, Stage: transition.Namespaces, TopologyDiscoverer: emptyTopologyDiscoverer()}
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	// A deletion already admitted before protection must stop further dispatch.
	// The fake client bypasses admission to model that in-flight request.
	require.NoError(t, c.Delete(ctx, namespace))
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, "NamespaceTerminating", meta.FindStatusCondition(batch.Status.Conditions, api.ConditionBatchPreflight).Reason)
	require.Equal(t, 1, calls)

}

func TestNamespaceReadFailureIsReportedWithoutRunningCheckpoint(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	supervisorGVK := schema.GroupVersion{Group: "iaas.vmware.com", Version: "v1alpha2"}.WithKind("SupervisorNamespace")
	scheme.AddKnownTypeWithName(supervisorGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(supervisorGVK.GroupVersion().WithKind("SupervisorNamespaceList"), &unstructured.UnstructuredList{})
	infra := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 5},
		Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			Phase: "InfraTransitionComplete", LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 5,
			Conditions: []metav1.Condition{{Type: "InfraTransitionComplete", Status: metav1.ConditionTrue, Reason: "ActionCompleted", ObservedGeneration: 5}},
		}}}
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 3},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"tenant"}},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded, ActionGeneration: 2},
		}}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "namespace-uid"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(infra, batch).WithObjects(infra, batch, namespace).Build()
	calls := 0
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
		{Stage: transition.Namespaces, Action: api.ActionExecute}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
			calls++
			return transition.Result{Outcome: transition.OutcomeSucceeded}, nil
		}),
	}}
	r := Reconciler{Client: c, APIReader: c, Engine: engine, Stage: transition.Namespaces}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: batch.Name}})
	require.NoError(t, err)
	require.Zero(t, calls)
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: batch.Name}, batch))
	require.Equal(t, "Stage1CheckpointStale", meta.FindStatusCondition(batch.Status.Conditions, "Ready").Reason)
	require.Equal(t, api.ActionEvaluate, batch.Status.LastAction, "namespace read failure must not publish an Execute checkpoint")
}

func TestEvaluateFailurePersistsStatus(t *testing.T) {
	ctx := context.Background()
	scheme := preflightTestScheme(t)
	infra := readyStage1Transition()
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 4},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate}, Namespaces: []string{"tenant"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionEvaluate, ActionState: api.ActionStateRunning, ActionGeneration: 4,
		}}}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "namespace-uid"}}
	deps := preflightDependencyObjects(false)
	objects := []client.Object{infra, batch, namespace}
	objects = append(objects, deps...)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(infra, batch).WithObjects(objects...).Build()
	handlerErr := errors.New("evaluate backend failed")
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
		{Stage: transition.Namespaces, Action: api.ActionEvaluate}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
			return transition.Result{}, handlerErr
		}),
	}}
	r := Reconciler{Client: c, APIReader: c, Engine: engine, Stage: transition.Namespaces, TopologyDiscoverer: emptyTopologyDiscoverer()}
	key := types.NamespacedName{Name: batch.Name}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, api.ActionStateFailed, batch.Status.ActionState)
	require.Equal(t, "ActionFailed", meta.FindStatusCondition(batch.Status.Conditions, "Ready").Reason)
}

func TestCompletedNamespaceBatchPreserved(t *testing.T) {
	for _, tc := range []struct {
		name       string
		action     api.Action
		phase      string
		enabled    bool
		generation int64
		blocked    bool
	}{
		{"completed after finalization", api.ActionExecute, "Completed", true, 4, false},
		{"completed with feature disabled", api.ActionExecute, "Completed", false, 4, false},
		{"committed after finalization", api.ActionCommit, "Committed", true, 4, false},
		{"committed with feature disabled", api.ActionCommit, "Committed", false, 4, false},
		{"rolled back after finalization", api.ActionRollback, "RolledBack", true, 4, false},
		{"new generation still requires infrastructure", api.ActionExecute, "Completed", true, 5, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			condition := metav1.Condition{Type: "Ready", Status: metav1.ConditionTrue, Reason: "ActionCompleted", LastTransitionTime: metav1.Now()}
			infra := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 6},
				Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{Phase: "Finalized", LastAction: api.ActionFinalize, ActionState: api.ActionStateSucceeded, ActionGeneration: 6, Conditions: []metav1.Condition{condition}}}}
			batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: tc.generation},
				Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: tc.action}},
				Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
					Phase: tc.phase, LastAction: tc.action, ActionState: api.ActionStateSucceeded, ActionGeneration: 4, Conditions: []metav1.Condition{condition}},
					NamespaceStatuses: []api.NamespaceStatus{{Name: "tenant", Phase: tc.phase}}}}
			if tc.action == api.ActionCommit {
				batch.Status.IrreversibleAction = string(api.ActionCommit)
			}
			if tc.action == api.ActionRollback {
				batch.Status.RollbackComplete = true
				batch.Status.ObservedGeneration = tc.generation
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(infra, batch).Build()
			key := types.NamespacedName{Name: "batch"}
			require.NoError(t, c.Get(context.Background(), key, batch))
			previous := batch.DeepCopy()
			r := Reconciler{Client: c, Engine: &transition.Engine{Enabled: tc.enabled}, Stage: transition.Namespaces}
			result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.NoError(t, c.Get(context.Background(), key, batch))
			if tc.blocked {
				require.Positive(t, result.RequeueAfter)
				require.Equal(t, "InfrastructureNotReady", meta.FindStatusCondition(batch.Status.Conditions, "Ready").Reason)
			} else {
				require.Zero(t, result.RequeueAfter)
				require.Equal(t, previous.Status, batch.Status)
				require.Contains(t, batch.Finalizers, api.NamespaceWorkflowCleanupFinalizer)
			}
		})
	}
}

type actionHandlerFunc func(context.Context, transition.Request) (transition.Result, error)

func (f actionHandlerFunc) Reconcile(ctx context.Context, req transition.Request) (transition.Result, error) {
	return f(ctx, req)
}

func TestHandlerWaitsForPersistedCheckpoint(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	resource := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 3},
		Spec:   api.ControlPlaneNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}},
		Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded, ActionGeneration: 2}}}
	checkpointFailure := errors.New("status write failed")
	rejectCheckpoint := true
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(resource).WithObjects(resource).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if rejectCheckpoint {
				return checkpointFailure
			}
			return c.SubResource(subresource).Update(ctx, obj, opts...)
		}}).Build()
	calls := 0
	key := types.NamespacedName{Name: resource.Name}
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
		{Stage: transition.Infrastructure, Action: api.ActionExecute}: actionHandlerFunc(func(ctx context.Context, req transition.Request) (transition.Result, error) {
			calls++
			var persisted api.ControlPlaneNetworkTransition
			require.NoError(t, c.Get(ctx, key, &persisted))
			require.Equal(t, api.ActionExecute, persisted.Status.LastAction)
			require.Equal(t, api.ActionStateRunning, persisted.Status.ActionState)
			require.Equal(t, api.ActionExecute, req.Status.LastAction)
			require.Equal(t, api.ActionStateRunning, req.Status.ActionState)
			return transition.Result{Outcome: transition.OutcomeSucceeded}, nil
		}),
	}}
	reconcile := func() (ctrl.Result, error) {
		// Each call constructs a new controller to exercise restart recovery.
		r := Reconciler{Client: c, Engine: engine, Stage: transition.Infrastructure}
		return r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	}
	_, err := reconcile()
	require.ErrorIs(t, err, checkpointFailure)
	require.Zero(t, calls)
	require.NoError(t, c.Get(ctx, key, resource))
	require.Equal(t, api.ActionEvaluate, resource.Status.LastAction)
	require.Equal(t, api.ActionStateSucceeded, resource.Status.ActionState)

	rejectCheckpoint = false
	result, err := reconcile()
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Zero(t, calls)
	require.NoError(t, c.Get(ctx, key, resource))
	require.Equal(t, api.ActionExecute, resource.Status.LastAction)

	_, err = reconcile()
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.NoError(t, c.Get(ctx, key, resource))
	require.Equal(t, api.ActionStateSucceeded, resource.Status.ActionState)
	require.Equal(t, api.ActionExecute, resource.Status.LastAction)
}

func namespaceArbitrationClient(t *testing.T, batches ...*api.NamespaceNetworkTransition) client.Client {
	t.Helper()
	deps := preflightDependencyObjects(false)
	objects := []client.Object{readyStage1Transition(), deps[0], deps[2]}
	for _, batch := range batches {
		name := batch.Name
		batch.Spec.Namespaces = []string{name}
		settings := deps[3].(*unstructured.Unstructured).DeepCopy()
		settings.SetNamespace(name)
		objects = append(objects, batch, settings, newSupervisorNamespace(name, false),
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid")}})
	}
	return fake.NewClientBuilder().WithScheme(preflightTestScheme(t)).
		WithStatusSubresource(&api.NamespaceNetworkTransition{}).WithObjects(objects...).Build()
}

func TestParallelNamespaceExecuteRequestsAreSerialized(t *testing.T) {
	ctx := context.Background()
	makeBatch := func(name string) *api.NamespaceNetworkTransition {
		return &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 2},
			Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}},
			Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
				LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, Phase: api.PhaseEvaluated,
			}},
		}
	}
	first, second := makeBatch("batch-a"), makeBatch("batch-b")
	c := namespaceArbitrationClient(t, first, second)
	var handlerCalls atomic.Int32
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
		{Stage: transition.Namespaces, Action: api.ActionExecute}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
			handlerCalls.Add(1)
			return transition.Result{Outcome: transition.OutcomeInProgress, RequeueAfter: time.Second}, nil
		}),
	}}
	r := Reconciler{Client: c, Engine: engine, Stage: transition.Namespaces, TopologyDiscoverer: emptyTopologyDiscoverer()}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, name := range []string{first.Name, second.Name} {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			<-start
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
			assert.NoError(t, err)
		}(name)
	}
	close(start)
	wg.Wait()
	require.Zero(t, handlerCalls.Load(), "both requests must persist their arbitration result before any handler runs")
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: first.Name}, first))
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: second.Name}, second))
	require.Equal(t, api.ActionExecute, first.Status.LastAction, "stable first key must claim the Execute checkpoint")
	require.Equal(t, api.ActionStateRunning, first.Status.ActionState)
	require.Equal(t, api.ActionEvaluate, second.Status.LastAction, "the waiting request must not start Execute")
	require.Equal(t, "ExecuteInProgress", meta.FindStatusCondition(second.Status.Conditions, api.ConditionReady).Reason)

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: first.Name}})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.EqualValues(t, 1, handlerCalls.Load())
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: second.Name}})
	require.NoError(t, err)
	require.EqualValues(t, 1, handlerCalls.Load(), "the waiting request must remain blocked while the first Execute is active")
}

func TestNamespaceExecuteWaitsForVerifiedCommit(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	previouslyCompleted := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch-a", Generation: 2},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 2, ObservedGeneration: 2, Phase: api.PhaseCompleted,
		}}}
	current := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch-b", Generation: 2},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(previouslyCompleted, current).Build()
	r := Reconciler{Client: c}
	waiting, err := r.namespaceExecuteBlock(context.Background(), current)
	require.NoError(t, err)
	require.Contains(t, waiting, "batch-a")

	ctx := context.Background()
	previouslyCompleted.Spec.Action = api.ActionCommit
	require.NoError(t, c.Update(ctx, previouslyCompleted))
	previouslyCompleted.Status.LastAction = api.ActionCommit
	previouslyCompleted.Status.ActionState = api.ActionStateFailed
	previouslyCompleted.Status.IrreversibleAction = string(api.ActionCommit)
	previouslyCompleted.Status.Phase = api.PhaseCommitting
	require.NoError(t, c.Update(ctx, previouslyCompleted))
	waiting, err = r.namespaceExecuteBlock(ctx, current)
	require.NoError(t, err)
	require.Contains(t, waiting, "batch-a")

	previouslyCompleted.Status.ActionState = api.ActionStateSucceeded
	previouslyCompleted.Status.Phase = api.PhaseCommitted
	require.NoError(t, c.Update(ctx, previouslyCompleted))
	waiting, err = r.namespaceExecuteBlock(ctx, current)
	require.NoError(t, err)
	require.Empty(t, waiting)
}

func TestNamespaceEvaluateCanRunWhileExecuteWaitsForVerifiedRollback(t *testing.T) {
	ctx := context.Background()
	rollback := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch-a", Generation: 3},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionRollback, ActionState: api.ActionStateRunning, ActionGeneration: 3, Phase: api.PhaseRollingBack,
		}}}
	current := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch-b", Generation: 2},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, Phase: api.PhaseEvaluated,
		}}}
	c := namespaceArbitrationClient(t, rollback, current)
	var handlerCalls atomic.Int32
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
		{Stage: transition.Namespaces, Action: api.ActionEvaluate}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
			return transition.Result{Outcome: transition.OutcomeSucceeded}, nil
		}),
		{Stage: transition.Namespaces, Action: api.ActionRollback}: actionHandlerFunc(func(_ context.Context, req transition.Request) (transition.Result, error) {
			req.Object.(*api.NamespaceNetworkTransition).Status.RollbackComplete = true
			return transition.Result{Outcome: transition.OutcomeSucceeded}, nil
		}),
		{Stage: transition.Namespaces, Action: api.ActionExecute}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
			handlerCalls.Add(1)
			return transition.Result{Outcome: transition.OutcomeInProgress, RequeueAfter: time.Second}, nil
		}),
	}}
	r := Reconciler{Client: c, Engine: engine, Stage: transition.Namespaces, TopologyDiscoverer: emptyTopologyDiscoverer()}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: current.Name}}
	_, err := r.Reconcile(ctx, request)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, request.NamespacedName, current))
	require.Equal(t, api.PhaseEvaluated, current.Status.Phase, "an open batch does not block Evaluate")
	current.Spec.Action = api.ActionExecute
	current.Generation++
	require.NoError(t, c.Update(ctx, current))

	result, err := r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Zero(t, handlerCalls.Load(), "Execute must wait while another batch is rolling back")

	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: rollback.Name}, rollback))
	rollback.Status.Phase = api.PhaseRolledBack
	rollback.Status.ActionState = api.ActionStateSucceeded
	require.NoError(t, c.Status().Update(ctx, rollback))
	_, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Zero(t, handlerCalls.Load(), "a RolledBack phase without restoration proof must retain the slot")

	rollbackRequest := ctrl.Request{NamespacedName: types.NamespacedName{Name: rollback.Name}}
	_, err = r.Reconcile(ctx, rollbackRequest)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, rollbackRequest)
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, rollbackRequest.NamespacedName, rollback))
	require.True(t, rollback.Status.RollbackComplete, "the Rollback handler must re-verify older success records")
	_, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.EqualValues(t, 1, handlerCalls.Load(), "Execute may start after the previous batch completes Rollback")
}

func TestNamespaceRollbackWaitsForActiveExecute(t *testing.T) {
	ctx := context.Background()
	rollback := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch-b", Generation: 3},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateFailed, ActionGeneration: 2, Phase: api.PhaseFailed,
		}}}
	executing := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch-a", Generation: 2},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateRunning, ActionGeneration: 2, Phase: api.PhaseExecuting,
		}}}
	c := namespaceArbitrationClient(t, rollback, executing)
	var rollbackCalls atomic.Int32
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
		{Stage: transition.Namespaces, Action: api.ActionRollback}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
			rollbackCalls.Add(1)
			return transition.Result{Outcome: transition.OutcomeInProgress, RequeueAfter: time.Second}, nil
		}),
	}}
	r := Reconciler{Client: c, Engine: engine, Stage: transition.Namespaces, TopologyDiscoverer: emptyTopologyDiscoverer()}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: rollback.Name}}
	result, err := r.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Zero(t, rollbackCalls.Load(), "Rollback must wait while another batch is executing")
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: rollback.Name}, rollback))
	require.Equal(t, api.ActionExecute, rollback.Status.LastAction, "waiting must preserve the failed Execute checkpoint")
	require.Equal(t, "ExecuteInProgress", meta.FindStatusCondition(rollback.Status.Conditions, api.ConditionReady).Reason)

	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: executing.Name}, executing))
	executing.Status.LastAction = api.ActionExecute
	executing.Status.ActionState = api.ActionStateSucceeded
	executing.Status.Phase = api.PhaseCompleted
	require.NoError(t, c.Status().Update(ctx, executing))
	_, err = r.Reconcile(ctx, request) // Persist the Rollback checkpoint.
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, request) // Run the Rollback handler.
	require.NoError(t, err)
	require.Zero(t, rollbackCalls.Load(), "completed Execute retains the slot until Commit or Rollback")
}

func TestNamespaceExecuteExclusivityIgnoresControlPlaneTransition(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	infra := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 1},
		Spec: api.ControlPlaneNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}},
		Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateRunning, ActionGeneration: 1, Phase: api.PhaseExecuting,
		}}}
	current := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 2},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(infra, current).Build()
	r := Reconciler{Client: c}
	waiting, err := r.namespaceExecuteBlock(context.Background(), current)
	require.NoError(t, err)
	require.Empty(t, waiting)
}

func TestInfrastructureGateUsesSingleton(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	other := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "another-transition", Generation: 1},
		Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, Phase: "InfraTransitionComplete",
			Conditions: []metav1.Condition{{Type: "InfraTransitionComplete", Status: metav1.ConditionTrue, Reason: "ActionCompleted", LastTransitionTime: metav1.Now()}},
		}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(other).Build()
	r := Reconciler{Client: c}
	ready, err := r.infrastructureReady(context.Background())
	require.NoError(t, err)
	require.False(t, ready, "another successful transition must not satisfy the singleton dependency")
}

func TestNamespaceCommitCheckpointAndInfrastructureRecovery(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	supervisorGVK := schema.GroupVersion{Group: "iaas.vmware.com", Version: "v1alpha2"}.WithKind("SupervisorNamespace")
	scheme.AddKnownTypeWithName(supervisorGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(supervisorGVK.GroupVersion().WithKind("SupervisorNamespaceList"), &unstructured.UnstructuredList{})
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 5},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionCommit}, Namespaces: []string{"tenant"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 4, Phase: "Completed"},
		}}
	checkpointFailure := errors.New("status write failed")
	rejectCheckpoint := false
	supervisor := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace", "metadata": map[string]interface{}{"name": "tenant", "uid": "supervisor-uid"}}}
	supervisor.SetGroupVersionKind(supervisorGVK)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "namespace-uid"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch, namespace, supervisor).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if rejectCheckpoint {
				return checkpointFailure
			}
			return c.SubResource(subresource).Update(ctx, obj, opts...)
		}}).Build()
	key := types.NamespacedName{Name: batch.Name}
	calls := 0
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
		{Stage: transition.Namespaces, Action: api.ActionCommit}: actionHandlerFunc(func(ctx context.Context, req transition.Request) (transition.Result, error) {
			if req.Status.IrreversibleAction == "" {
				return transition.Result{Outcome: transition.OutcomeCheckpointIrreversible}, nil
			}
			calls++
			var persisted api.NamespaceNetworkTransition
			require.NoError(t, c.Get(ctx, key, &persisted))
			require.Equal(t, api.ActionCommit, persisted.Status.LastAction)
			require.Equal(t, api.ActionStateRunning, persisted.Status.ActionState)
			require.Equal(t, "Committing", persisted.Status.Phase)
			require.Equal(t, string(api.ActionCommit), persisted.Status.IrreversibleAction)
			return transition.Result{Outcome: transition.OutcomeSucceeded}, nil
		}),
	}}
	reconcile := func() (ctrl.Result, error) {
		r := Reconciler{Client: c, Engine: engine, Stage: transition.Namespaces}
		return r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	}
	_, err := reconcile()
	require.NoError(t, err)
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, "InfrastructureNotReady", meta.FindStatusCondition(batch.Status.Conditions, "Ready").Reason)
	require.Equal(t, api.ActionExecute, batch.Status.LastAction)
	require.Zero(t, calls)
	infra := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 3},
		Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 3, Phase: "InfraTransitionComplete",
			Conditions: []metav1.Condition{{Type: "InfraTransitionComplete", Status: metav1.ConditionTrue, Reason: "ActionCompleted", LastTransitionTime: metav1.Now()}},
		}}}
	require.NoError(t, c.Create(ctx, infra))
	rejectCheckpoint = true
	_, err = reconcile()
	require.ErrorIs(t, err, checkpointFailure)
	require.Zero(t, calls)
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, api.ActionExecute, batch.Status.LastAction)
	rejectCheckpoint = false
	result, err := reconcile()
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Zero(t, calls)
	rejectCheckpoint = true
	_, err = reconcile()
	require.ErrorIs(t, err, checkpointFailure)
	require.Zero(t, calls, "a failed PONR write must prevent irreversible work")
	require.NoError(t, c.Get(ctx, key, batch))
	require.Empty(t, batch.Status.IrreversibleAction)
	rejectCheckpoint = false
	_, err = reconcile()
	require.NoError(t, err)
	require.Zero(t, calls)
	// A later infrastructure change must not strand an irreversible batch commit.
	infra.Generation = 4
	infra.Spec.Action = api.ActionFinalize
	require.NoError(t, c.Update(ctx, infra))
	_, err = reconcile()
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, "Committed", batch.Status.Phase)
	require.True(t, meta.IsStatusConditionTrue(batch.Status.Conditions, "NamespaceMigrationCommitted"))
}

func TestInfrastructureDependencies(t *testing.T) {
	for _, tc := range []struct {
		name                string
		action, batchAction api.Action
		state               api.ActionState
		irreversible        api.Action
		rollbackComplete    bool
		stale, blocked      bool
		lastAction          api.Action
	}{
		{name: "finalize during execution", action: api.ActionFinalize, batchAction: api.ActionExecute, state: api.ActionStateRunning, blocked: true},
		{name: "finalize after cutover", action: api.ActionFinalize, batchAction: api.ActionExecute, state: api.ActionStateSucceeded, blocked: true},
		{name: "finalize during commit", action: api.ActionFinalize, batchAction: api.ActionCommit, state: api.ActionStateRunning, irreversible: api.ActionCommit, blocked: true},
		{name: "finalize during commit failure", action: api.ActionFinalize, batchAction: api.ActionCommit, state: api.ActionStateFailed, irreversible: api.ActionCommit, blocked: true},
		{name: "finalize stale commit", action: api.ActionFinalize, batchAction: api.ActionCommit, state: api.ActionStateSucceeded, irreversible: api.ActionCommit, stale: true, blocked: true},
		{name: "finalize after commit", action: api.ActionFinalize, batchAction: api.ActionCommit, state: api.ActionStateSucceeded, irreversible: api.ActionCommit},
		{name: "finalize after rollback", action: api.ActionFinalize, batchAction: api.ActionRollback, state: api.ActionStateSucceeded, rollbackComplete: true},
		{name: "finalize after rollback reopens evaluate", action: api.ActionFinalize, batchAction: api.ActionEvaluate, state: api.ActionStateSucceeded, rollbackComplete: true, stale: true},
		{name: "finalize blocks pending execute after rollback", action: api.ActionFinalize, batchAction: api.ActionExecute, state: api.ActionStateSucceeded, rollbackComplete: true, stale: true, lastAction: api.ActionEvaluate, blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			infra := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 5},
				Spec:   api.ControlPlaneNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: tc.action}},
				Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 4}}}
			lastAction := tc.lastAction
			if lastAction == "" {
				lastAction = tc.batchAction
			}
			batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 3},
				Spec:   api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: tc.batchAction}},
				Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: lastAction, ActionState: tc.state, ActionGeneration: 3, Phase: map[api.Action]string{api.ActionExecute: "Completed", api.ActionRollback: "RolledBack", api.ActionCommit: "Committed"}[lastAction], IrreversibleAction: string(tc.irreversible)}, RollbackComplete: tc.rollbackComplete}}
			if tc.stale {
				batch.Generation++
			}
			meta.SetStatusCondition(&infra.Status.Conditions, metav1.Condition{
				Type: "InfraTransitionComplete", Status: metav1.ConditionTrue,
				ObservedGeneration: 4, Reason: "CutoverVerified", Message: "Cutover verified",
				LastTransitionTime: metav1.NewTime(time.Unix(1700000000, 0)),
			})
			milestone := *meta.FindStatusCondition(infra.Status.Conditions, "InfraTransitionComplete")
			cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(infra, batch).WithObjects(infra, batch).Build()
			calls := 0
			engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{{Stage: transition.Infrastructure, Action: tc.action}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
				calls++
				return transition.Result{Outcome: transition.OutcomeInProgress}, nil
			})}}
			r := Reconciler{Client: cl, APIReader: cl, Engine: engine, Stage: transition.Infrastructure}
			for i := 0; i < 2; i++ {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: infra.Name}})
				require.NoError(t, err)
			}
			require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: infra.Name}, infra))
			if tc.blocked {
				require.Zero(t, calls)
				require.Equal(t, milestone, *meta.FindStatusCondition(infra.Status.Conditions, "InfraTransitionComplete"), "blocked requests must preserve the cutover milestone")
				require.Equal(t, api.ActionExecute, infra.Status.LastAction, "dependency rejection must precede action acceptance")
				require.Equal(t, "DependencyNotClosed", meta.FindStatusCondition(infra.Status.Conditions, "Ready").Reason)
			} else {
				require.Equal(t, 1, calls)
			}
		})
	}
}

func TestInfrastructureRollbackRejected(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	infra := &api.ControlPlaneNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 5},
		Spec:       api.ControlPlaneNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}},
		Status:     &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 4}},
	}
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "active-batch"},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateRunning}}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(infra).WithObjects(infra, batch).Build()
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
		{Stage: transition.Infrastructure, Action: api.ActionRollback}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
			t.Fatal("infrastructure rollback must never dispatch")
			return transition.Result{}, nil
		}),
	}}
	r := Reconciler{Client: cl, APIReader: cl, Engine: engine, Stage: transition.Infrastructure}
	for i := 0; i < 2; i++ {
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: infra.Name}})
		require.NoError(t, err)
	}
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: infra.Name}, infra))
	require.Equal(t, "InfrastructureRollbackUnsupported", meta.FindStatusCondition(infra.Status.Conditions, "Ready").Reason)
	require.Equal(t, api.ActionExecute, infra.Status.LastAction)
	require.Equal(t, api.ActionStateSucceeded, infra.Status.ActionState)
	require.EqualValues(t, 4, infra.Status.ActionGeneration)
}

func TestNamespaceRollbackRecoveryGate(t *testing.T) {
	for _, checkpoint := range []api.Action{"", api.ActionFinalize} {
		for _, state := range []api.ActionState{api.ActionStateRunning, api.ActionStateFailed} {
			t.Run(string(checkpoint)+"/"+string(state), func(t *testing.T) {
				ctx := context.Background()
				scheme := preflightTestScheme(t)
				infra := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName},
					Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateFailed, IrreversibleAction: string(checkpoint)}}}
				batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 3},
					Spec:   api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}, Namespaces: []string{"tenant"}},
					Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionRollback, ActionState: state, ActionGeneration: 3}}}
				networkSettings := &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "netoperator.vmware.com/v1alpha1", "kind": "NetworkSettings",
					"metadata": map[string]interface{}{"name": "default", "namespace": "tenant"},
					"provider": "vsphere-distributed",
				}}
				cl := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(
					infra, batch,
					&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "tenant-uid"}},
					newSupervisorNamespace("tenant", false), networkSettings,
				).Build()
				calls := 0
				e := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{{Stage: transition.Namespaces, Action: api.ActionRollback}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
					calls++
					return transition.Result{Outcome: transition.OutcomeSucceeded}, nil
				})}}
				r := Reconciler{Client: cl, Engine: e, Stage: transition.Namespaces, TopologyDiscoverer: emptyTopologyDiscoverer()}
				for i := 0; i < 2; i++ {
					_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "batch"}})
					require.NoError(t, err)
				}
				require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: "batch"}, batch))
				if checkpoint == "" {
					require.Equal(t, 1, calls)
					require.Equal(t, "RolledBack", batch.Status.Phase)
				} else {
					require.Zero(t, calls)
					require.Equal(t, "DependencyNotReady", meta.FindStatusCondition(batch.Status.Conditions, "Ready").Reason)
				}
			})
		}
	}
}

func TestPendingFinalizeDoesNotStrandNamespaceExecution(t *testing.T) {
	ctx := context.Background()
	infra := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 5},
		Spec: api.ControlPlaneNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionFinalize}},
		Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 4, ObservedGeneration: 4, Phase: "InfraTransitionComplete", Conditions: []metav1.Condition{{Type: "InfraTransitionComplete", Status: metav1.ConditionTrue, ObservedGeneration: 4}}},
			TargetNSXProjectPath: "orgs/default/projects/project-1", TargetLBProvider: api.LoadBalancerProvider("NSX_LB"),
			PrimaryVPCPath:      "orgs/default/projects/project-1/vpcs/primary",
			LoadBalancerVPCPath: "orgs/default/projects/project-1/vpcs/lb"}}
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 3},
		Spec:   api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"tenant"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateRunning, ActionGeneration: 3}}}
	objects := []client.Object{infra, batch, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "tenant-uid"}}}
	objects = append(objects, preflightDependencyObjects(false)...)
	cl := fake.NewClientBuilder().WithScheme(preflightTestScheme(t)).WithStatusSubresource(infra, batch).WithObjects(objects...).Build()
	calls := 0
	e := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{{Stage: transition.Namespaces, Action: api.ActionExecute}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
		calls++
		return transition.Result{Outcome: transition.OutcomeSucceeded}, nil
	})}}
	infraController := Reconciler{Client: cl, APIReader: cl, Engine: e, Stage: transition.Infrastructure}
	_, err := infraController.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: infra.Name}})
	require.NoError(t, err)
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: infra.Name}, infra))
	require.Equal(t, "Blocked", infra.Status.Phase)
	require.Equal(t, api.ActionExecute, infra.Status.LastAction)
	namespaceController := Reconciler{Client: cl, APIReader: cl, Engine: e, Stage: transition.Namespaces, TopologyDiscoverer: emptyTopologyDiscoverer()}
	_, err = namespaceController.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: batch.Name}})
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.NoError(t, cl.Get(ctx, types.NamespacedName{Name: batch.Name}, batch))
	require.Equal(t, "Completed", batch.Status.Phase)
}

// Generic readiness does not substitute for the design's infrastructure milestone.
func TestInfrastructureGateRequiresCutoverMilestone(t *testing.T) {
	for _, conditionType := range []string{"Ready", "InfraTransitionComplete"} {
		t.Run(conditionType, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			infra := &api.ControlPlaneNetworkTransition{
				ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 4},
				Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
					LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 4,
					Phase: "InfraTransitionComplete", Conditions: []metav1.Condition{{Type: conditionType, Status: metav1.ConditionTrue}},
				}},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(infra).Build()
			r := Reconciler{Client: c}
			ready, err := r.infrastructureReady(context.Background())
			require.NoError(t, err)
			require.Equal(t, conditionType == "InfraTransitionComplete", ready)
		})
	}
}

type failingReader struct {
	client.Client
	err error
}

func (c failingReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return c.err
}

func TestReconcilePropagatesReadErrors(t *testing.T) {
	failure := errors.New("API unavailable")
	r := &Reconciler{Client: failingReader{err: failure}, Engine: &transition.Engine{Enabled: true}, Stage: transition.Infrastructure}
	result, err := r.Reconcile(context.Background(), ctrl.Request{})
	require.ErrorIs(t, err, failure)
	require.Zero(t, result)
}

type namespaceGetFailureReader struct {
	client.Reader
	err error
}

func (r namespaceGetFailureReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Namespace); ok {
		return r.err
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestNamespaceReadFailurePreservesRunningPhase(t *testing.T) {
	ctx := context.Background()
	scheme := preflightTestScheme(t)
	infra := readyStage1Transition()
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 2}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"tenant"}}, Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateRunning, ActionGeneration: 2, ObservedGeneration: 2, Phase: api.PhaseExecuting}}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(append([]client.Object{infra, batch}, preflightDependencyObjects(false)...)...).Build()
	failure := errors.New("API timeout")
	reader := namespaceGetFailureReader{Reader: c, err: failure}
	calls := 0
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{{Stage: transition.Namespaces, Action: api.ActionExecute}: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
		calls++
		return transition.Result{}, nil
	})}}
	r := Reconciler{Client: c, APIReader: reader, Engine: engine, Stage: transition.Namespaces}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "batch"}})
	require.ErrorIs(t, err, failure)
	require.Zero(t, calls)
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "batch"}, batch))
	require.Equal(t, api.PhaseExecuting, batch.Status.Phase)
	require.Equal(t, api.ActionStateRunning, batch.Status.ActionState)
}
