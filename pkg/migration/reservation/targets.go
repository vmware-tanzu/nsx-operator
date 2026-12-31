// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"fmt"
	"slices"
	"strings"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

const (
	sourceVDNKind     = "VSphereDistributedNetwork"
	linkSourceVDNName = "spec.sourceVDN.name"
)

type sourceVDN struct {
	name string
	uid  types.UID
}

type targetObservation struct {
	path   string
	reason string
}

// +kubebuilder:rbac:groups=netoperator.vmware.com,resources=vdnsubnetlinks,verbs=list

// readLinkTarget verifies the live VDN and the current generation of its link.
// Use the CRD's selectable field with a direct API reader.
type linkObservation struct {
	targetObservation
	dvpgs sets.Set[string]
}

func readLinkTarget(ctx context.Context, reader client.Reader, source sourceVDN) (linkObservation, error) {
	// Read the source VDN to verify its live identity and backing set.
	var vdn netop.VSphereDistributedNetwork
	if err := reader.Get(ctx, types.NamespacedName{Name: source.name}, &vdn); err != nil {
		if apierrors.IsNotFound(err) {
			return linkObservation{targetObservation: targetObservation{reason: "SourceVDNChanged"}}, nil
		}
		return linkObservation{}, fmt.Errorf("reading source VDN %s: %w", source.name, err)
	}
	if vdn.GetUID() != source.uid || vdn.GetDeletionTimestamp() != nil {
		return linkObservation{targetObservation: targetObservation{reason: "SourceVDNChanged"}}, nil
	}

	var links netop.VDNSubnetLinkList
	if err := reader.List(ctx, &links, client.MatchingFields{linkSourceVDNName: vdn.GetName()}); err != nil {
		return linkObservation{}, fmt.Errorf("listing VDNSubnetLinks for %s: %w", vdn.GetName(), err)
	}
	var current *netop.VDNSubnetLink
	for i := range links.Items {
		link := &links.Items[i]
		if !link.GetDeletionTimestamp().IsZero() {
			continue
		}
		if !slices.ContainsFunc(link.GetOwnerReferences(), func(owner metav1.OwnerReference) bool {
			return owner.APIVersion == netop.SchemeGroupVersion.String() && owner.Kind == sourceVDNKind &&
				owner.Name == vdn.GetName() && owner.UID == vdn.GetUID()
		}) {
			continue
		}
		if current != nil {
			return linkObservation{targetObservation: targetObservation{reason: "VDNSubnetLinkAmbiguous"}}, nil
		}
		current = link
	}
	if current == nil {
		return linkObservation{targetObservation: targetObservation{reason: "VDNSubnetLinkMissing"}}, nil
	}
	if current.Status == nil {
		return linkObservation{targetObservation: targetObservation{reason: "VDNSubnetLinkNotReady"}}, nil
	}
	condition := meta.FindStatusCondition(current.Status.Conditions, netop.VDNSubnetLinkReady)
	if current.Generation == 0 || condition == nil || condition.Status != metav1.ConditionTrue || condition.ObservedGeneration != current.Generation {
		return linkObservation{targetObservation: targetObservation{reason: "VDNSubnetLinkNotReady"}}, nil
	}
	path := current.Spec.SubnetPath
	if path == "" {
		return linkObservation{targetObservation: targetObservation{reason: "VDNSubnetLinkTargetUnresolved"}}, nil
	}
	dvpgs := checkLinkMappings(&vdn, current, path)
	if len(dvpgs) == 0 {
		return linkObservation{targetObservation: targetObservation{reason: "VDNSubnetLinkMappingsMismatch"}}, nil
	}
	return linkObservation{targetObservation: targetObservation{path: path}, dvpgs: dvpgs}, nil
}

// checkLinkMappings checks the complete live VDN backing set even if the link's
// generation is current. Updating the VDN does not change the link generation.
func checkLinkMappings(vdn *netop.VSphereDistributedNetwork, link *netop.VDNSubnetLink, path string) sets.Set[string] {
	ids := vdn.Spec.EffectivePortGroupIDs()
	expected := sets.New(ids...)
	entries := link.Spec.DVPGMappings
	if len(expected) != len(ids) || expected.Has("") || len(entries) != len(ids) {
		return nil
	}
	mapped := sets.New[string]()
	settings := sets.New[string]()
	for _, entry := range entries {
		id, setting := entry.PortGroupID, entry.PortSettingPath
		name, ok := strings.CutPrefix(setting, path+"/port-settings/")
		if !expected.Has(id) || mapped.Has(id) || !ok || name == "" || name == "default" ||
			strings.ContainsAny(name, "/ ?#\t\r\n") || settings.Has(setting) {
			return nil
		}
		mapped.Insert(id)
		settings.Insert(setting)
	}
	return mapped
}

// readStagingSubnet checks the Subnet named by the reservation in the staging
// namespace. This name can be a Kubernetes alias of the NSX Subnet.
func readStagingSubnet(ctx context.Context, reader client.Reader, name string) (targetObservation, error) {
	var subnet vpc.Subnet
	key := types.NamespacedName{Namespace: StagingNamespace, Name: name}
	if err := reader.Get(ctx, key, &subnet); err != nil {
		if apierrors.IsNotFound(err) {
			return targetObservation{reason: "StagingSubnetMissing"}, nil
		}
		return targetObservation{}, fmt.Errorf("reading staging Subnet %s: %w", key, err)
	}
	if !subnet.DeletionTimestamp.IsZero() || !subnet.Status.Shared || !ready(subnet.Status.Conditions) {
		return targetObservation{reason: "StagingSubnetNotReady"}, nil
	}
	path, err := nsx.GetSubnetPathFromAssociatedResource(subnet.Annotations[nsx.AnnotationAssociatedResource])
	if err != nil {
		return targetObservation{reason: "StagingSubnetBackingUnresolved"}, nil
	}
	return targetObservation{path: path}, nil
}
