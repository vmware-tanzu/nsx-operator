// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	vapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/nsxworkflow"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

type conversionWorkflows struct {
	current model.DvpgToSubnetWorkflow
	puts    []string
	missing error
}

func (f *conversionWorkflows) GetStatus(_ context.Context, workflowID string) (model.DvpgToSubnetWorkflow, error) {
	if ptr.Deref(f.current.Id, "") != workflowID {
		if f.missing != nil {
			return model.DvpgToSubnetWorkflow{}, f.missing
		}
		return model.DvpgToSubnetWorkflow{}, &vapierrors.NotFound{}
	}
	return f.current, nil
}

func TestConverterHandlesValueNotFound(t *testing.T) {
	for _, tagged := range []bool{false, true} {
		workflows := &conversionWorkflows{missing: fmt.Errorf("wrapped: %w", vapierrors.NotFound{})}
		settings := &conversionSettings{tagged: tagged, path: targetPath + "/port-settings/dvpg-1"}
		linkedPath := ""
		if tagged {
			linkedPath = settings.path
		}
		result, err := (&Converter{Workflows: workflows, PortSettings: settings}).reconcile(context.Background(), conversionRequest(), linkedPath)
		require.NoError(t, err)
		if tagged {
			require.Equal(t, settings.path, result.PortSettingPath)
			require.Empty(t, workflows.puts)
		} else {
			require.Equal(t, []string{nsxworkflow.DesiredStatePlan}, workflows.puts)
		}
	}
}

func TestConverterReusesVerifiedTaggedPortSetting(t *testing.T) {
	workflows := &conversionWorkflows{}
	settings := &conversionSettings{tagged: true, path: targetPath + "/port-settings/dvpg-1"}
	result, err := (&Converter{Workflows: workflows, PortSettings: settings}).Reconcile(context.Background(), conversionRequest())
	require.NoError(t, err)
	require.Equal(t, settings.path, result.PortSettingPath)
	require.Empty(t, workflows.puts)
}

func (f *conversionWorkflows) Put(_ context.Context, workflow model.DvpgToSubnetWorkflow) error {
	f.current = workflow
	f.puts = append(f.puts, *workflow.DesiredState)
	if *workflow.DesiredState == nsxworkflow.DesiredStateConversion {
		return errors.New("response lost after conversion was submitted")
	}
	return nil
}

type conversionSettings struct {
	path      string
	tagged    bool
	unindexed bool
	writes    int
}

func (s *conversionSettings) Find(context.Context, model.Tag) ([]model.VpcSubnetPortSetting, error) {
	if !s.tagged || s.unindexed {
		return nil, nil
	}
	return []model.VpcSubnetPortSetting{{Path: &s.path}}, nil
}

func (s *conversionSettings) EnsureTag(_ context.Context, path, _ string, _ model.Tag, write bool) (bool, error) {
	if path != s.path {
		return false, errors.New("unexpected PortSetting")
	}
	if !s.tagged && write {
		s.tagged = true
		s.writes++
		return false, nil
	}
	return s.tagged, nil
}

func conversionRequest() DVPGConversion {
	return DVPGConversion{VCenterUUID: "vc-1", PortGroupID: "dvportgroup-1", SubnetPath: targetPath,
		Workflow: model.DvpgToSubnetWorkflow{
			VpcPath: ptr.To("/orgs/default/projects/workload/vpcs/target"), VdsRef: ptr.To("cm-1:dvs-1"),
			DvpgSpec: []model.DvpgToSubnetDvpgSpec{{DvpgRef: ptr.To("cm-1:dvportgroup-1"),
				SubnetConfig: &model.DvpgToSubnetConfig{SubnetId: ptr.To("vlan-120")},
				DistributedVlanConnectionConfig: &model.DvpgToSubnetDistributedVlanConnectionConfig{
					DistributedVlanConnectionId: ptr.To("dvc-1"),
				},
			}},
		},
	}
}

