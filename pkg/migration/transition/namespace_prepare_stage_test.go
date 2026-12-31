/*
Copyright © 2026 Broadcom, Inc. All Rights Reserved.

	SPDX-License-Identifier: Apache-2.0
*/
package transition

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

type fabricGateFunc func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)

func (f fabricGateFunc) PrepareFabric(c context.Context, r Request, b *api.NamespaceNetworkTransition) (bool, string, error) {
	return f(c, r, b)
}

var readyFabric = fabricGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
	return true, "", nil
})

type targetGateFunc func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)

func (f targetGateFunc) CheckTargetAndPlan(c context.Context, r Request, b *api.NamespaceNetworkTransition) (bool, string, error) {
	return f(c, r, b)
}

type mappingGateFunc func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)

func (f mappingGateFunc) PrepareAndCheckLinks(c context.Context, r Request, b *api.NamespaceNetworkTransition) (bool, string, error) {
	return f(c, r, b)
}

type reservationGateFunc func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, string, error)

func (f reservationGateFunc) VerifyStagedReservations(c context.Context, r Request, b *api.NamespaceNetworkTransition) (bool, string, string, error) {
	return f(c, r, b)
}

func prepareStageRequest() Request {
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: types.UID("batch-uid"), Generation: 3}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"tenant"}}, Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateRunning, ActionGeneration: 3, Phase: api.PhaseExecuting}}}
	cp := &api.ControlPlaneNetworkTransition{Status: &api.ControlPlaneNetworkTransitionStatus{TargetNSXProjectPath: "/orgs/default/projects/p", TargetLBProvider: api.LoadBalancerProvider("NSX_LB"), PrimaryVPCPath: "/orgs/default/projects/p/vpcs/primary", LoadBalancerVPCPath: "/orgs/default/projects/p/vpcs/lb"}}
	return Request{Stage: Namespaces, Action: api.ActionExecute, Generation: 3, Object: batch, Status: &batch.Status.TransitionStatus, Stage1Transition: cp}
}

func TestNamespacePreparationGateOrderAndRetry(t *testing.T) {
	for _, stop := range []int{0, 1, 2, 3} {
		t.Run(string(rune('0'+stop)), func(t *testing.T) {
			req := prepareStageRequest()
			calls := []string{}
			stage := NamespacePrepareStage{
				Fabric: readyFabric,
				Target: targetGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
					calls = append(calls, "target")
					return stop != 0, "waiting", nil
				}),
				Mappings: mappingGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
					calls = append(calls, "mappings")
					return stop != 1, "waiting", nil
				}),
				Reservations: reservationGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, string, error) {
					calls = append(calls, "reservations")
					return stop != 2, "WaitingReservations", "waiting", nil
				}),
			}
			ready, err := stage.Check(context.Background(), req)
			require.NoError(t, err)
			require.Equal(t, stop == 3, ready)
			switch stop {
			case 0:
				require.Equal(t, []string{"target"}, calls)
			case 1:
				require.Equal(t, []string{"target", "mappings"}, calls)
			default:
				require.Equal(t, []string{"target", "mappings", "reservations"}, calls)
			}
			require.Equal(t, api.PhaseExecuting, req.Status.Phase)
			// Recreating the stage does not trust any in-memory completion marker.
			calls = nil
			_, err = stage.Check(context.Background(), req)
			require.NoError(t, err)
			require.NotEmpty(t, calls)
		})
	}
}
func TestNamespacePreparationRejectsStaleAndInvalidHandoff(t *testing.T) {
	for _, mutate := range []func(*Request){func(r *Request) { r.Object.(*api.NamespaceNetworkTransition).UID = "" }, func(r *Request) { r.Status.ActionGeneration-- }, func(r *Request) { r.Status.IrreversibleAction = "Commit" }, func(r *Request) {
		r.Stage1Transition.Status.LoadBalancerVPCPath = "/orgs/default/projects/other/vpcs/lb"
	}} {
		req := prepareStageRequest()
		mutate(&req)
		_, err := (NamespacePrepareStage{}).Check(context.Background(), req)
		require.Error(t, err)
	}
}
func TestNamespacePreparationTransientErrorPreservesExecution(t *testing.T) {
	req := prepareStageRequest()
	stage := NamespaceExecutePipeline{Preparation: NamespacePrepareStage{Fabric: readyFabric, Target: targetGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
		return false, "", apierrors.NewServiceUnavailable("temporary")
	})}}
	result, err := stage.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Equal(t, 10*time.Second, result.RequeueAfter)
	require.Equal(t, api.PhaseExecuting, req.Status.Phase)
	require.Equal(t, api.ActionStateRunning, req.Status.ActionState)
	stage.Preparation.Target = targetGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
		return false, "", errors.New("invalid topology")
	})
	_, err = stage.Reconcile(context.Background(), req)
	require.ErrorContains(t, err, "invalid topology")
}
