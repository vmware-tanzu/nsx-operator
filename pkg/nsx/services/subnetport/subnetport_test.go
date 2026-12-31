package subnetport

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	mpmodel "github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	mock_client "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	mock_org_root "github.com/vmware-tanzu/nsx-operator/pkg/mock/orgrootclient"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/ipaddressallocation"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	subnetPortName       = "subnetport-name"
	subnetPortId1        = "subnetport-name_00000000-0000-0000-0000-000000000001"
	subnetPortPath1      = "/orgs/org1/projects/project1/vpcs/vpc1/subnets/subnet1/ports/subnetport-name_00000000-0000-0000-0000-000000000001"
	subnetPortId2        = "subnetport-name_00000000-0000-0000-0000-000000000002"
	subnetPortPath2      = "/orgs/org1/projects/project1/vpcs/vpc1/subnets/subnet1/ports/subnetport-name_00000000-0000-0000-0000-000000000002"
	subnetPortEntityType = "RealizedLogicalPort"
	stateRealized        = "REALIZED"
	subnetPath           = "/orgs/org1/projects/project1/vpcs/vpc1/subnets/subnet1"
	namespace            = "ns1"
)

type fakeQueryClient struct{}

func (c *fakeQueryClient) List(queryParam string, cursorParam *string, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.SearchResponse, error) {
	return model.SearchResponse{}, nil
}

type fakePortClient struct {
	deleteFn    func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string) error
	patchedPort *model.VpcSubnetPort
}

func (c *fakePortClient) Patch(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string, vpcSubnetPortParam model.VpcSubnetPort) error {
	c.patchedPort = &vpcSubnetPortParam
	return nil
}
func (c *fakePortClient) Update(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string, vpcSubnetPortParam model.VpcSubnetPort) (model.VpcSubnetPort, error) {
	return model.VpcSubnetPort{}, nil
}
func (c *fakePortClient) List(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.VpcSubnetPortListResult, error) {
	return model.VpcSubnetPortListResult{}, nil
}
func (c *fakePortClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string) (model.VpcSubnetPort, error) {
	if c.patchedPort != nil {
		return *c.patchedPort, nil
	}
	return model.VpcSubnetPort{
		Id:   &subnetPortId1,
		Path: &subnetPortPath1,
	}, nil
}
func (c *fakePortClient) Delete(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string) error {
	if c.deleteFn != nil {
		return c.deleteFn(orgIdParam, projectIdParam, vpcIdParam, subnetIdParam, portIdParam)
	}
	return nil
}

type fakeRealizedEntitiesClient struct {
	listFn func(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error)
}

func (c *fakeRealizedEntitiesClient) List(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
	if c.listFn != nil {
		return c.listFn(intentPathParam, sitePathParam)
	}
	return model.GenericPolicyRealizedResourceListResult{
		Results: []model.GenericPolicyRealizedResource{
			{
				EntityType: &subnetPortEntityType,
				State:      &stateRealized,
			},
		},
	}, nil
}

type fakePortStateClient struct{ state model.SubnetPortState }

func (c *fakePortStateClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string, enforcementPointPathParam *string, sourceParam *string) (model.SubnetPortState, error) {
	return c.state, nil
}

func TestGetSubnetPortStatePreservesBindings(t *testing.T) {
	address := "10.0.0.42"
	state := model.SubnetPortState{
		RealizedBindings: []model.AddressBindingEntry{{Binding: &model.PacketAddressClassifier{IpAddress: &address}}},
		TransportNodeIds: []string{"node-1"},
	}
	service := &SubnetPortService{Service: common.Service{NSXClient: &nsx.Client{PortStateClient: &fakePortStateClient{state: state}}}}
	got, err := service.GetSubnetPortState("port-1", "/orgs/default/projects/project-1/vpcs/vpc-1/subnets/subnet-1")
	require.NoError(t, err)
	require.Equal(t, state.RealizedBindings, got.RealizedBindings)
	require.Equal(t, state.TransportNodeIds, got.TransportNodeIds)
}

type fakeIPPoolClient struct{}

func (c *fakeIPPoolClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, poolIdParam string) (model.IpAddressPool, error) {
	return model.IpAddressPool{}, nil
}

func (c *fakeIPPoolClient) List(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, cursorParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.IpAddressPoolListResult, error) {
	return model.IpAddressPoolListResult{}, nil
}

type mockErrorIPPoolClient struct {
	fakeIPPoolClient
	err error
}

func (c *mockErrorIPPoolClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, poolIdParam string) (model.IpAddressPool, error) {
	return model.IpAddressPool{}, c.err
}

type mockFuncIPPoolClient struct {
	fakeIPPoolClient
	getFunc func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, poolIdParam string) (model.IpAddressPool, error)
}

func (c *mockFuncIPPoolClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, poolIdParam string) (model.IpAddressPool, error) {
	if c.getFunc != nil {
		return c.getFunc(orgIdParam, projectIdParam, vpcIdParam, subnetIdParam, poolIdParam)
	}
	return c.fakeIPPoolClient.Get(orgIdParam, projectIdParam, vpcIdParam, subnetIdParam, poolIdParam)
}

type fakeStatsClient struct{}

func (c *fakeStatsClient) Get(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, cursorParam *string, enforcementPointPathParam *string, includeConflictsParam *bool, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.DhcpServerStatistics, error) {
	return model.DhcpServerStatistics{}, nil
}

type fakeVifsClient struct{}

func (c *fakeVifsClient) List(cursorParam *string, hostIdParam *string, includedFieldsParam *string, lportAttachmentIdParam *string, ownerVmIdParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string, vmIdParam *string) (mpmodel.VirtualNetworkInterfaceListResult, error) {
	return mpmodel.VirtualNetworkInterfaceListResult{}, nil
}

func Test_InitializeSubnetPort(t *testing.T) {
	tests := []struct {
		name        string
		prepareFunc func(*testing.T, *common.Service, context.Context) *gomonkey.Patches
		wantErr     bool
	}{
		{
			name: "searchResourceError",
			prepareFunc: func(t *testing.T, s *common.Service, ctx context.Context) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeQueryClient{}), "List", func(_ *fakeQueryClient, _ string, _ *string, _ *string, _ *int64, _ *bool, _ *string) (model.SearchResponse, error) {
					return model.SearchResponse{}, fmt.Errorf("mock error")
				})
				return patches
			},
			wantErr: true,
		},
		{
			name: "success",
			prepareFunc: func(t *testing.T, s *common.Service, ctx context.Context) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeQueryClient{}), "List", func(_ *fakeQueryClient, _ string, _ *string, _ *string, _ *int64, _ *bool, _ *string) (model.SearchResponse, error) {
					return model.SearchResponse{}, nil
				})
				return patches
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			commonService := common.Service{
				Client: fake.NewClientBuilder().Build(),
				NSXClient: &nsx.Client{
					QueryClient: &fakeQueryClient{},
					NsxConfig: &config.NSXOperatorConfig{
						CoeConfig: &config.CoeConfig{
							Cluster: "k8scl-one:test",
						},
					},
				},
			}
			vpcService := &vpc.VPCService{}
			ipAddressAllocationService := &ipaddressallocation.IPAddressAllocationService{}
			patches := tt.prepareFunc(t, &commonService, ctx)
			defer patches.Reset()
			got, err := InitializeSubnetPort(commonService, vpcService, ipAddressAllocationService)
			if (err != nil) != tt.wantErr {
				t.Errorf("InitializeSubnetPort() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got.Service, commonService) {
				t.Errorf("InitializeSubnetPort() got = %v, want %v", got.Service, commonService)
			}
		})
	}
}

func TestInitializeSubnetPortSegmentPorts(t *testing.T) {
	port := model.SegmentPort{
		Id:          common.String("existing-segment-port"),
		DisplayName: common.String("existing-port"),
		Path:        common.String("/infra/segments/seg-1/ports/existing-segment-port"),
		Tags: []model.Tag{{
			Scope: common.String(common.TagScopeSubnetPortCRUID),
			Tag:   common.String("cr-uid"),
		}},
	}
	portData, errs := port.GetDataValue__()
	require.Empty(t, errs)
	for _, failSegmentSearch := range []bool{false, true} {
		t.Run(fmt.Sprintf("segmentSearchFailure=%t", failSegmentSearch), func(t *testing.T) {
			var queries sync.Map
			patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeQueryClient{}), "List", func(_ *fakeQueryClient, query string, _ *string, _ *string, _ *int64, _ *bool, _ *string) (model.SearchResponse, error) {
				if strings.Contains(query, "resource_type:"+common.ResourceTypeSegmentPort+" ") {
					queries.Store(common.ResourceTypeSegmentPort, true)
					if failSegmentSearch {
						return model.SearchResponse{}, fmt.Errorf("segment search failed")
					}
					return model.SearchResponse{Results: []*data.StructValue{portData.(*data.StructValue)}}, nil
				}
				queries.Store(common.ResourceTypeSubnetPort, true)
				return model.SearchResponse{}, nil
			})
			defer patches.Reset()
			service, err := InitializeSubnetPort(common.Service{NSXClient: &nsx.Client{
				QueryClient: &fakeQueryClient{},
				NsxConfig:   &config.NSXOperatorConfig{CoeConfig: &config.CoeConfig{Cluster: "cluster"}},
			}}, &vpc.VPCService{}, &ipaddressallocation.IPAddressAllocationService{})
			_, subnetQueried := queries.Load(common.ResourceTypeSubnetPort)
			_, segmentQueried := queries.Load(common.ResourceTypeSegmentPort)
			assert.True(t, subnetQueried)
			assert.True(t, segmentQueried)
			if failSegmentSearch {
				require.ErrorContains(t, err, "segment search failed")
				return
			}
			require.NoError(t, err)
			cached, err := service.SegmentPortStore.GetSegmentPortByUID("cr-uid")
			require.NoError(t, err)
			require.NotNil(t, cached)
			assert.Equal(t, *port.Id, *cached.Id)
			assert.Equal(t, "/infra/segments/seg-1", *cached.ParentPath)
			assert.True(t, service.ListNSXSubnetPortIDForCR().Has(*port.Id))
		})
	}
}

func TestSubnetPortService_CreateOrUpdateSubnetPort(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()
	orgRootClient := mock_org_root.NewMockOrgRootClient(mockCtl)
	nsxClient := &nsx.Client{
		QueryClient:            &fakeQueryClient{},
		PortClient:             &fakePortClient{},
		RealizedEntitiesClient: &fakeRealizedEntitiesClient{},
		PortStateClient:        &fakePortStateClient{},
		OrgRootClient:          orgRootClient,
		Cluster:                &nsx.Cluster{},
		NsxConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}
	commonService := common.Service{
		Client:    k8sClient,
		NSXClient: nsxClient,
		NSXConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}
	builder, _ := common.PolicyPathVpcSubnetPort.NewPolicyTreeBuilder()
	service := &SubnetPortService{
		Service: commonService,
		SubnetPortStore: &SubnetPortStore{ResourceStore: common.ResourceStore{
			Indexer: cache.NewIndexer(
				keyFunc,
				cache.Indexers{
					common.TagScopeSubnetPortCRUID: subnetPortIndexByCRUID,
					common.TagScopePodUID:          subnetPortIndexByPodUID,
				}),
			BindingType: model.VpcSubnetPortBindingType(),
		}},
		builder: builder,
	}

	subnetPortCR := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name:      subnetPortName,
			Namespace: namespace,
			UID:       "00000000-0000-0000-0000-000000000001",
		},
	}

	nsxSubnet1 := &model.VpcSubnet{
		Path: &subnetPath,
		SubnetDhcpConfig: &model.SubnetDhcpConfig{
			Mode: common.String("DHCP_SERVER"),
		},
	}

	nsxSubnet2 := &model.VpcSubnet{
		Path: &subnetPath,
		SubnetDhcpConfig: &model.SubnetDhcpConfig{
			Mode: common.String("DHCP_DEACTIVATED"),
		},
	}

	nsxSubnetPort := model.VpcSubnetPort{
		Id:          &subnetPortId1,
		Path:        &subnetPortPath1,
		DisplayName: &subnetPortId1,
		Attachment:  &model.PortAttachment{},
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeSubnetPortCRUID),
				Tag:   common.String(string(subnetPortCR.UID)),
			},
		},
	}

	tests := []struct {
		name        string
		prepareFunc func(service *SubnetPortService) *gomonkey.Patches
		wantErr     bool
		nsxSubnet   *model.VpcSubnet
		obj         interface{}
		restore     bool
	}{
		{
			name: "CreateDHCPServer",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})
				orgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				patches := gomonkey.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			wantErr:   false,
			nsxSubnet: nsxSubnet1,
			obj:       subnetPortCR,
		},
		{
			name: "CreateDHCPDeactivated",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})
				orgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.PortStateClient), "Get", func(c *fakePortStateClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string, enforcementPointPathParam *string, sourceParam *string) (model.SubnetPortState, error) {
					return model.SubnetPortState{
						RealizedBindings: []model.AddressBindingEntry{{Binding: &model.PacketAddressClassifier{IpAddress: common.String("10.0.0.1")}}},
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			wantErr:   false,
			nsxSubnet: nsxSubnet2,
			obj:       subnetPortCR,
		},
		{
			name: "UpdateAddAddressBindings",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})
				service.SubnetPortStore.Add(&nsxSubnetPort)
				orgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.PortStateClient), "Get", func(c *fakePortStateClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string, enforcementPointPathParam *string, sourceParam *string) (model.SubnetPortState, error) {
					return model.SubnetPortState{
						RealizedBindings: []model.AddressBindingEntry{{Binding: &model.PacketAddressClassifier{IpAddress: common.String("10.0.0.1")}}},
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			wantErr:   false,
			nsxSubnet: nsxSubnet2,
			obj: &v1alpha1.SubnetPort{
				ObjectMeta: metav1.ObjectMeta{
					Name:      subnetPortName,
					Namespace: namespace,
					UID:       "00000000-0000-0000-0000-000000000001",
				},
				Spec: v1alpha1.SubnetPortSpec{
					AddressBindings: []v1alpha1.PortAddressBinding{
						{IPAddress: "10.0.0.10", MACAddress: "00:11:22:33:44:55"},
						{IPAddress: "10.0.0.11", MACAddress: "00:11:22:33:44:55"},
					},
				},
			},
		},
		{
			name: "UpdateRemoveAddressBindings",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})
				service.SubnetPortStore.Add(&nsxSubnetPort)
				orgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.PortStateClient), "Get", func(c *fakePortStateClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string, enforcementPointPathParam *string, sourceParam *string) (model.SubnetPortState, error) {
					return model.SubnetPortState{
						RealizedBindings: []model.AddressBindingEntry{{Binding: &model.PacketAddressClassifier{IpAddress: common.String("10.0.0.1")}}},
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			wantErr:   false,
			nsxSubnet: nsxSubnet2,
			obj: &v1alpha1.SubnetPort{
				ObjectMeta: metav1.ObjectMeta{
					Name:      subnetPortName,
					Namespace: namespace,
					UID:       "00000000-0000-0000-0000-000000000001",
				},
				Spec: v1alpha1.SubnetPortSpec{
					AddressBindings: []v1alpha1.PortAddressBinding{},
				},
			},
		},
		{
			name: "Update",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})
				service.SubnetPortStore.Add(&nsxSubnetPort)
				orgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.PortStateClient), "Get", func(c *fakePortStateClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string, enforcementPointPathParam *string, sourceParam *string) (model.SubnetPortState, error) {
					return model.SubnetPortState{
						RealizedBindings: []model.AddressBindingEntry{{Binding: &model.PacketAddressClassifier{IpAddress: common.String("10.0.0.1")}}},
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			wantErr:   false,
			nsxSubnet: nsxSubnet2,
			obj:       subnetPortCR,
		},
		{
			name: "RestorePod",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})
				orgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.PortStateClient), "Get", func(c *fakePortStateClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string, enforcementPointPathParam *string, sourceParam *string) (model.SubnetPortState, error) {
					return model.SubnetPortState{
						RealizedBindings: []model.AddressBindingEntry{{Binding: &model.PacketAddressClassifier{IpAddress: common.String("10.0.0.1")}}},
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				return patches
			},
			wantErr:   false,
			nsxSubnet: nsxSubnet2,
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pod-1",
					Namespace: "ns-1",
					Annotations: map[string]string{
						common.AnnotationPodMAC:     "aa:bb:cc:dd:ee:ff",
						common.AnnotationAttachment: "attachment-id",
					},
					UID: "00000000-0000-0000-0000-000000000002",
				},
			},
			restore: true,
		},
		{
			name: "RealizeFailure",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})

				fakeEntitiesClient := service.NSXClient.RealizedEntitiesClient.(*fakeRealizedEntitiesClient)
				fakeEntitiesClient.listFn = func(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
					return model.GenericPolicyRealizedResourceListResult{}, nsxutil.NewRealizeStateError("realized state error", 0)
				}

				patches := gomonkey.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			wantErr:   true,
			nsxSubnet: nsxSubnet1,
			obj:       subnetPortCR,
		},
		{
			name: "NoRealizeFailure",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})
				orgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

				fakeEntitiesClient := service.NSXClient.RealizedEntitiesClient.(*fakeRealizedEntitiesClient)
				fakeEntitiesClient.listFn = func(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
					return model.GenericPolicyRealizedResourceListResult{}, fmt.Errorf("failed to check realized state")
				}

				patches := gomonkey.ApplyGlobalVar(&util.NSXTRealizeRetry, wait.Backoff{
					Steps:    2,
					Duration: 50 * time.Millisecond,
					Factor:   1.0,
					Jitter:   0.0,
				})
				patches.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			wantErr:   true,
			nsxSubnet: nsxSubnet1,
			obj:       subnetPortCR,
		},
		{
			name: "IPExhaustedRealizeFailure",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})

				fakeEntitiesClient := service.NSXClient.RealizedEntitiesClient.(*fakeRealizedEntitiesClient)
				fakeEntitiesClient.listFn = func(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
					return model.GenericPolicyRealizedResourceListResult{}, nsxutil.NewRealizeStateError("realized state error", nsxutil.IPAllocationErrorCode)
				}

				patches := gomonkey.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			wantErr:   true,
			nsxSubnet: nsxSubnet1,
			obj:       subnetPortCR,
		},
		{
			name: "CreateFailure",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})
				patches := gomonkey.ApplyMethodSeq(service.NSXClient.PortClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})
				patches.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			wantErr:   true,
			nsxSubnet: nsxSubnet1,
			obj:       subnetPortCR,
		},
		{
			name: "GetFailure",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					namespaceCR := &corev1.Namespace{}
					namespaceCR.UID = "ns1"
					return nil
				})
				patches := gomonkey.ApplyMethodSeq(service.NSXClient.PortClient, "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcSubnetPort{}, fmt.Errorf("mock error")},
					Times:  1,
				}})
				patches.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			wantErr:   true,
			nsxSubnet: nsxSubnet1,
			obj:       subnetPortCR,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patches := tt.prepareFunc(service)
			if patches != nil {
				defer patches.Reset()
			}
			_, err := service.CreateOrUpdateSubnetPort(tt.obj, tt.nsxSubnet, "", nil, false, tt.restore, "", "")
			if (err != nil) != tt.wantErr {
				t.Errorf("CreateOrUpdateSubnetPort() error = %v, wantErr %v", err, tt.wantErr)
			}
			err = service.CleanupBeforeVPCDeletion(context.TODO())
			assert.Nil(t, err)
		})
	}
}

