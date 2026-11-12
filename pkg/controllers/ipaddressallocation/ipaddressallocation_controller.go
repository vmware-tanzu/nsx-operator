/* Copyright © 2024 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package ipaddressallocation

import (
	"context"
	"errors"
	"fmt"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apimachineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/ipaddressallocation"
)

var (
	log           = logger.Log
	resultNormal  = common.ResultNormal
	resultRequeue = common.ResultRequeue
	MetricResType = common.MetricResTypeIPAddressAllocation
)

// IPAddressAllocationReconciler reconciles a IPAddressAllocation object
type IPAddressAllocationReconciler struct {
	client.Client
	Scheme        *apimachineryruntime.Scheme
	Service       *ipaddressallocation.IPAddressAllocationService
	VPCService    servicecommon.VPCServiceProvider
	Recorder      record.EventRecorder
	StatusUpdater common.StatusUpdater
	restoreMode   bool
}

func setReadyStatusFalse(client client.Client, ctx context.Context, obj client.Object, transitionTime metav1.Time, err error, _ ...interface{}) {
	ipaddressallocation := obj.(*v1alpha1.IPAddressAllocation)
	newConditions := []v1alpha1.Condition{
		{
			Type:   v1alpha1.Ready,
			Status: v1.ConditionFalse,
			Message: fmt.Sprintf(
				"error occurred while processing the IPAddressAllocation CR. Error: %v",
				err,
			),
			Reason:             "IPAddressAllocationNotReady",
			LastTransitionTime: transitionTime,
		},
	}
	updateIPAddressAllocationStatusConditions(client, ctx, ipaddressallocation, newConditions)
}

func setReadyStatusTrue(client client.Client, ctx context.Context, obj client.Object, transitionTime metav1.Time, _ ...interface{}) {
	ipaddressallocation := obj.(*v1alpha1.IPAddressAllocation)
	newConditions := []v1alpha1.Condition{
		{
			Type:               v1alpha1.Ready,
			Status:             v1.ConditionTrue,
			Message:            "NSX IPAddressAllocation has been successfully created/updated",
			Reason:             "IPAddressAllocationReady",
			LastTransitionTime: transitionTime,
		},
	}
	updateIPAddressAllocationStatusConditions(client, ctx, ipaddressallocation, newConditions)
}

func updateIPAddressAllocationStatusConditions(client client.Client, ctx context.Context, ipaddressallocation *v1alpha1.IPAddressAllocation, newConditions []v1alpha1.Condition) {
	conditionsUpdated := false
	for i := range newConditions {
		if mergeIPAddressAllocationStatusCondition(ipaddressallocation, &newConditions[i]) {
			conditionsUpdated = true
		}
	}
	if conditionsUpdated {
		if err := client.Status().Update(ctx, ipaddressallocation); err != nil {
			log.Error(err, "Failed to update status", "Name", ipaddressallocation.Name, "Namespace", ipaddressallocation.Namespace)
		} else {
			log.Info("Updated IPAddressAllocation", "Name", ipaddressallocation.Name, "Namespace", ipaddressallocation.Namespace, "Status", ipaddressallocation.Status)
		}
	}
}

func mergeIPAddressAllocationStatusCondition(ipaddressallocation *v1alpha1.IPAddressAllocation, newCondition *v1alpha1.Condition) bool {
	matchedCondition := getExistingConditionOfType(newCondition.Type, ipaddressallocation.Status.Conditions)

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
		ipaddressallocation.Status.Conditions = append(ipaddressallocation.Status.Conditions, *newCondition)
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

func (r *IPAddressAllocationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &v1alpha1.IPAddressAllocation{}
	log.Info("Reconciling IPAddressAllocation CR", "IPAddressAllocation", req.NamespacedName)
	r.StatusUpdater.IncreaseSyncTotal()
	if err := r.Client.Get(ctx, req.NamespacedName, obj); err != nil {
		if apierrors.IsNotFound(err) {
			err = r.Service.DeleteIPAddressAllocationByNamespacedName(req.Namespace, req.Name)
			if err != nil {
				r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
				return resultRequeue, err
			}
			r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
			return common.ResultNormal, nil
		}
		return resultRequeue, err
	}
	if obj.ObjectMeta.DeletionTimestamp.IsZero() {
		return r.handleUpdate(ctx, obj)
	}
	return r.handleDeletion(req, obj)
}

func (r *IPAddressAllocationReconciler) handleUpdate(ctx context.Context, obj *v1alpha1.IPAddressAllocation) (ctrl.Result, error) {
	// Skip reconciliation if this CR was created as a migration transition target and
	// has not yet been adopted by the NetworkResourceTransition controller.
	// The underlying NSX VpcIpAddressAllocation resource is adopted in-place from the source CR;
	// no new IP allocation should be requested from NSX. Skipping here prevents a race condition
	// where IPAA controller allocates a duplicate VIP before NRT completes tag adoption.
	// The annotation is removed only after NRT writes Status.AllocationIPs. Keep
	// skipping while it exists because the status write and annotation removal are
	// separate API calls, and the status update can enqueue this controller in between.
	if obj.Annotations != nil && obj.Annotations[servicecommon.AnnotationTransitionTarget] == "true" {
		log.Info("IPAddressAllocation is a transition target awaiting adoption completion, skipping reconciliation", "Namespace", obj.Namespace, "Name", obj.Name)
		return resultNormal, nil
	}
	r.StatusUpdater.IncreaseUpdateTotal()
	updated, err := r.Service.CreateOrUpdateIPAddressAllocation(obj, r.restoreMode)
	if errors.Is(err, ipaddressallocation.ErrRealizationPending) {
		updateIPAddressAllocationStatusConditions(r.Client, ctx, obj, []v1alpha1.Condition{{
			Type: v1alpha1.Ready, Status: v1.ConditionUnknown, Reason: "IPAddressAllocationPending",
			Message: "Waiting for NSX to realize the allocated IP", LastTransitionTime: metav1.Now(),
		}})
		return common.ResultRequeueAfter10sec, nil
	}
	if err != nil {
		r.StatusUpdater.UpdateFail(ctx, obj, err, "", setReadyStatusFalse)
		return resultRequeue, err
	}
	if updated {
		// If the IPAddressAllocation is updated, we clear the conditions to ensure the status is updated anyway
		obj.Status.Conditions = nil
	}
	r.StatusUpdater.UpdateSuccess(ctx, obj, setReadyStatusTrue)
	return resultNormal, nil
}

func (r *IPAddressAllocationReconciler) handleDeletion(req ctrl.Request, obj *v1alpha1.IPAddressAllocation) (ctrl.Result, error) {
	r.StatusUpdater.IncreaseDeleteTotal()
	if err := r.Service.DeleteIPAddressAllocation(obj); err != nil {
		r.StatusUpdater.DeleteFail(req.NamespacedName, nil, err)
		return resultRequeue, err
	}
	r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
	return resultNormal, nil
}

func (r *IPAddressAllocationReconciler) setupWithManager(mgr ctrl.Manager) error {
	if err := registerServiceAllocationStatus(mgr); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.IPAddressAllocation{}).
		WithEventFilter(common.VPCNamespacePredicate(r.Client)).
		WithOptions(
			controller.Options{
				MaxConcurrentReconciles: common.NumReconcile(),
			}).
		Complete(r)
}

func (r *IPAddressAllocationReconciler) CollectGarbage(ctx context.Context) error {
	log.Info("IPAddressAllocation garbage collector started")
	ipAddressAllocationSet := r.Service.ListIPAddressAllocationID()
	if len(ipAddressAllocationSet) == 0 {
		return nil
	}

	ipAddressAllocationCRList := &v1alpha1.IPAddressAllocationList{}
	if err := r.Client.List(ctx, ipAddressAllocationCRList); err != nil {
		log.Error(err, "Failed to list IPAddressAllocation CR")
		return err
	}
	CRIPAddressAllocationSet := sets.New[string]()
	for _, ipa := range ipAddressAllocationCRList.Items {
		CRIPAddressAllocationSet.Insert(string(ipa.UID))
	}

	log.Trace("IPAddressAllocation garbage collector", "nsxIPAddressAllocationSet", ipAddressAllocationSet, "CRIPAddressAllocationSet", CRIPAddressAllocationSet)

	diffSet := ipAddressAllocationSet.Difference(CRIPAddressAllocationSet)
	var errList []error
	for elem := range diffSet {
		log.Info("GC collected nsx IPAddressAllocation", "UID", elem)
		if err := r.Service.DeleteIPAddressAllocation(types.UID(elem)); err != nil {
			log.Error(err, "Failed to delete nsx IPAddressAllocation", "UID", elem)
			errList = append(errList, err)
		}
	}
	if len(errList) > 0 {
		return fmt.Errorf("errors found in IPAddressAllocation garbage collection: %s", errList)
	}
	return nil
}

func (r *IPAddressAllocationReconciler) RestoreReconcile() error {
	restoreList, err := r.getRestoreList()
	if err != nil {
		err = fmt.Errorf("failed to get IPAddressAllocation restore list: %w", err)
		return err
	}
	var errorList []error
	r.restoreMode = true
	for _, key := range restoreList {
		result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		if err != nil || common.IsReconcileResultRequeue(result) {
			errorList = append(errorList, fmt.Errorf("failed to restore IPAddressAllocation %s, error: %w", key, err))
		}
	}
	if len(errorList) > 0 {
		return fmt.Errorf("errors found in IPAddressAllocation restore: %v", errorList)
	}
	return nil
}

func (r *IPAddressAllocationReconciler) getRestoreList() ([]types.NamespacedName, error) {
	ipAddressAllocationCRIDs := r.Service.ListIPAddressAllocationID()

	restoreList := []types.NamespacedName{}
	ipAddressAllocationCRList := &v1alpha1.IPAddressAllocationList{}
	if err := r.Client.List(context.TODO(), ipAddressAllocationCRList); err != nil {
		return restoreList, err
	}
	for _, ipAddressAllocationCR := range ipAddressAllocationCRList.Items {
		// Restore an IPAddressAllocation if IPAddressAllocation CR has status updated but no corresponding NSX IPAddressAllocation in cache
		if len(ipAddressAllocationCR.Status.AllocationIPs) > 0 && !ipAddressAllocationCRIDs.Has(string(ipAddressAllocationCR.GetUID())) {
			restoreList = append(restoreList, types.NamespacedName{Namespace: ipAddressAllocationCR.Namespace, Name: ipAddressAllocationCR.Name})
		}
	}
	return restoreList, nil
}

func (r *IPAddressAllocationReconciler) StartController(mgr ctrl.Manager, hookServer webhook.Server) error {
	if err := r.setupWithManager(mgr); err != nil {
		log.Error(err, "Failed to create ipaddressallocation controller")
		return err
	}
	if hookServer != nil {
		hookServer.Register("/validate-crd-nsx-vmware-com-v1alpha1-ipaddressallocation",
			&webhook.Admission{
				Handler: &IPAddressAllocationValidator{
					Client:  mgr.GetClient(),
					decoder: admission.NewDecoder(mgr.GetScheme()),
				},
			})
	}
	go common.GenericGarbageCollector(make(chan bool), servicecommon.GCInterval, r.CollectGarbage)
	return nil
}

func NewIPAddressAllocationReconciler(mgr ctrl.Manager, ipAddressAllocationService *ipaddressallocation.IPAddressAllocationService, vpcService servicecommon.VPCServiceProvider) *IPAddressAllocationReconciler {
	ipAddressAllocationReconciler := &IPAddressAllocationReconciler{
		Client:     mgr.GetClient(),
		Scheme:     mgr.GetScheme(),
		Service:    ipAddressAllocationService,
		VPCService: vpcService,
		Recorder:   mgr.GetEventRecorderFor("ipaddressallocation-controller"), //nolint:staticcheck // record.EventRecorder; StatusUpdater not on events.EventRecorder yet
	}
	ipAddressAllocationReconciler.StatusUpdater = common.NewStatusUpdater(ipAddressAllocationReconciler.Client, ipAddressAllocationReconciler.Service.NSXConfig, ipAddressAllocationReconciler.Recorder, common.MetricResTypeNetworkInfo, "IPAddressAllocation", "IPAddressAllocation")
	return ipAddressAllocationReconciler
}
