/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
)

// NamespaceStagingGate verifies live source inventory against the reservations
// published by Net Operator. Frontend must come from verified LB fabric state.
type NamespaceStagingGate struct {
	Observer reservation.StagingObserver
}

func (g NamespaceStagingGate) VerifyStagedReservations(ctx context.Context, req Request, batch *api.NamespaceNetworkTransition) (bool, string, string, error) {
	validated, err := validateNamespaceExecuteRequest(req)
	if err != nil {
		return false, "", "", err
	}
	if batch != validated || g.Observer.Reader == nil {
		return false, "", "", fmt.Errorf("staging verification requires the current batch and a live reader")
	}
	if req.Stage1Transition == nil || req.Stage1Transition.Status == nil || req.Stage1Transition.Status.LoadBalancerVPCPath == "" {
		return false, "", "", fmt.Errorf("staging verification requires the Stage 1 shared LB VPC path")
	}
	observer := g.Observer
	if observer.Frontend.VPCPath != "" && observer.Frontend.VPCPath != req.Stage1Transition.Status.LoadBalancerVPCPath {
		return false, "", "", fmt.Errorf("configured staging frontend VPC %q differs from Stage 1 LB VPC %q", observer.Frontend.VPCPath, req.Stage1Transition.Status.LoadBalancerVPCPath)
	}
	observer.Frontend.VPCPath = req.Stage1Transition.Status.LoadBalancerVPCPath
	if err := checkNamespaceActionCheckpoint(ctx, g.Observer.Reader, batch, req.Generation, api.ActionExecute); err != nil {
		return false, "", "", err
	}
	var live api.NamespaceNetworkTransition
	if err := g.Observer.Reader.Get(ctx, client.ObjectKeyFromObject(batch), &live); err != nil {
		return false, "", "", err
	}
	var pending []string
	for _, namespace := range batch.Spec.Namespaces {
		intent, err := readNamespaceProviderIntent(ctx, g.Observer.Reader, namespace)
		if err != nil {
			return false, "", "", err
		}
		if intent.vpc != nil {
			if !namespaceSourceValidated(live.Status.Conditions, req.Generation) {
				return false, "", "", fmt.Errorf("namespace %q has VPC intent without a persisted source checkpoint", namespace)
			}
			continue
		}
		pending = append(pending, namespace)
	}
	if len(pending) == 0 {
		return true, "", "", nil
	}
	refs, err := observer.Observe(ctx, pending)
	if err != nil {
		return false, "", "", fmt.Errorf("reading staged reservations: %w", err)
	}
	blockers, err := reservation.CheckNamespaces(ctx, observer.Reader, pending, refs)
	if err != nil {
		return false, "", "", fmt.Errorf("checking staged reservations: %w", err)
	}
	if len(blockers) != 0 {
		first := blockers[0]
		return false, "StagingReservationsPending", fmt.Sprintf("%d reservation blockers; first: %s (%s)", len(blockers), first.Reason, first.Resource), nil
	}
	return true, "", "", nil
}
