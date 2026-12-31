/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"
	"sort"
	"strings"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transfer"
)

// NamespaceTransferInventory reconstructs source identities independently of
// child NRT status. Missing staging resources remain missing; they must not be
// interpreted as an empty inventory after a transfer consumes its source.
type NamespaceTransferInventory struct {
	Reader client.Reader
}

type NamespaceTransferSource struct {
	Source         types.NamespacedName
	SourceUID      types.UID
	Reservation    types.NamespacedName
	ReservationUID types.UID
	IPs            []string
	VIP            bool
	VDN            string
	Consumed       bool
}

func (r NamespaceTransferInventory) Read(ctx context.Context, batch *api.NamespaceNetworkTransition) ([]NamespaceTransferSource, []reservation.Blocker, error) {
	if r.Reader == nil || batch == nil || batch.UID == "" || len(batch.Spec.Namespaces) == 0 {
		return nil, nil, fmt.Errorf("transfer inventory requires a reader and a live batch")
	}
	source, err := reservation.DiscoverNamespaces(ctx, r.Reader, batch.Spec.Namespaces)
	if err != nil {
		return nil, nil, err
	}
	staged, err := (reservation.StagingObserver{Reader: r.Reader}).Observe(ctx, batch.Spec.Namespaces)
	if err != nil {
		return nil, nil, err
	}
	var requests api.NetworkResourceTransitionList
	if err := r.Reader.List(ctx, &requests); err != nil {
		return nil, nil, fmt.Errorf("listing transfer requests: %w", err)
	}
	blockers := append([]reservation.Blocker(nil), source.Issues...)
	var result []NamespaceTransferSource
	workload := func(ref types.NamespacedName, uid types.UID, ips []string, vdn string, isInterface bool) error {
		target, ok := staged.Workloads[uid]
		if !ok {
			if isInterface {
				recovered, err := r.recoverTransferredInterface(ctx, ref, uid, ips, vdn, requests.Items)
				if err != nil {
					return err
				}
				if recovered != nil {
					result = append(result, *recovered)
					return nil
				}
			}
			blockers = append(blockers, reservation.Blocker{Resource: ref, Reason: "TransferSourceIdentityUnavailable"})
			return nil
		}
		result = append(result, NamespaceTransferSource{Source: ref, SourceUID: uid, Reservation: target.Resource, ReservationUID: target.UID, IPs: append([]string(nil), ips...), VDN: vdn})
		return nil
	}
	for _, nic := range source.Interfaces {
		if err := workload(nic.Interface, nic.UID, nic.IPs, nic.VDN, true); err != nil {
			return nil, nil, err
		}
	}
	for _, allocation := range source.Allocations {
		if err := workload(allocation.Allocation, allocation.UID, []string{allocation.IP}, allocation.VDN, false); err != nil {
			return nil, nil, err
		}
	}
	for _, vip := range source.VIPs {
		target, ok := staged.VIPs[vip]
		if !ok {
			recovered, err := r.recoverTransferredVIP(ctx, vip, requests.Items)
			if err != nil {
				return nil, nil, err
			}
			if recovered == nil {
				blockers = append(blockers, reservation.Blocker{Resource: vip.Service, Reason: "TransferVIPIdentityUnavailable"})
				continue
			}
			result = append(result, *recovered)
			continue
		}
		result = append(result, NamespaceTransferSource{Source: vip.Service, SourceUID: vip.UID, Reservation: target.Resource, ReservationUID: target.UID, IPs: []string{vip.IP}, VIP: true})
	}
	return result, blockers, nil
}

// ReadTransferRequests finds NRT operations for the staged sources of this
// batch. Requests can contain several operations and need not be namespaced.
// Exact source and target evidence must still be checked before accepting them.
func (r NamespaceTransferInventory) ReadTransferRequests(ctx context.Context, batch *api.NamespaceNetworkTransition) ([]NamespaceTransferSource, []api.NetworkResourceTransition, []reservation.Blocker, error) {
	sources, blockers, err := r.Read(ctx, batch)
	if err != nil {
		return nil, nil, nil, err
	}
	var list api.NetworkResourceTransitionList
	if err := r.Reader.List(ctx, &list); err != nil {
		return nil, nil, nil, fmt.Errorf("listing transfer requests: %w", err)
	}
	references := make(map[api.NamespacedName]bool, len(sources))
	for _, source := range sources {
		references[api.NamespacedName{Namespace: source.Reservation.Namespace, Name: source.Reservation.Name}] = true
	}
	var children []api.NetworkResourceTransition
	for _, child := range list.Items {
		matched := false
		for _, op := range child.Spec.SubnetPortCutovers {
			matched = matched || references[op.SubnetIPReservation]
		}
		for _, op := range child.Spec.IPAddressAllocationMoves {
			matched = matched || references[op.Source]
		}
		if matched {
			children = append(children, child)
		}
	}
	return sources, children, blockers, nil
}

