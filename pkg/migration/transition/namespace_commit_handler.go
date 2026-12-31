/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"
	"net/url"
	"sort"

	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// WorkflowDeleter removes a workflow by its persisted identity.
type WorkflowDeleter interface {
	DeleteWorkflow(context.Context, string) error
}

// WorkflowCleanup checks and removes NSX conversion workflows by their persisted identity.
type WorkflowCleanup interface {
	// CheckWorkflowForCommit returns false without error only when the workflow is absent.
	CheckWorkflowForCommit(context.Context, string) (bool, error)
	// DeleteWorkflow may also succeed if the checked workflow has since disappeared.
	DeleteWorkflow(context.Context, string) error
}

// NamespaceCommitHandler closes rollback for one completed namespace batch.
// The engine persists IrreversibleAction between the preflight and deletion
// calls; this handler never sets or clears that checkpoint itself.
type NamespaceCommitHandler struct {
	Reader    client.Reader
	Workflows WorkflowCleanup
}

func (h *NamespaceCommitHandler) Reconcile(ctx context.Context, req Request) (Result, error) {
	if req.Stage != Namespaces || req.Action != api.ActionCommit {
		return Result{}, fmt.Errorf("namespace Commit handler received %s/%s", req.Stage, req.Action)
	}
	batch, ok := req.Object.(*api.NamespaceNetworkTransition)
	if !ok || batch == nil || req.Status == nil {
		return Result{}, fmt.Errorf("namespace Commit requires a NamespaceNetworkTransition and status")
	}
	workflowIDs, err := validateCommitWorkflowIDs(req.Status.NSXWorkflows)
	if err != nil {
		return Result{}, err
	}
	if len(workflowIDs) > 0 && h.Workflows == nil {
		return Result{}, fmt.Errorf("NSX workflow deletion is unavailable")
	}
	if batch.Status == nil {
		return Result{}, fmt.Errorf("namespace Commit requires per-Namespace execution status")
	}
	if h.Reader == nil {
		return Result{}, fmt.Errorf("namespace Commit requires a live reader for cleanup checks")
	}
	checkpointed := req.Status.IrreversibleAction == string(api.ActionCommit)
	if req.Status.IrreversibleAction != "" && !checkpointed {
		return Result{}, fmt.Errorf("namespace Commit cannot resume irreversible action %q", req.Status.IrreversibleAction)
	}
	if !checkpointed {
		if _, err := h.preflight(ctx, batch, workflowIDs); err != nil {
			return Result{}, err
		}
		return Result{Outcome: OutcomeCheckpointIrreversible}, nil
	}
	for _, workflowID := range workflowIDs {
		exists, err := h.Workflows.CheckWorkflowForCommit(ctx, workflowID)
		if err != nil {
			return Result{}, fmt.Errorf("checking workflow %q before commit: %w", workflowID, err)
		}
		if !exists {
			// A prior attempt may have deleted the workflow and lost its response.
			// An exact NSX NotFound confirms there is nothing left to delete.
			continue
		}
		if err := checkWorkflowConsumers(ctx, h.Reader, batch, []string{workflowID}); err != nil {
			return Result{}, err
		}
		// Revalidate the request at each delete boundary because this call may
		// follow a restart and no per-workflow progress is persisted.
		if err := h.checkCurrentCommit(ctx, batch, req); err != nil {
			return Result{}, err
		}
		if err := h.Workflows.DeleteWorkflow(ctx, workflowID); err != nil {
			return Result{}, fmt.Errorf("committing workflow %q: %w", workflowID, err)
		}
	}
	return Result{Outcome: OutcomeSucceeded}, nil
}

func (h *NamespaceCommitHandler) preflight(ctx context.Context, batch *api.NamespaceNetworkTransition, workflowIDs []string) (map[string]commitNamespaceIdentity, error) {
	if len(batch.Spec.Namespaces) == 0 {
		return nil, fmt.Errorf("namespace Commit has an empty batch")
	}
	if err := checkCompletedNamespaces(batch); err != nil {
		return nil, err
	}
	namespaces, err := h.readCommitNamespaces(ctx, batch, false)
	if err != nil {
		return nil, err
	}
	if len(workflowIDs) > 0 {
		if err := checkWorkflowConsumers(ctx, h.Reader, batch, workflowIDs); err != nil {
			return nil, err
		}
	}
	for _, id := range workflowIDs {
		exists, err := h.Workflows.CheckWorkflowForCommit(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("checking workflow %q before commit: %w", id, err)
		}
		if !exists {
			return nil, fmt.Errorf("workflow %q is missing before the Commit checkpoint; verify the recorded workflow ID and check whether it was deleted outside this Commit", id)
		}
	}
	if err := h.recheckCommitNamespaces(ctx, batch, namespaces, true); err != nil {
		return nil, err
	}
	return namespaces, nil
}

