/* Copyright © 2023 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package pod

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apimachineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	log              = logger.Log
	MetricResTypePod = common.MetricResTypePod
)

// PodReconciler reconciles a Pod object
type PodReconciler struct {
	client.Client
	Scheme            *apimachineryruntime.Scheme
	APIReader         client.Reader
	SubnetPortService *subnetport.SubnetPortService
	SubnetService     servicecommon.SubnetServiceProvider
	VPCService        servicecommon.VPCServiceProvider
	NodeServiceReader servicecommon.NodeServiceReader
	Recorder          record.EventRecorder
	StatusUpdater     common.StatusUpdater
	restoreMode       bool
}

func (r *PodReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log.Info("Reconciling Pod", "Pod", req.NamespacedName)
	startTime := time.Now()
	defer func() {
		log.Info("Finished reconciling Pod", "Pod", req.NamespacedName, "duration", time.Since(startTime))
	}()

	r.StatusUpdater.IncreaseSyncTotal()

	pod := &v1.Pod{}
	if err := r.Client.Get(ctx, req.NamespacedName, pod); err != nil {
		if apierrors.IsNotFound(err) {
			if err := r.deleteSubnetPortByPodName(ctx, req.Namespace, req.Name); err != nil {
				r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
				return common.ResultRequeue, err
			}
			r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
			return common.ResultNormal, nil
		}
		log.Error(err, "Unable to fetch Pod", "Pod", req.NamespacedName)
		return common.ResultRequeue, err
	}
	if nsx.PodV2FeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) {
		// A CR owned by this Pod UID takes precedence over the node-type marker.
		subnetPort, err := common.GetSubnetPortForPod(ctx, r.Client, pod)
		if err != nil {
			r.StatusUpdater.UpdateFail(ctx, pod, err, "", nil)
			return common.ResultNormal, err
		}
		if subnetPort != nil || common.IsVirtualNodePod(pod) {
			return r.reconcilePodV2(ctx, req, pod, subnetPort)
		}
		// A delayed informer must not let the direct path strip a CR UID tag.
		port, err := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(pod.UID)
		if err != nil {
			return common.ResultRequeue, err
		}
		if port != nil && hasSubnetPortCROwner(port) {
			return common.ResultRequeueAfter10sec, nil
		}
		// Restore already checks live owners in getRestoreList.
		if port == nil && !r.restoreMode && r.APIReader != nil && pod.Spec.NodeName != "" &&
			pod.DeletionTimestamp.IsZero() && !common.PodIsDeleted(pod) {
			owned, err := hasLiveSubnetPortForPod(ctx, r.APIReader, pod)
			if err != nil {
				return common.ResultRequeue, err
			}
			if owned {
				return common.ResultRequeueAfter10sec, nil
			}
		}
	}
	if len(pod.Spec.NodeName) == 0 {
		log.Info("Pod is not scheduled on Node yet, skipping", "Pod", req.NamespacedName)
		return common.ResultNormal, nil
	}

	return r.reconcileLegacy(ctx, req, pod)
}

// A name collision can leave a Pod with a randomly named SubnetPort.
func hasLiveSubnetPortForPod(ctx context.Context, reader client.Reader, pod *v1.Pod) (bool, error) {
	ports := &metav1.PartialObjectMetadataList{}
	ports.SetGroupVersionKind(v1alpha1.GroupVersion.WithKind("SubnetPortList"))
	if err := reader.List(ctx, ports, client.InNamespace(pod.Namespace)); err != nil {
		return false, err
	}
	for i := range ports.Items {
		for _, ref := range ports.Items[i].OwnerReferences {
			if ref.Kind == "Pod" && ref.UID == pod.UID {
				return true, nil
			}
		}
	}
	return false, nil
}

// reconcilePodV2 manages the Kubernetes CR. The SubnetPort controller manages its NSX port.
func (r *PodReconciler) reconcilePodV2(ctx context.Context, req ctrl.Request, pod *v1.Pod, subnetPort *v1alpha1.SubnetPort) (ctrl.Result, error) {
	if common.PodIsDeleted(pod) {
		if subnetPort != nil {
			log.Info("Proactively deleting SubnetPort CR for deleted/terminal Pod", "Namespace", pod.Namespace, "PodName", pod.Name, "SubnetPortName", subnetPort.Name)
			if err := r.Client.Delete(ctx, subnetPort); err != nil && !apierrors.IsNotFound(err) {
				log.Error(err, "Failed to proactively delete SubnetPort CR", "Namespace", pod.Namespace, "Name", subnetPort.Name)
				r.StatusUpdater.UpdateFail(ctx, pod, err, "", nil)
				return common.ResultNormal, err
			}
		} else {
			log.Warn("SubnetPort CR is already deleted", "Namespace", pod.Namespace, "PodName", pod.Name)
		}
		r.StatusUpdater.DeleteSuccess(req.NamespacedName, pod)
		return common.ResultNormal, nil
	}

	if !pod.DeletionTimestamp.IsZero() {
		log.Info("Pod is terminating, skipping SubnetPort CR creation", "Pod", req.NamespacedName)
		return common.ResultNormal, nil
	}

	r.StatusUpdater.IncreaseUpdateTotal()

	if subnetPort != nil {
		r.StatusUpdater.UpdateSuccess(ctx, pod, nil)
		return common.ResultNormal, nil
	}

	subnetSet, err := common.GetDefaultSubnetSetByNamespace(r.Client, pod.Namespace, servicecommon.DefaultPodNetwork)
	if err != nil {
		log.Error(err, "Failed to get default SubnetSet for namespace", "Namespace", pod.Namespace)
		r.StatusUpdater.UpdateFail(ctx, pod, err, "", nil)
		return common.ResultNormal, err
	}

	var interfaceIPType v1alpha1.IPAddressType
	if subnetSet.Spec.IPAddressType != "" {
		interfaceIPType, err = subnetport.GetDefaultInterfaceIPType(subnetSet.Spec.IPAddressType, subnetSet.Spec.IPAddressType)
		if err != nil {
			r.StatusUpdater.UpdateFail(ctx, pod, err, "", nil)
			return common.ResultNormal, err
		}
	} else if r.restoreMode {
		// Legacy SubnetSets omit IPAddressType, and restore skips their spec updates.
		// Match the IPv4 fallback used by SubnetPort restore.
		interfaceIPType = v1alpha1.IPAddressTypeIPv4
	} else {
		err = fmt.Errorf("default Pod SubnetSet IPAddressType is under calculation")
		r.StatusUpdater.UpdateFail(ctx, pod, err, "", nil)
		return common.ResultNormal, err
	}

	// Bound name collision retries per reconcile; the controller retries on error.
	const maxCreateAttempts = 2
	var createErr error
	for attempt := 0; attempt < maxCreateAttempts; attempt++ {
		spName := common.GenerateSubnetPortName(pod, attempt)
		subnetPort = &v1alpha1.SubnetPort{
			ObjectMeta: metav1.ObjectMeta{
				Name:      spName,
				Namespace: pod.Namespace,
			},
			Spec: v1alpha1.SubnetPortSpec{
				SubnetSet:       subnetSet.Name,
				InterfaceIPType: interfaceIPType,
				// Pods do not support DHCP, so request static allocation even on mixed-mode Subnets.
				StaticIPAllocationType: v1alpha1.StaticIPAllocationType(interfaceIPType),
			},
		}

		// Keep cascading cleanup without blocking foreground Pod deletion on the CR.
		if err := ctrl.SetControllerReference(pod, subnetPort, r.Scheme, controllerutil.WithBlockOwnerDeletion(false)); err != nil {
			log.Error(err, "Failed to set ControllerReference on SubnetPort CR")
			r.StatusUpdater.UpdateFail(ctx, pod, err, "", nil)
			return common.ResultNormal, err
		}

		createErr = r.Client.Create(ctx, subnetPort)
		if createErr == nil {
			log.Info("Successfully created SubnetPort CR for Pod", "Namespace", pod.Namespace, "SubnetPortName", spName, "PodName", pod.Name)
			break
		}
		if !apierrors.IsAlreadyExists(createErr) {
			log.Error(createErr, "Failed to create SubnetPort CR", "Namespace", pod.Namespace, "SubnetPortName", spName, "PodName", pod.Name)
			r.StatusUpdater.UpdateFail(ctx, pod, createErr, "", nil)
			return common.ResultNormal, createErr
		}
		// Create writes to the API server before the informer necessarily observes
		// it. Check the live object before treating AlreadyExists as a name collision.
		reader := r.APIReader
		if reader == nil {
			reader = r.Client
		}
		existing := &v1alpha1.SubnetPort{}
		if err := reader.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: spName}, existing); err != nil {
			return common.ResultNormal, err
		}
		if metav1.IsControlledBy(existing, pod) {
			r.StatusUpdater.UpdateSuccess(ctx, pod, nil)
			return common.ResultNormal, nil
		}
		// A previous reconcile may have created a random fallback that the cache
		// has not observed yet. Find it before choosing another random name.
		ports := &v1alpha1.SubnetPortList{}
		if err := reader.List(ctx, ports, client.InNamespace(pod.Namespace)); err != nil {
			return common.ResultNormal, err
		}
		for i := range ports.Items {
			if metav1.IsControlledBy(&ports.Items[i], pod) {
				r.StatusUpdater.UpdateSuccess(ctx, pod, nil)
				return common.ResultNormal, nil
			}
		}
		log.Warn("SubnetPort CR name is owned by another object", "attempt", attempt, "SubnetPortName", spName, "Namespace", pod.Namespace, "PodName", pod.Name)
	}
	if createErr != nil {
		createErr = fmt.Errorf("failed to create SubnetPort CR after %d name collisions: %w", maxCreateAttempts, createErr)
		log.Error(createErr, "Failed to create SubnetPort CR after retries", "Namespace", pod.Namespace, "PodName", pod.Name)
		r.StatusUpdater.UpdateFail(ctx, pod, createErr, "", nil)
		return common.ResultNormal, createErr
	}

	r.StatusUpdater.UpdateSuccess(ctx, pod, nil)
	return common.ResultNormal, nil
}

func (r *PodReconciler) reconcileLegacy(ctx context.Context, req ctrl.Request, pod *v1.Pod) (ctrl.Result, error) {
	if !common.PodIsDeleted(pod) {
		if pod.DeletionTimestamp != nil {
			log.Info("Pod is terminating, skipping SubnetPort creation or update", "Pod", req.NamespacedName)
			return common.ResultNormal, nil
		}
		r.StatusUpdater.IncreaseUpdateTotal()
		isExisting, nsxSubnetPath, subnetSetUID, subnetSetLock, interfaceIPType, staticIPAllocationType, err := r.GetSubnetPathForPod(ctx, pod)
		if subnetSetLock != nil {
			defer common.RUnlockSubnetSet(*subnetSetUID, subnetSetLock)
		}
		if err != nil {
			log.Error(err, "Failed to get NSX resource path from Subnet", "pod.Name", pod.Name, "pod.UID", pod.UID)
			r.StatusUpdater.UpdateFail(ctx, pod, err, "", nil)
			return common.ResultRequeue, err
		}
		if !isExisting {
			defer func() {
				r.SubnetPortService.ReleasePortInSubnet(nsxSubnetPath, interfaceIPType, staticIPAllocationType, nil)
			}()
		}
		log.Info("Got NSX Subnet for Pod", "NSX Subnet path", nsxSubnetPath, "pod.Name", pod.Name, "pod.UID", pod.UID)
		node, err := r.GetNodeByName(pod.Spec.NodeName)
		if err != nil {
			log.Error(err, "Failed to get Node ID for Pod", "pod.Name", req.NamespacedName, "pod.UID", pod.UID, "node", pod.Spec.NodeName)
			return common.ResultRequeue, err
		}
		contextID := *node.UniqueId
		inSharedSubnet, err := common.IsSharedSubnetPath(ctx, r.Client, nsxSubnetPath, req.Namespace)
		if err != nil {
			log.Error(err, "Failed to check if the Subnet is a shared Subnet", "path", nsxSubnetPath)
			return common.ResultNormal, err
		}
		nsxSubnet, err := r.SubnetService.GetSubnetByPath(nsxSubnetPath, inSharedSubnet)
		if err != nil {
			r.StatusUpdater.UpdateFail(ctx, pod, err, "", nil)
			return common.ResultRequeue, err
		}
		nsxSubnetPortState, err := r.SubnetPortService.CreateOrUpdateSubnetPort(pod, nsxSubnet, contextID, &pod.ObjectMeta.Labels, false, r.restoreMode, interfaceIPType, "")
		if err != nil {
			r.StatusUpdater.UpdateFail(ctx, pod, err, "", nil)
			return common.ResultRequeue, err
		}
		// appplatform webhook may be down if cpvm network is not restored, which blocks annotation update
		// Avoid to update the MAC annotation on Pod in restore mode as it should not change
		// Attachment id annotation will change in restore mode for NSX 9.1, we rely on operator in normal mode to update the annotation
		if !r.restoreMode && nsxSubnetPortState != nil {
			if err = updatePodAnnotationForPortState(ctx, r.Client, nsxSubnetPortState, pod); err != nil {
				r.StatusUpdater.UpdateFail(ctx, pod, err, "", nil)
				return common.ResultNormal, err
			}
		}
		r.StatusUpdater.UpdateSuccess(ctx, pod, nil)
		if r.restoreMode && !nsx.RestoreVifFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) {
			// Update restore status on Pod to notify Spherelet for NSX version < 9.2
			reader := client.Reader(r.Client)
			if r.APIReader != nil {
				reader = r.APIReader
			}
			retry.OnError(util.K8sClientRetry, func(err error) bool {
				log.Error(err, "Failed to update restore status on Pod", "Namespace", pod.Namespace, "Pod", pod.Name)
				return err != nil
			}, func() error {
				return common.SetReconfigureNicStatus(r.Client, reader, ctx, pod)
			})
		}
	} else {
		subnetPort, err := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(pod.GetUID())
		if err != nil {
			r.StatusUpdater.DeleteFail(req.NamespacedName, pod, err)
			return common.ResultRequeue, err
		}
		if subnetPort != nil {
			skip, err := r.shouldSkipPodPortDeletion(ctx, req.Namespace, subnetPort)
			if err != nil {
				r.StatusUpdater.DeleteFail(req.NamespacedName, pod, err)
				return common.ResultRequeue, err
			}
			if skip {
				return common.ResultNormal, nil
			}
			if err := r.SubnetPortService.DeleteSubnetPort(subnetPort); err != nil {
				r.StatusUpdater.DeleteFail(req.NamespacedName, pod, err)
				return common.ResultRequeue, err
			}
		}

		r.StatusUpdater.DeleteSuccess(req.NamespacedName, pod)
	}
	return common.ResultNormal, nil
}

func updatePodAnnotationForPortState(ctx context.Context, client client.Client, nsxSubnetPortState *model.SegmentPortState, pod *v1.Pod) error {
	var mac string
	for _, binding := range nsxSubnetPortState.RealizedBindings {
		if binding.Binding == nil || binding.Binding.MacAddress == nil {
			continue
		}
		mac = strings.TrimSpace(strings.Trim(*binding.Binding.MacAddress, "\""))
		if mac != "" {
			break
		}
	}
	if mac == "" {
		// Revisit this if pod on dhcp subnet is supported
		return fmt.Errorf("waiting for a realized MAC address for Pod %s/%s", pod.Namespace, pod.Name)
	}
	podAnnotationChanges := make(map[string]string)
	if mac != pod.Annotations[servicecommon.AnnotationPodMAC] {
		podAnnotationChanges[servicecommon.AnnotationPodMAC] = mac
	}
	if attachment := nsxSubnetPortState.Attachment; attachment != nil && attachment.Id != nil &&
		*attachment.Id != pod.Annotations[servicecommon.AnnotationAttachment] {
		podAnnotationChanges[servicecommon.AnnotationAttachment] = *attachment.Id
	}
	if len(podAnnotationChanges) > 0 {
		err := util.UpdateK8sResourceAnnotation(client, ctx, pod, podAnnotationChanges)
		if err != nil {
			log.Error(err, "Failed to update Pod annotation", "Namespace", pod.Namespace, "Name", pod.Name, "pod.UID", pod.UID, "podAnnotationChanges", podAnnotationChanges)
			return err
		}
	}
	return nil
}

func (r *PodReconciler) GetNodeByName(nodeName string) (*model.HostTransportNode, error) {
	return common.GetNodeByName(r.NodeServiceReader, nodeName)
}

// setupWithManager sets up the controller with the Manager.
func (r *PodReconciler) setupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1.Pod{}).
		Owns(&v1alpha1.SubnetPort{}).
		WithEventFilter(PredicateFuncsPod).
		WithEventFilter(common.VPCNamespacePredicate(r.Client)).
		WithOptions(
			controller.Options{
				MaxConcurrentReconciles: common.NumReconcile(),
			}).
		Complete(r)
}

func (r *PodReconciler) RestoreReconcile() error {
	restoreList, err := r.getRestoreList()
	if err != nil {
		err = fmt.Errorf("failed to get Pod restore list: %w", err)
		return err
	}
	var errorList []error
	r.restoreMode = true
	for _, key := range restoreList {
		result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		if err != nil || common.IsReconcileResultRequeue(result) {
			errorList = append(errorList, fmt.Errorf("failed to restore Pod %s, error: %w", key, err))
		}
	}
	if len(errorList) > 0 {
		return fmt.Errorf("errors found in Pod restore: %v", errorList)
	}
	return nil
}

func (r *PodReconciler) getRestoreList() ([]types.NamespacedName, error) {
	nsxPodIDs := r.SubnetPortService.SubnetPortStore.ListIndexFuncValues(servicecommon.TagScopePodUID)
	restoreList := []types.NamespacedName{}
	podList := &v1.PodList{}
	if err := r.Client.List(context.TODO(), podList); err != nil {
		return restoreList, err
	}
	// Read owners once from the API server during restore. A stale index and
	// a missing backend must not route an upgraded Pod through both controllers.
	owned := sets.New[types.UID]()
	if r.APIReader != nil && nsx.PodV2FeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) {
		ports := &v1alpha1.SubnetPortList{}
		if err := r.APIReader.List(context.Background(), ports); err != nil {
			return nil, err
		}
		for i := range ports.Items {
			for _, ref := range ports.Items[i].OwnerReferences {
				if ref.Kind == "Pod" {
					owned.Insert(ref.UID)
				}
			}
		}
	}
	for _, pod := range podList.Items {
		if owned.Has(pod.UID) && !common.PodIsDeleted(&pod) {
			continue
		}
		anno := pod.GetAnnotations()
		// Restore a Pod if it has MAC annotation but no corresponding NSX SubnetPort in cache
		if _, ok := anno[servicecommon.AnnotationPodMAC]; ok && !nsxPodIDs.Has(string(pod.GetUID())) {
			restoreList = append(restoreList, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name})
		}
	}
	return restoreList, nil
}

func (r *PodReconciler) StartController(mgr ctrl.Manager, _ webhook.Server) error {
	if err := r.Start(mgr); err != nil {
		log.Error(err, "failed to create controller", "controller", "Pod")
		return err
	}
	go common.GenericGarbageCollector(make(chan bool), servicecommon.GCInterval, r.CollectGarbage)
	return nil
}

func NewPodReconciler(mgr ctrl.Manager, subnetPortService *subnetport.SubnetPortService, subnetService servicecommon.SubnetServiceProvider, vpcService servicecommon.VPCServiceProvider, nodeService servicecommon.NodeServiceReader) *PodReconciler {
	podPortReconciler := &PodReconciler{
		Client:            mgr.GetClient(),
		APIReader:         mgr.GetAPIReader(),
		Scheme:            mgr.GetScheme(),
		SubnetService:     subnetService,
		SubnetPortService: subnetPortService,
		VPCService:        vpcService,
		NodeServiceReader: nodeService,
		Recorder:          mgr.GetEventRecorderFor("pod-controller"), //nolint:staticcheck // record.EventRecorder; StatusUpdater not on events.EventRecorder yet
	}
	podPortReconciler.StatusUpdater = common.NewStatusUpdater(podPortReconciler.Client, podPortReconciler.SubnetPortService.NSXConfig, podPortReconciler.Recorder, MetricResTypePod, "SubnetPort", "Pod")
	return podPortReconciler
}

// Start setup manager and launch GC
func (r *PodReconciler) Start(mgr ctrl.Manager) error {
	err := r.setupWithManager(mgr)
	if err != nil {
		return err
	}
	return nil
}

// CollectGarbage  collect Pod which has been removed from crd.
func (r *PodReconciler) CollectGarbage(ctx context.Context) error {
	log.Info("pod garbage collector started")
	nsxSubnetPortSet := r.SubnetPortService.ListNSXSubnetPortIDForPod()
	if len(nsxSubnetPortSet) == 0 {
		return nil
	}
	podList := &v1.PodList{}
	err := r.Client.List(ctx, podList)
	if err != nil {
		log.Error(err, "failed to list Pod")
		return err
	}

	PodSet := sets.New[string]()
	for _, pod := range podList.Items {
		if common.PodIsDeleted(&pod) {
			log.Info("Pod is complete, needed to GC NSX SubnetPort", "POD UID", pod.GetUID())
			continue
		}
		subnetPort, err := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(pod.GetUID())
		if err != nil || subnetPort == nil {
			log.Info("Not found existing VpcSubnetPort for Pod", "POD UID", pod.GetUID())
			continue
		}
		PodSet.Insert(*subnetPort.Id)
	}

	var errList []error
	diffSet := nsxSubnetPortSet.Difference(PodSet)
	for elem := range diffSet {
		// Both CR-managed and StatefulSet ports can outlive the Pod in this index.
		store := r.SubnetPortService.SubnetPortStore
		if store != nil && store.Indexer != nil {
			port := store.GetByKey(elem)
			if port == nil || hasSubnetPortCROwner(port) {
				continue
			}
			if common.IsStatefulSetSubnetPort(port) && nsx.StatefulSetPodSubnetPortFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) {
				log.Info("Skipping pod GC for StatefulSet pod subnet port", "NSXSubnetPortID", elem, "statefulset-uid", common.GetStsUID(port))
				continue
			}
		}
		log.Debug("GC collected Pod", "NSXSubnetPortID", elem)
		r.StatusUpdater.IncreaseDeleteTotal()
		err = r.SubnetPortService.DeleteSubnetPortById(elem)
		if err != nil {
			errList = append(errList, err)
			r.StatusUpdater.IncreaseDeleteFailTotal()
		} else {
			r.StatusUpdater.IncreaseDeleteSuccessTotal()
		}
	}
	if len(errList) > 0 {
		return fmt.Errorf("errors found in Pod garbage collection: %s", errList)
	}
	return nil
}

func (r *PodReconciler) getSubnetByPod(pod *v1.Pod, subnetSet *v1alpha1.SubnetSet) (string, error) {
	subnets, err := common.GetNSXSubnetsForSubnetSet(r.Client, subnetSet, r.SubnetService)
	if err != nil {
		return "", err
	}
	return common.GetSubnetByIP(subnets, net.ParseIP(pod.Status.PodIP))
}

// GetSubnetPathForPod also returns the StaticIPAllocationType actually resolved when
// allocating the Subnet (only meaningful when existing is false), so the caller can release
// the same pool capacity it reserved without recomputing it later from state that may no
// longer be available (e.g. if a later step in Reconcile fails).
func (r *PodReconciler) GetSubnetPathForPod(ctx context.Context, pod *v1.Pod) (bool, string, *types.UID, *sync.RWMutex, v1alpha1.IPAddressType, v1alpha1.StaticIPAllocationType, error) {
	var subnetSetLock *sync.RWMutex
	var subnetSetUID *types.UID
	subnetSet, err := common.GetDefaultSubnetSetByNamespace(r.SubnetPortService.Client, pod.Namespace, servicecommon.DefaultPodNetwork)
	if err != nil {
		return false, "", subnetSetUID, subnetSetLock, "", "", err
	}
	// Resolve the interface IP type from the SubnetSet up front so it stays correct on every
	// reconcile, not just the one that first creates the SubnetPort - buildSubnetPort's static
	// allocation matrix depends on this being accurate even for an already-existing port.
	var interfacetype v1alpha1.IPAddressType
	if subnetSet.Spec.IPAddressType != "" {
		interfacetype, err = subnetport.GetDefaultInterfaceIPType(subnetSet.Spec.IPAddressType, subnetSet.Spec.IPAddressType)
		if err != nil {
			return false, "", subnetSetUID, subnetSetLock, "", "", err
		}
	}
	subnetPath := r.SubnetPortService.GetSubnetPathForSubnetPortFromStore(pod.GetUID())
	if len(subnetPath) > 0 {
		log.Debug("NSX SubnetPort had been created, returning the existing NSX Subnet path", "pod.UID", pod.UID, "subnetPath", subnetPath)
		return true, subnetPath, subnetSetUID, subnetSetLock, interfacetype, "", nil
	}

	// Check if this is a StatefulSet pod and we can reuse an existing SubnetPort
	if nsx.StatefulSetPodSubnetPortFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) {
		stsUID := subnetport.GetStatefulSetUID(pod)
		if port := r.SubnetPortService.GetExistingSubnetPortForStatefulSetPod(pod.Name, stsUID); port != nil {
			if port.ParentPath != nil {
				subnetPath = *port.ParentPath
			}
			log.Info("Found existing SubnetPort for StatefulSet pod, forcing old subnet", "podName", pod.Name, "stsUID", stsUID, "subnetPath", subnetPath)
			return true, subnetPath, subnetSetUID, subnetSetLock, interfacetype, "", nil
		}
	}

	log.Info("Got default SubnetSet for Pod, allocating the NSX Subnet", "subnetSet.Name", subnetSet.Name, "subnetSet.UID", subnetSet.UID, "pod.Name", pod.Name, "pod.UID", pod.UID)
	if r.restoreMode {
		// For restore case, Pod will be created on the Subnet with matching CIDR
		if pod.Status.PodIP != "" {
			subnetPath, err = r.getSubnetByPod(pod, subnetSet)
			if err != nil {
				log.Error(err, "Failed to find Subnet for restored Pod", "Pod", pod)
				return false, "", subnetSetUID, subnetSetLock, "", "", err
			}
			log.Debug("NSX SubnetPort will be restored on the existing NSX Subnet", "pod.UID", pod.UID, "subnetPath", subnetPath)
			return true, subnetPath, subnetSetUID, subnetSetLock, interfacetype, "", nil
		}
	}
	// SubnetSet can be created without IPAddressType, we need to wait for the value initialized by subnetset controller
	if subnetSet.Spec.IPAddressType == "" {
		return false, "", subnetSetUID, subnetSetLock, "", "", fmt.Errorf("default Pod SubnetSet IPAddressType is under calculation")
	}
	subnetPath, staticIPAllocationType, subnetSetUID, subnetSetLock, err := common.AllocateSubnetFromSubnetSet(r.Client, r.APIReader, subnetSet, r.VPCService, r.SubnetService, r.SubnetPortService, interfacetype, "", nil, r.SubnetPortService.NSXConfig.NetworkMigrationEnabled())
	if err != nil {
		return false, subnetPath, subnetSetUID, subnetSetLock, interfacetype, staticIPAllocationType, err
	}
	log.Info("Allocated NSX Subnet for Pod", "nsxSubnetPath", subnetPath, "pod.Name", pod.Name, "pod.UID", pod.UID)
	return false, subnetPath, subnetSetUID, subnetSetLock, interfacetype, staticIPAllocationType, nil
}

func (r *PodReconciler) deleteSubnetPortByPodName(ctx context.Context, ns string, name string) error {
	// NamespacedName is a unique identity in store as only one worker can deal with the NamespacedName at a time
	nsxSubnetPorts := r.SubnetPortService.ListSubnetPortByPodName(ns, name)

	for _, nsxSubnetPort := range nsxSubnetPorts {
		skip, err := r.shouldSkipPodPortDeletion(ctx, ns, nsxSubnetPort)
		if err != nil {
			return err
		}
		if skip {
			continue
		}

		// Normal pod or orphaned StatefulSet port: delete the subnet port
		if err := r.SubnetPortService.DeleteSubnetPort(nsxSubnetPort); err != nil {
			return err
		}
	}
	log.Info("Successfully deleted nsxSubnetPort for Pod", "Namespace", ns, "Name", name)
	return nil
}

func hasSubnetPortCROwner(port *model.VpcSubnetPort) bool {
	return nsxutil.FindTag(port.Tags, servicecommon.TagScopeSubnetPortCRUID) != ""
}

func (r *PodReconciler) shouldSkipPodPortDeletion(ctx context.Context, ns string, subnetPort *model.VpcSubnetPort) (bool, error) {
	// A Pod-owned CR also tags its NSX port with the Pod UID and name.
	// Its SubnetPort controller handles deletion even after the Pod disappears.
	if hasSubnetPortCROwner(subnetPort) {
		return true, nil
	}
	if !nsx.StatefulSetPodSubnetPortFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) || !r.isStatefulSetSubnetPort(subnetPort) {
		return false, nil
	}
	portDisplayName := ""
	if subnetPort.DisplayName != nil {
		portDisplayName = *subnetPort.DisplayName
	}
	stsName := nsxutil.FindTag(subnetPort.Tags, servicecommon.TagScopeStatefulSetName)
	stsUID := r.getStsUID(subnetPort)

	// If K8s client is not available or stsName is not tagged, preserve default STS skip behavior
	if r.Client == nil || stsName == "" {
		log.Info("Ignoring subnet port deletion for StatefulSet pod",
			"pod", portDisplayName, "statefulset-uid", stsUID)
		return true, nil
	}

	sts := &appsv1.StatefulSet{}
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: stsName}, sts); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Owning StatefulSet no longer exists in cluster, proceeding with subnet port deletion",
				"pod", portDisplayName, "statefulset-name", stsName, "statefulset-uid", stsUID)
			return false, nil
		}
		log.Error(err, "Failed to get StatefulSet for subnet port check",
			"pod", portDisplayName, "statefulset-name", stsName)
		return false, err
	}

	if stsUID != "" && string(sts.UID) != stsUID {
		log.Info("StatefulSet UID mismatch, original StatefulSet was deleted, proceeding with subnet port deletion",
			"pod", portDisplayName, "currentUID", sts.UID, "portSTSUID", stsUID)
		return false, nil
	}

	if sts.DeletionTimestamp != nil {
		log.Info("Owning StatefulSet is terminating, proceeding with subnet port deletion",
			"pod", portDisplayName, "statefulset-name", stsName, "statefulset-uid", stsUID)
		return false, nil
	}

	log.Info("Ignoring subnet port deletion for StatefulSet pod",
		"pod", portDisplayName, "statefulset-uid", stsUID)
	return true, nil
}

func (r *PodReconciler) isStatefulSetSubnetPort(nsxSubnetPort *model.VpcSubnetPort) bool {
	return r.getStsUID(nsxSubnetPort) != ""
}

func (r *PodReconciler) getStsUID(nsxSubnetPort *model.VpcSubnetPort) string {
	return nsxutil.FindTag(nsxSubnetPort.Tags, servicecommon.TagScopeStatefulSetUID)
}

// PredicateFuncsPod filters out events where pod.Spec.HostNetwork is true
var PredicateFuncsPod = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldPod, okOld := e.ObjectOld.(*v1.Pod)
		newPod, okNew := e.ObjectNew.(*v1.Pod)
		if !okOld || !okNew {
			return true
		}

		if oldPod.Spec.HostNetwork && newPod.Spec.HostNetwork {
			return false
		}
		return true
	},
	CreateFunc: func(e event.CreateEvent) bool {
		pod, ok := e.Object.(*v1.Pod)
		if !ok {
			return true
		}

		if pod.Spec.HostNetwork {
			return false
		}
		return true
	},
	DeleteFunc: func(e event.DeleteEvent) bool { return true },
	GenericFunc: func(e event.GenericEvent) bool {
		return true
	},
}
