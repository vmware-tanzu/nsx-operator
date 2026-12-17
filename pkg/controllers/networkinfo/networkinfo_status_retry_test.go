/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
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
	"github.com/stretchr/testify/require"
	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	mockvpc "github.com/vmware-tanzu/nsx-operator/pkg/mock/vpcclient"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

func TestSetVPCNetworkConfigurationStatusWithLBSErrors(t *testing.T) {
	wantErr := fmt.Errorf("API unavailable")
	for _, tc := range []struct {
		name      string
		getErr    error
		updateErr error
	}{
		{name: "get fails", getErr: wantErr},
		{name: "status update fails", updateErr: wantErr},
		{name: "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			nc := &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: "system"},
				Status:     v1alpha1.VPCNetworkConfigurationStatus{VPCs: []v1alpha1.VPCInfo{{Name: "system-vpc", AVISESubnetPath: "/old-avi-path"}}},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc).WithObjects(nc).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if tc.getErr != nil {
						return tc.getErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
				SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if tc.updateErr != nil {
						return tc.updateErr
					}
					return c.SubResource(name).Update(ctx, obj, opts...)
				},
			}).Build()
			err := setVPCNetworkConfigurationStatusWithLBS(ctx, c, c, "system", "system-vpc", "/new-avi-path", "", "/vpc")
			if tc.getErr != nil || tc.updateErr != nil {
				require.ErrorIs(t, err, wantErr)
			} else {
				require.NoError(t, err)
			}
			if tc.getErr == nil {
				actual := &v1alpha1.VPCNetworkConfiguration{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "system"}, actual))
				expected := "/new-avi-path"
				if tc.updateErr != nil {
					expected = "/old-avi-path"
				}
				require.Equal(t, expected, actual.Status.VPCs[0].AVISESubnetPath)
			}
		})
	}
}

func TestSystemAVIStatusWriteRetriesUntilRecovery(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "system-uid", Annotations: map[string]string{servicecommon.AnnotationVPCNetworkConfig: "system"}}}
	nc := &v1alpha1.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "system"},
		Spec:       v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/default/projects/p", VPCConnectivityProfile: "/orgs/default/projects/p/vpc-connectivity-profiles/default"},
		Status:     v1alpha1.VPCNetworkConfigurationStatus{Conditions: []v1alpha1.Condition{{Type: v1alpha1.GatewayConnectionReady, Status: corev1.ConditionTrue}}},
	}
	ni := &v1alpha1.NetworkInfo{ObjectMeta: metav1.ObjectMeta{Name: "system-ni", Namespace: "kube-system"}}
	writeErr := apierrors.NewConflict(schema.GroupResource{Group: "crd.nsx.vmware.com", Resource: "vpcnetworkconfigurations"}, "system", fmt.Errorf("concurrent update"))
	var statusErr error = writeErr
	pathWrites, networkInfoUpdates := 0, 0
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(nc, ns).WithObjects(ns, nc, ni).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*v1alpha1.NetworkInfo); ok {
				networkInfoUpdates++
			}
			return c.Update(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if cfg, ok := obj.(*v1alpha1.VPCNetworkConfiguration); ok && len(cfg.Status.VPCs) > 0 && cfg.Status.VPCs[0].AVISESubnetPath != "" {
				pathWrites++
				if statusErr != nil {
					return statusErr
				}
			}
			return c.SubResource(name).Update(ctx, obj, opts...)
		},
	}).Build()
	r := createNetworkInfoReconciler(nil)
	r.Client, r.APIReader, r.Service.Client = c, c, c
	r.StatusUpdater = common.NewStatusUpdater(c, r.Service.NSXConfig, r.Recorder, MetricResType, "VPC", "NetworkInfo")
	created := &model.Vpc{Id: servicecommon.String("system-vpc"), DisplayName: servicecommon.String("system-vpc"), Path: servicecommon.String("/orgs/default/projects/p/vpcs/system-vpc"), LoadBalancerVpcEndpoint: &model.LoadBalancerVPCEndpoint{Enabled: servicecommon.Bool(true)}}
	profile := &model.VpcConnectivityProfile{ExternalIpBlocks: []string{"external"}, ServiceGateway: &model.VpcServiceGatewayConfig{Enable: servicecommon.Bool(true), EdgeClusterPaths: []string{"/infra/sites/default/enforcement-points/default/edge-clusters/ec"}, NatConfig: &model.VpcNatConfig{EnableDefaultSnat: servicecommon.Bool(true)}}}
	patches := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) { return vpc.AVILB, nil })
	defer patches.Reset()
	patches.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, _ context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider, _ bool, _ bool) (*model.Vpc, error) {
		return created, nil
	})
	patches.ApplyMethod(reflect.TypeOf(r.Service), "GetVpcConnectivityProfile", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string) (*model.VpcConnectivityProfile, error) {
		return profile, nil
	})
	patches.ApplyMethod(reflect.TypeOf(r.Service), "GetDefaultSNATIP", func(_ *vpc.VPCService, _ model.Vpc) (string, error) { return "192.0.2.1", nil })
	patches.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
		return v1alpha1.FullStackVPC, nil
	})
	const subnetPath = "/orgs/default/projects/p/vpcs/system-vpc/subnets/_services"
	patches.ApplyMethod(reflect.TypeOf(r.Service), "GetAVISubnetInfo", func(_ *vpc.VPCService, _ context.Context, _ model.Vpc, _ bool) (string, []string, error) {
		return subnetPath, []string{"100.64.0.0/28"}, nil
	})
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kube-system", Name: "system-ni"}}
	// Every failure must request another reconcile, without relying on a NetworkInfo update event.
	for attempt := 1; attempt <= 3; attempt++ {
		result, err := r.Reconcile(ctx, req)
		require.ErrorIs(t, err, writeErr)
		require.Equal(t, common.ResultRequeueAfter10sec, result)
		require.Equal(t, attempt*5, pathWrites)
		require.Zero(t, networkInfoUpdates)
		actual := &v1alpha1.VPCNetworkConfiguration{}
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "system"}, actual))
		require.Empty(t, actual.Status.VPCs)
	}
	statusErr = nil
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, common.ResultNormal, result)
	require.Equal(t, 16, pathWrites)
	require.Equal(t, 1, networkInfoUpdates)
	actual := &v1alpha1.VPCNetworkConfiguration{}
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "system"}, actual))
	require.Equal(t, subnetPath, actual.Status.VPCs[0].AVISESubnetPath)
}