// MatchTransferRequests correlates each protected source with exactly one
// forward operation and rejects requests that include unrelated operations.
// The resulting operations still require independent target and NSX evidence.
func MatchTransferRequests(sources []NamespaceTransferSource, children []api.NetworkResourceTransition) ([]transfer.Operation, []string, error) {
	bySource := make(map[api.NamespacedName]NamespaceTransferSource, len(sources))
	for _, source := range sources {
		ref := api.NamespacedName{Namespace: source.Reservation.Namespace, Name: source.Reservation.Name}
		if source.SourceUID == "" || (!source.Consumed && source.ReservationUID == "") || ref.Namespace == "" || ref.Name == "" || len(source.IPs) == 0 {
			return nil, nil, fmt.Errorf("incomplete transfer source identity for %s", source.Source)
		}
		if _, exists := bySource[ref]; exists {
			return nil, nil, fmt.Errorf("duplicate staged source %s/%s", ref.Namespace, ref.Name)
		}
		bySource[ref] = source
	}
	seen := make(map[api.NamespacedName]bool, len(sources))
	var operations []transfer.Operation
	for i := range children {
		child := &children[i]
		if child.UID == "" || !child.DeletionTimestamp.IsZero() {
			return nil, nil, fmt.Errorf("transfer request %q has no live identity", child.Name)
		}
		if len(child.Spec.SubnetPortReverts) != 0 {
			return nil, nil, fmt.Errorf("transfer request %q contains rollback operations", child.Name)
		}
		add := func(kind transfer.OperationType, from, to api.NamespacedName) error {
			source, ok := bySource[from]
			if !ok {
				return fmt.Errorf("transfer request %q contains an unassociated source %s/%s", child.Name, from.Namespace, from.Name)
			}
			if seen[from] {
				return fmt.Errorf("duplicate transfer request for %s/%s", from.Namespace, from.Name)
			}
			if to.Namespace != source.Source.Namespace || to.Name == "" || (kind == transfer.IPAddressAllocationMove) != source.VIP {
				return fmt.Errorf("transfer request %q has an invalid target or operation for %s", child.Name, source.Source)
			}
			seen[from] = true
			operations = append(operations, transfer.Operation{Type: kind, Source: from, Target: to, IPs: append([]string(nil), source.IPs...)})
			return nil
		}
		for _, op := range child.Spec.SubnetPortCutovers {
			if err := add(transfer.SubnetPortCutover, op.SubnetIPReservation, op.SubnetPort); err != nil {
				return nil, nil, err
			}
		}
		for _, op := range child.Spec.IPAddressAllocationMoves {
			if err := add(transfer.IPAddressAllocationMove, op.Source, op.Target); err != nil {
				return nil, nil, err
			}
		}
	}
	var pending []string
	for ref := range bySource {
		if !seen[ref] {
			pending = append(pending, fmt.Sprintf("waiting for transfer of %s/%s", ref.Namespace, ref.Name))
		}
	}
	sort.Strings(pending)
	return operations, pending, nil
}

