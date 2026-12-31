/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

type workflowCleanupStub struct {
	check  func(string) (bool, error)
	delete func(string) error
}

type sourceVDNUnstructuredReader struct {
	client.Reader
	vdns map[string]*unstructured.Unstructured
}

func (r sourceVDNUnstructuredReader) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if vdn, ok := object.(*unstructured.Unstructured); ok && vdn.GetKind() == "VSphereDistributedNetwork" {
		stored, found := r.vdns[key.Name]
		if !found {
			return fmt.Errorf("source VDN %q not found", key.Name)
		}
		*vdn = *stored.DeepCopy()
		return nil
	}
	return r.Reader.Get(ctx, key, object, options...)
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
		wantIDs   []string
	}{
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
			name: "shared workflow ID",
			workflows: []api.NSXWorkflowStatus{
				{VDNName: "vdn-a", WorkflowID: "workflow-a"},
				{VDNName: "vdn-b", WorkflowID: "workflow-a"},
			},
			wantIDs: []string{"workflow-a"},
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
			ids, err := validateCommitWorkflowIDs(test.workflows)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
			} else {
				require.NoError(t, err)
				require.Equal(t, test.wantIDs, ids)
			}
		})
	}
}

func TestNamespaceCommitDeletesAllWorkflowsInOneReconcile(t *testing.T) {
	ctx := context.Background()
	var deleted []string
	f := newCommitFixture(t, workflowCleanupStub{
		check: func(string) (bool, error) { return true, nil },
		delete: func(id string) error {
			deleted = append(deleted, id)
			return nil
		},
	})
	f.checkpoint(t, ctx)

	result, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Equal(t, []string{"workflow-a", "workflow-b"}, deleted)
	require.Len(t, f.batch.Status.NSXWorkflows, 2)
}

func TestNamespaceCommitEmptyScope(t *testing.T) {
	ctx := context.Background()
	f := newCommitFixture(t, nil)
	f.batch.Status.NSXWorkflows = nil
	require.NoError(t, f.client.Status().Update(ctx, f.batch))
	f.checkpoint(t, ctx)

	result, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
}

func TestNamespaceCommitResumesEmptyWorkflowList(t *testing.T) {
	ctx := context.Background()
	f := newCommitFixture(t, nil)
	f.batch.Status.NSXWorkflows = nil
	f.batch.Status.IrreversibleAction = string(api.ActionCommit)
	require.NoError(t, f.client.Status().Update(ctx, f.batch))
	result, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
}

