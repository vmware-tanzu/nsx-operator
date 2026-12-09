/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/topology"
)

func TestPlanResourceTypesAndScopes(t *testing.T) {
	project := "/orgs/default/projects/p"
	vpc := project + "/vpcs/v"
	resource := func(kind, path string) *data.StructValue {
		return data.NewStructValue(kind, map[string]data.DataValue{"resource_type": data.NewStringValue(kind), "id": data.NewStringValue("item"), "path": data.NewStringValue(path)})
	}
	root := &model.OrgRoot{Children: []*data.StructValue{
		resource("TransitGateway", project+"/transit-gateways/t"),
		resource("DistributedVlanConnection", "/infra/distributed-vlan-connections/d"),
		resource("VpcSubnet", vpc+"/subnets/s"),
		resource("VpcAttachment", vpc+"/attachments/a"),
		resource("VpcConnectivityProfile", project+"/vpc-connectivity-profiles/c"),
		resource("VpcSubnetPort", vpc+"/subnets/s/ports/p"),
	}}
	resources, err := plannedNamespaceResources(root)
	require.NoError(t, err)
	require.Len(t, resources, 3)
	for _, item := range resources {
		require.NoError(t, validatePlannedResourcePath(item, project, vpc))
	}
	for _, item := range []api.NamespaceTargetResourcePreview{
		{Kind: "TGW", Path: "/orgs/default/projects/other/transit-gateways/t"},
		{Kind: "DVC", Path: "/infra/distributed-vlan-connections/../other"},
		{Kind: "Subnet", Path: vpc + "/subnets/s/ports/p"},
	} {
		require.Error(t, validatePlannedResourcePath(item, project, vpc))
	}
}

func TestNamespaceTargetVPCNameHonorsReusedVPC(t *testing.T) {
	batch := &api.NamespaceNetworkTransition{Spec: api.NamespaceNetworkTransitionSpec{NetworkConfiguration: &api.NamespaceNetworkConfiguration{
		ResourceNaming: &api.NamespaceResourceNaming{Networks: []api.VDNResourceNaming{{VDNName: "vdn", VPCName: "requested-new"}}},
	}}, Status: &api.NamespaceNetworkTransitionStatus{EvaluationPreview: &api.NamespaceEvaluationPreview{Networks: []api.NamespaceNetworkPreview{{VDNName: "vdn", TargetResources: []api.NamespaceTargetResourcePreview{{Kind: "VPC", Decision: "Reuse", Name: "existing"}}}}}}}
	name, err := namespaceTargetVPCName(batch, "/orgs/default/projects/p", "vdn", "dvs", []topology.SourceNetwork{{VDNName: "vdn", VDSRef: "dvs"}})
	require.NoError(t, err)
	require.Equal(t, "existing", name)
}

func TestPlanRetainsMultipleSubnets(t *testing.T) {
	resource := func(name string) *data.StructValue {
		return data.NewStructValue("VpcSubnet", map[string]data.DataValue{
			"resource_type": data.NewStringValue("VpcSubnet"),
			"id":            data.NewStringValue(name),
			"path":          data.NewStringValue("/orgs/o/projects/p/vpcs/v/subnets/" + name),
		})
	}
	root := &model.OrgRoot{Children: []*data.StructValue{resource("a"), resource("b")}}
	resources, err := plannedNamespaceResources(root)
	require.NoError(t, err)
	require.Len(t, resources, 2)
	current := api.NamespaceNetworkPreview{TargetResources: []api.NamespaceTargetResourcePreview{{Kind: "Subnet", Decision: "Pending"}}}
	for _, item := range resources {
		upsertTargetResource(&current, item)
	}
	require.Len(t, current.TargetResources, 2)
	require.Equal(t, "a", current.TargetResources[0].Name)
	require.Equal(t, "b", current.TargetResources[1].Name)
}

