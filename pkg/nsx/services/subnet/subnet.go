package subnet

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	controllercommon "github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/realizestate"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	log                      = logger.Log
	MarkedForDelete          = true
	ResourceTypeSubnet       = common.ResourceTypeSubnet
	SubnetTypeError          = errors.New("unsupported type") //nolint:staticcheck // ST1012: public var exported before naming convention was enforced
	ErrSubnetNotFoundInStore = errors.New("NSX subnet not found in store")
)

// SharedSubnetData contains data related to shared subnets
type SharedSubnetData struct {
	// NSXSubnetCache is a cache of associatedResource -> nsxSubnet and statusList mapping, only for pre-created shared subnets currently
	NSXSubnetCache map[string]struct {
		Subnet     *model.VpcSubnet
		StatusList []model.VpcSubnetStatus
	}
	// portSettingsCache holds complete PortSettings identity snapshots and in-flight fetch tokens.
	portSettingsCache map[string]*portSettingsCacheEntry
	// mutex to protect NSXSubnetCache and portSettingsCache
	nsxSubnetCacheMutex sync.RWMutex
	// SharedSubnetResourceMap is a map of associatedResource -> set of namespaced names of Subnet CRs
	SharedSubnetResourceMap map[string]sets.Set[types.NamespacedName]
	// mutex to protect the SharedSubnetResourceMap
	sharedSubnetResourceMapMutex sync.RWMutex
}

type SubnetService struct {
	common.Service
	SubnetStore       *SubnetStore
	SubnetPortService common.SubnetPortServiceProvider
	builder           *common.PolicyTreeBuilder[*model.VpcSubnet]
	// SharedSubnetData contains data related to shared subnets
	SharedSubnetData
}

// SubnetParameters stores parameters to CRUD Subnet object
type SubnetParameters struct {
	OrgID     string
	ProjectID string
	VPCID     string
}

// InitializeSubnetService initialize Subnet service.
func InitializeSubnetService(service common.Service, subnetPortService common.SubnetPortServiceProvider) (*SubnetService, error) {
	builder, _ := common.PolicyPathVpcSubnet.NewPolicyTreeBuilder()

	wg := sync.WaitGroup{}
	wgDone := make(chan bool)
	fatalErrors := make(chan error)
	subnetService := &SubnetService{
		Service:           service,
		SubnetStore:       buildSubnetStore(),
		SubnetPortService: subnetPortService,
		builder:           builder,
		SharedSubnetData: SharedSubnetData{
			NSXSubnetCache: make(map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}),
			SharedSubnetResourceMap: make(map[string]sets.Set[types.NamespacedName]),
		},
	}

	wg.Add(1)
	go subnetService.InitializeResourceStore(&wg, fatalErrors, ResourceTypeSubnet, nil, subnetService.SubnetStore)
	go func() {
		wg.Wait()
		close(wgDone)
	}()
	select {
	case <-wgDone:
		break
	case err := <-fatalErrors:
		return subnetService, err
	}
	return subnetService, nil
}

func (service *SubnetService) RestoreSubnetSet(obj *v1alpha1.SubnetSet, vpcInfo common.VPCResourceInfo, tags []model.Tag) error {
	nsxSubnets := service.SubnetStore.GetByIndex(common.TagScopeSubnetSetCRUID, string(obj.UID))
	var errList []error
	for _, subnetInfo := range obj.Status.Subnets {
		nsxSubnet, err := service.buildSubnet(obj, tags, subnetInfo.NetworkAddresses, &vpcInfo)
		if err != nil {
			log.Error(err, "Failed to build Subnet", "subnetInfo", subnetInfo)
			return err
		}
		// If the Subnet with the same CIDR existed in the cache, check if it is updated
		// If the existing Subnet is not updated, skip the API call
		changed := true
		for _, existingSubnet := range nsxSubnets {
			if nsxutil.CompareArraysWithoutOrder(existingSubnet.IpAddresses, subnetInfo.NetworkAddresses) {
				if common.CompareResource(SubnetToComparable(existingSubnet), SubnetToComparable(nsxSubnet)) {
					updatedSubnet := *existingSubnet
					updatedSubnet.Tags = nsxSubnet.Tags
					updatedSubnet.SubnetDhcpConfig = nsxSubnet.SubnetDhcpConfig
					updatedSubnet.SubnetDhcpv6Config = nsxSubnet.SubnetDhcpv6Config
					updatedSubnet.IpAddressType = nsxSubnet.IpAddressType
					updatedSubnet.IpAddresses = nsxSubnet.IpAddresses
					// Allow to update ipv4SubnetSize or ipv6PrefixLength when ipAddressType is updated with new IPv4 or IPv6 capability
					updatedSubnet.Ipv4SubnetSize, updatedSubnet.Ipv6PrefixLength = getUpdatedSubnetSizesAndPrefixes(existingSubnet, nsxSubnet.Ipv4SubnetSize, nsxSubnet.Ipv6PrefixLength, obj.Spec.IPAddressType)
					updatedSubnet.AccessMode = nsxSubnet.AccessMode
					nsxSubnet = &updatedSubnet
				} else {
					changed = false
				}
				break
			}
		}
		if changed {
			_, err = service.createOrUpdateSubnet(obj, nsxSubnet, &vpcInfo, true)
			if err != nil {
				errList = append(errList, err)
			}
		}
	}
	if len(errList) > 0 {
		return errors.Join(errList...)
	}
	return nil
}

func isSubnetReady(subnet *v1alpha1.Subnet) bool {
	for _, cond := range subnet.Status.Conditions {
		if cond.Type == v1alpha1.Ready && cond.Status == v1.ConditionTrue {
			return true
		}
	}
	return false
}