func TestNamespaceCommitRejectsInvalidReconcileRequest(t *testing.T) {
	for _, tc := range []struct {
		name      string
		mutate    func(*commitFixture, *Request)
		wantError string
	}{
		{name: "wrong stage", mutate: func(_ *commitFixture, req *Request) { req.Stage = Stage("unknown") }, wantError: "handler received"},
		{name: "wrong action", mutate: func(_ *commitFixture, req *Request) { req.Action = api.ActionExecute }, wantError: "handler received"},
		{name: "wrong object", mutate: func(_ *commitFixture, req *Request) { req.Object = &corev1.Namespace{} }, wantError: "requires a NamespaceNetworkTransition and status"},
		{name: "missing status", mutate: func(_ *commitFixture, req *Request) { req.Status = nil }, wantError: "requires a NamespaceNetworkTransition and status"},
		{name: "missing namespace status", mutate: func(f *commitFixture, _ *Request) { f.batch.Status = nil }, wantError: "requires per-Namespace execution status"},
		{name: "missing live reader", mutate: func(f *commitFixture, _ *Request) { f.handler.Reader = nil }, wantError: "requires a live reader"},
		{name: "missing workflow cleanup service", mutate: func(f *commitFixture, _ *Request) {
			f.handler.Workflows = nil
			f.batch.Status.NSXWorkflows = []api.NSXWorkflowStatus{{VDNName: "vdn", WorkflowID: "workflow"}}
		}, wantError: "NSX workflow deletion is unavailable"},
		{name: "unsupported irreversible action", mutate: func(f *commitFixture, req *Request) {
			f.batch.Status.IrreversibleAction = string(api.ActionExecute)
			req.Status.IrreversibleAction = string(api.ActionExecute)
		}, wantError: "cannot resume irreversible action"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCommitFixture(t, nil)
			f.batch.Status.NSXWorkflows = nil
			req := Request{Stage: Namespaces, Object: f.batch, Action: api.ActionCommit, Generation: f.batch.Generation, Status: &f.batch.Status.TransitionStatus}
			tc.mutate(&f, &req)
			_, err := f.handler.Reconcile(context.Background(), req)
			require.ErrorContains(t, err, tc.wantError)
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
	require.NoError(t, netop.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2},
		Spec: api.NamespaceNetworkTransitionSpec{
			TransitionSpec: api.TransitionSpec{Action: api.ActionCommit},
			Namespaces:     []string{"tenant"},
		},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{
				LastAction:         api.ActionCommit,
				ActionState:        api.ActionStateRunning,
				ActionGeneration:   2,
				ObservedGeneration: 2,
				Phase:              api.PhaseCommitting,
				NSXWorkflows: []api.NSXWorkflowStatus{
					{VDNName: "vdn-b", WorkflowID: "workflow-b"},
					{VDNName: "vdn-a", WorkflowID: "workflow-a"},
				},
			},
			NamespaceStatuses: []api.NamespaceStatus{{Name: "tenant", Phase: api.PhaseCompleted}},
		},
	}
	supervisor := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
		"metadata": map[string]interface{}{"name": "tenant", "uid": "supervisor-tenant"},
	}}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "tenant-uid"}}
	settings := &netop.NetworkSettings{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant"},
		Provider: netop.NetworkProviderVPC, LegacyProvider: netop.NetworkProviderVSphereDistributed}
	reader := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(batch).WithObjects(batch, supervisor, namespace, settings).Build()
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
	var deletes, checks []string
	f := newCommitFixture(t, workflowCleanupStub{
		check: func(id string) (bool, error) {
			checks = append(checks, id)
			return live[id], nil
		},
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
	checks = nil // Exclude the preflight GETs before the PONR was persisted.
	require.Empty(t, deletes)

	result, err := f.reconcile(ctx)
	require.ErrorIs(t, err, lostResponse)
	require.Empty(t, result.Outcome)
	require.Equal(t, []string{"workflow-a", "workflow-b"}, deletes)
	require.Equal(t, []string{"workflow-a", "workflow-b"}, checks)

	require.NoError(t, f.client.Get(ctx, client.ObjectKeyFromObject(f.batch), f.batch))
	result, err = f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Equal(t, []string{"workflow-a", "workflow-b", "workflow-a", "workflow-b"}, checks)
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
			f.batch.Status.NSXWorkflows = []api.NSXWorkflowStatus{{VDNName: "vdn-a", WorkflowID: "workflow-a"}}
			f.checkpoint(t, ctx)

			status := api.TransitionStatus{
				NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "shared-vdn", WorkflowID: "workflow-a"}},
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
			_, err := f.reconcile(ctx)
			require.ErrorContains(t, err, "still referenced")
			require.ErrorContains(t, err, consumer.GetName())
			require.Empty(t, deleted)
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

func TestWorkflowConsumersAllowsReadOnlyEvaluateWorkflows(t *testing.T) {
	ctx := context.Background()
	f := newCommitFixture(t, workflowCleanupStub{
		check:  func(string) (bool, error) { return true, nil },
		delete: func(string) error { t.Fatal("unexpected workflow deletion"); return nil },
	})
	other := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid"},
		Spec: api.NamespaceNetworkTransitionSpec{
			TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate},
			Namespaces:     []string{"other-namespace"},
		},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{
				LastAction:   api.ActionEvaluate,
				NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "other-vdn", WorkflowID: "other-workflow"}},
			},
		},
	}
	require.NoError(t, f.client.Create(ctx, other))
	other.Status = &api.NamespaceNetworkTransitionStatus{
		TransitionStatus: api.TransitionStatus{
			LastAction:   api.ActionEvaluate,
			NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "vdn-a", WorkflowID: "other-workflow"}},
		},
	}
	require.NoError(t, f.client.Status().Update(ctx, other))
	result, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeCheckpointIrreversible, result.Outcome)

	conflict := newCommitFixture(t, workflowCleanupStub{
		check:  func(string) (bool, error) { return true, nil },
		delete: func(string) error { t.Fatal("unexpected workflow deletion"); return nil },
	})
	other = &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid"},
		Spec: api.NamespaceNetworkTransitionSpec{
			TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate},
			Namespaces:     []string{"other-namespace"},
		},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction:   api.ActionEvaluate,
			NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "other-vdn", WorkflowID: "workflow-a"}},
		}},
	}
	require.NoError(t, conflict.client.Create(ctx, other))
	require.NoError(t, conflict.client.Status().Update(ctx, other))
	_, err = conflict.reconcile(ctx)
	require.ErrorContains(t, err, `workflow "workflow-a" is still referenced`)
}