func TestConverterRecoversLostConversionResponseAndReusesTag(t *testing.T) {
	ctx := context.Background()
	workflows := &conversionWorkflows{}
	settings := &conversionSettings{path: targetPath + "/port-settings/dvpg-1"}
	converter := Converter{Workflows: workflows, PortSettings: settings}
	request := conversionRequest()
	first, err := converter.Reconcile(ctx, request)
	require.NoError(t, err)
	require.NotEmpty(t, first.WorkflowID)
	require.Empty(t, first.PortSettingPath)
	require.Equal(t, []string{nsxworkflow.DesiredStatePlan}, workflows.puts)

	workflows.current.Revision = ptr.To(int64(2))
	workflows.current.ConversionPayload = &model.OrgRoot{}
	workflows.current.WorkflowState = &model.DvpgToSubnetWorkflowState{Status: ptr.To("SUCCESS")}
	_, err = converter.Reconcile(ctx, request)
	require.ErrorContains(t, err, "response lost")
	// A fresh process sees the existing conversion before deciding to write.
	restarted := Converter{Workflows: workflows, PortSettings: settings}
	pending, err := restarted.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Equal(t, first.WorkflowID, pending.WorkflowID)
	require.Empty(t, pending.PortSettingPath)

	workflows.current.WorkflowState = &model.DvpgToSubnetWorkflowState{Status: ptr.To("SUCCESS"), MigrationStatus: &model.DvpgToSubnetMigrationStatus{
		NsxObject: []model.DvpgToSubnetNsxObjectMigrationStatus{{PolicyPath: &settings.path, ResourceType: ptr.To("PortConfig"), State: ptr.To("COMPLETED")}},
	}}
	_, err = restarted.Reconcile(ctx, request)
	require.NoError(t, err)
	reused, err := restarted.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Equal(t, settings.path, reused.PortSettingPath)
	require.Equal(t, 1, settings.writes)
	require.Equal(t, []string{nsxworkflow.DesiredStatePlan, nsxworkflow.DesiredStateConversion}, workflows.puts)
}

func TestConverterRejectsTaggedSettingOnAnotherSubnet(t *testing.T) {
	workflows := &conversionWorkflows{}
	settings := &conversionSettings{tagged: true, path: targetPath + "-different/port-settings/dvpg-1"}
	converter := Converter{Workflows: workflows, PortSettings: settings}
	_, err := converter.Reconcile(context.Background(), conversionRequest())
	require.ErrorContains(t, err, "outside expected Subnet")
	require.Empty(t, workflows.puts)
}

func TestPreparerWaitsForCurrentLinkReadiness(t *testing.T) {
	ctx := context.Background()
	dvpg := conversionRequest()
	source := testSourceVDN(t, "source", "source-uid", dvpg.PortGroupID)
	subnet := &vpc.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "staging-alias", Namespace: StagingNamespace,
			Annotations: map[string]string{nsx.AnnotationAssociatedResource: "workload:target:vlan-120"}},
		Status: vpc.SubnetStatus{Shared: true, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}},
	}
	publisher, kube, _ := testPublisher(t, source, subnet)
	settings := &conversionSettings{tagged: true, path: targetPath + "/port-settings/dvpg-1"}
	preparer := Preparer{Publisher: publisher, Converter: &Converter{Workflows: &conversionWorkflows{}, PortSettings: settings}}
	plan := VDNPlan{SourceName: source.GetName(), SourceUID: source.GetUID(), DVPGs: []DVPGConversion{dvpg}}
	link, err := newLink(Mapping{SourceName: source.GetName(), SourceUID: source.GetUID(), SubnetPath: targetPath,
		PortSettings: map[string]string{dvpg.PortGroupID: settings.path}})
	require.NoError(t, err)
	require.NoError(t, kube.Create(ctx, link))
	pending, err := preparer.Reconcile(ctx, plan)
	require.NoError(t, err)
	require.False(t, pending.Ready)

	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(link), link))
	link.SetGeneration(2)
	conditions := []any{map[string]any{"type": "Ready", "status": "True", "observedGeneration": int64(1)}}
	require.NoError(t, unstructured.SetNestedSlice(link.Object, conditions, "status", "conditions"))
	require.NoError(t, kube.Update(ctx, link))
	pending, err = preparer.Reconcile(ctx, plan)
	require.NoError(t, err)
	require.False(t, pending.Ready)
	conditions[0].(map[string]any)["observedGeneration"] = int64(2)
	require.NoError(t, unstructured.SetNestedSlice(link.Object, conditions, "status", "conditions"))
	require.NoError(t, kube.Update(ctx, link))
	ready, err := preparer.Reconcile(ctx, plan)
	require.NoError(t, err)
	require.True(t, ready.Ready)
}

func TestPreparerChecksStagingCapacityBeforeConversion(t *testing.T) {
	ctx := context.Background()
	dvpg := conversionRequest()
	source := testSourceVDN(t, "source", "source-uid", dvpg.PortGroupID)
	publisher, kube, staging := testPublisher(t, source)
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(staging), staging))
	shares := make([]any, maxStagingShares)
	for i := range shares {
		shares[i] = map[string]any{"path": fmt.Sprintf("%s-%d", targetPath, i)}
	}
	require.NoError(t, unstructured.SetNestedSlice(staging.Object, shares, "spec", "networking", "vpcNetworkConfig", "sharedSubnets"))
	require.NoError(t, kube.Update(ctx, staging))

	workflows := &conversionWorkflows{}
	preparer := Preparer{Publisher: publisher, Converter: &Converter{Workflows: workflows, PortSettings: &conversionSettings{}}}
	plan := VDNPlan{SourceName: source.GetName(), SourceUID: source.GetUID(), DVPGs: []DVPGConversion{dvpg}}
	_, err := preparer.Reconcile(ctx, plan)
	require.ErrorContains(t, err, "sharedSubnets limit")
	require.Empty(t, workflows.puts)

	require.NoError(t, publisher.ensureShare(ctx, targetPath+"-0"), "existing shares can be reused at capacity")
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(staging), staging))
	require.Equal(t, shares, subnetShares(t, staging))
}

