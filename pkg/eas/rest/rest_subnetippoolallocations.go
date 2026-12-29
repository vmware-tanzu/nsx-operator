/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package rest

import (
	"context"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"

	easv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/eas/storage"
)

type subnetIPPoolAllocationsREST struct {
	store *storage.SubnetIPPoolAllocationsStorage
}

func NewSubnetIPPoolAllocationsREST(store *storage.SubnetIPPoolAllocationsStorage) *subnetIPPoolAllocationsREST {
	return &subnetIPPoolAllocationsREST{store: store}
}
func (r *subnetIPPoolAllocationsREST) New() runtime.Object {
	return &easv1alpha1.SubnetIPPoolAllocations{}
}
func (r *subnetIPPoolAllocationsREST) Destroy()                {}
func (r *subnetIPPoolAllocationsREST) NamespaceScoped() bool   { return true }
func (r *subnetIPPoolAllocationsREST) GetSingularName() string { return "" }
func (r *subnetIPPoolAllocationsREST) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	namespace, _ := request.NamespaceFrom(ctx)
	return r.store.Get(ctx, namespace, name)
}

func (r *subnetIPPoolAllocationsREST) ConvertToTable(_ context.Context, object runtime.Object, _ runtime.Object) (*metav1.Table, error) {
	result, ok := object.(*easv1alpha1.SubnetIPPoolAllocations)
	if !ok {
		return nil, fmt.Errorf("unsupported type %T for SubnetIPPoolAllocations table", object)
	}
	table := &metav1.Table{
		ColumnDefinitions: []metav1.TableColumnDefinition{{Name: "Allocation IP", Type: "string"}},
		Rows:              make([]metav1.TableRow, 0, len(result.IPAddressAllocations)),
	}
	for _, allocation := range result.IPAddressAllocations {
		table.Rows = append(table.Rows, metav1.TableRow{Cells: []interface{}{allocation.AllocationIP}})
	}
	return table, nil
}