func TestSubnetPortService_CreateOrUpdateSubnetPort_NilStaticIpAllocationType(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()
	fakePort := &fakePortClient{}
	nsxClient := &nsx.Client{
		QueryClient:            &fakeQueryClient{},
		PortClient:             fakePort,
		RealizedEntitiesClient: &fakeRealizedEntitiesClient{},
		PortStateClient:        &fakePortStateClient{},
		Cluster:                &nsx.Cluster{},
		NsxConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}
	commonService := common.Service{
		Client:    k8sClient,
		NSXClient: nsxClient,
		NSXConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}
	builder, _ := common.PolicyPathVpcSubnetPort.NewPolicyTreeBuilder()
	service := &SubnetPortService{
		SubnetPortStore: &SubnetPortStore{ResourceStore: common.ResourceStore{
			Indexer: cache.NewIndexer(
				keyFunc,
				cache.Indexers{
					common.TagScopeSubnetPortCRUID: subnetPortIndexByCRUID,
					common.TagScopePodUID:          subnetPortIndexByPodUID,
				}),
			BindingType: model.VpcSubnetPortBindingType(),
		}},
		builder: builder,
		Service: commonService,
	}

	subnetPortCR := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name:      subnetPortName,
			Namespace: namespace,
			UID:       "00000000-0000-0000-0000-000000000001",
		},
		Status: v1alpha1.SubnetPortStatus{
			Conditions: []v1alpha1.Condition{
				{
					Reason: "SubnetPortReady",
					Status: corev1.ConditionTrue,
				},
			},
			Attachment: v1alpha1.PortAttachment{
				ID: "fakeAttachmentId",
			},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{
					{Gateway: "10.0.0.1"},
				},
			},
		},
	}

	nsxSubnet := &model.VpcSubnet{
		Path: &subnetPath,
		SubnetDhcpConfig: &model.SubnetDhcpConfig{
			Mode: common.String("DHCP_SERVER"),
		},
	}

	k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
		namespaceCR := obj.(*corev1.Namespace)
		namespaceCR.UID = "ns1"
		return nil
	}).AnyTimes()

	patches := gomonkey.ApplyMethod(reflect.TypeOf(nsxClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
		return true
	})
	defer patches.Reset()

	// Build the port as would be built initially (StaticIpAllocationType is "NONE")
	builtPort, err := service.buildSubnetPort(subnetPortCR, nsxSubnet, "", nil, false, false, "")
	assert.NoError(t, err)
	assert.NotNil(t, builtPort.StaticIpAllocationType)
	assert.Equal(t, "NONE", *builtPort.StaticIpAllocationType)

	// Simulate existing port returned by NSX when IPv6 FSS is disabled (StaticIpAllocationType is nil)
	existingPort := *builtPort
	existingPort.StaticIpAllocationType = nil
	err = service.SubnetPortStore.Add(&existingPort)
	assert.NoError(t, err)

	patchCalled := false
	patches.ApplyMethod(reflect.TypeOf(fakePort), "Patch", func(_ *fakePortClient, orgId string, projId string, vpcId string, subnetId string, portId string, port model.VpcSubnetPort) error {
		patchCalled = true
		return nil
	})

	state, err := service.CreateOrUpdateSubnetPort(subnetPortCR, nsxSubnet, "", nil, false, false, "", "")
	assert.NoError(t, err)
	// Because existing port has StaticIpAllocationType == nil, desired port aligns it to nil.
	// Since port is already realized and other fields match, Patch should NOT be called.
	assert.False(t, patchCalled)
	assert.Nil(t, state)
	storedPort := service.SubnetPortStore.GetByKey(*existingPort.Id)
	assert.Nil(t, storedPort.DnsHostname, "an existing port without a CR hostname remains unchanged")
}

func TestSubnetPortService_DeleteSubnetPort(t *testing.T) {
	tests := []struct {
		name        string
		prepareFunc func(service *SubnetPortService) *gomonkey.Patches
		wantErr     bool
	}{
		{
			name: "Success",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.SubnetPortStore.Add(&model.VpcSubnetPort{
					Id:   &subnetPortId1,
					Path: &subnetPortPath1,
				})
				patches := gomonkey.ApplyMethodSeq(service.NSXClient.PortClient, "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				return patches
			},
			wantErr: false,
		},
		{
			name:        "DeleteNonExisted",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches { return nil },
			wantErr:     false,
		},
		{
			name: "DeleteFailure",
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.SubnetPortStore.Add(&model.VpcSubnetPort{
					Id:   &subnetPortId1,
					Path: &subnetPortPath1,
				})
				patches := gomonkey.ApplyMethodSeq(service.NSXClient.PortClient, "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})
				return patches
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			commonService := common.Service{
				NSXClient: &nsx.Client{
					PortClient: &fakePortClient{},
				},
			}
			service := &SubnetPortService{
				Service: commonService,
				SubnetPortStore: &SubnetPortStore{ResourceStore: common.ResourceStore{
					Indexer: cache.NewIndexer(
						keyFunc,
						cache.Indexers{
							common.TagScopeSubnetPortCRUID: subnetPortIndexByCRUID,
							common.TagScopePodUID:          subnetPortIndexByPodUID,
						}),
					BindingType: model.VpcSubnetPortBindingType(),
				}},
			}

			patches := tt.prepareFunc(service)
			if patches != nil {
				defer patches.Reset()
			}
			if err := service.DeleteSubnetPortById(subnetPortId1); (err != nil) != tt.wantErr {
				t.Errorf("DeleteSubnetPort() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestSubnetPortService_GetSubnetPathForSubnetPortFromStore(t *testing.T) {
	crUID := types.UID("aaaaaaaa")
	type args struct {
		obj *model.VpcSubnetPort
	}
	tests := []struct {
		name           string
		args           args
		expectedResult string
	}{
		{
			name: "Success for SubnetPort created by Pod",
			args: args{&model.VpcSubnetPort{
				Id:         &subnetPortId1,
				Path:       &subnetPortPath1,
				ParentPath: &subnetPath,
				Tags: []model.Tag{
					{
						Scope: common.String(common.TagScopePodUID),
						Tag:   common.String(string(crUID)),
					},
				},
			}},
			expectedResult: subnetPath,
		},
		{
			name: "Success for SubnetPort created by SubnetPort",
			args: args{&model.VpcSubnetPort{
				Id:         &subnetPortId1,
				Path:       &subnetPortPath1,
				ParentPath: &subnetPath,
				Tags: []model.Tag{
					{
						Scope: common.String(common.TagScopeSubnetPortCRUID),
						Tag:   common.String(string(crUID)),
					},
				},
			}},
			expectedResult: subnetPath,
		},
		{
			name:           "NonExisted",
			args:           args{},
			expectedResult: "",
		},
		{
			name: "NonParentPath",
			args: args{&model.VpcSubnetPort{
				Id:   &subnetPortId1,
				Path: &subnetPortPath1,
			}},
			expectedResult: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetPortService{
				SubnetPortStore: &SubnetPortStore{ResourceStore: common.ResourceStore{
					Indexer: cache.NewIndexer(
						keyFunc,
						cache.Indexers{
							common.TagScopeSubnetPortCRUID: subnetPortIndexByCRUID,
							common.TagScopePodUID:          subnetPortIndexByPodUID,
						}),
					BindingType: model.VpcSubnetPortBindingType(),
				}},
			}

			if tt.args.obj != nil {
				service.SubnetPortStore.Add(tt.args.obj)
				defer service.SubnetPortStore.Delete(tt.args.obj)
			}

			result := service.GetSubnetPathForSubnetPortFromStore(crUID)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestSubnetPortService_GetPortsOfSubnet(t *testing.T) {
	port := model.VpcSubnetPort{
		Id:         &subnetPortId1,
		Path:       &subnetPortPath1,
		ParentPath: &subnetPath,
	}
	service := &SubnetPortService{
		SubnetPortStore: &SubnetPortStore{ResourceStore: common.ResourceStore{
			Indexer: cache.NewIndexer(
				keyFunc,
				cache.Indexers{
					common.IndexKeySubnetPath: subnetPortIndexBySubnetPath,
				}),
			BindingType: model.VpcSubnetPortBindingType(),
		}},
	}
	service.SubnetPortStore.Add(&port)
	ports := service.GetPortsOfSubnet(subnetPath)
	assert.Equal(t, port, *ports[0])
}

func TestSubnetPortService_Cleanup(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockOrgRootClient := mock_org_root.NewMockOrgRootClient(ctrl)
	mockOrgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil)

	port := model.VpcSubnetPort{
		Id:         &subnetPortId1,
		Path:       &subnetPortPath1,
		ParentPath: &subnetPath,
	}
	builder, _ := common.PolicyPathVpcSubnetPort.NewPolicyTreeBuilder()
	service := &SubnetPortService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				PortClient:    &fakePortClient{},
				OrgRootClient: mockOrgRootClient,
			},
		},
		SubnetPortStore: &SubnetPortStore{ResourceStore: common.ResourceStore{
			Indexer: cache.NewIndexer(
				keyFunc,
				cache.Indexers{
					common.IndexKeySubnetPath: subnetPortIndexBySubnetPath,
				}),
			BindingType: model.VpcSubnetPortBindingType(),
		}},
		builder: builder,
	}

	service.SubnetPortStore.Add(&port)
	err := service.CleanupBeforeVPCDeletion(context.TODO())
	assert.Nil(t, err)
	assert.Nil(t, service.SubnetPortStore.GetByKey(*port.Id))
}

func TestSubnetPortService_ListNSXSubnetPortIDForCR(t *testing.T) {
	subnetPortService := createSubnetPortService(t)
	crName := "fake_subnetport"
	crUUID := "2ccec3b9-7546-4fd2-812a-1e3a4afd7acc"
	subnetPortByCR := &model.VpcSubnetPort{
		DisplayName: common.String(crName),
		Id:          common.String(fmt.Sprintf("%s-%s", crName, crUUID)),
		Tags: []model.Tag{
			{
				Scope: common.String("nsx-op/cluster"),
				Tag:   common.String("fake_cluster"),
			},
			{
				Scope: common.String("nsx-op/version"),
				Tag:   common.String("1.0.0"),
			},
			{
				Scope: common.String("nsx-op/vm_namespace"),
				Tag:   common.String("fake_ns"),
			},
			{
				Scope: common.String("nsx-op/subnetport_name"),
				Tag:   common.String(crName),
			},
			{
				Scope: common.String("nsx-op/subnetport_uid"),
				Tag:   common.String(crUUID),
			},
		},
		Path:       common.String("/orgs/default/projects/default/vpcs/vpc1/subnets/subnet1/ports/ports/fake_subnetport-2ccec3b9-7546-4fd2-812a-1e3a4afd7acc"),
		ParentPath: common.String("/orgs/default/projects/default/vpcs/vpc1/subnets/subnet1"),
		Attachment: &model.PortAttachment{
			AllocateAddresses: common.String("DHCP"),
			Type_:             common.String(model.PortAttachment_TYPE_INDEPENDENT),
			Id:                common.String("66616b65-5f73-4562-ae65-74706f72742d"),
			TrafficTag:        common.Int64(0),
		},
	}
	subnetPortService.SubnetPortStore.Add(subnetPortByCR)
	subnetPortIDs := subnetPortService.ListNSXSubnetPortIDForCR()
	assert.Equal(t, 1, len(subnetPortIDs))
	assert.Equal(t, *subnetPortByCR.Id, subnetPortIDs.UnsortedList()[0])
}

func TestSubnetPortService_ListNSXSubnetPortIDForPod(t *testing.T) {
	subnetPortService := createSubnetPortService(t)
	podName := "fake_pod"
	podUUID := "c5db1800-ce4c-11de-a935-8105ba7ace78"
	subnetPortByPod := &model.VpcSubnetPort{
		DisplayName: common.String(podName),
		Id:          common.String(fmt.Sprintf("fake_pod-%s", podUUID)),
		Tags: []model.Tag{
			{
				Scope: common.String("nsx-op/cluster"),
				Tag:   common.String("fake_cluster"),
			},
			{
				Scope: common.String("nsx-op/version"),
				Tag:   common.String("1.0.0"),
			},
			{
				Scope: common.String("nsx-op/namespace"),
				Tag:   common.String("fake_ns"),
			},
			{
				Scope: common.String("nsx-op/pod_name"),
				Tag:   common.String(podName),
			},
			{
				Scope: common.String("nsx-op/pod_uid"),
				Tag:   common.String(podUUID),
			},
		},
		Path:       common.String("/orgs/default/projects/default/vpcs/vpc1/subnets/subnet1/ports/fake_pod-c5db1800-ce4c-11de-a935-8105ba7ace78"),
		ParentPath: common.String("/orgs/default/projects/default/vpcs/vpc1/subnets/subnet1"),
		Attachment: &model.PortAttachment{
			AllocateAddresses: common.String("DHCP"),
			Type_:             common.String(model.PortAttachment_TYPE_INDEPENDENT),
			Id:                common.String("66616b65-5f70-4f64-ad63-356462313830"),
			TrafficTag:        common.Int64(0),
			AppId:             common.String(podUUID),
			ContextId:         common.String("fake_context_id"),
		},
	}
	subnetPortService.SubnetPortStore.Add(subnetPortByPod)
	subnetPortIDs := subnetPortService.ListNSXSubnetPortIDForPod()
	assert.Equal(t, 1, len(subnetPortIDs))
	assert.Equal(t, *subnetPortByPod.Id, subnetPortIDs.UnsortedList()[0])
}

func TestSubnetPortService_ListSubnetPortIDsFromCRs(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()
	commonService := common.Service{
		Client: k8sClient,
	}
	service := &SubnetPortService{
		Service:         commonService,
		SubnetPortStore: &SubnetPortStore{},
	}
	subnetPortList := &v1alpha1.SubnetPortList{}
	// List failure
	mockedErr := fmt.Errorf("mock error")
	k8sClient.EXPECT().List(gomock.Any(), subnetPortList).Return(mockedErr)
	_, err := service.ListSubnetPortIDsFromCRs(context.TODO())
	assert.Equal(t, mockedErr, err)
	// Success
	k8sClient.EXPECT().List(gomock.Any(), subnetPortList).Return(nil).Do(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		a := list.(*v1alpha1.SubnetPortList)
		a.Items = append(a.Items, []v1alpha1.SubnetPort{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "subnetPort1",
					UID:  "1",
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "subnetPort2",
					UID:  "2",
				},
			},
		}...)
		return nil
	})
	patches := gomonkey.ApplyMethod(reflect.TypeOf(service.SubnetPortStore), "GetVpcSubnetPortByUID", func(subnetPortStore *SubnetPortStore, uid types.UID) (*model.VpcSubnetPort, error) {
		switch string(uid) {
		case "1":
			return &model.VpcSubnetPort{
				Id: String("subnetPort1_1"),
			}, nil
		case "2":
			return &model.VpcSubnetPort{
				Id: String("subnetPort2_2"),
			}, nil
		default:
			return nil, nil
		}
	})
	defer patches.Reset()
	crSubnetPortIDsSet, err := service.ListSubnetPortIDsFromCRs(context.TODO())
	assert.Nil(t, err)
	assert.Equal(t, 2, crSubnetPortIDsSet.Len())
	assert.True(t, crSubnetPortIDsSet.Has("subnetPort1_1"))
	assert.True(t, crSubnetPortIDsSet.Has("subnetPort2_2"))
}

func TestSubnetPortService_ListSubnetPortByName(t *testing.T) {
	subnetPortService := createSubnetPortService(t)

	// VM subnet port with subnetport-1 name
	vmSubnetPort1 := &model.VpcSubnetPort{
		Id:         &subnetPortId1,
		Path:       &subnetPortPath1,
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeVMNamespace),
				Tag:   common.String("ns-1"),
			},
			{
				Scope: common.String(common.TagScopeSubnetPortCRName),
				Tag:   common.String("subnetport-1"),
			},
		},
	}

	// VM subnet port with subnetport-2 name
	vmSubnetPort2 := &model.VpcSubnetPort{
		Id:         &subnetPortId2,
		Path:       &subnetPortPath2,
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeVMNamespace),
				Tag:   common.String("ns-1"),
			},
			{
				Scope: common.String(common.TagScopeSubnetPortCRName),
				Tag:   common.String("subnetport-2"),
			},
		},
	}

	// Pod subnet port with subnetport-1 name
	podSubnetPortId := "subnetport-name_3"
	podSubnetPortPath := "/orgs/org1/projects/project1/vpcs/vpc1/subnets/subnet1/ports/subnetport-name_3"
	podSubnetPort := &model.VpcSubnetPort{
		Id:         &podSubnetPortId,
		Path:       &podSubnetPortPath,
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeNamespace),
				Tag:   common.String("ns-1"),
			},
			{
				Scope: common.String(common.TagScopeSubnetPortCRName),
				Tag:   common.String("subnetport-1"),
			},
		},
	}

	// Add all subnet ports to the store
	subnetPortService.SubnetPortStore.Add(vmSubnetPort1)
	subnetPortService.SubnetPortStore.Add(vmSubnetPort2)
	subnetPortService.SubnetPortStore.Add(podSubnetPort)

	// Test 1: Get all subnet ports with name "subnetport-1" in namespace "ns-1"
	// Should return both VM and Pod subnet ports with that name
	subnetPorts := subnetPortService.ListSubnetPortByName("ns-1", "subnetport-1")
	assert.Equal(t, 2, len(subnetPorts))

	// Verify both VM and Pod subnet ports with name "subnetport-1" are returned
	foundVMPort := false
	foundPodPort := false
	for _, port := range subnetPorts {
		if *port.Id == *vmSubnetPort1.Id {
			foundVMPort = true
		}
		if *port.Id == *podSubnetPort.Id {
			foundPodPort = true
		}
	}
	assert.True(t, foundVMPort, "VM subnet port with name 'subnetport-1' should be returned")
	assert.True(t, foundPodPort, "Pod subnet port with name 'subnetport-1' should be returned")

	// Test 2: Get all subnet ports with name "subnetport-2" in namespace "ns-1"
	// Should return only the VM subnet port with that name
	subnetPorts = subnetPortService.ListSubnetPortByName("ns-1", "subnetport-2")
	assert.Equal(t, 1, len(subnetPorts))
	assert.Equal(t, vmSubnetPort2, subnetPorts[0])

	// Test 3: Get all subnet ports with non-existent name
	// Should return empty list
	subnetPorts = subnetPortService.ListSubnetPortByName("ns-1", "non-existent")
	assert.Equal(t, 0, len(subnetPorts))

	// Test 4: ListVMSubnetPortByName should only return VM SubnetPort
	vmPorts := subnetPortService.ListVMSubnetPortByName("ns-1", "subnetport-1")
	assert.Equal(t, 1, len(vmPorts))
	assert.Equal(t, vmSubnetPort1, vmPorts[0])

	// Test 5: A regular Pod sharing the same name in the namespace should NOT match ListSubnetPortByName or ListVMSubnetPortByName
	regularPodPortId := "regular-pod-subnetport-1"
	regularPodPortPath := "/orgs/org1/projects/project1/vpcs/vpc1/subnets/subnet1/ports/regular-pod-subnetport-1"
	regularPodPort := &model.VpcSubnetPort{
		Id:         &regularPodPortId,
		Path:       &regularPodPortPath,
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeNamespace),
				Tag:   common.String("ns-1"),
			},
			{
				Scope: common.String(common.TagScopePodName),
				Tag:   common.String("subnetport-1"),
			},
		},
	}
	subnetPortService.SubnetPortStore.Add(regularPodPort)

	// ListVMSubnetPortByName must still only return the VM port
	vmPortsAfterPodAdd := subnetPortService.ListVMSubnetPortByName("ns-1", "subnetport-1")
	assert.Equal(t, 1, len(vmPortsAfterPodAdd))
	assert.Equal(t, vmSubnetPort1, vmPortsAfterPodAdd[0])

	// ListSubnetPortByName must only return the VM port and CR-based Pod port, NOT the regular Pod
	allPorts := subnetPortService.ListSubnetPortByName("ns-1", "subnetport-1")
	assert.Equal(t, 2, len(allPorts))
	for _, port := range allPorts {
		assert.NotEqual(t, regularPodPortId, *port.Id)
	}

	// Regular pod is retrieved by ListSubnetPortByPodName
	podPorts := subnetPortService.ListSubnetPortByPodName("ns-1", "subnetport-1")
	assert.Equal(t, 1, len(podPorts))
	assert.Equal(t, regularPodPortId, *podPorts[0].Id)
}

