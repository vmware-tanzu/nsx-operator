package gateway

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	mockclient "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	mockdns "github.com/vmware-tanzu/nsx-operator/pkg/mock/dnsrecordprovider"
	mockgateway "github.com/vmware-tanzu/nsx-operator/pkg/mock/gateway"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
	extdns "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/endpoint"
)

type staleRouteListClient struct{ client.Client }

func TestGatewayGarbageCollectorStopsOnCancellation(t *testing.T) {
	started := make(chan struct{})
	finished := make(chan error, 1)
	gc := &gatewayGarbageCollector{
		interval: time.Millisecond,
		collect: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		},
	}
	require.True(t, gc.NeedLeaderElection())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { finished <- gc.Start(ctx) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("garbage collection did not start")
	}
	cancel()
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("garbage collection did not stop after cancellation")
	}
}

type missingRouteClient struct{ client.Client }

func (c missingRouteClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*gatewayv1.HTTPRoute); ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "httproutes"}, key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestRouteReconcileChecksAPIWhenCacheIsStale(t *testing.T) {
	ctx := context.Background()
	route := gcTestHTTPRoute("route")
	api := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route).Build()
	r := &GatewayReconciler{Client: missingRouteClient{Client: api}, APIReader: api, ipCache: NewGatewayIPCache()}
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, nil)
	result, err := sub.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)})
	require.NoError(t, err)
	require.Equal(t, 10*time.Second, result.RequeueAfter)
}

func TestRouteCreateWithoutHostnameEnqueues(t *testing.T) {
	r := &GatewayReconciler{ipCache: NewGatewayIPCache()}
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, nil)
	route := gcTestHTTPRoute("route")
	route.Spec.Hostnames = nil
	require.True(t, sub.predicateFuncsRouteDNS().Create(event.CreateEvent{Object: route}))
}

type failRouteListClient struct {
	client.Client
	fail   atomic.Bool
	failed chan struct{}
}

func (c *failRouteListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*gatewayv1.HTTPRouteList); ok && c.fail.Load() {
		if c.failed != nil {
			select {
			case c.failed <- struct{}{}:
			default:
			}
		}
		return errors.New("injected route list failure")
	}
	return c.Client.List(ctx, list, opts...)
}

func (c staleRouteListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if routes, ok := list.(*gatewayv1.HTTPRouteList); ok {
		routes.Items = []gatewayv1.HTTPRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "primary"}}}
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

func gcTestHTTPRoute(name string) *gatewayv1.HTTPRoute {
	ref := gatewayv1.ParentReference{Name: "gw"}
	return &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
		Spec:   gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{"shared.example.com"}},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{ParentRef: ref, Conditions: []metav1.Condition{{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue}}}}}}}
}

func gcTestGateway() *gatewayv1.Gateway {
	hostname := gatewayv1.Hostname("shared.example.com")
	return &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "gw"},
		Spec: gatewayv1.GatewaySpec{GatewayClassName: "istio", Listeners: []gatewayv1.Listener{{
			Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &hostname,
		}}},
		Status: gatewayv1.GatewayStatus{
			Addresses:  []gatewayv1.GatewayStatusAddress{{Value: "192.0.2.1"}},
			Conditions: []metav1.Condition{{Type: string(gatewayv1.GatewayConditionProgrammed), Status: metav1.ConditionTrue}},
			Listeners:  []gatewayv1.ListenerStatus{{Name: "web", Conditions: []metav1.Condition{{Type: string(gatewayv1.ListenerConditionAccepted), Status: metav1.ConditionTrue}}}},
		},
	}
}

func gcTestValidateEndpoints(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
	if len(eps) == 0 {
		return nil, nil, nil
	}
	return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "shared")}, nil, nil
}

