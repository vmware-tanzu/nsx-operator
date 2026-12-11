// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	vpc "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/namespaces"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

// +kubebuilder:rbac:groups=netoperator.vmware.com,resources=namespacenetworkconfigurations,verbs=get
// +kubebuilder:rbac:groups=netoperator.vmware.com,resources=networksettings,resourceNames=default,verbs=get

type namespaceProviderPending string

func (e namespaceProviderPending) Error() string { return string(e) }

// observeNamespaceProvider follows the per-namespace configuration through the
// controller references and the associations published on the core Namespace.
func observeNamespaceProvider(ctx context.Context, reader client.Reader, name, lbVPC string, expected *api.NamespaceVPCTarget) error {
	supervisor, err := namespaces.GetSupervisorNamespace(ctx, reader, name)
	if err != nil {
		return err
	}
	intent, found, err := unstructured.NestedMap(supervisor.Object, "spec", "networking", "vpcNetworkConfig")
	if err == nil && !found && supervisor.GroupVersionKind().Version == "v1alpha1" {
		intent, _, err = unstructured.NestedMap(supervisor.Object, "spec", "vpcNetworkConfig")
	}
	if err != nil {
		return fmt.Errorf("reading SupervisorNamespace VPC intent: %w", err)
	}
	targetVPC, _, err := unstructured.NestedString(intent, "vpc")
	if err != nil {
		return fmt.Errorf("reading SupervisorNamespace VPC path: %w", err)
	}
	_, autoCreate, err := unstructured.NestedMap(intent, "vpcConfig")
	if err != nil {
		return fmt.Errorf("reading SupervisorNamespace auto-create configuration: %w", err)
	}
	if (targetVPC != "") == autoCreate {
		return namespaceProviderPending("waiting for SupervisorNamespace VPC intent")
	}
	if expected != nil {
		matches, err := (namespaceProviderIntent{vpc: intent}).matchesVPC(*expected)
		if err != nil {
			return err
		}
		if !matches {
			return namespaceProviderPending("waiting for the intended VPC and shared Subnets in SupervisorNamespace")
		}
	}

	ns, nnc, err := readReconciledNamespaceConfiguration(ctx, reader, supervisor)
	if err != nil {
		return err
	}
	autoConfig := nnc.Spec.VPCConfig.AutoCreateConfig
	if nnc.Spec.Type != netop.NetworkProviderVPC || nnc.Spec.VPCConfig.VPC != targetVPC ||
		(autoCreate && (autoConfig.NSXProject == "" || autoConfig.VPCConnectivityProfile == "")) {
		return namespaceProviderPending("waiting for the intended VPC in NamespaceNetworkConfiguration")
	}
	if expected != nil && (targetVPC != expected.VPC || !matchesSharedSubnets(expected.SharedSubnets, nnc.Spec.VPCConfig.SharedSubnets)) {
		return namespaceProviderPending("waiting for the intended shared Subnets in NamespaceNetworkConfiguration")
	}
	configName := ns.Annotations[common.AnnotationVPCNetworkConfig]
	if configName == "" {
		return namespaceProviderPending("waiting for the Namespace's VPCNetworkConfiguration reference")
	}
	var config vpc.VPCNetworkConfiguration
	if err := reader.Get(ctx, client.ObjectKey{Name: configName}, &config); err != nil {
		return fmt.Errorf("reading VPCNetworkConfiguration %s: %w", configName, err)
	}
	if !config.DeletionTimestamp.IsZero() || !metav1.IsControlledBy(&config, nnc) || config.Spec.VPC != targetVPC {
		return namespaceProviderPending("waiting for the NamespaceNetworkConfiguration-owned VPCNetworkConfiguration with the intended VPC")
	}
	if autoCreate && (config.Spec.NSXProject != autoConfig.NSXProject || config.Spec.VPCConnectivityProfile != autoConfig.VPCConnectivityProfile) {
		return namespaceProviderPending("waiting for the VPCNetworkConfiguration to reflect the auto-create configuration")
	}
	if config.Spec.LoadBalancerVPC != lbVPC {
		return namespaceProviderPending("waiting for the shared loadBalancerVPC in VPCNetworkConfiguration")
	}
	if expected != nil {
		var subnets []netop.SharedSubnet
		for _, subnet := range config.Spec.Subnets {
			entry := netop.SharedSubnet{Path: subnet.Path, Name: subnet.Name}
			if subnet.PodDefault {
				entry.PodDefault = netop.SharedSubnetDefaultTrue
			}
			if subnet.VMDefault {
				entry.VMDefault = netop.SharedSubnetDefaultTrue
			}
			subnets = append(subnets, entry)
		}
		if !matchesSharedSubnets(expected.SharedSubnets, subnets) {
			return namespaceProviderPending("waiting for the intended shared Subnets in VPCNetworkConfiguration")
		}
	}
	if len(config.Status.VPCs) == 0 || config.Status.VPCs[0].VPCPath == "" || (targetVPC != "" && config.Status.VPCs[0].VPCPath != targetVPC) {
		return namespaceProviderPending("waiting for VPC realization in VPCNetworkConfiguration")
	}

	var settings netop.NetworkSettings
	if err := reader.Get(ctx, client.ObjectKey{Namespace: name, Name: "default"}, &settings); err != nil {
		return fmt.Errorf("reading NetworkSettings/default: %w", err)
	}
	if !settings.DeletionTimestamp.IsZero() || !metav1.IsControlledBy(&settings, nnc) ||
		settings.Provider != netop.NetworkProviderVPC || settings.LegacyProvider != netop.NetworkProviderVSphereDistributed {
		return namespaceProviderPending("waiting for NetworkSettings/default owned by the current NamespaceNetworkConfiguration with provider vpc and legacyProvider vsphere-distributed")
	}
	return nil
}

