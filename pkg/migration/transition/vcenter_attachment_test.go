// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type vmPropertyReader struct {
	vm  mo.VirtualMachine
	err error
}

func (r vmPropertyReader) RetrieveOne(_ context.Context, ref types.ManagedObjectReference, properties []string, result any) error {
	if r.err != nil {
		return r.err
	}
	*result.(*mo.VirtualMachine) = r.vm
	return nil
}

func TestVCenterVMAttachmentObservation(t *testing.T) {
	vmRef := types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-123"}
	check := ExpectedCutoverCheck{
		Key:      CutoverCheckKey{Kind: VMInterfaceAttachment, Resource: client.ObjectKey{Namespace: "tenant", Name: "vm"}, ResourceUID: "uid", Path: "eth0"},
		Endpoint: CutoverEndpoint{Backing: "/subnets/target/ports/port"},
	}
	operation := CutoverOperation{Stage: Namespaces, TransitionName: "batch", TransitionUID: "batch-uid", Generation: 4, Direction: CutoverForward}
	expected := VCenterBacking{SwitchUUID: "switch", PortgroupKey: "dvpg", PortKey: "port"}
	card := &types.VirtualE1000{VirtualEthernetCard: types.VirtualEthernetCard{
		MacAddress: "00:50:56:aa:bb:cc",
		VirtualDevice: types.VirtualDevice{
			Connectable: &types.VirtualDeviceConnectInfo{Connected: true},
			Backing: &types.VirtualEthernetCardDistributedVirtualPortBackingInfo{Port: types.DistributedVirtualSwitchPortConnection{
				SwitchUuid: "switch", PortgroupKey: "dvpg", PortKey: "port",
			}},
		},
	}}
	vm := mo.VirtualMachine{
		Config:  &types.VirtualMachineConfigInfo{Hardware: types.VirtualHardware{Device: []types.BaseVirtualDevice{card}}},
		Runtime: types.VirtualMachineRuntimeInfo{PowerState: types.VirtualMachinePowerStatePoweredOn},
	}
	nic := VCenterVMInterface{VM: vmRef, MAC: "00:50:56:AA:BB:CC"}
	reader := VCenterVMAttachmentReader{Properties: vmPropertyReader{vm: vm}}
	before := time.Now()
	observation, err := reader.Observe(t.Context(), operation, check, nic, expected)
	require.NoError(t, err)
	require.Equal(t, CutoverPassed, observation.Evidence.Outcome)
	require.Equal(t, check.Endpoint, observation.Evidence.Endpoint)
	require.True(t, observation.Evidence.LinkUp)
	require.Equal(t, operation, observation.Operation)
	require.False(t, observation.ObservedAt.Before(before))

	card.Connectable.Connected = false
	observation, err = reader.Observe(t.Context(), operation, check, nic, expected)
	require.NoError(t, err)
	require.Equal(t, CutoverFailed, observation.Evidence.Outcome)
	require.False(t, observation.Evidence.LinkUp)

	card.Connectable.Connected = true
	wrong := expected
	wrong.PortKey = "other"
	observation, err = reader.Observe(t.Context(), operation, check, nic, wrong)
	require.NoError(t, err)
	require.Equal(t, CutoverFailed, observation.Evidence.Outcome)

	card.Backing = &types.VirtualEthernetCardOpaqueNetworkBackingInfo{OpaqueNetworkId: "network", OpaqueNetworkType: "nsx"}
	card.ExternalId = "attachment-1"
	observation, err = reader.Observe(t.Context(), operation, check, nic, VCenterBacking{OpaqueNetworkID: "network", OpaqueNetworkType: "nsx", AttachmentID: "attachment-1"})
	require.NoError(t, err)
	require.Equal(t, CutoverPassed, observation.Evidence.Outcome)
	card.ExternalId = "different-attachment"
	observation, err = reader.Observe(t.Context(), operation, check, nic, VCenterBacking{OpaqueNetworkID: "network", OpaqueNetworkType: "nsx", AttachmentID: "attachment-1"})
	require.NoError(t, err)
	require.Equal(t, CutoverFailed, observation.Evidence.Outcome)

	card.Backing = &types.VirtualEthernetCardNetworkBackingInfo{}
	observation, err = reader.Observe(t.Context(), operation, check, nic, expected)
	require.NoError(t, err)
	require.Equal(t, CutoverInconclusive, observation.Evidence.Outcome)

	vm.Runtime.PowerState = types.VirtualMachinePowerStatePoweredOff
	reader.Properties = vmPropertyReader{vm: vm}
	observation, err = reader.Observe(t.Context(), operation, check, nic, expected)
	require.NoError(t, err)
	require.Equal(t, CutoverInconclusive, observation.Evidence.Outcome)

	reader.Properties = vmPropertyReader{err: errors.New("vCenter unavailable")}
	_, err = reader.Observe(t.Context(), operation, check, nic, expected)
	require.ErrorContains(t, err, "vCenter unavailable")
}

