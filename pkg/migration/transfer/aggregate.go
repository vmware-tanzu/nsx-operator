/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

// Package transfer compares authorized NRT observations with a protected inventory.
package transfer

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/types"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// maxOperationsPerList matches the NRT schema's limit for each operation list.
const maxOperationsPerList = 100

type OperationType string

const (
	SubnetPortCutover       OperationType = "SubnetPortCutover"
	SubnetPortRevert        OperationType = "SubnetPortRevert"
	IPAddressAllocationMove OperationType = "IPAddressAllocationMove"
)

// Operation identifies an expected transfer. Source and Target refer respectively
// to reservation/port, port/reservation, or source/target allocation.
type Operation struct {
	Type           OperationType
	Source, Target api.NamespacedName
	IPs            []string
}

type key struct {
	operationType  OperationType
	source, target api.NamespacedName
}

func (o Operation) key() key { return key{o.Type, o.Source, o.Target} }

// Observation must be restricted by the caller to children whose parent, object
// identities and lifecycle are established by the Net Operator contract. The
// verified addresses come from independently checked destination resources.
type Observation struct {
	Child              *api.NetworkResourceTransition
	VerifiedMoveIPs    map[api.IPAddressAllocationMoveSpec][]string
	VerifiedCutoverIPs map[PortTransferRef][]string
	// VerifiedCutoverAttachmentIDs contains IDs from the verified target ports.
	VerifiedCutoverAttachmentIDs map[PortTransferRef]string
	VerifiedRevertIPs            map[PortTransferRef][]string
}

// PortTransferRef identifies the source and destination of a port transfer.
type PortTransferRef struct{ Source, Target api.NamespacedName }

type Result struct {
	Ready      bool
	Pending    []string
	Failures   []string
	Operations []OperationResult
}

// Failed takes precedence over pending observations when deciding whether to retry.
func (r Result) Failed() bool { return len(r.Failures) != 0 }

// OperationResult reports the outcome of comparing one expected operation
// with its child. Success requires matching references and exact IP evidence.
type OperationResult struct {
	Operation
	ChildName string
	ChildUID  types.UID
	Phase     api.TransitionPhase
	Message   string
	ActualIPs []string
}

// Aggregate never creates requests or establishes identity. An empty inventory
// requires the caller to establish explicitly that discovery is complete.
func Aggregate(inventoryComplete bool, expected []Operation, children []Observation) Result {
	return aggregate(inventoryComplete, expected, children, nil, nil)
}

