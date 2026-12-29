/* SPDX-License-Identifier: Apache-2.0 */

package nsxserviceaccount

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	mpmodel "github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"

	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

type cleanupPrincipals struct {
	fakePrincipalIdentitiesClient
	deleted []string
	live    *mpmodel.PrincipalIdentity
}

func (c *cleanupPrincipals) Get(id string) (mpmodel.PrincipalIdentity, error) {
	if c.live != nil && *c.live.Id == id {
		return *c.live, nil
	}
	return mpmodel.PrincipalIdentity{}, nsxutil.HttpNotFoundError
}

func (c *cleanupPrincipals) List() (mpmodel.PrincipalIdentityList, error) {
	if c.live == nil {
		return mpmodel.PrincipalIdentityList{}, nil
	}
	return mpmodel.PrincipalIdentityList{Results: []mpmodel.PrincipalIdentity{*c.live}}, nil
}

func (c *cleanupPrincipals) Delete(id string) error {
	c.deleted = append(c.deleted, id)
	c.live = nil
	return nil
}

type cleanupCertificates struct {
	fakeCertificatesClient
	deleted     []string
	err         error
	certificate mpmodel.Certificate
}

func (c *cleanupCertificates) Get(string, *bool, *string) (mpmodel.Certificate, error) {
	return c.certificate, nil
}

func (c *cleanupCertificates) Delete(id string) error {
	c.deleted = append(c.deleted, id)
	return c.err
}

func TestCleanupGuestRegistrationsRetriesCertificateAfterPrincipalDeletion(t *testing.T) {
	ctx := context.Background()
	stateFile := filepath.Join(t.TempDir(), "cleanup.json")
	cfg := config.NewNSXOpertorConfig()
	cfg.Cluster = "supervisor"
	principals := &cleanupPrincipals{}
	failure := errors.New("certificate deletion unavailable")
	certificates := &cleanupCertificates{err: failure}
	service := NSXServiceAccountService{Service: common.Service{
		NSXConfig: cfg,
		NSXClient: &nsx.Client{Cluster: &nsx.Cluster{}, PrincipalIdentitiesClient: principals, CertificatesClient: certificates},
	}}
	status := map[string]interface{}{"cluster_id": "nsx-a"}
	patches := gomonkey.ApplyMethod(service.NSXClient.Cluster, "HttpGet", func(_ *nsx.Cluster, path string) (map[string]interface{}, error) {
		require.Equal(t, "api/v1/cluster/status", path)
		return status, nil
	})
	defer patches.Reset()
	service.SetUpStore()

	clusterScope, accountScope := common.TagScopeCluster, common.TagScopeNSXServiceAccountCRUID
	piID, certificateID, accountUID := "principal", "certificate", "account"
	otherID, otherCluster := "other-principal", "other-supervisor"
	original := &mpmodel.PrincipalIdentity{
		Id: &piID, Name: &piID, CertificateId: &certificateID,
		Tags: []mpmodel.Tag{{Scope: &clusterScope, Tag: &cfg.Cluster}, {Scope: &accountScope, Tag: &accountUID}},
	}
	principals.live = original
	certificates.certificate = mpmodel.Certificate{Id: &certificateID, LeafCertificateSha256Thumbprint: common.String("original-thumbprint")}
	require.NoError(t, service.PrincipalIdentityStore.Add(original))
	require.NoError(t, service.PrincipalIdentityStore.Add(&mpmodel.PrincipalIdentity{
		Id: &otherID, Name: &otherID,
		Tags: []mpmodel.Tag{{Scope: &clusterScope, Tag: &otherCluster}, {Scope: &accountScope, Tag: &accountUID}},
	}))

	require.ErrorIs(t, service.CleanupGuestRegistrations(ctx, stateFile, nil), failure)
	require.FileExists(t, stateFile)
	require.Nil(t, service.PrincipalIdentityStore.GetByKey(piID))
	service.SetUpStore() // A new invocation no longer discovers the deleted principal.
	certificates.err = nil
	status["cluster_id"] = "nsx-b"
	require.ErrorContains(t, service.CleanupGuestRegistrations(ctx, stateFile, nil), "belongs to NSX cluster")
	require.FileExists(t, stateFile)
	require.Equal(t, []string{piID}, principals.deleted)
	require.Equal(t, []string{certificateID}, certificates.deleted)
	status["cluster_id"] = "nsx-a"
	// The same Supervisor can have a different NSXServiceAccount using this ID.
	replacement := *original
	replacement.Tags = []mpmodel.Tag{{Scope: &clusterScope, Tag: &cfg.Cluster}, {Scope: &accountScope, Tag: common.String("replacement-account")}}
	principals.live = &replacement
	require.NoError(t, service.PrincipalIdentityStore.Add(&replacement))
	require.ErrorContains(t, service.CleanupGuestRegistrations(ctx, stateFile, nil), "no longer matches cleanup ownership")
	require.Equal(t, []string{piID}, principals.deleted)
	require.Equal(t, []string{certificateID}, certificates.deleted)
	require.NoError(t, service.PrincipalIdentityStore.Delete(&replacement))

	principals.live = &mpmodel.PrincipalIdentity{Id: &otherID, CertificateId: &certificateID}
	require.ErrorContains(t, service.CleanupGuestRegistrations(ctx, stateFile, nil), "still referenced by a principal identity")
	require.Equal(t, []string{certificateID}, certificates.deleted)
	principals.live = nil
	certificates.certificate.LeafCertificateSha256Thumbprint = common.String("replacement-thumbprint")
	require.ErrorContains(t, service.CleanupGuestRegistrations(ctx, stateFile, nil), "no longer matches cleanup identity")
	require.Equal(t, []string{certificateID}, certificates.deleted)
	require.FileExists(t, stateFile)
	certificates.certificate.LeafCertificateSha256Thumbprint = common.String("original-thumbprint")
	require.NoError(t, service.CleanupGuestRegistrations(ctx, stateFile, nil))
	require.Equal(t, []string{piID}, principals.deleted)
	require.Equal(t, []string{certificateID, certificateID}, certificates.deleted)
	require.NoFileExists(t, stateFile)
}

