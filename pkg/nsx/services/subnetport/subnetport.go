/*
Copyright © 2023 VMware, Inc. All Rights Reserved.

	SPDX-License-Identifier: Apache-2.0
*/
package subnetport

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	mpmodel "github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	controllercommon "github.com/vmware-tanzu/nsx-operator/pkg/controllers/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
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
	SegmentPortStore           *SegmentPortStore
	VPCService                 servicecommon.VPCServiceProvider
	IpAddressAllocationService servicecommon.IPAddressAllocationServiceProvider
	builder                    *servicecommon.PolicyTreeBuilder[*model.VpcSubnetPort]
	dnsDomainCacheOnce         sync.Once
	dnsDomainCache             *dnsDomainCache
}

// InitializeSubnetPort sync NSX resources.
func InitializeSubnetPort(service servicecommon.Service, vpcService servicecommon.VPCServiceProvider, ipAddressAllocationService servicecommon.IPAddressAllocationServiceProvider) (*SubnetPortService, error) {
	builder, _ := servicecommon.PolicyPathVpcSubnetPort.NewPolicyTreeBuilder()

	wg := sync.WaitGroup{}
	fatalErrors := make(chan error, 2)

	wg.Add(2)

	subnetPortService := &SubnetPortService{
		Service:                    service,
		VPCService:                 vpcService,
		IpAddressAllocationService: ipAddressAllocationService,
		builder:                    builder,
	}

	subnetPortService.SubnetPortStore = setupStore()
	subnetPortService.SegmentPortStore = setupSegmentPortStore()

	go subnetPortService.InitializeResourceStore(&wg, fatalErrors, ResourceTypeSubnetPort, nil, subnetPortService.SubnetPortStore)
	go subnetPortService.InitializeResourceStore(&wg, fatalErrors, servicecommon.ResourceTypeSegmentPort, nil, subnetPortService.SegmentPortStore)
	wg.Wait()
	close(fatalErrors)

	var initErr error
	for err := range fatalErrors {
		initErr = errors.Join(initErr, err)
	}

	return subnetPortService, initErr
}

func setupStore() *SubnetPortStore {
	return &SubnetPortStore{
		ResourceStore: servicecommon.ResourceStore{
			Indexer: cache.NewIndexer(
				keyFunc,
				// TagScopeOriginCRUID indexes migrated/reclaimed ports during Supervisor 2.0 migration, rollback, and restore.
				cache.Indexers{
					servicecommon.TagScopeSubnetPortCRUID: subnetPortIndexByCRUID,
					servicecommon.TagScopeOriginCRUID:     subnetPortIndexByOriginCRUID,
					servicecommon.TagScopePodUID:          subnetPortIndexByPodUID,
					servicecommon.TagScopeVMNamespace:     subnetPortIndexNamespace,
					servicecommon.TagScopeNamespace:       subnetPortIndexPodNamespace,
					// Use Subnet Path instead of Subnet ID as shared Subnet ID on different VPC can be the same
					servicecommon.IndexKeySubnetPath:      subnetPortIndexBySubnetPath,
					servicecommon.TagScopeStatefulSetUID:  subnetPortIndexByStatefulSetUID,
					servicecommon.TagScopeStatefulSetName: subnetPortIndexByStatefulSetName,
					servicecommon.IndexKeyAllStsPorts:     subnetPortIndexBySts,
					servicecommon.IndexKeyAttachmentID:    subnetPortIndexByAttachmentID,
				}),
			BindingType: model.VpcSubnetPortBindingType(),
		}}
}

// allIPAddressesRealized reports whether every expected address has landed, not just the first.
func allIPAddressesRealized(ipAddresses []v1alpha1.NetworkInterfaceIPAddress, expectedCount int) bool {
	if len(ipAddresses) < expectedCount {
		return false
	}
	for _, ipConfig := range ipAddresses {
		if ipConfig.IPAddress == "" {
			return false
		}
	}
	return true
}

