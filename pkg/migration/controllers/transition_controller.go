/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

// Package controllers wires stage-specific transitions to the shared engine.
package controllers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/infrastructure"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/namespaces"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/topology"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
)

// Reconciler adapts either cluster-scoped transition kind to the shared engine.
type Reconciler struct {
	client.Client
	// APIReader bypasses the cache for dependency and checkpoint decisions.
	APIReader client.Reader
	Engine    *transition.Engine
	Stage     transition.Stage
	// Infrastructure validates Stage 1 start/resume prerequisites.
	Infrastructure *infrastructure.Service
	// EvaluateResources reconciles preflight resources even if prerequisites fail.
	EvaluateResources func(context.Context, *api.ControlPlaneNetworkTransition) (bool, error)
	// TopologyDiscoverer must read the live VDN/DVPG and shared-consumer graph.
	// Nil keeps namespace actions blocked until the owning discovery task wires it.
	TopologyDiscoverer topology.Discoverer
}

// +kubebuilder:rbac:groups=migration.network.vmware.com,resources=controlplanenetworktransitions;namespacenetworktransitions,verbs=get;list;watch
// +kubebuilder:rbac:groups=migration.network.vmware.com,resources=namespacenetworktransitions,verbs=update
// +kubebuilder:rbac:groups=migration.network.vmware.com,resources=networkresourcetransitions,verbs=get;list;watch
// +kubebuilder:rbac:groups=crd.nsx.vmware.com,resources=subnetipreservations;subnetports;ipaddressallocations,verbs=get;list;watch
// +kubebuilder:rbac:groups=netoperator.vmware.com,resources=vdnsubnetlinks,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=migration.network.vmware.com,resources=controlplanenetworktransitions/status;namespacenetworktransitions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=iaas.vmware.com,resources=supervisornamespaces,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,resourceNames=supervisor-properties,verbs=get,namespace=vmware-system-vks-public
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;create;update,namespace=vmware-system-nsx
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=list,namespace=vmware-system-nsx
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups=iaas.vmware.com,resources=supervisornamespaces,verbs=get
// +kubebuilder:rbac:groups=netoperator.vmware.com,resources=networksettings,verbs=list
// +kubebuilder:rbac:groups=netoperator.vmware.com,resources=workloadnetworkconfigurations,verbs=get
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups=iaas.vmware.com,resources=supervisornamespaces,verbs=get
// +kubebuilder:rbac:groups=vmoperator.vmware.com,resources=virtualmachines,verbs=get;list

