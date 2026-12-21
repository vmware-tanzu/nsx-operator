// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

func TestCutoverVerificationRequiresCurrentEvidenceForEveryCheck(t *testing.T) {
	now := time.Date(2026, time.December, 21, 12, 0, 0, 0, time.UTC)
	operation := CutoverOperation{Stage: Infrastructure, TransitionName: "infra", TransitionUID: "infra-uid",
		Generation: 2, Action: api.ActionExecute, Direction: CutoverForward}
	vm := CutoverCheckKey{Kind: VMInterfaceAttachment, Resource: client.ObjectKey{Namespace: "system", Name: "vm"}, ResourceUID: "vm-uid", Path: "eth0"}
	pod := CutoverCheckKey{Kind: PodVMInterfaceAttachment, Resource: client.ObjectKey{Namespace: "system", Name: "pod"}, ResourceUID: "pod-uid", Path: "eth0"}
	traffic := CutoverCheckKey{Kind: VMWorkloadTraffic, Resource: vm.Resource, ResourceUID: vm.ResourceUID, Path: "vm-vpc to workload-vds"}
	podTraffic := CutoverCheckKey{Kind: PodVMWorkloadTraffic, Resource: pod.Resource, ResourceUID: pod.ResourceUID, Path: "pod-vpc to workload-vds"}
	lb := CutoverCheckKey{Kind: LoadBalancerTraffic, Resource: client.ObjectKey{Namespace: "system", Name: "service"}, ResourceUID: "svc-uid", Path: "frontend-to-service"}
	quorum := CutoverCheckKey{Kind: SupervisorQuorum}
	vmBacking := CutoverEndpoint{Backing: "/subnets/a/ports/vm"}
	podBacking := CutoverEndpoint{Backing: "/subnets/b/ports/pod"}
	lbEndpoint := CutoverEndpoint{VIP: netip.MustParseAddr("192.0.2.3"), Protocol: "TCP", LoadBalancerID: "nsx-lb"}
	expected := []ExpectedCutoverCheck{
		{Key: vm, Endpoint: vmBacking}, {Key: pod, Endpoint: podBacking},
		{Key: traffic}, {Key: podTraffic}, {Key: lb, Endpoint: lbEndpoint},
	}
	passing := []CutoverObservation{
		{Key: vm, Evidence: CutoverEvidence{Endpoint: vmBacking, LinkUp: true}},
		{Key: pod, Evidence: CutoverEvidence{Endpoint: podBacking, LinkUp: true, Forwarding: true}},
		{Key: traffic},
		{Key: podTraffic},
		{Key: lb, Evidence: CutoverEvidence{Endpoint: lbEndpoint}},
		{Key: CutoverCheckKey{Kind: SupervisorAPIReachability}},
		{Key: CutoverCheckKey{Kind: SupervisorMembership}},
		{Key: quorum},
	}
	for i := range passing {
		passing[i].Operation = operation
		passing[i].ObservedAt = now.Add(-time.Second)
		passing[i].Evidence.Outcome = CutoverPassed
	}
	tests := []struct {
		name   string
		mutate func(*CutoverVerificationState)
		reason string
	}{
		{name: "all checks pass", mutate: func(*CutoverVerificationState) {}},
		{name: "inventory unavailable", mutate: func(s *CutoverVerificationState) { s.InventoryReady = false }, reason: "VerificationInventoryPending"},
		{name: "stale inventory", mutate: func(s *CutoverVerificationState) { s.Operation.Generation-- }, reason: "VerificationInventoryMismatch"},
		{name: "duplicate expectation", mutate: func(s *CutoverVerificationState) { s.Expected = append(s.Expected, s.Expected[0]) }, reason: "InvalidVerificationInventory"},
		{name: "missing WCP quorum", mutate: func(s *CutoverVerificationState) { s.Observations = s.Observations[:len(passing)-1] }, reason: "EvidenceMissing"},
		{name: "wrong transition", mutate: func(s *CutoverVerificationState) { s.Observations[0].Operation.TransitionUID = "old-infra" }, reason: "EvidenceMissing"},
		{name: "wrong generation", mutate: func(s *CutoverVerificationState) { s.Observations[0].Operation.Generation-- }, reason: "EvidenceMissing"},
		{name: "wrong action", mutate: func(s *CutoverVerificationState) { s.Observations[0].Operation.Action = api.ActionEvaluate }, reason: "EvidenceMissing"},
		{name: "wrong direction", mutate: func(s *CutoverVerificationState) { s.Observations[0].Operation.Direction = CutoverReverse }, reason: "EvidenceMissing"},
		{name: "different interface", mutate: func(s *CutoverVerificationState) { s.Observations[0].Key.Path = "eth1" }, reason: "EvidenceMissing"},
		{name: "recreated Service", mutate: func(s *CutoverVerificationState) { s.Observations[4].Key.ResourceUID = "old-svc" }, reason: "EvidenceMissing"},
		{name: "old check", mutate: func(s *CutoverVerificationState) { s.Observations[0].ObservedAt = now.Add(-2 * time.Minute) }, reason: "EvidenceTimeInvalid"},
		{name: "check before readiness", mutate: func(s *CutoverVerificationState) { s.ReadySince = now }, reason: "EvidenceTimeInvalid"},
		{name: "future check", mutate: func(s *CutoverVerificationState) { s.Observations[0].ObservedAt = now.Add(time.Second) }, reason: "EvidenceTimeInvalid"},
		{name: "missing timestamp", mutate: func(s *CutoverVerificationState) { s.Observations[0].ObservedAt = time.Time{} }, reason: "EvidenceInconclusive"},
		{name: "incorrect backing", mutate: func(s *CutoverVerificationState) { s.Observations[0].Evidence.Endpoint = podBacking }, reason: "EndpointMismatch"},
		{name: "link down", mutate: func(s *CutoverVerificationState) { s.Observations[0].Evidence.LinkUp = false }, reason: "LinkDown"},
		{name: "PodVM forwarding unknown", mutate: func(s *CutoverVerificationState) { s.Observations[1].Evidence.Forwarding = false }, reason: "ForwardingUnverified"},
		{name: "coexistence failure", mutate: func(s *CutoverVerificationState) { s.Observations[2].Evidence.Outcome = CutoverFailed }, reason: "EvidenceFailed"},
		{name: "PodVM probe unknown", mutate: func(s *CutoverVerificationState) { s.Observations[3].Evidence.Outcome = CutoverInconclusive }, reason: "EvidenceInconclusive"},
		{name: "wrong VIP", mutate: func(s *CutoverVerificationState) {
			s.Observations[4].Evidence.Endpoint.VIP = netip.MustParseAddr("192.0.2.4")
		}, reason: "EndpointMismatch"},
		{name: "wrong service protocol", mutate: func(s *CutoverVerificationState) { s.Observations[4].Evidence.Endpoint.Protocol = "UDP" }, reason: "EndpointMismatch"},
		{name: "wrong LB", mutate: func(s *CutoverVerificationState) { s.Observations[4].Evidence.Endpoint.LoadBalancerID = "source-flb" }, reason: "EndpointMismatch"},
		{name: "new failure supersedes old success", mutate: func(s *CutoverVerificationState) {
			failure := s.Observations[0]
			failure.ObservedAt = now
			failure.Evidence.Outcome = CutoverFailed
			s.Observations = append([]CutoverObservation{failure}, s.Observations...)
		}, reason: "EvidenceFailed"},
		{name: "conflicting evidence at the same time", mutate: func(s *CutoverVerificationState) {
			failure := s.Observations[0]
			failure.Evidence.Outcome = CutoverFailed
			s.Observations = append(s.Observations, failure)
		}, reason: "EvidenceInconclusive"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := CutoverVerificationState{Operation: operation, InventoryReady: true, ReadySince: now.Add(-3 * time.Minute),
				Expected: append([]ExpectedCutoverCheck(nil), expected...), Observations: append([]CutoverObservation(nil), passing...)}
			tc.mutate(&state)
			reason, _ := state.blocker(operation, nil, now, time.Minute)
			require.Equal(t, tc.reason, reason)
		})
	}
}

