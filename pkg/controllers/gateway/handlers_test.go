package gateway

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	mockclient "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	extann "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/annotations"
	extdnssrc "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/source"
)

func TestPredicateFuncsRouteDNS(t *testing.T) {
	gr := &genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{kind: "HTTPRoute"}
	p := gr.predicateFuncsRouteDNS()

	httpObj1 := &gatewayv1.HTTPRoute{Spec: gatewayv1.HTTPRouteSpec{Hostnames: []gatewayv1.Hostname{"a.com"}}}
	httpObj2 := &gatewayv1.HTTPRoute{Spec: gatewayv1.HTTPRouteSpec{Hostnames: []gatewayv1.Hostname{"b.com"}}}

	tests := []struct {
		name string
		run  func(*testing.T)
	}{
		{"create", func(t *testing.T) { assert.True(t, p.Create(event.CreateEvent{Object: httpObj1})) }},
		{"update-changed", func(t *testing.T) {
			assert.True(t, p.Update(event.UpdateEvent{ObjectOld: httpObj1, ObjectNew: httpObj2}))
		}},
		{"update-annotation-legacy-to-empty-stable", func(t *testing.T) {
			rOld := &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{extann.LegacyHostnameKey: "app.example.com"},
				},
			}
			rNew := &gatewayv1.HTTPRoute{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						extann.LegacyHostnameKey: "app.example.com",
						extann.HostnameKey:       "",
					},
				},
			}
			assert.True(t, p.Update(event.UpdateEvent{ObjectOld: rOld, ObjectNew: rNew}))
			assert.True(t, p.Update(event.UpdateEvent{ObjectOld: rNew, ObjectNew: rOld}))
		}},
		{"update-unchanged", func(t *testing.T) {
			assert.False(t, p.Update(event.UpdateEvent{ObjectOld: httpObj1, ObjectNew: httpObj1}))
		}},
		{"update-own-dns-status", func(t *testing.T) {
			oldRoute := &gatewayv1.HTTPRoute{}
			newRoute := oldRoute.DeepCopy()
			newRoute.Status.Parents = []gatewayv1.RouteParentStatus{{ControllerName: nsxOperatorGatewayDNSController, ParentRef: networkInfoParentRef("ns"), Conditions: []metav1.Condition{{Type: conditionTypeDNSRecordReady, Status: metav1.ConditionTrue}}}}
			assert.False(t, p.Update(event.UpdateEvent{ObjectOld: oldRoute, ObjectNew: newRoute}))
			newRoute.Status.Parents = append(newRoute.Status.Parents, gatewayv1.RouteParentStatus{ControllerName: "example.com/controller", ParentRef: gatewayv1.ParentReference{Name: "gw"}, Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue}}})
			assert.True(t, p.Update(event.UpdateEvent{ObjectOld: oldRoute, ObjectNew: newRoute}))
		}},
		{"update-parent-port", func(t *testing.T) {
			oldPort, newPort := gatewayv1.PortNumber(80), gatewayv1.PortNumber(8080)
			oldRoute := &gatewayv1.HTTPRoute{Spec: gatewayv1.HTTPRouteSpec{CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: "gw", Port: &oldPort}}}}}
			newRoute := oldRoute.DeepCopy()
			newRoute.Spec.ParentRefs[0].Port = &newPort
			assert.True(t, p.Update(event.UpdateEvent{ObjectOld: oldRoute, ObjectNew: newRoute}))
		}},
		{"delete", func(t *testing.T) { assert.True(t, p.Delete(event.DeleteEvent{Object: httpObj1})) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

func TestPredicateNamespaceLabelsChanged(t *testing.T) {
	p := predicateNamespaceLabelsChanged()
	oldNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "apps", Labels: map[string]string{"team": "a"}}}
	newNS := oldNS.DeepCopy()
	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: oldNS, ObjectNew: newNS}))
	newNS.Labels["team"] = "b"
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: oldNS, ObjectNew: newNS}))
	assert.False(t, p.Create(event.CreateEvent{Object: newNS}))
}

