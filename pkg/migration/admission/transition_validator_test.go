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

func TestEvaluateToExecuteCheckpoint(t *testing.T) {
	for _, resource := range []string{"controlplanenetworktransitions", "namespacenetworktransitions"} {
		t.Run(resource, func(t *testing.T) {
			request := func(oldGen, observedGen, checkpoint int64, last, state, oldAction, newAction string) admission.Request {
				t.Helper()
				oldObj := map[string]any{"metadata": map[string]any{"uid": "current-uid", "generation": oldGen}, "spec": map[string]any{"action": oldAction}, "status": map[string]any{"lastAction": last, "actionState": state, "actionGeneration": checkpoint, "observedGeneration": observedGen}}
				if resource == "namespacenetworktransitions" && checkpoint > 0 {
					oldObj["status"].(map[string]any)["evaluationPreview"] = map[string]any{"generation": checkpoint, "reviewRevision": 1}
				}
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

func TestNamespaceExecuteRequiresCurrentPreview(t *testing.T) {
	for _, tc := range []struct {
		name    string
		preview any
		allowed bool
	}{
		{name: "missing"},
		{name: "stale", preview: map[string]any{"generation": 1, "reviewRevision": 1}},
		{name: "review required", preview: map[string]any{"generation": 2, "reviewRevision": 1, "reviewRequired": true}},
		{name: "current", preview: map[string]any{"generation": 2, "reviewRevision": 1}, allowed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := validExecuteRequest("namespacenetworktransitions", "current-uid")
			var old map[string]any
			require.NoError(t, json.Unmarshal(req.OldObject.Raw, &old))
			status := old["status"].(map[string]any)
			if tc.preview == nil {
				delete(status, "evaluationPreview")
			} else {
				status["evaluationPreview"] = tc.preview
			}
			req.OldObject.Raw, _ = json.Marshal(old)
			response := newTestTransitionValidator(t, readyInfrastructureTransition()).Handle(context.Background(), req)
			require.Equal(t, tc.allowed, response.Allowed)
			if !tc.allowed {
				require.Contains(t, response.Result.Message, "evaluationPreview")
			}
		})
	}
}

func TestNamespaceReviewRequiredAllowsRollbackRequest(t *testing.T) {
	req := validExecuteRequest("namespacenetworktransitions", "current-uid")
	var old, next map[string]any
	require.NoError(t, json.Unmarshal(req.OldObject.Raw, &old))
	require.NoError(t, json.Unmarshal(req.Object.Raw, &next))
	old["spec"].(map[string]any)["action"] = "Execute"
	status := old["status"].(map[string]any)
	status["lastAction"], status["actionState"], status["phase"] = "Execute", "Running", api.PhaseReviewRequired
	status["evaluationPreview"] = map[string]any{"generation": 1, "reviewRevision": 2, "reviewRequired": true}
	next["spec"].(map[string]any)["action"] = "Rollback"
	req.OldObject.Raw, _ = json.Marshal(old)
	req.Object.Raw, _ = json.Marshal(next)
	response := newTestTransitionValidator(t).Handle(context.Background(), req)
	require.True(t, response.Allowed, "%+v", response.Result)
}

func TestTransitionValidatorRejectsSystemNamespacesInNamespaceBatch(t *testing.T) {
	for _, namespace := range []string{"kube-system", "vmware-system-nsx"} {
		t.Run(namespace, func(t *testing.T) {
			newObject, err := json.Marshal(map[string]any{
				"metadata": map[string]any{"name": "batch"},
				"spec": map[string]any{
					"action":     "Evaluate",
					"namespaces": []string{namespace},
				},
			})
			require.NoError(t, err)
			request := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Operation: admissionv1.Create,
				Resource: metav1.GroupVersionResource{
					Group: api.GroupVersion.Group, Version: api.GroupVersion.Version,
					Resource: "namespacenetworktransitions",
				},
				Object: runtime.RawExtension{Raw: newObject},
			}}

			response := newTestTransitionValidator(t).Handle(context.Background(), request)
			require.False(t, response.Allowed)
			require.Equal(t, int32(http.StatusForbidden), response.Result.Code)
			require.Contains(t, response.Result.Message, namespace)
			require.Contains(t, response.Result.Message, "cannot be included")
		})
	}
}

func TestNamespaceTransitionUpdateDoesNotRevalidateImmutableNamespaces(t *testing.T) {
	tests := []struct {
		name      string
		newAction string
		status    map[string]any
	}{
		{
			name:      "Execute to Rollback",
			newAction: "Rollback",
			status: map[string]any{
				"lastAction": "Execute", "actionState": "Running", "actionGeneration": int64(3),
				"observedGeneration": int64(3),
			},
		},
		{
			name:      "Execute to Commit",
			newAction: "Commit",
			status: map[string]any{
				"lastAction": "Execute", "actionState": "Succeeded", "actionGeneration": int64(3),
				"observedGeneration": int64(3), "phase": "Completed",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oldObject, err := json.Marshal(map[string]any{
				"metadata": map[string]any{"name": "batch", "generation": int64(3)},
				"spec":     map[string]any{"action": "Execute", "namespaces": []string{"kube-system"}},
				"status":   tc.status,
			})
			require.NoError(t, err)
			newObject, err := json.Marshal(map[string]any{
				"metadata": map[string]any{"name": "batch", "generation": int64(4)},
				"spec":     map[string]any{"action": tc.newAction, "namespaces": []string{"kube-system"}},
			})
			require.NoError(t, err)
			request := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Operation: admissionv1.Update,
				Resource: metav1.GroupVersionResource{
					Group: api.GroupVersion.Group, Version: api.GroupVersion.Version,
					Resource: "namespacenetworktransitions",
				},
				OldObject: runtime.RawExtension{Raw: oldObject},
				Object:    runtime.RawExtension{Raw: newObject},
			}}
			response := newTestTransitionValidator(t).Handle(context.Background(), request)
			require.True(t, response.Allowed, response.Result.Message)
		})
	}
}

