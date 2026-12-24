package subnet

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	controllerscommon "github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	pkgmock "github.com/vmware-tanzu/nsx-operator/pkg/mock"
	mockClient "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	mockOrgRoot "github.com/vmware-tanzu/nsx-operator/pkg/mock/orgrootclient"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
	"github.com/vmware-tanzu/nsx-operator/test/unittests"
)

func TestGenerateSubnetNSTags(t *testing.T) {
	scheme := clientgoscheme.Scheme
	_ = v1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	service := &SubnetService{
		Service: common.Service{
			Client:    fakeClient,
			NSXClient: &nsx.Client{},

			NSXConfig: &config.NSXOperatorConfig{
				NsxConfig: &config.NsxConfig{
					EnforcementPoint:   "vmc-enforcementpoint",
					UseAVILoadBalancer: false,
				},
			},
		},
	}

	// Create a test namespace
	namespace := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-ns",
			UID:  "namespace-uid",
			Labels: map[string]string{
				"env":         "test",
				"ncp/project": "user-project",
			},
		},
	}

	assert.NoError(t, fakeClient.Create(context.TODO(), namespace))

	// Create NetworkInfo with VLANBackedVPC for TEP-less mode
	networkInfo := &v1alpha1.NetworkInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-ns", // Same as namespace name
			Namespace: "test-ns",
		},
		VPCs: []v1alpha1.VPCState{
			{
				NetworkStack: v1alpha1.VLANBackedVPC,
			},
		},
	}
	assert.NoError(t, fakeClient.Create(context.TODO(), networkInfo))

	// Define the Subnet object
	subnet := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-subnet",
			Namespace: "test-ns",
		},
	}

	// Generate tags for the Subnet
	tags := service.GenerateSubnetNSTags(subnet)

	// Validate the tags
	assert.NotNil(t, tags)
	assert.Equal(t, 4, len(tags)) // 4 tags should be generated

	// Check specific tags
	assert.Equal(t, "nsx-op", *tags[0].Tag)
	assert.Equal(t, "namespace-uid", *tags[1].Tag)
	assert.Equal(t, "test-ns", *tags[2].Tag)
	assert.Equal(t, "test", *tags[3].Tag)
	assert.Equal(t, "env", *tags[3].Scope)
	var tagScopes []string
	for _, tag := range tags {
		tagScopes = append(tagScopes, *tag.Scope)
	}
	assert.NotContains(t, tagScopes, "ncp/project")

	// Define the SubnetSet object
	subnetSet := &v1alpha1.SubnetSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-subnet-set",
			Namespace: "test-ns",
			Labels: map[string]string{
				common.LabelDefaultSubnetSet: common.LabelDefaultPodSubnetSet,
			},
		},
	}

	// Generate tags for the SubnetSet
	tagsSet := service.GenerateSubnetNSTags(subnetSet)

	// Validate the tags for SubnetSet
	assert.NotNil(t, tagsSet)
	assert.Equal(t, 4, len(tagsSet)) // 4 tags
	assert.Equal(t, "nsx-op", *tagsSet[0].Tag)
	assert.Equal(t, "namespace-uid", *tagsSet[1].Tag)
}

type fakeSubnetsClient struct{}

func (fakeSubnetsClient) Delete(_ string, _ string, _ string, _ string) error {
	return nil
}

func (fakeSubnetsClient) Get(_ string, _ string, _ string, _ string) (model.VpcSubnet, error) {
	return model.VpcSubnet{}, nil
}

func (fakeSubnetsClient) List(_ string, _ string, _ string, _ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.VpcSubnetListResult, error) {
	return model.VpcSubnetListResult{}, nil
}

func (fakeSubnetsClient) Patch(_ string, _ string, _ string, _ string, _ model.VpcSubnet) error {
	return nil
}

func (fakeSubnetsClient) Update(_ string, _ string, _ string, _ string, _ model.VpcSubnet) (model.VpcSubnet, error) {
	return model.VpcSubnet{}, nil
}

type fakeSubnetStatusClient struct{}

func (fakeSubnetStatusClient) List(_ string, _ string, _ string, _ string) (model.VpcSubnetStatusListResult, error) {
	return model.VpcSubnetStatusListResult{}, nil
}

type fakeRealizedEntitiesClient struct{}

func (fakeRealizedEntitiesClient) List(_ string, _ *string) (model.GenericPolicyRealizedResourceListResult, error) {
	// GenericPolicyRealizedResource
	state := model.GenericPolicyRealizedResource_STATE_REALIZED
	return model.GenericPolicyRealizedResourceListResult{
		Results: []model.GenericPolicyRealizedResource{
			{
				State:      &state,
				EntityType: common.String("RealizedLogicalPort"),
			},
		},
	}, nil
}

func TestInitializeSubnetService(t *testing.T) {
	clusterName := "k8scl-one:test"
	subnetID := "fakeSubnetUID"
	subnetName := "fakeSubnetName"
	nsName := "fakeNamespaceName"
	subnet := &v1alpha1.Subnet{
		TypeMeta:   metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{UID: types.UID(subnetID), Name: subnetName, Namespace: nsName},
		Spec: v1alpha1.SubnetSpec{
			AccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePublic)},
		Status: v1alpha1.SubnetStatus{},
	}
	nsxSubnetID := util.GenerateIDByObject(subnet)

	basicTags := util.BuildBasicTags(clusterName, subnet, "")
	fakeVPCPath := "/orgs/default/projects/nsx_operator_e2e_test/vpcs/subnet-e2e_8f36f7fc-90cd-4e65-a816-daf3ecd6a0f9"
	fakeSubnetPath := fmt.Sprintf("%s/subnet-e2e_8f36f7fc-90cd-4e65-a816-daf3ecd6a0f9/subnets/%s", fakeVPCPath, nsxSubnetID)

	vpcResourceInfo, _ := common.ParseVPCResourcePath(fakeVPCPath)

	testCases := []struct {
		name                          string
		prepareFunc                   func(mockOrgRootClient *mockOrgRoot.MockOrgRootClient) *gomonkey.Patches
		existingSubnetCR              *v1alpha1.Subnet
		existingVPCInfo               *common.VPCResourceInfo
		subnetCRTags                  []model.Tag
		expectAllSubnetNum            int
		expectAllSubnetNumAfterCreate int
		expectCreateSubnetUID         string
	}{
		{
			name:               "Subnet does not exist",
			existingSubnetCR:   subnet,
			expectAllSubnetNum: 0,
			existingVPCInfo:    &vpcResourceInfo,
			prepareFunc: func(mockOrgRootClient *mockOrgRoot.MockOrgRootClient) *gomonkey.Patches {
				fakeVpcSubnet := model.VpcSubnet{Path: &fakeSubnetPath, Id: &nsxSubnetID, Tags: basicTags, ParentPath: &fakeVPCPath, DisplayName: &nsxSubnetID}
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Get", func(_ *fakeSubnetsClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string) (model.VpcSubnet, error) {
					return fakeVpcSubnet, nil
				})
				// OrgRootClient.Patch is called for cleanup.
				mockOrgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				return patches
			},
			subnetCRTags:                  []model.Tag{},
			expectAllSubnetNumAfterCreate: 1,
			expectCreateSubnetUID:         nsxSubnetID,
		},
		{
			name:             "Subnet exists and not change",
			existingSubnetCR: subnet,
			existingVPCInfo:  &vpcResourceInfo,
			prepareFunc: func(mockOrgRootClient *mockOrgRoot.MockOrgRootClient) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeQueryClient{}), "List", func(_ *fakeQueryClient, _ string, _ *string, _ *string, _ *int64, _ *bool, _ *string) (model.SearchResponse, error) {
					cursor := "1"
					resultCount := int64(1)
					tags := data.NewListValue()
					for _, basicTag := range basicTags {
						tags.Add(data.NewStructValue("", map[string]data.DataValue{"scope": data.NewStringValue(*basicTag.Scope), "tag": data.NewStringValue(*basicTag.Tag)}))
					}
					mode := "DHCP_DEACTIVATED"
					dhcpConfig := data.NewStructValue("", map[string]data.DataValue{"mode": data.NewStringValue(mode)})
					return model.SearchResponse{
						Results: []*data.StructValue{data.NewStructValue("",
							map[string]data.DataValue{
								"resource_type":      data.NewStringValue("VpcSubnet"),
								"id":                 data.NewStringValue(nsxSubnetID),
								"access_mode":        data.NewStringValue("Public"),
								"display_name":       data.NewStringValue(subnetName),
								"path":               data.NewStringValue(fakeSubnetPath),
								"parent_path":        data.NewStringValue(fakeVPCPath),
								"tags":               tags,
								"subnet_dhcp_config": dhcpConfig,
							})},
						Cursor: &cursor, ResultCount: &resultCount,
					}, nil
				})
				fakeVpcSubnet := model.VpcSubnet{Path: &fakeSubnetPath, Id: &nsxSubnetID, Tags: basicTags, ParentPath: &fakeVPCPath, DisplayName: &nsxSubnetID}
				patches.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Get", func(_ *fakeSubnetsClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string) (model.VpcSubnet, error) {
					return fakeVpcSubnet, nil
				})
				// OrgRootClient.Patch is called for cleanup.
				mockOrgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				return patches
			},
			subnetCRTags:                  []model.Tag{},
			expectAllSubnetNum:            1,
			expectAllSubnetNumAfterCreate: 1,
			expectCreateSubnetUID:         nsxSubnetID,
		},
		{
			name:             "Subnet exists and changed",
			existingSubnetCR: subnet,
			existingVPCInfo:  &vpcResourceInfo,
			prepareFunc: func(mockOrgRootClient *mockOrgRoot.MockOrgRootClient) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeQueryClient{}), "List", func(_ *fakeQueryClient, _ string, _ *string, _ *string, _ *int64, _ *bool, _ *string) (model.SearchResponse, error) {
					cursor := "1"
					resultCount := int64(1)
					tags := data.NewListValue()
					for _, basicTag := range basicTags {
						tags.Add(data.NewStructValue("", map[string]data.DataValue{"scope": data.NewStringValue(*basicTag.Scope), "tag": data.NewStringValue(*basicTag.Tag)}))
					}
					tags.Add(data.NewStructValue("", map[string]data.DataValue{"scope": data.NewStringValue("fakeScope"), "tag": data.NewStringValue("fakeTag")}))
					return model.SearchResponse{
						Results: []*data.StructValue{data.NewStructValue("",
							map[string]data.DataValue{
								"resource_type": data.NewStringValue("VpcSubnet"),
								"id":            data.NewStringValue(nsxSubnetID),
								"display_name":  data.NewStringValue(subnetName),
								"path":          data.NewStringValue(fakeSubnetPath),
								"parent_path":   data.NewStringValue(fakeVPCPath),
								"tags":          tags,
							})},
						Cursor: &cursor, ResultCount: &resultCount,
					}, nil
				})
				fakeVpcSubnet := model.VpcSubnet{Path: &fakeSubnetPath, Id: &nsxSubnetID, Tags: basicTags, ParentPath: &fakeVPCPath, DisplayName: &nsxSubnetID}
				patches.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Get", func(_ *fakeSubnetsClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string) (model.VpcSubnet, error) {
					return fakeVpcSubnet, nil
				})
				// OrgRootClient.Patch is called for cleanup.
				mockOrgRootClient.EXPECT().Patch(gomock.Any(), gomock.Any()).Return(nil).Times(1)
				return patches
			},
			expectAllSubnetNum:            1,
			expectAllSubnetNumAfterCreate: 1,
			expectCreateSubnetUID:         nsxSubnetID,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			mockOrgRootClient := mockOrgRoot.NewMockOrgRootClient(ctrl)

			newScheme := runtime.NewScheme()
			utilruntime.Must(clientgoscheme.AddToScheme(newScheme))
			utilruntime.Must(v1alpha1.AddToScheme(newScheme))
			fakeClient := fake.NewClientBuilder().WithScheme(newScheme).Build()
			commonService := common.Service{
				Client: fakeClient,
				NSXClient: &nsx.Client{
					OrgRootClient:          mockOrgRootClient,
					SubnetsClient:          &fakeSubnetsClient{},
					QueryClient:            &fakeQueryClient{},
					RealizedEntitiesClient: &fakeRealizedEntitiesClient{},
					NsxConfig: &config.NSXOperatorConfig{
						CoeConfig: &config.CoeConfig{
							Cluster: clusterName,
						},
					},
				},
				NSXConfig: &config.NSXOperatorConfig{
					CoeConfig: &config.CoeConfig{
						Cluster: clusterName,
					},
				},
			}
			var patches *gomonkey.Patches
			if tc.prepareFunc != nil {
				patches = tc.prepareFunc(mockOrgRootClient)
				defer patches.Reset()
			}
			patches.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode,
				func(_ client.Client, _ string) (bool, error) {
					return false, nil
				})
			subnetPortService := &pkgmock.MockSubnetPortServiceProvider{}
			service, err := InitializeSubnetService(commonService, subnetPortService)
			require.Same(t, subnetPortService, service.SubnetPortService)

			assert.NoError(t, err)
			res := service.ListAllSubnet()
			assert.Equal(t, tc.expectAllSubnetNum, len(res))

			createdNSXSubnet, err := service.CreateOrUpdateSubnet(tc.existingSubnetCR, *tc.existingVPCInfo, tc.subnetCRTags)
			assert.NoError(t, err)
			assert.Equal(t, tc.expectCreateSubnetUID, *createdNSXSubnet.Id)

			res = service.ListAllSubnet()

			assert.Equal(t, tc.expectAllSubnetNumAfterCreate, len(res))

			nsxSubnets := service.GetSubnetsByIndex(common.TagScopeSubnetCRUID, subnetID)
			assert.Equal(t, 1, len(nsxSubnets))

			getByKey, err := service.GetSubnetByKey(nsxSubnetID)
			assert.NoError(t, err)
			assert.Equal(t, fakeSubnetPath, *getByKey.Path)

			getByPath, err := service.GetSubnetByPath(fakeSubnetPath, false)
			assert.NoError(t, err)
			assert.Equal(t, nsxSubnetID, *getByPath.Id)

			err = service.CleanupVPCChildResources(context.TODO(), "")
			assert.NoError(t, err)

			assert.Equal(t, 0, len(service.ListAllSubnet()))
		})
	}
}

func TestInitializeSubnetService_Error(t *testing.T) {
	commonService := common.Service{
		NSXClient: &nsx.Client{
			QueryClient: &fakeQueryClient{},
			NsxConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
	}
	patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeQueryClient{}), "List", func(_ *fakeQueryClient, _ string, _ *string, _ *string, _ *int64, _ *bool, _ *string) (model.SearchResponse, error) {
		return model.SearchResponse{}, fmt.Errorf("mock subnet search error")
	})
	defer patches.Reset()

	_, err := InitializeSubnetService(commonService, nil)
	assert.ErrorContains(t, err, "mock subnet search error")
}

func TestSubnetService_GetSubnetByCR(t *testing.T) {
	service := &SubnetService{
		Service:     common.Service{},
		SubnetStore: buildSubnetStore(),
	}

	testCases := []struct {
		name           string
		prepareFunc    func() *gomonkey.Patches
		subnetCR       *v1alpha1.Subnet
		expectedSubnet *model.VpcSubnet
		expectedErr    string
	}{
		{
			name: "sharedSubnet",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*SubnetService).GetNSXSubnetFromCacheOrAPI, func(s *SubnetService, associatedResource string, forceAPI bool) (*model.VpcSubnet, error) {
					return &model.VpcSubnet{Id: common.String("subnet-1")}, nil
				})
				return patches
			},
			subnetCR: &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "subnet-1",
					Namespace:   "ns-1",
					Annotations: map[string]string{common.AnnotationAssociatedResource: "default:ns-1:subnet-1"},
				},
			},
			expectedSubnet: &model.VpcSubnet{Id: common.String("subnet-1")},
		},
		{
			name: "SubnetNotFound",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*SubnetService).GetSubnetsByIndex, func(s *SubnetService, key string, value string) []*model.VpcSubnet {
					return []*model.VpcSubnet{}
				})
				return patches
			},
			subnetCR: &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "subnet-1",
					Namespace: "ns-1",
					UID:       "subnet-uid-1",
				},
			},
			expectedErr: "empty NSX resource path for Subnet CR subnet-1(subnet-uid-1)",
		},
		{
			name: "MultipleSubnet",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*SubnetService).GetSubnetsByIndex, func(s *SubnetService, key string, value string) []*model.VpcSubnet {
					return []*model.VpcSubnet{{Id: common.String("subnet-1")}, {Id: common.String("subnet-2")}}
				})
				return patches
			},
			subnetCR: &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "subnet-1",
					Namespace: "ns-1",
					UID:       "subnet-uid-1",
				},
			},
			expectedErr: "multiple NSX Subnets found for Subnet CR subnet-1(subnet-uid-1)",
		},
		{
			name: "SubnetFound",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*SubnetService).GetSubnetsByIndex, func(s *SubnetService, key string, value string) []*model.VpcSubnet {
					return []*model.VpcSubnet{{Id: common.String("subnet-1")}}
				})
				return patches
			},
			subnetCR: &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "subnet-1",
					Namespace: "ns-1",
					UID:       "subnet-uid-1",
				},
			},
			expectedSubnet: &model.VpcSubnet{Id: common.String("subnet-1")},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			patches := tc.prepareFunc()
			defer patches.Reset()
			subnets, err := service.GetSubnetByCR(tc.subnetCR)
			if tc.expectedErr != "" {
				assert.Contains(t, err.Error(), tc.expectedErr)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, tc.expectedSubnet, subnets)
			}
		})
	}
}

func TestSubnetService_GetSubnetByPath(t *testing.T) {
	service := &SubnetService{
		Service:     common.Service{},
		SubnetStore: buildSubnetStore(),
	}
	testCases := []struct {
		name           string
		prepareFunc    func() *gomonkey.Patches
		sharedSubnet   bool
		expectedSubnet *model.VpcSubnet
	}{
		{
			name: "sharedSubnet",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*SubnetService).GetNSXSubnetFromCacheOrAPI, func(s *SubnetService, associatedResource string, forceAPI bool) (*model.VpcSubnet, error) {
					return &model.VpcSubnet{Id: common.String("subnet-1")}, nil
				})
				return patches
			},
			sharedSubnet:   true,
			expectedSubnet: &model.VpcSubnet{Id: common.String("subnet-1")},
		},
		{
			name: "notSharedSubnet",
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*SubnetService).GetSubnetByKey, func(s *SubnetService, key string) (*model.VpcSubnet, error) {
					return &model.VpcSubnet{Id: common.String("subnet-1")}, nil
				})
				return patches
			},
			expectedSubnet: &model.VpcSubnet{Id: common.String("subnet-1")},
		},
	}
	for _, tc := range testCases {
		patches := tc.prepareFunc()
		subnets, err := service.GetSubnetByPath("/orgs/default/projects/default/vpcs/ns-1/subnets/subnet-1", tc.sharedSubnet)
		assert.Nil(t, err)
		assert.Equal(t, tc.expectedSubnet, subnets)
		patches.Reset()
	}
}

func TestSubnetService_UpdateSubnetSet(t *testing.T) {
	fakeSubnetPath := "/orgs/default/projects/nsx_operator_e2e_test/vpcs/subnet-e2e_xxxx/subnets/subnet_id"
	mockCtl := gomock.NewController(t)
	k8sClient := mockClient.NewMockClient(mockCtl)
	defer mockCtl.Finish()
	service := &SubnetService{
		Service: common.Service{
			Client:    k8sClient,
			NSXClient: &nsx.Client{},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
		SubnetStore: &SubnetStore{
			ResourceStore: common.ResourceStore{
				Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
					common.TagScopeSubnetCRUID:    subnetIndexFunc,
					common.TagScopeSubnetSetCRUID: subnetSetIndexFunc,
					common.TagScopeVMNamespace:    subnetIndexVMNamespaceFunc,
					common.TagScopeNamespace:      subnetIndexNamespaceFunc,
				}),
				BindingType: model.VpcSubnetBindingType(),
			},
		},
	}
	tags := []model.Tag{
		{
			Scope: common.String("nsx-op/subnet_uid"),
			Tag:   common.String("subnet-1"),
		},
		{
			Scope: common.String("nsx-op/subnetset_uid"),
			Tag:   common.String("subnetset-1"),
		},
		{
			Scope: common.String("nsx-op/namespace"),
			Tag:   common.String("ns-1"),
		},
	}
	vpcSubnets := []*model.VpcSubnet{
		{
			Path: &fakeSubnetPath,
			Id:   common.String("subnet-1"),
			Tags: tags,
			SubnetDhcpConfig: &model.SubnetDhcpConfig{
				Mode: common.String("DHCP_SERVER"),
			},
			AdvancedConfig: &model.SubnetAdvancedConfig{
				StaticIpAllocation: &model.StaticIpAllocation{
					Enabled: common.Bool(false),
				},
			},
		},
	}

	k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
		subnetSet := obj.(*v1alpha1.SubnetSet)
		subnetSet.Namespace = "ns-1"
		subnetSet.Name = "subnetset-1"
		return nil
	})

	patchesCreateOrUpdateSubnet := gomonkey.ApplyFunc((*SubnetService).createOrUpdateSubnet,
		func(r *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
			return &model.VpcSubnet{Path: &fakeSubnetPath}, nil
		})
	defer patchesCreateOrUpdateSubnet.Reset()
	patchesNSXCheckVersion := gomonkey.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
		return true
	})
	defer patchesNSXCheckVersion.Reset()
	patchesTepLess := gomonkey.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode,
		func(_ client.Client, _ string) (bool, error) {
			return false, nil
		})
	defer patchesTepLess.Reset()
	err := service.UpdateSubnetSet("ns-1", vpcSubnets, tags, &v1alpha1.SubnetSet{})
	assert.Nil(t, err)
}

