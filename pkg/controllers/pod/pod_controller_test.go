package pod

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	gomonkey "github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"go.uber.org/mock/gomock"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	mock_client "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/node"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnet"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
)

type fakeRecorder struct{}

func (recorder fakeRecorder) Event(object runtime.Object, eventtype, reason, message string) {
}

func (recorder fakeRecorder) Eventf(object runtime.Object, eventtype, reason, messageFmt string, args ...interface{}) {
}

func (recorder fakeRecorder) AnnotatedEventf(object runtime.Object, annotations map[string]string, eventtype, reason, messageFmt string, args ...interface{}) {
}

type fakeStatusWriter struct{}

func (writer fakeStatusWriter) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	return nil
}

func (writer fakeStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	return nil
}

func (writer fakeStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return nil
}

func (writer fakeStatusWriter) Apply(ctx context.Context, obj runtime.ApplyConfiguration, opts ...client.SubResourceApplyOption) error {
	return nil
}

func TestUpdatePodAnnotationForPortStateWaitsForMAC(t *testing.T) {
	ctx := context.Background()
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns-1", Name: "pod-1"}}
	client := fake.NewClientBuilder().WithObjects(pod).Build()
	state := &model.SegmentPortState{
		Attachment: &model.SegmentPortAttachmentState{Id: servicecommon.String("attachment-id")},
	}

	err := updatePodAnnotationForPortState(ctx, client, state, pod)
	assert.ErrorContains(t, err, "waiting for a realized MAC address")
	assert.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, pod))
	assert.NotContains(t, pod.Annotations, servicecommon.AnnotationAttachment)
	assert.NotContains(t, pod.Annotations, servicecommon.AnnotationPodMAC)

	state.RealizedBindings = []model.AddressBindingEntry{
		{Binding: &model.PacketAddressClassifier{IpAddress: servicecommon.String("10.0.0.20")}},
		{Binding: &model.PacketAddressClassifier{MacAddress: servicecommon.String("aa:bb:cc:dd:ee:ff")}},
	}
	assert.NoError(t, updatePodAnnotationForPortState(ctx, client, state, pod))
	assert.NoError(t, client.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, pod))
	assert.Equal(t, "attachment-id", pod.Annotations[servicecommon.AnnotationAttachment])
	assert.Equal(t, "aa:bb:cc:dd:ee:ff", pod.Annotations[servicecommon.AnnotationPodMAC])
}

