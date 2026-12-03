/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package infrastructure

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

const (
	EvaluateResourcesAnnotation = "migration.network.vmware.com/evaluate-resources"
	evaluateResourcesFinalizer  = "migration.network.vmware.com/evaluate-resources"
	evaluateRetryAnnotation     = "migration.network.vmware.com/retry-evaluate"
)

// +kubebuilder:rbac:groups=migration.network.vmware.com,resources=controlplanenetworktransitions,verbs=patch

// Store the generation, workflow IDs, and VIP probe position before the
// corresponding side effects so a restart can resume or clean up safely.
type evaluateResources struct {
	Generation int64    `json:"generation"`
	Workflows  []string `json:"workflows,omitempty"`
	VIPPool    string   `json:"vipPool,omitempty"`
	NextVIP    int      `json:"nextVIP,omitempty"`
	RetryToken string   `json:"retryToken,omitempty"`
}

func newEvaluateResources(resource *api.ControlPlaneNetworkTransition) *evaluateResources {
	return &evaluateResources{Generation: resource.Generation, RetryToken: resource.Annotations[evaluateRetryAnnotation]}
}

func readEvaluateResources(resource *api.ControlPlaneNetworkTransition) (evaluateResources, error) {
	var state evaluateResources
	if value := resource.Annotations[EvaluateResourcesAnnotation]; value != "" {
		if err := json.Unmarshal([]byte(value), &state); err != nil {
			return state, fmt.Errorf("decode tracked Evaluate resources: %w", err)
		}
	}
	return state, nil
}

