package util

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/model"
	"go.uber.org/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	mock_client "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

func TestCompareNSXRestore(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()

	tests := []struct {
		name           string
		prepareFunc    func() *gomonkey.Patches
		expectedResult bool
		expectedErr    string
	}{
		{
			name: "NCPConfigGetFailure",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("failed to get ncpconfig"))
				return nil
			},
			expectedResult: false,
			expectedErr:    "failed to get ncpconfig",
		},
		{
			name: "NCPConfigCreateFailure",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(apierrors.NewNotFound(
					schema.GroupResource{
						Group:    "nsx.vmware.com",
						Resource: "NCPConfig",
					}, ""))
				k8sClient.EXPECT().Create(gomock.Any(), gomock.Any()).Return(errors.New("failed to create ncpconfig"))
				return nil
			},
			expectedResult: false,
			expectedErr:    "failed to create ncpconfig",
		},
		{
			name: "ForceRestore",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					obj.SetAnnotations(map[string]string{AnnotationForceRestore: "true"})
					return nil
				})
				return nil
			},
			expectedResult: true,
		},
		{
			name: "NCPConfigUpdateFailure",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					obj.SetAnnotations(map[string]string{})
					return nil
				})
				k8sClient.EXPECT().Update(gomock.Any(), gomock.Any()).Return(errors.New("failed to update ncpconfig"))
				return nil
			},
			expectedResult: false,
			expectedErr:    "failed to update ncpconfig",
		},
		{
			name: "NSXStatusError",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					obj.SetAnnotations(map[string]string{})
					return nil
				})
				k8sClient.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
				patches := gomonkey.ApplyFunc((*fakeStatusClient).Get, func(c *fakeStatusClient, restoreComponentParam *string) (model.ClusterRestoreStatus, error) {
					return model.ClusterRestoreStatus{}, errors.New("mock NSX status error")
				})
				return patches
			},
			expectedResult: false,
			expectedErr:    "failed to get NSX restore status",
		},
		{
			name: "NSXNotRestore",
			prepareFunc: func() *gomonkey.Patches {
				// An existing restore object can have no metadata.annotations.
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				k8sClient.EXPECT().Update(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, obj client.Object, _ ...client.UpdateOption) error {
					assert.Equal(t, "-1", obj.GetAnnotations()[AnnotationRestoreEndTime])
					return nil
				})
				patches := gomonkey.ApplyFunc((*fakeStatusClient).Get, func(c *fakeStatusClient, restoreComponentParam *string) (model.ClusterRestoreStatus, error) {
					return model.ClusterRestoreStatus{
						Status: &model.GlobalRestoreStatus{
							Value: &RestoreStatusInitial,
						},
					}, nil
				})
				return patches
			},
			expectedResult: false,
		},
		{
			name: "NSXRestoreNotSuccess",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					obj.SetAnnotations(map[string]string{AnnotationRestoreEndTime: "-1"})
					return nil
				})
				patches := gomonkey.ApplyFunc((*fakeStatusClient).Get, func(c *fakeStatusClient, restoreComponentParam *string) (model.ClusterRestoreStatus, error) {
					return model.ClusterRestoreStatus{
						Status: &model.GlobalRestoreStatus{
							Value: common.String("RUNNING"),
						},
					}, nil
				})
				return patches
			},
			expectedResult: false,
			expectedErr:    "NSX restore not succeeds with status RUNNING",
		},
		{
			name: "NSXRestored",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					obj.SetAnnotations(map[string]string{AnnotationRestoreEndTime: "-1"})
					return nil
				})
				patches := gomonkey.ApplyFunc((*fakeStatusClient).Get, func(c *fakeStatusClient, restoreComponentParam *string) (model.ClusterRestoreStatus, error) {
					return model.ClusterRestoreStatus{
						Status: &model.GlobalRestoreStatus{
							Value: common.String(RestoreStatusSuccess),
						},
						RestoreEndTime: common.Int64(time.Now().UnixMilli()),
					}, nil
				})
				return patches
			},
			expectedResult: true,
		},
		{
			name: "NSXRestoredOutdated",
			prepareFunc: func() *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					obj.SetAnnotations(map[string]string{AnnotationRestoreEndTime: strconv.Itoa(int(time.Now().UnixMilli()))})
					return nil
				})
				patches := gomonkey.ApplyFunc((*fakeStatusClient).Get, func(c *fakeStatusClient, restoreComponentParam *string) (model.ClusterRestoreStatus, error) {
					return model.ClusterRestoreStatus{
						Status: &model.GlobalRestoreStatus{
							Value: common.String(RestoreStatusSuccess),
						},
						RestoreEndTime: common.Int64(int64(time.Now().AddDate(0, 0, -1).UnixMilli())),
					}, nil
				})
				return patches
			},
			expectedResult: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patches := tt.prepareFunc()
			if patches != nil {
				defer patches.Reset()
			}
			result, err := CompareNSXRestore(k8sClient, &nsx.Client{
				StatusClient: &fakeStatusClient{},
			})
			assert.Equal(t, tt.expectedResult, result)
			if tt.expectedErr != "" {
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
			}
		})
	}

}

