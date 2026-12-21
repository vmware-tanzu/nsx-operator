// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"fmt"
	"net/netip"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

const conditionCutoverVerified = "CutoverVerified"

type CutoverDirection string

const (
	CutoverForward CutoverDirection = "Forward"
	CutoverReverse CutoverDirection = "Reverse"
)

// CutoverOperation identifies the exact parent request that a producer checked.
type CutoverOperation struct {
	Stage          Stage
	TransitionName string
	TransitionUID  types.UID
	Generation     int64
	Action         api.Action
	Direction      CutoverDirection
}

type CutoverCheckKind string

const (
	// VM Operator reports actual VM attachment and coordinates VM traffic checks.
	VMInterfaceAttachment CutoverCheckKind = "VMInterfaceAttachment"
	VMWorkloadTraffic     CutoverCheckKind = "VMWorkloadTraffic"
	// Spherelet reports actual PodVM attachment and forwarding and coordinates PodVM traffic checks.
	PodVMInterfaceAttachment CutoverCheckKind = "PodVMInterfaceAttachment"
	PodVMWorkloadTraffic     CutoverCheckKind = "PodVMWorkloadTraffic"
	// Net Operator reports the client-side check correlated with the intended LB.
	LoadBalancerTraffic CutoverCheckKind = "LoadBalancerTraffic"
	// WCP reports these checks from the management plane.
	SupervisorAPIReachability CutoverCheckKind = "SupervisorAPIReachability"
	SupervisorMembership      CutoverCheckKind = "SupervisorMembership"
	SupervisorQuorum          CutoverCheckKind = "SupervisorQuorum"
)

// CutoverCheckKey identifies an interface on a workload or a traffic path.
// Path identifies the interface or the probe endpoints and traffic being checked.
// A WCP check uses only Kind.
type CutoverCheckKey struct {
	Kind        CutoverCheckKind
	Resource    client.ObjectKey
	ResourceUID types.UID
	Path        string
}

// CutoverEndpoint describes expected or observed endpoint identity. Backing is
// the exact realized interface backing. LB checks use the original VIP and
// service protocol and the identity of the LB that received the probe.
type CutoverEndpoint struct {
	Backing        string
	VIP            netip.Addr
	Protocol       string
	LoadBalancerID string
}

type ExpectedCutoverCheck struct {
	Key      CutoverCheckKey
	Endpoint CutoverEndpoint
}

type CutoverOutcome string

const (
	CutoverPassed       CutoverOutcome = "Passed"
	CutoverFailed       CutoverOutcome = "Failed"
	CutoverInconclusive CutoverOutcome = "Inconclusive"
)

type CutoverEvidence struct {
	Endpoint   CutoverEndpoint
	Outcome    CutoverOutcome
	LinkUp     bool
	Forwarding bool
}

type CutoverObservation struct {
	Operation  CutoverOperation
	Key        CutoverCheckKey
	ObservedAt time.Time
	Evidence   CutoverEvidence
}

// CutoverVerificationState is reconstructed from the protected inventory and
// live owner reports. InventoryReady affirms complete scope even for an empty
// batch. ReadySince is the time of the latest relevant cutover change, including
// verified address transfer and port readiness. It is stable across retries of
// the same state and advances when a change invalidates earlier checks.
type CutoverVerificationState struct {
	InventoryReady bool
	ReadySince     time.Time
	Expected       []ExpectedCutoverCheck
	Observations   []CutoverObservation
}

// CutoverVerificationHandler gates final Execute or namespace Rollback success.
// Cutover reconciles prerequisites idempotently, including address transfer and
// the relevant port readiness. Read must derive expected checks independently
// of the reports and include all affected interfaces and applicable paths
// (including allowed VDS/VPC coexistence traffic). The adapter accepts reports
// only from each check's owning component and reads through the management path.
type CutoverVerificationHandler struct {
	Cutover Handler
	Read    func(context.Context, CutoverOperation) (CutoverVerificationState, error)
	MaxAge  time.Duration
}

func (h CutoverVerificationHandler) Reconcile(ctx context.Context, req Request) (Result, error) {
	if req.Status == nil || req.Object == nil || req.Object.GetUID() == "" || req.Generation <= 0 ||
		(req.Stage != Infrastructure && req.Stage != Namespaces) ||
		(req.Action != api.ActionExecute && (req.Stage != Namespaces || req.Action != api.ActionRollback)) {
		return Result{}, fmt.Errorf("cutover verification requires an Execute or namespace Rollback request with a live transition and status")
	}
	if h.Cutover == nil || h.Read == nil || h.MaxAge <= 0 {
		return Result{}, fmt.Errorf("cutover verification requires a cutover handler, evidence reader and positive maximum observation age")
	}

	result, err := h.Cutover.Reconcile(ctx, req)
	if err != nil || result.Outcome != OutcomeSucceeded {
		cutoverCondition(req, metav1.ConditionFalse, "CutoverPending", "Waiting for cutover prerequisites")
		return result, err
	}

	operation := CutoverOperation{
		Stage: req.Stage, TransitionName: req.Object.GetName(), TransitionUID: req.Object.GetUID(),
		Generation: req.Generation, Action: req.Action, Direction: CutoverForward,
	}
	if req.Action == api.ActionRollback {
		operation.Direction = CutoverReverse
	}
	state, err := h.Read(ctx, operation)
	if err != nil {
		cutoverCondition(req, metav1.ConditionFalse, "EvidenceReadFailed", "Could not read cutover verification evidence")
		return Result{}, fmt.Errorf("reading cutover verification evidence: %w", err)
	}
	reason, message := state.blocker(operation, time.Now(), h.MaxAge)
	if reason != "" {
		cutoverCondition(req, metav1.ConditionFalse, reason, message)
		return Result{Outcome: OutcomeInProgress, RequeueAfter: 15 * time.Second}, nil
	}
	cutoverCondition(req, metav1.ConditionTrue, "EvidenceVerified", "All required cutover checks passed")
	return result, nil
}

