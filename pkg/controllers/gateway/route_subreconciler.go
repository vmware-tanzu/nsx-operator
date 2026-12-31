/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
	extdns "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/endpoint"
	extdnssrc "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/source"
)

const (
	routeParentGatewayIndex        = "routeParentGateway" // Route -> Gateway parent index
	ipCacheStartupWarmRequeueAfter = 2 * time.Second      // Route DNS requeue until ipCache warm
)

type routeDNSAction uint8

const (
	routeDNSApply routeDNSAction = iota
	routeDNSApplyAndRetry
	routeDNSNoopAndRetry // The Gateway snapshot is unverified; leave existing records untouched.
)

type routeReconciler interface {
	resyncRouteDNS(ctx context.Context, gwNN types.NamespacedName, lsList []gatewayv1.ListenerSet) error
	registerWatcher(mgr ctrl.Manager, opts controller.Options, listenerSetEnabled bool) error
	getKind() string
	fetchExistingOwnerNNSet(ctx context.Context, c client.Client) (sets.Set[types.NamespacedName], error)
	enqueueRoute(ctx context.Context, nn types.NamespacedName) error
	setRouteIndexField(mgr ctrl.Manager, listenerSetEnabled bool) error
}

func (r *genericRouteReconciler[PT, T, PI]) routeParentGatewayIndexFunc(obj client.Object) []string {
	route, ok := r.convertToRouteObject(obj)
	if !ok {
		return nil
	}
	parents := parentGatewaysFromParentRefs(route.GetNamespace(), route.GetParentRefs())
	if len(parents) == 0 {
		return nil
	}
	keys := make([]string, len(parents))
	for i, p := range parents {
		keys[i] = p.String()
	}
	return keys
}

func (r *genericRouteReconciler[PT, T, PI]) routeParentListenerSetIndexFunc(obj client.Object) []string {
	route, ok := r.convertToRouteObject(obj)
	if !ok {
		return nil
	}
	ns := route.GetNamespace()
	var seen []string
	for _, ref := range route.GetParentRefs() {
		if lsNN, ok := extdnssrc.ListenerSetNamespacedNameFromParentRef(&ref, ns); ok {
			seen = append(seen, lsNN.String())
		}
	}
	if len(seen) == 0 {
		return nil
	}
	slices.Sort(seen)
	return slices.Compact(seen)
}

// genericRouteReconciler implements reconcile.Reconciler for one Route kind (HTTP/GRPC/TLS) using objCreator PT.
type genericRouteReconciler[PT RouteObject[T], T any, PI Object[T]] struct {
	client                 client.Client
	apiReader              client.Reader
	dns                    dns.DNSRecordProvider
	ipCache                *gatewayIPCache
	ipCacheWarmedOnStartup *atomic.Bool
	kind                   string
	objCreator             func(*T) PT
	statusUpdater          StatusUpdater
	resyncCh               chan event.TypedGenericEvent[*T]
	newList                func() client.ObjectList
}

