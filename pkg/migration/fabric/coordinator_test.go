/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package fabric

import (
	"context"
	"fmt"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	vapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs"
	"k8s.io/utils/ptr"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

type coordinatorCheckpointStoreStub struct {
	items map[CheckpointKey]PreparationCheckpoint
	saves int
}

func (s *coordinatorCheckpointStoreStub) Load(_ context.Context, key CheckpointKey) (PreparationCheckpoint, string, bool, error) {
	checkpoint, found := s.items[key]
	return checkpoint, "revision", found, nil
}

func (s *coordinatorCheckpointStoreStub) Save(_ context.Context, checkpoint PreparationCheckpoint, _ string) (string, error) {
	if s.items == nil {
		s.items = make(map[CheckpointKey]PreparationCheckpoint)
	}
	s.items[checkpoint.Key] = checkpoint
	s.saves++
	return "next-revision", nil
}

type coordinatorResolverStub struct {
	identities FrozenIdentities
	requests   []FabricPreparationRequest
}

func (s *coordinatorResolverStub) ResolveIdentities(_ context.Context, request FabricPreparationRequest) (FrozenIdentities, error) {
	s.requests = append(s.requests, request)
	return s.identities, nil
}

type coordinatorPreparerStub struct {
	requests      []FabricPreparationRequest
	blockRequests []FabricPreparationRequest
}

type coordinatorProfiles struct {
	projects.VpcConnectivityProfilesClient
	objects map[string]model.VpcConnectivityProfile
	writes  int
}

type coordinatorVPCs struct {
	projects.VpcsClient
	objects map[string]model.Vpc
}

func (c *coordinatorVPCs) Get(_, _, id string) (model.Vpc, error) {
	obj, found := c.objects[id]
	if !found {
		return obj, vapierrors.NotFound{}
	}
	return obj, nil
}

func (c *coordinatorVPCs) Patch(org, project, id string, obj model.Vpc) error {
	obj.ParentPath = ptr.To("/orgs/" + org + "/projects/" + project)
	obj.Path = ptr.To(*obj.ParentPath + "/vpcs/" + id)
	c.objects[id] = obj
	return nil
}

type coordinatorAttachments struct {
	vpcs.AttachmentsClient
	objects map[string]model.VpcAttachment
}

func (c *coordinatorAttachments) Get(_, _, vpc, id string) (model.VpcAttachment, error) {
	obj, found := c.objects[vpc]
	if !found || value(obj.Id) != id {
		return model.VpcAttachment{}, vapierrors.NotFound{}
	}
	return obj, nil
}

func (c *coordinatorAttachments) List(_, _, vpc string, _ *string, _, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.VpcAttachmentListResult, error) {
	if obj, found := c.objects[vpc]; found {
		return model.VpcAttachmentListResult{Results: []model.VpcAttachment{obj}}, nil
	}
	return model.VpcAttachmentListResult{}, nil
}

func (c *coordinatorAttachments) Patch(org, project, vpc, id string, obj model.VpcAttachment) error {
	obj.ParentPath = ptr.To("/orgs/" + org + "/projects/" + project + "/vpcs/" + vpc)
	obj.Path = ptr.To(*obj.ParentPath + "/attachments/" + id)
	c.objects[vpc] = obj
	return nil
}

type sequenceIdentityResolver struct{ calls int }

func (s *sequenceIdentityResolver) ResolveIdentities(context.Context, FabricPreparationRequest) (FrozenIdentities, error) {
	s.calls++
	return FrozenIdentities{TGWID: "tgw", ProfileID: fmt.Sprintf("profile-%d", s.calls), VPCID: "vpc"}, nil
}

func (c *coordinatorProfiles) Get(_, _, id string) (model.VpcConnectivityProfile, error) {
	profile, found := c.objects[id]
	if !found {
		return profile, vapierrors.NotFound{}
	}
	return profile, nil
}

func (c *coordinatorProfiles) Patch(org, project, id string, profile model.VpcConnectivityProfile) error {
	c.writes++
	profile.ParentPath = ptr.To("/orgs/" + org + "/projects/" + project)
	profile.Path = ptr.To(*profile.ParentPath + "/vpc-connectivity-profiles/" + id)
	c.objects[id] = profile
	return nil
}

func (s *coordinatorPreparerStub) Prepare(_ context.Context, request FabricPreparationRequest) (Result, error) {
	s.requests = append(s.requests, request)
	return Result{Ready: true, Identities: *request.Frozen}, nil
}

func (s *coordinatorPreparerStub) PrepareIPBlock(_ context.Context, request FabricPreparationRequest) (bool, error) {
	s.blockRequests = append(s.blockRequests, request)
	return true, nil
}

type coordinatorInspectorStub struct {
	result inspection.Result
	calls  int
}

func (s *coordinatorInspectorStub) InspectNamespaces(context.Context, []string, []api.DHCPNetworkConfiguration) (inspection.Result, error) {
	s.calls++
	return s.result, nil
}

func TestInspectAndPrepareNamespacesUsesInspectorBeforeFabric(t *testing.T) {
	inspector := &coordinatorInspectorStub{result: inspection.Result{Networks: []inspection.Network{
		coordinatorNetwork("vdn-a", "192.0.2.0/24", "192.0.2.10", "192.0.2.30", ""),
	}}}
	resolver := &coordinatorResolverStub{identities: FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}}
	preparer := &coordinatorPreparerStub{}
	coordinator := PreparationCoordinator{
		Inspector: inspector, Resolver: resolver, Preparer: preparer, Checkpoints: &coordinatorCheckpointStoreStub{},
	}
	options := PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "transition-uid", ActionGeneration: 4, ProjectPath: "/orgs/o/projects/p/"}
	result, err := coordinator.InspectAndPrepareNamespaces(context.Background(), []string{"tenant"}, nil, options)
	require.NoError(t, err)
	require.True(t, result.Ready)
	require.Equal(t, 1, inspector.calls)
	require.Len(t, resolver.requests, 1)
	require.Len(t, preparer.requests, 1)
	require.Equal(t, "/orgs/o/projects/p", preparer.requests[0].ProjectPath)
	require.Equal(t, VPCPurposeWorkload, preparer.requests[0].VPCPurpose)
}

