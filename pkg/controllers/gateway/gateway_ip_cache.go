/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package gateway

import (
	"cmp"
	"hash/fnv"
	"reflect"
	"slices"
	"sync"

	extdns "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/endpoint"
	extdnssrc "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/source"

	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// gateway_ip_cache: per-Gateway listener targets for Route DNS and annotation-based Gateway DNS.

func sortAdmissionRowsForCompare(rows []extdnssrc.AdmissionHostCacheRow) []extdnssrc.AdmissionHostCacheRow {
	out := slices.Clone(rows)
	slices.SortFunc(out, func(a, b extdnssrc.AdmissionHostCacheRow) int {
		if a.FromListenerSet != b.FromListenerSet {
			if a.FromListenerSet {
				return 1
			}
			return -1
		}
		if c := cmp.Compare(a.ListenerSet.String(), b.ListenerSet.String()); c != 0 {
			return c
		}
		if c := cmp.Compare(string(a.Section), string(b.Section)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Filter, b.Filter); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Port, b.Port); c != 0 {
			return c
		}
		return cmp.Compare(a.Protocol, b.Protocol)
	})
	return out
}

// gatewayDNSCacheEntryEqual compares entries for Route DNS (AdmissionRows order-insensitive).
func gatewayDNSCacheEntryEqual(a, b *gatewayDNSCacheEntry) bool {
	if a.GatewayResource != b.GatewayResource || a.Pending != b.Pending || a.GatewayGeneration != b.GatewayGeneration {
		return false
	}
	ai := slices.Clone(a.IPs)
	bi := slices.Clone(b.IPs)
	slices.Sort(ai)
	slices.Sort(bi)
	if !slices.Equal(ai, bi) || !reflect.DeepEqual(a.ListenerSets, b.ListenerSets) {
		return false
	}
	return slices.EqualFunc(sortAdmissionRowsForCompare(a.AdmissionRows), sortAdmissionRowsForCompare(b.AdmissionRows), func(x, y extdnssrc.AdmissionHostCacheRow) bool {
		return reflect.DeepEqual(x, y)
	})
}

// gatewayDNSCacheEntry holds resolved data for Route DNS reconcilers (IPs + structured listener admission).
type gatewayDNSCacheEntry struct {
	GatewayGeneration int64
	GatewayListeners  []gatewayv1.ListenerStatus
	ListenerSets      map[types.NamespacedName][]extdnssrc.AdmissionHostCacheRow
	Pending           bool
	IPs               extdns.Targets
	AdmissionRows     []extdnssrc.AdmissionHostCacheRow
	GatewayResource   types.NamespacedName
}

// gatewayListenerStatusesEqual compares the listener conditions used for DNS admission.
func gatewayListenerStatusesEqual(a []gatewayv1.ListenerStatus, aGeneration int64, b []gatewayv1.ListenerStatus, bGeneration int64) bool {
	type listenerState struct {
		acceptance extdnssrc.AcceptanceState
		kinds      []gatewayv1.RouteGroupKind
	}
	states := func(list []gatewayv1.ListenerStatus, generation int64) map[gatewayv1.SectionName]listenerState {
		out := make(map[gatewayv1.SectionName]listenerState, len(list))
		for _, listener := range list {
			out[listener.Name] = listenerState{extdnssrc.ListenerAcceptance(listener.Conditions, generation), listener.SupportedKinds}
		}
		return out
	}
	return reflect.DeepEqual(states(a, aGeneration), states(b, bGeneration))
}

func gatewayDNSCacheEntryMatchesSnapshot(entry *gatewayDNSCacheEntry, gw *gatewayv1.Gateway) bool {
	if entry == nil || gw == nil || entry.GatewayGeneration != gw.Generation || entry.Pending != gatewayProgrammedPending(gw) ||
		!gatewayListenerStatusesEqual(entry.GatewayListeners, entry.GatewayGeneration, gw.Status.Listeners, gw.Generation) {
		return false
	}
	cachedIPs := slices.Clone(entry.IPs)
	currentIPs := ipsToTargets(collectIPsFromGateway(gw))
	slices.Sort(cachedIPs)
	slices.Sort(currentIPs)
	return slices.Equal(cachedIPs, currentIPs)
}

const gatewayIPCacheShards = 16

type gatewayIPCacheShard struct {
	mu sync.RWMutex
	m  map[string]*gatewayDNSCacheEntry // key: types.NamespacedName.String()
}

// gatewayIPCache: sharded Gateway → IPs + admission rows; updated by Gateway reconcile for Route DNS.
type gatewayIPCache struct {
	shards [gatewayIPCacheShards]gatewayIPCacheShard
}

// NewGatewayIPCache returns an initialized cache.
func NewGatewayIPCache() *gatewayIPCache {
	return &gatewayIPCache{}
}

func gatewayIPCacheShardIdx(key string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return h.Sum32() % gatewayIPCacheShards
}

func (c *gatewayIPCache) shardForKey(key string) *gatewayIPCacheShard {
	return &c.shards[gatewayIPCacheShardIdx(key)]
}

func (c *gatewayIPCache) put(nn types.NamespacedName, e *gatewayDNSCacheEntry) bool {
	return c.putEntry(nn, e, false)
}

func (c *gatewayIPCache) putIfAbsent(nn types.NamespacedName, e *gatewayDNSCacheEntry) bool {
	return c.putEntry(nn, e, true)
}

func (c *gatewayIPCache) putEntry(nn types.NamespacedName, e *gatewayDNSCacheEntry, onlyIfAbsent bool) bool {
	key := nn.String()
	s := c.shardForKey(key)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.m == nil {
		s.m = make(map[string]*gatewayDNSCacheEntry)
	}
	prev, had := s.m[key]
	if had && onlyIfAbsent {
		return false
	}
	var changed bool
	if !had {
		changed = true
	} else {
		changed = !gatewayDNSCacheEntryEqual(prev, e)
	}

	s.m[key] = e

	return changed
}

// delete removes nn; returns true if an entry existed.
func (c *gatewayIPCache) delete(nn types.NamespacedName) bool {
	if c == nil {
		return false
	}

	key := nn.String()
	s := c.shardForKey(key)

	s.mu.Lock()
	defer s.mu.Unlock()

	_, had := s.m[key]
	delete(s.m, key)
	return had
}

func (c *gatewayIPCache) get(nn types.NamespacedName) (*gatewayDNSCacheEntry, bool) {
	if c == nil {
		return nil, false
	}
	key := nn.String()
	s := c.shardForKey(key)
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.m[key]
	return e, ok
}

// listGatewayNamespacedNames returns cached Gateway NNs (unordered snapshot).
func (c *gatewayIPCache) listGatewayNamespacedNames() []types.NamespacedName {
	if c == nil {
		return nil
	}
	var out []types.NamespacedName
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.RLock()
		for _, e := range s.m {
			out = append(out, e.GatewayResource)
		}
		s.mu.RUnlock()
	}
	return out
}
