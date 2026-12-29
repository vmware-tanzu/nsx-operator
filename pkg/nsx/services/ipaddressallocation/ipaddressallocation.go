package ipaddressallocation

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	vapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

var (
	ErrRealizationPending           = errors.New("cidr not realized yet")
	log                             = logger.Log
	MarkedForDelete                 = true
	ResourceTypeIPAddressAllocation = common.ResourceTypeIPAddressAllocation
)

type IPAddressAllocationService struct {
	common.Service
	APIReader                client.Reader
	ipAddressAllocationStore *IPAddressAllocationStore
	VPCService               common.VPCServiceProvider
	builder                  *common.PolicyTreeBuilder[*model.VpcIpAddressAllocation]
	allocationLocks          [64]sync.RWMutex
}

func InitializeIPAddressAllocation(service common.Service, vpcService common.VPCServiceProvider, includeNCP bool) (*IPAddressAllocationService,
	error) {
	builder, _ := common.PolicyPathVpcIPAddressAllocation.NewPolicyTreeBuilder()

	numRoutines := 1
	if includeNCP {
		numRoutines = 2
	}
	wg := sync.WaitGroup{}
	fatalErrors := make(chan error, numRoutines)

	ipAddressAllocationService := &IPAddressAllocationService{Service: service, VPCService: vpcService, builder: builder}
	ipAddressAllocationService.ipAddressAllocationStore = buildIPAddressAllocationStore()

	wg.Add(numRoutines)
	if includeNCP {
		go ipAddressAllocationService.InitializeResourceStore(&wg, fatalErrors, ResourceTypeIPAddressAllocation,
			[]model.Tag{{Scope: String(common.TagScopeNCPCluster), Tag: String(service.NSXClient.NsxConfig.Cluster)}},
			ipAddressAllocationService.ipAddressAllocationStore)
	}
	go ipAddressAllocationService.InitializeResourceStore(&wg, fatalErrors, ResourceTypeIPAddressAllocation,
		[]model.Tag{{Scope: String(common.TagScopeCluster), Tag: String(service.NSXClient.NsxConfig.Cluster)}},
		ipAddressAllocationService.ipAddressAllocationStore)

	wg.Wait()
	close(fatalErrors)
	for err := range fatalErrors {
		return ipAddressAllocationService, err
	}
	return ipAddressAllocationService, nil
}

func getOwnerUID(alloc *model.VpcIpAddressAllocation) string {
	if alloc == nil {
		return ""
	}
	return nsxutil.FindTag(alloc.Tags, common.TagScopeIPAddressAllocationCRUID)
}

// storeHasOwner must be called while holding the expected owner's allocation lock.
func (service *IPAddressAllocationService) storeHasOwner(allocID string, expectedOwner string) bool {
	current := service.ipAddressAllocationStore.GetByKey(allocID)
	if current == nil {
		return false
	}
	return getOwnerUID(current.(*model.VpcIpAddressAllocation)) == expectedOwner
}

// validateNoConflictingAllocation prevents a queued source reconciliation from
// allocating another VIP after its original allocation has changed owners.
// The caller must hold the owner's allocation lock.
func (service *IPAddressAllocationService) validateNoConflictingAllocation(ip, vpcPath string, ownerUID types.UID) error {
	allocations, err := service.ipAddressAllocationStore.GetByVPCPath(vpcPath)
	if err != nil {
		return err
	}
	for _, allocation := range allocations {
		if allocation.AllocationIps != nil && *allocation.AllocationIps == ip && getOwnerUID(allocation) != string(ownerUID) {
			return fmt.Errorf("LB VIP %s is owned by another IPAddressAllocation; refusing to recreate source %s", ip, ownerUID)
		}
	}
	return nil
}

