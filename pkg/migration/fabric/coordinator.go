/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package fabric

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
)

// NamespaceInspector is implemented by inspection.Service. Inspection is kept
// separate from fabric preparation so callers can inspect once and pass the
// validated result to PrepareInspected.
type NamespaceInspector interface {
	InspectNamespaces(context.Context, []string, []api.DHCPNetworkConfiguration) (inspection.Result, error)
}

// IdentityResolver prepares identities without writing NSX resources.
type IdentityResolver interface {
	ResolveIdentities(context.Context, FabricPreparationRequest) (FrozenIdentities, error)
}

type ScopedIPBlockResolver interface {
	FindScopedIPBlock(context.Context, string, FrozenIdentities, string, string, string) (string, error)
}

// Preparer performs the level-driven NSX resource preparation.
type Preparer interface {
	Prepare(context.Context, FabricPreparationRequest) (Result, error)
	PrepareIPBlock(context.Context, FabricPreparationRequest) (bool, error)
}

// CoordinatorCheckpointStore optionally persists selected identities and
// resource provenance. Production may omit it when target IDs come from the
// persisted migration plan or stable generated identities and NSX created-for
// tags provide resource provenance. A supplied store must enforce CAS.
type CoordinatorCheckpointStore interface {
	Load(context.Context, CheckpointKey) (PreparationCheckpoint, string, bool, error)
	Save(context.Context, PreparationCheckpoint, string) (string, error)
}

// PreparationCoordinator builds fabric requests from validated inspection
// output. It does not perform namespace inspection or DVPG conversion itself.
// TODO(WBS 1.4.3 integration): prepare target LB SNAT resources after the
// target VPC/profile paths are known, using the accepted reservation.
type PreparationCoordinator struct {
	Inspector   NamespaceInspector
	Resolver    IdentityResolver
	Preparer    Preparer
	Checkpoints CoordinatorCheckpointStore
}

// PreparationOptions contains transition identity and reservations already
// accepted by the owning transition. VIPRanges are inclusive; AcceptedSNATIP
// is excluded from every inspected block whose CIDR contains that address.
type PreparationOptions struct {
	TransitionUID    string
	ActionGeneration int64
	ComputeManagerID string
	ProjectPath      string
	NamespaceUID     string
	VPCPurpose       VPCPurpose
	VIPRanges        []IPRange
	AcceptedSNATIP   string
	// ReservationsComplete asserts that VIPRanges and AcceptedSNATIP cover all
	// applicable reservations, including a verified absence of reservations.
	ReservationsComplete bool
	SubnetExclusive      bool
}

// InspectedPreparation reports both the authoritative inspection and fabric
// progress. A non-ready inspection returns without making any fabric calls.
type InspectedPreparation struct {
	Inspection inspection.Result
	Networks   []NetworkPreparation
	Ready      bool
}

// NetworkPreparation records one source VDN's request and observed result.
type NetworkPreparation struct {
	VDNName string
	Request FabricPreparationRequest
	Result  Result
}

// InspectAndPrepareNamespaces calls the existing namespace inspection
// interface first, checks Ready, then delegates only validated networks to the
// fabric coordinator.
func (coordinator PreparationCoordinator) InspectAndPrepareNamespaces(
	ctx context.Context,
	namespaces []string,
	dhcpInputs []api.DHCPNetworkConfiguration,
	options PreparationOptions,
) (InspectedPreparation, error) {
	if coordinator.Inspector == nil {
		return InspectedPreparation{}, fmt.Errorf("namespace inspector is required")
	}
	inspected, err := coordinator.Inspector.InspectNamespaces(ctx, namespaces, dhcpInputs)
	if err != nil {
		return InspectedPreparation{}, err
	}
	return coordinator.PrepareInspected(ctx, inspected, options)
}