func TestNamespaceTransitionDeleteRequiresWorkflowCleanupFinalizer(t *testing.T) {
	oldObject, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"name": "batch", "generation": int64(2)},
		"spec":     map[string]any{"action": "Evaluate", "namespaces": []string{"tenant"}},
		"status": map[string]any{
			"phase": "EvaluationFailed", "lastAction": "Evaluate", "actionState": "Failed",
			"actionGeneration": int64(2), "observedGeneration": int64(2),
			"nsxWorkflows": []any{map[string]any{"vdnName": "vdn-a", "workflowID": "workflow-a"}},
		},
	})
	require.NoError(t, err)
	request := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Delete,
		Resource: metav1.GroupVersionResource{
			Group: api.GroupVersion.Group, Version: api.GroupVersion.Version,
			Resource: "namespacenetworktransitions",
		},
		OldObject: runtime.RawExtension{Raw: oldObject},
	}}
	response := newTestTransitionValidator(t).Handle(context.Background(), request)
	require.False(t, response.Allowed)
	require.Contains(t, response.Result.Message, "cleanup finalizer is not installed")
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
		{"execute", admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Update, Resource: resource, OldObject: runtime.RawExtension{Raw: []byte(`{"metadata":{"uid":"batch-uid","generation":1},"spec":{"action":"Evaluate","namespaces":["tenant"]},"status":{"lastAction":"Evaluate","actionState":"Succeeded","actionGeneration":1,"observedGeneration":1,"evaluationPreview":{"generation":1,"reviewRevision":1}}}`)}, Object: runtime.RawExtension{Raw: []byte(`{"spec":{"action":"Execute","namespaces":["tenant"]}}`)}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := (TransitionValidator{Reader: reader}).Handle(context.Background(), tc.request)
			require.False(t, response.Allowed)
			require.EqualValues(t, http.StatusServiceUnavailable, response.Result.Code)
		})
	}
}

func TestIrreversibleTransitionSpecCannotChange(t *testing.T) {
	for _, tc := range []struct {
		name, resource, oldSpec, newSpec, action string
	}{
		{
			name: "Commit namespace set reordered", resource: "namespacenetworktransitions", action: "Commit",
			oldSpec: `{"action":"Commit","namespaces":["a","b"]}`,
			newSpec: `{"action":"Commit","namespaces":["b","a"]}`,
		},
		{
			name: "Finalize network list reordered", resource: "controlplanenetworktransitions", action: "Finalize",
			oldSpec: `{"action":"Finalize","networkConfiguration":{"resourceNaming":{"networks":[{"vdnName":"a"},{"vdnName":"b"}]}}}`,
			newSpec: `{"action":"Finalize","networkConfiguration":{"resourceNaming":{"networks":[{"vdnName":"b"},{"vdnName":"a"}]}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validator := TransitionValidator{}
			req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Operation: admissionv1.Update,
				Resource:  metav1.GroupVersionResource{Group: api.GroupVersion.Group, Version: api.GroupVersion.Version, Resource: tc.resource},
				OldObject: runtime.RawExtension{Raw: []byte(`{"spec":` + tc.oldSpec + `,"status":{"irreversibleAction":"` + tc.action + `"}}`)},
				Object:    runtime.RawExtension{Raw: []byte(`{"spec":` + tc.newSpec + `}`)},
			}}
			result := validator.Handle(context.Background(), req)
			require.False(t, result.Allowed)
			require.Contains(t, result.Result.Message, "spec cannot change after an irreversible checkpoint")

			req.Object.Raw = []byte(`{"metadata":{"labels":{"updated":"true"}},"spec":` + tc.oldSpec + `}`)
			require.True(t, validator.Handle(context.Background(), req).Allowed)
		})
	}
}