func TestPredicateNetworkInfoAllowedDNSRecordDomainsChanged(t *testing.T) {
	p := predicateNetworkInfoAllowedDNSRecordDomainsChanged()

	niEmpty := &v1alpha1.NetworkInfo{VPCs: []v1alpha1.VPCState{}}
	niDomains1 := &v1alpha1.NetworkInfo{AllowedDNSRecordDomains: []string{"example.com"}}
	niDomains2 := &v1alpha1.NetworkInfo{AllowedDNSRecordDomains: []string{"example.org"}}

	tests := []struct {
		name string
		run  func(*testing.T)
	}{
		{"create-empty", func(t *testing.T) { assert.False(t, p.Create(event.CreateEvent{Object: niEmpty})) }},
		{"create-with-domains", func(t *testing.T) { assert.True(t, p.Create(event.CreateEvent{Object: niDomains1})) }},
		{"create-invalid-type", func(t *testing.T) { assert.False(t, p.Create(event.CreateEvent{Object: &corev1.Pod{}})) }},
		{"update-unchanged", func(t *testing.T) {
			assert.False(t, p.Update(event.UpdateEvent{ObjectOld: niDomains1, ObjectNew: niDomains1}))
		}},
		{"update-changed", func(t *testing.T) {
			assert.True(t, p.Update(event.UpdateEvent{ObjectOld: niDomains1, ObjectNew: niDomains2}))
		}},
		{"update-invalid-type", func(t *testing.T) {
			assert.False(t, p.Update(event.UpdateEvent{ObjectOld: niDomains1, ObjectNew: &corev1.Pod{}}))
		}},
		{"delete", func(t *testing.T) { assert.False(t, p.Delete(event.DeleteEvent{Object: niDomains1})) }},
		{"generic", func(t *testing.T) { assert.False(t, p.Generic(event.GenericEvent{Object: niDomains1})) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

func ptrGatewayAddressType(t gatewayv1.AddressType) *gatewayv1.AddressType {
	return &t
}

func TestNetworkInfoToGatewayDNSRequests(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	c := mockclient.NewMockClient(ctrl)
	r := &GatewayReconciler{Client: c}

	c.EXPECT().List(ctx, gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
		gwList := list.(*gatewayv1.GatewayList)
		gwList.Items = []gatewayv1.Gateway{
			{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "gw1",
					Annotations: map[string]string{
						extann.HostnameKey: "a.com",
					},
					Generation: 1,
				},
				Spec: gatewayv1.GatewaySpec{GatewayClassName: "avi-lb"},
				Status: gatewayv1.GatewayStatus{
					Addresses: []gatewayv1.GatewayStatusAddress{
						{
							Type:  ptrGatewayAddressType(gatewayv1.IPAddressType),
							Value: "1.1.1.1",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:               string(gatewayv1.GatewayConditionProgrammed),
							Status:             metav1.ConditionTrue,
							ObservedGeneration: 1,
						},
					},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: "ns1",
					Name:      "gw2",
					Annotations: map[string]string{
						extann.LegacyHostnameKey: "b.com",
					},
					Generation: 1,
				},
				Spec: gatewayv1.GatewaySpec{GatewayClassName: "avi-lb"},
				Status: gatewayv1.GatewayStatus{
					Addresses: []gatewayv1.GatewayStatusAddress{
						{
							Type:  ptrGatewayAddressType(gatewayv1.IPAddressType),
							Value: "1.1.1.2",
						},
					},
					Conditions: []metav1.Condition{
						{
							Type:               string(gatewayv1.GatewayConditionProgrammed),
							Status:             metav1.ConditionTrue,
							ObservedGeneration: 1,
						},
					},
				},
			},
		}
		return nil
	})

	reqs, err := r.listGatewayDNSRequests(ctx, "ns1")
	assert.NoError(t, err)
	if assert.Len(t, reqs, 2) {
		assert.Equal(t, types.NamespacedName{Namespace: "ns1", Name: "gw1"}, reqs[0].NamespacedName)
		assert.Equal(t, types.NamespacedName{Namespace: "ns1", Name: "gw2"}, reqs[1].NamespacedName)
	}
}

func TestGatewayDNSRequestsIncludePendingGateways(t *testing.T) {
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "gw", Annotations: map[string]string{extann.HostnameKey: "app.example.com"}}, Spec: gatewayv1.GatewaySpec{GatewayClassName: "istio"}, Status: gatewayv1.GatewayStatus{Conditions: []metav1.Condition{{Type: "Programmed", Status: metav1.ConditionUnknown}}}}
	r := &GatewayReconciler{Client: getFakeClient(gw)}
	reqs, err := r.listGatewayDNSRequests(context.Background(), "ns")
	assert.NoError(t, err)
	if assert.Len(t, reqs, 1) {
		assert.Equal(t, types.NamespacedName{Namespace: "ns", Name: "gw"}, reqs[0].NamespacedName)
	}
}

func TestNetworkInfoToRouteDNSRequests(t *testing.T) {
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	c := mockclient.NewMockClient(ctrl)

	c.EXPECT().List(ctx, gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
		httpList := list.(*gatewayv1.HTTPRouteList)
		httpList.Items = []gatewayv1.HTTPRoute{
			{ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "r1"}},
		}
		return nil
	})

	reqs, err := listRouteDNSRequests[gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](ctx, c, "ns1", &gatewayv1.HTTPRouteList{})
	assert.NoError(t, err)
	if assert.Len(t, reqs, 1) {
		assert.Equal(t, types.NamespacedName{Namespace: "ns1", Name: "r1"}, reqs[0].NamespacedName)
	}
}

