package fabric

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	vapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/utils/ptr"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

type testShares struct {
	object  *model.Share
	objects map[string]*model.Share
	writes  int
	lost    bool
	lists   int
}

func (s *testShares) Get(id string) (model.Share, error) {
	if s.objects[id] == nil {
		return model.Share{}, vapierrors.NotFound{}
	}
	return *s.objects[id], nil
}
func (s *testShares) List(_ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.ShareListResult, error) {
	s.lists++
	var result model.ShareListResult
	for _, item := range s.objects {
		result.Results = append(result.Results, *item)
	}
	return result, nil
}
func (s *testShares) Patch(id string, x model.Share, _ *bool) error {
	s.writes++
	path := "/infra/shares/" + id
	x.Path = &path
	s.object = &x
	if s.objects == nil {
		s.objects = map[string]*model.Share{}
	}
	s.objects[id] = &x
	if s.lost {
		s.lost = false
		return errors.New("lost response")
	}
	return nil
}

type testSharedBlocks struct {
	object  *model.SharedResource
	objects map[string]*model.SharedResource
	writes  int
}

func (s *testSharedBlocks) Get(share, id string) (model.SharedResource, error) {
	if s.objects[share+"/"+id] == nil {
		return model.SharedResource{}, vapierrors.NotFound{}
	}
	return *s.objects[share+"/"+id], nil
}
func (s *testSharedBlocks) List(share string, _ *string) (model.SharedResourceListResult, error) {
	var result model.SharedResourceListResult
	for key, item := range s.objects {
		if strings.HasPrefix(key, share+"/") {
			result.Results = append(result.Results, *item)
		}
	}
	return result, nil
}
func (s *testSharedBlocks) Patch(share, id string, x model.SharedResource, _ *bool) error {
	s.writes++
	path := "/infra/shares/" + share + "/resources/" + id
	x.Path = &path
	s.object = &x
	if s.objects == nil {
		s.objects = map[string]*model.SharedResource{}
	}
	s.objects[share+"/"+id] = &x
	return nil
}

func TestIPBlockShareRetryAndConflict(t *testing.T) {
	shares, resources := &testShares{lost: true}, &testSharedBlocks{}
	ctx := context.Background()
	project, block := "/orgs/default/projects/test", "/infra/ip-blocks/block"
	require.Error(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block))
	require.NoError(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block))
	require.NoError(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block))
	require.Equal(t, 2, shares.lists, "a complete owned share bypasses discovery")
	require.Equal(t, 1, shares.writes)
	require.Equal(t, 1, resources.writes)
	require.True(t, hasTag(shares.object.Tags, common.TagScopeCluster, "cluster"))
	require.True(t, hasTag(resources.object.Tags, common.TagScopeCluster, "cluster"))
	require.False(t, hasTag(shares.object.Tags, common.TagScopeNCPCluster, "cluster"))
	require.False(t, hasTag(resources.object.Tags, common.TagScopeNCPCluster, "cluster"))
	wrong := "READ_ONLY"
	resources.object.WithPermission = &wrong
	require.Error(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block))
	require.Equal(t, 1, resources.writes)
	require.Error(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, "/infra/ip-blocks/../bad"))
}

