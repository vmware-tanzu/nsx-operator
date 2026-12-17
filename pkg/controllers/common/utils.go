package common

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/clock"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/metrics"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

const (
	// NSX API IP Address Types
	NSXIPAddressTypeIPv4     = "IPV4"
	NSXIPAddressTypeIPv6     = "IPV6"
	NSXIPAddressTypeIPv4IPv6 = "IPV4_IPV6"
	NSXIPAddressTypeNone     = "NONE"
)

var (
	log                     = logger.Log
	SubnetSetLocks          sync.Map
	NetworkSubnetSetNameMap = map[string]string{
		servicecommon.DefaultPodNetwork: servicecommon.LabelDefaultPodSubnetSet,
		servicecommon.DefaultVMNetwork:  servicecommon.LabelDefaultVMSubnetSet,
	}
)

func IsSharedSubnetPath(ctx context.Context, client k8sclient.Client, path string, ns string) (bool, error) {
	associatedResource, err := servicecommon.ConvertSubnetPathToAssociatedResource(path)
	if err != nil {
		return false, err
	}
	subnetList := &v1alpha1.SubnetList{}
	err = client.List(ctx, subnetList, k8sclient.InNamespace(ns), k8sclient.MatchingFields{util.SubnetAssociatedResource: associatedResource})
	if err != nil {
		log.Error(err, "Failed to list Subnet CR", "indexValue", associatedResource)
		return false, err
	}
	if len(subnetList.Items) == 0 {
		log.Debug("Subnet is not a shared Subnet", "path", path)
		return false, nil
	}
	log.Debug("Subnet is a shared Subnet", "path", path)
	return true, nil
}

// For auto-created SubnetSet, get NSX Subnets by SubnetSet CR ID
// For SubnetSet with Subnet specified, get NSX Subnets based on the SubnetCR
func GetNSXSubnetsForSubnetSet(client k8sclient.Client, subnetSet *v1alpha1.SubnetSet, subnetService servicecommon.SubnetServiceProvider) ([]*model.VpcSubnet, error) {
	var subnets []*model.VpcSubnet
	if subnetSet.Spec.SubnetNames == nil {
		return subnetService.GetSubnetsByIndex(servicecommon.TagScopeSubnetSetCRUID, string(subnetSet.UID)), nil
	}
	for _, subnetName := range *subnetSet.Spec.SubnetNames {
		subnetCR := &v1alpha1.Subnet{}
		namespacedName := types.NamespacedName{
			Name:      subnetName,
			Namespace: subnetSet.Namespace,
		}
		if err := client.Get(context.TODO(), namespacedName, subnetCR); err != nil {
			log.Error(err, "Failed to get Subnet CR", "SubnetCR", namespacedName)
			return subnets, err
		}
		nsxSubnet, err := subnetService.GetSubnetByCR(subnetCR)
		if err != nil {
			log.Error(err, "Failed to get NSX Subnet under SubnetSet", "Namespace", subnetCR.Namespace, "SubnetSet", subnetSet.Name, "Subnet", subnetCR.Name)
			return subnets, err
		}
		subnets = append(subnets, nsxSubnet)
	}
	return subnets, nil
}

func getSubnetFromVPCNetworkConfiguration(vpcService servicecommon.VPCServiceProvider, ns string, defaultSubnetSetFor string) (sets.Set[string], error) {
	subnetPaths := sets.New[string]()
	vpcNetworkConfig, err := GetVpcNetworkConfig(vpcService, ns)
	if err != nil {
		return subnetPaths, err
	}
	for _, subnet := range vpcNetworkConfig.Spec.Subnets {
		if defaultSubnetSetFor == servicecommon.DefaultPodNetwork && subnet.PodDefault {
			subnetPaths.Insert(subnet.Path)
		} else if defaultSubnetSetFor == servicecommon.DefaultVMNetwork && subnet.VMDefault {
			subnetPaths.Insert(subnet.Path)
		}
	}
	return subnetPaths, nil
}

// ResolveEffectiveStaticIPAllocationType returns the StaticIPAllocationType a SubnetPort
// actually allocates from for the given candidate Subnet: the CR-set value if present,
// otherwise the same default the SubnetPort controller backfills the CR with.
func ResolveEffectiveStaticIPAllocationType(rawStaticIPAllocationType v1alpha1.StaticIPAllocationType, nsxSubnet *model.VpcSubnet, interfaceIPType v1alpha1.IPAddressType, addressBindings []v1alpha1.PortAddressBinding) v1alpha1.StaticIPAllocationType {
	if rawStaticIPAllocationType != "" {
		return rawStaticIPAllocationType
	}
	return util.ComputeDefaultStaticIPAllocationType(nsxSubnet, interfaceIPType, addressBindings)
}

