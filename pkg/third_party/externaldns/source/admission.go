/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

// Portions Copyright 2021-2026 The Kubernetes Authors.

package source

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// AdmissionHostCacheRow is one listener's admission hostname filter for a root Gateway (Gateway
// listeners first in spec order, then each attached ListenerSet's entries in list order).
// FromListenerSet false means Gateway.spec.listeners; true means ListenerSet.spec.listeners for ListenerSet.
type AdmissionHostCacheRow struct {
	FromListenerSet bool
	ListenerSet     types.NamespacedName
	Section         gatewayv1.SectionName
	Filter          string
	Port            gatewayv1.PortNumber
	Protocol        gatewayv1.ProtocolType
	AllowedRoutes   *gatewayv1.AllowedRoutes
	SupportedKinds  []gatewayv1.RouteGroupKind
	Acceptance      AcceptanceState
}

type AcceptanceState uint8

const (
	AcceptancePending AcceptanceState = iota
	AcceptanceAccepted
	AcceptanceRejected
)

// ConditionAcceptance treats an absent, stale, or unknown condition as pending.
func ConditionAcceptance(conditions []metav1.Condition, generation int64, conditionType string) AcceptanceState {
	for _, condition := range conditions {
		if condition.Type != conditionType || condition.ObservedGeneration != generation {
			continue
		}
		switch condition.Status {
		case metav1.ConditionTrue:
			return AcceptanceAccepted
		case metav1.ConditionFalse:
			return AcceptanceRejected
		}
	}
	return AcceptancePending
}

// ListenerAcceptance returns the current listener admission state.
func ListenerAcceptance(conditions []metav1.Condition, generation int64) AcceptanceState {
	for _, condition := range conditions {
		if condition.Type == "Conflicted" && condition.ObservedGeneration == generation && condition.Status == metav1.ConditionTrue {
			return AcceptanceRejected
		}
	}
	return ConditionAcceptance(conditions, generation, "Accepted")
}

func admissionFilterStringForHostname(h *gatewayv1.Hostname) (string, bool) {
	if h == nil {
		return "", true
	}
	s := strings.TrimSpace(string(*h))
	if s == "" {
		return "", true
	}
	if c, ok := GatewayCanonicalHost(s); ok {
		return c, true
	}
	return "", false
}

// BuildAdmissionHostCacheRows returns per-listener rows for gw and listenerSets.
func BuildAdmissionHostCacheRows(gw *gatewayv1.Gateway, listenerSets []gatewayv1.ListenerSet) []AdmissionHostCacheRow {
	if gw == nil {
		return nil
	}
	var out []AdmissionHostCacheRow
	gatewayStatuses := make(map[gatewayv1.SectionName]gatewayv1.ListenerStatus, len(gw.Status.Listeners))
	for _, status := range gw.Status.Listeners {
		gatewayStatuses[status.Name] = status
	}
	for i := range gw.Spec.Listeners {
		l := gw.Spec.Listeners[i]
		f, ok := admissionFilterStringForHostname(l.Hostname)
		if !ok {
			continue
		}
		status := gatewayStatuses[l.Name]
		out = append(out, AdmissionHostCacheRow{Section: l.Name, Filter: f, Port: l.Port, Protocol: l.Protocol, AllowedRoutes: l.AllowedRoutes.DeepCopy(), SupportedKinds: status.SupportedKinds, Acceptance: ListenerAcceptance(status.Conditions, gw.Generation)})
	}
	for lsIdx := range listenerSets {
		out = append(out, ListenerSetAdmissionRows(&listenerSets[lsIdx])...)
	}
	return out
}

