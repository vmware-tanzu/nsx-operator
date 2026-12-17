// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

const (
	testTenantVPC = "/orgs/default/projects/default/vpcs/tenant"
	testLBVPC     = "/orgs/default/projects/default/vpcs/shared-lb"
)

func TestObserveNamespaceProvider(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, netop.AddToScheme, vpc.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	registerProviderSupervisorNamespaces(scheme)
	for _, tc := range []struct {
		name    string
		change  func(*providerFixture)
		wantErr string
	}{
		{name: "pre-created VPC", change: func(*providerFixture) {}},
		{name: "legacy SupervisorNamespace shape", change: func(f *providerFixture) {
			f.supervisor.SetAPIVersion("iaas.vmware.com/v1alpha1")
			f.supervisor.Object["spec"] = map[string]any{"vpcNetworkConfig": map[string]any{"vpc": testTenantVPC}}
			f.nnc.OwnerReferences[0].APIVersion = f.supervisor.GetAPIVersion()
		}},
		{name: "auto-created VPC", change: func(f *providerFixture) {
			f.supervisor.Object["spec"] = map[string]any{"networking": map[string]any{"vpcNetworkConfig": map[string]any{"vpcConfig": map[string]any{}}}}
			f.nnc.Spec.VPCConfig.VPC = ""
			f.nnc.Spec.VPCConfig.AutoCreateConfig = netop.AutoCreateVPCConfig{NSXProject: "/orgs/default/projects/default", VPCConnectivityProfile: "/orgs/default/projects/default/vpc-connectivity-profiles/profile"}
			f.config.Spec.VPC = ""
			f.config.Spec.NSXProject = f.nnc.Spec.VPCConfig.AutoCreateConfig.NSXProject
			f.config.Spec.VPCConnectivityProfile = f.nnc.Spec.VPCConfig.AutoCreateConfig.VPCConnectivityProfile
		}},
		{name: "native VPC pair", change: func(f *providerFixture) { f.settings.LegacyProvider = "" },
			wantErr: "legacyProvider vsphere-distributed"},
		{name: "only effective state exists", change: func(f *providerFixture) { unstructured.RemoveNestedField(f.supervisor.Object, "spec") },
			wantErr: "SupervisorNamespace VPC intent"},
		{name: "system NNC", change: func(f *providerFixture) {
			f.ns.Labels[netop.NamespaceNetworkLabelKey] = "system"
			f.nnc.Name = "system"
			f.nnc.OwnerReferences[0] = *metav1.NewControllerRef(&metav1.ObjectMeta{Name: "default", UID: "system-owner"}, netop.SchemeGroupVersion.WithKind("WorkloadNetworkConfiguration"))
		}, wantErr: "SupervisorNamespace-owned"},
		{name: "stale generation", change: func(f *providerFixture) { f.nnc.Generation++ },
			wantErr: "current NamespaceNetworkConfiguration"},
		{name: "namespace still reconciling", change: func(f *providerFixture) {
			f.nnc.Status.AssociatedNamespaces[0].Status = netop.NamespaceNetworkReconciling
		}, wantErr: "reconcile this namespace"},
		{name: "wrong VPC", change: func(f *providerFixture) { f.config.Spec.VPC = testLBVPC },
			wantErr: "with the intended VPC"},
		{name: "wrong load balancer VPC", change: func(f *providerFixture) { f.config.Spec.LoadBalancerVPC = testTenantVPC },
			wantErr: "shared loadBalancerVPC"},
		{name: "unrealized VPC", change: func(f *providerFixture) { f.config.Status.VPCs = nil },
			wantErr: "VPC realization"},
		{name: "settings from a replaced NNC", change: func(f *providerFixture) { f.settings.OwnerReferences[0].UID = "previous-nnc" },
			wantErr: "owned by the current NamespaceNetworkConfiguration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newProviderFixture("tenant")
			tc.change(&fixture)
			kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fixture.objects()...).Build()
			err := observeNamespaceProvider(t.Context(), kube, fixture.ns.Name, testLBVPC, nil)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
			require.ErrorAs(t, err, new(namespaceProviderPending))
		})
	}
}

func registerProviderSupervisorNamespaces(scheme *runtime.Scheme) {
	for _, version := range []string{"v1alpha1", "v1alpha2"} {
		gv := schema.GroupVersion{Group: "iaas.vmware.com", Version: version}
		scheme.AddKnownTypeWithName(gv.WithKind("SupervisorNamespace"), &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gv.WithKind("SupervisorNamespaceList"), &unstructured.UnstructuredList{})
	}
}

