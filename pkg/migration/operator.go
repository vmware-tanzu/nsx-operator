/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

// Package migration registers the Supervisor migration controllers.
package migration

import (
	"context"
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/controllers"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/infrastructure"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/reservation"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/topology"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
	migrationservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/migration"
)

// SetupWithManager registers both stages with input validation for Evaluate.
func SetupWithManager(mgr ctrl.Manager) error {
	return SetupWithManagerAndTopologyDiscoverer(mgr, nil)
}

// SetupWithManagerAndTopologyDiscoverer provides the live topology reader to
// namespace preflight and action handlers. A nil discoverer intentionally
// blocks namespace actions and emits an error until discovery is implemented.
func SetupWithManagerAndTopologyDiscoverer(mgr ctrl.Manager, discoverer topology.Discoverer) error {
	reader := mgr.GetAPIReader()
	service := migrationservice.NewService()
	engine := newEngine(reader, service)
	pipeline := configureNamespacePreparation(transition.NamespaceExecutePipeline{}, reader, mgr.GetClient(), service, discoverer)
	engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionExecute}] = pipeline
	engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionEvaluate}] = transition.EvaluateInputs{
		Discovery: transition.NamespaceTopologyDHCPDiscovery{},
		Preflight: transition.NamespaceWorkloadCompatibility{Reader: reader},
		Evaluator: transition.NamespaceEvaluate{NSXService: service, NamingInspector: inspection.Service{}},
	}
	return registerControllersWithNSX(mgr.GetClient(), reader, engine, discoverer, service, func(r *controllers.Reconciler) error {
		return r.SetupWithManager(mgr)
	})
}

// SetupWithEvaluateHandler registers the infrastructure Evaluate handler along
// with the shared transition controllers.
func SetupWithEvaluateHandler(mgr ctrl.Manager, evaluate transition.Handler) error {
	if evaluate == nil {
		return fmt.Errorf("infrastructure Evaluate handler is required")
	}
	return SetupWithEvaluateHandlerAndTopologyDiscoverer(mgr, evaluate, nil)
}

func SetupWithEvaluateHandlerAndTopologyDiscoverer(mgr ctrl.Manager, evaluate transition.Handler, discoverer topology.Discoverer) error {
	if evaluate == nil {
		return fmt.Errorf("infrastructure Evaluate handler is required")
	}
	return SetupWithSharedNSX(mgr, evaluate, discoverer, migrationservice.NewService())
}

func SetupWithSharedNSX(mgr ctrl.Manager, evaluate transition.Handler, discoverer topology.Discoverer, service *migrationservice.Service) error {
	if evaluate == nil || service == nil {
		return fmt.Errorf("infrastructure Evaluate handler and NSX service are required")
	}
	return setupWithSharedNSX(mgr, evaluate, discoverer, service, func(r *controllers.Reconciler) error {
		return r.SetupWithManager(mgr)
	})
}

func setupWithManager(mgr ctrl.Manager, register func(*controllers.Reconciler) error) error {
	return setupWithEvaluateHandler(mgr, nil, register)
}

func setupWithEvaluateHandler(mgr ctrl.Manager, evaluate transition.Handler, register func(*controllers.Reconciler) error) error {
	return setupWithEvaluateAndTopology(mgr, evaluate, nil, register)
}

func setupWithEvaluateAndTopology(mgr ctrl.Manager, evaluate transition.Handler, discoverer topology.Discoverer, register func(*controllers.Reconciler) error) error {
	return setupWithSharedNSX(mgr, evaluate, discoverer, migrationservice.NewService(), register)
}

func setupWithSharedNSX(mgr ctrl.Manager, evaluate transition.Handler, discoverer topology.Discoverer, service *migrationservice.Service, register func(*controllers.Reconciler) error) error {
	reader := mgr.GetAPIReader()
	engine := newEngineWithEvaluate(reader, service, evaluate)
	engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionExecute}] = configureNamespacePreparation(transition.NamespaceExecutePipeline{}, reader, mgr.GetClient(), service, discoverer)
	engine.Handlers[transition.Key{Stage: transition.Namespaces, Action: api.ActionEvaluate}] = transition.EvaluateInputs{
		Discovery: transition.NamespaceTopologyDHCPDiscovery{},
		Preflight: transition.NamespaceWorkloadCompatibility{Reader: reader},
		Evaluator: transition.NamespaceEvaluate{NSXService: service, NamingInspector: inspection.Service{}},
	}
	return registerControllersWithNSX(mgr.GetClient(), reader, engine, discoverer, service, register)
}

