/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package dns

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	pkgmock "github.com/vmware-tanzu/nsx-operator/pkg/mock"
	dnsrecmocks "github.com/vmware-tanzu/nsx-operator/pkg/mock/dnsrecordsclient"
	dnszonemocks "github.com/vmware-tanzu/nsx-operator/pkg/mock/dnszonesclient"
	orgrootmocks "github.com/vmware-tanzu/nsx-operator/pkg/mock/orgrootclient"
	realizedmocks "github.com/vmware-tanzu/nsx-operator/pkg/mock/realizedentitiesclient"
	searchmocks "github.com/vmware-tanzu/nsx-operator/pkg/mock/searchclient"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	extdns "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/endpoint"
)

var _ servicecommon.VPCServiceProvider = (*pkgmock.MockVPCServiceProvider)(nil)

// Policy DNS zone paths must match dnsZonePathRe in zones.go:
const (
	testDNSZonePathT      = "/orgs/org1/projects/proj1/dns-services/ds1/zones/zone-t"
	testDNSZonePathGw     = "/orgs/org1/projects/proj1/dns-services/ds1/zones/zone-gw"
	testDNSZonePathZ      = "/orgs/org1/projects/proj1/dns-services/ds1/zones/zone-z"
	testDNSZonePathShared = "/orgs/org1/projects/proj1/dns-services/ds1/zones/zone-shared"
	testDNSZonePathDemo   = "/orgs/org1/projects/proj1/dns-services/ds1/zones/zone-demo"
	testDNSZonePathOld    = "/orgs/org1/projects/proj1/dns-services/ds1/zones/zone-old"
	testDNSZonePathKeep   = "/orgs/org1/projects/proj1/dns-services/ds1/zones/zone-keep"
	testDNSZonePathOther  = "/orgs/org1/projects/proj1/dns-services/ds1/zones/zone-other"
)

func testVPCNetworkConfiguration() *v1alpha1.VPCNetworkConfiguration {
	return &v1alpha1.VPCNetworkConfiguration{
		Spec: v1alpha1.VPCNetworkConfigurationSpec{
			DNSZones: []string{testDNSZonePathT},
		},
		Status: v1alpha1.VPCNetworkConfigurationStatus{
			VPCs: []v1alpha1.VPCInfo{{
				VPCPath: "/orgs/org1/projects/proj1/vpcs/vpc1",
			}},
		},
	}
}

// testDNSZoneMapForVPCFixture maps Spec.DNSZones paths to delegated DNS domain names (avoids live NSX Get in tests).
func testDNSZoneMapForVPCFixture() map[string]string {
	return map[string]string{
		testDNSZonePathT:      "example.com",
		testDNSZonePathGw:     "example.com",
		testDNSZonePathZ:      "example.com",
		testDNSZonePathShared: "example.com",
		testDNSZonePathDemo:   "demo.example.com",
		testDNSZonePathOld:    "example.com",
		testDNSZonePathKeep:   "example.com",
		testDNSZonePathOther:  "example.com",
	}
}

// testDNSSvc bundles a DNSRecordService with the NSX mock's body-registry so each test
// is hermetic: no package-level state is shared between test cases.
type testDNSSvc struct {
	*DNSRecordService
	bodies map[string]*model.DnsRecord
}

// registerBodiesForBatch pre-populates the mock Get registry with the records that
// would be returned by NSX after a successful PATCH for each row in batch.
func registerBodiesForBatch(t *testing.T, env *testDNSSvc, batch *AggregatedDNSEndpoints) {
	t.Helper()
	if batch == nil || batch.Owner == nil {
		return
	}
	for _, row := range batch.Rows {
		rec, _ := env.BuildDnsRecord(batch.Owner, row)
		if rec == nil || rec.Id == nil {
			continue
		}
		cp := *rec
		env.bodies[*rec.Id] = &cp
	}
}

func recordStoreKey(zonePath, recordName, recordType string) string {
	_, path, _ := getRecordIDAndPathAndType(recordName, recordType, zonePath)
	return path
}

func newTestNSXClient(t *testing.T, bodies map[string]*model.DnsRecord) *nsx.Client {
	t.Helper()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	orgRoot := orgrootmocks.NewMockOrgRootClient(ctrl)
	orgRoot.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	realized := realizedmocks.NewMockRealizedEntitiesClient(ctrl)
	st := model.GenericPolicyRealizedResource_STATE_REALIZED
	realized.EXPECT().List(gomock.Any(), gomock.Any()).Return(model.GenericPolicyRealizedResourceListResult{
		Results: []model.GenericPolicyRealizedResource{{State: &st}},
	}, nil).AnyTimes()

	dnsRec := dnsrecmocks.NewMockDnsRecordsClient(ctrl)
	dnsRec.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(orgID, projectID, recordID string) (model.DnsRecord, error) {
			p := fmt.Sprintf("/orgs/%s/projects/%s/%s/%s", orgID, projectID, DNSRecordPathSegment, recordID)
			if d := bodies[recordID]; d != nil {
				out := *d
				out.Id = &recordID
				out.Path = &p
				return out, nil
			}
			rid := recordID
			return model.DnsRecord{Id: &rid, Path: &p}, nil
		}).AnyTimes()
	dnsRec.EXPECT().Delete(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	return &nsx.Client{
		OrgRootClient:          orgRoot,
		RealizedEntitiesClient: realized,
		DnsRecordsClient:       dnsRec,
	}
}

func newTestDNSRecordService(t *testing.T, store *RecordStore) *testDNSSvc {
	t.Helper()
	bodies := make(map[string]*model.DnsRecord)
	fc := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	builder, err := servicecommon.PolicyPathDnsRecord.NewPolicyTreeBuilder()
	require.NoError(t, err)
	svc := &DNSRecordService{
		Service: servicecommon.Service{
			Client:    fc,
			NSXConfig: &config.NSXOperatorConfig{CoeConfig: &config.CoeConfig{Cluster: "unit-test"}},
			NSXClient: newTestNSXClient(t, bodies),
		},
		DNSRecordStore:   store,
		DnsRecordBuilder: builder,
	}
	return &testDNSSvc{DNSRecordService: svc, bodies: bodies}
}

func requireNoErrCreateDNS(ctx context.Context, t *testing.T, env *testDNSSvc, batch *AggregatedDNSEndpoints) {
	t.Helper()
	registerBodiesForBatch(t, env, batch)
	_, err := env.CreateOrUpdateRecords(ctx, batch)
	require.NoError(t, err)
}

func requireNoErrDeleteDNS(ctx context.Context, t *testing.T, env *testDNSSvc, kind, ns, name string) {
	t.Helper()
	toUpdate, toDelete, _ := env.calculateRecordsForDeletion(kind, ns, name)
	for _, rec := range toUpdate {
		cp := *rec
		env.bodies[*rec.Id] = &cp
	}
	for _, rec := range toDelete {
		delete(env.bodies, *rec.Id)
	}

	_, err := env.DNSRecordService.DeleteRecordByOwnerNN(ctx, kind, ns, name)
	require.NoError(t, err)
}

func TestCreateOrUpdateRecords_ownerScopedEmptyRowsPrunes(t *testing.T) {
	ctx := context.Background()
	store := BuildDNSRecordStore()
	env := newTestDNSRecordService(t, store)
	owner := &ResourceRef{
		Kind:   ResourceKindGateway,
		Object: &metav1.ObjectMeta{Namespace: "ns", Name: "gw", UID: types.UID("gwuid")},
	}
	ep := extdns.NewEndpoint("gw.example.com", extdns.RecordTypeA, "192.0.2.1")
	ep.WithLabel(EndpointLabelParentGateway, "ns/gw")
	row := EndpointRow{Endpoint: ep, zonePath: testDNSZonePathGw, nsxRecordName: "gw"}

	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{row}))
	key := recordStoreKey(row.zonePath, row.nsxRecordName, row.Endpoint.RecordType)
	require.NotNil(t, store.GetByKey(key))

	requireNoErrCreateDNS(ctx, t, env, &AggregatedDNSEndpoints{
		Namespace: "ns",
		Owner:     owner,
		Rows:      nil,
	})
	require.Nil(t, store.GetByKey(key))
}

func TestValidateEndpointsByZone_table(t *testing.T) {
	intPtr := func(n int) *int { return &n }
	ep := extdns.NewEndpoint("svc.example.com", extdns.RecordTypeA, "10.0.0.1")
	ep.WithLabel(EndpointLabelParentGateway, "ns/gw")
	tableOwner := func(ns string) *ResourceRef {
		return &ResourceRef{
			Kind:   ResourceKindGateway,
			Object: &metav1.ObjectMeta{Namespace: ns, Name: "gw-table", UID: "zone-table"},
		}
	}

	baseSvc := func(vpc servicecommon.VPCServiceProvider) *DNSRecordService {
		return &DNSRecordService{
			Service: servicecommon.Service{
				NSXConfig: &config.NSXOperatorConfig{CoeConfig: &config.CoeConfig{Cluster: "unit-test"}},
			},
			VPCService:     vpc,
			DNSZoneMap:     NewDNSZoneCacheFromMap(testDNSZoneMapForVPCFixture()),
			DNSRecordStore: BuildDNSRecordStore(),
		}
	}
	buildVPC := func(t *testing.T, nc *v1alpha1.VPCNetworkConfiguration, retErr error) servicecommon.VPCServiceProvider {
		m := &pkgmock.MockVPCServiceProvider{}
		m.On("GetVPCNetworkConfigByNamespace", mock.AnythingOfType("string")).Return(nc, retErr).Once()
		t.Cleanup(func() { m.AssertExpectations(t) })
		return m
	}

	ncWithoutDNSZones := testVPCNetworkConfiguration()
	ncWithoutDNSZones.Spec.DNSZones = nil

	tests := []struct {
		name             string
		nc               *v1alpha1.VPCNetworkConfiguration
		vpcErr           error
		buildOwner       func(ns string) *ResourceRef // nil → tableOwner(ns)
		ns               string
		eps              []*extdns.Endpoint
		wantZone         string
		errSub           string
		wantZoneValErr   bool              // error must be *DNSZoneValidationError
		wantAllowedOnErr map[string]string // non-nil: allowedZones must equal this on error
		wantN            *int              // when non-nil, assert len(rows)==*wantN instead of len(eps)
	}{
		{
			name: "happy_path",
			nc:   testVPCNetworkConfiguration(),
			ns:   "tenant", eps: []*extdns.Endpoint{ep}, wantZone: testDNSZonePathT,
			wantN: intPtr(1),
		},
		{
			name: "no_DNS_zones_in_VPC_spec",
			nc:   ncWithoutDNSZones,
			ns:   "n", eps: []*extdns.Endpoint{ep}, errSub: "no DNS zones are permitted for the namespace",
			wantZoneValErr: true,
		},
		{
			name:   "GetVPCNetworkConfigByNamespace_error",
			nc:     nil,
			vpcErr: errors.New("vpc down"),
			ns:     "n", eps: []*extdns.Endpoint{ep}, errSub: "failed to find VPCNetworkConfiguration",
		},
		{
			name: "VPCNetworkConfiguration_not_found",
			nc:   nil,
			ns:   "n", eps: []*extdns.Endpoint{ep}, errSub: "VPCNetworkConfiguration for the Namespace n does not exist",
		},
		{
			name:  "wildcard_dns_name_skipped",
			nc:    testVPCNetworkConfiguration(),
			ns:    "tenant",
			eps:   []*extdns.Endpoint{extdns.NewEndpoint("*.apps.example.com", extdns.RecordTypeA, "10.0.0.1")},
			wantN: intPtr(0),
		},
		{
			name: "wildcard_skipped_concrete_hostname_kept",
			nc:   testVPCNetworkConfiguration(),
			ns:   "tenant",
			eps: []*extdns.Endpoint{
				extdns.NewEndpoint("*.apps.example.com", extdns.RecordTypeA, "10.0.0.2"),
				ep,
			},
			wantZone: testDNSZonePathT,
			wantN:    intPtr(1),
		},
		{
			// and allowedZones must still be returned alongside the validation error.
			name:             "hostname_not_in_zone_is_DNSZoneValidationError_with_allowedZones",
			nc:               testVPCNetworkConfiguration(), // zone = example.com
			ns:               "tenant",
			eps:              []*extdns.Endpoint{extdns.NewEndpoint("svc.other.example", extdns.RecordTypeA, "10.0.0.1")},
			errSub:           "does not match any allowed DNS domain",
			wantZoneValErr:   true,
			wantAllowedOnErr: map[string]string{testDNSZonePathT: "example.com"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := baseSvc(buildVPC(t, tt.nc, tt.vpcErr))
			owner := tableOwner(tt.ns)
			if tt.buildOwner != nil {
				owner = tt.buildOwner(tt.ns)
			}
			rows, allowed, err := svc.ValidateEndpointsByZone(tt.ns, owner, tt.eps)
			if tt.errSub != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.errSub)
				if tt.wantZoneValErr {
					var zve *DNSZoneValidationError
					require.ErrorAs(t, err, &zve, "expected *DNSZoneValidationError")
				}
				if tt.wantAllowedOnErr != nil {
					require.Equal(t, tt.wantAllowedOnErr, allowed, "allowedZones must be returned even on error")
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, map[string]string{testDNSZonePathT: "example.com"}, allowed)
			if tt.wantN != nil {
				require.Len(t, rows, *tt.wantN)
				if *tt.wantN > 0 {
					require.Equal(t, tt.wantZone, rows[0].zonePath)
					require.Equal(t, "svc.example.com", rows[0].DNSName)
				}
				return
			}
			require.Len(t, rows, len(tt.eps))
			require.Equal(t, tt.wantZone, rows[0].zonePath)
		})
	}
}

