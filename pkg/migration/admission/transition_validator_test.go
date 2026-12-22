/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package admission

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/namespaces"
)

func TestNamespaceTransitionCreateValidatesLiveMembers(t *testing.T) {
	for _, state := range []string{"ready", "missing Namespace", "missing SupervisorNamespace", "terminating Namespace", "terminating SupervisorNamespace"} {
		t.Run(state, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, api.AddToScheme(scheme))
			require.NoError(t, corev1.AddToScheme(scheme))
			gv := schema.GroupVersion{Group: SupervisorNamespaceGroup, Version: "v1alpha2"}
			scheme.AddKnownTypeWithName(gv.WithKind("SupervisorNamespace"), &unstructured.Unstructured{})
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "namespace-uid"}}
			supervisor := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
				"metadata": map[string]interface{}{"name": "tenant", "uid": "supervisor-uid"},
			}}
			if state == "terminating Namespace" {
				now := metav1.Now()
				namespace.DeletionTimestamp = &now
				namespace.Finalizers = []string{"test.example/retain"}
			}
			if state == "terminating SupervisorNamespace" {
				now := metav1.Now()
				supervisor.SetDeletionTimestamp(&now)
				supervisor.SetFinalizers([]string{"test.example/retain"})
			}
			var objects []client.Object
			if state != "missing Namespace" {
				objects = append(objects, namespace)
			}
			if state != "missing SupervisorNamespace" {
				objects = append(objects, supervisor)
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Operation: admissionv1.Create,
				Resource:  metav1.GroupVersionResource{Group: api.GroupVersion.Group, Version: api.GroupVersion.Version, Resource: "namespacenetworktransitions"},
				Object:    runtime.RawExtension{Raw: []byte(`{"spec":{"action":"Evaluate","namespaces":["tenant"]}}`)},
			}}
			response := (TransitionValidator{Reader: reader}).Handle(context.Background(), req)
			require.Equal(t, state == "ready", response.Allowed, "%v", response.Result)
			require.False(t, (TransitionValidator{}).Handle(context.Background(), req).Allowed, "missing reader must fail closed")
		})
	}
}

func TestNamespaceMembershipChangesAreLimitedToRetryableEvaluate(t *testing.T) {
	tests := []struct {
		name       string
		oldAction  api.Action
		newAction  api.Action
		phase      string
		state      api.ActionState
		rollback   bool
		newMembers []string
		allowed    bool
	}{
		{name: "evaluation failed", oldAction: api.ActionEvaluate, newAction: api.ActionEvaluate, phase: api.PhaseEvaluationFailed, state: api.ActionStateFailed, newMembers: []string{"one"}, allowed: true},
		{name: "needs input", oldAction: api.ActionEvaluate, newAction: api.ActionEvaluate, phase: api.PhaseNeedsInput, state: api.ActionStateRunning, newMembers: []string{"one"}, allowed: true},
		{name: "blocked", oldAction: api.ActionEvaluate, newAction: api.ActionEvaluate, phase: api.PhaseBlocked, state: api.ActionStateRunning, newMembers: []string{"one"}, allowed: true},
		{name: "successful evaluation freezes membership", oldAction: api.ActionEvaluate, newAction: api.ActionEvaluate, phase: api.PhaseEvaluationPassed, state: api.ActionStateSucceeded, newMembers: []string{"one"}},
		{name: "running evaluation freezes membership", oldAction: api.ActionEvaluate, newAction: api.ActionEvaluate, phase: api.PhaseEvaluating, state: api.ActionStateRunning, newMembers: []string{"one"}},
		{name: "execute freezes membership", oldAction: api.ActionExecute, newAction: api.ActionExecute, phase: api.PhaseExecuting, state: api.ActionStateRunning, newMembers: []string{"one"}},
		{name: "verified rollback requests evaluate", oldAction: api.ActionRollback, newAction: api.ActionEvaluate, phase: api.PhaseRolledBack, state: api.ActionStateSucceeded, rollback: true, newMembers: []string{"one"}, allowed: true},
		{name: "unverified rollback freezes membership", oldAction: api.ActionRollback, newAction: api.ActionEvaluate, phase: api.PhaseRolledBack, state: api.ActionStateSucceeded, newMembers: []string{"one"}},
		{name: "add is rejected", oldAction: api.ActionEvaluate, newAction: api.ActionEvaluate, phase: api.PhaseEvaluationFailed, state: api.ActionStateFailed, newMembers: []string{"one", "three"}},
		{name: "empty batch is rejected", oldAction: api.ActionEvaluate, newAction: api.ActionEvaluate, phase: api.PhaseEvaluationFailed, state: api.ActionStateFailed, newMembers: []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status := &api.TransitionStatus{LastAction: tc.oldAction, ActionState: tc.state, ActionGeneration: 4, ObservedGeneration: 4, Phase: tc.phase}
			response := validateNamespaceMembershipChange(tc.oldAction, tc.newAction, 4, status, tc.rollback, []string{"one", "two"}, tc.newMembers)
			require.Equal(t, tc.allowed, response == nil)
		})
	}
	status := &api.TransitionStatus{LastAction: api.ActionRollback, ActionState: api.ActionStateSucceeded,
		ActionGeneration: 3, ObservedGeneration: 3, Phase: api.PhaseRolledBack}
	require.Nil(t, validateNamespaceMembershipChange(api.ActionEvaluate, api.ActionEvaluate, 4, status, true,
		[]string{"one", "two"}, []string{"one"}), "the revised list may be edited before the new Evaluate starts")
	require.Nil(t, validateNamespaceMembershipChange(api.ActionEvaluate, api.ActionEvaluate, 5, status, true,
		[]string{"one", "two", "three"}, []string{"one", "three"}), "multiple edits remain allowed until the new Evaluate starts")
}

