// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"fmt"
	"sort"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const defaultNetworkLabel = "vmware.com/is-default-network"

// retainedVDSConfiguration reconstructs effective namespace intent from the
// Network CRs that Net Operator retains until Commit or completed Rollback.
func retainedVDSConfiguration(ctx context.Context, reader client.Reader, namespace string) (map[string]any, error) {
	var networks netop.NetworkList
	if err := reader.List(ctx, &networks, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("listing retained Networks in %q: %w", namespace, err)
	}
	names := sets.New[string]()
	defaultName := ""
	var ownerUID string
	for i := range networks.Items {
		network := &networks.Items[i]
		if network.Spec.Type != netop.NetworkTypeVDS {
			continue
		}
		ref := network.Spec.ProviderRef
		owner := metav1.GetControllerOf(network)
		if !network.DeletionTimestamp.IsZero() || ref.APIGroup != netop.GroupName || ref.Kind != "VSphereDistributedNetwork" || ref.Name == "" || ref.Namespace != "" || (ref.APIVersion != "" && ref.APIVersion != "v1alpha1" && ref.APIVersion != netop.SchemeGroupVersion.String()) ||
			owner == nil || owner.APIVersion != netop.SchemeGroupVersion.String() || owner.Kind != "NamespaceNetworkConfiguration" || owner.UID == "" || network.Labels["netoperator.vmware.com/managed-by-nnc"] != owner.Name {
			return nil, fmt.Errorf("retained Network %s/%s has invalid provider or ownership", namespace, network.Name)
		}
		if names.Has(ref.Name) {
			return nil, fmt.Errorf("namespace %q has duplicate Networks for VDN %q", namespace, ref.Name)
		}
		if ownerUID != "" && ownerUID != string(owner.UID) {
			return nil, fmt.Errorf("namespace %q has retained Networks owned by different NamespaceNetworkConfigurations", namespace)
		}
		ownerUID = string(owner.UID)
		names.Insert(ref.Name)
		if network.Labels[defaultNetworkLabel] == "true" {
			if defaultName != "" {
				return nil, fmt.Errorf("namespace %q has multiple default VDS Networks", namespace)
			}
			defaultName = ref.Name
		}
	}
	if len(names) == 0 || defaultName == "" {
		return nil, fmt.Errorf("namespace %q requires retained VDS Networks with exactly one default", namespace)
	}
	if len(names) > 32 {
		return nil, fmt.Errorf("namespace %q has more than 32 retained VDS Networks", namespace)
	}
	sorted := sets.List(names)
	sort.Strings(sorted)
	refs := make([]any, 0, len(sorted))
	for _, name := range sorted {
		refs = append(refs, map[string]any{"name": name})
	}
	return map[string]any{"networks": refs, "defaultWorkloadNetwork": defaultName}, nil
}

// sameVDSConfiguration compares the effective default and the unordered VDN list.
func sameVDSConfiguration(current, expected map[string]any) bool {
	if current == nil || expected == nil {
		return false
	}
	for field := range current {
		if field != "networks" && field != "defaultWorkloadNetwork" {
			return false
		}
	}
	actualList, _, err := unstructured.NestedSlice(current, "networks")
	if err != nil {
		return false
	}
	expectedList, _, err := unstructured.NestedSlice(expected, "networks")
	if err != nil {
		return false
	}
	actual, desired := sets.New[string](), sets.New[string]()
	for _, item := range actualList {
		ref, ok := item.(map[string]any)
		if !ok || len(ref) != 1 {
			return false
		}
		name, ok := ref["name"].(string)
		if !ok || name == "" || actual.Has(name) {
			return false
		}
		actual.Insert(name)
	}
	for _, item := range expectedList {
		ref, ok := item.(map[string]any)
		if !ok {
			return false
		}
		name, ok := ref["name"].(string)
		if !ok || name == "" {
			return false
		}
		desired.Insert(name)
	}
	defaultName, _, err := unstructured.NestedString(current, "defaultWorkloadNetwork")
	if err != nil {
		return false
	}
	if defaultName == "" && len(actualList) > 0 {
		defaultName, _ = actualList[0].(map[string]any)["name"].(string)
	}
	expectedDefault, _, err := unstructured.NestedString(expected, "defaultWorkloadNetwork")
	return err == nil && actual.Equal(desired) && defaultName == expectedDefault
}
