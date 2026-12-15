/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package infrastructure

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"reflect"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
)

const (
	sourceSNATOwnerLabel   = "migration.network.vmware.com/transition-uid"
	sourceSNATNetworkLabel = "migration.network.vmware.com/source-network-uid"
)

var (
	errVIPUnavailable         = newEvaluationDiagnostic("Net Operator could not reserve the requested IPv4 address", nil)
	errSourceAllocationFailed = newEvaluationDiagnostic("Net Operator reported a failed IPAddressAllocation", nil)
)

// +kubebuilder:rbac:groups=netoperator.vmware.com,resources=ipaddressallocations,verbs=get;list;create;delete

// SourceNetwork locates the managed Network from which Net Operator can reserve
// an address. The Network and allocation must live in the same Namespace.
type SourceNetwork interface {
	ForBacking(context.Context, string) (client.ObjectKey, error)
}

// NetOperatorSNAT uses a stable allocation name, so retrying a lost status
// update finds the same source reservation instead of taking another address.
type NetOperatorSNAT struct {
	Client   client.Client
	Reader   client.Reader
	Networks SourceNetwork
}

func (service NetOperatorSNAT) Ensure(ctx context.Context, transition *api.ControlPlaneNetworkTransition, decision inspection.LBSNATDecision) (api.IPAllocationStatus, bool, error) {
	if service.Client == nil || service.Reader == nil || transition == nil || transition.UID == "" {
		return api.IPAllocationStatus{}, false, fmt.Errorf("source SNAT allocation services and transition identity are required")
	}
	if decision.Selection == inspection.ReuseAcceptedLBSNATIP {
		return service.reuseAcceptedAllocation(ctx, transition, decision)
	}
	if transition.Status != nil && len(transition.Status.LBSNATIPAllocations) > 0 {
		return api.IPAllocationStatus{}, false, fmt.Errorf("LB SNAT decision conflicts with the accepted source reservation")
	}
	configured := decision.Selection == inspection.UseConfiguredLBSNATIP
	if configured {
		if ip, err := netip.ParseAddr(decision.IPAddress); err != nil || !ip.Is4() {
			return api.IPAllocationStatus{}, false, fmt.Errorf("configured LB SNAT address must be IPv4")
		}
	}
	if !configured && decision.Selection != inspection.AllocateFromBackendNetwork && decision.Selection != inspection.AllocateFromVIPRange {
		return api.IPAllocationStatus{}, false, fmt.Errorf("unsupported LB SNAT selection %q", decision.Selection)
	}
	if service.Networks == nil {
		return api.IPAllocationStatus{}, false, fmt.Errorf("source Network resolver is required")
	}
	networkKey, err := service.Networks.ForBacking(ctx, decision.AllocationSource)
	if err != nil {
		if configured && errors.Is(err, ErrNoManagedSourceNetwork) {
			return api.IPAllocationStatus{IPAddress: decision.IPAddress}, true, nil
		}
		if errors.Is(err, ErrNoManagedSourceNetwork) {
			return api.IPAllocationStatus{}, false, newEvaluationDiagnostic("no managed Net Operator Network matches the selected source backing", err)
		}
		return api.IPAllocationStatus{}, false, newEvaluationDiagnostic("could not resolve the source Network for LB SNAT", err)
	}
	if networkKey.Name == "" || networkKey.Namespace == "" {
		return api.IPAllocationStatus{}, false, fmt.Errorf("source Network must have Namespace and name")
	}
	var network netop.Network
	if err := service.Reader.Get(ctx, networkKey, &network); err != nil {
		return api.IPAllocationStatus{}, false, err
	}
	if network.UID == "" || network.Spec.Type != netop.NetworkTypeVDS || !network.DeletionTimestamp.IsZero() {
		return api.IPAllocationStatus{}, false, fmt.Errorf("source Network is not a live VDS Network")
	}
	current := &api.ControlPlaneNetworkTransition{}
	if err := service.Reader.Get(ctx, client.ObjectKeyFromObject(transition), current); err != nil {
		return api.IPAllocationStatus{}, false, err
	}
	if current.UID != transition.UID || current.Generation != transition.Generation || current.Spec.Action != api.ActionEvaluate || !current.DeletionTimestamp.IsZero() {
		return api.IPAllocationStatus{}, false, fmt.Errorf("source reservation requires the current Evaluate request")
	}
	if configured {
		return service.ensureAllocation(ctx, transition, &network, decision.IPAddress)
	}
	if decision.Selection == inspection.AllocateFromBackendNetwork {
		return service.ensureAllocation(ctx, transition, &network, "")
	}
	return service.ensureVIPAllocation(ctx, transition, &network, decision.VIPRanges)
}

