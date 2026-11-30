package common

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	gomonkey "github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	pkg_mock "github.com/vmware-tanzu/nsx-operator/pkg/mock"
	mock_client "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

func TestGetPodForSubnetPortOwnerIdentity(t *testing.T) {
	t.Run("nil-subnetport", func(t *testing.T) {
		pod, err := GetPodForSubnetPort(context.Background(), nil, nil)
		require.NoError(t, err)
		require.Nil(t, pod)
	})
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", UID: "current-uid"}}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	for _, tc := range []struct {
		name    string
		owners  []metav1.OwnerReference
		wantPod bool
		wantErr string
	}{
		{name: "no-owner"},
		{name: "vm-owner", owners: []metav1.OwnerReference{{Kind: "VirtualMachine", Name: pod.Name, UID: pod.UID}}},
		{name: "matching-owner", owners: []metav1.OwnerReference{{Kind: "Pod", Name: pod.Name, UID: pod.UID}}, wantPod: true},
		{name: "pod-after-other-owner", owners: []metav1.OwnerReference{{Kind: "Other", Name: "other"}, {Kind: "Pod", Name: pod.Name, UID: pod.UID}}, wantPod: true},
		{name: "replacement", owners: []metav1.OwnerReference{{Kind: "Pod", Name: pod.Name, UID: "old-uid"}}, wantErr: "UID changed"},
		{name: "missing", owners: []metav1.OwnerReference{{Kind: "Pod", Name: "missing", UID: pod.UID}}, wantErr: "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := &v1alpha1.SubnetPort{ObjectMeta: metav1.ObjectMeta{Name: "port", Namespace: pod.Namespace, OwnerReferences: tc.owners}}
			got, err := GetPodForSubnetPort(context.Background(), api, sp)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tc.wantPod {
				require.NotNil(t, got)
				require.Equal(t, pod.UID, got.UID)
			} else {
				require.Nil(t, got)
			}
		})
	}
}

func TestGetVirtualMachineNameForSubnetPort(t *testing.T) {
	type args struct {
		subnetPort *v1alpha1.SubnetPort
	}
	type want struct {
		vm   string
		port string
		err  error
	}
	tests := []struct {
		name string
		args args
		want want
	}{
		{
			"port_with_annotation",
			args{&v1alpha1.SubnetPort{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"nsx.vmware.com/attachment_ref": "virtualmachine/abc/port1",
					},
				}}},
			want{vm: "abc", port: "port1", err: nil},
		},
		{
			"port_without_annotation",
			args{&v1alpha1.SubnetPort{}},
			want{vm: "", port: "", err: nil},
		},
		{
			"port_with_invalid_annotation",
			args{&v1alpha1.SubnetPort{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"nsx.vmware.com/attachment_ref": "invalid/abc",
					},
				}}},
			want{vm: "", port: "", err: fmt.Errorf("invalid annotation value of 'nsx.vmware.com/attachment_ref': invalid/abc")},
		},
	}
	for _, tt := range tests {
		got1, got2, err := GetVirtualMachineNameForSubnetPort(tt.args.subnetPort)
		assert.Equal(t, err, tt.want.err)
		if got1 != tt.want.vm {
			t.Errorf("%s failed: got %s, want %s", tt.name, got1, tt.want.vm)
		}
		if got2 != tt.want.port {
			t.Errorf("%s failed: got %s, want %s", tt.name, got2, tt.want.port)
		}
	}
}

func TestAllocateSubnetFromSubnetSet(t *testing.T) {
	expectedSubnetPath := "subnet-path-1"
	subnetSize := int64(32)
	scheme := runtime.NewScheme()
	v1alpha1.AddToScheme(scheme)
	subnetSet := &v1alpha1.SubnetSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "subnetset-1",
			Namespace: "ns-1",
		},
	}
	k8sclient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(subnetSet).Build()
	patches := gomonkey.ApplyFunc(GetSubnetFromSubnetSet, func(client client.Client, subnetSet *v1alpha1.SubnetSet, vpcService servicecommon.VPCServiceProvider, subnetService servicecommon.SubnetServiceProvider, subnetPortService servicecommon.SubnetPortServiceProvider, interfaceIPType v1alpha1.IPAddressType, rawStaticIPAllocationType v1alpha1.StaticIPAllocationType, addressBindings []v1alpha1.PortAddressBinding) (string, v1alpha1.StaticIPAllocationType, error) {
		return expectedSubnetPath, "", nil
	})
	defer patches.Reset()
	tests := []struct {
		name           string
		prepareFunc    func(*testing.T, servicecommon.VPCServiceProvider, servicecommon.SubnetServiceProvider, servicecommon.SubnetPortServiceProvider)
		subnetSet      *v1alpha1.SubnetSet
		expectedErr    string
		expectedResult string
	}{
		{
			name: "AvailableSubnet",
			prepareFunc: func(t *testing.T, vsp servicecommon.VPCServiceProvider, ssp servicecommon.SubnetServiceProvider, spsp servicecommon.SubnetPortServiceProvider) {
				ssp.(*pkg_mock.MockSubnetServiceProvider).On("GetSubnetsByIndex", mock.Anything, mock.Anything).
					Return([]*model.VpcSubnet{
						{
							Id:             servicecommon.String("id-1"),
							Path:           &expectedSubnetPath,
							Ipv4SubnetSize: &subnetSize,
							IpAddresses:    []string{"10.0.0.1/28"},
						},
					})
				spsp.(*pkg_mock.MockSubnetPortServiceProvider).On("GetPortsOfSubnet", mock.Anything).Return([]*model.VpcSubnetPort{})
				spsp.(*pkg_mock.MockSubnetPortServiceProvider).On("AllocatePortFromSubnet", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(true, nil)
			},
			expectedResult: expectedSubnetPath,
			subnetSet:      subnetSet,
		},
		{
			name: "ListVPCFailure",
			prepareFunc: func(t *testing.T, vsp servicecommon.VPCServiceProvider, ssp servicecommon.SubnetServiceProvider, spsp servicecommon.SubnetPortServiceProvider) {
				ssp.(*pkg_mock.MockSubnetServiceProvider).On("GetSubnetsByIndex", mock.Anything, mock.Anything).
					Return([]*model.VpcSubnet{})
				ssp.(*pkg_mock.MockSubnetServiceProvider).On("GenerateSubnetNSTags", mock.Anything)
				vsp.(*pkg_mock.MockVPCServiceProvider).On("ListVPCInfo", mock.Anything).Return([]servicecommon.VPCResourceInfo{})
			},
			expectedErr: "no VPC found",
			subnetSet:   subnetSet,
		},
		{
			name: "CreateSubnet",
			prepareFunc: func(t *testing.T, vsp servicecommon.VPCServiceProvider, ssp servicecommon.SubnetServiceProvider, spsp servicecommon.SubnetPortServiceProvider) {
				ssp.(*pkg_mock.MockSubnetServiceProvider).On("GetSubnetsByIndex", mock.Anything, mock.Anything).
					Return([]*model.VpcSubnet{})
				ssp.(*pkg_mock.MockSubnetServiceProvider).On("GenerateSubnetNSTags", mock.Anything)
				vsp.(*pkg_mock.MockVPCServiceProvider).On("ListVPCInfo", mock.Anything).Return([]servicecommon.VPCResourceInfo{{}})
				ssp.(*pkg_mock.MockSubnetServiceProvider).On("CreateOrUpdateSubnet", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(&model.VpcSubnet{Path: &expectedSubnetPath}, nil)
				spsp.(*pkg_mock.MockSubnetPortServiceProvider).On("AllocatePortFromSubnet", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(true, nil)
			},
			expectedResult: expectedSubnetPath,
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "subnetset-1",
					Namespace: "ns-1",
				},
			},
		},
		{
			name: "PrecreatedSubnetSet",
			prepareFunc: func(t *testing.T, vsp servicecommon.VPCServiceProvider, ssp servicecommon.SubnetServiceProvider, spsp servicecommon.SubnetPortServiceProvider) {

			},
			expectedResult: expectedSubnetPath,
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "subnetset-1",
					Namespace: "ns-1",
				},
				Spec: v1alpha1.SubnetSetSpec{
					SubnetNames: &[]string{"subnet-1"},
				},
			},
		},
		{
			name: "DHCPRelay SubnetSet",
			prepareFunc: func(t *testing.T, vsp servicecommon.VPCServiceProvider, ssp servicecommon.SubnetServiceProvider, spsp servicecommon.SubnetPortServiceProvider) {
			},
			expectedErr: "Creating SubnetPort on DHCPRelay SubnetSet is not supported",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "subnetset-1",
					Namespace: "ns-1",
				},
				Spec: v1alpha1.SubnetSetSpec{
					SubnetNames: &[]string{"subnet-1"},
					SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
						Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeRelay),
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vps := &pkg_mock.MockVPCServiceProvider{}
			ssp := &pkg_mock.MockSubnetServiceProvider{}
			spsp := &pkg_mock.MockSubnetPortServiceProvider{}
			tt.prepareFunc(t, vps, ssp, spsp)
			subnetPath, _, subnetSetUID, subnetSetLock, err := AllocateSubnetFromSubnetSet(k8sclient, k8sclient, tt.subnetSet, vps, ssp, spsp, "", "", nil)
			if subnetSetLock != nil {
				RUnlockSubnetSet(*subnetSetUID, subnetSetLock)
			}
			if tt.expectedErr != "" {
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, expectedSubnetPath, subnetPath)
			}
		})
	}
}

