/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"fmt"
	"strings"

	netapi "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	vdnSubnetLinkAPIVersion = "netoperator.vmware.com/v1alpha1"
	vdnSubnetLinkKind       = "VDNSubnetLink"
)

// LinkMapping is the complete expected mapping from independently verified topology.
// DVPG IDs are scoped to the Supervisor's source vCenter.
type LinkMapping struct {
	SubnetPath   string
	DVPGMappings map[string]string
}

type LinkObservation struct {
	Ready   bool
	Pending []string
}

// ObserveVDNSubnetLink verifies the supplied live source identity and the complete
// expected mapping. The caller must independently verify live NSX topology.
// A nil source means an authoritative lookup confirmed that the VDN is missing;
// callers must handle incomplete discovery and read errors before calling.
func ObserveVDNSubnetLink(link *netapi.VDNSubnetLink, source *netapi.VSphereDistributedNetwork, expected LinkMapping) (LinkObservation, error) {
	var out LinkObservation
	if expected.SubnetPath == "" || len(expected.DVPGMappings) == 0 || len(expected.DVPGMappings) > 64 {
		return out, fmt.Errorf("expected subnet and 1 to 64 DVPG mappings must be provided")
	}
	if source == nil {
		return out, fmt.Errorf("source VDN is missing")
	}
	if link == nil {
		out.Pending = append(out.Pending, "VDNSubnetLink is missing")
		return out, nil
	}
	if source.Name == "" || source.UID == "" || source.Namespace != "" {
		return out, fmt.Errorf("invalid source VDN identity")
	}
	if (link.APIVersion != "" && link.APIVersion != vdnSubnetLinkAPIVersion) || (link.Kind != "" && link.Kind != vdnSubnetLinkKind) || link.GetNamespace() != "" || link.GetName() == "" || link.GetUID() == "" {
		return out, fmt.Errorf("invalid VDNSubnetLink identity or API version")
	}
	if !source.DeletionTimestamp.IsZero() {
		return out, fmt.Errorf("source VDN is deleting")
	}
	ownerFound := false
	for _, owner := range link.GetOwnerReferences() {
		if owner.APIVersion == vdnSubnetLinkAPIVersion && owner.Kind == "VSphereDistributedNetwork" {
			if ownerFound || owner.Name != source.Name || owner.UID != source.UID {
				return out, fmt.Errorf("VDNSubnetLink source VDN owner identity mismatch")
			}
			ownerFound = true
		}
	}
	if !ownerFound {
		return out, fmt.Errorf("VDNSubnetLink source VDN owner is missing")
	}
	if !link.GetDeletionTimestamp().IsZero() {
		out.Pending = append(out.Pending, "VDNSubnetLink is deleting")
		return out, nil
	}
	for _, field := range []struct{ want, value, path string }{
		{source.Name, link.Spec.SourceVDN.Name, "spec.sourceVDN.name"},
		{expected.SubnetPath, link.Spec.SubnetPath, "spec.subnetPath"},
	} {
		if field.value == "" {
			out.Pending = append(out.Pending, "VDNSubnetLink missing "+field.path)
			return out, nil
		}
		if field.value != field.want {
			return out, fmt.Errorf("VDNSubnetLink %s mismatch: got %q, expected %q", field.path, field.value, field.want)
		}
	}
	mappings := link.Spec.DVPGMappings
	if len(mappings) == 0 {
		out.Pending = append(out.Pending, "VDNSubnetLink missing dvpgMappings")
		return out, nil
	}
	if len(mappings) != len(expected.DVPGMappings) {
		return out, fmt.Errorf("VDNSubnetLink DVPG mapping count mismatch")
	}
	seen, paths := map[string]bool{}, map[string]bool{}
	for _, entry := range mappings {
		id, path := entry.PortGroupID, entry.PortSettingPath
		want, expectedID := expected.DVPGMappings[id]
		suffix := strings.TrimPrefix(path, expected.SubnetPath+"/port-settings/")
		if id == "" || !expectedID || want != path || seen[id] || paths[path] || suffix == path || suffix == "" || suffix == "default" || strings.Contains(suffix, "/") {
			return out, fmt.Errorf("VDNSubnetLink DVPG mapping mismatch or invalid for %q", id)
		}
		seen[id], paths[path] = true, true
	}
	readySeen := false
	if link.Status != nil {
		for _, condition := range link.Status.Conditions {
			if condition.Type != netapi.VDNSubnetLinkReady {
				continue
			}
			if readySeen {
				return out, fmt.Errorf("duplicate Ready conditions")
			}
			readySeen = true
			if condition.Status != metav1.ConditionTrue && condition.Status != metav1.ConditionFalse && condition.Status != metav1.ConditionUnknown {
				return out, fmt.Errorf("invalid Ready condition status")
			}
			if condition.ObservedGeneration < 0 {
				return out, fmt.Errorf("invalid Ready observedGeneration")
			}
			out.Ready = condition.Status == metav1.ConditionTrue && link.Generation > 0 && condition.ObservedGeneration == link.Generation
		}
	}
	if !out.Ready {
		out.Pending = append(out.Pending, "VDNSubnetLink Ready condition is not current and true")
	}
	return out, nil
}