func TestSubnetService_createOrUpdateSubnet(t *testing.T) {
	fakeSubnet := model.VpcSubnet{
		Id:   common.String("subnet-1"),
		Path: common.String("/orgs/default/projects/default/vpcs/default/subnets/subnet-path-1"),
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeSubnetSetCRUID),
				Tag:   common.String("subnetset-1"),
			},
		},
		DisplayName: common.String("subnet-1"),
		ParentPath:  common.String("/orgs/default/projects/default/vpcs/default"),
	}

	service := &SubnetService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				SubnetsClient:      &fakeSubnetsClient{}, // Custom fake
				SubnetStatusClient: &fakeSubnetStatusClient{},
			},
		},
		SubnetStore: buildSubnetStore(),
	}

	tests := []struct {
		name        string
		nsxSubnet   *model.VpcSubnet
		vpcInfo     *common.VPCResourceInfo
		restoreMode bool
		setupMocks  func(p *gomonkey.Patches)
		wantErr     bool
	}{
		{
			name:        "Successful creation in normal mode",
			nsxSubnet:   &fakeSubnet,
			vpcInfo:     &common.VPCResourceInfo{OrgID: "o", ProjectID: "p", VPCID: "v"},
			restoreMode: false,
			setupMocks: func(p *gomonkey.Patches) {
				// Patch the Get method on the fake client to return the subnet
				p.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Get",
					func(_ *fakeSubnetsClient, _, _, _, _ string) (model.VpcSubnet, error) {
						return fakeSubnet, nil
					})
				// Patch the Patch method
				p.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Patch",
					func(_ *fakeSubnetsClient, _, _, _, _ string, _ model.VpcSubnet) error {
						return nil
					})
				// Patch the realization check
				p.ApplyPrivateMethod(reflect.TypeOf(service), "checkSubnetRealizeState",
					func(_ *SubnetService, _ *model.VpcSubnet) error {
						return nil
					})
				p.ApplyMethod(reflect.TypeOf(service), "UpdateSubnetSetStatus",
					func(_ *SubnetService, _ *v1alpha1.SubnetSet) error {
						return nil
					})
			},
			wantErr: false,
		},
		{
			name:        "Successful creation in restore mode",
			nsxSubnet:   &fakeSubnet,
			vpcInfo:     &common.VPCResourceInfo{OrgID: "o", ProjectID: "p", VPCID: "v"},
			restoreMode: true,
			setupMocks: func(p *gomonkey.Patches) {
				// Patch the Get method on the fake client to return the subnet
				p.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Get",
					func(_ *fakeSubnetsClient, _, _, _, _ string) (model.VpcSubnet, error) {
						return fakeSubnet, nil
					})
				// Patch the Patch method
				p.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Patch",
					func(_ *fakeSubnetsClient, _, _, _, _ string, _ model.VpcSubnet) error {
						return nil
					})
				// Patch the realization check
				p.ApplyPrivateMethod(reflect.TypeOf(service), "checkSubnetRealizeState",
					func(_ *SubnetService, _ *model.VpcSubnet) error {
						return nil
					})
			},
			wantErr: false,
		},
		{
			name:        "Fail on NSX Patch error",
			nsxSubnet:   &fakeSubnet,
			vpcInfo:     &common.VPCResourceInfo{OrgID: "o", ProjectID: "p", VPCID: "v"},
			restoreMode: false,
			setupMocks: func(p *gomonkey.Patches) {
				p.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Patch",
					func(_ *fakeSubnetsClient, _, _, _, _ string, _ model.VpcSubnet) error {
						return errors.New("nsx-error")
					})
			},
			wantErr: true,
		},
	}

	// 3. Execution Loop
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patches := gomonkey.NewPatches()
			defer patches.Reset()

			if tt.setupMocks != nil {
				tt.setupMocks(patches)
			}

			// We pass a SubnetSet as the obj to test the status update branch
			obj := &v1alpha1.SubnetSet{}

			res, err := service.createOrUpdateSubnet(obj, tt.nsxSubnet, tt.vpcInfo, tt.restoreMode)

			if tt.wantErr {
				assert.Error(t, err)
				assert.Nil(t, res)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, res)
			}
		})
	}
}

func TestSubnetService_createOrUpdateSubnet_RestoreMode(t *testing.T) {
	scheme := clientgoscheme.Scheme
	_ = v1alpha1.AddToScheme(scheme)

	subnetSet := &v1alpha1.SubnetSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-subnetset",
			Namespace: "test-ns",
			UID:       "test-subnetset-uid",
		},
		Status: v1alpha1.SubnetSetStatus{
			Conditions: []v1alpha1.Condition{
				{
					Type:   v1alpha1.SubnetCreationFailed,
					Status: corev1.ConditionTrue,
					Reason: "SubnetCreationFailed",
				},
				{
					Type:   v1alpha1.Ready,
					Status: corev1.ConditionFalse,
					Reason: "SubnetCreationFailed",
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.SubnetSet{}).WithObjects(subnetSet).Build()

	fakeSubnet := model.VpcSubnet{
		Id:          common.String("subnet-1"),
		Path:        common.String("/orgs/default/projects/default/vpcs/default/subnets/subnet-1"),
		DisplayName: common.String("subnet-1"),
		ParentPath:  common.String("/orgs/default/projects/default/vpcs/default"),
	}

	service := &SubnetService{
		Service: common.Service{
			Client: fakeClient,
			NSXClient: &nsx.Client{
				SubnetsClient:      &fakeSubnetsClient{},
				SubnetStatusClient: &fakeSubnetStatusClient{},
			},
		},
		SubnetStore: buildSubnetStore(),
	}

	patches := gomonkey.NewPatches()
	defer patches.Reset()
	patches.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Get",
		func(_ *fakeSubnetsClient, _, _, _, _ string) (model.VpcSubnet, error) {
			return fakeSubnet, nil
		})
	patches.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Patch",
		func(_ *fakeSubnetsClient, _, _, _, _ string, _ model.VpcSubnet) error {
			return nil
		})
	patches.ApplyPrivateMethod(reflect.TypeOf(service), "checkSubnetRealizeState",
		func(_ *SubnetService, _ *model.VpcSubnet) error {
			return nil
		})

	vpcInfo := &common.VPCResourceInfo{OrgID: "default", ProjectID: "default", VPCID: "default"}

	// 1. In restoreMode = true: SubnetCreationFailed condition MUST NOT be removed
	_, err := service.createOrUpdateSubnet(subnetSet, &fakeSubnet, vpcInfo, true)
	assert.NoError(t, err)

	updatedSubnetSet := &v1alpha1.SubnetSet{}
	err = fakeClient.Get(context.TODO(), client.ObjectKeyFromObject(subnetSet), updatedSubnetSet)
	assert.NoError(t, err)

	hasCondition := false
	for _, cond := range updatedSubnetSet.Status.Conditions {
		if cond.Type == v1alpha1.SubnetCreationFailed {
			hasCondition = true
			break
		}
	}
	assert.True(t, hasCondition, "SubnetCreationFailed condition should remain intact in restore mode")
	unittests.NewGuard(t, unittests.Metadata{
		Feature:     "subnet",
		Component:   "subnet_service",
		Scenario:    "restore_preserves_conditions",
		Description: "Verify SubnetSet conditions and cached NSX subnet after reconciliation",
	}).AssertOutput(map[string]interface{}{"status": updatedSubnetSet.Status, "cachedSubnet": service.SubnetStore.GetByKey("subnet-1")})

	// 2. In restoreMode = false: SubnetCreationFailed condition MUST be removed
	patches.ApplyMethod(reflect.TypeOf(service), "UpdateSubnetSetStatus",
		func(_ *SubnetService, _ *v1alpha1.SubnetSet) error {
			return nil
		})
	_, err = service.createOrUpdateSubnet(subnetSet, &fakeSubnet, vpcInfo, false)
	assert.NoError(t, err)

	err = fakeClient.Get(context.TODO(), client.ObjectKeyFromObject(subnetSet), updatedSubnetSet)
	assert.NoError(t, err)

	hasCondition = false
	for _, cond := range updatedSubnetSet.Status.Conditions {
		if cond.Type == v1alpha1.SubnetCreationFailed {
			hasCondition = true
			break
		}
	}
	assert.False(t, hasCondition, "SubnetCreationFailed condition should be removed when not in restore mode")
	unittests.NewGuard(t, unittests.Metadata{
		Feature:     "subnet",
		Component:   "subnet_service",
		Scenario:    "normal_reconcile_clears_failure",
		Description: "Verify SubnetSet conditions and cached NSX subnet after reconciliation",
	}).AssertOutput(map[string]interface{}{"status": updatedSubnetSet.Status, "cachedSubnet": service.SubnetStore.GetByKey("subnet-1")})
}

func TestSubnetService_DeleteSubnet(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mockClient.NewMockClient(mockCtl)
	defer mockCtl.Finish()
	service := &SubnetService{
		Service: common.Service{
			Client: k8sClient,
			NSXClient: &nsx.Client{
				SubnetsClient: &fakeSubnetsClient{},
			},
		},
		SubnetStore: &SubnetStore{
			ResourceStore: common.ResourceStore{
				Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
					common.TagScopeSubnetCRUID:    subnetIndexFunc,
					common.TagScopeSubnetSetCRUID: subnetSetIndexFunc,
					common.TagScopeVMNamespace:    subnetIndexVMNamespaceFunc,
					common.TagScopeNamespace:      subnetIndexNamespaceFunc,
				}),
				BindingType: model.VpcSubnetBindingType(),
			},
		},
	}

	fakeSubnet := model.VpcSubnet{
		Id:   common.String("subnet-1"),
		Path: common.String("/orgs/default/projects/default/vpcs/default/subnets/subnet-path-1"),
		Tags: []model.Tag{
			{
				Scope: common.String(common.TagScopeSubnetSetCRUID),
				Tag:   common.String("subnetset-1"),
			},
		},
	}

	testCases := []struct {
		name                 string
		prepareFunc          func() *gomonkey.Patches
		expectedErr          string
		wantSubnetStoreCount int
	}{
		{
			name: "Delete Subnet for SubnetSet Failure",
			prepareFunc: func() *gomonkey.Patches {
				_ = service.SubnetStore.Apply(&fakeSubnet)

				// Mock ParseVPCResourcePath to avoid nil pointer dereference
				patches := gomonkey.ApplyFunc(common.ParseVPCResourcePath, func(path string) (common.VPCResourceInfo, error) {
					return common.VPCResourceInfo{
						OrgID:     "default",
						ProjectID: "default",
						VPCID:     "default",
						ID:        "subnet-1",
					}, nil
				})

				// Mock the Delete method to return an error
				patches.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Delete", func(_ *fakeSubnetsClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string) error {
					return apierrors.NewInvalidRequest()
				})
				return patches
			},
			expectedErr:          "com.vmware.vapi.std.errors.invalid_request",
			wantSubnetStoreCount: 1,
		},
		{
			name: "Delete Subnet for SubnetSet Success",
			prepareFunc: func() *gomonkey.Patches {
				_ = service.SubnetStore.Apply(&fakeSubnet)

				// Mock ParseVPCResourcePath to avoid nil pointer dereference
				patches := gomonkey.ApplyFunc(common.ParseVPCResourcePath, func(path string) (common.VPCResourceInfo, error) {
					return common.VPCResourceInfo{
						OrgID:     "default",
						ProjectID: "default",
						VPCID:     "default",
						ID:        "subnet-1",
					}, nil
				})

				// Mock the Delete method to return nil (success)
				patches.ApplyMethod(reflect.TypeOf(&fakeSubnetsClient{}), "Delete", func(_ *fakeSubnetsClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string) error {
					return nil
				})
				return patches
			},
			wantSubnetStoreCount: 0,
		},
	}

	for _, tt := range testCases {
		t.Run(tt.name, func(t *testing.T) {
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc()
				defer patches.Reset()
			}
			err := service.DeleteSubnet(fakeSubnet)
			if tt.expectedErr != "" {
				assert.NotNil(t, err, "Expected an error but got nil")
				if err != nil {
					assert.Equal(t, tt.expectedErr, err.Error())
				}
			} else {
				assert.Nil(t, err)
			}
			assert.Equal(t, tt.wantSubnetStoreCount, len(service.SubnetStore.ListKeys()))
		})
	}
}

func TestSubnetService_RestoreSubnetSet(t *testing.T) {
	patchesTepLess := gomonkey.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode,
		func(_ client.Client, _ string) (bool, error) {
			return false, nil
		})
	defer patchesTepLess.Reset()
	patchesTepLess.ApplyFunc(util.GetRandomIndexString, func() string { return "restore1" })
	type restoreCall struct {
		Subnet      model.VpcSubnet `json:"subnet"`
		RestoreMode bool            `json:"restoreMode"`
	}
	calls := []restoreCall{}
	indexLookups := []string{}

	service := &SubnetService{
		Service: common.Service{
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "test-cluster",
				},
			},
		},
		SubnetStore: buildSubnetStore(),
	}
	tests := []struct {
		name        string
		subnetset   *v1alpha1.SubnetSet
		prepareFunc func() *gomonkey.Patches
		expectedErr string
	}{
		{
			name: "RestoreSubnets",
			subnetset: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pod-default",
					Namespace: "ns-1",
					UID:       "pod-default-ns-1",
				},
				Status: v1alpha1.SubnetSetStatus{
					Subnets: []v1alpha1.SubnetInfo{
						{NetworkAddresses: []string{"10.0.0.0/28"}},
						{NetworkAddresses: []string{"10.0.0.16/28"}},
					},
				},
			},
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*SubnetStore).GetByIndex, func(s *SubnetStore, key string, value string) []*model.VpcSubnet {
					if key == common.TagScopeSubnetSetCRUID {
						indexLookups = append(indexLookups, value)
					}
					return []*model.VpcSubnet{}
				})
				patches.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(service *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
					calls = append(calls, restoreCall{Subnet: *nsxSubnet, RestoreMode: restoreMode})
					return nil, nil
				})
				return patches
			},
		},
		{
			name: "UpdateSubnets",
			subnetset: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pod-default",
					Namespace: "ns-1",
					UID:       "pod-default-ns-1",
				},
				Status: v1alpha1.SubnetSetStatus{
					Subnets: []v1alpha1.SubnetInfo{
						{NetworkAddresses: []string{"10.0.0.0/28"}},
					},
				},
			},
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*SubnetStore).GetByIndex, func(s *SubnetStore, key string, value string) []*model.VpcSubnet {
					if key == common.TagScopeSubnetSetCRUID {
						indexLookups = append(indexLookups, value)
					}
					switch key {
					case common.TagScopeSubnetSetCRUID:
						return []*model.VpcSubnet{
							{Id: common.String("existing-subnet"), Path: common.String("/orgs/default/projects/default/vpcs/vpc-1/subnets/existing-subnet"), IpAddresses: []string{"10.0.0.0/28"}},
						}
					}
					return []*model.VpcSubnet{}
				})
				patches.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(service *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
					calls = append(calls, restoreCall{Subnet: *nsxSubnet, RestoreMode: restoreMode})
					return nil, nil
				})
				return patches
			},
		},
		{
			name: "RestoreSubnetsFailure",
			subnetset: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pod-default",
					Namespace: "ns-1",
					UID:       "pod-default-ns-1",
				},
				Status: v1alpha1.SubnetSetStatus{
					Subnets: []v1alpha1.SubnetInfo{
						{NetworkAddresses: []string{"10.0.0.0/28"}},
					},
				},
			},
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*SubnetStore).GetByIndex, func(s *SubnetStore, key string, value string) []*model.VpcSubnet {
					if key == common.TagScopeSubnetSetCRUID {
						indexLookups = append(indexLookups, value)
					}
					return []*model.VpcSubnet{}
				})
				patches.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(service *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
					calls = append(calls, restoreCall{Subnet: *nsxSubnet, RestoreMode: restoreMode})
					return nil, fmt.Errorf("mocked error")
				})
				return patches
			},
			expectedErr: "mocked error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls = []restoreCall{}
			indexLookups = []string{}
			patches := tt.prepareFunc()
			defer patches.Reset()
			err := service.RestoreSubnetSet(tt.subnetset.DeepCopy(), common.VPCResourceInfo{}, []model.Tag{})
			errText := ""
			if tt.expectedErr != "" {
				require.ErrorContains(t, err, tt.expectedErr)
				errText = err.Error()
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, []string{string(tt.subnetset.UID)}, indexLookups)
			require.Len(t, calls, len(tt.subnetset.Status.Subnets))
			for _, call := range calls {
				assert.True(t, call.RestoreMode)
			}
			unittests.NewGuard(t, unittests.Metadata{
				Feature:     "subnet",
				Component:   "subnet_service",
				Scenario:    tt.name,
				Description: "Verify restored NSX subnet payloads and restore mode propagation",
			}).AssertOutput(map[string]interface{}{"calls": calls, "error": errText})
		})
	}
	t.Run("UnchangedSubnetSkipsAPI", func(t *testing.T) {
		obj := tests[1].subnetset.DeepCopy()
		existing, err := service.buildSubnet(obj, []model.Tag{}, obj.Status.Subnets[0].NetworkAddresses, &common.VPCResourceInfo{})
		require.NoError(t, err)
		patches := gomonkey.ApplyFunc((*SubnetStore).GetByIndex, func(_ *SubnetStore, key, value string) []*model.VpcSubnet {
			if key == common.TagScopeSubnetSetCRUID {
				return []*model.VpcSubnet{existing}
			}
			return nil
		})
		defer patches.Reset()
		apiCalls := 0
		patches.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(_ *SubnetService, _ client.Object, _ *model.VpcSubnet, _ *common.VPCResourceInfo, _ bool) (*model.VpcSubnet, error) {
			apiCalls++
			return nil, nil
		})
		require.NoError(t, service.RestoreSubnetSet(obj, common.VPCResourceInfo{}, []model.Tag{}))
		assert.Zero(t, apiCalls)
		unittests.NewGuard(t, unittests.Metadata{
			Feature:     "subnet",
			Component:   "subnet_service",
			Scenario:    "unchanged_subnet_skips_api",
			Description: "Verify unchanged restored subnet avoids NSX writes and retains status",
		}).AssertOutput(map[string]interface{}{"apiCalls": apiCalls, "status": obj.Status})
	})

}

