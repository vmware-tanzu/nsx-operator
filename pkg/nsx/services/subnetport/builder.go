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

func (service *SubnetPortService) buildSubnetPort(obj interface{}, nsxSubnet *model.VpcSubnet, contextID string, labelTags *map[string]string, isVmSubnetPort bool, restoreMode bool, interfaceIPType v1alpha1.IPAddressType) (*model.VpcSubnetPort, error) {
	var objNamespace, appId, allocateAddresses, podName, stsName, stsUID string
	var podPort *v1alpha1.SubnetPort
	objMeta := getObjectMeta(obj)
	if objMeta == nil {
		return nil, fmt.Errorf("unsupported object: %v", obj)
	}
	objNamespace = objMeta.Namespace
	if pod, ok := obj.(*corev1.Pod); ok {
		appId = string(objMeta.UID)
		podName = pod.Name
		stsUID = GetStatefulSetUID(pod)
		stsKind := appsv1.SchemeGroupVersion.WithKind("StatefulSet").Kind
		if ref := metav1.GetControllerOf(pod); ref != nil && ref.Kind == stsKind {
			stsName = ref.Name
		}
	} else if sp, ok := obj.(*v1alpha1.SubnetPort); ok {
		pod, err := controllercommon.GetPodForSubnetPort(context.Background(), service.Client, sp)
		if err != nil {
			return nil, err
		}
		if pod != nil {
			if nsx.PodV2FeatureEnabled(service.NSXClient, service.NSXConfig) {
				podPort = sp
			}
			appId = string(pod.UID)
			podName = pod.Name
			stsUID = GetStatefulSetUID(pod)
			if ref := metav1.GetControllerOf(pod); ref != nil && ref.Kind == "StatefulSet" {
				stsName = ref.Name
			}
		}
	}
	var externalAddressBinding *model.ExternalAddressBinding
	var err error
	var addressBindings []model.PortAddressBindingEntry
	var hasMacSpecified bool
	var staticIpAllocationType string
	var portSettingPath *string
	switch o := obj.(type) {
	case *v1alpha1.SubnetPort:
		portSettingPath, err = service.buildPortSettingPath(o, nsxSubnet)
		if err != nil {
			return nil, err
		}
		externalAddressBinding, err = service.buildExternalAddressBinding(o, nsxSubnet, restoreMode)
		if err != nil {
			return nil, err
		}
		if restoreMode && len(o.Status.NetworkInterfaceConfig.IPAddresses) > 0 {
			addressBindings = savedNSXAddressBindings(o.Status.NetworkInterfaceConfig)
			if len(o.Spec.AddressBindings) > 0 && len(o.Spec.AddressBindings[0].MACAddress) > 0 {
				hasMacSpecified = true
			}
		} else if len(o.Spec.AddressBindings) > 0 {
			// normal mode: process all address bindings, any count. NSX validates MAC
			// consistency across entries server-side, so no need to re-check it here.
			for _, ab := range o.Spec.AddressBindings {
				addressBinding := model.PortAddressBindingEntry{}
				if len(ab.IPAddress) > 0 {
					addressBinding.IpAddress = &ab.IPAddress
				}
				setMac := len(ab.MACAddress) > 0
				// On NSX < 9.2 the staticIPAllocationType matrix is unavailable, so keep the
				// legacy restriction: only bind a MAC when static IP allocation is enabled
				// or an explicit IP is provided.
				if setMac && !service.NSXClient.NSXCheckVersion(nsx.IPv6) {
					setMac = util.NSXSubnetStaticIPAllocationEnabled(nsxSubnet) || len(ab.IPAddress) > 0
				}
				if setMac {
					addressBinding.MacAddress = &ab.MACAddress
					hasMacSpecified = true
				} else if util.NSXSubnetStaticIPAllocationEnabled(nsxSubnet) && addressBinding.IpAddress != nil && o.Status.NetworkInterfaceConfig.MACAddress != "" {
					// On NSX < 9.2, MAC address needed to be explicitly provided when update the SubnetPort on static subnet,
					// otherwise, the subnetport update will faill with error "modifying mac address bindings of logicalport is not allowed as they were allocated from the MAC pool"
					macAddress := o.Status.NetworkInterfaceConfig.MACAddress
					addressBinding.MacAddress = &macAddress
				}
				if addressBinding.IpAddress != nil || addressBinding.MacAddress != nil {
					addressBindings = append(addressBindings, addressBinding)
				}
			}
		}
		staticIpAllocationType = controllercommon.ConvertCRStaticIPAddressTypeToNSX(o.Spec.StaticIPAllocationType)
	case *corev1.Pod:
		if restoreMode && len(o.Status.PodIPs) > 0 {
			restoreStatus := GetPodRestoreStatus(o)
			addressBindings = []model.PortAddressBindingEntry{}
			for _, ip := range restoreStatus.NetworkInterfaceConfig.IPAddresses {
				addressBindings = append(addressBindings, model.PortAddressBindingEntry{IpAddress: &ip.IPAddress})
			}
			mac := restoreStatus.NetworkInterfaceConfig.MACAddress
			if mac != "" {
				for i := range addressBindings {
					addressBindings[i].MacAddress = &mac
				}
			} else {
				log.Error(nil, "MAC address annotation not found in Pod", "Pod", o)
			}
		}
		staticIpAllocationType = controllercommon.ConvertCRStaticIPAddressTypeToNSX(
			util.ComputeDefaultStaticIPAllocationType(nsxSubnet, interfaceIPType),
		)
	}

	// Compute allocateAddresses from staticIpAllocationType × hasMacSpecified matrix:
	//   static non-None + MAC → IP_POOL
	//   static non-None + no MAC → BOTH
	//   static None + MAC → NONE
	//   static None + no MAC → NONE
	isStaticEnabled := staticIpAllocationType != controllercommon.NSXIPAddressTypeNone
	if isStaticEnabled {
		if hasMacSpecified {
			allocateAddresses = "IP_POOL"
		} else {
			allocateAddresses = "BOTH"
		}
	} else {
		// TODO: MAC_POOL is not fully supported on NSX for DHCP subnets yet, use NONE for now.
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

	nsxSubnetPortID, nsxSubnetPortName := service.BuildSubnetPortIdAndName(objMeta, namespaceUid, stsUID, podName, appId)
	nsxSubnetPortPath := fmt.Sprintf("%s/ports/%s", *nsxSubnet.Path, nsxSubnetPortID)

	tags := util.BuildBasicTags(getCluster(service), obj, namespaceUid)

	// Filter tags based on the type of subnet port (VM or Pod).
	// VM ports retain VMNamespace/VMNamespaceUID; Pod ports retain Namespace/NamespaceUID.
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

	if _, ok := obj.(*v1alpha1.SubnetPort); ok && !isVmSubnetPort {
		// BuildBasicTags already supplies Namespace and NamespaceUID.
		if podName != "" {
			tagsFiltered = append(tagsFiltered, model.Tag{Scope: common.String(common.TagScopePodName), Tag: common.String(podName)})
		}
		if appId != "" {
			tagsFiltered = append(tagsFiltered, model.Tag{Scope: common.String(common.TagScopePodUID), Tag: common.String(appId)})
		}
		if stsName != "" {
			tagsFiltered = append(tagsFiltered, model.Tag{Scope: common.String(common.TagScopeStatefulSetName), Tag: common.String(stsName)})
		}
		if stsUID != "" {
			tagsFiltered = append(tagsFiltered, model.Tag{Scope: common.String(common.TagScopeStatefulSetUID), Tag: common.String(stsUID)})
		}
	}

	if labelTags != nil {
		// Append Namespace labels in order as tags
		labelKeys := make([]string, 0, len(*labelTags))
		for k := range *labelTags {
			labelKeys = append(labelKeys, k)
		}
		sort.Strings(labelKeys)
		for _, k := range labelKeys {
			if common.IsNCPReservedTagScope(k) {
				continue
			}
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
		PortSettingPath:        portSettingPath,
	}
	// For backward compatibility, only set StaticIpAllocationType for 9.2+
	if service.NSXClient.NSXCheckVersion(nsx.IPv6) {
		nsxSubnetPort.StaticIpAllocationType = &staticIpAllocationType
	}
	// A failed restore can leave only the Pod and CR. Treat rebuilding the
	// backend port as a retry of its saved allocation, even in normal mode.
	if podPort != nil && !restoreMode && podPort.Status.NetworkInterfaceConfig.MACAddress != "" &&
		service.SubnetPortStore != nil && service.SubnetPortStore.GetByKey(nsxSubnetPortID) == nil {
		if saved := savedNSXAddressBindings(podPort.Status.NetworkInterfaceConfig); len(saved) > 0 {
			addressBindings = saved
			if id := podPort.Status.Attachment.ID; id != "" {
				if !nsx.RestoreVifFeatureEnabled(service.NSXClient, service.NSXConfig) {
					// The same CR would reproduce the lost attachment ID and skip NIC
					// reconfiguration. Derive a stable replacement for each lost ID.
					id = uuid.NewV5(nsxCIFID, id).String()
				}
				nsxSubnetPort.Attachment.Id = &id
			}
		}
	}
	if appId != "" {
		nsxSubnetPort.Attachment.AppId = &appId
		if contextID != "" {
			nsxSubnetPort.Attachment.ContextId = &contextID
		}
	}
	if len(addressBindings) > 0 {
		nsxSubnetPort.AddressBindings = addressBindings
	}
	return nsxSubnetPort, nil
}

func (service *SubnetPortService) buildPortSettingPath(sp *v1alpha1.SubnetPort, nsxSubnet *model.VpcSubnet) (*string, error) {
	if sp.Spec.PortSettingName == "" {
		return nil, nil
	}
	key := types.NamespacedName{Namespace: sp.Namespace, Name: sp.Spec.PortSettingName}
	setting := &v1alpha1.SubnetPortSetting{}
	if err := service.Client.Get(context.Background(), key, setting); err != nil {
		return nil, fmt.Errorf("failed to get SubnetPortSetting %s: %w", key, err)
	}
	if sp.Spec.Subnet == "" || setting.Spec.SubnetName != sp.Spec.Subnet {
		return nil, fmt.Errorf("SubnetPortSetting %s belongs to Subnet %q, not selected Subnet %q", key, setting.Spec.SubnetName, sp.Spec.Subnet)
	}
	if !setting.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("SubnetPortSetting %s is being deleted", key)
	}
	if nsxSubnet == nil || nsxSubnet.Path == nil {
		return nil, fmt.Errorf("cannot resolve SubnetPortSetting %s without a realized Subnet path", key)
	}
	sourceSubnet, err := common.ConvertSubnetPathToAssociatedResource(*nsxSubnet.Path)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve SubnetPortSetting %s: %w", key, err)
	}
	// The mirror name may be generated or hashed. Its annotation retains the
	// source Subnet identity and the original NSX port setting ID.
	source := setting.Annotations[common.AnnotationAssociatedResource]
	portSettingID, matchesSubnet := strings.CutPrefix(source, sourceSubnet+":")
	if !matchesSubnet || portSettingID == "" {
		return nil, fmt.Errorf("SubnetPortSetting %s has no source identity for selected Subnet %s", key, *nsxSubnet.Path)
	}
	if strings.Contains(portSettingID, "/") || portSettingID == "." || portSettingID == ".." {
		return nil, fmt.Errorf("SubnetPortSetting %s has invalid source port setting ID %q", key, portSettingID)
	}
	return common.String(fmt.Sprintf("%s/port-settings/%s", *nsxSubnet.Path, portSettingID)), nil
}

