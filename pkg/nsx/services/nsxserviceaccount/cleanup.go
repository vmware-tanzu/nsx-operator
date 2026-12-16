/* SPDX-License-Identifier: Apache-2.0 */

package nsxserviceaccount

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	vapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	mpmodel "github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

type cleanupState struct {
	Cluster      string
	NSXClusterID string
	Principals   map[string]string // PI ID to certificate ID
}

// CleanupGuestRegistrations removes the guest registration resources owned by the Supervisor.
func (s *NSXServiceAccountService) CleanupGuestRegistrations(ctx context.Context, stateFile string, deleteInventory func(string, context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cluster := s.NSXConfig.Cluster
	if cluster == "" {
		return fmt.Errorf("guest cleanup requires the Supervisor cluster ID")
	}
	principals := slices.DeleteFunc(s.PrincipalIdentityStore.List(), func(obj interface{}) bool {
		return !ownedBySupervisor(common.ConvertMPTagsToTags(obj.(*mpmodel.PrincipalIdentity).Tags), cluster)
	})
	controlPlanes := s.ownedControlPlanes()
	if stateFile == "" {
		stateFile = fmt.Sprintf(".nsx-cleanup-%x.json", sha256.Sum256([]byte(cluster)))
		if len(principals) == 0 && len(controlPlanes) == 0 {
			if _, err := os.Stat(stateFile); errors.Is(err, os.ErrNotExist) {
				return nil
			} else if err != nil {
				return err
			}
		}
	}
	// The state file is replaced by rename. Keep the lock on a stable sibling
	// inode, including across retries. Closing the descriptor releases it.
	lock, err := os.OpenFile(stateFile+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open cleanup lock: %w", err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock cleanup state %q: %w", stateFile, err)
	}
	var state cleanupState
	data, err := os.ReadFile(stateFile)
	if err == nil {
		if err := json.Unmarshal(data, &state); err != nil {
			return fmt.Errorf("read cleanup state: %w", err)
		}
		if state.Cluster != cluster || state.NSXClusterID == "" || len(state.Principals) == 0 {
			return fmt.Errorf("invalid cleanup state for Supervisor %q", cluster)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		state = cleanupState{Cluster: cluster, Principals: map[string]string{}}
	} else {
		return fmt.Errorf("read cleanup state: %w", err)
	}

	for _, obj := range principals {
		pi := obj.(*mpmodel.PrincipalIdentity)
		if pi.Id == nil || *pi.Id == "" {
			return fmt.Errorf("Supervisor-owned principal identity has no ID")
		}
		certificateID := ""
		if pi.CertificateId != nil {
			certificateID = *pi.CertificateId
		}
		if certificateID != "" || state.Principals[*pi.Id] == "" {
			state.Principals[*pi.Id] = certificateID
		}
	}

	for _, ccp := range controlPlanes {
		if ccp.Id == nil || *ccp.Id == "" {
			return fmt.Errorf("Supervisor-owned cluster control plane has no ID")
		}
		if ccp.NodeId == nil || *ccp.NodeId == "" {
			return fmt.Errorf("cannot clean guest inventory for cluster control plane %q without a node ID", *ccp.Id)
		}
	}

	// Supervisor IDs can be reused across NSX deployments. Verify the live
	// deployment before replaying any IDs from a previous cleanup.
	if len(state.Principals) > 0 {
		status, err := s.NSXClient.Cluster.HttpGet("api/v1/cluster/status")
		if err != nil {
			return fmt.Errorf("get NSX cluster status for cleanup: %w", err)
		}
		id, _ := status["cluster_id"].(string)
		if id == "" {
			return fmt.Errorf("NSX cluster status has no cluster ID")
		}
		if state.NSXClusterID != "" && state.NSXClusterID != id {
			return fmt.Errorf("cleanup state belongs to NSX cluster %q, connected to %q", state.NSXClusterID, id)
		}
		state.NSXClusterID = id
	}

	for _, ccp := range controlPlanes {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Preserve the CCP for retry until its guest inventory is gone.
		if err := deleteInventory(*ccp.NodeId, ctx); err != nil && !cleanupNotFound(err) {
			return fmt.Errorf("delete guest inventory %q: %w", *ccp.NodeId, err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.DeleteClusterControlPlane(ctx, *ccp.Id); err != nil && !cleanupNotFound(err) {
			return fmt.Errorf("delete cluster control plane %q: %w", *ccp.Id, err)
		}
	}

	if len(state.Principals) == 0 {
		return nil
	}
	// Persist certificate IDs before deleting the PIs that reference them.
	if err := state.save(stateFile); err != nil {
		return fmt.Errorf("save cleanup state: %w", err)
	}
	for id := range state.Principals {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.NSXClient.PrincipalIdentitiesClient.Delete(id); err != nil && !cleanupNotFound(err) {
			return fmt.Errorf("delete principal identity %q: %w", id, err)
		}
	}
	for _, id := range state.Principals {
		if id == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.NSXClient.CertificatesClient.Delete(id); err != nil && !cleanupNotFound(err) {
			return fmt.Errorf("delete certificate %q: %w", id, err)
		}
	}
	if err := os.Remove(stateFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove completed cleanup state: %w", err)
	}
	return nil
}

// Both cleanup phases must apply the same ownership filter to their NSX snapshots.
func (s *NSXServiceAccountService) ownedControlPlanes() []*model.ClusterControlPlane {
	if s.NSXConfig == nil || s.NSXConfig.CoeConfig == nil || s.NSXConfig.Cluster == "" {
		return nil
	}
	var owned []*model.ClusterControlPlane
	for _, obj := range s.ClusterControlPlaneStore.List() {
		ccp := obj.(*model.ClusterControlPlane)
		if ownedBySupervisor(ccp.Tags, s.NSXConfig.Cluster) {
			owned = append(owned, ccp)
		}
	}
	return owned
}

func ownedBySupervisor(tags []model.Tag, cluster string) bool {
	return nsxutil.FindTag(tags, common.TagScopeCluster) == cluster &&
		nsxutil.FindTag(tags, common.TagScopeNSXServiceAccountCRUID) != ""
}

func cleanupNotFound(err error) bool {
	var sdkNotFound vapierrors.NotFound
	var sdkNotFoundPointer *vapierrors.NotFound
	var resourceNotFound *nsxutil.ResourceNotFound
	return errors.Is(err, nsxutil.HttpNotFoundError) ||
		errors.As(err, &sdkNotFound) || errors.As(err, &sdkNotFoundPointer) || errors.As(err, &resourceNotFound)
}

func (s cleanupState) save(path string) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".nsx-cleanup-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := json.NewEncoder(file).Encode(s); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