func (service *SubnetService) CreateOrUpdateSubnet(obj client.Object, vpcInfo common.VPCResourceInfo, tags []model.Tag) (subnet *model.VpcSubnet, err error) {
	uid := string(obj.GetUID())
	nsxSubnet, err := service.buildSubnet(obj, tags, []string{}, &vpcInfo)

	if err != nil {
		log.Error(err, "Failed to build Subnet")
		return nil, err
	}
	poolRangesChanged := false
	// Only check whether it needs update when obj is v1alpha1.Subnet
	if subnet, ok := obj.(*v1alpha1.Subnet); ok {
		var existingSubnet *model.VpcSubnet
		existingSubnets := service.SubnetStore.GetByIndex(common.TagScopeSubnetCRUID, string(subnet.GetUID()))
		changed := false
		if len(existingSubnets) == 0 {
			changed = true
		} else {
			existingSubnet = existingSubnets[0]
			var existingPoolRanges, builtPoolRanges []string
			if existingSubnet.AdvancedConfig != nil && existingSubnet.AdvancedConfig.StaticIpAllocation != nil {
				existingPoolRanges = existingSubnet.AdvancedConfig.StaticIpAllocation.PoolRanges
			}
			if nsxSubnet.AdvancedConfig != nil && nsxSubnet.AdvancedConfig.StaticIpAllocation != nil {
				builtPoolRanges = nsxSubnet.AdvancedConfig.StaticIpAllocation.PoolRanges
			}
			poolRangesChanged = !nsxutil.CompareArraysWithoutOrder(existingPoolRanges, builtPoolRanges)
			// Reset with the existing NSX VpcSubnet's id and display_name to keep consistent.
			nsxSubnet.Id = common.String(*existingSubnet.Id)
			nsxSubnet.DisplayName = common.String(*existingSubnet.DisplayName)

			// Merge IpAddresses, GatewayAddresses, DhcpServerAddresses, and IpBlocks
			nsxSubnet.IpAddresses = mergeAddresses(existingSubnet.IpAddresses, nsxSubnet.IpAddresses)
			nsxSubnet.IpBlocks = mergeIPBlocks(existingSubnet.IpBlocks, nsxSubnet.IpBlocks)

			var existingGateways, existingDhcpServers []string
			if existingSubnet.AdvancedConfig != nil {
				existingGateways = existingSubnet.AdvancedConfig.GatewayAddresses
				existingDhcpServers = existingSubnet.AdvancedConfig.DhcpServerAddresses
			}
			var buildingGateways, buildingDhcpServers []string
			if nsxSubnet.AdvancedConfig != nil {
				buildingGateways = nsxSubnet.AdvancedConfig.GatewayAddresses
				buildingDhcpServers = nsxSubnet.AdvancedConfig.DhcpServerAddresses
			}

			mergedGateways := mergeAddresses(existingGateways, buildingGateways)
			mergedDhcpServers := mergeAddresses(existingDhcpServers, buildingDhcpServers)

			if len(mergedGateways) > 0 || len(mergedDhcpServers) > 0 {
				if nsxSubnet.AdvancedConfig == nil {
					nsxSubnet.AdvancedConfig = &model.SubnetAdvancedConfig{}
				}
				nsxSubnet.AdvancedConfig.GatewayAddresses = mergedGateways
				nsxSubnet.AdvancedConfig.DhcpServerAddresses = mergedDhcpServers
			}

			changed = common.CompareResource(SubnetToComparable(existingSubnet), SubnetToComparable(nsxSubnet))
			if changed {
				// Only ipAddressType, tags, dhcp and specific advancedConfig fields are expected to be updated
				// inherit other fields from the existing Subnet
				// Avoid modification on existingSubnet to ensure
				// Subnet store is only updated after the updating succeeds.
				updatedSubnet := *existingSubnet
				updatedSubnet.Tags = nsxSubnet.Tags
				updatedSubnet.SubnetDhcpConfig = nsxSubnet.SubnetDhcpConfig
				updatedSubnet.SubnetDhcpv6Config = nsxSubnet.SubnetDhcpv6Config
				updatedSubnet.IpAddressType = nsxSubnet.IpAddressType
				// AccessMode can be updated when IPAddressType is updated from IPv6 to IPv4IPv6
				updatedSubnet.AccessMode = nsxSubnet.AccessMode
				updatedSubnet.Description = nsxSubnet.Description

				// Ipaddresses can be set when IPAddressType is updated from IPv4/IPv6 to IPv4IPv6
				updatedSubnet.IpAddresses = nsxSubnet.IpAddresses
				// IpBlocks can be set when IPAddressType is updated from IPv4/IPv6 to IPv4IPv6
				updatedSubnet.IpBlocks = nsxSubnet.IpBlocks
				// Allow to update ipv4SubnetSize or ipv6PrefixLength when ipAddressType is updated with new IPv4 or IPv6 capability
				updatedSubnet.Ipv4SubnetSize, updatedSubnet.Ipv6PrefixLength = getUpdatedSubnetSizesAndPrefixes(existingSubnet, nsxSubnet.Ipv4SubnetSize, nsxSubnet.Ipv6PrefixLength, subnet.Spec.IPAddressType)
				// Only update gateway_addresses, dhcp_server_address, connectivity_state
				// and static_ip_allocation (enabled + pool_ranges) from AdvancedConfig.
				if nsxSubnet.AdvancedConfig != nil {
					updatedSubnet.AdvancedConfig = &model.SubnetAdvancedConfig{
						GatewayAddresses:    nsxSubnet.AdvancedConfig.GatewayAddresses,
						DhcpServerAddresses: nsxSubnet.AdvancedConfig.DhcpServerAddresses,
						ConnectivityState:   nsxSubnet.AdvancedConfig.ConnectivityState,
						StaticIpAllocation:  nsxSubnet.AdvancedConfig.StaticIpAllocation,
					}
				}
				nsxSubnet = &updatedSubnet
			}
		}
		if !changed {
			// If operator restarts between Subnet is created and Subnet realizedstate check,
			// unrealized Subnet will be saved to the store after full sync
			// Recheck the realizedstate if the Subnet CR is not ready.
			if !isSubnetReady(subnet) {
				if err = service.checkSubnetRealizeState(nsxSubnet); err != nil {
					return nil, err
				}
			}
			log.Info("Subnet not changed, skip updating", "SubnetId", uid)
			return existingSubnet, nil
		}
	}
	subnet, err = service.createOrUpdateSubnet(obj, nsxSubnet, &vpcInfo, false)
	if err != nil {
		return nil, err
	}
	if poolRangesChanged {
		// After pool range is changed, we need to refresh the cache subnet
		// totalIP to ensure the next allocation is correct.
		service.SubnetPortService.ResetSubnetTotalIP(*subnet.Path)
	}
	return subnet, nil
}

func (service *SubnetService) checkSubnetRealizeState(nsxSubnet *model.VpcSubnet) error {
	realizeService := realizestate.InitializeRealizeState(service.Service)
	// Failure of CheckRealizeState may result in the creation of an existing Subnet.
	// For Subnets, it's important to reuse the already created NSXSubnet.
	// For SubnetSets, since the ID includes a random value, the created NSX Subnet needs to be deleted and recreated.
	if err := realizeService.CheckRealizeState(util.NSXTRealizeRetry, *nsxSubnet.Path, []string{}); err != nil {
		log.Error(err, "Failed to check Subnet realization state", "ID", *nsxSubnet.Id)
		// Delete the subnet if the realization check fails, avoiding creating duplicate subnets continuously.
		deleteErr := service.DeleteSubnet(*nsxSubnet)
		if deleteErr != nil {
			log.Error(deleteErr, "Failed to delete Subnet after realization check failure", "ID", *nsxSubnet.Id)
			return fmt.Errorf("realization check failed: %v; deletion failed: %v", err, deleteErr)
		}
		return err
	}
	return nil
}

func (service *SubnetService) createOrUpdateSubnet(obj client.Object, nsxSubnet *model.VpcSubnet, vpcInfo *common.VPCResourceInfo, restoreMode bool) (*model.VpcSubnet, error) {
	err := service.NSXClient.SubnetsClient.Patch(vpcInfo.OrgID, vpcInfo.ProjectID, vpcInfo.VPCID, *nsxSubnet.Id, *nsxSubnet)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to create or update nsxSubnet", "ID", *nsxSubnet.Id)
		service.updateSubnetSetConditionOnFail(obj, err)
		return nil, err
	}

	// Get Subnet from NSX after patch operation as NSX renders several fields like `path`/`parent_path`.
	if *nsxSubnet, err = service.NSXClient.SubnetsClient.Get(vpcInfo.OrgID, vpcInfo.ProjectID, vpcInfo.VPCID, *nsxSubnet.Id); err != nil {
		err = nsxutil.TransNSXApiError(err)
		service.updateSubnetSetConditionOnFail(obj, err)
		return nil, err
	}
	err = service.checkSubnetRealizeState(nsxSubnet)
	if err != nil {
		service.updateSubnetSetConditionOnFail(obj, err)
		return nil, err
	}
	if err = service.SubnetStore.Apply(nsxSubnet); err != nil {
		log.Error(err, "Failed to add nsxSubnet to store", "ID", *nsxSubnet.Id)
		return nil, err
	}

	// No need to update the SubnetSet status in restore mode
	if !restoreMode {
		service.removeSubnetSetConditionOnSuccess(obj)
		if subnetSet, ok := obj.(*v1alpha1.SubnetSet); ok {
			if err = service.UpdateSubnetSetStatus(subnetSet); err != nil {
				return nil, err
			}
		}
	}

	log.Info("Successfully created or updated nsxSubnet", "nsxSubnet", nsxSubnet)
	return nsxSubnet, nil
}

func (service *SubnetService) DeleteSubnet(nsxSubnet model.VpcSubnet) error {
	subnetInfo, _ := common.ParseVPCResourcePath(*nsxSubnet.Path)
	nsxSubnet.MarkedForDelete = &MarkedForDelete
	err := service.NSXClient.SubnetsClient.Delete(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		// GC will finally delete subnets that are not deleted successfully.
		log.Error(err, "Failed to delete nsxSubnet", "ID", *nsxSubnet.Id)
		return err
	}

	if err = service.SubnetStore.Apply(&nsxSubnet); err != nil {
		log.Error(err, "Failed to delete nsxSubnet from store", "ID", *nsxSubnet.Id)
		return err
	}
	log.Info("Successfully deleted nsxSubnet", "nsxSubnet", nsxSubnet)
	return nil
}

//go:noinline
func (service *SubnetService) ListSubnetCreatedBySubnet(id string) []*model.VpcSubnet {
	return service.SubnetStore.GetByIndex(common.TagScopeSubnetCRUID, id)
}

//go:noinline
func (service *SubnetService) ListSubnetCreatedBySubnetSet(id string) []*model.VpcSubnet {
	return service.SubnetStore.GetByIndex(common.TagScopeSubnetSetCRUID, id)
}