func checkCompletedNamespaces(batch *api.NamespaceNetworkTransition) error {
	completed := make(map[string]bool, len(batch.Status.NamespaceStatuses))
	for _, namespace := range batch.Status.NamespaceStatuses {
		completed[namespace.Name] = namespace.Phase == api.PhaseCompleted
	}
	for _, namespace := range batch.Spec.Namespaces {
		if !completed[namespace] {
			return fmt.Errorf("namespace %q has not completed verified network execution", namespace)
		}
	}
	return nil
}

func (h *NamespaceCommitHandler) checkCurrentCommit(ctx context.Context, batch *api.NamespaceNetworkTransition, req Request) error {
	var live api.NamespaceNetworkTransition
	if err := h.Reader.Get(ctx, client.ObjectKeyFromObject(batch), &live); err != nil {
		return fmt.Errorf("reading current namespace Commit request: %w", err)
	}
	if live.UID != batch.UID || live.Generation != req.Generation ||
		!live.DeletionTimestamp.IsZero() || live.Spec.Action != api.ActionCommit || live.Status == nil ||
		live.Status.LastAction != api.ActionCommit || live.Status.ActionGeneration != req.Generation ||
		(live.Status.ActionState != api.ActionStateRunning && live.Status.ActionState != api.ActionStateFailed) ||
		live.Status.ObservedGeneration != req.Generation ||
		live.Status.IrreversibleAction != req.Status.IrreversibleAction ||
		!equality.Semantic.DeepEqual(live.Spec, batch.Spec) ||
		!equality.Semantic.DeepEqual(live.Status.NamespaceStatuses, batch.Status.NamespaceStatuses) ||
		!equality.Semantic.DeepEqual(live.Status.NSXWorkflows, req.Status.NSXWorkflows) {
		return fmt.Errorf("namespace transition %q changed before workflow cleanup or lacks a current Commit checkpoint", batch.Name)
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
	status := batch.Status
	if namespaceReadOnlyEvaluate(batch) {
		return false
	}
	if status.IrreversibleAction == string(api.ActionCommit) &&
		batch.Spec.Action == api.ActionCommit && status.LastAction == api.ActionCommit &&
		status.ActionGeneration == batch.Generation && status.Phase == api.PhaseCommitted && status.ActionState == api.ActionStateSucceeded {
		return false
	}
	if status.RollbackComplete && batch.Spec.Action == api.ActionEvaluate {
		return false
	}
	if status.RollbackComplete && batch.Spec.Action == api.ActionRollback &&
		status.LastAction == api.ActionRollback &&
		status.ActionState == api.ActionStateSucceeded &&
		status.Phase == api.PhaseRolledBack &&
		status.ActionGeneration == batch.Generation &&
		status.ObservedGeneration == batch.Generation {
		return false
	}
	return true
}

func namespaceReadOnlyEvaluate(batch *api.NamespaceNetworkTransition) bool {
	if batch == nil || batch.Status == nil {
		return false
	}
	status := batch.Status
	return batch.Spec.Action == api.ActionEvaluate &&
		(status.LastAction == "" || status.LastAction == api.ActionEvaluate) &&
		status.IrreversibleAction == ""
}

func validateCommitWorkflowIDs(workflows []api.NSXWorkflowStatus) ([]string, error) {
	if len(workflows) > 1000 {
		return nil, fmt.Errorf("namespace Commit exceeds the workflow limit")
	}
	ids := make([]string, 0, len(workflows))
	seen := make(map[string]struct{}, len(workflows))
	for _, workflow := range workflows {
		if workflow.VDNName == "" || workflow.WorkflowID == "" {
			return nil, fmt.Errorf("namespace Commit contains an incomplete workflow identity")
		}
		if id := workflow.WorkflowID; id == "." || id == ".." || url.PathEscape(id) != id {
			return nil, fmt.Errorf("namespace Commit contains invalid workflow ID %q", id)
		}
		if _, exists := seen[workflow.WorkflowID]; exists {
			// One workflow can convert several VDNs. Keep all status records
			// for dependency checks and delete the workflow only once.
			continue
		}
		seen[workflow.WorkflowID] = struct{}{}
		ids = append(ids, workflow.WorkflowID)
	}
	sort.Strings(ids)
	return ids, nil
}
