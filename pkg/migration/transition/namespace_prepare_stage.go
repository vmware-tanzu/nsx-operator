/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

const ConditionNamespacePreparationReady = "NamespacePreparationReady"
const ConditionNamespaceFabricReady = "NamespaceFabricReady"

// NamespaceFabricPreparer reconciles the target fabric resources before target
// PLAN. Implementations must use accepted source facts and stable target
// identities, and remain safe to call after partial NSX realization.
type NamespaceFabricPreparer interface {
	PrepareFabric(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)
}

// TargetPlanChecker is supplied by the owner of target validation and PLAN.
type TargetPlanChecker interface {
	CheckTargetAndPlan(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)
}

// VDNMappingPreparer is supplied by WBS 1.4.4 and must re-read live ownership and readiness on every call.
type VDNMappingPreparer interface {
	PrepareAndCheckLinks(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)
}

// StagingReservationGate is supplied by WBS 1.4.5 and refreshes the complete protected source inventory.
type StagingReservationGate interface {
	VerifyStagedReservations(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, string, error)
}

type NamespacePrepareStage struct {
	Fabric       NamespaceFabricPreparer
	Target       TargetPlanChecker
	Mappings     VDNMappingPreparer
	Reservations StagingReservationGate
}

// Check reconstructs the gates in order each time. A true result is only a
// handoff to cutover, never completion of Execute.
func (s NamespacePrepareStage) Check(ctx context.Context, req Request) (bool, error) {
	batch, err := validateNamespaceExecuteRequest(req)
	if err != nil {
		return false, err
	}
	if s.Fabric == nil {
		fabricCondition(req, false, "FabricPreparationUnavailable", "Target fabric preparation is not configured")
		preparationCondition(req, false, "FabricPreparationUnavailable", "Target fabric preparation is not configured")
		return false, nil
	}
	ready, message, err := s.Fabric.PrepareFabric(ctx, req, batch)
	if err != nil {
		fabricCondition(req, false, "FabricPreparationFailed", err.Error())
		return false, err
	}
	if !ready {
		fabricCondition(req, false, "FabricPreparationPending", message)
		preparationCondition(req, false, "FabricPreparationPending", message)
		return false, nil
	}
	fabricCondition(req, true, "FabricReady", "Target fabric identities and dependencies are ready")
	if s.Target == nil {
		preparationCondition(req, false, "TargetPlanUnavailable", "Target validation and PLAN implementation is not configured")
		return false, nil
	}
	ready, message, err = s.Target.CheckTargetAndPlan(ctx, req, batch)
	if err != nil {
		return false, err
	}
	if !ready {
		preparationCondition(req, false, "TargetPlanPending", message)
		return false, nil
	}
	if s.Mappings == nil {
		preparationCondition(req, false, "MappingPreparerUnavailable", "VDN mapping preparer is not configured")
		return false, nil
	}
	ready, message, err = s.Mappings.PrepareAndCheckLinks(ctx, req, batch)
	if err != nil {
		return false, err
	}
	if !ready {
		preparationCondition(req, false, "VDNMappingPending", message)
		return false, nil
	}
	if s.Reservations == nil {
		preparationCondition(req, false, "ReservationVerifierUnavailable", "staging reservation verifier is not configured")
		return false, nil
	}
	ready, reason, message, err := s.Reservations.VerifyStagedReservations(ctx, req, batch)
	if err != nil {
		return false, err
	}
	if !ready {
		if reason == "" {
			reason = "StagingReservationsPending"
		}
		preparationCondition(req, false, reason, message)
		return false, nil
	}
	preparationCondition(req, true, "PreparationReady", "Target plan, VDN mappings and staging reservations are ready")
	return true, nil
}

func validateNamespaceExecuteRequest(req Request) (*api.NamespaceNetworkTransition, error) {
	batch, ok := req.Object.(*api.NamespaceNetworkTransition)
	if !ok || batch == nil || req.Stage != Namespaces || req.Action != api.ActionExecute || req.Status == nil {
		return nil, fmt.Errorf("namespace preparation requires a namespace Execute request and status")
	}
	if batch.UID == "" || !batch.DeletionTimestamp.IsZero() || len(batch.Spec.Namespaces) == 0 || batch.Generation != req.Generation || batch.Spec.Action != api.ActionExecute {
		return nil, fmt.Errorf("namespace Execute batch identity, generation, action or members are invalid")
	}
	if req.Status.LastAction != api.ActionExecute || req.Status.ActionGeneration != req.Generation || (req.Status.ActionState != api.ActionStateRunning && req.Status.ActionState != api.ActionStateFailed) || req.Status.IrreversibleAction != "" {
		return nil, fmt.Errorf("namespace Execute requires its persisted reversible action checkpoint")
	}
	if req.Stage1Transition == nil || req.Stage1Transition.Status == nil {
		return nil, fmt.Errorf("namespace Execute requires the Stage 1 project and shared LB handoff")
	}
	stage1 := req.Stage1Transition.Status
	project := strings.Trim(stage1.TargetNSXProjectPath, "/")
	parts := strings.Split(project, "/")
	if len(parts) != 4 || parts[0] != "orgs" || parts[1] == "" || parts[2] != "projects" || parts[3] == "" || !vpcInProject(stage1.PrimaryVPCPath, project) || !vpcInProject(stage1.LoadBalancerVPCPath, project) {
		return nil, fmt.Errorf("Stage 1 project, primary VPC and shared LB VPC handoff is invalid")
	}
	return batch, nil
}
func vpcInProject(path, project string) bool {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	p := strings.Split(project, "/")
	return len(parts) == 6 && len(p) == 4 && strings.Join(parts[:4], "/") == project && parts[4] == "vpcs" && parts[5] != ""
}
func preparationCondition(req Request, ready bool, reason, message string) {
	state := metav1.ConditionFalse
	if ready {
		state = metav1.ConditionTrue
	}
	if message == "" {
		message = reason
	}
	meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: ConditionNamespacePreparationReady, Status: state, Reason: reason, Message: message, ObservedGeneration: req.Generation, LastTransitionTime: metav1.Now()})
}

func fabricCondition(req Request, ready bool, reason, message string) {
	state := metav1.ConditionFalse
	if ready {
		state = metav1.ConditionTrue
	}
	if message == "" {
		message = reason
	}
	meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: ConditionNamespaceFabricReady, Status: state, Reason: reason, Message: message, ObservedGeneration: req.Generation, LastTransitionTime: metav1.Now()})
}

func retryableNamespaceStageError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsServiceUnavailable(err) || apierrors.IsTooManyRequests(err) {
		return true
	}
	var n net.Error
	// Keep transport-specific temporary errors retryable for existing clients.
	return errors.As(err, &n) && (n.Timeout() || n.Temporary()) //nolint:staticcheck // Some transports still implement this contract.
}

// NamespaceExecutePipeline is the safe default until cutover and its live dependencies are installed.
type NamespaceExecutePipeline struct{ Preparation NamespacePrepareStage }

func (p NamespaceExecutePipeline) Reconcile(ctx context.Context, req Request) (Result, error) {
	_, err := p.Preparation.Check(ctx, req)
	if err != nil {
		if retryableNamespaceStageError(err) {
			preparationCondition(req, false, "PreparationRetrying", "A temporary preparation dependency error will be retried")
			return Result{Outcome: OutcomeInProgress, RequeueAfter: 10 * time.Second}, nil
		}
		return Result{}, err
	}
	return Result{Outcome: OutcomeInProgress, RequeueAfter: 15 * time.Second}, nil
}