func TestPrepareInspectedUsesMergedTargetIdentityFromGroup(t *testing.T) {
	first := coordinatorNetwork("vdn-a", "192.0.2.0/24", "192.0.2.10", "192.0.2.30", "")
	second := coordinatorNetwork("vdn-b", "198.51.100.0/24", "198.51.100.10", "198.51.100.30", "")
	first.Target.TGWName = ""
	first.Target.VPCName = ""
	first.Target.TGWID = ""
	first.Target.VPCID = ""
	second.Target.TGWID = ""
	second.Target.VPCID = ""
	second.Target.TGWName = "custom-tgw"
	second.Target.VPCName = "custom-vpc"
	resolver := &coordinatorResolverStub{identities: FrozenIdentities{TGWID: "custom-tgw", ProfileID: "profile", VPCID: "custom-vpc"}}
	coordinator := PreparationCoordinator{
		Resolver: resolver, Preparer: &coordinatorPreparerStub{},
		Checkpoints: &coordinatorCheckpointStoreStub{},
	}
	_, err := coordinator.PrepareInspected(context.Background(), inspection.Result{Networks: []inspection.Network{first, second}},
		PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "transition-uid", ActionGeneration: 4, ProjectPath: "/orgs/o/projects/p"})
	require.NoError(t, err)
	require.Len(t, resolver.requests, 1)
	require.Equal(t, "custom-tgw", resolver.requests[0].TGWID)
	require.Equal(t, "custom-vpc", resolver.requests[0].VPCID)
}

func TestPrepareInspectedSharesBlockForVDNsOnSameDVPG(t *testing.T) {
	first := coordinatorNetwork("vdn-a", "192.0.2.0/24", "192.0.2.10", "192.0.2.20", "")
	second := coordinatorNetwork("vdn-b", "192.0.2.0/24", "192.0.2.30", "192.0.2.40", "vdn-a")
	shared := inspection.Topology{VCenterUUID: "vc-shared", PortGroupID: "dvpg-shared", SwitchID: "dvs-1", SwitchUUID: "switch", ZoneIDs: []string{"zone-a"}}
	first.Source.Topologies = []inspection.Topology{shared}
	second.Source.Topologies = []inspection.Topology{shared}
	resolver := &coordinatorResolverStub{identities: FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}}
	preparer := &coordinatorPreparerStub{}
	coordinator := PreparationCoordinator{Resolver: resolver, Preparer: preparer, Checkpoints: &coordinatorCheckpointStoreStub{}}
	result, err := coordinator.PrepareInspected(context.Background(), inspection.Result{Networks: []inspection.Network{first, second}},
		PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "transition-uid", ActionGeneration: 4, ProjectPath: "/orgs/o/projects/p"})
	require.NoError(t, err)
	require.True(t, result.Ready)
	require.Len(t, result.Networks, 2)
	require.Len(t, preparer.blockRequests, 1, "a shared DVPG has one block preparation")
	require.Len(t, resolver.requests[0].ProfileIPBlockIDs, 1, "profile identity includes the shared block once")
	sharedID := preparer.blockRequests[0].IPBlockID
	wantRanges := []IPRange{{Start: "192.0.2.10", End: "192.0.2.20"}, {Start: "192.0.2.30", End: "192.0.2.40"}}
	require.Equal(t, wantRanges, preparer.blockRequests[0].IPBlockAllowedIPs)
	for _, network := range result.Networks {
		require.Equal(t, sharedID, network.Request.IPBlockID)
		require.Equal(t, wantRanges, network.Request.IPBlockAllowedIPs)
	}
}

