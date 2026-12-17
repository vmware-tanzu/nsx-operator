package networkinfo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"reflect"
	"slices"
	"time"

	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apitypes "k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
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

func setVPCNetworkConfigurationStatusWithLBS(ctx context.Context, reader client.Reader, kubeClient client.Client, ncName, vpcName, aviSubnetPath, nsxLBSPath, vpcPath string) error {
	// Restore calls Reconcile synchronously before the workers start. A requeue
	// result fails that restore attempt, so retry transient publication errors here.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	backoff := wait.Backoff{Duration: 250 * time.Millisecond, Factor: 2, Jitter: 0.1, Steps: 5}
	var lastErr error
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		attemptCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		lastErr = updateVPCNetworkConfigurationLBStatus(attemptCtx, reader, kubeClient, ncName, vpcName, aviSubnetPath, nsxLBSPath, vpcPath)
		if lastErr == nil {
			return true, nil
		}
		if isRetryableLBStatusError(lastErr) {
			return false, nil
		}
		return false, lastErr
	})
	if err == nil || lastErr == nil {
		return err
	}
	if ctx.Err() != nil && !errors.Is(lastErr, ctx.Err()) {
		return errors.Join(lastErr, ctx.Err())
	}
	return lastErr
}

func isRetryableLBStatusError(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) ||
		utilnet.IsTimeout(err) || utilnet.IsConnectionReset(err) ||
		utilnet.IsConnectionRefused(err) || utilnet.IsHTTP2ConnectionLost(err) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || utilnet.IsProbableEOF(err)
}