// Reconcile persists observed status separately from desired state.
func (r *Reconciler) Reconcile(ctx context.Context, key ctrl.Request) (ctrl.Result, error) {
	unlock := r.Engine.LockReconcile()
	defer unlock()
	var obj client.Object
	switch r.Stage {
	case transition.Infrastructure:
		obj = &api.ControlPlaneNetworkTransition{}
	case transition.Namespaces:
		obj = &api.NamespaceNetworkTransition{}
	default:
		return ctrl.Result{}, fmt.Errorf("unsupported transition stage %q", r.Stage)
	}
	if err := r.reader().Get(ctx, key.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if resource, ok := obj.(*api.ControlPlaneNetworkTransition); ok && r.Engine.Enabled && r.EvaluateResources != nil {
		pending, err := r.EvaluateResources(ctx, resource)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("reconcile infrastructure Evaluate resources: %w", err)
		}
		if pending {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}
	if !obj.GetDeletionTimestamp().IsZero() {
		return r.finalizeNamespaceBatch(ctx, obj)
	}
	if r.Stage == transition.Namespaces && !slices.Contains(obj.GetFinalizers(), api.NamespaceWorkflowCleanupFinalizer) {
		obj.SetFinalizers(append(obj.GetFinalizers(), api.NamespaceWorkflowCleanupFinalizer))
		if err := r.Update(ctx, obj); err != nil {
			return ctrl.Result{}, fmt.Errorf("adding namespace workflow cleanup finalizer: %w", err)
		}
		if err := r.reader().Get(ctx, key.NamespacedName, obj); err != nil {
			return ctrl.Result{}, fmt.Errorf("reading namespace transition after adding cleanup finalizer: %w", err)
		}
	}
	previous := obj.DeepCopyObject()
	var status *api.TransitionStatus
	var action api.Action
	switch resource := obj.(type) {
	case *api.ControlPlaneNetworkTransition:
		if resource.Status == nil {
			resource.Status = &api.ControlPlaneNetworkTransitionStatus{}
		}
		status, action = &resource.Status.TransitionStatus, resource.Spec.Action
	case *api.NamespaceNetworkTransition:
		if resource.Status == nil {
			resource.Status = &api.NamespaceNetworkTransitionStatus{}
		}
		status, action = &resource.Status.TransitionStatus, resource.Spec.Action
	}
	// Terminal batch records are retained for audit after infrastructure finalization.
	// New requests still pass dependency gates; recovery uses action-specific checks.
	if isBatchActionCompleted(r.Stage, status, action, obj.GetGeneration()) {
		batch := obj.(*api.NamespaceNetworkTransition)
		if action != api.ActionRollback || (batch.Status.RollbackComplete && status.ObservedGeneration == obj.GetGeneration()) {
			return ctrl.Result{}, nil
		}
	}
	request := transition.Request{Stage: r.Stage, Object: obj, Action: action, Generation: obj.GetGeneration(), Status: status}
	if r.Stage == transition.Namespaces {
		request.NamespaceTopologyDiscoverer = r.TopologyDiscoverer
	}
	var result transition.Result
	var reconcileErr error
	blocked, err := r.dependencyBlock(ctx, action, status)
	if err != nil {
		return ctrl.Result{}, err
	}
	var startErr error
	if r.Engine.Enabled && !blocked.IsBlocked() &&
		r.Infrastructure != nil && r.Stage == transition.Infrastructure && action != api.ActionRollback {
		completed := status.ActionState == api.ActionStateSucceeded && status.LastAction == action && status.ActionGeneration == obj.GetGeneration()
		if !completed {
			startErr = r.Infrastructure.Check(ctx, obj.(*api.ControlPlaneNetworkTransition))
		}
	}
	if startErr != nil {
		condition := meta.FindStatusCondition(status.Conditions, infrastructure.ConditionReady)
		reason, message := "PrerequisiteCheckFailed", "Infrastructure prerequisites could not be validated"
		if condition != nil {
			reason, message = condition.Reason, condition.Message
		}
		transition.Block(status, obj.GetGeneration(), reason, message)
		if action == api.ActionEvaluate {
			status.Phase = "EvaluationFailed"
		}
		result.RequeueAfter = 30 * time.Second
	} else if r.Engine.Enabled && blocked.IsBlocked() {
		transition.Block(status, obj.GetGeneration(), string(blocked.Reason), blocked.Message)
		result.RequeueAfter = 30 * time.Second
	} else {
		readyForDispatch := true
		// Stage 2 actions read the immutable batch, provider state, and visible
		// shared identities before dispatch. Recovery actions do not require a
		// currently-ready Stage 1, but must classify the live provider state.
		if r.Engine.Enabled && r.Stage == transition.Namespaces &&
			(action == api.ActionEvaluate || action == api.ActionExecute || action == api.ActionRollback) {
			batch := obj.(*api.NamespaceNetworkTransition)
			var preflight preflightOutcome
			var err error
			if action == api.ActionRollback {
				preflight, err = checkNamespaceRollbackPrerequisites(ctx, r.reader(), batch, r.TopologyDiscoverer)
			} else {
				preflight, err = checkNamespaceBatchPrerequisites(ctx, r.reader(), batch, r.TopologyDiscoverer)
			}
			if err != nil {
				return ctrl.Result{}, err
			}
			request.Stage1Transition = preflight.stage1Transition
			request.NamespaceNetworkStates = preflight.namespaceStates
			request.NamespaceTopology = preflight.topologySnapshot
			condition := metav1.Condition{
				Type: api.ConditionBatchPreflight, Status: metav1.ConditionTrue,
				Reason: preflight.reason, Message: preflight.message,
				LastTransitionTime: metav1.Now(), ObservedGeneration: obj.GetGeneration(),
			}
			if !preflight.ready {
				condition.Status = metav1.ConditionFalse
				if status.Phase == api.PhaseExecuting || status.Phase == api.PhaseRollingBack {
					meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: preflight.reason, Message: preflight.message, ObservedGeneration: obj.GetGeneration()})
				} else {
					transition.Block(status, obj.GetGeneration(), preflight.reason, preflight.message)
				}
				result.RequeueAfter = namespacePreflightRequeue
				readyForDispatch = false
			}
			meta.SetStatusCondition(&status.Conditions, condition)
		}
		if readyForDispatch && r.Engine.Enabled && r.Stage == transition.Namespaces &&
			r.Engine.Handlers[transition.Key{Stage: r.Stage, Action: action}] != nil &&
			(action != api.ActionCommit || status.IrreversibleAction != string(api.ActionCommit)) {
			batch := obj.(*api.NamespaceNetworkTransition)
			if identityErr := namespaces.Validate(ctx, r.reader(), batch.Spec.Namespaces); identityErr != nil {
				var unavailable *namespaces.UnavailableError
				if !errors.As(identityErr, &unavailable) {
					return ctrl.Result{}, fmt.Errorf("validating namespace members before %s: %w", action, identityErr)
				}
				transition.Block(status, obj.GetGeneration(), "NamespaceUnavailable",
					fmt.Sprintf("Could not validate namespace members before %s: %v", action, identityErr))
				reconcileErr = fmt.Errorf("validating namespace members before %s: %w", action, identityErr)
				readyForDispatch = false
			}
		}
		if readyForDispatch {
			if err := r.checkCurrentRequest(ctx, request); err != nil {
				return ctrl.Result{}, err
			}
		}
		if readyForDispatch && r.Engine.Enabled && r.Stage == transition.Namespaces && action == api.ActionExecute &&
			r.Engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionExecute}] != nil {
			waiting, err := r.namespaceExecuteBlock(ctx, obj.(*api.NamespaceNetworkTransition))
			if err != nil {
				return ctrl.Result{}, err
			}
			if waiting != "" {
				transition.Block(status, obj.GetGeneration(), "ExecuteInProgress", waiting)
				result.RequeueAfter = 30 * time.Second
			} else {
				result, reconcileErr = r.Engine.Reconcile(ctx, request)
			}
		} else if readyForDispatch && r.Engine.Enabled && r.Stage == transition.Namespaces && action == api.ActionRollback &&
			r.Engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionRollback}] != nil {
			waiting, err := r.namespaceRollbackBlock(ctx, obj.(*api.NamespaceNetworkTransition))
			if err != nil {
				return ctrl.Result{}, err
			}
			if waiting != "" {
				transition.Block(status, obj.GetGeneration(), "ExecuteInProgress", waiting)
				result.RequeueAfter = 30 * time.Second
			} else {
				result, reconcileErr = r.Engine.Reconcile(ctx, request)
			}
		} else if readyForDispatch {
			result, reconcileErr = r.Engine.Reconcile(ctx, request)
		}
	}
	// Persist status mutations even when the engine returned an error so the
	// failed action result remains observable.
	if !equality.Semantic.DeepEqual(previous, obj) {
		if err := r.Status().Update(ctx, obj); err != nil {
			return ctrl.Result{}, fmt.Errorf("persisting transition status: %w", err)
		}
	}
	// The successful status checkpoint owns the accepted SNAT address.
	// Schedule cleanup only after that checkpoint has been persisted.
	if result.Outcome == transition.OutcomeSucceeded && r.Stage == transition.Infrastructure && action == api.ActionEvaluate &&
		r.EvaluateResources != nil && obj.GetAnnotations()[infrastructure.EvaluateResourcesAnnotation] != "" {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{RequeueAfter: result.RequeueAfter}, reconcileErr
}

