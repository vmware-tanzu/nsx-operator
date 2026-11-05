package node

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/client-go/tools/cache"

	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

var (
	log              = logger.Log
	ResourceTypeNode = servicecommon.ResourceTypeNode
	MarkedForDelete  = true
)

type NodeService struct {
	servicecommon.Service
	NodeStore *NodeStore
	stopChan  chan struct{}
	// Serialize inventory requests and cache publication, so an older refresh
	// cannot overwrite a concurrent discovery or deletion.
	mu sync.RWMutex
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

// refreshLocked retains only requested/cached hosts, never the entire inventory.
// NSX owns their lifetime: only a complete, valid inventory can infer removal.
// The caller holds mu across both the query and the atomic cache replacement.
func (service *NodeService) refreshLocked(requestedName string) error {
	nodes, err := service.listNodes()
	if err != nil {
		return err
	}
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

	names := service.NodeStore.ListIndexFuncValues(servicecommon.IndexKeyNodeName)
	if requestedName != "" {
		names.Insert(requestedName)
	}
	items := make([]interface{}, 0, len(names))
	invalid := make(map[string]error)
	var refreshErrors []error
	for name := range names {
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
			} else {
				items = append(items, node)
			}
		default:
			problem = fmt.Errorf("ambiguous hostname %s: %d transport nodes match", name, len(matches))
		}
		if problem != nil {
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
		return fmt.Errorf("failed to replace transport node cache: %w", err)
	}
	service.invalidHosts = invalid
	if requestedName != "" {
		return invalid[requestedName]
	}
	return errors.Join(refreshErrors...)
}

func (service *NodeService) syncAllNodes() error {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.refreshLocked("")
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
	service.mu.Lock()
	defer service.mu.Unlock()
	name := strings.ToLower(nodeName)
	cached := service.NodeStore.GetByIndex(servicecommon.IndexKeyNodeName, name)
	if service.invalidHosts[name] == nil && len(cached) == 1 && validateNode(cached[0]) == nil {
		return cached[0], nil
	}
	if err := service.refreshLocked(name); err != nil {
		return nil, err
	}
	cached = service.NodeStore.GetByIndex(servicecommon.IndexKeyNodeName, name)
	if len(cached) == 0 {
		return nil, nil
	}
	return cached[0], nil
}

func (service *NodeService) SyncNodeStore(nodeName string, deleted bool) error {
	if deleted {
		service.mu.Lock()
		defer service.mu.Unlock()
		// Deleting the Kubernetes representation invalidates this cache entry,
		// not the underlying NSX host. Pod references may immediately rediscover
		// it; restart and host migration use the same demand-driven lookup.
		for _, node := range service.NodeStore.GetByIndex(servicecommon.IndexKeyNodeName, strings.ToLower(nodeName)) {
			if err := service.NodeStore.Delete(node); err != nil {
				return fmt.Errorf("failed to delete node %s from store: %w", nodeName, err)
			}
		}
		return nil
	}
	node, err := service.ResolveNodeByName(nodeName)
	if err != nil {
		return err
	}
	if node == nil {
		return fmt.Errorf("node %s not found in NSX", nodeName)
	}
	return nil
}
