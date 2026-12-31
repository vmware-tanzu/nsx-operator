package gateway

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	pkgmock "github.com/vmware-tanzu/nsx-operator/pkg/mock"
	mockclient "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	mockdns "github.com/vmware-tanzu/nsx-operator/pkg/mock/dnsrecordprovider"
	mockgateway "github.com/vmware-tanzu/nsx-operator/pkg/mock/gateway"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
	extdns "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/endpoint"
	extdnssrc "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/source"
)

func TestRouteParentGatewayIndexFunc(t *testing.T) {
	gwGroup := gatewayv1.Group("gateway.networking.k8s.io")
	gwKind := gatewayv1.Kind("Gateway")

	testCases := []struct {
		name string
		obj  client.Object
		want []string
	}{
		{
			name: "HTTPRoute",
			obj: &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: gatewayv1.HTTPRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{{Group: &gwGroup, Kind: &gwKind, Name: "gw1"}},
					},
				},
			},
			want: []string{"default/gw1"},
		},
		{
			name: "GRPCRoute",
			obj: &gatewayv1.GRPCRoute{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: gatewayv1.GRPCRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{{Group: &gwGroup, Kind: &gwKind, Name: "gw1"}},
					},
				},
			},
			want: []string{"default/gw1"},
		},
		{
			name: "TLSRoute",
			obj: &gatewayv1.TLSRoute{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec: gatewayv1.TLSRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{
						ParentRefs: []gatewayv1.ParentReference{{Group: &gwGroup, Kind: &gwKind, Name: "gw1"}},
					},
				},
			},
			want: []string{"default/gw1"},
		},
		{
			name: "Unknown",
			obj:  &gatewayv1.Gateway{},
			want: nil,
		},
		{
			name: "Empty Parents",
			obj:  &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "default"}},
			want: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var keys []string
			switch tc.name {
			case "HTTPRoute", "Empty Parents":
				keys = (&genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{}).routeParentGatewayIndexFunc(tc.obj)
			case "GRPCRoute":
				keys = (&genericRouteReconciler[*GRPCRoute, gatewayv1.GRPCRoute, *gatewayv1.GRPCRoute]{}).routeParentGatewayIndexFunc(tc.obj)
			case "TLSRoute":
				keys = (&genericRouteReconciler[*TLSRoute, gatewayv1.TLSRoute, *gatewayv1.TLSRoute]{}).routeParentGatewayIndexFunc(tc.obj)
			default:
				keys = (&genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{}).routeParentGatewayIndexFunc(tc.obj)
			}
			assert.Equal(t, tc.want, keys)
		})
	}
}

func TestRouteDNSNamespaceSelectorChanges(t *testing.T) {
	ctx := context.Background()
	gwNamespace := gatewayv1.Namespace("infra")
	ref := gatewayv1.ParentReference{Name: "gw", Namespace: &gwNamespace}
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "route"},
		Spec:   gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{"app.example.com"}},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{ParentRef: ref, Conditions: []metav1.Condition{{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue}}}}}}}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "apps", Labels: map[string]string{"team": "allowed"}}}
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Namespace: "infra"}, Spec: gatewayv1.GatewaySpec{GatewayClassName: "istio"}, Status: gatewayv1.GatewayStatus{Addresses: []gatewayv1.GatewayStatusAddress{{Value: "192.0.2.1"}}, Conditions: []metav1.Condition{{Type: "Programmed", Status: metav1.ConditionTrue}}}}
	route.Status.Parents[0].ControllerName = "example.com/controller"
	c := getFakeClient(ns, gw)
	d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	d.EXPECT().ValidateEndpointsByZone("apps", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
		if len(eps) == 0 {
			return nil, nil, nil
		}
		return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "app")}, nil, nil
	}).AnyTimes()
	r := &GatewayReconciler{Client: c, DNS: d, ipCache: NewGatewayIPCache()}
	from := gatewayv1.NamespacesFromSelector
	row := extdnssrc.AdmissionHostCacheRow{Acceptance: extdnssrc.AcceptanceAccepted, Protocol: gatewayv1.HTTPProtocolType, Filter: "app.example.com", AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &from, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "allowed"}}}}}
	r.ipCache.put(types.NamespacedName{Namespace: "infra", Name: "gw"}, &gatewayDNSCacheEntry{GatewayResource: types.NamespacedName{Namespace: "infra", Name: "gw"}, IPs: extdns.Targets{"192.0.2.1"}, AdmissionRows: []extdnssrc.AdmissionHostCacheRow{row}})
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	batch, _, action, err := sub.buildRouteDNSMergedEndpoints(ctx, newHTTPRoute(route))
	require.Equal(t, routeDNSApply, action)
	require.NoError(t, err)
	require.Len(t, batch.Rows, 1)
	ns.Labels["team"] = "denied"
	require.NoError(t, c.Update(ctx, ns))
	batch, _, action, err = sub.buildRouteDNSMergedEndpoints(ctx, newHTTPRoute(route))
	require.Equal(t, routeDNSApply, action)
	require.NoError(t, err)
	require.Nil(t, batch)
	require.NoError(t, c.Delete(ctx, ns))
	_, _, _, err = sub.buildRouteDNSMergedEndpoints(ctx, newHTTPRoute(route))
	require.Error(t, err, "namespace lookup failure must not be treated as a valid empty DNS batch")
}

func TestRouteDNSAggregationWithNilGatewayCache(t *testing.T) {
	r := &GatewayReconciler{Client: getFakeClient()}
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, nil)
	ref := gatewayv1.ParentReference{Name: "gw"}
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route"},
		Spec:   gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{ParentRef: ref, Conditions: []metav1.Condition{{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue}}}}}}}
	batch, condition, action, err := sub.buildRouteDNSMergedEndpoints(context.Background(), newHTTPRoute(route))
	require.Equal(t, routeDNSApply, action)
	require.NoError(t, err)
	require.Nil(t, batch)
	require.Equal(t, reasonNoValidParentGateways, condition.Reason)
}

func TestBuildEndpoints(t *testing.T) {
	hostnames := []string{"a.com", "b.com"}
	targets := extdns.Targets{"1.1.1.1"}

	eps := buildEndpoints(hostnames, targets, "parent-gw")

	assert.Len(t, eps, 2)
	assert.Equal(t, "a.com", eps[0].DNSName)
	assert.Equal(t, "parent-gw", eps[0].Labels[dns.EndpointLabelParentGateway])
	assert.Equal(t, "b.com", eps[1].DNSName)
	assert.Equal(t, "parent-gw", eps[1].Labels[dns.EndpointLabelParentGateway])
}

func TestBuildRouteDNSEndpointsForAggregation(t *testing.T) {
	gwGroup := gatewayv1.Group("gateway.networking.k8s.io")
	gwKind := gatewayv1.Kind("Gateway")

	r := &GatewayReconciler{ipCache: NewGatewayIPCache()}

	// Create mock provider
	ctrlMock := gomock.NewController(t)
	mockDNS := mockdns.NewMockDNSRecordProvider(ctrlMock)
	r.DNS = mockDNS

	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })

	refs := []gatewayv1.ParentReference{
		{Group: &gwGroup, Kind: &gwKind, Name: "gw1"},
	}

	r.ipCache.put(types.NamespacedName{Namespace: "default", Name: "gw1"}, &gatewayDNSCacheEntry{
		IPs: extdns.Targets{"1.1.1.1"},
		AdmissionRows: []extdnssrc.AdmissionHostCacheRow{
			{Acceptance: extdnssrc.AcceptanceAccepted, Protocol: gatewayv1.HTTPProtocolType, Filter: "a.com"},
		},
	})

	objMeta := &metav1.ObjectMeta{Namespace: "default", Name: "r1"}
	specHostnames := []gatewayv1.Hostname{"a.com"}

	mockDNS.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, map[string]string{"zone": "domain"}, nil)

	owner := &dns.ResourceRef{Kind: dns.ResourceKindHTTPRoute}
	entry, ok := r.ipCache.get(types.NamespacedName{Namespace: "default", Name: "gw1"})
	require.True(t, ok)
	parents := []resolvedRouteParent{{ref: refs[0], gateway: types.NamespacedName{Namespace: "default", Name: "gw1"}, rows: entry.AdmissionRows, ips: entry.IPs}}
	rows, allowed, admission, err := sub.buildRouteDNSEndpointsForAggregation(context.Background(), "default", owner, parents, objMeta, specHostnames)

	assert.NoError(t, err)
	assert.Len(t, allowed, 1)
	assert.Nil(t, rows)
	assert.True(t, admission.hasDNSEndpoints)
	assert.True(t, admission.hasUsableAcceptedParentGateway)
}

func TestPendingAdmissionAllowsRejectedParentCleanup(t *testing.T) {
	provider := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	provider.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), "HTTPRoute", "ns", "route").Return(true, nil)
	pending := testRouteGateway("ns", "pending")
	pending.Spec.Listeners = []gatewayv1.Listener{{Name: "http", Protocol: gatewayv1.HTTPProtocolType, Port: 80}}
	pending.Status.Listeners = []gatewayv1.ListenerStatus{{Name: "http", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue}}}}
	rejected := testRouteGateway("ns", "rejected")
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route"}}
	route.Spec.ParentRefs = []gatewayv1.ParentReference{{Name: "pending"}, {Name: "rejected"}}
	route.Spec.Hostnames = []gatewayv1.Hostname{"app.example.com"}
	route.Status.Parents = []gatewayv1.RouteParentStatus{{
		ParentRef: route.Spec.ParentRefs[1], ControllerName: "example.com/controller",
		Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionFalse}},
	}, {ParentRef: networkInfoParentRef("ns"), ControllerName: nsxOperatorGatewayDNSController,
		Conditions: []metav1.Condition{{Type: conditionTypeDNSRecordReady, Status: metav1.ConditionTrue, Reason: "Ready"}}}}
	ni := &v1alpha1.NetworkInfo{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "ns"}}
	c := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route, pending, rejected, ni).WithStatusSubresource(route).Build()
	r := &GatewayReconciler{Client: c, DNS: provider, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	r.upsertGatewayIPCache(pending, nil)
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
	result, err := sub.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)})
	require.NoError(t, err)
	assert.Equal(t, common.ResultRequeueAfter10sec, result)
	updated := &gatewayv1.HTTPRoute{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(route), updated))
	for _, parent := range updated.Status.Parents {
		if parent.ControllerName == nsxOperatorGatewayDNSController {
			assert.Nil(t, meta.FindStatusCondition(parent.Conditions, conditionTypeDNSRecordReady))
		}
	}
}

func TestPendingListenerDoesNotBlockAcceptedAndRejectedListeners(t *testing.T) {
	provider := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	provider.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
			require.Len(t, eps, 1)
			assert.Equal(t, "a.example.com", eps[0].DNSName)
			return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "a")}, nil, nil
		})
	r := &GatewayReconciler{DNS: provider, ipCache: NewGatewayIPCache()}
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
	rows := []extdnssrc.AdmissionHostCacheRow{
		{Protocol: gatewayv1.HTTPProtocolType, Filter: "a.example.com", Acceptance: extdnssrc.AcceptanceAccepted},
		{Protocol: gatewayv1.HTTPProtocolType, Filter: "b.example.com", Acceptance: extdnssrc.AcceptancePending},
		{Protocol: gatewayv1.HTTPProtocolType, Filter: "c.example.com", Acceptance: extdnssrc.AcceptanceRejected},
	}
	parent := resolvedRouteParent{ref: gatewayv1.ParentReference{Name: "gw"}, gateway: types.NamespacedName{Namespace: "ns", Name: "gw"}, ips: extdns.Targets{"192.0.2.1"}, rows: rows}
	result, _, admission, err := sub.buildRouteDNSEndpointsForAggregation(context.Background(), "ns", &dns.ResourceRef{Kind: dns.ResourceKindHTTPRoute}, []resolvedRouteParent{parent}, &metav1.ObjectMeta{Namespace: "ns"}, nil)
	require.NoError(t, err)
	require.Len(t, result, 1)
	assert.Equal(t, routeDNSApplyAndRetry, admission.action)
}

