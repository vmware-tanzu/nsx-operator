/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"
	"slices"
	"strings"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// checkWorkflowConsumers checks recorded workflow dependencies in both stages.
// The cleanup caller must supply a live reader and the transition owning the intent.
func checkWorkflowConsumers(ctx context.Context, reader client.Reader, owner client.Object, workflowIDs []string) error {
	if _, ownsInfrastructure := owner.(*api.ControlPlaneNetworkTransition); !ownsInfrastructure {
		var infra api.ControlPlaneNetworkTransition
		err := reader.Get(ctx, client.ObjectKey{Name: api.ControlPlaneNetworkTransitionName}, &infra)
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("reading infrastructure workflow consumers: %w", err)
		}
		if err == nil && infra.Status != nil {
			for _, workflow := range infra.Status.NSXWorkflows {
				if slices.Contains(workflowIDs, workflow.WorkflowID) {
					return fmt.Errorf("workflow %q is still referenced by infrastructure transition %q", workflow.WorkflowID, infra.Name)
				}
			}
		}
	}
	var batches api.NamespaceNetworkTransitionList
	if err := reader.List(ctx, &batches); err != nil {
		return fmt.Errorf("listing namespace workflow consumers: %w", err)
	}
	namespaceOwner, _ := owner.(*api.NamespaceNetworkTransition)
	ownerVDNs := make(map[string]struct{})
	if namespaceOwner != nil && namespaceOwner.Status != nil {
		for _, workflow := range namespaceOwner.Status.NSXWorkflows {
			if slices.Contains(workflowIDs, workflow.WorkflowID) && workflow.VDNName != "" {
				ownerVDNs[workflow.VDNName] = struct{}{}
			}
		}
	}
	for i := range batches.Items {
		other := &batches.Items[i]
		if namespaceOwner != nil && other.UID == namespaceOwner.UID && other.Name == namespaceOwner.Name {
			continue
		}
		if other.Status == nil {
			if other.Spec.Action == api.ActionExecute || other.Spec.Action == api.ActionRollback || other.Spec.Action == api.ActionCommit {
				return fmt.Errorf("cannot verify shared workflow consumers for namespace transition %q without status", other.Name)
			}
			continue
		}
		if namespaceReadOnlyEvaluate(other) || (namespaceOwner != nil && namespaceExecuteWaiting(other)) {
			// Evaluate validation workflows are read-only and do not retain a
			// dependency on the owner's workflow. Still fail closed if the same
			// workflow ID is recorded by both batches.
			for _, workflow := range other.Status.NSXWorkflows {
				if slices.Contains(workflowIDs, workflow.WorkflowID) {
					return fmt.Errorf("workflow %q is still referenced by namespace transition %q", workflow.WorkflowID, other.Name)
				}
			}
			continue
		}
		if !namespaceBatchStillUsesWorkflow(other) {
			continue
		}
		for _, workflow := range other.Status.NSXWorkflows {
			if slices.Contains(workflowIDs, workflow.WorkflowID) {
				return fmt.Errorf("workflow %q is still referenced by namespace transition %q", workflow.WorkflowID, other.Name)
			}
			if _, shared := ownerVDNs[workflow.VDNName]; shared {
				return fmt.Errorf("VDN %q is still referenced by namespace transition %q", workflow.VDNName, other.Name)
			}
		}
		if namespaceOwner != nil && independentBatchCanBeChecked(namespaceOwner, other, ownerVDNs) {
			if err := verifyDistinctDVPGs(ctx, reader, ownerVDNs, other); err != nil {
				return fmt.Errorf("verify shared backing with namespace transition %q: %w", other.Name, err)
			}
			continue
		}
		return fmt.Errorf("cannot verify shared workflow consumers for unresolved namespace transition %q", other.Name)
	}
	return nil
}

// namespaceExecuteWaiting identifies a request that has not started Execute.
func namespaceExecuteWaiting(batch *api.NamespaceNetworkTransition) bool {
	if batch == nil || batch.Status == nil || !batch.DeletionTimestamp.IsZero() {
		return false
	}
	status := batch.Status
	return batch.Spec.Action == api.ActionExecute && status.LastAction == api.ActionEvaluate &&
		status.ActionState == api.ActionStateSucceeded && status.IrreversibleAction == "" &&
		status.ActionGeneration > 0 && status.ActionGeneration == batch.Generation-1
}

