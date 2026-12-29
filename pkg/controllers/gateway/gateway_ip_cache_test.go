package gateway

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	extdnssrc "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/source"
)

func TestGatewayIPCache(t *testing.T) {
	var c *gatewayIPCache
	tests := []struct {
		name string
		run  func(*testing.T)
	}{
		{
			name: "delete",
			run: func(t *testing.T) {
				assert.False(t, c.delete(types.NamespacedName{Name: "test"}))
			},
		},
		{
			name: "get",
			run: func(t *testing.T) {
				_, ok := c.get(types.NamespacedName{Name: "test"})
				assert.False(t, ok)
			},
		},
		{
			name: "listGatewayNamespacedNames",
			run: func(t *testing.T) {
				assert.Nil(t, c.listGatewayNamespacedNames())
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, tc.run)
	}
}

func TestSortAdmissionRowsForCompare(t *testing.T) {
	rows := []extdnssrc.AdmissionHostCacheRow{
		{
			FromListenerSet: true,
			ListenerSet:     types.NamespacedName{Namespace: "ns", Name: "ls2"},
			Section:         gatewayv1.SectionName("sec1"),
			Filter:          "b.com",
		},
		{
			FromListenerSet: false,
			Section:         gatewayv1.SectionName("sec2"),
			Filter:          "a.com",
		},
		{
			FromListenerSet: true,
			ListenerSet:     types.NamespacedName{Namespace: "ns", Name: "ls1"},
			Section:         gatewayv1.SectionName("sec1"),
			Filter:          "c.com",
		},
		{
			FromListenerSet: true,
			ListenerSet:     types.NamespacedName{Namespace: "ns", Name: "ls2"},
			Section:         gatewayv1.SectionName("sec0"),
			Filter:          "d.com",
		},
		{
			FromListenerSet: true,
			ListenerSet:     types.NamespacedName{Namespace: "ns", Name: "ls2"},
			Section:         gatewayv1.SectionName("sec1"),
			Filter:          "a.com",
		},
	}

	sorted := sortAdmissionRowsForCompare(rows)

	assert.Len(t, sorted, 5)
	assert.False(t, sorted[0].FromListenerSet)
	assert.Equal(t, "a.com", sorted[0].Filter)

	assert.True(t, sorted[1].FromListenerSet)
	assert.Equal(t, "ns/ls1", sorted[1].ListenerSet.String())

	assert.True(t, sorted[2].FromListenerSet)
	assert.Equal(t, "ns/ls2", sorted[2].ListenerSet.String())
	assert.Equal(t, "sec0", string(sorted[2].Section))

	assert.True(t, sorted[3].FromListenerSet)
	assert.Equal(t, "ns/ls2", sorted[3].ListenerSet.String())
	assert.Equal(t, "sec1", string(sorted[3].Section))
	assert.Equal(t, "a.com", sorted[3].Filter)

	assert.True(t, sorted[4].FromListenerSet)
	assert.Equal(t, "ns/ls2", sorted[4].ListenerSet.String())
	assert.Equal(t, "sec1", string(sorted[4].Section))
	assert.Equal(t, "b.com", sorted[4].Filter)
}

func TestGatewayDNSCacheEntryDetectsListenerPortAndProtocolChanges(t *testing.T) {
	base := &gatewayDNSCacheEntry{AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Section: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Filter: "example.com"}}}
	port := &gatewayDNSCacheEntry{AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Section: "web", Port: 8080, Protocol: gatewayv1.HTTPProtocolType, Filter: "example.com"}}}
	protocol := &gatewayDNSCacheEntry{AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Section: "web", Port: 80, Protocol: gatewayv1.TLSProtocolType, Filter: "example.com"}}}
	assert.False(t, gatewayDNSCacheEntryEqual(base, port))
	assert.False(t, gatewayDNSCacheEntryEqual(base, protocol))
	allow := gatewayv1.NamespacesFromAll
	changedAllowedRoutes := &gatewayDNSCacheEntry{AdmissionRows: []extdnssrc.AdmissionHostCacheRow{{Section: "web", Port: 80, Protocol: gatewayv1.HTTPProtocolType, Filter: "example.com", AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{From: &allow}}}}}
	assert.False(t, gatewayDNSCacheEntryEqual(base, changedAllowedRoutes))
}

func TestGatewayDNSCacheEntryEqualNilAndEmptyAdmissionRows(t *testing.T) {
	withoutRows := &gatewayDNSCacheEntry{}
	emptyRows := &gatewayDNSCacheEntry{AdmissionRows: []extdnssrc.AdmissionHostCacheRow{}}
	assert.True(t, gatewayDNSCacheEntryEqual(withoutRows, emptyRows))
	assert.True(t, gatewayDNSCacheEntryEqual(emptyRows, withoutRows))
}
func TestGatewayListenerStatusesEqualOrder(t *testing.T) {
	first := []gatewayv1.ListenerStatus{
		{Name: "http", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionTrue, ObservedGeneration: 1}, {Type: "Programmed", Status: metav1.ConditionTrue, ObservedGeneration: 1}}},
		{Name: "https", Conditions: []metav1.Condition{{Type: "Accepted", Status: metav1.ConditionFalse, ObservedGeneration: 1}}},
	}
	second := []gatewayv1.ListenerStatus{*first[1].DeepCopy(), *first[0].DeepCopy()}
	second[1].Conditions[0], second[1].Conditions[1] = second[1].Conditions[1], second[1].Conditions[0]
	assert.True(t, gatewayListenerStatusesEqual(first, 1, second, 1))
	assert.False(t, gatewayListenerStatusesEqual(first, 1, first, 2))
	second[1].Conditions[1].Status = metav1.ConditionFalse
	assert.False(t, gatewayListenerStatusesEqual(first, 1, second, 1))
}

func TestGatewayIPCachePutIfAbsentKeepsReconciledEntry(t *testing.T) {
	cache := NewGatewayIPCache()
	key := types.NamespacedName{Namespace: "ns", Name: "gw"}
	current := &gatewayDNSCacheEntry{GatewayResource: key, GatewayGeneration: 2}
	old := &gatewayDNSCacheEntry{GatewayResource: key, GatewayGeneration: 1}
	assert.True(t, cache.put(key, current))
	assert.False(t, cache.putIfAbsent(key, old))
	got, ok := cache.get(key)
	require.True(t, ok)
	assert.Equal(t, int64(2), got.GatewayGeneration)
}