// ReadSnapshot correlates the live source inventory and NRT specifications.
// Completion additionally requires independent target and NSX evidence.
func (r NamespaceTransferInventory) ReadSnapshot(ctx context.Context, batch *api.NamespaceNetworkTransition) (NamespaceTransferSnapshot, error) {
	sources, children, blockers, err := r.ReadTransferRequests(ctx, batch)
	if err != nil {
		return NamespaceTransferSnapshot{}, err
	}
	snapshot := NamespaceTransferSnapshot{TransitionUID: batch.UID, ActionGeneration: batch.Generation}
	for _, blocker := range blockers {
		snapshot.Pending = append(snapshot.Pending, fmt.Sprintf("%s: %s", blocker.Resource, blocker.Reason))
	}
	if len(blockers) != 0 {
		return snapshot, nil
	}
	operations, pending, err := MatchTransferRequests(sources, children)
	if err != nil {
		return NamespaceTransferSnapshot{}, err
	}
	snapshot.Expected = operations
	snapshot.InventoryComplete = len(pending) == 0
	snapshot.UseTargetStatus = true
	sourceByRef := make(map[api.NamespacedName]NamespaceTransferSource, len(sources))
	for _, source := range sources {
		sourceByRef[api.NamespacedName{Namespace: source.Reservation.Namespace, Name: source.Reservation.Name}] = source
	}
	verifiedPorts := make(map[transfer.PortTransferRef][]string)
	verifiedAttachments := make(map[transfer.PortTransferRef]string)
	verifiedMoves := make(map[api.IPAddressAllocationMoveSpec][]string)
	snapshot.Pending = append(snapshot.Pending, pending...)
	statusPending, err := checkTransferOperationStatuses(children)
	if err != nil {
		return NamespaceTransferSnapshot{}, err
	}
	snapshot.Pending = append(snapshot.Pending, statusPending...)
	for _, operation := range operations {
		key := types.NamespacedName{Namespace: operation.Target.Namespace, Name: operation.Target.Name}
		var ready bool
		switch operation.Type {
		case transfer.SubnetPortCutover:
			var target vpc.SubnetPort
			if err := r.Reader.Get(ctx, key, &target); err != nil {
				if apierrors.IsNotFound(err) {
					snapshot.Pending = append(snapshot.Pending, fmt.Sprintf("waiting for SubnetPort %s", key))
					continue
				}
				return NamespaceTransferSnapshot{}, fmt.Errorf("reading SubnetPort %s: %w", key, err)
			}
			ready, err = transfer.CheckTargetPortStatus(operation, &target)
			if err == nil && ready {
				source := sourceByRef[operation.Source]
				if batch.Status == nil || batch.Status.EvaluationPreview == nil {
					return NamespaceTransferSnapshot{}, fmt.Errorf("missing reviewed target mapping")
				}
				preview := namespaceNetworkPreview(batch.Status.EvaluationPreview.Networks, source.VDN)
				if preview == nil {
					return NamespaceTransferSnapshot{}, fmt.Errorf("missing reviewed VDN %q", source.VDN)
				}
				subnet := targetResource(*preview, "Subnet")
				if subnet == nil || subnet.Path == "" || target.Status.NetworkInterfaceConfig.SubnetID != subnet.Path || !strings.HasPrefix(target.Status.NetworkInterfaceConfig.PortSettingID, subnet.Path+"/port-settings/") {
					return NamespaceTransferSnapshot{}, fmt.Errorf("SubnetPort %s does not match reviewed target mapping", key)
				}
				ref := transfer.PortTransferRef{Source: operation.Source, Target: operation.Target}
				verifiedPorts[ref] = append([]string(nil), operation.IPs...)
				verifiedAttachments[ref] = target.Status.Attachment.ID
				for _, child := range children {
					if child.Status.ObservedGeneration != child.Generation || child.Generation <= 0 {
						continue
					}
					for _, status := range child.Status.SubnetPortCutovers {
						if status.SubnetIPReservation != operation.Source || status.SubnetPort != operation.Target || status.Phase != api.TransitionPhaseSucceeded {
							continue
						}
						if status.AttachmentID != "" && status.AttachmentID != target.Status.Attachment.ID {
							return NamespaceTransferSnapshot{}, fmt.Errorf("NRT %s attachment does not match SubnetPort %s", child.Name, key)
						}
					}
				}
			}
		case transfer.IPAddressAllocationMove:
			var target vpc.IPAddressAllocation
			if err := r.Reader.Get(ctx, key, &target); err != nil {
				if apierrors.IsNotFound(err) {
					snapshot.Pending = append(snapshot.Pending, fmt.Sprintf("waiting for IPAddressAllocation %s", key))
					continue
				}
				return NamespaceTransferSnapshot{}, fmt.Errorf("reading IPAddressAllocation %s: %w", key, err)
			}
			ready, err = transfer.CheckTargetAllocationStatus(operation, &target)
			if err == nil && ready {
				source := sourceByRef[operation.Source]
				found := false
				for _, owner := range target.OwnerReferences {
					if owner.Kind == "Service" && owner.APIVersion == "v1" && owner.UID == source.SourceUID && owner.Name == source.Source.Name {
						found = true
					}
				}
				if !found {
					snapshot.Pending = append(snapshot.Pending, fmt.Sprintf("waiting for Service ownership on IPAddressAllocation %s", key))
					ready = false
				} else {
					verifiedMoves[api.IPAddressAllocationMoveSpec{Source: operation.Source, Target: operation.Target}] = append([]string(nil), operation.IPs...)
				}
			}
		}
		if err != nil {
			return NamespaceTransferSnapshot{}, err
		}
		if !ready {
			snapshot.Pending = append(snapshot.Pending, fmt.Sprintf("waiting for target %s readiness", key))
		}
	}
	for i := range children {
		snapshot.Children = append(snapshot.Children, transfer.Observation{Child: &children[i], VerifiedMoveIPs: verifiedMoves, VerifiedCutoverIPs: verifiedPorts, VerifiedCutoverAttachmentIDs: verifiedAttachments})
	}
	return snapshot, nil
}

