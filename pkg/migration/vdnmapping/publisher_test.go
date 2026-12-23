// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	nsx "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

const targetPath = "/orgs/default/projects/workload/vpcs/target/subnets/vlan-120"

func testPublisher(t *testing.T, objects ...client.Object) (Publisher, client.Client, *unstructured.Unstructured) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, vpc.AddToScheme(scheme))
	require.NoError(t, netop.AddToScheme(scheme))
	namespace := &unstructured.Unstructured{}
	namespace.SetGroupVersionKind(supervisorNamespaceGVK)
	namespace.SetName(StagingNamespace)
	require.NoError(t, unstructured.SetNestedMap(namespace.Object, map[string]any{
		"vpc": "/orgs/default/projects/workload/vpcs/target",
		"sharedSubnets": []any{map[string]any{
			"path": "/orgs/default/projects/workload/vpcs/target/subnets/other", "name": "existing", "vmDefault": "True",
		}},
	}, "spec", "networking", "vpcNetworkConfig"))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(objects, namespace)...).Build()
	return Publisher{Reader: kube, Writer: kube}, kube, namespace
}

func TestNewLinkWireSpec(t *testing.T) {
	mapping := Mapping{SourceName: "source", SourceUID: "source-uid", SubnetPath: targetPath, PortSettings: map[string]string{"dvpg-1": targetPath + "/port-settings/first"}}
	link, err := newLink(mapping)
	require.NoError(t, err)
	data, err := json.Marshal(link.Spec)
	require.NoError(t, err)
	require.JSONEq(t, `{"sourceVDN":{"name":"source"},"subnetPath":"/orgs/default/projects/workload/vpcs/target/subnets/vlan-120","dvpgMappings":[{"portGroupID":"dvpg-1","portSettingPath":"/orgs/default/projects/workload/vpcs/target/subnets/vlan-120/port-settings/first"}]}`, string(data))
}

func TestPublisherWaitsForTerminatingOwnedLink(t *testing.T) {
	ctx := context.Background()
	source := testSourceVDN(t, "source-vdn", "vdn-source-uid", "dvportgroup-1")
	mapping := Mapping{SourceName: source.GetName(), SourceUID: source.GetUID(), SubnetPath: targetPath,
		PortSettings: map[string]string{"dvportgroup-1": targetPath + "/port-settings/first"}}
	link, err := newLink(mapping)
	require.NoError(t, err)
	deletionTime := metav1.Now()
	link.SetDeletionTimestamp(&deletionTime)
	link.SetFinalizers([]string{"test.finalizer"})
	subnet := &vpc.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "staging", Namespace: StagingNamespace,
		Annotations: map[string]string{nsx.AnnotationAssociatedResource: "workload:target:vlan-120"}},
		Status: vpc.SubnetStatus{Shared: true, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}}}
	publisher, _, _ := testPublisher(t, source, subnet, link)
	actual, err := publisher.Reconcile(ctx, mapping)
	require.NoError(t, err)
	require.Nil(t, actual)
}

func testSourceVDN(t *testing.T, name string, uid types.UID, dvpgs ...string) *netop.VSphereDistributedNetwork {
	t.Helper()
	vdn := &netop.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: name, UID: uid}}
	vdn.Spec.PortGroupID = dvpgs[0]
	if len(dvpgs) > 1 {
		vdn.Spec.PortGroupIDs = dvpgs
	}
	return vdn
}

func TestPublisherRejectsDuplicateSourceDVPGs(t *testing.T) {
	source := testSourceVDN(t, "source", "uid", "dvpg-1", "dvpg-1")
	publisher, _, _ := testPublisher(t, source)
	mapping := Mapping{SourceName: source.Name, SourceUID: source.UID, PortSettings: map[string]string{"dvpg-1": "one", "dvpg-2": "two"}}
	require.ErrorContains(t, publisher.checkSource(context.Background(), mapping), "duplicate DVPG identity")
}

func subnetShares(t *testing.T, ns *unstructured.Unstructured) []any {
	t.Helper()
	shares, _, err := unstructured.NestedSlice(ns.Object, "spec", "networking", "vpcNetworkConfig", "sharedSubnets")
	require.NoError(t, err)
	return shares
}

