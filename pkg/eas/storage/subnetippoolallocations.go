/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package storage

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"

	easv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
)

// SubnetIPPoolAllocationsStorage resolves a Subnet CR and lists allocations in its NSX pools.
type SubnetIPPoolAllocationsStorage struct {
	nsxClient *nsx.Client
	k8sClient k8sclient.Client
}

func NewSubnetIPPoolAllocationsStorage(nsxClient *nsx.Client, k8sClient k8sclient.Client) *SubnetIPPoolAllocationsStorage {
	return &SubnetIPPoolAllocationsStorage{nsxClient: nsxClient, k8sClient: k8sClient}
}
func (s *SubnetIPPoolAllocationsStorage) Get(ctx context.Context, namespace, name string) (*easv1alpha1.SubnetIPPoolAllocations, error) {
	const resource = "subnetippools"
	subnetName, poolName, err := parsePoolName(name)
	if err != nil {
		return nil, err
	}
	subnet, info, err := resolveSubnet(ctx, s.k8sClient, s.nsxClient, namespace, subnetName, resource)
	if err != nil {
		return nil, err
	}
	_, err = s.nsxClient.IPPoolClient.Get(info.OrgID, info.ProjectID, info.VPCID, *subnet.Id, poolName)
	if err != nil {
		return nil, HandleEASError(err, resource, name, fmt.Errorf("get IP pool: %w", err))
	}
	out := &easv1alpha1.SubnetIPPoolAllocations{TypeMeta: metav1.TypeMeta{APIVersion: easv1alpha1.GroupVersion.String(), Kind: "SubnetIPPoolAllocations"}, ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	var cursor *string
	seen := make(map[string]bool)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := s.nsxClient.IPAllocationClient.List(info.OrgID, info.ProjectID, info.VPCID, *subnet.Id, poolName, cursor, nil, nil, nil, nil, nil, nil)
		if err != nil {
			return nil, HandleEASError(err, resource, name, fmt.Errorf("list pool allocations: %w", err))
		}
		for _, allocation := range page.Results {
			if allocation.Id == nil || *allocation.Id == "" {
				return nil, fmt.Errorf("allocation has no ID")
			}
			out.IPAddressAllocations = append(out.IPAddressAllocations, easv1alpha1.IPAddressAllocationEntry{Name: *allocation.Id, AllocationIP: DerefString(allocation.AllocationIp)})
		}
		if page.Cursor == nil || *page.Cursor == "" {
			break
		}
		if seen[*page.Cursor] {
			return nil, fmt.Errorf("repeated allocation list cursor")
		}
		seen[*page.Cursor] = true
		cursor = page.Cursor
	}
	return out, nil
}
