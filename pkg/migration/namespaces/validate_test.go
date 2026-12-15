/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package namespaces

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestValidateNamespaceMembers(t *testing.T) {
	for _, tc := range []struct {
		name              string
		missingNamespace  bool
		missingSupervisor bool
		terminating       string
		supervisorVersion string
		wantError         string
	}{
		{name: "live members", supervisorVersion: "v1alpha2"},
		{name: "legacy Supervisor API", supervisorVersion: "v1alpha1"},
		{name: "missing Namespace", missingNamespace: true, wantError: `reading Kubernetes Namespace "tenant"`},
		{name: "missing SupervisorNamespace", missingSupervisor: true, wantError: `reading SupervisorNamespace "tenant"`},
		{name: "Namespace already deleting", terminating: "Namespace", wantError: `Kubernetes Namespace "tenant" is terminating`},
		{name: "SupervisorNamespace already deleting", terminating: "SupervisorNamespace", wantError: `SupervisorNamespace "tenant" is terminating`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			for _, version := range []string{"v1alpha1", "v1alpha2"} {
				gv := schema.GroupVersion{Group: "iaas.vmware.com", Version: version}
				scheme.AddKnownTypeWithName(gv.WithKind("SupervisorNamespace"), &unstructured.Unstructured{})
				scheme.AddKnownTypeWithName(gv.WithKind("SupervisorNamespaceList"), &unstructured.UnstructuredList{})
			}
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: "namespace-uid"}}
			version := tc.supervisorVersion
			if version == "" {
				version = "v1alpha2"
			}
			supervisor := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "iaas.vmware.com/" + version, "kind": "SupervisorNamespace",
				"metadata": map[string]interface{}{"name": "tenant", "uid": "supervisor-uid"},
			}}
			now := metav1.Now()
			if tc.terminating == "Namespace" {
				namespace.DeletionTimestamp = &now
				namespace.Finalizers = []string{"test.example/retain"}
			}
			if tc.terminating == "SupervisorNamespace" {
				supervisor.SetDeletionTimestamp(&now)
				supervisor.SetFinalizers([]string{"test.example/retain"})
			}
			var objects []client.Object
			if !tc.missingNamespace {
				objects = append(objects, namespace)
			}
			if !tc.missingSupervisor {
				objects = append(objects, supervisor)
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			err := Validate(context.Background(), reader, []string{"tenant"})
			if tc.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
		})
	}
}

func TestValidateRejectsMalformedNamespaceLists(t *testing.T) {
	for _, tc := range []struct {
		name    string
		names   []string
		wantErr string
	}{
		{name: "empty namespace name", names: []string{""}, wantErr: "empty namespace name"},
		{name: "duplicate namespace", names: []string{"tenant", "tenant"}, wantErr: `namespace "tenant" appears more than once`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := client.Reader(nil)
			if tc.name == "duplicate namespace" {
				reader = liveNamespaceReader()
			}
			err := Validate(context.Background(), reader, tc.names)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
	require.NoError(t, Validate(context.Background(), nil, nil), "empty input is a no-op; the CRD independently requires at least one namespace")
}

func liveNamespaceReader() client.Reader {
	return namespaceIdentityReader("namespace-uid", "supervisor-uid")
}

func namespaceIdentityReader(namespaceUID, supervisorUID string) client.Reader {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	gv := schema.GroupVersion{Group: "iaas.vmware.com", Version: "v1alpha2"}
	scheme.AddKnownTypeWithName(gv.WithKind("SupervisorNamespace"), &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(gv.WithKind("SupervisorNamespaceList"), &unstructured.UnstructuredList{})
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant", UID: types.UID(namespaceUID)}}
	supervisor := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
		"metadata": map[string]interface{}{"name": "tenant", "uid": supervisorUID},
	}}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(namespace, supervisor).Build()
}

func TestValidateRejectsEmptyUIDs(t *testing.T) {
	for _, tc := range []struct{ name, namespaceUID, supervisorUID string }{
		{"namespace", "", "supervisor-uid"}, {"supervisor", "namespace-uid", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(context.Background(), namespaceIdentityReader(tc.namespaceUID, tc.supervisorUID), []string{"tenant"})
			require.ErrorContains(t, err, "empty Kubernetes Namespace or SupervisorNamespace UID")
			var unavailable *UnavailableError
			require.ErrorAs(t, err, &unavailable)
		})
	}
}

type versionErrorReader struct {
	client.Reader
	namespaceErr  error
	versionErrors map[string]error
	calls         []string
}

func (r *versionErrorReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*corev1.Namespace); ok {
		if r.namespaceErr != nil {
			return r.namespaceErr
		}
		return r.Reader.Get(ctx, key, obj, opts...)
	}
	version := obj.GetObjectKind().GroupVersionKind().Version
	r.calls = append(r.calls, version)
	if err := r.versionErrors[version]; err != nil {
		return err
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestValidateClassifiesReadFailures(t *testing.T) {
	notFound := apierrors.NewNotFound(schema.GroupResource{Group: "iaas.vmware.com", Resource: "supervisornamespaces"}, "tenant")
	noMatch := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "iaas.vmware.com", Kind: "SupervisorNamespace"}}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "tenant", errors.New("denied"))
	timeout := apierrors.NewTimeoutError("timeout", 1)
	for _, tc := range []struct {
		name                  string
		namespaceErr          error
		versions              map[string]error
		unavailable, notFound bool
		calls                 int
	}{
		{name: "namespace timeout", namespaceErr: timeout},
		{name: "namespace forbidden", namespaceErr: forbidden},
		{name: "both versions unavailable", versions: map[string]error{"v1alpha2": noMatch, "v1alpha1": noMatch}, calls: 2},
		{name: "missing legacy version", versions: map[string]error{"v1alpha2": noMatch, "v1alpha1": notFound}, unavailable: true, notFound: true, calls: 2},
		{name: "missing current version", versions: map[string]error{"v1alpha2": notFound, "v1alpha1": noMatch}, unavailable: true, notFound: true, calls: 2},
		{name: "supervisor forbidden", versions: map[string]error{"v1alpha2": forbidden}, calls: 1},
		{name: "supervisor timeout", versions: map[string]error{"v1alpha2": timeout}, calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &versionErrorReader{Reader: liveNamespaceReader(), namespaceErr: tc.namespaceErr, versionErrors: tc.versions}
			err := Validate(context.Background(), reader, []string{"tenant"})
			require.Error(t, err)
			var unavailable *UnavailableError
			require.Equal(t, tc.unavailable, errors.As(err, &unavailable))
			require.Equal(t, tc.notFound, apierrors.IsNotFound(err))
			require.Len(t, reader.calls, tc.calls)
		})
	}
}