func TestWorkflowConsumersAllowsReadOnlyEvaluate(t *testing.T) {
	ctx := context.Background()
	for _, lastAction := range []api.Action{"", api.ActionEvaluate} {
		t.Run(string(lastAction), func(t *testing.T) {
			f := newCommitFixture(t, workflowCleanupStub{
				check:  func(string) (bool, error) { return true, nil },
				delete: func(string) error { t.Fatal("unexpected workflow deletion"); return nil },
			})
			other := &api.NamespaceNetworkTransition{
				ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid"},
				Spec: api.NamespaceNetworkTransitionSpec{
					TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate},
					Namespaces:     []string{"other-namespace"},
				},
			}
			require.NoError(t, f.client.Create(ctx, other))
			other.Status = &api.NamespaceNetworkTransitionStatus{
				TransitionStatus: api.TransitionStatus{LastAction: lastAction},
			}
			require.NoError(t, f.client.Status().Update(ctx, other))
			result, err := f.reconcile(ctx)
			require.NoError(t, err)
			require.Equal(t, OutcomeCheckpointIrreversible, result.Outcome)
		})
	}
}

func TestWorkflowConsumersWaitingExecute(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, workflow string
		generation     int64
		wantErr        bool
	}{
		{"waiting", "other-workflow", 2, false},
		{"shared workflow", "workflow-a", 2, true},
		{"stale checkpoint", "other-workflow", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCommitFixture(t, workflowCleanupStub{check: func(string) (bool, error) { return true, nil }})
			other := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid", Generation: tc.generation}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}}}
			require.NoError(t, f.client.Create(ctx, other))
			other.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "vdn-a", WorkflowID: tc.workflow}}}}
			require.NoError(t, f.client.Status().Update(ctx, other))
			_, err := f.reconcile(ctx)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestIndependentBatchCanBeCheckedRejectsUnverifiableState(t *testing.T) {
	owner := &api.NamespaceNetworkTransition{
		Spec: api.NamespaceNetworkTransitionSpec{Namespaces: []string{"owner-ns"}},
	}
	base := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "peer", Generation: 1},
		Spec: api.NamespaceNetworkTransitionSpec{
			TransitionSpec: api.TransitionSpec{Action: api.ActionExecute},
			Namespaces:     []string{"peer-ns"},
		},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{
				LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded,
				ActionGeneration: 1, ObservedGeneration: 1, Phase: api.PhaseCompleted,
				NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "peer-vdn", WorkflowID: "peer-workflow"}},
			},
			NamespaceStatuses: []api.NamespaceStatus{{Name: "peer-ns", Phase: api.PhaseCompleted}},
		},
	}
	ownerVDNs := map[string]struct{}{"owner-vdn": {}}
	require.True(t, independentBatchCanBeChecked(owner, base, ownerVDNs), "a verified disjoint peer remains eligible for a live backing check")

	for _, tc := range []struct {
		name   string
		mutate func(*api.NamespaceNetworkTransition)
	}{
		{name: "missing status", mutate: func(peer *api.NamespaceNetworkTransition) { peer.Status = nil }},
		{name: "stale generation", mutate: func(peer *api.NamespaceNetworkTransition) { peer.Generation++ }},
		{name: "execute not successful", mutate: func(peer *api.NamespaceNetworkTransition) { peer.Status.ActionState = api.ActionStateRunning }},
		{name: "execute phase incomplete", mutate: func(peer *api.NamespaceNetworkTransition) { peer.Status.Phase = api.PhaseExecuting }},
		{name: "execute observed generation stale", mutate: func(peer *api.NamespaceNetworkTransition) { peer.Status.ObservedGeneration = 0 }},
		{name: "commit has wrong phase", mutate: func(peer *api.NamespaceNetworkTransition) {
			peer.Spec.Action = api.ActionCommit
			peer.Generation = 2
			peer.Status.ActionGeneration = 1
			peer.Status.ObservedGeneration = 2
			peer.Status.Phase = api.PhaseCommitting
		}},
		{name: "rollback irreversible", mutate: func(peer *api.NamespaceNetworkTransition) {
			peer.Spec.Action = api.ActionRollback
			peer.Status.LastAction = api.ActionRollback
			peer.Status.ActionState = api.ActionStateRunning
			peer.Status.Phase = api.PhaseRollingBack
			peer.Status.ActionGeneration = 1
			peer.Status.ObservedGeneration = 1
			peer.Status.IrreversibleAction = string(api.ActionCommit)
		}},
		{name: "empty namespace scope", mutate: func(peer *api.NamespaceNetworkTransition) { peer.Spec.Namespaces = nil }},
		{name: "unverified namespace", mutate: func(peer *api.NamespaceNetworkTransition) {
			peer.Status.NamespaceStatuses[0].Phase = api.PhaseExecuting
		}},
		{name: "overlapping namespace", mutate: func(peer *api.NamespaceNetworkTransition) { peer.Spec.Namespaces = []string{"owner-ns"} }},
		{name: "incomplete workflow identity", mutate: func(peer *api.NamespaceNetworkTransition) { peer.Status.NSXWorkflows[0].WorkflowID = "" }},
		{name: "shared vdn", mutate: func(peer *api.NamespaceNetworkTransition) { peer.Status.NSXWorkflows[0].VDNName = "owner-vdn" }},
		{name: "shared dhcp network", mutate: func(peer *api.NamespaceNetworkTransition) {
			peer.Spec.NetworkConfiguration = &api.NamespaceNetworkConfiguration{NamespaceDHCPNetworks: []api.DHCPNetworkConfiguration{{VDNName: "owner-vdn"}}}
		}},
		{name: "shared requested resource", mutate: func(peer *api.NamespaceNetworkTransition) {
			peer.Spec.NetworkConfiguration = &api.NamespaceNetworkConfiguration{ResourceNaming: &api.NamespaceResourceNaming{Networks: []api.VDNResourceNaming{{VDNName: "owner-vdn"}}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := base.DeepCopy()
			tc.mutate(peer)
			require.False(t, independentBatchCanBeChecked(owner, peer, ownerVDNs))
		})
	}
}

func TestCompletedIndependentBatchesCanCommitInEitherOrder(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	batch := func(name, namespace, vdn, workflow string) *api.NamespaceNetworkTransition {
		return &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name), Generation: 1}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{namespace}}, Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, ObservedGeneration: 1, Phase: api.PhaseCompleted, NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: vdn, WorkflowID: workflow}}}, NamespaceStatuses: []api.NamespaceStatus{{Name: namespace, Phase: api.PhaseCompleted}}}}
	}
	a := batch("a", "ns-a", "vdn-a", "workflow-a")
	b := batch("b", "ns-b", "vdn-b", "workflow-b")
	v1 := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn-a"}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "dvpg-1"}}
	v2 := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn-b"}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "dvpg-2"}}
	network := func(namespace, name, vdn string) *netop.Network {
		return &netop.Network{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: netop.NetworkSpec{
			Type:        netop.NetworkTypeVDS,
			ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: vdn},
		}}
	}
	networkA, networkB := network("ns-a", "network-a", "vdn-a"), network("ns-b", "network-b", "vdn-b")
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b, v1, v2, networkA, networkB).Build()
	require.NoError(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}))
	require.NoError(t, checkWorkflowConsumers(ctx, reader, b, []string{"workflow-b"}))
	b.Status.NSXWorkflows = nil
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b, v1, v2, networkA, networkB).Build()
	require.NoError(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}))
	b.Status.NSXWorkflows = []api.NSXWorkflowStatus{{VDNName: "vdn-b", WorkflowID: "workflow-b"}}
	v2.Spec.PortGroupID = "dvpg-1"
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b, v1, v2, networkA, networkB).Build()
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}), "share DVPG")
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, b, []string{"workflow-b"}), "share DVPG")
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b, v1, networkA, networkB).Build()
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}), "vdn-b")
	v2.Spec.PortGroupID = ""
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b, v1, v2, networkA, networkB).Build()
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}), "no available DVPG identity")
	b.Status.NSXWorkflows[0].VDNName = "vdn-a"
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(a, b).Build()
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, a, []string{"workflow-a"}), "VDN")
}