func (service *SubnetService) ListSubnetByName(ns, name string) []*model.VpcSubnet {
	nsxSubnets := service.SubnetStore.GetByIndex(common.TagScopeVMNamespace, ns)
	res := make([]*model.VpcSubnet, 0, len(nsxSubnets))
	for _, nsxSubnet := range nsxSubnets {
		tagName := nsxutil.FindTag(nsxSubnet.Tags, common.TagScopeSubnetCRName)
		if tagName == name {
			res = append(res, nsxSubnet)
		}
	}
	return res
}

func (service *SubnetService) ListSubnetBySubnetSetName(ns, subnetSetName string) []*model.VpcSubnet {
	nsxSubnets := service.SubnetStore.GetByIndex(common.TagScopeVMNamespace, ns)
	nsxSubnetsOfDefaultPodSubnetSet := service.SubnetStore.GetByIndex(common.TagScopeNamespace, ns)
	nsxSubnets = append(nsxSubnets, nsxSubnetsOfDefaultPodSubnetSet...)
	res := make([]*model.VpcSubnet, 0, len(nsxSubnets))
	for _, nsxSubnet := range nsxSubnets {
		tagName := nsxutil.FindTag(nsxSubnet.Tags, common.TagScopeSubnetSetCRName)
		if tagName == subnetSetName {
			res = append(res, nsxSubnet)
		}
	}
	return res
}

func (service *SubnetService) GetSubnetStatus(subnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
	param, err := common.ParseVPCResourcePath(*subnet.Path)
	if err != nil {
		return nil, err
	}
	statusList, err := service.NSXClient.SubnetStatusClient.List(param.OrgID, param.ProjectID, param.VPCID, *subnet.Id)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to get Subnet status")
		return nil, err
	}
	if len(statusList.Results) == 0 {
		err := errors.New("empty status result")
		log.Error(err, "No subnet status found")
		return nil, err
	}
	// L2_Only Subnet does not have network address
	if (statusList.Results[0].NetworkAddress == nil || statusList.Results[0].GatewayAddress == nil) &&
		(subnet.AccessMode == nil || *subnet.AccessMode != "L2_Only") {
		err := fmt.Errorf("invalid status result: %+v", statusList.Results[0])
		log.Error(err, "Subnet is not L2Only Subnet, and status does not have network address or gateway address", "subnet.Id", subnet.Id)
		return nil, err
	}
	return statusList.Results, nil
}

func (service *SubnetService) UpdateSubnetSetStatus(obj *v1alpha1.SubnetSet) error {
	var subnetInfoList []v1alpha1.SubnetInfo
	nsxSubnets := service.SubnetStore.GetByIndex(common.TagScopeSubnetSetCRUID, string(obj.GetUID()))
	for _, subnet := range nsxSubnets {
		subnet := subnet
		statusList, err := service.GetSubnetStatus(subnet)
		if err != nil {
			return err
		}
		subnetInfo := v1alpha1.SubnetInfo{}
		for _, status := range statusList {
			subnetInfo.NetworkAddresses = append(subnetInfo.NetworkAddresses, *status.NetworkAddress)
			subnetInfo.GatewayAddresses = append(subnetInfo.GatewayAddresses, *status.GatewayAddress)
			// DHCPServerAddress is only for the subnet with DHCP enabled
			if status.DhcpServerAddress != nil {
				subnetInfo.DHCPServerAddresses = append(subnetInfo.DHCPServerAddresses, *status.DhcpServerAddress)
			}
		}
		subnetInfoList = append(subnetInfoList, subnetInfo)
	}
	// Sort the subnetInfoList to ensure the SubnetSet status is updated in a deterministic
	// order, as the Subnet store returns the NSX Subnets in a nondeterministic order.
	sortSubnetInfoList(subnetInfoList)
	if reflect.DeepEqual(obj.Status.Subnets, subnetInfoList) {
		return nil
	}

	ctx := context.Background()
	retryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latestSubnetSet := &v1alpha1.SubnetSet{}
		if err := service.Client.Get(ctx, types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, latestSubnetSet); err != nil {
			return err
		}
		if reflect.DeepEqual(latestSubnetSet.Status.Subnets, subnetInfoList) {
			obj.Status.Subnets = latestSubnetSet.Status.Subnets
			return nil
		}
		latestSubnetSet.Status.Subnets = subnetInfoList
		if err := service.Client.Status().Update(ctx, latestSubnetSet); err != nil {
			return err
		}
		obj.Status.Subnets = subnetInfoList
		return nil
	})
	if retryErr != nil {
		log.Error(retryErr, "Failed to update SubnetSet status")
		return retryErr
	}
	return nil
}

func (service *SubnetService) GetSubnetByKey(key string) (*model.VpcSubnet, error) {
	nsxSubnet := service.SubnetStore.GetByKey(key)
	if nsxSubnet == nil {
		return nil, ErrSubnetNotFoundInStore
	}
	return nsxSubnet, nil
}

func (service *SubnetService) GetSubnetByPath(path string, sharedSubnet bool) (*model.VpcSubnet, error) {
	if sharedSubnet {
		// NOTE: For the shared Subnet, always force to get from NSX API to ensure the latest gateway.
		// If you invoke this function in the new code, please re-evaluate whether to expose the forceAPI parameter in the function for better control.
		associatedResource, err := common.ConvertSubnetPathToAssociatedResource(path)
		if err != nil {
			return nil, err
		}
		return service.GetNSXSubnetFromCacheOrAPI(associatedResource, true)
	}
	info, err := common.ParseVPCResourcePath(path)
	if err != nil {
		return nil, fmt.Errorf("invalid path '%s' while getting Subnet", path)
	}
	return service.GetSubnetByKey(info.ID)
}

// GetSubnetByCR gets NSX Subnet based on the Subnet CR
// For shared Subnet, it gets from shared subnet cache or API
// Otherwise it gets from Subnet store
func (service *SubnetService) GetSubnetByCR(subnet *v1alpha1.Subnet) (*model.VpcSubnet, error) {
	if common.IsSharedSubnet(subnet) {
		return service.GetNSXSubnetFromCacheOrAPI(subnet.Annotations[common.AnnotationAssociatedResource], false)
	}
	subnetList := service.GetSubnetsByIndex(common.TagScopeSubnetCRUID, string(subnet.GetUID()))
	if len(subnetList) == 0 {
		err := fmt.Errorf("empty NSX resource path for Subnet CR %s(%s)", subnet.Name, subnet.GetUID())
		return nil, err
	} else if len(subnetList) > 1 {
		err := fmt.Errorf("multiple NSX Subnets found for Subnet CR %s(%s)", subnet.Name, subnet.GetUID())
		log.Error(err, "Failed to get NSX Subnet by Subnet CR UID", "subnetList", subnetList)
		return nil, err
	}
	return subnetList[0], nil
}

func (service *SubnetService) ListSubnetSetIDsFromNSXSubnets() sets.Set[string] {
	subnetSetIDs := service.SubnetStore.ListIndexFuncValues(common.TagScopeSubnetSetCRUID)
	return subnetSetIDs
}

func (service *SubnetService) ListSubnetIDsFromNSXSubnets() sets.Set[string] {
	subnetIDs := service.SubnetStore.ListIndexFuncValues(common.TagScopeSubnetCRUID)
	return subnetIDs
}

// ListAllSubnet ListIndexFuncValues returns all the indexed values of the given index
// maps the indexed value to a set of keys in the store that match on that value: type Index map[string]sets.String
// sees the getIndexValues function in k8s.io/client-go/tools/cache/thread_safe_store.go
func (service *SubnetService) ListAllSubnet() []*model.VpcSubnet {
	var allNSXSubnets []*model.VpcSubnet
	// ListSubnetCreatedBySubnet
	subnets := service.SubnetStore.ListIndexFuncValues(common.TagScopeSubnetCRUID)
	for subnetID := range subnets {
		nsxSubnets := service.ListSubnetCreatedBySubnet(subnetID)
		allNSXSubnets = append(allNSXSubnets, nsxSubnets...)
	}
	// ListSubnetCreatedBySubnetSet
	subnetSets := service.SubnetStore.ListIndexFuncValues(common.TagScopeSubnetSetCRUID)
	for subnetSetID := range subnetSets {
		nsxSubnets := service.ListSubnetCreatedBySubnetSet(subnetSetID)
		allNSXSubnets = append(allNSXSubnets, nsxSubnets...)
	}
	return allNSXSubnets
}

