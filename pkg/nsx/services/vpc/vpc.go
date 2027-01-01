package vpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path"
	"strings"
	"sync"

	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/realizestate"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

type LBProvider = common.LBProvider

const (
	albEndpointPath = "policy/api/v1/infra/sites/default/enforcement-points/alb-endpoint"
	NSXLB           = common.NSXLB
	AVILB           = common.AVILB
	NoneLB          = common.NoneLB
	NSXLBEIPID      = "_DEFAULT--VPC_SERVICE_IP"
	NSXLBEIPIDV6    = "_DEFAULT--VPC_SERVICE_IP_V6"

	nsxVpcNameIndexKey = "nsxVpcNameIndex"

	NamespaceNetworkReady v1.NamespaceConditionType = "NamespaceNetworkReady"
)

var (
	log                            = logger.Log
	ResourceTypeVPC                = common.ResourceTypeVpc
	NewConverter                   = common.NewConverter
	globalLbProvider               = NoneLB
	lbProviderMutex                = &sync.Mutex{}
	MarkedForDelete                = true
	EnforceRevisionCheckParam      = false
	TypeGatewayConnection          = "gateway-connections"
	TypeDistributedVlanConnection  = "distributed-vlan-connections"
	TypeDistributedVXlanConnection = "distributed-vxlan-connections"
)

type VPCService struct {
	common.Service
	VpcStore                        *VPCStore
	LbsStore                        *LBSStore
	defaultProjectCache             sync.Map // cache for IsDefaultNSXProject results, key: "orgID/projectID", value: bool
	distributedConnectionReadyCache sync.Map // profilePath -> true, only when ServiceGateway is absent
}

func (s *VPCService) GetDefaultNetworkConfig() (*v1alpha1.VPCNetworkConfiguration, error) {
	vpcNetworkConfigList := &v1alpha1.VPCNetworkConfigurationList{}
	err := s.Client.List(context.Background(), vpcNetworkConfigList)
	if err != nil {
		return nil, err
	}

	for _, vpcConfigCR := range vpcNetworkConfigList.Items {
		if common.IsDefaultNetworkConfigCR(&vpcConfigCR) {
			return &vpcConfigCR, nil
		}
	}
	return nil, fmt.Errorf("failed to locate default NetworkConfig")
}

func (s *VPCService) GetVPCNetworkConfig(ncCRName string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
	vpcNetworkConfig := &v1alpha1.VPCNetworkConfiguration{}
	err := s.Client.Get(context.Background(), types.NamespacedName{Name: ncCRName}, vpcNetworkConfig)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return vpcNetworkConfig, true, err
}

// GetNamespacesByNetworkconfigName find the namespace list which is using the given network configuration
func (s *VPCService) GetNamespacesByNetworkconfigName(nc string) ([]string, error) {
	var result []string
	namespaces := &v1.NamespaceList{}
	err := s.Client.List(context.Background(), namespaces)
	if err != nil {
		log.Error(err, "Failed to list Namespaces")
		return result, err
	}
	// Resolve owners from the same list snapshot. Extra Get calls can fail or
	// observe a different owner configuration and silently lose update targets.
	var byName map[string]*v1.Namespace
	if s.NSXConfig.NetworkMigrationEnabled() {
		byName = make(map[string]*v1.Namespace, len(namespaces.Items))
		for i := range namespaces.Items {
			byName[namespaces.Items[i].Name] = &namespaces.Items[i]
		}
	}
	for _, ns := range namespaces.Items {
		source := &ns
		if s.NSXConfig.NetworkMigrationEnabled() {
			source = byName[networkconfigSourceNamespace(&ns)]
		}
		if source == nil {
			// The owner's creation/update event will reconcile its inheritors.
			continue
		}
		name, err := s.GetNetworkconfigNameFromAnnotation(source.Name, source.Annotations)
		if err != nil {
			continue
		}
		if name == nc {
			result = append(result, ns.Name)
		}
	}
	return result, nil
}

func (s *VPCService) GetVPCNetworkConfigByNamespace(ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
	ncName, err := s.GetNetworkconfigNameFromNS(context.Background(), ns)
	if err != nil {
		log.Error(err, "Failed to get NetworkConfig name for Namespace", "Namespace", ns)
		return nil, err
	}

	nc, ncExist, err := s.GetVPCNetworkConfig(ncName)
	if err != nil {
		log.Error(err, "Failed to get NetworkConfig info using NetworkConfig name", "Name", ncName)
		return nil, err
	}
	if !ncExist {
		log.Info("NetworkConfig info does not exist", "Name", ncName)
		return nil, nil
	}
	return nc, nil
}

// TBD: for now, if network config info do not contains private cidr, we consider this is
// incorrect configuration, and skip creating this VPC CR
func (s *VPCService) ValidateNetworkConfig(nc *v1alpha1.VPCNetworkConfiguration) error {
	// Skip creating VPC if NSX Project Path is invalid
	_, _, err := common.NSXProjectPathToId(nc.Spec.NSXProject)
	if err != nil {
		err = fmt.Errorf("invalid NSXProject: %s, error: %w", nc.Spec.NSXProject, err)
		log.Error(err, "Failed to parse NSXProject in NetworkConfig")
		return err
	}
	if IsPreCreatedVPC(nc) {
		// if network config is using a pre-created VPC, skip the check on PrivateIPs.
		return nil
	}
	// skip the check on PrivateIPs is TEP-less is true
	networkStack, err := s.GetNetworkStackFromNC(nc)
	if err != nil {
		log.Error(err, "Failed to get Network Stack", "VpcNetworkConfig", nc.Name)
		return err
	}
	if networkStack == v1alpha1.VLANBackedVPC {
		return nil
	}
	// skip the check on PrivateIPs if ipFamily is IPv6
	if s.NSXConfig != nil && s.NSXConfig.K8sConfig != nil && s.NSXConfig.K8sConfig.GetIPAddressType() == v1alpha1.IPAddressTypeIPv6 {
		return nil
	}
	if len(nc.Spec.PrivateIPs) != 0 {
		return nil
	}
	return fmt.Errorf("missing private cidr")
}

// InitializeVPC sync NSX resources
func InitializeVPC(service common.Service) (*VPCService, error) {
	wg := sync.WaitGroup{}
	fatalErrors := make(chan error, 2)

	VPCService := &VPCService{Service: service}
	VPCService.VpcStore = &VPCStore{ResourceStore: common.ResourceStore{
		Indexer: cache.NewIndexer(keyFunc, cache.Indexers{
			common.TagScopeNamespaceUID: vpcIndexNamespaceIDFunc,
			common.TagScopeNamespace:    vpcIndexNamespaceNameFunc,
			nsxVpcNameIndexKey:          vpcIndexVpcNameFunc,
		}),
		BindingType: model.VpcBindingType(),
	}}

	VPCService.LbsStore = &LBSStore{ResourceStore: common.ResourceStore{
		Indexer:     cache.NewIndexer(keyFunc, cache.Indexers{}),
		BindingType: model.LBServiceBindingType(),
	}}
	// Note: waitgroup.Add must be called before its consumptions.
	wg.Add(2)
	// initialize vpc store, lbs store
	go VPCService.InitializeResourceStore(&wg, fatalErrors, common.ResourceTypeVpc, nil, VPCService.VpcStore)
	go VPCService.InitializeResourceStore(&wg, fatalErrors, common.ResourceTypeLBService, nil, VPCService.LbsStore)

	wg.Wait()
	close(fatalErrors)
	for err := range fatalErrors {
		return VPCService, err
	}

	return VPCService, nil
}

func (s *VPCService) GetCurrentVPCsByNamespace(ctx context.Context, namespace string) []*model.Vpc {
	namespaceObj, sharedNamespace, err := s.resolveSharedVPCNamespace(ctx, namespace)
	if err != nil {
		log.Error(err, "Failed to get Namespace")
		return nil
	}
	if sharedNamespace == nil {
		return s.VpcStore.GetVPCsByNamespaceIDFromStore(string(namespaceObj.UID))
	}
	return s.VpcStore.GetVPCsByNamespaceIDFromStore(string(sharedNamespace.UID))
}

// GetNamespaceVPCPath returns the namespace VPC when it can be identified uniquely.
// An error causes callers to retry while the VPC is unavailable or ambiguous.
func (s *VPCService) GetNamespaceVPCPath(ctx context.Context, namespace string) (string, error) {
	config, err := s.GetVPCNetworkConfigByNamespace(namespace)
	if err != nil {
		return "", err
	}
	if config == nil {
		return "", fmt.Errorf("VPC network configuration for namespace %s is not available", namespace)
	}
	if IsPreCreatedVPC(config) {
		vpc, err := s.GetVPCFromNSXByPath(config.Spec.VPC)
		if err != nil {
			return "", err
		}
		if vpc == nil || vpc.Path == nil || *vpc.Path == "" {
			return "", fmt.Errorf("VPC for namespace %s is not available", namespace)
		}
		return *vpc.Path, nil
	}
	vpcs := s.GetCurrentVPCsByNamespace(ctx, namespace)
	if len(vpcs) != 1 || vpcs[0].Path == nil || *vpcs[0].Path == "" {
		return "", fmt.Errorf("expected one VPC with a path for namespace %s, found %d", namespace, len(vpcs))
	}
	return *vpcs[0].Path, nil
}