func TestPendingListenerDoesNotBlockRejectedListenerCleanup(t *testing.T) {
	provider := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	r := &GatewayReconciler{DNS: provider, ipCache: NewGatewayIPCache()}
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
	parent := resolvedRouteParent{ref: gatewayv1.ParentReference{Name: "gw"}, gateway: types.NamespacedName{Namespace: "ns", Name: "gw"}, ips: extdns.Targets{"192.0.2.1"}, rows: []extdnssrc.AdmissionHostCacheRow{
		{Protocol: gatewayv1.HTTPProtocolType, Filter: "app.example.com", Acceptance: extdnssrc.AcceptancePending},
		{Protocol: gatewayv1.HTTPProtocolType, Filter: "app.example.com", Acceptance: extdnssrc.AcceptanceRejected},
	}}
	rows, _, admission, err := sub.buildRouteDNSEndpointsForAggregation(context.Background(), "ns", &dns.ResourceRef{Kind: dns.ResourceKindHTTPRoute}, []resolvedRouteParent{parent}, &metav1.ObjectMeta{Namespace: "ns"}, []gatewayv1.Hostname{"app.example.com"})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Equal(t, routeDNSApplyAndRetry, admission.action)
}

func TestPendingGatewayIsExcludedUntilProgrammed(t *testing.T) {
	provider := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	calls := 0
	provider.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
		require.Len(t, eps, 1)
		if calls == 0 {
			assert.Equal(t, extdns.Targets{"192.0.2.1"}, eps[0].Targets)
		} else {
			assert.Equal(t, extdns.Targets{"192.0.2.1", "192.0.2.2"}, eps[0].Targets)
		}
		calls++
		return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "app")}, nil, nil
	}).Times(2)
	r := &GatewayReconciler{DNS: provider, ipCache: NewGatewayIPCache()}
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
	row := extdnssrc.AdmissionHostCacheRow{Protocol: gatewayv1.HTTPProtocolType, Filter: "app.example.com", Acceptance: extdnssrc.AcceptanceAccepted}
	parents := []resolvedRouteParent{
		{ref: gatewayv1.ParentReference{Name: "a"}, gateway: types.NamespacedName{Namespace: "ns", Name: "a"}, ips: extdns.Targets{"192.0.2.1"}, rows: []extdnssrc.AdmissionHostCacheRow{row}},
		{ref: gatewayv1.ParentReference{Name: "b"}, gateway: types.NamespacedName{Namespace: "ns", Name: "b"}, ips: extdns.Targets{"192.0.2.2"}, rows: []extdnssrc.AdmissionHostCacheRow{row}, pending: true},
	}
	owner := &dns.ResourceRef{Kind: dns.ResourceKindHTTPRoute}
	meta := &metav1.ObjectMeta{Namespace: "ns"}
	_, _, admission, err := sub.buildRouteDNSEndpointsForAggregation(context.Background(), "ns", owner, parents, meta, []gatewayv1.Hostname{"app.example.com"})
	require.NoError(t, err)
	assert.Equal(t, routeDNSApplyAndRetry, admission.action)
	parents[1].pending = false
	_, _, admission, err = sub.buildRouteDNSEndpointsForAggregation(context.Background(), "ns", owner, parents, meta, []gatewayv1.Hostname{"app.example.com"})
	require.NoError(t, err)
	assert.Equal(t, routeDNSApply, admission.action)
}

type clientWithoutListenerSet struct{ client.Client }

func (c clientWithoutListenerSet) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*gatewayv1.ListenerSet); ok {
		return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: gatewayv1.GroupName, Kind: "ListenerSet"}}
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestRouteDNSContinuesWhenListenerSetCRDMissing(t *testing.T) {
	gw := testRouteGateway("ns", "gw")
	ref := gatewayv1.ParentReference{Name: "gw"}
	kind := gatewayv1.Kind("ListenerSet")
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 1}, Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref, {Name: "ls", Kind: &kind}}}, Hostnames: []gatewayv1.Hostname{"app.example.com"}}, Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{ParentRef: ref, ControllerName: "example.com/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}}}}
	provider := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	provider.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
		require.Len(t, eps, 1)
		return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "app")}, nil, nil
	})
	r := &GatewayReconciler{Client: clientWithoutListenerSet{getFakeClient(gw)}, DNS: provider, ipCache: NewGatewayIPCache()}
	key := types.NamespacedName{Namespace: "ns", Name: "gw"}
	r.ipCache.put(key, &gatewayDNSCacheEntry{GatewayResource: key, IPs: extdns.Targets{"192.0.2.1"}, AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Protocol: gatewayv1.HTTPProtocolType, Filter: "app.example.com", Acceptance: extdnssrc.AcceptanceAccepted}}})
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
	batch, _, action, err := sub.buildRouteDNSMergedEndpoints(context.Background(), newHTTPRoute(route))
	require.Equal(t, routeDNSApply, action)
	require.NoError(t, err)
	require.Len(t, batch.Rows, 1)
}

func TestMergeTargetsUnion(t *testing.T) {
	a := extdns.Targets{"1.1.1.1", "2.2.2.2"}
	b := extdns.Targets{"2.2.2.2", "3.3.3.3"}

	res := mergeTargetsUnion(a, b)
	assert.Len(t, res, 3)
	assert.Contains(t, res, "1.1.1.1")
	assert.Contains(t, res, "2.2.2.2")
	assert.Contains(t, res, "3.3.3.3")
}

func TestNamespaceNetworkInfoExists(t *testing.T) {
	ctx := context.Background()
	ctrlMock := gomock.NewController(t)

	c := mockclient.NewMockClient(ctrlMock)

	// Success
	c.EXPECT().Get(ctx, types.NamespacedName{Namespace: "default", Name: "default"}, gomock.Any()).Return(nil)
	assert.True(t, namespaceNetworkInfoExists(ctx, c, "default"))

	// Not Found
	c.EXPECT().Get(ctx, types.NamespacedName{Namespace: "default", Name: "default"}, gomock.Any()).Return(apierrors.NewNotFound(schema.GroupResource{}, "default"))
	assert.False(t, namespaceNetworkInfoExists(ctx, c, "default"))

	// Other error
	c.EXPECT().Get(ctx, types.NamespacedName{Namespace: "default", Name: "default"}, gomock.Any()).Return(errors.New("other err"))
	assert.False(t, namespaceNetworkInfoExists(ctx, c, "default"))
}

func TestNetworkInfoParentRef(t *testing.T) {
	ref := networkInfoParentRef("default")
	assert.Equal(t, "crd.nsx.vmware.com", string(*ref.Group))
	assert.Equal(t, "NetworkInfo", string(*ref.Kind))
	assert.Equal(t, "default", string(ref.Name))
	assert.Equal(t, "default", string(*ref.Namespace))
}

func TestGenericRouteReconciler_newRouteReconciler(t *testing.T) {
	env := setupTestEnv(t)
	r := env.reconciler
	r.StatusUpdater = setupMockStatusUpdater(env.ctrl)
	r.DNS = &dns.DNSRecordService{Service: servicecommon.Service{NSXConfig: &config.NSXOperatorConfig{}}}

	gr := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	assert.NotNil(t, gr)
	assert.Equal(t, "HTTPRoute", gr.kind)
	assert.NotNil(t, gr.statusUpdater)
	assert.NotEqual(t, r.StatusUpdater, gr.statusUpdater)

	// test without DNSRecordService (uses default status updater)
	r2 := &GatewayReconciler{Client: env.client, DNS: mockdns.NewMockDNSRecordProvider(env.ctrl), StatusUpdater: setupMockStatusUpdater(env.ctrl)}
	gr2 := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r2, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	assert.Equal(t, r2.StatusUpdater, gr2.statusUpdater)
}

func TestGatewayReconciler_NewGatewayReconciler(t *testing.T) {
	c := mockclient.NewMockClient(gomock.NewController(t))
	r := NewGatewayReconciler(setupMockManager(gomock.NewController(t), c), &dns.DNSRecordService{Service: servicecommon.Service{NSXConfig: &config.NSXOperatorConfig{}}})
	assert.NotNil(t, r)
	assert.NotNil(t, r.StatusUpdater)
}

func TestGatewayReconciler_registerGatewayDNSFieldIndexes(t *testing.T) {
	env := setupTestEnv(t)
	r := env.reconciler
	c := env.client
	r.apiResources.listenerSetEnabled = true

	idx := mockclient.NewMockFieldIndexer(env.ctrl)
	mgr := setupMockManager(env.ctrl, c)
	mgr.EXPECT().GetFieldIndexer().Return(idx).AnyTimes()

	idx.EXPECT().IndexField(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
	err := r.registerGatewayDNSFieldIndexes(mgr)
	assert.NoError(t, err)

	idx.EXPECT().IndexField(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(errors.New("idx err")).Times(1)
	err = r.registerGatewayDNSFieldIndexes(mgr)
	assert.Error(t, err)

	r.apiResources.listenerSetEnabled = false
	err = r.registerGatewayDNSFieldIndexes(mgr)
	assert.NoError(t, err)
}

func TestGatewayReconciler_RestoreReconcile(t *testing.T) {
	r := &GatewayReconciler{}
	err := r.RestoreReconcile()
	assert.NoError(t, err)
}

func TestGatewayReconciler_registerRouteDNSControllers(t *testing.T) {
	env := setupTestEnv(t)
	r := env.reconciler
	c := env.client
	r.apiResources.listenerSetEnabled = false

	idx := mockclient.NewMockFieldIndexer(env.ctrl)
	mgr := setupMockManager(env.ctrl, c)
	mgr.EXPECT().GetFieldIndexer().Return(idx).AnyTimes()
	idx.EXPECT().IndexField(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	b := builder.ControllerManagedBy(mgr).For(&gatewayv1.Gateway{})
	_ = b
	err := r.registerRouteWatchers(mgr)
	assert.NoError(t, err)
}

func TestGatewayReconciler_enqueueAllRoutesForDNSResyncOnStartup(t *testing.T) {
	ctx := context.Background()
	ctrlMock := gomock.NewController(t)
	c := mockclient.NewMockClient(ctrlMock)
	r := &GatewayReconciler{Client: c, apiResources: gatewayAPIResources{}, ipCache: NewGatewayIPCache()}
	r.ipCache.put(types.NamespacedName{Namespace: "default", Name: "gw1"}, &gatewayDNSCacheEntry{})

	require.NoError(t, r.enqueueAllRoutesForDNSResyncOnStartup(ctx))
	assert.Equal(t, 1, r.ensureRouteDNSResyncQueue().Len())
}

func TestGenericRouteReconciler_updateRouteConditions(t *testing.T) {
	ctx := context.Background()
	ctrlMock := gomock.NewController(t)

	c := mockclient.NewMockClient(ctrlMock)
	r := &GatewayReconciler{Client: c}
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })

	// mock namespaceNetworkInfoExists returning true
	c.EXPECT().Get(ctx, types.NamespacedName{Namespace: "default", Name: "default"}, gomock.Any()).Return(nil).Times(1)

	// mock Get route
	c.EXPECT().Get(ctx, types.NamespacedName{Namespace: "default", Name: "r1"}, gomock.Any()).DoAndReturn(func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		route := obj.(*gatewayv1.HTTPRoute)
		cond := buildDNSRecordReadyCondition(nil)
		cond.ObservedGeneration = 0
		route.Status.Parents = []gatewayv1.RouteParentStatus{
			{
				ControllerName: nsxOperatorGatewayDNSController,
				ParentRef:      networkInfoParentRef("default"),
				Conditions:     []metav1.Condition{cond},
			},
		}
		return nil
	}).Times(1)

	err := sub.updateRouteConditions(ctx, types.NamespacedName{Namespace: "default", Name: "r1"}, 0, nil, nil, true)
	assert.NoError(t, err)
}