func (service *IPAddressAllocationService) CreateOrUpdateIPAddressAllocation(obj *v1alpha1.IPAddressAllocation, restoreMode bool) (bool, error) {
	unlock := service.lockAllocationUIDs(obj.UID)
	defer unlock()

	nsxIPAddressAllocation, vpcInfo, err := service.buildIPAddressAllocation(obj, nil, restoreMode)
	if err != nil {
		return false, err
	}
	dnsEnabled := nsx.DNSAutoRecordFeatureEnabled(service.NSXClient, service.NSXConfig)
	if !dnsEnabled {
		nsxIPAddressAllocation.DnsHostname = nil
	}
	existingIPAddressAllocation, err := service.indexedIPAddressAllocation(obj.UID)
	if err != nil {
		log.Error(err, "Failed to get ipaddressallocation", "UID", obj.UID)
		return false, err
	}
	log.Debug("Existing ipaddressallocation", "ipaddressallocation", existingIPAddressAllocation)
	if existingIPAddressAllocation == nil && service.isLBAllocation(obj) && obj.Status.AllocationIPs != "" && len(vpcInfo) > 0 {
		if err := service.validateNoConflictingAllocation(obj.Status.AllocationIPs, vpcInfo[0].GetVPCPath(), obj.UID); err != nil {
			return false, err
		}
	}

	if existingIPAddressAllocation != nil {
		// NSX fixes the allocation intent at creation, including an omitted intent.
		nsxIPAddressAllocation.UsedFor = existingIPAddressAllocation.UsedFor
		if !dnsEnabled {
			nsxIPAddressAllocation.DnsHostname = existingIPAddressAllocation.DnsHostname
		}
		if existingIPAddressAllocation.AllocationIps != nil && existingIPAddressAllocation.AllocationSize == nil {
			// For the restored NSX VPC IPAddressAllocation, its allocation_size is null.
			// After the restore, if the built variable nsxIPAddressAllocation still has the nonempty
			// allocation_size, we need to remove it from the parameters, otherwise the NSX operator
			// will keep reporting the following error and retrying:
			// "nsx error code: 612866, message: Properties IP block, allocation IPs, allocation IP, IP block visibility, allocation size and IPAddressType of existing Vpc IP address allocation: <VPC IP address allocation path> can not be modified."
			// For this kind of cases, we manually populate the allocation_size and allocation_ips before the comparison.
			nsxIPAddressAllocation.AllocationSize = nil
			nsxIPAddressAllocation.Ipv6AllocationPrefixLength = nil
			nsxIPAddressAllocation.AllocationIps = existingIPAddressAllocation.AllocationIps
		}
		// Use the existing NSX resource's id and display_name.
		nsxIPAddressAllocation.Id = String(*existingIPAddressAllocation.Id)
		nsxIPAddressAllocation.DisplayName = String(*existingIPAddressAllocation.DisplayName)
	} else {
		nsxIPAddressAllocation.UsedFor, err = service.vipIntent(obj)
		if err != nil {
			return false, err
		}
	}
	ipAddressAllocationUpdated := common.CompareResource(IpAddressAllocationToComparable(existingIPAddressAllocation),
		IpAddressAllocationToComparable(nsxIPAddressAllocation))

	if !ipAddressAllocationUpdated {
		log.Info("IPAddressAllocation is not changed", "UID", obj.UID)
		// Startup search can cache an allocation before NSX assigns its IP.
		// Poll the existing allocation without issuing another PATCH.
		if existingIPAddressAllocation.AllocationIps == nil || *existingIPAddressAllocation.AllocationIps == "" {
			vpc := vpcInfo[0]
			if existingIPAddressAllocation.Path != nil {
				vpc, err = common.ParseVPCResourcePath(*existingIPAddressAllocation.Path)
				if err != nil {
					return false, err
				}
			}
			current, err := service.NSXClient.IPAddressAllocationClient.Get(vpc.OrgID, vpc.ProjectID, vpc.VPCID, *existingIPAddressAllocation.Id)
			if err != nil {
				err = nsxutil.TransNSXApiError(err)
				if !isIPAddressAllocationNotFound(err) {
					return false, err
				}
				// The pending object disappeared from NSX. Evict it so the next
				// reconcile can run the normal creation and ownership checks.
				if err := service.ipAddressAllocationStore.Delete(existingIPAddressAllocation); err != nil {
					return false, err
				}
				return false, ErrRealizationPending
			}
			if getOwnerUID(&current) != string(obj.UID) || (current.MarkedForDelete != nil && *current.MarkedForDelete) {
				return false, fmt.Errorf("allocation %s is no longer active for IPAddressAllocation %s", *existingIPAddressAllocation.Id, obj.UID)
			}
			if current.AllocationIps == nil || *current.AllocationIps == "" {
				return false, ErrRealizationPending
			}
			if err := service.ipAddressAllocationStore.Apply(&current); err != nil {
				return false, err
			}
			existingIPAddressAllocation = &current
		}
		// If nsx operator is stopped between IPAddressAllocation creation and CR status update,
		// we need to trigger the status update when IPAddressAllocation matching the spec exists.
		if obj.Status.AllocationIPs != *existingIPAddressAllocation.AllocationIps {
			obj.Status.AllocationIPs = *existingIPAddressAllocation.AllocationIps
			return true, nil
		}
		return false, nil
	}

	if existingIPAddressAllocation != nil {
		prepareExistingAllocationUpdate(nsxIPAddressAllocation, existingIPAddressAllocation, dnsEnabled)
	}

	if err := service.Apply(nsxIPAddressAllocation, vpcInfo); err != nil {
		return false, err
	}

	createdIPAddressAllocation, err := service.indexedIPAddressAllocation(obj.UID)
	if err != nil {
		log.Error(err, "Failed to get created ipaddressallocation", "UID", obj.UID)
		return false, err
	}
	if createdIPAddressAllocation == nil {
		return false, fmt.Errorf("created ipaddressallocation not found in cache for %s", obj.UID)
	}
	allocation_ips := createdIPAddressAllocation.AllocationIps
	if allocation_ips == nil {
		return false, fmt.Errorf("ipaddressallocation %s didn't realize available allocation_ips", obj.UID)
	}
	if restoreMode {
		if obj.Status.AllocationIPs == *allocation_ips {
			log.Info("Successfully restored IPAddressAllocation CR", "Name", obj.Name, "Namespace", obj.Namespace)
			return false, nil
		} else {
			err = fmt.Errorf("IP mismatches for the restored IPAddressAllocation CR %s: got %s, expecting %s", obj.GetUID(), *allocation_ips, obj.Status.AllocationIPs)
			return false, err
		}
	}
	if obj.Status.AllocationIPs != *allocation_ips {
		log.Info("IPAddressAllocation IPs updated", "IPAddressAllocation", obj.UID, "OldIPs", obj.Status.AllocationIPs, "NewIPs", *allocation_ips)
		obj.Status.AllocationIPs = *allocation_ips
		return true, nil
	}
	return false, nil
}

