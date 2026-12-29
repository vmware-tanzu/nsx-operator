package subnetport

import (
	"context"
	"fmt"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	nsxsubnets "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/subnets"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	podcontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/pod"
	"github.com/vmware-tanzu/nsx-operator/pkg/mock"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	serviceport "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

type podRestorePortsClient struct {
	nsxsubnets.PortsClient
	ports   map[string]model.VpcSubnetPort
	patches int
}

func (c *podRestorePortsClient) Patch(_, _, _, _, id string, port model.VpcSubnetPort) error {
	c.patches++
	c.ports[id] = port
	return nil
}

func (c *podRestorePortsClient) Get(_, _, _, _, id string) (model.VpcSubnetPort, error) {
	port, ok := c.ports[id]
	if !ok {
		return model.VpcSubnetPort{}, fmt.Errorf("port %s not found", id)
	}
	return port, nil
}

func (c *podRestorePortsClient) Delete(_, _, _, _, id string) error {
	delete(c.ports, id)
	return nil
}

type podRestoreSubnetService struct {
	servicecommon.SubnetServiceProvider
	subnet *model.VpcSubnet
}

func (s podRestoreSubnetService) GetSubnetsByIndex(_, _ string) []*model.VpcSubnet {
	return []*model.VpcSubnet{s.subnet}
}
func (s podRestoreSubnetService) GetSubnetByPath(_ string, _ bool) (*model.VpcSubnet, error) {
	return s.subnet, nil
}
func (s podRestoreSubnetService) GetAllGatewayPrefixesOfSubnet(*model.VpcSubnet) ([]servicecommon.GatewayPrefixInfo, error) {
	return []servicecommon.GatewayPrefixInfo{{Gateway: "10.0.0.1", Prefix: 24}}, nil
}

type podRestoreNodeService struct{}

func (podRestoreNodeService) GetNodeByName(string) []*model.HostTransportNode {
	return []*model.HostTransportNode{{UniqueId: servicecommon.String("host-uuid")}}
}

// Model informer lag for SubnetPort lists, while writes and the APIReader see
// the real objects. Restore must not rely on a new CR appearing in the cache.
type podRestoreCachedClient struct{ client.Client }

func (c podRestoreCachedClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*v1alpha1.SubnetPort); ok {
		return apierrors.NewNotFound(v1.Resource("subnetports"), key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c podRestoreCachedClient) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	if ports, ok := list.(*v1alpha1.SubnetPortList); ok {
		ports.Items = nil
		return nil
	}
	return c.Client.List(ctx, list, options...)
}

func newPodRestorePortStore() *serviceport.SubnetPortStore {
	indexers := cache.Indexers{}
	for _, scope := range []string{servicecommon.TagScopeSubnetPortCRUID, servicecommon.TagScopePodUID, servicecommon.TagScopeNamespace, servicecommon.TagScopeVMNamespace, servicecommon.TagScopeStatefulSetUID} {
		indexers[scope] = func(obj interface{}) ([]string, error) {
			var values []string
			for _, tag := range obj.(*model.VpcSubnetPort).Tags {
				if *tag.Scope == scope {
					values = append(values, *tag.Tag)
				}
			}
			return values, nil
		}
	}
	indexers[servicecommon.IndexKeySubnetPath] = func(obj interface{}) ([]string, error) {
		return []string{*obj.(*model.VpcSubnetPort).ParentPath}, nil
	}
	return &serviceport.SubnetPortStore{ResourceStore: servicecommon.ResourceStore{
		Indexer: cache.NewIndexer(func(obj interface{}) (string, error) {
			if key, ok := obj.(string); ok {
				return key, nil
			}
			return *obj.(*model.VpcSubnetPort).Id, nil
		}, indexers),
		BindingType: model.VpcSubnetPortBindingType(),
	}}
}

func TestPodV2RestoreThenNormalReconcileKeepsOnePort(t *testing.T) {
	for _, restoreVIF := range []bool{true, false} {
		for _, tc := range []struct {
			failStatus    bool
			ipAddressType v1alpha1.IPAddressType
		}{
			{false, v1alpha1.IPAddressTypeIPv4},
			{true, v1alpha1.IPAddressTypeIPv4},
			{false, ""},
			{true, ""},
		} {
			t.Run(fmt.Sprintf("nsx_supports_vif_restore=%v/status_failure=%v/ip_type=%s", restoreVIF, tc.failStatus, tc.ipAddressType), func(t *testing.T) {
				ctx := context.Background()
				scheme := runtime.NewScheme()
				require.NoError(t, v1.AddToScheme(scheme))
				require.NoError(t, v1alpha1.AddToScheme(scheme))
				pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
					Name: "workload", Namespace: "ns", UID: "12345678-1234-1234-1234-123456789abc",
					Annotations: map[string]string{servicecommon.AnnotationPodNodeType: servicecommon.PodNodeTypeVirtualNode, servicecommon.AnnotationPodMAC: "02:50:56:00:00:01", servicecommon.AnnotationAttachment: "original-attachment"},
				}, Spec: v1.PodSpec{NodeName: "esx1"}, Status: v1.PodStatus{Phase: v1.PodRunning, PodIP: "10.0.0.10", PodIPs: []v1.PodIP{{IP: "10.0.0.10"}}}}
				ss := &v1alpha1.SubnetSet{ObjectMeta: metav1.ObjectMeta{Name: "pod-default", Namespace: "ns", UID: "subnetset-uid", Labels: map[string]string{servicecommon.LabelDefaultNetwork: servicecommon.DefaultPodNetwork}}, Spec: v1alpha1.SubnetSetSpec{IPAddressType: tc.ipAddressType}}
				statusUnavailable := tc.failStatus
				api := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.SubnetPort{}, &v1.Pod{}).
					WithObjects(pod, ss, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", UID: "namespace-uid"}}).
					WithIndex(&v1alpha1.SubnetPort{}, util.SubnetPortNamespacePodIndexKey, subnetPortNamespacePodIndexFunc).
					WithIndex(&v1alpha1.Subnet{}, util.SubnetAssociatedResource, subnetAssociatedResourceIndexFunc).
					WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if sp, ok := obj.(*v1alpha1.SubnetPort); ok {
							sp.UID = "aaaaaaaa-1234-1234-1234-123456789abc"
						}
						return c.Create(ctx, obj, opts...)
					}, SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if subresource == "status" && statusUnavailable {
							return fmt.Errorf("status temporarily unavailable")
						}
						return c.SubResource(subresource).Update(ctx, obj, opts...)
					}}).Build()
				cached := util.NewRestoreClient(podRestoreCachedClient{api})
				cfg := &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{}, K8sConfig: &config.K8sConfig{PodV2: servicecommon.Bool(true)}, CoeConfig: &config.CoeConfig{Cluster: "test"}}
				backend := &podRestorePortsClient{ports: map[string]model.VpcSubnetPort{}}
				svc := &serviceport.SubnetPortService{Service: servicecommon.Service{Client: api, NSXConfig: cfg, NSXClient: &nsx.Client{PortClient: backend}}, SubnetPortStore: newPodRestorePortStore(), SegmentPortStore: newSegmentRestorePortStore()}
				p := &podcontroller.PodReconciler{Client: cached, APIReader: api, Scheme: scheme, SubnetPortService: svc, Recorder: fakeRecorder{}}
				p.StatusUpdater = common.NewStatusUpdater(cached, cfg, p.Recorder, "Pod", "SubnetPort", "Pod")
				patches := gomonkey.ApplyFunc((*nsx.Client).NSXCheckVersion, func(_ *nsx.Client, feature int) bool {
					return feature != nsx.RestoreVIF || restoreVIF
				})
				defer patches.Reset()
				patches.ApplyGlobalVar(&util.K8sClientRetry, wait.Backoff{Steps: 1})
				patches.ApplyFunc((*serviceport.SubnetPortService).CheckSubnetPortState, func(s *serviceport.SubnetPortService, obj interface{}, path string) (*model.SegmentPortState, error) {
					sp := obj.(*v1alpha1.SubnetPort)
					port, err := s.SubnetPortStore.GetVpcSubnetPortByUID(sp.UID)
					require.NoError(t, err)
					require.NotNil(t, port)
					return &model.SegmentPortState{Attachment: &model.SegmentPortAttachmentState{Id: port.Attachment.Id}, RealizedBindings: []model.AddressBindingEntry{{Binding: &model.PacketAddressClassifier{IpAddress: servicecommon.String("10.0.0.10"), MacAddress: servicecommon.String("02:50:56:00:00:01")}}}}, nil
				})
				// Missing NSX port and missing CR: Pod restore only creates the CR.
				require.NoError(t, p.RestoreReconcile())
				require.NoError(t, p.RestoreReconcile()) // retry while List cache is still stale
				crs := &v1alpha1.SubnetPortList{}
				require.NoError(t, api.List(ctx, crs))
				require.Len(t, crs.Items, 1)
				require.Equal(t, v1alpha1.IPAddressTypeIPv4, crs.Items[0].Spec.InterfaceIPType)
				require.Equal(t, v1alpha1.StaticIPAllocationTypeIPv4, crs.Items[0].Spec.StaticIPAllocationType)
				require.Empty(t, crs.Items[0].Status.NetworkInterfaceConfig.IPAddresses)
				require.Empty(t, backend.ports)
				nsxSubnet := &model.VpcSubnet{Id: servicecommon.String("subnet"), Path: servicecommon.String("/orgs/default/projects/default/vpcs/vpc/subnets/subnet"), RealizationId: servicecommon.String("switch-uuid"), IpAddressType: servicecommon.String("IPV4"), IpAddresses: []string{"10.0.0.0/24"}, AccessMode: servicecommon.String("PUBLIC"), AdvancedConfig: &model.SubnetAdvancedConfig{StaticIpAllocation: &model.StaticIpAllocation{Enabled: servicecommon.Bool(true)}}}
				vpcSvc := &mock.MockVPCServiceProvider{}
				vpcSvc.On("IsRADeactivatedByVPCPath", testifymock.Anything).Return(false, nil)
				r := &SubnetPortReconciler{Client: cached, APIReader: api, Scheme: scheme, SubnetPortService: svc, SubnetService: podRestoreSubnetService{subnet: nsxSubnet}, VPCService: vpcSvc, IpAddressAllocationService: &mock.MockIPAddressAllocationProvider{}, NodeServiceReader: podRestoreNodeService{}, Recorder: fakeRecorder{}}
				r.StatusUpdater = common.NewStatusUpdater(cached, cfg, r.Recorder, MetricResTypeSubnetPort, "SubnetPort", "SubnetPort")
				if tc.failStatus {
					require.ErrorContains(t, r.RestoreReconcile(), "restore status is not persisted")
					require.Len(t, backend.ports, 1)
					pending, err := r.getRestoreList()
					require.NoError(t, err)
					require.Len(t, pending, 1, "retry must include the CR even though its NSX port now exists")
					statusUnavailable = false
				}
				require.NoError(t, r.RestoreReconcile())
				require.Len(t, backend.ports, 1)
				key := client.ObjectKeyFromObject(&crs.Items[0])
				restored := &v1alpha1.SubnetPort{}
				require.NoError(t, api.Get(ctx, key, restored))
				require.True(t, common.IsObjectReady(restored.Status.Conditions))
				require.Equal(t, "02:50:56:00:00:01", restored.Status.NetworkInterfaceConfig.MACAddress)
				require.Equal(t, "10.0.0.10/24", restored.Status.NetworkInterfaceConfig.IPAddresses[0].IPAddress)
				attachment := restored.Status.Attachment.ID
				if restoreVIF {
					require.Equal(t, "original-attachment", attachment)
				} else {
					require.NotEqual(t, "original-attachment", attachment)
				}
				for _, port := range backend.ports {
					require.Equal(t, "10.0.0.10", *port.AddressBindings[0].IpAddress)
					require.Equal(t, "02:50:56:00:00:01", *port.AddressBindings[0].MacAddress)
					require.Equal(t, attachment, *port.Attachment.Id)
				}
				restoredPod := &v1.Pod{}
				require.NoError(t, api.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, restoredPod))
				reconfigCond := common.GetExistingPodConditionOfType("PodNetworkReconfigRequired", restoredPod.Status.Conditions)
				if restoreVIF {
					require.Nil(t, reconfigCond)
				} else {
					require.NotNil(t, reconfigCond)
					require.Equal(t, v1.ConditionTrue, reconfigCond.Status)
					require.Equal(t, "ReconfigureNic", reconfigCond.Reason)
				}
				require.NoError(t, r.RestoreReconcile()) // completed restore is idempotent
				require.NoError(t, api.Get(ctx, client.ObjectKeyFromObject(ss), ss))
				require.Equal(t, tc.ipAddressType, ss.Spec.IPAddressType, "restore must succeed without backfilling the SubnetSet")
				// Simulate fresh controllers after restart: same CR and same NSX store.
				if ss.Spec.IPAddressType == "" {
					// The SubnetSet controller can persist its IPv4 default in normal mode.
					ss.Spec.IPAddressType = v1alpha1.IPAddressTypeIPv4
					require.NoError(t, api.Update(ctx, ss))
				}
				normalPod := &podcontroller.PodReconciler{Client: api, APIReader: api, Scheme: scheme, SubnetPortService: svc, Recorder: fakeRecorder{}, StatusUpdater: p.StatusUpdater}
				_, err := normalPod.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}})
				require.NoError(t, err)
				r.restoreMode = false
				r.Client = api
				_, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, err)
				require.Len(t, backend.ports, 1)
				require.Equal(t, 1, backend.patches)
				require.NoError(t, api.Get(ctx, key, restored))
				require.Equal(t, attachment, restored.Status.Attachment.ID)
			})
		}
	}
}