type providerFixture struct {
	supervisor *unstructured.Unstructured
	ns         *corev1.Namespace
	nnc        *netop.NamespaceNetworkConfiguration
	config     *vpc.VPCNetworkConfiguration
	settings   *netop.NetworkSettings
	network    *netop.Network
}

func (f providerFixture) objects() []client.Object {
	return []client.Object{f.supervisor, f.ns, f.nnc, f.config, f.settings, f.network}
}

func (f providerFixture) useVDS() {
	f.supervisor.Object["spec"] = map[string]any{"keep": "unchanged", "networking": map[string]any{
		"vsphereNetworkConfig": map[string]any{"networks": []any{map[string]any{"name": "workload-network"}}},
	}}
	f.settings.Provider = netop.NetworkProviderVSphereDistributed
	f.settings.LegacyProvider = ""
}

func mappedNamespaceTarget() NamespaceVPCTarget {
	return NamespaceVPCTarget{VPC: testTenantVPC, SharedSubnets: []NamespaceSharedSubnet{
		{Path: testTenantVPC + "/subnets/workload", Name: "workload-network", VMDefault: true},
	}}
}

func newProviderFixture(name string) providerFixture {
	nncName, configName := name+"-nnc", name+"-adopted"
	supervisorUID, nncUID := types.UID(name+"-supervisor"), types.UID(name+"-nnc")
	supervisor := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
		"metadata": map[string]any{"name": name, "uid": string(supervisorUID)},
		"spec":     map[string]any{"networking": map[string]any{"vpcNetworkConfig": map[string]any{"vpc": testTenantVPC}}},
	}}
	supervisorOwner := *metav1.NewControllerRef(supervisor, supervisor.GroupVersionKind())
	nncOwner := *metav1.NewControllerRef(&metav1.ObjectMeta{Name: nncName, UID: nncUID}, netop.SchemeGroupVersion.WithKind("NamespaceNetworkConfiguration"))
	return providerFixture{
		network:    &netop.Network{ObjectMeta: metav1.ObjectMeta{Name: "workload-network", Namespace: name, OwnerReferences: []metav1.OwnerReference{nncOwner}, Labels: map[string]string{"netoperator.vmware.com/managed-by-nnc": nncName, defaultNetworkLabel: "true"}}, Spec: netop.NetworkSpec{Type: netop.NetworkTypeVDS, ProviderRef: netop.NetworkProviderReference{APIGroup: netop.GroupName, Kind: "VSphereDistributedNetwork", Name: "workload-network"}}},
		supervisor: supervisor,
		ns: &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name,
			Labels:      map[string]string{netop.NamespaceNetworkLabelKey: nncName},
			Annotations: map[string]string{common.AnnotationVPCNetworkConfig: configName}}},
		nnc: &netop.NamespaceNetworkConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: nncName, UID: nncUID, Generation: 2, OwnerReferences: []metav1.OwnerReference{supervisorOwner}},
			Spec: netop.NamespaceNetworkSpec{Type: netop.NetworkProviderVPC,
				NamespaceNetworkConfig: netop.NamespaceNetworkConfig{VPCConfig: netop.VPCConfig{VPC: testTenantVPC}}},
			Status: &netop.NamespaceNetworkStatus{
				Conditions:           []metav1.Condition{{Type: netop.NamespaceNetworkConditionReady, Status: metav1.ConditionTrue, ObservedGeneration: 2}},
				AssociatedNamespaces: []netop.NamespaceNetworkAssociation{{Name: name, Status: netop.NamespaceNetworkReconciled}},
			},
		},
		config: &vpc.VPCNetworkConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: configName, OwnerReferences: []metav1.OwnerReference{nncOwner}},
			Spec:       vpc.VPCNetworkConfigurationSpec{VPC: testTenantVPC, LoadBalancerVPC: testLBVPC},
			Status:     vpc.VPCNetworkConfigurationStatus{VPCs: []vpc.VPCInfo{{VPCPath: testTenantVPC}}},
		},
		settings: &netop.NetworkSettings{
			ObjectMeta:     metav1.ObjectMeta{Namespace: name, Name: "default", OwnerReferences: []metav1.OwnerReference{nncOwner}},
			Provider:       netop.NetworkProviderVPC,
			LegacyProvider: netop.NetworkProviderVSphereDistributed,
		},
	}
}
