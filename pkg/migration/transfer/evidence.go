/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"fmt"
	"net/netip"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

// IdentityBinding is the previously persisted namespace and resource identity.
// Binding and retention are the caller's responsibility; names do not bind UIDs.
type IdentityBinding struct {
	Ref                     api.NamespacedName
	NamespaceUID, ObjectUID types.UID
}

// CheckIdentity requires a live namespace and object matching a persisted binding.
// A missing source after consumption must instead be verified through the owning
// component's retained lifecycle evidence; it is not a matching live object.
func CheckIdentity(binding IdentityBinding, namespace *corev1.Namespace, object metav1.Object) error {
	if err := checkIdentityIncludingDeleting(binding, namespace, object); err != nil {
		return err
	}
	if !object.GetDeletionTimestamp().IsZero() {
		return fmt.Errorf("object identity mismatch or deletion for %s/%s", binding.Ref.Namespace, binding.Ref.Name)
	}
	return nil
}

func checkIdentityIncludingDeleting(binding IdentityBinding, namespace *corev1.Namespace, object metav1.Object) error {
	if !validRef(binding.Ref) || binding.NamespaceUID == "" || binding.ObjectUID == "" {
		return fmt.Errorf("incomplete identity binding for %s/%s", binding.Ref.Namespace, binding.Ref.Name)
	}
	if namespace == nil || object == nil {
		return fmt.Errorf("missing live namespace or object for %s/%s", binding.Ref.Namespace, binding.Ref.Name)
	}
	if namespace.Name != binding.Ref.Namespace || namespace.UID != binding.NamespaceUID || !namespace.DeletionTimestamp.IsZero() {
		return fmt.Errorf("namespace identity mismatch or deletion for %s", binding.Ref.Namespace)
	}
	if object.GetNamespace() != binding.Ref.Namespace || object.GetName() != binding.Ref.Name || object.GetUID() != binding.ObjectUID {
		return fmt.Errorf("object identity mismatch or deletion for %s/%s", binding.Ref.Namespace, binding.Ref.Name)
	}
	return nil
}

// PortRealization is read directly from NSX for the bound port. Realized is
// true only when the caller has verified ownership and realization for the
// current intent. A still-converging port yields incomplete evidence.
type PortRealization struct {
	Realized                                         bool
	PortSettingPath, LogicalSwitchUUID, AttachmentID string
	IPs                                              []string
}

// ObserveSubnetPortReady requires agreement between the intended subnet and
// PortSetting, current NSX realization, and the published port status.
func ObserveSubnetPortReady(binding IdentityBinding, namespace *corev1.Namespace, port *vpc.SubnetPort, subnetName, logicalSwitchUUID, portSettingName, portSettingPath string, backend PortRealization, expectedIPs []string) (bool, error) {
	if port == nil {
		return false, nil
	}
	if err := CheckIdentity(binding, namespace, port); err != nil {
		return false, err
	}
	if subnetName == "" || logicalSwitchUUID == "" || portSettingName == "" || portSettingPath == "" {
		return false, fmt.Errorf("missing expected Subnet, logical switch UUID or PortSetting")
	}
	if port.Spec.Subnet != subnetName || port.Spec.SubnetSet != "" {
		return false, fmt.Errorf("SubnetPort %s/%s requested subnet mismatch", port.Namespace, port.Name)
	}
	if port.Spec.PortSettingName != portSettingName {
		return false, fmt.Errorf("SubnetPort %s/%s PortSetting name mismatch", port.Namespace, port.Name)
	}
	expected, err := normalizeIPs(expectedIPs)
	if err != nil {
		return false, fmt.Errorf("invalid expected IPs: %w", err)
	}
	ready, err := readyCondition(port.Status.Conditions)
	if err != nil || !ready {
		return false, err
	}
	if !backend.Realized || backend.PortSettingPath == "" || backend.LogicalSwitchUUID == "" || backend.AttachmentID == "" || len(backend.IPs) == 0 {
		return false, nil
	}
	if backend.PortSettingPath != portSettingPath {
		return false, fmt.Errorf("SubnetPort %s/%s backend PortSetting path mismatch", port.Namespace, port.Name)
	}
	if backend.LogicalSwitchUUID != logicalSwitchUUID {
		return false, fmt.Errorf("SubnetPort %s/%s backend subnet mismatch", port.Namespace, port.Name)
	}
	live, err := normalizeIPs(backend.IPs)
	if err != nil || !equal(live, expected) {
		return false, fmt.Errorf("SubnetPort %s/%s backend address mismatch", port.Namespace, port.Name)
	}
	config := port.Status.NetworkInterfaceConfig
	if config.LogicalSwitchUUID != backend.LogicalSwitchUUID || port.Status.Attachment.ID != backend.AttachmentID || len(config.IPAddresses) == 0 {
		return false, nil
	}
	var addresses []string
	for _, entry := range config.IPAddresses {
		if entry.IPAddress == "" {
			return false, nil
		}
		if prefix, err := netip.ParsePrefix(entry.IPAddress); err == nil {
			addresses = append(addresses, prefix.Addr().String())
		} else if address, err := netip.ParseAddr(entry.IPAddress); err == nil && address.Zone() == "" {
			addresses = append(addresses, address.String())
		} else {
			return false, nil
		}
	}
	actual, err := normalizeIPs(addresses)
	if err != nil || !equal(actual, expected) {
		return false, nil
	}
	return true, nil
}