func TestSubnetPortService_ListSubnetPortByPodName(t *testing.T) {
	subnetPortService := createSubnetPortService(t)
	subnetPort1 := &model.VpcSubnetPort{
		Id:         &subnetPortId1,
		Path:       &subnetPortPath1,
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String("nsx-op/namespace"),
				Tag:   common.String("ns-1"),
			},
			{
				Scope: common.String("nsx-op/pod_name"),
				Tag:   common.String("pod-1"),
			},
		},
	}
	subnetPort2 := &model.VpcSubnetPort{
		Id:         &subnetPortId2,
		Path:       &subnetPortPath2,
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String("nsx-op/namespace"),
				Tag:   common.String("ns-1"),
			},
			{
				Scope: common.String("nsx-op/pod_name"),
				Tag:   common.String("pod-2"),
			},
		},
	}
	subnetPortService.SubnetPortStore.Add(subnetPort1)
	subnetPortService.SubnetPortStore.Add(subnetPort2)
	subnetPorts := subnetPortService.ListSubnetPortByPodName("ns-1", "pod-2")
	assert.Equal(t, 1, len(subnetPorts))
	assert.Equal(t, subnetPort2, subnetPorts[0])
}

func TestSubnetPortService_ListSubnetPortByStsName(t *testing.T) {
	subnetPortService := createSubnetPortService(t)
	subnetPort1 := &model.VpcSubnetPort{
		Id:         &subnetPortId1,
		Path:       &subnetPortPath1,
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String("nsx-op/namespace"),
				Tag:   common.String("ns-1"),
			},
			{
				Scope: common.String(common.TagScopeStatefulSetName),
				Tag:   common.String("sts-1"),
			},
		},
	}
	subnetPort2 := &model.VpcSubnetPort{
		Id:         &subnetPortId2,
		Path:       &subnetPortPath2,
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String("nsx-op/namespace"),
				Tag:   common.String("ns-1"),
			},
			{
				Scope: common.String(common.TagScopeStatefulSetName),
				Tag:   common.String("sts-1"),
			},
		},
	}
	subnetPortDifferentNS := &model.VpcSubnetPort{
		Id:         common.String("port-3"),
		Path:       common.String("/subnet-path-3"),
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String("nsx-op/namespace"),
				Tag:   common.String("ns-2"),
			},
			{
				Scope: common.String(common.TagScopeStatefulSetName),
				Tag:   common.String("sts-1"),
			},
		},
	}
	subnetPortService.SubnetPortStore.Add(subnetPort1)
	subnetPortService.SubnetPortStore.Add(subnetPort2)
	subnetPortService.SubnetPortStore.Add(subnetPortDifferentNS)

	tests := []struct {
		name          string
		ns            string
		stsName       string
		expectedCount int
	}{
		{
			name:          "found in ns-1",
			ns:            "ns-1",
			stsName:       "sts-1",
			expectedCount: 2,
		},
		{
			name:          "not found different namespace",
			ns:            "ns-2",
			stsName:       "sts-1",
			expectedCount: 1,
		},
		{
			name:          "not found",
			ns:            "ns-1",
			stsName:       "non-existent",
			expectedCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subnetPorts := subnetPortService.ListSubnetPortByStsName(tt.ns, tt.stsName)
			assert.Equal(t, tt.expectedCount, len(subnetPorts))
		})
	}
}

func TestSubnetPortService_ListSubnetPortByStsUid(t *testing.T) {
	subnetPortService := createSubnetPortService(t)
	subnetPort1 := &model.VpcSubnetPort{
		Id:         &subnetPortId1,
		Path:       &subnetPortPath1,
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String("nsx-op/namespace"),
				Tag:   common.String("ns-1"),
			},
			{
				Scope: common.String(common.TagScopeStatefulSetUID),
				Tag:   common.String("sts-uid-123"),
			},
		},
	}
	subnetPort2 := &model.VpcSubnetPort{
		Id:         &subnetPortId2,
		Path:       &subnetPortPath2,
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String("nsx-op/namespace"),
				Tag:   common.String("ns-1"),
			},
			{
				Scope: common.String(common.TagScopeStatefulSetUID),
				Tag:   common.String("sts-uid-123"),
			},
		},
	}
	subnetPortDifferentNS := &model.VpcSubnetPort{
		Id:         common.String("port-3"),
		Path:       common.String("/subnet-path-3"),
		ParentPath: &subnetPath,
		Tags: []model.Tag{
			{
				Scope: common.String("nsx-op/namespace"),
				Tag:   common.String("ns-2"),
			},
			{
				Scope: common.String(common.TagScopeStatefulSetUID),
				Tag:   common.String("sts-uid-123"),
			},
		},
	}
	subnetPortService.SubnetPortStore.Add(subnetPort1)
	subnetPortService.SubnetPortStore.Add(subnetPort2)
	subnetPortService.SubnetPortStore.Add(subnetPortDifferentNS)

	tests := []struct {
		name          string
		ns            string
		stsUid        string
		expectedCount int
	}{
		{
			name:          "found in ns-1",
			ns:            "ns-1",
			stsUid:        "sts-uid-123",
			expectedCount: 2,
		},
		{
			name:          "not found different namespace",
			ns:            "ns-2",
			stsUid:        "sts-uid-123",
			expectedCount: 1,
		},
		{
			name:          "not found",
			ns:            "ns-1",
			stsUid:        "non-existent",
			expectedCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subnetPorts := subnetPortService.ListSubnetPortByStsUid(tt.ns, tt.stsUid)
			assert.Equal(t, tt.expectedCount, len(subnetPorts))
		})
	}
}

func TestSubnetPortService_AllocateAndReleasePortFromSubnet(t *testing.T) {
	subnetPath := "subnet-path-1"
	subnetId := "subnet-id-1"
	// 1. Test standard IPv4 execution track
	subnet1 := &model.VpcSubnet{
		Ipv4SubnetSize: common.Int64(16),
		IpAddresses:    []string{"10.0.0.1/28"},
		Path:           &subnetPath,
		Id:             &subnetId,
		IpAddressType:  common.String(model.VpcSubnet_IP_ADDRESS_TYPE_IPV4),
		SubnetDhcpConfig: &model.SubnetDhcpConfig{
			Mode: common.String("DHCP_RELAY"),
		},
	}
	subnetPortService := createSubnetPortService(t)
	// Reset Subnet totalIP without SubnetPort does not influence the port count info
	subnetPortService.ResetSubnetTotalIP(subnetPath)

	ok, err := subnetPortService.AllocatePortFromSubnet(subnet1, false, v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeNone, nil)
	assert.True(t, ok)
	require.NoError(t, err)

	// Verify counter adjustments via internal Store check
	if obj, existed := subnetPortService.SubnetPortStore.PortCountInfo.Load(subnetPath); existed {
		info := obj.(*CountInfo)
		assert.Equal(t, 1, info.dirtyDhcpCount)
		assert.Equal(t, 0, info.dirtyDhcpCountIPv6)
	}

	empty := subnetPortService.IsEmptySubnet(subnetPath)
	assert.False(t, empty)
	subnetPortService.ReleasePortInSubnet(subnetPath, v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeNone, nil)
	empty = subnetPortService.IsEmptySubnet(subnetPath)
	assert.True(t, empty)

	// Update Subnet as exhausted and check port cannot be allocated
	subnetPortService.updateExhaustedSubnet(subnetPath)
	// Reset Subnet totalIP does not change other port count info
	subnetPortService.ResetSubnetTotalIP(subnetPath)
	ok, err = subnetPortService.AllocatePortFromSubnet(subnet1, false, v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeNone, nil)
	assert.False(t, ok)
	assert.Nil(t, err)

	// 2. Test Dual-Stack Stack counter alignment
	subnetPortService.SubnetPortStore.PortCountInfo.Delete(subnetPath) // Clear previous tracking context
	dualStackSubnet := &model.VpcSubnet{
		Path:          &subnetPath,
		Id:            &subnetId,
		IpAddressType: common.String(model.VpcSubnet_IP_ADDRESS_TYPE_IPV4_IPV6),
		SubnetDhcpConfig: &model.SubnetDhcpConfig{
			Mode: common.String("DHCP_RELAY"),
		},
		SubnetDhcpv6Config: &model.SubnetDhcpv6Config{
			Mode: common.String("DHCP_RELAY"),
		},
		Ipv4SubnetSize: common.Int64(16),
	}

	ok, err = subnetPortService.AllocatePortFromSubnet(dualStackSubnet, false, v1alpha1.IPAddressTypeIPv4IPv6, v1alpha1.StaticIPAllocationTypeNone, nil)
	assert.True(t, ok)
	require.NoError(t, err)

	if obj, existed := subnetPortService.SubnetPortStore.PortCountInfo.Load(subnetPath); existed {
		info := obj.(*CountInfo)
		assert.Equal(t, 1, info.dirtyDhcpCount)
		assert.Equal(t, 1, info.dirtyDhcpCountIPv6)
	}
}

