/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package v1alpha1

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

func TestSecurityPolicyPortCELValidation(t *testing.T) {
	for mode, path := range map[string]string{
		"legacy": "../../../../build/yaml/crd/legacy/nsx.vmware.com_securitypolicies.yaml",
		"vpc":    "../../../../build/yaml/crd/vpc/crd.nsx.vmware.com_securitypolicies.yaml",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var crd extensionsv1.CustomResourceDefinition
			require.NoError(t, yaml.Unmarshal(data, &crd))
			extensionsv1.SetDefaults_CustomResourceDefinition(&crd)
			crd.Status.StoredVersions = []string{"v1alpha1"}
			var internal apiextensions.CustomResourceDefinition
			require.NoError(t, extensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&crd, &internal, nil))
			require.Empty(t, crdvalidation.ValidateCustomResourceDefinition(ctx, &internal))

			var props apiextensions.JSONSchemaProps
			require.NoError(t, extensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &props, nil))
			structural, err := schema.NewStructural(&props)
			require.NoError(t, err)
			validator := cel.NewValidator(structural, true, celconfig.PerCallLimit)
			require.NotNil(t, validator)

			for _, tc := range []struct {
				name  string
				port  map[string]any
				valid bool
			}{
				{"neither port field set", map[string]any{}, true},
				{"named port", map[string]any{"port": "http"}, true},
				{"integer port", map[string]any{"port": int64(80)}, true},
				{"ascending range", map[string]any{"port": int64(80), "endPort": int64(90)}, true},
				{"equal range endpoints", map[string]any{"port": int64(80), "endPort": int64(80)}, true},
				{"descending range", map[string]any{"port": int64(90), "endPort": int64(80)}, false},
				{"named port with endPort", map[string]any{"port": "http", "endPort": int64(90)}, false},
				{"stringified integer with endPort", map[string]any{"port": "80", "endPort": int64(90)}, false},
				{"positive endPort without port", map[string]any{"endPort": int64(6000)}, true},
				{"zero endPort without port", map[string]any{"endPort": int64(0)}, true},
				{"negative endPort without port", map[string]any{"endPort": int64(-1)}, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					rule := map[string]any{"action": "Allow", "direction": "Ingress", "ports": []any{tc.port}}
					obj := map[string]any{"spec": map[string]any{"rules": []any{rule}}}
					defaulting.Default(obj, structural)
					errs, _ := validator.Validate(ctx, field.NewPath("resource"), structural, obj, nil, celconfig.RuntimeCELCostBudget)
					if tc.valid {
						require.Empty(t, errs)
						return
					}
					require.Len(t, errs, 1)
					require.Equal(t, "resource.spec.rules[0].ports[0]", errs[0].Field)
					require.Equal(t, "endPort must be greater than or equal to the integer port (0 when omitted)", errs[0].Detail)
				})
			}
		})
	}
}