func TestGenericRouteReconciler_rejectedHostnameRemovesDNSReadyWithoutNetworkInfo(t *testing.T) {
	ctx := context.Background()
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r1"}}
	route.Status.Parents = []gatewayv1.RouteParentStatus{{
		ControllerName: nsxOperatorGatewayDNSController,
		ParentRef:      networkInfoParentRef("default"),
		Conditions:     []metav1.Condition{buildDNSRecordReadyCondition(nil)},
	}}
	c := fake.NewClientBuilder().
		WithScheme(getTestScheme()).
		WithObjects(route).
		WithStatusSubresource(&gatewayv1.HTTPRoute{}).
		Build()
	r := &GatewayReconciler{Client: c}
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	hostnameCondition := &metav1.Condition{
		Type:   conditionTypeHostnameAccepted,
		Status: metav1.ConditionFalse,
		Reason: reasonFQDNsNotMatchParentListener,
	}

	assert.NoError(t, sub.updateRouteConditions(ctx, types.NamespacedName{Namespace: "default", Name: "r1"}, 0, nil, hostnameCondition, true))

	updated := &gatewayv1.HTTPRoute{}
	assert.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "r1"}, updated))
	if assert.Len(t, updated.Status.Parents, 1) {
		conditions := updated.Status.Parents[0].Conditions
		assert.Nil(t, meta.FindStatusCondition(conditions, conditionTypeDNSRecordReady))
		assert.NotNil(t, meta.FindStatusCondition(conditions, conditionTypeHostnameAccepted))
	}
}

func TestRouteDNSEndpointsForCandidates(t *testing.T) {
	gw1 := routeDNSCandidate{nn: types.NamespacedName{Namespace: "default", Name: "gw1"}, ips: extdns.Targets{"1.1.1.1"}, accepted: []string{"*.com"}}
	gw2 := routeDNSCandidate{nn: types.NamespacedName{Namespace: "default", Name: "gw2"}, ips: extdns.Targets{"2.2.2.2"}, accepted: []string{"*.com"}}
	cases := []struct {
		name, hostname, label string
		candidates            []routeDNSCandidate
		matched               bool
		targets               extdns.Targets
	}{
		{name: "wildcard DNS is unsupported", hostname: "*.com", candidates: []routeDNSCandidate{gw1}, matched: true},
		{name: "single gateway", hostname: "a.com", candidates: []routeDNSCandidate{gw1}, matched: true, targets: extdns.Targets{"1.1.1.1"}, label: "default/gw1"},
		{name: "merge gateways", hostname: "a.com", candidates: []routeDNSCandidate{gw1, gw2}, matched: true, targets: extdns.Targets{"1.1.1.1", "2.2.2.2"}, label: "default/gw1,default/gw2"},
		{name: "prefer exact listener", hostname: "a.com", candidates: []routeDNSCandidate{{nn: gw1.nn, ips: gw1.ips, accepted: []string{"a.com"}}, gw2}, matched: true, targets: extdns.Targets{"1.1.1.1"}, label: "default/gw1"},
		{name: "hostname does not match", hostname: "b.org", candidates: []routeDNSCandidate{gw1}},
		{name: "gateway has no address", hostname: "a.com", candidates: []routeDNSCandidate{{accepted: []string{"*.com"}}}, matched: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eps, matched := routeDNSEndpointsForCandidates(tc.hostname, tc.candidates)
			assert.Equal(t, tc.matched, matched)
			if tc.targets == nil {
				assert.Empty(t, eps)
				return
			}
			require.Len(t, eps, 1)
			assert.Equal(t, tc.hostname, eps[0].DNSName)
			assert.Equal(t, tc.targets, eps[0].Targets)
			assert.Equal(t, tc.label, eps[0].Labels[dns.EndpointLabelParentGateway])
		})
	}
}

func TestGenericRouteReconciler_fetchExistingOwnerNNSet(t *testing.T) {
	ctx := context.Background()
	ctrlMock := gomock.NewController(t)

	c := mockclient.NewMockClient(ctrlMock)
	sub := genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{
		client:  c,
		newList: func() client.ObjectList { return &gatewayv1.HTTPRouteList{} },
	}

	c.EXPECT().List(ctx, gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
		routeList := list.(*gatewayv1.HTTPRouteList)
		routeList.Items = []gatewayv1.HTTPRoute{
			{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r1"}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r2"}},
		}
		return nil
	})

	nnSet, err := sub.fetchExistingOwnerNNSet(ctx, c)
	assert.NoError(t, err)
	assert.Equal(t, 2, nnSet.Len())
	assert.True(t, nnSet.Has(types.NamespacedName{Namespace: "default", Name: "r1"}))
	assert.True(t, nnSet.Has(types.NamespacedName{Namespace: "default", Name: "r2"}))
}

func TestGenericRouteReconciler_setRouteIndexField(t *testing.T) {
	ctrlMock := gomock.NewController(t)

	idx := mockclient.NewMockFieldIndexer(ctrlMock)
	mgr := setupMockManager(ctrlMock, nil)
	mgr.EXPECT().GetFieldIndexer().Return(idx).AnyTimes()

	sub := genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{
		objCreator: newHTTPRoute,
		kind:       dns.ResourceKindHTTPRoute,
	}

	idx.EXPECT().IndexField(gomock.Any(), gomock.Any(), routeParentGatewayIndex, gomock.Any()).Return(nil)
	err := sub.setRouteIndexField(mgr, false)
	assert.NoError(t, err)

	idx.EXPECT().IndexField(gomock.Any(), gomock.Any(), routeParentGatewayIndex, gomock.Any()).Return(nil)
	idx.EXPECT().IndexField(gomock.Any(), gomock.Any(), routeParentListenerSetIndex, gomock.Any()).Return(nil)
	err = sub.setRouteIndexField(mgr, true)
	assert.NoError(t, err)
}

func TestGenericRouteReconciler_resyncRouteDNS(t *testing.T) {
	ctx := context.Background()
	ctrlMock := gomock.NewController(t)

	c := mockclient.NewMockClient(ctrlMock)
	resyncCh := make(chan event.TypedGenericEvent[*gatewayv1.HTTPRoute], 10)

	sub := genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{
		client:     c,
		newList:    func() client.ObjectList { return &gatewayv1.HTTPRouteList{} },
		resyncCh:   resyncCh,
		objCreator: newHTTPRoute,
	}

	gwNN := types.NamespacedName{Namespace: "default", Name: "gw1"}
	lsList := []gatewayv1.ListenerSet{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "ls1"}},
	}

	c.EXPECT().List(ctx, gomock.Any(), client.MatchingFields{routeParentGatewayIndex: gwNN.String()}).DoAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
		routeList := list.(*gatewayv1.HTTPRouteList)
		routeList.Items = []gatewayv1.HTTPRoute{
			{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r1"}},
		}
		return nil
	})

	c.EXPECT().List(ctx, gomock.Any(), client.MatchingFields{routeParentListenerSetIndex: "default/ls1"}).DoAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
		routeList := list.(*gatewayv1.HTTPRouteList)
		routeList.Items = []gatewayv1.HTTPRoute{
			{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r1"}}, // Duplicate to test unique
			{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r2"}},
		}
		return nil
	})

	sub.resyncRouteDNS(ctx, gwNN, lsList)

	close(resyncCh)
	count := 0
	for range resyncCh {
		count++
	}
	assert.Equal(t, 2, count)
}

func TestGenericRouteReconciler_registerWatcher(t *testing.T) {
	ctrlMock := gomock.NewController(t)

	mgr := setupMockManager(ctrlMock, nil)
	sub := genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{
		objCreator: newHTTPRoute,
		newList:    func() client.ObjectList { return &gatewayv1.HTTPRouteList{} },
	}

	opts := controller.Options{}
	err := sub.registerWatcher(mgr, opts, true)
	assert.NoError(t, err)
}

type fakeSubResourceWriter struct {
	client.SubResourceWriter
}

func (f *fakeSubResourceWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	return nil
}

