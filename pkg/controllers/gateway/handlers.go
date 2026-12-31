/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package gateway

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	extann "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/annotations"
	extdnssrc "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/source"
)

// handlers: ListenerSet→Gateway enqueue, field indexes, Gateway/Route watch predicates, NetworkInfo→Gateway/Route DNS requeue.

func (r *GatewayReconciler) listenerSetEnqueueHandler() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(r.listenerSetToGatewayMapFunc)
}

func (r *GatewayReconciler) listenerSetToGatewayMapFunc(ctx context.Context, obj client.Object) []reconcile.Request {
	var requests []reconcile.Request
	ls, ok := obj.(*gatewayv1.ListenerSet)
	if !ok {
		return requests
	}

	parent := findParentGatewayFromListenerSet(ls)
	if parent == nil {
		return requests
	}

	// This lookup is best-effort filtering; the known parent is still enqueued if it fails.
	gw := &gatewayv1.Gateway{}
	if err := r.Client.Get(ctx, *parent, gw); err != nil {
		log.Error(err, "Failed to fetch the parent Gateway", "Gateway", parent.String())
		return []reconcile.Request{{NamespacedName: *parent}}
	}

	if !shouldProcessGateway(gw) && (!gatewayProgrammedPending(gw) || isGatewayOwnedByService(gw)) {
		log.Debug("Skipping ListenerSet enqueue: Parent Gateway is not managed", "Gateway", parent.String(),
			"ListenerSet", fmt.Sprintf("%s/%s", ls.Namespace, ls.Name))
		return requests
	}

	log.Debug("ListenerSet enqueue: reconcile parent Gateway", "Gateway", parent.String(),
		"ListenerSet", fmt.Sprintf("%s/%s", ls.Namespace, ls.Name))

	return append(requests, reconcile.Request{NamespacedName: *parent})
}

// gatewayNamespacedNameFromListenerParentRef wraps extdnssrc.GatewayNamespacedNameFromParentRef for ParentGatewayReference.
func gatewayNamespacedNameFromListenerParentRef(p *gatewayv1.ParentGatewayReference, listenerSetNamespace string) (types.NamespacedName, bool) {
	if p == nil {
		return types.NamespacedName{}, false
	}
	pr := gatewayv1.ParentReference{Group: p.Group, Kind: p.Kind, Name: p.Name, Namespace: p.Namespace}
	return extdnssrc.GatewayNamespacedNameFromParentRef(&pr, listenerSetNamespace)
}

func findParentGatewayFromListenerSet(obj client.Object) *types.NamespacedName {
	ls, ok := obj.(*gatewayv1.ListenerSet)
	if !ok || ls == nil {
		return nil
	}
	nn, ok := gatewayNamespacedNameFromListenerParentRef(&ls.Spec.ParentRef, ls.Namespace)
	if !ok {
		return nil
	}
	return &nn
}

func listenerSetParentGatewayIndexFunc(obj client.Object) []string {
	parentGateway := findParentGatewayFromListenerSet(obj)
	if parentGateway == nil {
		return []string{}
	}
	return []string{parentGateway.String()}
}

func isGatewayProgrammed(gw *gatewayv1.Gateway) bool {
	return gatewayProgrammedAcceptance(gw) == extdnssrc.AcceptanceAccepted
}

func gatewayProgrammedPending(gw *gatewayv1.Gateway) bool {
	if !filteredGatewayClasses.Has(string(gw.Spec.GatewayClassName)) || gatewayDNSIgnored(gw) {
		return false
	}
	return gatewayProgrammedAcceptance(gw) == extdnssrc.AcceptancePending
}

func gatewayProgrammedAcceptance(gw *gatewayv1.Gateway) extdnssrc.AcceptanceState {
	return extdnssrc.ConditionAcceptance(gw.Status.Conditions, gw.Generation, string(gatewayv1.GatewayConditionProgrammed))
}

// shouldProcessGateway: managed GatewayClass, gateway is programed and not DNS-ignore annotation.
func shouldProcessGateway(gw *gatewayv1.Gateway) bool {
	return filteredGatewayClasses.Has(string(gw.Spec.GatewayClassName)) && isGatewayProgrammed(gw) && !gatewayDNSIgnored(gw)
}

