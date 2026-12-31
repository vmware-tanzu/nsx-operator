/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package source

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func TestAdmissionFilterStringForHostname(t *testing.T) {
	tests := []struct {
		name string
		h    *gatewayv1.Hostname
		want string
		ok   bool
	}{
		{"nil-hostname", nil, "", true},
		{"empty-string", (*gatewayv1.Hostname)(ptr("   ")), "", true},
		{"valid-hostname", (*gatewayv1.Hostname)(ptr("foo.com")), "foo.com", true},
		{"invalid-hostname", (*gatewayv1.Hostname)(ptr("invalid_hostname")), "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := admissionFilterStringForHostname(tc.h)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func ptr[T any](v T) *T {
	return &v
}

func acceptedRouteListenerFilters(rows []AdmissionHostCacheRow, ref *gatewayv1.ParentReference, ns, kind string, namespaceLabels map[string]string) []string {
	accepted, _ := RouteListenerFilters(rows, ref, ns, kind, namespaceLabels, false)
	return accepted
}

func TestBuildAdmissionHostCacheRows(t *testing.T) {
	h1 := gatewayv1.Hostname("foo.com")
	h2 := gatewayv1.Hostname("*.bar.com")
	h3 := gatewayv1.Hostname("invalid_hostname")
	gw := &gatewayv1.Gateway{
		Spec: gatewayv1.GatewaySpec{
			Listeners: []gatewayv1.Listener{
				{Name: "l1", Hostname: &h1},
				{Name: "l2", Hostname: &h2},
				{Name: "l_invalid", Hostname: &h3},
			},
		},
	}
	ls := []gatewayv1.ListenerSet{
		{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "ls1"},
			Spec: gatewayv1.ListenerSetSpec{
				Listeners: []gatewayv1.ListenerEntry{
					{Name: "l3", Hostname: &h1},
					{Name: "l_invalid_ls", Hostname: &h3},
				},
			},
		},
	}

	// test with nil gateway
	assert.Nil(t, BuildAdmissionHostCacheRows(nil, ls))

	rows := BuildAdmissionHostCacheRows(gw, ls)
	require.Len(t, rows, 3) // invalid hostnames should be skipped
	assert.Equal(t, "foo.com", rows[0].Filter)
	assert.Equal(t, "*.bar.com", rows[1].Filter)
	assert.Equal(t, "foo.com", rows[2].Filter)
	assert.True(t, rows[2].FromListenerSet)
	assert.Equal(t, "ns1", rows[2].ListenerSet.Namespace)
}

func TestRouteListenerFiltersAcceptedHostnames(t *testing.T) {
	rows := []AdmissionHostCacheRow{
		{FromListenerSet: false, Section: "l1", Protocol: gatewayv1.HTTPProtocolType, Filter: "foo.com", Acceptance: AcceptanceAccepted},
		{FromListenerSet: true, ListenerSet: types.NamespacedName{Namespace: "ns1", Name: "ls1"}, Section: "l2", Protocol: gatewayv1.HTTPProtocolType, Filter: "bar.com", Acceptance: AcceptanceAccepted},
		{FromListenerSet: true, ListenerSet: types.NamespacedName{Namespace: "ns1", Name: "ls1"}, Section: "l2", Protocol: gatewayv1.HTTPProtocolType, Filter: "bar.com", Acceptance: AcceptanceAccepted}, // duplicate
	}
	gwGroup := gatewayv1.Group(gatewayv1.GroupName)
	gwKind := gatewayv1.Kind("Gateway")
	lsKind := gatewayv1.Kind("ListenerSet")

	refGW := &gatewayv1.ParentReference{Group: &gwGroup, Kind: &gwKind, Name: "gw1"}
	assert.Equal(t, []string{"foo.com"}, acceptedRouteListenerFilters(rows, refGW, "ns1", "HTTPRoute", nil))

	refLS := &gatewayv1.ParentReference{Group: &gwGroup, Kind: &lsKind, Name: "ls1"}
	assert.Equal(t, []string{"bar.com"}, acceptedRouteListenerFilters(rows, refLS, "ns1", "HTTPRoute", nil))

	// test with nil ref
	assert.Nil(t, acceptedRouteListenerFilters(rows, nil, "ns1", "HTTPRoute", nil))

	// test with section name
	secName := gatewayv1.SectionName("l1")
	refGWWithSec := &gatewayv1.ParentReference{Group: &gwGroup, Kind: &gwKind, Name: "gw1", SectionName: &secName}
	assert.Equal(t, []string{"foo.com"}, acceptedRouteListenerFilters(rows, refGWWithSec, "ns1", "HTTPRoute", nil))

	secNameEmpty := gatewayv1.SectionName("")
	refGWWithEmptySec := &gatewayv1.ParentReference{Group: &gwGroup, Kind: &gwKind, Name: "gw1", SectionName: &secNameEmpty}
	assert.Equal(t, []string{"foo.com"}, acceptedRouteListenerFilters(rows, refGWWithEmptySec, "ns1", "HTTPRoute", nil))

	secNameMismatch := gatewayv1.SectionName("nomatch")
	refGWWithSecMismatch := &gatewayv1.ParentReference{Group: &gwGroup, Kind: &gwKind, Name: "gw1", SectionName: &secNameMismatch}
	assert.Empty(t, acceptedRouteListenerFilters(rows, refGWWithSecMismatch, "ns1", "HTTPRoute", nil))

	// test with mismatching listener set name
	refLSMismatch := &gatewayv1.ParentReference{Group: &gwGroup, Kind: &lsKind, Name: "ls2"}
	assert.Empty(t, acceptedRouteListenerFilters(rows, refLSMismatch, "ns1", "HTTPRoute", nil))

	// test with unknown kind
	unknownKind := gatewayv1.Kind("Unknown")
	refUnknown := &gatewayv1.ParentReference{Group: &gwGroup, Kind: &unknownKind, Name: "unknown"}
	assert.Nil(t, acceptedRouteListenerFilters(rows, refUnknown, "ns1", "HTTPRoute", nil))
}

func TestAdmissionFiltersMatchPortAndProtocol(t *testing.T) {
	gw := &gatewayv1.Gateway{Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
		{Name: "http-80", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Hostname: ptr(gatewayv1.Hostname("p80.example.com"))},
		{Name: "http-8080", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Hostname: ptr(gatewayv1.Hostname("p8080.example.com"))},
		{Name: "tls-8443", Port: 8443, Protocol: gatewayv1.TLSProtocolType, Hostname: ptr(gatewayv1.Hostname("tls.example.com"))},
		{Name: "tls-80", Port: 80, Protocol: gatewayv1.TLSProtocolType, Hostname: ptr(gatewayv1.Hostname("tls80.example.com"))},
	}}}
	rows := BuildAdmissionHostCacheRows(gw, nil)
	for i := range rows {
		rows[i].Acceptance = AcceptanceAccepted
	}
	for _, tc := range []struct {
		name    string
		kind    string
		port    *gatewayv1.PortNumber
		section *gatewayv1.SectionName
		want    []string
	}{
		{"http port 80", "HTTPRoute", ptr(gatewayv1.PortNumber(80)), nil, []string{"p80.example.com"}},
		{"grpc without port", "GRPCRoute", nil, nil, []string{"p80.example.com", "p8080.example.com"}},
		{"tls", "TLSRoute", nil, nil, []string{"tls.example.com", "tls80.example.com"}},
		{"port and section both match", "HTTPRoute", ptr(gatewayv1.PortNumber(80)), ptr(gatewayv1.SectionName("http-80")), []string{"p80.example.com"}},
		{"port and section conflict", "HTTPRoute", ptr(gatewayv1.PortNumber(80)), ptr(gatewayv1.SectionName("http-8080")), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := &gatewayv1.ParentReference{Name: "gw", Port: tc.port, SectionName: tc.section}
			assert.Equal(t, tc.want, acceptedRouteListenerFilters(rows, ref, "ns", tc.kind, nil))
		})
	}
}