// Get a Subnet with available IPs from the pre-created SubnetSet. Also returns the
// StaticIPAllocationType actually resolved for the winning Subnet, so callers can release
// the same pool capacity they reserved without having to recompute it later from state that
// may no longer be available (e.g. if a later step fails).
// Use a live reader when migration admission checks per-namespace providers.
func GetSubnetFromSubnetSet(reader k8sclient.Reader, subnetSet *v1alpha1.SubnetSet, vpcService servicecommon.VPCServiceProvider, subnetService servicecommon.SubnetServiceProvider, subnetPortService servicecommon.SubnetPortServiceProvider, interfaceIPType v1alpha1.IPAddressType, rawStaticIPAllocationType v1alpha1.StaticIPAllocationType, addressBindings []v1alpha1.PortAddressBinding, enableNetworkMigration bool, portUID ...types.UID) (string, v1alpha1.StaticIPAllocationType, error) {
	var requestedIPs []net.IP
	var err error
	if enableNetworkMigration {
		requestedIPs, err = util.RequestedBindingIPs(addressBindings)
		if err != nil {
			return "", "", err
		}
	}
	matched := false
	var errList []error
	defaultSubnetSetFor := util.GetSubnetSetKind(subnetSet)
	subnetPathsFromConfig := sets.New[string]()
	// Get default Subnets from VPCNetworkConfiguration CR
	if len(defaultSubnetSetFor) > 0 {
		subnetPathsFromConfig, err = getSubnetFromVPCNetworkConfiguration(vpcService, subnetSet.Namespace, defaultSubnetSetFor)
		if err != nil {
			log.Error(err, "Failed to get Subnet for default Network in VPCNetworkConfiguration")
			return "", "", err
		}
	}
	for _, subnetName := range *subnetSet.Spec.SubnetNames {
		subnetCR := &v1alpha1.Subnet{}
		if err := reader.Get(context.Background(), types.NamespacedName{Namespace: subnetSet.Namespace, Name: subnetName}, subnetCR); err != nil {
			log.Error(err, "Failed to get Subnet for SubnetSet", "Subnet", subnetName, "SubnetSet", subnetSet.Name, "Namespace", subnetSet.Namespace)
			errList = append(errList, err)
			continue
		}
		if enableNetworkMigration {
			// A pre-created collection may be eligible while an individual managed
			// member is not. Check the actual member before reserving any capacity.
			allowed, err := CanReconcileSubnetResource(context.Background(), reader, subnetCR)
			if err != nil {
				errList = append(errList, fmt.Errorf("failed to check Subnet %s/%s provider eligibility: %w", subnetCR.Namespace, subnetCR.Name, err))
				continue
			}
			if !allowed {
				errList = append(errList, fmt.Errorf("Subnet %s/%s is not eligible for the namespace network provider", subnetCR.Namespace, subnetCR.Name))
				continue
			}
		}
		nsxSubnet, err := subnetService.GetSubnetByCR(subnetCR)
		if err != nil {
			log.Error(err, "Failed to get NSX Subnet for SubnetSet", "Subnet", subnetName, "SubnetSet", subnetSet.Name, "Namespace", subnetSet.Namespace)
			errList = append(errList, err)
			continue
		}
		// For default network, race between wcpsvc and NSX Operator on removing Subnet from default SubnetSet
		// may result in difference between Subnets in VPCNetworkConfiguration and default SubnetSet
		// We should not allow new SubnetPort to be created on the Subnet already removed from VPCNetworkConfiguration
		// but still exist in SubnetSet CR due to stale SubnetPorts
		if len(defaultSubnetSetFor) > 0 {
			if !subnetPathsFromConfig.Has(*nsxSubnet.Path) {
				log.Info("Shared Subnet for default network is removed from VPCNetworkConfiguration, skipped", "Subnet", *nsxSubnet.Path)
				continue
			}
		}
		if enableNetworkMigration {
			matches, err := subnetContainsRequestedIPs(nsxSubnet, requestedIPs)
			if err != nil {
				errList = append(errList, err)
				continue
			}
			if !matches {
				continue
			}
		}
		matched = true
		effectiveStaticType := ResolveEffectiveStaticIPAllocationType(rawStaticIPAllocationType, nsxSubnet, interfaceIPType, addressBindings)
		canAllocate, err := subnetPortService.AllocatePortFromSubnet(nsxSubnet, servicecommon.IsSharedSubnet(subnetCR), interfaceIPType, effectiveStaticType, addressBindings, portUID...)
		if err != nil {
			log.Error(err, "Failed to check capacity of NSX Subnet", "Subnet", subnetName, "SubnetSet", subnetSet.Name, "Namespace", subnetSet.Namespace, "NSXSubnet", nsxSubnet.Id)
			errList = append(errList, err)
			continue
		}
		if canAllocate {
			return *nsxSubnet.Path, effectiveStaticType, nil
		}
	}
	if len(requestedIPs) > 0 {
		return "", "", requestedSubnetAllocationError(subnetSet, requestedIPs, matched, errList)
	}
	if len(errList) > 0 {
		return "", "", errors.Join(errList...)
	}
	return "", "", fmt.Errorf("all Subnets for SubnetSet %s/%s are not available", subnetSet.Namespace, subnetSet.Name)
}

func subnetContainsRequestedIPs(subnet *model.VpcSubnet, ips []net.IP) (bool, error) {
	if len(ips) == 0 {
		return true, nil
	}
	var networks []*net.IPNet
	for _, cidr := range subnet.IpAddresses {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			return false, fmt.Errorf("invalid Subnet CIDR %q: %w", cidr, err)
		}
		networks = append(networks, network)
	}
	for _, ip := range ips {
		contains := false
		for _, network := range networks {
			if network.Contains(ip) {
				contains = true
				break
			}
		}
		if !contains {
			return false, nil
		}
	}
	return true, nil
}

func requestedSubnetAllocationError(subnetSet *v1alpha1.SubnetSet, ips []net.IP, matched bool, causes []error) error {
	message := fmt.Sprintf("no eligible Subnet in SubnetSet %s/%s contains all requested IPs %v", subnetSet.Namespace, subnetSet.Name, ips)
	if matched {
		message = fmt.Sprintf("matching Subnets in SubnetSet %s/%s cannot allocate requested IPs %v", subnetSet.Namespace, subnetSet.Name, ips)
	}
	return errors.Join(append([]error{errors.New(message)}, causes...)...)
}

// IsNamespaceInTepLessMode checks if the namespace has a VLAN-backed VPC (tepless mode).
func IsNamespaceInTepLessMode(client k8sclient.Client, namespace string) (bool, error) {
	log.Debug("Checking if namespace is in tepless mode", "namespace", namespace)
	networkInfoList := &v1alpha1.NetworkInfoList{}
	err := client.List(context.TODO(), networkInfoList, &k8sclient.ListOptions{Namespace: namespace})
	if err != nil {
		log.Error(err, "Failed to list NetworkInfo for tepless check", "namespace", namespace)
		return false, fmt.Errorf("failed to list NetworkInfo: %v", err)
	}
	if len(networkInfoList.Items) == 0 {
		err := fmt.Errorf("no NetworkInfo found in namespace %s", namespace)
		log.Error(err, "NetworkInfo not ready")
		return false, err
	}
	networkInfo := &networkInfoList.Items[0]
	if len(networkInfo.VPCs) == 0 {
		err := fmt.Errorf("no VPC found in NetworkInfo for namespace %s", namespace)
		log.Error(err, "NetworkInfo not ready")
		return false, err
	}
	if networkInfo.VPCs[0].NetworkStack == "" {
		err := errors.New("NetworkStack is not set in NetworkInfo CRD")
		log.Error(err, "NetworkInfo not ready")
		return false, err
	}
	return networkInfo.VPCs[0].NetworkStack == v1alpha1.VLANBackedVPC, nil
}