func updateVPCNetworkConfigurationLBStatus(ctx context.Context, reader client.Reader, kubeClient client.Client, ncName, vpcName, aviSubnetPath, nsxLBSPath, vpcPath string) error {
	// Read directly from the API server on each attempt to get the latest
	// resource version and preserve any status written by a concurrent update.
	nc := &v1alpha1.VPCNetworkConfiguration{}
	err := reader.Get(ctx, apitypes.NamespacedName{Name: ncName}, nc)
	if err != nil {
		return fmt.Errorf("get VPCNetworkConfiguration %q: %w", ncName, err)
	}

	// Preserve AVI history for the same VPC when its subnet path is unavailable.
	if aviSubnetPath == "" && vpcPath != "" {
		for _, vpcInfo := range nc.Status.VPCs {
			if vpcInfo.VPCPath == vpcPath && vpcInfo.AVISESubnetPath != "" {
				aviSubnetPath = vpcInfo.AVISESubnetPath
				break
			}
		}
	}

	// There should only be one vpc info in vpc network config info although it is defined as a list.
	// Always update vpcs[0] object
	desired := []v1alpha1.VPCInfo{{
		Name:                vpcName,
		AVISESubnetPath:     aviSubnetPath,
		NSXLoadBalancerPath: nsxLBSPath,
		VPCPath:             vpcPath,
	}}

	if slices.Equal(nc.Status.VPCs, desired) {
		return nil
	}
	nc.Status.VPCs = desired
	if err := kubeClient.Status().Update(ctx, nc); err != nil {
		return fmt.Errorf("update VPCNetworkConfiguration %q LB status for VPC %q: %w", ncName, vpcName, err)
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

const managedVPCPathIndex = "status.vpcs.vpcPath"

func managedVPCStatusPaths(obj client.Object) []string {
	nc := obj.(*v1alpha1.VPCNetworkConfiguration)
	if nc.Spec.VPC != "" {
		return nil
	}
	var paths []string
	for _, info := range nc.Status.VPCs {
		if info.VPCPath != "" {
			paths = append(paths, info.VPCPath)
		}
	}
	return paths
}

// An informer can first report a path after DELETE has evicted the VPC and
// checked the index. The worker verifies the full path with NSX before pruning.
func (r *NetworkInfoReconciler) enqueueMissingVPCPath(vpcPath string) {
	stored := r.Service.VpcStore.GetByKey(path.Base(vpcPath))
	if stored == nil || stored.Path == nil || *stored.Path != vpcPath {
		r.vpcStatusQueue.Add(vpcPath)
	}
}

// Recover status left by an earlier process. A store miss schedules an NSX
// lookup; it is not evidence that the VPC was deleted.
func (r *NetworkInfoReconciler) recoverMissingVPCStatuses(ctx context.Context, vpcs []model.Vpc) error {
	var configs v1alpha1.VPCNetworkConfigurationList
	if err := r.Client.List(ctx, &configs); err != nil {
		return err
	}
	stored := sets.New[string]()
	for _, vpc := range vpcs {
		if vpc.Path != nil {
			stored.Insert(*vpc.Path)
		}
	}
	missing := sets.New[string]()
	for i := range configs.Items {
		for _, path := range managedVPCStatusPaths(&configs.Items[i]) {
			if !stored.Has(path) {
				missing.Insert(path)
			}
		}
	}
	var errs []error
	for path := range missing {
		if r.vpcStatusQueue != nil {
			r.vpcStatusQueue.Add(path)
		} else if err := r.pruneVPCStatusPath(ctx, path, true); err != nil {
			// Restore calls CollectGarbage before Start and needs the outcome here.
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *NetworkInfoReconciler) runVPCStatusQueue(ctx context.Context) error {
	context.AfterFunc(ctx, r.vpcStatusQueue.ShutDown)
	if err := retry.OnError(retry.DefaultBackoff, func(error) bool { return ctx.Err() == nil }, func() error {
		return r.recoverMissingVPCStatuses(ctx, r.Service.ListVPC())
	}); err != nil {
		log.Error(err, "Failed to discover missing VPCs at startup")
	}
	for ctx.Err() == nil && r.processNextVPCStatus(ctx) {
	}
	return nil
}

func (r *NetworkInfoReconciler) processNextVPCStatus(ctx context.Context) bool {
	path, shutdown := r.vpcStatusQueue.Get()
	if shutdown {
		return false
	}
	defer r.vpcStatusQueue.Done(path)
	if err := r.pruneVPCStatusPath(ctx, path, true); err != nil && ctx.Err() == nil {
		log.Error(err, "Retrying VPC status cleanup", "VPC", path)
		r.vpcStatusQueue.AddRateLimited(path)
	} else {
		r.vpcStatusQueue.Forget(path)
	}
	return true
}

// A successful DELETE confirms the path on the synchronous fast path. For
// queued work, check NSX again because the path might now refer to a live VPC.
func (r *NetworkInfoReconciler) pruneVPCStatusPath(ctx context.Context, path string, verifyAbsent bool) error {
	var options []client.ListOption
	if r.vpcStatusQueue != nil {
		options = append(options, client.MatchingFields{managedVPCPathIndex: path})
	}
	var configs v1alpha1.VPCNetworkConfigurationList
	if err := r.Client.List(ctx, &configs, options...); err != nil {
		return err
	}
	if r.vpcStatusQueue == nil {
		// In restore mode the manager has not registered the field index.
		configs.Items = slices.DeleteFunc(configs.Items, func(nc v1alpha1.VPCNetworkConfiguration) bool {
			return !slices.Contains(managedVPCStatusPaths(&nc), path)
		})
	}
	if len(configs.Items) == 0 {
		return nil
	}
	if verifyAbsent {
		missing, err := r.vpcMissingFromNSX(path)
		if err != nil || !missing {
			return err
		}
	}
	var errs []error
	for i := range configs.Items {
		nc := &configs.Items[i]
		nc.Status.VPCs = slices.DeleteFunc(nc.Status.VPCs, func(info v1alpha1.VPCInfo) bool {
			return info.VPCPath == path
		})
		// The resource version from List protects other status or spec changes.
		if err := client.IgnoreNotFound(r.Client.Status().Update(ctx, nc)); err != nil {
			errs = append(errs, fmt.Errorf("update VPCNetworkConfiguration %s status: %w", nc.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (r *NetworkInfoReconciler) vpcMissingFromNSX(path string) (bool, error) {
	vpc, err := r.Service.GetVPCFromNSXByPath(path)
	if err == nil && vpc.MarkedForDelete != nil && *vpc.MarkedForDelete {
		return false, fmt.Errorf("VPC %s is still being deleted", path)
	}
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
