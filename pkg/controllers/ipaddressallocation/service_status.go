package ipaddressallocation

import (
	"context"
	"fmt"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
)

const serviceIPAllocatedCondition = "LoadBalancerIPAllocated"
const serviceOwnerIndex = "ipAddressAllocation.serviceOwner"

func serviceOwnerKeys(obj client.Object) []string {
	var keys []string
	for _, owner := range obj.GetOwnerReferences() {
		if owner.APIVersion == "v1" && owner.Kind == "Service" && owner.UID != "" {
			keys = append(keys, owner.Name+"/"+string(owner.UID))
		}
	}
	return keys
}

// Reconcile by Service so sibling updates and deletions converge on one condition.
type serviceAllocationStatusReconciler struct {
	client.Client
}

func registerServiceAllocationStatus(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1alpha1.IPAddressAllocation{}, serviceOwnerIndex, serviceOwnerKeys); err != nil {
		return err
	}
	relevant := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		svc := obj.(*v1.Service)
		return svc.Spec.Type == v1.ServiceTypeLoadBalancer || meta.FindStatusCondition(svc.Status.Conditions, serviceIPAllocatedCondition) != nil
	})
	return ctrl.NewControllerManagedBy(mgr).Named("service-ip-allocation-status").
		For(&v1.Service{}, builder.WithPredicates(relevant)).
		Owns(&v1alpha1.IPAddressAllocation{}, builder.MatchEveryOwner).
		WithEventFilter(common.VPCNamespacePredicate(mgr.GetClient())).
		Complete(&serviceAllocationStatusReconciler{mgr.GetClient()})
}

func (r *serviceAllocationStatusReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var svc v1.Service
	if err := r.Get(ctx, req.NamespacedName, &svc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !svc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var children v1alpha1.IPAddressAllocationList
	if svc.Spec.Type == v1.ServiceTypeLoadBalancer {
		if err := r.List(ctx, &children, client.InNamespace(svc.Namespace), client.MatchingFields{serviceOwnerIndex: svc.Name + "/" + string(svc.UID)}); err != nil {
			return ctrl.Result{}, err
		}
	}
	condition := allocationCondition(children.Items)
	var changed bool
	if condition == nil {
		changed = meta.RemoveStatusCondition(&svc.Status.Conditions, serviceIPAllocatedCondition)
	} else {
		condition.ObservedGeneration = svc.Generation
		changed = meta.SetStatusCondition(&svc.Status.Conditions, *condition)
	}
	if changed {
		return ctrl.Result{}, r.Status().Update(ctx, &svc)
	}
	return ctrl.Result{}, nil
}

func allocationCondition(children []v1alpha1.IPAddressAllocation) *metav1.Condition {
	var active, pending bool
	var failedName string
	var failure *v1alpha1.Condition
	for i := range children {
		child := &children[i]
		if !child.DeletionTimestamp.IsZero() {
			continue
		}
		active = true
		ready := getExistingConditionOfType(v1alpha1.Ready, child.Status.Conditions)
		switch {
		case ready != nil && ready.Status == v1.ConditionFalse:
			// Pick a stable failure regardless of cache iteration order.
			if failure == nil || child.Name < failedName {
				failedName, failure = child.Name, ready
			}
		case ready == nil || ready.Status != v1.ConditionTrue || child.Status.AllocationIPs == "":
			pending = true
		}
	}
	switch {
	case failure != nil:
		return &metav1.Condition{Type: serviceIPAllocatedCondition, Status: metav1.ConditionFalse, Reason: "IPAddressAllocationFailed", Message: fmt.Sprintf("%s: %s", failedName, failure.Message)}
	case pending:
		return &metav1.Condition{Type: serviceIPAllocatedCondition, Status: metav1.ConditionUnknown, Reason: "IPAddressAllocationPending", Message: "Waiting for LoadBalancer IP allocation"}
	case active:
		return &metav1.Condition{Type: serviceIPAllocatedCondition, Status: metav1.ConditionTrue, Reason: "IPAddressAllocationReady", Message: "All LoadBalancer IP allocations are ready"}
	default:
		return nil
	}
}