func TestBuildSubnetCR(t *testing.T) {
	// Test cases
	tests := []struct {
		name           string
		ns             string
		subnetName     string
		vpcFullID      string
		associatedName string
		nsxSubnet      *model.VpcSubnet
		expectedSubnet *v1alpha1.Subnet
	}{
		{
			name:           "Build Subnet CR with segment tracking",
			ns:             "test-ns",
			subnetName:     "test-subnet",
			vpcFullID:      "proj-1:vpc-1",
			associatedName: "proj-1:vpc-1:subnet-1",
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Private_TGW"),
				Ipv4SubnetSize: common.Int64(24),
				IpAddressType:  common.String("IPV4"),
				AdvancedConfig: &model.SubnetAdvancedConfig{
					ConnectivityState: common.String("CONNECTED"),
				},
				Tags: []model.Tag{
					{
						Scope: common.String(common.TagScopeWCPSegmentTrackingSubnet),
						Tag:   common.String("/infra/segments/seg-tracking-1"),
					},
				},
			},
			expectedSubnet: &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-subnet",
					Namespace: "test-ns",
					Annotations: map[string]string{
						common.AnnotationAssociatedResource: "proj-1:vpc-1:subnet-1",
						common.AnnotationSegmentPath:        "/infra/segments/seg-tracking-1",
					},
				},
				Spec: v1alpha1.SubnetSpec{
					VPCName:        "proj-1:vpc-1",
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModeProject),
					IPv4SubnetSize: 24,
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{
							Enabled: common.Bool(false),
						},
					},
				},
			},
		},
		{
			// When creating shared Subnet CR, accessMode should be populated from NSX subnet
			name:           "Build Subnet CR with NSX Subnet - Public AccessMode",
			ns:             "test-ns",
			subnetName:     "shared-subnet",
			vpcFullID:      "proj-1:vpc-1",
			associatedName: "proj-1:vpc-1:shared-subnet",
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Public"),
				Ipv4SubnetSize: common.Int64(16),
				IpAddresses:    []string{"192.168.0.80/28"},
			},
			expectedSubnet: &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "shared-subnet",
					Namespace: "test-ns",
					Annotations: map[string]string{
						common.AnnotationAssociatedResource: "proj-1:vpc-1:shared-subnet",
					},
				},
				Spec: v1alpha1.SubnetSpec{
					VPCName:        "proj-1:vpc-1",
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPv4SubnetSize: 16,
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPAddresses:    []string{"192.168.0.80/28"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{
							Enabled: common.Bool(false),
						},
					},
				},
			},
		},
		{
			// Shared subnet with mixed mode (DHCPServer + static pool ranges).
			// Verifies that BuildSubnetCR correctly propagates StaticIpAllocation.Enabled
			// and StaticIpAllocation.PoolRanges from the pre-created NSX subnet into the
			// Subnet CR created under the namespace, and that the AnnotationAssociatedResource
			// annotation is set.
			name:           "Build Subnet CR for shared subnet with mixed mode (DHCPServer + poolRanges)",
			ns:             "target-ns",
			subnetName:     "mixed-shared-subnet",
			vpcFullID:      "proj-1:vpc-1",
			associatedName: "proj-1:vpc-1:mixed-shared-subnet",
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Private"),
				Ipv4SubnetSize: common.Int64(27),
				IpAddresses:    []string{"172.26.0.0/27"},
				SubnetDhcpConfig: &model.SubnetDhcpConfig{
					Mode: common.String("DHCP_SERVER"),
				},
				AdvancedConfig: &model.SubnetAdvancedConfig{
					StaticIpAllocation: &model.StaticIpAllocation{
						Enabled:    common.Bool(true),
						PoolRanges: []string{"172.26.0.10-172.26.0.12"},
					},
				},
			},
			expectedSubnet: &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "mixed-shared-subnet",
					Namespace: "target-ns",
					Annotations: map[string]string{
						common.AnnotationAssociatedResource: "proj-1:vpc-1:mixed-shared-subnet",
					},
				},
				Spec: v1alpha1.SubnetSpec{
					VPCName:        "proj-1:vpc-1",
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePrivate),
					IPv4SubnetSize: 27,
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPAddresses:    []string{"172.26.0.0/27"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeServer),
					},
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{
							Enabled:    common.Bool(true),
							PoolRanges: []string{"172.26.0.10-172.26.0.12"},
						},
					},
				},
			},
		},
		{
			name:           "Build Subnet CR with Description",
			ns:             "test-ns",
			subnetName:     "test-subnet-desc",
			vpcFullID:      "proj-1:vpc-1",
			associatedName: "proj-1:vpc-1:test-subnet-desc",
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Private"),
				Ipv4SubnetSize: common.Int64(24),
				Description:    common.String("Subnet description text"),
			},
			expectedSubnet: &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-subnet-desc",
					Namespace: "test-ns",
					Annotations: map[string]string{
						common.AnnotationAssociatedResource: "proj-1:vpc-1:test-subnet-desc",
					},
				},
				Spec: v1alpha1.SubnetSpec{
					VPCName:        "proj-1:vpc-1",
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePrivate),
					IPv4SubnetSize: 24,
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					Description:    "Subnet description text",
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{
							Enabled: common.Bool(false),
						},
					},
				},
			},
		},
		{
			name:           "Build Subnet CR with nil NSX Subnet",
			ns:             "test-ns",
			subnetName:     "test-subnet",
			vpcFullID:      "proj-1:vpc-1",
			associatedName: "proj-1:vpc-1:subnet-1",
			nsxSubnet:      nil,
			expectedSubnet: &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-subnet",
					Namespace: "test-ns",
					Annotations: map[string]string{
						common.AnnotationAssociatedResource: "proj-1:vpc-1:subnet-1",
					},
				},
				Spec: v1alpha1.SubnetSpec{
					VPCName: "proj-1:vpc-1",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{}
			subnetCR := service.BuildSubnetCR(tt.ns, tt.subnetName, tt.vpcFullID, tt.associatedName, tt.nsxSubnet)
			assert.Equal(t, tt.expectedSubnet, subnetCR)
		})
	}
}

func TestMapNSXSubnetToSubnetCR(t *testing.T) {
	// Test cases
	tests := []struct {
		name           string
		subnetCR       *v1alpha1.Subnet
		nsxSubnet      *model.VpcSubnet
		expectedSubnet *v1alpha1.Subnet
	}{
		{
			name: "Map NSX Subnet with Public AccessMode",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Public"),
				Ipv4SubnetSize: common.Int64(24),
				IpAddresses:    []string{"192.168.1.0/24"},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPv4SubnetSize: 24,
					IPAddresses:    []string{"192.168.1.0/24"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with StaticIpAllocation enabled",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{},
					},
				},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Public"),
				Ipv4SubnetSize: common.Int64(24),
				IpAddresses:    []string{"192.168.1.0/24"},
				AdvancedConfig: &model.SubnetAdvancedConfig{
					StaticIpAllocation: &model.StaticIpAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPv4SubnetSize: 24,
					IPAddresses:    []string{"192.168.1.0/24"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{
							Enabled: common.Bool(true),
						},
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with StaticIpAllocation enabled + PoolRanges",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{},
					},
				},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Public"),
				Ipv4SubnetSize: common.Int64(24),
				IpAddresses:    []string{"192.168.1.0/24"},
				AdvancedConfig: &model.SubnetAdvancedConfig{
					StaticIpAllocation: &model.StaticIpAllocation{
						Enabled:    common.Bool(true),
						PoolRanges: []string{"192.168.1.10-192.168.1.20", "192.168.1.30"},
					},
				},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPv4SubnetSize: 24,
					IPAddresses:    []string{"192.168.1.0/24"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{
							Enabled:    common.Bool(true),
							PoolRanges: []string{"192.168.1.10-192.168.1.20", "192.168.1.30"},
						},
					},
				},
			},
		},
		{
			// Regression test: when NSX clears PoolRanges (returns nil/empty), a CR
			// that previously had pool ranges must be updated to empty, not left stale.
			name: "Map NSX Subnet with StaticIpAllocation enabled + PoolRanges cleared by NSX",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{
							Enabled:    common.Bool(true),
							PoolRanges: []string{"192.168.1.10-192.168.1.20"},
						},
					},
				},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Public"),
				Ipv4SubnetSize: common.Int64(24),
				IpAddresses:    []string{"192.168.1.0/24"},
				AdvancedConfig: &model.SubnetAdvancedConfig{
					StaticIpAllocation: &model.StaticIpAllocation{
						Enabled:    common.Bool(true),
						PoolRanges: []string{},
					},
				},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPv4SubnetSize: 24,
					IPAddresses:    []string{"192.168.1.0/24"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{
							Enabled:    common.Bool(true),
							PoolRanges: nil,
						},
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with Private_TGW AccessMode",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Private_TGW"),
				Ipv4SubnetSize: common.Int64(24),
				IpAddresses:    []string{"192.168.1.0/24"},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModeProject),
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPv4SubnetSize: 24,
					IPAddresses:    []string{"192.168.1.0/24"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with L2_Only AccessMode",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("L2_Only"),
				VlanConnection: common.String("/infra/distributed-vlan-connections/vlan-subnet-connection-l2"),
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:    v1alpha1.AccessMode(v1alpha1.AccessModeL2Only),
					IPAddressType: v1alpha1.IPAddressTypeIPv4,
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
					VLANConnectionName: "vlan-subnet-connection-l2",
				},
			},
		},
		{
			name: "Map NSX Subnet with nil AccessMode",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				Ipv4SubnetSize: common.Int64(24),
				IpAddresses:    []string{"192.168.1.0/24"},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:     v1alpha1.AccessMode(""),
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPv4SubnetSize: 24,
					IPAddresses:    []string{"192.168.1.0/24"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with nil IPv4SubnetSize",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:  common.String("Public"),
				IpAddresses: []string{"192.168.1.0/24"},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPv4SubnetSize: 0,
					IPAddresses:    []string{"192.168.1.0/24"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with ReservedIpRanges",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:  common.String("Public"),
				IpAddresses: []string{"192.168.1.0/24"},
				SubnetDhcpConfig: &model.SubnetDhcpConfig{
					Mode: common.String("DHCP_SERVER"),
					DhcpServerAdditionalConfig: &model.DhcpServerAdditionalConfig{
						ReservedIpRanges: []string{"192.168.1.4-192.168.1.10"},
					},
				},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPv4SubnetSize: 0,
					IPAddresses:    []string{"192.168.1.0/24"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeServer),
						DHCPServerAdditionalConfig: v1alpha1.DHCPServerAdditionalConfig{
							ReservedIPRanges: []string{"192.168.1.4-192.168.1.10"},
						},
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with vlanextention disabled",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					VLANConnectionName: "vlan-connection-name",
					IPv4SubnetSize:     64,
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation:  v1alpha1.StaticIPAllocation{},
						GatewayAddresses:    []string{"10.0.0.1/24"},
						DHCPServerAddresses: []string{"10.0.0.2/24"},
					},
				},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:  common.String("Public"),
				IpAddresses: []string{"10.0.1.3/24"},
				AdvancedConfig: &model.SubnetAdvancedConfig{
					GatewayAddresses: []string{"10.0.1.1/24"},
				},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:    v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType: v1alpha1.IPAddressTypeIPv4,
					IPAddresses:   []string{"10.0.1.3/24"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
					AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
						StaticIPAllocation: v1alpha1.StaticIPAllocation{
							Enabled: common.Bool(false),
						},
						GatewayAddresses: []string{"10.0.1.1/24"},
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with IPv6PrefixLength",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:       common.String("Public"),
				Ipv6PrefixLength: common.Int64(80),
				IpAddresses:      []string{"fd00:1234:5678:9abc::/80"},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:       v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:    v1alpha1.IPAddressTypeIPv4,
					IPv6PrefixLength: 80,
					IPAddresses:      []string{"fd00:1234:5678:9abc::/80"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with IPAddressType IPv4",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Public"),
				IpAddressType:  common.String("IPV4"),
				Ipv4SubnetSize: common.Int64(24),
				IpAddresses:    []string{"192.168.1.0/24"},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPv4SubnetSize: 24,
					IPAddresses:    []string{"192.168.1.0/24"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with IPAddressType IPv4IPv6",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:       common.String("Public"),
				IpAddressType:    common.String("IPV4_IPV6"),
				Ipv4SubnetSize:   common.Int64(25),
				Ipv6PrefixLength: common.Int64(64),
				IpAddresses:      []string{"192.168.1.0/25", "fd00:1234:5678:9abc::/64"},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:       v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:    v1alpha1.IPAddressTypeIPv4IPv6,
					IPv4SubnetSize:   25,
					IPv6PrefixLength: 64,
					IPAddresses:      []string{"192.168.1.0/25", "fd00:1234:5678:9abc::/64"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
					SubnetDHCPv6Config: v1alpha1.SubnetDHCPv6Config{
						Mode: v1alpha1.DHCPv6ConfigMode(v1alpha1.DHCPv6ConfigModeDeactivated),
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with DHCPv6 DHCP_SERVER mode",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:       common.String("Public"),
				IpAddressType:    common.String("IPV6"),
				Ipv6PrefixLength: common.Int64(64),
				SubnetDhcpv6Config: &model.SubnetDhcpv6Config{
					Mode: common.String("DHCP_SERVER"),
					Dhcpv6ServerAdditionalConfig: &model.DhcpV6ServerAdditionalConfig{
						ReservedIpRanges: []string{"fd00:1234:5678:9abc::1-fd00:1234:5678:9abc::10"},
					},
				},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:       v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:    v1alpha1.IPAddressTypeIPv6,
					IPv6PrefixLength: 64,
					SubnetDHCPv6Config: v1alpha1.SubnetDHCPv6Config{
						Mode: v1alpha1.DHCPv6ConfigMode(v1alpha1.DHCPv6ConfigModeServer),
						DHCPv6ServerAdditionalConfig: v1alpha1.DHCPv6ServerAdditionalConfig{
							ReservedIPRanges: []string{"fd00:1234:5678:9abc::1-fd00:1234:5678:9abc::10"},
						},
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with DHCPv6 DHCP_SERVER_STATELESS mode",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:       common.String("Public"),
				IpAddressType:    common.String("IPV6"),
				Ipv6PrefixLength: common.Int64(64),
				SubnetDhcpv6Config: &model.SubnetDhcpv6Config{
					Mode: common.String("DHCP_SERVER_STATELESS"),
				},
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:       v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:    v1alpha1.IPAddressTypeIPv6,
					IPv6PrefixLength: 64,
					SubnetDHCPv6Config: v1alpha1.SubnetDHCPv6Config{
						Mode: v1alpha1.DHCPv6ConfigMode(v1alpha1.DHCPv6ConfigModeServerStateless),
					},
				},
			},
		},
		{
			name: "Map NSX Subnet with Description",
			subnetCR: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{},
			},
			nsxSubnet: &model.VpcSubnet{
				AccessMode:     common.String("Public"),
				Ipv4SubnetSize: common.Int64(24),
				IpAddresses:    []string{"192.168.1.0/24"},
				Description:    common.String("test subnet description"),
			},
			expectedSubnet: &v1alpha1.Subnet{
				Spec: v1alpha1.SubnetSpec{
					AccessMode:     v1alpha1.AccessMode(v1alpha1.AccessModePublic),
					IPAddressType:  v1alpha1.IPAddressTypeIPv4,
					IPv4SubnetSize: 24,
					IPAddresses:    []string{"192.168.1.0/24"},
					Description:    "test subnet description",
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a copy of the subnetCR for each test
			subnetCR := tt.subnetCR.DeepCopy()

			// Call the function being tested
			service := &SubnetService{}
			service.MapNSXSubnetToSubnetCR(subnetCR, tt.nsxSubnet)

			// Check the result
			assert.Equal(t, tt.expectedSubnet.Spec.AccessMode, subnetCR.Spec.AccessMode)
			assert.Equal(t, tt.expectedSubnet.Spec.IPv4SubnetSize, subnetCR.Spec.IPv4SubnetSize)
			assert.Equal(t, tt.expectedSubnet.Spec.IPv6PrefixLength, subnetCR.Spec.IPv6PrefixLength)
			assert.Equal(t, tt.expectedSubnet.Spec.IPAddressType, subnetCR.Spec.IPAddressType)
			assert.Equal(t, tt.expectedSubnet.Spec.IPAddresses, subnetCR.Spec.IPAddresses)
			assert.Equal(t, tt.expectedSubnet.Spec.Description, subnetCR.Spec.Description)
			assert.Equal(t, tt.expectedSubnet.Spec.SubnetDHCPConfig.Mode, subnetCR.Spec.SubnetDHCPConfig.Mode)
			assert.Equal(t, tt.expectedSubnet.Spec.SubnetDHCPv6Config.Mode, subnetCR.Spec.SubnetDHCPv6Config.Mode)
			assert.Equal(t, tt.expectedSubnet.Spec.SubnetDHCPv6Config.DHCPv6ServerAdditionalConfig.ReservedIPRanges,
				subnetCR.Spec.SubnetDHCPv6Config.DHCPv6ServerAdditionalConfig.ReservedIPRanges)

			// Check StaticIPAllocation if expected
			if tt.expectedSubnet.Spec.AdvancedConfig.StaticIPAllocation.Enabled != nil {
				assert.NotNil(t, subnetCR.Spec.AdvancedConfig.StaticIPAllocation.Enabled)
				assert.Equal(t, *tt.expectedSubnet.Spec.AdvancedConfig.StaticIPAllocation.Enabled, *subnetCR.Spec.AdvancedConfig.StaticIPAllocation.Enabled)
				// Check ReservedIPRanges if specified
				if len(subnetCR.Spec.SubnetDHCPConfig.DHCPServerAdditionalConfig.ReservedIPRanges) > 0 {
					assert.Equal(t, tt.expectedSubnet.Spec.SubnetDHCPConfig.DHCPServerAdditionalConfig.ReservedIPRanges, subnetCR.Spec.SubnetDHCPConfig.DHCPServerAdditionalConfig.ReservedIPRanges)
				}
			}
		})
	}
}

func TestMapNSXSubnetToSubnetCRClearsReservedIPRanges(t *testing.T) {
	service := &SubnetService{}
	subnetCR := &v1alpha1.Subnet{}
	service.MapNSXSubnetToSubnetCR(subnetCR, &model.VpcSubnet{
		IpAddressType: common.String("IPV4_IPV6"),
		SubnetDhcpConfig: &model.SubnetDhcpConfig{
			Mode: common.String("DHCP_SERVER"),
			DhcpServerAdditionalConfig: &model.DhcpServerAdditionalConfig{
				ReservedIpRanges: []string{"40.200.96.141-40.200.96.150"},
			},
		},
		SubnetDhcpv6Config: &model.SubnetDhcpv6Config{
			Mode: common.String("DHCP_SERVER"),
			Dhcpv6ServerAdditionalConfig: &model.DhcpV6ServerAdditionalConfig{
				ReservedIpRanges: []string{"2001:db8::10-2001:db8::20"},
			},
		},
	})
	require.NotEmpty(t, subnetCR.Spec.SubnetDHCPConfig.DHCPServerAdditionalConfig.ReservedIPRanges)
	require.NotEmpty(t, subnetCR.Spec.SubnetDHCPv6Config.DHCPv6ServerAdditionalConfig.ReservedIPRanges)

	tests := []struct {
		name         string
		dhcpConfig   *model.SubnetDhcpConfig
		dhcpv6Config *model.SubnetDhcpv6Config
		wantMode     string
		wantModeV6   v1alpha1.DHCPv6ConfigMode
	}{
		{
			name:         "deactivate DHCP",
			dhcpConfig:   &model.SubnetDhcpConfig{Mode: common.String("DHCP_DEACTIVATED")},
			dhcpv6Config: &model.SubnetDhcpv6Config{Mode: common.String("DHCP_DEACTIVATED")},
			wantMode:     v1alpha1.DHCPConfigModeDeactivated,
			wantModeV6:   v1alpha1.DHCPv6ConfigModeDeactivated,
		},
		{
			name: "remove ranges while DHCP server stays enabled",
			dhcpConfig: &model.SubnetDhcpConfig{
				Mode:                       common.String("DHCP_SERVER"),
				DhcpServerAdditionalConfig: &model.DhcpServerAdditionalConfig{},
			},
			dhcpv6Config: &model.SubnetDhcpv6Config{Mode: common.String("DHCP_SERVER")},
			wantMode:     v1alpha1.DHCPConfigModeServer,
			wantModeV6:   v1alpha1.DHCPv6ConfigModeServer,
		},
		{
			name:         "switch to relay and stateless DHCPv6",
			dhcpConfig:   &model.SubnetDhcpConfig{Mode: common.String("DHCP_RELAY")},
			dhcpv6Config: &model.SubnetDhcpv6Config{Mode: common.String("DHCP_SERVER_STATELESS")},
			wantMode:     v1alpha1.DHCPConfigModeRelay,
			wantModeV6:   v1alpha1.DHCPv6ConfigModeServerStateless,
		},
		{
			name:       "NSX omits DHCP configuration",
			wantMode:   v1alpha1.DHCPConfigModeDeactivated,
			wantModeV6: v1alpha1.DHCPv6ConfigModeDeactivated,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			updated := subnetCR.DeepCopy()
			service.MapNSXSubnetToSubnetCR(updated, &model.VpcSubnet{
				IpAddressType:      common.String("IPV4_IPV6"),
				SubnetDhcpConfig:   tt.dhcpConfig,
				SubnetDhcpv6Config: tt.dhcpv6Config,
			})
			assert.Equal(t, v1alpha1.SubnetDHCPConfig{Mode: v1alpha1.DHCPConfigMode(tt.wantMode)}, updated.Spec.SubnetDHCPConfig)
			assert.Equal(t, v1alpha1.SubnetDHCPv6Config{Mode: tt.wantModeV6}, updated.Spec.SubnetDHCPv6Config)
		})
	}
}