func isIPAddressAllocationNotFound(err error) bool {
	var nsxErr *nsxutil.NSXApiError
	var sdkNotFound vapierrors.NotFound
	var sdkNotFoundPtr *vapierrors.NotFound
	return errors.Is(err, nsxutil.HttpNotFoundError) ||
		(errors.As(err, &nsxErr) && nsxErr.Type() == vapierrors.ErrorType_NOT_FOUND) ||
		errors.As(err, &sdkNotFound) || errors.As(err, &sdkNotFoundPtr)
}

func prepareExistingAllocationUpdate(desired, existing *model.VpcIpAddressAllocation, dnsEnabled bool) {
	// NSX rejects updates that omit an already allocated IP address.
	desired.AllocationIps = existing.AllocationIps
	desired.AllocationIp = existing.AllocationIp
	// An explicit empty hostname clears the field in NSX; nil may be omitted.
	if dnsEnabled && desired.DnsHostname == nil && existing.DnsHostname != nil && *existing.DnsHostname != "" {
		desired.DnsHostname = String("")
	}
}

// CreateIPAddressAllocationForAddressBinding is only for the restore of external address binding.
func (service *IPAddressAllocationService) CreateIPAddressAllocationForAddressBinding(addressBinding *v1alpha1.AddressBinding, subnetPort *v1alpha1.SubnetPort, restoreMode bool) error {
	if !restoreMode {
		// Only create the NSX IPAddressAllocation in restore stage
		return nil
	}
	if addressBinding == nil || len(addressBinding.Status.IPAddress) == 0 {
		return nil
	}
	existingIPAddressAllocation, err := service.GetIPAddressAllocationByOwner(addressBinding)
	if err != nil {
		log.Error(err, "Failed to get IPAddressAllocation for AddressBinding", "AddressBinding", addressBinding)
		return err
	}
	if existingIPAddressAllocation != nil {
		log.Debug("The IPAddressAllocation has been created, skipping", "AddressBinding", addressBinding)
		return nil
	}
	nsxIPAddressAllocation, vpcInfo, err := service.BuildIPAddressAllocation(addressBinding, subnetPort, restoreMode)
	if err != nil {
		return err
	}
	// nsxIPAddressAllocation is nil if the AddressBinding is created with IPAddressAllocationName
	if nsxIPAddressAllocation == nil {
		return nil
	}
	err = service.Apply(nsxIPAddressAllocation, vpcInfo)
	if err != nil {
		log.Error(err, "Failed to create NSX IPAddressAllocation for AddressBinding", "AddressBinding", addressBinding)
		return err
	}
	log.Info("Successfully created NSX IPAddressAllocation", "nsxIPAddressAllocation", nsxIPAddressAllocation)
	return nil
}

