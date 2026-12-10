/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package admission

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	webhookadmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// This test uses the actual CRDs and webhook configuration. Set
// KUBEBUILDER_ASSETS to Kubernetes 1.33 binaries to run it locally or in CI.
func TestTransitionValidatorOnAPIServer(t *testing.T) {
	assetsDir := os.Getenv("KUBEBUILDER_ASSETS")
	if assetsDir == "" {
		t.Skip("KUBEBUILDER_ASSETS with Kubernetes 1.33 is required")
	}
	assetRoot, err := os.OpenRoot(assetsDir)
	if err != nil {
		t.Skipf("KUBEBUILDER_ASSETS=%q is unavailable: %v", assetsDir, err)
	}
	t.Cleanup(func() { require.NoError(t, assetRoot.Close()) })
	for _, binary := range []string{"etcd", "kube-apiserver"} {
		if _, err := assetRoot.Stat(binary); err != nil {
			t.Skipf("KUBEBUILDER_ASSETS=%q is missing %s: %v", assetsDir, binary, err)
		}
	}
	abs := func(path string) string { p, err := filepath.Abs(path); require.NoError(t, err); return p }
	env := &envtest.Environment{
		BinaryAssetsDirectory: assetsDir,
		CRDDirectoryPaths: []string{
			abs("../../../build/yaml/crd/migration/migration.network.vmware.com_controlplanenetworktransitions.yaml"),
			abs("../../../build/yaml/crd/migration/migration.network.vmware.com_namespacenetworktransitions.yaml"),
			abs("testdata/supervisornamespace.yaml"),
		},
		WebhookInstallOptions: envtest.WebhookInstallOptions{Paths: []string{
			abs("../../../build/yaml/migration/admission/webhook.yaml"),
			abs("../../../build/yaml/migration/admission/namespace-webhook.yaml"),
		}},
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	server := webhook.NewServer(webhook.Options{Host: env.WebhookInstallOptions.LocalServingHost, Port: env.WebhookInstallOptions.LocalServingPort, CertDir: env.WebhookInstallOptions.LocalServingCertDir})
	server.Register(TransitionValidationPath, &webhookadmission.Webhook{Handler: TransitionValidator{Reader: c}})
	server.Register(NamespaceValidationPath, &webhookadmission.Webhook{Handler: NamespaceLifecycleValidator{Reader: c}})
	ctx, cancel := context.WithCancel(context.Background())
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Start(ctx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-serverDone) })
	require.Eventually(t, func() bool { return server.StartedChecker()(nil) == nil }, 10*time.Second, 50*time.Millisecond)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-ns"}}
	require.NoError(t, c.Create(ctx, namespace))
	supervisorNamespace := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
		"metadata": map[string]interface{}{"name": "test-ns"},
	}}
	require.NoError(t, c.Create(ctx, supervisorNamespace))
	// The namespace action depends on the completed infrastructure transition
	// created by the controlplane case below.
	for _, stage := range []string{"controlplane", "namespaces"} {
		t.Run(stage, func(t *testing.T) {
			var obj client.Object
			if stage == "controlplane" {
				obj = &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName}, Spec: api.ControlPlaneNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate, SourceMode: "VSPHERE_VDS", TargetMode: "NSX_VPC"}}}
			} else {
				obj = &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "transition-batch"}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate, SourceMode: "VSPHERE_VDS", TargetMode: "NSX_VPC"}, Namespaces: []string{"test-ns"}}}
			}
			// A client cannot create a transition that skips the first action.
			initialExecute := obj.DeepCopyObject().(client.Object)
			switch o := initialExecute.(type) {
			case *api.ControlPlaneNetworkTransition:
				o.Spec.Action = api.ActionExecute
			case *api.NamespaceNetworkTransition:
				o.Spec.Action = api.ActionExecute
			}
			require.ErrorContains(t, c.Create(ctx, initialExecute), "must start with Evaluate")
			require.NoError(t, c.Create(ctx, obj))
			if stage == "namespaces" {
				require.ErrorContains(t, c.Delete(ctx, namespace), "is referenced by migration transition")
				require.ErrorContains(t, c.Delete(ctx, supervisorNamespace), "is referenced by migration transition")
			}
			snapshot := func() client.Object {
				v := obj.DeepCopyObject().(client.Object)
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: obj.GetName()}, v))
				return v
			}
			setAction := func(v client.Object, a api.Action) {
				switch o := v.(type) {
				case *api.ControlPlaneNetworkTransition:
					o.Spec.Action = a
				case *api.NamespaceNetworkTransition:
					o.Spec.Action = a
				}
			}
			setInput := func(v client.Object, value string) {
				switch o := v.(type) {
				case *api.ControlPlaneNetworkTransition:
					if value == "" {
						o.Spec.NetworkConfiguration = nil
					} else {
						o.Spec.NetworkConfiguration = &api.ControlPlaneNetworkConfiguration{ResourceNaming: &api.ControlPlaneResourceNaming{LoadBalancerVPCName: api.NSXResourceName(value)}}
					}
				case *api.NamespaceNetworkTransition:
					if value == "" {
						o.Spec.NetworkConfiguration = nil
					} else {
						o.Spec.NetworkConfiguration = &api.NamespaceNetworkConfiguration{ResourceNaming: &api.NamespaceResourceNaming{Networks: []api.VDNResourceNaming{{VDNName: "test-vdn", VPCName: api.NSXResourceName(value)}}}}
					}
				}
			}
			setProjectID := func(v client.Object, projectID string) {
				if o, ok := v.(*api.ControlPlaneNetworkTransition); ok {
					o.Spec.NSXProjectID = projectID
				}
			}
			checkpoint := func(v client.Object, state api.ActionState, gen int64, observed ...int64) {
				observedGeneration := v.GetGeneration()
				if len(observed) > 0 {
					observedGeneration = observed[0]
				}
				s := api.TransitionStatus{LastAction: api.ActionEvaluate, ActionState: state, ActionGeneration: gen, ObservedGeneration: observedGeneration}
				switch o := v.(type) {
				case *api.ControlPlaneNetworkTransition:
					if o.Status == nil {
						o.Status = &api.ControlPlaneNetworkTransitionStatus{}
					}
					o.Status.TransitionStatus = s
				case *api.NamespaceNetworkTransition:
					if o.Status == nil {
						o.Status = &api.NamespaceNetworkTransitionStatus{}
					}
					o.Status.TransitionStatus = s
				}
				require.NoError(t, c.Status().Update(ctx, v))
			}
			first := snapshot()
			checkpoint(first, api.ActionStateSucceeded, first.GetGeneration())
			if stage == "namespaces" {
				infra := &api.ControlPlaneNetworkTransition{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: api.ControlPlaneNetworkTransitionName}, infra))
				completedPhase := infra.Status.Phase
				infra.Status.Phase = api.PhaseEvaluated
				require.NoError(t, c.Status().Update(ctx, infra))
				premature := snapshot()
				setAction(premature, api.ActionExecute)
				require.ErrorContains(t, c.Update(ctx, premature), "Stage 1 infrastructure migration must complete")
				infra = &api.ControlPlaneNetworkTransition{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: api.ControlPlaneNetworkTransitionName}, infra))
				infra.Status.Phase = completedPhase
				require.NoError(t, c.Status().Update(ctx, infra))
			}
			staleObserved := snapshot()
			checkpoint(staleObserved, api.ActionStateSucceeded,
				staleObserved.GetGeneration(), staleObserved.GetGeneration()-1)
			staleExecute := snapshot()
			setAction(staleExecute, api.ActionExecute)
			require.ErrorContains(t, c.Update(ctx, staleExecute),
				"Complete Evaluate successfully")
			changed := snapshot()
			setInput(changed, "first-vpc")
			require.NoError(t, c.Update(ctx, changed))
			current := snapshot()
			require.Greater(t, current.GetGeneration(), first.GetGeneration())
			setInput(current, "corrected-vpc")
			require.NoError(t, c.Update(ctx, current), "Evaluate inputs may be corrected")
			current = snapshot()
			setInput(current, "")
			require.NoError(t, c.Update(ctx, current), "Evaluate inputs may be removed")
			current = snapshot()
			setInput(current, "final-vpc")
			require.NoError(t, c.Update(ctx, current), "Evaluate inputs may be added again")
			current = snapshot()
			if stage == "controlplane" {
				setProjectID(current, "project-one")
				require.NoError(t, c.Update(ctx, current), "optional project input may be added during Evaluate")
				current = snapshot()
				setProjectID(current, "project-two")
				require.NoError(t, c.Update(ctx, current), "optional project input may be corrected during Evaluate")
				current = snapshot()
				setProjectID(current, "")
				require.NoError(t, c.Update(ctx, current), "optional project input may be removed during Evaluate")
				current = snapshot()
			}
			setAction(current, api.ActionExecute)
			err := c.Update(ctx, current)
			require.ErrorContains(t, err, "Complete Evaluate successfully")
			current = snapshot()
			for _, state := range []api.ActionState{api.ActionStateRunning, api.ActionStateFailed} {
				checkpoint(current, state, current.GetGeneration())
				execute := snapshot()
				setAction(execute, api.ActionExecute)
				require.ErrorContains(t, c.Update(ctx, execute), "Complete Evaluate successfully")
				current = snapshot()
			}
			checkpoint(current, api.ActionStateSucceeded, current.GetGeneration())
			current = snapshot()
			switch o := current.(type) {
			case *api.ControlPlaneNetworkTransition:
				o.Status.RequiredInputs = []api.RequiredInput{{FieldName: "spec.networkConfiguration.controlPlaneAndServiceDHCPNetworks[vdnName=source-vdn]", Description: "Supply the DHCP range, subnet mask, and gateway for source-vdn."}}
				require.NoError(t, c.Status().Update(ctx, o))
			case *api.NamespaceNetworkTransition:
				o.Status.RequiredInputs = []api.RequiredInput{{FieldName: "spec.networkConfiguration.namespaceDHCPNetworks[vdnName=source-vdn]", Description: "Supply DHCP input for source-vdn."}}
				require.NoError(t, c.Status().Update(ctx, o))
			}
			current = snapshot()
			setAction(current, api.ActionExecute)
			require.ErrorContains(t, c.Update(ctx, current), "Complete Evaluate successfully")
			current = snapshot()
			switch o := current.(type) {
			case *api.ControlPlaneNetworkTransition:
				o.Status.RequiredInputs = nil
				o.Status.OptionalInputs = []api.OptionalInput{{FieldName: "spec.networkConfiguration.resourceNaming.loadBalancerVPCName", Description: "Optional LB VPC name; omitted names are generated."}}
				require.NoError(t, c.Status().Update(ctx, o))
			case *api.NamespaceNetworkTransition:
				o.Status.RequiredInputs = nil
				o.Status.OptionalInputs = []api.OptionalInput{{FieldName: "spec.networkConfiguration.resourceNaming.networks[vdnName=source-vdn].vpcName", Description: "Optional VPC name; omitted names are generated."}}
				require.NoError(t, c.Status().Update(ctx, o))
			}
			current = snapshot()
			if stage == "controlplane" {
				o := current.(*api.ControlPlaneNetworkTransition)
				o.Status.LBSNATIPAllocations = []api.IPAllocationStatus{{IPAddress: "192.0.2.10"}}
				require.NoError(t, c.Status().Update(ctx, o))
				current = snapshot()
				o = current.(*api.ControlPlaneNetworkTransition)
				o.Spec.NSXProjectID = "changed-after-snat"
				require.ErrorContains(t, c.Update(ctx, o), "nsxProjectID cannot change after an LB SNAT allocation is accepted")
				current = snapshot()
				o = current.(*api.ControlPlaneNetworkTransition)
				o.Spec.NetworkConfiguration.LBSNATIPs = []string{"192.0.2.11"}
				require.ErrorContains(t, c.Update(ctx, o), "LB SNAT input cannot change after its allocation is accepted")
			}
			combined := snapshot()
			setAction(combined, api.ActionExecute)
			setInput(combined, "changed-vpc")
			require.Error(t, c.Update(ctx, combined), "CRD must reject Execute plus input changes")
			execute := snapshot()
			setAction(execute, api.ActionExecute)
			require.NoError(t, c.Update(ctx, execute), "the old generation must match the checkpoint, even though Execute increments generation")
			current = snapshot()
			require.Greater(t, current.GetGeneration(), first.GetGeneration()+1)
			current.SetLabels(map[string]string{"test": "unchanged-execute"})
			require.NoError(t, c.Update(ctx, current), "unchanged Execute must not be gated")
			current = snapshot()
			checkpoint(current, api.ActionStateSucceeded, current.GetGeneration()-1)
			// A pending Execute has not completed, so it cannot skip to Execute or
			// be reset to Evaluate to reopen the frozen input configuration. An
			// unchanged Execute request remains idempotently admissible.
			current = snapshot()
			setAction(current, api.ActionExecute)
			require.NoError(t, c.Update(ctx, current), "an unchanged Execute request is idempotent")
			current = snapshot()
			setAction(current, api.ActionEvaluate)
			require.ErrorContains(t, c.Update(ctx, current), "Illegal action change")
			current = snapshot()
			setAction(current, api.ActionEvaluate)
			setInput(current, "evaluate-after-execute")
			require.ErrorContains(t, c.Update(ctx, current), "Illegal action change from Execute to Evaluate")
			current = snapshot()
			completedExecute := api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded, ActionGeneration: current.GetGeneration(), ObservedGeneration: current.GetGeneration()}
			switch o := current.(type) {
			case *api.ControlPlaneNetworkTransition:
				if o.Status == nil {
					o.Status = &api.ControlPlaneNetworkTransitionStatus{}
				}
				o.Status.TransitionStatus = completedExecute
			case *api.NamespaceNetworkTransition:
				if o.Status == nil {
					o.Status = &api.NamespaceNetworkTransitionStatus{}
				}
				o.Status.TransitionStatus = completedExecute
			}
			require.NoError(t, c.Status().Update(ctx, current))
			current = snapshot()
			setAction(current, api.ActionExecute)
			require.NoError(t, c.Update(ctx, current), "a completed Execute permits Execute")
			current = snapshot()
			unresolved := api.TransitionStatus{LastAction: api.ActionExecute, ActionState: api.ActionStateFailed, ActionGeneration: current.GetGeneration(), ObservedGeneration: current.GetGeneration(), Phase: "Failed"}
			switch o := current.(type) {
			case *api.ControlPlaneNetworkTransition:
				if o.Status == nil {
					o.Status = &api.ControlPlaneNetworkTransitionStatus{}
				}
				o.Status.TransitionStatus = unresolved
			case *api.NamespaceNetworkTransition:
				if o.Status == nil {
					o.Status = &api.NamespaceNetworkTransitionStatus{}
				}
				o.Status.TransitionStatus = unresolved
			}
			require.NoError(t, c.Status().Update(ctx, current))
			current = snapshot()
			setInput(current, "edit-after-failed-execute")
			require.ErrorContains(t, c.Update(ctx, current), "networkConfiguration cannot change after execution starts")
			current = snapshot()
			setAction(current, api.ActionEvaluate)
			setInput(current, "reset-after-failed-execute")
			require.ErrorContains(t, c.Update(ctx, current), "networkConfiguration cannot change after execution starts")
			require.ErrorContains(t, c.Delete(ctx, snapshot()), "Resolve the unfinished migration action")
			if stage == "controlplane" {
				// This API-server test shares the reader across both transition kinds.
				// Finish Execute so it does not occupy the global Execute slot needed
				// by the namespace case that follows.
				current = snapshot()
				o := current.(*api.ControlPlaneNetworkTransition)
				o.Status.TransitionStatus = api.TransitionStatus{
					LastAction:         api.ActionExecute,
					ActionState:        api.ActionStateSucceeded,
					ActionGeneration:   o.Generation,
					ObservedGeneration: o.Generation,
					Phase:              api.PhaseInfraTransitionComplete,
				}
				require.NoError(t, c.Status().Update(ctx, o))
			}
			if stage == "namespaces" {
				current = snapshot()
				setAction(current, api.ActionRollback)
				require.NoError(t, c.Update(ctx, current), "a failed Namespace Execute can enter Rollback")
				current = snapshot()
				rollbackFailed := api.TransitionStatus{LastAction: api.ActionRollback, ActionState: api.ActionStateFailed,
					ActionGeneration: current.GetGeneration(), ObservedGeneration: current.GetGeneration(), Phase: "Failed"}
				namespace := current.(*api.NamespaceNetworkTransition)
				namespace.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: rollbackFailed}
				require.NoError(t, c.Status().Update(ctx, namespace))
				current = snapshot()
				setAction(current, api.ActionEvaluate)
				setInput(current, "unsafe-rollback-input")
				require.ErrorContains(t, c.Update(ctx, current), "networkConfiguration cannot change after execution starts")
				current = snapshot()
				setAction(current, api.ActionEvaluate)
				require.ErrorContains(t, c.Update(ctx, current), "Complete and verify whole-batch Rollback")

				current = snapshot()
				namespace = current.(*api.NamespaceNetworkTransition)
				namespace.Status = &api.NamespaceNetworkTransitionStatus{
					TransitionStatus: api.TransitionStatus{LastAction: api.ActionRollback, ActionState: api.ActionStateSucceeded,
						ActionGeneration: current.GetGeneration(), ObservedGeneration: current.GetGeneration(), Phase: api.PhaseRolledBack},
					RollbackComplete: true,
				}
				require.NoError(t, c.Status().Update(ctx, namespace))
				current = snapshot()
				setAction(current, api.ActionEvaluate)
				setInput(current, "")
				require.NoError(t, c.Update(ctx, current), "verified Rollback permits input removal in a new Evaluate")
				current = snapshot()
				setAction(current, api.ActionExecute)
				require.ErrorContains(t, c.Update(ctx, current), "Complete Evaluate successfully")

				current = snapshot()
				namespace = current.(*api.NamespaceNetworkTransition)
				namespace.Status.TransitionStatus = api.TransitionStatus{
					LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded,
					ActionGeneration: current.GetGeneration(), ObservedGeneration: current.GetGeneration(), Phase: "Evaluated",
					OptionalInputs: []api.OptionalInput{{FieldName: "spec.networkConfiguration.resourceNaming.networks[vdnName=source-vdn].vpcName", Description: "Optional VPC name; omitted names are generated."}},
				}
				require.NoError(t, c.Status().Update(ctx, namespace))
				current = snapshot()
				setAction(current, api.ActionExecute)
				require.NoError(t, c.Update(ctx, current), "optional names do not block Execute after current Evaluate")
				current = snapshot()
				namespace = current.(*api.NamespaceNetworkTransition)
				namespace.Status.TransitionStatus = api.TransitionStatus{LastAction: api.ActionExecute,
					ActionState: api.ActionStateSucceeded, ActionGeneration: current.GetGeneration(),
					ObservedGeneration: current.GetGeneration(), Phase: api.PhaseCompleted}
				namespace.Status.RollbackComplete = false
				require.NoError(t, c.Status().Update(ctx, namespace))
				current = snapshot()
				setAction(current, api.ActionRollback)
				require.NoError(t, c.Update(ctx, current))
				current = snapshot()
				namespace = current.(*api.NamespaceNetworkTransition)
				namespace.Status.TransitionStatus = api.TransitionStatus{LastAction: api.ActionRollback,
					ActionState: api.ActionStateSucceeded, ActionGeneration: current.GetGeneration(),
					ObservedGeneration: current.GetGeneration(), Phase: api.PhaseRolledBack}
				namespace.Status.RollbackComplete = true
				require.NoError(t, c.Status().Update(ctx, namespace))
				current = snapshot()
				setAction(current, api.ActionEvaluate)
				setInput(current, "")
				require.NoError(t, c.Update(ctx, current), "verified Rollback permits a fresh Evaluate")
				current = snapshot()
				namespace = current.(*api.NamespaceNetworkTransition)
				namespace.Status.TransitionStatus = api.TransitionStatus{
					LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded,
					ActionGeneration: current.GetGeneration(), ObservedGeneration: current.GetGeneration(), Phase: "Evaluated",
				}
				require.NoError(t, c.Status().Update(ctx, namespace))
				current = snapshot()
				setAction(current, api.ActionExecute)
				require.NoError(t, c.Update(ctx, current), "a fresh Evaluate permits another Execute")
				current = snapshot()
				namespace = current.(*api.NamespaceNetworkTransition)
				namespace.Status.TransitionStatus = api.TransitionStatus{
					LastAction: api.ActionExecute, ActionState: api.ActionStateSucceeded,
					ActionGeneration: current.GetGeneration(), ObservedGeneration: current.GetGeneration(), Phase: api.PhaseCompleted,
					NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "vdn-a", WorkflowID: "workflow-a"}},
				}
				require.NoError(t, c.Status().Update(ctx, namespace))
				current = snapshot()
				setAction(current, api.ActionCommit)
				require.NoError(t, c.Update(ctx, current), "a current successful Execute permits Commit")
				current = snapshot()
				namespace = current.(*api.NamespaceNetworkTransition)
				changedAtPONR := namespace.DeepCopy()
				changedAtPONR.Status.NSXWorkflows[0].WorkflowID = "workflow-b"
				changedAtPONR.Status.IrreversibleAction = string(api.ActionCommit)
				require.ErrorContains(t, c.Status().Update(ctx, changedAtPONR), "workflow identities cannot change")
				namespace.Status.TransitionStatus = api.TransitionStatus{
					LastAction: api.ActionCommit, ActionState: api.ActionStateRunning,
					ActionGeneration: current.GetGeneration(), ObservedGeneration: current.GetGeneration(),
					Phase: "Committing", IrreversibleAction: string(api.ActionCommit),
					NSXWorkflows: []api.NSXWorkflowStatus{{VDNName: "vdn-a", WorkflowID: "workflow-a"}},
				}
				require.NoError(t, c.Status().Update(ctx, namespace), "the controller persists PONR before workflow deletion")
				changedAfterPONR := snapshot().(*api.NamespaceNetworkTransition)
				changedAfterPONR.Status.NSXWorkflows[0].WorkflowID = "workflow-b"
				require.ErrorContains(t, c.Status().Update(ctx, changedAfterPONR), "workflow identities cannot change")
				clearedAfterPONR := snapshot().(*api.NamespaceNetworkTransition)
				clearedAfterPONR.Status.NSXWorkflows = nil
				require.ErrorContains(t, c.Status().Update(ctx, clearedAfterPONR), "workflow identities cannot change")
				require.ErrorContains(t, c.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-ns"}}), "is referenced by migration transition")
				require.ErrorContains(t, c.Delete(ctx, supervisorNamespace), "is referenced by migration transition")
				for _, action := range []api.Action{api.ActionRollback, api.ActionEvaluate, api.ActionExecute} {
					reset := snapshot()
					setAction(reset, action)
					require.ErrorContains(t, c.Update(ctx, reset), "irreversible checkpoint")
				}
				actionReset := snapshot()
				setAction(actionReset, "")
				require.Error(t, c.Update(ctx, actionReset), "the action cannot be cleared after Commit crosses its PONR")

				// Retain the terminal NNT for audit, but release namespace lifetime
				// protection only after Commit has actually succeeded.
				namespace = snapshot().(*api.NamespaceNetworkTransition)
				namespace.Status.ActionState = api.ActionStateSucceeded
				namespace.Status.Phase = api.PhaseCommitted
				require.NoError(t, c.Status().Update(ctx, namespace))
				require.NoError(t, c.Delete(ctx, supervisorNamespace))
				recreatedSupervisor := &unstructured.Unstructured{Object: map[string]interface{}{
					"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
					"metadata": map[string]interface{}{"name": "test-ns"},
				}}
				require.NoError(t, c.Create(ctx, recreatedSupervisor))
				require.NotEqual(t, supervisorNamespace.GetUID(), recreatedSupervisor.GetUID())
				coreNamespace := &corev1.Namespace{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "test-ns"}, coreNamespace))
				previousUID := coreNamespace.UID
				require.NoError(t, c.Delete(ctx, coreNamespace))
				// Envtest has no namespace controller to finish deletion.
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "test-ns"}, coreNamespace))
				coreNamespace.Spec.Finalizers = nil
				require.NoError(t, c.SubResource("finalize").Update(ctx, coreNamespace))
				require.Eventually(t, func() bool {
					return apierrors.IsNotFound(c.Get(ctx, types.NamespacedName{Name: "test-ns"}, &corev1.Namespace{}))
				}, 5*time.Second, 20*time.Millisecond)
				recreatedNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-ns"}}
				require.NoError(t, c.Create(ctx, recreatedNamespace))
				require.NotEqual(t, previousUID, recreatedNamespace.UID)
				for _, action := range []api.Action{api.ActionEvaluate, api.ActionExecute, api.ActionRollback} {
					oldBatch := snapshot()
					setAction(oldBatch, action)
					require.ErrorContains(t, c.Update(ctx, oldBatch), "irreversible checkpoint")
				}
			}
		})
	}
}