func aggregate(inventoryComplete bool, expected []Operation, children []Observation, evidenceErrors, evidencePending map[key]string) Result {
	var result Result
	if !inventoryComplete {
		result.Pending = append(result.Pending, "protected inventory is not complete")
		return result
	}
	want, failures := indexInventory(expected)
	if len(failures) > 0 {
		result.Failures = failures
		return result
	}
	seen := make(map[key]OperationResult, len(want))
	duplicates := make(map[key][]string)
	childNames := map[string]bool{}
	childUIDs := map[string]bool{}
	for _, obs := range children {
		c := obs.Child
		if c == nil || c.Name == "" || c.UID == "" {
			result.Failures = append(result.Failures, "child NRT missing name or UID")
			continue
		}
		if !c.DeletionTimestamp.IsZero() {
			result.Failures = append(result.Failures, fmt.Sprintf("child %s is terminating", c.Name))
			continue
		}
		if childNames[c.Name] {
			result.Failures = append(result.Failures, fmt.Sprintf("duplicate child NRT %s", c.Name))
			continue
		}
		childNames[c.Name] = true
		if childUIDs[string(c.UID)] {
			result.Failures = append(result.Failures, fmt.Sprintf("duplicate child UID %s", c.UID))
			continue
		}
		childUIDs[string(c.UID)] = true
		if len(c.Spec.SubnetPortCutovers) > maxOperationsPerList ||
			len(c.Spec.SubnetPortReverts) > maxOperationsPerList ||
			len(c.Spec.IPAddressAllocationMoves) > maxOperationsPerList ||
			(len(c.Spec.SubnetPortCutovers) > 0 && len(c.Spec.SubnetPortReverts) > 0) {
			result.Failures = append(result.Failures, fmt.Sprintf("child %s violates request splitting contract", c.Name))
			continue
		}
		if len(c.Spec.SubnetPortCutovers)+len(c.Spec.SubnetPortReverts)+len(c.Spec.IPAddressAllocationMoves) == 0 {
			result.Failures = append(result.Failures, fmt.Sprintf("child %s has no operations", c.Name))
			continue
		}
		fresh := c.Generation > 0 && c.Status.ObservedGeneration == c.Generation
		operationFailed := false
		if fresh {
			checkStatusReferences(&result, c)
		}
		for _, op := range c.Spec.SubnetPortCutovers {
			k := key{SubnetPortCutover, op.SubnetIPReservation, op.SubnetPort}
			var phases []item
			for _, s := range c.Status.SubnetPortCutovers {
				if s.SubnetIPReservation == op.SubnetIPReservation && s.SubnetPort == op.SubnetPort {
					ref := PortTransferRef{op.SubnetIPReservation, op.SubnetPort}
					phases = append(phases, item{phase: s.Phase, message: s.Message, ips: s.IPAddresses, verifiedIPs: obs.VerifiedCutoverIPs[ref], attachmentID: s.AttachmentID, verifiedAttachmentID: obs.VerifiedCutoverAttachmentIDs[ref], pendingEvidence: evidencePending[k]})
					operationFailed = operationFailed || s.Phase == api.TransitionPhaseFailed
				}
			}
			record(&result, want, seen, duplicates, c, k, fresh, phases, nil)
		}
		for _, op := range c.Spec.SubnetPortReverts {
			k := key{SubnetPortRevert, op.SubnetPort, op.SubnetIPReservation}
			var phases []item
			for _, s := range c.Status.SubnetPortReverts {
				if s.SubnetPort != op.SubnetPort {
					continue
				}
				status := item{phase: s.Phase, message: s.Message, ips: s.ReservedIPs, verifiedIPs: obs.VerifiedRevertIPs[PortTransferRef{op.SubnetPort, op.SubnetIPReservation}]}
				switch {
				case s.SubnetIPReservation != nil && *s.SubnetIPReservation != op.SubnetIPReservation:
					status.problem = fmt.Sprintf("references destination reservation %v, expected %v", *s.SubnetIPReservation, op.SubnetIPReservation)
				case s.SubnetIPReservation == nil && s.Phase == api.TransitionPhaseSucceeded:
					status.problem = "succeeded without a destination reservation reference"
				}
				phases = append(phases, status)
				operationFailed = operationFailed || s.Phase == api.TransitionPhaseFailed
			}
			record(&result, want, seen, duplicates, c, k, fresh, phases, op.ReservedIPs)
		}
		for _, op := range c.Spec.IPAddressAllocationMoves {
			k := key{IPAddressAllocationMove, op.Source, op.Target}
			var phases []item
			for _, s := range c.Status.IPAddressAllocationMoves {
				if s.Source == op.Source && s.Target == op.Target {
					phases = append(phases, item{phase: s.Phase, message: s.Message, verifiedIPs: obs.VerifiedMoveIPs[op]})
					operationFailed = operationFailed || s.Phase == api.TransitionPhaseFailed
				}
			}
			record(&result, want, seen, duplicates, c, k, fresh, phases, nil)
		}
		if fresh && c.Status.Phase == api.TransitionPhaseFailed && !operationFailed {
			message := fmt.Sprintf("child %s failed", c.Name)
			for _, condition := range c.Status.Conditions {
				if condition.Type == "Ready" && (condition.Reason != "" || condition.Message != "") {
					message += ": " + strings.TrimSpace(condition.Reason+" "+condition.Message)
					break
				}
			}
			result.Failures = append(result.Failures, message)
		}
	}
	for k, names := range duplicates {
		sort.Strings(names)
		seen[k] = OperationResult{Operation: want[k], Phase: api.TransitionPhaseFailed, Message: fmt.Sprintf("operation %v is duplicated in child entries %s", k, strings.Join(names, ", "))}
	}
	for _, op := range expected {
		k := op.key()
		outcome, ok := seen[k]
		if !ok {
			outcome = OperationResult{Operation: want[k], Phase: api.TransitionPhaseInProgress, Message: fmt.Sprintf("missing operation %v", k)}
		}
		if evidenceError := evidenceErrors[k]; evidenceError != "" {
			if outcome.Phase == api.TransitionPhaseFailed && outcome.Message != "" {
				outcome.Message += "; " + evidenceError
			} else {
				outcome.Message = evidenceError
			}
			outcome.Phase = api.TransitionPhaseFailed
			outcome.ActualIPs = nil
		}
		result.Operations = append(result.Operations, outcome)
		message := outcome.Message
		if outcome.ChildName != "" && message != "" {
			message = fmt.Sprintf("child %s operation %v %s", outcome.ChildName, k, message)
		} else if message != "" && outcome.Phase == api.TransitionPhaseFailed {
			message = fmt.Sprintf("operation %v %s", k, message)
		}
		switch outcome.Phase {
		case api.TransitionPhaseInProgress:
			result.Pending = append(result.Pending, message)
		case api.TransitionPhaseFailed:
			result.Failures = append(result.Failures, message)
		}
	}
	sort.Strings(result.Pending)
	sort.Strings(result.Failures)
	result.Ready = len(result.Pending) == 0 && len(result.Failures) == 0
	return result
}