func TestExistingIPBlockShareIsAdoptedWithoutMutation(t *testing.T) {
	project, block := "/orgs/default/projects/test", "/infra/ip-blocks/block"
	parentPath, childPath := "/infra/shares/admin-share", "/infra/shares/admin-share/resources/admin-resource"
	parent := &model.Share{Id: ptr.To("admin-share"), Path: &parentPath, SharedWith: []string{project}}
	child := &model.SharedResource{Id: ptr.To("admin-resource"), Path: &childPath, WithPermission: ptr.To(model.SharedResource_WITH_PERMISSION_ASSOCIATION_ONLY), ResourceObjects: []model.ResourceObject{{ResourcePath: &block}}}
	shares := &testShares{objects: map[string]*model.Share{"admin-share": parent}}
	resources := &testSharedBlocks{objects: map[string]*model.SharedResource{"admin-share/admin-resource": child}}
	store := &coordinatorCheckpointStoreStub{}
	key := CheckpointKey{TransitionUID: "uid", ActionGeneration: 1, Identity: "identity"}
	_, err := store.Save(context.Background(), PreparationCheckpoint{Key: key}, "")
	require.NoError(t, err)
	ctx := WithPreparationCheckpoint(context.Background(), store, key)
	require.NoError(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block))
	require.Zero(t, shares.writes)
	require.Zero(t, resources.writes)
	cp, _, found, err := store.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []ResourceCheckpoint{{Kind: Kind("ip-block-share"), Path: parentPath, Origin: ResourceOriginAdopted}, {Kind: Kind("shared-ip-block"), Path: childPath, Origin: ResourceOriginAdopted}}, cp.Resources)
	child.WithPermission = ptr.To(model.SharedResource_WITH_PERMISSION_READ_ONLY)
	require.ErrorContains(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block), "incompatible")
	require.Zero(t, shares.writes)
	child.WithPermission = ptr.To(model.SharedResource_WITH_PERMISSION_READ_AND_ASSOCIATION)
	require.NoError(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block))
	child.WithPermission = nil
	require.ErrorContains(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block), "incompatible")
	child.WithPermission = ptr.To(model.SharedResource_WITH_PERMISSION_ASSOCIATION_ONLY)
	child.MarkedForDelete = ptr.To(true)
	require.ErrorContains(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block), "incompatible")
}

type racingSharedBlocks struct {
	testSharedBlocks
	shares         *testShares
	project, block string
	failed         bool
}

func (s *racingSharedBlocks) Patch(share, id string, x model.SharedResource, force *bool) error {
	if !s.failed {
		s.failed = true
		s.writes++
		parentPath := "/infra/shares/admin-share"
		childPath := parentPath + "/resources/admin-resource"
		s.shares.objects["admin-share"] = &model.Share{Id: ptr.To("admin-share"), Path: &parentPath, SharedWith: []string{s.project}}
		if s.objects == nil {
			s.objects = map[string]*model.SharedResource{}
		}
		s.objects["admin-share/admin-resource"] = &model.SharedResource{Id: ptr.To("admin-resource"), Path: &childPath, WithPermission: ptr.To(model.SharedResource_WITH_PERMISSION_ASSOCIATION_ONLY), ResourceObjects: []model.ResourceObject{{ResourcePath: &s.block}}}
		return errors.New("NSX 640708: already shared")
	}
	return s.testSharedBlocks.Patch(share, id, x, force)
}

func TestShareRaceRetriesAndAdoptsExternalWithoutDeletingEmptyParent(t *testing.T) {
	project, block := "/orgs/default/projects/test", "/infra/ip-blocks/block"
	shares := &testShares{}
	resources := &racingSharedBlocks{shares: shares, project: project, block: block}
	store := &coordinatorCheckpointStoreStub{}
	key := CheckpointKey{TransitionUID: "uid", ActionGeneration: 1, Identity: "race"}
	_, err := store.Save(context.Background(), PreparationCheckpoint{Key: key}, "")
	require.NoError(t, err)
	ctx := WithPreparationCheckpoint(context.Background(), store, key)
	require.ErrorContains(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block), "640708")
	require.Equal(t, 1, shares.writes)
	require.Equal(t, 1, resources.writes)
	require.NoError(t, ensureIPBlockShare(ctx, shares, resources, "cluster", project, block))
	require.Equal(t, 1, shares.writes)
	require.Equal(t, 1, resources.writes, "retry must not attempt the rejected child again")
	cp, _, found, err := store.Load(ctx, key)
	require.NoError(t, err)
	require.True(t, found)
	parent := "/infra/shares/" + name("", "ipblock-share", "cluster\x00"+project+"\x00"+block)
	require.Contains(t, cp.Resources, ResourceCheckpoint{Kind: Kind("ip-block-share"), Path: parent, Origin: ResourceOriginCreated})
	require.Contains(t, cp.Resources, ResourceCheckpoint{Kind: Kind("shared-ip-block"), Path: parent + "/resources/" + strings.TrimPrefix(parent, "/infra/shares/"), Origin: ResourceOriginUnknown})
	require.Contains(t, cp.Resources, ResourceCheckpoint{Kind: Kind("ip-block-share"), Path: "/infra/shares/admin-share", Origin: ResourceOriginAdopted})
	require.Contains(t, cp.Resources, ResourceCheckpoint{Kind: Kind("shared-ip-block"), Path: "/infra/shares/admin-share/resources/admin-resource", Origin: ResourceOriginAdopted})
}