type cleanupControlPlanes struct {
	fakeClusterControlPlanesClient
	deleted []string
}

func (c *cleanupControlPlanes) Delete(_, _, id string, cascade *bool) error {
	c.deleted = append(c.deleted, id)
	return nil
}

func TestCleanupBeforeVPCDeletionPreservesUnownedControlPlanes(t *testing.T) {
	svc := NSXServiceAccountService{Service: newFakeCommonService()}
	svc.NSXConfig.Cluster = "supervisor"
	ccps := &cleanupControlPlanes{}
	svc.NSXClient.ClusterControlPlanesClient = ccps
	svc.SetUpStore()
	cluster := model.Tag{Scope: common.String(common.TagScopeCluster), Tag: &svc.NSXConfig.Cluster}
	uid := model.Tag{Scope: common.String(common.TagScopeNSXServiceAccountCRUID), Tag: common.String("account")}
	for id, tags := range map[string][]model.Tag{
		"owned":              {cluster, uid},
		"missing-uid":        {cluster},
		"empty-uid":          {cluster, {Scope: uid.Scope, Tag: common.String("")}},
		"other-supervisor":   {{Scope: cluster.Scope, Tag: common.String("other")}, uid},
		"missing-supervisor": {uid},
	} {
		require.NoError(t, svc.ClusterControlPlaneStore.Add(&model.ClusterControlPlane{Id: common.String(id), Tags: tags}))
	}
	require.NoError(t, svc.CleanupBeforeVPCDeletion(context.Background()))
	require.Equal(t, []string{"owned"}, ccps.deleted)
	require.Nil(t, svc.ClusterControlPlaneStore.GetByKey("owned"))
	require.Len(t, svc.ClusterControlPlaneStore.List(), 4)
}

