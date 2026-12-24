/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

// Package admission validates migration requests before they are persisted.
package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/namespaces"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
)

const TransitionValidationPath = "/validate-migration-transition"

// TransitionValidator validates transition action prerequisites using the old object
// supplied by the API server. Reader is used to find conflicting Execute requests
// across both transition kinds before the new action is persisted.
type TransitionValidator struct {
	Reader         client.Reader
	ControllerUser string
}

func (v TransitionValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.Resource.Group != api.GroupVersion.Group || req.Resource.Version != api.GroupVersion.Version {
		return admission.Errored(http.StatusBadRequest, fmt.Errorf("unexpected migration API resource %s", req.Resource.String()))
	}
	if req.SubResource == "status" {
		if req.Operation != admissionv1.Update || req.Resource.Resource != "namespacenetworktransitions" {
			return admission.Allowed("status update is outside namespace batch validation")
		}
		return validateNamespaceStatusUpdate(req)
	}
	// The action edge belongs to the main resource. Status writes and other
	// operations must not be gated by the previous Evaluate checkpoint.
	if req.Operation != admissionv1.Update && req.Operation != admissionv1.Create && req.Operation != admissionv1.Delete {
		return admission.Allowed("not an action update")
	}
	var oldAction, newAction api.Action
	var oldGeneration int64
	var status *api.TransitionStatus
	var currentUID types.UID
	isNamespace := false
	hasAcceptedSNATAllocation := false
	rollbackComplete := false
	var namespaceNames []string
	var previousNamespaceNames []string
	switch req.Resource.Resource {
	case "controlplanenetworktransitions":
		var oldObj, newObj api.ControlPlaneNetworkTransition
		if err := decodeObjects(req, &oldObj, &newObj); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
		oldAction, newAction, oldGeneration, currentUID = oldObj.Spec.Action, newObj.Spec.Action, oldObj.Generation, oldObj.UID
		if oldObj.Status != nil {
			status = &oldObj.Status.TransitionStatus
			hasAcceptedSNATAllocation = len(oldObj.Status.LBSNATIPAllocations) != 0
		}
	case "namespacenetworktransitions":
		isNamespace = true
		var oldObj, newObj api.NamespaceNetworkTransition
		if err := decodeObjects(req, &oldObj, &newObj); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
		oldAction, newAction, oldGeneration, currentUID = oldObj.Spec.Action, newObj.Spec.Action, oldObj.Generation, oldObj.UID
		namespaceNames = newObj.Spec.Namespaces
		previousNamespaceNames = oldObj.Spec.Namespaces
		if response := validateIdentityAnnotation(oldObj.Annotations, newObj.Annotations, req.Operation, req.UserInfo.Username, v.ControllerUser); response != nil {
			return *response
		}
		if response := validateNamespaceStatusMembership(oldObj.Status, newObj.Status, namespaceNames); response != nil {
			return *response
		}
		if oldObj.Status != nil {
			status = &oldObj.Status.TransitionStatus
			rollbackComplete = oldObj.Status.RollbackComplete
		}
	default:
		return admission.Errored(http.StatusBadRequest, fmt.Errorf("unexpected migration resource %q", req.Resource.Resource))
	}
	if req.Operation == admissionv1.Delete {
		if status == nil || status.LastAction == "" {
			if oldAction == api.ActionExecute || oldAction == api.ActionRollback || oldAction == api.ActionCommit || oldAction == api.ActionFinalize {
				return admission.Denied("Resolve the requested migration action before deleting the transition")
			}
			return admission.Allowed("transition has no action checkpoint")
		}
		if (oldAction == api.ActionExecute || oldAction == api.ActionRollback || oldAction == api.ActionCommit || oldAction == api.ActionFinalize) && status.LastAction != oldAction {
			return admission.Denied("Resolve the requested migration action before deleting the transition")
		}
		if status.LastAction == api.ActionEvaluate {
			if hasAcceptedSNATAllocation {
				return admission.Denied("Resolve the unfinished Evaluate or accepted reservation before deleting the transition")
			}
			if status.Phase == api.PhaseEvaluationFailed && status.ActionState != api.ActionStateRunning {
				// The Evaluate finalizer cleans up tracked workflows and
				// unaccepted allocations after deletion is requested.
				return admission.Allowed("deleting after failed Evaluate with no accepted SNAT reservation")
			}
			if !currentSuccessfulCheckpoint(status, oldGeneration, api.ActionEvaluate) || len(status.RequiredInputs) != 0 {
				return admission.Denied("Resolve the unfinished Evaluate or accepted reservation before deleting the transition")
			}
			return admission.Allowed("current Evaluate completed without an accepted reservation")
		}
		if !currentSuccessfulCheckpoint(status, oldGeneration, status.LastAction) {
			return admission.Denied("Resolve the unfinished migration action before deleting the transition")
		}
		if isNamespace {
			if status.LastAction == api.ActionCommit && status.IrreversibleAction == string(api.ActionCommit) && status.Phase == api.PhaseCommitted {
				return admission.Allowed("namespace batch is committed")
			}
			if status.LastAction == api.ActionRollback && rollbackComplete && status.IrreversibleAction == "" && status.Phase == api.PhaseRolledBack {
				return admission.Allowed("namespace batch is fully rolled back")
			}
			return admission.Denied("Namespace inputs remain protected until the batch is committed or fully rolled back")
		}
		if status.LastAction == api.ActionFinalize && status.IrreversibleAction == string(api.ActionFinalize) && status.Phase == api.PhaseFinalized {
			return admission.Allowed("infrastructure transition is finalized")
		}
		return admission.Denied("Infrastructure transition must be finalized before deletion")
	}
	if req.Operation == admissionv1.Create {
		if newAction != api.ActionEvaluate {
			return admission.Denied("A transition must start with Evaluate")
		}
		if isNamespace && len(namespaceNames) != 0 {
			if v.Reader == nil {
				return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("namespace lifecycle reader is not configured"))
			}
			if response := validateNamespaceMembers(ctx, v.Reader, namespaceNames); response != nil {
				return *response
			}
		}
		return admission.Allowed("new transition starts with Evaluate")
	}
	if isNamespace && !sameNamespaceMembers(previousNamespaceNames, namespaceNames) {
		if response := validateNamespaceMembershipChange(oldAction, newAction, oldGeneration, status, rollbackComplete, previousNamespaceNames, namespaceNames); response != nil {
			return *response
		}
	}
	// Status-only updates and unchanged actions must remain recoverable even
	// when the stored request is blocked or has a historical checkpoint.
	if oldAction == newAction {
		return admission.Allowed("action unchanged")
	}
	if oldAction == api.ActionEvaluate && newAction == api.ActionExecute {
		if !currentSuccessfulCheckpoint(status, oldGeneration, api.ActionEvaluate) || status.ObservedGeneration != oldGeneration || len(status.RequiredInputs) != 0 {
			return admission.Denied("Complete Evaluate successfully for the current inputs before requesting Execute")
		}
		if v.Reader == nil {
			return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("migration Execute exclusivity reader is not configured"))
		}
		if currentUID == "" {
			return admission.Errored(http.StatusBadRequest, fmt.Errorf("the existing migration transition has no UID"))
		}
		if isNamespace {
			if len(namespaceNames) != 0 {
				if response := validateNamespaceMembers(ctx, v.Reader, namespaceNames); response != nil {
					return *response
				}
			}
			complete, err := stageOneComplete(ctx, v.Reader)
			if err != nil {
				return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("checking Stage 1 migration completion: %w", err))
			}
			if !complete {
				return admission.Denied("Stage 1 infrastructure migration must complete before requesting namespace Execute")
			}
		}
		conflict, err := findConflictingExecute(ctx, v.Reader, currentUID)
		if err != nil {
			return admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("checking active migration Execute requests: %w", err))
		}
		if conflict != "" {
			return admission.Denied(fmt.Sprintf("Migration transition %s still holds the migration slot", conflict))
		}
		return admission.Allowed("current Evaluate succeeded")
	}
	if oldAction == api.ActionExecute && newAction == api.ActionRollback && isNamespace && status != nil &&
		status.LastAction == api.ActionExecute && oldGeneration > 0 &&
		status.ActionGeneration == oldGeneration && status.ObservedGeneration == oldGeneration &&
		status.IrreversibleAction == "" &&
		(status.ActionState == api.ActionStateRunning || status.ActionState == api.ActionStateFailed || status.ActionState == api.ActionStateSucceeded) {
		return admission.Allowed("namespace Execute may be rolled back before Commit")
	}
	if oldAction == api.ActionCommit && newAction == api.ActionRollback && isNamespace && status != nil &&
		status.IrreversibleAction == "" && oldGeneration > 1 {
		commitPreflight := status.LastAction == api.ActionCommit && status.ActionGeneration == oldGeneration &&
			status.ObservedGeneration == oldGeneration &&
			(status.ActionState == api.ActionStateRunning || status.ActionState == api.ActionStateFailed)
		// Commit may be queued or Blocked before the engine records its
		// checkpoint. The immediately preceding successful Execute still owns
		// the batch, even if the controller observed the Commit generation.
		commitRequested := status.LastAction == api.ActionExecute && status.ActionState == api.ActionStateSucceeded &&
			status.ActionGeneration == oldGeneration-1 &&
			(status.ObservedGeneration == oldGeneration-1 || status.ObservedGeneration == oldGeneration) &&
			(status.Phase == api.PhaseCompleted || status.Phase == api.PhaseBlocked)
		if commitPreflight || commitRequested {
			return admission.Allowed("namespace Commit may be rolled back before its irreversible checkpoint")
		}
	}
	if oldAction == api.ActionExecute && newAction == api.ActionCommit && isNamespace {
		if currentSuccessfulCheckpoint(status, oldGeneration, api.ActionExecute) && status.Phase == api.PhaseCompleted && status.IrreversibleAction == "" {
			return admission.Allowed("current namespace Execute succeeded")
		}
	}
	if oldAction == api.ActionExecute && newAction == api.ActionFinalize && !isNamespace {
		if currentSuccessfulCheckpoint(status, oldGeneration, api.ActionExecute) && status.Phase == api.PhaseInfraTransitionComplete && status.IrreversibleAction == "" {
			return admission.Allowed("current infrastructure Execute succeeded")
		}
	}
	if oldAction == api.ActionRollback && newAction == api.ActionEvaluate && isNamespace {
		if currentSuccessfulCheckpoint(status, oldGeneration, api.ActionRollback) && status.Phase == api.PhaseRolledBack && rollbackComplete && status.IrreversibleAction == "" {
			return admission.Allowed("whole-batch rollback succeeded; inputs may be evaluated again")
		}
		return admission.Denied("Complete and verify whole-batch Rollback, including rollbackComplete, before requesting Evaluate")
	}
	return admission.Denied(fmt.Sprintf("Illegal action change from %s to %s", oldAction, newAction))
}

