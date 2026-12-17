/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package v1alpha1

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	validation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

func TestVPCCRDAdmission(t *testing.T) {
	type admissionCase struct {
		name      string
		spec, old map[string]any
		valid     bool
	}
	nextHops := []any{map[string]any{"ipAddress": "192.0.2.1"}}
	networkRoute := map[string]any{"network": "198.51.100.0/24", "nextHops": nextHops}
	allocationRoute := map[string]any{"networkIpAllocationName": "allocation", "nextHops": nextHops}
	routeWithoutDestination := map[string]any{"nextHops": nextHops}
	tests := []struct {
		resource string
		cases    []admissionCase
	}{
		{"serviceendpoints", []admissionCase{
			{"valid IPv4", map[string]any{"serviceEndpointIP": "192.0.2.1"}, nil, true},
			{"valid IPv6", map[string]any{"serviceEndpointIP": "2001:db8::1"}, nil, true},
			{"missing IP", map[string]any{}, nil, false},
			{"empty IP", map[string]any{"serviceEndpointIP": ""}, nil, false},
			{"not an IP", map[string]any{"serviceEndpointIP": "not-an-ip"}, nil, false},
			{"invalid IPv4", map[string]any{"serviceEndpointIP": "300.1.1.1"}, nil, false},
			{"unchanged IP", map[string]any{"serviceEndpointIP": "192.0.2.1"}, map[string]any{"serviceEndpointIP": "192.0.2.1"}, true},
			{"changed IP", map[string]any{"serviceEndpointIP": "192.0.2.2"}, map[string]any{"serviceEndpointIP": "192.0.2.1"}, false},
		}},
		{"vpcendpoints", []admissionCase{
			{"valid", map[string]any{"serviceEndpointName": "project:vpc:endpoint", "ipAllocationName": "allocation"}, nil, true},
			{"missing service endpoint", map[string]any{"ipAllocationName": "allocation"}, nil, false},
			{"missing allocation", map[string]any{"serviceEndpointName": "project:vpc:endpoint"}, nil, false},
			{"empty allocation", map[string]any{"serviceEndpointName": "project:vpc:endpoint", "ipAllocationName": ""}, nil, false},
			{"both empty", map[string]any{"serviceEndpointName": "", "ipAllocationName": ""}, nil, false},
			{"unchanged", map[string]any{"serviceEndpointName": "project:vpc:endpoint", "ipAllocationName": "allocation"}, map[string]any{"serviceEndpointName": "project:vpc:endpoint", "ipAllocationName": "allocation"}, true},
			{"changed endpoint", map[string]any{"serviceEndpointName": "project:vpc:other", "ipAllocationName": "allocation"}, map[string]any{"serviceEndpointName": "project:vpc:endpoint", "ipAllocationName": "allocation"}, false},
			{"changed allocation", map[string]any{"serviceEndpointName": "project:vpc:endpoint", "ipAllocationName": "other"}, map[string]any{"serviceEndpointName": "project:vpc:endpoint", "ipAllocationName": "allocation"}, false},
		}},
		{"staticroutes", []admissionCase{
			{"network only", networkRoute, nil, true},
			{"allocation only", allocationRoute, nil, true},
			{"both specified", map[string]any{"network": "198.51.100.0/24", "networkIpAllocationName": "allocation", "nextHops": nextHops}, nil, false},
			{"network with blank allocation", map[string]any{"network": "198.51.100.0/24", "networkIpAllocationName": " \t ", "nextHops": nextHops}, nil, false},
			{"allocation with blank network", map[string]any{"network": " \t ", "networkIpAllocationName": "allocation", "nextHops": nextHops}, nil, false},
			{"both omitted", routeWithoutDestination, nil, false},
			{"invalid CIDR", map[string]any{"network": "not-a-cidr", "nextHops": nextHops}, nil, false},
			{"empty network", map[string]any{"network": "", "nextHops": nextHops}, nil, false},
			{"whitespace network", map[string]any{"network": " \t ", "nextHops": nextHops}, nil, false},
			{"empty allocation", map[string]any{"networkIpAllocationName": "", "nextHops": nextHops}, nil, false},
			{"whitespace allocation", map[string]any{"networkIpAllocationName": " \t ", "nextHops": nextHops}, nil, false},
			{"missing spec", nil, nil, false},
			{"switch network to allocation", allocationRoute, networkRoute, true},
			{"switch allocation to network", networkRoute, allocationRoute, true},
			{"remove destination", routeWithoutDestination, networkRoute, false},
			{"replace network with blank allocation", map[string]any{"networkIpAllocationName": " \t ", "nextHops": nextHops}, networkRoute, false},
			{"repair legacy route without destination", networkRoute, routeWithoutDestination, true},
		}},
	}
	tests[0].cases = append(tests[0].cases,
		admissionCase{"missing spec", nil, nil, false},
		admissionCase{"whitespace IP", map[string]any{"serviceEndpointIP": " "}, nil, false},
		admissionCase{"CIDR is not IP", map[string]any{"serviceEndpointIP": "192.0.2.1/24"}, nil, false},
	)
	tests[1].cases = append(tests[1].cases, admissionCase{"missing spec", nil, nil, false})
	for _, name := range []string{" ", "Uppercase", "a_b", "a/b", "-allocation", "allocation.", strings.Repeat("a", 254)} {
		tests[1].cases = append(tests[1].cases, admissionCase{"invalid allocation " + name, map[string]any{"serviceEndpointName": "project:vpc:endpoint", "ipAllocationName": name}, nil, false})
	}
	tests[1].cases = append(tests[1].cases, admissionCase{"valid DNS subdomain allocation", map[string]any{"serviceEndpointName": "project-1:vpc_1:endpoint.1", "ipAllocationName": "allocation.example"}, nil, true})

	withoutIntent := map[string]any{"allocationSize": 1}
	withIntent := map[string]any{"allocationSize": 1, "usedFor": UsedForLBFrontend}
	tests = append(tests, struct {
		resource string
		cases    []admissionCase
	}{"ipaddressallocations", []admissionCase{
		{"create without usedFor", withoutIntent, nil, true},
		{"create with usedFor", withIntent, nil, true},
		{"leave usedFor absent", withoutIntent, withoutIntent, true},
		{"keep usedFor", withIntent, withIntent, true},
		{"add usedFor", withIntent, withoutIntent, false},
		{"remove usedFor", withoutIntent, withIntent, false},
	}})

	bindingSpec := func(targetField, targetName string, association SubnetAssociation) map[string]any {
		spec := map[string]any{"subnetName": "source", targetField: targetName}
		if association != "" {
			spec["subnetAssociation"] = string(association)
		}
		return spec
	}
	implicitTrunk := bindingSpec("targetSubnetName", "target", "")
	explicitTrunk := bindingSpec("targetSubnetName", "target", SubnetAssociationTrunk)
	branch := bindingSpec("targetSubnetName", "target", SubnetAssociationBranch)
	trunkSet := bindingSpec("targetSubnetSetName", "target-set", "")
	tests = append(tests, struct {
		resource string
		cases    []admissionCase
	}{"subnetconnectionbindingmaps", []admissionCase{
		{"create with association omitted", implicitTrunk, nil, true},
		{"create with Branch", branch, nil, true},
		{"set explicit Trunk", explicitTrunk, implicitTrunk, true},
		{"omit explicit Trunk", implicitTrunk, explicitTrunk, true},
		{"change implicit Trunk to Branch", branch, implicitTrunk, false},
		{"change explicit Trunk to Branch", branch, explicitTrunk, false},
		{"remove Branch association", implicitTrunk, branch, false},
		{"change Branch to explicit Trunk", explicitTrunk, branch, false},
		{"change trunk subnet target", bindingSpec("targetSubnetName", "other-target", ""), implicitTrunk, true},
		{"change branch subnet target", bindingSpec("targetSubnetName", "other-target", SubnetAssociationBranch), branch, true},
		{"change trunk subnet set target", bindingSpec("targetSubnetSetName", "other-set", ""), trunkSet, true},
		{"switch trunk target from subnet to subnet set", trunkSet, implicitTrunk, true},
		{"switch trunk target from subnet set to subnet", implicitTrunk, trunkSet, true},
		{"use subnet set as branch target", bindingSpec("targetSubnetSetName", "target-set", SubnetAssociationBranch), branch, false},
		{"change source subnet", map[string]any{"subnetName": "other-source", "targetSubnetName": "target"}, implicitTrunk, false},
		{"remove spec from existing binding", nil, branch, false},
	}})

	ipv6Pool := map[string]any{
		"staticIPAllocation": map[string]any{
			"enabled":    true,
			"poolRanges": []any{"2001:db8::10-2001:db8::20"},
		},
	}
	tests = append(tests, struct {
		resource string
		cases    []admissionCase
	}{"subnets", []admissionCase{
		{"IPv6 auto-allocation without pool ranges", map[string]any{
			"ipAddressType": "IPv6", "ipv6PrefixLength": int64(64),
		}, nil, true},
		{"IPv6 auto-allocation with pool ranges", map[string]any{
			"ipAddressType": "IPv6", "ipv6PrefixLength": int64(64), "advancedConfig": ipv6Pool,
		}, nil, false},
		{"IPv6 empty CIDR list with pool ranges", map[string]any{
			"ipAddressType": "IPv6", "ipAddresses": []any{}, "advancedConfig": ipv6Pool,
		}, nil, false},
		{"IPv6 empty CIDR string with pool ranges", map[string]any{
			"ipAddressType": "IPv6", "ipAddresses": []any{""}, "advancedConfig": ipv6Pool,
		}, nil, false},
		{"IPv6 explicit CIDR with pool ranges", map[string]any{
			"ipAddressType": "IPv6", "ipAddresses": []any{"2001:db8::/64"}, "advancedConfig": ipv6Pool,
		}, nil, true},
		{"dual-stack auto-allocation with pool ranges", map[string]any{
			"ipAddressType": "IPv4IPv6", "ipv6PrefixLength": int64(64), "advancedConfig": ipv6Pool,
		}, nil, false},
		{"dual-stack explicit CIDRs with pool ranges", map[string]any{
			"ipAddressType": "IPv4IPv6", "ipAddresses": []any{"192.0.2.0/24", "2001:db8::/64"}, "advancedConfig": ipv6Pool,
		}, nil, true},
	}})

	for _, tt := range tests {
		t.Run(tt.resource, func(t *testing.T) {
			validate := newVPCCRDValidator(t, tt.resource)
			for _, tc := range tt.cases {
				t.Run(tc.name, func(t *testing.T) {
					obj := map[string]any{"metadata": map[string]any{"name": "test"}}
					if tc.spec != nil {
						obj["spec"] = tc.spec
					}
					var old any
					if tc.old != nil {
						old = map[string]any{"spec": tc.old}
					}
					errs := validate(obj, old)
					if tc.valid {
						require.Empty(t, errs)
					} else {
						require.NotEmpty(t, errs)
					}
				})
			}
		})
	}
}