func TestProfileBlockExpansionPreservesLiveMetadata(t *testing.T) {
	project := "/orgs/o/projects/p"
	path := project + "/vpc-connectivity-profiles/profile"
	gateway := project + "/transit-gateways/tgw"
	blockA := project + "/infra/ip-blocks/block-a"
	blockB := project + "/infra/ip-blocks/block-b"
	clusterTag := model.Tag{Scope: ptr.To(common.TagScopeCluster), Tag: ptr.To("cluster")}
	customTag := model.Tag{Scope: ptr.To("custom-scope"), Tag: ptr.To("admin-tag")}
	client := &chainProfile{obj: &model.VpcConnectivityProfile{
		Id: ptr.To("profile"), Path: &path, ParentPath: &project, DisplayName: ptr.To("Administrator Profile"),
		Description: ptr.To("preserve this description"), TransitGatewayPath: &gateway,
		ExternalIpBlocks: []string{blockA}, Tags: []model.Tag{clusterTag, customTag},
	}}
	service := &FabricService{Profiles: ConnectivityProfileService{Client: client, Store: NewResourceStore[model.VpcConnectivityProfile]()}}
	expected := Resource{Kind: Profile, ID: "profile", Path: path, Parent: project, Gateway: gateway, Blocks: []string{blockA, blockB}, Tags: []model.Tag{clusterTag}}
	ready, err := service.prepareResource(context.Background(), expected, "")
	require.NoError(t, err)
	require.False(t, ready, "the profile update must be re-read on a later reconcile")
	require.Equal(t, []string{blockA, blockB}, client.obj.ExternalIpBlocks)
	require.Equal(t, "Administrator Profile", *client.obj.DisplayName)
	require.Equal(t, "preserve this description", *client.obj.Description)
	require.Equal(t, []model.Tag{clusterTag, customTag}, client.obj.Tags)
}

func TestCoordinatorUsesCompleteProfileBlocksForIdentityAndIncrementalPrepare(t *testing.T) {
	ctx := context.Background()
	service := chainService(&chainTGW{}, &chainBlock{objs: map[string]model.IpAddressBlock{}}, &chainProfile{}, &chainVPC{}, &chainAttachment{})
	// An empty profile must not be selected for a request whose shared topology
	// requires both network blocks.
	emptyProfilePath := "/orgs/o/projects/p/vpc-connectivity-profiles/empty-profile"
	emptyProfile := model.VpcConnectivityProfile{
		Id: ptr.To("empty-profile"), ParentPath: ptr.To("/orgs/o/projects/p"), Path: &emptyProfilePath,
		TransitGatewayPath: ptr.To("/orgs/o/projects/p/transit-gateways/tgw"),
		Tags:               []model.Tag{{Scope: common.String(common.TagScopeCluster), Tag: common.String("cluster")}},
	}
	require.NoError(t, service.Profiles.Store.Put(emptyProfilePath, &emptyProfile))

	checkpoints := &coordinatorCheckpointStoreStub{}
	coordinator := PreparationCoordinator{Resolver: service, Preparer: service, Checkpoints: checkpoints}
	inspected := inspection.Result{Networks: []inspection.Network{
		coordinatorNetwork("vdn-a", "192.0.2.0/24", "192.0.2.10", "192.0.2.30", ""),
		coordinatorNetwork("vdn-b", "198.51.100.0/24", "198.51.100.10", "198.51.100.30", "vdn-a"),
	}}
	options := PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "transition-uid", ActionGeneration: 4, ProjectPath: "/orgs/o/projects/p"}

	var result InspectedPreparation
	var err error
	for attempt := 0; attempt < 30; attempt++ {
		result, err = coordinator.PrepareInspected(ctx, inspected, options)
		require.NoError(t, err, "coordinator attempt %d", attempt)
		if result.Ready {
			break
		}
	}
	require.True(t, result.Ready, "both VDN blocks and shared fabric should converge")
	require.Len(t, result.Networks, 2)
	require.NotEmpty(t, result.Networks[0].Result.Resources)
	for _, resource := range result.Networks[0].Result.Resources {
		require.Equal(t, ResourceOriginCreated, resource.Origin)
	}
	require.Greater(t, checkpoints.saves, 1)
	require.Len(t, service.Profiles.Client.(*chainProfile).obj.ExternalIpBlocks, 2)
	require.ElementsMatch(t, []string{
		"/infra/ip-blocks/" + result.Networks[0].Request.IPBlockID,
		"/infra/ip-blocks/" + result.Networks[1].Request.IPBlockID,
	}, service.Profiles.Client.(*chainProfile).obj.ExternalIpBlocks)
	require.NotEqual(t, "empty-profile", result.Networks[0].Request.Frozen.ProfileID)
	require.Equal(t, result.Networks[0].Request.Frozen, result.Networks[1].Request.Frozen)
	require.ElementsMatch(t, result.Networks[0].Request.ProfileIPBlockIDs, result.Networks[1].Request.ProfileIPBlockIDs)
	require.Len(t, result.Networks[0].Request.ProfileIPBlockIDs, 2)
}