func TestMapNSXSubnetStatusToSubnetCRStatus(t *testing.T) {
	// Test cases
	tests := []struct {
		name           string
		subnetCR       *v1alpha1.Subnet
		statusList     []model.VpcSubnetStatus
		expectedStatus v1alpha1.SubnetStatus
	}{
		{
			name: "Map NSX Subnet Status to Subnet CR Status",
			subnetCR: &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						common.AnnotationAssociatedResource: "project1:vpc1:subnet1",
					},
				},
				Status: v1alpha1.SubnetStatus{
					NetworkAddresses:    []string{"old-network"},
					GatewayAddresses:    []string{"old-gateway"},
					DHCPServerAddresses: []string{"old-dhcp"},
				},
			},
			statusList: []model.VpcSubnetStatus{
				{
					NetworkAddress:    common.String("10.0.0.0/24"),
					GatewayAddress:    common.String("10.0.0.1"),
					DhcpServerAddress: common.String("10.0.0.2"),
				},
				{
					NetworkAddress:    common.String("192.168.1.0/24"),
					GatewayAddress:    common.String("192.168.1.1"),
					DhcpServerAddress: common.String("192.168.1.2"),
				},
			},
			expectedStatus: v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24", "192.168.1.0/24"},
				GatewayAddresses:    []string{"10.0.0.1", "192.168.1.1"},
				DHCPServerAddresses: []string{"10.0.0.2", "192.168.1.2"},
				Shared:              true,
			},
		},
		{
			name: "Map NSX Subnet Status without Associated Resource",
			subnetCR: &v1alpha1.Subnet{
				Status: v1alpha1.SubnetStatus{
					NetworkAddresses:    []string{"old-network"},
					GatewayAddresses:    []string{"old-gateway"},
					DHCPServerAddresses: []string{"old-dhcp"},
				},
			},
			statusList: []model.VpcSubnetStatus{
				{
					NetworkAddress:    common.String("10.0.0.0/24"),
					GatewayAddress:    common.String("10.0.0.1"),
					DhcpServerAddress: common.String("10.0.0.2"),
				},
			},
			expectedStatus: v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
				Shared:              false,
			},
		},
		{
			name: "Map NSX Subnet Status with nil DHCP Server Address",
			subnetCR: &v1alpha1.Subnet{
				Status: v1alpha1.SubnetStatus{
					NetworkAddresses:    []string{"old-network"},
					GatewayAddresses:    []string{"old-gateway"},
					DHCPServerAddresses: []string{"old-dhcp"},
				},
			},
			statusList: []model.VpcSubnetStatus{
				{
					NetworkAddress: common.String("10.0.0.0/24"),
					GatewayAddress: common.String("10.0.0.1"),
					// DhcpServerAddress is nil
				},
			},
			expectedStatus: v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{},
				Shared:              false,
			},
		},
		{
			name: "Map NSX Subnet Status with VLAN Extension",
			subnetCR: &v1alpha1.Subnet{
				Status: v1alpha1.SubnetStatus{
					NetworkAddresses:    []string{"old-network"},
					GatewayAddresses:    []string{"old-gateway"},
					DHCPServerAddresses: []string{"old-dhcp"},
				},
			},
			statusList: []model.VpcSubnetStatus{
				{
					NetworkAddress: common.String("10.0.0.0/24"),
					GatewayAddress: common.String("10.0.0.1"),
					VlanExtension: &model.VpcSubnetVlanExtensionStatus{
						VlanId:                     common.Int64(100),
						VpcGatewayConnectionEnable: common.Bool(true),
					},
				},
			},
			expectedStatus: v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{},
				VLANExtension: v1alpha1.VLANExtension{
					VLANID:                     100,
					VPCGatewayConnectionEnable: true,
				},
				Shared: false,
			},
		},
		{
			name: "Map NSX Subnet Status with nil VLAN Extension",
			subnetCR: &v1alpha1.Subnet{
				Status: v1alpha1.SubnetStatus{
					NetworkAddresses:    []string{"old-network"},
					GatewayAddresses:    []string{"old-gateway"},
					DHCPServerAddresses: []string{"old-dhcp"},
					VLANExtension: v1alpha1.VLANExtension{
						VLANID:                     1234,
						VPCGatewayConnectionEnable: true,
					},
					Shared: true,
				},
			},
			statusList: []model.VpcSubnetStatus{
				{
					NetworkAddress: common.String("10.0.0.0/24"),
					GatewayAddress: common.String("10.0.0.1"),
				},
			},
			expectedStatus: v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{},
				Shared:              true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a copy of the subnetCR for each test
			subnetCR := tt.subnetCR.DeepCopy()

			// Call the function being tested
			service := &SubnetService{}
			service.MapNSXSubnetStatusToSubnetCRStatus(subnetCR, tt.statusList)

			// Check the result
			assert.Equal(t, tt.expectedStatus.NetworkAddresses, subnetCR.Status.NetworkAddresses)
			assert.Equal(t, tt.expectedStatus.GatewayAddresses, subnetCR.Status.GatewayAddresses)
			assert.Equal(t, tt.expectedStatus.DHCPServerAddresses, subnetCR.Status.DHCPServerAddresses)
			assert.Equal(t, tt.expectedStatus.Shared, subnetCR.Status.Shared)

			// Only check VLANExtension fields if they are expected to be set
			if tt.name == "Map NSX Subnet Status with VLAN Extension" {
				assert.Equal(t, tt.expectedStatus.VLANExtension.VLANID, subnetCR.Status.VLANExtension.VLANID)
				assert.Equal(t, tt.expectedStatus.VLANExtension.VPCGatewayConnectionEnable, subnetCR.Status.VLANExtension.VPCGatewayConnectionEnable)
			}
		})
	}
}

func TestGetNSXSubnetFromCacheOrAPI(t *testing.T) {
	tests := []struct {
		name               string
		associatedResource string
		cacheData          map[string]struct {
			Subnet     *model.VpcSubnet
			StatusList []model.VpcSubnetStatus
		}
		mockGetNSXSubnetByAssociatedResource func(associatedResource string) (*model.VpcSubnet, error)
		expectedSubnet                       *model.VpcSubnet
		expectedError                        string
	}{
		{
			name:               "Get subnet from cache",
			associatedResource: "project1:vpc1:subnet1",
			cacheData: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet1": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-1"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
					},
					StatusList: []model.VpcSubnetStatus{},
				},
			},
			expectedSubnet: &model.VpcSubnet{
				Id:   common.String("subnet-id-1"),
				Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
			},
		},
		{
			name:               "Get subnet from API when not in cache",
			associatedResource: "project1:vpc1:subnet2",
			cacheData: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{},
			mockGetNSXSubnetByAssociatedResource: func(associatedResource string) (*model.VpcSubnet, error) {
				return &model.VpcSubnet{
					Id:   common.String("subnet-id-2"),
					Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet2"),
				}, nil
			},
			expectedSubnet: &model.VpcSubnet{
				Id:   common.String("subnet-id-2"),
				Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet2"),
			},
		},
		{
			name:               "Error getting subnet from API",
			associatedResource: "project1:vpc1:subnet3",
			cacheData: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{},
			mockGetNSXSubnetByAssociatedResource: func(associatedResource string) (*model.VpcSubnet, error) {
				return nil, fmt.Errorf("API error")
			},
			expectedError: "API error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{
				SharedSubnetData: SharedSubnetData{NSXSubnetCache: tt.cacheData}}

			// Mock GetNSXSubnetByAssociatedResource if needed
			var patches *gomonkey.Patches
			if tt.mockGetNSXSubnetByAssociatedResource != nil {
				patches = gomonkey.ApplyMethod(reflect.TypeOf(service), "GetNSXSubnetByAssociatedResource",
					func(_ *SubnetService, associatedResource string) (*model.VpcSubnet, error) {
						return tt.mockGetNSXSubnetByAssociatedResource(associatedResource)
					})
				defer patches.Reset()
			}

			// Call the function being tested
			subnet, err := service.GetNSXSubnetFromCacheOrAPI(tt.associatedResource, false)

			// Check the result
			if tt.expectedError != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedSubnet, subnet)
			}
		})
	}
}

func TestGetSubnetStatus(t *testing.T) {
	tests := []struct {
		name           string
		nsxSubnet      *model.VpcSubnet
		prepareFunc    func() *gomonkey.Patches
		expectedResult *model.VpcSubnetStatus
		expectedErr    string
	}{
		{
			name: "normal Subnet success",
			nsxSubnet: &model.VpcSubnet{
				Path: common.String("/orgs/default/projects/default/vpcs/ns-1/subnets/subnet-1"),
				Id:   common.String("subnet-1"),
			},
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeSubnetStatusClient{}), "List",
					func(_ *fakeSubnetStatusClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string) (model.VpcSubnetStatusListResult, error) {
						return model.VpcSubnetStatusListResult{
							Results: []model.VpcSubnetStatus{
								{
									NetworkAddress:    common.String("10.0.0.0/28"),
									GatewayAddress:    common.String("10.0.0.1/28"),
									DhcpServerAddress: common.String("10.0.0.2/28"),
								},
							},
						}, nil
					})
				return patches
			},
			expectedResult: &model.VpcSubnetStatus{
				NetworkAddress:    common.String("10.0.0.0/28"),
				GatewayAddress:    common.String("10.0.0.1/28"),
				DhcpServerAddress: common.String("10.0.0.2/28"),
			},
		},
		{
			name: "l2only Subnet",
			nsxSubnet: &model.VpcSubnet{
				Path:       common.String("/orgs/default/projects/default/vpcs/ns-1/subnets/subnet-1"),
				Id:         common.String("subnet-1"),
				AccessMode: common.String("L2_Only"),
			},
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeSubnetStatusClient{}), "List",
					func(_ *fakeSubnetStatusClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string) (model.VpcSubnetStatusListResult, error) {
						return model.VpcSubnetStatusListResult{
							Results: []model.VpcSubnetStatus{{
								VlanExtension: &model.VpcSubnetVlanExtensionStatus{
									VlanId: common.Int64(1200),
								},
							}},
						}, nil
					})
				return patches
			},
			expectedResult: &model.VpcSubnetStatus{
				VlanExtension: &model.VpcSubnetVlanExtensionStatus{
					VlanId: common.Int64(1200),
				},
			},
		},
		{
			name: "unready Subnet",
			nsxSubnet: &model.VpcSubnet{
				Path: common.String("/orgs/default/projects/default/vpcs/ns-1/subnets/subnet-1"),
				Id:   common.String("subnet-1"),
			},
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeSubnetStatusClient{}), "List",
					func(_ *fakeSubnetStatusClient, orgIdParam string, projectIdParam string, vpcIdParam string, subnetIdParam string) (model.VpcSubnetStatusListResult, error) {
						return model.VpcSubnetStatusListResult{
							Results: []model.VpcSubnetStatus{{}},
						}, nil
					})
				return patches
			},
			expectedErr: "invalid status result",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{
				Service: common.Service{
					NSXClient: &nsx.Client{
						SubnetsClient:      &fakeSubnetsClient{},
						SubnetStatusClient: &fakeSubnetStatusClient{},
					},
				},
			}
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc()
				defer patches.Reset()
			}
			result, err := service.GetSubnetStatus(tt.nsxSubnet)
			if tt.expectedErr != "" {
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, *tt.expectedResult, result[0])
			}
		})
	}
}

func TestGetSubnetStatusFromCacheOrAPI(t *testing.T) {
	tests := []struct {
		name               string
		nsxSubnet          *model.VpcSubnet
		associatedResource string
		cacheData          map[string]struct {
			Subnet     *model.VpcSubnet
			StatusList []model.VpcSubnetStatus
		}
		mockGetSubnetStatus func(nsxSubnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error)
		expectedStatusList  []model.VpcSubnetStatus
		expectedError       string
	}{
		{
			name: "Get status from cache",
			nsxSubnet: &model.VpcSubnet{
				Id:   common.String("subnet-id-1"),
				Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
			},
			associatedResource: "project1:vpc1:subnet1",
			cacheData: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet1": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-1"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
					},
					StatusList: []model.VpcSubnetStatus{
						{
							NetworkAddress:    common.String("10.0.0.0/24"),
							GatewayAddress:    common.String("10.0.0.1"),
							DhcpServerAddress: common.String("10.0.0.2"),
						},
					},
				},
			},
			expectedStatusList: []model.VpcSubnetStatus{
				{
					NetworkAddress:    common.String("10.0.0.0/24"),
					GatewayAddress:    common.String("10.0.0.1"),
					DhcpServerAddress: common.String("10.0.0.2"),
				},
			},
		},
		{
			name: "Get status from API when not in cache",
			nsxSubnet: &model.VpcSubnet{
				Id:   common.String("subnet-id-2"),
				Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet2"),
			},
			associatedResource: "project1:vpc1:subnet2",
			cacheData: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{},
			mockGetSubnetStatus: func(nsxSubnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
				return []model.VpcSubnetStatus{
					{
						NetworkAddress:    common.String("192.168.1.0/24"),
						GatewayAddress:    common.String("192.168.1.1"),
						DhcpServerAddress: common.String("192.168.1.2"),
					},
				}, nil
			},
			expectedStatusList: []model.VpcSubnetStatus{
				{
					NetworkAddress:    common.String("192.168.1.0/24"),
					GatewayAddress:    common.String("192.168.1.1"),
					DhcpServerAddress: common.String("192.168.1.2"),
				},
			},
		},
		{
			name: "Error getting status from API",
			nsxSubnet: &model.VpcSubnet{
				Id:   common.String("subnet-id-3"),
				Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet3"),
			},
			associatedResource: "project1:vpc1:subnet3",
			cacheData: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{},
			mockGetSubnetStatus: func(nsxSubnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
				return nil, fmt.Errorf("API error")
			},
			expectedError: "API error",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{
				SharedSubnetData: SharedSubnetData{NSXSubnetCache: tt.cacheData}}

			// Mock GetSubnetStatus if needed
			var patches *gomonkey.Patches
			if tt.mockGetSubnetStatus != nil {
				patches = gomonkey.ApplyMethod(reflect.TypeOf(service), "GetSubnetStatus",
					func(_ *SubnetService, nsxSubnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
						return tt.mockGetSubnetStatus(nsxSubnet)
					})
				defer patches.Reset()
			}

			// Call the function being tested
			statusList, err := service.GetSubnetStatusFromCacheOrAPI(tt.nsxSubnet, tt.associatedResource)

			// Check the result
			if tt.expectedError != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedError)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedStatusList, statusList)
			}
		})
	}
}

func TestUpdateNSXSubnetCache(t *testing.T) {
	tests := []struct {
		name               string
		associatedResource string
		nsxSubnet          *model.VpcSubnet
		statusList         []model.VpcSubnetStatus
		initialCache       map[string]struct {
			Subnet     *model.VpcSubnet
			StatusList []model.VpcSubnetStatus
		}
		expectedCache map[string]struct {
			Subnet     *model.VpcSubnet
			StatusList []model.VpcSubnetStatus
		}
	}{
		{
			name:               "Add new entry to empty cache",
			associatedResource: "project1:vpc1:subnet1",
			nsxSubnet: &model.VpcSubnet{
				Id:   common.String("subnet-id-1"),
				Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
			},
			statusList: []model.VpcSubnetStatus{
				{
					NetworkAddress:    common.String("10.0.0.0/24"),
					GatewayAddress:    common.String("10.0.0.1"),
					DhcpServerAddress: common.String("10.0.0.2"),
				},
			},
			initialCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{},
			expectedCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet1": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-1"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
					},
					StatusList: []model.VpcSubnetStatus{
						{
							NetworkAddress:    common.String("10.0.0.0/24"),
							GatewayAddress:    common.String("10.0.0.1"),
							DhcpServerAddress: common.String("10.0.0.2"),
						},
					},
				},
			},
		},
		{
			name:               "Update existing entry in cache",
			associatedResource: "project1:vpc1:subnet1",
			nsxSubnet: &model.VpcSubnet{
				Id:   common.String("subnet-id-1-updated"),
				Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1-updated"),
			},
			statusList: []model.VpcSubnetStatus{
				{
					NetworkAddress:    common.String("192.168.1.0/24"),
					GatewayAddress:    common.String("192.168.1.1"),
					DhcpServerAddress: common.String("192.168.1.2"),
				},
			},
			initialCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet1": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-1"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
					},
					StatusList: []model.VpcSubnetStatus{
						{
							NetworkAddress:    common.String("10.0.0.0/24"),
							GatewayAddress:    common.String("10.0.0.1"),
							DhcpServerAddress: common.String("10.0.0.2"),
						},
					},
				},
			},
			expectedCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet1": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-1-updated"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1-updated"),
					},
					StatusList: []model.VpcSubnetStatus{
						{
							NetworkAddress:    common.String("192.168.1.0/24"),
							GatewayAddress:    common.String("192.168.1.1"),
							DhcpServerAddress: common.String("192.168.1.2"),
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{
				SharedSubnetData: SharedSubnetData{NSXSubnetCache: tt.initialCache}}

			// Call the function being tested
			service.UpdateNSXSubnetCache(tt.associatedResource, tt.nsxSubnet, tt.statusList)

			// Check the result
			assert.Equal(t, tt.expectedCache, service.NSXSubnetCache)
		})
	}
}

func TestRemoveSubnetFromCache(t *testing.T) {
	tests := []struct {
		name               string
		associatedResource string
		reason             string
		initialCache       map[string]struct {
			Subnet     *model.VpcSubnet
			StatusList []model.VpcSubnetStatus
		}
		expectedCache map[string]struct {
			Subnet     *model.VpcSubnet
			StatusList []model.VpcSubnetStatus
		}
	}{
		{
			name:               "Remove existing subnet from cache",
			associatedResource: "project1:vpc1:subnet1",
			reason:             "deleted",
			initialCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet1": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-1"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
					},
					StatusList: []model.VpcSubnetStatus{
						{
							NetworkAddress:    common.String("10.0.0.0/24"),
							GatewayAddress:    common.String("10.0.0.1"),
							DhcpServerAddress: common.String("10.0.0.2"),
						},
					},
				},
			},
			expectedCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{},
		},
		{
			name:               "Remove one of multiple subnets from cache",
			associatedResource: "project1:vpc1:subnet1",
			reason:             "deleted",
			initialCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet1": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-1"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
					},
					StatusList: []model.VpcSubnetStatus{},
				},
				"project1:vpc1:subnet2": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-2"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet2"),
					},
					StatusList: []model.VpcSubnetStatus{},
				},
			},
			expectedCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet2": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-2"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet2"),
					},
					StatusList: []model.VpcSubnetStatus{},
				},
			},
		},
		{
			name:               "Remove non-existing subnet from cache (no change)",
			associatedResource: "project1:vpc1:subnet3",
			reason:             "deleted",
			initialCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet1": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-1"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
					},
					StatusList: []model.VpcSubnetStatus{},
				},
				"project1:vpc1:subnet2": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-2"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet2"),
					},
					StatusList: []model.VpcSubnetStatus{},
				},
			},
			expectedCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet1": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-1"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
					},
					StatusList: []model.VpcSubnetStatus{},
				},
				"project1:vpc1:subnet2": {
					Subnet: &model.VpcSubnet{
						Id:   common.String("subnet-id-2"),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet2"),
					},
					StatusList: []model.VpcSubnetStatus{},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{
				SharedSubnetData: SharedSubnetData{NSXSubnetCache: tt.initialCache}}

			service.RemoveSubnetFromCache(tt.associatedResource, tt.reason)

			assert.Equal(t, tt.expectedCache, service.NSXSubnetCache)
		})
	}
}

func TestGetSharedSubnetResourceMapSnapshot(t *testing.T) {
	empty := (&SubnetService{}).GetSharedSubnetResourceMapSnapshot()
	assert.NotNil(t, empty)
	assert.Empty(t, empty)

	const associatedResource = "project1:vpc1:subnet1"
	original := types.NamespacedName{Namespace: "test-ns", Name: "subnet-original"}
	snapshotOnly := types.NamespacedName{Namespace: "test-ns", Name: "subnet-snapshot"}
	newShare := types.NamespacedName{Namespace: "test-ns", Name: "subnet-new"}
	service := &SubnetService{
		SharedSubnetData: SharedSubnetData{
			SharedSubnetResourceMap: map[string]sets.Set[types.NamespacedName]{
				associatedResource: sets.New(original),
			},
		},
	}

	snapshot := service.GetSharedSubnetResourceMapSnapshot()
	snapshot[associatedResource].Delete(original)
	snapshot[associatedResource].Insert(snapshotOnly)
	snapshot["snapshot-only-resource"] = sets.New(snapshotOnly)
	assert.Equal(t, map[string]sets.Set[types.NamespacedName]{associatedResource: sets.New(original)}, service.GetSharedSubnetResourceMapSnapshot())

	snapshot = service.GetSharedSubnetResourceMapSnapshot()
	service.AddSharedSubnetToResourceMap(associatedResource, newShare)
	service.RemoveSharedSubnetFromResourceMap(associatedResource, original)
	assert.Equal(t, sets.New(original), snapshot[associatedResource], "later store changes must not mutate a returned set")
	delete(snapshot, associatedResource)
	assert.Equal(t, sets.New(newShare), service.GetSharedSubnetResourceMapSnapshot()[associatedResource])
}

