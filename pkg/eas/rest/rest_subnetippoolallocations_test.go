/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package rest

import (
	"context"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"
	"testing"

	easv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/eas/storage"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
)

func TestSubnetIPPoolAllocationsREST(t *testing.T) {
	r := NewSubnetIPPoolAllocationsREST(storage.NewSubnetIPPoolAllocationsStorage(&nsx.Client{}, newTestFakeK8sClient().Build()))
	require.True(t, r.NamespaceScoped())
	require.IsType(t, &easv1alpha1.SubnetIPPoolAllocations{}, r.New())
	ctx := request.WithNamespace(context.Background(), "missing-ns")
	_, err := r.Get(ctx, "missing-subnet", &metav1.GetOptions{})
	require.Error(t, err)
	result := &easv1alpha1.SubnetIPPoolAllocations{ObjectMeta: metav1.ObjectMeta{Name: "my-subnet", Namespace: "ns"}, IPAddressAllocations: []easv1alpha1.IPAddressAllocationEntry{{Name: "a"}}}
	table, err := r.ConvertToTable(ctx, result, nil)
	require.NoError(t, err)
	require.Len(t, table.Rows, 1)
	require.Equal(t, "my-subnet", table.Rows[0].Cells[0])
	require.Equal(t, 1, table.Rows[0].Cells[1])
	_, err = r.ConvertToTable(ctx, &easv1alpha1.SubnetIPPool{}, nil)
	require.Error(t, err)
	r.Destroy()
}
