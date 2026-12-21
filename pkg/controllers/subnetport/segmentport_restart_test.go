package subnetport

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/mock"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnet"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"
)

type segmentLookupClient struct {
	infra.SegmentsClient
	getFn func(string) (model.Segment, error)
}

func (c *segmentLookupClient) Get(segmentID string) (model.Segment, error) {
	return c.getFn(segmentID)
}

func TestCheckAndGetSubnetPathForExistingSegmentPort(t *testing.T) {
	const segmentPath = "/infra/segments/segment-1"
	const trackingSubnetPath = "/orgs/default/projects/default/vpcs/vpc-1/subnets/tracking-1"
	tests := []struct {
		name     string
		parent   string
		pathOnly bool
		segments []string
		wantErr  bool
	}{
		{name: "Subnet CR UID", parent: "Subnet", segments: []string{segmentPath}},
		{name: "parent recovered from port path", parent: "Subnet", pathOnly: true, segments: []string{segmentPath}},
		{name: "explicit SubnetSet", parent: "SubnetSet", segments: []string{"/infra/segments/other", segmentPath}},
		{name: "default SubnetSet", segments: []string{segmentPath}},
		{name: "different segment", parent: "Subnet", segments: []string{"/infra/segments/other"}, wantErr: true},
		{name: "no tracking tag", parent: "Subnet", segments: []string{""}, wantErr: true},
		{name: "no candidate subnet", parent: "SubnetSet", wantErr: true},
		{name: "ambiguous tracking subnets", parent: "SubnetSet", segments: []string{segmentPath, segmentPath}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			sp := &v1alpha1.SubnetPort{ObjectMeta: metav1.ObjectMeta{
				Name: "port-1", Namespace: "ns-1", UID: "port-uid",
			}}
			switch tt.parent {
			case "Subnet":
				sp.Spec.Subnet = "subnet-1"
			case "SubnetSet":
				sp.Spec.SubnetSet = "subnetset-1"
			}
			uid, scope := sp.UID, servicecommon.TagScopeSubnetPortCRUID
			indexers := cache.Indexers{}
			for _, scope := range []string{servicecommon.TagScopeSubnetPortCRUID} {
				indexers[scope] = func(obj interface{}) ([]string, error) {
					for _, tag := range obj.(*model.SegmentPort).Tags {
						if *tag.Scope == scope {
							return []string{*tag.Tag}, nil
						}
					}
					return nil, nil
				}
			}
			keyFunc := func(obj interface{}) (string, error) { return *obj.(*model.SegmentPort).Id, nil }
			service := &subnetport.SubnetPortService{
				SubnetPortStore: newPodRestorePortStore(),
				SegmentPortStore: &subnetport.SegmentPortStore{ResourceStore: servicecommon.ResourceStore{
					Indexer: cache.NewIndexer(keyFunc, indexers),
				}},
			}
			port := &model.SegmentPort{
				Id: servicecommon.String("existing-port"), Path: servicecommon.String(segmentPath + "/ports/existing-port"),
				Tags: []model.Tag{{Scope: &scope, Tag: servicecommon.String(string(uid))}},
			}
			if !tt.pathOnly {
				port.ParentPath = servicecommon.String(segmentPath)
			}
			require.NoError(t, service.SegmentPortStore.Apply(port))

			names := make([]string, len(tt.segments))
			nsxSubnets := make(map[string]*model.VpcSubnet)
			for i, segment := range tt.segments {
				name := fmt.Sprintf("subnet-%d", i+1)
				names[i] = name
				require.NoError(t, k8sClient.Create(context.Background(), &v1alpha1.Subnet{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: sp.Namespace},
				}))
				path := trackingSubnetPath
				if i != len(tt.segments)-1 {
					path += "-other"
				}
				nsxSubnet := &model.VpcSubnet{Path: &path}
				if segment != "" {
					nsxSubnet.Tags = []model.Tag{{
						Scope: servicecommon.String(servicecommon.TagScopeWCPSegmentTrackingSubnet), Tag: servicecommon.String(segment),
					}}
				}
				nsxSubnets[name] = nsxSubnet
			}
			if tt.parent != "Subnet" {
				require.NoError(t, k8sClient.Create(context.Background(), &v1alpha1.SubnetSet{
					ObjectMeta: metav1.ObjectMeta{
						Name: "subnetset-1", Namespace: sp.Namespace,
						Labels: map[string]string{servicecommon.LabelDefaultNetwork: servicecommon.DefaultVMNetwork},
					},
					Spec: v1alpha1.SubnetSetSpec{SubnetNames: &names},
				}))
			}
			patches := gomonkey.ApplyFunc((*subnet.SubnetService).GetSubnetByCR,
				func(_ *subnet.SubnetService, cr *v1alpha1.Subnet) (*model.VpcSubnet, error) {
					return nsxSubnets[cr.Name], nil
				})
			defer patches.Reset()
			r := &SubnetPortReconciler{Client: k8sClient, SubnetService: &subnet.SubnetService{}, SubnetPortService: service}
			existing, stale, path, subnetSetUID, subnetSetLock, ipType, allocationType, err := r.CheckAndGetSubnetPathForSubnetPort(context.Background(), sp)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "tracking Subnet")
				assert.False(t, existing)
			} else {
				require.NoError(t, err)
				assert.True(t, existing)
				assert.Equal(t, trackingSubnetPath, path)
			}
			assert.False(t, stale)
			assert.Nil(t, subnetSetUID)
			assert.Nil(t, subnetSetLock)
			assert.Empty(t, ipType)
			assert.Empty(t, allocationType)
			assert.Same(t, port, service.SegmentPortStore.GetByKey("existing-port"))
		})
	}
}