func TestCommitChecksIndependentRollbackConsumers(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	owner := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "owner", UID: "owner-uid"},
		Spec:       api.NamespaceNetworkTransitionSpec{Namespaces: []string{"owner-ns"}},
		Status:     &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "owner-vdn", WorkflowID: "owner-workflow"}}}},
	}
	peer := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "peer", UID: "peer-uid", Generation: 3},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}, Namespaces: []string{"peer-ns"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 2, ObservedGeneration: 2, Phase: api.PhaseCompleted,
			NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "peer-vdn", WorkflowID: "peer-workflow"}},
		}, NamespaceStatuses: []api.NamespaceStatus{{Name: "peer-ns", Phase: api.PhaseCompleted}}},
	}
	vdn := func(name, id string) *netop.VSphereDistributedNetwork {
		return &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: id}}
	}
	network := &netop.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "peer-ns", Name: "source"}, Spec: netop.NetworkSpec{
		Type: netop.NetworkTypeVDS, ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: "peer-vdn"},
	}}
	for _, tc := range []struct {
		name    string
		change  func(*api.NamespaceNetworkTransition, *netop.VSphereDistributedNetwork)
		wantErr string
	}{
		{name: "queued rollback"},
		{name: "blocked rollback", change: func(b *api.NamespaceNetworkTransition, _ *netop.VSphereDistributedNetwork) {
			b.Status.Phase = api.PhaseBlocked
			b.Status.ObservedGeneration = 3
		}},
		{name: "running rollback", change: func(b *api.NamespaceNetworkTransition, _ *netop.VSphereDistributedNetwork) {
			b.Status.LastAction = api.ActionRollback
			b.Status.ActionState = api.ActionStateRunning
			b.Status.ActionGeneration = 3
			b.Status.ObservedGeneration = 3
			b.Status.Phase = api.PhaseRollingBack
			b.Status.NamespaceStatuses[0].Phase = api.PhaseRollingBack
		}},
		{name: "failed rollback", change: func(b *api.NamespaceNetworkTransition, _ *netop.VSphereDistributedNetwork) {
			b.Status.LastAction = api.ActionRollback
			b.Status.ActionState = api.ActionStateFailed
			b.Status.ActionGeneration = 3
			b.Status.ObservedGeneration = 3
			b.Status.Phase = "Failed"
		}},
		{name: "stale rollback", change: func(b *api.NamespaceNetworkTransition, _ *netop.VSphereDistributedNetwork) {
			b.Status.LastAction = api.ActionRollback
			b.Status.ActionState = api.ActionStateRunning
			b.Status.Phase = api.PhaseRollingBack
		}, wantErr: "cannot verify shared workflow consumers"},
		{name: "shared workflow", change: func(b *api.NamespaceNetworkTransition, _ *netop.VSphereDistributedNetwork) {
			b.Status.NSXWorkflows[0].WorkflowID = "owner-workflow"
		}, wantErr: "still referenced"},
		{name: "shared vdn", change: func(b *api.NamespaceNetworkTransition, _ *netop.VSphereDistributedNetwork) {
			b.Status.NSXWorkflows[0].VDNName = "owner-vdn"
		}, wantErr: "VDN"},
		{name: "shared dvpg", change: func(_ *api.NamespaceNetworkTransition, v *netop.VSphereDistributedNetwork) {
			v.Spec.PortGroupID = "dvpg-owner"
		}, wantErr: "share DVPG"},
		{name: "overlapping namespace", change: func(b *api.NamespaceNetworkTransition, _ *netop.VSphereDistributedNetwork) {
			b.Spec.Namespaces = []string{"owner-ns"}
			b.Status.NamespaceStatuses[0].Name = "owner-ns"
		}, wantErr: "cannot verify shared workflow consumers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, otherVDN := peer.DeepCopy(), vdn("peer-vdn", "dvpg-peer")
			if tc.change != nil {
				tc.change(b, otherVDN)
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(owner, b, vdn("owner-vdn", "dvpg-owner"), otherVDN, network).Build()
			err := checkWorkflowConsumers(ctx, reader, owner, []string{"owner-workflow"})
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestCommitRechecksRollbackBackingAfterCheckpoint(t *testing.T) {
	ctx := context.Background()
	var deleted []string
	f := newCommitFixture(t, workflowCleanupStub{
		check:  func(string) (bool, error) { return true, nil },
		delete: func(id string) error { deleted = append(deleted, id); return nil },
	})
	peer := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "rollback-peer", UID: "peer-uid", Generation: 3},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}, Namespaces: []string{"peer-ns"}},
	}
	require.NoError(t, f.client.Create(ctx, peer))
	peer.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
		LastAction: api.ActionRollback, ActionState: api.ActionStateRunning, ActionGeneration: 3, ObservedGeneration: 3, Phase: api.PhaseRollingBack,
		NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "peer-vdn", WorkflowID: "peer-workflow"}},
	}}
	require.NoError(t, f.client.Status().Update(ctx, peer))
	for _, v := range []*netop.VSphereDistributedNetwork{
		{ObjectMeta: metav1.ObjectMeta{Name: "vdn-a"}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "dvpg-a"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "vdn-b"}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "dvpg-b"}},
		{ObjectMeta: metav1.ObjectMeta{Name: "peer-vdn"}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "dvpg-peer"}},
	} {
		require.NoError(t, f.client.Create(ctx, v))
	}
	require.NoError(t, f.client.Create(ctx, &netop.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "peer-ns", Name: "source"}, Spec: netop.NetworkSpec{
		Type: netop.NetworkTypeVDS, ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: "peer-vdn"},
	}}))
	f.checkpoint(t, ctx)
	var vdn netop.VSphereDistributedNetwork
	require.NoError(t, f.client.Get(ctx, client.ObjectKey{Name: "peer-vdn"}, &vdn))
	vdn.Spec.PortGroupID = "dvpg-a"
	require.NoError(t, f.client.Update(ctx, &vdn))
	_, err := f.reconcile(ctx)
	require.ErrorContains(t, err, "share DVPG")
	require.Empty(t, deleted)
	vdn.Spec.PortGroupID = "dvpg-peer"
	require.NoError(t, f.client.Update(ctx, &vdn))
	result, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Equal(t, []string{"workflow-a", "workflow-b"}, deleted)
}

