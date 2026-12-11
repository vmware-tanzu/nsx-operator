/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

func TestSubnetPortReadinessAndDetach(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "namespace-uid"}}
	binding := IdentityBinding{Ref: api.NamespacedName{Namespace: "tenant", Name: "port"}, NamespaceUID: "namespace-uid", ObjectUID: "port-uid"}
	// The SubnetPort controller publishes the NSX Subnet's realization UUID.
	port := &vpc.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "port", UID: "port-uid"},
		Spec:       vpc.SubnetPortSpec{Subnet: "subnet", PortSettingName: "network"},
		Status: vpc.SubnetPortStatus{
			Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}},
			Attachment: vpc.PortAttachment{ID: "vif-id"},
			NetworkInterfaceConfig: vpc.NetworkInterfaceConfig{
				LogicalSwitchUUID: "switch-uuid",
				IPAddresses:       []vpc.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.2/24"}},
			},
		},
	}
	const setting = "/subnets/subnet/port-settings/setting"
	expected := []string{"10.0.0.2"}
	backend := PortRealization{Realized: true, PortSettingPath: setting, LogicalSwitchUUID: "switch-uuid", AttachmentID: "vif-id", IPs: expected}
	observe := func(port *vpc.SubnetPort, backend PortRealization, expected []string) (bool, error) {
		return ObserveSubnetPortReady(binding, ns, port, "subnet", "switch-uuid", "network", setting, backend, expected)
	}
	ready, err := observe(port, backend, expected)
	require.NoError(t, err)
	require.True(t, ready)

	stale := port.DeepCopy()
	stale.Status.NetworkInterfaceConfig.LogicalSwitchUUID = "old-switch"
	stale.Status.NetworkInterfaceConfig.IPAddresses[0].IPAddress = "10.0.0.3"
	stale.Status.Attachment.ID = "old-vif"
	for _, port := range []*vpc.SubnetPort{port, stale} {
		ready, err := observe(port, PortRealization{}, expected)
		require.NoError(t, err)
		require.False(t, ready)
	}
	ready, err = observe(stale, backend, expected)
	require.NoError(t, err)
	require.False(t, ready)
	stale.Spec.Subnet = "other"
	_, err = observe(stale, backend, expected)
	require.ErrorContains(t, err, "requested subnet mismatch")

	conflict := backend
	conflict.PortSettingPath = "/subnets/subnet/port-settings/other"
	_, err = observe(port, conflict, expected)
	require.ErrorContains(t, err, "PortSetting path mismatch")
	conflict = backend
	conflict.LogicalSwitchUUID = "wrong-switch"
	_, err = observe(port, conflict, expected)
	require.ErrorContains(t, err, "subnet mismatch")
	_, err = observe(port, backend, []string{"10.0.0.3"})
	require.ErrorContains(t, err, "address mismatch")

	port.Status.NetworkInterfaceConfig.IPAddresses = []vpc.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.2"}, {IPAddress: "2001:db8::1"}}
	backend.IPs = []string{"10.0.0.2", "2001:db8::1"}
	ready, err = observe(port, backend, backend.IPs)
	require.NoError(t, err)
	require.True(t, ready)
	port.Status.Conditions[0].Status = corev1.ConditionFalse
	ready, err = observe(port, backend, backend.IPs)
	require.NoError(t, err)
	require.False(t, ready)
	detached, err := ObserveSubnetPortDetached(binding, ns, port, DetachmentEvidence{})
	require.NoError(t, err)
	require.False(t, detached)
	detached, err = ObserveSubnetPortDetached(binding, ns, port, DetachmentEvidence{Confirmed: true, NamespaceUID: ns.UID, PortUID: port.UID})
	require.NoError(t, err)
	require.True(t, detached)
	_, err = ObserveSubnetPortDetached(binding, ns, port, DetachmentEvidence{Confirmed: true, NamespaceUID: ns.UID, PortUID: "replacement"})
	require.ErrorContains(t, err, "evidence")
	replacement := port.DeepCopy()
	replacement.UID = "new-port"
	_, err = ObserveSubnetPortDetached(binding, ns, replacement, DetachmentEvidence{})
	require.ErrorContains(t, err, "identity mismatch")
	replacementNS := ns.DeepCopy()
	replacementNS.UID = "new-namespace"
	_, err = ObserveSubnetPortReady(binding, replacementNS, port, "subnet", "switch-uuid", "network", setting, backend, expected)
	require.ErrorContains(t, err, "namespace identity mismatch")
}

