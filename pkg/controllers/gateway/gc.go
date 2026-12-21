/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package gateway

import (
	"context"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
)

// gcListExistingOwners returns API-present owner NNs per kind; disabled kinds get empty sets so GC clears stale rows.
func gcListExistingOwners(ctx context.Context, c client.Client, r *GatewayReconciler) (map[string]sets.Set[types.NamespacedName], error) {
	existing := make(map[string]sets.Set[types.NamespacedName])

	// Initialize all known kinds to empty sets first
	existing[dns.ResourceKindHTTPRoute] = sets.New[types.NamespacedName]()
	existing[dns.ResourceKindGRPCRoute] = sets.New[types.NamespacedName]()
	existing[dns.ResourceKindTLSRoute] = sets.New[types.NamespacedName]()

	// Fetch existing owners for registered route reconcilers
	for _, rr := range r.apiResources.routeReconcilers {
		kind := rr.getKind()
		s, err := rr.fetchExistingOwnerNNSet(ctx, c)
		if err != nil {
			return nil, err
		}
		existing[kind] = s
	}

	return existing, nil
}

// gcOwnerMissingDNSRecords deletes store rows whose owner object is gone (per enabled kinds + Gateway set).
func gcOwnerMissingDNSRecords(ctx context.Context, r *GatewayReconciler, gatewayCRSet sets.Set[types.NamespacedName], deleted map[string]sets.Set[types.NamespacedName]) error {
	ownersByKind := r.DNS.ListRecordOwnerResource()
	contributorsByKind := r.DNS.ListRecordContributors()
	existingByKind, err := gcListExistingOwners(ctx, r.Client, r)
	if err != nil {
		return err
	}
	existingByKind[dns.ResourceKindGateway] = gatewayCRSet
	for _, groups := range []map[string]sets.Set[types.NamespacedName]{ownersByKind, contributorsByKind} {
		for kind, owners := range groups {
			existing, ok := existingByKind[kind]
			if !ok {
				continue
			}
			if deleted[kind] == nil {
				deleted[kind] = sets.New[types.NamespacedName]()
			}
			for nn := range owners.Difference(existing) {
				deleted[kind].Insert(nn)
			}
		}
	}

	// Remove stale contributions before primary owners can promote them.
	for kind, contributors := range contributorsByKind {
		apiSet, ok := existingByKind[kind]
		if !ok {
			continue
		}
		for nn := range contributors {
			if apiSet.Has(nn) {
				continue
			}
			if _, err := r.DNS.DeleteContributionsByOwnerNN(ctx, kind, nn.Namespace, nn.Name); err != nil {
				return err
			}
		}
	}

	for kind, cachedOwners := range ownersByKind {
		apiSet, ok := existingByKind[kind]
		if !ok {
			continue
		}
		for nn := range cachedOwners {
			if apiSet.Has(nn) {
				continue
			}
			if _, err := r.DNS.DeleteRecordByOwnerNN(ctx, kind, nn.Namespace, nn.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *GatewayReconciler) CollectGarbage(ctx context.Context) error {
	if !r.apiResources.gatewayEnabled {
		return nil
	}
	deleted := make(map[string]sets.Set[types.NamespacedName])
	defer func() {
		if len(deleted) == 0 {
			return
		}
		r.scheduleGCReconcile(ctx, deleted, time.After(10*time.Second))
	}()
	gwList := &gatewayv1.GatewayList{}
	if err := r.Client.List(ctx, gwList); err != nil {
		log.Error(err, "failed to list K8s Gateways CR for gateway GC")
		return err
	}
	validGatewayCRSet := sets.New[types.NamespacedName]()
	if err := filterUsableGatewayCRs(gwList, func(gw *gatewayv1.Gateway) error {
		validGatewayCRSet.Insert(types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name})
		return nil
	}); err != nil {
		log.Error(err, "failed to filter usable Gateway CRs for gateway GC")
		return err
	}

	cachedGatewaySet := r.DNS.ListReferredGatewayNN()
	staleGateways := cachedGatewaySet.Difference(validGatewayCRSet)
	if len(staleGateways) > 0 {
		deleted[dns.ResourceKindGateway] = staleGateways.Clone()
	}
	log.Debug("Gateway CollectGarbage started", "cachedGateways", len(cachedGatewaySet), "listenerSet", r.apiResources.listenerSetEnabled)

	var errList []error
	if err := gcOwnerMissingDNSRecords(ctx, r, validGatewayCRSet, deleted); err != nil {
		log.Error(err, "Failed to GC DNS records whose K8s owners are missing")
		errList = append(errList, err)
	}

	for elem := range staleGateways {
		gwStub := &gatewayv1.Gateway{
			ObjectMeta: metav1.ObjectMeta{Namespace: elem.Namespace, Name: elem.Name},
		}
		req := ctrl.Request{NamespacedName: elem}
		if _, err := r.clearGatewayDNSRecordsAndCache(ctx, gwStub, req, "GC stale Gateway in DNS store"); err != nil {
			log.Error(err, "Failed to delete DNS records for stale Gateway", "Gateway", elem.String())
			errList = append(errList, err)
		}
	}

	if len(errList) > 0 {
		return fmt.Errorf("errors found in K8s Gateway garbage collection: %s", errList)
	}
	return nil
}

func (r *GatewayReconciler) scheduleGCReconcile(ctx context.Context, deleted map[string]sets.Set[types.NamespacedName], after <-chan time.Time) {
	go func() {
		select {
		case <-after:
			r.enqueueGCReconcile(ctx, deleted)
		case <-ctx.Done():
		}
	}()
}

func (r *GatewayReconciler) enqueueGCReconcile(ctx context.Context, deleted map[string]sets.Set[types.NamespacedName]) {
	for nn := range deleted[dns.ResourceKindGateway] {
		gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: nn.Namespace, Name: nn.Name}}
		select {
		case r.gatewayResyncCh <- event.GenericEvent{Object: gw}:
		case <-ctx.Done():
			log.Error(ctx.Err(), "Failed to enqueue Gateway after garbage collection", "Gateway", nn)
			return
		}
	}
	for _, rr := range r.apiResources.routeReconcilers {
		for nn := range deleted[rr.getKind()] {
			if err := rr.enqueueRoute(ctx, nn); err != nil {
				log.Error(err, "Failed to enqueue Route after garbage collection", "kind", rr.getKind(), "Route", nn)
				return
			}
		}
	}
}
