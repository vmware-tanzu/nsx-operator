// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	vapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/utils/ptr"

	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/nsxworkflow"
)

type WorkflowClient interface {
	GetStatus(context.Context, string) (model.DvpgToSubnetWorkflow, error)
	Put(context.Context, model.DvpgToSubnetWorkflow) error
}

type PortSettingClient interface {
	Find(context.Context, model.Tag) ([]model.VpcSubnetPortSetting, error)
	EnsureTag(context.Context, string, string, model.Tag, bool) (bool, error)
}

// DVPGConversion describes one approved DVPG and its prepared target fabric.
// NSX refs in Workflow use compute-manager IDs. The durable migration identity
// uses the physical vCenter UUID and plain DVPG managed-object ID.
type DVPGConversion struct {
	VCenterUUID string
	PortGroupID string
	SubnetPath  string
	// DVCID is the reviewed target identity when NSX PLAN used default configuration.
	DVCID    string
	Workflow model.DvpgToSubnetWorkflow
}

type ConversionResult struct {
	WorkflowID      string
	PortSettingPath string
}

// Converter serializes lookup and submission in the migration leader. NSX's
// workflow ID and revision also fence retries after restart or a lost response.
type Converter struct {
	Workflows    WorkflowClient
	PortSettings PortSettingClient
	mu           sync.Mutex
}

// Reconcile reuses a compatible tagged setting, or plans and converts exactly
// one physical DVPG. An empty PortSettingPath means the operation is pending.
func (c *Converter) Reconcile(ctx context.Context, conversion DVPGConversion) (ConversionResult, error) {
	return c.reconcile(ctx, conversion, "")
}