// Mutation arbitration uses the same ordering at preflight and dispatch. Unknown
// or completed states are not eligible for arbitration and remain protected.
type mutationDecision int

const (
	mutationUnknown mutationDecision = iota
	mutationProceed
	mutationWait
)

type mutationState int

const (
	mutationStateUnknown mutationState = iota
	mutationPendingExecute
	mutationPendingRollback
	mutationOwner
)

func rollbackStarted(status *api.TransitionStatus, generation int64) bool {
	return status != nil && status.LastAction == api.ActionRollback && status.ActionGeneration == generation &&
		(status.ActionState == api.ActionStateRunning || status.ActionState == api.ActionStateFailed)
}

func namespaceMutationState(batch *api.NamespaceNetworkTransition) mutationState {
	if batch == nil || batch.Status == nil {
		return mutationStateUnknown
	}
	status := &batch.Status.TransitionStatus
	if (batch.Spec.Action == api.ActionExecute && namespaceExecuteStarted(status, batch.Generation)) ||
		(batch.Spec.Action == api.ActionRollback && (rollbackStarted(status, batch.Generation) ||
			(status.LastAction == api.ActionRollback && !batch.Status.RollbackComplete))) {
		return mutationOwner
	}
	if isPendingNamespaceExecute(batch) {
		return mutationPendingExecute
	}
	if isPendingNamespaceRollback(batch) {
		return mutationPendingRollback
	}
	return mutationStateUnknown
}

