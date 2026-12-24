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
	migrationstatus "github.com/vmware-tanzu/nsx-operator/pkg/migration/status"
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
	otherNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-ns-2"}}
	require.NoError(t, c.Create(ctx, otherNamespace))
	supervisorNamespace := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
		"metadata": map[string]interface{}{"name": "test-ns"},
	}}
	require.NoError(t, c.Create(ctx, supervisorNamespace))
	otherSupervisorNamespace := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
		"metadata": map[string]interface{}{"name": "test-ns-2"},
	}}
	require.NoError(t, c.Create(ctx, otherSupervisorNamespace))
	// The namespace action depends on the completed infrastructure transition
	// created by the controlplane case below.
	for _, stage := range []string{"controlplane", "namespaces"} {
		t.Run(stage, func(t *testing.T) {
			var obj client.Object
			if stage == "controlplane" {
				obj = &api.ControlPlaneNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: api.ControlPlaneNetworkTransitionName}, Spec: api.ControlPlaneNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate, SourceMode: "VSPHERE_VDS", TargetMode: "NSX_VPC"}}}
			} else {
				obj = &api.NamespaceNetworkTransition{ObjectMeta: metav1.ObjectMeta{Name: "transition-batch"}, Spec: api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate, SourceMode: "VSPHERE_VDS", TargetMode: "NSX_VPC"}, Namespaces: []string{"test-ns", "test-ns-2"}}}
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
				require.ErrorContains(t, c.Delete(ctx, namespace), "remains uncommitted")
				require.ErrorContains(t, c.Delete(ctx, otherNamespace), "remains uncommitted")
				require.ErrorContains(t, c.Delete(ctx, supervisorNamespace), "remains uncommitted")
				require.ErrorContains(t, c.Delete(ctx, otherSupervisorNamespace), "remains uncommitted")

				// A failed Evaluate can shrink a batch. The API server accepts the spec
				// update, then the status writer removes historical records for the
				// member that is no longer in scope.
				failedBatch := &api.NamespaceNetworkTransition{
					ObjectMeta: metav1.ObjectMeta{Name: "failed-evaluate-batch"},
					Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate, SourceMode: "VSPHERE_VDS", TargetMode: "NSX_VPC"}, Namespaces: []string{"test-ns", "test-ns-2"}},
				}
				require.NoError(t, c.Create(ctx, failedBatch))
				failedBatch = &api.NamespaceNetworkTransition{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "failed-evaluate-batch"}, failedBatch))
				failedBatch.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
					LastAction: api.ActionEvaluate, ActionState: api.ActionStateFailed,
					ActionGeneration: failedBatch.Generation, ObservedGeneration: failedBatch.Generation,
					Phase: api.PhaseEvaluationFailed,
				}, NamespaceStatuses: []api.NamespaceStatus{{Name: "test-ns", Phase: api.PhaseEvaluationFailed}, {Name: "test-ns-2", Phase: api.PhaseEvaluationFailed}}}
				require.NoError(t, c.Status().Update(ctx, failedBatch))
				failedBatch = &api.NamespaceNetworkTransition{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "failed-evaluate-batch"}, failedBatch))
				failedBatch.Spec.Namespaces = []string{"test-ns"}
				require.NoError(t, c.Update(ctx, failedBatch))
				failedBatch = &api.NamespaceNetworkTransition{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "failed-evaluate-batch"}, failedBatch))
				_, err := migrationstatus.UpdateNamespace(ctx, c, failedBatch, func(*api.NamespaceNetworkTransitionStatus) error { return nil })
				require.NoError(t, err)
				failedBatch = &api.NamespaceNetworkTransition{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "failed-evaluate-batch"}, failedBatch))
				require.Equal(t, []api.NamespaceStatus{{Name: "test-ns", Phase: api.PhaseEvaluationFailed}}, failedBatch.Status.NamespaceStatuses)
				failedBatch.Spec.Namespaces = []string{"test-ns", "test-ns-2"}
				require.Error(t, c.Update(ctx, failedBatch), "an existing batch cannot add members")
				failedBatch = &api.NamespaceNetworkTransition{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "failed-evaluate-batch"}, failedBatch))
				failedBatch.Spec.Namespaces = nil
				require.Error(t, c.Update(ctx, failedBatch), "a batch cannot become empty")
				for _, tc := range []struct {
					name  string
					phase string
				}{
					{name: "needs-input", phase: api.PhaseNeedsInput},
					{name: "blocked", phase: api.PhaseBlocked},
				} {
					waitingBatch := &api.NamespaceNetworkTransition{
						ObjectMeta: metav1.ObjectMeta{Name: "batch-" + tc.name},
						Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate, SourceMode: "VSPHERE_VDS", TargetMode: "NSX_VPC"}, Namespaces: []string{"test-ns", "test-ns-2"}},
					}
					require.NoError(t, c.Create(ctx, waitingBatch))
					waitingBatch = &api.NamespaceNetworkTransition{}
					require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "batch-" + tc.name}, waitingBatch))
					waitingBatch.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
						LastAction: api.ActionEvaluate, ActionState: api.ActionStateRunning,
						ActionGeneration: waitingBatch.Generation, ObservedGeneration: waitingBatch.Generation, Phase: tc.phase,
					}}
					require.NoError(t, c.Status().Update(ctx, waitingBatch))
					waitingBatch = &api.NamespaceNetworkTransition{}
					require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "batch-" + tc.name}, waitingBatch))
					waitingBatch.Spec.Namespaces = []string{"test-ns"}
					require.NoError(t, c.Update(ctx, waitingBatch), "removal is allowed in %s", tc.phase)
				}
				failedBatch = &api.NamespaceNetworkTransition{}
				require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "failed-evaluate-batch"}, failedBatch))
				require.NoError(t, c.Delete(ctx, failedBatch))
				for _, name := range []string{"batch-needs-input", "batch-blocked"} {
					waitingBatch := &api.NamespaceNetworkTransition{}
					require.NoError(t, c.Get(ctx, types.NamespacedName{Name: name}, waitingBatch))
					waitingBatch.Status.TransitionStatus = api.TransitionStatus{
						LastAction: api.ActionEvaluate, ActionState: api.ActionStateSucceeded,
						ActionGeneration: waitingBatch.Generation, ObservedGeneration: waitingBatch.Generation, Phase: api.PhaseEvaluated,
					}
					require.NoError(t, c.Status().Update(ctx, waitingBatch))
					require.NoError(t, c.Delete(ctx, waitingBatch))
				}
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
				current.(*api.NamespaceNetworkTransition).Spec.Namespaces = []string{"test-ns"}
				setInput(current, "")
				require.NoError(t, c.Update(ctx, current), "verified Rollback permits input removal in a new Evaluate")
				require.NoError(t, c.Delete(ctx, otherNamespace), "the removed Namespace is no longer protected after no batch references it")
				require.NoError(t, c.Delete(ctx, otherSupervisorNamespace), "the removed SupervisorNamespace is no longer protected after no batch references it")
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
				}
				require.NoError(t, c.Status().Update(ctx, namespace))
				current = snapshot()
				setAction(current, api.ActionCommit)
				require.NoError(t, c.Update(ctx, current), "a current successful Execute permits Commit")
				current = snapshot()
				namespace = current.(*api.NamespaceNetworkTransition)
				namespace.Status.TransitionStatus = api.TransitionStatus{
					LastAction: api.ActionCommit, ActionState: api.ActionStateRunning,
					ActionGeneration: current.GetGeneration(), ObservedGeneration: current.GetGeneration(),
					Phase: "Committing", IrreversibleAction: string(api.ActionCommit),
				}
				require.NoError(t, c.Status().Update(ctx, namespace), "the controller persists PONR before workflow deletion")
				require.ErrorContains(t, c.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test-ns"}}), "remains uncommitted")
				require.ErrorContains(t, c.Delete(ctx, supervisorNamespace), "remains uncommitted")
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

func TestNamespaceMembershipLifecycleOnAPIServer(t *testing.T) {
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
	for _, name := range []string{"member-one", "member-two"} {
		require.NoError(t, c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}))
		supervisor := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
			"metadata": map[string]interface{}{"name": name},
		}}
		require.NoError(t, c.Create(ctx, supervisor))
	}

	newBatch := func(name string) *api.NamespaceNetworkTransition {
		batch := &api.NamespaceNetworkTransition{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       api.NamespaceNetworkTransitionSpec{TransitionSpec: api.TransitionSpec{Action: api.ActionEvaluate, SourceMode: "VSPHERE_VDS", TargetMode: "NSX_VPC"}, Namespaces: []string{"member-one", "member-two"}},
		}
		require.NoError(t, c.Create(ctx, batch))
		return batch
	}
	readBatch := func(name string) *api.NamespaceNetworkTransition {
		batch := &api.NamespaceNetworkTransition{}
		require.NoError(t, c.Get(ctx, types.NamespacedName{Name: name}, batch))
		return batch
	}
	setStatus := func(name, phase string, state api.ActionState) {
		batch := readBatch(name)
		batch.Status = &api.NamespaceNetworkTransitionStatus{TransitionStatus: api.TransitionStatus{
			LastAction: api.ActionEvaluate, ActionState: state,
			ActionGeneration: batch.Generation, ObservedGeneration: batch.Generation, Phase: phase,
		}}
		require.NoError(t, c.Status().Update(ctx, batch))
	}

	// A completed Evaluate freezes membership and continues to protect both
	// Kubernetes resources until the batch closes or drops the member.
	newBatch("successful-batch")
	setStatus("successful-batch", api.PhaseEvaluated, api.ActionStateSucceeded)
	current := readBatch("successful-batch")
	current.Spec.Namespaces = []string{"member-one"}
	require.ErrorContains(t, c.Update(ctx, current), "Namespace batch membership can change only")
	require.ErrorContains(t, c.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "member-two"}}), "remains uncommitted")
	require.NoError(t, c.Delete(ctx, readBatch("successful-batch")), "a current successful Evaluate batch can be deleted")

	for _, tc := range []struct {
		name, phase string
		state       api.ActionState
	}{
		{name: "needs-input", phase: api.PhaseNeedsInput, state: api.ActionStateRunning},
		{name: "blocked", phase: api.PhaseBlocked, state: api.ActionStateRunning},
		{name: "failed", phase: api.PhaseEvaluationFailed, state: api.ActionStateFailed},
	} {
		newBatch(tc.name)
		setStatus(tc.name, tc.phase, tc.state)
		current = readBatch(tc.name)
		if tc.name == "needs-input" {
			current.Status.NamespaceStatuses = []api.NamespaceStatus{{Name: "member-one", Phase: api.PhaseNeedsInput}, {Name: "member-two", Phase: api.PhaseNeedsInput}}
			require.NoError(t, c.Status().Update(ctx, current))
			current = readBatch(tc.name)
		}
		current.Spec.Namespaces = []string{"member-one"}
		require.NoError(t, c.Update(ctx, current), "membership can be reduced after %s", tc.phase)
	}

	// Historical Namespace status is pruned through the status subresource after
	// a membership spec update. Identity pins stay in metadata for audit.
	current = readBatch("needs-input")
	_, err = migrationstatus.UpdateNamespace(ctx, c, current, func(*api.NamespaceNetworkTransitionStatus) error { return nil })
	require.NoError(t, err)
	current = readBatch("needs-input")
	require.Equal(t, []api.NamespaceStatus{{Name: "member-one", Phase: api.PhaseNeedsInput}}, current.Status.NamespaceStatuses)

	current.Spec.Namespaces = []string{"member-one", "member-two"}
	require.Error(t, c.Update(ctx, current), "an existing batch cannot add members")
	current = readBatch("needs-input")
	current.Spec.Namespaces = nil
	require.Error(t, c.Update(ctx, current), "a batch cannot become empty")

	for _, name := range []string{"needs-input", "blocked"} {
		setStatus(name, api.PhaseEvaluated, api.ActionStateSucceeded)
	}
	for _, name := range []string{"needs-input", "blocked", "failed"} {
		require.NoError(t, c.Delete(ctx, readBatch(name)))
	}

	// Several batches can reference the same Namespace. All must release it
	// before deletion is admitted.
	newBatch("first-reference")
	setStatus("first-reference", api.PhaseNeedsInput, api.ActionStateRunning)
	newBatch("retained-reference")
	setStatus("retained-reference", api.PhaseNeedsInput, api.ActionStateRunning)
	require.ErrorContains(t, c.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "member-two"}}), "covered by multiple unresolved transitions")
	current = readBatch("first-reference")
	current.Spec.Namespaces = []string{"member-one"}
	require.NoError(t, c.Update(ctx, current))
	require.ErrorContains(t, c.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "member-two"}}), "remains uncommitted")
	current = readBatch("retained-reference")
	current.Spec.Namespaces = []string{"member-one"}
	require.NoError(t, c.Update(ctx, current))
	require.NoError(t, c.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "member-two"}}))
	require.NoError(t, c.Delete(ctx, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "iaas.vmware.com/v1alpha2", "kind": "SupervisorNamespace",
		"metadata": map[string]any{"name": "member-two"},
	}}))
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
	require.ErrorContains(t, err, "remains uncommitted")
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