// gatewayDNSIgnored reports whether the Gateway explicitly opts out of DNS.
func gatewayDNSIgnored(gw *gatewayv1.Gateway) bool {
	return dnsSkipEnabled(gw.Annotations)
}

func dnsSkipEnabled(annotations map[string]string) bool {
	return strings.EqualFold(strings.TrimSpace(annotations[servicecommon.AnnotationsDNSSkip]), "true")
}

func getRouteParentKey(routeNamespace string, parentRef gatewayv1.ParentReference) string {
	group := gatewayv1.GroupName
	if parentRef.Group != nil {
		group = string(*parentRef.Group)
	}
	kind := "Gateway"
	if parentRef.Kind != nil {
		kind = string(*parentRef.Kind)
	}
	ns := routeNamespace
	if parentRef.Namespace != nil {
		ns = string(*parentRef.Namespace)
	}
	key := fmt.Sprintf("%s/%s:%s/%s", group, kind, ns, parentRef.Name)
	if parentRef.SectionName != nil {
		key += fmt.Sprintf(":%s", string(*parentRef.SectionName))
	}
	if parentRef.Port != nil {
		key += fmt.Sprintf(":port=%d", *parentRef.Port)
	}
	return key
}

// isGatewayOwnedByService reports whether any ownerReference on the Gateway has Kind == "Service".
// Such Gateways are created by a Service controller and their annotation DNS is managed by the
// service reconciler, so the gateway reconciler should skip annotation DNS for them.
func isGatewayOwnedByService(gw *gatewayv1.Gateway) bool {
	for i := range gw.OwnerReferences {
		if gw.OwnerReferences[i].Kind == "Service" {
			return true
		}
	}
	return false
}

// reconcileRequestsFromRouteList maps supported Route list items to reconcile requests.
func reconcileRequestsFromRouteList(list client.ObjectList) []reconcile.Request {
	switch list.(type) {
	case *gatewayv1.HTTPRouteList, *gatewayv1.GRPCRouteList, *gatewayv1.TLSRouteList:
	default:
		return nil
	}

	var out []reconcile.Request
	if err := meta.EachListItem(list, func(obj runtime.Object) error {
		if route, ok := obj.(client.Object); ok {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(route)})
		}
		return nil
	}); err != nil {
		return nil
	}
	return out
}

func parentGatewaysFromParentRefs(routeNamespace string, refs []gatewayv1.ParentReference) []types.NamespacedName {
	routeParents := make(map[string]types.NamespacedName)
	for i := range refs {
		nn, ok := extdnssrc.GatewayNamespacedNameFromParentRef(&refs[i], routeNamespace)
		if !ok {
			continue
		}
		routeParents[nn.String()] = nn
	}
	return slices.Collect(maps.Values(routeParents))
}

func (r *genericRouteReconciler[PT, T, PI]) getRouteHostnames(obj PT) []string {
	meta := obj.GetObjectMeta()
	specHostnames := obj.GetSpecHostnames()
	return extdnssrc.RouteHostnames(
		meta,
		extdnssrc.RouteSpecHostnames(specHostnames),
		false,
	)
}

func (r *genericRouteReconciler[PT, T, PI]) convertToRouteObject(obj client.Object) (PT, bool) {
	var zero PT
	if obj == nil {
		return zero, false
	}

	switch v := obj.(type) {
	case *gatewayv1.HTTPRoute:
		return any(&HTTPRoute{HTTPRoute: *v}).(PT), true
	case *gatewayv1.GRPCRoute:
		return any(&GRPCRoute{GRPCRoute: *v}).(PT), true
	case *gatewayv1.TLSRoute:
		return any(&TLSRoute{TLSRoute: *v}).(PT), true
	default:
		return zero, false
	}
}

func parentRefKeys(routeNamespace string, refs []gatewayv1.ParentReference) []string {
	var keys []string
	for _, ref := range refs {
		keys = append(keys, getRouteParentKey(routeNamespace, ref))
	}
	slices.Sort(keys)
	return keys
}

type routeParentKey struct {
	kind                string
	name                types.NamespacedName
	section             gatewayv1.SectionName
	port                gatewayv1.PortNumber
	hasSection, hasPort bool
}

