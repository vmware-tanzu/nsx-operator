/* Copyright © 2026 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package nsxserviceaccount

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	nsxt "github.com/vmware/go-vmware-nsxt"
	"github.com/vmware/go-vmware-nsxt/containerinventory"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	mpmodel "github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/model"
	mpsearch "github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/search"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/trust_management"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/sites/enforcement_points"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/legacy/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

type migrationCCPClient struct {
	enforcement_points.ClusterControlPlanesClient
	get    func() (model.ClusterControlPlane, error)
	update func(model.ClusterControlPlane) (model.ClusterControlPlane, error)
}

func (c *migrationCCPClient) Get(_, _, _ string) (model.ClusterControlPlane, error) { return c.get() }
func (c *migrationCCPClient) Update(_, _, _ string, request model.ClusterControlPlane) (model.ClusterControlPlane, error) {
	return c.update(request)
}

type migrationPIClient struct {
	trust_management.PrincipalIdentitiesClient
	list   func() (mpmodel.PrincipalIdentityList, error)
	get    func(string) (mpmodel.PrincipalIdentity, error)
	delete func(string) error
	create func(mpmodel.PrincipalIdentity) (mpmodel.PrincipalIdentity, error)
}

func (c *migrationPIClient) List() (mpmodel.PrincipalIdentityList, error)     { return c.list() }
func (c *migrationPIClient) Get(id string) (mpmodel.PrincipalIdentity, error) { return c.get(id) }
func (c *migrationPIClient) Delete(id string) error                           { return c.delete(id) }
func (c *migrationPIClient) Create(pi mpmodel.PrincipalIdentity) (mpmodel.PrincipalIdentity, error) {
	return c.create(pi)
}

type migrationCertificateClient struct {
	trust_management.CertificatesClient
	cert string
}

func (c *migrationCertificateClient) Get(_ string, _ *bool, _ *string) (mpmodel.Certificate, error) {
	return mpmodel.Certificate{PemEncoded: &c.cert}, nil
}

type migrationQueryClient struct {
	mpsearch.QueryClient
	result *data.StructValue
}

func (c *migrationQueryClient) List(_ string, _ *string, _ *string, _ *int64, _ *bool, _ *string) (mpmodel.SearchResponse, error) {
	return mpmodel.SearchResponse{Results: []*data.StructValue{c.result}}, nil
}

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

func TestMigrateRealizedAccountWaitsForInventoryScope(t *testing.T) {
	const oldPath, newPath = "/orgs/o/projects/p/vpcs/old", "/orgs/o/projects/p/vpcs/new"
	ctx := context.Background()
	s := &NSXServiceAccountService{Service: newFakeCommonService(), VPCResolver: testNamespaceVPCResolver{path: newPath}}
	s.SetUpStore()
	obj := newTestServiceAccount()
	obj.Status = v1alpha1.NSXServiceAccountStatus{ClusterName: "account", ClusterID: "node-id", VPCPath: oldPath,
		Secrets: []v1alpha1.NSXSecret{{Name: "account-cert", Namespace: obj.Namespace}}}
	require.NoError(t, s.Client.Create(ctx, obj))
	require.NoError(t, s.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: obj.Namespace}}))
	subject := util.DefaultSubject
	cert, _, err := util.GenerateCertificate(&subject, util.DefaultValidDays)
	require.NoError(t, err)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "account-cert", Namespace: obj.Namespace,
		OwnerReferences: []metav1.OwnerReference{{UID: obj.UID}}}, Data: map[string][]byte{SecretCertName: []byte(cert)}}
	require.NoError(t, s.Client.Create(ctx, secret))

	name, nodeID, piID, certID, scope, uid := "account", "node-id", "pi-id", "cert-id", common.TagScopeNSXServiceAccountCRUID, string(obj.UID)
	ccp := model.ClusterControlPlane{Id: &name, NodeId: &nodeID, Tags: []model.Tag{{Scope: &scope, Tag: &uid}}}
	pi := &mpmodel.PrincipalIdentity{Id: &piID, Name: &name, NodeId: &name, CertificateId: &certID,
		Tags: []mpmodel.Tag{{Scope: &scope, Tag: &uid}}, RolesForPaths: []mpmodel.RolesForPath{
			{Path: &readerPath, Roles: []mpmodel.Role{{Role: &readerRole}}},
			{Path: ptrString(oldPath), Roles: []mpmodel.Role{{Role: &vpcRole}}},
		}}
	scopeReady, updates, replacements := false, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			path := oldPath
			if scopeReady {
				path = newPath
			}
			_, _ = fmt.Fprintf(w, `{"external_id":"node-id","cni_type":"Antrea","scope":[{"scope_id":%q}]}`, path)
		case http.MethodPost:
			updates++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	cfg := nsxt.NewConfiguration()
	cfg.BasePath, cfg.HTTPClient, cfg.SkipSessionAuth = server.URL+"/api/v1", server.Client(), true
	s.NSXClient.NsxApiClient, err = nsxt.NewAPIClient(cfg)
	require.NoError(t, err)
	patches := gomonkey.ApplyMethod(s.NSXClient, "NSXCheckVersion", func(_ *nsx.Client, _ int) bool { return true })
	defer patches.Reset()
	patches.ApplyFunc(config.IsVPCNamespace, func(*corev1.Namespace) bool { return true })
	s.NSXClient.ClusterControlPlanesClient = &migrationCCPClient{get: func() (model.ClusterControlPlane, error) { return ccp, nil }, update: func(request model.ClusterControlPlane) (model.ClusterControlPlane, error) {
		assert.Nil(t, request.Certificate)
		ccp = request
		return ccp, nil
	}}
	s.NSXClient.PrincipalIdentitiesClient = &migrationPIClient{list: func() (mpmodel.PrincipalIdentityList, error) {
		if pi == nil {
			return mpmodel.PrincipalIdentityList{}, nil
		}
		return mpmodel.PrincipalIdentityList{Results: []mpmodel.PrincipalIdentity{*pi}}, nil
	}, get: func(_ string) (mpmodel.PrincipalIdentity, error) { return *pi, nil }, delete: func(_ string) error { pi = nil; return nil }, create: func(request mpmodel.PrincipalIdentity) (mpmodel.PrincipalIdentity, error) {
		replacements++
		request.Id = &piID
		pi = &request
		return request, nil
	}}
	s.NSXClient.CertificatesClient = &migrationCertificateClient{cert: cert}

	require.ErrorContains(t, s.MigrateRealizedNSXServiceAccount(ctx, obj), "waiting for container cluster")
	assert.False(t, obj.Status.MultiTenancy)
	require.NotNil(t, ccp.ScopePath)
	assert.Equal(t, newPath, *ccp.ScopePath)
	assert.True(t, sameMigrationRoles(pi.RolesForPaths, migrationRoles(newPath, oldPath)))
	scopeReady = true
	require.NoError(t, s.MigrateRealizedNSXServiceAccount(ctx, obj))
	assert.True(t, obj.Status.MultiTenancy)
	assert.Equal(t, newPath, obj.Status.VPCPath)
	assert.True(t, sameMigrationRoles(pi.RolesForPaths, migrationRoles(newPath, "")))
	assert.Equal(t, 2, updates)
	assert.Equal(t, 2, replacements)
}

func ptrString(s string) *string { return &s }

func TestEnsureMigrationPrincipalRecoversAfterDeletion(t *testing.T) {
	s := &NSXServiceAccountService{Service: newFakeCommonService()}
	s.SetUpStore()
	obj := newTestServiceAccount()
	obj.Status.ClusterName = "account"
	subject := util.DefaultSubject
	cert, _, err := util.GenerateCertificate(&subject, util.DefaultValidDays)
	require.NoError(t, err)
	certID, piID := "cert-id", "pi-id"
	value, convertErrs := common.NewConverter().ConvertToVapi(mpmodel.Certificate{Id: &certID, PemEncoded: &cert}, mpmodel.CertificateBindingType())
	require.Empty(t, convertErrs)
	s.NSXClient.PrincipalIdentitiesClient = &migrationPIClient{list: func() (mpmodel.PrincipalIdentityList, error) {
		return mpmodel.PrincipalIdentityList{}, nil
	}, create: func(request mpmodel.PrincipalIdentity) (mpmodel.PrincipalIdentity, error) {
		assert.Equal(t, certID, *request.CertificateId)
		assert.True(t, sameMigrationRoles(request.RolesForPaths, migrationRoles("/real", "/old")))
		request.Id = &piID
		return request, nil
	}}
	s.NSXClient.MPQueryClient = &migrationQueryClient{result: value.(*data.StructValue)}
	require.NoError(t, s.ensureMigrationPrincipal(obj, cert, "/real", "/old"))
	assert.NotNil(t, s.PrincipalIdentityStore.GetByKey("account"))
}

func TestMigrateRealizedAccountRejectsUnownedCCP(t *testing.T) {
	ctx := context.Background()
	s := &NSXServiceAccountService{Service: newFakeCommonService(), VPCResolver: testNamespaceVPCResolver{path: "/real"}}
	s.SetUpStore()
	obj := newTestServiceAccount()
	obj.Status = v1alpha1.NSXServiceAccountStatus{ClusterName: "account", ClusterID: "node-id", VPCPath: "/old",
		Secrets: []v1alpha1.NSXSecret{{Name: "account-cert", Namespace: obj.Namespace}}}
	require.NoError(t, s.Client.Create(ctx, obj))
	require.NoError(t, s.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: obj.Namespace}}))
	require.NoError(t, s.Client.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "account-cert", Namespace: obj.Namespace,
		OwnerReferences: []metav1.OwnerReference{{UID: obj.UID}}}, Data: map[string][]byte{SecretCertName: []byte("cert")}}))
	patches := gomonkey.ApplyMethod(s.NSXClient, "NSXCheckVersion", func(_ *nsx.Client, _ int) bool { return true })
	defer patches.Reset()
	patches.ApplyFunc(config.IsVPCNamespace, func(*corev1.Namespace) bool { return true })
	s.NSXClient.ClusterControlPlanesClient = &migrationCCPClient{get: func() (model.ClusterControlPlane, error) {
		return model.ClusterControlPlane{NodeId: ptrString("node-id")}, nil
	}}
	require.ErrorContains(t, s.MigrateRealizedNSXServiceAccount(ctx, obj), "ownership or node ID does not match")
	assert.False(t, obj.Status.MultiTenancy)
}
