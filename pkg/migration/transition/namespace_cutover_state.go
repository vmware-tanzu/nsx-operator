/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"
	"sort"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
)

// NamespaceCutoverStateReader reconstructs the provider handoff from live source
// Networks and the reviewed target plan. It deliberately does not persist a
// second copy of fabric or mapping identity in the parent transition.
type NamespaceCutoverStateReader struct {
	Reader client.Reader
}

func (r NamespaceCutoverStateReader) Read(ctx context.Context, batch *api.NamespaceNetworkTransition) (NamespaceCutoverState, error) {
	if r.Reader == nil || batch == nil || batch.Status == nil || batch.Status.EvaluationPreview == nil {
		return NamespaceCutoverState{}, fmt.Errorf("provider state requires a live reader and evaluated namespace batch")
	}
	preview := batch.Status.EvaluationPreview
	if preview.Generation != batch.Generation || preview.ReviewRevision == 0 || preview.ReviewRequired {
		return NamespaceCutoverState{}, nil
	}
	planCondition := meta.FindStatusCondition(batch.Status.Conditions, "NamespaceTargetPlanReady")
	preparationCondition := meta.FindStatusCondition(batch.Status.Conditions, ConditionNamespacePreparationReady)
	prepared := planCondition != nil && planCondition.Status == metav1.ConditionTrue && planCondition.ObservedGeneration == batch.Generation &&
		preparationCondition != nil && preparationCondition.Status == metav1.ConditionTrue && preparationCondition.ObservedGeneration == batch.Generation

	type targetSet struct {
		vpc     string
		subnets map[string]NamespaceSharedSubnet
	}
	targets := make(map[string]*targetSet, len(batch.Spec.Namespaces))
	for _, namespace := range batch.Spec.Namespaces {
		targets[namespace] = &targetSet{subnets: make(map[string]NamespaceSharedSubnet)}
	}
	for _, network := range preview.Networks {
		vpc := targetResource(network, "VPC")
		subnet := targetResource(network, "Subnet")
		if vpc == nil || subnet == nil || vpc.Path == "" || subnet.Path == "" || vpc.Decision == "Pending" || subnet.Decision == "Pending" {
			return NamespaceCutoverState{}, nil
		}
		for _, namespace := range network.Namespaces {
			set := targets[namespace]
			if set == nil {
				continue
			}
			if set.vpc != "" && set.vpc != vpc.Path {
				return NamespaceCutoverState{}, fmt.Errorf("namespace %q has target VPCs from different reviewed plans", namespace)
			}
			set.vpc = vpc.Path
			sourceNetworkName, err := retainedNetworkNameForVDN(ctx, r.Reader, namespace, network.VDNName)
			if err != nil {
				return NamespaceCutoverState{}, err
			}
			entry := NamespaceSharedSubnet{Path: subnet.Path, Name: sourceNetworkName}
			if previous, exists := set.subnets[entry.Path]; exists && previous.Name != entry.Name {
				return NamespaceCutoverState{}, fmt.Errorf("namespace %q maps one target Subnet to conflicting names", namespace)
			}
			set.subnets[entry.Path] = entry
		}
	}

	for namespace, set := range targets {
		if set.vpc == "" || len(set.subnets) == 0 {
			return NamespaceCutoverState{}, nil
		}
		var networks netop.NetworkList
		if err := r.Reader.List(ctx, &networks, client.InNamespace(namespace)); err != nil {
			return NamespaceCutoverState{}, fmt.Errorf("listing retained source Networks in %q: %w", namespace, err)
		}
		defaultVDN := ""
		seen := make(map[string]bool)
		for i := range networks.Items {
			network := &networks.Items[i]
			if network.Spec.Type != netop.NetworkTypeVDS {
				continue
			}
			vdn := network.Spec.ProviderRef.Name
			if vdn == "" || seen[vdn] {
				return NamespaceCutoverState{}, fmt.Errorf("namespace %q has invalid or duplicate retained VDS Networks", namespace)
			}
			seen[vdn] = true
			if network.Labels[defaultNetworkLabel] == "true" {
				if defaultVDN != "" {
					return NamespaceCutoverState{}, fmt.Errorf("namespace %q has multiple default retained VDS Networks", namespace)
				}
				defaultVDN = vdn
			}
		}
		for vdn := range seen {
			sourcePreview := namespaceNetworkPreview(preview.Networks, vdn)
			if sourcePreview == nil {
				return NamespaceCutoverState{}, fmt.Errorf("namespace %q retained source VDN %q is absent from the reviewed plan", namespace, vdn)
			}
			subnet := targetResource(*sourcePreview, "Subnet")
			if subnet == nil || subnet.Path == "" {
				return NamespaceCutoverState{}, nil
			}
			if _, found := set.subnets[subnet.Path]; !found {
				return NamespaceCutoverState{}, fmt.Errorf("namespace %q retained source VDN %q is not mapped to its reviewed target Subnet", namespace, vdn)
			}
		}
		if defaultVDN == "" {
			return NamespaceCutoverState{}, fmt.Errorf("namespace %q has no retained default VDS Network", namespace)
		}
		defaultPreview := namespaceNetworkPreview(preview.Networks, defaultVDN)
		if defaultPreview == nil {
			return NamespaceCutoverState{}, fmt.Errorf("namespace %q default source VDN %q is absent from the reviewed plan", namespace, defaultVDN)
		}
		defaultSubnet := targetResource(*defaultPreview, "Subnet")
		if defaultSubnet == nil || defaultSubnet.Path == "" {
			return NamespaceCutoverState{}, nil
		}
		entry, exists := set.subnets[defaultSubnet.Path]
		if !exists {
			return NamespaceCutoverState{}, fmt.Errorf("namespace %q default source VDN has no target shared Subnet", namespace)
		}
		entry.PodDefault = true
		entry.VMDefault = true
		set.subnets[entry.Path] = entry
	}

	state := NamespaceCutoverState{Prepared: prepared, Targets: make(map[string]NamespaceVPCTarget, len(targets)), Frontend: reservation.VIPFrontend{VPCPath: ""}}
	for namespace, set := range targets {
		entries := make([]NamespaceSharedSubnet, 0, len(set.subnets))
		for _, subnet := range set.subnets {
			entries = append(entries, subnet)
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
		state.Targets[namespace] = NamespaceVPCTarget{VPC: set.vpc, SharedSubnets: entries}
	}
	return state, nil
}

func retainedNetworkNameForVDN(ctx context.Context, reader client.Reader, namespace, vdn string) (string, error) {
	var networks netop.NetworkList
	if err := reader.List(ctx, &networks, client.InNamespace(namespace)); err != nil {
		return "", fmt.Errorf("listing retained source Networks in %q: %w", namespace, err)
	}
	name := ""
	for i := range networks.Items {
		network := &networks.Items[i]
		if network.Spec.Type != netop.NetworkTypeVDS || network.Spec.ProviderRef.Name != vdn {
			continue
		}
		if network.Name == "" || network.UID == "" || !network.DeletionTimestamp.IsZero() || name != "" {
			return "", fmt.Errorf("namespace %q has invalid or ambiguous retained Network for VDN %q", namespace, vdn)
		}
		name = network.Name
	}
	if name == "" {
		return "", fmt.Errorf("namespace %q has no retained Network for VDN %q", namespace, vdn)
	}
	return name, nil
}
