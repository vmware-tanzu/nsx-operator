package subnetport

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/sites/enforcement_points"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	nodecontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/node"
	podcontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/pod"
	"github.com/vmware-tanzu/nsx-operator/pkg/mock"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nodeservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/node"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/realizestate"
	serviceport "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

type hostDiscoveryBackend struct {
	enforcement_points.HostTransportNodesClient
	hosts []model.HostTransportNode
	err   error
	calls int
}

func (b *hostDiscoveryBackend) List(site, point string, cursor, _ *string, _ *bool, _, _, _ *string, _ *int64, _ *bool, _, _ *string) (model.HostTransportNodeListResult, error) {
	b.calls++
	if site != "default" || point != "default" {
		return model.HostTransportNodeListResult{}, fmt.Errorf("unexpected inventory scope")
	}
	if b.err != nil {
		return model.HostTransportNodeListResult{}, b.err
	}
	// All actual hosts are deliberately on a later page.
	if cursor == nil {
		return model.HostTransportNodeListResult{Cursor: servicecommon.String("hosts-page")}, nil
	}
	return model.HostTransportNodeListResult{Results: b.hosts}, nil
}

func discoveredHost(name, id string) model.HostTransportNode {
	return model.HostTransportNode{UniqueId: servicecommon.String(id), NodeDeploymentInfo: &model.FabricHostNode{Fqdn: servicecommon.String(name)}}
}

type hostDiscoveryFixture struct {
	r         *SubnetPortReconciler
	api       client.Client
	sp        *v1alpha1.SubnetPort
	pod       *v1.Pod
	nodes     *nodeservice.NodeService
	inventory *hostDiscoveryBackend
	ports     *podRestorePortsClient
	patches   *gomonkey.Patches
}