func TestReconcileSegmentPortWithoutVPCNetworkStatus(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	sp := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{Name: "port-1", Namespace: "ns-1", UID: "port-uid"},
		Spec: v1alpha1.SubnetPortSpec{
			InterfaceIPType: v1alpha1.IPAddressTypeIPv4, StaticIPAllocationType: v1alpha1.StaticIPAllocationTypeNone,
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(sp).WithObjects(sp).Build()
	lookupCalled := false
	segmentsClient := &segmentLookupClient{getFn: func(segmentID string) (model.Segment, error) {
		lookupCalled = true
		assert.Equal(t, "segment-1", segmentID)
		return model.Segment{RealizationId: servicecommon.String("switch-uuid")}, nil
	}}
	service := &subnetport.SubnetPortService{Service: servicecommon.Service{
		NSXClient: &nsx.Client{SegmentsClient: segmentsClient},
		NSXConfig: &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{}},
	}}
	vpcService := &mock.MockVPCServiceProvider{}
	vpcService.On("GetSubnetPortVPCConfigByVPCPath", "/tracking-subnet").Return(false, []string(nil), errors.New("VPC configuration is unavailable"))
	r := &SubnetPortReconciler{
		Client: k8sClient, SubnetPortService: service, SubnetService: &subnet.SubnetService{}, VPCService: vpcService,
	}
	r.StatusUpdater = common.NewStatusUpdater(k8sClient, service.NSXConfig, fakeRecorder{}, MetricResTypeSubnetPort, "SubnetPort", "SubnetPort")
	patches := gomonkey.ApplyFunc((*SubnetPortReconciler).CheckAndGetSubnetPathForSubnetPort,
		func(_ *SubnetPortReconciler, _ context.Context, _ *v1alpha1.SubnetPort) (bool, bool, string, *types.UID, *sync.RWMutex, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, error) {
			return true, false, "/tracking-subnet", nil, nil, v1alpha1.IPAddressTypeIPv4, "", nil
		})
	defer patches.Reset()
	patches.ApplyFunc(common.IsSharedSubnetPath, func(context.Context, client.Client, string, string) (bool, error) {
		return true, nil
	})
	patches.ApplyFunc((*subnet.SubnetService).GetSubnetByPath,
		func(_ *subnet.SubnetService, _ string, _ bool) (*model.VpcSubnet, error) {
			return &model.VpcSubnet{RealizationId: servicecommon.String("tracking-subnet-switch-uuid"), Tags: []model.Tag{{
				Scope: servicecommon.String(servicecommon.TagScopeWCPSegmentTrackingSubnet), Tag: servicecommon.String("/infra/segments/segment-1"),
			}}}, nil
		})
	patches.ApplyFunc((*subnetport.SubnetPortService).CreateOrUpdateSegmentPort,
		func(_ *subnetport.SubnetPortService, _ *v1alpha1.SubnetPort, segmentPath, _ string, _ *map[string]string, _ bool, _ bool) (*model.SegmentPortState, error) {
			assert.Equal(t, "/infra/segments/segment-1", segmentPath)
			return &model.SegmentPortState{Attachment: &model.SegmentPortAttachmentState{Id: servicecommon.String("existing-attachment")}}, nil
		})
	patches.ApplyFunc(setAddressBindingStatusBySubnetPort,
		func(client.Client, context.Context, *v1alpha1.SubnetPort, *subnetport.SubnetPortService, metav1.Time, error, bool) {
		})

	key := types.NamespacedName{Namespace: sp.Namespace, Name: sp.Name}
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	assert.True(t, lookupCalled)
	assert.Equal(t, common.ResultNormal, result)
	vpcService.AssertNotCalled(t, "GetSubnetPortVPCConfigByVPCPath", "/tracking-subnet")
	require.NoError(t, k8sClient.Get(ctx, key, sp))
	assert.Equal(t, "existing-attachment", sp.Status.Attachment.ID)
	assert.Equal(t, v1alpha1.NetworkInterfaceConfig{LogicalSwitchUUID: "switch-uuid"}, sp.Status.NetworkInterfaceConfig)
}

