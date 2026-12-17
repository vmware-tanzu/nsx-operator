package subnet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apimachineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnet"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetbinding"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	log                     = logger.Log
	ResultNormal            = common.ResultNormal
	ResultRequeue           = common.ResultRequeue
	ResultRequeueAfter10sec = common.ResultRequeueAfter10sec
	MetricResTypeSubnet     = common.MetricResTypeSubnet
)

// SubnetReconciler reconciles a SubnetSet object
type SubnetReconciler struct {
	Client            client.Client
	APIReader         client.Reader
	Scheme            *apimachineryruntime.Scheme
	SubnetService     *subnet.SubnetService
	SubnetPortService servicecommon.SubnetPortServiceProvider
	VPCService        servicecommon.VPCServiceProvider
	BindingService    *subnetbinding.BindingService
	Recorder          record.EventRecorder
	StatusUpdater     common.StatusUpdater
	queue             workqueue.TypedRateLimitingInterface[reconcile.Request]
	// Each active source maps to a channel closed when its synchronization completes.
	sharedSubnetSyncs sync.Map
	// No association source is installed by default. Inventory naming does not infer Networks.
	NetworkAssociations NetworkPortSettingAssociationSource
}

func (r *SubnetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	startTime := time.Now()
	defer func() {
		log.Info("Finished reconciling Subnet", "Subnet", req.NamespacedName, "duration(ms)", time.Since(startTime).Milliseconds())
	}()

	r.StatusUpdater.IncreaseSyncTotal()
	subnetCR := &v1alpha1.Subnet{}

	if err := r.Client.Get(ctx, req.NamespacedName, subnetCR); err != nil {
		if apierrors.IsNotFound(err) {
			if err := r.deleteSubnetByName(req.Name, req.Namespace); err != nil {
				r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
				return ResultRequeue, err
			}
			r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
			return ResultNormal, nil
		}
		log.Error(err, "Unable to fetch Subnet CR", "req", req.NamespacedName)
		return ResultRequeue, err
	}

	if subnetCR.DeletionTimestamp.IsZero() && r.SubnetService.NSXConfig.NetworkMigrationEnabled() {
		allowed, err := common.CanReconcileSubnetResource(ctx, r.Client, subnetCR)
		if err != nil {
			return ResultRequeue, err
		}
		if !allowed {
			return ResultNormal, nil
		}
	}

	bindingCRs := r.getSubnetBindingCRsBySubnet(ctx, subnetCR)
	if len(bindingCRs) > 0 {
		if !controllerutil.ContainsFinalizer(subnetCR, servicecommon.SubnetFinalizerName) {
			controllerutil.AddFinalizer(subnetCR, servicecommon.SubnetFinalizerName)
			if err := r.Client.Update(ctx, subnetCR); err != nil {
				log.Error(err, "Failed to add the finalizer", "Subnet", req.NamespacedName)
				msgFailAddFinalizer := fmt.Sprintf("Failed to add the finalizer on a Subnet for the reference by SubnetConnectionBindingMap %s", bindingCRs[0].Name)
				r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Failed to add the finalizer on Subnet used by SubnetConnectionBindingMaps", setSubnetReadyStatusFalse, msgFailAddFinalizer)
				return ResultRequeue, err
			}
		}
	} else {
		if controllerutil.ContainsFinalizer(subnetCR, servicecommon.SubnetFinalizerName) {
			controllerutil.RemoveFinalizer(subnetCR, servicecommon.SubnetFinalizerName)
			if err := r.Client.Update(ctx, subnetCR); err != nil {
				log.Error(err, "Failed to delete the finalizer", "Subnet", req.NamespacedName)
				msgFailDelFinalizer := "Failed to remove the finalizer on a Subnet when there is no reference by SubnetConnectionBindingMaps"
				r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Failed to delete the finalizer from Subnet", setSubnetReadyStatusFalse, msgFailDelFinalizer)
				return ResultRequeue, err
			}
		}
	}

	if !subnetCR.DeletionTimestamp.IsZero() {
		r.StatusUpdater.IncreaseDeleteTotal()
		bindingsOnNSX := r.getNSXSubnetBindingsBySubnet(string(subnetCR.UID))
		if len(bindingsOnNSX) > 0 {
			err := fmt.Errorf("failed to delete Subnet CR %s", req.String())
			log.Error(err, "The Subnet CR is used by SubnetConnectionBindingMaps, retrying", "SubnetConnectionBindingMap", bindingsOnNSX[0].GetName())
			deleteMsg := fmt.Sprintf("Subnet is used by SubnetConnectionBindingMap %s and not able to delete", bindingsOnNSX[0].GetName())
			r.setSubnetDeletionFailedStatus(ctx, subnetCR, metav1.Now(), deleteMsg, "SubnetInUse")
			r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
			return ResultRequeue, err
		}

		if err := r.deleteSubnetByID(string(subnetCR.GetUID())); err != nil {
			r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
			return ResultRequeue, err
		}
		r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
		return ResultNormal, nil
	}

	r.StatusUpdater.IncreaseUpdateTotal()

	// Check if this is a shared subnet with associated-resource annotation
	if servicecommon.IsSharedSubnet(subnetCR) {
		associatedResource := subnetCR.Annotations[servicecommon.AnnotationAssociatedResource]
		return r.handleSharedSubnet(ctx, subnetCR, req.NamespacedName, associatedResource)
	}

	// List VPC Info
	vpcInfoList := r.VPCService.ListVPCInfo(req.Namespace)
	if len(vpcInfoList) == 0 {
		log.Info("No VPC info found, requeuing", "Namespace", req.Namespace)
		return ResultRequeueAfter10sec, nil
	}

	// Spec mutation check and update if necessary
	specChanged := false
	var vpcNetworkConfig *v1alpha1.VPCNetworkConfiguration
	var err error
	if subnetCR.Spec.AccessMode == "" {
		subnetCR.Spec.AccessMode, vpcNetworkConfig, err = common.GetDefaultAccessMode(r.VPCService, subnetCR.Namespace)
		if err != nil {
			r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Failed to get default access mode", setSubnetReadyStatusFalse)
			return ResultNormal, err
		}
		specChanged = true
	}

	if subnetCR.Spec.VPCName == "" {
		// Get VPC full ID
		vpcFullID, err := servicecommon.GetVPCFullID(vpcInfoList[0].OrgID, vpcInfoList[0].ProjectID, vpcInfoList[0].VPCID, r.VPCService)
		if err != nil {
			log.Error(err, "Failed to get VPC full ID", "Namespace", subnetCR.Namespace)
			return ResultRequeue, nil
		}
		subnetCR.Spec.VPCName = vpcFullID
		specChanged = true
	}

	if util.IPAddressTypeIncludesIPv4(subnetCR.Spec.IPAddressType) && subnetCR.Spec.IPv4SubnetSize == 0 && !util.ContainsIPv4CIDR(subnetCR.Spec.IPAddresses) {
		err = r.setDefaultIPv4SubnetSizeValue(ctx, subnetCR, vpcNetworkConfig)
		if err != nil {
			return ResultNormal, err
		}
		specChanged = true
	}

	if util.IPAddressTypeIncludesIPv6(subnetCR.Spec.IPAddressType) && subnetCR.Spec.IPv6PrefixLength == 0 && !util.ContainsIPv6CIDR(subnetCR.Spec.IPAddresses) {
		err = r.setDefaultIPv6PrefixLengthValue(ctx, subnetCR, vpcNetworkConfig)
		if err != nil {
			return ResultNormal, err
		}
		specChanged = true
	}

	if subnetCR.Spec.AdvancedConfig.StaticIPAllocation.Enabled == nil {
		subnetCR.Spec.AdvancedConfig.StaticIPAllocation.Enabled = servicecommon.Bool(util.GetDefaultStaticIPAllocation(subnetCR))
		specChanged = true
	}

	if specChanged {
		if err := r.Client.Update(ctx, subnetCR); err != nil {
			r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Failed to update Subnet", setSubnetReadyStatusFalse)
			return ResultRequeue, err
		}
		log.Info("Updated Subnet CR", "Subnet", req.NamespacedName)
	}

	tags := r.SubnetService.GenerateSubnetNSTags(subnetCR)
	if tags == nil {
		log.Error(nil, "Failed to generate Subnet tags", "Subnet", req.NamespacedName)
		return ResultRequeue, errors.New("failed to generate Subnet tags")
	}

	// Create or update the subnet in NSX
	nsxSubnet, err := r.SubnetService.CreateOrUpdateSubnet(subnetCR, vpcInfoList[0], tags)
	if err != nil {
		if errors.As(err, &nsxutil.ExceedTagsError{}) {
			r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Tags limit exceeded", setSubnetReadyStatusFalse)
			return ResultNormal, nil
		}
		var nsxErr *nsxutil.NSXApiError
		if errors.As(err, &nsxErr) && nsxErr.ApiError != nil && nsxErr.ApiError.ErrorCode != nil {
			code := *(nsxErr.ApiError.ErrorCode)
			// User-configuration errors and NSX-version incompatibilities are
			// permanent: no benefit in requeuing until the spec is fixed or
			// NSX is upgraded. The 660000–660011 range covers all mixed-mode
			// IP allocation validation failures (pool range overlap, out-of-CIDR,
			// conflict with reserved ranges, etc.).
			if nsxutil.IsMixedModeIPAllocationError(code) ||
				code == nsxutil.ReservedIPRangesOverlappedErrorCode ||
				code == nsxutil.ReservedIPRangesOutOfSubnetRangeErrorCode ||
				code == nsxutil.MixedModeNotSupportedErrorCode {
				r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Failed to create/update Subnet", setSubnetReadyStatusFalse)
				return ResultNormal, nil
			}
		}
		r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Failed to create/update Subnet", setSubnetReadyStatusFalse)
		return ResultRequeue, err
	}

	if len(subnetCR.Spec.IPBlockNames) == 0 && nsxSubnet != nil && len(nsxSubnet.IpBlocks) > 0 {
		subnetCR.Spec.IPBlockNames = r.SubnetService.IPBlockPathsToNames(nsxSubnet.IpBlocks)
		if err := r.Client.Update(ctx, subnetCR); err != nil {
			r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Failed to update Subnet IPBlockNames", setSubnetReadyStatusFalse)
			return ResultRequeue, err
		}
		log.Info("Updated Subnet CR with allocated IPBlockNames", "Subnet", req.NamespacedName, "IPBlockNames", subnetCR.Spec.IPBlockNames)
	}
	// Update status
	updated, err := r.updateSubnetStatus(subnetCR)
	if err != nil {
		r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Failed to update Subnet status", setSubnetReadyStatusFalse)
		return ResultRequeue, err
	}
	if updated {
		// If the Subnet Status is updated, clear the conditions to ensure the status is updated anyway
		subnetCR.Status.Conditions = nil
	}
	r.StatusUpdater.UpdateSuccess(ctx, subnetCR, setSubnetReadyStatusTrue)
	return ctrl.Result{}, nil
}