func TestGetSharedSubnetResourceMapSnapshotConcurrentUpdates(t *testing.T) {
	const associatedResource = "project1:vpc1:subnet-stable"
	stableShare := types.NamespacedName{Namespace: "test-ns", Name: "subnet-stable"}
	snapshotOnly := types.NamespacedName{Namespace: "test-ns", Name: "subnet-snapshot"}
	service := &SubnetService{
		SharedSubnetData: SharedSubnetData{
			SharedSubnetResourceMap: map[string]sets.Set[types.NamespacedName]{
				associatedResource: sets.New(stableShare),
			},
		},
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for worker := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			resource := fmt.Sprintf("project1:vpc1:subnet-%d", worker)
			share := types.NamespacedName{Namespace: "test-ns", Name: fmt.Sprintf("subnet-%d", worker)}
			for range 100 {
				service.AddSharedSubnetToResourceMap(resource, share)
				service.AddSharedSubnetToResourceMap(associatedResource, share)
				service.RemoveSharedSubnetFromResourceMap(associatedResource, share)
				service.RemoveSharedSubnetFromResourceMap(resource, share)
			}
		}(worker)
	}
	close(start)
	for range 200 {
		snapshot := service.GetSharedSubnetResourceMapSnapshot()
		assert.True(t, snapshot[associatedResource].Has(stableShare))
		assert.False(t, snapshot[associatedResource].Has(snapshotOnly))
		snapshot[associatedResource].Insert(snapshotOnly)
	}
	wg.Wait()
	assert.Equal(t, map[string]sets.Set[types.NamespacedName]{associatedResource: sets.New(stableShare)}, service.GetSharedSubnetResourceMapSnapshot())
}

func TestGetNSXSubnetCacheKeys(t *testing.T) {
	service := &SubnetService{
		SharedSubnetData: SharedSubnetData{
			NSXSubnetCache: make(map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}),
		},
	}
	assert.Empty(t, service.GetNSXSubnetCacheKeys())
	service.UpdateNSXSubnetCache("project1:vpc1:subnet1", &model.VpcSubnet{}, nil)
	service.UpdateNSXSubnetCache("project1:vpc1:subnet2", &model.VpcSubnet{}, nil)
	keys := service.GetNSXSubnetCacheKeys()
	assert.ElementsMatch(t, []string{"project1:vpc1:subnet1", "project1:vpc1:subnet2"}, keys)
	keys[0] = "snapshot-only-resource"
	assert.ElementsMatch(t, []string{"project1:vpc1:subnet1", "project1:vpc1:subnet2"}, service.GetNSXSubnetCacheKeys())

	keys = service.GetNSXSubnetCacheKeys()
	service.RemoveSubnetFromCache("project1:vpc1:subnet1", "deleted")
	service.UpdateNSXSubnetCache("project1:vpc1:subnet3", &model.VpcSubnet{}, nil)
	assert.ElementsMatch(t, []string{"project1:vpc1:subnet1", "project1:vpc1:subnet2"}, keys)
	assert.ElementsMatch(t, []string{"project1:vpc1:subnet2", "project1:vpc1:subnet3"}, service.GetNSXSubnetCacheKeys())
}

func TestRemoveSubnetFromCacheIfUnshared(t *testing.T) {
	const associatedResource = "project1:vpc1:subnet1"
	oldShare := types.NamespacedName{Namespace: "test-ns", Name: "subnet-old"}
	newShare := types.NamespacedName{Namespace: "test-ns", Name: "subnet-new"}
	service := &SubnetService{
		SharedSubnetData: SharedSubnetData{
			NSXSubnetCache: make(map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}),
			SharedSubnetResourceMap: make(map[string]sets.Set[types.NamespacedName]),
		},
	}
	service.UpdateNSXSubnetCache(associatedResource, &model.VpcSubnet{}, nil)
	service.UpdateNSXSubnetCache("project1:vpc1:subnet2", &model.VpcSubnet{}, nil)
	service.AddSharedSubnetToResourceMap(associatedResource, oldShare)
	service.RemoveSharedSubnetFromResourceMap(associatedResource, oldShare)
	assert.NotContains(t, service.GetSharedSubnetResourceMapSnapshot(), associatedResource)

	// A new share can arrive after cleanup observed the resource as unshared.
	service.AddSharedSubnetToResourceMap(associatedResource, newShare)
	assert.False(t, service.RemoveSubnetFromCacheIfUnshared(associatedResource))
	assert.ElementsMatch(t, []string{associatedResource, "project1:vpc1:subnet2"}, service.GetNSXSubnetCacheKeys())
	assert.Equal(t, sets.New(newShare), service.GetSharedSubnetResourceMapSnapshot()[associatedResource])

	service.RemoveSharedSubnetFromResourceMap(associatedResource, newShare)
	assert.True(t, service.RemoveSubnetFromCacheIfUnshared(associatedResource))
	assert.Equal(t, []string{"project1:vpc1:subnet2"}, service.GetNSXSubnetCacheKeys())
	assert.False(t, service.RemoveSubnetFromCacheIfUnshared(associatedResource), "a missing cache entry must not be reported as removed")
}

func TestAddAndRemoveSharedSubnetToResourceMap(t *testing.T) {
	service := &SubnetService{
		SharedSubnetData: SharedSubnetData{
			SharedSubnetResourceMap: make(map[string]sets.Set[types.NamespacedName]),
		},
	}

	resKey := "res-1"
	sub1 := types.NamespacedName{Namespace: "ns1", Name: "sub1"}
	sub2 := types.NamespacedName{Namespace: "ns1", Name: "sub2"}

	// Add first subnet
	service.AddSharedSubnetToResourceMap(resKey, sub1)
	assert.True(t, service.HasSharedSubnetResource(resKey))
	assert.Equal(t, 1, service.SharedSubnetResourceMap[resKey].Len())
	assert.True(t, service.SharedSubnetResourceMap[resKey].Has(sub1))

	// Add second subnet to same resource
	service.AddSharedSubnetToResourceMap(resKey, sub2)
	assert.Equal(t, 2, service.SharedSubnetResourceMap[resKey].Len())
	assert.True(t, service.SharedSubnetResourceMap[resKey].Has(sub2))

	// Remove first subnet
	service.RemoveSharedSubnetFromResourceMap(resKey, sub1)
	assert.True(t, service.HasSharedSubnetResource(resKey))
	assert.Equal(t, 1, service.SharedSubnetResourceMap[resKey].Len())
	assert.False(t, service.SharedSubnetResourceMap[resKey].Has(sub1))
	assert.True(t, service.SharedSubnetResourceMap[resKey].Has(sub2))

	// Remove second subnet - map entry should be deleted
	service.RemoveSharedSubnetFromResourceMap(resKey, sub2)
	assert.False(t, service.HasSharedSubnetResource(resKey))
	_, exists := service.SharedSubnetResourceMap[resKey]
	assert.False(t, exists)

	// Remove from non-existent key should not panic
	service.RemoveSharedSubnetFromResourceMap("non-existent", sub1)
}

func TestHasSharedSubnetResource(t *testing.T) {
	service := &SubnetService{
		SharedSubnetData: SharedSubnetData{
			SharedSubnetResourceMap: make(map[string]sets.Set[types.NamespacedName]),
		},
	}

	assert.False(t, service.HasSharedSubnetResource("res-1"))
	service.SharedSubnetResourceMap["res-1"] = sets.New[types.NamespacedName]()
	assert.False(t, service.HasSharedSubnetResource("res-1"))
	service.AddSharedSubnetToResourceMap("res-1", types.NamespacedName{Namespace: "ns1", Name: "sub1"})
	assert.True(t, service.HasSharedSubnetResource("res-1"))
	assert.False(t, service.HasSharedSubnetResource("res-2"))
}

func TestSharedSubnetConcurrentAccess(t *testing.T) {
	service := &SubnetService{
		SharedSubnetData: SharedSubnetData{
			NSXSubnetCache: make(map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}),
			SharedSubnetResourceMap: make(map[string]sets.Set[types.NamespacedName]),
		},
	}

	done := make(chan bool)
	workers := 8
	iterations := 100

	for i := 0; i < workers; i++ {
		workerID := i
		go func() {
			for j := 0; j < iterations; j++ {
				cycle := j / 5
				resKey := fmt.Sprintf("res-%d", (workerID+cycle)%4)
				sn := types.NamespacedName{Namespace: "ns", Name: fmt.Sprintf("sub-%d", workerID)}

				switch j % 5 {
				case 0:
					service.AddSharedSubnetToResourceMap(resKey, sn)
				case 1:
					service.RemoveSharedSubnetFromResourceMap(resKey, sn)
				case 2:
					snapshot := service.GetSharedSubnetResourceMapSnapshot()
					for _, set := range snapshot {
						_ = set.Len()
					}
				case 3:
					_ = service.HasSharedSubnetResource(resKey)
					service.UpdateNSXSubnetCache(resKey, &model.VpcSubnet{}, nil)
				case 4:
					keys := service.GetNSXSubnetCacheKeys()
					for _, k := range keys {
						if !service.HasSharedSubnetResource(k) {
							service.RemoveSubnetFromCache(k, "test")
						}
					}
				}
			}
			done <- true
		}()
	}

	for i := 0; i < workers; i++ {
		<-done
	}

	// Clean up all entries and assert final empty state
	for w := 0; w < workers; w++ {
		sn := types.NamespacedName{Namespace: "ns", Name: fmt.Sprintf("sub-%d", w)}
		for r := 0; r < 4; r++ {
			service.RemoveSharedSubnetFromResourceMap(fmt.Sprintf("res-%d", r), sn)
		}
	}
	assert.Empty(t, service.GetSharedSubnetResourceMapSnapshot(), "SharedSubnetResourceMap should be empty after removing all subnets")

	for _, k := range service.GetNSXSubnetCacheKeys() {
		if !service.HasSharedSubnetResource(k) {
			service.RemoveSubnetFromCache(k, "cleanup")
		}
	}
	assert.Empty(t, service.GetNSXSubnetCacheKeys(), "NSXSubnetCache should be empty after cleanup")
}

func TestSubnetService_CreateOrUpdateSubnet_ConnectivityState(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mockClient.NewMockClient(mockCtl)
	defer mockCtl.Finish()

	service := &SubnetService{
		Service: common.Service{
			Client: k8sClient,
			NSXClient: &nsx.Client{
				SubnetsClient:      &fakeSubnetsClient{},
				SubnetStatusClient: &fakeSubnetStatusClient{},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
		SubnetStore: &SubnetStore{
			ResourceStore: common.ResourceStore{
				Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
					common.TagScopeSubnetCRUID:    subnetIndexFunc,
					common.TagScopeSubnetSetCRUID: subnetSetIndexFunc,
					common.TagScopeVMNamespace:    subnetIndexVMNamespaceFunc,
					common.TagScopeNamespace:      subnetIndexNamespaceFunc,
				}),
				BindingType: model.VpcSubnetBindingType(),
			},
		},
	}

	uuidStr := "test-uuid-connectivity"
	basicTags := []model.Tag{
		{Scope: String(common.TagScopeSubnetCRName), Tag: String("subnet-connectivity")},
		{Scope: String(common.TagScopeSubnetCRUID), Tag: String(uuidStr)},
		{Scope: String(common.TagScopeNamespaceUID), Tag: String("ns1")},
	}

	fakeVPCPath := "/orgs/default/projects/test/vpcs/vpc1"
	vpcResourceInfo, _ := common.ParseVPCResourcePath(fakeVPCPath)

	testCases := []struct {
		name                      string
		subnetSpec                v1alpha1.SubnetSpec
		existingSubnet            *model.VpcSubnet
		expectedConnectivityState *string
		expectUpdate              bool
	}{
		{
			name: "create subnet with connected state",
			subnetSpec: v1alpha1.SubnetSpec{
				IPAddresses: []string{"10.0.0.0/24"},
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			expectedConnectivityState: String("CONNECTED"),
			expectUpdate:              true,
		},
		{
			name: "create subnet with disconnected state",
			subnetSpec: v1alpha1.SubnetSpec{
				IPAddresses: []string{"10.0.0.0/24"},
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateDisconnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			expectedConnectivityState: String("DISCONNECTED"),
			expectUpdate:              true,
		},
		{
			name: "update existing subnet connectivity state from connected to disconnected",
			subnetSpec: v1alpha1.SubnetSpec{
				IPAddresses: []string{"10.0.0.0/24"},
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateDisconnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			existingSubnet: &model.VpcSubnet{
				Id:          String("existing-subnet-id"),
				DisplayName: String("existing-subnet-name"),
				Tags:        basicTags,
				AdvancedConfig: &model.SubnetAdvancedConfig{
					ConnectivityState: String("CONNECTED"),
				},
			},
			expectedConnectivityState: String("DISCONNECTED"),
			expectUpdate:              true,
		},
		{
			name: "create subnet with connectivity state not set",
			subnetSpec: v1alpha1.SubnetSpec{
				IPAddresses: []string{"10.0.0.0/24"},
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			expectedConnectivityState: nil, // ConnectivityState should not be set
			expectUpdate:              true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Reset store for each test case
			service.SubnetStore = &SubnetStore{
				ResourceStore: common.ResourceStore{
					Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
						common.TagScopeSubnetCRUID:    subnetIndexFunc,
						common.TagScopeSubnetSetCRUID: subnetSetIndexFunc,
						common.TagScopeVMNamespace:    subnetIndexVMNamespaceFunc,
						common.TagScopeNamespace:      subnetIndexNamespaceFunc,
					}),
					BindingType: model.VpcSubnetBindingType(),
				},
			}

			subnetCR := &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					UID:       types.UID(uuidStr),
					Name:      "subnet-connectivity",
					Namespace: "ns1",
				},
				Spec: tc.subnetSpec,
			}

			if tc.existingSubnet != nil {
				require.NoError(t, service.SubnetStore.Apply(tc.existingSubnet))
			}

			updateCalled := false
			patches := gomonkey.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(service *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
				updateCalled = true
				// Verify the connectivity state is correctly set
				if tc.expectedConnectivityState != nil {
					assert.NotNil(t, nsxSubnet.AdvancedConfig, "AdvancedConfig should not be nil")
					assert.Equal(t, *tc.expectedConnectivityState, *nsxSubnet.AdvancedConfig.ConnectivityState, "ConnectivityState should match expected value")
				} else {
					// When ConnectivityState is not set, it should either be nil in AdvancedConfig or AdvancedConfig.ConnectivityState should be nil
					if nsxSubnet.AdvancedConfig != nil {
						assert.Nil(t, nsxSubnet.AdvancedConfig.ConnectivityState, "ConnectivityState should be nil when not set")
					}
				}
				return nsxSubnet, nil
			})
			patches.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode, func(_ client.Client, _ string) (bool, error) {
				return false, nil
			})
			defer patches.Reset()

			res, err := service.CreateOrUpdateSubnet(subnetCR, vpcResourceInfo, basicTags)
			require.NoError(t, err)

			if tc.expectUpdate {
				assert.True(t, updateCalled, "createOrUpdateSubnet should be called when update is expected")
			} else {
				assert.False(t, updateCalled, "createOrUpdateSubnet should not be called when no update is needed")
			}

			guard := unittests.NewGuard(t, unittests.Metadata{
				Feature:     "subnet",
				Component:   "subnet_service",
				Scenario:    "create_or_update_subnet_connectivity_state",
				Description: fmt.Sprintf("Verify CreateOrUpdateSubnet connectivity state under scenario: %s", tc.name),
			})
			guard.AssertOutput(res)
		})
	}
}

func TestSubnetService_CreateOrUpdateSubnet_Consistency(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mockClient.NewMockClient(mockCtl)
	defer mockCtl.Finish()

	uuidStr := "0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetCR := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID(uuidStr),
			Name:      "subnet1",
			Namespace: "ns1",
		},
		Spec: v1alpha1.SubnetSpec{
			IPAddresses: []string{"10.0.0.0/28"},
		},
	}

	basicTags := []model.Tag{
		{Scope: String(common.TagScopeNamespaceUID), Tag: String(string("ns1"))},
	}

	tags := []model.Tag{
		{Scope: String(common.TagScopeCluster), Tag: String(string("k8scl-one:test"))},
		{Scope: String(common.TagScopeVersion), Tag: String(string("1.0.0"))},
		{Scope: String(common.TagScopeSubnetCRName), Tag: String("subnet1")},
		{Scope: String(common.TagScopeSubnetCRUID), Tag: String(uuidStr)},
		{Scope: String(common.TagScopeNamespaceUID), Tag: String(string("ns1"))},
	}

	subnetId := "subnet1_hlz23"
	subnetName := "subnet1_hlz23"
	oldSubnetId := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	oldSubnetName := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"

	fakeVPCPath := "/orgs/default/projects/nsx_operator_e2e_test/vpcs/subnet-e2e_8f36f7fc-90cd-4e65-a816-daf3ecd6a0f9"
	vpcResourceInfo, _ := common.ParseVPCResourcePath(fakeVPCPath)

	for _, tc := range []struct {
		name               string
		existingSubnet     *model.VpcSubnet
		expectedSubnetId   string
		expectedSubnetName string
	}{
		{
			name:               "create new subnet",
			expectedSubnetId:   subnetId,
			expectedSubnetName: subnetName,
		},
		{
			name: "update existing subnet",
			existingSubnet: &model.VpcSubnet{
				Id:          String(oldSubnetId),
				DisplayName: String(oldSubnetName),
				Tags:        tags,
			},
			expectedSubnetId:   oldSubnetId,
			expectedSubnetName: oldSubnetName,
		},
		{
			name: "subnet not updated but not realized",
			existingSubnet: &model.VpcSubnet{
				Id:          String(oldSubnetId),
				DisplayName: String(oldSubnetName),
				Tags:        tags,
				SubnetDhcpConfig: &model.SubnetDhcpConfig{
					Mode: common.String("DHCP_DEACTIVATED"),
				},
				AdvancedConfig: &model.SubnetAdvancedConfig{
					StaticIpAllocation: &model.StaticIpAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			expectedSubnetId:   oldSubnetId,
			expectedSubnetName: oldSubnetName,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &SubnetService{
				Service: common.Service{
					Client: k8sClient,
					NSXClient: &nsx.Client{
						SubnetsClient:      &fakeSubnetsClient{},
						SubnetStatusClient: &fakeSubnetStatusClient{},
					},
					NSXConfig: &config.NSXOperatorConfig{
						CoeConfig: &config.CoeConfig{
							Cluster: "k8scl-one:test",
						},
					},
				},
				SubnetStore: &SubnetStore{
					ResourceStore: common.ResourceStore{
						Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
							common.TagScopeSubnetCRUID:    subnetIndexFunc,
							common.TagScopeSubnetSetCRUID: subnetSetIndexFunc,
							common.TagScopeVMNamespace:    subnetIndexVMNamespaceFunc,
							common.TagScopeNamespace:      subnetIndexNamespaceFunc,
						}),
						BindingType: model.VpcSubnetBindingType(),
					},
				},
			}

			if tc.existingSubnet != nil {
				require.NoError(t, service.SubnetStore.Apply(tc.existingSubnet))
			}

			patches := gomonkey.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(service *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
				for _, tags := range nsxSubnet.Tags {
					fmt.Printf("tags scope %s tag %s\n", *tags.Scope, *tags.Tag)
				}
				if *nsxSubnet.Id != tc.expectedSubnetId || *nsxSubnet.DisplayName != tc.expectedSubnetName {
					assert.FailNow(t, fmt.Sprintf("The built NSX VpcSubnet is not as expected, expect Id %s, actual Id %s", tc.expectedSubnetId, *nsxSubnet.Id))
				}
				return nil, nil
			})
			patches.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode, func(_ client.Client, _ string) (bool, error) {
				return false, nil
			})
			patches.ApplyFunc((*SubnetService).checkSubnetRealizeState, func(service *SubnetService, nsxSubnet *model.VpcSubnet) error {
				return nil
			})
			defer patches.Reset()

			_, err := service.CreateOrUpdateSubnet(subnetCR, vpcResourceInfo, basicTags)
			require.NoError(t, err)
		})
	}
}