func routeParentKeyForRef(namespace string, ref *gatewayv1.ParentReference) (routeParentKey, bool) {
	key := routeParentKey{}
	if nn, ok := extdnssrc.GatewayNamespacedNameFromParentRef(ref, namespace); ok {
		key.kind, key.name = "Gateway", nn
	} else if nn, ok := extdnssrc.ListenerSetNamespacedNameFromParentRef(ref, namespace); ok {
		key.kind, key.name = "ListenerSet", nn
	} else {
		return key, false
	}
	if ref.SectionName != nil {
		key.hasSection, key.section = true, *ref.SectionName
	}
	if ref.Port != nil {
		key.hasPort, key.port = true, *ref.Port
	}
	return key, true
}

func routeAdmissionStates(namespace string, generation int64, parents []gatewayv1.RouteParentStatus) map[routeParentKey]extdnssrc.AcceptanceState {
	states := make(map[routeParentKey]extdnssrc.AcceptanceState)
	for _, parent := range parents {
		if parent.ControllerName == nsxOperatorGatewayDNSController {
			continue
		}
		key, ok := routeParentKeyForRef(namespace, &parent.ParentRef)
		if !ok {
			continue
		}
		state := extdnssrc.ConditionAcceptance(parent.Conditions, generation, string(gatewayv1.RouteConditionAccepted))
		if previous, exists := states[key]; exists {
			if previous == extdnssrc.AcceptanceAccepted || state == extdnssrc.AcceptanceAccepted {
				state = extdnssrc.AcceptanceAccepted
			} else if previous == extdnssrc.AcceptancePending || state == extdnssrc.AcceptancePending {
				state = extdnssrc.AcceptancePending
			}
		}
		states[key] = state
	}
	return states
}

func routeBackendRefsOnlyChanged(oldObj, newObj client.Object) bool {
	switch oldRoute := oldObj.(type) {
	case *gatewayv1.HTTPRoute:
		newRoute, ok := newObj.(*gatewayv1.HTTPRoute)
		if !ok || reflect.DeepEqual(oldRoute.Spec, newRoute.Spec) {
			return false
		}
		oldCopy, newCopy := oldRoute.DeepCopy(), newRoute.DeepCopy()
		for i := range oldCopy.Spec.Rules {
			oldCopy.Spec.Rules[i].BackendRefs = nil
		}
		for i := range newCopy.Spec.Rules {
			newCopy.Spec.Rules[i].BackendRefs = nil
		}
		return reflect.DeepEqual(oldCopy.Spec, newCopy.Spec)
	case *gatewayv1.GRPCRoute:
		newRoute, ok := newObj.(*gatewayv1.GRPCRoute)
		if !ok || reflect.DeepEqual(oldRoute.Spec, newRoute.Spec) {
			return false
		}
		oldCopy, newCopy := oldRoute.DeepCopy(), newRoute.DeepCopy()
		for i := range oldCopy.Spec.Rules {
			oldCopy.Spec.Rules[i].BackendRefs = nil
		}
		for i := range newCopy.Spec.Rules {
			newCopy.Spec.Rules[i].BackendRefs = nil
		}
		return reflect.DeepEqual(oldCopy.Spec, newCopy.Spec)
	case *gatewayv1.TLSRoute:
		newRoute, ok := newObj.(*gatewayv1.TLSRoute)
		if !ok || reflect.DeepEqual(oldRoute.Spec, newRoute.Spec) {
			return false
		}
		oldCopy, newCopy := oldRoute.DeepCopy(), newRoute.DeepCopy()
		for i := range oldCopy.Spec.Rules {
			oldCopy.Spec.Rules[i].BackendRefs = nil
		}
		for i := range newCopy.Spec.Rules {
			newCopy.Spec.Rules[i].BackendRefs = nil
		}
		return reflect.DeepEqual(oldCopy.Spec, newCopy.Spec)
	default:
		return false
	}
}

func routeAdmissionHasRejection(states map[routeParentKey]extdnssrc.AcceptanceState) bool {
	for _, state := range states {
		if state == extdnssrc.AcceptanceRejected {
			return true
		}
	}
	return false
}

func routeAdmissionHasNewAcceptance(oldStates, newStates map[routeParentKey]extdnssrc.AcceptanceState) bool {
	for key, state := range newStates {
		if state == extdnssrc.AcceptanceAccepted && oldStates[key] != extdnssrc.AcceptanceAccepted {
			return true
		}
	}
	return false
}

