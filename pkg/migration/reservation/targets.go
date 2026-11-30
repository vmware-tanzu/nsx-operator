// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"fmt"
	"slices"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

const (
	sourceVDNKind     = "VSphereDistributedNetwork"
	linkListKind      = "VDNSubnetLinkList"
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
// Use the CRD's selectable field with a direct API reader. The pinned Net
// Operator API module predates VDNSubnetLink, so read the published CRD fields.
func readLinkTarget(ctx context.Context, reader client.Reader, source sourceVDN) (targetObservation, error) {
	var vdn netop.VSphereDistributedNetwork
	if err := reader.Get(ctx, types.NamespacedName{Name: source.name}, &vdn); err != nil {
		if apierrors.IsNotFound(err) {
			return targetObservation{reason: "SourceVDNChanged"}, nil
		}
		return targetObservation{}, fmt.Errorf("reading source VDN %s: %w", source.name, err)
	}
	if vdn.UID != source.uid || !vdn.DeletionTimestamp.IsZero() {
		return targetObservation{reason: "SourceVDNChanged"}, nil
	}

	var links unstructured.UnstructuredList
	links.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind(linkListKind))
	if err := reader.List(ctx, &links, client.MatchingFields{linkSourceVDNName: vdn.Name}); err != nil {
		return targetObservation{}, fmt.Errorf("listing VDNSubnetLinks for %s: %w", vdn.Name, err)
	}
	var current *unstructured.Unstructured
	for i := range links.Items {
		link := &links.Items[i]
		if !link.GetDeletionTimestamp().IsZero() {
			continue
		}
		if !slices.ContainsFunc(link.GetOwnerReferences(), func(owner metav1.OwnerReference) bool {
			return owner.APIVersion == netop.SchemeGroupVersion.String() && owner.Kind == sourceVDNKind &&
				owner.Name == vdn.Name && owner.UID == vdn.UID
		}) {
			continue
		}
		if current != nil {
			return targetObservation{reason: "VDNSubnetLinkAmbiguous"}, nil
		}
		current = link
	}
	if current == nil {
		return targetObservation{reason: "VDNSubnetLinkMissing"}, nil
	}
	status, _, err := unstructured.NestedMap(current.Object, "status")
	if err != nil {
		return targetObservation{}, fmt.Errorf("reading status of VDNSubnetLink %s: %w", current.GetName(), err)
	}
	var observed struct {
		Conditions []metav1.Condition `json:"conditions"`
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(status, &observed); err != nil {
		return targetObservation{}, fmt.Errorf("decoding status of VDNSubnetLink %s: %w", current.GetName(), err)
	}
	condition := meta.FindStatusCondition(observed.Conditions, "Ready")
	if current.GetGeneration() == 0 || condition == nil || condition.Status != metav1.ConditionTrue || condition.ObservedGeneration != current.GetGeneration() {
		return targetObservation{reason: "VDNSubnetLinkNotReady"}, nil
	}
	path, _, err := unstructured.NestedString(current.Object, "spec", "subnetPath")
	if err != nil || path == "" {
		return targetObservation{reason: "VDNSubnetLinkTargetUnresolved"}, nil
	}
	return targetObservation{path: path}, nil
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