//go:noinline
func (service *SubnetService) GetSubnetsByIndex(key, value string) []*model.VpcSubnet {
	return service.SubnetStore.GetByIndex(key, value)
}

func (service *SubnetService) GenerateSubnetNSTags(obj client.Object) []model.Tag {
	ns := obj.GetNamespace()
	namespace := &v1.Namespace{}
	namespacedName := types.NamespacedName{
		Name: ns,
	}
	// Get the namespace object from the Kubernetes API
	if err := service.Client.Get(context.Background(), namespacedName, namespace); err != nil {
		log.Error(err, "Failed to get Namespace", "Namespace", ns)
		return nil
	}
	nsUID := string(namespace.UID)
	var tags = []model.Tag{
		{Scope: common.String(common.TagScopeManagedBy), Tag: common.String(common.AutoCreatedTagValue)},
	}
	switch o := obj.(type) {
	case *v1alpha1.Subnet:
		tags = append(tags,
			model.Tag{Scope: common.String(common.TagScopeVMNamespaceUID), Tag: common.String(nsUID)},
			model.Tag{Scope: common.String(common.TagScopeVMNamespace), Tag: common.String(obj.GetNamespace())})
	case *v1alpha1.SubnetSet:
		isDefaultPodSubnetSet := false
		if value, exist := o.Labels[common.LabelDefaultSubnetSet]; exist {
			isDefaultPodSubnetSet = (value == common.LabelDefaultPodSubnetSet)
		}
		if value, exist := o.Labels[common.LabelDefaultNetwork]; exist {
			isDefaultPodSubnetSet = (value == common.DefaultPodNetwork)
		}
		if isDefaultPodSubnetSet {
			tags = append(tags,
				model.Tag{Scope: common.String(common.TagScopeNamespaceUID), Tag: common.String(nsUID)},
				model.Tag{Scope: common.String(common.TagScopeNamespace), Tag: common.String(obj.GetNamespace())})
		} else {
			tags = append(tags,
				model.Tag{Scope: common.String(common.TagScopeVMNamespaceUID), Tag: common.String(nsUID)},
				model.Tag{Scope: common.String(common.TagScopeVMNamespace), Tag: common.String(obj.GetNamespace())})
		}
	}
	// Append Namespace labels in order as tags
	labelKeys := make([]string, 0, len(namespace.Labels))
	for k := range namespace.Labels {
		labelKeys = append(labelKeys, k)
	}
	sort.Strings(labelKeys)
	for _, k := range labelKeys {
		tags = append(tags, model.Tag{Scope: common.String(k), Tag: common.String(namespace.Labels[k])})
	}
	return tags
}

func (service *SubnetService) UpdateSubnetSet(ns string, vpcSubnets []*model.VpcSubnet, tags []model.Tag, subnetsetCR *v1alpha1.SubnetSet) error {
	dhcpMode := string(subnetsetCR.Spec.SubnetDHCPConfig.Mode)
	dhcpv6Mode := string(subnetsetCR.Spec.SubnetDHCPv6Config.Mode)
	if subnetsetCR.Spec.SubnetDHCPConfig.Mode == "" {
		dhcpMode = v1alpha1.DHCPConfigModeDeactivated
	}
	if subnetsetCR.Spec.SubnetDHCPv6Config.Mode == "" {
		dhcpv6Mode = string(v1alpha1.DHCPv6ConfigModeDeactivated)
	}

	for i, vpcSubnet := range vpcSubnets {
		subnetSet := &v1alpha1.SubnetSet{}
		var name string
		// Generate new Subnet tags
		matchNamespace := false
		for _, t := range vpcSubnets[i].Tags {
			tag := t
			if *tag.Scope == common.TagScopeSubnetSetCRName {
				name = *tag.Tag
			}
			if *tag.Scope == common.TagScopeNamespace || *tag.Scope == common.TagScopeVMNamespace {
				if *tag.Tag != ns {
					break
				}
				matchNamespace = true
			}
		}

		// Skip the subnet if the Namespace doesn't match
		if !matchNamespace {
			log.Info("Namespace mismatch, skipping subnet", "Subnet", *vpcSubnet.Id, "Namespace", ns)
			continue
		}

		if err := service.Client.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, subnetSet); err != nil {
			return fmt.Errorf("failed to get SubnetSet %s in Namespace %s: %w", name, ns, err)
		}
		newTags, err := service.buildSubnetTags(subnetSet, tags)
		if err != nil {
			return err
		}

		// Avoid updating vpcSubnets[i] to ensure the Subnet store
		// is only updated after the updating succeeds.
		updatedSubnet := *vpcSubnets[i] // #nosec G602
		updatedSubnet.Tags = newTags
		// AccessMode can be updated when IPAddressType is updated from IPv6 to IPv4IPv6
		updatedSubnet.AccessMode = String(convertAccessMode(string(subnetsetCR.Spec.AccessMode)))
		if service.Service.NSXClient.NSXCheckVersion(nsx.IPv6) {
			updatedSubnet.IpAddressType = String(controllercommon.ConvertCRIPAddressTypeToNSX(subnetsetCR.Spec.IPAddressType))
		}
		var newIpv4SubnetSize, newIpv6PrefixLength *int64
		if subnetsetCR.Spec.IPv4SubnetSize > 0 {
			newIpv4SubnetSize = Int64(int64(subnetsetCR.Spec.IPv4SubnetSize))
		}
		if subnetsetCR.Spec.IPv6PrefixLength > 0 {
			newIpv6PrefixLength = Int64(int64(subnetsetCR.Spec.IPv6PrefixLength))
		}
		updatedSubnet.Ipv4SubnetSize, updatedSubnet.Ipv6PrefixLength = getUpdatedSubnetSizesAndPrefixes(vpcSubnets[i], newIpv4SubnetSize, newIpv6PrefixLength, subnetsetCR.Spec.IPAddressType) // #nosec G602
		// Update the SubnetSet DHCP Config
		if updatedSubnet.SubnetDhcpConfig != nil {
			// Generate a new SubnetDhcpConfig for updatedSubnet to
			// avoid changing vpcSubnets[i].SubnetDhcpConfig
			updatedSubnet.SubnetDhcpConfig = service.buildSubnetDHCPConfig(dhcpMode, updatedSubnet.SubnetDhcpConfig.DhcpServerAdditionalConfig)
		} else if util.IPAddressTypeIncludesIPv4(subnetsetCR.Spec.IPAddressType) {
			// When IPAddressType contains IPv4, generate a new SubnetDhcpConfig for updatedSubnet even if SubnetDhcpConfig is nil
			updatedSubnet.SubnetDhcpConfig = service.buildSubnetDHCPConfig(dhcpMode, nil)
		}
		if updatedSubnet.SubnetDhcpv6Config != nil {
			updatedSubnet.SubnetDhcpv6Config = service.buildSubnetDHCPv6Config(dhcpv6Mode, updatedSubnet.SubnetDhcpv6Config.Dhcpv6ServerAdditionalConfig)
		} else if util.IPAddressTypeIncludesIPv6(subnetsetCR.Spec.IPAddressType) {
			// When IPAddressType contains IPv6, generate a new SubnetDhcpv6Config for updatedSubnet even if SubnetDhcpv6Config is nil
			updatedSubnet.SubnetDhcpv6Config = service.buildSubnetDHCPv6Config(dhcpv6Mode, nil)
		}
		changed := common.CompareResource(SubnetToComparable(vpcSubnets[i]), SubnetToComparable(&updatedSubnet)) // #nosec G602
		if !changed {
			log.Info("NSX Subnet unchanged, skipping update", "Subnet", *vpcSubnet.Id)
			continue
		}

		subnetPath := *vpcSubnets[i].Path // #nosec G602
		vpcInfo, err := common.ParseVPCResourcePath(subnetPath)
		if err != nil {
			err := fmt.Errorf("failed to parse NSX VPC path for Subnet %s: %s", subnetPath, err)
			return err
		}
		if _, err := service.createOrUpdateSubnet(subnetSet, &updatedSubnet, &vpcInfo, false); err != nil {
			return fmt.Errorf("failed to update Subnet %s in SubnetSet %s: %w", *vpcSubnet.Id, subnetSet.Name, err)
		}
		log.Info("Successfully updated SubnetSet", "subnetSet", subnetSet, "Subnet", *vpcSubnet.Id)
	}
	return nil
}

