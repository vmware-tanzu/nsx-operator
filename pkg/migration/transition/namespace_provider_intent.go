// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package transition

import (
	"context"
	"fmt"
	"slices"
	"strings"

	netop "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/namespaces"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

// +kubebuilder:rbac:groups=iaas.vmware.com,resources=supervisornamespaces,verbs=patch

type namespaceProviderIntent struct {
	supervisor *unstructured.Unstructured
	parent     []string
	vds, vpc   map[string]any
}

func readNamespaceProviderIntent(ctx context.Context, reader client.Reader, name string) (namespaceProviderIntent, error) {
	supervisor, err := namespaces.GetSupervisorNamespace(ctx, reader, name)
	if err != nil {
		return namespaceProviderIntent{}, err
	}
	if supervisor.GetUID() == "" {
		return namespaceProviderIntent{}, fmt.Errorf("SupervisorNamespace %q has no UID", name)
	}
	nested := []string{"spec", "networking"}
	parent := nested
	if supervisor.GroupVersionKind().Version == "v1alpha1" {
		for _, field := range []string{"vsphereNetworkConfig", "vpcNetworkConfig", "nsxNetworkConfig"} {
			if value, _, err := unstructured.NestedMap(supervisor.Object, "spec", field); err != nil {
				return namespaceProviderIntent{}, err
			} else if value != nil {
				parent = []string{"spec"}
				break
			}
		}
	}
	intent := namespaceProviderIntent{supervisor: supervisor, parent: parent}
	intent.vds, _, err = unstructured.NestedMap(supervisor.Object, append(parent, "vsphereNetworkConfig")...)
	if err != nil {
		return namespaceProviderIntent{}, err
	}
	intent.vpc, _, err = unstructured.NestedMap(supervisor.Object, append(parent, "vpcNetworkConfig")...)
	if err != nil {
		return namespaceProviderIntent{}, err
	}
	nsx, _, err := unstructured.NestedMap(supervisor.Object, append(parent, "nsxNetworkConfig")...)
	if err != nil {
		return namespaceProviderIntent{}, err
	}
	if nsx != nil || (intent.vds != nil && intent.vpc != nil) {
		return namespaceProviderIntent{}, fmt.Errorf("SupervisorNamespace %q has conflicting or unsupported provider configuration", name)
	}
	return intent, nil
}

func normalizeNamespaceTarget(target api.NamespaceVPCTarget) (api.NamespaceVPCTarget, error) {
	vpcInfo, err := common.ParseVPCResourcePath(target.VPC)
	if err != nil || vpcInfo.GetVPCPath() != target.VPC || strings.ContainsAny(target.VPC, " \t\r\n?#") || len(target.VPC) > 2048 {
		return api.NamespaceVPCTarget{}, fmt.Errorf("expected an existing NSX VPC path, got %q", target.VPC)
	}
	if len(target.SharedSubnets) == 0 || len(target.SharedSubnets) > 32 {
		return api.NamespaceVPCTarget{}, fmt.Errorf("expected 1 to 32 mapped workload Subnets")
	}
	paths, names := sets.New[string](), sets.New[string]()
	podDefault, vmDefault := false, false
	for _, subnet := range target.SharedSubnets {
		info, err := common.ParseVPCResourcePath(subnet.Path)
		if err != nil || info.ID == "" || info.GetVPCPath()+"/subnets/"+info.ID != subnet.Path ||
			strings.ContainsAny(subnet.Path, " \t\r\n?#") || len(subnet.Path) > 2048 {
			return api.NamespaceVPCTarget{}, fmt.Errorf("invalid mapped Subnet path %q", subnet.Path)
		}
		if len(validation.IsDNS1123Subdomain(subnet.Name)) != 0 || paths.Has(subnet.Path) || names.Has(subnet.Name) {
			return api.NamespaceVPCTarget{}, fmt.Errorf("mapped Subnet %q requires a unique DNS subdomain name and path", subnet.Name)
		}
		if (subnet.PodDefault && podDefault) || (subnet.VMDefault && vmDefault) ||
			((subnet.PodDefault || subnet.VMDefault) && info.GetVPCPath() != target.VPC) {
			return api.NamespaceVPCTarget{}, fmt.Errorf("each workload type can have one default Subnet in the namespace VPC")
		}
		paths.Insert(subnet.Path)
		names.Insert(subnet.Name)
		podDefault = podDefault || subnet.PodDefault
		vmDefault = vmDefault || subnet.VMDefault
	}
	target.SharedSubnets = slices.Clone(target.SharedSubnets)
	slices.SortFunc(target.SharedSubnets, func(a, b api.NamespaceSharedSubnet) int { return strings.Compare(a.Path, b.Path) })
	return target, nil
}

func (intent namespaceProviderIntent) matchesVPC(target api.NamespaceVPCTarget) (bool, error) {
	if intent.vpc == nil {
		return false, nil
	}
	var live netop.VPCConfig
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(intent.vpc, &live); err != nil {
		return false, fmt.Errorf("reading SupervisorNamespace VPC configuration: %w", err)
	}
	return live.VPC == target.VPC && equality.Semantic.DeepEqual(live.AutoCreateConfig, netop.AutoCreateVPCConfig{}) &&
		matchesSharedSubnets(target.SharedSubnets, live.SharedSubnets), nil
}

func matchesSharedSubnets(expected []api.NamespaceSharedSubnet, live []netop.SharedSubnet) bool {
	if len(live) != len(expected) {
		return false
	}
	actual := sets.New[api.NamespaceSharedSubnet]()
	for _, subnet := range live {
		actual.Insert(api.NamespaceSharedSubnet{Path: subnet.Path, Name: subnet.Name, PodDefault: subnet.PodDefault == netop.SharedSubnetDefaultTrue, VMDefault: subnet.VMDefault == netop.SharedSubnetDefaultTrue})
	}
	return actual.Equal(sets.New(expected...))
}

func (intent namespaceProviderIntent) snapshotVDS() (*apiextensionsv1.JSON, error) {
	value, err := json.Marshal(intent.vds)
	if err != nil {
		return nil, fmt.Errorf("saving source vSphere configuration: %w", err)
	}
	return &apiextensionsv1.JSON{Raw: value}, nil
}

func savedVDSConfiguration(checkpoint *api.NamespaceProviderConfiguration) (map[string]any, error) {
	var source map[string]any
	if checkpoint.VSphereNetworkConfig == nil {
		return nil, fmt.Errorf("missing saved VDS configuration")
	}
	if err := json.Unmarshal(checkpoint.VSphereNetworkConfig.Raw, &source); err != nil || source == nil {
		return nil, fmt.Errorf("invalid saved VDS configuration")
	}
	return source, nil
}

func (intent namespaceProviderIntent) applyVPC(ctx context.Context, writer client.Writer, target api.NamespaceVPCTarget) error {
	sharedSubnets := make([]any, 0, len(target.SharedSubnets))
	for _, subnet := range target.SharedSubnets {
		entry := map[string]any{"path": subnet.Path, "name": subnet.Name}
		if subnet.PodDefault {
			entry["podDefault"] = string(netop.SharedSubnetDefaultTrue)
		}
		if subnet.VMDefault {
			entry["vmDefault"] = string(netop.SharedSubnetDefaultTrue)
		}
		sharedSubnets = append(sharedSubnets, entry)
	}
	updated := intent.supervisor.DeepCopy()
	unstructured.RemoveNestedField(updated.Object, append(intent.parent, "vsphereNetworkConfig")...)
	if err := unstructured.SetNestedMap(updated.Object, map[string]any{"vpc": target.VPC, "sharedSubnets": sharedSubnets}, append(intent.parent, "vpcNetworkConfig")...); err != nil {
		return err
	}
	return writer.Patch(ctx, updated, client.MergeFromWithOptions(intent.supervisor, client.MergeFromWithOptimisticLock{}))
}

func requireVDSProvider(ctx context.Context, reader client.Reader, namespace string) error {
	var settings netop.NetworkSettings
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "default"}, &settings); err != nil {
		return fmt.Errorf("reading NetworkSettings/default: %w", err)
	}
	if !settings.DeletionTimestamp.IsZero() || settings.Provider != netop.NetworkProviderVSphereDistributed || settings.LegacyProvider != "" {
		return fmt.Errorf("expected NetworkSettings/default with VDS provider and no legacyProvider, found %q and %q", settings.Provider, settings.LegacyProvider)
	}
	return nil
}
