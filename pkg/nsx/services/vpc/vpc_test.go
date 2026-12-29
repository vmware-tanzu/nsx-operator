package vpc

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"syscall"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs"
	project_infra "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/infra"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	k8sapierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	mock_client "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	mock_stateclient "github.com/vmware-tanzu/nsx-operator/pkg/mock/transitgatewaysstateclient"
	mocks "github.com/vmware-tanzu/nsx-operator/pkg/mock/vpcclient"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/ratelimiter"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/realizestate"
	nsxUtil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

var (
	vpcName1             = "ns1-vpc-1"
	vpcName2             = "ns1-vpc-2"
	vpcName3             = "ns1-vpc-3"
	infraVPCName         = "infra-vpc"
	vpcID1               = "ns-vpc-uid-1"
	vpcID2               = "ns-vpc-uid-2"
	vpcID3               = "ns-vpc-uid-3"
	IPv4Type             = "IPv4"
	cluster              = "k8scl-one"
	tagScopeCluster      = common.TagScopeCluster
	tagScopeNamespace    = common.TagScopeNamespace
	tagScopeNamespaceUID = common.TagScopeNamespaceUID
)

func createService(t *testing.T) (*VPCService, *gomock.Controller, *mocks.MockVpcsClient, *mock_client.MockClient, *mock_stateclient.MockStateClient) {
	config2 := nsx.NewConfig("localhost", "1", "1", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, []string{})

	cluster, _ := nsx.NewCluster(config2)
	rc := cluster.NewRestConnector()

	mockCtrl := gomock.NewController(t)
	mockVpcclient := mocks.NewMockVpcsClient(mockCtrl)
	fakeAttachmentClient := &fakeVpcAttachmentClient{}
	mockTransitStateClient := mock_stateclient.NewMockStateClient(mockCtrl)
	k8sClient := mock_client.NewMockClient(mockCtrl)

	vpcStore := &VPCStore{ResourceStore: common.ResourceStore{
		Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
			common.TagScopeNamespaceUID: vpcIndexNamespaceIDFunc,
			common.TagScopeNamespace:    vpcIndexNamespaceNameFunc,
			nsxVpcNameIndexKey:          vpcIndexVpcNameFunc,
		}),
		BindingType: model.VpcBindingType(),
	}}

	lbsStore := &LBSStore{ResourceStore: common.ResourceStore{
		Indexer:     cache.NewIndexer(keyFunc, cache.Indexers{}),
		BindingType: model.LBServiceBindingType(),
	}}

	service := &VPCService{
		Service: common.Service{
			Client: k8sClient,
			NSXClient: &nsx.Client{
				QueryClient:         &fakeQueryClient{},
				VPCClient:           mockVpcclient,
				VpcAttachmentClient: fakeAttachmentClient,
				RestConnector:       rc,
				NsxConfig: &config.NSXOperatorConfig{
					CoeConfig: &config.CoeConfig{
						Cluster: "k8scl-one:test",
					},
				},
				TransitGatewayStateClient: mockTransitStateClient,
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
		VpcStore: vpcStore,
		LbsStore: lbsStore,
	}
	return service, mockCtrl, mockVpcclient, k8sClient, mockTransitStateClient
}

type fakeVPCConnectivityProfilesClient struct{}

type fakeProjectsClient struct {
	orgs.ProjectsClient
	project model.Project
	err     error
	calls   *int
}

func (c fakeProjectsClient) Get(_, _ string, _ *bool) (model.Project, error) {
	if c.calls != nil {
		(*c.calls)++
	}
	return c.project, c.err
}

func (c fakeVPCConnectivityProfilesClient) Delete(orgIdParam string, projectIdParam string, vpcConnectivityProfileIdParam string) error {
	return nil
}

func (c fakeVPCConnectivityProfilesClient) Get(orgIdParam string, projectIdParam string, vpcConnectivityProfileIdParam string) (model.VpcConnectivityProfile, error) {
	return model.VpcConnectivityProfile{}, nil
}

func (c fakeVPCConnectivityProfilesClient) List(orgIdParam string, projectIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.VpcConnectivityProfileListResult, error) {
	return model.VpcConnectivityProfileListResult{}, nil
}

func (c fakeVPCConnectivityProfilesClient) Patch(orgIdParam string, projectIdParam string, vpcConnectivityProfileIdParam string, vpcConnectivityProfileParam model.VpcConnectivityProfile) error {
	return nil
}

func (c fakeVPCConnectivityProfilesClient) Update(orgIdParam string, projectIdParam string, vpcConnectivityProfileIdParam string, vpcConnectivityProfileParam model.VpcConnectivityProfile) (model.VpcConnectivityProfile, error) {
	return model.VpcConnectivityProfile{}, nil
}

type fakeTransitGatewayAttachmentClient struct{}

func (c fakeTransitGatewayAttachmentClient) Delete(orgIdParam string, projectIdParam string, transitGatewayIdParam string, attachmentIdParam string) error {
	return nil
}

func (c fakeTransitGatewayAttachmentClient) Get(orgIdParam string, projectIdParam string, transitGatewayIdParam string, attachmentIdParam string) (model.TransitGatewayAttachment, error) {
	return model.TransitGatewayAttachment{}, nil
}

func (c fakeTransitGatewayAttachmentClient) List(orgIdParam string, projectIdParam string, transitGatewayIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.TransitGatewayAttachmentListResult, error) {
	return model.TransitGatewayAttachmentListResult{}, nil
}

func (c fakeTransitGatewayAttachmentClient) Patch(orgIdParam string, projectIdParam string, transitGatewayIdParam string, attachmentIdParam string, transitGatewayAttachmentParam model.TransitGatewayAttachment) error {
	return nil
}

func (c fakeTransitGatewayAttachmentClient) Update(orgIdParam string, projectIdParam string, transitGatewayIdParam string, attachmentIdParam string, transitGatewayAttachmentParam model.TransitGatewayAttachment) (model.TransitGatewayAttachment, error) {
	return model.TransitGatewayAttachment{}, nil
}

type fakeVPCLBSClient struct{}

func (c fakeVPCLBSClient) Delete(orgIdParam string, projectIdParam string, vpcIdParam string, vpcLbIdParam string, forceParam *bool) error {
	return nil
}

func (c fakeVPCLBSClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, vpcLbIdParam string) (model.LBService, error) {
	return model.LBService{}, nil
}

func (c fakeVPCLBSClient) List(orgIdParam string, projectIdParam string, vpcIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.LBServiceListResult, error) {
	return model.LBServiceListResult{}, nil
}

func (c fakeVPCLBSClient) Patch(orgIdParam string, projectIdParam string, vpcIdParam string, vpcLbIdParam string, lbServiceParam model.LBService, actionParam *string) error {
	return nil
}

func (c fakeVPCLBSClient) Update(orgIdParam string, projectIdParam string, vpcIdParam string, vpcLbIdParam string, lbServiceParam model.LBService, actionParam *string) (model.LBService, error) {
	return model.LBService{}, nil
}

type fakeStateClient struct{}

func (c fakeStateClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, enforcementPointPathParam, sourceParam *string) (model.VpcState, error) {
	return model.VpcState{}, nil
}

type fakeVPCAttachmentsClient struct{}

func (c fakeVPCAttachmentsClient) Delete(orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string) error {
	return nil
}

func (c fakeVPCAttachmentsClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string) (model.VpcAttachment, error) {
	return model.VpcAttachment{}, nil
}

func (c fakeVPCAttachmentsClient) List(orgIdParam string, projectIdParam string, vpcIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.VpcAttachmentListResult, error) {
	return model.VpcAttachmentListResult{}, nil
}

func (c fakeVPCAttachmentsClient) Patch(orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string, vpcAttachmentParam model.VpcAttachment) error {
	return nil
}

func (c fakeVPCAttachmentsClient) Update(orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string, vpcAttachmentParam model.VpcAttachment) (model.VpcAttachment, error) {
	return model.VpcAttachment{}, nil
}

type fakeVpcServiceProfilesClient struct{}

func (c fakeVpcServiceProfilesClient) Delete(orgIdParam string, projectIdParam string, vpcServiceProfileIdParam string) error {
	return nil
}

func (c fakeVpcServiceProfilesClient) Get(orgIdParam string, projectIdParam string, vpcServiceProfileIdParam string) (model.VpcServiceProfile, error) {
	return model.VpcServiceProfile{}, nil
}

func (c fakeVpcServiceProfilesClient) List(orgIdParam string, projectIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.VpcServiceProfileListResult, error) {
	return model.VpcServiceProfileListResult{}, nil
}

func (c fakeVpcServiceProfilesClient) Patch(orgIdParam string, projectIdParam string, vpcServiceProfileIdParam string, vpcServiceProfileParam model.VpcServiceProfile) error {
	return nil
}

func (c fakeVpcServiceProfilesClient) Update(orgIdParam string, projectIdParam string, vpcServiceProfileIdParam string, vpcServiceProfileParam model.VpcServiceProfile) (model.VpcServiceProfile, error) {
	return model.VpcServiceProfile{}, nil
}

type fakeIpv6NdraProfilesClient struct{}

func (c fakeIpv6NdraProfilesClient) Delete(ndraProfileIdParam string, overrideParam *bool) error {
	return nil
}

func (c fakeIpv6NdraProfilesClient) Get(ndraProfileIdParam string) (model.Ipv6NdraProfile, error) {
	return model.Ipv6NdraProfile{}, nil
}

func (c fakeIpv6NdraProfilesClient) List(cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.Ipv6NdraProfileListResult, error) {
	return model.Ipv6NdraProfileListResult{}, nil
}

func (c fakeIpv6NdraProfilesClient) Patch(ndraProfileIdParam string, ipv6NdraProfileParam model.Ipv6NdraProfile, overrideParam *bool) error {
	return nil
}

func (c fakeIpv6NdraProfilesClient) Update(ndraProfileIdParam string, ipv6NdraProfileParam model.Ipv6NdraProfile, overrideParam *bool) (model.Ipv6NdraProfile, error) {
	return model.Ipv6NdraProfile{}, nil
}

type fakeProjectIpv6NdraProfilesClient struct{}

func (c fakeProjectIpv6NdraProfilesClient) Delete(orgIdParam string, projectIdParam string, ndraProfileIdParam string, overrideParam *bool) error {
	return nil
}

func (c fakeProjectIpv6NdraProfilesClient) Get(orgIdParam string, projectIdParam string, ndraProfileIdParam string) (model.Ipv6NdraProfile, error) {
	return model.Ipv6NdraProfile{}, nil
}

func (c fakeProjectIpv6NdraProfilesClient) List(orgIdParam string, projectIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.Ipv6NdraProfileListResult, error) {
	return model.Ipv6NdraProfileListResult{}, nil
}

func (c fakeProjectIpv6NdraProfilesClient) Patch(orgIdParam string, projectIdParam string, ndraProfileIdParam string, ipv6NdraProfileParam model.Ipv6NdraProfile, overrideParam *bool) error {
	return nil
}

func (c fakeProjectIpv6NdraProfilesClient) Update(orgIdParam string, projectIdParam string, ndraProfileIdParam string, ipv6NdraProfileParam model.Ipv6NdraProfile, overrideParam *bool) (model.Ipv6NdraProfile, error) {
	return model.Ipv6NdraProfile{}, nil
}

var _ project_infra.Ipv6NdraProfilesClient = fakeProjectIpv6NdraProfilesClient{}

type fakeVpcsClientForRA struct{}

func (c fakeVpcsClientForRA) Delete(orgIdParam string, projectIdParam string, vpcIdParam string, isRecursiveParam *bool) error {
	return nil
}

func (c fakeVpcsClientForRA) Get(orgIdParam string, projectIdParam string, vpcIdParam string) (model.Vpc, error) {
	return model.Vpc{}, nil
}

func (c fakeVpcsClientForRA) List(orgIdParam string, projectIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.VpcListResult, error) {
	return model.VpcListResult{}, nil
}

func (c fakeVpcsClientForRA) Patch(orgIdParam string, projectIdParam string, vpcIdParam string, vpcParam model.Vpc) error {
	return nil
}

func (c fakeVpcsClientForRA) Update(orgIdParam string, projectIdParam string, vpcIdParam string, vpcParam model.Vpc) (model.Vpc, error) {
	return model.Vpc{}, nil
}

func TestIsRADeactivatedByVPCPath(t *testing.T) {
	vpcPath := "/orgs/default/projects/p1/vpcs/vpc1"

	newVpcService := func() *VPCService {
		return &VPCService{
			Service: common.Service{
				NSXClient: &nsx.Client{
					Cluster:                      &nsx.Cluster{},
					VPCClient:                    &fakeVpcsClientForRA{},
					VpcServiceProfileClient:      &fakeVpcServiceProfilesClient{},
					Ipv6NdraProfileClient:        &fakeIpv6NdraProfilesClient{},
					ProjectIpv6NdraProfileClient: &fakeProjectIpv6NdraProfilesClient{},
				},
			},
		}
	}

	for _, tt := range []struct {
		name              string
		prepareFunc       func(*testing.T, *VPCService) *gomonkey.Patches
		expectErr         bool
		expectDeactivated bool
	}{
		{
			name: "error when getting VPC",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				return gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Vpc{}, errors.New("failed to get VPC")},
					Times:  1,
				}})
			},
			expectErr: true,
		},
		{
			name: "no VpcServiceProfile configured on the VPC",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				return gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Vpc{}, nil},
					Times:  1,
				}})
			},
			expectDeactivated: true,
		},
		{
			name: "error when getting VpcServiceProfile",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Vpc{VpcServiceProfile: common.String("/orgs/default/projects/p1/vpc-service-profiles/default")}, nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VpcServiceProfileClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcServiceProfile{}, errors.New("failed to get VpcServiceProfile")},
					Times:  1,
				}})
				return patches
			},
			expectErr: true,
		},
		{
			name: "VpcServiceProfile has no ipv6-ndra-profiles path",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Vpc{VpcServiceProfile: common.String("/orgs/default/projects/p1/vpc-service-profiles/default")}, nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VpcServiceProfileClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcServiceProfile{Ipv6ProfilePaths: []string{"/infra/ipv6-dad-profiles/default"}}, nil},
					Times:  1,
				}})
				return patches
			},
			expectDeactivated: true,
		},
		{
			name: "error when getting Ipv6NdraProfile",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Vpc{VpcServiceProfile: common.String("/orgs/default/projects/p1/vpc-service-profiles/default")}, nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VpcServiceProfileClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcServiceProfile{Ipv6ProfilePaths: []string{"/infra/ipv6-ndra-profiles/default"}}, nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.Ipv6NdraProfileClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Ipv6NdraProfile{}, errors.New("failed to get Ipv6NdraProfile")},
					Times:  1,
				}})
				return patches
			},
			expectErr: true,
		},
		{
			name: "RA mode is DISABLED",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Vpc{VpcServiceProfile: common.String("/orgs/default/projects/p1/vpc-service-profiles/default")}, nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VpcServiceProfileClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcServiceProfile{Ipv6ProfilePaths: []string{"/infra/ipv6-ndra-profiles/ra1"}}, nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.Ipv6NdraProfileClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Ipv6NdraProfile{RaMode: common.String(model.Ipv6NdraProfile_RA_MODE_DISABLED)}, nil},
					Times:  1,
				}})
				return patches
			},
			expectDeactivated: true,
		},
		{
			name: "RA mode is SLAAC_DNS_THROUGH_RA",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Vpc{VpcServiceProfile: common.String("/orgs/default/projects/p1/vpc-service-profiles/default")}, nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VpcServiceProfileClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcServiceProfile{Ipv6ProfilePaths: []string{"/infra/ipv6-ndra-profiles/ra1"}}, nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.Ipv6NdraProfileClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Ipv6NdraProfile{RaMode: common.String(model.Ipv6NdraProfile_RA_MODE_SLAAC_DNS_THROUGH_RA)}, nil},
					Times:  1,
				}})
				return patches
			},
			expectDeactivated: false,
		},
		{
			name: "RA mode is DISABLED on a project-scoped Ipv6NdraProfile",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Vpc{VpcServiceProfile: common.String("/orgs/default/projects/p1/vpc-service-profiles/default")}, nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VpcServiceProfileClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcServiceProfile{Ipv6ProfilePaths: []string{"/orgs/default/projects/p1/infra/ipv6-ndra-profiles/ra1"}}, nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.ProjectIpv6NdraProfileClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.Ipv6NdraProfile{RaMode: common.String(model.Ipv6NdraProfile_RA_MODE_DISABLED)}, nil},
					Times:  1,
				}})
				return patches
			},
			expectDeactivated: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			vpcService := newVpcService()
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc(t, vpcService)
				defer patches.Reset()
			}
			deactivated, err := vpcService.IsRADeactivatedByVPCPath(vpcPath)
			if tt.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectDeactivated, deactivated)
			}
		})
	}
}

func TestGetSubnetPortVPCConfigByVPCPathReturnsDNSResolverIPsWithRAEnabled(t *testing.T) {
	vpcPath := "/orgs/default/projects/p1/vpcs/vpc1"
	vpcService := &VPCService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				VPCClient:               &fakeVpcsClientForRA{},
				VpcServiceProfileClient: &fakeVpcServiceProfilesClient{},
				Ipv6NdraProfileClient:   &fakeIpv6NdraProfilesClient{},
			},
		},
	}
	patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.Vpc{VpcServiceProfile: common.String("/orgs/default/projects/p1/vpc-service-profiles/default")}, nil},
		Times:  1,
	}})
	patches.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VpcServiceProfileClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.VpcServiceProfile{
			Ipv6ProfilePaths: []string{"/infra/ipv6-ndra-profiles/ra1"},
			DnsConfig: &model.VpcProfileDnsConfig{
				Ipv4ResolverIp: common.String("192.0.2.53"),
				Ipv6ResolverIp: common.String("2001:db8::53"),
			},
		}, nil},
		Times: 1,
	}})
	patches.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.Ipv6NdraProfileClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.Ipv6NdraProfile{RaMode: common.String(model.Ipv6NdraProfile_RA_MODE_SLAAC_DNS_THROUGH_RA)}, nil},
		Times:  1,
	}})
	defer patches.Reset()

	raDeactivated, resolverIPs, err := vpcService.GetSubnetPortVPCConfigByVPCPath(vpcPath)
	assert.NoError(t, err)
	assert.False(t, raDeactivated)
	assert.Equal(t, []string{"192.0.2.53", "2001:db8::53"}, resolverIPs)
}