// TestGeneratedSupervisorNamespaceNameIsPinned exercises the real API server
// and validating webhook. The webhook installs a real transition for the
// generated name immediately before the validator reads it, reproducing the
// pinned-but-absent state without depending on a random suffix collision.
func TestGeneratedSupervisorNamespaceNameIsPinned(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("KUBEBUILDER_ASSETS with Kubernetes 1.33 is required")
	}
	abs := func(path string) string { p, err := filepath.Abs(path); require.NoError(t, err); return p }
	env := &envtest.Environment{BinaryAssetsDirectory: assets, CRDDirectoryPaths: []string{
		abs("../../../build/yaml/crd/migration/migration.network.vmware.com_controlplanenetworktransitions.yaml"),
		abs("../../../build/yaml/crd/migration/migration.network.vmware.com_namespacenetworktransitions.yaml"),
		abs("testdata/supervisornamespace.yaml"),
	}, WebhookInstallOptions: envtest.WebhookInstallOptions{Paths: []string{abs("../../../build/yaml/migration/admission/namespace-webhook.yaml")}}}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, env.Stop()) })
	scheme := runtime.NewScheme()
	require.NoError(t, api.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	server := webhook.NewServer(webhook.Options{Host: env.WebhookInstallOptions.LocalServingHost, Port: env.WebhookInstallOptions.LocalServingPort, CertDir: env.WebhookInstallOptions.LocalServingCertDir})
	validator := NamespaceLifecycleValidator{Reader: c}
	observed := make(chan string, 1)
	server.Register(NamespaceValidationPath, &webhookadmission.Webhook{Handler: webhookadmission.HandlerFunc(func(ctx context.Context, req webhookadmission.Request) webhookadmission.Response {
		if req.Operation == "CREATE" && req.Resource.Resource == "supervisornamespaces" {
			var object unstructured.Unstructured
			if err := json.Unmarshal(req.Object.Raw, &object.Object); err != nil {
				return webhookadmission.Errored(400, err)
			}
			if object.GetGenerateName() == "pinned-" {
				name := req.Name
				if name == "" {
					name = object.GetName()
				}
				observed <- name
				if name != "" {
					batch := &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "pin-generated"}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate, SourceMode: "VSPHERE_VDS", TargetMode: "NSX_VPC"}, Namespaces: []string{name}}}
					if err := c.Create(ctx, batch); err != nil {
						return webhookadmission.Errored(500, err)
					}
				}
			}
		}
		return validator.Handle(ctx, req)
	})})
	done := make(chan error, 1)
	go func() { done <- server.Start(ctx) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	require.Eventually(t, func() bool { return server.StartedChecker()(nil) == nil }, 10*time.Second, 50*time.Millisecond)
	newNamespace := func(prefix string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace", "metadata": map[string]interface{}{"generateName": prefix}}}
	}
	err = c.Create(ctx, newNamespace("pinned-"))
	require.Error(t, err)
	require.True(t, apierrors.IsForbidden(err), "expected admission denial, got %v", err)
	require.ErrorContains(t, err, "is referenced by migration transition")
	select {
	case name := <-observed:
		require.NotEmpty(t, name)
		require.Contains(t, name, "pinned-")
	case <-time.After(5 * time.Second):
		t.Fatal("validating webhook did not observe the generated name")
	}
	allowed := newNamespace("free-")
	require.NoError(t, c.Create(ctx, allowed))
	require.NotEmpty(t, allowed.GetName())
}
