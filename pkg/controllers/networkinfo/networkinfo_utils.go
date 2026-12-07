package networkinfo

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apitypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

func setNetworkInfoVPCStatusWithError(client client.Client, ctx context.Context, obj client.Object, transitionTime metav1.Time, _ error, args ...interface{}) {
	setNetworkInfoVPCStatus(client, ctx, obj, transitionTime, args...)
}

func setNetworkInfoVPCStatus(client client.Client, ctx context.Context, obj client.Object, _ metav1.Time, args ...interface{}) {
	if len(args) < 1 {
		log.Error(nil, "VPC State is needed when updating NetworkInfo status")
		return
	}
	networkInfo := obj.(*v1alpha1.NetworkInfo)
	if args[0] == nil {
		// Not clear the existing VPC in NetworkInfo as
		// currently one Namespace only maps to one VPC
		return
	}
	createdVPC := args[0].(*v1alpha1.VPCState)

	var allowedDNSRecordDomains []string
	updateAllowedDomains := false
	if len(args) >= 2 {
		if d, ok := args[1].([]string); ok {
			allowedDNSRecordDomains = append([]string(nil), d...)
			updateAllowedDomains = true
		}
	}

	existingVPC := &v1alpha1.VPCState{}
	if len(networkInfo.VPCs) > 0 {
		existingVPC = &networkInfo.VPCs[0]
	}
	slices.Sort(existingVPC.PrivateIPs)
	slices.Sort(createdVPC.PrivateIPs)
	slices.Sort(existingVPC.LoadBalancerBackendIPs)
	slices.Sort(createdVPC.LoadBalancerBackendIPs)

	domainsEqual := true
	if updateAllowedDomains {
		currentDomains := append([]string(nil), networkInfo.AllowedDNSRecordDomains...)
		slices.Sort(currentDomains)
		slices.Sort(allowedDNSRecordDomains)
		domainsEqual = slices.Equal(currentDomains, allowedDNSRecordDomains)
	}

	if reflect.DeepEqual(*existingVPC, *createdVPC) && domainsEqual {
		return
	}
	networkInfo.VPCs = []v1alpha1.VPCState{*createdVPC}
	if updateAllowedDomains {
		networkInfo.AllowedDNSRecordDomains = allowedDNSRecordDomains
	}
	if err := client.Update(ctx, networkInfo); err != nil {
		log.Error(err, "Failed to update NetworkInfo VPC status", "NetworkInfo", networkInfo.Name)
	}
}

func setVPCNetworkConfigurationStatusWithLBS(ctx context.Context, client client.Client, ncName, vpcName, aviSubnetPath, nsxLBSPath, vpcPath string) error {
	// read v1alpha1.VPCNetworkConfiguration by ncName
	nc := &v1alpha1.VPCNetworkConfiguration{}
	err := client.Get(ctx, apitypes.NamespacedName{Name: ncName}, nc)
	if err != nil {
		log.Error(err, "Failed to get VPCNetworkConfiguration", "Name", ncName)
		return err
	}

	// There should only be one vpc info in vpc network config info although it is defined as a list.
	// Always update vpcs[0] object
	nc.Status.VPCs = []v1alpha1.VPCInfo{{
		Name:                vpcName,
		AVISESubnetPath:     aviSubnetPath,
		NSXLoadBalancerPath: nsxLBSPath,
		VPCPath:             vpcPath,
	}}

	if err := client.Status().Update(ctx, nc); err != nil {
		log.Error(err, "Update VPCNetworkConfiguration status failed", "ncName", ncName, "vpcName", vpcName, "nc.Status.VPCs", nc.Status.VPCs)
		return err
	}
	log.Info("Updated VPCNetworkConfiguration status", "ncName", ncName, "vpcName", vpcName, "nc.Status.VPCs", nc.Status.VPCs)
	return nil
}

func setVPCNetworkConfigurationStatusWithGatewayConnection(ctx context.Context, client client.Client, nc *v1alpha1.VPCNetworkConfiguration, connectionStatus *common.VPCConnectionStatus) {
	newConditions := []v1alpha1.Condition{
		{
			Type:               v1alpha1.GatewayConnectionReady,
			Status:             v1.ConditionFalse,
			Reason:             connectionStatus.GatewayConnectionReason,
			LastTransitionTime: metav1.Time{},
		},
		{
			Type:               v1alpha1.ServiceClusterReady,
			Status:             v1.ConditionFalse,
			Reason:             connectionStatus.ServiceClusterReason,
			LastTransitionTime: metav1.Time{},
		},
	}
	if connectionStatus.GatewayConnectionReady {
		newConditions[0].Status = v1.ConditionTrue
	}
	if connectionStatus.ServiceClusterReady {
		newConditions[1].Status = v1.ConditionTrue
	}
	conditionsUpdated := false
	for i := range newConditions {
		if mergeStatusCondition(&nc.Status.Conditions, &newConditions[i]) {
			conditionsUpdated = true
		}
	}
	if conditionsUpdated {
		client.Status().Update(ctx, nc)
		log.Info("Set VPCNetworkConfiguration status", "ncName", nc.Name, "condition", newConditions)
	}
}

