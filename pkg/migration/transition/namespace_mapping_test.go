/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/nsxworkflow"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/topology"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/vdnmapping"
)

type mappingWorkflowStub struct{ reads int }

func (s *mappingWorkflowStub) GetStatus(context.Context, string) (model.DvpgToSubnetWorkflow, error) {
	s.reads++
	return model.DvpgToSubnetWorkflow{}, nil
}
func (s *mappingWorkflowStub) Put(context.Context, model.DvpgToSubnetWorkflow) error {
	panic("unexpected workflow write")
}

func TestNamespaceMappingWaitsForReviewedTargetBeforeNSX(t *testing.T) {
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	batch.Status.ObservedGeneration = req.Generation
	batch.Status.Conditions = []metav1.Condition{{Type: "NamespaceTargetPlanReady", Status: metav1.ConditionTrue, ObservedGeneration: req.Generation}}
	batch.Status.EvaluationPreview = &api.NamespaceEvaluationPreview{Networks: []api.NamespaceNetworkPreview{{VDNName: "vdn"}}}
	req.NamespaceTopology = &topology.BatchSnapshot{Complete: true, Resources: []topology.ResourceIdentity{{ResourceType: topology.ResourceVDN, Key: "vdn", VDNName: "vdn"}}, SourceNetworks: []topology.SourceNetwork{{VDNName: "vdn", VDSRef: "cm:switch", DVPGRefs: []string{"cm:dvpg"}, DHCPKnown: true, Namespaces: []string{"tenant"}}}}
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(batch.DeepCopy()).Build()
	workflows := &mappingWorkflowStub{}
	gate := NamespaceMappingPreparer{Reader: reader, Workflows: workflows}
	ready, message, err := gate.PrepareAndCheckLinks(context.Background(), req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Contains(t, message, "target VPC and Subnet")
	require.Zero(t, workflows.reads)
}

type mappingWorkflows struct {
	current      map[string]model.DvpgToSubnetWorkflow
	puts         []model.DvpgToSubnetWorkflow
	loseResponse bool
}

func (w *mappingWorkflows) GetStatus(_ context.Context, id string) (model.DvpgToSubnetWorkflow, error) {
	value, ok := w.current[id]
	if !ok {
		return model.DvpgToSubnetWorkflow{}, fmt.Errorf("missing workflow %s", id)
	}
	return value, nil
}
func (w *mappingWorkflows) Put(_ context.Context, value model.DvpgToSubnetWorkflow) error {
	w.puts = append(w.puts, value)
	value.WorkflowState = nil
	w.current[*value.Id] = value
	if w.loseResponse {
		w.loseResponse = false
		return fmt.Errorf("response lost")
	}
	return nil
}

type mappingSettings struct{}

func (mappingSettings) Find(context.Context, model.Tag) ([]model.VpcSubnetPortSetting, error) {
	return nil, nil
}
func (mappingSettings) EnsureTag(context.Context, string, string, model.Tag, bool) (bool, error) {
	return true, nil
}

func TestNamespaceMappingSeparatesDVPGsSharingSubnet(t *testing.T) {
	ctx := context.Background()
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	batch.Status.ObservedGeneration = req.Generation
	batch.Status.Conditions = []metav1.Condition{{Type: "NamespaceTargetPlanReady", Status: metav1.ConditionTrue, ObservedGeneration: req.Generation}}
	batch.Status.EvaluationPreview = &api.NamespaceEvaluationPreview{}
	req.NamespaceTopology = &topology.BatchSnapshot{Complete: true}
	workflow := &mappingWorkflows{current: map[string]model.DvpgToSubnetWorkflow{}}
	vpcPath := "/orgs/default/projects/p/vpcs/target"
	subnetPath := vpcPath + "/subnets/subnet"
	dvcPath := "/infra/distributed-vlan-connections/dvc"
	resource := func(kind, path string) *data.StructValue {
		return data.NewStructValue(kind, map[string]data.DataValue{"resource_type": data.NewStringValue(kind), "path": data.NewStringValue(path)})
	}
	payload := &model.OrgRoot{Children: []*data.StructValue{resource("VpcSubnet", subnetPath), resource("DistributedVlanConnection", dvcPath)}}
	var objects []client.Object
	for _, item := range []struct{ vdn, dvpg, id string }{{"vdn-a", "dvpg-a", "workflow-a"}, {"vdn-b", "dvpg-b", "workflow-b"}, {"vdn-c", "dvpg-a", "workflow-c"}} {
		batch.Status.NSXWorkflows = append(batch.Status.NSXWorkflows, api.NSXWorkflowStatus{VDNName: item.vdn, WorkflowID: item.id})
		batch.Status.EvaluationPreview.Networks = append(batch.Status.EvaluationPreview.Networks, api.NamespaceNetworkPreview{VDNName: item.vdn, TargetResources: []api.NamespaceTargetResourcePreview{{Kind: "VPC", Decision: "Reuse", Path: vpcPath}, {Kind: "Subnet", Decision: "Create", Path: subnetPath}, {Kind: "DVC", Decision: "Create", Path: dvcPath}}})
		req.NamespaceTopology.Resources = append(req.NamespaceTopology.Resources, topology.ResourceIdentity{ResourceType: topology.ResourceVDN, Key: item.vdn, VDNName: item.vdn})
		req.NamespaceTopology.SourceNetworks = append(req.NamespaceTopology.SourceNetworks, topology.SourceNetwork{VDNName: item.vdn, VDSRef: "cm:switch", DVPGRefs: []string{"cm:" + item.dvpg}, DHCPKnown: true, Namespaces: []string{"tenant"}, Backings: []topology.SourceBacking{{VCenterUUID: "vc", PortGroupID: item.dvpg}}})
		source := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"portGroupID": item.dvpg}}}
		source.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind("VSphereDistributedNetwork"))
		source.SetName(item.vdn)
		source.SetUID(types.UID("uid-" + item.vdn))
		objects = append(objects, source)
		workflow.current[item.id] = model.DvpgToSubnetWorkflow{Id: ptr.To(item.id), VdsRef: ptr.To("cm:switch"), VpcPath: &vpcPath, DesiredState: ptr.To(nsxworkflow.DesiredStatePlan), Revision: ptr.To(int64(1)), ConversionPayload: payload, WorkflowState: &model.DvpgToSubnetWorkflowState{Status: ptr.To("SUCCESS")}, DvpgSpec: []model.DvpgToSubnetDvpgSpec{{DvpgRef: ptr.To("cm:" + item.dvpg)}}}
	}
	staging := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"networking": map[string]any{"vpcNetworkConfig": map[string]any{"vpc": vpcPath}}}}}
	staging.SetGroupVersionKind(schema.GroupVersionKind{Group: "iaas.vmware.com", Version: "v1alpha2", Kind: "SupervisorNamespace"})
	staging.SetName(vdnmapping.StagingNamespace)
	link := &unstructured.Unstructured{}
	link.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind("VDNSubnetLink"))
	objects = append(objects, batch.DeepCopy(), staging, link)
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, vpc.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	prep := vdnmapping.Preparer{Converter: &vdnmapping.Converter{Workflows: workflow, PortSettings: mappingSettings{}}, Publisher: vdnmapping.Publisher{Reader: kube, Writer: kube}}
	gate := NamespaceMappingPreparer{Reader: kube, Workflows: workflow, Preparer: prep}
	different := workflow.current["workflow-a"]
	different.ConversionPayload = &model.OrgRoot{Children: []*data.StructValue{resource("VpcSubnet", subnetPath), resource("DistributedVlanConnection", "/infra/distributed-vlan-connections/other")}}
	workflow.current["workflow-a"] = different
	_, _, err := gate.PrepareAndCheckLinks(ctx, req, batch)
	require.ErrorContains(t, err, "ambiguous target DVC")
	require.Empty(t, workflow.puts)
	different.ConversionPayload = payload
	workflow.current["workflow-a"] = different
	ready, _, err := gate.PrepareAndCheckLinks(ctx, req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Len(t, workflow.puts, 1)
	require.Equal(t, "workflow-a", *workflow.puts[0].Id)
	require.Equal(t, nsxworkflow.DesiredStateConversion, *workflow.puts[0].DesiredState)
	// A restarted reconciler must observe the first conversion as pending and
	// must not start the other DVPG on this subnet prematurely.
	gate.Preparer.Converter = &vdnmapping.Converter{Workflows: workflow, PortSettings: mappingSettings{}}
	ready, _, err = gate.PrepareAndCheckLinks(ctx, req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Len(t, workflow.puts, 1)

	completed := workflow.current["workflow-a"]
	path := subnetPath + "/port-settings/setting-a"
	completed.WorkflowState = &model.DvpgToSubnetWorkflowState{Status: ptr.To("SUCCESS"), MigrationStatus: &model.DvpgToSubnetMigrationStatus{NsxObject: []model.DvpgToSubnetNsxObjectMigrationStatus{{ResourceType: ptr.To("PortConfig"), PolicyPath: &path, State: ptr.To("COMPLETED")}}}}
	workflow.current["workflow-a"] = completed
	ready, _, err = gate.PrepareAndCheckLinks(ctx, req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Len(t, workflow.puts, 2)
	require.Equal(t, "workflow-b", *workflow.puts[1].Id)
	require.Equal(t, nsxworkflow.DesiredStateConversion, *workflow.puts[1].DesiredState)
	// The alias keeps its recorded validation handle for cleanup, while sharing
	// the first VDN's conversion instead of creating a second PortSetting.
	require.Equal(t, nsxworkflow.DesiredStatePlan, *workflow.current["workflow-c"].DesiredState)
}

func TestNamespaceMappingGroupsCompatibleDistinctSubnetsAndRecovers(t *testing.T) {
	ctx := context.Background()
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	batch.Status.ObservedGeneration = req.Generation
	batch.Status.NSXWorkflows = []api.NSXWorkflowStatus{{VDNName: "a", WorkflowID: "workflow-a"}, {VDNName: "b", WorkflowID: "workflow-b"}}
	vpcPath := "/orgs/default/projects/p/vpcs/target"
	workflow := &mappingWorkflows{current: map[string]model.DvpgToSubnetWorkflow{}}
	var plans []vdnmapping.VDNPlan
	var sources []client.Object
	for _, member := range []struct{ name, subnet, id string }{{"a", "subnet-a", "workflow-a"}, {"b", "subnet-b", "workflow-b"}} {
		ref := "cm:dvpg-" + member.name
		saved := model.DvpgToSubnetWorkflow{Id: ptr.To(member.id), DesiredState: ptr.To(nsxworkflow.DesiredStatePlan), VdsRef: ptr.To("cm:switch"), VpcPath: &vpcPath, Revision: ptr.To(int64(1)), WorkflowState: &model.DvpgToSubnetWorkflowState{Status: ptr.To("SUCCESS")}, DvpgSpec: []model.DvpgToSubnetDvpgSpec{{DvpgRef: &ref}}}
		workflow.current[member.id] = saved
		source := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"portGroupID": "dvpg-" + member.name}}}
		source.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind("VSphereDistributedNetwork"))
		source.SetName(member.name)
		source.SetUID(types.UID("uid-" + member.name))
		sources = append(sources, source)
		plans = append(plans, vdnmapping.VDNPlan{SourceName: member.name, SourceUID: source.GetUID(), DVPGs: []vdnmapping.DVPGConversion{{VCenterUUID: "vc", PortGroupID: "dvpg-" + member.name, SubnetPath: vpcPath + "/subnets/" + member.subnet, DVCID: "dvc-" + member.name, Workflow: model.DvpgToSubnetWorkflow{Id: ptr.To(member.id), VdsRef: saved.VdsRef, VpcPath: saved.VpcPath, DvpgSpec: saved.DvpgSpec}}}})
	}
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, vpc.AddToScheme(scheme))
	sources = append(sources, batch.DeepCopy())
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sources...).Build()
	gate := NamespaceMappingPreparer{Reader: kube, Workflows: workflow, Preparer: vdnmapping.Preparer{Converter: &vdnmapping.Converter{Workflows: workflow, PortSettings: mappingSettings{}}}}
	changed := sources[0].(*unstructured.Unstructured).DeepCopy()
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(changed), changed))
	require.NoError(t, unstructured.SetNestedField(changed.Object, "other-dvpg", "spec", "portGroupID"))
	require.NoError(t, kube.Update(ctx, changed))
	_, err := gate.prepareGroupedMappings(ctx, req, batch, plans, workflow.current)
	require.ErrorContains(t, err, "backing changed before grouped PLAN")
	require.Empty(t, workflow.puts)
	require.NoError(t, unstructured.SetNestedField(changed.Object, "dvpg-a", "spec", "portGroupID"))
	require.NoError(t, kube.Update(ctx, changed))
	workflow.loseResponse = true
	waiting, err := gate.prepareGroupedMappings(ctx, req, batch, plans, workflow.current)
	require.ErrorContains(t, err, "response lost")
	require.False(t, waiting)
	require.Len(t, workflow.puts, 1)
	require.Equal(t, "workflow-a", *workflow.puts[0].Id)
	require.Len(t, workflow.puts[0].DvpgSpec, 2)
	require.Equal(t, nsxworkflow.DesiredStatePlan, *workflow.puts[0].DesiredState)
	// Restart while the grouped PLAN is pending must not submit it again.
	waiting, err = gate.prepareGroupedMappings(ctx, req, batch, plans, workflow.current)
	require.NoError(t, err)
	require.True(t, waiting)
	require.Len(t, workflow.puts, 1)
	resource := func(kind, path string) *data.StructValue {
		return data.NewStructValue(kind, map[string]data.DataValue{"resource_type": data.NewStringValue(kind), "path": data.NewStringValue(path)})
	}
	grouped := workflow.current["workflow-a"]
	grouped.WorkflowState = &model.DvpgToSubnetWorkflowState{Status: ptr.To("SUCCESS")}
	grouped.ConversionPayload = &model.OrgRoot{Children: []*data.StructValue{resource("VpcSubnet", vpcPath+"/subnets/subnet-a"), resource("VpcSubnet", vpcPath+"/subnets/subnet-b"), resource("DistributedVlanConnection", "/infra/distributed-vlan-connections/dvc-a"), resource("DistributedVlanConnection", "/infra/distributed-vlan-connections/dvc-b")}}
	workflow.current["workflow-a"] = grouped
	waiting, err = gate.prepareGroupedMappings(ctx, req, batch, plans, workflow.current)
	require.NoError(t, err)
	require.False(t, waiting)
	require.Equal(t, "workflow-a", *plans[0].DVPGs[0].Workflow.Id)
	require.Equal(t, "workflow-a", *plans[1].DVPGs[0].Workflow.Id)
	require.Equal(t, "subnet-a", *plans[0].DVPGs[0].Workflow.DvpgSpec[0].SubnetConfig.SubnetId)
	require.Equal(t, "subnet-b", *plans[1].DVPGs[0].Workflow.DvpgSpec[0].SubnetConfig.SubnetId)
	// Exercise the real preparation gate with the completed grouped PLAN.
	batch.Status.Conditions = []metav1.Condition{{Type: "NamespaceTargetPlanReady", Status: metav1.ConditionTrue, ObservedGeneration: req.Generation}}
	batch.Status.EvaluationPreview = &api.NamespaceEvaluationPreview{}
	req.NamespaceTopology = &topology.BatchSnapshot{Complete: true}
	for _, member := range []string{"a", "b"} {
		subnet := vpcPath + "/subnets/subnet-" + member
		dvc := "/infra/distributed-vlan-connections/dvc-" + member
		batch.Status.EvaluationPreview.Networks = append(batch.Status.EvaluationPreview.Networks, api.NamespaceNetworkPreview{VDNName: member, TargetResources: []api.NamespaceTargetResourcePreview{{Kind: "VPC", Decision: "Reuse", Path: vpcPath}, {Kind: "Subnet", Decision: "Create", Path: subnet}, {Kind: "DVC", Decision: "Create", Path: dvc}}})
		req.NamespaceTopology.Resources = append(req.NamespaceTopology.Resources, topology.ResourceIdentity{ResourceType: topology.ResourceVDN, Key: member, VDNName: member})
		req.NamespaceTopology.SourceNetworks = append(req.NamespaceTopology.SourceNetworks, topology.SourceNetwork{VDNName: member, VDSRef: "cm:switch", DVPGRefs: []string{"cm:dvpg-" + member}, DHCPKnown: true, Namespaces: []string{"tenant"}, Backings: []topology.SourceBacking{{VCenterUUID: "vc", PortGroupID: "dvpg-" + member}}})
	}
	var live api.NamespaceNetworkTransition
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(batch), &live))
	live.Status = batch.Status.DeepCopy()
	require.NoError(t, kube.Update(ctx, &live))
	staging := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"networking": map[string]any{"vpcNetworkConfig": map[string]any{"vpc": vpcPath}}}}}
	staging.SetGroupVersionKind(schema.GroupVersionKind{Group: "iaas.vmware.com", Version: "v1alpha2", Kind: "SupervisorNamespace"})
	staging.SetName(vdnmapping.StagingNamespace)
	require.NoError(t, kube.Create(ctx, staging))
	secondary := workflow.current["workflow-b"]
	secondary.ConversionPayload = &model.OrgRoot{Children: []*data.StructValue{resource("VpcSubnet", vpcPath+"/subnets/subnet-b"), resource("DistributedVlanConnection", "/infra/distributed-vlan-connections/dvc-b")}}
	workflow.current["workflow-b"] = secondary
	gate.Preparer.Publisher = vdnmapping.Publisher{Reader: kube, Writer: kube}
	ready, _, err := gate.PrepareAndCheckLinks(ctx, req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Len(t, workflow.puts, 2)
	require.Equal(t, nsxworkflow.DesiredStateConversion, *workflow.puts[1].DesiredState)
	require.Equal(t, "workflow-a", *workflow.puts[1].Id)
	require.Len(t, workflow.puts[1].DvpgSpec, 2)
	gate.Preparer.Converter = &vdnmapping.Converter{Workflows: workflow, PortSettings: mappingSettings{}}
	ready, _, err = gate.PrepareAndCheckLinks(ctx, req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Len(t, workflow.puts, 2)
	// A grouped PLAN cannot silently substitute a different target.
	grouped.ConversionPayload.Children = grouped.ConversionPayload.Children[:3]
	workflow.current["workflow-a"] = grouped
	_, err = gate.prepareGroupedMappings(ctx, req, batch, plans, workflow.current)
	require.ErrorContains(t, err, "omits approved DVC")
}

func TestGroupedMappingAliasMustPreserveConversionOptions(t *testing.T) {
	vpcPath := "/orgs/default/projects/p/vpcs/v"
	request := vdnmapping.DVPGConversion{VCenterUUID: "vc", PortGroupID: "dvpg", SubnetPath: vpcPath + "/subnets/s", DVCID: "dvc", Workflow: model.DvpgToSubnetWorkflow{VdsRef: ptr.To("cm:switch"), VpcPath: &vpcPath, DvpgSpec: []model.DvpgToSubnetDvpgSpec{{DvpgRef: ptr.To("cm:dvpg")}}}}
	explicit := request
	explicit.Workflow.DvpgSpec = []model.DvpgToSubnetDvpgSpec{{DvpgRef: ptr.To("cm:dvpg"), SubnetConfig: &model.DvpgToSubnetConfig{SubnetId: ptr.To("s")}, DistributedVlanConnectionConfig: &model.DvpgToSubnetDistributedVlanConnectionConfig{DistributedVlanConnectionId: ptr.To("dvc")}}}
	require.True(t, compatibleAlias(request, explicit))
	explicit.Workflow.DvpgSpec[0].SubnetConfig.AccessMode = ptr.To("Public")
	require.False(t, compatibleAlias(request, explicit))
}