func patchEvaluateResources(ctx context.Context, c client.Client, resource *api.ControlPlaneNetworkTransition, state *evaluateResources) error {
	updated := resource.DeepCopy()
	if state == nil {
		delete(updated.Annotations, EvaluateResourcesAnnotation)
		controllerutil.RemoveFinalizer(updated, evaluateResourcesFinalizer)
	} else {
		value, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if updated.Annotations == nil {
			updated.Annotations = make(map[string]string)
		}
		updated.Annotations[EvaluateResourcesAnnotation] = string(value)
		controllerutil.AddFinalizer(updated, evaluateResourcesFinalizer)
	}
	if err := c.Patch(ctx, updated, client.MergeFromWithOptions(resource, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	// Keep the resource version for the controller's subsequent status update.
	resource.ObjectMeta = updated.ObjectMeta
	return nil
}

// ReconcileResources runs before prerequisite checks, including on deletion.
// Avoid releasing an accepted reservation: it can back the migrated LB even
// after the transition is finalized and deleted.
func (handler RuntimeEvaluateHandler) ReconcileResources(ctx context.Context, resource *api.ControlPlaneNetworkTransition) (bool, error) {
	evaluating := resource.Spec.Action == api.ActionEvaluate && resource.DeletionTimestamp.IsZero()
	if !controllerutil.ContainsFinalizer(resource, evaluateResourcesFinalizer) {
		return false, nil
	}
	state, err := readEvaluateResources(resource)
	if err != nil {
		return false, err
	}
	superseded := !evaluating || state.Generation != resource.Generation
	completed, failedDVPGs := recordedEvaluateOutcome(resource)
	retryToken := resource.Annotations[evaluateRetryAnnotation]
	retryDVPGs := failedDVPGs && retryToken != "" && retryToken != state.RetryToken
	if !superseded && !completed && !retryDVPGs {
		return false, nil
	}
	if superseded || completed {
		pending, err := handler.deleteUnacceptedAllocations(ctx, resource)
		if pending || err != nil {
			return pending, err
		}
	}
	if len(state.Workflows) > 0 {
		clients, err := handler.LoadClients(ctx)
		if err != nil {
			return false, fmt.Errorf("authenticate to clean up NSX validation workflows: %w", err)
		}
		validationAPI, err := NewNSXDVPGValidationAPI(clients.NSX)
		if err != nil {
			return false, err
		}
		if err := deleteTrackedWorkflows(ctx, validationAPI, string(resource.UID), state); err != nil {
			return false, err
		}
	}
	switch {
	case !evaluating || completed:
		return false, patchEvaluateResources(ctx, handler.KubernetesClient, resource, nil)
	case superseded:
		return false, patchEvaluateResources(ctx, handler.KubernetesClient, resource, newEvaluateResources(resource))
	default:
		state.Workflows = nil
		state.RetryToken = retryToken
		return false, patchEvaluateResources(ctx, handler.KubernetesClient, resource, &state)
	}
}

// Use the persisted outcome to keep failed validation available for review
// until the request is superseded or the administrator asks to retry it.
func recordedEvaluateOutcome(resource *api.ControlPlaneNetworkTransition) (completed, failedDVPGs bool) {
	status := resource.Status
	if status == nil || status.LastAction != api.ActionEvaluate || status.ActionGeneration != resource.Generation ||
		status.ObservedGeneration != resource.Generation {
		return false, false
	}
	if status.ActionState == api.ActionStateSucceeded {
		return true, false
	}
	validation := meta.FindStatusCondition(status.Conditions, ConditionDVPGConversionValidated)
	return false, status.ActionState == api.ActionStateFailed && validation != nil &&
		validation.ObservedGeneration == resource.Generation && validation.Status == metav1.ConditionFalse
}

func (handler RuntimeEvaluateHandler) trackWorkflows(ctx context.Context, resource *api.ControlPlaneNetworkTransition, ids []string) error {
	state, err := readEvaluateResources(resource)
	if err != nil {
		return err
	}
	if state.Generation != resource.Generation {
		return fmt.Errorf("Evaluate resource tracking is not initialized for this generation")
	}
	count := len(state.Workflows)
	for _, id := range ids {
		if !slices.Contains(state.Workflows, id) {
			state.Workflows = append(state.Workflows, id)
		}
	}
	if len(state.Workflows) == count {
		return nil
	}
	return patchEvaluateResources(ctx, handler.KubernetesClient, resource, &state)
}

func (handler RuntimeEvaluateHandler) deleteUnacceptedAllocations(ctx context.Context, resource *api.ControlPlaneNetworkTransition) (bool, error) {
	var allocations netop.IPAddressAllocationList
	if err := handler.KubernetesReader.List(ctx, &allocations, client.InNamespace(handler.NetOperatorNamespace),
		client.MatchingLabels{sourceSNATOwnerLabel: string(resource.UID)}); err != nil {
		return false, err
	}
	pending := false
	for i := range allocations.Items {
		allocation := &allocations.Items[i]
		if !isSourceAllocation(allocation, resource) {
			continue
		}
		if resource.Status != nil && slices.ContainsFunc(resource.Status.LBSNATIPAllocations, func(accepted api.IPAllocationStatus) bool {
			return accepted.AllocationRef != nil && accepted.AllocationRef.Name == allocation.Name && accepted.AllocationRef.Namespace == allocation.Namespace
		}) {
			continue
		}
		if err := deleteSourceAllocation(ctx, handler.KubernetesClient, allocation); err != nil {
			return false, err
		}
		pending = true
	}
	return pending, nil
}

func deleteSourceAllocation(ctx context.Context, c client.Client, allocation *netop.IPAddressAllocation) error {
	if !allocation.DeletionTimestamp.IsZero() {
		return nil
	}
	return client.IgnoreNotFound(c.Delete(ctx, allocation, client.Preconditions{UID: &allocation.UID, ResourceVersion: &allocation.ResourceVersion}))
}

// Check the server-side workflow's exact identity and phase before deleting
// anything named in editable Kubernetes metadata.
func deleteTrackedWorkflows(ctx context.Context, workflowAPI DVPGValidationAPI, uid string, state evaluateResources) error {
	for _, id := range state.Workflows {
		hash, valid := strings.CutPrefix(id, "migration-eval-")
		if _, err := hex.DecodeString(hash); !valid || len(hash) != 24 || err != nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		workflow, err := workflowAPI.Get(id)
		if isNSXNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read tracked NSX validation workflow %q: %w", id, nsxutil.TransNSXApiError(err))
		}
		if workflow == nil || ptr.Deref(workflow.DesiredState, "") != model.DvpgToSubnetWorkflow_DESIRED_STATE_VALIDATION {
			continue
		}
		group := dvpgValidationGroup{vdsRef: ptr.Deref(workflow.VdsRef, ""), dvpgs: make(map[string]struct{}, len(workflow.DvpgSpec))}
		for _, spec := range workflow.DvpgSpec {
			group.dvpgs[ptr.Deref(spec.DvpgRef, "")] = struct{}{}
		}
		if validationWorkflowID(uid, state.Generation, group) != id {
			continue
		}
		if err := workflowAPI.Delete(id); err != nil && !isNSXNotFound(err) {
			return fmt.Errorf("delete tracked NSX validation workflow %q: %w", id, nsxutil.TransNSXApiError(err))
		}
	}
	return nil
}
