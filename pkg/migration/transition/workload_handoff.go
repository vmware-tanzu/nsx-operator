// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

// WorkloadHandoff identifies one interface in the protected, pre-cutover inventory.
// Target, source, transition and address identities must come from the approved
// plan and Net Operator's child correlation, not from the interface being checked.
type WorkloadHandoff struct {
	Interface       types.NamespacedName
	InterfaceUID    types.UID
	SubnetPort      types.NamespacedName
	SubnetPortUID   types.UID
	SubnetPath      string
	PortSettingPath string
	Transition      string
	TransitionUID   types.UID
	Reservation     types.NamespacedName
	Addresses       []string
}

type WorkloadHandoffInventory struct {
	Operation  CutoverOperation
	Complete   bool
	Interfaces []WorkloadHandoff
}

// +kubebuilder:rbac:groups=netoperator.vmware.com,resources=networkinterfaces,verbs=get;list
// +kubebuilder:rbac:groups=crd.nsx.vmware.com,resources=subnetports,verbs=get
// +kubebuilder:rbac:groups=migration.network.vmware.com,resources=networkresourcetransitions,verbs=get

// WorkloadHandoffHandler verifies network resource handoff after transfers.
// Inventory must enumerate every protected interface, even if it has no target
// yet, and must be reconstructed consistently after retries and restarts.
// Cutover coordinates the transfers before this reader is called. Downstream
// workload attachment and traffic checks are the enclosing handler's responsibility.
type WorkloadHandoffHandler struct {
	Reader    client.Reader
	Inventory func(context.Context, CutoverOperation) (WorkloadHandoffInventory, error)
	Cutover   Handler
}

func (h WorkloadHandoffHandler) Reconcile(ctx context.Context, req Request) (Result, error) {
	operation, members, err := cutoverOperation(req)
	if err != nil || req.Stage != Namespaces || req.Action != api.ActionExecute {
		return Result{}, fmt.Errorf("workload handoff requires a current namespace Execute request")
	}
	if h.Reader == nil || h.Inventory == nil || h.Cutover == nil {
		return Result{}, fmt.Errorf("workload handoff requires live reader, protected inventory and transfer handler")
	}
	setWorkloadsMigrated(req, metav1.ConditionFalse, "HandoffPending", "Waiting for workload network resource handoff")
	result, err := h.Cutover.Reconcile(ctx, req)
	if err != nil || result.Outcome != OutcomeSucceeded {
		return result, err
	}
	inventory, err := h.Inventory(ctx, operation)
	if err != nil {
		return Result{}, fmt.Errorf("reading protected workload inventory: %w", err)
	}
	if !inventory.Complete || inventory.Operation != operation {
		return Result{Outcome: OutcomeInProgress, RequeueAfter: 15 * time.Second}, nil
	}
	seen := make(map[types.NamespacedName]bool, len(inventory.Interfaces))
	for _, expected := range inventory.Interfaces {
		if !members.Has(expected.Interface.Namespace) || expected.Interface.Name == "" || expected.InterfaceUID == "" ||
			expected.SubnetPort.Namespace != expected.Interface.Namespace || expected.SubnetPort.Name == "" ||
			expected.SubnetPortUID == "" || expected.SubnetPath == "" || expected.Transition == "" || expected.TransitionUID == "" ||
			expected.Reservation.Namespace == "" || expected.Reservation.Name == "" || len(expected.Addresses) == 0 || seen[expected.Interface] {
			return Result{}, fmt.Errorf("incomplete or duplicate protected interface %s", expected.Interface)
		}
		seen[expected.Interface] = true
		ready, err := h.interfaceReady(ctx, expected)
		if err != nil {
			return Result{}, err
		}
		if !ready {
			setWorkloadsMigrated(req, metav1.ConditionFalse, "HandoffPending", fmt.Sprintf("Waiting for interface %s", expected.Interface))
			return Result{Outcome: OutcomeInProgress, RequeueAfter: 15 * time.Second}, nil
		}
	}
	// Recheck the persisted action after observing child state.
	batch := req.Object.(*api.NamespaceNetworkTransition)
	if err := checkNamespaceActionCheckpoint(ctx, h.Reader, batch, req.Generation, api.ActionExecute); err != nil {
		return Result{}, err
	}
	current, err := h.Inventory(ctx, operation)
	if err != nil {
		return Result{}, fmt.Errorf("rechecking protected workload inventory: %w", err)
	}
	if !current.Complete || current.Operation != operation || !slices.EqualFunc(inventory.Interfaces, current.Interfaces, sameWorkloadHandoff) {
		setWorkloadsMigrated(req, metav1.ConditionFalse, "InventoryChanged", "Waiting for a stable protected workload inventory")
		return Result{Outcome: OutcomeInProgress, RequeueAfter: 15 * time.Second}, nil
	}
	setWorkloadsMigrated(req, metav1.ConditionTrue, "NetworkHandoffComplete", "All protected workload interfaces reference ready target SubnetPorts")
	return Result{Outcome: OutcomeSucceeded}, nil
}

