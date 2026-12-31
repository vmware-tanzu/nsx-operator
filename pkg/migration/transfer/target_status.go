/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"fmt"
	"net/netip"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

// CheckTargetPortStatus compares published port status with the expected
// transfer addresses. Identity association and mapping are checked by the caller.
func CheckTargetPortStatus(op Operation, port *vpc.SubnetPort) (bool, error) {
	if op.Type != SubnetPortCutover {
		return false, fmt.Errorf("expected a subnet port cutover")
	}
	if port == nil {
		return false, nil
	}
	if port.Namespace != op.Target.Namespace || port.Name != op.Target.Name || port.UID == "" || !port.DeletionTimestamp.IsZero() {
		return false, fmt.Errorf("target SubnetPort identity is invalid")
	}
	ready, err := readyCondition(port.Status.Conditions)
	if err != nil || !ready {
		return false, err
	}
	cfg := port.Status.NetworkInterfaceConfig
	if port.Status.Attachment.ID == "" || cfg.SubnetID == "" || cfg.PortSettingID == "" || cfg.LogicalSwitchUUID == "" || len(cfg.IPAddresses) == 0 {
		return false, nil
	}
	var ips []string
	for _, address := range cfg.IPAddresses {
		value := address.IPAddress
		if prefix, err := netip.ParsePrefix(value); err == nil {
			value = prefix.Addr().String()
		}
		ips = append(ips, value)
	}
	expected, err := normalizeIPs(op.IPs)
	if err != nil {
		return false, err
	}
	actual, err := normalizeIPs(ips)
	if err != nil {
		return false, fmt.Errorf("invalid target port address: %w", err)
	}
	if !equal(expected, actual) {
		return false, fmt.Errorf("target SubnetPort %s/%s has different IP addresses", port.Namespace, port.Name)
	}
	return true, nil
}

// CheckTargetAllocationStatus verifies the target CR's ready status and VIP.
// The caller must separately establish Service ownership and transfer identity.
func CheckTargetAllocationStatus(op Operation, allocation *vpc.IPAddressAllocation) (bool, error) {
	if op.Type != IPAddressAllocationMove {
		return false, fmt.Errorf("expected an allocation move")
	}
	if allocation == nil {
		return false, nil
	}
	if allocation.Namespace != op.Target.Namespace || allocation.Name != op.Target.Name || allocation.UID == "" || !allocation.DeletionTimestamp.IsZero() {
		return false, fmt.Errorf("target IPAddressAllocation identity is invalid")
	}
	ready, err := readyCondition(allocation.Status.Conditions)
	if err != nil || !ready {
		return false, err
	}
	if allocation.Spec.UsedFor != vpc.UsedForLBFrontend {
		return false, fmt.Errorf("target allocation is not an LB frontend")
	}
	expected, err := normalizeIPs(op.IPs)
	if err != nil || len(expected) != 1 {
		return false, fmt.Errorf("expected exactly one VIP")
	}
	actual, err := normalizeIPs([]string{allocation.Status.AllocationIPs})
	if err != nil || !equal(expected, actual) {
		return false, fmt.Errorf("target IPAddressAllocation %s/%s has a different VIP", allocation.Namespace, allocation.Name)
	}
	return true, nil
}
