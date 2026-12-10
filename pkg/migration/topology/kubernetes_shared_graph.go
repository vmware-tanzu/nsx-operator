/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package topology

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
)

const vdnSubnetLinkKind = "VDNSubnetLink"

// KubernetesSharedGraph discovers live Namespace consumers of the source VDNs
// and DVPGs in a batch, plus existing links and staging reservations. It uses
// direct API reads so arbitration does not depend on a controller cache.
type KubernetesSharedGraph struct {
	Reader client.Reader
}

func (g KubernetesSharedGraph) DiscoverShared(ctx context.Context, batch *api.NamespaceNetworkTransition, networks []inspection.Network) ([]ResourceIdentity, []ConsumerIdentity, error) {
	if g.Reader == nil || batch == nil || batch.UID == "" {
		return nil, nil, fmt.Errorf("live Kubernetes reader and identified transition are required")
	}
	byVDN := make(map[string][]string, len(networks))
	resourceSet := map[ResourceIdentity]struct{}{}
	vdnUIDs := make(map[string]types.UID, len(networks))
	for _, network := range networks {
		name := network.Source.VDNName
		if name == "" || len(network.Source.Topologies) == 0 {
			return nil, nil, fmt.Errorf("VDN source identity and physical backing are required")
		}
		vdn := &netop.VSphereDistributedNetwork{}
		if err := g.Reader.Get(ctx, client.ObjectKey{Name: name}, vdn); err != nil {
			return nil, nil, fmt.Errorf("read source VDN %s: %w", name, err)
		}
		if vdn.UID == "" || !vdn.DeletionTimestamp.IsZero() {
			return nil, nil, fmt.Errorf("source VDN %s has no stable live identity", name)
		}
		vdnUIDs[name] = vdn.UID
		for _, backing := range network.Source.Topologies {
			if _, err := inspection.DVPGIdentity(backing.VCenterUUID, backing.PortGroupID); err != nil {
				return nil, nil, fmt.Errorf("VDN %s: %w", name, err)
			}
		}
		byVDN[name] = nil
	}

	var namespaces corev1.NamespaceList
	if err := g.Reader.List(ctx, &namespaces); err != nil {
		return nil, nil, fmt.Errorf("listing live Namespaces for shared topology: %w", err)
	}
	namespaceUID := make(map[string]types.UID, len(namespaces.Items))
	for i := range namespaces.Items {
		ns := &namespaces.Items[i]
		if ns.DeletionTimestamp.IsZero() {
			namespaceUID[ns.Name] = ns.UID
		}
	}
	var namespaceNetworks netop.NetworkList
	if err := g.Reader.List(ctx, &namespaceNetworks); err != nil {
		return nil, nil, fmt.Errorf("listing live Networks for shared topology: %w", err)
	}
	networkNames := make(map[string]map[string][]string)
	for i := range namespaceNetworks.Items {
		network := &namespaceNetworks.Items[i]
		if !network.DeletionTimestamp.IsZero() || network.Spec.Type != netop.NetworkTypeVDS || network.Spec.ProviderRef.APIGroup != netop.GroupName || network.Spec.ProviderRef.Kind != "VSphereDistributedNetwork" || network.Spec.ProviderRef.Name == "" {
			continue
		}
		if _, liveNamespace := namespaceUID[network.Namespace]; !liveNamespace {
			continue
		}
		vdn := network.Spec.ProviderRef.Name
		if _, relevant := byVDN[vdn]; relevant {
			byVDN[vdn] = append(byVDN[vdn], network.Namespace)
			if networkNames[vdn] == nil {
				networkNames[vdn] = make(map[string][]string)
			}
			networkNames[vdn][network.Namespace] = append(networkNames[vdn][network.Namespace], network.Name)
		}
	}
	for vdn := range byVDN {
		slices.Sort(byVDN[vdn])
		byVDN[vdn] = slices.Compact(byVDN[vdn])
	}

	consumers := make([]ConsumerIdentity, 0)
	for _, network := range networks {
		for _, namespace := range byVDN[network.Source.VDNName] {
			for _, backing := range network.Source.Topologies {
				key, _ := inspection.DVPGIdentity(backing.VCenterUUID, backing.PortGroupID)
				for _, name := range networkNames[network.Source.VDNName][namespace] {
					consumers = append(consumers, ConsumerIdentity{Resource: ResourceIdentity{ResourceType: ResourceDVPG, Key: key, VDNName: network.Source.VDNName}, APIGroup: netop.GroupName, Kind: "Network", Namespace: namespace, NamespaceUID: namespaceUID[namespace], Name: name})
				}
			}
		}
	}

	links := &unstructured.UnstructuredList{}
	links.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind(vdnSubnetLinkKind + "List"))
	if err := g.Reader.List(ctx, links); err != nil {
		return nil, nil, fmt.Errorf("listing VDNSubnetLinks: %w", err)
	}
	linkByVDN := make(map[string]string)
	relevantSubnetPaths := make(map[string]struct{})
	for i := range links.Items {
		link := &links.Items[i]
		vdn, _, err := unstructured.NestedString(link.Object, "spec", "sourceVDN", "name")
		if err != nil {
			return nil, nil, fmt.Errorf("reading VDNSubnetLink %s source: %w", link.GetName(), err)
		}
		if _, relevant := byVDN[vdn]; !relevant {
			continue
		}
		if previous, exists := linkByVDN[vdn]; exists {
			return nil, nil, fmt.Errorf("source VDN %s has ambiguous VDNSubnetLinks %s and %s", vdn, previous, link.GetName())
		}
		linkByVDN[vdn] = link.GetName()
		if !link.GetDeletionTimestamp().IsZero() {
			return nil, nil, fmt.Errorf("VDNSubnetLink %s is terminating", link.GetName())
		}
		subnetPath, found, err := unstructured.NestedString(link.Object, "spec", "subnetPath")
		if err != nil || !found || subnetPath == "" {
			return nil, nil, fmt.Errorf("VDNSubnetLink %s has no valid subnet path", link.GetName())
		}
		relevantSubnetPaths[subnetPath] = struct{}{}
		var owner *metav1.OwnerReference
		for j := range link.GetOwnerReferences() {
			candidate := &link.GetOwnerReferences()[j]
			if candidate.Kind == "VSphereDistributedNetwork" {
				if owner != nil {
					return nil, nil, fmt.Errorf("VDNSubnetLink %s has multiple VDN owners", link.GetName())
				}
				owner = candidate
			}
		}
		if owner == nil || owner.Name != vdn || owner.UID == "" {
			return nil, nil, fmt.Errorf("VDNSubnetLink %s has no stable source VDN owner", link.GetName())
		}
		if owner.UID != vdnUIDs[vdn] {
			return nil, nil, fmt.Errorf("VDNSubnetLink %s owner UID does not match live source VDN %s", link.GetName(), vdn)
		}
		resource := ResourceIdentity{ResourceType: ResourceVDNSubnetLink, Key: string(owner.UID), VDNName: vdn}
		if batch.Spec.Action == api.ActionRollback {
			resourceSet[resource] = struct{}{}
		}
		for _, namespace := range byVDN[vdn] {
			consumers = append(consumers, ConsumerIdentity{Resource: ResourceIdentity{ResourceType: ResourceVDN, Key: vdn, VDNName: vdn}, APIGroup: netop.GroupName, Kind: vdnSubnetLinkKind, Namespace: namespace, NamespaceUID: namespaceUID[namespace], Name: link.GetName()})
		}
		mappings, found, err := unstructured.NestedSlice(link.Object, "spec", "dvpgMappings")
		if err != nil || !found {
			return nil, nil, fmt.Errorf("VDNSubnetLink %s has invalid DVPG mappings", link.GetName())
		}
		for _, value := range mappings {
			entry, ok := value.(map[string]any)
			if !ok {
				return nil, nil, fmt.Errorf("VDNSubnetLink %s has malformed mapping", link.GetName())
			}
			id, _ := entry["portGroupID"].(string)
			setting, _ := entry["portSettingPath"].(string)
			if id == "" || setting == "" {
				return nil, nil, fmt.Errorf("VDNSubnetLink %s has incomplete mapping", link.GetName())
			}
			for _, network := range networks {
				if network.Source.VDNName != vdn {
					continue
				}
				for _, backing := range network.Source.Topologies {
					if backing.PortGroupID == id {
						key, _ := inspection.DVPGIdentity(backing.VCenterUUID, id)
						if batch.Spec.Action == api.ActionRollback {
							resourceSet[ResourceIdentity{ResourceType: ResourceDVPG, Key: key, VDNName: vdn}] = struct{}{}
						}
						for _, namespace := range byVDN[vdn] {
							consumers = append(consumers, ConsumerIdentity{Resource: ResourceIdentity{ResourceType: ResourceDVPG, Key: key, VDNName: vdn}, APIGroup: netop.GroupName, Kind: vdnSubnetLinkKind, Namespace: namespace, NamespaceUID: namespaceUID[namespace], Name: link.GetName()})
						}
					}
				}
			}
		}
	}

	var reservations vpc.SubnetIPReservationList
	if err := g.Reader.List(ctx, &reservations, client.InNamespace("vmware-system-net-staging")); err != nil {
		return nil, nil, fmt.Errorf("listing staging SubnetIPReservations: %w", err)
	}
	type sourceRef struct {
		Kind, Namespace, Name string
		UID                   types.UID
		VIP                   string `json:"vip,omitempty"`
	}
	for i := range reservations.Items {
		item := &reservations.Items[i]
		encoded := item.Annotations["migration.network.vmware.com/source-ref"]
		if encoded == "" {
			continue
		}
		var source sourceRef
		if err := json.Unmarshal([]byte(encoded), &source); err != nil {
			if _, relevant := relevantSubnetPaths[item.Spec.Subnet]; relevant {
				return nil, nil, fmt.Errorf("decoding source identity on relevant staging reservation %s/%s: %w", item.Namespace, item.Name, err)
			}
			// A reservation on an unrelated subnet cannot be attributed to this
			// graph. Its owner is validated by the action-specific reservation
			// barrier before any mutation.
			continue
		}
		if source.Kind == "" || source.Namespace == "" || source.Name == "" || source.UID == "" {
			if _, relevant := relevantSubnetPaths[item.Spec.Subnet]; relevant {
				return nil, nil, fmt.Errorf("relevant staging reservation %s/%s has incomplete source identity", item.Namespace, item.Name)
			}
			continue
		}
		for _, network := range networks {
			if !slices.Contains(byVDN[network.Source.VDNName], source.Namespace) {
				continue
			}
			for _, backing := range network.Source.Topologies {
				key, _ := inspection.DVPGIdentity(backing.VCenterUUID, backing.PortGroupID)
				consumers = append(consumers, ConsumerIdentity{Resource: ResourceIdentity{ResourceType: ResourceDVPG, Key: key, VDNName: network.Source.VDNName}, APIGroup: "crd.nsx.vmware.com", Kind: "SubnetIPReservation", Namespace: item.Namespace, NamespaceUID: namespaceUID[source.Namespace], Name: item.Name})
			}
		}
	}

	resources := make([]ResourceIdentity, 0, len(resourceSet))
	for resource := range resourceSet {
		resources = append(resources, resource)
	}
	sort.Slice(resources, func(i, j int) bool {
		if resources[i].ResourceType != resources[j].ResourceType {
			return resources[i].ResourceType < resources[j].ResourceType
		}
		return resources[i].Key < resources[j].Key
	})
	sort.Slice(consumers, func(i, j int) bool {
		a, b := consumers[i], consumers[j]
		if a.Resource.Key != b.Resource.Key {
			return a.Resource.Key < b.Resource.Key
		}
		if a.Namespace != b.Namespace {
			return a.Namespace < b.Namespace
		}
		return a.Name < b.Name
	})
	return resources, consumers, nil
}