func setWorkloadsMigrated(req Request, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{
		Type: api.ConditionWorkloadsMigrated, Status: status, Reason: reason, Message: message, ObservedGeneration: req.Generation,
	})
}

func (h WorkloadHandoffHandler) interfaceReady(ctx context.Context, expected WorkloadHandoff) (bool, error) {
	var nic netop.NetworkInterface
	if err := h.Reader.Get(ctx, expected.Interface, &nic); err != nil {
		return pendingOrError(err)
	}
	ref := nic.Spec.ProviderRef
	if nic.UID != expected.InterfaceUID || !nic.DeletionTimestamp.IsZero() || ref == nil ||
		ref.APIGroup != vpc.GroupVersion.Group || ref.Kind != "SubnetPort" || ref.Name != expected.SubnetPort.Name {
		return false, nil
	}
	ready := false
	for _, condition := range nic.Status.Conditions {
		if condition.Type == netop.NetworkInterfaceReady {
			ready = condition.Status == corev1.ConditionTrue
		}
	}
	if !ready {
		return false, nil
	}
	var port vpc.SubnetPort
	if err := h.Reader.Get(ctx, expected.SubnetPort, &port); err != nil {
		return pendingOrError(err)
	}
	if port.UID != expected.SubnetPortUID || !port.DeletionTimestamp.IsZero() ||
		port.Status.NetworkInterfaceConfig.SubnetID != expected.SubnetPath ||
		(expected.PortSettingPath != "" && port.Status.NetworkInterfaceConfig.PortSettingID != expected.PortSettingPath) ||
		port.Status.Attachment.ID == "" {
		return false, nil
	}
	ready = false
	for _, condition := range port.Status.Conditions {
		if condition.Type == vpc.Ready {
			ready = condition.Status == corev1.ConditionTrue
		}
	}
	if !ready {
		return false, nil
	}
	nicIPs := make([]string, 0, len(nic.Status.IPConfigs))
	for _, ip := range nic.Status.IPConfigs {
		nicIPs = append(nicIPs, ip.IP)
	}
	portIPs := make([]string, 0, len(port.Status.NetworkInterfaceConfig.IPAddresses))
	for _, ip := range port.Status.NetworkInterfaceConfig.IPAddresses {
		portIPs = append(portIPs, ip.IPAddress)
	}
	if !sameAddresses(expected.Addresses, nicIPs) || !sameAddresses(expected.Addresses, portIPs) {
		return false, nil
	}
	var nrt api.NetworkResourceTransition
	if err := h.Reader.Get(ctx, types.NamespacedName{Name: expected.Transition}, &nrt); err != nil {
		return pendingOrError(err)
	}
	if nrt.UID != expected.TransitionUID || !nrt.DeletionTimestamp.IsZero() || nrt.Status.ObservedGeneration != nrt.Generation {
		return false, nil
	}
	source := api.NamespacedName{Namespace: expected.Reservation.Namespace, Name: expected.Reservation.Name}
	target := api.NamespacedName{Namespace: expected.SubnetPort.Namespace, Name: expected.SubnetPort.Name}
	specMatches, statusMatches := 0, 0
	for _, item := range nrt.Spec.SubnetPortCutovers {
		if item.SubnetPort == target && item.SubnetIPReservation == source {
			specMatches++
		}
	}
	for _, item := range nrt.Status.SubnetPortCutovers {
		if item.SubnetPort == target && item.SubnetIPReservation == source &&
			item.Phase == api.TransitionPhaseSucceeded && item.AttachmentID == port.Status.Attachment.ID &&
			sameAddresses(expected.Addresses, item.IPAddresses) {
			statusMatches++
		}
	}
	return specMatches == 1 && statusMatches == 1, nil
}

func pendingOrError(err error) (bool, error) {
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return false, err
}

func sameAddresses(expected, actual []string) bool {
	parse := func(addresses []string) ([]netip.Addr, bool) {
		parsed := make([]netip.Addr, 0, len(addresses))
		for _, value := range addresses {
			ip, err := netip.ParseAddr(value)
			if err != nil {
				prefix, prefixErr := netip.ParsePrefix(value)
				if prefixErr != nil {
					return nil, false
				}
				ip = prefix.Addr()
			}
			parsed = append(parsed, ip.Unmap())
		}
		slices.SortFunc(parsed, func(a, b netip.Addr) int { return a.Compare(b) })
		return parsed, true
	}
	left, ok := parse(expected)
	if !ok {
		return false
	}
	right, ok := parse(actual)
	return ok && slices.Equal(left, right)
}

func sameWorkloadHandoff(a, b WorkloadHandoff) bool {
	return a.Interface == b.Interface && a.InterfaceUID == b.InterfaceUID &&
		a.SubnetPort == b.SubnetPort && a.SubnetPortUID == b.SubnetPortUID &&
		a.SubnetPath == b.SubnetPath && a.PortSettingPath == b.PortSettingPath &&
		a.Transition == b.Transition && a.TransitionUID == b.TransitionUID && a.Reservation == b.Reservation && slices.Equal(a.Addresses, b.Addresses)
}
