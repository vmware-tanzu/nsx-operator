package node

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/sites/enforcement_points"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"

	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

type inventoryBackend struct {
	enforcement_points.HostTransportNodesClient
	mu         sync.Mutex
	pages      map[string]model.HostTransportNodeListResult
	errs       map[string]error
	calls      []string
	beforeList func(string)
}

func (b *inventoryBackend) List(site, point string, cursor, _ *string, _ *bool, _, _, _ *string, _ *int64, _ *bool, _, _ *string) (model.HostTransportNodeListResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if site != "default" || point != "default" {
		return model.HostTransportNodeListResult{}, fmt.Errorf("unexpected inventory scope %s/%s", site, point)
	}
	key := ""
	if cursor != nil {
		key = *cursor
	}
	if b.beforeList != nil {
		b.beforeList(key)
	}
	b.calls = append(b.calls, key)
	return b.pages[key], b.errs[key]
}

func inventoryHost(name, id string) model.HostTransportNode {
	return model.HostTransportNode{UniqueId: servicecommon.String(id), NodeDeploymentInfo: &model.FabricHostNode{Fqdn: servicecommon.String(name)}}
}

func discoveryFixture() (*NodeService, *inventoryBackend) {
	s := createMockNodeService()
	b := &inventoryBackend{pages: map[string]model.HostTransportNodeListResult{}, errs: map[string]error{}}
	s.NSXClient.HostTransPortNodesClient = b
	return s, b
}

func TestDiscoverySharesInventoryAcrossColdHosts(t *testing.T) {
	s, b := discoveryFixture()
	b.pages[""] = model.HostTransportNodeListResult{Cursor: servicecommon.String("next"), Results: []model.HostTransportNode{inventoryHost("a", "id-a")}}
	b.pages["next"] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("b", "id-b"), inventoryHost("c", "id-c")}}
	for _, name := range []string{"a", "b", "c"} {
		require.Empty(t, s.GetNodeByName(name), "unreferenced hosts must stay out of NodeStore")
		node, err := s.ResolveNodeByName(name)
		require.NoError(t, err)
		require.NotNil(t, node)
		require.Equal(t, "id-"+name, *node.UniqueId)
	}
	require.Equal(t, []string{"", "next"}, b.calls)
}

func TestDiscoveryRechecksExpiredOrInvalidatedHost(t *testing.T) {
	for _, reason := range []string{"expired", "invalidated"} {
		t.Run(reason, func(t *testing.T) {
			s, b := discoveryFixture()
			b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{
				inventoryHost("first", "first-id"), inventoryHost("next", "old-id"),
			}}
			_, err := s.ResolveNodeByName("first")
			require.NoError(t, err)
			if reason == "expired" {
				s.reuseUntil = time.Now().Add(-time.Second)
			} else {
				require.NoError(t, s.InvalidateHost("NEXT"))
			}
			b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("next", "new-id")}}
			host, err := s.ResolveNodeByName("next")
			require.NoError(t, err)
			require.NotNil(t, host)
			require.Equal(t, "new-id", *host.UniqueId)
			require.Len(t, b.calls, 2)
		})
	}
}

func TestDiscoveryCacheHitDuringInventoryRead(t *testing.T) {
	s, b := discoveryFixture()
	b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("cached", "old-id")}}
	_, err := s.ResolveNodeByName("cached")
	require.NoError(t, err)
	started, resume := make(chan struct{}), make(chan struct{})
	b.beforeList = func(string) {
		close(started)
		<-resume
	}
	b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("cached", "old-id"), inventoryHost("new", "new-id")}}
	done := make(chan error, 1)
	go func() {
		_, err := s.ResolveNodeByName("new")
		done <- err
	}()
	defer func() {
		close(resume)
		require.NoError(t, <-done)
	}()
	<-started
	hit := make(chan *model.HostTransportNode, 1)
	go func() {
		node, _ := s.ResolveNodeByName("cached")
		hit <- node
	}()
	select {
	case node := <-hit:
		require.NotNil(t, node)
		require.Equal(t, "old-id", *node.UniqueId)
	case <-time.After(2 * time.Second):
		t.Fatal("a cache hit waited for the NSX inventory request")
	}
}