func (r *SubnetReconciler) setDefaultIPv4SubnetSizeValue(ctx context.Context, subnetCR *v1alpha1.Subnet, vpcNetworkConfig *v1alpha1.VPCNetworkConfiguration) error {
	var err error
	if vpcNetworkConfig == nil {
		vpcNetworkConfig, err = common.GetVpcNetworkConfig(r.VPCService, subnetCR.Namespace)
		if err != nil {
			log.Error(err, "Failed to set default subnet size", "Namespace", subnetCR.Namespace)
			r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Failed to find VPCNetworkConfig", setSubnetReadyStatusFalse)
			return err
		}
	}
	subnetCR.Spec.IPv4SubnetSize = vpcNetworkConfig.Spec.DefaultSubnetSize
	return nil
}

func (r *SubnetReconciler) setDefaultIPv6PrefixLengthValue(ctx context.Context, subnetCR *v1alpha1.Subnet, vpcNetworkConfig *v1alpha1.VPCNetworkConfiguration) error {
	var err error
	if vpcNetworkConfig == nil {
		vpcNetworkConfig, err = common.GetVpcNetworkConfig(r.VPCService, subnetCR.Namespace)
		if err != nil {
			log.Error(err, "Failed to set default IPv6 prefix length", "Namespace", subnetCR.Namespace)
			r.StatusUpdater.UpdateFail(ctx, subnetCR, err, "Failed to find VPCNetworkConfig", setSubnetReadyStatusFalse)
			return err
		}
	}
	subnetCR.Spec.IPv6PrefixLength = vpcNetworkConfig.Spec.DefaultIPv6PrefixLength
	return nil
}

