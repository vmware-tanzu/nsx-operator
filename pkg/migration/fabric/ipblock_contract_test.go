/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package fabric

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/utils/ptr"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

func TestFindScopedIPBlockSkipsUnrelatedInvalidBlocks(t *testing.T) {
	project := "/orgs/o/projects/p"
	profilePath := project + "/vpc-connectivity-profiles/profile"
	path := "/infra/ip-blocks/other"
	cluster := model.Tag{Scope: ptr.To(common.TagScopeCluster), Tag: ptr.To("cluster")}
	blocks := &chainBlock{objs: map[string]model.IpAddressBlock{"other": {Id: ptr.To("other"), Path: &path, ParentPath: ptr.To("/infra"), Visibility: ptr.To("PRIVATE"), MarkedForDelete: ptr.To(true)}}}
	profiles := &chainProfile{obj: &model.VpcConnectivityProfile{Id: ptr.To("profile"), Path: &profilePath, ParentPath: &project, TransitGatewayPath: ptr.To(project + "/transit-gateways/tgw"), ExternalIpBlocks: []string{path}, Tags: []model.Tag{cluster}}}
	s := chainService(&chainTGW{}, blocks, profiles, &chainVPC{}, &chainAttachment{})
	ids := FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}
	id, err := s.FindScopedIPBlock(context.Background(), project, ids, "192.0.2.0/24", "scope", "192.0.2.1")
	require.NoError(t, err)
	require.Empty(t, id)
	block := blocks.objs["other"]
	block.Tags = []model.Tag{cluster, {Scope: ptr.To(ipBlockProjectTag), Tag: &project}, {Scope: ptr.To(ipBlockScopeTag), Tag: ptr.To("scope")}}
	blocks.objs["other"] = block
	_, err = s.FindScopedIPBlock(context.Background(), project, ids, "192.0.2.0/24", "scope", "192.0.2.1")
	var conflict *ConflictError
	require.ErrorAs(t, err, &conflict)
}

func TestScopedIPBlockPreservesProviderBlocks(t *testing.T) {
	project := "/orgs/o/projects/p"
	profilePath := project + "/vpc-connectivity-profiles/profile"
	cluster := model.Tag{Scope: ptr.To(common.TagScopeCluster), Tag: ptr.To("cluster")}
	profiles := &chainProfile{obj: &model.VpcConnectivityProfile{Id: ptr.To("profile"), Path: &profilePath, ParentPath: &project, TransitGatewayPath: ptr.To(project + "/transit-gateways/tgw"), ExternalIpBlocks: []string{"/infra/ip-blocks/provider"}, Tags: []model.Tag{cluster}}}
	s := chainService(&chainTGW{}, &chainBlock{objs: map[string]model.IpAddressBlock{"provider": {Id: ptr.To("provider"), Path: ptr.To("/infra/ip-blocks/provider")}}}, profiles, &chainVPC{}, &chainAttachment{})
	id, err := s.FindScopedIPBlock(context.Background(), project, FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}, "192.0.2.0/24", "scope", "192.0.2.1")
	require.NoError(t, err)
	require.Empty(t, id)
	require.True(t, profileBlocksInScope([]string{"/infra/ip-blocks/provider"}, project))
	require.False(t, profileBlocksInScope([]string{"/infra/ip-blocks/../other"}, project))
	require.False(t, profileBlocksInScope([]string{"/orgs/o/projects/other/infra/ip-blocks/block"}, project))
}