// AllocateSubnetFromSubnetSet also returns the StaticIPAllocationType actually resolved for
// the Subnet it picked, so callers can release the same pool capacity they reserved without
// having to recompute it later from state that may no longer be available.
func AllocateSubnetFromSubnetSet(client k8sclient.Client, apiReader k8sclient.Reader, subnetSet *v1alpha1.SubnetSet, vpcService servicecommon.VPCServiceProvider, subnetService servicecommon.SubnetServiceProvider, subnetPortService servicecommon.SubnetPortServiceProvider, interfaceIPType v1alpha1.IPAddressType, rawStaticIPAllocationType v1alpha1.StaticIPAllocationType, addressBindings []v1alpha1.PortAddressBinding, enableNetworkMigration bool, portUID ...types.UID) (string, v1alpha1.StaticIPAllocationType, *types.UID, *sync.RWMutex, error) {
	var requestedIPs []net.IP
	if enableNetworkMigration {
		var err error
		requestedIPs, err = util.RequestedBindingIPs(addressBindings)
		if err != nil {
			return "", "", nil, nil, err
		}
	}
	if subnetSet.Spec.SubnetDHCPConfig.Mode == v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeRelay) {
		// From NSX Operator 9.1.1, DHCPRelay SubnetSet is no longer supported.
		return "", "", nil, nil, fmt.Errorf("Creating SubnetPort on DHCPRelay SubnetSet is not supported")
	}
	if subnetSet.Spec.SubnetNames != nil {
		// Use Read lock to allow SubnetPorts created parallelly on the pre-created SubnetSet
		// and block the SubnetPort creation when the SubnetSet is updated
		subnetSetLock := RLockSubnetSet(subnetSet.UID)
		// Retrieve the SubnetSet again to avoid it being updated before acquiring the lock
		if err := apiReader.Get(context.Background(), types.NamespacedName{Namespace: subnetSet.Namespace, Name: subnetSet.Name}, subnetSet); err != nil {
			return "", "", &subnetSet.UID, subnetSetLock, err
		}
		memberReader := k8sclient.Reader(client)
		if enableNetworkMigration && config.IsPerNamespaceProvidersSupported() {
			// Cached member annotations or namespace providers may predate a switch
			// to shared ownership. Validate against the same live view as the parent.
			memberReader = apiReader
		}
		nsxSubnet, staticIPAllocationType, err := GetSubnetFromSubnetSet(memberReader, subnetSet, vpcService, subnetService, subnetPortService, interfaceIPType, rawStaticIPAllocationType, addressBindings, enableNetworkMigration, portUID...)
		return nsxSubnet, staticIPAllocationType, &subnetSet.UID, subnetSetLock, err
	}
	// Use SubnetSet uuid lock to make sure when multiple ports are created on the same SubnetSet, only one Subnet will be created
	subnetSetLock := WLockSubnetSet(subnetSet.GetUID())
	defer WUnlockSubnetSet(subnetSet.GetUID(), subnetSetLock)
	subnetList := subnetService.GetSubnetsByIndex(servicecommon.TagScopeSubnetSetCRUID, string(subnetSet.GetUID()))
	matched := false
	var errList []error
	for _, nsxSubnet := range subnetList {
		if enableNetworkMigration {
			matches, err := subnetContainsRequestedIPs(nsxSubnet, requestedIPs)
			if err != nil {
				errList = append(errList, err)
				continue
			}
			if !matches {
				continue
			}
		}
		matched = true
		effectiveStaticType := ResolveEffectiveStaticIPAllocationType(rawStaticIPAllocationType, nsxSubnet, interfaceIPType, addressBindings)
		canAllocate, err := subnetPortService.AllocatePortFromSubnet(nsxSubnet, false, interfaceIPType, effectiveStaticType, addressBindings, portUID...)
		if err != nil {
			if len(requestedIPs) > 0 {
				errList = append(errList, err)
				continue
			}
			return "", "", nil, nil, err
		}
		if canAllocate {
			return *nsxSubnet.Path, effectiveStaticType, nil, nil, nil
		}
	}
	// Creating an arbitrary new member cannot satisfy an explicit address request.
	if len(requestedIPs) > 0 {
		return "", "", nil, nil, requestedSubnetAllocationError(subnetSet, requestedIPs, matched, errList)
	}
	tags := subnetService.GenerateSubnetNSTags(subnetSet)
	if tags == nil {
		return "", "", nil, nil, errors.New("failed to generate subnet tags")
	}
	log.Info("The existing subnets are not available, creating new subnet", "subnetList", subnetList, "subnetSet.Name", subnetSet.Name, "subnetSet.Namespace", subnetSet.Namespace)
	vpcInfoList := vpcService.ListVPCInfo(subnetSet.Namespace)
	if len(vpcInfoList) == 0 {
		err := errors.New("no VPC found")
		log.Error(err, "Failed to allocate Subnet")
		return "", "", nil, nil, err
	}
	nsxSubnet, err := subnetService.CreateOrUpdateSubnet(subnetSet, vpcInfoList[0], tags)
	if err != nil {
		return "", "", nil, nil, err
	}
	effectiveStaticType := ResolveEffectiveStaticIPAllocationType(rawStaticIPAllocationType, nsxSubnet, interfaceIPType, addressBindings)
	canAllocate, err := subnetPortService.AllocatePortFromSubnet(nsxSubnet, false, interfaceIPType, effectiveStaticType, addressBindings, portUID...)
	if err != nil {
		return "", "", nil, nil, err
	}
	if canAllocate {
		return *nsxSubnet.Path, effectiveStaticType, nil, nil, nil
	}
	return "", "", nil, nil, fmt.Errorf("cannot allocate Port from SubnetSet %s", subnetSet.Name)
}

func GetDefaultSubnetSetByNamespace(client k8sclient.Client, namespace string, resourceType string) (*v1alpha1.SubnetSet, error) {
	subnetSetList := &v1alpha1.SubnetSetList{}
	subnetSetSelector := &metav1.LabelSelector{
		MatchLabels: map[string]string{
			servicecommon.LabelDefaultNetwork: resourceType,
		},
	}
	labelSelector, _ := metav1.LabelSelectorAsSelector(subnetSetSelector)
	opts := &k8sclient.ListOptions{
		LabelSelector: labelSelector,
		Namespace:     namespace,
	}
	if err := client.List(context.Background(), subnetSetList, opts); err != nil {
		log.Error(err, "Failed to list default SubnetSet CR", "Namespace", namespace)
		return nil, err
	}
	if len(subnetSetList.Items) == 0 {
		return nil, errors.New("default SubnetSet not found")
	} else if len(subnetSetList.Items) > 1 {
		return nil, errors.New("multiple default SubnetSets found")
	}
	subnetSet := subnetSetList.Items[0]
	log.Info("Got default SubnetSet", "subnetset.Name", subnetSet.Name, "subnetset.uid", subnetSet.UID)
	return &subnetSet, nil

}

func NodeIsMaster(node *v1.Node) bool {
	for k := range node.Labels {
		if k == LabelK8sMasterRole || k == LabelK8sControlRole {
			return true
		}
	}
	return false
}

func GetVirtualMachineNameForSubnetPort(subnetPort *v1alpha1.SubnetPort) (string, string, error) {
	annotations := subnetPort.GetAnnotations()
	if annotations == nil {
		return "", "", nil
	}
	attachmentRef, exist := annotations[servicecommon.AnnotationAttachmentRef]
	if !exist {
		return "", "", nil
	}
	array := strings.Split(attachmentRef, "/")
	if len(array) != 3 || !strings.EqualFold(array[0], servicecommon.ResourceTypeVirtualMachine) {
		err := fmt.Errorf("invalid annotation value of '%s': %s", servicecommon.AnnotationAttachmentRef, attachmentRef)
		return "", "", err
	}
	return array[1], array[2], nil
}

// NumReconcile now uses the fix number of concurrency
func NumReconcile() int {
	return MaxConcurrentReconciles
}

func GenericGarbageCollector(cancel chan bool, timeout time.Duration, f func(ctx context.Context) error) {
	genericGarbageCollector(cancel, timeout, f, clock.RealClock{})
}

func genericGarbageCollector(cancel chan bool, timeout time.Duration, f func(ctx context.Context) error, gcClock clock.WithTicker) {
	ctx := context.Background()
	ticker := gcClock.NewTicker(timeout)
	defer ticker.Stop()

	for {
		select {
		case <-cancel:
			return
		case <-ticker.C():
			f(ctx)
		}
	}
}

