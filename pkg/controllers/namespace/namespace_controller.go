/* Copyright © 2023 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package namespace

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apimachineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/metrics"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	_ "github.com/vmware-tanzu/nsx-operator/pkg/nsx/ratelimiter"
	types "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnet"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	log                 = logger.Log
	MetricResTypeSubnet = common.MetricResTypeSubnet
)

// NamespaceReconciler process Namespace create/delete event
// Using vpcservice provider instead of vpc service to prevent
// invoking method that should be exposed to other module.
type NamespaceReconciler struct {
	Client              client.Client
	APIReader           client.Reader
	networkSettings     client.Reader
	Scheme              *apimachineryruntime.Scheme
	NSXConfig           *config.NSXOperatorConfig
	VPCService          types.VPCServiceProvider
	SubnetService       *subnet.SubnetService
	SubnetPortService   types.SubnetPortServiceProvider
	Recorder            record.EventRecorder
	SubnetStatusUpdater common.StatusUpdater
}

func (r *NamespaceReconciler) getDefaultNetworkConfigName() (string, error) {
	nc, err := r.VPCService.GetDefaultNetworkConfig()
	if err != nil {
		return "", fmt.Errorf("default NetworkConfig not found: %w", err)
	}
	return nc.Name, nil
}

func (r *NamespaceReconciler) createNetworkInfoCR(ctx context.Context, obj client.Object, ns string) (*v1alpha1.NetworkInfo, error) {
	networkInfos := &v1alpha1.NetworkInfoList{}
	if err := r.Client.List(ctx, networkInfos, client.InNamespace(ns)); err != nil {
		return nil, fmt.Errorf("failed to list NetworkInfo CRs: %w", err)
	}

	if len(networkInfos.Items) > 0 {
		// if there is already one networkInfo, return this networkInfo
		log.Info("NetworkInfo already exists", "NetworkInfo", networkInfos.Items[0].Name, "Namespace", ns)
		// In rare case, k8s may return error even if the NetworkInfo CR creation succeeds.
		// In this case, we need to clear the error annotation on k8s ns when NetworkInfo CR exists.
		changes := map[string]string{common.AnnotationNamespaceVPCError: ""}
		err := util.UpdateK8sResourceAnnotation(r.Client, ctx, obj, changes)
		if err != nil {
			log.Error(err, "Failed to cleanup k8s ns annotation to remove VPC error", "Namespace", ns)
			return nil, err
		}
		return &networkInfos.Items[0], nil
	}

	// create networkInfo cr with existing vpc network config
	networkInfoCR := &v1alpha1.NetworkInfo{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ns,
			Namespace: ns,
		},
		VPCs: []v1alpha1.VPCState{},
	}
	if err := r.Client.Create(ctx, networkInfoCR); err != nil {
		r.namespaceError(ctx, obj, "failed to create NetworkInfo CR", err)
		// If create NetworkInfo CR failed, put Namespace create event back to queue.
		return nil, err
	}

	changes := map[string]string{common.AnnotationNamespaceVPCError: ""}
	err := util.UpdateK8sResourceAnnotation(r.Client, ctx, obj, changes)
	if err != nil {
		log.Error(err, "Failed to cleanup k8s ns annotation to remove VPC error", "Namespace", networkInfoCR.Namespace)
		return nil, err
	}

	log.Info("Created NetworkInfo CR", "NetworkInfo", networkInfoCR.Name, "Namespace", networkInfoCR.Namespace)
	return networkInfoCR, nil
}

func getDefaultAccessMode(name string) v1alpha1.AccessMode {
	switch name {
	case types.DefaultVMSubnetSet:
		return v1alpha1.AccessMode(v1alpha1.AccessModePrivate)
	case types.DefaultPodSubnetSet:
		return v1alpha1.AccessMode(v1alpha1.AccessModeProject)
	default:
		return ""
	}
}

func (r *NamespaceReconciler) getSystemNsDefaultSize() int {
	defaultSubnetSize := util.MinSubnetSizeV90
	if r.SubnetService.NSXClient.NSXCheckVersion(nsx.SubnetMinimalSize8) {
		defaultSubnetSize = util.MinSubnetSizeV91
	}
	return defaultSubnetSize
}

func (r *NamespaceReconciler) getVMPodSubnet(sharedSubnet []v1alpha1.SharedSubnet) (bool, bool) {
	var vmSubnets bool
	var podSubnets bool
	for _, subnet := range sharedSubnet {
		if subnet.VMDefault {
			vmSubnets = true
		}
		if subnet.PodDefault {
			podSubnets = true
		}
	}
	return vmSubnets, podSubnets
}

func getDefaultSubnetsets(namespaceType common.NameSpaceType) map[string]string {
	defaultSubnetSets := make(map[string]string)
	switch namespaceType {
	case common.SystemNs:
		defaultSubnetSets[types.DefaultVMSubnetSet] = types.DefaultVMNetwork
	case common.SVServiceNs:
		defaultSubnetSets[types.DefaultPodSubnetSet] = types.DefaultPodNetwork
	}
	return defaultSubnetSets
}

// createDefaultSubnetSet only create default subnetset for system Namespace or SVService Namespace
func (r *NamespaceReconciler) createDefaultSubnetSet(ctx context.Context, ns string, nc *v1alpha1.VPCNetworkConfiguration, namespaceType common.NameSpaceType, networkStack v1alpha1.NetworkStackType, migrated bool) error {
	defaultSubnetSets := getDefaultSubnetsets(namespaceType)
	if migrated {
		// A shared target will be materialized by syncSharedSubnets below.
		vmShared, podShared := r.getVMPodSubnet(nc.Spec.Subnets)
		if vmShared {
			delete(defaultSubnetSets, types.DefaultVMSubnetSet)
		}
		if podShared {
			delete(defaultSubnetSets, types.DefaultPodSubnetSet)
		}
	}
	ipFamily := r.NSXConfig.K8sConfig.GetIPAddressType()
	for name, subnetSetType := range defaultSubnetSets {
		if err := retry.OnError(retry.DefaultRetry, func(err error) bool {
			return err != nil
		}, func() error {
			oldObj, err := common.ListDefaultSubnetSet(ctx, r.Client, ns, subnetSetType)
			if err != nil {
				return err
			}
			if oldObj != nil {
				log.Debug("Default SubnetSet already exists", "Namespace", ns, "Name", name)
				return nil
			}
			accessMode := v1alpha1.AccessMode(v1alpha1.AccessModePublic)
			if networkStack == v1alpha1.FullStackVPC {
				accessMode = getDefaultAccessMode(name)
			}
			spec := v1alpha1.SubnetSetSpec{AccessMode: accessMode}
			if util.IPAddressTypeIncludesIPv4(ipFamily) {
				spec.IPv4SubnetSize = nc.Spec.DefaultSubnetSize
				if namespaceType == common.SystemNs {
					spec.IPv4SubnetSize = r.getSystemNsDefaultSize()
				}
			}
			if util.IPAddressTypeIncludesIPv6(ipFamily) {
				spec.IPv6PrefixLength = nc.Spec.DefaultIPv6PrefixLength
			}
			spec.IPAddressType = ipFamily
			obj := &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      name,
					Labels:    map[string]string{types.LabelDefaultNetwork: subnetSetType},
				},
				Spec: spec,
			}
			// set the label for backward compatibility
			switch subnetSetType {
			case types.DefaultPodNetwork:
				obj.Labels[types.LabelDefaultSubnetSet] = types.LabelDefaultPodSubnetSet
			case types.DefaultVMNetwork:
				obj.Labels[types.LabelDefaultSubnetSet] = types.LabelDefaultVMSubnetSet
			}
			return r.Client.Create(ctx, obj)
		}); err != nil {
			log.Error(err, "Failed to create SubnetSet", "Namespace", ns, "Name", name)
			return err
		}
	}
	return nil
}

func (r *NamespaceReconciler) deleteDefaultSubnetSet(ns string) error {
	subnetSets := []string{types.DefaultVMSubnetSet, types.DefaultPodSubnetSet}

	for _, name := range subnetSets {
		err := retry.OnError(retry.DefaultRetry, func(err error) bool { return err != nil }, func() error {
			obj := &v1alpha1.SubnetSet{}
			if err := r.Client.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, obj); err != nil {
				return client.IgnoreNotFound(err)
			}
			log.Info("Delete default SubnetSet", "Namespace", ns, "Name", name)
			return r.Client.Delete(context.Background(), obj)
		})

		if err != nil {
			log.Error(err, "Failed to delete SubnetSet", "Namespace", ns, "Name", name)
			return err
		}
	}
	return nil
}

func (r *NamespaceReconciler) namespaceError(ctx context.Context, k8sObj client.Object, msg string, err error) {
	logErr := util.If(err == nil, errors.New(msg), err).(error)
	log.Error(logErr, msg)
	changes := map[string]string{common.AnnotationNamespaceVPCError: msg}
	util.UpdateK8sResourceAnnotation(r.Client, ctx, k8sObj, changes)
}

/*
	VPC creation strategy:

We suppose Namespace should have following annotations:
  - "nsx.vmware.com/shared_vpc_namespace": "<Namespace Name>"
    If the Namespace contains this annotation, first check if the Namespace in annotation is the same as
    the one in Namespace event, if yes, create an infra VPC for it. if	not, skip the whole Namespace event as the infra
    VPC will be created its corresponding Namespace creation event.
  - "nsx.vmware.com/vpc_network_config":"<Supervisor ID>"
    If Namespace does not contain "nsx.vmware.com/shared_vpc_namespace" annotation. Use this annotation to handle VPC creation.
    VPC will locate the network config with the CR name, and create VPC using its config.
  - If the Namespace do not have either of the annotation above, then we believe it is using default VPC, try to search
    default VPC in network config CR store. The default VPC network config CR's name is "default".
*/
func (r *NamespaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	startTime := time.Now()
	defer func() {
		log.Info("Finished reconciling Namespace", "Namespace", req.NamespacedName, "duration(ms)", time.Since(startTime).Milliseconds())
	}()
	metrics.CounterInc(r.NSXConfig, metrics.ControllerSyncTotal, common.MetricResTypeNamespace)

	obj := &v1.Namespace{}
	if err := r.Client.Get(ctx, req.NamespacedName, obj); err != nil {
		log.Error(err, "Unable to fetch Namespace", "Namespace", req.NamespacedName)
		return common.ResultNormal, client.IgnoreNotFound(err)
	}

	ns := obj.GetName()

	// Only process VPC namespaces.  Migration destination is VPC strictly, so a non-VPC
	// namespace never carries VPC infra and can safely be skipped on create and update.
	// However, for delete events, we always process them to ensure cleanup
	// even if the VPC annotation was removed prior to namespace deletion.
	if !config.IsVPCNamespace(obj) && obj.ObjectMeta.DeletionTimestamp.IsZero() {
		log.Info("Skipping Namespace: not a VPC namespace", "Namespace", ns)
		return common.ResultNormal, nil
	}

	// processing create/update event
	if obj.ObjectMeta.DeletionTimestamp.IsZero() {
		metrics.CounterInc(r.NSXConfig, metrics.ControllerUpdateTotal, common.MetricResTypeNamespace)
		log.Info("Start processing Namespace create/update event", "Namespace", ns)

		phase, migrated, err := common.NamespaceVPCNetworking(ctx, r.networkSettings, obj)
		if err != nil || phase == common.VPCNetworkingDisabled {
			return common.ResultNormal, err
		}
		ncName, err := r.VPCService.GetNetworkconfigNameFromNS(ctx, ns)
		if err != nil {
			log.Error(err, "Failed to get NetworkConfig name", "Namespace", ns)
			return common.ResultRequeueAfter10sec, nil
		}

		nc, ncExist, err := r.VPCService.GetVPCNetworkConfig(ncName)
		if err != nil {
			log.Error(err, "Failed to get NetworkConfig", "Namespace", ncName)
			return common.ResultRequeue, nil
		}
		if !ncExist {
			message := fmt.Sprintf("missing NetworkConfig %s for Namespace %s", ncName, ns)
			r.namespaceError(ctx, obj, message, nil)
			return common.ResultRequeueAfter10sec, errors.New(message)
		}
		if phase == common.VPCNetworkingBootstrap && !common.NeedsVPCBootstrap(obj, nc) {
			return common.ResultNormal, nil
		}
		if migrated {
			if err := common.ValidateCutoverConfig(obj, nc); err != nil {
				r.namespaceError(ctx, obj, err.Error(), err)
				return common.ResultRequeueAfter10sec, err
			}
		}
		if err = r.VPCService.ValidateNetworkConfig(nc); err != nil {
			// if network config is not valid, no need to retry, skip processing
			message := fmt.Sprintf("invalid NetworkConfig %s for Namespace %s, error: %v", ncName, ns, err)
			r.namespaceError(ctx, obj, message, nil)
			return common.ResultRequeueAfter10sec, errors.New(message)
		}

		if _, err := r.createNetworkInfoCR(ctx, obj, ns); err != nil {
			return common.ResultRequeueAfter10sec, err
		}
		if phase == common.VPCNetworkingBootstrap {
			return common.ResultNormal, nil
		}
		networkStack, err := r.VPCService.GetNetworkStackFromNC(nc)
		if err != nil {
			log.Error(err, "Failed to get Network Stack from VPCNetworkConfiguration", "VPCNetworkConfiguration", nc.Name)
			return common.ResultNormal, err
		}
		namespaceType := common.GetNamespaceType(obj, nc)

		// create default SubnetSet for system Namespace or SVService Namespace
		if err := r.createDefaultSubnetSet(ctx, ns, nc, namespaceType, networkStack, migrated); err != nil {
			return common.ResultNormal, err
		}

		// Sync shared subnets, look into shared subnets in vpcnetworkconfigurations,
		// for new shared subnets, create Subnet CRs,
		// for deleted shared subnets, delete Subnet CRs
		if err := r.syncSharedSubnets(ctx, ns, nc); err != nil {
			log.Error(err, "Failed to sync shared Subnets", "Namespace", ns)
			return common.ResultRequeue, err
		}

		return common.ResultNormal, nil
	} else {
		metrics.CounterInc(r.NSXConfig, metrics.ControllerDeleteTotal, common.MetricResTypeNamespace)
		// actively delete default SubnetSet, so that SubnetSet webhook can admit the delete request
		if err := r.deleteDefaultSubnetSet(ns); err != nil {
			return common.ResultRequeueAfter10sec, err
		}
		// delete all shared Subnet so that Subnet webhook can permit the delete request
		if err := r.deleteAllSharedSubnets(ctx, ns); err != nil {
			return common.ResultRequeueAfter10sec, err
		}
		return common.ResultNormal, nil
	}
}