// checkTransferOperationStatuses observes each request's current-generation
// operation status independently of top-level aggregate counters.
func checkTransferOperationStatuses(children []api.NetworkResourceTransition) ([]string, error) {
	var pending []string
	for _, child := range children {
		if child.Generation <= 0 || child.Status.ObservedGeneration != child.Generation {
			pending = append(pending, fmt.Sprintf("waiting for current status of NRT %s", child.Name))
			continue
		}
		check := func(kind, name string, phases []api.TransitionPhase, message string) error {
			if len(phases) > 1 {
				return fmt.Errorf("NRT %s has duplicate %s status for %s", child.Name, kind, name)
			}
			if len(phases) == 0 || phases[0] == "" || phases[0] == api.TransitionPhaseInProgress {
				pending = append(pending, fmt.Sprintf("waiting for NRT %s %s %s", child.Name, kind, name))
				return nil
			}
			if phases[0] == api.TransitionPhaseFailed {
				return fmt.Errorf("NRT %s %s %s failed: %s", child.Name, kind, name, message)
			}
			if phases[0] != api.TransitionPhaseSucceeded {
				return fmt.Errorf("NRT %s has invalid %s phase %q", child.Name, kind, phases[0])
			}
			return nil
		}
		for _, op := range child.Spec.SubnetPortCutovers {
			var phases []api.TransitionPhase
			message := ""
			for _, status := range child.Status.SubnetPortCutovers {
				if status.SubnetIPReservation == op.SubnetIPReservation && status.SubnetPort == op.SubnetPort {
					phases = append(phases, status.Phase)
					message = status.Message
				}
			}
			if err := check("cutover", op.SubnetPort.Namespace+"/"+op.SubnetPort.Name, phases, message); err != nil {
				return nil, err
			}
		}
		for _, op := range child.Spec.IPAddressAllocationMoves {
			var phases []api.TransitionPhase
			message := ""
			for _, status := range child.Status.IPAddressAllocationMoves {
				if status.Source == op.Source && status.Target == op.Target {
					phases = append(phases, status.Phase)
					message = status.Message
				}
			}
			if err := check("move", op.Target.Namespace+"/"+op.Target.Name, phases, message); err != nil {
				return nil, err
			}
		}
	}
	sort.Strings(pending)
	return pending, nil
}