func TestAdmissionFiltersSupportedKinds(t *testing.T) {
	gw := &gatewayv1.Gateway{
		ObjectMeta: metav1.ObjectMeta{Generation: 1},
		Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{
			{Name: "http", Protocol: gatewayv1.HTTPSProtocolType, Hostname: ptr(gatewayv1.Hostname("http.example.com"))},
			{Name: "grpc", Protocol: gatewayv1.HTTPSProtocolType, Hostname: ptr(gatewayv1.Hostname("grpc.example.com"))},
		}},
		Status: gatewayv1.GatewayStatus{Listeners: []gatewayv1.ListenerStatus{
			{Name: "http", SupportedKinds: []gatewayv1.RouteGroupKind{{Kind: "HTTPRoute"}}, Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}},
			{Name: "grpc", SupportedKinds: []gatewayv1.RouteGroupKind{{Kind: "GRPCRoute"}}, Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}},
		}},
	}
	rows := BuildAdmissionHostCacheRows(gw, nil)
	ref := &gatewayv1.ParentReference{Name: "gw"}
	assert.Equal(t, []string{"grpc.example.com"}, acceptedRouteListenerFilters(rows, ref, "ns", "GRPCRoute", nil))
	assert.Equal(t, []string{"http.example.com"}, acceptedRouteListenerFilters(rows, ref, "ns", "HTTPRoute", nil))
}