func cutoverCondition(req Request, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{
		Type: conditionCutoverVerified, Status: status, Reason: reason, Message: message, ObservedGeneration: req.Generation,
	})
}

func (s CutoverVerificationState) blocker(operation CutoverOperation, now time.Time, maxAge time.Duration) (string, string) {
	if !s.InventoryReady || s.ReadySince.IsZero() || s.ReadySince.After(now) {
		return "VerificationInventoryPending", "Waiting for the complete cutover inventory and readiness time"
	}
	expected := make(map[CutoverCheckKey]CutoverEndpoint, len(s.Expected)+3)
	keys := make([]CutoverCheckKey, 0, len(s.Expected)+3)
	for _, check := range s.Expected {
		_, duplicate := expected[check.Key]
		if duplicate || !check.valid() {
			return "InvalidVerificationInventory", fmt.Sprintf("Invalid or duplicate expected check for %s", check.Key)
		}
		expected[check.Key] = check.Endpoint
		keys = append(keys, check.Key)
	}
	if operation.Stage == Infrastructure {
		for _, kind := range []CutoverCheckKind{SupervisorAPIReachability, SupervisorMembership, SupervisorQuorum} {
			key := CutoverCheckKey{Kind: kind}
			expected[key] = CutoverEndpoint{}
			keys = append(keys, key)
		}
	}

	latest := make(map[CutoverCheckKey]CutoverObservation, len(keys))
	conflict := make(map[CutoverCheckKey]bool)
	undated := make(map[CutoverCheckKey]bool)
	for _, observation := range s.Observations {
		key := observation.Key
		if _, required := expected[key]; !required || observation.Operation != operation {
			continue
		}
		if observation.ObservedAt.IsZero() {
			undated[key] = true
			continue
		}
		previous := latest[key]
		switch {
		case observation.ObservedAt.After(previous.ObservedAt):
			latest[key] = observation
			delete(conflict, key)
		case observation.ObservedAt.Equal(previous.ObservedAt) && observation.Evidence != previous.Evidence:
			conflict[key] = true
		}
	}

	oldest := now.Add(-maxAge)
	for _, key := range keys {
		observation, found := latest[key]
		switch {
		case conflict[key] || undated[key]:
			return "EvidenceInconclusive", fmt.Sprintf("%s has conflicting or undated evidence", key)
		case !found:
			return "EvidenceMissing", fmt.Sprintf("Waiting for %s", key)
		case observation.ObservedAt.Before(s.ReadySince) || observation.ObservedAt.Before(oldest) || observation.ObservedAt.After(now):
			return "EvidenceTimeInvalid", fmt.Sprintf("%s has no fresh observation of the current cutover", key)
		case observation.Evidence.Outcome == CutoverFailed:
			return "EvidenceFailed", fmt.Sprintf("%s failed", key)
		case observation.Evidence.Outcome != CutoverPassed:
			return "EvidenceInconclusive", fmt.Sprintf("%s has no conclusive result", key)
		case observation.Evidence.Endpoint != expected[key]:
			return "EndpointMismatch", fmt.Sprintf("%s observed an unexpected backing, VIP, protocol, or load balancer", key)
		case key.isAttachment() && !observation.Evidence.LinkUp:
			return "LinkDown", fmt.Sprintf("%s has no verified link up", key)
		case key.Kind == PodVMInterfaceAttachment && !observation.Evidence.Forwarding:
			return "ForwardingUnverified", fmt.Sprintf("%s has no verified host forwarding", key)
		}
	}
	return "", ""
}

func (k CutoverCheckKey) String() string {
	if k.Resource.Name == "" {
		return string(k.Kind)
	}
	return fmt.Sprintf("%s %s (%s)", k.Kind, k.Resource, k.Path)
}

func (k CutoverCheckKey) isAttachment() bool {
	return k.Kind == VMInterfaceAttachment || k.Kind == PodVMInterfaceAttachment
}

func (c ExpectedCutoverCheck) valid() bool {
	if c.Key.Resource.Name == "" || c.Key.Resource.Namespace == "" || c.Key.ResourceUID == "" || c.Key.Path == "" {
		return false
	}
	endpoint := c.Endpoint
	switch c.Key.Kind {
	case VMInterfaceAttachment, PodVMInterfaceAttachment:
		return endpoint.Backing != "" && endpoint == (CutoverEndpoint{Backing: endpoint.Backing})
	case VMWorkloadTraffic, PodVMWorkloadTraffic:
		return endpoint == (CutoverEndpoint{Backing: endpoint.Backing})
	case LoadBalancerTraffic:
		return endpoint.Backing == "" && endpoint.VIP.IsValid() && endpoint.Protocol != "" && endpoint.LoadBalancerID != ""
	}
	return false
}