func TestAllocateDefaultSubnetFromCurrentVPC(t *testing.T) {
	const vpcPath = "/orgs/default/projects/project/vpcs/target"
	vpcInfo, err := servicecommon.ParseVPCResourcePath(vpcPath)
	require.NoError(t, err)
	subnetSet := &v1alpha1.SubnetSet{ObjectMeta: metav1.ObjectMeta{
		Name: servicecommon.DefaultVMSubnetSet, Namespace: "team", UID: "retained",
	}}
	old := &model.VpcSubnet{Path: servicecommon.String("/orgs/default/projects/project/vpcs/source/subnets/old")}
	target := &model.VpcSubnet{Path: servicecommon.String(vpcInfo.GetVPCPath() + "/subnets/current")}
	for _, tc := range []struct {
		name    string
		subnets []*model.VpcSubnet
		create  bool
	}{
		{name: "reuse target subnet", subnets: []*model.VpcSubnet{old, target}},
		{name: "create in target VPC", subnets: []*model.VpcSubnet{old, {}}, create: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vpcService := &pkg_mock.MockVPCServiceProvider{}
			subnetService := &pkg_mock.MockSubnetServiceProvider{}
			portService := &pkg_mock.MockSubnetPortServiceProvider{}
			nc := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{VPC: vpcPath}}
			vpcService.On("GetVPCNetworkConfigByNamespace", subnetSet.Namespace).Return(nc, nil).Once()
			subnetService.On("GetSubnetsByIndex", servicecommon.TagScopeSubnetSetCRUID, string(subnetSet.UID)).Return(tc.subnets).Once()
			if tc.create {
				subnetService.On("GenerateSubnetNSTags").Once()
				subnetService.On("CreateOrUpdateSubnet", subnetSet, vpcInfo, []model.Tag{}).Return(target, nil).Once()
			}
			portService.On("AllocatePortFromSubnet", target, false, v1alpha1.IPAddressTypeIPv4, mock.Anything, mock.Anything).Return(true, nil).Once()

			path, _, _, _, err := AllocateSubnetFromSubnetSet(nil, nil, subnetSet, vpcService, subnetService, portService, v1alpha1.IPAddressTypeIPv4, "", nil)
			require.NoError(t, err)
			require.Equal(t, *target.Path, path)
			mock.AssertExpectationsForObjects(t, vpcService, subnetService, portService)
		})
	}
	t.Run("wait for the bound configuration", func(t *testing.T) {
		vpcService := &pkg_mock.MockVPCServiceProvider{}
		vpcService.On("GetVPCNetworkConfigByNamespace", subnetSet.Namespace).Return(nil, nil).Once()
		path, _, _, _, err := AllocateSubnetFromSubnetSet(nil, nil, subnetSet, vpcService, nil, nil, v1alpha1.IPAddressTypeIPv4, "", nil)
		require.ErrorContains(t, err, "no active VPCNetworkConfiguration")
		require.Empty(t, path)
		vpcService.AssertExpectations(t)
	})
}

func TestGetDefaultSubnetSetByNamespace(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()
	subnetSet := v1alpha1.SubnetSet{
		ObjectMeta: metav1.ObjectMeta{
			UID:  "uuid-1",
			Name: "subnetset-1",
		},
	}
	tests := []struct {
		name           string
		prepareFunc    func(*testing.T)
		expectedErr    string
		expectedResult *v1alpha1.SubnetSet
	}{
		{
			name: "ListSubnetSetFailure",
			prepareFunc: func(t *testing.T) {
				k8sClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("failed to list SubnetSet"))
			},
			expectedErr: "failed to list SubnetSet",
		},
		{
			name: "NoDefaultSubnetSet",
			prepareFunc: func(t *testing.T) {
				k8sClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			},
			expectedErr: "default SubnetSet not found",
		},
		{
			name: "MultipleDefaultSubnetSet",
			prepareFunc: func(t *testing.T) {
				k8sClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
					a := list.(*v1alpha1.SubnetSetList)
					a.Items = append(a.Items, subnetSet)
					a.Items = append(a.Items, subnetSet)
					return nil
				})
			},
			expectedErr: "multiple default SubnetSets found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.prepareFunc(t)
			result, err := GetDefaultSubnetSetByNamespace(k8sClient, "ns-1", "")
			if tt.expectedErr != "" {
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, tt.expectedResult, result)
			}
		})
	}

}

type fakeRecorder struct {
}

func (recorder fakeRecorder) Event(object runtime.Object, eventtype, reason, message string) {
}

func (recorder fakeRecorder) Eventf(object runtime.Object, eventtype, reason, messageFmt string, args ...interface{}) {
}

func (recorder fakeRecorder) AnnotatedEventf(object runtime.Object, annotations map[string]string, eventtype, reason, messageFmt string, args ...interface{}) {
}

func createStatusUpdater(t *testing.T) StatusUpdater {
	statusUpdater := StatusUpdater{
		Client: fake.NewClientBuilder().Build(),
		NSXConfig: &config.NSXOperatorConfig{
			NsxConfig: &config.NsxConfig{
				EnforcementPoint: "vmc-enforcementpoint",
			},
		},
		Recorder:        fakeRecorder{},
		MetricResType:   MetricResTypeSubnet,
		NSXResourceType: "Subnet",
		ResourceType:    "Subnet",
	}
	return statusUpdater
}
func TestStatusUpdater_UpdateSuccess(t *testing.T) {
	statusUpdater := createStatusUpdater(t)
	statusUpdater.UpdateSuccess(context.TODO(), &v1alpha1.Subnet{}, func(client.Client, context.Context, client.Object, metav1.Time, ...interface{}) {})
}

func TestStatusUpdater_UpdateFail(t *testing.T) {
	statusUpdater := createStatusUpdater(t)
	statusUpdater.UpdateFail(context.TODO(), &v1alpha1.Subnet{}, fmt.Errorf("mock error"), "log message", func(_ client.Client, _ context.Context, _ client.Object, _ metav1.Time, e error, _ ...interface{}) {
		assert.Contains(t, e.Error(), "mock error")
	})
}

func TestStatusUpdater_DeleteSuccess(t *testing.T) {
	statusUpdater := createStatusUpdater(t)

	patchesRecordEvent := gomonkey.ApplyFunc((record.EventRecorder).Event,
		func(r record.EventRecorder, object runtime.Object, eventtype string, reason string, message string) {
			assert.Equal(t, &v1alpha1.Subnet{}, object)
			assert.Equal(t, v1.EventTypeNormal, eventtype)
			assert.Equal(t, ReasonSuccessfulDelete, reason)
			assert.Equal(t, "Subnet CR has been successfully deleted", message)
		})
	defer patchesRecordEvent.Reset()

	statusUpdater.DeleteSuccess(types.NamespacedName{Name: "name", Namespace: "ns"}, &v1alpha1.Subnet{})
}

func TestStatusUpdater_DeleteFail(t *testing.T) {
	statusUpdater := createStatusUpdater(t)

	patchesRecordEvent := gomonkey.ApplyFunc((record.EventRecorder).Event,
		func(r record.EventRecorder, object runtime.Object, eventtype string, reason string, message string) {
			assert.Equal(t, &v1alpha1.Subnet{}, object)
			assert.Equal(t, v1.EventTypeWarning, eventtype)
			assert.Equal(t, ReasonFailDelete, reason)
			assert.Equal(t, "mock error", message)
		})
	defer patchesRecordEvent.Reset()

	statusUpdater.DeleteFail(types.NamespacedName{Name: "name", Namespace: "ns"}, &v1alpha1.Subnet{}, fmt.Errorf("mock error"))
}