func newHostDiscoveryFixture(t *testing.T) *hostDiscoveryFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "ns", UID: "fedcba98-7654-4321-9876-abcdef123456",
		// This is the confirmed Pod contract from PR1629, not a Node marker.
		Annotations: map[string]string{"pod.vmware.com/node-type": "virtual-node"}},
		Spec: v1.PodSpec{NodeName: "virtual-scheduler-node"}, Status: v1.PodStatus{Phase: v1.PodRunning}}
	sp := &v1alpha1.SubnetPort{ObjectMeta: metav1.ObjectMeta{Name: "port", Namespace: "ns", UID: "aaaaaaaa-1234-1234-1234-123456789abc",
		Annotations:     map[string]string{servicecommon.AnnotationESXHostName: "first-host"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID}}},
		Spec:   v1alpha1.SubnetPortSpec{SubnetSet: "pod-default", InterfaceIPType: v1alpha1.IPAddressTypeIPv4, StaticIPAllocationType: v1alpha1.StaticIPAllocationTypeIPv4},
		Status: v1alpha1.SubnetPortStatus{Attachment: v1alpha1.PortAttachment{ID: "saved-attachment"}, NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{MACAddress: "02:50:56:00:00:01", IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.10/24"}}}}}
	ss := &v1alpha1.SubnetSet{ObjectMeta: metav1.ObjectMeta{Name: "pod-default", Namespace: "ns", UID: "subnetset-uid", Labels: map[string]string{servicecommon.LabelDefaultNetwork: servicecommon.DefaultPodNetwork}}, Spec: v1alpha1.SubnetSetSpec{IPAddressType: v1alpha1.IPAddressTypeIPv4}}
	api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod, sp, ss, &v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns", UID: "namespace-uid"}}).
		WithStatusSubresource(sp, pod).
		WithIndex(&v1alpha1.SubnetPort{}, util.SubnetPortNamespacePodIndexKey, subnetPortNamespacePodIndexFunc).
		WithIndex(&v1alpha1.Subnet{}, util.SubnetAssociatedResource, subnetAssociatedResourceIndexFunc).Build()
	cfg := &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{RestoreVif: servicecommon.Bool(true)}, K8sConfig: &config.K8sConfig{PodV2: servicecommon.Bool(true)}, CoeConfig: &config.CoeConfig{Cluster: "test"}}
	inventory := &hostDiscoveryBackend{hosts: []model.HostTransportNode{discoveredHost("first-host", "first-id")}}
	nodes := &nodeservice.NodeService{Service: servicecommon.Service{Client: api, NSXConfig: cfg, NSXClient: &nsx.Client{HostTransPortNodesClient: inventory}}, NodeStore: &nodeservice.NodeStore{ResourceStore: servicecommon.ResourceStore{Indexer: cache.NewIndexer(func(obj interface{}) (string, error) {
		return *obj.(*model.HostTransportNode).UniqueId, nil
	}, cache.Indexers{servicecommon.IndexKeyNodeName: func(obj interface{}) ([]string, error) {
		return []string{strings.ToLower(*obj.(*model.HostTransportNode).NodeDeploymentInfo.Fqdn)}, nil
	}})}}}
	ports := &podRestorePortsClient{ports: map[string]model.VpcSubnetPort{}}
	svc := &serviceport.SubnetPortService{Service: servicecommon.Service{Client: api, NSXConfig: cfg, NSXClient: &nsx.Client{PortClient: ports}}, SubnetPortStore: newPodRestorePortStore()}
	subnet := &model.VpcSubnet{Id: servicecommon.String("subnet"), Path: servicecommon.String("/orgs/default/projects/default/vpcs/vpc/subnets/subnet"), RealizationId: servicecommon.String("switch-id"), IpAddressType: servicecommon.String("IPV4"), IpAddresses: []string{"10.0.0.0/24"}, AccessMode: servicecommon.String("PUBLIC"), AdvancedConfig: &model.SubnetAdvancedConfig{StaticIpAllocation: &model.StaticIpAllocation{Enabled: servicecommon.Bool(true)}}}
	vpcSvc := &mock.MockVPCServiceProvider{}
	vpcSvc.On("IsRADeactivatedByVPCPath", testifymock.Anything).Return(false, nil)
	r := &SubnetPortReconciler{Client: api, APIReader: api, Scheme: scheme, SubnetPortService: svc, SubnetService: podRestoreSubnetService{subnet: subnet}, VPCService: vpcSvc, IpAddressAllocationService: &mock.MockIPAddressAllocationProvider{}, NodeServiceReader: nodes, Recorder: fakeRecorder{}}
	r.StatusUpdater = common.NewStatusUpdater(api, cfg, r.Recorder, MetricResTypeSubnetPort, "SubnetPort", "SubnetPort")
	// Substitute only external NSX version/realization responses. Host lookup,
	// cache, controllers, port construction/Patch and restore remain real.
	patches := gomonkey.ApplyFunc((*nsx.Client).NSXCheckVersion, func(*nsx.Client, int) bool { return true })
	patches.ApplyFunc((*serviceport.SubnetPortService).CheckSubnetPortState, func(s *serviceport.SubnetPortService, obj interface{}, _ string) (*model.SegmentPortState, error) {
		port, err := s.SubnetPortStore.GetVpcSubnetPortByUID(obj.(client.Object).GetUID())
		require.NoError(t, err)
		require.NotNil(t, port)
		return &model.SegmentPortState{Attachment: &model.SegmentPortAttachmentState{Id: port.Attachment.Id}, RealizedBindings: []model.AddressBindingEntry{{Binding: &model.PacketAddressClassifier{IpAddress: servicecommon.String("10.0.0.10"), MacAddress: servicecommon.String("02:50:56:00:00:01")}}}}, nil
	})
	t.Cleanup(patches.Reset)
	return &hostDiscoveryFixture{r: r, api: api, sp: sp, pod: pod, nodes: nodes, inventory: inventory, ports: ports, patches: patches}
}

func (f *hostDiscoveryFixture) port(t *testing.T) model.VpcSubnetPort {
	t.Helper()
	require.Len(t, f.ports.ports, 1)
	for _, port := range f.ports.ports {
		return port
	}
	t.Fatal("missing backend port")
	return model.VpcSubnetPort{}
}