func TestDNSRecordService_deletesAndQueries_table(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name string
		run  func(t *testing.T, env *testDNSSvc)
	}{
		{
			name: "DeleteRecordByOwnerNN_gateway_removes_row_and_gateway_index",
			run: func(t *testing.T, env *testDNSSvc) {
				owner := &ResourceRef{
					Kind:   ResourceKindGateway,
					Object: &metav1.ObjectMeta{Namespace: "app", Name: "gw1", UID: types.UID("g1")},
				}
				z := testDNSZonePathZ
				ep := extdns.NewEndpoint("gw.example.com", extdns.RecordTypeA, "10.0.0.1")
				ep.WithLabel(EndpointLabelParentGateway, "app/gw1")
				row := EndpointRow{Endpoint: ep, zonePath: z, nsxRecordName: "gw.example.com"}
				rec, _ := env.BuildDnsRecord(owner, row)
				require.NotNil(t, rec)
				requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{row}))
				key := recordStoreKey(row.zonePath, row.nsxRecordName, row.Endpoint.RecordType)
				require.NotNil(t, env.DNSRecordStore.GetByKey(key))
				requireNoErrDeleteDNS(ctx, t, env, ResourceKindGateway, "app", "gw1")
				require.Nil(t, env.DNSRecordStore.GetByKey(key))
			},
		},
		{
			name: "DeleteRecordByOwnerNN_gateway_does_not_remove_HTTPRoute_rows",
			run: func(t *testing.T, env *testDNSSvc) {
				gwOwner := &ResourceRef{
					Kind:   ResourceKindGateway,
					Object: &metav1.ObjectMeta{Namespace: "app", Name: "gw1", UID: types.UID("g1")},
				}
				z := testDNSZonePathZ
				epG := extdns.NewEndpoint("gw.example.com", extdns.RecordTypeA, "10.0.0.1")
				epG.WithLabel(EndpointLabelParentGateway, "app/gw1")
				rowG := EndpointRow{Endpoint: epG, zonePath: z, nsxRecordName: "gw.example.com"}
				rec, _ := env.BuildDnsRecord(gwOwner, rowG)
				require.NotNil(t, rec)
				requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(gwOwner, []EndpointRow{rowG}))
				hrEp := extdns.NewEndpoint("r.example.com", extdns.RecordTypeA, "10.0.0.2")
				hrEp.WithLabel(EndpointLabelParentGateway, "app/gw1")
				hrRow := NewEndpointRow(hrEp, z, "r.example.com")
				hrOwner := &ResourceRef{
					Kind:   ResourceKindHTTPRoute,
					Object: &metav1.ObjectMeta{Namespace: "app", Name: "hr1", UID: types.UID("u-hr")},
				}
				rec, err := env.BuildDnsRecord(hrOwner, *hrRow)
				require.NoError(t, err)
				require.NotNil(t, rec)
				requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(hrOwner, []EndpointRow{*hrRow}))
				requireNoErrDeleteDNS(ctx, t, env, ResourceKindGateway, "app", "gw1")
				require.Nil(t, env.DNSRecordStore.GetByKey(recordStoreKey(rowG.zonePath, rowG.nsxRecordName, rowG.Endpoint.RecordType)))
				require.NotNil(t, env.DNSRecordStore.GetByKey(recordStoreKey(hrRow.zonePath, hrRow.nsxRecordName, hrRow.Endpoint.RecordType)))
			},
		},
		{
			name: "ListRecordOwnerResource_maps_HTTPRoute_owner",
			run: func(t *testing.T, env *testDNSSvc) {
				ns := "demo"
				demoEp := extdns.NewEndpoint("svc.demo.example.com", extdns.RecordTypeA, "192.0.2.10")
				demoEp.WithLabel(EndpointLabelParentGateway, "demo/gw1")
				row := NewEndpointRow(demoEp, testDNSZonePathDemo, "svc.demo.example.com")
				hrOwner := &ResourceRef{
					Kind:   ResourceKindHTTPRoute,
					Object: &metav1.ObjectMeta{Namespace: ns, Name: "hr1", UID: types.UID("uid-hr1")},
				}
				rec, _ := env.BuildDnsRecord(hrOwner, *row)
				require.NotNil(t, rec)
				requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(hrOwner, []EndpointRow{*row}))
				require.True(t, env.ListReferredGatewayNN().Has(types.NamespacedName{Namespace: "demo", Name: "gw1"}))
				groups := env.ListRecordOwnerResource()
				nn := types.NamespacedName{Namespace: ns, Name: "hr1"}
				require.True(t, groups[ResourceKindHTTPRoute].Has(nn), "got map %#v", groups)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newTestDNSRecordService(t, BuildDNSRecordStore())
			tt.run(t, env)
		})
	}
}

// dnsRecordStructValue converts rec to a *data.StructValue for use in mock SearchResponse.Results.
func dnsRecordStructValue(t *testing.T, rec model.DnsRecord) *data.StructValue {
	t.Helper()
	dv, errs := servicecommon.NewConverter().ConvertToVapi(rec, model.DnsRecordBindingType())
	require.Empty(t, errs, "ConvertToVapi failed")
	sv, ok := dv.(*data.StructValue)
	require.True(t, ok, "expected *data.StructValue from ConvertToVapi")
	return sv
}

func TestInitializeDNSRecordService_table(t *testing.T) {
	enableDNSRecordFeatureForTest(t)
	cfg := &config.NSXOperatorConfig{CoeConfig: &config.CoeConfig{Cluster: "unit-test"}}
	require.NoError(t, v1alpha1.AddToScheme(clientgoscheme.Scheme))
	fc := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build()
	vpcM := &pkgmock.MockVPCServiceProvider{}

	// A minimal record whose ZonePath falls into testDNSZonePathT.
	recWithZone := model.DnsRecord{
		Id:       servicecommon.String("rec-warmup"),
		Path:     servicecommon.String("/orgs/org1/projects/proj1/dns-records/rec-warmup"),
		ZonePath: servicecommon.String(testDNSZonePathT),
	}

	tests := []struct {
		name      string
		setupMock func(t *testing.T, ctrl *gomock.Controller) *nsx.Client
		wantErr   bool
		checkSvc  func(t *testing.T, svc *DNSRecordService)
	}{
		{
			name: "store_search_error_propagates",
			setupMock: func(t *testing.T, ctrl *gomock.Controller) *nsx.Client {
				qc := searchmocks.NewMockQueryClient(ctrl)
				qc.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(model.SearchResponse{}, errors.New("nsx search down")).Times(1)
				return &nsx.Client{QueryClient: qc, NsxConfig: cfg}
			},
			wantErr: true,
		},
		{
			name: "empty_store_no_zone_warmup",
			setupMock: func(t *testing.T, ctrl *gomock.Controller) *nsx.Client {
				qc := searchmocks.NewMockQueryClient(ctrl)
				rc := int64(0)
				qc.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(model.SearchResponse{Results: nil, Cursor: nil, ResultCount: &rc}, nil).Times(1)
				// DnsZoneClient.Get must NOT be called: no records, no warm-up.
				zc := dnszonemocks.NewMockZonesClient(ctrl)
				return &nsx.Client{QueryClient: qc, DnsZoneClient: zc, NsxConfig: cfg}
			},
			checkSvc: func(t *testing.T, svc *DNSRecordService) {
				require.NotNil(t, svc.DNSRecordStore)
				require.NotNil(t, svc.VPCService)
				require.NotNil(t, svc.DnsRecordBuilder)
				require.NotNil(t, svc.DNSZoneMap)
				_, found := svc.DNSZoneMap.get(testDNSZonePathT)
				require.False(t, found, "zone map must be empty when store is empty")
			},
		},
		{
			name: "warmup_zone_domain_populated",
			setupMock: func(t *testing.T, ctrl *gomock.Controller) *nsx.Client {
				sv := dnsRecordStructValue(t, recWithZone)
				rc := int64(1)
				qc := searchmocks.NewMockQueryClient(ctrl)
				qc.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(model.SearchResponse{Results: []*data.StructValue{sv}, Cursor: nil, ResultCount: &rc}, nil).Times(1)
				domain := "example.com"
				zc := dnszonemocks.NewMockZonesClient(ctrl)
				zc.EXPECT().Get("org1", "proj1", "ds1", "zone-t").Return(model.DnsZone{DnsDomainName: &domain}, nil).Times(1)
				return &nsx.Client{QueryClient: qc, DnsZoneClient: zc, NsxConfig: cfg}
			},
			checkSvc: func(t *testing.T, svc *DNSRecordService) {
				got, found := svc.DNSZoneMap.get(testDNSZonePathT)
				require.True(t, found, "zone path must be in DNSZoneMap after successful warm-up")
				require.Equal(t, "example.com", got)
				// After restart, a populated store and successful warm-up avoid another NSX GET.
				domain, err := svc.RefreshDNSZone(testDNSZonePathT, false)
				require.NoError(t, err)
				require.Equal(t, "example.com", domain)

			},
		},
		{
			name: "warmup_zone_fetch_error_nonfatal",
			setupMock: func(t *testing.T, ctrl *gomock.Controller) *nsx.Client {
				sv := dnsRecordStructValue(t, recWithZone)
				rc := int64(1)
				qc := searchmocks.NewMockQueryClient(ctrl)
				qc.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(model.SearchResponse{Results: []*data.StructValue{sv}, Cursor: nil, ResultCount: &rc}, nil).Times(1)
				zc := dnszonemocks.NewMockZonesClient(ctrl)
				gomock.InOrder(
					zc.EXPECT().Get("org1", "proj1", "ds1", "zone-t").Return(model.DnsZone{}, errors.New("nsx zone unavailable")),
					zc.EXPECT().Get("org1", "proj1", "ds1", "zone-t").Return(model.DnsZone{DnsDomainName: servicecommon.String("example.com")}, nil),
				)
				return &nsx.Client{QueryClient: qc, DnsZoneClient: zc, NsxConfig: cfg}
			},
			checkSvc: func(t *testing.T, svc *DNSRecordService) {
				_, found := svc.DNSZoneMap.get(testDNSZonePathT)
				require.False(t, found, "zone map must not be populated when zone fetch errors")
				// The restored record must not suppress retry when warm-up left no cached domain.
				domain, err := svc.RefreshDNSZone(testDNSZonePathT, false)
				require.NoError(t, err)
				require.Equal(t, "example.com", domain)
			},
		},
		{
			name: "warmup_nil_domain_name_not_cached",
			setupMock: func(t *testing.T, ctrl *gomock.Controller) *nsx.Client {
				sv := dnsRecordStructValue(t, recWithZone)
				rc := int64(1)
				qc := searchmocks.NewMockQueryClient(ctrl)
				qc.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(model.SearchResponse{Results: []*data.StructValue{sv}, Cursor: nil, ResultCount: &rc}, nil).Times(1)
				zc := dnszonemocks.NewMockZonesClient(ctrl)
				zc.EXPECT().Get("org1", "proj1", "ds1", "zone-t").Return(model.DnsZone{DnsDomainName: nil}, nil).Times(1)
				return &nsx.Client{QueryClient: qc, DnsZoneClient: zc, NsxConfig: cfg}
			},
			checkSvc: func(t *testing.T, svc *DNSRecordService) {
				_, found := svc.DNSZoneMap.get(testDNSZonePathT)
				require.False(t, found, "zone map must not be populated when DnsDomainName is nil")
			},
		},
		{
			name: "warmup_empty_domain_not_cached_and_retried",
			setupMock: func(t *testing.T, ctrl *gomock.Controller) *nsx.Client {
				sv := dnsRecordStructValue(t, recWithZone)
				rc := int64(1)
				qc := searchmocks.NewMockQueryClient(ctrl)
				qc.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(model.SearchResponse{Results: []*data.StructValue{sv}, ResultCount: &rc}, nil)
				zc := dnszonemocks.NewMockZonesClient(ctrl)
				gomock.InOrder(
					zc.EXPECT().Get("org1", "proj1", "ds1", "zone-t").Return(model.DnsZone{DnsDomainName: servicecommon.String("  ")}, nil),
					zc.EXPECT().Get("org1", "proj1", "ds1", "zone-t").Return(model.DnsZone{DnsDomainName: servicecommon.String("  ")}, nil),
					zc.EXPECT().Get("org1", "proj1", "ds1", "zone-t").Return(model.DnsZone{DnsDomainName: servicecommon.String("example.com")}, nil),
				)
				return &nsx.Client{QueryClient: qc, DnsZoneClient: zc, NsxConfig: cfg}
			},
			checkSvc: func(t *testing.T, svc *DNSRecordService) {
				_, found := svc.DNSZoneMap.get(testDNSZonePathT)
				require.False(t, found)
				_, err := svc.RefreshDNSZone(testDNSZonePathT, false)
				require.Error(t, err)
				_, found = svc.DNSZoneMap.get(testDNSZonePathT)
				require.False(t, found)
				domain, err := svc.RefreshDNSZone(testDNSZonePathT, false)
				require.NoError(t, err)
				require.Equal(t, "example.com", domain)
			},
		},
		{
			name: "warmup_dedup_same_zone_path_get_once",
			setupMock: func(t *testing.T, ctrl *gomock.Controller) *nsx.Client {
				rec2 := model.DnsRecord{
					Id:       servicecommon.String("rec-warmup-2"),
					Path:     servicecommon.String("/orgs/org1/projects/proj1/dns-records/rec-warmup-2"),
					ZonePath: servicecommon.String(testDNSZonePathT),
				}
				sv1 := dnsRecordStructValue(t, recWithZone)
				sv2 := dnsRecordStructValue(t, rec2)
				rc := int64(2)
				qc := searchmocks.NewMockQueryClient(ctrl)
				qc.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(model.SearchResponse{Results: []*data.StructValue{sv1, sv2}, Cursor: nil, ResultCount: &rc}, nil).Times(1)
				domain := "example.com"
				// Even though two records share the same zone path, Get must be called exactly once.
				zc := dnszonemocks.NewMockZonesClient(ctrl)
				zc.EXPECT().Get("org1", "proj1", "ds1", "zone-t").Return(model.DnsZone{DnsDomainName: &domain}, nil).Times(1)
				return &nsx.Client{QueryClient: qc, DnsZoneClient: zc, NsxConfig: cfg}
			},
			checkSvc: func(t *testing.T, svc *DNSRecordService) {
				got, found := svc.DNSZoneMap.get(testDNSZonePathT)
				require.True(t, found)
				require.Equal(t, "example.com", got)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			t.Cleanup(ctrl.Finish)
			svc, err := InitializeDNSRecordService(servicecommon.Service{
				Client:    fc,
				NSXConfig: cfg,
				NSXClient: tt.setupMock(t, ctrl),
			}, vpcM)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, svc)
			if tt.checkSvc != nil {
				tt.checkSvc(t, svc)
			}
		})
	}
}

