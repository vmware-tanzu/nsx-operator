package ipaddressallocation

import (
	"context"
	"fmt"
	"strings"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	controllerscommon "github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	Int64  = common.Int64
	String = common.String
)

const (
	IPADDRESSALLOCATIONPREFIX = "ipa"
)

func convertIpAddressBlockVisibility(visibility v1alpha1.IPAddressVisibility) v1alpha1.IPAddressVisibility {
	if visibility == "" {
		return v1alpha1.IPAddressVisibilityPrivate
	}
	if visibility == v1alpha1.IPAddressVisibilityPrivateTGW {
		return "PRIVATE_TGW"
	}
	return visibility
}

func ipAddressTypeToNSX(ipAddressType v1alpha1.IPAllocationAddressType) string {
	switch ipAddressType {
	case v1alpha1.IPAllocationIPAddressTypeIPv6:
		return model.VpcIpAddressAllocation_IP_ADDRESS_TYPE_IPV6
	case v1alpha1.IPAllocationIPAddressTypeIPv4:
		fallthrough
	default:
		return model.VpcIpAddressAllocation_IP_ADDRESS_TYPE_IPV4
	}
}

func (service *IPAddressAllocationService) isLBAllocation(o *v1alpha1.IPAddressAllocation) bool {
	return o != nil && o.Spec.UsedFor == v1alpha1.UsedForLBFrontend
}

// vipIntent determines the NSX creation intent. Only an explicit usedFor
// selects LoadBalancerVPC or marks an allocation for transition.
func (service *IPAddressAllocationService) vipIntent(o *v1alpha1.IPAddressAllocation) ([]string, error) {
	if service.isLBAllocation(o) {
		return service.frontendIntent()
	}
	// NSX fixes the intent on creation. A cached Service can have the right UID
	// but an outdated type, so use the direct API reader when available.
	reader := service.APIReader
	if reader == nil {
		reader = service.Client
	}
	for _, owner := range o.OwnerReferences {
		if owner.APIVersion != "v1" || owner.Kind != "Service" || owner.UID == "" {
			continue
		}
		var svc corev1.Service
		key := types.NamespacedName{Namespace: o.Namespace, Name: owner.Name}
		err := reader.Get(context.Background(), key, &svc)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if svc.UID == owner.UID && svc.Spec.Type == corev1.ServiceTypeLoadBalancer {
			return service.frontendIntent()
		}
	}
	return nil, nil
}

func (service *IPAddressAllocationService) frontendIntent() ([]string, error) {
	supported, err := service.NSXClient.CheckVersion(nsx.VpcIngressEgressSeparation)
	if err != nil || !supported {
		return nil, err
	}
	return []string{model.VpcIpAddressAllocation_USED_FOR_FRONTEND}, nil
}

func (service *IPAddressAllocationService) getVPCInfo(ns string, isLB bool) ([]common.VPCResourceInfo, error) {
	if isLB {
		nc, err := service.VPCService.GetVPCNetworkConfigByNamespace(ns)
		if err != nil {
			log.Error(err, "Failed to Get NetworkConfig by Namespace", "Namespace", ns)
			return nil, err
		}
		if nc != nil && nc.Spec.LoadBalancerVPC != "" {
			vpcResourceInfo, err := common.ParseVPCResourcePath(nc.Spec.LoadBalancerVPC)
			if err != nil {
				log.Error(err, "Failed to parse LoadBalancerVPC from VPC path", "VPCPath", nc.Spec.LoadBalancerVPC)
				return nil, err
			}
			return []common.VPCResourceInfo{vpcResourceInfo}, nil
		}
		log.Info("LoadBalancerVPC is not configured, using namespace default VPC for LB IPAddressAllocation", "Namespace", ns)
	}
	VPCInfo := service.VPCService.ListVPCInfo(ns)
	return VPCInfo, nil
}