func TestNodeDeletionDuringInventoryRead(t *testing.T) {
	for _, tc := range []struct{ name, first, lookup string }{
		{"workload-cache", "esx-a", "esx-b"},
		{"reusable-inventory", "unrelated", "esx-b"},
		{"requested-host", "unrelated", "esx-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b := discoveryFixture()
			old := inventoryHost("esx-a", "old-a")
			hosts := []model.HostTransportNode{inventoryHost("unrelated", "u")}
			if tc.lookup != "esx-a" {
				hosts = append(hosts, old)
			}
			b.pages[""] = model.HostTransportNodeListResult{Results: hosts}
			_, err := s.ResolveNodeByName(tc.first)
			require.NoError(t, err)

			// The first page still contains the old host. Pause on the second
			// page while esx-a is replaced and its Node is invalidated.
			b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{old}, Cursor: servicecommon.String("next")}
			b.pages["next"] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("esx-b", "id-b")}}
			paused, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			b.beforeList = func(cursor string) {
				if cursor == "next" {
					close(paused)
					<-resume
					b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("esx-a", "replacement-a")}}
				}
			}
			readDone := make(chan error, 1)
			go func() {
				node, err := s.ResolveNodeByName(tc.lookup)
				if err == nil && (node == nil || *node.UniqueId != "id-b") {
					err = fmt.Errorf("unexpected result for %s: %v", tc.lookup, node)
				}
				readDone <- err
			}()
			select {
			case <-paused:
			case <-time.After(2 * time.Second):
				t.Fatal("lookup did not request the second inventory page")
			}
			deleted := make(chan error, 1)
			go func() { deleted <- s.InvalidateHost("ESX-A") }()
			select {
			case err := <-deleted:
				require.NoError(t, err)
			case <-time.After(2 * time.Second):
				t.Fatal("Node invalidation waited for the NSX request")
			}
			require.Empty(t, s.GetNodeByName("esx-a"))
			// Check both the workload cache and the reusable inventory before
			// allowing the stale page to reach the cache publication step.
			got, err := s.resolveCached("esx-a")
			require.NoError(t, err)
			require.Nil(t, got)
			release()
			if tc.lookup == "esx-a" {
				require.ErrorIs(t, <-readDone, errHostInvalidated)
			} else {
				require.NoError(t, <-readDone)
			}
			got, err = s.ResolveNodeByName("esx-a")
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, "replacement-a", *got.UniqueId)
			require.Equal(t, []string{"", "", "next", ""}, b.calls)
		})
	}
}

func TestDiscoveryColdHostPaginationAndLifecycle(t *testing.T) {
	s, b := discoveryFixture()
	b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("unreferenced", "unused")}, Cursor: servicecommon.String("opaque:next")}
	b.pages["opaque:next"] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("ESX.EXAMPLE", "first-id")}}
	n, err := s.ResolveNodeByName("esx.example")
	require.NoError(t, err)
	require.Equal(t, "first-id", *n.UniqueId)
	require.Equal(t, []string{"", "opaque:next"}, b.calls)
	require.Empty(t, s.GetNodeByName("unreferenced"), "discovery must not admit unrelated inventory")
	_, err = s.ResolveNodeByName("ESX.EXAMPLE")
	require.NoError(t, err)
	require.Len(t, b.calls, 2, "case-insensitive cache hit should not query NSX")

	// A physical Node deletion invalidates only its cached representation.
	require.NoError(t, s.InvalidateHost("esx.example"))
	require.Empty(t, s.GetNodeByName("esx.example"))
	require.Nil(t, n.MarkedForDelete, "do not mutate an object held by a port reconciler")
	n, err = s.ResolveNodeByName("esx.example")
	require.NoError(t, err)
	require.Equal(t, "first-id", *n.UniqueId)
	require.Len(t, b.calls, 4)

	// Refresh replaces a changed UUID rather than leaving two hostname entries.
	b.pages["opaque:next"] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("esx.example", "replacement-id")}}
	require.NoError(t, s.syncAllNodes())
	require.Len(t, s.GetNodeByName("esx.example"), 1)
	require.Equal(t, "replacement-id", *s.GetNodeByName("esx.example")[0].UniqueId)

	// A successful complete inventory can authoritatively remove the host.
	b.pages["opaque:next"] = model.HostTransportNodeListResult{}
	require.NoError(t, s.syncAllNodes())
	require.Empty(t, s.GetNodeByName("esx.example"))

	// No negative caching: a later retry and a fresh service both rediscover it.
	n, err = s.ResolveNodeByName("esx.example")
	require.NoError(t, err)
	require.Nil(t, n)
	b.pages["opaque:next"] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("esx.example", "recovered-id")}}
	n, err = s.ResolveNodeByName("esx.example")
	require.NoError(t, err)
	require.Equal(t, "recovered-id", *n.UniqueId)
	restarted := createMockNodeService()
	restarted.NSXClient.HostTransPortNodesClient = b
	n, err = restarted.ResolveNodeByName("esx.example")
	require.NoError(t, err)
	require.Equal(t, "recovered-id", *n.UniqueId)
}

