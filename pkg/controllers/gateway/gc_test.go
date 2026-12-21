package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	mockclient "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	mockdns "github.com/vmware-tanzu/nsx-operator/pkg/mock/dnsrecordprovider"
	mockgateway "github.com/vmware-tanzu/nsx-operator/pkg/mock/gateway"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
	extdns "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/endpoint"
	extdnssrc "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/source"
)

type staleRouteListClient struct{ client.Client }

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

func gcTestValidateEndpoints(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
	if len(eps) == 0 {
		return nil, nil, nil
	}
	return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "shared")}, nil, nil
}

func TestGCRequeuesRecreatedContributor(t *testing.T) {
	ctx := context.Background()
	route := gcTestHTTPRoute("contributor")
	base := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route).WithStatusSubresource(&gatewayv1.HTTPRoute{}).Build()
	c := staleRouteListClient{Client: base}
	mc := gomock.NewController(t)
	d := mockdns.NewMockDNSRecordProvider(mc)
	s := mockgateway.NewMockStatusUpdater(mc)
	primary := types.NamespacedName{Namespace: "ns", Name: "primary"}
	contributor := client.ObjectKeyFromObject(route)
	hasContribution := true
	d.EXPECT().ListRecordOwnerResource().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(primary)})
	d.EXPECT().ListRecordContributors().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(contributor)})
	d.EXPECT().DeleteContributionsByOwnerNN(ctx, dns.ResourceKindHTTPRoute, "ns", "contributor").DoAndReturn(func(context.Context, string, string, string) (bool, error) { hasContribution = false; return true, nil })
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(gcTestValidateEndpoints)
	d.EXPECT().CreateOrUpdateRecords(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, batch *dns.AggregatedDNSEndpoints) (bool, error) {
		require.Equal(t, "contributor", batch.Owner.GetName())
		hasContribution = true
		return true, nil
	})
	s.EXPECT().UpdateSuccess(gomock.Any(), gomock.Any(), gomock.Any())
	r := &GatewayReconciler{Client: c, DNS: d, StatusUpdater: s, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, &gatewayDNSCacheEntry{IPs: extdns.Targets{"192.0.2.1"}, AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Filter: "shared.example.com"}}})
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	r.apiResources.routeReconcilers = []routeReconciler{sub}
	deleted := make(map[string]sets.Set[types.NamespacedName])
	require.NoError(t, gcOwnerMissingDNSRecords(ctx, r, nil, deleted))
	require.False(t, hasContribution, "GC acts on its stale snapshot")
	tick := make(chan time.Time, 1)
	r.scheduleGCReconcile(ctx, deleted, tick)
	tick <- time.Now()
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

func TestGCFailureStillCollectsCompensationCandidates(t *testing.T) {
	env := setupTestEnv(t)
	r := env.reconciler
	r.apiResources.routeReconcilers = []routeReconciler{newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })}
	env.client.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
	a := types.NamespacedName{Namespace: "ns", Name: "a"}
	b := types.NamespacedName{Namespace: "ns", Name: "b"}
	env.dns.EXPECT().ListRecordOwnerResource().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(b)})
	env.dns.EXPECT().ListRecordContributors().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(a)})
	env.dns.EXPECT().DeleteContributionsByOwnerNN(gomock.Any(), dns.ResourceKindHTTPRoute, "ns", "a").Return(false, errors.New("NSX unavailable"))
	deleted := make(map[string]sets.Set[types.NamespacedName])
	require.ErrorContains(t, gcOwnerMissingDNSRecords(env.ctx, r, nil, deleted), "NSX unavailable")
	require.Equal(t, sets.New(a, b), deleted[dns.ResourceKindHTTPRoute])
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
	hostname := gatewayv1.Hostname("shared.example.com")
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "gw"},
		Spec:   gatewayv1.GatewaySpec{GatewayClassName: "istio", Listeners: []gatewayv1.Listener{{Name: "web", Hostname: &hostname}}},
		Status: gatewayv1.GatewayStatus{Addresses: []gatewayv1.GatewayStatusAddress{{Value: "192.0.2.1"}}, Conditions: []metav1.Condition{{Type: string(gatewayv1.GatewayConditionProgrammed), Status: metav1.ConditionTrue}}}}
	index := (&genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{}).routeParentGatewayIndexFunc
	c := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route, gw).
		WithStatusSubresource(route, gw).WithIndex(&gatewayv1.HTTPRoute{}, routeParentGatewayIndex, index).Build()
	mc := gomock.NewController(t)
	d := mockdns.NewMockDNSRecordProvider(mc)
	s := setupMockStatusUpdater(mc)
	d.EXPECT().DeleteRecordByOwnerNN(ctx, dns.ResourceKindHTTPRoute, "ns", "route").Return(true, nil)
	d.EXPECT().DeleteRecordByOwnerNN(ctx, dns.ResourceKindGateway, "ns", "gw").Return(false, nil)
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(gcTestValidateEndpoints).Times(2)
	d.EXPECT().CreateOrUpdateRecords(ctx, gomock.Any()).Return(true, nil)
	r := &GatewayReconciler{Client: c, DNS: d, StatusUpdater: s, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	r.apiResources.routeReconcilers = []routeReconciler{sub}
	result, err := sub.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)})
	require.NoError(t, err)
	require.Equal(t, ctrl.Result{}, result)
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
	first := env.dns.EXPECT().DeleteContributionsByOwnerNN(gomock.Any(), dns.ResourceKindHTTPRoute, "ns", "contributor").Return(true, nil)
	env.dns.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindHTTPRoute, "ns", "primary").Return(true, nil).After(first)
	deleted := make(map[string]sets.Set[types.NamespacedName])
	require.NoError(t, gcOwnerMissingDNSRecords(env.ctx, r, nil, deleted))
	require.Equal(t, sets.New(primary, contributor), deleted[dns.ResourceKindHTTPRoute])
	rr := r.apiResources.routeReconcilers[0].(*genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute])
	tick := make(chan time.Time, 1)
	r.scheduleGCReconcile(env.ctx, deleted, tick)
	select {
	case <-rr.resyncCh:
		t.Fatal("Route was enqueued before the delay")
	default:
	}
	tick <- time.Now()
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

func TestGCGatewayCompensation(t *testing.T) {
	env := setupTestEnv(t)
	r := env.reconciler
	r.gatewayResyncCh = make(chan event.GenericEvent, 2)
	owner := types.NamespacedName{Namespace: "ns", Name: "owner"}
	referred := types.NamespacedName{Namespace: "ns", Name: "referred"}
	valid := types.NamespacedName{Namespace: "ns", Name: "valid"}
	env.dns.EXPECT().ListRecordOwnerResource().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindGateway: sets.New(owner, referred, valid)})
	env.dns.EXPECT().ListRecordContributors().Return(nil)
	env.dns.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindGateway, "ns", "owner").Return(true, nil)
	env.dns.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindGateway, "ns", "referred").Return(true, nil)
	// A Gateway found through the gateway reference index can also be a DNS owner.
	deleted := map[string]sets.Set[types.NamespacedName]{dns.ResourceKindGateway: sets.New(referred)}
	require.NoError(t, gcOwnerMissingDNSRecords(env.ctx, r, sets.New(valid), deleted))
	require.Equal(t, sets.New(owner, referred), deleted[dns.ResourceKindGateway])
	tick := make(chan time.Time, 1)
	r.scheduleGCReconcile(env.ctx, deleted, tick)
	select {
	case <-r.gatewayResyncCh:
		t.Fatal("Gateway was enqueued before the delay")
	default:
	}
	tick <- time.Now()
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