// GetNSXSubnetByAssociatedResource gets the NSX subnet based on the associated resource annotation
func (service *SubnetService) GetNSXSubnetByAssociatedResource(associatedResource string) (*model.VpcSubnet, error) {
	// Parse the associated resource string (format: projectID:vpcID:subnetID)
	parts := strings.Split(associatedResource, ":")
	if len(parts) != 3 {
		return nil, fmt.Errorf("invalid associated resource format: %s, expected format: projectID:vpcID:subnetID", associatedResource)
	}

	orgID := "default" // hardcoded for now
	projectID := parts[0]
	vpcID := parts[1]
	subnetID := parts[2]

	nsxSubnet, err := service.NSXClient.SubnetsClient.Get(orgID, projectID, vpcID, subnetID)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to get NSX Subnet", "SubnetName", subnetID)
		return nil, err
	}

	return &nsxSubnet, nil
}

// MapNSXSubnetToSubnetCR maps NSX subnet properties to Subnet CR properties
func (service *SubnetService) MapNSXSubnetToSubnetCR(subnetCR *v1alpha1.Subnet, nsxSubnet *model.VpcSubnet) {
	// Clear existing spec fields
	subnetCR.Spec.IPv4SubnetSize = 0
	subnetCR.Spec.VLANConnectionName = ""
	subnetCR.Spec.AdvancedConfig = v1alpha1.SubnetAdvancedConfig{}
	subnetCR.Spec.SubnetDHCPConfig = v1alpha1.SubnetDHCPConfig{}
	subnetCR.Spec.SubnetDHCPv6Config = v1alpha1.SubnetDHCPv6Config{}

	// Map AccessMode
	if nsxSubnet.AccessMode != nil {
		accessMode := *nsxSubnet.AccessMode
		// Convert from NSX format to v1alpha1 format
		switch accessMode {
		case "Private_TGW":
			subnetCR.Spec.AccessMode = v1alpha1.AccessMode(v1alpha1.AccessModeProject)
		case "L2_Only":
			subnetCR.Spec.AccessMode = v1alpha1.AccessMode(v1alpha1.AccessModeL2Only)
		default:
			subnetCR.Spec.AccessMode = v1alpha1.AccessMode(accessMode)
		}
	}

	// Map IPv4SubnetSize
	if nsxSubnet.Ipv4SubnetSize != nil {
		subnetCR.Spec.IPv4SubnetSize = int(*nsxSubnet.Ipv4SubnetSize)
	}

	// Map IPv6PrefixLength
	if nsxSubnet.Ipv6PrefixLength != nil {
		subnetCR.Spec.IPv6PrefixLength = int(*nsxSubnet.Ipv6PrefixLength)
	}

	// Map IpAddressType
	if nsxSubnet.IpAddressType != nil {
		subnetCR.Spec.IPAddressType = controllercommon.ConvertNSXIPAddressTypeToCR(*nsxSubnet.IpAddressType)
	} else {
		// Default to IPv4 if not specified
		subnetCR.Spec.IPAddressType = v1alpha1.IPAddressTypeIPv4
	}

	// Map IPAddresses
	subnetCR.Spec.IPAddresses = nsxSubnet.IpAddresses

	// Map SubnetDHCPConfig
	if nsxSubnet.SubnetDhcpConfig != nil && nsxSubnet.SubnetDhcpConfig.Mode != nil {
		dhcpMode := *nsxSubnet.SubnetDhcpConfig.Mode
		// Convert from NSX format to v1alpha1 format
		switch dhcpMode {
		case "DHCP_SERVER":
			subnetCR.Spec.SubnetDHCPConfig.Mode = v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeServer)
			if nsxSubnet.SubnetDhcpConfig.DhcpServerAdditionalConfig != nil &&
				len(nsxSubnet.SubnetDhcpConfig.DhcpServerAdditionalConfig.ReservedIpRanges) > 0 {
				subnetCR.Spec.SubnetDHCPConfig.DHCPServerAdditionalConfig.ReservedIPRanges = nsxSubnet.SubnetDhcpConfig.DhcpServerAdditionalConfig.ReservedIpRanges
			}

		case "DHCP_RELAY":
			subnetCR.Spec.SubnetDHCPConfig.Mode = v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeRelay)
		default:
			subnetCR.Spec.SubnetDHCPConfig.Mode = v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated)
		}
	} else if util.IPAddressTypeIncludesIPv4(subnetCR.Spec.IPAddressType) {
		subnetCR.Spec.SubnetDHCPConfig.Mode = v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated)
	}

	// Map SubnetDHCPv6Config
	if nsxSubnet.SubnetDhcpv6Config != nil && nsxSubnet.SubnetDhcpv6Config.Mode != nil {
		dhcpv6Mode := *nsxSubnet.SubnetDhcpv6Config.Mode
		// Convert from NSX format to v1alpha1 format
		switch dhcpv6Mode {
		case "DHCP_SERVER":
			subnetCR.Spec.SubnetDHCPv6Config.Mode = v1alpha1.DHCPv6ConfigMode(v1alpha1.DHCPv6ConfigModeServer)
			if nsxSubnet.SubnetDhcpv6Config.Dhcpv6ServerAdditionalConfig != nil && len(nsxSubnet.SubnetDhcpv6Config.Dhcpv6ServerAdditionalConfig.ReservedIpRanges) > 0 {
				subnetCR.Spec.SubnetDHCPv6Config.DHCPv6ServerAdditionalConfig.ReservedIPRanges = nsxSubnet.SubnetDhcpv6Config.Dhcpv6ServerAdditionalConfig.ReservedIpRanges
			}
		case "DHCP_RELAY":
			subnetCR.Spec.SubnetDHCPv6Config.Mode = v1alpha1.DHCPv6ConfigMode(v1alpha1.DHCPv6ConfigModeRelay)
		case "DHCP_SERVER_STATELESS":
			subnetCR.Spec.SubnetDHCPv6Config.Mode = v1alpha1.DHCPv6ConfigMode(v1alpha1.DHCPv6ConfigModeServerStateless)
		default:
			subnetCR.Spec.SubnetDHCPv6Config.Mode = v1alpha1.DHCPv6ConfigMode(v1alpha1.DHCPv6ConfigModeDeactivated)
		}
	} else if util.IPAddressTypeIncludesIPv6(subnetCR.Spec.IPAddressType) {
		subnetCR.Spec.SubnetDHCPv6Config.Mode = v1alpha1.DHCPv6ConfigMode(v1alpha1.DHCPv6ConfigModeDeactivated)
	}

	// Map VlanConnectionName from NSX Subnet
	// Display the Id of VlanConnection as the VlanConnectionName in CR
	if nsxSubnet.VlanConnection != nil {
		parts := strings.Split(*nsxSubnet.VlanConnection, "/")
		subnetCR.Spec.VLANConnectionName = parts[len(parts)-1]
	}

	// Map AdvancedConfig
	enabled := false
	subnetCR.Spec.AdvancedConfig.StaticIPAllocation.Enabled = &enabled
	if nsxSubnet.AdvancedConfig != nil {
		if nsxSubnet.AdvancedConfig.ConnectivityState != nil {
			connectivityState := *nsxSubnet.AdvancedConfig.ConnectivityState
			switch connectivityState {
			case "CONNECTED":
				subnetCR.Spec.AdvancedConfig.ConnectivityState = v1alpha1.ConnectivityStateConnected
			case "DISCONNECTED":
				subnetCR.Spec.AdvancedConfig.ConnectivityState = v1alpha1.ConnectivityStateDisconnected
			}
		}

		// Map StaticIpAllocation (Enabled + PoolRanges) from NSX Subnet.
		if nsxSubnet.AdvancedConfig.StaticIpAllocation != nil {
			if nsxSubnet.AdvancedConfig.StaticIpAllocation.Enabled != nil {
				subnetCR.Spec.AdvancedConfig.StaticIPAllocation.Enabled = nsxSubnet.AdvancedConfig.StaticIpAllocation.Enabled
			}
			// Always assign PoolRanges (even when nil/empty) so that a CR with
			// stale pool ranges is cleared when NSX no longer reports any.
			// Normalise empty slice to nil so the CR field stays clean.
			poolRanges := nsxSubnet.AdvancedConfig.StaticIpAllocation.PoolRanges
			if len(poolRanges) == 0 {
				poolRanges = nil
			}
			subnetCR.Spec.AdvancedConfig.StaticIPAllocation.PoolRanges = poolRanges
		}

		// Map GatewayAddresses from NSX Subnet for shared subnets
		if len(nsxSubnet.AdvancedConfig.GatewayAddresses) != 0 {
			subnetCR.Spec.AdvancedConfig.GatewayAddresses = nsxSubnet.AdvancedConfig.GatewayAddresses
		}

		// Map DHCPServerAddresses from NSX Subnet for shared subnets
		if len(nsxSubnet.AdvancedConfig.DhcpServerAddresses) != 0 {
			subnetCR.Spec.AdvancedConfig.DHCPServerAddresses = nsxSubnet.AdvancedConfig.DhcpServerAddresses
		}
	}

	// Map Description
	subnetCR.Spec.Description = ""
	if nsxSubnet.Description != nil {
		subnetCR.Spec.Description = *nsxSubnet.Description
	}
	// Note: Shared Subnets do not populate or update IPBlockNames in Subnet CR Spec
	// to avoid ambiguity across projects and keep the consumer model clean.
}