type partialSharedBlocks struct{ testSharedBlocks }

func (s *partialSharedBlocks) List(_ string, _ *string) (model.SharedResourceListResult, error) {
	return model.SharedResourceListResult{Cursor: ptr.To("next")}, nil
}

type repeatingShares struct{ testShares }

func (s *repeatingShares) List(_ *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.ShareListResult, error) {
	return model.ShareListResult{Cursor: ptr.To("next")}, nil
}

type pagedShares struct{ testShares }

func (s *pagedShares) List(cursor *string, _ *bool, _ *bool, _ *string, _ *int64, _ *bool, _ *string) (model.ShareListResult, error) {
	if cursor == nil {
		return model.ShareListResult{Cursor: ptr.To("second")}, nil
	}
	return s.testShares.List(cursor, nil, nil, nil, nil, nil, nil)
}

func TestShareDiscoveryFindsLaterPage(t *testing.T) {
	project, block := "/orgs/default/projects/test", "/infra/ip-blocks/block"
	parent := &model.Share{Id: ptr.To("admin"), Path: ptr.To("/infra/shares/admin"), SharedWith: []string{project}}
	child := &model.SharedResource{Id: ptr.To("resource"), Path: ptr.To("/infra/shares/admin/resources/resource"), WithPermission: ptr.To(model.SharedResource_WITH_PERMISSION_ASSOCIATION_ONLY), ResourceObjects: []model.ResourceObject{{ResourcePath: &block}}}
	shares := &pagedShares{testShares: testShares{objects: map[string]*model.Share{"admin": parent}}}
	resources := &testSharedBlocks{objects: map[string]*model.SharedResource{"admin/resource": child}}
	require.NoError(t, ensureIPBlockShare(context.Background(), shares, resources, "cluster", project, block))
	require.Zero(t, shares.writes)
	require.Zero(t, resources.writes)
}

func TestShareDiscoveryRejectsIncompletePagination(t *testing.T) {
	project := "/orgs/default/projects/test"
	parent := &model.Share{Id: ptr.To("admin"), Path: ptr.To("/infra/shares/admin"), SharedWith: []string{project}}
	shares := &testShares{objects: map[string]*model.Share{"admin": parent}}
	require.ErrorContains(t, ensureIPBlockShare(context.Background(), shares, &partialSharedBlocks{}, "cluster", project, "/infra/ip-blocks/block"), "incomplete")
	require.Zero(t, shares.writes)
	loop := &repeatingShares{}
	require.ErrorContains(t, ensureIPBlockShare(context.Background(), loop, &testSharedBlocks{}, "cluster", project, "/infra/ip-blocks/block"), "repeated cursor")
	require.Zero(t, loop.writes)
}

func TestDefaultProjectNeedsNoIPBlockShare(t *testing.T) {
	require.NoError(t, ensureIPBlockShare(context.Background(), nil, nil, "cluster", "/orgs/default/projects/default", "/infra/ip-blocks/block"))
	require.Error(t, ensureIPBlockShare(context.Background(), nil, nil, "cluster", "/orgs/other/projects/default", "/infra/ip-blocks/block"))
	require.Error(t, ensureIPBlockShare(context.Background(), nil, nil, "cluster", "/orgs/default/projects/default", "/infra/ip-blocks/../bad"))
}
