// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/vmware-tanzu/nsx-operator/pkg/migration/nsxworkflow"
)

type batchDVPG struct {
	conversion DVPGConversion
	tag        model.Tag
	linkedPath string
}

func (c *Converter) reconcileGroup(ctx context.Context, scope types.UID, group []batchDVPG, results map[string]ConversionResult) error {
	if len(group) == 1 {
		member := group[0]
		result, err := c.reconcile(ctx, member.conversion, member.linkedPath)
		results[*member.tag.Tag] = result
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	// Derive the ID from the full approved group. A tag or link discovered on
	// retry must never change the workflow ID or its submitted membership.
	hash := sha256.New()
	fmt.Fprintf(hash, "%q", scope)
	for _, member := range group {
		fmt.Fprintf(hash, "%q", *member.tag.Tag)
	}
	id := ptr.Deref(group[0].conversion.Workflow.Id, "")
	if id == "" {
		id = fmt.Sprintf("migration-dvpg-group-%x", hash.Sum(nil))
	}
	workflow, found, err := c.getWorkflow(ctx, id)
	if err != nil {
		return err
	}
	selected := make([]batchDVPG, 0, len(group))
	if found {
		selected, err = groupWorkflowMembers(workflow, group)
		if err != nil {
			return err
		}
		for _, member := range selected {
			results[*member.tag.Tag] = ConversionResult{WorkflowID: id}
		}
	}

	// Leave existing PortSettings and older single-DVPG workflows out of new
	// requests. Once PLAN exists NSX's saved input determines membership.
	for _, member := range group {
		key := *member.tag.Tag
		if results[key].WorkflowID == id {
			continue
		}
		result, err := c.reconcileSingle(ctx, member.conversion, member.linkedPath, member.tag, false)
		results[key] = result
		if errors.Is(err, errUnconvertedDVPG) {
			if found {
				return fmt.Errorf("DVPG %s no longer has the conversion it was reusing outside workflow %s", key, id)
			}
			selected = append(selected, member)
			continue
		}
		if err != nil {
			return err
		}
	}
	if len(selected) == 0 {
		return nil
	}

	request := model.DvpgToSubnetWorkflow{
		Id: &id, AutoCommit: ptr.To(false),
		VpcPath:  group[0].conversion.Workflow.VpcPath,
		VdsRef:   group[0].conversion.Workflow.VdsRef,
		DvpgSpec: make([]model.DvpgToSubnetDvpgSpec, 0, len(selected)),
	}
	for _, member := range selected {
		request.DvpgSpec = append(request.DvpgSpec, member.conversion.Workflow.DvpgSpec[0])
		results[*member.tag.Tag] = ConversionResult{WorkflowID: id}
	}
	if !found {
		for _, member := range selected {
			if member.conversion.DVCID != "" {
				return fmt.Errorf("reviewed PLAN workflow %s is missing", id)
			}
		}
		return c.putPlan(ctx, request)
	}

	taggedPaths := make(map[string]string, len(selected))
	hasSetting := false
	for _, member := range selected {
		path, err := c.findSetting(ctx, member.conversion, member.tag, member.linkedPath)
		if err != nil {
			return err
		}
		taggedPaths[*member.tag.Tag] = path
		hasSetting = hasSetting || path != "" || member.linkedPath != ""
	}
	objects, err := c.advanceWorkflow(ctx, request, workflow, hasSetting)
	if err != nil || objects == nil {
		return err
	}
	paths, err := groupSettingPaths(objects, selected)
	if err != nil {
		return err
	}
	for _, member := range selected {
		key := *member.tag.Tag
		result, err := c.confirmConvertedSetting(ctx, member.conversion, member.tag, results[key], paths[member.conversion.SubnetPath], member.linkedPath, taggedPaths[key])
		results[key] = result
		if err != nil {
			return err
		}
	}
	return nil
}

func groupWorkflowMembers(workflow model.DvpgToSubnetWorkflow, group []batchDVPG) ([]batchDVPG, error) {
	if ptr.Deref(workflow.AutoCommit, false) || len(workflow.DvpgSpec) == 0 {
		return nil, fmt.Errorf("existing DVPG group workflow %s requires explicit commit and at least one DVPG", *workflow.Id)
	}
	if err := nsxworkflow.ValidateTargetScope(workflow, *group[0].conversion.Workflow.VpcPath); err != nil {
		return nil, err
	}
	byRef := make(map[string]batchDVPG, len(group))
	for _, member := range group {
		byRef[*member.conversion.Workflow.DvpgSpec[0].DvpgRef] = member
	}
	selected := make([]batchDVPG, 0, len(workflow.DvpgSpec))
	for _, spec := range workflow.DvpgSpec {
		ref := ptr.Deref(spec.DvpgRef, "")
		member, ok := byRef[ref]
		if !ok {
			return nil, fmt.Errorf("workflow %s has an unexpected or repeated DVPG %q", *workflow.Id, ref)
		}
		if err := member.conversion.checkWorkflowMember(workflow, spec); err != nil {
			return nil, err
		}
		delete(byRef, ref)
		selected = append(selected, member)
	}
	return selected, nil
}

// NSX returns policy paths without source DVPG IDs. Each subnet in a grouped
// workflow belongs to just one input, so resource order is immaterial.
func groupSettingPaths(objects []model.DvpgToSubnetNsxObjectMigrationStatus, selected []batchDVPG) (map[string]string, error) {
	paths := make(map[string]string, len(selected))
	for _, member := range selected {
		paths[member.conversion.SubnetPath] = ""
	}
	for _, object := range objects {
		if ptr.Deref(object.ResourceType, "") != "PortConfig" {
			continue
		}
		path := ptr.Deref(object.PolicyPath, "")
		subnet, id, _ := strings.Cut(path, "/port-settings/")
		previous, expected := paths[subnet]
		if expected && id == "default" {
			continue
		}
		if !expected || previous != "" || !isPortSettingChild(path, subnet) {
			return nil, fmt.Errorf("workflow returned an ambiguous or unexpected PortSetting %q", path)
		}
		paths[subnet] = path
	}
	for _, member := range selected {
		if paths[member.conversion.SubnetPath] == "" {
			return nil, fmt.Errorf("converted DVPG has no non-default PortSetting on %s", member.conversion.SubnetPath)
		}
	}
	return paths, nil
}
