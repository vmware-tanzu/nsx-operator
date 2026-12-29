/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package infrastructure

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestReadSupervisorIDCandidateFromNCPConfig(t *testing.T) {
	const namespace = "vmware-system-nsx"
	const supervisorID = "52569859-341a-4a3a-834e-be4e9fa9edaf"
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	for _, test := range []struct {
		name      string
		namespace string
		ini       string
		wantError string
	}{
		{name: "adaptor cluster", namespace: namespace, ini: "[DEFAULT]\ncluster=ignored\n[coe]\ncluster = " + supervisorID},
		{name: "wrong Namespace", namespace: "another-namespace", ini: "[coe]\ncluster=" + supervisorID, wantError: "read ConfigMap vmware-system-nsx/nsx-ncp-config"},
		{name: "missing data", namespace: namespace, wantError: "has no ncp.ini data"},
		{name: "invalid INI", namespace: namespace, ini: "[coe", wantError: "parse ncp.ini"},
		{name: "missing cluster", namespace: namespace, ini: "[DEFAULT]\ncluster=" + supervisorID, wantError: "has no [coe] cluster value"},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: test.namespace, Name: ncpConfigMapName},
				Data:       map[string]string{"ncp.ini": test.ini},
			}).Build()
			got, err := ReadSupervisorIDCandidateFromNCPConfig(t.Context(), reader, namespace)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				require.Empty(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, supervisorID, got)
		})
	}
}