func TestSubnetPoolRangesWithAllocatedCIDR(t *testing.T) {
	validate := newVPCCRDValidator(t, "subnets")
	staticIPAllocation := func(ranges ...any) map[string]any {
		return map[string]any{"enabled": true, "poolRanges": ranges}
	}
	old := map[string]any{
		"spec": map[string]any{
			"ipAddressType": "IPv6",
			"advancedConfig": map[string]any{
				"staticIPAllocation": staticIPAllocation("2001:db8::10"),
			},
		},
		"status": map[string]any{"networkAddresses": []any{"2001:db8::/64"}},
	}
	updated := map[string]any{
		"spec": map[string]any{
			"ipAddressType": "IPv6",
			"advancedConfig": map[string]any{
				"staticIPAllocation": staticIPAllocation("2001:db8::10-2001:db8::20"),
			},
		},
		"status": old["status"],
	}
	require.Empty(t, validate(updated, old))

	t.Run("shared subnet can clear stale addresses", func(t *testing.T) {
		old["status"] = map[string]any{"shared": true, "networkAddresses": []any{"2001:db8::/64"}}
		updated["status"] = map[string]any{"shared": true}
		require.Empty(t, validate(updated, old))
	})

	delete(updated, "status")
	delete(old, "status")
	require.ErrorContains(t, validate(updated, old).ToAggregate(), "ipAddresses is required")
}