// DetachmentEvidence comes from the workload owner after checking the actual
// backing and all vNIC consumers. A VIF attachment ID is not a detach signal.
type DetachmentEvidence struct {
	PortUID      types.UID
	NamespaceUID types.UID
	Confirmed    bool
}

func ObserveSubnetPortDetached(binding IdentityBinding, namespace *corev1.Namespace, port *vpc.SubnetPort, evidence DetachmentEvidence) (bool, error) {
	if port != nil {
		if err := checkIdentityIncludingDeleting(binding, namespace, port); err != nil {
			return false, err
		}
	} else if !validRef(binding.Ref) || binding.ObjectUID == "" || binding.NamespaceUID == "" || namespace == nil || namespace.Name != binding.Ref.Namespace || namespace.UID != binding.NamespaceUID || !namespace.DeletionTimestamp.IsZero() {
		return false, fmt.Errorf("missing or mismatched namespace or port identity")
	}
	if !evidence.Confirmed {
		return false, nil
	}
	if evidence.PortUID != binding.ObjectUID || evidence.NamespaceUID != binding.NamespaceUID {
		return false, fmt.Errorf("detachment evidence does not match SubnetPort identity")
	}
	return true, nil
}

// ReservationRealization is read directly from NSX. Realized is true only
// when the caller verifies the reservation's identity, backing subnet and
// realization for the current intent.
type ReservationRealization struct {
	Realized bool
	IPs      []string
}

// ObserveReservationReady requires both NSX and the CR to report the exact
// protected addresses.
func ObserveReservationReady(binding IdentityBinding, namespace *corev1.Namespace, reservation *vpc.SubnetIPReservation, subnetName string, expectedIPs []string, backend ReservationRealization) (bool, error) {
	if reservation == nil {
		return false, nil
	}
	if err := CheckIdentity(binding, namespace, reservation); err != nil {
		return false, err
	}
	if subnetName == "" {
		return false, fmt.Errorf("missing expected Subnet name")
	}
	expected, err := normalizeIPs(expectedIPs)
	if err != nil {
		return false, fmt.Errorf("invalid expected IPs: %w", err)
	}
	if reservation.Spec.Subnet != subnetName {
		return false, fmt.Errorf("reservation %s/%s subnet mismatch", reservation.Namespace, reservation.Name)
	}
	if len(reservation.Spec.ReservedIPs) > 0 {
		requested, err := normalizeReservationIPs(reservation.Spec.ReservedIPs, len(expected))
		if err != nil {
			return false, fmt.Errorf("reservation %s/%s requested addresses cannot be verified as exact IPs: %w", reservation.Namespace, reservation.Name, err)
		}
		if !equal(requested, expected) {
			return false, fmt.Errorf("reservation %s/%s requested address mismatch", reservation.Namespace, reservation.Name)
		}
	}
	ready, err := readyCondition(reservation.Status.Conditions)
	if err != nil || !ready {
		return false, err
	}
	if !backend.Realized || len(backend.IPs) == 0 {
		return false, nil
	}
	live, err := normalizeReservationIPs(backend.IPs, len(expected))
	if err != nil || !equal(live, expected) {
		return false, fmt.Errorf("reservation %s/%s backend address mismatch or non-exact evidence", reservation.Namespace, reservation.Name)
	}
	actual, err := normalizeReservationIPs(reservation.Status.IPs, len(expected))
	return err == nil && equal(actual, expected), nil
}

// normalizeReservationIPs expands only as many addresses as the protected
// inventory can hold. This also rejects overlapping entries.
func normalizeReservationIPs(entries []string, limit int) ([]string, error) {
	var ips []string
	for _, entry := range entries {
		start, end, err := reservationIPBounds(entry)
		if err != nil {
			return nil, err
		}
		for ip := start; ; ip = ip.Next() {
			if len(ips) == limit {
				return nil, fmt.Errorf("reservation exceeds the expected address count")
			}
			ips = append(ips, ip.String())
			if ip == end {
				break
			}
		}
	}
	return normalizeIPs(ips)
}