func TestPodReconciler_Reconcile(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	fakewriter := fakeStatusWriter{}

	defer mockCtl.Finish()
	scheme := runtime.NewScheme()
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	utilruntime.Must(v1.AddToScheme(scheme))
	r := &PodReconciler{
		Client: k8sClient,
		Scheme: scheme,
		SubnetPortService: &subnetport.SubnetPortService{
			Service: servicecommon.Service{
				NSXClient: &nsx.Client{},
				NSXConfig: &config.NSXOperatorConfig{
					NsxConfig: &config.NsxConfig{
						EnforcementPoint: "vmc-enforcementpoint",
					},
					K8sConfig: &config.K8sConfig{},
				},
			},
			SubnetPortStore: &subnetport.SubnetPortStore{},
		},
		SubnetService: &subnet.SubnetService{
			SubnetStore: &subnet.SubnetStore{},
		},
		NodeServiceReader: &node.NodeService{},
		Recorder:          fakeRecorder{},
	}
	r.StatusUpdater = common.NewStatusUpdater(k8sClient, r.SubnetPortService.NSXConfig, r.Recorder, MetricResTypePod, "SubnetPort", "Pod")
	tests := []struct {
		name           string
		prepareFunc    func(*testing.T, *PodReconciler) *gomonkey.Patches
		expectedErr    string
		expectedResult ctrl.Result
		restoreMode    bool
	}{
		{
			name: "CRNotFoundAndDeletionFailed",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(apierrors.NewNotFound(v1alpha1.Resource("pod"), ""))
				patchesDeleteSubnetPortByPodName := gomonkey.ApplyFunc((*PodReconciler).deleteSubnetPortByPodName,
					func(r *PodReconciler, ctx context.Context, ns string, name string) error {
						return errors.New("deletion failed")
					})
				return patchesDeleteSubnetPortByPodName
			},
			expectedErr:    "deletion failed",
			expectedResult: common.ResultRequeue,
		},
		{
			name: "CRNotFoundAndDeletionSuccess",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(apierrors.NewNotFound(v1alpha1.Resource("pod"), ""))
				patchesDeleteSubnetPortByPodName := gomonkey.ApplyFunc((*PodReconciler).deleteSubnetPortByPodName,
					func(r *PodReconciler, ctx context.Context, ns string, name string) error {
						return nil
					})
				return patchesDeleteSubnetPortByPodName
			},
			expectedResult: common.ResultNormal,
		},
		{
			name: "GetSubnetPathFailure",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Spec.NodeName = "node-1"
					return nil
				})

				patchesGetSubnetPathForPod := gomonkey.ApplyFunc((*PodReconciler).GetSubnetPathForPod,
					func(r *PodReconciler, ctx context.Context, pod *v1.Pod) (bool, string, *types.UID, *sync.RWMutex, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, error) {
						return false, "", nil, nil, "", "", errors.New("failed to get subnet path")
					})

				return patchesGetSubnetPathForPod
			},
			expectedErr:    "failed to get subnet path",
			expectedResult: common.ResultRequeue,
		},
		{
			name: "PodNotScheduled",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				return nil
			},
			expectedResult: common.ResultNormal,
		},
		{
			name: "NodeNotCached",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Annotations = map[string]string{servicecommon.AnnotationPodNodeType: servicecommon.PodNodeTypeVirtualNode}
					podCR.Spec.NodeName = "node-1"
					return nil
				})
				patches := gomonkey.ApplyFunc((*PodReconciler).GetSubnetPathForPod,
					func(r *PodReconciler, ctx context.Context, pod *v1.Pod) (bool, string, *types.UID, *sync.RWMutex, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, error) {
						return false, "subnet-path-1", nil, nil, v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeIPv4, nil
					})
				patches.ApplyFunc(common.GetNodeByName,
					func(_ servicecommon.NodeServiceReader, nodeName string) (*model.HostTransportNode, error) {
						return nil, errors.New("failed to get node")
					})
				return patches
			},
			expectedErr:    "failed to get node",
			expectedResult: common.ResultRequeue,
		},
		{
			name: "GetSubnetFailure",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Spec.NodeName = "node-1"
					return nil
				})
				patches := gomonkey.ApplyFunc((*PodReconciler).GetSubnetPathForPod,
					func(r *PodReconciler, ctx context.Context, pod *v1.Pod) (bool, string, *types.UID, *sync.RWMutex, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, error) {
						return false, "subnet-path-1", nil, nil, v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeIPv4, nil
					})
				patches.ApplyFunc(common.GetNodeByName,
					func(_ servicecommon.NodeServiceReader, nodeName string) (*model.HostTransportNode, error) {
						return &model.HostTransportNode{UniqueId: servicecommon.String("node-1")}, nil
					})
				patches.ApplyFunc(common.IsSharedSubnetPath, func(ctx context.Context, client client.Client, path string, ns string) (bool, error) {
					return false, nil
				})
				patches.ApplyFunc((*subnet.SubnetService).GetSubnetByPath,
					func(r *subnet.SubnetService, path string, sharedSubnet bool) (*model.VpcSubnet, error) {
						return nil, errors.New("failed to get subnet")
					})

				return patches
			},
			expectedErr:    "failed to get subnet",
			expectedResult: common.ResultRequeue,
		},
		{
			name: "CreateSubnetPortFailure",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Spec.NodeName = "node-1"
					return nil
				})
				patches := gomonkey.ApplyFunc((*PodReconciler).GetSubnetPathForPod,
					func(r *PodReconciler, ctx context.Context, pod *v1.Pod) (bool, string, *types.UID, *sync.RWMutex, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, error) {
						return false, "subnet-path-1", nil, nil, v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeIPv4, nil
					})
				patches.ApplyFunc(common.GetNodeByName,
					func(_ servicecommon.NodeServiceReader, nodeName string) (*model.HostTransportNode, error) {
						return &model.HostTransportNode{UniqueId: servicecommon.String("node-1")}, nil
					})
				patches.ApplyFunc(common.IsSharedSubnetPath, func(ctx context.Context, client client.Client, path string, ns string) (bool, error) {
					return false, nil
				})
				patches.ApplyFunc((*subnet.SubnetService).GetSubnetByPath,
					func(r *subnet.SubnetService, path string, sharedSubnet bool) (*model.VpcSubnet, error) {
						return &model.VpcSubnet{}, nil
					})
				patches.ApplyFunc((*subnetport.SubnetPortService).CreateOrUpdateSubnetPort,
					func(r *subnetport.SubnetPortService, obj interface{}, nsxSubnet *model.VpcSubnet, contextID string, tags *map[string]string, isVmSubnetPort bool, restoreMode bool, interfaceIPType v1alpha1.IPAddressType, _ string) (*model.SegmentPortState, error) {
						return nil, errors.New("failed to create subnetport")
					})
				return patches
			},
			expectedErr:    "failed to create subnetport",
			expectedResult: common.ResultRequeue,
		},
		{
			name: "CreateSubnetPortSuccess",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Status().Return(fakewriter).AnyTimes()
				r.SubnetPortService.NSXConfig.K8sConfig.PodV2 = servicecommon.Bool(true)
				k8sClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Spec.NodeName = "node-1"
					return nil
				})
				patches := gomonkey.ApplyFunc((*PodReconciler).GetSubnetPathForPod,
					func(r *PodReconciler, ctx context.Context, pod *v1.Pod) (bool, string, *types.UID, *sync.RWMutex, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, error) {
						return false, "subnet-path-1", nil, nil, v1alpha1.IPAddressTypeIPv4, v1alpha1.StaticIPAllocationTypeIPv4, nil
					})
				patches.ApplyFunc(common.GetNodeByName,
					func(_ servicecommon.NodeServiceReader, nodeName string) (*model.HostTransportNode, error) {
						assert.Equal(t, "node-1", nodeName)
						return &model.HostTransportNode{UniqueId: servicecommon.String("physical-id")}, nil
					})
				patches.ApplyFunc(common.IsSharedSubnetPath, func(ctx context.Context, client client.Client, path string, ns string) (bool, error) {
					return false, nil
				})
				patches.ApplyFunc((*subnet.SubnetService).GetSubnetByPath,
					func(s *subnet.SubnetService, path string, sharedSubnet bool) (*model.VpcSubnet, error) {
						return &model.VpcSubnet{}, nil
					})
				patches.ApplyFunc((*subnetport.SubnetPortService).CreateOrUpdateSubnetPort,
					func(s *subnetport.SubnetPortService, obj interface{}, nsxSubnet *model.VpcSubnet, contextID string, tags *map[string]string, isVmSubnetPort bool, restoreMode bool, interfaceIPType v1alpha1.IPAddressType, _ string) (*model.SegmentPortState, error) {
						assert.IsType(t, &v1.Pod{}, obj)
						assert.Equal(t, "physical-id", contextID)
						return &model.SegmentPortState{
							RealizedBindings: []model.AddressBindingEntry{
								{
									Binding: &model.PacketAddressClassifier{
										MacAddress: servicecommon.String("aa:bb:cc:dd:ee:ff"),
									},
								},
							},
							Attachment: &model.SegmentPortAttachmentState{
								Id: servicecommon.String("attachment-id"),
							},
						}, nil
					})

				k8sClient.EXPECT().Update(gomock.Any(), gomock.Any()).Return(nil).Do(func(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
					pod := obj.(*v1.Pod)
					assert.Equal(t, "aa:bb:cc:dd:ee:ff", pod.GetAnnotations()[servicecommon.AnnotationPodMAC])
					return nil
				})
				return patches
			},
			expectedResult: common.ResultNormal,
			restoreMode:    false,
		},
		{
			name: "RestorePod",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Status().Return(fakewriter).AnyTimes()
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(2).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Spec.NodeName = "node-1"
					return nil
				})
				patches := gomonkey.ApplyFunc((*PodReconciler).GetSubnetPathForPod,
					func(r *PodReconciler, ctx context.Context, pod *v1.Pod) (bool, string, *types.UID, *sync.RWMutex, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, error) {
						return false, "/orgs/default/projects/default/vpcs/ns-1/subnets/subnet-path-1", nil, nil, v1alpha1.IPAddressTypeIPv4, "", nil
					})
				patches.ApplyFunc(common.IsSharedSubnetPath, func(ctx context.Context, client client.Client, path string, ns string) (bool, error) {
					return false, nil
				})
				patches.ApplyFunc(common.GetNodeByName,
					func(_ servicecommon.NodeServiceReader, nodeName string) (*model.HostTransportNode, error) {
						return &model.HostTransportNode{UniqueId: servicecommon.String("node-1")}, nil
					})
				patches.ApplyFunc((*subnet.SubnetService).GetSubnetByPath,
					func(s *subnet.SubnetService, path string, sharedSubnet bool) (*model.VpcSubnet, error) {
						return &model.VpcSubnet{}, nil
					})
				patches.ApplyFunc((*subnetport.SubnetPortService).CreateOrUpdateSubnetPort,
					func(s *subnetport.SubnetPortService, obj interface{}, nsxSubnet *model.VpcSubnet, contextID string, tags *map[string]string, isVmSubnetPort bool, restoreMode bool, interfaceIPType v1alpha1.IPAddressType, _ string) (*model.SegmentPortState, error) {
						return &model.SegmentPortState{
							RealizedBindings: []model.AddressBindingEntry{
								{
									Binding: &model.PacketAddressClassifier{
										MacAddress: servicecommon.String("aa:bb:cc:dd:ee:ff"),
									},
								},
							},
						}, nil
					})
				patches.ApplyMethod(reflect.TypeOf(r.SubnetPortService.NSXClient), "NSXCheckVersion", func(_ *nsx.Client, _ int) bool {
					return false
				})
				return patches
			},
			expectedResult: common.ResultNormal,
			restoreMode:    true,
		},
		{
			name: "PodDeletedSuccess",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Spec.NodeName = "node-1"
					podCR.ObjectMeta.Name = "pod-1"
					podCR.ObjectMeta.Namespace = "ns-1"
					podCR.Status.Phase = "Failed"
					return nil
				})
				patchesDeleteSubnetPort := gomonkey.ApplyFunc((*subnetport.SubnetPortService).DeleteSubnetPort,
					func(s *subnetport.SubnetPortService, port *model.VpcSubnetPort) error {
						return nil
					})
				patchesDeleteSubnetPort.ApplyFunc((*subnetport.SubnetPortStore).GetVpcSubnetPortByUID,
					func(s *subnetport.SubnetPortStore, uid types.UID) (*model.VpcSubnetPort, error) {
						return &model.VpcSubnetPort{Id: servicecommon.String("port1")}, nil
					})
				patchesDeleteSubnetPort.ApplyMethod(reflect.TypeOf(r.SubnetPortService.NSXClient), "NSXCheckVersion",
					func(_ *nsx.Client, _ int) bool {
						return false
					})
				return patchesDeleteSubnetPort
			},
			expectedResult: common.ResultNormal,
		},
		{
			name: "PodV2ActiveSuccessCreate",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Annotations = map[string]string{servicecommon.AnnotationPodNodeType: servicecommon.PodNodeTypeVirtualNode}
					podCR.Spec.NodeName = "node-1"
					podCR.ObjectMeta.Name = "pod-1"
					podCR.ObjectMeta.Namespace = "ns-1"
					podCR.Status.Phase = v1.PodRunning
					return nil
				})
				trueVal := true
				r.SubnetPortService.NSXConfig.K8sConfig.PodV2 = &trueVal
				patches := gomonkey.ApplyFunc(common.GetSubnetPortForPod, func(ctx context.Context, c client.Client, pod *v1.Pod) (*v1alpha1.SubnetPort, error) {
					return nil, nil
				})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace, func(client client.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
					return &v1alpha1.SubnetSet{
						ObjectMeta: metav1.ObjectMeta{
							Name: "default-subnetset",
						},
						Spec: v1alpha1.SubnetSetSpec{
							IPAddressType: "IPv4",
						},
					}, nil
				})
				k8sClient.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
				return patches
			},
			expectedResult: common.ResultNormal,
		},
		{
			name: "PodV2ActiveSuccessExist",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Annotations = map[string]string{servicecommon.AnnotationPodNodeType: servicecommon.PodNodeTypeVirtualNode}
					podCR.Spec.NodeName = "node-1"
					podCR.ObjectMeta.Name = "pod-1"
					podCR.ObjectMeta.Namespace = "ns-1"
					podCR.Status.Phase = v1.PodRunning
					return nil
				})
				trueVal := true
				r.SubnetPortService.NSXConfig.K8sConfig.PodV2 = &trueVal
				patches := gomonkey.ApplyFunc(common.GetSubnetPortForPod, func(ctx context.Context, c client.Client, pod *v1.Pod) (*v1alpha1.SubnetPort, error) {
					return &v1alpha1.SubnetPort{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "pod-pod-1-12345678",
							Namespace: "ns-1",
						},
					}, nil
				})
				return patches
			},
			expectedResult: common.ResultNormal,
		},
		{
			name: "PodV2TerminalSucceededDelete",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Annotations = map[string]string{servicecommon.AnnotationPodNodeType: servicecommon.PodNodeTypeVirtualNode}
					podCR.Spec.NodeName = "node-1"
					podCR.ObjectMeta.Name = "pod-1"
					podCR.ObjectMeta.Namespace = "ns-1"
					podCR.Status.Phase = v1.PodSucceeded
					return nil
				})
				trueVal := true
				r.SubnetPortService.NSXConfig.K8sConfig.PodV2 = &trueVal
				patches := gomonkey.ApplyFunc(common.GetSubnetPortForPod, func(ctx context.Context, c client.Client, pod *v1.Pod) (*v1alpha1.SubnetPort, error) {
					return &v1alpha1.SubnetPort{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "pod-pod-1-12345678",
							Namespace: "ns-1",
						},
					}, nil
				})
				k8sClient.EXPECT().Delete(gomock.Any(), gomock.Any()).Return(nil)
				return patches
			},
			expectedResult: common.ResultNormal,
		},
		{
			name: "PodV2TerminalAlreadyDeleted",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Annotations = map[string]string{servicecommon.AnnotationPodNodeType: servicecommon.PodNodeTypeVirtualNode}
					podCR.Spec.NodeName = "node-1"
					podCR.ObjectMeta.Name = "pod-1"
					podCR.ObjectMeta.Namespace = "ns-1"
					podCR.Status.Phase = v1.PodSucceeded
					return nil
				})
				trueVal := true
				r.SubnetPortService.NSXConfig.K8sConfig.PodV2 = &trueVal
				patches := gomonkey.ApplyFunc(common.GetSubnetPortForPod, func(ctx context.Context, c client.Client, pod *v1.Pod) (*v1alpha1.SubnetPort, error) {
					return nil, nil
				})
				return patches
			},
			expectedResult: common.ResultNormal,
		},
		{
			name:        "PodV2RestoreCreatesSubnetPortCR",
			restoreMode: true,
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Annotations = map[string]string{servicecommon.AnnotationPodNodeType: servicecommon.PodNodeTypeVirtualNode}
					podCR.Spec.NodeName = "node-1"
					podCR.ObjectMeta.Name = "pod-1"
					podCR.ObjectMeta.Namespace = "ns-1"
					podCR.Status.Phase = v1.PodRunning
					return nil
				})
				trueVal := true
				r.SubnetPortService.NSXConfig.K8sConfig.PodV2 = &trueVal
				patches := gomonkey.ApplyFunc(common.GetSubnetPortForPod, func(ctx context.Context, c client.Client, pod *v1.Pod) (*v1alpha1.SubnetPort, error) {
					return nil, nil
				})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace, func(client.Client, string, string) (*v1alpha1.SubnetSet, error) {
					return &v1alpha1.SubnetSet{
						ObjectMeta: metav1.ObjectMeta{Name: "default-subnetset"},
						Spec:       v1alpha1.SubnetSetSpec{IPAddressType: v1alpha1.IPAddressTypeIPv4},
					}, nil
				})
				k8sClient.EXPECT().Create(gomock.Any(), gomock.Any()).Return(nil)
				return patches
			},
			expectedResult: common.ResultNormal,
		},
		{
			name: "PodDeletedFailure",
			prepareFunc: func(t *testing.T, r *PodReconciler) *gomonkey.Patches {
				k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
					podCR := obj.(*v1.Pod)
					podCR.Spec.NodeName = "node-1"
					podCR.ObjectMeta.Name = "pod-1"
					podCR.ObjectMeta.Namespace = "ns-1"
					podCR.Status.Phase = "Failed"
					return nil
				})
				patchesDeleteSubnetPort := gomonkey.ApplyFunc((*subnetport.SubnetPortService).DeleteSubnetPort,
					func(s *subnetport.SubnetPortService, port *model.VpcSubnetPort) error {
						return errors.New("failed to delete subnetport")
					})
				patchesDeleteSubnetPort.ApplyFunc((*subnetport.SubnetPortStore).GetVpcSubnetPortByUID,
					func(s *subnetport.SubnetPortStore, uid types.UID) (*model.VpcSubnetPort, error) {
						return &model.VpcSubnetPort{Id: servicecommon.String("port1")}, nil
					})
				patchesDeleteSubnetPort.ApplyMethod(reflect.TypeOf(r.SubnetPortService.NSXClient), "NSXCheckVersion",
					func(_ *nsx.Client, _ int) bool {
						return false
					})
				return patchesDeleteSubnetPort
			},
			expectedErr:    "failed to delete subnetport",
			expectedResult: common.ResultRequeue,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			falseVal := false
			r.SubnetPortService.NSXConfig.K8sConfig.PodV2 = &falseVal
			patches := tt.prepareFunc(t, r)
			if patches != nil {
				defer patches.Reset()
			}
			r.restoreMode = tt.restoreMode
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "pod-1", Namespace: "ns-1"}}
			result, err := r.Reconcile(context.TODO(), req)
			if tt.expectedErr != "" {
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
			}
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestPodReconciler_getSubnetByPod(t *testing.T) {
	r := &PodReconciler{
		SubnetService: &subnet.SubnetService{},
	}

	patches := gomonkey.ApplyFunc(common.GetNSXSubnetsForSubnetSet, func(client client.Client, subnetSet *v1alpha1.SubnetSet, subnetService servicecommon.SubnetServiceProvider) ([]*model.VpcSubnet, error) {
		return []*model.VpcSubnet{
			{
				Path:        servicecommon.String("/subnet-1"),
				IpAddresses: []string{"10.0.0.0/28"},
			},
			{
				Path:        servicecommon.String("/subnet-2"),
				IpAddresses: []string{"10.0.0.16/28"},
			},
			{
				Path:        servicecommon.String("/subnet-3"),
				IpAddresses: []string{"10.0.0.32/28"},
			},
		}, nil
	})
	defer patches.Reset()

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "Pod-1",
			Namespace: "ns-1",
		},
		Status: v1.PodStatus{
			PodIP: "10.0.0.20",
		},
	}
	subnetPath, err := r.getSubnetByPod(pod, &v1alpha1.SubnetSet{})
	assert.Nil(t, err)
	assert.Equal(t, "/subnet-2", subnetPath)
}

