package subnetport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/gofrs/uuid"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	controllercommon "github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	String = common.String
	// ErrAmbiguousAddressBinding indicates that a VM-level default has no unique port.
	ErrAmbiguousAddressBinding = errors.New("default AddressBinding has no unique SubnetPort")
)

func (service *SubnetPortService) buildSubnetPort(obj interface{}, nsxSubnet *model.VpcSubnet, contextID string, labelTags *map[string]string, isVmSubnetPort bool, restoreMode bool) (*model.VpcSubnetPort, error) {
	var objNamespace, appId, allocateAddresses string
	objMeta := getObjectMeta(obj)
	if objMeta == nil {
		return nil, fmt.Errorf("unsupported object: %v", obj)
	}
	objNamespace = objMeta.Namespace
	if _, ok := obj.(*corev1.Pod); ok {
		appId = string(objMeta.UID)
	}
	stsUID := GetStatefulSetUID(obj)
	var externalAddressBinding *model.ExternalAddressBinding
	var err error
	var addressBindings []model.PortAddressBindingEntry
	var hasMacSpecified bool
	switch o := obj.(type) {
	case *v1alpha1.SubnetPort:
		externalAddressBinding, err = service.buildExternalAddressBinding(o, restoreMode)
		if err != nil {
			return nil, err
		}
		// NSX only supports one IP per SubnetPort
		if restoreMode && o.Status.NetworkInterfaceConfig.IPAddresses[0].IPAddress != "" {
			ip := strings.Split(o.Status.NetworkInterfaceConfig.IPAddresses[0].IPAddress, "/")[0]
			addressBindings = []model.PortAddressBindingEntry{
				{
					IpAddress:  &ip,
					MacAddress: &o.Status.NetworkInterfaceConfig.MACAddress,
				},
			}
			if len(o.Spec.AddressBindings) > 0 && len(o.Spec.AddressBindings[0].MACAddress) > 0 {
				hasMacSpecified = true
			}
		} else if len(o.Spec.AddressBindings) > 0 {
			addressBinding := model.PortAddressBindingEntry{}
			if len(o.Spec.AddressBindings[0].IPAddress) > 0 {
				addressBinding.IpAddress = &o.Spec.AddressBindings[0].IPAddress
			}
			// If StaticIPAllocation is disabled and no IP is specified, we do not specify the MAC in the NSX SubnetPort AddressBinding
			if util.NSXSubnetStaticIPAllocationEnabled(nsxSubnet) || len(o.Spec.AddressBindings[0].IPAddress) > 0 {
				if len(o.Spec.AddressBindings[0].MACAddress) > 0 {
					addressBinding.MacAddress = &o.Spec.AddressBindings[0].MACAddress
					hasMacSpecified = true
				} else if util.NSXSubnetStaticIPAllocationEnabled(nsxSubnet) && addressBinding.IpAddress != nil && o.Status.NetworkInterfaceConfig.MACAddress != "" {
					// On NSX < 9.2, MAC address needed to be explicitly provided when update the SubnetPort on static subnet,
					// otherwise, the subnetport update will faill with error "modifying mac address bindings of logicalport is not allowed as they were allocated from the MAC pool"
					macAddress := o.Status.NetworkInterfaceConfig.MACAddress
					addressBinding.MacAddress = &macAddress
				}
			}
			if addressBinding.IpAddress != nil || addressBinding.MacAddress != nil {
				addressBindings = []model.PortAddressBindingEntry{addressBinding}
			}
		}
	case *corev1.Pod:
		if restoreMode && len(o.Status.PodIP) > 0 {
			addressBindings = []model.PortAddressBindingEntry{
				{IpAddress: &o.Status.PodIP},
			}
			mac, ok := o.GetAnnotations()[common.AnnotationPodMAC]
			if ok && mac != "" {
				addressBindings[0].MacAddress = &mac
			} else {
				log.Error(nil, "MAC address annotation not found in Pod", "Pod", o)
			}
		}
	}

	if util.NSXSubnetStaticIPAllocationEnabled(nsxSubnet) {
		// Subnet with Static IPAM.
		if hasMacSpecified {
			allocateAddresses = "IP_POOL"
		} else {
			allocateAddresses = "BOTH"
		}
	} else {
		// For Subnet with DHCPServer/DHCPRelay or Subnet with no IP, we use NONE
		// DHCP was never implemented for SubnetPort. Subnet's DHCP config is the only place to identify if port has DHCP config.
		allocateAddresses = "NONE"
	}

	var nsxCIFID uuid.UUID
	if restoreMode {
		// In restore mode we need a different attachment uid for the same SubnetPort CR
		// to make sure hostd will not ignore the vm network reconfigure
		salt := []byte(fmt.Sprintf("%d", time.Now().UnixNano()))
		var parsedUUID uuid.UUID
		if parsedUUID, err = uuid.FromString(string(objMeta.UID)); err != nil {
			return nil, err
		}
		nsxCIFID = uuid.NewV5(parsedUUID, string(salt))
	} else {
		// use the subnetPort CR UID as the attachment uid generation to ensure the latter stable
		if nsxCIFID, err = uuid.NewGenWithOptions(uuid.WithRandomReader(bytes.NewReader([]byte(string(objMeta.UID))))).NewV4(); err != nil {
			return nil, err
		}
	}

	namespace := &corev1.Namespace{}
	namespacedName := types.NamespacedName{
		Name: objNamespace,
	}
	if err := service.Client.Get(context.Background(), namespacedName, namespace); err != nil {
		return nil, err
	}
	namespaceUid := namespace.UID

	nsxSubnetPortID, nsxSubnetPortName := service.BuildSubnetPortIdAndName(objMeta, namespaceUid, stsUID)
	nsxSubnetPortPath := fmt.Sprintf("%s/ports/%s", *nsxSubnet.Path, nsxSubnetPortID)

	tags := util.BuildBasicTags(getCluster(service), obj, namespaceUid)

	// Filter tags based on the type of subnet port (VM or Pod).
	// For VM subnet ports, we need to filter out tags with scope VMNamespaceUID and VMNamespace.
	// For Pod subnet ports, we need to filter out tags with scope NamespaceUID and Namespace.
	var tagsFiltered []model.Tag
	for _, tag := range tags {
		if isVmSubnetPort && *tag.Scope == common.TagScopeNamespaceUID {
			continue
		}
		if isVmSubnetPort && *tag.Scope == common.TagScopeNamespace {
			continue
		}
		if !isVmSubnetPort && *tag.Scope == common.TagScopeVMNamespaceUID {
			continue
		}
		if !isVmSubnetPort && *tag.Scope == common.TagScopeVMNamespace {
			continue
		}
		tagsFiltered = append(tagsFiltered, tag)
	}

	if labelTags != nil {
		// Append Namespace labels in order as tags
		labelKeys := make([]string, 0, len(*labelTags))
		for k := range *labelTags {
			labelKeys = append(labelKeys, k)
		}
		sort.Strings(labelKeys)
		for _, k := range labelKeys {
			tagsFiltered = append(tagsFiltered, model.Tag{Scope: common.String(k), Tag: common.String((*labelTags)[k])})
		}
	}

	nsxSubnetPort := &model.VpcSubnetPort{
		DisplayName: String(nsxSubnetPortName),
		Id:          String(nsxSubnetPortID),
		Attachment: &model.PortAttachment{
			AllocateAddresses: &allocateAddresses,
			Id:                String(nsxCIFID.String()),
			TrafficTag:        common.Int64(0),
			Type_:             String(model.PortAttachment_TYPE_INDEPENDENT),
		},
		Tags:                   tagsFiltered,
		Path:                   &nsxSubnetPortPath,
		ParentPath:             nsxSubnet.Path,
		ExternalAddressBinding: externalAddressBinding,
	}
	if appId != "" {
		nsxSubnetPort.Attachment.AppId = &appId
		nsxSubnetPort.Attachment.ContextId = &contextID
	}
	if len(addressBindings) > 0 {
		nsxSubnetPort.AddressBindings = addressBindings
	}
	return nsxSubnetPort, nil
}

