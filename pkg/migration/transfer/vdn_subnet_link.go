/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	netapi "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
func ObserveVDNSubnetLink(link *unstructured.Unstructured, source *netapi.VSphereDistributedNetwork, expected LinkMapping) (LinkObservation, error) {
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
	if link.GetAPIVersion() != vdnSubnetLinkAPIVersion || link.GetKind() != vdnSubnetLinkKind || link.GetNamespace() != "" || link.GetName() == "" || link.GetUID() == "" {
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
	for _, field := range []struct {
		want string
		path []string
	}{
		{source.Name, []string{"spec", "sourceVDN", "name"}},
		{expected.SubnetPath, []string{"spec", "subnetPath"}},
	} {
		value, found, err := unstructured.NestedString(link.Object, field.path...)
		if err != nil {
			return out, fmt.Errorf("VDNSubnetLink %s: %w", strings.Join(field.path, "."), err)
		}
		if !found || value == "" {
			out.Pending = append(out.Pending, "VDNSubnetLink missing "+strings.Join(field.path, "."))
			return out, nil
		}
		if value != field.want {
			return out, fmt.Errorf("VDNSubnetLink %s mismatch: got %q, expected %q", strings.Join(field.path, "."), value, field.want)
		}
	}
	mappings, found, err := unstructured.NestedSlice(link.Object, "spec", "dvpgMappings")
	if err != nil {
		return out, fmt.Errorf("VDNSubnetLink dvpgMappings: %w", err)
	}
	if !found || len(mappings) == 0 {
		out.Pending = append(out.Pending, "VDNSubnetLink missing dvpgMappings")
		return out, nil
	}
	if len(mappings) != len(expected.DVPGMappings) {
		return out, fmt.Errorf("VDNSubnetLink DVPG mapping count mismatch")
	}
	seen, paths := map[string]bool{}, map[string]bool{}
	for _, entry := range mappings {
		m, ok := entry.(map[string]interface{})
		if !ok {
			return out, fmt.Errorf("invalid DVPG mapping")
		}
		id, idOK := m["portGroupID"].(string)
		path, pathOK := m["portSettingPath"].(string)
		want, expectedID := expected.DVPGMappings[id]
		suffix := strings.TrimPrefix(path, expected.SubnetPath+"/port-settings/")
		if !idOK || id == "" || !pathOK || !expectedID || want != path || seen[id] || paths[path] || suffix == path || suffix == "" || suffix == "default" || strings.Contains(suffix, "/") {
			return out, fmt.Errorf("VDNSubnetLink DVPG mapping mismatch or invalid for %q", id)
		}
		seen[id], paths[path] = true, true
	}
	// Access the slice directly: standard JSON decoders can represent numbers as
	// float64 or json.Number, which unstructured.NestedSlice cannot deep-copy.
	status, _ := link.Object["status"].(map[string]interface{})
	conditions, ok := status["conditions"].([]interface{})
	if !ok && status["conditions"] != nil {
		return out, fmt.Errorf("invalid VDNSubnetLink conditions")
	}
	readySeen := false
	for _, entry := range conditions {
		condition, ok := entry.(map[string]interface{})
		if !ok {
			return out, fmt.Errorf("invalid VDNSubnetLink condition")
		}
		if condition["type"] != "Ready" {
			continue
		}
		if readySeen {
			return out, fmt.Errorf("duplicate Ready conditions")
		}
		readySeen = true
		conditionStatus, ok := condition["status"].(string)
		if !ok || (conditionStatus != "True" && conditionStatus != "False" && conditionStatus != "Unknown") {
			return out, fmt.Errorf("invalid Ready condition status")
		}
		// The Supervisor migration detailed design (§3.5.3.3) defines freshness
		// on the Ready condition itself.
		generation, present := condition["observedGeneration"]
		if present && generation != nil {
			n, valid := conditionGeneration(generation)
			if !valid || n < 0 {
				return out, fmt.Errorf("invalid Ready observedGeneration")
			}
			metadata, _ := link.Object["metadata"].(map[string]interface{})
			current, valid := conditionGeneration(metadata["generation"])
			out.Ready = conditionStatus == "True" && valid && current > 0 && n == current
		}
	}
	if !out.Ready {
		out.Pending = append(out.Pending, "VDNSubnetLink Ready condition is not current and true")
	}
	return out, nil
}

func conditionGeneration(value interface{}) (int64, bool) {
	switch n := value.(type) {
	case int64:
		return n, true
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n >= 9223372036854775808.0 || math.Trunc(n) != n {
			return 0, false
		}
		return int64(n), true
	case json.Number:
		v, err := strconv.ParseInt(string(n), 10, 64)
		return v, err == nil
	default:
		return 0, false
	}
}