func newVPCStatusTestReconciler(t *testing.T, objects ...client.Object) *NetworkInfoReconciler {
	t.Helper()
	r := createNetworkInfoReconciler(objects)
	r.vpcStatusQueue = workqueue.NewTypedRateLimitingQueue(workqueue.NewTypedItemExponentialFailureRateLimiter[string](time.Millisecond, time.Millisecond))
	t.Cleanup(r.vpcStatusQueue.ShutDown)
	return r
}

func TestVPCStatusObservedAfterDeletion(t *testing.T) {
	ctx := context.Background()
	const deleted = "/orgs/default/projects/p/vpcs/shared"
	const live = "/orgs/default/projects/other/vpcs/shared"
	for _, notification := range []string{"create", "status update"} {
		t.Run(notification, func(t *testing.T) {
			cfg := &v1alpha1.VPCNetworkConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "managed"}}
			r := newVPCStatusTestReconciler(t, cfg)
			nsx := mockvpc.NewMockVpcsClient(gomock.NewController(t))
			r.Service.NSXClient.VPCClient = nsx
			nsx.EXPECT().Delete("default", "p", "shared").Return(nil)
			require.NoError(t, r.deleteVPC(ctx, deleted))
			require.Zero(t, r.vpcStatusQueue.Len())

			// A different project can have a VPC with the same ID.
			require.NoError(t, r.Service.VpcStore.Apply(&model.Vpc{Id: servicecommon.String("shared"), Path: servicecommon.String(live)}))
			var current v1alpha1.VPCNetworkConfiguration
			key := client.ObjectKeyFromObject(cfg)
			require.NoError(t, r.Client.Get(ctx, key, &current))
			before := current.DeepCopy()
			kept := v1alpha1.VPCInfo{Name: "live", VPCPath: live}
			current.Status.VPCs = []v1alpha1.VPCInfo{{Name: "stale", VPCPath: deleted}, kept}
			require.NoError(t, r.Client.Status().Update(ctx, &current))
			h := &VPCNetworkConfigurationHandler{
				onNewVPCPath: r.enqueueMissingVPCPath,
				queue:        workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[types.NamespacedName]()),
			}
			t.Cleanup(h.queue.ShutDown)
			if notification == "create" {
				h.Create(ctx, event.CreateEvent{Object: &current}, nil)
			} else {
				h.Update(ctx, event.UpdateEvent{ObjectOld: before, ObjectNew: &current}, nil)
			}
			require.Equal(t, 1, r.vpcStatusQueue.Len())
			nsx.EXPECT().Get("default", "p", "shared").Return(model.Vpc{}, nsxutil.NewNSXApiError(nil, stderrors.ErrorType_NOT_FOUND))
			require.True(t, r.processNextVPCStatus(ctx))
			var after v1alpha1.VPCNetworkConfiguration
			require.NoError(t, r.Client.Get(ctx, key, &after))
			require.Equal(t, []v1alpha1.VPCInfo{kept}, after.Status.VPCs)
			h.Update(ctx, event.UpdateEvent{ObjectOld: &current, ObjectNew: &after}, nil)
			require.Zero(t, r.vpcStatusQueue.Len())
		})
	}
}

