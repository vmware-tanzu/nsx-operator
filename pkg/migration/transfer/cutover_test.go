/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"testing"

	"github.com/stretchr/testify/require"
	netapi "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

func TestAggregateCutoversForTwoDVPGs(t *testing.T) {
	subnet := "/orgs/default/projects/project/vpcs/vpc/subnets/subnet"
	a, b := subnet+"/port-settings/a", subnet+"/port-settings/b"
	mapping := LinkMapping{SubnetPath: subnet, DVPGMappings: map[string]string{"dvpg-a": a, "dvpg-b": b}}
	source := &netapi.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn", UID: "vdn-uid"}}
	link := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": vdnSubnetLinkAPIVersion, "kind": vdnSubnetLinkKind,
		"metadata": map[string]interface{}{"name": "link", "uid": "link-uid", "generation": int64(1), "ownerReferences": []interface{}{map[string]interface{}{"apiVersion": vdnSubnetLinkAPIVersion, "kind": "VSphereDistributedNetwork", "name": "vdn", "uid": "vdn-uid"}}},
		"spec":     map[string]interface{}{"sourceVDN": map[string]interface{}{"name": "vdn"}, "subnetPath": subnet, "dvpgMappings": []interface{}{map[string]interface{}{"portGroupID": "dvpg-a", "portSettingPath": a}, map[string]interface{}{"portGroupID": "dvpg-b", "portSettingPath": b}}},
		"status":   map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True", "observedGeneration": int64(1)}}},
	}}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "namespace"}}
	var expected []Operation
	var evidence []CutoverEvidence
	child := &api.NetworkResourceTransition{ObjectMeta: metav1.ObjectMeta{Name: "child", UID: "child-uid", Generation: 1}, Status: api.NetworkResourceTransitionStatus{ObservedGeneration: 1}}
	for i, data := range []struct{ id, setting, ip string }{{"a", a, "192.0.2.1"}, {"b", b, "192.0.2.2"}} {
		src := api.NamespacedName{Namespace: "staging", Name: "reservation-" + data.id}
		dst := api.NamespacedName{Namespace: "tenant", Name: "port-" + data.id}
		op := Operation{Type: SubnetPortCutover, Source: src, Target: dst, IPs: []string{data.ip}}
		port := &vpc.SubnetPort{ObjectMeta: metav1.ObjectMeta{Name: dst.Name, Namespace: dst.Namespace, UID: types.UID("port-" + data.id)}, Spec: vpc.SubnetPortSpec{Subnet: "subnet", PortSettingName: "network-" + data.id}, Status: vpc.SubnetPortStatus{Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}, Attachment: vpc.PortAttachment{ID: "vif-" + data.id}, NetworkInterfaceConfig: vpc.NetworkInterfaceConfig{LogicalSwitchUUID: "switch", IPAddresses: []vpc.NetworkInterfaceIPAddress{{IPAddress: data.ip}}}}}
		expected = append(expected, op)
		evidence = append(evidence, CutoverEvidence{Operation: op, SourceVDN: source, SourceDVPGID: "dvpg-" + data.id, OriginalNetworkName: "network-" + data.id, Link: link, Mapping: mapping, PortBinding: IdentityBinding{Ref: dst, NamespaceUID: ns.UID, ObjectUID: port.UID}, PortNamespace: ns, Port: port, LogicalSwitchUUID: "switch", SubnetName: "subnet", PortBackend: PortRealization{Realized: true, PortSettingPath: data.setting, LogicalSwitchUUID: "switch", AttachmentID: "vif-" + data.id, IPs: []string{data.ip}}})
		child.Spec.SubnetPortCutovers = append(child.Spec.SubnetPortCutovers, api.SubnetPortCutoverSpec{SubnetIPReservation: src, SubnetPort: dst})
		// An omitted status IP is allowed when the target independently proves it.
		status := api.SubnetPortCutoverStatus{SubnetIPReservation: src, SubnetPort: dst, Phase: api.TransitionPhaseSucceeded}
		if i == 0 {
			status.IPAddresses = []string{data.ip}
		}
		child.Status.SubnetPortCutovers = append(child.Status.SubnetPortCutovers, status)
	}
	children := []Observation{{Child: child}}
	result := AggregateWithCutoverEvidence(true, expected, children, evidence)
	require.True(t, result.Ready)
	child.Status.SubnetPortCutovers[1].Phase = api.TransitionPhaseInProgress
	result = AggregateWithCutoverEvidence(true, expected, children, evidence)
	require.False(t, result.Ready)
	require.NotEmpty(t, result.Pending)
	child.Status.SubnetPortCutovers[1].Phase = api.TransitionPhaseSucceeded
	evidence[1].PortBackend.PortSettingPath = a
	result = AggregateWithCutoverEvidence(true, expected, children, evidence)
	require.False(t, result.Ready)
	require.True(t, result.Failed())
	require.Contains(t, result.Failures[0], "PortSetting path mismatch")
	require.Empty(t, result.Pending)
	require.Equal(t, api.TransitionPhaseFailed, result.Operations[1].Phase)
	require.Contains(t, result.Operations[1].Message, "PortSetting path mismatch")
	child.Status.SubnetPortCutovers[1].Phase = api.TransitionPhaseFailed
	child.Status.SubnetPortCutovers[1].Message = "backend failure"
	result = AggregateWithCutoverEvidence(true, expected, children, evidence)
	require.Contains(t, result.Operations[1].Message, "backend failure")
	require.Contains(t, result.Operations[1].Message, "PortSetting path mismatch")
	child.Status.SubnetPortCutovers[1].Phase = api.TransitionPhaseSucceeded
	child.Status.SubnetPortCutovers[1].Message = ""
	evidence[1].PortBackend.PortSettingPath = b
	result = AggregateWithCutoverEvidence(true, expected, children, evidence[:1])
	require.True(t, result.Failed())
	require.Empty(t, result.Pending)
	require.Equal(t, api.TransitionPhaseFailed, result.Operations[1].Phase)
	require.Contains(t, result.Operations[1].Message, "missing cutover evidence")
	result = AggregateWithCutoverEvidence(true, expected, nil, evidence[:1])
	require.True(t, result.Failed())
	require.Contains(t, result.Failures[0], "reservation-b")
	require.Contains(t, result.Failures[0], "port-b")
	require.Contains(t, result.Failures[0], "missing cutover evidence")
	missingSource := append([]CutoverEvidence(nil), evidence...)
	missingSource[1].SourceVDN = nil
	result = AggregateWithCutoverEvidence(true, expected, children, missingSource)
	require.True(t, result.Failed())
	require.Contains(t, result.Operations[1].Message, "source VDN is missing")
	missingLink := append([]CutoverEvidence(nil), evidence...)
	missingLink[1].Link = nil
	result = AggregateWithCutoverEvidence(true, expected, children, missingLink)
	require.False(t, result.Failed())
	require.Equal(t, "VDNSubnetLink is missing", result.Operations[1].Message)
	require.Contains(t, result.Pending[0], "VDNSubnetLink is missing")
	child.Status.SubnetPortCutovers[1].Phase = api.TransitionPhaseFailed
	result = AggregateWithCutoverEvidence(true, expected, children, missingLink)
	require.True(t, result.Failed())
	require.Empty(t, result.Pending)
	child.Status.SubnetPortCutovers[1].Phase = api.TransitionPhaseSucceeded
	missingPort := append([]CutoverEvidence(nil), evidence...)
	missingPort[1].Port = nil
	result = AggregateWithCutoverEvidence(true, expected, children, missingPort)
	require.False(t, result.Failed())
	require.Equal(t, api.TransitionPhaseInProgress, result.Operations[1].Phase)
	require.NotEmpty(t, result.Pending)
	result = AggregateWithCutoverEvidence(true, expected, children, append(append([]CutoverEvidence(nil), evidence...), evidence[1]))
	require.True(t, result.Failed())
	require.Equal(t, api.TransitionPhaseFailed, result.Operations[1].Phase)
	require.Contains(t, result.Operations[1].Message, "duplicate cutover evidence")
	child.Status.SubnetPortCutovers[1].AttachmentID = "other-vif"
	result = AggregateWithCutoverEvidence(true, expected, children, evidence)
	require.True(t, result.Failed())
	require.Equal(t, api.TransitionPhaseFailed, result.Operations[1].Phase)
	require.Contains(t, result.Operations[1].Message, "attachment ID mismatch")
	child.Status.SubnetPortCutovers[1].AttachmentID = "vif-b"
	require.True(t, AggregateWithCutoverEvidence(true, expected, children, evidence).Ready)
	child.Status.SubnetPortCutovers[1].AttachmentID = ""
	evidence[1].Port.Status.Attachment.ID = ""
	result = AggregateWithCutoverEvidence(true, expected, children, evidence)
	require.False(t, result.Ready)
	require.NotEmpty(t, result.Pending)
	evidence[1].Port.Status.Attachment.ID = "vif-b"
	child.Status.SubnetPortCutovers[1].IPAddresses = []string{"192.0.2.99"}
	result = AggregateWithCutoverEvidence(true, expected, children, evidence)
	require.True(t, result.Failed())
	require.Contains(t, result.Failures[0], "incorrect addresses")
}