func TestCutoverVerificationGatesRollbackCompletion(t *testing.T) {
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 5},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionExecute, ActionState: api.ActionStateFailed, ActionGeneration: 4,
		}},
	}
	batch.Spec.Action = api.ActionRollback
	batch.Spec.Namespaces = []string{"tenant"}
	status := &batch.Status.TransitionStatus
	req := Request{Stage: Namespaces, Action: api.ActionRollback, Object: batch, Generation: batch.Generation, Status: status}
	operation := CutoverOperation{Stage: Namespaces, TransitionName: batch.Name, TransitionUID: batch.UID,
		Generation: batch.Generation, Action: api.ActionRollback, Direction: CutoverReverse}
	check := ExpectedCutoverCheck{Key: CutoverCheckKey{Kind: VMInterfaceAttachment,
		Resource: client.ObjectKey{Namespace: "other-tenant", Name: "vm"}, ResourceUID: "vm-uid", Path: "eth0"},
		Endpoint: CutoverEndpoint{Backing: "vds-1/dvpg-2"}}
	readySince := time.Now().Add(-time.Second)
	observation := CutoverObservation{Operation: operation, Key: check.Key, ObservedAt: time.Now(),
		Evidence: CutoverEvidence{Endpoint: check.Endpoint, Outcome: CutoverPassed, LinkUp: true}}
	observation.Operation.Direction = CutoverForward

	prerequisitesReady := false
	reads := 0
	handler := CutoverVerificationHandler{
		Cutover: handlerFunc(func(context.Context, Request) (Result, error) {
			if !prerequisitesReady {
				return Result{Outcome: OutcomeInProgress, RequeueAfter: time.Second}, nil
			}
			return Result{Outcome: OutcomeSucceeded}, nil
		}),
		Read: func(_ context.Context, current CutoverOperation) (CutoverVerificationState, error) {
			require.Equal(t, operation, current)
			reads++
			return CutoverVerificationState{Operation: current, InventoryReady: true, ReadySince: readySince,
				Expected: []ExpectedCutoverCheck{check}, Observations: []CutoverObservation{observation}}, nil
		},
		MaxAge: time.Minute,
	}
	engine := Engine{Enabled: true, Handlers: map[Key]Handler{{Stage: Namespaces, Action: api.ActionRollback}: handler}}
	reconcile := func() Result {
		t.Helper()
		result, err := engine.Reconcile(t.Context(), req)
		require.NoError(t, err)
		return result
	}
	require.Equal(t, OutcomeInProgress, reconcile().Outcome) // Persist the action checkpoint.
	require.Equal(t, OutcomeInProgress, reconcile().Outcome) // Wait for prerequisites.
	require.Zero(t, reads)

	prerequisitesReady = true
	result := reconcile()
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Positive(t, result.RequeueAfter)
	require.False(t, batch.Status.RollbackComplete)
	require.Equal(t, api.PhaseRollingBack, status.Phase)
	require.Equal(t, "InvalidVerificationInventory", meta.FindStatusCondition(status.Conditions, conditionCutoverVerified).Reason)

	check.Key.Resource.Namespace = "tenant"
	observation.Key = check.Key
	require.Equal(t, OutcomeInProgress, reconcile().Outcome)
	require.Equal(t, "EvidenceMissing", meta.FindStatusCondition(status.Conditions, conditionCutoverVerified).Reason)

	observation.Operation = operation
	require.Equal(t, OutcomeSucceeded, reconcile().Outcome)
	require.True(t, batch.Status.RollbackComplete)
	require.Equal(t, api.PhaseRolledBack, status.Phase)
	condition := meta.FindStatusCondition(status.Conditions, conditionCutoverVerified)
	require.Equal(t, metav1.ConditionTrue, condition.Status)
	require.Equal(t, req.Generation, condition.ObservedGeneration)
}

