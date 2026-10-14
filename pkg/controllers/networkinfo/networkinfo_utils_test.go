/* Copyright © 2024 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package networkinfo

import (
	"context"
	"fmt"
	"io"
	"syscall"
	"testing"

	gomonkey "github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	apitypes "k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	mock_client "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

func TestSetVPCNetworkConfigurationStatusWithLBSRetriesTransientErrors(t *testing.T) {
	resource := schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "vpcnetworkconfigurations"}
	conflict := apierrors.NewConflict(resource, "system", fmt.Errorf("stale resource version"))
	forbidden := apierrors.NewForbidden(resource, "system", fmt.Errorf("RBAC denied"))
	for _, tc := range []struct {
		name       string
		readErr    error
		writeErr   error
		failAlways bool
		committed  bool
		wantErr    error
		wantReads  int
		wantWrites int
	}{
		{name: "API server unavailable on read", readErr: apierrors.NewServiceUnavailable("not ready"), wantReads: 2, wantWrites: 1},
		{name: "connection reset on read", readErr: syscall.ECONNRESET, wantReads: 2, wantWrites: 1},
		{name: "timed out read", readErr: context.DeadlineExceeded, wantReads: 2, wantWrites: 1},
		{name: "rate limited on write", writeErr: apierrors.NewTooManyRequests("rate limited", 1), wantReads: 2, wantWrites: 2},
		{name: "committed write with lost response", writeErr: io.EOF, committed: true, wantReads: 2, wantWrites: 1},
		{name: "conflict retries exhausted", writeErr: conflict, failAlways: true, wantErr: conflict, wantReads: 5, wantWrites: 5},
		{name: "forbidden write", writeErr: forbidden, wantErr: forbidden, wantReads: 1, wantWrites: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			nc := &v1alpha1.VPCNetworkConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "system"}}
			reads, writes := 0, 0
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nc).
				WithStatusSubresource(nc).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					reads++
					if reads == 1 && tc.readErr != nil {
						return tc.readErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					writes++
					if tc.writeErr != nil && (writes == 1 || tc.failAlways) {
						if tc.committed {
							require.NoError(t, c.SubResource(subresource).Update(ctx, obj, opts...))
						}
						return tc.writeErr
					}
					return c.SubResource(subresource).Update(ctx, obj, opts...)
				},
			}).Build()

			err := setVPCNetworkConfigurationStatusWithLBS(ctx, kubeClient, kubeClient, nc.Name, "system-vpc", "/subnets/avi", "", "/vpcs/system")
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantReads, reads)
			require.Equal(t, tc.wantWrites, writes)
		})
	}
}

func TestSetVPCNetworkConfigurationStatusWithLBSRereadsAfterConflict(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	const vpcPath = "/vpcs/system"
	const aviPath = vpcPath + "/subnets/avi"
	nc := &v1alpha1.VPCNetworkConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "system"}}
	key := client.ObjectKeyFromObject(nc)
	condition := v1alpha1.Condition{Type: v1alpha1.GatewayConnectionReady, Status: corev1.ConditionTrue}
	writes := 0
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(nc).
		WithStatusSubresource(nc).WithInterceptorFuncs(interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			writes++
			if writes == 1 {
				latest := &v1alpha1.VPCNetworkConfiguration{}
				require.NoError(t, c.Get(ctx, key, latest))
				latest.Status.Conditions = []v1alpha1.Condition{condition}
				latest.Status.VPCs = []v1alpha1.VPCInfo{{VPCPath: vpcPath, AVISESubnetPath: aviPath}}
				require.NoError(t, c.Status().Update(ctx, latest))
			}
			return c.SubResource(subresource).Update(ctx, obj, opts...)
		},
	}).Build()

	require.NoError(t, setVPCNetworkConfigurationStatusWithLBS(ctx, kubeClient, kubeClient, nc.Name, "system-vpc", "", "", vpcPath))
	require.Equal(t, 2, writes)
	require.NoError(t, kubeClient.Get(ctx, key, nc))
	require.Equal(t, []v1alpha1.Condition{condition}, nc.Status.Conditions)
	require.Equal(t, []v1alpha1.VPCInfo{{Name: "system-vpc", VPCPath: vpcPath, AVISESubnetPath: aviPath}}, nc.Status.VPCs)
}

func TestSetVPCNetworkConfigurationStatusWithLBSPreservesAVIHistory(t *testing.T) {
	const vpcPath = "/orgs/default/projects/default/vpcs/system-vpc"
	const oldSubnetPath = vpcPath + "/subnets/avi-se-subnet"
	for _, tc := range []struct {
		name           string
		vpcPath        string
		subnetPath     string
		wantSubnetPath string
	}{
		{name: "preserve history on empty path", vpcPath: vpcPath, wantSubnetPath: oldSubnetPath},
		{name: "update with new path", vpcPath: vpcPath, subnetPath: vpcPath + "/subnets/new-avi-se-subnet", wantSubnetPath: vpcPath + "/subnets/new-avi-se-subnet"},
		{name: "do not inherit history from another VPC", vpcPath: vpcPath + "-replacement"},
		{name: "do not inherit history without VPC identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			nc := &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: common.SystemVPCNetworkConfigurationName},
				Status: v1alpha1.VPCNetworkConfigurationStatus{VPCs: []v1alpha1.VPCInfo{{
					Name: "system-vpc", VPCPath: vpcPath, AVISESubnetPath: oldSubnetPath,
				}}},
			}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&v1alpha1.VPCNetworkConfiguration{}).WithObjects(nc).Build()

			require.NoError(t, setVPCNetworkConfigurationStatusWithLBS(ctx, kubeClient, kubeClient, nc.Name, "system-vpc", tc.subnetPath, "", tc.vpcPath))

			updated := &v1alpha1.VPCNetworkConfiguration{}
			require.NoError(t, kubeClient.Get(ctx, apitypes.NamespacedName{Name: nc.Name}, updated))
			require.Len(t, updated.Status.VPCs, 1)
			assert.Equal(t, tc.wantSubnetPath, updated.Status.VPCs[0].AVISESubnetPath)
			assert.Equal(t, tc.vpcPath, updated.Status.VPCs[0].VPCPath)
		})
	}
}

func TestSetVPCNetworkConfigurationStatusWithGatewayConnection(t *testing.T) {
	tests := []struct {
		name                    string
		prepareFunc             func(*testing.T, context.Context, client.Client)
		gatewayConnectionReady  bool
		status                  *common.VPCConnectionStatus
		expectedConditionType   v1alpha1.ConditionType
		expectedConditionStatus corev1.ConditionStatus
		expectedConditionReason string
	}{
		{
			name: "GatewayConnectionReady",
			prepareFunc: func(_ *testing.T, ctx context.Context, client client.Client) {
				assert.NoError(t, client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ncName",
					},
				}))
			},
			status: &common.VPCConnectionStatus{
				GatewayConnectionReady: true,
				ServiceClusterReady:    false,
				ServiceClusterReason:   common.ReasonServiceClusterNotSet,
			},
		},
		{
			name: "ServiceClusterReady",
			prepareFunc: func(_ *testing.T, ctx context.Context, client client.Client) {
				assert.NoError(t, client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ncName",
					},
				}))
			},
			gatewayConnectionReady: false,
			status: &common.VPCConnectionStatus{
				GatewayConnectionReady:  false,
				GatewayConnectionReason: common.ReasonGatewayConnectionNotSet,
				ServiceClusterReady:     true,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			scheme := clientgoscheme.Scheme
			v1alpha1.AddToScheme(scheme)
			client := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.VPCNetworkConfiguration{}).Build()
			actualCR := &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "ncName",
				},
			}
			if tt.prepareFunc != nil {
				tt.prepareFunc(t, ctx, client)
			}
			setVPCNetworkConfigurationStatusWithGatewayConnection(ctx, client, actualCR, tt.status)
			assert.Equal(t, v1alpha1.GatewayConnectionReady, actualCR.Status.Conditions[0].Type)
			assert.Equal(t, tt.status.GatewayConnectionReason, actualCR.Status.Conditions[0].Reason)
			if tt.status.GatewayConnectionReady {
				assert.Equal(t, corev1.ConditionTrue, actualCR.Status.Conditions[0].Status)
			} else {
				assert.Equal(t, corev1.ConditionFalse, actualCR.Status.Conditions[0].Status)
			}
			assert.Equal(t, v1alpha1.ServiceClusterReady, actualCR.Status.Conditions[1].Type)
			assert.Equal(t, tt.status.ServiceClusterReason, actualCR.Status.Conditions[1].Reason)
			if tt.status.ServiceClusterReady {
				assert.Equal(t, corev1.ConditionTrue, actualCR.Status.Conditions[1].Status)
			} else {
				assert.Equal(t, corev1.ConditionFalse, actualCR.Status.Conditions[1].Status)
			}
		})
	}
}

func TestSetVPCNetworkConfigurationStatusWithSnatEnabled(t *testing.T) {
	tests := []struct {
		name                    string
		prepareFunc             func(*testing.T, context.Context, client.Client, string, bool, *v1alpha1.VPCNetworkConfiguration) *gomonkey.Patches
		autoSnatEnabled         bool
		networkStack            v1alpha1.NetworkStackType
		expectedConditionType   v1alpha1.ConditionType
		expectedConditionStatus corev1.ConditionStatus
		expectedConditionReason string
	}{
		{
			name: "AutoSnatEnabled",
			prepareFunc: func(_ *testing.T, ctx context.Context, client client.Client, _ string, _ bool, nc *v1alpha1.VPCNetworkConfiguration) (patches *gomonkey.Patches) {
				assert.NoError(t, client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ncName",
					},
				}))
				patches = &gomonkey.Patches{}
				return patches
			},
			autoSnatEnabled:         true,
			expectedConditionType:   v1alpha1.AutoSnatEnabled,
			expectedConditionStatus: corev1.ConditionTrue,
			expectedConditionReason: "",
			networkStack:            v1alpha1.FullStackVPC,
		},
		{
			name: "AutoSnatDisabled for TEP mode",
			prepareFunc: func(_ *testing.T, ctx context.Context, client client.Client, _ string, _ bool, nc *v1alpha1.VPCNetworkConfiguration) (patches *gomonkey.Patches) {
				assert.NoError(t, client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ncName",
					},
				}))
				patches = &gomonkey.Patches{}
				return patches
			},
			autoSnatEnabled:         false,
			expectedConditionType:   v1alpha1.AutoSnatEnabled,
			expectedConditionStatus: corev1.ConditionFalse,
			networkStack:            v1alpha1.FullStackVPC,
		},
		{
			name: "AutoSnatDisabled for TEPLess mode",
			prepareFunc: func(_ *testing.T, ctx context.Context, client client.Client, _ string, _ bool, nc *v1alpha1.VPCNetworkConfiguration) (patches *gomonkey.Patches) {
				assert.NoError(t, client.Create(ctx, &v1alpha1.VPCNetworkConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: "ncName",
					},
				}))
				patches = &gomonkey.Patches{}
				return patches
			},
			autoSnatEnabled:         false,
			expectedConditionType:   v1alpha1.AutoSnatEnabled,
			expectedConditionStatus: corev1.ConditionFalse,
			networkStack:            v1alpha1.VLANBackedVPC,
			expectedConditionReason: common.ReasonSNATNotSupportedInTEPLess,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			scheme := clientgoscheme.Scheme
			v1alpha1.AddToScheme(scheme)
			client := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.VPCNetworkConfiguration{}).Build()
			actualCR := &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "ncName",
				},
			}
			if tt.prepareFunc != nil {
				patches := tt.prepareFunc(t, ctx, client, "ncName", tt.autoSnatEnabled, actualCR)
				defer patches.Reset()
			}
			setVPCNetworkConfigurationStatusWithSnatEnabled(ctx, client, actualCR, tt.autoSnatEnabled, tt.networkStack)
			assert.Equal(t, tt.expectedConditionType, actualCR.Status.Conditions[0].Type)
			assert.Equal(t, tt.expectedConditionStatus, actualCR.Status.Conditions[0].Status)
			assert.Equal(t, tt.expectedConditionReason, actualCR.Status.Conditions[0].Reason)
		})
	}
}

func TestSetVPCNetworkConfigurationStatusWithLBCapability(t *testing.T) {
	tests := []struct {
		name                    string
		lbCapable               bool
		expectedConditionStatus corev1.ConditionStatus
		expectedConditionReason string
	}{
		{
			name:                    "VNA + NSXLB + IPv6 — LBCapability False",
			lbCapable:               false,
			expectedConditionStatus: corev1.ConditionFalse,
			expectedConditionReason: common.ReasonIPv6LBNotSupportedOnVNA,
		},
		{
			name:                    "VNA + NSXLB + DualStack — LBCapability False",
			lbCapable:               false,
			expectedConditionStatus: corev1.ConditionFalse,
			expectedConditionReason: common.ReasonIPv6LBNotSupportedOnVNA,
		},
		{
			name:                    "VNA + NSXLB + IPv4 — LBCapability True",
			lbCapable:               true,
			expectedConditionStatus: corev1.ConditionTrue,
			expectedConditionReason: "",
		},
		{
			name:                    "VNA + AVI LB + IPv6 — LBCapability True",
			lbCapable:               true,
			expectedConditionStatus: corev1.ConditionTrue,
			expectedConditionReason: "",
		},
		{
			name:                    "FullStack + NSXLB + IPv6 — LBCapability True",
			lbCapable:               true,
			expectedConditionStatus: corev1.ConditionTrue,
			expectedConditionReason: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.TODO()
			scheme := clientgoscheme.Scheme
			v1alpha1.AddToScheme(scheme)
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.VPCNetworkConfiguration{}).Build()
			nc := &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: "ncName"},
			}
			assert.NoError(t, fakeClient.Create(ctx, nc))

			setVPCNetworkConfigurationStatusWithLBCapability(ctx, fakeClient, nc, tt.lbCapable)

			assert.Equal(t, 1, len(nc.Status.Conditions))
			assert.Equal(t, v1alpha1.LBCapability, nc.Status.Conditions[0].Type)
			assert.Equal(t, tt.expectedConditionStatus, nc.Status.Conditions[0].Status)
			assert.Equal(t, tt.expectedConditionReason, nc.Status.Conditions[0].Reason)
		})
	}
}

func TestGetConnectionStatusFromCR(t *testing.T) {
	tests := []struct {
		name                            string
		prepareFunc                     func(*testing.T, context.Context, client.Client) *gomonkey.Patches
		conditions                      []v1alpha1.Condition
		expectedGatewayConnectionStatus bool
		expectedGatewayConnectionReason string
		expectedServiceClusterStatus    bool
		expectedServiceClusterReason    string
	}{
		{
			name:                            "EmptyCondition",
			prepareFunc:                     nil,
			conditions:                      []v1alpha1.Condition{},
			expectedGatewayConnectionStatus: false,
			expectedGatewayConnectionReason: "",
			expectedServiceClusterStatus:    false,
			expectedServiceClusterReason:    "",
		},
		{
			name:        "GetServiceClusterStatusReady",
			prepareFunc: nil,
			conditions: []v1alpha1.Condition{
				{
					Type:   v1alpha1.AutoSnatEnabled,
					Status: corev1.ConditionFalse,
				},
				{
					Type:   v1alpha1.GatewayConnectionReady,
					Status: corev1.ConditionFalse,
					Reason: common.ReasonGatewayConnectionNotSet,
				},
				{
					Type:   v1alpha1.ServiceClusterReady,
					Status: corev1.ConditionTrue,
				},
			},
			expectedGatewayConnectionStatus: false,
			expectedGatewayConnectionReason: common.ReasonGatewayConnectionNotSet,
			expectedServiceClusterStatus:    true,
			expectedServiceClusterReason:    "",
		},
		{
			name:        "GetGatewayConnectionReady",
			prepareFunc: nil,
			conditions: []v1alpha1.Condition{
				{
					Type:   v1alpha1.AutoSnatEnabled,
					Status: corev1.ConditionFalse,
				},
				{
					Type:   v1alpha1.GatewayConnectionReady,
					Status: corev1.ConditionTrue,
				},
				{
					Type:   v1alpha1.ServiceClusterReady,
					Status: corev1.ConditionFalse,
					Reason: common.ReasonServiceClusterNotSet,
				},
			},
			expectedGatewayConnectionStatus: true,
			expectedGatewayConnectionReason: "",
			expectedServiceClusterStatus:    false,
			expectedServiceClusterReason:    common.ReasonServiceClusterNotSet,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vpcNetworkConfiguration := v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{
					Name: "ncName",
				},
				Status: v1alpha1.VPCNetworkConfigurationStatus{
					Conditions: tt.conditions,
				},
			}
			gatewayConnectionReady, gatewayConnectionReason := getGatewayConnectionStatus(&vpcNetworkConfiguration)
			serviceClusterReady, serviceClusterReason := getServiceClusterStatus(&vpcNetworkConfiguration)
			assert.Equal(t, tt.expectedGatewayConnectionStatus, gatewayConnectionReady)
			assert.Equal(t, tt.expectedGatewayConnectionReason, gatewayConnectionReason)
			assert.Equal(t, tt.expectedServiceClusterStatus, serviceClusterReady)
			assert.Equal(t, tt.expectedServiceClusterReason, serviceClusterReason)
		})
	}
}

func TestSetNSNetworkReadyCondition(t *testing.T) {
	nsName := "test-ns"
	msg := nsMsgVPCCreateUpdateError
	msgErr := fmt.Errorf("failed to connect to NSX")
	nsNotReadyCondition := corev1.NamespaceCondition{
		Type:    NamespaceNetworkReady,
		Status:  corev1.ConditionFalse,
		Reason:  NSReasonVPCNotReady,
		Message: "Error happened to create or update VPC: failed to connect to NSX",
	}

	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		testFn  func(k8sclient *mock_client.MockClient)
		addCond bool
	}{
		{
			name: "Failed to get K8s Namespace",
			testFn: func(k8sClient *mock_client.MockClient) {
				k8sClient.EXPECT().Get(ctx, apitypes.NamespacedName{Name: nsName}, gomock.Any()).Return(fmt.Errorf("failed"))
			},
			addCond: false,
		}, {
			name: "Add failed condition on K8s Namespace",
			testFn: func(k8sClient *mock_client.MockClient) {
				k8sClient.EXPECT().Get(ctx, apitypes.NamespacedName{Name: nsName}, gomock.Any()).Return(nil).Do(
					func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...*client.GetOption) error {
						ns := obj.(*corev1.Namespace)
						ns.ObjectMeta = metav1.ObjectMeta{Name: nsName}
						return nil
					})
			},
			addCond: true,
		}, {
			name: "Update condition on K8s Namespace",
			testFn: func(k8sClient *mock_client.MockClient) {
				k8sClient.EXPECT().Get(ctx, apitypes.NamespacedName{Name: nsName}, gomock.Any()).Return(nil).Do(
					func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...*client.GetOption) error {
						ns := obj.(*corev1.Namespace)
						ns.ObjectMeta = metav1.ObjectMeta{Name: nsName}
						ns.Status = corev1.NamespaceStatus{
							Conditions: []corev1.NamespaceCondition{
								{
									Type:    NamespaceNetworkReady,
									Status:  corev1.ConditionFalse,
									Reason:  NSReasonVPCNetConfigNotReady,
									Message: "Error happened to get system VPC network configuration: failed to connect to NSX",
								},
							},
						}
						return nil
					})
			},
			addCond: true,
		}, {
			name: "Not update condition on K8s Namespace if it already exists",
			testFn: func(k8sClient *mock_client.MockClient) {
				k8sClient.EXPECT().Get(ctx, apitypes.NamespacedName{Name: nsName}, gomock.Any()).Return(nil).Do(
					func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...*client.GetOption) error {
						ns := obj.(*corev1.Namespace)
						ns.ObjectMeta = metav1.ObjectMeta{Name: nsName}
						ns.Status = corev1.NamespaceStatus{
							Conditions: []corev1.NamespaceCondition{
								nsNotReadyCondition,
							},
						}
						return nil
					})
			},
			addCond: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			k8sClient := mock_client.NewMockClient(ctrl)
			if tc.testFn != nil {
				tc.testFn(k8sClient)
			}
			if tc.addCond {
				statusClient := fakeStatusWriter{t: t, conditionMatcher: conditionMatcher(nsNotReadyCondition)}
				k8sClient.EXPECT().Status().Return(statusClient).Times(1)
			}
			setNSNetworkReadyCondition(ctx, k8sClient, nsName, msg.getNSNetworkCondition(msgErr))
		})
	}
}

type fakeStatusWriter struct {
	t                *testing.T
	conditionMatcher gomock.Matcher
}

func (writer fakeStatusWriter) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	return nil
}
func (writer fakeStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	require.True(writer.t, writer.conditionMatcher.Matches(obj))
	return nil
}
func (writer fakeStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return nil
}

func (writer fakeStatusWriter) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
	return nil
}

type hasCondition struct {
	condition corev1.NamespaceCondition
}

func (m hasCondition) Matches(arg interface{}) bool {
	ns := arg.(*corev1.Namespace)
	for _, extCond := range ns.Status.Conditions {
		if nsConditionEquals(extCond, m.condition) {
			return true
		}
	}
	return false
}

func (m hasCondition) String() string {
	return fmt.Sprintf("Condition: type=%s, status=%v, reason=%s, message=%s",
		m.condition.Type, m.condition.Status, m.condition.Reason, m.condition.Message)
}

func conditionMatcher(cond corev1.NamespaceCondition) gomock.Matcher {
	return &hasCondition{condition: cond}
}

func TestGetNSNetworkCondition(t *testing.T) {
	networkReadyCondition := corev1.NamespaceCondition{
		Type:   NamespaceNetworkReady,
		Status: corev1.ConditionTrue,
	}
	require.True(t, nsConditionEquals(networkReadyCondition, *nsMsgVPCIsReady.getNSNetworkCondition()))

	msgErr := fmt.Errorf("failed to connect to NSX")
	vpcNotReadyCondition := corev1.NamespaceCondition{
		Type:    NamespaceNetworkReady,
		Status:  corev1.ConditionFalse,
		Reason:  NSReasonVPCNotReady,
		Message: "Error happened to create or update VPC: failed to connect to NSX",
	}
	require.True(t, nsConditionEquals(vpcNotReadyCondition, *nsMsgVPCCreateUpdateError.getNSNetworkCondition(msgErr)))
}

// TestSetNetworkInfoVPCStatusIdempotency verifies that reordered LoadBalancerBackendIPs do
// not trigger a spurious CR update because setNetworkInfoVPCStatus sorts both slices before
// reflect.DeepEqual.
func TestSetNetworkInfoVPCStatusIdempotency(t *testing.T) {
	ctx := context.TODO()
	scheme := clientgoscheme.Scheme
	v1alpha1.AddToScheme(scheme)

	// Build a NetworkInfo CR that already has a VPC state with LoadBalancerBackendIPs.
	existingNetworkInfo := &v1alpha1.NetworkInfo{
		ObjectMeta: metav1.ObjectMeta{Name: "ni", Namespace: "default"},
		VPCs: []v1alpha1.VPCState{
			{
				Name:                    "vpc1",
				LoadBalancerIPAddresses: "100.64.0.1",
				LoadBalancerBackendIPs:  []string{"100.64.0.1", "2001:db8::1"},
			},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingNetworkInfo).Build()

	// The reconcile produces the same state but with IPs in reverse order.
	reorderedVPC := &v1alpha1.VPCState{
		Name:                    "vpc1",
		LoadBalancerIPAddresses: "100.64.0.1",
		LoadBalancerBackendIPs:  []string{"2001:db8::1", "100.64.0.1"},
	}

	// setNetworkInfoVPCStatus must NOT call fakeClient.Update because the states are equal
	// after sorting. We capture any update by reading the CR back; ResourceVersion should
	// be unchanged (fake client does not increment it on no-op, but the Update itself should
	// not be called when the sorted slices are equal).
	originalRV := existingNetworkInfo.ResourceVersion

	setNetworkInfoVPCStatus(fakeClient, ctx, existingNetworkInfo, metav1.Time{}, reorderedVPC)

	// Reload the CR and confirm no actual write occurred.
	refreshed := &v1alpha1.NetworkInfo{}
	require.NoError(t, fakeClient.Get(ctx, apitypes.NamespacedName{Name: "ni", Namespace: "default"}, refreshed))
	assert.Equal(t, originalRV, refreshed.ResourceVersion, "CR should not be updated when only IP order differs")
}

func TestHasPodOrVMDefaultSubnets(t *testing.T) {
	subnets := []v1alpha1.SharedSubnet{
		{
			Path:      "subnet-path",
			VMDefault: true,
		},
	}
	assert.False(t, hasPodDefaultSubnets(subnets))
	assert.True(t, hasVMDefaultSubnets(subnets))

	subnets = []v1alpha1.SharedSubnet{
		{
			Path:       "subnet-path",
			PodDefault: true,
		},
	}
	assert.True(t, hasPodDefaultSubnets(subnets))
	assert.False(t, hasVMDefaultSubnets(subnets))

	subnets = []v1alpha1.SharedSubnet{
		{
			Path: "subnet-path",
		},
	}
	assert.False(t, hasPodDefaultSubnets(subnets))
	assert.False(t, hasVMDefaultSubnets(subnets))
}

func TestSetNetworkInfoVPCStatus_AllowedDNSRecordDomains(t *testing.T) {
	ctx := context.TODO()
	scheme := clientgoscheme.Scheme
	v1alpha1.AddToScheme(scheme)
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&v1alpha1.NetworkInfo{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "ni1"},
	}).Build()

	networkInfoCR := &v1alpha1.NetworkInfo{}
	require.NoError(t, kubeClient.Get(ctx, apitypes.NamespacedName{Namespace: "ns1", Name: "ni1"}, networkInfoCR))

	state := &v1alpha1.VPCState{Name: "vpc-a"}
	domains := []string{"zone1.example.com", "zone2.example.com"}
	setNetworkInfoVPCStatus(kubeClient, ctx, networkInfoCR, metav1.Now(), state, domains)

	require.NoError(t, kubeClient.Get(ctx, apitypes.NamespacedName{Namespace: "ns1", Name: "ni1"}, networkInfoCR))
	require.Len(t, networkInfoCR.VPCs, 1)
	assert.Equal(t, "vpc-a", networkInfoCR.VPCs[0].Name)
	assert.Equal(t, domains, networkInfoCR.AllowedDNSRecordDomains)

	// Clearing domains while keeping VPC state requires explicit second arg (nil slice).
	state2 := &v1alpha1.VPCState{Name: "vpc-a"}
	setNetworkInfoVPCStatus(kubeClient, ctx, networkInfoCR, metav1.Now(), state2, []string(nil))
	require.NoError(t, kubeClient.Get(ctx, apitypes.NamespacedName{Namespace: "ns1", Name: "ni1"}, networkInfoCR))
	assert.Nil(t, networkInfoCR.AllowedDNSRecordDomains)
}

func TestGetVPCCreationFailureCondition(t *testing.T) {
	tests := []struct {
		name            string
		err             error
		lbsSize         string
		expectedStatus  corev1.ConditionStatus
		expectedReason  string
		expectedMessage string
	}{
		{
			name:           "nil error returns VPC ready condition",
			err:            nil,
			lbsSize:        "SMALL",
			expectedStatus: corev1.ConditionTrue,
			expectedReason: "",
		},
		{
			name: "LBS Edge capacity error with code 502103",
			err: func() error {
				mainCode := int64(502001)
				relCode := int64(502103)
				return &nsxutil.NSXApiError{
					ApiError: &model.ApiError{
						ErrorCode: &mainCode,
						RelatedErrors: []model.RelatedApiError{
							{ErrorCode: &relCode},
						},
					},
				}
			}(),
			lbsSize:         "SMALL",
			expectedStatus:  corev1.ConditionFalse,
			expectedReason:  NSReasonVPCNotReady,
			expectedMessage: "Load Balancer Service (size: SMALL) creation failed: Insufficient Edge Cluster capacity on NSX (error code: 502103). Please expand Edge Cluster resources or verify Edge Cluster sizing in NSX.",
		},
		{
			name: "LBS Edge node size not supported with code 502105",
			err: func() error {
				code := int64(502105)
				return &nsxutil.NSXApiError{
					ApiError: &model.ApiError{
						ErrorCode: &code,
					},
				}
			}(),
			lbsSize:         "XLARGE",
			expectedStatus:  corev1.ConditionFalse,
			expectedReason:  NSReasonVPCNotReady,
			expectedMessage: "Load Balancer Service (size: XLARGE) creation failed: Edge node form factor does not support Load Balancer Service size XLARGE (NSX error code: 502105). Please verify Edge Node sizing in NSX.",
		},
		{
			name:            "Routing allocation insufficient resources with code 10087",
			err:             nsxutil.NewRealizeStateError("alarm occurred", 10087),
			lbsSize:         "MEDIUM",
			expectedStatus:  corev1.ConditionFalse,
			expectedReason:  NSReasonVPCNotReady,
			expectedMessage: "Load Balancer Service (size: MEDIUM) creation failed: Insufficient Edge Cluster capacity on NSX (error code: 10087). Please expand Edge Cluster resources or verify Edge Cluster sizing in NSX.",
		},
		{
			name:            "Non-capacity error falls back to standard VPC unready message",
			err:             fmt.Errorf("project /orgs/default/projects/p1 not found"),
			lbsSize:         "SMALL",
			expectedStatus:  corev1.ConditionFalse,
			expectedReason:  NSReasonVPCNotReady,
			expectedMessage: "Error happened to create or update VPC: project /orgs/default/projects/p1 not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cond := getVPCCreationFailureCondition(tt.err, tt.lbsSize)
			require.NotNil(t, cond)
			assert.Equal(t, NamespaceNetworkReady, cond.Type)
			assert.Equal(t, tt.expectedStatus, cond.Status)
			assert.Equal(t, tt.expectedReason, cond.Reason)
			if tt.expectedMessage != "" {
				assert.Equal(t, tt.expectedMessage, cond.Message)
			}
		})
	}
}