func TestIPBlockExclusionsCreationAndReuse(t *testing.T) {
	req := FabricPreparationRequest{ProjectPath: "/orgs/o/projects/p", Identity: "test", Zones: []string{"zone"}, VPCPurpose: VPCPurposeLoadBalancer,
		IPBlockID: "vip", IPBlockCIDR: "192.0.2.0/24", IPBlockAllowedIPs: []IPRange{{Start: "192.0.2.0", End: "192.0.2.255"}}, IPBlockSubnetExclusive: true,
		IPBlockExcludedIPs: []IPRange{{Start: "192.0.2.10", End: "192.0.2.20"}}, SNAT: &SNATPreparationRequest{Identity: "snat", VPCPath: "/orgs/o/projects/p/vpcs/vpc", ProfilePath: "/orgs/o/projects/p/vpc-connectivity-profiles/profile", LBSize: model.LBService_SIZE_SMALL, IPAddress: "192.0.2.15"}}
	require.NoError(t, validate(req))
	blockClient := &chainBlock{objs: map[string]model.IpAddressBlock{}}
	service := IPBlockService{Client: blockClient, Store: NewResourceStore[model.IpAddressBlock]()}
	want := service.expected(req, req.ProjectPath)
	require.Equal(t, []IPRange{{Start: "192.0.2.10", End: "192.0.2.20"}}, want.ExcludedIPs)
	require.NoError(t, service.Create(context.Background(), want, nil))
	created := blockClient.objs["vip"]
	require.Equal(t, []string{"192.0.2.0/24"}, created.Cidrs)
	require.True(t, *created.SubnetExclusive)
	require.Equal(t, "192.0.2.10", *created.ExcludedIps[0].Start)
	require.Equal(t, "192.0.2.20", *created.ExcludedIps[0].End)
	actual, found, err := service.Get(context.Background(), want)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, compatible(want, actual))
	actual.ExcludedIPs = nil
	require.False(t, compatible(want, actual))
	actual = want
	actual.SubnetExclusive = false
	require.False(t, compatible(want, actual))

	req.IPBlockExcludedIPs = nil
	want = service.expected(req, req.ProjectPath)
	require.Equal(t, []IPRange{{Start: "192.0.2.15", End: "192.0.2.15"}}, want.ExcludedIPs)
	req.SNAT.IPAddress = "198.51.100.1"
	require.Empty(t, service.expected(req, req.ProjectPath).ExcludedIPs)
}

func TestIPBlockInvalidExclusionsFailBeforeWrite(t *testing.T) {
	base := FabricPreparationRequest{ProjectPath: "/orgs/o/projects/p", Identity: "test", Zones: []string{"zone"}, IPBlockID: "block", IPBlockCIDR: "192.0.2.0/24", IPBlockAllowedIPs: []IPRange{{Start: "192.0.2.0", End: "192.0.2.255"}}}
	for _, r := range []IPRange{{"192.0.2.20", "192.0.2.10"}, {"192.0.2.1", "198.51.100.1"}, {"invalid", "192.0.2.1"}, {"::1", "::2"}} {
		req := base
		req.IPBlockExcludedIPs = []IPRange{r}
		require.Error(t, validate(req))
	}
	base.IPBlockAllowedIPs = nil
	require.ErrorContains(t, validate(base), "complete source address ranges")
}

func TestFabricRejectsUnsupportedSourceInputs(t *testing.T) {
	base := FabricPreparationRequest{ProjectPath: "/orgs/o/projects/p", Identity: "test", Zones: []string{"zone"}}
	for _, vds := range []string{"", "  "} {
		req := base
		req.VDS = []string{vds}
		require.ErrorContains(t, validate(req), "VDS identity")
	}
	req := base
	req.VDS = []string{"dvs-1"}
	require.NoError(t, validate(req))
	req.IPBlockID = "block"
	req.IPBlockCIDR = "2001:db8::/64"
	req.IPBlockAllowedIPs = []IPRange{{Start: "2001:db8::1", End: "2001:db8::2"}}
	require.ErrorContains(t, validate(req), "invalid IP block CIDR")
}

func TestIPBlockExclusionsFromSourcePools(t *testing.T) {
	req := FabricPreparationRequest{IPBlockCIDR: "192.0.2.0/24", IPBlockAllowedIPs: []IPRange{
		{Start: "192.0.2.100", End: "192.0.2.150"},
		{Start: "192.0.2.10", End: "192.0.2.50"},
		{Start: "192.0.2.40", End: "192.0.2.110"},
	}, IPBlockExcludedIPs: []IPRange{{Start: "192.0.2.25", End: "192.0.2.25"}}}
	ranges, err := requestIPBlockExclusions(req)
	require.NoError(t, err)
	require.Equal(t, []IPRange{{"192.0.2.0", "192.0.2.9"}, {"192.0.2.25", "192.0.2.25"}, {"192.0.2.151", "192.0.2.255"}}, ranges)
	req.IPBlockAllowedIPs = []IPRange{{Start: "192.0.2.0", End: "192.0.2.255"}}
	req.IPBlockExcludedIPs = nil
	ranges, err = requestIPBlockExclusions(req)
	require.NoError(t, err)
	require.Empty(t, ranges)
	req.IPBlockAllowedIPs = []IPRange{{Start: "192.0.2.1", End: "192.0.3.1"}}
	_, err = requestIPBlockExclusions(req)
	require.Error(t, err)
}