func TestCoordinatorReservationExclusionsClipToNetworkCIDR(t *testing.T) {
	exclusions, err := applicableExclusions("192.0.2.0/24", []IPRange{
		{Start: "192.0.1.250", End: "192.0.2.10"},
		{Start: "203.0.113.1", End: "203.0.113.8"},
	}, "192.0.2.20")
	require.NoError(t, err)
	require.Equal(t, []IPRange{
		{Start: "192.0.2.0", End: "192.0.2.10"},
		{Start: "192.0.2.20", End: "192.0.2.20"},
	}, exclusions)

	otherNetwork, err := applicableExclusions("198.51.100.0/24", []IPRange{{Start: "192.0.2.5", End: "192.0.2.12"}}, "192.0.2.20")
	require.NoError(t, err)
	require.Empty(t, otherNetwork)
}

func TestCoordinatorRestoresCheckpointedIdentitiesOnRetry(t *testing.T) {
	ctx := context.Background()
	identities := FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}
	resolver := &coordinatorResolverStub{identities: identities}
	preparer := &coordinatorPreparerStub{}
	checkpoints := &coordinatorCheckpointStoreStub{}
	coordinator := PreparationCoordinator{Resolver: resolver, Preparer: preparer, Checkpoints: checkpoints}
	inspected := inspection.Result{Networks: []inspection.Network{coordinatorNetwork("vdn-a", "192.0.2.0/24", "192.0.2.10", "192.0.2.30", "")}}
	options := PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "transition-uid", ActionGeneration: 4, ProjectPath: "/orgs/o/projects/p"}

	_, err := coordinator.PrepareInspected(ctx, inspected, options)
	require.NoError(t, err)
	_, err = coordinator.PrepareInspected(ctx, inspected, options)
	require.NoError(t, err)
	require.Len(t, resolver.requests, 1)
	require.Equal(t, identities, *preparer.requests[0].Frozen)
	require.Equal(t, identities, *preparer.requests[1].Frozen)
	require.Equal(t, preparer.requests[0].ProfileIPBlockIDs, preparer.requests[1].ProfileIPBlockIDs)
}

