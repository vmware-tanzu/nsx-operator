package subnetbinding

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	orgroot_mocks "github.com/vmware-tanzu/nsx-operator/pkg/mock/orgrootclient"
	search_mocks "github.com/vmware-tanzu/nsx-operator/pkg/mock/searchclient"
	bindingmap_mocks "github.com/vmware-tanzu/nsx-operator/pkg/mock/subnetconnectionbindingmapclient"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vlanpool"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

var (
	createdBM1 = &model.SubnetConnectionBindingMap{
		Id:             String(bm1ID),
		DisplayName:    String("binding1"),
		SubnetPath:     String(parentSubnetPath1),
		ParentPath:     String(childSubnetPath1),
		Path:           String(fmt.Sprintf("%s/subnet-connection-binding-maps/%s", childSubnetPath1, bm1ID)),
		VlanTrafficTag: Int64(201),
		ResourceType:   String(ResourceTypeSubnetConnectionBindingMap),
		Tags: []model.Tag{
			{
				Scope: String(common.TagScopeCluster),
				Tag:   String("fake_cluster"),
			},
			{
				Scope: String(common.TagScopeVersion),
				Tag:   String("1.0.0"),
			},
			{
				Scope: String(common.TagScopeNamespace),
				Tag:   String("default"),
			},
			{
				Scope: String(common.TagScopeSubnetBindingCRName),
				Tag:   String("binding1"),
			},
			{
				Scope: String(common.TagScopeSubnetBindingCRUID),
				Tag:   String("uuid-binding1"),
			},
		},
	}
	createdBM2 = &model.SubnetConnectionBindingMap{
		Id:             String(bm2ID),
		DisplayName:    String("binding1"),
		SubnetPath:     String(parentSubnetPath2),
		ParentPath:     String(childSubnetPath1),
		Path:           String(fmt.Sprintf("%s/subnet-connection-binding-maps/%s", childSubnetPath1, bm2ID)),
		VlanTrafficTag: Int64(201),
		ResourceType:   String(ResourceTypeSubnetConnectionBindingMap),
		Tags: []model.Tag{
			{
				Scope: String(common.TagScopeCluster),
				Tag:   String("fake_cluster"),
			},
			{
				Scope: String(common.TagScopeVersion),
				Tag:   String("1.0.0"),
			},
			{
				Scope: String(common.TagScopeNamespace),
				Tag:   String("default"),
			},
			{
				Scope: String(common.TagScopeSubnetBindingCRName),
				Tag:   String("binding1"),
			},
			{
				Scope: String(common.TagScopeSubnetBindingCRUID),
				Tag:   String("uuid-binding1"),
			},
		},
	}
)

func TestGetCRNameBySubnetConnectionBindingMap(t *testing.T) {
	svc := mockService()
	crName := svc.GetSubnetConnectionBindingMapCRName(bindingMap1)
	require.Equal(t, "binding1", crName)
	crName = svc.GetSubnetConnectionBindingMapCRName(nil)
	require.Equal(t, "", crName)
	crName = svc.GetSubnetConnectionBindingMapCRName(&model.SubnetConnectionBindingMap{
		Id:             String(bm1ID),
		DisplayName:    String("binding1"),
		SubnetPath:     String(parentSubnetPath1),
		VlanTrafficTag: Int64(201)})
	require.Equal(t, "", crName)
}

