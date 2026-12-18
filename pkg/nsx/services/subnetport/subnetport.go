/* Copyright © 2023 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package subnetport

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	mpmodel "github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/realizestate"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	log                    = logger.Log
	ResourceTypeSubnetPort = servicecommon.ResourceTypeSubnetPort
	MarkedForDelete        = true
	IPReleaseTime          = 2 * time.Minute
)

type SubnetPortService struct {
	servicecommon.Service
	SubnetPortStore            *SubnetPortStore
	VPCService                 servicecommon.VPCServiceProvider
	IpAddressAllocationService servicecommon.IPAddressAllocationServiceProvider
	builder                    *servicecommon.PolicyTreeBuilder[*model.VpcSubnetPort]
}

// InitializeSubnetPort sync NSX resources.
func InitializeSubnetPort(service servicecommon.Service, vpcService servicecommon.VPCServiceProvider, ipAddressAllocationService servicecommon.IPAddressAllocationServiceProvider) (*SubnetPortService, error) {
	builder, _ := servicecommon.PolicyPathVpcSubnetPort.NewPolicyTreeBuilder()

	wg := sync.WaitGroup{}
	wgDone := make(chan bool)
	fatalErrors := make(chan error)

	wg.Add(1)

	subnetPortService := &SubnetPortService{
		Service:                    service,
		VPCService:                 vpcService,
		IpAddressAllocationService: ipAddressAllocationService,
		builder:                    builder,
	}

	subnetPortService.SubnetPortStore = setupStore()

	go subnetPortService.InitializeResourceStore(&wg, fatalErrors, ResourceTypeSubnetPort, nil, subnetPortService.SubnetPortStore)
	go func() {
		wg.Wait()
		close(wgDone)
	}()

	select {
	case <-wgDone:
		break
	case err := <-fatalErrors:
		return subnetPortService, err
	}

	return subnetPortService, nil
}

func setupStore() *SubnetPortStore {
	return &SubnetPortStore{
		ResourceStore: servicecommon.ResourceStore{
			Indexer: cache.NewIndexer(
				keyFunc,
				cache.Indexers{
					servicecommon.TagScopeSubnetPortCRUID: subnetPortIndexByCRUID,
					servicecommon.TagScopePodUID:          subnetPortIndexByPodUID,
					servicecommon.TagScopeVMNamespace:     subnetPortIndexNamespace,
					servicecommon.TagScopeNamespace:       subnetPortIndexPodNamespace,
					// Use Subnet Path instead of Subnet ID as shared Subnet ID on different VPC can be the same
					servicecommon.IndexKeySubnetPath:      subnetPortIndexBySubnetPath,
					servicecommon.TagScopeStatefulSetUID:  subnetPortIndexByStatefulSetUID,
					servicecommon.TagScopeStatefulSetName: subnetPortIndexByStatefulSetName,
					servicecommon.IndexKeyAllStsPorts:     subnetPortIndexBySts,
				}),
			BindingType: model.VpcSubnetPortBindingType(),
		}}
}

func (service *SubnetPortService) portAlreadyRealized(obj interface{}, nsxSubnetPort *model.VpcSubnetPort) bool {
	switch o := obj.(type) {
	case *v1alpha1.SubnetPort:
		// In the scale case, the port's realized binding may not be set immediately after port creation, so need to check it.
		if v := nsxSubnetPort.Attachment.AllocateAddresses; v != nil && (*v == "BOTH" || *v == "IP_POOL") {
			if len(o.Status.NetworkInterfaceConfig.IPAddresses) == 0 || o.Status.NetworkInterfaceConfig.IPAddresses[0].IPAddress == "" {
				return false
			}
		}
		if v := nsxSubnetPort.Attachment.AllocateAddresses; v != nil && (*v == "BOTH" || *v == "MAC_POOL") {
			if o.Status.NetworkInterfaceConfig.MACAddress == "" {
				return false
			}
		}
		for _, cond := range o.Status.Conditions {
			if cond.Reason == "SubnetPortReady" && cond.Status == v1.ConditionTrue && len(o.Status.Attachment.ID) > 0 && len(o.Status.NetworkInterfaceConfig.IPAddresses) > 0 && o.Status.NetworkInterfaceConfig.IPAddresses[0].Gateway != "" {
				return true
			}
		}
	case *v1.Pod:
		annotations := o.GetAnnotations()
		if annotations != nil {
			if _, exist := annotations[servicecommon.AnnotationPodMAC]; exist {
				return true
			}
		}
	}
	return false
}

func (service *SubnetPortService) CreateOrUpdateSubnetPort(obj interface{}, nsxSubnet *model.VpcSubnet, contextID string, tags *map[string]string, isVmSubnetPort bool, restoreMode bool) (*model.SegmentPortState, bool, error) {
	var uid string
	switch o := obj.(type) {
	case *v1alpha1.SubnetPort:
		uid = string(o.UID)
	case *v1.Pod:
		uid = string(o.UID)
	}
	log.Info("Creating or updating subnetport", "nsxSubnetPort.Id", uid, "nsxSubnetPath", *nsxSubnet.Path)
	enableDHCP := util.NSXSubnetDHCPEnabled(nsxSubnet)
	nsxSubnetPort, err := service.buildSubnetPort(obj, nsxSubnet, contextID, tags, isVmSubnetPort, restoreMode)
	if err != nil {
		log.Error(err, "failed to build NSX subnet port", "nsxSubnetPort.Id", uid, "*nsxSubnet.Path", *nsxSubnet.Path, "contextID", contextID)
		return nil, false, err
	}
	existingSubnetPort := service.SubnetPortStore.GetByKey(*nsxSubnetPort.Id)
	isChanged := true
	if existingSubnetPort != nil {
		// The existing port's attachment ID should not be changed in any case.
		if existingSubnetPort.Attachment != nil {
			nsxSubnetPort.Attachment.Id = existingSubnetPort.Attachment.Id
		}
		nsxSubnetPort.AddressBindings = mergeSubnetPortAddressBinding(existingSubnetPort.AddressBindings, nsxSubnetPort.AddressBindings)
		isChanged = servicecommon.CompareResource(SubnetPortToComparable(existingSubnetPort), SubnetPortToComparable(nsxSubnetPort))
	}
	subnetInfo, err := servicecommon.ParseVPCResourcePath(*nsxSubnet.Path)
	if err != nil {
		return nil, false, err
	}
	if !isChanged {
		log.Info("NSX subnet port not changed, skipping the update", "nsxSubnetPort.Id", nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		if !restoreMode && service.portAlreadyRealized(obj, nsxSubnetPort) {
			log.Debug("The subnet port is already realized, skip checking the state", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
			return nil, enableDHCP, nil
		}
	} else {
		log.Info("Updating the NSX subnet port", "existingSubnetPort", existingSubnetPort, "desiredSubnetPort", nsxSubnetPort)
		err = service.NSXClient.PortClient.Patch(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, *nsxSubnetPort.Id, *nsxSubnetPort)
		err = nsxutil.TransNSXApiError(err)
		if err != nil {
			log.Error(err, "failed to create or update subnet port", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
			return nil, false, err
		}
		err = service.SubnetPortStore.Apply(nsxSubnetPort)
		if err != nil {
			return nil, false, err
		}
		if existingSubnetPort != nil {
			log.Info("Updated NSX subnet port", "nsxSubnetPort.Path", *nsxSubnetPort.Path)
		} else {
			log.Info("Created NSX subnet port", "nsxSubnetPort.Path", *nsxSubnetPort.Path)
		}
	}
	nsxSubnetPortState, err := service.CheckSubnetPortState(obj, *nsxSubnet.Path)
	if err != nil {
		if nsxutil.IsRealizeStateError(err) {
			log.Error(err, "check and update NSX subnet port state failed, would retry with delay", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		} else {
			log.Error(err, "check and update NSX subnet port state failed, would retry exponentially", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		}
		return nil, false, err
	}
	createdNSXSubnetPort, err := service.NSXClient.PortClient.Get(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, *nsxSubnetPort.Id)
	if err != nil {
		log.Error(err, "check and update NSX subnet port failed, would retry exponentially", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		return nil, false, err
	}
	err = service.SubnetPortStore.Apply(&createdNSXSubnetPort)
	if err != nil {
		return nil, false, err
	}
	if isChanged {
		log.Info("Successfully created or updated subnetport", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPortState", nsxSubnetPortState)
	} else {
		log.Info("Subnetport already existed", "subnetport", *nsxSubnetPort.Id, "nsxSubnetPortState", nsxSubnetPortState)
	}
	return nsxSubnetPortState, enableDHCP, nil
}

func mergeSubnetPortAddressBinding(existingAddressBinding []model.PortAddressBindingEntry, desiredAddressBinding []model.PortAddressBindingEntry) []model.PortAddressBindingEntry {
	// For restored SubnetPort, the addressbinding of the existing SubnetPort may be different with the one generated by buildSubnetPort
	// Especially for allocate_addresses BOTH, updating a SubnetPort with both IP/MAC to a SubnetPort with IP only will get realization error
	// "Modifying MAC address bindings of LogicalPort InternalLogicalPort/xxx is not allowed as they were allocated from MAC Pool."
	// Keep the existing addressbinding if the desired SubnetPort does not have the field.
	if len(existingAddressBinding) > 0 && len(desiredAddressBinding) == 0 {
		desiredAddressBinding = existingAddressBinding
	}
	if len(existingAddressBinding) > 0 && len(desiredAddressBinding) > 0 {
		// Currently we only consider single AddressBinding in SubnetPort
		if desiredAddressBinding[0].IpAddress == nil && existingAddressBinding[0].IpAddress != nil {
			desiredAddressBinding[0].IpAddress = existingAddressBinding[0].IpAddress
		}
		if desiredAddressBinding[0].MacAddress == nil && existingAddressBinding[0].MacAddress != nil {
			desiredAddressBinding[0].MacAddress = existingAddressBinding[0].MacAddress
		}
	}
	return desiredAddressBinding
}

// CheckSubnetPortState will check the port realized status then get the port state to prepare the CR status.
func (service *SubnetPortService) CheckSubnetPortState(obj interface{}, nsxSubnetPath string) (*model.SegmentPortState, error) {
	var objMeta metav1.ObjectMeta
	switch o := obj.(type) {
	case *v1alpha1.SubnetPort:
		objMeta = o.ObjectMeta
	case *v1.Pod:
		objMeta = o.ObjectMeta
	}

	nsxSubnetPort, err := service.SubnetPortStore.GetVpcSubnetPortByUID(objMeta.UID)
	if err != nil {
		return nil, err
	}
	if nsxSubnetPort == nil {
		return nil, errors.New("failed to get subnet port from store")
	}

	portID := *nsxSubnetPort.Id
	realizeService := realizestate.InitializeRealizeState(service.Service)

	if err := realizeService.CheckRealizeState(util.NSXTRealizeRetry, *nsxSubnetPort.Path, []string{}); err != nil {
		log.Error(err, "Failed to get realized status", "nsxSubnetPortPath", *nsxSubnetPort.Path)
		if nsxutil.IsRealizeStateError(err) {
			realizedStateErr := err.(*nsxutil.RealizeStateError)
			if realizedStateErr.GetCode() == nsxutil.IPAllocationErrorCode {
				service.updateExhaustedSubnet(nsxSubnetPath)
			}
			log.Error(err, "The created SubnetPort is in error realization state, cleaning the resource", "SubnetPort", portID)
			// only recreate subnet port on RealizationErrorStateError.
			if err := service.DeleteSubnetPortById(portID); err != nil {
				log.Error(err, "Cleanup error SubnetPort failed", "SubnetPort", portID)
				return nil, err
			}
		}
		return nil, err
	}
	// TODO: avoid to get subnetport state again if we already got it.
	nsxPortState, err := service.GetSubnetPortState(portID, nsxSubnetPath)
	if err != nil {
		return nil, err
	}
	log.Info("Got the NSX subnet port state", "nsxPortState.RealizedBindings", nsxPortState.RealizedBindings, "uid", portID)
	return nsxPortState, nil
}

func (service *SubnetPortService) GetSubnetPortState(nsxSubnetPortID string, nsxSubnetPath string) (*model.SegmentPortState, error) {
	subnetInfo, _ := servicecommon.ParseVPCResourcePath(nsxSubnetPath)
	nsxSubnetPortState, err := service.NSXClient.PortStateClient.Get(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, nsxSubnetPortID, nil, nil)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "failed to get subnet port state", "nsxSubnetPortID", nsxSubnetPortID, "nsxSubnetPath", nsxSubnetPath)
		return nil, err
	}
	return &nsxSubnetPortState, nil
}

func (service *SubnetPortService) ClearExternalAddressBinding(port *model.VpcSubnetPort) error {
	if port.Path == nil || port.Id == nil {
		return errors.New("NSX subnet port path or ID is missing")
	}
	info, err := servicecommon.ParseVPCResourcePath(*port.Path)
	if err != nil {
		return err
	}
	client := service.NSXClient.PortClient
	desired := *port
	desired.ExternalAddressBinding = nil
	if err := client.Patch(info.OrgID, info.ProjectID, info.VPCID, info.ParentID, *port.Id, desired); err != nil {
		return nsxutil.TransNSXApiError(err)
	}
	// Confirm NSX cleared the binding before GC tries to delete the allocation.
	updated, err := client.Get(info.OrgID, info.ProjectID, info.VPCID, info.ParentID, *port.Id)
	if err != nil {
		return nsxutil.TransNSXApiError(err)
	}
	if updated.ExternalAddressBinding != nil {
		return fmt.Errorf("NSX subnet port %s still has an external address binding", *port.Path)
	}
	return service.SubnetPortStore.Apply(&updated)
}

func (service *SubnetPortService) DeleteSubnetPort(nsxSubnetPort *model.VpcSubnetPort) error {
	if nsxSubnetPort == nil {
		return errors.New("subnet port is nil")
	}
	if nsxSubnetPort.Path == nil {
		return errors.New("subnet port path is nil")
	}
	if nsxSubnetPort.Id == nil {
		return errors.New("subnet port id is nil")
	}
	subnetPortInfo, err := servicecommon.ParseVPCResourcePath(*nsxSubnetPort.Path)
	if err != nil {
		log.Error(err, "failed to parse subnet port path", "path", *nsxSubnetPort.Path)
		return err
	}
	err = service.NSXClient.PortClient.Delete(subnetPortInfo.OrgID, subnetPortInfo.ProjectID, subnetPortInfo.VPCID, subnetPortInfo.ParentID, *nsxSubnetPort.Id)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		log.Error(err, "failed to delete nsxSubnetPort", "nsxSubnetPort.Path", *nsxSubnetPort.Path)
		return err
	}
	if err = service.SubnetPortStore.Delete(*nsxSubnetPort.Id); err != nil {
		return err
	}
	log.Info("Successfully deleted nsxSubnetPort", "nsxSubnetPortID", *nsxSubnetPort.Id)
	return nil
}

func (service *SubnetPortService) DeleteSubnetPortById(portID string) error {
	nsxSubnetPort := service.SubnetPortStore.GetByKey(portID)
	if nsxSubnetPort == nil || nsxSubnetPort.Id == nil {
		log.Info("NSX subnet port is not found in store, skip deleting it", "id", portID)
		return nil
	}
	return service.DeleteSubnetPort(nsxSubnetPort)
}

func (service *SubnetPortService) ListNSXSubnetPortIDForCR() sets.Set[string] {
	log.Trace("Listing subnet port CR UIDs")
	subnetPortSet := sets.New[string]()
	for _, subnetPortCRUid := range service.SubnetPortStore.ListIndexFuncValues(servicecommon.TagScopeSubnetPortCRUID).UnsortedList() {
		subnetPortIDs, _ := service.SubnetPortStore.IndexKeys(servicecommon.TagScopeSubnetPortCRUID, subnetPortCRUid)
		subnetPortSet.Insert(subnetPortIDs...)
	}
	return subnetPortSet
}

func (service *SubnetPortService) ListNSXSubnetPortIDForPod() sets.Set[string] {
	log.Trace("Listing pod UIDs")
	subnetPortSet := sets.New[string]()
	for _, podUID := range service.SubnetPortStore.ListIndexFuncValues(servicecommon.TagScopePodUID).UnsortedList() {
		subnetPortIDs, _ := service.SubnetPortStore.IndexKeys(servicecommon.TagScopePodUID, podUID)
		subnetPortSet.Insert(subnetPortIDs...)
	}
	return subnetPortSet
}

func (service *SubnetPortService) GetSubnetPathForSubnetPortFromStore(crUid types.UID) string {
	existingSubnetPort, err := service.SubnetPortStore.GetVpcSubnetPortByUID(crUid)
	if err != nil {
		log.Error(err, "Failed to use the CR UID to search VpcSubnetPort, return ''", "CR UID", crUid)
		return ""
	}
	if existingSubnetPort == nil {
		log.Info("SubnetPort is not found in store", "CR UID", crUid)
		return ""
	}
	if existingSubnetPort.ParentPath == nil {
		log.Info("SubnetPort has not set the VpcSubnet path", "CR UID", crUid, "Id", *existingSubnetPort.Id)
		return ""
	}
	return *existingSubnetPort.ParentPath
}

func (service *SubnetPortService) GetPortsOfSubnet(subnetPath string) (ports []*model.VpcSubnetPort) {
	subnetPortList := service.SubnetPortStore.GetByIndex(servicecommon.IndexKeySubnetPath, subnetPath)
	return subnetPortList
}

func (service *SubnetPortService) ListSubnetPortIDsFromCRs(ctx context.Context) (sets.Set[string], error) {
	subnetPortList := &v1alpha1.SubnetPortList{}
	err := service.Client.List(ctx, subnetPortList)
	if err != nil {
		log.Error(err, "failed to list SubnetPort CR")
		return nil, err
	}

	crSubnetPortIDsSet := sets.New[string]()
	for _, subnetPort := range subnetPortList.Items {
		vpcSubnetPort, err := service.SubnetPortStore.GetVpcSubnetPortByUID(subnetPort.UID)
		if err != nil {
			log.Error(err, "Failed to get VpcSubnetPort by SubnetPort CR", "CR UID", subnetPort.UID)
			continue
		}
		if vpcSubnetPort != nil {
			crSubnetPortIDsSet.Insert(*vpcSubnetPort.Id)
		}
	}
	return crSubnetPortIDsSet, nil
}

func (service *SubnetPortService) ListSubnetPortByName(ns string, name string) []*model.VpcSubnetPort {
	var result []*model.VpcSubnetPort
	// Get all the SubnetPorts in the namespace, including VM and Pod(image fetcher) SubnetPorts
	vmSubnetPorts := service.SubnetPortStore.GetByIndex(servicecommon.TagScopeVMNamespace, ns)
	podSubnetPorts := service.SubnetPortStore.GetByIndex(servicecommon.TagScopeNamespace, ns)
	subnetPorts := append(vmSubnetPorts, podSubnetPorts...)
	for _, subnetport := range subnetPorts {
		tagName := nsxutil.FindTag(subnetport.Tags, servicecommon.TagScopeSubnetPortCRName)
		if tagName == name {
			result = append(result, subnetport)
		}
	}
	return result
}

func (service *SubnetPortService) ListSubnetPortByPodName(ns string, name string) []*model.VpcSubnetPort {
	var result []*model.VpcSubnetPort
	if service.SubnetPortStore == nil {
		return result
	}
	subnetports := service.SubnetPortStore.GetByIndex(servicecommon.TagScopeNamespace, ns)
	for _, subnetport := range subnetports {
		tagname := nsxutil.FindTag(subnetport.Tags, servicecommon.TagScopePodName)
		if tagname == name {
			result = append(result, subnetport)
		}
	}
	return result
}

func (service *SubnetPortService) ResetSubnetTotalIP(path string) {
	obj, ok := service.SubnetPortStore.PortCountInfo.Load(path)
	if !ok {
		log.Info("No SubnetPort count info for the Subnet, no need to reset totalIP", "nsxSubnetPath", path)
		return
	}
	info := obj.(*CountInfo)
	info.lock.Lock()
	defer info.lock.Unlock()
	info.totalIP = 0
}

func (service *SubnetPortService) ListSubnetPortByStsName(ns string, stsName string) []*model.VpcSubnetPort {
	var result []*model.VpcSubnetPort
	if service.SubnetPortStore == nil {
		return result
	}
	subnetports := service.SubnetPortStore.GetByIndex(servicecommon.TagScopeStatefulSetName, stsName)
	for _, subnetport := range subnetports {
		tagname := nsxutil.FindTag(subnetport.Tags, servicecommon.TagScopeNamespace)
		if tagname == ns {
			result = append(result, subnetport)
		}
	}
	return result
}

func (service *SubnetPortService) ListSubnetPortByStsUid(ns string, stsUid string) []*model.VpcSubnetPort {
	var result []*model.VpcSubnetPort
	if service.SubnetPortStore == nil {
		return result
	}
	subnetports := service.SubnetPortStore.GetByIndex(servicecommon.TagScopeStatefulSetUID, stsUid)
	for _, subnetport := range subnetports {
		tagname := nsxutil.FindTag(subnetport.Tags, servicecommon.TagScopeNamespace)
		if tagname == ns {
			result = append(result, subnetport)
		}
	}
	return result
}

// AllocatePortFromSubnet checks the number of SubnetPorts on the Subnet.
// If the Subnet has capacity for the new SubnetPorts, it will increase
// the number of SubnetPort under creation and return true.
func (service *SubnetPortService) AllocatePortFromSubnet(subnet *model.VpcSubnet, sharedSubnet bool) (bool, error) {
	dhcpMode := "DHCP_DEACTIVATED"
	subnetInfo, _ := servicecommon.ParseVPCResourcePath(*subnet.Path)
	if subnet.SubnetDhcpConfig != nil && subnet.SubnetDhcpConfig.Mode != nil {
		dhcpMode = *subnet.SubnetDhcpConfig.Mode
	}
	// For DHCP Deactivated mode Subnet, if staticIpAllocation enable:false, skip check IP count
	// and always return true
	staticIpAllocationEnabled := false
	if dhcpMode == "DHCP_DEACTIVATED" {
		if subnet.AdvancedConfig != nil && subnet.AdvancedConfig.StaticIpAllocation != nil && subnet.AdvancedConfig.StaticIpAllocation.Enabled != nil {
			staticIpAllocationEnabled = *subnet.AdvancedConfig.StaticIpAllocation.Enabled
		}
		if !staticIpAllocationEnabled {
			// for staticIpAllocation enable:false case, it can create SubnetPort and skip check the IP count
			return true, nil
		}
	}

	info := &CountInfo{}
	obj, ok := service.SubnetPortStore.PortCountInfo.LoadOrStore(*subnet.Path, info)
	info = obj.(*CountInfo)

	info.lock.Lock()
	defer info.lock.Unlock()

	var allocatedIPNumber int
	// For DHCP Server mode Subnet, get total IPs from DHCP IP Pool from NSX each time
	// since user might update reservedIPRanges for the subnet and it impacts the DHCP Pool size
	if dhcpMode == "DHCP_SERVER" {
		dhcpServerStats, err := service.NSXClient.DhcpServerConfigStatsClient.Get(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, nil, nil, nil, nil, nil, nil, nil)
		if err != nil {
			log.Error(err, "Failed to get Subnet dhcp-server-config stats", "Subnet", *subnet.Path)
			return false, err
		}
		if len(dhcpServerStats.IpPoolStats) > 0 && dhcpServerStats.IpPoolStats[0].PoolSize != nil {
			info.totalIP = int(*dhcpServerStats.IpPoolStats[0].PoolSize)
		}
		if sharedSubnet && len(dhcpServerStats.IpPoolStats) > 0 && dhcpServerStats.IpPoolStats[0].AllocatedNumber != nil {
			allocatedIPNumber = int(*dhcpServerStats.IpPoolStats[0].AllocatedNumber)
		}
	}
	// When SubnetIPReservation is created/deleted, we will reset the info.totalIP and
	// expect the totalIP is updated from NSX ip pool API
	// For shared Subnet, user can create IPReservation and SubnetPort from NSX side.
	// We call NSX ip pool API to for latest total ip and requested ip.
	if (!ok || info.totalIP == 0 || sharedSubnet) && dhcpMode == "DHCP_DEACTIVATED" {
		// For DHCP Deactivated mode Subnet, get total IPs from IP pool static-ipv4-default
		// only get Subnet total IPs from static IP Pool if staticIpAllocation enabled
		if staticIpAllocationEnabled {
			staticIPPool, err := service.NSXClient.IPPoolClient.Get(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, "static-ipv4-default")
			if err != nil {
				log.Error(err, "Failed to get Subnet static IP Pool static-ipv4-default", "Subnet", *subnet.Path)
				return false, err
			}
			if staticIPPool.PoolUsage != nil && staticIPPool.PoolUsage.TotalIps != nil {
				info.totalIP = int(*staticIPPool.PoolUsage.TotalIps)
			}
			if sharedSubnet && staticIPPool.PoolUsage != nil && staticIPPool.PoolUsage.RequestedIpAllocations != nil {
				allocatedIPNumber = int(*staticIPPool.PoolUsage.RequestedIpAllocations)
			}
		}
	}
	if !ok && dhcpMode == "DHCP_RELAY" {
		// For DHCP Relay mode Subnet, assume 4 reserved IPs
		var totalIP int
		if subnet.Ipv4SubnetSize != nil {
			totalIP = int(*subnet.Ipv4SubnetSize)
		}
		if len(subnet.IpAddresses) > 0 {
			// totalIP will be overrided if IpAddresses are specified.
			totalIP, _ = util.CalculateIPFromCIDRs(subnet.IpAddresses)
		}
		// NSX reserves 4 ip addresses in each subnet for network address, gateway address,
		// dhcp server address and broadcast address.
		info.totalIP = totalIP - 4
	}

	if time.Since(info.exhaustedCheckTime) < IPReleaseTime {
		return false, nil
	}

	existingPortCount := len(service.GetPortsOfSubnet(*subnet.Path))
	// A shared Subnet can be used by other supervisors or other places where SubnetPort
	// is created and not in operator cache.
	// For DHCPServer Subnet, the allocated IP number wont change before the VM request IP
	// from the DHCPServer.
	// Thus we use the max number of port record in store and allocated number from API to
	// reduce the possibility to create SubnetPort on a Subnet without available IP
	if sharedSubnet {
		existingPortCount = max(existingPortCount, allocatedIPNumber)
	}
	// Number of SubnetPorts on the Subnet includes the SubnetPorts under creation
	// and the SubnetPorts already created
	if info.dirtyCount+existingPortCount < info.totalIP {
		info.dirtyCount += 1
		log.Trace("Allocate Subnetport to Subnet", "Subnet", *subnet.Path, "dirtyPortCount", info.dirtyCount, "existingPortCount", existingPortCount)
		return true, nil
	}
	return false, nil
}

func (service *SubnetPortService) updateExhaustedSubnet(path string) {
	obj, ok := service.SubnetPortStore.PortCountInfo.Load(path)
	if !ok {
		log.Error(nil, "No SubnetPort created on the exhausted Subnet", "nsxSubnetPath", path)
		return
	}
	info := obj.(*CountInfo)
	info.lock.Lock()
	defer info.lock.Unlock()
	log.Trace("Mark Subnet as exhausted", "Subnet", path)
	info.exhaustedCheckTime = time.Now()
}

// ReleasePortInSubnet decreases the number of SubnetPort under creation.
func (service *SubnetPortService) ReleasePortInSubnet(path string) {
	obj, ok := service.SubnetPortStore.PortCountInfo.Load(path)
	if !ok {
		log.Error(nil, "Subnet does not have Subnetport to remove", "Subnet", path)
		return
	}
	info := obj.(*CountInfo)
	info.lock.Lock()
	defer info.lock.Unlock()
	if info.dirtyCount < 1 {
		log.Error(nil, "Subnet does not have Subnetport to remove", "Subnet", path)
		return
	}
	info.dirtyCount -= 1
	log.Trace("Release Subnetport from Subnet", "Subnet", path, "dirtyPortCount", info.dirtyCount)
}

// IsEmptySubnet check if there is any SubnetPort created or being creating on the Subnet.
func (service *SubnetPortService) IsEmptySubnet(path string) bool {
	portCount := len(service.GetPortsOfSubnet(path))
	obj, ok := service.SubnetPortStore.PortCountInfo.Load(path)
	if ok {
		info := obj.(*CountInfo)
		portCount += info.dirtyCount
	}
	return portCount < 1
}

func (service *SubnetPortService) DeletePortCount(path string) {
	log.Debug("Subnet is deleted from SubnetPort count record", "path", path)
	service.SubnetPortStore.PortCountInfo.Delete(path)
}

func (service *SubnetPortService) GetAllVIFs() (*VifStore, error) {
	vifStore := NewVifStore()
	pageSize := int64(1000)
	var allVIFs []mpmodel.VirtualNetworkInterface
	cursor := ""
	for {
		vifsPage, err := service.NSXClient.VifsClient.List(&cursor, nil, nil, nil, nil, &pageSize, nil, nil, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to list VIFs: %w", err)
		}
		allVIFs = append(allVIFs, vifsPage.Results...)
		if vifsPage.Cursor == nil || *vifsPage.Cursor == "" {
			break
		}
		cursor = *vifsPage.Cursor
	}
	for _, vif := range allVIFs {
		vifStore.Add(&vif)
	}
	log.Info("Initialized VIF store", "count", len(allVIFs))
	return &vifStore, nil
}