type UpdateSuccessStatusFn func(k8sclient.Client, context.Context, k8sclient.Object, metav1.Time, ...interface{})

type UpdateFailStatusFn func(k8sclient.Client, context.Context, k8sclient.Object, metav1.Time, error, ...interface{})

type StatusUpdater struct {
	Client          k8sclient.Client
	NSXConfig       *config.NSXOperatorConfig
	Recorder        record.EventRecorder
	MetricResType   string
	NSXResourceType string
	ResourceType    string
}

func (u *StatusUpdater) UpdateSuccess(ctx context.Context, obj k8sclient.Object, setStatusFn UpdateSuccessStatusFn, args ...interface{}) {
	log.Info(fmt.Sprintf("Successfully created or updated %s CR", u.ResourceType), "Namespace", obj.GetNamespace(), "Name", obj.GetName())
	if setStatusFn != nil {
		setStatusFn(u.Client, ctx, obj, metav1.Now(), args...)
	}
	u.Recorder.Event(obj, v1.EventTypeNormal, ReasonSuccessfulUpdate, fmt.Sprintf("%s CR has been successfully updated", u.ResourceType))
	metrics.CounterInc(u.NSXConfig, metrics.ControllerUpdateSuccessTotal, u.MetricResType)
}

func (u *StatusUpdater) UpdateFail(ctx context.Context, obj k8sclient.Object, err error, msg string, setStatusFn UpdateFailStatusFn, args ...interface{}) {
	log.Error(err, fmt.Sprintf("Failed to create or update %s CR", u.ResourceType), "Reason", msg, "Namespace", obj.GetNamespace(), "Name", obj.GetName())
	if setStatusFn != nil {
		setStatusFn(u.Client, ctx, obj, metav1.Now(), err, args...)
	}
	u.Recorder.Event(obj, v1.EventTypeWarning, ReasonFailUpdate, fmt.Sprintf("%v", err))
	metrics.CounterInc(u.NSXConfig, metrics.ControllerUpdateFailTotal, u.MetricResType)
}

func (u *StatusUpdater) DeleteSuccess(namespacedName types.NamespacedName, obj k8sclient.Object) {
	log.Info(fmt.Sprintf("Successfully deleted %s CR", u.ResourceType), u.ResourceType, namespacedName)
	if obj != nil {
		u.Recorder.Event(obj, v1.EventTypeNormal, ReasonSuccessfulDelete, fmt.Sprintf("%s CR has been successfully deleted", u.ResourceType))
	}
	metrics.CounterInc(u.NSXConfig, metrics.ControllerDeleteSuccessTotal, u.MetricResType)
}

func (u *StatusUpdater) DeleteFail(namespacedName types.NamespacedName, obj k8sclient.Object, err error) {
	log.Error(err, fmt.Sprintf("Failed to delete NSX %s, would retry exponentially", u.NSXResourceType), u.ResourceType, namespacedName)
	if obj != nil {
		u.Recorder.Event(obj, v1.EventTypeWarning, ReasonFailDelete, fmt.Sprintf("%v", err))
	}
	metrics.CounterInc(u.NSXConfig, metrics.ControllerDeleteFailTotal, u.MetricResType)
}

func (u *StatusUpdater) IncreaseSyncTotal() {
	metrics.CounterInc(u.NSXConfig, metrics.ControllerSyncTotal, u.MetricResType)
}

func (u *StatusUpdater) IncreaseUpdateTotal() {
	metrics.CounterInc(u.NSXConfig, metrics.ControllerUpdateTotal, u.MetricResType)
}

func (u *StatusUpdater) IncreaseDeleteTotal() {
	metrics.CounterInc(u.NSXConfig, metrics.ControllerDeleteTotal, u.MetricResType)
}

func (u *StatusUpdater) IncreaseDeleteSuccessTotal() {
	metrics.CounterInc(u.NSXConfig, metrics.ControllerDeleteSuccessTotal, u.MetricResType)
}

func (u *StatusUpdater) IncreaseDeleteFailTotal() {
	metrics.CounterInc(u.NSXConfig, metrics.ControllerDeleteFailTotal, u.MetricResType)
}

func NewStatusUpdater(client k8sclient.Client, nsxConfig *config.NSXOperatorConfig, recorder record.EventRecorder, metricResType string, nsxResourceType string, resourceType string) StatusUpdater {
	return StatusUpdater{
		Client:          client,
		NSXConfig:       nsxConfig,
		Recorder:        recorder,
		MetricResType:   metricResType,
		NSXResourceType: nsxResourceType,
		ResourceType:    resourceType,
	}
}

func WLockSubnetSet(uuid types.UID) *sync.RWMutex {
	lock := sync.RWMutex{}
	subnetSetLock, _ := SubnetSetLocks.LoadOrStore(uuid, &lock)
	log.Trace("Write lock SubnetSet", "uuid", uuid)
	subnetSetLock.(*sync.RWMutex).Lock()
	return subnetSetLock.(*sync.RWMutex)
}

func RLockSubnetSet(uuid types.UID) *sync.RWMutex {
	lock := sync.RWMutex{}
	subnetSetLock, _ := SubnetSetLocks.LoadOrStore(uuid, &lock)
	log.Trace("Read lock SubnetSet", "uuid", uuid)
	subnetSetLock.(*sync.RWMutex).RLock()
	return subnetSetLock.(*sync.RWMutex)
}

func WUnlockSubnetSet(uuid types.UID, subnetSetLock *sync.RWMutex) {
	if subnetSetLock != nil {
		log.Trace("Write unlock SubnetSet", "uuid", uuid)
		subnetSetLock.Unlock()
	}
}

func RUnlockSubnetSet(uuid types.UID, subnetSetLock *sync.RWMutex) {
	if subnetSetLock != nil {
		subnetSetLock.RUnlock()
	}
}

func UpdateReconfigureNicAnnotation(client k8sclient.Client, reader k8sclient.Reader, ctx context.Context, obj k8sclient.Object, value string, opts ...k8sclient.UpdateOption) error {
	if reader == nil {
		reader = client
	}
	key := types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}
	err := reader.Get(ctx, key, obj)
	if err != nil {
		log.Error(err, "Failed to get Object", "key", key)
		return err
	}
	anno := obj.GetAnnotations()
	if anno == nil {
		anno = map[string]string{}
	}
	restoreValue, ok := anno[servicecommon.AnnotationReconfigureNic]
	if ok {
		// Append the value to annotation if it is an interface name
		if restoreValue == "" || value == "true" {
			restoreValue = value
		} else if !strings.Contains(restoreValue, value) {
			restoreValue += fmt.Sprintf(", %s", value)
		}
	} else {
		restoreValue = value
	}
	anno[servicecommon.AnnotationReconfigureNic] = restoreValue
	obj.SetAnnotations(anno)
	if err = client.Update(ctx, obj, opts...); err != nil {
		return err
	}
	updateOptions := (&k8sclient.UpdateOptions{}).ApplyOptions(opts)
	if len(updateOptions.DryRun) > 0 {
		log.Info("Dryrun update workload restore annotation", "kind", obj.GetObjectKind(), "key", key, "annotation", restoreValue)
	} else {
		log.Info("Update workload restore annotation", "kind", obj.GetObjectKind(), "key", key, "annotation", restoreValue)
	}
	return nil
}