func reservationIPBounds(entry string) (netip.Addr, netip.Addr, error) {
	if prefix, err := netip.ParsePrefix(entry); err == nil {
		start := prefix.Masked().Addr()
		last := start.AsSlice()
		for bit := prefix.Bits(); bit < start.BitLen(); bit++ {
			last[bit/8] |= 1 << (7 - bit%8)
		}
		end, _ := netip.AddrFromSlice(last)
		return start, end, nil
	}
	first, last, ranged := strings.Cut(entry, "-")
	if !ranged {
		last = first
	}
	start, errStart := netip.ParseAddr(first)
	end, errEnd := netip.ParseAddr(last)
	if errStart != nil || errEnd != nil || start.Zone() != "" || end.Zone() != "" ||
		start.BitLen() != end.BitLen() || start.Is4In6() != end.Is4In6() || start.Compare(end) > 0 {
		return netip.Addr{}, netip.Addr{}, fmt.Errorf("invalid reservation address or range %q", entry)
	}
	return start, end, nil
}

// VerifiedRevertIPs obtains evidence for Aggregate from the restored reservation.
// The caller must verify that subnetName represents the original backing subnet.
func VerifiedRevertIPs(op Operation, binding IdentityBinding, namespace *corev1.Namespace, reservation *vpc.SubnetIPReservation, subnetName string, backend ReservationRealization) ([]string, bool, error) {
	if op.Type != SubnetPortRevert || !validRef(op.Source) || op.Target != binding.Ref {
		return nil, false, fmt.Errorf("invalid revert operation or reservation identity")
	}
	ready, err := ObserveReservationReady(binding, namespace, reservation, subnetName, op.IPs, backend)
	if err != nil || !ready {
		return nil, false, err
	}
	ips, err := normalizeIPs(op.IPs)
	return ips, err == nil, err
}

// AllocationEvidence joins the current CR to a direct NSX lookup. The caller
// verifies the intended VPC, allocation policy and ownership before reporting
// realization. Equal IPs alone do not prove two CRs refer to the same allocation.
type AllocationEvidence struct {
	Binding    IdentityBinding
	Namespace  *corev1.Namespace
	Allocation *vpc.IPAddressAllocation
	// The caller verifies current intent, ownership and realization via direct
	// NSX reads. Missing evidence is pending. The caller reports authoritative
	// conflicts found during lookup separately.
	BackendID       string
	BackendIP       string
	BackendRealized bool
}

// ConsumedAllocation is a durable, owner-verified checkpoint retained before
// source cleanup. A missing source without this record cannot be adopted.
type ConsumedAllocation struct {
	Binding   IdentityBinding
	BackendID string
	IP        string
}

// ObserveAllocationReady checks a ready allocation's current exact IP and a
// caller-verified backend identity against the protected inventory.
func ObserveAllocationReady(e AllocationEvidence, expectedIP string) (bool, error) {
	if e.Allocation == nil {
		return false, nil
	}
	expected, err := normalizeIPs([]string{expectedIP})
	if err != nil {
		return false, fmt.Errorf("invalid expected IP: %w", err)
	}
	ip, ready, err := allocationIP(e)
	if err != nil || !ready {
		return false, err
	}
	if ip != expected[0] {
		return false, fmt.Errorf("allocation %s/%s address mismatch", e.Binding.Ref.Namespace, e.Binding.Ref.Name)
	}
	return true, nil
}