func TestPodReconciler_CollectGarbage(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()
	service := &subnetport.SubnetPortService{
		Service: servicecommon.Service{
			Client: k8sClient,
			NSXConfig: &config.NSXOperatorConfig{
				NsxConfig: &config.NsxConfig{
					EnforcementPoint: "vmc-enforcementpoint",
				},
			},
		},
	}
	r := &PodReconciler{
		Client:            k8sClient,
		Scheme:            nil,
		SubnetPortService: service,
	}
	r.StatusUpdater = common.NewStatusUpdater(k8sClient, r.SubnetPortService.NSXConfig, r.Recorder, MetricResTypePod, "SubnetPort", "Pod")
	ListNSXSubnetPortIDForPod := gomonkey.ApplyFunc((*subnetport.SubnetPortService).ListNSXSubnetPortIDForPod,
		func(s *subnetport.SubnetPortService) sets.Set[string] {
			a := sets.New[string]()
			a.Insert("uuid-1")
			a.Insert("uuid-2")
			return a
		})
	defer ListNSXSubnetPortIDForPod.Reset()
	patchesGetVpsSubnetPortByUID := gomonkey.ApplyFunc((*subnetport.SubnetPortStore).GetVpcSubnetPortByUID,
		func(s *subnetport.SubnetPortStore, uid types.UID) (*model.VpcSubnetPort, error) {
			return &model.VpcSubnetPort{Id: servicecommon.String("port1")}, nil
		})
	defer patchesGetVpsSubnetPortByUID.Reset()
	patchesDeleteSubnetPortById := gomonkey.ApplyFunc((*subnetport.SubnetPortService).DeleteSubnetPortById,
		func(s *subnetport.SubnetPortService, uid string) error {
			return nil
		})
	defer patchesDeleteSubnetPortById.Reset()
	podList := &v1.PodList{}
	k8sClient.EXPECT().List(gomock.Any(), podList).Return(nil).Do(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		a := list.(*v1.PodList)
		a.Items = append(a.Items, v1.Pod{})
		a.Items[0].ObjectMeta = metav1.ObjectMeta{}
		a.Items[0].UID = "uuid-1"
		a.Items[0].Name = "pod-1"
		return nil
	})
	r.CollectGarbage(context.TODO())
}