func TestCleanupGuestRegistrationsDeletesGuestInventoryBeforeCCP(t *testing.T) {
	ctx := context.Background()
	cfg := config.NewNSXOpertorConfig()
	cfg.Cluster = "supervisor"
	ccps := &cleanupControlPlanes{}
	service := NSXServiceAccountService{Service: common.Service{
		NSXConfig: cfg,
		NSXClient: &nsx.Client{ClusterControlPlanesClient: ccps},
	}}
	service.SetUpStore()
	clusterScope, accountScope := common.TagScopeCluster, common.TagScopeNSXServiceAccountCRUID
	ccpID, nodeID, accountUID := "ccp", "guest", "account"
	require.NoError(t, service.ClusterControlPlaneStore.Add(&model.ClusterControlPlane{
		Id: &ccpID, NodeId: &nodeID,
		Tags: []model.Tag{{Scope: &clusterScope, Tag: &cfg.Cluster}, {Scope: &accountScope, Tag: &accountUID}},
	}))

	stateFile := filepath.Join(t.TempDir(), "cleanup.json")
	failure := errors.New("guest inventory deletion unavailable")
	require.ErrorIs(t, service.CleanupGuestRegistrations(ctx, stateFile, func(id string, _ context.Context) error {
		require.Equal(t, nodeID, id)
		return failure
	}), failure)
	require.Empty(t, ccps.deleted)
	require.NoError(t, service.CleanupGuestRegistrations(ctx, stateFile, func(id string, _ context.Context) error {
		require.Equal(t, nodeID, id)
		require.Empty(t, ccps.deleted)
		// A second invocation opens the same lock independently while this
		// cleanup is between inventory and CCP deletion.
		require.ErrorIs(t, service.CleanupGuestRegistrations(ctx, stateFile, nil), syscall.EWOULDBLOCK)
		return nsxutil.HttpNotFoundError
	}))
	require.Equal(t, []string{ccpID}, ccps.deleted)
}

func TestCleanupGuestRegistrationsRequiresNodeID(t *testing.T) {
	for _, nodeID := range []*string{nil, common.String("")} {
		svc := NSXServiceAccountService{Service: newFakeCommonService()}
		svc.NSXConfig.Cluster = "supervisor"
		ccps := &cleanupControlPlanes{}
		svc.NSXClient.ClusterControlPlanesClient = ccps
		svc.SetUpStore()
		require.NoError(t, svc.ClusterControlPlaneStore.Add(&model.ClusterControlPlane{
			Id: common.String("ccp"), NodeId: nodeID,
			Tags: []model.Tag{
				{Scope: common.String(common.TagScopeCluster), Tag: &svc.NSXConfig.Cluster},
				{Scope: common.String(common.TagScopeNSXServiceAccountCRUID), Tag: common.String("account")},
			},
		}))
		err := svc.CleanupGuestRegistrations(context.Background(), filepath.Join(t.TempDir(), "cleanup.json"), nil)
		require.ErrorContains(t, err, "without a node ID")
		require.Empty(t, ccps.deleted)
	}
}

func TestCleanupGuestRegistrationsRejectsInvalidState(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"missing cluster", `{"Principals":{"p":"c"}}`},
		{"wrong cluster", `{"Cluster":"other","Principals":{"p":"c"}}`},
		{"missing principals", `{"Cluster":"supervisor","NSXClusterID":"nsx-a"}`},
		{"missing NSX cluster", `{"Cluster":"supervisor","Principals":{"p":"c"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cleanup.json")
			require.NoError(t, os.WriteFile(path, []byte(tc.content), 0600))
			svc := NSXServiceAccountService{Service: newFakeCommonService()}
			svc.NSXConfig.Cluster = "supervisor"
			principals, certificates := &cleanupPrincipals{}, &cleanupCertificates{}
			svc.NSXClient.PrincipalIdentitiesClient = principals
			svc.NSXClient.CertificatesClient = certificates
			svc.SetUpStore()
			require.ErrorContains(t, svc.CleanupGuestRegistrations(context.Background(), path, nil), "invalid cleanup state")
			require.Empty(t, principals.deleted)
			require.Empty(t, certificates.deleted)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tc.content, string(data))
		})
	}
}

type blockedCleanupQuery struct{ started, release chan struct{} }

func (q *blockedCleanupQuery) List(string, *string, *string, *int64, *bool, *string) (model.SearchResponse, error) {
	close(q.started)
	<-q.release
	return model.SearchResponse{}, nil
}

func TestCleanupDiscoveryCancellation(t *testing.T) {
	service := newFakeCommonService()
	query := &blockedCleanupQuery{make(chan struct{}), make(chan struct{})}
	defer close(query.release)
	service.NSXClient.QueryClient = query
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := InitializeNSXServiceAccountWithContext(ctx, service)
		done <- err
	}()
	select {
	case <-query.started:
	case <-time.After(5 * time.Second):
		t.Fatal("search did not start")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("discovery did not return after cancellation")
	}
}
