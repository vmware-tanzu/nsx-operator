// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	nsxapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
	migrationstatus "github.com/vmware-tanzu/nsx-operator/pkg/migration/status"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/vdnmapping"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

// NamespaceCutoverState is read from live fabric and provider state. Frontend
// identifies the verified shared LB VPC and frontend IPBlock.
type NamespaceCutoverState struct {
	// Prepared means the target fabric is ready for DVPG conversion.
	Prepared bool
	// SwitchingNamespaces contains only namespaces whose provider change has
	// already been accepted for this transition, as observed on the live objects.
	SwitchingNamespaces []string
	Frontend            reservation.VIPFrontend
}

type NamespaceMappingPreparer interface {
	ReconcileBatchWithCheckpoint(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error)
}

// NamespaceExecuteHandler runs the reservation gate immediately before handing
// off to the provider switch. The downstream handler owns attachment, delegated
// traffic verification and completion of Execute.
type NamespaceExecuteHandler struct {
	Staging reservation.StagingObserver
	// ApprovedPlans reads the immutable snapshot approved for a transition UID
	// and Evaluate generation. The source must fail if that exact approval is
	// unavailable. It must never regenerate the plan from live inventory.
	ApprovedPlans func(ctx context.Context, transitionUID types.UID, evaluateGeneration int64) ([]vdnmapping.VDNPlan, error)
	Mappings      NamespaceMappingPreparer
	// ReadState reads current fabric readiness and provider switch progress.
	ReadState func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error)
	Cutover   Handler
}

func (h NamespaceExecuteHandler) Reconcile(ctx context.Context, req Request) (Result, error) {
	batch, ok := req.Object.(*api.NamespaceNetworkTransition)
	if !ok || batch == nil || req.Status == nil || req.Stage != Namespaces || req.Action != api.ActionExecute {
		return Result{}, fmt.Errorf("namespace Execute requires a NamespaceNetworkTransition and status")
	}
	if len(batch.Spec.Namespaces) == 0 || batch.UID == "" || batch.Status == nil {
		return Result{}, fmt.Errorf("namespace Execute requires a live batch UID, namespace scope, and status")
	}
	if h.Staging.Reader == nil || h.ApprovedPlans == nil || h.Mappings == nil || h.ReadState == nil || h.Cutover == nil {
		return Result{}, fmt.Errorf("namespace Execute requires live staging, preparation, and provider-switch collaborators")
	}
	if _, err := h.readExecuteCheckpoint(ctx, batch, req.Generation); err != nil {
		return reservationReadError(req, "ExecuteCheckpointCheckFailed", "Could not read or verify the Execute checkpoint", err)
	}
	state, err := h.ReadState(ctx, batch)
	if err != nil {
		return reservationReadError(req, "PreparationCheckFailed", "Could not verify provider and preparation state",
			fmt.Errorf("verifying provider and preparation state: %w", err))
	}
	switching := sets.New(state.SwitchingNamespaces...)
	var pending []string
	for _, namespace := range batch.Spec.Namespaces {
		if !switching.Has(namespace) {
			pending = append(pending, namespace)
		}
	}
	if len(pending) != 0 {
		if !state.Prepared {
			return reservationWait(req, "PreparationPending", "Waiting for target fabric"), nil
		}
		ready, err := h.prepareMappings(ctx, batch, req.Generation)
		if err != nil {
			reservationWait(req, "PreparationCheckFailed", "Could not prepare VDN mappings")
			return Result{}, err
		}
		if !ready {
			return reservationWait(req, "PreparationPending", "Waiting for verified VDN mappings and workflow checkpoints"), nil
		}
		observer := h.Staging
		observer.Frontend = state.Frontend
		staged, err := observer.Observe(ctx, pending)
		if err != nil {
			observeErr := fmt.Errorf("observing staged reservations: %w", err)
			if apierrors.IsForbidden(err) {
				observeErr = fmt.Errorf("grant the migration ServiceAccount staging inventory access using build/yaml/migration/rbac-staging in %s: %w",
					reservation.StagingNamespace, observeErr)
			}
			return reservationReadError(req, "ReservationCheckFailed", "Could not read staged reservations", observeErr)
		}
		blockers, err := reservation.CheckNamespaces(ctx, observer.Reader, pending, staged)
		if err != nil {
			return reservationReadError(req, "ReservationCheckFailed", "Could not verify staged reservations",
				fmt.Errorf("verifying staged reservations: %w", err))
		}
		if len(blockers) != 0 {
			first := blockers[0]
			message := first.Reason
			if first.Resource.Name != "" {
				message = fmt.Sprintf("%s (%s)", first.Resource, first.Reason)
			}
			return reservationWait(req, "ReservationsPending", fmt.Sprintf("%d reservation blockers. First: %s", len(blockers), message)), nil
		}
	}
	// Discovery and NSX reads can take time. Recheck the live action before
	// handing off, including when resuming an existing switch.
	live, err := h.readExecuteCheckpoint(ctx, batch, req.Generation)
	if err != nil {
		return reservationReadError(req, "ExecuteCheckpointCheckFailed", "Could not read or verify the Execute checkpoint", err)
	}
	preparation := meta.FindStatusCondition(live.Conditions, workflowPlanCondition)
	if preparation == nil || preparation.ObservedGeneration != req.Generation || preparation.Status != metav1.ConditionTrue {
		return Result{}, fmt.Errorf("namespace Execute cannot hand off cutover without a live verified VDN checkpoint for generation %d", req.Generation)
	}
	if len(pending) != 0 {
		meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: "StagedReservationsReady", Status: metav1.ConditionTrue,
			Reason: "ReservationsVerified", Message: "All discovered source addresses have ready staged reservations", ObservedGeneration: req.Generation})
	}
	return h.Cutover.Reconcile(ctx, req)
}

