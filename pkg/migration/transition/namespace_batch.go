// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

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
		return status.IrreversibleAction != string(api.ActionCommit) || batch.Spec.Action != api.ActionCommit ||
			status.LastAction != api.ActionCommit || !currentSuccess || status.Phase != api.PhaseCommitted
	}
	switch status.LastAction {
	case api.ActionExecute, api.ActionCommit:
		return true
	case api.ActionRollback:
		if !status.RollbackComplete {
			return true
		}
		// Evaluate can report Blocked before it records its own action
		// checkpoint. The earlier restoration still releases the slot.
		if batch.Spec.Action == api.ActionEvaluate && status.ActionState == api.ActionStateSucceeded &&
			status.ActionGeneration > 0 && status.ActionGeneration < batch.Generation {
			return false
		}
		return batch.Spec.Action != api.ActionRollback || !currentSuccess || status.Phase != api.PhaseRolledBack
	default:
		return false
	}
}

func checkOtherWorkflowConsumers(ctx context.Context, reader client.Reader, batchName string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if reader == nil {
		return fmt.Errorf("namespace workflow handling requires a live reader for shared-workflow checks")
	}
	targets := sets.New(ids...)
	var batches api.NamespaceNetworkTransitionList
	if err := reader.List(ctx, &batches); err != nil {
		return fmt.Errorf("listing namespace workflow consumers: %w", err)
	}
	for i := range batches.Items {
		other := &batches.Items[i]
		if other.Name == batchName || !namespaceBatchStillUsesWorkflow(other) {
			continue
		}
		for _, workflow := range other.Status.NSXWorkflows {
			for _, id := range workflow.RecordedWorkflowIDs() {
				if targets.Has(id) {
					return fmt.Errorf("workflow %q is still referenced by namespace transition %q", id, other.Name)
				}
			}
		}
	}
	return nil
}

// namespaceBatchStillUsesWorkflow reports whether a batch that recorded a
// workflow may still need it. Workflow identities are retained after rollback
// for history, so a verified rollback releases the reference. An Evaluate
// requested after rollback also leaves RollbackComplete set. Execute and an
// in-progress Rollback remain active references.
func namespaceBatchStillUsesWorkflow(batch *api.NamespaceNetworkTransition) bool {
	if batch == nil || batch.Status == nil {
		return false
	}
	if NamespaceBatchUnresolved(batch) {
		return true
	}
	status := batch.Status
	if status.IrreversibleAction == string(api.ActionCommit) {
		return false
	}
	if status.RollbackComplete {
		switch status.LastAction {
		case api.ActionRollback:
			return false
		case api.ActionEvaluate:
			// A waiting Execute retains the previous restoration proof
			// until it claims the slot and records its own checkpoint.
			return batch.Spec.Action != api.ActionEvaluate && batch.Spec.Action != api.ActionExecute
		}
	}
	return true
}

const workflowPlanCondition = "VDNPlanCheckpoint"

func setWorkflowPlanCheckpoint(status *api.TransitionStatus, generation int64, verified bool) {
	condition := metav1.Condition{
		Type: workflowPlanCondition, Status: metav1.ConditionFalse,
		ObservedGeneration: generation, Reason: "MappingsPending", Message: "Waiting for approved VDN mappings to be verified",
	}
	if verified {
		condition.Status = metav1.ConditionTrue
		condition.Reason = "MappingsVerified"
		condition.Message = "All approved VDN mappings are verified"
	}
	meta.SetStatusCondition(&status.Conditions, condition)
}

// namespaceWorkflowIDs uses the existing VDN status and requires explicit
// verification for Commit. An absent checkpoint alone cannot prove that a
// previous Execute finished without creating any workflows.
func namespaceWorkflowIDs(req Request) ([]string, error) {
	checkpoint := meta.FindStatusCondition(req.Status.Conditions, workflowPlanCondition)
	if checkpoint == nil {
		if len(req.Status.NSXWorkflows) == 0 {
			return nil, fmt.Errorf("namespace %s has no recorded NSX workflows", req.Action)
		}
	} else if !workflowPlanApplies(checkpoint.ObservedGeneration, req.Action, req.Generation) ||
		(req.Action == api.ActionCommit && checkpoint.Status != metav1.ConditionTrue) {
		return nil, fmt.Errorf("namespace %s requires workflow preparation from the preceding Execute", req.Action)
	}
	return vdnWorkflowIDs(req.Status.NSXWorkflows)
}

// Rollback can follow Execute directly or through a Commit request that has
// yet to reach its irreversible checkpoint.
func workflowPlanApplies(executeGeneration int64, action api.Action, actionGeneration int64) bool {
	if executeGeneration <= 0 {
		return false
	}
	switch action {
	case api.ActionExecute:
		return executeGeneration == actionGeneration
	case api.ActionCommit:
		return executeGeneration == actionGeneration-1
	case api.ActionRollback:
		return executeGeneration == actionGeneration-1 || executeGeneration == actionGeneration-2
	default:
		return false
	}
}

func vdnWorkflowIDs(workflows []api.NSXWorkflowStatus) ([]string, error) {
	if len(workflows) > 1000 {
		return nil, fmt.Errorf("namespace Commit exceeds the workflow limit")
	}
	ids := sets.New[string]()
	for _, workflow := range workflows {
		handles := workflow.RecordedWorkflowIDs()
		if workflow.VDNName == "" || len(handles) == 0 {
			return nil, fmt.Errorf("namespace workflow status contains an incomplete workflow identity")
		}
		for _, id := range handles {
			if id == "" || len(id) > 256 {
				return nil, fmt.Errorf("namespace workflow status contains an invalid workflow ID %q", id)
			}
			// A grouped workflow can cover several VDNs.
			ids.Insert(id)
		}
		if len(ids) > 1000 {
			return nil, fmt.Errorf("namespace workflow status exceeds the workflow limit")
		}
	}
	return sets.List(ids), nil
}