func TestSubnetPortService_AllocatePortFromSubnet(t *testing.T) {
	subnetPath := "subnet-path-1"
	subnetId := "subnet-id-1"
	staticSubnet := &model.VpcSubnet{
		Ipv4SubnetSize: common.Int64(16),
		IpAddresses:    []string{"10.0.0.1/28"},
		Path:           &subnetPath,
		Id:             &subnetId,
		IpAddressType:  common.String(model.VpcSubnet_IP_ADDRESS_TYPE_IPV4),
		AdvancedConfig: &model.SubnetAdvancedConfig{
			StaticIpAllocation: &model.StaticIpAllocation{Enabled: common.Bool(true)},
		},
		SubnetDhcpConfig: &model.SubnetDhcpConfig{Mode: common.String("DHCP_DEACTIVATED")},
	}

	staticIPv6Subnet := &model.VpcSubnet{
		Path:          &subnetPath,
		Id:            &subnetId,
		IpAddressType: common.String(model.VpcSubnet_IP_ADDRESS_TYPE_IPV6),
		AdvancedConfig: &model.SubnetAdvancedConfig{
			StaticIpAllocation: &model.StaticIpAllocation{Enabled: common.Bool(true)},
		},
		SubnetDhcpv6Config: &model.SubnetDhcpv6Config{Mode: common.String("DHCP_DEACTIVATED")},
	}

	dhcpServerIPv6Subnet := &model.VpcSubnet{
		Path:               &subnetPath,
		Id:                 &subnetId,
		IpAddressType:      common.String(model.VpcSubnet_IP_ADDRESS_TYPE_IPV6),
		SubnetDhcpv6Config: &model.SubnetDhcpv6Config{Mode: common.String("DHCP_SERVER")},
	}

	dualStackStaticSubnet := &model.VpcSubnet{
		Ipv4SubnetSize: common.Int64(16),
		IpAddresses:    []string{"10.0.0.1/28"},
		Path:           &subnetPath,
		Id:             &subnetId,
		IpAddressType:  common.String(model.VpcSubnet_IP_ADDRESS_TYPE_IPV4_IPV6),
		AdvancedConfig: &model.SubnetAdvancedConfig{
			StaticIpAllocation: &model.StaticIpAllocation{Enabled: common.Bool(true)},
		},
		SubnetDhcpConfig:   &model.SubnetDhcpConfig{Mode: common.String("DHCP_DEACTIVATED")},
		SubnetDhcpv6Config: &model.SubnetDhcpv6Config{Mode: common.String("DHCP_DEACTIVATED")},
	}

	staticSubnetWithStaticIPAllocationDisabled := &model.VpcSubnet{
		Ipv4SubnetSize: common.Int64(16),
		IpAddresses:    []string{"10.0.0.1/28"},
		Path:           &subnetPath,
		Id:             &subnetId,
		AdvancedConfig: &model.SubnetAdvancedConfig{
			StaticIpAllocation: &model.StaticIpAllocation{Enabled: common.Bool(false)},
		},
		SubnetDhcpConfig: &model.SubnetDhcpConfig{Mode: common.String("DHCP_DEACTIVATED")},
	}

	dhcpServerSubnet := &model.VpcSubnet{
		Ipv4SubnetSize:   common.Int64(16),
		IpAddresses:      []string{"10.0.0.1/28"},
		Path:             &subnetPath,
		Id:               &subnetId,
		SubnetDhcpConfig: &model.SubnetDhcpConfig{Mode: common.String("DHCP_SERVER")},
	}

	dhcpRelaySubnet := &model.VpcSubnet{
		Ipv4SubnetSize:   common.Int64(16),
		IpAddresses:      []string{"10.0.0.0/28", "2001:db8::/64"},
		Path:             &subnetPath,
		Id:               &subnetId,
		SubnetDhcpConfig: &model.SubnetDhcpConfig{Mode: common.String("DHCP_RELAY")},
	}

	dhcpRelaySubnet1 := &model.VpcSubnet{
		IpAddresses:      []string{"10.0.0.0/30", "2001:db8::/64"},
		Path:             &subnetPath,
		Id:               &subnetId,
		SubnetDhcpConfig: &model.SubnetDhcpConfig{Mode: common.String("DHCP_RELAY")},
	}

	// mixedModeSubnet has both DHCP and static IP allocation enabled at the same time
	// (mixed mode): some SubnetPorts on it draw their IPv4 from the DHCP pool, others
	// from the static pool, decided per-port by StaticIPAllocationType.
	mixedModeSubnet := &model.VpcSubnet{
		Ipv4SubnetSize: common.Int64(16),
		IpAddresses:    []string{"10.0.0.1/28"},
		Path:           &subnetPath,
		Id:             &subnetId,
		AdvancedConfig: &model.SubnetAdvancedConfig{
			StaticIpAllocation: &model.StaticIpAllocation{Enabled: common.Bool(true)},
		},
		SubnetDhcpConfig: &model.SubnetDhcpConfig{Mode: common.String("DHCP_SERVER")},
	}

	tests := []struct {
		name                   string
		subnet                 *model.VpcSubnet
		sharedSubnet           bool
		interfaceIPType        v1alpha1.IPAddressType // Added to test struct
		staticIPAllocationType v1alpha1.StaticIPAllocationType
		addressBindings        []v1alpha1.PortAddressBinding
		prepareFunc            func(service *SubnetPortService) *gomonkey.Patches
		expectedValue          bool
		expectedErr            string
	}{
		{
			name:                   "Failed to get subnet static ip pool",
			subnet:                 staticSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.NSXClient.IPPoolClient = &mockErrorIPPoolClient{err: fmt.Errorf("mock static error")}
				return nil
			},
			expectedValue: false,
			expectedErr:   "mock static error",
		},
		{
			name:            "Failed to get subnet dhcp server config stats",
			subnet:          dhcpServerSubnet,
			interfaceIPType: v1alpha1.IPAddressTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				return gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.DhcpServerConfigStatsClient), "Get", func(_ *fakeStatsClient, _, _, _, _ string, _ *string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.DhcpServerStatistics, error) {
					return model.DhcpServerStatistics{}, fmt.Errorf("mock dhcp error")
				})
			},
			expectedValue: false,
			expectedErr:   "mock dhcp error",
		},
		{
			name:                   "Allocate SubnetPort from static Subnet failed",
			subnet:                 staticSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{
					getFunc: func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, poolIdParam string) (model.IpAddressPool, error) {
						return model.IpAddressPool{
							PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("0")},
						}, nil
					},
				}
				return nil
			},
			expectedValue: false,
		},
		{
			name:            "Allocate SubnetPort from dhcp server Subnet failed",
			subnet:          dhcpServerSubnet,
			interfaceIPType: v1alpha1.IPAddressTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				return gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.DhcpServerConfigStatsClient), "Get", func(_ *fakeStatsClient, _, _, _, _ string, _ *string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.DhcpServerStatistics, error) {
					return model.DhcpServerStatistics{
						IpPoolStats: []model.DhcpIpPoolUsage{{PoolSize: common.Int64(0)}},
					}, nil
				})
			},
			expectedValue: false,
		},
		{
			name:            "Allocate SubnetPort from dhcp relay Subnet failed",
			subnet:          dhcpRelaySubnet1,
			interfaceIPType: v1alpha1.IPAddressTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				return nil
			},
			expectedValue: false,
		},
		{
			name:                   "Allocate SubnetPort from static subnet with staticIpAllocation disabled failed",
			subnet:                 staticSubnetWithStaticIPAllocationDisabled,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				return nil
			},
			expectedValue: true,
		},
		{
			name:                   "Allocate SubnetPort from static Subnet",
			subnet:                 staticSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{
					getFunc: func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, poolIdParam string) (model.IpAddressPool, error) {
						return model.IpAddressPool{
							PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("10")},
						}, nil
					},
				}
				return nil
			},
			expectedValue: true,
		},
		{
			name:                   "Allocate SubnetPort from static shared Subnet failed",
			subnet:                 staticSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{
					getFunc: func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, poolIdParam string) (model.IpAddressPool, error) {
						return model.IpAddressPool{
							PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("10"), RequestedIpAllocations: common.Int64(10)},
						}, nil
					},
				}
				return nil
			},
			expectedValue: false,
			sharedSubnet:  true,
		},
		{
			name:            "Allocate SubnetPort from dhcp server Subnet",
			subnet:          dhcpServerSubnet,
			interfaceIPType: v1alpha1.IPAddressTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				return gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.DhcpServerConfigStatsClient), "Get", func(_ *fakeStatsClient, _, _, _, _ string, _ *string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.DhcpServerStatistics, error) {
					return model.DhcpServerStatistics{
						IpPoolStats: []model.DhcpIpPoolUsage{{PoolSize: common.Int64(10)}},
					}, nil
				})
			},
			expectedValue: true,
		},
		{
			name:            "Allocate SubnetPort from dhcp relay Subnet",
			subnet:          dhcpRelaySubnet,
			interfaceIPType: v1alpha1.IPAddressTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				return nil
			},
			expectedValue: true,
		},
		{
			name:                   "Failed to get static-ipv6-default pool",
			subnet:                 staticIPv6Subnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv6,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv6,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.NSXClient.IPPoolClient = &mockErrorIPPoolClient{err: fmt.Errorf("mock ipv6 static pool error")}
				return nil
			},
			expectedValue: false,
			expectedErr:   "mock ipv6 static pool error",
		},
		{
			name:                   "Allocate SubnetPort from static IPv6 Subnet successful",
			subnet:                 staticIPv6Subnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv6,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv6,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{
					getFunc: func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, poolIdParam string) (model.IpAddressPool, error) {
						if poolIdParam == "static-ipv6-default" {
							return model.IpAddressPool{
								PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("20")},
							}, nil
						}
						return model.IpAddressPool{}, nil
					},
				}
				return nil
			},
			expectedValue: true,
		},
		{
			name:                   "Reject SubnetPort when static IPv6 pool usage is unavailable",
			subnet:                 staticIPv6Subnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv6,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv6,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{
					getFunc: func(_, _, _, _, _ string) (model.IpAddressPool, error) {
						return model.IpAddressPool{}, nil
					},
				}
				return nil
			},
			expectedErr: "missing total_ips_count",
		},
		{
			name:                   "Reject shared SubnetPort when the IPv6 exact count is missing",
			subnet:                 staticIPv6Subnet,
			sharedSubnet:           true,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv6,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv6,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{
					getFunc: func(_, _, _, _, _ string) (model.IpAddressPool, error) {
						return model.IpAddressPool{PoolUsage: &model.PolicyPoolUsage{TotalIps: common.Int64(32)}}, nil
					},
				}
				return nil
			},
			expectedErr: "missing total_ips_count",
		},
		{
			name:                   "Allocate Dual-Stack SubnetPort failed due to IPv4 starvation",
			subnet:                 dualStackStaticSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4IPv6,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4IPv6,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{
					getFunc: func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, poolIdParam string) (model.IpAddressPool, error) {
						if poolIdParam == "static-ipv4-default" {
							return model.IpAddressPool{
								PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("0")},
							}, nil
						}
						return model.IpAddressPool{
							PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("100")},
						}, nil
					},
				}
				return nil
			},
			expectedValue: false,
		},
		{
			name:                   "Allocate Dual-Stack SubnetPort failed due to IPv6 starvation",
			subnet:                 dualStackStaticSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4IPv6,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4IPv6,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{
					getFunc: func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, poolIdParam string) (model.IpAddressPool, error) {
						if poolIdParam == "static-ipv4-default" {
							return model.IpAddressPool{
								PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("10")},
							}, nil
						}
						if poolIdParam == "static-ipv6-default" {
							return model.IpAddressPool{
								PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("0")},
							}, nil
						}
						return model.IpAddressPool{}, nil
					},
				}
				return nil
			},
			expectedValue: false,
		},
		{
			name:                   "Allocate SubnetPort from DHCPv6 server Subnet with large PoolSize (> int64)",
			subnet:                 dhcpServerIPv6Subnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv6,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				patches.ApplyMethod(reflect.TypeOf(service.NSXClient.DhcpServerConfigStatsClient), "Get", func(_ *fakeStatsClient, _, _, _, _ string, _ *string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.DhcpServerStatistics, error) {
					return model.DhcpServerStatistics{
						DhcpIpv6: &model.DhcpIpv6Statistics{
							IpPoolStats: []model.DhcpIpv6IpPoolUsage{
								{
									PoolSize:        common.String("18446744073709551616"), // 2^64 > max int64
									AllocatedNumber: common.String("10"),
								},
							},
						},
					}, nil
				})
				return patches
			},
			expectedValue: true,
		},
		{
			name: "Allocate SubnetPort from DHCPv6 stateless server Subnet failed when large PoolSize is exhausted",
			subnet: &model.VpcSubnet{
				Path:               &subnetPath,
				Id:                 &subnetId,
				IpAddressType:      common.String(model.VpcSubnet_IP_ADDRESS_TYPE_IPV6),
				SubnetDhcpv6Config: &model.SubnetDhcpv6Config{Mode: common.String(model.SubnetDhcpv6Config_MODE_SERVER_STATELESS)},
			},
			sharedSubnet:           true,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv6,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				patches.ApplyMethod(reflect.TypeOf(service.NSXClient.DhcpServerConfigStatsClient), "Get", func(_ *fakeStatsClient, _, _, _, _ string, _ *string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.DhcpServerStatistics, error) {
					return model.DhcpServerStatistics{
						DhcpIpv6: &model.DhcpIpv6Statistics{
							IpPoolStats: []model.DhcpIpv6IpPoolUsage{
								{
									PoolSize:        common.String("18446744073709551616"),
									AllocatedNumber: common.String("18446744073709551616"),
								},
							},
						},
					}, nil
				})
				return patches
			},
			expectedValue: false,
		},
		{
			// Mixed mode: subnet has both DHCP_SERVER and static IP allocation enabled.
			// A SubnetPort requesting a static IPv4 must be checked against the static
			// pool, never the DHCP pool. We prove this by making the DHCP stats call
			// error out - if the code wrongly consulted it, the test would fail.
			name:                   "Mixed mode Subnet - static-sourced port checks static pool only",
			subnet:                 mixedModeSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.IPPoolClient), "Get", func(_ *fakeIPPoolClient, _, _, _, _, _ string) (model.IpAddressPool, error) {
					return model.IpAddressPool{
						PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("5")},
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(service.NSXClient.DhcpServerConfigStatsClient), "Get", func(_ *fakeStatsClient, _, _, _, _ string, _ *string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.DhcpServerStatistics, error) {
					return model.DhcpServerStatistics{}, fmt.Errorf("dhcp pool must not be checked for a static-sourced port")
				})
				return patches
			},
			expectedValue: true,
		},
		{
			// Same mixed mode subnet, but this port has no static allocation (DHCP-sourced
			// IPv4). It must be checked against the DHCP pool, never the static pool.
			name:                   "Mixed mode Subnet - dhcp-sourced port checks dhcp pool only",
			subnet:                 mixedModeSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.DhcpServerConfigStatsClient), "Get", func(_ *fakeStatsClient, _, _, _, _ string, _ *string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.DhcpServerStatistics, error) {
					return model.DhcpServerStatistics{
						IpPoolStats: []model.DhcpIpPoolUsage{{PoolSize: common.Int64(5)}},
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(service.NSXClient.IPPoolClient), "Get", func(_ *fakeIPPoolClient, _, _, _, _, _ string) (model.IpAddressPool, error) {
					return model.IpAddressPool{}, fmt.Errorf("static pool must not be checked for a dhcp-sourced port")
				})
				return patches
			},
			expectedValue: true,
		},
		{
			// Regression test: an existing DHCP-sourced port already realized on the
			// mixed-mode Subnet must not count against the static pool's capacity when
			// checking a new static-sourced port. Before this fix, existingIPCount
			// counted every realized port on the Subnet regardless of which pool it
			// drew from, so a lone DHCP-sourced port could falsely exhaust a small
			// static pool it never actually touched.
			name:                   "Mixed mode Subnet - existing dhcp-sourced port does not count against static pool",
			subnet:                 mixedModeSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				existingDhcpPort := &model.VpcSubnetPort{
					Id:         common.String("existing-dhcp-port"),
					Path:       common.String(subnetPath + "/ports/existing-dhcp-port"),
					ParentPath: &subnetPath,
					Attachment: &model.PortAttachment{
						AllocateAddresses: common.String("NONE"),
					},
				}
				service.SubnetPortStore.Add(existingDhcpPort)
				// TotalIpsCount is "2" because the test harness calls AllocatePortFromSubnet
				// twice when expectedValue is true, so capacity must cover both calls
				// (1 IP each). If the existing DHCP port were wrongly counted against the
				// static pool, even a single call would fail here.
				return gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.IPPoolClient), "Get", func(_ *fakeIPPoolClient, _, _, _, _, _ string) (model.IpAddressPool, error) {
					return model.IpAddressPool{
						PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("2")},
					}, nil
				})
			},
			expectedValue: true,
		},
		{
			// Mixed mode: the static pool is exhausted while the DHCP pool still has
			// room. A static-sourced port must be rejected, not silently allowed
			// through by looking at the (irrelevant) DHCP pool's capacity.
			name:                   "Mixed mode Subnet - static pool exhausted, dhcp pool available",
			subnet:                 mixedModeSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.IPPoolClient), "Get", func(_ *fakeIPPoolClient, _, _, _, _, _ string) (model.IpAddressPool, error) {
					return model.IpAddressPool{
						PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("0")},
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(service.NSXClient.DhcpServerConfigStatsClient), "Get", func(_ *fakeStatsClient, _, _, _, _ string, _ *string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.DhcpServerStatistics, error) {
					return model.DhcpServerStatistics{
						IpPoolStats: []model.DhcpIpPoolUsage{{PoolSize: common.Int64(100)}},
					}, nil
				})
				return patches
			},
			expectedValue: false,
		},
		{
			// Mixed mode: the DHCP pool is exhausted while the static pool still has
			// room. A dhcp-sourced port must be rejected, not silently allowed through
			// by looking at the (irrelevant) static pool's capacity.
			name:                   "Mixed mode Subnet - dhcp pool exhausted, static pool available",
			subnet:                 mixedModeSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.DhcpServerConfigStatsClient), "Get", func(_ *fakeStatsClient, _, _, _, _ string, _ *string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.DhcpServerStatistics, error) {
					return model.DhcpServerStatistics{
						IpPoolStats: []model.DhcpIpPoolUsage{{PoolSize: common.Int64(0)}},
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(service.NSXClient.IPPoolClient), "Get", func(_ *fakeIPPoolClient, _, _, _, _, _ string) (model.IpAddressPool, error) {
					return model.IpAddressPool{
						PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("100")},
					}, nil
				})
				return patches
			},
			expectedValue: false,
		},
		{
			// Multi-IP addressBindings: 2 IPv4 addresses requested on a static pool
			// with sufficient capacity. The harness releases explicit addresses
			// before checking that the same request can be retried.
			name:                   "Multi-IP addressBindings fits in static pool capacity",
			subnet:                 staticSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			addressBindings: []v1alpha1.PortAddressBinding{
				{MACAddress: "00:11:22:33:44:55"},
				{IPAddress: "10.0.0.2", MACAddress: "00:11:22:33:44:55"},
			},
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				return gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.IPPoolClient), "Get", func(_ *fakeIPPoolClient, _, _, _, _, _ string) (model.IpAddressPool, error) {
					return model.IpAddressPool{
						PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("4")},
					}, nil
				})
			},
			expectedValue: true,
		},
		{
			// Multi-IP addressBindings: 3 IPv4 addresses requested but the static pool
			// only has room for 2 - must be rejected, not silently accepted as if only
			// 1 IP were being requested.
			name:                   "Multi-IP addressBindings exceeds static pool capacity",
			subnet:                 staticSubnet,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			addressBindings: []v1alpha1.PortAddressBinding{
				{MACAddress: "00:11:22:33:44:55"},
				{IPAddress: "10.0.0.2", MACAddress: "00:11:22:33:44:55"},
				{IPAddress: "10.0.0.3", MACAddress: "00:11:22:33:44:55"},
			},
			prepareFunc: func(service *SubnetPortService) *gomonkey.Patches {
				return gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient.IPPoolClient), "Get", func(_ *fakeIPPoolClient, _, _, _, _, _ string) (model.IpAddressPool, error) {
					return model.IpAddressPool{
						PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String("2")},
					}, nil
				})
			},
			expectedValue: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subnetPortService := createSubnetPortService(t)
			patches := tt.prepareFunc(subnetPortService)
			if patches != nil {
				defer patches.Reset()
			}

			canAllocate, err := subnetPortService.AllocatePortFromSubnet(tt.subnet, tt.sharedSubnet, tt.interfaceIPType, tt.staticIPAllocationType, tt.addressBindings)
			assert.Equal(t, tt.expectedValue, canAllocate)
			if tt.expectedErr != "" {
				assert.NotNil(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
			}

			if tt.expectedValue {
				// A second port cannot reserve the same explicit IP until the first
				// reservation is released. Keep repeated capacity checks for auto IPs.
				if requested, _ := util.RequestedBindingIPs(tt.addressBindings); len(requested) > 0 {
					subnetPortService.ReleasePortInSubnet(*tt.subnet.Path, tt.interfaceIPType, tt.staticIPAllocationType, tt.addressBindings)
				}
				canAllocate, err = subnetPortService.AllocatePortFromSubnet(tt.subnet, tt.sharedSubnet, tt.interfaceIPType, tt.staticIPAllocationType, tt.addressBindings)
				assert.Equal(t, tt.expectedValue, canAllocate)
				if tt.expectedErr != "" {
					assert.NotNil(t, err)
					assert.Contains(t, err.Error(), tt.expectedErr)
				} else {
					assert.Nil(t, err)
				}
			}
		})
	}
}

func TestAllocatePortFromSubnet_DHCPv6RelayCapacity(t *testing.T) {
	for _, test := range []struct {
		name        string
		prefix      *int64
		cidrs       []string
		allocations int
		checkFull   bool
		wantError   bool
	}{
		{name: "default /64 supports allocation", allocations: 1},
		{name: "explicit /125 overrides mixed CIDRs", prefix: common.Int64(125), cidrs: []string{"192.0.2.0/24", "2001:db8::/64"}, allocations: 4, checkFull: true},
		{name: "falls back to IPv6 CIDRs only", cidrs: []string{"192.0.2.0/24", "2001:db8::/126", "2001:db8::4/127"}, allocations: 2, checkFull: true},
		{name: "reserved addresses exhaust /127", prefix: common.Int64(127), checkFull: true},
		{name: "invalid prefix rejected", prefix: common.Int64(129), wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := createSubnetPortService(t)
			service.NSXClient.DhcpServerConfigStatsClient = nil
			subnet := &model.VpcSubnet{
				Path:             common.String("/orgs/default/projects/default/vpcs/vpc/subnets/subnet"),
				Ipv6PrefixLength: test.prefix,
				IpAddresses:      test.cidrs,
				SubnetDhcpv6Config: &model.SubnetDhcpv6Config{
					Mode: common.String(model.SubnetDhcpv6Config_MODE_RELAY),
				},
			}
			allocate := func() (bool, error) {
				return service.AllocatePortFromSubnet(subnet, false, v1alpha1.IPAddressTypeIPv6, v1alpha1.StaticIPAllocationTypeNone, nil)
			}
			if test.wantError {
				ok, err := allocate()
				require.ErrorContains(t, err, "invalid IPv6 prefix length")
				require.False(t, ok)
				return
			}
			for attempt := 0; attempt < test.allocations; attempt++ {
				ok, err := allocate()
				require.NoError(t, err)
				require.True(t, ok)
			}
			if test.checkFull {
				ok, err := allocate()
				require.NoError(t, err)
				require.False(t, ok)
			}
			service.updateExhaustedSubnet(*subnet.Path)
			ok, err := allocate()
			require.NoError(t, err)
			require.False(t, ok)
		})
	}
}

func TestAllocatePortFromSubnet_DHCPv6RelayCapacityReset(t *testing.T) {
	service := createSubnetPortService(t)
	subnet := &model.VpcSubnet{
		Path:             common.String("/orgs/default/projects/default/vpcs/vpc/subnets/subnet"),
		Ipv6PrefixLength: common.Int64(126),
		SubnetDhcpv6Config: &model.SubnetDhcpv6Config{
			Mode: common.String(model.SubnetDhcpv6Config_MODE_RELAY),
		},
	}
	allocate := func(want bool) {
		t.Helper()
		ok, err := service.AllocatePortFromSubnet(subnet, false, v1alpha1.IPAddressTypeIPv6, v1alpha1.StaticIPAllocationTypeNone, nil)
		require.NoError(t, err)
		require.Equal(t, want, ok)
	}

	allocate(false)
	patches := gomonkey.ApplyMethod(service.NSXClient, "NSXCheckVersion", func(_ *nsx.Client, _ int) bool { return true })
	defer patches.Reset()
	patches.ApplyMethod(reflect.TypeOf(service.NSXClient.DhcpServerConfigStatsClient), "Get", func(_ *fakeStatsClient, _, _, _, _ string, _ *string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.DhcpServerStatistics, error) {
		return model.DhcpServerStatistics{
			DhcpIpv6: &model.DhcpIpv6Statistics{
				IpPoolStats: []model.DhcpIpv6IpPoolUsage{{PoolSize: common.String("1")}},
			},
		}, nil
	})
	subnet.SubnetDhcpv6Config.Mode = common.String(model.SubnetDhcpv6Config_MODE_SERVER)
	allocate(true)
	service.ReleasePortInSubnet(*subnet.Path, v1alpha1.IPAddressTypeIPv6, v1alpha1.StaticIPAllocationTypeNone, nil)
	subnet.SubnetDhcpv6Config.Mode = common.String(model.SubnetDhcpv6Config_MODE_RELAY)
	allocate(false)
	subnet.Ipv6PrefixLength = common.Int64(125)
	allocate(false)
	service.ResetSubnetTotalIP(*subnet.Path)
	for attempt := 0; attempt < 4; attempt++ {
		allocate(true)
	}
	allocate(false)
}

func TestDHCPv6MissingStatsHonorsExhaustion(t *testing.T) {
	service := createSubnetPortService(t)
	subnet := &model.VpcSubnet{
		Path:               common.String("/orgs/default/projects/default/vpcs/vpc/subnets/subnet"),
		SubnetDhcpv6Config: &model.SubnetDhcpv6Config{Mode: common.String(model.SubnetDhcpv6Config_MODE_SERVER)},
	}
	for _, supported := range []bool{false, true} {
		t.Run(fmt.Sprintf("supported=%t", supported), func(t *testing.T) {
			patches := gomonkey.ApplyMethod(service.NSXClient, "NSXCheckVersion", func(_ *nsx.Client, _ int) bool { return supported })
			defer patches.Reset()
			info := &CountInfo{exhaustedCheckTime: time.Now()}
			check := func(want bool) {
				t.Helper()
				ok, err := service.checkIPv6Capacity(subnet, false, info, common.VPCResourceInfo{}, false, 1)
				require.NoError(t, err)
				require.Equal(t, want, ok)
			}
			check(false)
			info.exhaustedCheckTime = time.Now().Add(-IPReleaseTime)
			check(true)
		})
	}
}

func TestAllocatePortFromSubnet_DHCPv4RelayPrefersCIDR(t *testing.T) {
	service := createSubnetPortService(t)
	subnet := &model.VpcSubnet{
		Path:             common.String("/orgs/default/projects/default/vpcs/vpc/subnets/subnet"),
		Ipv4SubnetSize:   common.Int64(16),
		IpAddresses:      []string{"192.0.2.0/29", "2001:db8::/64"},
		SubnetDhcpConfig: &model.SubnetDhcpConfig{Mode: common.String(model.SubnetDhcpConfig_MODE_RELAY)},
	}
	for allocation := 0; allocation < 5; allocation++ {
		ok, err := service.AllocatePortFromSubnet(subnet, false, v1alpha1.IPAddressTypeIPv4, "", nil)
		require.NoError(t, err)
		require.Equal(t, allocation < 4, ok)
	}
}