func TestCreateOrUpdateRecords_ownerScoped_mergeUpdatesTargets(t *testing.T) {
	ctx := context.Background()
	store := BuildDNSRecordStore()
	env := newTestDNSRecordService(t, store)
	owner := &ResourceRef{
		Kind:   ResourceKindGateway,
		Object: &metav1.ObjectMeta{Namespace: "ns", Name: "gw", UID: types.UID("gwuid")},
	}
	z := testDNSZonePathZ
	recordName := "x.example.com"
	ep0 := extdns.NewEndpoint("x.example.com", extdns.RecordTypeA, "10.0.0.1")
	ep0.WithLabel(EndpointLabelParentGateway, "ns/gw")
	rec, _ := env.BuildDnsRecord(owner, EndpointRow{Endpoint: ep0, zonePath: z, nsxRecordName: recordName})
	require.NotNil(t, rec)
	for _, targets := range [][]string{{"10.0.0.1"}, {"10.0.0.2"}} {
		ep := extdns.NewEndpoint("x.example.com", extdns.RecordTypeA, targets...)
		ep.WithLabel(EndpointLabelParentGateway, "ns/gw")
		row := EndpointRow{Endpoint: ep, zonePath: z, nsxRecordName: recordName}
		requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{row}))
	}
	rec = store.GetByKey(recordStoreKey(testDNSZonePathZ, recordName, extdns.RecordTypeA))
	require.NotNil(t, rec)
	vals := append([]string(nil), rec.RecordValues...)
	require.Equal(t, []string{"10.0.0.2"}, vals)
}

func Test_CreateOrUpdateRecords_Service_DeleteByOwnerNN(t *testing.T) {
	ctx := context.Background()
	store := BuildDNSRecordStore()
	env := newTestDNSRecordService(t, store)
	meta := metav1.ObjectMeta{Name: "lbsvc", Namespace: "ns1", UID: types.UID("svc-uid-1")}
	owner := &ResourceRef{Kind: ResourceKindService, Object: &meta}
	z := testDNSZonePathZ
	ep := extdns.NewEndpoint("x.example.com", extdns.RecordTypeA, "10.0.0.1")
	ep.WithLabel(EndpointLabelParentGateway, "ns1/lbsvc")
	row := EndpointRow{Endpoint: ep, zonePath: z, nsxRecordName: "x.example.com"}
	rec, _ := env.BuildDnsRecord(owner, row)
	require.NotNil(t, rec)
	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{row}))
	require.Len(t, env.DNSRecordStore.GetByOwnerResourceNamespacedName(ResourceKindService, "ns1", "lbsvc"), 1)
	requireNoErrDeleteDNS(ctx, t, env, ResourceKindService, "ns1", "lbsvc")
	assert.Empty(t, env.DNSRecordStore.GetByOwnerResourceNamespacedName(ResourceKindService, "ns1", "lbsvc"))
}

func TestPendingGatewayRetainsExistingRecordsWithoutUpserting(t *testing.T) {
	store := BuildDNSRecordStore()
	env := newTestDNSRecordService(t, store)
	owner := &ResourceRef{Kind: ResourceKindGateway, Object: &metav1.ObjectMeta{Name: "gw", Namespace: "ns", UID: "gw-uid"}}
	row := func(name, ip string) EndpointRow {
		return *NewEndpointRow(extdns.NewEndpoint(name+".example.com", extdns.RecordTypeA, ip), testDNSZonePathZ, name)
	}
	for _, name := range []string{"keep", "removed"} {
		rec, err := env.BuildDnsRecord(owner, row(name, "192.0.2.1"))
		require.NoError(t, err)
		require.NoError(t, store.Add(rec))
	}
	batch := NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{row("keep", "192.0.2.2"), row("new", "192.0.2.2")})
	batch.RetainExistingOnly = true
	updates, deletes, err := env.applyDNSUpsertRows(batch)
	require.NoError(t, err)
	assert.Empty(t, updates, "retained records must keep their old targets and new names must not be created")
	require.Len(t, deletes, 1)
	assert.Equal(t, "removed", *deletes[0].RecordName)
	assert.Equal(t, []string{"192.0.2.1"}, store.GetByKey(recordStoreKey(testDNSZonePathZ, "keep", "A")).RecordValues)
}

func TestParseDnsRecordPolicyPath_table(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		wantOrg string
		wantPrj string
		wantID  string
		errSub  string
	}{
		{
			name:    "valid",
			path:    "/orgs/acme/projects/p1/dns-records/rec-a",
			wantOrg: "acme",
			wantPrj: "p1",
			wantID:  "rec-a",
		},
		{
			name:   "missing_segment",
			path:   "/orgs/acme/projects/p1/projects/rec-a",
			errSub: "invalid DnsRecord path",
		},
		{
			name:   "empty_path",
			path:   "",
			errSub: "empty DnsRecord path",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			org, prj, id, err := parseDnsRecordPolicyPath(tt.path)
			if tt.errSub != "" {
				require.Error(t, err)
				require.Contains(t, err.Error(), tt.errSub)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantOrg, org)
			require.Equal(t, tt.wantPrj, prj)
			require.Equal(t, tt.wantID, id)
		})
	}
}

func TestDedupeRecordsByPath(t *testing.T) {
	p := "/orgs/o/projects/p/dns-records/a"
	a := &model.DnsRecord{Path: servicecommon.String(p), Id: servicecommon.String("a"), MarkedForDelete: servicecommon.Bool(true)}
	b := &model.DnsRecord{Path: servicecommon.String(p), Id: servicecommon.String("b")}
	// In the simplified dedupeRecordsByPath, it just takes the last one it sees
	out := dedupeRecordsByPath([]*model.DnsRecord{a, b})
	require.Len(t, out, 1)
	require.Equal(t, "b", *out[0].Id)

	out2 := dedupeRecordsByPath([]*model.DnsRecord{b, a})
	require.Len(t, out2, 1)
	require.Equal(t, "a", *out2[0].Id)

	// nil/empty path cases
	c := &model.DnsRecord{Id: servicecommon.String("c")}
	d := &model.DnsRecord{Path: servicecommon.String("  "), Id: servicecommon.String("d")}
	var e *model.DnsRecord
	out3 := dedupeRecordsByPath([]*model.DnsRecord{a, c, d, e})
	require.Len(t, out3, 1)
	require.Equal(t, "a", *out3[0].Id)
}

func TestAppendRecordOwnershipTags_table(t *testing.T) {
	clusterTag := modelTag(servicecommon.TagScopeCluster, "cls")
	baseTags := []model.Tag{clusterTag}

	tests := []struct {
		name             string
		gwKey            string
		contributingKeys string
		wantScopes       []string
	}{
		{
			name:       "no gateway no contributing",
			wantScopes: []string{servicecommon.TagScopeCluster},
		},
		{
			name:       "gateway only",
			gwKey:      "ns1/gw1",
			wantScopes: []string{servicecommon.TagScopeCluster, servicecommon.TagScopeDNSRecordGatewayIndexList},
		},
		{
			name:             "contributing only",
			contributingKeys: "http_route/ns/r1",
			wantScopes:       []string{servicecommon.TagScopeCluster, servicecommon.TagScopeDNSRecordContributingOwners},
		},
		{
			name:             "gateway and contributing",
			gwKey:            "ns1/gw1",
			contributingKeys: "http_route/ns/r1,http_route/ns/r2",
			wantScopes:       []string{servicecommon.TagScopeCluster, servicecommon.TagScopeDNSRecordGatewayIndexList, servicecommon.TagScopeDNSRecordContributingOwners},
		},
		{
			name:       "whitespace-only gateway is skipped",
			gwKey:      "   ",
			wantScopes: []string{servicecommon.TagScopeCluster},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// pass a copy so we can verify the original is not mutated
			in := append([]model.Tag{}, baseTags...)
			var keys []string
			if tc.contributingKeys != "" {
				keys = strings.Split(tc.contributingKeys, ",")
			}
			got, err := appendGatewayAndContributionTags(in, tc.gwKey, keys)
			require.NoError(t, err)
			gotScopes := make([]string, 0, len(got))
			for _, tg := range got {
				if tg.Scope != nil {
					gotScopes = append(gotScopes, *tg.Scope)
				}
			}
			require.Equal(t, tc.wantScopes, gotScopes)
			// original baseTags slice must not be mutated
			require.Len(t, baseTags, 1)
		})
	}
}

func TestGetNSXDnsRecordType_table(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{extdns.RecordTypeA, model.DnsRecord_RECORD_TYPE_A},
		{extdns.RecordTypeAAAA, model.DnsRecord_RECORD_TYPE_AAAA},
		{extdns.RecordTypeCNAME, model.DnsRecord_RECORD_TYPE_CNAME},
		{extdns.RecordTypeNS, model.DnsRecord_RECORD_TYPE_NS},
		{extdns.RecordTypePTR, model.DnsRecord_RECORD_TYPE_PTR},
		{"UNKNOWN", model.DnsRecord_RECORD_TYPE_A},
		{"", model.DnsRecord_RECORD_TYPE_A},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			require.Equal(t, tc.want, getNSXDnsRecordType(tc.input))
		})
	}
}

func TestResourceKindFromCreatedForTag_table(t *testing.T) {
	tests := []struct {
		tag  string
		want string
	}{
		{servicecommon.TagValueDNSRecordForHTTPRoute, ResourceKindHTTPRoute},
		{servicecommon.TagValueDNSRecordForGRPCRoute, ResourceKindGRPCRoute},
		{servicecommon.TagValueDNSRecordForTLSRoute, ResourceKindTLSRoute},
		{servicecommon.TagValueDNSRecordForGateway, ResourceKindGateway},
		{servicecommon.TagValueDNSRecordForService, ResourceKindService},
		{servicecommon.TagValueDNSRecordForDNSRecord, ResourceKindDNSRecord},
		{"unknown_kind", ""},
		{"", ""},
	}
	for _, tc := range tests {
		t.Run(tc.tag, func(t *testing.T) {
			require.Equal(t, tc.want, resourceKindFromCreatedForTag(tc.tag))
		})
	}
}

func TestSortedNormalizedTagsForCompare_table(t *testing.T) {
	contrib := servicecommon.TagScopeDNSRecordContributingOwners
	cluster := servicecommon.TagScopeCluster
	gw := servicecommon.TagScopeDNSRecordGatewayIndexList

	tests := []struct {
		name           string
		tags           []model.Tag
		wantScopes     []string
		wantContribVal string
	}{
		{
			name:       "nil tags returns empty",
			tags:       nil,
			wantScopes: []string{},
		},
		{
			name:       "already sorted is unchanged",
			tags:       []model.Tag{modelTag(cluster, "c"), modelTag(gw, "v")},
			wantScopes: []string{cluster, gw},
		},
		{
			name:       "unsorted tags are sorted by scope",
			tags:       []model.Tag{modelTag(gw, "v"), modelTag(cluster, "c"), modelTag(contrib, "a/y,b/x")},
			wantScopes: []string{cluster, contrib, gw},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sortedNormalizedTagsForCompare(tc.tags)
			scopes := make([]string, 0, len(got))
			for _, tg := range got {
				if tg.Scope != nil {
					scopes = append(scopes, *tg.Scope)
				}
			}
			require.Equal(t, tc.wantScopes, scopes)
		})
	}
}