func (r *SubnetReconciler) deleteSubnetByID(subnetID string) error {
	nsxSubnets := r.SubnetService.SubnetStore.GetByIndex(servicecommon.TagScopeSubnetCRUID, subnetID)
	return r.deleteSubnets(nsxSubnets)
}

func (r *SubnetReconciler) deleteSubnets(nsxSubnets []*model.VpcSubnet) error {
	if len(nsxSubnets) == 0 {
		return nil
	}
	for _, nsxSubnet := range nsxSubnets {
		portNumbers := len(r.SubnetPortService.GetPortsOfSubnet(*nsxSubnet.Path))
		if portNumbers > 0 {
			err := fmt.Errorf("cannot delete Subnet %s, still attached by %d port(s)", *nsxSubnet.Id, portNumbers)
			log.Error(err, "Delete Subnet from NSX failed")
			return err
		}
		if err := r.SubnetService.DeleteSubnet(*nsxSubnet); err != nil {
			log.Error(err, "Failed to delete Subnet", "ID", *nsxSubnet.Id)
			return err
		}
		r.SubnetPortService.DeletePortCount(*nsxSubnet.Path)
		log.Info("Successfully deleted Subnet", "ID", *nsxSubnet.Id)
	}
	log.Info("Successfully cleaned Subnets", "subnetCount", len(nsxSubnets))
	return nil
}