func TestSubnetService_CreateOrUpdateSubnet_Errors(t *testing.T) {
	patches := gomonkey.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode,
		func(_ client.Client, _ string) (bool, error) {
			return false, nil
		})
	defer patches.Reset()

	service := &SubnetService{
		Service: common.Service{
			NSXClient: &nsx.Client{},
			Client:    nil,
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
		SubnetStore: &SubnetStore{
			ResourceStore: common.ResourceStore{
				Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
					common.TagScopeSubnetCRUID: subnetIndexFunc,
				}),
				BindingType: model.VpcSubnetBindingType(),
			},
		},
	}

	fakeVPCPath := "/orgs/default/projects/nsx_operator_e2e_test/vpcs/subnet-e2e_8f36f7fc-90cd-4e65-a816-daf3ecd6a0f9"
	vpcResourceInfo, _ := common.ParseVPCResourcePath(fakeVPCPath)
	basicTags := []model.Tag{
		{Scope: String(common.TagScopeNamespaceUID), Tag: String("ns1")},
	}

	t.Run("invalid IPBlockNames fails before calling NSX", func(t *testing.T) {
		subnetCR := &v1alpha1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("test-uid-1"),
				Name:      "subnet-invalid-ipblock",
				Namespace: "ns1",
			},
			Spec: v1alpha1.SubnetSpec{
				IPBlockNames: []string{"invalid block with space"},
			},
		}
		_, err := service.CreateOrUpdateSubnet(subnetCR, vpcResourceInfo, basicTags)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid IPBlock name")

		guard := unittests.NewGuard(t, unittests.Metadata{
			Feature:     "subnet",
			Component:   "subnet_service",
			Scenario:    "create_or_update_subnet_error_invalid_ipblock",
			Description: "Verify CreateOrUpdateSubnet error with invalid IPBlock name",
		})
		guard.AssertOutput(err.Error())
	})

	t.Run("excessive labels exceed max tags limit", func(t *testing.T) {
		labels := make(map[string]string)
		for i := 0; i < 25; i++ {
			labels[fmt.Sprintf("custom-label-%d", i)] = fmt.Sprintf("value-%d", i)
		}
		subnetCR := &v1alpha1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				UID:       types.UID("test-uid-2"),
				Name:      "subnet-too-many-labels",
				Namespace: "ns1",
				Labels:    labels,
			},
			Spec: v1alpha1.SubnetSpec{},
		}
		_, err := service.CreateOrUpdateSubnet(subnetCR, vpcResourceInfo, basicTags)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "tags cannot exceed maximum size 26")

		guard := unittests.NewGuard(t, unittests.Metadata{
			Feature:     "subnet",
			Component:   "subnet_service",
			Scenario:    "create_or_update_subnet_error_excessive_tags",
			Description: "Verify CreateOrUpdateSubnet error when tags exceed limit",
		})
		guard.AssertOutput(err.Error())
	})
}

func TestSubnetService_CreateOrUpdateSubnet_AddressMerging(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mockClient.NewMockClient(mockCtl)
	defer mockCtl.Finish()

	uuidStr := "0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetCR := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID(uuidStr),
			Name:      "subnet1",
			Namespace: "ns1",
		},
		Spec: v1alpha1.SubnetSpec{
			AccessMode:       v1alpha1.AccessMode(v1alpha1.AccessModePublic),
			IPAddressType:    v1alpha1.IPAddressTypeIPv4IPv6,
			IPv6PrefixLength: 64,
			IPAddresses:      []string{"10.0.0.0/24"},
			SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
				Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeServer),
			},
			AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
			},
		},
	}

	basicTags := []model.Tag{
		{Scope: String(common.TagScopeNamespaceUID), Tag: String(string("ns1"))},
	}

	tags := []model.Tag{
		{Scope: String(common.TagScopeCluster), Tag: String(string("k8scl-one:test"))},
		{Scope: String(common.TagScopeVersion), Tag: String(string("1.0.0"))},
		{Scope: String(common.TagScopeSubnetCRName), Tag: String("subnet1")},
		{Scope: String(common.TagScopeSubnetCRUID), Tag: String(uuidStr)},
		{Scope: String(common.TagScopeNamespaceUID), Tag: String(string("ns1"))},
	}

	subnetId := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetName := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"

	fakeVPCPath := "/orgs/default/projects/nsx_operator_e2e_test/vpcs/subnet-e2e_8f36f7fc-90cd-4e65-a816-daf3ecd6a0f9"
	vpcResourceInfo, _ := common.ParseVPCResourcePath(fakeVPCPath)

	existingSubnet := &model.VpcSubnet{
		Id:               String(subnetId),
		DisplayName:      String(subnetName),
		Tags:             tags,
		IpAddressType:    String("IPV6"),
		AccessMode:       String("Private"),
		Ipv6PrefixLength: common.Int64(64),
		IpAddresses:      []string{"2001:db8::/64"},
		AdvancedConfig: &model.SubnetAdvancedConfig{
			GatewayAddresses:    []string{"2001:db8::1"},
			DhcpServerAddresses: []string{"2001:db8::2"},
		},
	}

	service := &SubnetService{
		Service: common.Service{
			Client: k8sClient,
			NSXClient: &nsx.Client{
				SubnetsClient:      &fakeSubnetsClient{},
				SubnetStatusClient: &fakeSubnetStatusClient{},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
		SubnetStore: &SubnetStore{
			ResourceStore: common.ResourceStore{
				Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
					common.TagScopeSubnetCRUID:    subnetIndexFunc,
					common.TagScopeSubnetSetCRUID: subnetSetIndexFunc,
					common.TagScopeVMNamespace:    subnetIndexVMNamespaceFunc,
					common.TagScopeNamespace:      subnetIndexNamespaceFunc,
				}),
				BindingType: model.VpcSubnetBindingType(),
			},
		},
	}

	require.NoError(t, service.SubnetStore.Apply(existingSubnet))

	patches := gomonkey.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(service *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
		assert.Equal(t, String("Public"), nsxSubnet.AccessMode)
		assert.Equal(t, String("IPV4_IPV6"), nsxSubnet.IpAddressType)
		assert.Nil(t, nsxSubnet.Ipv4SubnetSize)
		assert.Equal(t, int64(64), *nsxSubnet.Ipv6PrefixLength)
		assert.ElementsMatch(t, []string{"10.0.0.0/24", "2001:db8::/64"}, nsxSubnet.IpAddresses)
		assert.ElementsMatch(t, []string{"10.0.0.1", "2001:db8::1"}, nsxSubnet.AdvancedConfig.GatewayAddresses)
		assert.ElementsMatch(t, []string{"10.0.0.2", "2001:db8::2"}, nsxSubnet.AdvancedConfig.DhcpServerAddresses)
		return nsxSubnet, nil
	})
	patches.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode, func(_ client.Client, _ string) (bool, error) {
		return false, nil
	})
	patches.ApplyFunc((*SubnetService).checkSubnetRealizeState, func(service *SubnetService, nsxSubnet *model.VpcSubnet) error {
		return nil
	})
	patches.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
		return true
	})
	defer patches.Reset()

	res, err := service.CreateOrUpdateSubnet(subnetCR, vpcResourceInfo, basicTags)
	require.NoError(t, err)

	guard := unittests.NewGuard(t, unittests.Metadata{
		Feature:     "subnet",
		Component:   "subnet_service",
		Scenario:    "create_or_update_subnet_address_merging",
		Description: "Verify CreateOrUpdateSubnet dual-stack address and gateway merging",
	})
	guard.AssertOutput(res)
}

func TestSubnetService_CreateOrUpdateSubnet_DHCPUpdate(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mockClient.NewMockClient(mockCtl)
	defer mockCtl.Finish()

	uuidStr := "0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetCR := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID(uuidStr),
			Name:      "subnet1",
			Namespace: "ns1",
		},
		Spec: v1alpha1.SubnetSpec{
			IPAddressType:    v1alpha1.IPAddressTypeIPv4IPv6,
			IPv4SubnetSize:   24,
			IPv6PrefixLength: 64,
			IPAddresses:      []string{"10.0.0.0/24", "2001:db8::/64"},
			SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
				Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeServer),
				DHCPServerAdditionalConfig: v1alpha1.DHCPServerAdditionalConfig{
					ReservedIPRanges: []string{"10.0.0.10-10.0.0.50"},
				},
			},
			SubnetDHCPv6Config: v1alpha1.SubnetDHCPv6Config{
				Mode: v1alpha1.DHCPv6ConfigMode(v1alpha1.DHCPv6ConfigModeServer),
				DHCPv6ServerAdditionalConfig: v1alpha1.DHCPv6ServerAdditionalConfig{
					ReservedIPRanges: []string{"2001:db8::10-2001:db8::50"},
				},
			},
		},
	}

	basicTags := []model.Tag{
		{Scope: String(common.TagScopeNamespaceUID), Tag: String("ns1")},
	}

	tags := []model.Tag{
		{Scope: String(common.TagScopeCluster), Tag: String("k8scl-one:test")},
		{Scope: String(common.TagScopeVersion), Tag: String("1.0.0")},
		{Scope: String(common.TagScopeSubnetCRName), Tag: String("subnet1")},
		{Scope: String(common.TagScopeSubnetCRUID), Tag: String(uuidStr)},
		{Scope: String(common.TagScopeNamespaceUID), Tag: String("ns1")},
	}

	subnetId := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetName := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"

	fakeVPCPath := "/orgs/default/projects/nsx_operator_e2e_test/vpcs/subnet-e2e_8f36f7fc-90cd-4e65-a816-daf3ecd6a0f9"
	vpcResourceInfo, _ := common.ParseVPCResourcePath(fakeVPCPath)

	existingSubnet := &model.VpcSubnet{
		Id:               String(subnetId),
		DisplayName:      String(subnetName),
		Tags:             tags,
		IpAddressType:    String("IPV4_IPV6"),
		IpAddresses:      []string{"10.0.0.0/24", "2001:db8::/64"},
		Ipv4SubnetSize:   common.Int64(24),
		Ipv6PrefixLength: common.Int64(64),
		SubnetDhcpConfig: &model.SubnetDhcpConfig{
			Mode: String("DHCP_DEACTIVATED"),
		},
		SubnetDhcpv6Config: &model.SubnetDhcpv6Config{
			Mode: String("DHCP_DEACTIVATED"),
		},
	}

	service := &SubnetService{
		Service: common.Service{
			Client: k8sClient,
			NSXClient: &nsx.Client{
				SubnetsClient:      &fakeSubnetsClient{},
				SubnetStatusClient: &fakeSubnetStatusClient{},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
		SubnetStore: &SubnetStore{
			ResourceStore: common.ResourceStore{
				Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
					common.TagScopeSubnetCRUID:    subnetIndexFunc,
					common.TagScopeSubnetSetCRUID: subnetSetIndexFunc,
					common.TagScopeVMNamespace:    subnetIndexVMNamespaceFunc,
					common.TagScopeNamespace:      subnetIndexNamespaceFunc,
				}),
				BindingType: model.VpcSubnetBindingType(),
			},
		},
	}

	require.NoError(t, service.SubnetStore.Apply(existingSubnet))

	updateCalled := false
	patches := gomonkey.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(service *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
		updateCalled = true
		require.NotNil(t, nsxSubnet.SubnetDhcpConfig)
		assert.Equal(t, String("DHCP_SERVER"), nsxSubnet.SubnetDhcpConfig.Mode)
		require.NotNil(t, nsxSubnet.SubnetDhcpConfig.DhcpServerAdditionalConfig)
		assert.Equal(t, []string{"10.0.0.10-10.0.0.50"}, nsxSubnet.SubnetDhcpConfig.DhcpServerAdditionalConfig.ReservedIpRanges)

		require.NotNil(t, nsxSubnet.SubnetDhcpv6Config)
		assert.Equal(t, String("DHCP_SERVER"), nsxSubnet.SubnetDhcpv6Config.Mode)
		require.NotNil(t, nsxSubnet.SubnetDhcpv6Config.Dhcpv6ServerAdditionalConfig)
		assert.Equal(t, []string{"2001:db8::10-2001:db8::50"}, nsxSubnet.SubnetDhcpv6Config.Dhcpv6ServerAdditionalConfig.ReservedIpRanges)
		return nsxSubnet, nil
	})
	patches.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode, func(_ client.Client, _ string) (bool, error) {
		return false, nil
	})
	patches.ApplyFunc((*SubnetService).checkSubnetRealizeState, func(service *SubnetService, nsxSubnet *model.VpcSubnet) error {
		return nil
	})
	patches.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
		return true
	})
	defer patches.Reset()

	res, err := service.CreateOrUpdateSubnet(subnetCR, vpcResourceInfo, basicTags)
	require.NoError(t, err)
	assert.True(t, updateCalled)

	guard := unittests.NewGuard(t, unittests.Metadata{
		Feature:     "subnet",
		Component:   "subnet_service",
		Scenario:    "create_or_update_subnet_dhcp_update",
		Description: "Verify CreateOrUpdateSubnet DHCP and DHCPv6 dynamic configuration update",
	})
	guard.AssertOutput(res)
}

func TestSubnetService_CreateOrUpdateSubnet_StaticIPAllocationUpdate(t *testing.T) {
	ports := &capacityResetRecorder{}
	mockCtl := gomock.NewController(t)
	k8sClient := mockClient.NewMockClient(mockCtl)
	defer mockCtl.Finish()

	uuidStr := "0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetCR := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID(uuidStr),
			Name:      "subnet1",
			Namespace: "ns1",
		},
		Spec: v1alpha1.SubnetSpec{
			IPAddressType:  v1alpha1.IPAddressTypeIPv4,
			IPv4SubnetSize: 24,
			IPAddresses:    []string{"10.0.0.0/24"},
			AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
				StaticIPAllocation: v1alpha1.StaticIPAllocation{
					Enabled:    common.Bool(true),
					PoolRanges: []string{"10.0.0.10-10.0.0.100 "}, // with space to verify trimming
				},
			},
		},
	}

	basicTags := []model.Tag{
		{Scope: String(common.TagScopeNamespaceUID), Tag: String("ns1")},
	}

	tags := []model.Tag{
		{Scope: String(common.TagScopeCluster), Tag: String("k8scl-one:test")},
		{Scope: String(common.TagScopeVersion), Tag: String("1.0.0")},
		{Scope: String(common.TagScopeSubnetCRName), Tag: String("subnet1")},
		{Scope: String(common.TagScopeSubnetCRUID), Tag: String(uuidStr)},
		{Scope: String(common.TagScopeNamespaceUID), Tag: String("ns1")},
	}

	subnetId := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetName := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"

	fakeVPCPath := "/orgs/default/projects/nsx_operator_e2e_test/vpcs/subnet-e2e_8f36f7fc-90cd-4e65-a816-daf3ecd6a0f9"
	vpcResourceInfo, _ := common.ParseVPCResourcePath(fakeVPCPath)

	existingSubnet := &model.VpcSubnet{
		Id:             String(subnetId),
		DisplayName:    String(subnetName),
		Tags:           tags,
		IpAddressType:  String("IPV4"),
		IpAddresses:    []string{"10.0.0.0/24"},
		Ipv4SubnetSize: common.Int64(24),
		AdvancedConfig: &model.SubnetAdvancedConfig{
			StaticIpAllocation: &model.StaticIpAllocation{
				Enabled:    common.Bool(true),
				PoolRanges: []string{"10.0.0.10-10.0.0.50"},
			},
		},
	}

	service := &SubnetService{
		Service: common.Service{
			Client: k8sClient,
			NSXClient: &nsx.Client{
				SubnetsClient:      &fakeSubnetsClient{},
				SubnetStatusClient: &fakeSubnetStatusClient{},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
		SubnetStore: &SubnetStore{
			ResourceStore: common.ResourceStore{
				Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
					common.TagScopeSubnetCRUID:    subnetIndexFunc,
					common.TagScopeSubnetSetCRUID: subnetSetIndexFunc,
					common.TagScopeVMNamespace:    subnetIndexVMNamespaceFunc,
					common.TagScopeNamespace:      subnetIndexNamespaceFunc,
				}),
				BindingType: model.VpcSubnetBindingType(),
			},
		},
	}

	require.NoError(t, service.SubnetStore.Apply(existingSubnet))

	updateCalled := false
	patches := gomonkey.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(service *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
		updateCalled = true
		require.NotNil(t, nsxSubnet.AdvancedConfig)
		require.NotNil(t, nsxSubnet.AdvancedConfig.StaticIpAllocation)
		assert.True(t, *nsxSubnet.AdvancedConfig.StaticIpAllocation.Enabled)
		assert.Equal(t, []string{"10.0.0.10-10.0.0.100"}, nsxSubnet.AdvancedConfig.StaticIpAllocation.PoolRanges)
		nsxSubnet.Path = common.String(fakeVPCPath + "/subnets/" + subnetId)
		return nsxSubnet, nil
	})
	service.SubnetPortService = ports
	patches.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode, func(_ client.Client, _ string) (bool, error) {
		return false, nil
	})
	patches.ApplyFunc((*SubnetService).checkSubnetRealizeState, func(service *SubnetService, nsxSubnet *model.VpcSubnet) error {
		return nil
	})
	patches.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
		return true
	})
	defer patches.Reset()

	res, err := service.CreateOrUpdateSubnet(subnetCR, vpcResourceInfo, basicTags)
	require.NoError(t, err)
	assert.True(t, updateCalled)

	guard := unittests.NewGuard(t, unittests.Metadata{
		Feature:     "subnet",
		Component:   "subnet_service",
		Scenario:    "create_or_update_subnet_static_ip_allocation_update",
		Description: "Verify CreateOrUpdateSubnet StaticIPAllocation pool ranges dynamic update",
	})
	assert.Equal(t, []string{fakeVPCPath + "/subnets/" + subnetId}, ports.paths)
	guard.AssertOutput(res)
}

func TestSubnetService_CreateOrUpdateSubnet_IpBlocksUpdate(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mockClient.NewMockClient(mockCtl)
	defer mockCtl.Finish()

	uuidStr := "0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetCR := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID(uuidStr),
			Name:      "subnet1",
			Namespace: "ns1",
		},
		Spec: v1alpha1.SubnetSpec{
			IPAddressType: v1alpha1.IPAddressTypeIPv4IPv6,
			IPBlockNames:  []string{":ipblock-v4", ":ipblock-v6"},
		},
	}

	basicTags := []model.Tag{
		{Scope: String(common.TagScopeNamespaceUID), Tag: String(string("ns1"))},
	}

	tags := []model.Tag{
		{Scope: String(common.TagScopeCluster), Tag: String(string("k8scl-one:test"))},
		{Scope: String(common.TagScopeVersion), Tag: String(string("1.0.0"))},
		{Scope: String(common.TagScopeSubnetCRName), Tag: String("subnet1")},
		{Scope: String(common.TagScopeSubnetCRUID), Tag: String(uuidStr)},
		{Scope: String(common.TagScopeNamespaceUID), Tag: String(string("ns1"))},
	}

	subnetId := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetName := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"

	fakeVPCPath := "/orgs/default/projects/nsx_operator_e2e_test/vpcs/subnet-e2e_8f36f7fc-90cd-4e65-a816-daf3ecd6a0f9"
	vpcResourceInfo, _ := common.ParseVPCResourcePath(fakeVPCPath)

	existingSubnet := &model.VpcSubnet{
		Id:            String(subnetId),
		DisplayName:   String(subnetName),
		Tags:          tags,
		IpAddressType: String("IPV4"),
		IpBlocks:      []string{"/infra/ip-blocks/ipblock-v4"},
	}

	service := &SubnetService{
		Service: common.Service{
			Client: k8sClient,
			NSXClient: &nsx.Client{
				SubnetsClient:      &fakeSubnetsClient{},
				SubnetStatusClient: &fakeSubnetStatusClient{},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
		SubnetStore: &SubnetStore{
			ResourceStore: common.ResourceStore{
				Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
					common.TagScopeSubnetCRUID:    subnetIndexFunc,
					common.TagScopeSubnetSetCRUID: subnetSetIndexFunc,
					common.TagScopeVMNamespace:    subnetIndexVMNamespaceFunc,
					common.TagScopeNamespace:      subnetIndexNamespaceFunc,
				}),
				BindingType: model.VpcSubnetBindingType(),
			},
		},
	}

	require.NoError(t, service.SubnetStore.Apply(existingSubnet))

	patches := gomonkey.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(service *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
		assert.ElementsMatch(t, []string{"/infra/ip-blocks/ipblock-v4", "/infra/ip-blocks/ipblock-v6"}, nsxSubnet.IpBlocks)
		assert.Equal(t, String("IPV4_IPV6"), nsxSubnet.IpAddressType)
		return nsxSubnet, nil
	})
	patches.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode, func(_ client.Client, _ string) (bool, error) {
		return false, nil
	})
	patches.ApplyFunc((*SubnetService).checkSubnetRealizeState, func(service *SubnetService, nsxSubnet *model.VpcSubnet) error {
		return nil
	})
	patches.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
		return true
	})
	defer patches.Reset()

	res, err := service.CreateOrUpdateSubnet(subnetCR, vpcResourceInfo, basicTags)
	require.NoError(t, err)

	guard := unittests.NewGuard(t, unittests.Metadata{
		Feature:     "subnet",
		Component:   "subnet_service",
		Scenario:    "create_or_update_subnet_ipblocks_update",
		Description: "Verify CreateOrUpdateSubnet IP blocks update and type conversion",
	})
	guard.AssertOutput(res)
}

