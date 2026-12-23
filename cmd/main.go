/* Copyright © 2021 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"time"

	vmv1alpha1 "github.com/vmware-tanzu/vm-operator/api/v1alpha1"
	_ "go.uber.org/automaxprocs"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/legacy/v1alpha1"
	migrationv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	crdv1alpha1 "github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	dnsrecordcontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/dnsrecord"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/gateway"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/inventory"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/ipaddressallocation"
	namespacecontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/namespace"
	networkinfocontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/networkinfo"
	networkpolicycontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/networkpolicy"
	networkresourcetransitioncontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/networkresourcetransition"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/node"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/pod"
	securitypolicycontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/securitypolicy"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/service"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/serviceendpoint"
	statefulsetcontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/statefulset"
	staticroutecontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/staticroute"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/subnet"
	subnetbindingcontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/subnetbinding"
	subnetipreservationcontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/subnetipreservation"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/subnetport"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/subnetset"
	"github.com/vmware-tanzu/nsx-operator/pkg/controllers/vpcendpoint"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/health"
	inventoryservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/inventory"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/ipblocksinfo"
	nodeservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/node"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/staticroute"
	subnetservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnet"
	subnetbindingservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetbinding"
	subnetipreservationservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetipreservation"
	subnetportservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"

	nsxserviceaccountcontroller "github.com/vmware-tanzu/nsx-operator/pkg/controllers/nsxserviceaccount"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/metrics"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
	ipaddressallocationservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/ipaddressallocation"
	serviceendpointservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/serviceendpoint"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
	vpcendpointservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpcendpoint"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	pkgutil "github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	scheme               = runtime.NewScheme()
	log                  logger.CustomLogger
	cf                   *config.NSXOperatorConfig
	nsxOperatorNamespace = "default"
	nsxOperatorPodName   = "default"
	roleKey              = "nsx-operator-role"
	roleMaster           = "master"
	roleStandby          = "standby"
	restoreMode          = false
)

func init() {
	var err error
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(crdv1alpha1.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))
	utilruntime.Must(vmv1alpha1.AddToScheme(scheme))
	utilruntime.Must(migrationv1alpha1.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))
	config.AddFlags()

	cf, err = config.NewNSXOperatorConfigFromFile()
	if err != nil {
		os.Exit(1)
	}

	log = logger.ZapCustomLogger(cf.DefaultConfig.Debug, config.LogLevel)
	logger.Log = log
	// Set the controller-runtime logger to prevent the warning about log.SetLogger(...) never being called
	logf.SetLogger(log.Logger)

	if os.Getenv("NSX_OPERATOR_NAMESPACE") != "" {
		nsxOperatorNamespace = os.Getenv("NSX_OPERATOR_NAMESPACE")
	}
	if os.Getenv("NSX_OPERATOR_NAME") != "" {
		nsxOperatorPodName = os.Getenv("NSX_OPERATOR_NAME")
	}

	if cf.HAEnabled() {
		log.Info("HA mode enabled")
	} else {
		log.Info("HA mode disabled")
	}

	if metrics.AreMetricsExposed(cf) {
		metrics.InitializePrometheusMetrics()
	}
}

func startServiceController(mgr manager.Manager, nsxClient *nsx.Client) {
	// Generate webhook certificates and start refreshing webhook certificates periodically
	if config.HasVPCNamespaces() {
		if err := pkgutil.GenerateWebhookCerts(); err != nil {
			log.Error(err, "Failed to generate webhook certificates")
			os.Exit(1)
		}
		log.Info("Successfully generated webhook certificates")
		go refreshCertPeriodically()
	}

	// Initialize and start the system health reporter
	if config.HasVPCNamespaces() && cf.EnableInventory && cf.CoeConfig.EnableSha {
		health.Start(nsxClient, cf, mgr.GetClient())
	}

	checkLicense(nsxClient, cf.LicenseValidationInterval)

	if cf.K8sConfig.EnableRestore && (config.HasVPCNamespaces() || cf.IsAntreaNSXOnly()) {
		var err error
		restoreMode, err = pkgutil.CompareNSXRestore(mgr.GetClient(), nsxClient)
		if err != nil {
			log.Error(err, "NSX restore check failed")
			os.Exit(1)
		}
	} else {
		restoreMode = false
	}

	reconcilerMgr := mgr
	if restoreMode {
		reconcilerMgr = pkgutil.NewRestoreManager(mgr)
	}

	//  Embed the common commonService to sub-services.
	commonService := common.Service{
		Client:    reconcilerMgr.GetClient(),
		NSXClient: nsxClient,
		NSXConfig: cf,
	}

	var reconcilerList []pkgutil.ReconcilerProvider

	var vpcService *vpc.VPCService
	var hookServer webhook.Server
	var subnetSetReconcile *subnetset.SubnetSetReconciler

	if config.HasVPCNamespaces() {
		// Check NSX version for VPC networking mode
		if !commonService.NSXClient.NSXCheckVersion(nsx.VPC) {
			log.Error(nil, "VPC mode cannot be enabled if NSX version is lower than 4.1.1")
			os.Exit(1)
		}
		log.Info("VPC mode is enabled")

		var err error
		vpcService, err = vpc.InitializeVPC(commonService)
		if err != nil {
			log.Error(err, "Failed to initialize vpc commonService", "controller", "VPC")
			os.Exit(1)
		}
		ipAddressAllocationService, err := ipaddressallocationservice.InitializeIPAddressAllocation(commonService, vpcService, false)
		if err != nil {
			log.Error(err, "Failed to initialize ipaddressallocation commonService", "controller", "IPAddressAllocation")
		}
		subnetPortService, err := subnetportservice.InitializeSubnetPort(commonService, vpcService, ipAddressAllocationService)
		if err != nil {
			log.Error(err, "Failed to initialize subnetport commonService", "controller", "SubnetPort")
			os.Exit(1)
		}
		subnetService, err := subnetservice.InitializeSubnetService(commonService, subnetPortService)
		if err != nil {
			log.Error(err, "Failed to initialize subnet commonService")
			os.Exit(1)
		}
		nodeService, err := nodeservice.InitializeNode(commonService)
		if err != nil {
			log.Error(err, "Failed to initialize node commonService", "controller", "Node")
			os.Exit(1)
		}
		staticRouteService, err := staticroute.InitializeStaticRoute(commonService, vpcService, ipAddressAllocationService)
		if err != nil {
			log.Error(err, "Failed to initialize staticroute commonService", "controller", "StaticRoute")
			os.Exit(1)
		}
		serviceEndpointService, err := serviceendpointservice.InitializeServiceEndpoint(commonService, vpcService)
		if err != nil {
			log.Error(err, "Failed to initialize serviceendpoint commonService", "controller", "ServiceEndpoint")
			os.Exit(1)
		}
		vpcEndpointService, err := vpcendpointservice.InitializeVPCEndpoint(commonService, vpcService, ipAddressAllocationService)
		if err != nil {
			log.Error(err, "Failed to initialize vpcendpoint commonService", "controller", "VPCEndpoint")
			os.Exit(1)
		}
		dnsRecordService, err := dns.InitializeDNSRecordService(commonService, vpcService)
		if err != nil {
			log.Error(err, "Failed to initialize DNS record service", "controller", "DNS")
			os.Exit(1)
		}
		ipblocksInfoService := ipblocksinfo.InitializeIPBlocksInfoService(commonService, subnetService)

		subnetBindingService, err := subnetbindingservice.InitializeService(commonService)
		if err != nil {
			log.Error(err, "Failed to initialize SubnetConnectionBindingMap commonService")
			os.Exit(1)
		}
		if err := subnetBindingService.RestoreBindingMapAssociations(context.Background(), mgr.GetAPIReader()); err != nil {
			log.Error(err, "Failed to restore SubnetConnectionBindingMap associations")
			os.Exit(1)
		}
		var inventoryService *inventoryservice.InventoryService
		if cf.EnableInventory {
			inventoryService, err = inventoryservice.InitializeService(commonService, false)
			if err != nil {
				log.Error(err, "Failed to initialize inventory commonService", "controller", "Inventory")
				os.Exit(1)
			}
		}
		subnetIPReservationService, err := subnetipreservationservice.InitializeService(commonService, subnetPortService)
		if err != nil {
			log.Error(err, "Failed to initialize SubnetIPReservation commonService", "controller", "SubnetIPReservation")
			os.Exit(1)
		}

		if _, err := os.Stat(config.WebhookCertDir); errors.Is(err, os.ErrNotExist) {
			log.Error(err, "Server cert not found, disabling webhook server", "cert", config.WebhookCertDir)
		} else {
			hookServer = webhook.NewServer(webhook.Options{
				Port:    config.WebhookServerPort,
				CertDir: config.WebhookCertDir,
				TLSOpts: []func(*tls.Config){
					func(cfg *tls.Config) {
						cfg.MinVersion = tls.VersionTLS13
					},
				},
			})
			if err := mgr.Add(hookServer); err != nil {
				log.Error(err, "Failed to add hook server")
				os.Exit(1)
			}
		}

		// Create controllers which only supports VPC
		subnetSetReconcile = subnetset.NewSubnetSetReconciler(reconcilerMgr, subnetService, subnetPortService, vpcService, subnetBindingService)
		subnetPortReconcile := subnetport.NewSubnetPortReconciler(reconcilerMgr, subnetPortService, subnetService, vpcService, ipAddressAllocationService, nodeService)
		if restoreMode {
			subnetPortReconcile.EnableRestoreMode()
		}
		reconcilerList = append(
			reconcilerList,
			networkinfocontroller.NewNetworkInfoReconciler(reconcilerMgr, vpcService, ipblocksInfoService, dnsRecordService),
			namespacecontroller.NewNamespaceReconciler(reconcilerMgr, cf, vpcService, subnetService, subnetPortService),
			subnet.NewSubnetReconciler(reconcilerMgr, subnetService, subnetPortService, vpcService, subnetBindingService),
			subnetSetReconcile,
			node.NewNodeReconciler(reconcilerMgr, nodeService),
			staticroutecontroller.NewStaticRouteReconciler(reconcilerMgr, staticRouteService),
			// SubnetPort may use IPAddressAllocation for AddressBinding, reconcile IPAddressAllocation first
			ipaddressallocation.NewIPAddressAllocationReconciler(reconcilerMgr, ipAddressAllocationService, vpcService),
			// Pod V2 restore creates missing SubnetPort CRs before their NSX ports are restored.
			pod.NewPodReconciler(reconcilerMgr, subnetPortService, subnetService, vpcService, nodeService),
			subnetPortReconcile,
			// Reconcile ServiceEndpoint before VPCEndpoint, which depends on it.
			serviceendpoint.NewServiceEndpointReconciler(reconcilerMgr, serviceEndpointService, vpcEndpointService),
			vpcendpoint.NewVPCEndpointReconciler(reconcilerMgr, vpcEndpointService),
			networkpolicycontroller.NewNetworkPolicyReconciler(reconcilerMgr, commonService, vpcService),
			gateway.NewGatewayReconciler(reconcilerMgr, dnsRecordService),
			subnetbindingcontroller.NewReconciler(reconcilerMgr, subnetService, subnetBindingService),
			subnetipreservationcontroller.NewReconciler(reconcilerMgr, subnetIPReservationService, subnetService),
			networkresourcetransitioncontroller.NewNetworkResourceTransitionReconciler(reconcilerMgr, ipAddressAllocationService, vpcService),
		)
		if dnsRecordReconciler := dnsrecordcontroller.NewDNSRecordReconciler(reconcilerMgr, dnsRecordService); dnsRecordReconciler != nil {
			reconcilerList = append(reconcilerList, dnsRecordReconciler)
		}
		if lbReconciler := service.NewServiceLbReconciler(reconcilerMgr, commonService, dnsRecordService); lbReconciler != nil {
			reconcilerList = append(reconcilerList, lbReconciler)
		}
		// StatefulSet controller is always registered so that after NSX upgrades
		// replica/GC logic can run without restarting the operator. Reconcile and CollectGarbage
		// no-op until NSX version supports STS pods and vpc_wcp_enhance=true in config.
		reconcilerList = append(reconcilerList, statefulsetcontroller.NewStatefulSetReconciler(reconcilerMgr, subnetPortService))
		if nsx.StatefulSetPodSubnetPortFeatureEnabled(commonService.NSXClient, commonService.NSXConfig) {
			log.Info("NSX version and config allow StatefulSet Pod feature; StatefulSet controller will run replica/GC work")
		} else {
			log.Info("StatefulSet Pod feature gated (NSX version and/or vpc_wcp_enhance!=true); StatefulSet controller registered but replica/GC no-op until enabled")
		}
		if cf.EnableInventory {
			reconcilerList = append(reconcilerList, inventory.NewInventoryController(reconcilerMgr.GetClient(), inventoryService, cf))
		}
	}

	// Add controllers which can run in non-VPC mode
	if config.HasT1Namespaces() {
		reconcilerList = append(reconcilerList, securitypolicycontroller.NewSecurityPolicyReconciler(reconcilerMgr, commonService, vpcService, false))
	}
	if config.HasVPCNamespaces() {
		reconcilerList = append(reconcilerList, securitypolicycontroller.NewSecurityPolicyReconciler(reconcilerMgr, commonService, vpcService, true))
	}

	// Add the NSXServiceAccount controller.
	if cf.EnableAntreaNSXInterworking {
		reconcilerList = append(reconcilerList, nsxserviceaccountcontroller.NewNSXServiceAccountReconciler(reconcilerMgr, commonService))
	}

	if restoreMode {
		if subnetSetReconcile != nil {
			subnetSetReconcile.EnableRestoreMode()
		}
		err := pkgutil.ProcessRestore(reconcilerList, mgr.GetClient())
		if err != nil {
			log.Error(err, "Failed to process restore")
			os.Exit(1)
		}
		log.Info("Restore config update succeeds, restart to enter normal mode...")
		os.Exit(0)
	}

	log.Info("Enter normal mode")
	for _, reconciler := range reconcilerList {
		if reconciler != nil {
			if err := reconciler.StartController(mgr, hookServer); err != nil {
				log.Error(err, "Failed to start the controllers")
				os.Exit(1)
			}
		}
	}

	// Update pod labels to determine if this pod is the master
	err := updatePodLabels(mgr)
	if err != nil {
		log.Error(err, "Failed to update Pod labels")
		panic(err)
	}

	// Watch for mixed-mode state changes (e.g. T1-only → T1+VPC when the migration starts).
	// If the state changes, exit so the operator restarts with the new configuration
	if config.IsPerNamespaceProvidersSupported() {
		log.Info("Starting mixed-mode state polling ticker (interval: 30s)")
		config.StartNamespaceInformer(mgr)
		go func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for range ticker.C {
				if config.RefreshMixedModeState(context.Background()) {
					log.Info("Mixed-mode state changed; restarting NSX Operator to pick up new configuration")
					os.Exit(0)
				}
			}
		}()
	}
}

func electMaster(mgr manager.Manager, nsxClient *nsx.Client) {
	log.Info("I'm trying to be elected as master")
	<-mgr.Elected()
	log.Info("I'm the master now")
	// In HA mode, there can be a brief period where both the old and new leader
	// operators are active simultaneously. After a time synchronization by NTP,
	// the new operator may acquire the lease before the old operator recognizes
	// it has lost the lease, leading to a potential race condition. To mitigate this,
	// the new master operator is configured to wait for 15 seconds, which is
	// slightly longer than the default Leader Election Renew Deadline (10 seconds),
	// ensuring a smooth transition.
	log.Info("Waiting a 15-second delay to let the old instance know that it has lost its lease")
	time.Sleep(15 * time.Second)
	startServiceController(mgr, nsxClient)
}

func main() {
	klog.SetLogger(ctrl.Log.WithName("klog"))
	log.Info("Starting NSX Operator")
	cfg, err := pkgutil.GetConfig()
	if err != nil {
		log.Error(err, "Failed to get rest config for manager")
		os.Exit(1)
	}
	// Create a dedicated REST config for leader election with a shorter timeout.
	// By default, controller-runtime inherits the main client's timeout (which is DefaultK8sClientTimeout = 2 minutes).
	// If the first renew API request hangs, a 120s timeout would block the entire renew loop and result the new leader
	// get elected before the old leader knows it has lost the lease.
	// By explicitly setting the client timeout to 5s (RenewDeadline / 2), a hung request will be terminated at 5s.
	leaderElectionCfg := rest.CopyConfig(cfg)
	leaderElectionCfg.Timeout = 5 * time.Second
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme,
		HealthProbeBindAddress:  config.ProbeAddr,
		Metrics:                 metricsserver.Options{BindAddress: config.MetricsAddr},
		LeaderElection:          cf.HAEnabled(),
		LeaderElectionNamespace: nsxOperatorNamespace,
		LeaderElectionID:        "nsx-operator",
		LeaderElectionConfig:    leaderElectionCfg,
		Controller: ctrlconfig.Controller{
			CacheSyncTimeout: pkgutil.GetCacheSyncTimeout(),
		},
	})
	if err != nil {
		log.Error(err, "Failed to init manager")
		os.Exit(1)
	}

	// nsxClient is used to interact with NSX API.
	nsxClient := nsx.GetClient(cf)
	if nsxClient == nil {
		log.Error(nil, "Failed to get nsx client")
		os.Exit(1)
	}

	if cf.IsAntreaNSXOnly() {
		log.Info("Running in Antrea-NSX-Only mode, disabling VPC and mixed-mode networking")
		config.InitAntreaNSXOnlyMode()
	} else {
		if err := config.InitMixedMode(context.Background(), cfg, cf.CoeConfig.EnableVPCNetwork); err != nil {
			log.Error(err, "Failed to initialize mixed mode state")
			os.Exit(1)
		}
	}
	util.SetHasVPCNamespacesFunc(config.HasVPCNamespaces)

	if cf.HAEnabled() {
		go electMaster(mgr, nsxClient)
	} else {
		go startServiceController(mgr, nsxClient)
	}

	if metrics.AreMetricsExposed(cf) {
		go updateHealthMetricsPeriodically(nsxClient)
	}

	if err := mgr.AddHealthzCheck("healthz", nsxClient.NSXChecker.CheckNSXHealth); err != nil {
		log.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		log.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	log.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "Failed to start manager")
		os.Exit(1)
	}
}

// Function for fetching nsx health status and feeding it to the prometheus metric.
func getHealthStatus(nsxClient *nsx.Client) error {
	status := 1
	if err := nsxClient.NSXChecker.CheckNSXHealth(nil); err != nil {
		status = 0
	}
	// Record the new health status in metric.
	metrics.NSXOperatorHealthStats.Set(float64(status))
	return nil
}

// Periodically fetches health info.
func updateHealthMetricsPeriodically(nsxClient *nsx.Client) {
	for {
		if err := getHealthStatus(nsxClient); err != nil {
			log.Error(err, "Failed to fetch health info")
		}
		<-time.After(metrics.ScrapeTimeout)
	}
}

func checkLicense(nsxClient *nsx.Client, interval int) {
	err := nsxClient.ValidateLicense(true)
	if err != nil {
		os.Exit(1)
	}
	// if there is no dfw license enabled, check the license more frequently
	// if the customer set it in config, use it, else use licenseTimeoutNoDFW
	if interval == 0 {
		if !util.GetDFWLicense() {
			interval = config.LicenseIntervalForDFW
		} else {
			interval = config.LicenseInterval
		}
	}
	go updateLicensePeriodically(nsxClient, time.Duration(interval)*time.Second)
}

func updateLicensePeriodically(nsxClient *nsx.Client, interval time.Duration) {
	for {
		<-time.After(interval)
		err := nsxClient.ValidateLicense(false)
		if err != nil {
			os.Exit(1)
		}
	}
}

func refreshCertPeriodically() {
	ticker := time.NewTicker(30 * 24 * time.Hour) // 30 days
	defer ticker.Stop()

	for range ticker.C {
		log.Info("Refreshing webhook certificates...")
		if err := pkgutil.GenerateWebhookCerts(); err != nil {
			log.Error(err, "Failed to refresh webhook certificates")
		} else {
			log.Info("Successfully refreshed webhook certificates")
		}
	}
}

// updatePodLabels updates the role label of pods based on the master election.
func updatePodLabels(mgr manager.Manager) error {
	c := mgr.GetClient()
	// Fetch all pods in the given namespace
	podList := &corev1.PodList{}
	if err := c.List(context.TODO(), podList, &client.ListOptions{Namespace: nsxOperatorNamespace}); err != nil {
		return fmt.Errorf("failed to list Pods in Namespace %s: %w", nsxOperatorNamespace, err)
	}

	// Iterate over the pods and update the role labels
	for _, po := range podList.Items {
		targetRole := roleStandby
		if po.Name == nsxOperatorPodName {
			targetRole = roleMaster
		}

		if po.Labels[roleKey] != targetRole {
			patch := client.MergeFrom(po.DeepCopy())
			po.Labels[roleKey] = targetRole
			if err := c.Patch(context.TODO(), &po, patch); err != nil {
				return fmt.Errorf("failed to update labels for Pod %s: %w", po.Name, err)
			}
			log.Info("Updated Pod labels", "pod", po.Name, "labels", po.Labels)
		}
	}

	return nil
}