func (r *SubnetReconciler) deleteSubnetByName(name, ns string) error {
	// Since shared subnets are not in the store, we can enter this function safely
	nsxSubnets := r.SubnetService.ListSubnetByName(ns, name)
	return r.deleteSubnets(nsxSubnets)
}

func (r *SubnetReconciler) updateSubnetStatus(obj *v1alpha1.Subnet) (bool, error) {
	nsxSubnets := r.SubnetService.GetSubnetsByIndex(servicecommon.TagScopeSubnetCRUID, string(obj.GetUID()))
	if len(nsxSubnets) == 0 {
		return false, fmt.Errorf("failed to get NSX Subnet from store")
	}
	nsxSubnet := nsxSubnets[0]
	statusList, err := r.SubnetService.GetSubnetStatus(nsxSubnet)
	if err != nil {
		return false, err
	}
	updatedStatus := obj.Status.DeepCopy()
	updatedStatus.NetworkAddresses = updatedStatus.NetworkAddresses[:0]
	updatedStatus.GatewayAddresses = updatedStatus.GatewayAddresses[:0]
	updatedStatus.DHCPServerAddresses = updatedStatus.DHCPServerAddresses[:0]
	for _, status := range statusList {
		if status.NetworkAddress == nil {
			return false, fmt.Errorf("status NetworkAddress is nil for NSX Subnet %s", *nsxSubnet.Id)
		}
		if status.GatewayAddress == nil {
			return false, fmt.Errorf("status GatewayAddress is nil for NSX Subnet %s", *nsxSubnet.Id)
		}
		updatedStatus.NetworkAddresses = append(updatedStatus.NetworkAddresses, *status.NetworkAddress)
		updatedStatus.GatewayAddresses = append(updatedStatus.GatewayAddresses, *status.GatewayAddress)
		// DHCPServerAddress is only for the Subnet with DHCP enabled
		if status.DhcpServerAddress != nil {
			updatedStatus.DHCPServerAddresses = append(updatedStatus.DHCPServerAddresses, *status.DhcpServerAddress)
		}
	}
	changed := r.hasStatusChanged(&obj.Status, updatedStatus)
	obj.Status = *updatedStatus
	return changed, nil
}

// handleSharedSubnet manages a shared subnet annotated with an associated resource.
// It first tries to get the NSX subnet from the cache.
// If not found, it retrieves the subnet from the NSX API.
// The function updates the Subnet CR status and adds the subnet to the polling queue for regular updates.
func (r *SubnetReconciler) handleSharedSubnet(ctx context.Context, subnetCR *v1alpha1.Subnet, namespacedName client.ObjectKey, associatedResource string) (ctrl.Result, error) {
	done, started := r.tryStartSharedSubnetSync(associatedResource)
	if !started {
		return ResultRequeueAfter10sec, nil
	}
	defer r.finishSharedSubnetSync(associatedResource, done)

	log.Info("Subnet has associated-resource annotation, skipping NSX Subnet creation", "Subnet", namespacedName, "AssociatedResource", associatedResource)

	// Get NSX subnet from cache or API
	nsxSubnet, err := r.SubnetService.GetNSXSubnetFromCacheOrAPI(associatedResource, false)
	if err != nil {
		r.SubnetService.InvalidatePortSettingsCache(associatedResource)
		r.updateSharedSubnetWithError(ctx, namespacedName, associatedResource, err, "Failed to get NSX Subnet for associated resource")
		return ResultRequeue, err
	}

	// Get subnet status from cache or API
	statusList, err := r.SubnetService.GetSubnetStatusFromCacheOrAPI(nsxSubnet, associatedResource)
	if err != nil {
		r.SubnetService.InvalidatePortSettingsCache(associatedResource)
		// Use updateSharedSubnetWithError for consistency with pollAllSharedSubnets
		r.updateSharedSubnetWithError(ctx, namespacedName, associatedResource, err, "NSX subnet status")
		return ResultRequeue, err
	}

	// Update the status with the NSX subnet information and set shared to true
	if err := r.updateSubnetIfNeeded(ctx, subnetCR, nsxSubnet, statusList, namespacedName); err != nil {
		log.Error(err, "Failed to update Subnet status", "Subnet", namespacedName)
		return ResultRequeue, err
	}

	// Synchronize PortConfigs for this shared Subnet on-demand
	if err := r.syncPortConfigsOnDemand(ctx, subnetCR, associatedResource); err != nil {
		log.Error(err, "Failed to sync SubnetPortSettings", "Subnet", namespacedName)
		return ResultRequeue, err
	}

	r.StatusUpdater.UpdateSuccess(ctx, subnetCR, setSubnetReadyStatusTrue)
	return ResultNormal, nil
}

