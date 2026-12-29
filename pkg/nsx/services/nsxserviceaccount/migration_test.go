/* Copyright © 2026 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package nsxserviceaccount

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	nsxt "github.com/vmware/go-vmware-nsxt"
	"github.com/vmware/go-vmware-nsxt/containerinventory"
)

func TestUpdateContainerClusterNodeID(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		wantErr bool
	}{
		{name: "success", status: http.StatusCreated},
		{name: "NSX rejects update", status: http.StatusForbidden, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/api/v1/inventory/container/cluster-id", r.URL.Path)
				assert.Equal(t, "updates", r.URL.Query().Get("action"))
				var data containerinventory.ContainerInventoryData
				if assert.NoError(t, json.NewDecoder(r.Body).Decode(&data)) && assert.Len(t, data.ContainerInventoryObjects, 1) {
					update := data.ContainerInventoryObjects[0]
					assert.Equal(t, "UPDATE", update.ObjectUpdateType)
					assert.Equal(t, map[string]interface{}{"resource_type": "ContainerCluster", "external_id": "cluster-id", "node_id": "node-id"}, update.ContainerObject)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()
			cfg := nsxt.NewConfiguration()
			cfg.BasePath, cfg.HTTPClient, cfg.SkipSessionAuth = server.URL+"/api/v1", server.Client(), true
			client, err := nsxt.NewAPIClient(cfg)
			require.NoError(t, err)
			s := &NSXServiceAccountService{Service: newFakeCommonService()}
			s.NSXClient.NsxApiClient = client
			err = s.updateContainerClusterNodeID(context.Background(), "cluster-id", "node-id")
			if tc.wantErr {
				require.ErrorContains(t, err, "update node ID for container cluster cluster-id")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestUpdateContainerClusterNodeIDRequiresIDsAndClient(t *testing.T) {
	s := &NSXServiceAccountService{Service: newFakeCommonService()}
	require.ErrorContains(t, s.updateContainerClusterNodeID(context.Background(), "", "node-id"), "required")
	require.ErrorContains(t, s.updateContainerClusterNodeID(context.Background(), "cluster-id", ""), "required")
	require.ErrorContains(t, s.updateContainerClusterNodeID(context.Background(), "cluster-id", "node-id"), "not available")
}
