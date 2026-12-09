/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

// Package transition provides the shared declarative action dispatcher.
package transition

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/topology"
)

// Stage identifies the infrastructure or namespace orchestration boundary.
type Stage string

const (
	// Infrastructure owns control plane transition and cluster finalization.
	Infrastructure Stage = "Infrastructure"
	// Namespaces owns tenant namespace batches.
	Namespaces Stage = "Namespaces"
)

// Request carries a persisted transition to an idempotent action handler.
type Request struct {
	Stage      Stage
	Object     client.Object
	Action     api.Action
	Generation int64
	Status     *api.TransitionStatus
	// Stage1Transition is the persisted Stage 1 handoff for namespace actions.
	// It is a read-only snapshot; handlers must not mutate it or re-discover the
	// shared Project/LB resources independently.
	Stage1Transition *api.ControlPlaneNetworkTransition
	// NamespaceNetworkStates contains the live Namespace identity, desired and
	// effective provider pair, and persisted per-Namespace progress observed by
	// preflight. Handlers must re-read state before external mutations.
	NamespaceNetworkStates []NamespaceNetworkState
	// NamespaceTopology is a fresh preflight snapshot. Handlers must rediscover
	// before external writes instead of treating this snapshot as a lock.
	NamespaceTopology           *topology.BatchSnapshot
	NamespaceTopologyDiscoverer topology.Discoverer
}

// NamespaceNetworkState ties provider/progress observations to a live
// Kubernetes Namespace UID for one immutable transition member.
type NamespaceNetworkState struct {
	Name              string
	UID               types.UID
	DesiredProvider   string
	EffectiveProvider string
	LegacyProvider    string
	Progress          api.NamespaceStatus
	HasProgress       bool
}

// Outcome distinguishes completion, ongoing work, and a wait for administrator input.
type Outcome string

const (
	// OutcomeSucceeded means the requested action completed.
	OutcomeSucceeded Outcome = "Succeeded"
	// OutcomeInProgress means the action needs further reconciliation.
	OutcomeInProgress Outcome = "InProgress"
	// OutcomeCheckpointIrreversible requests persistence of the point of no return.
	// The handler must return before deleting workflows, then resume from that checkpoint.
	OutcomeCheckpointIrreversible Outcome = "CheckpointIrreversible"
	// OutcomeNeedsInput means requiredInputs must be supplied before retrying.
	OutcomeNeedsInput Outcome = "NeedsInput"
	// OutcomeFailed records a terminal action failure without scheduling an automatic retry.
	OutcomeFailed Outcome = "Failed"
	// OutcomeNeedsReview means Execute published a changed preview and stopped
	// before cutover until the caller acknowledges that preview revision.
	OutcomeNeedsReview Outcome = "NeedsReview"
)

// Result reports an explicit execution outcome. A zero outcome is invalid for handlers.
// RequeueAfter applies only to InProgress; NeedsInput and NeedsReview wait for
// an object update from the administrator or caller.
type Result struct {
	Outcome        Outcome
	RequeueAfter   time.Duration
	FailureReason  string
	FailureMessage string
}

type terminalFailure struct{ error }

// TerminalFailure records a failed action without automatically retrying it.
// A subsequent resource update can trigger a new attempt.
func TerminalFailure(err error) error {
	return terminalFailure{err}
}

// Handler performs one resumable action. It must use stable external identifiers
// and tolerate replay after a crash or status update conflict.
// Terminal handler errors are recorded as failed status without an automatic retry.
// Errors classified by IsRetriableError keep the action Running and are returned
// so controller-runtime applies its rate-limited retry backoff.
// Admission webhooks validate action requests before Kubernetes accepts them.
// Handlers inspect existing SubnetPort, NetworkInterface, reservation,
// NetworkResourceTransition and NSX workflow state on every reconciliation. They
// use stable identities for missing resources and verify realized/observed state
// before Succeeded. A lost status write reruns the same level-driven handler;
// there is no per-step journal, stored completion snapshot or status.recovery.
// Commit and Finalize must return CheckpointIrreversible after preflight checks,
// then wait for the persisted irreversibleAction before irreversible changes.
// irreversibleAction is engine-owned; handlers must not assign or clear it.
// Commit handlers must verify approval/onboarding and shared-workflow ownership,
// reconcile deletions from the recorded workflow identities and current NSX state.
type Handler interface {
	Reconcile(context.Context, Request) (Result, error)
}

