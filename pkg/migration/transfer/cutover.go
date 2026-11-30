/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"fmt"
	"sort"

	netapi "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

// CutoverEvidence binds one protected interface operation to the source VDN
// and DVPG independently resolved from the live inventory. The caller must
// establish the original Network name, source DVPG and live NSX port path;
// this function does not discover or authenticate those facts.
type CutoverEvidence struct {
	Operation               Operation
	SourceVDN               *netapi.VSphereDistributedNetwork
	SourceDVPGID            string
	OriginalNetworkName     string
	Link                    *unstructured.Unstructured
	Mapping                 LinkMapping
	PortBinding             IdentityBinding
	PortNamespace           *corev1.Namespace
	Port                    *vpc.SubnetPort
	LogicalSwitchUUID       string
	RealizedPortSettingPath string
}

// AggregateWithCutoverEvidence verifies the VDN mapping and destination port
// for each supplied interface before allowing Aggregate to report success.
// Children and inventory must already be associated with this parent by the
// caller. Evidence absent, pending or conflicting cannot yield success.
func AggregateWithCutoverEvidence(inventoryComplete bool, expected []Operation, children []Observation, cutovers []CutoverEvidence) Result {
	want, failures := indexInventory(expected)
	if len(failures) != 0 || !inventoryComplete {
		return Aggregate(inventoryComplete, expected, children)
	}
	verified := make(map[PortTransferRef][]string)
	seen := make(map[key]bool)
	var evidenceFailures []string
	for _, e := range cutovers {
		k := e.Operation.key()
		op, ok := want[k]
		if !ok || k.operationType != SubnetPortCutover || seen[k] {
			evidenceFailures = append(evidenceFailures, fmt.Sprintf("unexpected or duplicate cutover evidence for %v", k))
			continue
		}
		seen[k] = true
		ips, err := normalizeIPs(e.Operation.IPs)
		if err != nil || !equal(ips, op.IPs) || e.PortBinding.Ref != op.Target || e.SourceDVPGID == "" || e.OriginalNetworkName == "" {
			evidenceFailures = append(evidenceFailures, fmt.Sprintf("invalid cutover inventory identity or addresses for %v", k))
			continue
		}
		setting, ok := e.Mapping.DVPGMappings[e.SourceDVPGID]
		if !ok || setting == "" {
			evidenceFailures = append(evidenceFailures, fmt.Sprintf("source DVPG %q has no mapping for %v", e.SourceDVPGID, k))
			continue
		}
		link, err := ObserveVDNSubnetLink(e.Link, e.SourceVDN, e.Mapping)
		if err != nil {
			evidenceFailures = append(evidenceFailures, fmt.Sprintf("cutover %v: %v", k, err))
			continue
		}
		if !link.Ready {
			continue
		}
		ready, err := ObserveSubnetPortReady(e.PortBinding, e.PortNamespace, e.Port, e.LogicalSwitchUUID, e.OriginalNetworkName, setting, e.RealizedPortSettingPath, op.IPs)
		if err != nil {
			evidenceFailures = append(evidenceFailures, fmt.Sprintf("cutover %v: %v", k, err))
			continue
		}
		if ready {
			verified[PortTransferRef{op.Source, op.Target}] = op.IPs
		}
	}
	observations := make([]Observation, len(children))
	for i, child := range children {
		observations[i] = child
		// Do not trust separately supplied cutover evidence in this entry point.
		observations[i].VerifiedCutoverIPs = verified
	}
	result := Aggregate(inventoryComplete, expected, observations)
	result.Failures = append(result.Failures, evidenceFailures...)
	sort.Strings(result.Failures)
	result.Ready = len(result.Pending) == 0 && len(result.Failures) == 0
	return result
}