func TestNamespaceMembershipHelpersRejectDuplicateNames(t *testing.T) {
	require.False(t, sameNamespaceMembers([]string{"one", "two"}, []string{"one", "one"}))
	require.False(t, isStrictSubset([]string{"one", "one"}, []string{"one", "two"}))
	require.False(t, isStrictSubset([]string{"one"}, []string{"one", "one"}))
	require.True(t, isStrictSubset([]string{"one"}, []string{"one", "two"}))
}

func TestNamespaceStatusMembershipAllowsCleanupButRejectsNewOutOfBatchRecords(t *testing.T) {
	oldStatus := &api.NamespaceNetworkTransitionStatus{
		NamespaceStatuses: []api.NamespaceStatus{{Name: "removed", Phase: api.PhaseCompleted}},
	}
	retained := oldStatus.DeepCopy()
	require.Nil(t, validateNamespaceStatusMembership(oldStatus, retained, []string{"current"}))

	pruned := &api.NamespaceNetworkTransitionStatus{}
	require.Nil(t, validateNamespaceStatusMembership(oldStatus, pruned, []string{"current"}))

	added := oldStatus.DeepCopy()
	added.NamespaceStatuses = append(added.NamespaceStatuses, api.NamespaceStatus{Name: "outside", Phase: api.PhaseCompleted})
	response := validateNamespaceStatusMembership(oldStatus, added, []string{"current"})
	require.NotNil(t, response)
	require.Contains(t, response.Result.Message, "outside the batch")

	changed := oldStatus.DeepCopy()
	changed.NamespaceStatuses[0].Message = "new information for removed namespace"
	response = validateNamespaceStatusMembership(oldStatus, changed, []string{"current"})
	require.NotNil(t, response)
}

func TestNamespaceIdentityAnnotationIsControllerManaged(t *testing.T) {
	oldAnnotations := map[string]string{}
	newAnnotations := map[string]string{namespaces.IdentityAnnotation: "[]"}
	controller := "system:serviceaccount:vmware-system-nsx:ncp-svc-account"

	require.NotNil(t, validateIdentityAnnotation(nil, newAnnotations, admissionv1.Create, controller, controller),
		"users cannot choose the initial identity pin")
	require.NotNil(t, validateIdentityAnnotation(oldAnnotations, newAnnotations, admissionv1.Update, "user", controller),
		"users cannot add identity pins")
	require.Nil(t, validateIdentityAnnotation(oldAnnotations, newAnnotations, admissionv1.Update, controller, controller),
		"the controller may write the initial pin")
	require.Nil(t, validateIdentityAnnotation(newAnnotations, newAnnotations, admissionv1.Update, "user", controller),
		"an unchanged pin is allowed")
	require.NotNil(t, validateIdentityAnnotation(newAnnotations, oldAnnotations, admissionv1.Update, controller, controller),
		"even the controller cannot replace or clear an established pin")
}

