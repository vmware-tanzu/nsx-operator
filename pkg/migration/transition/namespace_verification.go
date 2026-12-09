/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// WorkloadAttachmentVerifier is the WBS 1.4.7 integration. Implementations
// inspect every applicable workload in the current immutable batch and report
// ready only for current Execute identity, attachment and backing evidence.
type WorkloadAttachmentVerifier interface {
	VerifyWorkloadAttachments(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)
}

// LoadBalancerHandoffVerifier is the WBS 1.4.8 integration. Implementations
// inspect every applicable Service/VIP and report ready only for the current
// Execute identity and the provider handoff result.
type LoadBalancerHandoffVerifier interface {
	VerifyLoadBalancerHandoff(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)
}

// NamespaceVerification coordinates the two owner-provided verifiers. A missing
// integration is pending, including for empty inventories until the owner has
// confirmed that the relevant inventory is complete.
type NamespaceVerification struct {
	Workloads     WorkloadAttachmentVerifier
	LoadBalancers LoadBalancerHandoffVerifier
}

func (v NamespaceVerification) VerifyAttachmentsAndTraffic(ctx context.Context, req Request, batch *api.NamespaceNetworkTransition) (bool, string, error) {
	current, err := validateNamespaceExecuteRequest(req)
	if err != nil {
		return false, "", err
	}
	if current != batch {
		return false, "", fmt.Errorf("verification requires the current namespace batch")
	}
	if v.Workloads == nil {
		return false, "workload attachment verification (WBS 1.4.7) is not configured", nil
	}
	ready, message, err := v.Workloads.VerifyWorkloadAttachments(ctx, req, batch)
	if err != nil {
		return false, "", fmt.Errorf("verifying workload attachments: %w", err)
	}
	if !ready {
		if message == "" {
			message = "waiting for workload attachment verification"
		}
		return false, message, nil
	}
	if v.LoadBalancers == nil {
		return false, "load balancer handoff verification (WBS 1.4.8) is not configured", nil
	}
	ready, message, err = v.LoadBalancers.VerifyLoadBalancerHandoff(ctx, req, batch)
	if err != nil {
		return false, "", fmt.Errorf("verifying load balancer handoff: %w", err)
	}
	if !ready && message == "" {
		message = "waiting for load balancer handoff verification"
	}
	return ready, message, nil
}