func TestStaticIPv4PoolSize(t *testing.T) {
	for _, test := range []struct {
		name      string
		exact     *string
		legacy    *int64
		want      bool
		wantError string
	}{
		{name: "exact zero wins over legacy", exact: common.String("0"), legacy: common.Int64(10)},
		{name: "exact positive count permits an allocation", exact: common.String("1"), want: true},
		{name: "legacy total permits an allocation", legacy: common.Int64(1), want: true},
		{name: "legacy zero means exhausted", legacy: common.Int64(0)},
		{name: "missing both counts", wantError: "missing total_ips_count"},
		{name: "malformed exact count", exact: common.String("invalid"), legacy: common.Int64(10), wantError: "invalid total_ips_count"},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := createSubnetPortService(t)
			service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{getFunc: func(_, _, _, _, _ string) (model.IpAddressPool, error) {
				return model.IpAddressPool{PoolUsage: &model.PolicyPoolUsage{
					TotalIpsCount: test.exact,
					TotalIps:      test.legacy,
				}}, nil
			}}
			subnet := &model.VpcSubnet{
				Path:           common.String("/orgs/default/projects/default/vpcs/vpc/subnets/subnet"),
				AdvancedConfig: &model.SubnetAdvancedConfig{StaticIpAllocation: &model.StaticIpAllocation{Enabled: common.Bool(true)}},
			}
			ok, err := service.AllocatePortFromSubnet(subnet, false, v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeIPv4, nil)
			require.Equal(t, test.want, ok)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestAllocatePortFromSubnet_StaticIPv6ExactPoolSize(t *testing.T) {
	const largePool = "18446744073709551614"
	for _, test := range []struct {
		name      string
		total     string
		shared    bool
		requested int64
		want      bool
		wantError bool
	}{
		{name: "large pool permits an allocation", total: largePool, want: true},
		{name: "exact zero means exhausted", total: "0"},
		{name: "shared pool has one address left", total: "9223372036854775808", shared: true, requested: 9223372036854775807, want: true},
		{name: "shared pool exhausted", total: "9223372036854775807", shared: true, requested: 9223372036854775807},
		{name: "malformed total", total: "invalid", wantError: true},
		{name: "negative total", total: "-1", wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := createSubnetPortService(t)
			subnet := &model.VpcSubnet{
				Path: common.String("/orgs/default/projects/default/vpcs/vpc/subnets/subnet"),
				AdvancedConfig: &model.SubnetAdvancedConfig{
					StaticIpAllocation: &model.StaticIpAllocation{Enabled: common.Bool(true)},
				},
			}
			service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{
				getFunc: func(_, _, _, _, poolID string) (model.IpAddressPool, error) {
					require.Equal(t, "static-ipv6-default", poolID)
					return model.IpAddressPool{PoolUsage: &model.PolicyPoolUsage{
						TotalIpsCount:          common.String(test.total),
						RequestedIpAllocations: common.Int64(test.requested),
					}}, nil
				},
			}
			ok, err := service.AllocatePortFromSubnet(subnet, test.shared, v1alpha1.IPAddressTypeIPv6, v1alpha1.StaticIPAllocationTypeIPv6, nil)
			require.Equal(t, test.want, ok)
			if test.wantError {
				require.ErrorContains(t, err, "invalid total_ips_count")
				return
			}
			require.NoError(t, err)
			info, exists := service.SubnetPortStore.PortCountInfo.Load(*subnet.Path)
			require.True(t, exists)
			require.Equal(t, test.total, info.(*CountInfo).totalStaticIPv6.String())
		})
	}
}

// An exhausted pool must recover after expansion
// without restarting the operator or resetting its in-flight reservations.
func TestAllocatePortFromSubnet_StaticPoolResize(t *testing.T) {
	for _, tc := range []struct {
		name       string
		ipType     v1alpha1.IPAddressType
		staticType v1alpha1.StaticIPAllocationType
	}{
		{"IPv4", v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeIPv4},
		{"IPv6", v1alpha1.IPAddressTypeIPv6, v1alpha1.StaticIPAllocationTypeIPv6},
		{"DualStack", v1alpha1.IPAddressTypeIPv4IPv6, v1alpha1.StaticIPAllocationTypeIPv4IPv6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := createSubnetPortService(t)
			subnet := &model.VpcSubnet{
				Path: common.String("/orgs/default/projects/default/vpcs/vpc/subnets/subnet"),
				AdvancedConfig: &model.SubnetAdvancedConfig{
					StaticIpAllocation: &model.StaticIpAllocation{Enabled: common.Bool(true)},
				},
			}
			total := int64(3)
			poolReads := 0
			service.NSXClient.IPPoolClient = &mockFuncIPPoolClient{
				getFunc: func(_, _, _, _, _ string) (model.IpAddressPool, error) {
					poolReads++
					return model.IpAddressPool{PoolUsage: &model.PolicyPoolUsage{TotalIpsCount: common.String(fmt.Sprint(total))}}, nil
				},
			}
			allocate := func(want bool) {
				t.Helper()
				ok, err := service.AllocatePortFromSubnet(subnet, false, tc.ipType, tc.staticType, nil)
				require.NoError(t, err)
				require.Equal(t, want, ok)
			}
			for i := 0; i < 3; i++ {
				allocate(true)
			}
			allocate(false)
			// Repeated checks reuse capacity until a pool update invalidates it.
			allocate(false)
			readsPerRefresh := 1
			if tc.ipType == v1alpha1.IPAddressTypeIPv4IPv6 {
				readsPerRefresh = 2
			}
			require.Equal(t, readsPerRefresh, poolReads)
			total = 5
			service.ResetSubnetTotalIP(*subnet.Path)
			allocate(true)
			allocate(true)
			allocate(false)
			// Shrink while requests are in flight: their reservations must survive.
			service.ReleasePortInSubnet(*subnet.Path, tc.ipType, tc.staticType, nil)
			total = 3
			service.ResetSubnetTotalIP(*subnet.Path)
			allocate(false)
			service.ReleasePortInSubnet(*subnet.Path, tc.ipType, tc.staticType, nil)
			service.ReleasePortInSubnet(*subnet.Path, tc.ipType, tc.staticType, nil)
			allocate(true)

			require.Equal(t, 3*readsPerRefresh, poolReads)
		})
	}
}

func createSubnetPortService(t *testing.T) *SubnetPortService {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()
	orgRootClient := mock_org_root.NewMockOrgRootClient(mockCtl)
	commonService := common.Service{
		Client: k8sClient,
		NSXClient: &nsx.Client{
			QueryClient:                 &fakeQueryClient{},
			PortClient:                  &fakePortClient{},
			IPPoolClient:                &fakeIPPoolClient{},
			DhcpServerConfigStatsClient: &fakeStatsClient{},
			RealizedEntitiesClient:      &fakeRealizedEntitiesClient{},
			PortStateClient:             &fakePortStateClient{},
			OrgRootClient:               orgRootClient,
			VifsClient:                  &fakeVifsClient{},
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
	builder, _ := common.PolicyPathVpcSubnetPort.NewPolicyTreeBuilder()
	return &SubnetPortService{
		Service: commonService,
		SubnetPortStore: &SubnetPortStore{ResourceStore: common.ResourceStore{
			Indexer: cache.NewIndexer(
				keyFunc,
				cache.Indexers{
					common.TagScopeSubnetPortCRUID: subnetPortIndexByCRUID,
					common.TagScopePodUID:          subnetPortIndexByPodUID,
					common.TagScopeVMNamespace:     subnetPortIndexNamespace,
					common.TagScopeNamespace:       subnetPortIndexPodNamespace,
					common.IndexKeySubnetPath:      subnetPortIndexBySubnetPath,
					common.TagScopeStatefulSetUID:  subnetPortIndexByStatefulSetUID,
					common.TagScopeStatefulSetName: subnetPortIndexByStatefulSetName,
				}),
			BindingType: model.VpcSubnetPortBindingType(),
		}},
		builder: builder,
	}
}

func TestSubnetPortService_portAlreadyRealized(t *testing.T) {
	service := &SubnetPortService{}
	nsxSubnetPortWithNONE := &model.VpcSubnetPort{
		Attachment: &model.PortAttachment{
			AllocateAddresses: common.String("NONE"),
		},
	}
	nsxSubnetPortWithBOTH := &model.VpcSubnetPort{
		Attachment: &model.PortAttachment{
			AllocateAddresses: common.String("BOTH"),
			Id:                common.String("attachment-id"),
		},
	}
	// SubnetPort: realized
	subnetPortReady := &v1alpha1.SubnetPort{
		Status: v1alpha1.SubnetPortStatus{
			Conditions: []v1alpha1.Condition{
				{
					Reason: "SubnetPortReady",
					Status: corev1.ConditionTrue,
				},
			},
			Attachment: v1alpha1.PortAttachment{
				ID: "some-id",
			},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{
					{
						IPAddress: "172.26.26.232",
						Gateway:   "some-gateway",
					},
				},
				MACAddress: "04:50:56:00:b4:24",
			},
		},
	}
	assert.True(t, service.portAlreadyRealized(subnetPortReady, nsxSubnetPortWithBOTH))
	ownedByPod := subnetPortReady.DeepCopy()
	ownedByPod.OwnerReferences = []metav1.OwnerReference{{Kind: "Pod", Name: "workload", UID: "pod-uid"}}
	assert.False(t, service.portAlreadyRealized(ownedByPod, nsxSubnetPortWithBOTH))
	ownedByPod.Status.Attachment.ID = *nsxSubnetPortWithBOTH.Attachment.Id
	assert.True(t, service.portAlreadyRealized(ownedByPod, nsxSubnetPortWithBOTH))

	// SubnetPort: not realized
	subnetPortNotReady := &v1alpha1.SubnetPort{
		Status: v1alpha1.SubnetPortStatus{},
	}
	assert.False(t, service.portAlreadyRealized(subnetPortNotReady, nsxSubnetPortWithNONE))

	// SubnetPort: not realized (wrong status)
	subnetPortWrong := &v1alpha1.SubnetPort{
		Status: v1alpha1.SubnetPortStatus{
			Conditions: []v1alpha1.Condition{
				{
					Reason: "SubnetPortReady",
					Status: corev1.ConditionFalse,
				},
			},
			Attachment: v1alpha1.PortAttachment{
				ID: "some-id",
			},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{
					{
						Gateway: "some-gateway",
					},
				},
			},
		},
	}
	assert.False(t, service.portAlreadyRealized(subnetPortWrong, nsxSubnetPortWithNONE))
	// SubnetPort: not realized (missing IP with AllocateAddresses=BOTH)

	// SubnetPort: multi-IP addressBindings (3 entries, same MAC), only 2 of 3 IPs realized -> not realized
	subnetPortMultiBindingPartial := &v1alpha1.SubnetPort{
		Spec: v1alpha1.SubnetPortSpec{
			AddressBindings: []v1alpha1.PortAddressBinding{
				{IPAddress: "172.26.26.10", MACAddress: "04:50:56:00:b4:24"},
				{IPAddress: "172.26.26.11", MACAddress: "04:50:56:00:b4:24"},
				{IPAddress: "172.26.26.12", MACAddress: "04:50:56:00:b4:24"},
			},
		},
		Status: v1alpha1.SubnetPortStatus{
			Attachment: v1alpha1.PortAttachment{
				ID: "some-id",
			},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{
					{IPAddress: "172.26.26.10", Gateway: "some-gateway"},
					{IPAddress: "172.26.26.11", Gateway: "some-gateway"},
				},
				MACAddress: "04:50:56:00:b4:24",
			},
		},
	}
	assert.False(t, service.portAlreadyRealized(subnetPortMultiBindingPartial, nsxSubnetPortWithBOTH))

	// SubnetPort: multi-IP addressBindings (3 entries, same MAC), all 3 IPs realized -> realized
	subnetPortMultiBindingFull := &v1alpha1.SubnetPort{
		Spec: subnetPortMultiBindingPartial.Spec,
		Status: v1alpha1.SubnetPortStatus{
			Conditions: []v1alpha1.Condition{
				{
					Reason: "SubnetPortReady",
					Status: corev1.ConditionTrue,
				},
			},
			Attachment: v1alpha1.PortAttachment{
				ID: "some-id",
			},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{
					{IPAddress: "172.26.26.10", Gateway: "some-gateway"},
					{IPAddress: "172.26.26.11", Gateway: "some-gateway"},
					{IPAddress: "172.26.26.12", Gateway: "some-gateway"},
				},
				MACAddress: "04:50:56:00:b4:24",
			},
		},
	}
	assert.True(t, service.portAlreadyRealized(subnetPortMultiBindingFull, nsxSubnetPortWithBOTH))

	nsxSubnetPortWithMACPOOL := &model.VpcSubnetPort{
		Attachment: &model.PortAttachment{
			AllocateAddresses: common.String("MAC_POOL"),
			Id:                common.String("attachment-id"),
		},
	}

	// DHCP subnet, no addressBindings: realized as soon as MAC lands, IP count is irrelevant
	// since AllocateAddresses is MAC_POOL, not BOTH/IP_POOL.
	subnetPortDHCPNoBindings := &v1alpha1.SubnetPort{
		Spec: v1alpha1.SubnetPortSpec{
			StaticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
		},
		Status: v1alpha1.SubnetPortStatus{
			Conditions: []v1alpha1.Condition{
				{Reason: "SubnetPortReady", Status: corev1.ConditionTrue},
			},
			Attachment: v1alpha1.PortAttachment{ID: "some-id"},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{{Gateway: "some-gateway"}},
				MACAddress:  "04:50:56:00:b4:24",
			},
		},
	}
	assert.True(t, service.portAlreadyRealized(subnetPortDHCPNoBindings, nsxSubnetPortWithMACPOOL))

	// DHCP subnet, multiple MAC-only addressBindings (pool-allocated, sharing one MAC):
	// still realized as soon as MAC lands, regardless of how many bindings were requested.
	subnetPortDHCPMultiBindings := &v1alpha1.SubnetPort{
		Spec: v1alpha1.SubnetPortSpec{
			StaticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
			AddressBindings: []v1alpha1.PortAddressBinding{
				{MACAddress: "04:50:56:00:b4:24"},
				{MACAddress: "04:50:56:00:b4:24"},
			},
		},
		Status: v1alpha1.SubnetPortStatus{
			Conditions: []v1alpha1.Condition{
				{Reason: "SubnetPortReady", Status: corev1.ConditionTrue},
			},
			Attachment: v1alpha1.PortAttachment{ID: "some-id"},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{{Gateway: "some-gateway"}},
				MACAddress:  "04:50:56:00:b4:24",
			},
		},
	}
	assert.True(t, service.portAlreadyRealized(subnetPortDHCPMultiBindings, nsxSubnetPortWithMACPOOL))

	// Mixed-mode subnet, dual-stack interface but only IPv4 statically allocated, no explicit
	// addressBindings: expect only 1 realized IP, not 2 - the IPv6 side comes from DHCP/SLAAC
	// and is never reflected via AllocateAddresses BOTH/IP_POOL.
	subnetPortMixedNoBindings := &v1alpha1.SubnetPort{
		Spec: v1alpha1.SubnetPortSpec{
			InterfaceIPType:        v1alpha1.IPAddressTypeIPv4IPv6,
			StaticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
		},
		Status: v1alpha1.SubnetPortStatus{
			Conditions: []v1alpha1.Condition{
				{Reason: "SubnetPortReady", Status: corev1.ConditionTrue},
			},
			Attachment: v1alpha1.PortAttachment{ID: "some-id"},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{
					{IPAddress: "172.26.26.10", Gateway: "some-gateway"},
				},
				MACAddress: "04:50:56:00:b4:24",
			},
		},
	}
	assert.True(t, service.portAlreadyRealized(subnetPortMixedNoBindings, nsxSubnetPortWithBOTH))

	// Mixed-mode subnet, IPv4-only static allocation, 2 explicit addressBindings (multi-IP on
	// the static side): expectedIPCount comes from len(AddressBindings), not StaticIPAllocationType.
	subnetPortMixedMultiBindings := &v1alpha1.SubnetPort{
		Spec: v1alpha1.SubnetPortSpec{
			InterfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			StaticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			AddressBindings: []v1alpha1.PortAddressBinding{
				{IPAddress: "172.26.26.10", MACAddress: "04:50:56:00:b4:24"},
				{IPAddress: "172.26.26.11", MACAddress: "04:50:56:00:b4:24"},
			},
		},
		Status: v1alpha1.SubnetPortStatus{
			Attachment: v1alpha1.PortAttachment{ID: "some-id"},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{
					{IPAddress: "172.26.26.10", Gateway: "some-gateway"},
				},
				MACAddress: "04:50:56:00:b4:24",
			},
		},
	}
	assert.False(t, service.portAlreadyRealized(subnetPortMixedMultiBindings, nsxSubnetPortWithBOTH),
		"only 1 of 2 requested static IPs realized - must not be considered ready")

	// Pod: realized (annotation exists)
	pod := &corev1.Pod{}
	pod.Annotations = map[string]string{
		common.AnnotationPodMAC:     "mac",
		common.AnnotationAttachment: "attachment-id",
	}
	assert.True(t, service.portAlreadyRealized(pod, nsxSubnetPortWithBOTH))

	podNoMAC := &corev1.Pod{}
	podNoMAC.Annotations = map[string]string{common.AnnotationAttachment: "attachment-id"}
	assert.False(t, service.portAlreadyRealized(podNoMAC, nsxSubnetPortWithBOTH))

	pod.Annotations[common.AnnotationAttachment] = "old-attachment-id"
	assert.False(t, service.portAlreadyRealized(pod, nsxSubnetPortWithBOTH))
}

func TestSubnetPortService_GetAllVIFs(t *testing.T) {
	subnetPortService := createSubnetPortService(t)
	tests := []struct {
		name        string
		prepareFunc func(*testing.T, *SubnetPortService, context.Context) *gomonkey.Patches
		wantErr     bool
	}{
		{
			name: "apiError",
			prepareFunc: func(t *testing.T, s *SubnetPortService, ctx context.Context) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(s.NSXClient.VifsClient, "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{mpmodel.VirtualNetworkInterfaceListResult{}, fmt.Errorf("mock error")},
					Times:  1,
				}})
				return patches
			},
			wantErr: true,
		},
		{
			name: "success",
			prepareFunc: func(t *testing.T, s *SubnetPortService, ctx context.Context) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(s.NSXClient.VifsClient, "List", []gomonkey.OutputCell{{
					Values: gomonkey.Params{mpmodel.VirtualNetworkInterfaceListResult{
						Results: []mpmodel.VirtualNetworkInterface{
							{
								ExternalId: common.String("vif-1"),
							},
						},
					}, nil},
					Times: 1,
				}})
				return patches
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patches := tt.prepareFunc(t, subnetPortService, context.Background())
			defer patches.Reset()
			_, err := subnetPortService.GetAllVIFs()
			if (err != nil) != tt.wantErr {
				t.Errorf("GetAllVIFs() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestSubnetPortService_GetMACByAttachmentID(t *testing.T) {
	tests := []struct {
		name          string
		vifs          []mpmodel.VirtualNetworkInterface
		attachmentID  string
		expectedMAC   string
		expectedError string
	}{
		{
			name: "SingleMatch",
			vifs: []mpmodel.VirtualNetworkInterface{
				{
					ExternalId:        common.String("vif-1"),
					LportAttachmentId: common.String("attachment-1"),
					MacAddress:        common.String("aa:bb:cc:dd:ee:ff"),
				},
			},
			attachmentID: "attachment-1",
			expectedMAC:  "aa:bb:cc:dd:ee:ff",
		},
		{
			name: "MultipleSameMAC",
			vifs: []mpmodel.VirtualNetworkInterface{
				{
					ExternalId:        common.String("vif-2"),
					LportAttachmentId: common.String("attachment-1"),
					MacAddress:        common.String("aa:bb:cc:dd:ee:ff"),
				},
				{
					ExternalId:        common.String("vif-2"),
					LportAttachmentId: common.String("attachment-1"),
					MacAddress:        common.String("aa:bb:cc:dd:ee:ff"),
				},
			},
			attachmentID: "attachment-1",
			expectedMAC:  "aa:bb:cc:dd:ee:ff",
		},
		{
			name: "MultipleDifferentMAC",
			vifs: []mpmodel.VirtualNetworkInterface{
				{
					ExternalId:        common.String("vif-3"),
					LportAttachmentId: common.String("attachment-1"),
					MacAddress:        common.String("aa:bb:cc:dd:ee:ff"),
				},
				{
					ExternalId:        common.String("vif-3"),
					LportAttachmentId: common.String("attachment-1"),
					MacAddress:        common.String("11:22:33:44:55:66"),
				},
			},
			attachmentID:  "attachment-1",
			expectedError: "multiple MAC addresses found",
		},
		{
			name: "NoMACAddress",
			vifs: []mpmodel.VirtualNetworkInterface{
				{
					ExternalId:        common.String("vif-4"),
					LportAttachmentId: common.String("attachment-1"),
				},
			},
			attachmentID:  "attachment-1",
			expectedError: "MAC address not found",
		},
		{
			name: "NoMatchingAttachment",
			vifs: []mpmodel.VirtualNetworkInterface{
				{
					ExternalId:        common.String("vif-5"),
					LportAttachmentId: common.String("attachment-2"),
					MacAddress:        common.String("aa:bb:cc:dd:ee:ff"),
				},
			},
			attachmentID:  "attachment-1",
			expectedError: "VIF not found for attachment ID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vifStore := NewVifStore()
			for _, vif := range tt.vifs {
				vifStore.Add(&vif)
			}
			mac, err := vifStore.GetMACByAttachmentID(tt.attachmentID)
			if tt.expectedError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expectedMAC, mac)
			}
		})
	}
}