// Key selects a stage-specific action implementation.
type Key struct {
	Stage  Stage
	Action api.Action
}

// Engine dispatches actions without automatically advancing review gates.
// An empty Handlers map is a safe scaffold: every action reports unavailable.
type Engine struct {
	mu              sync.Mutex
	Enabled         bool
	Handlers        map[Key]Handler
	WorkflowDeleter WorkflowDeleter
}

// LockReconcile serializes the controllers' dependency reads, dispatch, and status writes.
// Execute exclusivity is enforced by the separately supplied admission webhook;
// this mutex serializes reconciles within the elected controller process only.
func (e *Engine) LockReconcile() func() {
	e.mu.Lock()
	return e.mu.Unlock
}

// Reconcile updates shared status and dispatches only a valid, enabled operation.
func (e *Engine) Reconcile(ctx context.Context, req Request) (Result, error) {
	observeGeneration(req.Status, req.Generation)
	if !e.Enabled {
		Block(req.Status, req.Generation, "FeatureDisabled", "Supervisor network migration is disabled")
		return Result{}, nil
	}
	// Reject unknown actions before accepting a completed checkpoint.
	switch req.Action {
	case api.ActionEvaluate, api.ActionExecute, api.ActionRollback, api.ActionCommit, api.ActionFinalize:
	default:
		Block(req.Status, req.Generation, "InvalidAction", "Requested action is not supported")
		return Result{}, nil
	}
	if req.Status.IrreversibleAction != "" && string(req.Action) != req.Status.IrreversibleAction {
		reason := "MigrationCommitted"
		if req.Status.IrreversibleAction == string(api.ActionFinalize) {
			reason = "MigrationFinalized"
		}
		Block(req.Status, req.Generation, reason, "The irreversible checkpoint permits only resuming "+string(req.Status.IrreversibleAction))
		return Result{}, nil
	}
	// Check before the completed-action shortcut as older stored objects may
	// contain rollback checkpoints from before infrastructure rollback was removed.
	if req.Stage == Infrastructure && req.Action == api.ActionRollback {
		Block(req.Status, req.Generation, "InfrastructureRollbackUnsupported", "Infrastructure Rollback is unsupported; retry the failed forward action after remediation or use WCP backup and restore")
		return Result{}, nil
	}
	// A successful Commit or Finalize is authoritative only when its
	// irreversible checkpoint was persisted. Do not allow another action,
	// especially Rollback, to bypass that recovery guard on older status data.
	if (req.Status.LastAction == api.ActionCommit || req.Status.LastAction == api.ActionFinalize) &&
		req.Status.ActionState == api.ActionStateSucceeded &&
		req.Status.IrreversibleAction != string(req.Status.LastAction) {
		message := "Completed irreversible action has no persisted checkpoint; recovery requires investigation"
		Block(req.Status, req.Generation, "MissingIrreversibleCheckpoint", message)
		if req.Status.LastAction == api.ActionCommit {
			commitCondition(req, metav1.ConditionFalse, "MissingIrreversibleCheckpoint", message)
		}
		return Result{}, nil
	}
	// Validate scope before accepting a completed checkpoint, too.
	if (req.Action == api.ActionCommit && req.Stage != Namespaces) || (req.Action == api.ActionFinalize && req.Stage != Infrastructure) {
		Block(req.Status, req.Generation, "InvalidAction", "Requested action is not supported by this transition kind")
		return Result{}, nil
	}
	if req.Status.IrreversibleAction != "" && (req.Status.LastAction != req.Action || req.Status.ActionGeneration != req.Generation) {
		message := "The requested action or generation differs from the persisted irreversible checkpoint"
		Block(req.Status, req.Generation, "IrreversibleCheckpointMismatch", message)
		commitCondition(req, metav1.ConditionFalse, "IrreversibleCheckpointMismatch", message)
		return Result{}, nil
	}
	if req.Status.ActionState == api.ActionStateSucceeded && req.Status.ActionGeneration == req.Generation &&
		req.Status.LastAction == req.Action && rollbackCheckpointVerified(req) {
		req.Status.Phase = completedPhase(req.Stage, req.Action)
		commitCondition(req, metav1.ConditionTrue, "CommitCompleted", "Namespace migration commit completed")
		infraCondition(req, metav1.ConditionTrue, "CutoverVerified", "Control plane infrastructure transition completed")
		condition(req.Status, req.Generation, metav1.ConditionTrue, "ActionCompleted", "Requested migration action completed")
		return Result{Outcome: OutcomeSucceeded}, nil
	}
	if !allowed(req.Stage, req.Action, req.Status.LastAction, req.Status.ActionState) {
		Block(req.Status, req.Generation, "InvalidAction", "Requested action is not permitted by the last action and its execution state")
		return Result{}, nil
	}
	if req.Stage == Namespaces && req.Action == api.ActionExecute {
		if batch, ok := req.Object.(*api.NamespaceNetworkTransition); ok && batch.Status != nil && batch.Status.EvaluationPreview != nil && batch.Status.EvaluationPreview.ReviewRequired {
			preview := batch.Status.EvaluationPreview
			if !namespacePreviewMatchesExecute(preview, req.Generation) {
				Block(req.Status, req.Generation, "StaleReviewPreview", "The reviewed preview belongs to an older spec generation; Rollback and Evaluate the current inputs before retrying Execute")
				return Result{}, nil
			}
			want := strconv.FormatInt(preview.ReviewRevision, 10)
			got := batch.GetAnnotations()[api.AnnotationReviewedPreviewRevision]
			if got != want {
				updateRollbackCheckpoint(req)
				req.Status.LastAction = req.Action
				req.Status.ActionGeneration = req.Generation
				req.Status.Phase = api.PhaseReviewRequired
				req.Status.ActionState = api.ActionStateRunning
				meta.SetStatusCondition(&req.Status.Conditions, ReviewCondition(req.Generation, true, preview.ReviewRevision))
				condition(req.Status, req.Generation, metav1.ConditionFalse, "ReviewRequired", "The current evaluation preview revision has not been acknowledged")
				return Result{Outcome: OutcomeNeedsReview}, nil
			}
			preview.ReviewRequired = false
			meta.SetStatusCondition(&req.Status.Conditions, ReviewCondition(req.Generation, false, preview.ReviewRevision))
		}
	}
	handler := e.Handlers[Key{Stage: req.Stage, Action: req.Action}]
	if handler == nil {
		Block(req.Status, req.Generation, "ActionNotImplemented", "Migration service for the requested action is not implemented")
		return Result{}, nil
	}
	if req.Status.LastAction != req.Action || (req.Status.ActionState != api.ActionStateRunning && req.Status.ActionState != api.ActionStateFailed) || req.Status.ActionGeneration != req.Generation {
		// Return before invoking the handler so the controller persists the
		// checkpoint even if the process crashes during external provisioning.
		// A previous preview may remain visible during a new Evaluate, but its
		// Generation no longer matches the request and cannot authorize Execute.
		updateRollbackCheckpoint(req)
		req.Status.LastAction = req.Action
		req.Status.ActionState = api.ActionStateRunning
		req.Status.ActionGeneration = req.Generation
		req.Status.Phase = activePhase(req.Action)
		infraCondition(req, metav1.ConditionFalse, "CutoverInProgress", "Control plane infrastructure transition is in progress")
		commitCondition(req, metav1.ConditionFalse, "CommitInProgress", "Namespace commit is checkpointed for prerequisite verification")
		condition(req.Status, req.Generation, metav1.ConditionFalse, "InProgress", "Migration action is checkpointed for execution")
		return Result{Outcome: OutcomeInProgress, RequeueAfter: time.Second}, nil
	}
	// A failed attempt already has a durable action/generation checkpoint. Retry
	// it directly so another identical failure does not publish Running/Failed
	// transitions or reset the controller's error backoff.
	updateRollbackCheckpoint(req)
	req.Status.ActionState = api.ActionStateRunning
	req.Status.Phase = activePhase(req.Action)
	irreversible := req.Status.IrreversibleAction
	result, err := handler.Reconcile(ctx, req)
	engineContractError := false
	if req.Status.IrreversibleAction != irreversible {
		// A handler receives mutable status for progress reporting, but cannot
		// create or erase the boundary that authorizes destructive work. Restore
		// the durable value even on failure so recovery remains possible.
		req.Status.IrreversibleAction = irreversible
		err = errors.Join(err, fmt.Errorf("handler must not mutate irreversibleAction; return CheckpointIrreversible to request persistence"))
		engineContractError = true
	}
	if err == nil && result.Outcome != OutcomeSucceeded && result.Outcome != OutcomeInProgress && result.Outcome != OutcomeNeedsInput && result.Outcome != OutcomeNeedsReview && result.Outcome != OutcomeCheckpointIrreversible && result.Outcome != OutcomeFailed {
		err = fmt.Errorf("handler returned invalid outcome %q", result.Outcome)
		engineContractError = true
	}
	if err == nil && result.Outcome == OutcomeNeedsReview && (req.Stage != Namespaces || req.Action != api.ActionExecute) {
		err = fmt.Errorf("action %s in stage %s cannot pause for a namespace execution review", req.Action, req.Stage)
	}
	if err == nil && result.Outcome == OutcomeCheckpointIrreversible && req.Action != api.ActionCommit && req.Action != api.ActionFinalize {
		err = fmt.Errorf("action %s cannot establish an irreversible checkpoint", req.Action)
		engineContractError = true
	}
	if err == nil && result.Outcome == OutcomeSucceeded && (req.Action == api.ActionCommit || req.Action == api.ActionFinalize) && irreversible != string(req.Action) {
		err = fmt.Errorf("action %s cannot succeed without a persisted irreversible checkpoint", req.Action)
		engineContractError = true
	}

	if err != nil {
		if !engineContractError && IsRetriableError(err) {
			reason := "Retrying"
			message := failureMessage(req.Action, err)
			req.Status.ActionState = api.ActionStateRunning
			req.Status.Phase = activePhase(req.Action)
			infraCondition(req, metav1.ConditionFalse, reason, message)
			commitCondition(req, metav1.ConditionFalse, reason, message)
			condition(req.Status, req.Generation, metav1.ConditionFalse, reason, message)
			return Result{}, fmt.Errorf("reconciling %s %s (retryable): %w", req.Stage, req.Action, err)
		}
		req.Status.ActionState = api.ActionStateFailed
		req.Status.Phase = api.PhaseFailed
		if req.Action == api.ActionEvaluate {
			req.Status.Phase = "EvaluationFailed"
			var incompatible *IncompatibleWorkloadError
			if errors.As(err, &incompatible) {
				req.Status.Phase = api.PhaseFailed
			}
		}
		infraCondition(req, metav1.ConditionFalse, "CutoverFailed", "Control plane infrastructure transition failed")
		if req.Action == api.ActionCommit {
			req.Status.Phase = "Committing"
			commitCondition(req, metav1.ConditionFalse, "CommitFailed", "Namespace commit failed; resume Commit from its recorded workflow identities")
		}
		condition(req.Status, req.Generation, metav1.ConditionFalse, "ActionFailed", failureMessage(req.Action, err))
		if engineContractError || (req.Action == api.ActionCommit && irreversible == string(api.ActionCommit)) {
			return Result{}, fmt.Errorf("reconciling %s %s: %w", req.Stage, req.Action, err)
		}
		return Result{}, nil
	}
	switch result.Outcome {
	case OutcomeFailed:
		reason := result.FailureReason
		if reason == "" {
			reason = "ActionFailed"
		}
		message := result.FailureMessage
		if message == "" {
			message = "Migration action failed and requires remediation before retry"
		}
		req.Status.ActionState = api.ActionStateFailed
		req.Status.Phase = api.PhaseFailed
		if req.Action == api.ActionEvaluate {
			req.Status.Phase = "EvaluationFailed"
		}
		infraCondition(req, metav1.ConditionFalse, reason, message)
		commitCondition(req, metav1.ConditionFalse, reason, message)
		condition(req.Status, req.Generation, metav1.ConditionFalse, reason, message)
		return Result{}, nil
	case OutcomeCheckpointIrreversible:
		req.Status.IrreversibleAction = string(req.Action)
		req.Status.ActionState = api.ActionStateRunning
		req.Status.Phase = activePhase(req.Action)
		infraCondition(req, metav1.ConditionFalse, "CutoverInProgress", "Control plane infrastructure transition is in progress")
		commitCondition(req, metav1.ConditionFalse, "CommitInProgress", "Namespace commit has crossed its irreversible checkpoint")
		condition(req.Status, req.Generation, metav1.ConditionFalse, "IrreversibleCheckpoint", "Persist the point of no return before irreversible external changes")
		return Result{Outcome: OutcomeInProgress, RequeueAfter: time.Second}, nil
	case OutcomeNeedsInput:
		req.Status.ActionState = api.ActionStateRunning
		req.Status.Phase = "NeedsInput"
		if req.Action == api.ActionCommit {
			req.Status.Phase = "Committing"
			commitCondition(req, metav1.ConditionFalse, "NeedsInput", "Namespace commit requires administrator input; resume Commit")
		}
		condition(req.Status, req.Generation, metav1.ConditionFalse, "NeedsInput", "Supply the administrator inputs listed in requiredInputs")
		return Result{Outcome: OutcomeNeedsInput}, nil
	case OutcomeNeedsReview:
		batch, ok := req.Object.(*api.NamespaceNetworkTransition)
		if !ok || batch.Status == nil || batch.Status.EvaluationPreview == nil {
			return Result{}, fmt.Errorf("namespace Execute requested review without an evaluation preview")
		}
		preview := batch.Status.EvaluationPreview
		if !namespacePreviewMatchesExecute(preview, req.Generation) || preview.ReviewRevision < 1 {
			return Result{}, fmt.Errorf("namespace Execute requested review for a stale or unversioned evaluation preview")
		}
		preview.ReviewRequired = true
		req.Status.ActionState = api.ActionStateRunning
		req.Status.Phase = api.PhaseReviewRequired
		meta.SetStatusCondition(&req.Status.Conditions, ReviewCondition(req.Generation, true, preview.ReviewRevision))
		condition(req.Status, req.Generation, metav1.ConditionFalse, "ReviewRequired", "Review the updated migration preview, then update the reviewed-preview-revision annotation")
		return Result{Outcome: OutcomeNeedsReview}, nil
	case OutcomeInProgress:
		req.Status.ActionState = api.ActionStateRunning
		req.Status.Phase = activePhase(req.Action)
		infraCondition(req, metav1.ConditionFalse, "CutoverInProgress", "Control plane infrastructure transition is in progress")
		commitCondition(req, metav1.ConditionFalse, "CommitInProgress", "Namespace commit is in progress; inspect irreversibleAction for rollback eligibility")
		condition(req.Status, req.Generation, metav1.ConditionFalse, "InProgress", "Migration action is in progress")
		if result.RequeueAfter <= 0 {
			result.RequeueAfter = 30 * time.Second
		}
		return result, nil
	}
	req.Status.RequiredInputs = nil
	if req.Stage == Namespaces && req.Action == api.ActionRollback {
		setRollbackComplete(req, true)
	}
	req.Status.ActionState = api.ActionStateSucceeded
	req.Status.LastAction = req.Action
	req.Status.ActionGeneration = req.Generation
	req.Status.Phase = completedPhase(req.Stage, req.Action)
	commitCondition(req, metav1.ConditionTrue, "CommitCompleted", "Namespace migration commit completed")
	infraCondition(req, metav1.ConditionTrue, "CutoverVerified", "Control plane infrastructure transition completed")
	condition(req.Status, req.Generation, metav1.ConditionTrue, "ActionCompleted", "Requested migration action completed")
	return Result{Outcome: OutcomeSucceeded}, nil
}