func (s *VPCService) GetVPCsByNamespace(namespace string) []*model.Vpc {
	return s.VpcStore.GetVPCsByNamespaceFromStore(namespace)
}

func (s *VPCService) ListVPC() []model.Vpc {
	vpcs := s.VpcStore.List()
	var vpcSet []model.Vpc
	for _, vpc := range vpcs {
		vpcSet = append(vpcSet, *vpc.(*model.Vpc))
	}
	return vpcSet
}

// DeleteVPC will try to delete VPC resource from NSX.
func (s *VPCService) DeleteVPC(path string) error {
	pathInfo, err := common.ParseVPCResourcePath(path)
	if err != nil {
		return err
	}
	vpcClient := s.NSXClient.VPCClient

	if err := vpcClient.Delete(pathInfo.OrgID, pathInfo.ProjectID, pathInfo.VPCID, common.Bool(true)); err != nil {
		err = nsxutil.TransNSXApiError(err)
		return err
	}
	lbs := s.LbsStore.GetByKey(pathInfo.VPCID)
	if lbs != nil {
		s.LbsStore.Delete(lbs)
	}

	vpc := s.VpcStore.GetByKey(pathInfo.VPCID)
	// When deleting vpc due to realization failure in VPC creation process. the VPC is created on NSX side,
	// but not insert in to VPC store, in this condition, the vpc could not be found in vpc store.
	if vpc == nil {
		log.Info("VPC not found in vpc store, skip cleaning VPC store", "VPC", pathInfo.VPCID)
		return nil
	}
	// GC and NetworkInfo reconciliation can still be reading the cached object.
	deleted := *vpc
	deleted.MarkedForDelete = &MarkedForDelete
	if err := s.VpcStore.Apply(&deleted); err != nil {
		return err
	}

	log.Info("Successfully deleted NSX VPC", "VPC", pathInfo.VPCID)
	return nil
}

func (s *VPCService) IsSharedVPCNamespaceByNS(ctx context.Context, ns string) (bool, error) {
	_, sharedNamespaceObj, err := s.resolveSharedVPCNamespace(ctx, ns)
	if err != nil {
		return false, err
	}
	if sharedNamespaceObj == nil {
		return false, nil
	}
	if sharedNamespaceObj.Name != ns {
		return true, nil
	}
	return false, err
}

func (s *VPCService) getNamespace(ctx context.Context, name string) (*v1.Namespace, error) {
	obj := &v1.Namespace{}
	if err := s.Client.Get(ctx, types.NamespacedName{Name: name}, obj); err != nil {
		log.Error(err, "Failed to fetch Namespace", "Namespace", name)
		return nil, err
	}
	return obj, nil
}

// resolveSharedVPCNamespace will resolve the Namespace relationship based on VPC sharing,
// whether a shared VPC Namespace exists.
func (s *VPCService) resolveSharedVPCNamespace(ctx context.Context, ns string) (*v1.Namespace, *v1.Namespace, error) {
	obj, err := s.getNamespace(ctx, ns)
	if err != nil {
		return nil, nil, err
	}

	annos := obj.Annotations
	// If no annotation on ns, then this is not a shared VPC ns
	if len(annos) == 0 {
		return obj, nil, nil
	}

	// If no annotation nsx.vmware.com/shared_vpc_namespace on ns, this is not a shared vpc
	nsForSharedVPCs, exist := annos[common.AnnotationSharedVPCNamespace]
	if !exist {
		return obj, nil, nil
	}
	if nsForSharedVPCs == ns {
		return nil, obj, nil
	}
	sharedNamespace, err := s.getNamespace(ctx, nsForSharedVPCs)
	if err != nil {
		// if sharedNamespace does not exist, add this case for security,
		// It shouldn't happen that a shared Namespace doesn't exist but is used as an annotation on another Namespace.
		return nil, nil, err
	}
	return nil, sharedNamespace, nil
}

func (s *VPCService) GetNetworkconfigNameFromNS(ctx context.Context, ns string) (string, error) {
	obj, err := s.getNamespace(ctx, ns)
	if err != nil {
		return "", err
	}
	if s.NSXConfig.NetworkMigrationEnabled() {
		return s.getEffectiveNetworkconfigName(ctx, obj)
	}
	return s.GetNetworkconfigNameFromAnnotation(obj.Name, obj.Annotations)
}

func (s *VPCService) getEffectiveNetworkconfigName(ctx context.Context, obj *v1.Namespace) (string, error) {
	// A namespace sharing a VPC may omit its own network configuration. In that
	// case use the owner's configuration, rather than the cluster default.
	if source := networkconfigSourceNamespace(obj); source != obj.Name {
		owner, err := s.getNamespace(ctx, source)
		if err != nil {
			return "", err
		}
		return s.GetNetworkconfigNameFromAnnotation(owner.Name, owner.Annotations)
	}
	return s.GetNetworkconfigNameFromAnnotation(obj.Name, obj.Annotations)
}

func networkconfigSourceNamespace(obj *v1.Namespace) string {
	if _, explicit := obj.Annotations[common.AnnotationVPCNetworkConfig]; !explicit {
		if shared := obj.Annotations[common.AnnotationSharedVPCNamespace]; shared != "" {
			return shared
		}
	}
	return obj.Name
}

func (s *VPCService) GetNetworkconfigNameFromAnnotation(ns string, annos map[string]string) (string, error) {
	// use default network config
	useDefault := len(annos) == 0

	ncName, exist := annos[common.AnnotationVPCNetworkConfig]
	if !exist {
		useDefault = true
	}

	if useDefault {
		nc, err := s.GetDefaultNetworkConfig()
		if err != nil {
			log.Error(err, "Can not find default NetworkConfig", "Namespace", ns)
			return "", err
		}
		return nc.Name, nil
	}
	return ncName, nil
}

func (s *VPCService) GetDefaultSNATIP(vpc model.Vpc) (string, error) {
	ruleClient := s.NSXClient.NATRuleClient
	info, err := common.ParseVPCResourcePath(*vpc.Path)
	if err != nil {
		log.Error(err, "Failed to parse VPC path to get default SNAT ip", "Path", vpc.Path)
		return "", err
	}
	var cursor *string
	// TODO: support scale scenario
	pageSize := int64(1000)
	markedForDelete := false
	results, err := ruleClient.List(info.OrgID, info.ProjectID, info.VPCID, common.DefaultSNATID, cursor, nil, &markedForDelete, nil, &pageSize, nil, nil)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to read SNAT rule list to get default SNAT ip", "VPC", vpc.Id)
		return "", err
	}

	if len(results.Results) == 0 {
		log.Info("No SNAT rule found under VPC", "VPC", vpc.Id)
		return "", nil
	}

	// if there is multiple private ip block in vpc, there will also be multiple snat rules, but they are using
	// the same snat ip, so just using the first snat rule to get snat ip.
	return *results.Results[0].TranslatedNetwork, nil
}

func (s *VPCService) GetAVISubnetInfo(vpc model.Vpc) (string, []string, error) {
	subnetsClient := s.NSXClient.SubnetsClient
	statusClient := s.NSXClient.SubnetStatusClient
	info, err := common.ParseVPCResourcePath(*vpc.Path)
	if err != nil {
		return "", nil, err
	}

	subnet, err := subnetsClient.Get(info.OrgID, info.ProjectID, info.VPCID, common.AVISubnetLBID)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to read AVI subnet", "VPC", vpc.Id)
		return "", nil, err
	}
	path := *subnet.Path

	statusList, err := statusClient.List(info.OrgID, info.ProjectID, info.VPCID, common.AVISubnetLBID)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to read AVI subnet status", "VPC", vpc.Id)
		return "", nil, err
	}

	if len(statusList.Results) == 0 {
		log.Info("AVI subnet status not found", "VPC", vpc.Id)
		return "", nil, fmt.Errorf("AVI subnet status not found for VPC %s", *vpc.Id)
	}

	var cidrs []string
	for i := range statusList.Results {
		if statusList.Results[i].NetworkAddress == nil {
			log.Info("Skipping AVI subnet status result with nil NetworkAddress", "Subnet", common.AVISubnetLBID, "index", i)
			continue
		}
		cidrs = append(cidrs, *statusList.Results[i].NetworkAddress)
	}

	if len(cidrs) == 0 {
		err := fmt.Errorf("no network address found in AVI subnet status for VPC %s", *vpc.Id)
		log.Error(err, "Subnet status does not have network address", "Subnet", common.AVISubnetLBID)
		return "", nil, err
	}

	log.Info("Read AVI subnet properties", "Path", path, "CIDRs", cidrs)
	return path, cidrs, nil
}

