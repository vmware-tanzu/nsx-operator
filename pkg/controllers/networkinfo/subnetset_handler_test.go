package networkinfo

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

func TestPredicateFuncsSubnetSet_DeleteFunc(t *testing.T) {
	subnetSet := &v1alpha1.SubnetSet{
		ObjectMeta: v1.ObjectMeta{
			Name:      "pod-default",
			Namespace: "ns-1",
			Labels: map[string]string{
				common.LabelDefaultNetwork: "pod",
			},
		},
	}
	deleteEvent := event.DeleteEvent{
		Object: subnetSet,
	}
	result := PredicateFuncsSubnetSet.DeleteFunc(deleteEvent)
	assert.True(t, result)

	subnetSet = &v1alpha1.SubnetSet{
		ObjectMeta: v1.ObjectMeta{
			Name:      "subnetset-1",
			Namespace: "ns-1",
		},
	}
	deleteEvent = event.DeleteEvent{
		Object: subnetSet,
	}
	result = PredicateFuncsSubnetSet.DeleteFunc(deleteEvent)
	assert.False(t, result)
}

func TestSubnetSetHandler_Delete(t *testing.T) {
	subnetSet := &v1alpha1.SubnetSet{
		ObjectMeta: v1.ObjectMeta{
			Name:      "pod-default",
			Namespace: "ns-1",
			Labels: map[string]string{
				common.LabelDefaultNetwork: "pod",
			},
		},
	}
	deleteEvent := event.DeleteEvent{
		Object: subnetSet,
	}
	queue := workqueue.NewTypedRateLimitingQueue(
		workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())

	defer queue.ShutDown()
	info := &v1alpha1.NetworkInfo{ObjectMeta: v1.ObjectMeta{Name: "retained", Namespace: "ns-1"}}
	other := &v1alpha1.NetworkInfo{ObjectMeta: v1.ObjectMeta{Name: "other", Namespace: "ns-2"}}
	r := createNetworkInfoReconciler([]client.Object{info, other})
	h := SubnetSetHandler{Client: r.Client}
	h.Delete(context.TODO(), deleteEvent, queue)
	require.Equal(t, 1, queue.Len())
	req, _ := queue.Get()
	defer queue.Done(req)
	assert.Equal(t, client.ObjectKeyFromObject(info), req.NamespacedName)
}

func TestEventsEnqueueExistingNetworkInfoNames(t *testing.T) {
	info := &v1alpha1.NetworkInfo{ObjectMeta: v1.ObjectMeta{Name: "retained", Namespace: "ns-1"}}
	r := createNetworkInfoReconciler([]client.Object{info})
	requests := networkInfosInNamespace(context.Background(), r.Client, "ns-1")
	assert.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(info)}}, requests)
	assert.Empty(t, networkInfosInNamespace(context.Background(), r.Client, "ns-2"))
}
