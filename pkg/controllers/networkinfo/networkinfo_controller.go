/* Copyright © 2023 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package networkinfo

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apimachineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	_ "github.com/vmware-tanzu/nsx-operator/pkg/nsx/ratelimiter"
	commonservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	dnsservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/ipblocksinfo"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

const (
	preVPCSyncInterval  = time.Minute * 10
	dnsZoneSyncInterval = time.Minute * 10
)

var (
	log           = logger.Log
	MetricResType = common.MetricResTypeNetworkInfo
)

const (
	NamespaceNetworkReady corev1.NamespaceConditionType = "NamespaceNetworkReady"

	NSReasonVPCNetConfigNotReady string = "VPCNetworkConfigurationNotReady"
	NSReasonVPCNotReady          string = "VPCNotReady"
	NSReasonVPCSnatNotReady      string = "VPCSnatNotReady"

	IPAddressTypeNone v1alpha1.IPAddressType = ""
)

var (
	nsMsgVPCNetCfgGetError        = newNsUnreadyMessage("Error happened to get VPC network configuration: %v", NSReasonVPCNetConfigNotReady)
	nsMsgSystemVPCNetCfgNotFound  = newNsUnreadyMessage("Error happened to get system VPC network configuration: %v", NSReasonVPCNetConfigNotReady)
	nsMsgVPCGwConnectionGetError  = newNsUnreadyMessage("Error happened to validate system VPC gateway connection readiness: %v", NSReasonVPCNetConfigNotReady)
	nsMsgVPCConnectionNotReady    = newNsUnreadyMessage("Neither System VPC gateway nor service cluster is ready", NSReasonVPCNetConfigNotReady)
	nsMsgVPCCreateUpdateError     = newNsUnreadyMessage("Error happened to create or update VPC: %v", NSReasonVPCNotReady)
	nsMsgVPCNsxLBSNotReady        = newNsUnreadyMessage("Error happened to get NSX LBS path in VPC: %v", NSReasonVPCNotReady)
	nsMsgVPCAviSubnetError        = newNsUnreadyMessage("Error happened to get Avi Load balancer Subnet info: %v", NSReasonVPCNotReady)
	nsMsgVPCNSXLBSNATIPError      = newNsUnreadyMessage("Error happened to get NSX Load balancer SNAT IP info: %v", NSReasonVPCNotReady)
	nsMsgVPCGetExtIPBlockError    = newNsUnreadyMessage("Error happened to get external IP blocks: %v", NSReasonVPCNotReady)
	nsMsgVPCNoExternalIPBlock     = newNsUnreadyMessage("System VPC has no external IP blocks", NSReasonVPCNotReady)
	nsMsgVPCAutoSNATDisabled      = newNsUnreadyMessage("SNAT is not enabled in System VPC", NSReasonVPCSnatNotReady)
	nsMsgVPCConnProfileNotReady   = newNsUnreadyMessage("VPC connectivity profile EdgeClusterPaths are not available", NSReasonVPCNetConfigNotReady)
	nsMsgVPCDefaultSNATIPGetError = newNsUnreadyMessage("Default SNAT IP is not allocated in VPC: %v", NSReasonVPCSnatNotReady)
	nsMsgVPCIsReady               = newNsUnreadyMessage("", "")
	nsMsgVPCDNSZonesSyncError     = newNsUnreadyMessage("Failed to sync permitted DNS zones from NSX: %v", NSReasonVPCNotReady)
)

type nsUnreadyMessage struct {
	reason string
	msg    string
}

func newNsUnreadyMessage(msg string, reason string) *nsUnreadyMessage {
	return &nsUnreadyMessage{
		msg:    msg,
		reason: reason,
	}
}

func (m *nsUnreadyMessage) getNSNetworkCondition(options ...interface{}) *corev1.NamespaceCondition {
	cond := &corev1.NamespaceCondition{
		Type:   NamespaceNetworkReady,
		Status: corev1.ConditionTrue,
	}
	if m.reason != "" {
		cond.Status = corev1.ConditionFalse
		cond.Reason = m.reason
		cond.Message = fmt.Sprintf(m.msg, options...)
	}
	return cond
}

// dnsZoneSyncer is the minimal DNS interface needed by NetworkInfoReconciler for VPC DNS zone lookups.
type dnsZoneSyncer interface {
	RefreshDNSZone(path string, bypassStore bool) (string, error)
	SetDNSZoneChangeHandler(func(string))
	SyncDNSZonesByVpcNetworkConfig(vpcConfig *v1alpha1.VPCNetworkConfiguration) (map[string]string, error)
}

// NetworkInfoReconciler NetworkInfoReconcile reconciles a NetworkInfo object
// Actually it is more like a shell, which is used to manage nsx VPC
type NetworkInfoReconciler struct {
	networkSettings     client.Reader
	Client              client.Client
	Scheme              *apimachineryruntime.Scheme
	Service             *vpc.VPCService
	SubnetService       commonservice.SubnetServiceProvider
	DNSRecordService    dnsZoneSyncer
	IPBlocksInfoService *ipblocksinfo.IPBlocksInfoService
	Recorder            record.EventRecorder
	queue               workqueue.TypedRateLimitingInterface[reconcile.Request]
	dnsZoneRefreshQueue workqueue.TypedRateLimitingInterface[string]
	// Serializes DNS snapshots and NetworkInfo writes across reconciles, polls and callbacks.
	dnsZoneSyncMu sync.Mutex
	StatusUpdater common.StatusUpdater
	restoreMode   bool
}

func (r *NetworkInfoReconciler) GetVpcConnectivityProfilePathByVpcPath(vpcPath string) (string, error) {
	return r.Service.GetVpcConnectivityProfilePathByVpcPath(vpcPath)
}

// computeSubnetSetIPAddressType computes the intersection of supervisor IP family and VPC connectivity profile capability
func (r *NetworkInfoReconciler) computeSubnetSetIPAddressType(hasIPv4CIDR, hasIPv6CIDR bool) v1alpha1.IPAddressType {
	var ipTypes []v1alpha1.IPAddressType
	supervisorIPFamily := r.Service.NSXConfig.K8sConfig.GetIPAddressType()
	ipTypes = append(ipTypes, supervisorIPFamily)

	// Determine VPC profile capabilities
	var vpcIPFamily v1alpha1.IPAddressType
	if hasIPv4CIDR && hasIPv6CIDR {
		vpcIPFamily = v1alpha1.IPAddressTypeIPv4IPv6
	} else if hasIPv6CIDR {
		vpcIPFamily = v1alpha1.IPAddressTypeIPv6
	} else if hasIPv4CIDR {
		vpcIPFamily = v1alpha1.IPAddressTypeIPv4
	}
	if vpcIPFamily == "" {
		log.Info("VPC has no IPv4 or IPv6 blocks for default SubnetSet")
		return IPAddressTypeNone
	}
	ipTypes = append(ipTypes, vpcIPFamily)

	// Compute intersection using common utility
	intersectedType, err := common.IntersectIPAddressTypes(ipTypes)
	if err != nil {
		// If no intersection, return empty IPAddressType
		log.Info("No intersection of IP address types found between supervisor and VPC profile", "error", err, "supervisor", supervisorIPFamily, "vpc", vpcIPFamily)
		return IPAddressTypeNone
	}

	return intersectedType
}

// updateDefaultSubnetSet creates or updates the default SubnetSet for a network type.
// autoCreatedIPAddressType: empty string means no compatible IP address type was found;
//                           this triggers deletion of the auto-created SubnetSet if it exists.

func (r *NetworkInfoReconciler) updateDefaultSubnetSet(ctx context.Context, subnetSetType string, ns string, nc *v1alpha1.VPCNetworkConfiguration, hasPrecreatedSubnet bool, autoCreatedIPAddressType v1alpha1.IPAddressType, migrated bool) error {
	if migrated && hasPrecreatedSubnet {
		// Shared defaults are reconciled from their explicit subnet paths by the
		// Namespace controller. A cutover does not authorize deleting an old set.
		return nil
	}
	var name string
	var accessMode v1alpha1.AccessMode
	// TODO: remove this old Label when all other dependencies consume the new label
	switch subnetSetType {
	case commonservice.DefaultPodNetwork:
		name = commonservice.DefaultPodSubnetSet
		accessMode = v1alpha1.AccessMode(v1alpha1.AccessModeProject)
	case commonservice.DefaultVMNetwork:
		name = commonservice.DefaultVMSubnetSet
		accessMode = v1alpha1.AccessMode(v1alpha1.AccessModePrivate)
	}

	if err := retry.OnError(retry.DefaultRetry, func(err error) bool {
		return err != nil
	}, func() error {
		subnetSetCR, err := common.ListDefaultSubnetSet(ctx, r.Client, ns, subnetSetType)
		if err != nil {
			return err
		}
		if subnetSetCR != nil {
			// Delete the default SubnetSet if it is created with auto-created Subnets and the current supported IP address type is not a superset of the SubnetSet IP address type.
			// e.g. if the current supported IP address type is IPv4 or IPv6, and the SubnetSet IP address type is IPv4IPv6, then the SubnetSet shall be deleted and recreated
			existingType := subnetSetCR.Spec.IPAddressType
			if migrated {
				existingType = existingSubnetSetFamily(subnetSetCR)
			}
			if !common.IsSupersetIPAddressTypes(autoCreatedIPAddressType, existingType) && subnetSetCR.Spec.SubnetNames == nil {
				log.Info("Delete default SubnetSet", commonservice.LabelDefaultNetwork, subnetSetType, "Namespace", ns, "existingIPAddressType", subnetSetCR.Spec.IPAddressType, "desiredIPAddressType", autoCreatedIPAddressType)
				err = r.Client.Delete(ctx, subnetSetCR)
				if err != nil {
					return err
				}
			} else {
				// Do nothing if the default SubnetSet already exists and match the desired IP address type.
				log.Debug("Default SubnetSet already exists", commonservice.LabelDefaultNetwork, subnetSetType, "Namespace", ns, "auto-created", subnetSetCR.Spec.SubnetNames == nil)
				return nil
			}
		}
		// Only create the auto-created SubnetSet if there is no pre-created Subnet for default network
		if !hasPrecreatedSubnet && autoCreatedIPAddressType != IPAddressTypeNone {
			spec := v1alpha1.SubnetSetSpec{
				IPAddressType: autoCreatedIPAddressType,
				AccessMode:    accessMode,
			}
			if util.IPAddressTypeIncludesIPv4(autoCreatedIPAddressType) {
				spec.IPv4SubnetSize = nc.Spec.DefaultSubnetSize
			}
			if util.IPAddressTypeIncludesIPv6(autoCreatedIPAddressType) {
				spec.IPv6PrefixLength = nc.Spec.DefaultIPv6PrefixLength
			}
			obj := &v1alpha1.SubnetSet{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      name,
					Labels: map[string]string{
						commonservice.LabelDefaultNetwork: subnetSetType,
						// TODO: remove this old Label when all other dependencies consume the new label
						commonservice.LabelDefaultSubnetSet: common.NetworkSubnetSetNameMap[subnetSetType],
					},
				},
				Spec: spec,
			}
			log.Debug("Create default SubnetSet with auto-created Subnet", commonservice.LabelDefaultNetwork, subnetSetType, "Namespace", ns)
			return r.Client.Create(ctx, obj)
		}
		return nil
	}); err != nil {
		log.Error(err, "Failed to create SubnetSet", "Namespace", ns, "Name", name)
		return err
	}

	return nil
}

func (r *NetworkInfoReconciler) getVPCCreationFailureCondition(err error) *corev1.NamespaceCondition {
	lbsSize := ""
	if r.Service != nil && r.Service.NSXConfig != nil && r.Service.NSXConfig.NsxConfig != nil {
		lbsSize = r.Service.NSXConfig.NsxConfig.GetNSXLBSize()
	}
	return getVPCCreationFailureCondition(err, lbsSize)
}

func (r *NetworkInfoReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	startTime := time.Now()
	defer func() {
		log.Info("Finished reconciling NetworkInfo", "NetworkInfo", req.NamespacedName, "duration(ms)", time.Since(startTime).Milliseconds())
	}()

	r.StatusUpdater.IncreaseSyncTotal()

	networkInfoCR := &v1alpha1.NetworkInfo{}
	if err := r.Client.Get(ctx, req.NamespacedName, networkInfoCR); err != nil {
		if apierrors.IsNotFound(err) {
			if err := r.deleteVPCsByNamespace(ctx, req.Namespace); err != nil {
				r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
				return common.ResultRequeue, err
			}
			r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
			return common.ResultNormal, nil
		}
		log.Error(err, "Unable to fetch NetworkInfo CR", "NetworkInfo", req.NamespacedName)
		return common.ResultRequeue, err
	}

	// Check if the CR is marked for deletion
	if !networkInfoCR.ObjectMeta.DeletionTimestamp.IsZero() {
		r.StatusUpdater.IncreaseDeleteTotal()
		if err := r.deleteVPCsByNamespace(ctx, networkInfoCR.GetNamespace()); err != nil {
			r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
			return common.ResultRequeue, err
		}
		r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
		return common.ResultNormal, nil
	}

	r.StatusUpdater.IncreaseUpdateTotal()

	ns := &corev1.Namespace{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: req.Namespace}, ns); err != nil {
		log.Error(err, "Unable to fetch Namespace", "Namespace", req.Namespace)
		return common.ResultNormal, err
	}
	// Namespace cleanup can delete default SubnetSets before the NetworkInfo is
	// marked for deletion. Do not recreate them while the namespace is terminating.
	if !ns.DeletionTimestamp.IsZero() || ns.Status.Phase == corev1.NamespaceTerminating {
		log.Debug("Skip NetworkInfo create/update for terminating Namespace", "Namespace", req.Namespace)
		return common.ResultNormal, nil
	}
	phase, migrated := common.VPCNetworkingActive, false
	// Restore runs before controller setup and works from the previously
	// realized NetworkInfo objects selected by getRestoreList.
	if !r.restoreMode {
		var err error
		phase, migrated, err = common.NamespaceVPCNetworking(ctx, r.networkSettings, ns)
		if err != nil || phase == common.VPCNetworkingDisabled {
			return common.ResultNormal, err
		}
	}
	bootstrap := phase == common.VPCNetworkingBootstrap
	updateNetworkInfoOnError := setNetworkInfoVPCStatusWithError
	if bootstrap {
		updateNetworkInfoOnError = nil
	}
	setNetworkReady := func(condition *corev1.NamespaceCondition) {
		if !bootstrap {
			setNSNetworkReadyCondition(ctx, r.Client, req.Namespace, condition)
		}
	}
	nc, err := r.getNetworkConfig(ctx, networkInfoCR)
	if err != nil {
		r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, "", updateNetworkInfoOnError, nil)
		setNetworkReady(nsMsgVPCNetCfgGetError.getNSNetworkCondition(err))
		return common.ResultRequeueAfter10sec, err
	}
	if bootstrap {
		if !common.NeedsVPCBootstrap(ns, nc) {
			return common.ResultNormal, nil
		}
		if !vpc.IsPreCreatedVPC(nc) {
			// Dynamic VPCs are reused by namespace UID. Permit a retry of a
			// compatible partial bootstrap, and keep established VPCs intact.
			if len(networkInfoCR.VPCs) > 0 {
				return common.ResultRequeueAfter10sec, fmt.Errorf("cannot bootstrap %s over an established VPC in namespace %s", nc.Name, ns.Name)
			}
			if ns.Annotations[commonservice.AnnotationSharedVPCNamespace] == "" {
				if existing := r.Service.GetCurrentVPCsByNamespace(ctx, ns.Name); len(existing) > 0 {
					current := existing[0]
					if current.Path == nil || path.Dir(path.Dir(*current.Path)) != nc.Spec.NSXProject ||
						!sets.New(current.PrivateIps...).Equal(sets.New(nc.Spec.PrivateIPs...)) {
						return common.ResultRequeueAfter10sec, fmt.Errorf("existing VPC does not match bootstrap configuration %s for namespace %s", nc.Name, ns.Name)
					}
				}
			}
		}
	}

	if migrated {
		if err := common.ValidateCutoverConfig(ns, nc); err != nil {
			setNetworkReady(nsMsgVPCNetCfgGetError.getNSNetworkCondition(err))
			return common.ResultRequeueAfter10sec, err
		}
	}
	ncName := nc.Name
	log.Info("Fetched NetworkConfig from store", "NetworkConfig", ncName)

	namespaceType := common.GetNamespaceType(ns, nc)
	log.Debug("Fetch Namespace for NetworkInfo", "Namespace", ns, "type", namespaceType)

	systemVpcNetCfg := &v1alpha1.VPCNetworkConfiguration{}
	err = r.Client.Get(ctx, types.NamespacedName{Name: commonservice.SystemVPCNetworkConfigurationName}, systemVpcNetCfg)
	if err != nil {
		r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, "Failed to get system VPCNetworkConfiguration", updateNetworkInfoOnError, nil)
		setNetworkReady(nsMsgSystemVPCNetCfgNotFound.getNSNetworkCondition(err))
		return common.ResultRequeueAfter10sec, err
	}

	retryWithSystemVPC := false
	var systemNSCondition *corev1.NamespaceCondition

	gatewayConnectionReady, _ := getGatewayConnectionStatus(systemVpcNetCfg)
	serviceClusterReady, _ := getServiceClusterStatus(systemVpcNetCfg)

	if !gatewayConnectionReady && !serviceClusterReady {
		// Retry after 60s if the gateway connection is not ready in system VPC.
		if ncName != commonservice.SystemVPCNetworkConfigurationName {
			log.Info("Skipping reconciliation due to unready system gateway connection and service cluster", "NetworkInfo", req.NamespacedName)
			setNetworkReady(nsMsgVPCConnectionNotReady.getNSNetworkCondition())
			return common.ResultRequeueAfter60sec, nil
		}

		// Re-check the gateway connection and service cluster readiness in system VPC on NSX.
		connectionStatus, err := r.Service.ValidateConnectionStatus(nc, nc.Spec.VPCConnectivityProfile)
		if err != nil {
			log.Error(err, "Failed to get the connection status")
			r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, fmt.Sprintf("Failed to validate the edge and gateway connection, Project: %s", nc.Spec.NSXProject), updateNetworkInfoOnError, nil)
			setNetworkReady(nsMsgVPCGwConnectionGetError.getNSNetworkCondition(err))
			return common.ResultRequeueAfter10sec, err
		}
		log.Info("Got the connection status", "status", connectionStatus)
		setVPCNetworkConfigurationStatusWithGatewayConnection(ctx, r.Client, systemVpcNetCfg, connectionStatus)
		gatewayConnectionReady = connectionStatus.GatewayConnectionReady
		serviceClusterReady = connectionStatus.ServiceClusterReady

		// Retry after 60s if the gateway connection is still not ready in system VPC.
		if !connectionStatus.GatewayConnectionReady && !connectionStatus.ServiceClusterReady {
			log.Info("Requeue NetworkInfo CR because VPCNetworkConfiguration system is not ready", "connectionStatus", connectionStatus, "req", req)
			retryWithSystemVPC = true
			systemNSCondition = nsMsgVPCConnectionNotReady.getNSNetworkCondition()
		}
	}

	lbProvider, err := r.Service.GetLBProvider()
	if err != nil {
		log.Error(err, "Failed to get LB Provider")
		return common.ResultRequeue, nil
	}
	// Set LBCapability before VPC creation for the system VPC.
	// CreateOrUpdateVPC fails in VNA + NSX-LB + IPv6/DualStack, so without this early
	// check the condition would never be reported when VPC creation errors out.
	var earlyProfile *model.VpcConnectivityProfile
	if ncName == commonservice.SystemVPCNetworkConfigurationName && len(nc.Spec.VPCConnectivityProfile) > 0 {
		var profileErr error
		earlyProfile, profileErr = r.Service.GetVpcConnectivityProfile(nc, nc.Spec.VPCConnectivityProfile)
		if profileErr != nil {
			log.Error(profileErr, "Requeue NetworkInfo CR because failed to get VPC connectivity profile for LBCapability check", "req", req)
			if !retryWithSystemVPC {
				retryWithSystemVPC = true
				systemNSCondition = nsMsgVPCConnProfileNotReady.getNSNetworkCondition()
			}
		} else {
			ipFamily := r.Service.NSXConfig.K8sConfig.GetIPAddressType()
			isVNA, vnaErr := vpc.IsVNAMode(earlyProfile)
			if vnaErr != nil {
				log.Info("Requeue NetworkInfo CR because VPC connectivity profile ServiceGateway/EdgeClusterPaths not available", "req", req)
				if !retryWithSystemVPC {
					retryWithSystemVPC = true
					systemNSCondition = nsMsgVPCConnProfileNotReady.getNSNetworkCondition()
				}
			} else {
				lbCapable := !isVNA || lbProvider != vpc.NSXLB || !util.IPAddressTypeIncludesIPv6(ipFamily)
				setVPCNetworkConfigurationStatusWithLBCapability(ctx, r.Client, systemVpcNetCfg, lbCapable)
			}
		}
	}

	createdVpc, err := r.Service.CreateOrUpdateVPC(ctx, networkInfoCR, nc, lbProvider, serviceClusterReady, r.restoreMode)
	if err != nil {
		cond := r.getVPCCreationFailureCondition(err)
		r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, cond.Message, updateNetworkInfoOnError, nil)
		setNetworkReady(cond)
		return common.ResultRequeueAfter10sec, err
	}

	var privateIPs []string
	var vpcConnectivityProfilePath string
	var nsxLBSPath string
	isPreCreatedVPC := vpc.IsPreCreatedVPC(nc)
	if isPreCreatedVPC {
		privateIPs = createdVpc.PrivateIps
		vpcPath := *createdVpc.Path
		vpcConnectivityProfilePath, err = r.Service.GetVpcConnectivityProfilePathByVpcPath(vpcPath)
		if err != nil {
			r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, fmt.Sprintf("Failed to get VPC connectivity profile path %s", vpcPath), updateNetworkInfoOnError, nil)
			return common.ResultRequeueAfter10sec, err
		}
		// Retrieve NSX lbs path if Supervisor is configuring with NSX LB.
		if lbProvider == vpc.NSXLB && len(vpcConnectivityProfilePath) > 0 {
			nsxLBSPath, err = r.Service.GetLBSsFromNSXByVPC(vpcPath)
			if err != nil {
				r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, fmt.Sprintf("Failed to get NSX LBS path with pre-created VPC %s", vpcPath), updateNetworkInfoOnError, nil)
				setNetworkReady(nsMsgVPCNsxLBSNotReady.getNSNetworkCondition(err))
				return common.ResultRequeueAfter10sec, err
			}
		}
	} else {
		privateIPs = nc.Spec.PrivateIPs
		vpcConnectivityProfilePath = nc.Spec.VPCConnectivityProfile
		nsxLBSPath = r.Service.GetDefaultNSXLBSPathByVPC(*createdVpc.Id)
	}

	snatIP, aviSubnetPath, lbIP := "", "", ""
	var lbBackendIPs []string
	var networkStack v1alpha1.NetworkStackType
	networkStack, err = r.Service.GetNetworkStackFromNC(nc)
	if err != nil {
		r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, "Failed to get Network Stack", updateNetworkInfoOnError, nil)
		setNetworkReady(nsMsgVPCGetExtIPBlockError.getNSNetworkCondition(err))
		return common.ResultRequeueAfter10sec, err
	}

	var vpcConnectivityProfile *model.VpcConnectivityProfile
	// Only process vpcConnectivityProfile-dependent logic if path exists
	if len(vpcConnectivityProfilePath) > 0 {
		if earlyProfile != nil && vpcConnectivityProfilePath == nc.Spec.VPCConnectivityProfile {
			// Reuse the profile already fetched for the early LBCapability check
			// instead of issuing a duplicate GetVpcConnectivityProfile call to NSX.
			vpcConnectivityProfile = earlyProfile
		} else {
			vpcConnectivityProfile, err = r.Service.GetVpcConnectivityProfile(nc, vpcConnectivityProfilePath)
			if err != nil {
				r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, "Failed to get VPC connectivity profile", updateNetworkInfoOnError, nil)
				setNetworkReady(nsMsgVPCGetExtIPBlockError.getNSNetworkCondition(err))
				return common.ResultRequeueAfter10sec, err
			}
		}

		// Check external IP blocks on system VPC network config.
		if ncName == commonservice.SystemVPCNetworkConfigurationName {
			ipFamily := r.Service.NSXConfig.K8sConfig.GetIPAddressType()
			hasExternalIPs := true
			if util.IPAddressTypeIncludesIPv4(ipFamily) {
				hasExternalIPs = len(vpcConnectivityProfile.ExternalIpBlocks) > 0
			}
			if util.IPAddressTypeIncludesIPv6(ipFamily) {
				hasExternalIPs = hasExternalIPs && len(vpcConnectivityProfile.Ipv6Blocks) > 0
			}
			setVPCNetworkConfigurationStatusWithNoExternalIPBlock(ctx, r.Client, systemVpcNetCfg, hasExternalIPs)
			if !hasExternalIPs && !retryWithSystemVPC {
				log.Error(err, "There is no ExternalIPBlock in VPC ConnectivityProfile", "NetworkInfo", req.NamespacedName)
				retryWithSystemVPC = true
				systemNSCondition = nsMsgVPCNoExternalIPBlock.getNSNetworkCondition()
			}
		}

		// currently, auto snat is not exposed, and use default value True
		// checking autosnat to support future extension in VPC configuration
		autoSnatEnabled := vpc.IsEnableAutoSNAT(vpcConnectivityProfile)
		if autoSnatEnabled {
			snatIP, err = r.Service.GetDefaultSNATIP(*createdVpc)
			if err != nil {
				state := &v1alpha1.VPCState{
					Name:                    *createdVpc.DisplayName,
					DefaultSNATIP:           "",
					LoadBalancerIPAddresses: "",
					PrivateIPs:              privateIPs,
				}
				r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, fmt.Sprintf("Failed to read default SNAT IP from VPC: %s", *createdVpc.Id), updateNetworkInfoOnError, state)
				setNetworkReady(nsMsgVPCDefaultSNATIPGetError.getNSNetworkCondition(err))
				return common.ResultRequeueAfter10sec, err
			}
		}
		if ncName == commonservice.SystemVPCNetworkConfigurationName {
			log.Info("Got the AutoSnat status", "autoSnatEnabled", autoSnatEnabled, "networkStack", networkStack, "NetworkInfo", req.NamespacedName)
			setVPCNetworkConfigurationStatusWithSnatEnabled(ctx, r.Client, systemVpcNetCfg, autoSnatEnabled, networkStack)
			// No need to update namespace condition when AutoSnat is false for Tepless mode
			if !autoSnatEnabled && networkStack == v1alpha1.FullStackVPC && !retryWithSystemVPC {
				log.Info("Requeue NetworkInfo CR because VPCNetworkConfiguration system is not ready", "autoSnatEnabled", autoSnatEnabled, "networkStack", networkStack, "req", req)
				retryWithSystemVPC = true
				systemNSCondition = nsMsgVPCAutoSNATDisabled.getNSNetworkCondition()
			}
		}
	}

	autoFamilies := make(map[string]v1alpha1.IPAddressType)
	if migrated {
		// Namespace reconciliation owns the dedicated defaults for these namespace types.
		switch namespaceType {
		case common.SystemNs:
			autoFamilies[commonservice.DefaultVMNetwork] = r.Service.NSXConfig.K8sConfig.GetIPAddressType()
		case common.SVServiceNs:
			autoFamilies[commonservice.DefaultPodNetwork] = r.Service.NSXConfig.K8sConfig.GetIPAddressType()
		}
	}
	if namespaceType == common.NormalNs && !bootstrap {
		// Check private cidr to determine if create default SubnetSet for VM
		hasPrivateCidr := len(privateIPs) > 0
		var hasIPv6Blocks bool
		if vpcConnectivityProfile != nil {
			hasIPv6Blocks = len(vpcConnectivityProfile.Ipv6Blocks) > 0
		} else {
			hasIPv6Blocks = false
		}
		autoCreatedVMIPAddressType := r.computeSubnetSetIPAddressType(hasPrivateCidr, hasIPv6Blocks)
		autoFamilies[commonservice.DefaultVMNetwork] = autoCreatedVMIPAddressType
		log.Debug("IPAddressType for vm default SubnetSet is calculated", "autoCreatedVMIPAddressType", autoCreatedVMIPAddressType, "Namespace", req.Namespace)
		if err := r.updateDefaultSubnetSet(ctx, commonservice.DefaultVMNetwork, req.Namespace, nc, hasVMDefaultSubnets(nc.Spec.Subnets), autoCreatedVMIPAddressType, migrated); err != nil {
			r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, "Failed to create or update default SubnetSet for VM", updateNetworkInfoOnError, nil)
			setNetworkReady(nsMsgVPCCreateUpdateError.getNSNetworkCondition(err))
			return common.ResultNormal, err
		}
		// Check privatetgw IP blocks to determine if create default SubnetSet for Pod
		if vpcConnectivityProfile != nil {
			hasPrivateTgwCidr := len(vpcConnectivityProfile.PrivateTgwIpBlocks) > 0
			autoCreatedPodIPAddressType := r.computeSubnetSetIPAddressType(hasPrivateTgwCidr, hasIPv6Blocks)
			autoFamilies[commonservice.DefaultPodNetwork] = autoCreatedPodIPAddressType
			log.Debug("IPAddressType for pod default SubnetSet is calculated", "autoCreatedPodIPAddressType", autoCreatedPodIPAddressType, "Namespace", req.Namespace)
			if err := r.updateDefaultSubnetSet(ctx, commonservice.DefaultPodNetwork, req.Namespace, nc, hasPodDefaultSubnets(nc.Spec.Subnets), autoCreatedPodIPAddressType, migrated); err != nil {
				r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, "Failed to create or update default SubnetSet for Pod", updateNetworkInfoOnError, nil)
				setNetworkReady(nsMsgVPCCreateUpdateError.getNSNetworkCondition(err))
				return common.ResultNormal, err
			}
		}
	}

	// if lb VPC enabled, read avi subnet path and cidr
	// nsx bug, if set LoadBalancerVpcEndpoint.Enabled to false, when read this VPC back,
	// LoadBalancerVpcEndpoint.Enabled will become a nil pointer.
	if lbProvider == vpc.AVILB && createdVpc.LoadBalancerVpcEndpoint != nil && createdVpc.LoadBalancerVpcEndpoint.Enabled != nil && *createdVpc.LoadBalancerVpcEndpoint.Enabled {
		var aviCIDRs []string
		aviSubnetPath, aviCIDRs, err = r.Service.GetAVISubnetInfo(*createdVpc)
		if err != nil {
			log.Error(err, "Failed to read AVI LB Subnet path and CIDR", "VPC", createdVpc.Id)
			state := &v1alpha1.VPCState{
				Name:                    *createdVpc.DisplayName,
				DefaultSNATIP:           snatIP,
				LoadBalancerIPAddresses: "",
				PrivateIPs:              privateIPs,
			}
			r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, fmt.Sprintf("Failed to read AVI LB Subnet path and CIDR, VPC: %s", *createdVpc.Id), updateNetworkInfoOnError, state)
			setNetworkReady(nsMsgVPCAviSubnetError.getNSNetworkCondition(err))
			return common.ResultRequeueAfter10sec, err
		}
		lbIP = primaryLBIP(aviCIDRs)
		lbBackendIPs = aviCIDRs
	} else if lbProvider == vpc.NSXLB && len(nsxLBSPath) > 0 && len(vpcConnectivityProfilePath) > 0 {
		// Only check SNat IP when LB capability is ready and vpcConnectivityProfile exists.
		var nsxLBSNATIPs []string
		nsxLBSNATIPs, err = r.getNSXLBSNATIP(nc, createdVpc, vpcConnectivityProfilePath, gatewayConnectionReady, serviceClusterReady, networkStack == v1alpha1.VLANBackedVPC)
		if err != nil {
			log.Error(err, "Failed to read NSX LB SNAT IP", "VPC", createdVpc.Id)
			state := &v1alpha1.VPCState{
				Name:                    *createdVpc.DisplayName,
				DefaultSNATIP:           snatIP,
				LoadBalancerIPAddresses: "",
				PrivateIPs:              privateIPs,
			}
			r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, fmt.Sprintf("Failed to read NSX LB Subnet path and CIDR, VPC: %s", *createdVpc.Id), updateNetworkInfoOnError, state)
			setNetworkReady(nsMsgVPCNSXLBSNATIPError.getNSNetworkCondition(err))
			return common.ResultRequeueAfter10sec, err
		}
		lbIP = primaryLBIP(nsxLBSNATIPs)
		lbBackendIPs = nsxLBSNATIPs
	}

	state := &v1alpha1.VPCState{
		Name:                    *createdVpc.DisplayName,
		DefaultSNATIP:           snatIP,
		LoadBalancerIPAddresses: lbIP,
		LoadBalancerBackendIPs:  lbBackendIPs,
		PrivateIPs:              privateIPs,
		NetworkStack:            networkStack,
	}

	syncDNSZones := !bootstrap && r.DNSRecordService != nil && len(nc.Spec.DNSZones) > 0
	var allowedDNSRecordDomains []string
	if syncDNSZones {
		// Serialize the DNS snapshot with its NetworkInfo status update below.
		r.dnsZoneSyncMu.Lock()
		defer r.dnsZoneSyncMu.Unlock()
		zoneMap, zoneSyncErr := r.DNSRecordService.SyncDNSZonesByVpcNetworkConfig(nc)
		if zoneSyncErr != nil {
			r.StatusUpdater.UpdateFail(ctx, networkInfoCR, zoneSyncErr, "Failed to sync DNS zones for VPC network configuration", updateNetworkInfoOnError, state)
			setNetworkReady(nsMsgVPCDNSZonesSyncError.getNSNetworkCondition(zoneSyncErr))
			return common.ResultRequeueAfter10sec, zoneSyncErr
		}
		var missingDNSZones []string
		for path := range sets.New(nc.Spec.DNSZones...) {
			domain, found := zoneMap[path]
			if !found || strings.TrimSpace(domain) == "" {
				missingDNSZones = append(missingDNSZones, path)
			}
		}
		if err := r.updateDNSZonesCondition(ctx, nc, missingDNSZones); err != nil {
			return common.ResultRequeueAfter10sec, err
		}
		for _, domainName := range slices.Sorted(maps.Values(zoneMap)) {
			if domainName != "" {
				allowedDNSRecordDomains = append(allowedDNSRecordDomains, domainName)
			}
		}
	}

	// AKO needs to know the AVI subnet path created by NSX
	if err := setVPCNetworkConfigurationStatusWithLBS(ctx, r.Client, ncName, state.Name, aviSubnetPath, nsxLBSPath, *createdVpc.Path); err != nil {
		// Do not publish the newly created VPC into NetworkInfo until its
		// VPCNetworkConfiguration status has been persisted. Reconcile will retry
		// this status write and only then update NetworkInfo.
		r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, "Failed to update VPCNetworkConfiguration status", nil)
		return common.ResultRequeue, err
	}
	if bootstrap {
		return common.ResultNormal, nil
	}
	if err := setNetworkInfoVPCStatus(r.Client, ctx, networkInfoCR, metav1.Now(), state, allowedDNSRecordDomains); err != nil {
		r.StatusUpdater.UpdateFail(ctx, networkInfoCR, err, "Failed to persist NetworkInfo VPC state", nil)
		setNSNetworkReadyCondition(ctx, r.Client, req.Namespace, nsMsgVPCCreateUpdateError.getNSNetworkCondition(err))
		return common.ResultRequeue, err
	}
	r.StatusUpdater.UpdateSuccess(ctx, networkInfoCR, nil)

	if retryWithSystemVPC {
		setNSNetworkReadyCondition(ctx, r.Client, req.Namespace, systemNSCondition)
		return common.ResultRequeueAfter60sec, nil
	}

	if migrated {
		if err := r.checkDefaultNetworks(ctx, req.Namespace, nc, *createdVpc.Path, autoFamilies); err != nil {
			setNSNetworkReadyCondition(ctx, r.Client, req.Namespace, nsMsgVPCCreateUpdateError.getNSNetworkCondition(err))
			return common.ResultRequeueAfter10sec, err
		}
		if err := updateNSNetworkReadyCondition(ctx, r.Client, req.Namespace, nsMsgVPCIsReady.getNSNetworkCondition()); err != nil {
			return common.ResultRequeue, err
		}
		return common.ResultNormal, nil
	}
	setNSNetworkReadyCondition(ctx, r.Client, req.Namespace, nsMsgVPCIsReady.getNSNetworkCondition())
	return common.ResultNormal, nil
}

func (r *NetworkInfoReconciler) getNSXLBSNATIP(nc *v1alpha1.VPCNetworkConfiguration, createdVpc *model.Vpc, vpcConnectivityProfilePath string, gatewayConnectionReady, serviceClusterReady bool, tepLess bool) ([]string, error) {
	checkGatewayConnection := gatewayConnectionReady
	checkServiceCluster := serviceClusterReady
	// Precreated VPC uses different connectivity profile from system VPC
	// Need to check the profile separately
	if vpc.IsPreCreatedVPC(nc) {
		connectionStatus, err := r.Service.ValidateConnectionStatus(nc, vpcConnectivityProfilePath)
		if err != nil {
			return nil, err
		}
		checkGatewayConnection = connectionStatus.GatewayConnectionReady
		checkServiceCluster = connectionStatus.ServiceClusterReady
	}
	if checkGatewayConnection {
		// CTGW is used for NSX LB
		return r.Service.GetNSXLBSNATIP(*createdVpc, "gateway-interface", tepLess)
	} else if checkServiceCluster {
		// DTGW is used for NSX LB
		return r.Service.GetNSXLBSNATIP(*createdVpc, "service-interface", tepLess)
	}
	return nil, nil
}

// primaryLBIP selects the canonical single IP/CIDR for LoadBalancerIPAddresses following
// the Kubernetes dual-stack convention: prefer IPv4 for dual-stack, fall back to the first
// valid IPv6 entry, and return "" when no valid IP is present.
func primaryLBIP(ips []string) string {
	var firstValid string
	for _, ip := range ips {
		raw := ip
		if idx := strings.Index(ip, "/"); idx != -1 {
			raw = ip[:idx]
		}
		parsed := net.ParseIP(raw)
		if parsed == nil {
			continue
		}
		if parsed.To4() != nil {
			return ip
		}
		if firstValid == "" {
			firstValid = ip
		}
	}
	return firstValid
}

func (r *NetworkInfoReconciler) setupWithManager(mgr ctrl.Manager) error {
	enqueue := func(ctx context.Context, obj client.Object) []ctrl.Request {
		return networkInfosInNamespace(ctx, r.Client, obj.GetNamespace())
	}
	b := ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.NetworkInfo{}).
		WithEventFilter(common.VPCNamespacePredicate(r.Client)).
		WithOptions(
			controller.Options{
				MaxConcurrentReconciles: common.NumReconcile(),
				NewQueue:                r.getQueue,
			}).
		Watches(
			// For created/removed network config, update IPBlocksInfo.
			// For modified network config, currently only support appending ips to private ip blocks,
			// and modifying the pre-created subnets.
			&v1alpha1.VPCNetworkConfiguration{},
			NewVPCNetworkConfigurationHandler(
				mgr.GetClient(),
				r.Service,
				r.IPBlocksInfoService,
			),
			builder.WithPredicates(VPCNetworkConfigurationPredicate)).
		Watches(
			&v1alpha1.SubnetSet{},
			&SubnetSetHandler{Client: mgr.GetClient()},
			builder.WithPredicates(PredicateFuncsSubnetSet))
	var err error
	r.networkSettings, err = common.WatchNetworkSettings(mgr, b, enqueue)
	if err != nil {
		return err
	}
	if r.networkSettings != nil {
		// The target binding may arrive after NetworkSettings, even when a NetworkInfo
		// already exists. Wake that object without relying on another provider change.
		b.Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []ctrl.Request {
			return networkInfosInNamespace(ctx, r.Client, obj.GetName())
		}), builder.WithPredicates(predicate.Funcs{
			CreateFunc:  func(event.CreateEvent) bool { return false },
			DeleteFunc:  func(event.DeleteEvent) bool { return false },
			GenericFunc: func(event.GenericEvent) bool { return false },
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldBinding := e.ObjectOld.GetAnnotations()[commonservice.AnnotationVPCNetworkConfig]
				newBinding := e.ObjectNew.GetAnnotations()[commonservice.AnnotationVPCNetworkConfig]
				oldNNC := e.ObjectOld.GetLabels()[netop.NamespaceNetworkLabelKey]
				newNNC := e.ObjectNew.GetLabels()[netop.NamespaceNetworkLabelKey]
				return newBinding != "" && (oldBinding != newBinding || oldNNC != newNNC) && config.IsVPCNamespace(e.ObjectNew.(*corev1.Namespace))
			},
		}))
	}
	return b.Complete(r)
}

// Start setup manager and launch GC
func (r *NetworkInfoReconciler) Start(mgr ctrl.Manager) error {
	err := r.setupWithManager(mgr)
	if err != nil {
		return err
	}

	// Start a goroutine to periodically sync the pre-created VPC's private IPs to NetworkInfo CR if used.
	go wait.UntilWithContext(context.Background(), r.syncPreCreatedVpcs, preVPCSyncInterval)

	if r.DNSRecordService != nil {
		r.dnsZoneRefreshQueue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
		r.DNSRecordService.SetDNSZoneChangeHandler(r.dnsZoneRefreshQueue.Add)
		if err := mgr.Add(manager.RunnableFunc(r.runDNSZoneRefreshQueue)); err != nil {
			return err
		}
		if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
			wait.UntilWithContext(ctx, func(ctx context.Context) {
				if err := r.syncDNSZones(ctx); err != nil {
					log.Error(err, "Periodic DNS zone synchronization failed")
				}
			}, dnsZoneSyncInterval)
			return nil
		})); err != nil {
			return err
		}
	}
	return nil
}

// syncDNSZones refreshes each zone once per round and patches only the DNS domains.
func (r *NetworkInfoReconciler) syncDNSZones(ctx context.Context) error {
	r.dnsZoneSyncMu.Lock()
	defer r.dnsZoneSyncMu.Unlock()
	return r.syncDNSZonesForPathLocked(ctx, "", nil)
}

type dnsZoneResult struct {
	domain  string
	err     error
	unknown bool
}

// syncDNSZonesForPathLocked requires dnsZoneSyncMu for the complete snapshot and write.
func (r *NetworkInfoReconciler) syncDNSZonesForPathLocked(ctx context.Context, onlyPath string, initial *dnsZoneResult) error {
	if r.DNSRecordService == nil {
		return nil
	}
	networkInfos := &v1alpha1.NetworkInfoList{}
	if err := r.Client.List(ctx, networkInfos); err != nil {
		log.Error(err, "Failed to list NetworkInfos for DNS zone synchronization")
		return err
	}
	zonesByPath := make(map[string]dnsZoneResult)
	if initial != nil && onlyPath != "" {
		zonesByPath[onlyPath] = *initial
	}
	resolveZone := func(path string) dnsZoneResult {
		if result, found := zonesByPath[path]; found {
			return result
		}
		var result dnsZoneResult
		result.domain, result.err = r.DNSRecordService.RefreshDNSZone(path, true)
		if result.err != nil {
			if !isDNSZoneNotFound(result.err) {
				result.unknown = true
				if result.domain != "" {
					log.Error(result.err, "Failed to refresh DNS zone; retaining cached domain", "DNSZone", path)
					result.err = nil
				}
			}
		}
		zonesByPath[path] = result
		return result
	}
	var syncErrors []error
	for _, info := range networkInfos.Items {
		if !info.DeletionTimestamp.IsZero() {
			continue
		}
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &v1alpha1.NetworkInfo{}
			if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&info), current); err != nil {
				return client.IgnoreNotFound(err)
			}
			if !current.DeletionTimestamp.IsZero() || current.UID != info.UID {
				return nil
			}
			nc, err := r.getNetworkConfig(ctx, current)
			if err != nil {
				return err
			}
			if onlyPath != "" && !slices.Contains(nc.Spec.DNSZones, onlyPath) {
				return nil
			}
			var domains []string
			var queryErr error
			seenZones := sets.New[string]()
			for _, path := range nc.Spec.DNSZones {
				if seenZones.Has(path) {
					continue
				}
				seenZones.Insert(path)
				result := resolveZone(path)
				if result.err != nil {
					if !isDNSZoneNotFound(result.err) {
						queryErr = errors.Join(queryErr, result.err)
					}
					continue
				}
				if result.domain != "" {
					domains = append(domains, result.domain)
				}
			}
			slices.Sort(domains)
			domains = slices.Compact(domains)
			// The NSX read can outlive a configuration or namespace binding change.
			latest, err := r.getNetworkConfig(ctx, current)
			if err != nil {
				return err
			}
			if !sameDNSConfigSnapshot(nc, latest) {
				return apierrors.NewConflict(schema.GroupResource{Group: "crd.nsx.vmware.com", Resource: "vpcnetworkconfigurations"}, nc.Name, fmt.Errorf("DNS configuration changed during refresh"))
			}
			if queryErr != nil {
				return queryErr
			}
			if slices.Equal(current.AllowedDNSRecordDomains, domains) {
				return nil
			}
			base := current.DeepCopy()
			current.AllowedDNSRecordDomains = domains
			err = r.Client.Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
			if apierrors.IsConflict(err) {
				// A concurrent writer may have fresher domains. Re-read the zones on retry.
				for _, path := range nc.Spec.DNSZones {
					delete(zonesByPath, path)
				}
			}
			return err
		})
		if err != nil {
			log.Error(err, "Failed to update allowed DNS record domains", "NetworkInfo", client.ObjectKeyFromObject(&info))
			syncErrors = append(syncErrors, err)
		}
	}
	// A configuration can temporarily have no NetworkInfo. Its condition still
	// needs to report a missing zone and recover when the zone returns.
	configs := &v1alpha1.VPCNetworkConfigurationList{}
	if err := r.Client.List(ctx, configs); err != nil {
		return errors.Join(append(syncErrors, err)...)
	}
	for i := range configs.Items {
		nc := &configs.Items[i]
		if !nc.DeletionTimestamp.IsZero() || onlyPath != "" && !slices.Contains(nc.Spec.DNSZones, onlyPath) {
			continue
		}
		var missing []string
		unknown := false
		for path := range sets.New(nc.Spec.DNSZones...) {
			result := resolveZone(path)
			if isDNSZoneNotFound(result.err) {
				missing = append(missing, path)
			} else if result.err != nil {
				unknown = true
				syncErrors = append(syncErrors, result.err)
			}
			unknown = unknown || result.unknown
		}
		if len(missing) > 0 || !unknown {
			if err := r.updateDNSZonesCondition(ctx, nc, missing); err != nil {
				syncErrors = append(syncErrors, err)
			}
		}
	}
	return errors.Join(syncErrors...)
}

func (r *NetworkInfoReconciler) runDNSZoneRefreshQueue(ctx context.Context) error {
	go func() { <-ctx.Done(); r.dnsZoneRefreshQueue.ShutDown() }()
	for {
		path, shutdown := r.dnsZoneRefreshQueue.Get()
		if shutdown {
			return nil
		}
		err := r.handleDNSZoneChange(ctx, path)
		if err != nil && ctx.Err() == nil {
			log.Error(err, "Failed to refresh changed DNS zone", "DNSZone", path)
			r.dnsZoneRefreshQueue.AddRateLimited(path)
		} else {
			r.dnsZoneRefreshQueue.Forget(path)
		}
		r.dnsZoneRefreshQueue.Done(path)
	}
}

// handleDNSZoneChange publishes a forced refresh before another DNS
// synchronization can use an earlier snapshot.
func (r *NetworkInfoReconciler) handleDNSZoneChange(ctx context.Context, path string) error {
	r.dnsZoneSyncMu.Lock()
	defer r.dnsZoneSyncMu.Unlock()
	domain, err := r.DNSRecordService.RefreshDNSZone(path, true)
	if err != nil && !isDNSZoneNotFound(err) {
		return err
	}
	return r.syncDNSZonesForPathLocked(ctx, path, &dnsZoneResult{domain: domain, err: err})
}

func (r *NetworkInfoReconciler) updateDNSZonesCondition(ctx context.Context, snapshot *v1alpha1.VPCNetworkConfiguration, missing []string) error {
	if len(missing) == 0 && len(snapshot.Spec.DNSZones) == 0 && getExistingConditionOfType(v1alpha1.DNSZonesReady, snapshot.Status.Conditions) == nil {
		return nil
	}
	slices.Sort(missing)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &v1alpha1.VPCNetworkConfiguration{}
		if err := r.Client.Get(ctx, client.ObjectKey{Name: snapshot.Name}, current); err != nil {
			return err
		}
		if current.UID != snapshot.UID || current.Generation != snapshot.Generation || !slices.Equal(current.Spec.DNSZones, snapshot.Spec.DNSZones) {
			return apierrors.NewConflict(v1alpha1.Resource("vpcnetworkconfigurations"), snapshot.Name, fmt.Errorf("DNS configuration changed during refresh"))
		}
		condition := v1alpha1.Condition{Type: v1alpha1.DNSZonesReady, Status: corev1.ConditionTrue, Reason: "DNSZonesAvailable"}
		if len(missing) > 0 {
			condition.Status = corev1.ConditionFalse
			condition.Reason = "DNSZoneNotFound"
			condition.Message = fmt.Sprintf("NSX DNS zones not found: %s", strings.Join(missing, ", "))
		}
		if !mergeStatusCondition(&current.Status.Conditions, &condition) {
			return nil
		}
		return r.Client.Status().Update(ctx, current)
	})
}

func sameDNSConfigSnapshot(a, b *v1alpha1.VPCNetworkConfiguration) bool {
	return a.Name == b.Name && a.UID == b.UID && slices.Equal(a.Spec.DNSZones, b.Spec.DNSZones)
}

func isDNSZoneNotFound(err error) bool {
	var missing *dnsservice.DNSZoneNotFoundError
	return errors.As(err, &missing)
}

func (r *NetworkInfoReconciler) listNamespaceCRsNameIDSet(ctx context.Context) (sets.Set[string], sets.Set[string], error) {
	// read all Namespaces from K8s
	namespaces := &corev1.NamespaceList{}
	err := r.Client.List(ctx, namespaces)
	if err != nil {
		return nil, nil, err
	}
	nsSet := sets.Set[string]{}
	idSet := sets.Set[string]{}
	for _, ns := range namespaces.Items {
		// Ignore the terminating Namespaces in the list results.
		if ns.ObjectMeta.DeletionTimestamp.IsZero() {
			nsSet.Insert(ns.Name)
			idSet.Insert(string(ns.UID))
		}
	}
	return nsSet, idSet, nil
}

// CollectGarbage logic for NSX VPC is that:
// 1. list all current existing namespace in kubernetes
// 2. list all the NSX VPC in vpcStore
// 3. loop all the NSX VPC to get its namespace, check if the namespace still exist
// 4. if ns do not exist anymore, delete the NSX VPC resource
// it implements the interface GarbageCollector method.
func (r *NetworkInfoReconciler) CollectGarbage(ctx context.Context) error {
	startTime := time.Now()
	defer func() {
		log.Info("VPC garbage collection completed", "duration(ms)", time.Since(startTime).Milliseconds())
	}()

	// read all NSX VPC from VPC store
	nsxVPCList := r.Service.ListVPC()
	if len(nsxVPCList) == 0 {
		log.Info("No NSX VPCs found in the store, skipping garbage collection")
		return nil
	}

	_, idSet, err := r.listNamespaceCRsNameIDSet(ctx)
	if err != nil {
		log.Error(err, "Failed to list Kubernetes Namespaces for VPC garbage collection")
		return err
	}

	var errList []error
	for i, nsxVPC := range nsxVPCList {
		nsxVPCNamespaceName := filterTagFromNSXVPC(&nsxVPCList[i], commonservice.TagScopeNamespace)
		nsxVPCNamespaceID := filterTagFromNSXVPC(&nsxVPCList[i], commonservice.TagScopeNamespaceUID)
		if idSet.Has(nsxVPCNamespaceID) {
			continue
		}
		log.Info("Garbage collecting NSX VPC object", "VPC", nsxVPC.Id, "Namespace", nsxVPCNamespaceName)
		r.StatusUpdater.IncreaseDeleteTotal()

		if err = r.Service.DeleteVPC(*nsxVPC.Path); err != nil {
			log.Error(err, "Failed to delete NSX VPC", "VPC", nsxVPC.Id, "Namespace", nsxVPCNamespaceName)
			r.StatusUpdater.IncreaseDeleteFailTotal()
			errList = append(errList, err)
			continue
		}

		r.StatusUpdater.IncreaseDeleteSuccessTotal()
		log.Info("Successfully deleted NSX VPC", "VPC", nsxVPC.Id)
	}
	if len(errList) > 0 {
		return fmt.Errorf("errors found in NetworkInfo garbage collection: %s", errList)
	}
	return nil
}

func (r *NetworkInfoReconciler) deleteVPCsByNamespace(ctx context.Context, ns string) error {
	staleVPCs := r.Service.GetVPCsByNamespace(ns)
	if len(staleVPCs) == 0 {
		return nil
	}

	_, idSet, err := r.listNamespaceCRsNameIDSet(ctx)
	if err != nil {
		log.Error(err, "Failed to list Kubernetes Namespaces")
		return fmt.Errorf("failed to list Kubernetes Namespaces while deleting VPCs: %v", err)
	}

	var vpcToDelete []*model.Vpc
	for _, nsxVPC := range staleVPCs {
		namespaceIDofVPC := filterTagFromNSXVPC(nsxVPC, commonservice.TagScopeNamespaceUID)
		if idSet.Has(namespaceIDofVPC) {
			log.Info("Skipping deletion, Namespace still exists in K8s", "Namespace", ns)
			continue
		}
		vpcToDelete = append(vpcToDelete, nsxVPC)
	}
	return r.deleteVPCs(ctx, vpcToDelete, ns)
}

func (r *NetworkInfoReconciler) deleteVPCs(ctx context.Context, staleVPCs []*model.Vpc, ns string) error {
	if len(staleVPCs) == 0 {
		log.Info("There is no VPCs found in store, skipping deletion of NSX VPC", "Namespace", ns)
		return nil
	}
	var deleteErrs []error
	for _, nsxVPC := range staleVPCs {
		if nsxVPC.Path == nil {
			log.Error(nil, "VPC path is nil, skipping", "VPC", nsxVPC)
			continue
		}
		if err := r.Service.DeleteVPC(*nsxVPC.Path); err != nil {
			log.Error(err, "Failed to delete VPC in NSX", "VPC", nsxVPC.Path)
			deleteErrs = append(deleteErrs, fmt.Errorf("failed to delete VPC %s: %w", *nsxVPC.Path, err))
		}
	}
	if len(deleteErrs) > 0 {
		return fmt.Errorf("multiple errors occurred while deleting VPCs: %v", deleteErrs)
	}
	// Update the VPCNetworkConfiguration Status
	vpcNetConfig, err := r.Service.GetVPCNetworkConfigByNamespace(ns)
	if err != nil {
		log.Error(err, "Failed to get VPCNetworkConfig", "Namespace", ns)
		return nil
	}
	if vpcNetConfig != nil {
		updateVPCNetworkConfigurationStatusWithAliveVPCs(ctx, r.Client, vpcNetConfig.Name, r.listVPCsByNetworkConfigName)
	}
	return nil
}

func (r *NetworkInfoReconciler) listVPCsByNetworkConfigName(ncName string) ([]*model.Vpc, error) {
	aliveVPCs := make([]*model.Vpc, 0)
	namespacesUsingNC, err := r.Service.GetNamespacesByNetworkconfigName(ncName)
	if err != nil {
		return aliveVPCs, err
	}
	for _, namespace := range namespacesUsingNC {
		aliveVPCs = append(aliveVPCs, r.Service.GetVPCsByNamespace(namespace)...)
	}
	return aliveVPCs, nil
}

func (r *NetworkInfoReconciler) syncPreCreatedVpcs(ctx context.Context) {
	// Construct a map for the existing NetworkInfo CRs, the key is its Namespace, and the value is
	// the NetworkInfo CR.
	networkInfos := &v1alpha1.NetworkInfoList{}
	err := r.Client.List(ctx, networkInfos)
	if err != nil {
		log.Error(err, "Failed to list NetworkInfos")
		return
	}
	networkInfoMap := make(map[string]v1alpha1.NetworkInfo)
	for _, netInfo := range networkInfos.Items {
		networkInfoMap[netInfo.Namespace] = netInfo
	}

	retry.OnError(util.K8sClientRetry, func(err error) bool {
		return err != nil
	}, func() error {
		nsVpcMap, err := r.Service.GetNamespacesWithPreCreatedVPCs()
		if err != nil {
			return err
		}

		for ns := range nsVpcMap {
			// Continue if no NetworkInfo exists in the Namespace.
			netInfo, found := networkInfoMap[ns]
			if !found {
				continue
			}

			// Note: we don't process the case in this routine if VPC is not ready in a NetworkInfo. The reconciler
			// shall handle this case.
			if len(netInfo.VPCs) == 0 {
				continue
			}

			req := reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      netInfo.Name,
					Namespace: netInfo.Namespace,
				},
			}
			// Always reconcile the precreated VPC to update the
			// PrivateIP, SNAT IP and LBS path
			r.queue.Add(req)
		}
		return nil
	})

}

func (r *NetworkInfoReconciler) getQueue(controllerName string, rateLimiter workqueue.TypedRateLimiter[reconcile.Request]) workqueue.TypedRateLimitingInterface[reconcile.Request] {
	if r.queue == nil {
		r.queue = workqueue.NewTypedRateLimitingQueueWithConfig(rateLimiter, workqueue.TypedRateLimitingQueueConfig[reconcile.Request]{
			Name: controllerName,
		})
	}
	return r.queue
}

func (r *NetworkInfoReconciler) getNetworkConfig(ctx context.Context, networkInfoCR *v1alpha1.NetworkInfo) (*v1alpha1.VPCNetworkConfiguration, error) {
	ncName, err := r.Service.GetNetworkconfigNameFromNS(ctx, networkInfoCR.Namespace)
	if err != nil {
		log.Error(err, "Failed to get NetworkConfig name for VPC when creating NSX VPC", "NetworkInfo", networkInfoCR.Name)
		return nil, err
	}
	nc, _exist, err := r.Service.GetVPCNetworkConfig(ncName)
	if err != nil {
		log.Error(err, "Failed to get VPCNetworkConfig", "Name", ncName)
		return nil, err
	}
	if !_exist {
		log.Error(nil, fmt.Sprintf("NetworkConfig %s does not exist when creating NSX VPC", ncName))
		return nil, fmt.Errorf("NetworkConfig %s not found", ncName)
	}
	return nc, nil
}

func (r *NetworkInfoReconciler) RestoreReconcile() error {
	if !r.Service.NSXClient.NSXCheckVersion(nsx.VPCPreferredDefaultSNATIP) {
		log.Info("NetworkInfo restore is not supported")
		return nil
	}
	restoreList, err := r.getRestoreList()
	if err != nil {
		err = fmt.Errorf("failed to get NetworkInfo restore list: %w", err)
		return err
	}
	var errorList []error
	r.restoreMode = true
	defer func() { r.restoreMode = false }()
	for _, key := range restoreList {
		result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		if err != nil || common.IsReconcileResultRequeue(result) {
			errorList = append(errorList, fmt.Errorf("failed to restore NetworkInfo %s, error: %w", key, err))
		}
	}
	if len(errorList) > 0 {
		return fmt.Errorf("errors found in NetworkInfo restore: %v", errorList)
	}
	return nil
}

func (r *NetworkInfoReconciler) getRestoreList() ([]types.NamespacedName, error) {
	restoreList := []types.NamespacedName{}
	networkInfos := &v1alpha1.NetworkInfoList{}
	err := r.Client.List(context.TODO(), networkInfos)
	if err != nil {
		log.Error(err, "Failed to list NetworkInfos")
		return restoreList, err
	}
	nsPreCreatedVpcMap, err := r.Service.GetNamespacesWithPreCreatedVPCs()
	if err != nil {
		log.Error(err, "Failed to validate pre-created VPC for restore")
		return restoreList, err
	}
	for _, networkInfo := range networkInfos.Items {
		if len(networkInfo.VPCs) == 0 {
			continue
		}
		precreatedVPCPath, ok := nsPreCreatedVpcMap[networkInfo.Namespace]
		if ok {
			// For precreated VPC, if the NSX VPC does not exist, update the Namespace CR status to show the warning
			_, err = r.Service.GetVPCFromNSXByPath(precreatedVPCPath)
			if err != nil {
				if nsxErr, ok := err.(*nsxutil.NSXApiError); ok {
					if nsxErr.Type() == stderrors.ErrorType_NOT_FOUND {
						log.Warn("Precreated VPC does not exist in NSX", "VPC", precreatedVPCPath)
						// update namespace status
						setNSNetworkReadyCondition(context.TODO(), r.Client, networkInfo.Namespace, nsMsgVPCCreateUpdateError.getNSNetworkCondition(fmt.Errorf("pre-created VPC is not found in NSX: %s", precreatedVPCPath)))
						continue
					}
				}
				log.Error(err, "Failed to get VPC from NSX", "VPC", precreatedVPCPath)
				return restoreList, err
			}
			log.Debug("Skip handling the NetworkInfo with pre-created VPC", "NetworkInfo.Name", networkInfo.Name)
			continue
		}
		nsxVPCs := r.Service.GetCurrentVPCsByNamespace(context.TODO(), networkInfo.Namespace)
		if len(nsxVPCs) > 0 && len(nsxVPCs[0].PrivateIps) == len(networkInfo.VPCs[0].PrivateIPs) {
			continue
		}
		// The NSX VPC doesn't exist or the VPC's private_ips had ever been extended after NSX backup and before NSX restore.
		log.Debug("Collected NetworkInfo for restore", "NetworkInfo", networkInfo)
		restoreList = append(
			restoreList,
			types.NamespacedName{
				Namespace: networkInfo.Namespace,
				Name:      networkInfo.Name,
			},
		)
	}
	return restoreList, nil
}

func (r *NetworkInfoReconciler) StartController(mgr ctrl.Manager, _ webhook.Server) error {
	if err := r.Start(mgr); err != nil {
		log.Error(err, "Failed to create networkinfo controller", "controller", "NetworkInfo")
		return err
	}
	go common.GenericGarbageCollector(make(chan bool), commonservice.GCInterval, r.CollectGarbage)
	return nil
}

func NewNetworkInfoReconciler(mgr ctrl.Manager, vpcService *vpc.VPCService, subnetService commonservice.SubnetServiceProvider, ipblocksInfoService *ipblocksinfo.IPBlocksInfoService, dnsRecordService dnsZoneSyncer) *NetworkInfoReconciler {
	networkInfoReconciler := &NetworkInfoReconciler{
		Client:           mgr.GetClient(),
		Scheme:           mgr.GetScheme(),
		SubnetService:    subnetService,
		DNSRecordService: dnsRecordService,
		Recorder:         mgr.GetEventRecorderFor("networkinfo-controller"), //nolint:staticcheck // record.EventRecorder; StatusUpdater not on events.EventRecorder yet
	}
	networkInfoReconciler.Service = vpcService
	networkInfoReconciler.IPBlocksInfoService = ipblocksInfoService
	networkInfoReconciler.StatusUpdater = common.NewStatusUpdater(networkInfoReconciler.Client, networkInfoReconciler.Service.NSXConfig, networkInfoReconciler.Recorder, common.MetricResTypeNetworkInfo, "VPC", "NetworkInfo")
	return networkInfoReconciler
}