func TestVerifiedMoveIPs(t *testing.T) {
	srcNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "staging", UID: "source-ns"}}
	dstNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "target-ns"}}
	source := AllocationEvidence{Binding: IdentityBinding{Ref: api.NamespacedName{Namespace: "staging", Name: "vip"}, NamespaceUID: srcNS.UID, ObjectUID: "source"}, Namespace: srcNS, BackendID: "/allocation/id", BackendIP: "10.0.0.4", BackendRealized: true, Allocation: &vpc.IPAddressAllocation{ObjectMeta: metav1.ObjectMeta{Namespace: "staging", Name: "vip", UID: "source"}, Status: vpc.IPAddressAllocationStatus{AllocationIPs: "10.0.0.4", Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}}}}
	target := AllocationEvidence{Binding: IdentityBinding{Ref: api.NamespacedName{Namespace: "tenant", Name: "vip"}, NamespaceUID: dstNS.UID, ObjectUID: "target"}, Namespace: dstNS, BackendID: "/allocation/id", BackendIP: "10.0.0.4", BackendRealized: true, Allocation: &vpc.IPAddressAllocation{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "vip", UID: "target"}, Status: vpc.IPAddressAllocationStatus{AllocationIPs: "10.0.0.4", Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}}}}
	ips, ready, err := VerifiedMoveIPs(source, nil, target)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, []string{"10.0.0.4"}, ips)
	pendingTarget := target
	pendingTarget.Allocation = target.Allocation.DeepCopy()
	pendingTarget.BackendID = ""
	pendingTarget.Allocation.Status.Conditions[0].Status = corev1.ConditionFalse
	ips, ready, err = VerifiedMoveIPs(source, nil, pendingTarget)
	require.NoError(t, err)
	require.False(t, ready)
	require.Nil(t, ips)
	pendingTarget.Allocation.Status.Conditions[0].Status = corev1.ConditionTrue
	pendingTarget.BackendID = target.BackendID
	pendingTarget.Allocation.Status.AllocationIPs = ""
	ips, ready, err = VerifiedMoveIPs(source, nil, pendingTarget)
	require.NoError(t, err)
	require.False(t, ready)
	require.Nil(t, ips)
	ready, err = ObserveAllocationReady(source, "10.0.0.4")
	require.NoError(t, err)
	require.True(t, ready)
	pending := source
	pending.Allocation = source.Allocation.DeepCopy()
	pending.Allocation.Status.Conditions = nil
	ready, err = ObserveAllocationReady(pending, "10.0.0.4")
	require.NoError(t, err)
	require.False(t, ready)
	pending.Allocation.Status.Conditions = []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionFalse}}
	ready, err = ObserveAllocationReady(pending, "10.0.0.4")
	require.NoError(t, err)
	require.False(t, ready)
	pending.BackendID = ""
	ready, err = ObserveAllocationReady(pending, "10.0.0.4")
	require.NoError(t, err)
	require.False(t, ready)
	pending.BackendID = source.BackendID
	pending.Allocation.Status.Conditions[0].Status = corev1.ConditionTrue
	pending.Allocation.Status.AllocationIPs = ""
	ready, err = ObserveAllocationReady(pending, "10.0.0.4")
	require.NoError(t, err)
	require.False(t, ready)
	pending.BackendID = ""
	for _, ip := range []string{"", "10.0.0.4"} {
		pending.Allocation.Status.AllocationIPs = ip
		ready, err = ObserveAllocationReady(pending, "10.0.0.4")
		require.NoError(t, err)
		require.False(t, ready)
	}
	pending.BackendID = source.BackendID
	pending.BackendRealized = false
	ready, err = ObserveAllocationReady(pending, "10.0.0.4")
	require.NoError(t, err)
	require.False(t, ready)
	pending.BackendID = source.BackendID
	pending.Allocation.Status.Conditions = append(pending.Allocation.Status.Conditions, pending.Allocation.Status.Conditions[0])
	_, err = ObserveAllocationReady(pending, "10.0.0.4")
	require.ErrorContains(t, err, "duplicate Ready")
	_, err = ObserveAllocationReady(source, "10.0.0.9")
	require.ErrorContains(t, err, "address mismatch")
	target.BackendID = "/other"
	_, _, err = VerifiedMoveIPs(source, nil, target)
	require.ErrorContains(t, err, "backend identity")
	target.BackendID = source.BackendID
	target.Allocation.Status.AllocationIPs = "10.0.0.5"
	_, ready, err = VerifiedMoveIPs(source, nil, target)
	require.NoError(t, err)
	require.False(t, ready)
	target.BackendIP = "10.0.0.5"
	_, _, err = VerifiedMoveIPs(source, nil, target)
	require.ErrorContains(t, err, "addresses differ")
	target.BackendIP = "10.0.0.4/24"
	_, _, err = VerifiedMoveIPs(source, nil, target)
	require.ErrorContains(t, err, "single exact IP")
	target.BackendIP = "10.0.0.4"
	target.Allocation.Spec.AllocationIPs = "10.0.0.5"
	_, _, err = VerifiedMoveIPs(source, nil, target)
	require.ErrorContains(t, err, "requested address mismatch")
	target.Allocation.Spec.AllocationIPs = "10.0.0.4"
	target.Allocation.Status.AllocationIPs = "10.0.0.4/32"
	ips, ready, err = VerifiedMoveIPs(source, nil, target)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, []string{"10.0.0.4"}, ips)
	target.Allocation.Status.AllocationIPs = "10.0.0.4"
	target.Allocation.UID = "replacement"
	_, _, err = VerifiedMoveIPs(source, nil, target)
	require.ErrorContains(t, err, "identity mismatch")
	target.Allocation.UID = target.Binding.ObjectUID
	checkpoint := &ConsumedAllocation{Binding: source.Binding, BackendID: source.BackendID, IP: "10.0.0.4"}
	ips, ready, err = VerifiedMoveIPs(source, checkpoint, target)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, []string{"10.0.0.4"}, ips)
	conflict := *checkpoint
	conflict.IP = "10.0.0.9"
	_, _, err = VerifiedMoveIPs(source, &conflict, target)
	require.ErrorContains(t, err, "disagrees")
	move := api.IPAddressAllocationMoveSpec{Source: source.Binding.Ref, Target: target.Binding.Ref}
	expected := []Operation{{Type: IPAddressAllocationMove, Source: move.Source, Target: move.Target, IPs: []string{checkpoint.IP}}}
	child := &api.NetworkResourceTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "vip-move", UID: "vip-move-uid", Generation: 1},
		Spec:       api.NetworkResourceTransitionSpec{IPAddressAllocationMoves: []api.IPAddressAllocationMoveSpec{move}},
		Status: api.NetworkResourceTransitionStatus{
			ObservedGeneration: 1,
			IPAddressAllocationMoves: []api.IPAddressAllocationMoveStatus{{
				Source: move.Source, Target: move.Target, Phase: api.TransitionPhaseSucceeded,
			}},
		},
	}
	liveIPs, ready, err := VerifiedMoveIPs(source, nil, target)
	require.NoError(t, err)
	require.True(t, ready)
	before := Aggregate(true, expected, []Observation{{Child: child, VerifiedMoveIPs: map[api.IPAddressAllocationMoveSpec][]string{move: liveIPs}}})
	require.True(t, before.Ready)

	source.Allocation = nil
	ips, ready, err = VerifiedMoveIPs(source, checkpoint, target)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, []string{"10.0.0.4"}, ips)
	after := Aggregate(true, expected, []Observation{{Child: child.DeepCopy(), VerifiedMoveIPs: map[api.IPAddressAllocationMoveSpec][]string{move: ips}}})
	require.Equal(t, before, after)
	_, _, err = VerifiedMoveIPs(source, nil, target)
	require.ErrorContains(t, err, "checkpoint")
	require.False(t, Aggregate(true, expected, []Observation{{Child: child}}).Ready)
	source.Namespace = srcNS.DeepCopy()
	source.Namespace.UID = "replacement"
	_, _, err = VerifiedMoveIPs(source, checkpoint, target)
	require.ErrorContains(t, err, "namespace identity")
}