func TestGenericRouteReconciler_Reconcile(t *testing.T) {
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "r1"}}
	gwGroup := gatewayv1.Group("gateway.networking.k8s.io")
	gwKind := gatewayv1.Kind("Gateway")

	tests := []struct {
		name      string
		setupMock func(*mockclient.MockClient, *mockdns.MockDNSRecordProvider, *mockgateway.MockStatusUpdater, *gatewayIPCache, *genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute])
		wantRes   ctrl.Result
		wantErr   bool
	}{
		{
			name: "success without networkinfo",
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, s *mockgateway.MockStatusUpdater, ipCache *gatewayIPCache, sub *genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]) {
				c.EXPECT().Get(gomock.Any(), req.NamespacedName, gomock.Any()).Return(nil).AnyTimes()
				c.EXPECT().Status().Return(&fakeSubResourceWriter{}).AnyTimes()
				d.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return([]dns.EndpointRow{{Endpoint: &extdns.Endpoint{DNSName: "a.com"}}}, map[string]string{"a.com": ""}, nil).Times(1)
				d.EXPECT().CreateOrUpdateRecords(gomock.Any(), gomock.Any()).Return(true, nil).Times(1)
				c.EXPECT().Get(gomock.Any(), types.NamespacedName{Namespace: "default", Name: "default"}, gomock.Any()).Return(apierrors.NewNotFound(schema.GroupResource{}, "default")).AnyTimes()
				s.EXPECT().UpdateSuccess(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
			},
			wantRes: ctrl.Result{},
		},
		{
			name: "get error",
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, s *mockgateway.MockStatusUpdater, ipCache *gatewayIPCache, sub *genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]) {
				c.EXPECT().Get(gomock.Any(), req.NamespacedName, gomock.Any()).Return(errors.New("get error")).Times(1)
			},
			wantRes: common.ResultRequeueAfter10sec,
		},
		{
			name: "cache not warmed",
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, s *mockgateway.MockStatusUpdater, ipCache *gatewayIPCache, sub *genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]) {
				sub.ipCacheWarmedOnStartup.Store(false)
				c.EXPECT().Get(gomock.Any(), req.NamespacedName, gomock.Any()).Return(nil).Times(1)
			},
			wantRes: ctrl.Result{RequeueAfter: ipCacheStartupWarmRequeueAfter},
		},
		{
			name: "empty batch",
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, s *mockgateway.MockStatusUpdater, ipCache *gatewayIPCache, sub *genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]) {
				sub.objCreator = func(v *gatewayv1.HTTPRoute) *HTTPRoute {
					if v == nil {
						return &HTTPRoute{
							HTTPRoute: gatewayv1.HTTPRoute{
								ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r1"},
							},
						}
					}
					return &HTTPRoute{HTTPRoute: *v}
				}
				c.EXPECT().Get(gomock.Any(), req.NamespacedName, gomock.Any()).Return(nil).AnyTimes()
				c.EXPECT().Get(gomock.Any(), types.NamespacedName{Namespace: "default", Name: "default"}, gomock.Any()).Return(apierrors.NewNotFound(schema.GroupResource{}, "default")).Times(1)
				c.EXPECT().Status().Return(&fakeSubResourceWriter{}).AnyTimes()
				d.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), "HTTPRoute", "default", "r1").Return(true, nil).Times(1)
			},
			wantRes: ctrl.Result{},
		},

		{
			name: "not found with no remaining records",
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, s *mockgateway.MockStatusUpdater, ipCache *gatewayIPCache, sub *genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]) {
				c.EXPECT().Get(gomock.Any(), req.NamespacedName, gomock.Any()).Return(apierrors.NewNotFound(schema.GroupResource{}, "r1")).Times(1)
				d.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), "HTTPRoute", "default", "r1").Return(false, nil).Times(1)
			},
			wantRes: ctrl.Result{},
		},
		{
			name: "not found delete error",
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, s *mockgateway.MockStatusUpdater, ipCache *gatewayIPCache, sub *genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]) {
				c.EXPECT().Get(gomock.Any(), req.NamespacedName, gomock.Any()).Return(apierrors.NewNotFound(schema.GroupResource{}, "")).Times(1)
				d.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), "HTTPRoute", "default", "r1").Return(false, errors.New("delete error")).Times(1)
			},
			wantRes: common.ResultRequeueAfter10sec,
		},
		{
			name: "build record error",
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, s *mockgateway.MockStatusUpdater, ipCache *gatewayIPCache, sub *genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]) {
				c.EXPECT().Get(gomock.Any(), req.NamespacedName, gomock.Any()).Return(nil).Times(2)
				// mock namespaceNetworkInfoExists
				c.EXPECT().Get(gomock.Any(), types.NamespacedName{Namespace: req.Namespace, Name: req.Namespace}, gomock.Any()).Return(nil).Times(1)
				c.EXPECT().Status().Return(&fakeSubResourceWriter{}).AnyTimes()
				d.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, errors.New("build record error")).Times(1)
				s.EXPECT().UpdateFail(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(1)
			},
			wantRes: common.ResultRequeueAfter10sec,
		},
		{
			name: "dns zone validation error no rows delete error",
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, s *mockgateway.MockStatusUpdater, ipCache *gatewayIPCache, sub *genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]) {
				c.EXPECT().Get(gomock.Any(), req.NamespacedName, gomock.Any()).Return(nil).AnyTimes()
				c.EXPECT().Get(gomock.Any(), types.NamespacedName{Namespace: "default", Name: "default"}, gomock.Any()).Return(apierrors.NewNotFound(schema.GroupResource{}, "default")).Times(1)
				d.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, &dns.DNSZoneValidationError{}).Times(1)
				s.EXPECT().UpdateFail(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(1)
				d.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), "HTTPRoute", "default", "r1").Return(false, errors.New("delete error")).Times(1)
				sw := &fakeSubResourceWriter{}
				c.EXPECT().Status().Return(sw).AnyTimes()
			},
			wantRes: common.ResultRequeueAfter10sec,
		},
		{
			name: "dns zone validation error preserves valid rows",
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, s *mockgateway.MockStatusUpdater, ipCache *gatewayIPCache, sub *genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]) {
				ipCache.put(types.NamespacedName{Namespace: "default", Name: "gw1"}, &gatewayDNSCacheEntry{
					IPs:           extdns.Targets{"1.1.1.1"},
					AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Acceptance: extdnssrc.AcceptanceAccepted, Protocol: gatewayv1.HTTPProtocolType, Filter: "a.com"}},
				})
				c.EXPECT().Get(gomock.Any(), req.NamespacedName, gomock.Any()).Return(nil).AnyTimes()
				c.EXPECT().Get(gomock.Any(), types.NamespacedName{Namespace: "default", Name: "default"}, gomock.Any()).Return(apierrors.NewNotFound(schema.GroupResource{}, "default")).Times(1)
				c.EXPECT().Status().Return(&fakeSubResourceWriter{}).AnyTimes()
				d.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					[]dns.EndpointRow{{Endpoint: &extdns.Endpoint{DNSName: "a.com"}}},
					map[string]string{"zone": "example.com"},
					&dns.DNSZoneValidationError{Msg: "one hostname is outside the allowed DNS zones"},
				).Times(1)
				s.EXPECT().UpdateFail(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(1)
				d.EXPECT().CreateOrUpdateRecords(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, batch *dns.AggregatedDNSEndpoints) (bool, error) {
					if assert.Len(t, batch.Rows, 1) {
						assert.Equal(t, "a.com", batch.Rows[0].DNSName)
					}
					return true, nil
				}).Times(1)
			},
			wantRes: ctrl.Result{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ctrlMock := gomock.NewController(t)
			c := mockclient.NewMockClient(ctrlMock)
			d := mockdns.NewMockDNSRecordProvider(ctrlMock)
			s := mockgateway.NewMockStatusUpdater(ctrlMock)

			ipCache := NewGatewayIPCache()
			ipCache.put(types.NamespacedName{Namespace: "default", Name: "gw1"}, &gatewayDNSCacheEntry{
				GatewayResource: types.NamespacedName{Namespace: "default", Name: "gw1"},
				IPs:             extdns.Targets{"1.1.1.1"},
				AdmissionRows:   []extdnssrc.AdmissionHostCacheRow{{Acceptance: extdnssrc.AcceptanceAccepted, Protocol: gatewayv1.HTTPProtocolType, Filter: "a.com"}},
			})
			c.EXPECT().Get(gomock.Any(), types.NamespacedName{Namespace: "default", Name: "gw1"}, gomock.AssignableToTypeOf(&gatewayv1.Gateway{})).DoAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				gw := obj.(*gatewayv1.Gateway)
				gw.Spec.GatewayClassName = "istio"
				gw.Status.Addresses = []gatewayv1.GatewayStatusAddress{{Value: "1.1.1.1"}}
				gw.Status.Conditions = []metav1.Condition{{Type: "Programmed", Status: metav1.ConditionTrue}}
				return nil
			}).AnyTimes()
			dummyParent := &GatewayReconciler{Client: c, DNS: d, ipCache: ipCache, StatusUpdater: s}
			dummyParent.ipCacheWarmedOnStartup.Store(true)

			sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](
				dummyParent,
				"HTTPRoute",
				func(v *gatewayv1.HTTPRoute) *HTTPRoute {
					return &HTTPRoute{
						HTTPRoute: gatewayv1.HTTPRoute{
							ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r1"},
							Spec: gatewayv1.HTTPRouteSpec{
								CommonRouteSpec: gatewayv1.CommonRouteSpec{
									ParentRefs: []gatewayv1.ParentReference{{Group: &gwGroup, Kind: &gwKind, Name: "gw1"}},
								},
								Hostnames: []gatewayv1.Hostname{"a.com"},
							},
							Status: gatewayv1.HTTPRouteStatus{
								RouteStatus: gatewayv1.RouteStatus{
									Parents: []gatewayv1.RouteParentStatus{
										{
											ControllerName: "example.com/controller",
											ParentRef:      gatewayv1.ParentReference{Group: &gwGroup, Kind: &gwKind, Name: "gw1"},
											Conditions:     []metav1.Condition{{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue}},
										},
									},
								},
							},
						},
					}
				},
				func() client.ObjectList { return &gatewayv1.HTTPRouteList{} },
			)

			if tc.setupMock != nil {
				tc.setupMock(c, d, s, ipCache, sub)
			}

			res, err := sub.Reconcile(ctx, req)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.wantRes, res)
			}
		})
	}
}

func TestGenericRouteReconciler_PartialValidationRetriesDNSFailure(t *testing.T) {
	ctx := context.Background()
	ref := gatewayv1.ParentReference{Name: "gw"}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route"},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}},
			Hostnames:       []gatewayv1.Hostname{"old.revoked.test", "taken.example.com"},
		},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
			ParentRef:  ref,
			Conditions: []metav1.Condition{{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue}},
		}}}},
	}
	gw := testRouteGateway("ns", "gw")
	route.Status.Parents[0].ControllerName = "example.com/controller"
	c := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route, gw).
		WithStatusSubresource(&gatewayv1.HTTPRoute{}).Build()
	ctrlMock := gomock.NewController(t)
	d := mockdns.NewMockDNSRecordProvider(ctrlMock)
	s := mockgateway.NewMockStatusUpdater(ctrlMock)
	allowed := map[string]string{"allowed-zone": "example.com"}
	for i := 0; i < 2; i++ {
		validate := d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).Return(
			[]dns.EndpointRow{*dns.NewEndpointRow(extdns.NewEndpoint("taken.example.com", "A", "192.0.2.1"), "allowed-zone", "taken")},
			allowed, &dns.DNSZoneValidationError{Msg: "revoked zone"})
		s.EXPECT().UpdateFail(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
		d.EXPECT().CreateOrUpdateRecords(ctx, gomock.Any()).Return(false, errors.New("Gateway conflict")).After(validate)
	}
	r := &GatewayReconciler{Client: c, DNS: d, StatusUpdater: s, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, &gatewayDNSCacheEntry{
		IPs:           extdns.Targets{"192.0.2.1"},
		AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Acceptance: extdnssrc.AcceptanceAccepted, Protocol: gatewayv1.HTTPProtocolType, Filter: ""}},
	})
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	for i := 0; i < 2; i++ {
		result, err := sub.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "route"}})
		assert.NoError(t, err)
		assert.Equal(t, common.ResultRequeueAfter10sec, result)
	}
}

