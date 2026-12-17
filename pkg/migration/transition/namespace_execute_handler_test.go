// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vmapi "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
	nsxapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/vdnmapping"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

type batchMappingFunc func(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error)

func (f batchMappingFunc) ReconcileBatchWithCheckpoint(ctx context.Context, uid types.UID, plans []vdnmapping.VDNPlan, checkpoint vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
	return f(ctx, uid, plans, checkpoint)
}

func TestNamespaceExecuteWaitsForReservationCoverageBeforeHandoff(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, api.AddToScheme, vpc.AddToScheme, netop.AddToScheme, vmapi.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	registerProviderSupervisorNamespaces(scheme)
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2}}
	batch.Spec.Action = api.ActionExecute
	batch.Spec.Namespaces = []string{"tenant", "second-tenant"}
	batch.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
		LastAction: api.ActionExecute, ActionGeneration: 2, ObservedGeneration: 2, ActionState: api.ActionStateRunning,
	}}
	plans := []vdnmapping.VDNPlan{{SourceName: "vdn"}}
	setWorkflowPlanCheckpoint(&batch.Status.TransitionStatus, batch.Generation, true)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "tenant", UID: "pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.10"}}
	tenant := newProviderFixture("tenant")
	second := newProviderFixture("second-tenant")
	tenant.useVDS()
	second.useVDS()

	var written []string
	interrupt := true
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch, pod).
		WithObjects(tenant.objects()...).WithObjects(second.objects()...).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetName() == second.ns.Name && interrupt {
				interrupt = false
				return apierrors.NewTimeoutError("simulated partial batch write", 0)
			}
			written = append(written, obj.GetName())
			return c.Patch(ctx, obj, patch, opts...)
		}}).Build()
	target := mappedNamespaceTarget()
	state := NamespaceCutoverState{Prepared: true, Frontend: reservation.VIPFrontend{VPCPath: testLBVPC},
		Targets: map[string]NamespaceVPCTarget{tenant.ns.Name: target, second.ns.Name: target}}
	handoffs := 0
	handler := NamespaceExecuteHandler{
		Staging: reservation.StagingObserver{Reader: kube},
		Writer:  kube,
		ApprovedPlans: func(context.Context, types.UID, int64) ([]vdnmapping.VDNPlan, error) {
			return plans, nil
		},
		Mappings: batchMappingFunc(func(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
			return map[string]vdnmapping.Preparation{"vdn": {Ready: true}}, nil
		}),
		ReadState: func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
			return state, nil
		},
		Cutover: handlerFunc(func(context.Context, Request) (Result, error) {
			handoffs++
			return Result{Outcome: OutcomeInProgress}, nil
		}),
	}
	engine := Engine{Enabled: true, Handlers: map[Key]Handler{{Namespaces, api.ActionExecute}: handler}}
	reconcile := func() (Result, error) {
		t.Helper()
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(batch), batch))
		req := Request{Stage: Namespaces, Object: batch, Action: api.ActionExecute, Generation: batch.Generation, Status: &batch.Status.TransitionStatus}
		result, err := engine.Reconcile(ctx, req)
		require.NoError(t, kube.Status().Update(ctx, batch))
		return result, err
	}
	result, err := reconcile()
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Empty(t, written)
	require.Empty(t, batch.Status.NamespaceStatuses)
	require.Equal(t, "ReservationsPending", meta.FindStatusCondition(batch.Status.Conditions, "StagedReservationsReady").Reason)

	require.NoError(t, kube.Delete(ctx, pod))
	unpersisted := batch.DeepCopy()
	unpersistedRequest := Request{Stage: Namespaces, Object: unpersisted, Action: api.ActionExecute, Generation: unpersisted.Generation, Status: &unpersisted.Status.TransitionStatus}
	_, err = handler.Reconcile(ctx, unpersistedRequest)
	require.NoError(t, err)
	require.True(t, namespaceSourceValidated(unpersisted.Status.Conditions, unpersisted.Generation))
	require.Empty(t, written, "a lost status write must never start the provider switch")
	result, err = reconcile()
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Empty(t, written, "source validation must be persisted before the first provider update")
	require.True(t, namespaceSourceValidated(batch.Status.Conditions, batch.Generation))
	result, err = reconcile()
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Equal(t, []string{tenant.ns.Name}, written)
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(tenant.supervisor), tenant.supervisor))
	require.Equal(t, map[string]any{"keep": "unchanged", "networking": map[string]any{
		"vpcNetworkConfig": map[string]any{"vpc": testTenantVPC, "sharedSubnets": []any{
			map[string]any{"name": "workload-network", "path": testTenantVPC + "/subnets/workload", "vmDefault": "True"},
		}},
	}}, tenant.supervisor.Object["spec"])

	require.NoError(t, kube.Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "post-switch", Namespace: tenant.ns.Name, UID: "new-pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.11"}}))
	blocked := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "before-switch", Namespace: second.ns.Name, UID: "pending-pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.12"}}
	require.NoError(t, kube.Create(ctx, blocked))
	_, err = reconcile()
	require.NoError(t, err)
	require.Equal(t, []string{tenant.ns.Name}, written, "a partial switch still gates untouched members")
	require.NoError(t, kube.Delete(ctx, blocked))
	_, err = reconcile()
	require.NoError(t, err)
	require.Equal(t, []string{tenant.ns.Name, second.ns.Name}, written, "retry only patches pending intent")
	require.Zero(t, handoffs)

	for _, fixture := range []providerFixture{tenant, second} {
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(fixture.settings), fixture.settings))
		fixture.settings.Provider = netop.NetworkProviderVPC
		fixture.settings.LegacyProvider = netop.NetworkProviderVSphereDistributed
		require.NoError(t, kube.Update(ctx, fixture.settings))
	}
	_, err = reconcile()
	require.NoError(t, err)
	require.Zero(t, handoffs, "the workload subnet mapping must also propagate")
	for _, fixture := range []providerFixture{tenant, second} {
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(fixture.nnc), fixture.nnc))
		fixture.nnc.Spec.VPCConfig.SharedSubnets = []netop.SharedSubnet{{Path: testTenantVPC + "/subnets/workload", Name: "workload-network", VMDefault: netop.SharedSubnetDefaultTrue}}
		require.NoError(t, kube.Update(ctx, fixture.nnc))
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(fixture.config), fixture.config))
		fixture.config.Spec.Subnets = []vpc.SharedSubnet{{Path: testTenantVPC + "/subnets/workload", Name: "workload-network", VMDefault: true}}
		require.NoError(t, kube.Update(ctx, fixture.config))
	}
	_, err = reconcile()
	require.NoError(t, err)
	require.Equal(t, 1, handoffs)
	require.True(t, meta.IsStatusConditionTrue(batch.Status.Conditions, api.ConditionNetworkProviderTransitioned))

	setWorkflowPlanCheckpoint(&batch.Status.TransitionStatus, batch.Generation, false)
	require.NoError(t, kube.Status().Update(ctx, batch))
	_, err = reconcile()
	require.ErrorContains(t, err, "without a live verified VDN checkpoint")
	require.Equal(t, 1, handoffs)
	setWorkflowPlanCheckpoint(&batch.Status.TransitionStatus, batch.Generation, true)
	require.NoError(t, kube.Status().Update(ctx, batch))

	state.Targets[tenant.ns.Name] = NamespaceVPCTarget{
		VPC:           testTenantVPC,
		SharedSubnets: []NamespaceSharedSubnet{{Name: "different", Path: testTenantVPC + "/subnets/different"}},
	}
	_, err = reconcile()
	require.ErrorContains(t, err, "differs from the approved target")
	require.True(t, meta.IsStatusConditionFalse(batch.Status.Conditions, api.ConditionNetworkProviderTransitioned))
	require.Len(t, written, 2)
	require.Equal(t, 1, handoffs)
}