// Eligible batches with disjoint recorded identities still require a live
// physical DVPG check before another batch can commit.
func independentBatchCanBeChecked(owner, other *api.NamespaceNetworkTransition, ownerVDNs map[string]struct{}) bool {
	status := other.Status
	if status == nil || !other.DeletionTimestamp.IsZero() || status.ActionGeneration < 1 || len(ownerVDNs) == 0 {
		return false
	}
	// Requesting Commit advances lastAction before preflight, but does not
	// change the successfully executed namespace scope. An independent peer
	// remains eligible for the same live DVPG checks while it commits or retries.
	switch status.LastAction {
	case api.ActionExecute:
		if status.ActionState != api.ActionStateSucceeded || (status.Phase != api.PhaseCompleted &&
			(other.Spec.Action != api.ActionRollback || status.Phase != api.PhaseBlocked)) {
			return false
		}
		switch other.Spec.Action {
		case api.ActionExecute:
			if status.ActionGeneration != other.Generation || status.ObservedGeneration != other.Generation {
				return false
			}
		case api.ActionCommit:
			if status.ActionGeneration+1 != other.Generation {
				return false
			}
		case api.ActionRollback:
			if status.ActionGeneration+1 != other.Generation ||
				(status.ObservedGeneration != status.ActionGeneration && status.ObservedGeneration != other.Generation) {
				return false
			}
		default:
			return false
		}
	case api.ActionCommit:
		if other.Spec.Action != api.ActionCommit || status.ActionGeneration != other.Generation || status.ObservedGeneration != other.Generation ||
			status.Phase != api.PhaseCommitting ||
			(status.ActionState != api.ActionStateRunning && status.ActionState != api.ActionStateFailed) {
			return false
		}
	case api.ActionRollback:
		if other.Spec.Action != api.ActionRollback || status.ActionGeneration != other.Generation || status.ObservedGeneration != other.Generation ||
			status.IrreversibleAction != "" ||
			(status.ActionState != api.ActionStateRunning && status.ActionState != api.ActionStateFailed) ||
			(status.Phase != api.PhaseRollingBack && status.Phase != "Failed" && status.Phase != api.PhaseBlocked) {
			return false
		}
	default:
		return false
	}
	if len(other.Spec.Namespaces) == 0 || (status.LastAction != api.ActionRollback && checkCompletedNamespaces(other) != nil) {
		return false
	}
	for _, namespace := range other.Spec.Namespaces {
		if slices.Contains(owner.Spec.Namespaces, namespace) {
			return false
		}
	}
	for _, workflow := range status.NSXWorkflows {
		if workflow.VDNName == "" || workflow.WorkflowID == "" {
			return false
		}
		if _, shared := ownerVDNs[workflow.VDNName]; shared {
			return false
		}
	}
	if config := other.Spec.NetworkConfiguration; config != nil {
		for _, network := range config.NamespaceDHCPNetworks {
			if _, shared := ownerVDNs[network.VDNName]; shared {
				return false
			}
		}
		if config.ResourceNaming != nil {
			for _, network := range config.ResourceNaming.Networks {
				if _, shared := ownerVDNs[network.VDNName]; shared {
					return false
				}
			}
		}
	}
	return true
}