// GetNSXLBSNATIPsForTepLessVPC fetches the VPC service IPs for a TEP-less VPC.
// IPv4 and IPv6 allocations are fetched independently (best-effort): a Not-Found response
// for either allocation ID is silently skipped because which allocations exist depends on
// the node type (VNA vs VNS) and the IP blocks configured in the VPC connectivity profile.
// An error is returned only when both fetches yield no IP.
func (s *VPCService) GetNSXLBSNATIPsForTepLessVPC(vpcPath string) ([]string, error) {
	pathInfo, err := common.ParseVPCResourcePath(vpcPath)
	if err != nil {
		return nil, err
	}
	log.Info("Getting VPC NSX LB SNAT IPs for TEP-less VPC", "Path", vpcPath)

	var ips []string

	v4, err := s.NSXClient.IPAddressAllocationClient.Get(pathInfo.OrgID, pathInfo.ProjectID, pathInfo.VPCID, NSXLBEIPID)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		if nsxErr, ok := err.(*nsxutil.NSXApiError); !ok || nsxErr.Type() != stderrors.ErrorType_NOT_FOUND {
			log.Error(err, "Failed to get NSX LB IPv4 SNAT IP for TEP-less VPC", "VPC", pathInfo.VPCID)
			return nil, err
		}
		log.Info("NSX LB IPv4 SNAT IP allocation not found, skipping", "VPC", pathInfo.VPCID)
	} else if v4.AllocationIps != nil {
		ips = append(ips, *v4.AllocationIps)
		log.Info("Got NSX LB IPv4 SNAT IP", "VPC", pathInfo.VPCID, "IP", *v4.AllocationIps)
	}

	v6, err := s.NSXClient.IPAddressAllocationClient.Get(pathInfo.OrgID, pathInfo.ProjectID, pathInfo.VPCID, NSXLBEIPIDV6)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		if nsxErr, ok := err.(*nsxutil.NSXApiError); !ok || nsxErr.Type() != stderrors.ErrorType_NOT_FOUND {
			log.Error(err, "Failed to get NSX LB IPv6 SNAT IP for TEP-less VPC", "VPC", pathInfo.VPCID)
			return nil, err
		}
		log.Info("NSX LB IPv6 SNAT IP allocation not found, skipping", "VPC", pathInfo.VPCID)
	} else if v6.AllocationIps != nil {
		ips = append(ips, *v6.AllocationIps)
		log.Info("Got NSX LB IPv6 SNAT IP", "VPC", pathInfo.VPCID, "IP", *v6.AllocationIps)
	}

	if len(ips) == 0 {
		return nil, fmt.Errorf("no VPC service IP found for TEP-less VPC %s", pathInfo.VPCID)
	}
	return ips, nil
}

func (s *VPCService) GetNSXLBSNATIP(vpc model.Vpc, interfaceID string, tepLess bool) ([]string, error) {
	log.Info("Getting VPC NSX LB SNAT IPs", "VPC", *vpc.Id)
	if tepLess {
		return s.GetNSXLBSNATIPsForTepLessVPC(*vpc.Path)
	}
	vpcInfo, err := common.ParseVPCResourcePath(*vpc.Path)
	if err != nil {
		return nil, err
	}

	realizeService := realizestate.InitializeRealizeState(s.Service)
	realizedPath := fmt.Sprintf("/orgs/%s/projects/%s/realized-state/enforcement-points/default/vpcs/%s/%s",
		vpcInfo.OrgID, vpcInfo.ProjectID, vpcInfo.VPCID, interfaceID)
	log.Info("Getting VPC NSX LB SNAT IPs", "Path", realizedPath)
	lbIPs, err := realizeService.GetPolicyInterfaceIPs(realizedPath)
	if err != nil {
		log.Error(err, "Failed to get VPC NSX LB SNAT IPs", "VPC", *vpc.Id)
		return nil, err
	}
	log.Info("Getting VPC NSX LB SNAT IPs", "VPC", *vpc.Id, "SNATIPs", lbIPs)
	return lbIPs, nil
}

