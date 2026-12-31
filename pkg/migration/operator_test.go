/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package migration

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/controllers"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/infrastructure"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
	migrationservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/migration"
)

func TestRegisterMigrationControllers(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		scheme := runtime.NewScheme()
		require.NoError(t, api.AddToScheme(scheme))
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		reader := fake.NewClientBuilder().WithScheme(scheme).Build()
		engine := &transition.Engine{Enabled: enabled}
		var registered []string
		require.NoError(t, registerControllers(c, reader, engine, nil, func(r *controllers.Reconciler) error {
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
		err := registerControllers(c, reader, engine, nil, func(*controllers.Reconciler) error { calls++; return failure })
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
	require.NoError(t, netop.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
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
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(append(commitNamespaceObjects("tenant"), batch, infra)...).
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
	require.Empty(t, workflow.deletes)
	workflow.checks = nil // Exclude preflight GETs before the PONR was persisted.

	deleteFailure := errors.New("workflow-b delete failed")
	workflow.deleteErrors = map[string]error{"workflow-b": deleteFailure}
	require.ErrorIs(t, reconcile(), deleteFailure)
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, api.PhaseCommitting, batch.Status.Phase)
	require.Equal(t, api.ActionStateFailed, batch.Status.ActionState)
	require.False(t, workflow.live["workflow-a"])
	require.True(t, workflow.live["workflow-b"])
	require.Equal(t, []string{"workflow-a", "workflow-b"}, workflow.deletes)
	require.Equal(t, []string{"workflow-a", "workflow-b"}, workflow.checks)

	delete(workflow.deleteErrors, "workflow-b")
	workflow.deleteAfterErrors = map[string]error{"workflow-b": errors.New("lost workflow-b delete response")}
	r.Engine = newEngine(c, workflow) // Resume from the persisted partial failure.
	require.ErrorContains(t, reconcile(), "lost workflow-b delete response")
	require.False(t, workflow.live["workflow-b"])
	require.Equal(t, []string{"workflow-a", "workflow-b", "workflow-a", "workflow-b"}, workflow.checks)
	require.Equal(t, []string{"workflow-a", "workflow-b", "workflow-b"}, workflow.deletes)
	require.NoError(t, c.Get(ctx, key, batch))
	workflow.deleteAfterErrors = nil
	rejectWrite = true
	require.ErrorIs(t, reconcile(), writeFailure) // All deletes complete but the success status write is lost.
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, api.ActionStateFailed, batch.Status.ActionState)
	require.Equal(t, []string{"workflow-a", "workflow-b", "workflow-a", "workflow-b", "workflow-a", "workflow-b"}, workflow.checks)
	rejectWrite = false
	r.Engine = newEngine(c, workflow) // Resume from the PONR and recheck every workflow.
	require.NoError(t, reconcile())
	require.NoError(t, c.Get(ctx, key, batch))
	require.Equal(t, api.PhaseCommitted, batch.Status.Phase)
	require.Equal(t, []string{"workflow-a", "workflow-b", "workflow-b"}, workflow.deletes)
	require.Equal(t, []string{"workflow-a", "workflow-b", "workflow-a", "workflow-b", "workflow-a", "workflow-b", "workflow-a", "workflow-b"}, workflow.checks)
}

type workflowForTest struct {
	live              map[string]bool
	checks            []string
	deletes           []string
	deleteErrors      map[string]error
	deleteAfterErrors map[string]error
}

func (w *workflowForTest) CheckWorkflowForCommit(_ context.Context, id string) (bool, error) {
	w.checks = append(w.checks, id)
	return w.live[id], nil
}

func (w *workflowForTest) DeleteWorkflow(_ context.Context, id string) error {
	w.deletes = append(w.deletes, id)
	if err := w.deleteErrors[id]; err != nil {
		return err
	}
	delete(w.live, id)
	if err := w.deleteAfterErrors[id]; err != nil {
		return err
	}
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

func TestSetupWithEvaluateHandlerOnlyReplacesInfrastructureEvaluate(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	mgr := testManager{client: kubeClient, reader: kubeClient}
	handler := &infrastructure.RuntimeEvaluateHandler{}
	require.ErrorContains(t, SetupWithEvaluateHandler(mgr, nil), "infrastructure Evaluate handler is required")

	var registered []transition.Stage
	require.NoError(t, setupWithEvaluateHandler(mgr, handler, func(r *controllers.Reconciler) error {
		require.Same(t, handler, r.Engine.Handlers[transition.Key{Stage: transition.Infrastructure, Action: api.ActionEvaluate}])
		require.IsType(t, transition.EvaluateInputs{}, r.Engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionEvaluate}])
		pipeline, ok := r.Engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionExecute}].(transition.NamespaceExecutePipeline)
		require.True(t, ok)
		require.IsType(t, transition.NamespaceTargetPlanGate{}, pipeline.Preparation.Target)
		require.IsType(t, namespaceMapping{}, pipeline.Preparation.Mappings)
		require.IsType(t, transition.NamespaceTransferObserver{}, pipeline.Cutover.Transfers)
		require.IsType(t, transition.NamespaceProviderCoordinator{}, pipeline.Cutover.Providers)
		if r.Stage == transition.Infrastructure {
			require.NotNil(t, r.EvaluateResources)
		} else {
			require.Nil(t, r.EvaluateResources)
		}
		registered = append(registered, r.Stage)
		return nil
	}))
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

