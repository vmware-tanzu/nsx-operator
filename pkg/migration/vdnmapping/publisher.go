// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"regexp"
	"slices"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const sourceKind = "VSphereDistributedNetwork"

var (
	subnetPathPattern = regexp.MustCompile(`^/orgs/default/projects/[^/[:space:]?#:]+/vpcs/[^/[:space:]?#:]+/subnets/[^/[:space:]?#:]+$`)
	dvpgIDPattern     = regexp.MustCompile(`^[^/[:space:]:]{1,128}$`)
	portSettingID     = regexp.MustCompile(`^[^/[:space:]?#]+$`)
)

// Mapping is the result of converting or reusing the backing DVPGs of one VDN.
// PortSettings maps plain DVPG managed-object IDs to realized NSX policy paths.
type Mapping struct {
	SourceName   string
	SourceUID    types.UID
	SubnetPath   string
	PortSettings map[string]string
}

// Publisher reconciles staging shares and writes links through the Kubernetes
// API. Reader should be the manager's direct API reader.
type Publisher struct {
	Reader client.Reader
	Writer client.Writer
}

// +kubebuilder:rbac:groups=netoperator.vmware.com,resources=vdnsubnetlinks,verbs=get;list;create

// Reconcile shares the target Subnet with staging and publishes its VDN link.
// A nil link and nil error mean the staging share is still pending. Net Operator
// publishes link readiness independently after the link has been created.
func (p Publisher) Reconcile(ctx context.Context, mapping Mapping) (*netop.VDNSubnetLink, error) {
	if p.Reader == nil || p.Writer == nil {
		return nil, fmt.Errorf("VDN mapping publisher requires a reader and writer")
	}
	desired, err := newLink(mapping)
	if err != nil {
		return nil, err
	}
	if err := p.checkSource(ctx, mapping); err != nil {
		return nil, err
	}
	if _, err := p.findLink(ctx, mapping); err != nil {
		return nil, err
	}
	if err := p.ensureShare(ctx, mapping.SubnetPath); err != nil {
		return nil, err
	}
	ready, err := p.stagingSubnetReady(ctx, mapping.SubnetPath)
	if err != nil || !ready {
		return nil, err
	}
	if err := p.checkSource(ctx, mapping); err != nil {
		return nil, err
	}
	// The share can become ready after another reconcile publishes a link.
	if existing, err := p.findLink(ctx, mapping); err != nil || existing != nil {
		return existing, err
	}
	if err := p.Writer.Create(ctx, desired); err == nil {
		return desired, nil
	} else if !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("creating VDNSubnetLink for %s: %w", mapping.SourceName, err)
	}
	// The name may belong to a concurrent reconcile or an unrelated link.
	return p.findLink(ctx, mapping)
}

func newLink(mapping Mapping) (*netop.VDNSubnetLink, error) {
	if mapping.SourceName == "" || mapping.SourceUID == "" {
		return nil, fmt.Errorf("source VDN name and UID are required")
	}
	if !subnetPathPattern.MatchString(mapping.SubnetPath) || len(mapping.SubnetPath) > 1024 {
		return nil, fmt.Errorf("invalid Subnet path %q", mapping.SubnetPath)
	}
	if len(mapping.PortSettings) == 0 || len(mapping.PortSettings) > 64 {
		return nil, fmt.Errorf("VDN %s requires 1 to 64 DVPG mappings", mapping.SourceName)
	}
	mappings := make([]netop.VDNSubnetLinkDVPGMapping, 0, len(mapping.PortSettings))
	paths := make(map[string]string, len(mapping.PortSettings))
	for _, id := range slices.Sorted(maps.Keys(mapping.PortSettings)) {
		path := mapping.PortSettings[id]
		if !dvpgIDPattern.MatchString(id) || !isPortSettingChild(path, mapping.SubnetPath) {
			return nil, fmt.Errorf("invalid DVPG mapping %q to %q for VDN %s", id, path, mapping.SourceName)
		}
		if previous, ok := paths[path]; ok {
			return nil, fmt.Errorf("DVPGs %q and %q share PortSetting %q", previous, id, path)
		}
		paths[path] = id
		mappings = append(mappings, netop.VDNSubnetLinkDVPGMapping{PortGroupID: id, PortSettingPath: path})
	}
	link := linkForSource(mapping)
	link.Spec = netop.VDNSubnetLinkSpec{SourceVDN: netop.VSphereDistributedNetworkRef{Name: mapping.SourceName}, SubnetPath: mapping.SubnetPath, DVPGMappings: mappings}
	return link, nil
}

func linkForSource(mapping Mapping) *netop.VDNSubnetLink {
	link := &netop.VDNSubnetLink{}
	link.SetName(fmt.Sprintf("vdn-subnet-link-%x", sha256.Sum256([]byte(mapping.SourceUID))))
	link.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: netop.SchemeGroupVersion.String(), Kind: sourceKind, Name: mapping.SourceName, UID: mapping.SourceUID,
	}})
	return link
}