func setSubnetReadyStatusTrue(client client.Client, ctx context.Context, obj client.Object, transitionTime metav1.Time, _ ...interface{}) {
	subnetCR := obj.(*v1alpha1.Subnet)
	newConditions := []v1alpha1.Condition{subnetReadyCondition(subnetCR, transitionTime)}
	updateSubnetStatusConditions(client, ctx, subnetCR, newConditions)
}

func subnetReadyCondition(subnetCR *v1alpha1.Subnet, transitionTime metav1.Time) v1alpha1.Condition {
	// Build DHCP mode strings only for enabled address types
	var statusMsgs []string

	// Check DHCPv4 if IPv4 is enabled
	if util.IPAddressTypeIncludesIPv4(subnetCR.Spec.IPAddressType) {
		dhcpMode := subnetCR.Spec.SubnetDHCPConfig.Mode
		if dhcpMode == "" {
			dhcpMode = v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated)
		}
		statusMsgs = append(statusMsgs, fmt.Sprintf("DHCPv4: %s", dhcpMode))
	}

	// Check DHCPv6 if IPv6 is enabled
	if util.IPAddressTypeIncludesIPv6(subnetCR.Spec.IPAddressType) {
		dhcpv6Mode := subnetCR.Spec.SubnetDHCPv6Config.Mode
		if dhcpv6Mode == "" {
			dhcpv6Mode = v1alpha1.DHCPv6ConfigMode(v1alpha1.DHCPv6ConfigModeDeactivated)
		}
		statusMsgs = append(statusMsgs, fmt.Sprintf("DHCPv6: %s", dhcpv6Mode))
	}

	// Build the message
	var message string
	if len(statusMsgs) > 0 {
		message = fmt.Sprintf("NSX Subnet with %s has been successfully created/updated", strings.Join(statusMsgs, ", "))
	} else {
		message = "NSX Subnet has been successfully created/updated"
	}

	return v1alpha1.Condition{
		Type:               v1alpha1.Ready,
		Status:             v1.ConditionTrue,
		Message:            message,
		Reason:             "SubnetReady",
		LastTransitionTime: transitionTime,
	}
}

func setSubnetReadyStatusFalse(client client.Client, ctx context.Context, obj client.Object, transitionTime metav1.Time, err error, args ...interface{}) {
	subnetCR := obj.(*v1alpha1.Subnet)
	newConditions := []v1alpha1.Condition{
		{
			Type:               v1alpha1.Ready,
			Status:             v1.ConditionFalse,
			Message:            "NSX Subnet could not be created/updated",
			Reason:             "SubnetNotReady",
			LastTransitionTime: transitionTime,
		},
	}
	if len(args) > 0 {
		newConditions[0].Message = args[0].(string)
	} else if err != nil {
		newConditions[0].Message = fmt.Sprintf("Error occurred while processing the Subnet CR. Please check the config and try again. Error: %v", err)
	}
	updateSubnetStatusConditions(client, ctx, subnetCR, newConditions)
}

