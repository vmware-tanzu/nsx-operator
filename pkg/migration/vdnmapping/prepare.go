// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
)

// VDNPlan is the complete list of planned DVPGs for one source VDN.
type VDNPlan struct {
	SourceName string
	SourceUID  types.UID
	DVPGs      []DVPGConversion
}

type Preparation struct {
	Ready       bool
	WorkflowIDs map[string]string // Keyed by plain DVPG MoID within this VDN.
}

// WorkflowCheckpoint returns whether the exact workflow ID has been durably
// recorded. A false result pauses that workflow until the next reconcile.
type WorkflowCheckpoint func(string) (bool, error)

// Preparer is the VDN mapping step of Execute. Its caller retains the returned
// workflow IDs for the duration of cutover and rollback, including on retries.
type Preparer struct {
	Converter *Converter
	Publisher Publisher
	// checkpoint applies only to this reconciliation.
	checkpoint WorkflowCheckpoint
}

func (p Preparer) Reconcile(ctx context.Context, plan VDNPlan) (Preparation, error) {
	results, err := p.ReconcileBatch(ctx, plan.SourceUID, []VDNPlan{plan})
	return results[plan.SourceName], err
}

// ReconcileBatchWithCheckpoint fences Namespace conversion writes on a
// persisted workflow identity.
func (p Preparer) ReconcileBatchWithCheckpoint(ctx context.Context, transitionUID types.UID, plans []VDNPlan, checkpoint WorkflowCheckpoint) (map[string]Preparation, error) {
	if checkpoint == nil {
		return nil, fmt.Errorf("batch preparation requires a workflow checkpoint")
	}
	p.checkpoint = checkpoint
	return p.ReconcileBatch(ctx, transitionUID, plans)
}

// ReconcileBatch prepares the complete, approved set of VDNs for one Namespace
// transition. Use the same transition UID and plans on every retry. The caller
// must own the Supervisor's Namespace Execute slot through verified Commit or
// whole-batch Rollback.
// Results are keyed by VDN name. A workflow ID can appear in multiple results;
// retain and commit or roll back each distinct handle once.
func (p Preparer) ReconcileBatch(ctx context.Context, transitionUID types.UID, plans []VDNPlan) (map[string]Preparation, error) {
	if p.Converter == nil || p.Converter.Workflows == nil || p.Converter.PortSettings == nil ||
		p.Publisher.Reader == nil || p.Publisher.Writer == nil || transitionUID == "" || len(plans) == 0 {
		return nil, fmt.Errorf("batch preparation requires a configured converter and publisher, transition UID, and at least one VDN")
	}
	mappings := make(map[string]Mapping, len(plans))
	vcenters := make(map[string]string, len(plans))
	members := make(map[string]batchDVPG)
	dvcBySubnet := make(map[string]string)
	identityByNSXRef := make(map[string]string)
	for _, plan := range plans {
		mapping, err := planMapping(plan)
		if err != nil {
			return nil, err
		}
		if previous, ok := mappings[plan.SourceName]; ok {
			if previous.SourceUID != mapping.SourceUID || previous.SubnetPath != mapping.SubnetPath || vcenters[plan.SourceName] != plan.DVPGs[0].VCenterUUID || !maps.Equal(previous.PortSettings, mapping.PortSettings) {
				return nil, fmt.Errorf("conflicting plans for VDN %s", plan.SourceName)
			}
		}
		mappings[plan.SourceName] = mapping
		vcenters[plan.SourceName] = plan.DVPGs[0].VCenterUUID
		if err := p.Publisher.checkSource(ctx, mapping); err != nil {
			return nil, err
		}
		existing, err := p.Publisher.findLink(ctx, mapping)
		if err != nil {
			return nil, err
		}
		linkedSettings := mappedPortSettings(existing)
		for _, conversion := range plan.DVPGs {
			dvc := *conversion.Workflow.DvpgSpec[0].DistributedVlanConnectionConfig.DistributedVlanConnectionId
			if previous, ok := dvcBySubnet[conversion.SubnetPath]; ok && previous != dvc {
				return nil, fmt.Errorf("target Subnet %s requires one DVC across the batch", conversion.SubnetPath)
			}
			dvcBySubnet[conversion.SubnetPath] = dvc
			tag, err := inspection.DVPGTag(conversion.VCenterUUID, conversion.PortGroupID)
			if err != nil {
				return nil, err
			}
			key := *tag.Tag
			ref := *conversion.Workflow.DvpgSpec[0].DvpgRef
			if previous, ok := identityByNSXRef[ref]; ok && previous != key {
				return nil, fmt.Errorf("NSX DVPG %q has conflicting vCenter identities", ref)
			}
			identityByNSXRef[ref] = key
			path := linkedSettings[conversion.PortGroupID]
			if previous, ok := members[key]; ok {
				if !sameConversion(previous.conversion, conversion) || (previous.linkedPath != "" && path != "" && previous.linkedPath != path) {
					return nil, fmt.Errorf("conflicting plans or published PortSettings for DVPG %s", key)
				}
				if path == "" {
					path = previous.linkedPath
				}
			}
			members[key] = batchDVPG{conversion: conversion, tag: tag, linkedPath: path}
		}
	}

	if _, _, err := p.Publisher.stagingShare(ctx, slices.Sorted(maps.Keys(dvcBySubnet))...); err != nil {
		return nil, err
	}
	converted := make(map[string]ConversionResult, len(members))
	pendingSubnets := make(map[string]bool)
	var conversionErr error
	for _, group := range conversionGroups(members) {
		// DVPGs sharing a Subnet are handled one at a time, even across DVSs.
		subnet := group[0].conversion.SubnetPath
		if pendingSubnets[subnet] {
			continue
		}
		if conversionErr = p.Converter.reconcileGroup(ctx, transitionUID, group, converted, p.checkpoint); conversionErr != nil {
			break
		}
		pendingSubnets[subnet] = converted[*group[0].tag.Tag].PortSettingPath == ""
	}

	results := make(map[string]Preparation, len(mappings))
	publishable := make([]string, 0, len(mappings))
	for _, name := range slices.Sorted(maps.Keys(mappings)) {
		mapping := mappings[name]
		result := Preparation{WorkflowIDs: make(map[string]string, len(mapping.PortSettings))}
		complete := true
		for portGroupID := range mapping.PortSettings {
			member := converted[vcenters[name]+":"+portGroupID]
			if member.WorkflowID != "" {
				result.WorkflowIDs[portGroupID] = member.WorkflowID
			}
			complete = complete && member.PortSettingPath != ""
			mapping.PortSettings[portGroupID] = member.PortSettingPath
		}
		results[name] = result
		if complete {
			publishable = append(publishable, name)
		}
	}
	if conversionErr != nil {
		return results, conversionErr
	}
	for _, name := range publishable {
		ready, err := p.publish(ctx, mappings[name])
		if err != nil {
			return results, err
		}
		result := results[name]
		result.Ready = ready
		results[name] = result
	}
	return results, nil
}

