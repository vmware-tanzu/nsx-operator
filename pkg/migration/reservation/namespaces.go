// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"fmt"
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// StagedReservation identifies a reservation already correlated to its source
// through Net Operator ownership metadata.
type StagedReservation struct {
	Resource types.NamespacedName
	UID      types.UID
}

type StagedVIP struct {
	StagedReservation
	Frontend VIPFrontend
}

// StagingReferences supplies the observed reservations for source interfaces,
// legacy standalone allocations and exact Service VIPs. VIP entries use the
// frontend IPBlock from the verified shared LB configuration.
type StagingReferences struct {
	Workloads      map[types.UID]StagedReservation
	VIPs           map[SourceVIP]StagedVIP
	VIPAllocations VIPAllocationReader
}

// CheckNamespaces re-reads the source inventory and verifies that it is covered
// by Net Operator staging. For Stage 2, check only the batch that owns the
// Supervisor's Namespace Execute slot. Use a direct API reader under cutover
// protection immediately before switching the provider. Retry with fresh staging references
// as addresses or ownership change.
func CheckNamespaces(ctx context.Context, reader client.Reader, namespaces []string, staging StagingReferences) ([]Blocker, error) {
	source, err := DiscoverNamespaces(ctx, reader, namespaces)
	if err != nil {
		return nil, err
	}
	blockers := slices.Clone(source.Issues)
	inventory := Inventory{VIPAllocations: staging.VIPAllocations}
	stagedSources := make(map[api.NamespacedName]struct{})
	addWorkload := func(kind string, ref types.NamespacedName, uid types.UID, network SourceNetwork, portGroupID string, ips []string) {
		staged, found := staging.Workloads[uid]
		if !found {
			blockers = append(blockers, Blocker{ref, "ReservationMissing"})
			return
		}
		stagedSources[api.NamespacedName{Namespace: staged.Resource.Namespace, Name: staged.Resource.Name}] = struct{}{}
		inventory.Workloads = append(inventory.Workloads, Workload{Reservation: staged.Resource, UID: staged.UID, Source: network, IPs: ips, PortGroupID: portGroupID,
			owner: stagingSource{Kind: kind, Namespace: ref.Namespace, Name: ref.Name, UID: uid}})
	}
	for _, iface := range source.Interfaces {
		addWorkload("NetworkInterface", iface.Interface, iface.UID, iface.SourceNetwork, iface.PortGroupID, iface.IPs)
	}
	for _, allocation := range source.Allocations {
		addWorkload("IPAddressAllocation", allocation.Allocation, allocation.UID, allocation.SourceNetwork, "", []string{allocation.IP})
	}
	for _, vip := range source.VIPs {
		staged, found := staging.VIPs[vip]
		if !found {
			blockers = append(blockers, Blocker{vip.Service, "VIPAllocationMissing"})
			continue
		}
		stagedSources[api.NamespacedName{Namespace: staged.Resource.Namespace, Name: staged.Resource.Name}] = struct{}{}
		inventory.VIPs = append(inventory.VIPs, VIP{Allocation: staged.Resource, UID: staged.UID, Frontend: staged.Frontend, IP: vip.IP,
			owner: stagingSource{Kind: "Service", Namespace: vip.Service.Namespace, Name: vip.Service.Name, UID: vip.UID, VIP: vip.IP}})
	}
	if len(blockers) != 0 {
		return blockers, nil
	}
	if len(inventory.VIPs) != 0 {
		first := inventory.VIPs[0]
		for _, vip := range inventory.VIPs[1:] {
			if vip.Frontend != first.Frontend {
				return nil, fmt.Errorf("staged VIP allocation %s uses LB VPC %q and IPBlock %q, but allocation %s uses LB VPC %q and IPBlock %q",
					vip.Allocation, vip.Frontend.VPCPath, vip.Frontend.IPBlock, first.Allocation, first.Frontend.VPCPath, first.Frontend.IPBlock)
			}
		}
		if err := verifyStagingFrontend(ctx, reader, first.Frontend); err != nil {
			return nil, err
		}
	}
	blockers, err = Check(ctx, reader, inventory)
	if err != nil || len(blockers) != 0 {
		return blockers, err
	}
	// Admission protects workload mutations, but controllers can still publish
	// addresses while we are checking staging objects and paging through NSX.
	current, err := DiscoverNamespaces(ctx, reader, namespaces)
	if err != nil || len(current.Issues) != 0 {
		return current.Issues, err
	}
	for _, namespace := range namespaces {
		if source.namespaceUIDs[namespace] != current.namespaceUIDs[namespace] {
			return []Blocker{{Resource: types.NamespacedName{Name: namespace}, Reason: "SourceNamespaceChanged"}}, nil
		}
	}
	if !reflect.DeepEqual(source, current) {
		return []Blocker{{Reason: "SourceInventoryChanged"}}, nil
	}
	// A child transfer that already references one of this batch's staged
	// sources is unresolved at the provider barrier. Namespace/name references
	// alone do not prove that it belongs to the current Execute generation.
	transitions := &unstructured.UnstructuredList{}
	transitions.SetGroupVersionKind(api.GroupVersion.WithKind("NetworkResourceTransitionList"))
	if err := reader.List(ctx, transitions); err != nil {
		return nil, fmt.Errorf("listing NetworkResourceTransitions for the protected inventory barrier: %w", err)
	}
	for i := range transitions.Items {
		item := &transitions.Items[i]
		if !item.GetDeletionTimestamp().IsZero() {
			continue
		}
		var child api.NetworkResourceTransition
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &child); err != nil {
			return nil, fmt.Errorf("decoding NetworkResourceTransition %s/%s for the protected inventory barrier: %w", item.GetNamespace(), item.GetName(), err)
		}
		if transitionReferencesStagedSource(&child, stagedSources) {
			return []Blocker{{Resource: types.NamespacedName{Namespace: item.GetNamespace(), Name: item.GetName()}, Reason: "NetworkResourceTransitionOverlapsProtectedInventory"}}, nil
		}
	}
	return nil, nil
}

func transitionReferencesStagedSource(child *api.NetworkResourceTransition, sources map[api.NamespacedName]struct{}) bool {
	if child == nil {
		return false
	}
	contains := func(ref api.NamespacedName) bool {
		_, found := sources[ref]
		return found
	}
	for _, operation := range child.Spec.SubnetPortCutovers {
		if contains(operation.SubnetIPReservation) {
			return true
		}
	}
	for _, operation := range child.Spec.SubnetPortReverts {
		if contains(operation.SubnetIPReservation) {
			return true
		}
	}
	for _, operation := range child.Spec.IPAddressAllocationMoves {
		if contains(operation.Source) || contains(operation.Target) {
			return true
		}
	}
	return false
}
