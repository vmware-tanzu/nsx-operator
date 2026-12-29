package node

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"

	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

var (
	log                = logger.Log
	ResourceTypeNode   = servicecommon.ResourceTypeNode
	MarkedForDelete    = true
	errHostInvalidated = errors.New("host invalidated during inventory read")
)

// Allow a burst of first-time lookups to reuse a complete NSX read. Once a
// workload references a host, NodeStore owns it until refresh or invalidation.
const inventoryReuseWindow = 30 * time.Second

type NodeService struct {
	servicecommon.Service
	NodeStore *NodeStore
	stopChan  chan struct{}
	// Serialize full inventory reads. Cache hits and deletions only need mu.
	refreshMu sync.Mutex
	// Protect publication and promotion from the last complete inventory.
	mu           sync.RWMutex
	unreferenced map[string]*model.HostTransportNode
	reuseUntil   time.Time
	// Hostnames deleted since the current inventory read began. Skip their
	// records when publishing that read to either cache.
	invalidatedDuringRead sets.Set[string]
	// Keep the last entry for hosts whose identity could not be established,
	// but require rediscovery before returning them to a caller.
	invalidHosts map[string]error
}

func InitializeNode(service servicecommon.Service) (*NodeService, error) {
	nodeService := &NodeService{
		Service: service,
		NodeStore: &NodeStore{
			ResourceStore: servicecommon.ResourceStore{
				Indexer: cache.NewIndexer(
					keyFunc,
					cache.Indexers{
						servicecommon.IndexKeyNodeName: nodeIndexByNodeName,
					},
				),
				BindingType: model.HostTransportNodeBindingType(),
			},
		},
		stopChan: make(chan struct{}),
	}

	nodeService.startPeriodicSync()

	return nodeService, nil
}

func (service *NodeService) startPeriodicSync() {
	checkInterval := time.Duration(service.NSXClient.NsxConfig.TnIdCheckInterval) * time.Second
	if checkInterval <= 0 {
		checkInterval = 5 * time.Minute
	}
	ticker := time.NewTicker(checkInterval)
	go func() {
		for {
			select {
			case <-ticker.C:
				if err := service.syncAllNodes(); err != nil {
					log.Error(err, "Failed to periodically sync nodes from NSX")
				}
			case <-service.stopChan:
				ticker.Stop()
				return
			}
		}
	}()
}

// listNodes reads the existing default site/enforcement-point inventory scope.
// Cursors are opaque. No cache changes are allowed until every page succeeds.
func (service *NodeService) listNodes() ([]model.HostTransportNode, error) {
	var nodes []model.HostTransportNode
	var cursor *string
	var expectedCount *int64
	seen := map[string]bool{}
	// Bound even a broken backend that issues a different cursor forever.
	const maxPages = 10000
	for page := 0; page < maxPages; page++ {
		result, err := service.NSXClient.HostTransPortNodesClient.List("default", "default", cursor, nil, nil, nil, nil, nil, nil, nil, nil, nil)
		if err = nsxutil.TransNSXApiError(err); err != nil {
			return nil, fmt.Errorf("failed to list HostTransportNodes on page %d: %w", page+1, err)
		}
		if page == 0 {
			expectedCount = result.ResultCount
		}
		nodes = append(nodes, result.Results...)
		if result.Cursor == nil || *result.Cursor == "" {
			if expectedCount != nil && *expectedCount != int64(len(nodes)) {
				return nil, fmt.Errorf("incomplete HostTransportNodes inventory: expected %d results, received %d", *expectedCount, len(nodes))
			}
			return nodes, nil
		}
		if strings.TrimSpace(*result.Cursor) == "" || seen[*result.Cursor] {
			return nil, fmt.Errorf("invalid or repeated HostTransportNodes cursor on page %d", page+1)
		}
		seen[*result.Cursor] = true
		cursor = result.Cursor
	}
	return nil, fmt.Errorf("HostTransportNodes inventory exceeded %d pages", maxPages)
}

func validateNode(node *model.HostTransportNode) error {
	if node == nil || node.UniqueId == nil || strings.TrimSpace(*node.UniqueId) == "" {
		return fmt.Errorf("transport node has no unique ID")
	}
	if node.NodeDeploymentInfo == nil || node.NodeDeploymentInfo.Fqdn == nil || strings.TrimSpace(*node.NodeDeploymentInfo.Fqdn) == "" {
		return fmt.Errorf("transport node %s has no hostname", *node.UniqueId)
	}
	return nil
}