func (h NamespaceExecuteHandler) prepareMappings(ctx context.Context, batch *api.NamespaceNetworkTransition, generation int64) (bool, error) {
	if generation <= 1 || batch.Status == nil {
		return false, fmt.Errorf("namespace Execute requires a preceding Evaluate generation and status")
	}
	preparation := meta.FindStatusCondition(batch.Status.Conditions, workflowPlanCondition)
	if preparation == nil {
		setWorkflowPlanCheckpoint(&batch.Status.TransitionStatus, generation, false)
		return false, nil
	}
	if preparation.ObservedGeneration != generation {
		return false, fmt.Errorf("namespace Execute has a stale mapping checkpoint for generation %d", preparation.ObservedGeneration)
	}
	// Admission requires a current, successful Evaluate before the Execute
	// action change advances the generation. That identifies the approval.
	plans, err := h.ApprovedPlans(ctx, batch.UID, generation-1)
	if err != nil {
		return false, fmt.Errorf("reading approved VDN plans for transition %s at Evaluate generation %d: %w", batch.UID, generation-1, err)
	}
	if len(plans) == 0 || len(plans) > 1000 {
		return false, fmt.Errorf("namespace Execute requires 1 to 1000 approved VDN plans")
	}
	currentIDs, err := vdnWorkflowIDs(batch.Status.NSXWorkflows)
	if err != nil {
		return false, err
	}
	wasVerified := preparation.Status == metav1.ConditionTrue
	persisted := sets.New(currentIDs...)
	known := persisted.Clone()
	checkpoint := func(id string) (bool, error) {
		if id == "" || len(id) > 256 {
			return false, fmt.Errorf("invalid NSX workflow ID %q", id)
		}
		if persisted.Has(id) {
			status, err := h.readExecuteCheckpoint(ctx, batch, generation)
			if err != nil {
				return false, err
			}
			live := meta.FindStatusCondition(status.Conditions, workflowPlanCondition)
			liveIDs, err := vdnWorkflowIDs(status.NSXWorkflows)
			if err != nil {
				return false, err
			}
			if live == nil || live.ObservedGeneration != generation || !slices.Contains(liveIDs, id) {
				return false, fmt.Errorf("workflow %q has no live preparation checkpoint for generation %d", id, generation)
			}
			return true, nil
		}
		if known.Has(id) {
			return false, nil
		}
		if wasVerified {
			return false, fmt.Errorf("workflow %q was not recorded in verified namespace preparation", id)
		}
		if len(known) >= 1000 {
			return false, fmt.Errorf("namespace Execute exceeds the workflow limit")
		}
		known.Insert(id)
		return false, nil
	}
	results, err := h.Mappings.ReconcileBatchWithCheckpoint(ctx, batch.UID, plans, checkpoint)
	allReady := true
	reported := persisted.Clone()
	for _, plan := range plans {
		result := results[plan.SourceName]
		allReady = allReady && result.Ready
		ids := sets.New[string]()
		for _, id := range result.WorkflowIDs {
			if known.Has(id) {
				ids.Insert(id)
				reported.Insert(id)
			}
		}
		if len(ids) != 0 {
			err = errors.Join(err, migrationstatus.RecordWorkflow(&batch.Status.TransitionStatus, api.NSXWorkflowStatus{
				VDNName: plan.SourceName, WorkflowIDs: sets.List(ids),
			}))
		}
	}
	if !reported.IsSuperset(known) {
		err = errors.Join(err, fmt.Errorf("namespace workflow checkpoint is missing source VDNs for %v", sets.List(known.Difference(reported))))
	}
	ready := err == nil && allReady && len(known) == len(persisted)
	// Live readiness still gates each pending switch. Retain the durable
	// proof required to resume an accepted switch if a later read fails.
	setWorkflowPlanCheckpoint(&batch.Status.TransitionStatus, generation, wasVerified || ready)
	return wasVerified && ready, err
}

