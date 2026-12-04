// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	common "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

// VIPFrontend identifies the shared LB VPC and its configured IPBlock name.
// Both values come from the verified fabric configuration.
type VIPFrontend struct {
	VPCPath string
	IPBlock string
}

// +kubebuilder:rbac:groups=crd.nsx.vmware.com,resources=vpcnetworkconfigurations,verbs=get

// verifyStagingFrontend checks the effective LB VPC before accepting staged VIPs.
func verifyStagingFrontend(ctx context.Context, reader client.Reader, frontend VIPFrontend) error {
	var ns corev1.Namespace
	if err := reader.Get(ctx, client.ObjectKey{Name: StagingNamespace}, &ns); err != nil {
		return fmt.Errorf("reading staging Namespace: %w", err)
	}
	name := ns.Annotations[common.AnnotationVPCNetworkConfig]
	if name == "" || !ns.DeletionTimestamp.IsZero() {
		return fmt.Errorf("staging Namespace requires an explicit VPC network configuration")
	}
	var config vpc.VPCNetworkConfiguration
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, &config); err != nil {
		return fmt.Errorf("reading staging VPCNetworkConfiguration %s: %w", name, err)
	}
	if frontend.VPCPath == "" || config.Spec.LoadBalancerVPC != frontend.VPCPath || !config.DeletionTimestamp.IsZero() {
		return fmt.Errorf("staging VPCNetworkConfiguration %s has an unexpected loadBalancerVPC", name)
	}
	return nil
}

type VIPAllocationReader interface {
	ListVIPAllocations(context.Context, string) ([]model.VpcIpAddressAllocation, error)
}

// NSXVIPAllocationReader reads the current NSX inventory in the expected VPC.
// It uses the migration process's service to acquire a client on demand.
type NSXVIPAllocationReader struct {
	Client func() (*nsx.Client, error)
}

func (r NSXVIPAllocationReader) ListVIPAllocations(ctx context.Context, vpcPath string) ([]model.VpcIpAddressAllocation, error) {
	info, err := common.ParseVPCResourcePath(vpcPath)
	if err != nil || info.GetVPCPath() != vpcPath || strings.ContainsAny(vpcPath, " \t\r\n?#") {
		return nil, fmt.Errorf("invalid shared LB VPC path %q", vpcPath)
	}
	if r.Client == nil {
		return nil, fmt.Errorf("NSX VIP allocation client is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c, err := r.Client()
	if err != nil {
		return nil, err
	}
	if c == nil || c.IPAddressAllocationClient == nil {
		return nil, fmt.Errorf("NSX VIP allocation client is unavailable")
	}
	var results []model.VpcIpAddressAllocation
	var cursor *string
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := c.IPAddressAllocationClient.List(info.OrgID, info.ProjectID, info.VPCID, cursor, nil, ptr.To(false), nil, nil, nil, nil)
		if err != nil {
			return nil, err
		}
		results = append(results, page.Results...)
		if ptr.Deref(page.Cursor, "") == "" {
			return results, nil
		}
		if seen[*page.Cursor] || len(seen) >= 1000 {
			return nil, fmt.Errorf("invalid pagination for NSX VIP allocations in %s", vpcPath)
		}
		seen[*page.Cursor] = true
		cursor = page.Cursor
	}
}

func indexVIPAllocations(allocations []model.VpcIpAddressAllocation) map[types.UID][]model.VpcIpAddressAllocation {
	byOwner := map[types.UID][]model.VpcIpAddressAllocation{}
	for _, allocation := range allocations {
		uid := types.UID(nsxutil.FindTag(allocation.Tags, common.TagScopeIPAddressAllocationCRUID))
		if uid != "" && !ptr.Deref(allocation.MarkedForDelete, false) {
			byOwner[uid] = append(byOwner[uid], allocation)
		}
	}
	return byOwner
}

func vipBackingMatches(allocations []model.VpcIpAddressAllocation, vip VIP) bool {
	if len(allocations) != 1 {
		return false
	}
	actual := &allocations[0]
	prefix := vip.Frontend.VPCPath + "/ip-address-allocations/"
	id, match := strings.CutPrefix(ptr.Deref(actual.Path, ""), prefix)
	project, blockID, qualified := strings.Cut(vip.Frontend.IPBlock, ":")
	if !qualified || blockID == "" || strings.ContainsAny(project+blockID, ":/") {
		return false
	}
	blockPath := "/infra/ip-blocks/" + blockID
	if project != "" {
		info, err := common.ParseVPCResourcePath(vip.Frontend.VPCPath)
		if err != nil {
			return false
		}
		blockPath = "/orgs/" + info.OrgID + "/projects/" + project + blockPath
	}
	return match && id != "" && !strings.Contains(id, "/") && ptr.Deref(actual.IpBlock, "") == blockPath &&
		util.IPAddressAllocationHasOwner(actual, vip.UID, vip.Allocation.Namespace, vip.Allocation.Name) &&
		slices.Contains(actual.UsedFor, model.VpcIpAddressAllocation_USED_FOR_FRONTEND) &&
		sameVIP(ptr.Deref(actual.AllocationIps, ""), vip.IP)
}