// Reconcile upserts or deletes DNS store rows for one Route; returns ctrl.Result, err.
func (r *genericRouteReconciler[PT, T, PI]) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	wrapper := r.objCreator(nil)
	routeKey := req.NamespacedName.String()
	route := wrapper.GetObject()

	if err := r.client.Get(ctx, req.NamespacedName, route); err != nil {
		if apierrors.IsNotFound(err) { // Route gone: drop DNS owner rows
			if r.apiReader != nil {
				if readErr := r.apiReader.Get(ctx, req.NamespacedName, route); readErr == nil || !apierrors.IsNotFound(readErr) {
					return common.ResultRequeueAfter10sec, nil
				}
			}
			if _, derr := r.dns.DeleteRecordByOwnerNN(ctx, r.kind, req.Namespace, req.Name); derr != nil {
				log.Error(derr, "failed to delete DNS records for route", "route", routeKey)
				return common.RequeueResultFromReconcileError(derr), nil
			}
			return common.ResultNormal, nil
		}
		log.Error(err, "failed to get route", "route", routeKey)
		return common.ResultRequeueAfter10sec, nil
	}

	if !r.ipCacheWarmedOnStartup.Load() { // wait for Gateway ipCache warm
		log.Debug("Deferring Route DNS reconcile until Gateway ipCache startup warm completes", "Route", req.NamespacedName)
		return ctrl.Result{RequeueAfter: ipCacheStartupWarmRequeueAfter}, nil
	}

	observedGeneration := route.GetGeneration()
	batch, hostnameCondition, action, err := r.buildRouteDNSMergedEndpoints(ctx, wrapper)
	if action == routeDNSNoopAndRetry {
		return common.ResultRequeueAfter10sec, nil
	}
	apply := func() error {
		if batch == nil {
			_, err := r.dns.DeleteRecordByOwnerNN(ctx, r.kind, req.Namespace, req.Name)
			return err
		}
		_, err := r.dns.CreateOrUpdateRecords(ctx, batch)
		return err
	}
	if err != nil {
		var zoneValErr *dns.DNSZoneValidationError
		if errors.As(err, &zoneValErr) {
			r.statusUpdater.UpdateFail(ctx, route, err, "DNS record validation failed by the allowed DNS zones", nil)
			log.Error(err, "Route failed DNS zone validation, cleaning up records outside allowed zones", "Route", req.NamespacedName)
			if statusErr := r.updateRouteConditions(ctx, req.NamespacedName, observedGeneration, err, hostnameCondition, true); statusErr != nil {
				log.Error(statusErr, "failed to update Route with DNSRecordReady condition", "route", routeKey)
				return common.ResultRequeueAfter10sec, nil
			}
			if applyErr := apply(); applyErr != nil {
				log.Error(applyErr, "Failed to apply records after zone validation", "route", routeKey)
				return common.RequeueResultFromReconcileError(applyErr), nil
			}
			if action == routeDNSApplyAndRetry {
				return common.ResultRequeueAfter10sec, nil
			}
			return common.ResultNormal, nil
		}
		r.statusUpdater.UpdateFail(ctx, route, err, "DNS record reconcile failed", nil)
		log.Error(err, "failed to build endpoints for Route", "route", routeKey)
		if statusErr := r.updateRouteConditions(ctx, req.NamespacedName, observedGeneration, err, hostnameCondition, true); statusErr != nil {
			log.Error(statusErr, "failed to update Route with DNSRecordReady condition", "route", routeKey)
			return common.ResultRequeueAfter10sec, nil
		}
		return common.ResultRequeueAfter10sec, nil
	}

	opErr := apply()
	if action == routeDNSApply || opErr != nil || batch == nil {
		if action == routeDNSApplyAndRetry {
			hostnameCondition = nil
		}
		if statusErr := r.updateRouteConditions(ctx, req.NamespacedName, observedGeneration, opErr, hostnameCondition, batch != nil); statusErr != nil {
			log.Error(statusErr, "failed to update Route status conditions", "route", routeKey)
			return common.ResultRequeueAfter10sec, nil
		}
	}
	if opErr != nil {
		if batch != nil && action == routeDNSApply {
			r.statusUpdater.UpdateFail(ctx, route, opErr, "DNS record reconcile failed", nil)
		}
		log.Error(opErr, "DNS record reconcile failed", "route", routeKey)
		return common.RequeueResultFromReconcileError(opErr), nil
	}
	if action == routeDNSApplyAndRetry {
		return common.ResultRequeueAfter10sec, nil
	}
	if batch != nil {
		r.statusUpdater.UpdateSuccess(ctx, route, nil)
	}
	return common.ResultNormal, nil
}