// Status records for removed members may remain briefly after a spec edit so
// the controller can prune them. Updates may retain those exact old records,
// but cannot introduce a new record outside the current batch.
func validateNamespaceStatusUpdate(req admission.Request) admission.Response {
	var oldObj, newObj api.NamespaceNetworkTransition
	if err := decodeObjects(req, &oldObj, &newObj); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if response := validateNamespaceStatusMembership(oldObj.Status, newObj.Status, newObj.Spec.Namespaces); response != nil {
		return *response
	}
	return admission.Allowed("namespace status records match batch membership or are unchanged historical records")
}

func validateNamespaceStatusMembership(oldStatus, newStatus *api.NamespaceNetworkTransitionStatus, members []string) *admission.Response {
	if newStatus == nil {
		return nil
	}
	memberSet := make(map[string]struct{}, len(members))
	for _, name := range members {
		memberSet[name] = struct{}{}
	}
	oldStatuses := make(map[string]api.NamespaceStatus)
	if oldStatus != nil {
		for _, entry := range oldStatus.NamespaceStatuses {
			oldStatuses[entry.Name] = entry
		}
	}
	for _, entry := range newStatus.NamespaceStatuses {
		if _, member := memberSet[entry.Name]; member {
			continue
		}
		if old, existed := oldStatuses[entry.Name]; !existed || old != entry {
			response := admission.Denied(fmt.Sprintf("status for Namespace %q is outside the batch and is not an unchanged historical record", entry.Name))
			return &response
		}
	}
	return nil
}