func setVPCNetworkConfigurationStatusWithSnatEnabled(ctx context.Context, client client.Client, nc *v1alpha1.VPCNetworkConfiguration, autoSnatEnabled bool, networkStack v1alpha1.NetworkStackType) {
	newConditions := []v1alpha1.Condition{
		{
			Type:               v1alpha1.AutoSnatEnabled,
			Status:             v1.ConditionFalse,
			LastTransitionTime: metav1.Time{},
		},
	}
	if autoSnatEnabled {
		newConditions[0].Status = v1.ConditionTrue
	} else if networkStack == v1alpha1.VLANBackedVPC {
		newConditions[0].Status = v1.ConditionFalse
		newConditions[0].Reason = common.ReasonSNATNotSupportedInTEPLess
	}
	conditionsUpdated := false
	for i := range newConditions {
		if mergeStatusCondition(&nc.Status.Conditions, &newConditions[i]) {
			conditionsUpdated = true
		}
	}
	if conditionsUpdated {
		client.Status().Update(ctx, nc)
	}
}

// setVPCNetworkConfigurationStatusWithLBCapability sets the LBCapability condition on the
// system VPCNetworkConfiguration. lbCapable is false when VNA + NSX-LB + IPv6/DualStack;
// true otherwise.
func setVPCNetworkConfigurationStatusWithLBCapability(ctx context.Context, client client.Client, nc *v1alpha1.VPCNetworkConfiguration, lbCapable bool) {
	newCondition := v1alpha1.Condition{
		Type:               v1alpha1.LBCapability,
		LastTransitionTime: metav1.Time{},
	}
	if lbCapable {
		newCondition.Status = v1.ConditionTrue
	} else {
		newCondition.Status = v1.ConditionFalse
		newCondition.Reason = common.ReasonIPv6LBNotSupportedOnVNA
	}
	if mergeStatusCondition(&nc.Status.Conditions, &newCondition) {
		if err := client.Status().Update(ctx, nc); err != nil {
			log.Error(err, "Update VPCNetworkConfiguration LBCapability status failed", "VPCNetworkConfiguration", nc.Name)
			return
		}
		log.Info("Updated VPCNetworkConfiguration LBCapability status", "VPCNetworkConfiguration", nc.Name, "lbCapable", lbCapable)
	}
}

func setVPCNetworkConfigurationStatusWithNoExternalIPBlock(ctx context.Context, client client.Client, nc *v1alpha1.VPCNetworkConfiguration, hasExternalIPs bool) {
	newCondition := v1alpha1.Condition{
		Type:               v1alpha1.ExternalIPBlocksConfigured,
		LastTransitionTime: metav1.Time{},
	}
	if !hasExternalIPs {
		newCondition.Status = v1.ConditionFalse
		newCondition.Reason = common.ReasonNoExternalIPBlocksInVPCConnectivityProfile
		newCondition.Message = "No External IP Blocks exist in VPC Connectivity Profile"
	} else {
		newCondition.Status = v1.ConditionTrue
	}
	if mergeStatusCondition(&nc.Status.Conditions, &newCondition) {
		if err := client.Status().Update(ctx, nc); err != nil {
			log.Error(err, "Update VPCNetworkConfiguration status failed", "VPCNetworkConfiguration", nc.Name)
			return
		}
	}
	log.Info("Updated VPCNetworkConfiguration status", "VPCNetworkConfiguration", nc.Name, "status", newCondition)
}