func TestGCRequeuesRecreatedContributor(t *testing.T) {
	ctx := context.Background()
	route := gcTestHTTPRoute("contributor")
	gw := gcTestGateway()
	base := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route, gw).WithStatusSubresource(&gatewayv1.HTTPRoute{}, &gatewayv1.Gateway{}).Build()
	c := staleRouteListClient{Client: base}
	mc := gomock.NewController(t)
	d := mockdns.NewMockDNSRecordProvider(mc)
	s := mockgateway.NewMockStatusUpdater(mc)
	primary := types.NamespacedName{Namespace: "ns", Name: "primary"}
	contributor := client.ObjectKeyFromObject(route)
	hasContribution := true
	d.EXPECT().ListRecordOwnerResource().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(primary)})
	d.EXPECT().ListRecordContributors().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(contributor)})
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(gcTestValidateEndpoints)
	d.EXPECT().CreateOrUpdateRecords(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, batch *dns.AggregatedDNSEndpoints) (bool, error) {
		require.Equal(t, "contributor", batch.Owner.GetName())
		hasContribution = true
		return true, nil
	})
	s.EXPECT().UpdateSuccess(gomock.Any(), gomock.Any(), gomock.Any())
	r := &GatewayReconciler{Client: c, DNS: d, StatusUpdater: s, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, gatewayCacheEntry(gw, nil))
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	r.apiResources.routeReconcilers = []routeReconciler{sub}
	deleted := make(map[string]sets.Set[types.NamespacedName])
	require.NoError(t, gcOwnerMissingDNSRecords(ctx, r, nil, deleted))
	require.True(t, hasContribution, "GC must not modify the live contributor")
	require.NoError(t, r.enqueueGCReconcile(ctx, deleted))
	select {
	case e := <-sub.resyncCh:
		result, err := sub.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e.Object)})
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)
	case <-time.After(time.Second):
		t.Fatal("compensation was not enqueued")
	}
	require.True(t, hasContribution, "the recreated Route is reconciled after GC")
}

func TestGCCompensationEnqueueHonorsCancellation(t *testing.T) {
	r := &GatewayReconciler{ipCache: NewGatewayIPCache()}
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, nil)
	for i := 0; i < cap(sub.resyncCh); i++ {
		sub.resyncCh <- event.TypedGenericEvent[*gatewayv1.HTTPRoute]{Object: &gatewayv1.HTTPRoute{}}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := sub.enqueueRoute(ctx, types.NamespacedName{Namespace: "ns", Name: "route"})
	require.ErrorIs(t, err, context.Canceled)
}

func TestRouteCompensationBeforeGatewayRecovery(t *testing.T) {
	ctx := context.Background()
	route := gcTestHTTPRoute("route")
	gw := gcTestGateway()
	index := (&genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{}).routeParentGatewayIndexFunc
	c := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route, gw).
		WithStatusSubresource(route, gw).WithIndex(&gatewayv1.HTTPRoute{}, routeParentGatewayIndex, index).Build()
	mc := gomock.NewController(t)
	d := mockdns.NewMockDNSRecordProvider(mc)
	s := setupMockStatusUpdater(mc)
	d.EXPECT().DeleteRecordByOwnerNN(ctx, dns.ResourceKindGateway, "ns", "gw").Return(false, nil)
	d.EXPECT().DeleteRecordByOwnerNN(ctx, dns.ResourceKindHTTPRoute, "ns", "route").Return(true, nil)
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(gcTestValidateEndpoints)
	d.EXPECT().CreateOrUpdateRecords(ctx, gomock.Any()).Return(true, nil)
	r := &GatewayReconciler{Client: c, DNS: d, StatusUpdater: s, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	r.apiResources.routeReconcilers = []routeReconciler{sub}
	workerCtx, cancelWorker := context.WithCancel(ctx)
	defer cancelWorker()
	go func() { _ = r.runRouteDNSResyncQueue(workerCtx) }()
	result, err := sub.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)})
	require.NoError(t, err)
	require.Equal(t, common.ResultRequeueAfter10sec, result)
	_, ok := r.ipCache.get(client.ObjectKeyFromObject(gw))
	require.False(t, ok)
	result, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gw)})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	_, ok = r.ipCache.get(client.ObjectKeyFromObject(gw))
	require.True(t, ok)
	select {
	case e := <-sub.resyncCh:
		result, err = sub.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e.Object)})
		require.NoError(t, err)
		require.Equal(t, ctrl.Result{}, result)
	case <-time.After(time.Second):
		t.Fatal("Gateway recovery did not enqueue the attached Route")
	}
}