// GetStatefulSetUID returns the StatefulSet UID if the pod's controller
// is a StatefulSet (matches real API server behavior: the STS sets controller=true).
func GetStatefulSetUID(obj interface{}) string {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return ""
	}
	stsKind := appsv1.SchemeGroupVersion.WithKind("StatefulSet").Kind
	if ref := metav1.GetControllerOf(pod); ref != nil && ref.Kind == stsKind {
		return string(ref.UID)
	}
	return ""
}

// GetExistingSubnetPortForStatefulSetPod finds an existing SubnetPort for a StatefulSet pod
func (service *SubnetPortService) GetExistingSubnetPortForStatefulSetPod(podName, stsUID string) *model.VpcSubnetPort {
	if stsUID == "" {
		return nil
	}
	existingPorts := service.SubnetPortStore.GetByIndex(common.TagScopeStatefulSetUID, stsUID)
	for _, port := range existingPorts {
		if nsxutil.FindTag(port.Tags, common.TagScopePodName) == podName {
			return port
		}
	}
	return nil
}

func (service *SubnetPortService) BuildSubnetPortIdAndName(obj *metav1.ObjectMeta, namespaceUID types.UID, stsUID string) (string, string) {
	existingSubnetPort, err := service.SubnetPortStore.GetVpcSubnetPortByUID(obj.GetUID())
	if err == nil && existingSubnetPort != nil {
		return *existingSubnetPort.Id, *existingSubnetPort.DisplayName
	}

	// For StatefulSet pods: check if a SubnetPort with the same StatefulSet UID and pod name exists
	// Note: STS UID is globally unique, so we only need to check pod name
	// Only reuse if StatefulSet pod SubnetPort feature is enabled
	enableStsFeature := nsx.StatefulSetPodSubnetPortFeatureEnabled(service.NSXClient)
	if enableStsFeature {
		if port := service.GetExistingSubnetPortForStatefulSetPod(obj.Name, stsUID); port != nil {
			log.Info("Reusing existing SubnetPort for StatefulSet pod",
				"podName", obj.Name, "stsUID", stsUID, "portID", *port.Id)
			return *port.Id, *port.DisplayName
		}
	}

	// Note: we will use the Pod or Subnet CR's name and the Namespace UID to generate the NSX VpcSubnetPort's id.
	objWithNamespaceUID := &metav1.ObjectMeta{
		Name: obj.Name,
		UID:  namespaceUID,
	}
	return common.BuildUniqueIDWithRandomUUID(objWithNamespaceUID, util.GenerateIDByObject, func(id string) bool {
		return service.SubnetPortStore.GetByKey(id) != nil
	}), service.BuildSubnetPortName(obj)
}