func TestRecordAfterPrimaryDeletePromotion_table(t *testing.T) {
	makeOwnerRec := func(kind, ns, name, path string) *model.DnsRecord {
		return &model.DnsRecord{
			Path: servicecommon.String(path),
			Tags: []model.Tag{
				modelTag(servicecommon.TagScopeDNSRecordFor, resourceKindToCreatedFor(kind)),
				modelTag(servicecommon.TagScopeDNSRecordOwnerNamespace, ns),
				modelTag(servicecommon.TagScopeDNSRecordOwnerName, name),
			},
		}
	}

	keyA := dnsRecordOwnerKey(servicecommon.TagValueDNSRecordForHTTPRoute, dnsRecordOwnerNamespacedNameKey("ns", "a"))
	keyB := dnsRecordOwnerKey(servicecommon.TagValueDNSRecordForHTTPRoute, dnsRecordOwnerNamespacedNameKey("ns", "b"))
	storeRecA := makeOwnerRec(ResourceKindHTTPRoute, "ns", "a", "/orgs/org1/projects/proj1/dns-records/for_a")
	sharedPath := servicecommon.String("/orgs/org1/projects/proj1/dns-records/shared")

	tests := []struct {
		name           string
		sortedContribs []string
		rec            *model.DnsRecord
		storeRecords   []*model.DnsRecord
		wantErr        bool
		wantOwnerName  string
		wantGateway    string
		wantContribs   []string
	}{
		{
			name:           "invalid contrib key format returns error",
			sortedContribs: []string{"badformat"},
			rec:            &model.DnsRecord{},
			wantErr:        true,
		},
		{
			name:           "unknown kind in contrib key returns error",
			sortedContribs: []string{"unknown_kind/ns/name"},
			rec:            &model.DnsRecord{},
			wantErr:        true,
		},
		{
			name:           "sole contributor promoted, no remaining contribs",
			sortedContribs: []string{keyA},
			rec:            &model.DnsRecord{Path: sharedPath},
			storeRecords:   []*model.DnsRecord{storeRecA},
			wantOwnerName:  "a",
			wantContribs:   nil,
		},
		{
			name:           "first of two contributors promoted, second remains",
			sortedContribs: []string{keyA, keyB},
			rec:            &model.DnsRecord{Path: sharedPath},
			storeRecords:   []*model.DnsRecord{storeRecA},
			wantOwnerName:  "a",
			wantContribs:   []string{keyB},
		},
		{
			name:           "gateway tag from original record is preserved",
			sortedContribs: []string{keyA},
			rec: &model.DnsRecord{
				Path: sharedPath,
				Tags: []model.Tag{modelTag(servicecommon.TagScopeDNSRecordGatewayIndexList, "ns/gw1")},
			},
			storeRecords:  []*model.DnsRecord{storeRecA},
			wantOwnerName: "a",
			wantGateway:   "ns/gw1",
			wantContribs:  nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := BuildDNSRecordStore()
			for _, r := range tc.storeRecords {
				require.NoError(t, store.Add(r))
			}
			env := newTestDNSRecordService(t, store)

			out, err := env.recordAfterPrimaryDeletePromotion(tc.rec, tc.sortedContribs)
			if tc.wantErr {
				require.Error(t, err)
				require.Nil(t, out)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out)
			require.Nil(t, out.MarkedForDelete)
			require.Equal(t, tc.wantOwnerName, firstTagValue(out.Tags, servicecommon.TagScopeDNSRecordOwnerName))
			require.Equal(t, tc.wantGateway, firstTagValue(out.Tags, servicecommon.TagScopeDNSRecordGatewayIndexList))
			require.Equal(t, tc.wantContribs, parseContributingOwnersFromRecord(out))
		})
	}
}

func TestClassifyOwnerRemoval_table(t *testing.T) {
	keyA := dnsRecordOwnerKey(servicecommon.TagValueDNSRecordForHTTPRoute, dnsRecordOwnerNamespacedNameKey("ns", "a"))
	keyB := dnsRecordOwnerKey(servicecommon.TagValueDNSRecordForHTTPRoute, dnsRecordOwnerNamespacedNameKey("ns", "b"))

	makeRec := func(ownerKey string, contribs []string, path string) *model.DnsRecord {
		createdFor, ns, name, _ := parseOwnerNNIndexKey(ownerKey)
		tags := []model.Tag{
			modelTag(servicecommon.TagScopeDNSRecordFor, createdFor),
			modelTag(servicecommon.TagScopeDNSRecordOwnerNamespace, ns),
			modelTag(servicecommon.TagScopeDNSRecordOwnerName, name),
		}
		if len(contribs) > 0 {
			plain, overflow, err := formatContributingOwnersTag(contribs)
			require.NoError(t, err)
			tags = append(tags, modelTag(servicecommon.TagScopeDNSRecordContributingOwners, plain))
			if overflow != "" {
				tags = append(tags, modelTag(servicecommon.TagScopeDNSRecordAdditionalContributingOwners, overflow))
			}
		}
		return &model.DnsRecord{Path: servicecommon.String(path), Tags: tags}
	}

	// Store record for the promoted owner (needed when primary is deleted with contribs)
	storeRecA := &model.DnsRecord{
		Path: servicecommon.String("/orgs/org1/projects/proj1/dns-records/for_a"),
		Tags: []model.Tag{
			modelTag(servicecommon.TagScopeDNSRecordFor, servicecommon.TagValueDNSRecordForHTTPRoute),
			modelTag(servicecommon.TagScopeDNSRecordOwnerNamespace, "ns"),
			modelTag(servicecommon.TagScopeDNSRecordOwnerName, "a"),
		},
	}

	tests := []struct {
		name          string
		rec           *model.DnsRecord
		deletedKey    string
		storeRecords  []*model.DnsRecord
		wantDeleteLen int
		wantUpdateLen int
		wantMarked    bool
		wantContribs  []string
	}{
		{
			name:          "primary owner, no contribs: marked for delete",
			rec:           makeRec(keyB, nil, "/orgs/org1/projects/proj1/dns-records/sole"),
			deletedKey:    keyB,
			wantDeleteLen: 1,
			wantMarked:    true,
		},
		{
			name:          "primary owner, has contribs: first contrib promoted",
			rec:           makeRec(keyB, []string{keyA}, "/orgs/org1/projects/proj1/dns-records/shared"),
			deletedKey:    keyB,
			storeRecords:  []*model.DnsRecord{storeRecA},
			wantUpdateLen: 1,
			wantContribs:  nil,
		},
		{
			name:          "contributing owner: removed from contrib list",
			rec:           makeRec(keyB, []string{keyA}, "/orgs/org1/projects/proj1/dns-records/shared"),
			deletedKey:    keyA,
			wantUpdateLen: 1,
			wantContribs:  nil,
		},
		{
			name:       "unrelated owner: no-op",
			rec:        makeRec(keyB, nil, "/orgs/org1/projects/proj1/dns-records/other"),
			deletedKey: keyA,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := BuildDNSRecordStore()
			for _, r := range tc.storeRecords {
				require.NoError(t, store.Add(r))
			}
			env := newTestDNSRecordService(t, store)

			var toDelete, toUpdate []*model.DnsRecord
			err := env.classifyOwnerRemoval(tc.rec, tc.deletedKey, &toDelete, &toUpdate)
			require.NoError(t, err)
			require.Len(t, toDelete, tc.wantDeleteLen)
			require.Len(t, toUpdate, tc.wantUpdateLen)
			if tc.wantMarked && len(toDelete) > 0 {
				require.NotNil(t, toDelete[0].MarkedForDelete)
				require.True(t, *toDelete[0].MarkedForDelete)
			}
			if len(toUpdate) > 0 {
				require.Equal(t, tc.wantContribs, parseContributingOwnersFromRecord(toUpdate[0]))
			}
		})
	}
}

func TestCompareRecords_toUpsertAndRemove(t *testing.T) {
	z := testDNSZonePathZ
	id1 := "id1"
	id2 := "id2"
	d1 := &model.DnsRecord{
		Id:           &id1,
		Path:         servicecommon.String("/orgs/o/projects/p/dns-records/" + id1),
		RecordName:   servicecommon.String("n1"),
		RecordType:   servicecommon.String(model.DnsRecord_RECORD_TYPE_A),
		ZonePath:     &z,
		RecordValues: []string{"1.1.1.1"},
	}
	e1 := &model.DnsRecord{
		Id:           &id1,
		Path:         servicecommon.String("/orgs/o/projects/p/dns-records/" + id1),
		RecordName:   servicecommon.String("n1"),
		RecordType:   servicecommon.String(model.DnsRecord_RECORD_TYPE_A),
		ZonePath:     &z,
		RecordValues: []string{"9.9.9.9"},
	}
	stale := &model.DnsRecord{
		Id:           &id2,
		Path:         servicecommon.String("/orgs/o/projects/p/dns-records/" + id2),
		RecordName:   servicecommon.String("n2"),
		RecordType:   servicecommon.String(model.DnsRecord_RECORD_TYPE_A),
		ZonePath:     &z,
		RecordValues: []string{"2.2.2.2"},
	}
	up, rm := compareRecords([]*model.DnsRecord{d1}, []*model.DnsRecord{e1, stale})
	require.Len(t, rm, 1)
	require.Equal(t, id2, *rm[0].Id)
	require.Len(t, up, 1)
	require.Equal(t, id1, *up[0].Id)
}

func TestCleanupInfraResources(t *testing.T) {
	ctx := context.Background()
	store := BuildDNSRecordStore()
	env := newTestDNSRecordService(t, store)
	owner := &ResourceRef{
		Kind:   ResourceKindGateway,
		Object: &metav1.ObjectMeta{Namespace: "ns", Name: "gw", UID: types.UID("gwuid")},
	}
	z := testDNSZonePathZ
	ep := extdns.NewEndpoint("cl.example.com", extdns.RecordTypeA, "192.0.2.1")
	ep.WithLabel(EndpointLabelParentGateway, "ns/gw")
	row := EndpointRow{Endpoint: ep, zonePath: z, nsxRecordName: "cl.example.com"}
	rec, _ := env.BuildDnsRecord(owner, row)
	require.NotNil(t, rec)
	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{row}))
	require.NotEmpty(t, store.ListDNSRecords())

	err := env.CleanupInfraResources(ctx)
	require.NoError(t, err)
	require.Empty(t, store.ListDNSRecords())
}

func TestValidateEndpointRowConflict_table(t *testing.T) {
	const fqdn = "svc.example.com"
	zonePath := testDNSZonePathT

	ownerA := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "svcA"}}
	ownerB := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "svcB"}}
	ownerSvc := &ResourceRef{Kind: ResourceKindService, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "svcC"}}
	epA := extdns.NewEndpoint(fqdn, extdns.RecordTypeA, "10.0.0.1")

	makeStoreRec := func(owner *ResourceRef, path string, values []string) *model.DnsRecord {
		createdFor := resourceKindToCreatedFor(owner.Kind)
		return &model.DnsRecord{
			Path:         servicecommon.String(path),
			ZonePath:     servicecommon.String(zonePath),
			RecordType:   servicecommon.String(model.DnsRecord_RECORD_TYPE_A),
			RecordName:   servicecommon.String("svc"),
			Fqdn:         servicecommon.String(fqdn),
			RecordValues: values,
			Tags: []model.Tag{
				modelTag(servicecommon.TagScopeDNSRecordFor, createdFor),
				modelTag(servicecommon.TagScopeDNSRecordOwnerNamespace, owner.GetNamespace()),
				modelTag(servicecommon.TagScopeDNSRecordOwnerName, owner.GetName()),
			},
		}
	}

	tests := []struct {
		name       string
		storeRecs  []*model.DnsRecord
		owner      *ResourceRef
		ep         *extdns.Endpoint
		wantErr    bool
		errSub     string
		wantShared bool
	}{
		{
			name:  "no existing record: new row returned",
			owner: ownerA,
		},
		{
			name:      "own record in store: returns row directly",
			storeRecs: []*model.DnsRecord{makeStoreRec(ownerA, "/orgs/org1/projects/proj1/dns-records/r-svcA", []string{"10.0.0.1"})},
			owner:     ownerA,
		},
		{
			name:       "adoption: target values from different owner without gateway conflict",
			storeRecs:  []*model.DnsRecord{makeStoreRec(ownerB, "/orgs/org1/projects/proj1/dns-records/r-svcB", []string{"10.0.0.99"})},
			owner:      ownerA,
			wantShared: true,
		},
		{
			name:       "adoption: same values from different owner",
			storeRecs:  []*model.DnsRecord{makeStoreRec(ownerB, "/orgs/org1/projects/proj1/dns-records/r-svcB", []string{"10.0.0.1"})},
			owner:      ownerA,
			wantShared: true,
		},
		{
			name:      "adoption fails: non-route kind",
			storeRecs: []*model.DnsRecord{makeStoreRec(ownerSvc, "/orgs/org1/projects/proj1/dns-records/r-svcC", []string{"10.0.0.1"})},
			owner:     ownerA,
			wantErr:   true,
			errSub:    "contributor mechanism is only supported for route resources",
		},
		{
			name: "adoption fails: parent gateway conflict",
			storeRecs: []*model.DnsRecord{func() *model.DnsRecord {
				rec := makeStoreRec(ownerB, "/orgs/org1/projects/proj1/dns-records/r-svcB", []string{"10.0.0.1"})
				rec.Tags = append(rec.Tags, modelTag(servicecommon.TagScopeDNSRecordGatewayIndexList, "ns/gw1"))
				return rec
			}()},
			owner: ownerA,
			ep: func() *extdns.Endpoint {
				ep := extdns.NewEndpoint(fqdn, extdns.RecordTypeA, "10.0.0.1")
				ep.WithLabel(EndpointLabelParentGateway, "ns/gw2")
				return ep
			}(),
			wantErr: true,
			errSub:  "parent gateway ns/gw2 conflicts with existing record parent gateway ns/gw1",
		},
		{
			name: "adoption fails: same values but incomplete owner metadata",
			storeRecs: []*model.DnsRecord{{
				Path:         servicecommon.String("/orgs/org1/projects/proj1/dns-records/r-noowner"),
				ZonePath:     servicecommon.String(zonePath),
				RecordType:   servicecommon.String(model.DnsRecord_RECORD_TYPE_A),
				RecordName:   servicecommon.String("svc"),
				Fqdn:         servicecommon.String(fqdn),
				RecordValues: []string{"10.0.0.1"},
				Tags:         []model.Tag{},
			}},
			owner:   ownerA,
			wantErr: true,
			errSub:  "incomplete owner metadata",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestDNSRecordService(t, BuildDNSRecordStore())
			for _, r := range tc.storeRecs {
				require.NoError(t, env.DNSRecordStore.Add(r))
			}
			targetEP := epA
			if tc.ep != nil {
				targetEP = tc.ep
			}
			row, err := env.validateEndpointRowConflict(zonePath, targetEP, "svc", tc.owner)
			if tc.wantErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.errSub)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, row)
			if tc.wantShared {
				require.NotNil(t, row.effectiveOwner, "adoption: effectiveOwner should be set")
				require.NotEmpty(t, row.contributingOwnerKeys)
			}
		})
	}
}