// SetReconfigureNicStatus sets PodNetworkReconfigRequired condition to true on Pod to inform spherelet the SubnetPort is restored with another vif ID.
func SetReconfigureNicStatus(client k8sclient.Client, reader k8sclient.Reader, ctx context.Context, pod *v1.Pod) error {
	// Each retry must start from persisted state, not a Pod mutated by a failed update.
	latestPod := &v1.Pod{}
	if err := reader.Get(ctx, k8sclient.ObjectKeyFromObject(pod), latestPod); err != nil {
		return err
	}
	if latestPod.UID != pod.UID {
		return fmt.Errorf("Pod %s/%s UID changed from %s to %s", pod.Namespace, pod.Name, pod.UID, latestPod.UID)
	}
	newConditions := []v1.PodCondition{
		{
			Type:               v1.PodConditionType("PodNetworkReconfigRequired"),
			Status:             v1.ConditionTrue,
			Reason:             "ReconfigureNic",
			LastTransitionTime: metav1.Now(),
		},
	}
	return UpdatePodStatusConditions(client, ctx, latestPod, newConditions)
}

func UpdatePodStatusConditions(client k8sclient.Client, ctx context.Context, pod *v1.Pod, newConditions []v1.PodCondition) error {
	conditionsUpdated := false
	for i := range newConditions {
		if MergePodStatusCondition(pod, &newConditions[i]) {
			conditionsUpdated = true
		}
	}

	if conditionsUpdated {
		err := client.Status().Update(ctx, pod)
		if err != nil {
			log.Error(err, "Failed to update Pod status", "Name", pod.Name, "Namespace", pod.Namespace)
			return err
		}
		log.Trace("Updated pod", "Name", pod.Name, "Namespace", pod.Namespace,
			"New Conditions", newConditions)
	}
	return nil
}

func MergePodStatusCondition(pod *v1.Pod, newCondition *v1.PodCondition) bool {
	matchedCondition := GetExistingPodConditionOfType(newCondition.Type, pod.Status.Conditions)

	if isPodConditionSemanticEqual(matchedCondition, newCondition) {
		log.Trace("Conditions already match", "New Condition", newCondition, "Existing Condition", matchedCondition)
		return false
	}

	if matchedCondition != nil {
		matchedCondition.Reason = newCondition.Reason
		matchedCondition.Message = newCondition.Message
		matchedCondition.Status = newCondition.Status
		matchedCondition.LastTransitionTime = newCondition.LastTransitionTime
	} else {
		pod.Status.Conditions = append(pod.Status.Conditions, *newCondition)
	}
	return true
}

func GetExistingPodConditionOfType(conditionType v1.PodConditionType, existingConditions []v1.PodCondition) *v1.PodCondition {
	for i := range existingConditions {
		if existingConditions[i].Type == conditionType {
			return &existingConditions[i]
		}
	}
	return nil
}

func isPodConditionSemanticEqual(matchedCondition, newCondition *v1.PodCondition) bool {
	return matchedCondition != nil && matchedCondition.Status == newCondition.Status && matchedCondition.Reason == newCondition.Reason && matchedCondition.Message == newCondition.Message
}

// SubnetPortRestoreIP keeps subnet selection and garbage collection in sync.
// A CR recreated from Pod status has an IP but may not yet have a gateway.
func SubnetPortRestoreIP(addresses []v1alpha1.NetworkInterfaceIPAddress) net.IP {
	for _, address := range addresses {
		if ip := net.ParseIP(address.Gateway); ip != nil {
			return ip
		}
		if ip := net.ParseIP(strings.SplitN(address.IPAddress, "/", 2)[0]); ip != nil {
			return ip
		}
	}
	return nil
}

// ErrNoMatchingSubnet distinguishes an unrelated IP from an invalid subnet CIDR.
var ErrNoMatchingSubnet = errors.New("failed to find Subnet matching IP")

func GetSubnetByIP(subnets []*model.VpcSubnet, ip net.IP) (string, error) {
	for _, subnet := range subnets {
		for _, cidr := range subnet.IpAddresses {
			_, ipnet, err := net.ParseCIDR(cidr)
			if err != nil {
				return "", err
			}
			if ipnet.Contains(ip) && subnet.Path != nil {
				return *subnet.Path, nil
			}
		}
	}
	return "", fmt.Errorf("%w %s", ErrNoMatchingSubnet, ip)
}

func listSubnetSet(ctx context.Context, client k8sclient.Client, ns string, label k8sclient.MatchingLabels) (*v1alpha1.SubnetSet, error) {
	var oldObj *v1alpha1.SubnetSet
	list := &v1alpha1.SubnetSetList{}
	if err := client.List(ctx, list, label, k8sclient.InNamespace(ns)); err != nil {
		return nil, err
	}
	if len(list.Items) > 0 {
		log.Info("Default SubnetSet already exists", "label", label, "Namespace", ns)
		oldObj = &list.Items[0]
	}
	return oldObj, nil
}

// IsDefaultSubnetSet reports whether the SubnetSet is a namespace default VM/Pod network SubnetSet managed by the operator.
func IsDefaultSubnetSet(s *v1alpha1.SubnetSet) bool {
	if s == nil {
		return false
	}
	if _, ok := s.Labels[servicecommon.LabelDefaultNetwork]; ok {
		return true
	}
	if _, ok := s.Labels[servicecommon.LabelDefaultSubnetSet]; ok {
		return true
	}
	return s.Name == servicecommon.DefaultVMSubnetSet || s.Name == servicecommon.DefaultPodSubnetSet
}

func ListDefaultSubnetSet(ctx context.Context, client k8sclient.Client, ns string, subnetSetType string) (*v1alpha1.SubnetSet, error) {
	label := k8sclient.MatchingLabels{
		servicecommon.LabelDefaultNetwork: subnetSetType,
	}
	oldObj, err := listSubnetSet(ctx, client, ns, label)
	if err != nil {
		return nil, err
	}
	// check the old formatted default subnetset
	if oldObj == nil {
		newType := NetworkSubnetSetNameMap[subnetSetType]
		label = k8sclient.MatchingLabels{
			servicecommon.LabelDefaultSubnetSet: newType,
		}
		return listSubnetSet(ctx, client, ns, label)
	}
	return oldObj, nil
}