func TestGenericRouteReconciler_DNSPolicyConditions(t *testing.T) {
	for _, tc := range []struct {
		name                string
		hostname            string
		additionalHostnames []gatewayv1.Hostname
		annotations         map[string]string
		secondParent        bool
		upsertErr           error
		listener            string
		noAddress           bool
		noZones             bool
		configErr           error
		cleanupErr          error
		skipValidation      bool
		freshRoute          bool
		wantAccepted        bool
		wantReason          string
		wantRows            int
		wantDNSFailed       bool
	}{
		{name: "new wildcard-only route", hostname: "*.example.com", listener: "*.example.com", freshRoute: true, wantReason: reasonWildcardDNSNameUnsupported},
		{name: "wildcard clears stale DNS readiness", hostname: "*.example.com", listener: "*.example.com", wantReason: reasonWildcardDNSNameUnsupported},
		{name: "wildcard cleanup failure retries", hostname: "*.example.com", listener: "*.example.com", cleanupErr: errors.New("cleanup failed"), wantReason: reasonWildcardDNSNameUnsupported},
		{name: "annotation-only wildcard", hostname: "app.example.com", annotations: map[string]string{"external-dns.kubernetes.io/gateway-hostname-source": "annotation-only", "external-dns.kubernetes.io/hostname": "*.example.com"}, listener: "*.example.com", wantReason: reasonWildcardDNSNameUnsupported},
		{name: "annotation-only missing hostname", annotations: map[string]string{"external-dns.kubernetes.io/gateway-hostname-source": "annotation-only"}, listener: "listener.example.com", skipValidation: true, wantReason: reasonFQDNsNotMatchParentListener},
		{name: "normalized annotation-only missing hostname", annotations: map[string]string{"external-dns.kubernetes.io/gateway-hostname-source": " Annotation-Only "}, listener: "listener.example.com", skipValidation: true, wantReason: reasonFQDNsNotMatchParentListener},
		{name: "annotation-only empty hostname ignores spec", hostname: "spec.example.com", annotations: map[string]string{"external-dns.kubernetes.io/gateway-hostname-source": "annotation-only", "external-dns.kubernetes.io/hostname": ""}, listener: "listener.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "blank annotation uses listener", annotations: map[string]string{"external-dns.kubernetes.io/gateway-hostname-source": "annotation-only", "external-dns.kubernetes.io/hostname": "  "}, listener: "listener.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "legacy annotation-only missing hostname", annotations: map[string]string{"external-dns.alpha.kubernetes.io/gateway-hostname-source": "annotation-only"}, listener: "listener.example.com", skipValidation: true, wantReason: reasonFQDNsNotMatchParentListener},
		{name: "legacy annotation-only explicit empty hostname", annotations: map[string]string{"external-dns.alpha.kubernetes.io/gateway-hostname-source": "annotation-only", "external-dns.alpha.kubernetes.io/hostname": ""}, listener: "listener.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "defined-hosts-only empty spec", annotations: map[string]string{"external-dns.kubernetes.io/gateway-hostname-source": "defined-hosts-only", "external-dns.kubernetes.io/hostname": "annotation.example.com"}, listener: "listener.example.com", skipValidation: true, wantReason: reasonFQDNsNotMatchParentListener},
		{name: "default infers listener", listener: "listener.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "invalid source uses default inference", annotations: map[string]string{"external-dns.kubernetes.io/gateway-hostname-source": "invalid"}, listener: "listener.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "supported hostname", hostname: "app.example.com", listener: "*.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "wildcard listener matches nested concrete hostname", hostname: "app.team.example.com", listener: "*.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "matching and nonmatching hostnames", hostname: "app.example.com", additionalHostnames: []gatewayv1.Hostname{"app.other.test"}, listener: "*.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "concrete and wildcard hostnames", hostname: "app.example.com", additionalHostnames: []gatewayv1.Hostname{"*.example.com"}, listener: "*.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "one matching parent has no address", hostname: "app.example.com", additionalHostnames: []gatewayv1.Hostname{"app.other.test"}, secondParent: true, listener: "*.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "valid spec and nonmatching annotation", hostname: "app.example.com", annotations: map[string]string{"external-dns.kubernetes.io/hostname": "app.other.test"}, listener: "*.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "annotation-only concrete ignores spec", hostname: "app.other.test", annotations: map[string]string{"external-dns.kubernetes.io/gateway-hostname-source": "annotation-only", "external-dns.kubernetes.io/hostname": "app.example.com"}, listener: "*.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "mixed hostnames retain DNS operation failure", hostname: "app.example.com", additionalHostnames: []gatewayv1.Hostname{"*.example.com"}, listener: "*.example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1, upsertErr: errors.New("record conflict"), wantDNSFailed: true},
		{name: "wildcard does not hide zone failure for concrete hostname", hostname: "app.other.test", additionalHostnames: []gatewayv1.Hostname{"*.other.test"}, listener: "*.other.test", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantDNSFailed: true},
		{name: "zone not allowed", hostname: "app.other.test", listener: "*.other.test", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantDNSFailed: true},
		{name: "zone apex", hostname: "example.com", listener: "example.com", wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantRows: 1},
		{name: "no allowed zones", hostname: "app.example.com", listener: "*.example.com", noZones: true, wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantDNSFailed: true},
		{name: "configuration lookup failure", hostname: "app.example.com", listener: "*.example.com", configErr: errors.New("configuration unavailable"), wantAccepted: true, wantReason: reasonDNSHostnamesAccepted, wantDNSFailed: true},
		{name: "matched listener without address", hostname: "app.example.com", listener: "*.example.com", noAddress: true, wantReason: reasonNoValidParentGateways},
		{name: "listener wildcard does not match domain itself", hostname: "example.com", listener: "*.example.com", wantReason: reasonFQDNsNotMatchParentListener},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ref := gatewayv1.ParentReference{Name: "gw"}
			route := &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 2},
				Spec: gatewayv1.HTTPRouteSpec{
					CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}},
				},
				Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{
					{ParentRef: ref, Conditions: []metav1.Condition{{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue}}},
					{ControllerName: nsxOperatorGatewayDNSController, ParentRef: networkInfoParentRef("ns"), Conditions: []metav1.Condition{buildDNSRecordReadyCondition(nil)}},
				}}},
			}
			route.Annotations = tc.annotations
			if tc.hostname != "" {
				route.Spec.Hostnames = []gatewayv1.Hostname{gatewayv1.Hostname(tc.hostname)}
			}
			if tc.freshRoute {
				route.Status.Parents = route.Status.Parents[:1]
			}
			route.Spec.Hostnames = append(route.Spec.Hostnames, tc.additionalHostnames...)
			if tc.secondParent {
				second := gatewayv1.ParentReference{Name: "gw-no-address"}
				route.Spec.ParentRefs = append(route.Spec.ParentRefs, second)
				route.Status.Parents = append(route.Status.Parents, gatewayv1.RouteParentStatus{
					ParentRef:  second,
					Conditions: []metav1.Condition{{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue}},
				})
			}
			gw := testRouteGateway("ns", "gw")
			if tc.noAddress {
				gw.Status.Addresses = nil
			}
			objects := []client.Object{route, gw, &v1alpha1.NetworkInfo{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "ns"}}}
			if tc.secondParent {
				secondGW := testRouteGateway("ns", "gw-no-address")
				secondGW.Status.Addresses = nil
				objects = append(objects, secondGW)
			}
			for i := range route.Status.Parents {
				if route.Status.Parents[i].ControllerName != nsxOperatorGatewayDNSController {
					route.Status.Parents[i].ControllerName = "example.com/controller"
					for j := range route.Status.Parents[i].Conditions {
						route.Status.Parents[i].Conditions[j].ObservedGeneration = route.Generation
					}
				}
			}
			c := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(objects...).
				WithStatusSubresource(&gatewayv1.HTTPRoute{}).Build()
			ctrlMock := gomock.NewController(t)
			d := mockdns.NewMockDNSRecordProvider(ctrlMock)
			if !tc.skipValidation && !tc.noAddress {
				// Exercise zone authorization and apex handling with real validation logic.
				const zonePath = "/orgs/default/projects/project-quality/dns-services/default-dns-service/zones/test-zone"
				nc := &v1alpha1.VPCNetworkConfiguration{Spec: v1alpha1.VPCNetworkConfigurationSpec{DNSZones: []string{zonePath}}}
				if tc.noZones {
					nc.Spec.DNSZones = nil
				}
				vpc := &pkgmock.MockVPCServiceProvider{}
				vpc.On("GetVPCNetworkConfigByNamespace", "ns").Return(nc, tc.configErr).Once()
				t.Cleanup(func() { vpc.AssertExpectations(t) })
				validator := &dns.DNSRecordService{VPCService: vpc, DNSZoneMap: dns.NewDNSZoneCacheFromMap(map[string]string{zonePath: "example.com"})}
				d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(validator.ValidateEndpointsByZone)
			}
			s := mockgateway.NewMockStatusUpdater(ctrlMock)
			if tc.wantDNSFailed {
				s.EXPECT().UpdateFail(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any())
			}
			if tc.wantRows > 0 {
				d.EXPECT().CreateOrUpdateRecords(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, batch *dns.AggregatedDNSEndpoints) (bool, error) {
					assert.Len(t, batch.Rows, tc.wantRows)
					return tc.upsertErr == nil, tc.upsertErr
				})
				if tc.upsertErr == nil {
					s.EXPECT().UpdateSuccess(gomock.Any(), gomock.Any(), gomock.Any())
				}
			} else if tc.configErr == nil {
				d.EXPECT().DeleteRecordByOwnerNN(ctx, "HTTPRoute", "ns", "route").Return(tc.cleanupErr == nil, tc.cleanupErr)
			}
			r := &GatewayReconciler{Client: c, DNS: d, StatusUpdater: s, ipCache: NewGatewayIPCache()}
			r.ipCacheWarmedOnStartup.Store(true)
			entry := &gatewayDNSCacheEntry{AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Acceptance: extdnssrc.AcceptanceAccepted, Protocol: gatewayv1.HTTPProtocolType, Filter: tc.listener}}}
			if !tc.noAddress {
				entry.IPs = extdns.Targets{"192.0.2.1"}
			}
			r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, entry)
			if tc.secondParent {
				r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw-no-address"}, &gatewayDNSCacheEntry{
					AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Acceptance: extdnssrc.AcceptanceAccepted, Protocol: gatewayv1.HTTPProtocolType, Filter: "*.other.test"}},
				})
			}
			sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
			key := types.NamespacedName{Namespace: "ns", Name: "route"}
			result, err := sub.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			assert.NoError(t, err)
			if tc.configErr != nil || tc.upsertErr != nil || tc.cleanupErr != nil {
				assert.Equal(t, common.ResultRequeueAfter10sec, result)
			} else {
				assert.Equal(t, common.ResultNormal, result)
			}
			updated := &gatewayv1.HTTPRoute{}
			assert.NoError(t, c.Get(ctx, key, updated))
			found := false
			for _, parent := range updated.Status.Parents {
				if parent.ControllerName != nsxOperatorGatewayDNSController {
					continue
				}
				found = true
				hostname := meta.FindStatusCondition(parent.Conditions, conditionTypeHostnameAccepted)
				if assert.NotNil(t, hostname) {
					want := metav1.ConditionFalse
					if tc.wantAccepted {
						want = metav1.ConditionTrue
					}
					assert.Equal(t, want, hostname.Status)
					assert.Equal(t, tc.wantReason, hostname.Reason)
				}
				ready := meta.FindStatusCondition(parent.Conditions, conditionTypeDNSRecordReady)
				if !tc.wantAccepted {
					assert.Nil(t, ready)
				} else if assert.NotNil(t, ready) {
					if tc.wantDNSFailed {
						assert.Equal(t, metav1.ConditionFalse, ready.Status)
						assert.Equal(t, reasonDNSRecordFailed, ready.Reason)
					} else {
						assert.Equal(t, metav1.ConditionTrue, ready.Status)
						assert.Equal(t, reasonDNSRecordConfigured, ready.Reason)
					}
				}
			}
			assert.True(t, found, "controller parent status must exist")
		})
	}
}

func TestGenericRouteReconciler_StatusUsesProcessedGeneration(t *testing.T) {
	ctx := context.Background()
	ref := gatewayv1.ParentReference{Name: "gw"}
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 1}, Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{"old.example.com"}}, Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{ParentRef: ref, Conditions: []metav1.Condition{{Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue}}}}}}}
	gw := testRouteGateway("ns", "gw")
	route.Status.Parents[0].ControllerName = "example.com/controller"
	route.Status.Parents[0].Conditions[0].ObservedGeneration = route.Generation
	c := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route, gw, &v1alpha1.NetworkInfo{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "ns"}}).WithStatusSubresource(&gatewayv1.HTTPRoute{}).Build()
	d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
		return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "old")}, map[string]string{"zone": "example.com"}, nil
	})
	d.EXPECT().CreateOrUpdateRecords(ctx, gomock.Any()).DoAndReturn(func(_ context.Context, batch *dns.AggregatedDNSEndpoints) (bool, error) {
		assert.Equal(t, "old.example.com", batch.Rows[0].DNSName)
		latest := &gatewayv1.HTTPRoute{}
		assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(route), latest))
		latest.Generation = 2
		latest.Spec.Hostnames = []gatewayv1.Hostname{"new.example.com"}
		assert.NoError(t, c.Update(ctx, latest))
		return true, nil
	})
	s := mockgateway.NewMockStatusUpdater(gomock.NewController(t))
	s.EXPECT().UpdateSuccess(gomock.Any(), gomock.Any(), gomock.Any())
	r := &GatewayReconciler{Client: c, DNS: d, StatusUpdater: s, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, &gatewayDNSCacheEntry{IPs: extdns.Targets{"192.0.2.1"}, AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Acceptance: extdnssrc.AcceptanceAccepted, Protocol: gatewayv1.HTTPProtocolType, Filter: "*.example.com"}}})
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	_, err := sub.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)})
	assert.NoError(t, err)
	updated := &gatewayv1.HTTPRoute{}
	assert.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(route), updated))
	for _, parent := range updated.Status.Parents {
		if parent.ControllerName != nsxOperatorGatewayDNSController {
			continue
		}
		assert.Len(t, parent.Conditions, 2)
		for _, cond := range parent.Conditions {
			assert.Equal(t, int64(1), cond.ObservedGeneration, "must not certify an unprocessed generation")
		}
		return
	}
	t.Fatal("controller parent status is missing")
}

