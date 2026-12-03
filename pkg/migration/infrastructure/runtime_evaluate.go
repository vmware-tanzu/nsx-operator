/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package infrastructure

import (
	"context"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/identity"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
)

// RuntimeEvaluateHandler builds Evaluate services on demand using the current
// transition's project scope.
type RuntimeEvaluateHandler struct {
	LoadClients          func(context.Context) (*identity.AuthenticatedClients, error)
	SupervisorID         string
	OperatorNamespace    string
	KubernetesClient     client.Client
	KubernetesReader     client.Reader
	NetOperatorNamespace string
}

func (handler RuntimeEvaluateHandler) Reconcile(ctx context.Context, request transition.Request) (transition.Result, error) {
	resource, ok := request.Object.(*api.ControlPlaneNetworkTransition)
	if !ok || resource == nil || request.Stage != transition.Infrastructure || request.Action != api.ActionEvaluate || resource.Status == nil || request.Status == nil {
		return transition.Result{}, fmt.Errorf("control-plane Evaluate transition is required")
	}
	if handler.LoadClients == nil || handler.KubernetesClient == nil || handler.KubernetesReader == nil || handler.NetOperatorNamespace == "" {
		return transition.Result{}, fmt.Errorf("migration client loader and Kubernetes clients are required")
	}
	// A new Evaluate is authoritative only after every check succeeds. Clear an
	// earlier checkpoint first so a failed retry cannot leave stale identity
	// data available to a later Execute.
	resource.Status.ResolvedSourceContext = nil

	supervisorID := handler.SupervisorID
	if supervisorID == "" {
		var err error
		supervisorID, err = ReadSupervisorIDCandidateFromNCPConfig(ctx, handler.KubernetesReader, handler.OperatorNamespace)
		if err != nil {
			return identityUnavailable(ctx, request, "read Supervisor ID from nsx-ncp-config", err)
		}
	}
	clients, err := handler.LoadClients(ctx)
	if err != nil {
		return identityUnavailable(ctx, request, "initialize authenticated migration clients", err)
	}
	resolver, err := identity.NewResolver(clients)
	if err != nil {
		return identityUnavailable(ctx, request, "initialize source identity resolver", err)
	}
	resolvedSource, err := resolver.Resolve(ctx, supervisorID, request.Generation)
	if err != nil {
		return identityUnavailable(ctx, request, "resolve source identity before infrastructure Evaluate; inspect SourceIdentityResolved and retry", err)
	}
	setIdentityCondition(request.Status, request.Generation, metav1.ConditionTrue, "IdentityResolved", "Supervisor and vCenter/NSX identities are verified")

	projectID, err := ProjectID(resource.Spec.NSXProjectID)
	if err != nil {
		return transition.Result{}, err
	}
	service, err := inspection.NewService(inspection.ServiceConfig{
		KubernetesReader: handler.KubernetesReader,
		KubernetesClient: handler.KubernetesClient,
		VCenter:          clients.VCenter.Client,
		VCenterREST:      clients.VCenterREST,
		NSX:              clients.NSX,
		ComputeManagerID: resolvedSource.NSXComputeManagerID,
		SupervisorID:     supervisorID,
		OrgID:            "default",
		ProjectID:        projectID,
	})
	if err != nil {
		if statusErr := inspection.ApplyEvaluation(inspection.Result{}, err, request.Status, request.Generation); statusErr != nil {
			return transition.Result{}, statusErr
		}
		return transition.Result{}, logEvaluationFailure(ctx, "initialize infrastructure inspection services", err)
	}
	if !controllerutil.ContainsFinalizer(resource, evaluateResourcesFinalizer) {
		// Earlier Evaluate attempts may have left allocations without tracking.
		pending, err := handler.deleteUnacceptedAllocations(ctx, resource)
		if err != nil {
			return transition.Result{}, logEvaluationFailure(ctx, "clean up unaccepted source reservations", err)
		}
		if pending {
			return transition.Result{Outcome: transition.OutcomeInProgress, RequeueAfter: 5 * time.Second}, nil
		}
		if err := patchEvaluateResources(ctx, handler.KubernetesClient, resource, &evaluateResources{Generation: request.Generation}); err != nil {
			return transition.Result{}, logEvaluationFailure(ctx, "initialize Evaluate resource tracking", err)
		}
	}
	validationAPI, err := NewNSXDVPGValidationAPI(clients.NSX)
	if err != nil {
		if statusErr := inspection.ApplyEvaluation(inspection.Result{}, err, request.Status, request.Generation); statusErr != nil {
			return transition.Result{}, statusErr
		}
		return transition.Result{}, logEvaluationFailure(ctx, "initialize NSX DVPG validation service", err)
	}

	scope := VCenterControlPlaneScope{
		Networks: VCenterSupervisorNetworks{
			Client:       clients.VCenterREST,
			SupervisorID: supervisorID,
			Reader:       handler.KubernetesReader,
		},
		Reader:    handler.KubernetesReader,
		Inventory: service.Inventory,
	}
	evaluator := EvaluateHandler{
		Scope:     scope,
		Inspector: service,
		DVPGValidator: NSXDVPGCompatibilityValidator{
			API:              validationAPI,
			ComputeManagerID: resolvedSource.NSXComputeManagerID,
			VCenterUUID:      resolvedSource.VCenterInstanceUUID,
			TrackWorkflows: func(ctx context.Context, ids []string) error {
				return handler.updateTrackedWorkflows(ctx, resource, ids, true)
			},
			ForgetWorkflows: func(ctx context.Context, ids []string) error {
				return handler.updateTrackedWorkflows(ctx, resource, ids, false)
			},
		},
		SNAT: NetOperatorSNAT{
			Client:   handler.KubernetesClient,
			Reader:   handler.KubernetesReader,
			Networks: KubernetesSourceNetworks{Reader: handler.KubernetesReader, Namespace: handler.NetOperatorNamespace},
		},
	}
	result, err := evaluator.Reconcile(ctx, request)
	if err == nil && result.Outcome == transition.OutcomeSucceeded {
		err = identity.RecordResolvedSourceContext(resource.Status, resolvedSource, request.Generation)
	}
	return result, err
}

