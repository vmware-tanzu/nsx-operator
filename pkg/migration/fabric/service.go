/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

// Package fabric coordinates the prerequisite resources for a migration.
package fabric

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/netip"
	"regexp"
	"strings"
	"sync"

	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/search"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

type Kind string

const (
	TGW        Kind = "transit-gateway"
	IPBlock    Kind = "ip-block"
	Profile    Kind = "connectivity-profile"
	VPC        Kind = "vpc"
	Attachment Kind = "attachment"
)

const migrationCreatedForTagScope = "migration.network.vmware.com/created-for"
const migrationTargetTGWTagScope = "migration.network.vmware.com/target-tgw"

// Resource contains the identity and dependency fields that must be verified
// against live NSX state. Zones and Blocks are sets, not ordered lists.
type Resource struct {
	Kind            Kind        `json:"kind"`
	ID              string      `json:"id"`
	Path            string      `json:"path"`
	Parent          string      `json:"parent,omitempty"`
	NamespaceShared bool        `json:"namespaceShared,omitempty"`
	Gateway         string      `json:"gateway,omitempty"`
	Profile         string      `json:"profile,omitempty"`
	CIDR            string      `json:"cidr,omitempty"`
	ExcludedIPs     []IPRange   `json:"excludedIPs,omitempty"`
	SubnetExclusive bool        `json:"subnetExclusive,omitempty"`
	Zones           []string    `json:"zones,omitempty"`
	VDS             []string    `json:"vds,omitempty"`
	Blocks          []string    `json:"blocks,omitempty"`
	Tags            []model.Tag `json:"tags,omitempty"`
}

// FrozenIdentities pins the selected resource identities across retries.
type FrozenIdentities struct {
	TGWID     string `json:"tgwID"`
	ProfileID string `json:"profileID"`
	VPCID     string `json:"vpcID"`
}

// IPRange is an inclusive range of IP addresses.
type IPRange struct{ Start, End string }

// VPCPurpose distinguishes target VPC roles that may share a connectivity profile.
type VPCPurpose string

const (
	VPCPurposePrimary      VPCPurpose = "primary"
	VPCPurposeLoadBalancer VPCPurpose = "load-balancer"
	VPCPurposeWorkload     VPCPurpose = "workload"
)

// FabricPreparationRequest describes the target topology to prepare in NSX.
type FabricPreparationRequest struct {
	ProjectPath, Identity string
	// CreatedFor is the transition UID that first created the resource. This is
	// provenance only: resources are shared by default, and cleanup must inspect
	// all live consumers before deletion. It is stamped only on creation; reuse
	// never changes the original creator tag.
	CreatedFor   string
	SourceVDSKey string
	NamespaceUID string
	// VPCPurpose separates VPCs with different roles while allowing VDNs with
	// the same purpose and owner to reuse a VPC. Empty defaults to primary;
	// namespace preparation defaults it to workload.
	VPCPurpose VPCPurpose
	// Frozen carries identities loaded from an optional durable checkpoint. When
	// absent, callers must provide plan-selected or deterministic TGW/VPC IDs;
	// the resolver accepts only a unique compatible live profile/VPC relationship.
	Frozen *FrozenIdentities
	// SNAT identifies the accepted dedicated block, if the profile includes one.
	SNAT                   *SNATPreparationRequest
	Zones, VDS             []string
	TGWID, VPCID           string
	IPBlockID, IPBlockCIDR string
	// IPBlockScope identifies a validated VPC/VLAN backing for shared blocks.
	IPBlockScope   string
	IPBlockGateway string
	// ProfileIPBlockIDs is the complete target set of ordinary blocks linked
	// through the connectivity profile. It may grow across level-driven Prepare
	// calls as the coordinator creates each block. Empty falls back to IPBlockID.
	ProfileIPBlockIDs []string
	// Allowed ranges are the validated source allocation ranges. Addresses
	// outside these ranges are excluded from allocation.
	IPBlockAllowedIPs []IPRange
	// Excluded ranges are explicit reservations, including applicable VIP ranges
	// and an accepted in-block SNAT IP. Derive them from authoritative source facts.
	IPBlockExcludedIPs []IPRange
	// IPBlockReservationsComplete asserts that all applicable VIP, SNAT and
	// other reservations were obtained from an authoritative current source.
	IPBlockReservationsComplete bool
	IPBlockSubnetExclusive      bool
}

