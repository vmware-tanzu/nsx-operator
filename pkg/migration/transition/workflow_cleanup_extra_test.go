/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

func TestVerifyDistinctDVPGsRejectsInvalidBacking(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, netop.AddToScheme(scheme))
	base := fake.NewClientBuilder().WithScheme(scheme).Build()
	for _, tc := range []struct {
		name string
		spec map[string]interface{}
		want string
	}{
		{"invalid singular type", map[string]interface{}{"portGroupID": int64(1)}, "portGroupID"},
		{"invalid plural type", map[string]interface{}{"portGroupIDs": "bad"}, "portGroupIDs"},
		{"empty plural identity", map[string]interface{}{"portGroupIDs": []interface{}{" "}}, "empty DVPG identity"},
		{"padded singular identity", map[string]interface{}{"portGroupID": " dvpg"}, "invalid DVPG identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vdn := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": netop.SchemeGroupVersion.String(), "kind": "VSphereDistributedNetwork", "metadata": map[string]interface{}{"name": "owner"}, "spec": tc.spec}}
			reader := sourceVDNUnstructuredReader{Reader: base, vdns: map[string]*unstructured.Unstructured{"owner": vdn}}
			err := verifyDistinctDVPGs(context.Background(), reader, map[string]struct{}{"owner": {}}, &api.NamespaceNetworkTransition{})
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestSourceVDNsRejectsInvalidScopeAndReferences(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, netop.AddToScheme(scheme))
	ctx := context.Background()
	reader := fake.NewClientBuilder().WithScheme(scheme).Build()
	_, err := sourceVDNsForNamespaces(ctx, reader, nil)
	require.ErrorContains(t, err, "no namespaces")
	_, err = sourceVDNsForNamespaces(ctx, reader, &api.NamespaceNetworkTransition{Spec: api.NamespaceNetworkTransitionSpec{Namespaces: []string{""}}})
	require.ErrorContains(t, err, "empty namespace")
	network := &netop.Network{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "tenant"}, Spec: netop.NetworkSpec{Type: netop.NetworkTypeVDS}}
	reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(network).Build()
	_, err = sourceVDNsForNamespaces(ctx, reader, &api.NamespaceNetworkTransition{Spec: api.NamespaceNetworkTransitionSpec{Namespaces: []string{"tenant"}}})
	require.ErrorContains(t, err, "unsupported or incomplete source VDN reference")
}

func TestVerifyDistinctDVPGsChecksConfiguredNetworks(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, netop.AddToScheme(scheme))
	network := &netop.Network{ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "tenant"}, Spec: netop.NetworkSpec{Type: netop.NetworkTypeVDS, ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: "source"}}}
	owner := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "owner"}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "shared"}}
	source := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "source"}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "other"}}
	configured := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "configured"}, Spec: netop.VSphereDistributedNetworkSpec{PortGroupID: "shared"}}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(network, owner, source, configured).Build()
	for _, tc := range []struct {
		name   string
		config *api.NamespaceNetworkConfiguration
	}{
		{"dhcp", &api.NamespaceNetworkConfiguration{NamespaceDHCPNetworks: []api.DHCPNetworkConfiguration{{VDNName: "configured"}}}},
		{"resource naming", &api.NamespaceNetworkConfiguration{ResourceNaming: &api.NamespaceResourceNaming{Networks: []api.VDNResourceNaming{{VDNName: "configured"}}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := &api.NamespaceNetworkTransition{Spec: api.NamespaceNetworkTransitionSpec{Namespaces: []string{"tenant"}, NetworkConfiguration: tc.config}}
			require.ErrorContains(t, verifyDistinctDVPGs(context.Background(), reader, map[string]struct{}{"owner": {}}, batch), "share DVPG")
		})
	}
}
