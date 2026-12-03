// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"

// NamespaceBatchUnresolved reports whether a persisted mutating action still
// owns the Supervisor's namespace migration slot. A requested Execute with
// only an Evaluate checkpoint has yet to acquire the slot.
func NamespaceBatchUnresolved(batch *api.NamespaceNetworkTransition) bool {
	if batch.Status == nil {
		return false
	}
	status := batch.Status
	currentSuccess := batch.Generation > 0 && status.ActionGeneration == batch.Generation &&
		status.ObservedGeneration == batch.Generation && status.ActionState == api.ActionStateSucceeded
	if status.IrreversibleAction != "" {
		return !(status.IrreversibleAction == string(api.ActionCommit) && batch.Spec.Action == api.ActionCommit &&
			status.LastAction == api.ActionCommit && currentSuccess && status.Phase == api.PhaseCommitted)
	}
	switch status.LastAction {
	case api.ActionExecute, api.ActionCommit:
		return true
	case api.ActionRollback:
		// A verified rollback still releases the slot as the object enters
		// Evaluate, before Evaluate overwrites the previous action checkpoint.
		if status.RollbackComplete && status.ActionGeneration > 0 && status.ActionGeneration <= batch.Generation && status.Phase == api.PhaseRolledBack && status.ActionState == api.ActionStateSucceeded {
			return batch.Spec.Action != api.ActionEvaluate && !(batch.Spec.Action == api.ActionRollback && currentSuccess)
		}
		return true
	default:
		return false
	}
}
