/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package rest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apiserver/pkg/endpoints/request"

	easv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/eas/storage"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
)

func newSubnetIPPoolsREST() *subnetIPPoolsStorage {
	return NewSubnetIPPoolsStorage(
		storage.NewSubnetIPPoolsStorage(&nsx.Client{}, newTestFakeK8sClient().Build()),
	)
}

func TestSubnetIPPoolsStorage_Metadata(t *testing.T) {
	r := newSubnetIPPoolsREST()
	assert.IsType(t, &easv1alpha1.SubnetIPPool{}, r.New())
	assert.True(t, r.NamespaceScoped())
	assert.Equal(t, "subnetippool", r.GetSingularName())
	r.Destroy()
}

func TestSubnetIPPoolsStorage_Get_NoSubnetCR(t *testing.T) {
	// No Subnet CR pre-loaded in the fake k8s client → "subnet CR not found".
	r := newSubnetIPPoolsREST()
	ctx := request.WithNamespace(context.Background(), "ns1")
	_, err := r.Get(ctx, "sub1:pool", &metav1.GetOptions{})
	require.Error(t, err)
	assert.True(t, k8serrors.IsNotFound(err))
}

func TestSubnetIPPoolsStorage_ConvertToTable_Success(t *testing.T) {
	r := newSubnetIPPoolsREST()
	obj := &easv1alpha1.SubnetIPPool{
		ObjectMeta:    metav1.ObjectMeta{Name: "sub1", Namespace: "ns1"},
		IPAddressType: "IPv4",
		PoolUsage:     &easv1alpha1.IPPoolUsage{AvailableIPsCount: "200"},
	}
	table, err := r.ConvertToTable(context.Background(), obj, nil)
	require.NoError(t, err)
	require.Len(t, table.Rows, 1)
	assert.Equal(t, "sub1", table.Rows[0].Cells[0])
	assert.Equal(t, subnetIPPoolsColumns, table.ColumnDefinitions)

	listObj := &easv1alpha1.SubnetIPPoolList{
		Items: []easv1alpha1.SubnetIPPool{*obj},
	}
	tableList, err := r.ConvertToTable(context.Background(), listObj, nil)
	require.NoError(t, err)
	require.Len(t, tableList.Rows, 1)
	assert.Equal(t, "sub1", tableList.Rows[0].Cells[0])
}

func TestSubnetIPPoolsStorage_ConvertToTable_Error(t *testing.T) {
	r := newSubnetIPPoolsREST()
	_, err := r.ConvertToTable(context.Background(), &easv1alpha1.VPCIPAddressUsage{}, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported type")
}

func TestSubnetIPPoolsStorage_Destroy(t *testing.T) {
	(&subnetIPPoolsStorage{}).Destroy()
}

func TestSubnetIPPoolsStorage_ListSelector(t *testing.T) {
	r := newSubnetIPPoolsREST()
	ctx := request.WithNamespace(context.Background(), "ns1")
	for _, opts := range []*metainternalversion.ListOptions{
		nil,
		{},
		{FieldSelector: fields.Everything()},
		{FieldSelector: fields.OneTermEqualSelector("subnetName", "")},
	} {
		_, err := r.List(ctx, opts)
		require.True(t, k8serrors.IsBadRequest(err), "%v", err)
		require.EqualError(t, err, "subnetName field selector is required")
	}

	for _, selector := range []string{"name=sub1", "subnetName!=sub1", "subnetName=sub1,name=pool"} {
		t.Run(selector, func(t *testing.T) {
			parsed, err := fields.ParseSelector(selector)
			require.NoError(t, err)
			_, err = r.List(ctx, &metainternalversion.ListOptions{FieldSelector: parsed})
			require.True(t, k8serrors.IsBadRequest(err), "%v", err)
		})
	}

	// A valid selector reaches storage, which reports that the selected Subnet is absent.
	_, err := r.List(ctx, &metainternalversion.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("subnetName", "sub1"),
	})
	require.True(t, k8serrors.IsNotFound(err), "%v", err)
	var statusErr *k8serrors.StatusError
	require.ErrorAs(t, err, &statusErr)
	require.NotNil(t, statusErr.ErrStatus.Details)
	require.Equal(t, "sub1", statusErr.ErrStatus.Details.Name)
}