func TestGatewayNamespacedNameFromListenerParentRef(t *testing.T) {
	gwGroup := gatewayv1.Group("gateway.networking.k8s.io")
	badGroup := gatewayv1.Group("bad.group")
	gwKind := gatewayv1.Kind("Gateway")
	badKind := gatewayv1.Kind("BadKind")
	ns := gatewayv1.Namespace("test-ns")

	tests := []struct {
		name      string
		ref       *gatewayv1.ParentGatewayReference
		wantNS    string
		wantName  string
		wantMatch bool
	}{
		{
			"valid",
			&gatewayv1.ParentGatewayReference{Group: &gwGroup, Kind: &gwKind, Name: "gw1", Namespace: &ns},
			"test-ns", "gw1", true,
		},
		{
			"valid-no-namespace",
			&gatewayv1.ParentGatewayReference{Group: &gwGroup, Kind: &gwKind, Name: "gw1"},
			"default", "gw1", true,
		},
		{
			"invalid-group",
			&gatewayv1.ParentGatewayReference{Group: &badGroup, Kind: &gwKind, Name: "gw1"},
			"", "", false,
		},
		{
			"invalid-kind",
			&gatewayv1.ParentGatewayReference{Group: &gwGroup, Kind: &badKind, Name: "gw1"},
			"", "", false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			nn, ok := gatewayNamespacedNameFromListenerParentRef(tc.ref, "default")
			assert.Equal(t, tc.wantMatch, ok)
			if ok {
				assert.Equal(t, tc.wantNS, nn.Namespace)
				assert.Equal(t, tc.wantName, nn.Name)
			}
		})
	}
}

func TestFindParentGatewayFromListenerSet(t *testing.T) {
	gwGroup := gatewayv1.Group("gateway.networking.k8s.io")
	badGroup := gatewayv1.Group("bad.group")
	gwKind := gatewayv1.Kind("Gateway")

	tests := []struct {
		name      string
		obj       client.Object
		wantMatch bool
		wantNS    string
		wantName  string
	}{
		{
			"valid",
			&gatewayv1.ListenerSet{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec:       gatewayv1.ListenerSetSpec{ParentRef: gatewayv1.ParentGatewayReference{Group: &gwGroup, Kind: &gwKind, Name: "gw1"}},
			},
			true, "default", "gw1",
		},
		{
			"invalid-object",
			&gatewayv1.Gateway{},
			false, "", "",
		},
		{
			"no-valid-parent",
			&gatewayv1.ListenerSet{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
				Spec:       gatewayv1.ListenerSetSpec{ParentRef: gatewayv1.ParentGatewayReference{Group: &badGroup, Kind: &gwKind, Name: "gw1"}},
			},
			false, "", "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			nn := findParentGatewayFromListenerSet(tc.obj)
			if tc.wantMatch {
				assert.NotNil(t, nn)
				assert.Equal(t, tc.wantNS, nn.Namespace)
				assert.Equal(t, tc.wantName, nn.Name)
			} else {
				assert.Nil(t, nn)
			}
		})
	}
}

func TestListenerSetParentGatewayIndexFunc(t *testing.T) {
	gwGroup := gatewayv1.Group("gateway.networking.k8s.io")
	gwKind := gatewayv1.Kind("Gateway")

	ls := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default"},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{Group: &gwGroup, Kind: &gwKind, Name: "gw1"},
		},
	}
	res := listenerSetParentGatewayIndexFunc(ls)
	assert.Len(t, res, 1)
	assert.Equal(t, "default/gw1", res[0])

	gw := &gatewayv1.Gateway{}
	res = listenerSetParentGatewayIndexFunc(gw)
	assert.Len(t, res, 0)
}

