/*
Copyright © 2026 Broadcom, Inc. All Rights Reserved.

	SPDX-License-Identifier: Apache-2.0
*/
package transition

import (
	"context"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transfer"
)

func TestMatchTransferRequests(t *testing.T) {
	src := api.NamespacedName{Namespace: "staging", Name: "reservation"}
	dst := api.NamespacedName{Namespace: "tenant", Name: "port"}
	inventory := []NamespaceTransferSource{{Source: types.NamespacedName{Namespace: "tenant", Name: "nic"}, SourceUID: "nic-uid", Reservation: types.NamespacedName{Namespace: src.Namespace, Name: src.Name}, ReservationUID: "reservation-uid", IPs: []string{"192.0.2.1"}}}
	child := api.NetworkResourceTransition{ObjectMeta: metav1.ObjectMeta{Name: "nrt", UID: "nrt-uid"}, Spec: api.NetworkResourceTransitionSpec{SubnetPortCutovers: []api.SubnetPortCutoverSpec{{SubnetIPReservation: src, SubnetPort: dst}}}}
	ops, pending, err := MatchTransferRequests(inventory, []api.NetworkResourceTransition{child})
	require.NoError(t, err)
	require.Empty(t, pending)
	require.Equal(t, []transfer.Operation{{Type: transfer.SubnetPortCutover, Source: src, Target: dst, IPs: []string{"192.0.2.1"}}}, ops)
	_, pending, err = MatchTransferRequests(inventory, nil)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	_, _, err = MatchTransferRequests(inventory, []api.NetworkResourceTransition{child, child})
	require.ErrorContains(t, err, "duplicate transfer request")
	child.Spec.SubnetPortCutovers[0].SubnetPort.Namespace = "other"
	_, _, err = MatchTransferRequests(inventory, []api.NetworkResourceTransition{child})
	require.ErrorContains(t, err, "invalid target")
}

func TestCheckTransferOperationStatuses(t *testing.T) {
	source := api.NamespacedName{Namespace: "staging", Name: "reservation"}
	target := api.NamespacedName{Namespace: "tenant", Name: "port"}
	child := api.NetworkResourceTransition{ObjectMeta: metav1.ObjectMeta{Name: "nrt", UID: "uid", Generation: 2}, Spec: api.NetworkResourceTransitionSpec{SubnetPortCutovers: []api.SubnetPortCutoverSpec{{SubnetIPReservation: source, SubnetPort: target}}}}
	pending, err := checkTransferOperationStatuses([]api.NetworkResourceTransition{child})
	require.NoError(t, err)
	require.Len(t, pending, 1)
	child.Status.ObservedGeneration = 2
	child.Status.SubnetPortCutovers = []api.SubnetPortCutoverStatus{{SubnetIPReservation: source, SubnetPort: target, Phase: api.TransitionPhaseFailed, Message: "transfer failed"}}
	_, err = checkTransferOperationStatuses([]api.NetworkResourceTransition{child})
	require.ErrorContains(t, err, "transfer failed")
	child.Status.SubnetPortCutovers[0].Phase = api.TransitionPhaseSucceeded
	pending, err = checkTransferOperationStatuses([]api.NetworkResourceTransition{child})
	require.NoError(t, err)
	require.Empty(t, pending)
	child.Status.SubnetPortCutovers = append(child.Status.SubnetPortCutovers, child.Status.SubnetPortCutovers[0])
	_, err = checkTransferOperationStatuses([]api.NetworkResourceTransition{child})
	require.ErrorContains(t, err, "duplicate")
}

