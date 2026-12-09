/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

const namespaceTargetPlanCondition = "NamespaceTargetPlanReady"

// NamespaceTargetPlanGate persists successful target planning before handing
// control to conversion. The handler is invoked again after errors or review,
// but a checkpoint for this generation prevents PLAN overwriting conversion.
type NamespaceTargetPlanGate struct {
	Handler Handler
}

func (g NamespaceTargetPlanGate) CheckTargetAndPlan(ctx context.Context, req Request, batch *api.NamespaceNetworkTransition) (bool, string, error) {
	current, err := validateNamespaceExecuteRequest(req)
	if err != nil {
		return false, "", err
	}
	if batch != current || g.Handler == nil {
		return false, "", fmt.Errorf("target planning requires the current batch and a configured handler")
	}
	if batch.Status.EvaluationPreview != nil && batch.Status.EvaluationPreview.ReviewRequired {
		return false, "Waiting for target preview review", nil
	}
	condition := meta.FindStatusCondition(req.Status.Conditions, namespaceTargetPlanCondition)
	if condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == req.Generation {
		return true, "", nil
	}
	result, err := g.Handler.Reconcile(ctx, req)
	if err != nil {
		return false, "", err
	}
	if result.Outcome == OutcomeNeedsReview {
		return false, "Waiting for target preview review", nil
	}
	if result.Outcome != OutcomeInProgress {
		return false, "", fmt.Errorf("unexpected target planning outcome %q", result.Outcome)
	}
	preview := meta.FindStatusCondition(req.Status.Conditions, api.ConditionMigrationPreviewAvailable)
	if preview != nil && preview.Status == metav1.ConditionTrue && preview.ObservedGeneration == req.Generation && preview.Reason == "TargetValidationAndPlanSucceeded" {
		meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: namespaceTargetPlanCondition, Status: metav1.ConditionTrue, Reason: "PlanSucceeded", Message: "Target validation and internal PLAN completed", ObservedGeneration: req.Generation})
		return false, "Saving the target PLAN checkpoint", nil
	}
	return false, "Target validation and internal PLAN are pending", nil
}
