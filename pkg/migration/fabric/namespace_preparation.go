/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package fabric

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// NamespacePreparation runs live inspection and idempotent fabric reconciliation
// using plan-selected or deterministic resource identities and NSX provenance tags.
type NamespacePreparation struct {
	Reader      client.Reader
	Coordinator PreparationCoordinator
}

// Prepare refreshes source topology for the whole batch and prepares its
// targets. The caller supplies complete, independently verified reservations;
// the coordinator excludes these addresses from target allocation blocks.
func (p NamespacePreparation) Prepare(ctx context.Context, batch *api.NamespaceNetworkTransition, stage1 *api.ControlPlaneNetworkTransition, reservations PreparationOptions) (InspectedPreparation, error) {
	if batch == nil || batch.UID == "" || batch.Name == "" || len(batch.Spec.Namespaces) == 0 || stage1 == nil || stage1.Status == nil || stage1.Status.TargetNSXProjectPath == "" {
		return InspectedPreparation{}, fmt.Errorf("namespace fabric preparation requires a batch and Stage 1 project")
	}
	if !reservations.ReservationsComplete {
		return InspectedPreparation{}, fmt.Errorf("namespace fabric preparation requires a complete verified reservation inventory")
	}
	if p.Reader == nil {
		return InspectedPreparation{}, fmt.Errorf("namespace fabric preparation requires a live reader")
	}
	live, err := readNamespaceExecute(ctx, p.Reader, batch.Name, string(batch.UID), batch.Generation)
	if err != nil {
		return InspectedPreparation{}, err
	}
	var liveStage1 api.ControlPlaneNetworkTransition
	if stage1.Name == "" || stage1.UID == "" {
		return InspectedPreparation{}, fmt.Errorf("Stage 1 identity is required")
	}
	if err := p.Reader.Get(ctx, client.ObjectKey{Name: stage1.Name}, &liveStage1); err != nil {
		return InspectedPreparation{}, fmt.Errorf("reading Stage 1 transition: %w", err)
	}
	if liveStage1.UID != stage1.UID || liveStage1.Status == nil || liveStage1.Status.ResolvedSourceContext == nil ||
		liveStage1.Status.ResolvedSourceContext.NSXComputeManagerID == "" || liveStage1.Status.LastAction != api.ActionExecute ||
		liveStage1.Status.ActionState != api.ActionStateSucceeded || liveStage1.Status.Phase != api.PhaseInfraTransitionComplete ||
		liveStage1.Status.ActionGeneration != liveStage1.Generation || liveStage1.Status.ObservedGeneration != liveStage1.Generation ||
		liveStage1.Status.TargetNSXProjectPath != stage1.Status.TargetNSXProjectPath {
		return InspectedPreparation{}, fmt.Errorf("Stage 1 Execute handoff changed or is not complete")
	}
	stage1 = &liveStage1
	if len(live.Spec.Namespaces) != len(batch.Spec.Namespaces) {
		return InspectedPreparation{}, fmt.Errorf("namespace fabric batch members changed")
	}
	for i, name := range live.Spec.Namespaces {
		if name != batch.Spec.Namespaces[i] {
			return InspectedPreparation{}, fmt.Errorf("namespace fabric batch members changed")
		}
	}
	if p.Coordinator.Inspector == nil || p.Coordinator.Resolver == nil || p.Coordinator.Preparer == nil {
		return InspectedPreparation{}, fmt.Errorf("namespace fabric inspection, resolver and preparer are required")
	}
	if p.Coordinator.Checkpoints == nil {
		return InspectedPreparation{}, fmt.Errorf("namespace fabric preparation requires a durable checkpoint store")
	}
	reservations.TransitionUID = string(batch.UID)
	reservations.ActionGeneration = batch.Generation
	reservations.ComputeManagerID = liveStage1.Status.ResolvedSourceContext.NSXComputeManagerID
	reservations.ProjectPath = stage1.Status.TargetNSXProjectPath
	reservations.VPCPurpose = VPCPurposeWorkload
	if len(stage1.Status.LBSNATIPAllocations) > 1 {
		return InspectedPreparation{}, fmt.Errorf("Stage 1 contains multiple accepted LB SNAT addresses")
	}
	if len(stage1.Status.LBSNATIPAllocations) == 1 {
		reservations.AcceptedSNATIP = stage1.Status.LBSNATIPAllocations[0].IPAddress
	} else if reservations.AcceptedSNATIP != "" {
		return InspectedPreparation{}, fmt.Errorf("LB SNAT address is not present in Stage 1 status")
	}
	var dhcp []api.DHCPNetworkConfiguration
	if live.Spec.NetworkConfiguration != nil {
		dhcp = live.Spec.NetworkConfiguration.NamespaceDHCPNetworks
	}
	coordinator := p.Coordinator
	coordinator.Preparer = namespaceCheckpointPreparer{reader: p.Reader, name: batch.Name, uid: string(batch.UID), generation: batch.Generation, next: coordinator.Preparer}
	return coordinator.InspectAndPrepareNamespaces(ctx, live.Spec.Namespaces, dhcp, reservations)
}

type namespaceCheckpointPreparer struct {
	reader     client.Reader
	name, uid  string
	generation int64
	next       Preparer
}

func readNamespaceExecute(ctx context.Context, reader client.Reader, name, uid string, generation int64) (*api.NamespaceNetworkTransition, error) {
	var batch api.NamespaceNetworkTransition
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, &batch); err != nil {
		return nil, err
	}
	if string(batch.UID) != uid || batch.Generation != generation || !batch.DeletionTimestamp.IsZero() || batch.Status == nil ||
		batch.Spec.Action != api.ActionExecute || batch.Status.LastAction != api.ActionExecute || batch.Status.ActionGeneration != generation ||
		(batch.Status.ActionState != api.ActionStateRunning && batch.Status.ActionState != api.ActionStateFailed) {
		return nil, fmt.Errorf("namespace fabric transition identity or Execute checkpoint changed")
	}
	return &batch, nil
}

func (p namespaceCheckpointPreparer) Prepare(ctx context.Context, request FabricPreparationRequest) (Result, error) {
	if _, err := readNamespaceExecute(ctx, p.reader, p.name, p.uid, p.generation); err != nil {
		return Result{}, err
	}
	return p.next.Prepare(ctx, request)
}

func (p namespaceCheckpointPreparer) PrepareIPBlock(ctx context.Context, request FabricPreparationRequest) (bool, error) {
	if _, err := readNamespaceExecute(ctx, p.reader, p.name, p.uid, p.generation); err != nil {
		return false, err
	}
	return p.next.PrepareIPBlock(ctx, request)
}