func TestObserveReservationReady(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "staging", UID: "namespace"}}
	binding := IdentityBinding{Ref: api.NamespacedName{Namespace: "staging", Name: "reservation"}, NamespaceUID: ns.UID, ObjectUID: "reservation-uid"}
	reservation := &vpc.SubnetIPReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "staging", Name: "reservation", UID: binding.ObjectUID}, Spec: vpc.SubnetIPReservationSpec{Subnet: "subnet", ReservedIPs: []string{"10.0.0.2"}}, Status: vpc.SubnetIPReservationStatus{Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}, IPs: []string{"10.0.0.2"}}}
	backend := ReservationRealization{Realized: true, IPs: []string{"10.0.0.2"}}
	ready, err := ObserveReservationReady(binding, ns, reservation, "subnet", []string{"10.0.0.2"}, backend)
	require.NoError(t, err)
	require.True(t, ready)
	reservation.Spec.ReservedIPs = []string{"10.0.0.3"}
	ready, err = ObserveReservationReady(binding, ns, reservation, "subnet", []string{"10.0.0.2"}, backend)
	require.ErrorContains(t, err, "requested address mismatch")
	require.False(t, ready)
	for _, addresses := range [][]string{{"10.0.0.0/24"}, {"10.0.0.1-10.0.0.3"}, {"10.0.0.2", "10.0.0.2"}, {"invalid"}} {
		reservation.Spec.ReservedIPs = addresses
		ready, err = ObserveReservationReady(binding, ns, reservation, "subnet", []string{"10.0.0.2"}, backend)
		require.ErrorContains(t, err, "requested addresses cannot be verified as exact IPs")
		require.False(t, ready)
	}
	reservation.Spec.ReservedIPs = []string{"10.0.0.2"}
	reservation.Status.IPs = []string{"10.0.0.3"}
	ready, err = ObserveReservationReady(binding, ns, reservation, "subnet", []string{"10.0.0.2"}, backend)
	require.NoError(t, err)
	require.False(t, ready)
	backend.IPs = []string{"10.0.0.3"}
	_, err = ObserveReservationReady(binding, ns, reservation, "subnet", []string{"10.0.0.2"}, backend)
	require.ErrorContains(t, err, "backend address mismatch")
	backend.IPs = []string{"10.0.0.2"}
	reservation.Status.IPs = nil
	ready, err = ObserveReservationReady(binding, ns, reservation, "subnet", []string{"10.0.0.2"}, backend)
	require.NoError(t, err)
	require.False(t, ready)
	reservation.UID = "replacement"
	_, err = ObserveReservationReady(binding, ns, reservation, "subnet", []string{"10.0.0.2"}, backend)
	require.ErrorContains(t, err, "identity mismatch")
}

