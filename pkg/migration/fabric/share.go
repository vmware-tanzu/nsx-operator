/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package fabric

import (
	"context"
	"fmt"
	"strings"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

type ipBlockShareAPI interface {
	Get(string) (model.Share, error)
	Patch(string, model.Share, *bool) error
	List(*string, *bool, *bool, *string, *int64, *bool, *string) (model.ShareListResult, error)
}

type sharedIPBlockAPI interface {
	Get(string, string) (model.SharedResource, error)
	Patch(string, string, model.SharedResource, *bool) error
	List(string, *string) (model.SharedResourceListResult, error)
}

// ensureIPBlockShare reconciles a dedicated share without changing any other
// share. Policy reads are the verification mechanism: TB2 does not expose
// realized entities for these share objects.
func ensureIPBlockShare(ctx context.Context, shares ipBlockShareAPI, resources sharedIPBlockAPI, cluster, project, block string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parts := strings.Split(project, "/")
	id := strings.TrimPrefix(block, "/infra/ip-blocks/")
	if cluster == "" || len(parts) != 5 || parts[0] != "" || parts[1] != "orgs" || parts[3] != "projects" || !validResourceID(parts[2]) || !validResourceID(parts[4]) || id == block || !validResourceID(id) {
		return fmt.Errorf("invalid IP block share scope")
	}
	if parts[2] == "default" && parts[4] == "default" {
		return nil
	}
	if isNil(shares) || isNil(resources) {
		return fmt.Errorf("IP block share clients are required")
	}
	shareID := name("", "ipblock-share", cluster+"\x00"+project+"\x00"+block)
	sharePath := "/infra/shares/" + shareID
	tags := []model.Tag{{Scope: common.String(common.TagScopeCluster), Tag: common.String(cluster)}}
	share, err := shares.Get(shareID)
	if err == nil {
		if value(share.Id) != shareID || value(share.Path) != sharePath || (share.MarkedForDelete != nil && *share.MarkedForDelete) || (share.HasConflict != nil && *share.HasConflict) || value(share.SharingStrategy) != model.Share_SHARING_STRATEGY_NONE_DESCENDANTS || !equalSet(share.SharedWith, []string{project}) {
			return fmt.Errorf("incompatible IP block share %s", sharePath)
		}
		own, ownErr := resources.Get(shareID, shareID)
		if ownErr == nil {
			if !validOwnedSharedBlock(own, shareID, sharePath, block) {
				return fmt.Errorf("incompatible shared IP block %s", block)
			}
			if _, e := recordOrigin(ctx, Resource{Kind: Kind("ip-block-share"), Path: sharePath}, ResourceOriginUnknown); e != nil {
				return e
			}
			_, e := recordOrigin(ctx, Resource{Kind: Kind("shared-ip-block"), Path: sharePath + "/resources/" + shareID}, ResourceOriginUnknown)
			return e
		}
		if !absent(ownErr) {
			return fmt.Errorf("read shared IP block %s: %w", block, ownErr)
		}
	} else if !absent(err) {
		return fmt.Errorf("read IP block share %s: %w", sharePath, err)
	}
	parentMissing := absent(err)
	shared, err := findExistingIPBlockShare(ctx, shares, resources, shareID, project, block)
	if err != nil {
		return err
	}
	if shared != nil {
		// A prior attempt may have created the parent before a competing share
		// won. Preserve its known provenance without deleting an unverified share.
		if !parentMissing {
			if _, err := recordOrigin(ctx, Resource{Kind: Kind("ip-block-share"), Path: sharePath}, ResourceOriginUnknown); err != nil {
				return fmt.Errorf("record empty share %s: %w", sharePath, err)
			}
		}
		if _, err := recordOrigin(ctx, Resource{Kind: Kind("ip-block-share"), Path: shared.parent}, ResourceOriginAdopted); err != nil {
			return err
		}
		_, err := recordOrigin(ctx, Resource{Kind: Kind("shared-ip-block"), Path: shared.child}, ResourceOriginAdopted)
		return err
	}
	if parentMissing {
		resourceRef := Resource{Kind: Kind("ip-block-share"), Path: sharePath}
		newIntent, e := recordOrigin(ctx, resourceRef, ResourceOriginUnknown)
		if e != nil {
			return fmt.Errorf("record share intent: %w", e)
		}
		strategy := model.Share_SHARING_STRATEGY_NONE_DESCENDANTS
		share = model.Share{Id: &shareID, SharedWith: []string{project}, SharingStrategy: &strategy, Tags: tags}
		if err = shares.Patch(shareID, share, nil); err != nil {
			return fmt.Errorf("create IP block share %s: %w", sharePath, err)
		}
		if newIntent {
			if _, e = recordOrigin(ctx, resourceRef, ResourceOriginCreated); e != nil {
				return fmt.Errorf("record share creation: %w", e)
			}
		}
		share, err = shares.Get(shareID)
	}
	if err != nil {
		return fmt.Errorf("read IP block share %s: %w", sharePath, err)
	}
	if value(share.Id) != shareID || value(share.Path) != sharePath || (share.MarkedForDelete != nil && *share.MarkedForDelete) || (share.HasConflict != nil && *share.HasConflict) || value(share.SharingStrategy) != model.Share_SHARING_STRATEGY_NONE_DESCENDANTS || !equalSet(share.SharedWith, []string{project}) {
		return fmt.Errorf("incompatible IP block share %s", sharePath)
	}
	if _, err := recordOrigin(ctx, Resource{Kind: Kind("ip-block-share"), Path: sharePath}, ResourceOriginUnknown); err != nil {
		return fmt.Errorf("record share origin: %w", err)
	}
	resource, err := resources.Get(shareID, shareID)
	if absent(err) {
		resourceRef := Resource{Kind: Kind("shared-ip-block"), Path: sharePath + "/resources/" + shareID}
		newIntent, e := recordOrigin(ctx, resourceRef, ResourceOriginUnknown)
		if e != nil {
			return fmt.Errorf("record shared resource intent: %w", e)
		}
		permission := model.SharedResource_WITH_PERMISSION_ASSOCIATION_ONLY
		includeChildren := false
		resource = model.SharedResource{Id: &shareID, WithPermission: &permission, ResourceObjects: []model.ResourceObject{{ResourcePath: &block, IncludeChildren: &includeChildren}}, Tags: tags}
		if err = resources.Patch(shareID, shareID, resource, nil); err != nil {
			return fmt.Errorf("share IP block %s via %s failed; the share may be empty and requires reconciliation: %w", block, sharePath, err)
		}
		if newIntent {
			if _, e = recordOrigin(ctx, resourceRef, ResourceOriginCreated); e != nil {
				return fmt.Errorf("record shared resource creation: %w", e)
			}
		}
		resource, err = resources.Get(shareID, shareID)
	}
	if err != nil {
		return fmt.Errorf("read shared IP block %s: %w", block, err)
	}
	if !validOwnedSharedBlock(resource, shareID, sharePath, block) {
		return fmt.Errorf("incompatible shared IP block %s", block)
	}
	if _, err := recordOrigin(ctx, Resource{Kind: Kind("shared-ip-block"), Path: sharePath + "/resources/" + shareID}, ResourceOriginUnknown); err != nil {
		return fmt.Errorf("record shared resource origin: %w", err)
	}
	return nil
}

func validOwnedSharedBlock(resource model.SharedResource, id, parent, block string) bool {
	return value(resource.Id) == id && value(resource.Path) == parent+"/resources/"+id && (resource.MarkedForDelete == nil || !*resource.MarkedForDelete) && (resource.HasConflict == nil || !*resource.HasConflict) && value(resource.WithPermission) == model.SharedResource_WITH_PERMISSION_ASSOCIATION_ONLY && len(resource.ResourceObjects) == 1 && value(resource.ResourceObjects[0].ResourcePath) == block && (resource.ResourceObjects[0].IncludeChildren == nil || !*resource.ResourceObjects[0].IncludeChildren) && (len(resource.PermittedConsumerTypes) == 0 || containsAll(resource.PermittedConsumerTypes, []string{"VpcConnectivityProfile"}))
}

type existingIPBlockShare struct{ parent, child string }

// Share list supports cursor pagination. SharedResource List does not accept a
// cursor in the SDK, so a partial response must block creation.
func findExistingIPBlockShare(ctx context.Context, shares ipBlockShareAPI, resources sharedIPBlockAPI, ownID, project, block string) (*existingIPBlockShare, error) {
	var cursor *string
	seen := map[string]bool{}
	var selected *existingIPBlockShare
	includeInactive := true
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := shares.List(cursor, &includeInactive, &includeInactive, nil, nil, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("list IP block shares: %w", err)
		}
		for _, parent := range page.Results {
			id := value(parent.Id)
			if id == ownID {
				continue
			}
			covers := false
			unknownGlobal := false
			for _, target := range parent.SharedWith {
				if target == project {
					covers = true
				}
				if target == "ANY" {
					unknownGlobal = true
				}
			}
			if !covers && !unknownGlobal {
				continue
			}
			if !validResourceID(id) || value(parent.Path) != "/infra/shares/"+id {
				return nil, fmt.Errorf("invalid matching share identity")
			}
			children, e := resources.List(id, nil)
			if e != nil {
				return nil, fmt.Errorf("list shared resources for %s: %w", value(parent.Path), e)
			}
			if value(children.Cursor) != "" || (children.ResultCount != nil && *children.ResultCount > int64(len(children.Results))) {
				return nil, fmt.Errorf("incomplete shared resources for %s: SDK does not support continuation", value(parent.Path))
			}
			for _, child := range children.Results {
				matches := false
				for _, item := range child.ResourceObjects {
					if value(item.ResourcePath) == block {
						matches = true
					}
				}
				if !matches {
					continue
				}
				if unknownGlobal && !covers {
					return nil, fmt.Errorf("cannot verify global share target for %s", value(parent.Path))
				}
				cid := value(child.Id)
				permission := value(child.WithPermission)
				if (parent.MarkedForDelete != nil && *parent.MarkedForDelete) || (parent.HasConflict != nil && *parent.HasConflict) || (child.MarkedForDelete != nil && *child.MarkedForDelete) || (child.HasConflict != nil && *child.HasConflict) || !validResourceID(cid) || value(child.Path) != value(parent.Path)+"/resources/"+cid || (permission != model.SharedResource_WITH_PERMISSION_ASSOCIATION_ONLY && permission != model.SharedResource_WITH_PERMISSION_READ_AND_ASSOCIATION) || (len(child.PermittedConsumerTypes) != 0 && !containsAll(child.PermittedConsumerTypes, []string{"VpcConnectivityProfile"})) {
					return nil, fmt.Errorf("incompatible existing IP block share %s", value(parent.Path))
				}
				candidate := &existingIPBlockShare{parent: value(parent.Path), child: value(child.Path)}
				if selected == nil || candidate.child < selected.child {
					selected = candidate
				}
			}
		}
		next := value(page.Cursor)
		if next == "" {
			if selected == nil {
				return nil, nil
			}
			id := strings.TrimPrefix(selected.parent, "/infra/shares/")
			childID := strings.TrimPrefix(selected.child, selected.parent+"/resources/")
			parent, e := shares.Get(id)
			if e != nil {
				return nil, fmt.Errorf("recheck existing share %s: %w", selected.parent, e)
			}
			child, e := resources.Get(id, childID)
			if e != nil {
				return nil, fmt.Errorf("recheck shared resource %s: %w", selected.child, e)
			}
			if value(parent.Path) != selected.parent || value(parent.Id) != id || (parent.MarkedForDelete != nil && *parent.MarkedForDelete) || (parent.HasConflict != nil && *parent.HasConflict) || !containsAll(parent.SharedWith, []string{project}) || value(child.Id) != childID || value(child.Path) != selected.child || (child.MarkedForDelete != nil && *child.MarkedForDelete) || (child.HasConflict != nil && *child.HasConflict) || !sharedResourceAllowsBlock(child, block) {
				return nil, fmt.Errorf("existing IP block share %s changed during discovery", selected.parent)
			}
			return selected, nil
		}
		if seen[next] {
			return nil, fmt.Errorf("list IP block shares: repeated cursor")
		}
		seen[next] = true
		cursor = page.Cursor
	}
}

func sharedResourceAllowsBlock(resource model.SharedResource, block string) bool {
	permission := value(resource.WithPermission)
	if permission != model.SharedResource_WITH_PERMISSION_ASSOCIATION_ONLY && permission != model.SharedResource_WITH_PERMISSION_READ_AND_ASSOCIATION {
		return false
	}
	if len(resource.PermittedConsumerTypes) != 0 && !containsAll(resource.PermittedConsumerTypes, []string{"VpcConnectivityProfile"}) {
		return false
	}
	for _, item := range resource.ResourceObjects {
		if value(item.ResourcePath) == block {
			return true
		}
	}
	return false
}
