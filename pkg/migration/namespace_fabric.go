/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package migration

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/fabric"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/migration"
)

type runtimeNamespaceFabric struct {
	Reader     client.Reader
	Discoverer RuntimeTopologyDiscoverer
	NSX        *migration.Service
}

func (p runtimeNamespaceFabric) PrepareFabric(ctx context.Context, req transition.Request, batch *api.NamespaceNetworkTransition) (bool, string, error) {
	if p.Reader == nil || p.NSX == nil || batch == nil {
		return false, "Runtime fabric clients are unavailable", nil
	}
	inspector, stage1, err := p.Discoverer.InspectionService(ctx)
	if err != nil {
		return false, "Waiting for live source and Stage 1 topology", err
	}
	source, err := reservation.DiscoverNamespaces(ctx, p.Reader, batch.Spec.Namespaces)
	if err != nil {
		return false, "Waiting for a complete live source address inventory", err
	}
	if len(source.Issues) != 0 {
		first := source.Issues[0]
		return false, fmt.Sprintf("Source inventory is not ready: %s (%s)", first.Resource, first.Reason), nil
	}
	provider := &fabric.FabricServiceProvider{NSX: p.NSX}
	service, err := provider.GetFabricService(ctx)
	if err != nil {
		return false, "Waiting for the NSX fabric service", err
	}
	options := fabric.PreparationOptions{
		TransitionUID:        string(batch.UID),
		ActionGeneration:     batch.Generation,
		ComputeManagerID:     stage1.Status.ResolvedSourceContext.NSXComputeManagerID,
		ProjectPath:          stage1.Status.TargetNSXProjectPath,
		VPCPurpose:           fabric.VPCPurposeWorkload,
		ReservationsComplete: true,
	}
	for _, vip := range source.VIPs {
		options.VIPRanges = append(options.VIPRanges, fabric.IPRange{Start: vip.IP, End: vip.IP})
	}
	if len(stage1.Status.LBSNATIPAllocations) > 1 {
		return false, "Stage 1 has multiple accepted LB SNAT addresses", fmt.Errorf("expected at most one accepted LB SNAT address")
	}
	if len(stage1.Status.LBSNATIPAllocations) == 1 {
		options.AcceptedSNATIP = stage1.Status.LBSNATIPAllocations[0].IPAddress
	}
	preparation := fabric.NamespacePreparation{
		Reader: p.Reader,
		Coordinator: fabric.PreparationCoordinator{
			Inspector: inspector,
			Resolver:  service,
			Preparer:  service,
		},
	}
	result, err := preparation.Prepare(ctx, batch, stage1, options)
	if err != nil {
		return false, "Namespace fabric preparation could not be reconciled", err
	}
	if !result.Ready {
		if len(result.Inspection.Problems) != 0 {
			return false, result.Inspection.Problems[0], nil
		}
		if len(result.Inspection.RequiredInputs) != 0 {
			return false, "Required network inputs are incomplete", nil
		}
		return false, "Waiting for target fabric resources to become ready", nil
	}
	return true, "Target TGW, VPC, connectivity profile and IP blocks are ready", nil
}
