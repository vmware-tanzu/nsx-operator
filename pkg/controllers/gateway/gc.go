/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package gateway

import (
	"context"
	"errors"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
)

type gatewayGarbageCollector struct {
	interval time.Duration
	collect  func(context.Context) error
}

func (*gatewayGarbageCollector) NeedLeaderElection() bool { return true }

func (gc *gatewayGarbageCollector) Start(ctx context.Context) error {
	ticker := time.NewTicker(gc.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if ctx.Err() != nil {
				return nil
			}
			if err := gc.collect(ctx); err != nil && ctx.Err() == nil {
				log.Error(err, "Gateway garbage collection failed")
			}
		}
	}
}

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

// gcOwnerMissingDNSRecords collects owners absent from the current Kubernetes snapshot.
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
			stale := owners.Difference(existing)
			if len(stale) == 0 {
				continue
			}
			if deleted[kind] == nil {
				deleted[kind] = sets.New[types.NamespacedName]()
			}
			for nn := range stale {
				deleted[kind].Insert(nn)
			}
		}
	}

	return nil
}

func (r *GatewayReconciler) cleanupUnregisteredRouteKinds(ctx context.Context, deleted map[string]sets.Set[types.NamespacedName]) error {
	registered := sets.New[string](dns.ResourceKindGateway)
	for _, rr := range r.apiResources.routeReconcilers {
		registered.Insert(rr.getKind())
	}
	var cleanupErrors []error
	// Process all contributions first, including across different Route kinds.
	for kind, owners := range deleted {
		if registered.Has(kind) {
			continue
		}
		for nn := range owners {
			if _, err := r.DNS.DeleteContributionsByOwnerNN(ctx, kind, nn.Namespace, nn.Name); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("remove %s %s contributions: %w", kind, nn, err))
			}
		}
	}
	// Keep primary owners until all stale contributions have been removed.
	if len(cleanupErrors) > 0 {
		return errors.Join(cleanupErrors...)
	}
	for kind, owners := range deleted {
		if registered.Has(kind) {
			continue
		}
		for nn := range owners {
			if _, err := r.DNS.DeleteRecordByOwnerNN(ctx, kind, nn.Namespace, nn.Name); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("remove %s %s records: %w", kind, nn, err))
			}
		}
	}
	return errors.Join(cleanupErrors...)
}

func (r *GatewayReconciler) CollectGarbage(ctx context.Context) error {
	if !r.apiResources.gatewayEnabled {
		return nil
	}
	deleted := make(map[string]sets.Set[types.NamespacedName])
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

	if err := gcOwnerMissingDNSRecords(ctx, r, validGatewayCRSet, deleted); err != nil {
		return err
	}
	enqueueErr := r.enqueueGCReconcile(ctx, deleted)
	cleanupErr := r.cleanupUnregisteredRouteKinds(ctx, deleted)
	return errors.Join(enqueueErr, cleanupErr)
}

func (r *GatewayReconciler) enqueueGCReconcile(ctx context.Context, deleted map[string]sets.Set[types.NamespacedName]) error {
	for nn := range deleted[dns.ResourceKindGateway] {
		gw := &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Namespace: nn.Namespace, Name: nn.Name}}
		select {
		case r.gatewayResyncCh <- event.GenericEvent{Object: gw}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, rr := range r.apiResources.routeReconcilers {
		for nn := range deleted[rr.getKind()] {
			if err := rr.enqueueRoute(ctx, nn); err != nil {
				return err
			}
		}
	}
	return nil
}