// DeleteIPAddressAllocationForAddressBinding is to delete the NSX IPAddressAllocation for the AddressBinding generated during restore mode.
// It's only invoked when the AddressBinding CR or SubnetPort CR is deleted.
func (service *IPAddressAllocationService) DeleteIPAddressAllocationForAddressBinding(owner metav1.Object) error {
	nsxIPAddressAllocation, err := service.GetIPAddressAllocationByOwner(owner)
	if err != nil {
		log.Error(err, "Failed to delete possible NSX IPAddressAllocation", "owner", owner)
		return err
	}
	if nsxIPAddressAllocation == nil {
		log.Debug("NSX IPAddressAllocation for AddressBinding not found", "owner", owner)
		return nil
	}
	err = service.DeleteIPAddressAllocationByNSXResource(nsxIPAddressAllocation)
	if err == nil {
		log.Info("Successfully deleted NSX IPAddressAllocation", "nsxIPAddressAllocation", nsxIPAddressAllocation)
	}
	return err
}

func (service *IPAddressAllocationService) DeleteIPAddressAllocationByNSXResource(nsxIPAddressAllocation *model.VpcIpAddressAllocation) error {
	owner := getOwnerUID(nsxIPAddressAllocation)
	unlock := service.lockAllocationUIDs(types.UID(owner))
	defer unlock()
	if owner != "" && !service.storeHasOwner(*nsxIPAddressAllocation.Id, owner) {
		// A deletion queued before handoff must not release the new owner's VIP.
		return nil
	}
	vpcResourceInfo, err := common.ParseVPCResourcePath(*nsxIPAddressAllocation.Path)
	if err != nil {
		return err
	}
	err = service.NSXClient.IPAddressAllocationClient.Delete(vpcResourceInfo.OrgID, vpcResourceInfo.ProjectID, vpcResourceInfo.VPCID, *nsxIPAddressAllocation.Id)
	if err != nil && !isIPAddressAllocationNotFound(nsxutil.TransNSXApiError(err)) {
		return err
	}
	nsxIPAddressAllocation.MarkedForDelete = &MarkedForDelete
	err = service.ipAddressAllocationStore.Apply(nsxIPAddressAllocation)
	return err
}