func TestVerifyDistinctDVPGsUsesAllPortGroupIDs(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	other := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "other"},
		Spec:       api.NamespaceNetworkTransitionSpec{Namespaces: []string{"other-ns"}},
		Status:     &api.NamespaceNetworkTransitionStatus{},
	}
	network := &netop.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "other-ns", Name: "source"}, Spec: netop.NetworkSpec{
		Type:        netop.NetworkTypeVDS,
		ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: "vdn-other"},
	}}
	vdn := func(name, singular string, plural []string) *unstructured.Unstructured {
		object := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": netop.SchemeGroupVersion.String(),
			"kind":       "VSphereDistributedNetwork",
			"metadata":   map[string]interface{}{"name": name},
			"spec":       map[string]interface{}{},
		}}
		if singular != "" {
			_ = unstructured.SetNestedField(object.Object, singular, "spec", "portGroupID")
		}
		if plural != nil {
			values := make([]interface{}, len(plural))
			for i := range plural {
				values[i] = plural[i]
			}
			_ = unstructured.SetNestedSlice(object.Object, values, "spec", "portGroupIDs")
		}
		return object
	}
	for _, tc := range []struct {
		name           string
		owner          *unstructured.Unstructured
		other          *unstructured.Unstructured
		wantSharedDVPG bool
	}{
		{
			name:           "list-only backing is valid",
			owner:          vdn("vdn-owner", "", []string{"dvpg-owner"}),
			other:          vdn("vdn-other", "dvpg-other", nil),
			wantSharedDVPG: false,
		},
		{
			name:           "portGroupIDs overlap even when primary IDs differ",
			owner:          vdn("vdn-owner", "dvpg-owner-primary", []string{"dvpg-shared"}),
			other:          vdn("vdn-other", "dvpg-other-primary", []string{"dvpg-shared"}),
			wantSharedDVPG: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseReader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(network).Build()
			reader := sourceVDNUnstructuredReader{Reader: baseReader, vdns: map[string]*unstructured.Unstructured{
				tc.owner.GetName(): tc.owner,
				tc.other.GetName(): tc.other,
			}}
			err := verifyDistinctDVPGs(ctx, reader, map[string]struct{}{"vdn-owner": {}}, other)
			if tc.wantSharedDVPG {
				require.ErrorContains(t, err, "share DVPG")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestWorkflowConsumersFindsStaticNetworkVDN(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	owner := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "owner", UID: "owner-uid", Generation: 1},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"ns-owner"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, ObservedGeneration: 1, Phase: api.PhaseCompleted,
			NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "vdn-owner", WorkflowID: "workflow-shared"}},
		}, NamespaceStatuses: []api.NamespaceStatus{{Name: "ns-owner", Phase: api.PhaseCompleted}}},
	}
	other := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "other", UID: "other-uid", Generation: 1},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"ns-other"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, ObservedGeneration: 1, Phase: api.PhaseCompleted,
			NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "vdn-other", WorkflowID: "workflow-other"}},
		}, NamespaceStatuses: []api.NamespaceStatus{{Name: "ns-other", Phase: api.PhaseCompleted}}},
	}
	network := func(namespace, name, vdn string) *netop.Network {
		return &netop.Network{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: netop.NetworkSpec{
			Type:        netop.NetworkTypeVDS,
			ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: vdn},
		}}
	}
	vdn := func(name, portGroupID string) *netop.VSphereDistributedNetwork {
		return &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: portGroupID}}
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		owner, other,
		network("ns-owner", "owner-network", "vdn-owner"),
		network("ns-other", "other-network", "vdn-other"),
		network("ns-other", "static-network", "vdn-static"),
		vdn("vdn-owner", "dvpg-shared"), vdn("vdn-other", "dvpg-other"), vdn("vdn-static", "dvpg-shared"),
	).Build()
	require.ErrorContains(t, checkWorkflowConsumers(ctx, reader, owner, []string{"workflow-shared"}), "vdn-static")
}