func TestPodReconciler_CollectGarbage_PodIsDeleted(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()
	service := &subnetport.SubnetPortService{
		Service: servicecommon.Service{
			Client: k8sClient,
			NSXConfig: &config.NSXOperatorConfig{
				NsxConfig: &config.NsxConfig{
					EnforcementPoint: "vmc-enforcementpoint",
				},
			},
		},
	}
	r := &PodReconciler{
		Client:            k8sClient,
		Scheme:            nil,
		SubnetPortService: service,
	}
	r.StatusUpdater = common.NewStatusUpdater(k8sClient, r.SubnetPortService.NSXConfig, r.Recorder, MetricResTypePod, "SubnetPort", "Pod")

	ListNSXSubnetPortIDForPod := gomonkey.ApplyFunc((*subnetport.SubnetPortService).ListNSXSubnetPortIDForPod,
		func(s *subnetport.SubnetPortService) sets.Set[string] {
			return sets.New("port-active", "port-deleted")
		})
	defer ListNSXSubnetPortIDForPod.Reset()

	patchesGetVpcSubnetPortByUID := gomonkey.ApplyFunc((*subnetport.SubnetPortStore).GetVpcSubnetPortByUID,
		func(s *subnetport.SubnetPortStore, uid types.UID) (*model.VpcSubnetPort, error) {
			if uid == "uid-active" {
				return &model.VpcSubnetPort{Id: servicecommon.String("port-active")}, nil
			}
			if uid == "uid-deleted" {
				return &model.VpcSubnetPort{Id: servicecommon.String("port-deleted")}, nil
			}
			return nil, nil
		})
	defer patchesGetVpcSubnetPortByUID.Reset()

	deletedPorts := sets.New[string]()
	patchesDeleteSubnetPortById := gomonkey.ApplyFunc((*subnetport.SubnetPortService).DeleteSubnetPortById,
		func(s *subnetport.SubnetPortService, uid string) error {
			deletedPorts.Insert(uid)
			return nil
		})
	defer patchesDeleteSubnetPortById.Reset()

	podList := &v1.PodList{}
	k8sClient.EXPECT().List(gomock.Any(), podList).Return(nil).Do(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		a := list.(*v1.PodList)
		a.Items = []v1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{
					UID:  "uid-active",
					Name: "pod-active",
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					UID:  "uid-deleted",
					Name: "pod-deleted",
				},
				Status: v1.PodStatus{
					Phase: v1.PodSucceeded,
				},
			},
		}
		return nil
	})

	err := r.CollectGarbage(context.TODO())
	assert.Nil(t, err)
	assert.True(t, deletedPorts.Has("port-deleted"), "deleted pod subnet port should be collected by GC")
	assert.False(t, deletedPorts.Has("port-active"), "active pod subnet port should not be collected by GC")
}

type podTestNodeReader []*model.HostTransportNode

func (nodes podTestNodeReader) GetNodeByName(string) []*model.HostTransportNode { return nodes }

func TestPodReconciler_GetNodeByName(t *testing.T) {
	tests := []struct {
		name           string
		nodes          []*model.HostTransportNode
		expectedErr    string
		expectedResult *model.HostTransportNode
	}{
		{
			name:        "NoNode",
			nodes:       []*model.HostTransportNode{},
			expectedErr: "node node-1 not found",
		},
		{
			name: "MultipleNodes",
			nodes: []*model.HostTransportNode{
				{UniqueId: servicecommon.String("id-1")},
				{UniqueId: servicecommon.String("id-2")},
			},
			expectedErr: "multiple node IDs found for node node-1: [id-1 id-2]",
		},
		{
			name: "Success",
			nodes: []*model.HostTransportNode{
				{UniqueId: servicecommon.String("id-1")},
			},
			expectedResult: &model.HostTransportNode{UniqueId: servicecommon.String("id-1")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &PodReconciler{NodeServiceReader: podTestNodeReader(tt.nodes)}
			node, err := r.GetNodeByName("node-1")
			if tt.expectedErr != "" {
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, tt.expectedResult, node)
			}
		})
	}
}