func TestPublisherWaitsForExactStagingSubnetBeforePublishing(t *testing.T) {
	ctx := context.Background()
	source := testSourceVDN(t, "source-vdn", "vdn-source-uid", "dvportgroup-1", "dvportgroup-2")
	mapping := Mapping{SourceName: source.GetName(), SourceUID: source.GetUID(), SubnetPath: targetPath, PortSettings: map[string]string{
		"dvportgroup-2": targetPath + "/port-settings/second",
		"dvportgroup-1": targetPath + "/port-settings/first",
	}}
	subnet := &vpc.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "staging-alias", Namespace: StagingNamespace,
			Annotations: map[string]string{nsx.AnnotationAssociatedResource: "workload:wrong-vpc:vlan-120"}},
		Status: vpc.SubnetStatus{Shared: true, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}},
	}
	publisher, kube, staging := testPublisher(t, source, subnet)
	partial := mapping
	partial.PortSettings = map[string]string{"dvportgroup-1": mapping.PortSettings["dvportgroup-1"]}
	_, err := publisher.Reconcile(ctx, partial)
	require.ErrorContains(t, err, "requires mappings for all 2 backing DVPGs")
	expected := staging.DeepCopy()
	require.NoError(t, unstructured.SetNestedSlice(expected.Object, append(subnetShares(t, staging), map[string]any{"path": targetPath}),
		"spec", "networking", "vpcNetworkConfig", "sharedSubnets"))
	link, err := publisher.Reconcile(ctx, mapping)
	require.NoError(t, err)
	require.Nil(t, link)
	desired, err := newLink(mapping)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(kube.Get(ctx, client.ObjectKeyFromObject(desired), desired)), "a pending Subnet must not publish a link")
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(staging), staging))
	require.Equal(t, expected.Object["spec"], staging.Object["spec"])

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
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(link), desired))
	require.Equal(t, source.GetUID(), desired.GetOwnerReferences()[0].UID)
	require.True(t, matchesMapping(desired, mapping))
	reused, err := publisher.Reconcile(ctx, mapping)
	require.NoError(t, err)
	require.Equal(t, link.GetName(), reused.GetName())
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(staging), staging))
	require.Equal(t, expected.Object["spec"], staging.Object["spec"])

	mapping.PortSettings["dvportgroup-2"] = targetPath + "/port-settings/replacement"
	_, err = publisher.Reconcile(ctx, mapping)
	require.ErrorContains(t, err, "conflicts with the mapping")
}

func TestConcurrentStagingShareWritesPreserveOtherPaths(t *testing.T) {
	ctx := context.Background()
	publisher, kube, staging := testPublisher(t)
	previous := subnetShares(t, staging)[0]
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
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(staging), staging))
	require.ElementsMatch(t, []any{previous, map[string]any{"path": targetPath}, map[string]any{"path": other}}, subnetShares(t, staging))
}

func TestStagingShareWritesOnlyStagingSupervisorNamespace(t *testing.T) {
	ctx := context.Background()
	config := &vpc.VPCNetworkConfiguration{ObjectMeta: metav1.ObjectMeta{Name: "staging-config"}}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: StagingNamespace, Annotations: map[string]string{nsx.AnnotationVPCNetworkConfig: config.Name},
	}}
	tenant := &unstructured.Unstructured{}
	tenant.SetGroupVersionKind(supervisorNamespaceGVK)
	tenant.SetName("tenant")
	publisher, kube, staging := testPublisher(t, namespace, config, tenant)
	require.NoError(t, publisher.ensureShare(ctx, targetPath))
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(staging), staging))
	require.Contains(t, subnetShares(t, staging), map[string]any{"path": targetPath})
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(config), config))
	require.Empty(t, config.Spec.Subnets)
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(tenant), tenant))
	require.Empty(t, tenant.Object["spec"])
}