func (service *IPAddressAllocationService) Apply(nsxIPAddressAllocation *model.VpcIpAddressAllocation, VPCInfo []common.VPCResourceInfo) error {
	if len(VPCInfo) == 0 {
		err := nsxutil.NoEffectiveOption{Desc: "no valid org and project for ipaddressallocation"}
		log.Error(err, "Failed to list VPCInfo for IPAddressAllocation")
		return err
	}
	errPatch := service.NSXClient.IPAddressAllocationClient.Patch(VPCInfo[0].OrgID, VPCInfo[0].ProjectID, VPCInfo[0].VPCID, *nsxIPAddressAllocation.Id, *nsxIPAddressAllocation)
	errPatch = nsxutil.TransNSXApiError(errPatch)
	if errPatch != nil {
		// not return err, try to get it from nsx, in case if cidr not realized at the first time
		// so it can be patched in the next time and reacquire cidr
		log.Error(errPatch, "Patch failed, try to get it from nsx", "nsxIPAddressAllocation", nsxIPAddressAllocation)
	}
	// get back from nsx, it contains path which is used to parse vpc info when deleting
	nsxIPAddressAllocationNew, errGet := service.NSXClient.IPAddressAllocationClient.Get(VPCInfo[0].OrgID, VPCInfo[0].ProjectID, VPCInfo[0].VPCID, *nsxIPAddressAllocation.Id)
	errGet = nsxutil.TransNSXApiError(errGet)
	if errGet != nil {
		if errPatch != nil {
			return fmt.Errorf("error get %s, error patch %s", errGet.Error(), errPatch.Error())
		}
		return errGet
	}
	if nsxIPAddressAllocationNew.AllocationIps == nil || *nsxIPAddressAllocationNew.AllocationIps == "" {
		if errPatch != nil {
			return errPatch
		}
		owner := getOwnerUID(nsxIPAddressAllocation)
		// AddressBinding restoration has its own retry path.
		if owner == "" {
			return ErrRealizationPending
		}
		if getOwnerUID(&nsxIPAddressAllocationNew) != owner ||
			(nsxIPAddressAllocationNew.MarkedForDelete != nil && *nsxIPAddressAllocationNew.MarkedForDelete) {
			return fmt.Errorf("pending allocation %s is no longer active for owner %s", *nsxIPAddressAllocation.Id, owner)
		}
		if nsxIPAddressAllocationNew.Path == nil || *nsxIPAddressAllocationNew.Path == "" {
			return fmt.Errorf("pending allocation %s has no NSX path", *nsxIPAddressAllocation.Id)
		}
		if err := service.ipAddressAllocationStore.Apply(&nsxIPAddressAllocationNew); err != nil {
			return err
		}
		return ErrRealizationPending
	}
	// A cached allocation must not hide a failed VIP allocation update.
	if errPatch != nil && len(nsxIPAddressAllocation.UsedFor) > 0 {
		return errPatch
	}
	err := service.ipAddressAllocationStore.Apply(&nsxIPAddressAllocationNew)
	if err != nil {
		return err
	}
	if nsxIPAddressAllocation.DnsHostname != nil {
		actual := ""
		if nsxIPAddressAllocationNew.DnsHostname != nil {
			actual = *nsxIPAddressAllocationNew.DnsHostname
		}
		if !strings.EqualFold(strings.TrimSpace(actual), strings.TrimSpace(*nsxIPAddressAllocation.DnsHostname)) {
			return fmt.Errorf("NSX IPAddressAllocation %s DNS hostname does not match the requested value", *nsxIPAddressAllocation.Id)
		}
	}
	log.Debug("Successfully created or updated ipaddressallocation", "nsxIPAddressAllocation", nsxIPAddressAllocation)
	return nil
}

func (service *IPAddressAllocationService) DeleteIPAddressAllocation(obj interface{}) error {
	var err error
	var nsxIPAddressAllocation *model.VpcIpAddressAllocation
	switch o := obj.(type) {
	case *v1alpha1.IPAddressAllocation:
		nsxIPAddressAllocation, err = service.indexedIPAddressAllocation(o.UID)
		if err != nil {
			log.Error(err, "Failed to get ipaddressallocation", "IPAddressAllocation", o)
		}
	case types.UID:
		nsxIPAddressAllocation, err = service.indexedIPAddressAllocation(o)
		if err != nil {
			log.Error(err, "Failed to get ipaddressallocation by UID", "UID", o)
		}
	case string:
		ok := false
		obj = service.ipAddressAllocationStore.GetByKey(o)
		nsxIPAddressAllocation, ok = obj.(*model.VpcIpAddressAllocation)
		if !ok {
			log.Error(err, "Failed to get ipaddressallocation by key", "key", o)
		}
	case model.VpcIpAddressAllocation:
		nsxIPAddressAllocation = &o
	}
	if nsxIPAddressAllocation == nil {
		log.Error(nil, "Failed to get ipaddressallocation from store, skip")
		return nil
	}
	err = service.DeleteIPAddressAllocationByNSXResource(nsxIPAddressAllocation)
	if err == nil {
		log.Info("Successfully deleted nsxIPAddressAllocation", "nsxIPAddressAllocation", nsxIPAddressAllocation)
	}
	return err
}