func (p Publisher) checkSource(ctx context.Context, mapping Mapping) error {
	// Read the source VDN independently to verify its live backing set.
	var source netop.VSphereDistributedNetwork
	if err := p.Reader.Get(ctx, client.ObjectKey{Name: mapping.SourceName}, &source); err != nil {
		return fmt.Errorf("reading source VDN %s: %w", mapping.SourceName, err)
	}
	if source.GetUID() != mapping.SourceUID || !source.GetDeletionTimestamp().IsZero() {
		return fmt.Errorf("source VDN %s was replaced or is being deleted", mapping.SourceName)
	}
	ids := source.Spec.EffectivePortGroupIDs()
	if len(source.Spec.PortGroupIDs) == 0 && source.Spec.PortGroupID == "" {
		return fmt.Errorf("source VDN %s has no valid DVPG identity", mapping.SourceName)
	}
	if len(ids) != len(mapping.PortSettings) {
		return fmt.Errorf("VDN %s requires mappings for all %d backing DVPGs", mapping.SourceName, len(ids))
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			return fmt.Errorf("source VDN %s has an empty or duplicate DVPG identity", mapping.SourceName)
		}
		seen[id] = true
		if _, ok := mapping.PortSettings[id]; !ok {
			return fmt.Errorf("mapping for VDN %s omits its current DVPG %q", mapping.SourceName, id)
		}
	}
	return nil
}

func (p Publisher) findLink(ctx context.Context, mapping Mapping) (*netop.VDNSubnetLink, error) {
	desired := linkForSource(mapping)
	var links netop.VDNSubnetLinkList
	// Custom-resource fields are not selectable by default on the API server.
	// List broadly and verify source ownership from the returned objects.
	if err := p.Reader.List(ctx, &links); err != nil {
		return nil, fmt.Errorf("listing VDNSubnetLinks for %s: %w", mapping.SourceName, err)
	}
	owner := desired.GetOwnerReferences()[0]
	var current *netop.VDNSubnetLink
	terminating := false
	for i := range links.Items {
		link := &links.Items[i]
		owned := hasOwner(link, owner)
		if !owned && link.GetName() != desired.GetName() {
			continue
		}
		if !owned || current != nil || terminating || !matchesMappingContents(link, mapping) {
			return nil, fmt.Errorf("VDNSubnetLink %s conflicts with the mapping for VDN %s", link.GetName(), mapping.SourceName)
		}
		if !link.GetDeletionTimestamp().IsZero() {
			// Wait for deletion to finish. Create will report AlreadyExists until
			// the terminating object disappears, after which a retry can publish.
			terminating = true
			continue
		}
		current = link
	}
	if terminating {
		return nil, nil
	}
	if current != nil {
		return current, nil
	}
	// A name collision can be outside the source-name selector.
	var other netop.VDNSubnetLink
	if err := p.Reader.Get(ctx, client.ObjectKeyFromObject(desired), &other); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("reading VDNSubnetLink %s: %w", desired.GetName(), err)
	}
	if !hasOwner(&other, owner) || !matchesMapping(&other, mapping) {
		return nil, fmt.Errorf("VDNSubnetLink %s conflicts with the mapping for VDN %s", other.GetName(), mapping.SourceName)
	}
	return &other, nil
}

func hasOwner(link *netop.VDNSubnetLink, owner metav1.OwnerReference) bool {
	return slices.ContainsFunc(link.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
		return ref.APIVersion == owner.APIVersion && ref.Kind == owner.Kind && ref.Name == owner.Name && ref.UID == owner.UID
	})
}

func matchesMapping(link *netop.VDNSubnetLink, mapping Mapping) bool {
	return link.GetDeletionTimestamp().IsZero() && matchesMappingContents(link, mapping)
}

func matchesMappingContents(link *netop.VDNSubnetLink, mapping Mapping) bool {
	sourceName, path := link.Spec.SourceVDN.Name, link.Spec.SubnetPath
	if sourceName != mapping.SourceName || path != mapping.SubnetPath {
		return false
	}
	actual := mappedPortSettings(link)
	if len(actual) != len(mapping.PortSettings) {
		return false
	}
	for id, expected := range mapping.PortSettings {
		setting := actual[id]
		// An empty expected path checks the backing set before conversion.
		if !isPortSettingChild(setting, path) || (expected != "" && setting != expected) {
			return false
		}
	}
	return true
}

func mappedPortSettings(link *netop.VDNSubnetLink) map[string]string {
	if link == nil {
		return nil
	}
	actual := make(map[string]string, len(link.Spec.DVPGMappings))
	paths := make(map[string]bool, len(link.Spec.DVPGMappings))
	for _, entry := range link.Spec.DVPGMappings {
		id, setting := entry.PortGroupID, entry.PortSettingPath
		if _, duplicate := actual[id]; duplicate || paths[setting] {
			return nil
		}
		actual[id] = setting
		paths[setting] = true
	}
	return actual
}
