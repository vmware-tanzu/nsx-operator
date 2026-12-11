// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

func TestNamespaceBatchUnresolved(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		action, lastAction           api.Action
		state                        api.ActionState
		phase, irreversible          string
		actionGeneration             int64
		rollbackComplete, unresolved bool
	}{
		{name: "waiting Execute", action: api.ActionExecute, lastAction: api.ActionEvaluate, state: api.ActionStateSucceeded, phase: api.PhaseBlocked, actionGeneration: 1},
		{name: "completed Execute", action: api.ActionExecute, lastAction: api.ActionExecute, state: api.ActionStateSucceeded, phase: api.PhaseCompleted, actionGeneration: 2, unresolved: true},
		{name: "Commit requested after completed Execute", action: api.ActionCommit, lastAction: api.ActionExecute, state: api.ActionStateSucceeded, phase: api.PhaseCompleted, actionGeneration: 1, unresolved: true},
		{name: "failed Execute with Rollback requested", action: api.ActionRollback, lastAction: api.ActionExecute, state: api.ActionStateFailed, phase: api.PhaseFailed, actionGeneration: 1, unresolved: true},
		{name: "failed Commit", action: api.ActionCommit, lastAction: api.ActionCommit, state: api.ActionStateFailed, phase: api.PhaseCommitting, irreversible: string(api.ActionCommit), actionGeneration: 2, unresolved: true},
		{name: "verified Commit", action: api.ActionCommit, lastAction: api.ActionCommit, state: api.ActionStateSucceeded, phase: api.PhaseCommitted, irreversible: string(api.ActionCommit), actionGeneration: 2},
		{name: "Commit without irreversible checkpoint", action: api.ActionCommit, lastAction: api.ActionCommit, state: api.ActionStateSucceeded, phase: api.PhaseCommitted, actionGeneration: 2, unresolved: true},
		{name: "unverified Rollback", action: api.ActionRollback, lastAction: api.ActionRollback, state: api.ActionStateSucceeded, phase: api.PhaseRolledBack, actionGeneration: 2, unresolved: true},
		{name: "verified Rollback", action: api.ActionRollback, lastAction: api.ActionRollback, state: api.ActionStateSucceeded, phase: api.PhaseRolledBack, actionGeneration: 2, rollbackComplete: true},
		{name: "stale Rollback", action: api.ActionRollback, lastAction: api.ActionRollback, state: api.ActionStateSucceeded, phase: api.PhaseRolledBack, actionGeneration: 1, rollbackComplete: true, unresolved: true},
		{name: "Evaluate after verified Rollback", action: api.ActionEvaluate, lastAction: api.ActionRollback, state: api.ActionStateSucceeded, phase: api.PhaseRolledBack, actionGeneration: 1, rollbackComplete: true},
		{name: "blocked Evaluate after verified Rollback", action: api.ActionEvaluate, lastAction: api.ActionRollback, state: api.ActionStateSucceeded, phase: api.PhaseBlocked, actionGeneration: 1, rollbackComplete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := &api.NamespaceNetworkTransition{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: tc.action}},
				Status: &api.NamespaceNetworkTransitionStatus{
					TransitionStatus: api.TransitionStatus{LastAction: tc.lastAction, ActionState: tc.state,
						Phase: tc.phase, ActionGeneration: tc.actionGeneration, ObservedGeneration: tc.actionGeneration,
						IrreversibleAction: tc.irreversible},
					RollbackComplete: tc.rollbackComplete,
				},
			}
			require.Equal(t, tc.unresolved, NamespaceBatchUnresolved(batch))
		})
	}
}