func arbitrateNamespaceMutations(current, other *api.NamespaceNetworkTransition) mutationDecision {
	a, b := namespaceMutationState(current), namespaceMutationState(other)
	if a == mutationStateUnknown || b == mutationStateUnknown {
		return mutationUnknown
	}
	if a == mutationOwner && b == mutationOwner {
		// Recovered clusters can contain more than one durable owner from an
		// older controller or a restored snapshot. Elect one to resume so the
		// global slot cannot deadlock with each owner waiting for the other.
		if current.Name < other.Name {
			return mutationProceed
		}
		return mutationWait
	}
	if a == mutationOwner && b != mutationOwner {
		return mutationProceed
	}
	if b == mutationOwner {
		return mutationWait
	}
	// Recovery of a previous Execute takes precedence over a new Execute.
	if a != b {
		if a == mutationPendingRollback {
			return mutationProceed
		}
		return mutationWait
	}
	// Same-priority pending requests use ascending name order: the smaller
	// name wins at both preflight and the global execution gate.
	if current.Name < other.Name {
		return mutationProceed
	}
	return mutationWait
}

// The reconcile lock covers the live list, checkpoint and status update.
// Unresolved batches retain the global execution slot until Commit or verified Rollback.
func (r *Reconciler) namespaceMutationBlock(ctx context.Context, current *api.NamespaceNetworkTransition) (string, error) {
	var batches api.NamespaceNetworkTransitionList
	if err := r.reader().List(ctx, &batches); err != nil {
		return "", fmt.Errorf("listing NamespaceNetworkTransition objects to check mutation exclusivity: %w", err)
	}
	for i := range batches.Items {
		other := &batches.Items[i]
		if other.Name == current.Name {
			continue
		}
		if !hasUnresolvedMutation(other) {
			continue
		}
		if arbitrateNamespaceMutations(current, other) != mutationProceed {
			return fmt.Sprintf("NamespaceNetworkTransition %q has an unfinished %s; %q must wait", other.Name, other.Spec.Action, current.Name), nil
		}
	}
	return "", nil
}

func (r *Reconciler) namespaceExecuteBlock(ctx context.Context, current *api.NamespaceNetworkTransition, statuses ...*api.TransitionStatus) (string, error) {
	// Some callers supply the status separately from the object.
	if len(statuses) > 0 && statuses[0] != nil && current.Status == nil {
		current = current.DeepCopy()
		current.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: *statuses[0]}
	}
	return r.namespaceMutationBlock(ctx, current)
}

func (r *Reconciler) namespaceRollbackBlock(ctx context.Context, current *api.NamespaceNetworkTransition) (string, error) {
	return r.namespaceMutationBlock(ctx, current)
}

func namespaceExecuteStarted(status *api.TransitionStatus, generation int64) bool {
	return status != nil && status.LastAction == api.ActionExecute && status.ActionGeneration == generation &&
		(status.ActionState == api.ActionStateRunning || status.ActionState == api.ActionStateFailed)
}