func TestAdmissionFiltersAllowedRoutes(t *testing.T) {
	selector := &metav1.LabelSelector{MatchLabels: map[string]string{"team": "network"}}
	all, selected := gatewayv1.NamespacesFromAll, gatewayv1.NamespacesFromSelector
	group := gatewayv1.Group(gatewayv1.GroupName)
	wrongGroup := gatewayv1.Group("")
	cases := []struct {
		name    string
		owner   string
		allowed *gatewayv1.AllowedRoutes
		labels  map[string]string
		want    bool
	}{
		{"default same namespace", "apps", nil, nil, true},
		{"default denies other namespace", "infra", nil, nil, false},
		{"all allows other namespace", "infra", &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &all}}, nil, true},
		{"selector matches", "infra", &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &selected, Selector: selector}}, map[string]string{"team": "network"}, true},
		{"selector does not match", "infra", &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &selected, Selector: selector}}, map[string]string{"team": "other"}, false},
		{"missing selector", "infra", &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &selected}}, map[string]string{}, false},
		{"matching kind", "apps", &gatewayv1.AllowedRoutes{Kinds: []gatewayv1.RouteGroupKind{{Group: &group, Kind: "HTTPRoute"}}}, nil, true},
		{"wrong kind", "apps", &gatewayv1.AllowedRoutes{Kinds: []gatewayv1.RouteGroupKind{{Kind: "GRPCRoute"}}}, nil, false},
		{"wrong group", "apps", &gatewayv1.AllowedRoutes{Kinds: []gatewayv1.RouteGroupKind{{Group: &wrongGroup, Kind: "HTTPRoute"}}}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref := &gatewayv1.ParentReference{Name: "gw", Namespace: ptr(gatewayv1.Namespace(tc.owner))}
			rows := []AdmissionHostCacheRow{{Protocol: gatewayv1.HTTPProtocolType, Filter: "app.example.com", AllowedRoutes: tc.allowed, Acceptance: AcceptanceAccepted}}
			got := acceptedRouteListenerFilters(rows, ref, "apps", "HTTPRoute", tc.labels)
			assert.Equal(t, tc.want, len(got) == 1)
		})
	}
	t.Run("ListenerSet uses its own namespace", func(t *testing.T) {
		kind := gatewayv1.Kind("ListenerSet")
		ref := &gatewayv1.ParentReference{Name: "ls", Kind: &kind, Namespace: ptr(gatewayv1.Namespace("infra"))}
		rows := []AdmissionHostCacheRow{{FromListenerSet: true, ListenerSet: types.NamespacedName{Namespace: "infra", Name: "ls"}, Protocol: gatewayv1.HTTPProtocolType, Filter: "app.example.com", Acceptance: AcceptanceAccepted}}
		assert.Empty(t, acceptedRouteListenerFilters(rows, ref, "apps", "HTTPRoute", nil))
		rows[0].AllowedRoutes = &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &all}}
		assert.Equal(t, []string{"app.example.com"}, acceptedRouteListenerFilters(rows, ref, "apps", "HTTPRoute", nil))
	})
}

