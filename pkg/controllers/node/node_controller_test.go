package node

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/node"
)

func createMockNodeService() *node.NodeService {
	return &node.NodeService{
		Service: servicecommon.Service{
			NSXConfig: &config.NSXOperatorConfig{
				NsxConfig: &config.NsxConfig{},
			},
		},
	}
}

func TestNodeDeletionInvalidationError(t *testing.T) {
	r := &NodeReconciler{Service: createMockNodeService()}
	want := errors.New("failed to invalidate cached transport node")
	p := gomonkey.ApplyMethodFunc(r.Service, "InvalidateHost", func(name string) error {
		assert.Equal(t, "esx-1", name)
		return want
	})
	defer p.Reset()
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "esx-1"}})
	assert.ErrorIs(t, err, want)
}

func TestPredicateFuncsNode(t *testing.T) {
	n := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
	updated := n.DeepCopy()
	updated.Status.Phase = v1.NodeRunning
	assert.False(t, PredicateFuncsNode.Create(event.CreateEvent{Object: n}))
	assert.False(t, PredicateFuncsNode.Generic(event.GenericEvent{Object: n}))
	assert.False(t, PredicateFuncsNode.Update(event.UpdateEvent{ObjectOld: n, ObjectNew: updated}))

	terminating := updated.DeepCopy()
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	assert.True(t, PredicateFuncsNode.Update(event.UpdateEvent{ObjectOld: updated, ObjectNew: terminating}))
	assert.False(t, PredicateFuncsNode.Update(event.UpdateEvent{ObjectOld: terminating, ObjectNew: terminating.DeepCopy()}))
	assert.True(t, PredicateFuncsNode.Delete(event.DeleteEvent{Object: terminating}))
}

func TestNodeReconciler_StartController(t *testing.T) {
	fakeClient := fake.NewClientBuilder().WithObjects().Build()
	nodeService := &node.NodeService{
		Service: servicecommon.Service{
			Client: fakeClient,
		},
	}
	mockMgr := &MockManager{scheme: runtime.NewScheme()}
	patches := gomonkey.ApplyFunc((*NodeReconciler).setupWithManager, func(r *NodeReconciler, mgr manager.Manager) error {
		return nil
	})
	patches.ApplyFunc(common.GenericGarbageCollector, func(cancel chan bool, timeout time.Duration, f func(ctx context.Context) error) {
	})
	defer patches.Reset()
	r := NewNodeReconciler(mockMgr, nodeService)
	err := r.StartController(mockMgr, nil)
	assert.Nil(t, err)
}

type MockManager struct {
	ctrl.Manager
	client client.Client
	scheme *runtime.Scheme
}

func (m *MockManager) GetClient() client.Client {
	return m.client
}

func (m *MockManager) GetScheme() *runtime.Scheme {
	return m.scheme
}

func (m *MockManager) GetEventRecorderFor(name string) record.EventRecorder {
	return nil
}

func (m *MockManager) Add(runnable manager.Runnable) error {
	return nil
}

func (m *MockManager) Start(context.Context) error {
	return nil
}