// An old success marker without restoration proof cannot release the batch
// slot. Re-run the idempotent Rollback handler to verify the live state.
func rollbackCheckpointVerified(req Request) bool {
	if req.Stage != Namespaces || req.Action != api.ActionRollback {
		return true
	}
	batch, ok := req.Object.(*api.NamespaceNetworkTransition)
	return ok && batch.Status != nil && batch.Status.RollbackComplete
}

// updateRollbackCheckpoint clears restored-state evidence when a new mutation
// can make the batch differ from its restored baseline.
func updateRollbackCheckpoint(req Request) {
	if req.Stage != Namespaces || (req.Action != api.ActionExecute && req.Action != api.ActionRollback && req.Action != api.ActionCommit) {
		return
	}
	setRollbackComplete(req, false)
}

func setRollbackComplete(req Request, complete bool) {
	if req.Stage != Namespaces {
		return
	}
	if namespaceTransition, ok := req.Object.(*api.NamespaceNetworkTransition); ok && namespaceTransition.Status != nil {
		namespaceTransition.Status.RollbackComplete = complete
	}
}

// failureMessage keeps handler context within the Kubernetes condition message limit.
func failureMessage(action api.Action, err error) string {
	message := fmt.Sprintf("%s failed: %v", action, err)
	const maxMessageBytes = 32768
	if len(message) > maxMessageBytes {
		return strings.ToValidUTF8(message[:maxMessageBytes-3], "") + "..."
	}
	return message
}

