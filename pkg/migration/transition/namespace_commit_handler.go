/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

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
	if h.Workflows == nil {
		return Result{}, fmt.Errorf("NSX workflow deletion is unavailable")
	}

	workflowIDs, err := validateCommitWorkflowIDs(req.Status.NSXWorkflows)
	if err != nil {
		return Result{}, err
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
	scopeDigest := workflowCleanupScopeDigest(req)
	commit := batch.Status.Commit
	if !checkpointed {
		if commit != nil {
			return Result{}, fmt.Errorf("namespace Commit has workflow cleanup intent without an irreversible checkpoint")
		}
		if err := h.preflight(ctx, batch, workflowIDs); err != nil {
			return Result{}, err
		}
		batch.Status.Commit = &api.NamespaceCommitStatus{WorkflowScopeDigest: scopeDigest}
		return Result{Outcome: OutcomeCheckpointIrreversible}, nil
	}
	if commit == nil {
		// Older Commit checkpoints used the recorded workflow identities directly.
		// Bind those records before continuing any of the authorized deletes.
		batch.Status.Commit = &api.NamespaceCommitStatus{WorkflowScopeDigest: scopeDigest}
		return Result{Outcome: OutcomeInProgress, RequeueAfter: time.Second}, nil
	}
	if commit.WorkflowScopeDigest != scopeDigest {
		return Result{}, fmt.Errorf("namespace Commit workflow identities differ from the persisted cleanup intent")
	}
	// On recovery, the same workflow records and action generation authorize the
	// pending deletes. Persist progress after one workflow so a restart can skip it.
	completed := sets.New(commit.CompletedWorkflowIDs...)
	pending := make([]string, 0, len(workflowIDs))
	for _, workflowID := range workflowIDs {
		if !completed.Has(workflowID) {
			pending = append(pending, workflowID)
		}
	}
	if len(pending) == 0 {
		return Result{Outcome: OutcomeSucceeded}, nil
	}
	workflowID := pending[0]
	exists, err := h.Workflows.CheckWorkflowForCommit(ctx, workflowID)
	if err != nil {
		return Result{}, fmt.Errorf("checking workflow %q before commit: %w", workflowID, err)
	}
	if err := checkWorkflowConsumers(ctx, h.Reader, batch, []string{workflowID}); err != nil {
		return Result{}, err
	}
	// The request may have changed during the workflow and consumer reads.
	// Revalidate it at the delete boundary, after those reads finish.
	if err := h.checkCurrentCommit(ctx, batch, req); err != nil {
		return Result{}, err
	}
	if exists {
		if err := h.Workflows.DeleteWorkflow(ctx, workflowID); err != nil {
			return Result{}, fmt.Errorf("committing workflow %q: %w", workflowID, err)
		}
	}
	commit.CompletedWorkflowIDs = append(commit.CompletedWorkflowIDs, workflowID)
	if len(pending) > 1 {
		return Result{Outcome: OutcomeInProgress, RequeueAfter: time.Second}, nil
	}
	return Result{Outcome: OutcomeSucceeded}, nil
}

func (h *NamespaceCommitHandler) preflight(ctx context.Context, batch *api.NamespaceNetworkTransition, workflowIDs []string) error {
	if len(batch.Spec.Namespaces) == 0 {
		return fmt.Errorf("namespace Commit has an empty batch")
	}
	completed := make(map[string]bool, len(batch.Status.NamespaceStatuses))
	for _, namespace := range batch.Status.NamespaceStatuses {
		completed[namespace.Name] = namespace.Phase == api.PhaseCompleted
	}
	for _, namespace := range batch.Spec.Namespaces {
		if !completed[namespace] {
			return fmt.Errorf("namespace %q has not completed verified network execution", namespace)
		}
	}
	if err := checkWorkflowConsumers(ctx, h.Reader, batch, workflowIDs); err != nil {
		return err
	}
	for _, id := range workflowIDs {
		exists, err := h.Workflows.CheckWorkflowForCommit(ctx, id)
		if err != nil {
			return fmt.Errorf("checking workflow %q before commit: %w", id, err)
		}
		if !exists {
			return fmt.Errorf("workflow %q is missing before the Commit checkpoint; verify the recorded workflow ID and check whether it was deleted outside this Commit", id)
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
		live.Status.LastAction != api.ActionCommit || live.Status.ActionState != batch.Status.ActionState || live.Status.ActionGeneration != req.Generation ||
		live.Status.Phase != batch.Status.Phase || live.Status.ObservedGeneration != batch.Status.ObservedGeneration ||
		live.Status.IrreversibleAction != req.Status.IrreversibleAction ||
		!equality.Semantic.DeepEqual(live.Spec, batch.Spec) ||
		!equality.Semantic.DeepEqual(live.Status.NamespaceStatuses, batch.Status.NamespaceStatuses) ||
		!equality.Semantic.DeepEqual(live.Status.Commit, batch.Status.Commit) ||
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

func validateCommitWorkflowIDs(workflows []api.NSXWorkflowStatus) ([]string, error) {
	if len(workflows) == 0 {
		return nil, fmt.Errorf("namespace Commit has no recorded NSX workflows")
	}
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
			return nil, fmt.Errorf("namespace Commit contains duplicate workflow ID %q", workflow.WorkflowID)
		}
		seen[workflow.WorkflowID] = struct{}{}
		ids = append(ids, workflow.WorkflowID)
	}
	sort.Strings(ids)
	return ids, nil
}
