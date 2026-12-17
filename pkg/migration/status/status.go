/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

// Package status provides shared reporting primitives for migration controllers.
// It records reported outcomes; action dispatch and external effects belong to handlers.
package status

import (
	"fmt"

	"k8s.io/apimachinery/pkg/util/sets"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// Observe records the inspected generation, phase and a condition without
// changing the last accepted action or its execution checkpoint. In particular,
// reporting a blocked request does not turn an older action into a new success.
// SetStatusCondition preserves lastTransitionTime when condition status is unchanged.
func Observe(status *api.TransitionStatus, generation int64, phase string, condition metav1.Condition) error {
	if status == nil {
		return fmt.Errorf("transition status is required")
	}
	if generation < 1 || generation < status.ObservedGeneration || generation < status.ActionGeneration {
		return fmt.Errorf("observed generation %d is invalid or stale", generation)
	}
	if phase == "" || condition.Type == "" || condition.Reason == "" {
		return fmt.Errorf("phase, condition type and reason are required")
	}
	if condition.Status != metav1.ConditionTrue && condition.Status != metav1.ConditionFalse && condition.Status != metav1.ConditionUnknown {
		return fmt.Errorf("invalid condition status %q", condition.Status)
	}
	condition.ObservedGeneration = generation
	status.ObservedGeneration, status.Phase = generation, phase
	meta.SetStatusCondition(&status.Conditions, condition)
	return nil
}

// RecordAction records an action/generation checkpoint and its reported state.
// It does not select an action, advance a phase, or establish an irreversible
// checkpoint. It is shared across CR kinds; typed status writers enforce action scope.
// Rollback is namespace-only. Callers must verify restoration and invalidate the
// previous evaluation before recording Rollback/Succeeded, which reopens input editing.
// Callers must persist Running before executing a newly accepted action.
func RecordAction(status *api.TransitionStatus, action api.Action, state api.ActionState, generation int64) error {
	if status == nil {
		return fmt.Errorf("transition status is required")
	}
	switch action {
	case api.ActionEvaluate, api.ActionExecute, api.ActionRollback, api.ActionCommit, api.ActionFinalize:
	default:
		return fmt.Errorf("invalid action %q", action)
	}
	switch state {
	case api.ActionStateRunning, api.ActionStateSucceeded, api.ActionStateFailed:
	default:
		return fmt.Errorf("invalid action state %q", state)
	}
	if generation < 1 || generation < status.ActionGeneration || generation < status.ObservedGeneration {
		return fmt.Errorf("action generation %d is invalid or stale", generation)
	}
	if status.IrreversibleAction != "" && status.IrreversibleAction != string(action) {
		return fmt.Errorf("only irreversible action %s may resume", status.IrreversibleAction)
	}
	status.LastAction, status.ActionState, status.ActionGeneration = action, state, generation
	status.ObservedGeneration = generation
	return nil
}

// RecordWorkflow merges a VDN's workflow handles without replacing existing ones.
func RecordWorkflow(status *api.TransitionStatus, workflow api.NSXWorkflowStatus) error {
	if status == nil {
		return fmt.Errorf("transition status is required")
	}
	handles := workflow.WorkflowIDs
	if workflow.VDNName == "" || len(handles) == 0 {
		return fmt.Errorf("VDN and workflow IDs are required")
	}
	ids := sets.New(handles...)
	if ids.Has("") || len(ids) != len(handles) {
		return fmt.Errorf("VDN %s has an empty or duplicate workflow ID", workflow.VDNName)
	}
	for i := range status.NSXWorkflows {
		entry := &status.NSXWorkflows[i]
		if entry.VDNName != workflow.VDNName {
			continue
		}
		recorded := entry.RecordedWorkflowIDs()
		ids.Insert(recorded...)
		if len(ids) > 1000 {
			return fmt.Errorf("VDN %s exceeds the workflow limit", workflow.VDNName)
		}
		if entry.WorkflowID != "" || len(ids) != len(recorded) {
			entry.WorkflowID = ""
			entry.WorkflowIDs = sets.List(ids)
		}
		return nil
	}
	if len(status.NSXWorkflows) >= 1000 || len(ids) > 1000 {
		return fmt.Errorf("workflow status exceeds its VDN or workflow limit")
	}
	workflow.WorkflowIDs = sets.List(ids)
	status.NSXWorkflows = append(status.NSXWorkflows, workflow)
	return nil
}

// RecordNamespace updates one namespace's progress, retaining all other records.
// Missing records remain Pending to consumers. A per-namespace outcome never
// promotes the CR-level phase or claims that the entire action succeeded.
func RecordNamespace(batch []string, status *api.NamespaceNetworkTransitionStatus, entry api.NamespaceStatus) error {
	if status == nil {
		return fmt.Errorf("namespace transition status is required")
	}
	member := false
	for _, name := range batch {
		if name == entry.Name {
			member = true
			break
		}
	}
	if entry.Name == "" || !member {
		return fmt.Errorf("namespace %q is outside the transition batch", entry.Name)
	}
	for i := range status.NamespaceStatuses {
		if status.NamespaceStatuses[i].Name == entry.Name {
			status.NamespaceStatuses[i] = entry
			return nil
		}
	}
	status.NamespaceStatuses = append(status.NamespaceStatuses, entry)
	return nil
}