func TestCoordinatorExpandsSharedBlockAcrossTransitions(t *testing.T) {
	ctx := context.Background()
	blocks := &chainBlock{objs: map[string]model.IpAddressBlock{}}
	profiles := &chainProfile{}
	service := chainService(&chainTGW{}, blocks, profiles, &chainVPC{}, &chainAttachment{})
	coordinator := PreparationCoordinator{Resolver: service, Preparer: service, Checkpoints: &coordinatorCheckpointStoreStub{}}
	options := PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "first", ActionGeneration: 1, ProjectPath: "/orgs/o/projects/p", NamespaceUID: "ns1", VIPRanges: []IPRange{{"192.0.2.35", "192.0.2.35"}}, AcceptedSNATIP: "192.0.2.36", ReservationsComplete: true}
	first := coordinatorNetwork("first", "192.0.2.0/24", "192.0.2.10", "192.0.2.20", "")
	first.Target.VDSUUIDs = []string{"switch", "switch-b"}
	prepare := func(network inspection.Network) InspectedPreparation {
		var result InspectedPreparation
		for i := 0; i < 30; i++ {
			var err error
			result, err = coordinator.PrepareInspected(ctx, inspection.Result{Networks: []inspection.Network{network}}, options)
			require.NoError(t, err)
			if result.Ready {
				return result
			}
		}
		t.Fatal("fabric did not converge")
		return result
	}
	initial := prepare(first)
	id := initial.Networks[0].Request.IPBlockID
	options.TransitionUID, options.NamespaceUID = "second", "ns2"
	second := coordinatorNetwork("second", "192.0.2.0/24", "192.0.2.30", "192.0.2.40", "")
	options.ReservationsComplete = false
	writesBefore := blocks.writes
	_, err := coordinator.PrepareInspected(ctx, inspection.Result{Networks: []inspection.Network{second}}, options)
	require.ErrorContains(t, err, "requires complete reservations")
	require.Len(t, blocks.objs, 1)
	require.Equal(t, writesBefore, blocks.writes)
	options.ReservationsComplete = true
	result := prepare(second)
	require.Equal(t, id, result.Networks[0].Request.IPBlockID)
	require.Len(t, blocks.objs, 1)
	block, _, err := service.IPBlocks.Get(ctx, Resource{Kind: IPBlock, ID: id, Parent: "/infra", Path: "/infra/ip-blocks/" + id})
	require.NoError(t, err)
	require.Equal(t, []IPRange{{"192.0.2.0", "192.0.2.9"}, {"192.0.2.21", "192.0.2.29"}, {"192.0.2.35", "192.0.2.36"}, {"192.0.2.41", "192.0.2.255"}}, block.ExcludedIPs)
	writes := blocks.writes
	prepare(second)
	require.Equal(t, writes, blocks.writes)
	second.Addressing.Gateway = netip.MustParseAddr("192.0.2.2")
	_, err = coordinator.PrepareInspected(ctx, inspection.Result{Networks: []inspection.Network{second}}, PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "third", ActionGeneration: 1, ProjectPath: options.ProjectPath})
	var conflict *ConflictError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, writes, blocks.writes)
}

func TestCoordinatorSharesBlockForDifferentDVPGsOnSameVLAN(t *testing.T) {
	first := coordinatorNetwork("first", "192.0.2.0/24", "192.0.2.10", "192.0.2.20", "")
	second := coordinatorNetwork("second", "192.0.2.0/24", "192.0.2.30", "192.0.2.40", "")
	preparer := &coordinatorPreparerStub{}
	coordinator := PreparationCoordinator{Resolver: &coordinatorResolverStub{identities: FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}}, Preparer: preparer, Checkpoints: &coordinatorCheckpointStoreStub{}}
	result, err := coordinator.PrepareInspected(context.Background(), inspection.Result{Networks: []inspection.Network{first, second}}, PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "one", ActionGeneration: 1, ProjectPath: "/orgs/o/projects/p"})
	require.NoError(t, err)
	require.True(t, result.Ready)
	require.Len(t, preparer.blockRequests, 1)
	require.Equal(t, result.Networks[0].Request.IPBlockID, result.Networks[1].Request.IPBlockID)
	require.Len(t, preparer.blockRequests[0].IPBlockAllowedIPs, 2)
}

func TestCoordinatorSharesScopeAcrossDifferentVDSSpans(t *testing.T) {
	first := coordinatorNetwork("first", "192.0.2.0/24", "192.0.2.10", "192.0.2.20", "")
	second := coordinatorNetwork("second", "192.0.2.0/24", "192.0.2.30", "192.0.2.40", "")
	first.Target.VDSUUIDs = []string{"switch", "switch-b"}
	preparer := &coordinatorPreparerStub{}
	coordinator := PreparationCoordinator{Resolver: &coordinatorResolverStub{identities: FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}}, Preparer: preparer, Checkpoints: &coordinatorCheckpointStoreStub{}}
	options := PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "one", ActionGeneration: 1, ProjectPath: "/orgs/o/projects/p"}
	result, err := coordinator.PrepareInspected(context.Background(), inspection.Result{Networks: []inspection.Network{first, second}}, options)
	require.NoError(t, err)
	require.True(t, result.Ready)
	require.Equal(t, result.Networks[0].Request.IPBlockID, result.Networks[1].Request.IPBlockID)
	second.Addressing.Gateway = netip.MustParseAddr("192.0.2.2")
	preparer.blockRequests = nil
	options.TransitionUID = "two"
	_, err = coordinator.PrepareInspected(context.Background(), inspection.Result{Networks: []inspection.Network{first, second}}, options)
	require.ErrorContains(t, err, "different CIDRs or gateways")
	require.Empty(t, preparer.blockRequests)
}

