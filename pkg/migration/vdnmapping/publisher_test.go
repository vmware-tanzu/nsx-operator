// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

const targetPath = "/orgs/default/projects/workload/vpcs/target/subnets/vlan-120"

func testPublisher(t *testing.T, objects ...client.Object) (Publisher, client.Client, *vpc.VPCNetworkConfiguration) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	require.NoError(t, vpc.AddToScheme(scheme))
	config := &vpc.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "staging-config"},
		Spec: vpc.VPCNetworkConfigurationSpec{
			Subnets: []vpc.SharedSubnet{{Path: "/orgs/default/projects/workload/vpcs/target/subnets/other", Name: "existing", VMDefault: true}},
		},
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: StagingNamespace, Annotations: map[string]string{nsx.AnnotationVPCNetworkConfig: config.Name},
	}}
	link := &unstructured.Unstructured{}
	link.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind(linkKind))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, namespace, config)...).
		WithIndex(link, sourceNameField, func(obj client.Object) []string {
			name, _, _ := unstructured.NestedString(obj.(*unstructured.Unstructured).Object, "spec", "sourceVDN", "name")
			return []string{name}
		}).Build()
	return Publisher{Reader: kube, Writer: kube}, kube, config
}

func TestPublisherWaitsForExactStagingSubnetBeforePublishing(t *testing.T) {
	ctx := context.Background()
	source := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "source-vdn", UID: "vdn-source-uid"}}
	source.Spec.PortGroupID = "dvportgroup-1"
	mapping := Mapping{SourceName: source.Name, SourceUID: source.UID, SubnetPath: targetPath, PortSettings: map[string]string{
		"dvportgroup-2": targetPath + "/port-settings/second",
		"dvportgroup-1": targetPath + "/port-settings/first",
	}}
	subnet := &vpc.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "staging-alias", Namespace: StagingNamespace,
			Annotations: map[string]string{nsx.AnnotationAssociatedResource: "workload:wrong-vpc:vlan-120"}},
		Status: vpc.SubnetStatus{Shared: true, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}},
	}
	publisher, kube, config := testPublisher(t, source, subnet)
	previous := config.Spec.Subnets[0]
	link, err := publisher.Reconcile(ctx, mapping)
	require.NoError(t, err)
	require.Nil(t, link)
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(config), config))
	require.Equal(t, []vpc.SharedSubnet{previous, {Path: targetPath}}, config.Spec.Subnets)

	subnet.Annotations[nsx.AnnotationAssociatedResource] = "workload:target:vlan-120"
	subnet.Status.Conditions = nil
	require.NoError(t, kube.Update(ctx, subnet))
	link, err = publisher.Reconcile(ctx, mapping)
	require.NoError(t, err)
	require.Nil(t, link)

	subnet.Status.Conditions = []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}
	require.NoError(t, kube.Update(ctx, subnet))
	link, err = publisher.Reconcile(ctx, mapping)
	require.NoError(t, err)
	require.NotNil(t, link)
	require.Equal(t, source.UID, link.GetOwnerReferences()[0].UID)
	require.True(t, matchesMapping(link, mapping))
	reused, err := publisher.Reconcile(ctx, mapping)
	require.NoError(t, err)
	require.Equal(t, link.GetName(), reused.GetName())
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(config), config))
	require.Equal(t, []vpc.SharedSubnet{previous, {Path: targetPath}}, config.Spec.Subnets)

	mapping.PortSettings["dvportgroup-2"] = targetPath + "/port-settings/replacement"
	_, err = publisher.Reconcile(ctx, mapping)
	require.ErrorContains(t, err, "conflicts with the mapping")
}

func TestConcurrentStagingShareWritesPreserveOtherPaths(t *testing.T) {
	ctx := context.Background()
	publisher, kube, config := testPublisher(t)
	other := "/orgs/default/projects/workload/vpcs/target/subnets/second-vlan"
	paths := []string{targetPath, targetPath, other}
	var workers sync.WaitGroup
	errs := make(chan error, len(paths))
	for _, path := range paths {
		workers.Go(func() { errs <- publisher.ensureShare(ctx, path) })
	}
	workers.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	previous := config.Spec.Subnets[0]
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(config), config))
	require.ElementsMatch(t, []vpc.SharedSubnet{previous, {Path: targetPath}, {Path: other}}, config.Spec.Subnets)
}

func TestStagingShareRejectsConfigurationUsedByAnotherNamespace(t *testing.T) {
	ctx := context.Background()
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "tenant", Annotations: map[string]string{nsx.AnnotationVPCNetworkConfig: "staging-config"},
	}}
	publisher, kube, config := testPublisher(t, tenant)
	require.ErrorContains(t, publisher.ensureShare(ctx, targetPath), "also used by namespace tenant")
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(config), config))
	require.Len(t, config.Spec.Subnets, 1)
}

func TestSameNameVDNReplacementUsesNewLinkIdentity(t *testing.T) {
	ctx := context.Background()
	source := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn", UID: "new-vdn-uid"}}
	source.Spec.PortGroupID = "dvportgroup-1"
	mapping := Mapping{SourceName: source.Name, SourceUID: "old-vdn-uid", SubnetPath: targetPath,
		PortSettings: map[string]string{"dvportgroup-1": targetPath + "/port-settings/first"}}
	oldLink, err := newLink(mapping)
	require.NoError(t, err)
	subnet := &vpc.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "staging-alias", Namespace: StagingNamespace,
			Annotations: map[string]string{nsx.AnnotationAssociatedResource: "workload:target:vlan-120"}},
		Status: vpc.SubnetStatus{Shared: true, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}},
	}
	publisher, _, _ := testPublisher(t, source, oldLink, subnet)
	_, err = publisher.Reconcile(ctx, mapping)
	require.ErrorContains(t, err, "source VDN vdn was replaced")
	mapping.SourceUID = source.UID
	link, err := publisher.Reconcile(ctx, mapping)
	require.NoError(t, err)
	require.NotNil(t, link)
	require.NotEqual(t, oldLink.GetName(), link.GetName())
	require.Equal(t, source.UID, link.GetOwnerReferences()[0].UID)
}
