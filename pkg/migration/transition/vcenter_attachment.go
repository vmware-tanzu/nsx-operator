// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"

	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
)

// VCenterVMInterface identifies a VM vNIC using its vCenter object reference
// and the MAC recorded in the protected workload inventory.
type VCenterVMInterface struct {
	VM  types.ManagedObjectReference
	MAC string
}

// VCenterBacking identifies either an opaque network or a distributed switch
// port. AttachmentID is the expected vNIC external ID for an opaque network.
// The expected identity must be resolved from the approved target port, or the
// retained source when rolling back.
type VCenterBacking struct {
	OpaqueNetworkID   string
	OpaqueNetworkType string
	AttachmentID      string
	SwitchUUID        string
	PortgroupKey      string
	PortKey           string
}

// VCenterVMAttachmentReader observes VM configuration through an authenticated
// vCenter property collector. It does not verify guest traffic.
type VCenterVMAttachmentReader struct {
	Properties inspection.PropertyReader
}

// Observe reads the current VM vNIC and constructs an observation for the
// given transition. Unsupported or incomplete backing remains inconclusive.
func (r VCenterVMAttachmentReader) Observe(ctx context.Context, operation CutoverOperation, check ExpectedCutoverCheck, nic VCenterVMInterface, expected VCenterBacking) (CutoverObservation, error) {
	observation := CutoverObservation{Operation: operation, Key: check.Key}
	if r.Properties == nil || check.Key.Kind != VMInterfaceAttachment || !check.valid() ||
		nic.VM.Type != "VirtualMachine" || nic.VM.Value == "" || !expected.valid() {
		return observation, fmt.Errorf("VM attachment inspection requires a valid check, vCenter VM, MAC and expected backing")
	}
	mac, err := net.ParseMAC(nic.MAC)
	if err != nil || len(mac) != 6 {
		return observation, fmt.Errorf("invalid VM interface MAC %q", nic.MAC)
	}
	var vm mo.VirtualMachine
	if err := r.Properties.RetrieveOne(ctx, nic.VM, []string{"config.hardware.device", "runtime.powerState"}, &vm); err != nil {
		return observation, fmt.Errorf("reading vCenter VM %s: %w", nic.VM.Value, err)
	}
	observation.ObservedAt = time.Now()
	observation.Evidence.Outcome = CutoverInconclusive
	if vm.Config == nil || vm.Runtime.PowerState != types.VirtualMachinePowerStatePoweredOn {
		return observation, nil
	}
	var matched *types.VirtualEthernetCard
	for _, device := range vm.Config.Hardware.Device {
		ethernet, ok := device.(types.BaseVirtualEthernetCard)
		if !ok || ethernet == nil {
			continue
		}
		card := ethernet.GetVirtualEthernetCard()
		if card == nil {
			continue
		}
		actualMAC, err := net.ParseMAC(card.MacAddress)
		if err != nil || actualMAC.String() != mac.String() {
			continue
		}
		if matched != nil {
			return observation, fmt.Errorf("VM %s has multiple interfaces with MAC %s", nic.VM.Value, mac)
		}
		matched = card
	}
	if matched == nil || matched.Connectable == nil {
		return observation, nil
	}
	var actual VCenterBacking
	switch backing := matched.Backing.(type) {
	case *types.VirtualEthernetCardOpaqueNetworkBackingInfo:
		if backing == nil {
			return observation, nil
		}
		actual.OpaqueNetworkID = backing.OpaqueNetworkId
		actual.OpaqueNetworkType = backing.OpaqueNetworkType
		actual.AttachmentID = matched.ExternalId
	case *types.VirtualEthernetCardDistributedVirtualPortBackingInfo:
		if backing == nil {
			return observation, nil
		}
		actual.SwitchUUID = backing.Port.SwitchUuid
		actual.PortgroupKey = backing.Port.PortgroupKey
		actual.PortKey = backing.Port.PortKey
	default:
		return observation, nil
	}
	if !actual.valid() {
		return observation, nil
	}
	observation.Evidence.Outcome = CutoverFailed
	observation.Evidence.LinkUp = matched.Connectable.Connected
	if actual != expected || !matched.Connectable.Connected {
		return observation, nil
	}
	observation.Evidence.Endpoint = check.Endpoint
	observation.Evidence.Outcome = CutoverPassed
	return observation, nil
}

func (b VCenterBacking) valid() bool {
	if b.OpaqueNetworkID != "" && b.OpaqueNetworkType != "" && b.AttachmentID != "" {
		return b.SwitchUUID == "" && b.PortgroupKey == "" && b.PortKey == ""
	}
	return b.OpaqueNetworkID == "" && b.OpaqueNetworkType == "" && b.AttachmentID == "" && b.SwitchUUID != "" && b.PortgroupKey != "" && b.PortKey != ""
}

// VCenterVMCheck joins an independently discovered expected check with the
// vCenter identifiers resolved for that exact workload interface.
type VCenterVMCheck struct {
	Check   ExpectedCutoverCheck
	NIC     VCenterVMInterface
	Backing VCenterBacking
}

// IndependentCutoverInventory comes from the protected workload inventory and
// transfer readiness checks. ReadySince must advance when a change invalidates
// an observation.
type IndependentCutoverInventory struct {
	Operation  CutoverOperation
	Ready      bool
	ReadySince time.Time
	Expected   []ExpectedCutoverCheck
	VMChecks   []VCenterVMCheck
}

// IndependentCutoverReader inspects vCenter itself and supplies observations to
// the cutover gate. Expected checks without an implemented inspector remain
// missing, so the gate keeps the transition in progress.
type IndependentCutoverReader struct {
	Inventory func(context.Context, CutoverOperation) (IndependentCutoverInventory, error)
	VCenter   VCenterVMAttachmentReader
}

func (r IndependentCutoverReader) Read(ctx context.Context, operation CutoverOperation) (CutoverVerificationState, error) {
	if r.Inventory == nil {
		return CutoverVerificationState{}, fmt.Errorf("protected cutover inventory reader is required")
	}
	inventory, err := r.Inventory(ctx, operation)
	if err != nil {
		return CutoverVerificationState{}, err
	}
	state := CutoverVerificationState{
		Operation: inventory.Operation, InventoryReady: inventory.Ready,
		ReadySince: inventory.ReadySince, Expected: inventory.Expected,
	}
	if !inventory.Ready || inventory.Operation != operation {
		return state, nil
	}
	expected := make(map[CutoverCheckKey]ExpectedCutoverCheck, len(inventory.Expected))
	for _, check := range inventory.Expected {
		if _, exists := expected[check.Key]; exists {
			return CutoverVerificationState{}, fmt.Errorf("duplicate expected check %s", check.Key)
		}
		expected[check.Key] = check
	}
	seen := make(map[CutoverCheckKey]bool, len(inventory.VMChecks))
	for _, vmCheck := range inventory.VMChecks {
		check, found := expected[vmCheck.Check.Key]
		if !found || check != vmCheck.Check || seen[check.Key] {
			return CutoverVerificationState{}, fmt.Errorf("unmatched or duplicate vCenter check %s", vmCheck.Check.Key)
		}
		seen[check.Key] = true
		observation, err := r.VCenter.Observe(ctx, operation, check, vmCheck.NIC, vmCheck.Backing)
		if err != nil {
			return CutoverVerificationState{}, fmt.Errorf("observing %s: %w", check.Key, err)
		}
		state.Observations = append(state.Observations, observation)
	}
	return state, nil
}