func TestGetDNSResolverIPsUsesOnlyConfiguredValues(t *testing.T) {
	ipv4 := "192.0.2.53"
	ipv6 := "2001:db8::53"
	assert.Equal(t, []string{ipv4, ipv6}, getDNSResolverIPs(&model.VpcServiceProfile{DnsConfig: &model.VpcProfileDnsConfig{
		Ipv4ResolverIp: &ipv4,
		Ipv6ResolverIp: &ipv6,
	}}))
	assert.Equal(t, []string{ipv4}, getDNSResolverIPs(&model.VpcServiceProfile{DnsConfig: &model.VpcProfileDnsConfig{
		Ipv4ResolverIp: &ipv4,
	}}))
	assert.Nil(t, getDNSResolverIPs(&model.VpcServiceProfile{DnsConfig: &model.VpcProfileDnsConfig{}}))
	assert.Nil(t, getDNSResolverIPs(&model.VpcServiceProfile{}))
}

func TestGetSubnetPortVPCConfigByVPCPathWithoutServiceProfile(t *testing.T) {
	vpcPath := "/orgs/default/projects/p1/vpcs/vpc1"
	vpcService := &VPCService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				VPCClient:               &fakeVpcsClientForRA{},
				VpcServiceProfileClient: &fakeVpcServiceProfilesClient{},
			},
		},
	}
	patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.Vpc{}, nil},
		Times:  1,
	}})
	defer patches.Reset()

	raDeactivated, resolverIPs, err := vpcService.GetSubnetPortVPCConfigByVPCPath(vpcPath)
	require.NoError(t, err)
	require.True(t, raDeactivated)
	require.Nil(t, resolverIPs)
}

func TestGetSubnetPortVPCConfigByVPCPathWhenServiceProfileGetFails(t *testing.T) {
	vpcPath := "/orgs/default/projects/p1/vpcs/vpc1"
	profilePath := "/orgs/default/projects/p1/vpc-service-profiles/default"
	expectedErr := errors.New("service profile lookup failed")
	vpcService := &VPCService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				VPCClient:               &fakeVpcsClientForRA{},
				VpcServiceProfileClient: &fakeVpcServiceProfilesClient{},
			},
		},
	}
	patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.Vpc{VpcServiceProfile: common.String(profilePath)}, nil},
		Times:  1,
	}})
	patches.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VpcServiceProfileClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.VpcServiceProfile{}, expectedErr},
		Times:  1,
	}})
	defer patches.Reset()

	raDeactivated, resolverIPs, err := vpcService.GetSubnetPortVPCConfigByVPCPath(vpcPath)
	require.ErrorIs(t, err, expectedErr)
	require.False(t, raDeactivated)
	require.Nil(t, resolverIPs)
}

// TestIsRADeactivatedByVPCPath_NoStaleCaching guards against a regression found during manual
// testing: an earlier version of IsRADeactivatedByVPCPath cached its result forever, so an admin
// enabling/disabling RA on a live VPC had no effect on already-cached SubnetPorts until the
// operator restarted. This asserts back-to-back calls for the same VPC path always reflect the
// latest NSX state.
func TestIsRADeactivatedByVPCPath_NoStaleCaching(t *testing.T) {
	vpcPath := "/orgs/default/projects/p1/vpcs/vpc1"
	vpcService := &VPCService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				Cluster:                 &nsx.Cluster{},
				VPCClient:               &fakeVpcsClientForRA{},
				VpcServiceProfileClient: &fakeVpcServiceProfilesClient{},
				Ipv6NdraProfileClient:   &fakeIpv6NdraProfilesClient{},
			},
		},
	}

	patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.Vpc{VpcServiceProfile: common.String("/orgs/default/projects/p1/vpc-service-profiles/default")}, nil},
		Times:  1,
	}})
	patches.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VpcServiceProfileClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.VpcServiceProfile{Ipv6ProfilePaths: []string{"/infra/ipv6-ndra-profiles/ra1"}}, nil},
		Times:  1,
	}})
	patches.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.Ipv6NdraProfileClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.Ipv6NdraProfile{RaMode: common.String(model.Ipv6NdraProfile_RA_MODE_DISABLED)}, nil},
		Times:  1,
	}})
	defer patches.Reset()
	firstResult, err := vpcService.IsRADeactivatedByVPCPath(vpcPath)
	assert.NoError(t, err)
	assert.True(t, firstResult, "explicit ra_mode DISABLED should report RA deactivated")

	// Simulate an admin re-enabling RA on the attached NDRA profile after the first lookup.
	patches.Reset()
	patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.Vpc{VpcServiceProfile: common.String("/orgs/default/projects/p1/vpc-service-profiles/default")}, nil},
		Times:  1,
	}})
	patches.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VpcServiceProfileClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.VpcServiceProfile{Ipv6ProfilePaths: []string{"/infra/ipv6-ndra-profiles/ra1"}}, nil},
		Times:  1,
	}})
	patches.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.Ipv6NdraProfileClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.Ipv6NdraProfile{RaMode: common.String(model.Ipv6NdraProfile_RA_MODE_SLAAC_DNS_THROUGH_RA)}, nil},
		Times:  1,
	}})

	secondResult, err := vpcService.IsRADeactivatedByVPCPath(vpcPath)
	assert.NoError(t, err)
	assert.False(t, secondResult, "second call must reflect the newly re-enabled NDRA profile, not a cached stale value")
}

type fakeIPAddressAllocationClient struct{}

func (c fakeIPAddressAllocationClient) Delete(orgIdParam string, projectIdParam string, vpcIdParam string, ipAddressAllocationIdParam string) error {
	return nil
}

func (c fakeIPAddressAllocationClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, ipAddressAllocationIdParam string) (model.VpcIpAddressAllocation, error) {
	return model.VpcIpAddressAllocation{}, nil
}

func (c fakeIPAddressAllocationClient) List(orgIdParam string, projectIdParam string, vpcIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.VpcIpAddressAllocationListResult, error) {
	return model.VpcIpAddressAllocationListResult{}, nil
}

func (c fakeIPAddressAllocationClient) Patch(orgIdParam string, projectIdParam string, vpcIdParam string, ipAddressAllocationIdParam string, ipAddressAllocationParam model.VpcIpAddressAllocation) error {
	return nil
}

func (c fakeIPAddressAllocationClient) Update(orgIdParam string, projectIdParam string, vpcIdParam string, ipAddressAllocationIdParam string, ipAddressAllocationParam model.VpcIpAddressAllocation) (model.VpcIpAddressAllocation, error) {
	return model.VpcIpAddressAllocation{}, nil
}

func TestGetSharedVPCNamespaceFromNS(t *testing.T) {
	tests := []struct {
		name                    string
		ns                      string
		existingNames           []*v1.Namespace
		expectedNS              string
		expectedSharedNamespace string
		expectedErrStr          string
	}{
		{
			name:                    "Test the Namespace not found",
			ns:                      "test-ns-1",
			existingNames:           nil,
			expectedNS:              "",
			expectedSharedNamespace: "",
			expectedErrStr:          "not found",
		},
		{
			name: "Not shared Namespace",
			ns:   "test-ns-2",
			existingNames: []*v1.Namespace{
				{
					TypeMeta:   metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{Name: "test-ns-2", Annotations: map[string]string{"nsx.vmware.com/vpc_network_config": "default"}},
					Spec:       v1.NamespaceSpec{},
					Status:     v1.NamespaceStatus{},
				},
			},
			expectedNS:              "test-ns-2",
			expectedSharedNamespace: "",
		},
		{
			name: "Got the shared Namespace",
			ns:   "test-ns-1",
			existingNames: []*v1.Namespace{
				{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:        "test-ns-1",
						Annotations: map[string]string{"nsx.vmware.com/vpc_network_config": "default", "nsx.vmware.com/shared_vpc_namespace": "test-ns-2"},
					},
					Spec:   v1.NamespaceSpec{},
					Status: v1.NamespaceStatus{},
				},
				{
					TypeMeta: metav1.TypeMeta{},
					ObjectMeta: metav1.ObjectMeta{
						Name:        "test-ns-2",
						Annotations: map[string]string{"nsx.vmware.com/vpc_network_config": "default"},
					},
					Spec:   v1.NamespaceSpec{},
					Status: v1.NamespaceStatus{},
				},
			},
			expectedSharedNamespace: "test-ns-2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, _, _, _, _ := createService(t)
			newScheme := runtime.NewScheme()
			utilruntime.Must(clientgoscheme.AddToScheme(newScheme))
			fakeClient := fake.NewClientBuilder().WithScheme(newScheme).WithObjects().Build()
			service.Client = fakeClient

			for _, ns := range tt.existingNames {
				err := service.Client.Create(context.TODO(), ns)
				assert.NoError(t, err)
			}

			ns, sharedNS, _err := service.resolveSharedVPCNamespace(context.Background(), tt.ns)

			if tt.expectedSharedNamespace != "" {
				assert.NotNil(t, sharedNS)
				assert.Equal(t, tt.expectedSharedNamespace, sharedNS.Name)
			} else {
				assert.Nil(t, sharedNS)
			}

			if tt.expectedNS != "" {
				assert.NotNil(t, ns)
				assert.Equal(t, tt.expectedNS, ns.Name)
			} else {
				assert.Nil(t, ns)
			}

			if tt.expectedErrStr != "" {
				assert.ErrorContains(t, _err, tt.expectedErrStr)
			} else {
				assert.NoError(t, _err)
			}
		})
	}
}

func TestGetVPCsByNamespace(t *testing.T) {
	ctx := context.Background()
	vpcCacheIndexer := cache.NewIndexer(keyFunc, cache.Indexers{
		common.TagScopeNamespaceUID: vpcIndexNamespaceIDFunc,
		common.TagScopeNamespace:    vpcIndexNamespaceNameFunc,
	})
	resourceStore := common.ResourceStore{
		Indexer:     vpcCacheIndexer,
		BindingType: model.VpcBindingType(),
	}
	vpcStore := &VPCStore{ResourceStore: resourceStore}
	service := &VPCService{
		Service: common.Service{NSXClient: nil},
	}
	service.VpcStore = vpcStore
	ns1 := "test-ns-1"
	tag1 := []model.Tag{
		{
			Scope: &tagScopeCluster,
			Tag:   &cluster,
		},
		{
			Scope: &tagScopeNamespace,
			Tag:   &ns1,
		},
		{
			Scope: &tagScopeNamespaceUID,
			Tag:   &ns1,
		},
	}
	ns2 := "test-ns-2"
	tag2 := []model.Tag{
		{
			Scope: &tagScopeCluster,
			Tag:   &cluster,
		},
		{
			Scope: &tagScopeNamespace,
			Tag:   &ns2,
		},
		{
			Scope: &tagScopeNamespaceUID,
			Tag:   &ns2,
		},
	}
	infraNs := "kube-system"
	tag3 := []model.Tag{
		{
			Scope: &tagScopeCluster,
			Tag:   &cluster,
		},
		{
			Scope: &tagScopeNamespace,
			Tag:   &infraNs,
		},
		{
			Scope: &tagScopeNamespaceUID,
			Tag:   &infraNs,
		},
	}
	vpc1 := model.Vpc{
		DisplayName:        &vpcName1,
		Id:                 &vpcID1,
		Tags:               tag1,
		IpAddressType:      &IPv4Type,
		PrivateIps:         []string{"1.1.1.0/24"},
		ExternalIpv4Blocks: []string{"2.2.2.0/24"},
	}
	vpc2 := model.Vpc{
		DisplayName:        &vpcName2,
		Id:                 &vpcID2,
		Tags:               tag2,
		IpAddressType:      &IPv4Type,
		PrivateIps:         []string{"3.3.3.0/24"},
		ExternalIpv4Blocks: []string{"4.4.4.0/24"},
	}
	staleNamespaceID := "fakeStaleNamespaceID"
	tagStale := []model.Tag{
		{
			Scope: &tagScopeCluster,
			Tag:   &cluster,
		},
		{
			Scope: &tagScopeNamespace,
			Tag:   &ns2,
		},
		{
			Scope: &tagScopeNamespaceUID,
			Tag:   &staleNamespaceID,
		},
	}
	vpcStaleName := "fakeStaleVPCName"
	vpcStaleID := "vpcStaleID"
	vpcStale := model.Vpc{
		DisplayName:        &vpcStaleName,
		Id:                 &vpcStaleID,
		Tags:               tagStale,
		IpAddressType:      &IPv4Type,
		PrivateIps:         []string{"3.3.3.0/24"},
		ExternalIpv4Blocks: []string{"4.4.4.0/24"},
	}
	vpc3 := vpc2
	vpc3.DisplayName = &vpcName3
	fakeVPCID := "fakeVPCID"
	vpc3.Id = &fakeVPCID
	infravpc := model.Vpc{
		DisplayName:        &infraVPCName,
		Id:                 &vpcID3,
		Tags:               tag3,
		IpAddressType:      &IPv4Type,
		PrivateIps:         []string{"3.3.3.0/24"},
		ExternalIpv4Blocks: []string{"4.4.4.0/24"},
	}
	tests := []struct {
		name                string
		ns                  string
		expectVPCNum        int
		expectFreshVPCNum   int
		expectVPCNames      []string
		expectFreshVPCNames []string
		prepareFunc         func() *gomonkey.Patches
		expectErrStr        string
	}{
		{
			name: "Namespace not found",
			ns:   "invalid",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(service), "resolveSharedVPCNamespace", func(_ *VPCService, ns string) (*v1.Namespace, *v1.Namespace, error) {
					return nil, nil, errors.New("error Namespace not found")
				})
				return patches
			},
			expectVPCNum:      0,
			expectVPCNames:    nil,
			expectFreshVPCNum: 0,
		},
		{
			name:              "Get VPC by Namespace",
			ns:                "test-ns-1",
			expectVPCNum:      1,
			expectVPCNames:    []string{vpcName1},
			expectFreshVPCNum: 1,
			prepareFunc: func() *gomonkey.Patches {
				patch := gomonkey.ApplyPrivateMethod(reflect.TypeOf(service), "resolveSharedVPCNamespace", func(_ *VPCService, ns string) (*v1.Namespace, *v1.Namespace, error) {
					return &v1.Namespace{
						ObjectMeta: metav1.ObjectMeta{Name: "test-ns-1", UID: types.UID("test-ns-1")},
					}, nil, nil
				})
				return patch
			},
			expectFreshVPCNames: []string{vpcName1},
		},
		// It can support multiple VPCs for one Namespace at the code level
		{
			name:         "One Namespace has two VPC",
			ns:           "test-ns-2",
			expectVPCNum: 3,
			prepareFunc: func() *gomonkey.Patches {
				patch := gomonkey.ApplyPrivateMethod(reflect.TypeOf(service), "resolveSharedVPCNamespace", func(_ *VPCService, ns string) (*v1.Namespace, *v1.Namespace, error) {
					return &v1.Namespace{
						ObjectMeta: metav1.ObjectMeta{Name: "test-ns-2", UID: types.UID("test-ns-2")},
					}, nil, nil
				})
				return patch
			},
			expectVPCNames:      []string{vpcName2, vpcName3, vpcStaleName},
			expectFreshVPCNum:   2,
			expectFreshVPCNames: []string{vpcName2, vpcName3},
		},
		{
			name:           "Shared Namespace",
			ns:             "test-ns-1",
			expectVPCNum:   1,
			expectVPCNames: []string{vpcName1},
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(service), "resolveSharedVPCNamespace", func(_ *VPCService, ns string) (*v1.Namespace, *v1.Namespace, error) {
					return nil, &v1.Namespace{
						ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID("kube-system")},
					}, nil
				})
				return patches
			},
			expectFreshVPCNum:   1,
			expectFreshVPCNames: []string{infraVPCName},
		},
	}

	vpcStore.Apply(&vpc1)
	vpcStore.Apply(&vpc2)
	vpcStore.Apply(&vpc3)
	vpcStore.Apply(&vpcStale)
	vpcStore.Apply(&infravpc)
	got := vpcStore.List()
	assert.Equal(t, 5, len(got))

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc()
				defer patches.Reset()
			}

			gotVPCs := service.GetVPCsByNamespace(tt.ns)
			assert.Equal(t, tt.expectVPCNum, len(gotVPCs))

			for _, vpc := range gotVPCs {
				assert.Contains(t, tt.expectVPCNames, *vpc.DisplayName)
			}

			freshVPCs := service.GetCurrentVPCsByNamespace(ctx, tt.ns)
			assert.Equal(t, tt.expectFreshVPCNum, len(freshVPCs))

			for _, vpc := range freshVPCs {
				assert.Contains(t, tt.expectFreshVPCNames, *vpc.DisplayName)
			}
		})
	}
}

func TestIsEnableAutoSNAT(t *testing.T) {
	vpcConnProfile := &model.VpcConnectivityProfile{}
	assert.False(t, IsEnableAutoSNAT(vpcConnProfile))
	vpcConnProfile.ServiceGateway = &model.VpcServiceGatewayConfig{
		Enable:    common.Bool(false),
		NatConfig: &model.VpcNatConfig{EnableDefaultSnat: common.Bool(true)},
	}
	assert.False(t, IsEnableAutoSNAT(vpcConnProfile))
	vpcConnProfile.ServiceGateway = &model.VpcServiceGatewayConfig{
		Enable: common.Bool(true),
	}
	assert.False(t, IsEnableAutoSNAT(vpcConnProfile))
	vpcConnProfile.ServiceGateway = &model.VpcServiceGatewayConfig{
		Enable:    common.Bool(true),
		NatConfig: &model.VpcNatConfig{EnableDefaultSnat: common.Bool(true)},
	}
	assert.True(t, IsEnableAutoSNAT(vpcConnProfile))
}