func TestEvaluateToExecuteCheckpoint(t *testing.T) {
	for _, resource := range []string{"controlplanenetworktransitions", "namespacenetworktransitions"} {
		t.Run(resource, func(t *testing.T) {
			request := func(oldGen, observedGen, checkpoint int64, last, state, oldAction, newAction string) admission.Request {
				t.Helper()
				oldObj := map[string]any{"metadata": map[string]any{"uid": "current-uid", "generation": oldGen}, "spec": map[string]any{"action": oldAction}, "status": map[string]any{"lastAction": last, "actionState": state, "actionGeneration": checkpoint, "observedGeneration": observedGen}}
				newObj := map[string]any{"metadata": map[string]any{"generation": oldGen + 1}, "spec": map[string]any{"action": newAction}}
				oldRaw, err := json.Marshal(oldObj)
				require.NoError(t, err)
				newRaw, err := json.Marshal(newObj)
				require.NoError(t, err)
				return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Update, Resource: metav1.GroupVersionResource{Group: api.GroupVersion.Group, Version: api.GroupVersion.Version, Resource: resource}, OldObject: runtime.RawExtension{Raw: oldRaw}, Object: runtime.RawExtension{Raw: newRaw}}}
			}
			tests := []struct {
				name                              string
				oldGen, observedGen, checkpoint   int64
				last, state, oldAction, newAction string
				allowed                           bool
			}{
				{"input changed after success", 2, 2, 1, "Evaluate", "Succeeded", "Evaluate", "Execute", false},
				{"stale observed generation", 2, 1, 2, "Evaluate", "Succeeded", "Evaluate", "Execute", false},
				{"reevaluated current inputs", 2, 2, 2, "Evaluate", "Succeeded", "Evaluate", "Execute", true},
				{"missing generation", 2, 2, 0, "Evaluate", "Succeeded", "Evaluate", "Execute", false},
				{"missing action", 2, 2, 2, "", "Succeeded", "Evaluate", "Execute", false},
				{"missing state", 2, 2, 2, "Evaluate", "", "Evaluate", "Execute", false},
				{"running", 2, 2, 2, "Evaluate", "Running", "Evaluate", "Execute", false},
				{"failed", 2, 2, 2, "Evaluate", "Failed", "Evaluate", "Execute", false},
				{"different action", 2, 2, 2, "Execute", "Succeeded", "Evaluate", "Execute", false},
				{"unchanged plan recovery", 3, 3, 1, "Evaluate", "Succeeded", "Execute", "Execute", true},
				{"evaluation update", 2, 2, 1, "Evaluate", "Succeeded", "Evaluate", "Evaluate", true},
			}
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					validator := newTestTransitionValidator(t)
					if resource == "namespacenetworktransitions" {
						validator = newTestTransitionValidator(t, readyInfrastructureTransition())
					}
					res := validator.Handle(context.Background(), request(tc.oldGen, tc.observedGen, tc.checkpoint, tc.last, tc.state, tc.oldAction, tc.newAction))
					require.Equal(t, tc.allowed, res.Allowed)
					if !tc.allowed {
						require.Contains(t, res.Result.Message, "Complete Evaluate successfully for the current inputs")
					}
				})
			}
			req := request(2, 2, 1, "Evaluate", "Succeeded", "Evaluate", "Execute")
			req.SubResource = "status"
			require.True(t, newTestTransitionValidator(t).Handle(context.Background(), req).Allowed)
			req.SubResource = ""
			req.OldObject = runtime.RawExtension{}
			require.False(t, newTestTransitionValidator(t).Handle(context.Background(), req).Allowed)

			req = request(2, 2, 2, "Evaluate", "Succeeded", "Evaluate", "Execute")
			var old map[string]any
			require.NoError(t, json.Unmarshal(req.OldObject.Raw, &old))
			delete(old, "status")
			req.OldObject.Raw, _ = json.Marshal(old)
			require.False(t, newTestTransitionValidator(t).Handle(context.Background(), req).Allowed, "missing status must not satisfy the prerequisite")
		})
	}
}

func TestNamespaceExecuteRequiresStageOneCompletion(t *testing.T) {
	ready := readyInfrastructureTransition()
	finalizing := ready.DeepCopy()
	finalizing.Generation++
	finalizing.Status.Phase = api.PhaseFinalizing
	finalizing.Status.Conditions = []metav1.Condition{{Type: api.ConditionInfraTransitionComplete, Status: metav1.ConditionTrue, ObservedGeneration: ready.Generation}}
	finalized := finalizing.DeepCopy()
	finalized.Status.Phase = api.PhaseFinalized

	tests := []struct {
		name      string
		infra     *api.ControlPlaneNetworkTransition
		wantAllow bool
	}{
		{name: "missing Stage 1"},
		{name: "Stage 1 only evaluated", infra: &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 2}, Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{Phase: api.PhaseEvaluated}}}},
		{name: "Stage 1 completed", infra: ready, wantAllow: true},
		{name: "Stage 1 finalizing with completion condition", infra: finalizing, wantAllow: true},
		{name: "Stage 1 finalized with completion condition", infra: finalized, wantAllow: true},
		{name: "finalizing without completion condition", infra: &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 2}, Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{Phase: api.PhaseFinalizing}}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			validator := newTestTransitionValidator(t)
			if tc.infra != nil {
				validator = newTestTransitionValidator(t, tc.infra)
			}
			response := validator.Handle(context.Background(), validExecuteRequest("namespacenetworktransitions", "current-uid"))
			require.Equal(t, tc.wantAllow, response.Allowed)
			if !tc.wantAllow {
				require.Contains(t, response.Result.Message, "Stage 1 infrastructure migration must complete")
			}
		})
	}
}