func TestValidateEndpointRowConflict_PrimaryTargetChange(t *testing.T) {
	const fqdn = "svc.example.com"
	zonePath := testDNSZonePathT

	ownerA := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "svcA"}}
	createdForA := resourceKindToCreatedFor(ownerA.Kind)

	recWithContribs := &model.DnsRecord{
		Path:         servicecommon.String("/orgs/org1/projects/proj1/dns-records/r-svcA"),
		ZonePath:     servicecommon.String(zonePath),
		RecordType:   servicecommon.String(model.DnsRecord_RECORD_TYPE_A),
		RecordName:   servicecommon.String("svc"),
		Fqdn:         servicecommon.String(fqdn),
		RecordValues: []string{"10.0.0.1"},
		Tags: []model.Tag{
			modelTag(servicecommon.TagScopeDNSRecordFor, createdForA),
			modelTag(servicecommon.TagScopeDNSRecordOwnerNamespace, ownerA.GetNamespace()),
			modelTag(servicecommon.TagScopeDNSRecordOwnerName, ownerA.GetName()),
			modelTag(servicecommon.TagScopeDNSRecordGatewayIndexList, "ns/gw1"),
			modelTag(servicecommon.TagScopeDNSRecordContributingOwners, "httproute/ns/svcB"),
		},
	}

	t.Run("same targets preserves contributing owners", func(t *testing.T) {
		env := newTestDNSRecordService(t, BuildDNSRecordStore())
		require.NoError(t, env.DNSRecordStore.Add(recWithContribs))

		epSame := extdns.NewEndpoint(fqdn, extdns.RecordTypeA, "10.0.0.1")
		epSame.WithLabel(EndpointLabelParentGateway, "ns/gw1")
		row, err := env.validateEndpointRowConflict(zonePath, epSame, "svc", ownerA)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Equal(t, []string{"httproute/ns/svcB"}, row.contributingOwnerKeys)
	})

	t.Run("changed targets on same parent gateway (gateway IP updated)", func(t *testing.T) {
		env := newTestDNSRecordService(t, BuildDNSRecordStore())
		require.NoError(t, env.DNSRecordStore.Add(recWithContribs))

		epChanged := extdns.NewEndpoint(fqdn, extdns.RecordTypeA, "10.0.0.2")
		epChanged.WithLabel(EndpointLabelParentGateway, "ns/gw1")
		row, err := env.validateEndpointRowConflict(zonePath, epChanged, "svc", ownerA)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Equal(t, []string{"httproute/ns/svcB"}, row.contributingOwnerKeys)
	})

	t.Run("changed targets on different parent gateway returns error", func(t *testing.T) {
		env := newTestDNSRecordService(t, BuildDNSRecordStore())
		require.NoError(t, env.DNSRecordStore.Add(recWithContribs))

		epChanged := extdns.NewEndpoint(fqdn, extdns.RecordTypeA, "10.0.0.2")
		epChanged.WithLabel(EndpointLabelParentGateway, "ns/gw2")
		row, err := env.validateEndpointRowConflict(zonePath, epChanged, "svc", ownerA)
		require.Error(t, err)
		require.Nil(t, row)
		require.Contains(t, err.Error(), "is taken by other resources")
		require.Contains(t, err.Error(), "parent gateway changed from ns/gw1 to ns/gw2")
	})

	t.Run("same targets on different parent gateway returns error", func(t *testing.T) {
		env := newTestDNSRecordService(t, BuildDNSRecordStore())
		require.NoError(t, env.DNSRecordStore.Add(recWithContribs))

		epSameIPDifferentGW := extdns.NewEndpoint(fqdn, extdns.RecordTypeA, "10.0.0.1")
		epSameIPDifferentGW.WithLabel(EndpointLabelParentGateway, "ns/gw2")
		row, err := env.validateEndpointRowConflict(zonePath, epSameIPDifferentGW, "svc", ownerA)
		require.Error(t, err)
		require.Nil(t, row)
		require.Contains(t, err.Error(), "is taken by other resources")
		require.Contains(t, err.Error(), "parent gateway changed from ns/gw1 to ns/gw2")
	})

	t.Run("single owner without contributors changing parent gateway is allowed", func(t *testing.T) {
		env := newTestDNSRecordService(t, BuildDNSRecordStore())
		recSingleOwner := &model.DnsRecord{
			Path:         servicecommon.String("/orgs/org1/projects/proj1/dns-records/r-svcA"),
			ZonePath:     servicecommon.String(zonePath),
			RecordType:   servicecommon.String(model.DnsRecord_RECORD_TYPE_A),
			RecordName:   servicecommon.String("svc"),
			Fqdn:         servicecommon.String(fqdn),
			RecordValues: []string{"10.0.0.1"},
			Tags: []model.Tag{
				modelTag(servicecommon.TagScopeDNSRecordFor, createdForA),
				modelTag(servicecommon.TagScopeDNSRecordOwnerNamespace, ownerA.GetNamespace()),
				modelTag(servicecommon.TagScopeDNSRecordOwnerName, ownerA.GetName()),
				modelTag(servicecommon.TagScopeDNSRecordGatewayIndexList, "ns/gw1"),
			},
		}
		require.NoError(t, env.DNSRecordStore.Add(recSingleOwner))

		epNewGW := extdns.NewEndpoint(fqdn, extdns.RecordTypeA, "10.0.0.2")
		epNewGW.WithLabel(EndpointLabelParentGateway, "ns/gw2")
		row, err := env.validateEndpointRowConflict(zonePath, epNewGW, "svc", ownerA)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Empty(t, row.contributingOwnerKeys)
	})

	t.Run("changed targets for single owner without contributors", func(t *testing.T) {
		env := newTestDNSRecordService(t, BuildDNSRecordStore())
		recSingleOwner := &model.DnsRecord{
			Path:         servicecommon.String("/orgs/org1/projects/proj1/dns-records/r-svcA"),
			ZonePath:     servicecommon.String(zonePath),
			RecordType:   servicecommon.String(model.DnsRecord_RECORD_TYPE_A),
			RecordName:   servicecommon.String("svc"),
			Fqdn:         servicecommon.String(fqdn),
			RecordValues: []string{"10.0.0.1"},
			Tags: []model.Tag{
				modelTag(servicecommon.TagScopeDNSRecordFor, createdForA),
				modelTag(servicecommon.TagScopeDNSRecordOwnerNamespace, ownerA.GetNamespace()),
				modelTag(servicecommon.TagScopeDNSRecordOwnerName, ownerA.GetName()),
			},
		}
		require.NoError(t, env.DNSRecordStore.Add(recSingleOwner))

		epNewTarget := extdns.NewEndpoint(fqdn, extdns.RecordTypeA, "10.0.0.99")
		row, err := env.validateEndpointRowConflict(zonePath, epNewTarget, "svc", ownerA)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.Empty(t, row.contributingOwnerKeys)
	})
}

func TestCreateOrUpdateRecords_errorPaths_table(t *testing.T) {
	ctx := context.Background()

	t.Run("applyDNSUpsertRows error propagates", func(t *testing.T) {
		env := newTestDNSRecordService(t, BuildDNSRecordStore())
		// nil Owner with non-empty Rows triggers an error from applyDNSUpsertRows.
		batch := &AggregatedDNSEndpoints{
			Rows: []EndpointRow{{Endpoint: extdns.NewEndpoint("x.example.com", extdns.RecordTypeA, "1.1.1.1")}},
		}
		_, err := env.CreateOrUpdateRecords(ctx, batch)
		require.Error(t, err)
	})

	t.Run("no rows and no existing records: no-op returns false", func(t *testing.T) {
		env := newTestDNSRecordService(t, BuildDNSRecordStore())
		owner := &ResourceRef{Kind: ResourceKindService, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "svc"}}
		mut, err := env.CreateOrUpdateRecords(ctx, NewOwnerScopedAggregatedRouteDNS(owner, nil))
		require.NoError(t, err)
		require.False(t, mut)
	})

	t.Run("gateway tags exceed maximum tag capacity", func(t *testing.T) {
		env := newTestDNSRecordService(t, BuildDNSRecordStore())
		owner := &ResourceRef{Kind: ResourceKindGateway, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "gw"}}

		// Generate a huge gateway keys list that will cause truncation
		var gwKeys []string
		for i := 0; i < 50; i++ {
			gwKeys = append(gwKeys, fmt.Sprintf("gateway/namespace-%d/name-%d", i, i))
		}
		hugeGwKeysStr := strings.Join(gwKeys, ",")

		ep := extdns.NewEndpoint("x.example.com", extdns.RecordTypeA, "1.1.1.1")
		ep.Labels = map[string]string{
			EndpointLabelParentGateway: hugeGwKeysStr,
		}

		batch := &AggregatedDNSEndpoints{
			Owner: owner,
			Rows: []EndpointRow{{
				Endpoint: ep,
				zonePath: "zone",
			}},
		}

		_, err := env.CreateOrUpdateRecords(ctx, batch)
		require.Error(t, err)
		require.Contains(t, err.Error(), "gateway index list exceeds maximum tag capacity")
	})
}

func TestDeleteRecordByOwnerNN_unknownKind_noOp(t *testing.T) {
	ctx := context.Background()
	env := newTestDNSRecordService(t, BuildDNSRecordStore())
	mut, err := env.DeleteRecordByOwnerNN(ctx, "UnknownKind", "ns", "name")
	require.NoError(t, err)
	require.False(t, mut)
}

func TestDeleteRecordByOwnerNN_noRecords_noOp(t *testing.T) {
	ctx := context.Background()
	env := newTestDNSRecordService(t, BuildDNSRecordStore())
	mut, err := env.DeleteRecordByOwnerNN(ctx, ResourceKindService, "ns", "svc")
	require.NoError(t, err)
	require.False(t, mut)
}

func TestApplyDNSUpsertRows_unsupportedOwnerKind(t *testing.T) {
	env := newTestDNSRecordService(t, BuildDNSRecordStore())
	owner := &ResourceRef{Kind: "UnknownKind", Object: &metav1.ObjectMeta{Namespace: "ns", Name: "obj"}}
	ep := extdns.NewEndpoint("a.example.com", extdns.RecordTypeA, "1.1.1.1")
	batch := NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{
		{Endpoint: ep, zonePath: testDNSZonePathT, nsxRecordName: "a"},
	})
	// An unknown owner kind must fail validation without producing DNS operations.
	_, _, err := env.applyDNSUpsertRows(batch)
	require.ErrorContains(t, err, "unsupported resource kind")
}