func validateIdentityAnnotation(oldAnnotations, newAnnotations map[string]string, operation admissionv1.Operation, username, controllerUser string) *admission.Response {
	oldValue := oldAnnotations[namespaces.IdentityAnnotation]
	newValue := newAnnotations[namespaces.IdentityAnnotation]
	if operation == admissionv1.Create {
		if newValue == "" {
			return nil
		}
		response := admission.Denied("namespace identity annotation is controller-managed")
		return &response
	}
	if operation == admissionv1.Delete || oldValue == newValue {
		return nil
	}
	if oldValue == "" && newValue != "" && controllerUser != "" && username == controllerUser {
		return nil
	}
	response := admission.Denied("namespace identity annotation is controller-managed and cannot be changed")
	return &response
}

func validateNamespaceMembershipChange(oldAction, newAction api.Action, generation int64, status *api.TransitionStatus, rollbackComplete bool, oldMembers, newMembers []string) *admission.Response {
	deny := func(message string) *admission.Response {
		response := admission.Denied(message)
		return &response
	}
	if len(newMembers) == 0 {
		return deny("A Namespace transition batch must contain at least one Namespace")
	}
	if !isStrictSubset(newMembers, oldMembers) {
		return deny("Existing Namespace batch membership can only be reduced; members cannot be added")
	}
	if namespaceRemovalAllowed(oldAction, newAction, generation, status, rollbackComplete) {
		return nil
	}
	return deny("Namespaces may be removed only after an unsuccessful Evaluate or when requesting Evaluate after verified whole-batch Rollback")
}