func TestIsVNAMode(t *testing.T) {
	// nil profile → (false, error): cannot determine VNA mode, caller should retry
	isVNA, err := IsVNAMode(nil)
	assert.Error(t, err)
	assert.False(t, isVNA)

	// ServiceGateway nil → (false, error): cannot determine VNA mode, caller should retry
	isVNA, err = IsVNAMode(&model.VpcConnectivityProfile{})
	assert.Error(t, err)
	assert.False(t, isVNA)

	// EdgeClusterPaths empty → (false, error): profile exists but paths not populated, caller should retry
	isVNA, err = IsVNAMode(&model.VpcConnectivityProfile{
		ServiceGateway: &model.VpcServiceGatewayConfig{
			EdgeClusterPaths: []string{},
		},
	})
	assert.Error(t, err)
	assert.False(t, isVNA)

	// regular edge cluster path → (false, nil)
	isVNA, err = IsVNAMode(&model.VpcConnectivityProfile{
		ServiceGateway: &model.VpcServiceGatewayConfig{
			EdgeClusterPaths: []string{
				"/infra/sites/default/enforcement-points/default/edge-clusters/edge-cluster-1",
			},
		},
	})
	assert.NoError(t, err)
	assert.False(t, isVNA)

	// service cluster path (distributed TGW) → (false, nil)
	isVNA, err = IsVNAMode(&model.VpcConnectivityProfile{
		ServiceGateway: &model.VpcServiceGatewayConfig{
			EdgeClusterPaths: []string{"/infra/sites/default/enforcement-points/default/service-clusters/sc-1"},
		},
	})
	assert.NoError(t, err)
	assert.False(t, isVNA)

	// one VNA path, one regular path → (false, nil): not all VNA
	isVNA, err = IsVNAMode(&model.VpcConnectivityProfile{
		ServiceGateway: &model.VpcServiceGatewayConfig{
			EdgeClusterPaths: []string{
				"/infra/sites/default/enforcement-points/default/virtual-network-appliance-clusters/vnac-1",
				"/infra/sites/default/enforcement-points/default/edge-clusters/edge-cluster-1",
			},
		},
	})
	assert.NoError(t, err)
	assert.False(t, isVNA)

	// single VNA path → (true, nil)
	isVNA, err = IsVNAMode(&model.VpcConnectivityProfile{
		ServiceGateway: &model.VpcServiceGatewayConfig{
			EdgeClusterPaths: []string{
				"/infra/sites/default/enforcement-points/default/virtual-network-appliance-clusters/vnac-1",
			},
		},
	})
	assert.NoError(t, err)
	assert.True(t, isVNA)

	// all paths are VNA → (true, nil)
	isVNA, err = IsVNAMode(&model.VpcConnectivityProfile{
		ServiceGateway: &model.VpcServiceGatewayConfig{
			EdgeClusterPaths: []string{
				"/infra/sites/site-a/enforcement-points/ep-1/virtual-network-appliance-clusters/vnac-01",
				"/infra/sites/site-b/enforcement-points/ep-2/virtual-network-appliance-clusters/vnac-02",
			},
		},
	})
	assert.NoError(t, err)
	assert.True(t, isVNA)
}

func TestGetLbProvider(t *testing.T) {
	for _, tc := range []struct {
		name           string
		useAVI         bool
		edgeEnabled    bool
		hasLBS         bool
		probeErr       error
		health         nsx.ClusterHealth
		wantProvider   LBProvider
		wantError      bool
		wantProbeCalls int
	}{
		{name: "AVI disabled with gateway", edgeEnabled: true, wantProvider: NSXLB},
		{name: "AVI disabled without gateway", wantProvider: NoneLB},
		{name: "ALB present with gateway", useAVI: true, edgeEnabled: true, wantProvider: AVILB, wantProbeCalls: 1},
		{name: "ALB present without gateway", useAVI: true, wantProvider: AVILB, wantProbeCalls: 1},
		{name: "existing NSX LB with gateway", useAVI: true, edgeEnabled: true, hasLBS: true, wantProvider: NSXLB},
		{name: "existing NSX LB without gateway", useAVI: true, hasLBS: true, wantProvider: NoneLB},
		{name: "ALB absent with gateway", useAVI: true, edgeEnabled: true, probeErr: nsxUtil.HttpNotFoundError, health: nsx.GREEN, wantProvider: NSXLB, wantProbeCalls: 1},
		{name: "ALB absent without gateway", useAVI: true, probeErr: nsxUtil.HttpNotFoundError, health: nsx.GREEN, wantProvider: NoneLB, wantProbeCalls: 1},
		{name: "ALB absent with partially healthy cluster", useAVI: true, edgeEnabled: true, probeErr: nsxUtil.HttpNotFoundError, health: nsx.ORANGE, wantProvider: NSXLB, wantProbeCalls: 1},
		{name: "wrapped 404", useAVI: true, edgeEnabled: true, probeErr: fmt.Errorf("probe: %w", nsxUtil.HttpNotFoundError), health: nsx.GREEN, wantProvider: NSXLB, wantProbeCalls: 1},
		{name: "404 with unhealthy cluster", useAVI: true, edgeEnabled: true, probeErr: nsxUtil.HttpNotFoundError, health: nsx.RED, wantProvider: NoneLB, wantError: true, wantProbeCalls: 1},
		{name: "HTTP common error", useAVI: true, edgeEnabled: true, probeErr: nsxUtil.HttpCommonError, wantProvider: NoneLB, wantError: true, wantProbeCalls: 1},
		{name: "transport error", useAVI: true, edgeEnabled: true, probeErr: &url.Error{Op: "Get", URL: albEndpointPath, Err: syscall.ECONNREFUSED}, wantProvider: NoneLB, wantError: true, wantProbeCalls: 1},
		{name: "transport error with existing NSX LB and gateway", useAVI: true, edgeEnabled: true, hasLBS: true, probeErr: errors.New("connection timeout"), wantProvider: NSXLB},
		{name: "transport error with existing NSX LB without gateway", useAVI: true, hasLBS: true, probeErr: errors.New("connection timeout"), wantProvider: NoneLB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &VPCService{
				Service: common.Service{
					NSXConfig: &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{UseAVILoadBalancer: tc.useAVI}},
					NSXClient: &nsx.Client{Cluster: &nsx.Cluster{}},
				},
				LbsStore: &LBSStore{ResourceStore: common.ResourceStore{
					Indexer: cache.NewIndexer(keyFunc, cache.Indexers{}), BindingType: model.LBServiceBindingType(),
				}},
			}
			if tc.hasLBS {
				service.LbsStore.Add(&model.LBService{Id: &defaultLBSName, ConnectivityPath: common.String("vpc-path")})
			}
			calls := 0
			patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.Cluster), "HttpGet", func(_ *nsx.Cluster, path string) (map[string]interface{}, error) {
				assert.Equal(t, albEndpointPath, path)
				calls++
				return nil, tc.probeErr
			})
			defer patches.Reset()
			patches.ApplyMethod(reflect.TypeOf(service.NSXClient.Cluster), "Health", func(_ *nsx.Cluster) nsx.ClusterHealth {
				return tc.health
			})
			provider, err := service.getLBProvider(tc.edgeEnabled)
			if tc.wantError {
				require.Error(t, err)
				if !errors.Is(tc.probeErr, nsxUtil.HttpNotFoundError) {
					assert.ErrorIs(t, err, tc.probeErr)
				}
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantProvider, provider)
			assert.Equal(t, tc.wantProbeCalls, calls)
		})
	}
}

type lbProviderGetCountingClient struct {
	client.Client
	getCalls int
	getErr   error
}

func (c *lbProviderGetCountingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.getCalls++
	if c.getErr != nil {
		return c.getErr
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func newLBProviderTestClient(t *testing.T, objects ...client.Object) *lbProviderGetCountingClient {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	baseClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return &lbProviderGetCountingClient{Client: baseClient}
}

func resetGlobalLBProvider(t *testing.T) {
	t.Helper()
	previousProvider := globalLbProvider
	globalLbProvider = NoneLB
	t.Cleanup(func() { globalLbProvider = previousProvider })
}

func TestGetLBProviderRestoresAndCachesAVIFromStatus(t *testing.T) {
	resetGlobalLBProvider(t)
	client := newLBProviderTestClient(t, &v1alpha1.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: common.SystemVPCNetworkConfigurationName},
		Status: v1alpha1.VPCNetworkConfigurationStatus{VPCs: []v1alpha1.VPCInfo{{
			Name: "tenant-vpc", AVISESubnetPath: "/orgs/default/projects/default/vpcs/tenant-vpc/subnets/avi-lb",
		}}},
	})
	service := &VPCService{Service: common.Service{Client: client}}

	provider, err := service.GetLBProvider()
	require.NoError(t, err)
	assert.Equal(t, AVILB, provider)
	assert.Equal(t, AVILB, globalLbProvider)
	assert.Equal(t, 1, client.getCalls)

	// A positive cache hit must not inspect status or perform provider discovery again.
	client.getErr = errors.New("unexpected get after provider resolution")
	provider, err = service.GetLBProvider()
	require.NoError(t, err)
	assert.Equal(t, AVILB, provider)
	assert.Equal(t, 1, client.getCalls)
}

func TestGetLBProviderDoesNotCacheNoneLB(t *testing.T) {
	resetGlobalLBProvider(t)
	client := newLBProviderTestClient(t, &v1alpha1.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: common.SystemVPCNetworkConfigurationName},
	})
	service := &VPCService{
		Service: common.Service{
			Client:    client,
			NSXConfig: &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{UseAVILoadBalancer: false}},
		},
		LbsStore: &LBSStore{ResourceStore: common.ResourceStore{
			Indexer: cache.NewIndexer(keyFunc, cache.Indexers{}), BindingType: model.LBServiceBindingType(),
		}},
	}
	edgeEnabled := false
	patches := gomonkey.ApplyMethod(reflect.TypeOf(service), "GetVpcConnectivityProfileWithRetry", func(_ *VPCService, _ *v1alpha1.VPCNetworkConfiguration) (*model.VpcConnectivityProfile, error) {
		return &model.VpcConnectivityProfile{ServiceGateway: &model.VpcServiceGatewayConfig{Enable: common.Bool(edgeEnabled)}}, nil
	})
	defer patches.Reset()

	provider, err := service.GetLBProvider()
	require.NoError(t, err)
	assert.Equal(t, NoneLB, provider)
	assert.Equal(t, NoneLB, globalLbProvider)
	assert.Equal(t, 1, client.getCalls)

	// Day 0 NoneLB must be re-evaluated when the system gateway becomes available.
	edgeEnabled = true
	provider, err = service.GetLBProvider()
	require.NoError(t, err)
	assert.Equal(t, NSXLB, provider)
	assert.Equal(t, NSXLB, globalLbProvider)
	assert.Equal(t, 2, client.getCalls)

	provider, err = service.GetLBProvider()
	require.NoError(t, err)
	assert.Equal(t, NSXLB, provider)
	assert.Equal(t, 2, client.getCalls)
}

func TestGetLBProviderReturnsSystemConfigGetError(t *testing.T) {
	resetGlobalLBProvider(t)
	wantErr := errors.New("get system VPCNetworkConfiguration failed")
	client := &lbProviderGetCountingClient{getErr: wantErr}
	service := &VPCService{Service: common.Service{Client: client}}

	provider, err := service.GetLBProvider()
	require.ErrorIs(t, err, wantErr)
	assert.Equal(t, NoneLB, provider)
	assert.Equal(t, NoneLB, globalLbProvider)
	assert.Equal(t, 1, client.getCalls)
}

func TestGetGatewayConnectionTypeFromConnectionPath(t *testing.T) {
	tests := []struct {
		name          string
		path          string
		expectedType  string
		expectedError error
	}{
		{
			name:          "ValidPath",
			path:          "/infra/gateway-connections/gateway-101",
			expectedType:  "gateway-connections",
			expectedError: nil,
		},
		{
			name:          "InvalidPath",
			path:          "invalidPath",
			expectedType:  "",
			expectedError: fmt.Errorf("unexpected connectionPath invalidPath"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, _, _, _, _ := createService(t)
			observedType, observedError := service.GetConnectionTypeFromConnectionPath(tt.path)
			assert.Equal(t, tt.expectedType, observedType)
			assert.Equal(t, tt.expectedError, observedError)
		})
	}
}

func TestValidateConnectionStatus(t *testing.T) {
	tests := []struct {
		name                       string
		allowWithoutServiceGateway bool
		prepareFunc                func(*testing.T, *VPCService) *gomonkey.Patches
		vpcNetworkConfig           v1alpha1.VPCNetworkConfiguration
		expectedStatus             *common.VPCConnectionStatus
		expectedError              error
	}{
		{
			name: "NoServiceGatewayKeepsWaitingWithoutTransitGatewayPath",
			expectedStatus: &common.VPCConnectionStatus{
				GatewayConnectionReason: common.ReasonGatewayConnectionNotSet,
				ServiceClusterReason:    common.ReasonServiceClusterNotSet,
			},
			vpcNetworkConfig: v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
				NSXProject: "/orgs/default/projects/project-quality",
			}},
			prepareFunc: func(_ *testing.T, service *VPCService) *gomonkey.Patches {
				return gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{}, nil}, Times: 1,
				}})
			},
		},
		{
			name:                       "TransitGatewayPathMissingWithoutServiceGateway",
			allowWithoutServiceGateway: true,
			expectedStatus: &common.VPCConnectionStatus{
				GatewayConnectionReady:  false,
				GatewayConnectionReason: common.ReasonGatewayConnectionNotSet,
				ServiceClusterReady:     false,
				ServiceClusterReason:    common.ReasonServiceClusterNotSet,
			},
			expectedError: fmt.Errorf("VPC connectivity profile has no TransitGatewayPath"),
			vpcNetworkConfig: v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/project-quality",
				},
			},
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.VpcConnectivityProfile{},
						nil,
					},
					Times: 1,
				}})
				return patches
			},
		},
		{
			name: "ServiceGatewayEnabledWithoutTransitGatewayPath",
			expectedStatus: &common.VPCConnectionStatus{
				GatewayConnectionReason: common.ReasonGatewayConnectionNotSet,
				ServiceClusterReason:    common.ReasonServiceClusterNotSet,
			},
			expectedError: fmt.Errorf("VPC connectivity profile has no TransitGatewayPath"),
			vpcNetworkConfig: v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
				NSXProject: "/orgs/default/projects/project-quality",
			}},
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				return gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{ServiceGateway: &model.VpcServiceGatewayConfig{
						Enable: common.Bool(true), EdgeClusterPaths: []string{"/service-cluster-path"},
					}}, nil}, Times: 1,
				}})
			},
		},
		{
			name:                       "EmptyTransitGatewayPath",
			allowWithoutServiceGateway: true,
			expectedStatus: &common.VPCConnectionStatus{
				GatewayConnectionReason: common.ReasonGatewayConnectionNotSet,
				ServiceClusterReason:    common.ReasonServiceClusterNotSet,
			},
			expectedError: fmt.Errorf("VPC connectivity profile has no TransitGatewayPath"),
			vpcNetworkConfig: v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
				NSXProject: "/orgs/default/projects/project-quality",
			}},
			prepareFunc: func(_ *testing.T, service *VPCService) *gomonkey.Patches {
				return gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{TransitGatewayPath: common.String("")}, nil}, Times: 1,
				}})
			},
		},
		{
			name:                       "DistributedConnectionWithoutServiceGateway",
			allowWithoutServiceGateway: true,
			expectedStatus: &common.VPCConnectionStatus{
				GatewayConnectionReason:    common.ReasonGatewayConnectionNotSet,
				ServiceClusterReason:       common.ReasonServiceClusterNotSet,
				DistributedConnectionReady: true,
			},
			vpcNetworkConfig: v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
				NSXProject: "/orgs/default/projects/project-quality",
			}},
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{TransitGatewayPath: common.String("/transit-gateway")}, nil}, Times: 1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{Results: []model.TransitGatewayAttachment{{ConnectionPath: common.String("/infra/distributed-vlan-connections/gateway-102")}}}, nil}, Times: 1,
				}})
				return patches
			},
		},
		{
			name:                       "GatewayConnectionWithoutServiceGatewayIsNotDistributed",
			allowWithoutServiceGateway: true,
			expectedStatus: &common.VPCConnectionStatus{
				GatewayConnectionReason: common.ReasonGatewayConnectionNotSet,
				ServiceClusterReason:    common.ReasonServiceClusterNotSet,
			},
			vpcNetworkConfig: v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
				NSXProject: "/orgs/default/projects/project-quality",
			}},
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{TransitGatewayPath: common.String("/transit-gateway")}, nil}, Times: 1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{Results: []model.TransitGatewayAttachment{{ConnectionPath: common.String("/infra/gateway-connections/gateway-101")}}}, nil}, Times: 1,
				}})
				return patches
			},
		},
		{
			name:                       "DistributedConnectionWithoutEdgeClusterPaths",
			allowWithoutServiceGateway: true,
			expectedStatus: &common.VPCConnectionStatus{
				GatewayConnectionReason:    common.ReasonGatewayConnectionNotSet,
				ServiceClusterReason:       common.ReasonServiceClusterNotSet,
				DistributedConnectionReady: true,
			},
			vpcNetworkConfig: v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
				NSXProject: "/orgs/default/projects/project-quality",
			}},
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{
						ServiceGateway:     &model.VpcServiceGatewayConfig{Enable: common.Bool(true)},
						TransitGatewayPath: common.String("/transit-gateway"),
					}, nil}, Times: 1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{Results: []model.TransitGatewayAttachment{{ConnectionPath: common.String("/infra/distributed-vlan-connections/gateway-102")}}}, nil}, Times: 1,
				}})
				return patches
			},
		},
		{
			name: "ServiceClusterReady",
			expectedStatus: &common.VPCConnectionStatus{
				GatewayConnectionReady:     false,
				GatewayConnectionReason:    common.ReasonGatewayConnectionNotSet,
				ServiceClusterReady:        true,
				DistributedConnectionReady: true,
			},
			vpcNetworkConfig: v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/project-quality",
				},
			},
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.VpcConnectivityProfile{
							ServiceGateway: &model.VpcServiceGatewayConfig{
								Enable:           common.Bool(true),
								EdgeClusterPaths: []string{"/service-cluster-path"},
							},
							TransitGatewayPath: common.String("/transit-gateway"),
						},
						nil,
					},
					Times: 1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.TransitGatewayAttachmentListResult{
							Results: []model.TransitGatewayAttachment{
								{
									ConnectionPath: common.String("/infra/distributed-vlan-connections/gateway-102"),
								},
							},
						},
						nil,
					},
					Times: 1,
				}})
				return patches
			},
		},
		{
			name: "ServiceClusterReadyWithVXlanConnection",
			expectedStatus: &common.VPCConnectionStatus{
				GatewayConnectionReady:     false,
				GatewayConnectionReason:    common.ReasonGatewayConnectionNotSet,
				ServiceClusterReady:        true,
				DistributedConnectionReady: true,
			},
			vpcNetworkConfig: v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/project-quality",
				},
			},
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.VpcConnectivityProfile{
							ServiceGateway: &model.VpcServiceGatewayConfig{
								Enable:           common.Bool(true),
								EdgeClusterPaths: []string{"/service-cluster-path"},
							},
							TransitGatewayPath: common.String("/transit-gateway"),
						},
						nil,
					},
					Times: 1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.TransitGatewayAttachmentListResult{
							Results: []model.TransitGatewayAttachment{
								{
									ConnectionPath: common.String("/infra/distributed-vxlan-connections/dvxlan-103"),
								},
							},
						},
						nil,
					},
					Times: 1,
				}})
				return patches
			},
		},
		{
			name: "GatewayConnectionReady",
			expectedStatus: &common.VPCConnectionStatus{
				GatewayConnectionReady: true,
				ServiceClusterReady:    false,
				ServiceClusterReason:   common.ReasonServiceClusterNotSet,
			},
			vpcNetworkConfig: v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/project-quality",
				},
			},
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.VpcConnectivityProfile{
							ServiceGateway: &model.VpcServiceGatewayConfig{
								Enable:           common.Bool(true),
								EdgeClusterPaths: []string{"/edge-cluster-path"},
							},
							TransitGatewayPath: common.String("/transit-gateway"),
						},
						nil,
					},
					Times: 1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.TransitGatewayAttachmentListResult{
							Results: []model.TransitGatewayAttachment{
								{
									ConnectionPath: common.String("/infra/gateway-connections/gateway-101"),
								},
							},
						},
						nil,
					},
					Times: 1,
				}})
				return patches
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(*testing.T) {
			service, _, _, _, _ := createService(t)
			service.NSXClient.VPCConnectivityProfilesClient = &fakeVPCConnectivityProfilesClient{}
			service.NSXClient.ProjectClient = fakeProjectsClient{}
			service.NSXClient.TransitGatewayAttachmentClient = &fakeTransitGatewayAttachmentClient{}
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc(t, service)
				defer patches.Reset()
			}
			status, err := service.ValidateConnectionStatus(&tt.vpcNetworkConfig, tt.vpcNetworkConfig.Spec.VPCConnectivityProfile, tt.allowWithoutServiceGateway)
			assert.Equal(t, tt.expectedStatus, status)
			assert.Equal(t, tt.expectedError, err)
		})
	}
}