func (service *IPAddressAllocationService) getVPCInfoForCR(o *v1alpha1.IPAddressAllocation) ([]common.VPCResourceInfo, error) {
	return service.getVPCInfo(o.Namespace, service.isLBAllocation(o))
}

func (service *IPAddressAllocationService) BuildIPAddressAllocation(obj metav1.Object, subnetPortCR *v1alpha1.SubnetPort, restoreMode bool) (*model.VpcIpAddressAllocation, []common.VPCResourceInfo, error) {
	allocation, placement, err := service.buildIPAddressAllocation(obj, subnetPortCR, restoreMode)
	if err != nil {
		return nil, nil, err
	}
	if cr, ok := obj.(*v1alpha1.IPAddressAllocation); ok {
		allocation.UsedFor, err = service.vipIntent(cr)
		if err != nil {
			return nil, nil, err
		}
	}
	return allocation, placement, nil
}

func (service *IPAddressAllocationService) buildIPAddressAllocation(obj metav1.Object, subnetPortCR *v1alpha1.SubnetPort, restoreMode bool) (*model.VpcIpAddressAllocation, []common.VPCResourceInfo, error) {
	ipAddressBlockVisibility := v1alpha1.IPAddressVisibilityPrivate
	var allocationIps *string
	var allocationSize *int64
	var ipAddressType string
	var ipv6AllocationPrefixLength *int64
	var ipBlock *string
	var vpcInfo []common.VPCResourceInfo

	switch o := obj.(type) {
	case *v1alpha1.IPAddressAllocation:
		ipAddressType = ipAddressTypeToNSX(o.Spec.IPAddressType)
		var err error
		vpcInfo, err = service.getVPCInfoForCR(o)
		if err != nil {
			return nil, nil, err
		}
		if len(vpcInfo) == 0 {
			log.Error(nil, "Failed to find VPCInfo for IPAddressAllocation CR", "IPAddressAllocation", o.Name, "Namespace", o.Namespace)
			return nil, nil, fmt.Errorf("failed to find VPCInfo for IPAddressAllocation CR %s in Namespace %s", o.Name, o.Namespace)
		}
		ipAddressBlockVisibility = convertIpAddressBlockVisibility(o.Spec.IPAddressBlockVisibility)
		if len(o.Spec.AllocationIPs) > 0 {
			allocationIps = String(o.Spec.AllocationIPs)
		} else if restoreMode && len(o.Status.AllocationIPs) > 0 {
			allocationIps = String(o.Status.AllocationIPs)
		} else {
			// Field AllocationIPs and AllocationSize/Ipv6AllocationPrefixLength cannot be provided together for VPC IP allocation.
			if ipAddressType == model.VpcIpAddressAllocation_IP_ADDRESS_TYPE_IPV6 {
				prefixLen := o.Spec.IPv6AllocationPrefixLength
				if prefixLen == 0 {
					prefixLen = 64
				}
				ipv6AllocationPrefixLength = Int64(int64(prefixLen))
			} else {
				allocationSize = Int64(int64(o.Spec.AllocationSize))
			}
		}
		var errBlock error
		ipBlock, errBlock = common.BuildIPBlockPath(o.Spec.IPBlockName, vpcInfo[0].OrgID)
		if errBlock != nil {
			return nil, nil, errBlock
		}
	case *v1alpha1.AddressBinding:
		if !restoreMode || subnetPortCR == nil || o.Spec.IPAddressAllocationName != "" {
			return nil, nil, nil
		}
		// AddressBinding restoration reserves the IP in the namespace VPC.
		vpcInfo = service.VPCService.ListVPCInfo(o.Namespace)
		ipAddressBlockVisibility = v1alpha1.IPAddressVisibilityExternal
		allocationIps = &o.Status.IPAddress
		ipAddressType = controllerscommon.ConvertCRIPAddressTypeToNSX(v1alpha1.IPAddressTypeIPv4)
		if util.IsIPv6(o.Status.IPAddress) {
			ipAddressType = controllerscommon.ConvertCRIPAddressTypeToNSX(v1alpha1.IPAddressTypeIPv6)
		}
	}
	tags := service.buildIPAddressAllocationTags(obj)
	if o, ok := obj.(*v1alpha1.IPAddressAllocation); ok {
		if service.isLBAllocation(o) {
			tags = append(tags, model.Tag{
				Scope: String(common.TagScopeIPAllocLB),
				Tag:   String("true"),
			})
		}
	}
	if restoreMode && subnetPortCR != nil {
		subnetPortTags := []model.Tag{
			{
				Scope: String(common.TagScopeSubnetPortCRName),
				Tag:   &subnetPortCR.Name,
			},
			{
				Scope: String(common.TagScopeSubnetPortCRUID),
				Tag:   (*string)(&subnetPortCR.UID),
			},
		}
		tags = append(tags, subnetPortTags...)
	}
	ipAddressBlockVisibilityStr := util.ToUpper(string(ipAddressBlockVisibility))
	// objForIdGeneration is an object to use the Namespace's UID, which is used to generate the NSX IpAddressAllocation ID.
	objForIdGeneration := &metav1.ObjectMeta{
		Name: obj.GetName(),
		UID:  types.UID(common.GetNamespaceUIDFromTag(tags)),
	}
	ipAddressAllocationId := service.BuildIPAddressAllocationID(objForIdGeneration)
	vpcIpAddressAllocation := &model.VpcIpAddressAllocation{
		Id:                         String(ipAddressAllocationId),
		DisplayName:                String(service.buildIPAddressAllocationName(obj)),
		Tags:                       tags,
		IpAddressType:              &ipAddressType,
		AllocationIps:              allocationIps,
		AllocationSize:             allocationSize,
		Ipv6AllocationPrefixLength: ipv6AllocationPrefixLength,
		IpBlock:                    ipBlock,
	}
	if allocation, ok := obj.(*v1alpha1.IPAddressAllocation); ok && allocation.Spec.DNSHostName != "" {
		dnsHostName := strings.ToLower(strings.TrimSpace(allocation.Spec.DNSHostName))
		vpcIpAddressAllocation.DnsHostname = String(dnsHostName)
	}
	if ipAddressType != model.VpcIpAddressAllocation_IP_ADDRESS_TYPE_IPV6 {
		vpcIpAddressAllocation.IpAddressBlockVisibility = &ipAddressBlockVisibilityStr
	}

	return vpcIpAddressAllocation, vpcInfo, nil
}

