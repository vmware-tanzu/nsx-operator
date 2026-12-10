/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package infrastructure

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	"github.com/vmware/govmomi"
	"github.com/vmware/govmomi/find"
	"github.com/vmware/govmomi/property"
	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	policyclient "github.com/vmware/vsphere-automation-sdk-go/runtime/protocol/client"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/realized_state"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/search"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/identity"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
)

func TestRuntimeEvaluateRecordsIdentityAfterDVPGValidationAndSNAT(t *testing.T) {
	vcenterModel := simulator.VPX()
	vcenterModel.Host = 0
	simulator.Test(func(ctx context.Context, vcenter *vim25.Client) {
		finder := find.NewFinder(vcenter, true)
		datacenter, err := finder.DefaultDatacenter(ctx)
		require.NoError(t, err)
		finder.SetDatacenter(datacenter)
		cluster, err := finder.DefaultClusterComputeResource(ctx)
		require.NoError(t, err)
		clusterID := cluster.Reference().Value
		networkObjects, err := finder.NetworkList(ctx, "*")
		require.NoError(t, err)
		var portGroup mo.DistributedVirtualPortgroup
		for _, network := range networkObjects {
			if network.Reference().Type == "DistributedVirtualPortgroup" {
				require.NoError(t, property.DefaultCollector(vcenter).RetrieveOne(ctx, network.Reference(), []string{"config.distributedVirtualSwitch"}, &portGroup))
				break
			}
		}
		dvpgID := portGroup.Reference().Value
		require.NotEmpty(t, dvpgID)
		require.NotNil(t, portGroup.Config.DistributedVirtualSwitch)

		const supervisorID = "52569859-341a-4a3a-834e-be4e9fa9edaf"
		const computeManagerID = "cm-1"
		const configuredSNAT = "198.51.100.40"
		const projectPath = "/policy/api/v1/orgs/default/projects/migration-project"
		vcenterUUID := vcenter.ServiceContent.About.InstanceUuid
		supervisorPath := "/api/vcenter/namespace-management/supervisors/" + supervisorID
		clusterPath := "/api/vcenter/namespace-management/clusters/" + clusterID
		resource := evaluationTransition()
		dvpgRef := computeManagerID + ":" + dvpgID
		vdsRef := computeManagerID + ":" + portGroup.Config.DistributedVirtualSwitch.Value
		workflowID := validationWorkflowID(string(resource.UID), resource.Generation, dvpgValidationGroup{
			vdsRef: vdsRef, dvpgs: map[string]struct{}{dvpgRef: {}},
		})
		workflowPath := "/policy/api/v1/workflows/" + workflowID
		var workflowCreated, workflowDeleted, rejectWorkflow, rejectCleanup, loseSourceIdentity atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/rest/com/vmware/cis/session":
				_, _ = w.Write([]byte(`{"value":{"user":"migration-test"}}`))
			case supervisorPath + "/topology":
				_, _ = fmt.Fprintf(w, `[{"zone":"zone-a","clusters":[%q]}]`, clusterID)
			case clusterPath:
				_, _ = w.Write([]byte(`{"supervisor_primary_workload_network":"primary"}`))
			case clusterPath + "/networks":
				_, _ = fmt.Fprintf(w, `[{"network":"primary","network_provider":"VSPHERE_NETWORK","vsphere_network":{"portgroup":%q}}]`, dvpgID)
			case "/api/vcenter/namespaces/instances/v2":
				_, _ = w.Write([]byte(`[]`))
			case supervisorPath + "/networks/edges":
				_, _ = w.Write([]byte(`{"edges":[{"provider":"VSPHERE_FOUNDATION","foundation":{"interfaces":[{"network":"frontend","personas":["FRONTEND"]},{"network":"separate-backend","personas":["BACKEND"]}]}}]}`))
			case "/api/v1/fabric/compute-managers":
				if loseSourceIdentity.Load() {
					_, _ = w.Write([]byte(`{"results":[]}`))
					return
				}
				_, _ = fmt.Fprintf(w, `{"results":[{"id":%q,"origin_type":"vCenter","origin_properties":[{"key":"instanceUuid","value":%q}]}]}`, computeManagerID, vcenterUUID)
			case "/api/v1/fabric/zones":
				assert.Equal(t, computeManagerID, r.URL.Query().Get("origin_id"))
				_, _ = fmt.Fprintf(w, `{"results":[{"cm_local_id":"zone-a","origin_id":%q,"external_id":"nsx-zone-a"}]}`, computeManagerID)
			case projectPath + "/transit-gateways", projectPath + "/vpcs", projectPath + "/vpc-connectivity-profiles", "/policy/api/v1/search/query":
				_, _ = w.Write([]byte(`{"results":[]}`))
			case workflowPath + "/dvpg_validation_results":
				assert.Equal(t, http.MethodGet, r.Method)
				_, _ = fmt.Fprintf(w, `{"results":[{"dvpg_ref":%q,"compatibility":"SUPPORTED"}]}`, dvpgRef)
			case workflowPath:
				switch {
				case r.Method == http.MethodGet && (!workflowCreated.Load() || workflowDeleted.Load()):
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error_code":600,"error_message":"workflow not found"}`))
				case r.Method == http.MethodPut:
					if rejectWorkflow.Load() {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"error_code":12345,"error_message":"injected NSX rejection"}`))
						return
					}
					var body map[string]any
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
					assert.Equal(t, "VALIDATION", body["desired_state"])
					assert.Equal(t, vdsRef, body["vds_ref"])
					assert.Equal(t, []any{map[string]any{"dvpg_ref": dvpgRef}}, body["dvpg_spec"])
					assert.True(t, workflowCreated.CompareAndSwap(false, true), "retry must reuse the workflow")
					fallthrough
				case r.Method == http.MethodGet:
					_, _ = fmt.Fprintf(w, `{"id":%q,"resource_type":"DvpgToSubnetWorkflow","desired_state":"VALIDATION","vds_ref":%q,"dvpg_spec":[{"dvpg_ref":%q}],"workflow_state":{"status":"SUCCESS"}}`, workflowID, vdsRef, dvpgRef)
				case r.Method == http.MethodDelete:
					if rejectCleanup.Load() {
						w.WriteHeader(http.StatusServiceUnavailable)
						_, _ = w.Write([]byte(`{"error_code":12345,"error_message":"injected NSX cleanup failure"}`))
						return
					}
					workflowDeleted.Store(true)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected workflow request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		resource.Spec.NSXProjectID = "migration-project"
		resource.Spec.NetworkConfiguration = &api.ControlPlaneNetworkConfiguration{LBSNATIPs: []string{configuredSNAT}}
		scheme := runtime.NewScheme()
		require.NoError(t, corev1.AddToScheme(scheme))
		require.NoError(t, netop.AddToScheme(scheme))
		require.NoError(t, api.AddToScheme(scheme))
		kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(resource).WithObjects(resource,
			&netop.VSphereDistributedNetwork{
				ObjectMeta: metav1.ObjectMeta{Name: "primary"},
				Spec: netop.VSphereDistributedNetworkSpec{
					PortGroupID: dvpgID, Gateway: "192.0.2.1", SubnetMask: "255.255.255.0",
					IPPools: []netop.IPPoolReference{{Name: "cpvm-pool"}},
				},
				Status: netop.VSphereDistributedNetworkStatus{
					DefaultPortConfig: &netop.VSphereDistributedPortConfig{Vlan: &netop.VlanSpec{Type: netop.VLANTypeStandard, VlanID: ptr.To(int32(100))}},
				},
			},
			&netop.IPPool{ObjectMeta: metav1.ObjectMeta{Name: "cpvm-pool"}, Spec: netop.IPPoolSpec{StartingAddress: "192.0.2.10", AddressCount: 10}},
		).Build()
		require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(resource), resource))
		endpoint, err := url.Parse(server.URL)
		require.NoError(t, err)
		connector := policyclient.NewConnector(server.URL, policyclient.UsingRest(nil), policyclient.WithHttpClient(server.Client()))
		clients := &identity.AuthenticatedClients{
			VCenter:     &govmomi.Client{Client: vcenter},
			VCenterREST: rest.NewClient(&vim25.Client{Client: soap.NewClient(endpoint, false)}),
			NSX: &nsx.Client{
				RestConnector: connector, TransitGatewayClient: projects.NewTransitGatewaysClient(connector),
				VPCClient: projects.NewVpcsClient(connector), VPCConnectivityProfilesClient: projects.NewVpcConnectivityProfilesClient(connector),
				QueryClient: search.NewQueryClient(connector), RealizedEntitiesClient: realized_state.NewRealizedEntitiesClient(connector),
			},
		}
		available := false
		handler := RuntimeEvaluateHandler{
			LoadClients: func(context.Context) (*identity.AuthenticatedClients, error) {
				if !available {
					return nil, errors.New("injected vCenter unavailability")
				}
				return clients, nil
			},
			SupervisorID:     supervisorID,
			KubernetesClient: kubeClient, KubernetesReader: kubeClient, NetOperatorNamespace: "vmware-system-netop",
		}

		var logs bytes.Buffer
		ctx = logf.IntoContext(ctx, funcr.New(func(_, args string) { logs.WriteString(args) }, funcr.Options{}))
		_, err = handler.Reconcile(ctx, evaluationRequest(resource))
		require.ErrorContains(t, err, "initialize authenticated migration clients")
		require.NotContains(t, err.Error(), "injected vCenter unavailability")
		require.Contains(t, logs.String(), "injected vCenter unavailability")
		require.False(t, workflowCreated.Load())
		available = true
		rejectWorkflow.Store(true)
		_, err = handler.Reconcile(ctx, evaluationRequest(resource))
		require.ErrorContains(t, err, "could not start the NSX validation workflow")
		require.NotContains(t, err.Error(), "injected NSX rejection")
		require.NotContains(t, meta.FindStatusCondition(resource.Status.Conditions, ConditionDVPGConversionValidated).Message, "injected NSX rejection")
		require.Contains(t, logs.String(), "injected NSX rejection")
		require.Contains(t, logs.String(), workflowID)
		require.Contains(t, logs.String(), vdsRef)
		rejectWorkflow.Store(false)

		result, err := handler.Reconcile(ctx, evaluationRequest(resource))
		require.NoError(t, err)
		require.Equal(t, transition.OutcomeInProgress, result.Outcome)
		require.True(t, workflowCreated.Load())
		require.False(t, workflowDeleted.Load())
		state, err := readEvaluateResources(resource)
		require.NoError(t, err)
		require.Equal(t, []string{workflowID}, state.Workflows)
		require.Nil(t, resource.Status.ResolvedSourceContext)
		require.Empty(t, resource.Status.LBSNATIPAllocations)

		engine := &transition.Engine{Enabled: true, Handlers: map[transition.Key]transition.Handler{
			{Stage: transition.Infrastructure, Action: api.ActionEvaluate}: handler,
		}}
		result, err = engine.Reconcile(ctx, evaluationRequest(resource))
		require.NoError(t, err)
		require.Equal(t, transition.OutcomeSucceeded, result.Outcome)
		require.False(t, workflowDeleted.Load())
		key := client.ObjectKeyFromObject(resource)
		live := &api.ControlPlaneNetworkTransition{}
		require.NoError(t, kubeClient.Get(ctx, key, live))
		_, err = handler.ReconcileResources(ctx, live)
		require.NoError(t, err)
		require.False(t, workflowDeleted.Load(), "cleanup must wait for persisted Evaluate status")

		require.NoError(t, kubeClient.Status().Update(ctx, resource))
		rejectCleanup.Store(true)
		_, err = handler.ReconcileResources(ctx, resource)
		require.ErrorContains(t, err, "injected NSX cleanup failure")
		require.NoError(t, kubeClient.Get(ctx, key, resource))
		require.Equal(t, api.ActionStateSucceeded, resource.Status.ActionState)
		require.False(t, workflowDeleted.Load())
		rejectCleanup.Store(false)
		_, err = handler.ReconcileResources(ctx, resource)
		require.NoError(t, err)
		require.True(t, workflowDeleted.Load())
		state, err = readEvaluateResources(resource)
		require.NoError(t, err)
		require.Empty(t, state.Workflows)
		require.Equal(t, []api.IPAllocationStatus{{IPAddress: configuredSNAT}}, resource.Status.LBSNATIPAllocations)
		require.Equal(t, &api.ResolvedSourceContext{
			EvaluatedGeneration: resource.Generation, VCenterInstanceUUID: vcenterUUID, NSXComputeManagerID: computeManagerID,
		}, resource.Status.ResolvedSourceContext)
		for _, condition := range []string{identity.ConditionSourceIdentityResolved, inspection.ConditionNetworkInputsValidated, ConditionDVPGConversionValidated} {
			require.True(t, meta.IsStatusConditionTrue(resource.Status.Conditions, condition), condition)
		}

		loseSourceIdentity.Store(true)
		resource.Generation++
		_, err = handler.Reconcile(ctx, evaluationRequest(resource))
		require.ErrorContains(t, err, "resolve source identity")
		require.Nil(t, resource.Status.ResolvedSourceContext)
		condition := meta.FindStatusCondition(resource.Status.Conditions, identity.ConditionSourceIdentityResolved)
		require.NotNil(t, condition)
		require.Equal(t, metav1.ConditionUnknown, condition.Status)
		require.Equal(t, resource.Generation, condition.ObservedGeneration)
	}, vcenterModel)
}