// SavedPortAddressBindings translates SubnetPort status to address bindings without CIDR prefixes.
func SavedPortAddressBindings(network v1alpha1.NetworkInterfaceConfig) []v1alpha1.PortAddressBinding {
	var bindings []v1alpha1.PortAddressBinding
	for _, address := range network.IPAddresses {
		if address.IPAddress != "" {
			ip, _, _ := strings.Cut(address.IPAddress, "/")
			bindings = append(bindings, v1alpha1.PortAddressBinding{IPAddress: ip, MACAddress: network.MACAddress})
		}
	}
	return bindings
}

func savedNSXAddressBindings(network v1alpha1.NetworkInterfaceConfig) []model.PortAddressBindingEntry {
	var bindings []model.PortAddressBindingEntry
	for _, binding := range SavedPortAddressBindings(network) {
		bindings = append(bindings, model.PortAddressBindingEntry{IpAddress: &binding.IPAddress, MacAddress: &binding.MACAddress})
	}
	return bindings
}

// GetPodRestoreStatus translates the network state persisted on a realized Pod.
// It deliberately does not set Ready; only a successful NSX restore can do that.
func GetPodRestoreStatus(pod *corev1.Pod) v1alpha1.SubnetPortStatus {
	status := v1alpha1.SubnetPortStatus{
		Attachment: v1alpha1.PortAttachment{ID: pod.Annotations[common.AnnotationAttachment]},
		NetworkInterfaceConfig: v1alpha1.NetworkInterfaceConfig{
			MACAddress: pod.Annotations[common.AnnotationPodMAC],
		},
	}
	for _, ip := range pod.Status.PodIPs {
		status.NetworkInterfaceConfig.IPAddresses = append(status.NetworkInterfaceConfig.IPAddresses, v1alpha1.NetworkInterfaceIPAddress{IPAddress: ip.IP})
	}
	if len(status.NetworkInterfaceConfig.IPAddresses) == 0 && pod.Status.PodIP != "" {
		status.NetworkInterfaceConfig.IPAddresses = []v1alpha1.NetworkInterfaceIPAddress{{IPAddress: pod.Status.PodIP}}
	}
	return status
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

func (service *SubnetPortService) BuildSubnetPortIdAndName(obj *metav1.ObjectMeta, namespaceUID types.UID, stsUID string, podInfo ...string) (string, string) {
	existingSubnetPort, err := service.SubnetPortStore.GetVpcSubnetPortByUID(obj.GetUID())
	if err == nil && existingSubnetPort != nil {
		return *existingSubnetPort.Id, *existingSubnetPort.DisplayName
	}

	targetPodName := obj.Name
	if len(podInfo) > 0 && podInfo[0] != "" {
		targetPodName = podInfo[0]
	}
	var targetPodUID string
	if len(podInfo) > 1 && podInfo[1] != "" {
		targetPodUID = podInfo[1]
	}

	// For Pod-owned SubnetPorts: if an existing NSX port matches the Pod's UID (e.g. from Legacy mode
	// or migration), reuse that port so that the attachment ID is not duplicated.
	if targetPodUID != "" {
		if existingPort, err := service.SubnetPortStore.GetVpcSubnetPortByUID(types.UID(targetPodUID)); err == nil && existingPort != nil {
			log.Info("Reusing existing SubnetPort for Pod",
				"podName", targetPodName, "podUID", targetPodUID, "portID", *existingPort.Id)
			return *existingPort.Id, *existingPort.DisplayName
		}
	}

	// For StatefulSet pods: check if a SubnetPort with the same StatefulSet UID and pod name exists
	// Note: STS UID is globally unique, so we only need to check pod name
	// Only reuse if StatefulSet pod SubnetPort feature is enabled
	enableStsFeature := nsx.StatefulSetPodSubnetPortFeatureEnabled(service.NSXClient, service.NSXConfig)
	if enableStsFeature {
		if port := service.GetExistingSubnetPortForStatefulSetPod(targetPodName, stsUID); port != nil {
			log.Info("Reusing existing SubnetPort for StatefulSet pod",
				"podName", targetPodName, "stsUID", stsUID, "portID", *port.Id)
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

func (service *SubnetPortService) buildExternalAddressBinding(sp *v1alpha1.SubnetPort, nsxSubnet *model.VpcSubnet, restoreMode bool) (*model.ExternalAddressBinding, error) {
	if sp.Spec.InterfaceIPType == v1alpha1.IPAddressTypeIPv6 {
		// IPv6 is not supported in ExternalAddressBinding
		return nil, nil
	}
	if nsxSubnet != nil && nsxSubnet.AccessMode != nil && strings.EqualFold(*nsxSubnet.AccessMode, model.VpcSubnet_ACCESS_MODE_PUBLIC) {
		// Public Subnet is not supported in ExternalAddressBinding
		return nil, nil
	}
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
		if ipAllocationModel == nil || ipAllocationModel.Path == nil || *ipAllocationModel.Path == "" {
			return nil, fmt.Errorf("NSX IPAddressAllocation for %s/%s is unavailable", addressBinding.Namespace, addressBinding.Spec.IPAddressAllocationName)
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

func (service *SubnetPortService) buildReusedSubnetPort(subnetPort *v1alpha1.SubnetPort, existingPort *model.VpcSubnetPort, nsxSubnet *model.VpcSubnet, labels *map[string]string) (*model.VpcSubnetPort, error) {
	if existingPort == nil || existingPort.Id == nil || existingPort.ParentPath == nil {
		return nil, errors.New("existing port or port ID/Path is nil")
	}
	namespace := &corev1.Namespace{}
	namespacedName := types.NamespacedName{
		Name: subnetPort.Namespace,
	}
	if err := service.Client.Get(context.Background(), namespacedName, namespace); err != nil {
		return nil, err
	}
	namespaceUid := namespace.UID

	nsxSubnetPortID := *existingPort.Id
	nsxSubnetPortName := service.BuildSubnetPortName(&subnetPort.ObjectMeta)
	nsxSubnetPortPath := fmt.Sprintf("%s/ports/%s", *nsxSubnet.Path, nsxSubnetPortID)

	tags := util.BuildBasicTags(getCluster(service), subnetPort, namespaceUid)
	// For VM subnet ports, we filter out tags with scope NamespaceUID and Namespace.
	var tagsFiltered []model.Tag
	for _, tag := range tags {
		if *tag.Scope == common.TagScopeNamespaceUID || *tag.Scope == common.TagScopeNamespace {
			continue
		}
		tagsFiltered = append(tagsFiltered, tag)
	}
	if labels != nil {
		labelKeys := make([]string, 0, len(*labels))
		for k := range *labels {
			labelKeys = append(labelKeys, k)
		}
		sort.Strings(labelKeys)
		for _, k := range labelKeys {
			if common.IsNCPReservedTagScope(k) {
				continue
			}
			tagsFiltered = append(tagsFiltered, model.Tag{
				Scope: common.String(k),
				Tag:   common.String((*labels)[k]),
			})
		}
	}
	if util.IsCPVM(subnetPort.Labels) && existingPort != nil {
		// Record the original CR UID in TagScopeOriginCRUID so the port can be identified and reclaimed
		// by its pre-upgrade owner during rollback or disaster restore.
		originCRUID := nsxutil.FindTag(existingPort.Tags, common.TagScopeOriginCRUID)
		if originCRUID == "" {
			originCRUID = nsxutil.FindTag(existingPort.Tags, common.TagScopeSubnetPortCRUID)
		}
		if originCRUID != "" {
			tagsFiltered = append(tagsFiltered, model.Tag{
				Scope: common.String(common.TagScopeOriginCRUID),
				Tag:   common.String(originCRUID),
			})
		}
	}

	desiredPort := &model.VpcSubnetPort{
		Id:              &nsxSubnetPortID,
		DisplayName:     &nsxSubnetPortName,
		Path:            &nsxSubnetPortPath,
		ParentPath:      existingPort.ParentPath,
		Tags:            tagsFiltered,
		Attachment:      existingPort.Attachment,
		AddressBindings: existingPort.AddressBindings,
		// Preserve backend state; nil remains nil on NSX versions without this field.
		StaticIpAllocationType: existingPort.StaticIpAllocationType,
		ExternalAddressBinding: existingPort.ExternalAddressBinding,
	}
	return desiredPort, nil
}
