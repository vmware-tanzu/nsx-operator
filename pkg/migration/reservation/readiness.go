// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

// Package reservation verifies Net Operator staging before migration cutover.
package reservation

import (
	"context"
	"fmt"
	"net/netip"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

const StagingNamespace = "vmware-system-net-staging"

// Workload identifies the exact addresses of a source interface or standalone
// allocation. The caller correlates the Net Operator-owned reservation with the
// source object using its ownership metadata.
type Workload struct {
	Reservation types.NamespacedName
	UID         types.UID
	Source      SourceNetwork
	IPs         []string
	PortGroupID string
	owner       stagingSource
}

// VIP identifies an exact Service VIP reservation under the shared LB VPC.
// The producer must verify the staging namespace's VPC configuration and IPBlock.
type VIP struct {
	Allocation types.NamespacedName
	UID        types.UID
	Frontend   VIPFrontend
	IP         string
	owner      stagingSource
}

// Inventory must be rebuilt from live protected workloads before each check and
// immediately before cutover. Empty inventory is permitted only after discovery
// has successfully established that the migration scope has no addresses.
type Inventory struct {
	Workloads      []Workload
	VIPs           []VIP
	VIPAllocations VIPAllocationReader
}

type Blocker struct {
	Resource types.NamespacedName
	Reason   string
}

// +kubebuilder:rbac:groups=crd.nsx.vmware.com,resources=ipaddressallocations;subnetipreservations;subnets,verbs=get

// Check reads through a direct API reader. Missing, deleting, replaced, pending
// or mismatched resources block cutover. API errors abort verification. This
// function never creates, updates or deletes Net Operator-owned resources.
// A successful observation is not a lock: callers must retain admission
// protection and Net Operator must recheck each transfer before executing it.
func Check(ctx context.Context, reader client.Reader, inventory Inventory) ([]Blocker, error) {
	if reader == nil {
		return nil, fmt.Errorf("reservation reader is required")
	}
	seen := map[string]bool{}
	claims := map[addressClaim]types.NamespacedName{}
	validate := func(kind string, ref types.NamespacedName, uid types.UID) error {
		key := kind + ":" + ref.String()
		if ref.Namespace != StagingNamespace || ref.Name == "" || uid == "" || seen[key] {
			return fmt.Errorf("invalid or duplicate %s identity %s", kind, ref)
		}
		seen[key] = true
		return nil
	}
	// Validate the complete expected set before making observations.
	for _, w := range inventory.Workloads {
		if err := validate("SubnetIPReservation", w.Reservation, w.UID); err != nil {
			return nil, err
		}
		if w.Source.VDN == "" || w.Source.VDNUID == "" || !validIPs(w.IPs) {
			return nil, fmt.Errorf("invalid source VDN or workload addresses for %s", w.Reservation)
		}
	}
	for _, v := range inventory.VIPs {
		if err := validate("IPAddressAllocation", v.Allocation, v.UID); err != nil {
			return nil, err
		}
		if v.Frontend.IPBlock == "" || v.Frontend.VPCPath == "" || !validIPs([]string{v.IP}) {
			return nil, fmt.Errorf("invalid VIP, VPC or IPBlock for %s", v.Allocation)
		}
		if err := addClaim(claims, addressClaim{target: "the shared LB VPC", ip: v.IP}, v.Allocation); err != nil {
			return nil, err
		}
	}
	if len(inventory.VIPs) > 0 && inventory.VIPAllocations == nil {
		return nil, fmt.Errorf("a realized NSX VIP allocation reader is required")
	}
	var blockers []Blocker
	linkTargets := map[sourceVDN]linkObservation{}
	stagingSubnets := map[string]targetObservation{}
	for _, w := range inventory.Workloads {
		source := sourceVDN{name: w.Source.VDN, uid: w.Source.VDNUID}
		target, checked := linkTargets[source]
		if !checked {
			var err error
			target, err = readLinkTarget(ctx, reader, source)
			if err != nil {
				return nil, err
			}
			linkTargets[source] = target
			if target.reason != "" {
				blockers = append(blockers, Blocker{types.NamespacedName{Name: source.name}, target.reason})
			}
		}
		if target.reason != "" {
			continue
		}
		if (w.PortGroupID != "" && !target.dvpgs.Has(w.PortGroupID)) ||
			(w.owner.Kind == "NetworkInterface" && w.PortGroupID == "" && len(target.dvpgs) > 1) {
			ref := types.NamespacedName{Namespace: w.owner.Namespace, Name: w.owner.Name}
			if ref.Name == "" {
				ref = w.Reservation
			}
			blockers = append(blockers, Blocker{ref, "InterfaceDVPGUnresolved"})
			continue
		}
		for _, ip := range w.IPs {
			if err := addClaim(claims, addressClaim{target: "Subnet " + target.path, ip: ip}, w.Reservation); err != nil {
				return nil, err
			}
		}
		var obj vpc.SubnetIPReservation
		err := reader.Get(ctx, w.Reservation, &obj)
		if apierrors.IsNotFound(err) {
			blockers = append(blockers, Blocker{w.Reservation, "ReservationMissing"})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading reservation %s: %w", w.Reservation, err)
		}
		reason := ""
		switch {
		case obj.UID != w.UID || !obj.DeletionTimestamp.IsZero() || !stagingOwnerMatches(&obj, w.owner):
			reason = "ReservationIdentityChanged"
		case !workloadReservationMatches(obj.Spec, w.IPs):
			reason = "ReservationSpecMismatch"
		case !ready(obj.Status.Conditions):
			reason = "ReservationNotReady"
		case !matchesReservationIPs(obj.Status.IPs, w.IPs):
			reason = "ReservationAddressMismatch"
		}
		if reason != "" {
			blockers = append(blockers, Blocker{w.Reservation, reason})
			continue
		}
		subnet, checked := stagingSubnets[obj.Spec.Subnet]
		if !checked {
			subnet, err = readStagingSubnet(ctx, reader, obj.Spec.Subnet)
			if err != nil {
				return nil, err
			}
			stagingSubnets[obj.Spec.Subnet] = subnet
		}
		if subnet.reason != "" {
			blockers = append(blockers, Blocker{w.Reservation, subnet.reason})
		} else if subnet.path != target.path {
			blockers = append(blockers, Blocker{w.Reservation, "StagingSubnetBackingMismatch"})
		}
	}
	backends := map[string]map[types.UID][]model.VpcIpAddressAllocation{}
	for _, v := range inventory.VIPs {
		var obj vpc.IPAddressAllocation
		err := reader.Get(ctx, v.Allocation, &obj)
		if apierrors.IsNotFound(err) {
			blockers = append(blockers, Blocker{v.Allocation, "VIPAllocationMissing"})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading VIP allocation %s: %w", v.Allocation, err)
		}
		reason := ""
		switch {
		case obj.UID != v.UID || !obj.DeletionTimestamp.IsZero() || !stagingOwnerMatches(&obj, v.owner):
			reason = "VIPAllocationIdentityChanged"
		case !vipAllocationMatches(obj.Spec, v):
			reason = "VIPAllocationSpecMismatch"
		case !ready(obj.Status.Conditions):
			reason = "VIPAllocationNotReady"
		case !sameVIP(obj.Status.AllocationIPs, v.IP):
			reason = "VIPAllocationAddressMismatch"
		}
		if reason != "" {
			blockers = append(blockers, Blocker{v.Allocation, reason})
			continue
		}
		path := v.Frontend.VPCPath
		byOwner, checked := backends[path]
		if !checked {
			allocations, err := inventory.VIPAllocations.ListVIPAllocations(ctx, path)
			if err != nil {
				return nil, fmt.Errorf("listing realized VIP allocations in %s: %w", path, err)
			}
			byOwner = indexVIPAllocations(allocations)
			backends[path] = byOwner
		}
		if !vipBackingMatches(byOwner[v.UID], v) {
			blockers = append(blockers, Blocker{v.Allocation, "VIPAllocationBackingMismatch"})
		}
	}
	return blockers, nil
}

func workloadReservationMatches(spec vpc.SubnetIPReservationSpec, ips []string) bool {
	if spec.Subnet == "" || (spec.IPAddressType != "" && spec.IPAddressType != vpc.IPAddressTypeIPv4) {
		return false
	}
	if spec.NumberOfIPs != 0 {
		return spec.NumberOfIPs == len(ips) && len(spec.ReservedIPs) == 0
	}
	return matchesReservationIPs(spec.ReservedIPs, ips)
}

func vipAllocationMatches(spec vpc.IPAddressAllocationSpec, vip VIP) bool {
	if spec.UsedFor != vpc.UsedForLBFrontend || spec.IPBlockName != vip.Frontend.IPBlock || spec.IPv6AllocationPrefixLength != 0 ||
		(spec.IPAddressType != "" && spec.IPAddressType != vpc.IPAllocationIPAddressTypeIPv4) {
		return false
	}
	if spec.AllocationSize != 0 {
		return spec.AllocationSize == 1 && spec.AllocationIPs == ""
	}
	return sameVIP(spec.AllocationIPs, vip.IP)
}

type addressClaim struct {
	target string
	ip     string
}

func addClaim(claims map[addressClaim]types.NamespacedName, claim addressClaim, ref types.NamespacedName) error {
	if previous, exists := claims[claim]; exists {
		return fmt.Errorf("%s and %s both claim %s on %s", previous, ref, claim.ip, claim.target)
	}
	claims[claim] = ref
	return nil
}

func sameVIP(observed, expected string) bool {
	if prefix, err := netip.ParsePrefix(observed); err == nil && prefix.Addr().Is4() && prefix.IsSingleIP() {
		observed = prefix.Addr().String()
	}
	return observed == expected
}

func ready(conditions []vpc.Condition) bool {
	found := false
	for _, c := range conditions {
		if c.Type == vpc.Ready {
			if c.Status != corev1.ConditionTrue {
				return false
			}
			found = true
		}
	}
	return found
}

func validIPs(ips []string) bool {
	if len(ips) == 0 {
		return false
	}
	seen := map[netip.Addr]bool{}
	for _, s := range ips {
		ip, err := netip.ParseAddr(s)
		if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() || seen[ip] {
			return false
		}
		seen[ip] = true
	}
	return true
}