// recoverTransferredVIP associates a consumed staging allocation with its
// live Service through a completed NRT and the target allocation's owner UID.
func (r NamespaceTransferInventory) recoverTransferredVIP(ctx context.Context, vip reservation.SourceVIP, children []api.NetworkResourceTransition) (*NamespaceTransferSource, error) {
	var recovered *NamespaceTransferSource
	for _, child := range children {
		if child.UID == "" || !child.DeletionTimestamp.IsZero() || child.Generation <= 0 || child.Status.ObservedGeneration != child.Generation {
			continue
		}
		for _, move := range child.Spec.IPAddressAllocationMoves {
			if move.Source.Namespace != reservation.StagingNamespace || move.Source.Name == "" || move.Target.Namespace != vip.Service.Namespace {
				continue
			}
			succeeded := 0
			for _, status := range child.Status.IPAddressAllocationMoves {
				if status.Source == move.Source && status.Target == move.Target && status.Phase == api.TransitionPhaseSucceeded {
					succeeded++
				}
			}
			if succeeded != 1 {
				continue
			}
			var target vpc.IPAddressAllocation
			key := types.NamespacedName{Namespace: move.Target.Namespace, Name: move.Target.Name}
			if err := r.Reader.Get(ctx, key, &target); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, err
			}
			owned := false
			for _, owner := range target.OwnerReferences {
				if owner.APIVersion == "v1" && owner.Kind == "Service" && owner.Name == vip.Service.Name && owner.UID == vip.UID {
					owned = true
				}
			}
			if !owned {
				continue
			}
			operation := transfer.Operation{Type: transfer.IPAddressAllocationMove, Source: move.Source, Target: move.Target, IPs: []string{vip.IP}}
			ready, err := transfer.CheckTargetAllocationStatus(operation, &target)
			if err != nil {
				return nil, err
			}
			if !ready {
				continue
			}
			var source vpc.IPAddressAllocation
			sourceKey := types.NamespacedName{Namespace: move.Source.Namespace, Name: move.Source.Name}
			err = r.Reader.Get(ctx, sourceKey, &source)
			if err == nil {
				continue
			}
			if !apierrors.IsNotFound(err) {
				return nil, err
			}
			if recovered != nil {
				return nil, fmt.Errorf("multiple completed transfers match Service %s VIP %s", vip.Service, vip.IP)
			}
			recovered = &NamespaceTransferSource{Source: vip.Service, SourceUID: vip.UID, Reservation: sourceKey, IPs: []string{vip.IP}, VIP: true, Consumed: true}
		}
	}
	return recovered, nil
}

// recoverTransferredInterface uses the live NetworkInterface's published VIF
// identity, the NRT result and the target port after source reservation cleanup.
func (r NamespaceTransferInventory) recoverTransferredInterface(ctx context.Context, ref types.NamespacedName, uid types.UID, ips []string, vdn string, children []api.NetworkResourceTransition) (*NamespaceTransferSource, error) {
	var nic netop.NetworkInterface
	if err := r.Reader.Get(ctx, ref, &nic); err != nil {
		return nil, err
	}
	if nic.UID != uid || !nic.DeletionTimestamp.IsZero() || nic.Status.ExternalID == "" {
		return nil, nil
	}
	var recovered *NamespaceTransferSource
	for _, child := range children {
		if child.UID == "" || !child.DeletionTimestamp.IsZero() || child.Generation <= 0 || child.Status.ObservedGeneration != child.Generation {
			continue
		}
		for _, op := range child.Spec.SubnetPortCutovers {
			if op.SubnetIPReservation.Namespace != reservation.StagingNamespace || op.SubnetIPReservation.Name == "" || op.SubnetPort.Namespace != ref.Namespace {
				continue
			}
			matches := 0
			for _, status := range child.Status.SubnetPortCutovers {
				if status.SubnetIPReservation == op.SubnetIPReservation && status.SubnetPort == op.SubnetPort && status.Phase == api.TransitionPhaseSucceeded && status.AttachmentID == nic.Status.ExternalID {
					matches++
				}
			}
			if matches != 1 {
				continue
			}
			key := types.NamespacedName{Namespace: op.SubnetPort.Namespace, Name: op.SubnetPort.Name}
			var port vpc.SubnetPort
			if err := r.Reader.Get(ctx, key, &port); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return nil, err
			}
			if port.Status.Attachment.ID != nic.Status.ExternalID {
				continue
			}
			operation := transfer.Operation{Type: transfer.SubnetPortCutover, Source: op.SubnetIPReservation, Target: op.SubnetPort, IPs: ips}
			ready, err := transfer.CheckTargetPortStatus(operation, &port)
			if err != nil {
				return nil, err
			}
			if !ready {
				continue
			}
			var source vpc.SubnetIPReservation
			sourceKey := types.NamespacedName{Namespace: op.SubnetIPReservation.Namespace, Name: op.SubnetIPReservation.Name}
			err = r.Reader.Get(ctx, sourceKey, &source)
			if err == nil {
				continue
			}
			if !apierrors.IsNotFound(err) {
				return nil, err
			}
			if recovered != nil {
				return nil, fmt.Errorf("multiple completed transfers match NetworkInterface %s", ref)
			}
			recovered = &NamespaceTransferSource{Source: ref, SourceUID: uid, Reservation: sourceKey, IPs: append([]string(nil), ips...), VDN: vdn, Consumed: true}
		}
	}
	return recovered, nil
}