func (service NetOperatorSNAT) reuseAcceptedAllocation(ctx context.Context, transition *api.ControlPlaneNetworkTransition, decision inspection.LBSNATDecision) (api.IPAllocationStatus, bool, error) {
	if transition.Status == nil || len(transition.Status.LBSNATIPAllocations) != 1 {
		return api.IPAllocationStatus{}, false, fmt.Errorf("exactly one accepted LB SNAT source reservation is required for reuse")
	}
	accepted := transition.Status.LBSNATIPAllocations[0]
	if decision.IPAddress != accepted.IPAddress || !reflect.DeepEqual(decision.AllocationRef, accepted.AllocationRef) {
		return api.IPAllocationStatus{}, false, fmt.Errorf("LB SNAT decision conflicts with the accepted source reservation")
	}
	if ip, err := netip.ParseAddr(accepted.IPAddress); err != nil || !ip.Is4() {
		return api.IPAllocationStatus{}, false, fmt.Errorf("accepted LB SNAT address must be IPv4")
	}
	if accepted.AllocationRef == nil {
		config := transition.Spec.NetworkConfiguration
		if config == nil || len(config.LBSNATIPs) != 1 || config.LBSNATIPs[0] != accepted.IPAddress {
			return api.IPAllocationStatus{}, false, fmt.Errorf("configured LB SNAT address does not match the accepted address")
		}
		return accepted, true, nil
	}
	allocation, err := service.readAllocation(ctx, transition, client.ObjectKey{Namespace: accepted.AllocationRef.Namespace, Name: accepted.AllocationRef.Name})
	if err != nil {
		return api.IPAllocationStatus{}, false, err
	}
	if allocation.Status.IPAddress != accepted.IPAddress {
		return api.IPAllocationStatus{}, false, newEvaluationDiagnostic("accepted LB SNAT source allocation changed address", nil)
	}
	if !sourceAllocationReady(allocation) {
		return api.IPAllocationStatus{}, false, newEvaluationDiagnostic("accepted LB SNAT source allocation is no longer Ready", nil)
	}
	return accepted, true, nil
}

func (service NetOperatorSNAT) ensureVIPAllocation(ctx context.Context, transition *api.ControlPlaneNetworkTransition, network *netop.Network, ranges []inspection.VIPRange) (api.IPAllocationStatus, bool, error) {
	// Net Operator can allocate from the whole Network pool. RequestedIP is
	// required here because the FLB VIP ranges can be a subset of that pool.
	candidates, err := vipCandidates(ranges)
	if err != nil {
		return api.IPAllocationStatus{}, false, err
	}
	state, err := readEvaluateResources(transition)
	if err != nil {
		return api.IPAllocationStatus{}, false, err
	}
	pool := sha256.Sum256(fmt.Appendf(nil, "%s:%v", network.UID, candidates))
	poolID := hex.EncodeToString(pool[:])
	if state.VIPPool != poolID {
		state.VIPPool, state.NextVIP = poolID, 0
	}
	if state.NextVIP < 0 || state.NextVIP > len(candidates) {
		return api.IPAllocationStatus{}, false, fmt.Errorf("invalid FLB VIP probe position")
	}
	// The cursor is persisted before deleting a rejected allocation. Finish
	// any interrupted deletion before probing the next address.
	if state.NextVIP > 0 {
		previousIP := candidates[state.NextVIP-1]
		previous := &netop.IPAddressAllocation{}
		key := sourceAllocationKey(transition, network.Namespace, network.Name, previousIP)
		err := service.Reader.Get(ctx, key, previous)
		if err == nil {
			if !isSourceAllocation(previous, transition) || previous.Labels[sourceSNATNetworkLabel] != string(network.UID) {
				return api.IPAllocationStatus{}, false, fmt.Errorf("previous VIP probe does not belong to this source Network")
			}
			status, ready, err := sourceAllocationResult(previous, previousIP)
			if previous.DeletionTimestamp.IsZero() && !allocationFailed(err) {
				return status, ready, err
			}
			return api.IPAllocationStatus{}, false, deleteSourceAllocation(ctx, service.Client, previous)
		}
		if !apierrors.IsNotFound(err) {
			return api.IPAllocationStatus{}, false, err
		}
	}
	if state.NextVIP == len(candidates) {
		// Return a failure so the normal error backoff applies before scanning again.
		if state.NextVIP != 0 {
			state.NextVIP = 0
			if err := patchEvaluateResources(ctx, service.Client, transition, &state); err != nil {
				return api.IPAllocationStatus{}, false, err
			}
		}
		return api.IPAllocationStatus{}, false, newEvaluationDiagnostic("no free IPv4 address remains in the FLB VIP ranges", nil)
	}
	requestedIP := candidates[state.NextVIP]
	allocation, err := service.getOrCreateAllocation(ctx, transition, network, requestedIP)
	if err != nil || allocation == nil {
		return api.IPAllocationStatus{}, false, err
	}
	status, ready, err := sourceAllocationResult(allocation, requestedIP)
	if !errors.Is(err, errVIPUnavailable) {
		return status, ready, service.releaseFailedAllocation(ctx, allocation, err)
	}
	state.Generation = transition.Generation
	state.NextVIP++
	if err := patchEvaluateResources(ctx, service.Client, transition, &state); err != nil {
		return api.IPAllocationStatus{}, false, err
	}
	return api.IPAllocationStatus{}, false, deleteSourceAllocation(ctx, service.Client, allocation)
}