func TestNamespaceExecuteStageOneReadFailureFailsClosed(t *testing.T) {
	reader := getErrorReader{Reader: newTestTransitionValidator(t).Reader, err: errors.New("API unavailable")}
	response := (TransitionValidator{Reader: reader}).Handle(context.Background(), validExecuteRequest("namespacenetworktransitions", "current-uid"))
	require.False(t, response.Allowed)
	require.Equal(t, int32(503), response.Result.Code)
	require.Contains(t, response.Result.Message, "API unavailable")
}

func readyInfrastructureTransition() *api.ControlPlaneNetworkTransition {
	return &api.ControlPlaneNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName, Generation: 4},
		Spec:       api.ControlPlaneNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}},
		Status: &api.ControlPlaneNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded,
			ActionGeneration: 4, ObservedGeneration: 4, Phase: api.PhaseInfraTransitionComplete,
		}},
	}
}

type getErrorReader struct {
	client.Reader
	err error
}

func (r getErrorReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return r.err
}

func TestAdmissionReviewHTTP(t *testing.T) {
	request := admissionv1.AdmissionReview{TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"}, Request: &admissionv1.AdmissionRequest{
		UID: "request-1", Operation: admissionv1.Update,
		Resource:  metav1.GroupVersionResource{Group: api.GroupVersion.Group, Version: api.GroupVersion.Version, Resource: "controlplanenetworktransitions"},
		OldObject: runtime.RawExtension{Raw: []byte(`{"metadata":{"generation":2},"spec":{"action":"Evaluate"},"status":{"lastAction":"Evaluate","actionState":"Succeeded","actionGeneration":1}}`)},
		Object:    runtime.RawExtension{Raw: []byte(`{"metadata":{"generation":3},"spec":{"action":"Execute"}}`)},
	}}
	body, err := json.Marshal(request)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, TransitionValidationPath, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	(&admission.Webhook{Handler: newTestTransitionValidator(t)}).ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	var result admissionv1.AdmissionReview
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.NotNil(t, result.Response)
	require.Equal(t, request.Request.UID, result.Response.UID)
	require.False(t, result.Response.Allowed)
}

func newTestTransitionValidator(t *testing.T, objects ...client.Object) TransitionValidator {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	return TransitionValidator{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()}
}

func TestTransitionValidatorRejectsUnexpectedResource(t *testing.T) {
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Update, Resource: metav1.GroupVersionResource{Group: api.GroupVersion.Group, Version: api.GroupVersion.Version, Resource: "unknown"}}}
	require.False(t, (TransitionValidator{}).Handle(context.Background(), req).Allowed)
}

func TestNamespaceTransitionReadFailureReturnsUnavailable(t *testing.T) {
	reader := getErrorReader{Reader: newTestTransitionValidator(t).Reader, err: errors.New("API timeout")}
	resource := metav1.GroupVersionResource{Group: api.GroupVersion.Group, Version: api.GroupVersion.Version, Resource: "namespacenetworktransitions"}
	for _, tc := range []struct {
		name    string
		request admission.Request
	}{
		{"create", admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Create, Resource: resource, Object: runtime.RawExtension{Raw: []byte(`{"spec":{"action":"Evaluate","namespaces":["tenant"]}}`)}}}},
		{"execute", admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Update, Resource: resource, OldObject: runtime.RawExtension{Raw: []byte(`{"metadata":{"uid":"batch-uid","generation":1},"spec":{"action":"Evaluate","namespaces":["tenant"]},"status":{"lastAction":"Evaluate","actionState":"Succeeded","actionGeneration":1,"observedGeneration":1}}`)}, Object: runtime.RawExtension{Raw: []byte(`{"spec":{"action":"Execute","namespaces":["tenant"]}}`)}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := (TransitionValidator{Reader: reader}).Handle(context.Background(), tc.request)
			require.False(t, response.Allowed)
			require.EqualValues(t, http.StatusServiceUnavailable, response.Result.Code)
		})
	}
}
