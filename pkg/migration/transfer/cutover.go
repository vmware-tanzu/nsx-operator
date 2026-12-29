/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"fmt"
	"sort"
	"strings"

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
	Operation           Operation
	SourceVDN           *netapi.VSphereDistributedNetwork
	SourceDVPGID        string
	OriginalNetworkName string
	Link                *unstructured.Unstructured
	Mapping             LinkMapping
	PortBinding         IdentityBinding
	PortNamespace       *corev1.Namespace
	Port                *vpc.SubnetPort
	LogicalSwitchUUID   string
	SubnetName          string
	PortBackend         PortRealization
}

// AggregateWithCutoverEvidence verifies the VDN mapping and destination port
// for each supplied interface before allowing Aggregate to report success.
// Children and inventory must already be associated with this parent by the
// caller. Each expected cutover must have one evidence record; a record with
// a resource that is not yet ready remains pending.
func AggregateWithCutoverEvidence(inventoryComplete bool, expected []Operation, children []Observation, cutovers []CutoverEvidence) Result {
	want, failures := indexInventory(expected)
	if len(failures) != 0 || !inventoryComplete {
		return Aggregate(inventoryComplete, expected, children)
	}
	verified := make(map[PortTransferRef][]string)
	attachments := make(map[PortTransferRef]string)
	seen := make(map[key]bool)
	evidenceErrors := make(map[key]string)
	var evidenceFailures []string
	evidencePending := make(map[key]string)
	for _, e := range cutovers {
		k := e.Operation.key()
		op, ok := want[k]
		if !ok || k.operationType != SubnetPortCutover {
			evidenceFailures = append(evidenceFailures, fmt.Sprintf("unexpected cutover evidence for %v", k))
			continue
		}
		if seen[k] {
			if evidenceErrors[k] == "" {
				evidenceErrors[k] = "duplicate cutover evidence"
			} else {
				evidenceErrors[k] += "; duplicate cutover evidence"
			}
			continue
		}
		seen[k] = true
		ips, err := normalizeIPs(e.Operation.IPs)
		if err != nil || !equal(ips, op.IPs) || e.PortBinding.Ref != op.Target || e.SourceDVPGID == "" || e.OriginalNetworkName == "" {
			evidenceErrors[k] = "invalid cutover inventory identity or addresses"
			continue
		}
		setting, ok := e.Mapping.DVPGMappings[e.SourceDVPGID]
		if !ok || setting == "" {
			evidenceErrors[k] = fmt.Sprintf("source DVPG %q has no mapping", e.SourceDVPGID)
			continue
		}
		link, err := ObserveVDNSubnetLink(e.Link, e.SourceVDN, e.Mapping)
		if err != nil {
			evidenceErrors[k] = err.Error()
			continue
		}
		if !link.Ready {
			evidencePending[k] = strings.Join(link.Pending, "; ")
			continue
		}
		ready, err := ObserveSubnetPortReady(e.PortBinding, e.PortNamespace, e.Port, e.SubnetName, e.LogicalSwitchUUID, e.OriginalNetworkName, setting, e.PortBackend, op.IPs)
		if err != nil {
			evidenceErrors[k] = err.Error()
			continue
		}
		if ready {
			ref := PortTransferRef{op.Source, op.Target}
			verified[ref] = op.IPs
			attachments[ref] = e.Port.Status.Attachment.ID
		}
	}
	for k := range want {
		if k.operationType == SubnetPortCutover && !seen[k] {
			evidenceErrors[k] = "missing cutover evidence record"
		}
	}
	observations := make([]Observation, len(children))
	for i, child := range children {
		observations[i] = child
		// Do not trust separately supplied cutover evidence in this entry point.
		observations[i].VerifiedCutoverIPs = verified
		observations[i].VerifiedCutoverAttachmentIDs = attachments
	}
	result := aggregate(inventoryComplete, expected, observations, evidenceErrors, evidencePending)
	result.Failures = append(result.Failures, evidenceFailures...)
	sort.Strings(result.Failures)
	result.Ready = len(result.Pending) == 0 && len(result.Failures) == 0
	return result
}
