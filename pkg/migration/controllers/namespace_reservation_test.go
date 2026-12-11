// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vmapi "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/vdnmapping"
)

type namespaceMappingFunc func(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error)

func (f namespaceMappingFunc) ReconcileBatchWithCheckpoint(ctx context.Context, uid types.UID, plans []vdnmapping.VDNPlan, checkpoint vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
	return f(ctx, uid, plans, checkpoint)
}

func TestNamespaceControllerBlocksUnstagedWorkloadBeforeHandoff(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, vpc.AddToScheme, netop.AddToScheme, vmapi.AddToScheme, corev1.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	for _, version := range []string{"v1alpha1", "v1alpha2"} {
		gv := schema.GroupVersion{Group: "iaas.vmware.com", Version: version}
		scheme.AddKnownTypeWithName(gv.WithKind("SupervisorNamespace"), &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gv.WithKind("SupervisorNamespaceList"), &unstructured.UnstructuredList{})
	}
	infra := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 1},
		Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, Phase: api.PhaseInfraTransitionComplete,
			Conditions: []metav1.Condition{{Type: api.ConditionInfraTransitionComplete, Status: metav1.ConditionTrue, Reason: "Completed"}},
		}}}
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2},
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"tenant"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, Phase: api.PhaseEvaluated,
		}}}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "tenant-uid"}}
	supervisorNamespace := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
		"metadata": map[string]any{"name": "tenant", "uid": "supervisor-namespace-uid"},
		"spec":     map[string]any{"networking": map[string]any{"vsphereNetworkConfig": map[string]any{"networks": []any{map[string]any{"name": "workload-network"}}}}},
	}}
	network := &netop.Network{ObjectMeta: metav1.ObjectMeta{Name: "workload-network", Namespace: "tenant", Labels: map[string]string{"netoperator.vmware.com/managed-by-nnc": "nnc", "vmware.com/is-default-network": "true"}, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&metav1.ObjectMeta{Name: "nnc", UID: "nnc-uid"}, netop.SchemeGroupVersion.WithKind("NamespaceNetworkConfiguration"))}}, Spec: netop.NetworkSpec{Type: netop.NetworkTypeVDS, ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: "workload-network"}}}
	settings := &netop.NetworkSettings{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "tenant"}, Provider: netop.NetworkProviderVSphereDistributed}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "tenant", UID: "pod-uid"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "192.0.2.10"}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(infra, batch).WithObjects(infra, batch, namespace, supervisorNamespace, pod, settings, network).Build()
	handoffs := 0
	handler := transition.NamespaceExecuteHandler{
		Staging: reservation.StagingObserver{Reader: kube},
		Writer:  kube,
		ApprovedPlans: func(context.Context, types.UID, int64) ([]vdnmapping.VDNPlan, error) {
			return []vdnmapping.VDNPlan{{SourceName: "vdn"}}, nil
		},
		Mappings: namespaceMappingFunc(func(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error) {
			return map[string]vdnmapping.Preparation{"vdn": {Ready: true}}, nil
		}),
		ReadState: func(context.Context, *api.NamespaceNetworkTransition) (transition.NamespaceCutoverState, error) {
			const vpcPath = "/orgs/default/projects/default/vpcs/tenant"
			return transition.NamespaceCutoverState{Prepared: true, Targets: map[string]transition.NamespaceVPCTarget{
				"tenant": {VPC: vpcPath, SharedSubnets: []transition.NamespaceSharedSubnet{{Name: "workload-network", Path: vpcPath + "/subnets/workload"}}},
			}}, nil
		},
		Cutover: actionHandlerFunc(func(context.Context, transition.Request) (transition.Result, error) {
			handoffs++
			return transition.Result{Outcome: transition.OutcomeInProgress}, nil
		}),
	}
	engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
		{Stage: transition.Namespaces, Action: api.ActionExecute}: handler,
	}}
	reconciler := Reconciler{Client: kube, APIReader: kube, Engine: engine, Stage: transition.Namespaces}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: batch.Name}}
	_, err := reconciler.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Zero(t, handoffs)
	var result ctrl.Result
	for i := 0; i < 5; i++ {
		result, err = reconciler.Reconcile(ctx, request)
		require.NoError(t, err)
		require.NoError(t, kube.Get(ctx, request.NamespacedName, batch))
		condition := meta.FindStatusCondition(batch.Status.Conditions, "StagedReservationsReady")
		if condition != nil && condition.Reason == "ReservationsPending" {
			break
		}
	}
	require.Positive(t, result.RequeueAfter)
	require.Zero(t, handoffs)
	require.NoError(t, kube.Get(ctx, request.NamespacedName, batch))
	condition := meta.FindStatusCondition(batch.Status.Conditions, "StagedReservationsReady")
	require.NotNil(t, condition)
	require.Equal(t, "ReservationsPending", condition.Reason)
	require.Equal(t, api.ActionStateRunning, batch.Status.ActionState)
	require.Empty(t, batch.Status.NamespaceStatuses)
}