func (r *Reconciler) finalizeNamespaceBatch(ctx context.Context, obj client.Object) (ctrl.Result, error) {
	if r.Stage != transition.Namespaces || !slices.Contains(obj.GetFinalizers(), api.NamespaceWorkflowCleanupFinalizer) {
		return ctrl.Result{}, nil
	}
	batch, ok := obj.(*api.NamespaceNetworkTransition)
	if !ok {
		return ctrl.Result{}, fmt.Errorf("namespace workflow cleanup received %T", obj)
	}
	if batch.Status != nil {
		status := &batch.Status.TransitionStatus
		safeEmptyEvaluate := status.LastAction == "" && batch.Spec.Action == api.ActionEvaluate && status.IrreversibleAction == ""
		safeFailedEvaluate := status.LastAction == api.ActionEvaluate && status.IrreversibleAction == "" &&
			status.ActionState == api.ActionStateFailed &&
			status.ActionGeneration == batch.Generation && status.ObservedGeneration == batch.Generation &&
			(status.Phase == api.PhaseEvaluationFailed || status.Phase == api.PhaseFailed)
		safeCompletion := status.ActionState == api.ActionStateSucceeded &&
			status.ActionGeneration == batch.Generation && status.ObservedGeneration == batch.Generation &&
			((status.LastAction == api.ActionCommit && status.IrreversibleAction == string(api.ActionCommit) && status.Phase == api.PhaseCommitted) ||
				(status.LastAction == api.ActionRollback && status.IrreversibleAction == "" && status.Phase == api.PhaseRolledBack) ||
				(status.LastAction == api.ActionEvaluate && status.IrreversibleAction == "" && status.Phase == api.PhaseEvaluated))
		if !safeEmptyEvaluate && !safeFailedEvaluate && !safeCompletion {
			return ctrl.Result{}, fmt.Errorf("refusing to remove namespace transition finalizer while action %q is incomplete", status.LastAction)
		}
		cleanupEvaluateWorkflows := safeEmptyEvaluate || safeFailedEvaluate ||
			(status.LastAction == api.ActionEvaluate && safeCompletion)
		if cleanupEvaluateWorkflows && len(status.NSXWorkflows) != 0 {
			if r.Engine == nil || r.Engine.WorkflowDeleter == nil {
				return ctrl.Result{}, fmt.Errorf("NSX workflow deletion is unavailable during namespace transition cleanup")
			}
			var cleanupErrors []error
			for _, workflow := range status.NSXWorkflows {
				if workflow.WorkflowID == "" {
					cleanupErrors = append(cleanupErrors, fmt.Errorf("namespace transition records an empty NSX workflow ID for VDN %q", workflow.VDNName))
					continue
				}
				if err := r.Engine.WorkflowDeleter.DeleteWorkflow(ctx, workflow.WorkflowID); err != nil {
					cleanupErrors = append(cleanupErrors, fmt.Errorf("deleting NSX workflow %q for VDN %q: %w", workflow.WorkflowID, workflow.VDNName, err))
				}
			}
			if err := errors.Join(cleanupErrors...); err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	obj.SetFinalizers(removeFinalizer(obj.GetFinalizers(), api.NamespaceWorkflowCleanupFinalizer))
	if err := r.Update(ctx, obj); err != nil {
		return ctrl.Result{}, fmt.Errorf("removing namespace workflow cleanup finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

func removeFinalizer(finalizers []string, target string) []string {
	result := make([]string, 0, len(finalizers))
	for _, finalizer := range finalizers {
		if finalizer != target {
			result = append(result, finalizer)
		}
	}
	return result
}

func (r *Reconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// BlockReason identifies why a transition is waiting on a dependency.
type BlockReason string

const (
	ReasonNone                   BlockReason = ""
	ReasonDependencyNotReady     BlockReason = "DependencyNotReady"
	ReasonDependencyNotClosed    BlockReason = "DependencyNotClosed"
	ReasonInfrastructureNotReady BlockReason = "InfrastructureNotReady"
)

// DependencyBlock describes an unsatisfied cross-transition prerequisite.
type DependencyBlock struct {
	Reason  BlockReason
	Message string
}

func (b *DependencyBlock) IsBlocked() bool {
	return b != nil && b.Reason != ReasonNone
}

// isBatchActionCompleted recognizes a terminal action for the current generation.
func isBatchActionCompleted(stage transition.Stage, status *api.TransitionStatus, action api.Action, generation int64) bool {
	if stage != transition.Namespaces || status == nil ||
		status.ActionState != api.ActionStateSucceeded || status.ActionGeneration != generation || status.LastAction != action {
		return false
	}
	switch action {
	case api.ActionExecute:
		return status.Phase == "Completed"
	case api.ActionRollback:
		return status.Phase == "RolledBack"
	case api.ActionCommit:
		return status.Phase == "Committed" && status.IrreversibleAction == string(api.ActionCommit)
	default:
		return false
	}
}

// dependencyBlock checks durable CR records. Mutating handlers must repeat live
// ownership, inventory, and dependency checks immediately before external changes.
func (r *Reconciler) dependencyBlock(ctx context.Context, action api.Action, status *api.TransitionStatus) (*DependencyBlock, error) {
	if !r.Engine.Enabled {
		return nil, nil
	}
	if r.Stage == transition.Infrastructure {
		if status.IrreversibleAction == string(action) {
			return nil, nil // An accepted irreversible operation must remain recoverable.
		}
		if action != api.ActionFinalize {
			return nil, nil
		}
		var batches api.NamespaceNetworkTransitionList
		if err := r.reader().List(ctx, &batches); err != nil {
			return nil, fmt.Errorf("listing namespace transition dependencies: %w", err)
		}
		for i := range batches.Items {
			batch := &batches.Items[i]
			var s *api.TransitionStatus
			if batch.Status != nil {
				s = &batch.Status.TransitionStatus
			}
			rolledBack := batch.Status != nil && batch.Status.RollbackComplete && batchRollbackCheckpointApplies(s, batch.Spec.Action, batch.Generation)
			committed := isBatchActionCompleted(transition.Namespaces, s, api.ActionCommit, batch.Generation) && batch.Spec.Action == api.ActionCommit
			// A fully restored historical namespace batch does not require commit.
			if !batch.DeletionTimestamp.IsZero() || (!rolledBack && !committed) {
				return &DependencyBlock{Reason: ReasonDependencyNotClosed, Message: "Namespace batch " + batch.Name + " must be committed or fully rolled back before infrastructure finalization"}, nil
			}
		}
		return nil, nil
	}
	if action == api.ActionCommit && status.IrreversibleAction == string(api.ActionCommit) {
		return nil, nil // Irreversible commit recovery must not be stranded by Stage 1 changes.
	}
	if action == api.ActionRollback {
		// Namespace recovery may proceed while infrastructure is failed,
		// but not after infrastructure crossed its irreversible boundary.
		var infra api.ControlPlaneNetworkTransition
		if err := r.reader().Get(ctx, types.NamespacedName{Name: api.ControlPlaneNetworkTransitionName}, &infra); err != nil {
			if apierrors.IsNotFound(err) {
				return &DependencyBlock{Reason: ReasonDependencyNotReady, Message: "Infrastructure transition is missing; rollback safety cannot be verified"}, nil
			}
			return nil, err
		}
		if !infra.DeletionTimestamp.IsZero() || (infra.Status != nil && (infra.Status.IrreversibleAction != "" || (infra.Status.LastAction == api.ActionFinalize && infra.Status.ActionState == api.ActionStateSucceeded))) {
			return &DependencyBlock{Reason: ReasonDependencyNotReady, Message: "Infrastructure is being deleted or finalized; namespace rollback is unsafe"}, nil
		}
		return nil, nil
	}
	ready, err := r.infrastructureReady(ctx)
	if err != nil {
		return nil, err
	}
	if !ready {
		return &DependencyBlock{Reason: ReasonInfrastructureNotReady, Message: "Control plane network transition must complete before namespace migration"}, nil
	}
	return nil, nil
}

// batchRollbackCheckpointApplies keeps the restored checkpoint valid during
// Evaluate, but not after a new mutating action is requested. A completed
// Rollback remains valid for its own generation.
func batchRollbackCheckpointApplies(status *api.TransitionStatus, action api.Action, generation int64) bool {
	switch action {
	case api.ActionEvaluate:
		return true
	case api.ActionRollback:
		return isBatchActionCompleted(transition.Namespaces, status, api.ActionRollback, generation)
	default:
		return false
	}
}

func (r *Reconciler) infrastructureReady(ctx context.Context) (bool, error) {
	var resource api.ControlPlaneNetworkTransition
	if err := r.reader().Get(ctx, types.NamespacedName{Name: api.ControlPlaneNetworkTransitionName}, &resource); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("getting infrastructure transition: %w", err)
	}
	status := resource.Status
	if !resource.DeletionTimestamp.IsZero() || status == nil {
		return false, nil
	}
	// An early Finalize request may be waiting for namespace batches. Until it
	// is accepted, the last successful Execute still supplies their infrastructure.
	// Otherwise marking Finalize blocked would deadlock the batches it awaits.
	if resource.Spec.Action == api.ActionFinalize && status.LastAction == api.ActionExecute &&
		status.ActionState == api.ActionStateSucceeded && status.ActionGeneration < resource.Generation && status.IrreversibleAction == "" &&
		meta.IsStatusConditionTrue(status.Conditions, "InfraTransitionComplete") {
		return true, nil
	}
	return status.ActionState == api.ActionStateSucceeded &&
		status.ActionGeneration == resource.Generation && status.LastAction == api.ActionExecute &&
		status.Phase == "InfraTransitionComplete" && meta.IsStatusConditionTrue(status.Conditions, "InfraTransitionComplete"), nil
}

// transitionEvents ignores controller-owned status updates. Checkpoints and
// progress use explicit requeues; errors retain the work queue's retry backoff.
// Metadata updates still wake input waits and lifecycle reconciliation.
func transitionEvents() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		if e.ObjectOld == nil || e.ObjectNew == nil {
			return false
		}
		old, current := e.ObjectOld, e.ObjectNew
		return old.GetUID() != current.GetUID() || old.GetGeneration() != current.GetGeneration() ||
			!equality.Semantic.DeepEqual(old.GetDeletionTimestamp(), current.GetDeletionTimestamp()) ||
			!equality.Semantic.DeepEqual(old.GetFinalizers(), current.GetFinalizers()) ||
			!maps.Equal(transitionAnnotations(old), transitionAnnotations(current)) ||
			!equality.Semantic.DeepEqual(old.GetLabels(), current.GetLabels())
	}}
}

// Internal Evaluate bookkeeping must not queue a new attempt after NeedsInput.
func transitionAnnotations(obj client.Object) map[string]string {
	annotations := obj.GetAnnotations()
	if _, tracked := annotations[infrastructure.EvaluateResourcesAnnotation]; tracked {
		annotations = maps.Clone(annotations)
		delete(annotations, infrastructure.EvaluateResourcesAnnotation)
	}
	return annotations
}

// SetupWithManager registers the stage's independent work queue.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	switch r.Stage {
	case transition.Infrastructure:
		return ctrl.NewControllerManagedBy(mgr).WithEventFilter(transitionEvents()).For(&api.ControlPlaneNetworkTransition{}).Complete(r)
	case transition.Namespaces:
		return ctrl.NewControllerManagedBy(mgr).WithEventFilter(transitionEvents()).For(&api.NamespaceNetworkTransition{}).Complete(r)
	default:
		return fmt.Errorf("unsupported transition stage %q", r.Stage)
	}
}

// checkCurrentRequest avoids dispatching an outdated or deleting transition.
func (r *Reconciler) checkCurrentRequest(ctx context.Context, req transition.Request) error {
	// Re-read intent after action acceptance, before dispatching a handler. Concrete
	// handlers must repeat relevant identity/state checks before external mutations.
	live := req.Object.DeepCopyObject().(client.Object)
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(req.Object), live); err != nil {
		return err
	}
	var action api.Action
	switch v := live.(type) {
	case *api.ControlPlaneNetworkTransition:
		action = v.Spec.Action
	case *api.NamespaceNetworkTransition:
		action = v.Spec.Action
	default:
		return fmt.Errorf("unsupported transition kind %T", live)
	}
	if live.GetUID() != req.Object.GetUID() || live.GetResourceVersion() != req.Object.GetResourceVersion() ||
		live.GetGeneration() != req.Generation || action != req.Action || !live.GetDeletionTimestamp().IsZero() {
		return fmt.Errorf("transition changed before handler dispatch")
	}
	return nil
}
