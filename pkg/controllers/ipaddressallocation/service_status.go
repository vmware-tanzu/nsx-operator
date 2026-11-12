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
	var active, pending int
	var failed *v1alpha1.IPAddressAllocation
	for i := range children {
		child := &children[i]
		if !child.DeletionTimestamp.IsZero() {
			continue
		}
		active++
		ready := getExistingConditionOfType(v1alpha1.Ready, child.Status.Conditions)
		switch {
		case ready != nil && ready.Status == v1.ConditionFalse:
			// Pick a stable failure when multiple children fail.
			if failed == nil || child.Name < failed.Name {
				failed = child
			}
		case ready == nil || ready.Status != v1.ConditionTrue || child.Status.AllocationIPs == "":
			pending++
		}
	}
	if active == 0 {
		return nil
	}
	condition := &metav1.Condition{Type: serviceIPAllocatedCondition, Status: metav1.ConditionTrue, Reason: "IPAddressAllocationReady", Message: "All LoadBalancer IP allocations are ready"}
	if failed != nil {
		condition.Status = metav1.ConditionFalse
		condition.Reason = "IPAddressAllocationFailed"
		condition.Message = fmt.Sprintf("%s: %s", failed.Name, getExistingConditionOfType(v1alpha1.Ready, failed.Status.Conditions).Message)
	} else if pending > 0 {
		condition.Status = metav1.ConditionUnknown
		condition.Reason = "IPAddressAllocationPending"
		condition.Message = "Waiting for LoadBalancer IP allocation"
	}
	return condition
}
