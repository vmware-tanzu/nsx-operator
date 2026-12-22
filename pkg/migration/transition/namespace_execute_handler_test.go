// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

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
	readySince := time.Now().Add(-time.Second)
	check := ExpectedCutoverCheck{
		Key:      CutoverCheckKey{Kind: VMInterfaceAttachment, Resource: client.ObjectKey{Namespace: tenant.ns.Name, Name: "vm"}, ResourceUID: "vm-uid", Path: "eth0"},
		Endpoint: CutoverEndpoint{Backing: "/subnets/workload/ports/vm"},
	}
	var observations []CutoverObservation
	handler := NamespaceExecuteHandler{
		Staging: reservation.StagingObserver{Reader: kube},
		Writer:  kube,
		ReadState: func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
			return state, nil
		},
		WorkloadInventory: func(_ context.Context, operation CutoverOperation) (WorkloadHandoffInventory, error) {
			return WorkloadHandoffInventory{Operation: operation, Complete: true}, nil
		},
		Cutover: CutoverVerificationHandler{
			Cutover: handlerFunc(func(context.Context, Request) (Result, error) {
				handoffs++
				return Result{Outcome: OutcomeSucceeded}, nil
			}),
			Read: func(_ context.Context, operation CutoverOperation) (CutoverVerificationState, error) {
				return CutoverVerificationState{Operation: operation, InventoryReady: true, ReadySince: readySince,
					Expected: []ExpectedCutoverCheck{check}, Observations: observations}, nil
			},
			MaxAge: time.Minute,
		},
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
	unconfigured := handler
	unconfigured.Cutover.Read = nil
	_, err := unconfigured.Reconcile(ctx, Request{
		Stage: Namespaces, Object: batch, Action: api.ActionExecute, Generation: batch.Generation, Status: &batch.Status.TransitionStatus,
	})
	require.ErrorContains(t, err, "evidence reader")
	require.Empty(t, written)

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
	result, err = reconcile()
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Equal(t, 1, handoffs)
	require.True(t, meta.IsStatusConditionTrue(batch.Status.Conditions, api.ConditionNetworkProviderTransitioned))
	require.Equal(t, "EvidenceMissing", meta.FindStatusCondition(batch.Status.Conditions, conditionCutoverVerified).Reason)

	state.Targets[tenant.ns.Name] = NamespaceVPCTarget{
		VPC:           testTenantVPC,
		SharedSubnets: []NamespaceSharedSubnet{{Name: "different", Path: testTenantVPC + "/subnets/different"}},
	}
	_, err = reconcile()
	require.ErrorContains(t, err, "differs from the approved target")
	require.True(t, meta.IsStatusConditionFalse(batch.Status.Conditions, api.ConditionNetworkProviderTransitioned))
	require.Len(t, written, 2)
	require.Equal(t, 1, handoffs)

	state.Targets[tenant.ns.Name] = target
	observations = []CutoverObservation{{
		Operation: CutoverOperation{
			Stage: Namespaces, TransitionName: batch.Name, TransitionUID: batch.UID, Generation: batch.Generation,
			Action: api.ActionExecute, Direction: CutoverForward,
		},
		Key: check.Key, ObservedAt: time.Now(), Evidence: CutoverEvidence{Endpoint: check.Endpoint, LinkUp: true, Outcome: CutoverPassed},
	}}
	result, err = reconcile()
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Equal(t, 2, handoffs)
	require.Len(t, written, 2, "rechecking evidence must not repeat provider writes")
	require.Equal(t, api.PhaseCompleted, batch.Status.Phase)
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
				ReadState: func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
					return NamespaceCutoverState{Prepared: true, Frontend: reservation.VIPFrontend{VPCPath: testLBVPC},
						Targets: map[string]NamespaceVPCTarget{"tenant": mappedNamespaceTarget()}}, tc.preparation
				},
				Writer: kube,
				WorkloadInventory: func(_ context.Context, operation CutoverOperation) (WorkloadHandoffInventory, error) {
					return WorkloadHandoffInventory{Operation: operation, Complete: true}, nil
				},
				Cutover: CutoverVerificationHandler{
					Cutover: handlerFunc(func(context.Context, Request) (Result, error) {
						t.Fatal("handed off despite a failed read")
						return Result{}, nil
					}),
					Read: func(context.Context, CutoverOperation) (CutoverVerificationState, error) {
						t.Fatal("read evidence despite a failed prerequisite")
						return CutoverVerificationState{}, nil
					},
					MaxAge: time.Minute,
				},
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