// predicateFuncsRouteDNS enqueues DNS-relevant Route changes and admission status updates.
func (r *genericRouteReconciler[PT, T, PI]) predicateFuncsRouteDNS() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			_, ok := r.convertToRouteObject(e.Object)
			return ok
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldRoute, oldOk := r.convertToRouteObject(e.ObjectOld)
			newRoute, newOk := r.convertToRouteObject(e.ObjectNew)
			if !oldOk || !newOk {
				return false
			}
			if extann.HasRouteDNSAnnotationsChanged(e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()) {
				return true
			}
			oldParent := parentRefKeys(oldRoute.GetNamespace(), oldRoute.GetParentRefs())
			newParent := parentRefKeys(newRoute.GetNamespace(), newRoute.GetParentRefs())
			if !slices.Equal(oldParent, newParent) {
				return true
			}
			oldHostnames := r.getRouteHostnames(oldRoute)
			newHostnames := r.getRouteHostnames(newRoute)
			slices.Sort(oldHostnames)
			slices.Sort(newHostnames)
			if !slices.Equal(oldHostnames, newHostnames) {
				return true
			}
			oldAdmission := routeAdmissionStates(oldRoute.GetNamespace(), oldRoute.GetObjectMeta().Generation, oldRoute.GetRouteParentStatus())
			newAdmission := routeAdmissionStates(newRoute.GetNamespace(), newRoute.GetObjectMeta().Generation, newRoute.GetRouteParentStatus())
			if maps.Equal(oldAdmission, newAdmission) {
				return false
			}
			if routeBackendRefsOnlyChanged(oldRoute.GetObject(), newRoute.GetObject()) &&
				!routeAdmissionHasRejection(newAdmission) &&
				!routeAdmissionHasNewAcceptance(oldAdmission, newAdmission) {
				return false
			}
			return true
		},
		DeleteFunc: func(_ event.DeleteEvent) bool {
			return true
		},
	}
}

func listenersSortedByName(ls []gatewayv1.Listener) []gatewayv1.Listener {
	if len(ls) == 0 {
		return nil
	}
	out := slices.Clone(ls)
	slices.SortFunc(out, func(a, b gatewayv1.Listener) int {
		return cmp.Compare(string(a.Name), string(b.Name))
	})
	return out
}

// predicateFuncsGateway: managed class + IP; programmed status, annos, addresses, or sorted listeners changed.
var predicateFuncsGateway = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool {
		gw := e.Object.(*gatewayv1.Gateway)
		return gatewayProgrammedPending(gw) || (shouldProcessGateway(gw) && hasUsableGatewayIP(gw))
	},
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldObj := e.ObjectOld.(*gatewayv1.Gateway)
		newObj := e.ObjectNew.(*gatewayv1.Gateway)
		if !shouldProcessGateway(oldObj) && !shouldProcessGateway(newObj) && !gatewayProgrammedPending(oldObj) && !gatewayProgrammedPending(newObj) {
			return false
		}
		if oldObj.Generation != newObj.Generation {
			return true
		}
		if gatewayProgrammedPending(oldObj) != gatewayProgrammedPending(newObj) || !gatewayListenerStatusesEqual(oldObj.Status.Listeners, oldObj.Generation, newObj.Status.Listeners, newObj.Generation) {
			return true
		}
		if isGatewayProgrammed(oldObj) != isGatewayProgrammed(newObj) {
			return true
		}
		if oldObj.Spec.GatewayClassName != newObj.Spec.GatewayClassName {
			return true
		}
		if extann.HasHostnameAnnotationChanged(oldObj.GetAnnotations(), newObj.GetAnnotations()) ||
			gatewayDNSIgnored(oldObj) != gatewayDNSIgnored(newObj) {
			return true
		}

		if !reflect.DeepEqual(oldObj.Status.Addresses, newObj.Status.Addresses) { // Gateway + Route ipCache
			return true
		}

		if !reflect.DeepEqual(oldObj.OwnerReferences, newObj.OwnerReferences) {
			return true
		}

		return !reflect.DeepEqual(listenersSortedByName(oldObj.Spec.Listeners), listenersSortedByName(newObj.Spec.Listeners))
	},
	DeleteFunc: func(_ event.DeleteEvent) bool {
		return true
	},
}