func TestIPBlockUpdateExclusionsUsesCompletePlansAndRetries(t *testing.T) {
	ctx := context.Background()
	blocks := &chainBlock{objs: map[string]model.IpAddressBlock{}}
	service := IPBlockService{Client: blocks, Store: NewResourceStore[model.IpAddressBlock]()}
	req := FabricPreparationRequest{ProjectPath: "/orgs/o/projects/p", IPBlockID: "block", IPBlockCIDR: "192.0.2.0/24",
		IPBlockAllowedIPs: []IPRange{{"192.0.2.10", "192.0.2.20"}}, IPBlockExcludedIPs: []IPRange{{"192.0.2.15", "192.0.2.15"}, {"192.0.2.35", "192.0.2.35"}}}
	previous := service.expected(req, req.ProjectPath)
	require.NoError(t, service.Create(ctx, previous, nil))
	req.IPBlockAllowedIPs = append(req.IPBlockAllowedIPs, IPRange{"192.0.2.30", "192.0.2.40"})
	desired := service.expected(req, req.ProjectPath)
	require.ErrorContains(t, service.UpdateExclusions(ctx, previous, desired, false), "requires complete reservations")
	require.NoError(t, service.UpdateExclusions(ctx, previous, desired, true))
	actual, found, err := service.Get(ctx, desired)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []IPRange{{"192.0.2.0", "192.0.2.9"}, {"192.0.2.15", "192.0.2.15"}, {"192.0.2.21", "192.0.2.29"}, {"192.0.2.35", "192.0.2.35"}, {"192.0.2.41", "192.0.2.255"}}, actual.ExcludedIPs)
	writes := blocks.writes
	require.NoError(t, service.UpdateExclusions(ctx, previous, desired, false))
	require.Equal(t, writes, blocks.writes)
	other := desired
	other.ExcludedIPs = []IPRange{{"192.0.2.0", "192.0.2.1"}}
	var conflict *ConflictError
	require.ErrorAs(t, service.UpdateExclusions(ctx, previous, other, true), &conflict)
	require.Equal(t, writes, blocks.writes)
}