func TestMoveDuringSourceDeletion(t *testing.T) {
	now := metav1.Now()
	sourceNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "staging", UID: "source-ns"}}
	targetNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "target-ns"}}
	source := AllocationEvidence{Binding: IdentityBinding{Ref: api.NamespacedName{Namespace: "staging", Name: "vip"}, NamespaceUID: sourceNS.UID, ObjectUID: "source"}, Namespace: sourceNS, Allocation: &vpc.IPAddressAllocation{ObjectMeta: metav1.ObjectMeta{Name: "vip", Namespace: "staging", UID: "source", DeletionTimestamp: &now}}}
	target := AllocationEvidence{Binding: IdentityBinding{Ref: api.NamespacedName{Namespace: "tenant", Name: "vip"}, NamespaceUID: targetNS.UID, ObjectUID: "target"}, Namespace: targetNS, BackendID: "/allocation", BackendIP: "192.0.2.1", BackendRealized: true, Allocation: &vpc.IPAddressAllocation{ObjectMeta: metav1.ObjectMeta{Name: "vip", Namespace: "tenant", UID: "target"}, Status: vpc.IPAddressAllocationStatus{AllocationIPs: "192.0.2.1", Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}}}}
	checkpoint := &ConsumedAllocation{Binding: source.Binding, BackendID: "/allocation", IP: "192.0.2.1"}
	_, ready, err := VerifiedMoveIPs(source, nil, target)
	require.NoError(t, err)
	require.False(t, ready)
	ips, ready, err := VerifiedMoveIPs(source, checkpoint, target)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, []string{"192.0.2.1"}, ips)
	source.Allocation.UID = "replacement"
	_, _, err = VerifiedMoveIPs(source, checkpoint, target)
	require.ErrorContains(t, err, "identity mismatch")
}