// IPBlockPathsToNames converts NSX Policy IPBlock paths to Subnet CR IPBlock name formats.
// Infra IPBlocks (/infra/ip-blocks/<id>) map to ":<id>", while project-scoped IPBlocks
// (/orgs/.../projects/.../infra/ip-blocks/<name>) map to "<name>".
func (service *SubnetService) IPBlockPathsToNames(ipBlockPaths []string) []string {
	if len(ipBlockPaths) == 0 {
		return nil
	}
	names := make([]string, 0, len(ipBlockPaths))
	for _, path := range ipBlockPaths {
		parts := strings.Split(strings.Trim(path, "/"), "/")
		if len(parts) == 0 {
			continue
		}
		blockID := parts[len(parts)-1]
		if strings.HasPrefix(path, "/infra/") {
			names = append(names, ":"+blockID)
		} else {
			names = append(names, blockID)
		}
	}
	return names
}

// MapNSXSubnetStatusToSubnetCRStatus maps NSX subnet status to Subnet CR status
func (service *SubnetService) MapNSXSubnetStatusToSubnetCRStatus(subnetCR *v1alpha1.Subnet, statusList []model.VpcSubnetStatus) {
	// Clear existing status fields
	subnetCR.Status.NetworkAddresses = subnetCR.Status.NetworkAddresses[:0]
	subnetCR.Status.GatewayAddresses = subnetCR.Status.GatewayAddresses[:0]
	subnetCR.Status.DHCPServerAddresses = subnetCR.Status.DHCPServerAddresses[:0]
	subnetCR.Status.VLANExtension = v1alpha1.VLANExtension{}

	// Set the shared flag to true for shared subnets
	if _, ok := subnetCR.Annotations[common.AnnotationAssociatedResource]; ok {
		subnetCR.Status.Shared = true
	}

	// Map status fields from NSX subnet status
	for _, status := range statusList {
		if status.NetworkAddress != nil {
			subnetCR.Status.NetworkAddresses = append(subnetCR.Status.NetworkAddresses, *status.NetworkAddress)
		}
		if status.GatewayAddress != nil {
			subnetCR.Status.GatewayAddresses = append(subnetCR.Status.GatewayAddresses, *status.GatewayAddress)
		}
		// DHCPServerAddress is only for the subnet with DHCP enabled
		if status.DhcpServerAddress != nil {
			subnetCR.Status.DHCPServerAddresses = append(subnetCR.Status.DHCPServerAddresses, *status.DhcpServerAddress)
		}
		// Handle VLAN extension
		if status.VlanExtension != nil {
			vlanExtension := v1alpha1.VLANExtension{}
			if status.VlanExtension.VlanId != nil {
				vlanExtension.VLANID = int(*status.VlanExtension.VlanId)
			}
			if status.VlanExtension.VpcGatewayConnectionEnable != nil {
				vlanExtension.VPCGatewayConnectionEnable = *status.VlanExtension.VpcGatewayConnectionEnable
			}
			subnetCR.Status.VLANExtension = vlanExtension
		}
	}
}

// BuildSubnetCR creates a Subnet CR object with the given parameters
func (service *SubnetService) BuildSubnetCR(ns, subnetName, vpcFullID, associatedName string, nsxSubnet *model.VpcSubnet) *v1alpha1.Subnet {
	// Create the Subnet CR
	subnetCR := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      subnetName,
			Namespace: ns,
			Annotations: map[string]string{
				common.AnnotationAssociatedResource: associatedName,
			},
		},
		Spec: v1alpha1.SubnetSpec{
			VPCName: vpcFullID,
		},
	}

	// Initialize subnetCR spec from nsxSubnet if available
	if nsxSubnet != nil {
		service.MapNSXSubnetToSubnetCR(subnetCR, nsxSubnet)
		if segmentPath := nsxutil.FindTag(nsxSubnet.Tags, common.TagScopeWCPSegmentTrackingSubnet); segmentPath != "" {
			subnetCR.Annotations[common.AnnotationSegmentPath] = segmentPath
			subnetCR.Spec.IPAddressType = ""
			subnetCR.Spec.AdvancedConfig.ConnectivityState = ""
		}
	}

	log.Info("Build Subnet CR", "Subnet", subnetCR)
	return subnetCR
}

// GetNSXSubnetFromCacheOrAPI retrieves the NSX subnet from cache if available, otherwise from the NSX API
// It returns the NSX subnet and any error encountered
func (service *SubnetService) GetNSXSubnetFromCacheOrAPI(associatedResource string, forceAPI bool) (*model.VpcSubnet, error) {
	if !forceAPI {
		// First check if the NSX subnet is in the cache
		service.nsxSubnetCacheMutex.RLock()
		cachedData, exists := service.NSXSubnetCache[associatedResource]
		service.nsxSubnetCacheMutex.RUnlock()

		if exists && cachedData.Subnet != nil {
			log.Debug("Found NSX subnet in cache", "AssociatedResource", associatedResource)
			return cachedData.Subnet, nil
		}
	}

	// Get the NSX subnet from the NSX API
	log.Debug("NSX subnet not in cache, fetching from NSX API", "AssociatedResource", associatedResource)
	nsxSubnet, err := service.GetNSXSubnetByAssociatedResource(associatedResource)
	if err != nil {
		log.Error(err, "Failed to get NSX Subnet", "AssociatedResource", associatedResource)
		return nil, err
	}

	service.UpdateNSXSubnetCache(associatedResource, nsxSubnet, []model.VpcSubnetStatus{})

	return nsxSubnet, nil
}

// GetSubnetStatusFromCacheOrAPI retrieves the subnet status from cache if available, otherwise from the NSX API
// It returns the status list and any error encountered
func (service *SubnetService) GetSubnetStatusFromCacheOrAPI(nsxSubnet *model.VpcSubnet, associatedResource string) ([]model.VpcSubnetStatus, error) {
	// Check if statusList is in cache
	service.nsxSubnetCacheMutex.RLock()
	cachedData, exists := service.NSXSubnetCache[associatedResource]
	service.nsxSubnetCacheMutex.RUnlock()

	if exists && len(cachedData.StatusList) > 0 {
		log.Debug("Found status list in cache", "AssociatedResource", associatedResource)
		return cachedData.StatusList, nil
	}

	// Get subnet status from NSX
	log.Debug("Status list not in cache, fetching from NSX API", "AssociatedResource", associatedResource)
	statusList, err := service.GetSubnetStatus(nsxSubnet)
	if err != nil {
		log.Error(err, "Failed to get Subnet status", "AssociatedResource", associatedResource)
		return nil, err
	}

	service.UpdateNSXSubnetCache(associatedResource, nsxSubnet, statusList)

	return statusList, nil
}