func TestReconcileSegmentPortSwitchUUIDWithoutPortState(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		existingSwitchID     string
		subnetRealizationID  *string
		segmentRealizationID *string
		lookupErr            error
		wantUUID             string
		wantErr              bool
		nonVM                bool
	}{
		{name: "missing switch UUID", subnetRealizationID: servicecommon.String("subnet-switch-uuid"), segmentRealizationID: servicecommon.String("segment-switch-uuid"), wantUUID: "segment-switch-uuid"},
		{name: "populated switch UUID", existingSwitchID: "segment-switch-uuid", segmentRealizationID: servicecommon.String("different-switch-uuid"), wantUUID: "segment-switch-uuid"},
		{name: "populated switch UUID with NSX unavailable", existingSwitchID: "segment-switch-uuid", lookupErr: errors.New("NSX unavailable"), wantUUID: "segment-switch-uuid"},
		{name: "non-VM segment port", segmentRealizationID: servicecommon.String("segment-switch-uuid"), wantUUID: "segment-switch-uuid", nonVM: true},
		{name: "missing subnet realization ID", segmentRealizationID: servicecommon.String("segment-switch-uuid"), wantUUID: "segment-switch-uuid"},
		{name: "empty subnet realization ID", subnetRealizationID: servicecommon.String(""), segmentRealizationID: servicecommon.String("segment-switch-uuid"), wantUUID: "segment-switch-uuid"},
		{name: "missing segment realization", subnetRealizationID: servicecommon.String("subnet-switch-uuid"), wantErr: true},
		{name: "empty segment realization ID", subnetRealizationID: servicecommon.String("subnet-switch-uuid"), segmentRealizationID: servicecommon.String(""), wantErr: true},
		{name: "segment lookup error", subnetRealizationID: servicecommon.String("subnet-switch-uuid"), lookupErr: errors.New("NSX unavailable"), wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			sp := &v1alpha1.SubnetPort{
				ObjectMeta: metav1.ObjectMeta{Name: "port-1", Namespace: "ns-1", UID: "port-uid"},
				Status: v1alpha1.SubnetPortStatus{
					Attachment: v1alpha1.PortAttachment{ID: "attachment"},
					NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
						LogicalSwitchUUID: tt.existingSwitchID,
						MACAddress:        "02:50:56:00:00:01",
						IPAddresses:       []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.2/24"}},
					},
				},
			}
			oldStatus := sp.Status.DeepCopy()
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(sp).WithObjects(sp).Build()
			lookupCalled := false
			segmentsClient := &segmentLookupClient{getFn: func(segmentID string) (model.Segment, error) {
				lookupCalled = true
				assert.Equal(t, "segment-1", segmentID)
				return model.Segment{
					RealizationId: tt.segmentRealizationID,
					UniqueId:      servicecommon.String("policy-segment-uuid"),
				}, tt.lookupErr
			}}
			service := &subnetport.SubnetPortService{Service: servicecommon.Service{
				NSXClient: &nsx.Client{SegmentsClient: segmentsClient},
				NSXConfig: &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{}},
			}}
			r := &SubnetPortReconciler{Client: k8sClient, SubnetPortService: service, restoreMode: true}
			r.StatusUpdater = common.NewStatusUpdater(k8sClient, service.NSXConfig, fakeRecorder{}, MetricResTypeSubnetPort, "SubnetPort", "SubnetPort")
			patches := gomonkey.ApplyFunc((*subnetport.SubnetPortService).CreateOrUpdateSegmentPort,
				func(_ *subnetport.SubnetPortService, _ *v1alpha1.SubnetPort, _, _ string, _ *map[string]string, _, _ bool) (*model.SegmentPortState, error) {
					return nil, nil
				})
			defer patches.Reset()
			patches.ApplyFunc(setAddressBindingStatusBySubnetPort,
				func(client.Client, context.Context, *v1alpha1.SubnetPort, *subnetport.SubnetPortService, metav1.Time, error, bool) {
				})
			patches.ApplyFunc(nsx.RestoreVifFeatureEnabled, func(*nsx.Client, *config.NSXOperatorConfig) bool {
				t.Fatal("segment-tracked ports must skip restore annotations regardless of port type")
				return false
			})
			key := types.NamespacedName{Namespace: sp.Namespace, Name: sp.Name}
			result, err := r.reconcileSubnetPort(ctx, ctrl.Request{NamespacedName: key}, sp, oldStatus,
				&model.VpcSubnet{RealizationId: tt.subnetRealizationID}, "/tracking-subnet", "/infra/segments/segment-1", true,
				nil, !tt.nonVM, v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeNone, nil, "", false, nil, false, "", nil, k8sClient, nil)
			assert.Equal(t, tt.existingSwitchID == "", lookupCalled)
			if tt.wantErr {
				require.Error(t, err)
				assert.Equal(t, common.ResultRequeue, result)
			} else {
				require.NoError(t, err)
				assert.Equal(t, common.ResultNormal, result)
			}
			require.NoError(t, k8sClient.Get(ctx, key, sp))
			wantConfig := oldStatus.NetworkInterfaceConfig
			wantConfig.LogicalSwitchUUID = tt.wantUUID
			assert.Equal(t, wantConfig, sp.Status.NetworkInterfaceConfig)
			assert.Equal(t, oldStatus.Attachment, sp.Status.Attachment)
			require.Len(t, sp.Status.Conditions, 1)
			assert.Equal(t, !tt.wantErr, common.IsObjectReady(sp.Status.Conditions))
		})
	}
}