// buildRouteDNSMergedEndpoints builds owner-scoped Route DNS rows (Gateway or ListenerSet→root Gateway, same rules as aggregation).
func (r *genericRouteReconciler[PT, T, PI]) buildRouteDNSMergedEndpoints(ctx context.Context, route PT) (*dns.AggregatedDNSEndpoints, *metav1.Condition, routeDNSAction, error) {
	owner := route.GetResourceRef()
	if owner == nil {
		return nil, nil, routeDNSApply, nil
	}
	var parents []resolvedRouteParent
	entries := make(map[types.NamespacedName]*gatewayDNSCacheEntry)
	admissionStates := routeAdmissionStates(route.GetNamespace(), route.GetObjectMeta().Generation, route.GetRouteParentStatus())
	gateways := make(map[types.NamespacedName]*gatewayv1.Gateway)
	listenerSets := make(map[types.NamespacedName]*gatewayv1.ListenerSet)
	for _, ref := range route.GetParentRefs() {
		gwNN, direct := extdnssrc.GatewayNamespacedNameFromParentRef(&ref, route.GetNamespace())
		var lsNN types.NamespacedName
		if !direct {
			var ok bool
			lsNN, ok = extdnssrc.ListenerSetNamespacedNameFromParentRef(&ref, route.GetNamespace())
			if !ok {
				continue
			}
			ls, seen := listenerSets[lsNN]
			if !seen {
				ls = &gatewayv1.ListenerSet{}
				if err := r.client.Get(ctx, lsNN, ls); err != nil {
					if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
						return nil, nil, routeDNSApply, err
					}
					ls = nil
				}
				listenerSets[lsNN] = ls
			}
			if ls == nil || !ls.DeletionTimestamp.IsZero() || len(ls.Spec.Listeners) == 0 {
				continue
			}
			parent := findParentGatewayFromListenerSet(ls)
			if parent == nil {
				continue
			}
			gwNN = *parent
		}
		gw, seen := gateways[gwNN]
		if !seen {
			gw = &gatewayv1.Gateway{}
			if err := r.client.Get(ctx, gwNN, gw); err != nil {
				if apierrors.IsNotFound(err) {
					gateways[gwNN] = nil
					continue
				}
				return nil, nil, routeDNSApply, err
			}
			gateways[gwNN] = gw
		}
		if gw == nil {
			continue
		}
		if cachedEntry, cached := r.ipCache.get(gwNN); cached && !gatewayDNSCacheEntryMatchesSnapshot(cachedEntry, gw) {
			if r.apiReader == nil {
				log.Error(errors.New("API reader is unavailable"), "Cannot verify Gateway snapshot against DNS cache", "Gateway", gwNN)
				return nil, nil, routeDNSNoopAndRetry, nil
			}
			latest := &gatewayv1.Gateway{}
			if err := r.apiReader.Get(ctx, gwNN, latest); err != nil {
				if apierrors.IsNotFound(err) {
					gateways[gwNN] = nil
					continue
				}
				log.Error(err, "Cannot verify Gateway snapshot against DNS cache", "Gateway", gwNN)
				return nil, nil, routeDNSNoopAndRetry, nil
			}
			gw = latest
			gateways[gwNN] = gw
		}
		if !gw.DeletionTimestamp.IsZero() || isGatewayOwnedByService(gw) {
			continue
		}
		if !filteredGatewayClasses.Has(string(gw.Spec.GatewayClassName)) || gatewayDNSIgnored(gw) {
			continue
		}
		programmedState := gatewayProgrammedAcceptance(gw)
		gatewayProgrammed := programmedState == extdnssrc.AcceptanceAccepted
		gatewayPending := programmedState == extdnssrc.AcceptancePending
		if !gatewayProgrammed && !gatewayPending {
			continue
		}
		if gatewayProgrammed && !hasUsableGatewayIP(gw) {
			continue
		}
		key, _ := routeParentKeyForRef(route.GetNamespace(), &ref)
		state := admissionStates[key]
		if state == extdnssrc.AcceptanceRejected {
			continue
		}
		if _, cached := entries[gwNN]; !cached {
			entry, ok := r.ipCache.get(gwNN)
			if !ok {
				entry = gatewayCacheEntry(gw, nil)
				entry.Pending = true
			} else if !gatewayDNSCacheEntryMatchesSnapshot(entry, gw) {
				cachedIPs := slices.Clone(entry.IPs)
				currentIPs := ipsToTargets(collectIPsFromGateway(gw))
				slices.Sort(cachedIPs)
				slices.Sort(currentIPs)
				ipsChanged := !slices.Equal(cachedIPs, currentIPs)
				entry = gatewayCacheEntry(gw, nil)
				entry.Pending = gatewayPending || ipsChanged
			}
			entries[gwNN] = entry
		}
		entry := entries[gwNN]
		rows := entry.AdmissionRows
		if !direct {
			// Evaluate the live ListenerSet snapshot so a stale cached sibling cannot
			// defer an unchanged listener referenced by this Route.
			rows = extdnssrc.ListenerSetAdmissionRows(listenerSets[lsNN])
		}
		parents = append(parents, resolvedRouteParent{ref: ref, gateway: gwNN, rows: rows, ips: entry.IPs, pending: entry.Pending || state == extdnssrc.AcceptancePending})
	}
	rows, _, admission, err := r.buildRouteDNSEndpointsForAggregation(ctx, route.GetNamespace(), owner, parents, route.GetObjectMeta(), route.GetSpecHostnames())
	var batch *dns.AggregatedDNSEndpoints
	if len(rows) > 0 {
		batch = dns.NewOwnerScopedAggregatedRouteDNS(owner, rows)
	}
	return batch, buildRouteHostnameAcceptedCondition(admission), admission.action, err
}