func TestVPCStatusAfterGarbageCollection(t *testing.T) {
	const path = "/orgs/default/projects/p/vpcs/old"
	old := v1alpha1.VPCInfo{Name: "tenant", VPCPath: path}
	// Same display name and VPC ID in a different project.
	live := v1alpha1.VPCInfo{Name: old.Name, VPCPath: "/orgs/default/projects/other/vpcs/old", AVISESubnetPath: "/keep"}
	for _, tc := range []struct {
		name             string
		initial          []v1alpha1.VPCInfo
		want             []v1alpha1.VPCInfo
		failStatus       bool
		concurrentUpdate bool
	}{
		{name: "last VPC", initial: []v1alpha1.VPCInfo{old}},
		{name: "concurrent status update", initial: []v1alpha1.VPCInfo{old}, want: []v1alpha1.VPCInfo{live}, concurrentUpdate: true},
		{name: "recover failed write after eviction", initial: []v1alpha1.VPCInfo{old}, failStatus: true},
		{name: "preserve other entry", initial: []v1alpha1.VPCInfo{old, live}, want: []v1alpha1.VPCInfo{live}},
		{name: "newer VPC already replaced the deleted one", initial: []v1alpha1.VPCInfo{live}, want: []v1alpha1.VPCInfo{live}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			nc := &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: "shared"},
				Status: v1alpha1.VPCNetworkConfigurationStatus{
					VPCs:       tc.initial,
					Conditions: []v1alpha1.Condition{{Type: v1alpha1.GatewayConnectionReady, Status: corev1.ConditionTrue}},
				},
			}
			r := newVPCStatusTestReconciler(t, nc)
			vpcs := mockvpc.NewMockVpcsClient(gomock.NewController(t))
			r.Service.NSXClient.VPCClient = vpcs
			vpcs.EXPECT().Delete("default", "p", "old").Return(nil)
			if tc.want != nil {
				vpcs.EXPECT().Get("default", "other", "old").Return(model.Vpc{}, nil).AnyTimes()
			}
			require.NoError(t, r.Service.VpcStore.Apply(&model.Vpc{
				Id: servicecommon.String("old"), Path: servicecommon.String(path),
				Tags: []model.Tag{
					{Scope: servicecommon.String(servicecommon.TagScopeNamespace), Tag: servicecommon.String("removed")},
					{Scope: servicecommon.String(servicecommon.TagScopeNamespaceUID), Tag: servicecommon.String("old-uid")},
				},
			}))

			var writes int
			failStatus := tc.failStatus
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					writes++
					if failStatus {
						return apierrors.NewServiceUnavailable("temporary status outage")
					}
					if tc.concurrentUpdate && writes == 1 {
						var newer v1alpha1.VPCNetworkConfiguration
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), &newer))
						newer.Status.VPCs = append(newer.Status.VPCs, live)
						require.NoError(t, c.Status().Update(ctx, &newer))
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			checkStatus := func(want []v1alpha1.VPCInfo) {
				t.Helper()
				var got v1alpha1.VPCNetworkConfiguration
				require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(nc), &got))
				require.Equal(t, want, got.Status.VPCs)
				require.Equal(t, nc.Status.Conditions, got.Status.Conditions)
			}
			require.NoError(t, r.CollectGarbage(ctx))
			require.Empty(t, r.Service.ListVPC())
			if tc.failStatus || tc.concurrentUpdate {
				if tc.failStatus {
					checkStatus(tc.initial)
					failStatus = false
				}
				vpcs.EXPECT().Get("default", "p", "old").Return(model.Vpc{}, nsxutil.NewNSXApiError(nil, stderrors.ErrorType_NOT_FOUND))
				require.Positive(t, r.vpcStatusQueue.Len())
				// GC may also have queued the uncached VPC in the other project.
				for r.vpcStatusQueue.Len() > 0 {
					require.True(t, r.processNextVPCStatus(ctx))
				}
			}
			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "removed", Name: "removed"}})
			require.NoError(t, err)
			require.Equal(t, common.ResultNormal, result)
			checkStatus(tc.want)
			if tc.concurrentUpdate {
				require.Equal(t, 2, writes)
			} else if len(tc.initial) == len(tc.want) {
				require.Zero(t, writes)
			}
		})
	}
}