// GetNamespaceType determines the type of the namespace based on the VPCNetworkConfiguration
func GetNamespaceType(ns *v1.Namespace, vnc *v1alpha1.VPCNetworkConfiguration) NameSpaceType {
	anno := ns.Annotations
	if len(anno) > 0 {
		if ncName, exist := anno[servicecommon.AnnotationVPCNetworkConfig]; exist {
			if ncName == "system" {
				return SystemNs
			}
		}
	}
	label := ns.Labels
	if len(label) > 0 {
		if _, exist := label[SupervisorServiceIDLabel]; exist {
			if value, exist := label["managedBy"]; exist && value == VsphereAppPlatformLabel {
				return SVServiceNs
			}
		}
	}
	return NormalNs
}

func CheckNetworkStack(k8sClient k8sclient.Client, ctx context.Context, ns string, resourceType string) error {
	tepless, err := IsTepLessMode(k8sClient, ctx, ns)
	if err != nil {
		return err
	}
	if tepless {
		return fmt.Errorf("%s is not supported in VLANBackedVPC VPC", resourceType)
	}
	return nil
}

func CheckAccessModeOrVisibility(client k8sclient.Client, ctx context.Context, ns string, accessMode string, resourceType string) error {
	tepLess, err := IsTepLessMode(client, ctx, ns)
	if err != nil {
		return err
	}
	log.Trace("CheckAccessModeOrVisibility", "accessMode", accessMode, "resourceType", resourceType, "namespace", ns)
	if resourceType == servicecommon.ResourceTypeIPAddressAllocation {
		if tepLess && (accessMode == string(v1alpha1.IPAddressVisibilityPrivate) || accessMode == string(v1alpha1.IPAddressVisibilityPrivateTGW)) {
			return fmt.Errorf("IPAddressVisibility other than External is not supported for VLANBackedVPC")
		}
	} else {
		if tepLess && (accessMode == string(v1alpha1.AccessModePrivate) || accessMode == string(v1alpha1.AccessModeProject)) {
			return fmt.Errorf("AccessMode other than Public/L2Only is not supported for VLANBackedVPC")
		}

	}
	return nil
}

func GetVpcNetworkConfig(service servicecommon.VPCServiceProvider, ns string) (*v1alpha1.VPCNetworkConfiguration, error) {
	vpcNetworkConfig, err := service.GetVPCNetworkConfigByNamespace(ns)
	if err != nil {
		log.Error(err, "Failed to get VPCNetworkConfig", "Namespace", ns)
		return nil, err
	}
	if vpcNetworkConfig == nil {
		err := fmt.Errorf("VPCNetworkConfig not found")
		log.Error(err, "VPCNetworkConfig is nil", "Namespace", ns)
		return nil, err
	}
	return vpcNetworkConfig, nil
}

func GetDefaultAccessMode(service servicecommon.VPCServiceProvider, ns string) (v1alpha1.AccessMode, *v1alpha1.VPCNetworkConfiguration, error) {
	vpcNetworkConfig, err := GetVpcNetworkConfig(service, ns)
	if err != nil {
		return v1alpha1.AccessMode(""), nil, err
	}
	networkStack, err := service.GetNetworkStackFromNC(vpcNetworkConfig)
	if err != nil {
		log.Error(err, "Failed to get NetworkStack", "Namespace", ns)
		return v1alpha1.AccessMode(""), nil, err
	}
	if networkStack == v1alpha1.FullStackVPC {
		return v1alpha1.AccessMode(v1alpha1.AccessModePrivate), vpcNetworkConfig, nil
	} else {
		return v1alpha1.AccessMode(v1alpha1.AccessModePublic), vpcNetworkConfig, nil
	}
}

// ErrFailedToListNetworkInfo indicates the controller failed to list NetworkInfo resources
var ErrFailedToListNetworkInfo = errors.New("failed to list NetworkInfo in namespace")

func IsTepLessMode(k8sClient k8sclient.Client, ctx context.Context, ns string) (bool, error) {
	networkInfoList := &v1alpha1.NetworkInfoList{}
	err := k8sClient.List(ctx, networkInfoList, k8sclient.InNamespace(ns))
	if err != nil {
		return false, fmt.Errorf("%w %s: %v", ErrFailedToListNetworkInfo, ns, err)
	}
	// if no networkinfo found or no vpc realized, ignore it and let nsx validate it
	if len(networkInfoList.Items) == 0 || len(networkInfoList.Items[0].VPCs) == 0 {
		return false, nil
	}
	for _, vpc := range networkInfoList.Items[0].VPCs {
		if vpc.NetworkStack == v1alpha1.VLANBackedVPC {
			log.Debug("Check network stack", "networkstack", vpc.NetworkStack)
			return true, nil
		}
	}
	return false, nil
}

// IsVirtualNodePod checks the node type published on the Pod before its first reconcile.
func IsVirtualNodePod(pod *v1.Pod) bool {
	return pod.Annotations[servicecommon.AnnotationPodNodeType] == servicecommon.PodNodeTypeVirtualNode
}

// PodIsDeleted reports whether the Pod has reached a terminal phase (Succeeded / Failed).
func PodIsDeleted(pod *v1.Pod) bool {
	if pod == nil {
		return false
	}
	return pod.Status.Phase == v1.PodSucceeded ||
		pod.Status.Phase == v1.PodFailed
}

// ConvertCRIPAddressTypeToNSX converts CR IPAddressType to NSX API format
// v1alpha1 format: IPv4, IPv6, IPv4IPv6
// NSX format: IPV4, IPV6, IPV4_IPV6
func ConvertCRIPAddressTypeToNSX(crType v1alpha1.IPAddressType) string {
	switch crType {
	case v1alpha1.IPAddressTypeIPv4:
		return NSXIPAddressTypeIPv4
	case v1alpha1.IPAddressTypeIPv6:
		return NSXIPAddressTypeIPv6
	case v1alpha1.IPAddressTypeIPv4IPv6:
		return NSXIPAddressTypeIPv4IPv6
	default:
		log.Warn("Unknown IP address type, defaulting to IPv4", "unknownType", string(crType))
		return NSXIPAddressTypeIPv4
	}
}

// ConvertCRStaticIPAddressTypeToNSX converts CR StaticIPAddressType to NSX API format
// v1alpha1 format: IPv4, IPv6, IPv4IPv6, None
// NSX format: IPV4, IPV6, IPV4_IPV6, NONE
func ConvertCRStaticIPAddressTypeToNSX(crType v1alpha1.StaticIPAllocationType) string {
	switch crType {
	case v1alpha1.StaticIPAllocationTypeIPv4:
		return NSXIPAddressTypeIPv4
	case v1alpha1.StaticIPAllocationTypeIPv6:
		return NSXIPAddressTypeIPv6
	case v1alpha1.StaticIPAllocationTypeIPv4IPv6:
		return NSXIPAddressTypeIPv4IPv6
	case v1alpha1.StaticIPAllocationTypeNone, "":
		return NSXIPAddressTypeNone
	default:
		log.Warn("Unknown IP address type, defaulting to IPv4", "unknownType", string(crType))
		return NSXIPAddressTypeIPv4
	}
}

