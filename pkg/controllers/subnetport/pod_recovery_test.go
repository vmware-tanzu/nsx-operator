package subnetport

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	podcontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/pod"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	serviceport "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

// An unmarked Pod may have its MAC address saved only on its SubnetPort.
func newUpgradedPod(t *testing.T) (*hostDiscoveryFixture, *podcontroller.PodReconciler) {
	t.Helper()
	ctx := context.Background()
	f := newHostDiscoveryFixture(t)
	f.pod.Annotations = nil
	f.pod.Spec.NodeName = "first-host"
	require.NoError(t, f.api.Update(ctx, f.pod))
	f.pod.Status.PodIP = "10.0.0.10"
	f.pod.Status.PodIPs = []v1.PodIP{{IP: f.pod.Status.PodIP}}
	require.NoError(t, f.api.Status().Update(ctx, f.pod))
	f.sp.Annotations = nil
	f.sp.OwnerReferences[0].Controller = ptr.To(true)
	require.NoError(t, f.api.Update(ctx, f.sp))
	f.sp.Status.Conditions = []v1alpha1.Condition{{Type: v1alpha1.Ready, Status: v1.ConditionTrue}}
	require.NoError(t, f.api.Status().Update(ctx, f.sp))

	p := &podcontroller.PodReconciler{Client: f.api, APIReader: f.api, Scheme: f.r.Scheme,
		SubnetPortService: f.r.SubnetPortService, SubnetService: f.r.SubnetService,
		NodeServiceReader: f.nodes, Recorder: fakeRecorder{}}
	p.StatusUpdater = common.NewStatusUpdater(f.api, p.SubnetPortService.NSXConfig, p.Recorder, "Pod", "SubnetPort", "Pod")
	return f, p
}

func TestUpgradedPodRestoresFromOwnedPort(t *testing.T) {
	f, p := newUpgradedPod(t)
	require.NoError(t, p.RestoreReconcile())
	require.NoError(t, f.r.RestoreReconcile())
	port := f.port(t)
	require.Equal(t, string(f.sp.UID), nsxutil.FindTag(port.Tags, servicecommon.TagScopeSubnetPortCRUID))
	require.Equal(t, "first-id", *port.Attachment.ContextId)
	require.Equal(t, "saved-attachment", *port.Attachment.Id)
	require.Equal(t, "02:50:56:00:00:01", *port.AddressBindings[0].MacAddress)
}

func TestUpgradedPodRestoreWithStaleCache(t *testing.T) {
	ctx := context.Background()
	f, p := newUpgradedPod(t)
	f.pod.Annotations = map[string]string{servicecommon.AnnotationPodMAC: f.sp.Status.NetworkInterfaceConfig.MACAddress}
	require.NoError(t, f.api.Update(ctx, f.pod))
	p.Client = podRestoreCachedClient{f.api}
	require.NoError(t, p.RestoreReconcile())
	require.Empty(t, f.ports.ports)
	require.NoError(t, f.r.RestoreReconcile())
	require.Equal(t, string(f.sp.UID), nsxutil.FindTag(f.port(t).Tags, servicecommon.TagScopeSubnetPortCRUID))
}

func TestUpgradedPodKeepsSinglePortOwner(t *testing.T) {
	ctx := context.Background()
	f, p := newUpgradedPod(t)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.sp)}
	_, err := f.r.SubnetPortService.CreateOrUpdateSubnetPort(f.sp, f.r.SubnetService.(podRestoreSubnetService).subnet, "first-id", &f.pod.Labels, false, false, v1alpha1.IPAddressTypeIPv4, "")
	require.NoError(t, err)
	for range 2 {
		_, err = p.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pod)})
		require.NoError(t, err)
		require.Equal(t, string(f.sp.UID), nsxutil.FindTag(f.port(t).Tags, servicecommon.TagScopeSubnetPortCRUID))
		_, err = f.r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	p.Client = podRestoreCachedClient{f.api}
	result, err := p.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pod)})
	require.NoError(t, err)
	require.True(t, common.IsReconcileResultRequeue(result))
	require.Equal(t, 1, f.ports.patches)
}