func TestVPCStatusWithoutStoreEntry(t *testing.T) {
	const path = "/orgs/default/projects/p/vpcs/old"
	for _, tc := range []struct {
		name       string
		precreated bool
		getErr     error
		vpc        model.Vpc
		wantErr    bool
		wantEmpty  bool
	}{
		{name: "already gone", getErr: nsxutil.NewNSXApiError(nil, stderrors.ErrorType_NOT_FOUND), wantEmpty: true},
		{name: "still present"},
		{name: "deletion in progress", vpc: model.Vpc{MarkedForDelete: servicecommon.Bool(true)}, wantErr: true},
		{name: "backend unavailable", getErr: fmt.Errorf("unavailable"), wantErr: true},
		{name: "not yet indexed", getErr: nsxutil.NewNSXApiError(&model.ApiError{ErrorCode: servicecommon.Int64(500090)}, stderrors.ErrorType_NOT_FOUND), wantErr: true},
		{name: "pre-created VPC", precreated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			nc := &v1alpha1.VPCNetworkConfiguration{
				ObjectMeta: metav1.ObjectMeta{Name: "config"},
				Status:     v1alpha1.VPCNetworkConfigurationStatus{VPCs: []v1alpha1.VPCInfo{{Name: "old", VPCPath: path}}},
			}
			if tc.precreated {
				nc.Spec.VPC = path
			}
			r := newVPCStatusTestReconciler(t, nc)
			vpcs := mockvpc.NewMockVpcsClient(gomock.NewController(t))
			r.Service.NSXClient.VPCClient = vpcs
			if !tc.precreated {
				vpcs.EXPECT().Get("default", "p", "old").Return(tc.vpc, tc.getErr)
			}
			require.NoError(t, r.CollectGarbage(ctx))
			if tc.precreated {
				require.Zero(t, r.vpcStatusQueue.Len())
			} else {
				require.Equal(t, 1, r.vpcStatusQueue.Len())
				require.True(t, r.processNextVPCStatus(ctx))
				if tc.wantErr {
					require.Equal(t, 1, r.vpcStatusQueue.NumRequeues(path))
				} else {
					require.Zero(t, r.vpcStatusQueue.NumRequeues(path))
				}
			}
			var got v1alpha1.VPCNetworkConfiguration
			require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(nc), &got))
			if tc.wantEmpty {
				require.Empty(t, got.Status.VPCs)
			} else {
				require.Equal(t, nc.Status.VPCs, got.Status.VPCs)
			}
		})
	}
}

func TestVPCStatusRecoveryAtStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const path = "/orgs/default/projects/p/vpcs/old"
	cfg := &v1alpha1.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg"},
		Status:     v1alpha1.VPCNetworkConfigurationStatus{VPCs: []v1alpha1.VPCInfo{{Name: "old", VPCPath: path}}},
	}
	r := newVPCStatusTestReconciler(t, cfg)
	backend := mockvpc.NewMockVpcsClient(gomock.NewController(t))
	r.Service.NSXClient.VPCClient = backend
	backend.EXPECT().Get("default", "p", "old").Return(model.Vpc{}, nsxutil.NewNSXApiError(nil, stderrors.ErrorType_NOT_FOUND))
	failFirstList := true
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if failFirstList {
				failFirstList = false
				return apierrors.NewServiceUnavailable("startup list unavailable")
			}
			return c.List(ctx, list, opts...)
		},
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = r.runVPCStatusQueue(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, func() bool {
		var current v1alpha1.VPCNetworkConfiguration
		return r.Client.Get(ctx, client.ObjectKeyFromObject(cfg), &current) == nil && len(current.Status.VPCs) == 0
	}, time.Second*5, time.Millisecond*10)
}

func TestVPCStatusRecoveryWithoutControllerWorkers(t *testing.T) {
	ctx := context.Background()
	const path = "/orgs/default/projects/p/vpcs/old"
	cfg := &v1alpha1.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg"},
		Status:     v1alpha1.VPCNetworkConfigurationStatus{VPCs: []v1alpha1.VPCInfo{{Name: "old", VPCPath: path}}},
	}
	r := createNetworkInfoReconciler([]client.Object{cfg})
	backend := mockvpc.NewMockVpcsClient(gomock.NewController(t))
	r.Service.NSXClient.VPCClient = backend
	backend.EXPECT().Get("default", "p", "old").Return(model.Vpc{}, nsxutil.NewNSXApiError(nil, stderrors.ErrorType_NOT_FOUND))
	require.NoError(t, r.CollectGarbage(ctx))
	var current v1alpha1.VPCNetworkConfiguration
	require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(cfg), &current))
	require.Empty(t, current.Status.VPCs)
}