func (service *IPAddressAllocationService) BuildIPAddressAllocationID(obj metav1.Object) string {
	return common.BuildUniqueIDWithRandomUUID(obj, util.GenerateIDByObject, service.allocationIdExists)
}

func (service *IPAddressAllocationService) buildIPAddressAllocationName(obj metav1.Object) string {
	return util.GenerateTruncName(common.MaxNameLength, obj.GetName(), "", "", "", "")
}

func (service *IPAddressAllocationService) buildIPAddressAllocationTags(obj metav1.Object) []model.Tag {
	return util.BuildBasicTags(service.NSXConfig.Cluster, obj, service.GetNamespaceUID(obj.GetNamespace()))
}

// buildTransitionTargetTags uses the same base tags as ordinary IPAA creation.
func (service *IPAddressAllocationService) buildTransitionTargetTags(namespace, namespaceUID, name string, uid types.UID, preserveLB bool) []model.Tag {
	target := &v1alpha1.IPAddressAllocation{ObjectMeta: metav1.ObjectMeta{
		Namespace: namespace,
		Name:      name,
		UID:       uid,
	}}
	tags := util.BuildBasicTags(service.NSXConfig.Cluster, target, types.UID(namespaceUID))
	if preserveLB {
		tags = append(tags, model.Tag{Scope: String(common.TagScopeIPAllocLB), Tag: String("true")})
	}
	return tags
}