func TestUnmarkedPodChecksLiveOwnerBeforeAllocation(t *testing.T) {
	ctx := context.Background()
	lookupErr := errors.New("owner lookup failed")
	legacy := errors.New("reached legacy subnet allocation")
	for _, tc := range []struct {
		name    string
		wantErr error
	}{
		{name: "default name"},
		{name: "fallback name"},
		{name: "previous Pod UID", wantErr: legacy},
		{name: "API unavailable", wantErr: lookupErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p := newUpgradedPod(t)
			p.Client = podRestoreCachedClient{f.api}
			require.NoError(t, f.api.Delete(ctx, f.sp))
			f.sp.ResourceVersion = ""
			f.sp.Name = common.GenerateSubnetPortName(f.pod, 0)
			switch tc.name {
			case "fallback name":
				f.sp.Name = common.GenerateSubnetPortName(f.pod, 1)
			case "previous Pod UID":
				f.sp.OwnerReferences[0].UID = "previous-uid"
			case "API unavailable":
				p.APIReader = interceptor.NewClient(f.api.(client.WithWatch), interceptor.Funcs{
					List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
						return lookupErr
					},
				})
			}
			require.NoError(t, f.api.Create(ctx, f.sp))
			f.patches.ApplyFunc(common.GetDefaultSubnetSetByNamespace, func(client.Client, string, string) (*v1alpha1.SubnetSet, error) {
				return nil, legacy
			})

			result, err := p.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pod)})
			require.ErrorIs(t, err, tc.wantErr)
			if tc.wantErr == nil {
				require.True(t, common.IsReconcileResultRequeue(result))
			}
			require.Zero(t, f.ports.patches)
		})
	}
}

func TestPodRestoreKeepsExistingAttachment(t *testing.T) {
	for _, tc := range []struct {
		name        string
		labels      map[string]string
		wantPatches int
	}{
		{name: "unchanged port"},
		{name: "update tags", labels: map[string]string{"app": "web"}, wantPatches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newHostDiscoveryFixture(t)
			require.NoError(t, f.r.RestoreReconcile())
			id := *f.port(t).Attachment.Id
			require.Equal(t, "saved-attachment", id)
			before := f.ports.patches

			// The restored CR predates the live NSX attachment.
			key := client.ObjectKeyFromObject(f.sp)
			require.NoError(t, f.api.Get(ctx, key, f.sp))
			f.sp.Status.Attachment.ID = "stale-id"
			require.NoError(t, f.api.Status().Update(ctx, f.sp))
			if tc.labels != nil {
				f.pod.Labels = tc.labels
				require.NoError(t, f.api.Update(ctx, f.pod))
			}

			require.NoError(t, f.r.RestoreReconcile())
			port := f.port(t)
			require.Equal(t, tc.wantPatches, f.ports.patches-before)
			require.Equal(t, tc.labels["app"], nsxutil.FindTag(port.Tags, "app"))
			require.Equal(t, id, *port.Attachment.Id)
			require.NoError(t, f.api.Get(ctx, key, f.sp))
			require.Equal(t, id, f.sp.Status.Attachment.ID)
			require.True(t, common.IsObjectReady(f.sp.Status.Conditions))
		})
	}
}