// GetVNSLBSNATIPs reads the VNS service port addresses from VPC state.
func (s *VPCService) GetVNSLBSNATIPs(vpc model.Vpc) ([]string, error) {
	if vpc.Path == nil {
		return nil, fmt.Errorf("VPC path is nil")
	}
	vpcInfo, err := common.ParseVPCResourcePath(*vpc.Path)
	if err != nil {
		return nil, err
	}
	state, err := s.NSXClient.VPCStateClient.Get(vpcInfo.OrgID, vpcInfo.ProjectID, vpcInfo.VPCID, nil, nil)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		return nil, err
	}

	var ips []string
	seenIPs := make(map[string]struct{})
	for _, cluster := range state.VnsServiceClusterStatus {
		if !containsString(cluster.ConfiguredServices, "LOAD_BALANCER") {
			continue
		}
		for _, node := range cluster.PerNodeStatus {
			for _, port := range node.ServicePorts {
				for _, cidr := range port.PortIps {
					address, _, err := net.ParseCIDR(cidr)
					if err != nil {
						return nil, fmt.Errorf("invalid VNS service port IP %q for VPC %s: %w", cidr, vpcInfo.VPCID, err)
					}
					ip := address.String()
					if _, seen := seenIPs[ip]; seen {
						continue
					}
					seenIPs[ip] = struct{}{}
					ips = append(ips, ip)
				}
			}
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("VNS LB service port IPs not found for VPC %s", vpcInfo.VPCID)
	}
	log.Info("Got VNS LB service port IPs", "VPC", vpcInfo.VPCID, "IPs", ips)
	return ips, nil
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (s *VPCService) GetVpcConnectivityProfile(nc *v1alpha1.VPCNetworkConfiguration, vpcConnectivityProfilePath string) (*model.VpcConnectivityProfile, error) {
	parts := strings.Split(vpcConnectivityProfilePath, "/")
	if len(parts) < 1 {
		return nil, fmt.Errorf("failed to check VPCConnectivityProfile(%s) length", nc.Spec.VPCConnectivityProfile)
	}
	vpcConnectivityProfileName := parts[len(parts)-1]
	org, project, err := common.NSXProjectPathToId(nc.Spec.NSXProject)
	if err != nil {
		log.Error(err, "Failed to parse NSX project in NetworkConfig", "ProjectPath", nc.Spec.NSXProject)
		return nil, err
	}
	vpcConnectivityProfile, err := s.NSXClient.VPCConnectivityProfilesClient.Get(org, project, vpcConnectivityProfileName)
	if err != nil {
		log.Error(err, "Failed to get NSX VPCConnectivityProfile object", "vpcConnectivityProfileName", vpcConnectivityProfileName)
		return nil, err
	}
	return &vpcConnectivityProfile, nil
}

/*
IsLBProviderChanged is used to judge if the lb provider is changed from day0 to day2

	The lb provider is allowed to be NoneLB in day0, and changed to AIVLB or NSXLB in day2
	return true if the lb provider is changed
*/
func (s *VPCService) IsLBProviderChanged(existingVPC *model.Vpc, lbProvider LBProvider) bool {
	if existingVPC == nil {
		return false
	}
	if lbProvider == AVILB {
		if existingVPC.LoadBalancerVpcEndpoint == nil || existingVPC.LoadBalancerVpcEndpoint.Enabled == nil ||
			!*existingVPC.LoadBalancerVpcEndpoint.Enabled {
			log.Info("Need to update AVI LoadBalancerVpcEndpoint")
			return true
		}
	}
	if lbProvider == NSXLB {
		pathInfo, _ := common.ParseVPCResourcePath(*existingVPC.Path)
		lbs := s.LbsStore.GetByKey(pathInfo.VPCID)
		if lbs == nil {
			return true
		}
	}
	return false
}

func isNamespaceReady(nsObj *v1.Namespace) bool {
	for _, cond := range nsObj.Status.Conditions {
		if cond.Type == NamespaceNetworkReady && cond.Status == v1.ConditionTrue {
			return true
		}
	}
	return false
}

func (s *VPCService) CreateOrUpdateVPC(ctx context.Context, obj *v1alpha1.NetworkInfo, nc *v1alpha1.VPCNetworkConfiguration, lbProvider LBProvider, serviceClusterReady bool, restoreMode bool) (*model.Vpc, error) {
	// parse project path in NetworkConfig
	org, project, err := common.NSXProjectPathToId(nc.Spec.NSXProject)
	if err != nil {
		log.Error(err, "Failed to parse NSX project in NetworkConfig", "ProjectPath", nc.Spec.NSXProject)
		return nil, err
	}
	// check from VPC store if VPC already exist
	ns := obj.Namespace
	nsObj := &v1.Namespace{}
	// get Namespace
	if err := s.Client.Get(ctx, types.NamespacedName{Name: obj.Namespace}, nsObj); err != nil {
		log.Error(err, "Unable to fetch Namespace", "Name", obj.Namespace)
		return nil, err
	}

	// Return pre-created VPC resource if it is used in the VPCNetworkConfiguration
	if nc != nil && IsPreCreatedVPC(nc) {
		preVPC, err := s.GetVPCFromNSXByPath(nc.Spec.VPC)
		if err != nil {
			log.Error(err, "Failed to get existing VPC from NSX", "vpcPath", nc.Spec.VPC)
			return nil, err
		}
		return preVPC, nil
	}

	// check if this namespace vpc share from others, if yes
	// then check if the shared vpc created or not, if yes
	// then directly return this vpc, if not, requeue
	isShared, err := s.IsSharedVPCNamespaceByNS(ctx, ns)
	if err != nil {
		return nil, err
	}

	existingVPC := s.GetCurrentVPCsByNamespace(ctx, ns)
	updateVpc := len(existingVPC) != 0
	if updateVpc && isShared { // We now consider only one VPC for one namespace
		log.Info("The shared VPC already exist", "Namespace", ns)
		return existingVPC[0], nil
	} else if isShared {
		return nil, fmt.Errorf("the shared VPC is not created yet, Namespace %s", ns)
	}

	// if all private ip blocks are created, then create nsx vpc resource.
	var nsxVPC *model.Vpc
	if updateVpc {
		log.Info("VPC already exist on NSX, updating NSX VPC object", "VPC", existingVPC[0].Id, "Name", existingVPC[0].DisplayName)
		nsxVPC = existingVPC[0]
	} else {
		log.Info("VPC does not exist on NSX, creating VPC", "VPC", obj.Name)
	}

	lbProviderChanged := s.IsLBProviderChanged(nsxVPC, lbProvider)
	createdVpc, err := s.buildNSXVPC(obj, nsObj, *nc, s.NSXConfig.Cluster, nsxVPC, lbProvider == AVILB, lbProviderChanged, serviceClusterReady)
	if err != nil {
		log.Error(err, "Failed to build NSX VPC object")
		return nil, err
	}

	// build NSX LBS
	var createdLBS *model.LBService
	if lbProvider == NSXLB {
		lbsSize := s.NSXConfig.NsxConfig.GetNSXLBSize()
		vpcPath := fmt.Sprintf(common.VPCKey, org, project, nc.Name)
		var relaxScaleValidation *bool
		if s.NSXConfig.NsxConfig.RelaxNSXLBScaleValication {
			relaxScaleValidation = common.Bool(true)
		}
		createdLBS, _ = buildNSXLBS(obj, nsObj, s.NSXConfig.Cluster, lbsSize, vpcPath, relaxScaleValidation)
	}
	// In tepless (VLANBackedVPC) restore mode with NSX LB, pin the previously allocated LB service IPs
	// (IPv4 and/or IPv6) by embedding VpcIpAddressAllocation children in the HAPI payload before the LBS.
	var lbServiceIPAllocs []*model.VpcIpAddressAllocation
	if restoreMode {
		lbServiceIPAllocs, err = s.buildLBServiceIPAllocsForRestore(obj, nc, lbProvider)
		if err != nil {
			return nil, err
		}
	}
	// build HAPI request
	createdAttachment, _ := buildVpcAttachment(obj, nsObj, s.NSXConfig.Cluster, nc.Spec.VPCConnectivityProfile, restoreMode)

	// if there is no change in public cidr and private cidr, build partial vpc will return nil
	if createdVpc == nil {
		log.Info("No VPC changes detect, skip create/update process")
		// If operator restarts between Vpc is created and Vpc realizedstate check,
		// unrealized Vpc will be saved to the store after full sync
		// Recheck the realizedstate if the Namespace CR is not ready.
		if !isNamespaceReady(nsObj) {
			// Check VPC realization state
			if err := s.checkVPCRealizationState(existingVPC[0], *existingVPC[0].Path); err != nil {
				return nil, err
			}
			// Check LBS realization
			if err := s.checkLBSRealization(createdLBS, existingVPC[0], nc, *existingVPC[0].Path); err != nil {
				return nil, err
			}
			// Check VpcAttachment realization
			if err := s.checkVpcAttachmentRealization(createdAttachment, existingVPC[0], nc, *existingVPC[0].Path); err != nil {
				return nil, err
			}
		}
		return existingVPC[0], nil
	}

	orgRoot, err := s.WrapHierarchyVPC(org, project, createdVpc, lbServiceIPAllocs, createdLBS, createdAttachment)
	if err != nil {
		log.Error(err, "Failed to build HAPI request")
		return nil, err
	}

	if err := s.createNSXVPC(createdVpc, nc, orgRoot); err != nil {
		return nil, err
	}

	// get the created vpc from nsx, it contains the path of the resources
	newVpc, err := s.NSXClient.VPCClient.Get(org, project, *createdVpc.Id)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		// failed to read, but already created, we consider this scenario as success, but store may not sync with nsx
		log.Error(err, "Failed to read VPC object after creating or updating", "VPC", createdVpc.Id)
		return nil, err
	}

	// Check VPC realization state
	if err := s.checkVPCRealizationState(createdVpc, *newVpc.Path); err != nil {
		return nil, err
	}

	if err := s.VpcStore.Add(&newVpc); err != nil {
		return nil, err
	}

	// Check LBS realization
	if err := s.checkLBSRealization(createdLBS, createdVpc, nc, *newVpc.Path); err != nil {
		return nil, err
	}

	// Check VpcAttachment realization
	if err := s.checkVpcAttachmentRealization(createdAttachment, createdVpc, nc, *newVpc.Path); err != nil {
		return nil, err
	}

	return &newVpc, nil
}

func (s *VPCService) createNSXVPC(createdVpc *model.Vpc, nc *v1alpha1.VPCNetworkConfiguration, orgRoot *model.OrgRoot) error {
	log.Info("Creating NSX VPC", "VPC", *createdVpc.Id)
	org, project, err := common.NSXProjectPathToId(nc.Spec.NSXProject)
	if err != nil {
		log.Error(err, "Failed to parse NSX project in NetworkConfig", "ProjectPath", nc.Spec.NSXProject)
		return err
	}
	err = s.NSXClient.OrgRootClient.Patch(*orgRoot, &EnforceRevisionCheckParam)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to create VPC", "Project", project, "VPC", createdVpc.DisplayName)
		// TODO: this seems to be a nsx bug, in some case, even if nsx returns failed but the object is still created.
		log.Info("Failed to read VPC although VPC creation", "VPC", *createdVpc.Id)
		failedVpc, rErr := s.NSXClient.VPCClient.Get(org, project, *createdVpc.Id)
		rErr = nsxutil.TransNSXApiError(rErr)
		if rErr != nil {
			// failed to read, but already created, we consider this scenario as success, but store may not sync with nsx
			log.Info("Confirmed VPC is not created", "VPC", createdVpc.Id)
			return err
		} else {
			// vpc created anyway, in this case, we consider this vpc is created successfully and continue to realize process
			log.Info("VPC created although NSX return error, continue to check realization", "VPC", *failedVpc.Id)
		}
	}
	return nil
}

func (s *VPCService) checkVPCRealizationState(createdVpc *model.Vpc, newVpcPath string) error {
	log.Trace("Check VPC realization state", "VPC", *createdVpc.Id)
	realizeService := realizestate.InitializeRealizeState(s.Service)
	if err := realizeService.CheckRealizeState(util.NSXTRealizeRetry, newVpcPath, []string{common.GatewayInterfaceId}); err != nil {
		log.Error(err, "Failed to check VPC realization state", "VPC", *createdVpc.Id)
		if nsxutil.IsRealizeStateError(err) {
			log.Error(err, "The created VPC is in error realization state, cleaning the resource", "VPC", *createdVpc.Id)
			// delete the nsx vpc object and re-create it in the next loop
			if err := s.DeleteVPC(newVpcPath); err != nil {
				log.Error(err, "Cleanup VPC failed", "VPC", *createdVpc.Id)
				return err
			}
		}
		return err
	}
	return nil
}