func TestListenerSetAdmissionStatus(t *testing.T) {
	accepted := func(status metav1.ConditionStatus, generation int64) metav1.Condition {
		return metav1.Condition{Type: "Accepted", Status: status, ObservedGeneration: generation}
	}
	for _, tc := range []struct {
		name          string
		set, listener []metav1.Condition
		want          AcceptanceState
	}{
		{"accepted", []metav1.Condition{accepted(metav1.ConditionTrue, 2)}, []metav1.Condition{accepted(metav1.ConditionTrue, 2)}, AcceptanceAccepted},
		{"stale set", []metav1.Condition{accepted(metav1.ConditionTrue, 1)}, []metav1.Condition{accepted(metav1.ConditionTrue, 2)}, AcceptancePending},
		{"stale listener", []metav1.Condition{accepted(metav1.ConditionTrue, 2)}, []metav1.Condition{accepted(metav1.ConditionTrue, 1)}, AcceptancePending},
		{"rejected set", []metav1.Condition{accepted(metav1.ConditionFalse, 2)}, nil, AcceptanceRejected},
		{"conflict while set pending", nil, []metav1.Condition{{Type: "Conflicted", Status: metav1.ConditionTrue, ObservedGeneration: 2}}, AcceptanceRejected},
		{"unknown listener", []metav1.Condition{accepted(metav1.ConditionTrue, 2)}, []metav1.Condition{accepted(metav1.ConditionUnknown, 2)}, AcceptancePending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ls := gatewayv1.ListenerSet{ObjectMeta: metav1.ObjectMeta{Name: "ls", Namespace: "ns", Generation: 2}, Spec: gatewayv1.ListenerSetSpec{Listeners: []gatewayv1.ListenerEntry{{Name: "web"}}}, Status: gatewayv1.ListenerSetStatus{Conditions: tc.set, Listeners: []gatewayv1.ListenerEntryStatus{{Name: "web", Conditions: tc.listener}}}}
			rows := BuildAdmissionHostCacheRows(&gatewayv1.Gateway{}, []gatewayv1.ListenerSet{ls})
			require.Len(t, rows, 1)
			assert.Equal(t, tc.want, rows[0].Acceptance)
		})
	}
}

func TestAdmissionRequiresCurrentObservedGeneration(t *testing.T) {
	accepted := []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}}
	rejected := []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionFalse, ObservedGeneration: 1}}
	conflicted := append(append([]metav1.Condition(nil), accepted...), metav1.Condition{Type: "Conflicted", Status: metav1.ConditionTrue, ObservedGeneration: 1})
	assert.Equal(t, AcceptancePending, ConditionAcceptance(accepted, 2, "Accepted"))
	assert.Equal(t, AcceptancePending, ConditionAcceptance(rejected, 2, "Accepted"))
	assert.Equal(t, AcceptancePending, ListenerAcceptance(conflicted, 2))
	assert.Equal(t, AcceptanceAccepted, ConditionAcceptance(accepted, 1, "Accepted"))
	assert.Equal(t, AcceptanceRejected, ConditionAcceptance(rejected, 1, "Accepted"))
	assert.Equal(t, AcceptanceRejected, ListenerAcceptance(conflicted, 1))
	gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Generation: 2}, Spec: gatewayv1.GatewaySpec{Listeners: []gatewayv1.Listener{{Name: "web"}}}, Status: gatewayv1.GatewayStatus{Listeners: []gatewayv1.ListenerStatus{{Name: "web", Conditions: accepted}}}}
	require.Equal(t, AcceptancePending, BuildAdmissionHostCacheRows(gw, nil)[0].Acceptance)
	gw.Status.Listeners[0].Conditions[0].ObservedGeneration = 2
	require.Equal(t, AcceptanceAccepted, BuildAdmissionHostCacheRows(gw, nil)[0].Acceptance)
}

