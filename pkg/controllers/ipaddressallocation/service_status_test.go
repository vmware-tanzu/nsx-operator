package ipaddressallocation

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

func TestServiceAllocationStatus(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, v1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "lb", Namespace: "test", UID: "current", Generation: 2},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
		Status:     v1.ServiceStatus{Conditions: []metav1.Condition{{Type: "DNSReady", Status: metav1.ConditionTrue}}},
	}
	child := func(name string) *v1alpha1.IPAddressAllocation {
		return &v1alpha1.IPAddressAllocation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: svc.Namespace, OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: svc.Name, UID: svc.UID}}}}
	}
	a, b, stale := child("a"), child("b"), child("stale")
	stale.OwnerReferences[0].UID = "replaced"
	a.Status.Conditions = []v1alpha1.Condition{{Type: v1alpha1.Ready, Status: v1.ConditionFalse, Message: "NSX rejected VIP"}}
	r := serviceAllocationStatusReconciler{fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(svc, a).WithObjects(svc, a, b, stale).WithIndex(a, serviceOwnerIndex, serviceOwnerKeys).Build()}
	check := func(status metav1.ConditionStatus) {
		t.Helper()
		key := client.ObjectKeyFromObject(svc)
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
		var got v1.Service
		require.NoError(t, r.Get(ctx, key, &got))
		require.NotNil(t, meta.FindStatusCondition(got.Status.Conditions, "DNSReady"))
		cond := meta.FindStatusCondition(got.Status.Conditions, serviceIPAllocatedCondition)
		if status == "" {
			require.Nil(t, cond)
			return
		}
		require.NotNil(t, cond)
		require.Equal(t, status, cond.Status)
		require.EqualValues(t, 2, cond.ObservedGeneration)
		if status == metav1.ConditionFalse {
			require.Contains(t, cond.Message, "NSX rejected VIP")
		}
	}
	check(metav1.ConditionFalse)
	b.Status.Conditions = []v1alpha1.Condition{{Type: v1alpha1.Ready, Status: v1.ConditionTrue}}
	require.NoError(t, r.Status().Update(ctx, b))
	check(metav1.ConditionFalse)
	a.Status.Conditions = nil
	require.NoError(t, r.Status().Update(ctx, a))
	check(metav1.ConditionUnknown)
	require.NoError(t, r.Delete(ctx, a))
	check(metav1.ConditionUnknown)
	b.Status.AllocationIPs = "192.0.2.10"
	require.NoError(t, r.Status().Update(ctx, b))
	check(metav1.ConditionTrue)
	require.NoError(t, r.Delete(ctx, b))
	check("")
}
