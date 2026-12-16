/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package storage

import (
	"context"
	"fmt"
	"strings"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"

	easv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1"
	controllercommon "github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	nsxcommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

// SubnetIPPoolsStorage implements REST operations for SubnetIPPools.

type SubnetIPPoolsStorage struct {
	nsxClient *nsx.Client
	k8sClient k8sclient.Client
}

// NewSubnetIPPoolsStorage creates a new storage instance.
func NewSubnetIPPoolsStorage(nsxClient *nsx.Client, k8sClient k8sclient.Client) *SubnetIPPoolsStorage {
	return &SubnetIPPoolsStorage{
		nsxClient: nsxClient,
		k8sClient: k8sClient,
	}
}

// List retrieves the IP pools for the namespaced Subnet CR identified by name.
// The NSX subnet must match both the CR UID and its namespace ownership tag.
func (s *SubnetIPPoolsStorage) List(ctx context.Context, namespace, name string) (*easv1alpha1.SubnetIPPoolList, error) {
	subnet, info, err := resolveSubnet(ctx, s.k8sClient, s.nsxClient, namespace, name, "subnetippools")
	if err != nil {
		return nil, err
	}
	if subnet.SubnetDhcpConfig != nil && subnet.SubnetDhcpConfig.Mode != nil && *subnet.SubnetDhcpConfig.Mode == "DHCP_SERVER" && !util.NSXSubnetStaticIPAllocationEnabled(&subnet) {
		return &easv1alpha1.SubnetIPPoolList{Items: []easv1alpha1.SubnetIPPool{}}, nil
	}
	return s.fetchIPPools(ctx, namespace, *subnet.Id, name, info)
}

// fetchIPPools calls NSX for the IP pools of a specific NSX subnet and returns the result
// with each pool named <subnet-cr-name>:<pool-id>.
func (s *SubnetIPPoolsStorage) fetchIPPools(ctx context.Context, namespace, nsxSubnetID, name string, info nsxcommon.VPCResourceInfo) (*easv1alpha1.SubnetIPPoolList, error) {
	log := logger.Log
	var nsxPools model.IpAddressPoolListResult
	var cursor *string
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := s.nsxClient.IPPoolClient.List(info.OrgID, info.ProjectID, info.VPCID, nsxSubnetID,
			cursor, nil, nil, nil, nil, nil, nil)
		if err != nil {
			return nil, HandleEASError(err, "subnetippools", name, fmt.Errorf("failed to get subnet IP pools from NSX: %w", err))
		}
		nsxPools.Results = append(nsxPools.Results, page.Results...)
		if page.Cursor == nil || *page.Cursor == "" {
			break
		}
		if seen[*page.Cursor] {
			return nil, fmt.Errorf("repeated subnet IP pool list cursor")
		}
		seen[*page.Cursor] = true
		cursor = page.Cursor
	}
	log.Debug("Got subnet IP pools", "subnetID", nsxSubnetID, "name", name, "poolCount", len(nsxPools.Results))

	result := &easv1alpha1.SubnetIPPoolList{
		TypeMeta: metav1.TypeMeta{
			APIVersion: easv1alpha1.GroupVersion.String(),
			Kind:       "SubnetIPPoolList",
		},
		Items: make([]easv1alpha1.SubnetIPPool, 0, len(nsxPools.Results)),
	}

	for _, pool := range nsxPools.Results {
		item := easv1alpha1.SubnetIPPool{
			TypeMeta: metav1.TypeMeta{
				APIVersion: easv1alpha1.GroupVersion.String(),
				Kind:       "SubnetIPPool",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      name + ":" + DerefString(pool.Id),
				Namespace: namespace,
			},
		}

		if pool.Id == nil || *pool.Id == "" {
			return nil, fmt.Errorf("subnet IP pool has no ID")
		}
		item.SubnetName = name
		if ipType := DerefString(pool.IpAddressType); ipType != "" {
			item.IPAddressType = easv1alpha1.IPAddressType(controllercommon.ConvertNSXIPAddressTypeToCR(ipType))
		} else {
			switch *pool.Id {
			case "static-ipv4-default":
				item.IPAddressType = easv1alpha1.IPv4
			case "static-ipv6-default":
				item.IPAddressType = easv1alpha1.IPv6
			}
		}

		if pool.PoolUsage != nil {
			pu := pool.PoolUsage
			ipv4 := item.IPAddressType == easv1alpha1.IPv4
			item.PoolUsage = &easv1alpha1.IPPoolUsage{
				TotalIPsCount:          nsxcommon.IPPoolCount(pu.TotalIpsCount, pu.TotalIps, ipv4),                   //nolint:staticcheck // Legacy IPv4 fallback.
				AvailableIPsCount:      nsxcommon.IPPoolCount(pu.AvailableIpsCount, pu.AvailableIps, ipv4),           //nolint:staticcheck // Legacy IPv4 fallback.
				AllocatedIPsCount:      nsxcommon.IPPoolCount(pu.AllocatedIpsCount, pu.AllocatedIpAllocations, ipv4), //nolint:staticcheck // Legacy IPv4 fallback.
				RequestedIPAllocations: DerefInt64(pu.RequestedIpAllocations),
				ReservedIPs:            DerefString(pu.ReservedIps),
			}
		}
		result.Items = append(result.Items, item)
	}

	return result, nil
}

// Get resolves a single pool by its composite name.
func (s *SubnetIPPoolsStorage) Get(ctx context.Context, namespace, name string) (*easv1alpha1.SubnetIPPool, error) {
	subnetName, _, err := parsePoolName(name)
	if err != nil {
		return nil, err
	}
	pools, err := s.List(ctx, namespace, subnetName)
	if err != nil {
		return nil, err
	}
	for i := range pools.Items {
		if pools.Items[i].Name == name {
			return &pools.Items[i], nil
		}
	}
	return nil, k8serrors.NewNotFound(schema.GroupResource{Group: easv1alpha1.GroupVersion.Group, Resource: "subnetippools"}, name)
}

func parsePoolName(name string) (string, string, error) {
	parts := strings.Split(name, ":")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || strings.ContainsAny(parts[1], "/\\%?#") || parts[1] == "." || parts[1] == ".." {
		return "", "", k8serrors.NewBadRequest("pool name must be <subnet-cr-name>:<pool-name>")
	}
	return parts[0], parts[1], nil
}

// parseSubnetVPCName parses the spec.vpcName field of a Subnet CR.
//
// The operator sets spec.vpcName via GetVPCFullID:
//   - Non-default NSX project: "projectID:vpcID"
//   - Default NSX project:     ":vpcID"  (empty project prefix)
//   - Infra-scoped (no project): "vpcID" (no colon)
//
// orgID always defaults to "default".
// An empty project prefix (":vpcID") means the NSX default project,
// whose path segment is "default".
func parseSubnetVPCName(vpcName string) (orgID, projectID, vpcID string) {
	orgID = "default"
	if idx := strings.IndexByte(vpcName, ':'); idx >= 0 {
		projectID = vpcName[:idx]
		if projectID == "" {
			projectID = "default" // empty prefix = NSX default project
		}
		vpcID = vpcName[idx+1:]
	} else {
		vpcID = vpcName
	}
	return
}
