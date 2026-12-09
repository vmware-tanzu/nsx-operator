/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transfer"
)

func TestNamespaceTransferObserverAggregatesLiveMoveEvidence(t *testing.T) {
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	source := api.NamespacedName{Namespace: "staging", Name: "vip"}
	target := api.NamespacedName{Namespace: "tenant", Name: "vip"}
	move := api.IPAddressAllocationMoveSpec{Source: source, Target: target}
	child := &api.NetworkResourceTransition{ObjectMeta: metav1.ObjectMeta{Name: "nrt", UID: "nrt-uid", Generation: 1},
		Spec:   api.NetworkResourceTransitionSpec{IPAddressAllocationMoves: []api.IPAddressAllocationMoveSpec{move}},
		Status: api.NetworkResourceTransitionStatus{ObservedGeneration: 1, IPAddressAllocationMoves: []api.IPAddressAllocationMoveStatus{{Source: source, Target: target, Phase: api.TransitionPhaseSucceeded}}}}
	snapshot := NamespaceTransferSnapshot{TransitionUID: batch.UID, ActionGeneration: req.Generation, InventoryComplete: true,
		Expected: []transfer.Operation{{Type: transfer.IPAddressAllocationMove, Source: source, Target: target, IPs: []string{"192.0.2.3"}}},
		Children: []transfer.Observation{{Child: child, VerifiedMoveIPs: map[api.IPAddressAllocationMoveSpec][]string{move: {"192.0.2.3"}}}}}
	observer := NamespaceTransferObserver{Read: func(context.Context, *api.NamespaceNetworkTransition) (NamespaceTransferSnapshot, error) {
		return snapshot, nil
	}}
	ready, _, err := observer.CheckTransfers(context.Background(), req, batch, batch.Spec.Namespaces)
	require.NoError(t, err)
	require.True(t, ready)
	snapshot.Pending = []string{"waiting for target evidence"}
	ready, message, err := observer.CheckTransfers(context.Background(), req, batch, batch.Spec.Namespaces)
	require.NoError(t, err)
	require.False(t, ready)
	require.Equal(t, "waiting for target evidence", message)
	snapshot.Pending = nil

	child.Status.ObservedGeneration = 0
	ready, message, err = observer.CheckTransfers(context.Background(), req, batch, batch.Spec.Namespaces)
	require.NoError(t, err)
	require.False(t, ready)
	require.NotEmpty(t, message)
	child.Status.ObservedGeneration = 1
	snapshot.Children[0].VerifiedMoveIPs[move] = []string{"192.0.2.4"}
	_, _, err = observer.CheckTransfers(context.Background(), req, batch, batch.Spec.Namespaces)
	require.ErrorContains(t, err, "incorrect addresses")
	snapshot.ActionGeneration--
	_, _, err = observer.CheckTransfers(context.Background(), req, batch, batch.Spec.Namespaces)
	require.ErrorContains(t, err, "different transition or action generation")
}

func TestNamespaceTransferObserverUsesVerifiedPortStatus(t *testing.T) {
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	source := api.NamespacedName{Namespace: "staging", Name: "reservation"}
	target := api.NamespacedName{Namespace: "tenant", Name: "port"}
	ref := transfer.PortTransferRef{Source: source, Target: target}
	child := &api.NetworkResourceTransition{ObjectMeta: metav1.ObjectMeta{Name: "nrt", UID: "uid", Generation: 1}, Spec: api.NetworkResourceTransitionSpec{SubnetPortCutovers: []api.SubnetPortCutoverSpec{{SubnetIPReservation: source, SubnetPort: target}}}, Status: api.NetworkResourceTransitionStatus{ObservedGeneration: 1, SubnetPortCutovers: []api.SubnetPortCutoverStatus{{SubnetIPReservation: source, SubnetPort: target, Phase: api.TransitionPhaseSucceeded, IPAddresses: []string{"192.0.2.10"}, AttachmentID: "vif"}}}}
	snapshot := NamespaceTransferSnapshot{TransitionUID: batch.UID, ActionGeneration: req.Generation, InventoryComplete: true, UseTargetStatus: true, Expected: []transfer.Operation{{Type: transfer.SubnetPortCutover, Source: source, Target: target, IPs: []string{"192.0.2.10"}}}, Children: []transfer.Observation{{Child: child, VerifiedCutoverIPs: map[transfer.PortTransferRef][]string{ref: {"192.0.2.10"}}, VerifiedCutoverAttachmentIDs: map[transfer.PortTransferRef]string{ref: "vif"}}}}
	observer := NamespaceTransferObserver{Read: func(context.Context, *api.NamespaceNetworkTransition) (NamespaceTransferSnapshot, error) {
		return snapshot, nil
	}}
	ready, _, err := observer.CheckTransfers(context.Background(), req, batch, batch.Spec.Namespaces)
	require.NoError(t, err)
	require.True(t, ready)
	snapshot.Children[0].VerifiedCutoverAttachmentIDs[ref] = "other"
	_, _, err = observer.CheckTransfers(context.Background(), req, batch, batch.Spec.Namespaces)
	require.ErrorContains(t, err, "attachment ID mismatch")
	snapshot.InventoryComplete = false
	ready, _, err = observer.CheckTransfers(context.Background(), req, batch, batch.Spec.Namespaces)
	require.NoError(t, err)
	require.False(t, ready)
}