func isStrictSubset(next, previous []string) bool {
	previousMembers := make(map[string]struct{}, len(previous))
	for _, name := range previous {
		previousMembers[name] = struct{}{}
	}
	if len(previousMembers) != len(previous) {
		return false
	}
	nextMembers := make(map[string]struct{}, len(next))
	for _, name := range next {
		if _, found := previousMembers[name]; !found {
			return false
		}
		if _, duplicate := nextMembers[name]; duplicate {
			return false
		}
		nextMembers[name] = struct{}{}
	}
	return len(nextMembers) < len(previousMembers)
}

func namespaceRemovalAllowed(oldAction, newAction api.Action, generation int64, status *api.TransitionStatus, rollbackComplete bool) bool {
	if newAction != api.ActionEvaluate || status == nil || status.IrreversibleAction != "" {
		return false
	}
	if (oldAction == api.ActionRollback || oldAction == api.ActionEvaluate) && rollbackComplete &&
		status.LastAction == api.ActionRollback && status.ActionState == api.ActionStateSucceeded &&
		status.ActionGeneration == status.ObservedGeneration && status.Phase == api.PhaseRolledBack {
		// The first Evaluate request increments the generation. Further membership
		// edits are allowed until its controller begins the new evaluation.
		return status.ActionGeneration <= generation
	}
	if oldAction != api.ActionEvaluate || status.ObservedGeneration != generation {
		return false
	}
	switch status.Phase {
	case api.PhaseNeedsInput, api.PhaseBlocked:
		return true
	case api.PhaseEvaluationFailed:
		return status.ActionState != api.ActionStateRunning
	default:
		return false
	}
}

func sameNamespaceMembers(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	counts := make(map[string]int, len(left))
	for _, name := range left {
		counts[name]++
	}
	for _, name := range right {
		if counts[name] == 0 {
			return false
		}
		counts[name]--
	}
	return true
}

func stageOneComplete(ctx context.Context, reader client.Reader) (bool, error) {
	transition := &api.ControlPlaneNetworkTransition{}
	if err := reader.Get(ctx, types.NamespacedName{Name: api.ControlPlaneNetworkTransitionName}, transition); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if transition.DeletionTimestamp != nil || transition.Status == nil {
		return false, nil
	}
	status := &transition.Status.TransitionStatus
	if status.Phase == api.PhaseInfraTransitionComplete {
		return currentSuccessfulCheckpoint(status, transition.Generation, api.ActionExecute), nil
	}
	if status.Phase == api.PhaseFinalizing || status.Phase == api.PhaseFinalized {
		for _, condition := range status.Conditions {
			if condition.Type == api.ConditionInfraTransitionComplete && condition.Status == "True" &&
				condition.ObservedGeneration > 0 && condition.ObservedGeneration <= transition.Generation {
				return true, nil
			}
		}
	}
	return false, nil
}

