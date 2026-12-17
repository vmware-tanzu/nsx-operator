/* Copyright © 2023 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package subnetport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	vmv1alpha1 "github.com/vmware-tanzu/vm-operator/api/v1alpha1"
	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apimachineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/ratelimiter"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnet"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

const resourceTypeAddressBinding = "AddressBinding"

const subnetPortReuseTargetIndexKey = "subnetport.reuseTarget"

const podNICReconfigurationPending = "PodNICReconfigurationPending"

var (
	log                     = logger.Log
	MetricResTypeSubnetPort = common.MetricResTypeSubnetPort
)

var (
	vmOrInterfaceNotFoundError                  = fmt.Errorf("VM or interface not found")    //nolint:staticcheck // ST1012: renaming would change variable names referenced in tests
	subnetPortRealizationError                  = fmt.Errorf("SubnetPort realization error") //nolint:staticcheck // ST1012: renaming would change variable names referenced in tests
	multipleInterfaceFoundError                 = fmt.Errorf("multiple interfaces found")    //nolint:staticcheck // ST1012: renaming would change variable names referenced in tests
	errorAddressBindingIPv6NotSupported         = fmt.Errorf("address binding is not supported for IPv6")
	errorAddressBindingPublicSubnetNotSupported = fmt.Errorf("address binding is not supported for public subnet")
)

// SubnetPortReconciler reconciles a SubnetPort object
type SubnetPortReconciler struct {
	client.Client
	APIReader                  client.Reader
	Scheme                     *apimachineryruntime.Scheme
	SubnetPortService          *subnetport.SubnetPortService
	SubnetService              servicecommon.SubnetServiceProvider
	VPCService                 servicecommon.VPCServiceProvider
	IpAddressAllocationService servicecommon.IPAddressAllocationServiceProvider
	NodeServiceReader          servicecommon.NodeServiceReader
	Recorder                   record.EventRecorder
	StatusUpdater              common.StatusUpdater
	restoreMode                bool
	vksVMWebhookFailed         bool
	// cpVM takeover can change the owner of a port shared by different CR workqueue keys.
	// Hold this across ownership checks, NSX mutations, and store/status updates.
	// Ordinary reconciles share the lock; cpVM reconciles and deletion/GC are exclusive.
	portOwnershipMutex sync.RWMutex
}

// +kubebuilder:rbac:groups=nsx.vmware.com,resources=subnetports,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=nsx.vmware.com,resources=subnetports/status,verbs=get;update;patch
func (r *SubnetPortReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log.Info("Reconciling SubnetPort CR", "SubnetPort", req.NamespacedName)
	startTime := time.Now()
	defer func() {
		log.Info("Finished reconciling SubnetPort", "SubnetPort", req.NamespacedName, "duration", time.Since(startTime))
	}()

	r.StatusUpdater.IncreaseSyncTotal()

	reader := client.Reader(r.Client)
	if r.restoreMode && r.APIReader != nil {
		// Pod restore may have just created this CR; the informer can still lag.
		reader = r.APIReader
	}
	subnetPort := &v1alpha1.SubnetPort{}
	if err := reader.Get(ctx, req.NamespacedName, subnetPort); err != nil {
		if apierrors.IsNotFound(err) {
			if err := r.deleteSubnetPortByName(ctx, req.Namespace, req.Name); err != nil {
				r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
				return common.ResultRequeue, err
			}
			r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
			return common.ResultNormal, nil
		}
		log.Error(err, "Unable to fetch SubnetPort CR", "SubnetPort", req.NamespacedName)
		return common.ResultRequeue, err
	}
	if util.IsCPVM(subnetPort.Labels) {
		r.portOwnershipMutex.Lock()
		defer r.portOwnershipMutex.Unlock()
	} else {
		r.portOwnershipMutex.RLock()
		defer r.portOwnershipMutex.RUnlock()
	}

	if subnetPort.ObjectMeta.DeletionTimestamp.IsZero() {
		// Predicates retain events on lookup errors. Recheck the current provider
		// before allocating capacity, updating CRs or writing a backend port.
		if config.IsPerNamespaceProvidersSupported() && r.SubnetPortService.NSXConfig.NetworkMigrationEnabled() {
			namespace := &v1.Namespace{}
			if err := reader.Get(ctx, types.NamespacedName{Name: req.Namespace}, namespace); err != nil {
				return common.ResultRequeue, err
			}
			allowed, err := common.IsVPCNamespaceOrShared(ctx, reader, namespace)
			if err != nil {
				return common.ResultRequeue, err
			}
			if !allowed {
				return common.ResultNormal, nil
			}
		}
		r.StatusUpdater.IncreaseUpdateTotal()

		// A restored NSX backup may lack the port or contain a different
		// attachment. Reconcile it before retrying a pending notification.
		pending := hasPendingPodNICReconfiguration(&subnetPort.Status)
		if pending && !r.restoreMode {
			return r.finishPodNICReconfiguration(ctx, subnetPort)
		}
		pod, err := common.GetPodForSubnetPort(ctx, reader, subnetPort)
		if err != nil {
			r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "Failed to get owner Pod", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
			return common.ResultNormal, err
		}
		if pod != nil && (common.PodIsDeleted(pod) || !pod.DeletionTimestamp.IsZero()) {
			log.Info("Owner Pod is terminal or terminating, skipping SubnetPort creation or update", "SubnetPort", req.NamespacedName)
			return common.ResultNormal, nil
		}
		isPodPort := pod != nil && nsx.PodV2FeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig)
		// A failed restore can leave the recreated CR empty while the Pod
		// still carries the addresses in use by its guest.
		hasPodNetwork := isPodPort && pod.Annotations[servicecommon.AnnotationPodMAC] != "" &&
			(pod.Status.PodIP != "" || len(pod.Status.PodIPs) > 0)
		useSavedPodStatus := (r.restoreMode && pod != nil) || hasPodNetwork
		if useSavedPodStatus {
			restored, err := restoreSubnetPortStatusFromPod(subnetPort, pod)
			if err != nil {
				return common.ResultNormal, err
			}
			if r.restoreMode && !restored {
				if pending {
					return common.ResultNormal, fmt.Errorf("missing network state for Pod SubnetPort %s with a pending notification", req.NamespacedName)
				}
				return common.ResultNormal, nil
			}
		}

		// Keep the source CR superseded if its destination has taken over or has been recreated
		// (e.g. during cpVM migration or after restore where attachment IDs diverge).
		// If supersession lookup fails, propagate the error to requeue and prevent allocation of retired backend resources.
		if r.isSupportReusePortEnabled() && util.IsCPVM(subnetPort.Labels) {
			if isSuperseded, err := r.isPortSuperseded(ctx, subnetPort, nil); err != nil {
				log.Error(err, "failed to check supersession for SubnetPort, requeuing", "SubnetPort", req.NamespacedName)
				return common.ResultRequeue, err
			} else if isSuperseded {
				log.Info("SubnetPort's port has been reused or superseded by another SubnetPort CR, skipping reconciliation",
					"SubnetPort", req.NamespacedName, "UID", subnetPort.UID)
				return common.ResultNormal, nil
			}
		}
		old_status := subnetPort.Status.DeepCopy()

		var isExisting bool
		var isParentResourceTerminating bool
		var nsxSubnetPath string
		var subnetSetUID *types.UID
		var subnetSetLock *sync.RWMutex
		var interfaceIPType v1alpha1.IPAddressType
		var staticIPAllocationType v1alpha1.StaticIPAllocationType
		var isReusedPort bool
		var reusedPort *model.VpcSubnetPort
		allocationBindings := subnetPort.Spec.AddressBindings

		existingSubnetPort, _ := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(subnetPort.GetUID())
		// Supervisor 2.0 cpVM port reuse:
		// When migrating control plane VMs (e.g. kube-system cpVM to a tenant VPC namespace),
		// the destination SubnetPort CR carries AnnotationReusePort referencing "<source-namespace>/<source-name>".
		// Instead of creating a new NSX SubnetPort and allocating a new IP/MAC, the existing NSX SubnetPort
		// is reused with its IP address, MAC address, attachment ID, and logical switch preserved.
		if r.isSupportReusePortEnabled() && util.IsCPVM(subnetPort.Labels) {
			if reusePort, ok := subnetPort.Annotations[servicecommon.AnnotationReusePort]; ok {
				oldNs, oldName, parseErr := util.ParseReusePortAnnotation(reusePort)
				if parseErr != nil {
					r.StatusUpdater.UpdateFail(ctx, subnetPort, parseErr, "Invalid reuse-port annotation", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
					return common.ResultNormal, parseErr
				}
				if oldNs == subnetPort.Namespace && oldName == subnetPort.Name {
					err := fmt.Errorf("reuse-port cannot reference the same SubnetPort")
					r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "Invalid reuse-port source", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
					return common.ResultNormal, err
				}
				if existingSubnetPort != nil {
					reusedPort = existingSubnetPort
				} else {
					existingPorts := r.SubnetPortService.ListVMSubnetPortByName(oldNs, oldName)
					if len(existingPorts) == 0 || existingPorts[0] == nil || existingPorts[0].Id == nil || *existingPorts[0].Id == "" ||
						existingPorts[0].ParentPath == nil || *existingPorts[0].ParentPath == "" {
						if r.restoreMode && len(subnetPort.Status.NetworkInterfaceConfig.IPAddresses) > 0 && subnetPort.Status.NetworkInterfaceConfig.IPAddresses[0].Gateway != "" {
							log.Info("Reused port not found in store in restore mode, falling through to normal status-based restoration",
								"SubnetPort", req.NamespacedName, "reusePort", reusePort)
						} else {
							err = fmt.Errorf("reused port %s not found", reusePort)
							r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "Reused port not found", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
							return common.ResultRequeue, err
						}
					} else {
						if err := r.validateReuseSource(ctx, types.NamespacedName{Namespace: oldNs, Name: oldName}, existingPorts); err != nil {
							r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "Invalid reuse-port source", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
							return common.ResultRequeue, err
						}
						reusedPort = existingPorts[0]
					}
				}
				if reusedPort != nil {
					nsxSubnetPath = *reusedPort.ParentPath
					isReusedPort = true
					log.Info("NSX SubnetPort will be reused on the existing NSX Subnet, its tags and display name will be updated with the new SubnetPort CR metadata",
						"SubnetPort", req.NamespacedName, "UID", subnetPort.UID,
						"reusePort", reusePort, "subnetPath", nsxSubnetPath, "reusedPortID", *reusedPort.Id)
				}
			} else {
				// Rollback and disaster restore recovery:
				if candidatePort, reclaimErr := r.reclaimOrphanedPort(ctx, subnetPort); reclaimErr != nil {
					return common.ResultRequeue, reclaimErr
				} else if candidatePort != nil {
					reusedPort = candidatePort
					nsxSubnetPath = *candidatePort.ParentPath
					isReusedPort = true
				}
			}
		} else if reusePort, ok := subnetPort.Annotations[servicecommon.AnnotationReusePort]; ok {
			if !r.isSupportReusePortEnabled() {
				log.Info("SubnetPort has reuse-port annotation but support_reuse_port is disabled, falling back to port creation",
					"SubnetPort", req.NamespacedName, "reusePort", reusePort)
			} else if !util.IsCPVM(subnetPort.Labels) {
				log.Info("SubnetPort has reuse-port annotation but is not a cpVM SubnetPort, ignoring reuse-port",
					"SubnetPort", req.NamespacedName)
			}
		}
		if !isReusedPort {
			allocationPort := subnetPort
			if !r.restoreMode && isPodPort && existingSubnetPort == nil && subnetPort.Status.NetworkInterfaceConfig.MACAddress != "" && r.SubnetPortService.NSXConfig.NetworkMigrationEnabled() {
				// The migration allocator checks membership, ownership and capacity
				// for these exact addresses. Keep this request out of the CR spec.
				if bindings := subnetport.SavedPortAddressBindings(subnetPort.Status.NetworkInterfaceConfig); len(bindings) > 0 {
					allocationPort = subnetPort.DeepCopy()
					allocationPort.Spec.AddressBindings = bindings
					allocationBindings = bindings
				}
			}
			isExisting, isParentResourceTerminating, nsxSubnetPath, subnetSetUID, subnetSetLock, interfaceIPType, staticIPAllocationType, err = r.CheckAndGetSubnetPathForSubnetPort(ctx, allocationPort)
			if subnetSetLock != nil {
				defer common.RUnlockSubnetSet(*subnetSetUID, subnetSetLock)
			}
			if isParentResourceTerminating {
				err = errors.New("parent resource is terminating, SubnetPort cannot be created")
				r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
				return common.ResultNormal, err
			}
			if err != nil {
				r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "Failed to get NSX resource path from Subnet", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
				return common.ResultRequeue, err
			}
			if isExisting {
				staticIPAllocationType = ""
				allocationBindings = subnetPort.Spec.AddressBindings
			} else {
				// Later API updates may replace spec. Release the pool and bindings used for the reservation.
				defer r.SubnetPortService.ReleasePortInSubnet(nsxSubnetPath, interfaceIPType, staticIPAllocationType, slices.Clone(allocationBindings))
			}
		}

		var labels *map[string]string
		isVmSubnetPort := true
		var vm *vmv1alpha1.VirtualMachine
		var nicName string
		var contextID string

		if pod != nil {
			isVmSubnetPort = false
			labels = &pod.Labels
			var errResolve error
			contextID, errResolve = r.resolvePodTransportNode(subnetPort, pod, req.NamespacedName)
			if errResolve != nil {
				r.StatusUpdater.UpdateFail(ctx, subnetPort, errResolve, "Failed to resolve Pod's transport node", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
				return common.ResultNormal, errResolve
			}
		} else {
			var getVMErr error
			vm, nicName, getVMErr = r.getVirtualMachine(ctx, subnetPort, r.restoreMode)
			if getVMErr != nil {
				r.StatusUpdater.UpdateFail(ctx, subnetPort, getVMErr, "Failed to get labels from VirtualMachine", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
				return common.ResultRequeue, getVMErr
			}
			if vm != nil {
				if r.restoreMode && !nsx.RestoreVifFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) {
					// In restore mode, admission webhooks on VirtualMachine (e.g. vmware-system-tkg-webhook-service)
					// may fail if cpvm network is not yet restored. The webhook only targets cluster VMs
					// with the 'cluster.x-k8s.io/cluster-name' label. Probe webhook readiness via dry-run
					// before port realization to avoid failures when updating reconfigure-nic annotations later.
					if hasVksClusterNameLabel(vm) {
						if r.vksVMWebhookFailed {
							log.Error(nil, "VirtualMachine admission webhook is not ready for cluster VM", "Namespace", subnetPort.Namespace, "SubnetPort", subnetPort.Name, "VM", vm.Name)
							err := fmt.Errorf("VirtualMachine admission webhook is not ready")
							r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "VirtualMachine admission webhook is not ready", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
							return common.ResultRequeue, err
						}
						if err := r.checkVMWebhookReady(ctx, vm, nicName); err != nil {
							r.vksVMWebhookFailed = true
							r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "VirtualMachine admission webhook is not ready", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
							return common.ResultRequeue, err
						}
					}
				}
				labels = &vm.Labels
			}
			if value, exists := subnetPort.Labels[servicecommon.LabelImageFetcher]; exists && value == "true" {
				isVmSubnetPort = false
				if labels == nil {
					labels = &map[string]string{}
				}
				(*labels)[servicecommon.LabelImageFetcher] = "true"
			}
		}
		inSharedSubnet, err := common.IsSharedSubnetPath(ctx, r.Client, nsxSubnetPath, req.Namespace)
		if err != nil {
			log.Error(err, "Failed to check if the Subnet is a shared Subnet", "path", nsxSubnetPath)
			return common.ResultNormal, err
		}
		nsxSubnet, err := r.SubnetService.GetSubnetByPath(nsxSubnetPath, inSharedSubnet)
		if err != nil {
			if isSubnetNotFound(err, inSharedSubnet) {
				log.Info("Previous NSX Subnet is not found, deleting the stale SubnetPort", "subnetPort.UID", subnetPort.UID, "nsxSubnetPath", nsxSubnetPath)
				if e := r.SubnetPortService.DeletePortByUID(subnetPort.GetUID()); e != nil {
					log.Error(e, "Failed to delete the stale SubnetPort", "subnetPort.UID", subnetPort.UID)
					err = errors.Join(err, e)
				}
			} else {
				log.Warn("Failed to get Subnet by path due to an error other than not found, skipping deleting SubnetPort", "path", nsxSubnetPath, "err", err)
			}
			r.StatusUpdater.UpdateFail(ctx, subnetPort, err, fmt.Sprintf("Failed to get Subnet by path: %s", nsxSubnetPath), r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, false)
			return common.ResultRequeue, err
		}
		isPublicSubnet := nsxSubnet != nil && nsxSubnet.AccessMode != nil && strings.EqualFold(*nsxSubnet.AccessMode, model.VpcSubnet_ACCESS_MODE_PUBLIC)
		// If SubnetPort is created before VM creation, VM Operator will update the SubnetPort for owner references
		// Under certain race conditions, the backfilled InterfaceIPType and StaticIPAllocationType in SubnetPort spec may be overwritten by the VM Operator
		// If the NSX SubnetPort is created, interfaceIPType here will be empty. The correct interfaceIPType shall be generated based on parent Subnet/SubnetSet CR IPAddressType
		if interfaceIPType == "" {
			parentIPAddressType, err := r.getParentIPAddressTypeFromCR(ctx, subnetPort)
			if err != nil {
				return common.ResultNormal, err
			}
			interfaceIPType, err = subnetport.GetDefaultInterfaceIPType(subnetPort.Spec.InterfaceIPType, parentIPAddressType)
			if err != nil {
				return common.ResultNormal, err
			}
		}
		err = r.updateSubnetPortIPType(ctx, subnetPort, interfaceIPType, nsxSubnet, staticIPAllocationType, allocationBindings)
		if err != nil {
			return common.ResultNormal, err
		}
		if useSavedPodStatus {
			// Updating spec returns the server's status, which is still empty for a
			// newly recreated CR. Keep the original network data for the NSX restore.
			subnetPort.Status = *old_status.DeepCopy()
		}
		segmentPath, isSegmentTracking := r.SubnetPortService.GetSegmentTrackingPath(nsxSubnet)
		var raDeactivated bool
		var dnsResolverIPs []string
		if !isSegmentTracking {
			raDeactivated, dnsResolverIPs, err = r.VPCService.GetSubnetPortVPCConfigByVPCPath(nsxSubnetPath)
			if err != nil {
				log.Error(err, "Failed to get VPC configuration (RA mode and DNS resolver IPs) for SubnetPort", "SubnetPort", subnetPort, "nsxSubnetPath", nsxSubnetPath)
				r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "Failed to get VPC configuration (RA mode and DNS resolver IPs) for SubnetPort", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, isPublicSubnet)
				return common.ResultNormal, err
			}
		}
		if !subnetPortSupportsDNS(subnetPort) {
			dnsResolverIPs = nil
		} else if old_status.Attachment.ID != "" {
			// The attachment ID was already present in persisted status. Keep the
			// resolver list stable instead of backfilling or refreshing it later.
			dnsResolverIPs = slices.Clone(old_status.NetworkInterfaceConfig.DNSResolverIPs)
		} else {
			dnsResolverIPs = filterDNSResolverIPsByIPType(dnsResolverIPs, interfaceIPType)
		}

		return r.reconcileSubnetPort(ctx, req, subnetPort, old_status, nsxSubnet, nsxSubnetPath, segmentPath, isSegmentTracking, labels, isVmSubnetPort, interfaceIPType, vm, nicName, raDeactivated, dnsResolverIPs, isPublicSubnet, contextID, pod, reader, reusedPort)
	} else {
		r.StatusUpdater.IncreaseDeleteTotal()
		if r.isSupportReusePortEnabled() && util.IsCPVM(subnetPort.Labels) {
			// If supersession lookup fails, propagate the error to requeue and avoid premature or unsafe deletion.
			if isSuperseded, err := r.isPortSuperseded(ctx, subnetPort, nil); err != nil {
				log.Error(err, "failed to check supersession for SubnetPort deletion, requeuing", "SubnetPort", req.NamespacedName)
				return common.ResultRequeue, err
			} else if isSuperseded {
				log.Info("SubnetPort's port has been reused or superseded by another SubnetPort CR, skipping NSX port deletion",
					"SubnetPort", req.NamespacedName, "UID", subnetPort.UID)
				r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
				return common.ResultNormal, nil
			}
		}
		vpcSubnetPort, err := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(subnetPort.GetUID())
		if err != nil {
			r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
			setAddressBindingStatusBySubnetPort(r.Client, ctx, subnetPort, r.SubnetPortService, metav1.Now(), subnetPortRealizationError, false)
			return common.ResultRequeue, err
		}
		if vpcSubnetPort != nil {
			if nsx.StatefulSetPodSubnetPortFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) && common.IsStatefulSetSubnetPort(vpcSubnetPort) {
				log.Info("Ignoring subnet port deletion for StatefulSet pod",
					"pod", vpcSubnetPort.DisplayName, "statefulset-uid", common.GetStsUID(vpcSubnetPort))
				return common.ResultNormal, nil
			}
			if r.isSupportReusePortEnabled() && (util.IsCPVM(subnetPort.Labels) || isCpvmPort(vpcSubnetPort)) && r.Client != nil {
				subnetPortList := &v1alpha1.SubnetPortList{}
				if err := r.Client.List(ctx, subnetPortList); err != nil {
					log.Error(err, "failed to list SubnetPort CRs during SubnetPort deletion", "SubnetPort", req.NamespacedName)
					return common.ResultRequeue, err
				}
				if referenced, err := r.isPortReferencedByReusePort(ctx, vpcSubnetPort, subnetPortList.Items); err != nil {
					return common.ResultRequeue, err
				} else if referenced {
					log.Info("Preserving cpVM SubnetPort because it is referenced by reuse-port annotation",
						"PortID", *vpcSubnetPort.Id, "SubnetPort", req.NamespacedName)
					r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
					return common.ResultNormal, nil
				}
			}
			if err = r.SubnetPortService.DeleteSubnetPort(vpcSubnetPort); err != nil {
				r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
				setAddressBindingStatusBySubnetPort(r.Client, ctx, subnetPort, r.SubnetPortService, metav1.Now(), subnetPortRealizationError, false)
				return common.ResultRequeue, err
			}
		} else if err = r.SubnetPortService.DeletePortByUID(subnetPort.GetUID()); err != nil {
			r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
			setAddressBindingStatusBySubnetPort(r.Client, ctx, subnetPort, r.SubnetPortService, metav1.Now(), subnetPortRealizationError, false)
			return common.ResultRequeue, err
		}
		ab := r.SubnetPortService.GetAddressBindingBySubnetPort(subnetPort)
		err = r.IpAddressAllocationService.DeleteIPAddressAllocationForAddressBinding(ab)
		if err != nil {
			log.Error(err, "Failed to delete IPAddressAllocation for AddressBinding", "AddressBinding", ab)
			return common.ResultRequeue, err
		}
		r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
		setAddressBindingStatusBySubnetPort(r.Client, ctx, subnetPort, r.SubnetPortService, metav1.Now(), vmOrInterfaceNotFoundError, false)
	}
	return common.ResultNormal, nil
}

func (r *SubnetPortReconciler) reconcileSubnetPort(
	ctx context.Context,
	req ctrl.Request,
	subnetPort *v1alpha1.SubnetPort,
	old_status *v1alpha1.SubnetPortStatus,
	nsxSubnet *model.VpcSubnet,
	nsxSubnetPath string,
	segmentPath string,
	isSegmentTracking bool,
	labels *map[string]string,
	isVmSubnetPort bool,
	interfaceIPType v1alpha1.IPAddressType,
	vm *vmv1alpha1.VirtualMachine,
	nicName string,
	raDeactivated bool,
	dnsResolverIPs []string,
	isPublicSubnet bool,
	contextID string,
	pod *v1.Pod,
	reader client.Reader,
	reusedPort *model.VpcSubnetPort,
) (ctrl.Result, error) {
	var nsxPortState *model.SegmentPortState
	var err error

	if isSegmentTracking {
		nsxPortState, err = r.SubnetPortService.CreateOrUpdateSegmentPort(subnetPort, segmentPath, contextID, labels, isVmSubnetPort, r.restoreMode)
	} else {
		var ab *v1alpha1.AddressBinding
		if interfaceIPType != v1alpha1.IPAddressTypeIPv6 && !isPublicSubnet {
			ab = r.SubnetPortService.GetAddressBindingBySubnetPort(subnetPort)
			err = r.IpAddressAllocationService.CreateIPAddressAllocationForAddressBinding(ab, subnetPort, r.restoreMode)
			if err != nil {
				r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "Failed to create NSX IPAddressAllocation for AddressBinding restore", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, isPublicSubnet)
				return common.ResultRequeue, err
			}
		}
		if reusedPort != nil {
			nsxPortState, err = r.SubnetPortService.ReuseSubnetPort(subnetPort, reusedPort, nsxSubnet, labels)
		} else {
			var dnsHostName string
			if nsx.DNSAutoRecordFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) && subnetPortSupportsDNS(subnetPort) {
				dnsHostName = subnetPortDNSHostname(subnetPort)
			}
			nsxPortState, err = r.SubnetPortService.CreateOrUpdateSubnetPort(subnetPort, nsxSubnet, contextID, labels, isVmSubnetPort, r.restoreMode, interfaceIPType, dnsHostName)
		}
	}

	if err != nil {
		r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, isPublicSubnet)
		if nsxutil.IsRealizeStateError(err) && !r.restoreMode {
			return common.ResultRequeueAfter60sec, nil
		}
		return common.ResultRequeue, err
	}

	// Populate the segment's switch UUID only when missing, even if port state lookup was skipped.
	if isSegmentTracking && subnetPort.Status.NetworkInterfaceConfig.LogicalSwitchUUID == "" {
		switchID, err := r.SubnetPortService.GetSegmentLogicalSwitchID(segmentPath)
		if err != nil {
			r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "Failed to get segment logical switch ID", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, isPublicSubnet)
			return common.ResultRequeue, err
		}
		subnetPort.Status.NetworkInterfaceConfig.LogicalSwitchUUID = switchID
	}

	isPodPort := pod != nil && nsx.PodV2FeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig)
	var realizedID string
	if nsxPortState != nil {
		saved := old_status.NetworkInterfaceConfig
		preservePodAddresses := isPodPort && saved.MACAddress != "" && hasIPAddress(saved.IPAddresses)
		if !isSegmentTracking {
			if preservePodAddresses {
				if err := verifyPodPortAddresses(saved, nsxPortState.RealizedBindings); err != nil {
					r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, isPublicSubnet)
					return common.ResultRequeue, err
				}
			}
			ab := r.SubnetPortService.GetAddressBindingBySubnetPort(subnetPort)
			if nsxPortState.ExternalAddressBinding == nil && ab == nil {
				err = r.IpAddressAllocationService.DeleteIPAddressAllocationForAddressBinding(subnetPort)
				if err != nil {
					log.Error(err, "Failed to cleanup possible NSX IPAddressAllocation", "SubnetPort", subnetPort)
					r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, isPublicSubnet)
					return common.ResultRequeue, err
				}
			}
			// Check StaticIPAllocationType as mixed mode Subnet also have static ip allocation enabled but SubnetPort may be created in dhcp pool
			// Use subnetPort.Spec.StaticIPAllocationType, not the value resolved above: that one is empty on
			// reconciles of an already-realized port, while updateSubnetPortIPType keeps Spec backfilled.
			if !r.restoreMode && util.NSXSubnetStaticIPAllocationEnabled(nsxSubnet) && subnetPort.Spec.StaticIPAllocationType != v1alpha1.StaticIPAllocationTypeNone {
				// Wait until every requested static family is realized, not just any binding,
				// since mixed-mode Subnets can realize the DHCP family first.
				if !realizedBindingsCoverStaticFamilies(nsxPortState.RealizedBindings, subnetPort.Spec.StaticIPAllocationType) {
					err = errors.New("IP and MAC are missing for SubnetPort")
					r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "IP and MAC are missing for SubnetPort", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, isPublicSubnet)
					return common.ResultNormal, err
				}
			}
		}

		if nsxPortState.Attachment != nil && nsxPortState.Attachment.Id != nil {
			realizedID = *nsxPortState.Attachment.Id
			subnetPort.Status.Attachment = v1alpha1.PortAttachment{ID: realizedID}
		}

		if !isSegmentTracking {
			r.populateNetworkInterfaceConfig(subnetPort, old_status, nsxSubnet, nsxPortState, raDeactivated, dnsResolverIPs)
			if preservePodAddresses {
				// NSX may report additional bindings. Retain the addresses used by the guest.
				subnetPort.Status.NetworkInterfaceConfig.IPAddresses = slices.Clone(saved.IPAddresses)
				subnetPort.Status.NetworkInterfaceConfig.MACAddress = saved.MACAddress
			}
			err = r.updateSubnetStatusOnSubnetPort(subnetPort, nsxSubnet)
			if err != nil {
				log.Error(err, "Failed to retrieve Subnet status for SubnetPort", "SubnetPort", subnetPort, "nsxSubnetPath", nsxSubnetPath)
			}
		}
	}

	if !isSegmentTracking {
		if dnsErr := r.populateSubnetPortFQDNs(subnetPort, nsxSubnet); dnsErr != nil {
			log.Error(dnsErr, "Failed to populate SubnetPort FQDNs", "SubnetPort", req.NamespacedName)
		}
	}

	podNeedsNewAttachment := !r.restoreMode && !isSegmentTracking && isPodPort &&
		old_status.Attachment.ID != "" && realizedID != "" && realizedID != old_status.Attachment.ID
	retryNotification := r.restoreMode && isPodPort && !isSegmentTracking && hasPendingPodNICReconfiguration(old_status)
	if retryNotification && realizedID == "" {
		return common.ResultNormal, fmt.Errorf("waiting for the restored attachment of Pod SubnetPort %s", req.NamespacedName)
	}
	if podNeedsNewAttachment || retryNotification {
		// Spherelet reads the confirmed attachment from status. Persist it together with
		// the outstanding notification so a restart between the two writes is safe.
		mergeSubnetPortStatusCondition(subnetPort, &v1alpha1.Condition{
			Type:               v1alpha1.Ready,
			Status:             v1.ConditionTrue,
			Reason:             podNICReconfigurationPending,
			Message:            "The new attachment is ready and the Pod NIC reconfiguration notification is pending",
			LastTransitionTime: metav1.Now(),
		})
		if err := r.Status().Update(ctx, subnetPort); err != nil {
			return common.ResultNormal, err
		}
		return r.finishPodNICReconfiguration(ctx, subnetPort)
	}

	if reflect.DeepEqual(*old_status, subnetPort.Status) {
		log.Info("Status (without conditions) already matched", "new status", subnetPort.Status, "existing status", old_status)
	} else if old_status.Attachment != subnetPort.Status.Attachment ||
		!reflect.DeepEqual(old_status.NetworkInterfaceConfig, subnetPort.Status.NetworkInterfaceConfig) {
		// Clear conditions to persist changed network status. FQDN-only changes
		// are detected separately and must not force unrelated status fields to be copied.
		subnetPort.Status.Conditions = nil
	}

	statusFn := setReadyStatusTrue
	if r.restoreMode && r.APIReader != nil {
		statusFn = func(c client.Client, ctx context.Context, obj client.Object, transitionTime metav1.Time, args ...interface{}) {
			setReadyStatusTrue(restoreStatusClient{Client: c, reader: r.APIReader}, ctx, obj, transitionTime, args...)
		}
	}
	r.StatusUpdater.UpdateSuccess(ctx, subnetPort, statusFn, r.SubnetPortService, isPublicSubnet)
	if isSegmentTracking {
		// SegmentPort restore preserves the original VIF without restore annotations.
		return common.ResultNormal, nil
	}
	return r.handleVMAnnotationsIfInRestoreMode(ctx, req, subnetPort, vm, nicName, pod, reader)
}

func hasPendingPodNICReconfiguration(status *v1alpha1.SubnetPortStatus) bool {
	ready := getExistingConditionOfType(v1alpha1.Ready, status.Conditions)
	return ready != nil && ready.Reason == podNICReconfigurationPending
}

func (r *SubnetPortReconciler) finishPodNICReconfiguration(ctx context.Context, subnetPort *v1alpha1.SubnetPort) (ctrl.Result, error) {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	current := &v1alpha1.SubnetPort{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(subnetPort), current); err != nil {
		return common.ResultNormal, client.IgnoreNotFound(err)
	}
	ready := getExistingConditionOfType(v1alpha1.Ready, current.Status.Conditions)
	if current.UID != subnetPort.UID || !current.DeletionTimestamp.IsZero() || ready == nil || ready.Reason != podNICReconfigurationPending {
		return common.ResultRequeue, nil
	}
	if r.restoreMode && current.Status.Attachment.ID != subnetPort.Status.Attachment.ID {
		return common.ResultNormal, fmt.Errorf("attachment of Pod SubnetPort %s changed during restore", client.ObjectKeyFromObject(current))
	}
	pod, err := common.GetPodForSubnetPort(ctx, reader, current)
	if err != nil {
		return common.ResultNormal, err
	}
	if pod != nil && !common.PodIsDeleted(pod) && pod.DeletionTimestamp.IsZero() {
		if err := common.SetReconfigureNicStatus(r.Client, reader, ctx, pod); err != nil {
			return common.ResultNormal, err
		}
	}
	*ready = subnetPortReadyCondition(ready.LastTransitionTime)
	if err := r.Status().Update(ctx, current); err != nil {
		return common.ResultNormal, err
	}
	if r.restoreMode {
		return common.ResultNormal, nil
	}
	// Process ordinary reconciliation, including changes received while the
	// notification was pending.
	return common.ResultRequeue, nil
}

// A successful policy write does not guarantee that NSX realized the saved
// addresses. Keep the CR's network identity intact until every binding matches.
func verifyPodPortAddresses(saved v1alpha1.NetworkInterfaceConfig, realized []model.AddressBindingEntry) error {
	for _, address := range subnetport.SavedPortAddressBindings(saved) {
		want := net.ParseIP(address.IPAddress)
		if !slices.ContainsFunc(realized, func(entry model.AddressBindingEntry) bool {
			b := entry.Binding
			return want != nil && b != nil && b.IpAddress != nil && want.Equal(net.ParseIP(*b.IpAddress)) &&
				b.MacAddress != nil && strings.EqualFold(saved.MACAddress, strings.Trim(*b.MacAddress, "\""))
		}) {
			return fmt.Errorf("waiting for NSX to realize saved Pod address %s with MAC %s", address.IPAddress, saved.MACAddress)
		}
	}
	return nil
}

func (r *SubnetPortReconciler) populateNetworkInterfaceConfig(
	subnetPort *v1alpha1.SubnetPort,
	old_status *v1alpha1.SubnetPortStatus,
	nsxSubnet *model.VpcSubnet,
	nsxPortState *model.SegmentPortState,
	raDeactivated bool,
	dnsResolverIPs []string,
) {
	// Placeholder sizing until RealizedBindings arrives below and replaces it outright.
	preSeedCount := 1
	if subnetPort.Spec.InterfaceIPType == v1alpha1.IPAddressTypeIPv4IPv6 {
		preSeedCount = 2
	}
	if len(subnetPort.Spec.AddressBindings) > preSeedCount {
		preSeedCount = len(subnetPort.Spec.AddressBindings)
	}
	subnetPort.Status.NetworkInterfaceConfig = v1alpha1.NetworkInterfaceConfig{
		IPAddresses:               make([]v1alpha1.NetworkInterfaceIPAddress, preSeedCount),
		DHCPDeactivatedOnSubnet:   !util.NSXSubnetDHCPEnabled(nsxSubnet),
		DHCPv6DeactivatedOnSubnet: !util.NSXSubnetDHCPv6Enabled(nsxSubnet),
		RADeactivated:             raDeactivated,
		DNSResolverIPs:            dnsResolverIPs,
	}
	if subnetPort.Spec.StaticIPAllocationType != v1alpha1.StaticIPAllocationTypeNone || len(subnetPort.Spec.AddressBindings) > 0 {
		if len(nsxPortState.RealizedBindings) > 0 {
			// A family is shown in status if it's either statically allocated or
			// explicitly requested via addressBindings; otherwise it's an incidental
			// DHCP lease and gets dropped. Checked per family, so a dual-stack port
			// with an explicit binding for only one family still hides the other.
			explicitIPv4Count, explicitIPv6Count := util.CountAddressBindingsByFamily(subnetPort.Spec.AddressBindings)
			realizedIPAddresses, macAddress := networkInterfaceIPAddressesFromRealizedBindings(nsxPortState.RealizedBindings, subnetPort.Spec.StaticIPAllocationType, explicitIPv4Count > 0, explicitIPv6Count > 0)
			if len(realizedIPAddresses) > 0 {
				subnetPort.Status.NetworkInterfaceConfig.IPAddresses = realizedIPAddresses
			}
			subnetPort.Status.NetworkInterfaceConfig.MACAddress = macAddress
		} else if subnetPort.Spec.StaticIPAllocationType == v1alpha1.StaticIPAllocationTypeNone && len(subnetPort.Spec.AddressBindings) > 0 {
			// StaticIPAllocation disabled: propagate MAC from spec since there's no realized binding yet.
			subnetPort.Status.NetworkInterfaceConfig.MACAddress = subnetPort.Spec.AddressBindings[0].MACAddress
		}
	}
	// For SubnetPort under DHCP Subnet or no ip Subnet, we should keep the MACAddress in the status for restore.
	// when no replacement is provided from realized bindings or spec, avoiding clearing MAC upon port updates (e.g. tag update).
	// There's a corner case that for SubnetPort under Subnet with StaticIPAllocation enabled,
	// the SubnetPort state may be empty and it will be updated after some time.
	// In normal mode, we should also preserve the existing MACAddress (e.g. discovered by VIF polling)
	if subnetPort.Status.NetworkInterfaceConfig.MACAddress == "" && old_status.NetworkInterfaceConfig.MACAddress != "" {
		subnetPort.Status.NetworkInterfaceConfig.MACAddress = old_status.NetworkInterfaceConfig.MACAddress
	}
	if r.restoreMode {
		// We should not change the IP on SubnetPort in restore mode
		subnetPort.Status.NetworkInterfaceConfig.IPAddresses = old_status.NetworkInterfaceConfig.IPAddresses
	}
}

func (r *SubnetPortReconciler) handleVMAnnotationsIfInRestoreMode(
	ctx context.Context,
	req ctrl.Request,
	subnetPort *v1alpha1.SubnetPort,
	vm *vmv1alpha1.VirtualMachine,
	nicName string,
	pod *v1.Pod,
	reader client.Reader,
) (ctrl.Result, error) {
	if r.restoreMode && pod != nil {
		// Status updates log errors internally. Do not finish restore until the
		// CR durably describes the port, including when restore_vif is enabled.
		if err := r.checkRestoreStatusPersisted(ctx, reader, req.NamespacedName, subnetPort.UID, &subnetPort.Status); err != nil {
			return common.ResultNormal, err
		}
	}
	if r.restoreMode && !nsx.RestoreVifFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) {
		// UpdateSuccess may fail due to k8s connection or update conflicts.
		// In restore mode, we need to ensure the SubnetPort attachment Id is updated to the new SubnetPort before adding the annotation
		// Otherwise VM operator will fail to get the new attachment ID.
		updatedSubnetPort := &v1alpha1.SubnetPort{}
		// Use reader (APIReader in restore mode) to avoid informer cache lag
		err := reader.Get(ctx, req.NamespacedName, updatedSubnetPort)
		if err != nil {
			return common.ResultNormal, err
		}
		if updatedSubnetPort.Status.Attachment.ID != subnetPort.Status.Attachment.ID {
			log.Error(nil, "SubnetPort attachment ID is not updated, will retry later")
			return common.ResultNormal, fmt.Errorf("SubnetPort Attachment ID is not updated")
		}
		// For restored SubnetPort,
		// add restore annotation on SubnetPort CR for cpVM;
		// also annotate the owning VM when present, including Supervisor 2.0 cpVMs;
		// update restore status on Pod to notify Spherelet for NSX version < 9.2 (ESX 9.1).
		portLabels := subnetPort.GetLabels()
		cpvmValue, ok := portLabels[servicecommon.LabelCPVM]
		if ok {
			isCPVM, err := strconv.ParseBool(cpvmValue)
			if err != nil {
				log.Error(err, "Failed to parse cpvm label", "label", cpvmValue)
			} else if isCPVM {
				retry.OnError(util.K8sClientRetry, func(err error) bool {
					log.Error(err, "Failed to update restore annotation on SubnetPort", "Namespace", subnetPort.Namespace, "SubnetPort", subnetPort.Name)
					return err != nil
				}, func() error {
					return common.UpdateReconfigureNicAnnotation(r.Client, reader, ctx, subnetPort, "cpvm")
				})
			}
		}
		if vm != nil {
			retry.OnError(util.K8sClientRetry, func(err error) bool {
				log.Error(err, "Failed to update restore annotation on VM", "Namespace", subnetPort.Namespace, "SubnetPort", subnetPort.Name, "VM", vm.Name)
				return err != nil
			}, func() error {
				return common.UpdateReconfigureNicAnnotation(r.Client, reader, ctx, vm, nicName)
			})
		}
		if pod != nil {
			retry.OnError(util.K8sClientRetry, func(err error) bool {
				log.Error(err, "Failed to update restore status on Pod", "Namespace", pod.Namespace, "Pod", pod.Name)
				return err != nil
			}, func() error {
				return common.SetReconfigureNicStatus(r.Client, reader, ctx, pod)
			})
		}
	}
	return common.ResultNormal, nil
}

func (r *SubnetPortReconciler) resolvePodTransportNode(subnetPort *v1alpha1.SubnetPort, pod *v1.Pod, spKey types.NamespacedName) (string, error) {
	nodeName := pod.Spec.NodeName
	if common.IsVirtualNodePod(pod) {
		// Virtual Node names do not identify ESX hosts. The host annotation can
		// supply context_id after the port and its network status are ready.
		nodeName = subnetPort.Annotations[servicecommon.AnnotationESXHostName]
	}
	if nodeName == "" {
		log.Info("Pod host information is unavailable, skipping transport node resolution", "SubnetPort", spKey, "Pod", pod.Name)
		return "", nil
	}
	node, err := common.GetNodeByName(r.NodeServiceReader, nodeName)
	if err == nil && (node == nil || node.UniqueId == nil || *node.UniqueId == "") {
		return "", fmt.Errorf("transport node %s has no unique ID", nodeName)
	}
	if err != nil {
		return "", err
	}
	return *node.UniqueId, nil
}

func (r *SubnetPortReconciler) checkRestoreStatusPersisted(ctx context.Context, reader client.Reader, spKey types.NamespacedName, expectedUID types.UID, currentStatus *v1alpha1.SubnetPortStatus) error {
	persisted := &v1alpha1.SubnetPort{}
	if err := reader.Get(ctx, spKey, persisted); err != nil {
		return err
	}
	if persisted.UID != expectedUID {
		return fmt.Errorf("Pod SubnetPort %s was replaced during restore", spKey)
	}
	if persisted.Status.Attachment.ID == "" || persisted.Status.Attachment != currentStatus.Attachment ||
		!reflect.DeepEqual(persisted.Status.NetworkInterfaceConfig, currentStatus.NetworkInterfaceConfig) ||
		!common.IsObjectReady(persisted.Status.Conditions) {
		return fmt.Errorf("Pod SubnetPort %s restore status is not persisted", spKey)
	}
	return nil
}

func hasIPAddress(addresses []v1alpha1.NetworkInterfaceIPAddress) bool {
	return slices.ContainsFunc(addresses, func(address v1alpha1.NetworkInterfaceIPAddress) bool {
		return address.IPAddress != ""
	})
}

// A newly recreated SubnetPort has no status. Fill only missing network data from
// its realized owner Pod, then reuse the ordinary SubnetPort restoration path.
// Returns (true, nil) if the merged status has persisted IP/MAC, or (false, nil)
// if either is missing and the Pod should be skipped during restore.
func restoreSubnetPortStatusFromPod(sp *v1alpha1.SubnetPort, pod *v1.Pod) (bool, error) {
	restored := subnetport.GetPodRestoreStatus(pod)
	if sp.Status.Attachment.ID == "" {
		sp.Status.Attachment = restored.Attachment
	}
	if sp.Status.NetworkInterfaceConfig.MACAddress == "" {
		sp.Status.NetworkInterfaceConfig.MACAddress = restored.NetworkInterfaceConfig.MACAddress
	}

	// Fill missing IPs, including gateway-only status, only when the Pod has saved IPs.
	if !hasIPAddress(sp.Status.NetworkInterfaceConfig.IPAddresses) && hasIPAddress(restored.NetworkInterfaceConfig.IPAddresses) {
		sp.Status.NetworkInterfaceConfig.IPAddresses = restored.NetworkInterfaceConfig.IPAddresses
	}

	if sp.Status.NetworkInterfaceConfig.MACAddress == "" || !hasIPAddress(sp.Status.NetworkInterfaceConfig.IPAddresses) {
		log.Info("Pod has no persisted IP/MAC to restore SubnetPort, skipping in restore mode",
			"Pod", fmt.Sprintf("%s/%s", pod.Namespace, pod.Name), "SubnetPort", sp.Name)
		return false, nil
	}
	return true, nil
}

func (r *SubnetPortReconciler) updateSubnetPortIPType(ctx context.Context, subnetPort *v1alpha1.SubnetPort, interfaceIPType v1alpha1.IPAddressType, nsxSubnet *model.VpcSubnet, reservedStaticType v1alpha1.StaticIPAllocationType, allocationBindings []v1alpha1.PortAddressBinding) error {
	isPublicSubnet := nsxSubnet != nil && nsxSubnet.AccessMode != nil && strings.EqualFold(*nsxSubnet.AccessMode, model.VpcSubnet_ACCESS_MODE_PUBLIC)
	if subnetPort.Spec.InterfaceIPType != "" {
		interfaceIPType = subnetPort.Spec.InterfaceIPType
	}
	staticType := subnetPort.Spec.StaticIPAllocationType
	if staticType == "" {
		staticType = util.ComputeDefaultStaticIPAllocationType(nsxSubnet, interfaceIPType, allocationBindings)
		// The latest Subnet can have different pool ranges than the one used for
		// the capacity check. Retry before writing an immutable allocation type.
		if reservedStaticType != "" && len(allocationBindings) > 0 && reservedStaticType != staticType {
			return fmt.Errorf("Subnet static IP allocation type changed from %s to %s during allocation", reservedStaticType, staticType)
		}
	} else if staticType != v1alpha1.StaticIPAllocationTypeNone {
		// User-set StaticIPAllocationType must be a subset of InterfaceIPType.
		if err := validateStaticIPSubsetOfInterface(staticType, interfaceIPType); err != nil {
			r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "SubnetPort spec is invalid", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, isPublicSubnet)
			return err
		}
	}
	if subnetPort.Spec.InterfaceIPType != interfaceIPType || subnetPort.Spec.StaticIPAllocationType != staticType {
		subnetPort.Spec.InterfaceIPType = interfaceIPType
		subnetPort.Spec.StaticIPAllocationType = staticType
		err := r.Client.Update(ctx, subnetPort)
		if err != nil {
			r.StatusUpdater.UpdateFail(ctx, subnetPort, err, "Failed to update SubnetPort InterfaceIPType or StaticIPAllocationType", r.setSubnetPortReadyStatusFalse, r.SubnetPortService, r.restoreMode, isPublicSubnet)
			return err
		}
	}
	return nil
}

// validateStaticIPSubsetOfInterface returns an error when the user-set StaticIPAllocationType
// requests an address family that the SubnetPort's interface does not support.
func validateStaticIPSubsetOfInterface(staticType v1alpha1.StaticIPAllocationType, interfaceType v1alpha1.IPAddressType) error {
	switch staticType {
	case v1alpha1.StaticIPAllocationTypeIPv4:
		if interfaceType != v1alpha1.IPAddressTypeIPv4 && interfaceType != v1alpha1.IPAddressTypeIPv4IPv6 {
			return fmt.Errorf("StaticIPAllocationType %s is not supported by InterfaceIPType %s", staticType, interfaceType)
		}
	case v1alpha1.StaticIPAllocationTypeIPv6:
		if interfaceType != v1alpha1.IPAddressTypeIPv6 && interfaceType != v1alpha1.IPAddressTypeIPv4IPv6 {
			return fmt.Errorf("StaticIPAllocationType %s is not supported by InterfaceIPType %s", staticType, interfaceType)
		}
	case v1alpha1.StaticIPAllocationTypeIPv4IPv6:
		if interfaceType != v1alpha1.IPAddressTypeIPv4IPv6 {
			return fmt.Errorf("StaticIPAllocationType %s is not supported by InterfaceIPType %s", staticType, interfaceType)
		}
	default:
		return fmt.Errorf("unknown StaticIPAllocationType %s", staticType)
	}
	return nil
}

func isSubnetNotFound(err error, inSharedSubnet bool) bool {
	if err == nil {
		return false
	}
	if inSharedSubnet {
		if nsxErr, ok := err.(*nsxutil.NSXApiError); ok {
			return nsxErr.Type() == stderrors.ErrorType_NOT_FOUND
		}
		return false
	}
	return errors.Is(err, subnet.ErrSubnetNotFoundInStore)
}

func (r *SubnetPortReconciler) getSubnetCR(ctx context.Context, subnetPort *v1alpha1.SubnetPort) (*v1alpha1.Subnet, bool, error) {
	if len(subnetPort.Spec.Subnet) > 0 {
		subnetCR := &v1alpha1.Subnet{}
		namespacedName := types.NamespacedName{
			Name:      subnetPort.Spec.Subnet,
			Namespace: subnetPort.Namespace,
		}
		if err := r.Client.Get(ctx, namespacedName, subnetCR); err != nil {
			log.Error(err, "Subnet CR not found", "SubnetCR", namespacedName)
			return nil, false, err
		}
		if !subnetCR.DeletionTimestamp.IsZero() {
			return nil, true, fmt.Errorf("subnet %s is being deleted, cannot operate SubnetPort %s", namespacedName, subnetPort.Name)
		}
		return subnetCR, false, nil
	}
	return nil, false, nil
}

func (r *SubnetPortReconciler) getParentIPAddressTypeFromCR(ctx context.Context, subnetPort *v1alpha1.SubnetPort) (v1alpha1.IPAddressType, error) {
	if len(subnetPort.Spec.Subnet) > 0 {
		subnetCR, _, err := r.getSubnetCR(ctx, subnetPort)
		if err != nil {
			return "", err
		}
		if subnetCR == nil {
			return "", fmt.Errorf("failed to get Subnet CR %s/%s", subnetPort.Namespace, subnetPort.Spec.Subnet)
		}
		if subnetCR.Spec.IPAddressType == "" {
			return v1alpha1.IPAddressTypeIPv4, nil
		}
		return subnetCR.Spec.IPAddressType, nil
	} else if len(subnetPort.Spec.SubnetSet) > 0 {
		subnetSet := &v1alpha1.SubnetSet{}
		namespacedName := types.NamespacedName{
			Name:      subnetPort.Spec.SubnetSet,
			Namespace: subnetPort.Namespace,
		}
		if err := r.Client.Get(ctx, namespacedName, subnetSet); err != nil {
			log.Error(err, "SubnetSet CR not found", "SubnetSet CR", namespacedName)
			return "", err
		}
		if subnetSet.Spec.IPAddressType == "" {
			if r.restoreMode {
				return v1alpha1.IPAddressTypeIPv4, nil
			}
			return "", fmt.Errorf("waiting for SubnetSet %s/%s IPAddressType calculation", subnetSet.Namespace, subnetSet.Name)
		}
		return subnetSet.Spec.IPAddressType, nil
	} else {
		subnetSet, err := common.GetDefaultSubnetSetByNamespace(r.Client, subnetPort.Namespace, servicecommon.DefaultVMNetwork)
		if err != nil {
			return "", err
		}
		if subnetSet.Spec.IPAddressType == "" {
			if r.restoreMode {
				return v1alpha1.IPAddressTypeIPv4, nil
			}
			return "", fmt.Errorf("waiting for SubnetSet %s/%s IPAddressType calculation", subnetSet.Namespace, subnetSet.Name)
		}
		return subnetSet.Spec.IPAddressType, nil
	}
}

func subnetPortReuseTargetIndexFunc(obj client.Object) []string {
	sp, ok := obj.(*v1alpha1.SubnetPort)
	if !ok {
		return nil
	}
	ns, name, err := util.ParseReusePortAnnotation(sp.Annotations[servicecommon.AnnotationReusePort])
	if err != nil {
		return nil
	}
	return []string{ns + "/" + name}
}

func subnetPortNamespaceVMIndexFunc(obj client.Object) []string {
	if sp, ok := obj.(*v1alpha1.SubnetPort); !ok {
		log.Info("Invalid object", "type", reflect.TypeOf(obj))
		return []string{}
	} else {
		vm, _, err := common.GetVirtualMachineNameForSubnetPort(sp)
		if vm == "" || err != nil {
			log.Info("No proper annotation found", "annotations", sp.Annotations)
			return []string{}
		}
		return []string{fmt.Sprintf("%s/%s", sp.Namespace, vm)}
	}
}

func subnetPortNamespacePodIndexFunc(obj client.Object) []string {
	if sp, ok := obj.(*v1alpha1.SubnetPort); !ok {
		log.Info("Invalid object", "type", reflect.TypeOf(obj))
		return []string{}
	} else {
		podName := common.GetPodNameForSubnetPort(sp)
		if podName == "" {
			return []string{}
		}
		return []string{fmt.Sprintf("%s/%s", sp.Namespace, podName)}
	}
}

func addressBindingNamespaceVMIndexFunc(obj client.Object) []string {
	if ab, ok := obj.(*v1alpha1.AddressBinding); !ok {
		log.Info("Invalid object", "type", reflect.TypeOf(obj))
		return []string{}
	} else {
		return []string{fmt.Sprintf("%s/%s", ab.Namespace, ab.Spec.VMName)}
	}
}

func addressBindingIPAddressAllocationNameIndexFunc(obj client.Object) []string {
	if ab, ok := obj.(*v1alpha1.AddressBinding); !ok {
		log.Info("Invalid object", "type", reflect.TypeOf(obj))
		return []string{}
	} else {
		return []string{ab.Spec.IPAddressAllocationName}
	}
}

func subnetPortSubnetIndexFunc(obj client.Object) []string {
	if subnetPort, ok := obj.(*v1alpha1.SubnetPort); !ok {
		log.Info("Invalid object", "type", reflect.TypeOf(obj))
		return []string{}
	} else {
		if subnetPort.Spec.Subnet == "" {
			return []string{}
		}
		return []string{subnetPort.Spec.Subnet}
	}
}

func subnetPortMACInNeedIndexFunc(obj client.Object) []string {
	if subnetPort, ok := obj.(*v1alpha1.SubnetPort); !ok {
		log.Info("Invalid object", "type", reflect.TypeOf(obj))
		return []string{}
	} else {
		if len(subnetPort.Status.Attachment.ID) > 0 && len(subnetPort.Status.NetworkInterfaceConfig.MACAddress) == 0 {
			return []string{"true"}
		}
		return []string{"false"}
	}
}

func subnetAssociatedResourceIndexFunc(obj client.Object) []string {
	if subnet, ok := obj.(*v1alpha1.Subnet); !ok {
		log.Info("Invalid object", "type", reflect.TypeOf(obj))
		return []string{}
	} else {
		if associatedResource, exists := subnet.Annotations[servicecommon.AnnotationAssociatedResource]; exists {
			return []string{associatedResource}
		}
	}
	return []string{}
}

func (r *SubnetPortReconciler) deleteSubnetPortByName(ctx context.Context, ns string, name string) error {
	// A missing source CR can still share its backend port with a migration destination.
	r.portOwnershipMutex.Lock()
	defer r.portOwnershipMutex.Unlock()
	nsxSubnetPorts := r.SubnetPortService.ListSubnetPortByName(ns, name)
	nsxSegmentPorts := r.SubnetPortService.ListSegmentPortByName(ns, name)
	if len(nsxSubnetPorts) == 0 && len(nsxSegmentPorts) == 0 {
		return nil
	}

	var subnetPortList *v1alpha1.SubnetPortList
	var externalIpAddress *string
	for _, nsxSubnetPort := range nsxSubnetPorts {
		if nsx.StatefulSetPodSubnetPortFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) && common.IsStatefulSetSubnetPort(nsxSubnetPort) {
			log.Info("Ignoring subnet port deletion for StatefulSet pod",
				"pod", name, "statefulset-uid", common.GetStsUID(nsxSubnetPort))
			continue
		}
		if r.isSupportReusePortEnabled() {
			if subnetPortList == nil {
				subnetPortList = &v1alpha1.SubnetPortList{}
				if err := r.Client.List(ctx, subnetPortList); err != nil {
					log.Error(err, "Failed to list SubnetPort CRs during deleteSubnetPortByName", "Namespace", ns, "Name", name)
					return err
				}
			}
			if referenced, err := r.isPortReferencedByReusePort(ctx, nsxSubnetPort, subnetPortList.Items); err != nil {
				return err
			} else if referenced {
				log.Info("Preserving cpVM SubnetPort because it is referenced by reuse-port annotation",
					"PortID", *nsxSubnetPort.Id, "Namespace", ns, "Name", name)
				continue
			}
		}
		if nsxSubnetPort.ExternalAddressBinding != nil && nsxSubnetPort.ExternalAddressBinding.ExternalIpAddress != nil && *nsxSubnetPort.ExternalAddressBinding.ExternalIpAddress != "" {
			externalIpAddress = nsxSubnetPort.ExternalAddressBinding.ExternalIpAddress
		}
		if err := r.SubnetPortService.DeleteSubnetPort(nsxSubnetPort); err != nil {
			if externalIpAddress != nil {
				r.collectAddressBindingGarbage(ctx, &ns, externalIpAddress)
			}
			return err
		}
	}
	log.Info("Successfully deleted nsxSubnetPort", "Namespace", ns, "Name", name)
	if externalIpAddress != nil {
		r.collectAddressBindingGarbage(ctx, &ns, externalIpAddress)
	}
	for _, port := range nsxSegmentPorts {
		if nsx.StatefulSetPodSubnetPortFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) &&
			nsxutil.FindTag(port.Tags, servicecommon.TagScopeStatefulSetUID) != "" {
			log.Info("Ignoring segment port deletion for StatefulSet pod", "pod", name)
			continue
		}
		if err := r.SubnetPortService.DeleteSegmentPort(port); err != nil {
			return err
		}
		log.Info("Successfully deleted nsxSegmentPort", "Namespace", ns, "Name", name)
	}
	return nil
}

var podPredicate = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldPod, okOld := e.ObjectOld.(*v1.Pod)
		newPod, okNew := e.ObjectNew.(*v1.Pod)
		if !okOld || !okNew {
			return false
		}
		if oldPod.Spec.NodeName != newPod.Spec.NodeName ||
			oldPod.Annotations[servicecommon.AnnotationPodNodeType] != newPod.Annotations[servicecommon.AnnotationPodNodeType] {
			return true
		}
		return !reflect.DeepEqual(oldPod.Labels, newPod.Labels)
	},
	CreateFunc: func(e event.CreateEvent) bool {
		return false
	},
	DeleteFunc: func(e event.DeleteEvent) bool {
		return false
	},
	GenericFunc: func(e event.GenericEvent) bool {
		return false
	},
}

func (r *SubnetPortReconciler) isSupportReusePortEnabled() bool {
	if r == nil || r.SubnetPortService == nil {
		return false
	}
	return r.SubnetPortService.IsSupportReusePortEnabled()
}

// validateReuseSource runs under portOwnershipMutex before an initial takeover.
// The destination's cpVM label does not establish the source port's eligibility.
func (r *SubnetPortReconciler) validateReuseSource(ctx context.Context, key types.NamespacedName, ports []*model.VpcSubnetPort) error {
	if len(ports) != 1 {
		return fmt.Errorf("reuse-port source %s must identify exactly one backend port", key)
	}
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	source := &v1alpha1.SubnetPort{}
	if err := reader.Get(ctx, key, source); err != nil {
		return fmt.Errorf("failed to verify reuse-port source %s: %w", key, err)
	}
	if source.UID == "" || !util.IsCPVM(source.Labels) ||
		nsxutil.FindTag(ports[0].Tags, servicecommon.TagScopeSubnetPortCRUID) != string(source.UID) {
		return fmt.Errorf("reuse-port source %s is not a verified cpVM owner", key)
	}
	return nil
}

// portOwnerIsActive checks the tagged owner against a supplied CR snapshot or the client.
// A failed read is not evidence that ownership is available for reclaim.
func (r *SubnetPortReconciler) portOwnerIsActive(ctx context.Context, port *model.VpcSubnetPort, subnetPorts []v1alpha1.SubnetPort) (bool, error) {
	name := nsxutil.FindTag(port.Tags, servicecommon.TagScopeSubnetPortCRName)
	namespace := nsxutil.FindTag(port.Tags, servicecommon.TagScopeVMNamespace)
	uid := nsxutil.FindTag(port.Tags, servicecommon.TagScopeSubnetPortCRUID)
	if name == "" || namespace == "" {
		return false, nil
	}
	var owner *v1alpha1.SubnetPort
	if subnetPorts != nil {
		for i := range subnetPorts {
			if subnetPorts[i].Name == name && subnetPorts[i].Namespace == namespace {
				owner = &subnetPorts[i]
				break
			}
		}
	} else if r.Client != nil {
		owner = &v1alpha1.SubnetPort{}
		if err := r.Client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, owner); apierrors.IsNotFound(err) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	return owner != nil && owner.DeletionTimestamp.IsZero() && (uid == "" || string(owner.UID) == uid), nil
}

// isPortReused checks if the NSX SubnetPort associated with the CR's attachment ID
// has been reused by another SubnetPort CR (e.g. during cpVM migration).
// When true:
// - Reconcile skips processing for this CR so it does not revert tags or interfere with the new owner.
// - CR deletion skips physical NSX port deletion so the live cpVM port remains active for the new owner.
// Exceptions where isPortReused returns false:
// 1. Destination CR actively recovering ownership of the referenced source port during takeover/restore.
// 2. Pre-upgrade origin CR during rollback/restore when the post-upgrade owner has been wiped/deleted from Kubernetes.
func (r *SubnetPortReconciler) isPortReused(ctx context.Context, subnetPort *v1alpha1.SubnetPort) (bool, error) {
	if subnetPort == nil || subnetPort.Status.Attachment.ID == "" || !r.isSupportReusePortEnabled() {
		return false, nil
	}
	if !util.IsCPVM(subnetPort.Labels) {
		return false, nil
	}
	if r.SubnetPortService == nil || r.SubnetPortService.SubnetPortStore == nil {
		return false, nil
	}
	port := r.SubnetPortService.GetSubnetPortByAttachmentID(subnetPort.Status.Attachment.ID)
	if port == nil {
		return false, nil
	}
	portCRUID := nsxutil.FindTag(port.Tags, servicecommon.TagScopeSubnetPortCRUID)
	if portCRUID != "" && portCRUID == string(subnetPort.UID) {
		return false, nil
	}
	portCRName := nsxutil.FindTag(port.Tags, servicecommon.TagScopeSubnetPortCRName)
	portNS := nsxutil.FindTag(port.Tags, servicecommon.TagScopeVMNamespace)
	if portCRUID == "" && portCRName == subnetPort.Name && portNS == subnetPort.Namespace {
		return false, nil
	}

	// If this SubnetPort is a destination CR reusing another port (has reuse-port annotation),
	// check if the backend port currently holds the referenced source port's metadata (e.g. following
	// an NSX restore from a backup predating migration, or prior to takeover completing).
	// In that case, this port is the pre-migration source port that this CR is designated to reuse;
	// this CR is the destination recovering backend ownership, NOT a superseded source.
	if reusePort, ok := subnetPort.Annotations[servicecommon.AnnotationReusePort]; ok {
		if oldNs, oldName, err := util.ParseReusePortAnnotation(reusePort); err == nil {
			if portCRName == oldName && portNS == oldNs {
				return false, nil
			}
		}
	}

	// An origin may reclaim its port when the tagged destination was removed by rollback.
	originCRUID := nsxutil.FindTag(port.Tags, servicecommon.TagScopeOriginCRUID)
	if originCRUID != "" && originCRUID == string(subnetPort.UID) && r.Client != nil && portNS != "" && portCRName != "" {
		if active, err := r.portOwnerIsActive(ctx, port, nil); err != nil || !active {
			return false, err
		}
	}

	if portCRUID != "" {
		return portCRUID != string(subnetPort.UID), nil
	}
	// Fallback to CR name and VM namespace if CR UID tag is not present
	if portCRName != "" && portNS != "" {
		return portCRName != subnetPort.Name || portNS != subnetPort.Namespace, nil
	}
	return false, nil
}

func (r *SubnetPortReconciler) getBackendPortForCR(sp *v1alpha1.SubnetPort) *model.VpcSubnetPort {
	if r == nil || r.SubnetPortService == nil || sp == nil {
		return nil
	}
	if sp.Status.Attachment.ID != "" {
		if port := r.SubnetPortService.GetSubnetPortByAttachmentID(sp.Status.Attachment.ID); port != nil {
			return port
		}
	}
	if r.SubnetPortService.SubnetPortStore != nil {
		if port, _ := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(sp.GetUID()); port != nil {
			return port
		}
		if r.isSupportReusePortEnabled() {
			if port, _ := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByOriginUID(sp.GetUID()); port != nil {
				return port
			}
		}
	}
	ports := r.SubnetPortService.ListVMSubnetPortByName(sp.Namespace, sp.Name)
	if len(ports) > 0 {
		return ports[0]
	}
	return nil
}

func (r *SubnetPortReconciler) bothCRsOwnDistinctBackendPorts(sourceCR, destCR *v1alpha1.SubnetPort) bool {
	destPort := r.getBackendPortForCR(destCR)
	if destPort == nil || destPort.Id == nil {
		return false
	}

	// Verify destPort does not carry source's origin_cr_uid (which indicates migration/takeover)
	destOriginUID := nsxutil.FindTag(destPort.Tags, servicecommon.TagScopeOriginCRUID)
	if destOriginUID == string(sourceCR.UID) {
		return false
	}
	// Verify destPort does not carry source's CR UID
	destPortCRUID := nsxutil.FindTag(destPort.Tags, servicecommon.TagScopeSubnetPortCRUID)
	if destPortCRUID != "" && destPortCRUID == string(sourceCR.UID) {
		return false
	}
	// Verify destPort does not carry source's attachment ID
	if sourceCR.Status.Attachment.ID != "" && destPort.Attachment != nil && destPort.Attachment.Id != nil &&
		*destPort.Attachment.Id == sourceCR.Status.Attachment.ID {
		return false
	}
	// Verify destPort does not carry source's CR name and namespace
	destPortName := nsxutil.FindTag(destPort.Tags, servicecommon.TagScopeSubnetPortCRName)
	destPortNS := nsxutil.FindTag(destPort.Tags, servicecommon.TagScopeVMNamespace)
	if destPortName == sourceCR.Name && destPortNS == sourceCR.Namespace {
		return false
	}

	// Verify destPort is owned by destCR
	destMatches := (destPortCRUID != "" && destPortCRUID == string(destCR.UID)) ||
		(destCR.Status.Attachment.ID != "" && destPort.Attachment != nil && destPort.Attachment.Id != nil && *destPort.Attachment.Id == destCR.Status.Attachment.ID) ||
		(destPortName == destCR.Name && destPortNS == destCR.Namespace)
	if !destMatches {
		return false
	}

	sourcePort := r.getBackendPortForCR(sourceCR)
	if sourcePort == nil || sourcePort.Id == nil {
		return false
	}

	// If both resolve to the same NSX port, they do not own distinct ports.
	if *sourcePort.Id == *destPort.Id {
		return false
	}
	// Verify sourcePort is owned by sourceCR
	sourceUID := nsxutil.FindTag(sourcePort.Tags, servicecommon.TagScopeSubnetPortCRUID)
	sourceName := nsxutil.FindTag(sourcePort.Tags, servicecommon.TagScopeSubnetPortCRName)
	sourceNS := nsxutil.FindTag(sourcePort.Tags, servicecommon.TagScopeVMNamespace)
	sourceMatches := (sourceUID != "" && sourceUID == string(sourceCR.UID)) ||
		(sourceUID == "" && sourceName == sourceCR.Name && sourceNS == sourceCR.Namespace)
	return sourceMatches
}

func (r *SubnetPortReconciler) bothCRsHaveDistinctIPs(sourceCR, destCR *v1alpha1.SubnetPort) bool {
	if sourceCR == nil || destCR == nil {
		return false
	}
	if len(sourceCR.Status.NetworkInterfaceConfig.IPAddresses) == 0 ||
		len(destCR.Status.NetworkInterfaceConfig.IPAddresses) == 0 {
		return false
	}
	sourceIPs := sets.New[string]()
	for _, ip := range sourceCR.Status.NetworkInterfaceConfig.IPAddresses {
		cleanIP := strings.Split(strings.TrimSpace(ip.IPAddress), "/")[0]
		if cleanIP != "" {
			sourceIPs.Insert(cleanIP)
		}
	}
	if sourceIPs.Len() == 0 {
		return false
	}
	for _, ip := range destCR.Status.NetworkInterfaceConfig.IPAddresses {
		cleanIP := strings.Split(strings.TrimSpace(ip.IPAddress), "/")[0]
		if cleanIP != "" && sourceIPs.Has(cleanIP) {
			return false
		}
	}
	return true
}

// isPortSuperseded checks if a SubnetPort's backend port has been reused by another SubnetPort CR,
// or if the SubnetPort is a source CR that has been superseded by an active cpVM destination CR
// carrying the reuse-port annotation. If subnetPorts is not provided, it is dynamically listed from the cluster.
// Returns (true, nil) if superseded, (false, nil) if not superseded, or (false, err) if listing SubnetPorts fails.
func (r *SubnetPortReconciler) isPortSuperseded(ctx context.Context, subnetPort *v1alpha1.SubnetPort, subnetPorts []v1alpha1.SubnetPort) (bool, error) {
	if subnetPort == nil || !r.isSupportReusePortEnabled() || !util.IsCPVM(subnetPort.Labels) {
		return false, nil
	}
	if reused, err := r.isPortReused(ctx, subnetPort); err != nil || reused {
		return reused, err
	}

	// Durable takeover metadata takes precedence over stale source status.
	if migratedPort := r.SubnetPortService.GetSubnetPortByOriginUID(subnetPort.GetUID()); migratedPort != nil {
		ownerUID := nsxutil.FindTag(migratedPort.Tags, servicecommon.TagScopeSubnetPortCRUID)
		if ownerUID != "" && ownerUID != string(subnetPort.UID) {
			if active, err := r.portOwnerIsActive(ctx, migratedPort, subnetPorts); err != nil || active {
				return active, err
			}
		}
	}

	if subnetPorts == nil && r.Client != nil {
		spList := &v1alpha1.SubnetPortList{}
		if err := r.Client.List(ctx, spList, client.MatchingFields{subnetPortReuseTargetIndexKey: subnetPort.Namespace + "/" + subnetPort.Name}); err != nil {
			log.Error(err, "failed to list SubnetPorts for supersession check", "SubnetPort", subnetPort.Name)
			return false, err
		}
		subnetPorts = spList.Items
	}
	for i := range subnetPorts {
		sp := &subnetPorts[i]
		if !sp.ObjectMeta.DeletionTimestamp.IsZero() || !util.IsCPVM(sp.Labels) || sp.UID == subnetPort.UID {
			continue
		}
		oldNs, oldName, err := util.ParseReusePortAnnotation(sp.Annotations[servicecommon.AnnotationReusePort])
		if err != nil || oldNs != subnetPort.Namespace || oldName != subnetPort.Name {
			continue
		}
		// Retain the status fallback for restored destinations with changed attachments,
		// but do not supersede independently allocated source/destination ports.
		if r.bothCRsOwnDistinctBackendPorts(subnetPort, sp) || r.bothCRsHaveDistinctIPs(subnetPort, sp) {
			continue
		}
		if len(sp.Status.NetworkInterfaceConfig.IPAddresses) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// isPortReferencedByReusePort checks if a SubnetPort is referenced by an active cpVM SubnetPort CR with reuse-port annotation,
// or by an active origin CR during rollback/restore, or matched by an active cpVM CR's attachment ID.
// This is used during garbage collection and CR deletion to protect the physical NSX SubnetPort
// from being deleted while an active cpVM CR depends on it.
func (r *SubnetPortReconciler) isPortReferencedByReusePort(ctx context.Context, port *model.VpcSubnetPort, subnetPorts []v1alpha1.SubnetPort) (bool, error) {
	if port == nil || !r.isSupportReusePortEnabled() {
		return false, nil
	}
	portName := nsxutil.FindTag(port.Tags, servicecommon.TagScopeSubnetPortCRName)
	portNS := nsxutil.FindTag(port.Tags, servicecommon.TagScopeVMNamespace)
	originUID := nsxutil.FindTag(port.Tags, servicecommon.TagScopeOriginCRUID)

	for i := range subnetPorts {
		sp := &subnetPorts[i]
		if !sp.ObjectMeta.DeletionTimestamp.IsZero() || !util.IsCPVM(sp.Labels) {
			continue
		}
		// If origin CR exists in cluster, it references this port (restore/rollback scenario)
		if originUID != "" && string(sp.UID) == originUID {
			return true, nil
		}
		// Skip superseded source SubnetPort CRs so their stale attachment ID does not
		// prevent cleanup when the active destination CR is deleted.
		if superseded, err := r.isPortSuperseded(ctx, sp, subnetPorts); err != nil {
			return false, err
		} else if superseded {
			continue
		}
		if reusePort, ok := sp.Annotations[servicecommon.AnnotationReusePort]; ok {
			if oldNs, oldName, err := util.ParseReusePortAnnotation(reusePort); err == nil {
				if portNS != "" && portName != "" && oldNs == portNS && oldName == portName {
					return true, nil
				}
			}
		}
		if sp.Status.Attachment.ID != "" && port.Attachment != nil && port.Attachment.Id != nil &&
			*port.Attachment.Id == sp.Status.Attachment.ID {
			return true, nil
		}
	}
	return false, nil
}

func (r *SubnetPortReconciler) reclaimOrphanedPort(ctx context.Context, subnetPort *v1alpha1.SubnetPort) (*model.VpcSubnetPort, error) {
	if !r.isSupportReusePortEnabled() || !util.IsCPVM(subnetPort.Labels) || r.SubnetPortService == nil || r.SubnetPortService.SubnetPortStore == nil {
		return nil, nil
	}
	var candidatePort *model.VpcSubnetPort
	if portByOrigin, _ := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByOriginUID(subnetPort.GetUID()); portByOrigin != nil {
		candidatePort = portByOrigin
	} else if subnetPort.Status.Attachment.ID != "" {
		candidatePort = r.SubnetPortService.GetSubnetPortByAttachmentID(subnetPort.Status.Attachment.ID)
	}
	if candidatePort == nil || candidatePort.Id == nil || *candidatePort.Id == "" || candidatePort.ParentPath == nil || *candidatePort.ParentPath == "" {
		return nil, nil
	}
	portName := nsxutil.FindTag(candidatePort.Tags, servicecommon.TagScopeSubnetPortCRName)
	portNS := nsxutil.FindTag(candidatePort.Tags, servicecommon.TagScopeVMNamespace)
	portCRUID := nsxutil.FindTag(candidatePort.Tags, servicecommon.TagScopeSubnetPortCRUID)
	isOrphaned := false
	if r.Client != nil && portNS != "" && portName != "" {
		active, err := r.portOwnerIsActive(ctx, candidatePort, nil)
		if err != nil {
			return nil, err
		}
		isOrphaned = !active
	} else if portCRUID != "" && portCRUID != string(subnetPort.UID) {
		isOrphaned = true
	}
	if isOrphaned {
		log.Info("Detected restore scenario for cpVM SubnetPort, realigning port tags to restored CR",
			"SubnetPort", subnetPort.Name, "UID", subnetPort.UID, "OriginUID", subnetPort.UID, "PortID", *candidatePort.Id)
		return candidatePort, nil
	}
	return nil, nil
}

// isCpvmPort reports whether a backend VpcSubnetPort represents a Control Plane VM (cpVM) port.
// It checks for LabelCPVM tag or TagScopeOriginCRUID tag (which is present on migrated/reclaimed cpVM ports).
func isCpvmPort(port *model.VpcSubnetPort) bool {
	if port == nil {
		return false
	}
	return nsxutil.FindTag(port.Tags, servicecommon.LabelCPVM) == "true" || nsxutil.FindTag(port.Tags, servicecommon.TagScopeOriginCRUID) != ""
}

// setupWithManager sets up the controller with the Manager.
func (r *SubnetPortReconciler) setupWithManager(mgr ctrl.Manager) error {
	namespacePredicate := common.VPCNamespacePredicate(r.Client)
	if r.SubnetPortService.NSXConfig.NetworkMigrationEnabled() {
		namespacePredicate = common.SubnetPortNamespacePredicate(r.Client)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.SubnetPort{}).
		WithEventFilter(namespacePredicate).
		WithOptions(
			controller.Options{
				MaxConcurrentReconciles: common.NumReconcile(),
				RateLimiter: &ratelimiter.LoggingRateLimiter{
					TypedRateLimiter: workqueue.DefaultTypedControllerRateLimiter[reconcile.Request](),
				},
			}).
		Watches(&vmv1alpha1.VirtualMachine{},
			handler.EnqueueRequestsFromMapFunc(r.vmMapFunc),
			builder.WithPredicates(predicate.LabelChangedPredicate{})).
		Watches(&v1.Pod{},
			handler.EnqueueRequestsFromMapFunc(r.podMapFunc),
			builder.WithPredicates(podPredicate)).
		Watches(&v1alpha1.AddressBinding{},
				handler.EnqueueRequestsFromMapFunc(r.addressBindingMapFunc)).
		Complete(r) // TODO: watch the virtualmachine event and update the labels on NSX subnet port.
}

func (r *SubnetPortReconciler) SetupFieldIndexers(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &v1alpha1.SubnetPort{}, subnetPortReuseTargetIndexKey, subnetPortReuseTargetIndexFunc); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &v1alpha1.SubnetPort{}, util.SubnetPortNamespaceVMIndexKey, subnetPortNamespaceVMIndexFunc); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &v1alpha1.SubnetPort{}, util.SubnetPortNamespacePodIndexKey, subnetPortNamespacePodIndexFunc); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &v1alpha1.AddressBinding{}, util.AddressBindingNamespaceVMIndexKey, addressBindingNamespaceVMIndexFunc); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &v1alpha1.AddressBinding{}, util.AddressBindingIPAddressAllocationNameIndexKey, addressBindingIPAddressAllocationNameIndexFunc); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &v1alpha1.SubnetPort{}, "spec.subnet", subnetPortSubnetIndexFunc); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &v1alpha1.SubnetPort{}, util.SubnetPortMACInNeed, subnetPortMACInNeedIndexFunc); err != nil {
		return err
	}
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &v1alpha1.Subnet{}, util.SubnetAssociatedResource, subnetAssociatedResourceIndexFunc); err != nil {
		return err
	}
	return nil
}

func (r *SubnetPortReconciler) vmMapFunc(ctx context.Context, vm client.Object) []reconcile.Request {
	subnetPortList := &v1alpha1.SubnetPortList{}
	var requests []reconcile.Request
	spIndexValue := fmt.Sprintf("%s/%s", vm.GetNamespace(), vm.GetName())
	err := retry.OnError(retry.DefaultRetry, func(err error) bool {
		return err != nil
	}, func() error {
		err := r.Client.List(ctx, subnetPortList, client.MatchingFields{util.SubnetPortNamespaceVMIndexKey: spIndexValue})
		return err
	})
	if err != nil {
		log.Error(err, "failed to list subnetport in VM handler", "VM", spIndexValue)
		return requests
	}
	for _, subnetPort := range subnetPortList.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      subnetPort.Name,
				Namespace: subnetPort.Namespace,
			},
		})
	}
	return requests
}

func (r *SubnetPortReconciler) podMapFunc(ctx context.Context, pod client.Object) []reconcile.Request {
	subnetPortList := &v1alpha1.SubnetPortList{}
	var requests []reconcile.Request
	spIndexValue := fmt.Sprintf("%s/%s", pod.GetNamespace(), pod.GetName())
	err := retry.OnError(retry.DefaultRetry, func(err error) bool {
		return err != nil
	}, func() error {
		err := r.Client.List(ctx, subnetPortList, client.MatchingFields{util.SubnetPortNamespacePodIndexKey: spIndexValue})
		return err
	})
	if err != nil {
		log.Error(err, "failed to list subnetport in Pod handler", "Pod", spIndexValue)
		return requests
	}
	for _, subnetPort := range subnetPortList.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      subnetPort.Name,
				Namespace: subnetPort.Namespace,
			},
		})
	}
	return requests
}

// EnableRestoreMode enables restore-specific cleanup before RestoreReconcile runs.
func (r *SubnetPortReconciler) EnableRestoreMode() {
	r.restoreMode = true
}

func (r *SubnetPortReconciler) RestoreReconcile() error {
	restoreList, err := r.getRestoreList()
	if err != nil {
		err = fmt.Errorf("failed to get SubnetPort restore list: %w", err)
		return err
	}
	var errorList []error
	r.restoreMode = true
	r.vksVMWebhookFailed = false
	for _, key := range restoreList {
		result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		if err != nil || common.IsReconcileResultRequeue(result) {
			errorList = append(errorList, fmt.Errorf("failed to restore SubnetPort %s, error: %w", key, err))
		}
	}
	if len(errorList) > 0 {
		return fmt.Errorf("errors found in SubnetPort restore: %v", errorList)
	}
	return nil
}

func (r *SubnetPortReconciler) getRestoreList() ([]types.NamespacedName, error) {
	nsxSubnetPortCRIDs := r.SubnetPortService.SubnetPortStore.ListIndexFuncValues(servicecommon.TagScopeSubnetPortCRUID)
	nsxSegmentPortCRIDs := sets.New[string]()
	if store := r.SubnetPortService.SegmentPortStore; store != nil && store.Indexer != nil {
		nsxSegmentPortCRIDs = store.ListIndexFuncValues(servicecommon.TagScopeSubnetPortCRUID)
	}
	restoreList := []types.NamespacedName{}
	subnetPortList := &v1alpha1.SubnetPortList{}
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	if err := reader.List(context.TODO(), subnetPortList); err != nil {
		return restoreList, err
	}
	for _, subnetport := range subnetPortList.Items {
		// Skip SubnetPort if it is pending deletion
		if !subnetport.ObjectMeta.DeletionTimestamp.IsZero() {
			continue
		}
		// Only look up the parent Subnet for realized SubnetPorts.
		if common.IsObjectReady(subnetport.Status.Conditions) {
			subnetCR, _, err := r.getSubnetCR(context.TODO(), &subnetport)
			if err != nil {
				return restoreList, err
			}
			if subnetCR != nil && subnetCR.Annotations[servicecommon.AnnotationSegmentPath] != "" {
				if !nsxSegmentPortCRIDs.Has(string(subnetport.UID)) &&
					subnetport.Status.Attachment.ID != "" && subnetport.Status.NetworkInterfaceConfig.LogicalSwitchUUID != "" {
					restoreList = append(restoreList, types.NamespacedName{Namespace: subnetport.Namespace, Name: subnetport.Name})
				}
				continue
			}
		}
		isPodOwned := common.GetPodNameForSubnetPort(&subnetport) != ""
		if isPodOwned {
			// With Pod V2 disabled, the Pod controller owns Pod port restoration.
			if !nsx.PodV2FeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) {
				continue
			}
			pod, err := common.GetPodForSubnetPort(context.TODO(), reader, &subnetport)
			if err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return restoreList, err
			}
			if common.PodIsDeleted(pod) || !pod.DeletionTimestamp.IsZero() {
				continue
			}

			// A failed Pod write leaves the port Ready with the correct ID,
			// but restore must still retry the notification.
			if hasPendingPodNICReconfiguration(&subnetport.Status) {
				restoreList = append(restoreList, client.ObjectKeyFromObject(&subnetport))
				continue
			}
			hasLegacyMAC := pod.Annotations[servicecommon.AnnotationPodMAC] != ""

			if !nsxSubnetPortCRIDs.Has(string(subnetport.UID)) || subnetport.Status.Attachment.ID == "" || !common.IsObjectReady(subnetport.Status.Conditions) {
				hasSavedState := hasIPAddress(subnetport.Status.NetworkInterfaceConfig.IPAddresses) || subnetport.Status.NetworkInterfaceConfig.MACAddress != ""
				// Leave ports without saved Pod or CR network state for normal reconciliation.
				if !hasLegacyMAC && !hasSavedState {
					log.Debug("Skipping Pod-owned SubnetPort without saved network state in restore", "Namespace", subnetport.Namespace, "SubnetPort", subnetport.Name)
					continue
				}
				restoreList = append(restoreList, types.NamespacedName{Namespace: subnetport.Namespace, Name: subnetport.Name})
			} else {
				// Check Attachment ID consistency even for Ready Pod-owned SubnetPorts
				existingSubnetPorts := r.SubnetPortService.SubnetPortStore.GetByIndex(servicecommon.TagScopeSubnetPortCRUID, string(subnetport.UID))
				if len(existingSubnetPorts) > 0 && existingSubnetPorts[0] != nil && existingSubnetPorts[0].Attachment != nil && existingSubnetPorts[0].Attachment.Id != nil &&
					*existingSubnetPorts[0].Attachment.Id != subnetport.Status.Attachment.ID {
					log.Debug("Restore Pod-owned SubnetPort as the attachment ID is not updated", "Namespace", subnetport.Namespace, "SubnetPort", subnetport.Name)
					restoreList = append(restoreList, types.NamespacedName{Namespace: subnetport.Namespace, Name: subnetport.Name})
				}
			}
			// Skip the general checks for Pod-owned SubnetPorts
			continue
		}

		// Skip superseded source SubnetPort whose port has been reused by another SubnetPort CR
		if r.isSupportReusePortEnabled() && util.IsCPVM(subnetport.Labels) {
			if superseded, err := r.isPortSuperseded(context.TODO(), &subnetport, subnetPortList.Items); err != nil {
				return nil, err
			} else if superseded {
				log.Info("Excluding superseded source SubnetPort from restore list",
					"Namespace", subnetport.Namespace, "Name", subnetport.Name, "UID", subnetport.UID)
				continue
			}
		}
		if len(subnetport.Status.NetworkInterfaceConfig.IPAddresses) > 0 {
			// Restore a SubnetPort if SubnetPort CR has status updated but no corresponding NSX SubnetPort in cache
			if !nsxSubnetPortCRIDs.Has(string(subnetport.GetUID())) {
				restoreList = append(restoreList, types.NamespacedName{Namespace: subnetport.Namespace, Name: subnetport.Name})
				continue
			}
			existingSubnetPorts := r.SubnetPortService.SubnetPortStore.GetByIndex(servicecommon.TagScopeSubnetPortCRUID, string(subnetport.UID))
			if len(existingSubnetPorts) == 0 {
				// Should not reach here
				log.Warn("NSX SubnetPort does not exist in store", "Namespace", subnetport.Namespace, "SubnetPort", subnetport.Name)
				restoreList = append(restoreList, types.NamespacedName{Namespace: subnetport.Namespace, Name: subnetport.Name})
				continue
			}
			if existingSubnetPorts[0] != nil && existingSubnetPorts[0].Attachment != nil && existingSubnetPorts[0].Attachment.Id != nil &&
				*existingSubnetPorts[0].Attachment.Id != subnetport.Status.Attachment.ID {
				log.Debug("Restore SubnetPort as the attachment ID is not updated")
				// Restore the SubnetPort to update Status if it does not save the correct attachment ID
				restoreList = append(restoreList, types.NamespacedName{Namespace: subnetport.Namespace, Name: subnetport.Name})
				continue
			}
		}

		ab := r.SubnetPortService.GetAddressBindingBySubnetPort(&subnetport)
		if ab == nil {
			// The SubnetPort doesn't have related external AddressBinding:
			// create SubnetPort -> backup -> restore
			continue
		}
		if len(ab.Status.IPAddress) == 0 {
			continue
		}
		// The SubnetPort does have related external AddressBinding. We need to check when the AddressBinding was realized, i.e. before the backup or after the backup.
		nsxSubnetPort, err := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(subnetport.GetUID())
		if err != nil {
			return restoreList, err
		}
		if nsxSubnetPort == nil {
			return restoreList, fmt.Errorf("NSX subnet port for SubnetPort CR %s not found", subnetport.UID)
		}
		if nsxSubnetPort.ExternalAddressBinding == nil {
			// The port's external address binding was created after the backup, should be restored:
			// create SubnetPort -> backup -> create external AddressBinding CR -> restore.
			restoreList = append(restoreList, types.NamespacedName{Namespace: subnetport.Namespace, Name: subnetport.Name})
			continue
		}
		if ab.Status.IPAddress != *nsxSubnetPort.ExternalAddressBinding.ExternalIpAddress {
			// The case is as follows:
			// create SubnetPort -> create external AddressBinding CR A (1.1.1.1) -> backup -> delete external AddressBinding CR A -> create external AddressBinding CR B (2.2.2.2) -> restore.
			restoreList = append(restoreList, types.NamespacedName{Namespace: subnetport.Namespace, Name: subnetport.Name})
		}
	}
	return restoreList, nil
}

func (r *SubnetPortReconciler) StartController(mgr ctrl.Manager, hookServer webhook.Server) error {
	if err := r.Start(mgr); err != nil {
		log.Error(err, "failed to create controller", "controller", "SubnetPort")
		return err
	}
	if hookServer != nil {
		hookServer.Register("/validate-crd-nsx-vmware-com-v1alpha1-addressbinding",
			&webhook.Admission{
				Handler: &AddressBindingValidator{
					Client:  mgr.GetClient(),
					decoder: admission.NewDecoder(mgr.GetScheme()),
				},
			})
	}
	go common.GenericGarbageCollector(make(chan bool), servicecommon.SubnetPortGCInterval, r.CollectGarbage)
	return nil
}

func NewSubnetPortReconciler(mgr ctrl.Manager, subnetPortService *subnetport.SubnetPortService, subnetService *subnet.SubnetService, vpcService *vpc.VPCService, ipAddressAllocationService servicecommon.IPAddressAllocationServiceProvider, nodeService servicecommon.NodeServiceReader) *SubnetPortReconciler {
	subnetPortReconciler := &SubnetPortReconciler{
		Client:                     mgr.GetClient(),
		Scheme:                     mgr.GetScheme(),
		APIReader:                  mgr.GetAPIReader(),
		SubnetService:              subnetService,
		SubnetPortService:          subnetPortService,
		VPCService:                 vpcService,
		IpAddressAllocationService: ipAddressAllocationService,
		NodeServiceReader:          nodeService,
		Recorder:                   mgr.GetEventRecorderFor("subnetport-controller"), //nolint:staticcheck // record.EventRecorder; StatusUpdater not on events.EventRecorder yet
	}
	err := subnetPortReconciler.SetupFieldIndexers(mgr)
	if err != nil {
		log.Error(err, "Failed to setup field indexers for the SubnetPort controller")
		os.Exit(1)
	}
	subnetPortReconciler.StatusUpdater = common.NewStatusUpdater(subnetPortReconciler.Client, subnetPortReconciler.SubnetPortService.NSXConfig, subnetPortReconciler.Recorder, MetricResTypeSubnetPort, "SubnetPort", "SubnetPort")
	return subnetPortReconciler
}

// Start setup manager and launch GC
func (r *SubnetPortReconciler) Start(mgr ctrl.Manager) error {
	err := r.setupWithManager(mgr)
	if err != nil {
		return err
	}
	if err := mgr.Add(&subnetPortDNSSync{reconciler: r}); err != nil {
		return err
	}
	go r.pollVIFsPeriodically(make(chan bool))
	return nil
}

// The polling can be stopped by sending a value to the stopCh channel.
func (r *SubnetPortReconciler) pollVIFsPeriodically(stopCh chan bool) {
	var ticker = time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	r.pollAllVIFs()
	for {
		select {
		case <-ticker.C:
			r.pollAllVIFs()
		case <-stopCh:
			log.Info("Stopping VIF polling")
			return
		}
	}

}

// CollectGarbage collect SubnetPort which has been removed from crd.
// it implements the interface GarbageCollector method.
func (r *SubnetPortReconciler) CollectGarbage(ctx context.Context) error {
	// Keep the ownership snapshot and deletions atomic with respect to takeover.
	r.portOwnershipMutex.Lock()
	defer r.portOwnershipMutex.Unlock()
	log.Info("subnetport garbage collector started")
	nsxSubnetPortSet := r.SubnetPortService.ListNSXSubnetPortIDForCR()
	if len(nsxSubnetPortSet) == 0 {
		log.Trace("There is no SubnetPort in store")
	}

	subnetPortList := &v1alpha1.SubnetPortList{}
	if err := r.Client.List(ctx, subnetPortList); err != nil {
		log.Error(err, "failed to list SubnetPort CR for GC")
		return err
	}

	crSubnetPortIDsSet := r.SubnetPortService.ListSubnetPortIDsFromSubnetPorts(subnetPortList.Items)
	segmentPortIDs, err := r.SubnetPortService.ListSegmentPortIDsFromSubnetPorts(subnetPortList.Items)
	if err != nil {
		return err
	}
	crSubnetPortIDsSet = crSubnetPortIDsSet.Union(segmentPortIDs)

	subnetPortUIDSet := sets.New[string]()
	for _, sp := range subnetPortList.Items {
		subnetPortUIDSet.Insert(string(sp.UID))
	}

	var errList []error
	diffSet := nsxSubnetPortSet.Difference(crSubnetPortIDsSet)
	for elem := range diffSet {
		store := r.SubnetPortService.SubnetPortStore
		if store != nil && store.Indexer != nil {
			if nsxSubnetPort := store.GetByKey(elem); nsxSubnetPort != nil &&
				r.SubnetPortService.NSXClient != nil &&
				nsx.StatefulSetPodSubnetPortFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) && common.IsStatefulSetSubnetPort(nsxSubnetPort) {
				log.Info("Skipping SubnetPort GC for StatefulSet subnet port", "NSXSubnetPortID", elem, "statefulset-uid", common.GetStsUID(nsxSubnetPort))
				continue
			}
		}
		port := r.SubnetPortService.GetSubnetPortByID(elem)
		if r.isSupportReusePortEnabled() && port != nil {
			if referenced, err := r.isPortReferencedByReusePort(ctx, port, subnetPortList.Items); err != nil {
				errList = append(errList, err)
				continue
			} else if referenced {
				log.Info("Preserving cpVM SubnetPort during GC because it is referenced by an active cpVM CR",
					"PortID", elem)
				continue
			}
		}
		log.Debug("GC collected SubnetPort CR", "UID", elem)
		r.StatusUpdater.IncreaseDeleteTotal()
		err := r.SubnetPortService.DeletePortById(elem)
		if err != nil {
			errList = append(errList, err)
			r.StatusUpdater.IncreaseDeleteFailTotal()
		} else {
			r.StatusUpdater.IncreaseDeleteSuccessTotal()
		}
	}
	addressBindings, err := r.getAddressBindingList(ctx, nil)
	if err != nil {
		return err
	}
	// NSX rejects deletion of allocations still referenced by a port. Clear
	// stale bindings on surviving ports before deleting their allocations.
	if err := r.reconcileStaleExternalAddressBindings(ctx, subnetPortList.Items, addressBindings.Items); err != nil {
		return errors.Join(append(errList, err)...)
	}
	addressBindingUIDSet := sets.New[string]()
	for _, ab := range addressBindings.Items {
		addressBindingUIDSet.Insert(string(ab.UID))
	}

	nsxIPAddressAllocationList := r.IpAddressAllocationService.ListIPAddressAllocationWithAddressBinding()
	for _, nsxIPAddressAllocation := range nsxIPAddressAllocationList {
		abUID := nsxutil.FindTag(nsxIPAddressAllocation.Tags, servicecommon.TagScopeAddressBindingCRUID)
		spUID := nsxutil.FindTag(nsxIPAddressAllocation.Tags, servicecommon.TagScopeSubnetPortCRUID)
		if addressBindingUIDSet.Has(abUID) && subnetPortUIDSet.Has(spUID) {
			continue
		}
		// Reclaim the NSX IPAddressAllocation if its AddressBinding CR or SubnetPort CR is removed.
		log.Info("GC collected NSX IPAddressAllocation", "nsxIPAddressAllocation", nsxIPAddressAllocation, "AddressBinding.UID", abUID, "SubnetPort.UID", spUID)
		err := r.IpAddressAllocationService.DeleteIPAddressAllocationByNSXResource(nsxIPAddressAllocation)
		if err != nil {
			errList = append(errList, err)
		}
	}

	r.updateAddressBindingStatuses(ctx, addressBindings.Items, nil)
	if len(errList) > 0 {
		return fmt.Errorf("errors found in SubnetPort garbage collection: %s", errList)
	}
	return nil
}

type restoreStatusClient struct {
	client.Client
	reader client.Reader
}

func (c restoreStatusClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*v1alpha1.SubnetPort); ok {
		return c.reader.Get(ctx, key, obj, opts...)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// reconcileStaleExternalAddressBindings removes obsolete allocation references
// on surviving NSX ports before GC deletes the old allocations.
func (r *SubnetPortReconciler) reconcileStaleExternalAddressBindings(ctx context.Context, subnetPorts []v1alpha1.SubnetPort, addressBindings []v1alpha1.AddressBinding) error {
	bindingsByVM := make(map[types.NamespacedName][]v1alpha1.AddressBinding)
	for _, ab := range addressBindings {
		vm := types.NamespacedName{Namespace: ab.Namespace, Name: ab.Spec.VMName}
		bindingsByVM[vm] = append(bindingsByVM[vm], ab)
	}

	type vmPort struct {
		uid   types.UID
		name  string
		iface string
	}
	portsByVM := make(map[types.NamespacedName][]vmPort)
	for i := range subnetPorts {
		sp := &subnetPorts[i]
		vmName, iface, err := common.GetVirtualMachineNameForSubnetPort(sp)
		if err == nil && vmName != "" {
			vm := types.NamespacedName{Namespace: sp.Namespace, Name: vmName}
			portsByVM[vm] = append(portsByVM[vm], vmPort{uid: sp.UID, name: sp.Name, iface: iface})
		}
	}

	var errs []error
	for vm, ports := range portsByVM {
		for _, port := range ports {
			if port.iface == "" {
				continue
			}
			ab, err := subnetport.MatchAddressBinding(bindingsByVM[vm], port.iface, func() (int, error) { return len(ports), nil })
			if errors.Is(err, subnetport.ErrAmbiguousAddressBinding) {
				continue
			}
			if err == nil {
				err = r.clearStaleExternalAddressBinding(ctx, port.uid, ab)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("clear external address binding for SubnetPort %s/%s: %w", vm.Namespace, port.name, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (r *SubnetPortReconciler) clearStaleExternalAddressBinding(ctx context.Context, portUID types.UID, ab *v1alpha1.AddressBinding) error {
	// In normal mode, let reconcile switch live bindings once the target allocation is available.
	if ab != nil && (!r.restoreMode || ab.Spec.IPAddressAllocationName == "") {
		return nil
	}
	ports := r.SubnetPortService.SubnetPortStore.GetByIndex(servicecommon.TagScopeSubnetPortCRUID, string(portUID))
	ports = slices.DeleteFunc(ports, func(port *model.VpcSubnetPort) bool {
		return port.ExternalAddressBinding == nil || ptr.Deref(port.ExternalAddressBinding.AllocatedExternalIpPath, "") == ""
	})
	if len(ports) == 0 {
		return nil
	}

	// A replacement allocation without an NSX object has no path yet.
	// SubnetPort reconciliation attaches it once the allocation is available.
	var desiredPath *string
	if ab != nil {
		key := types.NamespacedName{Namespace: ab.Namespace, Name: ab.Spec.IPAddressAllocationName}
		cr := &v1alpha1.IPAddressAllocation{}
		err := r.Client.Get(ctx, key, cr)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !cr.DeletionTimestamp.IsZero() {
			return nil
		}
		allocation, err := r.IpAddressAllocationService.GetIPAddressAllocationByOwner(cr)
		if err != nil {
			return fmt.Errorf("look up NSX IPAddressAllocation for %s: %w", key, err)
		}
		if allocation != nil {
			desiredPath = allocation.Path
		}
	}

	var errs []error
	for _, port := range ports {
		if ptr.Equal(port.ExternalAddressBinding.AllocatedExternalIpPath, desiredPath) {
			continue
		}
		// Normal reconciliation can reattach the external address referenced by
		// IPAddressAllocationName. Once allocated, that IP remains reserved by its
		// IPAddressAllocation while detached and cannot be claimed by another port.
		if err := r.SubnetPortService.ClearExternalAddressBinding(port); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func setReadyStatusTrue(client client.Client, ctx context.Context, obj client.Object, transitionTime metav1.Time, args ...interface{}) {
	if len(args) != 2 {
		log.Error(nil, "SubnetPortService and isPublicSubnet are needed when updating SubnetPort status")
		return
	}
	subnetPort := obj.(*v1alpha1.SubnetPort)
	subnetPortService := args[0].(*subnetport.SubnetPortService)
	isPublicSubnet := args[1].(bool)
	setSubnetPortReadyStatusTrue(client, ctx, obj, transitionTime)
	setAddressBindingStatusBySubnetPort(client, ctx, subnetPort, subnetPortService, transitionTime, nil, isPublicSubnet)
}

func setSubnetPortReadyStatusTrue(client client.Client, ctx context.Context, obj client.Object, transitionTime metav1.Time) {
	subnetPort := obj.(*v1alpha1.SubnetPort)
	updateSubnetPortStatusConditions(client, ctx, subnetPort, []v1alpha1.Condition{subnetPortReadyCondition(transitionTime)})
}

func subnetPortReadyCondition(transitionTime metav1.Time) v1alpha1.Condition {
	return v1alpha1.Condition{
		Type:               v1alpha1.Ready,
		Status:             v1.ConditionTrue,
		Message:            "NSX subnet port has been successfully created/updated",
		Reason:             "SubnetPortReady",
		LastTransitionTime: transitionTime,
	}
}

func (r *SubnetPortReconciler) setSubnetPortReadyStatusFalse(c client.Client, ctx context.Context, obj client.Object, transitionTime metav1.Time, err error, args ...interface{}) {
	if r.restoreMode && r.APIReader != nil {
		c = restoreStatusClient{Client: c, reader: r.APIReader}
	}
	setSubnetPortReadyStatusFalse(c, ctx, obj, transitionTime, err, args...)
}

func setSubnetPortReadyStatusFalse(client client.Client, ctx context.Context, obj client.Object, transitionTime metav1.Time, err error, args ...interface{}) {
	if len(args) != 3 {
		log.Error(nil, "SubnetPortService, restoreMode, and isPublicSubnet are needed when updating SubnetPort status")
		return
	}
	subnetPort := obj.(*v1alpha1.SubnetPort)
	subnetPortService := args[0].(*subnetport.SubnetPortService)
	restoreMode := args[1].(bool)
	isPublicSubnet := args[2].(bool)
	newConditions := []v1alpha1.Condition{
		{
			Type:   v1alpha1.Ready,
			Status: v1.ConditionFalse,
			Message: fmt.Sprintf(
				"error occurred while processing the SubnetPort CR. Error: %v",
				err,
			),
			Reason:             "SubnetPortNotReady",
			LastTransitionTime: transitionTime,
		},
	}
	updateSubnetPortStatusConditions(client, ctx, subnetPort, newConditions)
	if restoreMode {
		// We need to reserve the Status info on the AddressBinding for the restore.
		return
	}
	setAddressBindingStatusBySubnetPort(client, ctx, subnetPort, subnetPortService, transitionTime, subnetPortRealizationError, isPublicSubnet)
}

func updateSubnetPortStatusConditions(client client.Client, ctx context.Context, subnetPort *v1alpha1.SubnetPort, newConditions []v1alpha1.Condition) {
	retry.OnError(util.K8sClientRetry, func(err error) bool {
		if apierrors.IsNotFound(err) {
			log.Debug("SubnetPort no longer exists, skip status update", "Namespace", subnetPort.Namespace, "SubnetPort", subnetPort.Name)
			return false
		}
		log.Error(err, "Failed to update SubnetPort Status, will retry", "Namespace", subnetPort.Namespace, "SubnetPort", subnetPort.Name)
		return err != nil
	}, func() error {
		latestSubnetPort := &v1alpha1.SubnetPort{}
		if err := client.Get(ctx, types.NamespacedName{Namespace: subnetPort.Namespace, Name: subnetPort.Name}, latestSubnetPort); err != nil {
			return err
		}
		if latestSubnetPort.UID != subnetPort.UID {
			log.Debug("SubnetPort was replaced, skip status update", "Namespace", subnetPort.Namespace, "SubnetPort", subnetPort.Name)
			return nil
		}
		// A stale reconcile must not clear a notification still owed to the Pod.
		if hasPendingPodNICReconfiguration(&latestSubnetPort.Status) {
			return nil
		}
		// subnetPort might be cleared to indicate a change in other fields in status, keep it to make sure
		// the status is updated when conditions are unchanged while other fields are changed.
		latestSubnetPort.Status.Conditions = subnetPort.Status.Conditions
		conditionsUpdated := false
		for i := range newConditions {
			if mergeSubnetPortStatusCondition(latestSubnetPort, &newConditions[i]) {
				conditionsUpdated = true
			}
		}
		fqdnUpdated := !slices.Equal(latestSubnetPort.Status.FQDNs, subnetPort.Status.FQDNs)
		if conditionsUpdated || fqdnUpdated {
			latestSubnetPort.Status.FQDNs = slices.Clone(subnetPort.Status.FQDNs)
			if conditionsUpdated {
				latestSubnetPort.Status.Attachment = subnetPort.Status.Attachment
				latestSubnetPort.Status.NetworkInterfaceConfig = subnetPort.Status.NetworkInterfaceConfig
			}
			log.Info("Updated SubnetPort Status", "Name", latestSubnetPort.Name, "Namespace", latestSubnetPort.Namespace, "Status", latestSubnetPort.Status)
			return client.Status().Update(ctx, latestSubnetPort)
		}
		return nil
	})
}

func mergeSubnetPortStatusCondition(subnetPort *v1alpha1.SubnetPort, newCondition *v1alpha1.Condition) bool {
	matchedCondition := getExistingConditionOfType(newCondition.Type, subnetPort.Status.Conditions)

	if common.IsConditionSemanticEqual(matchedCondition, newCondition) {
		log.Trace("conditions already match", "New Condition", newCondition, "Existing Condition", matchedCondition)
		return false
	}

	if matchedCondition != nil {
		matchedCondition.Reason = newCondition.Reason
		matchedCondition.Message = newCondition.Message
		matchedCondition.Status = newCondition.Status
		matchedCondition.LastTransitionTime = newCondition.LastTransitionTime
	} else {
		subnetPort.Status.Conditions = append(subnetPort.Status.Conditions, *newCondition)
	}
	return true
}

func getExistingConditionOfType(conditionType v1alpha1.ConditionType, existingConditions []v1alpha1.Condition) *v1alpha1.Condition {
	for i := range existingConditions {
		if existingConditions[i].Type == conditionType {
			return &existingConditions[i]
		}
	}
	return nil
}

func (r *SubnetPortReconciler) subnetSetForPort(ctx context.Context, sp *v1alpha1.SubnetPort) (*v1alpha1.SubnetSet, error) {
	if sp.Spec.Subnet != "" {
		return nil, nil
	}
	if sp.Spec.SubnetSet == "" {
		return common.GetDefaultSubnetSetByNamespace(r.Client, sp.Namespace, servicecommon.DefaultVMNetwork)
	}
	set := &v1alpha1.SubnetSet{}
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: sp.Namespace, Name: sp.Spec.SubnetSet}, set); err != nil {
		return nil, err
	}
	return set, nil
}

// getNSXSubnetsForSubnetPort returns the NSX Subnets selected by the parent Subnet or SubnetSet.
func (r *SubnetPortReconciler) getNSXSubnetsForSubnetPort(subnetPort *v1alpha1.SubnetPort, subnetCR *v1alpha1.Subnet, set *v1alpha1.SubnetSet) ([]*model.VpcSubnet, error) {
	if set != nil {
		return common.GetNSXSubnetsForSubnetSet(r.Client, set, r.SubnetService)
	}
	if subnetCR == nil {
		return nil, fmt.Errorf("Subnet CR %s/%s not provided", subnetPort.Namespace, subnetPort.Spec.Subnet)
	}
	nsxSubnet, err := r.SubnetService.GetSubnetByCR(subnetCR)
	if err != nil {
		return nil, err
	}
	return []*model.VpcSubnet{nsxSubnet}, nil
}

// getSubnetBySubnetPort finds the original Subnet by its saved gateway or IP.
func (r *SubnetPortReconciler) getSubnetBySubnetPort(subnetPort *v1alpha1.SubnetPort, subnetCR *v1alpha1.Subnet, set *v1alpha1.SubnetSet) (string, error) {
	subnets, err := r.getNSXSubnetsForSubnetPort(subnetPort, subnetCR, set)
	if err != nil {
		return "", err
	}
	ip := common.SubnetPortRestoreIP(subnetPort.Status.NetworkInterfaceConfig.IPAddresses)
	if ip == nil {
		return "", fmt.Errorf("SubnetPort %s/%s has no persisted IP or gateway to locate its original Subnet", subnetPort.Namespace, subnetPort.Name)
	}
	return common.GetSubnetByIP(subnets, ip)
}

// A shared namespace may create ports on shared resources, but that does not
// authorize allocating from managed parents rejected by their own controllers.
func (r *SubnetPortReconciler) validateSubnetParent(ctx context.Context, parent client.Object) error {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	allowed, err := common.CanReconcileSubnetResource(ctx, reader, parent)
	if err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("SubnetPort parent %s is not eligible for the namespace network provider", client.ObjectKeyFromObject(parent))
	}
	return nil
}

func (r *SubnetPortReconciler) CheckAndGetSubnetPathForSubnetPort(ctx context.Context, subnetPort *v1alpha1.SubnetPort) (existing bool, isStale bool, subnetPath string, subnetSetUID *types.UID, subnetSetLock *sync.RWMutex, interfaceType v1alpha1.IPAddressType, staticIPAllocationType v1alpha1.StaticIPAllocationType, err error) {
	var subnetCR *v1alpha1.Subnet
	subnetCR, isStale, err = r.getSubnetCR(ctx, subnetPort)
	if err != nil {
		log.Error(err, "Failed to get Subnet CR for SubnetPort")
		return
	}
	existingSubnetPort, err := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(subnetPort.GetUID())
	if err != nil {
		log.Error(err, "failed to use the SubnetPort CR to search VpcSubnetPort", "CR UID", subnetPort.GetUID())
		return false, false, "", nil, nil, "", "", err
	}
	if existingSubnetPort == nil {
		for _, ref := range subnetPort.GetOwnerReferences() {
			if ref.Kind == "Pod" && ref.UID != "" {
				if port, errPort := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(ref.UID); errPort == nil && port != nil {
					existingSubnetPort = port
					log.Info("Found existing SubnetPort using owner Pod UID", "podUID", ref.UID, "portID", *port.Id)
					break
				}
			}
		}
	}
	if existingSubnetPort != nil && existingSubnetPort.ParentPath != nil && len(*existingSubnetPort.ParentPath) > 0 {
		subnetPath = *existingSubnetPort.ParentPath
		// If there is a SubnetPath in store, there is a subnetport in NSX, the subnetport is not created first time.
		// For existing SubnetPort, interfaceIPType will be empty. It shall be calculated based on NSX Subnet IPAddressType in the caller.
		log.Debug("NSX SubnetPort had been created, returning the existing NSX Subnet path", "subnetPort.UID", subnetPort.UID, "subnetPath", subnetPath)
		existing = true
		return
	}

	existingSegmentPort, err := r.SubnetPortService.SegmentPortStore.GetSegmentPortByUID(subnetPort.UID)
	if err != nil {
		return
	}
	if existingSegmentPort != nil {
		if existingSegmentPort.ParentPath == nil || *existingSegmentPort.ParentPath == "" {
			err = fmt.Errorf("segment port %s has no parent segment path", *existingSegmentPort.Id)
			return
		}
		var set *v1alpha1.SubnetSet
		set, err = r.subnetSetForPort(ctx, subnetPort)
		if err != nil {
			return
		}
		var subnets []*model.VpcSubnet
		subnets, err = r.getNSXSubnetsForSubnetPort(subnetPort, subnetCR, set)
		if err != nil {
			return
		}
		for _, nsxSubnet := range subnets {
			segmentPath, isSegmentTracking := r.SubnetPortService.GetSegmentTrackingPath(nsxSubnet)
			if !isSegmentTracking || segmentPath != *existingSegmentPort.ParentPath || nsxSubnet.Path == nil || *nsxSubnet.Path == "" {
				continue
			}
			if subnetPath != "" && subnetPath != *nsxSubnet.Path {
				err = fmt.Errorf("multiple tracking Subnets found for segment %s", segmentPath)
				return
			}
			subnetPath = *nsxSubnet.Path
		}
		if subnetPath == "" {
			err = fmt.Errorf("tracking Subnet not found for segment %s", *existingSegmentPort.ParentPath)
			return
		}
		existing = true
		return
	}

	// Check if this is a StatefulSet pod-owned SubnetPort and we can reuse an existing SubnetPort
	if podName := common.GetPodNameForSubnetPort(subnetPort); podName != "" && nsx.StatefulSetPodSubnetPortFeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) {
		pod, errGet := common.GetPodForSubnetPort(ctx, r.Client, subnetPort)
		if errGet != nil {
			return false, false, "", nil, nil, "", "", errGet
		}
		if pod != nil {
			stsUID := subnetport.GetStatefulSetUID(pod)
			if port := r.SubnetPortService.GetExistingSubnetPortForStatefulSetPod(pod.Name, stsUID); port != nil {
				if port.ParentPath != nil {
					subnetPath = *port.ParentPath
				}
				log.Info("Found existing SubnetPort for StatefulSet pod in SubnetPort controller, forcing old subnet", "podName", pod.Name, "stsUID", stsUID, "subnetPath", subnetPath)
				existing = true
				return
			}
		}
	}
	if r.isSupportReusePortEnabled() && util.IsCPVM(subnetPort.Labels) {
		if candidatePort, reclaimErr := r.reclaimOrphanedPort(ctx, subnetPort); reclaimErr != nil {
			return false, false, "", nil, nil, "", "", reclaimErr
		} else if candidatePort != nil {
			subnetPath = *candidatePort.ParentPath
			log.Info("Detected restore scenario for cpVM SubnetPort in CheckAndGetSubnetPathForSubnetPort", "subnetPort.UID", subnetPort.UID, "subnetPath", subnetPath)
			existing = true
			return
		}
	}
	// Check the same parent before either selecting a saved address or
	// allocating a new one. Neither path may recreate ports during deletion.
	subnetSet, err := r.subnetSetForPort(ctx, subnetPort)
	if err != nil {
		return
	}
	if subnetSet != nil && !subnetSet.DeletionTimestamp.IsZero() {
		isStale = true
		if subnetPort.Spec.SubnetSet == "" {
			err = fmt.Errorf("default subnetset %s is being deleted, cannot operate subnetport %s", subnetSet.Name, subnetPort.Name)
		} else {
			err = fmt.Errorf("subnetset %s/%s is being deleted, cannot operate subnetport %s", subnetPort.Namespace, subnetPort.Spec.SubnetSet, subnetPort.Name)
		}
		return
	}

	// When the backend port is gone, a realized Pod must retain its original
	// subnet even if the operator has already restarted in normal mode.
	restoreSubnet := r.restoreMode
	if !restoreSubnet && !r.SubnetPortService.NSXConfig.NetworkMigrationEnabled() &&
		subnetPort.Status.NetworkInterfaceConfig.MACAddress != "" && hasIPAddress(subnetPort.Status.NetworkInterfaceConfig.IPAddresses) &&
		nsx.PodV2FeatureEnabled(r.SubnetPortService.NSXClient, r.SubnetPortService.NSXConfig) && common.GetPodNameForSubnetPort(subnetPort) != "" {
		pod, ownerErr := common.GetPodForSubnetPort(ctx, r.Client, subnetPort)
		if ownerErr != nil {
			return false, false, "", nil, nil, "", "", ownerErr
		}
		restoreSubnet = pod != nil
	}
	if restoreSubnet && len(subnetPort.Status.NetworkInterfaceConfig.IPAddresses) > 0 {
		if subnetSet != nil {
			// Saved addresses have no capacity reservation. Exclude scale-down
			// until the caller has finished recreating the backend port.
			subnetSetUID = &subnetSet.UID
			subnetSetLock = common.RLockSubnetSet(*subnetSetUID)
		}
		subnetPath, err = r.getSubnetBySubnetPort(subnetPort, subnetCR, subnetSet)
		if err != nil {
			return
		}
		existing = true // No new subnet capacity reservation to release.
		return
	}
	if len(subnetPort.Spec.Subnet) > 0 {
		if subnetCR == nil {
			err = fmt.Errorf("failed to get Subnet CR %s/%s", subnetPort.Namespace, subnetPort.Spec.Subnet)
			return
		}
		if r.SubnetPortService.NSXConfig.NetworkMigrationEnabled() {
			if err = r.validateSubnetParent(ctx, subnetCR); err != nil {
				return
			}
		}
		var nsxSubnet *model.VpcSubnet
		nsxSubnet, err = r.SubnetService.GetSubnetByCR(subnetCR)
		if err != nil {
			return
		}
		var canAllocate bool

		interfaceType, err = subnetport.GetDefaultInterfaceIPType(subnetPort.Spec.InterfaceIPType, subnetCR.Spec.IPAddressType)
		if err != nil {
			return
		}
		staticIPAllocationType = common.ResolveEffectiveStaticIPAllocationType(subnetPort.Spec.StaticIPAllocationType, nsxSubnet, interfaceType, subnetPort.Spec.AddressBindings)
		canAllocate, err = r.SubnetPortService.AllocatePortFromSubnet(nsxSubnet, servicecommon.IsSharedSubnet(subnetCR), interfaceType, staticIPAllocationType, subnetPort.Spec.AddressBindings, subnetPort.UID)
		if err != nil {
			return
		}
		if !canAllocate {
			err = fmt.Errorf("Subnet %s is exhausted", *nsxSubnet.Id)
			return
		}
		subnetPath = *nsxSubnet.Path
	} else {
		if r.SubnetPortService.NSXConfig.NetworkMigrationEnabled() {
			if err = r.validateSubnetParent(ctx, subnetSet); err != nil {
				return
			}
		}
		if subnetPort.Spec.InterfaceIPType == "" && subnetSet.Spec.IPAddressType == "" {
			err = fmt.Errorf("waiting for SubnetSet %s/%s IPAddressType calculation", subnetSet.Namespace, subnetSet.Name)
			return
		}
		interfaceType, err = subnetport.GetDefaultInterfaceIPType(subnetPort.Spec.InterfaceIPType, subnetSet.Spec.IPAddressType)
		if err != nil {
			return
		}
		log.Info("Got SubnetSet for SubnetPort CR, allocating the NSX subnet", "subnetSet.Name", subnetSet.Name, "subnetSet.UID", subnetSet.UID, "subnetPort.Name", subnetPort.Name, "subnetPort.UID", subnetPort.UID)
		subnetPath, staticIPAllocationType, subnetSetUID, subnetSetLock, err = common.AllocateSubnetFromSubnetSet(r.Client, r.APIReader, subnetSet, r.VPCService, r.SubnetService, r.SubnetPortService, interfaceType, subnetPort.Spec.StaticIPAllocationType, subnetPort.Spec.AddressBindings, r.SubnetPortService.NSXConfig.NetworkMigrationEnabled(), subnetPort.UID)
		log.Info("Allocated Subnet for SubnetPort", "subnetPath", subnetPath, "subnetPort.Name", subnetPort.Name, "subnetPort.UID", subnetPort.UID)
		if err != nil {
			return
		}
	}
	// Allocation may have recovered a backend port after a committed Patch timed
	// out. Recovery consumes no new capacity and must not release a reservation.
	if r.SubnetPortService.NSXConfig.NetworkMigrationEnabled() {
		if recovered, lookupErr := r.SubnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(subnetPort.UID); lookupErr == nil && recovered != nil && recovered.ParentPath != nil {
			existing = *recovered.ParentPath == subnetPath
		}
	}
	return
}

// realizedBindingsCoverStaticFamilies reports whether realizedBindings has an IP for
// every address family in staticIPAllocationType.
func realizedBindingsCoverStaticFamilies(realizedBindings []model.AddressBindingEntry, staticIPAllocationType v1alpha1.StaticIPAllocationType) bool {
	hasIPv4, hasIPv6 := false, false
	for _, binding := range realizedBindings {
		if binding.Binding == nil || binding.Binding.IpAddress == nil {
			continue
		}
		ip := net.ParseIP(*binding.Binding.IpAddress)
		if ip == nil {
			continue
		}
		if ip.To4() != nil {
			hasIPv4 = true
		} else {
			hasIPv6 = true
		}
	}
	switch staticIPAllocationType {
	case v1alpha1.StaticIPAllocationTypeIPv4:
		return hasIPv4
	case v1alpha1.StaticIPAllocationTypeIPv6:
		return hasIPv6
	case v1alpha1.StaticIPAllocationTypeIPv4IPv6:
		return hasIPv4 && hasIPv6
	default:
		return false
	}
}

func filterDNSResolverIPsByIPType(resolverIPs []string, ipType v1alpha1.IPAddressType) []string {
	if len(resolverIPs) == 0 {
		return nil
	}
	switch ipType {
	case v1alpha1.IPAddressTypeIPv4, v1alpha1.IPAddressTypeIPv6, v1alpha1.IPAddressTypeIPv4IPv6:
	default:
		log.Warn("Skipping DNS resolver IPs for unsupported SubnetPort IP address type", "ipAddressType", ipType)
		return nil
	}
	filtered := make([]string, 0, len(resolverIPs))
	for _, resolverIP := range resolverIPs {
		ip, err := netip.ParseAddr(resolverIP)
		if err != nil {
			log.Warn("Skipping invalid DNS resolver IP from VPC service profile", "resolverIP", resolverIP)
			continue
		}
		if ip.Is4In6() {
			log.Warn("Skipping IPv4-mapped IPv6 DNS resolver IP from VPC service profile", "resolverIP", resolverIP)
			continue
		}
		switch ipType {
		case v1alpha1.IPAddressTypeIPv4:
			if ip.Is4() {
				filtered = append(filtered, resolverIP)
			}
		case v1alpha1.IPAddressTypeIPv6:
			if ip.Is6() {
				filtered = append(filtered, resolverIP)
			}
		case v1alpha1.IPAddressTypeIPv4IPv6:
			if ip.Is4() || ip.Is6() {
				filtered = append(filtered, resolverIP)
			}
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

// networkInterfaceIPAddressesFromRealizedBindings builds one status entry per
// realized binding, plus the shared MAC address. A realized address is kept only
// if its family is statically allocated (staticIPAllocationType) or explicitly
// requested (hasExplicitIPv4/hasExplicitIPv6); otherwise it's an incidental DHCP
// lease and is dropped, since SubnetPort doesn't reconcile on every DHCP renewal
// and the address could go stale in status. This is checked per family, so e.g.
// an explicit static IPv4 binding doesn't also expose an unrelated, DHCP-only
// IPv6 address realized on the same dual-stack port.
func networkInterfaceIPAddressesFromRealizedBindings(realizedBindings []model.AddressBindingEntry, staticIPAllocationType v1alpha1.StaticIPAllocationType, hasExplicitIPv4, hasExplicitIPv6 bool) ([]v1alpha1.NetworkInterfaceIPAddress, string) {
	macAddress := ""
	ipAddresses := make([]v1alpha1.NetworkInterfaceIPAddress, 0, len(realizedBindings))
	for _, binding := range realizedBindings {
		if binding.Binding != nil && binding.Binding.IpAddress != nil {
			if macAddress == "" && binding.Binding.MacAddress != nil {
				trimmedMac := strings.Trim(*binding.Binding.MacAddress, "\"")
				// Ignore placeholder zero MAC so VIF polling can resolve the real VM MAC.
				if trimmedMac != "" && trimmedMac != "00:00:00:00:00:00" {
					macAddress = trimmedMac
				}
			}
			ip := net.ParseIP(*binding.Binding.IpAddress)
			isIPv4 := ip != nil && ip.To4() != nil
			if isIPv4 && !util.StaticIPAllocationTypeIncludesIPv4(staticIPAllocationType) && !hasExplicitIPv4 {
				continue
			}
			if !isIPv4 && !util.StaticIPAllocationTypeIncludesIPv6(staticIPAllocationType) && !hasExplicitIPv6 {
				continue
			}
			ipAddresses = append(ipAddresses, v1alpha1.NetworkInterfaceIPAddress{
				Gateway:   "",
				IPAddress: *binding.Binding.IpAddress,
			})
		}
	}
	return ipAddresses, macAddress
}

func (r *SubnetPortReconciler) updateSubnetStatusOnSubnetPort(subnetPort *v1alpha1.SubnetPort, nsxSubnet *model.VpcSubnet) error {
	subnetPort.Status.NetworkInterfaceConfig.LogicalSwitchUUID = *nsxSubnet.RealizationId
	// Get all gateways from the subnet (may be IPv4, IPv6, or both for dual-stack)
	gatewaysWithPrefixes, err := r.SubnetService.GetAllGatewayPrefixesOfSubnet(nsxSubnet)
	if err != nil {
		return err
	}
	// The gateway can be empty for L2_Only Subnet which has the vlan_connection without gateway
	if len(gatewaysWithPrefixes) == 0 {
		return nil
	}

	var newIPAddresses []v1alpha1.NetworkInterfaceIPAddress
	usedGateways := make([]bool, len(gatewaysWithPrefixes))

	// First pass: Process non-empty IPs and/or non-empty Gateways
	for _, ipConfig := range subnetPort.Status.NetworkInterfaceConfig.IPAddresses {
		// In restore mode, the prefix may already set
		if strings.Contains(ipConfig.IPAddress, "/") {
			// If the IPAddress already has the prefix, just mark gateway as used
			newIPAddresses = append(newIPAddresses, ipConfig)
			for i, gwInfo := range gatewaysWithPrefixes {
				if gwInfo.Gateway == ipConfig.Gateway {
					usedGateways[i] = true
					break
				}
			}
			continue
		}

		if len(ipConfig.IPAddress) > 0 {
			// Update the gateway and prefix in IPAddress
			ip := net.ParseIP(ipConfig.IPAddress)
			if ip == nil {
				return fmt.Errorf("invalid IP address %s", ipConfig.IPAddress)
			}

			for i, gwInfo := range gatewaysWithPrefixes {
				gwCIDR := fmt.Sprintf("%s/%d", gwInfo.Gateway, gwInfo.Prefix)
				_, ipNet, err := net.ParseCIDR(gwCIDR)
				if err != nil {
					// Should not reach here
					return fmt.Errorf("invalid gateway CIDR %s", gwCIDR)
				}
				// Observed for IPv6 single stack SubnetPort, there will be another IPAddress
				// not matching the gateway CIDR in realized state like fe80::650:56ff:fe00:8401,
				// thus we need to filter the ip
				if ipNet.Contains(ip) {
					// Match found
					ipConfig.IPAddress += fmt.Sprintf("/%d", gwInfo.Prefix)
					ipConfig.Gateway = gwInfo.Gateway
					newIPAddresses = append(newIPAddresses, ipConfig)
					usedGateways[i] = true
					break
				}
			}
		} else if len(ipConfig.Gateway) > 0 {
			// For DHCP case, we can have empty IPAddress with non-empty Gateway.
			// If Gateway is already filled, we should keep it in the SubnetPort status.
			newIPAddresses = append(newIPAddresses, ipConfig)
			for i, gwInfo := range gatewaysWithPrefixes {
				if gwInfo.Gateway == ipConfig.Gateway {
					usedGateways[i] = true
					break
				}
			}
		}
	}

	// Second pass: Process empty IPs and empty Gateways
	// For DHCP case, the IPAddress will be empty. We set the unused Gateway in IPAddresses
	for _, ipConfig := range subnetPort.Status.NetworkInterfaceConfig.IPAddresses {
		if len(ipConfig.IPAddress) == 0 && ipConfig.Gateway == "" {
			// Find first unused gateway
			for i, gwInfo := range gatewaysWithPrefixes {
				if !usedGateways[i] {
					ipConfig.Gateway = gwInfo.Gateway
					newIPAddresses = append(newIPAddresses, ipConfig)
					usedGateways[i] = true
					break
				}
			}
		}
	}

	slices.SortFunc(newIPAddresses, func(a, b v1alpha1.NetworkInterfaceIPAddress) int {
		if a.Gateway != b.Gateway {
			return strings.Compare(a.Gateway, b.Gateway)
		}
		return strings.Compare(a.IPAddress, b.IPAddress)
	})

	log.Debug("updateSubnetStatusOnSubnetPort IPAddresses", "before", subnetPort.Status.NetworkInterfaceConfig.IPAddresses, "after", newIPAddresses)
	subnetPort.Status.NetworkInterfaceConfig.IPAddresses = newIPAddresses
	return nil
}

func (r *SubnetPortReconciler) getVirtualMachine(ctx context.Context, subnetPort *v1alpha1.SubnetPort, restoreMode bool) (*vmv1alpha1.VirtualMachine, string, error) {
	vmName, nicName, err := common.GetVirtualMachineNameForSubnetPort(subnetPort)
	if vmName == "" || err != nil {
		return nil, "", err
	}
	vm := &vmv1alpha1.VirtualMachine{}
	namespacedName := types.NamespacedName{
		Name:      vmName,
		Namespace: subnetPort.Namespace,
	}
	// vmoperator webhook may be down if cpvm network is not restored
	// In this case, using Get function from cache Client might be stuck
	// as controller manager keeps retrying as informer sync never succeeds
	if restoreMode {
		err = r.APIReader.Get(ctx, namespacedName, vm)
	} else {
		err = r.Client.Get(ctx, namespacedName, vm)
	}
	if err != nil {
		return nil, "", err
	}
	log.Info("Got VirtualMachine for SubnetPort", "subnetPort.UID", subnetPort.UID, "vmName", vmName, "nicName", nicName, "labels", vm.ObjectMeta.Labels)
	return vm, nicName, nil
}

func subnetPortDNSHostname(subnetPort *v1alpha1.SubnetPort) string {
	if !subnetPortSupportsDNS(subnetPort) {
		return ""
	}
	vmName, interfaceName, err := common.GetVirtualMachineNameForSubnetPort(subnetPort)
	if err != nil || vmName == "" || interfaceName == "" {
		return ""
	}
	hostname := strings.ToLower(vmName + "." + interfaceName + "." + subnetPort.Namespace)
	problems := validation.IsDNS1123Subdomain(hostname)
	for _, label := range strings.Split(hostname, ".") {
		problems = append(problems, validation.IsDNS1123Label(label)...)
	}
	if len(problems) > 0 {
		log.Warn("Skipping DNS auto-record for invalid generated SubnetPort hostname", "hostname", hostname, "validationErrors", strings.Join(problems, "; "))
		return ""
	}
	return hostname
}

func hasVksClusterNameLabel(vm *vmv1alpha1.VirtualMachine) bool {
	if vm == nil || vm.Labels == nil {
		return false
	}
	_, ok := vm.Labels[servicecommon.LabelVksClusterName]
	return ok
}

func (r *SubnetPortReconciler) checkVMWebhookReady(ctx context.Context, vm *vmv1alpha1.VirtualMachine, nicName string) error {
	if vm == nil {
		return nil
	}
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		log.Warn("Retrying dryrun check for VM admission webhook readiness", "Namespace", vm.Namespace, "VM", vm.Name, "error", err)
		return err != nil
	}, func() error {
		return common.UpdateReconfigureNicAnnotation(r.Client, reader, ctx, vm.DeepCopy(), nicName, client.DryRunAll)
	})
}

func (r *SubnetPortReconciler) addressBindingMapFunc(ctx context.Context, obj client.Object) []reconcile.Request {
	ab, ok := obj.(*v1alpha1.AddressBinding)
	if !ok {
		log.Info("Invalid object", "type", reflect.TypeOf(obj))
		return nil
	}
	spList := &v1alpha1.SubnetPortList{}
	spIndexValue := fmt.Sprintf("%s/%s", ab.Namespace, ab.Spec.VMName)
	err := r.Client.List(ctx, spList, client.MatchingFields{util.SubnetPortNamespaceVMIndexKey: spIndexValue})
	if err != nil {
		log.Error(err, "Failed to list SubnetPort from cache", "indexValue", spIndexValue)
		return nil
	}
	if len(spList.Items) == 0 {
		setAddressBindingStatus(r.Client, ctx, ab, metav1.Now(), vmOrInterfaceNotFoundError, "")
		return nil
	}
	// sort by CreationTimestamp
	slices.SortFunc(spList.Items, func(a, b v1alpha1.SubnetPort) int {
		return a.CreationTimestamp.UTC().Compare(b.CreationTimestamp.UTC())
	})
	if ab.Spec.InterfaceName == "" {
		if len(spList.Items) == 1 {
			log.Debug("Enqueue SubnetPort for default AddressBinding", "namespace", ab.Namespace, "name", ab.Name, "SubnetPortName", spList.Items[0].Name, "VM", ab.Spec.VMName)
		} else {
			// Reconcile the oldest SubnetPort to check if the ExternalAddress should be removed.
			log.Info("Found multiple SubnetPorts for a VM, enqueue oldest SubnetPort", "namespace", ab.Namespace, "name", ab.Name, "subnetPortCount", len(spList.Items), "VM", ab.Spec.VMName)
			setAddressBindingStatus(r.Client, ctx, ab, metav1.Now(), multipleInterfaceFoundError, "")
		}
		return []reconcile.Request{{
			NamespacedName: types.NamespacedName{
				Name:      spList.Items[0].Name,
				Namespace: spList.Items[0].Namespace,
			},
		}}
	}
	for i, sp := range spList.Items {
		vm, port, err := common.GetVirtualMachineNameForSubnetPort(&spList.Items[i])
		if err != nil || vm == "" {
			log.Error(err, "Failed to get VM name from SubnetPort", "namespace", sp.Namespace, "name", sp.Name, "annotations", sp.Annotations)
			continue
		}
		if ab.Spec.InterfaceName == port {
			log.Debug("Enqueue SubnetPort for AddressBinding", "namespace", ab.Namespace, "name", ab.Name, "SubnetPortName", spList.Items[0].Name, "VM", ab.Spec.VMName, "port", port)

			return []reconcile.Request{{
				NamespacedName: types.NamespacedName{
					Name:      sp.Name,
					Namespace: sp.Namespace,
				},
			}}
		}
	}
	log.Info("No SubnetPort found for AddressBinding", "namespace", ab.Namespace, "name", ab.Name, "VM", ab.Spec.VMName)
	setAddressBindingStatus(r.Client, ctx, ab, metav1.Now(), vmOrInterfaceNotFoundError, "")
	return nil
}

func (r *SubnetPortReconciler) getAddressBindingList(ctx context.Context, namespace *string) (*v1alpha1.AddressBindingList, error) {
	abList := &v1alpha1.AddressBindingList{}
	var err error
	listOptions := []client.ListOption{}
	if namespace != nil && *namespace != "" {
		listOptions = append(listOptions, client.InNamespace(*namespace))
	}
	if err = r.Client.List(ctx, abList, listOptions...); err != nil {
		return nil, err
	}
	return abList, nil
}

func (r *SubnetPortReconciler) collectAddressBindingGarbage(ctx context.Context, namespace, ipAddress *string) {
	abList, err := r.getAddressBindingList(ctx, namespace)
	if err != nil {
		log.Error(err, "Failed to list AddressBindings from cache")
		return
	}
	r.updateAddressBindingStatuses(ctx, abList.Items, ipAddress)
}

func (r *SubnetPortReconciler) updateAddressBindingStatuses(ctx context.Context, addressBindings []v1alpha1.AddressBinding, ipAddress *string) {
	for i, ab := range addressBindings {
		if ipAddress != nil && ab.Status.IPAddress != *ipAddress {
			continue
		}
		spList := &v1alpha1.SubnetPortList{}
		spIndexValue := fmt.Sprintf("%s/%s", ab.Namespace, ab.Spec.VMName)
		err := r.Client.List(ctx, spList, client.MatchingFields{util.SubnetPortNamespaceVMIndexKey: spIndexValue})
		if err != nil {
			log.Error(err, "Failed to list SubnetPort from cache", "indexValue", spIndexValue)
			continue
		}
		if ab.Spec.InterfaceName == "" && len(spList.Items) > 1 {
			setAddressBindingStatus(r.Client, ctx, &addressBindings[i], metav1.Now(), multipleInterfaceFoundError, "")
			continue
		}
		found := false
		for i, sp := range spList.Items {
			vm, port, err := common.GetVirtualMachineNameForSubnetPort(&spList.Items[i])
			if err != nil || vm == "" {
				log.Error(err, "Failed to get VM name from SubnetPort", "namespace", sp.Namespace, "name", sp.Name, "annotations", sp.Annotations)
				continue
			}
			if ab.Spec.InterfaceName == "" || ab.Spec.InterfaceName == port {
				found = true
				break
			}
		}
		if !found {
			setAddressBindingStatus(r.Client, ctx, &addressBindings[i], metav1.Now(), vmOrInterfaceNotFoundError, "")
		}
	}
}

func setAddressBindingStatusBySubnetPort(client client.Client, ctx context.Context, subnetPort *v1alpha1.SubnetPort, subnetPortService *subnetport.SubnetPortService, transitionTime metav1.Time, e error, isPublicSubnet bool) {
	ipAddress := ""
	if subnetPort.Spec.InterfaceIPType == v1alpha1.IPAddressTypeIPv6 {
		e = errorAddressBindingIPv6NotSupported
	} else if isPublicSubnet {
		e = errorAddressBindingPublicSubnetNotSupported
	} else {
		nsxSubnetPort, err := subnetPortService.SubnetPortStore.GetVpcSubnetPortByUID(subnetPort.GetUID())
		if err != nil {
			log.Error(err, "Failed to get VpcSubnetPort from cache using SubnetPort CR", "CR UID", subnetPort.UID)
			e = err
		} else if nsxSubnetPort == nil {
			log.Info("Missing SubnetPort", "id", subnetPort.UID)
			if e == nil {
				e = vmOrInterfaceNotFoundError
			}
		} else if nsxSubnetPort.ExternalAddressBinding != nil && nsxSubnetPort.ExternalAddressBinding.ExternalIpAddress != nil {
			ipAddress = *nsxSubnetPort.ExternalAddressBinding.ExternalIpAddress
		}
	}
	ab := subnetPortService.GetAddressBindingBySubnetPort(subnetPort)
	if ab == nil {
		log.Info("No AddressBinding for SubnetPort", "namespace", subnetPort.Namespace, "name", subnetPort.Name)
		return
	}
	setAddressBindingStatus(client, ctx, ab, transitionTime, e, ipAddress)
}

func setAddressBindingStatus(client client.Client, ctx context.Context, ab *v1alpha1.AddressBinding, transitionTime metav1.Time, e error, ipAddress string) {
	newConditions := newReadyCondition(resourceTypeAddressBinding, transitionTime, e)
	isUpdated := false
	for i := range newConditions {
		conditionUpdated := false
		ab.Status.Conditions, conditionUpdated = mergeCondition(ab.Status.Conditions, &newConditions[i])
		isUpdated = isUpdated || conditionUpdated
	}
	if ab.Status.IPAddress != ipAddress {
		isUpdated = true
	}
	if isUpdated {
		ab = ab.DeepCopy()
		ab.Status.IPAddress = ipAddress
		err := client.Status().Update(ctx, ab)
		log.Debug("Updated AddressBinding CR status", "namespace", ab.Namespace, "name", ab.Name, "status", ab.Status, "err", err)
	}
}

func newReadyCondition(resourceType string, transitionTime metav1.Time, e error) []v1alpha1.Condition {
	if e == nil {
		return []v1alpha1.Condition{
			{
				Type:               v1alpha1.Ready,
				Status:             v1.ConditionTrue,
				Message:            fmt.Sprintf("%s has been successfully created/updated", resourceType),
				Reason:             fmt.Sprintf("%sReady", resourceType),
				LastTransitionTime: transitionTime,
			},
		}
	}
	return []v1alpha1.Condition{
		{
			Type:               v1alpha1.Ready,
			Status:             v1.ConditionFalse,
			Message:            fmt.Sprintf("error occurred while processing the %s CR. Error: %v", resourceType, e),
			Reason:             fmt.Sprintf("%sNotReady", resourceType),
			LastTransitionTime: transitionTime,
		},
	}
}

func mergeCondition(existingConditions []v1alpha1.Condition, newCondition *v1alpha1.Condition) ([]v1alpha1.Condition, bool) {
	matchedCondition := getExistingConditionOfType(newCondition.Type, existingConditions)
	if common.IsConditionSemanticEqual(matchedCondition, newCondition) {
		log.Trace("Conditions already match", "New Condition", newCondition, "Existing Condition", matchedCondition)
		return existingConditions, false
	}

	if matchedCondition != nil {
		matchedCondition.Reason = newCondition.Reason
		matchedCondition.Message = newCondition.Message
		matchedCondition.Status = newCondition.Status
		matchedCondition.LastTransitionTime = newCondition.LastTransitionTime
	} else {
		existingConditions = append(existingConditions, *newCondition)
	}
	return existingConditions, true
}

func (r *SubnetPortReconciler) pollAllVIFs() {
	log.Info("Starting VIF polling")
	subnetPortList := &v1alpha1.SubnetPortList{}
	// Only list the SubnetPorts which needs to update MAC address in status.
	listOptions := []client.ListOption{
		client.MatchingFields{util.SubnetPortMACInNeed: "true"},
	}
	err := retry.OnError(retry.DefaultRetry, func(err error) bool {
		return err != nil
	}, func() error {
		err := r.Client.List(context.TODO(), subnetPortList, listOptions...)
		return err
	})
	if err != nil {
		log.Error(err, "Failed to list SubnetPort in VIF polling")
		return
	}
	log.Info("Got subnetPortList in VIF polling", "count", len(subnetPortList.Items), "subnetPortList", subnetPortList)
	if len(subnetPortList.Items) == 0 {
		return
	}
	vifStore, err := r.SubnetPortService.GetAllVIFs()
	if err != nil {
		log.Error(err, "Failed to list VIFs in VIF polling")
		return
	}
	for _, subnetPort := range subnetPortList.Items {
		attachmentID := subnetPort.Status.Attachment.ID
		macAddress, err := vifStore.GetMACByAttachmentID(attachmentID)
		if err != nil {
			log.Warn("Failed to get MAC by attachment ID in VIF polling", "AttachmentID", attachmentID, "error", err)
			continue
		}
		log.Info("Got MAC by attachment ID in VIF polling, updating the SubnetPort CR status", "AttachmentID", attachmentID, "MACAddress", macAddress, "SubnetPort.Namespace", subnetPort.Namespace, "SubnetPort.Name", subnetPort.Name, "SubnetPort.Status", subnetPort.Status)
		subnetPort := subnetPort.DeepCopy()
		subnetPort.Status.NetworkInterfaceConfig.MACAddress = macAddress
		err = r.Client.Status().Update(context.TODO(), subnetPort)
		if err != nil {
			log.Error(err, "Failed to update SubnetPort CR status in VIF polling", "SubnetPort.Namespace", subnetPort.Namespace, "SubnetPort.Name", subnetPort.Name)
			continue
		}
		log.Info("Successfully updated SubnetPort CR status in VIF polling", "SubnetPort.Namespace", subnetPort.Namespace, "SubnetPort.Name", subnetPort.Name, "MACAddress", macAddress)
	}
}