func TestDetachedPortEvidenceAfterConsumption(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "ns"}}
	binding := IdentityBinding{Ref: api.NamespacedName{Namespace: "tenant", Name: "port"}, NamespaceUID: ns.UID, ObjectUID: "port-uid"}
	now := metav1.Now()
	port := &vpc.SubnetPort{ObjectMeta: metav1.ObjectMeta{Name: "port", Namespace: "tenant", UID: "port-uid", DeletionTimestamp: &now}}
	evidence := DetachmentEvidence{Confirmed: true, NamespaceUID: ns.UID, PortUID: binding.ObjectUID}
	ready, err := ObserveSubnetPortDetached(binding, ns, port, evidence)
	require.NoError(t, err)
	require.True(t, ready)
	ready, err = ObserveSubnetPortDetached(binding, ns, nil, evidence)
	require.NoError(t, err)
	require.True(t, ready)
	ready, err = ObserveSubnetPortDetached(binding, ns, nil, DetachmentEvidence{})
	require.NoError(t, err)
	require.False(t, ready)
	port.UID = "replacement"
	_, err = ObserveSubnetPortDetached(binding, ns, port, evidence)
	require.ErrorContains(t, err, "identity mismatch")
}

func TestVerifiedRevertReservation(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "staging", UID: "ns"}}
	target := api.NamespacedName{Namespace: "staging", Name: "reservation"}
	binding := IdentityBinding{Ref: target, NamespaceUID: ns.UID, ObjectUID: "reservation"}
	reservation := &vpc.SubnetIPReservation{ObjectMeta: metav1.ObjectMeta{Namespace: "staging", Name: "reservation", UID: "reservation"}, Spec: vpc.SubnetIPReservationSpec{Subnet: "subnet"}, Status: vpc.SubnetIPReservationStatus{Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}, IPs: []string{"192.0.2.0/31", "2001:db8::1/128"}}}
	op := Operation{Type: SubnetPortRevert, Source: api.NamespacedName{Namespace: "tenant", Name: "port"}, Target: target, IPs: []string{"192.0.2.0", "192.0.2.1", "2001:db8::1"}}
	reservation.Spec.ReservedIPs = []string{"192.0.2.0-192.0.2.1", "2001:db8::1"}
	ips, ready, err := VerifiedRevertIPs(op, binding, ns, reservation, "subnet", ReservationRealization{})
	require.NoError(t, err)
	require.False(t, ready)
	require.Nil(t, ips)
	backend := ReservationRealization{Realized: true, IPs: []string{"192.0.2.0/32", "192.0.2.1", "2001:db8::1"}}
	ips, ready, err = VerifiedRevertIPs(op, binding, ns, reservation, "subnet", backend)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, op.IPs, ips)
	reservation.Status.IPs = []string{"192.0.2.2"}
	_, ready, err = VerifiedRevertIPs(op, binding, ns, reservation, "subnet", backend)
	require.NoError(t, err)
	require.False(t, ready)
}