func TestConverterChecksExistingWorkflowBeforeReusingTag(t *testing.T) {
	ctx := context.Background()
	request := conversionRequest()
	workflows := &conversionWorkflows{}
	settings := &conversionSettings{path: targetPath + "/port-settings/dvpg-1"}
	converter := Converter{Workflows: workflows, PortSettings: settings}
	result, err := converter.Reconcile(ctx, request)
	require.NoError(t, err)
	workflows.current.DesiredState = ptr.To(nsxworkflow.DesiredStateConversion)
	workflows.current.WorkflowState = &model.DvpgToSubnetWorkflowState{Status: ptr.To("RUNNING")}
	settings.tagged = true
	pending, err := converter.Reconcile(ctx, request)
	require.NoError(t, err)
	require.Equal(t, result.WorkflowID, pending.WorkflowID)
	require.Empty(t, pending.PortSettingPath)

	workflowPath := targetPath + "/port-settings/other"
	workflows.current.WorkflowState = &model.DvpgToSubnetWorkflowState{Status: ptr.To("SUCCESS"), MigrationStatus: &model.DvpgToSubnetMigrationStatus{
		NsxObject: []model.DvpgToSubnetNsxObjectMigrationStatus{{PolicyPath: &workflowPath, ResourceType: ptr.To("PortConfig"), State: ptr.To("COMPLETED")}},
	}}
	_, err = converter.Reconcile(ctx, request)
	require.ErrorContains(t, err, "but workflow")
	require.Equal(t, []string{nsxworkflow.DesiredStatePlan}, workflows.puts)
}

func TestPreparerRejectsMixedDVCBeforeAnyConversion(t *testing.T) {
	first, second := conversionRequest(), conversionRequest()
	second.PortGroupID = "dvportgroup-2"
	second.Workflow.DvpgSpec[0].DvpgRef = ptr.To("cm-1:dvportgroup-2")
	second.Workflow.DvpgSpec[0].DistributedVlanConnectionConfig.DistributedVlanConnectionId = ptr.To("dvc-2")
	source := testSourceVDN(t, "multi", "source-uid", first.PortGroupID, second.PortGroupID)
	publisher, _, _ := testPublisher(t, source)
	workflows := &conversionWorkflows{}
	preparer := Preparer{Publisher: publisher, Converter: &Converter{Workflows: workflows, PortSettings: &conversionSettings{}}}
	_, err := preparer.Reconcile(context.Background(), VDNPlan{SourceName: source.GetName(), SourceUID: source.GetUID(),
		DVPGs: []DVPGConversion{first, second}})
	require.ErrorContains(t, err, "requires one DVC")
	require.Empty(t, workflows.puts)
}

type settingsByDVPG map[string]*conversionSettings

func (s settingsByDVPG) Find(ctx context.Context, tag model.Tag) ([]model.VpcSubnetPortSetting, error) {
	return s[*tag.Tag].Find(ctx, tag)
}

func (s settingsByDVPG) EnsureTag(ctx context.Context, path, dvc string, tag model.Tag, write bool) (bool, error) {
	return s[*tag.Tag].EnsureTag(ctx, path, dvc, tag, write)
}

func TestPreparerReusesTaggedDVPGBeforeConvertingNext(t *testing.T) {
	ctx := context.Background()
	first, second := conversionRequest(), conversionRequest()
	second.PortGroupID = "dvportgroup-2"
	second.Workflow.DvpgSpec[0].DvpgRef = ptr.To("cm-1:dvportgroup-2")
	source := testSourceVDN(t, "multi", "source-uid", first.PortGroupID, second.PortGroupID)
	subnet := &vpc.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "staging-alias", Namespace: StagingNamespace,
			Annotations: map[string]string{nsx.AnnotationAssociatedResource: "workload:target:vlan-120"}},
		Status: vpc.SubnetStatus{Shared: true, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}},
	}
	publisher, _, _ := testPublisher(t, source, subnet)
	settings := settingsByDVPG{
		"vc-1:dvportgroup-1": {path: targetPath + "/port-settings/first", tagged: true},
		"vc-1:dvportgroup-2": {path: targetPath + "/port-settings/second"},
	}
	workflows := &conversionWorkflows{}
	plan := VDNPlan{SourceName: source.GetName(), SourceUID: source.GetUID(), DVPGs: []DVPGConversion{first, second}}
	preparer := Preparer{Publisher: publisher, Converter: &Converter{Workflows: workflows, PortSettings: settings}}
	_, err := preparer.Reconcile(ctx, plan)
	require.NoError(t, err)
	require.Equal(t, []string{nsxworkflow.DesiredStatePlan}, workflows.puts)
}