func TestRouteHostnamesMatchingAdmission(t *testing.T) {
	allowed := []string{"*.example.com", "foo.bar.com"}
	tests := []struct {
		hosts   []string
		allowed []string
		want    []string
	}{
		{[]string{"test.example.com"}, allowed, []string{"test.example.com"}},
		{[]string{"foo.bar.com"}, allowed, []string{"foo.bar.com"}},
		{[]string{"baz.com"}, allowed, nil},
		{[]string{"*.example.com"}, allowed, nil},
		{[]string{"*.example.com"}, []string{"foo.bar.com"}, nil},                                 // no match
		{[]string{"test.example.com", "test.example.com"}, allowed, []string{"test.example.com"}}, // duplicate
		{nil, allowed, nil},
		{[]string{"test.example.com"}, nil, nil},
	}
	for _, tc := range tests {
		got := RouteHostnamesMatchingAdmission(tc.allowed, tc.hosts)
		assert.Equal(t, tc.want, got)
	}

}

func TestHostnameMoreSpecific(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"foo.com", "foo.com", false},
		{"foo.com", "*.com", true},
		{"*.com", "foo.com", false},
		{"a.com", "b.com", true},
		{"b.com", "a.com", false},
		{"", "a.com", false},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, HostnameMoreSpecific(tc.a, tc.b), "a: %s, b: %s", tc.a, tc.b)
	}
}

func TestBestMatchingAdmissionFilter(t *testing.T) {
	allowed := []string{"*.example.com", "test.example.com"}
	tests := []struct {
		allowed []string
		rtHost  string
		want    string
		wantOk  bool
	}{
		{allowed, "test.example.com", "test.example.com", true},
		{allowed, "foo.example.com", "*.example.com", true},
		{allowed, "baz.com", "", false},
		{[]string{""}, "", "", false},
		{nil, "foo.com", "", false},
		{allowed, "", "*.example.com", true},
	}
	for _, tc := range tests {
		got, ok := BestMatchingAdmissionFilter(tc.allowed, tc.rtHost)
		assert.Equal(t, tc.wantOk, ok)
		assert.Equal(t, tc.want, got)
	}
}

func TestAdmissionMatchesForRouteHost(t *testing.T) {
	allowed := []string{"*.example.com", "test.example.com", "foo.bar.com"}
	tests := []struct {
		name    string
		allowed []string
		rtHost  string
		want    []string
	}{
		{"exact-match", allowed, "test.example.com", []string{"test.example.com"}},
		{"wildcard-match", allowed, "foo.example.com", []string{"foo.example.com"}},
		{"no-match", allowed, "baz.com", nil},
		{"empty-allowed", nil, "test.example.com", nil},
		{"empty-rtHost", allowed, "", []string{"*.example.com", "test.example.com", "foo.bar.com"}},
		{"duplicate-candidates", []string{"*.example.com", "*.example.com"}, "foo.example.com", []string{"foo.example.com"}},
		{"multiple-candidates", []string{"*.example.com", "*.test.example.com"}, "foo.test.example.com", []string{"foo.test.example.com"}},
		{"both-empty", []string{""}, "", nil},
		{"empty-filter-not-empty-host", []string{""}, "foo.com", []string{"foo.com"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, admissionMatchesForRouteHost(tc.allowed, tc.rtHost))
		})
	}
}
