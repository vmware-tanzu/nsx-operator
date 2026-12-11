// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"errors"
	"fmt"
	"time"

	nsxapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
	migrationstatus "github.com/vmware-tanzu/nsx-operator/pkg/migration/status"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

// NamespaceCutoverState comes from the live fabric/mapping and provider
// reconcilers. Frontend is their verified shared LB VPC and frontend IPBlock.
type NamespaceCutoverState struct {
	Prepared bool
	// Targets contains the approved VPC and Subnet mappings for each member.
	// Preparation must verify these mappings before allowing the first provider write.
	Targets  map[string]api.NamespaceVPCTarget
	Frontend reservation.VIPFrontend
}

// NamespaceExecuteHandler gates the provider intent on staged reservations and
// gates workload cutover on the effective configuration published by Net Operator.
type NamespaceExecuteHandler struct {
	Staging   reservation.StagingObserver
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
	if h.Staging.Reader == nil || h.ReadState == nil || h.Writer == nil || h.Cutover == nil {
		return Result{}, fmt.Errorf("namespace Execute requires live staging, preparation, and provider-switch collaborators")
	}
	if meta.IsStatusConditionTrue(req.Status.Conditions, api.ConditionNetworkProviderTransitioned) {
		setNamespaceProviderCondition(req, metav1.ConditionFalse, "ProviderVerificationPending", "Rechecking namespace provider configuration")
	}
	if err := h.checkExecuteCheckpoint(ctx, batch, req.Generation); err != nil {
		return reservationReadError(req, "ExecuteCheckpointCheckFailed", "Could not read or verify the Execute checkpoint", err)
	}
	state, err := h.ReadState(ctx, batch)
	if err != nil {
		return reservationReadError(req, "PreparationCheckFailed", "Could not verify provider and preparation state",
			fmt.Errorf("verifying provider and preparation state: %w", err))
	}
	if !state.Prepared && len(state.Targets) == 0 {
		return reservationWait(req, "PreparationPending", "Waiting for target fabric and VDN mappings"), nil
	}
	changes, checkpoints, err := h.providerChanges(ctx, batch, req.Generation, state.Targets)
	if err != nil {
		return namespaceProviderError(req, "ProviderIntentCheckFailed", err)
	}
	if len(changes) != 0 {
		if !state.Prepared {
			return reservationWait(req, "PreparationPending", "Waiting for target fabric and VDN mappings"), nil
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
	if len(changes) != 0 {
		if err := h.checkExecuteCheckpoint(ctx, batch, req.Generation); err != nil {
			return reservationReadError(req, "ExecuteCheckpointCheckFailed", "Could not read or verify the Execute checkpoint", err)
		}
		meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: "StagedReservationsReady", Status: metav1.ConditionTrue,
			Reason: "ReservationsVerified", Message: "All discovered source addresses have ready staged reservations", ObservedGeneration: req.Generation})
		if len(checkpoints) != 0 {
			for _, checkpoint := range checkpoints {
				if err := migrationstatus.RecordNamespace(batch.Spec.Namespaces, batch.Status, checkpoint); err != nil {
					return Result{}, err
				}
			}
			// The controller persists status before the next reconciliation can write provider intent.
			return namespaceProviderWait(req, "Saving the source network configuration before changing providers"), nil
		}
		for _, change := range changes {
			name := change.supervisor.GetName()
			if err := requireVDSProvider(ctx, h.Staging.Reader, name); err != nil {
				return namespaceProviderError(req, "ProviderIntentCheckFailed", fmt.Errorf("verifying the source provider for namespace %q: %w", name, err))
			}
			if err := h.checkExecuteCheckpoint(ctx, batch, req.Generation); err != nil {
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
	if err := h.checkExecuteCheckpoint(ctx, batch, req.Generation); err != nil {
		return namespaceProviderError(req, "ExecuteCheckpointCheckFailed", err)
	}
	setNamespaceProviderCondition(req, metav1.ConditionTrue, "ProviderVerified", "All namespaces have the effective VPC and legacy VDS provider pair")
	return h.Cutover.Reconcile(ctx, req)
}

func (h NamespaceExecuteHandler) providerChanges(ctx context.Context, batch *api.NamespaceNetworkTransition, generation int64, targets map[string]api.NamespaceVPCTarget) ([]namespaceProviderIntent, []api.NamespaceStatus, error) {
	existing := make(map[string]api.NamespaceStatus, len(batch.Status.NamespaceStatuses))
	for _, entry := range batch.Status.NamespaceStatuses {
		existing[entry.Name] = entry
	}
	var changes []namespaceProviderIntent
	var checkpoints []api.NamespaceStatus
	for _, name := range batch.Spec.Namespaces {
		target, err := normalizeNamespaceTarget(targets[name])
		if err != nil {
			return nil, nil, fmt.Errorf("invalid mapped target for namespace %q: %w", name, err)
		}
		intent, err := readNamespaceProviderIntent(ctx, h.Staging.Reader, name)
		if err != nil {
			return nil, nil, fmt.Errorf("reading provider intent for namespace %q: %w", name, err)
		}
		entry := existing[name]
		checkpoint := entry.ProviderConfiguration
		current := checkpoint != nil && checkpoint.ExecuteGeneration == generation
		if current && (checkpoint.SupervisorNamespaceUID != string(intent.supervisor.GetUID()) || !equality.Semantic.DeepEqual(checkpoint.Target, target)) {
			return nil, nil, fmt.Errorf("SupervisorNamespace %q identity or approved target changed after the provider checkpoint", name)
		}
		if intent.vpc != nil {
			matches, err := intent.matchesVPC(target)
			if err != nil {
				return nil, nil, err
			}
			if !current || !matches {
				return nil, nil, fmt.Errorf("SupervisorNamespace %q already has VPC intent outside the current provider checkpoint", name)
			}
			continue
		}
		if err := requireVDSProvider(ctx, h.Staging.Reader, name); err != nil {
			return nil, nil, fmt.Errorf("verifying the source provider for namespace %q: %w", name, err)
		}
		if intent.vds == nil {
			return nil, nil, namespaceProviderPending(fmt.Sprintf("waiting for Namespace Operator to publish explicit VDS configuration for SupervisorNamespace %q", name))
		}
		if current {
			source, err := savedVDSConfiguration(checkpoint)
			if err != nil {
				return nil, nil, fmt.Errorf("SupervisorNamespace %q: %w", name, err)
			}
			if !equality.Semantic.DeepEqual(intent.vds, source) {
				return nil, nil, fmt.Errorf("SupervisorNamespace %q VDS configuration changed after the provider checkpoint", name)
			}
		} else {
			source, err := intent.snapshotVDS()
			if err != nil {
				return nil, nil, err
			}
			entry.Name = name
			entry.ProviderConfiguration = &api.NamespaceProviderConfiguration{ExecuteGeneration: generation,
				SupervisorNamespaceUID: string(intent.supervisor.GetUID()), VSphereNetworkConfig: source, Target: target}
			checkpoints = append(checkpoints, entry)
		}
		changes = append(changes, intent)
	}
	return changes, checkpoints, nil
}

// The admission webhooks enforce protection from the existing Execute state.
// Verify the durable checkpoint on which permitted controller writes depend.
func (h NamespaceExecuteHandler) checkExecuteCheckpoint(ctx context.Context, batch *api.NamespaceNetworkTransition, generation int64) error {
	return checkNamespaceActionCheckpoint(ctx, h.Staging.Reader, batch, generation, api.ActionExecute)
}

func checkNamespaceActionCheckpoint(ctx context.Context, reader client.Reader, batch *api.NamespaceNetworkTransition, generation int64, action api.Action) error {
	var current api.NamespaceNetworkTransition
	if err := reader.Get(ctx, client.ObjectKeyFromObject(batch), &current); err != nil {
		return err
	}
	if current.UID != batch.UID || current.Generation != generation || current.Spec.Action != action || !current.DeletionTimestamp.IsZero() {
		return fmt.Errorf("namespace %s request %s changed before provider handoff", action, batch.Name)
	}
	status := current.Status
	if status == nil || status.LastAction != action || status.ActionGeneration != generation || status.ObservedGeneration != generation || status.IrreversibleAction != "" ||
		(status.ActionState != api.ActionStateRunning && status.ActionState != api.ActionStateFailed) {
		return fmt.Errorf("namespace %s request %s has no active checkpoint for generation %d", action, batch.Name, generation)
	}
	return nil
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
