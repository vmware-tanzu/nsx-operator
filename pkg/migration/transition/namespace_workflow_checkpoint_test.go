/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/nsxworkflow"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/topology"
)

func TestCheckpointTargetWorkflowIDsBeforeExternalWrites(t *testing.T) {
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{UID: "batch-uid"}}
	status := &api.TransitionStatus{NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "existing", WorkflowID: "previous-id"}}}
	networks := []topology.SourceNetwork{{VDNName: "existing"}, {VDNName: "new"}}

	ready, err := checkpointTargetWorkflowIDs(batch, status, networks)
	require.NoError(t, err)
	require.False(t, ready, "new handles must be persisted before NSX writes")
	require.Equal(t, "previous-id", recordedWorkflowID(status, "existing"))
	require.Equal(t, namespaceValidationWorkflowID(batch, "new"), recordedWorkflowID(status, "new"))

	persisted := status.DeepCopy()
	ready, err = checkpointTargetWorkflowIDs(batch, persisted, networks)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, status.NSXWorkflows, persisted.NSXWorkflows)

	_, err = checkpointTargetWorkflowIDs(&api.NamespaceNetworkTransition{}, persisted, networks)
	require.ErrorContains(t, err, "batch UID")
}

func TestTargetValidationChecksWorkflowBeforeUpdating(t *testing.T) {
	workflow := model.DvpgToSubnetWorkflow{VdsRef: ptr.To("cm:dvs"), Revision: ptr.To(int64(3)), DesiredState: ptr.To(nsxworkflow.DesiredStateValidation)}
	require.NoError(t, validateTargetValidationPredecessor(workflow, "cm:dvs", "/orgs/default/projects/p/vpcs/v"))
	workflow.DesiredState = ptr.To(nsxworkflow.DesiredStatePlan)
	workflow.VpcPath = ptr.To("/orgs/default/projects/p/vpcs/v")
	require.NoError(t, validateTargetValidationPredecessor(workflow, "cm:dvs", *workflow.VpcPath))
	workflow.DesiredState = ptr.To(nsxworkflow.DesiredStateConversion)
	require.ErrorContains(t, validateTargetValidationPredecessor(workflow, "cm:dvs", *workflow.VpcPath), "beyond target planning")
	workflow.DesiredState = ptr.To(nsxworkflow.DesiredStateValidation)
	require.ErrorContains(t, validateTargetValidationPredecessor(workflow, "cm:different", *workflow.VpcPath), "VDS identity")
	require.ErrorContains(t, validateTargetValidationPredecessor(workflow, "cm:dvs", "/orgs/default/projects/p/vpcs/other"), "target VPC")
	workflow.Revision = nil
	require.ErrorContains(t, validateTargetValidationPredecessor(workflow, "cm:dvs", *workflow.VpcPath), "revision")
}