func TestNormalizeExclusionsMergesAdjacentRanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cidr   string
		ranges []IPRange
		want   []IPRange
	}{
		{name: "IPv4", cidr: "192.0.2.0/24", ranges: []IPRange{{"192.0.2.15", "192.0.2.20"}, {"192.0.2.10", "192.0.2.14"}}, want: []IPRange{{"192.0.2.10", "192.0.2.20"}}},
		{name: "IPv6", cidr: "2001:db8::/64", ranges: []IPRange{{"2001:db8::2", "2001:db8::3"}, {"2001:db8::1", "2001:db8::1"}}, want: []IPRange{{"2001:db8::1", "2001:db8::3"}}},
		{name: "maximum address does not wrap", cidr: "255.255.255.254/31", ranges: []IPRange{{"255.255.255.254", "255.255.255.254"}, {"255.255.255.255", "255.255.255.255"}}, want: []IPRange{{"255.255.255.254", "255.255.255.255"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeExclusions(tc.cidr, tc.ranges)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestSubtractRanges(t *testing.T) {
	for _, tc := range []struct {
		name               string
		base, remove, want []IPRange
	}{
		{"split and overlap", []IPRange{{"192.0.2.0", "192.0.2.100"}}, []IPRange{{"192.0.2.10", "192.0.2.20"}, {"192.0.2.15", "192.0.2.30"}}, []IPRange{{"192.0.2.0", "192.0.2.9"}, {"192.0.2.31", "192.0.2.100"}}},
		{"cover and maximum", []IPRange{{"192.0.2.0", "192.0.2.5"}, {"192.0.2.250", "192.0.2.255"}}, []IPRange{{"192.0.2.0", "192.0.2.10"}, {"192.0.2.255", "192.0.2.255"}}, []IPRange{{"192.0.2.250", "192.0.2.254"}}},
		{"disjoint", []IPRange{{"192.0.2.10", "192.0.2.20"}}, []IPRange{{"192.0.2.30", "192.0.2.40"}}, []IPRange{{"192.0.2.10", "192.0.2.20"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := subtractRanges("192.0.2.0/24", tc.base, tc.remove)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
	_, err := subtractRanges("192.0.2.0/24", nil, []IPRange{{"192.0.3.1", "192.0.3.2"}})
	require.Error(t, err)
}

func TestExistingIPBlockReuseIgnoresAdjacentExclusionSegmentation(t *testing.T) {
	requested := Resource{Kind: IPBlock, ID: "block", Path: "/infra/ip-blocks/block", Parent: "/infra", CIDR: "192.0.2.0/24", ExcludedIPs: []IPRange{{"192.0.2.10", "192.0.2.20"}}}
	existing := requested
	existing.ExcludedIPs = []IPRange{{"192.0.2.10", "192.0.2.14"}, {"192.0.2.15", "192.0.2.20"}}
	normalized, err := normalizeExclusions(existing.CIDR, existing.ExcludedIPs)
	require.NoError(t, err)
	existing.ExcludedIPs = normalized
	require.True(t, compatible(requested, existing))
}

func TestPrepareRejectsExistingIPBlockWithDifferentExclusions(t *testing.T) {
	blocks := &chainBlock{objs: map[string]model.IpAddressBlock{}}
	s := chainService(&chainTGW{}, blocks, &chainProfile{}, &chainVPC{}, &chainAttachment{})
	req := FabricPreparationRequest{ProjectPath: "/orgs/o/projects/p", Identity: "test", Zones: []string{"zone"},
		IPBlockID: "block", IPBlockCIDR: "192.0.2.0/24", IPBlockAllowedIPs: []IPRange{{"192.0.2.10", "192.0.2.20"}}}
	var result Result
	var err error
	for i := 0; i < 8; i++ {
		result, err = s.Prepare(context.Background(), req)
		require.NoError(t, err)
		if result.Ready {
			break
		}
	}
	require.True(t, result.Ready)
	block := blocks.objs["block"]
	block.ExcludedIps = nil
	blocks.objs["block"] = block
	_, err = s.Prepare(context.Background(), req)
	var conflict *ConflictError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, IPBlock, conflict.Kind)
}

func TestResourceScopeRejectsMalformedPaths(t *testing.T) {
	for _, tc := range []struct {
		kind Kind
		path string
	}{
		{TGW, "/orgs/o/projects/p/transit-gateways/id"},
		{IPBlock, "/infra/ip-blocks/id"},
		{Profile, "/orgs/o/projects/p/vpc-connectivity-profiles/id"},
		{VPC, "/orgs/o/projects/p/vpcs/id"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			o, p, err := scope(Resource{Kind: tc.kind, ID: "id", Path: tc.path}, tc.kind)
			require.NoError(t, err)
			if tc.kind == IPBlock {
				require.Empty(t, o)
				require.Empty(t, p)
			} else {
				require.Equal(t, "o", o)
				require.Equal(t, "p", p)
			}
			for _, path := range []string{tc.path + "/extra", tc.path + "/", "/wrong/o/projects/p/vpcs/id", "/orgs/../projects/p/vpcs/id", "/orgs/o/projects/p/vpcs/other"} {
				_, _, err = scope(Resource{Kind: tc.kind, ID: "id", Path: path}, tc.kind)
				require.Error(t, err, path)
			}
			_, _, err = scope(Resource{Kind: Attachment, ID: "id", Path: tc.path}, tc.kind)
			require.Error(t, err)
		})
	}
}

func TestIPBlockCreateRejectsMismatchedPathBeforePatch(t *testing.T) {
	blocks := &chainBlock{objs: map[string]model.IpAddressBlock{}}
	service := IPBlockService{Client: blocks, Store: NewResourceStore[model.IpAddressBlock]()}
	r := Resource{Kind: IPBlock, ID: "id", Path: "/orgs/o/projects/p/infra/ip-blocks/other", CIDR: "192.0.2.0/24"}
	require.Error(t, service.Create(context.Background(), r, nil))
	_, _, err := service.Get(context.Background(), r)
	require.Error(t, err)
	require.Zero(t, blocks.writes)
}

func TestFabricValidationRejectsWhitespaceZoneAndInvalidSNAT(t *testing.T) {
	req := FabricPreparationRequest{ProjectPath: "/orgs/o/projects/p", Identity: "id", Zones: []string{"  "}}
	require.ErrorContains(t, validate(req), "zone identity")
	req.Zones = []string{"zone"}
	req.VPCPurpose = VPCPurposeLoadBalancer
	req.SNAT = &SNATPreparationRequest{IPAddress: "bad"}
	require.Error(t, validate(req))
}

func TestIPBlockRejectsFullyExcludedAddressSpace(t *testing.T) {
	req := FabricPreparationRequest{ProjectPath: "/orgs/o/projects/p", Identity: "id", Zones: []string{"zone"}, IPBlockID: "block", IPBlockCIDR: "192.0.2.0/24", IPBlockAllowedIPs: []IPRange{{Start: "192.0.2.0", End: "192.0.2.255"}}, IPBlockExcludedIPs: []IPRange{{Start: "192.0.2.0", End: "192.0.2.127"}, {Start: "192.0.2.128", End: "192.0.2.255"}}}
	require.ErrorContains(t, validate(req), "no available addresses")
	req.IPBlockExcludedIPs = req.IPBlockExcludedIPs[:1]
	require.NoError(t, validate(req))
}