// UpdateNSXSubnetCache updates the cache with the NSX subnet and status list
func (service *SubnetService) UpdateNSXSubnetCache(associatedResource string, nsxSubnet *model.VpcSubnet, statusList []model.VpcSubnetStatus) {
	service.nsxSubnetCacheMutex.Lock()
	defer service.nsxSubnetCacheMutex.Unlock()

	service.NSXSubnetCache[associatedResource] = struct {
		Subnet     *model.VpcSubnet
		StatusList []model.VpcSubnetStatus
	}{
		Subnet:     nsxSubnet,
		StatusList: statusList,
	}
	log.Info("Updated NSX subnet cache", "AssociatedResource", associatedResource)
}

// RemoveSubnetFromCache removes the subnet and PortSettings snapshots, invalidating in-flight fetches.
func (service *SubnetService) RemoveSubnetFromCache(associatedResource string, reason string) {
	service.nsxSubnetCacheMutex.Lock()
	defer service.nsxSubnetCacheMutex.Unlock()
	delete(service.NSXSubnetCache, associatedResource)
	delete(service.portSettingsCache, associatedResource)
	log.Info("Removed Subnet from cache", "reason", reason, "AssociatedResource", associatedResource)
}

// GetNSXSubnetCacheKeys returns the associated resources in either cache, including in-flight PortSettings fetches.
func (service *SubnetService) GetNSXSubnetCacheKeys() []string {
	service.nsxSubnetCacheMutex.RLock()
	defer service.nsxSubnetCacheMutex.RUnlock()

	keys := make([]string, 0, len(service.NSXSubnetCache)+len(service.portSettingsCache))
	for associatedResource := range service.NSXSubnetCache {
		keys = append(keys, associatedResource)
	}
	for associatedResource := range service.portSettingsCache {
		if _, exists := service.NSXSubnetCache[associatedResource]; !exists {
			keys = append(keys, associatedResource)
		}
	}
	return keys
}

// RemoveSubnetFromCacheIfUnshared removes both caches only while the source has no shared Subnet CRs.
func (service *SubnetService) RemoveSubnetFromCacheIfUnshared(associatedResource string) bool {
	// Keep the sharing check and cache deletion atomic with respect to new shares.
	service.sharedSubnetResourceMapMutex.RLock()
	service.nsxSubnetCacheMutex.Lock()
	_, subnetCached := service.NSXSubnetCache[associatedResource]
	_, portSettingsCached := service.portSettingsCache[associatedResource]
	removed := len(service.SharedSubnetResourceMap[associatedResource]) == 0 && (subnetCached || portSettingsCached)
	if removed {
		delete(service.NSXSubnetCache, associatedResource)
		delete(service.portSettingsCache, associatedResource)
	}
	service.nsxSubnetCacheMutex.Unlock()
	service.sharedSubnetResourceMapMutex.RUnlock()

	if removed {
		log.Info("Removed unshared Subnet from cache", "AssociatedResource", associatedResource)
	}
	return removed
}

// GetSharedSubnetResourceMapSnapshot returns an independent copy of the shared subnet map and its sets.
func (service *SubnetService) GetSharedSubnetResourceMapSnapshot() map[string]sets.Set[types.NamespacedName] {
	service.sharedSubnetResourceMapMutex.RLock()
	defer service.sharedSubnetResourceMapMutex.RUnlock()

	snapshot := make(map[string]sets.Set[types.NamespacedName], len(service.SharedSubnetResourceMap))
	for associatedResource, namespacedNames := range service.SharedSubnetResourceMap {
		snapshot[associatedResource] = namespacedNames.Clone()
	}
	return snapshot
}

// HasSharedSubnetResource reports whether the source has a registered shared Subnet.
func (service *SubnetService) HasSharedSubnetResource(associatedResource string) bool {
	service.sharedSubnetResourceMapMutex.RLock()
	defer service.sharedSubnetResourceMapMutex.RUnlock()

	return len(service.SharedSubnetResourceMap[associatedResource]) > 0
}

// AddSharedSubnetToResourceMap adds a shared subnet CR to the resource map
func (service *SubnetService) AddSharedSubnetToResourceMap(associatedResource string, namespacedName types.NamespacedName) {
	service.sharedSubnetResourceMapMutex.Lock()
	defer service.sharedSubnetResourceMapMutex.Unlock()

	// If the set doesn't exist for this associatedResource, create it
	if _, exists := service.SharedSubnetResourceMap[associatedResource]; !exists {
		service.SharedSubnetResourceMap[associatedResource] = sets.New[types.NamespacedName]()
	}

	// Add the namespacedName to the set (no need to check if it exists, sets handle that automatically)
	service.SharedSubnetResourceMap[associatedResource].Insert(namespacedName)
	log.Info("Added shared subnet to resource map", "AssociatedResource", associatedResource, "NamespacedName", namespacedName)
}

// RemoveSharedSubnetFromResourceMap removes a shared subnet CR from the resource map
func (service *SubnetService) RemoveSharedSubnetFromResourceMap(associatedResource string, namespacedName types.NamespacedName) {
	service.sharedSubnetResourceMapMutex.Lock()
	defer service.sharedSubnetResourceMapMutex.Unlock()

	// If the set exists for this associatedResource, remove the namespacedName
	if namespacedNames, exists := service.SharedSubnetResourceMap[associatedResource]; exists {
		namespacedNames.Delete(namespacedName)
		log.Info("Removed shared subnet from resource map", "AssociatedResource", associatedResource, "NamespacedName", namespacedName)

		// If the set is now empty, remove the associatedResource key
		if namespacedNames.Len() == 0 {
			delete(service.SharedSubnetResourceMap, associatedResource)
		}
	}
}

// GetAllGatewayPrefixesOfSubnet returns all gateways (IPv4 and/or IPv6) with their prefixes for the subnet
// This is used for dual-stack subnet support where both IPv4 and IPv6 gateways may be present
func (service *SubnetService) GetAllGatewayPrefixesOfSubnet(nsxSubnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
	var gateways []common.GatewayPrefixInfo

	gateways, errFromSubnet := service.getAllGatewayPrefixesFromNSXSubnet(nsxSubnet)
	if errFromSubnet == nil && len(gateways) > 0 {
		return gateways, nil
	}

	// For the VLAN Extension Subnet, there's no gateway in NSX Subnet GET API. We need to get it from NSX Subnet Status.
	gateways, errFromStatus := service.getAllGatewayPrefixesFromNSXSubnetStatus(nsxSubnet)
	if errFromStatus == nil {
		return gateways, nil
	}

	err := fmt.Errorf("errFromSubnet: %v, errFromStatus: %v", errFromSubnet, errFromStatus)
	log.Error(err, "Failed to get gateway of Subnet", "nsxSubnet.Id", *nsxSubnet.Id)
	return []common.GatewayPrefixInfo{}, err
}

// getAllGatewayPrefixesFromNSXSubnet extracts all gateways from AdvancedConfig.GatewayAddresses
func (service *SubnetService) getAllGatewayPrefixesFromNSXSubnet(nsxSubnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
	if nsxSubnet == nil {
		return nil, fmt.Errorf("empty NSX Subnet")
	}
	if nsxSubnet.AdvancedConfig == nil {
		log.Warn("Nil AdvancedConfig in NSX Subnet", "nsxSubnet.Id", *nsxSubnet.Id)
		return nil, nil
	}

	gatewayAddresses := nsxSubnet.AdvancedConfig.GatewayAddresses
	if len(gatewayAddresses) == 0 {
		log.Warn("Empty gateway addresses in NSX Subnet AdvancedConfig", "nsxSubnet.Id", *nsxSubnet.Id)
		return nil, nil
	}

	var results []common.GatewayPrefixInfo
	for _, gwAddr := range gatewayAddresses {
		gateway, err := util.RemoveIPPrefix(gwAddr)
		if err != nil {
			return nil, err
		}
		prefix, err := util.GetIPPrefix(gwAddr)
		if err != nil {
			return nil, err
		}
		results = append(results, common.GatewayPrefixInfo{Gateway: gateway, Prefix: prefix})
	}

	log.Debug("Got gateways from NSX Subnet", "nsxSubnet.Id", *nsxSubnet.Id, "gateways", results)
	return results, nil
}

