// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	vapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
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
	Workflow    model.DvpgToSubnetWorkflow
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
	if err := ctx.Err(); err != nil {
		return ConversionResult{}, err
	}
	settings, err := c.PortSettings.Find(ctx, tag)
	if err != nil {
		return ConversionResult{}, fmt.Errorf("finding existing PortSetting for %s: %w", conversion.PortGroupID, err)
	}
	if len(settings) > 1 {
		return ConversionResult{}, fmt.Errorf("multiple PortSettings match DVPG %s", conversion.PortGroupID)
	}
	id := fmt.Sprintf("migration-dvpg-%x", sha256.Sum256([]byte(*tag.Tag)))
	workflow, err := c.Workflows.GetStatus(ctx, id)
	var notFound *vapierrors.NotFound
	if err != nil && !errors.As(err, &notFound) {
		return ConversionResult{}, fmt.Errorf("reading workflow %s: %w", id, err)
	}
	result := ConversionResult{}
	var taggedPath string
	if len(settings) == 1 {
		taggedPath = ptr.Deref(settings[0].Path, "")
		if !isPortSettingChild(taggedPath, conversion.SubnetPath) {
			return result, fmt.Errorf("tagged PortSetting %q for DVPG %s is outside expected Subnet %s", taggedPath, conversion.PortGroupID, conversion.SubnetPath)
		}
		if linkedPath != "" && taggedPath != linkedPath {
			return result, fmt.Errorf("tagged PortSetting %q for DVPG %s conflicts with published path %q", taggedPath, conversion.PortGroupID, linkedPath)
		}
	}
	if err == nil {
		result.WorkflowID = id
		if ptr.Deref(workflow.Id, "") != id {
			return result, fmt.Errorf("NSX returned a different workflow when reading %s", id)
		}
		if err := conversion.checkWorkflow(workflow); err != nil {
			return result, err
		}
	} else if publishedPath := cmp.Or(linkedPath, taggedPath); publishedPath != "" {
		// A committed conversion can outlive its workflow. A published link
		// gives us the exact path to verify even when the search index lags.
		return c.confirmSetting(ctx, conversion, tag, result, publishedPath, false)
	}
	request := conversion.Workflow
	request.Id = ptr.To(id)
	request.AutoCommit = ptr.To(false)
	result.WorkflowID = id
	if notFound != nil {
		request.DesiredState = ptr.To(nsxworkflow.DesiredStatePlan)
		request.Revision = nil
		request.ConversionPayload = nil
		return result, c.Workflows.Put(ctx, request)
	}
	phase := ptr.Deref(workflow.DesiredState, "")
	if phase != nsxworkflow.DesiredStatePlan && phase != nsxworkflow.DesiredStateConversion {
		return result, fmt.Errorf("NSX workflow %s is in an unexpected phase", id)
	}
	complete, err := nsxworkflow.PhaseComplete(workflow, phase)
	if err != nil || !complete {
		return result, err
	}
	if phase == nsxworkflow.DesiredStatePlan {
		if linkedPath != "" || taggedPath != "" {
			return result, fmt.Errorf("DVPG %s already has a mapped or tagged PortSetting but workflow %s is still in PLAN", conversion.PortGroupID, id)
		}
		if workflow.Revision == nil || workflow.ConversionPayload == nil {
			return result, fmt.Errorf("NSX workflow %s completed PLAN without a revision and conversion payload", id)
		}
		request.DesiredState = ptr.To(nsxworkflow.DesiredStateConversion)
		request.Revision = workflow.Revision
		request.ConversionPayload = workflow.ConversionPayload
		return result, c.Workflows.Put(ctx, request)
	}
	path, err := convertedSettingPath(workflow.WorkflowState.MigrationStatus.NsxObject, conversion.SubnetPath)
	if err != nil {
		return result, err
	}
	if linkedPath != "" && linkedPath != path {
		return result, fmt.Errorf("workflow %s realized PortSetting %q for DVPG %s, but the published path is %q", id, path, conversion.PortGroupID, linkedPath)
	}
	if taggedPath != "" && taggedPath != path {
		return result, fmt.Errorf("DVPG %s has tagged PortSetting %q but workflow %s realized %q", conversion.PortGroupID, taggedPath, id, path)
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
		dvpg.SubnetConfig == nil || ptr.Deref(dvpg.SubnetConfig.SubnetId, "") != subnetID ||
		dvpg.DistributedVlanConnectionConfig == nil || ptr.Deref(dvpg.DistributedVlanConnectionConfig.DistributedVlanConnectionId, "") == "" {
		return fmt.Errorf("DVPG conversion requires compatible DVPG, VDS, Subnet, and DVC identities")
	}
	return nil
}

func (conversion DVPGConversion) checkWorkflow(workflow model.DvpgToSubnetWorkflow) error {
	if ptr.Deref(workflow.AutoCommit, false) {
		return fmt.Errorf("existing DVPG workflow uses auto-commit")
	}
	if err := nsxworkflow.ValidateTargetScope(workflow, *conversion.Workflow.VpcPath); err != nil {
		return err
	}
	if len(workflow.DvpgSpec) != 1 || ptr.Deref(workflow.VdsRef, "") != *conversion.Workflow.VdsRef ||
		ptr.Deref(workflow.DvpgSpec[0].DvpgRef, "") != *conversion.Workflow.DvpgSpec[0].DvpgRef {
		return fmt.Errorf("existing workflow targets a different physical DVPG")
	}
	actual := conversion
	actual.Workflow = workflow
	if err := actual.validate(); err != nil {
		return err
	}
	got, want := workflow.DvpgSpec[0], conversion.Workflow.DvpgSpec[0]
	gotDVC, wantDVC := got.DistributedVlanConnectionConfig, want.DistributedVlanConnectionConfig
	gotSubnet, wantSubnet := got.SubnetConfig, want.SubnetConfig
	if *gotDVC.DistributedVlanConnectionId != *wantDVC.DistributedVlanConnectionId ||
		!matchesRequested(wantDVC.SubnetExtensionConnection, gotDVC.SubnetExtensionConnection) ||
		!matchesRequested(wantSubnet.AccessMode, gotSubnet.AccessMode) ||
		!matchesRequested(wantSubnet.ConnectivityState, gotSubnet.ConnectivityState) ||
		(len(wantDVC.GatewayAddresses) != 0 && !slices.Equal(wantDVC.GatewayAddresses, gotDVC.GatewayAddresses)) ||
		(len(wantSubnet.AssociatedIpBlockPaths) != 0 && !slices.Equal(wantSubnet.AssociatedIpBlockPaths, gotSubnet.AssociatedIpBlockPaths)) {
		return fmt.Errorf("existing workflow has a different target subnet or DVC configuration")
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
	dvc := *conversion.Workflow.DvpgSpec[0].DistributedVlanConnectionConfig.DistributedVlanConnectionId
	confirmed, err := c.PortSettings.EnsureTag(ctx, path, dvc, tag, write)
	if err == nil && confirmed {
		result.PortSettingPath = path
	}
	return result, err
}