// TODO: abstract the logic of merging condition for common, which can be used by the other controller, e.g. security policy
func mergeStatusCondition(conditions *[]v1alpha1.Condition, newCondition *v1alpha1.Condition) bool {
	existingCondition := getExistingConditionOfType(newCondition.Type, *conditions)

	if existingCondition != nil && existingCondition.Status == newCondition.Status && existingCondition.Reason == newCondition.Reason && existingCondition.Message == newCondition.Message {
		log.Trace("conditions already match", "New Condition", newCondition, "Existing Condition", existingCondition)
		return false
	}

	if existingCondition != nil {
		existingCondition.Reason = newCondition.Reason
		existingCondition.Message = newCondition.Message
		existingCondition.Status = newCondition.Status
		existingCondition.LastTransitionTime = metav1.Now()
	} else {
		newCondition.LastTransitionTime = metav1.Now()
		*conditions = append(*conditions, *newCondition)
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

func getGatewayConnectionStatus(nc *v1alpha1.VPCNetworkConfiguration) (bool, string) {
	gatewayConnectionReady := false
	reason := ""
	for _, condition := range nc.Status.Conditions {
		if condition.Type != v1alpha1.GatewayConnectionReady {
			continue
		}
		if condition.Status == v1.ConditionTrue {
			gatewayConnectionReady = true
			break
		}
		if condition.Status == v1.ConditionFalse {
			reason = condition.Reason
			break
		}
	}
	return gatewayConnectionReady, reason
}

func getServiceClusterStatus(nc *v1alpha1.VPCNetworkConfiguration) (bool, string) {
	serviceClusterReady := false
	reason := ""
	for _, condition := range nc.Status.Conditions {
		if condition.Type != v1alpha1.ServiceClusterReady {
			continue
		}
		if condition.Status == v1.ConditionTrue {
			serviceClusterReady = true
			break
		}
		if condition.Status == v1.ConditionFalse {
			reason = condition.Reason
			break
		}
	}
	return serviceClusterReady, reason
}

// pruneVPCStatus removes confirmed deletions by full path. When a store snapshot
// is supplied, status itself can also identify unfinished cleanup after eviction
// or an operator restart. A store miss alone is never proof of an NSX deletion.
func (r *NetworkInfoReconciler) pruneVPCStatus(ctx context.Context, deletedPaths, storedPaths sets.Set[string]) error {
	var configs v1alpha1.VPCNetworkConfigurationList
	if err := r.Client.List(ctx, &configs); err != nil {
		return err
	}
	var errs []error
	for i := range configs.Items {
		nc := &configs.Items[i]
		if nc.Spec.VPC != "" {
			continue // Pre-created VPCs are managed outside this controller.
		}
		remove := sets.New[string]()
		for _, info := range nc.Status.VPCs {
			deleted, err := r.vpcWasDeleted(info.VPCPath, deletedPaths, storedPaths)
			if err != nil {
				errs = append(errs, fmt.Errorf("check VPC %s: %w", info.VPCPath, err))
			}
			if deleted {
				remove.Insert(info.VPCPath)
			}
		}
		if remove.Len() > 0 {
			if err := removeVPCStatusPaths(ctx, r.Client, nc, remove); err != nil {
				errs = append(errs, fmt.Errorf("update VPCNetworkConfiguration %s status: %w", nc.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

func removeVPCStatusPaths(ctx context.Context, c client.Client, config *v1alpha1.VPCNetworkConfiguration, paths sets.Set[string]) error {
	return retry.OnError(util.K8sClientRetry, func(error) bool { return ctx.Err() == nil }, func() error {
		var current v1alpha1.VPCNetworkConfiguration
		if err := c.Get(ctx, client.ObjectKeyFromObject(config), &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != config.UID || current.Spec.VPC != "" {
			return nil
		}
		count := len(current.Status.VPCs)
		current.Status.VPCs = slices.DeleteFunc(current.Status.VPCs, func(info v1alpha1.VPCInfo) bool {
			return paths.Has(info.VPCPath)
		})
		if len(current.Status.VPCs) == count {
			return nil
		}
		return client.IgnoreNotFound(c.Status().Update(ctx, &current))
	})
}

func (r *NetworkInfoReconciler) vpcWasDeleted(path string, deletedPaths, storedPaths sets.Set[string]) (bool, error) {
	if path == "" {
		return false, nil
	}
	if deletedPaths.Has(path) {
		return true, nil
	}
	if storedPaths == nil || storedPaths.Has(path) {
		return false, nil
	}
	_, err := r.Service.GetVPCFromNSXByPath(path)
	var nsxErr *nsxutil.NSXApiError
	if errors.As(err, &nsxErr) && nsxErr.Type() == stderrors.ErrorType_NOT_FOUND {
		// NSX can also return 404 while the object is being indexed.
		if nsxErr.ApiError != nil && nsxErr.ErrorCode != nil && *nsxErr.ErrorCode == 500090 {
			return false, err
		}
		return true, nil
	}
	var notFound stderrors.NotFound
	if errors.As(err, &notFound) {
		return true, nil
	}
	return false, err
}

func filterTagFromNSXVPC(nsxVPC *model.Vpc, tagName string) string {
	tags := nsxVPC.Tags
	for _, tag := range tags {
		if *tag.Scope == tagName {
			return *tag.Tag
		}
	}
	return ""
}

func setNSNetworkReadyCondition(ctx context.Context, kubeClient client.Client, nsName string, condition *v1.NamespaceCondition) {
	obj := &v1.Namespace{}
	if err := kubeClient.Get(ctx, apitypes.NamespacedName{Name: nsName}, obj); err != nil {
		log.Error(err, "Unable to fetch Namespace", "Namespace", nsName)
		return
	}

	updatedConditions := make([]v1.NamespaceCondition, 0)
	existingConditions := obj.Status.Conditions
	var extCondition *v1.NamespaceCondition
	for i := range existingConditions {
		cond := obj.Status.Conditions[i]
		if cond.Type == NamespaceNetworkReady {
			extCondition = &cond
		} else {
			updatedConditions = append(updatedConditions, cond)
		}
	}
	// Return if the failure (reason/message) is already added on Namespace condition.
	if extCondition != nil && nsConditionEquals(*extCondition, *condition) {
		return
	}

	updatedConditions = append(updatedConditions, v1.NamespaceCondition{
		Type:               condition.Type,
		Status:             condition.Status,
		Reason:             condition.Reason,
		Message:            condition.Message,
		LastTransitionTime: metav1.Now(),
	})
	obj.Status.Conditions = updatedConditions
	if err := kubeClient.Status().Update(ctx, obj, &client.SubResourceUpdateOptions{}); err != nil {
		log.Error(err, "Failed to update Namespace status", "Namespace", nsName)
		return
	}
	log.Info("Updated Namespace network condition", "Namespace", nsName, "status", condition.Status, "reason", condition.Reason, "message", condition.Message)
}

// nsConditionEquals compares the old and new Namespace condition. The compare ignores the differences in field
// "LastTransitionTime". It returns true if all other fields in the two Conditions are the same, otherwise, it returns
// false. Ignoring the difference on LastTransitionTime may reduce the number of the Namespace update events.
func nsConditionEquals(old, new v1.NamespaceCondition) bool {
	return old.Type == new.Type && old.Status == new.Status &&
		old.Reason == new.Reason && old.Message == new.Message
}

func hasPodDefaultSubnets(subnets []v1alpha1.SharedSubnet) bool {
	hasPodDefaultSubnets := false
	for _, subnet := range subnets {
		if subnet.PodDefault {
			hasPodDefaultSubnets = true
			break
		}
	}
	return hasPodDefaultSubnets
}

func hasVMDefaultSubnets(subnets []v1alpha1.SharedSubnet) bool {
	hasVMDefaultSubnets := false
	for _, subnet := range subnets {
		if subnet.VMDefault {
			hasVMDefaultSubnets = true
			break
		}
	}
	return hasVMDefaultSubnets
}

// enhanceVPCLBSErrorMessage checks if the VPC creation error is an Edge Cluster capacity shortage
// or form factor sizing constraint for Load Balancer Service and returns a user-friendly, actionable error message.
// Returns an empty string if the error is not an LBS capacity error.
func enhanceVPCLBSErrorMessage(err error, defaultLBSize string) string {
	if err == nil {
		return ""
	}
	size := defaultLBSize
	if size == "" {
		size = "SMALL"
	}

	// Check if this is an Edge capacity or sizing error for LBS based on NSX error codes.
	if code := nsxutil.GetLBSEdgeCapacityErrorCode(err); code != 0 {
		if code == nsxutil.LBSEdgeNodeSizeNotSupportedErrorCode {
			return fmt.Sprintf("Load Balancer Service (size: %s) creation failed: Edge node form factor does not support Load Balancer Service size %s (NSX error code: %d). Please verify Edge Node sizing in NSX.", size, size, code)
		}
		return fmt.Sprintf("Load Balancer Service (size: %s) creation failed: Insufficient Edge Cluster capacity on NSX (error code: %d). Please expand Edge Cluster resources or verify Edge Cluster sizing in NSX.", size, code)
	}

	return ""
}

// getVPCCreationFailureCondition returns an enhanced NamespaceCondition when VPC or LBS creation fails.
// If the error is related to Load Balancer Service, it formats a user-friendly and actionable error message
// instead of exposing the raw NSX error.
func getVPCCreationFailureCondition(err error, lbsSize string) *v1.NamespaceCondition {
	if err == nil {
		return nsMsgVPCIsReady.getNSNetworkCondition()
	}
	if msg := enhanceVPCLBSErrorMessage(err, lbsSize); msg != "" {
		return &v1.NamespaceCondition{
			Type:    NamespaceNetworkReady,
			Status:  v1.ConditionFalse,
			Reason:  NSReasonVPCNotReady,
			Message: msg,
		}
	}
	return nsMsgVPCCreateUpdateError.getNSNetworkCondition(err)
}
