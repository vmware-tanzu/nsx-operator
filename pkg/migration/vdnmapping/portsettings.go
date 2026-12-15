// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"fmt"
	"strings"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/utils/ptr"

	"github.com/vmware-tanzu/nsx-operator/pkg/migration/inspection"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	nsxcommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

// NSXPortSettings uses the direct NSX clients to verify and tag a conversion.
type NSXPortSettings struct {
	Client *nsx.Client
}

func (s NSXPortSettings) Find(ctx context.Context, tag model.Tag) ([]model.VpcSubnetPortSetting, error) {
	if s.Client == nil {
		return nil, fmt.Errorf("NSX client is unavailable")
	}
	return inspection.FindMigrationPortSettings(ctx, s.Client.QueryClient, tag)
}

func (s NSXPortSettings) EnsureTag(ctx context.Context, path, dvcID string, tag model.Tag, write bool) (bool, error) {
	if s.Client == nil || s.Client.PortSettingsClient == nil || s.Client.SubnetsClient == nil {
		return false, fmt.Errorf("NSX Subnet and PortSetting clients are unavailable")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	split := strings.LastIndex(path, "/port-settings/")
	if split < 0 {
		return false, fmt.Errorf("invalid migration PortSetting path %q", path)
	}
	subnetPath, settingID := path[:split], path[split+len("/port-settings/"):]
	if !subnetPathPattern.MatchString(subnetPath) || !isPortSettingChild(path, subnetPath) {
		return false, fmt.Errorf("invalid migration PortSetting path %q", path)
	}
	org, project, vpc, subnet, err := nsxcommon.ExtractSubnetPath(subnetPath)
	if err != nil {
		return false, err
	}
	backing, err := s.Client.SubnetsClient.Get(org, project, vpc, subnet)
	if err != nil {
		return false, err
	}
	if ptr.Deref(backing.Path, "") != subnetPath || ptr.Deref(backing.MarkedForDelete, false) ||
		ptr.Deref(backing.VlanConnection, "") != "/infra/distributed-vlan-connections/"+dvcID {
		return false, fmt.Errorf("Subnet %s does not match the expected DVC %s", subnetPath, dvcID)
	}
	setting, err := s.Client.PortSettingsClient.Get(org, project, vpc, subnet, settingID)
	if err != nil {
		return false, err
	}
	if ptr.Deref(setting.Id, "") != settingID || ptr.Deref(setting.Path, "") != path || ptr.Deref(setting.IsDefault, false) ||
		ptr.Deref(setting.HasConflict, false) || ptr.Deref(setting.MarkedForDelete, false) {
		return false, fmt.Errorf("PortSetting %s is incompatible or being deleted", path)
	}
	count := 0
	for _, current := range setting.Tags {
		if ptr.Deref(current.Scope, "") != inspection.DVPGTagScope {
			continue
		}
		if ptr.Deref(current.Tag, "") != ptr.Deref(tag.Tag, "") || count > 0 {
			return false, fmt.Errorf("PortSetting %s has conflicting migration DVPG tags", path)
		}
		count++
	}
	if count == 1 || !write {
		return count == 1, nil
	}
	if setting.Revision == nil {
		return false, fmt.Errorf("PortSetting %s has no revision for a guarded tag update", path)
	}
	setting.Tags = append(setting.Tags, tag)
	_, err = s.Client.PortSettingsClient.Update(org, project, vpc, subnet, settingID, setting)
	// Confirm the persisted tag with a direct Get on the next reconcile.
	return false, err
}