func vipCandidates(ranges []inspection.VIPRange) ([]string, error) {
	var candidates []string
	seen := make(map[netip.Addr]struct{})
	for _, vipRange := range ranges {
		address, err := netip.ParseAddr(vipRange.Address)
		if err != nil || !address.Is4() || vipRange.Count < 1 || vipRange.Count > 4096 {
			return nil, fmt.Errorf("invalid IPv4 VIP range")
		}
		for range vipRange.Count {
			if !address.Is4() {
				return nil, fmt.Errorf("IPv4 VIP range overflows")
			}
			if _, exists := seen[address]; !exists {
				candidates = append(candidates, address.String())
				seen[address] = struct{}{}
			}
			address = address.Next()
		}
	}
	return candidates, nil
}

func sourceAllocationKey(transition *api.ControlPlaneNetworkTransition, namespace, network, requestedIP string) client.ObjectKey {
	identity := sha256.Sum256([]byte(string(transition.UID) + ":" + namespace + "/" + network + ":" + requestedIP))
	return client.ObjectKey{Namespace: namespace, Name: "migration-snat-" + hex.EncodeToString(identity[:12])}
}

func isSourceAllocation(allocation *netop.IPAddressAllocation, transition *api.ControlPlaneNetworkTransition) bool {
	return allocation.Labels[sourceSNATOwnerLabel] == string(transition.UID) &&
		allocation.Spec.PoolRef.Kind == "Network" && ptr.Deref(allocation.Spec.PoolRef.APIGroup, "") == netop.GroupName &&
		allocation.Spec.PoolRef.Name != "" &&
		allocation.Name == sourceAllocationKey(transition, allocation.Namespace, allocation.Spec.PoolRef.Name, allocation.Spec.RequestedIP).Name
}

func (service NetOperatorSNAT) ensureAllocation(ctx context.Context, transition *api.ControlPlaneNetworkTransition, network *netop.Network, requestedIP string) (api.IPAllocationStatus, bool, error) {
	allocation, err := service.getOrCreateAllocation(ctx, transition, network, requestedIP)
	if err != nil || allocation == nil {
		return api.IPAllocationStatus{}, false, err
	}
	status, ready, err := sourceAllocationResult(allocation, requestedIP)
	return status, ready, service.releaseFailedAllocation(ctx, allocation, err)
}

func (service NetOperatorSNAT) releaseFailedAllocation(ctx context.Context, allocation *netop.IPAddressAllocation, err error) error {
	if allocationFailed(err) {
		if deleteErr := deleteSourceAllocation(ctx, service.Client, allocation); deleteErr != nil {
			return newEvaluationDiagnostic("could not release the failed Net Operator IPAddressAllocation", deleteErr)
		}
	}
	return err
}