func newVPCCRDValidator(t *testing.T, resource string) func(map[string]any, any) field.ErrorList {
	t.Helper()
	data, err := os.ReadFile("../../../../build/yaml/crd/vpc/crd.nsx.vmware.com_" + resource + ".yaml")
	require.NoError(t, err)
	var crd extensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.Unmarshal(data, &crd))
	extensionsv1.SetDefaults_CustomResourceDefinition(&crd)
	crd.Status.StoredVersions = []string{"v1alpha1"}
	var internal apiextensions.CustomResourceDefinition
	require.NoError(t, extensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&crd, &internal, nil))
	require.Empty(t, crdvalidation.ValidateCustomResourceDefinition(context.Background(), &internal))
	var props apiextensions.JSONSchemaProps
	require.NoError(t, extensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &props, nil))
	structural, err := schema.NewStructural(&props)
	require.NoError(t, err)
	celValidator := cel.NewValidator(structural, true, celconfig.PerCallLimit)
	validator, _, err := validation.NewSchemaValidator(&props)
	require.NoError(t, err)
	return func(obj map[string]any, old any) field.ErrorList {
		path := field.NewPath("resource")
		errs := validation.ValidateCustomResource(path, obj, validator)
		celErrs, _ := celValidator.Validate(context.Background(), path, structural, obj, old, celconfig.RuntimeCELCostBudget)
		return append(errs, celErrs...)
	}
}