func TestGatewayRecoveryLostRouteResync(t *testing.T) {
	ctx := context.Background()
	route := gcTestHTTPRoute("route")
	gw := gcTestGateway()
	index := (&genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{}).routeParentGatewayIndexFunc
	base := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route, gw).
		WithStatusSubresource(route, gw).WithIndex(&gatewayv1.HTTPRoute{}, routeParentGatewayIndex, index).Build()
	failed := make(chan struct{}, 1)
	c := &failRouteListClient{Client: base, failed: failed}
	mc := gomock.NewController(t)
	d := mockdns.NewMockDNSRecordProvider(mc)
	s := setupMockStatusUpdater(mc)
	hasDNS := true
	d.EXPECT().DeleteRecordByOwnerNN(ctx, dns.ResourceKindHTTPRoute, "ns", "route").DoAndReturn(func(context.Context, string, string, string) (bool, error) { hasDNS = false; return true, nil })
	d.EXPECT().DeleteRecordByOwnerNN(ctx, dns.ResourceKindGateway, "ns", "gw").Return(false, nil).Times(1)
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(gcTestValidateEndpoints)
	d.EXPECT().CreateOrUpdateRecords(ctx, gomock.Any()).DoAndReturn(func(context.Context, *dns.AggregatedDNSEndpoints) (bool, error) {
		hasDNS = true
		return true, nil
	})
	r := &GatewayReconciler{Client: c, DNS: d, StatusUpdater: s, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	r.apiResources.routeReconcilers = []routeReconciler{sub}
	workerCtx, cancelWorker := context.WithCancel(ctx)
	workerDone := make(chan error, 1)
	go func() { workerDone <- r.runRouteDNSResyncQueue(workerCtx) }()
	defer func() {
		cancelWorker()
		require.NoError(t, <-workerDone)
	}()

	// GC has removed the Gateway cache; a Route reconcile runs before recovery.
	result, err := sub.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)})
	require.NoError(t, err)
	require.Equal(t, common.ResultRequeueAfter10sec, result)
	require.False(t, hasDNS, "Route DNS is removed while its parent cache is unavailable")

	// Gateway recovery schedules Route fan-out without waiting for its Route list.
	c.fail.Store(true)
	result, err = r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(gw)})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	_, ok := r.ipCache.get(client.ObjectKeyFromObject(gw))
	require.True(t, ok)

	// The independent worker retries the failed list even without another Gateway event.
	select {
	case <-failed:
	case <-time.After(time.Second):
		t.Fatal("Route fan-out worker did not attempt the indexed Route list")
	}
	c.fail.Store(false)

	// The retried fan-out restores the Route DNS record.
	var e event.TypedGenericEvent[*gatewayv1.HTTPRoute]
	select {
	case e = <-sub.resyncCh:
	case <-time.After(time.Second):
		t.Fatal("Route fan-out worker did not retry after the list failure")
	}
	result, err = sub.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e.Object)})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
	require.True(t, hasDNS)
}

func TestGCContributorBeforePrimary(t *testing.T) {
	env := setupTestEnv(t)
	r := env.reconciler
	r.apiResources.routeReconcilers = []routeReconciler{newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })}
	env.client.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		list.(*gatewayv1.HTTPRouteList).Items = []gatewayv1.HTTPRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "live"}}}
		return nil
	})
	primary := types.NamespacedName{Namespace: "ns", Name: "primary"}
	contributor := types.NamespacedName{Namespace: "ns", Name: "contributor"}
	env.dns.EXPECT().ListRecordOwnerResource().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(primary)})
	env.dns.EXPECT().ListRecordContributors().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(contributor, types.NamespacedName{Namespace: "ns", Name: "live"})})
	deleted := make(map[string]sets.Set[types.NamespacedName])
	require.NoError(t, gcOwnerMissingDNSRecords(env.ctx, r, nil, deleted))
	require.Equal(t, sets.New(primary, contributor), deleted[dns.ResourceKindHTTPRoute])
	rr := r.apiResources.routeReconcilers[0].(*genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute])
	require.NoError(t, r.enqueueGCReconcile(env.ctx, deleted))
	got := sets.New[types.NamespacedName]()
	for i := 0; i < 2; i++ {
		select {
		case e := <-rr.resyncCh:
			got.Insert(client.ObjectKeyFromObject(e.Object))
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for Route to be enqueued")
		}
	}
	require.Equal(t, sets.New(primary, contributor), got)
}