// PrepareInspected shares IP block plans among VDNs that consume the same
// source DVPG. It reuses exact target-plan identities when available and
// otherwise resolves deterministic names against complete live NSX inventory.
// Callers must not construct network facts from source inventory.
func (coordinator PreparationCoordinator) PrepareInspected(ctx context.Context, inspected inspection.Result, options PreparationOptions) (InspectedPreparation, error) {
	result := InspectedPreparation{Inspection: inspected}
	if !inspected.Ready() && !checkpointedTargetRetry(inspected) {
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if coordinator.Resolver == nil || coordinator.Preparer == nil {
		return result, fmt.Errorf("fabric resolver and preparer are required")
	}
	if options.TransitionUID == "" || options.ActionGeneration < 1 || options.ProjectPath == "" {
		return result, fmt.Errorf("transition UID, action generation and NSX project path are required")
	}
	options.ProjectPath = strings.TrimSuffix(options.ProjectPath, "/")
	if options.VPCPurpose == "" {
		options.VPCPurpose = VPCPurposeWorkload
	}

	networks := append([]inspection.Network(nil), inspected.Networks...)
	sort.Slice(networks, func(i, j int) bool { return networks[i].Source.VDNName < networks[j].Source.VDNName })
	groups := make(map[string][]inspection.Network)
	for _, network := range networks {
		if network.Source.VDNName == "" || !network.Addressing.CIDR.IsValid() {
			return result, fmt.Errorf("inspection returned a network without a VDN identity or validated CIDR")
		}
		if network.Source.VLANID == nil || *network.Source.VLANID < 0 || *network.Source.VLANID > 4094 {
			return result, fmt.Errorf("VDN %s has no valid VLAN ID", network.Source.VDNName)
		}
		key, err := targetGroupKey(network)
		if err != nil {
			return result, err
		}
		groups[key] = append(groups[key], network)
	}
	groupKeys := make([]string, 0, len(groups))
	for key := range groups {
		groupKeys = append(groupKeys, key)
	}
	sort.Strings(groupKeys)

	type groupPlan struct {
		networks      []inspection.Network
		identity      FrozenIdentities
		blockIDs      []string
		blocks        []dvpgBlockPlan
		checkpointKey CheckpointKey
	}
	plans := make([]groupPlan, 0, len(groupKeys))
	sharedScopeAddressing := make(map[string]string)
	sharedVPCIdentities := make(map[string]FrozenIdentities)
	// Resolve and persist every validated group's identity before the first NSX
	// write. This prevents an earlier group write from changing discovery before
	// a later group's checkpoint exists.
	for _, groupKey := range groupKeys {
		groupNetworks := groups[groupKey]
		first := groupNetworks[0]
		tgwID, vpcID, err := validateGroupTargetIdentity(groupNetworks)
		if err != nil {
			return result, err
		}
		groupIdentity := stableIdentity("target-plan", options.TransitionUID, fmt.Sprint(options.ActionGeneration), stableGroupPlanID(groupNetworks))
		planDigest := inspectedGroupDigest(groupNetworks)
		blocks, err := buildDVPGBlockPlans(groupNetworks, options)
		if err != nil {
			return result, err
		}
		groupBlockIDs := make([]string, 0, len(blocks))
		for _, block := range blocks {
			groupBlockIDs = append(groupBlockIDs, block.id)
		}
		groupRequest := FabricPreparationRequest{
			ProjectPath:       options.ProjectPath,
			Identity:          groupIdentity,
			CreatedFor:        options.TransitionUID,
			NamespaceUID:      options.NamespaceUID,
			VPCPurpose:        options.VPCPurpose,
			Zones:             sourceZones(first),
			VDS:               sortedUnique(first.Target.VDSUUIDs),
			TGWID:             tgwID,
			VPCID:             vpcID,
			ProfileIPBlockIDs: groupBlockIDs,
		}
		groupRequest.SourceVDSKey, err = sourceVDSKey(options, groupNetworks)
		if err != nil {
			return result, err
		}
		// Groups that explicitly target the same VPC must derive the same
		// fallback profile before either group has written to NSX.
		if vpcID != "" {
			groupRequest.Identity = stableIdentity("vpc-fabric", options.ProjectPath, vpcID)
		}
		checkpointKey := CheckpointKey{TransitionUID: options.TransitionUID, ActionGeneration: options.ActionGeneration, Identity: groupIdentity}
		var identities FrozenIdentities
		found := false
		var checkpoint PreparationCheckpoint
		var revision string
		if coordinator.Checkpoints != nil {
			checkpoint, revision, found, err = coordinator.Checkpoints.Load(ctx, checkpointKey)
			if err != nil {
				return result, fmt.Errorf("load fabric identity checkpoint for topology %s: %w", groupIdentity, err)
			}
		}
		if found {
			if checkpoint.Key != checkpointKey || checkpoint.PlanDigest != planDigest || checkpoint.Identities == nil || checkpoint.Identities.TGWID == "" || checkpoint.Identities.ProfileID == "" || checkpoint.Identities.VPCID == "" {
				return result, fmt.Errorf("fabric identity checkpoint for topology %s is incomplete or inconsistent", groupIdentity)
			}
			identities = *checkpoint.Identities
		} else {
			identities, err = coordinator.Resolver.ResolveIdentities(ctx, groupRequest)
			if err != nil {
				return result, fmt.Errorf("resolve fabric identities for topology %s: %w", groupIdentity, err)
			}
			if identities.TGWID == "" || identities.ProfileID == "" || identities.VPCID == "" {
				return result, fmt.Errorf("fabric resolver returned incomplete identities for topology %s", groupIdentity)
			}
		}
		if previous, ok := sharedVPCIdentities[identities.VPCID]; ok && previous != identities {
			return result, fmt.Errorf("VPC %s has conflicting checkpointed fabric identities", identities.VPCID)
		}
		if !found && coordinator.Checkpoints != nil {
			checkpoint = PreparationCheckpoint{Key: checkpointKey, PlanDigest: planDigest, Identities: &identities}
			if _, err := coordinator.Checkpoints.Save(ctx, checkpoint, revision); err != nil {
				return result, fmt.Errorf("persist fabric identity checkpoint for topology %s: %w", groupIdentity, err)
			}
		}
		sharedVPCIdentities[identities.VPCID] = identities
		groupBlockIDs = nil
		byScope := map[string]*dvpgBlockPlan{}
		scopeCIDR := map[string]string{}
		scopeGateway := map[string]string{}
		for _, block := range blocks {
			var vlan *int32
			for _, network := range groupNetworks {
				for _, consumer := range block.consumers {
					if network.Source.VDNName == consumer {
						if vlan != nil && *vlan != *network.Source.VLANID {
							return result, fmt.Errorf("shared DVPGs have different VLAN IDs")
						}
						vlan = network.Source.VLANID
					}
				}
			}
			scope := stableIdentity("vpc-vlan", options.ProjectPath, identities.VPCID, fmt.Sprint(*vlan))
			if existing := scopeCIDR[scope]; existing != "" && existing != block.request.IPBlockCIDR {
				return result, fmt.Errorf("networks sharing a VLAN have different CIDRs")
			}
			scopeCIDR[scope] = block.request.IPBlockCIDR
			for _, network := range groupNetworks {
				for _, consumer := range block.consumers {
					if network.Source.VDNName != consumer {
						continue
					}
					gateway := network.Addressing.Gateway.String()
					if existing := scopeGateway[scope]; existing != "" && existing != gateway {
						return result, fmt.Errorf("networks sharing a VLAN have different gateways")
					}
					scopeGateway[scope] = gateway
				}
			}
			block.request.IPBlockScope = scope
			block.request.IPBlockGateway = scopeGateway[scope]
			addressing := block.request.IPBlockCIDR + "\x00" + block.request.IPBlockGateway
			if previous, ok := sharedScopeAddressing[scope]; ok && previous != addressing {
				return result, fmt.Errorf("networks sharing a VPC and VLAN have different CIDRs or gateways")
			}
			sharedScopeAddressing[scope] = addressing
			block.id = stableResourceID("block", stableIdentity(scope, block.request.IPBlockCIDR))
			if resolver, ok := coordinator.Resolver.(ScopedIPBlockResolver); ok {
				id, err := resolver.FindScopedIPBlock(ctx, options.ProjectPath, identities, block.request.IPBlockCIDR, scope, block.request.IPBlockGateway)
				if err != nil {
					return result, err
				}
				if id != "" {
					block.id = id
				}
			}
			block.request.IPBlockID = block.id
			key := scope + "\x00" + block.request.IPBlockCIDR
			if existing := byScope[key]; existing != nil {
				existing.consumers = append(existing.consumers, block.consumers...)
				existing.request.IPBlockAllowedIPs = append(existing.request.IPBlockAllowedIPs, block.request.IPBlockAllowedIPs...)
			} else {
				b := block
				byScope[key] = &b
			}
		}
		blocks = nil
		for _, block := range byScope {
			sort.Strings(block.consumers)
			blocks = append(blocks, *block)
			groupBlockIDs = append(groupBlockIDs, block.id)
		}
		sort.Slice(blocks, func(i, j int) bool { return blocks[i].id < blocks[j].id })
		sort.Strings(groupBlockIDs)
		plans = append(plans, groupPlan{networks: groupNetworks, identity: identities, blockIDs: groupBlockIDs, blocks: blocks, checkpointKey: checkpointKey})
	}

	// A VPC/VLAN block can occur in several target-span groups. Every group
	// must reconcile the complete batch's allowed ranges before any block write.
	sharedBlocks := make(map[string]dvpgBlockPlan)
	sharedVDS := make(map[string][]string)
	sharedZones := make(map[string][]string)
	for _, plan := range plans {
		zones := sourceZones(plan.networks[0])
		if previous, ok := sharedZones[plan.identity.TGWID]; ok && !equalSet(previous, zones) {
			return result, fmt.Errorf("transit gateway %s has conflicting zone spans", plan.identity.TGWID)
		}
		sharedZones[plan.identity.TGWID] = zones
		for _, network := range plan.networks {
			sharedVDS[plan.identity.TGWID] = append(sharedVDS[plan.identity.TGWID], network.Target.VDSUUIDs...)
		}
		for _, block := range plan.blocks {
			key := block.request.IPBlockScope
			if previous, ok := sharedBlocks[key]; ok {
				if previous.id != block.id || previous.request.IPBlockCIDR != block.request.IPBlockCIDR || previous.request.IPBlockGateway != block.request.IPBlockGateway {
					return result, fmt.Errorf("inconsistent IP block identity for shared scope %s", key)
				}
				previous.request.IPBlockAllowedIPs = append(previous.request.IPBlockAllowedIPs, block.request.IPBlockAllowedIPs...)
				sharedBlocks[key] = previous
			} else {
				sharedBlocks[key] = block
			}
		}
	}
	for i := range plans {
		for j := range plans[i].blocks {
			block := &plans[i].blocks[j]
			block.request.IPBlockAllowedIPs = append([]IPRange(nil), sharedBlocks[block.request.IPBlockScope].request.IPBlockAllowedIPs...)
			block.request.VDS = sortedUnique(sharedVDS[plans[i].identity.TGWID])
		}
	}

	for _, plan := range plans {
		if coordinator.Checkpoints != nil {
			ctx = context.WithValue(ctx, checkpointContextKey{}, checkpointContext{store: coordinator.Checkpoints, key: plan.checkpointKey})
		}
		groupNetworks := plan.networks
		identities := plan.identity
		groupBlockIDs := plan.blockIDs
		for _, block := range plan.blocks {
			request := block.request
			request.ProjectPath, request.CreatedFor, request.NamespaceUID, request.VPCPurpose = options.ProjectPath, options.TransitionUID, options.NamespaceUID, options.VPCPurpose
			request.Identity = stableIdentity("dvpg-block", options.TransitionUID, fmt.Sprint(options.ActionGeneration), block.key)
			request.Frozen = &identities
			request.TGWID, request.VPCID = identities.TGWID, identities.VPCID
			request.ProfileIPBlockIDs = append([]string(nil), groupBlockIDs...)
			blockReady, err := coordinator.Preparer.PrepareIPBlock(ctx, request)
			if err != nil {
				return result, fmt.Errorf("prepare shared IP block %s: %w", block.id, err)
			}
			if !blockReady {
				if coordinator.Checkpoints == nil {
					result.Networks = append(result.Networks, NetworkPreparation{VDNName: block.consumers[0], Request: request, Result: Result{State: PreparationPending, Pending: &ResourceRef{Kind: IPBlock, Path: "/infra/ip-blocks/" + block.id}}})
					return result, nil
				}
				cp, _, _, loadErr := coordinator.Checkpoints.Load(ctx, plan.checkpointKey)
				if loadErr != nil {
					return result, fmt.Errorf("load fabric resource provenance: %w", loadErr)
				}
				result.Networks = append(result.Networks, NetworkPreparation{VDNName: block.consumers[0], Request: request, Result: Result{State: PreparationPending, Resources: append([]ResourceCheckpoint(nil), cp.Resources...), Pending: &ResourceRef{Kind: IPBlock, Path: "/infra/ip-blocks/" + block.id}}})
				return result, nil
			}
		}
		requests := make([]FabricPreparationRequest, 0, len(groupNetworks))
		for _, network := range groupNetworks {
			request, err := buildNetworkRequest(network, options, identities, groupBlockIDs)
			if err != nil {
				return result, err
			}
			block, ok := blockForNetwork(plan.blocks, network)
			if !ok {
				return result, fmt.Errorf("VDN %s has no planned source DVPG block", network.Source.VDNName)
			}
			request.IPBlockID, request.IPBlockCIDR = block.id, block.request.IPBlockCIDR
			request.IPBlockScope = block.request.IPBlockScope
			request.IPBlockGateway = block.request.IPBlockGateway
			request.IPBlockAllowedIPs = append([]IPRange(nil), block.request.IPBlockAllowedIPs...)
			request.IPBlockExcludedIPs = append([]IPRange(nil), block.request.IPBlockExcludedIPs...)
			request.IPBlockReservationsComplete = options.ReservationsComplete
			request.CreatedFor = options.TransitionUID
			request.VDS = sortedUnique(sharedVDS[identities.TGWID])
			requests = append(requests, request)
		}

		for i, network := range groupNetworks {
			request := requests[i]
			prepared, err := coordinator.Preparer.Prepare(ctx, request)
			if err != nil {
				return result, fmt.Errorf("prepare fabric for VDN %s: %w", network.Source.VDNName, err)
			}
			if coordinator.Checkpoints != nil {
				cp, _, found, loadErr := coordinator.Checkpoints.Load(ctx, plan.checkpointKey)
				if loadErr != nil {
					return result, fmt.Errorf("load fabric resource provenance: %w", loadErr)
				}
				if found {
					prepared.Resources = append([]ResourceCheckpoint(nil), cp.Resources...)
				}
			}
			result.Networks = append(result.Networks, NetworkPreparation{VDNName: network.Source.VDNName, Request: request, Result: prepared})
			if !prepared.Ready {
				result.Ready = false
				return result, nil
			}
		}
	}
	result.Ready = len(result.Networks) == len(networks)
	return result, nil
}

func buildNetworkRequest(network inspection.Network, options PreparationOptions, identities FrozenIdentities, profileIPBlockIDs []string) (FabricPreparationRequest, error) {
	networkIdentity := stableIdentity("network", options.TransitionUID, fmt.Sprint(options.ActionGeneration), network.Source.VDNName)
	cidr := network.Addressing.CIDR.String()
	allowed := make([]IPRange, 0, len(network.Addressing.Ranges))
	for _, sourceRange := range network.Addressing.Ranges {
		allowed = append(allowed, IPRange{Start: sourceRange.Start, End: sourceRange.End})
	}
	exclusions, err := applicableExclusions(cidr, options.VIPRanges, options.AcceptedSNATIP)
	if err != nil {
		return FabricPreparationRequest{}, fmt.Errorf("build exclusions for VDN %s: %w", network.Source.VDNName, err)
	}
	return FabricPreparationRequest{
		ProjectPath:  options.ProjectPath,
		Identity:     networkIdentity,
		CreatedFor:   options.TransitionUID,
		SourceVDSKey: sourceVDSKeyForNetwork(options, network),
		NamespaceUID: options.NamespaceUID,
		VPCPurpose:   options.VPCPurpose,
		Frozen:       &identities,
		Zones:        sourceZones(network),
		VDS:          sortedUnique(network.Target.VDSUUIDs),
		// Checkpointed identities are authoritative on retries. Discovery can
		// expose a different partial candidate after our previous NSX write.
		TGWID:                       identities.TGWID,
		VPCID:                       identities.VPCID,
		ProfileIPBlockIDs:           append([]string(nil), profileIPBlockIDs...),
		IPBlockCIDR:                 cidr,
		IPBlockAllowedIPs:           allowed,
		IPBlockExcludedIPs:          exclusions,
		IPBlockReservationsComplete: options.ReservationsComplete,
		IPBlockSubnetExclusive:      options.SubnetExclusive,
	}, nil
}

func sourceVDSKey(options PreparationOptions, networks []inspection.Network) (string, error) {
	if options.ComputeManagerID == "" || len(networks) == 0 {
		return "", fmt.Errorf("compute manager and source VDS topology are required")
	}
	var key string
	for _, network := range networks {
		candidate := sourceVDSKeyForNetwork(options, network)
		if candidate == "" {
			return "", fmt.Errorf("VDN %s has no stable source VDS identity", network.Source.VDNName)
		}
		if key != "" && candidate != key {
			return "", fmt.Errorf("VDNs sharing a target VPC have different source VDS identities")
		}
		key = candidate
	}
	return key, nil
}

func sourceVDSKeyForNetwork(options PreparationOptions, network inspection.Network) string {
	if options.ComputeManagerID == "" || len(network.Source.Topologies) == 0 {
		return ""
	}
	switchID := network.Source.Topologies[0].SwitchID
	if switchID == "" {
		return ""
	}
	for _, topology := range network.Source.Topologies[1:] {
		if topology.SwitchID != switchID {
			return ""
		}
	}
	vdsRef := options.ComputeManagerID + ":" + switchID
	digest := sha256.Sum256([]byte(options.ProjectPath + "\x00" + vdsRef))
	return hex.EncodeToString(digest[:])
}

func validateGroupTargetIdentity(networks []inspection.Network) (string, string, error) {
	var tgwID, vpcID string
	for _, network := range networks {
		candidateTGW := targetID(network.Target.TGWID, network.Target.TGWName)
		candidateVPC := targetID(network.Target.VPCID, network.Target.VPCName)
		if candidateTGW != "" && tgwID != "" && candidateTGW != tgwID {
			return "", "", fmt.Errorf("VDNs sharing a target span have conflicting TGW identities %q and %q", tgwID, candidateTGW)
		}
		if candidateVPC != "" && vpcID != "" && candidateVPC != vpcID {
			return "", "", fmt.Errorf("VDNs sharing a target span have conflicting VPC identities %q and %q", vpcID, candidateVPC)
		}
		if tgwID == "" {
			tgwID = candidateTGW
		}
		if vpcID == "" {
			vpcID = candidateVPC
		}
	}
	return tgwID, vpcID, nil
}

type dvpgBlockPlan struct {
	key       string
	id        string
	request   FabricPreparationRequest
	consumers []string
}

func sourceDVPGKeys(network inspection.Network) ([]string, error) {
	set := make(map[string]struct{}, len(network.Source.Topologies))
	for _, topology := range network.Source.Topologies {
		key, err := inspection.DVPGIdentity(topology.VCenterUUID, topology.PortGroupID)
		if err != nil {
			return nil, fmt.Errorf("VDN %s source backing: %w", network.Source.VDNName, err)
		}
		set[key] = struct{}{}
	}
	if len(set) == 0 {
		return nil, fmt.Errorf("VDN %s has no source DVPG identity", network.Source.VDNName)
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys, nil
}

func dvpgBlockID(keys []string, options PreparationOptions) string {
	identity := stableIdentity("source-dvpg", options.ProjectPath, strings.Join(keys, "\x00"))
	return stableResourceID("block", identity)
}

func buildDVPGBlockPlans(networks []inspection.Network, options PreparationOptions) ([]dvpgBlockPlan, error) {
	// A VDN connects all of its DVPGs; shared DVPGs connect their VDNs.
	// Build connected components so each address space has one block.
	parent := make(map[string]string)
	var root func(string) string
	root = func(k string) string {
		if parent[k] != k {
			parent[k] = root(parent[k])
		}
		return parent[k]
	}
	for _, network := range networks {
		keys, err := sourceDVPGKeys(network)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			if _, ok := parent[key]; !ok {
				parent[key] = key
			}
		}
		for _, key := range keys[1:] {
			a, b := root(keys[0]), root(key)
			if a != b {
				if a < b {
					parent[b] = a
				} else {
					parent[a] = b
				}
			}
		}
	}
	components := make(map[string][]string)
	for key := range parent {
		r := root(key)
		components[r] = append(components[r], key)
	}
	byRoot := make(map[string]*dvpgBlockPlan)
	for r, keys := range components {
		sort.Strings(keys)
		byRoot[r] = &dvpgBlockPlan{key: strings.Join(keys, "\x00"), id: dvpgBlockID(keys, options)}
	}
	for _, network := range networks {
		keys, _ := sourceDVPGKeys(network)
		plan := byRoot[root(keys[0])]
		cidr := network.Addressing.CIDR.String()
		if plan.request.IPBlockCIDR != "" && plan.request.IPBlockCIDR != cidr {
			return nil, fmt.Errorf("VDNs sharing source DVPGs have different addressing CIDRs %s and %s", plan.request.IPBlockCIDR, cidr)
		}
		plan.request.ProjectPath, plan.request.NamespaceUID, plan.request.VPCPurpose = options.ProjectPath, options.NamespaceUID, options.VPCPurpose
		plan.request.IPBlockCIDR, plan.request.IPBlockSubnetExclusive = cidr, options.SubnetExclusive
		plan.request.IPBlockReservationsComplete = options.ReservationsComplete
		plan.request.Zones = sortedUnique(append(plan.request.Zones, sourceZones(network)...))
		plan.request.VDS = sortedUnique(append(plan.request.VDS, network.Target.VDSUUIDs...))
		plan.consumers = append(plan.consumers, network.Source.VDNName)
		for _, r := range network.Addressing.Ranges {
			plan.request.IPBlockAllowedIPs = append(plan.request.IPBlockAllowedIPs, IPRange{Start: r.Start, End: r.End})
		}
	}
	plans := make([]dvpgBlockPlan, 0, len(byRoot))
	for _, plan := range byRoot {
		sort.Strings(plan.consumers)
		plan.request.IPBlockID = plan.id
		var err error
		plan.request.IPBlockAllowedIPs, err = normalizeExclusions(plan.request.IPBlockCIDR, plan.request.IPBlockAllowedIPs)
		if err != nil {
			return nil, fmt.Errorf("normalize shared address ranges: %w", err)
		}
		plan.request.IPBlockExcludedIPs, err = applicableExclusions(plan.request.IPBlockCIDR, options.VIPRanges, options.AcceptedSNATIP)
		if err != nil {
			return nil, fmt.Errorf("build shared block exclusions: %w", err)
		}
		plans = append(plans, *plan)
	}
	sort.Slice(plans, func(i, j int) bool { return plans[i].key < plans[j].key })
	return plans, nil
}

func blockForNetwork(plans []dvpgBlockPlan, network inspection.Network) (dvpgBlockPlan, bool) {
	for _, plan := range plans {
		for _, consumer := range plan.consumers {
			if consumer == network.Source.VDNName {
				return plan, true
			}
		}
	}
	return dvpgBlockPlan{}, false
}

func targetGroupKey(network inspection.Network) (string, error) {
	zones := sourceZones(network)
	if len(zones) == 0 {
		return "", fmt.Errorf("VDN %s has no inspected target zones", network.Source.VDNName)
	}
	// The source zone/VDS span is stable across reconciles. Target IDs and
	// SharedWithVDN can change after this transition's own writes, so they must
	// not participate in the durable plan identity or grouping key.
	return strings.Join([]string{
		strings.Join(zones, ","),
		strings.Join(sortedUnique(network.Target.VDSUUIDs), ","),
	}, "\x00"), nil
}

func checkpointedTargetRetry(inspected inspection.Result) bool {
	if len(inspected.RequiredInputs) != 0 || len(inspected.Problems) != 0 || len(inspected.MissingZones) != 0 || len(inspected.Networks) == 0 {
		return false
	}
	pending := false
	for _, network := range inspected.Networks {
		if !network.Addressing.CIDR.IsValid() {
			return false
		}
		pending = pending || network.Target.Pending
	}
	return pending
}

func stableGroupPlanID(networks []inspection.Network) string {
	ids := make([]string, 0, len(networks))
	for _, network := range networks {
		ids = append(ids, network.Source.VDNName)
	}
	sort.Strings(ids)
	return strings.Join(ids, "\x00")
}

func inspectedGroupDigest(networks []inspection.Network) string {
	ordered := append([]inspection.Network(nil), networks...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Source.VDNName < ordered[j].Source.VDNName })
	var facts []string
	for _, network := range ordered {
		vlan := "missing"
		if network.Source.VLANID != nil {
			vlan = fmt.Sprint(*network.Source.VLANID)
		}
		facts = append(facts, network.Source.VDNName, fmt.Sprint(network.Source.DHCP), vlan, network.Addressing.CIDR.String(), network.Addressing.Gateway.String())
		allocations := append([]api.IPAddressRange(nil), network.Addressing.Ranges...)
		sort.Slice(allocations, func(i, j int) bool {
			if allocations[i].Start == allocations[j].Start {
				return allocations[i].End < allocations[j].End
			}
			return allocations[i].Start < allocations[j].Start
		})
		for _, allocation := range allocations {
			facts = append(facts, allocation.Start, allocation.End)
		}
		facts = append(facts, "--topologies--")
		topologies := append([]inspection.Topology(nil), network.Source.Topologies...)
		sort.Slice(topologies, func(i, j int) bool {
			left := topologies[i].VCenterUUID + "\x00" + topologies[i].PortGroupID
			right := topologies[j].VCenterUUID + "\x00" + topologies[j].PortGroupID
			return left < right
		})
		for _, topology := range topologies {
			facts = append(facts, topology.VCenterUUID, topology.PortGroupID, topology.SwitchUUID)
			facts = append(facts, sortedUnique(topology.ZoneIDs)...)
		}
		facts = append(facts, "--end-network--")
	}
	hash := sha256.Sum256([]byte(strings.Join(facts, "\x00")))
	return hex.EncodeToString(hash[:])
}