func TestRestoreSubnetPortStatusFromPod(t *testing.T) {
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "pod", Namespace: "ns", Annotations: map[string]string{
			servicecommon.AnnotationAttachment: "pod-attachment", servicecommon.AnnotationPodMAC: "02:50:56:00:00:01",
		},
	}, Status: v1.PodStatus{PodIP: "10.0.0.10", PodIPs: []v1.PodIP{{IP: "10.0.0.10"}, {IP: "fd00::10"}}}}
	t.Run("new CR restores both IP families", func(t *testing.T) {
		sp := &v1alpha1.SubnetPort{}
		restored, err := restoreSubnetPortStatusFromPod(sp, pod)
		require.NoError(t, err)
		require.True(t, restored)
		require.Equal(t, "pod-attachment", sp.Status.Attachment.ID)
		require.Equal(t, "02:50:56:00:00:01", sp.Status.NetworkInterfaceConfig.MACAddress)
		require.Equal(t, []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.10"}, {IPAddress: "fd00::10"}}, sp.Status.NetworkInterfaceConfig.IPAddresses)
		require.Empty(t, sp.Status.Conditions, "copying Pod state must not mark the port ready")
	})
	t.Run("existing CR retains its persisted state", func(t *testing.T) {
		sp := &v1alpha1.SubnetPort{Status: v1alpha1.SubnetPortStatus{
			Attachment:             v1alpha1.PortAttachment{ID: "cr-attachment"},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{MACAddress: "02:50:56:00:00:02", IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.11/24", Gateway: "10.0.0.1"}}},
		}}
		before := sp.Status.DeepCopy()
		restored, err := restoreSubnetPortStatusFromPod(sp, pod)
		require.NoError(t, err)
		require.True(t, restored)
		require.Equal(t, *before, sp.Status)
	})
	t.Run("gateway-only CR obtains IPs from Pod", func(t *testing.T) {
		sp := &v1alpha1.SubnetPort{Status: v1alpha1.SubnetPortStatus{
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{{Gateway: "10.0.0.1"}}},
		}}
		restored, err := restoreSubnetPortStatusFromPod(sp, pod)
		require.NoError(t, err)
		require.True(t, restored)
		require.Equal(t, []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.10"}, {IPAddress: "fd00::10"}}, sp.Status.NetworkInterfaceConfig.IPAddresses)
	})
	t.Run("PodIP fallback", func(t *testing.T) {
		oldPod := pod.DeepCopy()
		oldPod.Status.PodIPs = nil
		sp := &v1alpha1.SubnetPort{}
		restored, err := restoreSubnetPortStatusFromPod(sp, oldPod)
		require.NoError(t, err)
		require.True(t, restored)
		require.Equal(t, []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.10"}}, sp.Status.NetworkInterfaceConfig.IPAddresses)
	})
	for _, allocationType := range []v1alpha1.StaticIPAllocationType{"", v1alpha1.StaticIPAllocationTypeNone, v1alpha1.StaticIPAllocationTypeIPv4} {
		for _, tc := range []struct {
			name        string
			podMAC      bool
			podIPs      []v1.PodIP
			crNetwork   v1alpha1.NetworkInterfaceConfig
			wantRestore bool
		}{
			{name: "no saved state"},
			{name: "missing IP", podMAC: true},
			{name: "missing MAC", podIPs: []v1.PodIP{{IP: "10.0.0.10"}}},
			{name: "empty Pod IP", podMAC: true, podIPs: []v1.PodIP{{}}},
			{name: "gateway only", podMAC: true, crNetwork: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{{Gateway: "10.0.0.1"}},
			}},
			{name: "saved Pod state", podMAC: true, podIPs: []v1.PodIP{{IP: "10.0.0.10"}}, wantRestore: true},
			{name: "saved CR state", crNetwork: v1alpha1.NetworkInterfaceConfig{
				MACAddress:  "02:50:56:00:00:02",
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.11/24"}},
			}, wantRestore: true},
		} {
			t.Run(fmt.Sprintf("%s/allocation=%q", tc.name, allocationType), func(t *testing.T) {
				ownerPod := pod.DeepCopy()
				ownerPod.Status = v1.PodStatus{PodIPs: tc.podIPs}
				if !tc.podMAC {
					delete(ownerPod.Annotations, servicecommon.AnnotationPodMAC)
				}
				sp := &v1alpha1.SubnetPort{
					Spec:   v1alpha1.SubnetPortSpec{StaticIPAllocationType: allocationType},
					Status: v1alpha1.SubnetPortStatus{NetworkInterfaceConfig: tc.crNetwork},
				}
				restored, err := restoreSubnetPortStatusFromPod(sp, ownerPod)
				require.NoError(t, err)
				require.Equal(t, tc.wantRestore, restored)
			})
		}
	}
}

func TestReconcileRestoreModeSkipsIncompletePod(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "new-pod", Namespace: "ns", UID: "12345678-1234-1234-1234-123456789abc",
		},
		Spec:   v1.PodSpec{NodeName: "esx1"},
		Status: v1.PodStatus{Phase: v1.PodPending},
	}
	sp := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{
			Name: "new-pod-sp", Namespace: "ns", UID: "sp-uid-1234",
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "v1",
					Kind:       "Pod",
					Name:       pod.Name,
					UID:        pod.UID,
					Controller: servicecommon.Bool(true),
				},
			},
		},
	}
	for _, allocationType := range []v1alpha1.StaticIPAllocationType{"", v1alpha1.StaticIPAllocationTypeNone, v1alpha1.StaticIPAllocationTypeIPv4} {
		t.Run(fmt.Sprintf("allocation=%q", allocationType), func(t *testing.T) {
			port := sp.DeepCopy()
			port.Spec.StaticIPAllocationType = allocationType
			api := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.SubnetPort{}, &v1.Pod{}).
				WithObjects(pod, port, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", UID: "namespace-uid"}}).
				Build()

			cfg := &config.NSXOperatorConfig{
				NsxConfig: &config.NsxConfig{},
				K8sConfig: &config.K8sConfig{PodV2: servicecommon.Bool(true)},
				CoeConfig: &config.CoeConfig{Cluster: "test"},
			}
			backend := &podRestorePortsClient{ports: map[string]model.VpcSubnetPort{}}
			svc := &serviceport.SubnetPortService{
				Service:         servicecommon.Service{Client: api, NSXConfig: cfg, NSXClient: &nsx.Client{PortClient: backend}},
				SubnetPortStore: newPodRestorePortStore(),
			}
			r := &SubnetPortReconciler{
				Client:            api,
				APIReader:         api,
				Scheme:            scheme,
				SubnetPortService: svc,
				restoreMode:       true,
				Recorder:          fakeRecorder{},
			}
			r.StatusUpdater = common.NewStatusUpdater(api, cfg, r.Recorder, MetricResTypeSubnetPort, "SubnetPort", "SubnetPort")

			res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(port)})
			require.NoError(t, err)
			require.Equal(t, ctrl.Result{}, res)
			require.Zero(t, backend.patches)
			require.Empty(t, backend.ports)
		})
	}
}