func TestGCDoesNotScheduleLiveOwners(t *testing.T) {
	env := setupTestEnv(t)
	r := env.reconciler
	r.apiResources.routeReconcilers = []routeReconciler{newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })}
	live := types.NamespacedName{Namespace: "ns", Name: "route"}
	env.client.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		list.(*gatewayv1.HTTPRouteList).Items = []gatewayv1.HTTPRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: live.Namespace, Name: live.Name}}}
		return nil
	})
	owners := map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(live)}
	env.dns.EXPECT().ListRecordOwnerResource().Return(owners)
	env.dns.EXPECT().ListRecordContributors().Return(owners)
	deleted := make(map[string]sets.Set[types.NamespacedName])
	require.NoError(t, gcOwnerMissingDNSRecords(env.ctx, r, nil, deleted))
	require.Empty(t, deleted)
}

func TestGCCleansOwnersForUnregisteredRouteKind(t *testing.T) {
	env := setupTestEnv(t)
	primary := types.NamespacedName{Namespace: "ns", Name: "primary"}
	contributor := types.NamespacedName{Namespace: "ns", Name: "contributor"}
	env.dns.EXPECT().ListRecordOwnerResource().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindTLSRoute: sets.New(primary)})
	env.dns.EXPECT().ListRecordContributors().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindTLSRoute: sets.New(contributor)})
	removeFirst := env.dns.EXPECT().DeleteContributionsByOwnerNN(gomock.Any(), dns.ResourceKindTLSRoute, "ns", gomock.Any()).Return(true, nil).Times(2)
	env.dns.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindTLSRoute, "ns", gomock.Any()).Return(true, nil).Times(2).After(removeFirst)
	candidates := make(map[string]sets.Set[types.NamespacedName])
	require.NoError(t, gcOwnerMissingDNSRecords(env.ctx, env.reconciler, nil, candidates))
	require.Equal(t, sets.New(primary, contributor), candidates[dns.ResourceKindTLSRoute])
	require.NoError(t, env.reconciler.cleanupUnregisteredRouteKinds(env.ctx, candidates))
}

func TestGCEnqueuesRegisteredRouteWhenUnregisteredCleanupFails(t *testing.T) {
	env := setupTestEnv(t)
	r := env.reconciler
	r.apiResources.gatewayEnabled = true
	route := types.NamespacedName{Namespace: "ns", Name: "http-route"}
	unregistered := types.NamespacedName{Namespace: "ns", Name: "tls-route"}
	rr := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	r.apiResources.routeReconcilers = []routeReconciler{rr}
	env.client.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(2)
	env.dns.EXPECT().ListReferredGatewayNN().Return(nil)
	env.dns.EXPECT().ListRecordOwnerResource().Return(nil)
	env.dns.EXPECT().ListRecordContributors().Return(map[string]sets.Set[types.NamespacedName]{
		dns.ResourceKindHTTPRoute: sets.New(route),
		dns.ResourceKindTLSRoute:  sets.New(unregistered),
	})
	env.dns.EXPECT().DeleteContributionsByOwnerNN(gomock.Any(), dns.ResourceKindTLSRoute, unregistered.Namespace, unregistered.Name).Return(false, assert.AnError)
	require.ErrorIs(t, r.CollectGarbage(env.ctx), assert.AnError)
	select {
	case e := <-rr.resyncCh:
		require.Equal(t, route, client.ObjectKeyFromObject(e.Object))
	default:
		t.Fatal("registered HTTPRoute was not enqueued")
	}
}