func TestCoordinatorMergesSharedBlockAcrossGroupsBeforeWrite(t *testing.T) {
	ctx := context.Background()
	blocks := &chainBlock{objs: map[string]model.IpAddressBlock{}}
	gateway := &chainTGW{}
	service := chainService(gateway, blocks, &chainProfile{}, &chainVPC{}, &chainAttachment{})
	profiles := &coordinatorProfiles{objects: map[string]model.VpcConnectivityProfile{}}
	service.Profiles.Client = profiles
	coordinator := PreparationCoordinator{Resolver: service, Preparer: service, Checkpoints: &coordinatorCheckpointStoreStub{}}
	first := coordinatorNetwork("first", "192.0.2.0/24", "192.0.2.10", "192.0.2.20", "")
	second := coordinatorNetwork("second", "192.0.2.0/24", "192.0.2.30", "192.0.2.40", "")
	first.Target.VDSUUIDs = []string{"switch", "switch-b"}
	options := PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "batch", ActionGeneration: 1, ProjectPath: "/orgs/o/projects/p"}
	var result InspectedPreparation
	for i := 0; i < 30; i++ {
		var err error
		result, err = coordinator.PrepareInspected(ctx, inspection.Result{Networks: []inspection.Network{first, second}}, options)
		require.NoError(t, err)
		if result.Ready {
			break
		}
	}
	require.True(t, result.Ready)
	require.Len(t, blocks.objs, 1)
	require.Equal(t, 1, blocks.writes)
	require.Equal(t, 1, profiles.writes)
	require.Equal(t, result.Networks[0].Request.IPBlockID, result.Networks[1].Request.IPBlockID)
	require.Equal(t, result.Networks[0].Result.Identities.ProfileID, result.Networks[1].Result.Identities.ProfileID)
	require.Equal(t, []string{"switch", "switch-b"}, result.Networks[0].Request.VDS)
	require.Equal(t, 1, gateway.writes)
	for _, block := range blocks.objs {
		resource, _, err := ipBlockResource(block)
		require.NoError(t, err)
		require.Equal(t, []IPRange{{"192.0.2.0", "192.0.2.9"}, {"192.0.2.21", "192.0.2.29"}, {"192.0.2.41", "192.0.2.255"}}, resource.ExcludedIPs)
	}
	_, err := coordinator.PrepareInspected(ctx, inspection.Result{Networks: []inspection.Network{first, second}}, options)
	require.NoError(t, err)
	require.Equal(t, 1, blocks.writes)
	require.Equal(t, 1, profiles.writes)
	require.Equal(t, 1, gateway.writes)
}

func TestCoordinatorRejectsConflictingCheckpointsForSharedVPC(t *testing.T) {
	ctx := context.Background()
	first := coordinatorNetwork("first", "192.0.2.0/24", "192.0.2.10", "192.0.2.20", "")
	second := coordinatorNetwork("second", "192.0.2.0/24", "192.0.2.30", "192.0.2.40", "")
	first.Target.VDSUUIDs = []string{"switch", "switch-b"}
	store := &coordinatorCheckpointStoreStub{}
	preparer := &coordinatorPreparerStub{}
	coordinator := PreparationCoordinator{Resolver: &coordinatorResolverStub{identities: FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}}, Preparer: preparer, Checkpoints: store}
	options := PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "batch", ActionGeneration: 1, ProjectPath: "/orgs/o/projects/p"}
	_, err := coordinator.PrepareInspected(ctx, inspection.Result{Networks: []inspection.Network{first, second}}, options)
	require.NoError(t, err)
	require.Len(t, store.items, 2)
	for key, checkpoint := range store.items {
		identities := *checkpoint.Identities
		identities.ProfileID = "conflicting-profile"
		checkpoint.Identities = &identities
		store.items[key] = checkpoint
		break
	}
	preparer.blockRequests = nil
	preparer.requests = nil
	_, err = coordinator.PrepareInspected(ctx, inspection.Result{Networks: []inspection.Network{first, second}}, options)
	require.ErrorContains(t, err, "conflicting checkpointed fabric identities")
	require.Empty(t, preparer.blockRequests)
	require.Empty(t, preparer.requests)
}

func TestCoordinatorDoesNotSaveConflictingNewCheckpoint(t *testing.T) {
	first := coordinatorNetwork("first", "192.0.2.0/24", "192.0.2.10", "192.0.2.20", "")
	second := coordinatorNetwork("second", "192.0.2.0/24", "192.0.2.30", "192.0.2.40", "")
	first.Target.VDSUUIDs = []string{"switch", "switch-b"}
	store := &coordinatorCheckpointStoreStub{}
	preparer := &coordinatorPreparerStub{}
	coordinator := PreparationCoordinator{Resolver: &sequenceIdentityResolver{}, Preparer: preparer, Checkpoints: store}
	_, err := coordinator.PrepareInspected(context.Background(), inspection.Result{Networks: []inspection.Network{first, second}}, PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "batch", ActionGeneration: 1, ProjectPath: "/orgs/o/projects/p"})
	require.ErrorContains(t, err, "conflicting checkpointed fabric identities")
	require.Len(t, store.items, 1)
	require.Equal(t, 1, store.saves)
	require.Empty(t, preparer.blockRequests)
	require.Empty(t, preparer.requests)
}

func TestCoordinatorSharesGatewayAcrossVPCs(t *testing.T) {
	ctx := context.Background()
	blocks := &chainBlock{objs: map[string]model.IpAddressBlock{}}
	gateway := &chainTGW{}
	service := chainService(gateway, blocks, &chainProfile{}, &chainVPC{}, &chainAttachment{})
	profiles := &coordinatorProfiles{objects: map[string]model.VpcConnectivityProfile{}}
	vpcClients := &coordinatorVPCs{objects: map[string]model.Vpc{}}
	attachments := &coordinatorAttachments{objects: map[string]model.VpcAttachment{}}
	service.Profiles.Client = profiles
	service.VPCs.Client = vpcClients
	service.Attachments.Client = attachments
	coordinator := PreparationCoordinator{Resolver: service, Preparer: service, Checkpoints: &coordinatorCheckpointStoreStub{}}
	first := coordinatorNetwork("first", "192.0.2.0/24", "192.0.2.10", "192.0.2.20", "")
	second := coordinatorNetwork("second", "198.51.100.0/24", "198.51.100.10", "198.51.100.20", "")
	first.Target.VPCID = "vpc-a"
	second.Target.VPCID = "vpc-b"
	second.Target.VDSUUIDs = []string{"switch", "switch-b"}
	options := PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "batch", ActionGeneration: 1, ProjectPath: "/orgs/o/projects/p"}
	var result InspectedPreparation
	for i := 0; i < 40; i++ {
		var err error
		result, err = coordinator.PrepareInspected(ctx, inspection.Result{Networks: []inspection.Network{first, second}}, options)
		require.NoError(t, err)
		if result.Ready {
			break
		}
	}
	require.True(t, result.Ready)
	require.Len(t, vpcClients.objects, 2)
	require.Len(t, attachments.objects, 2)
	require.Len(t, profiles.objects, 2)
	require.Equal(t, 1, gateway.writes)
	for _, network := range result.Networks {
		require.Equal(t, []string{"switch", "switch-b"}, network.Request.VDS)
	}
	_, err := coordinator.PrepareInspected(ctx, inspection.Result{Networks: []inspection.Network{first, second}}, options)
	require.NoError(t, err)
	require.Equal(t, 1, gateway.writes)
}

func TestCoordinatorRejectsDifferentZoneSpansForSharedGateway(t *testing.T) {
	first := coordinatorNetwork("first", "192.0.2.0/24", "192.0.2.10", "192.0.2.20", "")
	second := coordinatorNetwork("second", "198.51.100.0/24", "198.51.100.10", "198.51.100.20", "")
	second.Source.Topologies[0].ZoneIDs = []string{"zone-b"}
	resolver := &coordinatorResolverStub{identities: FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}}
	preparer := &coordinatorPreparerStub{}
	coordinator := PreparationCoordinator{Resolver: resolver, Preparer: preparer, Checkpoints: &coordinatorCheckpointStoreStub{}}
	_, err := coordinator.PrepareInspected(context.Background(), inspection.Result{Networks: []inspection.Network{first, second}}, PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "batch", ActionGeneration: 1, ProjectPath: "/orgs/o/projects/p"})
	require.ErrorContains(t, err, "transit gateway tgw has conflicting zone spans")
	require.Empty(t, preparer.blockRequests)
	require.Empty(t, preparer.requests)
}

func coordinatorNetwork(vdn, cidr, start, end, sharedWith string) inspection.Network {
	prefix := netip.MustParsePrefix(cidr)
	vlan := int32(100)
	if cidr == "198.51.100.0/24" {
		vlan = 200
	}
	return inspection.Network{
		Source: inspection.Source{VDNName: vdn, VLANID: &vlan, Topologies: []inspection.Topology{{
			VCenterUUID: "vc", PortGroupID: "dvportgroup-" + vdn, SwitchID: "dvs-1", SwitchUUID: "switch", ZoneIDs: []string{"zone-a"},
		}}},
		Addressing: inspection.Addressing{CIDR: prefix, Gateway: prefix.Addr().Next(), Ranges: []api.IPAddressRange{{Start: start, End: end}}},
		Target: inspection.TargetDecision{
			TGWID: "tgw", VPCID: "vpc", VDSUUIDs: []string{"switch"}, SharedWithVDN: sharedWith,
		},
	}
}