// Block records a current prerequisite failure while preserving the last action and its execution state.
func Block(status *api.TransitionStatus, generation int64, reason, message string) {
	observeGeneration(status, generation)
	if status.IrreversibleAction == "" {
		status.Phase = "Blocked"
	}
	condition(status, generation, metav1.ConditionFalse, reason, message)
}

// Input diagnostics describe the inspected spec generation. Discard old hints
// before advancing freshness; handlers may publish revalidated hints afterward.
func observeGeneration(status *api.TransitionStatus, generation int64) {
	if status.ObservedGeneration != generation {
		status.RequiredInputs = nil
		status.OptionalInputs = nil
	}
	status.ObservedGeneration = generation
}

func condition(status *api.TransitionStatus, generation int64, value metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: "Ready", Status: value,
		ObservedGeneration: generation, Reason: reason, Message: message})
}

// infraCondition exposes the design's Stage 1 cutover gate for dependent controllers.
func infraCondition(req Request, value metav1.ConditionStatus, reason, message string) {
	if req.Stage == Infrastructure && req.Action == api.ActionExecute {
		meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: "InfraTransitionComplete", Status: value,
			ObservedGeneration: req.Generation, Reason: reason, Message: message})
	}
}

// commitCondition records batch commit progress without claiming external effects
// until a registered handler confirms that every required workflow is committed.
func commitCondition(req Request, value metav1.ConditionStatus, reason, message string) {
	if req.Stage == Namespaces && req.Action == api.ActionCommit {
		meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: "NamespaceMigrationCommitted", Status: value,
			ObservedGeneration: req.Generation, Reason: reason, Message: message})
	}
}

