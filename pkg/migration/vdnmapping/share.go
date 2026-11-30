// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

const StagingNamespace = "vmware-system-net-staging"

// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list
// +kubebuilder:rbac:groups=crd.nsx.vmware.com,resources=vpcnetworkconfigurations,verbs=get;patch

func (p Publisher) ensureShare(ctx context.Context, path string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var ns corev1.Namespace
		if err := p.Reader.Get(ctx, client.ObjectKey{Name: StagingNamespace}, &ns); err != nil {
			return fmt.Errorf("reading staging Namespace: %w", err)
		}
		name := ns.Annotations[nsx.AnnotationVPCNetworkConfig]
		if name == "" || !ns.DeletionTimestamp.IsZero() {
			return fmt.Errorf("staging Namespace requires a live, explicitly configured VPCNetworkConfiguration")
		}
		var cfg vpc.VPCNetworkConfiguration
		if err := p.Reader.Get(ctx, client.ObjectKey{Name: name}, &cfg); err != nil {
			return fmt.Errorf("reading staging VPCNetworkConfiguration %s: %w", name, err)
		}
		if nsx.IsDefaultNetworkConfigCR(&cfg) || !cfg.DeletionTimestamp.IsZero() {
			return fmt.Errorf("staging VPCNetworkConfiguration %s is default or being deleted", name)
		}
		// NSX Operator reconciles a share into every namespace that references
		// this config. A non-default config can still be shared by tenants.
		var namespaces corev1.NamespaceList
		if err := p.Reader.List(ctx, &namespaces); err != nil {
			return fmt.Errorf("checking consumers of staging VPCNetworkConfiguration %s: %w", name, err)
		}
		boundToStaging := false
		for _, candidate := range namespaces.Items {
			if candidate.Annotations[nsx.AnnotationVPCNetworkConfig] != name {
				continue
			}
			if candidate.Name != StagingNamespace {
				return fmt.Errorf("staging VPCNetworkConfiguration %s is also used by namespace %s", name, candidate.Name)
			}
			boundToStaging = candidate.UID == ns.UID && candidate.DeletionTimestamp.IsZero()
		}
		if !boundToStaging {
			return fmt.Errorf("staging namespace binding changed while checking VPCNetworkConfiguration %s", name)
		}
		if slices.ContainsFunc(cfg.Spec.Subnets, func(subnet vpc.SharedSubnet) bool { return subnet.Path == path }) {
			return nil
		}
		before := cfg.DeepCopy()
		cfg.Spec.Subnets = append(cfg.Spec.Subnets, vpc.SharedSubnet{Path: path})
		return p.Writer.Patch(ctx, &cfg, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}

func (p Publisher) stagingSubnetReady(ctx context.Context, path string) (bool, error) {
	associated, err := nsx.ConvertSubnetPathToAssociatedResource(path)
	if err != nil {
		return false, err
	}
	var subnets vpc.SubnetList
	if err := p.Reader.List(ctx, &subnets, client.InNamespace(StagingNamespace)); err != nil {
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