func TestHostDiscoveryReconcileRecoversWithoutInputEdits(t *testing.T) {
	for _, fault := range []string{"not-found", "request-error"} {
		t.Run(fault, func(t *testing.T) {
			f := newHostDiscoveryFixture(t)
			// Normal create uses controlled subnet allocation; discovery is real.
			f.patches.ApplyFunc((*SubnetPortReconciler).CheckAndGetSubnetPathForSubnetPort, func(*SubnetPortReconciler, context.Context, *v1alpha1.SubnetPort) (bool, bool, string, *types.UID, *sync.RWMutex, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, error) {
				return true, false, "/orgs/default/projects/default/vpcs/vpc/subnets/subnet", nil, nil, v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeIPv4, nil
			})
			ctx := context.Background()
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.sp)}
			_, err := f.r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.Equal(t, 2, f.inventory.calls, "cold create must read both inventory pages")
			before := f.port(t)
			require.Equal(t, "first-id", *before.Attachment.ContextId)
			require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
			network := f.sp.Status.NetworkInterfaceConfig
			f.sp.Annotations[servicecommon.AnnotationESXHostName] = "cold-target"
			require.NoError(t, f.api.Update(ctx, f.sp))
			require.Empty(t, f.nodes.GetNodeByName("cold-target"))
			frozen := f.sp.DeepCopy()
			if fault == "request-error" {
				f.inventory.err = fmt.Errorf("inventory temporarily unavailable")
			}
			calls := f.inventory.calls
			_, err = f.r.Reconcile(ctx, req)
			require.Error(t, err)
			require.Greater(t, f.inventory.calls, calls, "failure must actually query NSX")
			require.Equal(t, before, f.port(t), "failure must leave backend identity/context/allocation unchanged")
			require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
			require.False(t, common.IsObjectReady(f.sp.Status.Conditions))
			// Recover only the backend and drive the outstanding reconcile retry.
			f.inventory.err = nil
			f.inventory.hosts = append(f.inventory.hosts, discoveredHost("cold-target", "recovered-id"))
			calls = f.inventory.calls
			_, err = f.r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.Equal(t, calls+2, f.inventory.calls)
			after := f.port(t)
			require.Equal(t, "recovered-id", *after.Attachment.ContextId)
			require.Equal(t, before.Id, after.Id)
			require.Equal(t, before.Attachment.Id, after.Attachment.Id)
			require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
			require.True(t, common.IsObjectReady(f.sp.Status.Conditions))
			require.Equal(t, network, f.sp.Status.NetworkInterfaceConfig)
			require.Equal(t, frozen.Spec, f.sp.Spec)
			require.Equal(t, frozen.Annotations, f.sp.Annotations)
			require.Equal(t, frozen.Labels, f.sp.Labels)
			pod := &v1.Pod{}
			require.NoError(t, f.api.Get(ctx, client.ObjectKeyFromObject(f.pod), pod))
			require.Equal(t, f.pod.Spec, pod.Spec)
			require.Equal(t, f.pod.Annotations, pod.Annotations)
			_, err = f.r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.Equal(t, after, f.port(t))
		})
	}
}

type restorePodListClient struct {
	client.Client
	fail bool
}

func (c *restorePodListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*v1.PodList); ok && c.fail {
		return fmt.Errorf("independent Pod resource API failure")
	}
	return c.Client.List(ctx, list, opts...)
}