// updateRouteConditions updates HostnameAccepted and reports DNS readiness only for
// generated records or an operation failure. Conditions refer to the generation
// processed by this reconcile, even if the Route changes before the status write.
// Successful empty batches remove DNSRecordReady.
func (r *genericRouteReconciler[PT, T, PI]) updateRouteConditions(ctx context.Context, routeKey types.NamespacedName, observedGeneration int64, condErr error, hostnameCondition *metav1.Condition, hasDNSRecords bool) error {
	dnsConditionEnabled := namespaceNetworkInfoExists(ctx, r.client, routeKey.Namespace)
	if !dnsConditionEnabled && hostnameCondition == nil {
		log.Info("No NetworkInfo found in route namespace; skipping DNSRecordReady status update", "Route", routeKey)
		return nil
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		creator := r.objCreator(nil)
		route := creator.GetObject()
		if getErr := r.client.Get(ctx, routeKey, route); getErr != nil {
			return client.IgnoreNotFound(getErr)
		}

		parents := creator.GetRouteParentStatus()
		conditions := make([]metav1.Condition, 0, 2)
		hostnameRejected := hostnameCondition != nil && hostnameCondition.Status == metav1.ConditionFalse
		dnsConditionRequired := !hostnameRejected && (hasDNSRecords || condErr != nil)
		if dnsConditionEnabled && dnsConditionRequired {
			dnsCondition := buildDNSRecordReadyCondition(condErr)
			dnsCondition.ObservedGeneration = observedGeneration
			conditions = append(conditions, dnsCondition)
		}
		if hostnameCondition != nil {
			hostnameCond := *hostnameCondition
			hostnameCond.ObservedGeneration = observedGeneration
			conditions = append(conditions, hostnameCond)
		}

		for i := range parents {
			if parents[i].ControllerName == nsxOperatorGatewayDNSController {
				changed := false
				if !dnsConditionRequired {
					changed = meta.RemoveStatusCondition(&parents[i].Conditions, conditionTypeDNSRecordReady) || changed
				}
				for _, condition := range conditions {
					changed = meta.SetStatusCondition(&parents[i].Conditions, condition) || changed
				}
				if changed {
					return r.client.Status().Update(ctx, route)
				}
				return nil
			}
		}

		parents = append(parents, gatewayv1.RouteParentStatus{
			ControllerName: nsxOperatorGatewayDNSController,
			ParentRef:      networkInfoParentRef(routeKey.Namespace),
			Conditions:     conditions,
		})
		creator.SetRouteParentStatus(parents)
		return r.client.Status().Update(ctx, route)
	})
}

// namespaceNetworkInfoExists reports whether the NetworkInfo CR for ns exists.
// The namespace controller always creates it with Name == Namespace.
func namespaceNetworkInfoExists(ctx context.Context, c client.Client, ns string) bool {
	ni := &v1alpha1.NetworkInfo{}
	err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: ns}, ni)
	if err == nil {
		return true
	}
	if !apierrors.IsNotFound(err) {
		log.Error(err, "Failed to get NetworkInfo for namespace", "Namespace", ns)
	}
	return false
}

// networkInfoParentRef builds a ParentReference for the namespace's NetworkInfo CR.
// Name == Namespace by convention (set by the namespace controller).
func networkInfoParentRef(ns string) gatewayv1.ParentReference {
	group := gatewayv1.Group(v1alpha1.GroupVersion.Group)
	kind := gatewayv1.Kind("NetworkInfo")
	namespace := gatewayv1.Namespace(ns)
	return gatewayv1.ParentReference{
		Group:     &group,
		Kind:      &kind,
		Name:      gatewayv1.ObjectName(ns),
		Namespace: &namespace,
	}
}