func indexInventory(expected []Operation) (map[key]Operation, []string) {
	type reference struct {
		operationType OperationType
		object        api.NamespacedName
	}
	want := make(map[key]Operation, len(expected))
	sourceSeen, targetSeen := map[reference]bool{}, map[reference]bool{}
	var failures []string
	for _, op := range expected {
		k := op.key()
		if (op.Type != SubnetPortCutover && op.Type != SubnetPortRevert && op.Type != IPAddressAllocationMove) || !validRef(op.Source) || !validRef(op.Target) {
			failures = append(failures, fmt.Sprintf("invalid expected operation %v", k))
			continue
		}
		if op.Type == IPAddressAllocationMove && op.Source == op.Target {
			failures = append(failures, fmt.Sprintf("invalid expected operation %v: source and target are identical", k))
			continue
		}
		ips, err := normalizeIPs(op.IPs)
		if err != nil {
			failures = append(failures, fmt.Sprintf("invalid expected addresses for %v: %v", k, err))
			continue
		}
		src, dst := reference{op.Type, op.Source}, reference{op.Type, op.Target}
		if sourceSeen[src] || targetSeen[dst] {
			failures = append(failures, fmt.Sprintf("duplicate expected operation or reference %v", k))
			continue
		}
		op.IPs = ips
		want[k] = op
		sourceSeen[src] = true
		targetSeen[dst] = true
	}
	sort.Strings(failures)
	return want, failures
}

func checkStatusReferences(r *Result, c *api.NetworkResourceTransition) {
	for _, s := range c.Status.SubnetPortCutovers {
		found := false
		for _, op := range c.Spec.SubnetPortCutovers {
			found = found || (s.SubnetIPReservation == op.SubnetIPReservation && s.SubnetPort == op.SubnetPort)
		}
		if !found {
			r.Failures = append(r.Failures, fmt.Sprintf("child %s has unexpected cutover status for %v", c.Name, s.SubnetPort))
		}
	}
	for _, s := range c.Status.SubnetPortReverts {
		found := false
		for _, op := range c.Spec.SubnetPortReverts {
			found = found || s.SubnetPort == op.SubnetPort
		}
		if !found {
			r.Failures = append(r.Failures, fmt.Sprintf("child %s has unexpected revert status for %v", c.Name, s.SubnetPort))
		}
	}
	for _, s := range c.Status.IPAddressAllocationMoves {
		found := false
		for _, op := range c.Spec.IPAddressAllocationMoves {
			found = found || (s.Source == op.Source && s.Target == op.Target)
		}
		if !found {
			r.Failures = append(r.Failures, fmt.Sprintf("child %s has unexpected allocation move status for %v", c.Name, s.Target))
		}
	}
}

type item struct {
	pendingEvidence                    string
	phase                              api.TransitionPhase
	message                            string
	ips                                []string
	verifiedIPs                        []string
	attachmentID, verifiedAttachmentID string
	problem                            string
}

func record(r *Result, want map[key]Operation, seen map[key]OperationResult, duplicates map[key][]string, child *api.NetworkResourceTransition, k key, fresh bool, statuses []item, requestedIPs []string) {
	expected, ok := want[k]
	if !ok {
		r.Failures = append(r.Failures, fmt.Sprintf("child %s operation %v is not in inventory", child.Name, k))
		return
	}
	if previous, ok := seen[k]; ok {
		if len(duplicates[k]) == 0 {
			duplicates[k] = append(duplicates[k], previous.ChildName)
		}
		duplicates[k] = append(duplicates[k], child.Name)
		return
	}
	outcome := compareOperation(expected, fresh, statuses, requestedIPs)
	outcome.Operation = expected
	outcome.ChildName = child.Name
	outcome.ChildUID = child.UID
	seen[k] = outcome
}