func TestBlockPlansMergeConnectedDVPGs(t *testing.T) {
	a := coordinatorNetwork("a", "192.0.2.0/24", "192.0.2.10", "192.0.2.20", "")
	b := coordinatorNetwork("b", "192.0.2.0/24", "192.0.2.30", "192.0.2.40", "")
	a.Source.Topologies = []inspection.Topology{{VCenterUUID: "vc", PortGroupID: "one"}, {VCenterUUID: "vc", PortGroupID: "two"}}
	b.Source.Topologies = []inspection.Topology{{VCenterUUID: "vc", PortGroupID: "two"}, {VCenterUUID: "vc", PortGroupID: "three"}}
	options := PreparationOptions{ComputeManagerID: "compute-manager", TransitionUID: "uid", ActionGeneration: 1}
	plans, err := buildDVPGBlockPlans([]inspection.Network{a, b}, options)
	require.NoError(t, err)
	require.Len(t, plans, 1)
	blockA, ok := blockForNetwork(plans, a)
	require.True(t, ok)
	blockB, ok := blockForNetwork(plans, b)
	require.True(t, ok)
	require.Equal(t, blockA.id, blockB.id)
	reversed, err := buildDVPGBlockPlans([]inspection.Network{b, a}, options)
	require.NoError(t, err)
	require.Equal(t, plans[0].id, reversed[0].id)
	b.Addressing.CIDR = netip.MustParsePrefix("198.51.100.0/24")
	_, err = buildDVPGBlockPlans([]inspection.Network{a, b}, options)
	require.ErrorContains(t, err, "different addressing CIDRs")
}

func TestResourceOriginPreservesAmbiguousIntent(t *testing.T) {
	store := &coordinatorCheckpointStoreStub{}
	key := CheckpointKey{TransitionUID: "transition", ActionGeneration: 1, Identity: "group"}
	_, err := store.Save(context.Background(), PreparationCheckpoint{Key: key}, "")
	require.NoError(t, err)
	ctx := context.WithValue(context.Background(), checkpointContextKey{}, checkpointContext{store: store, key: key})
	resource := Resource{Kind: IPBlock, Path: "/orgs/o/projects/p/infra/ip-blocks/block"}
	_, err = recordOrigin(ctx, resource, ResourceOriginUnknown)
	require.NoError(t, err)
	_, err = recordOrigin(ctx, resource, ResourceOriginAdopted)
	require.NoError(t, err)
	checkpoint, _, _, err := store.Load(ctx, key)
	require.NoError(t, err)
	require.Equal(t, ResourceOriginUnknown, checkpoint.Resources[0].Origin)
	adopted := Resource{Kind: VPC, Path: "/orgs/o/projects/p/vpcs/vpc"}
	_, err = recordOrigin(ctx, adopted, ResourceOriginAdopted)
	require.NoError(t, err)
	checkpoint, _, _, err = store.Load(ctx, key)
	require.NoError(t, err)
	require.Equal(t, ResourceOriginAdopted, checkpoint.Resources[1].Origin)
}

type rejectingCheckpointStore struct{ checkpoint PreparationCheckpoint }

func (s rejectingCheckpointStore) Load(context.Context, CheckpointKey) (PreparationCheckpoint, string, bool, error) {
	return s.checkpoint, "revision", true, nil
}
func (s rejectingCheckpointStore) Save(context.Context, PreparationCheckpoint, string) (string, error) {
	return "", fmt.Errorf("checkpoint conflict")
}

func TestCheckpointFailurePreventsFabricWrite(t *testing.T) {
	blockClient := &chainBlock{objs: map[string]model.IpAddressBlock{}}
	service := chainService(&chainTGW{}, blockClient, &chainProfile{}, &chainVPC{}, &chainAttachment{})
	key := CheckpointKey{TransitionUID: "transition", ActionGeneration: 1, Identity: "group"}
	ctx := WithPreparationCheckpoint(context.Background(), rejectingCheckpointStore{checkpoint: PreparationCheckpoint{Key: key}}, key)
	req := FabricPreparationRequest{ProjectPath: "/orgs/o/projects/p", Identity: "network", Zones: []string{"zone"}, IPBlockID: "block", IPBlockCIDR: "192.0.2.0/24", IPBlockAllowedIPs: []IPRange{{Start: "192.0.2.1", End: "192.0.2.254"}}, Frozen: &FrozenIdentities{TGWID: "tgw", ProfileID: "profile", VPCID: "vpc"}}
	_, err := service.PrepareIPBlock(ctx, req)
	require.ErrorContains(t, err, "checkpoint conflict")
	require.Empty(t, blockClient.objs)
}