func TestPodReconciler_GetSubnetPathForPod(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()
	subnetPath := "subnet-path-1"
	r := &PodReconciler{
		Client:            k8sClient,
		APIReader:         k8sClient,
		SubnetPortService: &subnetport.SubnetPortService{},
		SubnetService:     &subnet.SubnetService{},
	}

	tests := []struct {
		name                    string
		prepareFunc             func(*testing.T, *PodReconciler) *gomonkey.Patches
		expectedErr             string
		expectedSubnetPath      string
		expectedIsExisting      bool
		expectedInterfaceIPType v1alpha1.IPAddressType
		restoreMode             bool
	}{
		{
			name: "SubnetExisted",
			prepareFunc: func(t *testing.T, pr *PodReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*subnetport.SubnetPortService).GetSubnetPathForSubnetPortFromStore,
					func(s *subnetport.SubnetPortService, uid types.UID) string {
						return subnetPath
					})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace,
					func(client client.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
						return &v1alpha1.SubnetSet{
							ObjectMeta: metav1.ObjectMeta{
								Name: "subnetset-1",
								UID:  "uid-1",
							},
							Spec: v1alpha1.SubnetSetSpec{
								IPAddressType: v1alpha1.IPAddressTypeIPv4,
							},
						}, nil
					})
				return patches
			},
			expectedSubnetPath:      subnetPath,
			expectedIsExisting:      true,
			expectedInterfaceIPType: v1alpha1.IPAddressTypeIPv4,
		},
		{
			name: "StatefulSetPodSubnetPortReuse",
			prepareFunc: func(t *testing.T, pr *PodReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*subnetport.SubnetPortService).GetSubnetPathForSubnetPortFromStore,
					func(s *subnetport.SubnetPortService, uid types.UID) string {
						return ""
					})
				patches.ApplyFunc(nsx.StatefulSetPodSubnetPortFeatureEnabled,
					func(client *nsx.Client, config *config.NSXOperatorConfig) bool {
						return true
					})
				patches.ApplyFunc(subnetport.GetStatefulSetUID,
					func(obj interface{}) string {
						return "sts-uid"
					})
				patches.ApplyFunc((*subnetport.SubnetPortService).GetExistingSubnetPortForStatefulSetPod,
					func(s *subnetport.SubnetPortService, podName string, stsUID string) *model.VpcSubnetPort {
						path := "existing-sts-subnet-path"
						return &model.VpcSubnetPort{
							ParentPath: &path,
						}
					})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace,
					func(client client.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
						return &v1alpha1.SubnetSet{
							ObjectMeta: metav1.ObjectMeta{
								Name: "subnetset-1",
								UID:  "uid-1",
							},
							Spec: v1alpha1.SubnetSetSpec{
								IPAddressType: v1alpha1.IPAddressTypeIPv4,
							},
						}, nil
					})
				return patches
			},
			expectedSubnetPath:      "existing-sts-subnet-path",
			expectedIsExisting:      true,
			expectedInterfaceIPType: v1alpha1.IPAddressTypeIPv4,
		},
		{
			name: "NoGetDefaultSubnetSet",
			prepareFunc: func(t *testing.T, pr *PodReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*subnetport.SubnetPortService).GetSubnetPathForSubnetPortFromStore,
					func(s *subnetport.SubnetPortService, uid types.UID) string {
						return ""
					})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace,
					func(client client.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
						return nil, errors.New("failed to get default SubnetSet")
					})
				return patches
			},
			expectedErr: "failed to get default SubnetSet",
		},
		{
			name: "SubnetSetIPAddressTypeUnderCalculation",
			prepareFunc: func(t *testing.T, pr *PodReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*subnetport.SubnetPortService).GetSubnetPathForSubnetPortFromStore,
					func(s *subnetport.SubnetPortService, uid types.UID) string {
						return ""
					})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace,
					func(client client.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
						return &v1alpha1.SubnetSet{
							ObjectMeta: metav1.ObjectMeta{
								Name: "subnetset-1",
								UID:  "uid-1",
							},
							Spec: v1alpha1.SubnetSetSpec{
								IPAddressType: "",
							},
						}, nil
					})
				return patches
			},
			expectedErr: "default Pod SubnetSet IPAddressType is under calculation",
		},
		{
			name: "CreateSubnetFailure",
			prepareFunc: func(t *testing.T, pr *PodReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*subnetport.SubnetPortService).GetSubnetPathForSubnetPortFromStore,
					func(s *subnetport.SubnetPortService, uid types.UID) string {
						return ""
					})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace,
					func(client client.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
						return &v1alpha1.SubnetSet{
							ObjectMeta: metav1.ObjectMeta{
								Name: "subnetset-1",
								UID:  "uid-1",
							},
							Spec: v1alpha1.SubnetSetSpec{
								IPAddressType: v1alpha1.IPAddressTypeIPv4, // Added to pass check
							},
						}, nil
					})
				patches.ApplyFunc(common.AllocateSubnetFromSubnetSet,
					func(client client.Client, apiReader client.Reader, subnetSet *v1alpha1.SubnetSet, vpcService servicecommon.VPCServiceProvider, subnetService servicecommon.SubnetServiceProvider, subnetPortService servicecommon.SubnetPortServiceProvider, interfaceType v1alpha1.IPAddressType, rawStaticIPAllocationType v1alpha1.StaticIPAllocationType, addressBindings []v1alpha1.PortAddressBinding, enableNetworkMigration bool, portUID ...types.UID) (string, v1alpha1.StaticIPAllocationType, *types.UID, *sync.RWMutex, error) {
						return "", "", nil, nil, errors.New("failed to create subnet")
					})
				return patches
			},
			expectedErr:             "failed to create subnet",
			expectedInterfaceIPType: v1alpha1.IPAddressTypeIPv4,
		},
		{
			name: "CreateSubnetSuccess",
			prepareFunc: func(t *testing.T, pr *PodReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*subnetport.SubnetPortService).GetSubnetPathForSubnetPortFromStore,
					func(s *subnetport.SubnetPortService, uid types.UID) string {
						return ""
					})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace,
					func(client client.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
						return &v1alpha1.SubnetSet{
							ObjectMeta: metav1.ObjectMeta{
								Name: "subnetset-1",
								UID:  "uid-1",
							},
							Spec: v1alpha1.SubnetSetSpec{
								IPAddressType: v1alpha1.IPAddressTypeIPv4, // Added to pass check
							},
						}, nil
					})
				patches.ApplyFunc(common.AllocateSubnetFromSubnetSet,
					func(client client.Client, apiReader client.Reader, subnetSet *v1alpha1.SubnetSet, vpcService servicecommon.VPCServiceProvider, subnetService servicecommon.SubnetServiceProvider, subnetPortService servicecommon.SubnetPortServiceProvider, interfaceType v1alpha1.IPAddressType, rawStaticIPAllocationType v1alpha1.StaticIPAllocationType, addressBindings []v1alpha1.PortAddressBinding, enableNetworkMigration bool, portUID ...types.UID) (string, v1alpha1.StaticIPAllocationType, *types.UID, *sync.RWMutex, error) {
						return subnetPath, v1alpha1.StaticIPAllocationTypeIPv4, nil, nil, nil
					})
				return patches
			},
			expectedSubnetPath:      subnetPath,
			expectedInterfaceIPType: v1alpha1.IPAddressTypeIPv4,
		},
		{
			name: "GetSubnetFromPrecreatedSubnetSet",
			prepareFunc: func(t *testing.T, pr *PodReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*subnetport.SubnetPortService).GetSubnetPathForSubnetPortFromStore,
					func(s *subnetport.SubnetPortService, uid types.UID) string {
						return ""
					})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace,
					func(client client.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
						return &v1alpha1.SubnetSet{
							ObjectMeta: metav1.ObjectMeta{
								Name: "subnetset-1",
								UID:  "uid-1",
							},
							Spec: v1alpha1.SubnetSetSpec{
								IPAddressType: v1alpha1.IPAddressTypeIPv4, // Added to pass check
								SubnetNames:   &[]string{"subnet-1"},
							},
						}, nil
					})
				patches.ApplyFunc(common.AllocateSubnetFromSubnetSet,
					func(client client.Client, apiReader client.Reader, subnetSet *v1alpha1.SubnetSet, vpcService servicecommon.VPCServiceProvider, subnetService servicecommon.SubnetServiceProvider, subnetPortService servicecommon.SubnetPortServiceProvider, interfaceType v1alpha1.IPAddressType, rawStaticIPAllocationType v1alpha1.StaticIPAllocationType, addressBindings []v1alpha1.PortAddressBinding, enableNetworkMigration bool, portUID ...types.UID) (string, v1alpha1.StaticIPAllocationType, *types.UID, *sync.RWMutex, error) {
						return subnetPath, v1alpha1.StaticIPAllocationTypeIPv4, nil, nil, nil
					})
				return patches
			},
			expectedSubnetPath:      subnetPath,
			expectedInterfaceIPType: v1alpha1.IPAddressTypeIPv4,
		},
		{
			name: "Restore",
			prepareFunc: func(t *testing.T, pr *PodReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*subnetport.SubnetPortService).GetSubnetPathForSubnetPortFromStore,
					func(s *subnetport.SubnetPortService, uid types.UID) string {
						return ""
					})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace,
					func(client client.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
						return &v1alpha1.SubnetSet{
							ObjectMeta: metav1.ObjectMeta{
								Name: "subnetset-1",
								UID:  "uid-1",
							},
							Spec: v1alpha1.SubnetSetSpec{
								IPAddressType: v1alpha1.IPAddressTypeIPv4,
							},
						}, nil
					})
				patches.ApplyFunc((*PodReconciler).getSubnetByPod, func(r *PodReconciler, pod *v1.Pod, subnetSet *v1alpha1.SubnetSet) (string, error) {
					assert.Equal(t, "uid-1", string(subnetSet.UID))
					return subnetPath, nil
				})
				return patches
			},
			expectedSubnetPath:      subnetPath,
			expectedIsExisting:      true,
			expectedInterfaceIPType: v1alpha1.IPAddressTypeIPv4,
			restoreMode:             true,
		},
		{
			name: "GetDefaultInterfaceIPType_Error",
			prepareFunc: func(t *testing.T, pr *PodReconciler) *gomonkey.Patches {
				patches := gomonkey.ApplyFunc((*subnetport.SubnetPortService).GetSubnetPathForSubnetPortFromStore,
					func(s *subnetport.SubnetPortService, uid types.UID) string {
						return ""
					})
				patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace,
					func(client client.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
						return &v1alpha1.SubnetSet{
							ObjectMeta: metav1.ObjectMeta{
								Name: "subnetset-1",
								UID:  "uid-1",
							},
							Spec: v1alpha1.SubnetSetSpec{
								IPAddressType: v1alpha1.IPAddressTypeIPv4,
							},
						}, nil
					})
				patches.ApplyFunc(subnetport.GetDefaultInterfaceIPType, func(interfaceIPType v1alpha1.IPAddressType, parentIPAddressType v1alpha1.IPAddressType) (v1alpha1.IPAddressType, error) {
					return "", errors.New("mocked interface type error")
				})
				return patches
			},
			expectedErr: "mocked interface type error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patches := tt.prepareFunc(t, r)
			defer patches.Reset()
			r.restoreMode = tt.restoreMode
			isExisting, path, _, _, interfaceType, _, err := r.GetSubnetPathForPod(context.TODO(), &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pod-1",
					Namespace: "ns-1",
				},
				Status: v1.PodStatus{
					PodIP: "10.0.0.1",
				},
			})
			if tt.expectedErr != "" {
				assert.NotNil(t, err)
				assert.Contains(t, err.Error(), tt.expectedErr)
			} else {
				assert.Nil(t, err)
				assert.Equal(t, tt.expectedSubnetPath, path)
				assert.Equal(t, tt.expectedIsExisting, isExisting)
				assert.Equal(t, tt.expectedInterfaceIPType, interfaceType)
			}
		})
	}
}