func configureNamespacePreparation(pipeline transition.NamespaceExecutePipeline, reader client.Reader, writer client.Writer, service *migrationservice.Service, discoverer topology.Discoverer) transition.NamespaceExecutePipeline {
	if pipeline.Preparation.Fabric == nil {
		if runtimeDiscoverer, ok := discoverer.(RuntimeTopologyDiscoverer); ok {
			pipeline.Preparation.Fabric = runtimeNamespaceFabric{Reader: reader, Discoverer: runtimeDiscoverer, NSX: service}
		}
	}
	if pipeline.Preparation.Target == nil {
		pipeline.Preparation.Target = transition.NamespaceTargetPlanGate{Handler: transition.NamespaceExecute{NSXService: service}}
	}
	if pipeline.Preparation.Mappings == nil {
		pipeline.Preparation.Mappings = namespaceMapping{reader: reader, writer: writer, service: service}
	}
	if pipeline.Preparation.Reservations == nil {
		pipeline.Preparation.Reservations = transition.NamespaceStagingGate{Observer: reservation.StagingObserver{
			Reader:         reader,
			VIPAllocations: reservation.NSXVIPAllocationReader{Client: service.Client},
		}}
	}
	return pipeline
}
func newEngine(reader client.Reader, workflows transition.WorkflowCleanup) *transition.Engine {
	return newEngineWithEvaluate(reader, workflows, nil)
}

func newEngineWithEvaluate(reader client.Reader, workflows transition.WorkflowCleanup, evaluate transition.Handler) *transition.Engine {
	handlers := map[transition.Key]transition.Handler{
		{Stage: transition.Infrastructure, Action: api.ActionEvaluate}: transition.EvaluateInputs{},
		{Stage: transition.Namespaces, Action: api.ActionEvaluate}:     transition.EvaluateInputs{},
		{Stage: transition.Namespaces, Action: api.ActionExecute}:      transition.NamespaceExecutePipeline{},
		{Stage: transition.Namespaces, Action: api.ActionCommit}:       &transition.NamespaceCommitHandler{Reader: reader, Workflows: workflows},
	}
	if evaluate != nil {
		handlers[transition.Key{Stage: transition.Infrastructure, Action: api.ActionEvaluate}] = evaluate
	}
	return &transition.Engine{Enabled: true, WorkflowDeleter: workflows, Handlers: handlers}
}

func registerControllers(c client.Client, reader client.Reader, engine *transition.Engine, discoverer topology.Discoverer, register func(*controllers.Reconciler) error) error {
	return registerControllersWithNSX(c, reader, engine, discoverer, migrationservice.NewService(), register)
}

func registerControllersWithNSX(c client.Client, reader client.Reader, engine *transition.Engine, discoverer topology.Discoverer, service *migrationservice.Service, register func(*controllers.Reconciler) error) error {
	starter := &infrastructure.Service{Readiness: &infrastructure.KubernetesReadiness{Reader: reader}, Projects: service}
	for _, stage := range []transition.Stage{transition.Infrastructure, transition.Namespaces} {
		r := &controllers.Reconciler{Client: c, APIReader: reader, Engine: engine, Stage: stage, TopologyDiscoverer: discoverer}
		if stage == transition.Infrastructure {
			r.Infrastructure = starter
			if handler, ok := engine.Handlers[transition.Key{Stage: stage, Action: api.ActionEvaluate}].(interface {
				ReconcileResources(context.Context, *api.ControlPlaneNetworkTransition) (bool, error)
			}); ok {
				r.EvaluateResources = handler.ReconcileResources
			}
		}
		if err := register(r); err != nil {
			return err
		}
	}
	return nil
}
