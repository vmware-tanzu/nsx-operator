/* Copyright © 2026 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package serviceendpoint

import (
	"errors"
	"fmt"
	"sync"

	stderrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/realizestate"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	log             = logger.Log
	String          = common.String
	MarkedForDelete = true
)

type ServiceEndpointService struct {
	common.Service
	ServiceEndpointStore *ServiceEndpointStore
	VPCService           common.VPCServiceProvider
}

// InitializeServiceEndpoint loads existing NSX state into the store.
func InitializeServiceEndpoint(service common.Service, vpcService common.VPCServiceProvider) (*ServiceEndpointService, error) {
	wg := sync.WaitGroup{}
	wgDone := make(chan bool)
	fatalErrors := make(chan error)

	serviceEndpointService := &ServiceEndpointService{Service: service, VPCService: vpcService}
	serviceEndpointService.ServiceEndpointStore = buildServiceEndpointStore()

	wg.Add(1)
	go serviceEndpointService.InitializeResourceStore(&wg, fatalErrors, common.ResourceTypeVpcServiceEndpoint,
		[]model.Tag{{Scope: String(common.TagScopeCluster), Tag: String(service.NSXClient.NsxConfig.Cluster)}},
		serviceEndpointService.ServiceEndpointStore)

	go func() {
		wg.Wait()
		close(wgDone)
	}()
	select {
	case <-wgDone:
		break
	case err := <-fatalErrors:
		return serviceEndpointService, err
	}
	return serviceEndpointService, nil
}

// CreateOrUpdateServiceEndpoint applies the CR to NSX. ServiceEndpoint spec
// fields are immutable, so once the NSX object exists there is nothing to update.
func (service *ServiceEndpointService) CreateOrUpdateServiceEndpoint(obj *v1alpha1.ServiceEndpoint) error {
	existingServiceEndpoint, err := service.indexedServiceEndpoint(obj.UID)
	if err != nil {
		log.Error(err, "Failed to get serviceendpoint", "UID", obj.UID)
		return err
	}
	if existingServiceEndpoint != nil {
		exists, err := service.existsInNSX(existingServiceEndpoint)
		if err != nil {
			return err
		}
		if exists {
			log.Info("ServiceEndpoint already exists, update is not supported, skip", "UID", obj.UID)
			return nil
		}
		log.Info("ServiceEndpoint is missing in NSX, recreating", "UID", obj.UID, "ID", existingServiceEndpoint.Id)
		stale := *existingServiceEndpoint
		stale.MarkedForDelete = &MarkedForDelete
		if err := service.ServiceEndpointStore.Apply(&stale); err != nil {
			return err
		}
	}

	nsxServiceEndpoint := service.BuildServiceEndpoint(obj)
	return service.Apply(obj.Namespace, nsxServiceEndpoint)
}

// existsInNSX reports whether the NSX object of a store entry still exists.
func (service *ServiceEndpointService) existsInNSX(sep *model.VpcServiceEndpoint) (bool, error) {
	if sep.Path == nil || sep.Id == nil {
		return false, fmt.Errorf("VpcServiceEndpoint in store has no path or id")
	}
	info, err := common.ParseVPCResourcePath(*sep.Path)
	if err != nil {
		return false, err
	}
	_, err = service.NSXClient.VpcServiceEndpointClient.Get(info.OrgID, info.ProjectID, info.VPCID, *sep.Id)
	err = nsxutil.TransNSXApiError(err)
	if err == nil {
		return true, nil
	}
	var nsxErr *nsxutil.NSXApiError
	var notFound stderrors.NotFound
	var notFoundPtr *stderrors.NotFound
	if errors.Is(err, nsxutil.HttpNotFoundError) ||
		(errors.As(err, &nsxErr) && nsxErr.Type() == stderrors.ErrorType_NOT_FOUND) ||
		errors.As(err, &notFound) || errors.As(err, &notFoundPtr) {
		return false, nil
	}
	return false, err
}

// Apply patches NSX and waits for realization.
func (service *ServiceEndpointService) Apply(namespace string, nsxServiceEndpoint *model.VpcServiceEndpoint) error {
	vpcInfo := service.VPCService.ListVPCInfo(namespace)
	if len(vpcInfo) == 0 {
		return fmt.Errorf("no VPC found for ServiceEndpoint in namespace %s", namespace)
	}
	orgID, projectID, vpcID := vpcInfo[0].OrgID, vpcInfo[0].ProjectID, vpcInfo[0].ID

	err := service.NSXClient.VpcServiceEndpointClient.Patch(orgID, projectID, vpcID, *nsxServiceEndpoint.Id, *nsxServiceEndpoint)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		return err
	}

	nsxServiceEndpointNew, err := service.NSXClient.VpcServiceEndpointClient.Get(orgID, projectID, vpcID, *nsxServiceEndpoint.Id)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		return err
	}

	realizeService := realizestate.InitializeRealizeState(service.Service)
	if err := realizeService.CheckRealizeState(util.NSXTRealizeRetry, *nsxServiceEndpointNew.Path, []string{}); err != nil {
		log.Error(err, "Failed to check ServiceEndpoint realization state", "ID", *nsxServiceEndpoint.Id)
		if deleteErr := service.DeleteServiceEndpointByNSXResource(&nsxServiceEndpointNew); deleteErr != nil {
			log.Error(deleteErr, "Failed to delete ServiceEndpoint after realization check failure", "ID", *nsxServiceEndpoint.Id)
			return fmt.Errorf("realization check failed: %v; deletion failed: %v", err, deleteErr)
		}
		return err
	}

	return service.ServiceEndpointStore.Apply(&nsxServiceEndpointNew)
}

func (service *ServiceEndpointService) DeleteServiceEndpointByNSXResource(nsxServiceEndpoint *model.VpcServiceEndpoint) error {
	if nsxServiceEndpoint.Path == nil {
		return fmt.Errorf("VpcServiceEndpoint %s has no path", *nsxServiceEndpoint.Id)
	}
	vpcResourceInfo, err := common.ParseVPCResourcePath(*nsxServiceEndpoint.Path)
	if err != nil {
		return err
	}
	err = service.NSXClient.VpcServiceEndpointClient.Delete(vpcResourceInfo.OrgID, vpcResourceInfo.ProjectID, vpcResourceInfo.VPCID, *nsxServiceEndpoint.Id)
	err = nsxutil.TransNSXApiError(err)
	if err != nil {
		return err
	}
	nsxServiceEndpoint.MarkedForDelete = &MarkedForDelete
	return service.ServiceEndpointStore.Apply(nsxServiceEndpoint)
}

// GetPath returns the NSX path of the ServiceEndpoint with the given CR UID, or "" if no NSX object exists.
func (service *ServiceEndpointService) GetPath(uid types.UID) (string, error) {
	nsxServiceEndpoint, err := service.indexedServiceEndpoint(uid)
	if err != nil || nsxServiceEndpoint == nil || nsxServiceEndpoint.Path == nil {
		return "", err
	}
	return *nsxServiceEndpoint.Path, nil
}

func (service *ServiceEndpointService) DeleteServiceEndpoint(obj interface{}) error {
	var err error
	var nsxServiceEndpoint *model.VpcServiceEndpoint
	switch o := obj.(type) {
	case *v1alpha1.ServiceEndpoint:
		nsxServiceEndpoint, err = service.indexedServiceEndpoint(o.UID)
	case types.UID:
		nsxServiceEndpoint, err = service.indexedServiceEndpoint(o)
	case *model.VpcServiceEndpoint:
		nsxServiceEndpoint = o
	}
	if err != nil {
		log.Error(err, "Failed to get serviceendpoint for deletion", "obj", obj)
		return err
	}
	if nsxServiceEndpoint == nil {
		log.Info("ServiceEndpoint not found in store, skip deletion", "obj", obj)
		return nil
	}
	return service.DeleteServiceEndpointByNSXResource(nsxServiceEndpoint)
}

func (service *ServiceEndpointService) DeleteServiceEndpointByNamespacedName(namespace, name string) error {
	key := types.NamespacedName{Namespace: namespace, Name: name}.String()
	objs := service.ServiceEndpointStore.GetByIndex(indexNamespacedName, key)
	for _, obj := range objs {
		serviceEndpoint, ok := obj.(*model.VpcServiceEndpoint)
		if !ok {
			continue
		}
		if err := service.DeleteServiceEndpoint(serviceEndpoint); err != nil {
			log.Error(err, "Failed to delete ServiceEndpoint", "Namespace", namespace, "Name", name)
			return err
		}
	}
	return nil
}

func (service *ServiceEndpointService) ListServiceEndpointID() sets.Set[string] {
	return service.ServiceEndpointStore.ListIndexFuncValues(common.TagScopeServiceEndpointCRUID)
}

func (service *ServiceEndpointService) serviceEndpointIdExists(id string) bool {
	return service.ServiceEndpointStore.GetByKey(id) != nil
}
