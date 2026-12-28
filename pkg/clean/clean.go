/* Copyright © 2023 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package clean

import (
	"context"
	"errors"
	"time"

	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/inventory"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/ipaddressallocation"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/nsxserviceaccount"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/securitypolicy"
	sr "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/staticroute"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnet"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetbinding"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetipreservation"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/util/wait"
)

var Backoff = wait.Backoff{
	Steps:    12,
	Duration: 10 * time.Second,
	Factor:   2.0,
	Jitter:   0.1,
}

// Clean cleans up NSX resources,
// including security policy, static route, subnet, subnet port, subnet set, vpc, ip pool, nsx service account
// besides, it also cleans up DLB resources, which was previously implemented in nsx-ncp,
// it is usually used when nsx-operator is uninstalled and remove all the resources created by nsx-operator
// return error if any, return nil if no error
// the error type include followings:
// ValidationFailed 			indicate that the config is incorrect and failed to pass validation
// GetNSXClientFailed  			indicate that could not retrieve nsx client to perform cleanup operation
// InitCleanupServiceFailed 	indicate that error happened when trying to initialize cleanup service
// CleanupResourceFailed    	indicate that the cleanup operation failed at some services, the detailed will in the service logs
func Clean(ctx context.Context, cf *config.NSXOperatorConfig, log *logr.Logger, debug bool, logLevel int) error {
	// Clean needs to support many instances which each have its own logger
	if log == nil {
		logg := logger.ZapCustomLogger(debug, logLevel).Logger
		log = &logg
	}
	logger.InitLog(log)
	log.Info("Starting NSX cleanup")
	if err := cf.ValidateConfigFromCmd(); err != nil {
		return errors.Join(nsxutil.ValidationFailed, err)
	}
	if cf.CleanupStateFile != "" && (cf.CoeConfig == nil || cf.Cluster == "") {
		return errors.Join(nsxutil.ValidationFailed, errors.New("guest cleanup state requires the Supervisor cluster ID"))
	}
	cf.LibMode = true
	clientChan := make(chan *nsx.Client, 1)
	go func() {
		clientChan <- nsx.GetClient(cf)
	}()

	var nsxClient *nsx.Client
	select {
	case nsxClient = <-clientChan:
		if nsxClient == nil {
			return nsxutil.GetNSXClientFailed
		}
	case <-ctx.Done():
		return errors.Join(nsxutil.TimeoutFailed, ctx.Err())
	}
	// Guest inventory uses the CCP node ID. Finish this before the existing
	// pre-VPC cleaners can delete the CCP.
	if cf.CoeConfig != nil && cf.Cluster != "" {
		if err := cleanGuestRegistrations(ctx, common.Service{NSXClient: nsxClient, NSXConfig: cf}); err != nil {
			return err
		}
	}
	// add timeout for initialization
	errChan := make(chan error, 1)
	var cleanupService *CleanupService
	var err error
	go func() {
		cleanupService, err = InitializeCleanupService(cf, nsxClient, log)
		errChan <- err
	}()

	select {
	case err := <-errChan:
		if err != nil {
			return errors.Join(nsxutil.InitCleanupServiceFailed, err)
		}
	case <-ctx.Done():
		return errors.Join(nsxutil.TimeoutFailed, ctx.Err())
	}

	if cleanupService.svcErr != nil {
		return errors.Join(nsxutil.InitCleanupServiceFailed, cleanupService.svcErr)
	}

	cleanupService.log = log

	if cleanupService.vpcService != nil {
		if err := cleanupService.cleanupVPCResources(ctx); err != nil {
			return errors.Join(nsxutil.CleanupResourceFailed, err)
		}
	}

	if err := cleanupService.cleanupInfraResources(ctx); err != nil {
		return errors.Join(nsxutil.CleanupResourceFailed, err)
	}

	if err := cleanupService.cleanupHealthResources(ctx); err != nil {
		return errors.Join(nsxutil.CleanupResourceFailed, err)
	}

	log.Info("Cleanup NSX resources successfully")
	return nil
}

// InitializeCleanupService initializes all the CR services
func InitializeCleanupService(cf *config.NSXOperatorConfig, nsxClient *nsx.Client, log *logr.Logger) (*CleanupService, error) {
	cleanupService := NewCleanupService()

	commonService := common.Service{
		NSXClient: nsxClient,
		NSXConfig: cf,
	}
	vpcService, vpcErr := vpc.InitializeVPC(commonService)
	if nsxutil.HasAnyErrorCode(nsxutil.TransNSXApiError(vpcErr), nsxutil.InvalidLicenseErrorCode) {
		log.Info("Skipping VPC cleanup because the current NSX license does not support VPC discovery")
		return initializeNonVPCCleanup(commonService, log)
	}
	ipAddressAllocationService, err := ipaddressallocation.InitializeIPAddressAllocation(commonService, vpcService, true)
	if err != nil {
		return nil, err
	}
	dnsRecordService, err := dns.InitializeDNSRecordService(commonService, vpcService)
	if err != nil {
		return nil, err
	}
	subnetPortService, err := subnetport.InitializeSubnetPort(commonService, vpcService, ipAddressAllocationService)
	if err != nil {
		return nil, err
	}

	// initialize all the CR services
	// Use Fluent Interface to escape error check hell

	wrapInitializeSubnetService := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return subnet.InitializeSubnetService(service, subnetPortService)
		}
	}
	wrapInitializeT1SecurityPolicy := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			securityPolicyService, err := securitypolicy.InitializeSecurityPolicy(service, vpcService, false, false)
			if err != nil {
				return nil, err
			}
			// Wrap the T1 service as infra-only because SecurityPolicyService also
			// implements the VPC cleanup interfaces.
			return &t1SecurityPolicyCleaner{service: securityPolicyService}, nil
		}
	}
	wrapInitializeVPCSecurityPolicy := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return securitypolicy.InitializeSecurityPolicy(service, vpcService, true, true)
		}
	}
	wrapInitializeVPC := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return vpcService, vpcErr
		}
	}

	wrapInitializeStaticRoute := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return sr.InitializeStaticRoute(service, vpcService, nil)
		}
	}

	wrapInitializeSubnetPort := func(_ common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return subnetPortService, nil
		}
	}
	wrapInitializeIPAddressAllocation := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return ipAddressAllocationService, nil
		}
	}
	wrapInitializeDNSRecordService := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return dnsRecordService, nil
		}
	}
	wrapInitializeSubnetBinding := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return subnetbinding.InitializeService(service)
		}
	}
	wrapInitializeSubnetIPReservation := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return subnetipreservation.InitializeService(service, subnetPortService)
		}
	}

	wrapInitializeInventory := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return inventory.InitializeService(service, true)
		}
	}
	wrapInitializeLBInfraCleaner := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return &LBInfraCleaner{Service: service, log: log}, nil
		}
	}

	wrapInitializeHealthCleaner := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			clusterUUID := util.GetClusterUUID(cf.Cluster).String()
			return NewHealthCleaner(service, log, nsxClient, clusterUUID), nil
		}
	}
	wrapInitializeNSXServiceAccount := func(service common.Service) cleanupFunc {
		return func() (interface{}, error) {
			return nsxserviceaccount.InitializeNSXServiceAccount(service)
		}
	}

	cleanupService.vpcService = vpcService
	// TODO: initialize other CR services
	loggedAdd := func(name string, f cleanupFunc) {
		if cleanupService.svcErr != nil {
			log.Info("Skipping service initialization due to previous error", "service", name, "error", cleanupService.svcErr)
			return
		}
		log.Info("Initializing cleanup service", "service", name)
		cleanupService = cleanupService.AddCleanupService(f)
		if cleanupService.svcErr != nil {
			log.Error(cleanupService.svcErr, "Service initialization FAILED", "service", name)
		} else {
			log.Info("Service initialization succeeded", "service", name)
		}
	}

	loggedAdd("SubnetPort", wrapInitializeSubnetPort(commonService))
	loggedAdd("SubnetBinding", wrapInitializeSubnetBinding(commonService))
	loggedAdd("SubnetIPReservation", wrapInitializeSubnetIPReservation(commonService))
	loggedAdd("SubnetService", wrapInitializeSubnetService(commonService))
	loggedAdd("T1SecurityPolicy", wrapInitializeT1SecurityPolicy(commonService))
	loggedAdd("VPCSecurityPolicy", wrapInitializeVPCSecurityPolicy(commonService))
	loggedAdd("StaticRoute", wrapInitializeStaticRoute(commonService))
	loggedAdd("VPC", wrapInitializeVPC(commonService))
	loggedAdd("IPAddressAllocation", wrapInitializeIPAddressAllocation(commonService))
	loggedAdd("DNSRecord", wrapInitializeDNSRecordService(commonService))
	loggedAdd("Inventory", wrapInitializeInventory(commonService))
	loggedAdd("LBInfraCleaner", wrapInitializeLBInfraCleaner(commonService))
	loggedAdd("HealthCleaner", wrapInitializeHealthCleaner(commonService))
	loggedAdd("NSXServiceAccount", wrapInitializeNSXServiceAccount(commonService))

	log.Info("Cleanup service initialization summary",
		"vpcPreCleaners", len(cleanupService.vpcPreCleaners),
		"vpcChildrenCleaners", len(cleanupService.vpcChildrenCleaners),
		"infraCleaners", len(cleanupService.infraCleaners),
		"healthCleaners", len(cleanupService.healthCleaners))

	if cleanupService.svcErr != nil {
		log.Error(cleanupService.svcErr, "Service initialization error detected - some cleaners may not be registered")
	}

	return cleanupService, nil
}

// Register only infrastructure and health cleaners when VPC discovery is unlicensed.
func initializeNonVPCCleanup(service common.Service, log *logr.Logger) (*CleanupService, error) {
	ports, err := subnetport.InitializeSegmentPortCleanup(service)
	if err != nil {
		return nil, err
	}
	policies, err := securitypolicy.InitializeSecurityPolicy(service, nil, false, false)
	if err != nil {
		return nil, err
	}
	records, err := dns.InitializeDNSRecordService(service, nil)
	if err != nil {
		return nil, err
	}
	clusterID := util.GetClusterUUID(service.NSXConfig.Cluster).String()
	return &CleanupService{
		infraCleaners:  []infraCleaner{ports, &t1SecurityPolicyCleaner{service: policies}, records, &LBInfraCleaner{Service: service, log: log}},
		healthCleaners: []healthCleaner{NewHealthCleaner(service, log, service.NSXClient, clusterID)},
	}, nil
}

func cleanGuestRegistrations(ctx context.Context, service common.Service) error {
	accounts, err := nsxserviceaccount.InitializeNSXServiceAccountWithContext(ctx, service)
	if ctx.Err() != nil {
		return errors.Join(nsxutil.TimeoutFailed, ctx.Err())
	}
	if err != nil {
		return errors.Join(nsxutil.InitCleanupServiceFailed, err)
	}
	clusters := inventory.NewInventoryService(service)
	if err := accounts.CleanupGuestRegistrations(ctx, service.NSXConfig.CleanupStateFile, clusters.DeleteContainerCluster); err != nil {
		return errors.Join(nsxutil.CleanupResourceFailed, err)
	}
	return nil
}