func TestHostDiscoveryProcessRestorePreservesTimestampOnFailure(t *testing.T) {
	for _, previous := range []string{"", "12345"} {
		for _, fault := range []string{"host-lookup", "independent-resource", "referenced-host-absent"} {
			t.Run(fault+"/timestamp="+previous, func(t *testing.T) {
				f := newHostDiscoveryFixture(t)
				ctx := context.Background()
				status := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "nsx.vmware.com/v1", "kind": "NCPConfig", "metadata": map[string]interface{}{"name": util.NSXRestoreStatus}}}
				if previous != "" {
					status.SetAnnotations(map[string]string{util.AnnotationRestoreEndTime: previous, "test": "preserve"})
				}
				require.NoError(t, f.api.Create(ctx, status))
				// Neither the unmarked scheduling Node nor the idle Node has an NSX host.
				for _, name := range []string{f.pod.Spec.NodeName, "unused-physical-host"} {
					require.NoError(t, f.api.Create(ctx, &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}))
				}
				n := &nodecontroller.NodeReconciler{Client: f.api, Service: f.nodes}
				podAPI := &restorePodListClient{Client: f.api, fail: fault == "independent-resource"}
				p := &podcontroller.PodReconciler{Client: podAPI, APIReader: f.api, SubnetPortService: f.r.SubnetPortService, Recorder: fakeRecorder{}}
				p.StatusUpdater = common.NewStatusUpdater(podAPI, f.r.SubnetPortService.NSXConfig, p.Recorder, "Pod", "SubnetPort", "Pod")
				hosts := f.inventory.hosts
				if fault == "referenced-host-absent" {
					f.inventory.hosts = nil
				}
				if fault == "host-lookup" {
					f.inventory.err = fmt.Errorf("host inventory unavailable")
				}
				reconcilers := []util.ReconcilerProvider{n, p, f.r}
				err := util.ProcessRestore(reconcilers, f.api)
				require.Error(t, err)
				require.Positive(t, f.inventory.calls, "the actual inventory path must execute")
				require.NoError(t, f.api.Get(ctx, client.ObjectKeyFromObject(status), status))
				require.Equal(t, previous, status.GetAnnotations()[util.AnnotationRestoreEndTime])
				_, hasTimestamp := status.GetAnnotations()[util.AnnotationRestoreEndTime]
				require.Equal(t, previous != "", hasTimestamp)
				if fault != "independent-resource" {
					require.Empty(t, f.ports.ports)
				} else {
					require.Equal(t, "first-id", *f.port(t).Attachment.ContextId, "port restoration must really occur despite the independent failure")
				}
				f.inventory.err = nil
				podAPI.fail = false
				f.inventory.hosts = hosts
				require.NoError(t, util.ProcessRestore(reconcilers, f.api))
				port := f.port(t)
				require.Equal(t, "first-id", *port.Attachment.ContextId)
				require.Equal(t, "saved-attachment", *port.Attachment.Id)
				require.Equal(t, "10.0.0.10", *port.AddressBindings[0].IpAddress)
				require.Equal(t, "02:50:56:00:00:01", *port.AddressBindings[0].MacAddress)
				require.NoError(t, f.api.Get(ctx, client.ObjectKeyFromObject(status), status))
				require.NotEmpty(t, status.GetAnnotations()[util.AnnotationRestoreEndTime])
				require.NotEqual(t, previous, status.GetAnnotations()[util.AnnotationRestoreEndTime])
				if previous != "" {
					require.Equal(t, "preserve", status.GetAnnotations()["test"])
				}
			})
		}
	}
}

func TestRestoreMixedPodPortOwners(t *testing.T) {
	f := newHostDiscoveryFixture(t)
	ctx := context.Background()
	physical := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "physical", Namespace: f.pod.Namespace, UID: "12345678-1234-1234-1234-123456789abc",
			Annotations: map[string]string{servicecommon.AnnotationPodMAC: "02:50:56:00:00:02", servicecommon.AnnotationAttachment: "physical-vif"}},
		Spec:   v1.PodSpec{NodeName: "physical-host"},
		Status: v1.PodStatus{Phase: v1.PodRunning, PodIP: "10.0.0.11", PodIPs: []v1.PodIP{{IP: "10.0.0.11"}}},
	}
	require.NoError(t, f.api.Create(ctx, physical))
	f.inventory.hosts = append(f.inventory.hosts, discoveredHost(physical.Spec.NodeName, "physical-id"))
	p := &podcontroller.PodReconciler{Client: f.api, Scheme: f.r.Scheme, SubnetPortService: f.r.SubnetPortService,
		SubnetService: f.r.SubnetService, NodeServiceReader: f.nodes, Recorder: fakeRecorder{}}
	p.StatusUpdater = common.NewStatusUpdater(f.api, p.SubnetPortService.NSXConfig, p.Recorder, "Pod", "SubnetPort", "Pod")

	require.NoError(t, p.RestoreReconcile())
	direct := f.port(t)
	require.Equal(t, "physical-id", *direct.Attachment.ContextId)
	require.Equal(t, "physical-vif", *direct.Attachment.Id)
	require.Equal(t, "10.0.0.11", *direct.AddressBindings[0].IpAddress)
	require.Equal(t, "02:50:56:00:00:02", *direct.AddressBindings[0].MacAddress)
	require.NoError(t, f.r.RestoreReconcile())
	require.Len(t, f.ports.ports, 2)
	crs := &v1alpha1.SubnetPortList{}
	require.NoError(t, f.api.List(ctx, crs))
	require.Len(t, crs.Items, 1)
	require.Equal(t, f.pod.UID, crs.Items[0].OwnerReferences[0].UID)
	virtual, err := p.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(crs.Items[0].UID)
	require.NoError(t, err)
	require.NotNil(t, virtual)
	require.Equal(t, "first-id", *virtual.Attachment.ContextId)
	require.Equal(t, "saved-attachment", *virtual.Attachment.Id)
	require.Equal(t, "10.0.0.10", *virtual.AddressBindings[0].IpAddress)
}