// buildLBServiceIPAllocsForRestore returns the VpcIpAddressAllocation(s) to embed in the VPC HAPI payload
// during restore for tepless (VLANBackedVPC) NSX LB VPCs. Returns nil for non-NSXLB or non-VLANBackedVPC.
//
// IP source priority:
//  1. LoadBalancerBackendIPs — carries both IPv4 and IPv6 for dual-stack VPCs.
//  2. LoadBalancerIPAddresses — fallback for older NetworkInfo CRs that pre-date LoadBalancerBackendIPs.
//
// Returns an error if the VPC qualifies (VLANBackedVPC + NSXLB) but no usable IP is found.
func (s *VPCService) buildLBServiceIPAllocsForRestore(obj *v1alpha1.NetworkInfo, nc *v1alpha1.VPCNetworkConfiguration, lbProvider LBProvider) ([]*model.VpcIpAddressAllocation, error) {
	if lbProvider != NSXLB {
		return nil, nil
	}
	networkStack, err := s.GetNetworkStackFromNC(nc)
	if err != nil {
		return nil, err
	}
	if networkStack != v1alpha1.VLANBackedVPC {
		return nil, nil
	}
	if len(obj.VPCs) == 0 {
		return nil, fmt.Errorf("cannot restore LB service IP allocations for tepless VPC: no VPC state in NetworkInfo %s", obj.Name)
	}

	var ipv4IP, ipv6IP string

	// Prefer LoadBalancerBackendIPs which carries both IPv4 and IPv6 for dual-stack VPCs.
	for _, ip := range obj.VPCs[0].LoadBalancerBackendIPs {
		if util.IsIPv6(ip) {
			if ipv6IP == "" {
				ipv6IP = ip
			}
		} else {
			if ipv4IP == "" {
				ipv4IP = ip
			}
		}
	}

	// Fallback: use LoadBalancerIPAddresses for NetworkInfo CRs created before LoadBalancerBackendIPs existed.
	if ipv4IP == "" && ipv6IP == "" {
		primary := obj.VPCs[0].LoadBalancerIPAddresses
		if len(primary) == 0 {
			return nil, fmt.Errorf("cannot restore LB service IP allocations for tepless VPC: LoadBalancerIPAddresses is not set in NetworkInfo %s", obj.Name)
		}
		if util.IsIPv6(primary) {
			ipv6IP = primary
		} else {
			ipv4IP = primary
		}
	}

	var allocs []*model.VpcIpAddressAllocation
	if ipv4IP != "" {
		log.Debug("Restoring IPv4 LB service IP allocation for tepless VPC", "IP", ipv4IP, "NetworkInfo", obj.Name)
		allocs = append(allocs, buildNSXLBServiceIPAllocation(ipv4IP))
	}
	if ipv6IP != "" {
		log.Debug("Restoring IPv6 LB service IP allocation for tepless VPC", "IP", ipv6IP, "NetworkInfo", obj.Name)
		allocs = append(allocs, buildNSXLBServiceIPv6Allocation(ipv6IP))
	}
	return allocs, nil
}

func (s *VPCService) checkLBSRealization(createdLBS *model.LBService, createdVpc *model.Vpc, nc *v1alpha1.VPCNetworkConfiguration, newVpcPath string) error {
	if createdLBS == nil {
		return nil
	}
	org, project, err := common.NSXProjectPathToId(nc.Spec.NSXProject)
	if err != nil {
		log.Error(err, "Failed to parse NSX project in NetworkConfig", "ProjectPath", nc.Spec.NSXProject)
		return err
	}
	newLBS, err := s.NSXClient.VPCLBSClient.Get(org, project, *createdVpc.Id, *createdLBS.Id)
	if err != nil || newLBS.ConnectivityPath == nil {
		log.Error(err, "Failed to read LBS object after creating or updating", "LBS", createdLBS.Id)
		if err == nil {
			err = fmt.Errorf("ConnectivityPath in LBS is empty")
		}
		return err
	}
	s.LbsStore.Add(&newLBS)

	log.Trace("Check LBS realization state", "LBS", *createdLBS.Id)
	realizeService := realizestate.InitializeRealizeState(s.Service)
	if err = realizeService.CheckRealizeState(util.NSXTRealizeRetry, *newLBS.Path, []string{}); err != nil {
		log.Error(err, "Failed to check LBS realization state", "LBS", *createdLBS.Id)
		if nsxutil.IsRealizeStateError(err) {
			log.Error(err, "The created LBS is in error realization state, cleaning the resource", "LBS", *createdLBS.Id)
			// delete the nsx vpc object and re-create it in the next loop
			if err := s.DeleteVPC(newVpcPath); err != nil {
				log.Error(err, "Cleanup VPC failed", "VPC", *createdVpc.Id)
				return err
			}
		}
		return err
	}
	return nil
}

func (s *VPCService) checkVpcAttachmentRealization(createdAttachment *model.VpcAttachment, createdVpc *model.Vpc, nc *v1alpha1.VPCNetworkConfiguration, newVpcPath string) error {
	if createdAttachment == nil {
		return nil
	}
	org, project, err := common.NSXProjectPathToId(nc.Spec.NSXProject)
	if err != nil {
		log.Error(err, "Failed to parse NSX project in NetworkConfig", "ProjectPath", nc.Spec.NSXProject)
		return err
	}
	newAttachment, err := s.NSXClient.VpcAttachmentClient.Get(org, project, *createdVpc.Id, *createdAttachment.Id)
	if err != nil || newAttachment.VpcConnectivityProfile == nil {
		log.Error(err, "Failed to read VPC attachment object after creating or updating", "VpcAttachment", createdAttachment.Id)
		if err == nil {
			err = fmt.Errorf("VpcConnectivityProfile in VPCAttachment is empty")
		}
		return err
	}
	log.Trace("Check VPC attachment realization state", "VpcAttachment", *createdAttachment.Id)
	realizeService := realizestate.InitializeRealizeState(s.Service)
	if err = realizeService.CheckRealizeState(util.NSXTRealizeRetry, *newAttachment.Path, []string{}); err != nil {
		log.Error(err, "Failed to check VPC attachment realization state", "VpcAttachment", *createdAttachment.Id)
		if nsxutil.IsRealizeStateError(err) {
			log.Error(err, "The created VPC attachment is in error realization state, cleaning the resource", "VpcAttachment", *createdAttachment.Id)
			// delete the nsx vpc object and re-create it in the next loop
			if err := s.DeleteVPC(newVpcPath); err != nil {
				log.Error(err, "Cleanup VPC failed", "VPC", *createdVpc.Id)
				return err
			}
		}
		return err
	}
	return nil
}

func (s *VPCService) GetConnectionTypeFromConnectionPath(connectionPath string) (string, error) {
	/* examples of connection_path:
	   /infra/distributed-vlan-connections/gateway-101
	   /infra/distributed-vxlan-connections/dvxlan-101
	   /infra/gateway-connections/tenant-1
	*/
	parts := strings.Split(connectionPath, "/")
	if len(parts) != 4 || parts[1] != "infra" {
		return "", fmt.Errorf("unexpected connectionPath %s", connectionPath)
	}
	return parts[2], nil
}

func (s *VPCService) GetVpcConnectivityProfilePathByVpcPath(vpcPath string) (string, error) {
	// TODO, if needs to add a cache for it
	VPCResourceInfo, err := common.ParseVPCResourcePath(vpcPath)
	if err != nil {
		log.Error(err, "Failed to parse VPC path", "VPC Path", vpcPath)
		return "", err
	}
	// pre created VPC may have more than one attachment, list all the attachment and select the first one
	vpcAttachmentsListResult, err := s.NSXClient.VpcAttachmentClient.List(VPCResourceInfo.OrgID, VPCResourceInfo.ProjectID, VPCResourceInfo.VPCID, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		log.Error(err, "Failed to list VPC attachment", "VPC Path", vpcPath)
		return "", err
	}
	vpcAttachments := vpcAttachmentsListResult.Results
	if len(vpcAttachments) > 0 {
		log.Debug("Found VPC attachment", "VPC Path", vpcPath, "VPC connectivity profile", vpcAttachments[0].VpcConnectivityProfile)
		return *vpcAttachments[0].VpcConnectivityProfile, nil
	} else {
		log.Debug("No VPC attachment", "VPC Path", vpcPath)
		return "", nil
	}
}

func (s *VPCService) GetNetworkStackFromTGW(profile *model.VpcConnectivityProfile) (v1alpha1.NetworkStackType, error) {
	networkStack := v1alpha1.FullStackVPC
	if profile == nil || profile.ParentPath == nil {
		err := fmt.Errorf("profile or its parent path is nil")
		log.Error(err, "Failed to parse NSX project in VpcConnectivityProfile")
		return networkStack, err
	}
	if profile.TransitGatewayPath == nil {
		err := fmt.Errorf("profile.TransitGatewayPath is nil")
		log.Error(err, "Failed to parse NSX project in VpcConnectivityProfile")
		return networkStack, err
	}
	org, project, err := common.NSXProjectPathToId(*profile.TransitGatewayPath)
	if err != nil {
		log.Error(err, "Failed to parse NSX project in VpcConnectivityProfile", "ProjectPath", *profile.TransitGatewayPath)
		return networkStack, err
	}
	transitGatewayPath := *profile.TransitGatewayPath
	parts := strings.Split(transitGatewayPath, "/")
	transitGatewayId := parts[len(parts)-1]
	state, err := s.NSXClient.TransitGatewayStateClient.Get(org, project, transitGatewayId, nil, nil)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		return networkStack, err
	}

	if state.NetworkStack != nil {
		switch *state.NetworkStack {
		case model.TransitGatewayState_NETWORK_STACK_FULL_STACK_VPC:
			networkStack = v1alpha1.FullStackVPC
		case model.TransitGatewayState_NETWORK_STACK_VLAN_BACKED_VPC:
			networkStack = v1alpha1.VLANBackedVPC
		}
	}
	return networkStack, nil
}