func TestStagingShareRequiresExistingVPCConfiguration(t *testing.T) {
	ctx := context.Background()
	publisher, kube, staging := testPublisher(t)
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(staging), staging))
	unstructured.RemoveNestedField(staging.Object, "spec", "networking", "vpcNetworkConfig")
	require.NoError(t, kube.Update(ctx, staging))
	require.ErrorContains(t, publisher.ensureShare(ctx, targetPath), "requires an existing spec.networking.vpcNetworkConfig")
}

func TestStagingShareFallsBackToV1Alpha1(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	legacy := &unstructured.Unstructured{}
	legacy.SetGroupVersionKind(supervisorNamespaceGVK)
	legacy.SetAPIVersion("iaas.vmware.com/v1alpha1")
	legacy.SetName(StagingNamespace)
	require.NoError(t, unstructured.SetNestedMap(legacy.Object, map[string]any{"vpc": "vpc"}, "spec", "vpcNetworkConfig"))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(legacy).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if obj.GetObjectKind().GroupVersionKind() == supervisorNamespaceGVK {
				return &meta.NoKindMatchError{GroupKind: supervisorNamespaceGVK.GroupKind(), SearchedVersions: []string{"v1alpha2"}}
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
	publisher := Publisher{Reader: kube, Writer: kube}
	require.NoError(t, publisher.ensureShare(ctx, targetPath))
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(legacy), legacy))
	shares, found, err := unstructured.NestedSlice(legacy.Object, "spec", "vpcNetworkConfig", "sharedSubnets")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []any{map[string]any{"path": targetPath}}, shares)
}

func TestStagingSubnetForbiddenReportsRBAC(t *testing.T) {
	publisher, _, _ := testPublisher(t)
	publisher.Reader = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return apierrors.NewForbidden(vpc.GroupVersion.WithResource("subnets").GroupResource(), "", nil)
		},
	}).Build()
	_, err := publisher.stagingSubnetReady(context.Background(), targetPath)
	require.ErrorContains(t, err, "build/yaml/migration/rbac-staging")
	require.True(t, apierrors.IsForbidden(err))
}

func TestSameNameVDNReplacementUsesNewLinkIdentity(t *testing.T) {
	ctx := context.Background()
	source := testSourceVDN(t, "vdn", "new-vdn-uid", "dvportgroup-1")
	mapping := Mapping{SourceName: source.GetName(), SourceUID: "old-vdn-uid", SubnetPath: targetPath,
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
	mapping.SourceUID = source.GetUID()
	link, err := publisher.Reconcile(ctx, mapping)
	require.NoError(t, err)
	require.NotNil(t, link)
	require.NotEqual(t, oldLink.GetName(), link.GetName())
	require.Equal(t, source.GetUID(), link.GetOwnerReferences()[0].UID)
}

func TestPublisherReusesLinkPublishedWhileCheckingShare(t *testing.T) {
	ctx := context.Background()
	source := testSourceVDN(t, "vdn", "source-uid", "dvportgroup-1")
	mapping := Mapping{SourceName: source.GetName(), SourceUID: source.GetUID(), SubnetPath: targetPath,
		PortSettings: map[string]string{"dvportgroup-1": targetPath + "/port-settings/first"}}
	link, err := newLink(mapping)
	require.NoError(t, err)
	canonicalName := link.GetName()
	link.SetName("existing-vdn-link")
	subnet := &vpc.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "staging-alias", Namespace: StagingNamespace,
			Annotations: map[string]string{nsx.AnnotationAssociatedResource: "workload:target:vlan-120"}},
		Status: vpc.SubnetStatus{Shared: true, Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}}},
	}
	publisher, kube, _ := testPublisher(t, source, subnet)
	publisher.Reader = interceptor.NewClient(kube.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*vpc.SubnetList); ok {
				require.NoError(t, c.Create(ctx, link))
			}
			return c.List(ctx, list, opts...)
		},
	})

	current, err := publisher.Reconcile(ctx, mapping)
	require.NoError(t, err)
	require.Equal(t, link.GetName(), current.GetName())
	desired, err := newLink(mapping)
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(kube.Get(ctx, client.ObjectKey{Name: canonicalName}, desired)))
}