func TestReconcileRequestsFromRouteList(t *testing.T) {
	tests := []struct {
		name string
		list client.ObjectList
		want []string
	}{
		{
			"HTTPRouteList",
			&gatewayv1.HTTPRouteList{Items: []gatewayv1.HTTPRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r1"}}, {ObjectMeta: metav1.ObjectMeta{Namespace: "ns2", Name: "r2"}}}},
			[]string{"default/r1", "ns2/r2"},
		},
		{
			"GRPCRouteList",
			&gatewayv1.GRPCRouteList{Items: []gatewayv1.GRPCRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r3"}}}},
			[]string{"default/r3"},
		},
		{
			"TLSRouteList",
			&gatewayv1.TLSRouteList{Items: []gatewayv1.TLSRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r4"}}}},
			[]string{"default/r4"},
		},
		{
			"InvalidList",
			&gatewayv1.GatewayList{},
			nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reqs := reconcileRequestsFromRouteList(tc.list)
			if tc.want == nil {
				assert.Nil(t, reqs)
				return
			}
			assert.Len(t, reqs, len(tc.want))
			for i, r := range reqs {
				assert.Equal(t, tc.want[i], r.Namespace+"/"+r.Name)
			}
		})
	}
}

func TestListenerSetToGatewayMapFunc(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	r := env.reconciler
	c := env.client

	gwGroup := gatewayv1.Group("gateway.networking.k8s.io")
	gwKind := gatewayv1.Kind("Gateway")

	ls := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "ls1"},
		Spec: gatewayv1.ListenerSetSpec{
			ParentRef: gatewayv1.ParentGatewayReference{
				Group: &gwGroup, Kind: &gwKind, Name: "gw1",
			},
		},
	}

	tests := []struct {
		name      string
		obj       client.Object
		setupMock func()
		wantLen   int
	}{
		{
			name: "success",
			obj:  ls,
			setupMock: func() {
				c.EXPECT().Get(ctx, types.NamespacedName{Namespace: "default", Name: "gw1"}, gomock.Any()).DoAndReturn(func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					gw := obj.(*gatewayv1.Gateway)
					gw.Spec.GatewayClassName = "avi-lb"
					gw.Status.Conditions = []metav1.Condition{
						{Type: string(gatewayv1.GatewayConditionProgrammed), Status: metav1.ConditionTrue},
					}
					return nil
				}).Times(1)
			},
			wantLen: 1,
		},
		{
			name: "gateway-programmed-pending",
			obj:  ls,
			setupMock: func() {
				c.EXPECT().Get(ctx, types.NamespacedName{Namespace: "default", Name: "gw1"}, gomock.Any()).DoAndReturn(func(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					gw := obj.(*gatewayv1.Gateway)
					gw.Spec.GatewayClassName = "avi-lb"
					gw.Generation = 2
					gw.Status.Conditions = []metav1.Condition{{Type: string(gatewayv1.GatewayConditionProgrammed), Status: metav1.ConditionTrue, ObservedGeneration: 1}}
					return nil
				})
			},
			wantLen: 1,
		},
		{
			name:      "not-listener-set",
			obj:       &gatewayv1.Gateway{},
			setupMock: func() {},
			wantLen:   0,
		},
		{
			name: "get-error",
			obj:  ls,
			setupMock: func() {
				c.EXPECT().Get(ctx, types.NamespacedName{Namespace: "default", Name: "gw1"}, gomock.Any()).Return(assert.AnError)
			},
			wantLen: 1,
		},
		{
			name: "gateway-not-managed",
			obj:  ls,
			setupMock: func() {
				c.EXPECT().Get(ctx, types.NamespacedName{Namespace: "default", Name: "gw1"}, gomock.Any()).DoAndReturn(func(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					gw := obj.(*gatewayv1.Gateway)
					gw.Spec.GatewayClassName = "other"
					return nil
				})
			},
			wantLen: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.setupMock()
			reqs := r.listenerSetToGatewayMapFunc(ctx, tc.obj)
			assert.Len(t, reqs, tc.wantLen)
			if tc.wantLen > 0 {
				assert.Equal(t, "default", reqs[0].Namespace)
				assert.Equal(t, "gw1", reqs[0].Name)
			}
		})
	}
}

func TestRouteDNSRequestsForListenerSet(t *testing.T) {
	ctx := context.Background()
	ctrlMock := gomock.NewController(t)

	c := mockclient.NewMockClient(ctrlMock)
	sub := &genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{
		client:  c,
		kind:    "HTTPRoute",
		newList: func() client.ObjectList { return &gatewayv1.HTTPRouteList{} },
	}

	c.EXPECT().List(ctx, gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
		l := list.(*gatewayv1.HTTPRouteList)
		l.Items = []gatewayv1.HTTPRoute{
			{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "r1"}},
		}
		return nil
	}).Times(1)

	reqs, err := sub.routeDNSRequestsForListenerSet(ctx, "default/ls1")
	assert.NoError(t, err)
	assert.Len(t, reqs, 1)
	assert.Equal(t, "default", reqs[0].Namespace)
	assert.Equal(t, "r1", reqs[0].Name)

	// List error
	c.EXPECT().List(ctx, gomock.Any(), gomock.Any()).Return(errors.New("list error")).Times(1)
	reqs, err = sub.routeDNSRequestsForListenerSet(ctx, "default/ls1")
	assert.Error(t, err)
	assert.Len(t, reqs, 0)
}