func TestPodReconciler_deleteSubnetPortByPodName(t *testing.T) {
	subnetportId1 := "subnetport-1"
	subnetportId2 := "subnetport-2"
	podName1 := "pod-1"
	podName2 := "pod-2"
	namespaceScope := "nsx-op/namespace"
	ns := "ns"
	nameScope := "nsx-op/pod_name"
	sp1 := &model.VpcSubnetPort{
		Id: &subnetportId1,
		Tags: []model.Tag{
			{
				Scope: &namespaceScope,
				Tag:   &ns,
			},
			{
				Scope: &nameScope,
				Tag:   &podName1,
			},
		},
	}
	sp2 := &model.VpcSubnetPort{
		Id: &subnetportId2,
		Tags: []model.Tag{
			{
				Scope: &namespaceScope,
				Tag:   &ns,
			},
			{
				Scope: &nameScope,
				Tag:   &podName2,
			},
		},
	}
	r := &PodReconciler{
		SubnetPortService: &subnetport.SubnetPortService{},
	}
	patchesGetByIndex := gomonkey.ApplyFunc((*subnetport.SubnetPortStore).GetByIndex,
		func(s *subnetport.SubnetPortStore, key string, value string) []*model.VpcSubnetPort {
			subnetPorts := make([]*model.VpcSubnetPort, 0)
			subnetPorts = append(subnetPorts, sp1, sp2)
			return subnetPorts
		})
	defer patchesGetByIndex.Reset()
	patchesDeleteSubnetPort := gomonkey.ApplyFunc((*subnetport.SubnetPortService).DeleteSubnetPort,
		func(s *subnetport.SubnetPortService, sp *model.VpcSubnetPort) error {
			assert.Equal(t, sp2, sp)
			return nil
		})
	defer patchesDeleteSubnetPort.Reset()
	patchesNSXCheckVersion := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetPortService.NSXClient), "NSXCheckVersion",
		func(_ *nsx.Client, _ int) bool {
			return false
		})
	defer patchesNSXCheckVersion.Reset()
	err := r.deleteSubnetPortByPodName(context.TODO(), ns, podName2)
	assert.Nil(t, err)
}

func TestPodReconciler_StartController(t *testing.T) {
	fakeClient := fake.NewClientBuilder().WithObjects().Build()
	vpcService := &vpc.VPCService{
		Service: servicecommon.Service{
			Client: fakeClient,
		},
	}
	subnetService := &subnet.SubnetService{
		Service: servicecommon.Service{
			Client: fakeClient,
		},
	}
	subnetPortService := &subnetport.SubnetPortService{
		Service: servicecommon.Service{},
	}
	nodeService := &node.NodeService{
		Service: servicecommon.Service{
			Client: fakeClient,
		},
	}
	mockMgr := &MockManager{scheme: runtime.NewScheme()}
	patches := gomonkey.ApplyFunc((*PodReconciler).setupWithManager, func(r *PodReconciler, mgr manager.Manager) error {
		return nil
	})
	patches.ApplyFunc(common.GenericGarbageCollector, func(cancel chan bool, timeout time.Duration, f func(ctx context.Context) error) {
	})
	defer patches.Reset()
	r := NewPodReconciler(mockMgr, subnetPortService, subnetService, vpcService, nodeService)
	err := r.StartController(mockMgr, nil)
	assert.Nil(t, err)
}

func TestPodReconciler_RestoreReconcile(t *testing.T) {
	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	defer mockCtl.Finish()

	r := &PodReconciler{
		Client: k8sClient,
		SubnetPortService: &subnetport.SubnetPortService{
			SubnetPortStore: &subnetport.SubnetPortStore{},
		},
	}
	patches := gomonkey.ApplyFunc((*servicecommon.ResourceStore).ListIndexFuncValues, func(s *servicecommon.ResourceStore, key string) sets.Set[string] {
		return sets.New[string]("pod-1", "pod-3")
	})
	defer patches.Reset()

	k8sClient.EXPECT().List(gomock.Any(), gomock.Any()).Return(nil).Do(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		podList := list.(*v1.PodList)
		podList.Items = []v1.Pod{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "pod-1",
					Namespace:   "ns-1",
					UID:         "pod-1",
					Annotations: map[string]string{servicecommon.AnnotationPodMAC: "aa:bb:cc:dd:ee:01"},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "pod-2",
					Namespace:   "ns-1",
					UID:         "pod-2",
					Annotations: map[string]string{servicecommon.AnnotationPodMAC: "aa:bb:cc:dd:ee:02"},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "pod-3",
					Namespace:   "ns-1",
					UID:         "pod-3",
					Annotations: map[string]string{servicecommon.AnnotationPodMAC: "aa:bb:cc:dd:ee:03"},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{Name: "pod-4", Namespace: "ns-1", UID: "pod-4"},
			},
		}
		return nil
	})

	patches.ApplyFunc((*PodReconciler).Reconcile, func(r *PodReconciler, ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
		assert.Equal(t, "pod-2", req.Name)
		assert.Equal(t, "ns-1", req.Namespace)
		return common.ResultNormal, nil
	})
	err := r.RestoreReconcile()
	assert.Nil(t, err)
}

type MockManager struct {
	ctrl.Manager
	client client.Client
	scheme *runtime.Scheme
}

func (m *MockManager) GetClient() client.Client {
	return m.client
}