// ConvertNSXIPAddressTypeToCR converts NSX API IPAddressType to CR format
// NSX format: IPV4, IPV6, IPV4_IPV6
// v1alpha1 format: IPV4, IPV6, IPV4IPV6
func ConvertNSXIPAddressTypeToCR(nsxType string) v1alpha1.IPAddressType {
	switch nsxType {
	case NSXIPAddressTypeIPv4:
		return v1alpha1.IPAddressTypeIPv4
	case NSXIPAddressTypeIPv6:
		return v1alpha1.IPAddressTypeIPv6
	case NSXIPAddressTypeIPv4IPv6:
		return v1alpha1.IPAddressTypeIPv4IPv6
	default:
		log.Warn("Unknown IP address type, defaulting to IPv4", "unknownType", string(nsxType))
		return v1alpha1.IPAddressTypeIPv4
	}
}

// IntersectIPAddressTypes computes the intersection of multiple IP address types
// Returns the most restrictive common type, or error if no intersection
// Example:
// intersection of [IPv4IPv6, IPv6] should equal IPv6
// intersection of [IPv4IPv6, IPv4] should equal IPv4
func IntersectIPAddressTypes(types []v1alpha1.IPAddressType) (v1alpha1.IPAddressType, error) {
	if len(types) == 0 {
		return "", fmt.Errorf("no IP address types provided")
	}

	result := types[0]

	for _, t := range types[1:] {
		if result == t {
			continue
		}

		if result == v1alpha1.IPAddressTypeIPv4IPv6 {
			result = t // Dual-stack intersects to the more specific type
		} else if t == v1alpha1.IPAddressTypeIPv4IPv6 {
			// Dual-stack with single-stack: keep single-stack (more restrictive)
			continue
		} else {
			return "", fmt.Errorf("no intersection between IP address types %s and %s", result, t)
		}
	}

	return result, nil
}

// GetPrecreatedSubnetSetIPAddressType determines the expected IP address type of a pre-created SubnetSet.
func GetPrecreatedSubnetSetIPAddressType(ctx context.Context, c k8sclient.Client, ns string, subnetNames *[]string, ipAddressType v1alpha1.IPAddressType, supervisorIPFamily v1alpha1.IPAddressType) (v1alpha1.IPAddressType, error) {
	if ipAddressType != "" {
		return ipAddressType, nil
	}

	// If subnetNames is not set, default IP address type is IPv4
	if subnetNames == nil || len(*subnetNames) == 0 {
		return v1alpha1.IPAddressTypeIPv4, nil
	}

	var subnetIPTypes []v1alpha1.IPAddressType
	subnetIPTypes = append(subnetIPTypes, supervisorIPFamily)

	for _, subnetName := range *subnetNames {
		subnet := &v1alpha1.Subnet{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: subnetName}, subnet); err != nil {
			return "", err
		}
		// Subnet IPAddressType is default to IPv4, we can use the default value before it is explicitly set by k8s
		subnetIPType := subnet.Spec.IPAddressType
		if subnetIPType == "" {
			subnetIPType = v1alpha1.IPAddressTypeIPv4
		}
		subnetIPTypes = append(subnetIPTypes, subnetIPType)
	}

	intersectedType, err := IntersectIPAddressTypes(subnetIPTypes)
	if err != nil {
		return "", fmt.Errorf("IP address types of Subnets in SubnetSet do not have intersection: %v, ipTypes: %v", err, subnetIPTypes)
	}

	return intersectedType, nil
}

// IsSupersetIPAddressTypes checks if the base IPAddressType encompasses the target.
// IPv4IPv6 is a superset of IPv4, IPv6, and IPv4IPv6.
func IsSupersetIPAddressTypes(base, target v1alpha1.IPAddressType) bool {
	if base == target {
		return true
	}
	if base == v1alpha1.IPAddressTypeIPv4IPv6 && (target == v1alpha1.IPAddressTypeIPv4 || target == v1alpha1.IPAddressTypeIPv6) {
		return true
	}
	return false
}

// ValidateIPAddressTypeTransition validates if transitioning from oldType to newType is supported.
func ValidateIPAddressTypeTransition(oldType, newType v1alpha1.IPAddressType) error {
	// IPAddressType can be changed from empty to a default value;
	// or be converted from IPv4/IPv6 to IPv4IPv6.
	if oldType != newType {
		ipAddressTypeWiden := newType == v1alpha1.IPAddressTypeIPv4IPv6 && (oldType == v1alpha1.IPAddressTypeIPv4 || oldType == v1alpha1.IPAddressTypeIPv6)
		if oldType != "" && !ipAddressTypeWiden {
			return fmt.Errorf("IPAddressType converting from %s to %s is not supported", oldType, newType)
		}
	}
	return nil
}

// ValidateAccessModeTransition validates if transitioning access mode is allowed given IP address type changes.
func ValidateAccessModeTransition(oldAccessMode, newAccessMode v1alpha1.AccessMode, oldType, newType v1alpha1.IPAddressType) error {
	if oldAccessMode != newAccessMode {
		// AccessMode can only be changed when IPAddressType is converted from IPv6 to IPv4IPv6;
		// or set from empty to a default value
		if oldAccessMode != "" && (newType != v1alpha1.IPAddressTypeIPv4IPv6 || oldType != v1alpha1.IPAddressTypeIPv6) {
			return fmt.Errorf("accessMode is immutable")
		}
	}
	return nil
}

// ValidateIPAddressesTransition validates if transitioning IP addresses is allowed given IP address type changes.
func ValidateIPAddressesTransition(oldIPs, newIPs []string, oldType, newType v1alpha1.IPAddressType) error {
	oldSet := sets.New(oldIPs...)
	newSet := sets.New(newIPs...)
	if oldSet.Equal(newSet) {
		return nil
	}

	if (oldType != v1alpha1.IPAddressTypeIPv4 && oldType != v1alpha1.IPAddressTypeIPv6) || newType != v1alpha1.IPAddressTypeIPv4IPv6 {
		return fmt.Errorf("ipAddresses can only be updated when ipAddressType transitions from IPv4 or IPv6 to IPv4IPv6")
	}

	if !newSet.IsSuperset(oldSet) {
		return fmt.Errorf("existing ipAddresses cannot be removed or modified")
	}

	addedIPs := newSet.Difference(oldSet).UnsortedList()
	for _, ip := range addedIPs {
		isIPv6 := util.IsIPv6CIDR(ip)
		switch oldType {
		case v1alpha1.IPAddressTypeIPv4:
			if !isIPv6 {
				return fmt.Errorf("only IPv6 addresses can be added when transitioning from IPv4 to IPv4IPv6")
			}
		case v1alpha1.IPAddressTypeIPv6:
			if isIPv6 {
				return fmt.Errorf("only IPv4 addresses can be added when transitioning from IPv6 to IPv4IPv6")
			}
		}
	}
	return nil
}

