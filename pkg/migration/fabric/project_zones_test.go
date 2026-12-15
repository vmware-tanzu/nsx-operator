/*
Copyright © 2026 Broadcom, Inc. All Rights Reserved.

	SPDX-License-Identifier: Apache-2.0
*/
package fabric

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/utils/ptr"
)

type fakeProjectZones struct {
	p       *model.Project
	updates int
	lost    bool
}

func (f *fakeProjectZones) Get(org, id string, _ *bool) (model.Project, error) {
	if f.p == nil {
		f.p = &model.Project{Id: ptr.To(id), Path: ptr.To("/orgs/" + org + "/projects/" + id), Revision: ptr.To(int64(0)), VpcDeploymentScope: &model.VpcDeploymentScope{}}
	}
	p := *f.p
	if p.VpcDeploymentScope != nil {
		scope := *p.VpcDeploymentScope
		scope.ZoneExternalIds = append([]string(nil), scope.ZoneExternalIds...)
		p.VpcDeploymentScope = &scope
	}
	return p, nil
}
func (f *fakeProjectZones) Update(_, _ string, p model.Project) (model.Project, error) {
	if f.p.Revision == nil || p.Revision == nil || *f.p.Revision != *p.Revision {
		return model.Project{}, errors.New("stale revision")
	}
	f.updates++
	p.Revision = ptr.To(*p.Revision + 1)
	f.p = &p
	if f.lost {
		f.lost = false
		return model.Project{}, errors.New("response lost")
	}
	return p, nil
}

func TestEnsureProjectZonesPreservesAndRetries(t *testing.T) {
	f := &fakeProjectZones{p: &model.Project{Id: ptr.To("p"), Path: ptr.To("/orgs/o/projects/p"), Revision: ptr.To(int64(4)), DisplayName: ptr.To("existing"), VpcDeploymentScope: &model.VpcDeploymentScope{ZoneExternalIds: []string{"old"}}}, lost: true}
	ctx := context.Background()
	require.ErrorContains(t, ensureProjectZones(ctx, f, "/orgs/o/projects/p", []string{"new"}), "response lost")
	require.NoError(t, ensureProjectZones(ctx, f, "/orgs/o/projects/p", []string{"new"}))
	require.Equal(t, 1, f.updates)
	require.Equal(t, []string{"new", "old"}, f.p.VpcDeploymentScope.ZoneExternalIds)
	require.Equal(t, "existing", *f.p.DisplayName)
	require.Error(t, ensureProjectZones(ctx, f, "/orgs/o/projects/p", []string{" "}))
	f.p.VpcDeploymentScope.SpanReferences = []model.SpanReference{{}}
	require.ErrorContains(t, ensureProjectZones(ctx, f, "/orgs/o/projects/p", []string{"other"}), "cluster-based")
	require.Equal(t, 1, f.updates)
}

func TestEnsureProjectZonesDoesNotNarrowUnknownScope(t *testing.T) {
	f := &fakeProjectZones{p: &model.Project{Id: ptr.To("p"), Path: ptr.To("/orgs/o/projects/p"), Revision: ptr.To(int64(1))}}
	require.ErrorContains(t, ensureProjectZones(context.Background(), f, "/orgs/o/projects/p", []string{"zone"}), "no explicit VPC deployment scope")
	require.Zero(t, f.updates)
}

func TestDefaultProjectZoneNeedsNoMutation(t *testing.T) {
	require.NoError(t, ensureProjectZones(context.Background(), nil, "/orgs/default/projects/default", []string{"zone"}))
	require.Error(t, ensureProjectZones(context.Background(), nil, "/orgs/other/projects/default", []string{"zone"}))
	require.Error(t, ensureProjectZones(context.Background(), nil, "/orgs/default/projects/default", []string{" "}))
}

type racingProjectZones struct {
	fakeProjectZones
	raced bool
}

func (f *racingProjectZones) Update(org, id string, p model.Project) (model.Project, error) {
	if !f.raced {
		f.raced = true
		f.p.VpcDeploymentScope.ZoneExternalIds = append(f.p.VpcDeploymentScope.ZoneExternalIds, "concurrent")
		f.p.Revision = ptr.To(*f.p.Revision + 1)
	}
	return f.fakeProjectZones.Update(org, id, p)
}

func TestEnsureProjectZonesPreservesConcurrentUpdate(t *testing.T) {
	f := &racingProjectZones{fakeProjectZones: fakeProjectZones{p: &model.Project{Id: ptr.To("p"), Path: ptr.To("/orgs/o/projects/p"), Revision: ptr.To(int64(1)), VpcDeploymentScope: &model.VpcDeploymentScope{ZoneExternalIds: []string{"old"}}}}}
	require.ErrorContains(t, ensureProjectZones(context.Background(), f, "/orgs/o/projects/p", []string{"new"}), "stale revision")
	require.NoError(t, ensureProjectZones(context.Background(), f, "/orgs/o/projects/p", []string{"new"}))
	require.Equal(t, []string{"concurrent", "new", "old"}, f.p.VpcDeploymentScope.ZoneExternalIds)
}

func TestProjectZoneCoordinationSerializesSameProject(t *testing.T) {
	f := &fakeProjectZones{p: &model.Project{Id: ptr.To("p"), Path: ptr.To("/orgs/o/projects/p"), Revision: ptr.To(int64(1)), VpcDeploymentScope: &model.VpcDeploymentScope{ZoneExternalIds: []string{"old"}}}}
	s := &FabricService{}
	var group sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 12; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			unlock := s.lockResource("/orgs/o/projects/p")
			defer unlock()
			errs <- ensureProjectZones(context.Background(), f, "/orgs/o/projects/p", []string{"new"})
		}()
	}
	group.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, 1, f.updates)
}
