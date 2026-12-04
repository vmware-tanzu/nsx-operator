/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

// workflowCleanupScopeDigest hashes the transition UID, action generation and
// workflow identities. Progress flags and list order do not affect the digest.
func workflowCleanupScopeDigest(req Request) string {
	identities := make([]string, 0, len(req.Status.NSXWorkflows))
	for _, workflow := range req.Status.NSXWorkflows {
		identities = append(identities, fmt.Sprintf("%q %q", workflow.VDNName, workflow.WorkflowID))
	}
	slices.Sort(identities)
	scope := fmt.Sprintf("%q %q %d\n%s", req.Object.GetUID(), req.Action, req.Generation, strings.Join(identities, "\n"))
	return fmt.Sprintf("%x", sha256.Sum256([]byte(scope)))
}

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
		if namespaceOwner != nil && completedIndependentBatch(namespaceOwner, other, ownerVDNs) {
			if err := verifyDistinctDVPGs(ctx, reader, ownerVDNs, other); err != nil {
				return fmt.Errorf("verify shared backing with namespace transition %q: %w", other.Name, err)
			}
			continue
		}
		// Incomplete mutations still need authoritative consumer evidence.
		if other.Spec.Action != api.ActionEvaluate || other.Status.LastAction == api.ActionExecute || other.Status.LastAction == api.ActionRollback || other.Status.LastAction == api.ActionCommit {
			return fmt.Errorf("cannot verify shared workflow consumers for unresolved namespace transition %q", other.Name)
		}
	}
	return nil
}

// Completed batches with disjoint recorded VDN/workflow identities are
// candidates for a live physical DVPG check before independent commit.
func completedIndependentBatch(owner, other *api.NamespaceNetworkTransition, ownerVDNs map[string]struct{}) bool {
	status := other.Status
	if status == nil || status.LastAction != api.ActionExecute || status.ActionState != api.ActionStateSucceeded || status.Phase != api.PhaseCompleted || status.ActionGeneration < 1 || len(status.NSXWorkflows) == 0 || len(ownerVDNs) == 0 {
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
// Missing source VDNs or backing identifiers must not be treated as disjoint.
func verifyDistinctDVPGs(ctx context.Context, reader client.Reader, ownerVDNs map[string]struct{}, other *api.NamespaceNetworkTransition) error {
	readBacking := func(name string) (string, error) {
		var vdn netop.VSphereDistributedNetwork
		if err := reader.Get(ctx, client.ObjectKey{Name: name}, &vdn); err != nil {
			return "", fmt.Errorf("read source VDN %q: %w", name, err)
		}
		if !vdn.DeletionTimestamp.IsZero() || vdn.Spec.PortGroupID == "" {
			return "", fmt.Errorf("source VDN %q has no available DVPG identity", name)
		}
		return vdn.Spec.PortGroupID, nil
	}
	backings := make(map[string]string, len(ownerVDNs))
	for name := range ownerVDNs {
		id, err := readBacking(name)
		if err != nil {
			return err
		}
		backings[id] = name
	}
	names := make(map[string]struct{})
	for _, workflow := range other.Status.NSXWorkflows {
		names[workflow.VDNName] = struct{}{}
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
		id, err := readBacking(name)
		if err != nil {
			return err
		}
		if original, shared := backings[id]; shared {
			return fmt.Errorf("VDNs %q and %q share DVPG %q", original, name, id)
		}
	}
	return nil
}
