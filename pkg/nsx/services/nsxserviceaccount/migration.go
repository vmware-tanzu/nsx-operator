/* Copyright © 2026 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package nsxserviceaccount

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"

	"github.com/vmware/go-vmware-nsxt/containerinventory"
	mpmodel "github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/legacy/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

var errPrincipalIdentityNotFound = errors.New("principal identity not found")

// lockAccount serializes migration and certificate maintenance for an account.
func (s *NSXServiceAccountService) lockAccount(uid types.UID) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	lock := &s.accountLocks[h.Sum32()%uint32(len(s.accountLocks))]
	lock.Lock()
	return lock.Unlock
}

// MigrateRealizedNSXServiceAccount migrates an eligible legacy account. Each
// step is recovered from NSX state so a retry can resume after partial success.
func (s *NSXServiceAccountService) MigrateRealizedNSXServiceAccount(ctx context.Context, obj *v1alpha1.NSXServiceAccount) error {
	unlock := s.lockAccount(obj.UID)
	defer unlock()
	if obj.Status.MultiTenancy || !s.NSXClient.NSXCheckVersion(nsx.ServiceAccountMultiTenancy) {
		return nil
	}
	current := &v1alpha1.NSXServiceAccount{}
	if err := s.Client.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
		return err
	}
	if current.UID != obj.UID {
		return fmt.Errorf("account %s/%s was replaced before migration", obj.Namespace, obj.Name)
	}
	*obj = *current
	if obj.Status.MultiTenancy {
		return nil
	}
	namespace := &corev1.Namespace{}
	if err := s.Client.Get(ctx, types.NamespacedName{Name: obj.Namespace}, namespace); err != nil {
		return fmt.Errorf("get namespace %s: %w", obj.Namespace, err)
	}
	if !config.IsVPCNamespace(namespace) {
		if config.IsT1Namespace(namespace) {
			return nil
		}
		return fmt.Errorf("network provider is not available for namespace %s", obj.Namespace)
	}
	if s.VPCResolver == nil {
		return fmt.Errorf("VPC resolver is not available for namespace %s", obj.Namespace)
	}
	vpcPath, err := s.VPCResolver.GetNamespaceVPCPath(ctx, obj.Namespace)
	if err != nil {
		return err
	}
	if vpcPath == "" || obj.Status.ClusterName == "" || obj.Status.ClusterID == "" || obj.Status.VPCPath == "" {
		return fmt.Errorf("account %s/%s lacks a VPC path or existing cluster identity", obj.Namespace, obj.Name)
	}
	if len(obj.Status.Secrets) == 0 {
		return fmt.Errorf("account %s/%s has no certificate secret", obj.Namespace, obj.Name)
	}
	secret := &corev1.Secret{}
	if err := s.Client.Get(ctx, types.NamespacedName{Name: obj.Status.Secrets[0].Name, Namespace: obj.Status.Secrets[0].Namespace}, secret); err != nil {
		return err
	}
	if secret.Namespace != obj.Namespace {
		return fmt.Errorf("account %s/%s references a certificate in another namespace", obj.Namespace, obj.Name)
	}
	if err := validateServiceAccountSecretIdentity(secret, obj, ""); err != nil {
		return err
	}
	cert := string(secret.Data[SecretCertName])
	if cert == "" {
		return fmt.Errorf("account %s/%s has no client certificate", obj.Namespace, obj.Name)
	}
	ccp, err := s.NSXClient.ClusterControlPlanesClient.Get(siteId, enforcementpointId, obj.Status.ClusterName)
	if err != nil {
		return fmt.Errorf("get cluster control plane: %w", nsxutil.TransNSXApiError(err))
	}
	if (ccp.Id != nil && *ccp.Id != obj.Status.ClusterName) || !ccpOwnedByAccount(&ccp, obj.UID) || ptr.Deref(ccp.NodeId, "") != obj.Status.ClusterID {
		return fmt.Errorf("cluster control plane %s ownership or node ID does not match account", obj.Status.ClusterName)
	}
	if ccp.ScopePath != nil && *ccp.ScopePath != "" && *ccp.ScopePath != vpcPath {
		return fmt.Errorf("cluster control plane %s has unexpected scope %s", obj.Status.ClusterName, *ccp.ScopePath)
	}
	if s.NSXClient.NsxApiClient == nil || s.NSXClient.NsxApiClient.ContainerClustersApi == nil {
		return fmt.Errorf("container cluster client is not available")
	}
	cluster, _, err := s.NSXClient.NsxApiClient.ContainerClustersApi.GetContainerCluster(ctx, obj.Status.ClusterID)
	if err != nil {
		return fmt.Errorf("get container cluster %s: %w", obj.Status.ClusterID, err)
	}
	if cluster.ExternalId != obj.Status.ClusterID || (cluster.CniType != "" && cluster.CniType != "Antrea") {
		return fmt.Errorf("container cluster %s does not match the Antrea account", obj.Status.ClusterID)
	}
	if err := s.updateContainerClusterNodeID(ctx, cluster.ExternalId, *ccp.NodeId); err != nil {
		return err
	}

	// Keep both bindings until the inventory cluster reflects the new scope.
	legacyPath := ""
	if obj.Status.VPCPath != vpcPath && !containerClusterHasScope(cluster, vpcPath) {
		legacyPath = obj.Status.VPCPath
	}
	if err := s.ensureMigrationPrincipal(obj, cert, vpcPath, legacyPath); err != nil {
		return err
	}
	if ptr.Deref(ccp.ScopePath, "") == "" {
		ccp.ScopePath = &vpcPath
		// Avoid resending an unchanged certificate during a scope-only update.
		ccp.Certificate = nil
		if _, err := s.updateClusterControlPlane(obj.Status.ClusterName, ccp); err != nil {
			return fmt.Errorf("update cluster control plane scope: %w", err)
		}
	}
	if legacyPath != "" {
		cluster, _, err = s.NSXClient.NsxApiClient.ContainerClustersApi.GetContainerCluster(ctx, obj.Status.ClusterID)
		if err != nil {
			return fmt.Errorf("verify container cluster scope: %w", err)
		}
		if cluster.ExternalId != obj.Status.ClusterID || !containerClusterHasScope(cluster, vpcPath) {
			return fmt.Errorf("waiting for container cluster %s to adopt scope %s", obj.Status.ClusterID, vpcPath)
		}
		if err := s.ensureMigrationPrincipal(obj, cert, vpcPath, ""); err != nil {
			return err
		}
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &v1alpha1.NSXServiceAccount{}
		if err := s.Client.Get(ctx, client.ObjectKeyFromObject(obj), latest); err != nil {
			return err
		}
		if latest.UID != obj.UID {
			return fmt.Errorf("account %s/%s was replaced during migration", obj.Namespace, obj.Name)
		}
		latest.Status.VPCPath = vpcPath
		latest.Status.MultiTenancy = true
		if err := s.Client.Status().Update(ctx, latest); err != nil {
			return err
		}
		obj.ResourceVersion, obj.Status = latest.ResourceVersion, latest.Status
		return nil
	})
}

func containerClusterHasScope(cluster containerinventory.ContainerCluster, path string) bool {
	return len(cluster.Scope) == 1 && cluster.Scope[0].ScopeId == path
}

func migrationRoles(vpcPath, legacyPath string) []mpmodel.RolesForPath {
	roles := []mpmodel.RolesForPath{
		{Path: &readerPath, Roles: []mpmodel.Role{{Role: &readerRole}}},
		{Path: &vpcPath, Roles: []mpmodel.Role{{Role: &tenantVPCRole}}},
	}
	if legacyPath != "" {
		roles = append(roles, mpmodel.RolesForPath{Path: &legacyPath, Roles: []mpmodel.Role{{Role: &vpcRole}}})
	}
	return roles
}

func sameMigrationRoles(actual, expected []mpmodel.RolesForPath) bool {
	if len(actual) != len(expected) {
		return false
	}
	remaining := make(map[string]int, len(expected))
	for _, binding := range expected {
		remaining[ptr.Deref(binding.Path, "")+"\x00"+ptr.Deref(binding.Roles[0].Role, "")]++
	}
	for _, binding := range actual {
		if binding.Path == nil || len(binding.Roles) != 1 || binding.Roles[0].Role == nil {
			return false
		}
		key := *binding.Path + "\x00" + *binding.Roles[0].Role
		if remaining[key] == 0 {
			return false
		}
		remaining[key]--
	}
	return true
}

func (s *NSXServiceAccountService) ensureMigrationPrincipal(obj *v1alpha1.NSXServiceAccount, cert, vpcPath, legacyPath string) error {
	name := obj.Status.ClusterName
	pi, err := s.findOwnedPrincipalIdentity(name, obj)
	if err != nil && !errors.Is(err, errPrincipalIdentityNotFound) {
		return err
	}
	roles := migrationRoles(vpcPath, legacyPath)
	certID := ""
	if pi != nil {
		same, err := s.piHasCertificate(pi, cert)
		if err != nil {
			return err
		}
		if !same {
			return fmt.Errorf("principal identity %s certificate does not match the account secret", name)
		}
		if sameMigrationRoles(pi.RolesForPaths, roles) {
			return s.PrincipalIdentityStore.Add(pi)
		}
		certID = ptr.Deref(pi.CertificateId, "")
		if certID == "" || ptr.Deref(pi.Id, "") == "" {
			return fmt.Errorf("principal identity %s has no certificate or identity ID", name)
		}
		if err := s.NSXClient.PrincipalIdentitiesClient.Delete(*pi.Id); err != nil {
			return fmt.Errorf("delete principal identity %s: %w", name, nsxutil.TransNSXApiError(err))
		}
		if err := s.PrincipalIdentityStore.Delete(pi); err != nil {
			return err
		}
	} else {
		certID, err = s.findCertificateID(cert)
		if err != nil {
			return fmt.Errorf("find account certificate: %w", err)
		}
		if certID == "" {
			return fmt.Errorf("account certificate for %s is not yet available in NSX search", name)
		}
	}
	created, err := s.NSXClient.PrincipalIdentitiesClient.Create(mpmodel.PrincipalIdentity{
		Name: &name, NodeId: &name, CertificateId: &certID, IsProtected: &isProtectedTrue,
		RolesForPaths: roles, Tags: common.ConvertTagsToMPTags(s.buildBasicTags(obj)),
	})
	if err != nil {
		return fmt.Errorf("create migrated principal identity %s: %w", name, nsxutil.TransNSXApiError(err))
	}
	if ptr.Deref(created.Id, "") == "" {
		return fmt.Errorf("created principal identity %s has no ID", name)
	}
	if (created.Name != nil && *created.Name != name) || (created.NodeId != nil && *created.NodeId != name) ||
		(created.CertificateId != nil && *created.CertificateId != certID) {
		return fmt.Errorf("created principal identity %s has unexpected identity or certificate", name)
	}
	if created.Name == nil {
		created.Name = &name
	}
	if created.NodeId == nil {
		created.NodeId = &name
	}
	if created.CertificateId == nil {
		created.CertificateId = &certID
	}
	if created.RolesForPaths == nil {
		created.RolesForPaths = roles
	}
	if created.Tags == nil {
		created.Tags = common.ConvertTagsToMPTags(s.buildBasicTags(obj))
	}
	return s.PrincipalIdentityStore.Add(&created)
}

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