func findConflictingExecute(ctx context.Context, reader client.Reader, currentUID types.UID) (string, error) {
	conflicts := make([]string, 0)
	controlPlaneTransitions := &api.ControlPlaneNetworkTransitionList{}
	if err := reader.List(ctx, controlPlaneTransitions); err != nil {
		return "", fmt.Errorf("listing control-plane transitions: %w", err)
	}
	for i := range controlPlaneTransitions.Items {
		other := &controlPlaneTransitions.Items[i]
		var otherStatus *api.TransitionStatus
		if other.Status != nil {
			otherStatus = &other.Status.TransitionStatus
		}
		if other.UID != currentUID && executeOccupiesTransition(other.Spec.Action, otherStatus) {
			conflicts = append(conflicts, "controlplanenetworktransitions/"+other.Name)
		}
	}

	namespaceTransitions := &api.NamespaceNetworkTransitionList{}
	if err := reader.List(ctx, namespaceTransitions); err != nil {
		return "", fmt.Errorf("listing namespace transitions: %w", err)
	}
	for i := range namespaceTransitions.Items {
		other := &namespaceTransitions.Items[i]
		var otherStatus *api.TransitionStatus
		if other.Status != nil {
			otherStatus = &other.Status.TransitionStatus
		}
		if other.UID != currentUID && (transition.NamespaceBatchUnresolved(other) ||
			(other.Spec.Action == api.ActionExecute && other.DeletionTimestamp.IsZero() && executeOccupiesTransition(other.Spec.Action, otherStatus))) {
			conflicts = append(conflicts, "namespacenetworktransitions/"+other.Name)
		}
	}
	if len(conflicts) == 0 {
		return "", nil
	}
	sort.Strings(conflicts)
	return conflicts[0], nil
}

func executeOccupiesTransition(action api.Action, status *api.TransitionStatus) bool {
	if action == api.ActionExecute && (status == nil || !terminalExecutePhase(status.Phase)) {
		return true
	}
	// Rollback is the recovery path for a partial Execute. Keep the same
	// transition occupied until the whole batch has been verified RolledBack.
	if action == api.ActionRollback && (status == nil || status.Phase != api.PhaseRolledBack) {
		return true
	}
	return status != nil && status.LastAction == api.ActionExecute && status.ActionState == api.ActionStateRunning
}

func terminalExecutePhase(phase string) bool {
	switch phase {
	case api.PhaseInfraTransitionComplete, api.PhaseFinalizing, api.PhaseCompleted, api.PhaseCommitted, api.PhaseRolledBack, api.PhaseFinalized:
		return true
	default:
		return false
	}
}

func currentSuccessfulCheckpoint(status *api.TransitionStatus, generation int64, action api.Action) bool {
	return status != nil && generation > 0 && status.LastAction == action &&
		status.ActionState == api.ActionStateSucceeded && status.ActionGeneration == generation &&
		status.ObservedGeneration == generation
}

func decodeObjects(req admission.Request, oldObj, newObj any) error {
	if (req.Operation != admissionv1.Delete && len(req.Object.Raw) == 0) ||
		(req.Operation != admissionv1.Create && len(req.OldObject.Raw) == 0) {
		return fmt.Errorf("the admission request is missing a required object")
	}
	if req.Operation != admissionv1.Create {
		if err := json.Unmarshal(req.OldObject.Raw, oldObj); err != nil {
			return fmt.Errorf("invalid old object: %w", err)
		}
	}
	if req.Operation != admissionv1.Delete {
		if err := json.Unmarshal(req.Object.Raw, newObj); err != nil {
			return fmt.Errorf("invalid new object: %w", err)
		}
	}
	return nil
}

func validateNamespaceMembers(ctx context.Context, reader client.Reader, names []string) *admission.Response {
	if err := namespaces.Validate(ctx, reader, names); err != nil {
		var unavailable *namespaces.UnavailableError
		if errors.As(err, &unavailable) {
			response := admission.Denied(fmt.Sprintf("Namespace batch members are unavailable: %v", err))
			return &response
		}
		response := admission.Errored(http.StatusServiceUnavailable, fmt.Errorf("validating namespace batch members: %w", err))
		return &response
	}
	return nil
}
