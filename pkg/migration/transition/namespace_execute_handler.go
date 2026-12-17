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
	// Targets contains the approved VPC and Subnet mappings for each member.
	// Preparation must verify these mappings before allowing the first provider write.
	Targets  map[string]NamespaceVPCTarget
	Frontend reservation.VIPFrontend
}

type NamespaceMappingPreparer interface {
	ReconcileBatchWithCheckpoint(context.Context, types.UID, []vdnmapping.VDNPlan, vdnmapping.WorkflowCheckpoint) (map[string]vdnmapping.Preparation, error)
}

const namespaceSourceValidatedCondition = "NamespaceSourceValidated"

// NamespaceExecuteHandler gates the provider intent on staged reservations and
// gates workload cutover on the effective configuration published by Net Operator.
type NamespaceExecuteHandler struct {
	Staging reservation.StagingObserver
	// ApprovedPlans reads the immutable snapshot approved for a transition UID
	// and Evaluate generation. The source must fail if that exact approval is
	// unavailable. It must never regenerate the plan from live inventory.
	ApprovedPlans func(ctx context.Context, transitionUID types.UID, evaluateGeneration int64) ([]vdnmapping.VDNPlan, error)
	Mappings      NamespaceMappingPreparer
	// ReadState reads current fabric readiness and provider switch progress.
	ReadState func(context.Context, *api.NamespaceNetworkTransition) (NamespaceCutoverState, error)
	Writer    client.Writer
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
	if h.Staging.Reader == nil || h.ApprovedPlans == nil || h.Mappings == nil || h.ReadState == nil || h.Writer == nil || h.Cutover == nil {
		return Result{}, fmt.Errorf("namespace Execute requires live staging, preparation, and provider-switch collaborators")
	}
	if meta.IsStatusConditionTrue(req.Status.Conditions, api.ConditionNetworkProviderTransitioned) {
		setNamespaceProviderCondition(req, metav1.ConditionFalse, "ProviderVerificationPending", "Rechecking namespace provider configuration")
	}
	live, err := h.readExecuteCheckpoint(ctx, batch, req.Generation)
	if err != nil {
		return reservationReadError(req, "ExecuteCheckpointCheckFailed", "Could not read or verify the Execute checkpoint", err)
	}
	state, err := h.ReadState(ctx, batch)
	if err != nil {
		return reservationReadError(req, "PreparationCheckFailed", "Could not verify provider and preparation state",
			fmt.Errorf("verifying provider and preparation state: %w", err))
	}
	if len(state.Targets) == 0 {
		if state.Prepared {
			if _, err := h.prepareMappings(ctx, batch, req.Generation); err != nil {
				return reservationReadError(req, "PreparationCheckFailed", "Could not prepare VDN mappings", err)
			}
		}
		return reservationWait(req, "PreparationPending", "Waiting for target fabric and VDN mappings"), nil
	}
	validated := namespaceSourceValidated(live.Conditions, req.Generation)
	changes, err := h.providerChanges(ctx, batch, state.Targets, validated)
	if err != nil {
		return namespaceProviderError(req, "ProviderIntentCheckFailed", err)
	}
	if len(changes) != 0 {
		if !state.Prepared {
			return reservationWait(req, "PreparationPending", "Waiting for target fabric"), nil
		}
		ready, err := h.prepareMappings(ctx, batch, req.Generation)
		if err != nil {
			return reservationReadError(req, "PreparationCheckFailed", "Could not prepare VDN mappings", err)
		}
		if !ready {
			return reservationWait(req, "PreparationPending", "Waiting for verified VDN mappings and workflow checkpoints"), nil
		}
		observer := h.Staging
		observer.Frontend = state.Frontend
		pending := make([]string, 0, len(changes))
		for _, change := range changes {
			pending = append(pending, change.supervisor.GetName())
		}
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
	if state.Frontend.VPCPath == "" {
		return namespaceProviderWait(req, "Waiting for the shared load balancer VPC path"), nil
	}
	if !validated {
		if err := h.checkHandoffCheckpoint(ctx, batch, req.Generation); err != nil {
			return reservationReadError(req, "ExecuteCheckpointCheckFailed", "Could not read or verify the Execute checkpoint", err)
		}
		meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: namespaceSourceValidatedCondition, Status: metav1.ConditionTrue,
			Reason: "SourceVerified", Message: "Every namespace has verified VDS intent and retained Networks", ObservedGeneration: req.Generation})
		return namespaceProviderWait(req, "Saving the verified namespace source state before provider changes"), nil
	}
	if len(changes) != 0 {
		meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: "StagedReservationsReady", Status: metav1.ConditionTrue,
			Reason: "ReservationsVerified", Message: "All discovered source addresses have ready staged reservations", ObservedGeneration: req.Generation})
		for _, change := range changes {
			name := change.supervisor.GetName()
			source, err := retainedVDSConfiguration(ctx, h.Staging.Reader, name)
			if err != nil {
				return namespaceProviderError(req, "ProviderIntentCheckFailed", err)
			}
			if !sameVDSConfiguration(change.vds, source) {
				return namespaceProviderError(req, "ProviderIntentCheckFailed", fmt.Errorf("SupervisorNamespace %q VDS configuration differs from retained Networks", name))
			}
			if err := requireVDSProvider(ctx, h.Staging.Reader, name); err != nil {
				return namespaceProviderError(req, "ProviderIntentCheckFailed", fmt.Errorf("verifying the source provider for namespace %q: %w", name, err))
			}
			if err := h.checkHandoffCheckpoint(ctx, batch, req.Generation); err != nil {
				return reservationReadError(req, "ExecuteCheckpointCheckFailed", "Could not read or verify the Execute checkpoint", err)
			}
			if err := change.applyVPC(ctx, h.Writer, state.Targets[name]); err != nil {
				return namespaceProviderError(req, "ProviderIntentFailed", fmt.Errorf("patching SupervisorNamespace %q: %w", name, err))
			}
		}
	}
	for _, namespace := range batch.Spec.Namespaces {
		target := state.Targets[namespace]
		if err := observeNamespaceProvider(ctx, h.Staging.Reader, namespace, state.Frontend.VPCPath, &target); err != nil {
			return namespaceProviderError(req, "ProviderReadFailed", fmt.Errorf("namespace %s: %w", namespace, err))
		}
	}
	if err := h.checkHandoffCheckpoint(ctx, batch, req.Generation); err != nil {
		return namespaceProviderError(req, "ExecuteCheckpointCheckFailed", err)
	}
	setNamespaceProviderCondition(req, metav1.ConditionTrue, "ProviderVerified", "All namespaces have the effective VPC and legacy VDS provider pair")
	return h.Cutover.Reconcile(ctx, req)
}