// The Supervisor uses one source vCenter, so its DVPG MoIDs share one scope.
// Compare every backing ID on the VDN and resolve the other batch's actual
// Networks so static VDNs without workflow records are included.
func verifyDistinctDVPGs(ctx context.Context, reader client.Reader, ownerVDNs map[string]struct{}, other *api.NamespaceNetworkTransition) error {
	readBacking := func(name string) (map[string]struct{}, error) {
		var vdn unstructured.Unstructured
		vdn.SetGroupVersionKind(netop.SchemeGroupVersion.WithKind("VSphereDistributedNetwork"))
		if err := reader.Get(ctx, client.ObjectKey{Name: name}, &vdn); err != nil {
			return nil, fmt.Errorf("read source VDN %q: %w", name, err)
		}
		if deletionTimestamp := vdn.GetDeletionTimestamp(); deletionTimestamp != nil && !deletionTimestamp.IsZero() {
			return nil, fmt.Errorf("source VDN %q is being deleted", name)
		}
		portGroupID, _, err := unstructured.NestedString(vdn.Object, "spec", "portGroupID")
		if err != nil {
			return nil, fmt.Errorf("read source VDN %q portGroupID: %w", name, err)
		}
		portGroupIDs, _, err := unstructured.NestedStringSlice(vdn.Object, "spec", "portGroupIDs")
		if err != nil {
			return nil, fmt.Errorf("read source VDN %q portGroupIDs: %w", name, err)
		}
		backings := make(map[string]struct{}, len(portGroupIDs)+1)
		for _, id := range portGroupIDs {
			if strings.TrimSpace(id) == "" || strings.TrimSpace(id) != id {
				return nil, fmt.Errorf("source VDN %q has an empty DVPG identity", name)
			}
			backings[id] = struct{}{}
		}
		if strings.TrimSpace(portGroupID) != portGroupID {
			return nil, fmt.Errorf("source VDN %q has an invalid DVPG identity", name)
		}
		if portGroupID != "" {
			backings[portGroupID] = struct{}{}
		}
		if len(backings) == 0 {
			return nil, fmt.Errorf("source VDN %q has no available DVPG identity", name)
		}
		return backings, nil
	}
	backings := make(map[string]string, len(ownerVDNs))
	for name := range ownerVDNs {
		ids, err := readBacking(name)
		if err != nil {
			return err
		}
		for id := range ids {
			backings[id] = name
		}
	}
	names, err := sourceVDNsForNamespaces(ctx, reader, other)
	if err != nil {
		return err
	}
	if other.Status != nil {
		for _, workflow := range other.Status.NSXWorkflows {
			names[workflow.VDNName] = struct{}{}
		}
	}
	if config := other.Spec.NetworkConfiguration; config != nil {
		for _, network := range config.NamespaceDHCPNetworks {
			names[network.VDNName] = struct{}{}
		}
		if config.ResourceNaming != nil {
			for _, network := range config.ResourceNaming.Networks {
				names[network.VDNName] = struct{}{}
			}
		}
	}
	for name := range names {
		if name == "" {
			return fmt.Errorf("namespace transition %q has an empty VDN identity", other.Name)
		}
		ids, err := readBacking(name)
		if err != nil {
			return err
		}
		for id := range ids {
			if original, shared := backings[id]; shared {
				return fmt.Errorf("VDNs %q and %q share DVPG %q", original, name, id)
			}
		}
	}
	return nil
}

func sourceVDNsForNamespaces(ctx context.Context, reader client.Reader, batch *api.NamespaceNetworkTransition) (map[string]struct{}, error) {
	if batch == nil || len(batch.Spec.Namespaces) == 0 {
		return nil, fmt.Errorf("namespace transition has no namespaces to resolve source Networks")
	}
	names := make(map[string]struct{})
	for _, namespace := range batch.Spec.Namespaces {
		if namespace == "" {
			return nil, fmt.Errorf("namespace transition %q contains an empty namespace", batch.Name)
		}
		var networks netop.NetworkList
		if err := reader.List(ctx, &networks, client.InNamespace(namespace)); err != nil {
			return nil, fmt.Errorf("list source Networks in namespace %q: %w", namespace, err)
		}
		foundSourceVDN := false
		for _, network := range networks.Items {
			if network.Spec.Type == netop.NetworkTypeNSXTVPC {
				continue
			}
			if !network.DeletionTimestamp.IsZero() {
				return nil, fmt.Errorf("Network %s/%s is being deleted; cannot verify source VDN consumers", namespace, network.Name)
			}
			provider := network.Spec.ProviderRef
			if network.Spec.Type != netop.NetworkTypeVDS || provider.APIGroup != netop.GroupName ||
				provider.Kind != "VSphereDistributedNetwork" || provider.Name == "" || provider.Namespace != "" ||
				(provider.APIVersion != "" && provider.APIVersion != netop.SchemeGroupVersion.String() && provider.APIVersion != netop.SchemeGroupVersion.Version) {
				return nil, fmt.Errorf("Network %s/%s has an unsupported or incomplete source VDN reference", namespace, network.Name)
			}
			names[provider.Name] = struct{}{}
			foundSourceVDN = true
		}
		if !foundSourceVDN {
			return nil, fmt.Errorf("namespace %q has no source VDS Networks", namespace)
		}
	}
	return names, nil
}
