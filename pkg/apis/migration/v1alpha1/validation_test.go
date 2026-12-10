/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package v1alpha1

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/listtype"
	validation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation/field"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"sigs.k8s.io/yaml"
)

// Exercise generated admission rules using the API server's CEL implementation,
// including oldSelf correlation by list-map key and its production cost budgets.
func TestInputAdmission(t *testing.T) {
	for _, stage := range []string{"controlplane", "namespaces"} {
		t.Run(stage, func(t *testing.T) {
			kind, key := "controlplanenetworktransitions", "controlPlaneAndServiceDHCPNetworks"
			if stage == "namespaces" {
				kind, key = "namespacenetworktransitions", "namespaceDHCPNetworks"
			}
			raw, err := os.ReadFile("../../../../build/yaml/crd/migration/migration.network.vmware.com_" + kind + ".yaml")
			require.NoError(t, err)
			var crd extensionsv1.CustomResourceDefinition
			require.NoError(t, yaml.Unmarshal(raw, &crd))
			extensionsv1.SetDefaults_CustomResourceDefinition(&crd)
			crd.Status.StoredVersions = []string{"v1alpha1"}
			var internalCRD apiextensions.CustomResourceDefinition
			require.NoError(t, extensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&crd, &internalCRD, nil))
			require.Empty(t, crdvalidation.ValidateCustomResourceDefinition(context.Background(), &internalCRD), "the target API server must accept the generated CRD")
			if stage == "controlplane" {
				properties := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties
				specProperties := properties["spec"].Properties
				require.Contains(t, specProperties, "targetLBProvider")
				require.Contains(t, specProperties, "nsxProjectID")
				networkProperties := specProperties["networkConfiguration"].Properties
				require.Contains(t, networkProperties, "lbSNATIPs")
				statusProperties := properties["status"].Properties
				require.Contains(t, statusProperties, "lbSNATIPAllocations")
				require.Contains(t, statusProperties, "sourceLBProvider")
				workflowProperties := statusProperties["nsxWorkflows"].Items.Schema.Properties
				require.Contains(t, workflowProperties, "workflowID")
				allocationStatus := properties["status"].Properties["lbSNATIPAllocations"].Items.Schema
				require.ElementsMatch(t, []string{"ipAddress"}, allocationStatus.Required)
			}
			var props apiextensions.JSONSchemaProps
			require.NoError(t, extensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &props, nil))
			structural, err := schema.NewStructural(&props)
			require.NoError(t, err)
			validator := cel.NewValidator(structural, true, celconfig.PerCallLimit)
			require.NotNil(t, validator)
			openAPIValidator, _, err := validation.NewSchemaValidator(&props)
			require.NoError(t, err)
			raw, err = os.ReadFile("testdata/" + stage + ".yaml")
			require.NoError(t, err)
			var example map[string]any
			require.NoError(t, yaml.Unmarshal(raw, &example))
			delete(example, "status") // Illustrative conditions omit mandatory metav1 fields.
			// Return the original nested maps: NestedMap copies would discard test mutations.
			object := func(value any, path string) map[string]any {
				t.Helper()
				m, ok := value.(map[string]any)
				require.True(t, ok, "%s must be an object", path)
				return m
			}
			spec := func(o map[string]any) map[string]any { return object(o["spec"], "spec") }
			inputs := func(o map[string]any) map[string]any {
				return object(spec(o)["networkConfiguration"], "spec.networkConfiguration")
			}
			network := func(o map[string]any) map[string]any {
				t.Helper()
				entries, ok := inputs(o)[key].([]any)
				require.True(t, ok, "spec.networkConfiguration.%s must be a list", key)
				require.NotEmpty(t, entries, "spec.networkConfiguration.%s must contain a subnet", key)
				return object(entries[0], "spec.networkConfiguration."+key+"[0]")
			}
			subnet := func(o map[string]any) map[string]any {
				return network(o)
			}
			rangeInput := func(o map[string]any) map[string]any {
				return subnet(o)["dhcpRange"].(map[string]any)
			}
			identityKey := "vdnName"
			check := func(name string, old map[string]any, change func(map[string]any), valid bool) {
				t.Helper()
				t.Run(name, func(t *testing.T) {
					obj := runtime.DeepCopyJSON(example)
					if old != nil {
						obj = runtime.DeepCopyJSON(old)
					}
					change(obj)
					errs := validation.ValidateCustomResource(field.NewPath("resource"), obj, openAPIValidator)
					celErrors, _ := validator.Validate(context.Background(), field.NewPath("resource"), structural, obj, old, celconfig.RuntimeCELCostBudget)
					errs = append(errs, celErrors...)
					errs = append(errs, listtype.ValidateListSetsAndMaps(field.NewPath("resource"), structural, obj)...)
					if valid {
						require.Empty(t, errs)
					} else {
						require.NotEmpty(t, errs)
					}
				})
			}
			legacyAction := "Rollback"
			if stage == "namespaces" {
				legacyAction = "Finalize"
			}
			legacy := runtime.DeepCopyJSON(example)
			legacy["status"] = map[string]any{"lastAction": legacyAction, "actionState": "Failed", "actionGeneration": int64(1), "observedGeneration": int64(1)}
			check("preserve historical checkpoint while reporting blocked", legacy, func(o map[string]any) {
				o["status"].(map[string]any)["phase"] = "Blocked"
			}, true)
			check("cannot advance historical checkpoint", legacy, func(o map[string]any) {
				o["status"].(map[string]any)["actionState"] = "Succeeded"
			}, false)
			check("cannot introduce unsupported checkpoint", example, func(o map[string]any) {
				o["status"] = map[string]any{"lastAction": legacyAction, "actionState": "Running", "actionGeneration": int64(1)}
			}, false)
			check("explicit empty lastAction is invalid", example, func(o map[string]any) {
				o["status"] = map[string]any{"lastAction": ""}
			}, false)
			// Supported release examples must also pass admission.
			for _, path := range []string{"testdata/" + stage + ".yaml", "../../../../build/yaml/samples/migration/" + stage + ".yaml"} {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				var supported map[string]any
				require.NoError(t, yaml.Unmarshal(data, &supported))
				delete(supported, "status") // Creation inputs; design fixtures below validate complete handler outputs.
				check("supported example "+path, supported, func(map[string]any) {}, true)
			}
			check("IPv6 DHCP start is unsupported for VDS source", nil, func(o map[string]any) {
				rangeInput(o)["start"] = "2001:db8:10::100"
			}, false)
			check("IPv6 DHCP end is unsupported for VDS source", nil, func(o map[string]any) {
				rangeInput(o)["end"] = "2001:db8:10::200"
			}, false)
			check("IPv6 DHCP gateway is unsupported for VDS source", nil, func(o map[string]any) {
				subnet(o)["gatewayAddress"] = "2001:db8:10::1"
			}, false)
			fixtures, err := os.ReadDir("testdata")
			require.NoError(t, err)
			for _, fixture := range fixtures {
				prefix := "design-controlplane"
				if stage == "namespaces" {
					prefix = "design-namespaces"
				}
				if !strings.HasPrefix(fixture.Name(), prefix) {
					continue
				}
				raw, err := os.ReadFile("testdata/" + fixture.Name())
				require.NoError(t, err)
				var snapshot map[string]any
				require.NoError(t, yaml.Unmarshal(raw, &snapshot))
				check(fixture.Name(), nil, func(o map[string]any) {
					for k := range o {
						delete(o, k)
					}
					for k, v := range snapshot {
						o[k] = v
					}
				}, true)
			}

			sourceVDN := "vdn-tenant-1"
			if stage == "controlplane" {
				sourceVDN = "vdn-cp-services-1"
			}

			optionalEntry := func(vdn, field string) map[string]any {
				return map[string]any{"fieldName": "spec.networkConfiguration.resourceNaming.networks[vdnName=" + vdn + "]." + field, "description": "Optional name for " + vdn + "; omission uses a generated name."}
			}
			optionalNames := func(o map[string]any, entries ...any) {
				if entries == nil {
					entries = []any{}
				}
				o["status"] = map[string]any{"observedGeneration": int64(1), "optionalInputs": entries}
			}
			check("optional UI naming hints", nil, func(o map[string]any) {
				optionalNames(o, optionalEntry(sourceVDN, "tgwName"), optionalEntry(sourceVDN, "vpcName"), optionalEntry(sourceVDN, "dvcName"), optionalEntry(sourceVDN, "subnetName"))
			}, true)
			check("optional inputs with no required inputs", nil, func(o map[string]any) { optionalNames(o, optionalEntry(sourceVDN, "subnetName")) }, true)
			check("optional inputs coexist with required DHCP", nil, func(o map[string]any) {
				optionalNames(o, optionalEntry(sourceVDN, "tgwName"), optionalEntry(sourceVDN, "vpcName"))
				object(o["status"], "status")["phase"] = "NeedsInput"
				object(o["status"], "status")["requiredInputs"] = []any{map[string]any{"fieldName": "spec.networkConfiguration." + key, "description": "Supply DHCP range, mask and gateway for " + sourceVDN}}
			}, true)
			check("required input needs fieldName instead of legacy key", nil, func(o map[string]any) {
				o["status"] = map[string]any{"requiredInputs": []any{map[string]any{"key": "spec.networkConfiguration." + key, "description": "Supply DHCP addressing."}}}
			}, false)
			check("clear optional inputs", nil, func(o map[string]any) { optionalNames(o) }, true)
			for _, missing := range []string{"fieldName", "description"} {
				check("optional input missing "+missing, nil, func(o map[string]any) {
					entry := optionalEntry(sourceVDN, "vpcName")
					delete(entry, missing)
					optionalNames(o, entry)
				}, false)
			}
			for _, field := range []string{"fieldName", "description"} {
				check("empty optional "+field, nil, func(o map[string]any) {
					entry := optionalEntry(sourceVDN, "vpcName")
					entry[field] = ""
					optionalNames(o, entry)
				}, false)
			}
			check("long optional field name rejected", nil, func(o map[string]any) {
				entry := optionalEntry(sourceVDN, "vpcName")
				entry["fieldName"] = strings.Repeat("a", 1025)
				optionalNames(o, entry)
			}, false)
			check("long optional description rejected", nil, func(o map[string]any) {
				entry := optionalEntry(sourceVDN, "vpcName")
				entry["description"] = strings.Repeat("a", 4097)
				optionalNames(o, entry)
			}, false)
			check("duplicate optional field name", nil, func(o map[string]any) {
				optionalNames(o, optionalEntry(sourceVDN, "tgwName"), optionalEntry(sourceVDN, "tgwName"))
			}, false)
			check("two VDNs can offer the same optional field", nil, func(o map[string]any) {
				optionalNames(o, optionalEntry(sourceVDN, "tgwName"), optionalEntry("second-vdn", "tgwName"))
			}, true)
			check("full VDN name in diagnostic field name", nil, func(o map[string]any) {
				longVDN := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)
				optionalNames(o, optionalEntry(longVDN, "subnetName"))
				object(o["status"], "status")["requiredInputs"] = []any{map[string]any{"fieldName": "spec.networkConfiguration." + key + "[vdnName=" + longVDN + "]", "description": "Supply DHCP range, mask and gateway."}}
			}, true)
			optionalSchema := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["optionalInputs"]
			require.Equal(t, "map", *optionalSchema.XListType)
			require.Equal(t, []string{"fieldName"}, optionalSchema.XListMapKeys)
			namingEntry := func(o map[string]any, entry map[string]any) {
				inputs(o)["resourceNaming"] = map[string]any{"networks": []any{entry}}
			}
			naming := func(o map[string]any, name string) {
				namingEntry(o, map[string]any{"vdnName": sourceVDN, "vpcName": name})
			}
			check("optional naming omitted", nil, func(o map[string]any) { delete(inputs(o), "resourceNaming") }, true)
			check("empty naming uses generated names", nil, func(o map[string]any) { inputs(o)["resourceNaming"] = map[string]any{} }, true)
			check("partial naming uses generated names for omitted fields", nil, func(o map[string]any) { naming(o, "migration-vpc") }, true)
			for _, value := range []string{"", ".", "..", "vpc/name", "vpc name", strings.Repeat("a", 256)} {
				check("invalid resource name "+value, nil, func(o map[string]any) { naming(o, value) }, false)
			}
			check("maximum resource name", nil, func(o map[string]any) { naming(o, strings.Repeat("a", 255)) }, true)
			namingSchema := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["networkConfiguration"].Properties["resourceNaming"]
			require.Equal(t, "map", *namingSchema.Properties["networks"].XListType)
			require.Equal(t, []string{"vdnName"}, namingSchema.Properties["networks"].XListMapKeys)
			check("VDN without names uses generated names", nil, func(o map[string]any) { namingEntry(o, map[string]any{"vdnName": sourceVDN}) }, true)
			check("missing VDN selector", nil, func(o map[string]any) { namingEntry(o, map[string]any{"tgwName": "new-tgw"}) }, false)
			for _, value := range []string{"", "not/a/vdn", "UPPERCASE", strings.Repeat("a", 254)} {
				check("invalid naming VDN "+value, nil, func(o map[string]any) { namingEntry(o, map[string]any{"vdnName": value}) }, false)
			}
			for _, field := range []string{"tgwName", "vpcName"} {
				check("per VDN "+field, nil, func(o map[string]any) {
					namingEntry(o, map[string]any{"vdnName": sourceVDN, field: "migration-resource"})
				}, true)
				check("invalid per VDN "+field, nil, func(o map[string]any) { namingEntry(o, map[string]any{"vdnName": sourceVDN, field: "invalid/name"}) }, false)
			}

			check("duplicate naming VDN", nil, func(o map[string]any) {
				inputs(o)["resourceNaming"] = map[string]any{"networks": []any{map[string]any{"vdnName": sourceVDN}, map[string]any{"vdnName": sourceVDN}}}
			}, false)
			for _, field := range []string{"dvcName", "subnetName"} {
				check("per VDN "+field, nil, func(o map[string]any) {
					namingEntry(o, map[string]any{"vdnName": sourceVDN, field: "migration-resource"})
				}, true)
				for _, invalid := range []string{"", ".", "..", "invalid/name", strings.Repeat("a", 256)} {
					check("invalid per VDN "+field+" "+invalid, nil, func(o map[string]any) { namingEntry(o, map[string]any{"vdnName": sourceVDN, field: invalid}) }, false)
				}
			}
			subnetNamed := runtime.DeepCopyJSON(example)
			spec(subnetNamed)["action"] = "Evaluate"
			namingEntry(subnetNamed, map[string]any{"vdnName": sourceVDN, "dvcName": "source-dvc", "subnetName": "source-subnet"})
			check("correct subnet name during Evaluate", subnetNamed, func(o map[string]any) {
				namingEntry(o, map[string]any{"vdnName": sourceVDN, "dvcName": "source-dvc", "subnetName": "corrected-subnet"})
			}, true)
			check("cannot change subnet name when requesting Execute", subnetNamed, func(o map[string]any) {
				spec(o)["action"] = "Execute"
				namingEntry(o, map[string]any{"vdnName": sourceVDN, "dvcName": "source-dvc", "subnetName": "changed-subnet"})
			}, false)
			if stage == "controlplane" {
				check("optional LB VPC name", nil, func(o map[string]any) {
					inputs(o)["resourceNaming"] = map[string]any{"loadBalancerVPCName": "migration-lb"}
				}, true)
				check("invalid LB VPC name", nil, func(o map[string]any) {
					inputs(o)["resourceNaming"] = map[string]any{"loadBalancerVPCName": "invalid/name"}
				}, false)
			}
			named := runtime.DeepCopyJSON(example)
			spec(named)["action"] = "Evaluate"
			naming(named, "first-name")
			check("correct resource naming during Evaluate", named, func(o map[string]any) { naming(o, "corrected-name") }, true)
			check("remove resource naming during Evaluate", named, func(o map[string]any) { delete(inputs(o), "resourceNaming") }, true)
			check("cannot change naming when requesting Execute", named, func(o map[string]any) { spec(o)["action"] = "Execute"; naming(o, "changed-name") }, false)
			check("retain naming when requesting Execute", named, func(o map[string]any) { spec(o)["action"] = "Execute" }, true)
			named["status"] = map[string]any{"lastAction": "Execute", "actionState": "Succeeded", "actionGeneration": int64(1)}
			check("cannot reopen naming after Execute", named, func(o map[string]any) { naming(o, "changed-name") }, false)
			check("unchanged", example, func(map[string]any) {}, true)

			check("creation", nil, func(map[string]any) {}, true)
			check("missing VDNName", nil, func(o map[string]any) { delete(network(o), "vdnName") }, false)
			check("invalid gateway", nil, func(o map[string]any) { subnet(o)["gatewayAddress"] = "invalid" }, false)
			check("invalid DHCP address", nil, func(o map[string]any) { rangeInput(o)["start"] = "invalid" }, false)
			for _, mask := range []string{"not-a-mask", "255.0.255.0", "255.255.255", "255.255.255.256", "ffff:ffff::", "24", "255.255.255.01"} {
				check("invalid mask "+mask, nil, func(o map[string]any) { subnet(o)["subnetMask"] = mask }, false)
			}
			for prefix := 0; prefix <= 32; prefix++ {
				mask := uint32(0)
				if prefix > 0 {
					mask = ^uint32(0) << (32 - prefix)
				}
				value := fmt.Sprintf("%d.%d.%d.%d", byte(mask>>24), byte(mask>>16), byte(mask>>8), byte(mask))
				check("valid mask "+value, nil, func(o map[string]any) { subnet(o)["subnetMask"] = value }, true)
			}

			if stage == "namespaces" {
				check("namespace status outside batch", nil, func(o map[string]any) {
					o["status"] = map[string]any{"namespaceStatuses": []any{map[string]any{"name": "outside-batch", "phase": "Completed"}}}
				}, false)
				check("partial namespace status", nil, func(o map[string]any) {
					name := spec(o)["namespaces"].([]any)[0]
					o["status"] = map[string]any{"namespaceStatuses": []any{map[string]any{"name": name, "phase": "Failed", "reason": "RebindFailed", "message": "VM timeout"}}}
				}, true)
				check("full namespace status at maximum batch size", nil, func(o map[string]any) {
					names, entries := make([]any, 1000), make([]any, 1000)
					for i := range names {
						name := fmt.Sprintf("namespace-%d", i)
						names[i], entries[i] = name, map[string]any{"name": name, "phase": "Completed"}
					}
					spec(o)["namespaces"] = names
					o["status"] = map[string]any{"namespaceStatuses": entries}
				}, true)
				for _, name := range []string{"Tenant_A", "tenant.name", "-tenant", "tenant-", "tenant/name", "tenant name"} {
					check("invalid namespace "+name, nil, func(o map[string]any) { spec(o)["namespaces"] = []any{name} }, false)
				}
				for _, name := range []string{"tenant", "tenant-01", "0", "a"} {
					check("valid namespace "+name, nil, func(o map[string]any) { spec(o)["namespaces"] = []any{name} }, true)
				}
			}
			check("rollback action scope", nil, func(o map[string]any) { spec(o)["action"] = "Rollback" }, stage == "namespaces")
			for _, legacyAction := range []string{"EVALUATE", "PLAN", "DERIVE", "EXECUTE", "ROLLBACK", "COMMIT", "FINALIZE"} {
				check("reject legacy uppercase action "+legacyAction, nil, func(o map[string]any) { spec(o)["action"] = legacyAction }, false)
			}
			for _, removed := range []string{"Plan", "Derive"} {
				check("reject removed action "+removed, nil, func(o map[string]any) { spec(o)["action"] = removed }, false)
			}
			check("commit action scope", nil, func(o map[string]any) { spec(o)["action"] = "Commit" }, stage == "namespaces")
			check("finalize action scope", nil, func(o map[string]any) { spec(o)["action"] = "Finalize" }, stage == "controlplane")
			// Infrastructure rollback is rejected before and after every checkpoint;
			// namespace rollback remains admitted before its irreversible Commit.
			for _, action := range []Action{ActionEvaluate, ActionExecute} {
				for _, state := range []ActionState{ActionStateRunning, ActionStateFailed, ActionStateSucceeded} {
					previous := runtime.DeepCopyJSON(example)
					spec(previous)["action"] = string(action)
					previous["status"] = map[string]any{"lastAction": string(action), "actionState": string(state)}
					check("rollback after "+string(action)+"/"+string(state), previous, func(o map[string]any) { spec(o)["action"] = "Rollback" }, stage == "namespaces")
					check("forward retry "+string(action)+"/"+string(state), previous, func(map[string]any) {}, true)
				}
			}
			checkpointAction := "Finalize"
			if stage == "namespaces" {
				checkpointAction = "Commit"
			}
			wrongCheckpoint := "Commit"
			if stage == "namespaces" {
				wrongCheckpoint = "Finalize"
			}
			check("reject checkpoint belonging to other kind", nil, func(o map[string]any) {
				spec(o)["action"] = checkpointAction
				o["status"] = map[string]any{"irreversibleAction": wrongCheckpoint}
			}, false)
			check("checkpoint racing with action reset", example, func(o map[string]any) {
				spec(o)["action"] = "Rollback"
				o["status"] = map[string]any{"lastAction": checkpointAction, "actionState": "Running", "irreversibleAction": checkpointAction}
			}, false)
			if stage == "namespaces" {
				previous := runtime.DeepCopyJSON(example)
				spec(previous)["action"] = checkpointAction
				previous["status"] = map[string]any{
					"lastAction": "Execute", "actionState": "Succeeded", "actionGeneration": int64(1),
					"observedGeneration": int64(1), "phase": "Completed",
					"nsxWorkflows": []any{map[string]any{"vdnName": "vdn-a", "workflowID": "workflow-a"}},
				}
				check("PONR preserves workflow identities", previous, func(o map[string]any) {
					o["status"].(map[string]any)["irreversibleAction"] = checkpointAction
				}, true)
				check("PONR cannot change workflow identities in same update", previous, func(o map[string]any) {
					o["status"].(map[string]any)["irreversibleAction"] = checkpointAction
					o["status"].(map[string]any)["nsxWorkflows"].([]any)[0].(map[string]any)["workflowID"] = "workflow-b"
				}, false)
				check("PONR cannot clear workflow identities", previous, func(o map[string]any) {
					o["status"].(map[string]any)["irreversibleAction"] = checkpointAction
					delete(o["status"].(map[string]any), "nsxWorkflows")
				}, false)
				previousReuseOnly := runtime.DeepCopyJSON(example)
				spec(previousReuseOnly)["action"] = checkpointAction
				previousReuseOnly["status"] = map[string]any{"lastAction": "Execute", "actionState": "Succeeded", "phase": "Completed"}
				check("PONR permits absent and empty workflow lists for reuse-only batch", previousReuseOnly, func(o map[string]any) {
					o["status"].(map[string]any)["irreversibleAction"] = checkpointAction
					o["status"].(map[string]any)["nsxWorkflows"] = []any{}
				}, true)
			}
			for _, state := range []ActionState{ActionStateRunning, ActionStateFailed, ActionStateSucceeded} {
				checkpointed := runtime.DeepCopyJSON(example)
				spec(checkpointed)["action"] = checkpointAction
				checkpointed["status"] = map[string]any{"lastAction": checkpointAction, "actionState": string(state), "irreversibleAction": checkpointAction}
				check(string(state)+" resume irreversible action", checkpointed, func(map[string]any) {}, true)
				check(string(state)+" cannot clear PONR", checkpointed, func(o map[string]any) { delete(o["status"].(map[string]any), "irreversibleAction") }, false)
				check(string(state)+" cannot replace PONR", checkpointed, func(o map[string]any) { o["status"].(map[string]any)["irreversibleAction"] = "Rollback" }, false)
				preflight := runtime.DeepCopyJSON(checkpointed)
				delete(preflight["status"].(map[string]any), "irreversibleAction")
				check(string(state)+" cancel before PONR", preflight, func(o map[string]any) { spec(o)["action"] = "Rollback" }, stage == "namespaces")
				for _, action := range []Action{ActionEvaluate, ActionExecute, ActionRollback} {
					check(string(state)+" reject reset to "+string(action), checkpointed, func(o map[string]any) { spec(o)["action"] = string(action) }, false)
				}
			}
			// Corrections and removals are permitted throughout evaluation. The
			// same mutations must be rejected once Execute is requested or checkpointed.
			corrections := []struct {
				name  string
				apply func(map[string]any)
			}{
				{"replace gateway", func(o map[string]any) { subnet(o)["gatewayAddress"] = "10.2.1.254" }},
				{"replace mask", func(o map[string]any) { subnet(o)["subnetMask"] = "255.255.0.0" }},
				{"replace DHCP start", func(o map[string]any) { rangeInput(o)["start"] = "10.2.1.110" }},
				{"replace DHCP end", func(o map[string]any) { rangeInput(o)["end"] = "10.2.1.210" }},
				{"remove DHCP start", func(o map[string]any) { delete(rangeInput(o), "start") }},
				{"remove DHCP end", func(o map[string]any) { delete(rangeInput(o), "end") }},
				{"remove range", func(o map[string]any) { delete(subnet(o), "dhcpRange") }},
				{"remove mask", func(o map[string]any) { delete(subnet(o), "subnetMask") }},
				{"remove gateway", func(o map[string]any) { delete(subnet(o), "gatewayAddress") }},
				{"replace VDN", func(o map[string]any) { subnet(o)[identityKey] = "corrected-network" }},
				{"remove network entry", func(o map[string]any) { inputs(o)[key] = []any{} }},
				{"remove network list", func(o map[string]any) { delete(inputs(o), key) }},
				{"remove configuration", func(o map[string]any) { delete(spec(o), "networkConfiguration") }},
			}
			for _, state := range []ActionState{"", ActionStateRunning, ActionStateFailed, ActionStateSucceeded} {
				evaluating := runtime.DeepCopyJSON(example)
				spec(evaluating)["action"] = "Evaluate"
				if state != "" {
					evaluating["status"] = map[string]any{"lastAction": "Evaluate", "actionState": string(state)}
				}
				for _, correction := range corrections {
					check("Evaluate/"+string(state)+"/"+correction.name, evaluating, correction.apply, true)
				}
				check("Evaluate/"+string(state)+" rejects invalid correction", evaluating, func(o map[string]any) { subnet(o)["gatewayAddress"] = "invalid" }, false)
			}
			// Requested actions freeze inputs before the controller checkpoints Execute.
			for _, pending := range []bool{false, true} {
				for _, withStatus := range []bool{false, true} {
					base := runtime.DeepCopyJSON(example)
					spec(base)["action"] = "Evaluate"
					if pending {
						spec(base)["action"] = "Execute"
					}
					if withStatus {
						base["status"] = map[string]any{"lastAction": "Evaluate", "actionState": "Succeeded"}
					}
					label := fmt.Sprintf("request freeze pending=%t status=%t", pending, withStatus)
					for _, correction := range corrections {
						check(label+"/"+correction.name, base, func(o map[string]any) { spec(o)["action"] = "Execute"; correction.apply(o) }, false)
					}
					check(label+" unchanged Execute", base, func(o map[string]any) { spec(o)["action"] = "Execute" }, true)
					check(label+" append subnet", base, func(o map[string]any) {
						spec(o)["action"] = "Execute"
						inputs(o)[key] = append(inputs(o)[key].([]any), map[string]any{"vdnName": "new"})
					}, false)
					partial := runtime.DeepCopyJSON(base)
					delete(subnet(partial), "gatewayAddress")
					check(label+" fill subnet", partial, func(o map[string]any) { spec(o)["action"] = "Execute"; subnet(o)["gatewayAddress"] = "10.2.1.1" }, false)
					empty := runtime.DeepCopyJSON(base)
					delete(spec(empty), "networkConfiguration")
					check(label+" initial inputs", empty, func(o map[string]any) {
						spec(o)["action"] = "Execute"
						spec(o)["networkConfiguration"] = inputs(example)
					}, false)
					if stage == "controlplane" {
						for _, selection := range []struct{ field, value string }{{"targetLBProvider", "NSX_LB"}, {"nsxProjectID", "different-project"}} {
							omitted := runtime.DeepCopyJSON(base)
							delete(spec(omitted), selection.field)
							check(label+" select "+selection.field, omitted, func(o map[string]any) { spec(o)["action"] = "Execute"; spec(o)[selection.field] = selection.value }, false)
							check(label+" evaluate "+selection.field, omitted, func(o map[string]any) { spec(o)["action"] = "Evaluate"; spec(o)[selection.field] = selection.value }, true)
						}
						check(label+" remove provider", base, func(o map[string]any) { spec(o)["action"] = "Execute"; delete(spec(o), "targetLBProvider") }, false)
					}
				}
			}
			lockedInputs := runtime.DeepCopyJSON(example)
			lockedInputs["status"] = map[string]any{"lastAction": "Execute", "actionState": "Succeeded"}
			delete(subnet(lockedInputs), "gatewayAddress")
			check("returning to Evaluate does not unlock inputs", lockedInputs, func(o map[string]any) { spec(o)["action"] = "Evaluate"; subnet(o)["gatewayAddress"] = "10.2.1.1" }, false)

			// Once Execute starts, inputs stay fixed except when Evaluate follows a
			// successfully completed namespace rollback.
			for _, action := range []Action{ActionExecute, ActionRollback, ActionCommit, ActionFinalize} {
				if (stage == "namespaces" && action == ActionFinalize) || (stage == "controlplane" && (action == ActionCommit || action == ActionRollback)) {
					continue
				}
				for _, state := range []ActionState{ActionStateRunning, ActionStateSucceeded, ActionStateFailed} {
					locked := runtime.DeepCopyJSON(example)
					object(locked["metadata"], "metadata")["generation"] = int64(1)
					spec(locked)["action"] = string(action)
					lockedStatus := map[string]any{"lastAction": string(action), "actionState": string(state), "actionGeneration": int64(1), "observedGeneration": int64(1)}
					if action == ActionRollback && state == ActionStateSucceeded {
						lockedStatus["phase"] = "RolledBack"
						lockedStatus["rollbackComplete"] = true
					}
					locked["status"] = lockedStatus
					label := string(action) + "/" + string(state)
					canReopen := stage == "namespaces" && action == ActionRollback && state == ActionStateSucceeded
					for _, correction := range corrections {
						check(label+"/"+correction.name, locked, correction.apply, false)
						check(label+"/return Evaluate/"+correction.name, locked, func(o map[string]any) { spec(o)["action"] = "Evaluate"; correction.apply(o) }, canReopen)
					}
					check(label+" unchanged", locked, func(map[string]any) {}, true)
					check(label+" append subnet", locked, func(o map[string]any) {
						inputs(o)[key] = append(inputs(o)[key].([]any), map[string]any{identityKey: "new"})
					}, false)
					partial := runtime.DeepCopyJSON(locked)
					delete(subnet(partial), "gatewayAddress")
					check(label+" fill subnet", partial, func(o map[string]any) { subnet(o)["gatewayAddress"] = "10.2.1.1" }, false)
					missing := runtime.DeepCopyJSON(locked)
					delete(spec(missing), "networkConfiguration")
					check(label+" supply inputs", missing, func(o map[string]any) { spec(o)["networkConfiguration"] = inputs(example) }, false)
					if stage == "controlplane" {
						delete(spec(locked), "nsxProjectID")
						check(label+" select different project", locked, func(o map[string]any) { spec(o)["nsxProjectID"] = "different-project"; spec(o)["action"] = "Execute" }, false)
						check(label+" remove provider", locked, func(o map[string]any) { delete(spec(o), "targetLBProvider") }, false)

					}
				}
			}

			if stage == "namespaces" {
				for _, state := range []ActionState{"", ActionStateRunning, ActionStateFailed, ActionStateSucceeded} {
					rolledBack := runtime.DeepCopyJSON(example)
					object(rolledBack["metadata"], "metadata")["generation"] = int64(1)
					spec(rolledBack)["action"] = "Rollback"
					rolledBack["status"] = map[string]any{"lastAction": "Rollback", "actionGeneration": int64(1), "observedGeneration": int64(1), "phase": "RolledBack"}
					if state != "" {
						rolledBack["status"].(map[string]any)["actionState"] = string(state)
					}
					if state == ActionStateSucceeded {
						rolledBack["status"].(map[string]any)["rollbackComplete"] = true
					}
					if state != ActionStateSucceeded {
						delete(rolledBack["status"].(map[string]any), "phase")
					}
					label := "rollback recovery/" + string(state)
					check(label+" add network during Evaluate", rolledBack, func(o map[string]any) {
						spec(o)["action"] = "Evaluate"
						inputs(o)[key] = append(inputs(o)[key].([]any), map[string]any{identityKey: "new"})
					}, state == ActionStateSucceeded)
					check(label+" cannot claim success while editing", rolledBack, func(o map[string]any) {
						spec(o)["action"] = "Evaluate"
						o["status"].(map[string]any)["actionState"] = "Succeeded"
						subnet(o)["gatewayAddress"] = "10.2.1.254"
					}, state == ActionStateSucceeded)
					// Support changing the action first and correcting inputs in a later update.
					spec(rolledBack)["action"] = "Evaluate"
					for _, correction := range corrections {
						check(label+" already requested Evaluate/"+correction.name, rolledBack, correction.apply, state == ActionStateSucceeded)
					}
					check(label+" invalid correction", rolledBack, func(o map[string]any) { subnet(o)["gatewayAddress"] = "invalid" }, false)
					check(label+" cannot edit while requesting Execute", rolledBack, func(o map[string]any) {
						spec(o)["action"] = "Execute"
						subnet(o)["gatewayAddress"] = "10.2.1.254"
					}, false)
					delete(spec(rolledBack), "networkConfiguration")
					check(label+" supply missing configuration", rolledBack, func(o map[string]any) {
						spec(o)["networkConfiguration"] = inputs(example)
					}, state == ActionStateSucceeded)
				}
				verifiedRollback := runtime.DeepCopyJSON(example)
				object(verifiedRollback["metadata"], "metadata")["generation"] = int64(2)
				spec(verifiedRollback)["action"] = "Rollback"
				verifiedRollback["status"] = map[string]any{
					"lastAction": "Rollback", "actionState": "Succeeded", "actionGeneration": int64(2),
					"observedGeneration": int64(2), "phase": "RolledBack", "rollbackComplete": true,
				}
				check("fresh Evaluate requires current rollback checkpoint", verifiedRollback, func(o map[string]any) {
					spec(o)["action"] = "Evaluate"
					subnet(o)["gatewayAddress"] = "10.2.1.254"
				}, true)
				for _, missing := range []string{"actionState", "actionGeneration", "observedGeneration", "phase", "rollbackComplete"} {
					old := runtime.DeepCopyJSON(verifiedRollback)
					delete(object(old["status"], "status"), missing)
					spec(old)["action"] = "Evaluate"
					check("missing rollback "+missing+" permits unchanged inputs", old, func(o map[string]any) {
						object(o["metadata"], "metadata")["labels"] = map[string]any{"test": "unchanged"}
					}, true)
					t.Run("missing rollback "+missing+" rejects input changes without CEL errors", func(t *testing.T) {
						updated := runtime.DeepCopyJSON(old)
						subnet(updated)["gatewayAddress"] = "10.2.1.254"
						errs, _ := validator.Validate(context.Background(), field.NewPath("resource"), structural, updated, old, celconfig.RuntimeCELCostBudget)
						require.NotEmpty(t, errs)
						require.NotContains(t, errs.ToAggregate().Error(), "no such key")
					})
				}
				for _, mutateStatus := range []struct {
					name  string
					apply func(map[string]any)
				}{
					{"stale action generation", func(s map[string]any) { s["actionGeneration"] = int64(1) }},
					{"stale observed generation", func(s map[string]any) { s["observedGeneration"] = int64(1) }},
					{"rollback did not complete", func(s map[string]any) { s["rollbackComplete"] = false }},
					{"wrong phase", func(s map[string]any) { s["phase"] = "Failed" }},
				} {
					staleRollback := runtime.DeepCopyJSON(verifiedRollback)
					mutateStatus.apply(object(staleRollback["status"], "status"))
					check("fresh Evaluate rejects "+mutateStatus.name, staleRollback, func(o map[string]any) {
						spec(o)["action"] = "Evaluate"
						subnet(o)["gatewayAddress"] = "10.2.1.254"
					}, false)
				}
				// Even an inconsistent stored rollback-success status must not bypass Commit.
				committed := runtime.DeepCopyJSON(example)
				spec(committed)["action"] = "Commit"
				committed["status"] = map[string]any{"lastAction": "Rollback", "actionState": "Succeeded", "irreversibleAction": "Commit"}
				check("rollback success cannot bypass irreversible checkpoint", committed, func(o map[string]any) {
					spec(o)["action"] = "Evaluate"
					subnet(o)["gatewayAddress"] = "10.2.1.254"
				}, false)
			}

			partial := runtime.DeepCopyJSON(example)
			partial["status"] = map[string]any{"lastAction": "Evaluate", "actionState": "Running"}
			delete(subnet(partial), "gatewayAddress")
			delete(rangeInput(partial), "end")
			check("fill partial subnet", partial, func(o map[string]any) {
				spec(o)["action"] = "Evaluate"
				subnet(o)["gatewayAddress"] = "10.2.1.1"
				rangeInput(o)["end"] = "10.2.1.200"
			}, true)
			check("remove supplied DHCP bound", partial, func(o map[string]any) { spec(o)["action"] = "Evaluate"; delete(rangeInput(o), "start") }, true)
			empty := runtime.DeepCopyJSON(example)
			delete(spec(empty), "networkConfiguration")
			check("supply initial inputs", empty, func(o map[string]any) {
				spec(o)["action"] = "Evaluate"
				spec(o)["networkConfiguration"] = inputs(example)
			}, true)
			check("append subnet", example, func(o map[string]any) {
				spec(o)["action"] = "Evaluate"
				inputs(o)[key] = append(inputs(o)[key].([]any), map[string]any{identityKey: "new"})
			}, true)
			// At the schema's maximum size, immutability must still allow legitimate updates.
			large := runtime.DeepCopyJSON(example)
			list := make([]any, 1000)
			for i := range list {
				list[i] = map[string]any{identityKey: fmt.Sprintf("vdn-%d", i), "gatewayAddress": "10.2.1.1"}
			}
			inputs(large)[key] = list
			large["status"] = map[string]any{"lastAction": "Execute", "actionState": "Succeeded"}
			check("maximum list unchanged", large, func(map[string]any) {}, true)
			check("maximum list reordered", large, func(o map[string]any) {
				l := inputs(o)[key].([]any)
				for i, j := 0, len(l)-1; i < j; i, j = i+1, j-1 {
					l[i], l[j] = l[j], l[i]
				}
			}, true)
			check("maximum list changed", large, func(o map[string]any) { subnet(o)["gatewayAddress"] = "10.2.1.254" }, false)
			if stage == "controlplane" {
				const ipv4, ipv6 = "10.2.1.50", "2001:db8:2::50"
				for _, values := range [][]any{{ipv4}} {
					check("valid LB SNAT addresses", nil, func(o map[string]any) {
						spec(o)["targetLBProvider"] = "NSX_LB"
						inputs(o)["lbSNATIPs"] = values
					}, true)
				}
				for _, values := range [][]any{{""}, {"invalid"}, {"10.2.1.50/24"}, {"2001:db8:2::50"}, {"2001:db8:2::50/64"}, {"10.2.1.50", "10.2.1.51"}, {ipv4, ipv6}} {
					check("invalid LB SNAT addresses", nil, func(o map[string]any) {
						spec(o)["targetLBProvider"] = "NSX_LB"
						inputs(o)["lbSNATIPs"] = values
					}, false)
				}
				check("LB SNAT addresses reject unsupported target", nil, func(o map[string]any) {
					spec(o)["targetLBProvider"] = "AVI"
					inputs(o)["lbSNATIPs"] = []any{ipv4}
				}, false)
				check("LB SNAT addresses permit unresolved target", nil, func(o map[string]any) {
					delete(spec(o), "targetLBProvider")
					inputs(o)["lbSNATIPs"] = []any{ipv4}
				}, true)
				withSNATInput := runtime.DeepCopyJSON(example)
				spec(withSNATInput)["targetLBProvider"] = "NSX_LB"
				check("add IPv4 LB SNAT input during evaluation", withSNATInput, func(o map[string]any) { inputs(o)["lbSNATIPs"] = []any{ipv4} }, true)
				for _, action := range []string{"Execute"} {
					check("cannot add LB SNAT input with "+action, withSNATInput, func(o map[string]any) {
						spec(o)["action"] = action
						inputs(o)["lbSNATIPs"] = []any{ipv4}
					}, false)
				}
				inputs(withSNATInput)["lbSNATIPs"] = []any{ipv4}
				check("correct LB SNAT input before reservation", withSNATInput, func(o map[string]any) { inputs(o)["lbSNATIPs"] = []any{"10.2.1.51"} }, true)
				check("remove LB SNAT input before reservation", withSNATInput, func(o map[string]any) { delete(inputs(o), "lbSNATIPs") }, true)
				ipv4Allocation := map[string]any{"ipAddress": ipv4, "allocationRef": map[string]any{"namespace": "vmware-system-netop", "name": "lb-snat-ipv4"}}
				accepted := runtime.DeepCopyJSON(withSNATInput)
				inputs(accepted)["lbSNATIPs"] = []any{ipv4}
				accepted["status"] = map[string]any{"lbSNATIPAllocations": []any{ipv4Allocation}}
				check("user-supplied address allocation may omit source reference", nil, func(o map[string]any) {
					spec(o)["targetLBProvider"] = "NSX_LB"
					inputs(o)["lbSNATIPs"] = []any{ipv4}
					o["status"] = map[string]any{"lbSNATIPAllocations": []any{map[string]any{"ipAddress": ipv4}}}
				}, true)
				check("accepted IPv4 allocation cannot replace its input", accepted, func(o map[string]any) { inputs(o)["lbSNATIPs"] = []any{"10.2.1.51"} }, false)
				check("accepted IPv4 allocation cannot remove its input", accepted, func(o map[string]any) { delete(inputs(o), "lbSNATIPs") }, false)
				check("accepted IPv4 allocation rejects IPv6 input", accepted, func(o map[string]any) { inputs(o)["lbSNATIPs"] = []any{ipv6} }, false)
				check("accepted allocation permits unrelated network correction", accepted, func(o map[string]any) { subnet(o)["gatewayAddress"] = "10.2.1.254" }, true)
				check("accepted allocation cannot clear status", accepted, func(o map[string]any) { delete(o, "status") }, false)
				check("accepted allocation cannot clear checkpoints", accepted, func(o map[string]any) { delete(object(o["status"], "status"), "lbSNATIPAllocations") }, false)
				check("accepted allocation cannot rebind", accepted, func(o map[string]any) {
					r := object(o["status"], "status")["lbSNATIPAllocations"].([]any)[0].(map[string]any)
					r["allocationRef"].(map[string]any)["name"] = "replacement-allocation"
				}, false)
				automatic := runtime.DeepCopyJSON(withSNATInput)
				delete(inputs(automatic), "lbSNATIPs")
				automatic["status"] = accepted["status"]
				check("automatic IPv4 allocation prevents later IPv4 input", automatic, func(o map[string]any) { inputs(o)["lbSNATIPs"] = []any{ipv4} }, false)
				check("automatic IPv4 allocation rejects IPv6 input", automatic, func(o map[string]any) { inputs(o)["lbSNATIPs"] = []any{ipv6} }, false)
				missingProject := runtime.DeepCopyJSON(accepted)
				delete(spec(missingProject), "nsxProjectID")
				check("accepted allocation cannot select project", missingProject, func(o map[string]any) { spec(o)["nsxProjectID"] = "other" }, false)
				unresolved := runtime.DeepCopyJSON(accepted)
				delete(spec(unresolved), "targetLBProvider")
				check("accepted allocation cannot select provider", unresolved, func(o map[string]any) { spec(o)["targetLBProvider"] = "NSX_LB" }, false)
				planned := runtime.DeepCopyJSON(withSNATInput)
				delete(inputs(planned), "lbSNATIPs")
				planned["status"] = map[string]any{"lastAction": "Execute", "actionState": "Succeeded"}
				check("cannot add LB SNAT input after Execute", planned, func(o map[string]any) { inputs(o)["lbSNATIPs"] = []any{ipv4} }, false)

				reservationData, err := os.ReadFile("testdata/controlplane-nsx-lb-reserved.yaml")
				require.NoError(t, err)
				var reserved map[string]any
				require.NoError(t, yaml.Unmarshal(reservationData, &reserved))
				check("IPv4 reservation fixture", reserved, func(map[string]any) {}, true)
				check("IPv6 allocation status is unsupported for VDS source", nil, func(o map[string]any) {
					o["status"] = map[string]any{"lbSNATIPAllocations": []any{map[string]any{"ipAddress": ipv6}}}
				}, false)
				for _, provider := range []string{"AVI", "NSX_LB", "VSPHERE_FOUNDATION"} {
					valid := provider == "NSX_LB"
					check("target provider "+provider, nil, func(o map[string]any) { spec(o)["targetLBProvider"] = provider }, valid)
					check("resolved target provider "+provider, nil, func(o map[string]any) { o["status"] = map[string]any{"targetLBProvider": provider} }, valid)
				}
				for _, provider := range []string{"HAPROXY", "AVI", "NSX_LB"} {
					check("reject unsupported source provider "+provider, nil, func(o map[string]any) { o["status"] = map[string]any{"sourceLBProvider": provider} }, false)
				}
				check("FLB source provider", nil, func(o map[string]any) { o["status"] = map[string]any{"sourceLBProvider": "VSPHERE_FOUNDATION"} }, true)
				check("singleton", example, func(o map[string]any) { o["metadata"].(map[string]any)["name"] = "another" }, false)
				check("correct project during Evaluate", example, func(o map[string]any) { spec(o)["nsxProjectID"] = "other" }, true)
				check("remove project during Evaluate", example, func(o map[string]any) { delete(spec(o), "nsxProjectID") }, true)
				empty := runtime.DeepCopyJSON(example)
				delete(spec(empty), "nsxProjectID")
				check("supply project", empty, func(o map[string]any) { spec(o)["nsxProjectID"] = "project" }, true)
			}
		})
	}
}