// GetNetworkStackFromNC checks the transit gateway state to determine the network stack type.
func (s *VPCService) GetNetworkStackFromNC(nc *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
	if !s.NSXClient.NSXCheckVersion(nsx.VTEPLessMode) {
		return v1alpha1.FullStackVPC, nil
	}
	if IsPreCreatedVPC(nc) {
		return s.GetNetworkStackFromVPCPath(nc.Spec.VPC)
	}
	profile, err := s.GetVpcConnectivityProfile(nc, nc.Spec.VPCConnectivityProfile)
	if err != nil {
		log.Error(err, "Failed to get VPCConnectivityProfile", "path", nc.Spec.VPCConnectivityProfile)
		return v1alpha1.FullStackVPC, err
	}
	return s.GetNetworkStackFromTGW(profile)
}

func (s *VPCService) ValidateConnectionStatus(nc *v1alpha1.VPCNetworkConfiguration, profilePath string, allowWithoutServiceGateway bool) (*common.VPCConnectionStatus, error) {
	if !allowWithoutServiceGateway {
		return s.validateConnectionStatus(nc, profilePath, false)
	}
	// Cache distributed connection readiness for AVI VLAN-backed VPCs to avoid repeated NSX queries.
	if _, ok := s.distributedConnectionReadyCache.Load(profilePath); ok {
		status := newVPCConnectionStatus()
		status.DistributedConnectionReady = true
		return status, nil
	}
	return s.validateConnectionStatus(nc, profilePath, true)
}

func newVPCConnectionStatus() *common.VPCConnectionStatus {
	return &common.VPCConnectionStatus{
		GatewayConnectionReason: common.ReasonGatewayConnectionNotSet,
		ServiceClusterReason:    common.ReasonServiceClusterNotSet,
	}
}

func (s *VPCService) validateConnectionStatus(nc *v1alpha1.VPCNetworkConfiguration, profilePath string, allowWithoutServiceGateway bool) (*common.VPCConnectionStatus, error) {
	org, projectID, err := common.NSXProjectPathToId(nc.Spec.NSXProject)
	if err != nil {
		log.Error(err, "Failed to parse NSX project in NetworkConfig", "ProjectPath", nc.Spec.NSXProject)
		return nil, err
	}

	status := newVPCConnectionStatus()

	profile, err := s.GetVpcConnectivityProfile(nc, profilePath)
	if err != nil {
		log.Error(err, "Failed to get VPCConnectivityProfile", "path", profilePath)
		return nil, err
	}

	// Gateway and service-cluster readiness retain the ServiceGateway requirement.
	// Distributed connection readiness is checked independently for VLAN-backed AVI VPCs.
	serviceGatewayEnabled := IsServiceGatewayEnabled(profile)
	profileHasClusterPaths := serviceGatewayEnabled && len(profile.ServiceGateway.EdgeClusterPaths) > 0
	if !serviceGatewayEnabled && !allowWithoutServiceGateway {
		return status, nil
	}
	if profile.TransitGatewayPath == nil || *profile.TransitGatewayPath == "" {
		// An explicit cluster binding or a distributed-only check requires TGW attachments.
		if profileHasClusterPaths || allowWithoutServiceGateway {
			return status, fmt.Errorf("VPC connectivity profile has no TransitGatewayPath")
		}
		// Without a cluster binding or a TGW, readiness is still pending.
		return status, nil
	}
	// For DTGW, distributed-vlan-connection will be set in TGW connection.
	// For CTGW, gateway-connection will be set in TGW connection.
	markedForDelete := false
	transitGatewayPath := *profile.TransitGatewayPath
	parts := strings.Split(transitGatewayPath, "/")
	transitGatewayId := parts[len(parts)-1]
	res, err := s.NSXClient.TransitGatewayAttachmentClient.List(org, projectID, transitGatewayId, nil, nil, &markedForDelete, nil, nil, nil, nil)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		return status, err
	}
	hasGatewayConnection := false
	for _, attachment := range res.Results {
		if attachment.ConnectionPath == nil {
			return status, fmt.Errorf("transit gateway attachment has no ConnectionPath")
		}
		connectionType, err := s.GetConnectionTypeFromConnectionPath(*attachment.ConnectionPath)
		if err != nil {
			return status, err
		}
		switch connectionType {
		case TypeGatewayConnection:
			hasGatewayConnection = true
			if profileHasClusterPaths {
				status.GatewayConnectionReady = true
				status.GatewayConnectionReason = ""
			}
		case TypeDistributedVlanConnection, TypeDistributedVXlanConnection:
			status.DistributedConnectionReady = true
			if profileHasClusterPaths {
				status.ServiceClusterReady = true
				status.ServiceClusterReason = ""
			}
		}
	}
	// Project VNS bindings can back a distributed gateway. A centralized
	// gateway requires an Edge cluster configured in its profile.
	if !allowWithoutServiceGateway && serviceGatewayEnabled && !profileHasClusterPaths &&
		status.DistributedConnectionReady && !hasGatewayConnection {
		paths, err := s.getClusterPaths(org, projectID, profile)
		if err != nil {
			return status, err
		}
		if len(paths) > 0 {
			status.ServiceClusterReady = true
			status.ServiceClusterReason = ""
		}
	}
	if allowWithoutServiceGateway && !profileHasClusterPaths && status.DistributedConnectionReady {
		s.distributedConnectionReadyCache.Store(profilePath, true)
	}
	return status, nil
}

func (s *VPCService) getClusterPaths(org, projectID string, profile *model.VpcConnectivityProfile) ([]string, error) {
	if profile == nil || !IsServiceGatewayEnabled(profile) {
		return nil, nil
	}
	if len(profile.ServiceGateway.EdgeClusterPaths) > 0 {
		return profile.ServiceGateway.EdgeClusterPaths, nil
	}

	project, err := s.NSXClient.ProjectClient.Get(org, projectID, nil)
	if err != nil {
		err = nsxutil.TransNSXApiError(err)
		return nil, fmt.Errorf("failed to get NSX Project %s/%s for service cluster binding: %w", org, projectID, err)
	}
	return getProjectVNSClusterPaths(project), nil
}

func getProjectVNSClusterPaths(project model.Project) []string {
	var paths []string
	for _, siteInfo := range project.SiteInfos {
		for _, path := range siteInfo.EdgeClusterPaths {
			if strings.Contains(path, "/virtual-network-service-clusters/") {
				paths = append(paths, path)
			}
		}
	}
	return paths
}

func (s *VPCService) ListVPCInfo(ns string) []common.VPCResourceInfo {
	var VPCInfoList []common.VPCResourceInfo
	nc, err := s.GetVPCNetworkConfigByNamespace(ns)
	if err != nil {
		log.Error(err, "Failed to Get NetworkConfig by Namespace", "Namespace", ns)
		return VPCInfoList
	}
	// Return the pre-created VPC resource info if it is set in VPCNetworkConfiguration.
	if nc != nil && IsPreCreatedVPC(nc) {
		vpcResourceInfo, err := common.ParseVPCResourcePath(nc.Spec.VPC)
		if err != nil {
			log.Error(err, "Failed to get VPC info from VPC path", "VPCPath", nc.Spec.VPC)
		} else {
			VPCInfoList = append(VPCInfoList, vpcResourceInfo)
		}
		return VPCInfoList
	}

	// List VPCs from local store.
	vpcs := s.GetCurrentVPCsByNamespace(context.Background(), ns)
	log.Info("Got VPCs by Namespace from store", "Namespace", ns, "VPCCount", len(vpcs))
	for _, v := range vpcs {
		vpcResourceInfo, err := common.ParseVPCResourcePath(*v.Path)
		if err != nil {
			log.Error(err, "Failed to get VPC info from VPC path", "VPCPath", *v.Path)
		}
		vpcResourceInfo.PrivateIps = v.PrivateIps
		VPCInfoList = append(VPCInfoList, vpcResourceInfo)
	}
	return VPCInfoList
}

func (s *VPCService) GetDefaultNSXLBSPathByVPC(vpcID string) string {
	vpcLBS := s.LbsStore.GetByKey(vpcID)
	if vpcLBS == nil {
		return ""
	}
	return *vpcLBS.Path
}

func (s *VPCService) GetVpcConnectivityProfileWithRetry(nc *v1alpha1.VPCNetworkConfiguration) (*model.VpcConnectivityProfile, error) {
	isRetryableError := func(err error) bool {
		if err == nil {
			return false
		}
		_, errorType := nsxutil.DumpAPIError(err)
		return errorType != nil && (*errorType == stderrors.ErrorType_SERVICE_UNAVAILABLE || *errorType == stderrors.ErrorType_TIMED_OUT)
	}

	var vpcConnectivityProfile *model.VpcConnectivityProfile
	if err := retry.OnError(retry.DefaultBackoff, isRetryableError, func() error {
		var getErr error
		vpcConnectivityProfile, getErr = s.GetVpcConnectivityProfile(nc, nc.Spec.VPCConnectivityProfile)
		if getErr != nil {
			return getErr
		}
		log.Debug("VPC connectivity profile retrieved", "profile", *vpcConnectivityProfile)
		return nil
	}); err != nil {
		log.Error(err, "Failed to retrieve VPC connectivity profile", "profile", nc.Spec.VPCConnectivityProfile)
		return nil, err
	}
	return vpcConnectivityProfile, nil
}