func newRouteReconciler[PT RouteObject[T], T any, PI Object[T]](
	r *GatewayReconciler,
	kind string,
	objCreator func(*T) PT,
	newList func() client.ObjectList,
) *genericRouteReconciler[PT, T, PI] {
	gr := &genericRouteReconciler[PT, T, PI]{
		client:                 r.Client,
		apiReader:              r.APIReader,
		dns:                    r.DNS,
		ipCache:                r.ipCache,
		ipCacheWarmedOnStartup: &r.ipCacheWarmedOnStartup,
		kind:                   kind,
		objCreator:             objCreator,
		resyncCh:               make(chan event.TypedGenericEvent[*T], 256),
		newList:                newList,
	}
	if svc, ok := r.DNS.(*dns.DNSRecordService); ok && svc != nil && svc.NSXConfig != nil {
		updater := common.NewStatusUpdater(
			r.Client,
			svc.NSXConfig,
			r.Recorder,
			common.MetricResTypeGateway,
			"ProjectDnsRecord",
			kind,
		)
		gr.statusUpdater = &updater
	} else {
		gr.statusUpdater = r.StatusUpdater
	}
	return gr
}

func (r *genericRouteReconciler[PT, T, PI]) setRouteIndexField(mgr ctrl.Manager, listenerSetEnabled bool) error {
	var obj = r.objCreator(nil).GetObject()
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), obj, routeParentGatewayIndex, r.routeParentGatewayIndexFunc); err != nil {
		log.Error(err, "Failed to register Route cache indexer", "controller", "Gateway", "type", r.kind)
		return err
	}
	if listenerSetEnabled {
		if err := mgr.GetFieldIndexer().IndexField(context.TODO(), obj, routeParentListenerSetIndex, r.routeParentListenerSetIndexFunc); err != nil {
			log.Error(err, "Failed to register Route ListenerSet cache indexer", "controller", "Gateway", "type", r.kind)
			return err
		}
	}
	return nil
}

func (r *genericRouteReconciler[PT, T, PI]) routeDNSRequestsForListenerSet(ctx context.Context, key string) ([]reconcile.Request, error) {
	list := r.newList()
	if err := r.client.List(ctx, list, client.MatchingFields{routeParentListenerSetIndex: key}); err != nil {
		return nil, err
	}
	return reconcileRequestsFromRouteList(list), nil
}

// resolvedRouteParent holds the admission state for one Route parent reference.
type resolvedRouteParent struct {
	ref     gatewayv1.ParentReference
	gateway types.NamespacedName
	rows    []extdnssrc.AdmissionHostCacheRow
	ips     extdns.Targets
	pending bool
}

type routeHostnameAdmissionResult struct {
	action                         routeDNSAction
	hasUsableAcceptedParentGateway bool
	unsupportedWildcard            bool
	missingAddress                 bool
	hasDNSEndpoints                bool
}

// buildRouteHostnameAcceptedCondition accepts the Route when at least one hostname
// can generate a concrete DNS endpoint through a usable parent listener. Zone
// authorization, apex restrictions, and infrastructure failures are reported by DNSRecordReady.
func buildRouteHostnameAcceptedCondition(result routeHostnameAdmissionResult) *metav1.Condition {
	status := metav1.ConditionFalse
	reason := reasonFQDNsNotMatchParentListener
	message := "No Route FQDN matches a hostname configured on its parent listeners."
	switch {
	case result.hasDNSEndpoints:
		status = metav1.ConditionTrue
		reason = reasonDNSHostnamesAccepted
		message = "At least one Route hostname matches a usable parent listener and is supported for DNS record generation."
	case !result.hasUsableAcceptedParentGateway || result.missingAddress:
		reason = reasonNoValidParentGateways
		message = messageNoValidParentGateways
	case result.unsupportedWildcard:
		reason = reasonWildcardDNSNameUnsupported
		message = "Wildcard Route hostnames are not supported for NSX DNS record generation."
	}
	return &metav1.Condition{
		Type:               conditionTypeHostnameAccepted,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	}
}