func (service *IPAddressAllocationService) DeleteIPAddressAllocationByNamespacedName(namespace, name string) error {
	// NamespacedName is a unique identity in store as only one worker can deal with the NamespacedName at a time
	allIPAddressAllocations := service.ipAddressAllocationStore.List()
	var targetIPAddressAllocation *model.VpcIpAddressAllocation

	for _, obj := range allIPAddressAllocations {
		ipAddressAllocation, ok := obj.(*model.VpcIpAddressAllocation)
		if !ok {
			continue
		}

		namespaceMatch, nameMatch := false, false
		for _, tag := range ipAddressAllocation.Tags {
			if *tag.Scope == common.TagScopeNamespace && *tag.Tag == namespace {
				namespaceMatch = true
			}
			if *tag.Scope == common.TagScopeIPAddressAllocationCRName && *tag.Tag == name {
				nameMatch = true
			}
		}

		if namespaceMatch && nameMatch {
			targetIPAddressAllocation = ipAddressAllocation
			err := service.DeleteIPAddressAllocation(*targetIPAddressAllocation)
			if err != nil {
				log.Error(err, "Failed to delete IPAddressAllocation", "Namespace", namespace, "Name", name)
				return err
			}
		}
	}
	return nil
}

func (service *IPAddressAllocationService) ListIPAddressAllocationID() sets.Set[string] {
	ipAddressAllocationSet := service.ipAddressAllocationStore.ListIndexFuncValues(common.TagScopeIPAddressAllocationCRUID)
	return ipAddressAllocationSet
}

func (service *IPAddressAllocationService) ListIPAddressAllocationWithAddressBinding() []*model.VpcIpAddressAllocation {
	var ipAddressAllocationList []*model.VpcIpAddressAllocation
	items := service.ipAddressAllocationStore.List()
	for _, item := range items {
		alloc := item.(*model.VpcIpAddressAllocation)
		if nsxutil.FindTag(alloc.Tags, common.TagScopeIPAddressAllocationCRUID) == "" && nsxutil.FindTag(alloc.Tags, common.TagScopeAddressBindingCRUID) != "" {
			ipAddressAllocationList = append(ipAddressAllocationList, alloc)
		}
	}
	return ipAddressAllocationList
}

func (service *IPAddressAllocationService) ListSubnetPortCRUIDFromNSXIPAddressAllocation() sets.Set[string] {
	return service.ipAddressAllocationStore.ListIndexFuncValues(common.TagScopeSubnetPortCRUID)
}

func (service *IPAddressAllocationService) ListIPAddressAllocationKeys() []string {
	ipAddressAllocationKeys := service.ipAddressAllocationStore.ListKeys()
	return ipAddressAllocationKeys
}

func (service *IPAddressAllocationService) GetIPAddressAllocationNamespace(nsxIPAddressAllocation *model.VpcIpAddressAllocation) string {
	for _, tag := range nsxIPAddressAllocation.Tags {
		if *tag.Scope == common.TagScopeNamespace {
			return *tag.Tag
		}
	}
	return ""
}

func (service *IPAddressAllocationService) GetIPAddressAllocationUID(nsxIPAddressAllocation *model.VpcIpAddressAllocation) string {
	for _, tag := range nsxIPAddressAllocation.Tags {
		if *tag.Scope == common.TagScopeIPAddressAllocationCRUID {
			return *tag.Tag
		}
	}
	return ""
}

// GetIPAddressAllocationByOwner gets the NSX IPAddressAllocation via SubnetPort UID or external AddrssBinding UID
func (service *IPAddressAllocationService) GetIPAddressAllocationByOwner(owner metav1.Object) (*model.VpcIpAddressAllocation, error) {
	unlock := service.readAllocationUID(owner.GetUID())
	defer unlock()
	existingIPAddressAllocation, err := service.indexedIPAddressAllocation(owner.GetUID())
	return existingIPAddressAllocation, err
}

func (service *IPAddressAllocationService) allocationIdExists(id string) bool {
	allocation := service.ipAddressAllocationStore.GetByKey(id)
	return allocation != nil
}
