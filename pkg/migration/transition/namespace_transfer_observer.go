/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/types"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transfer"
)

// NamespaceTransferSnapshot contains current protected inventory, authorized
// NRT children and independently observed target backing for one Execute.
type NamespaceTransferSnapshot struct {
	TransitionUID     types.UID
	ActionGeneration  int64
	InventoryComplete bool
	Expected          []transfer.Operation
	Children          []transfer.Observation
	Cutovers          []transfer.CutoverEvidence
	Pending           []string
	UseTargetStatus   bool
}

// NamespaceTransferObserver matches all current expected operations against
// live child and backing evidence. Read must independently establish child
// ownership and scope using the Net Operator contract on every call.
type NamespaceTransferObserver struct {
	Read func(context.Context, *api.NamespaceNetworkTransition) (NamespaceTransferSnapshot, error)
}

func (o NamespaceTransferObserver) CheckTransfers(ctx context.Context, req Request, batch *api.NamespaceNetworkTransition, switched []string) (bool, string, error) {
	current, err := validateNamespaceExecuteRequest(req)
	if err != nil {
		return false, "", err
	}
	if batch != current || o.Read == nil {
		return false, "", fmt.Errorf("transfer verification requires the current batch and a live evidence reader")
	}
	if err := validateSwitchedNamespaces(batch.Spec.Namespaces, switched, true); err != nil {
		return false, "", err
	}
	snapshot, err := o.Read(ctx, batch)
	if err != nil {
		return false, "", fmt.Errorf("reading live transfer evidence: %w", err)
	}
	if snapshot.TransitionUID != batch.UID || snapshot.ActionGeneration != req.Generation {
		return false, "", fmt.Errorf("transfer evidence belongs to a different transition or action generation")
	}
	if len(snapshot.Pending) != 0 {
		return false, strings.Join(snapshot.Pending, "; "), nil
	}
	for _, op := range snapshot.Expected {
		if op.Type != transfer.SubnetPortCutover && op.Type != transfer.IPAddressAllocationMove {
			return false, "", fmt.Errorf("forward Execute cannot consume transfer operation %q", op.Type)
		}
	}
	var result transfer.Result
	if snapshot.UseTargetStatus {
		result = transfer.Aggregate(snapshot.InventoryComplete, snapshot.Expected, snapshot.Children)
	} else {
		result = transfer.AggregateWithCutoverEvidence(snapshot.InventoryComplete, snapshot.Expected, snapshot.Children, snapshot.Cutovers)
	}
	if result.Failed() {
		return false, "", fmt.Errorf("namespace transfer verification failed: %s", strings.Join(result.Failures, "; "))
	}
	if !result.Ready {
		return false, strings.Join(result.Pending, "; "), nil
	}
	return true, "", nil
}