// ValidateIPBlockNamesTransition validates if transitioning IP block names is allowed given IP address type changes.
func ValidateIPBlockNamesTransition(oldBlocks, newBlocks []string, oldType, newType v1alpha1.IPAddressType) error {
	oldSet := sets.New(oldBlocks...)
	newSet := sets.New(newBlocks...)
	if oldSet.Equal(newSet) {
		return nil
	}

	if (oldType != v1alpha1.IPAddressTypeIPv4 && oldType != v1alpha1.IPAddressTypeIPv6) || newType != v1alpha1.IPAddressTypeIPv4IPv6 {
		return fmt.Errorf("ipBlockNames can only be updated when ipAddressType transitions from IPv4 or IPv6 to IPv4IPv6")
	}

	if !newSet.IsSuperset(oldSet) {
		return fmt.Errorf("existing ipBlockNames cannot be removed or modified")
	}

	return nil
}

// IsConditionSemanticEqual checks if two conditions are semantically equal.
func IsConditionSemanticEqual(matchedCondition, newCondition *v1alpha1.Condition) bool {
	return matchedCondition != nil && matchedCondition.Status == newCondition.Status && matchedCondition.Reason == newCondition.Reason && matchedCondition.Message == newCondition.Message
}

// GetPodNameForSubnetPort returns the owner Pod's name for a SubnetPort, or empty if not owned by a Pod.
func GetPodNameForSubnetPort(subnetPort *v1alpha1.SubnetPort) string {
	if subnetPort == nil {
		return ""
	}
	for _, ref := range subnetPort.GetOwnerReferences() {
		if ref.Kind == "Pod" {
			return ref.Name
		}
	}
	return ""
}

// ErrPodOwnerChanged means a different Pod now occupies the owner's name.
var ErrPodOwnerChanged = errors.New("UID changed")

// GetPodForSubnetPort resolves the owner by UID as well as name. A replacement Pod
// with the same name must not inherit an orphaned SubnetPort's reconciliation.
func GetPodForSubnetPort(ctx context.Context, reader k8sclient.Reader, subnetPort *v1alpha1.SubnetPort) (*v1.Pod, error) {
	if subnetPort == nil {
		return nil, nil
	}
	for _, ref := range subnetPort.OwnerReferences {
		if ref.Kind != "Pod" {
			continue
		}
		pod := &v1.Pod{}
		if err := reader.Get(ctx, types.NamespacedName{Namespace: subnetPort.Namespace, Name: ref.Name}, pod); err != nil {
			return nil, err
		}
		if pod.UID != ref.UID {
			return nil, fmt.Errorf("SubnetPort %s/%s owner Pod %s %w from %s to %s", subnetPort.Namespace, subnetPort.Name, ref.Name, ErrPodOwnerChanged, ref.UID, pod.UID)
		}
		return pod, nil
	}
	return nil, nil
}

// GetSubnetPortForPod searches for the SubnetPort CR associated with the given Pod via ownerReferences.
func GetSubnetPortForPod(ctx context.Context, c k8sclient.Client, pod *v1.Pod) (*v1alpha1.SubnetPort, error) {
	if pod == nil {
		return nil, nil
	}
	subnetPortList := &v1alpha1.SubnetPortList{}
	spIndexValue := fmt.Sprintf("%s/%s", pod.Namespace, pod.Name)
	err := c.List(ctx, subnetPortList, k8sclient.MatchingFields{util.SubnetPortNamespacePodIndexKey: spIndexValue})
	if err != nil {
		return nil, err
	}
	for _, sp := range subnetPortList.Items {
		for _, ref := range sp.GetOwnerReferences() {
			if ref.Kind == "Pod" && ref.UID == pod.UID {
				return &sp, nil
			}
		}
	}
	return nil, nil
}

// GenerateSubnetPortName generates a SubnetPort name following the naming convention:
// Attempt 0: <pod_name>-<pod_uid[:5]>
// Attempt >= 1: <pod_name>-<random_5_chars>
// Keep the Pod name prefix within 57 characters, matching VirtualNetworkInterface.
func GenerateSubnetPortName(pod *v1.Pod, attempt int) string {
	const suffixLength = 5
	const maxPodNameLength = 57
	podNamePrefix := pod.Name
	if len(podNamePrefix) > maxPodNameLength {
		podNamePrefix = podNamePrefix[:maxPodNameLength]
	}
	// Truncation must not leave an invalid DNS label before the suffix.
	podNamePrefix = strings.TrimRight(podNamePrefix, "-.")

	if attempt == 0 {
		uidShort := string(pod.UID)
		if len(uidShort) > suffixLength {
			uidShort = uidShort[:suffixLength]
		}
		return fmt.Sprintf("%s-%s", podNamePrefix, uidShort)
	}
	return fmt.Sprintf("%s-%s", podNamePrefix, rand.String(suffixLength))
}

// NodeNotFoundError indicates that no transport node matches the node name.
type NodeNotFoundError struct {
	NodeName string
}

func (e *NodeNotFoundError) Error() string {
	return fmt.Sprintf("node %s not found", e.NodeName)
}

// GetNodeByName returns the HostTransportNode for a node name using the NodeServiceReader.
func GetNodeByName(nodeServiceReader servicecommon.NodeServiceReader, nodeName string) (*model.HostTransportNode, error) {
	if nodeServiceReader == nil {
		return nil, fmt.Errorf("nodeServiceReader is nil")
	}
	var nodes []*model.HostTransportNode
	if resolver, ok := nodeServiceReader.(servicecommon.NodeServiceResolver); ok {
		node, err := resolver.ResolveNodeByName(nodeName)
		if err != nil {
			return nil, err
		}
		if node != nil {
			nodes = []*model.HostTransportNode{node}
		}
	} else {
		nodes = nodeServiceReader.GetNodeByName(nodeName)
	}
	if len(nodes) == 0 {
		return nil, &NodeNotFoundError{NodeName: nodeName}
	}
	if len(nodes) > 1 {
		var nodeIDs []string
		for _, node := range nodes {
			if node == nil || node.UniqueId == nil {
				nodeIDs = append(nodeIDs, "<nil>")
				continue
			}
			nodeIDs = append(nodeIDs, *node.UniqueId)
		}
		return nil, fmt.Errorf("multiple node IDs found for node %s: %v", nodeName, nodeIDs)
	}
	if nodes[0] == nil || nodes[0].UniqueId == nil || strings.TrimSpace(*nodes[0].UniqueId) == "" {
		return nil, fmt.Errorf("transport node %s has no unique ID", nodeName)
	}
	return nodes[0], nil
}

// GetStsUID retrieves the StatefulSet UID tag from a VpcSubnetPort.
func GetStsUID(nsxSubnetPort *model.VpcSubnetPort) string {
	if nsxSubnetPort == nil {
		return ""
	}
	return nsxutil.FindTag(nsxSubnetPort.Tags, servicecommon.TagScopeStatefulSetUID)
}

// IsStatefulSetSubnetPort checks if a VpcSubnetPort has a StatefulSet UID tag.
func IsStatefulSetSubnetPort(nsxSubnetPort *model.VpcSubnetPort) bool {
	return GetStsUID(nsxSubnetPort) != ""
}