// The admission webhooks enforce protection from the existing Execute state.
// Verify the durable checkpoint on which permitted controller writes depend.
func (h NamespaceExecuteHandler) readExecuteCheckpoint(ctx context.Context, batch *api.NamespaceNetworkTransition, generation int64) (*api.NamespaceNetworkTransitionStatus, error) {
	var current api.NamespaceNetworkTransition
	if err := h.Staging.Reader.Get(ctx, client.ObjectKeyFromObject(batch), &current); err != nil {
		return nil, err
	}
	if current.UID != batch.UID || current.Generation != generation || current.Spec.Action != api.ActionExecute || !current.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("namespace Execute request %s changed before provider handoff", batch.Name)
	}
	status := current.Status
	if status == nil || status.LastAction != api.ActionExecute || status.ActionGeneration != generation || status.ObservedGeneration != generation ||
		(status.ActionState != api.ActionStateRunning && status.ActionState != api.ActionStateFailed) {
		return nil, fmt.Errorf("namespace Execute request %s has no active checkpoint for generation %d", batch.Name, generation)
	}
	return status, nil
}

func reservationWait(req Request, reason, message string) Result {
	meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: "StagedReservationsReady", Status: metav1.ConditionFalse,
		Reason: reason, Message: message, ObservedGeneration: req.Generation})
	return Result{Outcome: OutcomeInProgress, RequeueAfter: 15 * time.Second}
}

func reservationReadError(req Request, reason, message string, err error) (Result, error) {
	if retryableReservationRead(err) {
		return reservationWait(req, reason, fmt.Sprintf("%s: %v", message, err)), nil
	}
	reservationWait(req, reason, message)
	return Result{}, err
}

func retryableReservationRead(err error) bool {
	if apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) ||
		utilnet.IsTimeout(err) || utilnet.IsConnectionReset(err) || utilnet.IsConnectionRefused(err) || utilnet.IsHTTP2ConnectionLost(err) {
		return true
	}
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		if utilnet.IsProbableEOF(cause) || nsxutil.ShouldGroundPoint(cause) || nsxutil.ShouldRetry(cause) {
			return true
		}
		switch cause.(type) {
		case nsxapierrors.ServiceUnavailable, *nsxapierrors.ServiceUnavailable, nsxapierrors.TimedOut, *nsxapierrors.TimedOut,
			nsxapierrors.InternalServerError, *nsxapierrors.InternalServerError,
			*nsxutil.ServiceClusterUnavailable, *nsxutil.ServiceUnavailable, *nsxutil.TooManyRequests:
			return true
		}
	}
	return false
}