func TestPartialVPCDeletionRetriesStatusByPath(t *testing.T) {
	ctx := context.Background()
	const prefix = "/orgs/default/projects/p/vpcs/"
	a := v1alpha1.VPCInfo{Name: "A", VPCPath: prefix + "A"}
	cfg := &v1alpha1.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg"},
		Status:     v1alpha1.VPCNetworkConfigurationStatus{VPCs: []v1alpha1.VPCInfo{a}},
	}
	r := newVPCStatusTestReconciler(t, cfg)
	backend := mockvpc.NewMockVpcsClient(gomock.NewController(t))
	r.Service.NSXClient.VPCClient = backend
	for _, id := range []string{"A", "B"} {
		require.NoError(t, r.Service.VpcStore.Apply(&model.Vpc{
			Id: servicecommon.String(id), Path: servicecommon.String(prefix + id),
			Tags: []model.Tag{
				{Scope: servicecommon.String(servicecommon.TagScopeNamespace), Tag: servicecommon.String("gone")},
				{Scope: servicecommon.String(servicecommon.TagScopeNamespaceUID), Tag: servicecommon.String("old-" + id)},
			},
		}))
	}
	backend.EXPECT().Delete("default", "p", "A").Return(nil)
	blockedDelete := errors.New("B could not be deleted")
	backend.EXPECT().Delete("default", "p", "B").Return(blockedDelete)
	writeFails := true
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if writeFails {
				return apierrors.NewServiceUnavailable("status unavailable")
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "gone", Name: "gone"}}
	result, err := r.Reconcile(ctx, req)
	require.ErrorIs(t, err, blockedDelete)
	require.Equal(t, common.ResultRequeue, result)
	require.Len(t, r.Service.GetVPCsByNamespace("gone"), 1)
	require.Equal(t, 1, r.vpcStatusQueue.Len())

	backend.EXPECT().Delete("default", "p", "B").Return(nil)
	result, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, common.ResultNormal, result)
	require.Empty(t, r.Service.ListVPC())
	require.Equal(t, 1, r.vpcStatusQueue.Len())

	// The independent worker retries A even after the last namespace reconcile succeeds.
	backend.EXPECT().Get("default", "p", "A").Return(model.Vpc{}, nsxutil.NewNSXApiError(nil, stderrors.ErrorType_NOT_FOUND)).Times(2)
	require.True(t, r.processNextVPCStatus(ctx))
	require.Equal(t, 1, r.vpcStatusQueue.NumRequeues(a.VPCPath))
	writeFails = false
	require.Eventually(t, func() bool { return r.vpcStatusQueue.Len() == 1 }, time.Second, time.Millisecond)
	require.True(t, r.processNextVPCStatus(ctx))
	require.Zero(t, r.vpcStatusQueue.NumRequeues(a.VPCPath))
	var after v1alpha1.VPCNetworkConfiguration
	require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(cfg), &after))
	require.Empty(t, after.Status.VPCs)
}

func TestNamespaceWithoutOwnedVPCCannotBeBlockedByUnrelatedStatus(t *testing.T) {
	ctx := context.Background()
	foreign := v1alpha1.VPCInfo{Name: "other", VPCPath: "/orgs/default/projects/unrelated/vpcs/other"}
	cfg := &v1alpha1.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "unrelated"},
		Status:     v1alpha1.VPCNetworkConfigurationStatus{VPCs: []v1alpha1.VPCInfo{foreign}},
	}
	r := newVPCStatusTestReconciler(t, cfg)
	backend := mockvpc.NewMockVpcsClient(gomock.NewController(t))
	r.Service.NSXClient.VPCClient = backend
	// Only the background recovery may query the unrelated NSX VPC.
	backend.EXPECT().Get("default", "unrelated", "other").Return(model.Vpc{}, errors.New("unavailable")).Times(1)
	require.NoError(t, r.CollectGarbage(ctx))
	require.Equal(t, 1, r.vpcStatusQueue.Len())
	require.True(t, r.processNextVPCStatus(ctx))
	require.Equal(t, 1, r.vpcStatusQueue.NumRequeues(foreign.VPCPath))
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			t.Fatal("namespace deletion with no owned VPC must not list configurations")
			return nil
		},
	})
	req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "no-owned-vpc", Name: "no-owned-vpc"}}
	result, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, common.ResultNormal, result)
}
