/*
Copyright © 2026 Broadcom, Inc. All Rights Reserved.

	SPDX-License-Identifier: Apache-2.0
*/
package transfer

import (
	"github.com/stretchr/testify/require"
	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"testing"
)

func TestCheckTargetPortStatus(t *testing.T) {
	op := Operation{Type: SubnetPortCutover, Target: api.NamespacedName{Namespace: "tenant", Name: "port"}, IPs: []string{"192.0.2.10"}}
	port := &vpc.SubnetPort{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "port", UID: "uid"}, Status: vpc.SubnetPortStatus{Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}, Attachment: vpc.PortAttachment{ID: "vif"}, NetworkInterfaceConfig: vpc.NetworkInterfaceConfig{SubnetID: "subnet", PortSettingID: "setting", LogicalSwitchUUID: "switch", IPAddresses: []vpc.NetworkInterfaceIPAddress{{IPAddress: "192.0.2.10/24"}}}}}
	ready, err := CheckTargetPortStatus(op, port)
	require.NoError(t, err)
	require.True(t, ready)
	port.Status.Attachment.ID = ""
	ready, err = CheckTargetPortStatus(op, port)
	require.NoError(t, err)
	require.False(t, ready)
	port.Status.Attachment.ID = "vif"
	port.Status.NetworkInterfaceConfig.IPAddresses[0].IPAddress = "192.0.2.11/24"
	_, err = CheckTargetPortStatus(op, port)
	require.ErrorContains(t, err, "different IP")
}
func TestCheckTargetAllocationStatus(t *testing.T) {
	op := Operation{Type: IPAddressAllocationMove, Target: api.NamespacedName{Namespace: "tenant", Name: "vip"}, IPs: []string{"192.0.2.20"}}
	obj := &vpc.IPAddressAllocation{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "vip", UID: "uid"}, Spec: vpc.IPAddressAllocationSpec{UsedFor: vpc.UsedForLBFrontend}, Status: vpc.IPAddressAllocationStatus{AllocationIPs: "192.0.2.20", Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}}}
	ready, err := CheckTargetAllocationStatus(op, obj)
	require.NoError(t, err)
	require.True(t, ready)
	obj.Status.AllocationIPs = "192.0.2.21"
	_, err = CheckTargetAllocationStatus(op, obj)
	require.ErrorContains(t, err, "different VIP")
}
