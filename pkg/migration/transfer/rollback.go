/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"fmt"
	"sort"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

type ForwardTransferState string

const (
	ForwardTransferUnknown    ForwardTransferState = ""
	ForwardTransferNotApplied ForwardTransferState = "NotApplied"
	ForwardTransferApplied    ForwardTransferState = "Applied"
)

// RollbackEvidence pairs an expected forward operation with its verified
// history. NotApplied requires proof that the target never acquired the
// addresses and no forward transfer can still apply. Applied remains true
// after a verified reverse transfer so retries keep expecting its result.
// If the reverse transfer consumed the port, the caller supplies its retained
// VDS restoration and detachment evidence. Each protected operation needs an entry.
type RollbackEvidence struct {
	Forward             Operation
	State               ForwardTransferState
	TransferredIPs      []string
	RestoredReservation api.NamespacedName
	VDSRestored         bool
	PortDetached        bool
}

// RollbackPlan describes the operations to observe in reverse requests. Ready
// means the expected reverse inventory is complete.
type RollbackPlan struct {
	Expected []Operation
	Pending  []string
	Failures []string
	Ready    bool
}

// Failed takes precedence over pending observations when deciding whether to retry.
func (p RollbackPlan) Failed() bool { return len(p.Failures) != 0 }

// PlanRollback derives a reverse inventory from identity-bound evidence.
// The caller supplies the independently established forward inventory, verifies
// backing, ownership and detachment, and supplies the mapped reservation.
func PlanRollback(inventoryComplete bool, expectedForward []Operation, evidence []RollbackEvidence) RollbackPlan {
	var plan RollbackPlan
	if !inventoryComplete {
		plan.Pending = []string{"protected forward inventory is not complete"}
		return plan
	}
	inventory, failures := indexInventory(expectedForward)
	if len(failures) != 0 {
		plan.Failures = failures
		return plan
	}
	seen := make(map[key]bool, len(evidence))
	for _, e := range evidence {
		k := e.Forward.key()
		op, ok := inventory[k]
		if !ok {
			plan.Failures = append(plan.Failures, fmt.Sprintf("unexpected forward evidence for %v", k))
			continue
		}
		if seen[k] {
			plan.Failures = append(plan.Failures, fmt.Sprintf("duplicate forward evidence for %v", k))
			continue
		}
		seen[k] = true
		ips, err := normalizeIPs(e.Forward.IPs)
		if err != nil || !equal(ips, op.IPs) {
			plan.Failures = append(plan.Failures, fmt.Sprintf("forward evidence addresses differ for %v: expected %v, got %v", k, op.IPs, e.Forward.IPs))
			continue
		}
		reverse, pending, err := reverseOperation(op, e)
		switch {
		case err != nil:
			plan.Failures = append(plan.Failures, fmt.Sprintf("forward operation %v: %v", op.key(), err))
		case pending != "":
			plan.Pending = append(plan.Pending, fmt.Sprintf("forward operation %v: %s", op.key(), pending))
		case reverse.Type != "":
			plan.Expected = append(plan.Expected, reverse)
		}
	}
	for k := range inventory {
		if !seen[k] {
			plan.Pending = append(plan.Pending, fmt.Sprintf("forward operation %v: awaits evidence", k))
		}
	}
	if _, failures := indexInventory(plan.Expected); len(failures) != 0 {
		plan.Failures = append(plan.Failures, failures...)
		plan.Expected = nil
	}
	sort.Strings(plan.Pending)
	sort.Strings(plan.Failures)
	plan.Ready = len(plan.Pending) == 0 && len(plan.Failures) == 0
	return plan
}

func reverseOperation(op Operation, e RollbackEvidence) (Operation, string, error) {
	if op.Type != SubnetPortCutover && op.Type != IPAddressAllocationMove {
		return Operation{}, "", fmt.Errorf("expected a forward cutover or allocation move")
	}
	switch e.State {
	case ForwardTransferUnknown:
		return Operation{}, "awaits confirmed forward transfer outcome", nil
	case ForwardTransferNotApplied:
		if len(e.TransferredIPs) != 0 {
			return Operation{}, "", fmt.Errorf("forward transfer marked not applied has transferred addresses %v", e.TransferredIPs)
		}
		return Operation{}, "", nil
	case ForwardTransferApplied:
	default:
		return Operation{}, "", fmt.Errorf("unknown forward transfer state %q", e.State)
	}
	if len(e.TransferredIPs) == 0 {
		return Operation{}, "awaits verified forward addresses", nil
	}
	actual, err := normalizeIPs(e.TransferredIPs)
	if err != nil || !equal(actual, op.IPs) {
		return Operation{}, "", fmt.Errorf("forward addresses differ: expected %v, got %v", op.IPs, e.TransferredIPs)
	}
	if op.Type == IPAddressAllocationMove {
		return Operation{Type: IPAddressAllocationMove, Source: op.Target, Target: op.Source, IPs: op.IPs}, "", nil
	}
	if !e.VDSRestored || !e.PortDetached {
		return Operation{}, "awaits verified VDS backing and SubnetPort detachment", nil
	}
	if !validRef(e.RestoredReservation) {
		return Operation{}, "awaits mapped destination reservation", nil
	}
	return Operation{Type: SubnetPortRevert, Source: op.Target, Target: e.RestoredReservation, IPs: op.IPs}, "", nil
}
