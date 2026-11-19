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
	"k8s.io/utils/ptr"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

type cleanupState struct {
	Cluster      string
	NSXClusterID string
	Principals   map[string]cleanupPrincipal
}

type cleanupPrincipal struct {
	AccountUID         string
	CreateTime         *int64
	CertificateID      string
	CertificateDigest  string
	CertificateCreated *int64
}

func cleanupCertificateDigest(cert mpmodel.Certificate) string {
	if thumbprint := ptr.Deref(cert.LeafCertificateSha256Thumbprint, ""); thumbprint != "" {
		return thumbprint
	}
	if pem := ptr.Deref(cert.PemEncoded, ""); pem != "" {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(pem)))
	}
	return ""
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
			return fmt.Errorf("invalid cleanup state: %w", err)
		}
		if state.Cluster != cluster || state.NSXClusterID == "" || len(state.Principals) == 0 {
			return fmt.Errorf("invalid cleanup state for Supervisor %q", cluster)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		state = cleanupState{Cluster: cluster, Principals: map[string]cleanupPrincipal{}}
	} else {
		return fmt.Errorf("read cleanup state: %w", err)
	}

	for id, record := range state.Principals {
		if id == "" || record.AccountUID == "" {
			return fmt.Errorf("invalid cleanup state for Supervisor %q: missing principal ownership", cluster)
		}
	}

	cachedPrincipals := make(map[string]*mpmodel.PrincipalIdentity, len(principals))
	for _, obj := range principals {
		pi := obj.(*mpmodel.PrincipalIdentity)
		id := ptr.Deref(pi.Id, "")
		if id == "" {
			return fmt.Errorf("Supervisor-owned principal identity has no ID")
		}
		cachedPrincipals[id] = pi
		// Keep the original ownership record even if discovery sees a reused ID.
		if _, found := state.Principals[id]; found {
			continue
		}
		record := cleanupPrincipal{
			AccountUID:    nsxutil.FindTag(common.ConvertMPTagsToTags(pi.Tags), common.TagScopeNSXServiceAccountCRUID),
			CreateTime:    pi.CreateTime,
			CertificateID: ptr.Deref(pi.CertificateId, ""),
		}
		if record.CertificateID != "" {
			cert, err := s.NSXClient.CertificatesClient.Get(record.CertificateID, common.Bool(true), nil)
			switch {
			case cleanupNotFound(err):
				// Preserve the PI association for the ownership check, but
				// never delete a certificate first seen after this point.
			case err != nil:
				return fmt.Errorf("read certificate %q before cleanup: %w", record.CertificateID, err)
			default:
				record.CertificateDigest = cleanupCertificateDigest(cert)
				record.CertificateCreated = cert.CreateTime
				if record.CertificateDigest == "" {
					return fmt.Errorf("certificate %q has no fingerprint or PEM data", record.CertificateID)
				}
			}
		}
		state.Principals[id] = record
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
		// Save ownership and certificate identity before the first destructive call.
		if err := state.save(stateFile); err != nil {
			return fmt.Errorf("save cleanup state: %w", err)
		}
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
		if err := s.ClusterControlPlaneStore.Delete(ccp); err != nil {
			return fmt.Errorf("remove cluster control plane %q from cleanup cache: %w", *ccp.Id, err)
		}
	}

	if len(state.Principals) == 0 {
		return nil
	}
	for id, record := range state.Principals {
		if err := ctx.Err(); err != nil {
			return err
		}
		pi, err := s.NSXClient.PrincipalIdentitiesClient.Get(id)
		if err != nil && !cleanupNotFound(err) {
			return fmt.Errorf("read principal identity %q before deletion: %w", id, err)
		}
		if err == nil {
			tags := common.ConvertMPTagsToTags(pi.Tags)
			if ptr.Deref(pi.Id, "") != id || nsxutil.FindTag(tags, common.TagScopeCluster) != cluster ||
				nsxutil.FindTag(tags, common.TagScopeNSXServiceAccountCRUID) != record.AccountUID ||
				!ptr.Equal(pi.CreateTime, record.CreateTime) || ptr.Deref(pi.CertificateId, "") != record.CertificateID {
				return fmt.Errorf("principal identity %q no longer matches cleanup ownership", id)
			}
			if err := s.NSXClient.PrincipalIdentitiesClient.Delete(id); err != nil && !cleanupNotFound(err) {
				return fmt.Errorf("delete principal identity %q: %w", id, err)
			}
		}
		if cached := cachedPrincipals[id]; cached != nil {
			if err := s.PrincipalIdentityStore.Delete(cached); err != nil {
				return fmt.Errorf("remove principal identity %q from cleanup cache: %w", id, err)
			}
		}
	}
	var inUse map[string]bool
	for _, record := range state.Principals {
		id := record.CertificateID
		if record.CertificateDigest == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		cert, err := s.NSXClient.CertificatesClient.Get(id, common.Bool(true), nil)
		if cleanupNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read certificate %q before deletion: %w", id, err)
		}
		if ptr.Deref(cert.Id, "") != id || cleanupCertificateDigest(cert) != record.CertificateDigest ||
			!ptr.Equal(cert.CreateTime, record.CertificateCreated) || len(cert.UsedBy) > 0 {
			return fmt.Errorf("certificate %q no longer matches cleanup identity or is in use", id)
		}
		if inUse == nil {
			live, err := s.NSXClient.PrincipalIdentitiesClient.List()
			if err != nil {
				return fmt.Errorf("check certificate references before cleanup: %w", err)
			}
			if ptr.Deref(live.Cursor, "") != "" {
				return fmt.Errorf("cannot verify certificate references from a partial principal identity list")
			}
			inUse = make(map[string]bool, len(live.Results))
			for _, pi := range live.Results {
				inUse[ptr.Deref(pi.CertificateId, "")] = true
			}
		}
		if inUse[id] {
			return fmt.Errorf("certificate %q is still referenced by a principal identity", id)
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
	if err := os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
