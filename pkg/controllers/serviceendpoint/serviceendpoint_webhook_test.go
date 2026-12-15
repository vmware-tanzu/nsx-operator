/* Copyright © 2026 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package serviceendpoint

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	mock_client "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/serviceendpoint"
)

func TestServiceEndpointValidator_Handle(t *testing.T) {
	scheme := runtime.NewScheme()
	assert.NoError(t, v1alpha1.AddToScheme(scheme))
	raw, _ := json.Marshal(&v1alpha1.ServiceEndpoint{ObjectMeta: metav1.ObjectMeta{Name: "se1", Namespace: "ns-1", UID: "uid-1"}})
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Delete, Namespace: "ns-1", Name: "se1", OldObject: runtime.RawExtension{Raw: raw},
	}}
	errFake := errors.New("fake error")
	now := metav1.Now()

	for _, tc := range []struct {
		name       string
		raw        []byte
		nsErr      error
		nsDeleting bool
		path       string
		pathErr    error
		used       bool
		allowed    bool
		code       int32
	}{
		{name: "decode error", raw: []byte("bad"), code: 400},
		{name: "namespace get error", nsErr: errFake, code: 500},
		{name: "namespace gone", nsErr: apierrors.NewNotFound(schema.GroupResource{}, "ns-1"), allowed: true},
		{name: "namespace terminating", nsDeleting: true, path: "/p/se1", used: true, allowed: true},
		{name: "path error", pathErr: errFake, code: 500},
		{name: "no NSX object", allowed: true},
		{name: "not used", path: "/p/se1", allowed: true},
		{name: "used by VPCEndpoints", path: "/p/se1", used: true, code: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockCtl := gomock.NewController(t)
			defer mockCtl.Finish()
			k8sClient := mock_client.NewMockClient(mockCtl)
			service := &serviceendpoint.ServiceEndpointService{}
			defer gomonkey.ApplyMethod(reflect.TypeOf(service), "GetPath", func(_ *serviceendpoint.ServiceEndpointService, _ types.UID) (string, error) {
				return tc.path, tc.pathErr
			}).Reset()
			k8sClient.EXPECT().Get(gomock.Any(), types.NamespacedName{Name: "ns-1"}, gomock.Any()).DoAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				if tc.nsDeleting {
					obj.(*corev1.Namespace).DeletionTimestamp = &now
				}
				return tc.nsErr
			}).AnyTimes()

			r := req
			if tc.raw != nil {
				r.OldObject = runtime.RawExtension{Raw: tc.raw}
			}
			v := &ServiceEndpointValidator{Client: k8sClient, Service: service, VPCEndpointService: fakeUsageChecker{used: tc.used}, decoder: admission.NewDecoder(scheme)}
			resp := v.Handle(context.Background(), r)
			assert.Equal(t, tc.allowed, resp.Allowed)
			if !tc.allowed {
				assert.Equal(t, tc.code, resp.Result.Code)
			}
		})
	}
}

type fakeUsageChecker struct{ used bool }

func (f fakeUsageChecker) IsServiceEndpointUsed(string) bool { return f.used }