func readReconciledNamespaceConfiguration(ctx context.Context, reader client.Reader, supervisor *unstructured.Unstructured) (*corev1.Namespace, *netop.NamespaceNetworkConfiguration, error) {
	name := supervisor.GetName()
	var ns corev1.Namespace
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, &ns); err != nil {
		return nil, nil, fmt.Errorf("reading Namespace: %w", err)
	}
	nncName := ns.Labels[netop.NamespaceNetworkLabelKey]
	if !ns.DeletionTimestamp.IsZero() || nncName == "" {
		return nil, nil, namespaceProviderPending("waiting for a live Namespace with an associated NamespaceNetworkConfiguration")
	}
	var nnc netop.NamespaceNetworkConfiguration
	if err := reader.Get(ctx, client.ObjectKey{Name: nncName}, &nnc); err != nil {
		return nil, nil, fmt.Errorf("reading NamespaceNetworkConfiguration %s: %w", nncName, err)
	}
	if !nnc.DeletionTimestamp.IsZero() || !metav1.IsControlledBy(&nnc, supervisor) {
		return nil, nil, namespaceProviderPending("waiting for the SupervisorNamespace-owned NamespaceNetworkConfiguration")
	}
	ready := meta.FindStatusCondition(nnc.GetConditions(), netop.NamespaceNetworkConditionReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.ObservedGeneration != nnc.Generation || nnc.Status == nil ||
		!slices.ContainsFunc(nnc.Status.AssociatedNamespaces, func(entry netop.NamespaceNetworkAssociation) bool {
			return entry.Name == name && entry.Status == netop.NamespaceNetworkReconciled
		}) {
		return nil, nil, namespaceProviderPending("waiting for the current NamespaceNetworkConfiguration to reconcile this namespace")
	}
	return &ns, &nnc, nil
}

func namespaceProviderWait(req Request, message string) Result {
	setNamespaceProviderCondition(req, metav1.ConditionFalse, "ProviderHandoffPending", message)
	return Result{Outcome: OutcomeInProgress, RequeueAfter: 15 * time.Second}
}

func namespaceProviderError(req Request, reason string, err error) (Result, error) {
	var pending namespaceProviderPending
	var unavailable *namespaces.UnavailableError
	if errors.As(err, &pending) || errors.As(err, &unavailable) || apierrors.IsNotFound(err) || retryableReservationRead(err) {
		return namespaceProviderWait(req, err.Error()), nil
	}
	setNamespaceProviderCondition(req, metav1.ConditionFalse, reason, err.Error())
	return Result{}, err
}

func setNamespaceProviderCondition(req Request, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&req.Status.Conditions, metav1.Condition{Type: api.ConditionNetworkProviderTransitioned,
		Status: status, Reason: reason, Message: message, ObservedGeneration: req.Generation})
}
