/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

func TestPlanRollbackAfterPartialForwardTransfer(t *testing.T) {
	addresses := []string{"192.0.2.10"}
	vip := []string{"192.0.2.20"}
	port := api.NamespacedName{Namespace: "tenant", Name: "port"}
	otherPort := api.NamespacedName{Namespace: "tenant", Name: "other-port"}
	reserved := api.NamespacedName{Namespace: "staging", Name: "reservation"}
	restored := api.NamespacedName{Namespace: "staging", Name: "restored-reservation"}
	stagedVIP := api.NamespacedName{Namespace: "staging", Name: "vip"}
	tenantVIP := api.NamespacedName{Namespace: "tenant", Name: "vip"}
	evidence := []RollbackEvidence{
		{
			Forward:             Operation{Type: SubnetPortCutover, Source: reserved, Target: port, IPs: addresses},
			State:               ForwardTransferApplied,
			RestoredReservation: restored,
		},
		{
			Forward: Operation{
				Type: SubnetPortCutover, Source: api.NamespacedName{Namespace: "staging", Name: "other-reservation"},
				Target: otherPort, IPs: []string{"192.0.2.11"},
			},
			State: ForwardTransferUnknown,
		},
		{
			Forward: Operation{Type: IPAddressAllocationMove, Source: stagedVIP, Target: tenantVIP, IPs: vip},
			State:   ForwardTransferApplied,
		},
	}
	expectedForward := []Operation{evidence[0].Forward, evidence[1].Forward, evidence[2].Forward}
	forwardMove := api.IPAddressAllocationMoveSpec{Source: stagedVIP, Target: tenantVIP}
	forwardChild := &api.NetworkResourceTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "forward", UID: "forward-uid", Generation: 1},
		Spec: api.NetworkResourceTransitionSpec{
			SubnetPortCutovers:       []api.SubnetPortCutoverSpec{{SubnetIPReservation: reserved, SubnetPort: port}},
			IPAddressAllocationMoves: []api.IPAddressAllocationMoveSpec{forwardMove},
		},
		Status: api.NetworkResourceTransitionStatus{
			ObservedGeneration:       1,
			SubnetPortCutovers:       []api.SubnetPortCutoverStatus{{SubnetIPReservation: reserved, SubnetPort: port, IPAddresses: addresses, Phase: api.TransitionPhaseSucceeded}},
			IPAddressAllocationMoves: []api.IPAddressAllocationMoveStatus{{Source: stagedVIP, Target: tenantVIP, Phase: api.TransitionPhaseSucceeded}},
		},
	}
	forward := Aggregate(true, expectedForward, []Observation{{
		Child: forwardChild, VerifiedCutoverIPs: map[PortTransferRef][]string{{reserved, port}: addresses}, VerifiedMoveIPs: map[api.IPAddressAllocationMoveSpec][]string{forwardMove: vip},
	}})
	require.False(t, forward.Ready)
	require.Equal(t, api.TransitionPhaseInProgress, forward.Operations[1].Phase)
	evidence[0].TransferredIPs = forward.Operations[0].ActualIPs
	evidence[2].TransferredIPs = forward.Operations[2].ActualIPs

	reverseVIP := Operation{Type: IPAddressAllocationMove, Source: tenantVIP, Target: stagedVIP, IPs: vip}
	partial := PlanRollback(true, expectedForward, evidence)
	require.False(t, partial.Ready)
	require.Empty(t, partial.Failures)
	require.Len(t, partial.Pending, 2)
	require.Equal(t, []Operation{reverseVIP}, partial.Expected)
	require.Empty(t, PlanRollback(false, expectedForward, evidence).Expected)

	evidence[0].VDSRestored = true
	evidence[1].State = ForwardTransferNotApplied
	stillAttached := PlanRollback(true, expectedForward, evidence)
	require.False(t, stillAttached.Ready)
	require.Contains(t, stillAttached.Pending[0], "detachment")
	require.Equal(t, []Operation{reverseVIP}, stillAttached.Expected)

	evidence[0].PortDetached = true
	reversePort := Operation{Type: SubnetPortRevert, Source: port, Target: restored, IPs: addresses}
	resolved := PlanRollback(true, expectedForward, evidence)
	require.True(t, resolved.Ready)
	require.Equal(t, []Operation{reversePort, reverseVIP}, resolved.Expected)

	// Missing reverse requests remain pending, even once the expected set is known.
	require.False(t, Aggregate(resolved.Ready, resolved.Expected, nil).Ready)
	move := api.IPAddressAllocationMoveSpec{Source: tenantVIP, Target: stagedVIP}
	child := &api.NetworkResourceTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "reverse", UID: "reverse-uid", Generation: 1},
		Spec: api.NetworkResourceTransitionSpec{
			SubnetPortReverts:        []api.SubnetPortRevertSpec{{SubnetPort: port, SubnetIPReservation: restored, ReservedIPs: addresses}},
			IPAddressAllocationMoves: []api.IPAddressAllocationMoveSpec{move},
		},
		Status: api.NetworkResourceTransitionStatus{
			ObservedGeneration:       1,
			SubnetPortReverts:        []api.SubnetPortRevertStatus{{SubnetPort: port, SubnetIPReservation: &restored, ReservedIPs: addresses, Phase: api.TransitionPhaseSucceeded}},
			IPAddressAllocationMoves: []api.IPAddressAllocationMoveStatus{{Source: tenantVIP, Target: stagedVIP, Phase: api.TransitionPhaseSucceeded}},
		},
	}
	retry := PlanRollback(true, expectedForward, evidence)
	require.Equal(t, resolved, retry)
	require.True(t, Aggregate(retry.Ready, retry.Expected, []Observation{{
		Child: child, VerifiedRevertIPs: map[PortTransferRef][]string{{port, restored}: addresses}, VerifiedMoveIPs: map[api.IPAddressAllocationMoveSpec][]string{move: vip},
	}}).Ready)

	evidence[0].TransferredIPs = []string{"192.0.2.99"}
	conflict := PlanRollback(true, expectedForward, evidence)
	require.False(t, conflict.Ready)
	require.True(t, conflict.Failed())
	require.Contains(t, conflict.Failures[0], "expected [192.0.2.10], got [192.0.2.99]")
	require.Equal(t, []Operation{reverseVIP}, conflict.Expected)
}

