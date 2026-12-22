// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
)

func TestWorkloadHandoffWaitsForCurrentResources(t *testing.T) {
	operation := CutoverOperation{Stage: Namespaces, TransitionName: "batch", TransitionUID: "batch-uid", Generation: 2, Action: api.ActionExecute, Direction: CutoverForward}
	expect := WorkloadHandoff{
		Interface: types.NamespacedName{Namespace: "tenant", Name: "nic"}, InterfaceUID: "nic-uid",
		SubnetPort: types.NamespacedName{Namespace: "tenant", Name: "port"}, SubnetPortUID: "port-uid",
		SubnetPath: "/subnets/workload", Transition: "nrt", TransitionUID: "nrt-uid", Reservation: types.NamespacedName{Namespace: "staging", Name: "reservation"},
		Addresses: []string{"192.0.2.10"},
	}
	ni := &netop.NetworkInterface{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "nic", UID: "nic-uid"},
		Spec:       netop.NetworkInterfaceSpec{ProviderRef: &netop.NetworkInterfaceProviderReference{APIGroup: vpc.GroupVersion.Group, Kind: "SubnetPort", Name: "port"}},
		Status:     netop.NetworkInterfaceStatus{Conditions: []netop.NetworkInterfaceCondition{{Type: netop.NetworkInterfaceReady, Status: corev1.ConditionTrue}}, IPConfigs: []netop.IPConfig{{IP: "192.0.2.10"}}},
	}
	port := &vpc.SubnetPort{
		ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "port", UID: "port-uid"},
		Status: vpc.SubnetPortStatus{Conditions: []vpc.Condition{{Type: vpc.Ready, Status: corev1.ConditionTrue}},
			Attachment:             vpc.PortAttachment{ID: "attachment"},
			NetworkInterfaceConfig: vpc.NetworkInterfaceConfig{SubnetID: expect.SubnetPath, IPAddresses: []vpc.NetworkInterfaceIPAddress{{IPAddress: "192.0.2.10/24"}}}},
	}
	source := api.NamespacedName{Namespace: "staging", Name: "reservation"}
	target := api.NamespacedName{Namespace: "tenant", Name: "port"}
	nrt := &api.NetworkResourceTransition{
		ObjectMeta: metav1.ObjectMeta{Name: "nrt", UID: "nrt-uid", Generation: 3},
		Spec:       api.NetworkResourceTransitionSpec{SubnetPortCutovers: []api.SubnetPortCutoverSpec{{SubnetIPReservation: source, SubnetPort: target}}},
		Status: api.NetworkResourceTransitionStatus{ObservedGeneration: 3, SubnetPortCutovers: []api.SubnetPortCutoverStatus{{
			SubnetIPReservation: source, SubnetPort: target, Phase: api.TransitionPhaseSucceeded, AttachmentID: "attachment", IPAddresses: []string{"192.0.2.10"},
		}}},
	}
	batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "batch", UID: "batch-uid", Generation: 2},
		Spec:   api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionExecute}, Namespaces: []string{"tenant"}},
		Status: &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{LastAction: api.ActionExecute, ActionGeneration: 2, ObservedGeneration: 2, ActionState: api.ActionStateRunning}},
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{api.AddToScheme, vpc.AddToScheme, netop.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ni, port, nrt, batch).Build()
	inventory := WorkloadHandoffInventory{Operation: operation, Complete: true, Interfaces: []WorkloadHandoff{expect}}
	h := WorkloadHandoffHandler{Reader: c, Inventory: func(context.Context, CutoverOperation) (WorkloadHandoffInventory, error) { return inventory, nil },
		Cutover: handlerFunc(func(context.Context, Request) (Result, error) { return Result{Outcome: OutcomeSucceeded}, nil })}
	req := Request{Stage: Namespaces, Action: api.ActionExecute, Object: batch, Generation: 2, Status: &batch.Status.TransitionStatus}
	result, err := h.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeSucceeded, result.Outcome)
	require.Equal(t, "NetworkHandoffComplete", meta.FindStatusCondition(req.Status.Conditions, api.ConditionWorkloadsMigrated).Reason)

	require.NoError(t, c.Get(t.Context(), expect.Interface, ni))
	ni.Spec.ProviderRef.Name = "wrong-port"
	require.NoError(t, c.Update(t.Context(), ni))
	result, err = h.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
	require.Equal(t, metav1.ConditionFalse, meta.FindStatusCondition(req.Status.Conditions, api.ConditionWorkloadsMigrated).Status)

	ni.Spec.ProviderRef.Name = "port"
	require.NoError(t, c.Update(t.Context(), ni))
	require.NoError(t, c.Get(t.Context(), types.NamespacedName{Name: "nrt"}, nrt))
	nrt.Status.ObservedGeneration = 2
	require.NoError(t, c.Update(t.Context(), nrt))
	result, err = h.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)

	nrt.Status.ObservedGeneration = nrt.Generation
	require.NoError(t, c.Update(t.Context(), nrt))
	require.NoError(t, c.Get(t.Context(), expect.SubnetPort, port))
	port.Status.NetworkInterfaceConfig.SubnetID = "/subnets/wrong"
	require.NoError(t, c.Update(t.Context(), port))
	result, err = h.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)

	port.Status.NetworkInterfaceConfig.SubnetID = expect.SubnetPath
	require.NoError(t, c.Update(t.Context(), port))
	inventory.Interfaces = append(inventory.Interfaces, WorkloadHandoff{
		Interface: types.NamespacedName{Namespace: "tenant", Name: "missing"}, InterfaceUID: "missing-uid",
		SubnetPort: types.NamespacedName{Namespace: "tenant", Name: "missing-port"}, SubnetPortUID: "missing-port-uid",
		SubnetPath: "/subnets/workload", Transition: "nrt", TransitionUID: "nrt-uid",
		Reservation: types.NamespacedName{Namespace: "staging", Name: "other"}, Addresses: []string{"192.0.2.11"},
	})
	result, err = h.Reconcile(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, OutcomeInProgress, result.Outcome)
}