func newSegmentRestorePortStore() *subnetport.SegmentPortStore {
	indexers := cache.Indexers{}
	for _, scope := range []string{servicecommon.TagScopeSubnetPortCRUID} {
		indexers[scope] = func(obj interface{}) ([]string, error) {
			var values []string
			for _, tag := range obj.(*model.SegmentPort).Tags {
				if *tag.Scope == scope {
					values = append(values, *tag.Tag)
				}
			}
			return values, nil
		}
	}
	return &subnetport.SegmentPortStore{ResourceStore: servicecommon.ResourceStore{
		Indexer: cache.NewIndexer(func(obj interface{}) (string, error) {
			return *obj.(*model.SegmentPort).Id, nil
		}, indexers),
	}}
}

func TestGetRestoreListSegmentTrackingSubnet(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	for _, tt := range []struct {
		name          string
		segment       bool
		cached        bool
		attachmentID  string
		logicalSwitch string
		hasIP         bool
		missingParent bool
		wantRestore   bool
		readyStatus   v1.ConditionStatus
		wantError     bool
	}{
		{name: "missing segment port", readyStatus: v1.ConditionTrue, segment: true, attachmentID: "attachment", logicalSwitch: "switch", wantRestore: true},
		{name: "cached segment port", readyStatus: v1.ConditionTrue, segment: true, cached: true, attachmentID: "attachment", logicalSwitch: "switch", hasIP: true},
		{name: "missing attachment", readyStatus: v1.ConditionTrue, segment: true, logicalSwitch: "switch", hasIP: true},
		{name: "missing logical switch", readyStatus: v1.ConditionTrue, segment: true, attachmentID: "attachment", hasIP: true},
		{name: "missing status", readyStatus: v1.ConditionTrue, segment: true, hasIP: true},
		{name: "normal port uses saved IP", hasIP: true, wantRestore: true},
		{name: "normal port without saved IP", attachmentID: "attachment", logicalSwitch: "switch"},
		{name: "ready port with missing parent", readyStatus: v1.ConditionTrue, missingParent: true, wantError: true},
		{name: "missing Ready condition and parent", missingParent: true},
		{name: "not-ready port with missing parent", readyStatus: v1.ConditionFalse, missingParent: true},
		{name: "unknown readiness with missing parent", readyStatus: v1.ConditionUnknown, missingParent: true},
		{name: "not-ready restore retry", readyStatus: v1.ConditionFalse, missingParent: true, hasIP: true, wantRestore: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sp := &v1alpha1.SubnetPort{
				ObjectMeta: metav1.ObjectMeta{Name: "port", Namespace: "ns", UID: "port-uid"},
				Spec:       v1alpha1.SubnetPortSpec{Subnet: "parent"},
				Status: v1alpha1.SubnetPortStatus{
					Attachment:             v1alpha1.PortAttachment{ID: tt.attachmentID},
					NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{LogicalSwitchUUID: tt.logicalSwitch},
				},
			}
			if tt.hasIP {
				sp.Status.NetworkInterfaceConfig.IPAddresses = []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.2/24"}}
			}
			if tt.readyStatus != "" {
				sp.Status.Conditions = []v1alpha1.Condition{{Type: v1alpha1.Ready, Status: tt.readyStatus}}
			}
			parent := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: sp.Namespace}}
			if tt.segment {
				parent.Annotations = map[string]string{servicecommon.AnnotationSegmentPath: "/infra/segments/segment-1"}
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sp)
			if !tt.missingParent {
				builder = builder.WithObjects(parent)
			}
			k8sClient := builder.Build()
			segmentStore := newSegmentRestorePortStore()
			if tt.cached {
				require.NoError(t, segmentStore.Add(&model.SegmentPort{
					Id: servicecommon.String("nsx-port"),
					Tags: []model.Tag{{
						Scope: servicecommon.String(servicecommon.TagScopeSubnetPortCRUID),
						Tag:   servicecommon.String(string(sp.UID)),
					}},
				}))
			}
			r := &SubnetPortReconciler{
				Client: k8sClient, APIReader: k8sClient,
				SubnetPortService: &subnetport.SubnetPortService{
					Service:          servicecommon.Service{Client: k8sClient},
					SubnetPortStore:  newPodRestorePortStore(),
					SegmentPortStore: segmentStore,
				},
			}
			restoreList, err := r.getRestoreList()
			if tt.wantError {
				require.Error(t, err)
				assert.Empty(t, restoreList)
				return
			}
			require.NoError(t, err)
			if tt.wantRestore {
				assert.Equal(t, []types.NamespacedName{client.ObjectKeyFromObject(sp)}, restoreList)
			} else {
				assert.Empty(t, restoreList)
			}
		})
	}
}