func TestCheckNetworkStack(t *testing.T) {
	tests := []struct {
		name          string
		namespace     string
		objects       []client.Object
		wantErr       bool
		errMsg        string
		expectedErrIs error
	}{
		{
			name:      "no NetworkInfo found",
			namespace: "default",
			objects:   []client.Object{},
			wantErr:   false,
		},
		{
			name:      "VLANBackedVPC not supported",
			namespace: "default",
			objects: []client.Object{
				&v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
					VPCs: []v1alpha1.VPCState{
						{NetworkStack: "VLANBackedVPC"},
					},
				},
			},
			wantErr: true,
			errMsg:  "StaticRoute is not supported in VLANBackedVPC VPC",
		},
		{
			name:      "valid FullStackVPC VPC",
			namespace: "default",
			objects: []client.Object{
				&v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "default"},
					VPCs: []v1alpha1.VPCState{
						{NetworkStack: "FullStackVPC"},
					},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			v1alpha1.AddToScheme(scheme)
			client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...).Build()

			err := CheckNetworkStack(client, context.Background(), tt.namespace, "StaticRoute")

			if (err != nil) != tt.wantErr {
				t.Errorf("CheckNetworkStack() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if tt.expectedErrIs != nil {
					if !errors.Is(err, tt.expectedErrIs) {
						t.Errorf("expected error to be %v, got %v", tt.expectedErrIs, err)
					}
				} else if tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("CheckNetworkStack() error = %v, want %v", err.Error(), tt.errMsg)
				}
			}
		})
	}
}

func TestCheckAccessModeOrVisibility(t *testing.T) {
	ctx := context.TODO()
	fakeClient := fake.NewClientBuilder().Build()
	ns := "test-ns"

	tests := []struct {
		name         string
		tepLess      bool
		tepLessErr   error
		accessMode   string
		resourceType string
		wantErr      bool
		expectedErr  string
	}{
		{
			name:         "TepLess is true, IPAddressAllocation, AccessMode External - Success",
			tepLess:      true,
			accessMode:   string(v1alpha1.IPAddressVisibilityExternal),
			resourceType: servicecommon.ResourceTypeIPAddressAllocation,
			wantErr:      false,
		},
		{
			name:         "TepLess is true, IPAddressAllocation, AccessMode Private - Failure",
			tepLess:      true,
			accessMode:   "Private",
			resourceType: servicecommon.ResourceTypeIPAddressAllocation,
			wantErr:      true,
			expectedErr:  "IPAddressVisibility other than External is not supported for VLANBackedVPC",
		},

		{
			name:         "TepLess is true, Other resource, AccessMode Public - Success",
			tepLess:      true,
			accessMode:   string(v1alpha1.AccessModePublic),
			resourceType: "VPCSubnet",
			wantErr:      false,
		},
		{
			name:         "TepLess is true, Other resource, AccessMode L2only - Success",
			tepLess:      true,
			accessMode:   string(v1alpha1.AccessModeL2Only),
			resourceType: "VPCSubnet",
			wantErr:      false,
		},
		{
			name:         "TepLess is true, Other resource, AccessMode Private - Failure",
			tepLess:      true,
			accessMode:   string(v1alpha1.AccessModePrivate),
			resourceType: "SubnetSet",
			wantErr:      true,
			expectedErr:  "AccessMode other than Public/L2Only is not supported for VLANBackedVPC",
		},
		{
			name:         "TepLess is false, Any AccessMode - Success",
			tepLess:      false,
			accessMode:   "AnyMode",
			resourceType: "AnyResource",
			wantErr:      false,
		},
		{
			name:        "IsTepLessMode returns error",
			tepLessErr:  fmt.Errorf("internal error"),
			wantErr:     true,
			expectedErr: "internal error",
		},
		{
			name:       "IsTepLessMode, AccessMode None, - Success",
			tepLess:    true,
			wantErr:    false,
			accessMode: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mock the IsTepLessMode function
			// Note: Replace 'IsTepLessMode' with the actual package-qualified name if it's external
			patches := gomonkey.ApplyFunc(IsTepLessMode, func(_ client.Client, _ context.Context, _ string) (bool, error) {
				return tt.tepLess, tt.tepLessErr
			})
			defer patches.Reset()

			err := CheckAccessModeOrVisibility(fakeClient, ctx, ns, tt.accessMode, tt.resourceType)

			if tt.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestGetNamespaceType(t *testing.T) {
	tests := []struct {
		name     string
		ns       *v1.Namespace
		vnc      *v1alpha1.VPCNetworkConfiguration
		expected NameSpaceType
	}{
		{
			name: "annotation system returns SystemNs",
			ns: &v1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "ns-system",
					Annotations: map[string]string{servicecommon.AnnotationVPCNetworkConfig: "system"},
				},
			},
			vnc: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{VPC: "irrelevant"},
			},
			expected: SystemNs,
		},
		{
			name: "lablel present  returns SVServiceNs",
			ns: &v1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name:   "ns-anno-nonsystem",
					Labels: map[string]string{"appplatform.vmware.com/serviceId": "custom-nc", "managedBy": "vSphere-AppPlatform"},
				},
			},
			vnc: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{VPC: "vmware-system-supervisor-services"},
			},
			expected: SVServiceNs,
		},
		{
			name: "no special annotation and vnc does not contain supervisor returns NormalNs",
			ns: &v1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "ns-normal",
				},
			},
			vnc: &v1alpha1.VPCNetworkConfiguration{
				Spec: v1alpha1.VPCNetworkConfigurationSpec{VPC: "some-other-vpc"},
			},
			expected: NormalNs,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := GetNamespaceType(tc.ns, tc.vnc)
			assert.Equal(t, tc.expected, got)
		})
	}
}

func TestIsSharedSubnetPath(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)

	namespace := "ns-1"
	validPath := "/orgs/default/projects/default/vpcs/ns-1/subnets/subnet-1"
	expectedResource := "default:ns-1:subnet-1"

	tests := []struct {
		name            string
		path            string
		existingSubnets []v1alpha1.Subnet
		expectedResult  bool
		expectedError   bool
	}{
		{
			name: "shared-subnet",
			path: validPath,
			existingSubnets: []v1alpha1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "shared-subnet",
						Namespace: namespace,
					},
				},
			},
			expectedResult: true,
			expectedError:  false,
		},
		{
			name:            "not-shared-subnet",
			path:            validPath,
			existingSubnets: []v1alpha1.Subnet{},
			expectedResult:  false,
			expectedError:   false,
		},
		{
			name:           "invalid-path",
			path:           "invalid-path",
			expectedResult: false,
			expectedError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []client.Object{}
			for i := range tt.existingSubnets {
				objs = append(objs, &tt.existingSubnets[i])
			}

			cb := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.Subnet{})
			// Mock the Field Indexer for MatchingFields
			cb.WithIndex(&v1alpha1.Subnet{}, util.SubnetAssociatedResource, func(o client.Object) []string {
				return []string{expectedResource}
			})
			fakeClient := cb.WithObjects(objs...).Build()

			result, err := IsSharedSubnetPath(context.TODO(), fakeClient, tt.path, namespace)

			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedResult, result)
			}
		})
	}
}

func TestGetNSXSubnetsForSubnetSet(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)

	namespace := "default"
	subnetSetUID := "uid-123"
	nsxSubnet := &model.VpcSubnet{Id: servicecommon.String("subnet-1")}

	tests := []struct {
		name            string
		subnetSet       *v1alpha1.SubnetSet
		existingObjects []runtime.Object
		mockSetup       func(m *pkg_mock.MockSubnetServiceProvider)
		wantErr         bool
		expectedLen     int
	}{
		{
			name: "Return subnets by Index when SubnetNames is empty",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{Name: "subnetset-1", Namespace: namespace, UID: types.UID(subnetSetUID)},
				Spec:       v1alpha1.SubnetSetSpec{},
			},
			mockSetup: func(m *pkg_mock.MockSubnetServiceProvider) {
				m.On("GetSubnetsByIndex", servicecommon.TagScopeSubnetSetCRUID, subnetSetUID).
					Return([]*model.VpcSubnet{nsxSubnet})
			},
			wantErr:     false,
			expectedLen: 1,
		},
		{
			name: "Successfully fetch specific subnets by name",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{Name: "subnetset-2", Namespace: namespace},
				Spec:       v1alpha1.SubnetSetSpec{SubnetNames: &[]string{"subnet-1"}},
			},
			existingObjects: []runtime.Object{
				&v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-1", Namespace: namespace}},
			},
			mockSetup: func(m *pkg_mock.MockSubnetServiceProvider) {
				m.On("GetSubnetByCR", mock.AnythingOfType("*v1alpha1.Subnet")).Return(nsxSubnet, nil)
			},
			wantErr:     false,
			expectedLen: 1,
		},
		{
			name: "Error when Subnet CR does not exist",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{Name: "subnetset-3", Namespace: namespace},
				Spec:       v1alpha1.SubnetSetSpec{SubnetNames: &[]string{"missing-sub"}},
			},
			existingObjects: []runtime.Object{},
			mockSetup:       func(m *pkg_mock.MockSubnetServiceProvider) {},
			wantErr:         true,
			expectedLen:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tt.existingObjects...).Build()
			mockSvc := new(pkg_mock.MockSubnetServiceProvider)
			tt.mockSetup(mockSvc)

			result, err := GetNSXSubnetsForSubnetSet(k8sClient, tt.subnetSet, mockSvc)

			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedLen, len(result))
			}
			mockSvc.AssertExpectations(t)
		})
	}
}