func TestGetClusterPaths(t *testing.T) {
	service, _, _, _, _ := createService(t)
	const org, projectID = "default", "project-quality"
	vnsPath := "/infra/sites/default/enforcement-points/default/virtual-network-service-clusters/vns-1"

	t.Run("usesProjectVNSBindingWhenProfilePathIsEmpty", func(t *testing.T) {
		calls := 0
		service.NSXClient.ProjectClient = fakeProjectsClient{
			calls: &calls,
			project: model.Project{SiteInfos: []model.SiteInfo{{EdgeClusterPaths: []string{
				"/infra/sites/default/enforcement-points/default/edge-clusters/edge-1", vnsPath,
			}}}},
		}
		paths, err := service.getClusterPaths(org, projectID, &model.VpcConnectivityProfile{ServiceGateway: &model.VpcServiceGatewayConfig{Enable: common.Bool(true)}})
		require.NoError(t, err)
		assert.Equal(t, []string{vnsPath}, paths)
		assert.Equal(t, 1, calls)
	})

	t.Run("profilePathTakesPrecedence", func(t *testing.T) {
		calls := 0
		service.NSXClient.ProjectClient = fakeProjectsClient{calls: &calls}
		profilePath := "/infra/sites/default/enforcement-points/default/edge-clusters/profile-edge"
		paths, err := service.getClusterPaths(org, projectID, &model.VpcConnectivityProfile{ServiceGateway: &model.VpcServiceGatewayConfig{
			Enable: common.Bool(true), EdgeClusterPaths: []string{profilePath},
		}})
		require.NoError(t, err)
		assert.Equal(t, []string{profilePath}, paths)
		assert.Zero(t, calls)
	})

	t.Run("returnsProjectAPIError", func(t *testing.T) {
		calls := 0
		projectErr := errors.New("project API failed")
		service.NSXClient.ProjectClient = fakeProjectsClient{calls: &calls, err: projectErr}
		paths, err := service.getClusterPaths(org, projectID, &model.VpcConnectivityProfile{ServiceGateway: &model.VpcServiceGatewayConfig{Enable: common.Bool(true)}})
		assert.Nil(t, paths)
		assert.ErrorIs(t, err, projectErr)
		assert.Equal(t, 1, calls)
	})
}

func TestGetProjectVNSClusterPaths(t *testing.T) {
	project := model.Project{SiteInfos: []model.SiteInfo{
		{EdgeClusterPaths: []string{"/infra/sites/s1/enforcement-points/default/edge-clusters/edge-1"}},
		{EdgeClusterPaths: []string{"/infra/sites/s2/enforcement-points/default/virtual-network-service-clusters/vns-1"}},
	}}
	assert.Equal(t, []string{"/infra/sites/s2/enforcement-points/default/virtual-network-service-clusters/vns-1"}, getProjectVNSClusterPaths(project))
}

func TestValidateConnectionStatusCache(t *testing.T) {
	service, _, _, _, _ := createService(t)
	service.NSXClient.VPCConnectivityProfilesClient = &fakeVPCConnectivityProfilesClient{}
	service.NSXClient.TransitGatewayAttachmentClient = &fakeTransitGatewayAttachmentClient{}
	profilePath := "/orgs/default/projects/project-quality/vpc-connectivity-profiles/system"
	nc := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
		NSXProject: "/orgs/default/projects/project-quality",
	}}
	profile := model.VpcConnectivityProfile{TransitGatewayPath: common.String("/orgs/default/projects/project-quality/transit-gateways/tgw")}
	patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{
		{Values: gomonkey.Params{profile, nil}, Times: 1},
		{Values: gomonkey.Params{model.VpcConnectivityProfile{}, errors.New("cache miss")}, Times: 1},
	})
	defer patches.Reset()
	patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{Results: []model.TransitGatewayAttachment{{ConnectionPath: common.String("/infra/distributed-vlan-connections/connection")}}}, nil}, Times: 1,
	}})

	first, err := service.ValidateConnectionStatus(nc, profilePath, true)
	require.NoError(t, err)
	require.True(t, first.DistributedConnectionReady)
	first.DistributedConnectionReady = false // A caller must not change the cached value.

	second, err := service.ValidateConnectionStatus(nc, profilePath, true)
	require.NoError(t, err)
	require.True(t, second.DistributedConnectionReady)
}

func TestValidateConnectionStatusDoesNotCachePendingConnection(t *testing.T) {
	service, _, _, _, _ := createService(t)
	service.NSXClient.VPCConnectivityProfilesClient = &fakeVPCConnectivityProfilesClient{}
	service.NSXClient.TransitGatewayAttachmentClient = &fakeTransitGatewayAttachmentClient{}
	profilePath := "/orgs/default/projects/project-quality/vpc-connectivity-profiles/system"
	nc := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
		NSXProject: "/orgs/default/projects/project-quality",
	}}
	profile := model.VpcConnectivityProfile{TransitGatewayPath: common.String("/orgs/default/projects/project-quality/transit-gateways/tgw")}
	patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{profile, nil}, Times: 2,
	}})
	defer patches.Reset()
	patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{
		{Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{}, nil}, Times: 1},
		{Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{Results: []model.TransitGatewayAttachment{{ConnectionPath: common.String("/infra/distributed-vlan-connections/connection")}}}, nil}, Times: 1},
	})

	first, err := service.ValidateConnectionStatus(nc, profilePath, true)
	require.NoError(t, err)
	require.False(t, first.DistributedConnectionReady)
	second, err := service.ValidateConnectionStatus(nc, profilePath, true)
	require.NoError(t, err)
	require.True(t, second.DistributedConnectionReady)
}

func TestValidateConnectionStatusDoesNotCacheErrors(t *testing.T) {
	service, _, _, _, _ := createService(t)
	service.NSXClient.VPCConnectivityProfilesClient = &fakeVPCConnectivityProfilesClient{}
	service.NSXClient.TransitGatewayAttachmentClient = &fakeTransitGatewayAttachmentClient{}
	profilePath := "/orgs/default/projects/project-quality/vpc-connectivity-profiles/system"
	nc := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
		NSXProject: "/orgs/default/projects/project-quality",
	}}
	profile := model.VpcConnectivityProfile{TransitGatewayPath: common.String("/orgs/default/projects/project-quality/transit-gateways/tgw")}
	patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{
		{Values: gomonkey.Params{model.VpcConnectivityProfile{}, errors.New("transient NSX error")}, Times: 1},
		{Values: gomonkey.Params{profile, nil}, Times: 1},
	})
	defer patches.Reset()
	patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{{
		Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{}, nil}, Times: 1,
	}})

	_, err := service.ValidateConnectionStatus(nc, profilePath, true)
	require.Error(t, err)
	_, err = service.ValidateConnectionStatus(nc, profilePath, true)
	require.NoError(t, err)
}

func TestValidateConnectionStatusScopesProjectLookupToDistributedGateways(t *testing.T) {
	service, _, _, _, _ := createService(t)
	service.NSXClient.VPCConnectivityProfilesClient = &fakeVPCConnectivityProfilesClient{}
	service.NSXClient.TransitGatewayAttachmentClient = &fakeTransitGatewayAttachmentClient{}
	profilePath := "/orgs/default/projects/project-quality/vpc-connectivity-profiles/system"
	nc := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
		NSXProject: "/orgs/default/projects/project-quality",
	}}
	profile := model.VpcConnectivityProfile{
		TransitGatewayPath: common.String("/orgs/default/projects/project-quality/transit-gateways/tgw"),
		ServiceGateway:     &model.VpcServiceGatewayConfig{Enable: common.Bool(true)},
	}
	patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{profile, nil}, Times: 3,
	}})
	defer patches.Reset()
	patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{
		{Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{Results: []model.TransitGatewayAttachment{
			{ConnectionPath: common.String("/infra/gateway-connections/connection")},
		}}, nil}, Times: 1},
		{Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{Results: []model.TransitGatewayAttachment{
			{ConnectionPath: common.String("/infra/distributed-vlan-connections/connection")},
		}}, nil}, Times: 2},
	})

	calls := 0
	projectErr := errors.New("transient Project API error")
	service.NSXClient.ProjectClient = fakeProjectsClient{err: projectErr, calls: &calls}

	ctgw, err := service.ValidateConnectionStatus(nc, profilePath, false)
	require.NoError(t, err)
	require.Equal(t, newVPCConnectionStatus(), ctgw)
	require.Zero(t, calls)

	first, err := service.ValidateConnectionStatus(nc, profilePath, true)
	require.NoError(t, err)
	require.True(t, first.DistributedConnectionReady)
	require.False(t, first.GatewayConnectionReady)
	require.False(t, first.ServiceClusterReady)
	require.Zero(t, calls)
	_, cached := service.distributedConnectionReadyCache.Load(profilePath)
	require.True(t, cached)

	strict, err := service.ValidateConnectionStatus(nc, profilePath, false)
	require.ErrorIs(t, err, projectErr)
	require.True(t, strict.DistributedConnectionReady)
	require.False(t, strict.ServiceClusterReady)
	require.Equal(t, 1, calls)
}

func TestValidateConnectionStatusDoesNotCacheServiceGatewayStatus(t *testing.T) {
	service, _, _, _, _ := createService(t)
	service.NSXClient.VPCConnectivityProfilesClient = &fakeVPCConnectivityProfilesClient{}
	service.NSXClient.TransitGatewayAttachmentClient = &fakeTransitGatewayAttachmentClient{}
	profilePath := "/orgs/default/projects/project-quality/vpc-connectivity-profiles/system"
	nc := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{
		NSXProject: "/orgs/default/projects/project-quality",
	}}
	profile := model.VpcConnectivityProfile{
		TransitGatewayPath: common.String("/orgs/default/projects/project-quality/transit-gateways/tgw"),
		ServiceGateway: &model.VpcServiceGatewayConfig{
			Enable:           common.Bool(true),
			EdgeClusterPaths: []string{"/infra/sites/default/enforcement-points/default/edge-clusters/edge-cluster"},
		},
	}
	patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{profile, nil}, Times: 2,
	}})
	defer patches.Reset()
	patches.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.TransitGatewayAttachmentClient), "List", []gomonkey.OutputCell{
		{Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{Results: []model.TransitGatewayAttachment{{ConnectionPath: common.String("/infra/distributed-vlan-connections/connection")}}}, nil}, Times: 1},
		{Values: gomonkey.Params{model.TransitGatewayAttachmentListResult{}, nil}, Times: 1},
	})

	first, err := service.ValidateConnectionStatus(nc, profilePath, true)
	require.NoError(t, err)
	require.True(t, first.DistributedConnectionReady)
	second, err := service.ValidateConnectionStatus(nc, profilePath, true)
	require.NoError(t, err)
	require.False(t, second.DistributedConnectionReady)
}

func TestIsLBProviderChanged(t *testing.T) {
	vpcService := &VPCService{
		// Initialize any necessary fields or dependencies here
		LbsStore: &LBSStore{}, // Mock or use a fake implementation of LbsStore
	}

	tests := []struct {
		name        string
		prepareFunc func(*testing.T, *VPCService) *gomonkey.Patches
		existingVPC *model.Vpc
		lbProvider  LBProvider
		expected    bool
	}{
		{
			name:        "Nil existingVPC",
			existingVPC: nil,
			lbProvider:  AVILB,
			expected:    false,
		},
		{
			name: "AVILB with Enabled false",
			existingVPC: &model.Vpc{
				LoadBalancerVpcEndpoint: &model.LoadBalancerVPCEndpoint{
					Enabled: common.Bool(false),
				},
			},
			lbProvider: AVILB,
			expected:   true,
		},
		{
			name: "AVILB with Enabled true",
			existingVPC: &model.Vpc{
				LoadBalancerVpcEndpoint: &model.LoadBalancerVPCEndpoint{
					Enabled: common.Bool(true),
				},
			},
			lbProvider: AVILB,
			expected:   false,
		},
		{
			name: "AVILB with Enabled nil",
			existingVPC: &model.Vpc{
				LoadBalancerVpcEndpoint: &model.LoadBalancerVPCEndpoint{
					Enabled: nil,
				},
			},
			lbProvider: AVILB,
			expected:   true,
		},
		{
			name: "NSXLB with nil Lbs",
			existingVPC: &model.Vpc{
				Path: common.String("/fake/path"),
			},
			lbProvider: NSXLB,
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				return gomonkey.ApplyMethod(reflect.TypeOf(service.LbsStore), "GetByKey", func(_ *LBSStore, _ string) *model.LBService {
					return nil
				})
			},
			expected: true,
		},
		{
			name: "NSXLB with non-nil Lbs",
			existingVPC: &model.Vpc{
				Path: common.String("/fake/path"),
			},
			lbProvider: NSXLB,
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				return gomonkey.ApplyMethod(reflect.TypeOf(service.LbsStore), "GetByKey", func(_ *LBSStore, _ string) *model.LBService {
					return &model.LBService{
						Path: common.String("/fake/path"),
					}
				})
			},
			expected: false,
		},
		{
			name: "Nil LoadBalancerVpcEndpoint",
			existingVPC: &model.Vpc{
				Path: common.String("/fake/path"),
			},
			lbProvider: AVILB,
			expected:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc(t, vpcService)
				defer patches.Reset()
			}
			result := vpcService.IsLBProviderChanged(tt.existingVPC, tt.lbProvider)
			assert.Equal(t, tt.expected, result)
		})
	}
}

type mockStateClientSetup func(client *mock_stateclient.MockStateClient)

func TestGetNetworkStackFromTGW(t *testing.T) {
	service, _, _, _, mockStateClient := createService(t)

	full := "FULL_STACK_VPC"
	vlan := "VLAN_BACKED_VPC"

	tests := []struct {
		name             string
		mockExpectations mockStateClientSetup
		expectStack      v1alpha1.NetworkStackType
		expectErrLike    string
		profile          *model.VpcConnectivityProfile
	}{
		{
			name: "full stack returned",
			mockExpectations: func(client *mock_stateclient.MockStateClient) {
				// Use EXPECT() to set up the method call and return value
				client.EXPECT().
					Get(gomock.Any(), gomock.Any(), gomock.Any(), nil, nil).     // Expect a call to the 'Get' method
					Return(model.TransitGatewayState{NetworkStack: &full}, nil). // Return a mock response model and no error
					Times(1)                                                     // Expect this call exactly once
			},
			expectStack: v1alpha1.FullStackVPC,
			profile: &model.VpcConnectivityProfile{
				ParentPath:         common.String("/orgs/default/projects/project"),
				TransitGatewayPath: common.String("/orgs/default/projects/project/transit-gateways/tg1"),
			},
		},
		{
			name: "vlan backed returned",
			mockExpectations: func(client *mock_stateclient.MockStateClient) {
				// Use EXPECT() to set up the method call and return value
				client.EXPECT().
					Get(gomock.Any(), gomock.Any(), gomock.Any(), nil, nil).     // Expect a call to the 'Get' method
					Return(model.TransitGatewayState{NetworkStack: &vlan}, nil). // Return a mock response model and no error
					Times(1)                                                     // Expect this call exactly once
			},
			expectStack: v1alpha1.VLANBackedVPC,
			profile: &model.VpcConnectivityProfile{
				ParentPath:         common.String("/orgs/default/projects/project"),
				TransitGatewayPath: common.String("/orgs/default/projects/project/transit-gateways/tg1"),
			},
		},
		{
			name: "nsx client error propagated",
			mockExpectations: func(client *mock_stateclient.MockStateClient) {
				// Use EXPECT() to set up the method call and return value
				client.EXPECT().
					Get(gomock.Any(), gomock.Any(), gomock.Any(), nil, nil).            // Expect a call to the 'Get' method
					Return(model.TransitGatewayState{}, fmt.Errorf("backend failure")). // Return a mock response model and no error
					Times(1)                                                            // Expect this call exactly once
			},
			expectErrLike: "backend failure",
			profile: &model.VpcConnectivityProfile{
				ParentPath:         common.String("/orgs/default/projects/project"),
				TransitGatewayPath: common.String("/orgs/default/projects/project/transit-gateways/tg1"),
			},
		},
		{
			name:             "profile is nil",
			expectErrLike:    "profile or its parent path is nil",
			mockExpectations: func(client *mock_stateclient.MockStateClient) {},
			profile:          nil,
		},
		{
			name:             "TGW path is nil",
			expectErrLike:    "profile.TransitGatewayPath is nil",
			mockExpectations: func(client *mock_stateclient.MockStateClient) {},
			profile: &model.VpcConnectivityProfile{
				ParentPath:         common.String("/orgs/default/"),
				TransitGatewayPath: nil,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// set the fake client
			tc.mockExpectations(mockStateClient)
			stack, err := service.GetNetworkStackFromTGW(tc.profile)
			if tc.expectErrLike != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectErrLike)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expectStack, stack)
			}
		})
	}
}

