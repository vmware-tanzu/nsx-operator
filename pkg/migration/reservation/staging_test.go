// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package reservation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

func TestStagingObserverScopesWorkloadsAndRejectsDuplicateOwners(t *testing.T) {
	ctx := context.Background()
	inBatch := &vpc.SubnetIPReservation{ObjectMeta: metav1.ObjectMeta{
		Namespace: StagingNamespace, Name: "workload", UID: "staged-workload-uid",
		Annotations: map[string]string{StagingSourceAnnotation: `{"kind":"NetworkInterface","namespace":"tenant","name":"interface","uid":"source-uid"}`},
	}}
	otherSource := &vpc.SubnetIPReservation{ObjectMeta: metav1.ObjectMeta{
		Namespace: StagingNamespace, Name: "other-workload", UID: "staged-other-uid",
		Annotations: map[string]string{StagingSourceAnnotation: `{"kind":"NetworkInterface","namespace":"other-tenant","name":"interface","uid":"other-source-uid"}`},
		Finalizers:  []string{"test-protection"},
	}}
	outsideStaging := inBatch.DeepCopy()
	outsideStaging.Namespace = "tenant"
	outsideStaging.UID = "outside-staging-uid"
	kube := reservationClient(t, inBatch, otherSource, outsideStaging).Build()
	observer := StagingObserver{Reader: kube}
	refs, err := observer.Observe(ctx, []string{"tenant"})
	require.NoError(t, err)
	require.Equal(t, map[types.UID]StagedReservation{
		"source-uid": {Resource: client.ObjectKeyFromObject(inBatch), UID: inBatch.UID},
	}, refs.Workloads)
	require.Empty(t, refs.VIPs)

	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(otherSource), otherSource))
	otherSource.Annotations = inBatch.Annotations
	require.NoError(t, kube.Update(ctx, otherSource))
	refs, err = observer.Observe(ctx, []string{"tenant"})
	require.ErrorContains(t, err, "both identify source UID source-uid")
	require.Empty(t, refs)

	require.NoError(t, kube.Delete(ctx, otherSource))
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(otherSource), otherSource))
	require.False(t, otherSource.DeletionTimestamp.IsZero())
	refs, err = observer.Observe(ctx, []string{"tenant"})
	require.NoError(t, err)
	require.Equal(t, map[types.UID]StagedReservation{
		"source-uid": {Resource: client.ObjectKeyFromObject(inBatch), UID: inBatch.UID},
	}, refs.Workloads)
}

func TestStagingObserverWaitsForSizeBasedVIP(t *testing.T) {
	ctx := context.Background()
	allocation := &vpc.IPAddressAllocation{
		ObjectMeta: metav1.ObjectMeta{Namespace: StagingNamespace, Name: "pending", UID: "allocation-uid",
			Annotations: map[string]string{StagingSourceAnnotation: `{"kind":"Service","namespace":"tenant","name":"lb","uid":"service-uid"}`}},
		Spec: vpc.IPAddressAllocationSpec{AllocationSize: 1, UsedFor: vpc.UsedForLBFrontend},
	}
	kube := reservationClient(t, allocation).Build()
	observer := StagingObserver{Reader: kube}
	refs, err := observer.Observe(ctx, []string{"tenant"})
	require.NoError(t, err)
	require.Empty(t, refs.VIPs)
	allocation.Status.AllocationIPs = "192.0.2.20/32"
	allocation.Status.Conditions = []vpc.Condition{{Type: vpc.Ready, Status: "True"}}
	require.NoError(t, kube.Update(ctx, allocation))
	refs, err = observer.Observe(ctx, []string{"tenant"})
	require.NoError(t, err)
	key := SourceVIP{Service: types.NamespacedName{Namespace: "tenant", Name: "lb"}, UID: "service-uid", IP: "192.0.2.20"}
	require.Contains(t, refs.VIPs, key)

	allocation.Finalizers = []string{"test-protection"}
	require.NoError(t, kube.Update(ctx, allocation))
	require.NoError(t, kube.Delete(ctx, allocation))
	require.NoError(t, kube.Get(ctx, client.ObjectKeyFromObject(allocation), allocation))
	require.False(t, allocation.DeletionTimestamp.IsZero())
	refs, err = observer.Observe(ctx, []string{"tenant"})
	require.NoError(t, err)
	require.Empty(t, refs.VIPs)

	replacement := &vpc.IPAddressAllocation{ObjectMeta: metav1.ObjectMeta{
		Namespace: StagingNamespace, Name: "replacement", UID: "replacement-uid", Annotations: allocation.Annotations,
	}, Spec: allocation.Spec}
	replacement.Spec.AllocationIPs = key.IP
	require.NoError(t, kube.Create(ctx, replacement))
	refs, err = observer.Observe(ctx, []string{"tenant"})
	require.NoError(t, err)
	require.Equal(t, replacement.UID, refs.VIPs[key].UID)
}