func GetAlbEndpoint(cluster *nsx.Cluster) error {
	_, err := cluster.HttpGet(albEndpointPath)
	return err
}

func IsServiceGatewayEnabled(vpcConnectivityProfile *model.VpcConnectivityProfile) bool {
	if vpcConnectivityProfile.ServiceGateway == nil || vpcConnectivityProfile.ServiceGateway.Enable == nil {
		return false
	}
	return *vpcConnectivityProfile.ServiceGateway.Enable
}

func IsEnableAutoSNAT(vpcConnectivityProfile *model.VpcConnectivityProfile) bool {
	if !IsServiceGatewayEnabled(vpcConnectivityProfile) {
		return false
	}
	if vpcConnectivityProfile.ServiceGateway.NatConfig == nil || vpcConnectivityProfile.ServiceGateway.NatConfig.EnableDefaultSnat == nil {
		return false
	}
	return *vpcConnectivityProfile.ServiceGateway.NatConfig.EnableDefaultSnat
}

// IsVNAMode reports whether all ServiceGateway.EdgeClusterPaths are VNA cluster paths
// (/infra/sites/.../virtual-network-appliance-clusters/...).
// Returns (false, error) when profile or ServiceGateway is nil, or when EdgeClusterPaths
// is empty — VNA mode cannot yet be determined; callers should not set LBCapability and
// should retry.
func IsVNAMode(profile *model.VpcConnectivityProfile) (bool, error) {
	if profile == nil || profile.ServiceGateway == nil {
		return false, fmt.Errorf("VPC connectivity profile or ServiceGateway is nil, cannot determine VNA mode")
	}
	if len(profile.ServiceGateway.EdgeClusterPaths) == 0 {
		return false, fmt.Errorf("VPC connectivity profile has no EdgeClusterPaths, cannot determine VNA mode")
	}
	for _, p := range profile.ServiceGateway.EdgeClusterPaths {
		if !strings.Contains(p, "/virtual-network-appliance-clusters/") {
			return false, nil
		}
	}
	return true, nil
}

func (s *VPCService) GetLBProvider() (LBProvider, error) {
	lbProviderMutex.Lock()
	defer lbProviderMutex.Unlock()

	if globalLbProvider != NoneLB {
		log.Debug("LB provider", "current provider", globalLbProvider)
		return globalLbProvider, nil
	}

	ncName := common.SystemVPCNetworkConfigurationName
	netConfig, found, err := s.GetVPCNetworkConfig(ncName)
	if err != nil {
		return NoneLB, err
	}
	if !found {
		log.Info("Get LB provider", "No system NetworkConfig found", ncName)
		return NoneLB, nil
	}
	if hasAVILBSubnetPath(netConfig) {
		globalLbProvider = AVILB
		log.Info("Get LB provider from system VPCNetworkConfiguration status", "provider", globalLbProvider)
		return globalLbProvider, nil
	}

	vpcConnectivityProfile, err := s.GetVpcConnectivityProfileWithRetry(netConfig)
	if err != nil {
		return NoneLB, err
	}

	// NSX LB can work when Service gateway is enabled
	serviceGatewayEnable := IsServiceGatewayEnabled(vpcConnectivityProfile)
	provider, err := s.getLBProvider(serviceGatewayEnable)
	if err != nil {
		log.Error(err, "Failed to determine LB provider")
		return NoneLB, err
	}
	globalLbProvider = provider
	log.Info("Get LB provider", "provider", globalLbProvider)
	return globalLbProvider, nil
}

// hasAVILBSubnetPath reports whether the system VPCNetworkConfiguration has
// a populated AVI LB subnet path.
func hasAVILBSubnetPath(networkConfig *v1alpha1.VPCNetworkConfiguration) bool {
	for _, vpcInfo := range networkConfig.Status.VPCs {
		if vpcInfo.AVISESubnetPath != "" {
			log.Info("Using AVI LB because the system VPC has an AVI LB subnet path", "networkConfig", networkConfig.Name)
			return true
		}
	}
	return false
}

func (s *VPCService) checkALBEndpoint() (bool, error) {
	probeErr := GetAlbEndpoint(s.NSXClient.Cluster)
	if probeErr == nil {
		return true, nil
	}

	// HTTP 404 indicates the ALB endpoint is absent. However, if NSX status is DOWN,
	// the 404 may be from an unready gateway or transient state; recheck once healthy.
	if errors.Is(probeErr, nsxutil.HttpNotFoundError) {
		if s.NSXClient.Cluster.Health() == nsx.RED {
			return false, fmt.Errorf("NSX cluster status is DOWN, will recheck ALB endpoint once healthy")
		}
		return false, nil
	}

	// All other errors (TCP timeouts, TLS handshakes, HTTP 5xx, connection resets)
	// are treated as transient failures. Return error to trigger controller requeue.
	return false, probeErr
}

func (s *VPCService) getLBProvider(edgeEnable bool) (LBProvider, error) {
	useAVI := s.Service.NSXConfig.UseAVILoadBalancer
	lbsCount := len(s.LbsStore.List())
	log.Info("Checking LB provider", "useAVI", useAVI, "lbsCount", lbsCount,
		"serviceGatewayEnabled", edgeEnable)

	if useAVI && lbsCount == 0 {
		albEndpointFound, err := s.checkALBEndpoint()
		if err != nil {
			return NoneLB, err
		}
		if albEndpointFound {
			return AVILB, nil
		}
	}
	if edgeEnable {
		return NSXLB, nil
	}
	return NoneLB, nil
}

func (s *VPCService) GetNetworkStackFromVPCPath(vpcPath string) (v1alpha1.NetworkStackType, error) {
	networkStack := v1alpha1.FullStackVPC
	vpcResInfo, err := common.ParseVPCResourcePath(vpcPath)
	if err != nil {
		log.Error(err, "Failed to parse VPCResourceInfo from the given VPC path", "VPC", vpcPath)
		return networkStack, err
	}
	vpcState, err := s.NSXClient.VPCStateClient.Get(vpcResInfo.OrgID, vpcResInfo.ProjectID, vpcResInfo.VPCID, nil, nil)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to read VPC object from NSX", "VPC", vpcPath)
		return networkStack, err
	}
	if vpcState.NetworkStack != nil {
		switch *vpcState.NetworkStack {
		case model.TransitGatewayState_NETWORK_STACK_FULL_STACK_VPC:
			networkStack = v1alpha1.FullStackVPC
		case model.TransitGatewayState_NETWORK_STACK_VLAN_BACKED_VPC:
			networkStack = v1alpha1.VLANBackedVPC
		}
	}
	return networkStack, nil
}

func (s *VPCService) GetVPCFromNSXByPath(vpcPath string) (*model.Vpc, error) {
	vpcResInfo, err := common.ParseVPCResourcePath(vpcPath)
	if err != nil {
		log.Error(err, "Failed to parse VPCResourceInfo from the given VPC path", "VPC", vpcPath)
		return nil, err
	}
	vpc, err := s.NSXClient.VPCClient.Get(vpcResInfo.OrgID, vpcResInfo.ProjectID, vpcResInfo.VPCID)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to read VPC object from NSX", "VPC", vpcPath)
		return nil, err
	}

	return &vpc, nil
}

// IsRADeactivatedByVPCPath determines whether IPv6 Router Advertisement is deactivated for the
// VPC that owns the given NSX path (a VPC path or any path nested under a VPC, e.g. a Subnet
// path). It resolves the VPC's VpcServiceProfile, finds the referenced Ipv6NdraProfile, and
// checks its RaMode. If no VpcServiceProfile or no Ipv6NdraProfile is configured, RA is
// considered deactivated: NSX does not push any ra_config to the dataplane in that case, so no
// Router Advertisements are actually sent on the wire, which is dataplane-equivalent to an
// explicit ra_mode of DISABLED. Not cached: an admin can change VPC RA config at any time, and a
// stale positive would silently mislead every SubnetPort in the VPC until the operator restarts.
func (s *VPCService) IsRADeactivatedByVPCPath(vpcPath string) (bool, error) {
	raDeactivated, _, err := s.GetSubnetPortVPCConfigByVPCPath(vpcPath)
	return raDeactivated, err
}

// GetSubnetPortVPCConfigByVPCPath reads the VPC service profile once and returns
// the RA behavior and DNS resolver IPs used for a SubnetPort's network status.
func (s *VPCService) GetSubnetPortVPCConfigByVPCPath(vpcPath string) (bool, []string, error) {
	vpcResInfo, err := common.ParseVPCResourcePath(vpcPath)
	if err != nil {
		log.Error(err, "Failed to parse VPCResourceInfo from the given VPC path", "VPC", vpcPath)
		return false, nil, err
	}
	return s.resolveSubnetPortVPCConfig(vpcResInfo)
}

