/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

// Package namespaces checks the live members of a namespace transition.
package namespaces

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// UnavailableError indicates that a batch member cannot currently be read or used.
type UnavailableError struct {
	err error
}

// Identity contains the UIDs of the live objects for one batch member.
type Identity struct {
	Name                        string
	NamespaceUID                types.UID
	NamespaceCreationTimestamp  time.Time
	SupervisorNamespaceUID      types.UID
	SupervisorCreationTimestamp time.Time
}

// PinnedIdentity is the stable identity snapshot stored in the transition's
// metadata annotation. Creation timestamps are only needed during first pinning.
type PinnedIdentity struct {
	Name                   string    `json:"name"`
	NamespaceUID           types.UID `json:"namespaceUID"`
	SupervisorNamespaceUID types.UID `json:"supervisorNamespaceUID"`
}

const IdentityAnnotation = "migration.network.vmware.com/namespace-identities"

func (e *UnavailableError) Error() string { return e.err.Error() }

func (e *UnavailableError) Unwrap() error { return e.err }

func unavailable(err error) error { return &UnavailableError{err: err} }

// Validate rejects absent or terminating members before admitting a batch and
// before dispatching a mutating handler. The lifecycle webhook prevents deleting
// or recreating either object while the persisted batch can still operate on it.
// These reads are not an atomic transaction with concurrent admission requests.
func Validate(ctx context.Context, reader client.Reader, names []string) error {
	_, err := ReadIdentities(ctx, reader, names)
	return err
}

// ReadIdentities returns a live identity snapshot for every batch member.
func ReadIdentities(ctx context.Context, reader client.Reader, names []string) ([]Identity, error) {
	if err := validateNames(names); err != nil {
		return nil, unavailable(err)
	}
	identities := make([]Identity, 0, len(names))
	for _, name := range names {
		namespace := &corev1.Namespace{}
		if err := reader.Get(ctx, types.NamespacedName{Name: name}, namespace); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, unavailable(fmt.Errorf("reading Kubernetes Namespace %q: %w", name, err))
			}
			return nil, fmt.Errorf("reading Kubernetes Namespace %q: %w", name, err)
		}
		if !namespace.DeletionTimestamp.IsZero() {
			return nil, unavailable(fmt.Errorf("Kubernetes Namespace %q is terminating", name))
		}
		supervisorNamespace, err := GetSupervisorNamespace(ctx, reader, name)
		if err != nil {
			return nil, err
		}
		if namespace.UID == "" || supervisorNamespace.GetUID() == "" {
			return nil, unavailable(fmt.Errorf("namespace %q has an empty Kubernetes Namespace or SupervisorNamespace UID", name))
		}
		identities = append(identities, Identity{
			Name: name, NamespaceUID: namespace.UID, NamespaceCreationTimestamp: namespace.CreationTimestamp.Time,
			SupervisorNamespaceUID: supervisorNamespace.GetUID(), SupervisorCreationTimestamp: supervisorNamespace.GetCreationTimestamp().Time,
		})
	}
	return identities, nil
}

// EncodeIdentityPins serializes the live object UIDs for the initial batch.
func EncodeIdentityPins(identities []Identity) (string, error) {
	pinned := make([]PinnedIdentity, 0, len(identities))
	for _, identity := range identities {
		pinned = append(pinned, PinnedIdentity{
			Name: identity.Name, NamespaceUID: identity.NamespaceUID,
			SupervisorNamespaceUID: identity.SupervisorNamespaceUID,
		})
	}
	encoded, err := json.Marshal(pinned)
	if err != nil {
		return "", fmt.Errorf("encoding namespace identity pins: %w", err)
	}
	return string(encoded), nil
}

// MatchIdentityPins confirms every current member still has its initially pinned UIDs.
// Pins for removed members are retained in the annotation for audit and ignored here.
func MatchIdentityPins(encoded string, members []string, current []Identity) (bool, error) {
	var pins []PinnedIdentity
	if err := json.Unmarshal([]byte(encoded), &pins); err != nil {
		return false, fmt.Errorf("decoding namespace identity pins: %w", err)
	}
	pinnedByName := make(map[string]PinnedIdentity, len(pins))
	for _, pin := range pins {
		if pin.Name == "" || pin.NamespaceUID == "" || pin.SupervisorNamespaceUID == "" {
			return false, fmt.Errorf("namespace identity pin is incomplete")
		}
		if _, exists := pinnedByName[pin.Name]; exists {
			return false, fmt.Errorf("namespace %q has duplicate identity pins", pin.Name)
		}
		pinnedByName[pin.Name] = pin
	}
	currentByName := make(map[string]Identity, len(current))
	for _, identity := range current {
		currentByName[identity.Name] = identity
	}
	for _, name := range members {
		pin, exists := pinnedByName[name]
		live, liveExists := currentByName[name]
		if !exists || !liveExists || pin.NamespaceUID != live.NamespaceUID || pin.SupervisorNamespaceUID != live.SupervisorNamespaceUID {
			return false, nil
		}
	}
	return true, nil
}

func validateNames(names []string) error {
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "" {
			return fmt.Errorf("namespace batch contains an empty namespace name")
		}
		if _, found := seen[name]; found {
			return fmt.Errorf("namespace %q appears more than once in the batch", name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

// GetSupervisorNamespace reads the live SupervisorNamespace and handles both served API versions.
func GetSupervisorNamespace(ctx context.Context, reader client.Reader, name string) (*unstructured.Unstructured, error) {
	var lastErr, notFoundErr error
	for _, version := range []string{"v1alpha2", "v1alpha1"} {
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(schema.GroupVersionKind{Group: "iaas.vmware.com", Version: version, Kind: "SupervisorNamespace"})
		err := reader.Get(ctx, types.NamespacedName{Name: name}, object)
		if err == nil {
			if !object.GetDeletionTimestamp().IsZero() {
				return nil, unavailable(fmt.Errorf("SupervisorNamespace %q is terminating", name))
			}
			return object, nil
		}
		lastErr = err
		if apierrors.IsNotFound(err) {
			notFoundErr = err
			continue
		}
		if meta.IsNoMatchError(err) {
			continue
		}
		return nil, fmt.Errorf("reading SupervisorNamespace %q: %w", name, err)
	}
	if notFoundErr != nil {
		return nil, unavailable(fmt.Errorf("reading SupervisorNamespace %q: %w", name, notFoundErr))
	}
	return nil, fmt.Errorf("reading SupervisorNamespace %q: %w", name, lastErr)
}