func TestPlanRollbackEvidenceMatchesInventory(t *testing.T) {
	op := Operation{Type: IPAddressAllocationMove,
		Source: api.NamespacedName{Namespace: "staging", Name: "source"},
		Target: api.NamespacedName{Namespace: "tenant", Name: "target"}, IPs: []string{"192.0.2.10"}}
	other := op
	other.Source.Name = "other"
	other.Target.Name = "other"
	good := RollbackEvidence{Forward: op, State: ForwardTransferApplied, TransferredIPs: op.IPs}
	wrongIP := good
	wrongIP.Forward.IPs = []string{"192.0.2.11"}
	extra := good
	extra.Forward = other

	tests := []struct {
		name             string
		expected         []Operation
		evidence         []RollbackEvidence
		ready            bool
		pending, failure string
	}{
		{name: "complete", expected: []Operation{op}, evidence: []RollbackEvidence{good}, ready: true},
		{name: "empty inventory", ready: true},
		{name: "missing", expected: []Operation{op}, pending: "awaits evidence"},
		{name: "partially missing", expected: []Operation{op, other}, evidence: []RollbackEvidence{good}, pending: "awaits evidence"},
		{name: "unexpected", expected: []Operation{op}, evidence: []RollbackEvidence{good, extra}, failure: "unexpected forward evidence"},
		{name: "duplicate", expected: []Operation{op}, evidence: []RollbackEvidence{good, good}, failure: "duplicate forward evidence"},
		{name: "address mismatch", expected: []Operation{op}, evidence: []RollbackEvidence{wrongIP}, failure: "forward evidence addresses differ"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan := PlanRollback(true, tc.expected, tc.evidence)
			require.Equal(t, tc.ready, plan.Ready)
			if tc.pending != "" {
				require.Contains(t, strings.Join(plan.Pending, "\n"), tc.pending)
			}
			if tc.failure != "" {
				require.Contains(t, strings.Join(plan.Failures, "\n"), tc.failure)
			}
		})
	}
}