func TestMergeSubnetPortAddressBinding(t *testing.T) {
	tests := []struct {
		name     string
		existing []model.PortAddressBindingEntry
		desired  []model.PortAddressBindingEntry
		expected []model.PortAddressBindingEntry
	}{
		{
			name: "Desired is empty - Use existing",
			existing: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
			desired: []model.PortAddressBindingEntry{},
			expected: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
		},
		{
			name: "Merge IP from existing - Desired IP is nil",
			existing: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
			desired: []model.PortAddressBindingEntry{
				{MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
			expected: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
		},
		{
			name: "Merge MAC from existing - Desired MAC is nil",
			existing: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
			desired: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1")},
			},
			expected: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
		},
		{
			name: "No merge - Desired already has values",
			existing: []model.PortAddressBindingEntry{
				{IpAddress: common.String("192.168.1.1"), MacAddress: common.String("00:11:22:33:44:55")},
			},
			desired: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
			expected: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
		},
		{
			name:     "Existing is empty - Return desired as is",
			existing: []model.PortAddressBindingEntry{},
			desired: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1")},
			},
			expected: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1")},
			},
		},
		{
			name: "Multi-IP addressBindings sharing one MAC - merge each entry independently",
			existing: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
				{IpAddress: common.String("10.0.0.2"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
				{IpAddress: common.String("10.0.0.3"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
			desired: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1")},
				{IpAddress: common.String("10.0.0.2")},
				{IpAddress: common.String("10.0.0.3")},
			},
			expected: []model.PortAddressBindingEntry{
				{IpAddress: common.String("10.0.0.1"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
				{IpAddress: common.String("10.0.0.2"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
				{IpAddress: common.String("10.0.0.3"), MacAddress: common.String("aa:bb:cc:dd:ee:ff")},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := mergeSubnetPortAddressBinding(tt.existing, tt.desired)

			assert.Equal(t, len(tt.expected), len(result))
			for i := range tt.expected {
				if tt.expected[i].IpAddress != nil {
					assert.Equal(t, *tt.expected[i].IpAddress, *result[i].IpAddress)
				} else {
					assert.Nil(t, result[i].IpAddress)
				}

				if tt.expected[i].MacAddress != nil {
					assert.Equal(t, *tt.expected[i].MacAddress, *result[i].MacAddress)
				} else {
					assert.Nil(t, result[i].MacAddress)
				}
			}
		})
	}
}

func TestCountNSXAddressBindingsByFamily(t *testing.T) {
	tests := []struct {
		name     string
		bindings []model.PortAddressBindingEntry
		wantIPv4 int
		wantIPv6 int
	}{
		{
			name:     "Empty bindings",
			bindings: []model.PortAddressBindingEntry{},
			wantIPv4: 0,
			wantIPv6: 0,
		},
		{
			name: "Binding with nil IP",
			bindings: []model.PortAddressBindingEntry{
				{IpAddress: nil},
			},
			wantIPv4: 1,
			wantIPv6: 0,
		},
		{
			name: "Binding with empty IP string",
			bindings: []model.PortAddressBindingEntry{
				{IpAddress: common.String("")},
			},
			wantIPv4: 1,
			wantIPv6: 0,
		},
		{
			name: "IPv4 binding",
			bindings: []model.PortAddressBindingEntry{
				{IpAddress: common.String("192.168.1.1")},
			},
			wantIPv4: 1,
			wantIPv6: 0,
		},
		{
			name: "IPv6 binding",
			bindings: []model.PortAddressBindingEntry{
				{IpAddress: common.String("2001:db8::1")},
			},
			wantIPv4: 0,
			wantIPv6: 1,
		},
		{
			name: "Mixed bindings",
			bindings: []model.PortAddressBindingEntry{
				{IpAddress: common.String("192.168.1.1")},
				{IpAddress: common.String("2001:db8::1")},
				{IpAddress: nil},
			},
			wantIPv4: 2,
			wantIPv6: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotIPv4, gotIPv6 := countNSXAddressBindingsByFamily(tt.bindings)
			if gotIPv4 != tt.wantIPv4 {
				t.Errorf("countNSXAddressBindingsByFamily() gotIPv4 = %v, want %v", gotIPv4, tt.wantIPv4)
			}
			if gotIPv6 != tt.wantIPv6 {
				t.Errorf("countNSXAddressBindingsByFamily() gotIPv6 = %v, want %v", gotIPv6, tt.wantIPv6)
			}
		})
	}
}

func TestReleasePortInSubnet(t *testing.T) {
	service := &SubnetPortService{
		SubnetPortStore: &SubnetPortStore{
			PortCountInfo: sync.Map{},
		},
	}

	subnetPath := "test-subnet"

	// Create CountInfo to put in store
	info := &CountInfo{
		dirtyDhcpCount:       5,
		dirtyDhcpCountIPv6:   5,
		dirtyStaticCount:     5,
		dirtyStaticCountIPv6: 5,
	}
	service.SubnetPortStore.PortCountInfo.Store(subnetPath, info)

	tests := []struct {
		name                   string
		path                   string
		interfaceIPType        v1alpha1.IPAddressType
		staticIPAllocationType v1alpha1.StaticIPAllocationType
		addressBindings        []v1alpha1.PortAddressBinding
		expectedDhcpCount      int
		expectedDhcpV6Count    int
		expectedStaticCount    int
		expectedStaticV6Count  int
	}{
		{
			name:                   "Subnet not found",
			path:                   "non-existent-subnet",
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
			addressBindings:        nil,
			expectedDhcpCount:      5,
		},
		{
			name:                   "Release DHCP IPv4 (no explicit bindings)",
			path:                   subnetPath,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
			addressBindings:        nil,
			expectedDhcpCount:      4,
			expectedDhcpV6Count:    5,
			expectedStaticCount:    5,
			expectedStaticV6Count:  5,
		},
		{
			name:                   "Release Static IPv4 (single binding)",
			path:                   subnetPath,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4,
			addressBindings: []v1alpha1.PortAddressBinding{
				{IPAddress: "192.168.1.1"},
			},
			expectedDhcpCount:     4,
			expectedDhcpV6Count:   5,
			expectedStaticCount:   4,
			expectedStaticV6Count: 5,
		},
		{
			name:                   "Release Static IPv6 (multiple bindings)",
			path:                   subnetPath,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv6,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv6,
			addressBindings: []v1alpha1.PortAddressBinding{
				{IPAddress: "2001:db8::1"},
				{IPAddress: "2001:db8::2"},
			},
			expectedDhcpCount:     4,
			expectedDhcpV6Count:   5,
			expectedStaticCount:   4,
			expectedStaticV6Count: 3,
		},
		{
			name:                   "Release DHCP IPv4IPv6 (no explicit bindings)",
			path:                   subnetPath,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4IPv6,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
			addressBindings:        nil,
			expectedDhcpCount:      3,
			expectedDhcpV6Count:    4,
			expectedStaticCount:    4,
			expectedStaticV6Count:  3,
		},
		{
			name:                   "Underflow protection DHCP",
			path:                   subnetPath,
			interfaceIPType:        v1alpha1.IPAddressTypeIPv4,
			staticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
			addressBindings: []v1alpha1.PortAddressBinding{
				{}, {}, {}, {}, {}, {}, {}, // Try to release 7 when only 3 are left
			},
			expectedDhcpCount:     3, // Expected behavior: error logged, counter unchanged
			expectedDhcpV6Count:   4,
			expectedStaticCount:   4,
			expectedStaticV6Count: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service.ReleasePortInSubnet(tt.path, tt.interfaceIPType, tt.staticIPAllocationType, tt.addressBindings)

			if tt.path == subnetPath {
				assert.Equal(t, tt.expectedDhcpCount, info.dirtyDhcpCount)
				assert.Equal(t, tt.expectedDhcpV6Count, info.dirtyDhcpCountIPv6)
				assert.Equal(t, tt.expectedStaticCount, info.dirtyStaticCount)
				assert.Equal(t, tt.expectedStaticV6Count, info.dirtyStaticCountIPv6)
			}
		})
	}
}

func TestSubnetPortService_CheckSubnetPortState_IPPoolExhausted(t *testing.T) {
	fakeEntitiesClient := &fakeRealizedEntitiesClient{}
	fakeEntitiesClient.listFn = func(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
		return model.GenericPolicyRealizedResourceListResult{}, nsxutil.NewRealizeStateError("realized state error", nsxutil.IPPoolExhaustedErrorCode)
	}

	nsxClient := &nsx.Client{
		RealizedEntitiesClient: fakeEntitiesClient,
		PortClient:             &fakePortClient{},
		NsxConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}

	service := &SubnetPortService{
		Service: common.Service{
			NSXClient: nsxClient,
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
	}

	// Initialize store
	service.SubnetPortStore = &SubnetPortStore{
		ResourceStore: common.ResourceStore{
			Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
				common.TagScopeSubnetPortCRUID: subnetPortIndexByCRUID,
				common.TagScopePodUID:          subnetPortIndexByPodUID,
			}),
			BindingType: model.VpcSubnetPortBindingType(),
		},
	}

	// Add a port to the store
	uid := "test-uid"
	portID := "test-port-id"
	nsxSubnetPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	portPath := nsxSubnetPath + "/ports/test-port-id"
	nsxSubnetPort := &model.VpcSubnetPort{
		Id:   &portID,
		Path: &portPath,
		Tags: []model.Tag{
			{Scope: common.String(common.TagScopeSubnetPortCRUID), Tag: &uid},
		},
	}
	service.SubnetPortStore.Add(nsxSubnetPort)

	// Mock util.NSXTRealizeRetry to avoid long wait in test
	originalRetry := util.NSXTRealizeRetry
	util.NSXTRealizeRetry = wait.Backoff{
		Steps:    1,
		Duration: 10 * time.Millisecond,
	}
	defer func() { util.NSXTRealizeRetry = originalRetry }()

	subnetPortCR := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			UID: types.UID(uid),
		},
	}

	// Initialize PortCountInfo
	service.SubnetPortStore.PortCountInfo.Store(nsxSubnetPath, &CountInfo{})

	_, err := service.CheckSubnetPortState(subnetPortCR, nsxSubnetPath)
	assert.Error(t, err)

	// Verify that the subnet was marked as exhausted
	infoObj, ok := service.SubnetPortStore.PortCountInfo.Load(nsxSubnetPath)
	assert.True(t, ok)
	info := infoObj.(*CountInfo)
	assert.False(t, info.exhaustedCheckTime.IsZero())
}

func TestSubnetPortService_CheckSubnetPortState_ReusePortDoesNotCleanup(t *testing.T) {
	fakeEntitiesClient := &fakeRealizedEntitiesClient{}
	fakeEntitiesClient.listFn = func(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
		return model.GenericPolicyRealizedResourceListResult{}, nsxutil.NewRealizeStateError("realized state error", 500000)
	}

	deleteCalled := false
	fakePort := &fakePortClient{
		deleteFn: func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string) error {
			deleteCalled = true
			return nil
		},
	}

	nsxClient := &nsx.Client{
		RealizedEntitiesClient: fakeEntitiesClient,
		PortClient:             fakePort,
		NsxConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
			K8sConfig: &config.K8sConfig{
				SupportReusePort: true,
			},
		},
	}

	service := &SubnetPortService{
		Service: common.Service{
			NSXClient: nsxClient,
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
				K8sConfig: &config.K8sConfig{
					SupportReusePort: true,
				},
			},
		},
	}

	service.SubnetPortStore = &SubnetPortStore{
		ResourceStore: common.ResourceStore{
			Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
				common.TagScopeSubnetPortCRUID: subnetPortIndexByCRUID,
				common.TagScopeOriginCRUID:     subnetPortIndexByOriginCRUID,
				common.TagScopePodUID:          subnetPortIndexByPodUID,
			}),
			BindingType: model.VpcSubnetPortBindingType(),
		},
	}

	uid := "reused-uid"
	portID := "test-port-id"
	nsxSubnetPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	portPath := nsxSubnetPath + "/ports/test-port-id"
	nsxSubnetPort := &model.VpcSubnetPort{
		Id:   &portID,
		Path: &portPath,
		Tags: []model.Tag{
			{Scope: common.String(common.TagScopeSubnetPortCRUID), Tag: &uid},
			{Scope: common.String(common.TagScopeOriginCRUID), Tag: common.String("pre-migration-uid")},
		},
	}
	service.SubnetPortStore.Add(nsxSubnetPort)

	originalRetry := util.NSXTRealizeRetry
	util.NSXTRealizeRetry = wait.Backoff{
		Steps:    1,
		Duration: 10 * time.Millisecond,
	}
	defer func() { util.NSXTRealizeRetry = originalRetry }()

	// SubnetPort CR with reuse-port annotation and LabelCPVM: true
	subnetPortCR := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			UID: types.UID(uid),
			Labels: map[string]string{
				common.LabelCPVM: "true",
			},
			Annotations: map[string]string{
				common.AnnotationReusePort: "kube-system/old-vm",
			},
		},
	}

	service.SubnetPortStore.PortCountInfo.Store(nsxSubnetPath, &CountInfo{})

	// When cleanupOnError is omitted, cpVM SubnetPort with reuse-port must NOT trigger deletion
	_, err := service.CheckSubnetPortState(subnetPortCR, nsxSubnetPath)
	assert.Error(t, err)
	assert.False(t, deleteCalled, "Port should not be deleted for reused cpVM port on realization error")

	// Rollback-reclaimed cpVM port: NO reuse-port annotation, but port in store has origin_cr_uid
	deleteCalled = false
	originUID := "origin-cr-uid"
	reclaimedPortID := "reclaimed-port-id"
	reclaimedPortPath := nsxSubnetPath + "/ports/reclaimed-port-id"
	reclaimedPort := &model.VpcSubnetPort{
		Id:   &reclaimedPortID,
		Path: &reclaimedPortPath,
		Tags: []model.Tag{
			{Scope: common.String(common.TagScopeSubnetPortCRUID), Tag: &originUID},
			{Scope: common.String(common.TagScopeOriginCRUID), Tag: common.String("pre-upgrade-uid")},
		},
	}
	service.SubnetPortStore.Add(reclaimedPort)
	reclaimedCR := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			UID: types.UID(originUID),
			Labels: map[string]string{
				common.LabelCPVM: "true",
			},
		},
	}
	_, err = service.CheckSubnetPortState(reclaimedCR, nsxSubnetPath)
	assert.Error(t, err)
	assert.False(t, deleteCalled, "Port should not be deleted for reclaimed cpVM port with origin_cr_uid on realization error")

	// Standard SubnetPort without reuse annotation SHOULD trigger cleanup
	deleteCalled = false
	normalCR := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			UID: types.UID(uid),
		},
	}
	_, err = service.CheckSubnetPortState(normalCR, nsxSubnetPath)
	assert.Error(t, err)
	assert.True(t, deleteCalled, "Port should be deleted for normal port on realization error")

	// When reuse is disabled, a fresh port with AnnotationReusePort SHOULD trigger cleanup on realization error
	deleteCalled = false
	service.NSXConfig.K8sConfig.SupportReusePort = false
	freshUID := "fresh-disabled-uid"
	freshPortID := "fresh-port-id"
	freshPortPath := nsxSubnetPath + "/ports/fresh-port-id"
	freshSubnetPort := &model.VpcSubnetPort{
		Id:   &freshPortID,
		Path: &freshPortPath,
		Tags: []model.Tag{
			{Scope: common.String(common.TagScopeSubnetPortCRUID), Tag: &freshUID},
		},
	}
	service.SubnetPortStore.Add(freshSubnetPort)
	freshCR := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			UID: types.UID(freshUID),
			Labels: map[string]string{
				common.LabelCPVM: "true",
			},
			Annotations: map[string]string{
				common.AnnotationReusePort: "kube-system/old-vm",
			},
		},
	}
	_, err = service.CheckSubnetPortState(freshCR, nsxSubnetPath)
	assert.Error(t, err)
	assert.True(t, deleteCalled, "Port should be deleted on realization error when reuse is disabled even if AnnotationReusePort exists")
}