func TestGetSubnetConnectionBindingMapCRsBySubnet(t *testing.T) {
	svc := mockService()
	svc.BindingStore = SetupStore()

	// Case: SubnetConnectionBindingMap does not exist.
	svc.BindingStore.Apply(nil)
	gotBMs := svc.GetSubnetConnectionBindingMapCRsBySubnet(parentSubnet1)
	require.Equal(t, 0, len(gotBMs))
	gotBMs = svc.GetSubnetConnectionBindingMapCRsBySubnet(childSubnet)
	require.Equal(t, 0, len(gotBMs))

	// Case: tags are missing on NSX SubnetConnectionBindingMap
	svc.BindingStore.Apply(incompleteBindingMap)
	gotBMs1 := svc.GetSubnetConnectionBindingMapCRsBySubnet(parentSubnet1)
	require.Equal(t, 0, len(gotBMs1))

	// Case: success.
	bindingMaps := svc.buildSubnetBindings(binding1, 201, []string{*parentSubnet1.Path})
	require.Equal(t, 1, len(bindingMaps))
	bm := bindingMaps[0]
	bm.ParentPath = childSubnet.Path
	bm.Path = String(fmt.Sprintf("%s/subnet-connection-binding-maps/%s", *bm.ParentPath, *bm.Id))
	svc.BindingStore.Apply(bm)

	gotBMs1 = svc.GetSubnetConnectionBindingMapCRsBySubnet(parentSubnet1)
	require.Equal(t, 1, len(gotBMs1))
	gotBinding := gotBMs1[0]
	assert.Equal(t, binding1.UID, gotBinding.UID)
	assert.Equal(t, binding1.Namespace, gotBinding.Namespace)
	assert.Equal(t, binding1.Name, gotBinding.Name)

	gotBMs2 := svc.GetSubnetConnectionBindingMapCRsBySubnet(childSubnet)
	require.Equal(t, 1, len(gotBMs1))
	gotBinding2 := gotBMs2[0]
	assert.Equal(t, gotBinding, gotBinding2)
}

func TestListSubnetConnectionBindingMapCRUIDsInStore(t *testing.T) {
	svc := mockService()
	svc.BindingStore = SetupStore()

	// Case: SubnetConnectionBindingMap with incomplete tags in store.
	svc.BindingStore.Apply(incompleteBindingMap)
	crIDs := svc.ListSubnetConnectionBindingMapCRUIDsInStore()
	require.Equal(t, 0, crIDs.Len())

	// Case: success
	bm := svc.buildSubnetBindings(binding1, 201, []string{*parentSubnet1.Path})[0]
	bm.ParentPath = String(childSubnetPath1)
	bm.Path = String(fmt.Sprintf("%s/subnet-connection-binding-maps/%s", *bm.ParentPath, *bm.Id))
	bm2 := svc.buildSubnetBindings(binding2, 202, []string{*parentSubnet2.Path})[0]
	bm2.ParentPath = String(childSubnetPath2)
	bm2.Path = String(fmt.Sprintf("%s/subnet-connection-binding-maps/%s", *bm2.ParentPath, *bm2.Id))
	svc.BindingStore.Apply(bm)
	svc.BindingStore.Apply(bm2)
	crIDs = svc.ListSubnetConnectionBindingMapCRUIDsInStore()
	require.Equal(t, 2, crIDs.Len())
	assert.ElementsMatch(t, []string{"uuid-binding1", "uuid-binding2"}, crIDs.UnsortedList())
}

func TestBranchBindingMapWithoutAssociationInNSXResponse(t *testing.T) {
	ctrl := gomock.NewController(t)
	orgRootClient := orgroot_mocks.NewMockOrgRootClient(ctrl)
	bindingMapClient := bindingmap_mocks.NewMockSubnetConnectionBindingMapsClient(ctrl)
	svc := mockService()
	svc.NSXClient = &nsx.Client{
		OrgRootClient:                     orgRootClient,
		SubnetConnectionBindingMapsClient: bindingMapClient,
	}
	svc.BindingStore = SetupStore()
	svc.builder, _ = common.PolicyPathVpcSubnetConnectionBindingMap.NewPolicyTreeBuilder()

	binding := binding1.DeepCopy()
	binding.Spec.SubnetAssociation = v1alpha1.SubnetAssociationBranch
	binding.Spec.SubnetName = "trunk"
	binding.Spec.TargetSubnetName = "branch"
	binding.Spec.TargetSubnetSetName = ""
	response := *createdBM1
	requested := response
	requested.SubnetAssociation = String(model.SubnetConnectionBindingMap_SUBNET_ASSOCIATION_BRANCH)
	orgRootClient.EXPECT().Patch(gomock.Any(), &enforceRevisionCheckParam).Return(nil)
	bindingMapClient.EXPECT().List("default", "default", "vpc1", "subnet1", nil, nil, nil, nil, nil, nil, nil).
		Return(model.SubnetConnectionBindingMapListResult{Results: []model.SubnetConnectionBindingMap{response}}, nil)

	assertBranchIndexes := func() {
		t.Helper()
		require.Len(t, svc.BindingStore.GetBindingsByParentSubnet(*response.ParentPath), 1)
		require.Len(t, svc.BindingStore.GetBindingsByChildSubnet(*response.SubnetPath), 1)
		require.Empty(t, svc.BindingStore.GetBindingsByChildSubnet(*response.ParentPath))
	}
	require.NoError(t, svc.Apply(*response.ParentPath, []*model.SubnetConnectionBindingMap{&requested}))
	assertBranchIndexes()

	// Simulate store initialization from NSX after a restart. A legacy Trunk
	// also omits the field and must keep the default indexes.
	patches := gomonkey.ApplyMethodFunc(&nsx.Client{}, "NSXCheckVersion", func(feature int) bool { return true })
	defer patches.Reset()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(binding).Build()
	svc.BindingStore = SetupStore()
	require.NoError(t, svc.BindingStore.Add(&response))
	trunk := &model.SubnetConnectionBindingMap{
		Id: String("legacy-trunk"), ParentPath: String(childSubnetPath2), SubnetPath: String(parentSubnetPath2),
	}
	require.NoError(t, svc.BindingStore.Add(trunk))
	require.NoError(t, svc.RestoreBindingMapAssociations(context.Background(), reader))
	assertBranchIndexes()
	require.Equal(t, []*model.SubnetConnectionBindingMap{trunk}, svc.BindingStore.GetBindingsByChildSubnet(childSubnetPath2))
	require.Nil(t, response.SubnetAssociation)
}