func TestSyncDNSZonesByVpcNetworkConfig_table(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(func() { ctrl.Finish() })
	zc := dnszonemocks.NewMockZonesClient(ctrl)

	builder, err := servicecommon.PolicyPathDnsRecord.NewPolicyTreeBuilder()
	require.NoError(t, err)
	cfg := &config.NSXOperatorConfig{CoeConfig: &config.CoeConfig{Cluster: "unit-test"}}
	svc := &DNSRecordService{
		Service: servicecommon.Service{
			Client:    fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).Build(),
			NSXConfig: cfg,
			NSXClient: &nsx.Client{
				NsxConfig:     cfg,
				DnsZoneClient: zc,
			},
		},
		DNSZoneMap:       newDNSZoneCache(),
		DnsRecordBuilder: builder,
	}

	// No error returns when VPCNetworkConfiguration does not set DNS zones.
	m, err := svc.SyncDNSZonesByVpcNetworkConfig(&v1alpha1.VPCNetworkConfiguration{})
	require.NoError(t, err)
	require.Nil(t, m)

	domain := "fetched.example"
	zp := testDNSZonePathZ
	zc.EXPECT().Get("org1", "proj1", "ds1", "zone-z").Return(model.DnsZone{
		DnsDomainName: &domain,
	}, nil).Times(1)

	vpc := &v1alpha1.VPCNetworkConfiguration{
		Spec: v1alpha1.VPCNetworkConfigurationSpec{
			DNSZones: []string{zp},
		},
	}
	m, err = svc.SyncDNSZonesByVpcNetworkConfig(vpc)
	require.NoError(t, err)
	require.Equal(t, map[string]string{zp: domain}, m)
	got, ok := svc.DNSZoneMap.get(zp)
	require.True(t, ok)
	require.Equal(t, domain, got)

	// No NSX call for the second sync
	m, err = svc.SyncDNSZonesByVpcNetworkConfig(vpc)
	require.NoError(t, err)
	require.Equal(t, map[string]string{zp: domain}, m)
	updatedDomain := "updated.example"
	zc.EXPECT().Get("org1", "proj1", "ds1", "zone-z").Return(model.DnsZone{DnsDomainName: &updatedDomain}, nil)
	refreshed, err := svc.RefreshDNSZone(zp, false)
	require.NoError(t, err)
	require.Equal(t, updatedDomain, refreshed)
	got, ok = svc.DNSZoneMap.get(zp)
	require.True(t, ok)
	require.Equal(t, updatedDomain, got)

}

func TestRouteRecordWithGatewayAndContributions(t *testing.T) {
	store := BuildDNSRecordStore()
	env := newTestDNSRecordService(t, store)
	ctx := context.Background()
	owner1 := &ResourceRef{
		Kind:   ResourceKindGRPCRoute,
		Object: &metav1.ObjectMeta{Namespace: "app", Name: "route1", UID: types.UID("r1")},
	}
	owner2 := &ResourceRef{
		Kind:   ResourceKindHTTPRoute,
		Object: &metav1.ObjectMeta{Namespace: "app", Name: "route2", UID: types.UID("r2")},
	}
	z := testDNSZonePathZ
	ep1 := extdns.NewEndpoint("rec1.example.com", extdns.RecordTypeA, "10.0.0.1,10.0.0.2")
	ep1.WithLabel(EndpointLabelParentGateway, "app/gw1,app/gw2")
	row := EndpointRow{Endpoint: ep1, zonePath: z, nsxRecordName: "rec1"}
	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner1, []EndpointRow{row}))
	require.Len(t, store.GetByOwnerResourceNamespacedName(ResourceKindGRPCRoute, "app", "route1"), 1)

	ep2 := extdns.NewEndpoint("rec2.example.com", extdns.RecordTypeA, "10.0.0.2")
	ep1.WithLabel(EndpointLabelParentGateway, "app/gw2")
	row2 := EndpointRow{Endpoint: ep2, zonePath: z, nsxRecordName: "rec2"}
	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner2, []EndpointRow{row2}))
	require.Len(t, store.GetByOwnerResourceNamespacedName(ResourceKindHTTPRoute, "app", "route2"), 1)

	require.Len(t, store.List(), 2)
	referredGateways := env.ListReferredGatewayNN()
	require.Equal(t, referredGateways.Len(), 2)
	require.True(t, referredGateways.HasAll(types.NamespacedName{Namespace: "app", Name: "gw1"}, types.NamespacedName{Namespace: "app", Name: "gw2"}))

	// Test owner3 contributes to rec2.example.com
	owner3 := &ResourceRef{
		Kind:   ResourceKindGRPCRoute,
		Object: &metav1.ObjectMeta{Namespace: "app", Name: "route3", UID: types.UID("r3")},
	}
	owner3NNKey := ownerNNIndexKeyForResourceRef(owner3)
	row3 := EndpointRow{Endpoint: ep2, zonePath: z, nsxRecordName: "rec2", effectiveOwner: owner2, contributingOwnerKeys: []string{owner3NNKey}}
	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner3, []EndpointRow{row3}))
	recByOwner2 := store.GetByOwnerResourceNamespacedName(ResourceKindHTTPRoute, "app", "route2")
	require.Len(t, recByOwner2, 1)
	require.Empty(t, store.GetByOwnerResourceNamespacedName(ResourceKindGRPCRoute, "app", "route3"))
	_, recByOwner3 := env.collectRecordsByOwner(ResourceKindGRPCRoute, "app", "route3")
	require.Len(t, recByOwner3, 1)
	require.Equal(t, recByOwner2[0], recByOwner3[0])

	requireNoErrDeleteDNS(ctx, t, env, ResourceKindHTTPRoute, "app", "route2")
	recByOwner2 = store.GetByOwnerResourceNamespacedName(ResourceKindHTTPRoute, "app", "route2")
	require.Empty(t, recByOwner2)
	recByOwner3 = store.GetByOwnerResourceNamespacedName(ResourceKindGRPCRoute, "app", "route3")
	require.Len(t, recByOwner3, 1)
	require.Empty(t, store.ListRecordsReferencingContributingOwner(owner3NNKey))
}

func TestRouteRecordWithContributingOwnersOverflow(t *testing.T) {
	store := BuildDNSRecordStore()
	env := newTestDNSRecordService(t, store)
	ctx := context.Background()
	z := testDNSZonePathZ
	ep := extdns.NewEndpoint("shared.example.com", extdns.RecordTypeA, "10.0.0.10")

	// 1. Create primary owner
	primaryOwner := &ResourceRef{
		Kind:   ResourceKindHTTPRoute,
		Object: &metav1.ObjectMeta{Namespace: "app", Name: "route-primary", UID: types.UID("r-primary")},
	}
	rowPrimary := EndpointRow{Endpoint: ep, zonePath: z, nsxRecordName: "shared"}
	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(primaryOwner, []EndpointRow{rowPrimary}))

	recs := store.GetByOwnerResourceNamespacedName(ResourceKindHTTPRoute, "app", "route-primary")
	require.Len(t, recs, 1)

	// 2. Create many contributing owners to exceed 255 chars
	var contribOwners []*ResourceRef
	for i := 0; i < 15; i++ {
		owner := &ResourceRef{
			Kind:   ResourceKindHTTPRoute,
			Object: &metav1.ObjectMeta{Namespace: "app", Name: fmt.Sprintf("route-contrib-%d", i), UID: types.UID(fmt.Sprintf("r-contrib-%d", i))},
		}
		contribOwners = append(contribOwners, owner)
	}

	// Apply each contributing owner
	for _, owner := range contribOwners {
		// simulate the conflict validation that populates effectiveOwner and contributingOwnerKeys
		row, err := env.validateEndpointRowConflict(z, ep, "shared", owner)
		require.NoError(t, err)
		requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{*row}))
	}

	// 3. Verify that the DNS record in the store has both tags
	recs = store.GetByOwnerResourceNamespacedName(ResourceKindHTTPRoute, "app", "route-primary")
	require.Len(t, recs, 1)
	rec := recs[0]

	hasPlain := false
	hasOverflow := false
	for _, tag := range rec.Tags {
		if tag.Scope != nil && *tag.Scope == servicecommon.TagScopeDNSRecordContributingOwners {
			hasPlain = true
			require.LessOrEqual(t, len(*tag.Tag), 255)
		}
		if tag.Scope != nil && *tag.Scope == servicecommon.TagScopeDNSRecordAdditionalContributingOwners {
			hasOverflow = true
			require.LessOrEqual(t, len(*tag.Tag), 255)
		}
	}
	require.True(t, hasPlain)
	require.True(t, hasOverflow)

	// 4. Verify that parseContributingOwnersFromRecord returns all the contributing owners
	parsedKeys := parseContributingOwnersFromRecord(rec)
	require.Len(t, parsedKeys, 15)

	// 5. Delete the primary owner
	requireNoErrDeleteDNS(ctx, t, env, ResourceKindHTTPRoute, "app", "route-primary")

	// 6. Verify that one of the contributing owners is promoted
	recs = store.GetByOwnerResourceNamespacedName(ResourceKindHTTPRoute, "app", "route-primary")
	require.Empty(t, recs)

	// The first contributing owner should be promoted
	promotedOwner := contribOwners[0]
	recs = store.GetByOwnerResourceNamespacedName(ResourceKindHTTPRoute, "app", promotedOwner.GetName())
	require.Len(t, recs, 1)

	// The remaining contributing owners should still be there
	parsedKeysAfterPromotion := parseContributingOwnersFromRecord(recs[0])
	require.Len(t, parsedKeysAfterPromotion, 14)
}

func TestSyncDnsRecordsInNSX(t *testing.T) {
	env := newTestDNSRecordService(t, BuildDNSRecordStore())

	p := "/orgs/org1/projects/proj1/dns-records/rec1"
	rec1 := &model.DnsRecord{Path: &p, Id: servicecommon.String("rec1")}

	// empty batch
	out, err := env.syncDnsRecordsInNSX(context.TODO(), nil, nil)
	require.NoError(t, err)
	require.Nil(t, out)

	// only removes
	out, err = env.syncDnsRecordsInNSX(context.TODO(), nil, []*model.DnsRecord{rec1})
	require.NoError(t, err)
	require.Len(t, out, 1)
	require.True(t, *out[0].MarkedForDelete)

	// upserts
	rec2 := &model.DnsRecord{Path: servicecommon.String("/orgs/org1/projects/proj1/dns-records/rec2"), Id: servicecommon.String("rec2")}
	out, err = env.syncDnsRecordsInNSX(context.TODO(), []*model.DnsRecord{rec2}, nil)
	t.Logf("err: %v, out: %v", err, out)

	// parse err
	rec3 := &model.DnsRecord{Path: servicecommon.String("invalid-path"), Id: servicecommon.String("rec3")}
	out, err = env.syncDnsRecordsInNSX(context.TODO(), []*model.DnsRecord{rec3}, nil)
	t.Logf("err: %v, out: %v", err, out)
}

func TestRefreshDNSZone_RecordLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cache     bool
		records   int
		remove    int
		cleanup   bool
		marked    bool
		queryErr  bool
		wantQuery bool
	}{
		{name: "populated zone uses cache", cache: true, records: 1},
		{name: "empty zone refreshes stale cache", cache: true, wantQuery: true},
		{name: "restart with empty store", wantQuery: true},
		{name: "restart warmup failed with populated store", records: 1, wantQuery: true},
		{name: "GC removes one of two records", cache: true, records: 2, remove: 1},
		{name: "GC removes last record", cache: true, records: 1, remove: 1, wantQuery: true},
		{name: "cleanup removes last record", cache: true, records: 1, remove: 1, cleanup: true, wantQuery: true},
		{name: "marked record does not pin cache", cache: true, records: 1, marked: true, wantQuery: true},
		{name: "failed refresh preserves cache", cache: true, wantQuery: true, queryErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			zc := dnszonemocks.NewMockZonesClient(ctrl)
			svc := &DNSRecordService{
				Service:        servicecommon.Service{NSXClient: &nsx.Client{DnsZoneClient: zc}},
				DNSRecordStore: BuildDNSRecordStore(), DNSZoneMap: newDNSZoneCache(),
			}
			if tc.cache {
				svc.DNSZoneMap.set(testDNSZonePathZ, "old.example")
			}
			var records []*model.DnsRecord
			for i := 0; i < tc.records; i++ {
				rec := &model.DnsRecord{Path: servicecommon.String(fmt.Sprintf("/orgs/org1/projects/proj1/dns-records/rec-%d", i)), ZonePath: servicecommon.String(testDNSZonePathZ)}
				if tc.marked {
					rec.MarkedForDelete = servicecommon.Bool(true)
				}
				// Add directly also exercises marked records which Apply would remove.
				require.NoError(t, svc.DNSRecordStore.Add(rec))
				records = append(records, rec)
			}
			for _, rec := range records[:tc.remove] {
				if tc.cleanup {
					svc.DNSRecordStore.DeleteMultipleObjects([]*model.DnsRecord{rec})
				} else {
					deleted := *rec
					deleted.MarkedForDelete = servicecommon.Bool(true)
					require.NoError(t, svc.DNSRecordStore.Apply([]*model.DnsRecord{&deleted}))
				}
			}
			want := "old.example"
			if tc.wantQuery {
				want = "new.example"
				if tc.queryErr {
					zc.EXPECT().Get("org1", "proj1", "ds1", "zone-z").Return(model.DnsZone{}, errors.New("NSX unavailable"))
				} else {
					zc.EXPECT().Get("org1", "proj1", "ds1", "zone-z").Return(model.DnsZone{DnsDomainName: &want}, nil)
				}
			}
			domain, err := svc.RefreshDNSZone(testDNSZonePathZ, false)
			if tc.queryErr {
				require.Error(t, err)
				require.Equal(t, "old.example", domain)
				cached, ok := svc.DNSZoneMap.get(testDNSZonePathZ)
				require.True(t, ok)
				require.Equal(t, "old.example", cached)
				return
			}
			require.NoError(t, err)
			require.Equal(t, want, domain)
			cached, ok := svc.DNSZoneMap.get(testDNSZonePathZ)
			require.True(t, ok)
			require.Equal(t, want, cached)
		})
	}
}