func allocationFailed(err error) bool {
	return errors.Is(err, errVIPUnavailable) || errors.Is(err, errSourceAllocationFailed)
}

func (service NetOperatorSNAT) getOrCreateAllocation(ctx context.Context, transition *api.ControlPlaneNetworkTransition, network *netop.Network, requestedIP string) (*netop.IPAddressAllocation, error) {
	key := sourceAllocationKey(transition, network.Namespace, network.Name, requestedIP)
	desired := netop.IPAddressAllocationSpec{PoolRef: corev1.TypedLocalObjectReference{APIGroup: ptr.To(netop.GroupName), Kind: "Network", Name: network.Name}, RequestedIP: requestedIP}
	allocation := &netop.IPAddressAllocation{}
	err := service.Reader.Get(ctx, key, allocation)
	switch {
	case apierrors.IsNotFound(err):
		allocation = &netop.IPAddressAllocation{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: map[string]string{
				sourceSNATOwnerLabel: string(transition.UID), sourceSNATNetworkLabel: string(network.UID),
			}},
			Spec: desired,
		}
		if err := service.Client.Create(ctx, allocation); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, newEvaluationDiagnostic("could not create the Net Operator IPAddressAllocation", err)
		}
		return nil, nil
	case err != nil:
		return nil, newEvaluationDiagnostic("could not read the Net Operator IPAddressAllocation", err)
	}
	if !isSourceAllocation(allocation, transition) || allocation.Labels[sourceSNATNetworkLabel] != string(network.UID) {
		return nil, fmt.Errorf("source allocation is not owned by this transition on the selected live Network")
	}
	if !reflect.DeepEqual(allocation.Spec, desired) {
		return nil, fmt.Errorf("source allocation request conflicts with the existing allocation")
	}
	if !allocation.DeletionTimestamp.IsZero() {
		return nil, nil
	}
	return allocation, nil
}

func sourceAllocationResult(allocation *netop.IPAddressAllocation, requestedIP string) (api.IPAllocationStatus, bool, error) {
	for _, condition := range allocation.Status.Conditions {
		if condition.Type == netop.IPAddressAllocationFail && condition.Status == corev1.ConditionTrue {
			if condition.Reason == netop.IPAddressAllocationConditionFailureReasonCannotAllocIP && requestedIP != "" {
				return api.IPAllocationStatus{}, false, errVIPUnavailable
			}
			return api.IPAllocationStatus{}, false, errSourceAllocationFailed
		}
	}
	if !sourceAllocationReady(allocation) {
		return api.IPAllocationStatus{}, false, nil
	}
	ip, err := netip.ParseAddr(allocation.Status.IPAddress)
	if err != nil || !ip.Is4() || (requestedIP != "" && allocation.Status.IPAddress != requestedIP) {
		return api.IPAllocationStatus{}, false, fmt.Errorf("source allocation returned an unexpected IPv4 address")
	}
	return api.IPAllocationStatus{IPAddress: ip.String(), AllocationRef: &api.NamespacedName{Namespace: allocation.Namespace, Name: allocation.Name}}, true, nil
}

func sourceAllocationReady(allocation *netop.IPAddressAllocation) bool {
	for _, condition := range allocation.Status.Conditions {
		if condition.Type == netop.IPAddressAllocationReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (service NetOperatorSNAT) readAllocation(ctx context.Context, transition *api.ControlPlaneNetworkTransition, key client.ObjectKey) (*netop.IPAddressAllocation, error) {
	allocation := &netop.IPAddressAllocation{}
	if err := service.Reader.Get(ctx, key, allocation); err != nil {
		return nil, newEvaluationDiagnostic("could not read the Net Operator IPAddressAllocation", err)
	}
	if !isSourceAllocation(allocation, transition) || !allocation.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("source allocation is not owned by this transition")
	}
	var network netop.Network
	if err := service.Reader.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: allocation.Spec.PoolRef.Name}, &network); err != nil {
		return nil, err
	}
	if network.UID == "" || allocation.Labels[sourceSNATNetworkLabel] != string(network.UID) || network.Spec.Type != netop.NetworkTypeVDS || !network.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("source allocation Network identity changed")
	}
	return allocation, nil
}
