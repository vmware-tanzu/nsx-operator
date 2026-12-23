/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package server

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apidiscoveryv2 "k8s.io/api/apidiscovery/v2"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	genericoptions "k8s.io/apiserver/pkg/server/options"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/util/cert"

	easv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1"
)

func TestDiscoveryAndResourceAuthorization(t *testing.T) {
	// The aggregation controller needs discovery even when reviews are unavailable.
	// A direct connection to the same listener must not confer resource access.
	ca, _, err := cert.GenerateSelfSignedCertKey("localhost", nil, nil)
	require.NoError(t, err)
	var reviews atomic.Int32
	kube := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/namespaces/kube-system/configmaps/extension-apiserver-authentication":
			cm := corev1.ConfigMap{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
				Data: map[string]string{
					"requestheader-client-ca-file":   string(ca),
					"requestheader-username-headers": `["X-Remote-User"]`,
					"requestheader-allowed-names":    `["front-proxy-client"]`,
				},
			}
			assert.NoError(t, json.NewEncoder(w).Encode(cm))
		case "/apis/authorization.k8s.io/v1/subjectaccessreviews":
			reviews.Add(1)
			var review authorizationv1.SubjectAccessReview
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&review))
			assert.Equal(t, user.Anonymous, review.Spec.User)
			if assert.NotNil(t, review.Spec.ResourceAttributes) {
				assert.Equal(t, "subnetstatuses", review.Spec.ResourceAttributes.Resource)
			}
			review.Status.Denied = true
			assert.NoError(t, json.NewEncoder(w).Encode(review))
		default:
			t.Errorf("unexpected Kubernetes request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer kube.Close()

	s := newTestEASServer(t)
	s.kubeConfigFile = filepath.Join(t.TempDir(), "kubeconfig")
	cfg := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: test
  cluster:
    server: %s
contexts:
- name: test
  context:
    cluster: test
current-context: test
`, kube.URL)
	require.NoError(t, os.WriteFile(s.kubeConfigFile, []byte(cfg), 0600))

	opts := genericoptions.NewSecureServingOptions().WithLoopback()
	opts.Listener, err = net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer opts.Listener.Close()
	opts.ServerCert.CertDirectory = ""
	require.NoError(t, opts.MaybeDefaultWithSelfSignedCerts("localhost", nil, nil))
	srv, err := s.newGenericAPIServer(opts)
	require.NoError(t, err)
	defer srv.Destroy()
	srv.PrepareRun()

	gv := easv1alpha1.GroupVersion
	gvPath := "/apis/" + gv.String()
	req := httptest.NewRequest(http.MethodGet, "/apis", nil)
	req.Header.Set("Accept", discovery.AcceptV2)
	w := httptest.NewRecorder()
	srv.Handler.FullHandlerChain.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var groups apidiscoveryv2.APIGroupDiscoveryList
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &groups))
	require.Len(t, groups.Items, 1)
	require.Equal(t, gv.Group, groups.Items[0].Name)
	require.Len(t, groups.Items[0].Versions, 1)
	version := groups.Items[0].Versions[0]
	assert.Equal(t, gv.Version, version.Version)
	assert.Equal(t, apidiscoveryv2.DiscoveryFreshnessCurrent, version.Freshness)
	assert.NotEmpty(t, version.Resources)

	for _, path := range []string{"/apis/" + gv.Group, gvPath, "/openapi/v2", "/openapi/v3", "/openapi/v3" + gvPath} {
		w := httptest.NewRecorder()
		srv.Handler.FullHandlerChain.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		assert.Equal(t, http.StatusOK, w.Code, path)
	}
	require.Zero(t, reviews.Load())

	req = httptest.NewRequest(http.MethodGet, gvPath+"/namespaces/test/subnetstatuses", nil)
	req.Header.Set("X-Remote-User", "unverified")
	w = httptest.NewRecorder()
	srv.Handler.FullHandlerChain.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.EqualValues(t, 1, reviews.Load())
}