func TestGetNetworkStackFromVPCPath(t *testing.T) {
	vpcService := &VPCService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				Cluster:        &nsx.Cluster{},
				VPCStateClient: &fakeStateClient{},
			},
		},
	}

	tests := []struct {
		name                string
		prepareFunc         func(*testing.T, *VPCService) *gomonkey.Patches
		expectErr           bool
		vpcPath             string
		expectNetworkStatck v1alpha1.NetworkStackType
	}{
		{
			name:      "error when parse the path",
			vpcPath:   "/orgs/default/projects",
			expectErr: true,
		},
		{
			name: "fail to get the state",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(&fakeStateClient{}), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.VpcState{},
						errors.New("failed to get the state"),
					},
					Times: 1,
				}})
				return patches
			},
			vpcPath:   "/orgs/default/projects/project-quality/vpcs/vpc-12345",
			expectErr: true,
		},
		{
			name: "full stack vpc",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(&fakeStateClient{}), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.VpcState{NetworkStack: common.String(model.TransitGatewayState_NETWORK_STACK_FULL_STACK_VPC)},
						nil,
					},
					Times: 1,
				}})
				return patches
			},
			vpcPath:             "/orgs/default/projects/project-quality/vpcs/vpc-12345",
			expectErr:           false,
			expectNetworkStatck: v1alpha1.FullStackVPC,
		},
		{
			name: "vlan back vpc",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(&fakeStateClient{}), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.VpcState{NetworkStack: common.String(model.TransitGatewayState_NETWORK_STACK_VLAN_BACKED_VPC)},
						nil,
					},
					Times: 1,
				}})
				return patches
			},
			vpcPath:             "/orgs/default/projects/project-quality/vpcs/vpc-12345",
			expectErr:           false,
			expectNetworkStatck: v1alpha1.VLANBackedVPC,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc(t, vpcService)
				defer patches.Reset()
			}
			networkStack, err := vpcService.GetNetworkStackFromVPCPath(tt.vpcPath)
			if tt.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectNetworkStatck, networkStack)
			}
		})
	}
}

func TestGetLBSsFromNSXByVPC(t *testing.T) {
	vpcService := &VPCService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				Cluster:      &nsx.Cluster{},
				VPCLBSClient: &fakeVPCLBSClient{},
			},
		},
	}
	vpcPath := "/orgs/default/projects/p1/vpcs/pre-vpc"

	for _, tt := range []struct {
		name          string
		prepareFunc   func(*testing.T, *VPCService) *gomonkey.Patches
		expectErr     bool
		expectLBSPath string
	}{
		{
			name: "error when listing LBS under pre-created VPC",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCLBSClient), "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.LBServiceListResult{
							Results: []model.LBService{},
						},
						fmt.Errorf("failed to list LBS under VPC"),
					},
					Times: 1,
				}})
				return patches
			},
			expectErr: true,
		}, {
			name: "no LBS exist under VPC",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCLBSClient), "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.LBServiceListResult{
							Results: []model.LBService{},
						},
						nil,
					},
					Times: 1,
				}})
				return patches
			},
			expectErr:     false,
			expectLBSPath: "",
		}, {
			name: "one LBS exists under VPC",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCLBSClient), "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.LBServiceListResult{
							Results: []model.LBService{
								{
									Path: common.String("lbs-1"),
								},
							},
						},
						nil,
					},
					Times: 1,
				}})
				return patches
			},
			expectErr:     false,
			expectLBSPath: "lbs-1",
		}, {
			name: "multiple LBS exists under VPC, return the first",
			prepareFunc: func(t *testing.T, service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCLBSClient), "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.LBServiceListResult{
							Results: []model.LBService{
								{
									Path: common.String("lbs-1"),
								}, {
									Path: common.String("lbs-2"),
								},
							},
						},
						nil,
					},
					Times: 1,
				}})
				return patches
			},
			expectErr:     false,
			expectLBSPath: "lbs-1",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc(t, vpcService)
				defer patches.Reset()
			}
			lbsPath, err := vpcService.GetLBSsFromNSXByVPC(vpcPath)
			if tt.expectErr {
				assert.NotNil(t, err)
			} else {
				assert.Equal(t, tt.expectLBSPath, lbsPath)
			}
		})
	}
}

func TestVPCService_ValidateNetworkConfig(t *testing.T) {
	service, _, _, _, _ := createService(t)
	service.NSXConfig.K8sConfig = &config.K8sConfig{}
	tests := []struct {
		name          string
		nc            v1alpha1.VPCNetworkConfiguration
		expectedError string
		networkStack  v1alpha1.NetworkStackType
		ipFamily      string
	}{
		{
			name:          "is pre-created vpc",
			nc:            v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project", VPC: "fake-path"}},
			expectedError: "",
			networkStack:  v1alpha1.FullStackVPC,
		},
		{
			name:          "auto-created vpc with nil private ips",
			nc:            v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project", VPC: "", PrivateIPs: nil}},
			expectedError: "missing private cidr",
			networkStack:  v1alpha1.FullStackVPC,
		},
		{
			name:          "auto-created vpc with empty private ips",
			nc:            v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project", VPC: "", PrivateIPs: []string{}}},
			expectedError: "missing private cidr",
			networkStack:  v1alpha1.FullStackVPC,
		},
		{
			name:          "auto-created vpc with valid private ips",
			nc:            v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project", VPC: "", PrivateIPs: []string{"1.1.1.1/16"}}},
			expectedError: "",
			networkStack:  v1alpha1.FullStackVPC,
		},
		{
			name:          "invalid nsx project",
			nc:            v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "project", VPC: "", PrivateIPs: []string{"1.1.1.1/16"}}},
			expectedError: "invalid NSXProject",
			networkStack:  v1alpha1.FullStackVPC,
		},
		{
			name:          "auto-created vpc with empty private ips and tepLess true",
			nc:            v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project", VPC: "", PrivateIPs: []string{}}},
			expectedError: "",
			networkStack:  v1alpha1.VLANBackedVPC,
		},
		{
			name:          "pre-created vpc with empty private ips and tepLess true",
			nc:            v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project", VPC: "/orgs/org/projects/project/vpcs/test-vpc-12345", PrivateIPs: []string{}}},
			expectedError: "",
			networkStack:  v1alpha1.FullStackVPC,
		},
		{
			name:          "auto-created vpc with empty private ips and ipv6",
			nc:            v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project", VPC: "", PrivateIPs: []string{}}},
			expectedError: "",
			networkStack:  v1alpha1.FullStackVPC,
			ipFamily:      "IPv6",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.ipFamily != "" {
				service.NSXConfig.K8sConfig.IPFamily = tt.ipFamily
			}
			patches := gomonkey.ApplyFunc((*VPCService).GetNetworkStackFromNC, func(s *VPCService, nc *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
				return tt.networkStack, nil
			})
			defer patches.Reset()
			err := service.ValidateNetworkConfig(&tt.nc)
			if tt.expectedError != "" {
				assert.Contains(t, err.Error(), tt.expectedError)
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func TestGetVPCNetworkConfigByNamespace(t *testing.T) {
	service, _, _, k8sClient, _ := createService(t)
	tests := []struct {
		name           string
		prepareFunc    func() *gomonkey.Patches
		expectedError  error
		expectedResult *v1alpha1.VPCNetworkConfiguration
	}{
		{
			name: "ConfigFoundError",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(fmt.Errorf("mock error"))
				patches := gomonkey.ApplyFunc((*VPCService).GetNetworkconfigNameFromNS,
					func(s *VPCService, ctx context.Context, ns string) (string, error) {
						return "config-1", nil
					})
				return patches
			},
			expectedError: fmt.Errorf("mock error"),
		},
		{
			name: "ConfigFoundSuccess",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					configCR := obj.(*v1alpha1.VPCNetworkConfiguration)
					configCR.Name = "config-1"
					configCR.Spec = v1alpha1.VPCNetworkConfigurationSpec{
						VPCConnectivityProfile: "profile",
						PrivateIPs:             []string{"10.0.0.4"},
						DefaultSubnetSize:      64,
						VPC:                    "/vpc-path",
						NSXProject:             "/orgs/org/projects/project",
					}
					return nil
				})
				patches := gomonkey.ApplyFunc((*VPCService).GetNetworkconfigNameFromNS,
					func(s *VPCService, ctx context.Context, ns string) (string, error) {
						return "config-1", nil
					})
				return patches
			},
			expectedResult: &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "config-1",
				},
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					VPCConnectivityProfile: "profile",
					PrivateIPs:             []string{"10.0.0.4"},
					DefaultSubnetSize:      64,
					VPC:                    "/vpc-path",
					NSXProject:             "/orgs/org/projects/project",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patches := tt.prepareFunc()
			defer patches.Reset()
			info, err := service.GetVPCNetworkConfigByNamespace("ns-1")
			if tt.expectedError != nil {
				assert.Equal(t, tt.expectedError, err)
			} else {
				assert.Nil(t, tt.expectedError)
				assert.Equal(t, tt.expectedResult, info)
			}
		})
	}
}

func TestSharedNamespaceNetworkConfiguration(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, tc := range []struct {
			name     string
			shared   string
			explicit string
			want     string
			wantErr  bool
		}{
			{name: "inherit system config", shared: "kube-system", want: "system"},
			{name: "explicit config retained", shared: "kube-system", explicit: "custom", want: "custom"},
			{name: "missing owner fails", shared: "missing", wantErr: true},
			{name: "ordinary namespace uses default", want: "default"},
			{name: "self reference uses default", shared: "vmware-system-net-staging", want: "default"},
		} {
			if !enabled && tc.explicit == "" {
				tc.want, tc.wantErr = "default", false
			}
			t.Run(fmt.Sprintf("enabled=%t/%s", enabled, tc.name), func(t *testing.T) {
				ns := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "vmware-system-net-staging", Annotations: map[string]string{}}}
				if tc.shared != "" {
					ns.Annotations[common.AnnotationSharedVPCNamespace] = tc.shared
				}
				if tc.explicit != "" {
					ns.Annotations[common.AnnotationVPCNetworkConfig] = tc.explicit
				}
				owner := &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", Annotations: map[string]string{common.AnnotationVPCNetworkConfig: "system"}}}
				service := &VPCService{Service: common.Service{NSXConfig: &config.NSXOperatorConfig{CoeConfig: &config.CoeConfig{EnableNetworkMigration: enabled}}, Client: fake.NewClientBuilder().WithObjects(ns, owner).Build()}}
				patches := gomonkey.ApplyMethod(service, "GetDefaultNetworkConfig", func(_ *VPCService) (*v1alpha1.VPCNetworkConfiguration, error) {
					return &v1alpha1.VPCNetworkConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "default"}}, nil
				})
				defer patches.Reset()
				name, err := service.GetNetworkconfigNameFromNS(context.Background(), ns.Name)
				if tc.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
					require.Equal(t, tc.want, name)
				}
			})
		}
	}
}

func TestVPCService_ListVPCInfo(t *testing.T) {
	service, _, _, k8sClient, _ := createService(t)
	tests := []struct {
		name            string
		prepareFunc     func() *gomonkey.Patches
		expectedResults []common.VPCResourceInfo
	}{
		{
			name: "FailedToGetNetworkConfig",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*VPCService).GetNetworkconfigNameFromNS,
					func(s *VPCService, ctx context.Context, ns string) (string, error) {
						return "", errors.New("mock error")
					})
				return patches
			},
			expectedResults: []common.VPCResourceInfo{},
		},
		{
			name: "NoDefaultNetworkConfig",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := obj.(*v1.Namespace)
					namespaceCR.Name = "test-ns"
					return nil
				})
				k8sClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil)
				return nil
			},
			expectedResults: []common.VPCResourceInfo{},
		},
		{
			name: "PrecreatedVPC",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*VPCService).GetVPCNetworkConfigByNamespace,
					func(s *VPCService, ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
						return &v1alpha1.VPCNetworkConfiguration{
							Spec: v1alpha1.VPCNetworkConfigurationSpec{
								VPC: "/orgs/org/projects/project/vpcs/vpc",
							},
						}, nil
					})
				return patches
			},
			expectedResults: []common.VPCResourceInfo{
				{
					OrgID:     "org",
					ProjectID: "project",
					VPCID:     "vpc",
					ID:        "vpc",
					ParentID:  "project",
				},
			},
		},
		{
			name: "NonPrecreatedVPC",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*VPCService).GetNetworkconfigNameFromNS,
					func(s *VPCService, ctx context.Context, ns string) (string, error) {
						return "nc-1", nil
					})
				patches.ApplyFunc((*VPCService).GetCurrentVPCsByNamespace,
					func(s *VPCService, ctx context.Context, namespace string) []*model.Vpc {
						return []*model.Vpc{
							{
								Path:       common.String("/orgs/org/projects/project/vpcs/vpc"),
								PrivateIps: []string{"10.0.0.1"},
							},
						}
					})
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(k8sapierrors.NewNotFound(v1alpha1.Resource("vpcnetworkconfiguration"), ""))
				return patches
			},
			expectedResults: []common.VPCResourceInfo{
				{
					OrgID:      "org",
					ProjectID:  "project",
					VPCID:      "vpc",
					ID:         "vpc",
					ParentID:   "project",
					PrivateIps: []string{"10.0.0.1"},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc()
				if patches != nil {
					defer patches.Reset()
				}
			}
			results := service.ListVPCInfo("test-ns")
			assert.Equal(t, len(tt.expectedResults), len(results))
			if len(tt.expectedResults) > 0 {
				assert.Equal(t, tt.expectedResults[0], results[0])
			}
		})
	}
}

func TestVPCService_GetNamespacesByNetworkconfigName(t *testing.T) {
	service, _, _, k8sClient, _ := createService(t)

	ns1 := v1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ns-1",
			Annotations: map[string]string{
				common.AnnotationVPCNetworkConfig: "fake-config",
			},
		},
	}
	ns2 := v1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ns-2",
			Annotations: map[string]string{
				common.AnnotationVPCNetworkConfig: "fake-config",
			},
		},
	}
	ns3 := v1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ns-3",
			Annotations: map[string]string{
				common.AnnotationVPCNetworkConfig: "dummy-config",
			},
		},
	}

	ns4 := v1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ns-4",
		},
	}

	tests := []struct {
		name            string
		expectedResults []string
		expectedError   string
		configName      string
	}{
		{
			name:            "OneNamespace",
			expectedResults: []string{"ns-3"},
			configName:      "dummy-config",
		},
		{
			name:            "NoNamespace",
			expectedResults: []string{},
			configName:      "non-existed",
		},
		{
			name:            "MultipleNamespace",
			expectedResults: []string{"ns-1", "ns-2"},
			configName:      "fake-config",
		},
		{
			name:            "DefaultNamespace",
			expectedResults: []string{"ns-4"},
			configName:      "default",
		},
		{
			name:          "ListError",
			configName:    "default",
			expectedError: "mock error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.expectedError != "" {
				k8sClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(fmt.Errorf("mock error"))
			} else {
				k8sClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
					a := list.(*v1.NamespaceList)
					a.Items = append(a.Items, ns1, ns2, ns3, ns4)
					return nil
				})
				k8sClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
					a := list.(*v1alpha1.VPCNetworkConfigurationList)
					a.Items = append(a.Items, v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{
							Name: "default",
							Annotations: map[string]string{
								common.AnnotationDefaultNetworkConfig: "true",
							},
						},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							NSXProject: "/orgs/org/projects/project",
						},
					})
					return nil
				})
			}
			ret, err := service.GetNamespacesByNetworkconfigName(tt.configName)
			if tt.expectedError != "" {
				assert.NotNil(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, len(tt.expectedResults), len(ret))
				if len(tt.expectedResults) != 0 {
					for _, expectedResult := range tt.expectedResults {
						assert.Contains(t, ret, expectedResult)
					}
				}
			}
		})
	}
}

func TestVPCService_DeleteVPC(t *testing.T) {
	mockVpc := "mockVpc"
	mockLb := "mockLb"
	mockConnectityPath := fmt.Sprintf("/org/default/projects/proj1/vpcs/%s/connectivity", mockVpc)
	mockLBKey := combineVPCIDAndLBSID(mockVpc, mockLb)
	service, _, _, _, _ := createService(t)
	fakeErr := errors.New("fake-errors")
	tests := []struct {
		name          string
		prepareFunc   func(*testing.T, *VPCService) *gomonkey.Patches
		LbsStore      *LBSStore
		path          string
		Lb            *model.LBService
		Vpc           *model.Vpc
		checkLBStore  bool
		checkVPCStore bool
		wantErr       bool
		want          error
	}{
		{
			name:          "parse vpc info error",
			path:          "/in/correct/path",
			Lb:            nil,
			Vpc:           nil,
			want:          nil,
			wantErr:       true,
			checkLBStore:  false,
			checkVPCStore: false,
		},
		{
			name: "delete vpc error",
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						fakeErr,
					},
					Times: 1,
				}})
				return patches
			},
			path:          "/orgs/default/projects/proj1/vpcs/mockVpc",
			Lb:            nil,
			Vpc:           nil,
			wantErr:       true,
			want:          nsxUtil.TransNSXApiError(fakeErr),
			checkLBStore:  false,
			checkVPCStore: false,
		},
		{
			name: "lb in store but vpc not",
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						nil,
					},
					Times: 1,
				}})
				return patches
			},
			path: "/orgs/default/projects/proj1/vpcs/mockVpc",
			Lb: &model.LBService{
				Id:               &mockLb,
				ConnectivityPath: &mockConnectityPath,
			},
			Vpc:           nil,
			wantErr:       false,
			want:          nil,
			checkLBStore:  true,
			checkVPCStore: false,
		},
		{
			name: "delete vpc store fail",
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						nil,
					},
					Times: 1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.VpcStore), "Apply", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						fakeErr,
					},
					Times: 1,
				}})
				return patches
			},
			Lb: &model.LBService{
				Id:               &mockLb,
				ConnectivityPath: &mockConnectityPath,
			},
			Vpc: &model.Vpc{
				Id:          &mockVpc,
				DisplayName: &mockVpc,
			},
			path:          "/orgs/default/projects/proj1/vpcs/mockVpc",
			want:          fakeErr,
			wantErr:       true,
			checkLBStore:  true,
			checkVPCStore: false,
		},
		{
			name: "happy pass",
			prepareFunc: func(_ *testing.T, service *VPCService) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethodSeq(reflect.TypeOf(service.NSXClient.VPCClient), "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						nil,
					},
					Times: 1,
				}})
				patches.ApplyMethodSeq(reflect.TypeOf(service.VpcStore), "Apply", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						nil,
					},
					Times: 1,
				}})
				return patches
			},
			Lb: &model.LBService{
				Id:               &mockLb,
				ConnectivityPath: &mockConnectityPath,
			},
			Vpc: &model.Vpc{
				Id:          &mockVpc,
				DisplayName: &mockVpc,
			},
			path:          "/orgs/default/projects/proj1/vpcs/mockVpc",
			want:          nil,
			wantErr:       false,
			checkLBStore:  true,
			checkVPCStore: true,
		},
	}
	for _, tt := range tests { //nolint:govet
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc(t, service)
				defer patches.Reset()
			}

			if tt.Lb != nil {
				service.LbsStore.Add(tt.Lb)
			}

			if tt.Vpc != nil {
				service.VpcStore.Add(tt.Vpc)
			}

			err := service.DeleteVPC(tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("VPCService.DeleteVPC() error = %v, wantErr %v", err, tt.wantErr)
			}

			if tt.want != nil {
				assert.Equal(t, err, tt.want)
			}

			if tt.checkLBStore {
				// if prepare func executed, then lb store should be empty
				lb := service.LbsStore.GetByKey(mockLBKey)
				assert.Nil(t, lb)
			}

			if tt.checkVPCStore {
				// if prepare func executed, then vpc store should be empty
				lb := service.LbsStore.GetByKey(mockLBKey)
				assert.Nil(t, lb)
			}
		})
	}
}

