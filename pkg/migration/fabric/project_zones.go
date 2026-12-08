/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package fabric

import (
	"context"
	"fmt"
	"strings"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
)

type projectZonesClient interface {
	Get(string, string, *bool) (model.Project, error)
	Update(string, string, model.Project) (model.Project, error)
}

// ensureProjectZones preserves unrelated project settings and uses the live
// revision for optimistic concurrency. Retrying rereads the current project.
func ensureProjectZones(ctx context.Context, client projectZonesClient, path string, zones []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parts := strings.Split(path, "/")
	if len(parts) != 5 || parts[0] != "" || parts[1] != "orgs" || parts[3] != "projects" || !validResourceID(parts[2]) || !validResourceID(parts[4]) || len(zones) == 0 {
		return fmt.Errorf("invalid project or empty zone list")
	}
	for _, zone := range zones {
		if strings.TrimSpace(zone) == "" || strings.TrimSpace(zone) != zone {
			return fmt.Errorf("invalid zone identity")
		}
	}
	if parts[2] == "default" && parts[4] == "default" {
		return nil
	}
	if isNil(client) {
		return fmt.Errorf("project client is required")
	}
	p, err := client.Get(parts[2], parts[4], nil)
	if err != nil {
		return fmt.Errorf("read project %s: %w", path, err)
	}
	if value(p.Id) != parts[4] || value(p.Path) != path || (p.MarkedForDelete != nil && *p.MarkedForDelete) {
		return fmt.Errorf("project %s identity or lifecycle conflict", path)
	}
	if p.VpcDeploymentScope == nil {
		return fmt.Errorf("project %s has no explicit VPC deployment scope; refusing to narrow an unknown existing scope", path)
	}
	if len(p.VpcDeploymentScope.SpanReferences) > 0 {
		return fmt.Errorf("project %s uses cluster-based network spans; cannot add zones without changing its existing scope", path)
	}
	if subset(zones, p.VpcDeploymentScope.ZoneExternalIds) {
		return nil
	}
	if p.Revision == nil {
		return fmt.Errorf("project %s has no revision for a safe update", path)
	}
	p.VpcDeploymentScope.ZoneExternalIds = sorted(append(p.VpcDeploymentScope.ZoneExternalIds, zones...))
	if _, err = client.Update(parts[2], parts[4], p); err != nil {
		return fmt.Errorf("update project %s zone scope: %w", path, err)
	}
	updated, err := client.Get(parts[2], parts[4], nil)
	if err != nil {
		return fmt.Errorf("verify project %s zone scope: %w", path, err)
	}
	if value(updated.Id) != parts[4] || value(updated.Path) != path || (updated.MarkedForDelete != nil && *updated.MarkedForDelete) || updated.VpcDeploymentScope == nil || len(updated.VpcDeploymentScope.SpanReferences) != 0 || !subset(p.VpcDeploymentScope.ZoneExternalIds, updated.VpcDeploymentScope.ZoneExternalIds) {
		return fmt.Errorf("project %s zone scope was not applied", path)
	}
	return nil
}