func allowed(stage Stage, action, last api.Action, state api.ActionState) bool {
	if (action == api.ActionFinalize && stage != Infrastructure) || ((action == api.ActionCommit || action == api.ActionRollback) && stage != Namespaces) {
		return false
	}
	if last == "" {
		return state == "" && action == api.ActionEvaluate
	}
	switch state {
	case api.ActionStateRunning, api.ActionStateFailed:
		return action == last || (action == api.ActionRollback &&
			(last == api.ActionEvaluate || last == api.ActionExecute || last == api.ActionCommit))
	case api.ActionStateSucceeded:
		switch action {
		case api.ActionEvaluate:
			return last == api.ActionEvaluate || last == api.ActionRollback
		case api.ActionExecute:
			return last == api.ActionEvaluate || last == api.ActionExecute
		case api.ActionRollback:
			return last == api.ActionEvaluate || last == api.ActionExecute || last == api.ActionRollback || last == api.ActionCommit
		case api.ActionCommit:
			return last == api.ActionExecute || last == api.ActionCommit
		case api.ActionFinalize:
			return last == api.ActionExecute || last == api.ActionFinalize
		}
	}
	return false
}

func activePhase(action api.Action) string {
	return map[api.Action]string{api.ActionEvaluate: "Evaluating",
		api.ActionExecute: "Executing", api.ActionRollback: "RollingBack", api.ActionCommit: "Committing", api.ActionFinalize: "Finalizing"}[action]
}

func completedPhase(stage Stage, action api.Action) string {
	if action == api.ActionExecute && stage == Infrastructure {
		return "InfraTransitionComplete"
	}
	return map[api.Action]string{api.ActionEvaluate: "Evaluated",
		api.ActionExecute: "Completed", api.ActionRollback: "RolledBack", api.ActionCommit: "Committed", api.ActionFinalize: "Finalized"}[action]
}