func (service *SubnetPortService) BuildSubnetPortName(obj *metav1.ObjectMeta) string {
	return util.GenerateTruncName(common.MaxNameLength, obj.Name, "", "", "", "")
}

func getObjectMeta(obj interface{}) *metav1.ObjectMeta {
	switch o := obj.(type) {
	case *v1alpha1.SubnetPort:
		return &o.ObjectMeta
	case *corev1.Pod:
		return &o.ObjectMeta
	}
	return nil
}

func getCluster(service *SubnetPortService) string {
	return service.NSXConfig.Cluster
}

func (service *SubnetPortService) buildExternalAddressBinding(sp *v1alpha1.SubnetPort, restoreMode bool) (*model.ExternalAddressBinding, error) {
	addressBinding := service.GetAddressBindingBySubnetPort(sp)
	if addressBinding == nil {
		return nil, nil
	}
	portExternalAddressBinding := &model.ExternalAddressBinding{}
	if addressBinding.Spec.IPAddressAllocationName != "" {
		ipAllocation := &v1alpha1.IPAddressAllocation{}
		if err := service.Client.Get(context.TODO(), types.NamespacedName{
			Namespace: addressBinding.Namespace,
			Name:      addressBinding.Spec.IPAddressAllocationName,
		}, ipAllocation); err != nil {
			return nil, err
		}
		ipAllocationModel, err := service.IpAddressAllocationService.GetIPAddressAllocationByOwner(ipAllocation)
		if err != nil {
			return nil, err
		}
		portExternalAddressBinding.AllocatedExternalIpPath = ipAllocationModel.Path
	} else if restoreMode && len(addressBinding.Status.IPAddress) > 0 {
		ns := sp.Namespace
		VPCInfo := service.VPCService.ListVPCInfo(ns)
		if len(VPCInfo) == 0 {
			return nil, fmt.Errorf("failed to listVPCInfo for AddressBinding")
		}
		vpcPath := VPCInfo[0].GetVPCPath()
		existingAddressAllocation, err := service.IpAddressAllocationService.GetIPAddressAllocationByOwner(addressBinding)
		if err != nil {
			return nil, fmt.Errorf("failed to find an existing external AddressBidning: %v", err)
		}
		ipAddressAllocationID := *existingAddressAllocation.Id
		externalIpPath := vpcPath + "/ip-address-allocations/" + ipAddressAllocationID

		portExternalAddressBinding.AllocatedExternalIpPath = String(externalIpPath)
	} else if len(addressBinding.Status.IPAddress) > 0 {
		// In normal mode, also check IPAddressAllocation store to determine if the AddressBinding is restored
		// with an IPAddressAllocation controlled by Operator
		existingAddressAllocation, err := service.IpAddressAllocationService.GetIPAddressAllocationByOwner(addressBinding)
		if err != nil {
			return nil, fmt.Errorf("failed to find an existing external AddressBidning: %v", err)
		}
		if existingAddressAllocation != nil {
			portExternalAddressBinding.AllocatedExternalIpPath = existingAddressAllocation.Path
		}
	}
	return portExternalAddressBinding, nil
}

