/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"errors"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

var errWorkflowCommitVerificationUnavailable = errors.New("namespace Commit requires live workflow ownership and dependency verification before deleting NSX workflows")

// WorkflowDeleter removes an NSX conversion workflow by its persisted identity.
// Implementations must treat an already absent, previously recorded workflow as
// success so a Commit can resume after a crash between DELETE and status update.
type WorkflowDeleter interface {
	DeleteWorkflow(context.Context, string) error
}

// NamespaceCommitHandler closes rollback for one completed namespace batch.
// The engine persists IrreversibleAction between the preflight and deletion
// calls; this handler never sets or clears that checkpoint itself.
type NamespaceCommitHandler struct {
	Reader    client.Reader
	Workflows WorkflowDeleter
	// VerifyWorkflowCommit checks live workflow ownership and all consumers of
	// the workflow and its backing. On retry it must also account for workflows
	// already deleted under this batch's persisted Commit checkpoint. The
	// production integration must fence new consumers through workflow deletion.
	VerifyWorkflowCommit func(context.Context, *api.NamespaceNetworkTransition, []string) error
}

func (h *NamespaceCommitHandler) Reconcile(ctx context.Context, req Request) (Result, error) {
	if req.Stage != Namespaces || req.Action != api.ActionCommit {
		return Result{}, fmt.Errorf("namespace Commit handler received %s/%s", req.Stage, req.Action)
	}
	batch, ok := req.Object.(*api.NamespaceNetworkTransition)
	if !ok || batch == nil || req.Status == nil {
		return Result{}, fmt.Errorf("namespace Commit requires a NamespaceNetworkTransition and status")
	}
	workflowIDs, err := namespaceWorkflowIDs(req)
	if err != nil {
		return Result{}, err
	}
	if len(workflowIDs) > 0 && h.Workflows == nil {
		return Result{}, fmt.Errorf("NSX workflow deletion is unavailable")
	}
	if req.Status.IrreversibleAction == "" {
		if batch.Status == nil {
			return Result{}, fmt.Errorf("namespace Commit requires per-Namespace execution status")
		}
		if err := h.validateCommit(ctx, batch, workflowIDs); err != nil {
			return Result{}, err
		}
		return Result{Outcome: OutcomeCheckpointIrreversible}, nil
	}
	if req.Status.IrreversibleAction != string(api.ActionCommit) {
		return Result{}, fmt.Errorf("namespace Commit cannot resume irreversible action %q", req.Status.IrreversibleAction)
	}

	for _, workflowID := range workflowIDs {
		if err := h.verifyWorkflowCommit(ctx, batch, []string{workflowID}); err != nil {
			return Result{}, err
		}
		if err := h.Workflows.DeleteWorkflow(ctx, workflowID); err != nil {
			return Result{}, fmt.Errorf("committing workflow %q: %w", workflowID, err)
		}
	}
	return Result{Outcome: OutcomeSucceeded}, nil
}

func (h *NamespaceCommitHandler) validateCommit(ctx context.Context, batch *api.NamespaceNetworkTransition, workflowIDs []string) error {
	if len(batch.Spec.Namespaces) == 0 {
		return fmt.Errorf("namespace Commit has an empty batch")
	}
	completed := make(map[string]bool, len(batch.Status.NamespaceStatuses))
	for _, namespace := range batch.Status.NamespaceStatuses {
		completed[namespace.Name] = namespace.Phase == "Completed"
	}
	for _, namespace := range batch.Spec.Namespaces {
		if !completed[namespace] {
			return fmt.Errorf("namespace %q has not completed verified network execution", namespace)
		}
	}
	return h.verifyWorkflowCommit(ctx, batch, workflowIDs)
}

func (h *NamespaceCommitHandler) verifyWorkflowCommit(ctx context.Context, batch *api.NamespaceNetworkTransition, workflowIDs []string) error {
	if len(workflowIDs) == 0 {
		return nil
	}
	if h.VerifyWorkflowCommit == nil {
		return TerminalFailure(errWorkflowCommitVerificationUnavailable)
	}
	if err := checkOtherWorkflowConsumers(ctx, h.Reader, batch.Name, workflowIDs); err != nil {
		return err
	}
	if err := h.VerifyWorkflowCommit(ctx, batch, workflowIDs); err != nil {
		return fmt.Errorf("verifying live workflow ownership and dependencies: %w", err)
	}
	return nil
}