func testRouteGateway(namespace, name string) *gatewayv1.Gateway {
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: gatewayv1.GatewaySpec{GatewayClassName: "istio"}, Status: gatewayv1.GatewayStatus{Addresses: []gatewayv1.GatewayStatusAddress{{Value: "192.0.2.1"}}, Conditions: []metav1.Condition{{Type: "Programmed", Status: metav1.ConditionTrue}}}}
	return gw
}

func TestRouteDNSParentAndListenerAdmission(t *testing.T) {
	for _, tc := range []struct {
		name                                              string
		addMissing, staleParent, noAddress                bool
		rejectedParent, noCache, statusChanged, ipChanged bool
		listenerHost                                      string
		routeHost                                         string
		listenerState                                     extdnssrc.AcceptanceState
		wantRows                                          bool
		wantPending                                       bool
	}{
		{name: "missing parent does not block", addMissing: true, listenerHost: "app.example.com", listenerState: extdnssrc.AcceptanceAccepted, wantRows: true},
		{name: "pending matching parent", staleParent: true, listenerHost: "app.example.com", listenerState: extdnssrc.AcceptanceAccepted, wantPending: true},
		{name: "pending unrelated parent", staleParent: true, listenerHost: "other.example.com", listenerState: extdnssrc.AcceptanceAccepted},
		{name: "pending unrelated listener", listenerHost: "other.example.com", listenerState: extdnssrc.AcceptancePending},
		{name: "pending matching listener", listenerHost: "app.example.com", listenerState: extdnssrc.AcceptancePending, wantPending: true},
		{name: "unsupported wildcard route does not defer", listenerHost: "*.example.com", routeHost: "*.example.com", listenerState: extdnssrc.AcceptancePending},
		{name: "gateway without address", noAddress: true, listenerHost: "app.example.com", listenerState: extdnssrc.AcceptanceAccepted},
		{name: "rejected parent without cache", rejectedParent: true, noCache: true},
		{name: "listener status changed before cache refresh", statusChanged: true, listenerHost: "app.example.com", listenerState: extdnssrc.AcceptanceAccepted, wantPending: true},
		{name: "gateway address changed before cache refresh", ipChanged: true, listenerHost: "app.example.com", listenerState: extdnssrc.AcceptanceAccepted, wantPending: true},
		{name: "unrelated gateway address change does not block", ipChanged: true, listenerHost: "other.example.com", listenerState: extdnssrc.AcceptanceAccepted},
		{name: "unrelated listener status change does not block", statusChanged: true, listenerHost: "other.example.com", listenerState: extdnssrc.AcceptanceAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			gw := testRouteGateway("ns", "gw")
			if tc.noAddress {
				gw.Status.Addresses = nil
			}
			if tc.ipChanged {
				gw.Status.Addresses[0].Value = "192.0.2.2"
			}
			if tc.statusChanged || tc.ipChanged {
				host := gatewayv1.Hostname(tc.listenerHost)
				gw.Spec.Listeners = []gatewayv1.Listener{{Name: "http", Protocol: gatewayv1.HTTPProtocolType, Port: 80, Hostname: &host}}
				status := metav1.ConditionTrue
				if tc.statusChanged {
					status = metav1.ConditionUnknown
				}
				gw.Status.Listeners = []gatewayv1.ListenerStatus{{Name: "http", Conditions: []metav1.Condition{{Type: "Accepted", Status: status}}}}
			}
			ref := gatewayv1.ParentReference{Name: "gw"}
			condition := metav1.Condition{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}
			if tc.rejectedParent {
				condition.Status = metav1.ConditionFalse
			}
			if tc.staleParent {
				condition.Status = metav1.ConditionUnknown
			}
			routeHost := tc.routeHost
			if routeHost == "" {
				routeHost = "app.example.com"
			}
			route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 1}, Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{gatewayv1.Hostname(routeHost)}}, Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{ParentRef: ref, ControllerName: "example.com/controller", Conditions: []metav1.Condition{condition}}}}}}
			if tc.addMissing {
				route.Spec.ParentRefs = append(route.Spec.ParentRefs, gatewayv1.ParentReference{Name: "missing"})
			}
			client := getFakeClient(gw)
			d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
			d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
				if len(eps) == 0 {
					return nil, nil, nil
				}
				return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "record")}, nil, nil
			}).AnyTimes()
			r := &GatewayReconciler{Client: client, APIReader: client, DNS: d, ipCache: NewGatewayIPCache()}
			if !tc.noCache {
				r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, &gatewayDNSCacheEntry{GatewayResource: types.NamespacedName{Namespace: "ns", Name: "gw"}, IPs: extdns.Targets{"192.0.2.1"}, AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Section: "http", Protocol: gatewayv1.HTTPProtocolType, Filter: tc.listenerHost, Acceptance: tc.listenerState}}})
			}
			sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
			batch, _, action, err := sub.buildRouteDNSMergedEndpoints(ctx, newHTTPRoute(route))
			if tc.wantPending {
				require.NoError(t, err)
				require.Equal(t, routeDNSApplyAndRetry, action)
				return
			}
			require.NoError(t, err)
			require.Equal(t, routeDNSApply, action)
			if tc.wantRows {
				require.NotNil(t, batch)
				assert.Len(t, batch.Rows, 1)
			} else {
				assert.Nil(t, batch)
			}
		})
	}
}

func TestRouteDNSDoesNotUseStaleRouteParentAcceptance(t *testing.T) {
	gw := testRouteGateway("ns", "gw")
	gw.Generation = 1
	gw.Status.Conditions[0].ObservedGeneration = 1
	host := gatewayv1.Hostname("*.example.com")
	gw.Spec.Listeners = []gatewayv1.Listener{{Name: "web", Protocol: gatewayv1.HTTPProtocolType, Port: 80, Hostname: &host}}
	gw.Status.Listeners = []gatewayv1.ListenerStatus{{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}
	ref := gatewayv1.ParentReference{Name: "gw"}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 2},
		Spec:       gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{"new.example.com"}},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
			ParentRef: ref, ControllerName: "example.com/controller",
			Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}},
		}}}},
	}
	r := &GatewayReconciler{Client: getFakeClient(gw), DNS: mockdns.NewMockDNSRecordProvider(gomock.NewController(t)), ipCache: NewGatewayIPCache()}
	r.upsertGatewayIPCache(gw, nil)
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)

	batch, _, action, err := sub.buildRouteDNSMergedEndpoints(context.Background(), newHTTPRoute(route))
	require.NoError(t, err)
	assert.Equal(t, routeDNSApplyAndRetry, action)
	assert.Nil(t, batch, "stale Route acceptance must not authorize the new hostname")
}

func TestRouteDNSUsesCurrentGatewayListenerWhenSiblingChanges(t *testing.T) {
	webHost := gatewayv1.Hostname("app.example.com")
	siblingHost := gatewayv1.Hostname("other.example.com")
	current := testRouteGateway("ns", "gw")
	current.Generation = 1
	current.Status.Conditions[0].ObservedGeneration = 1
	current.Spec.Listeners = []gatewayv1.Listener{
		{Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &webHost},
		{Name: "sibling", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: &siblingHost},
	}
	current.Status.Listeners = []gatewayv1.ListenerStatus{
		{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}},
		{Name: "sibling", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionFalse, ObservedGeneration: 1}}},
	}
	stale := current.DeepCopy()
	stale.Status.Listeners[1].Conditions[0].Status = metav1.ConditionTrue
	section := gatewayv1.SectionName("web")
	ref := gatewayv1.ParentReference{Name: "gw", SectionName: &section}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 1},
		Spec:       gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{webHost}},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
			ParentRef: ref, ControllerName: "example.com/controller",
			Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}},
		}}}},
	}
	d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
		require.Len(t, eps, 1)
		assert.Equal(t, extdns.Targets{"192.0.2.1"}, eps[0].Targets)
		return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "app")}, nil, nil
	})
	client := getFakeClient(current)
	r := &GatewayReconciler{Client: client, APIReader: client, DNS: d, ipCache: NewGatewayIPCache()}
	r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, gatewayCacheEntry(stale, nil))
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)

	batch, _, action, err := sub.buildRouteDNSMergedEndpoints(context.Background(), newHTTPRoute(route))
	require.NoError(t, err)
	assert.Equal(t, routeDNSApply, action)
	require.NotNil(t, batch, "a changed sibling listener must not suppress the selected accepted listener")
	assert.Len(t, batch.Rows, 1)
}

func TestRouteDNSUsesAPIReaderWhenGatewayInformerIsStale(t *testing.T) {
	oldHost := gatewayv1.Hostname("old.example.com")
	newHost := gatewayv1.Hostname("new.example.com")
	stale := testRouteGateway("ns", "gw")
	stale.Generation = 1
	stale.Status.Conditions[0].ObservedGeneration = 1
	stale.Spec.Listeners = []gatewayv1.Listener{{Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &oldHost}}
	stale.Status.Listeners = []gatewayv1.ListenerStatus{{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}
	current := stale.DeepCopy()
	current.Generation = 2
	current.Spec.Listeners[0].Hostname = &newHost
	current.Status.Conditions[0].ObservedGeneration = 2
	current.Status.Listeners[0].Conditions[0].ObservedGeneration = 2
	ref := gatewayv1.ParentReference{Name: "gw"}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 1},
		Spec:       gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{oldHost}},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
			ParentRef: ref, ControllerName: "example.com/controller",
			Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}},
		}}}},
	}
	client := getFakeClient(stale)
	d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
		assert.Empty(t, eps, "the authoritative listener no longer admits the old hostname")
		return nil, nil, nil
	})
	r := &GatewayReconciler{Client: client, APIReader: getFakeClient(current), DNS: d, ipCache: NewGatewayIPCache()}
	r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, gatewayCacheEntry(current, nil))
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)

	batch, _, action, err := sub.buildRouteDNSMergedEndpoints(context.Background(), newHTTPRoute(route))
	require.NoError(t, err)
	assert.Equal(t, routeDNSApply, action)
	assert.Nil(t, batch, "the old informer snapshot must not reauthorize the old hostname")
}

func TestRouteDNSDefersWithoutMutatingWhenGatewaySnapshotCannotBeVerified(t *testing.T) {
	host := gatewayv1.Hostname("app.example.com")
	stale := testRouteGateway("ns", "gw")
	stale.Generation = 1
	stale.Status.Conditions[0].ObservedGeneration = 1
	stale.Spec.Listeners = []gatewayv1.Listener{{Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &host}}
	stale.Status.Listeners = []gatewayv1.ListenerStatus{{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}
	current := stale.DeepCopy()
	current.Generation = 2
	current.Status.Conditions[0].ObservedGeneration = 2
	current.Status.Listeners[0].Conditions[0].ObservedGeneration = 2
	ref := gatewayv1.ParentReference{Name: "gw"}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 1},
		Spec:       gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{host}},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
			ParentRef: ref, ControllerName: "example.com/controller",
			Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}},
		}}}},
	}
	ctrlMock := gomock.NewController(t)
	apiReader := mockclient.NewMockClient(ctrlMock)
	apiReader.EXPECT().Get(gomock.Any(), types.NamespacedName{Namespace: "ns", Name: "gw"}, gomock.AssignableToTypeOf(&gatewayv1.Gateway{})).Return(errors.New("API unavailable"))
	d := mockdns.NewMockDNSRecordProvider(ctrlMock)
	r := &GatewayReconciler{Client: getFakeClient(route, stale), APIReader: apiReader, DNS: d, ipCache: NewGatewayIPCache()}
	r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, gatewayCacheEntry(current, nil))
	r.ipCacheWarmedOnStartup.Store(true)
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })

	result, err := sub.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)})
	require.NoError(t, err)
	assert.Equal(t, common.ResultRequeueAfter10sec, result)
}

