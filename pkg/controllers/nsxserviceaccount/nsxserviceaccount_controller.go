/* Copyright © 2022 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package nsxserviceaccount

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apimachineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	nsxvmwarecomv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/legacy/v1alpha1"

	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxsasvc "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/nsxserviceaccount"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

const proxyLabelKey = "mgmt-proxy.antrea-nsx.vmware.com"

var (
	proxyServicePred = predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldObj := e.ObjectOld.(*corev1.Service)
			newObj := e.ObjectNew.(*corev1.Service)

			newLabels := e.ObjectNew.GetLabels()
			oldLabels := e.ObjectOld.GetLabels()
			_, oldObjHasLabel := oldLabels[proxyLabelKey]
			_, newObjHasLabel := newLabels[proxyLabelKey]

			// Reconcile all NSXSA if label "mgmt-proxy.antrea-nsx.vmware.com" added to or removed from existing Service
			if oldObjHasLabel != newObjHasLabel {
				return true
			}

			// Reconcile all NSXSA if existing Service with label "mgmt-proxy.antrea-nsx.vmware.com" is updated with Service LB VIP
			if oldObjHasLabel && newObjHasLabel {
				// Service type updated to LB
				if oldObj.Spec.Type != corev1.ServiceTypeLoadBalancer && newObj.Spec.Type == corev1.ServiceTypeLoadBalancer {
					return true
				}
				// Service type changed from LB to some other type
				if oldObj.Spec.Type == corev1.ServiceTypeLoadBalancer && newObj.Spec.Type != corev1.ServiceTypeLoadBalancer {
					return true
				}
				// Service LB VIP updated
				if oldObj.Spec.Type == corev1.ServiceTypeLoadBalancer && newObj.Spec.Type == corev1.ServiceTypeLoadBalancer {
					if len(oldObj.Status.LoadBalancer.Ingress) != len(newObj.Status.LoadBalancer.Ingress) {
						return true
					}
					for i := range newObj.Status.LoadBalancer.Ingress {
						if oldObj.Status.LoadBalancer.Ingress[i].IP != newObj.Status.LoadBalancer.Ingress[i].IP {
							return true
						}
					}
				}
			}
			return false
		},

		// Allow create events for Service with label "mgmt-proxy.antrea-nsx.vmware.com"
		CreateFunc: func(e event.CreateEvent) bool {
			labels := e.Object.GetLabels()
			if _, ok := labels[proxyLabelKey]; ok {
				return true
			}
			return false
		},

		// Allow delete events for Service with label "mgmt-proxy.antrea-nsx.vmware.com"
		DeleteFunc: func(e event.DeleteEvent) bool {
			labels := e.Object.GetLabels()
			if _, ok := labels[proxyLabelKey]; ok {
				return true
			}
			return false
		},

		GenericFunc: func(genericEvent event.GenericEvent) bool {
			return false
		},
	}
)

var (
	log                     = logger.Log
	ResultNormal            = common.ResultNormal
	ResultRequeue           = common.ResultRequeue
	ResultRequeueAfter5mins = common.ResultRequeueAfter5mins
	MetricResType           = common.MetricResTypeNSXServiceAccount
	count                   = uint16(0)
	ca                      []byte
)

// NSXServiceAccountReconciler reconciles a NSXServiceAccount object.
// After NSX error 610139 (cluster control plane connection capacity full), reconciles may
// requeue without calling NSX until a shared backoff window expires.
// Requires NSXT 4.0.1
//
// create/delete event will be processed by Reconcile
//
// update event with realized resource missing NSX resources will be processed by Reconcile since NSXT 4.1.2
//
// # GarbageCollector will clean up stale NSX resources and Secret on every GCInterval
//
// GarbageCollector will check and make all Secrets' CA up-to-date on first GC run
//
// GarbageCollector will check and rotate client cert if needed on every GCValidationInterval*GCInterval since NSXT 4.1.3
type NSXServiceAccountReconciler struct {
	client.Client
	Scheme        *apimachineryruntime.Scheme
	Service       *nsxsasvc.NSXServiceAccountService
	Recorder      record.EventRecorder
	StatusUpdater common.StatusUpdater
}

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.13.0/pkg/reconcile
func (r *NSXServiceAccountReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	result, err := r.reconcile(ctx, req)
	if _, deferred := nsxsasvc.IsCCPBackoffError(err); deferred {
		// Normal controllers retry on the timer. Startup restore keeps the typed
		// error so it can distinguish capacity deferral from other failures.
		return result, nil
	}
	return result, err
}

func capacityBackoff(err error) (nsxsasvc.CCPBackoffError, bool) {
	if delay, deferred := nsxsasvc.IsCCPBackoffError(err); deferred {
		return nsxsasvc.CCPBackoffError{RequeueAfter: delay}, true
	}
	if !nsxutil.IsCCPConnectionCapacityFullError(err) {
		return nsxsasvc.CCPBackoffError{}, false
	}
	delay, active := nsxsasvc.CCPConnectionCapacityFullBackoffRequeue(time.Now())
	if !active {
		nsxsasvc.MarkCCPConnectionCapacityFull()
		delay, _ = nsxsasvc.CCPConnectionCapacityFullBackoffRequeue(time.Now())
	}
	return nsxsasvc.CCPBackoffError{RequeueAfter: delay}, true
}

func (r *NSXServiceAccountReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &nsxvmwarecomv1alpha1.NSXServiceAccount{}
	log.Info("reconciling CR", "nsxserviceaccount", req.NamespacedName)

	r.StatusUpdater.IncreaseSyncTotal()

	if err := r.Client.Get(ctx, req.NamespacedName, obj); err != nil {
		log.Error(err, "unable to fetch NSXServiceAccount CR", "req", req.NamespacedName)
		return ResultNormal, client.IgnoreNotFound(err)
	}

	if !r.Service.NSXClient.NSXCheckVersion(nsx.ServiceAccount) {
		err := errors.New("NSX version check failed, NSXServiceAccount feature is not supported")
		r.StatusUpdater.UpdateFail(ctx, obj, err, "", updateNSXServiceAccountStatuswithError)
		// if NSX version check fails, it will be put back to reconcile queue and be reconciled after 5 minutes
		return ResultRequeueAfter5mins, nil
	}

	if obj.ObjectMeta.DeletionTimestamp.IsZero() {
		r.StatusUpdater.IncreaseUpdateTotal()
		if !controllerutil.ContainsFinalizer(obj, servicecommon.NSXServiceAccountFinalizerName) {
			controllerutil.AddFinalizer(obj, servicecommon.NSXServiceAccountFinalizerName)
			if err := r.Client.Update(ctx, obj); err != nil {
				log.Error(err, "add finalizer", "nsxserviceaccount", req.NamespacedName)
				r.StatusUpdater.UpdateFail(ctx, obj, err, "", updateNSXServiceAccountStatuswithError)
				return ResultNormal, err
			}
			log.Debug("added finalizer on CR", "nsxserviceaccount", req.NamespacedName)
		}

		if nsxsasvc.IsNSXServiceAccountRealized(&obj.Status) {
			var restoreDeferred error
			var restoreResult ctrl.Result
			if r.Service.NSXClient.NSXCheckVersion(nsx.ServiceAccountRestore) {
				if err := r.Service.RestoreRealizedNSXServiceAccount(ctx, obj); err != nil {
					if backoff, skip := capacityBackoff(err); skip {
						if nsxutil.IsCCPConnectionCapacityFullError(err) {
							if statusErr := r.setCCPRestoreBlocked(ctx, obj, err); statusErr != nil {
								log.Error(statusErr, "Failed to record NSXServiceAccount CCP restore failure", "nsxserviceaccount", req.NamespacedName)
							}
						}
						log.Info("skipping NSX API calls while cluster control plane connection capacity backoff is active",
							"nsxserviceaccount", req.NamespacedName, "requeueAfter", backoff.RequeueAfter)
						restoreDeferred = backoff
						restoreResult.RequeueAfter = backoff.RequeueAfter
					} else {
						log.Error(err, "update realized failed, would retry exponentially", "nsxserviceaccount", req.NamespacedName)
						r.StatusUpdater.IncreaseDeleteFailTotal()
						return ResultNormal, err
					}
				} else if meta.FindStatusCondition(obj.Status.Conditions, nsxvmwarecomv1alpha1.ConditionTypeCCPRestoreBlocked) != nil {
					if err := r.setCCPRestoreBlocked(ctx, obj, nil); err != nil {
						return ResultNormal, err
					}
				}
			}
			// These Kubernetes status updates do not consume CCP capacity and must
			// proceed even when recreating missing NSX resources is deferred.
			if err := r.Service.UpdateConnectionInfoIfNeeded(ctx, obj); err != nil {
				r.StatusUpdater.UpdateFail(ctx, obj, err, "", updateNSXServiceAccountStatuswithError)
				return ResultNormal, err
			}
			if restoreDeferred != nil {
				return restoreResult, restoreDeferred
			}
			r.StatusUpdater.UpdateSuccess(ctx, obj, nil)
			return ResultNormal, nil
		}

		// The service gates CCP creation, allowing retries that only update an
		// existing CCP to proceed regardless of the account's recorded phase.
		if err := r.Service.CreateOrUpdateNSXServiceAccount(ctx, obj); err != nil {
			if backoff, skip := capacityBackoff(err); skip {
				if nsxutil.IsCCPConnectionCapacityFullError(err) {
					r.StatusUpdater.UpdateFail(ctx, obj, err, "", updateNSXServiceAccountStatuswithError)
				}
				return ctrl.Result{RequeueAfter: backoff.RequeueAfter}, backoff
			}
			r.StatusUpdater.UpdateFail(ctx, obj, err, "", updateNSXServiceAccountStatuswithError)
			return ResultNormal, err
		}
		r.StatusUpdater.UpdateSuccess(ctx, obj, nil)
	} else {
		if controllerutil.ContainsFinalizer(obj, servicecommon.NSXServiceAccountFinalizerName) {
			r.StatusUpdater.IncreaseDeleteTotal()
			if err := r.Service.DeleteNSXServiceAccount(ctx, types.NamespacedName{
				Namespace: obj.Namespace,
				Name:      obj.Name,
			}, obj.UID); err != nil {
				r.StatusUpdater.DeleteFail(req.NamespacedName, obj, err)
				return ResultNormal, err
			}
			controllerutil.RemoveFinalizer(obj, servicecommon.NSXServiceAccountFinalizerName)
			if err := r.Client.Update(ctx, obj); err != nil {
				log.Error(err, "removing finalizer failed, would retry exponentially", "nsxserviceaccount", req.NamespacedName)
				r.StatusUpdater.DeleteFail(req.NamespacedName, obj, err)
				return ResultNormal, err
			}
			r.StatusUpdater.DeleteSuccess(req.NamespacedName, nil)
		} else {
			// only print a message because it's not a normal case
			log.Info("finalizers cannot be recognized", "nsxserviceaccount", req.NamespacedName)
		}
	}

	return ResultNormal, nil
}

// setupWithManager sets up the controller with the Manager.
func (r *NSXServiceAccountReconciler) setupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&nsxvmwarecomv1alpha1.NSXServiceAccount{}).
		WithEventFilter(predicate.Funcs{
			DeleteFunc: func(e event.DeleteEvent) bool {
				// Suppress Delete events to avoid filtering them out in the Reconcile function
				return false
			},
		}).
		WithOptions(
			controller.Options{
				MaxConcurrentReconciles: common.NumReconcile(),
			}).
		Watches(
			&corev1.Service{},
			handler.EnqueueRequestsFromMapFunc(r.serviceMapFunc),
			builder.WithPredicates(proxyServicePred),
		).
		Complete(r)
}

func (r *NSXServiceAccountReconciler) serviceMapFunc(ctx context.Context, _ client.Object) []reconcile.Request {
	var requests []reconcile.Request
	nsxServiceAccountList := &nsxvmwarecomv1alpha1.NSXServiceAccountList{}

	err := retry.OnError(retry.DefaultRetry, func(err error) bool {
		return err != nil
	}, func() error {
		err := r.Client.List(ctx, nsxServiceAccountList)
		return err
	})
	if err != nil {
		log.Error(err, "failed to list NSXServiceAccount in Service handler")
		return requests
	}

	for _, nsxserviceaccount := range nsxServiceAccountList.Items {
		// Only enqueue NSXServiceAccounts that use SupervisorManagementProxy
		// Skip VMCIProxy since it uses hardcoded addresses (127.0.0.1) and is not affected by Service IP changes
		if nsxserviceaccount.Spec.Proxy == nsxvmwarecomv1alpha1.VMCIProxy {
			continue
		}

		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: nsxserviceaccount.GetNamespace(),
				Name:      nsxserviceaccount.GetName(),
			},
		})
	}
	return requests
}

// Start setup manager and launch GC
func (r *NSXServiceAccountReconciler) Start(mgr ctrl.Manager) error {
	err := r.setupWithManager(mgr)
	if err != nil {
		return err
	}
	return nil
}

// CollectGarbage collect NSXServiceAccount which has been removed from crd.
// it implements the interface GarbageCollector method.
func (r *NSXServiceAccountReconciler) CollectGarbage(ctx context.Context) error {
	log.Info("nsx service account garbage collector started")
	ca = r.Service.NSXConfig.GetCACert()
	nsxServiceAccountList := &nsxvmwarecomv1alpha1.NSXServiceAccountList{}
	var gcSuccessCount, gcErrorCount uint32
	var err error
	nsxServiceAccountUIDSet := r.Service.ListNSXServiceAccountRealization()
	if len(nsxServiceAccountUIDSet) == 0 {
		return nil
	}
	err = r.Client.List(ctx, nsxServiceAccountList)
	if err != nil {
		log.Error(err, "failed to list NSXServiceAccount CR")
		return err
	}
	gcSuccessCount, gcErrorCount = r.garbageCollector(nsxServiceAccountUIDSet, nsxServiceAccountList)
	log.Debug("gc collects NSXServiceAccount CR", "success", gcSuccessCount, "error", gcErrorCount)
	count, ca = r.validateRealized(count, ca, nsxServiceAccountList)
	if gcErrorCount > 0 {
		return fmt.Errorf("errors found in NSXServiceAccount garbage collection: %d", gcErrorCount)
	}
	return nil
}

func (r *NSXServiceAccountReconciler) RestoreReconcile() error {
	log.Info("Starting NSXServiceAccount RestoreReconcile")
	accounts := &nsxvmwarecomv1alpha1.NSXServiceAccountList{}
	if err := r.Client.List(context.Background(), accounts); err != nil {
		return fmt.Errorf("failed to get NSXServiceAccount restore list: %w", err)
	}
	var errorList []error
	// TODO: Known issue: realized-account priority is local to this Supervisor.
	// Coordinate restore ordering across Supervisors sharing NSX so new accounts
	// cannot consume capacity ahead of realized accounts on other Supervisors.
	for _, account := range accounts.Items {
		if !nsxsasvc.IsNSXServiceAccountRealized(&account.Status) {
			continue
		}
		key := client.ObjectKeyFromObject(&account)
		result, err := r.reconcile(context.Background(), ctrl.Request{NamespacedName: key})
		if _, deferred := capacityBackoff(err); deferred {
			// Capacity exhaustion must not prevent other resources from restoring
			// or cause an operator restart loop. Normal reconciliation retries the
			// account after startup, including accounts still marked realized.
			log.Info("Deferring NSXServiceAccount restore until CCP capacity is available", "nsxserviceaccount", key)
			continue
		}
		if err == nil && common.IsReconcileResultRequeue(result) {
			err = fmt.Errorf("reconciliation deferred, requeue after %v", result.RequeueAfter)
		}
		if err != nil {
			errorList = append(errorList, fmt.Errorf("failed to restore NSXServiceAccount %s: %w", key, err))
		}
	}
	if len(errorList) > 0 {
		return fmt.Errorf("errors found in NSXServiceAccount restore: %v", errorList)
	}
	return nil
}

func (r *NSXServiceAccountReconciler) StartController(mgr ctrl.Manager, _ webhook.Server) error {
	log.Info("Starting NSXServiceAccountController")
	if err := r.Start(mgr); err != nil {
		log.Error(err, "Failed to create controller", "controller", "NSXServiceAccount")
		return err
	}
	go common.GenericGarbageCollector(make(chan bool), servicecommon.GCInterval, r.CollectGarbage)
	return nil
}

func NewNSXServiceAccountReconciler(mgr ctrl.Manager, commonService servicecommon.Service) *NSXServiceAccountReconciler {
	log.Info("Initializing NSXServiceAccountController")
	nsxServiceAccountReconcile := &NSXServiceAccountReconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		Recorder: mgr.GetEventRecorderFor("nsxserviceaccount-controller"), //nolint:staticcheck // record.EventRecorder; StatusUpdater not on events.EventRecorder yet
	}
	nsxServiceAccountService, err := nsxsasvc.InitializeNSXServiceAccount(commonService)
	if err != nil {
		log.Error(err, "Failed to initialize service", "controller", "NSXServiceAccount")
		os.Exit(1)
	}
	nsxServiceAccountReconcile.Service = nsxServiceAccountService
	nsxServiceAccountReconcile.StatusUpdater = common.NewStatusUpdater(nsxServiceAccountReconcile.Client, nsxServiceAccountReconcile.Service.NSXConfig, nsxServiceAccountReconcile.Recorder, common.MetricResTypeNSXServiceAccount, "ServiceAccount", "NSXServiceAccount")
	return nsxServiceAccountReconcile
}

func (r *NSXServiceAccountReconciler) validateRealized(count uint16, ca []byte, nsxServiceAccountList *nsxvmwarecomv1alpha1.NSXServiceAccountList) (uint16, []byte) {
	// Validate ca at first time
	// Validate client cert every GCValidationInterval
	setCountToZero := false
	if count == 0 {
		var nsxRestoreStatus *nsxvmwarecomv1alpha1.NSXRestoreStatus
		var err error
		if r.Service.NSXClient.NSXCheckVersion(nsx.ServiceAccountRestore) {
			nsxRestoreStatus, err = r.Service.GetNSXRestoreStatus()
			if err != nil {
				log.Error(err, "error getting NSX restore status")
				setCountToZero = true
			}
		}
		for _, account := range nsxServiceAccountList.Items {
			nsxServiceAccount := account
			if nsxsasvc.IsNSXServiceAccountRealized(&nsxServiceAccount.Status) {
				if err := r.Service.ValidateAndUpdateRealizedNSXServiceAccount(context.TODO(), &nsxServiceAccount, ca, nsxRestoreStatus); err != nil {
					log.Error(err, "Failed to update realized NSXServiceAccount", "namespace", nsxServiceAccount.Namespace, "name", nsxServiceAccount.Name)
					setCountToZero = true
				}
			}
		}
		ca = nil
	}
	count++
	if count == servicecommon.GCValidationInterval || setCountToZero {
		count = 0
	}
	return count, ca
}

func (r *NSXServiceAccountReconciler) garbageCollector(nsxServiceAccountUIDSet sets.Set[string], nsxServiceAccountList *nsxvmwarecomv1alpha1.NSXServiceAccountList) (gcSuccessCount, gcErrorCount uint32) {
	nsxServiceAccountCRUIDMap := map[string]types.NamespacedName{}
	for _, nsxServiceAccount := range nsxServiceAccountList.Items {
		nsxServiceAccountCRUIDMap[string(nsxServiceAccount.UID)] = types.NamespacedName{
			Namespace: nsxServiceAccount.Namespace,
			Name:      nsxServiceAccount.Name,
		}
	}

	for nsxServiceAccountUID := range nsxServiceAccountUIDSet {
		if _, ok := nsxServiceAccountCRUIDMap[nsxServiceAccountUID]; ok {
			continue
		}
		log.Debug("gc collects NSXServiceAccount CR", "UID", nsxServiceAccountUID)
		namespacedName := r.Service.GetNSXServiceAccountNameByUID(nsxServiceAccountUID)
		if namespacedName.Namespace == "" || namespacedName.Name == "" {
			log.Info("gc cannot get namespace/name, skip", "namespace", namespacedName.Namespace, "name", namespacedName.Name, "uid", nsxServiceAccountUID)
			continue
		}
		r.StatusUpdater.IncreaseDeleteTotal()
		err := r.Service.DeleteNSXServiceAccount(context.TODO(), namespacedName, types.UID(nsxServiceAccountUID))
		if err != nil {
			gcErrorCount++
			r.StatusUpdater.IncreaseDeleteFailTotal()
		} else {
			gcSuccessCount++
			r.StatusUpdater.IncreaseDeleteSuccessTotal()
		}
	}
	return
}

// setCCPRestoreBlocked reports restore failures without changing the account's
// realization state, which reconciliation uses to choose the restore path.
func (r *NSXServiceAccountReconciler) setCCPRestoreBlocked(ctx context.Context, obj *nsxvmwarecomv1alpha1.NSXServiceAccount, capacityErr error) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &nsxvmwarecomv1alpha1.NSXServiceAccount{}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(obj), latest); err != nil {
			return err
		}
		var changed bool
		if capacityErr == nil {
			changed = meta.RemoveStatusCondition(&latest.Status.Conditions, nsxvmwarecomv1alpha1.ConditionTypeCCPRestoreBlocked)
		} else {
			changed = meta.SetStatusCondition(&latest.Status.Conditions, metav1.Condition{
				Type:               nsxvmwarecomv1alpha1.ConditionTypeCCPRestoreBlocked,
				Status:             metav1.ConditionTrue,
				Reason:             "CCPConnectionCapacityFull",
				Message:            capacityErr.Error(),
				ObservedGeneration: latest.Generation,
			})
		}
		if changed {
			return r.Client.Status().Update(ctx, latest)
		}
		return nil
	})
}

func updateNSXServiceAccountStatuswithError(c client.Client, ctx context.Context, obj client.Object, _ metav1.Time, e error, _ ...interface{}) {
	if e == nil {
		return
	}
	nsa := obj.(*nsxvmwarecomv1alpha1.NSXServiceAccount)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &nsxvmwarecomv1alpha1.NSXServiceAccount{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(nsa), latest); err != nil {
			return err
		}
		latest.Status.Phase = nsxvmwarecomv1alpha1.NSXServiceAccountPhaseFailed
		latest.Status.Reason = fmt.Sprintf("Error: %v", e)
		latest.Status.Conditions = nsxsasvc.GenerateNSXServiceAccountConditions(
			latest.Status.Conditions, latest.Generation, metav1.ConditionFalse,
			nsxvmwarecomv1alpha1.ConditionReasonRealizationError, latest.Status.Reason)
		if err := c.Status().Update(ctx, latest); err != nil {
			return err
		}
		nsa.ResourceVersion = latest.ResourceVersion
		nsa.Status = latest.Status
		return nil
	})
	if err != nil {
		log.Error(err, "Update NSXServiceAccount failed", "Namespace", nsa.Namespace, "Name", nsa.Name)
	}
}
