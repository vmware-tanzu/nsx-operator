/* Copyright © 2024 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package networkinfo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	gomonkey "github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/subnets"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	mock_client "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/ipblocksinfo"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

type fakeVPCConnectivityProfilesClient struct{}

func (c *fakeVPCConnectivityProfilesClient) Get(orgIdParam string, projectIdParam string, vpcConnectivityProfileIdParam string) (model.VpcConnectivityProfile, error) {
	return model.VpcConnectivityProfile{}, nil
}

func (c *fakeVPCConnectivityProfilesClient) Delete(orgIdParam string, projectIdParam string, vpcConnectivityProfileIdParam string) error {
	return nil
}

func (c *fakeVPCConnectivityProfilesClient) List(orgIdParam string, projectIdParam string, cursorParam *string, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.VpcConnectivityProfileListResult, error) {
	return model.VpcConnectivityProfileListResult{}, nil
}

func (c *fakeVPCConnectivityProfilesClient) Patch(orgIdParam string, projectIdParam string, vpcConnectivityProfileIdParam string, vpcConnectivityProfileParam model.VpcConnectivityProfile) error {
	return nil
}

func (c *fakeVPCConnectivityProfilesClient) Update(orgIdParam string, projectIdParam string, vpcConnectivityProfileIdParam string, vpcConnectivityProfileParam model.VpcConnectivityProfile) (model.VpcConnectivityProfile, error) {
	return model.VpcConnectivityProfile{}, nil
}

type fakeVpcAttachmentClient struct{}

func (c *fakeVpcAttachmentClient) List(orgIdParam string, projectIdParam string, vpcIdParam string, cursorParam *string, includeMarkForDeleteObjectsParam *bool, includedFieldsParam *string, pageSizeParam *int64, sortAscendingParam *bool, sortByParam *string) (model.VpcAttachmentListResult, error) {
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

var fakeAttachmentClient = &fakeVpcAttachmentClient{}

type fakeRecorder struct{}

func (recorder fakeRecorder) Event(object runtime.Object, eventtype, reason, message string) {
}

func (recorder fakeRecorder) Eventf(object runtime.Object, eventtype, reason, messageFmt string, args ...interface{}) {
}

func (recorder fakeRecorder) AnnotatedEventf(object runtime.Object, annotations map[string]string, eventtype, reason, messageFmt string, args ...interface{}) {
}

func createNetworkInfoReconciler(objs []client.Object) *NetworkInfoReconciler {
	newScheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(newScheme))
	utilruntime.Must(v1alpha1.AddToScheme(newScheme))
	fakeClient := fake.NewClientBuilder().WithScheme(newScheme).WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.VPCNetworkConfiguration{}).Build()

	vpcStore := &vpc.VPCStore{ResourceStore: servicecommon.ResourceStore{
		BindingType: model.VpcBindingType(),
	}}

	service := &vpc.VPCService{
		VpcStore: vpcStore,
		Service: servicecommon.Service{
			Client: fakeClient,
			NSXClient: &nsx.Client{
				VPCConnectivityProfilesClient: &fakeVPCConnectivityProfilesClient{},
				VpcAttachmentClient:           fakeAttachmentClient,
			},

			NSXConfig: &config.NSXOperatorConfig{
				NsxConfig: &config.NsxConfig{
					EnforcementPoint:   "vmc-enforcementpoint",
					UseAVILoadBalancer: false,
				},
			},
		},
	}

	r := &NetworkInfoReconciler{
		Client:    fakeClient,
		APIReader: fakeClient,
		Scheme:    fake.NewClientBuilder().Build().Scheme(),
		Service:   service,
		Recorder:  &fakeRecorder{},
	}
	r.StatusUpdater = common.NewStatusUpdater(r.Client, r.Service.NSXConfig, r.Recorder, MetricResType, "VPC", "NetworkInfo")
	return r
}

func TestReconcileVLANBackedAVIWithoutEdgeCluster(t *testing.T) {
	for _, tc := range []struct {
		name            string
		system          bool
		provider        vpc.LBProvider
		stack           v1alpha1.NetworkStackType
		distributed     bool
		gateway         bool
		preCreated      bool
		cachedCondition v1alpha1.ConditionType
		create          bool
	}{
		{"system AVI VLAN backed with distributed connection", true, vpc.AVILB, v1alpha1.VLANBackedVPC, true, false, false, "", true},
		{"namespace AVI VLAN backed with distributed connection", false, vpc.AVILB, v1alpha1.VLANBackedVPC, true, false, false, "", true},
		{"pre-created AVI VLAN backed with distributed connection", false, vpc.AVILB, v1alpha1.VLANBackedVPC, true, false, true, "", true},
		{"pre-created AVI VLAN backed without distributed connection", false, vpc.AVILB, v1alpha1.VLANBackedVPC, false, false, true, "", false},
		{"system AVI VLAN backed without distributed connection", true, vpc.AVILB, v1alpha1.VLANBackedVPC, false, false, false, "", true},
		{"system AVI VLAN backed with cached gateway but no distributed connection", true, vpc.AVILB, v1alpha1.VLANBackedVPC, false, false, false, v1alpha1.GatewayConnectionReady, true},
		{"namespace AVI VLAN backed without distributed connection", false, vpc.AVILB, v1alpha1.VLANBackedVPC, false, false, false, "", false},
		{"namespace AVI VLAN backed with cached gateway but no distributed connection", false, vpc.AVILB, v1alpha1.VLANBackedVPC, false, true, false, v1alpha1.GatewayConnectionReady, true},
		{"namespace AVI VLAN backed with cached gateway and distributed connection", false, vpc.AVILB, v1alpha1.VLANBackedVPC, true, false, false, v1alpha1.GatewayConnectionReady, true},
		{"namespace AVI VLAN backed with cached service cluster", false, vpc.AVILB, v1alpha1.VLANBackedVPC, false, false, false, v1alpha1.ServiceClusterReady, true},
		{"namespace AVI VLAN backed with gateway only", false, vpc.AVILB, v1alpha1.VLANBackedVPC, false, true, false, "", false},
		{"namespace NSX LB VLAN backed", false, vpc.NSXLB, v1alpha1.VLANBackedVPC, false, false, false, "", false},
		{"namespace AVI full stack", false, vpc.AVILB, v1alpha1.FullStackVPC, false, false, false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r := createNetworkInfoReconciler([]client.Object{&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns1"}}})
			v1alpha1.AddToScheme(r.Scheme)
			req := controllerruntime.Request{NamespacedName: types.NamespacedName{Namespace: "ns1", Name: "name"}}
			require.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: req.Name}}))
			systemNC := &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: servicecommon.SystemVPCNetworkConfigurationName},
				Spec: v1alpha1.VPCNetworkConfigurationSpec{
					NSXProject:             "/orgs/default/projects/project-quality",
					VPCConnectivityProfile: "/orgs/default/projects/project-quality/vpc-connectivity-profiles/system",
				},
			}
			if tc.cachedCondition != "" {
				systemNC.Status.Conditions = []v1alpha1.Condition{{Type: tc.cachedCondition, Status: corev1.ConditionTrue}}
			}
			require.NoError(t, r.Client.Create(ctx, systemNC))

			ncName := "non-system"
			if tc.system {
				ncName = servicecommon.SystemVPCNetworkConfigurationName
			}
			patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, _ context.Context, _ string) (string, error) {
				return ncName, nil
			})
			defer patches.Reset()
			patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
				profilePath := "/orgs/default/projects/project-quality/vpc-connectivity-profiles/default"
				vpcPath := ""
				if tc.preCreated {
					profilePath = ""
					vpcPath = "/orgs/default/projects/project-quality/vpcs/pre-created"
				}
				return &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{Name: ncName},
					Spec: v1alpha1.VPCNetworkConfigurationSpec{
						NSXProject:             "/orgs/default/projects/project-quality",
						VPCConnectivityProfile: profilePath,
						VPC:                    vpcPath,
					},
				}, true, nil
			})
			patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
				return tc.provider, nil
			})
			patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
				return tc.stack, nil
			})
			validated := false
			var validatedConfigName, validatedProfilePath string
			var allowedWithoutGateway bool
			patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, connectionNC *v1alpha1.VPCNetworkConfiguration, profilePath string, allow bool) (*servicecommon.VPCConnectionStatus, error) {
				validated = true
				validatedConfigName = connectionNC.Name
				validatedProfilePath = profilePath
				allowedWithoutGateway = allow
				return &servicecommon.VPCConnectionStatus{DistributedConnectionReady: tc.distributed, GatewayConnectionReady: tc.gateway}, nil
			})
			created := false
			createReached := errors.New("VPC creation reached")
			patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, _ context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider, _ bool, _ bool) (*model.Vpc, error) {
				created = true
				return nil, createReached
			})

			result, err := r.Reconcile(ctx, req)
			require.Equal(t, tc.provider == vpc.AVILB && tc.stack == v1alpha1.VLANBackedVPC && tc.cachedCondition == "", validated)
			if validated {
				require.True(t, allowedWithoutGateway)
				require.Equal(t, systemNC.Name, validatedConfigName)
				require.Equal(t, systemNC.Spec.VPCConnectivityProfile, validatedProfilePath)
			}
			require.Equal(t, tc.create, created)
			if tc.create {
				require.ErrorIs(t, err, createReached)
			} else {
				require.NoError(t, err)
				require.Equal(t, common.ResultRequeueAfter60sec, result)
			}
		})
	}
}

func TestNetworkInfoReconciler_Reconcile(t *testing.T) {
	type args struct {
		req controllerruntime.Request
	}
	requestArgs := args{
		req: controllerruntime.Request{NamespacedName: types.NamespacedName{Namespace: "ns1", Name: "name"}},
	}
	const precreatedConfigName = "pre-vpc-nc"
	const precreatedVPCPath = "/orgs/default/projects/project-quality/vpcs/fake-vpc"
	tests := []struct {
		name         string
		prepareFunc  func(*testing.T, *NetworkInfoReconciler, context.Context) *gomonkey.Patches
		args         args
		want         controllerruntime.Result
		wantErr      bool
		wantLBStatus *v1alpha1.VPCInfo
	}{
		{
			name: "Empty",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCsByNamespace", func(_ *vpc.VPCService, _ string) []*model.Vpc {
					return []*model.Vpc{}
				})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultNormal,
			wantErr: false,
		},
		{
			name: "GatewayConnectionReadyInSystemVPC",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, _ context.Context, _ string) (string, error) {
					return servicecommon.SystemVPCNetworkConfigurationName, nil
				})
				patches.ApplyMethod(reflect.TypeOf(&vpc.VPCService{}), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: servicecommon.SystemVPCNetworkConfigurationName},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							VPCConnectivityProfile: "/orgs/default/projects/nsx_operator_e2e_test/vpc-connectivity-profiles/default",
							NSXProject:             "/orgs/default/projects/project-quality",
						},
					}, true, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady: true,
						ServiceClusterReady:    false,
						ServiceClusterReason:   servicecommon.ReasonServiceClusterNotSet,
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "IsSharedVPCNamespaceByNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{ExternalIpBlocks: []string{"fake-ip-block"}}, nil},
					Times:  1,
				}})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultNSXLBSPathByVPC", func(_ *vpc.VPCService, _ string) string {
					return "lbs-path"
				})
				patches.ApplyFunc(r.StatusUpdater.UpdateSuccess,
					func(_ context.Context, _ client.Object, _ common.UpdateSuccessStatusFn, _ ...interface{}) {
					})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCAutoSNATDisabled.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultRequeueAfter60sec,
			wantErr: false,
		},
		{
			name: "ServiceClusterReadyInSystemVPC",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, _ context.Context, _ string) (string, error) {
					return servicecommon.SystemVPCNetworkConfigurationName, nil
				})
				patches.ApplyMethod(reflect.TypeOf(&vpc.VPCService{}), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: servicecommon.SystemVPCNetworkConfigurationName},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							VPCConnectivityProfile: "/orgs/default/projects/nsx_operator_e2e_test/vpc-connectivity-profiles/default",
							NSXProject:             "/orgs/default/projects/project-quality",
						},
					}, true, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady:  false,
						GatewayConnectionReason: servicecommon.ReasonGatewayConnectionNotSet,
						ServiceClusterReady:     true,
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "IsSharedVPCNamespaceByNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{ExternalIpBlocks: []string{"fake-ip-block"}}, nil},
					Times:  1,
				}})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultNSXLBSPathByVPC", func(_ *vpc.VPCService, _ string) string {
					return "lbs-path"
				})
				patches.ApplyFunc(r.StatusUpdater.UpdateSuccess,
					func(_ context.Context, _ client.Object, _ common.UpdateSuccessStatusFn, _ ...interface{}) {
					})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCAutoSNATDisabled.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultRequeueAfter60sec,
			wantErr: false,
		},
		{
			name: "GatewayConnectionReadyInNonSystemVPC",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				require.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "non-system"}}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, _ context.Context, _ string) (string, error) {
					return "non-system", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: "non-system"},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							VPCConnectivityProfile: "/orgs/default/projects/nsx_operator_e2e_test/vpc-connectivity-profiles/default",
							NSXProject:             "/orgs/default/projects/project-quality",
						},
					}, true, nil
				})
				patches.ApplyFunc(getGatewayConnectionStatus, func(_ *v1alpha1.VPCNetworkConfiguration) (bool, string) {
					return true, ""
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					assert.FailNow(t, "should not be called")
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady: true,
						ServiceClusterReady:    false,
						ServiceClusterReason:   servicecommon.ReasonServiceClusterNotSet,
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "IsSharedVPCNamespaceByNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{ExternalIpBlocks: []string{"fake-ip-block"}}, nil},
					Times:  1,
				}})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultNSXLBSPathByVPC", func(_ *vpc.VPCService, _ string) string {
					return "lbs-path"
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCIsReady.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultNormal,
			wantErr: false,
		},
		{
			name: "GatewayConnectionNotReadyInNonSystemVPC",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return "non-system", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVpcConnectivityProfilePathByVpcPath", func(_ *vpc.VPCService, _ string) (string, error) {
					return "connectivity_profile", nil
				})

				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: "non-system"},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							VPCConnectivityProfile: "/orgs/default/projects/nsx_operator_e2e_test/vpc-connectivity-profiles/default",
							NSXProject:             "/orgs/default/projects/project-quality",
						},
					}, true, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					assert.FailNow(t, "should not be called")
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady: true,
						ServiceClusterReady:    false,
						ServiceClusterReason:   servicecommon.ReasonServiceClusterNotSet,
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					assert.FailNow(t, "should not be called")
					return &model.Vpc{}, nil
				})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCConnectionNotReady.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultRequeueAfter60sec,
			wantErr: false,
		},
		{
			name: "AutoSnatEnabledInSystemVPC",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return servicecommon.SystemVPCNetworkConfigurationName, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: servicecommon.SystemVPCNetworkConfigurationName},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							VPCConnectivityProfile: "/orgs/default/projects/nsx_operator_e2e_test/vpc-connectivity-profiles/default",
							NSXProject:             "/orgs/default/projects/project-quality",
						},
					}, true, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady: true,
						ServiceClusterReady:    false,
						ServiceClusterReason:   servicecommon.ReasonServiceClusterNotSet,
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "IsSharedVPCNamespaceByNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{
						ExternalIpBlocks: []string{"fake-ip-block"},
						ServiceGateway: &model.VpcServiceGatewayConfig{
							Enable: servicecommon.Bool(true),
							NatConfig: &model.VpcNatConfig{
								EnableDefaultSnat: servicecommon.Bool(true),
							},
						},
					}, nil},
					Times: 1,
				}})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultNSXLBSPathByVPC", func(_ *vpc.VPCService, _ string) string {
					return "lbs-path"
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultSNATIP", func(_ *vpc.VPCService, _ model.Vpc) (string, error) {
					return "snat-ip", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyFunc(setVPCNetworkConfigurationStatusWithSnatEnabled,
					func(_ context.Context, _ client.Client, _ *v1alpha1.VPCNetworkConfiguration, autoSnatEnabled bool) {
						if !autoSnatEnabled {
							assert.FailNow(t, "should set VPCNetworkConfiguration status with AutoSnatEnabled=true")
						}
					})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCIsReady.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultNormal,
			wantErr: false,
		},
		{
			name: "AutoSnatNotEnabledInSystemVPCForTepMode",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return servicecommon.SystemVPCNetworkConfigurationName, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: servicecommon.SystemVPCNetworkConfigurationName},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							VPCConnectivityProfile: "/orgs/default/projects/nsx_operator_e2e_test/vpc-connectivity-profiles/default",
							NSXProject:             "/orgs/default/projects/project-quality",
						},
					}, true, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady: true,
						ServiceClusterReady:    false,
						ServiceClusterReason:   servicecommon.ReasonServiceClusterNotSet,
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "IsSharedVPCNamespaceByNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{
						ExternalIpBlocks: []string{"fake-ip-block"},
						ServiceGateway:   nil,
					}, nil},
					Times: 1,
				}})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultNSXLBSPathByVPC", func(_ *vpc.VPCService, _ string) string {
					return "lbs-path"
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultSNATIP", func(_ *vpc.VPCService, _ model.Vpc) (string, error) {
					assert.FailNow(t, "should not be called")
					return "", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyFunc(setVPCNetworkConfigurationStatusWithSnatEnabled,
					func(_ context.Context, _ client.Client, _ *v1alpha1.VPCNetworkConfiguration, autoSnatEnabled bool) {
						if autoSnatEnabled {
							assert.FailNow(t, "should set VPCNetworkConfiguration status with AutoSnatEnabled=false")
						}
					})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCAutoSNATDisabled.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultRequeueAfter60sec,
			wantErr: false,
		},
		{
			name: "AutoSnatNotEnabledInSystemVPCForTepLessMode",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return servicecommon.SystemVPCNetworkConfigurationName, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: servicecommon.SystemVPCNetworkConfigurationName},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							VPCConnectivityProfile: "/orgs/default/projects/nsx_operator_e2e_test/vpc-connectivity-profiles/default",
							NSXProject:             "/orgs/default/projects/project-quality",
						},
					}, true, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady: true,
						ServiceClusterReady:    false,
						ServiceClusterReason:   servicecommon.ReasonServiceClusterNotSet,
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "IsSharedVPCNamespaceByNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{
						ExternalIpBlocks: []string{"fake-ip-block"},
						ServiceGateway:   nil,
					}, nil},
					Times: 1,
				}})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultNSXLBSPathByVPC", func(_ *vpc.VPCService, _ string) string {
					return "lbs-path"
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultSNATIP", func(_ *vpc.VPCService, _ model.Vpc) (string, error) {
					assert.FailNow(t, "should not be called")
					return "", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.VLANBackedVPC, nil
				})
				patches.ApplyFunc(setVPCNetworkConfigurationStatusWithSnatEnabled,
					func(_ context.Context, _ client.Client, _ *v1alpha1.VPCNetworkConfiguration, autoSnatEnabled bool, networkStack v1alpha1.NetworkStackType) {
						if autoSnatEnabled {
							assert.FailNow(t, "should set VPCNetworkConfiguration status with AutoSnatEnabled=false")
						}
						require.Equal(t, v1alpha1.VLANBackedVPC, networkStack)
					})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCIsReady.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultNormal,
			wantErr: false,
		},
		{
			name: "AutoSnatEnabledInNonSystemVPC",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				require.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "non-system"}}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return "non-system", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: "non-system"},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							VPCConnectivityProfile: "/orgs/default/projects/nsx_operator_e2e_test/vpc-connectivity-profiles/default",
							NSXProject:             "/orgs/default/projects/project-quality",
						},
					}, true, nil
				})
				patches.ApplyFunc(getGatewayConnectionStatus, func(_ *v1alpha1.VPCNetworkConfiguration) (bool, string) {
					return true, ""
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady: true,
						ServiceClusterReady:    false,
						ServiceClusterReason:   servicecommon.ReasonServiceClusterNotSet,
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "IsSharedVPCNamespaceByNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{
						ExternalIpBlocks: []string{"fake-ip-block"},
						ServiceGateway: &model.VpcServiceGatewayConfig{
							Enable: servicecommon.Bool(true),
							NatConfig: &model.VpcNatConfig{
								EnableDefaultSnat: servicecommon.Bool(true),
							},
						},
					}, nil},
					Times: 1,
				}})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultNSXLBSPathByVPC", func(_ *vpc.VPCService, _ string) string {
					return "lbs-path"
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultSNATIP", func(_ *vpc.VPCService, _ model.Vpc) (string, error) {
					return "snat-ip", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyFunc(setVPCNetworkConfigurationStatusWithSnatEnabled,
					func(_ context.Context, _ client.Client, _ *v1alpha1.VPCNetworkConfiguration, autoSnatEnabled bool) {
						assert.FailNow(t, "should not be called")
					})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCIsReady.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultNormal,
			wantErr: false,
		},
		{
			name: "VPCNetworkConfigurationStatusWithNoExternalIPBlockInSystemVPC",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return servicecommon.SystemVPCNetworkConfigurationName, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: servicecommon.SystemVPCNetworkConfigurationName},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							VPCConnectivityProfile: "/orgs/default/projects/nsx_operator_e2e_test/vpc-connectivity-profiles/default",
							NSXProject:             "/orgs/default/projects/project-quality",
						},
					}, true, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady: true,
						ServiceClusterReady:    false,
						ServiceClusterReason:   servicecommon.ReasonServiceClusterNotSet,
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "IsSharedVPCNamespaceByNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{
						ServiceGateway: nil,
					}, nil},
					Times: 1,
				}})
				patches.ApplyFunc(setVPCNetworkConfigurationStatusWithNoExternalIPBlock,
					func(_ context.Context, _ client.Client, _ *v1alpha1.VPCNetworkConfiguration, _ bool) {
						t.Log("setVPCNetworkConfigurationStatusWithNoExternalIPBlock")
					})

				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultNSXLBSPathByVPC", func(_ *vpc.VPCService, _ string) string {
					return "lbs-path"
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultSNATIP", func(_ *vpc.VPCService, _ model.Vpc) (string, error) {
					return "snat-ip", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyFunc(setVPCNetworkConfigurationStatusWithSnatEnabled,
					func(_ context.Context, _ client.Client, _ *v1alpha1.VPCNetworkConfiguration, autoSnatEnabled bool) {
						if autoSnatEnabled {
							assert.FailNow(t, "should set VPCNetworkConfiguration status with AutoSnatEnabled=false")
						}
					})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCNoExternalIPBlock.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultRequeueAfter60sec,
			wantErr: false,
		},
		{
			name: "Pre-create VPC success case with AVILB",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				require.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "pre-vpc-nc"}}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return "pre-vpc-nc", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVpcConnectivityProfilePathByVpcPath", func(_ *vpc.VPCService, _ string) (string, error) {
					return "connectivity_profile", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: "pre-vpc-nc"},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							NSXProject: "/orgs/default/projects/project-quality",
							VPC:        "/orgs/default/projects/nsx_operator_e2e_test/vpcs/pre-vpc",
						},
					}, true, nil
				})
				patches.ApplyFunc(getGatewayConnectionStatus, func(_ *v1alpha1.VPCNetworkConfiguration) (bool, string) {
					return true, ""
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.AVILB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})

				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBSsFromNSXByVPC", func(_ *vpc.VPCService, _ string) (string, error) {
					return "/orgs/default/projects/project-quality/vpcs/fake-vpc/vpc-lbs/lbs", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{
						ServiceGateway: nil,
					}, nil},
					Times: 1,
				}})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCIsReady.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultNormal,
			wantErr: false,
		},
		{
			name: "Pre-create VPC success case with NSXLB",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				require.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "pre-vpc-nc"}}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return "pre-vpc-nc", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVpcConnectivityProfilePathByVpcPath", func(_ *vpc.VPCService, _ string) (string, error) {
					return "connectivity_profile", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: "pre-vpc-nc"},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							NSXProject: "/orgs/default/projects/project-quality",
							VPC:        "/orgs/default/projects/nsx_operator_e2e_test/vpcs/pre-vpc",
						},
					}, true, nil
				})
				patches.ApplyFunc(getGatewayConnectionStatus, func(_ *v1alpha1.VPCNetworkConfiguration) (bool, string) {
					return true, ""
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})

				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBSsFromNSXByVPC", func(_ *vpc.VPCService, _ string) (string, error) {
					return "/orgs/default/projects/project-quality/vpcs/fake-vpc/vpc-lbs/lbs", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady: true,
						ServiceClusterReady:    false,
						ServiceClusterReason:   servicecommon.ReasonServiceClusterNotSet,
					}, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{
						ServiceGateway: nil,
					}, nil},
					Times: 2,
				}})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, interfaceID string) (string, error) {
					assert.Equal(t, "gateway-interface", interfaceID)
					return "100.64.0.3", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCIsReady.getNSNetworkCondition()))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultNormal,
			wantErr: false,
		},
		{
			name: "Pre-create VPC without attachment",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				require.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{Name: precreatedConfigName},
					Spec: v1alpha1.VPCNetworkConfigurationSpec{
						NSXProject: "/orgs/default/projects/project-quality",
						VPC:        precreatedVPCPath,
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return precreatedConfigName, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVpcConnectivityProfilePathByVpcPath", func(_ *vpc.VPCService, _ string) (string, error) {
					return "", nil
				})
				patches.ApplyFunc(getGatewayConnectionStatus, func(_ *v1alpha1.VPCNetworkConfiguration) (bool, string) {
					return true, ""
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.AVILB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String(precreatedVPCPath),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})

				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCIsReady.getNSNetworkCondition()))
					})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				return patches
			},
			args:         requestArgs,
			want:         common.ResultNormal,
			wantErr:      false,
			wantLBStatus: &v1alpha1.VPCInfo{Name: "vpc-name", VPCPath: precreatedVPCPath},
		},
		{
			name: "Restore Avi VPC retries empty subnet status without an attachment",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				require.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{Name: precreatedConfigName},
					Spec: v1alpha1.VPCNetworkConfigurationSpec{
						NSXProject: "/orgs/default/projects/project-quality",
						VPC:        precreatedVPCPath,
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return precreatedConfigName, nil
				})
				// Return empty connectivity profile path to simulate VPC without attachment
				patches.ApplyMethod(reflect.TypeOf(r), "GetVpcConnectivityProfilePathByVpcPath", func(_ *NetworkInfoReconciler, _ string) (string, error) {
					return "", nil
				})
				patches.ApplyFunc(getGatewayConnectionStatus, func(_ *v1alpha1.VPCNetworkConfiguration) (bool, string) {
					return true, ""
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.AVILB, nil
				})
				r.restoreMode = true
				// Return VPC with LoadBalancerVpcEndpoint.Enabled = true to trigger AVI LB path retrieval
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider, _ bool, restoreMode bool) (*model.Vpc, error) {
					require.True(t, restoreMode)
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String(precreatedVPCPath),
						Id:          servicecommon.String("vpc-id"),
						LoadBalancerVpcEndpoint: &model.LoadBalancerVPCEndpoint{
							Enabled: servicecommon.Bool(true),
						},
					}, nil
				})
				subnetClient := vpcs.NewSubnetsClient(nil)
				statusClient := subnets.NewStatusClient(nil)
				r.Service.NSXClient.SubnetsClient = subnetClient
				r.Service.NSXClient.SubnetStatusClient = statusClient
				gets, lists := 0, 0
				patches.ApplyMethodFunc(reflect.TypeOf(subnetClient), "Get", func(_, _, _, _ string) (model.VpcSubnet, error) {
					gets++
					return model.VpcSubnet{Path: servicecommon.String(precreatedVPCPath + "/subnets/avi-subnet")}, nil
				})
				patches.ApplyMethodFunc(reflect.TypeOf(statusClient), "List", func(_, _, _, _ string) (model.VpcSubnetStatusListResult, error) {
					lists++
					if lists == 1 {
						return model.VpcSubnetStatusListResult{}, nil
					}
					return model.VpcSubnetStatusListResult{Results: []model.VpcSubnetStatus{{NetworkAddress: servicecommon.String("100.64.0.0/24")}}}, nil
				})
				t.Cleanup(func() {
					assert.Equal(t, 1, gets)
					assert.Equal(t, 2, lists)
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCIsReady.getNSNetworkCondition()))
					})
				return patches
			},
			args:         requestArgs,
			want:         common.ResultNormal,
			wantErr:      false,
			wantLBStatus: &v1alpha1.VPCInfo{Name: "vpc-name", VPCPath: precreatedVPCPath, AVISESubnetPath: precreatedVPCPath + "/subnets/avi-subnet"},
		},
		{
			name: "Pre-create VPC without attachment with NSXLB",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				require.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{Name: precreatedConfigName},
					Spec: v1alpha1.VPCNetworkConfigurationSpec{
						NSXProject: "/orgs/default/projects/project-quality",
						VPC:        precreatedVPCPath,
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return precreatedConfigName, nil
				})
				// Return empty connectivity profile path to simulate VPC without attachment
				patches.ApplyMethod(reflect.TypeOf(r), "GetVpcConnectivityProfilePathByVpcPath", func(_ *NetworkInfoReconciler, _ string) (string, error) {
					return "", nil
				})
				patches.ApplyFunc(getGatewayConnectionStatus, func(_ *v1alpha1.VPCNetworkConfiguration) (bool, string) {
					return true, ""
				})
				// Use NSXLB provider to verify GetLBSsFromNSXByVPC is NOT called when connectivity profile is empty
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String(precreatedVPCPath),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})
				// This should NOT be called when vpcConnectivityProfilePath is empty
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBSsFromNSXByVPC", func(_ *vpc.VPCService, _ string) (string, error) {
					assert.FailNow(t, "GetLBSsFromNSXByVPC should not be called when vpcConnectivityProfilePath is empty")
					return "", nil
				})
				// This should NOT be called when vpcConnectivityProfilePath is empty
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					assert.FailNow(t, "GetNSXLBSNATIP should not be called when vpcConnectivityProfilePath is empty")
					return "", nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCIsReady.getNSNetworkCondition()))
					})
				return patches
			},
			args:         requestArgs,
			want:         common.ResultNormal,
			wantErr:      false,
			wantLBStatus: &v1alpha1.VPCInfo{Name: "vpc-name", VPCPath: precreatedVPCPath},
		},
		{
			name: "NSX LB SNAT IP failure",
			prepareFunc: func(t *testing.T, r *NetworkInfoReconciler, ctx context.Context) (patches *gomonkey.Patches) {
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.NetworkInfo{
					ObjectMeta: metav1.ObjectMeta{
						Namespace: requestArgs.req.Namespace,
						Name:      requestArgs.req.Name,
					},
				}))
				assert.NoError(t, r.Client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "system",
					},
				}))
				patches = gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (string, error) {
					return servicecommon.SystemVPCNetworkConfigurationName, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{Name: servicecommon.SystemVPCNetworkConfigurationName},
						Spec: v1alpha1.VPCNetworkConfigurationSpec{
							VPCConnectivityProfile: "/orgs/default/projects/nsx_operator_e2e_test/vpc-connectivity-profiles/default",
							NSXProject:             "/orgs/default/projects/project-quality",
						},
					}, true, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*servicecommon.VPCConnectionStatus, error) {
					return &servicecommon.VPCConnectionStatus{
						GatewayConnectionReady: true,
						ServiceClusterReady:    false,
						ServiceClusterReason:   servicecommon.ReasonServiceClusterNotSet,
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
					return vpc.NSXLB, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, ctx context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider) (*model.Vpc, error) {
					return &model.Vpc{
						DisplayName: servicecommon.String("vpc-name"),
						Path:        servicecommon.String("/orgs/default/projects/project-quality/vpcs/fake-vpc"),
						Id:          servicecommon.String("vpc-id"),
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "IsSharedVPCNamespaceByNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethodSeq(reflect.TypeOf(r.Service.Service.NSXClient.VPCConnectivityProfilesClient), "Get", []gomonkey.OutputCell{{
					Values: gomonkey.Params{model.VpcConnectivityProfile{
						ExternalIpBlocks: []string{"fake-ip-block"},
						ServiceGateway: &model.VpcServiceGatewayConfig{
							Enable:           servicecommon.Bool(true),
							EdgeClusterPaths: []string{"fake-edge-cluster-path"},
						},
					}, nil},
					Times: 1,
				}})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultNSXLBSPathByVPC", func(_ *vpc.VPCService, _ string) string {
					return "lbs-path"
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultSNATIP", func(_ *vpc.VPCService, _ model.Vpc) (string, error) {
					assert.FailNow(t, "should not be called")
					return "", nil
				})
				patches.ApplyFunc(setVPCNetworkConfigurationStatusWithSnatEnabled,
					func(_ context.Context, _ client.Client, _ *v1alpha1.VPCNetworkConfiguration, autoSnatEnabled bool) {
						if autoSnatEnabled {
							assert.FailNow(t, "should set VPCNetworkConfiguration status with AutoSnatEnabled=false")
						}
					})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, _ string) (string, error) {
					return "", fmt.Errorf("tier1 uplink port IP not found")
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
					return v1alpha1.FullStackVPC, nil
				})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCNSXLBSNATIPError.getNSNetworkCondition(fmt.Errorf("tier1 uplink port IP not found"))))
					})
				return patches
			},
			args:    requestArgs,
			want:    common.ResultRequeueAfter10sec,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns1 := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: "ns1"},
			}
			r := createNetworkInfoReconciler([]client.Object{ns1})
			v1alpha1.AddToScheme(r.Scheme)
			ctx := context.TODO()
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc(t, r, ctx)
				defer patches.Reset()
			}
			got, err := r.Reconcile(ctx, tt.args.req)
			if (err != nil) != tt.wantErr {
				t.Errorf("Reconcile() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Reconcile() got = %v, want %v", got, tt.want)
			}
			if tt.wantLBStatus != nil {
				nc := &v1alpha1.VPCNetworkConfiguration{}
				require.NoError(t, r.Client.Get(ctx, types.NamespacedName{Name: precreatedConfigName}, nc))
				require.Equal(t, []v1alpha1.VPCInfo{*tt.wantLBStatus}, nc.Status.VPCs)
			}
		})
	}
}

func TestNetworkInfoReconciler_deleteStaleVPCs(t *testing.T) {
	testCases := []struct {
		name                            string
		prepareFuncs                    func(r *NetworkInfoReconciler) *gomonkey.Patches
		existingVPCNetworkConfiguration *v1alpha1.VPCNetworkConfiguration
		expectErrStr                    string
	}{
		{
			name: "no VPC exists for the Namespace,, skip deletion",
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCsByNamespace", func(_ *vpc.VPCService, _ string) []*model.Vpc {
					return []*model.Vpc{}
				})
				return patches
			},
		},
		{
			name: "NSX VPC is used by a valid Namespace,, skip deletion",
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCsByNamespace", func(_ *vpc.VPCService, _ string) []*model.Vpc {
					return []*model.Vpc{
						{Tags: []model.Tag{
							{Scope: servicecommon.String(servicecommon.TagScopeNamespaceUID), Tag: servicecommon.String("vpc1")},
						}},
					}
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(r), "listNamespaceCRsNameIDSet", func(_ *NetworkInfoReconciler, _ context.Context) (sets.Set[string], sets.Set[string], error) {
					return sets.Set[string]{}, sets.New[string]("vpc1"), nil
				})
				return patches
			},
		},
		{
			name: "failed to delete VPC",
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCsByNamespace", func(_ *vpc.VPCService, _ string) []*model.Vpc {
					return []*model.Vpc{
						{
							Tags: []model.Tag{
								{Scope: servicecommon.String(servicecommon.TagScopeNamespaceUID), Tag: servicecommon.String("vpc1")},
							},
							Path: servicecommon.String("/orgs/default/projects/default/vpcs/vpc1"),
						},
					}
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(r), "listNamespaceCRsNameIDSet", func(_ *NetworkInfoReconciler, _ context.Context) (sets.Set[string], sets.Set[string], error) {
					return sets.Set[string]{}, sets.Set[string]{}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "DeleteVPC", func(_ *vpc.VPCService, _ string) error {
					return fmt.Errorf("delete failed")
				})
				return patches
			},
			expectErrStr: "delete failed",
		},
		{
			name: "successful deletion of VPCs",
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCsByNamespace", func(_ *vpc.VPCService, _ string) []*model.Vpc {
					return []*model.Vpc{
						{
							Tags: []model.Tag{
								{Scope: servicecommon.String(servicecommon.TagScopeNamespaceUID), Tag: servicecommon.String("vpc1")},
							},
							Path: servicecommon.String("/orgs/default/projects/default/vpcs/vpc1"),
						},
					}
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(r), "listNamespaceCRsNameIDSet", func(_ *NetworkInfoReconciler, _ context.Context) (sets.Set[string], sets.Set[string], error) {
					return sets.Set[string]{}, sets.Set[string]{}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "DeleteVPC", func(_ *vpc.VPCService, _ string) error {
					return nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfigByNamespace", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return nil, nil
				})
				return patches
			},
		},
		{
			name: "successful deletion of VPCs And update delete stale VPCs in status",
			existingVPCNetworkConfiguration: &v1alpha1.VPCNetworkConfiguration{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "fakeNetworkconfigName"},
				Spec:       v1alpha1.VPCNetworkConfigurationSpec{},
				Status: v1alpha1.VPCNetworkConfigurationStatus{
					VPCs: []v1alpha1.VPCInfo{
						{
							Name: "fakeDisplayName2",
						},
						{
							Name: "fakeDisplayName1",
						},
					},
				},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCsByNamespace", func(_ *vpc.VPCService, _ string) []*model.Vpc {
					return []*model.Vpc{
						{
							Tags: []model.Tag{
								{Scope: servicecommon.String(servicecommon.TagScopeNamespaceUID), Tag: servicecommon.String("vpc1")},
							},
							Path:        servicecommon.String("/orgs/default/projects/default/vpcs/vpc1"),
							DisplayName: servicecommon.String("fakeDisplayName1"),
						},
					}
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(r), "listNamespaceCRsNameIDSet", func(_ *NetworkInfoReconciler, _ context.Context) (sets.Set[string], sets.Set[string], error) {
					return sets.Set[string]{}, sets.Set[string]{}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "DeleteVPC", func(_ *vpc.VPCService, _ string) error {
					return nil
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(r), "listVPCsByNetworkConfigName", func(_ *NetworkInfoReconciler, _ string) ([]*model.Vpc, error) {
					return []*model.Vpc{
						{
							Tags: []model.Tag{
								{Scope: servicecommon.String(servicecommon.TagScopeNamespaceUID), Tag: servicecommon.String("vpc1")},
							},
							Path:        servicecommon.String("/orgs/default/projects/default/vpcs/vpc2"),
							DisplayName: servicecommon.String("fakeDisplayName2"),
						},
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfigByNamespace", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, error) {
					return &v1alpha1.VPCNetworkConfiguration{
						ObjectMeta: metav1.ObjectMeta{
							Name: "fakeNetworkconfigName",
						},
					}, nil
				})
				return patches
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var objs []client.Object
			if tc.existingVPCNetworkConfiguration != nil {
				objs = append(objs, tc.existingVPCNetworkConfiguration)
			}
			r := createNetworkInfoReconciler(objs)

			ctx := context.TODO()
			namespace := "test-ns"

			if tc.prepareFuncs != nil {
				patches := tc.prepareFuncs(r)
				defer patches.Reset()
			}

			err := r.deleteVPCsByNamespace(ctx, namespace)

			if tc.expectErrStr != "" {
				assert.ErrorContains(t, err, tc.expectErrStr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNetworkInfoReconciler_DeleteNetworkInfo(t *testing.T) {
	testCases := []struct {
		name                string
		expectErrStr        string
		expectRes           reconcile.Result
		req                 reconcile.Request
		existingNamespace   *corev1.Namespace
		existingNetworkInfo *v1alpha1.NetworkInfo
		prepareFuncs        func(r *NetworkInfoReconciler) *gomonkey.Patches
	}{
		{
			name:              "Delete NetworkInfo and Namespace not existed",
			existingNamespace: nil,
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCsByNamespace", func(_ *vpc.VPCService, _ string) []*model.Vpc {
					return []*model.Vpc{}
				})
				return patches
			},
			expectErrStr: "",
			expectRes:    common.ResultNormal,
			req:          reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "testNamespace", Name: "testNetworkInfo"}},
		},
		{
			name: "Delete NetworkInfo with delete stale VPC error",
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace", UID: "fakeNamespaceUID"},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCsByNamespace", func(_ *vpc.VPCService, _ string) []*model.Vpc {
					return []*model.Vpc{
						{
							Tags: []model.Tag{
								{Scope: servicecommon.String(servicecommon.TagScopeNamespaceUID), Tag: servicecommon.String("vpc1")},
							},
							Path: servicecommon.String("/orgs/default/projects/default/vpcs/vpc1"),
						},
					}
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "DeleteVPC", func(_ *vpc.VPCService, _ string) error {
					return fmt.Errorf("delete failed")
				})
				return patches
			},
			expectErrStr:        "multiple errors occurred while deleting VPCs",
			existingNetworkInfo: nil,
			expectRes:           common.ResultRequeue,
			req:                 reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "testNamespace", Name: "testNetworkInfo"}},
		},
		{
			name:              "Delete NetworkInfo with finalizer",
			existingNamespace: nil,
			expectErrStr:      "",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta: metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{
					Name: "testNetworkInfo", Namespace: "testNamespace",
					DeletionTimestamp: &metav1.Time{Time: time.Now()}, Finalizers: []string{"test-Finalizers"},
				},
				VPCs: nil,
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.VpcStore), "GetByIndex", func(_ *vpc.VPCStore, key string, value string) []*model.Vpc {
					return nil
				})
				return patches
			},
			expectRes: common.ResultNormal,
			req:       reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "testNamespace", Name: "testNetworkInfo"}},
		},
		{
			name: "Delete NetworkInfo with finalizer error",
			existingNamespace: &corev1.Namespace{
				TypeMeta:   metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace", UID: "fakeNamespaceUID"},
				Spec:       corev1.NamespaceSpec{},
				Status:     corev1.NamespaceStatus{},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.VpcStore), "GetByIndex", func(_ *vpc.VPCStore, key string, value string) []*model.Vpc {
					id := "fakeNamespaceUID"
					scope := servicecommon.TagScopeNamespaceUID
					tag1 := []model.Tag{
						{
							Scope: &scope,
							Tag:   &id,
						},
					}
					name := "name"
					return []*model.Vpc{
						{
							DisplayName: &name,
							Tags:        tag1,
						},
					}
				})
				patches.ApplyPrivateMethod(reflect.TypeOf(r), "deleteVPCs", func(_ *NetworkInfoReconciler, _ context.Context, _ []*model.Vpc, ns string) error {
					return fmt.Errorf("failed to get VPCNetworkConfiguration for Namespace when deleting stale VPCs")
				})
				return patches
			},
			expectErrStr: "failed to get VPCNetworkConfiguration for Namespace when deleting stale VPCs",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				TypeMeta: metav1.TypeMeta{},
				ObjectMeta: metav1.ObjectMeta{
					Name: "testNetworkInfo", Namespace: "testNamespace", UID: "fakeNamespaceUID",
					DeletionTimestamp: &metav1.Time{Time: time.Now()}, Finalizers: []string{"test-Finalizers"},
				},
				VPCs: nil,
			},
			expectRes: common.ResultRequeue,
			req:       reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "testNamespace", Name: "testNetworkInfo"}},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			var objs []client.Object
			if testCase.existingNamespace != nil {
				objs = append(objs, testCase.existingNamespace)
			}
			if testCase.existingNetworkInfo != nil {
				objs = append(objs, testCase.existingNetworkInfo)
			}
			reconciler := createNetworkInfoReconciler(objs)
			ctx := context.Background()

			v1alpha1.AddToScheme(reconciler.Scheme)

			if testCase.prepareFuncs != nil {
				patches := testCase.prepareFuncs(reconciler)
				defer patches.Reset()
			}

			result, err := reconciler.Reconcile(ctx, testCase.req)
			if testCase.expectErrStr != "" {
				assert.ErrorContains(t, err, testCase.expectErrStr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, testCase.expectRes, result)
		})
	}
}

func TestNetworkInfoReconciler_Create(t *testing.T) {
	testCases := []struct {
		name                string
		expectErrStr        string
		expectRes           reconcile.Result
		req                 reconcile.Request
		existingNamespace   *corev1.Namespace
		existingNetworkInfo *v1alpha1.NetworkInfo
		prepareFuncs        func(r *NetworkInfoReconciler) *gomonkey.Patches
	}{
		{
			name: "Create NetworkInfo",
			existingNamespace: &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: "testNamespace", UID: "fakeNamespaceUID"},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCsByNamespace", func(_ *vpc.VPCService, _ string) []*model.Vpc {
					vpcName := "fakeVPCName"
					vpcPath := "fakeVPCPath"
					return []*model.Vpc{
						{
							DisplayName: &vpcName,
							Path:        &vpcPath,
						},
					}
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "IsSharedVPCNamespaceByNS", func(_ *vpc.VPCService, ctx context.Context, _ string) (bool, error) {
					return false, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "DeleteVPC", func(_ *vpc.VPCService, _ string) error {
					return fmt.Errorf("delete failed")
				})
				return patches
			},
			expectErrStr: "failed to locate default NetworkConfig",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{Name: "testNetworkInfo", Namespace: "testNamespace", UID: "fakeNamespaceUID"},
				VPCs:       nil,
			},
			expectRes: common.ResultRequeueAfter10sec,
			req:       reconcile.Request{NamespacedName: types.NamespacedName{Namespace: "testNamespace", Name: "testNetworkInfo"}},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			var objs []client.Object
			if testCase.existingNamespace != nil {
				objs = append(objs, testCase.existingNamespace)
			}
			if testCase.existingNetworkInfo != nil {
				objs = append(objs, testCase.existingNetworkInfo)
			}
			reconciler := createNetworkInfoReconciler(objs)
			ctx := context.Background()

			v1alpha1.AddToScheme(reconciler.Scheme)

			if testCase.prepareFuncs != nil {
				patches := testCase.prepareFuncs(reconciler)
				defer patches.Reset()
			}

			result, err := reconciler.Reconcile(ctx, testCase.req)
			if testCase.expectErrStr != "" {
				assert.ErrorContains(t, err, testCase.expectErrStr)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, testCase.expectRes, result)
		})
	}
}

func TestNetworkInfoReconciler_CollectGarbage(t *testing.T) {
	r := createNetworkInfoReconciler(nil)

	ctx := context.TODO()

	t.Run("no VPCs found in the store", func(t *testing.T) {
		patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "ListVPC", func(_ *vpc.VPCService) []model.Vpc {
			return nil
		})
		defer patches.Reset()

		r.CollectGarbage(ctx)
		// No errors expected
	})

	t.Run("successful garbage collection", func(t *testing.T) {
		patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "ListVPC", func(_ *vpc.VPCService) []model.Vpc {
			vpcPath1 := "/vpc/1"
			vpcPath2 := "/vpc/2"
			return []model.Vpc{{Path: &vpcPath1}, {Path: &vpcPath2}}
		})
		patches.ApplyMethod(reflect.TypeOf(r.Service), "DeleteVPC", func(_ *vpc.VPCService, _ string) error {
			return nil
		})
		defer patches.Reset()

		r.CollectGarbage(ctx)
	})

	t.Run("failed to delete VPC", func(t *testing.T) {
		patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "ListVPC", func(_ *vpc.VPCService) []model.Vpc {
			vpcPath1 := "/vpc/1"
			vpcPath2 := "/vpc/2"
			return []model.Vpc{{Path: &vpcPath1}, {Path: &vpcPath2}}
		})
		patches.ApplyMethod(reflect.TypeOf(r.Service), "DeleteVPC", func(_ *vpc.VPCService, _ string) error {
			return errors.New("deletion error")
		})
		defer patches.Reset()
		r.CollectGarbage(ctx)
	})
}

func TestSyncPreCreatedVpcIPs(t *testing.T) {
	stopSig := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Namespace: "stop",
		},
	}
	getQueuedReqs := func(queue workqueue.TypedRateLimitingInterface[reconcile.Request]) []reconcile.Request {
		var requests []reconcile.Request
		for {
			obj, shutdown := queue.Get()
			if shutdown {
				return requests
			}
			if obj.Namespace == "stop" {
				return requests
			}
			requests = append(requests, obj)
		}
	}

	r := createNetworkInfoReconciler(nil)
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	r.Client = k8sClient
	r.queue = workqueue.NewTypedRateLimitingQueueWithConfig(
		workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
		workqueue.TypedRateLimitingQueueConfig[reconcile.Request]{
			Name: "test",
		})
	defer r.queue.ShuttingDown()

	v1alpha1.AddToScheme(r.Scheme)
	ctx := context.TODO()

	k8sClient.EXPECT().List(ctx, gomock.Any()).Return(nil).Do(
		func(_ context.Context, list client.ObjectList, opts ...*client.ListOption) error {
			networkInfos, _ := list.(*v1alpha1.NetworkInfoList)
			networkInfos.Items = []v1alpha1.NetworkInfo{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: "ns1"},
					VPCs: []v1alpha1.VPCState{
						{PrivateIPs: []string{"1.1.1.0/24"}},
					},
				}, {
					ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: "ns2"},
					VPCs: []v1alpha1.VPCState{
						{PrivateIPs: []string{"1.1.1.0/24"}},
					},
				}, {
					ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: "ns3"},
					VPCs: []v1alpha1.VPCState{
						{PrivateIPs: []string{"1.1.1.0/24", "1.1.2.0/24"}},
					},
				}, {
					ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: "ns5"},
				}, {
					ObjectMeta: metav1.ObjectMeta{Name: "net1", Namespace: "ns6"},
					VPCs: []v1alpha1.VPCState{
						{PrivateIPs: []string{"1.1.1.0/24"}},
					},
				},
			}

			return nil
		})

	patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetAllVPCsFromNSX", func(_ *vpc.VPCService) map[string]model.Vpc {
		return map[string]model.Vpc{
			"/orgs/default/projects/p1/vpcs/vpc1": {
				PrivateIps: []string{"1.1.1.0/24"},
			},
			"/orgs/default/projects/p1/vpcs/vpc2": {
				PrivateIps: []string{"1.1.1.0/24", "1.1.2.0/24"},
			},
			"/orgs/default/projects/p1/vpcs/vpc3": {
				PrivateIps: []string{"1.1.1.0/24", "1.1.3.0/24"},
			},
			"/orgs/default/projects/p1/vpcs/vpc5": {
				PrivateIps: []string{"1.1.1.0/24"},
			},
		}
	})
	patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNamespacesWithPreCreatedVPCs", func(_ *vpc.VPCService) (map[string]string, error) {
		return map[string]string{
			"ns1": "/orgs/default/projects/p1/vpcs/vpc1",
			"ns2": "/orgs/default/projects/p1/vpcs/vpc2",
			"ns3": "/orgs/default/projects/p1/vpcs/vpc3",
			"ns4": "/orgs/default/projects/p1/vpcs/vpc4",
			"ns5": "/orgs/default/projects/p1/vpcs/vpc5",
			"ns6": "/orgs/default/projects/p1/vpcs/vpc6",
		}, nil
	})
	defer patches.Reset()

	expRequests := []reconcile.Request{
		{NamespacedName: types.NamespacedName{Name: "net1", Namespace: "ns1"}},
		{NamespacedName: types.NamespacedName{Name: "net1", Namespace: "ns2"}},
		{NamespacedName: types.NamespacedName{Name: "net1", Namespace: "ns3"}},
		{NamespacedName: types.NamespacedName{Name: "net1", Namespace: "ns6"}},
	}

	r.syncPreCreatedVpcs(ctx)
	r.queue.Add(stopSig)
	requests := getQueuedReqs(r.queue)
	assert.ElementsMatch(t, expRequests, requests)
}

func TestListVPCsByNetworkConfigName(t *testing.T) {
	r := &NetworkInfoReconciler{
		Service: &vpc.VPCService{},
	}
	patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNamespacesByNetworkconfigName", func(_ *vpc.VPCService, _c string) ([]string, error) {
		return []string{"ns1", "ns2"}, nil
	})
	patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCsByNamespace", func(_ *vpc.VPCService, ns string) []*model.Vpc {
		if ns == "ns1" {
			return []*model.Vpc{{Id: servicecommon.String("vpc1")}}
		}
		return []*model.Vpc{{Id: servicecommon.String("vpc2")}}
	})
	defer patches.Reset()
	expVPCs := []*model.Vpc{{Id: servicecommon.String("vpc1")}, {Id: servicecommon.String("vpc2")}}
	actVPCs, err := r.listVPCsByNetworkConfigName("nc1")
	assert.Nil(t, err)
	assert.ElementsMatch(t, expVPCs, actVPCs)
}

func TestNetworkInfoReconciler_StartController(t *testing.T) {
	fakeClient := fake.NewClientBuilder().WithObjects().Build()
	vpcService := &vpc.VPCService{
		Service: servicecommon.Service{
			Client: fakeClient,
		},
	}
	ipblocksInfoService := &ipblocksinfo.IPBlocksInfoService{
		Service: servicecommon.Service{
			Client: fakeClient,
		},
	}
	mockMgr := &MockManager{scheme: runtime.NewScheme()}
	patches := gomonkey.ApplyFunc((*NetworkInfoReconciler).setupWithManager, func(r *NetworkInfoReconciler, mgr manager.Manager) error {
		return nil
	})
	patches.ApplyFunc((*NetworkInfoReconciler).syncPreCreatedVpcs, func(r *NetworkInfoReconciler, ctx context.Context) {
	})
	patches.ApplyFunc(common.GenericGarbageCollector, func(cancel chan bool, timeout time.Duration, f func(ctx context.Context) error) {
	})
	defer patches.Reset()
	r := NewNetworkInfoReconciler(mockMgr, vpcService, ipblocksInfoService)
	err := r.StartController(mockMgr, nil)
	assert.Nil(t, err)
	// Sleep to make sure the patches are reset after the goroutine in StartController get executed
	time.Sleep(time.Second)
}

func TestNetworkInfoReconciler_RestoreReconcile(t *testing.T) {
	defaultReq := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Namespace: "testNamespace",
			Name:      "testNetworkInfo",
		},
	}
	testCases := []struct {
		name                string
		expectErrStr        string
		expectReq           reconcile.Request
		existingNetworkInfo *v1alpha1.NetworkInfo
		prepareFuncs        func(r *NetworkInfoReconciler) *gomonkey.Patches
	}{
		{
			name:                "NSX version not support",
			expectErrStr:        "",
			expectReq:           defaultReq,
			existingNetworkInfo: nil,
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
		},
		{
			name:                "Failed to list NetworkInfo CR",
			expectErrStr:        "failed to get NetworkInfo restore list: failed to list NetworkInfo",
			expectReq:           defaultReq,
			existingNetworkInfo: nil,
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				mockCtl := gomock.NewController(t)
				k8sClient := mock_client.NewMockClient(mockCtl)
				ctx := context.TODO()
				k8sClient.EXPECT().List(ctx, gomock.Any()).Return(fmt.Errorf("failed to list NetworkInfo"))
				r.Client = k8sClient
				return patches
			},
		},
		{
			name:         "Failed to validate pre-created VPC",
			expectErrStr: "failed to get NetworkInfo restore list: failed to check pre-created VPC",
			expectReq:    defaultReq,
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "networkinfo1",
				},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNamespacesWithPreCreatedVPCs", func(_ *vpc.VPCService) (map[string]string, error) {
					return nil, fmt.Errorf("failed to check pre-created VPC")
				})
				return patches
			},
		},
		{
			name:         "NetworkInfo doesn't contain VPCs",
			expectErrStr: "",
			expectReq:    defaultReq,
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "networkinfo1",
				},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetCurrentVPCsByNamespace", func(_ *vpc.VPCService, _ context.Context, _ string) []*model.Vpc {
					assert.FailNow(t, "should not be called")
					return nil
				})
				return patches
			},
		},
		{
			name:         "Skip pre-created VPC",
			expectErrStr: "",
			expectReq:    defaultReq,
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "networkinfo1",
				},
				VPCs: []v1alpha1.VPCState{
					{
						Name: "vpc1",
					},
				},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNamespacesWithPreCreatedVPCs", func(_ *vpc.VPCService) (map[string]string, error) {
					return map[string]string{
						"ns1": "vpc1",
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetCurrentVPCsByNamespace", func(_ *vpc.VPCService, _ context.Context, _ string) []*model.Vpc {
					assert.FailNow(t, "should not be called")
					return nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCFromNSXByPath", func(_ *vpc.VPCService, vpcPath string) (*model.Vpc, error) {
					return &model.Vpc{}, nil
				})
				return patches
			},
		},
		{
			name:         "Pre-created VPC not exists",
			expectErrStr: "",
			expectReq:    defaultReq,
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "networkinfo1",
				},
				VPCs: []v1alpha1.VPCState{
					{
						Name: "vpc1",
					},
				},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNamespacesWithPreCreatedVPCs", func(_ *vpc.VPCService) (map[string]string, error) {
					return map[string]string{
						"ns1": "vpc1",
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetCurrentVPCsByNamespace", func(_ *vpc.VPCService, _ context.Context, _ string) []*model.Vpc {
					assert.FailNow(t, "should not be called")
					return nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCFromNSXByPath", func(_ *vpc.VPCService, vpcPath string) (*model.Vpc, error) {
					return nil, nsxutil.NewNSXApiError(&model.ApiError{}, stderrors.ErrorType_NOT_FOUND)
				})
				patches.ApplyFunc(setNSNetworkReadyCondition,
					func(ctx context.Context, client client.Client, nsName string, condition *corev1.NamespaceCondition) {
						require.True(t, nsConditionEquals(*condition, *nsMsgVPCCreateUpdateError.getNSNetworkCondition(fmt.Errorf("pre-created VPC is not found in NSX: vpc1"))))
					})
				return patches
			},
		},
		{
			name:         "Pre-created VPC get failure",
			expectErrStr: "mock GetVPCFromNSXByPath error",
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "networkinfo1",
				},
				VPCs: []v1alpha1.VPCState{
					{
						Name: "vpc1",
					},
				},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNamespacesWithPreCreatedVPCs", func(_ *vpc.VPCService) (map[string]string, error) {
					return map[string]string{
						"ns1": "vpc1",
					}, nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetCurrentVPCsByNamespace", func(_ *vpc.VPCService, _ context.Context, _ string) []*model.Vpc {
					assert.FailNow(t, "should not be called")
					return nil
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCFromNSXByPath", func(_ *vpc.VPCService, vpcPath string) (*model.Vpc, error) {
					return nil, errors.New("mock GetVPCFromNSXByPath error")
				})
				return patches
			},
		},
		{
			name:         "NSX VPC exists",
			expectErrStr: "",
			expectReq:    defaultReq,
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "networkinfo1",
				},
				VPCs: []v1alpha1.VPCState{
					{
						Name: "vpc1",
					},
				},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetCurrentVPCsByNamespace", func(_ *vpc.VPCService, _ context.Context, _ string) []*model.Vpc {
					return []*model.Vpc{
						{
							DisplayName: servicecommon.String("vpc1"),
						},
					}
				})
				patches.ApplyMethod(reflect.TypeOf(r), "Reconcile", func(_ *NetworkInfoReconciler, _ context.Context, req controllerruntime.Request) (controllerruntime.Result, error) {
					assert.FailNow(t, "should not be called")
					return common.ResultNormal, nil
				})
				return patches
			},
		},
		{
			name:         "Collect NetworkInfo",
			expectErrStr: "",
			expectReq:    defaultReq,
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "networkinfo1",
				},
				VPCs: []v1alpha1.VPCState{
					{
						Name: "vpc1",
					},
				},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetCurrentVPCsByNamespace", func(_ *vpc.VPCService, _ context.Context, _ string) []*model.Vpc {
					return []*model.Vpc{}
				})
				patches.ApplyMethod(reflect.TypeOf(r), "Reconcile", func(_ *NetworkInfoReconciler, _ context.Context, req controllerruntime.Request) (controllerruntime.Result, error) {
					expectReq := reconcile.Request{
						NamespacedName: types.NamespacedName{
							Namespace: "ns1",
							Name:      "networkinfo1",
						},
					}
					assert.Equal(t, req, expectReq)
					return common.ResultNormal, nil
				})
				return patches
			},
		},
		{
			name:         "Reconcile fail",
			expectErrStr: "failed to restore NetworkInfo ns1/networkinfo1, error: reconcile failed",
			expectReq:    defaultReq,
			existingNetworkInfo: &v1alpha1.NetworkInfo{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "networkinfo1",
				},
				VPCs: []v1alpha1.VPCState{
					{
						Name: "vpc1",
					},
				},
			},
			prepareFuncs: func(r *NetworkInfoReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return true
				})
				patches.ApplyMethod(reflect.TypeOf(r.Service), "GetCurrentVPCsByNamespace", func(_ *vpc.VPCService, _ context.Context, _ string) []*model.Vpc {
					return []*model.Vpc{}
				})
				patches.ApplyMethod(reflect.TypeOf(r), "Reconcile", func(_ *NetworkInfoReconciler, _ context.Context, req controllerruntime.Request) (controllerruntime.Result, error) {
					expectReq := reconcile.Request{
						NamespacedName: types.NamespacedName{
							Namespace: "ns1",
							Name:      "networkinfo1",
						},
					}
					assert.Equal(t, req, expectReq)
					return common.ResultRequeue, fmt.Errorf("reconcile failed")
				})
				return patches
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			var objs []client.Object
			if testCase.existingNetworkInfo != nil {
				objs = append(objs, testCase.existingNetworkInfo)
			}
			reconciler := createNetworkInfoReconciler(objs)
			v1alpha1.AddToScheme(reconciler.Scheme)
			if testCase.prepareFuncs != nil {
				patches := testCase.prepareFuncs(reconciler)
				if patches != nil {
					defer patches.Reset()
				}
			}
			err := reconciler.RestoreReconcile()
			if testCase.expectErrStr != "" {
				assert.ErrorContains(t, err, testCase.expectErrStr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestNetworkInfoReconciler_UpdateDefaultSubnetSet(t *testing.T) {
	subnetSet := &v1alpha1.SubnetSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod-default",
			Namespace: "ns-1",
			Labels:    map[string]string{servicecommon.LabelDefaultNetwork: "pod"},
		},
		Spec: v1alpha1.SubnetSetSpec{
			AccessMode:     "Public",
			IPv4SubnetSize: 32,
		},
	}
	testCases := []struct {
		name                string
		hasCIDR             bool
		hasPrecreatedSubnet bool
		subnetSetList       []client.Object
		expectErrStr        string
	}{
		{
			name:                "Create default SubnetSet",
			hasCIDR:             true,
			hasPrecreatedSubnet: false,
		},
		{
			name:                "Delete default SubnetSet 1",
			hasCIDR:             false,
			hasPrecreatedSubnet: false,
			subnetSetList:       []client.Object{subnetSet},
		},
		{
			name:                "Delete default SubnetSet 2",
			hasCIDR:             false,
			hasPrecreatedSubnet: true,
			subnetSetList:       []client.Object{subnetSet},
		},
		{
			name:                "Existing default SubnetSet",
			hasCIDR:             true,
			hasPrecreatedSubnet: false,
			subnetSetList:       []client.Object{subnetSet},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := createNetworkInfoReconciler(tc.subnetSetList)
			ctx := context.TODO()

			err := r.updateDefaultSubnetSet(ctx, "pod", "ns-1", 32, tc.hasCIDR, tc.hasPrecreatedSubnet)
			if tc.expectErrStr != "" {
				assert.ErrorContains(t, err, tc.expectErrStr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

type MockManager struct {
	controllerruntime.Manager
	client client.Client
	scheme *runtime.Scheme
}

func (m *MockManager) GetClient() client.Client {
	return m.client
}

func (m *MockManager) GetAPIReader() client.Reader {
	return m.client
}

func (m *MockManager) GetScheme() *runtime.Scheme {
	return m.scheme
}

func (m *MockManager) GetEventRecorderFor(name string) record.EventRecorder {
	return nil
}

func (m *MockManager) Add(runnable manager.Runnable) error {
	return nil
}

func (m *MockManager) Start(context.Context) error {
	return nil
}