func (m *MockManager) GetAPIReader() client.Reader {
	return m.client
}

func (m *MockManager) GetScheme() *runtime.Scheme {
	return m.scheme
}

func (m *MockManager) GetEventRecorderFor(name string) record.EventRecorder {
	return nil
}

func (m *MockManager) Add(runnable manager.Runnable) error {
	return nil
}

func (m *MockManager) Start(context.Context) error {
	return nil
}

func TestIsStatefulSetSubnetPort(t *testing.T) {
	tests := []struct {
		name string
		tags []model.Tag
		want bool
	}{
		{
			name: "StatefulSet subnet port",
			tags: []model.Tag{
				{Scope: servicecommon.String(servicecommon.TagScopeStatefulSetUID), Tag: servicecommon.String("sts-uid-123")},
			},
			want: true,
		},
		{
			name: "Non-StatefulSet subnet port",
			tags: []model.Tag{
				{Scope: servicecommon.String("nsx-op/created_for"), Tag: servicecommon.String("pod")},
			},
			want: false,
		},
		{
			name: "No tags",
			tags: []model.Tag{},
			want: false,
		},
		{
			name: "Nil tags",
			tags: nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nsxSubnetPort := &model.VpcSubnetPort{
				Tags: tt.tags,
			}
			got := common.IsStatefulSetSubnetPort(nsxSubnetPort)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestGetStsUID(t *testing.T) {
	tests := []struct {
		name string
		tags []model.Tag
		want string
	}{
		{
			name: "StatefulSet UID tag",
			tags: []model.Tag{
				{Scope: servicecommon.String("nsx-op/sts_uid"), Tag: servicecommon.String("sts-uid-123")},
			},
			want: "sts-uid-123",
		},
		{
			name: "No sts_uid tag",
			tags: []model.Tag{
				{Scope: servicecommon.String("nsx-op/pod_uid"), Tag: servicecommon.String("pod-uid-123")},
			},
			want: "",
		},
		{
			name: "Empty tags",
			tags: []model.Tag{},
			want: "",
		},
		{
			name: "Nil tags",
			tags: nil,
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nsxSubnetPort := &model.VpcSubnetPort{
				Tags: tt.tags,
			}
			got := common.GetStsUID(nsxSubnetPort)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestStatefulSetTagScopes(t *testing.T) {
	assert.Equal(t, "nsx-op/created_for", servicecommon.TagScopeCreatedFor)
	assert.Equal(t, "nsx-op/sts_name", servicecommon.TagScopeStatefulSetName)
	assert.Equal(t, "nsx-op/sts_uid", servicecommon.TagScopeStatefulSetUID)

	stsPort := &model.VpcSubnetPort{
		Id:          servicecommon.String("sts-port-1"),
		DisplayName: servicecommon.String("web-0"),
		Tags: []model.Tag{
			{Scope: servicecommon.String("nsx-op/sts_name"), Tag: servicecommon.String("web")},
			{Scope: servicecommon.String("nsx-op/sts_uid"), Tag: servicecommon.String("sts-uid-abc123")},
			{Scope: servicecommon.String("nsx-op/pod_name"), Tag: servicecommon.String("web-0")},
			{Scope: servicecommon.String("nsx-op/pod_uid"), Tag: servicecommon.String("pod-uid-xyz789")},
		},
	}

	assert.True(t, common.IsStatefulSetSubnetPort(stsPort), "Should detect STS port")
	assert.Equal(t, "sts-uid-abc123", common.GetStsUID(stsPort), "Should get correct STS UID")

	regularPort := &model.VpcSubnetPort{
		Id:          servicecommon.String("regular-port-1"),
		DisplayName: servicecommon.String("nginx-abc123"),
		Tags: []model.Tag{
			{Scope: servicecommon.String("nsx-op/created_for"), Tag: servicecommon.String("pod")},
			{Scope: servicecommon.String("nsx-op/pod_name"), Tag: servicecommon.String("nginx-abc123")},
		},
	}
	assert.False(t, common.IsStatefulSetSubnetPort(regularPort), "Should not detect regular pod as STS")
}

func TestPodReconciler_Reconcile_TerminatingPod(t *testing.T) {
	now := metav1.Now()
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "terminating-pod",
			Namespace:         "default",
			UID:               types.UID("pod-uid-terminating"),
			DeletionTimestamp: &now,
			Finalizers:        []string{"test-finalizer"},
		},
		Spec: v1.PodSpec{
			NodeName: "node-1",
		},
		Status: v1.PodStatus{
			Phase: v1.PodRunning,
		},
	}
	fakeClient := fake.NewClientBuilder().WithObjects(pod).Build()
	cf := &config.NSXOperatorConfig{
		NsxConfig: &config.NsxConfig{},
	}
	r := &PodReconciler{
		Client:        fakeClient,
		StatusUpdater: common.NewStatusUpdater(fakeClient, cf, fakeRecorder{}, MetricResTypePod, "SubnetPort", "Pod"),
		SubnetPortService: &subnetport.SubnetPortService{Service: servicecommon.Service{
			NSXClient: &nsx.Client{}, NSXConfig: cf,
		}},
	}

	getSubnetPathCalled := false
	patches := gomonkey.ApplyFunc((*PodReconciler).GetSubnetPathForPod,
		func(_ *PodReconciler, _ context.Context, _ *v1.Pod) (bool, string, *types.UID, *sync.RWMutex, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, error) {
			getSubnetPathCalled = true
			return false, "", nil, nil, "", "", nil
		})
	defer patches.Reset()

	req := reconcile.Request{
		NamespacedName: types.NamespacedName{
			Namespace: "default",
			Name:      "terminating-pod",
		},
	}
	res, err := r.Reconcile(context.TODO(), req)
	assert.Nil(t, err)
	assert.Equal(t, common.ResultNormal, res)
	assert.False(t, getSubnetPathCalled, "GetSubnetPathForPod should not be called for terminating pod")
}

func TestPodReconciler_shouldSkipPodPortDeletion(t *testing.T) {
	now := metav1.Now()
	stsName := "web"
	stsUID := "sts-uid-123"
	ns := "default"

	buildStsPort := func(name, uid string) *model.VpcSubnetPort {
		tags := []model.Tag{}
		if name != "" {
			tags = append(tags, model.Tag{Scope: servicecommon.String(servicecommon.TagScopeStatefulSetName), Tag: servicecommon.String(name)})
		}
		if uid != "" {
			tags = append(tags, model.Tag{Scope: servicecommon.String(servicecommon.TagScopeStatefulSetUID), Tag: servicecommon.String(uid)})
		}
		portID := "port-1"
		portName := "web-0"
		return &model.VpcSubnetPort{
			Id:          &portID,
			DisplayName: &portName,
			Tags:        tags,
		}
	}

	tests := []struct {
		name         string
		featureOn    bool
		client       client.Client
		getClient    func(t *testing.T) client.Client
		subnetPort   *model.VpcSubnetPort
		expectedSkip bool
		expectErr    bool
	}{
		{
			name:         "feature disabled",
			featureOn:    false,
			subnetPort:   buildStsPort(stsName, stsUID),
			expectedSkip: false,
		},
		{
			name:         "not statefulset port",
			featureOn:    true,
			subnetPort:   &model.VpcSubnetPort{Tags: []model.Tag{}},
			expectedSkip: false,
		},
		{
			name:         "client is nil",
			featureOn:    true,
			client:       nil,
			subnetPort:   buildStsPort(stsName, stsUID),
			expectedSkip: true,
		},
		{
			name:         "stsName tag missing",
			featureOn:    true,
			client:       fake.NewClientBuilder().WithObjects().Build(),
			subnetPort:   buildStsPort("", stsUID),
			expectedSkip: true,
		},
		{
			name:      "owning STS exists and active",
			featureOn: true,
			client: fake.NewClientBuilder().WithObjects(&appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      stsName,
					UID:       types.UID(stsUID),
				},
			}).Build(),
			subnetPort:   buildStsPort(stsName, stsUID),
			expectedSkip: true,
		},
		{
			name:         "owning STS not found",
			featureOn:    true,
			client:       fake.NewClientBuilder().WithObjects().Build(),
			subnetPort:   buildStsPort(stsName, stsUID),
			expectedSkip: false,
		},
		{
			name:      "owning STS UID mismatch",
			featureOn: true,
			client: fake.NewClientBuilder().WithObjects(&appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      stsName,
					UID:       types.UID("different-uid"),
				},
			}).Build(),
			subnetPort:   buildStsPort(stsName, stsUID),
			expectedSkip: false,
		},
		{
			name:      "owning STS is terminating",
			featureOn: true,
			client: fake.NewClientBuilder().WithObjects(&appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{
					Namespace:         ns,
					Name:              stsName,
					UID:               types.UID(stsUID),
					DeletionTimestamp: &now,
					Finalizers:        []string{"test-finalizer"},
				},
			}).Build(),
			subnetPort:   buildStsPort(stsName, stsUID),
			expectedSkip: false,
		},
		{
			name:      "owning STS API error returns error",
			featureOn: true,
			getClient: func(t *testing.T) client.Client {
				ctl := gomock.NewController(t)
				c := mock_client.NewMockClient(ctl)
				c.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("transient error"))
				return c
			},
			subnetPort:   buildStsPort(stsName, stsUID),
			expectedSkip: false,
			expectErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cli := tt.client
			if tt.getClient != nil {
				cli = tt.getClient(t)
			}
			r := &PodReconciler{
				Client: cli,
				SubnetPortService: &subnetport.SubnetPortService{
					Service: servicecommon.Service{
						NSXClient: &nsx.Client{},
						NSXConfig: &config.NSXOperatorConfig{},
					},
				},
			}
			patches := gomonkey.ApplyFunc(nsx.StatefulSetPodSubnetPortFeatureEnabled,
				func(_ *nsx.Client, _ *config.NSXOperatorConfig) bool {
					return tt.featureOn
				})
			defer patches.Reset()

			got, err := r.shouldSkipPodPortDeletion(context.TODO(), ns, tt.subnetPort)
			if tt.expectErr {
				assert.NotNil(t, err)
			} else {
				assert.Nil(t, err)
			}
			assert.Equal(t, tt.expectedSkip, got)
		})
	}
}

