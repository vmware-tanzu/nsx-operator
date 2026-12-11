// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

const StagingNamespace = "vmware-system-net-staging"

// The SupervisorNamespace API caps vpcNetworkConfig.sharedSubnets at 32.
const maxStagingShares = 32

var (
	supervisorNamespaceGVK = schema.GroupVersionKind{Group: "iaas.vmware.com", Version: "v1alpha2", Kind: "SupervisorNamespace"}
)

func stagingVPCConfig(ns *unstructured.Unstructured) []string {
	if ns.GroupVersionKind().Version == "v1alpha1" {
		return []string{"spec", "vpcNetworkConfig"}
	}
	return []string{"spec", "networking", "vpcNetworkConfig"}
}

// +kubebuilder:rbac:groups=iaas.vmware.com,resources=supervisornamespaces,resourceNames=vmware-system-net-staging,verbs=get;patch

// ensureShare writes the desired share to the staging SupervisorNamespace.
// Namespace Operator and Net Operator propagate it to VPCNetworkConfiguration.
func (p Publisher) ensureShare(ctx context.Context, path string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		ns, cfg, err := p.stagingShare(ctx, path)
		if err != nil || cfg == nil {
			return err
		}
		before := ns.DeepCopy()
		if err := unstructured.SetNestedMap(ns.Object, cfg, stagingVPCConfig(ns)...); err != nil {
			return fmt.Errorf("updating staging SupervisorNamespace sharedSubnets: %w", err)
		}
		return p.Writer.Patch(ctx, ns, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}

// stagingShare checks whether staging can accept a share before NSX conversion.
// A nil configuration means the path is already present.
func (p Publisher) stagingShare(ctx context.Context, paths ...string) (*unstructured.Unstructured, map[string]any, error) {
	ns := &unstructured.Unstructured{}
	ns.SetGroupVersionKind(supervisorNamespaceGVK)
	err := p.Reader.Get(ctx, client.ObjectKey{Name: StagingNamespace}, ns)
	if meta.IsNoMatchError(err) {
		ns = &unstructured.Unstructured{}
		ns.SetGroupVersionKind(schema.GroupVersionKind{Group: "iaas.vmware.com", Version: "v1alpha1", Kind: "SupervisorNamespace"})
		err = p.Reader.Get(ctx, client.ObjectKey{Name: StagingNamespace}, ns)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("reading staging SupervisorNamespace: %w", err)
	}
	if !ns.GetDeletionTimestamp().IsZero() {
		return nil, nil, fmt.Errorf("staging SupervisorNamespace %s is being deleted", ns.GetName())
	}
	configPath := stagingVPCConfig(ns)
	cfg, found, err := unstructured.NestedMap(ns.Object, configPath...)
	if err != nil {
		return nil, nil, fmt.Errorf("reading staging SupervisorNamespace VPC configuration: %w", err)
	}
	if !found || cfg == nil {
		return nil, nil, fmt.Errorf("staging SupervisorNamespace %s requires an existing %s", ns.GetName(), strings.Join(configPath, "."))
	}
	shares, _, err := unstructured.NestedSlice(cfg, "sharedSubnets")
	if err != nil {
		return nil, nil, fmt.Errorf("reading staging SupervisorNamespace sharedSubnets: %w", err)
	}
	present := make(map[string]bool, len(shares))
	for _, share := range shares {
		entry, ok := share.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("staging SupervisorNamespace has an invalid sharedSubnet entry")
		}
		if path, ok := entry["path"].(string); ok {
			present[path] = true
		}
	}
	before := len(shares)
	for _, path := range paths {
		if present[path] {
			continue
		}
		if len(shares) >= maxStagingShares {
			return nil, nil, fmt.Errorf("staging SupervisorNamespace is at the sharedSubnets limit of %d", maxStagingShares)
		}
		shares = append(shares, map[string]any{"path": path})
		present[path] = true
	}
	if len(shares) == before {
		return ns, nil, nil
	}
	cfg["sharedSubnets"] = shares
	return ns, cfg, nil
}

func (p Publisher) stagingSubnetReady(ctx context.Context, path string) (bool, error) {
	associated, err := nsx.ConvertSubnetPathToAssociatedResource(path)
	if err != nil {
		return false, err
	}
	var subnets vpc.SubnetList
	if err := p.Reader.List(ctx, &subnets, client.InNamespace(StagingNamespace)); err != nil {
		if apierrors.IsForbidden(err) {
			return false, fmt.Errorf("grant the migration ServiceAccount staging inventory access using build/yaml/migration/rbac-staging: %w", err)
		}
		return false, fmt.Errorf("listing staging Subnets: %w", err)
	}
	var match *vpc.Subnet
	for i := range subnets.Items {
		subnet := &subnets.Items[i]
		if subnet.Annotations[nsx.AnnotationAssociatedResource] != associated || !subnet.DeletionTimestamp.IsZero() {
			continue
		}
		if match != nil {
			return false, fmt.Errorf("staging Subnets %s and %s share backing %s", match.Name, subnet.Name, path)
		}
		match = subnet
	}
	return match != nil && match.Status.Shared && slices.ContainsFunc(match.Status.Conditions, func(c vpc.Condition) bool {
		return c.Type == vpc.Ready && c.Status == corev1.ConditionTrue
	}), nil
}