func TestCompareNamespaceTargetResourcesRetainsMultipleSubnets(t *testing.T) {
	subnet := func(name string) api.NamespaceTargetResourcePreview {
		return api.NamespaceTargetResourcePreview{Kind: "Subnet", Decision: "Create", Name: name}
	}
	before := []api.NamespaceNetworkPreview{{VDNName: "vdn", TargetResources: []api.NamespaceTargetResourcePreview{subnet("a"), subnet("b")}}}
	reordered := []api.NamespaceNetworkPreview{{VDNName: "vdn", TargetResources: []api.NamespaceTargetResourcePreview{subnet("b"), subnet("a")}}}
	require.Empty(t, CompareNamespaceTargetResources(before, reordered))
	after := []api.NamespaceNetworkPreview{{VDNName: "vdn", TargetResources: []api.NamespaceTargetResourcePreview{subnet("changed-a"), subnet("b")}}}
	changes := CompareNamespaceTargetResources(before, after)
	require.Len(t, changes, 1)
	require.Equal(t, "a", changes[0].Previous.Name)
	require.Equal(t, "changed-a", changes[0].Current.Name)
	after[0].TargetResources = []api.NamespaceTargetResourcePreview{subnet("b")}
	changes = CompareNamespaceTargetResources(before, after)
	require.Len(t, changes, 1)
	require.Equal(t, "a", changes[0].Previous.Name)
	require.Nil(t, changes[0].Current)
}

func TestPendingTargetDecisionsDoNotRequireSecondReview(t *testing.T) {
	batch := &api.NamespaceNetworkTransition{
		Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}},
		Status: &api.NamespaceNetworkTransitionStatus{EvaluationPreview: &api.NamespaceEvaluationPreview{
			Generation: 1, ReviewRevision: 1,
			Networks: []api.NamespaceNetworkPreview{{VDNName: "vdn", TargetResources: []api.NamespaceTargetResourcePreview{{Kind: "VPC", Decision: "Pending"}, {Kind: "Subnet", Decision: "Pending"}}}},
		}},
	}
	actual := batch.Status.EvaluationPreview.DeepCopy()
	actual.Networks[0].TargetResources = []api.NamespaceTargetResourcePreview{{Kind: "VPC", Decision: "Reuse", Name: "existing"}, {Kind: "Subnet", Decision: "Create", Name: "subnet"}}
	changed, err := PublishNamespaceExecutionPreview(batch, 2, actual)
	require.NoError(t, err)
	require.False(t, changed)
	require.False(t, batch.Status.EvaluationPreview.ReviewRequired)
	actual = batch.Status.EvaluationPreview.DeepCopy()
	actual.Networks[0].TargetResources[0].Name = "different"
	changed, err = PublishNamespaceExecutionPreview(batch, 2, actual)
	require.NoError(t, err)
	require.True(t, changed, "a previously established target decision must still be reviewed")
}

func TestEvaluateExecuteReviewAndResume(t *testing.T) {
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}},
		Status: &api.NamespaceNetworkTransitionStatus{
			TransitionStatus:  api.TransitionStatus{LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded, ActionGeneration: 1, ObservedGeneration: 1},
			EvaluationPreview: &api.NamespaceEvaluationPreview{Generation: 1, ReviewRevision: 1, Networks: []api.NamespaceNetworkPreview{{VDNName: "vdn", TargetResources: []api.NamespaceTargetResourcePreview{{Kind: "VPC", Decision: "Create", Name: "old-vpc"}}}}},
		},
	}
	calls := 0
	engine := Engine{Enabled: true, Handlers: map[Key]Handler{{Namespaces, api.ActionExecute}: handlerFunc(func(_ context.Context, req Request) (Result, error) {
		calls++
		actual := batch.Status.EvaluationPreview.DeepCopy()
		actual.Networks[0].TargetResources[0] = api.NamespaceTargetResourcePreview{Kind: "VPC", Decision: "Create", Name: "vpc"}
		changed, err := PublishNamespaceExecutionPreview(batch, req.Generation, actual)
		if err != nil {
			return Result{}, err
		}
		if changed {
			return Result{Outcome: OutcomeNeedsReview}, nil
		}
		return Result{Outcome: OutcomeInProgress}, nil
	})}}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionExecute, Generation: 2, Status: &batch.Status.TransitionStatus}
	result, err := engine.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Zero(t, calls)
	result, err = engine.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeNeedsReview, result.Outcome)
	require.Equal(t, api.PhaseReviewRequired, batch.Status.Phase)
	require.Equal(t, int64(2), batch.Status.EvaluationPreview.ReviewRevision)
	result, err = engine.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeNeedsReview, result.Outcome)
	require.Equal(t, 1, calls)
	require.NoError(t, AcknowledgeNamespacePreviewReview(batch))
	result, err = engine.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.False(t, batch.Status.EvaluationPreview.ReviewRequired)
	require.Equal(t, 2, calls)
}