func planMapping(plan VDNPlan) (Mapping, error) {
	if plan.SourceName == "" || plan.SourceUID == "" || len(plan.DVPGs) == 0 || len(plan.DVPGs) > 64 {
		return Mapping{}, fmt.Errorf("VDN preparation requires source identity and 1 to 64 DVPGs")
	}
	mapping := Mapping{SourceName: plan.SourceName, SourceUID: plan.SourceUID, SubnetPath: plan.DVPGs[0].SubnetPath, PortSettings: map[string]string{}}
	var dvcID string
	for _, conversion := range plan.DVPGs {
		if _, exists := mapping.PortSettings[conversion.PortGroupID]; exists || conversion.SubnetPath != mapping.SubnetPath || conversion.VCenterUUID != plan.DVPGs[0].VCenterUUID {
			return Mapping{}, fmt.Errorf("VDN %s requires distinct DVPGs from one vCenter on one target Subnet", plan.SourceName)
		}
		if err := conversion.validate(); err != nil {
			return Mapping{}, err
		}
		id := *conversion.Workflow.DvpgSpec[0].DistributedVlanConnectionConfig.DistributedVlanConnectionId
		if dvcID != "" && id != dvcID {
			return Mapping{}, fmt.Errorf("VDN %s requires one DVC for the shared target Subnet", plan.SourceName)
		}
		dvcID = id
		mapping.PortSettings[conversion.PortGroupID] = ""
	}
	return mapping, nil
}

func sameConversion(a, b DVPGConversion) bool {
	return a.SubnetPath == b.SubnetPath && *a.Workflow.VdsRef == *b.Workflow.VdsRef &&
		reflect.DeepEqual(a.Workflow.DvpgSpec[0], b.Workflow.DvpgSpec[0])
}

func conversionGroups(members map[string]batchDVPG) [][]batchDVPG {
	type scope struct {
		vcenter, vds, vpc string
	}
	countBySubnet := make(map[string]int)
	for _, member := range members {
		countBySubnet[member.conversion.SubnetPath]++
	}
	var groups [][]batchDVPG
	groupIndex := make(map[scope]int)
	for _, key := range slices.Sorted(maps.Keys(members)) {
		member := members[key]
		conversion := member.conversion
		// A single workflow cannot correlate several PortSettings on the same
		// Subnet to source DVPGs. Keep those DVPGs in separate workflows.
		if countBySubnet[conversion.SubnetPath] > 1 {
			groups = append(groups, []batchDVPG{member})
			continue
		}
		key := scope{conversion.VCenterUUID, *conversion.Workflow.VdsRef, *conversion.Workflow.VpcPath}
		index, found := groupIndex[key]
		if !found {
			index = len(groups)
			groupIndex[key] = index
			groups = append(groups, nil)
		}
		groups[index] = append(groups[index], member)
	}
	return groups
}

func (p Preparer) publish(ctx context.Context, mapping Mapping) (bool, error) {
	link, err := p.Publisher.Reconcile(ctx, mapping)
	if err != nil || link == nil || link.GetGeneration() == 0 {
		return false, err
	}
	status, _, err := unstructured.NestedMap(link.Object, "status")
	if err != nil {
		return false, err
	}
	var observed struct {
		Conditions []metav1.Condition `json:"conditions"`
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(status, &observed); err != nil {
		return false, err
	}
	condition := meta.FindStatusCondition(observed.Conditions, "Ready")
	return condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == link.GetGeneration(), nil
}