func TestCutoverVerificationRejectsMismatchedRequest(t *testing.T) {
	batch := &api.NamespaceNetworkTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 3},
		Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionRollback}, Namespaces: []string{"tenant"}},
	}
	req := Request{Stage: Namespaces, Object: batch, Action: api.ActionRollback, Generation: batch.Generation, Status: &api.TransitionStatus{}}
	h := CutoverVerificationHandler{
		Cutover: handlerFunc(func(context.Context, Request) (Result, error) {
			t.Fatal("cutover prerequisites ran for a stale or invalid request")
			return Result{}, nil
		}),
		Read: func(context.Context, CutoverOperation) (CutoverVerificationState, error) {
			t.Fatal("evidence was requested for a stale or invalid request")
			return CutoverVerificationState{}, nil
		},
		MaxAge: time.Minute,
	}
	stale := req
	stale.Generation--
	_, err := h.Reconcile(t.Context(), stale)
	require.ErrorContains(t, err, "current transition action, generation and status")

	wrongAction := req
	wrongAction.Action = api.ActionExecute
	_, err = h.Reconcile(t.Context(), wrongAction)
	require.ErrorContains(t, err, "current transition action, generation and status")

	wrongStage := req
	wrongStage.Stage = Infrastructure
	_, err = h.Reconcile(t.Context(), wrongStage)
	require.ErrorContains(t, err, "namespace cutover verification requires Execute or Rollback")
}