func TestSourceVDNsForNamespacesSkipsVPCButRequiresVDS(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, netop.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{Spec: api.NamespaceNetworkTransitionSpec{Namespaces: []string{"tenant"}}}
	vds := &netop.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "source"}, Spec: netop.NetworkSpec{
		Type:        netop.NetworkTypeVDS,
		ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: "vdn-source"},
	}}
	vpc := &netop.Network{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "target"}, Spec: netop.NetworkSpec{Type: netop.NetworkTypeNSXTVPC}}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vds, vpc).Build()
	names, err := sourceVDNsForNamespaces(ctx, reader, batch)
	require.NoError(t, err)
	require.Equal(t, map[string]struct{}{"vdn-source": {}}, names)

	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(vpc).Build()
	_, err = sourceVDNsForNamespaces(ctx, reader, batch)
	require.ErrorContains(t, err, `namespace "tenant" has no source VDS Networks`)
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
	require.Equal(t, []string{"workflow-a", "workflow-b"}, deleted)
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
	req := Request{Stage: Namespaces, Object: f.batch, Action: api.ActionCommit, Generation: f.batch.Generation, Status: &f.batch.Status.TransitionStatus}
	live := f.batch.DeepCopy()
	live.Status.NSXWorkflows[0].WorkflowID = "replaced-id"
	require.NoError(t, f.client.Status().Update(ctx, live))

	_, err := f.handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "changed before workflow cleanup")
}