func TestRestoreFailureStatusWithStaleCache(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	port := &v1alpha1.SubnetPort{ObjectMeta: metav1.ObjectMeta{Name: "port", Namespace: "ns"}}
	api := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.SubnetPort{}).WithObjects(port).Build()
	cached := podRestoreCachedClient{Client: api}
	r := &SubnetPortReconciler{APIReader: api, restoreMode: true}

	r.setSubnetPortReadyStatusFalse(cached, ctx, port, metav1.Now(), fmt.Errorf("restore failed"), (*serviceport.SubnetPortService)(nil), true, false)

	actual := &v1alpha1.SubnetPort{}
	require.NoError(t, api.Get(ctx, client.ObjectKeyFromObject(port), actual))
	require.Len(t, actual.Status.Conditions, 1)
	require.Equal(t, v1.ConditionFalse, actual.Status.Conditions[0].Status)
	require.Equal(t, "SubnetPortNotReady", actual.Status.Conditions[0].Reason)
}

func TestRestoreStatusRejectsReplacement(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	original := &v1alpha1.SubnetPort{ObjectMeta: metav1.ObjectMeta{Name: "port", Namespace: "ns", UID: "original"}}
	original.Status.Attachment.ID = "attachment"
	replacement := &v1alpha1.SubnetPort{ObjectMeta: metav1.ObjectMeta{Name: "port", Namespace: "ns", UID: "replacement"}}
	api := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1alpha1.SubnetPort{}).WithObjects(replacement).Build()
	r := &SubnetPortReconciler{APIReader: api, restoreMode: true}

	for _, update := range []struct {
		name string
		run  func()
	}{
		{"success", func() {
			setSubnetPortReadyStatusTrue(restoreStatusClient{Client: api, reader: api}, ctx, original, metav1.Now())
		}},
		{"failure", func() {
			r.setSubnetPortReadyStatusFalse(api, ctx, original, metav1.Now(), fmt.Errorf("restore failed"), (*serviceport.SubnetPortService)(nil), true, false)
		}},
	} {
		t.Run(update.name, func(t *testing.T) {
			update.run()
			actual := &v1alpha1.SubnetPort{}
			require.NoError(t, api.Get(ctx, client.ObjectKeyFromObject(original), actual))
			require.Equal(t, replacement.Status, actual.Status)
		})
	}
	require.ErrorContains(t, r.checkRestoreStatusPersisted(ctx, api, client.ObjectKeyFromObject(original), original.UID, &original.Status), "was replaced")
}