// getAllGatewayPrefixesFromNSXSubnetStatus extracts all gateways from Subnet Status
func (service *SubnetService) getAllGatewayPrefixesFromNSXSubnetStatus(nsxSubnet *model.VpcSubnet) ([]common.GatewayPrefixInfo, error) {
	statusList, err := service.GetSubnetStatus(nsxSubnet)
	if err != nil {
		return nil, err
	}
	if len(statusList) == 0 {
		log.Warn("Empty status list in NSX Subnet status", "nsxSubnet.Id", *nsxSubnet.Id)
		return nil, nil
	}

	var results []common.GatewayPrefixInfo
	for _, status := range statusList {
		gatewayAddress := status.GatewayAddress
		if gatewayAddress == nil || len(*gatewayAddress) == 0 {
			log.Warn("Nil or empty gateway address in NSX Subnet status", "nsxSubnet.Id", *nsxSubnet.Id)
			return nil, nil
		}

		gateway, err := util.RemoveIPPrefix(*gatewayAddress)
		if err != nil {
			return nil, err
		}
		prefix, err := util.GetIPPrefix(*gatewayAddress)
		if err != nil {
			return nil, err
		}
		results = append(results, common.GatewayPrefixInfo{Gateway: gateway, Prefix: prefix})
	}

	log.Debug("Got gateways from NSX Subnet status", "nsxSubnet.Id", *nsxSubnet.Id, "gateways", results)
	return results, nil
}

func (service *SubnetService) updateSubnetSetConditionOnFail(obj client.Object, err error) {
	ctx := context.Background()

	if _, ok := obj.(*v1alpha1.SubnetSet); !ok {
		return
	}

	if service.Client == nil {
		return
	}

	retryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		subnetSet := &v1alpha1.SubnetSet{}
		if getErr := service.Client.Get(ctx, types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, subnetSet); getErr != nil {
			return getErr
		}

		changed := false
		newCondition := v1alpha1.Condition{
			Type:               v1alpha1.SubnetCreationFailed,
			Status:             v1.ConditionTrue,
			Message:            fmt.Sprintf("Failed to create NSX Subnet: %v", err),
			Reason:             "SubnetCreationFailed",
			LastTransitionTime: metav1.Now(),
		}
		found := false
		for i, cond := range subnetSet.Status.Conditions {
			if cond.Type == v1alpha1.SubnetCreationFailed {
				found = true
				if cond.Message != newCondition.Message || cond.Status != newCondition.Status {
					subnetSet.Status.Conditions[i] = newCondition
					changed = true
				}
				break
			}
		}
		if !found {
			subnetSet.Status.Conditions = append(subnetSet.Status.Conditions, newCondition)
			changed = true
		}

		if changed {
			return service.Client.Status().Update(ctx, subnetSet)
		}
		return nil
	})

	if retryErr != nil {
		log.Error(retryErr, "Failed to update SubnetSet status", "SubnetSet", obj.GetName())
	}
}

func (service *SubnetService) removeSubnetSetConditionOnSuccess(obj client.Object) {
	ctx := context.Background()

	if _, ok := obj.(*v1alpha1.SubnetSet); !ok {
		return
	}

	if service.Client == nil {
		return
	}

	retryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		subnetSet := &v1alpha1.SubnetSet{}
		if getErr := service.Client.Get(ctx, types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, subnetSet); getErr != nil {
			return getErr
		}

		changed := false
		var newConditions []v1alpha1.Condition
		for _, cond := range subnetSet.Status.Conditions {
			if cond.Type != v1alpha1.SubnetCreationFailed {
				newConditions = append(newConditions, cond)
			} else {
				changed = true
			}
		}
		if changed {
			subnetSet.Status.Conditions = newConditions
			return service.Client.Status().Update(ctx, subnetSet)
		}
		return nil
	})

	if retryErr != nil {
		log.Error(retryErr, "Failed to update SubnetSet status", "SubnetSet", obj.GetName())
	}
}

// sortSubnetInfoList sorts the SubnetInfo list in place by network addresses
// (falling back to gateway addresses) to produce a deterministic order.
func sortSubnetInfoList(subnetInfoList []v1alpha1.SubnetInfo) {
	sort.SliceStable(subnetInfoList, func(i, j int) bool {
		iKey := strings.Join(subnetInfoList[i].NetworkAddresses, ",")
		jKey := strings.Join(subnetInfoList[j].NetworkAddresses, ",")
		if iKey != jKey {
			return iKey < jKey
		}
		return strings.Join(subnetInfoList[i].GatewayAddresses, ",") < strings.Join(subnetInfoList[j].GatewayAddresses, ",")
	})
}

func splitAddressesByIPType(addresses []string) ([]string, []string) {
	var v4, v6 []string
	for _, addr := range addresses {
		isV6 := false
		if strings.Contains(addr, "/") {
			isV6 = util.IsIPv6CIDR(addr)
		} else {
			isV6 = util.IsIPv6(addr)
		}
		if isV6 {
			v6 = append(v6, addr)
		} else {
			v4 = append(v4, addr)
		}
	}
	return v4, v6
}

func mergeAddresses(existing, building []string) []string {
	existingV4, existingV6 := splitAddressesByIPType(existing)
	buildingV4, buildingV6 := splitAddressesByIPType(building)

	var result []string
	if len(buildingV4) > 0 {
		result = append(result, buildingV4...)
	} else {
		result = append(result, existingV4...)
	}

	if len(buildingV6) > 0 {
		result = append(result, buildingV6...)
	} else {
		result = append(result, existingV6...)
	}

	return result
}

func mergeIPBlocks(existing, building []string) []string {
	if len(existing) == 0 {
		return building
	}
	if len(building) == 0 {
		return existing
	}
	return sets.List(sets.New(existing...).Insert(building...))
}

// Get the updated subnet sizes and prefixes if IPAddressType is updated from IPv4/IPv6 to IPv4IPv6
// Setting subnet sizes and prefixes from nil to default value without IPAddressType changing will be
// blocked by NSX, so this function is used to only update for the newly added IPAddressType
func getUpdatedSubnetSizesAndPrefixes(existingSubnet *model.VpcSubnet, newIpv4SubnetSize *int64, newIpv6PrefixLength *int64, newIPType v1alpha1.IPAddressType) (*int64, *int64) {
	oldIPType := v1alpha1.IPAddressTypeIPv4
	if existingSubnet.IpAddressType != nil {
		oldIPType = controllercommon.ConvertNSXIPAddressTypeToCR(*existingSubnet.IpAddressType)
	}

	if oldIPType == v1alpha1.IPAddressTypeIPv4 && newIPType == v1alpha1.IPAddressTypeIPv4IPv6 {
		return existingSubnet.Ipv4SubnetSize, newIpv6PrefixLength
	} else if oldIPType == v1alpha1.IPAddressTypeIPv6 && newIPType == v1alpha1.IPAddressTypeIPv4IPv6 {
		return newIpv4SubnetSize, existingSubnet.Ipv6PrefixLength
	} else {
		return existingSubnet.Ipv4SubnetSize, existingSubnet.Ipv6PrefixLength
	}
}

// ListPortSettingsByAssociatedResource queries NSX for all PortSettings under the shared subnet.
func (service *SubnetService) ListPortSettingsByAssociatedResource(associatedResource string) ([]model.VpcSubnetPortSetting, error) {
	if service.NSXClient == nil || service.NSXClient.PortSettingsClient == nil {
		return nil, fmt.Errorf("PortSettingsClient is not initialized")
	}
	subnetPath, err := common.GetSubnetPathFromAssociatedResource(associatedResource)
	if err != nil {
		return nil, err
	}
	orgID, projectID, vpcID, subnetID, err := common.ExtractSubnetPath(subnetPath)
	if err != nil {
		return nil, err
	}
	var results []model.VpcSubnetPortSetting
	var cursor *string
	seenCursors := sets.New[string]()
	for {
		result, err := service.NSXClient.PortSettingsClient.List(orgID, projectID, vpcID, subnetID, cursor, nil, nil, nil, nil, nil, nil)
		if err != nil {
			return nil, nsxutil.TransNSXApiError(err)
		}
		results = append(results, result.Results...)
		if result.Cursor == nil || *result.Cursor == "" {
			return results, nil
		}
		if seenCursors.Has(*result.Cursor) {
			return nil, fmt.Errorf("repeated PortSettings pagination cursor %q for associated resource %s", *result.Cursor, associatedResource)
		}
		seenCursors.Insert(*result.Cursor)
		cursor = result.Cursor
	}
}