// VerifiedMoveIPs checks a live target and either a live source or its retained
// checkpoint against independently verified backend identity. A false ready
// result with no error means the caller should leave this move's verified IPs
// absent so Aggregate reports it as pending. Errors indicate conflicting or
// insufficient identity/address evidence. This function never queries NSX or
// creates/persists the checkpoint itself.
func VerifiedMoveIPs(source AllocationEvidence, consumed *ConsumedAllocation, target AllocationEvidence) ([]string, bool, error) {
	if source.Binding.Ref == target.Binding.Ref {
		return nil, false, fmt.Errorf("source and target allocation references are identical")
	}
	targetIP, ready, err := allocationIP(target)
	if err != nil {
		return nil, false, fmt.Errorf("target: %w", err)
	}
	if !ready {
		return nil, false, nil
	}
	var sourceIP, backendID string
	if source.Allocation != nil && !source.Allocation.DeletionTimestamp.IsZero() {
		if err := checkIdentityIncludingDeleting(source.Binding, source.Namespace, source.Allocation); err != nil {
			return nil, false, fmt.Errorf("source: %w", err)
		}
		if consumed == nil {
			return nil, false, nil
		}
	}
	if source.Allocation != nil && source.Allocation.DeletionTimestamp.IsZero() {
		sourceIP, ready, err = allocationIP(source)
		if err != nil {
			return nil, false, fmt.Errorf("source: %w", err)
		}
		if !ready {
			return nil, false, nil
		}
		backendID = source.BackendID
		if consumed != nil {
			ips, err := normalizeIPs([]string{consumed.IP})
			if err != nil || consumed.Binding != source.Binding || consumed.BackendID != backendID || ips[0] != sourceIP {
				return nil, false, fmt.Errorf("consumed source checkpoint disagrees with live source")
			}
		}
	} else {
		if consumed == nil || consumed.Binding != source.Binding || !validRef(consumed.Binding.Ref) || consumed.Binding.NamespaceUID == "" || consumed.Binding.ObjectUID == "" || consumed.BackendID == "" {
			return nil, false, fmt.Errorf("missing or invalid consumed source identity checkpoint")
		}
		if source.Namespace == nil || source.Namespace.Name != source.Binding.Ref.Namespace || source.Namespace.UID != source.Binding.NamespaceUID || !source.Namespace.DeletionTimestamp.IsZero() {
			return nil, false, fmt.Errorf("consumed source namespace identity mismatch or deletion")
		}
		ips, err := normalizeIPs([]string{consumed.IP})
		if err != nil {
			return nil, false, fmt.Errorf("invalid consumed source address: %w", err)
		}
		sourceIP = ips[0]
		backendID = consumed.BackendID
	}
	if backendID == "" || target.BackendID == "" || backendID != target.BackendID {
		return nil, false, fmt.Errorf("allocation backend identity missing or mismatched")
	}
	if sourceIP != targetIP {
		return nil, false, fmt.Errorf("source and target allocation addresses differ")
	}
	return []string{targetIP}, true, nil
}
func allocationIP(e AllocationEvidence) (string, bool, error) {
	if e.Allocation == nil {
		return "", false, nil
	}
	if err := CheckIdentity(e.Binding, e.Namespace, e.Allocation); err != nil {
		return "", false, err
	}
	ready, err := readyCondition(e.Allocation.Status.Conditions)
	if err != nil {
		return "", false, err
	}
	if !ready {
		return "", false, nil
	}
	if e.Allocation.Status.AllocationIPs == "" || e.BackendID == "" || e.BackendIP == "" || !e.BackendRealized {
		return "", false, nil
	}
	ip, err := exactAllocationIP(e.BackendIP)
	if err != nil {
		return "", false, fmt.Errorf("backend allocation does not contain a single exact IP: %w", err)
	}
	spec := e.Allocation.Spec
	if spec.AllocationIPs != "" {
		requested, err := exactAllocationIP(spec.AllocationIPs)
		if err != nil || requested != ip {
			return "", false, fmt.Errorf("allocation requested address mismatch")
		}
	}
	family := vpc.IPAllocationIPAddressTypeIPv6
	if netip.MustParseAddr(ip).Is4() {
		family = vpc.IPAllocationIPAddressTypeIPv4
	}
	if spec.IPAddressType != "" && spec.IPAddressType != family {
		return "", false, fmt.Errorf("allocation spec address family does not match the backend IP")
	}
	// The allocation builder uses sizing only for requests without an explicit IP.
	if spec.AllocationIPs == "" && ((family == vpc.IPAllocationIPAddressTypeIPv4 && spec.AllocationSize > 1) ||
		(family == vpc.IPAllocationIPAddressTypeIPv6 && spec.IPv6AllocationPrefixLength != 0 && spec.IPv6AllocationPrefixLength != 128)) {
		return "", false, fmt.Errorf("allocation spec does not match the single backend IP")
	}
	published, err := exactAllocationIP(e.Allocation.Status.AllocationIPs)
	if err != nil || published != ip {
		return "", false, nil
	}
	return ip, true, nil
}

func exactAllocationIP(value string) (string, error) {
	if prefix, err := netip.ParsePrefix(value); err == nil && prefix.Bits() == prefix.Addr().BitLen() {
		value = prefix.Addr().String()
	}
	ips, err := normalizeIPs([]string{value})
	if err != nil {
		return "", err
	}
	return ips[0], nil
}

func readyCondition(conditions []vpc.Condition) (bool, error) {
	found, ready := false, false
	for _, c := range conditions {
		if c.Type != vpc.Ready {
			continue
		}
		if found {
			return false, fmt.Errorf("duplicate Ready conditions")
		}
		found = true
		ready = c.Status == corev1.ConditionTrue
	}
	return found && ready, nil
}