func TestRouteDNSDoesNotUseStaleListenerSetAcceptanceForNewGateway(t *testing.T) {
	gw := testRouteGateway("infra", "gw-b")
	host := gatewayv1.Hostname("app.example.com")
	all := gatewayv1.NamespacesFromAll
	ls := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "infra", Name: "ls", Generation: 2},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Name: "gw-b"},
			Listeners: []gatewayv1.ListenerEntry{{Name: "web", Protocol: gatewayv1.HTTPProtocolType, Port: 80, Hostname: &host, AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &all}}}},
		},
		Status: gatewayv1.ListenerSetStatus{
			Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			Listeners:  []gatewayv1.ListenerEntryStatus{{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}},
		},
	}
	kind := gatewayv1.Kind("ListenerSet")
	lsNamespace := gatewayv1.Namespace("infra")
	ref := gatewayv1.ParentReference{Name: "ls", Kind: &kind, Namespace: &lsNamespace}
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "route", Generation: 1},
		Spec:       gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{host}},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
			ParentRef: ref, ControllerName: "example.com/controller",
			Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}},
		}}}},
	}
	r := &GatewayReconciler{Client: getFakeClient(gw, ls), DNS: mockdns.NewMockDNSRecordProvider(gomock.NewController(t)), ipCache: NewGatewayIPCache()}
	r.upsertGatewayIPCache(gw, []gatewayv1.ListenerSet{*ls})
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)

	batch, _, action, err := sub.buildRouteDNSMergedEndpoints(context.Background(), newHTTPRoute(route))
	require.NoError(t, err)
	assert.Equal(t, routeDNSApplyAndRetry, action)
	assert.Nil(t, batch, "stale ListenerSet and listener acceptance must not authorize a target on the new Gateway")
}

func TestRouteDNSUsesCurrentListenerSetStatusWhenCacheIsStale(t *testing.T) {
	ctx := context.Background()
	gw := testRouteGateway("ns", "gw")
	host := gatewayv1.Hostname("app.example.com")
	ls := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "ns", Generation: 1},
		Spec:       gatewayv1.ListenerSetSpec{ParentRef: gatewayv1.ParentGatewayReference{Name: "gw"}, Listeners: []gatewayv1.ListenerEntry{{Name: "web", Protocol: gatewayv1.HTTPProtocolType, Port: 80, Hostname: &host}}},
		Status:     gatewayv1.ListenerSetStatus{Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}, Listeners: []gatewayv1.ListenerEntryStatus{{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}},
	}
	kind := gatewayv1.Kind("ListenerSet")
	ref := gatewayv1.ParentReference{Name: "ls", Kind: &kind}
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns", Generation: 1}, Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{host}}, Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{ParentRef: ref, ControllerName: "example.com/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}}}}
	c := getFakeClient(gw, ls)
	d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	r := &GatewayReconciler{Client: c, DNS: d, ipCache: NewGatewayIPCache()}
	stale := ls.DeepCopy()
	stale.Status.Listeners[0].Conditions[0].Status = metav1.ConditionFalse
	r.upsertGatewayIPCache(gw, []gatewayv1.ListenerSet{*stale})
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).Times(2).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
		require.Len(t, eps, 1)
		return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "app")}, nil, nil
	})
	for _, refreshCache := range []bool{false, true} {
		if refreshCache {
			r.upsertGatewayIPCache(gw, []gatewayv1.ListenerSet{*ls})
		}
		batch, _, action, err := sub.buildRouteDNSMergedEndpoints(ctx, newHTTPRoute(route))
		require.Equal(t, routeDNSApply, action)
		require.NoError(t, err)
		require.NotNil(t, batch)
		assert.Len(t, batch.Rows, 1)
	}
}

func TestRouteDNSMissingCacheListenerSetParentOrder(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse=%t", reverse), func(t *testing.T) {
			gw := testRouteGateway("ns", "gw")
			gwHost := gatewayv1.Hostname("gateway.example.com")
			gw.Spec.Listeners = []gatewayv1.Listener{{Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &gwHost}}
			gw.Status.Listeners = []gatewayv1.ListenerStatus{{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue}}}}
			lsHost := gatewayv1.Hostname("listenerset.example.com")
			ls := &gatewayv1.ListenerSet{ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "ns", Generation: 1}, Spec: gatewayv1.ListenerSetSpec{ParentRef: gatewayv1.ParentGatewayReference{Name: "gw"}, Listeners: []gatewayv1.ListenerEntry{{Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &lsHost}}}, Status: gatewayv1.ListenerSetStatus{Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}, Listeners: []gatewayv1.ListenerEntryStatus{{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}}}
			kind := gatewayv1.Kind("ListenerSet")
			refs := []gatewayv1.ParentReference{{Name: "gw"}, {Name: "ls", Kind: &kind}}
			if reverse {
				refs[0], refs[1] = refs[1], refs[0]
			}
			route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns", Generation: 1}, Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: refs}, Hostnames: []gatewayv1.Hostname{"unrelated.example.com"}}}
			for _, ref := range refs {
				route.Status.Parents = append(route.Status.Parents, gatewayv1.RouteParentStatus{ParentRef: ref, ControllerName: "example.com/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}})
			}
			d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
			d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).Return(nil, nil, nil).AnyTimes()
			r := &GatewayReconciler{Client: getFakeClient(gw, ls), DNS: d, ipCache: NewGatewayIPCache()}
			sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
			batch, _, action, err := sub.buildRouteDNSMergedEndpoints(context.Background(), newHTTPRoute(route))
			require.Equal(t, routeDNSApply, action)
			require.NoError(t, err)
			assert.Nil(t, batch)
		})
	}
}

func TestRouteDNSResyncWaitsForQueueCapacity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := mockclient.NewMockClient(gomock.NewController(t))
	ch := make(chan event.TypedGenericEvent[*gatewayv1.HTTPRoute], 1)
	ch <- event.TypedGenericEvent[*gatewayv1.HTTPRoute]{Object: &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "existing"}}}
	gw := types.NamespacedName{Namespace: "ns", Name: "gw"}
	listed := make(chan struct{})
	c.EXPECT().List(ctx, gomock.Any(), client.MatchingFields{routeParentGatewayIndex: gw.String()}).DoAndReturn(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		close(listed)
		list.(*gatewayv1.HTTPRouteList).Items = []gatewayv1.HTTPRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "new"}}}
		return nil
	})
	sub := genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{client: c, newList: func() client.ObjectList { return &gatewayv1.HTTPRouteList{} }, resyncCh: ch, objCreator: newHTTPRoute}
	done := make(chan struct{})
	go func() { defer close(done); sub.resyncRouteDNS(ctx, gw, nil) }()
	<-listed
	select {
	case <-done:
		t.Fatal("resync returned while the queue was full")
	case <-time.After(50 * time.Millisecond):
	}
	assert.Equal(t, "existing", (<-ch).Object.Name)
	select {
	case e := <-ch:
		assert.Equal(t, "new", e.Object.Name)
	case <-time.After(time.Second):
		t.Fatal("resync event was lost when queue was full")
	}
	<-done
}

func TestGatewayRouteResyncRetriesFailedList(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := mockclient.NewMockClient(gomock.NewController(t))
	gw := types.NamespacedName{Namespace: "ns", Name: "gw"}
	ch := make(chan event.TypedGenericEvent[*gatewayv1.HTTPRoute], 1)
	sub := &genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{client: c, kind: "HTTPRoute", newList: func() client.ObjectList { return &gatewayv1.HTTPRouteList{} }, resyncCh: ch, objCreator: newHTTPRoute}
	r := &GatewayReconciler{Client: c, apiResources: gatewayAPIResources{routeReconcilers: []routeReconciler{sub}}}
	listOpts := client.MatchingFields{routeParentGatewayIndex: gw.String()}
	gomock.InOrder(
		c.EXPECT().List(ctx, gomock.Any(), listOpts).Return(errors.New("temporary list failure")),
		c.EXPECT().List(ctx, gomock.Any(), listOpts).DoAndReturn(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
			list.(*gatewayv1.HTTPRouteList).Items = []gatewayv1.HTTPRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route"}}}
			return nil
		}),
	)
	r.enqueueRouteDNSResync(gw)
	workerDone := make(chan error, 1)
	go func() { workerDone <- r.runRouteDNSResyncQueue(ctx) }()
	select {
	case event := <-ch:
		assert.Equal(t, "route", event.Object.Name)
	case <-time.After(time.Second):
		t.Fatal("rate-limited Route fan-out did not retry after a failed list")
	}
	cancel()
	require.NoError(t, <-workerDone)
}

func TestRouteDNSRemovesRecordsWhileParentPendingThenDeletesOnRejection(t *testing.T) {
	ctx := context.Background()
	ref := gatewayv1.ParentReference{Name: "gw"}
	gw := testRouteGateway("ns", "gw")
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 1}, Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{"app.example.com"}}, Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{ParentRef: ref, ControllerName: "example.com/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}}}}
	c := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route, gw).WithStatusSubresource(&gatewayv1.HTTPRoute{}).Build()
	d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
		require.Len(t, eps, 1)
		return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "app")}, nil, nil
	}).Times(1)
	d.EXPECT().CreateOrUpdateRecords(ctx, gomock.Any()).Return(true, nil).Times(1)
	d.EXPECT().DeleteRecordByOwnerNN(ctx, "HTTPRoute", "ns", "route").Return(true, nil).Times(2)
	status := mockgateway.NewMockStatusUpdater(gomock.NewController(t))
	status.EXPECT().UpdateSuccess(gomock.Any(), gomock.Any(), gomock.Any()).Times(1)
	r := &GatewayReconciler{Client: c, DNS: d, StatusUpdater: status, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, &gatewayDNSCacheEntry{GatewayResource: types.NamespacedName{Namespace: "ns", Name: "gw"}, IPs: extdns.Targets{"192.0.2.1"}, AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Acceptance: extdnssrc.AcceptanceAccepted, Protocol: gatewayv1.HTTPProtocolType, Filter: "app.example.com"}}})
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)}
	result, err := sub.Reconcile(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, common.ResultNormal, result)
	for _, state := range []metav1.ConditionStatus{metav1.ConditionUnknown, metav1.ConditionFalse} {
		current := &gatewayv1.HTTPRoute{}
		require.NoError(t, c.Get(ctx, request.NamespacedName, current))
		for i := range current.Status.Parents {
			if current.Status.Parents[i].ControllerName == "example.com/controller" {
				current.Status.Parents[i].Conditions[0].Status = state
			}
		}
		require.NoError(t, c.Status().Update(ctx, current))
		result, err = sub.Reconcile(ctx, request)
		require.NoError(t, err)
		if state == metav1.ConditionUnknown {
			assert.Equal(t, common.ResultRequeueAfter10sec, result)
		} else {
			assert.Equal(t, common.ResultNormal, result)
		}
	}
}