type PreparationState string

const (
	PreparationPending PreparationState = "PendingRealization"
	PreparationReady   PreparationState = "Ready"
)

type ResourceRef struct {
	Kind Kind   `json:"kind"`
	Path string `json:"path"`
}

type Result struct {
	TGW, IPBlock, Profile, VPC, Attachment Resource
	Identity                               string               `json:"identity"`
	Identities                             FrozenIdentities     `json:"identities"`
	State                                  PreparationState     `json:"state"`
	Resources                              []ResourceCheckpoint `json:"resources,omitempty"`
	Pending                                *ResourceRef         `json:"pending,omitempty"`
	// Ready is retained for callers that only need the completion predicate.
	Ready bool `json:"ready"`
}

// ConflictError identifies an incompatible object already occupying a stable
// resource identity. Callers can report it as terminal until inputs are fixed.
type ConflictError struct {
	Kind Kind
	Path string
}

func (e *ConflictError) Error() string {
	return fmt.Sprintf("conflicting %s at %s", e.Kind, e.Path)
}

type FabricService struct {
	TransitGateways  TransitGatewayService
	IPBlocks         IPBlockService
	Profiles         ConnectivityProfileService
	VPCs             VPCService
	Attachments      AttachmentService
	cluster          string
	mu               sync.Mutex
	resourceLocks    [64]sync.Mutex
	sharedLocks      *[64]sync.Mutex
	profileMu        *sync.Mutex
	initialized      bool
	initializedKinds map[Kind]bool
	query            search.QueryClient
	shares           ipBlockShareAPI
	sharedResources  sharedIPBlockAPI
	projects         projectZonesClient
}

// NewFabricService wires the resource-specific NSX clients. It makes no NSX
// requests; each resource service initializes its own store on demand.
func NewFabricService(deps FabricServiceClients) (*FabricService, error) {
	if deps.Cluster == "" || isNil(deps.QueryClient) || isNil(deps.TransitGatewaysClient) || isNil(deps.IPBlocksClient) || isNil(deps.ProfilesClient) || isNil(deps.VPCsClient) || isNil(deps.AttachmentsClient) || isNil(deps.RealizedEntitiesClient) || isNil(deps.Projects) || isNil(deps.Shares) || isNil(deps.SharedResources) {
		return nil, fmt.Errorf("cluster identity and all NSX resource, query and realization clients are required")
	}
	if root, ok := deps.IPBlocksClient.(rootIPBlocks); ok && isNil(root.root) {
		return nil, fmt.Errorf("root IP block client is required")
	}
	return &FabricService{
		TransitGateways: TransitGatewayService{Client: deps.TransitGatewaysClient, Realizer: NSXRealizer{Client: deps.RealizedEntitiesClient}, Store: NewResourceStore[model.TransitGateway]()},
		IPBlocks:        IPBlockService{Client: deps.IPBlocksClient, Realizer: NSXRealizer{Client: deps.RealizedEntitiesClient}, Store: NewResourceStore[model.IpAddressBlock]()},
		shares:          deps.Shares, sharedResources: deps.SharedResources,
		projects:    deps.Projects,
		Profiles:    ConnectivityProfileService{Client: deps.ProfilesClient, Realizer: NSXRealizer{Client: deps.RealizedEntitiesClient}, Store: NewResourceStore[model.VpcConnectivityProfile]()},
		VPCs:        VPCService{Client: deps.VPCsClient, Realizer: NSXRealizer{Client: deps.RealizedEntitiesClient}, Store: NewResourceStore[model.Vpc]()},
		Attachments: AttachmentService{Client: deps.AttachmentsClient, Realizer: NSXRealizer{Client: deps.RealizedEntitiesClient}, Store: NewResourceStore[model.VpcAttachment]()},
		cluster:     deps.Cluster, query: deps.QueryClient,
	}, nil
}

