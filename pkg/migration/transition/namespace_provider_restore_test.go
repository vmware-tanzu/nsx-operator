// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

func TestNamespaceProviderRestoreWaitsForEffectiveVDS(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme, netop.AddToScheme, vpc.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	registerProviderSupervisorNamespaces(scheme)
	fixture := newProviderFixture("tenant")
	fixture.supervisor.Object["spec"] = map[string]any{"keep": "unchanged", "networking": map[string]any{
		"vpcNetworkConfig": map[string]any{"vpc": testTenantVPC, "sharedSubnets": []any{
			map[string]any{"name": "workload-network", "path": testTenantVPC + "/subnets/workload", "vmDefault": "True"},
		}},
	}}
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 3}}
	batch.Spec.Action = api.ActionRollback
	batch.Spec.Namespaces = []string{fixture.ns.Name}
	batch.Status = &api.NamespaceNetworkTransitionStatus{
		TransitionStatus: api.TransitionStatus{LastAction: api.ActionRollback, ActionGeneration: 3, ObservedGeneration: 3, ActionState: api.ActionStateRunning,
			Conditions: []metav1.Condition{{Type: namespaceSourceValidatedCondition, Status: metav1.ConditionTrue, ObservedGeneration: 2, Reason: "SourceVerified"}}},
	}
	patches := 0
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(batch).WithObjects(fixture.objects()...).
		WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			return c.Patch(ctx, obj, patch, opts...)
		}}).Build()
	target := mappedNamespaceTarget()
	handler := NamespaceProviderRestore{Reader: kube, Writer: kube, ReadTargets: func(context.Context, *api.NamespaceNetworkTransition) (map[string]NamespaceVPCTarget, error) {
		return map[string]NamespaceVPCTarget{"tenant": target}, nil
	}}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionRollback, Generation: batch.Generation, Status: &batch.Status.TransitionStatus}
	batch.Status.Conditions = nil
	require.NoError(t, kube.Update(ctx, batch))
	_, err := handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "without a verified source checkpoint")
	require.Zero(t, patches)
	batch.Status.Conditions = []metav1.Condition{{Type: namespaceSourceValidatedCondition, Status: metav1.ConditionTrue, ObservedGeneration: 2, Reason: "SourceVerified"}}
	batch.Status.Conditions = append(batch.Status.Conditions, metav1.Condition{Type: api.ConditionNetworkProviderTransitioned, Status: metav1.ConditionTrue, ObservedGeneration: 2, Reason: "ProviderVerified"})
	require.NoError(t, kube.Update(ctx, batch))
	target.VPC = testLBVPC
	_, err = handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "default Subnet in the namespace VPC")
	require.True(t, meta.IsStatusConditionFalse(req.Status.Conditions, api.ConditionNetworkProviderTransitioned))
	require.Zero(t, patches)
	target = mappedNamespaceTarget()
	target.SharedSubnets[0].Name = "different"
	_, err = handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "differs from the approved target")
	require.Zero(t, patches)
	target = mappedNamespaceTarget()
	result, err := handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Equal(t, 1, patches)
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(fixture.supervisor), fixture.supervisor))
	require.Equal(t, map[string]any{"keep": "unchanged", "networking": map[string]any{
		"vsphereNetworkConfig": map[string]any{"defaultWorkloadNetwork": "workload-network", "networks": []any{map[string]any{"name": "workload-network"}}},
	}}, fixture.supervisor.Object["spec"])

	result, err = handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Equal(t, 1, patches)

	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(fixture.nnc), fixture.nnc))
	fixture.nnc.Spec.Type = netop.NetworkProviderVSphereDistributed
	require.NoError(t, kube.Update(ctx, fixture.nnc))
	result, err = handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)

	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(fixture.settings), fixture.settings))
	fixture.settings.Provider = netop.NetworkProviderVSphereDistributed
	fixture.settings.LegacyProvider = ""
	require.NoError(t, kube.Update(ctx, fixture.settings))
	result, err = handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome, "VDS provider alone does not prove the original network configuration was restored")
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(fixture.nnc), fixture.nnc))
	fixture.nnc.Spec.VSphereDistributedConfig.DefaultNetwork = "workload-network"
	fixture.nnc.Spec.VSphereDistributedConfig.Networks = []netop.VSphereDistributedNetworkRef{{Name: "workload-network"}}
	require.NoError(t, kube.Update(ctx, fixture.nnc))
	result, err = handler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Equal(t, 1, patches)
	require.Equal(t, "VDSProviderRestored", meta.FindStatusCondition(req.Status.Conditions, api.ConditionNetworkProviderTransitioned).Reason)

	require.NoError(t, unstructured.SetNestedField(fixture.supervisor.Object, "changed-network", "spec", "networking", "vsphereNetworkConfig", "defaultWorkloadNetwork"))
	require.NoError(t, kube.Update(ctx, fixture.supervisor))
	_, err = handler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "differs from retained Networks")
	require.Equal(t, 1, patches)
}

func TestNamespaceProviderRestoreSkipsUntouchedVDSBeforeSourceCheckpoint(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, corev1.AddToScheme, netop.AddToScheme, vpc.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	registerProviderSupervisorNamespaces(scheme)
	fixture := newProviderFixture("tenant")
	fixture.useVDS()
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 3},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}, Namespaces: []string{"tenant"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionRollback, ActionGeneration: 3, ObservedGeneration: 3, ActionState: api.ActionStateRunning,
		}}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(batch, fixture.supervisor, fixture.settings).Build()
	handler := NamespaceProviderRestore{Reader: kube, Writer: kube}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionRollback, Generation: 3, Status: &batch.Status.TransitionStatus}
	result, err := handler.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
}