func TestDiscoveryIncompleteInventoryPreservesCache(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(*inventoryBackend)
	}{
		{"first-page-error", func(b *inventoryBackend) { b.errs[""] = fmt.Errorf("unavailable") }},
		{"later-page-error", func(b *inventoryBackend) { b.errs["next"] = fmt.Errorf("later page unavailable") }},
		{"repeated-cursor", func(b *inventoryBackend) {
			b.pages["next"] = model.HostTransportNodeListResult{Cursor: servicecommon.String("next")}
		}},
		{"cursor-cycle", func(b *inventoryBackend) {
			b.pages["next"] = model.HostTransportNodeListResult{Cursor: servicecommon.String("third")}
			b.pages["third"] = model.HostTransportNodeListResult{Cursor: servicecommon.String("next")}
		}},
		{"invalid-cursor", func(b *inventoryBackend) {
			b.pages["next"] = model.HostTransportNodeListResult{Cursor: servicecommon.String(" ")}
		}},
		{"truncated-result", func(b *inventoryBackend) {
			n := int64(3)
			page := b.pages[""]
			page.ResultCount = &n
			b.pages[""] = page
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b := discoveryFixture()
			b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("retained", "retained-id")}}
			n, err := s.ResolveNodeByName("retained")
			require.NoError(t, err)
			require.NotNil(t, n)
			// Even a target on the first page cannot be accepted before later pages.
			b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("cold-target", "target-id")}, Cursor: servicecommon.String("next")}
			b.pages["next"] = model.HostTransportNodeListResult{}
			tc.fail(b)
			require.Error(t, s.syncAllNodes())
			require.Equal(t, "retained-id", *s.GetNodeByName("retained")[0].UniqueId)
			n, err = s.ResolveNodeByName("cold-target")
			require.Error(t, err)
			require.Nil(t, n)
			require.Empty(t, s.GetNodeByName("cold-target"))
			require.LessOrEqual(t, len(b.calls), 7, "invalid pagination must terminate")
			b.errs = map[string]error{}
			b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("cold-target", "target-id"), inventoryHost("retained", "retained-id")}}
			n, err = s.ResolveNodeByName("cold-target")
			require.NoError(t, err)
			require.Equal(t, "target-id", *n.UniqueId)
		})
	}
}