func TestDeleteContributionsOnly(t *testing.T) {
	ctx := context.Background()
	store := BuildDNSRecordStore()
	env := newTestDNSRecordService(t, store)
	primary := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "primary"}}
	contributor := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "contributor"}}
	row := *NewEndpointRow(extdns.NewEndpoint("shared.example.com", "A", "192.0.2.1"), testDNSZonePathOld, "shared")
	row.contributingOwnerKeys = []string{ownerNNIndexKeyForResourceRef(contributor)}
	rec, err := env.BuildDnsRecord(primary, row)
	require.NoError(t, err)
	require.NoError(t, store.Apply([]*model.DnsRecord{rec}))
	ownedRow := *NewEndpointRow(extdns.NewEndpoint("owned.example.com", "A", "192.0.2.2"), testDNSZonePathOld, "owned")
	owned, err := env.BuildDnsRecord(contributor, ownedRow)
	require.NoError(t, err)
	require.NoError(t, store.Apply([]*model.DnsRecord{owned}))
	require.True(t, env.ListRecordContributors()[ResourceKindHTTPRoute].Has(types.NamespacedName{Namespace: "ns", Name: "contributor"}))
	updated, changed, err := recordAfterContributingRemoval(rec, ownerNNIndexKeyForResourceRef(contributor))
	require.NoError(t, err)
	require.True(t, changed)
	env.bodies[*rec.Id] = updated
	changed, err = env.DeleteContributionsByOwnerNN(ctx, ResourceKindHTTPRoute, "ns", "contributor")
	require.NoError(t, err)
	require.True(t, changed)
	got := store.GetByKey(recordStoreKey(row.zonePath, row.nsxRecordName, extdns.RecordTypeA))
	require.NotNil(t, got)
	require.Equal(t, ownerNNIndexKeyForResourceRef(primary), getDNSRecordOwnerNamespacedName(got))
	require.Empty(t, parseContributingOwnersFromRecord(got))
	require.Empty(t, env.ListRecordContributors())
	require.NotNil(t, store.GetByKey(recordStoreKey(ownedRow.zonePath, ownedRow.nsxRecordName, extdns.RecordTypeA)))

	// A subsequent reconcile by a recreated contributor restores the shared ownership.
	env.bodies[*rec.Id] = rec
	reconciledRow := *NewEndpointRow(extdns.NewEndpoint("shared.example.com", "A", "192.0.2.1"), testDNSZonePathOld, "shared")
	changed, err = env.CreateOrUpdateRecords(ctx, NewOwnerScopedAggregatedRouteDNS(contributor, []EndpointRow{reconciledRow}))
	require.NoError(t, err)
	require.True(t, changed)
	got = store.GetByKey(recordStoreKey(row.zonePath, row.nsxRecordName, extdns.RecordTypeA))
	require.Equal(t, ownerNNIndexKeyForResourceRef(primary), getDNSRecordOwnerNamespacedName(got))
	require.Equal(t, []string{ownerNNIndexKeyForResourceRef(contributor)}, parseContributingOwnersFromRecord(got))
}

func TestCreateOrUpdateRecords_ConflictDoesNotBlockCleanup(t *testing.T) {
	ctx := context.Background()
	store := BuildDNSRecordStore()
	env := newTestDNSRecordService(t, store)
	owner := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "route"}}
	other := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "other"}}
	row := func(name, zone, gateway string) EndpointRow {
		ep := extdns.NewEndpoint(name+".example.com", extdns.RecordTypeA, "192.0.2.1")
		ep.WithLabel(EndpointLabelParentGateway, gateway)
		return *NewEndpointRow(ep, zone, name)
	}
	old := row("old", testDNSZonePathOld, "ns/gw")
	keep := row("keep", testDNSZonePathKeep, "ns/gw")
	sharedPrimary := row("shared-primary", testDNSZonePathOld, "ns/gw")
	sharedPrimary.contributingOwnerKeys = []string{ownerNNIndexKeyForResourceRef(other)}
	sharedContributor := row("shared-contributor", testDNSZonePathOld, "ns/gw")
	sharedContributor.contributingOwnerKeys = []string{ownerNNIndexKeyForResourceRef(owner)}
	taken := row("taken", testDNSZonePathKeep, "ns/other-gw")
	unrelated := row("unrelated", testDNSZonePathOld, "ns/other-gw")
	// Seed primary and contributing ownership without requiring an adoption reconcile.
	for _, fixture := range []struct {
		owner *ResourceRef
		rows  []EndpointRow
	}{{owner, []EndpointRow{old, keep, sharedPrimary}}, {other, []EndpointRow{sharedContributor, taken, unrelated}}} {
		for _, r := range fixture.rows {
			rec, err := env.BuildDnsRecord(fixture.owner, r)
			require.NoError(t, err)
			require.NoError(t, store.Apply([]*model.DnsRecord{rec}))
		}
	}
	// Register the owner promotion / contributor removal bodies returned by NSX.
	var updates, deletes []*model.DnsRecord
	for _, r := range []EndpointRow{sharedPrimary, sharedContributor} {
		rec := store.GetByKey(recordStoreKey(r.zonePath, r.nsxRecordName, extdns.RecordTypeA))
		require.NoError(t, env.classifyOwnerRemoval(rec, ownerNNIndexKeyForResourceRef(owner), &deletes, &updates))
	}
	for _, rec := range updates {
		env.bodies[*rec.Id] = rec
	}
	conflict := row("taken", testDNSZonePathKeep, "ns/gw")
	batch := NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{keep, conflict})
	for i := 0; i < 2; i++ {
		changed, err := env.CreateOrUpdateRecords(ctx, batch)
		require.Equal(t, i == 0, changed, "only the first attempt should mutate the stale records")
		require.Error(t, err, "the conflicting record must still be rejected")
		require.Nil(t, store.GetByKey(recordStoreKey(old.zonePath, old.nsxRecordName, extdns.RecordTypeA)))
		for _, r := range []EndpointRow{keep, taken, unrelated, sharedPrimary, sharedContributor} {
			rec := store.GetByKey(recordStoreKey(r.zonePath, r.nsxRecordName, extdns.RecordTypeA))
			require.NotNil(t, rec, r.DNSName)
			if r.zonePath == testDNSZonePathOld {
				require.Equal(t, ownerNNIndexKeyForResourceRef(other), getDNSRecordOwnerNamespacedName(rec))
				require.Empty(t, parseContributingOwnersFromRecord(rec))
			}
		}
	}
}

func TestCreateOrUpdateRecords_RevokedRecordAfterHostnameRemoved(t *testing.T) {
	ctx := context.Background()
	store := BuildDNSRecordStore()
	env := newTestDNSRecordService(t, store)
	owner := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "route"}}
	other := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "other"}}
	old := *NewEndpointRow(extdns.NewEndpoint("old.revoked.test", "A", "192.0.2.1").WithLabel(EndpointLabelParentGateway, "ns/gw"), testDNSZonePathOld, "old")
	taken := *NewEndpointRow(extdns.NewEndpoint("taken.example.com", "A", "192.0.2.2").WithLabel(EndpointLabelParentGateway, "ns/other-gw"), testDNSZonePathKeep, "taken")
	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{old}))
	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(other, []EndpointRow{taken}))
	nc := testVPCNetworkConfiguration()
	nc.Spec.DNSZones = []string{testDNSZonePathKeep}
	vpc := &pkgmock.MockVPCServiceProvider{}
	vpc.On("GetVPCNetworkConfigByNamespace", "ns").Return(nc, nil)
	env.VPCService = vpc
	env.DNSZoneMap = NewDNSZoneCacheFromMap(map[string]string{testDNSZonePathKeep: "example.com"})
	requested := extdns.NewEndpoint("taken.example.com", "A", "192.0.2.1").WithLabel(EndpointLabelParentGateway, "ns/gw")
	for i := 0; i < 2; i++ {
		rows, _, validationErr := env.ValidateEndpointsByZone("ns", owner, []*extdns.Endpoint{requested})
		require.NoError(t, validationErr, "the revoked hostname has been removed from the Route spec")
		require.Len(t, rows, 1)
		_, err := env.CreateOrUpdateRecords(ctx, NewOwnerScopedAggregatedRouteDNS(owner, rows))
		require.Error(t, err)
	}
	t.Logf("revoked record retained=%v", store.GetByKey(recordStoreKey(testDNSZonePathOld, "old", "A")) != nil)
	require.Nil(t, store.GetByKey(recordStoreKey(testDNSZonePathOld, "old", "A")), "revoked record must not survive a conflict in allowed zone")
}

func TestCreateOrUpdateRecords_DesiredErrorsPreserveRecordsAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		buildError bool
		patchError bool
	}{
		{name: "owner Gateway conflict"},
		{name: "record build failure", buildError: true},
		{name: "cleanup failure retains both errors", patchError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := BuildDNSRecordStore()
			env := newTestDNSRecordService(t, store)
			owner := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "route"}}
			other := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Namespace: "ns", Name: "other"}}
			row := func(name, gateway, ip string) EndpointRow {
				ep := extdns.NewEndpoint(name+".example.com", extdns.RecordTypeA, ip).WithLabel(EndpointLabelParentGateway, gateway)
				return *NewEndpointRow(ep, testDNSZonePathKeep, name)
			}
			old := row("old", "ns/gw", "192.0.2.1")
			keep := row("keep", "ns/gw", "192.0.2.1")
			if !tc.buildError {
				keep.contributingOwnerKeys = []string{ownerNNIndexKeyForResourceRef(other)}
			}
			after := row("after", "ns/gw", "192.0.2.1")
			for _, r := range []EndpointRow{old, keep, after} {
				rec, err := env.BuildDnsRecord(owner, r)
				require.NoError(t, err)
				require.NoError(t, store.Apply([]*model.DnsRecord{rec}))
			}
			beforeKeep := store.GetByKey(recordStoreKey(keep.zonePath, "keep", extdns.RecordTypeA))
			beforeAfter := store.GetByKey(recordStoreKey(after.zonePath, "after", extdns.RecordTypeA))
			gateway := "ns/new-gateway"
			if tc.buildError {
				var gateways []string
				for i := 0; i < 50; i++ {
					gateways = append(gateways, fmt.Sprintf("namespace-%d/gateway-%d", i, i))
				}
				gateway = strings.Join(gateways, ",")
			}
			patchErr := errors.New("NSX cleanup patch failed")
			if tc.patchError {
				patcher := orgrootmocks.NewMockOrgRootClient(gomock.NewController(t))
				patcher.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(patchErr)
				env.NSXClient.OrgRootClient = patcher
			}
			batch := NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{
				row("new", "ns/gw", "192.0.2.2"),
				row("keep", gateway, "192.0.2.2"),
				row("after", "ns/gw", "192.0.2.2"),
			})
			changed, err := env.CreateOrUpdateRecords(ctx, batch)
			require.Error(t, err)
			var validationErr *DNSZoneValidationError
			require.ErrorAs(t, err, &validationErr)
			if tc.buildError {
				require.ErrorContains(t, err, "gateway index list exceeds maximum tag capacity")
			} else {
				require.ErrorContains(t, err, "parent gateway changed")
			}
			oldRecord := store.GetByKey(recordStoreKey(old.zonePath, "old", extdns.RecordTypeA))
			if tc.patchError {
				require.ErrorIs(t, err, patchErr)
				require.False(t, changed)
				require.NotNil(t, oldRecord, "failed NSX cleanup must not remove the local record")
			} else {
				require.True(t, changed)
				require.Nil(t, oldRecord)
			}
			require.Equal(t, beforeKeep, store.GetByKey(recordStoreKey(keep.zonePath, "keep", extdns.RecordTypeA)), "the failing desired record must remain unchanged")
			require.Equal(t, beforeAfter, store.GetByKey(recordStoreKey(after.zonePath, "after", extdns.RecordTypeA)), "rows after the failing row must remain desired")
			require.Nil(t, store.GetByKey(recordStoreKey(testDNSZonePathKeep, "new", extdns.RecordTypeA)), "discard desired upserts when any desired row fails")
		})
	}
}

func TestMixedBatchChecksUnchangedRecordFQDN(t *testing.T) {
	ctx := context.Background()
	env := newTestDNSRecordService(t, BuildDNSRecordStore())
	owner := &ResourceRef{Kind: ResourceKindGateway, Object: &metav1.ObjectMeta{Name: "gw", Namespace: "ns"}}
	rowA := *NewEndpointRow(extdns.NewEndpoint("a.old.example", extdns.RecordTypeA, "192.0.2.1"), testDNSZonePathZ, "a")
	first := NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{rowA})
	registerBodiesForBatch(t, env, first)
	idA, pathA, _ := getRecordIDAndPathAndType("a", extdns.RecordTypeA, testDNSZonePathZ)
	env.bodies[idA].Fqdn = servicecommon.String("a.new.example")
	notifications := make(chan string, 2)
	env.SetDNSZoneChangeHandler(func(zone string) { notifications <- zone })
	changed, err := env.CreateOrUpdateRecords(ctx, first)
	var mismatch *DNSZoneMismatchError
	require.True(t, changed)
	require.ErrorAs(t, err, &mismatch)
	require.Equal(t, testDNSZonePathZ, waitDNSResult(t, notifications, "zone mismatch notification"))

	rowB := *NewEndpointRow(extdns.NewEndpoint("b.stable.example", extdns.RecordTypeA, "192.0.2.2"), testDNSZonePathT, "b")
	next := NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{rowA, rowB})
	registerBodiesForBatch(t, env, next)
	// No writes should occur until the mismatch in the unchanged record is handled.
	env.NSXClient.OrgRootClient = orgrootmocks.NewMockOrgRootClient(gomock.NewController(t))
	changed, err = env.CreateOrUpdateRecords(ctx, next)
	require.False(t, changed)
	require.ErrorAs(t, err, &mismatch)
	require.Equal(t, testDNSZonePathZ, waitDNSResult(t, notifications, "retry zone mismatch notification"))
	require.Equal(t, "a.new.example", *env.DNSRecordStore.GetByKey(pathA).Fqdn)
	_, pathB, _ := getRecordIDAndPathAndType("b", extdns.RecordTypeA, testDNSZonePathT)
	require.Nil(t, env.DNSRecordStore.GetByKey(pathB))
}

