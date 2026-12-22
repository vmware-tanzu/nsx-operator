/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package rest

import (
	"context"
	"fmt"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/endpoints/request"

	easv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/eas/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/eas/storage"
)

var subnetIPPoolsColumns = []metav1.TableColumnDefinition{
	{Name: "Name", Type: "string", Format: "name", Description: "Name of the resource"},
	{Name: "RESULTS", Type: "string", Description: "IP pool results"},
}

func subnetIPPoolsSummary(pools *easv1alpha1.SubnetIPPool) string {
	id := pools.Name
	if id == "" && pools.PoolUsage == nil && pools.IPAddressType == "" {
		return "<none>"
	}
	availableIPs := "-"
	if usage := pools.PoolUsage; usage != nil && usage.AvailableIPsCount != "" {
		availableIPs = usage.AvailableIPsCount
	}
	return truncateCol(fmt.Sprintf("%s(type:%s,availableIPs:%s)", id, pools.IPAddressType, availableIPs))
}

func NewSubnetIPPoolsStorage(store *storage.SubnetIPPoolsStorage) *subnetIPPoolsStorage {
	return &subnetIPPoolsStorage{store: store}
}

// subnetIPPoolsStorage supports GET by pool name and LIST by Subnet CR name.
type subnetIPPoolsStorage struct {
	store *storage.SubnetIPPoolsStorage
}

func (r *subnetIPPoolsStorage) New() runtime.Object     { return &easv1alpha1.SubnetIPPool{} }
func (r *subnetIPPoolsStorage) Destroy()                {}
func (r *subnetIPPoolsStorage) NamespaceScoped() bool   { return true }
func (r *subnetIPPoolsStorage) GetSingularName() string { return "subnetippool" }

func (r *subnetIPPoolsStorage) Get(ctx context.Context, name string, _ *metav1.GetOptions) (runtime.Object, error) {
	ns, _ := request.NamespaceFrom(ctx)
	return r.store.Get(ctx, ns, name)
}

func (r *subnetIPPoolsStorage) NewList() runtime.Object { return &easv1alpha1.SubnetIPPoolList{} }
func (r *subnetIPPoolsStorage) List(ctx context.Context, opts *metainternalversion.ListOptions) (runtime.Object, error) {
	var subnetName string
	if opts != nil && opts.FieldSelector != nil && !opts.FieldSelector.Empty() {
		reqs := opts.FieldSelector.Requirements()
		if len(reqs) != 1 || reqs[0].Field != "subnetName" || (string(reqs[0].Operator) != "=" && string(reqs[0].Operator) != "==") {
			return nil, k8serrors.NewBadRequest("exact subnetName field selector is required")
		}
		subnetName = reqs[0].Value
	}
	// Pools are exposed only as a collection scoped to a specific Subnet.
	if subnetName == "" {
		err := k8serrors.NewNotFound(easv1alpha1.GroupVersion.WithResource("subnetippools").GroupResource(), "")
		err.ErrStatus.Message = "subnetName field selector is required"
		return nil, err
	}
	ns, _ := request.NamespaceFrom(ctx)
	return r.store.List(ctx, ns, subnetName)
}

func (r *subnetIPPoolsStorage) ConvertToTable(_ context.Context, object runtime.Object, _ runtime.Object) (*metav1.Table, error) {
	table := &metav1.Table{ColumnDefinitions: subnetIPPoolsColumns}

	if list, ok := object.(*easv1alpha1.SubnetIPPoolList); ok {
		for _, item := range list.Items {
			// Create a local copy of item to avoid pointer issues
			itemCopy := item
			table.Rows = append(table.Rows, tableRow(itemCopy.Name, itemCopy.Namespace, subnetIPPoolsSummary(&itemCopy)))
		}
		return table, nil
	}

	obj, ok := object.(*easv1alpha1.SubnetIPPool)
	if !ok {
		return nil, fmt.Errorf("unsupported type %T for SubnetIPPools table", object)
	}
	table.Rows = []metav1.TableRow{tableRow(obj.Name, obj.Namespace, subnetIPPoolsSummary(obj))}
	return table, nil
}
