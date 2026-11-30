/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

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
	for i := range batches.Items {
		other := &batches.Items[i]
		if namespaceOwner != nil && other.UID == namespaceOwner.UID && other.Name == namespaceOwner.Name {
			continue
		}
		if !namespaceBatchStillUsesWorkflow(other) {
			continue
		}
		for _, workflow := range other.Status.NSXWorkflows {
			if slices.Contains(workflowIDs, workflow.WorkflowID) {
				return fmt.Errorf("workflow %q is still referenced by namespace transition %q", workflow.WorkflowID, other.Name)
			}
		}
	}
	return nil
}