func TestRegisteredCommitResumesWithoutNamespaceAfterCheckpoint(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 2},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionCommit}, Namespaces: []string{"missing"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionCommit, ActionState: api.ActionStateRunning, ActionGeneration: 2, ObservedGeneration: 2,
			Phase: api.PhaseCommitting, IrreversibleAction: string(api.ActionCommit),
			NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "network", WorkflowID: "workflow"}},
		}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch).Build()
	var deleted []string
	engine := newEngine(c, workflowDeleterForTest(func(_ context.Context, id string) error { deleted = append(deleted, id); return nil }))
	r := controllers.Reconciler{Client: c, APIReader: c, Engine: engine, Stage: transition.Namespaces}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "batch"}})
	require.NoError(t, err)
	require.Equal(t, []string{"workflow"}, deleted)
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "batch"}, batch))
	require.Equal(t, api.PhaseCommitted, batch.Status.Phase)

	// Before the irreversible checkpoint, a missing member must still block Commit.
	infra := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 1}, Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, Phase: api.PhaseInfraTransitionComplete, Conditions: []metav1.Condition{{Type: api.ConditionInfraTransitionComplete, Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}}
	before := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "before", Generation: 2}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionCommit}, Namespaces: []string{"missing"}}, Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionCommit, ActionState: api.ActionStateRunning, ActionGeneration: 2, ObservedGeneration: 2, Phase: api.PhaseCommitting, NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "network", WorkflowID: "workflow"}}}}}
	require.NoError(t, c.Create(ctx, infra))
	require.NoError(t, c.Create(ctx, before))
	_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "before"}})
	require.Error(t, err)
	require.Equal(t, []string{"workflow"}, deleted)
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "before"}, before))
	require.Equal(t, api.PhaseBlocked, before.Status.Phase)
	require.Equal(t, "NamespaceUnavailable", meta.FindStatusCondition(before.Status.Conditions, api.ConditionReady).Reason)
	require.Empty(t, before.Status.IrreversibleAction)
}

func commitNamespaceObjects(name string) []client.Object {
	vdnName := "vdn-" + strings.TrimPrefix(name, "ns-")
	supervisor := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
		"metadata": map[string]interface{}{"name": name, "uid": "supervisor-" + name},
	}}
	return []client.Object{
		supervisor,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("namespace-" + name)}},
		&netop.NetworkSettings{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: name}, Provider: netop.NetworkProviderVPC, LegacyProvider: netop.NetworkProviderVSphereDistributed},
		&netop.Network{ObjectMeta: metav1.ObjectMeta{Name: "source-vds", Namespace: name}, Spec: netop.NetworkSpec{
			Type:        netop.NetworkTypeVDS,
			ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: vdnName},
		}},
		&netop.Network{ObjectMeta: metav1.ObjectMeta{Name: "target-vpc", Namespace: name}, Spec: netop.NetworkSpec{
			Type: netop.NetworkTypeNSXTVPC,
		}},
	}
}

