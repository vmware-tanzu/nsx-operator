/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/nsxworkflow"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/vdnmapping"
)

type namespaceMappingGroupKey struct{ vcenter, vds, vpc string }

// prepareGroupedMappings reuses a persisted per-VDN handle for a compatible
// group. Other validation handles remain recorded for cleanup. A group PLAN
// is submitted before any of its members can enter conversion.
func (p NamespaceMappingPreparer) prepareGroupedMappings(ctx context.Context, req Request, batch *api.NamespaceNetworkTransition, plans []vdnmapping.VDNPlan, saved map[string]model.DvpgToSubnetWorkflow) (bool, error) {
	if p.Preparer.Converter == nil || p.Preparer.Converter.PortSettings == nil {
		return false, fmt.Errorf("mapping converter and PortSetting client are required")
	}
	// Count physical DVPGs, not aliases of the same DVPG.
	subnetMembers := map[string]map[string]bool{}
	representatives := map[string]int{}
	for i, plan := range plans {
		c := plan.DVPGs[0]
		backing := c.VCenterUUID + ":" + c.PortGroupID
		if index, ok := representatives[backing]; !ok {
			representatives[backing] = i
		} else if !compatibleAlias(plans[index].DVPGs[0], c) {
			return false, fmt.Errorf("source DVPG %s has conflicting approved conversion plans", backing)
		}
		if subnetMembers[c.SubnetPath] == nil {
			subnetMembers[c.SubnetPath] = map[string]bool{}
		}
		subnetMembers[c.SubnetPath][backing] = true
	}
	buckets := map[namespaceMappingGroupKey][]int{}
	for _, i := range representatives {
		c := plans[i].DVPGs[0]
		if len(subnetMembers[c.SubnetPath]) != 1 {
			continue
		}
		key := namespaceMappingGroupKey{c.VCenterUUID, ptr.Deref(c.Workflow.VdsRef, ""), ptr.Deref(c.Workflow.VpcPath, "")}
		buckets[key] = append(buckets[key], i)
	}
	keys := make([]namespaceMappingGroupKey, 0, len(buckets))
	for key := range buckets {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.vcenter != b.vcenter {
			return a.vcenter < b.vcenter
		}
		if a.vds != b.vds {
			return a.vds < b.vds
		}
		return a.vpc < b.vpc
	})
	for _, key := range keys {
		members := buckets[key]
		if len(members) < 2 {
			continue
		}
		sort.Slice(members, func(i, j int) bool { return plans[members[i]].SourceName < plans[members[j]].SourceName })
		primary := ptr.Deref(plans[members[0]].DVPGs[0].Workflow.Id, "")
		current, ok := saved[primary]
		if !ok {
			return false, fmt.Errorf("group workflow %s is not persisted", primary)
		}
		// Conversion already started under an older single-DVPG plan: recover that
		// operation first rather than changing its membership.
		grouped := len(current.DvpgSpec) > 1
		if !grouped && ptr.Deref(current.DesiredState, "") != nsxworkflow.DesiredStatePlan {
			continue
		}
		specs := make([]model.DvpgToSubnetDvpgSpec, 0, len(members))
		groupBackings := map[string]bool{}
		for _, i := range members {
			c := &plans[i].DVPGs[0]
			groupBackings[c.VCenterUUID+":"+c.PortGroupID] = true
			spec := c.Workflow.DvpgSpec[0]
			subnetID := strings.TrimPrefix(c.SubnetPath, key.vpc+"/subnets/")
			if spec.SubnetConfig == nil {
				spec.SubnetConfig = &model.DvpgToSubnetConfig{SubnetId: ptr.To(subnetID)}
			}
			if spec.DistributedVlanConnectionConfig == nil {
				spec.DistributedVlanConnectionConfig = &model.DvpgToSubnetDistributedVlanConnectionConfig{DistributedVlanConnectionId: ptr.To(c.DVCID)}
			}
			specs = append(specs, spec)
		}
		if !grouped {
			// Do not group a newly adopted setting or an in-flight member. It retains
			// its existing workflow so the group never steals a conversion already run.
			eligible := true
			for _, i := range members {
				c := plans[i].DVPGs[0]
				w := saved[ptr.Deref(c.Workflow.Id, "")]
				complete, err := nsxworkflow.PhaseComplete(w, nsxworkflow.DesiredStatePlan)
				if err != nil {
					return false, err
				}
				if !complete || w.Revision == nil {
					eligible = false
					break
				}
				tag, err := inspection.DVPGTag(c.VCenterUUID, c.PortGroupID)
				if err != nil {
					return false, err
				}
				settings, err := p.Preparer.Converter.PortSettings.Find(ctx, tag)
				if err != nil {
					return false, err
				}
				if len(settings) != 0 {
					eligible = false
					break
				}
			}
			if !eligible {
				continue
			}
			if err := checkNamespaceActionCheckpoint(ctx, p.Reader, batch, req.Generation, api.ActionExecute); err != nil {
				return false, err
			}
			var latest api.NamespaceNetworkTransition
			if err := p.Reader.Get(ctx, client.ObjectKeyFromObject(batch), &latest); err != nil {
				return false, err
			}
			if latest.Status == nil || !reflect.DeepEqual(latest.Status.EvaluationPreview, batch.Status.EvaluationPreview) {
				return false, fmt.Errorf("reviewed preview changed before grouped PLAN")
			}
			for _, plan := range plans {
				c := plan.DVPGs[0]
				if !groupBackings[c.VCenterUUID+":"+c.PortGroupID] {
					continue
				}
				if recordedWorkflowID(&latest.Status.TransitionStatus, plan.SourceName) != recordedWorkflowID(req.Status, plan.SourceName) {
					return false, fmt.Errorf("workflow identity for VDN %s changed before grouped PLAN", plan.SourceName)
				}
				var source unstructured.Unstructured
				source.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind("VSphereDistributedNetwork"))
				if err := p.Reader.Get(ctx, client.ObjectKey{Name: plan.SourceName}, &source); err != nil {
					return false, err
				}
				if source.GetUID() != plan.SourceUID || !source.GetDeletionTimestamp().IsZero() {
					return false, fmt.Errorf("source VDN %s changed before grouped PLAN", plan.SourceName)
				}
				ids, _, err := unstructured.NestedStringSlice(source.Object, "spec", "portGroupIDs")
				if err != nil {
					return false, err
				}
				if len(ids) == 0 {
					id, _, err := unstructured.NestedString(source.Object, "spec", "portGroupID")
					if err != nil {
						return false, err
					}
					ids = []string{id}
				}
				if len(ids) != 1 || ids[0] != plan.DVPGs[0].PortGroupID {
					return false, fmt.Errorf("source VDN %s backing changed before grouped PLAN", plan.SourceName)
				}
			}
			request := model.DvpgToSubnetWorkflow{Id: &primary, AutoCommit: ptr.To(false), VdsRef: ptr.To(key.vds), VpcPath: ptr.To(key.vpc), DesiredState: ptr.To(nsxworkflow.DesiredStatePlan), Revision: current.Revision, DvpgSpec: specs}
			if err := p.Workflows.Put(ctx, request); err != nil {
				return false, fmt.Errorf("submitting grouped PLAN %s: %w", primary, err)
			}
			return true, nil
		}
		if len(current.DvpgSpec) != len(specs) {
			return false, fmt.Errorf("group workflow %s has different membership", primary)
		}
		expected := map[string]model.DvpgToSubnetDvpgSpec{}
		for _, spec := range specs {
			expected[ptr.Deref(spec.DvpgRef, "")] = spec
		}
		for _, spec := range current.DvpgSpec {
			ref := ptr.Deref(spec.DvpgRef, "")
			want, ok := expected[ref]
			if !ok || spec.SubnetConfig == nil || spec.DistributedVlanConnectionConfig == nil || ptr.Deref(spec.SubnetConfig.SubnetId, "") != ptr.Deref(want.SubnetConfig.SubnetId, "") || ptr.Deref(spec.DistributedVlanConnectionConfig.DistributedVlanConnectionId, "") != ptr.Deref(want.DistributedVlanConnectionConfig.DistributedVlanConnectionId, "") {
				return false, fmt.Errorf("group workflow %s has incompatible DVPG %s", primary, ref)
			}
			delete(expected, ref)
		}
		if len(expected) != 0 {
			return false, fmt.Errorf("group workflow %s omits a DVPG", primary)
		}
		complete, err := nsxworkflow.PhaseComplete(current, ptr.Deref(current.DesiredState, ""))
		if err != nil {
			return false, err
		}
		if !complete && ptr.Deref(current.DesiredState, "") == nsxworkflow.DesiredStatePlan {
			return true, nil
		}
		// All grouped PLAN targets must match the approved individual previews.
		if err := checkGroupedMappingPlan(current.ConversionPayload, members, plans); err != nil {
			return false, err
		}
		for i := range plans {
			c := &plans[i].DVPGs[0]
			if !groupBackings[c.VCenterUUID+":"+c.PortGroupID] {
				continue
			}
			ref := ptr.Deref(c.Workflow.DvpgSpec[0].DvpgRef, "")
			for _, spec := range specs {
				if ptr.Deref(spec.DvpgRef, "") == ref {
					c.Workflow.DvpgSpec = []model.DvpgToSubnetDvpgSpec{spec}
					break
				}
			}
			c.Workflow.Id = ptr.To(primary)
		}
	}
	return false, nil
}

