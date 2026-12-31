/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/vdnmapping"
)

// NamespaceMappingPreparer binds mapping inputs to the reviewed target and the
// workflow identity already persisted by the namespace transition.
type NamespaceMappingPreparer struct {
	Reader    client.Reader
	Workflows vdnmapping.WorkflowClient
	Preparer  vdnmapping.Preparer
}

func (p NamespaceMappingPreparer) PrepareAndCheckLinks(ctx context.Context, req Request, batch *api.NamespaceNetworkTransition) (bool, string, error) {
	current, err := validateNamespaceExecuteRequest(req)
	if err != nil {
		return false, "", err
	}
	if current != batch || p.Reader == nil || p.Workflows == nil || batch.Status.EvaluationPreview == nil {
		return false, "", fmt.Errorf("mapping requires the current batch, reviewed preview, API reader and workflow client")
	}
	if err := checkNamespaceActionCheckpoint(ctx, p.Reader, batch, req.Generation, api.ActionExecute); err != nil {
		return false, "", err
	}
	var live api.NamespaceNetworkTransition
	if err := p.Reader.Get(ctx, client.ObjectKeyFromObject(batch), &live); err != nil {
		return false, "", err
	}
	if live.Status == nil || !reflect.DeepEqual(live.Status.EvaluationPreview, batch.Status.EvaluationPreview) {
		return false, "", fmt.Errorf("namespace mapping preview changed before conversion")
	}
	planCondition := meta.FindStatusCondition(live.Status.Conditions, "NamespaceTargetPlanReady")
	if planCondition == nil || planCondition.Status != metav1.ConditionTrue || planCondition.ObservedGeneration != req.Generation {
		return false, "waiting for the persisted target PLAN checkpoint", nil
	}
	networks, err := batchSourceNetworks(req)
	if err != nil {
		return false, "", err
	}
	plans := make([]vdnmapping.VDNPlan, 0, len(networks))
	// Networks are sorted by VDN name. Select the same already-persisted
	// handle for aliases of one physical DVPG on every reconciliation.
	workflowByBacking := make(map[string]string)
	savedWorkflows := make(map[string]model.DvpgToSubnetWorkflow)
	for _, network := range networks {
		preview := namespaceNetworkPreview(batch.Status.EvaluationPreview.Networks, network.VDNName)
		if preview == nil {
			return false, "", fmt.Errorf("VDN %s has no reviewed target", network.VDNName)
		}
		subnet := targetResource(*preview, "Subnet")
		vpc := targetResource(*preview, "VPC")
		if subnet == nil || vpc == nil || subnet.Path == "" || vpc.Path == "" || !strings.HasPrefix(subnet.Path, vpc.Path+"/subnets/") {
			return false, "waiting for an authoritative target VPC and Subnet", nil
		}
		if err := validatePlannedResourcePath(*subnet, req.Stage1Transition.Status.TargetNSXProjectPath, vpc.Path); err != nil {
			return false, "", err
		}
		id := recordedWorkflowID(req.Status, network.VDNName)
		if id == "" || live.Status == nil || recordedWorkflowID(&live.Status.TransitionStatus, network.VDNName) != id {
			return false, "", fmt.Errorf("VDN %s has no persisted workflow identity", network.VDNName)
		}
		saved, err := p.Workflows.GetStatus(ctx, id)
		if err != nil {
			return false, "", fmt.Errorf("reading workflow %s: %w", id, err)
		}
		savedWorkflows[id] = saved
		if ptr.Deref(saved.Id, "") != id || ptr.Deref(saved.VdsRef, "") != network.VDSRef || ptr.Deref(saved.VpcPath, "") != vpc.Path || ptr.Deref(saved.AutoCommit, false) {
			return false, "", fmt.Errorf("workflow %s does not match reviewed VDN %s", id, network.VDNName)
		}
		var source unstructured.Unstructured
		source.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind("VSphereDistributedNetwork"))
		if err := p.Reader.Get(ctx, client.ObjectKey{Name: network.VDNName}, &source); err != nil {
			return false, "", err
		}
		if source.GetUID() == "" || !source.GetDeletionTimestamp().IsZero() {
			return false, "", fmt.Errorf("VDN %s has no live identity", network.VDNName)
		}
		// The design supports one backing DVPG per source VDN. The shared
		// workflow may contain additional DVPGs from other VDNs.
		if len(network.DVPGRefs) != 1 {
			return false, "", fmt.Errorf("VDN %s requires one source DVPG", network.VDNName)
		}
		ref := network.DVPGRefs[0]
		var spec model.DvpgToSubnetDvpgSpec
		foundSpec := false
		for _, candidate := range saved.DvpgSpec {
			if ptr.Deref(candidate.DvpgRef, "") == ref {
				if foundSpec {
					return false, "", fmt.Errorf("workflow %s repeats source DVPG %s", id, ref)
				}
				spec, foundSpec = candidate, true
			}
		}
		if !foundSpec {
			return false, "", fmt.Errorf("workflow %s has a different source DVPG", id)
		}
		_, portGroup, ok := strings.Cut(ref, ":")
		if !ok || portGroup == "" {
			return false, "", fmt.Errorf("invalid DVPG reference %q", ref)
		}
		vcenter := ""
		for _, backing := range network.Backings {
			if backing.PortGroupID == portGroup {
				if vcenter != "" && vcenter != backing.VCenterUUID {
					return false, "", fmt.Errorf("ambiguous vCenter for %s", ref)
				}
				vcenter = backing.VCenterUUID
			}
		}
		if vcenter == "" {
			return false, "", fmt.Errorf("VDN %s has no physical identity for %s", network.VDNName, ref)
		}
		dvc := targetResource(*preview, "DVC")
		if dvc == nil || dvc.Path == "" {
			return false, "waiting for NSX PLAN to identify the target DVC", nil
		}
		if err := validatePlannedResourcePath(*dvc, req.Stage1Transition.Status.TargetNSXProjectPath, vpc.Path); err != nil {
			return false, "", err
		}
		dvcID := strings.TrimPrefix(dvc.Path, "/infra/distributed-vlan-connections/")
		if spec.SubnetConfig == nil || spec.DistributedVlanConnectionConfig == nil {
			// PLAN permits omitted per-DVPG configuration. In that case its
			// payload, not invented defaults, must identify the reviewed objects.
			if saved.ConversionPayload == nil {
				return false, "waiting for NSX PLAN to identify the target Subnet and DVC", nil
			}
			planResources, err := plannedNamespaceResources(saved.ConversionPayload)
			if err != nil {
				return false, "", err
			}
			matchedSubnet, matchedDVC := false, false
			for _, resource := range planResources {
				switch resource.Kind {
				case "Subnet":
					if resource.Path == subnet.Path {
						matchedSubnet = true
					} else if len(saved.DvpgSpec) == 1 {
						return false, "", fmt.Errorf("workflow %s has an ambiguous target Subnet", id)
					}
				case "DVC":
					if resource.Path == dvc.Path {
						matchedDVC = true
					} else if len(saved.DvpgSpec) == 1 {
						return false, "", fmt.Errorf("workflow %s has an ambiguous target DVC", id)
					}
				}
			}
			if !matchedSubnet || !matchedDVC {
				return false, "waiting for NSX PLAN to identify the target Subnet and DVC", nil
			}
		}
		if spec.SubnetConfig != nil && ptr.Deref(spec.SubnetConfig.SubnetId, "") != strings.TrimPrefix(subnet.Path, vpc.Path+"/subnets/") {
			return false, "", fmt.Errorf("workflow %s targets a different Subnet", id)
		}
		if spec.DistributedVlanConnectionConfig != nil && ptr.Deref(spec.DistributedVlanConnectionConfig.DistributedVlanConnectionId, "") != dvcID {
			return false, "", fmt.Errorf("workflow %s targets a different DVC", id)
		}
		backing := vcenter + ":" + portGroup
		conversionID, found := workflowByBacking[backing]
		if !found {
			conversionID = id
			workflowByBacking[backing] = id
		}
		workflow := model.DvpgToSubnetWorkflow{Id: &conversionID, VdsRef: saved.VdsRef, VpcPath: saved.VpcPath, DvpgSpec: []model.DvpgToSubnetDvpgSpec{spec}}
		plans = append(plans, vdnmapping.VDNPlan{SourceName: network.VDNName, SourceUID: source.GetUID(), DVPGs: []vdnmapping.DVPGConversion{{VCenterUUID: vcenter, PortGroupID: portGroup, SubnetPath: subnet.Path, DVCID: dvcID, Workflow: workflow}}})
	}
	waiting, err := p.prepareGroupedMappings(ctx, req, batch, plans, savedWorkflows)
	if err != nil {
		return false, "", err
	}
	if waiting {
		return false, "waiting for grouped NSX PLAN", nil
	}
	results, err := p.Preparer.ReconcileBatch(ctx, batch.UID, plans)
	if err != nil {
		return false, "", err
	}
	for _, plan := range plans {
		if !results[plan.SourceName].Ready {
			return false, "waiting for conversion and VDNSubnetLink readiness", nil
		}
	}
	return true, "", nil
}