func (r *SubnetReconciler) setSubnetDeletionFailedStatus(ctx context.Context, subnet *v1alpha1.Subnet, transitionTime metav1.Time, msg string, reason string) {
	newConditions := []v1alpha1.Condition{
		{
			Type:               v1alpha1.DeleteFailure,
			Status:             v1.ConditionTrue,
			Message:            "Subnet could not be deleted",
			Reason:             "NSXOperationFailed",
			LastTransitionTime: transitionTime,
		},
	}
	if msg != "" {
		newConditions[0].Message = msg
	}
	if reason != "" {
		newConditions[0].Reason = reason
	}
	updateSubnetStatusConditions(r.Client, ctx, subnet, newConditions)
}

func updateSubnetStatusConditions(client client.Client, ctx context.Context, subnet *v1alpha1.Subnet, newConditions []v1alpha1.Condition) {
	conditionsUpdated := false
	for i := range newConditions {
		if mergeSubnetStatusCondition(subnet, &newConditions[i]) {
			conditionsUpdated = true
		}
	}
	if conditionsUpdated {
		if err := client.Status().Update(ctx, subnet); err != nil {
			log.Error(err, "Failed to update Subnet status", "Name", subnet.Name, "Namespace", subnet.Namespace)
		} else {
			log.Info("Updated Subnet", "Name", subnet.Name, "Namespace", subnet.Namespace, "New Conditions", newConditions)
		}
	}
}