// The caller holds refreshMu. Do not hold mu while fetching pages from NSX.
func (service *NodeService) refreshLocked(requestedName string) (*model.HostTransportNode, error) {
	service.mu.Lock()
	invalidated := sets.New[string]()
	service.invalidatedDuringRead = invalidated
	service.mu.Unlock()

	nodes, err := service.listNodes()
	byName := make(map[string][]*model.HostTransportNode)
	idCount := make(map[string]int)
	var unnamed bool
	for i := range nodes {
		node := &nodes[i]
		if node.MarkedForDelete != nil && *node.MarkedForDelete {
			continue
		}
		if node.UniqueId != nil {
			idCount[*node.UniqueId]++
		}
		if node.NodeDeploymentInfo == nil || node.NodeDeploymentInfo.Fqdn == nil || strings.TrimSpace(*node.NodeDeploymentInfo.Fqdn) == "" {
			unnamed = true
			continue
		}
		name := strings.ToLower(*node.NodeDeploymentInfo.Fqdn)
		byName[name] = append(byName[name], node)
	}

	service.mu.Lock()
	defer service.mu.Unlock()
	service.invalidatedDuringRead = nil
	if err != nil {
		return nil, err
	}
	tracked := service.NodeStore.ListIndexFuncValues(servicecommon.IndexKeyNodeName)
	if requestedName != "" {
		tracked.Insert(requestedName)
	}
	names := tracked.Clone()
	for name := range byName {
		names.Insert(name)
	}
	items := make([]interface{}, 0, len(tracked))
	unreferenced := make(map[string]*model.HostTransportNode)
	invalid := make(map[string]error)
	var requested *model.HostTransportNode
	var refreshErrors []error
	for name := range names {
		if invalidated.Has(name) {
			continue
		}
		matches := byName[name]
		var problem error
		switch len(matches) {
		case 0:
			if unnamed {
				problem = fmt.Errorf("cannot establish absence of host %s: inventory contains a transport node without a hostname", name)
			}
		case 1:
			node := matches[0]
			if err := validateNode(node); err != nil {
				problem = fmt.Errorf("host %s: %w", name, err)
			} else if idCount[*node.UniqueId] != 1 {
				problem = fmt.Errorf("ambiguous unique ID %s for host %s", *node.UniqueId, name)
			} else if tracked.Has(name) {
				items = append(items, node)
				if name == requestedName {
					requested = node
				}
			} else {
				unreferenced[name] = node
			}
		default:
			problem = fmt.Errorf("ambiguous hostname %s: %d transport nodes match", name, len(matches))
		}
		if problem != nil && tracked.Has(name) {
			invalid[name] = problem
			refreshErrors = append(refreshErrors, problem)
			for _, old := range service.NodeStore.GetByIndex(servicecommon.IndexKeyNodeName, name) {
				// A valid host may now own this ID. Never overwrite it with an
				// old entry retained only for diagnostics.
				if old.UniqueId != nil && idCount[*old.UniqueId] == 0 {
					items = append(items, old)
				}
			}
		}
	}
	if err := service.NodeStore.Replace(items, ""); err != nil {
		return nil, fmt.Errorf("failed to replace transport node cache: %w", err)
	}
	service.invalidHosts = invalid
	service.unreferenced = unreferenced
	service.reuseUntil = time.Now().Add(inventoryReuseWindow)
	if requestedName != "" {
		if invalidated.Has(requestedName) {
			return nil, fmt.Errorf("%s: %w", requestedName, errHostInvalidated)
		}
		return requested, invalid[requestedName]
	}
	return nil, errors.Join(refreshErrors...)
}

func (service *NodeService) syncAllNodes() error {
	service.refreshMu.Lock()
	defer service.refreshMu.Unlock()
	_, err := service.refreshLocked("")
	return err
}

// Claim a verified host from the last complete read on its first reference.
// Missing or ambiguous hosts always fall through to a fresh inventory read.
func (service *NodeService) resolveCached(name string) (*model.HostTransportNode, error) {
	service.mu.Lock()
	defer service.mu.Unlock()
	cached := service.NodeStore.GetByIndex(servicecommon.IndexKeyNodeName, name)
	if service.invalidHosts[name] == nil && len(cached) == 1 && validateNode(cached[0]) == nil {
		return cached[0], nil
	}
	node := service.unreferenced[name]
	if node == nil || !time.Now().Before(service.reuseUntil) {
		return nil, nil
	}
	if err := service.NodeStore.Add(node); err != nil {
		return nil, err
	}
	delete(service.unreferenced, name)
	return node, nil
}

// GetNodeByName is a cache-only view. Consumers that need discovery use
// ResolveNodeByName, which also preserves backend errors.
func (service *NodeService) GetNodeByName(nodeName string) []*model.HostTransportNode {
	service.mu.RLock()
	defer service.mu.RUnlock()
	if service.invalidHosts[strings.ToLower(nodeName)] != nil {
		return nil
	}
	return service.NodeStore.GetByIndex(servicecommon.IndexKeyNodeName, strings.ToLower(nodeName))
}

// ResolveNodeByName discovers an explicitly referenced host without a Kubernetes
// Node event. A nil node with no error means a complete inventory had no match;
// failures and invalid identities are never cached as a successful lookup.
func (service *NodeService) ResolveNodeByName(nodeName string) (*model.HostTransportNode, error) {
	if strings.TrimSpace(nodeName) == "" {
		return nil, fmt.Errorf("transport node hostname is empty")
	}
	name := strings.ToLower(nodeName)
	if node, err := service.resolveCached(name); node != nil || err != nil {
		return node, err
	}
	service.refreshMu.Lock()
	defer service.refreshMu.Unlock()
	// Another lookup may have published all pages while we waited.
	if node, err := service.resolveCached(name); node != nil || err != nil {
		return node, err
	}
	return service.refreshLocked(name)
}

// InvalidateHost drops the cached identity when its Kubernetes Node is deleted.
// A later Pod or SubnetPort reference can rediscover the host from NSX.
func (service *NodeService) InvalidateHost(nodeName string) error {
	service.mu.Lock()
	defer service.mu.Unlock()
	name := strings.ToLower(nodeName)
	if service.invalidatedDuringRead != nil {
		service.invalidatedDuringRead.Insert(name)
	}
	delete(service.unreferenced, name)
	for _, node := range service.NodeStore.GetByIndex(servicecommon.IndexKeyNodeName, name) {
		if err := service.NodeStore.Delete(node); err != nil {
			return fmt.Errorf("failed to invalidate transport node %s: %w", nodeName, err)
		}
	}
	delete(service.invalidHosts, name)
	return nil
}