func TestNamespaceCommitResumesWithoutNamespaceAfterCheckpoint(t *testing.T) {
	ctx := context.Background()
	var deleted []string
	f := newCommitFixture(t, workflowCleanupStub{
		check:  func(string) (bool, error) { return true, nil },
		delete: func(id string) error { deleted = append(deleted, id); return nil },
	})
	f.checkpoint(t, ctx)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}}
	require.NoError(t, f.client.Delete(ctx, namespace))
	supervisor := &unstructured.Unstructured{}
	supervisor.SetAPIVersion("iaas.vmware.com/v1alpha2")
	supervisor.SetKind("SupervisorNamespace")
	supervisor.SetName("tenant")
	require.NoError(t, f.client.Delete(ctx, supervisor))

	result, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Equal(t, []string{"workflow-a", "workflow-b"}, deleted)
}

func TestNamespaceCommitRequiresLiveMigratedNamespaceBeforeCheckpoint(t *testing.T) {
	ctx := context.Background()
	for _, scenario := range []string{"provider not migrated", "namespace missing"} {
		t.Run(scenario, func(t *testing.T) {
			f := newCommitFixture(t, workflowCleanupStub{
				check:  func(string) (bool, error) { return true, nil },
				delete: func(string) error { t.Fatal("unexpected DELETE"); return nil },
			})
			var wantError string
			switch scenario {
			case "provider not migrated":
				var settings netop.NetworkSettings
				require.NoError(t, f.client.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: "default"}, &settings))
				settings.LegacyProvider = ""
				require.NoError(t, f.client.Update(ctx, &settings))
				wantError = "does not have effective VPC networking migrated from VDS"
			case "namespace missing":
				supervisor := &unstructured.Unstructured{}
				supervisor.SetAPIVersion("iaas.vmware.com/v1alpha2")
				supervisor.SetKind("SupervisorNamespace")
				supervisor.SetName("tenant")
				require.NoError(t, f.client.Delete(ctx, supervisor))
				wantError = "reading SupervisorNamespace"
			}
			result, err := f.reconcile(ctx)
			require.ErrorContains(t, err, wantError)
			require.Empty(t, result.Outcome)
			require.Empty(t, f.batch.Status.IrreversibleAction)
		})
	}
}