func TestCreateRecordsRechecksValidatedDomains(t *testing.T) {
	for _, scenario := range []string{"unchanged", "changed", "missing"} {
		t.Run(scenario, func(t *testing.T) {
			env := newTestDNSRecordService(t, BuildDNSRecordStore())
			env.DNSZoneMap = NewDNSZoneCacheFromMap(map[string]string{testDNSZonePathZ: "old.example", testDNSZonePathT: "other.example"})
			nc := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{DNSZones: []string{testDNSZonePathZ, testDNSZonePathT}}}
			vpc := &pkgmock.MockVPCServiceProvider{}
			vpc.On("GetVPCNetworkConfigByNamespace", "ns").Return(nc, nil)
			env.VPCService = vpc
			owner := &ResourceRef{Kind: ResourceKindGateway, Object: &metav1.ObjectMeta{Name: "gw", Namespace: "ns"}}
			rows, _, err := env.ValidateEndpointsByZone("ns", owner, []*extdns.Endpoint{
				extdns.NewEndpoint("host.old.example", extdns.RecordTypeA, "192.0.2.1"),
				extdns.NewEndpoint("host.other.example", extdns.RecordTypeA, "192.0.2.2"),
			})
			require.NoError(t, err)
			require.Len(t, rows, 2)
			require.Equal(t, "old.example", rows[0].validatedZoneDomain)
			require.Equal(t, "other.example", rows[1].validatedZoneDomain)
			batch := NewOwnerScopedAggregatedRouteDNS(owner, rows)
			registerBodiesForBatch(t, env, batch)
			if scenario != "unchanged" {
				// Neither the valid first row nor any deletes may reach NSX if a later row is stale.
				env.NSXClient.OrgRootClient = orgrootmocks.NewMockOrgRootClient(gomock.NewController(t))
				if scenario == "changed" {
					env.DNSZoneMap.set(testDNSZonePathT, "new.example")
				} else {
					env.DNSZoneMap.mu.Lock()
					delete(env.DNSZoneMap.m, testDNSZonePathT)
					env.DNSZoneMap.mu.Unlock()
				}
			}
			changed, err := env.CreateOrUpdateRecords(context.Background(), batch)
			if scenario == "unchanged" {
				require.NoError(t, err)
				require.True(t, changed)
				require.Len(t, env.DNSRecordStore.ListDNSRecords(), 2)
			} else {
				require.ErrorContains(t, err, "retry validation")
				var validationErr *DNSZoneValidationError
				require.NotErrorAs(t, err, &validationErr, "stale batches must be retried rather than treated as terminal policy errors")
				require.False(t, changed)
				require.Empty(t, env.DNSRecordStore.ListDNSRecords())
			}
		})
	}
}

func TestStaleBatchWaitingForZoneRefresh(t *testing.T) {
	env := newTestDNSRecordService(t, BuildDNSRecordStore())
	env.DNSZoneMap = NewDNSZoneCacheFromMap(map[string]string{testDNSZonePathZ: "old.example"})
	nc := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{DNSZones: []string{testDNSZonePathZ}}}
	vpc := &pkgmock.MockVPCServiceProvider{}
	vpc.On("GetVPCNetworkConfigByNamespace", "ns").Return(nc, nil)
	env.VPCService = vpc
	owner := &ResourceRef{Kind: ResourceKindGateway, Object: &metav1.ObjectMeta{Name: "gw", Namespace: "ns"}}
	rows, _, err := env.ValidateEndpointsByZone("ns", owner, []*extdns.Endpoint{extdns.NewEndpoint("host.old.example", extdns.RecordTypeA, "192.0.2.1")})
	require.NoError(t, err)
	env.NSXClient.OrgRootClient = orgrootmocks.NewMockOrgRootClient(gomock.NewController(t))
	zc := dnszonemocks.NewMockZonesClient(gomock.NewController(t))
	env.NSXClient.DnsZoneClient = zc
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	zc.EXPECT().Get("org1", "proj1", "ds1", "zone-z").DoAndReturn(func(_, _, _, _ string) (model.DnsZone, error) {
		close(started)
		<-release
		return model.DnsZone{DnsDomainName: servicecommon.String("new.example")}, nil
	})
	refreshDone, writeDone := make(chan error, 1), make(chan error, 1)
	go func() { _, err := env.RefreshDNSZone(testDNSZonePathZ, false); refreshDone <- err }()
	waitDNSResult(t, started, "zone refresh to start")
	writeStarted := make(chan struct{})
	go func() {
		close(writeStarted)
		_, err := env.CreateOrUpdateRecords(context.Background(), NewOwnerScopedAggregatedRouteDNS(owner, rows))
		writeDone <- err
	}()
	waitDNSResult(t, writeStarted, "record update to start")
	select {
	case err := <-writeDone:
		releaseOnce.Do(func() { close(release) })
		waitDNSResult(t, refreshDone, "zone refresh to finish")
		t.Fatalf("batch did not wait for zone refresh: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	require.NoError(t, waitDNSResult(t, refreshDone, "zone refresh to finish"))
	require.ErrorContains(t, waitDNSResult(t, writeDone, "record update to finish"), "changed after endpoint validation")
	require.Empty(t, env.DNSRecordStore.ListDNSRecords())
}

func TestFQDNMismatchPreservesRecordAndNotifiesAfterUnlock(t *testing.T) {
	env := newTestDNSRecordService(t, BuildDNSRecordStore())
	owner := &ResourceRef{Kind: ResourceKindGateway, Object: &metav1.ObjectMeta{Name: "gw", Namespace: "ns"}}
	ep := extdns.NewEndpoint("host.old.example", extdns.RecordTypeA, "192.0.2.1")
	row := *NewEndpointRow(ep, testDNSZonePathZ, "host")
	batch := NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{row})
	registerBodiesForBatch(t, env, batch)
	id, path, _ := getRecordIDAndPathAndType("host", extdns.RecordTypeA, testDNSZonePathZ)
	env.bodies[id].Fqdn = servicecommon.String("host.new.example")
	notifications := make(chan string, 2)
	env.SetDNSZoneChangeHandler(func(zone string) {
		// Taking this lock would deadlock if the callback were invoked before unlock.
		recordArbitrator.lock(dnsZoneLockKey(zone))
		recordArbitrator.unlock(dnsZoneLockKey(zone))
		notifications <- zone
	})
	done := make(chan error, 1)
	go func() { _, err := env.CreateOrUpdateRecords(context.Background(), batch); done <- err }()
	select {
	case err := <-done:
		var mismatch *DNSZoneMismatchError
		require.ErrorAs(t, err, &mismatch)
		require.Equal(t, []string{testDNSZonePathZ}, mismatch.ZonePaths)
	case <-time.After(5 * time.Second):
		t.Fatal("notification blocked while acquiring the zone lock")
	}
	require.Equal(t, testDNSZonePathZ, <-notifications)
	got := env.DNSRecordStore.GetByKey(path)
	require.NotNil(t, got)
	require.Equal(t, "host.new.example", *got.Fqdn)
	// An otherwise unchanged record must not be incorrectly reported as successful on retry.
	_, err := env.CreateOrUpdateRecords(context.Background(), batch)
	var mismatch *DNSZoneMismatchError
	require.ErrorAs(t, err, &mismatch)
	require.Equal(t, testDNSZonePathZ, <-notifications)
	require.NotNil(t, env.DNSRecordStore.GetByKey(path))
}

func TestEqualFQDN(t *testing.T) {
	require.True(t, equalFQDN("example.com", "example.com"))
	require.True(t, equalFQDN("EXAMPLE.com.", "example.COM"))
	require.True(t, equalFQDN("xn--bcher-kva.example", "bücher.example."))
	require.False(t, equalFQDN("old.example", "new.example"))
}

func TestMismatchDoesNotDeleteSharedRecord(t *testing.T) {
	env := newTestDNSRecordService(t, BuildDNSRecordStore())
	ctx := context.Background()
	owner1 := &ResourceRef{Kind: ResourceKindHTTPRoute, Object: &metav1.ObjectMeta{Name: "route1", Namespace: "ns"}}
	owner2 := &ResourceRef{Kind: ResourceKindGRPCRoute, Object: &metav1.ObjectMeta{Name: "route2", Namespace: "ns"}}
	ep := extdns.NewEndpoint("host.old.example", extdns.RecordTypeA, "192.0.2.1")
	ep.WithLabel(EndpointLabelParentGateway, "ns/gw")
	row := *NewEndpointRow(ep, testDNSZonePathZ, "host")
	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner1, []EndpointRow{row}))
	adopted, err := env.validateEndpointRowConflict(testDNSZonePathZ, ep, "host", owner2)
	require.NoError(t, err)
	requireNoErrCreateDNS(ctx, t, env, NewOwnerScopedAggregatedRouteDNS(owner2, []EndpointRow{*adopted}))
	id, path, _ := getRecordIDAndPathAndType("host", extdns.RecordTypeA, testDNSZonePathZ)
	current := env.DNSRecordStore.GetByKey(path)
	require.NotNil(t, current)
	// Simulate NSX returning the changed zone domain after an owner updates targets.
	live := *current
	live.Fqdn = servicecommon.String("host.new.example")
	live.RecordValues = []string{"192.0.2.2"}
	env.bodies[id] = &live
	changedEP := extdns.NewEndpoint("host.old.example", extdns.RecordTypeA, "192.0.2.2")
	changedEP.WithLabel(EndpointLabelParentGateway, "ns/gw")
	changedRow := *NewEndpointRow(changedEP, testDNSZonePathZ, "host")
	_, err = env.CreateOrUpdateRecords(ctx, NewOwnerScopedAggregatedRouteDNS(owner2, []EndpointRow{changedRow}))
	var mismatch *DNSZoneMismatchError
	require.ErrorAs(t, err, &mismatch)
	require.Equal(t, "host.new.example", *env.DNSRecordStore.GetByKey(path).Fqdn)
	requireNoErrDeleteDNS(ctx, t, env, ResourceKindGRPCRoute, "ns", "route2")
	remaining := env.DNSRecordStore.GetByKey(path)
	require.NotNil(t, remaining)
	require.Len(t, env.DNSRecordStore.GetByOwnerResourceNamespacedName(ResourceKindHTTPRoute, "ns", "route1"), 1)
}

func TestCreateOrUpdateRecordsFailsForStoredRecordWithoutFQDN(t *testing.T) {
	env := newTestDNSRecordService(t, BuildDNSRecordStore())
	owner := &ResourceRef{Kind: ResourceKindGateway, Object: &metav1.ObjectMeta{Name: "gw", Namespace: "ns"}}
	ep := extdns.NewEndpoint("host.example.com", extdns.RecordTypeA, "192.0.2.1")
	row := *NewEndpointRow(ep, testDNSZonePathZ, "host")
	rec, err := env.BuildDnsRecord(owner, row)
	require.NoError(t, err)
	rec.Fqdn = nil
	require.NoError(t, env.DNSRecordStore.Apply([]*model.DnsRecord{rec}))

	// A missing FQDN in the store is an invariant violation; reconciliation must not re-fetch it.
	env.NSXClient.DnsRecordsClient = dnsrecmocks.NewMockDnsRecordsClient(gomock.NewController(t))
	changed, err := env.CreateOrUpdateRecords(context.Background(), NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{row}))
	require.False(t, changed)
	require.ErrorContains(t, err, "in store has no FQDN")
	require.Nil(t, env.DNSRecordStore.GetByKey(*rec.Path).Fqdn)
}

func TestNSXRecordWithoutFQDNIsNotStored(t *testing.T) {
	for _, tc := range []struct {
		name string
		fqdn *string
	}{
		{name: "nil FQDN"},
		{name: "empty FQDN", fqdn: servicecommon.String("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestDNSRecordService(t, BuildDNSRecordStore())
			owner := &ResourceRef{Kind: ResourceKindGateway, Object: &metav1.ObjectMeta{Name: "gw", Namespace: "ns"}}
			row := *NewEndpointRow(extdns.NewEndpoint("host.example.com", extdns.RecordTypeA, "192.0.2.1"), testDNSZonePathZ, "host")
			batch := NewOwnerScopedAggregatedRouteDNS(owner, []EndpointRow{row})
			registerBodiesForBatch(t, env, batch)
			id, path, _ := getRecordIDAndPathAndType("host", extdns.RecordTypeA, testDNSZonePathZ)
			env.bodies[id].Fqdn = tc.fqdn

			changed, err := env.CreateOrUpdateRecords(context.Background(), batch)
			require.False(t, changed)
			require.ErrorContains(t, err, "returned no FQDN")
			require.Nil(t, env.DNSRecordStore.GetByKey(path))
		})
	}
}