func TestConvertToRouteObject(t *testing.T) {
	r1 := (&genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{})
	httpRoute := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Name: "r1"}}
	obj1, ok := r1.convertToRouteObject(httpRoute)
	assert.True(t, ok)
	assert.NotNil(t, obj1)

	r2 := (&genericRouteReconciler[*GRPCRoute, gatewayv1.GRPCRoute, *gatewayv1.GRPCRoute]{})
	grpcRoute := &gatewayv1.GRPCRoute{ObjectMeta: metav1.ObjectMeta{Name: "r2"}}
	obj2, ok := r2.convertToRouteObject(grpcRoute)
	assert.True(t, ok)
	assert.NotNil(t, obj2)

	r3 := (&genericRouteReconciler[*TLSRoute, gatewayv1.TLSRoute, *gatewayv1.TLSRoute]{})
	tlsRoute := &gatewayv1.TLSRoute{ObjectMeta: metav1.ObjectMeta{Name: "r3"}}
	obj3, ok := r3.convertToRouteObject(tlsRoute)
	assert.True(t, ok)
	assert.NotNil(t, obj3)

	_, ok = r1.convertToRouteObject(&gatewayv1.Gateway{})
	assert.False(t, ok)

	_, ok = r1.convertToRouteObject(nil)
	assert.False(t, ok)
}

func TestIsGatewayOwnedByService(t *testing.T) {
	tests := []struct {
		name string
		gw   *gatewayv1.Gateway
		want bool
	}{
		{
			name: "no_owner_refs",
			gw:   &gatewayv1.Gateway{},
			want: false,
		},
		{
			name: "owned_by_service",
			gw: &gatewayv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{{Kind: "Service", Name: "parent"}},
				},
			},
			want: true,
		},
		{
			name: "owned_by_deployment",
			gw: &gatewayv1.Gateway{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{{Kind: "Deployment", Name: "parent"}},
				},
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isGatewayOwnedByService(tt.gw))
		})
	}
}

