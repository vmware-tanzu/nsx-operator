/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

func TestTargetPlanGatePersistsCheckpointBeforeHandoff(t *testing.T) {
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	calls := 0
	gate := NamespaceTargetPlanGate{Handler: handlerFunc(func(_ context.Context, req Request) (Result, error) {
		calls++
		meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: api.ConditionMigrationPreviewAvailable, Status: metav1.ConditionTrue, Reason: "TargetValidationAndPlanSucceeded", ObservedGeneration: req.Generation, Message: "ready"})
		return Result{Outcome: OutcomeInProgress}, nil
	})}
	ready, _, err := gate.CheckTargetAndPlan(context.Background(), req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Equal(t, 1, calls)

	// A failed status write leaves the previous object without the checkpoint.
	beforeWrite := prepareStageRequest()
	_, _, err = gate.CheckTargetAndPlan(context.Background(), beforeWrite, beforeWrite.Object.(*api.NamespaceNetworkTransition))
	require.NoError(t, err)
	require.Equal(t, 2, calls)

	// A fresh controller reading the persisted condition must not reissue PLAN.
	ready, _, err = gate.CheckTargetAndPlan(context.Background(), req, batch)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, 2, calls)
}

func TestTargetPlanGatePropagatesReviewWithoutCutover(t *testing.T) {
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	batch.Status.EvaluationPreview = &api.NamespaceEvaluationPreview{Generation: req.Generation - 1, ReviewRevision: 1}
	gate := NamespaceTargetPlanGate{Handler: handlerFunc(func(_ context.Context, req Request) (Result, error) {
		req.Object.(*api.NamespaceNetworkTransition).Status.EvaluationPreview.ReviewRequired = true
		return Result{Outcome: OutcomeNeedsReview}, nil
	})}
	result, err := (NamespaceExecutePipeline{Preparation: NamespacePrepareStage{Fabric: readyFabric, Target: gate}}).Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeNeedsReview, result.Outcome)
	require.Nil(t, meta.FindStatusCondition(req.Status.Conditions, namespaceTargetPlanCondition))
}

func TestTargetPlanGateDoesNotBypassPendingReviewWithCheckpoint(t *testing.T) {
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	batch.Status.EvaluationPreview = &api.NamespaceEvaluationPreview{Generation: req.Generation - 1, ReviewRevision: 2, ReviewRequired: true}
	meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: namespaceTargetPlanCondition, Status: metav1.ConditionTrue, Reason: "PlanSucceeded", ObservedGeneration: req.Generation, Message: "ready"})
	gate := NamespaceTargetPlanGate{Handler: handlerFunc(func(context.Context, Request) (Result, error) {
		t.Fatal("pending review must prevent target planning")
		return Result{}, nil
	})}
	ready, _, err := gate.CheckTargetAndPlan(context.Background(), req, batch)
	require.NoError(t, err)
	require.False(t, ready)
}