func TestGetSubnetFromSubnetSet(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(scheme)

	ns := "ns-1"
	path1 := "/orgs/default/projects/default/vpcs/ns-1/subnets/subnet-1"
	nsxSubnet1 := &model.VpcSubnet{Id: servicecommon.String("subnet-1"), Path: &path1}
	path2 := "/orgs/default/projects/default/vpcs/ns-1/subnets/subnet-2"
	nsxSubnet2 := &model.VpcSubnet{Id: servicecommon.String("subnet-2"), Path: &path2}

	tests := []struct {
		name            string
		subnetSet       *v1alpha1.SubnetSet
		existingObjects []runtime.Object
		mockSetup       func(ms *pkg_mock.MockSubnetServiceProvider, mp *pkg_mock.MockSubnetPortServiceProvider) *gomonkey.Patches
		expectedPath    string
		wantErr         bool
		errContains     string
	}{
		{
			name: "Success - First subnet has capacity",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{Name: "subnetset-1", Namespace: ns},
				Spec:       v1alpha1.SubnetSetSpec{SubnetNames: &[]string{"subnet-1"}},
			},
			existingObjects: []runtime.Object{
				&v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-1", Namespace: ns}},
			},
			mockSetup: func(ms *pkg_mock.MockSubnetServiceProvider, mp *pkg_mock.MockSubnetPortServiceProvider) *gomonkey.Patches {
				// We use mock.Anything here to avoid pointer address issues
				ms.On("GetSubnetByCR", mock.Anything).Return(nsxSubnet1, nil)
				mp.On("AllocatePortFromSubnet", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(true, nil)
				return nil
			},
			expectedPath: path1,
			wantErr:      false,
		},
		{
			name: "Success - Second subnet works after first is full",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{Name: "subnetset-2", Namespace: ns},
				Spec:       v1alpha1.SubnetSetSpec{SubnetNames: &[]string{"full-subnet", "ok-subnet"}},
			},
			existingObjects: []runtime.Object{
				&v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "full-subnet", Namespace: ns}},
				&v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "ok-subnet", Namespace: ns}},
			},
			mockSetup: func(ms *pkg_mock.MockSubnetServiceProvider, mp *pkg_mock.MockSubnetPortServiceProvider) *gomonkey.Patches {
				ms.On("GetSubnetByCR", mock.Anything).Return(nsxSubnet1, nil)
				// First call returns false (full), second call returns true
				mp.On("AllocatePortFromSubnet", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(false, nil).Once()
				mp.On("AllocatePortFromSubnet", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(true, nil).Once()
				return nil
			},
			expectedPath: path1,
			wantErr:      false,
		},
		{
			name: "Success - First subnet is removed from profile",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "subnetset-2",
					Namespace: ns,
					Labels: map[string]string{
						servicecommon.LabelDefaultNetwork: servicecommon.DefaultPodNetwork,
					},
				},
				Spec: v1alpha1.SubnetSetSpec{SubnetNames: &[]string{"removed-subnet", "ok-subnet"}},
			},
			existingObjects: []runtime.Object{
				&v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "removed-subnet", Namespace: ns}},
				&v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "ok-subnet", Namespace: ns}},
			},
			mockSetup: func(ms *pkg_mock.MockSubnetServiceProvider, mp *pkg_mock.MockSubnetPortServiceProvider) *gomonkey.Patches {
				ms.On("GetSubnetByCR", mock.Anything).Return(nsxSubnet1, nil).Once()
				ms.On("GetSubnetByCR", mock.Anything).Return(nsxSubnet2, nil).Once()
				mp.On("AllocatePortFromSubnet", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(true, nil).Once()
				patches := gomonkey.ApplyFunc(GetVpcNetworkConfig, func(service servicecommon.VPCServiceProvider, ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							Subnets: []v1alpha1.SharedSubnet{
								{Path: path1, PodDefault: false},
								{Path: path2, PodDefault: true},
							},
						},
					}, nil
				})
				return patches
			},
			expectedPath: path2,
			wantErr:      false,
		},
		{
			name: "Failure - All subnets exhausted",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{Name: "subnetset-3", Namespace: ns},
				Spec:       v1alpha1.SubnetSetSpec{SubnetNames: &[]string{"subnet-1"}},
			},
			existingObjects: []runtime.Object{
				&v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-1", Namespace: ns}},
			},
			mockSetup: func(ms *pkg_mock.MockSubnetServiceProvider, mp *pkg_mock.MockSubnetPortServiceProvider) *gomonkey.Patches {
				ms.On("GetSubnetByCR", mock.Anything).Return(nsxSubnet1, nil)
				mp.On("AllocatePortFromSubnet", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(false, nil)
				return nil
			},
			expectedPath: "",
			wantErr:      true,
		},
		{
			name: "Failure - K8s Client Get fails",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{Name: "subnetset-4", Namespace: ns},
				Spec:       v1alpha1.SubnetSetSpec{SubnetNames: &[]string{"missing-subnet"}},
			},
			existingObjects: []runtime.Object{},
			mockSetup: func(ms *pkg_mock.MockSubnetServiceProvider, mp *pkg_mock.MockSubnetPortServiceProvider) *gomonkey.Patches {
				return nil
			},
			wantErr:     true,
			errContains: "not found",
		},
		{
			name: "Failure - GetSubnetByCR fails",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{Name: "subnetset-5", Namespace: ns},
				Spec:       v1alpha1.SubnetSetSpec{SubnetNames: &[]string{"subnet-1"}},
			},
			existingObjects: []runtime.Object{
				&v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-1", Namespace: ns}},
			},
			mockSetup: func(ms *pkg_mock.MockSubnetServiceProvider, mp *pkg_mock.MockSubnetPortServiceProvider) *gomonkey.Patches {
				ms.On("GetSubnetByCR", mock.Anything).Return(nil, errors.New("nsx-service-down"))
				return nil
			},
			wantErr:     true,
			errContains: "nsx-service-down",
		},
		{
			name: "Failure - AllocatePortFromSubnet fails",
			subnetSet: &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{Name: "subnetset-6", Namespace: ns},
				Spec:       v1alpha1.SubnetSetSpec{SubnetNames: &[]string{"subnet-1"}},
			},
			existingObjects: []runtime.Object{
				&v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "subnet-1", Namespace: ns}},
			},
			mockSetup: func(ms *pkg_mock.MockSubnetServiceProvider, mp *pkg_mock.MockSubnetPortServiceProvider) *gomonkey.Patches {
				ms.On("GetSubnetByCR", mock.Anything).Return(nsxSubnet1, nil)
				mp.On("AllocatePortFromSubnet", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(false, errors.New("capacity-check-failed"))
				return nil
			},
			wantErr:     true,
			errContains: "capacity-check-failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup
			client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tt.existingObjects...).Build()
			mockSubnetSvc := new(pkg_mock.MockSubnetServiceProvider)
			mockPortSvc := new(pkg_mock.MockSubnetPortServiceProvider)
			mockVpcSvc := new(pkg_mock.MockVPCServiceProvider)
			patches := tt.mockSetup(mockSubnetSvc, mockPortSvc)
			if patches != nil {
				defer patches.Reset()
			}

			// Execute
			result, _, err := GetSubnetFromSubnetSet(client, tt.subnetSet, mockVpcSvc, mockSubnetSvc, mockPortSvc, "", "", nil)

			// Assert
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedPath, result)
			}

			mockSubnetSvc.AssertExpectations(t)
			mockPortSvc.AssertExpectations(t)
		})
	}
}

