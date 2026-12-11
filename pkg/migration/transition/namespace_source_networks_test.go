// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRetainedVDSConfiguration(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, netop.AddToScheme(scheme))
	for _, tc := range []struct {
		name   string
		change func(*providerFixture)
		want   string
	}{
		{name: "retained default", change: func(*providerFixture) {}},
		{name: "missing default", change: func(f *providerFixture) { delete(f.network.Labels, defaultNetworkLabel) }, want: "exactly one default"},
		{name: "missing ownership", change: func(f *providerFixture) { f.network.OwnerReferences = nil }, want: "invalid provider or ownership"},
		{name: "foreign provider", change: func(f *providerFixture) { f.network.Spec.ProviderRef.Kind = "Other" }, want: "invalid provider or ownership"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProviderFixture("tenant")
			tc.change(&f)
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(f.network).Build()
			source, err := retainedVDSConfiguration(t.Context(), kube, "tenant")
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			require.True(t, sameVDSConfiguration(map[string]any{"networks": []any{map[string]any{"name": "workload-network"}}}, source))
			require.False(t, sameVDSConfiguration(map[string]any{"networks": []any{map[string]any{"name": "workload-network"}}, "future": true}, source))
		})
	}
}

func TestRetainedVDSConfigurationUsesProviderRefAndNamespaceDefault(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, netop.AddToScheme(scheme))
	fixture := newProviderFixture("tenant")
	secondary := fixture.network.DeepCopy()
	secondary.Name = "other-network"
	secondary.Spec.ProviderRef.Name = "vdn-secondary"
	delete(secondary.Labels, defaultNetworkLabel)
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fixture.network, secondary).Build()
	source, err := retainedVDSConfiguration(t.Context(), kube, "tenant")
	require.NoError(t, err)
	require.Equal(t, "workload-network", source["defaultWorkloadNetwork"])
	require.True(t, sameVDSConfiguration(map[string]any{"networks": []any{
		map[string]any{"name": "workload-network"}, map[string]any{"name": "vdn-secondary"},
	}, "defaultWorkloadNetwork": "workload-network"}, source))
	secondary.Labels[defaultNetworkLabel] = "true"
	require.NoError(t, kube.Update(t.Context(), secondary))
	_, err = retainedVDSConfiguration(t.Context(), kube, "tenant")
	require.ErrorContains(t, err, "multiple default")
}