func TestPredicateFuncsGateway(t *testing.T) {
	p := predicateFuncsGateway

	baseProgrammedGW := func(name string, gen int64, obsGen int64, progStatus metav1.ConditionStatus) *gatewayv1.Gateway {
		return &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:  "default",
				Name:       name,
				Generation: gen,
			},
			Spec: gatewayv1.GatewaySpec{
				GatewayClassName: "istio",
				Listeners: []gatewayv1.Listener{
					{
						Name:     "http",
						Port:     80,
						Protocol: gatewayv1.HTTPProtocolType,
					},
				},
			},
			Status: gatewayv1.GatewayStatus{
				Addresses: []gatewayv1.GatewayStatusAddress{
					{
						Type:  ptrGatewayAddressType(gatewayv1.IPAddressType),
						Value: "10.0.0.1",
					},
				},
				Conditions: []metav1.Condition{
					{
						Type:               string(gatewayv1.GatewayConditionProgrammed),
						Status:             progStatus,
						ObservedGeneration: obsGen,
					},
				},
			},
		}
	}

	t.Run("CreateFunc", func(t *testing.T) {
		gwValid := baseProgrammedGW("gw1", 1, 1, metav1.ConditionTrue)
		assert.True(t, p.Create(event.CreateEvent{Object: gwValid}))

		gwUnprogrammed := baseProgrammedGW("gw2", 1, 1, metav1.ConditionFalse)
		assert.False(t, p.Create(event.CreateEvent{Object: gwUnprogrammed}))

		gwMismatch := baseProgrammedGW("gw3", 2, 1, metav1.ConditionTrue)
		assert.True(t, p.Create(event.CreateEvent{Object: gwMismatch}))

		gwNoIP := baseProgrammedGW("gw4", 1, 1, metav1.ConditionTrue)
		gwNoIP.Status.Addresses = nil
		assert.False(t, p.Create(event.CreateEvent{Object: gwNoIP}))

		gwUnmanaged := baseProgrammedGW("gw5", 1, 1, metav1.ConditionTrue)
		gwUnmanaged.Spec.GatewayClassName = "unmanaged-class"
		assert.False(t, p.Create(event.CreateEvent{Object: gwUnmanaged}))
	})

	t.Run("UpdateFunc", func(t *testing.T) {
		// Programmed becomes current after the Gateway controller processes the new generation.
		oldUnprog := baseProgrammedGW("gw", 2, 1, metav1.ConditionTrue)
		newProg := baseProgrammedGW("gw", 2, 2, metav1.ConditionTrue)
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: oldUnprog, ObjectNew: newProg}))

		// Programmed condition recovery from ConditionFalse to ConditionTrue:
		oldFalse := baseProgrammedGW("gw", 1, 1, metav1.ConditionFalse)
		newTrue := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: oldFalse, ObjectNew: newTrue}))

		// Programmed condition lost:
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: newTrue, ObjectNew: oldFalse}))

		// Other condition changes (e.g. DNSRecordReady updated) while Programmed remains True:
		// Should NOT trigger reconcile (avoids infinite reconcile loop).
		oldWithDNS := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		newWithDNS := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		newWithDNS.Status.Conditions = append(newWithDNS.Status.Conditions, metav1.Condition{
			Type:   "DNSRecordReady",
			Status: metav1.ConditionTrue,
		})
		assert.False(t, p.Update(event.UpdateEvent{ObjectOld: oldWithDNS, ObjectNew: newWithDNS}))

		// Unchanged gateway:
		assert.False(t, p.Update(event.UpdateEvent{ObjectOld: newTrue, ObjectNew: newTrue}))
		newGeneration := baseProgrammedGW("gw", 2, 2, metav1.ConditionTrue)
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: newTrue, ObjectNew: newGeneration}))

		// Both unprogrammed:
		oldUnprog1 := baseProgrammedGW("gw", 1, 1, metav1.ConditionFalse)
		newUnprog2 := baseProgrammedGW("gw", 1, 1, metav1.ConditionFalse)
		assert.False(t, p.Update(event.UpdateEvent{ObjectOld: oldUnprog1, ObjectNew: newUnprog2}))

		// GatewayClassName changed:
		newClass := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		newClass.Spec.GatewayClassName = "avi-lb"
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: newTrue, ObjectNew: newClass}))

		// Hostname annotation changed:
		newAnno := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		newAnno.Annotations = map[string]string{extann.HostnameKey: "foo.example.com"}
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: newTrue, ObjectNew: newAnno}))

		// Alpha Hostname annotation changed:
		newAlphaAnno := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		newAlphaAnno.Annotations = map[string]string{extann.LegacyHostnameKey: "foo.example.com"}
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: newTrue, ObjectNew: newAlphaAnno}))

		// Hostname update from legacy alpha to empty stable hostname (and vice versa):
		alphaGW := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		alphaGW.Annotations = map[string]string{extann.LegacyHostnameKey: "app.example.com"}
		overrideEmptyGW := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		overrideEmptyGW.Annotations = map[string]string{
			extann.LegacyHostnameKey: "app.example.com",
			extann.HostnameKey:       "",
		}
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: alphaGW, ObjectNew: overrideEmptyGW}))
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: overrideEmptyGW, ObjectNew: alphaGW}))

		// DNSSkip annotation changed:
		newSkip := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		newSkip.Annotations = map[string]string{servicecommon.AnnotationsDNSSkip: "true"}
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: newTrue, ObjectNew: newSkip}))
		for _, value := range []string{"false", "", "other"} {
			next := newTrue.DeepCopy()
			next.Annotations = map[string]string{servicecommon.AnnotationsDNSSkip: value}
			assert.True(t, p.Update(event.UpdateEvent{ObjectOld: newSkip, ObjectNew: next}), "true to %q must reconcile", value)
			assert.False(t, p.Update(event.UpdateEvent{ObjectOld: next, ObjectNew: newTrue}), "%q and absent have the same meaning", value)
		}
		normalizedTrue := newSkip.DeepCopy()
		normalizedTrue.Annotations[servicecommon.AnnotationsDNSSkip] = " TRUE "
		assert.False(t, p.Update(event.UpdateEvent{ObjectOld: newSkip, ObjectNew: normalizedTrue}))

		// Status.Addresses changed:
		newAddr := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		newAddr.Status.Addresses = []gatewayv1.GatewayStatusAddress{
			{Type: ptrGatewayAddressType(gatewayv1.IPAddressType), Value: "10.0.0.2"},
		}
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: newTrue, ObjectNew: newAddr}))

		// OwnerReferences changed:
		newOwner := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		newOwner.OwnerReferences = []metav1.OwnerReference{{Kind: "Service", Name: "svc1"}}
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: newTrue, ObjectNew: newOwner}))

		// Listeners changed:
		newListener := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		newListener.Spec.Listeners = []gatewayv1.Listener{
			{Name: "http", Port: 8080, Protocol: gatewayv1.HTTPProtocolType},
		}
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: newTrue, ObjectNew: newListener}))
	})

	t.Run("DeleteFunc", func(t *testing.T) {
		gw := baseProgrammedGW("gw", 1, 1, metav1.ConditionTrue)
		assert.True(t, p.Delete(event.DeleteEvent{Object: gw}))
	})
}