func TestRestoreWithoutHostHintThenBind(t *testing.T) {
	f := newHostDiscoveryFixture(t)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.sp)}
	require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
	delete(f.sp.Annotations, servicecommon.AnnotationESXHostName)
	require.NoError(t, f.api.Update(ctx, f.sp))
	require.NoError(t, f.api.Create(ctx, &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: f.pod.Spec.NodeName}}))
	status := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "nsx.vmware.com/v1", "kind": "NCPConfig",
		"metadata": map[string]interface{}{"name": util.NSXRestoreStatus},
	}}
	require.NoError(t, f.api.Create(ctx, status))
	n := &nodecontroller.NodeReconciler{Client: f.api, Service: f.nodes}
	require.NoError(t, util.ProcessRestore([]util.ReconcilerProvider{n, f.r}, f.api))
	require.Zero(t, f.inventory.calls, "restore without a host hint must not query the NSX host inventory")
	before := f.port(t)
	require.Empty(t, ptr.Deref(before.Attachment.ContextId, ""))
	require.Equal(t, "saved-attachment", *before.Attachment.Id)
	require.Equal(t, "10.0.0.10", *before.AddressBindings[0].IpAddress)
	require.Equal(t, "02:50:56:00:00:01", *before.AddressBindings[0].MacAddress)
	require.NoError(t, f.api.Get(ctx, client.ObjectKeyFromObject(status), status))
	require.NotEmpty(t, status.GetAnnotations()[util.AnnotationRestoreEndTime])

	// After restore the operator restarts in normal mode. Drive its port
	// reconcile with only the host hint changed on the existing CR.
	f.r.restoreMode = false
	require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
	if f.sp.Annotations == nil {
		f.sp.Annotations = make(map[string]string)
	}
	f.sp.Annotations[servicecommon.AnnotationESXHostName] = "first-host"
	require.NoError(t, f.api.Update(ctx, f.sp))
	_, err := f.r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 2, f.inventory.calls, "the first host hint triggers a lookup across both pages")
	after := f.port(t)
	require.Equal(t, "first-id", *after.Attachment.ContextId)
	require.Equal(t, before.Id, after.Id)
	require.Equal(t, before.Attachment.Id, after.Attachment.Id)
	require.Equal(t, before.AddressBindings, after.AddressBindings)
}

func TestPodPortRetriesSavedAddressesAfterFailedRestore(t *testing.T) {
	t.Run("original attachment", func(t *testing.T) { testPodPortRestoreRetry(t, true, false) })
	t.Run("replacement attachment", func(t *testing.T) { testPodPortRestoreRetry(t, false, false) })
	t.Run("same CR after port loss", func(t *testing.T) { testPodPortRestoreRetry(t, false, true) })
}

