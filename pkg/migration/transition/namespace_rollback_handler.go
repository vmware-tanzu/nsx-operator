// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"fmt"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// NamespaceRollbackHandler sequences verified source restoration and backing
// cleanup. The collaborators must reconstruct progress from live state on each
// call so repeated Rollback requests are safe after a restart.
type NamespaceRollbackHandler struct {
	Reader client.Reader
	// Restore returns Succeeded after all affected namespaces are verified on
	// their source backing, including detachment from target backing.
	Restore Handler
	// ReconcileBacking rolls back the recorded workflows and cleans up owned
	// mappings and staging shares. It verifies they have no remaining consumers
	// and preserves adopted backing. It also handles batches with no workflows.
	ReconcileBacking func(context.Context, *api.NamespaceNetworkTransition, []string) (bool, error)
}

func (h NamespaceRollbackHandler) Reconcile(ctx context.Context, req Request) (Result, error) {
	batch, ok := req.Object.(*api.NamespaceNetworkTransition)
	if !ok || batch == nil || req.Status == nil || req.Stage != Namespaces || req.Action != api.ActionRollback {
		return Result{}, fmt.Errorf("namespace Rollback requires a NamespaceNetworkTransition and status")
	}
	if h.Restore == nil || h.ReconcileBacking == nil {
		return Result{}, fmt.Errorf("namespace Rollback requires source restoration and backing cleanup")
	}
	if req.Status.IrreversibleAction != "" {
		return Result{}, fmt.Errorf("namespace Rollback cannot run after %q", req.Status.IrreversibleAction)
	}
	ids, err := namespaceWorkflowIDs(req)
	if err != nil {
		return Result{}, err
	}
	if err := checkOtherWorkflowConsumers(ctx, h.Reader, batch.Name, ids); err != nil {
		return Result{}, err
	}
	result, err := h.Restore.Reconcile(ctx, req)
	if err != nil || result.Outcome != OutcomeSucceeded {
		return result, err
	}
	done, err := h.ReconcileBacking(ctx, batch, ids)
	if err != nil {
		return Result{}, err
	}
	if !done {
		return Result{Outcome: OutcomeInProgress, RequeueAfter: 15 * time.Second}, nil
	}
	return Result{Outcome: OutcomeSucceeded}, nil
}
