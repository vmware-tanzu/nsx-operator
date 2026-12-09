/*
Copyright © 2026 Broadcom, Inc. All Rights Reserved.

	SPDX-License-Identifier: Apache-2.0
*/
package transition

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

type providerFunc func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, []string, error)

func (f providerFunc) EnsureAndCheckProviders(c context.Context, r Request, b *api.NamespaceNetworkTransition) (bool, []string, error) {
	return f(c, r, b)
}

type transferFunc func(context.Context, Request, *api.NamespaceNetworkTransition, []string) (bool, string, error)

func (f transferFunc) CheckTransfers(c context.Context, r Request, b *api.NamespaceNetworkTransition, n []string) (bool, string, error) {
	return f(c, r, b, n)
}

type verifyFunc func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)

func (f verifyFunc) VerifyAttachmentsAndTraffic(c context.Context, r Request, b *api.NamespaceNetworkTransition) (bool, string, error) {
	return f(c, r, b)
}

func TestNamespaceExecutePipelineGatesAndRestart(t *testing.T) {
	for _, stop := range []int{0, 1, 2, 3, 4, 5, 6} {
		t.Run(string(rune('0'+stop)), func(t *testing.T) {
			req := prepareStageRequest()
			batch := req.Object.(*api.NamespaceNetworkTransition)
			batch.Spec.Namespaces = []string{"tenant", "tenant-b"}
			calls := []string{}
			stage := NamespaceExecutePipeline{
				Preparation: NamespacePrepareStage{
					Fabric: readyFabric,
					Target: targetGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
						calls = append(calls, "target")
						return stop != 0, "wait", nil
					}),
					Mappings: mappingGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
						calls = append(calls, "mapping")
						return stop != 1, "wait", nil
					}),
					Reservations: reservationGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, string, error) {
						calls = append(calls, "reservations")
						return stop != 2, "Pending", "wait", nil
					}),
				},
				Cutover: NamespaceCutoverStage{
					Providers: providerFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, []string, error) {
						calls = append(calls, "providers")
						if stop == 3 {
							return false, []string{"tenant"}, nil
						}
						return true, []string{"tenant", "tenant-b"}, nil
					}),
					Transfers: transferFunc(func(_ context.Context, _ Request, _ *api.NamespaceNetworkTransition, n []string) (bool, string, error) {
						calls = append(calls, "transfers")
						require.Equal(t, []string{"tenant", "tenant-b"}, n)
						return stop != 4, "pending transfer", nil
					}),
					Verification: verifyFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
						calls = append(calls, "verification")
						return stop != 5, "stale traffic", nil
					}),
				},
			}
			engine := &Engine{Enabled: true, Handlers: map[Key]Handler{{Stage: Namespaces, Action: api.ActionExecute}: stage}}
			result, err := engine.Reconcile(context.Background(), req)
			require.NoError(t, err)
			if stop == 6 {
				require.Equal(t, OutcomeSucceeded, result.Outcome)
				require.Equal(t, api.PhaseCompleted, req.Status.Phase)
				require.Equal(t, api.ActionStateSucceeded, req.Status.ActionState)
				require.Len(t, batch.Status.NamespaceStatuses, 2)
				for _, ns := range batch.Status.NamespaceStatuses {
					require.Equal(t, api.PhaseCompleted, ns.Phase)
				}
			} else {
				require.Equal(t, OutcomeInProgress, result.Outcome)
				require.Equal(t, api.PhaseExecuting, req.Status.Phase)
				require.Equal(t, api.ActionStateRunning, req.Status.ActionState)
				require.Empty(t, batch.Status.NamespaceStatuses)
			}
			require.Len(t, calls, min(stop+1, 6))
			if stop < 6 {
				calls = nil
				fresh := &Engine{Enabled: true, Handlers: map[Key]Handler{{Stage: Namespaces, Action: api.ActionExecute}: stage}}
				_, err = fresh.Reconcile(context.Background(), req)
				require.NoError(t, err)
				require.Equal(t, "target", calls[0])
			}
		})
	}
}
func TestNamespaceCutoverRejectsIncompleteOrUnknownProviderSet(t *testing.T) {
	for _, switched := range [][]string{nil, {"tenant", "tenant"}, {"unknown"}} {
		req := prepareStageRequest()
		stage := NamespaceCutoverStage{Providers: providerFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, []string, error) {
			return true, switched, nil
		})}
		_, err := stage.Check(context.Background(), req)
		require.Error(t, err)
	}
}
func TestNamespaceCutoverTemporaryErrorsStayExecuting(t *testing.T) {
	req := prepareStageRequest()
	readyPrepare := NamespacePrepareStage{Fabric: readyFabric, Target: targetGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
		return true, "", nil
	}), Mappings: mappingGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
		return true, "", nil
	}), Reservations: reservationGateFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, string, error) {
		return true, "", "", nil
	})}
	stage := NamespaceExecutePipeline{Preparation: readyPrepare, Cutover: NamespaceCutoverStage{Providers: providerFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, []string, error) {
		return false, nil, apierrors.NewServiceUnavailable("temporary")
	})}}
	engine := &Engine{Enabled: true, Handlers: map[Key]Handler{{Stage: Namespaces, Action: api.ActionExecute}: stage}}
	result, err := engine.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Equal(t, 10*time.Second, result.RequeueAfter)
	require.Equal(t, api.PhaseExecuting, req.Status.Phase)
	require.Equal(t, api.ActionStateRunning, req.Status.ActionState)
}

func TestNamespaceTransferTimeoutPersistsAcrossReconcile(t *testing.T) {
	req := prepareStageRequest()
	stage := NamespaceCutoverStage{TransferTimeout: time.Minute,
		Providers: providerFunc(func(_ context.Context, _ Request, b *api.NamespaceNetworkTransition) (bool, []string, error) {
			return true, b.Spec.Namespaces, nil
		}),
		Transfers: transferFunc(func(context.Context, Request, *api.NamespaceNetworkTransition, []string) (bool, string, error) {
			return false, "waiting for nrt", nil
		}),
	}
	ready, err := stage.Check(context.Background(), req)
	require.NoError(t, err)
	require.False(t, ready)
	condition := meta.FindStatusCondition(req.Status.Conditions, conditionNamespaceTransferWait)
	require.NotNil(t, condition)
	condition.LastTransitionTime = metav1.NewTime(time.Now().Add(-2 * time.Minute))
	ready, err = stage.Check(context.Background(), req)
	require.False(t, ready)
	require.ErrorContains(t, err, "timed out")
	require.Equal(t, "TimedOut", meta.FindStatusCondition(req.Status.Conditions, conditionNamespaceTransferWait).Reason)
	ready, err = stage.Check(context.Background(), req)
	require.NoError(t, err)
	require.False(t, ready)
	require.Equal(t, metav1.ConditionTrue, meta.FindStatusCondition(req.Status.Conditions, conditionNamespaceTransferWait).Status)
}