func mergeSubnetStatusCondition(subnet *v1alpha1.Subnet, newCondition *v1alpha1.Condition) bool {
	matchedCondition := getExistingConditionOfType(newCondition.Type, subnet.Status.Conditions)

	if common.IsConditionSemanticEqual(matchedCondition, newCondition) {
		log.Trace("Conditions already match", "New Condition", newCondition, "Existing Condition", matchedCondition)
		return false
	}

	if matchedCondition != nil {
		matchedCondition.Reason = newCondition.Reason
		matchedCondition.Message = newCondition.Message
		matchedCondition.Status = newCondition.Status
		matchedCondition.LastTransitionTime = newCondition.LastTransitionTime
	} else {
		subnet.Status.Conditions = append(subnet.Status.Conditions, *newCondition)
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

func (r *SubnetReconciler) RestoreReconcile() error {
	restoreList, err := r.getRestoreList()
	if err != nil {
		err = fmt.Errorf("failed to get Subnet restore list: %w", err)
		return err
	}
	var errorList []error
	for _, key := range restoreList {
		result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		if err != nil {
			errorList = append(errorList, fmt.Errorf("failed to restore Subnet %s, error: %w", key, err))
		} else if common.IsReconcileResultRequeue(result) {
			errorList = append(errorList, fmt.Errorf("failed to restore Subnet %s: reconciliation requested requeue", key))
		}
	}
	if len(errorList) > 0 {
		return fmt.Errorf("errors found in Subnet restore: %v", errorList)
	}
	return nil
}

const sharedSubnetMissingDuringRestore = "NSX Subnet does not exist during restore"

func (r *SubnetReconciler) getRestoreList() ([]types.NamespacedName, error) {
	restoreList := []types.NamespacedName{}
	subnetList := &v1alpha1.SubnetList{}
	if err := r.Client.List(context.TODO(), subnetList); err != nil {
		return restoreList, err
	}
	for _, subnetCR := range subnetList.Items {
		// Skip Subnet if it is pending deletion
		if !subnetCR.ObjectMeta.DeletionTimestamp.IsZero() {
			continue
		}
		// Update the shared Subnet status based on the NSX subnet existence.
		// SubnetIPReservation/SubnetConnectionBindingmap relies on Subnet status for validation.
		if servicecommon.IsSharedSubnet(&subnetCR) {
			associatedResource := subnetCR.Annotations[servicecommon.AnnotationAssociatedResource]
			_, err := r.SubnetService.GetNSXSubnetFromCacheOrAPI(associatedResource, false)
			if err != nil {
				if nsxErr, ok := err.(*nsxutil.NSXApiError); ok && nsxErr.Type() == stderrors.ErrorType_NOT_FOUND {
					log.Warn("Precreated Subnet does not exist in NSX", "associatedResource", associatedResource)
					r.StatusUpdater.UpdateFail(context.TODO(), &subnetCR, err, "NSX Subnet does not exist", setSubnetReadyStatusFalse, sharedSubnetMissingDuringRestore)
					continue
				}
				return restoreList, fmt.Errorf("failed to get shared Subnet %s/%s from NSX: %w", subnetCR.Namespace, subnetCR.Name, err)
			}
			ready := getExistingConditionOfType(v1alpha1.Ready, subnetCR.Status.Conditions)
			if ready != nil && ready.Status == v1.ConditionFalse {
				*ready = subnetReadyCondition(&subnetCR, metav1.Now())
				key := types.NamespacedName{Namespace: subnetCR.Namespace, Name: subnetCR.Name}
				if err := r.Client.Status().Update(context.TODO(), &subnetCR); err != nil {
					return restoreList, fmt.Errorf("failed to mark shared Subnet %s ready during restore: %w", key, err)
				}
			}
			continue
		}
		// Not restore an operator-managed Subnet if it has no recorded addresses.
		if len(subnetCR.Status.NetworkAddresses) == 0 {
			continue
		}
		restoreList = append(restoreList, types.NamespacedName{Namespace: subnetCR.Namespace, Name: subnetCR.Name})
	}
	return restoreList, nil
}

func (r *SubnetReconciler) StartController(mgr ctrl.Manager, hookServer webhook.Server) error {
	// Start the controller
	if err := r.start(mgr, hookServer); err != nil {
		log.Error(err, "Failed to create controller", "controller", "Subnet")
		return err
	}
	// Start a garbage collector in a separate goroutine
	go common.GenericGarbageCollector(make(chan bool), servicecommon.SubnetGCInterval, r.CollectGarbage)
	return nil
}

func NewSubnetReconciler(mgr ctrl.Manager, subnetService *subnet.SubnetService, subnetPortService servicecommon.SubnetPortServiceProvider, vpcService servicecommon.VPCServiceProvider, bindingService *subnetbinding.BindingService) *SubnetReconciler {
	// Create the Subnet Reconciler with the necessary services and configuration
	subnetReconciler := &SubnetReconciler{
		Client:            mgr.GetClient(),
		APIReader:         mgr.GetAPIReader(),
		Scheme:            mgr.GetScheme(),
		SubnetService:     subnetService,
		SubnetPortService: subnetPortService,
		VPCService:        vpcService,
		BindingService:    bindingService,
		Recorder:          mgr.GetEventRecorderFor("subnet-controller"), //nolint:staticcheck // record.EventRecorder; StatusUpdater not on events.EventRecorder yet
	}
	subnetReconciler.StatusUpdater = common.NewStatusUpdater(subnetReconciler.Client, subnetReconciler.SubnetService.NSXConfig, subnetReconciler.Recorder, MetricResTypeSubnet, "Subnet", "Subnet")
	return subnetReconciler
}

// start sets up the manager for the Subnet Reconciler
func (r *SubnetReconciler) start(mgr ctrl.Manager, hookServer webhook.Server) error {
	err := r.setupWithManager(mgr)
	if err != nil {
		return err
	}
	if hookServer != nil {
		hookServer.Register("/validate-crd-nsx-vmware-com-v1alpha1-subnet",
			&webhook.Admission{
				Handler: &SubnetValidator{
					Client:    mgr.GetClient(),
					decoder:   admission.NewDecoder(mgr.GetScheme()),
					nsxClient: r.SubnetService.NSXClient,
				},
			})
		hookServer.Register("/validate-crd-nsx-vmware-com-v1alpha1-subnetportsetting",
			&webhook.Admission{
				Handler: &SubnetPortSettingValidator{decoder: admission.NewDecoder(mgr.GetScheme())},
			})
	}

	// Start the shared subnet polling goroutine
	go r.pollSharedSubnets(make(chan bool))

	return nil
}

// setupWithManager configures the controller to watch Subnet resources
func (r *SubnetReconciler) setupWithManager(mgr ctrl.Manager) error {
	namespacePredicate := common.VPCNamespacePredicate(r.Client)
	if r.SubnetService.NSXConfig.NetworkMigrationEnabled() {
		namespacePredicate = common.SubnetResourceNamespacePredicate(r.Client)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Subnet{}).
		WithEventFilter(namespacePredicate).
		WithOptions(
			controller.Options{
				MaxConcurrentReconciles: common.NumReconcile(),
				NewQueue:                r.getQueue,
			}).
		// Watches for changes in Namespaces and triggers reconciliation
		Watches(
			&v1.Namespace{},
			&EnqueueRequestForNamespace{Client: mgr.GetClient()},
			builder.WithPredicates(PredicateFuncsNs),
		).
		Watches(
			&v1alpha1.SubnetConnectionBindingMap{},
			&common.EnqueueRequestForDependency{
				Client:          r.Client,
				ResourceType:    "SubnetConnectionBindingMap",
				RequeueByCreate: requeueSubnetBySubnetBindingCreate,
				RequeueByUpdate: requeueSubnetBySubnetBindingUpdate,
				RequeueByDelete: requeueSubnetBySubnetBindingDelete,
			},
			builder.WithPredicates(common.PredicateFuncsWithSubnetBindings),
		).
		Complete(r)
}

func (r *SubnetReconciler) getQueue(controllerName string, rateLimiter workqueue.TypedRateLimiter[reconcile.Request]) workqueue.TypedRateLimitingInterface[reconcile.Request] {
	if r.queue == nil {
		r.queue = workqueue.NewTypedRateLimitingQueueWithConfig(rateLimiter, workqueue.TypedRateLimitingQueueConfig[reconcile.Request]{
			Name: controllerName,
		})
	}
	return r.queue
}

func (r *SubnetReconciler) listSubnetIDsFromCRs(ctx context.Context) ([]string, error) {
	crdSubnetList, err := listSubnet(r.Client, ctx)
	if err != nil {
		return nil, err
	}

	crdSubnetIDs := make([]string, 0, len(crdSubnetList.Items))
	for _, sr := range crdSubnetList.Items {
		crdSubnetIDs = append(crdSubnetIDs, string(sr.UID))
	}
	return crdSubnetIDs, nil
}

// CollectGarbage implements the interface GarbageCollector method.
func (r *SubnetReconciler) CollectGarbage(ctx context.Context) error {
	startTime := time.Now()
	defer func() {
		log.Info("Subnet garbage collection completed", "duration(ms)", time.Since(startTime).Milliseconds())
	}()

	crdSubnetIDs, err := r.listSubnetIDsFromCRs(ctx)
	if err != nil {
		log.Error(err, "Failed to list Subnet CRs")
		return err
	}
	crdSubnetIDsSet := sets.New[string](crdSubnetIDs...)

	var errList []error
	subnetUIDs := r.SubnetService.ListSubnetIDsFromNSXSubnets()
	subnetIDsToDelete := subnetUIDs.Difference(crdSubnetIDsSet)
	for subnetID := range subnetIDsToDelete {
		nsxSubnets := r.SubnetService.ListSubnetCreatedBySubnet(subnetID)
		r.StatusUpdater.IncreaseDeleteTotal()

		log.Info("Subnet garbage collection, cleaning stale Subnets", "Count", len(nsxSubnets))
		if err := r.deleteSubnets(nsxSubnets); err != nil {
			errList = append(errList, err)
			log.Error(err, "Subnet garbage collection, failed to delete NSX subnet", "SubnetUID", subnetID)
			r.StatusUpdater.IncreaseDeleteFailTotal()
		} else {
			log.Info("Subnet garbage collection, successfully deleted NSX subnet", "SubnetUID", subnetID)
			r.StatusUpdater.IncreaseDeleteSuccessTotal()
		}
	}
	if len(errList) > 0 {
		return fmt.Errorf("errors found in Subnet garbage collection: %s", errList)
	}
	return nil
}

func (r *SubnetReconciler) syncPortConfigsOnDemand(ctx context.Context, subnetCR *v1alpha1.Subnet, associatedResource string) error {
	if !nsx.SubnetPortSettingFeatureEnabled(r.SubnetService.NSXClient, r.SubnetService.NSXConfig) {
		return nil
	}

	portSettings, err := r.SubnetService.GetPortSettingsFromCacheOrAPI(associatedResource, false)
	if isPortSettingsNotFound(err) {
		log.Info("PortSettings snapshot unavailable; skipping on-demand sync", "AssociatedResource", associatedResource)
		return nil
	}
	if err != nil {
		return err
	}
	return r.syncPortConfigsForNamespaceSubnet(ctx, subnetCR, portSettings, associatedResource)
}

// isPortSettingsNotFound is only used for PortSettings List failures. A 404 is
// an unavailable snapshot, not a complete empty list that can drive cleanup.
func isPortSettingsNotFound(err error) bool {
	var nsxErr *nsxutil.NSXApiError
	var notFound stderrors.NotFound
	var notFoundPtr *stderrors.NotFound
	return (errors.As(err, &nsxErr) && nsxErr.Type() == stderrors.ErrorType_NOT_FOUND) ||
		errors.As(err, &notFound) || errors.As(err, &notFoundPtr)
}
