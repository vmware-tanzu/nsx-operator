/* Copyright © 2022 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package nsxserviceaccount

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	vapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	mpmodel "github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/keymutex"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/legacy/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

const (
	siteId                = "default"
	enforcementpointId    = "default"
	PortRestAPI           = "rest-api"
	PortNumRestAPI        = 10091
	PortNSXRPCFwdProxy    = "nsx-rpc-fwd-proxy"
	PortNumNSXRPCFwdProxy = 10092
	// #nosec G101: false positive triggered by variable name which includes "secret"
	SecretSuffix   = "-nsx-cert"
	SecretCAName   = "ca.crt"
	SecretCertName = "tls.crt"
	SecretKeyName  = "tls.key"
	CAName         = "ca.crt"
)

var (
	log = logger.Log

	isProtectedTrue = true
	vpcRole         = "ccp_internal_operator"
	readerPath      = "/"
	readerRole      = "cluster_info_reader"

	antreaClusterResourceType  = "AntreaClusterControlPlane"
	revision1                  = int64(1)
	principalAlreadyExistsCode = int64(2039)

	proxyLabels = map[string]string{"mgmt-proxy.antrea-nsx.vmware.com": ""}
	// Reconciliation and garbage collection can operate on the same Secret and NSX identity.
	accountLocks = keymutex.NewHashed(64)
)

type NSXServiceAccountService struct {
	common.Service
	PrincipalIdentityStore   *PrincipalIdentityStore
	ClusterControlPlaneStore *ClusterControlPlaneStore
}

// InitializeNSXServiceAccount sync NSX resources
func InitializeNSXServiceAccount(service common.Service) (*NSXServiceAccountService, error) {
	return InitializeNSXServiceAccountWithContext(context.Background(), service)
}

// InitializeNSXServiceAccountWithContext bounds the wait for NSX store discovery.
func InitializeNSXServiceAccountWithContext(ctx context.Context, service common.Service) (*NSXServiceAccountService, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wg := sync.WaitGroup{}
	// Each store can report one failure after the caller has returned.
	fatalErrors := make(chan error, 2)

	wg.Add(2)
	nsxServiceAccountService := &NSXServiceAccountService{Service: service}

	nsxServiceAccountService.SetUpStore()
	go nsxServiceAccountService.InitializeResourceStore(&wg, fatalErrors, common.ResourceTypePrincipalIdentity, nil, nsxServiceAccountService.PrincipalIdentityStore)
	go nsxServiceAccountService.InitializeResourceStore(&wg, fatalErrors, common.ResourceTypeClusterControlPlane, nil, nsxServiceAccountService.ClusterControlPlaneStore)
	go func() {
		wg.Wait()
		close(fatalErrors)
	}()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case err := <-fatalErrors:
		return nsxServiceAccountService, err
	}
}

func (s *NSXServiceAccountService) SetUpStore() {
	s.PrincipalIdentityStore = &PrincipalIdentityStore{ResourceStore: common.ResourceStore{
		Indexer:     cache.NewIndexer(keyFunc, cache.Indexers{common.TagScopeNSXServiceAccountCRUID: indexFunc}),
		BindingType: mpmodel.PrincipalIdentityBindingType(),
	}}
	s.ClusterControlPlaneStore = &ClusterControlPlaneStore{ResourceStore: common.ResourceStore{
		Indexer:     cache.NewIndexer(keyFunc, cache.Indexers{common.TagScopeNSXServiceAccountCRUID: indexFunc}),
		BindingType: model.ClusterControlPlaneBindingType(),
	}}
}

type secretOwnership int

const (
	secretOwnedByCurrentCR secretOwnership = iota
	secretOwnedByOlderCR
	secretOwnedByOther
)

func evaluateSecretOwnership(secret *v1.Secret, obj *v1alpha1.NSXServiceAccount) secretOwnership {
	kind := obj.Kind
	if kind == "" {
		kind = "NSXServiceAccount"
	}
	for _, ref := range secret.OwnerReferences {
		if ref.UID == obj.UID {
			return secretOwnedByCurrentCR
		}
		if len(secret.OwnerReferences) == 1 && ref.UID != "" &&
			(ref.Kind == kind || ref.Kind == "NSXServiceAccount") && ref.Name == obj.Name {
			gv, err := schema.ParseGroupVersion(ref.APIVersion)
			if err == nil && gv.Group == v1alpha1.SchemeGroupVersion.Group {
				return secretOwnedByOlderCR
			}
		}
	}
	return secretOwnedByOther
}

// validateServiceAccountSecretIdentity checks that credentials still belong to this account.
func validateServiceAccountSecretIdentity(secret *v1.Secret, obj *v1alpha1.NSXServiceAccount, expectedUID types.UID) error {
	if expectedUID != "" && secret.UID != expectedUID {
		return fmt.Errorf("secret %s/%s was replaced concurrently (UID changed from %s to %s)", secret.Namespace, secret.Name, expectedUID, secret.UID)
	}
	if !secret.DeletionTimestamp.IsZero() {
		return fmt.Errorf("secret %s/%s is being deleted, retrying later", secret.Namespace, secret.Name)
	}
	if evaluateSecretOwnership(secret, obj) != secretOwnedByCurrentCR {
		return fmt.Errorf("secret %s/%s is no longer owned by current NSXServiceAccount %s (UID %s)", secret.Namespace, secret.Name, obj.Name, obj.UID)
	}
	return nil
}

// reusableServiceAccountCertificate validates credentials before reusing them on a retry.
func reusableServiceAccountCertificate(secret *v1.Secret, normalizedClusterName string, rotate bool, now time.Time) bool {
	pair, err := tls.X509KeyPair(secret.Data[SecretCertName], secret.Data[SecretKeyName])
	if err != nil || len(pair.Certificate) != 1 {
		return false
	}
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || cert.Subject.CommonName != normalizedClusterName || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return false
	}
	// Require a single common name so consumers cannot interpret the subject differently.
	commonNames := 0
	for _, attribute := range cert.Subject.Names {
		if attribute.Type.Equal([]int{2, 5, 4, 3}) {
			commonNames++
		}
	}
	if commonNames != 1 {
		return false
	}
	return !rotate || !now.AddDate(0, 0, util.DefaultRotateDays).After(cert.NotAfter)
}

// ensureServiceAccountSecret persists usable credentials before NSX is updated.
func (s *NSXServiceAccountService) ensureServiceAccountSecret(ctx context.Context, obj *v1alpha1.NSXServiceAccount, normalizedClusterName string, rotate bool) (*v1.Secret, error) {
	secretName := obj.Name + SecretSuffix
	secretNamespace := obj.Namespace

	kind := obj.Kind
	if kind == "" {
		kind = "NSXServiceAccount"
	}
	apiVersion := obj.APIVersion
	if apiVersion == "" {
		apiVersion = v1alpha1.SchemeGroupVersion.String()
	}

	// 1. Inspect existing Secret and validate ownership.
	// Reuse existing certificate and key across retries if already owned by this CR.
	var cert, key string
	existingSecret := &v1.Secret{}
	foundExistingSecret := false
	err := s.Client.Get(ctx, types.NamespacedName{Name: secretName, Namespace: secretNamespace}, existingSecret)
	if err == nil {
		foundExistingSecret = true
		if !existingSecret.DeletionTimestamp.IsZero() {
			return nil, fmt.Errorf("secret %s/%s is being deleted, retrying later", secretNamespace, secretName)
		}
		ownership := evaluateSecretOwnership(existingSecret, obj)
		switch ownership {
		case secretOwnedByCurrentCR:
			if reusableServiceAccountCertificate(existingSecret, normalizedClusterName, rotate, time.Now()) {
				cert = string(existingSecret.Data[SecretCertName])
				key = string(existingSecret.Data[SecretKeyName])
			}
		case secretOwnedByOlderCR:
			currentAccount := &v1alpha1.NSXServiceAccount{}
			if err := s.Client.Get(ctx, client.ObjectKeyFromObject(obj), currentAccount); err != nil {
				return nil, err
			}
			if currentAccount.UID != obj.UID || !currentAccount.DeletionTimestamp.IsZero() ||
				currentAccount.CreationTimestamp.Before(&existingSecret.CreationTimestamp) {
				return nil, fmt.Errorf("cannot confirm that Secret %s/%s belongs to an older NSXServiceAccount", secretNamespace, secretName)
			}
			log.Info("Deleting stale secret belonging to older NSXServiceAccount CR", "secret", secretName, "namespace", secretNamespace)
			if err := s.Client.Delete(ctx, existingSecret, client.Preconditions{UID: &existingSecret.UID, ResourceVersion: &existingSecret.ResourceVersion}); err != nil && !errors.IsNotFound(err) {
				return nil, fmt.Errorf("failed to delete stale secret %s/%s: %w", secretNamespace, secretName, err)
			}
			return nil, fmt.Errorf("stale secret %s/%s was deleted, retrying reconcile", secretNamespace, secretName)
		default:
			return nil, fmt.Errorf("secret %s/%s already exists but is not owned by current NSXServiceAccount %s (UID %s)", secretNamespace, secretName, obj.Name, obj.UID)
		}
	} else if !errors.IsNotFound(err) {
		return nil, err
	}

	// 2. Generate certificate if not reused from existing owned secret
	if cert == "" || key == "" {
		subject := util.DefaultSubject
		subject.CommonName = normalizedClusterName
		validDays := util.DefaultValidDays
		if s.NSXClient.NSXCheckVersion(nsx.ServiceAccountCertRotation) && obj.Spec.EnableCertRotation {
			validDays = util.DefaultValidDaysWithRotation
		}
		cert, key, err = util.GenerateCertificate(&subject, validDays)
		if err != nil {
			return nil, err
		}
	}

	// 3. Persist Secret to Kubernetes first so credentials exist and can be recovered across retries
	desiredSecret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: secretNamespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: apiVersion,
				Kind:       kind,
				Name:       obj.Name,
				UID:        obj.UID,
			}},
		},
		Data: map[string][]byte{SecretCertName: []byte(cert), SecretKeyName: []byte(key), CAName: s.NSXConfig.GetCACert()},
	}
	if foundExistingSecret {
		configuredCA := desiredSecret.Data[CAName]
		if bytes.Equal(existingSecret.Data[SecretCertName], desiredSecret.Data[SecretCertName]) &&
			bytes.Equal(existingSecret.Data[SecretKeyName], desiredSecret.Data[SecretKeyName]) &&
			(len(configuredCA) == 0 || bytes.Equal(existingSecret.Data[CAName], configuredCA)) {
			return existingSecret, nil
		}
		err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latestSecret := &v1.Secret{}
			if err := s.Client.Get(ctx, types.NamespacedName{Name: secretName, Namespace: secretNamespace}, latestSecret); err != nil {
				return err
			}
			if err := validateServiceAccountSecretIdentity(latestSecret, obj, existingSecret.UID); err != nil {
				return err
			}
			certData, keyData := desiredSecret.Data[SecretCertName], desiredSecret.Data[SecretKeyName]
			// Prefer a valid pair written since our initial read. Keep other
			// data and owner references from the latest Secret intact.
			if (!bytes.Equal(latestSecret.Data[SecretCertName], existingSecret.Data[SecretCertName]) ||
				!bytes.Equal(latestSecret.Data[SecretKeyName], existingSecret.Data[SecretKeyName])) &&
				reusableServiceAccountCertificate(latestSecret, normalizedClusterName, rotate, time.Now()) {
				certData, keyData = latestSecret.Data[SecretCertName], latestSecret.Data[SecretKeyName]
			}
			if latestSecret.Data == nil {
				latestSecret.Data = make(map[string][]byte)
			}
			latestSecret.Data[SecretCertName] = certData
			latestSecret.Data[SecretKeyName] = keyData
			if len(configuredCA) > 0 {
				latestSecret.Data[CAName] = configuredCA
			}
			if err := s.Client.Update(ctx, latestSecret); err != nil {
				return err
			}
			desiredSecret = latestSecret
			return nil
		})
		if err != nil {
			return nil, err
		}
	} else if err := s.Client.Create(ctx, desiredSecret); err != nil {
		// AlreadyExists can follow a cache miss. Requeue without overwriting the
		// existing credentials; the next reconcile will inspect and reuse them.
		return nil, err
	}

	return desiredSecret, nil
}

func (s *NSXServiceAccountService) managerHosts() ([]string, error) {
	var hosts []string
	for _, manager := range s.NSXConfig.NsxApiManagers {
		host, _, err := nsx.ParseEndpointURL(manager)
		if err != nil {
			return nil, err
		}
		hosts = append(hosts, host)
	}
	return hosts, nil
}

func lockServiceAccount(key types.NamespacedName) func() {
	id := key.String()
	accountLocks.LockKey(id)
	return func() { _ = accountLocks.UnlockKey(id) }
}

func (s *NSXServiceAccountService) CreateOrUpdateNSXServiceAccount(ctx context.Context, obj *v1alpha1.NSXServiceAccount) error {
	defer lockServiceAccount(client.ObjectKeyFromObject(obj))()
	managerHosts, err := s.managerHosts()
	if err != nil {
		return err
	}
	normalizedClusterName, err := s.getClusterName(obj.UID, obj.Namespace, obj.Name)
	if err != nil {
		return err
	}
	vpcPath := s.serviceAccountVPCPath(obj.Namespace)

	// get proxy
	proxyEndpoints, err := s.getProxyEndpoints(ctx, obj)
	if err != nil {
		return err
	}

	rotate := obj.Spec.EnableCertRotation && s.NSXClient.NSXCheckVersion(nsx.ServiceAccountCertRotation)
	secret, err := s.ensureServiceAccountSecret(ctx, obj, normalizedClusterName, rotate)
	if err != nil {
		return err
	}

	// Reuse the recorded ClusterID, if any, so that PI/CCP missing from NSX (e.g. after an NSX restore)
	// are recreated with the same node ID, while existing ones just get their certificates updated.
	// Note: the NSX cluster control plane API doesn't allow updating node_id (aka clusterID), so
	// reusing existingClusterId here is safe. NSX will not allow an arbitrary obj.Status.ClusterID
	// value to impersonate another cluster's control plane.
	var existingClusterId *string
	if obj.Status.ClusterID != "" {
		existingClusterId = &obj.Status.ClusterID
	}
	clusterId, err := s.createPIAndCCP(normalizedClusterName, vpcPath, string(secret.Data[SecretCertName]), existingClusterId, obj)
	if err != nil {
		return err
	}

	// Preserve status fields maintained by other operations.
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latestObj := &v1alpha1.NSXServiceAccount{}
		if err := s.Client.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, latestObj); err != nil {
			return err
		}
		latestObj.Status.Phase = v1alpha1.NSXServiceAccountPhaseRealized
		latestObj.Status.Reason = "Success"
		latestObj.Status.Conditions = GenerateNSXServiceAccountConditions(
			latestObj.Status.Conditions, latestObj.Generation, metav1.ConditionTrue,
			v1alpha1.ConditionReasonRealizationSuccess, "Success.")
		latestObj.Status.NSXManagers = managerHosts
		latestObj.Status.ClusterID = clusterId
		latestObj.Status.ClusterName = normalizedClusterName
		latestObj.Status.Secrets = []v1alpha1.NSXSecret{{Name: secret.Name, Namespace: secret.Namespace}}
		latestObj.Status.VPCPath = vpcPath
		latestObj.Status.ProxyEndpoints = proxyEndpoints
		if err := s.Client.Status().Update(ctx, latestObj); err != nil {
			return err
		}
		obj.ResourceVersion = latestObj.ResourceVersion
		obj.Status = latestObj.Status
		return nil
	})
}

// RestoreRealizedNSXServiceAccount restores missing PI/CCP resources for a realized
// NSXServiceAccount, including a PI left behind by a failed CCP restore.
func (s *NSXServiceAccountService) RestoreRealizedNSXServiceAccount(ctx context.Context, obj *v1alpha1.NSXServiceAccount) error {
	defer lockServiceAccount(client.ObjectKeyFromObject(obj))()
	normalizedClusterName, err := s.getClusterName(obj.UID, obj.Namespace, obj.Name)
	if err != nil {
		return err
	}

	pi, err := s.principalForCluster(obj.UID, normalizedClusterName)
	if err != nil {
		return err
	}
	hasCCP := len(s.ClusterControlPlaneStore.GetByIndex(common.TagScopeNSXServiceAccountCRUID, string(obj.UID))) > 0
	ccpObj := s.ClusterControlPlaneStore.GetByKey(normalizedClusterName)
	var ccp *model.ClusterControlPlane
	if ccpObj != nil {
		ccp = ccpObj.(*model.ClusterControlPlane)
	}
	if hasCCP != (ccp != nil) {
		return fmt.Errorf("PI/CCP doesn't match")
	}
	if ccp != nil && !ccpOwnedByAccount(ccp, obj.UID) {
		return fmt.Errorf("PI or CCP for cluster %q is not owned by NSXServiceAccount UID %s", normalizedClusterName, obj.UID)
	}

	secretKey := types.NamespacedName{Namespace: obj.Namespace, Name: obj.Name + SecretSuffix}
	secret := &v1.Secret{}
	err = s.Client.Get(ctx, secretKey, secret)
	if err != nil && !errors.IsNotFound(err) {
		return err
	}
	ownership := evaluateSecretOwnership(secret, obj)
	if err == nil && ownership != secretOwnedByOlderCR {
		if err := validateServiceAccountSecretIdentity(secret, obj, ""); err != nil {
			return err
		}
	}
	replaceCredentials := ownership != secretOwnedByCurrentCR || !reusableServiceAccountCertificate(secret, normalizedClusterName, false, time.Now())
	if replaceCredentials {
		// Status cannot authorize a legacy name. It can flag an account that
		// would need a rename before issuing replacement credentials.
		if pi == nil && !hasCCP && s.NSXConfig.LegacyNSXServiceAccountNames[string(obj.UID)] == "" &&
			obj.Status.ClusterName != "" && obj.Status.ClusterName != normalizedClusterName {
			return fmt.Errorf("cannot restore NSXServiceAccount %s: no trusted NSX identity remains for the recorded cluster name %q; configure the original name in [nsx_service_account_legacy_names]",
				client.ObjectKeyFromObject(obj), obj.Status.ClusterName)
		}
	}
	if ccp == nil {
		if requeueAfter, skip := CCPConnectionCapacityFullBackoffRequeue(time.Now()); skip {
			log.Info("skipping NSX API calls for restore while cluster control plane connection capacity backoff is active",
				"nsxserviceaccount", types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, "requeueAfter", requeueAfter)
			return CCPBackoffError{RequeueAfter: requeueAfter}
		}
	}
	// Refresh a missing or potentially stale CCP. This recovers a successful
	// write whose response was lost and supplies the revision for any update.
	retryCCPUpdate := false
	if ccp == nil || replaceCredentials || !samePEMCertificate(ptr.Deref(ccp.Certificate, ""), string(secret.Data[SecretCertName])) {
		current, readErr := s.NSXClient.ClusterControlPlanesClient.Get(siteId, enforcementpointId, normalizedClusterName)
		if readErr != nil {
			readErr = nsxutil.TransNSXApiError(readErr)
			nsxErr, isNSXError := readErr.(*nsxutil.NSXApiError)
			if !isNSXError || nsxErr.Type() != vapierrors.ErrorType_NOT_FOUND {
				return fmt.Errorf("read cluster control plane %q: %w", normalizedClusterName, readErr)
			}
			if ccp != nil {
				if err := s.ClusterControlPlaneStore.Delete(ccp); err != nil {
					return err
				}
				ccp = nil
				if err := checkCCPCapacityBackoff(); err != nil {
					return err
				}
			}
		} else {
			if ptr.Deref(current.Id, "") != normalizedClusterName || !ccpOwnedByAccount(&current, obj.UID) {
				return fmt.Errorf("cluster control plane %q is not owned by NSXServiceAccount UID %s", normalizedClusterName, obj.UID)
			}
			if ptr.Deref(current.MarkedForDelete, false) {
				return fmt.Errorf("cluster control plane %q is marked for deletion", normalizedClusterName)
			}
			// A redacted GET cannot resolve a known mismatch. Keep the previous
			// observation in the store until a write succeeds, but use the live revision.
			if ptr.Deref(current.Certificate, "") == "" && ccp != nil && ptr.Deref(ccp.Certificate, "") != "" {
				retryCCPUpdate = true
			} else if err := s.ClusterControlPlaneStore.Add(&current); err != nil {
				return err
			}
			ccp = &current
		}
	}
	if ccp != nil && (replaceCredentials || pi == nil) && ptr.Deref(ccp.Certificate, "") == "" {
		return fmt.Errorf("cannot restore credentials in Secret %s: certificate for cluster control plane %q is unavailable",
			secretKey, normalizedClusterName)
	}
	if replaceCredentials {
		// Persist the replacement once. Reconcile retries reuse it if either
		// NSX write fails or the operator restarts.
		secret, err = s.ensureServiceAccountSecret(ctx, obj, normalizedClusterName, false)
		if err != nil {
			return err
		}
	}
	cert := secret.Data[SecretCertName]
	if pi != nil && ccp != nil {
		same, err := s.piHasCertificate(pi, string(cert))
		if err != nil {
			return fmt.Errorf("failed to read certificate %q for principal identity %q in cluster %q: %w",
				ptr.Deref(pi.CertificateId, ""), ptr.Deref(pi.Id, ""), normalizedClusterName, err)
		}
		if !same {
			if err := s.updatePICert(pi, normalizedClusterName, string(cert), obj.UID); err != nil {
				return err
			}
		}
		// NSX can omit the certificate. Only write when we have observed a
		// different certificate, since NSX rejects an unchanged CCP update.
		if retryCCPUpdate || (ptr.Deref(ccp.Certificate, "") != "" && !samePEMCertificate(*ccp.Certificate, string(cert))) {
			updated := *ccp
			certificate := string(cert)
			updated.Certificate = &certificate
			if _, err := s.updateClusterControlPlane(normalizedClusterName, updated); err != nil {
				return fmt.Errorf("update certificate for cluster control plane %q: %w", normalizedClusterName, err)
			}
		}
		return s.repairSecretReference(ctx, obj, secretKey)
	}

	log.Info("Start to restore realized resource", "nsxserviceaccount", types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace})

	vpcPath := s.serviceAccountVPCPath(obj.Namespace)
	if ccp != nil && ptr.Deref(ccp.VhcPath, "") != "" {
		vpcPath = *ccp.VhcPath
	}
	if pi != nil {
		for _, binding := range pi.RolesForPaths {
			if binding.Path == nil || *binding.Path == "" {
				continue
			}
			for _, role := range binding.Roles {
				if ptr.Deref(role.Role, "") == vpcRole {
					vpcPath = *binding.Path
				}
			}
		}
	}
	existingClusterId := obj.Status.ClusterID

	// restore PI and CCP
	if _, err = s.createPIAndCCP(normalizedClusterName, vpcPath, string(cert), &existingClusterId, obj); err != nil {
		return err
	}
	return s.repairSecretReference(ctx, obj, secretKey)
}

func (s *NSXServiceAccountService) repairSecretReference(ctx context.Context, obj *v1alpha1.NSXServiceAccount, key types.NamespacedName) error {
	want := []v1alpha1.NSXSecret{{Namespace: key.Namespace, Name: key.Name}}
	if reflect.DeepEqual(obj.Status.Secrets, want) {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &v1alpha1.NSXServiceAccount{}
		if err := s.Client.Get(ctx, client.ObjectKeyFromObject(obj), latest); err != nil {
			return err
		}
		if latest.UID != obj.UID || !latest.DeletionTimestamp.IsZero() {
			return fmt.Errorf("NSXServiceAccount %s was replaced or is being deleted", client.ObjectKeyFromObject(obj))
		}
		if !reflect.DeepEqual(latest.Status.Secrets, want) {
			latest.Status.Secrets = want
			if err := s.Client.Status().Update(ctx, latest); err != nil {
				return err
			}
		}
		obj.ResourceVersion, obj.Status = latest.ResourceVersion, latest.Status
		return nil
	})
}

// Standalone Antrea–NSX uses this VPC-shaped path as a synthetic NSX
// scope shared by the PI role binding and CCP registration.
func (s *NSXServiceAccountService) serviceAccountVPCPath(namespace string) string {
	// TODO: Use WCPConfig.NSXTProject when WCPConfig.EnableWCPVPCNetwork is true.
	return fmt.Sprintf("/orgs/default/projects/%s/vpcs/%s-default-vpc", util.NormalizeId(s.NSXConfig.CoeConfig.Cluster), namespace)
}

func (s *NSXServiceAccountService) createPIAndCCP(normalizedClusterName string, vpcPath string, cert string, existingClusterId *string, obj *v1alpha1.NSXServiceAccount) (string, error) {
	account := client.ObjectKeyFromObject(obj)
	hasCCP := len(s.ClusterControlPlaneStore.GetByIndex(common.TagScopeNSXServiceAccountCRUID, string(obj.UID))) > 0
	ccpObj := s.ClusterControlPlaneStore.GetByKey(normalizedClusterName)
	if !hasCCP != (ccpObj == nil) {
		return "", fmt.Errorf("old CCP exists")
	}
	if ccpObj != nil {
		ccp := ccpObj.(*model.ClusterControlPlane)
		if !ccpOwnedByAccount(ccp, obj.UID) {
			return "", fmt.Errorf("cluster control plane %q is not owned by NSXServiceAccount %s (UID %s)", normalizedClusterName, account, obj.UID)
		}
	}
	// Only new CCPs consume capacity. Allow credential updates for existing
	// accounts even when another account has exhausted the connection limit.
	if ccpObj == nil {
		if err := checkCCPCapacityBackoff(); err != nil {
			return "", err
		}
	}
	pi, err := s.principalForCluster(obj.UID, normalizedClusterName)
	if err != nil {
		return "", err
	}
	if pi == nil {
		log.Info("Creating principal identity for NSXServiceAccount", "nsxserviceaccount", account,
			"uid", obj.UID, "cluster", normalizedClusterName, "hasCCPForUID", hasCCP, "hasCCPForCluster", ccpObj != nil)
		pi, err := s.NSXClient.WithCertificateClient.Create(mpmodel.PrincipalIdentityWithCertificate{
			IsProtected: &isProtectedTrue,
			Name:        &normalizedClusterName,
			NodeId:      &normalizedClusterName,
			Role:        nil,
			RolesForPaths: []mpmodel.RolesForPath{{
				Path: &readerPath,
				Roles: []mpmodel.Role{{
					Role: &readerRole,
				}},
			}, {
				Path: &vpcPath,
				Roles: []mpmodel.Role{{
					Role: &vpcRole,
				}},
			}},
			CertificatePem: &cert,
			Tags:           common.ConvertTagsToMPTags(s.buildBasicTags(obj)),
		})
		err = nsxutil.TransNSXApiError(err)
		if err != nil {
			if !nsxutil.HasAnyErrorCode(err, principalAlreadyExistsCode) {
				return "", err
			}
			// NSX may have committed the PI before a failed response reached us.
			// Only adopt an exact identity owned by this NSXServiceAccount.
			existing, findErr := s.findOwnedPrincipalIdentity(normalizedClusterName, obj)
			if findErr != nil {
				return "", fmt.Errorf("failed to create principal identity %q for NSXServiceAccount %s (UID %s) due to an existing identity, then failed to recover it: %w",
					normalizedClusterName, account, obj.UID, findErr)
			}
			log.Info("Recovering existing principal identity after duplicate create", "nsxserviceaccount", account,
				"uid", obj.UID, "cluster", normalizedClusterName, "principalIdentityID", *existing.Id)
			if err := s.PrincipalIdentityStore.Add(existing); err != nil {
				return "", err
			}
			if findErr = s.updatePICert(existing, normalizedClusterName, cert, obj.UID); findErr != nil {
				return "", findErr
			}
		} else if err := s.PrincipalIdentityStore.Add(&pi); err != nil {
			return "", err
		}
	} else {
		// The cert is reused from the Secret across reconciles, so the PI may already
		// hold it (e.g. a duplicate reconcile right after a successful one). NSX rejects
		// importing the same certificate again with MP2038, so only update on a change.
		same, err := s.piHasCertificate(pi, cert)
		if err != nil {
			return "", err
		}
		if same {
			log.Info("PI already has the certificate, skip updating it", "PrincipalIdentity", normalizedClusterName)
		} else {
			log.Info("Updating existing principal identity certificate", "nsxserviceaccount", account,
				"uid", obj.UID, "cluster", normalizedClusterName, "principalIdentityID", ptr.Deref(pi.Id, ""))
			if err := s.updatePICert(pi, normalizedClusterName, cert, obj.UID); err != nil {
				return "", err
			}
		}
	}

	// Prepare a new CCP or update the existing CCP with the same persisted certificate.
	ccp := model.ClusterControlPlane{
		Revision: &revision1, ResourceType: &antreaClusterResourceType,
		VhcPath: &vpcPath, NodeId: existingClusterId, Tags: s.buildBasicTags(obj),
	}
	if ccpObj != nil {
		ccp = *ccpObj.(*model.ClusterControlPlane)
	} else if err := checkCCPCapacityBackoff(); err != nil {
		// Another worker may have discovered full capacity during the PI call.
		return "", err
	}
	updated := ccp
	if ccp.Certificate != nil && samePEMCertificate(*ccp.Certificate, cert) {
		// The cert is reused from the Secret across reconciles, so the CCP may already
		// hold it. NSX rejects re-sending an unchanged CCP (HTTP 500, error code 100),
		// so only write the CCP when its certificate changes.
		log.Debug("CCP already has the certificate, skip updating it")
	} else {
		ccp.Certificate = &cert
		var err error
		updated, err = s.updateClusterControlPlane(normalizedClusterName, ccp)
		if err != nil {
			return "", err
		}
	}
	nodeID := updated.NodeId
	if nodeID == nil {
		nodeID = ccp.NodeId
	}
	if nodeID == nil || *nodeID == "" {
		nodeID = existingClusterId
	}
	if nodeID == nil || *nodeID == "" {
		return "", fmt.Errorf("cluster control plane %s has no node ID", normalizedClusterName)
	}
	// Preserve the node ID in the cache when NSX omits it from the response.
	updated.NodeId = nodeID
	if err := s.ClusterControlPlaneStore.Add(&updated); err != nil {
		return "", err
	}
	return *nodeID, nil
}

func (s *NSXServiceAccountService) findOwnedPrincipalIdentity(name string, obj *v1alpha1.NSXServiceAccount) (*mpmodel.PrincipalIdentity, error) {
	list, err := s.NSXClient.PrincipalIdentitiesClient.List()
	if err != nil {
		return nil, nsxutil.TransNSXApiError(err)
	}
	if list.Cursor != nil && *list.Cursor != "" {
		// The PI list API has no cursor argument. Use the paginated MP search
		// API when its response is incomplete, without changing the live store.
		if obj.UID == "" {
			return nil, fmt.Errorf("cannot recover principal identity without an NSXServiceAccount UID")
		}
		query := fmt.Sprintf("resource_type:%s AND tags.scope:nsx-op\\/nsx_service_account_uid AND tags.tag:%s", common.ResourceTypePrincipalIdentity, obj.UID)
		var cursor *string
		seen := make(map[string]bool)
		pageSize := int64(1000)
		for {
			page, err := s.searchMPPage(query, cursor, &pageSize)
			if err != nil {
				return nil, fmt.Errorf("search principal identities: %w", err)
			}
			for _, result := range page.Results {
				value, errs := common.NewConverter().ConvertToGolang(result, mpmodel.PrincipalIdentityBindingType())
				if len(errs) != 0 {
					return nil, fmt.Errorf("decode principal identity: %w", errs[0])
				}
				pi, ok := value.(mpmodel.PrincipalIdentity)
				if !ok {
					return nil, fmt.Errorf("search returned an invalid principal identity")
				}
				list.Results = append(list.Results, pi)
			}
			if page.Cursor == nil || *page.Cursor == "" {
				break
			}
			if seen[*page.Cursor] {
				return nil, fmt.Errorf("search principal identities returned a repeated cursor")
			}
			seen[*page.Cursor] = true
			cursor = page.Cursor
		}
	}
	var match *mpmodel.PrincipalIdentity
	readIDs := sets.New[string]()
	for _, candidate := range list.Results {
		if ptr.Deref(candidate.Name, "") != name || ptr.Deref(candidate.NodeId, "") != name {
			continue
		}
		id := ptr.Deref(candidate.Id, "")
		if id == "" {
			return nil, fmt.Errorf("principal identity for cluster %q has no ID (certificate ID %q)", name, ptr.Deref(candidate.CertificateId, ""))
		}
		if readIDs.Has(id) {
			continue
		}
		readIDs.Insert(id)
		// Discovery can return stale records. Confirm the current identity and
		// ownership before adopting it or using its certificate ID.
		pi, err := s.NSXClient.PrincipalIdentitiesClient.Get(id)
		if err != nil {
			err = nsxutil.TransNSXApiError(err)
			switch e := err.(type) {
			case vapierrors.NotFound:
				continue
			case *nsxutil.NSXApiError:
				if e.Type() == vapierrors.ErrorType_NOT_FOUND {
					continue
				}
			}
			return nil, fmt.Errorf("read principal identity %q for cluster %q: %w", id, name, err)
		}
		if ptr.Deref(pi.Id, "") != id {
			return nil, fmt.Errorf("PI read returned ID %q, expected %q", ptr.Deref(pi.Id, ""), id)
		}
		if ptr.Deref(pi.Name, "") != name || ptr.Deref(pi.NodeId, "") != name {
			continue
		}
		if !principalOwnedByAccount(&pi, obj.UID) {
			return nil, fmt.Errorf("principal identity %q for cluster %q is not owned by NSXServiceAccount %s/%s (UID %s)", id, name, obj.Namespace, obj.Name, obj.UID)
		}
		if match != nil {
			return nil, fmt.Errorf("multiple principal identities match %s", name)
		}
		match = &pi
	}
	if match == nil {
		return nil, fmt.Errorf("principal identity %s was not found", name)
	}
	return match, nil
}

func principalOwnedByAccount(pi *mpmodel.PrincipalIdentity, uid types.UID) bool {
	if uid == "" {
		return false
	}
	owned := false
	// Check every ownership tag so a matching tag cannot hide a conflicting UID.
	for _, tag := range pi.Tags {
		if tag.Scope == nil || *tag.Scope != common.TagScopeNSXServiceAccountCRUID {
			continue
		}
		if tag.Tag == nil || *tag.Tag != string(uid) {
			return false
		}
		owned = true
	}
	return owned
}

func ccpOwnedByAccount(ccp *model.ClusterControlPlane, uid types.UID) bool {
	if uid == "" {
		return false
	}
	owned := false
	// As with principal identities, any conflicting ownership tag is invalid.
	for _, tag := range ccp.Tags {
		if tag.Scope == nil || *tag.Scope != common.TagScopeNSXServiceAccountCRUID {
			continue
		}
		if tag.Tag == nil || *tag.Tag != string(uid) {
			return false
		}
		owned = true
	}
	return owned
}

func (s *NSXServiceAccountService) getProxyType(obj *v1alpha1.NSXServiceAccount) v1alpha1.NSXServiceAccountProxyType {
	if obj.Spec.Proxy != "" {
		return obj.Spec.Proxy
	}
	return v1alpha1.SupervisorManagementProxy
}

func (s *NSXServiceAccountService) getProxyEndpoints(ctx context.Context, obj *v1alpha1.NSXServiceAccount) (v1alpha1.NSXProxyEndpoint, error) {
	proxyType := s.getProxyType(obj)

	if proxyType == v1alpha1.VMCIProxy {
		return v1alpha1.NSXProxyEndpoint{
			Addresses: []v1alpha1.NSXProxyEndpointAddress{{IP: "127.0.0.1"}},
			Ports: []v1alpha1.NSXProxyEndpointPort{
				{Name: PortRestAPI, Port: PortNumRestAPI, Protocol: v1alpha1.NSXProxyProtocolTCP},
				{Name: PortNSXRPCFwdProxy, Port: PortNumNSXRPCFwdProxy, Protocol: v1alpha1.NSXProxyProtocolTCP},
			},
		}, nil
	}

	proxyEndpoints := v1alpha1.NSXProxyEndpoint{}
	proxies := &v1.ServiceList{}
	if err := s.Client.List(ctx, proxies, client.MatchingLabels(proxyLabels)); err != nil {
		return proxyEndpoints, err
	}
	for _, proxy := range proxies.Items {
		if proxy.Spec.Type == v1.ServiceTypeLoadBalancer {
			for _, ingress := range proxy.Status.LoadBalancer.Ingress {
				proxyEndpoints.Addresses = append(proxyEndpoints.Addresses, v1alpha1.NSXProxyEndpointAddress{IP: ingress.IP})
			}
			for _, port := range proxy.Spec.Ports {
				switch port.Name {
				case PortRestAPI, PortNSXRPCFwdProxy:
					switch port.Protocol {
					case "", v1.ProtocolTCP:
						proxyEndpoints.Ports = append(proxyEndpoints.Ports, v1alpha1.NSXProxyEndpointPort{
							Name:     port.Name,
							Port:     uint16(port.Port),
							Protocol: v1alpha1.NSXProxyProtocolTCP,
						})
					}
				}
			}
			break
		}
	}
	return proxyEndpoints, nil
}

func (s *NSXServiceAccountService) getClusterControlPlaneByNSXServiceAccountUID(uid string) (*model.ClusterControlPlane, error) {
	objs, err := s.ClusterControlPlaneStore.ByIndex(common.TagScopeNSXServiceAccountCRUID, uid)
	if err != nil {
		return nil, err
	}
	if len(objs) > 1 {
		return nil, fmt.Errorf("multiple cluster control planes for NSXServiceAccount UID %s", uid)
	}
	if len(objs) == 1 {
		return objs[0].(*model.ClusterControlPlane), nil
	}
	return nil, nil
}

// A legacy PI can be stored under a different name from its cluster NodeId.
func (s *NSXServiceAccountService) principalForCluster(uid types.UID, cluster string) (*mpmodel.PrincipalIdentity, error) {
	pis, err := s.getPrincipalIdentitiesByNSXServiceAccountUID(string(uid))
	if err != nil {
		return nil, err
	}
	if len(pis) > 1 {
		return nil, fmt.Errorf("multiple NSX identities for NSXServiceAccount UID %s", uid)
	}
	// Keep the collision check even when the UID index returns a legacy PI.
	if named := s.PrincipalIdentityStore.GetByKey(cluster); named != nil && !principalOwnedByAccount(named.(*mpmodel.PrincipalIdentity), uid) {
		return nil, fmt.Errorf("principal identity %q is not owned by NSXServiceAccount UID %s", cluster, uid)
	}
	if len(pis) == 0 {
		return nil, nil
	}
	pi := pis[0]
	if !principalOwnedByAccount(pi, uid) || principalClusterName(pi) != cluster {
		return nil, fmt.Errorf("principal identity %q does not match cluster %q for NSXServiceAccount UID %s", ptr.Deref(pi.Name, ""), cluster, uid)
	}
	return pi, nil
}

func principalClusterName(pi *mpmodel.PrincipalIdentity) string {
	if node := ptr.Deref(pi.NodeId, ""); node != "" {
		return node
	}
	return ptr.Deref(pi.Name, "")
}

func (s *NSXServiceAccountService) getPrincipalIdentitiesByNSXServiceAccountUID(uid string) ([]*mpmodel.PrincipalIdentity, error) {
	objs, err := s.PrincipalIdentityStore.ByIndex(common.TagScopeNSXServiceAccountCRUID, uid)
	if err != nil {
		return nil, err
	}
	pis := make([]*mpmodel.PrincipalIdentity, 0, len(objs))
	for _, obj := range objs {
		pis = append(pis, obj.(*mpmodel.PrincipalIdentity))
	}
	return pis, nil
}

type cleanupResources struct {
	key types.NamespacedName
	pis []*mpmodel.PrincipalIdentity
	ccp *model.ClusterControlPlane
}

// Cleanup can remove several PIs for one UID, but all available ownership
// information must agree before the first deletion.
func (s *NSXServiceAccountService) resourcesForCleanup(uid types.UID, key types.NamespacedName) (*cleanupResources, error) {
	pis, err := s.getPrincipalIdentitiesByNSXServiceAccountUID(string(uid))
	if err != nil {
		return nil, err
	}
	ccp, err := s.getClusterControlPlaneByNSXServiceAccountUID(string(uid))
	if err != nil {
		return nil, err
	}
	checkTags := func(tags []model.Tag) error {
		for _, tag := range tags {
			var field *string
			switch ptr.Deref(tag.Scope, "") {
			case common.TagScopeNamespace:
				field = &key.Namespace
			case common.TagScopeNSXServiceAccountCRName:
				field = &key.Name
			default:
				continue
			}
			value := ptr.Deref(tag.Tag, "")
			if value == "" || (*field != "" && *field != value) {
				return fmt.Errorf("invalid or conflicting %s tags for NSXServiceAccount UID %s", *tag.Scope, uid)
			}
			*field = value
		}
		return nil
	}
	if ccp != nil {
		if !ccpOwnedByAccount(ccp, uid) {
			return nil, fmt.Errorf("conflicting cluster control plane ownership for UID %s", uid)
		}
		if err := checkTags(ccp.Tags); err != nil {
			return nil, err
		}
	}
	for _, pi := range pis {
		if !principalOwnedByAccount(pi, uid) {
			return nil, fmt.Errorf("conflicting principal identity ownership for UID %s", uid)
		}
		if err := checkTags(common.ConvertMPTagsToTags(pi.Tags)); err != nil {
			return nil, err
		}
	}
	return &cleanupResources{key: key, pis: pis, ccp: ccp}, nil
}

// A previous cleanup attempt may have already removed part of the account.
func cleanupDeleteError(err error) error {
	err = nsxutil.TransNSXApiError(err)
	if apiErr, ok := err.(*nsxutil.NSXApiError); ok && apiErr.Type() == vapierrors.ErrorType_NOT_FOUND {
		return nil
	}
	return err
}

func (s *NSXServiceAccountService) DeleteNSXServiceAccount(ctx context.Context, namespacedName types.NamespacedName, uid types.UID) error {
	defer lockServiceAccount(namespacedName)()
	resources, err := s.resourcesForCleanup(uid, namespacedName)
	if err != nil {
		return err
	}
	certIDs := sets.New[string]()
	for _, pi := range resources.pis {
		if ptr.Deref(pi.Id, "") == "" {
			return fmt.Errorf("principal identity %q has no ID", ptr.Deref(pi.Name, ""))
		}
		if id := ptr.Deref(pi.CertificateId, ""); id != "" {
			certIDs.Insert(id)
		}
	}
	isDeleteSecret := false
	nsxsa := &v1alpha1.NSXServiceAccount{}
	if err := s.Client.Get(ctx, namespacedName, nsxsa); err != nil {
		if !errors.IsNotFound(err) {
			return err
		}
		isDeleteSecret = true
	} else if uid == nsxsa.UID {
		isDeleteSecret = true
	}

	// delete Secret
	if isDeleteSecret {
		secretName := namespacedName.Name + SecretSuffix
		secretNamespace := namespacedName.Namespace
		existingSecret := &v1.Secret{}
		if err := s.Client.Get(ctx, types.NamespacedName{Name: secretName, Namespace: secretNamespace}, existingSecret); err == nil {
			isOwnedByThisUID := false
			for _, ref := range existingSecret.OwnerReferences {
				if ref.UID == uid {
					isOwnedByThisUID = true
					break
				}
			}
			if isOwnedByThisUID || len(existingSecret.OwnerReferences) == 0 {
				if err := s.Client.Delete(ctx, existingSecret, client.Preconditions{UID: &existingSecret.UID}); err != nil && !errors.IsNotFound(err) {
					log.Error(err, "failed to delete", "secret", secretName, "namespace", secretNamespace)
					return err
				}
			}
		} else if !errors.IsNotFound(err) {
			log.Error(err, "failed to get", "secret", secretName, "namespace", secretNamespace)
			return err
		}
	}

	if ccp := resources.ccp; ccp != nil {
		if err := cleanupDeleteError(s.DeleteClusterControlPlane(ctx, *ccp.Id)); err != nil {
			return fmt.Errorf("delete cluster control plane %q: %w", *ccp.Id, err)
		}
	}
	for _, pi := range resources.pis {
		if err := cleanupDeleteError(s.NSXClient.PrincipalIdentitiesClient.Delete(*pi.Id)); err != nil {
			return fmt.Errorf("delete principal identity %q: %w", *pi.Id, err)
		}
	}
	// Several PIs can refer to the same certificate.
	for id := range certIDs {
		if err := cleanupDeleteError(s.NSXClient.CertificatesClient.Delete(id)); err != nil {
			return fmt.Errorf("delete certificate %q: %w", id, err)
		}
	}
	// Keep the account tags available for GC retries until all NSX deletes succeed.
	for _, pi := range resources.pis {
		if err := s.PrincipalIdentityStore.Delete(pi); err != nil {
			return err
		}
	}
	if resources.ccp != nil {
		return s.ClusterControlPlaneStore.Delete(resources.ccp)
	}
	return nil
}

// ValidateAndUpdateRealizedNSXServiceAccount checks CA is up-to-date and client cert needs rotation
// ca is nil means no need to update CA
// Client cert rotation requires NSXT 4.1.3
// It also updates NSXServiceAccount.Status.NSXRestoreStatus
func (s *NSXServiceAccountService) ValidateAndUpdateRealizedNSXServiceAccount(ctx context.Context, obj *v1alpha1.NSXServiceAccount, ca []byte,
	nsxRestoreStatus *v1alpha1.NSXRestoreStatus) error {
	defer lockServiceAccount(client.ObjectKeyFromObject(obj))()

	normalizedClusterName, err := s.getClusterName(obj.UID, obj.Namespace, obj.Name)
	if err != nil {
		return err
	}
	secretName := obj.Name + SecretSuffix
	secretNamespace := obj.Namespace
	secret := &v1.Secret{}
	isCheckCert := s.NSXClient.NSXCheckVersion(nsx.ServiceAccountCertRotation) && obj.Spec.EnableCertRotation
	if len(ca) > 0 || isCheckCert {
		if err := s.Client.Get(ctx, types.NamespacedName{Name: secretName, Namespace: secretNamespace}, secret); err != nil {
			return err
		}
		if err := validateServiceAccountSecretIdentity(secret, obj, ""); err != nil {
			return err
		}
	}

	var caUpdated, certRotated bool
	var newCert, newKey []byte

	// check CA is up-to-date
	if len(ca) > 0 {
		oldCA := secret.Data[CAName]
		oldCAPool := x509.NewCertPool()
		oldCAPool.AppendCertsFromPEM(oldCA)
		caPool := x509.NewCertPool()
		caPool.AppendCertsFromPEM(ca)
		if !caPool.Equal(oldCAPool) {
			caUpdated = true
		}
	}

	// check client cert need rotation
	if isCheckCert {
		oldCert := secret.Data[SecretCertName]
		certBlock, _ := pem.Decode(oldCert)
		if certBlock == nil {
			return fmt.Errorf("missing client cert")
		}
		if oldCertObj, err := x509.ParseCertificate(certBlock.Bytes); err != nil {
			return err
		} else if time.Now().AddDate(0, 0, util.DefaultRotateDays).After(oldCertObj.NotAfter) {
			// generate certificate
			subject := util.DefaultSubject
			subject.CommonName = normalizedClusterName
			cert, key, err := util.GenerateCertificate(&subject, util.DefaultValidDaysWithRotation)
			if err != nil {
				return err
			}
			// update PI and CCP cert
			if err = s.updatePIAndCCPCert(normalizedClusterName, string(obj.UID), cert); err != nil {
				return err
			}
			certRotated = true
			newCert = []byte(cert)
			newKey = []byte(key)
		}
	}

	if caUpdated || certRotated {
		log.Info("Update realized NSXServiceAccount", "namespace", obj.Namespace, "name", obj.Name)
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latestSecret := &v1.Secret{}
			if err := s.Client.Get(ctx, types.NamespacedName{Name: secretName, Namespace: secretNamespace}, latestSecret); err != nil {
				return err
			}
			if err := validateServiceAccountSecretIdentity(latestSecret, obj, secret.UID); err != nil {
				return err
			}
			if latestSecret.Data == nil {
				latestSecret.Data = make(map[string][]byte)
			}
			if caUpdated {
				latestSecret.Data[CAName] = ca
			}
			if certRotated {
				latestSecret.Data[SecretCertName] = newCert
				latestSecret.Data[SecretKeyName] = newKey
			}
			return s.Client.Update(ctx, latestSecret)
		})
		if err != nil {
			return err
		}
	}

	// update NSX Restore Status
	if nsxRestoreStatus != nil && nsxRestoreStatus.Status == mpmodel.GlobalRestoreStatus_VALUE_SUCCESS &&
		!reflect.DeepEqual(nsxRestoreStatus, obj.Status.NSXRestoreStatus) {

		log.Info("Updating NSX restore status to NSXServiceAccount", "namespace", obj.Namespace, "name", obj.Name, "nsxRestoreStatus", nsxRestoreStatus)
		oldNSXRestoreStatus := obj.Status.NSXRestoreStatus
		obj.Status.NSXRestoreStatus = nsxRestoreStatus
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latestObj := &v1alpha1.NSXServiceAccount{}
			if err := s.Client.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, latestObj); err != nil {
				return err
			}
			latestObj.Status.NSXRestoreStatus = nsxRestoreStatus
			if err := s.Client.Status().Update(ctx, latestObj); err != nil {
				return err
			}
			obj.ResourceVersion = latestObj.ResourceVersion
			obj.Status = latestObj.Status
			return nil
		})
		if err != nil {
			obj.Status.NSXRestoreStatus = oldNSXRestoreStatus
			log.Error(err, "failed to update NSXServiceAccount with nsxRestoreStatus", "namespace", obj.Namespace, "name", obj.Name, "nsxRestoreStatus", nsxRestoreStatus)
			return err
		}
	}
	return nil
}

// updateClusterControlPlane shares error handling and cache updates for CCP writes.
// Callers creating a CCP check capacity backoff; updates must remain available.
func (s *NSXServiceAccountService) updateClusterControlPlane(name string, ccp model.ClusterControlPlane) (model.ClusterControlPlane, error) {
	updated, err := s.NSXClient.ClusterControlPlanesClient.Update(siteId, enforcementpointId, name, ccp)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		if nsxutil.IsCCPConnectionCapacityFullError(err) {
			MarkCCPConnectionCapacityFull()
		}
		return model.ClusterControlPlane{}, err
	}
	// Keep the certificate we wrote in the cache even if NSX omits it from the response,
	// so that later reconciles can tell the CCP already has it and skip rewriting it.
	if updated.Certificate == nil {
		updated.Certificate = ccp.Certificate
	}
	if updated.Id != nil && *updated.Id != name {
		return model.ClusterControlPlane{}, fmt.Errorf("cluster control plane update returned ID %q, expected %q", *updated.Id, name)
	}
	if updated.Id == nil {
		updated.Id = &name
	}
	if updated.Tags == nil {
		updated.Tags = ccp.Tags
	}
	if updated.NodeId == nil {
		updated.NodeId = ccp.NodeId
	}
	if err := s.ClusterControlPlaneStore.Add(&updated); err != nil {
		return model.ClusterControlPlane{}, err
	}
	return updated, nil
}

func (s *NSXServiceAccountService) updatePIAndCCPCert(normalizedClusterName, uid, cert string) error {
	ccpObj := s.ClusterControlPlaneStore.GetByKey(normalizedClusterName)
	if ccpObj == nil {
		return fmt.Errorf("missing CCP, cluster=%s", normalizedClusterName)
	}
	ccp := *ccpObj.(*model.ClusterControlPlane)
	if !ccpOwnedByAccount(&ccp, types.UID(uid)) {
		return fmt.Errorf("cluster control plane %q is not owned by NSXServiceAccount UID %s", normalizedClusterName, uid)
	}
	pi, err := s.principalForCluster(types.UID(uid), normalizedClusterName)
	if err != nil {
		return err
	}
	if pi == nil {
		return fmt.Errorf("missing PI, cluster=%s", normalizedClusterName)
	}

	// Validate the PI before changing the CCP to avoid a partial rotation.
	if ptr.Deref(pi.Id, "") == "" {
		return fmt.Errorf("principal identity %q has no ID", ptr.Deref(pi.Name, ""))
	}
	ccp.Certificate = &cert
	if _, err := s.updateClusterControlPlane(normalizedClusterName, ccp); err != nil {
		return err
	}

	// update PI cert
	return s.updatePICert(pi, normalizedClusterName, cert, types.UID(uid))
}

// samePEMCertificate reports whether two PEM strings hold the same X.509 certificate.
// It compares the DER bytes of the first CERTIFICATE block so that differences in
// line endings, trailing newlines or surrounding text do not matter.
func samePEMCertificate(a, b string) bool {
	derA := firstCertificateDER(a)
	return len(derA) > 0 && bytes.Equal(derA, firstCertificateDER(b))
}

func firstCertificateDER(pemData string) []byte {
	rest := []byte(pemData)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return nil
		}
		if block.Type == "CERTIFICATE" {
			return block.Bytes
		}
	}
}

// piHasCertificate reports whether the certificate currently attached to the PI
// in NSX is the given PEM certificate.
func (s *NSXServiceAccountService) piHasCertificate(pi *mpmodel.PrincipalIdentity, cert string) (bool, error) {
	if pi.CertificateId == nil || *pi.CertificateId == "" {
		return false, nil
	}
	detail := true
	existing, err := s.NSXClient.CertificatesClient.Get(*pi.CertificateId, &detail, nil)
	if err != nil {
		err = nsxutil.TransNSXApiError(err)
		// A certificate that no longer exists in NSX is not the given one. This happens
		// when the cached CertificateId is stale (e.g. after an NSX restore), and the
		// caller must then go on to import the certificate as it did before this check.
		if nsxErr, ok := err.(*nsxutil.NSXApiError); ok && nsxErr.Type() == vapierrors.ErrorType_NOT_FOUND {
			return false, nil
		}
		return false, err
	}
	if existing.PemEncoded == nil {
		return false, nil
	}
	return samePEMCertificate(*existing.PemEncoded, cert), nil
}

// certSearchPageSize is the page size for the certificate thumbprint search. The
// search normally returns one hit, the pagination is only a safeguard.
const certSearchPageSize = 50

// searchMPPage retries the same cursor with a smaller page after an NSX
// pagination overflow. At the minimum size, surface the error to reconcile.
func (s *NSXServiceAccountService) searchMPPage(query string, cursor *string, pageSize *int64) (mpmodel.SearchResponse, error) {
	for {
		page, err := s.NSXClient.MPQueryClient.List(query, cursor, nil, pageSize, nil, nil)
		if err == nil {
			return page, nil
		}
		apiErr, errorType := nsxutil.DumpAPIError(err)
		if apiErr != nil && apiErr.ErrorCode != nil && errorType != nil && *pageSize > 10 {
			if _, overflow := common.TransError(err).(nsxutil.PageMaxError); overflow {
				common.DecrementPageSize(pageSize)
				continue
			}
		}
		return page, nsxutil.TransNSXApiError(err)
	}
}

// certificateThumbprint returns the SHA-256 thumbprint of the first certificate in the PEM
// in the format NSX stores it (upper case hex separated by colons), or "" if there is none.
func certificateThumbprint(pemData string) string {
	der := firstCertificateDER(pemData)
	if len(der) == 0 {
		return ""
	}
	sum := sha256.Sum256(der)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, ":")
}

// findCertificateID looks up the ID of a certificate that is already imported in NSX.
// It searches by thumbprint without a resource_type filter, because NSX (observed on
// 9.2) indexes a self-signed certificate imported without a private key as
// certificate_ca, not certificate_self_signed. The DER bytes are compared as well, so
// that only the very same certificate is returned.
// It returns "" if the certificate is not found, e.g. because the search index lags
// behind the import by a moment.
func (s *NSXServiceAccountService) findCertificateID(cert string) (string, error) {
	thumbprint := certificateThumbprint(cert)
	if thumbprint == "" {
		return "", fmt.Errorf("invalid certificate PEM")
	}
	query := fmt.Sprintf("leaf_certificate_sha_256_thumbprint:\"%s\"", thumbprint)
	var cursor *string
	pageSize := int64(certSearchPageSize)
	seen := sets.New[string]()
	for {
		resp, err := s.searchMPPage(query, cursor, &pageSize)
		if err != nil {
			return "", err
		}
		for _, entity := range resp.Results {
			obj, errs := common.NewConverter().ConvertToGolang(entity, mpmodel.CertificateBindingType())
			if len(errs) > 0 {
				// One unreadable hit must not hide a matching one.
				log.Error(errs[0], "Failed to convert a certificate search result, skipping it")
				continue
			}
			found, ok := obj.(mpmodel.Certificate)
			if !ok || found.Id == nil || found.PemEncoded == nil {
				continue
			}
			if samePEMCertificate(*found.PemEncoded, cert) {
				return *found.Id, nil
			}
		}
		if resp.Cursor == nil || *resp.Cursor == "" {
			return "", nil
		}
		if seen.Has(*resp.Cursor) {
			return "", fmt.Errorf("search certificates returned a repeated cursor")
		}
		seen.Insert(*resp.Cursor)
		cursor = resp.Cursor
	}
}

// refreshPI re-reads the PI from NSX and updates the store, so that decisions are not
// made on a cached PI that went stale, e.g. after an Updatecertificate whose response was lost.
func (s *NSXServiceAccountService) refreshPI(pi *mpmodel.PrincipalIdentity, uid types.UID) (*mpmodel.PrincipalIdentity, error) {
	if pi.Id == nil {
		return nil, fmt.Errorf("PrincipalIdentity has no ID")
	}
	fresh, err := s.NSXClient.PrincipalIdentitiesClient.Get(*pi.Id)
	if err != nil {
		return nil, nsxutil.TransNSXApiError(err)
	}
	if fresh.Id == nil || *fresh.Id != *pi.Id ||
		(fresh.Name != nil && pi.Name != nil && *fresh.Name != *pi.Name) {
		return nil, fmt.Errorf("PI read returned ID %q and name %q for principal identity %q",
			ptr.Deref(fresh.Id, ""), ptr.Deref(fresh.Name, ""), *pi.Id)
	}
	if !principalOwnedByAccount(&fresh, uid) {
		return nil, fmt.Errorf("refreshed principal identity %q is not owned by NSXServiceAccount UID %s", *pi.Id, uid)
	}
	if fresh.Name == nil {
		fresh.Name = pi.Name
	}
	if fresh.NodeId == nil {
		fresh.NodeId = pi.NodeId
	}
	if fresh.Revision == nil {
		fresh.Revision = pi.Revision
	}
	if err := s.PrincipalIdentityStore.Add(&fresh); err != nil {
		return nil, err
	}
	return &fresh, nil
}

func (s *NSXServiceAccountService) updatePICert(pi *mpmodel.PrincipalIdentity, normalizedClusterName, cert string, uid types.UID) error {
	if pi.Id == nil || *pi.Id == "" {
		return fmt.Errorf("principal identity for cluster %q has no ID (name %q, node ID %q, certificate ID %q)",
			normalizedClusterName, ptr.Deref(pi.Name, ""), ptr.Deref(pi.NodeId, ""), ptr.Deref(pi.CertificateId, ""))
	}
	oldCertId := ""
	if pi.CertificateId != nil {
		oldCertId = *pi.CertificateId
	}
	// imported is true if this call imported the certificate, so that only then it is
	// this call's job to remove it again if the PI cannot be switched to it.
	imported := true
	var newCertId *string
	// Distinguish a fresh import from a certificate NSX reused when an
	// ambiguous attachment error requires cleanup.
	description := "NSXServiceAccount certificate import " + string(uuid.NewUUID())
	certList, err := s.NSXClient.CertificatesClient.Importcertificate(mpmodel.TrustObjectData{
		DisplayName: &normalizedClusterName,
		Description: &description,
		PemEncoded:  &cert,
	})
	if err != nil {
		err = nsxutil.TransNSXApiError(err)
		if !nsxutil.HasAnyErrorCode(err, nsxutil.CertificateAlreadyExistsErrorCode) {
			return err
		}
		// MP2038: the certificate is already in NSX. Either the PI already uses it, or an
		// earlier attempt imported it and was interrupted before switching the PI to it
		// (or the switch succeeded but its response was lost). The cached PI may be stale,
		// so recover from NSX's current state instead of failing on every retry.
		imported = false
		fresh, refreshErr := s.refreshPI(pi, uid)
		if refreshErr != nil {
			return refreshErr
		}
		pi = fresh
		oldCertId = ptr.Deref(pi.CertificateId, "")
		if same, getErr := s.piHasCertificate(pi, cert); getErr != nil {
			return getErr
		} else if same {
			log.Info("PrincipalIdentity already has the certificate, skip updating it", "PrincipalIdentity", normalizedClusterName)
			return nil
		}
		existingId, findErr := s.findCertificateID(cert)
		if findErr != nil {
			return findErr
		}
		if existingId == "" {
			// Probably temporary: the search index can lag behind an import for a moment, so
			// a later retry should find the certificate. The error is returned for that retry.
			return fmt.Errorf("certificate already exists in NSX but was not found by thumbprint yet, will retry: %w", err)
		}
		log.Info("Reusing certificate already imported in NSX", "PrincipalIdentity", normalizedClusterName, "Certificate", existingId)
		newCertId = &existingId
	} else {
		if len(certList.Results) == 0 || certList.Results[0].Id == nil || *certList.Results[0].Id == "" {
			// Should not happen unless NSX misbehaves. Guards against a panic on a malformed
			// response, as the ID is needed to attach the certificate to the PI. The
			// certificate stays in NSX, and the next retry finds it through the MP2038 recovery.
			return fmt.Errorf("NSX imported the certificate for PrincipalIdentity %s but returned no certificate ID", normalizedClusterName)
		}
		newCertId = certList.Results[0].Id
	}
	response, err := s.NSXClient.PrincipalIdentitiesClient.Updatecertificate(mpmodel.UpdatePrincipalIdentityCertificateRequest{
		CertificateId: newCertId, PrincipalIdentityId: pi.Id,
	})
	if err != nil {
		// A failed response can follow a successful attachment. Keep the
		// imported certificate unless the live PI confirms it is unattached.
		fresh, refreshErr := s.refreshPI(pi, uid)
		if refreshErr != nil {
			return fmt.Errorf("certificate attachment failed: %w; could not verify the live PI: %w", nsxutil.TransNSXApiError(err), refreshErr)
		}
		if fresh.CertificateId == nil {
			return nsxutil.TransNSXApiError(err)
		}
		if *fresh.CertificateId != *newCertId {
			if imported && oldCertId != *newCertId && certList.Results[0].Description != nil &&
				*certList.Results[0].Description == description {
				if delErr := s.NSXClient.CertificatesClient.Delete(*newCertId); delErr != nil {
					log.Error(nsxutil.TransNSXApiError(delErr), "Failed to delete unattached certificate",
						"PrincipalIdentity", normalizedClusterName, "Certificate", *newCertId)
				}
			}
			return nsxutil.TransNSXApiError(err)
		}
		pi = fresh
		response = *fresh
	}
	// Reject an unexpected identity in the response. The response can be
	// partial, so retain the verified PI and merge the certificate ID and revision.
	expectedName := ptr.Deref(pi.Name, normalizedClusterName)
	if (response.Name != nil && *response.Name != expectedName) || (response.Id != nil && *response.Id != *pi.Id) {
		return fmt.Errorf("certificate update returned a different principal identity (ID %q, name %q), expected ID %q and name %q",
			ptr.Deref(response.Id, ""), ptr.Deref(response.Name, ""), *pi.Id, expectedName)
	}
	updatedPI := *pi
	updatedPI.CertificateId = newCertId
	if response.Revision != nil {
		updatedPI.Revision = response.Revision
	}
	if err := s.PrincipalIdentityStore.Add(&updatedPI); err != nil {
		return err
	}
	if oldCertId != "" && oldCertId != *newCertId {
		if err := s.NSXClient.CertificatesClient.Delete(oldCertId); err != nil {
			err = nsxutil.TransNSXApiError(err)
			log.Error(err, "failed to delete old principal identity certificate", "PrincipalIdentity", normalizedClusterName, "Old Certificate", oldCertId)
		}
	}
	return nil
}

// ListNSXServiceAccountRealization returns all existing realized or failed NSXServiceAccount on NSXT
func (s *NSXServiceAccountService) ListNSXServiceAccountRealization() sets.Set[string] {
	// List PI
	uidSet := s.PrincipalIdentityStore.ListIndexFuncValues(common.TagScopeNSXServiceAccountCRUID)

	// List ClusterControlPlane
	uidSet = uidSet.Union(s.ClusterControlPlaneStore.ListIndexFuncValues(common.TagScopeNSXServiceAccountCRUID))
	return uidSet
}

func (s *NSXServiceAccountService) GetNSXServiceAccountNameByUID(uid string) types.NamespacedName {
	resources, err := s.resourcesForCleanup(types.UID(uid), types.NamespacedName{})
	if err != nil {
		log.Error(err, "Failed to resolve NSXServiceAccount for cleanup", "UID", uid)
		return types.NamespacedName{}
	}
	return resources.key
}

// getClusterName reuses a verified NSX identity to preserve legacy names.
// For accounts without NSX resources, prefer the configured legacy name, then
// derive the canonical name from the CR and Supervisor.
func (s *NSXServiceAccountService) getClusterName(uid types.UID, namespace, name string) (string, error) {
	pis, err := s.PrincipalIdentityStore.ByIndex(common.TagScopeNSXServiceAccountCRUID, string(uid))
	if err != nil {
		return "", err
	}
	ccps, err := s.ClusterControlPlaneStore.ByIndex(common.TagScopeNSXServiceAccountCRUID, string(uid))
	if err != nil {
		return "", err
	}
	if len(pis) > 1 || len(ccps) > 1 {
		return "", fmt.Errorf("multiple NSX identities for NSXServiceAccount UID %s", uid)
	}

	var piName, ccpName string
	if len(pis) == 1 {
		pi := pis[0].(*mpmodel.PrincipalIdentity)
		if !principalOwnedByAccount(pi, uid) {
			return "", fmt.Errorf("principal identity is not owned by NSXServiceAccount UID %s", uid)
		}
		piName = principalClusterName(pi)
		if piName == "" {
			return "", fmt.Errorf("principal identity for NSXServiceAccount UID %s has no name", uid)
		}
	}
	if len(ccps) == 1 {
		ccp := ccps[0].(*model.ClusterControlPlane)
		if !ccpOwnedByAccount(ccp, uid) {
			return "", fmt.Errorf("cluster control plane is not owned by NSXServiceAccount UID %s", uid)
		}
		ccpName = ptr.Deref(ccp.Id, "")
		if ccpName == "" {
			return "", fmt.Errorf("cluster control plane for NSXServiceAccount UID %s has no ID", uid)
		}
	}
	if piName != "" && ccpName != "" && piName != ccpName {
		return "", fmt.Errorf("principal identity name %q and cluster control plane ID %q disagree for NSXServiceAccount UID %s", piName, ccpName, uid)
	}
	if piName != "" {
		return piName, nil
	}
	if ccpName != "" {
		return ccpName, nil
	}
	if legacyName := s.NSXConfig.LegacyNSXServiceAccountNames[string(uid)]; legacyName != "" {
		return legacyName, nil
	}
	return util.NormalizeId(fmt.Sprintf("%s_%s_%s", s.NSXConfig.CoeConfig.Cluster, namespace, name)), nil
}

func GenerateNSXServiceAccountConditions(existingConditions []metav1.Condition, generation int64, realizedStatus metav1.ConditionStatus, realizedReason string, message string) []metav1.Condition {
	var conditions []metav1.Condition
	lastTransitionTime := metav1.Now()
	for _, condition := range existingConditions {
		switch condition.Type {
		case v1alpha1.ConditionTypeRealized:
			if condition.Status == realizedStatus {
				lastTransitionTime = condition.LastTransitionTime
			}
		default:
			conditions = append(conditions, *condition.DeepCopy())
		}
	}
	conditions = append(conditions, metav1.Condition{
		Type:               v1alpha1.ConditionTypeRealized,
		Status:             realizedStatus,
		Reason:             realizedReason,
		ObservedGeneration: generation,
		LastTransitionTime: lastTransitionTime,
		Message:            message,
	})
	return conditions
}

func IsNSXServiceAccountRealized(status *v1alpha1.NSXServiceAccountStatus) bool {
	for _, condition := range status.Conditions {
		if condition.Type == v1alpha1.ConditionTypeRealized && condition.Status == metav1.ConditionTrue {
			return true
		}
	}
	return status.Phase == v1alpha1.NSXServiceAccountPhaseRealized
}

func (s *NSXServiceAccountService) GetNSXRestoreStatus() (*v1alpha1.NSXRestoreStatus, error) {
	clusterRestoreStatus, err := s.NSXClient.StatusClient.Get(nil)
	if err != nil {
		return nil, err
	}
	nsxRestoreStatus := v1alpha1.NSXRestoreStatus{}
	if clusterRestoreStatus.Id != nil {
		nsxRestoreStatus.Id = *clusterRestoreStatus.Id
	}
	if clusterRestoreStatus.Status != nil && clusterRestoreStatus.Status.Value != nil {
		nsxRestoreStatus.Status = *clusterRestoreStatus.Status.Value
	}
	if clusterRestoreStatus.RestoreEndTime != nil {
		nsxRestoreStatus.RestoreEndTime = *clusterRestoreStatus.RestoreEndTime
	}
	return &nsxRestoreStatus, nil
}

func (s *NSXServiceAccountService) UpdateConnectionInfoIfNeeded(ctx context.Context, obj *v1alpha1.NSXServiceAccount) error {
	managerHosts, err := s.managerHosts()
	if err != nil {
		return err
	}
	proxyEndpoints, err := s.getProxyEndpoints(ctx, obj)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(proxyEndpoints, obj.Status.ProxyEndpoints) ||
		!reflect.DeepEqual(managerHosts, obj.Status.NSXManagers) {
		obj.Status.NSXManagers = managerHosts
		obj.Status.ProxyEndpoints = proxyEndpoints
		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			latestObj := &v1alpha1.NSXServiceAccount{}
			if err := s.Client.Get(ctx, types.NamespacedName{Name: obj.Name, Namespace: obj.Namespace}, latestObj); err != nil {
				return err
			}
			latestObj.Status.NSXManagers = obj.Status.NSXManagers
			latestObj.Status.ProxyEndpoints = obj.Status.ProxyEndpoints
			if err := s.Client.Status().Update(ctx, latestObj); err != nil {
				return err
			}
			obj.ResourceVersion = latestObj.ResourceVersion
			obj.Status = latestObj.Status
			return nil
		})
	}
	return nil
}

func (s *NSXServiceAccountService) CleanupBeforeVPCDeletion(ctx context.Context) error {
	ccpList := s.ownedControlPlanes()
	log.Info("Starting cluster control plane cleanup", "count", len(ccpList), "status", "attempting")
	if len(ccpList) == 0 {
		log.Info("No cluster control plane found while cleanup", "count", 0)
		return nil
	}
	// Delete ClusterControlPlanes sequentially.
	// We cannot use PagingUpdateResources to delete ClusterControlPlanes in a batch because we need to pass a cascade=true request parameter.
	successCount := 0
	for i, ccp := range ccpList {
		ccpID := *ccp.Id
		ccpName := ""
		if ccp.DisplayName != nil {
			ccpName = *ccp.DisplayName
		}
		log.Info("Attempting to delete cluster control plane", "ccpID", ccpID, "ccpName", ccpName, "index", i+1, "total", len(ccpList))
		err := s.DeleteClusterControlPlane(ctx, ccpID)
		if err != nil && !cleanupNotFound(err) {
			log.Error(err, "Failed to delete cluster control plane from NSX", "ccpID", ccpID, "ccpName", ccpName, "status", "failed")
			return err
		}
		err = s.ClusterControlPlaneStore.Delete(&model.ClusterControlPlane{Id: ccp.Id})
		if err != nil {
			log.Error(err, "Failed to delete cluster control plane from store", "ccpID", ccpID, "ccpName", ccpName, "status", "failed")
			return err
		}
		log.Info("Successfully deleted cluster control plane", "ccpID", ccpID, "ccpName", ccpName, "status", "success")
		successCount++
	}
	log.Info("Completed cluster control plane cleanup", "successCount", successCount, "status", "success")
	return nil
}

func (s *NSXServiceAccountService) DeleteClusterControlPlane(ctx context.Context, ccpID string) error {
	log.Info("Send request to NSX to delete cluster control plane", "ClusterControlPlane", ccpID)
	cascade := true
	err := s.NSXClient.ClusterControlPlanesClient.Delete(siteId, enforcementpointId, ccpID, &cascade)
	return err
}