func TestIsNamespaceVLANBacked(t *testing.T) {
	tests := []struct {
		name        string
		namespace   string
		setupFunc   func(client.Client)
		expected    bool
		expectedErr string
	}{
		{
			name:      "VLANBackedVPC",
			namespace: "ns-1",
			setupFunc: func(client client.Client) {
				networkInfo := &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "network-info-1",
						Namespace: "ns-1",
					},
					VPCs: []v1alpha1.VPCState{
						{
							NetworkStack: v1alpha1.VLANBackedVPC,
						},
					},
				}
				assert.NoError(t, client.Create(context.TODO(), networkInfo))
			},
			expected: true,
		},
		{
			name:      "FullStackVPC",
			namespace: "ns-1",
			setupFunc: func(client client.Client) {
				networkInfo := &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "network-info-1",
						Namespace: "ns-1",
					},
					VPCs: []v1alpha1.VPCState{
						{
							NetworkStack: v1alpha1.FullStackVPC,
						},
					},
				}
				assert.NoError(t, client.Create(context.TODO(), networkInfo))
			},
			expected: false,
		},
		{
			name:      "NetworkInfoExistsButNoNetworkStack",
			namespace: "ns-1",
			setupFunc: func(client client.Client) {
				networkInfo := &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "network-info-1",
						Namespace: "ns-1",
					},
					VPCs: []v1alpha1.VPCState{
						{
							LoadBalancerIPAddresses: "",
						},
					},
				}
				assert.NoError(t, client.Create(context.TODO(), networkInfo))
			},
			expectedErr: "NetworkStack is not set in NetworkInfo CRD",
		},
		{
			name:      "NetworkInfoExistsButNoVPCs",
			namespace: "ns-1",
			setupFunc: func(client client.Client) {
				networkInfo := &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "network-info-1",
						Namespace: "ns-1",
					},
					VPCs: []v1alpha1.VPCState{}, // Empty VPCs
				}
				assert.NoError(t, client.Create(context.TODO(), networkInfo))
			},
			expectedErr: "no VPC found in NetworkInfo",
		},
		{
			name:        "NoNetworkInfo",
			namespace:   "ns-1",
			setupFunc:   func(client client.Client) {},
			expectedErr: "no NetworkInfo found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			newScheme := runtime.NewScheme()
			utilruntime.Must(v1alpha1.AddToScheme(newScheme))
			fakeClient := fake.NewClientBuilder().WithScheme(newScheme).Build()

			tt.setupFunc(fakeClient)

			got, err := IsNamespaceInTepLessMode(fakeClient, tt.namespace)
			if tt.expectedErr != "" {
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expected, got)
			}
		})
	}
}

func TestGetVpcNetworkConfig(t *testing.T) {
	testCases := []struct {
		name      string
		patches   func(r *vpc.VPCService) *gomonkey.Patches
		expectErr bool
	}{
		{
			name: "Success",
			patches: func(r *vpc.VPCService) *gomonkey.Patches {
				vpcnetworkConfig := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{DefaultSubnetSize: 32}}
				return gomonkey.ApplyMethod(reflect.TypeOf(r), "GetVPCNetworkConfigByNamespace", func(_ *vpc.VPCService, ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return vpcnetworkConfig, nil
				})
			},
			expectErr: false,
		},
		{
			name: "GetVPCNetworkConfigByNamespace error",
			patches: func(r *vpc.VPCService) *gomonkey.Patches {
				return gomonkey.ApplyMethod(reflect.TypeOf(r), "GetVPCNetworkConfigByNamespace", func(_ *vpc.VPCService, ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return nil, errors.New("get error")
				})
			},
			expectErr: true,
		},
		{
			name: "VPCNetworkConfig nil",
			patches: func(r *vpc.VPCService) *gomonkey.Patches {
				return gomonkey.ApplyMethod(reflect.TypeOf(r), "GetVPCNetworkConfigByNamespace", func(_ *vpc.VPCService, ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return nil, nil
				})
			},
			expectErr: true,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			subnetsetCR := &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-subnetset",
					Namespace: "test-namespace",
				},
			}
			service := createVPCService([]client.Object{subnetsetCR})
			if testCase.patches != nil {
				patches := testCase.patches(service)
				defer patches.Reset()
			}
			_, err := GetVpcNetworkConfig(service, subnetsetCR.Namespace)
			if testCase.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func createVPCService(objects []client.Object) *vpc.VPCService {
	newScheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(newScheme))
	utilruntime.Must(v1alpha1.AddToScheme(newScheme))
	fakeClient := fake.NewClientBuilder().WithScheme(newScheme).WithObjects(objects...).Build()
	service := &vpc.VPCService{
		Service: servicecommon.Service{
			Client:    fakeClient,
			NSXClient: &nsx.Client{},
		},
	}
	return service
}
func TestGetDefaultAccessMode(t *testing.T) {
	testCases := []struct {
		name               string
		patches            func(r *vpc.VPCService) *gomonkey.Patches
		expectErr          bool
		expectedAccessMode v1alpha1.AccessMode
	}{
		{
			name: "Success with FullStackVPC",
			patches: func(r *vpc.VPCService) *gomonkey.Patches {
				vpcnetworkConfig := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{DefaultSubnetSize: 16}}
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r), "GetVPCNetworkConfigByNamespace", func(_ *vpc.VPCService, ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return vpcnetworkConfig, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r), "GetNetworkStackFromNC", func(_ *vpc.VPCService, config *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				return patches
			},
			expectErr:          false,
			expectedAccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePrivate),
		},
		{
			name: "Success with other stack",
			patches: func(r *vpc.VPCService) *gomonkey.Patches {
				vpcnetworkConfig := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{DefaultSubnetSize: 16}}
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r), "GetVPCNetworkConfigByNamespace", func(_ *vpc.VPCService, ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return vpcnetworkConfig, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r), "GetNetworkStackFromNC", func(_ *vpc.VPCService, config *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.NetworkStackType("Other"), nil
				})
				return patches
			},
			expectErr:          false,
			expectedAccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePublic),
		},
		{
			name: "GetVPCNetworkConfigByNamespace error",
			patches: func(r *vpc.VPCService) *gomonkey.Patches {
				return gomonkey.ApplyMethod(reflect.TypeOf(r), "GetVPCNetworkConfigByNamespace", func(_ *vpc.VPCService, ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return nil, errors.New("get error")
				})
			},
			expectErr: true,
		},
		{
			name: "GetNetworkStackFromNC error",
			patches: func(r *vpc.VPCService) *gomonkey.Patches {
				vpcnetworkConfig := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{DefaultSubnetSize: 16}}
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r), "GetVPCNetworkConfigByNamespace", func(_ *vpc.VPCService, ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return vpcnetworkConfig, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r), "GetNetworkStackFromNC", func(_ *vpc.VPCService, config *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return "", errors.New("stack error")
				})
				return patches
			},
			expectErr: true,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			subnetsetCR := &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-subnetset",
					Namespace: "test-namespace",
				},
			}
			service := createVPCService([]client.Object{subnetsetCR})
			if testCase.patches != nil {
				patches := testCase.patches(service)
				defer patches.Reset()
			}
			accessMode, _, err := GetDefaultAccessMode(service, subnetsetCR.Namespace)
			if testCase.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, testCase.expectedAccessMode, accessMode)
			}
		})
	}
}

func TestPodIsDeleted(t *testing.T) {
	now := metav1.Now()
	tests := []struct {
		name string
		pod  *v1.Pod
		want bool
	}{
		{"nil", nil, false},
		{"running", &v1.Pod{Status: v1.PodStatus{Phase: v1.PodRunning}}, false},
		{"pending", &v1.Pod{Status: v1.PodStatus{Phase: v1.PodPending}}, false},
		{"terminating_running", &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now, Finalizers: []string{"x"}},
			Status:     v1.PodStatus{Phase: v1.PodRunning},
		}, false},
		{"succeeded", &v1.Pod{Status: v1.PodStatus{Phase: v1.PodSucceeded}}, true},
		{"failed", &v1.Pod{Status: v1.PodStatus{Phase: v1.PodFailed}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, PodIsDeleted(tt.pod))
		})
	}
}