type routeDNSCandidate struct {
	nn       types.NamespacedName
	ips      extdns.Targets
	accepted []string
	pending  []string
}

func routeDNSEndpointsForCandidates(h string, candidates []routeDNSCandidate) ([]*extdns.Endpoint, bool) {
	wildcardDNSName := strings.HasPrefix(h, "*.")
	var matches []parentGatewayMatch
	listenerMatched := false
	for _, candidate := range candidates {
		f, ok := extdnssrc.BestMatchingAdmissionFilter(candidate.accepted, h)
		if !ok {
			continue
		}
		listenerMatched = true
		if wildcardDNSName || len(candidate.ips) == 0 {
			continue
		}
		matches = append(matches, parentGatewayMatch{nn: candidate.nn, filter: f, ips: candidate.ips})
	}
	if len(matches) == 0 {
		return nil, listenerMatched
	}

	refF := matches[0].filter
	allSame := true
	for _, m := range matches[1:] {
		if m.filter != refF {
			allSame = false
			break
		}
	}
	var label string
	var targets extdns.Targets
	if len(matches) >= 2 && allSame {
		keys := make([]string, len(matches))
		for i := range matches {
			keys[i] = matches[i].nn.String()
		}
		slices.Sort(keys)
		keys = slices.Compact(keys)
		label = strings.Join(keys, ",")
		targets = matches[0].ips
		for _, m := range matches[1:] {
			targets = mergeTargetsUnion(targets, m.ips)
		}
	} else {
		best := matches[0]
		for _, m := range matches[1:] {
			if extdnssrc.HostnameMoreSpecific(m.filter, best.filter) {
				best = m
			} else if !extdnssrc.HostnameMoreSpecific(best.filter, m.filter) && m.nn.String() < best.nn.String() {
				best = m
			}
		}
		label = best.nn.String()
		targets = best.ips
	}
	return buildEndpoints([]string{h}, targets, label), listenerMatched
}

// buildRouteDNSEndpointsForAggregation builds validated EndpointRows for a Route (hostnames → endpoints → ValidateEndpointsByZone).
func (r *genericRouteReconciler[PT, T, PI]) buildRouteDNSEndpointsForAggregation(ctx context.Context, routeNS string, owner *dns.ResourceRef, parents []resolvedRouteParent,
	objMeta *metav1.ObjectMeta,
	specHostnames []gatewayv1.Hostname) ([]dns.EndpointRow, map[string]string, routeHostnameAdmissionResult, error) {
	admission := routeHostnameAdmissionResult{}
	if len(parents) == 0 {
		return nil, nil, admission, nil
	}

	desiredHostnames := extdnssrc.RouteHostnames(objMeta, extdnssrc.RouteSpecHostnames(specHostnames), false)
	hostnameInferenceAllowed := len(desiredHostnames) == 0 && extdnssrc.RouteHostnameInferenceAllowed(objMeta.GetAnnotations())
	needsNamespaceLabels := false
	if len(desiredHostnames) > 0 || hostnameInferenceAllowed {
		for _, parent := range parents {
			if extdnssrc.AdmissionParentNeedsNamespaceLabels(parent.rows, &parent.ref, routeNS, r.kind) {
				needsNamespaceLabels = true
				break
			}
		}
	}
	var namespaceLabels map[string]string
	if needsNamespaceLabels {
		ns := &corev1.Namespace{}
		if err := r.client.Get(ctx, types.NamespacedName{Name: routeNS}, ns); err != nil {
			return nil, nil, admission, fmt.Errorf("getting Route namespace %s for listener selector: %w", routeNS, err)
		}
		namespaceLabels = ns.Labels
		if namespaceLabels == nil {
			namespaceLabels = map[string]string{}
		}
	}

	inferredSet := sets.New[string]()
	var candidates []routeDNSCandidate
	for _, parent := range parents {
		candidate := routeDNSCandidate{nn: parent.gateway, ips: parent.ips}
		candidate.accepted, candidate.pending = extdnssrc.RouteListenerFilters(parent.rows, &parent.ref, routeNS, r.kind, namespaceLabels, parent.pending)
		if !parent.pending && len(parent.ips) > 0 {
			admission.hasUsableAcceptedParentGateway = true
		}
		if hostnameInferenceAllowed {
			inferredSet.Insert(extdnssrc.RouteHostnamesMatchingAdmission(candidate.accepted, []string{""})...)
		}
		candidates = append(candidates, candidate)
	}
	if hostnameInferenceAllowed {
		desiredHostnames = sets.List(inferredSet)
	}
	pendingAdmission := false
	for _, candidate := range candidates {
		if hostnameInferenceAllowed && len(extdnssrc.RouteHostnamesMatchingAdmission(candidate.pending, []string{""})) > 0 {
			pendingAdmission = true
		}
		for _, host := range desiredHostnames {
			// Wildcard Route hostnames do not create DNS records. Waiting for their
			// listener admission would retain stale Route DNS without a possible
			// hostname to protect.
			if strings.HasPrefix(host, "*.") {
				continue
			}
			if _, matches := extdnssrc.BestMatchingAdmissionFilter(candidate.pending, host); matches {
				pendingAdmission = true
			}
		}
	}
	if pendingAdmission {
		admission.action = routeDNSApplyAndRetry
	}
	if len(desiredHostnames) == 0 {
		return nil, nil, admission, nil
	}

	var eps []*extdns.Endpoint
	for _, h := range desiredHostnames {
		hostnameEndpoints, listenerMatched := routeDNSEndpointsForCandidates(h, candidates)
		eps = append(eps, hostnameEndpoints...)
		wildcard := strings.HasPrefix(h, "*.")
		admission.unsupportedWildcard = admission.unsupportedWildcard || (listenerMatched && wildcard)
		if listenerMatched && !wildcard && len(hostnameEndpoints) == 0 {
			admission.missingAddress = true
		}
	}
	if len(eps) == 0 && pendingAdmission {
		return nil, nil, admission, nil
	}
	rows, allowed, err := r.dns.ValidateEndpointsByZone(objMeta.GetNamespace(), owner, eps)
	admission.hasDNSEndpoints = len(eps) > 0

	return rows, allowed, admission, err
}

