/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package common

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/vmware-tanzu/nsx-operator/pkg/config"
)

func TestNamespaceVPCNetworking(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, netop.AddToScheme(scheme))
	for _, tc := range []struct {
		name                        string
		provider, legacy            netop.NetworkProvider
		associated, bound, migrated bool
		phase                       VPCNetworkingPhase
	}{
		{name: "old native namespace", phase: VPCNetworkingActive},
		{name: "coordinated but not yet bound", associated: true},
		{name: "coordinated but not yet propagated", associated: true, bound: true, phase: VPCNetworkingBootstrap},
		{name: "VDS with prepared target", provider: netop.NetworkProviderVSphereDistributed, bound: true},
		{name: "VDS with coordinated target", provider: netop.NetworkProviderVSphereDistributed, associated: true, bound: true, phase: VPCNetworkingBootstrap},
		{name: "native VPC", provider: netop.NetworkProviderVPC, phase: VPCNetworkingActive},
		{name: "VDS cutover waiting for target", provider: netop.NetworkProviderVPC, legacy: netop.NetworkProviderVSphereDistributed, migrated: true},
		{name: "VDS cutover", provider: netop.NetworkProviderVPC, legacy: netop.NetworkProviderVSphereDistributed, bound: true, phase: VPCNetworkingActive, migrated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}
			if tc.associated {
				ns.Labels = map[string]string{netop.NamespaceNetworkLabelKey: "config"}
			}
			if tc.bound {
				ns.Annotations = map[string]string{config.VPCNetworkConfigAnnotation: "target"}
			}
			b := fake.NewClientBuilder().WithScheme(scheme)
			if tc.provider != "" {
				b = b.WithObjects(&netop.NetworkSettings{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: ns.Name}, Provider: tc.provider, LegacyProvider: tc.legacy})
			}
			phase, migrated, err := NamespaceVPCNetworking(context.Background(), b.Build(), ns)
			require.NoError(t, err)
			require.Equal(t, tc.phase, phase)
			require.Equal(t, tc.migrated, migrated)
		})
	}
}
