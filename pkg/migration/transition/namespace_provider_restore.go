// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"fmt"
	"time"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// NamespaceProviderRestore handles the configuration step of batch Rollback.
// The Rollback reconciler calls it after restoring source attachments and address ownership.
type NamespaceProviderRestore struct {
	Reader client.Reader
	Writer client.Writer
	// ReadTargets returns the approved Execute targets for this transition. It
	// must reuse the approved plan on retries and after a restart.
	ReadTargets func(context.Context, *api.NamespaceNetworkTransition) (map[string]NamespaceVPCTarget, error)
}

func (h NamespaceProviderRestore) Reconcile(ctx context.Context, req Request) (Result, error) {
	batch, ok := req.Object.(*api.NamespaceNetworkTransition)
	if !ok || batch == nil || batch.Status == nil || batch.UID == "" || len(batch.Spec.Namespaces) == 0 ||
		req.Status == nil || req.Stage != Namespaces || req.Action != api.ActionRollback || h.Reader == nil || h.Writer == nil {
		return Result{}, fmt.Errorf("provider restoration requires a live Namespace Rollback request, reader, and writer")
	}
	if meta.IsStatusConditionTrue(req.Status.Conditions, api.ConditionNetworkProviderTransitioned) {
		setNamespaceProviderCondition(req, metav1.ConditionFalse, "VDSRestorationPending", "Verifying restoration of the namespace provider configuration")
	}
	if err := checkNamespaceActionCheckpoint(ctx, h.Reader, batch, req.Generation, api.ActionRollback); err != nil {
		return Result{}, err
	}
	var live api.NamespaceNetworkTransition
	if err := h.Reader.Get(ctx, client.ObjectKeyFromObject(batch), &live); err != nil {
		return Result{}, err
	}
	if live.Status == nil {
		return Result{}, fmt.Errorf("namespace Rollback has no persisted status")
	}
	validated := namespaceSourceValidated(live.Status.Conditions, req.Generation-1) || namespaceSourceValidated(live.Status.Conditions, req.Generation-2)
	type change struct {
		intent namespaceProviderIntent
		source map[string]any
	}
	var changes []change
	waiting := false
	var targets map[string]NamespaceVPCTarget
	for _, name := range batch.Spec.Namespaces {
		intent, err := readNamespaceProviderIntent(ctx, h.Reader, name)
		if err != nil {
			return Result{}, fmt.Errorf("reading provider intent for namespace %q: %w", name, err)
		}
		if !validated {
			if intent.vpc != nil {
				return Result{}, fmt.Errorf("SupervisorNamespace %q has VPC intent without a verified source checkpoint for this Rollback", name)
			}
			if err := requireVDSProvider(ctx, h.Reader, name); err != nil {
				return Result{}, fmt.Errorf("verifying untouched namespace %q: %w", name, err)
			}
			continue
		}
		source, err := retainedVDSConfiguration(ctx, h.Reader, name)
		if err != nil {
			return Result{}, fmt.Errorf("reconstructing source for namespace %q: %w", name, err)
		}
		if intent.vpc == nil {
			if !sameVDSConfiguration(intent.vds, source) {
				return Result{}, fmt.Errorf("SupervisorNamespace %q VDS configuration differs from retained Networks", name)
			}
			ready, err := h.vdsProviderRestored(ctx, intent.supervisor, source)
			if err != nil {
				return Result{}, fmt.Errorf("verifying restored provider in namespace %q: %w", name, err)
			}
			waiting = waiting || !ready
			continue
		}
		if err := requireMigrationProvider(ctx, h.Reader, name); err != nil {
			return Result{}, err
		}
		if targets == nil {
			if h.ReadTargets == nil {
				return Result{}, fmt.Errorf("namespace Rollback requires the approved Execute targets before restoring VPC intent")
			}
			targets, err = h.ReadTargets(ctx, batch)
			if err != nil {
				return Result{}, fmt.Errorf("reading approved namespace targets: %w", err)
			}
		}
		target, err := normalizeNamespaceTarget(targets[name])
		if err != nil {
			return Result{}, fmt.Errorf("invalid approved target for namespace %q: %w", name, err)
		}
		matches, err := intent.matchesVPC(target)
		if err != nil {
			return Result{}, err
		}
		if !matches {
			return Result{}, fmt.Errorf("SupervisorNamespace %q VPC intent differs from the approved target", name)
		}
		changes = append(changes, change{intent: intent, source: source})
	}
	for _, change := range changes {
		if err := checkNamespaceActionCheckpoint(ctx, h.Reader, batch, req.Generation, api.ActionRollback); err != nil {
			return Result{}, err
		}
		intent := change.intent
		updated := intent.supervisor.DeepCopy()
		unstructured.RemoveNestedField(updated.Object, append(intent.parent, "vpcNetworkConfig")...)
		if err := unstructured.SetNestedMap(updated.Object, change.source, append(intent.parent, "vsphereNetworkConfig")...); err != nil {
			return Result{}, err
		}
		if err := h.Writer.Patch(ctx, updated, client.MergeFromWithOptions(intent.supervisor, client.MergeFromWithOptimisticLock{})); err != nil {
			return Result{}, fmt.Errorf("restoring SupervisorNamespace %q: %w", updated.GetName(), err)
		}
	}
	if waiting || len(changes) != 0 {
		return Result{Outcome: OutcomeInProgress, RequeueAfter: 15 * time.Second}, nil
	}
	setNamespaceProviderCondition(req, metav1.ConditionFalse, "VDSProviderRestored", "All namespaces have restored the source VDS provider configuration")
	return Result{Outcome: OutcomeSucceeded}, nil
}

func (h NamespaceProviderRestore) vdsProviderRestored(ctx context.Context, supervisor *unstructured.Unstructured, source map[string]any) (bool, error) {
	_, nnc, err := readReconciledNamespaceConfiguration(ctx, h.Reader, supervisor)
	if _, pending := err.(namespaceProviderPending); pending || apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil || nnc.Spec.Type != netop.NetworkProviderVSphereDistributed {
		return false, err
	}
	defaultNetwork, _, err := unstructured.NestedString(source, "defaultWorkloadNetwork")
	if err != nil {
		return false, fmt.Errorf("reading retained default workload network: %w", err)
	}
	networks, _, err := unstructured.NestedSlice(source, "networks")
	if err != nil {
		return false, fmt.Errorf("reading retained workload networks: %w", err)
	}
	expected := sets.New[string]()
	for _, network := range networks {
		ref, ok := network.(map[string]any)
		if !ok {
			return false, fmt.Errorf("retained workload network is invalid")
		}
		name, ok := ref["name"].(string)
		if !ok || name == "" || expected.Has(name) {
			return false, fmt.Errorf("retained workload network name is missing or duplicated")
		}
		expected.Insert(name)
	}
	actual := sets.New[string]()
	for _, network := range nnc.Spec.VSphereDistributedConfig.Networks {
		actual.Insert(network.Name)
	}
	if defaultNetwork == "" || !expected.Has(defaultNetwork) || !expected.Equal(actual) ||
		len(nnc.Spec.VSphereDistributedConfig.Networks) != len(expected) || nnc.Spec.VSphereDistributedConfig.DefaultNetwork != defaultNetwork {
		return false, nil
	}
	var settings netop.NetworkSettings
	err = h.Reader.Get(ctx, client.ObjectKey{Namespace: supervisor.GetName(), Name: "default"}, &settings)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return settings.DeletionTimestamp.IsZero() && metav1.IsControlledBy(&settings, nnc) &&
		settings.Provider == netop.NetworkProviderVSphereDistributed && settings.LegacyProvider == "", nil
}