// buildEndpoints returns extdns endpoints per hostname; sets EndpointLabelParentGateway to gatewayLabel (comma-separated if merged).
func buildEndpoints(hostnames []string, targets extdns.Targets, parentGatewayLabel string) []*extdns.Endpoint {
	ttl := extdns.TTL(0)
	var out []*extdns.Endpoint
	for _, h := range hostnames {
		for _, ep := range extdns.EndpointsForHostname(h, targets, ttl) {
			if parentGatewayLabel != "" {
				ep.WithLabel(dns.EndpointLabelParentGateway, parentGatewayLabel)
			}
			out = append(out, ep)
		}
	}
	return out
}

type parentGatewayMatch struct {
	nn     types.NamespacedName
	filter string
	ips    extdns.Targets
}

func mergeTargetsUnion(a, b extdns.Targets) extdns.Targets {
	out := make([]string, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	return extdns.NewTargets(out...)
}

func (r *genericRouteReconciler[PT, T, PI]) enqueueRoute(ctx context.Context, nn types.NamespacedName) error {
	obj := new(T)
	route := any(obj).(PI)
	route.SetNamespace(nn.Namespace)
	route.SetName(nn.Name)
	select {
	case r.resyncCh <- event.TypedGenericEvent[*T]{Object: obj}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *genericRouteReconciler[PT, T, PI]) resyncRouteDNS(ctx context.Context, gwNN types.NamespacedName, lsList []gatewayv1.ListenerSet) error {
	if r.resyncCh == nil {
		return nil
	}
	var listErr error

	uniqueRoutes := make(map[types.NamespacedName]*T)

	collectRouteFn := func(item PI) {
		obj := r.objCreator(item)
		nn := client.ObjectKeyFromObject(obj)
		if _, exists := uniqueRoutes[nn]; !exists {
			uniqueRoutes[nn] = item
		}
	}

	// 1. Collect routes attached directly to the Gateway
	err := loopObjectList[T, PI](ctx, r.client, r.newList(), collectRouteFn, client.MatchingFields{routeParentGatewayIndex: gwNN.String()})
	if err != nil {
		listErr = errors.Join(listErr, fmt.Errorf("list %s Routes for Gateway %s: %w", r.kind, gwNN, err))
	}

	// 2. Collect routes attached to ListenerSets
	for i := range lsList {
		lsIndex := types.NamespacedName{Namespace: lsList[i].Namespace, Name: lsList[i].Name}.String()
		err := loopObjectList[T, PI](ctx, r.client, r.newList(), collectRouteFn, client.MatchingFields{routeParentListenerSetIndex: lsIndex})
		if err != nil {
			listErr = errors.Join(listErr, fmt.Errorf("list %s Routes for ListenerSet %s: %w", r.kind, lsIndex, err))
		}
	}

	// 3. Enqueue routes to be reconciled
	for _, obj := range uniqueRoutes {
		select {
		case r.resyncCh <- event.TypedGenericEvent[*T]{Object: obj}:
		case <-ctx.Done():
			return errors.Join(listErr, ctx.Err())
		}
	}
	return listErr
}

// registerWatcher adds watches to the Gateway controller builder for this Route type.
// It sets up a raw source channel to receive manual resync events, and watches the Route
// resources themselves, as well as ListenerSets and NetworkInfos if they affect this Route type.
func (r *genericRouteReconciler[PT, T, PI]) registerWatcher(mgr ctrl.Manager, opts controller.Options, listenerSetEnabled bool) error {
	watchCh := make(chan event.TypedGenericEvent[PI], 256)
	creator := r.objCreator(nil)
	b := ctrl.NewControllerManagedBy(mgr).For(creator.GetObject(), builder.WithPredicates(r.predicateFuncsRouteDNS())).WithOptions(opts)

	b.WatchesRawSource(source.Channel(watchCh, &handler.TypedEnqueueRequestForObject[PI]{}))

	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		for {
			select {
			case <-ctx.Done():
				return nil
			case e := <-r.resyncCh:
				select {
				case watchCh <- event.TypedGenericEvent[PI]{Object: any(e.Object).(PI)}:
				case <-ctx.Done():
					return nil
				}
			}
		}
	})); err != nil {
		return err
	}

	if listenerSetEnabled {
		listenerSetWatch, err := common.NewRetryingKeyHandler(mgr, func(obj client.Object) string {
			if obj.GetNamespace() == "" || obj.GetName() == "" {
				return ""
			}
			return client.ObjectKeyFromObject(obj).String()
		}, r.routeDNSRequestsForListenerSet)
		if err != nil {
			return err
		}
		b.Watches(&gatewayv1.ListenerSet{}, listenerSetWatch, builder.WithPredicates(predicateFuncsListenerSet()))
	}
	dnsWatch, err := common.NewRetryingNamespaceHandler(mgr, func(ctx context.Context, namespace string) ([]reconcile.Request, error) {
		return listRouteDNSRequests[T, PI](ctx, r.client, namespace, r.newList())
	})
	if err != nil {
		return err
	}
	b.Watches(&v1alpha1.NetworkInfo{}, dnsWatch, builder.WithPredicates(predicateNetworkInfoAllowedDNSRecordDomainsChanged()))
	namespaceWatch := handler.Funcs{UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
		obj := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: e.ObjectNew.GetName()}}
		dnsWatch.Update(ctx, event.UpdateEvent{ObjectNew: obj}, q)
	}}
	b.Watches(&corev1.Namespace{}, namespaceWatch, builder.WithPredicates(predicateNamespaceLabelsChanged()))

	return b.Complete(r)
}

func (r *genericRouteReconciler[PT, T, PI]) getKind() string {
	return r.kind
}

// fetchExistingOwnerNNSet lists listObj via loopObjectList and returns object NNs.
func (r *genericRouteReconciler[PT, T, PI]) fetchExistingOwnerNNSet(ctx context.Context, c client.Client) (sets.Set[types.NamespacedName], error) {
	nnSet := sets.New[types.NamespacedName]()
	err := loopObjectList[T, PI](ctx, c, r.newList(), func(o PI) {
		nnSet.Insert(client.ObjectKeyFromObject(o))
	})

	if err != nil {
		return nil, err
	}
	return nnSet, nil
}