func TestPodReconciler_deleteSubnetPortByPodName_StatefulSetHandling(t *testing.T) {
	ns := "default"
	podName := "web-0"
	stsName := "web"
	stsUID := "sts-uid-123"

	stsPort := &model.VpcSubnetPort{
		Id:          servicecommon.String("port-1"),
		DisplayName: servicecommon.String(podName),
		Tags: []model.Tag{
			{Scope: servicecommon.String(servicecommon.TagScopeNamespace), Tag: servicecommon.String(ns)},
			{Scope: servicecommon.String(servicecommon.TagScopePodName), Tag: servicecommon.String(podName)},
			{Scope: servicecommon.String(servicecommon.TagScopeStatefulSetName), Tag: servicecommon.String(stsName)},
			{Scope: servicecommon.String(servicecommon.TagScopeStatefulSetUID), Tag: servicecommon.String(stsUID)},
		},
	}

	t.Run("owning STS not found: deletes port", func(t *testing.T) {
		deleted := false
		r := &PodReconciler{
			Client: fake.NewClientBuilder().WithObjects().Build(),
			SubnetPortService: &subnetport.SubnetPortService{
				Service: servicecommon.Service{
					NSXClient: &nsx.Client{},
					NSXConfig: &config.NSXOperatorConfig{},
				},
			},
		}
		patches := gomonkey.ApplyFunc(nsx.StatefulSetPodSubnetPortFeatureEnabled,
			func(_ *nsx.Client, _ *config.NSXOperatorConfig) bool {
				return true
			})
		defer patches.Reset()
		patchesList := gomonkey.ApplyFunc((*subnetport.SubnetPortService).ListSubnetPortByPodName,
			func(_ *subnetport.SubnetPortService, _ string, _ string) []*model.VpcSubnetPort {
				return []*model.VpcSubnetPort{stsPort}
			})
		defer patchesList.Reset()
		patchesDelete := gomonkey.ApplyFunc((*subnetport.SubnetPortService).DeleteSubnetPort,
			func(_ *subnetport.SubnetPortService, sp *model.VpcSubnetPort) error {
				deleted = true
				return nil
			})
		defer patchesDelete.Reset()

		err := r.deleteSubnetPortByPodName(context.TODO(), ns, podName)
		assert.Nil(t, err)
		assert.True(t, deleted, "Should delete port when owning STS is not found")
	})

	t.Run("owning STS active: skips port deletion", func(t *testing.T) {
		deleted := false
		activeSTS := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns,
				Name:      stsName,
				UID:       types.UID(stsUID),
			},
		}
		r := &PodReconciler{
			Client: fake.NewClientBuilder().WithObjects(activeSTS).Build(),
			SubnetPortService: &subnetport.SubnetPortService{
				Service: servicecommon.Service{
					NSXClient: &nsx.Client{},
					NSXConfig: &config.NSXOperatorConfig{},
				},
			},
		}
		patches := gomonkey.ApplyFunc(nsx.StatefulSetPodSubnetPortFeatureEnabled,
			func(_ *nsx.Client, _ *config.NSXOperatorConfig) bool {
				return true
			})
		defer patches.Reset()
		patchesList := gomonkey.ApplyFunc((*subnetport.SubnetPortService).ListSubnetPortByPodName,
			func(_ *subnetport.SubnetPortService, _ string, _ string) []*model.VpcSubnetPort {
				return []*model.VpcSubnetPort{stsPort}
			})
		defer patchesList.Reset()
		patchesDelete := gomonkey.ApplyFunc((*subnetport.SubnetPortService).DeleteSubnetPort,
			func(_ *subnetport.SubnetPortService, sp *model.VpcSubnetPort) error {
				deleted = true
				return nil
			})
		defer patchesDelete.Reset()

		err := r.deleteSubnetPortByPodName(context.TODO(), ns, podName)
		assert.Nil(t, err)
		assert.False(t, deleted, "Should not delete port when owning STS is active")
	})

	t.Run("owning STS API error: returns error and skips port deletion to allow retry", func(t *testing.T) {
		deleted := false
		ctl := gomock.NewController(t)
		mockCli := mock_client.NewMockClient(ctl)
		mockCli.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("transient api error"))

		r := &PodReconciler{
			Client: mockCli,
			SubnetPortService: &subnetport.SubnetPortService{
				Service: servicecommon.Service{
					NSXClient: &nsx.Client{},
					NSXConfig: &config.NSXOperatorConfig{},
				},
			},
		}
		patches := gomonkey.ApplyFunc(nsx.StatefulSetPodSubnetPortFeatureEnabled,
			func(_ *nsx.Client, _ *config.NSXOperatorConfig) bool {
				return true
			})
		defer patches.Reset()
		patchesList := gomonkey.ApplyFunc((*subnetport.SubnetPortService).ListSubnetPortByPodName,
			func(_ *subnetport.SubnetPortService, _ string, _ string) []*model.VpcSubnetPort {
				return []*model.VpcSubnetPort{stsPort}
			})
		defer patchesList.Reset()
		patchesDelete := gomonkey.ApplyFunc((*subnetport.SubnetPortService).DeleteSubnetPort,
			func(_ *subnetport.SubnetPortService, sp *model.VpcSubnetPort) error {
				deleted = true
				return nil
			})
		defer patchesDelete.Reset()

		err := r.deleteSubnetPortByPodName(context.TODO(), ns, podName)
		assert.NotNil(t, err)
		assert.Contains(t, err.Error(), "transient api error")
		assert.False(t, deleted, "Should not delete port when API error occurs")
	})
}
