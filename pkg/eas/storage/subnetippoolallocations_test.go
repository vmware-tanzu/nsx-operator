package storage

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/subnets"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/subnets/ip_pools"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	vpcv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
)

type allocationPoolClient struct {
	subnets.IpPoolsClient
	err error
}

func (c *allocationPoolClient) Get(_, _, _, _, id string) (model.IpAddressPool, error) {
	return model.IpAddressPool{Id: ptr.To(id)}, c.err
}

type allocationListClient struct {
	ip_pools.IpAllocationsClient
	list func(string, *string) (model.IpAddressAllocationListResult, error)
}

func (c *allocationListClient) List(_, _, _, _, pool string, cursor *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.IpAddressAllocationListResult, error) {
	return c.list(pool, cursor)
}
func TestSubnetPoolAllocationsPagination(t *testing.T) {
	cr := &vpcv1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "sub", Namespace: "ns", UID: "uid"}, Spec: vpcv1alpha1.SubnetSpec{VPCName: "project:vpc"}}
	backend := &nsx.Client{SubnetsClient: &fakeSubnetsClient{results: model.VpcSubnetListResult{Results: []model.VpcSubnet{{Id: ptr.To("subnet-id"), Tags: subnetOwnershipTags("sub", "uid", "ns")}}}}, IPPoolClient: &allocationPoolClient{}}
	backend.IPAllocationClient = &allocationListClient{list: func(pool string, cursor *string) (model.IpAddressAllocationListResult, error) {
		require.Equal(t, "pool-v4", pool)
		if cursor == nil {
			return model.IpAddressAllocationListResult{Results: []model.IpAddressAllocation{{Id: ptr.To("a"), AllocationIp: ptr.To("192.0.2.1")}}, Cursor: ptr.To("next")}, nil
		}
		require.Equal(t, "next", *cursor)
		return model.IpAddressAllocationListResult{Results: []model.IpAddressAllocation{{Id: ptr.To("b"), AllocationIp: ptr.To("192.0.2.2")}}}, nil
	}}
	store := NewSubnetIPPoolAllocationsStorage(backend, newFakeK8sClient(cr))
	out, err := store.Get(context.Background(), "ns", "sub:pool-v4")
	require.NoError(t, err)
	require.Equal(t, "sub:pool-v4", out.Name)
	require.Len(t, out.IPAddressAllocations, 2)
	require.Equal(t, "192.0.2.1", out.IPAddressAllocations[0].AllocationIP)
	require.Equal(t, "192.0.2.2", out.IPAddressAllocations[1].AllocationIP)
	backend.IPAllocationClient = &allocationListClient{list: func(string, *string) (model.IpAddressAllocationListResult, error) {
		return model.IpAddressAllocationListResult{Cursor: ptr.To("same")}, nil
	}}
	_, err = store.Get(context.Background(), "ns", "sub:pool-v4")
	require.ErrorContains(t, err, "repeated allocation")
	backend.IPAllocationClient = &allocationListClient{list: func(string, *string) (model.IpAddressAllocationListResult, error) {
		return model.IpAddressAllocationListResult{}, errors.New("allocation list failed")
	}}
	_, err = store.Get(context.Background(), "ns", "sub:pool-v4")
	require.ErrorContains(t, err, "allocation list failed")
	_, err = store.Get(context.Background(), "ns", "missing:pool-v4")
	require.ErrorContains(t, err, "missing")
	backend.IPPoolClient = &allocationPoolClient{err: errors.New("pool failed")}
	_, err = store.Get(context.Background(), "ns", "sub:pool-v4")
	require.ErrorContains(t, err, "pool failed")
	_, err = store.Get(context.Background(), "ns", "sub")
	require.Error(t, err)
}