type supervisorVersionFallbackReader struct {
	client.Reader
	versions []string
}

func (r *supervisorVersionFallbackReader) Get(_ context.Context, key client.ObjectKey, object client.Object, _ ...client.GetOption) error {
	if supervisor, ok := object.(*unstructured.Unstructured); ok && supervisor.GetKind() == "SupervisorNamespace" {
		r.versions = append(r.versions, supervisor.GetAPIVersion())
		if supervisor.GetAPIVersion() == "iaas.vmware.com/v1alpha2" {
			return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "iaas.vmware.com", Kind: "SupervisorNamespace"}, SearchedVersions: []string{"v1alpha2"}}
		}
		supervisor.Object = map[string]interface{}{
			"apiVersion": "iaas.vmware.com/v1alpha1", "kind": "SupervisorNamespace",
			"metadata": map[string]interface{}{"name": key.Name, "uid": "supervisor-uid"},
		}
		return nil
	}
	if namespace, ok := object.(*corev1.Namespace); ok {
		namespace.Name = key.Name
		namespace.UID = "namespace-uid"
		return nil
	}
	return fmt.Errorf("unexpected object %T", object)
}

func TestReadCommitNamespaceFallsBackToOlderSupervisorVersion(t *testing.T) {
	reader := &supervisorVersionFallbackReader{}
	handler := NamespaceCommitHandler{Reader: reader}

	identity, err := handler.readCommitNamespace(context.Background(), "tenant")
	require.NoError(t, err)
	require.Equal(t, commitNamespaceIdentity{supervisor: "supervisor-uid", namespace: "namespace-uid"}, identity)
	require.Equal(t, []string{"iaas.vmware.com/v1alpha2", "iaas.vmware.com/v1alpha1"}, reader.versions)
}

func TestNamespaceCommitResumesLegacyPONRWithoutProgressStatus(t *testing.T) {
	ctx := context.Background()
	f := newCommitFixture(t, workflowCleanupStub{check: func(string) (bool, error) { return false, nil }})
	f.batch.Status.IrreversibleAction = string(api.ActionCommit)
	require.NoError(t, f.client.Status().Update(ctx, f.batch))

	result, err := f.reconcile(ctx)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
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