// ListenerSetAdmissionRows returns listener admission in spec order.
func ListenerSetAdmissionRows(ls *gatewayv1.ListenerSet) []AdmissionHostCacheRow {
	var out []AdmissionHostCacheRow
	lsNN := types.NamespacedName{Namespace: ls.Namespace, Name: ls.Name}
	setState := ConditionAcceptance(ls.Status.Conditions, ls.Generation, "Accepted")
	statuses := make(map[gatewayv1.SectionName]gatewayv1.ListenerEntryStatus, len(ls.Status.Listeners))
	for _, status := range ls.Status.Listeners {
		statuses[status.Name] = status
	}
	for i := range ls.Spec.Listeners {
		e := &ls.Spec.Listeners[i]
		status := statuses[e.Name]
		listenerState := ListenerAcceptance(status.Conditions, ls.Generation)
		state := AcceptancePending
		if setState == AcceptanceRejected || listenerState == AcceptanceRejected {
			state = AcceptanceRejected
		} else if setState == AcceptanceAccepted && listenerState == AcceptanceAccepted {
			state = AcceptanceAccepted
		}
		f, ok := admissionFilterStringForHostname(e.Hostname)
		if !ok {
			continue
		}
		out = append(out, AdmissionHostCacheRow{
			FromListenerSet: true,
			ListenerSet:     lsNN,
			Section:         e.Name,
			Filter:          f,
			Port:            e.Port,
			Protocol:        e.Protocol,
			AllowedRoutes:   e.AllowedRoutes.DeepCopy(),
			SupportedKinds:  status.SupportedKinds,
			Acceptance:      state,
		})
	}
	return out
}

// parentRefSectionName returns ref.SectionName when set and non-empty; otherwise zero means all sections.
func parentRefSectionName(ref *gatewayv1.ParentReference) gatewayv1.SectionName {
	if ref.SectionName != nil && *ref.SectionName != "" {
		return *ref.SectionName
	}
	return ""
}

type admissionParentMatcher struct {
	ref             *gatewayv1.ParentReference
	section         gatewayv1.SectionName
	fromListenerSet bool
	listenerSet     types.NamespacedName
	ownerNamespace  string
	routeNamespace  string
	routeKind       string
	namespaceLabels map[string]string
}

func newAdmissionParentMatcher(ref *gatewayv1.ParentReference, routeNamespace, routeKind string, namespaceLabels map[string]string) (admissionParentMatcher, bool) {
	matcher := admissionParentMatcher{
		ref:             ref,
		routeNamespace:  routeNamespace,
		routeKind:       routeKind,
		namespaceLabels: namespaceLabels,
	}
	if ref == nil {
		return matcher, false
	}
	matcher.section = parentRefSectionName(ref)
	if gwNN, ok := GatewayNamespacedNameFromParentRef(ref, routeNamespace); ok {
		matcher.ownerNamespace = gwNN.Namespace
		return matcher, true
	}
	if lsNN, ok := ListenerSetNamespacedNameFromParentRef(ref, routeNamespace); ok {
		matcher.ownerNamespace = lsNN.Namespace
		matcher.listenerSet = lsNN
		matcher.fromListenerSet = true
		return matcher, true
	}
	return matcher, false
}

func (m admissionParentMatcher) rowBelongsToParent(row AdmissionHostCacheRow) bool {
	if row.FromListenerSet != m.fromListenerSet {
		return false
	}
	if m.fromListenerSet && row.ListenerSet != m.listenerSet {
		return false
	}
	return m.section == "" || row.Section == m.section
}

func (m admissionParentMatcher) matches(row AdmissionHostCacheRow) bool {
	return m.rowBelongsToParent(row) && listenerMatchesRoute(row, m.ref, m.ownerNamespace, m.routeNamespace, m.routeKind, m.namespaceLabels)
}

func (m admissionParentMatcher) needsNamespaceLabels(row AdmissionHostCacheRow) bool {
	return m.rowBelongsToParent(row) &&
		listenerRouteProtocolMatches(row, m.ref, m.routeKind) &&
		routeUsesNamespaceSelector(row, m.routeKind)
}

// AdmissionParentNeedsNamespaceLabels reports whether a listener row for ref
// uses a namespace selector that must be evaluated for routeKind.
func AdmissionParentNeedsNamespaceLabels(rows []AdmissionHostCacheRow, ref *gatewayv1.ParentReference, routeNamespace, routeKind string) bool {
	matcher, ok := newAdmissionParentMatcher(ref, routeNamespace, routeKind, nil)
	if !ok {
		return false
	}
	for _, row := range rows {
		if matcher.needsNamespaceLabels(row) {
			return true
		}
	}
	return false
}

