/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// NamespaceProviderCoordinator uses the existing protected provider handoff as
// the provider gate of the batch Execute pipeline.
type NamespaceProviderCoordinator struct {
	Handler NamespaceExecuteHandler
}

type providerHandoff struct{}

func (providerHandoff) Reconcile(context.Context, Request) (Result, error) {
	return Result{Outcome: OutcomeSucceeded}, nil
}

func (c NamespaceProviderCoordinator) EnsureAndCheckProviders(ctx context.Context, req Request, batch *api.NamespaceNetworkTransition) (bool, []string, error) {
	current, err := validateNamespaceExecuteRequest(req)
	if err != nil {
		return false, nil, err
	}
	if batch != current {
		return false, nil, fmt.Errorf("provider coordination requires the current batch")
	}
	handler := c.Handler
	handler.Cutover = providerHandoff{}
	result, err := handler.Reconcile(ctx, req)
	if err != nil {
		return false, nil, err
	}
	switch result.Outcome {
	case OutcomeInProgress:
		return false, nil, nil
	case OutcomeSucceeded:
		return true, append([]string(nil), batch.Spec.Namespaces...), nil
	default:
		return false, nil, fmt.Errorf("unexpected provider coordination outcome %q", result.Outcome)
	}
}