func (r *NamespaceReconciler) setupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&v1.Namespace{}).
		WithOptions(
			controller.Options{
				MaxConcurrentReconciles: common.NumReconcile(),
			}).
		Watches(
			&v1alpha1.VPCNetworkConfiguration{},
			&EnqueueRequestForVPCNetworkConfiguration{Reconciler: r},
			builder.WithPredicates(PredicateFuncsVPCNetworkConfig),
		)
	var err error
	r.networkSettings, err = common.WatchNetworkSettings(mgr, b, func(_ context.Context, obj client.Object) []ctrl.Request {
		return []ctrl.Request{{NamespacedName: client.ObjectKey{Name: obj.GetNamespace()}}}
	})
	if err != nil {
		return err
	}
	if r.networkSettings != nil {
		onDelete := handler.Funcs{DeleteFunc: func(_ context.Context, e event.DeleteEvent, q ReconcileQueue) {
			if ss, ok := e.Object.(*v1alpha1.SubnetSet); ok && !common.IsDefaultSubnetSet(ss) {
				return
			}
			q.Add(ctrl.Request{NamespacedName: client.ObjectKey{Name: e.Object.GetNamespace()}})
		}}
		b.Watches(&v1alpha1.SubnetSet{}, onDelete).Watches(&v1alpha1.NetworkInfo{}, onDelete)
	}
	return b.Complete(r)
}