func (h NamespaceExecuteHandler) providerChanges(ctx context.Context, batch *api.NamespaceNetworkTransition, targets map[string]NamespaceVPCTarget, validated bool) ([]namespaceProviderIntent, error) {
	var changes []namespaceProviderIntent
	for _, name := range batch.Spec.Namespaces {
		target, err := normalizeNamespaceTarget(targets[name])
		if err != nil {
			return nil, fmt.Errorf("invalid mapped target for namespace %q: %w", name, err)
		}
		intent, err := readNamespaceProviderIntent(ctx, h.Staging.Reader, name)
		if err != nil {
			return nil, fmt.Errorf("reading provider intent for namespace %q: %w", name, err)
		}
		source, err := retainedVDSConfiguration(ctx, h.Staging.Reader, name)
		if err != nil {
			return nil, err
		}
		if intent.vpc != nil {
			if !validated {
				return nil, fmt.Errorf("SupervisorNamespace %q already has VPC intent without a verified source checkpoint for this Execute", name)
			}
			matches, err := intent.matchesVPC(target)
			if err != nil {
				return nil, err
			}
			if !matches {
				return nil, fmt.Errorf("SupervisorNamespace %q VPC intent differs from the approved target", name)
			}
			if err := requireMigrationProvider(ctx, h.Staging.Reader, name); err != nil {
				return nil, err
			}
			continue
		}
		if err := requireVDSProvider(ctx, h.Staging.Reader, name); err != nil {
			return nil, fmt.Errorf("verifying source provider for namespace %q: %w", name, err)
		}
		if !sameVDSConfiguration(intent.vds, source) {
			return nil, fmt.Errorf("SupervisorNamespace %q VDS configuration differs from retained Networks", name)
		}
		changes = append(changes, intent)
	}
	return changes, nil
}

func namespaceSourceValidated(conditions []metav1.Condition, generation int64) bool {
	condition := meta.FindStatusCondition(conditions, namespaceSourceValidatedCondition)
	return condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == generation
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
func (h NamespaceExecuteHandler) checkHandoffCheckpoint(ctx context.Context, batch *api.NamespaceNetworkTransition, generation int64) error {
	status, err := h.readExecuteCheckpoint(ctx, batch, generation)
	if err != nil {
		return err
	}
	preparation := meta.FindStatusCondition(status.Conditions, workflowPlanCondition)
	if preparation == nil || preparation.ObservedGeneration != generation || preparation.Status != metav1.ConditionTrue {
		return fmt.Errorf("namespace Execute cannot hand off cutover without a live verified VDN checkpoint for generation %d", generation)
	}
	return nil
}

func (h NamespaceExecuteHandler) readExecuteCheckpoint(ctx context.Context, batch *api.NamespaceNetworkTransition, generation int64) (*api.NamespaceNetworkTransitionStatus, error) {
	return readNamespaceActionCheckpoint(ctx, h.Staging.Reader, batch, generation, api.ActionExecute)
}

func checkNamespaceActionCheckpoint(ctx context.Context, reader client.Reader, batch *api.NamespaceNetworkTransition, generation int64, action api.Action) error {
	_, err := readNamespaceActionCheckpoint(ctx, reader, batch, generation, action)
	return err
}

func readNamespaceActionCheckpoint(ctx context.Context, reader client.Reader, batch *api.NamespaceNetworkTransition, generation int64, action api.Action) (*api.NamespaceNetworkTransitionStatus, error) {
	var current api.NamespaceNetworkTransition
	if err := reader.Get(ctx, client.ObjectKeyFromObject(batch), &current); err != nil {
		return nil, err
	}
	if current.UID != batch.UID || current.Generation != generation || current.Spec.Action != action || !current.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("namespace %s request %s changed before provider handoff", action, batch.Name)
	}
	status := current.Status
	if status == nil || status.LastAction != action || status.ActionGeneration != generation || status.ObservedGeneration != generation || status.IrreversibleAction != "" ||
		(status.ActionState != api.ActionStateRunning && status.ActionState != api.ActionStateFailed) {
		return nil, fmt.Errorf("namespace %s request %s has no active checkpoint for generation %d", action, batch.Name, generation)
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