func testPodPortRestoreRetry(t *testing.T, restoreVIF, createOriginal bool) {
	t.Helper()
	f := newHostDiscoveryFixture(t)
	f.r.SubnetPortService.NSXConfig.NsxConfig.RestoreVif = ptr.To(restoreVIF)
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.sp)}
	delete(f.sp.Annotations, servicecommon.AnnotationESXHostName)
	require.NoError(t, f.api.Update(ctx, f.sp))
	const reconfig = v1.PodConditionType("PodNetworkReconfigRequired")
	var initialCondition *v1.PodCondition
	if createOriginal {
		// Let normal reconciliation derive the original attachment from this CR's UID.
		f.sp.Status.Attachment.ID = ""
		require.NoError(t, f.api.Status().Update(ctx, f.sp))
		_, err := f.r.Reconcile(ctx, req)
		require.NoError(t, err)
		original := f.port(t)
		require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
		require.NotEmpty(t, f.sp.Status.Attachment.ID)
		require.Equal(t, *original.Attachment.Id, f.sp.Status.Attachment.ID)
		initialCondition = &v1.PodCondition{Type: reconfig, Status: v1.ConditionFalse}
		require.NoError(t, f.api.Get(ctx, client.ObjectKeyFromObject(f.pod), f.pod))
		f.pod.Status.Conditions = []v1.PodCondition{*initialCondition}
		require.NoError(t, f.api.Status().Update(ctx, f.pod))
		require.NoError(t, f.r.SubnetPortService.DeleteSubnetPort(&original))
		require.Empty(t, f.ports.ports)
	}
	saved := f.sp.Status.DeepCopy()

	// Use the real realization-error cleanup and inspect the actual NSX requests.
	f.patches.Reset()
	f.patches.ApplyFunc((*nsx.Client).NSXCheckVersion, func(*nsx.Client, int) bool { return true })
	exhausted := true
	var retryAttachmentID string
	f.patches.ApplyFunc((*realizestate.RealizeStateService).CheckRealizeState, func(*realizestate.RealizeStateService, wait.Backoff, string, []string) error {
		if exhausted {
			if !f.r.restoreMode {
				retryAttachmentID = *f.port(t).Attachment.Id
			}
			return nsxutil.NewRealizeStateError("IP pool exhausted", nsxutil.IPPoolExhaustedErrorCode)
		}
		return nil
	})
	ip, mac := "10.0.0.10", "02:50:56:00:00:01"
	f.patches.ApplyFunc((*serviceport.SubnetPortService).GetSubnetPortState, func(_ *serviceport.SubnetPortService, id, _ string) (*model.SegmentPortState, error) {
		port := f.ports.ports[id]
		return &model.SegmentPortState{Attachment: &model.SegmentPortAttachmentState{Id: port.Attachment.Id}, RealizedBindings: []model.AddressBindingEntry{{Binding: &model.PacketAddressClassifier{IpAddress: &ip, MacAddress: &mac}}}}, nil
	})
	require.ErrorContains(t, f.r.RestoreReconcile(), "IP pool exhausted")
	require.Empty(t, f.ports.ports)
	require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
	require.Equal(t, saved.NetworkInterfaceConfig, f.sp.Status.NetworkInterfaceConfig)
	require.False(t, common.IsObjectReady(f.sp.Status.Conditions))

	// A normal controller starts again before the CR receives its host hint.
	f.r.restoreMode = false
	f.patches.ApplyFunc(common.AllocateSubnetFromSubnetSet, func(client.Client, client.Reader, *v1alpha1.SubnetSet, servicecommon.VPCServiceProvider, servicecommon.SubnetServiceProvider, servicecommon.SubnetPortServiceProvider, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, []v1alpha1.PortAddressBinding, bool, ...types.UID) (string, v1alpha1.StaticIPAllocationType, *types.UID, *sync.RWMutex, error) {
		t.Fatal("selected a new subnet instead of restoring the saved address")
		return "", "", nil, nil, nil
	})
	// Another failed realization must retain the same identity for the next retry.
	res, err := f.r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.True(t, common.IsReconcileResultRequeue(res))
	require.Empty(t, f.ports.ports)
	require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
	require.Equal(t, saved.NetworkInterfaceConfig, f.sp.Status.NetworkInterfaceConfig)
	require.False(t, common.IsObjectReady(f.sp.Status.Conditions))

	exhausted = false
	ip = "10.0.0.99"
	_, err = f.r.Reconcile(ctx, req)
	require.ErrorContains(t, err, "10.0.0.10")
	port := f.port(t)
	require.Equal(t, "/orgs/default/projects/default/vpcs/vpc/subnets/subnet", *port.ParentPath)
	require.Equal(t, restoreVIF, saved.Attachment.ID == *port.Attachment.Id)
	require.Equal(t, retryAttachmentID, *port.Attachment.Id)
	require.Empty(t, ptr.Deref(port.Attachment.ContextId, ""))
	require.Len(t, port.AddressBindings, 1)
	require.Equal(t, "10.0.0.10", *port.AddressBindings[0].IpAddress)
	require.Equal(t, mac, *port.AddressBindings[0].MacAddress)
	require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
	require.Equal(t, saved.NetworkInterfaceConfig, f.sp.Status.NetworkInterfaceConfig)
	require.False(t, common.IsObjectReady(f.sp.Status.Conditions))
	require.Zero(t, f.inventory.calls)

	ip = "10.0.0.10"
	mac = "02:50:56:00:00:99"
	_, err = f.r.Reconcile(ctx, req)
	require.ErrorContains(t, err, saved.NetworkInterfaceConfig.MACAddress)
	require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
	require.Equal(t, saved.NetworkInterfaceConfig, f.sp.Status.NetworkInterfaceConfig)
	require.False(t, common.IsObjectReady(f.sp.Status.Conditions))

	readOwner := func() *v1.Pod {
		t.Helper()
		owner := &v1.Pod{}
		require.NoError(t, f.api.Get(ctx, client.ObjectKeyFromObject(f.pod), owner))
		return owner
	}
	require.Equal(t, initialCondition, common.GetExistingPodConditionOfType(reconfig, readOwner().Status.Conditions))
	mac = saved.NetworkInterfaceConfig.MACAddress
	if !restoreVIF {
		// Fail the first notification after the new attachment has been persisted.
		api := f.api.(client.WithWatch)
		f.r.Client = interceptor.NewClient(api, interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*v1.Pod); ok {
				require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
				require.Equal(t, *port.Attachment.Id, f.sp.Status.Attachment.ID)
				require.True(t, common.IsObjectReady(f.sp.Status.Conditions))
				return fmt.Errorf("Pod status unavailable")
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		}})
		_, err = f.r.Reconcile(ctx, req)
		require.ErrorContains(t, err, "Pod status unavailable")
		require.Equal(t, initialCondition, common.GetExistingPodConditionOfType(reconfig, readOwner().Status.Conditions))
		f.r.Client = api
	}
	res, err = f.r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.Equal(t, !restoreVIF, common.IsReconcileResultRequeue(res))
	owner := readOwner()
	condition := common.GetExistingPodConditionOfType(reconfig, owner.Status.Conditions)
	if restoreVIF {
		require.Nil(t, condition)
	} else {
		require.NotNil(t, condition)
		require.Equal(t, v1.ConditionTrue, condition.Status)
		// Simulate spherelet consuming the request before the host hint changes.
		condition.Status = v1.ConditionFalse
		require.NoError(t, f.api.Status().Update(ctx, owner))
	}
	require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
	require.True(t, common.IsObjectReady(f.sp.Status.Conditions))
	require.Empty(t, ptr.Deref(f.port(t).Attachment.ContextId, ""))
	require.Zero(t, f.inventory.calls)

	f.sp.Annotations = map[string]string{servicecommon.AnnotationESXHostName: "first-host"}
	require.NoError(t, f.api.Update(ctx, f.sp))
	res, err = f.r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.False(t, common.IsReconcileResultRequeue(res))
	bound := f.port(t)
	require.Equal(t, "first-id", *bound.Attachment.ContextId)
	require.Equal(t, port.Id, bound.Id)
	require.Equal(t, *port.Attachment.Id, *bound.Attachment.Id)
	require.Equal(t, port.AddressBindings, bound.AddressBindings)
	require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
	require.True(t, common.IsObjectReady(f.sp.Status.Conditions))
	require.Equal(t, "10.0.0.10/24", f.sp.Status.NetworkInterfaceConfig.IPAddresses[0].IPAddress)
	require.Equal(t, mac, f.sp.Status.NetworkInterfaceConfig.MACAddress)
	condition = common.GetExistingPodConditionOfType(reconfig, readOwner().Status.Conditions)
	if condition != nil {
		require.Equal(t, v1.ConditionFalse, condition.Status)
	}
}