func (service *SubnetPortService) portAlreadyRealized(obj interface{}, nsxSubnetPort *model.VpcSubnetPort) bool {
	switch o := obj.(type) {
	case *v1alpha1.SubnetPort:
		// A Ready Pod port may still describe the attachment from before a
		// recreation. Read the realized state before reusing its network status.
		if controllercommon.GetPodNameForSubnetPort(o) != "" && (nsxSubnetPort.Attachment == nil ||
			nsxSubnetPort.Attachment.Id == nil || o.Status.Attachment.ID == "" || o.Status.Attachment.ID != *nsxSubnetPort.Attachment.Id) {
			return false
		}
		// expectedIPCount is driven by StaticIPAllocationType, not InterfaceIPType: on a
		// mixed-mode Subnet a dual-stack port (InterfaceIPType IPv4IPv6) may statically
		// allocate only one family (e.g. StaticIPAllocationType IPv4), in which case only
		// one IP is ever realized via AllocateAddresses BOTH/IP_POOL - the other family
		// comes from DHCP/SLAAC and isn't tracked here.
		expectedIPCount := 1
		switch o.Spec.StaticIPAllocationType {
		case v1alpha1.StaticIPAllocationTypeIPv4IPv6:
			expectedIPCount = 2
		case "", v1alpha1.StaticIPAllocationTypeNone:
			// Not backfilled yet, or genuinely no static allocation (the AllocateAddresses
			// check below already ensures we only reach here when static allocation is
			// actually active) - fall back to InterfaceIPType as a best-effort default.
			if o.Spec.InterfaceIPType == v1alpha1.IPAddressTypeIPv4IPv6 {
				expectedIPCount = 2
			}
		}
		if len(o.Spec.AddressBindings) > expectedIPCount {
			expectedIPCount = len(o.Spec.AddressBindings)
		}
		// In the scale case, the port's realized binding may not be set immediately after port creation, so need to check it.
		if v := nsxSubnetPort.Attachment.AllocateAddresses; v != nil && (*v == "BOTH" || *v == "IP_POOL") {
			if !allIPAddressesRealized(o.Status.NetworkInterfaceConfig.IPAddresses, expectedIPCount) {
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
			// If annotation attachment ID is changed in restore mode, we need to update the annotation with the latest subnetport state
			if value, exist := annotations[servicecommon.AnnotationAttachment]; exist {
				if value == *nsxSubnetPort.Attachment.Id {
					return true
				}
			}
		}
	}
	return false
}

//go:noinline
func (service *SubnetPortService) CreateOrUpdateSubnetPort(obj interface{}, nsxSubnet *model.VpcSubnet, contextID string, tags *map[string]string, isVmSubnetPort bool, restoreMode bool, interfaceIPType v1alpha1.IPAddressType, dnsHostname string) (*model.SegmentPortState, error) {
	var uid string
	var attachmentID string
	switch o := obj.(type) {
	case *v1alpha1.SubnetPort:
		uid = string(o.UID)
		attachmentID = o.Status.Attachment.ID
	case *v1.Pod:
		uid = string(o.UID)
		if value, exist := o.Annotations[servicecommon.AnnotationAttachment]; exist {
			attachmentID = value
		}
	}
	log.Info("Creating or updating subnetport", "nsxSubnetPort.Id", uid, "nsxSubnetPath", *nsxSubnet.Path)
	nsxSubnetPort, err := service.buildSubnetPort(obj, nsxSubnet, contextID, tags, isVmSubnetPort, restoreMode, interfaceIPType)
	if err != nil {
		log.Error(err, "failed to build NSX subnet port", "nsxSubnetPort.Id", uid, "*nsxSubnet.Path", *nsxSubnet.Path, "contextID", contextID)
		return nil, err
	}
	existingSubnetPort := service.SubnetPortStore.GetByKey(*nsxSubnetPort.Id)
	if _, ok := obj.(*v1alpha1.SubnetPort); ok {
		if dnsHostname != "" {
			nsxSubnetPort.DnsHostname = &dnsHostname
		} else if existingSubnetPort != nil {
			nsxSubnetPort.DnsHostname = existingSubnetPort.DnsHostname
		}
	}

	isChanged := true
	if existingSubnetPort != nil {
		// The existing port's attachment ID should not be changed in any case.
		if existingSubnetPort.Attachment != nil {
			nsxSubnetPort.Attachment.Id = existingSubnetPort.Attachment.Id
			if sp, ok := obj.(*v1alpha1.SubnetPort); ok && controllercommon.GetPodNameForSubnetPort(sp) != "" &&
				contextID == "" && nsx.PodV2FeatureEnabled(service.NSXClient, service.NSXConfig) {
				// An unresolved Pod host must not clear a context already on the port.
				nsxSubnetPort.Attachment.ContextId = existingSubnetPort.Attachment.ContextId
			}
		}
		nsxSubnetPort.AddressBindings = mergeSubnetPortAddressBinding(existingSubnetPort.AddressBindings, nsxSubnetPort.AddressBindings)

		// When NSX IPv6/NsxVcfaAdoptionEnhancements is not enabled, NSX does not return StaticIpAllocationType (it remains nil).
		// If existingSubnetPort has a nil StaticIpAllocationType, set desired StaticIpAllocationType to nil as well
		// to avoid redundant port updates. This also ensures the backward compatibility with SubnetPort existing before NSX 9.2.
		if existingSubnetPort.StaticIpAllocationType == nil {
			nsxSubnetPort.StaticIpAllocationType = nil
		}

		// Keep migration history through normal updates, including after reuse is disabled.
		copyOriginCRUID(existingSubnetPort, nsxSubnetPort)
		isChanged = servicecommon.CompareResource(SubnetPortToComparable(existingSubnetPort), SubnetPortToComparable(nsxSubnetPort))
	} else if sp, ok := obj.(*v1alpha1.SubnetPort); ok && util.IsCPVM(sp.Labels) {
		// When existingSubnetPort is not yet cached by its CR UID, check whether an origin port exists by origin CR UID.
		// If found, preserve its TagScopeOriginCRUID tag so that origin tracking is maintained.
		if originPort, _ := service.SubnetPortStore.GetVpcSubnetPortByOriginUID(sp.UID); originPort != nil {
			copyOriginCRUID(originPort, nsxSubnetPort)
		} else if restoreMode && service.IsSupportReusePortEnabled() {
			if reusePort, hasReuse := sp.Annotations[servicecommon.AnnotationReusePort]; hasReuse && service.Client != nil {
				if oldNs, oldName, parseErr := util.ParseReusePortAnnotation(reusePort); parseErr == nil {
					sourceCR := &v1alpha1.SubnetPort{}
					getErr := service.Client.Get(context.Background(), types.NamespacedName{Namespace: oldNs, Name: oldName}, sourceCR)
					if getErr != nil && !apierrors.IsNotFound(getErr) {
						return nil, getErr
					}
					// The annotation alone does not prove that this was a migrated port.
					// Saved interface identity distinguishes restoration from independent allocation.
					if getErr == nil && restoredReuseSourceMatches(sourceCR, sp) {
						nsxSubnetPort.Tags = append(nsxSubnetPort.Tags, model.Tag{
							Scope: servicecommon.String(servicecommon.TagScopeOriginCRUID),
							Tag:   servicecommon.String(string(sourceCR.UID)),
						})
					}
				}
			}
		}
	}
	// Reuse the saved attachment only when recreating a missing port.
	if existingSubnetPort == nil && restoreMode && nsx.RestoreVifFeatureEnabled(service.NSXClient, service.NSXConfig) && attachmentID != "" {
		nsxSubnetPort.Attachment.Id = &attachmentID
	}
	subnetInfo, err := servicecommon.ParseVPCResourcePath(*nsxSubnet.Path)
	if err != nil {
		return nil, err
	}
	if !isChanged {
		log.Info("NSX subnet port not changed, skipping the update", "nsxSubnetPort.Id", nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		if !restoreMode && service.portAlreadyRealized(obj, nsxSubnetPort) {
			log.Debug("The subnet port is already realized, skip checking the state", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
			return nil, nil
		}
	} else {
		log.Info("Updating the NSX subnet port", "existingSubnetPort", existingSubnetPort, "desiredSubnetPort", nsxSubnetPort)
		err = service.NSXClient.PortClient.Patch(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, *nsxSubnetPort.Id, *nsxSubnetPort)
		err = nsxutil.TransNSXApiError(err)
		if err != nil {
			log.Error(err, "failed to create or update subnet port", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
			return nil, err
		}
		err = service.SubnetPortStore.Apply(nsxSubnetPort)
		if err != nil {
			return nil, err
		}
		if existingSubnetPort != nil {
			log.Info("Updated NSX subnet port", "nsxSubnetPort.Path", *nsxSubnetPort.Path)
		} else {
			log.Info("Created NSX subnet port", "nsxSubnetPort.Path", *nsxSubnetPort.Path)
		}
	}
	// A replacement created during restore can be retried safely after cleanup.
	// Surviving/reclaimed live ports retain the default migration protection.
	var cleanupOnError []bool
	if restoreMode && existingSubnetPort == nil {
		cleanupOnError = []bool{true}
	}
	nsxSubnetPortState, err := service.CheckSubnetPortState(obj, *nsxSubnet.Path, cleanupOnError...)
	if err != nil {
		if nsxutil.IsRealizeStateError(err) {
			log.Error(err, "check and update NSX subnet port state failed, would retry with delay", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		} else {
			log.Error(err, "check and update NSX subnet port state failed, would retry exponentially", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		}
		return nil, err
	}
	// Bindings can be realized before the replacement attachment. Keep the
	// saved ID until NSX confirms the requested one so the controller can
	// still detect the transition and notify the Pod on retry.
	if sp, ok := obj.(*v1alpha1.SubnetPort); ok && controllercommon.GetPodNameForSubnetPort(sp) != "" &&
		nsx.PodV2FeatureEnabled(service.NSXClient, service.NSXConfig) {
		want := nsxSubnetPort.Attachment.Id
		if want == nil || *want == "" || nsxSubnetPortState == nil || nsxSubnetPortState.Attachment == nil ||
			nsxSubnetPortState.Attachment.Id == nil || *nsxSubnetPortState.Attachment.Id != *want {
			return nil, fmt.Errorf("waiting for the requested attachment of Pod SubnetPort %s/%s to be realized", sp.Namespace, sp.Name)
		}
	}
	createdNSXSubnetPort, err := service.NSXClient.PortClient.Get(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, *nsxSubnetPort.Id)
	if err != nil {
		log.Error(err, "check and update NSX subnet port failed, would retry exponentially", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		return nil, err
	}
	err = service.SubnetPortStore.Apply(&createdNSXSubnetPort)
	if err != nil {
		return nil, err
	}

	if isChanged {
		log.Info("Successfully created or updated subnetport", "nsxSubnetPort.Id", *nsxSubnetPort.Id, "nsxSubnetPortState", nsxSubnetPortState)
	} else {
		log.Info("Subnetport already existed", "subnetport", *nsxSubnetPort.Id, "nsxSubnetPortState", nsxSubnetPortState)
	}
	return nsxSubnetPortState, nil
}

// copyOriginCRUID preserves existing migration history without inferring new ownership.
func copyOriginCRUID(existing, desired *model.VpcSubnetPort) {
	if existing == nil || desired == nil || nsxutil.FindTag(desired.Tags, servicecommon.TagScopeOriginCRUID) != "" {
		return
	}
	if originUID := nsxutil.FindTag(existing.Tags, servicecommon.TagScopeOriginCRUID); originUID != "" {
		desired.Tags = append(desired.Tags, model.Tag{
			Scope: servicecommon.String(servicecommon.TagScopeOriginCRUID),
			Tag:   servicecommon.String(originUID),
		})
	}
}

func restoredReuseSourceMatches(source, destination *v1alpha1.SubnetPort) bool {
	if source.UID == "" || source.UID == destination.UID || !util.IsCPVM(source.Labels) {
		return false
	}
	if source.Status.Attachment.ID != "" && source.Status.Attachment.ID == destination.Status.Attachment.ID {
		return true
	}
	// Older NSX restores may replace attachment IDs; matching saved MAC and IP
	// still establish that both CRs describe the same interface.
	sourceMAC, err := net.ParseMAC(source.Status.NetworkInterfaceConfig.MACAddress)
	if err != nil {
		return false
	}
	destMAC, err := net.ParseMAC(destination.Status.NetworkInterfaceConfig.MACAddress)
	if err != nil || sourceMAC.String() != destMAC.String() {
		return false
	}
	for _, sourceIP := range source.Status.NetworkInterfaceConfig.IPAddresses {
		ip := net.ParseIP(strings.Split(sourceIP.IPAddress, "/")[0])
		if ip == nil {
			continue
		}
		for _, destIP := range destination.Status.NetworkInterfaceConfig.IPAddresses {
			if ip.Equal(net.ParseIP(strings.Split(destIP.IPAddress, "/")[0])) {
				return true
			}
		}
	}
	return false
}

func mergeSubnetPortAddressBinding(existingAddressBinding []model.PortAddressBindingEntry, desiredAddressBinding []model.PortAddressBindingEntry) []model.PortAddressBindingEntry {
	// Keep existing bindings when desired is empty (restore mode or BOTH→IP_POOL transition):
	// updating with IP only after MAC was pool-allocated causes NSX realization error
	// "Modifying MAC address bindings of LogicalPort ... is not allowed as they were allocated from MAC Pool."
	if len(existingAddressBinding) > 0 && len(desiredAddressBinding) == 0 {
		return existingAddressBinding
	}
	// Copy missing IP or MAC from existing binding at matching index.
	// NSX enforces binding count immutability for multi-binding ports (count changes are
	// rejected with CIF_LOGICALPORT_CANNOT_MODIFY_ADDRESS_BINDING), so no count reconciliation
	// is needed here — mismatches surface as RealizeStateErrors and retry.
	for i := range desiredAddressBinding {
		if i >= len(existingAddressBinding) {
			break
		}
		if desiredAddressBinding[i].IpAddress == nil && existingAddressBinding[i].IpAddress != nil {
			desiredAddressBinding[i].IpAddress = existingAddressBinding[i].IpAddress
		}
		if desiredAddressBinding[i].MacAddress == nil && existingAddressBinding[i].MacAddress != nil {
			desiredAddressBinding[i].MacAddress = existingAddressBinding[i].MacAddress
		}
	}
	return desiredAddressBinding
}

// CheckSubnetPortState will check the port realized status then get the port state to prepare the CR status.
func (service *SubnetPortService) CheckSubnetPortState(obj interface{}, nsxSubnetPath string, cleanupOnError ...bool) (*model.SegmentPortState, error) {
	shouldCleanup := true
	if len(cleanupOnError) > 0 {
		shouldCleanup = cleanupOnError[0]
	}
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
	if len(cleanupOnError) == 0 && shouldCleanup {
		// Only protect ports actually reused or reclaimed:
		// 1. If the port carries TagScopeOriginCRUID, it was reused or reclaimed.
		// 2. If the port matches an origin port in the store, it was reclaimed during rollback.
		// 3. If reuse is enabled, has AnnotationReusePort, and matches the referenced source port in store.
		// Fresh ports created when reuse is disabled or ignored must be cleaned up on realization error.
		if sp, ok := obj.(*v1alpha1.SubnetPort); ok && util.IsCPVM(sp.Labels) {
			if originUID := nsxutil.FindTag(nsxSubnetPort.Tags, servicecommon.TagScopeOriginCRUID); originUID != "" {
				shouldCleanup = false
			} else if originPort, _ := service.SubnetPortStore.GetVpcSubnetPortByOriginUID(sp.UID); originPort != nil && originPort.Id != nil && *originPort.Id == portID {
				shouldCleanup = false
			} else if service.IsSupportReusePortEnabled() {
				if reusePort, hasReuse := sp.Annotations[servicecommon.AnnotationReusePort]; hasReuse {
					if oldNs, oldName, parseErr := util.ParseReusePortAnnotation(reusePort); parseErr == nil {
						sourcePorts := service.ListVMSubnetPortByName(oldNs, oldName)
						if len(sourcePorts) > 0 && sourcePorts[0].Id != nil && *sourcePorts[0].Id == portID {
							shouldCleanup = false
						}
					}
				}
			}
		}
	}
	realizeService := realizestate.InitializeRealizeState(service.Service)

	if err := realizeService.CheckRealizeState(util.NSXTRealizeRetry, *nsxSubnetPort.Path, []string{}); err != nil {
		log.Error(err, "Failed to get realized status", "nsxSubnetPortPath", *nsxSubnetPort.Path)
		if nsxutil.IsRealizeStateError(err) {
			if nsxutil.HasAnyErrorCode(err, nsxutil.IPAllocationErrorCode, nsxutil.IPPoolExhaustedErrorCode) {
				service.updateExhaustedSubnet(nsxSubnetPath)
			}
			if shouldCleanup {
				log.Error(err, "The created SubnetPort is in error realization state, cleaning the resource", "SubnetPort", portID)
				// only recreate subnet port on RealizationErrorStateError.
				if err := service.DeleteSubnetPortById(portID); err != nil {
					log.Error(err, "Cleanup error SubnetPort failed", "SubnetPort", portID)
					return nil, err
				}
			} else {
				log.Warn("SubnetPort is in error realization state, skipping deletion because port is reused or reclaimed", "SubnetPort", portID)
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
	return &model.SegmentPortState{
		Attachment:             nsxSubnetPortState.Attachment,
		DiscoveredBindings:     nsxSubnetPortState.DiscoveredBindings,
		DuplicateBindings:      nsxSubnetPortState.DuplicateBindings,
		ExternalAddressBinding: nsxSubnetPortState.ExternalAddressBinding,
		IpAddressBindings:      nsxSubnetPortState.IpAddressBindings,
		RealTimeEthConfigState: nsxSubnetPortState.RealTimeEthConfigState,
		RealizedBindings:       nsxSubnetPortState.RealizedBindings,
		TransportNodeIds:       nsxSubnetPortState.TransportNodeIds,
	}, nil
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
	if nsxSubnetPort.Path == nil {
		return errors.New("subnet port path is nil")
	}
	subnetPortInfo, _ := servicecommon.ParseVPCResourcePath(*nsxSubnetPort.Path)
	err := service.NSXClient.PortClient.Delete(subnetPortInfo.OrgID, subnetPortInfo.ProjectID, subnetPortInfo.VPCID, subnetPortInfo.ParentID, *nsxSubnetPort.Id)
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

func (service *SubnetPortService) DeletePortById(portID string) error {
	if service.SegmentPortStore != nil {
		if nsxSegmentPort := service.SegmentPortStore.GetByKey(portID); nsxSegmentPort != nil && nsxSegmentPort.Id != nil {
			return service.DeleteSegmentPort(nsxSegmentPort)
		}
	}
	if service.SubnetPortStore != nil {
		if nsxSubnetPort := service.SubnetPortStore.GetByKey(portID); nsxSubnetPort != nil && nsxSubnetPort.Id != nil {
			return service.DeleteSubnetPort(nsxSubnetPort)
		}
	}
	log.Info("NSX port is not found in store, skip deleting it", "id", portID)
	return nil
}

func (service *SubnetPortService) DeleteSubnetPortById(portID string) error {
	return service.DeletePortById(portID)
}

func (service *SubnetPortService) ListNSXSubnetPortIDForCR() sets.Set[string] {
	log.Trace("Listing subnet port CR UIDs")
	subnetPortSet := sets.New[string]()
	if service.SubnetPortStore != nil {
		for _, subnetPortCRUid := range service.SubnetPortStore.ListIndexFuncValues(servicecommon.TagScopeSubnetPortCRUID).UnsortedList() {
			subnetPortIDs, _ := service.SubnetPortStore.IndexKeys(servicecommon.TagScopeSubnetPortCRUID, subnetPortCRUid)
			subnetPortSet.Insert(subnetPortIDs...)
		}
	}
	if service.SegmentPortStore != nil {
		for _, subnetPortCRUid := range service.SegmentPortStore.ListIndexFuncValues(servicecommon.TagScopeSubnetPortCRUID).UnsortedList() {
			subnetPortIDs, _ := service.SegmentPortStore.IndexKeys(servicecommon.TagScopeSubnetPortCRUID, subnetPortCRUid)
			subnetPortSet.Insert(subnetPortIDs...)
		}
	}
	return subnetPortSet
}

func (service *SubnetPortService) ListNSXSubnetPortIDForPod() sets.Set[string] {
	log.Trace("Listing pod UIDs")
	subnetPortSet := sets.New[string]()
	if service.SubnetPortStore != nil {
		for _, podUID := range service.SubnetPortStore.ListIndexFuncValues(servicecommon.TagScopePodUID).UnsortedList() {
			subnetPortIDs, _ := service.SubnetPortStore.IndexKeys(servicecommon.TagScopePodUID, podUID)
			subnetPortSet.Insert(subnetPortIDs...)
		}
	}
	return subnetPortSet
}

// GetSegmentTrackingPath checks if the NSX Subnet is an opaque/segment tracking subnet
func (service *SubnetPortService) GetSegmentTrackingPath(nsxSubnet *model.VpcSubnet) (string, bool) {
	if nsxSubnet == nil {
		return "", false
	}
	segmentPath := nsxutil.FindTag(nsxSubnet.Tags, servicecommon.TagScopeWCPSegmentTrackingSubnet)
	return segmentPath, segmentPath != ""
}

// DeletePortByUID dynamically checks SegmentPortStore first, then SubnetPortStore
func (service *SubnetPortService) DeletePortByUID(uid types.UID) error {
	if service.SegmentPortStore != nil {
		segmentPort, err := service.SegmentPortStore.GetSegmentPortByUID(uid)
		if err != nil {
			return err
		}
		if segmentPort != nil && segmentPort.Id != nil {
			return service.DeleteSegmentPort(segmentPort)
		}
	}

	if service.SubnetPortStore != nil {
		vpcSubnetPort, err := service.SubnetPortStore.GetVpcSubnetPortByUID(uid)
		if err != nil {
			return err
		}
		if vpcSubnetPort != nil {
			return service.DeleteSubnetPort(vpcSubnetPort)
		}
	}
	return nil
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

// isPortStaticAllocated reports whether a realized port's addresses come from a static
// IP pool (AllocateAddresses BOTH/IP_POOL) rather than a DHCP/MAC pool.
func isPortStaticAllocated(port *model.VpcSubnetPort) bool {
	if port.Attachment == nil || port.Attachment.AllocateAddresses == nil {
		return false
	}
	switch *port.Attachment.AllocateAddresses {
	case "BOTH", "IP_POOL":
		return true
	default:
		return false
	}
}

// countNSXAddressBindingsByFamily is the NSX-model equivalent of
// util.CountAddressBindingsByFamily, used for a realized port's AddressBindings.
func countNSXAddressBindingsByFamily(bindings []model.PortAddressBindingEntry) (ipv4Count, ipv6Count int) {
	for _, binding := range bindings {
		if binding.IpAddress == nil || *binding.IpAddress == "" {
			ipv4Count++
			continue
		}
		ip := net.ParseIP(*binding.IpAddress)
		if ip != nil && ip.To4() == nil {
			ipv6Count++
		} else {
			ipv4Count++
		}
	}
	return ipv4Count, ipv6Count
}

// countExistingIPsForPool counts IPs (not ports) consumed from the pool being checked, for
// the given family. Only ports sourced from that pool are counted, so a DHCP-sourced port on
// a mixed-mode Subnet doesn't count against static capacity (or vice versa). A port with
// multiple bindings in the requested family counts for all of them, not just one.
func (service *SubnetPortService) countExistingIPsForPool(subnetPath string, useStaticPool bool, useIPv6 bool) int {
	count := 0
	for _, port := range service.GetPortsOfSubnet(subnetPath) {
		if isPortStaticAllocated(port) != useStaticPool {
			continue
		}
		if len(port.AddressBindings) == 0 {
			// No explicit bindings recorded: assume the legacy single-IP-per-family shape.
			count++
			continue
		}
		ipv4Count, ipv6Count := countNSXAddressBindingsByFamily(port.AddressBindings)
		if useIPv6 {
			count += ipv6Count
		} else {
			count += ipv4Count
		}
	}
	return count
}

// ListSubnetPortIDsFromSubnetPorts returns a set of port IDs corresponding to active SubnetPort CRs.
// In addition to looking up ports by CR UID, for cpVM ports it also includes:
// 1. Ports tracked by TagScopeOriginCRUID (reclaimed during rollback/restore).
// 2. Ports referenced by AnnotationReusePort (migrated cpVM ports whose CR UID hasn't yet replaced the old owner in store).
// This prevents the Garbage Collector from falsely identifying live cpVM ports as orphaned backend ports.
func (service *SubnetPortService) ListSubnetPortIDsFromSubnetPorts(subnetPorts []v1alpha1.SubnetPort) sets.Set[string] {
	crSubnetPortIDsSet := sets.New[string]()
	for _, subnetPort := range subnetPorts {
		vpcSubnetPort, err := service.SubnetPortStore.GetVpcSubnetPortByUID(subnetPort.UID)
		if err != nil {
			log.Error(err, "Failed to get VpcSubnetPort by SubnetPort CR", "CR UID", subnetPort.UID)
			continue
		}
		if vpcSubnetPort != nil {
			crSubnetPortIDsSet.Insert(*vpcSubnetPort.Id)
		} else if service.IsSupportReusePortEnabled() && util.IsCPVM(subnetPort.Labels) {
			if originPort, _ := service.SubnetPortStore.GetVpcSubnetPortByOriginUID(subnetPort.UID); originPort != nil && originPort.Id != nil && *originPort.Id != "" {
				crSubnetPortIDsSet.Insert(*originPort.Id)
			} else if reusePort, ok := subnetPort.Annotations[servicecommon.AnnotationReusePort]; ok && reusePort != "" {
				if oldNs, oldName, err := util.ParseReusePortAnnotation(reusePort); err == nil {
					existingPorts := service.ListVMSubnetPortByName(oldNs, oldName)
					if len(existingPorts) > 0 && existingPorts[0].Id != nil && *existingPorts[0].Id != "" {
						crSubnetPortIDsSet.Insert(*existingPorts[0].Id)
					}
				}
			}
		}
	}
	return crSubnetPortIDsSet
}

// ListSegmentPortIDsFromSubnetPorts returns the segment ports owned by active SubnetPort CRs.
func (service *SubnetPortService) ListSegmentPortIDsFromSubnetPorts(subnetPorts []v1alpha1.SubnetPort) (sets.Set[string], error) {
	portIDs := sets.New[string]()
	if service.SegmentPortStore == nil {
		return portIDs, nil
	}
	for _, subnetPort := range subnetPorts {
		segmentPort, err := service.SegmentPortStore.GetSegmentPortByUID(subnetPort.UID)
		if err != nil {
			log.Error(err, "Failed to get SegmentPort by SubnetPort CR", "CR UID", subnetPort.UID)
			return nil, err
		}
		if segmentPort != nil && segmentPort.Id != nil {
			portIDs.Insert(*segmentPort.Id)
		}
	}
	return portIDs, nil
}

// IsSupportReusePortEnabled reports whether cpVM SubnetPort reuse is enabled by config.
func (service *SubnetPortService) IsSupportReusePortEnabled() bool {
	if service == nil || service.NSXConfig == nil {
		return false
	}
	return service.NSXConfig.SupportReusePortEnabled()
}

func (service *SubnetPortService) ListSubnetPortIDsFromCRs(ctx context.Context) (sets.Set[string], error) {
	subnetPortList := &v1alpha1.SubnetPortList{}
	err := service.Client.List(ctx, subnetPortList)
	if err != nil {
		log.Error(err, "failed to list SubnetPort CR")
		return nil, err
	}
	segmentPortIDs, err := service.ListSegmentPortIDsFromSubnetPorts(subnetPortList.Items)
	if err != nil {
		return nil, err
	}
	return service.ListSubnetPortIDsFromSubnetPorts(subnetPortList.Items).Union(segmentPortIDs), nil
}

// ReuseSubnetPort updates an existing NSX SubnetPort to be associated with a new SubnetPort CR (e.g. cpVM migration).
func (service *SubnetPortService) ReuseSubnetPort(subnetPort *v1alpha1.SubnetPort, existingPort *model.VpcSubnetPort, nsxSubnet *model.VpcSubnet, labels *map[string]string) (*model.SegmentPortState, error) {
	desiredPort, err := service.buildReusedSubnetPort(subnetPort, existingPort, nsxSubnet, labels)
	if err != nil {
		return nil, err
	}
	subnetInfo, err := servicecommon.ParseVPCResourcePath(*nsxSubnet.Path)
	if err != nil {
		return nil, err
	}
	isChanged := servicecommon.CompareResource(SubnetPortToComparable(existingPort), SubnetPortToComparable(desiredPort))
	if isChanged {
		log.Info("Updating reused NSX subnet port", "existingSubnetPort", existingPort, "desiredSubnetPort", desiredPort)
		err = service.NSXClient.PortClient.Patch(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, *desiredPort.Id, *desiredPort)
		err = nsxutil.TransNSXApiError(err)
		if err != nil {
			log.Error(err, "failed to update reused subnet port", "nsxSubnetPort.Id", *desiredPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
			return nil, err
		}
		err = service.SubnetPortStore.Apply(desiredPort)
		if err != nil {
			return nil, err
		}
	} else {
		log.Info("Reused NSX subnet port not changed, skipping update", "nsxSubnetPort.Id", *desiredPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
	}
	nsxSubnetPortState, err := service.CheckSubnetPortState(subnetPort, *nsxSubnet.Path, false)
	if err != nil {
		if nsxutil.IsRealizeStateError(err) {
			log.Error(err, "check and update reused NSX subnet port state failed, would retry with delay", "nsxSubnetPort.Id", *desiredPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		} else {
			log.Error(err, "check and update reused NSX subnet port state failed, would retry exponentially", "nsxSubnetPort.Id", *desiredPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		}
		return nil, err
	}
	createdNSXSubnetPort, err := service.NSXClient.PortClient.Get(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, *desiredPort.Id)
	if err != nil {
		log.Error(err, "check and update reused NSX subnet port failed, would retry exponentially", "nsxSubnetPort.Id", *desiredPort.Id, "nsxSubnetPath", *nsxSubnet.Path)
		return nil, err
	}
	if createdNSXSubnetPort.ParentPath == nil {
		createdNSXSubnetPort.ParentPath = nsxSubnet.Path
	}
	err = service.SubnetPortStore.Apply(&createdNSXSubnetPort)
	if err != nil {
		return nil, err
	}
	log.Info("Successfully reused subnetport", "nsxSubnetPort.Id", *desiredPort.Id, "nsxSubnetPortState", nsxSubnetPortState)
	return nsxSubnetPortState, nil
}

// ListVMSubnetPortByName gets all VM SubnetPorts in the given VM namespace with the specified SubnetPort CR name
func (service *SubnetPortService) ListVMSubnetPortByName(ns string, name string) []*model.VpcSubnetPort {
	var result []*model.VpcSubnetPort
	if service.SubnetPortStore == nil || service.SubnetPortStore.Indexer == nil {
		return result
	}
	vmSubnetPorts := service.SubnetPortStore.GetByIndex(servicecommon.TagScopeVMNamespace, ns)
	for _, subnetport := range vmSubnetPorts {
		tagName := nsxutil.FindTag(subnetport.Tags, servicecommon.TagScopeSubnetPortCRName)
		if tagName == name {
			result = append(result, subnetport)
		}
	}
	return result
}

// ListSubnetPortByName gets all SubnetPorts in the namespace with the given SubnetPort CR name,
// prioritizing VM SubnetPorts and then Pod (image fetcher) SubnetPorts
func (service *SubnetPortService) ListSubnetPortByName(ns string, name string) []*model.VpcSubnetPort {
	var result []*model.VpcSubnetPort
	if service.SubnetPortStore == nil || service.SubnetPortStore.Indexer == nil {
		return result
	}
	result = append(result, service.ListVMSubnetPortByName(ns, name)...)

	podSubnetPorts := service.SubnetPortStore.GetByIndex(servicecommon.TagScopeNamespace, ns)
	for _, subnetport := range podSubnetPorts {
		tagName := nsxutil.FindTag(subnetport.Tags, servicecommon.TagScopeSubnetPortCRName)
		if tagName == name {
			found := false
			for _, p := range result {
				if p.Id != nil && subnetport.Id != nil && *p.Id == *subnetport.Id {
					found = true
					break
				}
			}
			if !found {
				result = append(result, subnetport)
			}
		}
	}
	return result
}

func (service *SubnetPortService) ListSegmentPortByName(ns string, name string) []*model.SegmentPort {
	var result []*model.SegmentPort
	if service.SegmentPortStore == nil {
		return result
	}
	for _, obj := range service.SegmentPortStore.List() {
		port := obj.(*model.SegmentPort)
		if nsxutil.FindTag(port.Tags, servicecommon.TagScopeSubnetPortCRName) != name {
			continue
		}
		if nsxutil.FindTag(port.Tags, servicecommon.TagScopeVMNamespace) == ns ||
			nsxutil.FindTag(port.Tags, servicecommon.TagScopeNamespace) == ns {
			result = append(result, port)
		}
	}
	return result
}

// GetSubnetPortByAttachmentID gets a VpcSubnetPort from the store with the specified attachment ID
func (service *SubnetPortService) GetSubnetPortByAttachmentID(attachmentID string) *model.VpcSubnetPort {
	if attachmentID == "" || service == nil || service.SubnetPortStore == nil {
		return nil
	}
	return service.SubnetPortStore.GetVpcSubnetPortByAttachmentID(attachmentID)
}

// GetSubnetPortByOriginUID gets a VpcSubnetPort from the store with the specified origin CR UID
func (service *SubnetPortService) GetSubnetPortByOriginUID(uid types.UID) *model.VpcSubnetPort {
	if service == nil || service.SubnetPortStore == nil {
		return nil
	}
	port, _ := service.SubnetPortStore.GetVpcSubnetPortByOriginUID(uid)
	return port
}

// GetSubnetPortByID gets a VpcSubnetPort from the store with the specified port ID
func (service *SubnetPortService) GetSubnetPortByID(portID string) *model.VpcSubnetPort {
	if portID == "" || service == nil || service.SubnetPortStore == nil {
		return nil
	}
	return service.SubnetPortStore.GetByKey(portID)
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
	info.totalStaticIP = 0
	info.totalDhcpIP = 0
	info.relayCapacityInitialized = false
	info.totalStaticIPv6 = nil
	info.totalDhcpServerIPv6 = nil
	info.totalDhcpRelayIPv6 = nil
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

// AllocatePortFromSubnet checks capacity for all IPs the SubnetPort requests (addressBindings
// may ask for more than one per family) and reserves them if available. staticIPAllocationType
// decides, per family, whether the IP is drawn from the static pool or the DHCP pool - needed
// for mixed-mode Subnets where both exist at once. When portUID identifies an
// already allocated port, recover it into the store without a new reservation;
// callers must treat that port as existing and must not release a reservation.
func (service *SubnetPortService) AllocatePortFromSubnet(subnet *model.VpcSubnet, sharedSubnet bool, interfaceIPType v1alpha1.IPAddressType, staticIPAllocationType v1alpha1.StaticIPAllocationType, addressBindings []v1alpha1.PortAddressBinding, portUID ...types.UID) (bool, error) {
	var requestedIPs []net.IP
	if service.NSXConfig.NetworkMigrationEnabled() {
		var err error
		requestedIPs, err = util.RequestedBindingIPs(addressBindings)
		if err != nil {
			return false, err
		}
	}
	subnetInfo, _ := servicecommon.ParseVPCResourcePath(*subnet.Path)

	info := &CountInfo{}
	obj, ok := service.SubnetPortStore.PortCountInfo.LoadOrStore(*subnet.Path, info)
	info = obj.(*CountInfo)

	info.lock.Lock()
	defer info.lock.Unlock()
	if len(requestedIPs) > 0 {
		for _, ip := range requestedIPs {
			if (ip.To4() != nil && !util.IPAddressTypeIncludesIPv4(interfaceIPType)) ||
				(ip.To4() == nil && !util.IPAddressTypeIncludesIPv6(interfaceIPType)) {
				return false, fmt.Errorf("requested IP %s is incompatible with InterfaceIPType %s", ip, interfaceIPType)
			}
			if info.requestedIPs.Has(ip.String()) {
				return false, fmt.Errorf("requested IP %s is already reserved in Subnet %s", ip, *subnet.Path)
			}
		}
		var uid types.UID
		if len(portUID) > 0 {
			uid = portUID[0]
		}
		existing, err := service.checkRequestedIPConflicts(subnet, sharedSubnet, requestedIPs, uid)
		if err != nil {
			return false, err
		}
		if existing != nil {
			// The backend already allocated this port. Restore the cache before
			// building the retry, so it reuses the same ID and attachment. Do not
			// charge capacity or reserve addresses a second time.
			if err := service.SubnetPortStore.Apply(existing); err != nil {
				return false, err
			}
			return true, nil
		}
	}

	ipv4Count, ipv6Count := util.CountAddressBindingsByFamily(addressBindings)
	if util.IPAddressTypeIncludesIPv4(interfaceIPType) && ipv4Count == 0 {
		ipv4Count = 1
	}
	if util.IPAddressTypeIncludesIPv6(interfaceIPType) && ipv6Count == 0 {
		ipv6Count = 1
	}
	useStaticIPv4 := util.StaticIPAllocationTypeIncludesIPv4(staticIPAllocationType)
	useStaticIPv6 := util.StaticIPAllocationTypeIncludesIPv6(staticIPAllocationType)

	// Handle IPv4 capacity check
	if util.IPAddressTypeIncludesIPv4(interfaceIPType) {
		hasCapacity, err := service.checkIPv4Capacity(subnet, sharedSubnet, info, ok, subnetInfo, useStaticIPv4, ipv4Count)
		if !hasCapacity {
			return false, err
		}
	}

	// Handle IPv6 capacity check
	if util.IPAddressTypeIncludesIPv6(interfaceIPType) {
		hasCapacity, err := service.checkIPv6Capacity(subnet, sharedSubnet, info, subnetInfo, useStaticIPv6, ipv6Count)
		if !hasCapacity {
			return false, err
		}
	}

	// Reserve addresses only after every check passes, under the same lock as capacity.
	if len(requestedIPs) > 0 {
		if info.requestedIPs == nil {
			info.requestedIPs = sets.New[string]()
		}
		for _, ip := range requestedIPs {
			info.requestedIPs.Insert(ip.String())
		}
	}
	// Increment counters for successful allocation
	if util.IPAddressTypeIncludesIPv4(interfaceIPType) {
		if useStaticIPv4 {
			info.dirtyStaticCount += ipv4Count
			log.Trace("Allocate Subnetport to IPv4 static pool", "Subnet", *subnet.Path, "ipCount", ipv4Count, "dirtyStaticCount", info.dirtyStaticCount)
		} else {
			info.dirtyDhcpCount += ipv4Count
			log.Trace("Allocate Subnetport to IPv4 dhcp pool", "Subnet", *subnet.Path, "ipCount", ipv4Count, "dirtyDhcpCount", info.dirtyDhcpCount)
		}
	}
	if util.IPAddressTypeIncludesIPv6(interfaceIPType) {
		if useStaticIPv6 {
			info.dirtyStaticCountIPv6 += ipv6Count
			log.Trace("Allocate Subnetport to IPv6 static pool", "Subnet", *subnet.Path, "ipCount", ipv6Count, "dirtyStaticCountIPv6", info.dirtyStaticCountIPv6)
		} else {
			info.dirtyDhcpCountIPv6 += ipv6Count
			log.Trace("Allocate Subnetport to IPv6 dhcp pool", "Subnet", *subnet.Path, "ipCount", ipv6Count, "dirtyDhcpCountIPv6", info.dirtyDhcpCountIPv6)
		}
	}

	return true, nil
}

// Check both cached ports and, for shared Subnets, ports created outside this
// operator. NSX remains authoritative for concurrent changes from other clients.
func (service *SubnetPortService) checkRequestedIPConflicts(subnet *model.VpcSubnet, shared bool, ips []net.IP, uid types.UID) (*model.VpcSubnetPort, error) {
	var existing *model.VpcSubnetPort
	check := func(port *model.VpcSubnetPort) error {
		var matchesUID, matchesCluster bool
		var uidTags, clusterTags int
		validTags := true
		for _, tag := range port.Tags {
			if tag.Scope == nil || tag.Tag == nil {
				validTags = false
				continue
			}
			switch *tag.Scope {
			case servicecommon.TagScopeSubnetPortCRUID:
				uidTags++
				matchesUID = uid != "" && *tag.Tag == string(uid)
			case servicecommon.TagScopeCluster:
				clusterTags++
				matchesCluster = uid != "" && *tag.Tag == getCluster(service)
			}
		}
		if matchesUID && matchesCluster && uidTags == 1 && clusterTags == 1 {
			if !validTags {
				return fmt.Errorf("cannot recover SubnetPort %s with incomplete tags", uid)
			}
			if port.Id == nil || *port.Id == "" || port.ParentPath == nil || *port.ParentPath != *subnet.Path ||
				port.Path == nil || *port.Path != *subnet.Path+"/ports/"+*port.Id || port.DisplayName == nil ||
				(port.MarkedForDelete != nil && *port.MarkedForDelete) {
				return fmt.Errorf("cannot recover SubnetPort %s with invalid identity or path", uid)
			}
			if existing != nil && *existing.Id != *port.Id {
				return fmt.Errorf("multiple backend ports belong to SubnetPort %s", uid)
			}
			existing = port
			return nil
		}
		for _, binding := range port.AddressBindings {
			if binding.IpAddress == nil {
				continue
			}
			for _, ip := range ips {
				if ip.Equal(net.ParseIP(*binding.IpAddress)) {
					return fmt.Errorf("requested IP %s is already allocated in Subnet %s", ip, *subnet.Path)
				}
			}
		}
		return nil
	}
	ports, err := service.SubnetPortStore.ByIndex(servicecommon.IndexKeySubnetPath, *subnet.Path)
	if err != nil {
		return nil, err
	}
	for _, port := range ports {
		if err := check(port.(*model.VpcSubnetPort)); err != nil {
			return nil, err
		}
	}
	if shared {
		resource, err := servicecommon.ParseVPCResourcePath(*subnet.Path)
		if err != nil {
			return nil, err
		}
		var cursor *string
		for {
			page, err := service.NSXClient.PortClient.List(resource.OrgID, resource.ProjectID, resource.VPCID, resource.ID, cursor, nil, nil, nil, nil, nil, nil)
			if err != nil {
				return nil, nsxutil.TransNSXApiError(err)
			}
			for i := range page.Results {
				if err := check(&page.Results[i]); err != nil {
					return nil, err
				}
			}
			if page.Cursor == nil || *page.Cursor == "" {
				break
			}
			if cursor != nil && *cursor == *page.Cursor {
				return nil, fmt.Errorf("repeated cursor while checking address conflicts in Subnet %s", *subnet.Path)
			}
			cursor = page.Cursor
		}
	}
	if existing != nil {
		for _, ip := range ips {
			found := false
			for _, binding := range existing.AddressBindings {
				if binding.IpAddress != nil && ip.Equal(net.ParseIP(*binding.IpAddress)) {
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("backend port for SubnetPort %s does not contain requested IP %s", uid, ip)
			}
		}
	}
	return existing, nil
}

// checkIPv4Capacity checks for ipCount more IPv4 addresses in the static or DHCP pool,
// per useStaticPool.
func (service *SubnetPortService) checkIPv4Capacity(subnet *model.VpcSubnet, sharedSubnet bool, info *CountInfo, existedEntry bool, subnetInfo servicecommon.VPCResourceInfo, useStaticPool bool, ipCount int) (bool, error) {
	dhcpMode := model.SubnetDhcpConfig_MODE_DEACTIVATED
	if subnet.SubnetDhcpConfig != nil && subnet.SubnetDhcpConfig.Mode != nil {
		dhcpMode = *subnet.SubnetDhcpConfig.Mode
	}

	// For DHCP Deactivated mode Subnet, if staticIpAllocation enable:false, skip check IP count
	// and always return true
	if dhcpMode == model.SubnetDhcpConfig_MODE_DEACTIVATED && !util.NSXSubnetStaticIPAllocationEnabled(subnet) {
		return true, nil
	}

	initializeRelayCapacity := !existedEntry
	if service.NSXConfig.NetworkMigrationEnabled() {
		initializeRelayCapacity = !info.relayCapacityInitialized
	}
	var allocatedIPNumber int
	if useStaticPool {
		// When SubnetIPReservation is created/deleted, we will reset the info.totalStaticIP and
		// expect the totalStaticIP is updated from NSX ip pool API.
		// For shared Subnet, user can create IPReservation and SubnetPort from NSX side.
		// We call NSX ip pool API to for latest total ip and requested ip.
		if !existedEntry || info.totalStaticIP == 0 || sharedSubnet {
			staticIPPool, err := service.NSXClient.IPPoolClient.Get(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, "static-ipv4-default")
			if err != nil {
				log.Error(err, "Failed to get Subnet static IP Pool static-ipv4-default", "Subnet", *subnet.Path)
				return false, err
			}
			usage := staticIPPool.PoolUsage
			var count string
			if usage != nil {
				count = servicecommon.IPPoolCount(usage.TotalIpsCount, usage.TotalIps, true) //nolint:staticcheck // Legacy IPv4 fallback.
			}
			if count == "" {
				return false, fmt.Errorf("missing total_ips_count for Subnet %s", *subnet.Path)
			}
			total, err := strconv.Atoi(count)
			if err != nil || total < 0 {
				return false, fmt.Errorf("invalid total_ips_count %q for Subnet %s", count, *subnet.Path)
			}
			info.totalStaticIP = total
			if sharedSubnet && usage.RequestedIpAllocations != nil {
				allocatedIPNumber = int(*usage.RequestedIpAllocations)
			}
		}
	} else if dhcpMode == model.SubnetDhcpConfig_MODE_SERVER {
		// For DHCP Server mode Subnet, get total IPs from DHCP IP Pool from NSX each time
		// since user might update reservedIPRanges for the subnet and it impacts the DHCP Pool size
		dhcpServerStats, err := service.NSXClient.DhcpServerConfigStatsClient.Get(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, nil, nil, nil, nil, nil, nil, nil, nil)
		if err != nil {
			log.Error(err, "Failed to get Subnet dhcp-server-config stats", "Subnet", *subnet.Path)
			return false, err
		}
		if len(dhcpServerStats.IpPoolStats) > 0 && dhcpServerStats.IpPoolStats[0].PoolSize != nil {
			info.totalDhcpIP = int(*dhcpServerStats.IpPoolStats[0].PoolSize)
		}
		if sharedSubnet && len(dhcpServerStats.IpPoolStats) > 0 && dhcpServerStats.IpPoolStats[0].AllocatedNumber != nil {
			allocatedIPNumber = int(*dhcpServerStats.IpPoolStats[0].AllocatedNumber)
		}
	} else if dhcpMode == model.SubnetDhcpConfig_MODE_RELAY && initializeRelayCapacity {
		// For DHCP Relay mode Subnet, assume 4 reserved IPs
		var totalIP int
		if subnet.Ipv4SubnetSize != nil {
			totalIP = int(*subnet.Ipv4SubnetSize)
		}
		if len(subnet.IpAddresses) > 0 {
			capacity, err := subnetCIDRCapacity(subnet.IpAddresses, net.IPv4len*8)
			if err != nil && service.NSXConfig.NetworkMigrationEnabled() {
				return false, err
			}
			if err == nil && capacity.Sign() > 0 {
				totalIP = int(capacity.Int64())
			}
		}
		// NSX reserves 4 ip addresses in each subnet for network address, gateway address,
		// dhcp server address and broadcast address.
		info.totalDhcpIP = totalIP - 4
		info.relayCapacityInitialized = true
	}

	if time.Since(info.exhaustedCheckTime) < IPReleaseTime {
		return false, nil
	}

	existingIPCount := service.countExistingIPsForPool(*subnet.Path, useStaticPool, false)
	// A shared Subnet can be used by other supervisors or other places where SubnetPort
	// is created and not in operator cache.
	// For DHCPServer Subnet, the allocated IP number wont change before the VM request IP
	// from the DHCPServer.
	// Thus we use the max number of port record in store and allocated number from API to
	// reduce the possibility to create SubnetPort on a Subnet without available IP
	if sharedSubnet {
		existingIPCount = max(existingIPCount, allocatedIPNumber)
	}

	if useStaticPool {
		return info.dirtyStaticCount+existingIPCount+ipCount <= info.totalStaticIP, nil
	}
	return info.dirtyDhcpCount+existingIPCount+ipCount <= info.totalDhcpIP, nil
}

// checkIPv6Capacity checks for ipCount more IPv6 addresses in the static or DHCP pool,
// per useStaticPool.
func (service *SubnetPortService) checkIPv6Capacity(subnet *model.VpcSubnet, sharedSubnet bool, info *CountInfo, subnetInfo servicecommon.VPCResourceInfo, useStaticPool bool, ipCount int) (bool, error) {
	dhcpv6Mode := model.SubnetDhcpv6Config_MODE_DEACTIVATED
	if subnet.SubnetDhcpv6Config != nil && subnet.SubnetDhcpv6Config.Mode != nil {
		dhcpv6Mode = *subnet.SubnetDhcpv6Config.Mode
	}

	// For DHCP Deactivated mode Subnet, if staticIpAllocation enable:false, skip check IP count
	if dhcpv6Mode == model.SubnetDhcpv6Config_MODE_DEACTIVATED && !util.NSXSubnetStaticIPAllocationEnabled(subnet) {
		return true, nil
	}

	var total *big.Int
	allocatedIPCount := new(big.Int)
	switch {
	case useStaticPool:
		if info.totalStaticIPv6 == nil || info.totalStaticIPv6.Sign() == 0 || sharedSubnet {
			pool, err := service.NSXClient.IPPoolClient.Get(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, "static-ipv6-default")
			if err != nil {
				log.Error(err, "Failed to get Subnet static IP Pool static-ipv6-default", "Subnet", *subnet.Path)
				return false, err
			}
			usage := pool.PoolUsage
			if usage == nil || usage.TotalIpsCount == nil {
				return false, fmt.Errorf("missing total_ips_count for Subnet %s", *subnet.Path)
			}
			poolCapacity, valid := new(big.Int).SetString(*usage.TotalIpsCount, 10)
			if !valid || poolCapacity.Sign() < 0 {
				return false, fmt.Errorf("invalid total_ips_count %q for Subnet %s", *usage.TotalIpsCount, *subnet.Path)
			}
			info.totalStaticIPv6 = poolCapacity
			if sharedSubnet && usage.RequestedIpAllocations != nil {
				allocatedIPCount.SetInt64(*usage.RequestedIpAllocations)
			}
		}
		total = info.totalStaticIPv6
	case dhcpv6Mode == model.SubnetDhcpv6Config_MODE_SERVER || dhcpv6Mode == model.SubnetDhcpv6Config_MODE_SERVER_STATELESS:
		// DHCPv6 pool stats need NSX's VpcIpv6 feature; on older versions DhcpIpv6 stays nil.
		if !service.NSXClient.NSXCheckVersion(nsx.IPv6) {
			log.Info("DHCPv6 pool statistics unavailable on this NSX version", "Subnet", *subnet.Path)
			break
		}
		dhcpServerStats, err := service.NSXClient.DhcpServerConfigStatsClient.Get(subnetInfo.OrgID, subnetInfo.ProjectID, subnetInfo.VPCID, subnetInfo.ID, nil, nil, nil, nil, nil, nil, nil, nil)
		if err != nil {
			log.Error(err, "Failed to get Subnet dhcp-server-config stats for IPv6", "Subnet", *subnet.Path)
			return false, err
		}
		if dhcpServerStats.DhcpIpv6 == nil || len(dhcpServerStats.DhcpIpv6.IpPoolStats) == 0 {
			log.Info("DHCPv6 pool statistics not present in response", "Subnet", *subnet.Path)
			break
		}
		if dhcpServerStats.DhcpIpv6.IpPoolStats[0].PoolSize != nil {
			if poolSize, ok := new(big.Int).SetString(*dhcpServerStats.DhcpIpv6.IpPoolStats[0].PoolSize, 10); ok {
				info.totalDhcpServerIPv6 = poolSize
			}
		}
		if sharedSubnet && dhcpServerStats.DhcpIpv6.IpPoolStats[0].AllocatedNumber != nil {
			if allocated, ok := new(big.Int).SetString(*dhcpServerStats.DhcpIpv6.IpPoolStats[0].AllocatedNumber, 10); ok {
				allocatedIPCount = allocated
			}
		}
		total = info.totalDhcpServerIPv6
		if total == nil {
			total = new(big.Int)
		}
	case dhcpv6Mode == model.SubnetDhcpv6Config_MODE_RELAY:
		if info.totalDhcpRelayIPv6 == nil {
			capacity, err := ipv6PrefixCapacity(subnet)
			if err != nil {
				return false, err
			}
			const reservedRelayAddresses = 4
			capacity.Sub(capacity, big.NewInt(reservedRelayAddresses))
			if capacity.Sign() < 0 {
				capacity.SetInt64(0)
			}
			info.totalDhcpRelayIPv6 = capacity
		}
		total = info.totalDhcpRelayIPv6
	}
	if time.Since(info.exhaustedCheckTime) < IPReleaseTime {
		return false, nil
	}
	if total == nil {
		return true, nil
	}

	existingIPCount := service.countExistingIPsForPool(*subnet.Path, useStaticPool, true)
	required := big.NewInt(int64(existingIPCount))
	if sharedSubnet && allocatedIPCount.Cmp(required) > 0 {
		required.Set(allocatedIPCount)
	}
	required.Add(required, big.NewInt(int64(ipCount)))
	if useStaticPool {
		required.Add(required, big.NewInt(int64(info.dirtyStaticCountIPv6)))
	} else {
		required.Add(required, big.NewInt(int64(info.dirtyDhcpCountIPv6)))
	}
	return required.Cmp(total) <= 0, nil
}

func ipv6PrefixCapacity(subnet *model.VpcSubnet) (*big.Int, error) {
	const ipv6Bits = net.IPv6len * 8
	prefixLength := int64(64)
	if subnet.Ipv6PrefixLength != nil {
		prefixLength = *subnet.Ipv6PrefixLength
	} else {
		capacity, err := subnetCIDRCapacity(subnet.IpAddresses, ipv6Bits)
		if err != nil || capacity.Sign() > 0 {
			return capacity, err
		}
	}
	if prefixLength < 0 || prefixLength > ipv6Bits {
		return nil, fmt.Errorf("invalid IPv6 prefix length %d for Subnet %s", prefixLength, *subnet.Path)
	}
	return new(big.Int).Lsh(big.NewInt(1), uint(ipv6Bits-prefixLength)), nil
}

func subnetCIDRCapacity(cidrs []string, addressBits int) (*big.Int, error) {
	capacity := new(big.Int)
	for _, cidr := range cidrs {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			return nil, err
		}
		prefixLength, bits := network.Mask.Size()
		if bits == addressBits {
			capacity.Add(capacity, new(big.Int).Lsh(big.NewInt(1), uint(bits-prefixLength)))
		}
	}
	return capacity, nil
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

// ReleasePortInSubnet undoes AllocatePortFromSubnet's reservation. Params must match the
// original Allocate call so the same pool counters are decremented.
func (service *SubnetPortService) ReleasePortInSubnet(path string, interfaceIPType v1alpha1.IPAddressType, staticIPAllocationType v1alpha1.StaticIPAllocationType, addressBindings []v1alpha1.PortAddressBinding) {
	obj, ok := service.SubnetPortStore.PortCountInfo.Load(path)
	if !ok {
		log.Error(nil, "Subnet does not have Subnetport to remove", "Subnet", path)
		return
	}
	info := obj.(*CountInfo)
	info.lock.Lock()
	defer info.lock.Unlock()
	for _, binding := range addressBindings {
		if ip := net.ParseIP(binding.IPAddress); ip != nil {
			info.requestedIPs.Delete(ip.String())
		}
	}

	ipv4Count, ipv6Count := util.CountAddressBindingsByFamily(addressBindings)
	if util.IPAddressTypeIncludesIPv4(interfaceIPType) && ipv4Count == 0 {
		ipv4Count = 1
	}
	if util.IPAddressTypeIncludesIPv6(interfaceIPType) && ipv6Count == 0 {
		ipv6Count = 1
	}

	if util.IPAddressTypeIncludesIPv4(interfaceIPType) {
		if util.StaticIPAllocationTypeIncludesIPv4(staticIPAllocationType) {
			if info.dirtyStaticCount < ipv4Count {
				log.Error(nil, "Subnet does not have IPv4 static IP to remove for SubnetPort", "Subnet", path)
			} else {
				info.dirtyStaticCount -= ipv4Count
				log.Trace("Release Subnetport from Subnet", "Subnet", path, "dirtyStaticCount", info.dirtyStaticCount)
			}
		} else {
			if info.dirtyDhcpCount < ipv4Count {
				log.Error(nil, "Subnet does not have IPv4 dhcp IP to remove for SubnetPort", "Subnet", path)
			} else {
				info.dirtyDhcpCount -= ipv4Count
				log.Trace("Release Subnetport from Subnet", "Subnet", path, "dirtyDhcpCount", info.dirtyDhcpCount)
			}
		}
	}

	if util.IPAddressTypeIncludesIPv6(interfaceIPType) {
		if util.StaticIPAllocationTypeIncludesIPv6(staticIPAllocationType) {
			if info.dirtyStaticCountIPv6 < ipv6Count {
				log.Error(nil, "Subnet does not have IPv6 static IP to remove for SubnetPort", "Subnet", path)
			} else {
				info.dirtyStaticCountIPv6 -= ipv6Count
				log.Trace("Release Subnetport from Subnet", "Subnet", path, "dirtyStaticCountIPv6", info.dirtyStaticCountIPv6)
			}
		} else {
			if info.dirtyDhcpCountIPv6 < ipv6Count {
				log.Error(nil, "Subnet does not have IPv6 dhcp IP to remove for SubnetPort", "Subnet", path)
			} else {
				info.dirtyDhcpCountIPv6 -= ipv6Count
				log.Trace("Release Subnetport from Subnet", "Subnet", path, "dirtyDhcpCountIPv6", info.dirtyDhcpCountIPv6)
			}
		}
	}
}

// IsEmptySubnet check if there is any SubnetPort created or being creating on the Subnet.
func (service *SubnetPortService) IsEmptySubnet(path string) bool {
	portCount := len(service.GetPortsOfSubnet(path))
	obj, ok := service.SubnetPortStore.PortCountInfo.Load(path)
	if ok {
		info := obj.(*CountInfo)
		portCount += info.dirtyStaticCount + info.dirtyDhcpCount + info.dirtyStaticCountIPv6 + info.dirtyDhcpCountIPv6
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

// GetDefaultInterfaceIPType returns the SubnetPort default interfaceIPType
// when interfaceIPType is not set,
// the default value is IPv4 if parent Subnet/SubnetSet IPAddressType is IPv4 or IPv4IPv6;
// the default value is IPv6 if parent Subnet/SubnetSet IPAddressType is IPv6.
func GetDefaultInterfaceIPType(interfaceIPType v1alpha1.IPAddressType, parentIPAddressType v1alpha1.IPAddressType) (v1alpha1.IPAddressType, error) {
	if interfaceIPType != "" {
		if parentIPAddressType == "" {
			return "", fmt.Errorf("Subnet/SubnetSet IPAddressType is not determined")
		}
		if !controllercommon.IsSupersetIPAddressTypes(parentIPAddressType, interfaceIPType) {
			return "", fmt.Errorf("Subnet/SubnetSet IPAddressType %q is not a superset of interfaceIPType %q", parentIPAddressType, interfaceIPType)
		}
		return interfaceIPType, nil
	}
	if parentIPAddressType == v1alpha1.IPAddressTypeIPv6 {
		return v1alpha1.IPAddressTypeIPv6, nil
	}
	return v1alpha1.IPAddressTypeIPv4, nil
}