func TestPreparerVerifiesPublishedMappingBeforeConversion(t *testing.T) {
	ctx := context.Background()
	dvpg := conversionRequest()
	source := testSourceVDN(t, "source", "source-uid", dvpg.PortGroupID)
	plan := VDNPlan{SourceName: source.GetName(), SourceUID: source.GetUID(), DVPGs: []DVPGConversion{dvpg}}

	t.Run("conflicting Subnet blocks NSX writes", func(t *testing.T) {
		other := targetPath + "-other"
		link, err := newLink(Mapping{SourceName: plan.SourceName, SourceUID: plan.SourceUID, SubnetPath: other,
			PortSettings: map[string]string{dvpg.PortGroupID: other + "/port-settings/dvpg-1"}})
		require.NoError(t, err)
		publisher, _, _ := testPublisher(t, source, link)
		workflows := &conversionWorkflows{}
		preparer := Preparer{Publisher: publisher, Converter: &Converter{Workflows: workflows, PortSettings: &conversionSettings{}}}

		_, err = preparer.Reconcile(ctx, plan)
		require.ErrorContains(t, err, "conflicts with the mapping")
		require.Empty(t, workflows.puts)
	})

	t.Run("direct read reuses a published setting while search lags", func(t *testing.T) {
		path := targetPath + "/port-settings/dvpg-1"
		link, err := newLink(Mapping{SourceName: plan.SourceName, SourceUID: plan.SourceUID, SubnetPath: targetPath,
			PortSettings: map[string]string{dvpg.PortGroupID: path}})
		require.NoError(t, err)
		publisher, kube, staging := testPublisher(t, source, link)
		workflows := &conversionWorkflows{}
		settings := &conversionSettings{path: path, tagged: true, unindexed: true}
		preparer := Preparer{Publisher: publisher, Converter: &Converter{Workflows: workflows, PortSettings: settings}}

		// A committed conversion may have no remaining base workflow.
		_, err = preparer.Reconcile(ctx, plan)
		require.NoError(t, err)
		require.Empty(t, workflows.puts)
		require.Zero(t, settings.writes)
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(staging), staging))
		require.Contains(t, subnetShares(t, staging), map[string]any{"path": targetPath})
	})
}

func TestConverterUsesRecordedWorkflowID(t *testing.T) {
	request := conversionRequest()
	request.Workflow.Id = ptr.To("recorded-workflow")
	workflows := &conversionWorkflows{}
	converter := &Converter{Workflows: workflows, PortSettings: &conversionSettings{}}
	result, err := converter.Reconcile(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, "recorded-workflow", result.WorkflowID)
	require.Equal(t, "recorded-workflow", *workflows.current.Id)
	_, err = converter.Reconcile(context.Background(), request)
	require.NoError(t, err)
	require.Len(t, workflows.puts, 1)
}

func TestDefaultedWorkflowRequiresMatchingPlanPayload(t *testing.T) {
	request := conversionRequest()
	request.DVCID = "dvc-1"
	request.Workflow.Id = ptr.To("recorded")
	request.Workflow.DvpgSpec[0].SubnetConfig = nil
	request.Workflow.DvpgSpec[0].DistributedVlanConnectionConfig = nil
	resource := func(kind, path string) *data.StructValue {
		return data.NewStructValue(kind, map[string]data.DataValue{"resource_type": data.NewStringValue(kind), "path": data.NewStringValue(path)})
	}
	subnet := resource("VpcSubnet", request.SubnetPath)
	dvc := resource("DistributedVlanConnection", "/infra/distributed-vlan-connections/dvc-1")
	root := &model.OrgRoot{Children: []*data.StructValue{subnet, dvc}}
	require.NoError(t, request.checkReviewedPlan(root))
	require.Error(t, request.checkReviewedPlan(&model.OrgRoot{Children: []*data.StructValue{subnet}}))
	require.Error(t, request.checkReviewedPlan(&model.OrgRoot{Children: []*data.StructValue{subnet, dvc, dvc}}))
	workflow := &conversionWorkflows{}
	_, err := (&Converter{Workflows: workflow, PortSettings: &conversionSettings{}}).Reconcile(context.Background(), request)
	require.ErrorContains(t, err, "reviewed PLAN workflow recorded is missing")
	require.Empty(t, workflow.puts)
}
