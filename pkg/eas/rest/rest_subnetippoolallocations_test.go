/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package rest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/endpoints/request"

	easv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/eas/storage"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
)

func TestSubnetIPPoolAllocationsREST(t *testing.T) {
	r := NewSubnetIPPoolAllocationsREST(storage.NewSubnetIPPoolAllocationsStorage(&nsx.Client{}, newTestFakeK8sClient().Build()))
	require.True(t, r.NamespaceScoped())
	require.Empty(t, r.GetSingularName())
	require.IsType(t, &easv1alpha1.SubnetIPPoolAllocations{}, r.New())
	ctx := request.WithNamespace(context.Background(), "missing-ns")
	_, err := r.Get(ctx, "missing-subnet", &metav1.GetOptions{})
	require.Error(t, err)
	result := &easv1alpha1.SubnetIPPoolAllocations{ObjectMeta: metav1.ObjectMeta{Name: "my-subnet", Namespace: "ns"}, IPAddressAllocations: []easv1alpha1.IPAddressAllocationEntry{{AllocationIP: "192.0.2.1"}, {AllocationIP: "192.0.2.2"}}}
	table, err := r.ConvertToTable(ctx, result, nil)
	require.NoError(t, err)
	require.Equal(t, []metav1.TableColumnDefinition{{Name: "Allocation IP", Type: "string"}}, table.ColumnDefinitions)
	require.Len(t, table.Rows, 2)
	require.Equal(t, []interface{}{"192.0.2.1"}, table.Rows[0].Cells)
	require.Equal(t, []interface{}{"192.0.2.2"}, table.Rows[1].Cells)
	result.IPAddressAllocations = nil
	table, err = r.ConvertToTable(ctx, result, nil)
	require.NoError(t, err)
	require.Empty(t, table.Rows)
	_, err = r.ConvertToTable(ctx, &easv1alpha1.SubnetIPPool{}, nil)
	require.Error(t, err)
	r.Destroy()
}