func TestRouteDNSPredicateAdmissionChanges(t *testing.T) {
	p := (&genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{kind: "HTTPRoute"}).predicateFuncsRouteDNS()
	old := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Generation: 2}, Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{
		{ParentRef: gatewayv1.ParentReference{Name: "gw-a"}, ControllerName: "example.com/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 2, Reason: "Accepted"}}},
		{ParentRef: gatewayv1.ParentReference{Name: "gw-b"}, ControllerName: "example.com/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionFalse, ObservedGeneration: 2, Reason: "Rejected"}}},
	}}}}
	t.Run("status order and unrelated conditions", func(t *testing.T) {
		updated := old.DeepCopy()
		updated.Status.Parents[0].Conditions[0].Message = "changed"
		updated.Status.Parents[0].Conditions = append(updated.Status.Parents[0].Conditions, metav1.Condition{Type: "ResolvedRefs", Status: metav1.ConditionFalse, ObservedGeneration: 2})
		updated.Status.Parents[0], updated.Status.Parents[1] = updated.Status.Parents[1], updated.Status.Parents[0]
		assert.False(t, p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: updated}))
	})
	t.Run("accepted changes", func(t *testing.T) {
		updated := old.DeepCopy()
		updated.Status.Parents[0].Conditions[0].Status = metav1.ConditionFalse
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: updated}))
	})
	t.Run("route generation makes old acceptance pending", func(t *testing.T) {
		updated := old.DeepCopy()
		updated.Generation++
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: updated}))
	})
	t.Run("parent group change triggers reconciliation while status stays pending", func(t *testing.T) {
		pending := old.DeepCopy()
		pending.Status.Parents[0].Conditions[0].ObservedGeneration = 1
		pending.Spec.ParentRefs = []gatewayv1.ParentReference{{Name: "gw-a"}, {Name: "gw-b"}}
		updated := pending.DeepCopy()
		group := gatewayv1.Group("example.com/custom-gateway-api")
		kind := gatewayv1.Kind("Gateway")
		updated.Spec.ParentRefs[0].Group = &group
		updated.Spec.ParentRefs[0].Kind = &kind
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: pending, ObjectNew: updated}))
	})
	t.Run("observed generation catches up and changes acceptance", func(t *testing.T) {
		stale := old.DeepCopy()
		stale.Generation++
		updated := stale.DeepCopy()
		updated.Status.Parents[0].Conditions[0].ObservedGeneration = updated.Generation
		assert.True(t, p.Update(event.UpdateEvent{ObjectOld: stale, ObjectNew: updated}))
	})
}

func TestRouteDNSPredicateSkipsBackendOnlyGenerationBump(t *testing.T) {
	p := (&genericRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute]{kind: "HTTPRoute"}).predicateFuncsRouteDNS()
	ref := gatewayv1.ParentReference{Name: "gw"}
	old := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Generation: 1},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{ref}},
			Hostnames:       []gatewayv1.Hostname{"app.example.com"},
			Rules:           []gatewayv1.HTTPRouteRule{{BackendRefs: []gatewayv1.HTTPBackendRef{{BackendRef: gatewayv1.BackendRef{BackendObjectReference: gatewayv1.BackendObjectReference{Name: "blue"}}}}}},
		},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: gatewayv1.RouteStatus{Parents: []gatewayv1.RouteParentStatus{{
			ParentRef: ref, ControllerName: "example.com/controller",
			Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}},
		}}}},
	}

	backendUpdated := old.DeepCopy()
	backendUpdated.Generation = 2
	backendUpdated.Spec.Rules[0].BackendRefs[0].Name = "green"
	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: backendUpdated}), "backend-only changes do not affect Route DNS")

	backendStatusUpdated := backendUpdated.DeepCopy()
	backendStatusUpdated.Status.Parents[0].Conditions = append(backendStatusUpdated.Status.Parents[0].Conditions, metav1.Condition{Type: "ResolvedRefs", Status: metav1.ConditionFalse, ObservedGeneration: 2})
	assert.False(t, p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: backendStatusUpdated}), "backend-only status changes do not affect Route DNS while Accepted remains stale")

	statusCaughtUp := backendUpdated.DeepCopy()
	statusCaughtUp.Status.Parents[0].Conditions[0].ObservedGeneration = 2
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: backendUpdated, ObjectNew: statusCaughtUp}), "status catch-up still reconciles")

	previouslyRejected := old.DeepCopy()
	previouslyRejected.Status.Parents[0].Conditions[0].Status = metav1.ConditionFalse
	acceptedAfterRelist := previouslyRejected.DeepCopy()
	acceptedAfterRelist.Generation = 2
	acceptedAfterRelist.Spec.Rules[0].BackendRefs[0].Name = "green"
	acceptedAfterRelist.Status.Parents[0].Conditions[0] = metav1.Condition{
		Type: string(gatewayv1.RouteConditionAccepted), Status: metav1.ConditionTrue, ObservedGeneration: 2,
	}
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: previouslyRejected, ObjectNew: acceptedAfterRelist}), "a current acceptance after a prior rejection must reconcile")

	rejected := backendUpdated.DeepCopy()
	rejected.Status.Parents[0].Conditions[0] = metav1.Condition{Type: "Accepted", Status: metav1.ConditionFalse, ObservedGeneration: 2}
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: backendUpdated, ObjectNew: rejected}), "current rejection still reconciles")

	hostnameChanged := backendUpdated.DeepCopy()
	hostnameChanged.Spec.Hostnames = []gatewayv1.Hostname{"new.example.com"}
	assert.True(t, p.Update(event.UpdateEvent{ObjectOld: backendUpdated, ObjectNew: hostnameChanged}), "DNS-relevant changes still reconcile")
}