// predicateNamespaceLabelsChanged requeues Routes when namespace selectors may change.
func predicateNamespaceLabelsChanged() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return e.ObjectOld != nil && e.ObjectNew != nil && !maps.Equal(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels())
		},
	}
}

// predicateNetworkInfoAllowedDNSRecordDomainsChanged triggers when allowed DNS domains change.
func predicateNetworkInfoAllowedDNSRecordDomainsChanged() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			obj, ok := e.Object.(*v1alpha1.NetworkInfo)
			if !ok {
				return false
			}
			return len(obj.AllowedDNSRecordDomains) > 0
		},
		DeleteFunc: func(event.DeleteEvent) bool {
			return false
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNI, ok1 := e.ObjectOld.(*v1alpha1.NetworkInfo)
			newNI, ok2 := e.ObjectNew.(*v1alpha1.NetworkInfo)
			if !ok1 || !ok2 {
				return false
			}
			return !slices.Equal(oldNI.AllowedDNSRecordDomains, newNI.AllowedDNSRecordDomains)
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}

func listenerSetDNSRelevantUpdate(oldLS, newLS *gatewayv1.ListenerSet) bool {
	sortedEntries := func(entries []gatewayv1.ListenerEntry) []gatewayv1.ListenerEntry {
		out := slices.Clone(entries)
		slices.SortFunc(out, func(a, b gatewayv1.ListenerEntry) int { return strings.Compare(string(a.Name), string(b.Name)) })
		return out
	}
	listenerStatuses := func(entries []gatewayv1.ListenerEntryStatus) []gatewayv1.ListenerStatus {
		out := make([]gatewayv1.ListenerStatus, 0, len(entries))
		for _, entry := range entries {
			out = append(out, gatewayv1.ListenerStatus{Name: entry.Name, Conditions: entry.Conditions, SupportedKinds: entry.SupportedKinds})
		}
		return out
	}
	if oldLS.DeletionTimestamp.IsZero() != newLS.DeletionTimestamp.IsZero() ||
		!reflect.DeepEqual(oldLS.Spec.ParentRef, newLS.Spec.ParentRef) ||
		!reflect.DeepEqual(sortedEntries(oldLS.Spec.Listeners), sortedEntries(newLS.Spec.Listeners)) {
		return true
	}
	oldAccepted := extdnssrc.ConditionAcceptance(oldLS.Status.Conditions, oldLS.Generation, string(gatewayv1.ListenerSetConditionAccepted))
	newAccepted := extdnssrc.ConditionAcceptance(newLS.Status.Conditions, newLS.Generation, string(gatewayv1.ListenerSetConditionAccepted))
	return oldAccepted != newAccepted || !gatewayListenerStatusesEqual(listenerStatuses(oldLS.Status.Listeners), oldLS.Generation, listenerStatuses(newLS.Status.Listeners), newLS.Generation)
}

func predicateFuncsListenerSet() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			_, ok := e.Object.(*gatewayv1.ListenerSet)
			return ok
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldLS, oldOK := e.ObjectOld.(*gatewayv1.ListenerSet)
			newLS, newOK := e.ObjectNew.(*gatewayv1.ListenerSet)
			return oldOK && newOK && listenerSetDNSRelevantUpdate(oldLS, newLS)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			_, ok := e.Object.(*gatewayv1.ListenerSet)
			return ok
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func (r *GatewayReconciler) listGatewayDNSRequests(ctx context.Context, namespace string) ([]reconcile.Request, error) {
	gwList := &gatewayv1.GatewayList{}
	if err := r.Client.List(ctx, gwList, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	var reqs []reconcile.Request
	for i := range gwList.Items {
		gw := &gwList.Items[i]
		if !gatewayProgrammedPending(gw) && (!shouldProcessGateway(gw) || !hasUsableGatewayIP(gw)) {
			continue
		}
		if len(parseDNSHostnamesFromAnnotation(gw.Annotations)) == 0 {
			continue
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(gw)})
	}
	return reqs, nil
}

func listRouteDNSRequests[Item any, PT Object[Item]](ctx context.Context, c client.Client, namespace string, list client.ObjectList) ([]reconcile.Request, error) {
	var reqs []reconcile.Request
	err := loopObjectList[Item, PT](ctx, c, list, func(o PT) {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(o)})
	}, client.InNamespace(namespace))
	return reqs, err
}