func TestConvertCRIPAddressTypeToNSX(t *testing.T) {
	tests := []struct {
		name     string
		crType   v1alpha1.IPAddressType
		expected string
	}{
		{
			name:     "IPv4 conversion",
			crType:   v1alpha1.IPAddressTypeIPv4,
			expected: "IPV4",
		},
		{
			name:     "IPv6 conversion",
			crType:   v1alpha1.IPAddressTypeIPv6,
			expected: "IPV6",
		},
		{
			name:     "IPv4IPv6 conversion",
			crType:   v1alpha1.IPAddressTypeIPv4IPv6,
			expected: "IPV4_IPV6",
		},
		{
			name:     "empty type defaults to IPv4",
			crType:   v1alpha1.IPAddressType(""),
			expected: "IPV4",
		},
		{
			name:     "unknown type defaults to IPv4",
			crType:   v1alpha1.IPAddressType("Unknown"),
			expected: "IPV4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ConvertCRIPAddressTypeToNSX(tt.crType)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestConvertNSXIPAddressTypeToCR(t *testing.T) {
	tests := []struct {
		name     string
		nsxType  string
		expected v1alpha1.IPAddressType
	}{
		{
			name:     "IPV4 conversion",
			nsxType:  "IPV4",
			expected: v1alpha1.IPAddressTypeIPv4,
		},
		{
			name:     "IPV6 conversion",
			nsxType:  "IPV6",
			expected: v1alpha1.IPAddressTypeIPv6,
		},
		{
			name:     "IPV4_IPV6 conversion",
			nsxType:  "IPV4_IPV6",
			expected: v1alpha1.IPAddressTypeIPv4IPv6,
		},
		{
			name:     "empty type defaults to IPv4",
			nsxType:  "",
			expected: v1alpha1.IPAddressTypeIPv4,
		},
		{
			name:     "unknown type defaults to IPv4",
			nsxType:  "UNKNOWN",
			expected: v1alpha1.IPAddressTypeIPv4,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ConvertNSXIPAddressTypeToCR(tt.nsxType)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestIntersectIPAddressTypes(t *testing.T) {
	tests := []struct {
		name        string
		types       []v1alpha1.IPAddressType
		expected    v1alpha1.IPAddressType
		expectedErr bool
		errMsg      string
	}{
		{
			name:        "single IPv4 type",
			types:       []v1alpha1.IPAddressType{v1alpha1.IPAddressTypeIPv4},
			expected:    v1alpha1.IPAddressTypeIPv4,
			expectedErr: false,
		},
		{
			name:        "IPv4IPv6 with IPv4 returns IPv4",
			types:       []v1alpha1.IPAddressType{v1alpha1.IPAddressTypeIPv4IPv6, v1alpha1.IPAddressTypeIPv4},
			expected:    v1alpha1.IPAddressTypeIPv4,
			expectedErr: false,
		},
		{
			name:        "IPv4IPv6 with IPv6 returns IPv6",
			types:       []v1alpha1.IPAddressType{v1alpha1.IPAddressTypeIPv4IPv6, v1alpha1.IPAddressTypeIPv6},
			expected:    v1alpha1.IPAddressTypeIPv6,
			expectedErr: false,
		},
		{
			name:        "IPv4 with IPv4 same type",
			types:       []v1alpha1.IPAddressType{v1alpha1.IPAddressTypeIPv4, v1alpha1.IPAddressTypeIPv4},
			expected:    v1alpha1.IPAddressTypeIPv4,
			expectedErr: false,
		},
		{
			name:        "IPv4 with IPv6 no intersection",
			types:       []v1alpha1.IPAddressType{v1alpha1.IPAddressTypeIPv4, v1alpha1.IPAddressTypeIPv6},
			expected:    "",
			expectedErr: true,
			errMsg:      "no intersection",
		},
		{
			name:        "IPv4 with IPv6 with IPv4IPv6 returns IPv4",
			types:       []v1alpha1.IPAddressType{v1alpha1.IPAddressTypeIPv4, v1alpha1.IPAddressTypeIPv6, v1alpha1.IPAddressTypeIPv4IPv6},
			expected:    "",
			expectedErr: true,
			errMsg:      "no intersection",
		},
		{
			name:        "empty slice",
			types:       []v1alpha1.IPAddressType{},
			expected:    "",
			expectedErr: true,
			errMsg:      "no IP address types provided",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := IntersectIPAddressTypes(tt.types)
			if tt.expectedErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.errMsg)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestIsSupersetIPAddressTypes(t *testing.T) {
	tests := []struct {
		name   string
		base   v1alpha1.IPAddressType
		target v1alpha1.IPAddressType
		want   bool
	}{
		{
			name:   "IPv4 contains IPv4",
			base:   v1alpha1.IPAddressTypeIPv4,
			target: v1alpha1.IPAddressTypeIPv4,
			want:   true,
		},
		{
			name:   "IPv4 does not contain IPv6",
			base:   v1alpha1.IPAddressTypeIPv4,
			target: v1alpha1.IPAddressTypeIPv6,
			want:   false,
		},
		{
			name:   "Dual-stack contains IPv4",
			base:   v1alpha1.IPAddressTypeIPv4IPv6,
			target: v1alpha1.IPAddressTypeIPv4,
			want:   true,
		},
		{
			name:   "Dual-stack contains IPv6",
			base:   v1alpha1.IPAddressTypeIPv4IPv6,
			target: v1alpha1.IPAddressTypeIPv6,
			want:   true,
		},
		{
			name:   "Dual-stack contains Dual-stack",
			base:   v1alpha1.IPAddressTypeIPv4IPv6,
			target: v1alpha1.IPAddressTypeIPv4IPv6,
			want:   true,
		},
		{
			name:   "IPv4 does not contain Dual-stack",
			base:   v1alpha1.IPAddressTypeIPv4,
			target: v1alpha1.IPAddressTypeIPv4IPv6,
			want:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsSupersetIPAddressTypes(tt.base, tt.target); got != tt.want {
				t.Errorf("IsSupersetIPAddressTypes() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateIPAddressTypeTransition(t *testing.T) {
	tests := []struct {
		name    string
		oldType v1alpha1.IPAddressType
		newType v1alpha1.IPAddressType
		wantErr string
	}{
		{
			name:    "Same type IPv4 to IPv4",
			oldType: v1alpha1.IPAddressTypeIPv4,
			newType: v1alpha1.IPAddressTypeIPv4,
			wantErr: "",
		},
		{
			name:    "Empty to IPv4",
			oldType: "",
			newType: v1alpha1.IPAddressTypeIPv4,
			wantErr: "",
		},
		{
			name:    "IPv4 to IPv4IPv6 widen",
			oldType: v1alpha1.IPAddressTypeIPv4,
			newType: v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr: "",
		},
		{
			name:    "IPv6 to IPv4IPv6 widen",
			oldType: v1alpha1.IPAddressTypeIPv6,
			newType: v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr: "",
		},
		{
			name:    "IPv4 to IPv6 disallowed",
			oldType: v1alpha1.IPAddressTypeIPv4,
			newType: v1alpha1.IPAddressTypeIPv6,
			wantErr: "IPAddressType converting from IPv4 to IPv6 is not supported",
		},
		{
			name:    "IPv4IPv6 to IPv4 disallowed",
			oldType: v1alpha1.IPAddressTypeIPv4IPv6,
			newType: v1alpha1.IPAddressTypeIPv4,
			wantErr: "IPAddressType converting from IPv4IPv6 to IPv4 is not supported",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateIPAddressTypeTransition(tt.oldType, tt.newType)
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tt.wantErr)
			}
		})
	}
}

func TestValidateAccessModeTransition(t *testing.T) {
	tests := []struct {
		name          string
		oldAccessMode v1alpha1.AccessMode
		newAccessMode v1alpha1.AccessMode
		oldType       v1alpha1.IPAddressType
		newType       v1alpha1.IPAddressType
		wantErr       string
	}{
		{
			name:          "Same access mode",
			oldAccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePrivate),
			newAccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePrivate),
			oldType:       v1alpha1.IPAddressTypeIPv4,
			newType:       v1alpha1.IPAddressTypeIPv4,
			wantErr:       "",
		},
		{
			name:          "Empty old access mode",
			oldAccessMode: "",
			newAccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePrivate),
			oldType:       v1alpha1.IPAddressTypeIPv4,
			newType:       v1alpha1.IPAddressTypeIPv4,
			wantErr:       "",
		},
		{
			name:          "Valid change when converting from IPv6 to IPv4IPv6",
			oldAccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePrivate),
			newAccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePublic),
			oldType:       v1alpha1.IPAddressTypeIPv6,
			newType:       v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr:       "",
		},
		{
			name:          "Invalid change when type remains IPv4",
			oldAccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePrivate),
			newAccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePublic),
			oldType:       v1alpha1.IPAddressTypeIPv4,
			newType:       v1alpha1.IPAddressTypeIPv4,
			wantErr:       "accessMode is immutable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateAccessModeTransition(tt.oldAccessMode, tt.newAccessMode, tt.oldType, tt.newType)
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tt.wantErr)
			}
		})
	}
}