// RouteListenerFilters splits matching hostnames by admission state. A pending
// parent or Gateway defers every matching listener except rejected ones.
func RouteListenerFilters(rows []AdmissionHostCacheRow, ref *gatewayv1.ParentReference, routeNamespace, routeKind string, namespaceLabels map[string]string, parentPending bool) (accepted, pending []string) {
	matcher, ok := newAdmissionParentMatcher(ref, routeNamespace, routeKind, namespaceLabels)
	if !ok {
		return nil, nil
	}
	acceptedSeen, pendingSeen := make(map[string]struct{}), make(map[string]struct{})
	for _, row := range rows {
		if row.Acceptance == AcceptanceRejected || !matcher.matches(row) {
			continue
		}
		if parentPending || row.Acceptance == AcceptancePending {
			pending = appendAdmissionHostnameFilterString(row.Filter, pendingSeen, pending)
		} else {
			accepted = appendAdmissionHostnameFilterString(row.Filter, acceptedSeen, accepted)
		}
	}
	return accepted, pending
}

// listenerMatchesRoute follows external-dns gateway.go's protocol and parentRef port checks.
func listenerMatchesRoute(row AdmissionHostCacheRow, ref *gatewayv1.ParentReference, ownerNamespace, routeNamespace, kind string, namespaceLabels map[string]string) bool {
	return listenerRouteProtocolMatches(row, ref, kind) && routeAllowed(row, ownerNamespace, routeNamespace, kind, namespaceLabels)
}

func listenerRouteProtocolMatches(row AdmissionHostCacheRow, ref *gatewayv1.ParentReference, kind string) bool {
	if !routeKindAllowed(row.SupportedKinds, kind) {
		return false
	}
	if ref.Port != nil && *ref.Port != row.Port {
		return false
	}
	var protocol gatewayv1.ProtocolType
	switch kind {
	case "HTTPRoute", "GRPCRoute":
		protocol = gatewayv1.HTTPProtocolType
	case "TLSRoute":
		protocol = gatewayv1.TLSProtocolType
	default:
		return false
	}
	if !gwProtocolMatches(protocol, row.Protocol) {
		return false
	}
	return true
}

// routeAllowed is adapted from upstream external-dns gateway.go routeIsAllowed.
func routeAllowed(row AdmissionHostCacheRow, ownerNamespace, routeNamespace, kind string, namespaceLabels map[string]string) bool {
	allow := row.AllowedRoutes
	from := gatewayv1.NamespacesFromSame
	if allow != nil && allow.Namespaces != nil && allow.Namespaces.From != nil {
		from = *allow.Namespaces.From
	}
	switch from {
	case gatewayv1.NamespacesFromSame:
		if ownerNamespace != routeNamespace {
			return false
		}
	case gatewayv1.NamespacesFromAll:
	case gatewayv1.NamespacesFromSelector:
		if namespaceLabels == nil || allow.Namespaces.Selector == nil {
			return false
		}
		selector, err := metav1.LabelSelectorAsSelector(allow.Namespaces.Selector)
		if err != nil || !selector.Matches(labels.Set(namespaceLabels)) {
			return false
		}
	default:
		return false
	}
	return allow == nil || routeKindAllowed(allow.Kinds, kind)
}

func routeUsesNamespaceSelector(row AdmissionHostCacheRow, kind string) bool {
	allow := row.AllowedRoutes
	if allow == nil || allow.Namespaces == nil || allow.Namespaces.From == nil || *allow.Namespaces.From != gatewayv1.NamespacesFromSelector || allow.Namespaces.Selector == nil {
		return false
	}
	return routeKindAllowed(allow.Kinds, kind)
}

func routeKindAllowed(kinds []gatewayv1.RouteGroupKind, kind string) bool {
	if len(kinds) == 0 {
		return true
	}
	for _, k := range kinds {
		if string(k.Kind) == kind && (k.Group == nil || string(*k.Group) == gatewayv1.GroupName) {
			return true
		}
	}
	return false
}