var validID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,255}$`)

// Prepare performs one level-driven Execute reconciliation. It stops after a
// write, ensuring that the next reconcile reads and verifies the result before
// proceeding. Ambiguous create errors are returned without changing identity.
func (s *FabricService) Prepare(ctx context.Context, req FabricPreparationRequest) (result Result, resultErr error) {
	defer func() {
		if checkpoint, ok := ctx.Value(checkpointContextKey{}).(checkpointContext); ok {
			cp, _, found, err := checkpoint.store.Load(ctx, checkpoint.key)
			if err != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("load resource provenance: %w", err))
			} else if !found {
				resultErr = errors.Join(resultErr, fmt.Errorf("fabric checkpoint missing"))
			} else {
				result.Resources = append([]ResourceCheckpoint(nil), cp.Resources...)
			}
		}
		resultErr = translateNSXError(resultErr)
	}()
	result = Result{Identity: req.Identity, State: PreparationPending}
	if s == nil {
		return result, fmt.Errorf("fabric service is required")
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := validate(req); err != nil {
		return result, err
	}
	ids, snatBlock, err := s.resolveIdentities(ctx, req)
	if err != nil {
		return result, err
	}
	unlockProject := s.lockResource(req.ProjectPath)
	err = ensureProjectZones(ctx, s.projects, req.ProjectPath, req.Zones)
	unlockProject()
	if err != nil {
		return result, err
	}
	result.Identities = ids
	base := strings.TrimSuffix(req.ProjectPath, "/")
	tgwID, profileID, vpcID := ids.TGWID, ids.ProfileID, ids.VPCID
	result.TGW = s.TransitGateways.expected(req, base, tgwID)
	result.IPBlock = s.IPBlocks.expected(req, base)
	profileBlocks, err := profileBlockPaths(req, base)
	if err != nil {
		return result, err
	}
	result.Profile = s.Profiles.expected(base, profileID, result.TGW, profileBlocks)

	result.VPC = s.VPCs.expected(base, vpcID, vpcPurpose(req))
	result.Attachment = s.Attachments.expected(result.VPC, result.Profile)
	resources := []Resource{result.TGW}
	if result.IPBlock.Path != "" {
		resources = append(resources, result.IPBlock)
	}
	resources = append(resources, result.Profile, result.VPC)
	for _, expected := range resources {
		expected.Tags = s.tags(expected.Kind, req.NamespaceUID, vpcPurpose(req))
		if expected.Kind == IPBlock && req.IPBlockScope != "" {
			expected.Tags = append(expected.Tags, model.Tag{Scope: common.String(ipBlockScopeTag), Tag: common.String(req.IPBlockScope)})
			expected.Tags = append(expected.Tags, model.Tag{Scope: common.String(ipBlockGatewayTag), Tag: common.String(req.IPBlockGateway)})
		}
		if expected.Kind == IPBlock {
			expected.Tags = append(expected.Tags, model.Tag{Scope: common.String(ipBlockProjectTag), Tag: common.String(req.ProjectPath)})
		}
		ready, err := s.prepareRequestedResource(ctx, expected, snatBlock, req)
		if err != nil {
			return result, err
		}
		if !ready {
			result.Pending = &ResourceRef{Kind: expected.Kind, Path: expected.Path}
			return result, nil
		}
		if expected.Kind == IPBlock {
			unlockShare := s.lockResource(shareLockKey(req.ProjectPath, expected.Path))
			err = ensureIPBlockShare(ctx, s.shares, s.sharedResources, s.cluster, req.ProjectPath, expected.Path)
			unlockShare()
			if err != nil {
				return result, err
			}
		}
	}
	unlockAttachment := s.lockResource(result.VPC.Path + "/attachments")
	defer unlockAttachment()
	actual, found, err := s.Attachments.findForVPC(ctx, result.VPC.Path)
	if err != nil {
		return result, err
	}
	if found {
		result.Attachment.ID = actual.ID
		result.Attachment.Path = actual.Path
	}
	expected := result.Attachment
	expected.Tags = s.tags(Attachment, req.NamespaceUID, vpcPurpose(req))
	ready, err := s.prepareObservedResource(ctx, s.Attachments, expected, actual, found, "")
	if err != nil {
		return result, err
	}
	if !ready {
		result.Pending = &ResourceRef{Kind: Attachment, Path: expected.Path}
		return result, nil
	}
	result.Ready = true
	result.State = PreparationReady
	return result, nil
}

// PrepareIPBlock reconciles and verifies a source network's block separately
// so a shared connectivity profile can be created only after all of its block
// dependencies exist.
func (s *FabricService) PrepareIPBlock(ctx context.Context, req FabricPreparationRequest) (_ bool, resultErr error) {
	defer func() { resultErr = translateNSXError(resultErr) }()
	if s == nil {
		return false, fmt.Errorf("fabric service is required")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validate(req); err != nil {
		return false, err
	}
	if req.IPBlockID == "" {
		return false, fmt.Errorf("IP block identity is required")
	}
	_, snatBlock, err := s.resolveIdentities(ctx, req)
	if err != nil {
		return false, err
	}
	unlockProject := s.lockResource(req.ProjectPath)
	err = ensureProjectZones(ctx, s.projects, req.ProjectPath, req.Zones)
	unlockProject()
	if err != nil {
		return false, err
	}
	expected := s.IPBlocks.expected(req, req.ProjectPath)
	expected.Tags = s.tags(IPBlock, req.NamespaceUID, vpcPurpose(req))
	expected.Tags = append(expected.Tags, model.Tag{Scope: common.String(ipBlockProjectTag), Tag: common.String(req.ProjectPath)})
	if req.IPBlockScope != "" {
		expected.Tags = append(expected.Tags, model.Tag{Scope: common.String(ipBlockScopeTag), Tag: common.String(req.IPBlockScope)})
		expected.Tags = append(expected.Tags, model.Tag{Scope: common.String(ipBlockGatewayTag), Tag: common.String(req.IPBlockGateway)})
	}
	ready, err := s.prepareRequestedResource(ctx, expected, snatBlock, req)
	if err != nil || !ready {
		return ready, err
	}
	unlockShare := s.lockResource(shareLockKey(req.ProjectPath, expected.Path))
	err = ensureIPBlockShare(ctx, s.shares, s.sharedResources, s.cluster, req.ProjectPath, expected.Path)
	unlockShare()
	if err != nil {
		return false, err
	}
	return true, nil
}

// ResolveIdentities discovers identities without modifying NSX. Callers may
// persist the result in a durable checkpoint before calling Prepare with Frozen
// set; production callers can also recover from deterministic IDs and NSX tags.
func (s *FabricService) ResolveIdentities(ctx context.Context, req FabricPreparationRequest) (_ FrozenIdentities, resultErr error) {
	defer func() { resultErr = translateNSXError(resultErr) }()
	if s == nil {
		return FrozenIdentities{}, fmt.Errorf("fabric service is required")
	}
	if err := ctx.Err(); err != nil {
		return FrozenIdentities{}, err
	}
	if err := validate(req); err != nil {
		return FrozenIdentities{}, err
	}
	ids, _, err := s.resolveIdentities(ctx, req)
	return ids, err
}

// Discovery uses a private snapshot, so NSX search cannot block unrelated reconciles.
func (s *FabricService) resolveIdentities(ctx context.Context, req FabricPreparationRequest) (FrozenIdentities, string, error) {
	if req.Frozen != nil {
		return s.resolveIdentitiesLocked(ctx, req)
	}
	if s.query == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.resolveIdentitiesLocked(ctx, req)
	}
	snapshot := &FabricService{TransitGateways: s.TransitGateways, IPBlocks: s.IPBlocks, Profiles: s.Profiles, VPCs: s.VPCs, Attachments: s.Attachments, cluster: s.cluster, query: s.query}
	stores := NewStores()
	snapshot.TransitGateways.Store, snapshot.IPBlocks.Store, snapshot.Profiles.Store, snapshot.VPCs.Store, snapshot.Attachments.Store = stores.TGWs, stores.Blocks, stores.Profiles, stores.VPCs, stores.Attachments
	return snapshot.resolveIdentitiesLocked(ctx, req)
}

func (s *FabricService) lockResource(path string) func() {
	locks := &s.resourceLocks
	if s.sharedLocks != nil {
		locks = s.sharedLocks
	}
	return lockFabricResource(locks, path)
}

func shareLockKey(project, block string) string { return "share\x00" + project + "\x00" + block }

func lockFabricResource(locks *[64]sync.Mutex, path string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(path))
	lock := &locks[h.Sum32()%uint32(len(locks))]
	lock.Lock()
	return lock.Unlock
}

func (s *FabricService) resolveIdentitiesLocked(ctx context.Context, req FabricPreparationRequest) (FrozenIdentities, string, error) {
	base := strings.TrimSuffix(req.ProjectPath, "/")
	if req.Frozen != nil {
		// Frozen identities already select the target paths. Avoid repeating the
		// full tagged inventory search; Prepare reads those exact paths and checks
		// compatibility and realization before proceeding.
		tgwID, profileID, vpcID, err := s.reusableIDs(req, base, "", "", "", "")
		if err != nil {
			return FrozenIdentities{}, "", err
		}
		snatBlock, err := s.validatedSNATBlock(ctx, req)
		if err != nil {
			return FrozenIdentities{}, "", err
		}
		return FrozenIdentities{TGWID: tgwID, ProfileID: profileID, VPCID: vpcID}, snatBlock, nil
	}

	needed := []Kind{TGW, Profile, VPC, Attachment}
	if req.IPBlockID != "" {
		needed = append(needed, IPBlock)
	}
	if err := s.refreshStoreLocked(ctx, needed...); err != nil {
		return FrozenIdentities{}, "", fmt.Errorf("initialize fabric stores: %w", err)
	}
	tgwID := name(req.TGWID, "tgw", req.Identity)
	vpcID := name(req.VPCID, "vpc", req.Identity)
	profileID := name("", "profile", req.Identity+"\x00"+tgwID+"\x00"+vpcID)
	snatBlock, err := s.validatedSNATBlock(ctx, req)
	if err != nil {
		return FrozenIdentities{}, "", err
	}
	// Policy is authoritative even when search has not indexed the chosen ID yet.
	requested := s.TransitGateways.expected(req, base, tgwID)
	actual, found, readErr := s.TransitGateways.Get(ctx, requested)
	if readErr != nil {
		return FrozenIdentities{}, "", fmt.Errorf("read requested transit gateway %s: %w", requested.Path, readErr)
	}
	if found {
		requested.Tags = s.tags(TGW, req.NamespaceUID, vpcPurpose(req))
		if !compatible(requested, actual) {
			return FrozenIdentities{}, "", &ConflictError{Kind: TGW, Path: requested.Path}
		}
	}
	tgwID, profileID, vpcID, err = s.reusableIDs(req, base, tgwID, profileID, vpcID, snatBlock)
	if err != nil {
		return FrozenIdentities{}, "", err
	}
	return FrozenIdentities{TGWID: tgwID, ProfileID: profileID, VPCID: vpcID}, snatBlock, nil
}

// prepareResource performs one idempotent reconciliation step for a resource.
func (s *FabricService) prepareResource(ctx context.Context, expected Resource, snatBlock string) (bool, error) {
	return s.prepareRequestedResource(ctx, expected, snatBlock, FabricPreparationRequest{})
}

func (s *FabricService) prepareRequestedResource(ctx context.Context, expected Resource, snatBlock string, req FabricPreparationRequest) (bool, error) {
	unlock := s.lockResource(expected.Path)
	defer unlock()
	if expected.Kind == Profile && s.profileMu != nil {
		s.profileMu.Lock()
		defer s.profileMu.Unlock()
	}
	access, err := s.access(expected.Kind)
	if err != nil {
		return false, err
	}
	actual, found, err := access.Get(ctx, expected)
	if err != nil {
		return false, fmt.Errorf("read %s %s: %w", expected.Kind, expected.Path, err)
	}
	if !found && req.CreatedFor != "" {
		// This tag is creation provenance, not an ownership precondition. Never
		// add or change it on a resource that was found and is being reused.
		expected.Tags = append(expected.Tags, model.Tag{
			Scope: common.String(migrationCreatedForTagScope),
			Tag:   common.String(req.CreatedFor),
		})
	}
	if !found && expected.Kind == VPC && req.SourceVDSKey != "" {
		expected.Tags = append(expected.Tags,
			model.Tag{Scope: common.String("migration.network.vmware.com/namespace-transition"), Tag: common.String(req.CreatedFor)},
			model.Tag{Scope: common.String("migration.network.vmware.com/source-vds-key"), Tag: common.String(req.SourceVDSKey)},
		)
		if req.TGWID != "" {
			expected.Tags = append(expected.Tags, model.Tag{Scope: common.String(migrationTargetTGWTagScope), Tag: common.String(req.TGWID)})
		}
	}
	if found && expected.Kind == IPBlock && req.IPBlockScope != "" {
		comparison := expected
		comparison.ExcludedIPs = actual.ExcludedIPs
		if !compatible(comparison, actual) {
			return false, &ConflictError{Kind: IPBlock, Path: expected.Path}
		}
		exclusions, err := subtractRanges(expected.CIDR, actual.ExcludedIPs, req.IPBlockAllowedIPs)
		if err != nil {
			return false, err
		}
		exclusions = append(exclusions, req.IPBlockExcludedIPs...)
		if req.SNAT != nil && vpcPurpose(req) == VPCPurposeLoadBalancer {
			prefix, _ := netip.ParsePrefix(expected.CIDR)
			address, err := netip.ParseAddr(req.SNAT.IPAddress)
			if err != nil {
				return false, err
			}
			if prefix.Contains(address) {
				exclusions = append(exclusions, IPRange{Start: address.String(), End: address.String()})
			}
		}
		exclusions, err = normalizeExclusions(expected.CIDR, exclusions)
		if err != nil {
			return false, err
		}
		expected.ExcludedIPs = exclusions
		if !compatible(expected, actual) {
			if _, err := recordOrigin(ctx, expected, ResourceOriginAdopted); err != nil {
				return false, err
			}
			if err := s.IPBlocks.UpdateExclusions(ctx, actual, expected, req.IPBlockReservationsComplete); err != nil {
				return false, err
			}
			return false, nil
		}
	}
	return s.prepareObservedResource(ctx, access, expected, actual, found, snatBlock)
}

func (s *FabricService) prepareObservedResource(ctx context.Context, access ResourceAccess, expected, actual Resource, found bool, snatBlock string) (bool, error) {
	if !found {
		newIntent, err := recordOrigin(ctx, expected, ResourceOriginUnknown)
		if err != nil {
			return false, fmt.Errorf("persist resource intent: %w", err)
		}
		if err := access.Create(ctx, expected, expected.Tags); err != nil {
			return false, fmt.Errorf("create %s %s: %w", expected.Kind, expected.Path, err)
		}
		// The caller must serialize migration mutations for this resource.
		// A previously ambiguous intent must remain Unknown on retry.
		if newIntent {
			if _, err := recordOrigin(ctx, expected, ResourceOriginCreated); err != nil {
				return false, fmt.Errorf("persist created resource: %w", err)
			}
		}

		return false, nil
	}
	if actual.ID != expected.ID || actual.Path != expected.Path || actual.Parent != expected.Parent || resourceConflicts(expected, actual) {
		return false, &ConflictError{Kind: expected.Kind, Path: expected.Path}
	}
	for _, required := range expected.Tags {
		actualTag, found := findTag(actual.Tags, value(required.Scope))
		if !found {
			return false, &ConflictError{Kind: expected.Kind, Path: expected.Path}
		}
		if actualTag != value(required.Tag) {
			return false, &ConflictError{Kind: expected.Kind, Path: expected.Path}
		}
	}
	if expected.Kind == Profile {
		ordinaryBlocks := make([]string, 0, len(actual.Blocks))
		hasSNATBlock := false
		for _, block := range actual.Blocks {
			if snatBlock != "" && block == snatBlock {
				hasSNATBlock = true
				continue
			}
			ordinaryBlocks = append(ordinaryBlocks, block)
		}
		actualForCompare := actual
		actualForCompare.Blocks = nil
		expectedForCompare := expected
		expectedForCompare.Blocks = nil
		if !compatible(expectedForCompare, actualForCompare) {
			return false, &ConflictError{Kind: expected.Kind, Path: expected.Path}
		}
		if !profileBlocksInScope(ordinaryBlocks, expected.Parent) {
			return false, &ConflictError{Kind: expected.Kind, Path: expected.Path}
		}
		desiredBlocks := sorted(append(append([]string(nil), ordinaryBlocks...), expected.Blocks...))
		if hasSNATBlock {
			desiredBlocks = sorted(append(desiredBlocks, snatBlock))
		}
		if _, err := recordOrigin(ctx, expected, ResourceOriginAdopted); err != nil {
			return false, fmt.Errorf("persist adopted resource: %w", err)
		}
		if !equalSet(actual.Blocks, desiredBlocks) {
			updater, ok := access.(interface {
				UpdateBlocks(context.Context, Resource, []string) error
			})
			if !ok {
				return false, fmt.Errorf("connectivity profile service cannot update external IP blocks")
			}
			if err := updater.UpdateBlocks(ctx, actual, sorted(desiredBlocks)); err != nil {
				return false, fmt.Errorf("update connectivity profile %s blocks: %w", expected.Path, err)
			}
			return false, nil
		}
		actual.Blocks = desiredBlocks
	} else if !compatible(expected, actual) {
		return false, &ConflictError{Kind: expected.Kind, Path: expected.Path}
	}
	if expected.Kind != Profile {
		if _, err := recordOrigin(ctx, expected, ResourceOriginAdopted); err != nil {
			return false, fmt.Errorf("persist adopted resource: %w", err)
		}
	}
	return access.CheckRealization(ctx, actual)
}

func resourceConflicts(expected, actual Resource) bool {
	switch expected.Kind {
	case TGW:
		// These are declarative Policy fields. A missing or partial span is a
		// configuration conflict; realization cannot fill it in asynchronously.
		return !equalSet(actual.Zones, expected.Zones) || !containsAll(actual.VDS, expected.VDS)
	case Profile:
		return expected.Gateway != actual.Gateway ||
			!profileBlocksInScope(actual.Blocks, expected.Parent)
	case IPBlock:
		return expected.CIDR != actual.CIDR
	case Attachment:
		return expected.Profile != actual.Profile
	default:
		return false
	}
}

func profileBlocksInScope(blocks []string, project string) bool {
	prefix := strings.TrimSuffix(project, "/") + "/infra/ip-blocks/"
	for _, path := range blocks {
		if strings.HasPrefix(path, "/infra/ip-blocks/") && validResourceID(strings.TrimPrefix(path, "/infra/ip-blocks/")) {
			continue
		}
		if !strings.HasPrefix(path, prefix) || !validResourceID(strings.TrimPrefix(path, prefix)) {
			return false
		}
	}
	return true
}

func findTag(tags []model.Tag, scope string) (string, bool) {
	for _, tag := range tags {
		if value(tag.Scope) == scope {
			return value(tag.Tag), true
		}
	}
	return "", false
}

// ResourceAccess is implemented by the resource-specific services below.
// Each implementation owns exactly one NSX Policy client.
type ResourceAccess interface {
	initializeStore(context.Context, search.QueryClient, string) error
	Get(context.Context, Resource) (Resource, bool, error)
	GetRealized(context.Context, Resource) (Resource, bool, bool, error)
	CheckRealization(context.Context, Resource) (bool, error)
	Create(context.Context, Resource, []model.Tag) error
	StoreQueryResult(string, *data.StructValue) error
}
type Realizer interface {
	Ready(context.Context, string) (bool, error)
}

func (s *FabricService) access(kind Kind) (ResourceAccess, error) {
	var access ResourceAccess
	switch kind {
	case TGW:
		access = s.TransitGateways
	case IPBlock:
		access = s.IPBlocks
	case Profile:
		access = s.Profiles
	case VPC:
		access = s.VPCs
	case Attachment:
		access = s.Attachments
	default:
		return nil, fmt.Errorf("unsupported fabric resource kind %q", kind)
	}
	return access, nil
}
func (s *FabricService) tags(kind Kind, namespaceUID string, purpose VPCPurpose) []model.Tag {
	// TODO: Confirm whether migration-created resources should use the same tags
	// as NSX Operator-created resources, including nsx/managed-by=nsx-op where
	// applicable. See the VPC and attachment builders before changing ownership tags.
	tags := []model.Tag{{Scope: common.String(common.TagScopeCluster), Tag: common.String(s.cluster)}}
	// Workload VPCs and their default attachments are shared by namespaces
	// that use the same target span. A single NamespaceUID would prevent reuse.
	if kind == VPC {
		tags = append(tags, model.Tag{Scope: common.String(migrationVPCPurposeTagScope), Tag: common.String(string(purpose))})
	}
	return tags
}
