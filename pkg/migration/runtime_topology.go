/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package migration

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/identity"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/infrastructure"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/topology"
)

// RuntimeTopologyDiscoverer builds an authoritative source and target topology
// view from Stage 1's persisted identity and live authenticated sessions.
type RuntimeTopologyDiscoverer struct {
	Reader            client.Reader
	Client            client.Client
	LoadClients       func(context.Context) (*identity.AuthenticatedClients, error)
	SupervisorID      string
	OperatorNamespace string
}

func (d RuntimeTopologyDiscoverer) DiscoverBatch(ctx context.Context, batch *api.NamespaceNetworkTransition) (topology.BatchSnapshot, error) {
	service, stage1, err := d.InspectionService(ctx)
	if err != nil {
		return topology.BatchSnapshot{}, err
	}
	discoverer := topology.InspectionDiscoverer{
		Service:          service,
		ComputeManagerID: stage1.Status.ResolvedSourceContext.NSXComputeManagerID,
		Graph:            topology.KubernetesSharedGraph{Reader: d.Reader},
	}
	return discoverer.DiscoverBatch(ctx, batch)
}

// InspectionService builds the same authenticated source and target inventory
// used by preflight. Fabric Execute uses it to derive resource requests from
// current source facts and the Stage 1 identity contract.
func (d RuntimeTopologyDiscoverer) InspectionService(ctx context.Context) (inspection.Service, *api.ControlPlaneNetworkTransition, error) {
	if d.Reader == nil || d.Client == nil || d.LoadClients == nil {
		return inspection.Service{}, nil, fmt.Errorf("migration topology clients are required")
	}
	stage1 := &api.ControlPlaneNetworkTransition{}
	if err := d.Reader.Get(ctx, client.ObjectKey{Name: api.ControlPlaneNetworkTransitionName}, stage1); err != nil {
		return inspection.Service{}, nil, fmt.Errorf("read Stage 1 source context: %w", err)
	}
	if stage1.Status == nil || stage1.Status.ResolvedSourceContext == nil {
		return inspection.Service{}, nil, fmt.Errorf("Stage 1 source identity is unavailable")
	}
	source := stage1.Status.ResolvedSourceContext
	if source.EvaluatedGeneration < 1 || source.EvaluatedGeneration > stage1.Generation || source.NSXComputeManagerID == "" || source.VCenterInstanceUUID == "" {
		return inspection.Service{}, nil, fmt.Errorf("Stage 1 source identity is incomplete or stale")
	}
	clients, err := d.LoadClients(ctx)
	if err != nil {
		return inspection.Service{}, nil, fmt.Errorf("load authenticated migration clients: %w", err)
	}
	if clients == nil || clients.VCenter == nil || clients.VCenter.Client == nil || clients.VCenter.ServiceContent.About.InstanceUuid != source.VCenterInstanceUUID {
		return inspection.Service{}, nil, fmt.Errorf("authenticated vCenter does not match Stage 1 source identity")
	}
	supervisorID := d.SupervisorID
	if supervisorID == "" {
		supervisorID, err = infrastructure.ReadSupervisorIDCandidateFromNCPConfig(ctx, d.Reader, d.OperatorNamespace)
		if err != nil {
			return inspection.Service{}, nil, fmt.Errorf("read Supervisor identity: %w", err)
		}
	}
	projectID, err := infrastructure.ProjectID(stage1.Spec.NSXProjectID)
	if err != nil {
		return inspection.Service{}, nil, fmt.Errorf("resolve Stage 1 NSX project: %w", err)
	}
	service, err := inspection.NewService(inspection.ServiceConfig{
		KubernetesReader: d.Reader,
		KubernetesClient: d.Client,
		VCenter:          clients.VCenter.Client,
		VCenterREST:      clients.VCenterREST,
		NSX:              clients.NSX,
		ComputeManagerID: source.NSXComputeManagerID,
		SupervisorID:     supervisorID,
		OrgID:            "default",
		ProjectID:        projectID,
	})
	if err != nil {
		return inspection.Service{}, nil, fmt.Errorf("initialize live topology inspection: %w", err)
	}
	return service, stage1, nil
}
