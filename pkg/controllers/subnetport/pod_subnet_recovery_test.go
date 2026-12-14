package subnetport

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs"
	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	sscontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/subnetset"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnet"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetbinding"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

func TestPodRecoveryRejectsDeletingSubnetSet(t *testing.T) {
	for _, parent := range []string{"named", "default"} {
		t.Run(parent, func(t *testing.T) {
			ctx := context.Background()
			f := newHostDiscoveryFixture(t)
			ss := &v1alpha1.SubnetSet{}
			key := client.ObjectKey{Namespace: f.sp.Namespace, Name: f.sp.Spec.SubnetSet}
			require.NoError(t, f.api.Get(ctx, key, ss))
			if parent == "default" {
				f.sp.Spec.SubnetSet = ""
				require.NoError(t, f.api.Update(ctx, f.sp))
				ss.Labels[servicecommon.LabelDefaultNetwork] = servicecommon.DefaultVMNetwork
			}
			ss.Finalizers = []string{"example.org/hold"}
			require.NoError(t, f.api.Update(ctx, ss))
			require.NoError(t, f.api.Delete(ctx, ss))
			_, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.sp)})
			require.ErrorContains(t, err, "parent resource is terminating")
			require.Zero(t, f.ports.patches)
		})
	}
}

type recoverySubnetsClient struct {
	vpcs.SubnetsClient
	deleted []string
}

func (c *recoverySubnetsClient) Delete(_, _, _, id string) error {
	c.deleted = append(c.deleted, id)
	return nil
}

func newPodRecoveryGC(t *testing.T, f *hostDiscoveryFixture) (*sscontroller.SubnetSetReconciler, *recoverySubnetsClient, *model.VpcSubnet) {
	t.Helper()
	require.False(t, f.r.SubnetPortService.NSXConfig.NetworkMigrationEnabled())
	sub := f.r.SubnetService.(podRestoreSubnetService).subnet
	sub.Tags = []model.Tag{{Scope: ptr.To(servicecommon.TagScopeSubnetSetCRUID), Tag: ptr.To("subnetset-uid")}}
	backend := &recoverySubnetsClient{}
	store := &subnet.SubnetStore{ResourceStore: servicecommon.ResourceStore{Indexer: cache.NewIndexer(
		func(obj interface{}) (string, error) { return *obj.(*model.VpcSubnet).Id, nil },
		cache.Indexers{servicecommon.TagScopeSubnetSetCRUID: func(obj interface{}) ([]string, error) {
			return []string{nsxutil.FindTag(obj.(*model.VpcSubnet).Tags, servicecommon.TagScopeSubnetSetCRUID)}, nil
		}})}}
	require.NoError(t, store.Apply(sub))
	unused := *sub
	unused.Id, unused.Path = ptr.To("unused"), ptr.To("/orgs/default/projects/default/vpcs/vpc/subnets/unused")
	unused.IpAddresses = []string{"10.0.1.0/24"}
	require.NoError(t, store.Apply(&unused))
	svc := &subnet.SubnetService{Service: servicecommon.Service{Client: f.api, NSXConfig: f.r.SubnetPortService.NSXConfig,
		NSXClient: &nsx.Client{SubnetsClient: backend}}, SubnetStore: store}
	f.r.SubnetService = svc
	gc := &sscontroller.SubnetSetReconciler{Client: f.api, Scheme: f.r.Scheme, SubnetService: svc,
		SubnetPortService: f.r.SubnetPortService, BindingService: &subnetbinding.BindingService{}, Recorder: fakeRecorder{}}
	gc.StatusUpdater = common.NewStatusUpdater(f.api, svc.NSXConfig, gc.Recorder, sscontroller.MetricResTypeSubnetSet, "Subnet", "SubnetSet")
	f.patches.ApplyFunc((*subnetbinding.BindingService).DeleteSubnetConnectionBindingMapsByParentSubnet, func(*subnetbinding.BindingService, *model.VpcSubnet) error { return nil })
	f.patches.ApplyFunc((*subnet.SubnetService).UpdateSubnetSetStatus, func(*subnet.SubnetService, *v1alpha1.SubnetSet) error { return nil })
	f.patches.ApplyFunc((*subnet.SubnetService).GetAllGatewayPrefixesOfSubnet, func(*subnet.SubnetService, *model.VpcSubnet) ([]servicecommon.GatewayPrefixInfo, error) {
		return []servicecommon.GatewayPrefixInfo{{Gateway: "10.0.0.1", Prefix: 24}}, nil
	})
	return gc, backend, sub
}

func TestPodRecoveryKeepsOriginalSubnetDuringGC(t *testing.T) {
	ctx := context.Background()
	f := newHostDiscoveryFixture(t)
	gc, backend, sub := newPodRecoveryGC(t, f)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.sp)}
	f.inventory.err = errors.New("host lookup failed")
	_, err := f.r.Reconcile(ctx, req)
	require.ErrorContains(t, err, "host lookup failed")
	require.True(t, f.r.SubnetPortService.IsEmptySubnet(*sub.Path))
	require.NoError(t, gc.CollectGarbage(ctx))
	require.Equal(t, []string{"unused"}, backend.deleted)
	f.inventory.err = nil
	for range 2 {
		_, err = f.r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.Equal(t, *sub.Path, *f.port(t).ParentPath)
	require.Equal(t, "10.0.0.10", *f.port(t).AddressBindings[0].IpAddress)
}

func TestPodRecoveryGCChecksSavedAddressesAndLiveOwner(t *testing.T) {
	for _, scenario := range []string{"terminal", "replaced", "deleted CR", "other set", "Pod addresses"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f := newHostDiscoveryFixture(t)
			gc, backend, sub := newPodRecoveryGC(t, f)
			expected := []string{"unused", *sub.Id}
			switch scenario {
			case "terminal":
				f.pod.Status.Phase = v1.PodSucceeded
				require.NoError(t, f.api.Status().Update(ctx, f.pod))
			case "replaced":
				f.sp.OwnerReferences[0].UID = "previous-uid"
				require.NoError(t, f.api.Update(ctx, f.sp))
			case "deleted CR":
				require.NoError(t, f.api.Delete(ctx, f.sp))
			case "other set":
				f.sp.Spec.SubnetSet = "other"
				require.NoError(t, f.api.Update(ctx, f.sp))
			case "Pod addresses":
				f.sp.Status = v1alpha1.SubnetPortStatus{}
				require.NoError(t, f.api.Status().Update(ctx, f.sp))
				f.pod.Annotations[servicecommon.AnnotationPodMAC] = "02:50:56:00:00:01"
				require.NoError(t, f.api.Update(ctx, f.pod))
				f.pod.Status.PodIP = "10.0.0.10"
				require.NoError(t, f.api.Status().Update(ctx, f.pod))
				expected = []string{"unused"}
			}
			require.NoError(t, gc.CollectGarbage(ctx))
			require.ElementsMatch(t, expected, backend.deleted)
		})
	}
}