func TestExecuteRejectsStalePreview(t *testing.T) {
	batch := &api.NamespaceNetworkTransition{Status: &api.NamespaceNetworkTransitionStatus{EvaluationPreview: &api.NamespaceEvaluationPreview{Generation: 1, ReviewRevision: 1}}}
	stage1 := &api.ControlPlaneNetworkTransition{Status: &api.ControlPlaneNetworkTransitionStatus{TargetNSXProjectPath: "/orgs/o/projects/p"}}
	_, err := (NamespaceExecute{}).Reconcile(context.Background(), Request{Object: batch, Generation: 3, Stage1Transition: stage1})
	require.ErrorContains(t, err, "requires a current preview")
	_, err = (NamespaceExecute{}).Reconcile(context.Background(), Request{Object: batch, Generation: 2, Stage1Transition: stage1})
	require.ErrorContains(t, err, "topology is unavailable")
}

func TestReviewWaitRecordsExecuteCheckpoint(t *testing.T) {
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Generation: 2}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}}, Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded, ActionGeneration: 1}, EvaluationPreview: &api.NamespaceEvaluationPreview{Generation: 1, ReviewRevision: 2, ReviewRequired: true}}}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionExecute, Generation: 2, Status: &batch.Status.TransitionStatus}
	result, err := (&Engine{Enabled: true}).Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeNeedsReview, result.Outcome)
	require.Equal(t, api.ActionExecute, req.Status.LastAction)
	require.Equal(t, int64(2), req.Status.ActionGeneration)
	require.Equal(t, api.ActionStateRunning, req.Status.ActionState)
}

func TestPublishPreviewFailurePreservesInputs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		action   api.Action
		revision int64
	}{
		{"wrong action", api.ActionEvaluate, 1},
		{"revision exhausted", api.ActionExecute, math.MaxInt64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := &api.NamespaceNetworkTransition{Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: tc.action}}, Status: &api.NamespaceNetworkTransitionStatus{EvaluationPreview: &api.NamespaceEvaluationPreview{Generation: 1, ReviewRevision: tc.revision, Networks: []api.NamespaceNetworkPreview{{VDNName: "vdn", TargetResources: []api.NamespaceTargetResourcePreview{{Kind: "VPC", Decision: "Create", Name: "old"}}}}}}}
			actual := batch.Status.EvaluationPreview.DeepCopy()
			actual.Networks[0].TargetResources[0].Name = "new"
			before, beforeActual := batch.DeepCopy(), actual.DeepCopy()
			_, err := PublishNamespaceExecutionPreview(batch, 2, actual)
			require.Error(t, err)
			require.Equal(t, before, batch)
			require.Equal(t, beforeActual, actual)
		})
	}
}

func TestTargetValidationSummaryAddedOrRemovedIsMaterial(t *testing.T) {
	for _, reasons := range [][2]string{{"old", "Target validation: compatible"}, {"Target validation: compatible", "old"}} {
		resource := func(reason string) []api.NamespaceNetworkPreview {
			return []api.NamespaceNetworkPreview{{VDNName: "vdn", TargetResources: []api.NamespaceTargetResourcePreview{{Kind: "VPC", Decision: "Reuse", Name: "vpc", Reason: reason}}}}
		}
		require.Len(t, CompareNamespaceTargetResources(resource(reasons[0]), resource(reasons[1])), 1)
	}
}