func TestRegisteredIndependentCommits(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		name := "sequential"
		if concurrent {
			name = "interleaved"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			require.NoError(t, netop.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			makeBatch := func(id string) *api.NamespaceNetworkTransition {
				return &api.NamespaceNetworkTransition{
					ObjectMeta: metav1.ObjectMeta{Name: id, UID: types.UID(id), Generation: 2},
					Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionCommit, SourceMode: "VSPHERE_VDS", TargetMode: "NSX_VPC"}, Namespaces: []string{"ns-" + id}},
					Status:     &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, ObservedGeneration: 1, Phase: api.PhaseCompleted, NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "vdn-" + id, WorkflowID: "workflow-" + id}}}, NamespaceStatuses: []api.NamespaceStatus{{Name: "ns-" + id, Phase: api.PhaseCompleted}}},
				}
			}
			a, b := makeBatch("a"), makeBatch("b")
			vdn := func(id string) *netop.VSphereDistributedNetwork {
				return &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn-" + id}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "dvpg-" + id}}
			}
			infra := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 1}, Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, Phase: api.PhaseInfraTransitionComplete, Conditions: []metav1.Condition{{Type: api.ConditionInfraTransitionComplete, Status: metav1.ConditionTrue}}}}}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(a, b).WithObjects(append(append(commitNamespaceObjects("ns-a"), commitNamespaceObjects("ns-b")...), a, b, vdn("a"), vdn("b"), infra)...).Build()
			w := &workflowForTest{live: map[string]bool{"workflow-a": true, "workflow-b": true}}
			r := &controllers.Reconciler{Client: c, APIReader: c, Engine: newEngine(c, w), Stage: transition.Namespaces}
			step := func(o client.Object) error {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(o)})
				return err
			}
			require.NoError(t, step(a))
			if concurrent {
				require.NoError(t, step(b))
				for i := 0; i < 2; i++ {
					require.NoError(t, step(a))
					require.NoError(t, step(b))
				}
				require.Equal(t, []string{"workflow-a", "workflow-b"}, w.deletes)
				for _, batch := range []*api.NamespaceNetworkTransition{a, b} {
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(batch), batch))
					require.Equal(t, api.PhaseCommitted, batch.Status.Phase)
				}
				return
			}
			require.NoError(t, step(a))
			require.NoError(t, step(a))
			require.NoError(t, step(b))
			require.NoError(t, step(b))
			require.NoError(t, step(b))
			require.Equal(t, []string{"workflow-a", "workflow-b"}, w.deletes)
		})
	}
}

func TestSharedNSXServiceWiredToHandlers(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	service := migrationservice.NewService()
	err := setupWithSharedNSX(testManager{client: c, reader: c}, &infrastructure.RuntimeEvaluateHandler{}, nil, service, func(r *controllers.Reconciler) error {
		require.Same(t, service, r.Engine.WorkflowDeleter)
		require.Same(t, service, r.Engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionCommit}].(*transition.NamespaceCommitHandler).Workflows)
		evaluate := r.Engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionEvaluate}].(transition.EvaluateInputs)
		require.Same(t, service, evaluate.Evaluator.(transition.NamespaceEvaluate).NSXService)
		require.IsType(t, inspection.Service{}, evaluate.Evaluator.(transition.NamespaceEvaluate).NamingInspector)
		if r.Stage == transition.Infrastructure {
			require.Same(t, service, r.Infrastructure.Projects)
		}
		return nil
	})
	require.NoError(t, err)
}
