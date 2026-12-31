// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

// StagingSourceAnnotation identifies the source object recorded by Net Operator.
const StagingSourceAnnotation = "migration.network.vmware.com/source-ref"

type stagingSource struct {
	Kind      string    `json:"kind"`
	Namespace string    `json:"namespace"`
	Name      string    `json:"name"`
	UID       types.UID `json:"uid"`
	VIP       string    `json:"vip,omitempty"`
}

// StagingObserver reads the reservations created by Net Operator. Its direct
// reader needs list access to SubnetIPReservations and IPAddressAllocations
// in StagingNamespace.
type StagingObserver struct {
	Reader         client.Reader
	Frontend       VIPFrontend
	VIPAllocations VIPAllocationReader
}

// Observe builds fresh references for the namespace batch. CheckNamespaces
// verifies coverage and readiness from the live source and staging objects.
func (o StagingObserver) Observe(ctx context.Context, namespaces []string) (StagingReferences, error) {
	if o.Reader == nil || len(namespaces) == 0 {
		return StagingReferences{}, fmt.Errorf("staging observer requires a reader and namespace batch")
	}
	batch := sets.New(namespaces...)
	scope := client.InNamespace(StagingNamespace)
	refs := StagingReferences{
		Workloads:      make(map[types.UID]StagedReservation),
		VIPs:           make(map[SourceVIP]StagedVIP),
		VIPAllocations: o.VIPAllocations,
	}
	var workloads vpc.SubnetIPReservationList
	if err := o.Reader.List(ctx, &workloads, scope); err != nil {
		return StagingReferences{}, fmt.Errorf("listing staged workload reservations: %w", err)
	}
	for i := range workloads.Items {
		obj := &workloads.Items[i]
		owner, staged, err := readStagedSource(obj, batch)
		if err != nil {
			return StagingReferences{}, err
		}
		if owner == nil {
			continue
		}
		if (owner.Kind != "NetworkInterface" && owner.Kind != "IPAddressAllocation") || owner.VIP != "" {
			return StagingReferences{}, fmt.Errorf("workload reservation %s has source kind %q and VIP %q, expected NetworkInterface or IPAddressAllocation with an empty VIP", staged.Resource, owner.Kind, owner.VIP)
		}
		if previous, exists := refs.Workloads[owner.UID]; exists {
			return StagingReferences{}, fmt.Errorf("reservations %s and %s both identify source UID %s", previous.Resource, staged.Resource, owner.UID)
		}
		refs.Workloads[owner.UID] = staged
	}

	var allocations vpc.IPAddressAllocationList
	if err := o.Reader.List(ctx, &allocations, scope); err != nil {
		return StagingReferences{}, fmt.Errorf("listing staged VIP allocations: %w", err)
	}
	for i := range allocations.Items {
		obj := &allocations.Items[i]
		if obj.Spec.IPAddressType == vpc.IPAllocationIPAddressTypeIPv6 || obj.Spec.IPv6AllocationPrefixLength != 0 {
			continue
		}
		owner, staged, err := readStagedSource(obj, batch)
		if err != nil {
			return StagingReferences{}, err
		}
		if owner == nil {
			continue
		}
		if owner.Kind != "Service" {
			return StagingReferences{}, fmt.Errorf("VIP allocation %s has source kind %q, expected Service", staged.Resource, owner.Kind)
		}
		ip, err := stagedVIPAddress(obj, owner.VIP)
		if err != nil {
			return StagingReferences{}, err
		}
		if ip == "" {
			// A size-based request learns its address when it is ready.
			// CheckNamespaces will report any expected VIP without a match.
			continue
		}
		key := SourceVIP{Service: types.NamespacedName{Namespace: owner.Namespace, Name: owner.Name}, UID: owner.UID, IP: ip}
		if previous, exists := refs.VIPs[key]; exists {
			return StagingReferences{}, fmt.Errorf("allocations %s and %s both identify Service %s VIP %s", previous.Resource, staged.Resource, key.Service, key.IP)
		}
		frontend := o.Frontend
		// Net Operator's staging allocation records the selected frontend block.
		// The caller supplies the independently checkpointed shared LB VPC; the
		// readiness check then verifies that NSX realized this exact block/IP in
		// that VPC.
		if frontend.IPBlock == "" {
			frontend.IPBlock = obj.Spec.IPBlockName
		}
		refs.VIPs[key] = StagedVIP{StagedReservation: staged, Frontend: frontend}
	}
	return refs, nil
}

func readStagedSource(obj client.Object, batch sets.Set[string]) (*stagingSource, StagedReservation, error) {
	if !obj.GetDeletionTimestamp().IsZero() {
		return nil, StagedReservation{}, nil
	}
	ref := client.ObjectKeyFromObject(obj)
	var owner stagingSource
	// A malformed annotation cannot identify a source. It cannot satisfy live
	// inventory and should not stop an unrelated namespace from migrating.
	if json.Unmarshal([]byte(obj.GetAnnotations()[StagingSourceAnnotation]), &owner) != nil || !batch.Has(owner.Namespace) {
		return nil, StagedReservation{}, nil
	}
	if owner.Name == "" || owner.UID == "" || obj.GetUID() == "" {
		return nil, StagedReservation{}, fmt.Errorf("staged resource %s has incomplete identity (source name=%q, source UID=%q, reservation UID=%q), each field is required", ref, owner.Name, owner.UID, obj.GetUID())
	}
	return &owner, StagedReservation{Resource: ref, UID: obj.GetUID()}, nil
}

func stagedVIPAddress(obj *vpc.IPAddressAllocation, annotated string) (string, error) {
	value := obj.Spec.AllocationIPs
	if value == "" {
		value = annotated
		if value == "" && ready(obj.Status.Conditions) {
			value = obj.Status.AllocationIPs
		}
	}
	if value == "" && !ready(obj.Status.Conditions) {
		return "", nil
	}
	ip, ok := exactIPv4(value)
	if !ok || (annotated != "" && !sameVIP(annotated, ip)) {
		return "", fmt.Errorf("VIP allocation %s has an invalid or conflicting source IPv4 VIP (allocation=%q, annotated=%q)", client.ObjectKeyFromObject(obj), value, annotated)
	}
	return ip, nil
}

func exactIPv4(value string) (string, bool) {
	if prefix, err := netip.ParsePrefix(value); err == nil && prefix.IsSingleIP() {
		value = prefix.Addr().String()
	}
	ip, err := netip.ParseAddr(value)
	return ip.String(), err == nil && ip.Is4() && !ip.IsUnspecified() && !ip.IsMulticast()
}

func stagingOwnerMatches(obj client.Object, expected stagingSource) bool {
	// Check can also be used with an inventory correlated by an external caller.
	if expected.UID == "" {
		return true
	}
	var current stagingSource
	if json.Unmarshal([]byte(obj.GetAnnotations()[StagingSourceAnnotation]), &current) != nil {
		return false
	}
	if current.VIP != "" && !sameVIP(current.VIP, expected.VIP) {
		return false
	}
	// The VIP annotation is optional. The spec, status and NSX allocation
	// must still independently identify the exact live Service address.
	current.VIP = ""
	expected.VIP = ""
	return current == expected
}