func sourceZones(network inspection.Network) []string {
	var zones []string
	for _, topology := range network.Source.Topologies {
		zones = append(zones, topology.ZoneIDs...)
	}
	return sortedUnique(zones)
}

func sortedUnique(values []string) []string {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value != "" {
			set[value] = struct{}{}
		}
	}
	result := make([]string, 0, len(set))
	for value := range set {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func targetID(id, name string) string {
	if id != "" {
		return id
	}
	return name
}

func stableIdentity(parts ...string) string {
	hash := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "migration-" + hex.EncodeToString(hash[:12])
}

func stableResourceID(kind, identity string) string {
	hash := sha256.Sum256([]byte(identity))
	return "migration-" + kind + "-" + hex.EncodeToString(hash[:12])
}

func applicableExclusions(cidr string, vipRanges []IPRange, snatIP string) ([]IPRange, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || prefix != prefix.Masked() || !prefix.Addr().Is4() {
		return nil, fmt.Errorf("invalid inspected IPv4 CIDR %q", cidr)
	}
	last := prefixLastAddress(prefix)
	var result []IPRange
	for _, reserved := range vipRanges {
		start, startErr := netip.ParseAddr(reserved.Start)
		end, endErr := netip.ParseAddr(reserved.End)
		if startErr != nil || endErr != nil || !start.Is4() || !end.Is4() || start.Compare(end) > 0 {
			return nil, fmt.Errorf("invalid reserved VIP range %q-%q", reserved.Start, reserved.End)
		}
		if start.Compare(last) > 0 || end.Compare(prefix.Addr()) < 0 {
			continue
		}
		if start.Compare(prefix.Addr()) < 0 {
			start = prefix.Addr()
		}
		if end.Compare(last) > 0 {
			end = last
		}
		result = append(result, IPRange{Start: start.String(), End: end.String()})
	}
	if snatIP != "" {
		address, parseErr := netip.ParseAddr(snatIP)
		if parseErr != nil || !address.Is4() {
			return nil, fmt.Errorf("accepted SNAT address %q is not IPv4", snatIP)
		}
		if prefix.Contains(address) {
			result = append(result, IPRange{Start: address.String(), End: address.String()})
		}
	}
	return normalizeExclusions(cidr, result)
}