func TestGetRestoreListUnreadyPortDoesNotBlockRestore(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	parent := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "ns"}}
	unready := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{Name: "a-unready", Namespace: "ns", UID: "unready-uid"},
		Spec:       v1alpha1.SubnetPortSpec{Subnet: "missing-parent"},
	}
	realized := &v1alpha1.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{Name: "b-realized", Namespace: "ns", UID: "realized-uid"},
		Spec:       v1alpha1.SubnetPortSpec{Subnet: parent.Name},
		Status: v1alpha1.SubnetPortStatus{
			Conditions: []v1alpha1.Condition{{Type: v1alpha1.Ready, Status: v1.ConditionTrue}},
			NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
				IPAddresses: []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: "10.0.0.2/24"}},
			},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(parent, unready, realized).Build()
	r := &SubnetPortReconciler{
		Client: k8sClient, APIReader: k8sClient,
		SubnetPortService: &subnetport.SubnetPortService{
			Service:          servicecommon.Service{Client: k8sClient},
			SubnetPortStore:  newPodRestorePortStore(),
			SegmentPortStore: newSegmentRestorePortStore(),
		},
	}

	restoreList, err := r.getRestoreList()
	require.NoError(t, err)
	assert.Equal(t, []types.NamespacedName{client.ObjectKeyFromObject(realized)}, restoreList)
}