func TestSubnetPortService_CreateOrUpdateSubnetPort_PreservesOriginCRUID(t *testing.T) {
	mockCtl := gomock.NewController(t)
	defer mockCtl.Finish()
	k8sClient := mock_client.NewMockClient(mockCtl)

	fakeEntitiesClient := &fakeRealizedEntitiesClient{}
	fakeEntitiesClient.listFn = func(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
		return model.GenericPolicyRealizedResourceListResult{}, nsxutil.NewRealizeStateError("realized state error", 500000)
	}

	deleteCalled := false
	fakePort := &fakePortClient{
		deleteFn: func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string) error {
			deleteCalled = true
			return nil
		},
	}

	builder, _ := common.PolicyPathVpcSubnetPort.NewPolicyTreeBuilder()
	service := &SubnetPortService{
		Service: common.Service{
			Client: k8sClient,
			NSXClient: &nsx.Client{
				RealizedEntitiesClient: fakeEntitiesClient,
				PortClient:             fakePort,
				NsxConfig: &config.NSXOperatorConfig{
					CoeConfig: &config.CoeConfig{
						Cluster: "k8scl-one:test",
					},
					K8sConfig: &config.K8sConfig{
						SupportReusePort: true,
					},
				},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
				K8sConfig: &config.K8sConfig{
					SupportReusePort: true,
				},
			},
		},
		SubnetPortStore: setupStore(),
		builder:         builder,
	}

	nsxSubnetPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	nsxSubnet := &model.VpcSubnet{
		Path: &nsxSubnetPath,
	}

	uid := "11111111-2222-3333-4444-555555555555"
	portID := "reclaimed-port-id"
	portDisplayName := "reclaimed-port"
	portPath := nsxSubnetPath + "/ports/" + portID
	preUpgradeUID := "00000000-1111-2222-3333-444444444444"
	existingPort := &model.VpcSubnetPort{
		Id:          &portID,
		DisplayName: &portDisplayName,
		Path:        &portPath,
		ParentPath:  &nsxSubnetPath,
		Tags: []model.Tag{
			{Scope: common.String(common.TagScopeSubnetPortCRUID), Tag: &uid},
			{Scope: common.String(common.TagScopeOriginCRUID), Tag: &preUpgradeUID},
		},
	}
	err := service.SubnetPortStore.Add(existingPort)
	assert.NoError(t, err)

	cr := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vm-44",
			Namespace: "kube-system",
			UID:       types.UID(uid),
			Labels: map[string]string{
				common.LabelCPVM: "true",
			},
		},
		Spec: v1alpha1.SubnetPortSpec{
			InterfaceIPType: v1alpha1.IPAddressTypeIPv4,
		},
	}

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kube-system",
			UID:  "ns-uid",
		},
	}
	k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Namespace{})).DoAndReturn(
		func(_ context.Context, _ types.NamespacedName, obj *corev1.Namespace, _ ...client.GetOption) error {
			ns.DeepCopyInto(obj)
			return nil
		}).AnyTimes()

	originalRetry := util.NSXTRealizeRetry
	util.NSXTRealizeRetry = wait.Backoff{
		Steps:    1,
		Duration: 10 * time.Millisecond,
	}
	defer func() { util.NSXTRealizeRetry = originalRetry }()

	patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
		return false
	})
	defer patches.Reset()

	_, err = service.CreateOrUpdateSubnetPort(cr, nsxSubnet, "", nil, true, false, v1alpha1.IPAddressTypeIPv4, "")
	assert.Error(t, err)
	assert.True(t, nsxutil.IsRealizeStateError(err), "Error should be a realization error: %v", err)
	assert.False(t, deleteCalled, "Port should not be deleted on realization failure when updated with origin_cr_uid")

	updatedPort, err := service.SubnetPortStore.GetVpcSubnetPortByUID(types.UID(uid))
	assert.NoError(t, err)
	assert.NotNil(t, updatedPort)
	originTag := nsxutil.FindTag(updatedPort.Tags, common.TagScopeOriginCRUID)
	assert.Equal(t, preUpgradeUID, originTag, "TagScopeOriginCRUID should be preserved on CreateOrUpdateSubnetPort")
}

func TestSubnetPortService_CreateOrUpdateSubnetPort_PreservesOriginCRUID_WhenFlagDisabled(t *testing.T) {
	mockCtl := gomock.NewController(t)
	defer mockCtl.Finish()
	k8sClient := mock_client.NewMockClient(mockCtl)

	fakeEntitiesClient := &fakeRealizedEntitiesClient{}
	fakeEntitiesClient.listFn = func(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
		return model.GenericPolicyRealizedResourceListResult{}, nsxutil.NewRealizeStateError("realized state error", 500000)
	}

	deleteCalled := false
	fakePort := &fakePortClient{
		deleteFn: func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string) error {
			deleteCalled = true
			return nil
		},
	}

	builder, _ := common.PolicyPathVpcSubnetPort.NewPolicyTreeBuilder()
	service := &SubnetPortService{
		Service: common.Service{
			Client: k8sClient,
			NSXClient: &nsx.Client{
				RealizedEntitiesClient: fakeEntitiesClient,
				PortClient:             fakePort,
				NsxConfig: &config.NSXOperatorConfig{
					CoeConfig: &config.CoeConfig{
						Cluster: "k8scl-one:test",
					},
					K8sConfig: &config.K8sConfig{
						SupportReusePort: false,
					},
				},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
				K8sConfig: &config.K8sConfig{
					SupportReusePort: false,
				},
			},
		},
		SubnetPortStore: setupStore(),
		builder:         builder,
	}

	nsxSubnetPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	nsxSubnet := &model.VpcSubnet{
		Path: &nsxSubnetPath,
	}

	uid := "11111111-2222-3333-4444-555555555555"
	portID := "reclaimed-port-id"
	portDisplayName := "reclaimed-port"
	portPath := nsxSubnetPath + "/ports/" + portID
	preUpgradeUID := "00000000-1111-2222-3333-444444444444"
	existingPort := &model.VpcSubnetPort{
		Id:          &portID,
		DisplayName: &portDisplayName,
		Path:        &portPath,
		ParentPath:  &nsxSubnetPath,
		Tags: []model.Tag{
			{Scope: common.String(common.TagScopeSubnetPortCRUID), Tag: &uid},
			{Scope: common.String(common.TagScopeOriginCRUID), Tag: &preUpgradeUID},
		},
	}
	err := service.SubnetPortStore.Add(existingPort)
	assert.NoError(t, err)

	cr := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "vm-44",
			Namespace: "kube-system",
			UID:       types.UID(uid),
			Labels: map[string]string{
				common.LabelCPVM: "true",
			},
		},
		Spec: v1alpha1.SubnetPortSpec{
			InterfaceIPType: v1alpha1.IPAddressTypeIPv4,
		},
	}

	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kube-system",
			UID:  "ns-uid",
		},
	}
	k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Namespace{})).DoAndReturn(
		func(_ context.Context, _ types.NamespacedName, obj *corev1.Namespace, _ ...client.GetOption) error {
			ns.DeepCopyInto(obj)
			return nil
		}).AnyTimes()

	originalRetry := util.NSXTRealizeRetry
	util.NSXTRealizeRetry = wait.Backoff{
		Steps:    1,
		Duration: 10 * time.Millisecond,
	}
	defer func() { util.NSXTRealizeRetry = originalRetry }()

	patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
		return false
	})
	defer patches.Reset()

	_, err = service.CreateOrUpdateSubnetPort(cr, nsxSubnet, "", nil, true, false, v1alpha1.IPAddressTypeIPv4, "")
	assert.Error(t, err)
	assert.True(t, nsxutil.IsRealizeStateError(err), "Error should be a realization error: %v", err)
	assert.False(t, deleteCalled, "Port must NOT be deleted on realization failure even when support_reuse_port is false")

	updatedPort, err := service.SubnetPortStore.GetVpcSubnetPortByUID(types.UID(uid))
	assert.NoError(t, err)
	assert.NotNil(t, updatedPort)
	originTag := nsxutil.FindTag(updatedPort.Tags, common.TagScopeOriginCRUID)
	assert.Equal(t, preUpgradeUID, originTag, "TagScopeOriginCRUID must be preserved even when support_reuse_port is false")
}

func TestGetDefaultInterfaceIPType(t *testing.T) {
	tests := []struct {
		name                string
		interfaceIPType     v1alpha1.IPAddressType
		parentIPAddressType v1alpha1.IPAddressType
		want                v1alpha1.IPAddressType
		wantErr             bool
	}{
		{
			name:                "interfaceIPType is empty, parent is IPv6",
			interfaceIPType:     "",
			parentIPAddressType: v1alpha1.IPAddressTypeIPv6,
			want:                v1alpha1.IPAddressTypeIPv6,
			wantErr:             false,
		},
		{
			name:                "interfaceIPType is empty, parent is IPv4",
			interfaceIPType:     "",
			parentIPAddressType: v1alpha1.IPAddressTypeIPv4,
			want:                v1alpha1.IPAddressTypeIPv4,
			wantErr:             false,
		},
		{
			name:                "interfaceIPType is empty, parent is IPv4IPv6",
			interfaceIPType:     "",
			parentIPAddressType: v1alpha1.IPAddressTypeIPv4IPv6,
			want:                v1alpha1.IPAddressTypeIPv4,
			wantErr:             false,
		},
		{
			name:                "interfaceIPType is IPv4, parent is IPv4",
			interfaceIPType:     v1alpha1.IPAddressTypeIPv4,
			parentIPAddressType: v1alpha1.IPAddressTypeIPv4,
			want:                v1alpha1.IPAddressTypeIPv4,
			wantErr:             false,
		},
		{
			name:                "interfaceIPType is IPv4, parent is IPv4IPv6",
			interfaceIPType:     v1alpha1.IPAddressTypeIPv4,
			parentIPAddressType: v1alpha1.IPAddressTypeIPv4IPv6,
			want:                v1alpha1.IPAddressTypeIPv4,
			wantErr:             false,
		},
		{
			name:                "interfaceIPType is IPv6, parent is IPv6",
			interfaceIPType:     v1alpha1.IPAddressTypeIPv6,
			parentIPAddressType: v1alpha1.IPAddressTypeIPv6,
			want:                v1alpha1.IPAddressTypeIPv6,
			wantErr:             false,
		},
		{
			name:                "interfaceIPType is IPv6, parent is IPv4IPv6",
			interfaceIPType:     v1alpha1.IPAddressTypeIPv6,
			parentIPAddressType: v1alpha1.IPAddressTypeIPv4IPv6,
			want:                v1alpha1.IPAddressTypeIPv6,
			wantErr:             false,
		},
		{
			name:                "interfaceIPType is IPv6, parent is IPv4 (incompatible)",
			interfaceIPType:     v1alpha1.IPAddressTypeIPv6,
			parentIPAddressType: v1alpha1.IPAddressTypeIPv4,
			want:                "",
			wantErr:             true,
		},
		{
			name:                "interfaceIPType is IPv4, parent is IPv6 (incompatible)",
			interfaceIPType:     v1alpha1.IPAddressTypeIPv4,
			parentIPAddressType: v1alpha1.IPAddressTypeIPv6,
			want:                "",
			wantErr:             true,
		},
		{
			name:                "interfaceIPType is IPv4, parent is empty (not determined)",
			interfaceIPType:     v1alpha1.IPAddressTypeIPv4,
			parentIPAddressType: "",
			want:                "",
			wantErr:             true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GetDefaultInterfaceIPType(tt.interfaceIPType, tt.parentIPAddressType)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestSubnetPortService_CheckSubnetPortState_IPAllocationInRelatedCodes(t *testing.T) {
	fakeEntitiesClient := &fakeRealizedEntitiesClient{}
	fakeEntitiesClient.listFn = func(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
		return model.GenericPolicyRealizedResourceListResult{}, nsxutil.NewRealizeStateError("realized state error", 500000, nsxutil.IPAllocationErrorCode)
	}

	nsxClient := &nsx.Client{
		RealizedEntitiesClient: fakeEntitiesClient,
		PortClient:             &fakePortClient{},
		NsxConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}

	service := &SubnetPortService{
		Service: common.Service{
			NSXClient: nsxClient,
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
	}

	// Initialize store
	service.SubnetPortStore = &SubnetPortStore{
		ResourceStore: common.ResourceStore{
			Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
				common.TagScopeSubnetPortCRUID: subnetPortIndexByCRUID,
				common.TagScopePodUID:          subnetPortIndexByPodUID,
			}),
			BindingType: model.VpcSubnetPortBindingType(),
		},
	}

	uid := "test-uid-related"
	portID := "test-port-id-related"
	nsxSubnetPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	portPath := nsxSubnetPath + "/ports/test-port-id-related"
	nsxSubnetPort := &model.VpcSubnetPort{
		Id:   &portID,
		Path: &portPath,
		Tags: []model.Tag{
			{Scope: common.String(common.TagScopeSubnetPortCRUID), Tag: &uid},
		},
	}
	service.SubnetPortStore.Add(nsxSubnetPort)

	originalRetry := util.NSXTRealizeRetry
	util.NSXTRealizeRetry = wait.Backoff{
		Steps:    1,
		Duration: 10 * time.Millisecond,
	}
	defer func() { util.NSXTRealizeRetry = originalRetry }()

	subnetPortCR := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			UID: types.UID(uid),
		},
	}

	service.SubnetPortStore.PortCountInfo.Store(nsxSubnetPath, &CountInfo{})

	_, err := service.CheckSubnetPortState(subnetPortCR, nsxSubnetPath)
	assert.Error(t, err)

	// Verify that the subnet was marked as exhausted even when IPAllocationErrorCode is in related codes
	infoObj, ok := service.SubnetPortStore.PortCountInfo.Load(nsxSubnetPath)
	assert.True(t, ok)
	info := infoObj.(*CountInfo)
	assert.False(t, info.exhaustedCheckTime.IsZero())
}

func TestSubnetPortService_GetSubnetPortByAttachmentID(t *testing.T) {
	portID := "port-1"
	attachmentID := "attachment-1"
	parentPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	port := &model.VpcSubnetPort{
		Id:         &portID,
		ParentPath: &parentPath,
		Attachment: &model.PortAttachment{
			Id: &attachmentID,
		},
	}

	service := &SubnetPortService{}
	// Nil store
	assert.Nil(t, service.GetSubnetPortByAttachmentID("attachment-1"))
	// Empty attachment ID
	assert.Nil(t, service.GetSubnetPortByAttachmentID(""))

	// Store with indexer
	service.SubnetPortStore = setupStore()
	err := service.SubnetPortStore.Add(port)
	assert.NoError(t, err)

	// Found via indexer
	found := service.GetSubnetPortByAttachmentID(attachmentID)
	assert.NotNil(t, found)
	assert.Equal(t, portID, *found.Id)

	// Found via store method
	foundStore := service.SubnetPortStore.GetVpcSubnetPortByAttachmentID(attachmentID)
	assert.NotNil(t, foundStore)
	assert.Equal(t, portID, *foundStore.Id)

	// Not found
	assert.Nil(t, service.GetSubnetPortByAttachmentID("non-existent"))
	assert.Nil(t, service.SubnetPortStore.GetVpcSubnetPortByAttachmentID("non-existent"))

	// When Indexer is nil
	noIndexStore := &SubnetPortStore{}
	service.SubnetPortStore = noIndexStore
	assert.Nil(t, service.GetSubnetPortByAttachmentID(attachmentID))
	assert.Nil(t, service.SubnetPortStore.GetVpcSubnetPortByAttachmentID(attachmentID))

	// Test subnetPortIndexByAttachmentID
	keys, err := subnetPortIndexByAttachmentID(port)
	assert.NoError(t, err)
	assert.Equal(t, []string{attachmentID}, keys)

	emptyPort := &model.VpcSubnetPort{}
	keys, err = subnetPortIndexByAttachmentID(emptyPort)
	assert.NoError(t, err)
	assert.Empty(t, keys)

	emptyIDPort := &model.VpcSubnetPort{Attachment: &model.PortAttachment{Id: common.String("")}}
	keys, err = subnetPortIndexByAttachmentID(emptyIDPort)
	assert.NoError(t, err)
	assert.Empty(t, keys)

	_, err = subnetPortIndexByAttachmentID("invalid-type")
	assert.Error(t, err)
}

func TestSubnetPortService_buildReusedSubnetPort(t *testing.T) {
	k8sClient := fake.NewClientBuilder().WithObjects(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "new-namespace",
			UID:  "new-namespace",
		},
	}).Build()
	service := &SubnetPortService{
		Service: common.Service{
			Client: k8sClient,
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
	}

	subnetPort := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "new-port-name",
			Namespace: "new-namespace",
			UID:       "new-uid-1234",
		},
	}

	portID := "existing-port-id"
	parentPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	portPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1/ports/existing-port-id"
	oldDisplayName := "old-port-name"
	attachmentID := "attach-1"
	existingPort := &model.VpcSubnetPort{
		Id:          &portID,
		Path:        &portPath,
		ParentPath:  &parentPath,
		DisplayName: &oldDisplayName,
		Attachment: &model.PortAttachment{
			Id: &attachmentID,
		},
		AddressBindings: []model.PortAddressBindingEntry{
			{
				IpAddress: common.String("10.0.0.5"),
			},
		},
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeSubnetPortCRUID),
				Tag:   common.String("old-uid"),
			},
			{
				Scope: common.String(common.TagScopeSubnetPortCRName),
				Tag:   common.String("old-name"),
			},
			{
				Scope: common.String(common.TagScopeNamespace),
				Tag:   common.String("old-pod-ns"),
			},
			{
				Scope: common.String(common.TagScopeNamespaceUID),
				Tag:   common.String("old-pod-ns-uid"),
			},
			{
				Scope: common.String(common.TagScopeVMNamespace),
				Tag:   common.String("old-vm-ns"),
			},
			{
				Scope: common.String(common.TagScopeVMNamespaceUID),
				Tag:   common.String("old-vm-ns-uid"),
			},
		},
	}

	nsxSubnet := &model.VpcSubnet{
		Path: &parentPath,
	}

	// Test nil port
	_, err := service.buildReusedSubnetPort(subnetPort, nil, nsxSubnet, nil)
	assert.Error(t, err)

	// Test nil port Id
	_, err = service.buildReusedSubnetPort(subnetPort, &model.VpcSubnetPort{}, nsxSubnet, nil)
	assert.Error(t, err)

	existingPort.StaticIpAllocationType = common.String("IPV4")
	existingPort.ExternalAddressBinding = &model.ExternalAddressBinding{
		AllocatedExternalIpPath: common.String("/external-ip-allocation"),
	}

	// Test valid port
	vmLabels := &map[string]string{
		"role":        "control-plane",
		"ncp/cluster": "forged-cluster",
		"ncp/project": "forged-project",
	}
	reused, err := service.buildReusedSubnetPort(subnetPort, existingPort, nsxSubnet, vmLabels)
	assert.NoError(t, err)
	assert.Equal(t, "new-port-name", *reused.DisplayName)
	assert.Equal(t, attachmentID, *reused.Attachment.Id)
	assert.Equal(t, existingPort.StaticIpAllocationType, reused.StaticIpAllocationType)
	assert.Equal(t, existingPort.ExternalAddressBinding, reused.ExternalAddressBinding)
	assert.Equal(t, 1, len(reused.AddressBindings))
	assert.Equal(t, "10.0.0.5", *reused.AddressBindings[0].IpAddress)

	// Verify tags
	tagMap := make(map[string]string)
	for _, tag := range reused.Tags {
		if tag.Scope != nil && tag.Tag != nil {
			tagMap[*tag.Scope] = *tag.Tag
		}
	}
	assert.Equal(t, "new-uid-1234", tagMap[common.TagScopeSubnetPortCRUID])
	assert.Equal(t, "new-port-name", tagMap[common.TagScopeSubnetPortCRName])
	assert.Equal(t, "new-namespace", tagMap[common.TagScopeVMNamespace])
	assert.Equal(t, "new-namespace", tagMap[common.TagScopeVMNamespaceUID])
	assert.Equal(t, "control-plane", tagMap["role"])
	_, hasNCPClusterTag := tagMap["ncp/cluster"]
	assert.False(t, hasNCPClusterTag)
	_, hasNCPProjectTag := tagMap["ncp/project"]
	assert.False(t, hasNCPProjectTag)
	_, hasPodNs := tagMap[common.TagScopeNamespace]
	assert.False(t, hasPodNs)

	// Test cpVM port sets origin_cr_uid tag
	cpvmSubnetPort := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "new-port-name",
			Namespace: "new-namespace",
			UID:       "new-uid-1234",
			Labels: map[string]string{
				common.LabelCPVM: "true",
			},
		},
	}
	reusedCPVM, err := service.buildReusedSubnetPort(cpvmSubnetPort, existingPort, nsxSubnet, nil)
	assert.NoError(t, err)
	cpvmTagMap := make(map[string]string)
	for _, tag := range reusedCPVM.Tags {
		if tag.Scope != nil && tag.Tag != nil {
			cpvmTagMap[*tag.Scope] = *tag.Tag
		}
	}
	assert.Equal(t, "old-uid", cpvmTagMap[common.TagScopeOriginCRUID])
}