func TestListAllVPCsFromNSX(t *testing.T) {
	for _, tc := range []struct {
		name      string
		vpcs      []*data.StructValue
		err       error
		expVpcMap map[string]model.Vpc
	}{
		{
			name: "Failed to list VPC from NSX",
			err:  fmt.Errorf("connection issue"),
		},
		{
			name: "success",
			vpcs: []*data.StructValue{
				data.NewStructValue("",
					map[string]data.DataValue{
						"resource_type": data.NewStringValue("Vpc"),
						"id":            data.NewStringValue("vpc1"),
						"path":          data.NewStringValue("/orgs/default/projects/default/vpcs/vpc1"),
					}),
				data.NewStructValue("",
					map[string]data.DataValue{
						"resource_type": data.NewStringValue("Vpc"),
						"id":            data.NewStringValue("vpc2"),
						"path":          data.NewStringValue("/orgs/default/projects/default/vpcs/vpc2"),
					}),
			},
			expVpcMap: map[string]model.Vpc{
				"/orgs/default/projects/default/vpcs/vpc1": {
					Id:           common.String("vpc1"),
					Path:         common.String("/orgs/default/projects/default/vpcs/vpc1"),
					ResourceType: common.String("Vpc"),
				},
				"/orgs/default/projects/default/vpcs/vpc2": {
					Id:           common.String("vpc2"),
					Path:         common.String("/orgs/default/projects/default/vpcs/vpc2"),
					ResourceType: common.String("Vpc"),
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &VPCService{
				Service: common.Service{},
			}
			searchResourcePatch := gomonkey.ApplyMethod(reflect.TypeOf(&s.Service), "SearchResource",
				func(_ *common.Service, _ string, _ string, store common.Store, _ common.Filter) (uint64, error) {
					for i := range tc.vpcs {
						vpc := tc.vpcs[i]
						store.TransResourceToStore(vpc)
					}
					return uint64(len(tc.vpcs)), tc.err
				})
			defer searchResourcePatch.Reset()
			vpcMap := s.GetAllVPCsFromNSX()
			require.Equal(t, len(tc.expVpcMap), len(vpcMap))
			for k, v := range tc.expVpcMap {
				actVpc, ok := vpcMap[k]
				require.True(t, ok)
				require.Equal(t, v, actVpc)
			}
		})
	}
}

func createFakeVPCService(t *testing.T, objs []client.Object) *VPCService {
	newScheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(newScheme))
	utilruntime.Must(v1alpha1.AddToScheme(newScheme))
	fakeClient := fake.NewClientBuilder().WithScheme(newScheme).WithObjects(objs...).Build()

	mockCtrl := gomock.NewController(t)
	mockVpcClient := mocks.NewMockVpcsClient(mockCtrl)

	vpcStore := &VPCStore{ResourceStore: common.ResourceStore{
		Indexer:     cache.NewIndexer(keyFunc, cache.Indexers{}),
		BindingType: model.VpcBindingType(),
	}}

	lbsStore := &LBSStore{ResourceStore: common.ResourceStore{
		Indexer:     cache.NewIndexer(keyFunc, cache.Indexers{}),
		BindingType: model.VpcBindingType(),
	}}

	service := &VPCService{
		Service: common.Service{
			Client: fakeClient,
			NSXClient: &nsx.Client{
				VPCClient:              mockVpcClient,
				VPCLBSClient:           &fakeVPCLBSClient{},
				VpcAttachmentClient:    &fakeVPCAttachmentsClient{},
				RealizedEntitiesClient: &fakeRealizedEntitiesClient{},
			},
			NSXConfig: &config.NSXOperatorConfig{
				DefaultConfig: nil,
				CoeConfig: &config.CoeConfig{
					Cluster:          "fakeCluster",
					EnableVPCNetwork: false,
				},
			},
		},
	}
	service.VpcStore = vpcStore
	service.LbsStore = lbsStore
	return service
}

func TestVPCService_CreateOrUpdateVPC(t *testing.T) {
	fakeVPCID := "fakeVPCID"
	testCases := []struct {
		name                     string
		exitingNamespace         *v1.Namespace
		existingNetworkInfo      *v1alpha1.NetworkInfo
		existingVPCNetworkConfig *v1alpha1.VPCNetworkConfiguration
		lbProvider               LBProvider
		serviceClusterReady      bool
		prepareFunc              func(service *VPCService) *gomonkey.Patches
		expectErrStr             string
		expectVPCModel           *model.Vpc
	}{
		{
			name: "Unable to get Namespace",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Namespace: "testNamespace"},
				VPCs:       nil,
			},
			expectErrStr: "namespaces \"testNamespace\" not found",
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/default",
				},
			},
		},
		{
			name:                     "Invalid NSXProject",
			expectErrStr:             "invalid NSX project path",
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{},
		},
		{
			name: "IsPreCreatedVPC",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Namespace: "testNamespace"},
				VPCs:       nil,
			},
			exitingNamespace: &v1.Namespace{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace"},
				Spec:       v1.NamespaceSpec{},
				Status:     v1.NamespaceStatus{},
			},
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "fakeVPCNetworkConfig",
				},
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/default",
					VPC:        "/orgs/default/projects/default/vpcs/vpc3",
				},
			},
			prepareFunc: func(vpcService *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.Vpc{Id: &fakeVPCID}, nil,
					},
					Times: 1,
				}})
				return patches
			},
			expectErrStr:   "",
			expectVPCModel: &model.Vpc{Id: &fakeVPCID},
		},
		{
			name: "IsPreCreatedVPC with invalid VPC path",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Namespace: "testNamespace"},
				VPCs:       nil,
			},
			exitingNamespace: &v1.Namespace{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace"},
				Spec:       v1.NamespaceSpec{},
				Status:     v1.NamespaceStatus{},
			},
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "fakeVPCNetworkConfig",
				},
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/default",
					VPC:        "vpc3",
				},
			},
			prepareFunc: func(vpcService *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.Vpc{Id: &fakeVPCID}, nil,
					},
					Times: 1,
				}})
				return patches
			},
			expectErrStr: "invalid path",
		},
		{
			name: "IsPreCreatedVPC and GetVPCFromNSXByPath error",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Namespace: "testNamespace"},
				VPCs:       nil,
			},
			exitingNamespace: &v1.Namespace{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace"},
				Spec:       v1.NamespaceSpec{},
				Status:     v1.NamespaceStatus{},
			},
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "fakeVPCNetworkConfig",
				},
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/default",
					VPC:        "/orgs/default/projects/default/vpcs/vpc3",
				},
			},
			prepareFunc: func(vpcService *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						nil, errors.New("get VPC error"),
					},
					Times: 1,
				}})
				return patches
			},
			expectErrStr: "get VPC error",
		},
		{
			name: "Check IsSharedVPCNamespaceByNS error",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Namespace: "testNamespace"},
				VPCs:       nil,
			},
			exitingNamespace: &v1.Namespace{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace"},
				Spec:       v1.NamespaceSpec{},
				Status:     v1.NamespaceStatus{},
			},
			prepareFunc: func(vpcService *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(vpcService), "IsSharedVPCNamespaceByNS", func(_ *VPCService, ctx context.Context, _ string) (bool, error) {
					return false, errors.New("check IsSharedVPCNamespaceByNS error")
				})
				return patches
			},
			expectErrStr: "check IsSharedVPCNamespaceByNS error",
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/default",
				},
			},
		},
		{
			name: "Shared Namespace and VPC existing",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Namespace: "testNamespace"},
				VPCs:       nil,
			},
			exitingNamespace: &v1.Namespace{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace"},
				Spec:       v1.NamespaceSpec{},
				Status:     v1.NamespaceStatus{},
			},
			prepareFunc: func(vpcService *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(vpcService), "IsSharedVPCNamespaceByNS", func(_ *VPCService, ctx context.Context, _ string) (bool, error) {
					return true, nil
				})
				patches.ApplyMethod(reflect.TypeOf(vpcService), "GetCurrentVPCsByNamespace", func(_ *VPCService, ctx context.Context, _ string) []*model.Vpc {
					vpcPath := "/vpc/1"
					return []*model.Vpc{{Path: &vpcPath, Id: &fakeVPCID}}
				})
				return patches
			},
			expectVPCModel: &model.Vpc{Id: &fakeVPCID},
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/default",
				},
			},
		},
		{
			name: "is Shared Namespace but VPC not existing",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Namespace: "testNamespace"},
				VPCs:       nil,
			},
			exitingNamespace: &v1.Namespace{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace"},
				Spec:       v1.NamespaceSpec{},
				Status:     v1.NamespaceStatus{},
			},
			prepareFunc: func(vpcService *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(vpcService), "IsSharedVPCNamespaceByNS", func(_ *VPCService, ctx context.Context, _ string) (bool, error) {
					return true, nil
				})
				patches.ApplyMethod(reflect.TypeOf(vpcService), "GetCurrentVPCsByNamespace", func(_ *VPCService, ctx context.Context, _ string) []*model.Vpc {
					return []*model.Vpc{}
				})
				return patches
			},
			expectErrStr: "the shared VPC is not created yet",
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject: "/orgs/default/projects/default",
				},
			},
		},
		{
			name: "is not Shared Namespace should update the VPC",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Namespace: "testNamespace"},
				VPCs:       nil,
			},
			exitingNamespace: &v1.Namespace{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace"},
				Spec:       v1.NamespaceSpec{},
				Status: v1.NamespaceStatus{
					Conditions: []v1.NamespaceCondition{
						{
							Type:   NamespaceNetworkReady,
							Status: "True",
						},
					},
				},
			},
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "fakeVPCNetworkConfig",
				},
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject:        "/orgs/default/projects/default",
					PrivateIPs:        nil,
					DefaultSubnetSize: 0,
					VPC:               "",
				},
			},
			prepareFunc: func(vpcService *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(vpcService), "IsSharedVPCNamespaceByNS", func(_ *VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethod(reflect.TypeOf(vpcService), "GetCurrentVPCsByNamespace", func(_ *VPCService, ctx context.Context, _ string) []*model.Vpc {
					vpcPath := "/vpc/1"
					return []*model.Vpc{
						{Path: &vpcPath, Id: &fakeVPCID},
					}
				})
				return patches
			},
			expectVPCModel: &model.Vpc{Id: &fakeVPCID},
		},
		{
			name: "is not Shared Namespace should check the VPC realization",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Namespace: "testNamespace"},
				VPCs:       nil,
			},
			exitingNamespace: &v1.Namespace{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace"},
				Spec:       v1.NamespaceSpec{},
			},
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "fakeVPCNetworkConfig",
				},
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject:        "/orgs/default/projects/default",
					PrivateIPs:        nil,
					DefaultSubnetSize: 0,
					VPC:               "",
				},
			},
			prepareFunc: func(vpcService *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(vpcService), "IsSharedVPCNamespaceByNS", func(_ *VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethod(reflect.TypeOf(vpcService), "GetCurrentVPCsByNamespace", func(_ *VPCService, ctx context.Context, _ string) []*model.Vpc {
					vpcPath := "/vpc/1"
					return []*model.Vpc{
						{Path: &vpcPath, Id: &fakeVPCID},
					}
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(vpcService), "checkVPCRealizationState", func(_ *VPCService, createdVpc *model.Vpc, newVpcPath string) error {
					return nil
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(vpcService), "checkLBSRealization", func(_ *VPCService, createdLBS *model.LBService, createdVpc *model.Vpc, nc *v1alpha1.VPCNetworkConfiguration, newVpcPath string) error {
					return nil
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(vpcService), "checkVpcAttachmentRealization", func(_ *VPCService, createdAttachment *model.VpcAttachment, createdVpc *model.Vpc, nc *v1alpha1.VPCNetworkConfiguration, newVpcPath string) error {
					return nil
				})
				return patches
			},
			expectVPCModel: &model.Vpc{Id: &fakeVPCID},
		},
		{
			name: "is not Shared Namespace should create new VPC",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Namespace: "testNamespace"},
				VPCs:       nil,
			},
			exitingNamespace: &v1.Namespace{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace"},
				Spec:       v1.NamespaceSpec{},
				Status:     v1.NamespaceStatus{},
			},
			existingVPCNetworkConfig: &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "fakeVPCNetworkConfig",
				},
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject:        "/orgs/default/projects/default",
					PrivateIPs:        nil,
					DefaultSubnetSize: 0,
					VPC:               "",
				},
			},
			prepareFunc: func(vpcService *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(vpcService), "IsSharedVPCNamespaceByNS", func(_ *VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethod(reflect.TypeOf(vpcService), "GetCurrentVPCsByNamespace", func(_ *VPCService, ctx context.Context, _ string) []*model.Vpc {
					return []*model.Vpc{}
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(vpcService), "createNSXVPC", func(_ *VPCService, createdVpc *model.Vpc, nc *v1alpha1.VPCNetworkConfiguration, orgRoot *model.OrgRoot) error {
					return nil
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(vpcService), "checkVPCRealizationState", func(_ *VPCService, createdVpc *model.Vpc, newVpcPath string) error {
					return nil
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(vpcService), "checkLBSRealization", func(_ *VPCService, createdLBS *model.LBService, createdVpc *model.Vpc, nc *v1alpha1.VPCNetworkConfiguration, newVpcPath string) error {
					return nil
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(vpcService), "checkVpcAttachmentRealization", func(_ *VPCService, createdAttachment *model.VpcAttachment, createdVpc *model.Vpc, nc *v1alpha1.VPCNetworkConfiguration, newVpcPath string) error {
					return nil
				})
				vpcPath := "/vpc/1"
				patches.ApplyMethodSeq(reflect.TypeOf(vpcService.NSXClient.VPCClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{
						model.Vpc{Id: &fakeVPCID, Path: &vpcPath}, nil,
					},
					Times: 1,
				}})
				return patches
			},
			expectVPCModel: &model.Vpc{Id: &fakeVPCID},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var objs []client.Object
			if tc.exitingNamespace != nil {
				objs = append(objs, tc.exitingNamespace)
			}
			service := createFakeVPCService(t, objs)
			ctx := context.Background()

			if tc.prepareFunc != nil {
				patches := tc.prepareFunc(service)
				defer patches.Reset()
			}

			newVPCModel, err := service.CreateOrUpdateVPC(ctx, tc.existingNetworkInfo, tc.existingVPCNetworkConfig, tc.lbProvider, tc.serviceClusterReady, false)

			if tc.expectErrStr != "" {
				assert.ErrorContains(t, err, tc.expectErrStr)
			} else {
				assert.NoError(t, err)
			}

			if tc.expectVPCModel != nil {
				assert.Equal(t, *tc.expectVPCModel.Id, *newVPCModel.Id)
			}
		})
	}
}