func TestSubnetService_CreateOrUpdateSubnet_IpBlocksPreserved(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mockClient.NewMockClient(mockCtl)
	defer mockCtl.Finish()

	uuidStr := "0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetCR := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID(uuidStr),
			Name:      "subnet1",
			Namespace: "ns1",
		},
		Spec: v1alpha1.SubnetSpec{
			IPAddressType: v1alpha1.IPAddressTypeIPv4,
			Description:   "updated description",
		},
	}

	basicTags := []model.Tag{
		{Scope: String(common.TagScopeNamespaceUID), Tag: String(string("ns1"))},
	}

	tags := []model.Tag{
		{Scope: String(common.TagScopeCluster), Tag: String(string("k8scl-one:test"))},
		{Scope: String(common.TagScopeVersion), Tag: String(string("1.0.0"))},
		{Scope: String(common.TagScopeSubnetCRName), Tag: String("subnet1")},
		{Scope: String(common.TagScopeSubnetCRUID), Tag: String(uuidStr)},
		{Scope: String(common.TagScopeNamespaceUID), Tag: String(string("ns1"))},
	}

	subnetId := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"
	subnetName := "subnet1_0ca84a5b-b8b2-4e90-ae50-12caa5f847cf"

	fakeVPCPath := "/orgs/default/projects/nsx_operator_e2e_test/vpcs/subnet-e2e_8f36f7fc-90cd-4e65-a816-daf3ecd6a0f9"
	vpcResourceInfo, _ := common.ParseVPCResourcePath(fakeVPCPath)

	existingSubnet := &model.VpcSubnet{
		Id:            String(subnetId),
		DisplayName:   String(subnetName),
		Tags:          tags,
		IpAddressType: String("IPV4"),
		IpBlocks:      []string{"/infra/ip-blocks/ipblock-v4"},
	}

	service := &SubnetService{
		Service: common.Service{
			Client: k8sClient,
			NSXClient: &nsx.Client{
				SubnetsClient:      &fakeSubnetsClient{},
				SubnetStatusClient: &fakeSubnetStatusClient{},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
		SubnetStore: &SubnetStore{
			ResourceStore: common.ResourceStore{
				Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
					common.TagScopeSubnetCRUID:    subnetIndexFunc,
					common.TagScopeSubnetSetCRUID: subnetSetIndexFunc,
					common.TagScopeVMNamespace:    subnetIndexVMNamespaceFunc,
					common.TagScopeNamespace:      subnetIndexNamespaceFunc,
				}),
				BindingType: model.VpcSubnetBindingType(),
			},
		},
	}

	require.NoError(t, service.SubnetStore.Apply(existingSubnet))

	patches := gomonkey.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(service *SubnetService, obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
		assert.Equal(t, []string{"/infra/ip-blocks/ipblock-v4"}, nsxSubnet.IpBlocks)
		assert.Equal(t, String("updated description"), nsxSubnet.Description)
		return nsxSubnet, nil
	})
	patches.ApplyFunc(controllerscommon.IsNamespaceInTepLessMode, func(_ client.Client, _ string) (bool, error) {
		return false, nil
	})
	patches.ApplyFunc((*SubnetService).checkSubnetRealizeState, func(service *SubnetService, nsxSubnet *model.VpcSubnet) error {
		return nil
	})
	patches.ApplyMethod(reflect.TypeOf(service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
		return true
	})
	defer patches.Reset()

	res, err := service.CreateOrUpdateSubnet(subnetCR, vpcResourceInfo, basicTags)
	require.NoError(t, err)

	guard := unittests.NewGuard(t, unittests.Metadata{
		Feature:     "subnet",
		Component:   "subnet_service",
		Scenario:    "create_or_update_subnet_ipblocks_preserved",
		Description: "Verify CreateOrUpdateSubnet IP blocks preserved on update",
	})
	guard.AssertOutput(res)
}

func Test_mergeIPBlocks(t *testing.T) {
	tests := []struct {
		name     string
		existing []string
		building []string
		expected []string
	}{
		{
			name:     "both empty",
			existing: nil,
			building: nil,
			expected: nil,
		},
		{
			name:     "existing empty, building has values",
			existing: nil,
			building: []string{"/infra/ip-blocks/block-1", "/infra/ip-blocks/block-2"},
			expected: []string{"/infra/ip-blocks/block-1", "/infra/ip-blocks/block-2"},
		},
		{
			name:     "building empty, existing has values",
			existing: []string{"/infra/ip-blocks/block-1"},
			building: nil,
			expected: []string{"/infra/ip-blocks/block-1"},
		},
		{
			name:     "both have values with overlapping items",
			existing: []string{"/infra/ip-blocks/block-1"},
			building: []string{"/infra/ip-blocks/block-1", "/infra/ip-blocks/block-2"},
			expected: []string{"/infra/ip-blocks/block-1", "/infra/ip-blocks/block-2"},
		},
		{
			name:     "both have distinct values",
			existing: []string{"/infra/ip-blocks/block-1"},
			building: []string{"/infra/ip-blocks/block-2"},
			expected: []string{"/infra/ip-blocks/block-1", "/infra/ip-blocks/block-2"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := mergeIPBlocks(tt.existing, tt.building)
			assert.ElementsMatch(t, tt.expected, res)
		})
	}
}

func Test_isSubnetReady(t *testing.T) {
	subnetReady := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "subnet-1",
			Namespace: "ns-1",
		},
		Status: v1alpha1.SubnetStatus{
			Conditions: []v1alpha1.Condition{
				{
					Type:   v1alpha1.Ready,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
	assert.True(t, isSubnetReady(subnetReady))

	subnetUnready := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "subnet-1",
			Namespace: "ns-1",
		},
		Status: v1alpha1.SubnetStatus{
			Conditions: []v1alpha1.Condition{
				{
					Type:   v1alpha1.Ready,
					Status: corev1.ConditionFalse,
				},
			},
		},
	}
	assert.False(t, isSubnetReady(subnetUnready))
}
func TestSubnetService_GetAllGatewayPrefixesFromNSXSubnet(t *testing.T) {
	subnetId := "subnet-id-1"
	gatewayAddressIPv4 := "10.0.0.1/26"
	gatewayAddressIPv6 := "2001:db8::1/64"
	invalidGatewayAddress1 := "10.0.0.256"
	invalidGatewayAddress2 := "10.0.0.1/a"

	tests := []struct {
		name            string
		nsxSubnet       model.VpcSubnet
		wantErr         bool
		expectedResults []common.GatewayPrefixInfo
	}{
		{
			name: "Success - Single IPv4",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
				AdvancedConfig: &model.SubnetAdvancedConfig{
					GatewayAddresses: []string{gatewayAddressIPv4},
				},
			},
			wantErr: false,
			expectedResults: []common.GatewayPrefixInfo{
				{Gateway: "10.0.0.1", Prefix: 26},
			},
		},
		{
			name: "Success - Dual Stack (IPv4 and IPv6)",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
				AdvancedConfig: &model.SubnetAdvancedConfig{
					GatewayAddresses: []string{gatewayAddressIPv4, gatewayAddressIPv6},
				},
			},
			wantErr: false,
			expectedResults: []common.GatewayPrefixInfo{
				{Gateway: "10.0.0.1", Prefix: 26},
				{Gateway: "2001:db8::1", Prefix: 64},
			},
		},
		{
			name: "NilAdvancedConfig",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
			},
			wantErr:         false,
			expectedResults: nil,
		},
		{
			name: "NoGatewayAddress",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
				AdvancedConfig: &model.SubnetAdvancedConfig{
					GatewayAddresses: []string{},
				},
			},
			wantErr:         false,
			expectedResults: nil,
		},
		{
			name: "InvalidIP",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
				AdvancedConfig: &model.SubnetAdvancedConfig{
					GatewayAddresses: []string{invalidGatewayAddress1},
				},
			},
			wantErr: true,
		},
		{
			name: "InvalidIP2",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
				AdvancedConfig: &model.SubnetAdvancedConfig{
					GatewayAddresses: []string{invalidGatewayAddress2},
				},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{
				Service: common.Service{
					NSXClient: &nsx.Client{
						SubnetStatusClient: &fakeSubnetStatusClient{},
					},
				},
			}
			results, err := service.getAllGatewayPrefixesFromNSXSubnet(&tt.nsxSubnet)
			if (err != nil) != tt.wantErr {
				t.Errorf("getAllGatewayPrefixesFromNSXSubnet() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil {
				assert.Equal(t, tt.expectedResults, results)
			}
		})
	}
}

func TestSubnetService_GetAllGatewayPrefixesFromNSXSubnetStatus(t *testing.T) {
	subnetId := "subnet-id-1"
	gatewayAddressIPv4 := "10.0.0.1/26"
	gatewayAddressIPv6 := "2001:db8::1/64"
	invalidGatewayAddress1 := "10.0.0.256"
	invalidGatewayAddress2 := "10.0.0.1/a"

	tests := []struct {
		name            string
		nsxSubnet       model.VpcSubnet
		prepareFunc     func() *gomonkey.Patches
		wantErr         bool
		expectedResults []common.GatewayPrefixInfo
	}{
		{
			name: "Success - Dual Stack Status",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
			},
			prepareFunc: func() *gomonkey.Patches {
				return gomonkey.ApplyFunc((*SubnetService).GetSubnetStatus, func(s *SubnetService, subnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
					return []model.VpcSubnetStatus{
						{GatewayAddress: &gatewayAddressIPv4},
						{GatewayAddress: &gatewayAddressIPv6},
					}, nil
				})
			},
			wantErr: false,
			expectedResults: []common.GatewayPrefixInfo{
				{Gateway: "10.0.0.1", Prefix: 26},
				{Gateway: "2001:db8::1", Prefix: 64},
			},
		},
		{
			name: "EmptyOrNilGatewayAddressInStatus",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
			},
			prepareFunc: func() *gomonkey.Patches {
				emptyStr := ""
				return gomonkey.ApplyFunc((*SubnetService).GetSubnetStatus, func(s *SubnetService, subnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
					return []model.VpcSubnetStatus{
						{GatewayAddress: &emptyStr},
					}, nil
				})
			},
			wantErr:         false,
			expectedResults: nil,
		},
		{
			name: "FailToGetSubnetStatus",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
			},
			prepareFunc: func() *gomonkey.Patches {
				return gomonkey.ApplyFunc((*SubnetService).GetSubnetStatus, func(s *SubnetService, subnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
					return nil, fmt.Errorf("API error")
				})
			},
			wantErr: true,
		},
		{
			name: "EmptyStatusList",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
			},
			prepareFunc: func() *gomonkey.Patches {
				return gomonkey.ApplyFunc((*SubnetService).GetSubnetStatus, func(s *SubnetService, subnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
					return []model.VpcSubnetStatus{}, nil
				})
			},
			wantErr:         false,
			expectedResults: nil,
		},
		{
			name: "InvalidIP",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
			},
			prepareFunc: func() *gomonkey.Patches {
				return gomonkey.ApplyFunc((*SubnetService).GetSubnetStatus, func(s *SubnetService, subnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
					return []model.VpcSubnetStatus{
						{GatewayAddress: &invalidGatewayAddress1},
					}, nil
				})
			},
			wantErr: true,
		},
		{
			name: "InvalidIP2",
			nsxSubnet: model.VpcSubnet{
				Id: &subnetId,
			},
			prepareFunc: func() *gomonkey.Patches {
				return gomonkey.ApplyFunc((*SubnetService).GetSubnetStatus, func(s *SubnetService, subnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
					return []model.VpcSubnetStatus{
						{GatewayAddress: &invalidGatewayAddress2},
					}, nil
				})
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{
				Service: common.Service{
					NSXClient: &nsx.Client{
						SubnetStatusClient: &fakeSubnetStatusClient{},
					},
				},
			}
			var patches *gomonkey.Patches
			if tt.prepareFunc != nil {
				patches = tt.prepareFunc()
				defer patches.Reset()
			}
			results, err := service.getAllGatewayPrefixesFromNSXSubnetStatus(&tt.nsxSubnet)
			if (err != nil) != tt.wantErr {
				t.Errorf("getAllGatewayPrefixesFromNSXSubnetStatus() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil {
				assert.Equal(t, tt.expectedResults, results)
			}
		})
	}
}

func TestSubnetService_GetAllGatewayPrefixesOfSubnet(t *testing.T) {
	subnetId := "subnet-id-1"
	nsxSubnet := &model.VpcSubnet{
		Id: &subnetId,
	}
	tests := []struct {
		name            string
		nsxSubnet       *model.VpcSubnet
		prepareFunc     func() *gomonkey.Patches
		wantErr         bool
		expectedResults []common.GatewayPrefixInfo
	}{
		{
			name:      "Success via Subnet",
			nsxSubnet: nsxSubnet,
			prepareFunc: func() *gomonkey.Patches {
				return gomonkey.ApplyPrivateMethod(reflect.TypeOf(&SubnetService{}), "getAllGatewayPrefixesFromNSXSubnet", func(s *SubnetService, subnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
					return []common.GatewayPrefixInfo{{Gateway: "10.0.0.1", Prefix: 26}}, nil
				})
			},
			wantErr: false,
			expectedResults: []common.GatewayPrefixInfo{
				{Gateway: "10.0.0.1", Prefix: 26},
			},
		},
		{
			name:      "Success via Status when Subnet returns empty list",
			nsxSubnet: nsxSubnet,
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(&SubnetService{}), "getAllGatewayPrefixesFromNSXSubnet", func(s *SubnetService, subnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
					return []common.GatewayPrefixInfo{}, nil
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(&SubnetService{}), "getAllGatewayPrefixesFromNSXSubnetStatus", func(s *SubnetService, subnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
					return []common.GatewayPrefixInfo{{Gateway: "2001:db8::1", Prefix: 64}}, nil
				})
				return patches
			},
			wantErr: false,
			expectedResults: []common.GatewayPrefixInfo{
				{Gateway: "2001:db8::1", Prefix: 64},
			},
		},
		{
			name:      "Success via Status when Subnet returns error",
			nsxSubnet: nsxSubnet,
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(&SubnetService{}), "getAllGatewayPrefixesFromNSXSubnet", func(s *SubnetService, subnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
					return nil, fmt.Errorf("subnet error")
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(&SubnetService{}), "getAllGatewayPrefixesFromNSXSubnetStatus", func(s *SubnetService, subnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
					return []common.GatewayPrefixInfo{{Gateway: "10.0.0.1", Prefix: 24}}, nil
				})
				return patches
			},
			wantErr: false,
			expectedResults: []common.GatewayPrefixInfo{
				{Gateway: "10.0.0.1", Prefix: 24},
			},
		},
		{
			name:      "FailBothMethods",
			nsxSubnet: nsxSubnet,
			prepareFunc: func() *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(&SubnetService{}), "getAllGatewayPrefixesFromNSXSubnet", func(s *SubnetService, subnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
					return nil, fmt.Errorf("subnet error")
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(&SubnetService{}), "getAllGatewayPrefixesFromNSXSubnetStatus", func(s *SubnetService, subnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
					return nil, fmt.Errorf("status error")
				})
				return patches
			},
			wantErr:         true,
			expectedResults: []common.GatewayPrefixInfo{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{
				Service: common.Service{
					NSXClient: &nsx.Client{
						SubnetStatusClient: &fakeSubnetStatusClient{},
					},
				},
			}
			var patches *gomonkey.Patches
			if tt.prepareFunc != nil {
				patches = tt.prepareFunc()
			}
			results, err := service.GetAllGatewayPrefixesOfSubnet(tt.nsxSubnet)
			if patches != nil {
				patches.Reset()
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("GetAllGatewayPrefixesOfSubnet() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil || !tt.wantErr {
				assert.Equal(t, tt.expectedResults, results)
			}
		})
	}
}

func TestSubnetService_GetAllGatewayPrefixesOfSubnet_Integration(t *testing.T) {
	subnetId := "integration-subnet-id"
	tests := []struct {
		name            string
		nsxSubnet       *model.VpcSubnet
		prepareFunc     func() *gomonkey.Patches
		wantErr         bool
		expectedResults []common.GatewayPrefixInfo
	}{
		{
			name: "L3 subnet with single gateway in AdvancedConfig returns directly",
			nsxSubnet: &model.VpcSubnet{
				Id: &subnetId,
				AdvancedConfig: &model.SubnetAdvancedConfig{
					GatewayAddresses: []string{"40.101.0.1/16"},
				},
			},
			wantErr: false,
			expectedResults: []common.GatewayPrefixInfo{
				{Gateway: "40.101.0.1", Prefix: 16},
			},
		},
		{
			name: "L3 subnet with dual stack gateways in AdvancedConfig returns both directly",
			nsxSubnet: &model.VpcSubnet{
				Id: &subnetId,
				AdvancedConfig: &model.SubnetAdvancedConfig{
					GatewayAddresses: []string{"40.101.0.1/16", "2001:db8::1/64"},
				},
			},
			wantErr: false,
			expectedResults: []common.GatewayPrefixInfo{
				{Gateway: "40.101.0.1", Prefix: 16},
				{Gateway: "2001:db8::1", Prefix: 64},
			},
		},
		{
			name: "L2 subnet with empty gateway falls through to status",
			nsxSubnet: &model.VpcSubnet{
				Id: &subnetId,
				AdvancedConfig: &model.SubnetAdvancedConfig{
					GatewayAddresses: []string{},
				},
			},
			prepareFunc: func() *gomonkey.Patches {
				return gomonkey.ApplyPrivateMethod(reflect.TypeOf(&SubnetService{}), "getAllGatewayPrefixesFromNSXSubnetStatus", func(s *SubnetService, nsxSubnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
					return []common.GatewayPrefixInfo{{Gateway: "10.0.0.1", Prefix: 16}}, nil
				})
			},
			wantErr: false,
			expectedResults: []common.GatewayPrefixInfo{
				{Gateway: "10.0.0.1", Prefix: 16},
			},
		},
		{
			name: "Both methods fail returns error",
			nsxSubnet: &model.VpcSubnet{
				Id: &subnetId,
				AdvancedConfig: &model.SubnetAdvancedConfig{
					GatewayAddresses: []string{},
				},
			},
			prepareFunc: func() *gomonkey.Patches {
				return gomonkey.ApplyPrivateMethod(reflect.TypeOf(&SubnetService{}), "getAllGatewayPrefixesFromNSXSubnetStatus", func(s *SubnetService, nsxSubnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
					return nil, fmt.Errorf("no status available")
				})
			},
			wantErr:         true,
			expectedResults: []common.GatewayPrefixInfo{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{
				Service: common.Service{
					NSXClient: &nsx.Client{
						SubnetStatusClient: &fakeSubnetStatusClient{},
					},
				},
			}
			var patches *gomonkey.Patches
			if tt.prepareFunc != nil {
				patches = tt.prepareFunc()
			}
			results, err := service.GetAllGatewayPrefixesOfSubnet(tt.nsxSubnet)
			if patches != nil {
				patches.Reset()
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("GetAllGatewayPrefixesOfSubnet() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil || !tt.wantErr {
				assert.Equal(t, tt.expectedResults, results)
			}
		})
	}
}

func TestMergeAddresses(t *testing.T) {
	tests := []struct {
		name     string
		existing []string
		building []string
		expected []string
	}{
		{
			name:     "IPv4 only",
			existing: []string{"172.26.0.1"},
			building: []string{"172.26.0.2"},
			expected: []string{"172.26.0.2"},
		},
		{
			name:     "IPv6 only",
			existing: []string{"2026:f206::1"},
			building: []string{"2026:f206::2"},
			expected: []string{"2026:f206::2"},
		},
		{
			name:     "CIDR gateway merge - building has IPv6 CIDR only",
			existing: []string{"172.26.0.65/27"},
			building: []string{"2026:f206:0:f::1/64"},
			expected: []string{"172.26.0.65/27", "2026:f206:0:f::1/64"},
		},
		{
			name:     "CIDR gateway merge - building has IPv4 CIDR only",
			existing: []string{"2026:f206:0:f::1/64"},
			building: []string{"172.26.0.65/27"},
			expected: []string{"172.26.0.65/27", "2026:f206:0:f::1/64"},
		},
		{
			name:     "Dual-stack mix - building has both IPv4 and IPv6",
			existing: []string{"172.26.0.1", "2026:f206::1"},
			building: []string{"172.26.0.2", "2026:f206::2"},
			expected: []string{"172.26.0.2", "2026:f206::2"},
		},
		{
			name:     "Existing dual-stack, building IPv4 only (retains existing IPv6)",
			existing: []string{"172.26.0.1", "2026:f206::1"},
			building: []string{"172.26.0.2"},
			expected: []string{"172.26.0.2", "2026:f206::1"},
		},
		{
			name:     "Existing dual-stack, building IPv6 only (retains existing IPv4)",
			existing: []string{"172.26.0.1", "2026:f206::1"},
			building: []string{"2026:f206::2"},
			expected: []string{"172.26.0.1", "2026:f206::2"},
		},
		{
			name:     "Empty existing and building",
			existing: []string{},
			building: []string{},
			expected: []string{},
		},
		{
			name:     "Empty existing, building has IPv4 and IPv6",
			existing: []string{},
			building: []string{"172.26.0.2", "2026:f206::2"},
			expected: []string{"172.26.0.2", "2026:f206::2"},
		},
		{
			name:     "Existing has IPv4 and IPv6, building empty (retains all existing)",
			existing: []string{"172.26.0.1", "2026:f206::1"},
			building: []string{},
			expected: []string{"172.26.0.1", "2026:f206::1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := mergeAddresses(tt.existing, tt.building)
			assert.ElementsMatch(t, tt.expected, result)
		})
	}
}

func TestSplitAddressesByIPType(t *testing.T) {
	tests := []struct {
		name       string
		addresses  []string
		expectedV4 []string
		expectedV6 []string
	}{
		{
			name:       "IPv4 and IPv6 mix",
			addresses:  []string{"10.0.0.1", "2001:db8::1", "192.168.1.0/24", "2001:db8:1::/64"},
			expectedV4: []string{"10.0.0.1", "192.168.1.0/24"},
			expectedV6: []string{"2001:db8::1", "2001:db8:1::/64"},
		},
		{
			name:       "IPv4 only",
			addresses:  []string{"10.0.0.1", "192.168.1.0/24"},
			expectedV4: []string{"10.0.0.1", "192.168.1.0/24"},
			expectedV6: nil,
		},
		{
			name:       "IPv6 only",
			addresses:  []string{"2001:db8::1", "2001:db8:1::/64"},
			expectedV4: nil,
			expectedV6: []string{"2001:db8::1", "2001:db8:1::/64"},
		},
		{
			name:       "Empty list",
			addresses:  []string{},
			expectedV4: nil,
			expectedV6: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v4, v6 := splitAddressesByIPType(tt.addresses)
			assert.Equal(t, tt.expectedV4, v4)
			assert.Equal(t, tt.expectedV6, v6)
		})
	}
}