// resolveSubnetPortVPCConfig fetches the current profile instead of caching it:
// an administrator can update DNS resolver IPs and RA settings at any time.
func (s *VPCService) resolveSubnetPortVPCConfig(vpcResInfo common.VPCResourceInfo) (bool, []string, error) {
	vpc, err := s.NSXClient.VPCClient.Get(vpcResInfo.OrgID, vpcResInfo.ProjectID, vpcResInfo.VPCID)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to read VPC object from NSX", "VPC", vpcResInfo.GetVPCPath())
		return false, nil, err
	}
	if vpc.VpcServiceProfile == nil || *vpc.VpcServiceProfile == "" {
		log.Info("No VpcServiceProfile configured on VPC, treating RA as deactivated", "VPC", vpcResInfo.GetVPCPath())
		return true, nil, nil
	}

	profile, err := s.NSXClient.VpcServiceProfileClient.Get(vpcResInfo.OrgID, vpcResInfo.ProjectID, path.Base(*vpc.VpcServiceProfile))
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to read VpcServiceProfile from NSX", "VpcServiceProfile", *vpc.VpcServiceProfile)
		return false, nil, err
	}
	dnsResolverIPs := getDNSResolverIPs(&profile)

	ndraProfilePath := findIpv6NdraProfilePath(profile.Ipv6ProfilePaths)
	if ndraProfilePath == "" {
		log.Debug("No Ipv6NdraProfile referenced by VpcServiceProfile, treating RA as deactivated", "VpcServiceProfile", *vpc.VpcServiceProfile)
		return true, dnsResolverIPs, nil
	}

	ndraProfile, err := s.getIpv6NdraProfile(vpcResInfo, ndraProfilePath)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to read Ipv6NdraProfile from NSX", "Ipv6NdraProfile", ndraProfilePath)
		return false, nil, err
	}

	raDeactivated := ndraProfile.RaMode == nil || *ndraProfile.RaMode == model.Ipv6NdraProfile_RA_MODE_DISABLED
	log.Debug("Resolved RA mode for VPC", "VPC", vpcResInfo.GetVPCPath(), "Ipv6NdraProfile", ndraProfilePath, "RaMode", ndraProfile.RaMode, "RADeactivated", raDeactivated)
	return raDeactivated, dnsResolverIPs, nil
}

func getDNSResolverIPs(profile *model.VpcServiceProfile) []string {
	if profile == nil || profile.DnsConfig == nil {
		return nil
	}
	resolverIPs := make([]string, 0, 2)
	if profile.DnsConfig.Ipv4ResolverIp != nil && *profile.DnsConfig.Ipv4ResolverIp != "" {
		resolverIPs = append(resolverIPs, *profile.DnsConfig.Ipv4ResolverIp)
	}
	if profile.DnsConfig.Ipv6ResolverIp != nil && *profile.DnsConfig.Ipv6ResolverIp != "" {
		resolverIPs = append(resolverIPs, *profile.DnsConfig.Ipv6ResolverIp)
	}
	if len(resolverIPs) == 0 {
		return nil
	}
	return resolverIPs
}

// getIpv6NdraProfile reads the Ipv6NdraProfile at the given path, which may either be an infra-level
// profile (/infra/ipv6-ndra-profiles/<id>) or a project-level profile
// (/orgs/<org>/projects/<project>/infra/ipv6-ndra-profiles/<id>).
func (s *VPCService) getIpv6NdraProfile(vpcResInfo common.VPCResourceInfo, ndraProfilePath string) (model.Ipv6NdraProfile, error) {
	ndraProfileID := path.Base(ndraProfilePath)
	if strings.HasPrefix(ndraProfilePath, "/orgs/") {
		return s.NSXClient.ProjectIpv6NdraProfileClient.Get(vpcResInfo.OrgID, vpcResInfo.ProjectID, ndraProfileID)
	}
	return s.NSXClient.Ipv6NdraProfileClient.Get(ndraProfileID)
}

// findIpv6NdraProfilePath returns the Ipv6NdraProfile path among the VpcServiceProfile's
// Ipv6ProfilePaths (which may also contain an Ipv6DadProfile path), or "" if none is present.
func findIpv6NdraProfilePath(ipv6ProfilePaths []string) string {
	for _, p := range ipv6ProfilePaths {
		if strings.Contains(p, "/ipv6-ndra-profiles/") {
			return p
		}
	}
	return ""
}

func (s *VPCService) GetLBSsFromNSXByVPC(vpcPath string) (string, error) {
	vpcResInfo, err := common.ParseVPCResourcePath(vpcPath)
	if err != nil {
		log.Error(err, "Failed to parse VPCResourceInfo from the given VPC path", "VPC", vpcPath)
		return "", err
	}
	includeMarkForDeleted := false
	lbs, err := s.NSXClient.VPCLBSClient.List(vpcResInfo.OrgID, vpcResInfo.ProjectID, vpcResInfo.VPCID, nil, nil, &includeMarkForDeleted, nil, nil, nil, nil)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "Failed to read LB services in VPC under from NSX", "VPC", vpcPath)
		return "", err
	}

	if len(lbs.Results) == 0 {
		log.Debug("No NSX LB", "VPC Path", vpcPath)
		return "", nil
	}
	lbsPath := *lbs.Results[0].Path
	return lbsPath, nil
}

// GetAllVPCsFromNSX gets all the existing VPCs on NSX. It returns a map, the key is VPC's path, and the
// value is the VPC resource.
func (s *VPCService) GetAllVPCsFromNSX() map[string]model.Vpc {
	store := &ResourceStore{ResourceStore: common.ResourceStore{
		Indexer:     cache.NewIndexer(keyFunc, cache.Indexers{}),
		BindingType: model.VpcBindingType(),
	}}
	query := fmt.Sprintf("(%s:%s)", common.ResourceType, common.ResourceTypeVpc)
	count, searchErr := s.SearchResource("", query, store, nil)
	if searchErr != nil {
		log.Error(searchErr, "Failed to query VPC from NSX", "query", query)
	} else {
		log.Debug("Query VPC", "count", count)
	}
	vpcMap := make(map[string]model.Vpc)
	for _, obj := range store.List() {
		vpc := *obj.(*model.Vpc)
		vpcPath := vpc.Path
		vpcMap[*vpcPath] = vpc
	}
	return vpcMap
}

// GetNamespacesWithPreCreatedVPCs returns a map of the Namespaces which use the pre-created VPCs. The
// key of the map is the Namespace name, and the value is the pre-created VPC path used in the NetworkInfo
// within this Namespace.
func (s *VPCService) GetNamespacesWithPreCreatedVPCs() (map[string]string, error) {
	nsVpcMap := make(map[string]string)

	vpcNetworkConfigList := &v1alpha1.VPCNetworkConfigurationList{}
	err := s.Client.List(context.Background(), vpcNetworkConfigList)
	if err != nil {
		return nil, err
	}

	for _, cfgCR := range vpcNetworkConfigList.Items {
		if IsPreCreatedVPC(&cfgCR) {
			nsList, err := s.GetNamespacesByNetworkconfigName(cfgCR.Name)
			if err != nil {
				return nsVpcMap, err
			}
			for _, ns := range nsList {
				nsVpcMap[ns] = cfgCR.Spec.VPC
			}
		}
	}
	return nsVpcMap, nil
}

func (s *VPCService) cleanupAviSubnetPorts(ctx context.Context) error {
	vpcs := s.ListVPC()
	for _, vpc := range vpcs {
		if err := CleanAviSubnetPorts(ctx, s.NSXClient.Cluster, *vpc.Path); err != nil {
			return err
		}
	}
	return nil
}

func IsPreCreatedVPC(nc *v1alpha1.VPCNetworkConfiguration) bool {
	return nc.Spec.VPC != ""
}

// IsDefaultNSXProject checks if the given project is a NSX default project.
// It queries the NSX Policy API directly and reads the "default" field from the
// JSON response, bypassing the Go SDK struct deserialization which cannot populate
// the unexported model.Project._Default field (CanSet=false for unexported fields).
// Results are cached since a project's default status does not change at runtime.
func (s *VPCService) IsDefaultNSXProject(orgID, projectID string) (bool, error) {
	cacheKey := orgID + "/" + projectID
	if val, ok := s.defaultProjectCache.Load(cacheKey); ok {
		return val.(bool), nil
	}

	url := fmt.Sprintf("policy/api/v1/orgs/%s/projects/%s", orgID, projectID)
	resp, err := s.NSXClient.Cluster.HttpGet(url)
	if err != nil {
		log.Error(err, "Failed to get project from NSX", "OrgID", orgID, "ProjectID", projectID)
		return false, err
	}
	isDefault := false
	if defaultVal, ok := resp["default"]; ok {
		if boolVal, ok := defaultVal.(bool); ok {
			isDefault = boolVal
		}
	}
	s.defaultProjectCache.Store(cacheKey, isDefault)
	return isDefault, nil
}
