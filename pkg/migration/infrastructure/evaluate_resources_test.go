/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package infrastructure

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	policyclient "github.com/vmware/vsphere-automation-sdk-go/runtime/protocol/client"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/identity"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
)

func TestEvaluateResourcesCleanUp(t *testing.T) {
	for _, test := range []struct {
		name             string
		deleting         bool
		validationFailed bool
	}{
		{name: "generation changed"},
		{name: "transition deleted", deleting: true},
		{name: "DVPG validation failed", validationFailed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			resource := evaluationTransition()
			uid, generation := string(resource.UID), resource.Generation
			group := dvpgValidationGroup{vdsRef: "cm-1:dvs-1", dvpgs: map[string]struct{}{"cm-1:dvpg-1": {}}}
			workflowID := validationWorkflowID(uid, generation, group)
			foreignWorkflowID := validationWorkflowID("different-transition", generation, group)
			var deleted atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				id := strings.TrimPrefix(r.URL.Path, "/policy/api/v1/workflows/")
				switch r.Method {
				case http.MethodGet:
					w.Header().Set("Content-Type", "application/json")
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
						"id": id, "resource_type": "DvpgToSubnetWorkflow", "desired_state": "VALIDATION", "vds_ref": group.vdsRef,
						"dvpg_spec": []map[string]string{{"dvpg_ref": "cm-1:dvpg-1"}}, "workflow_state": map[string]string{"status": "SUCCESS"},
					}))
				case http.MethodDelete:
					assert.Equal(t, workflowID, id, "only this transition's validation workflow may be deleted")
					deleted.Add(1)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected workflow request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(server.Close)
			connector := policyclient.NewConnector(server.URL, policyclient.UsingRest(nil), policyclient.WithHttpClient(server.Client()))

			const namespace, network = "vmware-system-netop", "frontend"
			accepted := lifecycleAllocation(resource, namespace, network, "192.0.2.10")
			pending := lifecycleAllocation(resource, namespace, network, "192.0.2.11")
			foreign := lifecycleAllocation(resource, namespace, network, "192.0.2.12")
			foreign.Name = "another-allocator"
			resource.Status.LBSNATIPAllocations = []api.IPAllocationStatus{{
				IPAddress: accepted.Spec.RequestedIP, AllocationRef: &api.NamespacedName{Namespace: accepted.Namespace, Name: accepted.Name},
			}}
			if test.validationFailed {
				resource.Status.ActionState = api.ActionStateFailed
				resource.Status.ObservedGeneration = generation
				meta.SetStatusCondition(&resource.Status.Conditions, metav1.Condition{
					Type: ConditionDVPGConversionValidated, Status: metav1.ConditionFalse, ObservedGeneration: generation,
				})
			}
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			require.NoError(t, netop.AddToScheme(scheme))
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(resource).WithObjects(resource, accepted, pending, foreign).Build()
			key := client.ObjectKeyFromObject(resource)
			require.NoError(t, kubeClient.Get(ctx, key, resource))
			require.NoError(t, patchEvaluateResources(ctx, kubeClient, resource, &evaluateResources{
				Generation: generation, Workflows: []string{workflowID, foreignWorkflowID}, VIPPool: "old", NextVIP: 1,
			}))
			if test.deleting {
				require.NoError(t, kubeClient.Delete(ctx, resource))
			} else if !test.validationFailed {
				resource.Generation++
				require.NoError(t, kubeClient.Update(ctx, resource))
			}
			require.NoError(t, kubeClient.Get(ctx, key, resource))
			handler := RuntimeEvaluateHandler{
				KubernetesClient: kubeClient, KubernetesReader: kubeClient, NetOperatorNamespace: namespace,
				LoadClients: func(context.Context) (*identity.AuthenticatedClients, error) {
					return &identity.AuthenticatedClients{NSX: &nsx.Client{RestConnector: connector}}, nil
				},
			}
			inProgress, err := handler.ReconcileResources(ctx, resource)
			require.NoError(t, err)
			if test.validationFailed {
				require.False(t, inProgress)
				require.Zero(t, deleted.Load(), "retain a failed workflow until the administrator requests a retry")
				resource.Annotations[evaluateRetryAnnotation] = "retry-1"
				require.NoError(t, kubeClient.Update(ctx, resource))
				inProgress, err = handler.ReconcileResources(ctx, resource)
				require.NoError(t, err)
				require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(pending), pending))
			} else {
				require.True(t, inProgress)
				require.True(t, apierrors.IsNotFound(kubeClient.Get(ctx, client.ObjectKeyFromObject(pending), pending)))
				inProgress, err = handler.ReconcileResources(ctx, resource)
				require.NoError(t, err)
			}
			require.False(t, inProgress)
			require.EqualValues(t, 1, deleted.Load())
			require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(accepted), accepted))
			require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(foreign), foreign))
			err = kubeClient.Get(ctx, key, resource)
			if test.deleting {
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			state, err := readEvaluateResources(resource)
			require.NoError(t, err)
			if test.validationFailed {
				require.Equal(t, evaluateResources{Generation: generation, VIPPool: "old", NextVIP: 1, RetryToken: "retry-1"}, state)
				// The same token must never delete a replacement workflow while
				// the previous failed status is still stored in Kubernetes.
				require.NoError(t, handler.trackWorkflows(ctx, resource, []string{workflowID}))
				inProgress, err := handler.ReconcileResources(ctx, resource)
				require.NoError(t, err)
				require.False(t, inProgress)
				require.EqualValues(t, 1, deleted.Load())
			} else {
				require.Equal(t, evaluateResources{Generation: generation + 1}, state)
			}
		})
	}
}

func lifecycleAllocation(resource *api.ControlPlaneNetworkTransition, namespace, network, ip string) *netop.IPAddressAllocation {
	key := sourceAllocationKey(resource, namespace, network, ip)
	return &netop.IPAddressAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: namespace, UID: types.UID(key.Name), Labels: map[string]string{sourceSNATOwnerLabel: string(resource.UID)}},
		Spec: netop.IPAddressAllocationSpec{
			PoolRef: corev1.TypedLocalObjectReference{Kind: "Network", Name: network, APIGroup: ptr.To(netop.GroupName)}, RequestedIP: ip,
		},
	}
}