func TestValidateIPAddressesTransition(t *testing.T) {
	tests := []struct {
		name    string
		oldIPs  []string
		newIPs  []string
		oldType v1alpha1.IPAddressType
		newType v1alpha1.IPAddressType
		wantErr string
	}{
		{
			name:    "No change in IP addresses",
			oldIPs:  []string{"10.0.0.0/24"},
			newIPs:  []string{"10.0.0.0/24"},
			oldType: v1alpha1.IPAddressTypeIPv4,
			newType: v1alpha1.IPAddressTypeIPv4,
			wantErr: "",
		},
		{
			name:    "IPv4 to IPv4IPv6 transition with valid IPv6 added",
			oldIPs:  []string{"10.0.0.0/24"},
			newIPs:  []string{"10.0.0.0/24", "2001:db8::/64"},
			oldType: v1alpha1.IPAddressTypeIPv4,
			newType: v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr: "",
		},
		{
			name:    "IPv6 to IPv4IPv6 transition with valid IPv4 added",
			oldIPs:  []string{"2001:db8::/64"},
			newIPs:  []string{"2001:db8::/64", "10.0.0.0/24"},
			oldType: v1alpha1.IPAddressTypeIPv6,
			newType: v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr: "",
		},
		{
			name:    "IPv4 to IPv4IPv6 transition with IPv4 added instead of IPv6",
			oldIPs:  []string{"10.0.0.0/24"},
			newIPs:  []string{"10.0.0.0/24", "192.168.0.0/24"},
			oldType: v1alpha1.IPAddressTypeIPv4,
			newType: v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr: "only IPv6 addresses can be added when transitioning from IPv4 to IPv4IPv6",
		},
		{
			name:    "IPv6 to IPv4IPv6 transition with IPv6 added instead of IPv4",
			oldIPs:  []string{"2001:db8::/64"},
			newIPs:  []string{"2001:db8::/64", "2001:db8:1::/64"},
			oldType: v1alpha1.IPAddressTypeIPv6,
			newType: v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr: "only IPv4 addresses can be added when transitioning from IPv6 to IPv4IPv6",
		},
		{
			name:    "Existing IP address removed",
			oldIPs:  []string{"10.0.0.0/24"},
			newIPs:  []string{"2001:db8::/64"},
			oldType: v1alpha1.IPAddressTypeIPv4,
			newType: v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr: "existing ipAddresses cannot be removed or modified",
		},
		{
			name:    "Existing IP address modified",
			oldIPs:  []string{"10.0.0.0/24"},
			newIPs:  []string{"10.0.1.0/24", "2001:db8::/64"},
			oldType: v1alpha1.IPAddressTypeIPv4,
			newType: v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr: "existing ipAddresses cannot be removed or modified",
		},
		{
			name:    "IP addresses changed without IPAddressType transition to IPv4IPv6",
			oldIPs:  []string{"10.0.0.0/24"},
			newIPs:  []string{"10.0.0.0/24", "2001:db8::/64"},
			oldType: v1alpha1.IPAddressTypeIPv4,
			newType: v1alpha1.IPAddressTypeIPv4,
			wantErr: "ipAddresses can only be updated when ipAddressType transitions from IPv4 or IPv6 to IPv4IPv6",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateIPAddressesTransition(tt.oldIPs, tt.newIPs, tt.oldType, tt.newType)
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tt.wantErr)
			}
		})
	}
}

func TestValidateIPBlockNamesTransition(t *testing.T) {
	tests := []struct {
		name      string
		oldBlocks []string
		newBlocks []string
		oldType   v1alpha1.IPAddressType
		newType   v1alpha1.IPAddressType
		wantErr   string
	}{
		{
			name:      "No change in IP block names",
			oldBlocks: []string{":block-1"},
			newBlocks: []string{":block-1"},
			oldType:   v1alpha1.IPAddressTypeIPv4,
			newType:   v1alpha1.IPAddressTypeIPv4,
			wantErr:   "",
		},
		{
			name:      "Both empty IP block names",
			oldBlocks: nil,
			newBlocks: nil,
			oldType:   v1alpha1.IPAddressTypeIPv4,
			newType:   v1alpha1.IPAddressTypeIPv4,
			wantErr:   "",
		},
		{
			name:      "IPv4 to IPv4IPv6 transition with valid IP block added",
			oldBlocks: []string{":block-1"},
			newBlocks: []string{":block-1", ":block-2"},
			oldType:   v1alpha1.IPAddressTypeIPv4,
			newType:   v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr:   "",
		},
		{
			name:      "IPv6 to IPv4IPv6 transition with valid IP block added",
			oldBlocks: []string{":block-1"},
			newBlocks: []string{":block-1", ":block-2"},
			oldType:   v1alpha1.IPAddressTypeIPv6,
			newType:   v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr:   "",
		},
		{
			name:      "IPv4 to IPv4IPv6 transition from empty IP block names",
			oldBlocks: nil,
			newBlocks: []string{":block-1"},
			oldType:   v1alpha1.IPAddressTypeIPv4,
			newType:   v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr:   "",
		},
		{
			name:      "Existing IP block name removed",
			oldBlocks: []string{":block-1"},
			newBlocks: []string{":block-2"},
			oldType:   v1alpha1.IPAddressTypeIPv4,
			newType:   v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr:   "existing ipBlockNames cannot be removed or modified",
		},
		{
			name:      "Existing IP block name modified",
			oldBlocks: []string{":block-1"},
			newBlocks: []string{":block-1-modified", ":block-2"},
			oldType:   v1alpha1.IPAddressTypeIPv4,
			newType:   v1alpha1.IPAddressTypeIPv4IPv6,
			wantErr:   "existing ipBlockNames cannot be removed or modified",
		},
		{
			name:      "IP block names changed without IPAddressType transition to IPv4IPv6",
			oldBlocks: []string{":block-1"},
			newBlocks: []string{":block-1", ":block-2"},
			oldType:   v1alpha1.IPAddressTypeIPv4,
			newType:   v1alpha1.IPAddressTypeIPv4,
			wantErr:   "ipBlockNames can only be updated when ipAddressType transitions from IPv4 or IPv6 to IPv4IPv6",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateIPBlockNamesTransition(tt.oldBlocks, tt.newBlocks, tt.oldType, tt.newType)
			if tt.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tt.wantErr)
			}
		})
	}
}

func TestGetPrecreatedSubnetSetIPAddressType(t *testing.T) {
	scheme := runtime.NewScheme()
	v1alpha1.AddToScheme(scheme)

	tests := []struct {
		name               string
		subnetNames        *[]string
		ipAddressType      v1alpha1.IPAddressType
		supervisorIPFamily v1alpha1.IPAddressType
		existingSubnets    []*v1alpha1.Subnet
		expectedType       v1alpha1.IPAddressType
		wantErr            string
	}{
		{
			name:               "ipAddressType is already set",
			subnetNames:        &[]string{"subnet-1"},
			ipAddressType:      v1alpha1.IPAddressTypeIPv6,
			supervisorIPFamily: v1alpha1.IPAddressTypeIPv4IPv6,
			expectedType:       v1alpha1.IPAddressTypeIPv6,
			wantErr:            "",
		},
		{
			name:               "subnetNames is nil",
			subnetNames:        nil,
			ipAddressType:      "",
			supervisorIPFamily: v1alpha1.IPAddressTypeIPv6,
			expectedType:       v1alpha1.IPAddressTypeIPv4,
			wantErr:            "",
		},
		{
			name:               "subnetNames is empty",
			subnetNames:        &[]string{},
			ipAddressType:      "",
			supervisorIPFamily: v1alpha1.IPAddressTypeIPv6,
			expectedType:       v1alpha1.IPAddressTypeIPv4,
			wantErr:            "",
		},
		{
			name:               "subnet does not exist in k8s",
			subnetNames:        &[]string{"non-existent"},
			ipAddressType:      "",
			supervisorIPFamily: v1alpha1.IPAddressTypeIPv4,
			expectedType:       "",
			wantErr:            "\"non-existent\" not found",
		},
		{
			name:               "subnets exist, all IPv4, supervisor IPv4",
			subnetNames:        &[]string{"subnet-1", "subnet-2"},
			ipAddressType:      "",
			supervisorIPFamily: v1alpha1.IPAddressTypeIPv4,
			existingSubnets: []*v1alpha1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet-1", Namespace: "ns-1"},
					Spec:       v1alpha1.SubnetSpec{IPAddressType: ""},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet-2", Namespace: "ns-1"},
					Spec:       v1alpha1.SubnetSpec{IPAddressType: v1alpha1.IPAddressTypeIPv4},
				},
			},
			expectedType: v1alpha1.IPAddressTypeIPv4,
			wantErr:      "",
		},
		{
			name:               "subnets exist, IPv6, supervisor IPv4IPv6",
			subnetNames:        &[]string{"subnet-1"},
			ipAddressType:      "",
			supervisorIPFamily: v1alpha1.IPAddressTypeIPv4IPv6,
			existingSubnets: []*v1alpha1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet-1", Namespace: "ns-1"},
					Spec:       v1alpha1.SubnetSpec{IPAddressType: v1alpha1.IPAddressTypeIPv6},
				},
			},
			expectedType: v1alpha1.IPAddressTypeIPv6,
			wantErr:      "",
		},
		{
			name:               "subnets exist, IPv4, supervisor IPv4IPv6",
			subnetNames:        &[]string{"subnet-1"},
			ipAddressType:      "",
			supervisorIPFamily: v1alpha1.IPAddressTypeIPv4IPv6,
			existingSubnets: []*v1alpha1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet-1", Namespace: "ns-1"},
					Spec:       v1alpha1.SubnetSpec{IPAddressType: v1alpha1.IPAddressTypeIPv4},
				},
			},
			expectedType: v1alpha1.IPAddressTypeIPv4,
			wantErr:      "",
		},
		{
			name:               "subnets exist, IPv4 and IPv6, supervisor IPv4IPv6 - no intersection",
			subnetNames:        &[]string{"subnet-1", "subnet-2"},
			ipAddressType:      "",
			supervisorIPFamily: v1alpha1.IPAddressTypeIPv4IPv6,
			existingSubnets: []*v1alpha1.Subnet{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet-1", Namespace: "ns-1"},
					Spec:       v1alpha1.SubnetSpec{IPAddressType: v1alpha1.IPAddressTypeIPv4},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "subnet-2", Namespace: "ns-1"},
					Spec:       v1alpha1.SubnetSpec{IPAddressType: v1alpha1.IPAddressTypeIPv6},
				},
			},
			expectedType: "",
			wantErr:      "IP address types of Subnets in SubnetSet do not have intersection",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			for _, s := range tt.existingSubnets {
				objects = append(objects, s)
			}
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			res, err := GetPrecreatedSubnetSetIPAddressType(context.Background(), k8sClient, "ns-1", tt.subnetNames, tt.ipAddressType, tt.supervisorIPFamily)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedType, res)
			} else {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			}
		})
	}
}