func TestInitializeService(t *testing.T) {
	ctrl := gomock.NewController(t)
	fakeQueryClient := search_mocks.NewMockQueryClient(ctrl)
	commonService := common.Service{
		NSXClient: &nsx.Client{
			QueryClient: fakeQueryClient,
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

	for _, tc := range []struct {
		name            string
		prepareFunc     func()
		expErrString    string
		expCountInStore int
	}{
		{
			name: "Failed to search SubnetConnectionBindingMaps",
			prepareFunc: func() {
				fakeQueryClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(model.SearchResponse{}, fmt.Errorf("NSX access error"))
			},
			expErrString: "NSX access error",
		}, {
			name: "Success to search SubnetConnectionBindingMaps",
			prepareFunc: func() {
				fakeQueryClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(model.SearchResponse{}, nil)
			},
			expErrString: "",
		}, {
			name: "Multiple SubnetConnectionBindingMaps are searched",
			prepareFunc: func() {
				cursor := "1"
				resultCount := int64(1)
				dv, _ := common.NewConverter().ConvertToVapi(createdBM1, model.SubnetConnectionBindingMapBindingType())
				fakeQueryClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
					Return(model.SearchResponse{
						ResultCount: &resultCount,
						Results:     []*data.StructValue{dv.(*data.StructValue)},
						Cursor:      &cursor,
					}, nil)
			},
			expErrString:    "",
			expCountInStore: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.prepareFunc()
			svc, err := InitializeService(commonService)
			if tc.expErrString != "" {
				require.EqualError(t, err, tc.expErrString)
			} else {
				require.Nil(t, err)
				values := svc.BindingStore.List()
				assert.Equal(t, tc.expCountInStore, len(values))
			}
		})
	}
}

func TestCreateOrUpdateSubnetConnectionBindingMap(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockOrgRootClient := orgroot_mocks.NewMockOrgRootClient(ctrl)
	mockSubnetBindingClient := bindingmap_mocks.NewMockSubnetConnectionBindingMapsClient(ctrl)

	// Simulate NSX >= 9.2.0 where the subnet_association field is supported, so
	// the builder defaults SubnetAssociation to TRUNK for CRs that do not set it.
	patches := gomonkey.ApplyMethodFunc(&nsx.Client{}, "NSXCheckVersion", func(feature int) bool { return true })
	defer patches.Reset()

	oriBM2 := *bindingMap2
	oriBM2.Path = String(fmt.Sprintf("%s/subnet-connection-binding-maps/%s", *childSubnet.Path, *oriBM2.Id))
	oriBM2.VlanTrafficTag = Int64(200)

	expAddBM := *bindingMap2
	expAddBM.ResourceType = String(ResourceTypeSubnetConnectionBindingMap)
	expDelBM := *createdBM1
	expDelBM.MarkedForDelete = Bool(true)

	for _, tc := range []struct {
		name                  string
		prepareFunc           func()
		existingBindingMaps   []*model.SubnetConnectionBindingMap
		expErr                string
		expBindingMapsInStore []*model.SubnetConnectionBindingMap
	}{
		{
			name: "success to create new",
			prepareFunc: func() {
				count := int64(1)
				orgConfig := map[string]map[string]map[string]map[string][]*model.SubnetConnectionBindingMap{
					"default": {
						"default": {
							"vpc1": {
								"subnet1": []*model.SubnetConnectionBindingMap{
									&expAddBM,
								},
							},
						},
					}}
				expOrg, _ := wrapOrgRoot(orgConfig)
				mockOrgRootClient.EXPECT().Patch(&orgRootMatcher{expOrg}, &enforceRevisionCheckParam).Return(nil)
				mockSubnetBindingClient.EXPECT().List("default", "default", "vpc1", "subnet1", nil, nil, nil, nil, nil, nil, nil).
					Return(model.SubnetConnectionBindingMapListResult{
						ResultCount: &count,
						Results: []model.SubnetConnectionBindingMap{
							*createdBM2,
						},
					}, nil)
			},
			existingBindingMaps:   []*model.SubnetConnectionBindingMap{},
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{createdBM2},
		}, {
			name: "success to update existing ones and delete stale ones",
			prepareFunc: func() {
				count := int64(1)
				orgConfig := map[string]map[string]map[string]map[string][]*model.SubnetConnectionBindingMap{
					"default": {
						"default": {
							"vpc1": {
								"subnet1": []*model.SubnetConnectionBindingMap{
									&expAddBM,
									&expDelBM,
								},
							},
						},
					}}
				expOrg, _ := wrapOrgRoot(orgConfig)
				mockOrgRootClient.EXPECT().Patch(&orgRootMatcher{expOrg}, &enforceRevisionCheckParam).Return(nil)
				mockSubnetBindingClient.EXPECT().List("default", "default", "vpc1", "subnet1", nil, nil, nil, nil, nil, nil, nil).
					Return(model.SubnetConnectionBindingMapListResult{
						ResultCount: &count,
						Results: []model.SubnetConnectionBindingMap{
							*createdBM2,
						},
					}, nil)
			},
			existingBindingMaps:   []*model.SubnetConnectionBindingMap{createdBM1, &oriBM2},
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{createdBM2},
		}, {
			name: "failed to patch org root",
			prepareFunc: func() {
				mockOrgRootClient.EXPECT().Patch(gomock.Any(), &enforceRevisionCheckParam).Return(fmt.Errorf("fake-error"))
			},
			expErr:                "fake-error",
			existingBindingMaps:   []*model.SubnetConnectionBindingMap{createdBM1, &oriBM2},
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{createdBM1, &oriBM2},
		}, {
			name: "failed to list from NSX",
			prepareFunc: func() {
				mockOrgRootClient.EXPECT().Patch(gomock.Any(), &enforceRevisionCheckParam).Return(nil)
				mockSubnetBindingClient.EXPECT().List("default", "default", "vpc1", "subnet1", nil, nil, nil, nil, nil, nil, nil).
					Return(model.SubnetConnectionBindingMapListResult{}, nsxutil.NewNSXApiError(&model.ApiError{ErrorMessage: String("fake-error")}, stderrors.ErrorType_ERROR))
			},
			expErr:                "nsx error code: 0, message: fake-error",
			existingBindingMaps:   []*model.SubnetConnectionBindingMap{createdBM1, &oriBM2},
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{&oriBM2},
		}, {
			name: "missing binding map in NSX",
			prepareFunc: func() {
				count0 := int64(0)
				count1 := int64(1)
				mockOrgRootClient.EXPECT().Patch(gomock.Any(), &enforceRevisionCheckParam).Return(nil)
				gomock.InOrder(
					mockSubnetBindingClient.EXPECT().List("default", "default", "vpc1", "subnet1", nil, nil, nil, nil, nil, nil, nil).
						Return(model.SubnetConnectionBindingMapListResult{
							ResultCount: &count0,
							Results:     []model.SubnetConnectionBindingMap{},
						}, nil),
					mockSubnetBindingClient.EXPECT().List("default", "default", "vpc1", "subnet1", nil, nil, nil, nil, nil, nil, nil).
						Return(model.SubnetConnectionBindingMapListResult{
							ResultCount: &count1,
							Results: []model.SubnetConnectionBindingMap{
								*createdBM2,
							},
						}, nil),
				)
			},
			expErr:                "",
			existingBindingMaps:   []*model.SubnetConnectionBindingMap{createdBM1, &oriBM2},
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{createdBM2},
		}, {
			name: "no change, skip NSX patch",
			prepareFunc: func() {
				// No Patch/List expectations: any NSX call fails the test, proving
				// Apply is skipped when nothing needs to be created, updated or deleted.
			},
			existingBindingMaps:   []*model.SubnetConnectionBindingMap{createdBM2},
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{createdBM2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &BindingService{
				Service: common.Service{
					NSXClient: &nsx.Client{
						OrgRootClient:                     mockOrgRootClient,
						SubnetConnectionBindingMapsClient: mockSubnetBindingClient,
					},
					NSXConfig: &config.NSXOperatorConfig{
						CoeConfig: &config.CoeConfig{
							Cluster: "fake_cluster",
						},
					},
				},
				BindingStore: SetupStore(),
			}
			svc.builder, _ = common.PolicyPathVpcSubnetConnectionBindingMap.NewPolicyTreeBuilder()
			for _, bm := range tc.existingBindingMaps {
				svc.BindingStore.Add(bm)
			}
			tc.prepareFunc()

			vlanID, err := svc.CreateOrUpdateSubnetConnectionBindingMap(binding1, 201, *childSubnet.Path, []string{*parentSubnet2.Path})
			if tc.expErr != "" {
				require.EqualError(t, err, tc.expErr)
			} else {
				require.Nil(t, err)
				assert.Equal(t, int64(201), vlanID)
			}

			bms := svc.BindingStore.List()
			assert.ElementsMatch(t, tc.expBindingMapsInStore, bms)
		})
	}
}

func TestDeleteMultiSubnetConnectionBindingMapsByCRs(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockOrgRootClient := orgroot_mocks.NewMockOrgRootClient(ctrl)

	for _, tc := range []struct {
		name                  string
		bindingCRIDs          []string
		prepareFunc           func()
		expErr                string
		expBindingMapsInStore []*model.SubnetConnectionBindingMap
	}{
		{
			name:                  "Empty CR IDs",
			bindingCRIDs:          []string{},
			expErr:                "",
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{createdBM1, createdBM2},
		},
		{
			name:         "Succeeded deletion",
			bindingCRIDs: []string{"uuid-binding1"},
			prepareFunc: func() {
				expDelBM1 := *createdBM1
				expDelBM1.MarkedForDelete = Bool(true)
				expDelBM2 := *createdBM2
				expDelBM2.MarkedForDelete = Bool(true)
				orgConfig := map[string]map[string]map[string]map[string][]*model.SubnetConnectionBindingMap{
					"default": {
						"default": {
							"vpc1": {
								"subnet1": []*model.SubnetConnectionBindingMap{
									&expDelBM1, &expDelBM2,
								},
							},
						},
					}}

				expOrg, _ := wrapOrgRoot(orgConfig)
				mockOrgRootClient.EXPECT().Patch(&orgRootMatcher{expOrg}, &enforceRevisionCheckParam).Return(nil)
			},
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{},
		}, {
			name:         "failed to patch on NSX",
			bindingCRIDs: []string{"uuid-binding1"},
			prepareFunc: func() {
				mockOrgRootClient.EXPECT().Patch(gomock.Any(), &enforceRevisionCheckParam).Return(fmt.Errorf("fake error"))
			},
			expErr:                "fake error",
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{createdBM1, createdBM2},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder, err := common.PolicyPathVpcSubnetConnectionBindingMap.NewPolicyTreeBuilder()
			require.NoError(t, err)
			svc := &BindingService{
				Service: common.Service{
					NSXClient: &nsx.Client{
						OrgRootClient: mockOrgRootClient,
					},
					NSXConfig: &config.NSXOperatorConfig{
						CoeConfig: &config.CoeConfig{
							Cluster: "fake_cluster",
						},
					},
				},
				BindingStore: SetupStore(),
				builder:      builder,
			}
			svc.BindingStore.Add(createdBM1)
			svc.BindingStore.Add(createdBM2)

			if tc.prepareFunc != nil {
				tc.prepareFunc()
			}

			err = svc.DeleteMultiSubnetConnectionBindingMapsByCRs(sets.New[string](tc.bindingCRIDs...))
			if tc.expErr != "" {
				require.EqualError(t, err, tc.expErr)
				for _, obj := range svc.BindingStore.List() {
					assert.Nil(t, obj.(*model.SubnetConnectionBindingMap).MarkedForDelete, "failed deletion must preserve realized cache entries")
				}
			} else {
				require.NoError(t, err)
			}
			bms := svc.BindingStore.List()
			assert.ElementsMatch(t, tc.expBindingMapsInStore, bms)
		})
	}
}