func TestPodPortRecreatedFromPodStatusWithNetworkMigration(t *testing.T) {
	f := newHostDiscoveryFixture(t)
	f.r.SubnetPortService.NSXConfig.CoeConfig.EnableNetworkMigration = true
	ctx := context.Background()
	key := client.ObjectKeyFromObject(f.sp)
	require.NoError(t, f.api.Get(ctx, key, f.sp))
	saved := f.sp.Status.DeepCopy()
	delete(f.sp.Annotations, servicecommon.AnnotationESXHostName)
	require.NoError(t, f.api.Update(ctx, f.sp))
	f.sp.Status = v1alpha1.SubnetPortStatus{}
	require.NoError(t, f.api.Status().Update(ctx, f.sp))

	require.NoError(t, f.api.Get(ctx, client.ObjectKeyFromObject(f.pod), f.pod))
	f.pod.Annotations[servicecommon.AnnotationAttachment] = saved.Attachment.ID
	f.pod.Annotations[servicecommon.AnnotationPodMAC] = saved.NetworkInterfaceConfig.MACAddress
	require.NoError(t, f.api.Update(ctx, f.pod))
	f.pod.Status.PodIP = "10.0.0.10"
	require.NoError(t, f.api.Status().Update(ctx, f.pod))

	want := []v1alpha1.PortAddressBinding{{IPAddress: f.pod.Status.PodIP, MACAddress: saved.NetworkInterfaceConfig.MACAddress}}
	var reserved, released []v1alpha1.PortAddressBinding
	f.patches.ApplyFunc((*serviceport.SubnetPortService).AllocatePortFromSubnet, func(_ *serviceport.SubnetPortService, _ *model.VpcSubnet, _ bool, _ v1alpha1.IPAddressType, _ v1alpha1.StaticIPAllocationType, bindings []v1alpha1.PortAddressBinding, _ ...types.UID) (bool, error) {
		reserved = bindings
		return true, nil
	})
	f.patches.ApplyFunc((*serviceport.SubnetPortService).ReleasePortInSubnet, func(_ *serviceport.SubnetPortService, _ string, _ v1alpha1.IPAddressType, _ v1alpha1.StaticIPAllocationType, bindings []v1alpha1.PortAddressBinding) {
		released = bindings
	})
	res, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.False(t, common.IsReconcileResultRequeue(res))
	require.Equal(t, want, reserved)
	require.Equal(t, want, released)
	port := f.port(t)
	require.Len(t, port.AddressBindings, 1)
	require.Equal(t, want[0].IPAddress, *port.AddressBindings[0].IpAddress)
	require.Equal(t, want[0].MACAddress, *port.AddressBindings[0].MacAddress)
	require.Equal(t, saved.Attachment.ID, *port.Attachment.Id)
	require.NoError(t, f.api.Get(ctx, key, f.sp))
	require.Empty(t, f.sp.Spec.AddressBindings)
	require.True(t, common.IsObjectReady(f.sp.Status.Conditions))
}

func TestNodeDeletionInvalidatesOnlyCachedHost(t *testing.T) {
	f := newHostDiscoveryFixture(t)
	host, err := f.nodes.ResolveNodeByName("first-host")
	require.NoError(t, err)
	require.Equal(t, "first-id", *host.UniqueId)
	calls := f.inventory.calls
	n := &nodecontroller.NodeReconciler{Client: f.api, Service: f.nodes}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "first-host"}}
	_, err = n.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.Empty(t, f.nodes.GetNodeByName("first-host"))
	require.Equal(t, calls, f.inventory.calls)
	f.inventory.hosts = []model.HostTransportNode{discoveredHost("first-host", "new-id")}
	host, err = f.nodes.ResolveNodeByName("first-host")
	require.NoError(t, err)
	require.Equal(t, "new-id", *host.UniqueId)
}