func TestPodRestoreRetriesPendingNotification(t *testing.T) {
	for _, tc := range []struct {
		name      string
		missing   bool
		changedID bool
		failAgain bool
		missingIP bool
	}{
		{name: "unchanged port"},
		{name: "missing port", missing: true},
		{name: "different attachment", changedID: true},
		{name: "retry after another failed notification", missing: true, failAgain: true},
		{name: "wait for saved addresses", missing: true, missingIP: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newHostDiscoveryFixture(t)
			f.patches.ApplyFunc((*nsx.Client).NSXCheckVersion, func(_ *nsx.Client, feature int) bool {
				return feature != nsx.RestoreVIF
			})
			key := client.ObjectKeyFromObject(f.sp)
			failWrite := true
			attempts := 0
			f.r.Client = interceptor.NewClient(f.api.(client.WithWatch), interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					if _, ok := obj.(*v1.Pod); ok {
						// Spherelet can read the CR as soon as the Pod update succeeds.
						attempts++
						require.NoError(t, f.api.Get(ctx, key, f.sp))
						require.Equal(t, *f.port(t).Attachment.Id, f.sp.Status.Attachment.ID)
						require.True(t, hasPendingPodNICReconfiguration(&f.sp.Status))
						if failWrite {
							return errors.New("Pod status unavailable")
						}
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})

			// Fail the normal notification, then load the NSX inventory from a backup.
			_, err := f.r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.ErrorContains(t, err, "Pod status unavailable")
			require.Equal(t, 1, attempts)
			port := f.port(t)
			wantPatches := f.ports.patches
			if tc.missing {
				clear(f.ports.ports)
				f.r.SubnetPortService.SubnetPortStore = newPodRestorePortStore()
				wantPatches++
			} else if tc.changedID {
				port.Attachment.Id = ptr.To("restored-id")
				f.ports.ports[*port.Id] = port
				require.NoError(t, f.r.SubnetPortService.SubnetPortStore.Apply(&port))
			}

			if tc.missingIP {
				ips := f.sp.Status.NetworkInterfaceConfig.IPAddresses
				f.sp.Status.NetworkInterfaceConfig.IPAddresses = nil
				require.NoError(t, f.api.Status().Update(ctx, f.sp))
				require.ErrorContains(t, f.r.RestoreReconcile(), "missing network state")
				require.Equal(t, 1, attempts)
				require.Empty(t, f.ports.ports)
				f.sp.Status.NetworkInterfaceConfig.IPAddresses = ips
				require.NoError(t, f.api.Status().Update(ctx, f.sp))
			}
			if tc.failAgain {
				require.ErrorContains(t, f.r.RestoreReconcile(), "Pod status unavailable")
				require.NoError(t, f.api.Get(ctx, key, f.sp))
				require.True(t, hasPendingPodNICReconfiguration(&f.sp.Status))
				require.Equal(t, 2, attempts)
			}
			failWrite = false
			before := attempts
			require.NoError(t, f.r.RestoreReconcile())
			require.Equal(t, before+1, attempts)
			require.Equal(t, wantPatches, f.ports.patches)
			require.NoError(t, f.api.Get(ctx, key, f.sp))
			require.False(t, hasPendingPodNICReconfiguration(&f.sp.Status))
			require.True(t, common.IsObjectReady(f.sp.Status.Conditions))
			require.NoError(t, f.api.Get(ctx, client.ObjectKeyFromObject(f.pod), f.pod))
			cond := common.GetExistingPodConditionOfType("PodNetworkReconfigRequired", f.pod.Status.Conditions)
			require.NotNil(t, cond)
			require.Equal(t, v1.ConditionTrue, cond.Status)
			list, err := f.r.getRestoreList()
			require.NoError(t, err)
			require.Empty(t, list)
		})
	}
}

func TestPodRecoveryWaitsForRequestedAttachment(t *testing.T) {
	const reconfig = v1.PodConditionType("PodNetworkReconfigRequired")
	for name, reported := range map[string]*model.SegmentPortAttachmentState{
		"missing attachment": nil,
		"missing ID":         {},
		"empty ID":           {Id: ptr.To("")},
		"previous ID":        {Id: ptr.To("saved-attachment")},
		"unexpected ID":      {Id: ptr.To("unrelated-id")},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newHostDiscoveryFixture(t)
			f.pod.Status.Conditions = []v1.PodCondition{{Type: reconfig, Status: v1.ConditionFalse}}
			require.NoError(t, f.api.Status().Update(ctx, f.pod))
			f.patches.Reset()
			f.patches.ApplyFunc((*nsx.Client).NSXCheckVersion, func(_ *nsx.Client, feature int) bool {
				return feature != nsx.RestoreVIF
			})
			f.patches.ApplyFunc((*serviceport.SubnetPortService).CheckSubnetPortState, func(*serviceport.SubnetPortService, interface{}, string, ...bool) (*model.SegmentPortState, error) {
				return &model.SegmentPortState{Attachment: reported, RealizedBindings: []model.AddressBindingEntry{{
					Binding: &model.PacketAddressClassifier{IpAddress: ptr.To("10.0.0.10"), MacAddress: ptr.To("02:50:56:00:00:01")},
				}}}, nil
			})
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.sp)}
			checkStatus := func(ready bool, attachment string, wantReconfig v1.ConditionStatus) {
				t.Helper()
				require.NoError(t, f.api.Get(ctx, req.NamespacedName, f.sp))
				require.Equal(t, ready, common.IsObjectReady(f.sp.Status.Conditions))
				require.Equal(t, attachment, f.sp.Status.Attachment.ID)
				require.NoError(t, f.api.Get(ctx, client.ObjectKeyFromObject(f.pod), f.pod))
				cond := common.GetExistingPodConditionOfType(reconfig, f.pod.Status.Conditions)
				require.NotNil(t, cond)
				require.Equal(t, wantReconfig, cond.Status)
			}
			_, err := f.r.Reconcile(ctx, req)
			require.Error(t, err)
			checkStatus(false, "saved-attachment", v1.ConditionFalse)
			requested := *f.port(t).Attachment.Id
			require.NotEqual(t, "saved-attachment", requested)
			reported = &model.SegmentPortAttachmentState{Id: &requested}
			_, err = f.r.Reconcile(ctx, req)
			require.NoError(t, err)
			checkStatus(true, requested, v1.ConditionTrue)
			require.Equal(t, 1, f.ports.patches)
		})
	}
}