func TestRecoverTransferredVIP(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, vpc.AddToScheme(scheme))
	vip := reservation.SourceVIP{Service: types.NamespacedName{Namespace: "tenant", Name: "service"}, UID: "service-uid", IP: "192.0.2.20"}
	source := api.NamespacedName{Namespace: reservation.StagingNamespace, Name: "source"}
	target := api.NamespacedName{Namespace: "tenant", Name: "target"}
	obj := &vpc.IPAddressAllocation{ObjectMeta: metav1.ObjectMeta{Namespace: target.Namespace, Name: target.Name, UID: "target-uid", OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: vip.Service.Name, UID: vip.UID}}}, Spec: vpc.IPAddressAllocationSpec{UsedFor: vpc.UsedForLBFrontend}, Status: vpc.IPAddressAllocationStatus{AllocationIPs: vip.IP, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}}}
	move := api.IPAddressAllocationMoveSpec{Source: source, Target: target}
	child := api.NetworkResourceTransition{ObjectMeta: metav1.ObjectMeta{Name: "nrt", UID: "nrt-uid", Generation: 1}, Spec: api.NetworkResourceTransitionSpec{IPAddressAllocationMoves: []api.IPAddressAllocationMoveSpec{move}}, Status: api.NetworkResourceTransitionStatus{ObservedGeneration: 1, IPAddressAllocationMoves: []api.IPAddressAllocationMoveStatus{{Source: source, Target: target, Phase: api.TransitionPhaseSucceeded}}}}
	reader := NamespaceTransferInventory{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).Build()}
	got, err := reader.recoverTransferredVIP(context.Background(), vip, []api.NetworkResourceTransition{child})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.True(t, got.Consumed)
	require.Equal(t, source.Name, got.Reservation.Name)
	child.Status.ObservedGeneration = 0
	got, err = reader.recoverTransferredVIP(context.Background(), vip, []api.NetworkResourceTransition{child})
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestRecoverTransferredInterface(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, vpc.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	ref := types.NamespacedName{Namespace: "tenant", Name: "nic"}
	src := api.NamespacedName{Namespace: reservation.StagingNamespace, Name: "source"}
	dst := api.NamespacedName{Namespace: "tenant", Name: "port"}
	nic := &netop.NetworkInterface{ObjectMeta: metav1.ObjectMeta{Namespace: ref.Namespace, Name: ref.Name, UID: "nic-uid"}, Status: netop.NetworkInterfaceStatus{ExternalID: "vif"}}
	port := &vpc.SubnetPort{ObjectMeta: metav1.ObjectMeta{Namespace: dst.Namespace, Name: dst.Name, UID: "port-uid"}, Status: vpc.SubnetPortStatus{Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}, Attachment: vpc.PortAttachment{ID: "vif"}, NetworkInterfaceConfig: vpc.NetworkInterfaceConfig{SubnetID: "subnet", PortSettingID: "setting", LogicalSwitchUUID: "switch", IPAddresses: []vpc.NetworkInterfaceIPAddress{{IPAddress: "192.0.2.10/24"}}}}}
	child := api.NetworkResourceTransition{ObjectMeta: metav1.ObjectMeta{Name: "nrt", UID: "nrt-uid", Generation: 1}, Spec: api.NetworkResourceTransitionSpec{SubnetPortCutovers: []api.SubnetPortCutoverSpec{{SubnetIPReservation: src, SubnetPort: dst}}}, Status: api.NetworkResourceTransitionStatus{ObservedGeneration: 1, SubnetPortCutovers: []api.SubnetPortCutoverStatus{{SubnetIPReservation: src, SubnetPort: dst, Phase: api.TransitionPhaseSucceeded, AttachmentID: "vif"}}}}
	reader := NamespaceTransferInventory{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(nic, port).Build()}
	got, err := reader.recoverTransferredInterface(context.Background(), ref, nic.UID, []string{"192.0.2.10"}, "vdn", []api.NetworkResourceTransition{child})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.True(t, got.Consumed)
	child.Status.SubnetPortCutovers[0].AttachmentID = "other"
	got, err = reader.recoverTransferredInterface(context.Background(), ref, nic.UID, []string{"192.0.2.10"}, "vdn", []api.NetworkResourceTransition{child})
	require.NoError(t, err)
	require.Nil(t, got)
}