func TestRouteParentKeyIncludesGroupAndNormalizesGatewayDefault(t *testing.T) {
	group := gatewayv1.Group(gatewayv1.GroupName)
	defaultGroup := gatewayv1.ParentReference{Name: "gw"}
	explicitGatewayGroup := gatewayv1.ParentReference{Group: &group, Name: "gw"}
	customGroup := gatewayv1.Group("example.com/custom-gateway-api")
	assert.Equal(t, getRouteParentKey("ns", defaultGroup), getRouteParentKey("ns", explicitGatewayGroup))
	assert.NotEqual(t, getRouteParentKey("ns", defaultGroup), getRouteParentKey("ns", gatewayv1.ParentReference{Group: &customGroup, Name: "gw"}))
}

func TestListenerSetDNSRelevantUpdateObservedGenerationCatchup(t *testing.T) {
	oldLS := &gatewayv1.ListenerSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "ls", Generation: 2},
		Status: gatewayv1.ListenerSetStatus{
			Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			Listeners:  []gatewayv1.ListenerEntryStatus{{Name: "web", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}},
		},
	}
	newLS := oldLS.DeepCopy()
	newLS.Status.Conditions[0].ObservedGeneration = newLS.Generation
	newLS.Status.Listeners[0].Conditions[0].ObservedGeneration = newLS.Generation

	assert.True(t, listenerSetDNSRelevantUpdate(oldLS, newLS), "status becoming current must trigger Route DNS reconciliation")
}

func TestRouteAdmissionStatesCanonicalParentReference(t *testing.T) {
	ns := gatewayv1.Namespace("ns")
	group := gatewayv1.Group(gatewayv1.GroupName)
	kind := gatewayv1.Kind("Gateway")
	section := gatewayv1.SectionName("web")
	port := gatewayv1.PortNumber(80)
	specRef := gatewayv1.ParentReference{Name: "gw", SectionName: &section, Port: &port}
	statusRef := gatewayv1.ParentReference{Group: &group, Kind: &kind, Namespace: &ns, Name: "gw", SectionName: &section, Port: &port}
	parents := []gatewayv1.RouteParentStatus{{ParentRef: statusRef, ControllerName: "example.com/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 3}}}}
	invalidKind := gatewayv1.Kind("NetworkInfo")
	parents = append(parents, gatewayv1.RouteParentStatus{ParentRef: gatewayv1.ParentReference{Name: "invalid", Kind: &invalidKind}, ControllerName: "example.com/controller"})
	parents = append(parents, gatewayv1.RouteParentStatus{ParentRef: gatewayv1.ParentReference{Name: "owned"}, ControllerName: nsxOperatorGatewayDNSController})
	assert.Len(t, routeAdmissionStates("ns", 3, parents), 1)
	key, ok := routeParentKeyForRef("ns", &specRef)
	assert.True(t, ok)
	assert.Equal(t, extdnssrc.AcceptanceAccepted, routeAdmissionStates("ns", 3, parents)[key])
}

func TestRouteAdmissionStatesConflictingControllersAreOrderIndependent(t *testing.T) {
	ref := gatewayv1.ParentReference{Name: "gw"}
	key, _ := routeParentKeyForRef("ns", &ref)
	accepted := gatewayv1.RouteParentStatus{ParentRef: ref, ControllerName: "a.example/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}}
	rejected := gatewayv1.RouteParentStatus{ParentRef: ref, ControllerName: "b.example/controller", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionFalse, ObservedGeneration: 1}}}
	assert.Equal(t, extdnssrc.AcceptanceAccepted, routeAdmissionStates("ns", 1, []gatewayv1.RouteParentStatus{accepted, rejected})[key])
	assert.Equal(t, extdnssrc.AcceptanceAccepted, routeAdmissionStates("ns", 1, []gatewayv1.RouteParentStatus{rejected, accepted})[key])
	pending := gatewayv1.RouteParentStatus{ParentRef: ref, ControllerName: "c.example/controller"}
	assert.Equal(t, extdnssrc.AcceptancePending, routeAdmissionStates("ns", 1, []gatewayv1.RouteParentStatus{rejected, pending})[key])
	assert.Equal(t, extdnssrc.AcceptancePending, routeAdmissionStates("ns", 1, []gatewayv1.RouteParentStatus{pending, rejected})[key])
}
