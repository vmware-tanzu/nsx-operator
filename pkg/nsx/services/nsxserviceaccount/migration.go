/* Copyright © 2026 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package nsxserviceaccount

import (
	"context"
	"fmt"

	"github.com/vmware/go-vmware-nsxt/containerinventory"
)

// updateContainerClusterNodeID sets the CCP node ID on an existing inventory
// cluster. The caller must first verify that the cluster belongs to the account.
func (s *NSXServiceAccountService) updateContainerClusterNodeID(ctx context.Context, clusterID, nodeID string) error {
	if clusterID == "" || nodeID == "" {
		return fmt.Errorf("container cluster ID and control plane node ID are required")
	}
	if s.NSXClient == nil || s.NSXClient.NsxApiClient == nil || s.NSXClient.NsxApiClient.ContainerInventoryApi == nil {
		return fmt.Errorf("container inventory client is not available")
	}
	_, err := s.NSXClient.NsxApiClient.ContainerInventoryApi.AddContainerInventoryUpdateUpdates(ctx, clusterID,
		containerinventory.ContainerInventoryData{ContainerInventoryObjects: []containerinventory.ContainerInventoryObject{{
			ObjectUpdateType: "UPDATE",
			ContainerObject: map[string]interface{}{
				"resource_type": "ContainerCluster",
				"external_id":   clusterID,
				"node_id":       nodeID,
			},
		}}})
	if err != nil {
		return fmt.Errorf("update node ID for container cluster %s: %w", clusterID, err)
	}
	return nil
}