// Start setup manager and launch GC
func (r *NamespaceReconciler) Start(mgr ctrl.Manager) error {
	return r.setupWithManager(mgr)
}

func (r *NamespaceReconciler) RestoreReconcile() error {
	return nil
}

func (r *NamespaceReconciler) CollectGarbage(_ context.Context) error {
	return nil
}

func (r *NamespaceReconciler) StartController(mgr ctrl.Manager, _ webhook.Server) error {
	if err := r.Start(mgr); err != nil {
		log.Error(err, "Failed to create namespace controller", "controller", "Namespace")
		return err
	}
	return nil
}

func NewNamespaceReconciler(mgr ctrl.Manager, cf *config.NSXOperatorConfig, vpcService types.VPCServiceProvider,
	subnetService *subnet.SubnetService, subnetportService types.SubnetPortServiceProvider) *NamespaceReconciler {
	nsReconciler := &NamespaceReconciler{
		Client:            mgr.GetClient(),
		APIReader:         mgr.GetAPIReader(),
		Scheme:            mgr.GetScheme(),
		NSXConfig:         cf,
		VPCService:        vpcService,
		SubnetService:     subnetService,
		SubnetPortService: subnetportService,
		Recorder:          mgr.GetEventRecorderFor("namespace-controller"), //nolint:staticcheck // record.EventRecorder; StatusUpdater not on events.EventRecorder yet
	}
	nsReconciler.SubnetStatusUpdater = common.NewStatusUpdater(nsReconciler.Client, nsReconciler.SubnetService.NSXConfig, nsReconciler.Recorder, MetricResTypeSubnet, "Subnet", "Subnet")
	return nsReconciler
}