func TestVPCService_checkVPCRealizationState(t *testing.T) {
	service := createFakeVPCService(t, []client.Object{})
	tests := []struct {
		name        string
		prepareFunc func() *gomonkey.Patches
		expectedErr string
	}{
		{
			name: "Success",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.RealizedEntitiesClient, "List",
					func(c *fakeRealizedEntitiesClient, intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
						state := model.GenericPolicyRealizedResource_STATE_REALIZED
						return model.GenericPolicyRealizedResourceListResult{
							Results: []model.GenericPolicyRealizedResource{
								{
									Id:    common.String(common.GatewayInterfaceId),
									State: &state,
								},
							},
						}, nil
					})
				return patches
			},
		},
		{
			name: "Success",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.RealizedEntitiesClient, "List",
					func(c *fakeRealizedEntitiesClient, intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
						return model.GenericPolicyRealizedResourceListResult{
							Results: []model.GenericPolicyRealizedResource{
								{
									Id:    common.String(common.GatewayInterfaceId),
									State: common.String(model.GenericPolicyRealizedResource_STATE_REALIZED),
								},
							},
						}, nil
					})
				return patches
			},
		},
		{
			name: "RealizedFailure",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.RealizedEntitiesClient, "List",
					func(c *fakeRealizedEntitiesClient, intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
						return model.GenericPolicyRealizedResourceListResult{
							Results: []model.GenericPolicyRealizedResource{
								{
									Id:    common.String(common.GatewayInterfaceId),
									State: common.String(model.GenericPolicyRealizedResource_STATE_ERROR),
								},
							},
						}, nil
					})
				patches.ApplyMethod(service, "DeleteVPC", func(s *VPCService, path string) error {
					return nil
				})
				return patches
			},
			expectedErr: "realized with errors",
		},
		{
			name: "DeleteFailure",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.RealizedEntitiesClient, "List",
					func(c *fakeRealizedEntitiesClient, intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
						return model.GenericPolicyRealizedResourceListResult{
							Results: []model.GenericPolicyRealizedResource{
								{
									Id:    common.String(common.GatewayInterfaceId),
									State: common.String(model.GenericPolicyRealizedResource_STATE_ERROR),
								},
							},
						}, nil
					})
				patches.ApplyMethod(service, "DeleteVPC", func(s *VPCService, path string) error {
					return fmt.Errorf("mocked deletion error")
				})
				return patches
			},
			expectedErr: "mocked deletion error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc()
				defer patches.Reset()
			}
			err := service.checkVPCRealizationState(&model.Vpc{Id: common.String("vpc-1")}, "/vpc-path")
			if tt.expectedErr != "" {
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func TestVPCService_checkLBSRealization(t *testing.T) {
	service := createFakeVPCService(t, []client.Object{})
	tests := []struct {
		name        string
		prepareFunc func() *gomonkey.Patches
		expectedErr string
		nc          *v1alpha1.VPCNetworkConfiguration
	}{
		{
			name:        "InvalidNetworkConfig",
			expectedErr: "invalid NSX project path",
			nc:          &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: ""}},
		},
		{
			name: "GetFailure",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.VPCLBSClient, "Get",
					func(c *fakeVPCLBSClient, orgIdParam string, projectIdParam string, vpcIdParam string, vpcLbIdParam string) (model.LBService, error) {
						return model.LBService{}, nil
					})
				return patches
			},
			expectedErr: "ConnectivityPath in LBS is empty",
			nc:          &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project"}},
		},
		{
			name: "Success",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.VPCLBSClient, "Get",
					func(c *fakeVPCLBSClient, orgIdParam string, projectIdParam string, vpcIdParam string, vpcLbIdParam string) (model.LBService, error) {
						return model.LBService{Path: common.String("/lbs-path"), ConnectivityPath: common.String("/connectivity-path")}, nil
					})
				patches.ApplyMethod(service.NSXClient.RealizedEntitiesClient, "List",
					func(c *fakeRealizedEntitiesClient, intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
						return model.GenericPolicyRealizedResourceListResult{
							Results: []model.GenericPolicyRealizedResource{
								{
									State: common.String(model.GenericPolicyRealizedResource_STATE_REALIZED),
								},
							},
						}, nil
					})
				return patches
			},
			nc: &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project"}},
		},
		{
			name: "RealizedFailure",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.VPCLBSClient, "Get",
					func(c *fakeVPCLBSClient, orgIdParam string, projectIdParam string, vpcIdParam string, vpcLbIdParam string) (model.LBService, error) {
						return model.LBService{Path: common.String("/lbs-path"), ConnectivityPath: common.String("/connectivity-path")}, nil
					})
				patches.ApplyMethod(service.NSXClient.RealizedEntitiesClient, "List",
					func(c *fakeRealizedEntitiesClient, intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
						return model.GenericPolicyRealizedResourceListResult{
							Results: []model.GenericPolicyRealizedResource{
								{
									State: common.String(model.GenericPolicyRealizedResource_STATE_ERROR),
								},
							},
						}, nil
					})
				patches.ApplyMethod(service, "DeleteVPC", func(s *VPCService, path string) error {
					return nil
				})
				return patches
			},
			expectedErr: "realized with errors",
			nc:          &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project"}},
		},
		{
			name: "RealizedFailure",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.VPCLBSClient, "Get",
					func(c *fakeVPCLBSClient, orgIdParam string, projectIdParam string, vpcIdParam string, vpcLbIdParam string) (model.LBService, error) {
						return model.LBService{Path: common.String("/lbs-path"), ConnectivityPath: common.String("/connectivity-path")}, nil
					})
				patches.ApplyMethod(service.NSXClient.RealizedEntitiesClient, "List",
					func(c *fakeRealizedEntitiesClient, intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
						return model.GenericPolicyRealizedResourceListResult{
							Results: []model.GenericPolicyRealizedResource{
								{
									State: common.String(model.GenericPolicyRealizedResource_STATE_ERROR),
								},
							},
						}, nil
					})
				patches.ApplyMethod(service, "DeleteVPC", func(s *VPCService, path string) error {
					return fmt.Errorf("mocked deletion error")
				})
				return patches
			},
			expectedErr: "mocked deletion error",
			nc:          &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc()
				defer patches.Reset()
			}
			err := service.checkLBSRealization(
				&model.LBService{Id: common.String("lbs-1")},
				&model.Vpc{Id: common.String("vpc-1")},
				tt.nc,
				"/vpc-path",
			)
			if tt.expectedErr != "" {
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

func TestVPCService_checkVpcAttachmentRealization(t *testing.T) {
	service := createFakeVPCService(t, []client.Object{})
	tests := []struct {
		name        string
		prepareFunc func() *gomonkey.Patches
		expectedErr string
		nc          *v1alpha1.VPCNetworkConfiguration
	}{
		{
			name:        "InvalidNetworkConfig",
			expectedErr: "invalid NSX project path",
			nc:          &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: ""}},
		},
		{
			name: "GetFailure",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.VpcAttachmentClient, "Get",
					func(c *fakeVPCAttachmentsClient, orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string) (model.VpcAttachment, error) {
						return model.VpcAttachment{}, nil
					})
				return patches
			},
			expectedErr: "VpcConnectivityProfile in VPCAttachment is empty",
			nc:          &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project"}},
		},
		{
			name: "Success",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.VpcAttachmentClient, "Get",
					func(c *fakeVPCAttachmentsClient, orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string) (model.VpcAttachment, error) {
						return model.VpcAttachment{Path: common.String("/attachment-path"), VpcConnectivityProfile: common.String("/connectivity-path")}, nil
					})
				patches.ApplyMethod(service.NSXClient.RealizedEntitiesClient, "List",
					func(c *fakeRealizedEntitiesClient, intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
						return model.GenericPolicyRealizedResourceListResult{
							Results: []model.GenericPolicyRealizedResource{
								{
									State: common.String(model.GenericPolicyRealizedResource_STATE_REALIZED),
								},
							},
						}, nil
					})
				return patches
			},
			nc: &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project"}},
		},
		{
			name: "RealizedFailure",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.VpcAttachmentClient, "Get",
					func(c *fakeVPCAttachmentsClient, orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string) (model.VpcAttachment, error) {
						return model.VpcAttachment{Path: common.String("/attachment-path"), VpcConnectivityProfile: common.String("/connectivity-path")}, nil
					})
				patches.ApplyMethod(service.NSXClient.RealizedEntitiesClient, "List",
					func(c *fakeRealizedEntitiesClient, intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
						return model.GenericPolicyRealizedResourceListResult{
							Results: []model.GenericPolicyRealizedResource{
								{
									State: common.String(model.GenericPolicyRealizedResource_STATE_ERROR),
								},
							},
						}, nil
					})
				patches.ApplyMethod(service, "DeleteVPC", func(s *VPCService, path string) error {
					return nil
				})
				return patches
			},
			expectedErr: "realized with errors",
			nc:          &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project"}},
		},
		{
			name: "RealizedFailure",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(service.NSXClient.VpcAttachmentClient, "Get",
					func(c *fakeVPCAttachmentsClient, orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string) (model.VpcAttachment, error) {
						return model.VpcAttachment{Path: common.String("/attachment-path"), VpcConnectivityProfile: common.String("/connectivity-path")}, nil
					})
				patches.ApplyMethod(service.NSXClient.RealizedEntitiesClient, "List",
					func(c *fakeRealizedEntitiesClient, intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
						return model.GenericPolicyRealizedResourceListResult{
							Results: []model.GenericPolicyRealizedResource{
								{
									State: common.String(model.GenericPolicyRealizedResource_STATE_ERROR),
								},
							},
						}, nil
					})
				patches.ApplyMethod(service, "DeleteVPC", func(s *VPCService, path string) error {
					return fmt.Errorf("mocked deletion error")
				})
				return patches
			},
			expectedErr: "mocked deletion error",
			nc:          &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/org/projects/project"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc()
				defer patches.Reset()
			}
			err := service.checkVpcAttachmentRealization(
				&model.VpcAttachment{Id: common.String("attachment-1")},
				&model.Vpc{Id: common.String("vpc-1")},
				tt.nc,
				"/vpc-path",
			)
			if tt.expectedErr != "" {
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
			}
		})
	}
}

type fakeOrgRootClient struct{}

func (f fakeOrgRootClient) Get(basePathParam *string, filterParam *string, typeFilterParam *string) (model.OrgRoot, error) {
	return model.OrgRoot{}, nil
}

func (f fakeOrgRootClient) Patch(orgRootParam model.OrgRoot, enforceRevisionCheckParam *bool) error {
	return nil
}

type fakeRealizedEntitiesClient struct{}

func (f fakeRealizedEntitiesClient) List(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
	state := model.GenericPolicyRealizedResource_STATE_REALIZED
	return model.GenericPolicyRealizedResourceListResult{Results: []model.GenericPolicyRealizedResource{{State: &state}}}, nil
}

func TestInitializeVPC(t *testing.T) {
	newScheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(newScheme))
	utilruntime.Must(v1alpha1.AddToScheme(newScheme))
	fakeClient := fake.NewClientBuilder().WithScheme(newScheme).Build()
	commonService := common.Service{
		Client: fakeClient,
		NSXClient: &nsx.Client{
			OrgRootClient:          &fakeOrgRootClient{},
			QueryClient:            &fakeQueryClient{},
			RealizedEntitiesClient: &fakeRealizedEntitiesClient{},
			NsxConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
		NSXConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}
	testCases := []struct {
		name                string
		prepareFunc         func() *gomonkey.Patches
		expectVPCGetByIndex int
		expectAllVPCNum     int
		searchKey           string
		wantErr             bool
	}{
		{
			name: "InitializeVPC with NSX VPC",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeQueryClient{}), "List", func(_ *fakeQueryClient, _ string, _ *string, _ *string, _ *int64, _ *bool, _ *string) (model.SearchResponse, error) {
					cursor := "1"
					resultCount := int64(1)
					return model.SearchResponse{
						Results: []*data.StructValue{data.NewStructValue("",
							map[string]data.DataValue{
								"resource_type":     data.NewStringValue("Vpc"),
								"id":                data.NewStringValue("vpc1"),
								"display_name":      data.NewStringValue("vpc1_ab1cd"),
								"path":              data.NewStringValue("/orgs/default/projects/default/vpcs/vpc1"),
								"connectivity_path": data.NewStringValue("/orgs/default/projects/project-quality/vpc-connectivity-profiles/default"),
							})},
						Cursor: &cursor, ResultCount: &resultCount,
					}, nil
				})
				return patches
			},
			expectVPCGetByIndex: 0,
			expectAllVPCNum:     1,
			searchKey:           "",
			wantErr:             false,
		},
		{
			name: "InitializeVPC with error",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeQueryClient{}), "List", func(_ *fakeQueryClient, _ string, _ *string, _ *string, _ *int64, _ *bool, _ *string) (model.SearchResponse, error) {
					return model.SearchResponse{}, fmt.Errorf("mock error")
				})
				return patches
			},
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.prepareFunc != nil {
				patches := tc.prepareFunc()
				defer patches.Reset()
			}
			service, err := InitializeVPC(commonService)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			res := service.GetVPCsByNamespace(tc.searchKey)
			assert.Equal(t, tc.expectVPCGetByIndex, len(res))
			allVPCs := service.ListVPC()
			assert.Equal(t, tc.expectAllVPCNum, len(allVPCs))
		})
	}
}

func TestGetNSXLBSNATIP(t *testing.T) {
	var fakeIPAddressAllocationClientInstance fakeIPAddressAllocationClient
	vpcService := &VPCService{
		Service: common.Service{
			NSXConfig: &config.NSXOperatorConfig{
				NsxConfig: &config.NsxConfig{
					UseAVILoadBalancer: false,
					UseNSXLoadBalancer: ptr.To(true),
				},
			},
			NSXClient: &nsx.Client{
				Cluster:                   &nsx.Cluster{},
				IPAddressAllocationClient: &fakeIPAddressAllocationClientInstance,
			},
		},
		LbsStore: &LBSStore{ResourceStore: common.ResourceStore{
			Indexer:     cache.NewIndexer(keyFunc, cache.Indexers{}),
			BindingType: model.LBServiceBindingType(),
		}},
	}

	vpc1 := model.Vpc{
		DisplayName: &vpcName1,
		Id:          &vpcID1,
		Path:        ptr.To("/orgs/default/projects/project-quality/vpcs/ns-vpc-uid-1"),
	}

	testCases := []struct {
		name         string
		vpc          model.Vpc
		isTepLess    bool
		prepareFuncs func() *gomonkey.Patches
		wantObj      []string
		wantErr      string
	}{
		{
			name:    "non-TEP-less IPv4-only",
			vpc:     vpc1,
			wantObj: []string{"100.64.0.3"},
			prepareFuncs: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*realizestate.RealizeStateService).GetPolicyInterfaceIPs,
					func(_ *realizestate.RealizeStateService, _ string) ([]string, error) {
						return []string{"100.64.0.3"}, nil
					})
				return patches
			},
		},
		{
			name:    "non-TEP-less dual-stack",
			vpc:     vpc1,
			wantObj: []string{"100.64.0.3", "2001:db8::1"},
			prepareFuncs: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*realizestate.RealizeStateService).GetPolicyInterfaceIPs,
					func(_ *realizestate.RealizeStateService, _ string) ([]string, error) {
						return []string{"100.64.0.3", "2001:db8::1"}, nil
					})
				return patches
			},
		},
		{
			name:    "non-TEP-less IPv6-only",
			vpc:     vpc1,
			wantObj: []string{"2001:db8::1"},
			prepareFuncs: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*realizestate.RealizeStateService).GetPolicyInterfaceIPs,
					func(_ *realizestate.RealizeStateService, _ string) ([]string, error) {
						return []string{"2001:db8::1"}, nil
					})
				return patches
			},
		},
		{
			name: "non-TEP-less uplink port IP not found error",
			vpc:  vpc1,
			prepareFuncs: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*realizestate.RealizeStateService).GetPolicyInterfaceIPs,
					func(_ *realizestate.RealizeStateService, _ string) ([]string, error) {
						return nil, fmt.Errorf("fake-vpc tier1 uplink port IP not found")
					})
				return patches
			},
			wantErr: "tier1 uplink port IP not found",
		},
		{
			name:      "TEP-less VPC IPv4-only (IPv6 allocation not found)",
			vpc:       vpc1,
			isTepLess: true,
			wantObj:   []string{"100.64.0.5"},
			prepareFuncs: func() *gomonkey.Patches {
				callCount := 0
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeIPAddressAllocationClientInstance), "Get",
					func(_ *fakeIPAddressAllocationClient, _, _, _ string) (model.VpcIpAddressAllocation, error) {
						callCount++
						if callCount == 1 {
							return model.VpcIpAddressAllocation{AllocationIps: ptr.To("100.64.0.5")}, nil
						}
						return model.VpcIpAddressAllocation{}, nsxUtil.NewNSXApiError(nil, stderrors.ErrorType_NOT_FOUND)
					})
				return patches
			},
		},
		{
			name:      "TEP-less VPC dual-stack (IPv4 and IPv6)",
			vpc:       vpc1,
			isTepLess: true,
			wantObj:   []string{"100.64.0.5", "2001:db8::5"},
			prepareFuncs: func() *gomonkey.Patches {
				callCount := 0
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeIPAddressAllocationClientInstance), "Get",
					func(_ *fakeIPAddressAllocationClient, _, _, _ string) (model.VpcIpAddressAllocation, error) {
						callCount++
						if callCount == 1 {
							return model.VpcIpAddressAllocation{AllocationIps: ptr.To("100.64.0.5")}, nil
						}
						return model.VpcIpAddressAllocation{AllocationIps: ptr.To("2001:db8::5")}, nil
					})
				return patches
			},
		},
		{
			name:      "TEP-less VPC IPv6-only (IPv4 allocation not found)",
			vpc:       vpc1,
			isTepLess: true,
			wantObj:   []string{"2001:db8::5"},
			prepareFuncs: func() *gomonkey.Patches {
				callCount := 0
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeIPAddressAllocationClientInstance), "Get",
					func(_ *fakeIPAddressAllocationClient, _, _, _ string) (model.VpcIpAddressAllocation, error) {
						callCount++
						if callCount == 1 {
							return model.VpcIpAddressAllocation{}, nsxUtil.NewNSXApiError(nil, stderrors.ErrorType_NOT_FOUND)
						}
						return model.VpcIpAddressAllocation{AllocationIps: ptr.To("2001:db8::5")}, nil
					})
				return patches
			},
		},
		{
			name:      "TEP-less VPC both allocations not found",
			vpc:       vpc1,
			isTepLess: true,
			prepareFuncs: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeIPAddressAllocationClientInstance), "Get",
					func(_ *fakeIPAddressAllocationClient, _, _, _ string) (model.VpcIpAddressAllocation, error) {
						return model.VpcIpAddressAllocation{}, nsxUtil.NewNSXApiError(nil, stderrors.ErrorType_NOT_FOUND)
					})
				return patches
			},
			wantErr: "no VPC service IP found for TEP-less VPC",
		},
		{
			name:      "TEP-less VPC IPAddressAllocation hard error",
			vpc:       vpc1,
			isTepLess: true,
			prepareFuncs: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeIPAddressAllocationClientInstance), "Get",
					func(_ *fakeIPAddressAllocationClient, _, _, _ string) (model.VpcIpAddressAllocation, error) {
						return model.VpcIpAddressAllocation{}, fmt.Errorf("IPAddressAllocation get failed")
					})
				return patches
			},
			wantErr: "IPAddressAllocation get failed",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			if testCase.prepareFuncs != nil {
				patches := testCase.prepareFuncs()
				defer patches.Reset()
			}

			got, err := vpcService.GetNSXLBSNATIP(testCase.vpc, "", testCase.isTepLess)
			if testCase.wantErr != "" {
				assert.ErrorContains(t, err, testCase.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, testCase.wantObj, got)
			}
		})
	}
}

func TestGetNamespacesWithPreCreatedVPCs(t *testing.T) {
	objs := []client.Object{
		&v1alpha1.VPCNetworkConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: "vpc-config-1"},
			Spec:       v1alpha1.VPCNetworkConfigurationSpec{VPC: "vpc-path"},
		},
		&v1alpha1.VPCNetworkConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: "vpc-config-2"},
		},
		&v1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ns-1",
				Annotations: map[string]string{common.AnnotationVPCNetworkConfig: "vpc-config-1"},
			},
		},
		&v1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "ns-2",
				Annotations: map[string]string{common.AnnotationVPCNetworkConfig: "vpc-config-1"},
			},
		},
	}

	service := createFakeVPCService(t, objs)
	nsVpcMap, err := service.GetNamespacesWithPreCreatedVPCs()

	assert.Nil(t, err)
	assert.Equal(t, "vpc-path", nsVpcMap["ns-1"])
	assert.Equal(t, "vpc-path", nsVpcMap["ns-2"])
}

func Test_isNamespaceReady(t *testing.T) {
	nsReady := &v1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ns-1",
		},
		Status: v1.NamespaceStatus{
			Conditions: []v1.NamespaceCondition{
				{
					Type:   NamespaceNetworkReady,
					Status: "True",
				},
			},
		},
	}
	assert.True(t, isNamespaceReady(nsReady))

	nsUnready := &v1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ns-2",
		},
		Status: v1.NamespaceStatus{
			Conditions: []v1.NamespaceCondition{
				{
					Type:   NamespaceNetworkReady,
					Status: "False",
				},
			},
		},
	}
	assert.False(t, isNamespaceReady(nsUnready))
}

