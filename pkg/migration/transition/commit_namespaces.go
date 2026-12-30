/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transition

import (
	"context"
	"fmt"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

type commitNamespaceIdentity struct {
	supervisor types.UID
	namespace  types.UID
}

func (h *NamespaceCommitHandler) readCommitNamespace(ctx context.Context, name string) (commitNamespaceIdentity, error) {
	key := client.ObjectKey{Name: name}
	var supervisor unstructured.Unstructured
	supervisor.SetGroupVersionKind(schema.GroupVersionKind{Group: "iaas.vmware.com", Version: "v1alpha2", Kind: "SupervisorNamespace"})
	err := h.Reader.Get(ctx, key, &supervisor)
	if meta.IsNoMatchError(err) {
		supervisor.SetAPIVersion("iaas.vmware.com/v1alpha1")
		err = h.Reader.Get(ctx, key, &supervisor)
	}
	if err != nil {
		return commitNamespaceIdentity{}, fmt.Errorf("reading SupervisorNamespace %q for Commit: %w", name, err)
	}
	if supervisor.GetUID() == "" || !supervisor.GetDeletionTimestamp().IsZero() {
		return commitNamespaceIdentity{}, fmt.Errorf("SupervisorNamespace %q has no live identity for Commit", name)
	}
	var namespace corev1.Namespace
	if err := h.Reader.Get(ctx, key, &namespace); err != nil {
		return commitNamespaceIdentity{}, fmt.Errorf("reading Kubernetes Namespace %q for Commit: %w", name, err)
	}
	if namespace.UID == "" || !namespace.DeletionTimestamp.IsZero() {
		return commitNamespaceIdentity{}, fmt.Errorf("Kubernetes Namespace %q has no live identity for Commit", name)
	}
	return commitNamespaceIdentity{supervisor: supervisor.GetUID(), namespace: namespace.UID}, nil
}

func (h *NamespaceCommitHandler) readCommitNamespaces(ctx context.Context, batch *api.NamespaceNetworkTransition, checkProvider bool) (map[string]commitNamespaceIdentity, error) {
	identities := make(map[string]commitNamespaceIdentity, len(batch.Spec.Namespaces))
	for _, name := range batch.Spec.Namespaces {
		identity, err := h.readCommitNamespace(ctx, name)
		if err != nil {
			return nil, err
		}
		if checkProvider {
			var settings netop.NetworkSettingsList
			if err := h.Reader.List(ctx, &settings, client.InNamespace(name)); err != nil {
				return nil, fmt.Errorf("reading effective NetworkSettings for namespace %q: %w", name, err)
			}
			if len(settings.Items) != 1 || !settings.Items[0].DeletionTimestamp.IsZero() ||
				settings.Items[0].Provider != netop.NetworkProviderVPC || settings.Items[0].LegacyProvider != netop.NetworkProviderVSphereDistributed {
				return nil, fmt.Errorf("namespace %q does not have effective VPC networking migrated from VDS", name)
			}
		}
		identities[name] = identity
	}
	return identities, nil
}

func (h *NamespaceCommitHandler) recheckCommitNamespaces(ctx context.Context, batch *api.NamespaceNetworkTransition, expected map[string]commitNamespaceIdentity, checkProvider bool) error {
	current, err := h.readCommitNamespaces(ctx, batch, checkProvider)
	if err != nil {
		return err
	}
	for _, name := range batch.Spec.Namespaces {
		if current[name] != expected[name] {
			return fmt.Errorf("namespace %q identity changed during Commit verification", name)
		}
	}
	return nil
}