func TestGetUpdatedSubnetSizesAndPrefixes(t *testing.T) {
	size32 := int64(32)
	size64 := int64(64)
	tests := []struct {
		name                string
		existingSubnet      *model.VpcSubnet
		newIpv4SubnetSize   *int64
		newIpv6PrefixLength *int64
		newIPType           v1alpha1.IPAddressType
		expectedSize        *int64
		expectedPrefix      *int64
	}{
		{
			name: "IPv4 to IPv4IPv6 transition - copies prefix, preserves size",
			existingSubnet: &model.VpcSubnet{
				IpAddressType:  common.String("IPV4"),
				Ipv4SubnetSize: &size32,
			},
			newIpv4SubnetSize:   nil,
			newIpv6PrefixLength: &size64,
			newIPType:           v1alpha1.IPAddressTypeIPv4IPv6,
			expectedSize:        &size32,
			expectedPrefix:      &size64,
		},
		{
			name: "IPv6 to IPv4IPv6 transition - copies size, preserves prefix",
			existingSubnet: &model.VpcSubnet{
				IpAddressType:    common.String("IPV6"),
				Ipv6PrefixLength: &size64,
			},
			newIpv4SubnetSize:   &size32,
			newIpv6PrefixLength: nil,
			newIPType:           v1alpha1.IPAddressTypeIPv4IPv6,
			expectedSize:        &size32,
			expectedPrefix:      &size64,
		},
		{
			name: "No transition - preserves both",
			existingSubnet: &model.VpcSubnet{
				IpAddressType:    common.String("IPV4"),
				Ipv4SubnetSize:   &size32,
				Ipv6PrefixLength: nil,
			},
			newIpv4SubnetSize:   &size64,
			newIpv6PrefixLength: &size64,
			newIPType:           v1alpha1.IPAddressTypeIPv4,
			expectedSize:        &size32,
			expectedPrefix:      nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			size, prefix := getUpdatedSubnetSizesAndPrefixes(tt.existingSubnet, tt.newIpv4SubnetSize, tt.newIpv6PrefixLength, tt.newIPType)
			assert.Equal(t, tt.expectedSize, size)
			assert.Equal(t, tt.expectedPrefix, prefix)
		})
	}
}

type fakePortSettingsClient struct {
	list func(string, string, string, string, *string) (model.VpcSubnetPortSettingListResult, error)
}

func (fakePortSettingsClient) Delete(_ string, _ string, _ string, _ string, _ string) error {
	return nil
}

func (fakePortSettingsClient) Get(_ string, _ string, _ string, _ string, _ string) (model.VpcSubnetPortSetting, error) {
	return model.VpcSubnetPortSetting{}, nil
}

func (c fakePortSettingsClient) List(orgID string, projectID string, vpcID string, subnetID string, cursor *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.VpcSubnetPortSettingListResult, error) {
	if c.list != nil {
		return c.list(orgID, projectID, vpcID, subnetID, cursor)
	}
	psID := "ps-test"
	return model.VpcSubnetPortSettingListResult{
		Results: []model.VpcSubnetPortSetting{
			{Id: &psID},
		},
	}, nil
}

func (fakePortSettingsClient) Patch(_ string, _ string, _ string, _ string, _ string, _ model.VpcSubnetPortSetting) error {
	return nil
}

func (fakePortSettingsClient) Update(_ string, _ string, _ string, _ string, _ string, _ model.VpcSubnetPortSetting) (model.VpcSubnetPortSetting, error) {
	return model.VpcSubnetPortSetting{}, nil
}

func TestListPortSettingsByAssociatedResource(t *testing.T) {
	service := &SubnetService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				PortSettingsClient: &fakePortSettingsClient{},
			},
		},
	}

	// Valid associatedResource: projectID:vpcID:subnetID
	results, err := service.ListPortSettingsByAssociatedResource("proj-1:vpc-1:subnet-1")
	assert.NoError(t, err)
	assert.Len(t, results, 1)
	assert.Equal(t, "ps-test", *results[0].Id)

	// Invalid associatedResource
	_, err = service.ListPortSettingsByAssociatedResource("invalid-resource")
	assert.Error(t, err)

	// Nil PortSettingsClient
	nilClientService := &SubnetService{
		Service: common.Service{
			NSXClient: &nsx.Client{},
		},
	}
	_, err = nilClientService.ListPortSettingsByAssociatedResource("proj-1:vpc-1:subnet-1")
	assert.Error(t, err)
}

func TestListPortSettingsByAssociatedResourcePagination(t *testing.T) {
	first := model.VpcSubnetPortSetting{Id: common.String("ps-first")}
	second := model.VpcSubnetPortSetting{Id: common.String("ps-second")}
	listErr := errors.New("failed to list PortSettings")
	notFoundCode := int64(404)
	notFoundMessage := "PortSetting was not found"
	notFoundErr := apierrors.NewNotFound()
	notFoundErr.Data = data.NewStructValue("test", map[string]data.DataValue{
		"error_code":    data.NewIntegerValue(notFoundCode),
		"error_message": data.NewStringValue(notFoundMessage),
	})
	timedOutCode := int64(408)
	timedOutMessage := "PortSettings request timed out"
	timedOutErr := apierrors.NewTimedOut()
	timedOutErr.Data = data.NewStructValue("test", map[string]data.DataValue{
		"error_code":    data.NewIntegerValue(timedOutCode),
		"error_message": data.NewStringValue(timedOutMessage),
	})
	type page struct {
		cursor *string
		result model.VpcSubnetPortSettingListResult
		err    error
	}
	tests := []struct {
		name         string
		pages        []page
		want         []model.VpcSubnetPortSetting
		wantErr      error
		wantErrType  apierrors.ErrorTypeEnum
		wantAPIError *model.ApiError
		errText      string
	}{
		{
			name: "all pages are returned in order",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{first}, Cursor: common.String("next")}},
				{cursor: common.String("next"), result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{second}}},
			},
			want: []model.VpcSubnetPortSetting{first, second},
		},
		{
			name: "empty cursor ends pagination",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{first}, Cursor: common.String("")}},
			},
			want: []model.VpcSubnetPortSetting{first},
		},
		{
			name: "nil cursor ends empty pagination",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{}},
			},
		},
		{
			name: "empty intermediate page continues pagination",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{Cursor: common.String("next")}},
				{cursor: common.String("next"), result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{second}}},
			},
			want: []model.VpcSubnetPortSetting{second},
		},
		{
			name: "first page failure returns no results",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{first}}, err: listErr},
			},
			wantErr: listErr,
		},
		{
			name: "second page failure discards partial results",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{first}, Cursor: common.String("next")}},
				{cursor: common.String("next"), result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{second}}, err: listErr},
			},
			wantErr: listErr,
		},
		{
			name: "SDK NotFound with data is converted",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{first}}, err: *notFoundErr},
			},
			wantErrType:  apierrors.ErrorType_NOT_FOUND,
			wantAPIError: &model.ApiError{ErrorCode: &notFoundCode, ErrorMessage: &notFoundMessage},
		},
		{
			name: "second page SDK NotFound is converted and discards partial results",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{first}, Cursor: common.String("next")}},
				{cursor: common.String("next"), err: *notFoundErr},
			},
			wantErrType:  apierrors.ErrorType_NOT_FOUND,
			wantAPIError: &model.ApiError{ErrorCode: &notFoundCode, ErrorMessage: &notFoundMessage},
		},
		{
			name: "SDK TimedOut with data is converted",
			pages: []page{
				{err: *timedOutErr},
			},
			wantErrType:  apierrors.ErrorType_TIMED_OUT,
			wantAPIError: &model.ApiError{ErrorCode: &timedOutCode, ErrorMessage: &timedOutMessage},
		},
		{
			name: "second page SDK TimedOut is converted and discards partial results",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{first}, Cursor: common.String("next")}},
				{cursor: common.String("next"), err: *timedOutErr},
			},
			wantErrType:  apierrors.ErrorType_TIMED_OUT,
			wantAPIError: &model.ApiError{ErrorCode: &timedOutCode, ErrorMessage: &timedOutMessage},
		},
		{
			name: "repeated cursor discards partial results",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{first}, Cursor: common.String("next")}},
				{cursor: common.String("next"), result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{second}, Cursor: common.String("next")}},
			},
			errText: "repeated PortSettings pagination cursor",
		},
		{
			name: "cursor cycle discards partial results",
			pages: []page{
				{result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{first}, Cursor: common.String("next")}},
				{cursor: common.String("next"), result: model.VpcSubnetPortSettingListResult{Cursor: common.String("last")}},
				{cursor: common.String("last"), result: model.VpcSubnetPortSettingListResult{Results: []model.VpcSubnetPortSetting{second}, Cursor: common.String("next")}},
			},
			errText: "repeated PortSettings pagination cursor",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			service := &SubnetService{
				Service: common.Service{
					NSXClient: &nsx.Client{
						PortSettingsClient: &fakePortSettingsClient{
							list: func(orgID, projectID, vpcID, subnetID string, cursor *string) (model.VpcSubnetPortSettingListResult, error) {
								require.Less(t, calls, len(tt.pages), "unexpected extra page request")
								assert.Equal(t, "default", orgID)
								assert.Equal(t, "proj-1", projectID)
								assert.Equal(t, "vpc-1", vpcID)
								assert.Equal(t, "subnet-1", subnetID)
								page := tt.pages[calls]
								assert.Equal(t, page.cursor, cursor)
								calls++
								return page.result, page.err
							},
						},
					},
				},
			}
			results, err := service.ListPortSettingsByAssociatedResource("proj-1:vpc-1:subnet-1")
			assert.Equal(t, len(tt.pages), calls)
			if tt.wantErrType != "" {
				var convertedErr *nsxutil.NSXApiError
				require.ErrorAs(t, err, &convertedErr)
				assert.Equal(t, tt.wantErrType, convertedErr.Type())
				assert.Equal(t, tt.wantAPIError, convertedErr.ApiError)
				assert.Nil(t, results, "failed pagination must not return a partial snapshot")
			} else if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Same(t, tt.wantErr, err, "ordinary errors must be returned unchanged")
				assert.Nil(t, results, "failed pagination must not return a partial snapshot")
			} else if tt.errText != "" {
				require.ErrorContains(t, err, tt.errText)
				assert.Nil(t, results, "invalid pagination must not return a partial snapshot")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.want, results)
			}
		})
	}
}

type capacityResetRecorder struct {
	pkgmock.MockSubnetPortServiceProvider
	paths []string
}

func (s *capacityResetRecorder) ResetSubnetTotalIP(path string) {
	s.paths = append(s.paths, path)
}

func TestCreateOrUpdateSubnet_PoolRangeCapacityReset(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		oldRanges, newRanges                 []string
		creating, fail, unchanged, wantReset bool
		changeDescription                    bool
	}{
		{name: "expand", oldRanges: []string{"172.26.0.17-172.26.0.20"}, newRanges: []string{"172.26.0.17-172.26.0.20", "172.26.0.21-172.26.0.22"}, wantReset: true},
		{name: "shrink", oldRanges: []string{"172.26.0.17-172.26.0.22"}, newRanges: []string{"172.26.0.17-172.26.0.20"}, wantReset: true},
		{name: "clear", oldRanges: []string{"172.26.0.17-172.26.0.20"}, wantReset: true},
		{name: "add", newRanges: []string{"172.26.0.17-172.26.0.20"}, wantReset: true},
		{name: "description only", oldRanges: []string{"a", "b"}, newRanges: []string{"a", "b"}, changeDescription: true},
		{name: "reordered", oldRanges: []string{"a", "b"}, newRanges: []string{"b", "a"}},
		{name: "nil and empty", newRanges: []string{}},
		{name: "unchanged", oldRanges: []string{"a"}, newRanges: []string{"a"}, unchanged: true},
		{name: "create", creating: true, newRanges: []string{"a"}},
		{name: "failed update", oldRanges: []string{"a"}, newRanges: []string{"b"}, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ports := &capacityResetRecorder{}
			service := &SubnetService{SubnetStore: buildSubnetStore(), SubnetPortService: ports}
			cr := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{UID: "subnet-uid"}}
			cr.Status.Conditions = []v1alpha1.Condition{{Type: v1alpha1.Ready, Status: corev1.ConditionTrue}}
			makeSubnet := func(ranges []string) *model.VpcSubnet {
				return &model.VpcSubnet{
					Id: common.String("subnet-id"), DisplayName: common.String("subnet"), Path: common.String("subnet-path"),
					ParentPath:     common.String("/orgs/default/projects/default/vpcs/vpc"),
					Tags:           []model.Tag{{Scope: common.String(common.TagScopeSubnetCRUID), Tag: common.String(string(cr.UID))}},
					AdvancedConfig: &model.SubnetAdvancedConfig{StaticIpAllocation: &model.StaticIpAllocation{Enabled: common.Bool(true), PoolRanges: ranges}},
				}
			}
			if !tc.creating {
				require.NoError(t, service.SubnetStore.Apply(makeSubnet(tc.oldRanges)))
			}
			built := makeSubnet(tc.newRanges)
			if tc.changeDescription {
				built.Description = common.String("updated description")
			}
			patches := gomonkey.ApplyFunc((*SubnetService).buildSubnet, func(_ *SubnetService, _ client.Object, _ []model.Tag, _ []string, _ ...*common.VPCResourceInfo) (*model.VpcSubnet, error) {
				return built, nil
			})
			defer patches.Reset()
			writes := 0
			patches.ApplyFunc((*SubnetService).createOrUpdateSubnet, func(_ *SubnetService, _ client.Object, subnet *model.VpcSubnet, _ *common.VPCResourceInfo, _ bool) (*model.VpcSubnet, error) {
				require.Empty(t, ports.paths, "capacity must not be reset before the NSX update succeeds")
				writes++
				if tc.fail {
					return nil, errors.New("update failed")
				}
				return subnet, nil
			})
			_, err := service.CreateOrUpdateSubnet(cr, common.VPCResourceInfo{}, nil)
			if tc.fail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tc.unchanged {
				require.Zero(t, writes)
			} else {
				require.Equal(t, 1, writes)
			}
			if tc.wantReset {
				require.Equal(t, []string{"subnet-path"}, ports.paths)
			} else {
				require.Empty(t, ports.paths)
			}
		})
	}
}

func TestSubnetService_IPBlockPathsToNames(t *testing.T) {
	service := &SubnetService{}
	tests := []struct {
		name     string
		paths    []string
		expected []string
	}{
		{
			name:     "empty paths",
			paths:    nil,
			expected: nil,
		},
		{
			name:     "empty slice",
			paths:    []string{},
			expected: nil,
		},
		{
			name: "infra and project ip blocks",
			paths: []string{
				"/infra/ip-blocks/ext-block-1",
				"/orgs/default/projects/proj-1/infra/ip-blocks/proj-block-1",
			},
			expected: []string{
				":ext-block-1",
				"proj-block-1",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := service.IPBlockPathsToNames(tt.paths)
			assert.Equal(t, tt.expected, res)
		})
	}
}

func TestSharedSubnetResourceMapLifecycle(t *testing.T) {
	resource := "project:vpc:shared"
	first := types.NamespacedName{Namespace: "team-a", Name: "shared"}
	second := types.NamespacedName{Namespace: "team-b", Name: "shared"}
	tests := []struct {
		name     string
		remove   []types.NamespacedName
		expected sets.Set[types.NamespacedName]
	}{
		{"share across namespaces and deduplicate", nil, sets.New(first, second)},
		{"remove one namespace preserves the other", []types.NamespacedName{first}, sets.New(second)},
		{"remove absent reference is harmless", []types.NamespacedName{first, first}, sets.New(second)},
		{"remove final reference removes resource", []types.NamespacedName{first, second}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SubnetService{SharedSubnetData: SharedSubnetData{
				SharedSubnetResourceMap: make(map[string]sets.Set[types.NamespacedName]),
			}}
			service.AddSharedSubnetToResourceMap(resource, first)
			service.AddSharedSubnetToResourceMap(resource, second)
			service.AddSharedSubnetToResourceMap(resource, first)
			service.RemoveSharedSubnetFromResourceMap("missing", second)
			for _, name := range tt.remove {
				service.RemoveSharedSubnetFromResourceMap(resource, name)
			}
			require.Equal(t, tt.expected, service.SharedSubnetResourceMap[resource])
			if tt.expected == nil {
				require.Empty(t, service.SharedSubnetResourceMap)
			}
		})
	}
}

func TestSortSubnetInfoList(t *testing.T) {
	// The sort is lexicographic: it only needs to be deterministic, not numeric.
	tests := []struct {
		name     string
		input    []v1alpha1.SubnetInfo
		expected []v1alpha1.SubnetInfo
	}{
		{
			name: "sorts by network addresses",
			input: []v1alpha1.SubnetInfo{
				{NetworkAddresses: []string{"172.20.20.96/27"}, GatewayAddresses: []string{"172.20.20.97/27"}},
				{NetworkAddresses: []string{"172.20.20.128/27"}, GatewayAddresses: []string{"172.20.20.129/27"}},
			},
			expected: []v1alpha1.SubnetInfo{
				{NetworkAddresses: []string{"172.20.20.128/27"}, GatewayAddresses: []string{"172.20.20.129/27"}},
				{NetworkAddresses: []string{"172.20.20.96/27"}, GatewayAddresses: []string{"172.20.20.97/27"}},
			},
		},
		{
			name: "already sorted list stays unchanged",
			input: []v1alpha1.SubnetInfo{
				{NetworkAddresses: []string{"172.20.20.128/27"}},
				{NetworkAddresses: []string{"172.20.20.96/27"}},
			},
			expected: []v1alpha1.SubnetInfo{
				{NetworkAddresses: []string{"172.20.20.128/27"}},
				{NetworkAddresses: []string{"172.20.20.96/27"}},
			},
		},
		{
			name: "falls back to gateway addresses on equal network addresses",
			input: []v1alpha1.SubnetInfo{
				{NetworkAddresses: []string{"172.20.20.96/27"}, GatewayAddresses: []string{"172.20.20.99/27"}},
				{NetworkAddresses: []string{"172.20.20.96/27"}, GatewayAddresses: []string{"172.20.20.97/27"}},
			},
			expected: []v1alpha1.SubnetInfo{
				{NetworkAddresses: []string{"172.20.20.96/27"}, GatewayAddresses: []string{"172.20.20.97/27"}},
				{NetworkAddresses: []string{"172.20.20.96/27"}, GatewayAddresses: []string{"172.20.20.99/27"}},
			},
		},
		{
			name:     "nil list stays nil",
			input:    nil,
			expected: nil,
		},
		{
			name: "single element list stays unchanged",
			input: []v1alpha1.SubnetInfo{
				{NetworkAddresses: []string{"172.20.20.96/27"}},
			},
			expected: []v1alpha1.SubnetInfo{
				{NetworkAddresses: []string{"172.20.20.96/27"}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sortSubnetInfoList(tt.input)
			assert.Equal(t, tt.expected, tt.input)
		})
	}
}