func TestCompareNSXRestoreIncompleteResponse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		response  model.ClusterRestoreStatus
		wantError string
	}{
		{"missing status", model.ClusterRestoreStatus{}, "missing the status value"},
		{"missing value", model.ClusterRestoreStatus{Status: &model.GlobalRestoreStatus{}}, "missing the status value"},
		{"missing successful end time", model.ClusterRestoreStatus{Status: &model.GlobalRestoreStatus{Value: &RestoreStatusSuccess}}, "missing the end time"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k8sClient := mock_client.NewMockClient(gomock.NewController(t))
			k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				obj.SetAnnotations(map[string]string{AnnotationRestoreEndTime: "-1"})
				return nil
			})
			restore, err := CompareNSXRestore(k8sClient, &nsx.Client{StatusClient: &fakeStatusClient{response: tc.response}})
			assert.False(t, restore)
			assert.ErrorContains(t, err, tc.wantError)
		})
	}
}

func TestUpdateRestoreEndTime(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()

	now := time.Now().UnixMilli()
	k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
		obj.SetAnnotations(map[string]string{AnnotationRestoreEndTime: "-1"})
		return nil
	})
	k8sClient.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, obj client.Object, option ...client.UpdateOption) error {
		anno := obj.GetAnnotations()
		lastRestoreTime, err := strconv.ParseInt(anno[AnnotationRestoreEndTime], 10, 64)
		assert.Nil(t, err)
		assert.LessOrEqual(t, now, lastRestoreTime)
		return nil
	})

	err := updateRestoreEndTime(k8sClient)
	assert.Nil(t, err)
}

func TestProcessRestore(t *testing.T) {
	tests := []struct {
		name              string
		gcErr, restoreErr error
		expectedErr       string
	}{
		{name: "Success"},
		{name: "GCError", gcErr: errors.New("mocked gc error for Subnet"), expectedErr: "failed to collect garbage: [mocked gc error for Subnet]"},
		{name: "RestoreError", restoreErr: errors.New("mocked restore error for SubnetPort"), expectedErr: "failed to restore resources: [mocked restore error for SubnetPort]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reconcilerList := []ReconcilerProvider{
				&fakeReconcilerProvider{},
				&fakeReconcilerProvider{gcErr: tt.gcErr},
				&fakeReconcilerProvider{restoreErr: tt.restoreErr},
			}
			k8sClient := mock_client.NewMockClient(gomock.NewController(t))
			if tt.expectedErr == "" {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				k8sClient.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil)
			}
			err := ProcessRestore(reconcilerList, k8sClient)
			if tt.expectedErr != "" {
				assert.EqualError(t, err, tt.expectedErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

type fakeStatusClient struct {
	response model.ClusterRestoreStatus
}

func (c *fakeStatusClient) Get(restoreComponentParam *string) (model.ClusterRestoreStatus, error) {
	return c.response, nil
}

type fakeReconcilerProvider struct {
	gcErr, restoreErr error
}

func (r *fakeReconcilerProvider) RestoreReconcile() error {
	return r.restoreErr
}

func (r *fakeReconcilerProvider) CollectGarbage(ctx context.Context) error {
	return r.gcErr
}

func (r *fakeReconcilerProvider) StartController(mgr ctrl.Manager, hookServer webhook.Server) error {
	return nil
}
