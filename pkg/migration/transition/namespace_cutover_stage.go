/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

const ConditionNamespaceCutoverReady = "NamespaceCutoverReady"

// DefaultNamespaceTransferTimeout is provisional pending agreement with the
// transfer owners. It bounds one continuous wait, not the rollback window.
// TODO: Confirm the transfer timeout and timeout recovery policy with the owners.
const DefaultNamespaceTransferTimeout = 30 * time.Minute
const conditionNamespaceTransferWait = "NamespaceTransferWait"

// ProviderSwitchCoordinator (WBS 1.4.11) must compare live desired and effective
// provider state and avoid blind writes when a requested configuration exists.
type ProviderSwitchCoordinator interface {
	EnsureAndCheckProviders(context.Context, Request, *api.NamespaceNetworkTransition) (bool, []string, error)
}

// TransferProgressObserver (WBS 1.4.6) must match each live expected source UID,
// address and target against the corresponding NRT operation and realized target.
type TransferProgressObserver interface {
	CheckTransfers(context.Context, Request, *api.NamespaceNetworkTransition, []string) (bool, string, error)
}

// CutoverVerificationGate (WBS 1.4.7/1.4.8) must validate actual attachments and
// fresh traffic evidence for this transition UID, generation and direction.
type CutoverVerificationGate interface {
	VerifyAttachmentsAndTraffic(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)
}

type NamespaceCutoverStage struct {
	Providers       ProviderSwitchCoordinator
	Transfers       TransferProgressObserver
	Verification    CutoverVerificationGate
	TransferTimeout time.Duration
}

func (s NamespaceCutoverStage) Check(ctx context.Context, req Request) (bool, error) {
	batch, err := validateNamespaceExecuteRequest(req)
	if err != nil {
		return false, err
	}
	if s.Providers == nil {
		cutoverCondition(req, false, "ProviderCoordinatorUnavailable", "Provider coordinator is not configured")
		return false, nil
	}
	ready, switched, err := s.Providers.EnsureAndCheckProviders(ctx, req, batch)
	if err != nil {
		return false, err
	}
	if err := validateSwitchedNamespaces(batch.Spec.Namespaces, switched, ready); err != nil {
		return false, err
	}
	if !ready {
		cutoverCondition(req, false, "ProviderPropagationPending", "Waiting for every Namespace provider configuration to propagate")
		return false, nil
	}
	if s.Transfers == nil {
		cutoverCondition(req, false, "TransferObserverUnavailable", "NRT transfer observer is not configured")
		return false, nil
	}
	ready, message, err := s.Transfers.CheckTransfers(ctx, req, batch, switched)
	if err != nil {
		return false, err
	}
	if !ready {
		timeout := s.TransferTimeout
		if timeout <= 0 {
			timeout = DefaultNamespaceTransferTimeout
		}
		waiting := meta.FindStatusCondition(req.Status.Conditions, conditionNamespaceTransferWait)
		if waiting != nil && waiting.Status == metav1.ConditionTrue && waiting.ObservedGeneration == req.Generation && !waiting.LastTransitionTime.IsZero() && time.Since(waiting.LastTransitionTime.Time) >= timeout {
			meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: conditionNamespaceTransferWait, Status: metav1.ConditionFalse, Reason: "TimedOut", Message: message, ObservedGeneration: req.Generation})
			cutoverCondition(req, false, "TransfersTimedOut", message)
			return false, fmt.Errorf("namespace transfer timed out after %s: %s", timeout, message)
		}
		if waiting == nil || waiting.Status != metav1.ConditionTrue || waiting.ObservedGeneration != req.Generation {
			meta.RemoveStatusCondition(&req.Status.Conditions, conditionNamespaceTransferWait)
			meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: conditionNamespaceTransferWait, Status: metav1.ConditionTrue, Reason: "Waiting", Message: "Waiting for namespace transfer operations", ObservedGeneration: req.Generation})
		}
		cutoverCondition(req, false, "TransfersPending", message)
		return false, nil
	}
	meta.RemoveStatusCondition(&req.Status.Conditions, conditionNamespaceTransferWait)
	if s.Verification == nil {
		cutoverCondition(req, false, "CutoverVerifierUnavailable", "Attachment and traffic verification is not configured")
		return false, nil
	}
	ready, message, err = s.Verification.VerifyAttachmentsAndTraffic(ctx, req, batch)
	if err != nil {
		return false, err
	}
	if !ready {
		cutoverCondition(req, false, "VerificationPending", message)
		return false, nil
	}
	cutoverCondition(req, true, "CutoverVerified", "Provider propagation, resource transfers, attachments and traffic are verified")
	return true, nil
}

func validateSwitchedNamespaces(members, switched []string, complete bool) error {
	expected := make(map[string]bool, len(members))
	for _, name := range members {
		if name == "" || expected[name] {
			return fmt.Errorf("namespace batch contains an empty or duplicate member")
		}
		expected[name] = true
	}
	seen := make(map[string]bool, len(switched))
	for _, name := range switched {
		if !expected[name] || seen[name] {
			return fmt.Errorf("provider coordinator returned an unknown or duplicate namespace %q", name)
		}
		seen[name] = true
	}
	if complete && len(seen) != len(expected) {
		return fmt.Errorf("provider coordinator reported complete without every batch namespace")
	}
	return nil
}
func cutoverCondition(req Request, ready bool, reason, message string) {
	state := metav1.ConditionFalse
	if ready {
		state = metav1.ConditionTrue
	}
	if message == "" {
		message = reason
	}
	meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: ConditionNamespaceCutoverReady, Status: state, Reason: reason, Message: message, ObservedGeneration: req.Generation, LastTransitionTime: metav1.Now()})
}

func (p NamespaceExecutePipeline) Reconcile(ctx context.Context, req Request) (Result, error) {
	ready, err := p.Preparation.Check(ctx, req)
	if err != nil {
		if retryableNamespaceStageError(err) {
			preparationCondition(req, false, "PreparationRetrying", "A temporary preparation dependency error will be retried")
			return Result{Outcome: OutcomeInProgress, RequeueAfter: 10 * time.Second}, nil
		}
		return Result{}, err
	}
	if !ready {
		if batch, ok := req.Object.(*api.NamespaceNetworkTransition); ok && batch.Status != nil && batch.Status.EvaluationPreview != nil && batch.Status.EvaluationPreview.ReviewRequired {
			return Result{Outcome: OutcomeNeedsReview}, nil
		}
		return Result{Outcome: OutcomeInProgress, RequeueAfter: 15 * time.Second}, nil
	}
	ready, err = p.Cutover.Check(ctx, req)
	if err != nil {
		if retryableNamespaceStageError(err) {
			cutoverCondition(req, false, "CutoverRetrying", "A temporary cutover dependency error will be retried")
			return Result{Outcome: OutcomeInProgress, RequeueAfter: 10 * time.Second}, nil
		}
		return Result{}, err
	}
	if !ready {
		return Result{Outcome: OutcomeInProgress, RequeueAfter: 10 * time.Second}, nil
	}
	batch := req.Object.(*api.NamespaceNetworkTransition)
	for _, name := range batch.Spec.Namespaces {
		upsertNamespaceStatus(batch.Status, api.NamespaceStatus{Name: name, Phase: api.PhaseCompleted, Reason: "CutoverVerified", Message: "Provider, resource transfers, attachments and traffic are verified"})
	}
	return Result{Outcome: OutcomeSucceeded}, nil
}