func TestDiscoveryRejectsInvalidIdentityAndRecovers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		nodes []model.HostTransportNode
	}{
		{"nil-id", []model.HostTransportNode{{NodeDeploymentInfo: &model.FabricHostNode{Fqdn: servicecommon.String("host")}}}},
		{"empty-id", []model.HostTransportNode{inventoryHost("host", "")}},
		{"blank-id", []model.HostTransportNode{inventoryHost("host", " ")}},
		{"missing-hostname", []model.HostTransportNode{{UniqueId: servicecommon.String("id")}}},
		{"empty-hostname", []model.HostTransportNode{inventoryHost("", "id")}},
		{"duplicate-hostname", []model.HostTransportNode{inventoryHost("host", "id1"), inventoryHost("HOST", "id2")}},
		{"duplicate-id", []model.HostTransportNode{inventoryHost("host", "id"), inventoryHost("other-host", "id")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, b := discoveryFixture()
			b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("host", "old-id")}}
			_, err := s.ResolveNodeByName("host")
			require.NoError(t, err)
			b.pages[""] = model.HostTransportNodeListResult{Results: tc.nodes[:1], Cursor: servicecommon.String("next")}
			b.pages["next"] = model.HostTransportNodeListResult{Results: tc.nodes[1:]}
			require.Error(t, s.syncAllNodes())
			require.Len(t, s.NodeStore.List(), 1, "keep the previous snapshot for a failed refresh")
			n, err := s.ResolveNodeByName("host")
			require.Error(t, err, "observed invalid inventory must not be hidden by a stale cache hit")
			require.Nil(t, n)
			b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("host", "new-id")}}
			n, err = s.ResolveNodeByName("host")
			require.NoError(t, err)
			require.Equal(t, "new-id", *n.UniqueId)
			require.Len(t, s.NodeStore.List(), 1)
		})
	}
}

func TestDiscoveryIsolatesUnrelatedInvalidHosts(t *testing.T) {
	s, b := discoveryFixture()
	b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("bad", "old-id")}}
	_, err := s.ResolveNodeByName("bad")
	require.NoError(t, err)
	b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{
		inventoryHost("bad", ""), inventoryHost("ready", "new-id"),
	}}
	require.Error(t, s.syncAllNodes())
	require.Empty(t, s.GetNodeByName("bad"))
	host, err := s.ResolveNodeByName("ready")
	require.NoError(t, err)
	require.Equal(t, "new-id", *host.UniqueId)
	_, err = s.ResolveNodeByName("bad")
	require.ErrorContains(t, err, "no unique ID")
	b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{
		inventoryHost("bad", "restored-id"), inventoryHost("ready", "new-id"),
	}}
	host, err = s.ResolveNodeByName("bad")
	require.NoError(t, err)
	require.Equal(t, "restored-id", *host.UniqueId)
}

func TestDiscoveryConcurrentRefreshLookupAndDeletion(t *testing.T) {
	s, b := discoveryFixture()
	b.pages[""] = model.HostTransportNodeListResult{Results: []model.HostTransportNode{inventoryHost("host", "id")}}
	var wg sync.WaitGroup
	errs := make(chan error, 60)
	for i := 0; i < 20; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			n, err := s.ResolveNodeByName("HOST")
			if errors.Is(err, errHostInvalidated) && n == nil {
				// A deletion overlapped discovery; a fresh lookup may retry.
				return
			}
			if err == nil && (n == nil || *n.UniqueId != "id" || n.MarkedForDelete != nil) {
				err = fmt.Errorf("invalid host snapshot: %v", n)
			}
			errs <- err
		}()
		go func() { defer wg.Done(); errs <- s.syncAllNodes() }()
		go func() { defer wg.Done(); errs <- s.InvalidateHost("host") }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	n, err := s.ResolveNodeByName("host")
	require.NoError(t, err)
	require.Equal(t, "id", *n.UniqueId)
	require.Len(t, s.NodeStore.List(), 1)
}

func TestDiscoveryRejectsEmptyHostAndInvalidStoreKeys(t *testing.T) {
	s, b := discoveryFixture()
	for _, name := range []string{"", " "} {
		_, err := s.ResolveNodeByName(name)
		require.Error(t, err)
	}
	require.Empty(t, b.calls)
	for _, n := range []*model.HostTransportNode{nil, {}, {UniqueId: servicecommon.String("")}} {
		_, err := keyFunc(n)
		require.Error(t, err)
	}
}