func compareOperation(expected Operation, fresh bool, statuses []item, requestedIPs []string) OperationResult {
	if expected.Type == SubnetPortRevert {
		actual, err := normalizeIPs(requestedIPs)
		if err != nil || !equal(actual, expected.IPs) {
			return OperationResult{Phase: api.TransitionPhaseFailed, Message: fmt.Sprintf("has incorrect requested addresses: expected %v, got %v", expected.IPs, requestedIPs)}
		}
	}
	switch {
	case !fresh:
		return OperationResult{Phase: api.TransitionPhaseInProgress, Message: "has stale status"}
	case len(statuses) == 0:
		return OperationResult{Phase: api.TransitionPhaseInProgress, Message: "has no status"}
	case len(statuses) != 1:
		return OperationResult{Phase: api.TransitionPhaseFailed, Message: "has duplicate statuses"}
	}
	s := statuses[0]
	if s.problem != "" {
		return OperationResult{Phase: api.TransitionPhaseFailed, Message: operationMessage(s.problem, s.message)}
	}
	switch s.phase {
	case api.TransitionPhaseFailed:
		return OperationResult{Phase: s.phase, Message: operationMessage("failed", s.message)}
	case api.TransitionPhaseInProgress, "":
		return OperationResult{Phase: api.TransitionPhaseInProgress, Message: operationMessage("is in progress", s.message)}
	case api.TransitionPhaseSucceeded:
	default:
		return OperationResult{Phase: api.TransitionPhaseFailed, Message: "has invalid phase " + string(s.phase)}
	}
	if len(s.ips) > 0 {
		reported, err := normalizeIPs(s.ips)
		if err != nil || !equal(reported, expected.IPs) {
			return OperationResult{Phase: api.TransitionPhaseFailed, Message: fmt.Sprintf("has incorrect addresses: expected %v, got %v", expected.IPs, s.ips), ActualIPs: append([]string(nil), s.ips...)}
		}
	}
	if s.pendingEvidence != "" {
		return OperationResult{Phase: api.TransitionPhaseInProgress, Message: s.pendingEvidence}
	}
	if s.attachmentID != "" {
		if s.verifiedAttachmentID == "" {
			return OperationResult{Phase: api.TransitionPhaseInProgress, Message: "awaits verified attachment ID"}
		}
		if s.attachmentID != s.verifiedAttachmentID {
			return OperationResult{Phase: api.TransitionPhaseFailed, Message: fmt.Sprintf("attachment ID mismatch: child reports %q, target reports %q", s.attachmentID, s.verifiedAttachmentID)}
		}
	}
	if len(s.verifiedIPs) == 0 {
		return OperationResult{Phase: api.TransitionPhaseInProgress, Message: operationMessage("awaits verified addresses", s.message)}
	}
	actual, err := normalizeIPs(s.verifiedIPs)
	if err != nil || !equal(actual, expected.IPs) {
		return OperationResult{
			Phase:     api.TransitionPhaseFailed,
			Message:   fmt.Sprintf("has incorrect addresses: expected %v, got %v", expected.IPs, s.verifiedIPs),
			ActualIPs: append([]string(nil), s.verifiedIPs...),
		}
	}
	return OperationResult{Phase: s.phase, Message: s.message, ActualIPs: actual}
}

func operationMessage(summary, detail string) string {
	if detail == "" {
		return summary
	}
	return summary + ": " + detail
}
func validRef(ref api.NamespacedName) bool { return ref.Namespace != "" && ref.Name != "" }
func normalizeIPs(ips []string) ([]string, error) {
	if len(ips) == 0 {
		return nil, fmt.Errorf("no addresses")
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range ips {
		ip, err := netip.ParseAddr(s)
		if err != nil || ip.Zone() != "" {
			return nil, fmt.Errorf("invalid IP %q", s)
		}
		v := ip.Unmap().String()
		if seen[v] {
			return nil, fmt.Errorf("duplicate IP %q", s)
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out, nil
}
func equal(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }
