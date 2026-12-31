// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	vapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/nsxworkflow"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

type groupWorkflows struct {
	current map[string]model.DvpgToSubnetWorkflow
	puts    []model.DvpgToSubnetWorkflow
}

func (f *groupWorkflows) GetStatus(_ context.Context, id string) (model.DvpgToSubnetWorkflow, error) {
	workflow, ok := f.current[id]
	if !ok {
		return model.DvpgToSubnetWorkflow{}, &vapierrors.NotFound{}
	}
	return workflow, nil
}

func (f *groupWorkflows) Put(_ context.Context, workflow model.DvpgToSubnetWorkflow) error {
	f.current[*workflow.Id] = workflow
	f.puts = append(f.puts, workflow)
	if *workflow.DesiredState == nsxworkflow.DesiredStateConversion {
		return errors.New("response lost")
	}
	return nil
}

func batchRequest(portGroup, switchID, vpc, subnet string) DVPGConversion {
	request := conversionRequest()
	request.PortGroupID = portGroup
	request.Workflow.VdsRef = ptr.To("cm-1:" + switchID)
	request.Workflow.VpcPath = ptr.To("/orgs/default/projects/workload/vpcs/" + vpc)
	request.SubnetPath = *request.Workflow.VpcPath + "/subnets/" + subnet
	request.Workflow.DvpgSpec[0].DvpgRef = ptr.To("cm-1:" + portGroup)
	request.Workflow.DvpgSpec[0].SubnetConfig.SubnetId = &subnet
	return request
}

func TestBatchPreparerDeduplicatesAndAttributesUnorderedResults(t *testing.T) {
	ctx := context.Background()
	a := batchRequest("dvportgroup-1", "dvs-1", "target", "a")
	b := batchRequest("dvportgroup-2", "dvs-1", "target", "b")
	reused := batchRequest("dvportgroup-3", "dvs-1", "target", "reused")
	requests := []DVPGConversion{a, b, a, reused}
	names := []string{"vdn-a", "vdn-b", "vdn-alias", "vdn-reused"}
	plans := make([]VDNPlan, 0, len(names))
	objects := make([]client.Object, 0)
	settings := settingsByDVPG{}
	for i, name := range names {
		request := requests[i]
		source := testSourceVDN(t, name, types.UID("uid-"+name), request.PortGroupID)
		plans = append(plans, VDNPlan{SourceName: name, SourceUID: source.GetUID(), DVPGs: []DVPGConversion{request}})
		objects = append(objects, source)
		if name == "vdn-alias" {
			continue
		}
		subnet, err := nsx.ConvertSubnetPathToAssociatedResource(request.SubnetPath)
		require.NoError(t, err)
		objects = append(objects, &vpc.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: StagingNamespace,
				Annotations: map[string]string{nsx.AnnotationAssociatedResource: subnet}},
			Status: vpc.SubnetStatus{Shared: true, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}},
		})
		settings["vc-1:"+request.PortGroupID] = &conversionSettings{
			path: request.SubnetPath + "/port-settings/" + name, tagged: name == "vdn-reused",
		}
		if name == "vdn-reused" {
			link, err := newLink(Mapping{SourceName: name, SourceUID: source.GetUID(), SubnetPath: request.SubnetPath,
				PortSettings: map[string]string{request.PortGroupID: settings["vc-1:"+request.PortGroupID].path}})
			require.NoError(t, err)
			objects = append(objects, link)
		}
	}
	publisher, kube, _ := testPublisher(t, objects...)
	workflows := &groupWorkflows{current: map[string]model.DvpgToSubnetWorkflow{}}
	preparer := Preparer{Publisher: publisher, Converter: &Converter{Workflows: workflows, PortSettings: settings}}

	first, err := preparer.ReconcileBatch(ctx, "transition", plans)
	require.NoError(t, err)
	id := first["vdn-a"].WorkflowIDs[a.PortGroupID]
	require.NotEmpty(t, id)
	require.Equal(t, id, first["vdn-b"].WorkflowIDs[b.PortGroupID])
	require.Equal(t, id, first["vdn-alias"].WorkflowIDs[a.PortGroupID])
	require.Empty(t, first["vdn-reused"].WorkflowIDs)
	require.Len(t, workflows.puts, 1)
	require.Equal(t, nsxworkflow.DesiredStatePlan, *workflows.puts[0].DesiredState)
	require.Len(t, workflows.puts[0].DvpgSpec, 2)
	require.Equal(t, "cm-1:"+a.PortGroupID, *workflows.puts[0].DvpgSpec[0].DvpgRef)
	require.Equal(t, "cm-1:"+b.PortGroupID, *workflows.puts[0].DvpgSpec[1].DvpgRef)

	planned := workflows.current[id]
	planned.Revision = ptr.To(int64(2))
	planned.ConversionPayload = &model.OrgRoot{}
	planned.DvpgSpec = slices.Clone(planned.DvpgSpec)
	configuration := *planned.DvpgSpec[0].SubnetConfig
	configuration.AccessMode = ptr.To(model.DvpgToSubnetConfig_ACCESS_MODE_L2_ONLY)
	planned.DvpgSpec[0].SubnetConfig = &configuration
	planned.WorkflowState = &model.DvpgToSubnetWorkflowState{Status: ptr.To("SUCCESS")}
	workflows.current[id] = planned
	plans[0], plans[1] = plans[1], plans[0]
	result, err := preparer.ReconcileBatch(ctx, "transition", plans)
	require.ErrorContains(t, err, "response lost")
	require.Equal(t, first, result)
	require.Len(t, workflows.puts, 2)
	require.Equal(t, nsxworkflow.DesiredStateConversion, *workflows.puts[1].DesiredState)
	require.Equal(t, planned.Revision, workflows.puts[1].Revision)
	require.Equal(t, planned.DvpgSpec, workflows.puts[1].DvpgSpec)

	converted := workflows.current[id]
	aSetting, bSetting := settings["vc-1:"+a.PortGroupID], settings["vc-1:"+b.PortGroupID]
	converted.WorkflowState = &model.DvpgToSubnetWorkflowState{Status: ptr.To("SUCCESS"), MigrationStatus: &model.DvpgToSubnetMigrationStatus{
		NsxObject: []model.DvpgToSubnetNsxObjectMigrationStatus{
			{ResourceType: ptr.To("PortConfig"), PolicyPath: &bSetting.path, State: ptr.To("COMPLETED")},
			{ResourceType: ptr.To("PortConfig"), PolicyPath: ptr.To(a.SubnetPath + "/port-settings/default"), State: ptr.To("COMPLETED")},
			{ResourceType: ptr.To("PortConfig"), PolicyPath: &aSetting.path, State: ptr.To("COMPLETED")},
		},
	}}
	objectsStatus := converted.WorkflowState.MigrationStatus.NsxObject
	converted.WorkflowState.MigrationStatus.NsxObject = objectsStatus[:2]
	workflows.current[id] = converted
	_, err = preparer.ReconcileBatch(ctx, "transition", plans)
	require.ErrorContains(t, err, "no non-default PortSetting")
	require.Zero(t, aSetting.writes+bSetting.writes)

	converted.WorkflowState.MigrationStatus.NsxObject = objectsStatus
	// Simulate a restart after only one member was tagged.
	aSetting.tagged = true
	preparer.Converter = &Converter{Workflows: workflows, PortSettings: settings}
	_, err = preparer.ReconcileBatch(ctx, "transition", plans)
	require.NoError(t, err)
	result, err = preparer.ReconcileBatch(ctx, "transition", plans)
	require.NoError(t, err)
	require.Equal(t, first, result)
	require.Len(t, workflows.puts, 2)
	require.Zero(t, aSetting.writes)
	require.Equal(t, 1, bSetting.writes)
	for i, name := range names {
		request := requests[i]
		source := testSourceVDN(t, name, types.UID("uid-"+name), request.PortGroupID)
		mapping := Mapping{SourceName: name, SourceUID: source.GetUID(), SubnetPath: request.SubnetPath,
			PortSettings: map[string]string{request.PortGroupID: settings["vc-1:"+request.PortGroupID].path}}
		link, err := newLink(mapping)
		require.NoError(t, err)
		require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(link), link))
		require.True(t, matchesMapping(link, mapping))
	}
}

func TestBatchPreparerGroupsByDVSAndVPC(t *testing.T) {
	requests := []DVPGConversion{
		batchRequest("a", "dvs-1", "target", "a"),
		batchRequest("b", "dvs-1", "target", "b"),
		batchRequest("c", "dvs-2", "target", "c"),
		batchRequest("d", "dvs-1", "other", "d"),
		batchRequest("e", "dvs-1", "target", "shared"),
		batchRequest("f", "dvs-2", "target", "shared"),
	}
	plans := make([]VDNPlan, 0, len(requests))
	objects := make([]client.Object, 0, len(requests))
	settings := settingsByDVPG{}
	for _, request := range requests {
		id := request.PortGroupID
		source := testSourceVDN(t, "vdn-"+id, "source", id)
		plans = append(plans, VDNPlan{SourceName: source.GetName(), SourceUID: source.GetUID(), DVPGs: []DVPGConversion{request}})
		objects = append(objects, source)
		settings["vc-1:"+id] = &conversionSettings{}
	}
	publisher, _, _ := testPublisher(t, objects...)
	workflows := &groupWorkflows{current: map[string]model.DvpgToSubnetWorkflow{}}
	preparer := Preparer{Publisher: publisher, Converter: &Converter{Workflows: workflows, PortSettings: settings}}
	result, err := preparer.ReconcileBatch(context.Background(), "transition", plans)
	require.NoError(t, err)
	require.Len(t, workflows.puts, 4)
	require.Len(t, workflows.puts[0].DvpgSpec, 2)
	require.Equal(t, "cm-1:dvs-2", *workflows.puts[1].VdsRef)
	require.True(t, strings.HasSuffix(*workflows.puts[2].VpcPath, "/other"))
	require.Len(t, workflows.puts[3].DvpgSpec, 1)
	require.NotEmpty(t, result["vdn-e"].WorkflowIDs["e"])
	require.Empty(t, result["vdn-f"].WorkflowIDs, "shared Subnet must wait for the earlier DVPG")
}

func TestBatchPreparerRejectsConflictingDVPGTargetsBeforeSubmitting(t *testing.T) {
	a := batchRequest("dvportgroup-1", "dvs-1", "target", "a")
	b := batchRequest("dvportgroup-1", "dvs-1", "target", "b")
	sourceA := testSourceVDN(t, "vdn-a", "uid-a", a.PortGroupID)
	sourceB := testSourceVDN(t, "vdn-b", "uid-b", b.PortGroupID)
	publisher, _, _ := testPublisher(t, sourceA, sourceB)
	workflows := &groupWorkflows{}
	preparer := Preparer{Publisher: publisher, Converter: &Converter{Workflows: workflows, PortSettings: settingsByDVPG{}}}
	_, err := preparer.ReconcileBatch(context.Background(), "transition", []VDNPlan{
		{SourceName: sourceA.GetName(), SourceUID: sourceA.GetUID(), DVPGs: []DVPGConversion{a}},
		{SourceName: sourceB.GetName(), SourceUID: sourceB.GetUID(), DVPGs: []DVPGConversion{b}},
	})
	require.ErrorContains(t, err, "conflicting plans or published PortSettings")
	require.Empty(t, workflows.puts)
}

func TestConversionGroupsPreserveRecordedWorkflowIDs(t *testing.T) {
	a := batchRequest("dvportgroup-1", "dvs-1", "target", "a")
	b := batchRequest("dvportgroup-2", "dvs-1", "target", "b")
	a.Workflow.Id = ptr.To("recorded-a")
	b.Workflow.Id = ptr.To("recorded-b")
	members := map[string]batchDVPG{"a": {conversion: a}, "b": {conversion: b}}
	require.Len(t, conversionGroups(members), 2)
	b.Workflow.Id = ptr.To("recorded-a")
	members["b"] = batchDVPG{conversion: b}
	require.Len(t, conversionGroups(members), 1)
}