func TestProviderChangesRejectsUncheckpointedVPC(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, netop.AddToScheme, vpc.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	registerProviderSupervisorNamespaces(scheme)
	fixture := newProviderFixture("tenant")
	fixture.supervisor.Object["spec"] = map[string]any{"networking": map[string]any{
		"vpcNetworkConfig": map[string]any{"vpc": testTenantVPC, "sharedSubnets": []any{
			map[string]any{"name": "workload-network", "path": testTenantVPC + "/subnets/workload", "vmDefault": "True"},
		}},
	}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fixture.objects()...).Build()
	batch := &api.NamespaceNetworkTransition{Spec: api.NamespaceNetworkTransitionSpec{Namespaces: []string{"tenant"}}}
	handler := NamespaceExecuteHandler{Staging: reservation.StagingObserver{Reader: kube}}
	targets := map[string]NamespaceVPCTarget{"tenant": mappedNamespaceTarget()}
	_, err := handler.providerChanges(t.Context(), batch, targets, false)
	require.ErrorContains(t, err, "without a verified source checkpoint")
	changes, err := handler.providerChanges(t.Context(), batch, targets, true)
	require.NoError(t, err)
	require.Empty(t, changes)
}

func TestNamespaceExecuteCheckpointsGroupedWorkflowsBeforeUsingThem(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	plans := []vdnmapping.VDNPlan{{SourceName: "first"}, {SourceName: "second"}}
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionGeneration: 2, ObservedGeneration: 2, ActionState: api.ActionStateRunning},
		},
	}
	batch.Spec.Action = api.ActionExecute
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch).Build()
	calls, approvalReads := 0, 0
	var approvalErr error
	h := NamespaceExecuteHandler{
		Staging: reservation.StagingObserver{Reader: kube},
		ApprovedPlans: func(_ context.Context, uid types.UID, evaluateGeneration int64) ([]vdnmapping.VDNPlan, error) {
			require.Equal(t, batch.UID, uid)
			require.EqualValues(t, 1, evaluateGeneration)
			approvalReads++
			return plans, approvalErr
		},
		Mappings: batchMappingFunc(func(_ context.Context, uid types.UID, _ []vdnmapping.VDNPlan, checkpoint vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
			calls++
			require.Equal(t, batch.UID, uid)
			first, err := checkpoint("shared-workflow")
			require.NoError(t, err)
			second, err := checkpoint("shared-workflow")
			require.NoError(t, err)
			require.Equal(t, calls > 1, first, "a workflow must be in the prior status before use")
			require.Equal(t, first, second)
			extra, err := checkpoint("extra-workflow")
			require.NoError(t, err)
			require.Equal(t, first, extra)
			return map[string]vdnmapping.Preparation{
				"first":  {Ready: first && extra, WorkflowIDs: map[string]string{"dvpg-a": "shared-workflow", "dvpg-b": "extra-workflow"}},
				"second": {Ready: second, WorkflowIDs: map[string]string{"dvpg-a": "shared-workflow"}},
			}, nil
		}),
	}
	ready, err := h.prepareMappings(ctx, batch, 2)
	require.NoError(t, err)
	require.False(t, ready)
	require.Zero(t, calls, "the readiness condition must be persisted before mapping calls")
	require.NoError(t, kube.Status().Update(ctx, batch))
	for i := range 3 {
		ready, err := h.prepareMappings(ctx, batch, 2)
		require.NoError(t, err)
		require.Equal(t, i == 2, ready)
		ids, readErr := vdnWorkflowIDs(batch.Status.NSXWorkflows)
		require.NoError(t, readErr)
		require.Equal(t, []string{"extra-workflow", "shared-workflow"}, ids)
		require.ElementsMatch(t, []api.NSXWorkflowStatus{
			{VDNName: "first", WorkflowIDs: []string{"extra-workflow", "shared-workflow"}},
			{VDNName: "second", WorkflowIDs: []string{"shared-workflow"}},
		}, batch.Status.NSXWorkflows)
		require.Equal(t, i > 0, meta.IsStatusConditionTrue(batch.Status.Conditions, workflowPlanCondition))
		require.NoError(t, kube.Status().Update(ctx, batch))
	}

	h.Mappings = batchMappingFunc(func(_ context.Context, _ types.UID, _ []vdnmapping.VDNPlan, checkpoint vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
		persisted, err := checkpoint("untracked-workflow")
		require.False(t, persisted)
		return nil, err
	})
	_, err = h.prepareMappings(ctx, batch, 2)
	require.ErrorContains(t, err, "not recorded in verified namespace preparation")
	ids, readErr := vdnWorkflowIDs(batch.Status.NSXWorkflows)
	require.NoError(t, readErr)
	require.Equal(t, []string{"extra-workflow", "shared-workflow"}, ids)
	require.True(t, meta.IsStatusConditionTrue(batch.Status.Conditions, workflowPlanCondition))

	approvalErr = errors.New("approved snapshot is unavailable")
	h.Mappings = batchMappingFunc(func(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
		t.Fatal("mapping preparation must wait for the exact approved snapshot")
		return nil, nil
	})
	_, err = h.prepareMappings(ctx, batch, 2)
	require.ErrorIs(t, err, approvalErr)
	require.Equal(t, 3, calls)
	require.Equal(t, 5, approvalReads, "each preparation retry must use the same approval key")
	ids, readErr = vdnWorkflowIDs(batch.Status.NSXWorkflows)
	require.NoError(t, readErr)
	require.Equal(t, []string{"extra-workflow", "shared-workflow"}, ids)
}

func TestNamespaceExecuteReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		checkpoint  int
		preparation error
		staging     error
		discovery   error
		wantReason  string
	}{
		{name: "initial checkpoint timeout", checkpoint: 1, wantReason: "ExecuteCheckpointCheckFailed"},
		{name: "preparation NSX outage", preparation: fmt.Errorf("checking fabric: %w", nsxapierrors.ServiceUnavailable{}), wantReason: "PreparationCheckFailed"},
		{name: "preparation NSX transport timeout", preparation: nsxutil.CreateTimeout("manager"), wantReason: "PreparationCheckFailed"},
		{name: "staging throttled", staging: apierrors.NewTooManyRequests("rate limited", 1), wantReason: "ReservationCheckFailed"},
		{name: "discovery timeout", discovery: context.DeadlineExceeded, wantReason: "ReservationCheckFailed"},
		{name: "final checkpoint timeout", checkpoint: 2, wantReason: "ExecuteCheckpointCheckFailed"},
		{name: "missing staging RBAC", staging: apierrors.NewForbidden(
			schema.GroupResource{Group: vpc.GroupVersion.Group, Resource: "subnetipreservations"}, "", errors.New("missing list permission")),
			wantReason: "ReservationCheckFailed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, api.AddToScheme, vpc.AddToScheme, netop.AddToScheme, vmapi.AddToScheme} {
				require.NoError(t, add(scheme))
			}
			batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2}}
			batch.Spec.Action = api.ActionExecute
			batch.Spec.Namespaces = []string{"tenant"}
			status := &api.TransitionStatus{LastAction: api.ActionExecute, ActionGeneration: 2, ObservedGeneration: 2, ActionState: api.ActionStateRunning}
			setWorkflowPlanCheckpoint(status, batch.Generation, true)
			batch.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: *status}
			checkpoints := 0
			registerProviderSupervisorNamespaces(scheme)
			tenant := newProviderFixture("tenant")
			tenant.useVDS()
			kube := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(batch).WithObjects(tenant.objects()...).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						switch obj.(type) {
						case *api.NamespaceNetworkTransition:
							checkpoints++
							if checkpoints == tc.checkpoint {
								return apierrors.NewTimeoutError("checkpoint read timed out", 0)
							}
						case *corev1.Namespace:
							if tc.discovery != nil {
								return tc.discovery
							}
						}
						return c.Get(ctx, key, obj, opts...)
					},
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*vpc.SubnetIPReservationList); ok && tc.staging != nil {
							return tc.staging
						}
						return c.List(ctx, list, opts...)
					},
				}).Build()
			handler := NamespaceExecuteHandler{
				Staging: reservation.StagingObserver{Reader: kube},
				ApprovedPlans: func(context.Context, types.UID, int64) ([]vdnmapping.VDNPlan, error) {
					return []vdnmapping.VDNPlan{{SourceName: "vdn"}}, nil
				},
				Mappings: batchMappingFunc(func(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
					return map[string]vdnmapping.Preparation{"vdn": {Ready: true}}, nil
				}),
				ReadState: func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
					return NamespaceCutoverState{Prepared: true, Frontend: reservation.VIPFrontend{VPCPath: testLBVPC},
						Targets: map[string]NamespaceVPCTarget{"tenant": mappedNamespaceTarget()}}, tc.preparation
				},
				Writer: kube,
				Cutover: handlerFunc(func(context.Context, Request) (Result, error) {
					t.Fatal("handed off despite a failed read")
					return Result{}, nil
				}),
			}
			engine := Engine{Enabled: true, Handlers: map[Key]Handler{{Namespaces, api.ActionExecute}: handler}}
			req := Request{Stage: Namespaces, Object: batch, Action: api.ActionExecute, Generation: batch.Generation, Status: status}
			result, err := engine.Reconcile(context.Background(), req)
			condition := meta.FindStatusCondition(status.Conditions, "StagedReservationsReady")
			require.NotNil(t, condition)
			require.Equal(t, tc.wantReason, condition.Reason)
			if apierrors.IsForbidden(tc.staging) {
				require.ErrorContains(t, err, "build/yaml/migration/rbac-staging")
				require.True(t, apierrors.IsForbidden(err))
				require.Equal(t, api.ActionStateFailed, status.ActionState)
				return
			}
			require.NoError(t, err)
			require.Equal(t, OutcomeInProgress, result.Outcome)
			require.Positive(t, result.RequeueAfter)
			require.Equal(t, api.ActionStateRunning, status.ActionState)
		})
	}
}