func TestSubnetPortService_ReuseSubnetPort(t *testing.T) {
	mockCtl := gomock.NewController(t)
	defer mockCtl.Finish()
	orgRootClient := mock_org_root.NewMockOrgRootClient(mockCtl)
	k8sClient := fake.NewClientBuilder().WithObjects(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "new-namespace",
			UID:  "new-namespace",
		},
	}).Build()
	nsxClient := &nsx.Client{
		PortClient:             &fakePortClient{},
		RealizedEntitiesClient: &fakeRealizedEntitiesClient{},
		PortStateClient:        &fakePortStateClient{},
		OrgRootClient:          orgRootClient,
		Cluster:                &nsx.Cluster{},
		NsxConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}
	commonService := common.Service{
		Client:    k8sClient,
		NSXClient: nsxClient,
		NSXConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}
	store := setupStore()
	service := &SubnetPortService{
		Service:         commonService,
		SubnetPortStore: store,
	}

	portID := "port-1"
	portPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1/ports/port-1"
	parentPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	existingPort := &model.VpcSubnetPort{
		Id:         &portID,
		Path:       &portPath,
		ParentPath: &parentPath,
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeSubnetPortCRUID),
				Tag:   common.String("old-uid"),
			},
		},
	}
	err := store.Add(existingPort)
	assert.NoError(t, err)

	subnetPort := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "new-port-name",
			Namespace: "new-namespace",
			UID:       "new-uid-1234",
		},
	}
	nsxSubnet := &model.VpcSubnet{
		Path: &parentPath,
	}

	labels := &map[string]string{
		"role": "control-plane",
	}

	state, err := service.ReuseSubnetPort(subnetPort, existingPort, nsxSubnet, labels)
	assert.NoError(t, err)
	assert.NotNil(t, state)

	// Verify store was updated with new CR UID and VM labels
	found, err := store.GetVpcSubnetPortByUID("new-uid-1234")
	assert.NoError(t, err)
	assert.NotNil(t, found)
	assert.Equal(t, portID, *found.Id)
	tagRole := nsxutil.FindTag(found.Tags, "role")
	assert.Equal(t, "control-plane", tagRole)

	// Verify subsequent VM label reconciliation synchronizes updated destination VM labels
	updatedLabels := &map[string]string{
		"role": "control-plane",
		"tier": "frontend",
	}
	state2, err := service.ReuseSubnetPort(subnetPort, found, nsxSubnet, updatedLabels)
	assert.NoError(t, err)
	assert.NotNil(t, state2)
	found2, err := store.GetVpcSubnetPortByUID("new-uid-1234")
	assert.NoError(t, err)
	assert.NotNil(t, found2)
	assert.Equal(t, "control-plane", nsxutil.FindTag(found2.Tags, "role"))
	assert.Equal(t, "frontend", nsxutil.FindTag(found2.Tags, "tier"))
}

func TestSubnetPortService_ReuseSubnetPort_RealizationErrorDoesNotDeletePort(t *testing.T) {
	mockCtl := gomock.NewController(t)
	defer mockCtl.Finish()
	orgRootClient := mock_org_root.NewMockOrgRootClient(mockCtl)
	k8sClient := fake.NewClientBuilder().WithObjects(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "new-namespace",
			UID:  "new-namespace",
		},
	}).Build()

	fakeEntitiesClient := &fakeRealizedEntitiesClient{}
	fakeEntitiesClient.listFn = func(intentPathParam string, sitePathParam *string) (model.GenericPolicyRealizedResourceListResult, error) {
		return model.GenericPolicyRealizedResourceListResult{}, nsxutil.NewRealizeStateError("realized state error", nsxutil.IPPoolExhaustedErrorCode)
	}

	deleteCalled := false
	fakePort := &fakePortClient{
		deleteFn: func(orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string, portIdParam string) error {
			deleteCalled = true
			return nil
		},
	}

	nsxClient := &nsx.Client{
		PortClient:             fakePort,
		RealizedEntitiesClient: fakeEntitiesClient,
		PortStateClient:        &fakePortStateClient{},
		OrgRootClient:          orgRootClient,
		Cluster:                &nsx.Cluster{},
		NsxConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}
	commonService := common.Service{
		Client:    k8sClient,
		NSXClient: nsxClient,
		NSXConfig: &config.NSXOperatorConfig{
			CoeConfig: &config.CoeConfig{
				Cluster: "k8scl-one:test",
			},
		},
	}
	store := setupStore()
	service := &SubnetPortService{
		Service:         commonService,
		SubnetPortStore: store,
	}

	portID := "port-1"
	portPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1/ports/port-1"
	parentPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	existingPort := &model.VpcSubnetPort{
		Id:         &portID,
		Path:       &portPath,
		ParentPath: &parentPath,
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeSubnetPortCRUID),
				Tag:   common.String("old-uid"),
			},
		},
	}
	err := store.Add(existingPort)
	assert.NoError(t, err)

	subnetPort := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "new-port-name",
			Namespace: "new-namespace",
			UID:       "new-uid-1234",
		},
	}
	nsxSubnet := &model.VpcSubnet{
		Path: &parentPath,
	}

	originalRetry := util.NSXTRealizeRetry
	util.NSXTRealizeRetry = wait.Backoff{
		Steps:    1,
		Duration: 10 * time.Millisecond,
	}
	defer func() { util.NSXTRealizeRetry = originalRetry }()

	state, err := service.ReuseSubnetPort(subnetPort, existingPort, nsxSubnet, nil)
	assert.Error(t, err)
	assert.Nil(t, state)
	assert.False(t, deleteCalled, "DeleteSubnetPort should NOT be called when realization fails on reused port")

	// Verify the port was NOT removed from store
	found, err := store.GetVpcSubnetPortByUID("new-uid-1234")
	assert.NoError(t, err)
	assert.NotNil(t, found, "reused port should still exist in store after realization failure")
	assert.Equal(t, portID, *found.Id)
}

func TestSubnetPortService_ListSubnetPortIDsFromSubnetPorts(t *testing.T) {
	store := setupStore()
	service := &SubnetPortService{
		Service: common.Service{
			NSXConfig: &config.NSXOperatorConfig{
				K8sConfig: &config.K8sConfig{
					SupportReusePort: true,
				},
			},
		},
		SubnetPortStore: store,
	}

	portID1 := "port-1"
	parentPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	port1 := &model.VpcSubnetPort{
		Id:         &portID1,
		ParentPath: &parentPath,
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeSubnetPortCRUID),
				Tag:   common.String("uid-1"),
			},
		},
	}
	_ = store.Add(port1)

	portID2 := "port-2"
	port2 := &model.VpcSubnetPort{
		Id:         &portID2,
		ParentPath: &parentPath,
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeVMNamespace),
				Tag:   common.String("old-ns"),
			},
			{
				Scope: common.String(common.TagScopeSubnetPortCRName),
				Tag:   common.String("old-port"),
			},
		},
	}
	_ = store.Add(port2)

	portID3 := "port-origin"
	originScope := common.TagScopeOriginCRUID
	originUID := "uid-origin"
	port3 := &model.VpcSubnetPort{
		Id:         &portID3,
		ParentPath: &parentPath,
		Tags: []model.Tag{
			{
				Scope: &originScope,
				Tag:   &originUID,
			},
		},
	}
	_ = store.Add(port3)

	subnetPorts := []v1alpha1.SubnetPort{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "sp-1",
				UID:  "uid-1",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "sp-2",
				UID:  "uid-2",
				Labels: map[string]string{
					common.LabelCPVM: "true",
				},
				Annotations: map[string]string{
					common.AnnotationReusePort: "old-ns/old-port",
				},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "sp-3",
				UID:  "uid-3",
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: "sp-origin",
				UID:  "uid-origin",
				Labels: map[string]string{
					common.LabelCPVM: "true",
				},
			},
		},
	}

	idSet := service.ListSubnetPortIDsFromSubnetPorts(subnetPorts)
	assert.True(t, idSet.Has("port-1"))
	assert.True(t, idSet.Has("port-2"))
	assert.False(t, idSet.Has("port-3"))
	assert.True(t, idSet.Has("port-origin"))

	foundPort := service.GetSubnetPortByOriginUID("uid-origin")
	assert.NotNil(t, foundPort)
	assert.Equal(t, "port-origin", *foundPort.Id)

	// When SupportReusePort is disabled, skip reuse and origin lookups (keep old behavior).
	serviceDisabled := &SubnetPortService{
		Service: common.Service{
			NSXConfig: &config.NSXOperatorConfig{
				K8sConfig: &config.K8sConfig{
					SupportReusePort: false,
				},
			},
		},
		SubnetPortStore: store,
	}
	idSetDisabled := serviceDisabled.ListSubnetPortIDsFromSubnetPorts(subnetPorts)
	assert.True(t, idSetDisabled.Has("port-1"))
	assert.False(t, idSetDisabled.Has("port-2"))
	assert.False(t, idSetDisabled.Has("port-3"))
	assert.False(t, idSetDisabled.Has("port-origin"))
}

func TestCreateOrUpdateSubnetPort_AnnotationOriginCRUID_GatedBySupportReusePort(t *testing.T) {
	mockCtl := gomock.NewController(t)
	defer mockCtl.Finish()
	orgRootClient := mock_org_root.NewMockOrgRootClient(mockCtl)

	sourceCRUID := types.UID("source-uid-12345")
	sourceCR := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "source-vm",
			Namespace: "user-ns",
			UID:       sourceCRUID,
			Labels:    map[string]string{common.LabelCPVM: "true"},
		},
		Status: v1alpha1.SubnetPortStatus{Attachment: v1alpha1.PortAttachment{ID: "saved-attachment"}},
	}
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "user-ns",
			UID:  "ns-uid",
		},
	}
	scheme := k8sruntime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, sourceCR).Build()

	fakePort := &fakePortClient{}
	fakeEntitiesClient := &fakeRealizedEntitiesClient{}

	createService := func(supportReusePort bool) (*SubnetPortService, *gomonkey.Patches) {
		nsxClient := &nsx.Client{
			PortClient:             fakePort,
			RealizedEntitiesClient: fakeEntitiesClient,
			PortStateClient:        &fakePortStateClient{},
			OrgRootClient:          orgRootClient,
			Cluster:                &nsx.Cluster{},
			NsxConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
				K8sConfig: &config.K8sConfig{
					SupportReusePort: supportReusePort,
				},
			},
		}
		commonService := common.Service{
			Client:    k8sClient,
			NSXClient: nsxClient,
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
				K8sConfig: &config.K8sConfig{
					SupportReusePort: supportReusePort,
				},
			},
		}
		builder, _ := common.PolicyPathVpcSubnetPort.NewPolicyTreeBuilder()
		service := &SubnetPortService{
			Service:         commonService,
			SubnetPortStore: setupStore(),
			builder:         builder,
		}
		patches := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
			return false
		})
		return service, patches
	}

	destCRUID := types.UID("00000000-0000-0000-0000-000000000002")
	destCR := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dest-vm",
			Namespace: "user-ns",
			UID:       destCRUID,
			Labels: map[string]string{
				common.LabelCPVM: "true",
			},
			Annotations: map[string]string{
				common.AnnotationReusePort: "user-ns/source-vm",
			},
		},
		Spec: v1alpha1.SubnetPortSpec{
			InterfaceIPType: v1alpha1.IPAddressTypeIPv4,
		},
	}

	destCR.Status.Attachment.ID = "saved-attachment"

	subnetPath := "/orgs/default/projects/default/vpcs/vpc-1/subnets/subnet-1"
	nsxSubnet := &model.VpcSubnet{
		Path: &subnetPath,
	}

	t.Run("SupportReusePort false does not stamp origin_cr_uid from annotation on new allocation", func(t *testing.T) {
		fakePort.patchedPort = nil
		service, patches := createService(false)
		defer patches.Reset()

		_, err := service.CreateOrUpdateSubnetPort(destCR, nsxSubnet, "", nil, true, false, v1alpha1.IPAddressTypeIPv4, "")
		assert.NoError(t, err)
		assert.NotNil(t, fakePort.patchedPort)

		originTag := nsxutil.FindTag(fakePort.patchedPort.Tags, common.TagScopeOriginCRUID)
		assert.Empty(t, originTag, "origin_cr_uid tag must NOT be created from annotation when SupportReusePort is false")
	})

	t.Run("SupportReusePort true does not infer migration from a fresh allocation", func(t *testing.T) {
		fakePort.patchedPort = nil
		service, patches := createService(true)
		defer patches.Reset()

		_, err := service.CreateOrUpdateSubnetPort(destCR, nsxSubnet, "", nil, true, false, v1alpha1.IPAddressTypeIPv4, "")
		assert.NoError(t, err)
		assert.NotNil(t, fakePort.patchedPort)

		originTag := nsxutil.FindTag(fakePort.patchedPort.Tags, common.TagScopeOriginCRUID)
		assert.Empty(t, originTag, "a fresh allocation must not be marked as migrated")
	})

	t.Run("restore preserves verified migration history", func(t *testing.T) {
		service, patches := createService(true)
		defer patches.Reset()
		_, err := service.CreateOrUpdateSubnetPort(destCR, nsxSubnet, "", nil, true, true, v1alpha1.IPAddressTypeIPv4, "")
		require.NoError(t, err)
		require.NotNil(t, fakePort.patchedPort)
		require.Equal(t, string(sourceCRUID), nsxutil.FindTag(fakePort.patchedPort.Tags, common.TagScopeOriginCRUID))
	})

	for _, tc := range []struct {
		name        string
		cpvmSource  bool
		sameNetwork bool
		wantOrigin  bool
	}{
		{name: "changed attachment with verified saved MAC and IP", cpvmSource: true, sameNetwork: true, wantOrigin: true},
		{name: "unrelated network does not prove takeover", cpvmSource: true},
		{name: "ordinary VM is not a migration source", sameNetwork: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := sourceCR.DeepCopy()
			destination := destCR.DeepCopy()
			source.Labels[common.LabelCPVM] = fmt.Sprint(tc.cpvmSource)
			destination.Status.Attachment.ID = "replacement-attachment"
			source.Status.NetworkInterfaceConfig = v1alpha1.NetworkInterfaceConfig{
				MACAddress:  "00:50:56:aa:bb:cc",
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.2/24"}},
			}
			destination.Status.NetworkInterfaceConfig = v1alpha1.NetworkInterfaceConfig{
				MACAddress:  "00:50:56:aa:bb:cc",
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.3/24"}},
			}
			if tc.sameNetwork {
				destination.Status.NetworkInterfaceConfig.IPAddresses[0].IPAddress = "10.0.0.2"
			}
			service, patches := createService(true)
			defer patches.Reset()
			service.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, source).Build()
			_, err := service.CreateOrUpdateSubnetPort(destination, nsxSubnet, "", nil, true, true, v1alpha1.IPAddressTypeIPv4, "")
			require.NoError(t, err)
			origin := nsxutil.FindTag(fakePort.patchedPort.Tags, common.TagScopeOriginCRUID)
			if tc.wantOrigin {
				require.Equal(t, string(sourceCRUID), origin)
			} else {
				require.Empty(t, origin)
			}
		})
	}

	t.Run("restore source lookup failure prevents backend mutation", func(t *testing.T) {
		fakePort.patchedPort = nil
		service, patches := createService(true)
		defer patches.Reset()
		mockClient := mock_client.NewMockClient(gomock.NewController(t))
		lookupErr := fmt.Errorf("source lookup unavailable")
		mockClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&corev1.Namespace{})).DoAndReturn(func(_ context.Context, _ types.NamespacedName, obj *corev1.Namespace, _ ...client.GetOption) error {
			ns.DeepCopyInto(obj)
			return nil
		}).AnyTimes()
		mockClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Namespace: "user-ns", Name: "source-vm"}, gomock.AssignableToTypeOf(&v1alpha1.SubnetPort{})).Return(lookupErr)
		service.Client = mockClient
		_, err := service.CreateOrUpdateSubnetPort(destCR, nsxSubnet, "", nil, true, true, v1alpha1.IPAddressTypeIPv4, "")
		require.ErrorIs(t, err, lookupErr)
		require.Nil(t, fakePort.patchedPort)
	})

	t.Run("restore cleans up a failed replacement but preserves a surviving migrated port", func(t *testing.T) {
		service, patches := createService(true)
		defer patches.Reset()
		fakeEntitiesClient.listFn = func(_ string, _ *string) (model.GenericPolicyRealizedResourceListResult, error) {
			return model.GenericPolicyRealizedResourceListResult{}, nsxutil.NewRealizeStateError("realization failed", 500000)
		}
		defer func() { fakeEntitiesClient.listFn = nil; fakePort.deleteFn = nil }()
		deletes := 0
		fakePort.deleteFn = func(_, _, _, _, _ string) error { deletes++; return nil }
		_, err := service.CreateOrUpdateSubnetPort(destCR, nsxSubnet, "", nil, true, true, v1alpha1.IPAddressTypeIPv4, "")
		require.True(t, nsxutil.IsRealizeStateError(err), "%v", err)
		require.Equal(t, 1, deletes)
		missing, err := service.SubnetPortStore.GetVpcSubnetPortByUID(destCR.UID)
		require.NoError(t, err)
		require.Nil(t, missing)
		// Reintroduce the same metadata as a surviving backend. Restore must never delete it.
		require.NoError(t, service.SubnetPortStore.Apply(fakePort.patchedPort))
		_, err = service.CreateOrUpdateSubnetPort(destCR, nsxSubnet, "", nil, true, true, v1alpha1.IPAddressTypeIPv4, "")
		require.True(t, nsxutil.IsRealizeStateError(err), "%v", err)
		require.Equal(t, 1, deletes)
	})

	t.Run("SupportReusePort false preserves existing origin_cr_uid tag on existing backend", func(t *testing.T) {
		fakePort.patchedPort = nil
		service, patches := createService(false)
		defer patches.Reset()

		existingPortID := "existing-port-id"
		existingDisplayName := "existing-port"
		existingPortPath := subnetPath + "/ports/" + existingPortID
		preExistingOriginUID := "pre-existing-origin-uid"
		existingPort := &model.VpcSubnetPort{
			Id:          &existingPortID,
			DisplayName: &existingDisplayName,
			Path:        &existingPortPath,
			ParentPath:  &subnetPath,
			Tags: []model.Tag{
				{Scope: common.String(common.TagScopeSubnetPortCRUID), Tag: common.String(string(destCRUID))},
				{Scope: common.String(common.TagScopeOriginCRUID), Tag: &preExistingOriginUID},
			},
		}
		err := service.SubnetPortStore.Add(existingPort)
		assert.NoError(t, err)

		_, err = service.CreateOrUpdateSubnetPort(destCR, nsxSubnet, "", nil, true, false, v1alpha1.IPAddressTypeIPv4, "")
		assert.NoError(t, err)
		assert.NotNil(t, fakePort.patchedPort)

		originTag := nsxutil.FindTag(fakePort.patchedPort.Tags, common.TagScopeOriginCRUID)
		assert.Equal(t, preExistingOriginUID, originTag, "existing origin_cr_uid tag must be preserved even when SupportReusePort is false")
	})
}