func (handler RuntimeEvaluateHandler) updateTrackedWorkflows(ctx context.Context, resource *api.ControlPlaneNetworkTransition, ids []string, add bool) error {
	state, err := readEvaluateResources(resource)
	if err != nil {
		return err
	}
	if state.Generation != resource.Generation {
		return fmt.Errorf("Evaluate resource tracking is not initialized for this generation")
	}
	oldIDs := slices.Clone(state.Workflows)
	if add {
		for _, id := range ids {
			if !slices.Contains(state.Workflows, id) {
				state.Workflows = append(state.Workflows, id)
			}
		}
	} else {
		state.Workflows = slices.DeleteFunc(state.Workflows, func(id string) bool {
			return slices.Contains(ids, id)
		})
	}
	if slices.Equal(oldIDs, state.Workflows) {
		return nil
	}
	return patchEvaluateResources(ctx, handler.KubernetesClient, resource, &state)
}

func identityUnavailable(ctx context.Context, request transition.Request, message string, err error) (transition.Result, error) {
	failure := logEvaluationFailure(ctx, message, err)
	setIdentityCondition(request.Status, request.Generation, metav1.ConditionUnknown, "IdentityResolutionUnavailable", "Source identity could not be verified; retry Evaluate")
	if statusErr := inspection.ApplyEvaluation(inspection.Result{}, err, request.Status, request.Generation); statusErr != nil {
		return transition.Result{}, statusErr
	}
	return transition.Result{}, failure
}

func setIdentityCondition(status *api.TransitionStatus, generation int64, conditionStatus metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type: identity.ConditionSourceIdentityResolved, Status: conditionStatus,
		Reason: reason, Message: message, ObservedGeneration: generation,
	})
}