func (service *SubnetPortService) GetAddressBindingBySubnetPort(sp *v1alpha1.SubnetPort) *v1alpha1.AddressBinding {
	ctx := context.TODO()
	vm, iface, err := controllercommon.GetVirtualMachineNameForSubnetPort(sp)
	if err != nil {
		log.Error(err, "Failed to get VM name from SubnetPort", "namespace", sp.Namespace, "name", sp.Name)
		return nil
	}
	if vm == "" {
		log.Info("Failed to get VM name from SubnetPort", "namespace", sp.Namespace, "name", sp.Name, "annotations", sp.Annotations)
		return nil
	}
	vmKey := fmt.Sprintf("%s/%s", sp.Namespace, vm)
	abList := &v1alpha1.AddressBindingList{}
	if err := service.Client.List(ctx, abList, client.MatchingFields{util.AddressBindingNamespaceVMIndexKey: vmKey}); err != nil {
		log.Error(err, "Failed to list AddressBindings", "vm", vmKey)
		return nil
	}
	ab, err := MatchAddressBinding(abList.Items, iface, func() (int, error) {
		spList := &v1alpha1.SubnetPortList{}
		err := service.Client.List(ctx, spList, client.MatchingFields{util.SubnetPortNamespaceVMIndexKey: vmKey})
		return len(spList.Items), err
	})
	if err != nil && !errors.Is(err, ErrAmbiguousAddressBinding) {
		log.Error(err, "Failed to list SubnetPorts", "vm", vmKey)
	}
	return ab
}

// addressBindingPreferred reports whether candidate should replace the current selection.
func addressBindingPreferred(candidate, current *v1alpha1.AddressBinding) bool {
	if current == nil {
		return true
	}
	if order := candidate.CreationTimestamp.Time.Compare(current.CreationTimestamp.Time); order != 0 {
		return order < 0
	}

	// Creation timestamps can tie at second precision. Favor a binding with
	// a recorded IP so an unrealized duplicate does not take its place.
	candidateHasIP := candidate.Status.IPAddress != ""
	currentHasIP := current.Status.IPAddress != ""
	if candidateHasIP != currentHasIP {
		return candidateHasIP
	}
	return candidate.Name < current.Name
}

// MatchAddressBinding picks the oldest applicable binding for a VM interface.
// A VM-wide default applies only when the VM has exactly one SubnetPort.
func MatchAddressBinding(bindings []v1alpha1.AddressBinding, iface string, countPorts func() (int, error)) (*v1alpha1.AddressBinding, error) {
	var match, explicit *v1alpha1.AddressBinding
	for i := range bindings {
		ab := &bindings[i]
		name := ab.Spec.InterfaceName
		if name != "" && name != iface {
			continue
		}
		if addressBindingPreferred(ab, match) {
			match = ab
		}
		// Keep an interface-specific fallback for VMs with multiple ports.
		if name != "" && addressBindingPreferred(ab, explicit) {
			explicit = ab
		}
	}
	if match == nil || match.Spec.InterfaceName != "" {
		return match, nil
	}
	// Count ports only for a VM-wide default: it is unambiguous only when
	// the VM has a single SubnetPort.
	portCount, err := countPorts()
	if err != nil {
		return nil, err
	}
	if portCount == 1 {
		return match, nil
	}
	if portCount > 1 && explicit != nil {
		return explicit, nil
	}
	return nil, ErrAmbiguousAddressBinding
}