func TestIndependentCutoverReaderKeepsUninspectedPathsPending(t *testing.T) {
	operation := CutoverOperation{Stage: Namespaces, TransitionName: "batch", TransitionUID: "batch-uid", Generation: 4, Direction: CutoverForward}
	check := ExpectedCutoverCheck{
		Key:      CutoverCheckKey{Kind: VMInterfaceAttachment, Resource: client.ObjectKey{Namespace: "tenant", Name: "vm"}, ResourceUID: "uid", Path: "eth0"},
		Endpoint: CutoverEndpoint{Backing: "/subnets/target/ports/port"},
	}
	traffic := ExpectedCutoverCheck{Key: CutoverCheckKey{Kind: VMWorkloadTraffic, Resource: check.Key.Resource, ResourceUID: check.Key.ResourceUID, Path: "vm-to-vpc"}}
	card := &types.VirtualE1000{VirtualEthernetCard: types.VirtualEthernetCard{
		MacAddress: "00:50:56:aa:bb:cc",
		ExternalId: "attachment-1",
		VirtualDevice: types.VirtualDevice{
			Connectable: &types.VirtualDeviceConnectInfo{Connected: true},
			Backing:     &types.VirtualEthernetCardOpaqueNetworkBackingInfo{OpaqueNetworkId: "network", OpaqueNetworkType: "nsx"},
		},
	}}
	vm := mo.VirtualMachine{
		Config:  &types.VirtualMachineConfigInfo{Hardware: types.VirtualHardware{Device: []types.BaseVirtualDevice{card}}},
		Runtime: types.VirtualMachineRuntimeInfo{PowerState: types.VirtualMachinePowerStatePoweredOn},
	}
	inventory := IndependentCutoverInventory{
		Operation: operation, Ready: true, ReadySince: time.Now().Add(-time.Second),
		Expected: []ExpectedCutoverCheck{check, traffic},
		VMChecks: []VCenterVMCheck{{Check: check, NIC: VCenterVMInterface{
			VM: types.ManagedObjectReference{Type: "VirtualMachine", Value: "vm-1"}, MAC: card.MacAddress,
		}, Backing: VCenterBacking{OpaqueNetworkID: "network", OpaqueNetworkType: "nsx", AttachmentID: "attachment-1"}}},
	}
	reader := IndependentCutoverReader{
		Inventory: func(context.Context, CutoverOperation) (IndependentCutoverInventory, error) { return inventory, nil },
		VCenter:   VCenterVMAttachmentReader{Properties: vmPropertyReader{vm: vm}},
	}
	state, err := reader.Read(t.Context(), operation)
	require.NoError(t, err)
	require.Len(t, state.Observations, 1)
	reason, _ := state.blocker(operation, sets.New("tenant"), time.Now(), time.Minute)
	require.Equal(t, "EvidenceMissing", reason)

	inventory.VMChecks[0].Check.Endpoint.Backing = "different"
	_, err = reader.Read(t.Context(), operation)
	require.ErrorContains(t, err, "unmatched or duplicate")
}
