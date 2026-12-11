/* Copyright © 2026 Broadcom. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package subnetport

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/subnets"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

type externalBindingGCPortClient struct {
	subnets.PortsClient
	port  model.VpcSubnetPort
	onGet func()
	patch func(model.VpcSubnetPort) error
}

func (c *externalBindingGCPortClient) Get(_, _, _, _, _ string) (model.VpcSubnetPort, error) {
	c.onGet()
	return c.port, nil
}

func (c *externalBindingGCPortClient) Patch(_, _, _, _, _ string, port model.VpcSubnetPort) error {
	return c.patch(port)
}

type externalBindingGCAllocationService struct {
	servicecommon.IPAddressAllocationServiceProvider
	allocations []*model.VpcIpAddressAllocation
	desired     *model.VpcIpAddressAllocation
	delete      func()
}

func (s *externalBindingGCAllocationService) GetIPAddressAllocationByOwner(owner metav1.Object) (*model.VpcIpAddressAllocation, error) {
	if owner.GetUID() == "replacement-uid" {
		return s.desired, nil
	}
	return nil, nil
}

func (s *externalBindingGCAllocationService) ListIPAddressAllocationWithAddressBinding() []*model.VpcIpAddressAllocation {
	return s.allocations
}

func (s *externalBindingGCAllocationService) DeleteIPAddressAllocationByNSXResource(*model.VpcIpAddressAllocation) error {
	s.delete()
	return nil
}

func TestSubnetPortGCExternalAddressBinding(t *testing.T) {
	patchErr := errors.New("NSX patch failed")
	const vpcPath = "/orgs/default/projects/project/vpcs/vpc"
	const oldPath = vpcPath + "/ip-address-allocations/ip"
	const newPath = vpcPath + "/ip-address-allocations/replacement"
	for _, tc := range []struct {
		name               string
		interfaceName      *string
		separateAllocation bool
		patchErr           error
		bindingRemains     bool
		explicitAllocation bool
		desiredPath        string
		restoreMode        bool
		missingAllocation  bool
		multiplePorts      bool
		wantCalls          []string
	}{
		{name: "detach before deleting managed allocation", wantCalls: []string{"patch", "get", "delete"}},
		{name: "detach for independent allocation", separateAllocation: true, wantCalls: []string{"patch", "get"}},
		{name: "preserve matching AddressBinding", interfaceName: ptr.To("eth0")},
		{name: "preserve default AddressBinding", interfaceName: ptr.To("")},
		{name: "preserve binding when the default matches multiple ports", restoreMode: true, interfaceName: ptr.To(""), explicitAllocation: true, separateAllocation: true, multiplePorts: true, desiredPath: newPath},
		{name: "ignore AddressBinding for a different interface", interfaceName: ptr.To("eth1"), wantCalls: []string{"patch", "get", "delete"}},
		{name: "skip allocation deletion after failed patch", patchErr: patchErr, wantCalls: []string{"patch"}},
		{name: "skip allocation deletion when the binding remains", bindingRemains: true, wantCalls: []string{"patch", "get"}},
		{name: "detach when the replacement already exists", restoreMode: true, interfaceName: ptr.To("eth0"), explicitAllocation: true, separateAllocation: true, desiredPath: newPath, wantCalls: []string{"patch", "get"}},
		{name: "preserve a matching allocation path", restoreMode: true, interfaceName: ptr.To("eth0"), explicitAllocation: true, separateAllocation: true, desiredPath: oldPath},
		{name: "detach when the replacement has no NSX allocation yet", restoreMode: true, interfaceName: ptr.To("eth0"), explicitAllocation: true, separateAllocation: true, wantCalls: []string{"patch", "get"}},
		{name: "preserve a mismatched binding in normal mode", interfaceName: ptr.To("eth0"), explicitAllocation: true, separateAllocation: true, desiredPath: newPath},
		{name: "preserve binding when replacement is pending in normal mode", interfaceName: ptr.To("eth0"), explicitAllocation: true, separateAllocation: true},
		{name: "preserve binding when the target allocation CR is missing", restoreMode: true, interfaceName: ptr.To("eth0"), explicitAllocation: true, separateAllocation: true, missingAllocation: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			sp := &v1alpha1.SubnetPort{ObjectMeta: metav1.ObjectMeta{
				Name: "sp", Namespace: "ns", UID: "sp-uid",
				Annotations: map[string]string{servicecommon.AnnotationAttachmentRef: "virtualmachine/vm/eth0"},
			}}
			addressBindingLists := 0
			k8s := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sp).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*v1alpha1.AddressBindingList); ok {
							addressBindingLists++
						}
						return c.List(ctx, list, opts...)
					},
				}).
				WithIndex(&v1alpha1.SubnetPort{}, util.SubnetPortNamespaceVMIndexKey, func(client.Object) []string { return []string{"ns/vm"} }).
				WithIndex(&v1alpha1.AddressBinding{}, util.AddressBindingNamespaceVMIndexKey, addressBindingNamespaceVMIndexFunc)
			if tc.multiplePorts {
				k8s.WithObjects(&v1alpha1.SubnetPort{ObjectMeta: metav1.ObjectMeta{
					Name: "other-port", Namespace: "ns", UID: "other-port-uid",
					Annotations: map[string]string{servicecommon.AnnotationAttachmentRef: "virtualmachine/vm/eth1"},
				}})
			}
			if tc.interfaceName != nil {
				ab := &v1alpha1.AddressBinding{ObjectMeta: metav1.ObjectMeta{Name: "ab", Namespace: "ns", UID: "ab-uid"}}
				if *tc.interfaceName == "eth1" {
					ab.UID = "other-ab-uid"
				}
				ab.Spec.VMName, ab.Spec.InterfaceName = "vm", *tc.interfaceName
				if tc.explicitAllocation {
					ab.Spec.IPAddressAllocationName = "replacement"
					if !tc.missingAllocation {
						k8s.WithObjects(&v1alpha1.IPAddressAllocation{
							ObjectMeta: metav1.ObjectMeta{Name: "replacement", Namespace: "ns", UID: "replacement-uid"},
							Status:     v1alpha1.IPAddressAllocationStatus{AllocationIPs: "192.0.2.1"},
						})
					}
				}
				k8s.WithObjects(ab)
			}

			indexer := cache.NewIndexer(func(obj interface{}) (string, error) {
				return *obj.(*model.VpcSubnetPort).Id, nil
			}, cache.Indexers{
				servicecommon.TagScopeSubnetPortCRUID: func(obj interface{}) ([]string, error) {
					return []string{nsxutil.FindTag(obj.(*model.VpcSubnetPort).Tags, servicecommon.TagScopeSubnetPortCRUID)}, nil
				},
				servicecommon.TagScopePodUID: func(interface{}) ([]string, error) { return nil, nil },
			})
			store := &subnetport.SubnetPortStore{ResourceStore: servicecommon.ResourceStore{Indexer: indexer}}
			allocation := &model.VpcIpAddressAllocation{Path: ptr.To(oldPath), Tags: []model.Tag{
				{Scope: ptr.To(servicecommon.TagScopeAddressBindingCRUID), Tag: ptr.To("ab-uid")},
				{Scope: ptr.To(servicecommon.TagScopeSubnetPortCRUID), Tag: ptr.To(string(sp.UID))},
			}}
			port := model.VpcSubnetPort{
				Id: ptr.To("port"), Path: ptr.To(vpcPath + "/subnets/subnet/ports/port"), Revision: ptr.To(int64(2)),
				ExternalAddressBinding: &model.ExternalAddressBinding{AllocatedExternalIpPath: allocation.Path},
				Attachment:             &model.PortAttachment{Id: ptr.To("attachment")},
				Tags:                   []model.Tag{{Scope: ptr.To(servicecommon.TagScopeSubnetPortCRUID), Tag: ptr.To(string(sp.UID))}},
			}
			require.NoError(t, store.Apply(&port))
			var calls []string
			portClient := &externalBindingGCPortClient{port: port, onGet: func() { calls = append(calls, "get") }}
			portClient.patch = func(request model.VpcSubnetPort) error {
				calls = append(calls, "patch")
				expected := port
				expected.ExternalAddressBinding = nil
				require.Equal(t, expected, request)
				if tc.patchErr == nil && !tc.bindingRemains {
					portClient.port = request
				}
				return tc.patchErr
			}
			allocationService := &externalBindingGCAllocationService{delete: func() { calls = append(calls, "delete") }}
			if tc.desiredPath != "" {
				allocationService.desired = &model.VpcIpAddressAllocation{Path: ptr.To(tc.desiredPath)}
			}
			if !tc.separateAllocation {
				allocationService.allocations = []*model.VpcIpAddressAllocation{allocation}
			}
			k8sClient := k8s.Build()
			r := &SubnetPortReconciler{
				Client: k8sClient, IpAddressAllocationService: allocationService,
				SubnetPortService: &subnetport.SubnetPortService{
					Service: servicecommon.Service{NSXClient: &nsx.Client{PortClient: portClient}, Client: k8sClient}, SubnetPortStore: store,
				},
			}
			if tc.restoreMode {
				r.EnableRestoreMode()
			}
			err := r.CollectGarbage(context.Background())
			require.Equal(t, 1, addressBindingLists)
			switch {
			case tc.patchErr != nil:
				require.ErrorIs(t, err, tc.patchErr)
			case tc.bindingRemains:
				require.ErrorContains(t, err, "still has an external address binding")
			default:
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantCalls, calls)
			if len(calls) != 0 && err == nil {
				require.Nil(t, store.GetByKey("port").ExternalAddressBinding)
			} else {
				require.Equal(t, port.ExternalAddressBinding, store.GetByKey("port").ExternalAddressBinding)
			}
			if tc.separateAllocation {
				require.NoError(t, r.CollectGarbage(context.Background()))
				require.Equal(t, 2, addressBindingLists)
				require.Equal(t, tc.wantCalls, calls)
			}
		})
	}
}
