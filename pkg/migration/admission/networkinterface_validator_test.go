/*
Copyright © 2026 Broadcom, Inc. All Rights Reserved.

	SPDX-License-Identifier: Apache-2.0
*/
package admission

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

func TestNetworkInterfaceAdmissionUsesIdentityAndCheckpoint(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", Generation: 2}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"tenant"}}, Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateRunning, ActionGeneration: 2, ObservedGeneration: 2}}}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(batch).Build()
	validator := WorkloadCutoverValidator{Reader: reader}
	obj := func(uid, network string) runtime.RawExtension {
		return runtime.RawExtension{Raw: []byte(`{"metadata":{"name":"nic","namespace":"tenant","uid":"` + uid + `"},"spec":{"networkName":"` + network + `","other":"future-field"}}`)}
	}
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Name: "nic", Namespace: "tenant", Operation: admissionv1.Update, Resource: metav1.GroupVersionResource{Group: "netoperator.vmware.com", Version: "v1alpha1", Resource: "networkinterfaces"}, UserInfo: authenticationv1.UserInfo{Username: NetOperatorControllerUser}, OldObject: obj("uid", "old"), Object: obj("uid", "target")}}
	require.True(t, validator.Handle(context.Background(), req).Allowed, "field values are not yet restricted")
	status := req
	status.SubResource = "status"
	require.True(t, validator.Handle(context.Background(), status).Allowed)
	future := req
	future.Resource.Version = "v1alpha2"
	require.True(t, validator.Handle(context.Background(), future).Allowed, "unknown versions must not be blocked by a speculative field schema")
	other := req
	other.UserInfo.Username = VMOperatorControllerUser
	require.False(t, validator.Handle(context.Background(), other).Allowed)
	other = req
	other.Object = obj("new-uid", "target")
	require.False(t, validator.Handle(context.Background(), other).Allowed)
	other = req
	other.Operation = admissionv1.Create
	require.False(t, validator.Handle(context.Background(), other).Allowed)
	other = req
	other.Operation = admissionv1.Delete
	require.False(t, validator.Handle(context.Background(), other).Allowed)
	batch.Status.ActionGeneration = 1
	require.NoError(t, reader.Update(context.Background(), batch))
	require.False(t, validator.Handle(context.Background(), req).Allowed, "a stale action checkpoint cannot authorize the update")
}