func (c *Converter) reconcile(ctx context.Context, conversion DVPGConversion, linkedPath string) (ConversionResult, error) {
	if c.Workflows == nil || c.PortSettings == nil {
		return ConversionResult{}, fmt.Errorf("DVPG conversion requires NSX workflow and PortSetting clients")
	}
	tag, err := inspection.DVPGTag(conversion.VCenterUUID, conversion.PortGroupID)
	if err != nil {
		return ConversionResult{}, err
	}
	if err := conversion.validate(); err != nil {
		return ConversionResult{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reconcileSingle(ctx, conversion, linkedPath, tag, true)
}

var errUnconvertedDVPG = errors.New("DVPG has no existing conversion")

// reconcileSingle also detects and resumes workflows created before batching.
// The caller holds mu. With create=false, errUnconvertedDVPG indicates that
// the DVPG has neither a reusable setting nor an existing workflow.
func (c *Converter) reconcileSingle(ctx context.Context, conversion DVPGConversion, linkedPath string, tag model.Tag, create bool) (ConversionResult, error) {
	if err := ctx.Err(); err != nil {
		return ConversionResult{}, err
	}
	taggedPath, err := c.findSetting(ctx, conversion, tag, linkedPath)
	if err != nil {
		return ConversionResult{}, err
	}
	id := ptr.Deref(conversion.Workflow.Id, "")
	if id == "" {
		id = fmt.Sprintf("migration-dvpg-%x", sha256.Sum256([]byte(*tag.Tag)))
	}
	workflow, found, err := c.getWorkflow(ctx, id)
	if err != nil {
		return ConversionResult{}, err
	}
	result := ConversionResult{}
	if found {
		result.WorkflowID = id
		if err := conversion.checkWorkflow(workflow); err != nil {
			return result, err
		}
	} else if taggedPath != "" {
		// The exact physical DVPG tag and live Subnet/DVC checks allow a new
		// transition to adopt an existing setting without its old workflow.
		return c.confirmSetting(ctx, conversion, tag, result, taggedPath, false)
	} else if linkedPath != "" {
		// A committed conversion can outlive its workflow. A published link
		// gives us the exact path to verify even when the search index lags.
		return c.confirmSetting(ctx, conversion, tag, result, linkedPath, false)
	} else if !create {
		return result, errUnconvertedDVPG
	}

	if found && taggedPath != "" && ptr.Deref(workflow.DesiredState, "") == nsxworkflow.DesiredStatePlan {
		return c.confirmSetting(ctx, conversion, tag, result, taggedPath, false)
	}
	result.WorkflowID = id
	request := conversion.Workflow
	request.Id = &id
	request.AutoCommit = ptr.To(false)
	if !found {
		if conversion.DVCID != "" {
			return result, fmt.Errorf("reviewed PLAN workflow %s is missing", id)
		}
		return result, c.putPlan(ctx, request)
	}
	objects, err := c.advanceWorkflow(ctx, request, workflow, linkedPath != "" || taggedPath != "")
	if err != nil || objects == nil {
		return result, err
	}
	path, err := convertedSettingPath(objects, conversion.SubnetPath)
	if err != nil {
		return result, err
	}
	return c.confirmConvertedSetting(ctx, conversion, tag, result, path, linkedPath, taggedPath)
}

func (c *Converter) findSetting(ctx context.Context, conversion DVPGConversion, tag model.Tag, linkedPath string) (string, error) {
	settings, err := c.PortSettings.Find(ctx, tag)
	if err != nil {
		return "", fmt.Errorf("finding existing PortSetting for %s: %w", conversion.PortGroupID, err)
	}
	if len(settings) > 1 {
		return "", fmt.Errorf("multiple PortSettings match DVPG %s", conversion.PortGroupID)
	}
	if len(settings) == 0 {
		return "", nil
	}
	path := ptr.Deref(settings[0].Path, "")
	if !isPortSettingChild(path, conversion.SubnetPath) {
		return "", fmt.Errorf("tagged PortSetting %q for DVPG %s is outside expected Subnet %s", path, conversion.PortGroupID, conversion.SubnetPath)
	}
	if linkedPath != "" && path != linkedPath {
		return "", fmt.Errorf("tagged PortSetting %q for DVPG %s conflicts with published path %q", path, conversion.PortGroupID, linkedPath)
	}
	return path, nil
}

func (c *Converter) getWorkflow(ctx context.Context, id string) (model.DvpgToSubnetWorkflow, bool, error) {
	workflow, err := c.Workflows.GetStatus(ctx, id)
	var notFound *vapierrors.NotFound
	var notFoundValue vapierrors.NotFound
	switch {
	case errors.As(err, &notFound), errors.As(err, &notFoundValue):
		return workflow, false, nil
	case err != nil:
		return workflow, false, fmt.Errorf("reading workflow %s: %w", id, err)
	case ptr.Deref(workflow.Id, "") != id:
		return workflow, false, fmt.Errorf("NSX returned a different workflow when reading %s", id)
	default:
		return workflow, true, nil
	}
}

func (c *Converter) putPlan(ctx context.Context, request model.DvpgToSubnetWorkflow) error {
	request.DesiredState = ptr.To(nsxworkflow.DesiredStatePlan)
	request.Revision = nil
	request.ConversionPayload = nil
	return c.Workflows.Put(ctx, request)
}

// advanceWorkflow returns resource status only after CONVERSION completes.
func (c *Converter) advanceWorkflow(ctx context.Context, request, workflow model.DvpgToSubnetWorkflow, hasSetting bool) ([]model.DvpgToSubnetNsxObjectMigrationStatus, error) {
	id := *request.Id
	phase := ptr.Deref(workflow.DesiredState, "")
	if phase != nsxworkflow.DesiredStatePlan && phase != nsxworkflow.DesiredStateConversion {
		return nil, fmt.Errorf("NSX workflow %s is in an unexpected phase", id)
	}
	complete, err := nsxworkflow.PhaseComplete(workflow, phase)
	if err != nil || !complete {
		return nil, err
	}
	if phase == nsxworkflow.DesiredStatePlan {
		if hasSetting {
			return nil, fmt.Errorf("workflow %s is still in PLAN and already has a mapped or tagged PortSetting", id)
		}
		if workflow.Revision == nil || workflow.ConversionPayload == nil {
			return nil, fmt.Errorf("NSX workflow %s completed PLAN without a revision and conversion payload", id)
		}
		request.DesiredState = ptr.To(nsxworkflow.DesiredStateConversion)
		// The saved spec was checked against the approved inputs. Carry any
		// NSX defaults forward with the same revision and plan payload.
		request.DvpgSpec = workflow.DvpgSpec
		request.Revision = workflow.Revision
		request.ConversionPayload = workflow.ConversionPayload
		return nil, c.Workflows.Put(ctx, request)
	}
	return workflow.WorkflowState.MigrationStatus.NsxObject, nil
}

func (c *Converter) confirmConvertedSetting(ctx context.Context, conversion DVPGConversion, tag model.Tag, result ConversionResult, path, linkedPath, taggedPath string) (ConversionResult, error) {
	if linkedPath != "" && linkedPath != path {
		return result, fmt.Errorf("workflow %s realized PortSetting %q for DVPG %s, but the published path is %q", result.WorkflowID, path, conversion.PortGroupID, linkedPath)
	}
	if taggedPath != "" && taggedPath != path {
		return result, fmt.Errorf("DVPG %s has tagged PortSetting %q but workflow %s realized %q", conversion.PortGroupID, taggedPath, result.WorkflowID, path)
	}
	return c.confirmSetting(ctx, conversion, tag, result, path, taggedPath == "")
}

func (conversion DVPGConversion) validate() error {
	if !subnetPathPattern.MatchString(conversion.SubnetPath) || !dvpgIDPattern.MatchString(conversion.PortGroupID) || len(conversion.Workflow.DvpgSpec) != 1 {
		return fmt.Errorf("DVPG conversion requires one DVPG and a complete target VPC/Subnet path")
	}
	split := strings.LastIndex(conversion.SubnetPath, "/subnets/")
	vpcPath, subnetID := conversion.SubnetPath[:split], conversion.SubnetPath[split+len("/subnets/"):]
	dvpg := conversion.Workflow.DvpgSpec[0]
	managerID, switchID, hasManager := strings.Cut(ptr.Deref(conversion.Workflow.VdsRef, ""), ":")
	if ptr.Deref(conversion.Workflow.VpcPath, "") != vpcPath || !hasManager || !dvpgIDPattern.MatchString(managerID) ||
		!dvpgIDPattern.MatchString(switchID) || ptr.Deref(dvpg.DvpgRef, "") != managerID+":"+conversion.PortGroupID ||
		(dvpg.SubnetConfig != nil && ptr.Deref(dvpg.SubnetConfig.SubnetId, "") != subnetID) ||
		(dvpg.SubnetConfig == nil && conversion.DVCID == "") || conversion.dvcID() == "" ||
		(conversion.DVCID != "" && conversion.DVCID != conversion.dvcID()) {
		return fmt.Errorf("DVPG conversion requires compatible DVPG, VDS, Subnet, and DVC identities")
	}
	return nil
}

func (conversion DVPGConversion) dvcID() string {
	config := conversion.Workflow.DvpgSpec[0].DistributedVlanConnectionConfig
	if config == nil {
		return conversion.DVCID
	}
	return ptr.Deref(config.DistributedVlanConnectionId, "")
}

func (conversion DVPGConversion) checkWorkflow(workflow model.DvpgToSubnetWorkflow) error {
	if ptr.Deref(workflow.AutoCommit, false) {
		return fmt.Errorf("existing DVPG workflow uses auto-commit")
	}
	if err := nsxworkflow.ValidateTargetScope(workflow, *conversion.Workflow.VpcPath); err != nil {
		return err
	}
	if len(workflow.DvpgSpec) != 1 {
		return fmt.Errorf("existing workflow targets a different physical DVPG")
	}
	return conversion.checkWorkflowMember(workflow, workflow.DvpgSpec[0])
}

func (conversion DVPGConversion) checkWorkflowMember(workflow model.DvpgToSubnetWorkflow, spec model.DvpgToSubnetDvpgSpec) error {
	if ptr.Deref(workflow.VdsRef, "") != *conversion.Workflow.VdsRef ||
		ptr.Deref(spec.DvpgRef, "") != *conversion.Workflow.DvpgSpec[0].DvpgRef {
		return fmt.Errorf("existing workflow targets a different physical DVPG")
	}
	if conversion.DVCID != "" && (spec.SubnetConfig == nil || spec.DistributedVlanConnectionConfig == nil) {
		if err := conversion.checkReviewedPlan(workflow.ConversionPayload); err != nil {
			return err
		}
	}
	workflow.DvpgSpec = []model.DvpgToSubnetDvpgSpec{spec}
	actual := conversion
	actual.Workflow = workflow
	if err := actual.validate(); err != nil {
		return err
	}
	got, want := workflow.DvpgSpec[0], conversion.Workflow.DvpgSpec[0]
	gotDVC, wantDVC := got.DistributedVlanConnectionConfig, want.DistributedVlanConnectionConfig
	gotSubnet, wantSubnet := got.SubnetConfig, want.SubnetConfig
	if (wantDVC == nil) != (gotDVC == nil) || (wantSubnet == nil) != (gotSubnet == nil) ||
		(wantDVC != nil && (*gotDVC.DistributedVlanConnectionId != *wantDVC.DistributedVlanConnectionId ||
			!matchesRequested(wantDVC.SubnetExtensionConnection, gotDVC.SubnetExtensionConnection) ||
			(len(wantDVC.GatewayAddresses) != 0 && !slices.Equal(wantDVC.GatewayAddresses, gotDVC.GatewayAddresses)))) ||
		(wantSubnet != nil && (!matchesRequested(wantSubnet.AccessMode, gotSubnet.AccessMode) ||
			!matchesRequested(wantSubnet.ConnectivityState, gotSubnet.ConnectivityState) ||
			(len(wantSubnet.AssociatedIpBlockPaths) != 0 && !slices.Equal(wantSubnet.AssociatedIpBlockPaths, gotSubnet.AssociatedIpBlockPaths)))) {
		return fmt.Errorf("existing workflow has a different target subnet or DVC configuration")
	}
	return nil
}

// checkReviewedPlan ties defaulted NSX parameters to the approved payload.
func (conversion DVPGConversion) checkReviewedPlan(root *model.OrgRoot) error {
	if root == nil {
		return fmt.Errorf("reviewed workflow has no PLAN payload")
	}
	expected := map[string]string{"VpcSubnet": conversion.SubnetPath, "DistributedVlanConnection": "/infra/distributed-vlan-connections/" + conversion.DVCID}
	counts := map[string]int{}
	var walk func(data.DataValue) error
	walk = func(value data.DataValue) error {
		switch v := value.(type) {
		case *data.StructValue:
			fields := v.Fields()
			typ, _ := fields["resource_type"].(*data.StringValue)
			kind := v.Name()
			if typ != nil && typ.Value() != "" {
				kind = typ.Value()
			}
			if path, ok := expected[kind]; ok {
				actual, _ := fields["path"].(*data.StringValue)
				if actual == nil || actual.Value() != path {
					return fmt.Errorf("workflow PLAN contains an unexpected %s path", kind)
				}
				counts[kind]++
			}
			for _, child := range fields {
				if err := walk(child); err != nil {
					return err
				}
			}
		case *data.ListValue:
			for _, child := range v.List() {
				if err := walk(child); err != nil {
					return err
				}
			}
		case *data.OptionalValue:
			if v.IsSet() {
				return walk(v.Value())
			}
		}
		return nil
	}
	for _, child := range root.Children {
		if err := walk(child); err != nil {
			return err
		}
	}
	for kind := range expected {
		if counts[kind] != 1 {
			return fmt.Errorf("workflow PLAN does not uniquely identify reviewed %s", kind)
		}
	}
	return nil
}

func matchesRequested(want, got *string) bool {
	return want == nil || *want == ptr.Deref(got, "")
}

func convertedSettingPath(objects []model.DvpgToSubnetNsxObjectMigrationStatus, subnet string) (string, error) {
	var path string
	for _, object := range objects {
		if ptr.Deref(object.ResourceType, "") != "PortConfig" {
			continue
		}
		setting := ptr.Deref(object.PolicyPath, "")
		if setting == subnet+"/port-settings/default" {
			continue
		}
		if path != "" || !isPortSettingChild(setting, subnet) {
			return "", fmt.Errorf("workflow returned an ambiguous or unexpected PortSetting %q", setting)
		}
		path = setting
	}
	if path == "" {
		return "", fmt.Errorf("converted DVPG has no non-default PortSetting on %s", subnet)
	}
	return path, nil
}

func isPortSettingChild(path, subnet string) bool {
	id, ok := strings.CutPrefix(path, subnet+"/port-settings/")
	return ok && id != "default" && portSettingID.MatchString(id) && len(path) <= 1024
}

func (c *Converter) confirmSetting(ctx context.Context, conversion DVPGConversion, tag model.Tag, result ConversionResult, path string, write bool) (ConversionResult, error) {
	dvc := conversion.dvcID()
	confirmed, err := c.PortSettings.EnsureTag(ctx, path, dvc, tag, write)
	if err == nil && confirmed {
		result.PortSettingPath = path
	}
	return result, err
}