func TestDeleteSubnetConnectionBindingMaps(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockOrgRootClient := orgroot_mocks.NewMockOrgRootClient(ctrl)

	for _, tc := range []struct {
		name                  string
		deleteFn              func(svc *BindingService) error
		expErr                string
		expBindingMapsInStore []*model.SubnetConnectionBindingMap
	}{
		{
			name: "test with DeleteSubnetConnectionBindingMapsByCRName",
			deleteFn: func(svc *BindingService) error {
				mockOrgRootClient.EXPECT().Patch(gomock.Any(), &enforceRevisionCheckParam).Return(nil)
				return svc.DeleteSubnetConnectionBindingMapsByCRName(binding1.Name, binding1.Namespace)
			},
			expErr:                "",
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{},
		}, {
			name: "test with DeleteSubnetConnectionBindingMapsByParentSubnet",
			deleteFn: func(svc *BindingService) error {
				mockOrgRootClient.EXPECT().Patch(gomock.Any(), &enforceRevisionCheckParam).Return(nil)
				return svc.DeleteSubnetConnectionBindingMapsByParentSubnet(parentSubnet1)
			},
			expErr:                "",
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{},
		}, {
			name: "test with clean up",
			deleteFn: func(svc *BindingService) error {
				mockOrgRootClient.EXPECT().Patch(gomock.Any(), &enforceRevisionCheckParam).Return(nil)
				ctx := context.Background()
				return svc.CleanupBeforeVPCDeletion(ctx)
			},
			expErr:                "",
			expBindingMapsInStore: []*model.SubnetConnectionBindingMap{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder, _ := common.PolicyPathVpcSubnetConnectionBindingMap.NewPolicyTreeBuilder()
			svc := &BindingService{
				Service: common.Service{
					NSXClient: &nsx.Client{
						OrgRootClient: mockOrgRootClient,
					},
					NSXConfig: &config.NSXOperatorConfig{
						CoeConfig: &config.CoeConfig{
							Cluster: "fake_cluster",
						},
					},
				},
				BindingStore: SetupStore(),
				builder:      builder,
			}
			svc.BindingStore.Add(createdBM1)
			err := tc.deleteFn(svc)
			if tc.expErr != "" {
				require.EqualError(t, err, tc.expErr)
			} else {
				require.NoError(t, err)
			}
			bms := svc.BindingStore.List()
			assert.ElementsMatch(t, tc.expBindingMapsInStore, bms)
		})
	}
}