func TestIsDefaultNSXProject(t *testing.T) {
	tests := []struct {
		name           string
		orgID          string
		projectID      string
		httpGetResp    map[string]interface{}
		httpGetErr     error
		expectedResult bool
		expectedErr    bool
	}{
		{
			name:           "project is default",
			orgID:          "default",
			projectID:      "default",
			httpGetResp:    map[string]interface{}{"default": true, "id": "default"},
			expectedResult: true,
		},
		{
			name:           "project is not default",
			orgID:          "default",
			projectID:      "customer-project",
			httpGetResp:    map[string]interface{}{"default": false, "id": "customer-project"},
			expectedResult: false,
		},
		{
			name:           "response missing default field",
			orgID:          "default",
			projectID:      "some-project",
			httpGetResp:    map[string]interface{}{"id": "some-project"},
			expectedResult: false,
		},
		{
			name:        "HTTP error",
			orgID:       "default",
			projectID:   "default",
			httpGetErr:  fmt.Errorf("connection refused"),
			expectedErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, _, _, _, _ := createService(t)
			service.NSXClient.Cluster = &nsx.Cluster{}
			patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.Cluster), "HttpGet",
				func(_ *nsx.Cluster, _ string) (map[string]interface{}, error) {
					return tt.httpGetResp, tt.httpGetErr
				})
			defer patches.Reset()

			result, err := service.IsDefaultNSXProject(tt.orgID, tt.projectID)
			if tt.expectedErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedResult, result)
			}
		})
	}
}

func TestGetNetworkStackFromNC(t *testing.T) {
	service, _, _, _, _ := createService(t)

	// 2. Define test cases
	tests := []struct {
		name string
		// Function to setup mock expectations before running the test
		expectStackType  v1alpha1.NetworkStackType
		prepareFunc      func(service *VPCService) *gomonkey.Patches
		expectError      bool
		expectErrMessage string
		preCreatedVPC    bool
	}{
		{
			name: "Success_ReturnsStackFromProfile",
			prepareFunc: func(service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service), "GetVpcConnectivityProfile", func(s *VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string) (*model.VpcConnectivityProfile, error) {
					return &model.VpcConnectivityProfile{}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(service), "GetNetworkStackFromTGW", func(s *VPCService, _ *model.VpcConnectivityProfile) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				return patches
			},
			expectStackType: v1alpha1.FullStackVPC,
			expectError:     false,
			preCreatedVPC:   false,
		},
		{
			name: "Failure_GetProfileError",
			prepareFunc: func(service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service), "GetVpcConnectivityProfile", func(s *VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string) (*model.VpcConnectivityProfile, error) {
					return &model.VpcConnectivityProfile{}, errors.New("get profile error")
				})
				patches.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				return patches
			},
			expectStackType: v1alpha1.FullStackVPC,
			expectError:     true,
			preCreatedVPC:   false,
		},
		{
			name: "Success_ReturnsStackFromProfile for pre-created vpc",
			prepareFunc: func(service *VPCService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service), "GetNetworkStackFromVPCPath", func(_ *VPCService, _ string) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				return patches
			},
			expectStackType: v1alpha1.FullStackVPC,
			expectError:     false,
			preCreatedVPC:   true,
		},
	}

	// 3. Run the tests
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup the specific mock expectations for this test case
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc(service)
				defer patches.Reset()
			}
			nc := &v1alpha1.VPCNetworkConfiguration{}
			if tt.preCreatedVPC {
				nc.Spec.VPC = "/orgs/default/projects/project-quality/vpcs/vpc-1"
			} else {
				nc.Spec.VPCConnectivityProfile = "/orgs/default/projects/project-quality/vpc-connectivity-profiles/profile-1"
			}
			// Run the actual function under test using the mock service instance
			resultStack, err := service.GetNetworkStackFromNC(nc)

			// Assertions
			if tt.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectErrMessage)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectStackType, resultStack)
		})
	}
}

type fakeVpcAttachmentClient struct{}

func (c *fakeVpcAttachmentClient) List(orgIdParam string, projectIdParam string, vpcIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.VpcAttachmentListResult, error) {
	return model.VpcAttachmentListResult{}, nil
}

func (c *fakeVpcAttachmentClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string) (model.VpcAttachment, error) {
	return model.VpcAttachment{}, nil
}

func (c *fakeVpcAttachmentClient) Patch(orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string, vpcAttachmentParam model.VpcAttachment) error {
	return nil
}

func (c *fakeVpcAttachmentClient) Update(orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string, vpcAttachmentParam model.VpcAttachment) (model.VpcAttachment, error) {
	return model.VpcAttachment{}, nil
}

func (c *fakeVpcAttachmentClient) Delete(orgIdParam string, projectIdParam string, vpcIdParam string, vpcAttachmentIdParam string) error {
	return nil
}

func TestNetworkInfoReconciler_GetVpcConnectivityProfilePathByVpcPath(t *testing.T) {

	tests := []struct {
		name        string
		vpcPath     string
		prepareFunc func(*testing.T, *VPCService, context.Context) *gomonkey.Patches
		want        string
		wantErr     bool
	}{
		{
			name:    "Invalid VPC Path",
			vpcPath: "/invalid/path",
			prepareFunc: func(t *testing.T, service *VPCService, ctx context.Context) *gomonkey.Patches {
				return nil
			},
			want:    "",
			wantErr: true,
		},
		{
			name:    "Failed to list VPC attachment",
			vpcPath: "/orgs/default/projects/project-quality/vpcs/fake-vpc",
			prepareFunc: func(t *testing.T, service *VPCService, ctx context.Context) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.VpcAttachmentClient), "List", func(_ *fakeVpcAttachmentClient, _ string, _ string, _ string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.VpcAttachmentListResult, error) {
					return model.VpcAttachmentListResult{}, fmt.Errorf("list error")
				})
				return patches
			},
			want:    "",
			wantErr: true,
		},
		{
			name:    "No VPC attachment found",
			vpcPath: "/orgs/default/projects/project-quality/vpcs/fake-vpc",
			prepareFunc: func(t *testing.T, service *VPCService, ctx context.Context) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.VpcAttachmentClient), "List", func(_ *fakeVpcAttachmentClient, _ string, _ string, _ string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.VpcAttachmentListResult, error) {
					return model.VpcAttachmentListResult{Results: []model.VpcAttachment{}}, nil
				})
				return patches
			},
			want:    "",
			wantErr: false,
		},
		{
			name:    "Successful VPC attachment retrieval",
			vpcPath: "/orgs/default/projects/project-quality/vpcs/fake-vpc",
			prepareFunc: func(t *testing.T, service *VPCService, ctx context.Context) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.VpcAttachmentClient), "List", func(_ *fakeVpcAttachmentClient, _ string, _ string, _ string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.VpcAttachmentListResult, error) {
					return model.VpcAttachmentListResult{
						Results: []model.VpcAttachment{
							{
								VpcConnectivityProfile: common.String("/orgs/default/projects/project-quality/vpc-connectivity-profiles/default"),
								ParentPath:             common.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
								Path:                   common.String("/orgs/default/projects/project-quality/vpcs/fake-vpc/attachments/default"),
							},
						},
					}, nil
				})
				return patches
			},
			want:    "/orgs/default/projects/project-quality/vpc-connectivity-profiles/default",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, _, _, _, _ := createService(t)
			ctx := context.TODO()
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc(t, service, ctx)
				if patches != nil {
					defer patches.Reset()
				}
			}
			got, err := service.GetVpcConnectivityProfilePathByVpcPath(tt.vpcPath)
			if (err != nil) != tt.wantErr {
				t.Errorf("GetVpcConnectivityProfilePathByVpcPath() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("GetVpcConnectivityProfilePathByVpcPath() got = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVPCService_buildLBServiceIPAllocsForRestore(t *testing.T) {
	mockVLANBacked := func() *gomonkey.Patches {
		return gomonkey.ApplyMethod(reflect.TypeOf(&VPCService{}), "GetNetworkStackFromNC",
			func(_ *VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
				return v1alpha1.VLANBackedVPC, nil
			})
	}
	mockFullStack := func() *gomonkey.Patches {
		return gomonkey.ApplyMethod(reflect.TypeOf(&VPCService{}), "GetNetworkStackFromNC",
			func(_ *VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
				return v1alpha1.FullStackVPC, nil
			})
	}
	mockStackErr := func() *gomonkey.Patches {
		return gomonkey.ApplyMethod(reflect.TypeOf(&VPCService{}), "GetNetworkStackFromNC",
			func(_ *VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
				return v1alpha1.FullStackVPC, fmt.Errorf("nsx backend failure")
			})
	}

	tests := []struct {
		name        string
		obj         *v1alpha1.NetworkInfo
		nc          *v1alpha1.VPCNetworkConfiguration
		lbProvider  LBProvider
		mockStack   func() *gomonkey.Patches
		wantEmpty   bool
		wantErrLike string
		// expected allocations by ID -> expected AllocationIp value
		wantAllocs map[string]string
	}{
		{
			name:       "non-NSXLB provider returns nil without calling GetNetworkStackFromNC",
			lbProvider: AVILB,
			obj:        &v1alpha1.NetworkInfo{},
			nc:         &v1alpha1.VPCNetworkConfiguration{},
			mockStack:  func() *gomonkey.Patches { return nil },
			wantEmpty:  true,
		},
		{
			name:       "NSXLB + FullStackVPC returns nil",
			lbProvider: NSXLB,
			obj:        &v1alpha1.NetworkInfo{},
			nc:         &v1alpha1.VPCNetworkConfiguration{},
			mockStack:  mockFullStack,
			wantEmpty:  true,
		},
		{
			name:        "NSXLB + VLANBackedVPC + empty VPCs returns error",
			lbProvider:  NSXLB,
			obj:         &v1alpha1.NetworkInfo{ObjectMeta: metav1.ObjectMeta{Name: "ni-test"}, VPCs: nil},
			nc:          &v1alpha1.VPCNetworkConfiguration{},
			mockStack:   mockVLANBacked,
			wantErrLike: "no VPC state in NetworkInfo ni-test",
		},
		{
			name:       "NSXLB + VLANBackedVPC + both BackendIPs and primary empty returns error",
			lbProvider: NSXLB,
			obj: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{Name: "ni-test"},
				VPCs:       []v1alpha1.VPCState{{LoadBalancerIPAddresses: "", LoadBalancerBackendIPs: nil}},
			},
			nc:          &v1alpha1.VPCNetworkConfiguration{},
			mockStack:   mockVLANBacked,
			wantErrLike: "LoadBalancerIPAddresses is not set in NetworkInfo ni-test",
		},
		{
			// IPv4-only via LoadBalancerBackendIPs (new field).
			name:       "NSXLB + VLANBackedVPC + IPv4 BackendIP returns one IPv4 allocation",
			lbProvider: NSXLB,
			obj: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{Name: "ni-test"},
				VPCs:       []v1alpha1.VPCState{{LoadBalancerBackendIPs: []string{"10.1.2.3"}}},
			},
			nc:        &v1alpha1.VPCNetworkConfiguration{},
			mockStack: mockVLANBacked,
			wantAllocs: map[string]string{
				common.LBServiceIPAllocationID: "10.1.2.3",
			},
		},
		{
			// IPv6-only via LoadBalancerBackendIPs.
			name:       "NSXLB + VLANBackedVPC + IPv6 BackendIP returns one IPv6 allocation",
			lbProvider: NSXLB,
			obj: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{Name: "ni-test"},
				VPCs:       []v1alpha1.VPCState{{LoadBalancerBackendIPs: []string{"2001:db8::1"}}},
			},
			nc:        &v1alpha1.VPCNetworkConfiguration{},
			mockStack: mockVLANBacked,
			wantAllocs: map[string]string{
				common.LBServiceIPAllocationIDV6: "2001:db8::1",
			},
		},
		{
			// Dual-stack: both IPs in LoadBalancerBackendIPs.
			name:       "NSXLB + VLANBackedVPC + dual-stack BackendIPs returns two allocations",
			lbProvider: NSXLB,
			obj: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{Name: "ni-test"},
				VPCs: []v1alpha1.VPCState{{
					LoadBalancerBackendIPs: []string{"10.1.2.3", "2001:db8::1"},
				}},
			},
			nc:        &v1alpha1.VPCNetworkConfiguration{},
			mockStack: mockVLANBacked,
			wantAllocs: map[string]string{
				common.LBServiceIPAllocationID:   "10.1.2.3",
				common.LBServiceIPAllocationIDV6: "2001:db8::1",
			},
		},
		{
			// Fallback: old CR with only LoadBalancerIPAddresses (IPv4).
			name:       "fallback to LoadBalancerIPAddresses with IPv4 address",
			lbProvider: NSXLB,
			obj: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{Name: "ni-test"},
				VPCs:       []v1alpha1.VPCState{{LoadBalancerIPAddresses: "10.1.2.3"}},
			},
			nc:        &v1alpha1.VPCNetworkConfiguration{},
			mockStack: mockVLANBacked,
			wantAllocs: map[string]string{
				common.LBServiceIPAllocationID: "10.1.2.3",
			},
		},
		{
			// Fallback: old CR with only LoadBalancerIPAddresses (IPv6) — latent bug fix.
			name:       "fallback to LoadBalancerIPAddresses with IPv6 address builds correct IPv6 allocation",
			lbProvider: NSXLB,
			obj: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{Name: "ni-test"},
				VPCs:       []v1alpha1.VPCState{{LoadBalancerIPAddresses: "2001:db8::1"}},
			},
			nc:        &v1alpha1.VPCNetworkConfiguration{},
			mockStack: mockVLANBacked,
			wantAllocs: map[string]string{
				common.LBServiceIPAllocationIDV6: "2001:db8::1",
			},
		},
		{
			name:        "GetNetworkStackFromNC error is propagated",
			lbProvider:  NSXLB,
			obj:         &v1alpha1.NetworkInfo{},
			nc:          &v1alpha1.VPCNetworkConfiguration{},
			mockStack:   mockStackErr,
			wantErrLike: "nsx backend failure",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := createFakeVPCService(t, []client.Object{})
			patches := tt.mockStack()
			if patches != nil {
				defer patches.Reset()
			}

			allocs, err := service.buildLBServiceIPAllocsForRestore(tt.obj, tt.nc, tt.lbProvider)

			if tt.wantErrLike != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErrLike)
				assert.Nil(t, allocs)
				return
			}
			require.NoError(t, err)
			if tt.wantEmpty {
				assert.Empty(t, allocs)
				return
			}
			require.Len(t, allocs, len(tt.wantAllocs))
			byID := make(map[string]*model.VpcIpAddressAllocation, len(allocs))
			for _, a := range allocs {
				byID[*a.Id] = a
			}
			for wantID, wantIP := range tt.wantAllocs {
				a, ok := byID[wantID]
				require.True(t, ok, "expected allocation with ID %s", wantID)
				assert.Equal(t, wantIP, *a.AllocationIp)
				require.Len(t, a.Tags, 1)
				assert.Equal(t, common.TagScopeVPCService, *a.Tags[0].Scope)
				if wantID == common.LBServiceIPAllocationID {
					assert.Equal(t, model.VpcIpAddressAllocation_IP_ADDRESS_TYPE_IPV4, *a.IpAddressType)
					assert.NotNil(t, a.IpAddressBlockVisibility)
					assert.Equal(t, common.TagValueUserSpecifiedIP, *a.Tags[0].Tag)
				} else {
					assert.Equal(t, model.VpcIpAddressAllocation_IP_ADDRESS_TYPE_IPV6, *a.IpAddressType)
					assert.Nil(t, a.IpAddressBlockVisibility)
					assert.Equal(t, common.TagValueUserSpecifiedIPV6, *a.Tags[0].Tag)
				}
			}
		})
	}
}

func TestGetNamespaceVPCPath(t *testing.T) {
	service, _, _, _, _ := createService(t)
	validPath := "/orgs/org/projects/project/vpcs/vpc"
	tests := []struct {
		name          string
		networkConfig *v1alpha1.VPCNetworkConfiguration
		configErr     error
		vpc           *model.Vpc
		vpcErr        error
		currentVPCs   []*model.Vpc
		wantPath      string
		wantErr       string
	}{
		{
			name:      "network config lookup error",
			configErr: errors.New("config lookup failed"),
			wantErr:   "config lookup failed",
		},
		{
			name:    "network config unavailable",
			wantErr: "not available",
		},
		{
			name: "pre-created VPC",
			networkConfig: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{VPC: validPath},
			},
			vpc:      &model.Vpc{Path: common.String(validPath)},
			wantPath: validPath,
		},
		{
			name: "pre-created VPC lookup error",
			networkConfig: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{VPC: validPath},
			},
			vpcErr:  errors.New("NSX lookup failed"),
			wantErr: "NSX lookup failed",
		},
		{
			name: "pre-created VPC has no resolved path",
			networkConfig: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{VPC: validPath},
			},
			vpc:     &model.Vpc{},
			wantErr: "not available",
		},
		{
			name: "automatically created VPC unavailable",
			networkConfig: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{},
			},
			wantErr: "expected one VPC",
		},
		{
			name: "automatically created VPC resolved",
			networkConfig: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{},
			},
			currentVPCs: []*model.Vpc{{Path: common.String(validPath)}},
			wantPath:    validPath,
		},
		{
			name: "multiple automatically created VPCs are ambiguous",
			networkConfig: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{},
			},
			currentVPCs: []*model.Vpc{{Path: common.String(validPath)}, {Path: common.String(validPath + "-other")}},
			wantErr:     "expected one VPC",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patches := gomonkey.ApplyMethod(reflect.TypeOf(service), "GetVPCNetworkConfigByNamespace",
				func(_ *VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return tt.networkConfig, tt.configErr
				})
			patches.ApplyMethod(reflect.TypeOf(service), "GetVPCFromNSXByPath",
				func(_ *VPCService, _ string) (*model.Vpc, error) {
					return tt.vpc, tt.vpcErr
				})
			patches.ApplyMethod(reflect.TypeOf(service), "GetCurrentVPCsByNamespace",
				func(_ *VPCService, _ context.Context, _ string) []*model.Vpc {
					return tt.currentVPCs
				})
			defer patches.Reset()

			path, err := service.GetNamespaceVPCPath(t.Context(), "test-namespace")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Empty(t, path)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPath, path)
		})
	}
}