func TestRequeueResultFromReconcileError(t *testing.T) {
	int64Ptr := func(i int64) *int64 { return &i }

	tests := []struct {
		name     string
		err      error
		expected ctrl.Result
	}{
		{
			name:     "nil error",
			err:      nil,
			expected: ResultNormal,
		},
		{
			name:     "generic non-retriable error",
			err:      errors.New("generic error"),
			expected: ResultRequeueAfter10sec,
		},
		{
			name:     "direct NsxPendingDelete",
			err:      nsxutil.CreateNsxPendingDelete(),
			expected: ctrl.Result{RequeueAfter: 300 * time.Second},
		},
		{
			name:     "wrapped NsxPendingDelete",
			err:      fmt.Errorf("reconciling: %w", nsxutil.CreateNsxPendingDelete()),
			expected: ctrl.Result{RequeueAfter: 300 * time.Second},
		},
		{
			name:     "NSXApiError with 500045 PendingDeleteErrorCode",
			err:      nsxutil.NewNSXApiError(&model.ApiError{ErrorCode: int64Ptr(nsxutil.PendingDeleteErrorCode)}, ""),
			expected: ctrl.Result{RequeueAfter: 300 * time.Second},
		},
		{
			name:     "wrapped NSXApiError with 500045",
			err:      fmt.Errorf("call failed: %w", nsxutil.NewNSXApiError(&model.ApiError{ErrorCode: int64Ptr(nsxutil.PendingDeleteErrorCode)}, "")),
			expected: ctrl.Result{RequeueAfter: 300 * time.Second},
		},
		{
			name: "NSXApiError with RelatedErrors containing 500045",
			err: nsxutil.NewNSXApiError(&model.ApiError{
				ErrorCode: int64Ptr(100),
				RelatedErrors: []model.RelatedApiError{
					{ErrorCode: int64Ptr(nsxutil.PendingDeleteErrorCode)},
				},
			}, ""),
			expected: ctrl.Result{RequeueAfter: 300 * time.Second},
		},
		{
			name:     "NSXApiError with other error code",
			err:      nsxutil.NewNSXApiError(&model.ApiError{ErrorCode: int64Ptr(12345)}, ""),
			expected: ResultRequeueAfter10sec,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := RequeueResultFromReconcileError(tt.err)
			assert.Equal(t, tt.expected, res)
		})
	}
}

func TestGetPodNameForSubnetPort(t *testing.T) {
	assert.Equal(t, "", GetPodNameForSubnetPort(nil))

	spNoOwner := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name: "sp-1",
		},
	}
	assert.Equal(t, "", GetPodNameForSubnetPort(spNoOwner))

	spPodOwner := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name: "sp-1",
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "Pod",
					Name: "pod-1",
					UID:  "uid-1",
				},
			},
		},
	}
	assert.Equal(t, "pod-1", GetPodNameForSubnetPort(spPodOwner))
}

func TestGenerateSubnetPortName(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-long-pod-name-exceeding-twenty-characters",
			UID:  "12345678-abcd-1234-abcd-1234567890ab",
		},
	}
	assert.Equal(t, pod.Name+"-12345", GenerateSubnetPortName(pod, 0))
	for _, attempt := range []int{1, 2} {
		name := GenerateSubnetPortName(pod, attempt)
		assert.True(t, strings.HasPrefix(name, pod.Name+"-"))
		assert.Len(t, name, len(pod.Name)+6)
		assert.Empty(t, validation.IsDNS1123Subdomain(name))
	}

	for _, tc := range []struct{ name, prefix string }{
		{"abcdefghijklmnopqrs.worker", "abcdefghijklmnopqrs.worker"},
		{strings.Repeat("a", 57), strings.Repeat("a", 57)},
		{strings.Repeat("a", 58), strings.Repeat("a", 57)},
		{strings.Repeat("a", 253), strings.Repeat("a", 57)},
		{strings.Repeat("a", 56) + ".worker", strings.Repeat("a", 56)},
		{strings.Repeat("a", 56) + "-worker", strings.Repeat("a", 56)},
	} {
		pod.Name = tc.name
		assert.Equal(t, tc.prefix+"-12345", GenerateSubnetPortName(pod, 0))
		for _, attempt := range []int{0, 1} {
			name := GenerateSubnetPortName(pod, attempt)
			assert.True(t, strings.HasPrefix(name, tc.prefix+"-"))
			assert.Len(t, name, len(tc.prefix)+6)
			assert.Empty(t, validation.IsDNS1123Subdomain(name))
		}
	}
}

type fakeNodeServiceReader struct {
	nodes map[string][]*model.HostTransportNode
}

func (f *fakeNodeServiceReader) GetNodeByName(nodeName string) []*model.HostTransportNode {
	return f.nodes[nodeName]
}

func TestGetNodeByName(t *testing.T) {
	_, err := GetNodeByName(nil, "node1")
	assert.Error(t, err)

	mockReader := &fakeNodeServiceReader{
		nodes: map[string][]*model.HostTransportNode{
			"node1": {
				{UniqueId: servicecommon.String("id-1")},
			},
			"node2": {
				{UniqueId: servicecommon.String("id-2a")},
				{UniqueId: servicecommon.String("id-2b")},
			},
		},
	}

	node, err := GetNodeByName(mockReader, "node1")
	assert.NoError(t, err)
	assert.Equal(t, "id-1", *node.UniqueId)

	_, err = GetNodeByName(mockReader, "node2")
	assert.Error(t, err)

	_, err = GetNodeByName(mockReader, "node3")
	assert.Error(t, err)

	for _, tc := range []struct {
		name string
		node *model.HostTransportNode
	}{
		{name: "nil-node"},
		{name: "missing-uuid", node: &model.HostTransportNode{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockReader.nodes[tc.name] = []*model.HostTransportNode{
				{UniqueId: servicecommon.String("id-valid")}, tc.node,
			}
			node, err := GetNodeByName(mockReader, tc.name)
			require.Nil(t, node)
			require.EqualError(t, err, fmt.Sprintf("multiple node IDs found for node %s: [id-valid <nil>]", tc.name))
		})
	}
}

func TestStatefulSetSubnetPortHelpers(t *testing.T) {
	assert.False(t, IsStatefulSetSubnetPort(nil))
	assert.Equal(t, "", GetStsUID(nil))

	port := &model.VpcSubnetPort{
		Tags: []model.Tag{
			{
				Scope: servicecommon.String(servicecommon.TagScopeStatefulSetUID),
				Tag:   servicecommon.String("sts-uid-123"),
			},
		},
	}
	assert.True(t, IsStatefulSetSubnetPort(port))
	assert.Equal(t, "sts-uid-123", GetStsUID(port))
}