func TestGCGatewayCompensation(t *testing.T) {
	env := setupTestEnv(t)
	r := env.reconciler
	r.gatewayResyncCh = make(chan event.GenericEvent, 2)
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	referred := types.NamespacedName{Namespace: "ns", Name: "referred"}
	valid := types.NamespacedName{Namespace: "ns", Name: "valid"}
	env.dns.EXPECT().ListRecordOwnerResource().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindGateway: sets.New(owner, referred, valid)})
	env.dns.EXPECT().ListRecordContributors().Return(nil)
	// A Gateway found through the gateway reference index can also be a DNS owner.
	deleted := map[string]sets.Set[types.NamespacedName]{dns.ResourceKindGateway: sets.New(referred)}
	require.NoError(t, gcOwnerMissingDNSRecords(env.ctx, r, sets.New(valid), deleted))
	require.Equal(t, sets.New(owner, referred), deleted[dns.ResourceKindGateway])
	require.NoError(t, r.enqueueGCReconcile(env.ctx, deleted))
	got := sets.New[types.NamespacedName]()
	for i := 0; i < 2; i++ {
		select {
		case e := <-r.gatewayResyncCh:
			got.Insert(client.ObjectKeyFromObject(e.Object))
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for Gateway to be enqueued")
		}
	}
	require.Equal(t, sets.New(owner, referred), got)
}

func TestCollectGarbage(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name           string
		gatewayEnabled bool
		setupMock      func(*mockclient.MockClient, *mockdns.MockDNSRecordProvider, *GatewayReconciler)
		wantErr        bool
	}{
		{
			name:           "success",
			gatewayEnabled: true,
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, r *GatewayReconciler) {
				c.EXPECT().List(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				c.EXPECT().Get(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				d.EXPECT().ListRecordOwnerResource().Return(map[string]sets.Set[types.NamespacedName]{
					"Gateway": sets.New(types.NamespacedName{Namespace: "ns", Name: "gw1"}),
				}).AnyTimes()
				d.EXPECT().ListRecordContributors().Return(nil).AnyTimes()
				d.EXPECT().ListReferredGatewayNN().Return(sets.New(types.NamespacedName{Namespace: "ns", Name: "gw1"})).AnyTimes()
				d.EXPECT().DeleteRecordByOwnerNN(ctx, gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
			},
			wantErr: false,
		},
		{
			name:           "gateway-disabled",
			gatewayEnabled: false,
			setupMock:      func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, r *GatewayReconciler) {},
			wantErr:        false,
		},
		{
			name:           "list-gateway-error",
			gatewayEnabled: true,
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, r *GatewayReconciler) {
				c.EXPECT().List(ctx, gomock.Any(), gomock.Any()).Return(assert.AnError).Times(1)
			},
			wantErr: true,
		},
		{
			name:           "list-route-error",
			gatewayEnabled: true,
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, r *GatewayReconciler) {
				rr := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](
					r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
				r.apiResources.routeReconcilers = []routeReconciler{rr}

				// Return nil for Gateway list, then error for Route list
				c.EXPECT().List(ctx, gomock.AssignableToTypeOf(&gatewayv1.GatewayList{}), gomock.Any()).Return(nil).Times(1)
				c.EXPECT().List(ctx, gomock.AssignableToTypeOf(&gatewayv1.HTTPRouteList{}), gomock.Any()).Return(assert.AnError).Times(1)

				d.EXPECT().ListRecordOwnerResource().Return(nil).AnyTimes()
				d.EXPECT().ListRecordContributors().Return(nil).AnyTimes()
				d.EXPECT().ListReferredGatewayNN().Return(nil).AnyTimes()
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := setupTestEnv(t)
			r := env.reconciler
			r.gatewayResyncCh = make(chan event.GenericEvent, 10)
			r.apiResources.gatewayEnabled = tc.gatewayEnabled
			r.apiResources.listenerSetEnabled = tc.gatewayEnabled
			r.StatusUpdater = setupMockStatusUpdater(env.ctrl)

			tc.setupMock(env.client, env.dns, r)

			err := r.CollectGarbage(env.ctx)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
