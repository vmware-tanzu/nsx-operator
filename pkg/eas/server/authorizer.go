/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package server

import (
	"fmt"

	genericapiserver "k8s.io/apiserver/pkg/server"
	genericoptions "k8s.io/apiserver/pkg/server/options"

	easv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1"
)

// applyDelegatedAuth verifies the aggregation proxy using the request-header CA
// from kube-system/extension-apiserver-authentication. The host-network listener
// is also reachable directly, so resource access must be authorized here.
func (s *EASServer) applyDelegatedAuth(cfg *genericapiserver.Config) error {
	authn := genericoptions.NewDelegatingAuthenticationOptions()
	authn.RemoteKubeConfigFile = s.kubeConfigFile
	if err := authn.ApplyTo(&cfg.Authentication, cfg.SecureServing, cfg.OpenAPIConfig); err != nil {
		return fmt.Errorf("configure EAS authentication: %w", err)
	}

	// Stale discovery can block namespace finalization even after all content
	// is gone. Keep discovery and OpenAPI independent of SubjectAccessReview.
	// AlwaysAllowPaths only matches non-resource requests.
	gv := easv1alpha1.GroupVersion
	authz := genericoptions.NewDelegatingAuthorizationOptions().WithAlwaysAllowPaths(
		"/apis", "/apis/"+gv.Group, "/apis/"+gv.String(),
		"/openapi/v2", "/openapi/v3", "/openapi/v3/*",
	)
	authz.RemoteKubeConfigFile = s.kubeConfigFile
	if err := authz.ApplyTo(&cfg.Authorization); err != nil {
		return fmt.Errorf("configure EAS authorization: %w", err)
	}
	return nil
}