func checkGroupedMappingPlan(payload *model.OrgRoot, members []int, plans []vdnmapping.VDNPlan) error {
	resources, err := plannedNamespaceResources(payload)
	if err != nil {
		return err
	}
	subnets, dvcs := map[string]bool{}, map[string]bool{}
	for _, i := range members {
		c := plans[i].DVPGs[0]
		subnets[c.SubnetPath] = false
		dvcs["/infra/distributed-vlan-connections/"+c.DVCID] = false
	}
	for _, resource := range resources {
		var expected map[string]bool
		switch resource.Kind {
		case "Subnet":
			expected = subnets
		case "DVC":
			expected = dvcs
		default:
			continue
		}
		if _, ok := expected[resource.Path]; !ok {
			return fmt.Errorf("grouped PLAN contains unapproved %s %q", resource.Kind, resource.Path)
		}
		expected[resource.Path] = true
	}
	for path, seen := range subnets {
		if !seen {
			return fmt.Errorf("grouped PLAN omits approved Subnet %s", path)
		}
	}
	for path, seen := range dvcs {
		if !seen {
			return fmt.Errorf("grouped PLAN omits approved DVC %s", path)
		}
	}
	return nil
}

// compatibleAlias prevents regrouping from discarding an alias's target or
// explicitly specified conversion options. Missing ID-only configuration and
// its equivalent explicit form are the same after a grouped PLAN.
func compatibleAlias(a, b vdnmapping.DVPGConversion) bool {
	if a.SubnetPath != b.SubnetPath || a.DVCID != b.DVCID || ptr.Deref(a.Workflow.VdsRef, "") != ptr.Deref(b.Workflow.VdsRef, "") || ptr.Deref(a.Workflow.VpcPath, "") != ptr.Deref(b.Workflow.VpcPath, "") {
		return false
	}
	left, right := a.Workflow.DvpgSpec[0], b.Workflow.DvpgSpec[0]
	if ptr.Deref(left.DvpgRef, "") != ptr.Deref(right.DvpgRef, "") {
		return false
	}
	ls, rs := model.DvpgToSubnetConfig{}, model.DvpgToSubnetConfig{}
	if left.SubnetConfig != nil {
		ls = *left.SubnetConfig
	}
	if right.SubnetConfig != nil {
		rs = *right.SubnetConfig
	}
	ls.SubnetId = nil
	rs.SubnetId = nil
	ld, rd := model.DvpgToSubnetDistributedVlanConnectionConfig{}, model.DvpgToSubnetDistributedVlanConnectionConfig{}
	if left.DistributedVlanConnectionConfig != nil {
		ld = *left.DistributedVlanConnectionConfig
	}
	if right.DistributedVlanConnectionConfig != nil {
		rd = *right.DistributedVlanConnectionConfig
	}
	ld.DistributedVlanConnectionId = nil
	rd.DistributedVlanConnectionId = nil
	return reflect.DeepEqual(ls, rs) && reflect.DeepEqual(ld, rd)
}
