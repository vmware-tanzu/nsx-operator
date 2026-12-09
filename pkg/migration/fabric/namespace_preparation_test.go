/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package fabric

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
)

func TestNamespacePreparationRequiresCheckpointStoreAndReusesItsIdentities(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2},
		Spec:   api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"tenant"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateRunning, ActionGeneration: 2}}}
	stage1 := &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, UID: "infra-uid", Generation: 1},
		Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, ObservedGeneration: 1, Phase: api.PhaseInfraTransitionComplete}, ResolvedSourceContext: &api.ResolvedSourceContext{NSXComputeManagerID: "compute-manager"}, TargetNSXProjectPath: "/orgs/default/projects/p"}}
	kube := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(batch).WithObjects(batch, stage1).Build()
	inspector := &coordinatorInspectorStub{result: inspection.Result{Networks: []inspection.Network{coordinatorNetwork("vdn-a", "192.0.2.0/24", "192.0.2.10", "192.0.2.30", "")}}}
	resolver := &coordinatorResolverStub{identities: FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}}
	preparer := &coordinatorPreparerStub{}
	service := NamespacePreparation{Reader: kube, Coordinator: PreparationCoordinator{Inspector: inspector, Resolver: resolver, Preparer: preparer}}

	_, err := service.Prepare(ctx, batch, stage1, PreparationOptions{})
	require.ErrorContains(t, err, "complete verified reservation inventory")
	require.Empty(t, preparer.requests)
	_, err = service.Prepare(ctx, batch, stage1, PreparationOptions{ReservationsComplete: true})
	require.ErrorContains(t, err, "durable checkpoint store")
	require.Empty(t, preparer.requests)
	service.Coordinator.Checkpoints = &coordinatorCheckpointStoreStub{}
	result, err := service.Prepare(ctx, batch, stage1, PreparationOptions{ReservationsComplete: true})
	require.NoError(t, err)
	require.True(t, result.Ready)
	require.Len(t, resolver.requests, 1)

	// The stub represents the coordinator's store contract, not durable storage.
	// A changed discovery result must not cause the resolver to select a new target.
	inspector.result.Networks[0].Target.Pending = true
	resolver.identities = FrozenIdentities{TGWID: "other", ProfileID: "other", VPCID: "other"}
	result, err = service.Prepare(ctx, batch, stage1, PreparationOptions{ReservationsComplete: true})
	require.NoError(t, err)
	require.True(t, result.Ready)
	require.Len(t, resolver.requests, 1)
	require.Equal(t, FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}, result.Networks[0].Result.Identities)
}