// gwProtocolMatches is adapted from upstream external-dns/source/gateway.go.
func gwProtocolMatches(a, b gatewayv1.ProtocolType) bool {
	if a == gatewayv1.HTTPSProtocolType {
		a = gatewayv1.HTTPProtocolType
	}
	if b == gatewayv1.HTTPSProtocolType {
		b = gatewayv1.HTTPProtocolType
	}
	if a == gatewayv1.TCPProtocolType && b == gatewayv1.TLSProtocolType {
		b = gatewayv1.TCPProtocolType
	}
	return a == b
}

func appendAdmissionHostnameFilterString(s string, seen map[string]struct{}, out []string) []string {
	if _, ok := seen[s]; ok {
		return out
	}
	seen[s] = struct{}{}
	return append(out, s)
}

// RouteHostnamesMatchingAdmission maps raw route hosts to admitted DNS names via GwMatchingHost.
func RouteHostnamesMatchingAdmission(allowed, rawRouteHostnames []string) []string {
	if len(allowed) == 0 || len(rawRouteHostnames) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	for _, rtHost := range rawRouteHostnames {
		for _, best := range admissionMatchesForRouteHost(allowed, rtHost) {
			if strings.HasPrefix(best, "*.") {
				continue
			}
			if _, ok := seen[best]; ok {
				continue
			}
			seen[best] = struct{}{}
			out = append(out, best)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return normalizeHostnamesList(out)
}

// admissionMatchesForRouteHost returns allowed canonical hosts for one route hostname token.
func admissionMatchesForRouteHost(allowed []string, rtHost string) []string {
	seen := make(map[string]struct{})
	var candidates []string
	for _, f := range allowed {
		if f == "" && rtHost == "" {
			continue
		}
		h, ok := GwMatchingHost(f, rtHost)
		if !ok || h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		candidates = append(candidates, h)
	}
	if len(candidates) <= 1 {
		return candidates
	}
	if rtHost == "" {
		return candidates
	}
	best := candidates[0]
	for i := 1; i < len(candidates); i++ {
		if hostnameMoreSpecific(candidates[i], best) {
			best = candidates[i]
		}
	}
	return []string{best}
}

// HostnameMoreSpecific reports whether a should be preferred over b for DNS admission tie-breaking.
func HostnameMoreSpecific(a, b string) bool {
	return hostnameMoreSpecific(a, b)
}

func hostnameMoreSpecific(a, b string) bool {
	if a == b {
		return false
	}
	ra, rb := hostnameSpecificityRank(a), hostnameSpecificityRank(b)
	if ra != rb {
		return ra > rb
	}
	return a < b
}

// BestMatchingAdmissionFilter returns the winning filter for rtHost via GwMatchingHost; (_, false) if none.
func BestMatchingAdmissionFilter(allowed []string, rtHost string) (string, bool) {
	type cand struct {
		f  string
		ch string
	}
	seen := make(map[string]struct{})
	var cands []cand
	for _, f := range allowed {
		if f == "" && rtHost == "" {
			continue
		}
		ch, ok := GwMatchingHost(f, rtHost)
		if !ok || ch == "" {
			continue
		}
		key := f + "\x00" + ch
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		cands = append(cands, cand{f: f, ch: ch})
	}
	if len(cands) == 0 {
		return "", false
	}
	if rtHost == "" {
		return cands[0].f, true
	}
	best := cands[0]
	for i := 1; i < len(cands); i++ {
		c := cands[i]
		if hostnameMoreSpecific(c.ch, best.ch) {
			best = c
		} else if c.ch == best.ch && hostnameMoreSpecific(c.f, best.f) {
			best = c
		}
	}
	return best.f, true
}

func hostnameSpecificityRank(h string) int {
	if h == "" {
		return -1
	}
	labels := strings.Count(h, ".") + 1
	r := labels * 4
	if strings.HasPrefix(h, "*.") {
		r -= 2
	}
	return r
}