func TestCreateOrUpdateSubnetConnectionBindingMap_FallbackAndErrors(t *testing.T) {
	vlanOverlapError := nsxutil.NewNSXApiError(&model.ApiError{
		ErrorCode:    Int64(int64(nsxutil.VpcOverlapVlanErrorCode)),
		ErrorMessage: String("VLAN overlapped"),
	}, stderrors.ErrorType_ERROR)
	genericError := fmt.Errorf("generic internal error")

	bmAuto := &v1alpha1.SubnetConnectionBindingMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "bm-auto",
			UID:       "uuid-auto",
		},
		Spec: v1alpha1.SubnetConnectionBindingMapSpec{
			SubnetName:       "subnet-child",
			TargetSubnetName: "subnet-parent",
		},
	}

	bmManual := &v1alpha1.SubnetConnectionBindingMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "bm-manual",
			UID:       "uuid-manual",
		},
		Spec: v1alpha1.SubnetConnectionBindingMapSpec{
			SubnetName:       "subnet-child",
			TargetSubnetName: "subnet-parent",
			VLANTrafficTag:   v1alpha1.VLANTrafficTagPtr(201),
		},
	}

	bmBranch := &v1alpha1.SubnetConnectionBindingMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "default",
			Name:      "bm-branch",
			UID:       "uuid-branch",
		},
		Spec: v1alpha1.SubnetConnectionBindingMapSpec{
			SubnetName:        "trunk-subnet",
			TargetSubnetName:  "branch-subnet",
			SubnetAssociation: v1alpha1.SubnetAssociationBranch,
		},
	}

	for _, tc := range []struct {
		name       string
		bindingMap *v1alpha1.SubnetConnectionBindingMap
		patches    func(svc *BindingService) *gomonkey.Patches
		expVlan    int64
		expErr     error
	}{
		{
			name:       "ReconcileVlanTrafficTag initial error",
			bindingMap: bmAuto,
			patches: func(svc *BindingService) *gomonkey.Patches {
				return gomonkey.ApplyMethod(reflect.TypeOf(svc), "ReconcileVlanTrafficTag",
					func(_ *BindingService, bindingMap *v1alpha1.SubnetConnectionBindingMap, preferred int64, targetSubnetPaths []string, fromNSX bool) (int64, error) {
						return 0, &vlanpool.VlanAllocationError{Err: fmt.Errorf("pool exhausted")}
					})
			},
			expVlan: 0,
			expErr:  &vlanpool.VlanAllocationError{Err: fmt.Errorf("pool exhausted")},
		},
		{
			name:       "VPC overlap error triggers fallback success",
			bindingMap: bmAuto,
			patches: func(svc *BindingService) *gomonkey.Patches {
				reconcileCalls := 0
				internalCalls := 0
				patches := gomonkey.ApplyMethod(reflect.TypeOf(svc), "ReconcileVlanTrafficTag",
					func(_ *BindingService, bindingMap *v1alpha1.SubnetConnectionBindingMap, preferred int64, targetSubnetPaths []string, fromNSX bool) (int64, error) {
						reconcileCalls++
						if reconcileCalls == 1 {
							assert.False(t, fromNSX)
							return 101, nil
						}
						assert.True(t, fromNSX)
						return 102, nil
					})
				patches.ApplyPrivateMethod(reflect.TypeOf(svc), "createOrUpdateBindingMapInternal",
					func(_ *BindingService, subnetBinding *v1alpha1.SubnetConnectionBindingMap, vlanID int64, subnetPath string, targetSubnetPaths []string) error {
						internalCalls++
						if internalCalls == 1 {
							assert.Equal(t, int64(101), vlanID)
							return vlanOverlapError
						}
						assert.Equal(t, int64(102), vlanID)
						return nil
					})
				return patches
			},
			expVlan: 102,
			expErr:  nil,
		},
		{
			name:       "VPC overlap error fallback ReconcileVlanTrafficTag fails",
			bindingMap: bmAuto,
			patches: func(svc *BindingService) *gomonkey.Patches {
				reconcileCalls := 0
				patches := gomonkey.ApplyMethod(reflect.TypeOf(svc), "ReconcileVlanTrafficTag",
					func(_ *BindingService, bindingMap *v1alpha1.SubnetConnectionBindingMap, preferred int64, targetSubnetPaths []string, fromNSX bool) (int64, error) {
						reconcileCalls++
						if reconcileCalls == 1 {
							return 101, nil
						}
						return 0, fmt.Errorf("fallback reconcile failed")
					})
				patches.ApplyPrivateMethod(reflect.TypeOf(svc), "createOrUpdateBindingMapInternal",
					func(_ *BindingService, subnetBinding *v1alpha1.SubnetConnectionBindingMap, vlanID int64, subnetPath string, targetSubnetPaths []string) error {
						return vlanOverlapError
					})
				return patches
			},
			expVlan: 0,
			expErr:  fmt.Errorf("fallback reconcile failed"),
		},
		{
			name:       "VPC overlap error fallback createOrUpdateBindingMapInternal fails",
			bindingMap: bmAuto,
			patches: func(svc *BindingService) *gomonkey.Patches {
				reconcileCalls := 0
				patches := gomonkey.ApplyMethod(reflect.TypeOf(svc), "ReconcileVlanTrafficTag",
					func(_ *BindingService, bindingMap *v1alpha1.SubnetConnectionBindingMap, preferred int64, targetSubnetPaths []string, fromNSX bool) (int64, error) {
						reconcileCalls++
						if reconcileCalls == 1 {
							return 101, nil
						}
						return 102, nil
					})
				patches.ApplyPrivateMethod(reflect.TypeOf(svc), "createOrUpdateBindingMapInternal",
					func(_ *BindingService, subnetBinding *v1alpha1.SubnetConnectionBindingMap, vlanID int64, subnetPath string, targetSubnetPaths []string) error {
						if vlanID == 101 {
							return vlanOverlapError
						}
						return fmt.Errorf("secondary apply failed")
					})
				return patches
			},
			expVlan: 0,
			expErr:  fmt.Errorf("secondary apply failed"),
		},
		{
			name:       "Manual VLAN VPC overlap error does not trigger fallback",
			bindingMap: bmManual,
			patches: func(svc *BindingService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(svc), "ReconcileVlanTrafficTag",
					func(_ *BindingService, bindingMap *v1alpha1.SubnetConnectionBindingMap, preferred int64, targetSubnetPaths []string, fromNSX bool) (int64, error) {
						return 201, nil
					})
				patches.ApplyPrivateMethod(reflect.TypeOf(svc), "createOrUpdateBindingMapInternal",
					func(_ *BindingService, subnetBinding *v1alpha1.SubnetConnectionBindingMap, vlanID int64, subnetPath string, targetSubnetPaths []string) error {
						return vlanOverlapError
					})
				return patches
			},
			expVlan: 0,
			expErr:  vlanOverlapError,
		},
		{
			name:       "Non-overlap internal error returns directly",
			bindingMap: bmAuto,
			patches: func(svc *BindingService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(svc), "ReconcileVlanTrafficTag",
					func(_ *BindingService, bindingMap *v1alpha1.SubnetConnectionBindingMap, preferred int64, targetSubnetPaths []string, fromNSX bool) (int64, error) {
						return 101, nil
					})
				patches.ApplyPrivateMethod(reflect.TypeOf(svc), "createOrUpdateBindingMapInternal",
					func(_ *BindingService, subnetBinding *v1alpha1.SubnetConnectionBindingMap, vlanID int64, subnetPath string, targetSubnetPaths []string) error {
						return genericError
					})
				return patches
			},
			expVlan: 0,
			expErr:  genericError,
		},
		{
			name:       "Branch mode passes trunk subnet path for VLAN allocation",
			bindingMap: bmBranch,
			patches: func(svc *BindingService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(svc), "ReconcileVlanTrafficTag",
					func(_ *BindingService, bindingMap *v1alpha1.SubnetConnectionBindingMap, preferred int64, parentSubnetPaths []string, fromNSX bool) (int64, error) {
						assert.Equal(t, []string{"/trunk-subnet"}, parentSubnetPaths)
						return 105, nil
					})
				patches.ApplyPrivateMethod(reflect.TypeOf(svc), "createOrUpdateBindingMapInternal",
					func(_ *BindingService, subnetBinding *v1alpha1.SubnetConnectionBindingMap, vlanID int64, subnetPath string, targetSubnetPaths []string) error {
						assert.Equal(t, int64(105), vlanID)
						return nil
					})
				return patches
			},
			expVlan: 105,
			expErr:  nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &BindingService{
				BindingStore: SetupStore(),
			}
			svc.VlanPoolService = vlanpool.NewService(svc)
			if tc.patches != nil {
				patches := tc.patches(svc)
				defer patches.Reset()
			}

			subnetPath := "/child"
			if tc.bindingMap.Spec.IsBranchAssociation() {
				subnetPath = "/trunk-subnet"
			}
			vlanID, err := svc.CreateOrUpdateSubnetConnectionBindingMap(tc.bindingMap, -1, subnetPath, []string{"/parent"})
			if tc.expErr != nil {
				require.Error(t, err)
				assert.Equal(t, tc.expErr.Error(), err.Error())
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.expVlan, vlanID)
			}
		})
	}
}