func TestRouteDNSListenerSetStatusLifecycle(t *testing.T) {
	ctx := context.Background()
	gw := testRouteGateway("ns", "gw")
	host := gatewayv1.Hostname("app.example.com")
	ls := &gatewayv1.ListenerSet{ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "ns", Generation: 2}, Spec: gatewayv1.ListenerSetSpec{ParentRef: gatewayv1.ParentGatewayReference{Name: "gw"}, Listeners: []gatewayv1.ListenerEntry{{Name: "web", Protocol: gatewayv1.HTTPProtocolType, Port: 80, Hostname: &host}}}, Status: gatewayv1.ListenerSetStatus{Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 2}}, Listeners: []gatewayv1.ListenerEntryStatus{{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 2}}}}}}
	kind := gatewayv1.Kind("ListenerSet")
	ref := gatewayv1.ParentReference{Name: "ls", Kind: &kind}
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 1}, Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{host}}, Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{ParentRef: ref, ControllerName: "example.com/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}}}}
	c := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(route, gw, ls).WithStatusSubresource(&gatewayv1.HTTPRoute{}, &gatewayv1.ListenerSet{}).Build()
	d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
		if len(eps) == 0 {
			return nil, nil, nil
		}
		require.Len(t, eps, 1)
		return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "app")}, nil, nil
	}).Times(2)
	d.EXPECT().CreateOrUpdateRecords(ctx, gomock.Any()).Return(true, nil).Times(1)
	d.EXPECT().DeleteRecordByOwnerNN(ctx, "HTTPRoute", "ns", "route").Return(true, nil).Times(4)
	status := mockgateway.NewMockStatusUpdater(gomock.NewController(t))
	status.EXPECT().UpdateSuccess(gomock.Any(), gomock.Any(), gomock.Any()).Times(1)
	r := &GatewayReconciler{Client: c, DNS: d, StatusUpdater: status, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	r.upsertGatewayIPCache(gw, []gatewayv1.ListenerSet{*ls})
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)}
	result, err := sub.Reconcile(ctx, request)
	require.NoError(t, err)
	assert.Equal(t, common.ResultNormal, result)
	for _, tc := range []struct {
		name               string
		setStatus          metav1.ConditionStatus
		setGeneration      int64
		listenerStatus     metav1.ConditionStatus
		listenerGeneration int64
		wantPending        bool
	}{
		{name: "stale set status", setStatus: metav1.ConditionTrue, setGeneration: 1, listenerStatus: metav1.ConditionTrue, listenerGeneration: 2, wantPending: true},
		{name: "stale listener status", setStatus: metav1.ConditionTrue, setGeneration: 2, listenerStatus: metav1.ConditionTrue, listenerGeneration: 1, wantPending: true},
		{name: "listener unknown", setStatus: metav1.ConditionTrue, setGeneration: 2, listenerStatus: metav1.ConditionUnknown, listenerGeneration: 2, wantPending: true},
		{name: "listener rejected", setStatus: metav1.ConditionTrue, setGeneration: 2, listenerStatus: metav1.ConditionFalse, listenerGeneration: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := &gatewayv1.ListenerSet{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(ls), current))
			current.Status.Conditions[0].Status = tc.setStatus
			current.Status.Conditions[0].ObservedGeneration = tc.setGeneration
			current.Status.Listeners[0].Conditions[0].Status = tc.listenerStatus
			current.Status.Listeners[0].Conditions[0].ObservedGeneration = tc.listenerGeneration
			require.NoError(t, c.Status().Update(ctx, current))
			r.upsertGatewayIPCache(gw, []gatewayv1.ListenerSet{*current})
			result, err := sub.Reconcile(ctx, request)
			require.NoError(t, err)
			if tc.wantPending {
				assert.Equal(t, common.ResultRequeueAfter10sec, result)
			} else {
				assert.Equal(t, common.ResultNormal, result)
			}
		})
	}
}

func TestRouteDNSIgnoresOperatorParentStatus(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		operatorStatus        metav1.ConditionStatus
		gatewayStatus         metav1.ConditionStatus
		wantRows, wantPending bool
	}{
		{name: "operator rejection does not override gateway acceptance", operatorStatus: metav1.ConditionFalse, gatewayStatus: metav1.ConditionTrue, wantRows: true},
		{name: "operator acceptance does not override gateway rejection", operatorStatus: metav1.ConditionTrue, gatewayStatus: metav1.ConditionFalse},
		{name: "operator acceptance alone is pending", operatorStatus: metav1.ConditionTrue, wantPending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := testRouteGateway("ns", "gw")
			ref := gatewayv1.ParentReference{Name: "gw"}
			parent := func(controller gatewayv1.GatewayController, status metav1.ConditionStatus) gatewayv1.RouteParentStatus {
				return gatewayv1.RouteParentStatus{ParentRef: ref, ControllerName: controller, Conditions: []metav1.Condition{{Type: "Accepted", Status: status, ObservedGeneration: 1}}}
			}
			route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 1}, Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{"app.example.com"}}}
			route.Status.Parents = []gatewayv1.RouteParentStatus{parent(nsxOperatorGatewayDNSController, tc.operatorStatus)}
			if tc.gatewayStatus != "" {
				route.Status.Parents = append(route.Status.Parents, parent("example.com/controller", tc.gatewayStatus))
			}
			d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
			d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
				if len(eps) == 0 {
					return nil, nil, nil
				}
				return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "app")}, nil, nil
			}).AnyTimes()
			r := &GatewayReconciler{Client: getFakeClient(gw), DNS: d, ipCache: NewGatewayIPCache()}
			r.ipCache.put(types.NamespacedName{Namespace: "ns", Name: "gw"}, &gatewayDNSCacheEntry{GatewayResource: types.NamespacedName{Namespace: "ns", Name: "gw"}, IPs: extdns.Targets{"192.0.2.1"}, AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Acceptance: extdnssrc.AcceptanceAccepted, Protocol: gatewayv1.HTTPProtocolType, Filter: "app.example.com"}}})
			sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
			batch, _, action, err := sub.buildRouteDNSMergedEndpoints(context.Background(), newHTTPRoute(route))
			if tc.wantPending {
				require.NoError(t, err)
				require.Equal(t, routeDNSApplyAndRetry, action)
				return
			}
			require.NoError(t, err)
			require.Equal(t, routeDNSApply, action)
			if tc.wantRows {
				require.NotNil(t, batch)
			} else {
				assert.Nil(t, batch)
			}
		})
	}
}

func TestRouteDNSPendingGatewayUsesCurrentListener(t *testing.T) {
	ctx := context.Background()
	gw := testRouteGateway("ns", "gw")
	gw.Generation = 1
	gw.Status.Conditions[0].ObservedGeneration = 1
	oldHost := gatewayv1.Hostname("app.example.com")
	gw.Spec.Listeners = []gatewayv1.Listener{{Name: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &oldHost}}
	gw.Status.Listeners = []gatewayv1.ListenerStatus{{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}
	newGW := gw.DeepCopy()
	newGW.Generation = 2
	newGW.Status.Conditions[0].Status = metav1.ConditionUnknown
	newHost := gatewayv1.Hostname("other.example.com")
	newGW.Spec.Listeners[0].Hostname = &newHost
	ref := gatewayv1.ParentReference{Name: "gw"}
	route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "route", Namespace: "ns", Generation: 1}, Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}}, Hostnames: []gatewayv1.Hostname{oldHost}}, Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{ParentRef: ref, ControllerName: "example.com/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}}}}
	d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
	d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).Return(nil, nil, nil).AnyTimes()
	c := fake.NewClientBuilder().WithScheme(getTestScheme()).WithObjects(newGW, route).WithStatusSubresource(&gatewayv1.HTTPRoute{}).Build()
	r := &GatewayReconciler{Client: c, DNS: d, ipCache: NewGatewayIPCache()}
	r.ipCacheWarmedOnStartup.Store(true)
	r.upsertGatewayIPCache(gw, nil)
	r.upsertGatewayIPCache(newGW, nil)
	sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
	batch, _, action, err := sub.buildRouteDNSMergedEndpoints(ctx, newHTTPRoute(route))
	require.Equal(t, routeDNSApply, action)
	require.NoError(t, err, "the previous hostname no longer matches the current listener")
	assert.Nil(t, batch)
	d.EXPECT().DeleteRecordByOwnerNN(ctx, "HTTPRoute", "ns", "route").Return(true, nil).Times(1)
	result, err := sub.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(route)})
	require.NoError(t, err)
	assert.Equal(t, common.ResultNormal, result)
	route.Spec.Hostnames = []gatewayv1.Hostname{newHost}
	_, _, action, err = sub.buildRouteDNSMergedEndpoints(ctx, newHTTPRoute(route))
	require.NoError(t, err)
	require.Equal(t, routeDNSApplyAndRetry, action, "a hostname matching the pending listener must wait")
	r.ipCache = NewGatewayIPCache()
	sub.ipCache = r.ipCache
	_, _, action, err = sub.buildRouteDNSMergedEndpoints(ctx, newHTTPRoute(route))
	require.NoError(t, err)
	require.Equal(t, routeDNSApplyAndRetry, action, "a cache miss must still defer matching pending listeners")
}

func TestRouteDNSEndpointsDeduplicateGatewayLabels(t *testing.T) {
	candidates := []routeDNSCandidate{
		{nn: types.NamespacedName{Namespace: "ns", Name: "gw"}, ips: extdns.Targets{"192.0.2.1"}, accepted: []string{"app.example.com"}},
		{nn: types.NamespacedName{Namespace: "ns", Name: "gw"}, ips: extdns.Targets{"192.0.2.1"}, accepted: []string{"app.example.com"}},
	}
	eps, matched := routeDNSEndpointsForCandidates("app.example.com", candidates)
	require.True(t, matched)
	require.Len(t, eps, 1)
	assert.Equal(t, "ns/gw", eps[0].Labels[dns.EndpointLabelParentGateway])
}

func TestRouteDNSListenerSetMultipleParentSections(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse=%t", reverse), func(t *testing.T) {
			gw := testRouteGateway("ns", "gw")
			app, other := gatewayv1.Hostname("app.example.com"), gatewayv1.Hostname("other.example.com")
			ls := &gatewayv1.ListenerSet{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "ls", Generation: 1}, Spec: gatewayv1.ListenerSetSpec{ParentRef: gatewayv1.ParentGatewayReference{Name: "gw"}, Listeners: []gatewayv1.ListenerEntry{{Name: "app", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &app}, {Name: "other", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: &other}}}, Status: gatewayv1.ListenerSetStatus{Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}, Listeners: []gatewayv1.ListenerEntryStatus{{Name: "app", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}, {Name: "other", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}}}}
			kind := gatewayv1.Kind("ListenerSet")
			appSection, otherSection := gatewayv1.SectionName("app"), gatewayv1.SectionName("other")
			refs := []gatewayv1.ParentReference{{Name: "ls", Kind: &kind, SectionName: &appSection}, {Name: "ls", Kind: &kind, SectionName: &otherSection}}
			if reverse {
				refs[0], refs[1] = refs[1], refs[0]
			}
			route := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "route", Generation: 1}, Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: refs}, Hostnames: []gatewayv1.Hostname{app}}}
			for _, ref := range refs {
				route.Status.Parents = append(route.Status.Parents, gatewayv1.RouteParentStatus{ParentRef: ref, ControllerName: "example.com/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}})
			}
			stale := ls.DeepCopy()
			stale.Status.Listeners[0].Conditions[0].Status = metav1.ConditionFalse
			d := mockdns.NewMockDNSRecordProvider(gomock.NewController(t))
			d.EXPECT().ValidateEndpointsByZone("ns", gomock.Any(), gomock.Any()).DoAndReturn(func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
				require.Len(t, eps, 1)
				return []dns.EndpointRow{*dns.NewEndpointRow(eps[0], "zone", "app")}, nil, nil
			})
			r := &GatewayReconciler{Client: getFakeClient(gw, ls), DNS: d, ipCache: NewGatewayIPCache()}
			r.upsertGatewayIPCache(gw, []gatewayv1.ListenerSet{*stale})
			sub := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, "HTTPRoute", newHTTPRoute, nil)
			batch, _, action, err := sub.buildRouteDNSMergedEndpoints(context.Background(), newHTTPRoute(route))
			require.NoError(t, err)
			require.Equal(t, routeDNSApply, action)
			require.NotNil(t, batch)
			assert.Len(t, batch.Rows, 1)
		})
	}
}
