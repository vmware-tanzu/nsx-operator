/* Copyright © 2021 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package nsx

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/dns_services"

	"github.com/sirupsen/logrus"
	nsxt "github.com/vmware/go-vmware-nsxt"
	vspherelog "github.com/vmware/vsphere-automation-sdk-go/runtime/log"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/protocol/client"
	nsx_policy "github.com/vmware/vsphere-automation-sdk-go/services/nsxt"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/cluster/restore"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/fabric"
	mpsearch "github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/search"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/trust_management"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt-mp/nsx/trust_management/principal_identities"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra"
	infra_ip_blocks "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/ip_blocks"
	infra_segments "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/segments"
	segment_ports "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/segments/ports"
	infra_shares "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/shares"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/domains"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/domains/security_policies"
	infra_realized "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/realized_state"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/infra/sites/enforcement_points"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects"
	project_infra "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/infra"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/transit_gateways"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs"
	vpc_ip_blocks "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/ip_blocks"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/nat"
	vpc_sp "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/security_policies"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/subnets"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/subnets/dhcp_server_config"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/subnets/ip_pools"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/subnets/ports"
	subnet_state "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/subnets/state"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/vpc_endpoints"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/vpcs/vpc_service_endpoints"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/search"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/workflows"

	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/ratelimiter"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

const (
	VPC = iota
	SecurityPolicy
	ServiceAccount
	ServiceAccountRestore
	ServiceAccountCertRotation
	StaticRoute
	VPCPreferredDefaultSNATIP
	SubnetIPReservation
	SubnetMinimalSize8
	VTEPLessMode
	RestoreVIF
	StaticIPReservation
	StatefulSetPod
	IPv6
	SubnetAssociation
	NamespaceGroup
	SubnetPortSetting
	DNSRecord
	DNSAutoRecord
	ServiceAccountMultiTenancy
	VpcIngressEgressSeparation
	AllFeatures
)

var FeaturesName = [AllFeatures]string{"VPC", "SECURITY_POLICY", "NSX_SERVICE_ACCOUNT", "NSX_SERVICE_ACCOUNT_RESTORE", "NSX_SERVICE_ACCOUNT_CERT_ROTATION", "STATIC_ROUTE", "VPC_PREFERRED_DEFAULT_SNAT_IP", "SUBNET_IP_RESERVATION", "SUBNET_MINIMAL_SIZE_8", "VTEP_LESS_MODE", "RESTORE_VIF", "STATIC_IP_RESERVATION", "STATEFULSET_POD", "IPV6", "SUBNET_ASSOCIATION", "NAMESPACE_GROUP", "SUBNET_PORT_SETTING", "DNS_RECORD", "DNS_AUTO_RECORD", "NSX_SERVICE_ACCOUNT_MULTI_TENANCY", "VPC_INGRESS_EGRESS_SEPARATION"}

type Client struct {
	NsxConfig     *config.NSXOperatorConfig
	RestConnector client.Connector
	Cluster       *Cluster

	QueryClient                     search.QueryClient
	GroupClient                     domains.GroupsClient
	SecurityClient                  domains.SecurityPoliciesClient
	RuleClient                      security_policies.RulesClient
	InfraClient                     nsx_policy.InfraClient
	StatusClient                    restore.StatusClient
	WorkflowsClient                 nsx_policy.WorkflowsClient
	WorkflowValidationResultsClient workflows.Dvpg_validation_resultsClient

	ClusterControlPlanesClient enforcement_points.ClusterControlPlanesClient
	HostTransPortNodesClient   enforcement_points.HostTransportNodesClient
	SubnetStatusClient         subnets.StatusClient
	RealizedEntitiesClient     infra_realized.RealizedEntitiesClient
	RealizedEntityClient       infra_realized.RealizedEntityClient
	MPQueryClient              mpsearch.QueryClient
	CertificatesClient         trust_management.CertificatesClient
	PrincipalIdentitiesClient  trust_management.PrincipalIdentitiesClient
	WithCertificateClient      principal_identities.WithCertificateClient

	// for AVI security policy rule
	VPCSecurityClient vpcs.SecurityPoliciesClient
	VPCRuleClient     vpc_sp.RulesClient

	OrgRootClient                      nsx_policy.OrgRootClient
	OrgsClient                         nsx_policy.OrgsClient
	ProjectInfraClient                 projects.InfraClient
	VPCClient                          projects.VpcsClient
	VPCStateClient                     vpcs.StateClient
	VPCConnectivityProfilesClient      projects.VpcConnectivityProfilesClient
	VpcServiceProfileClient            projects.VpcServiceProfilesClient
	Ipv6NdraProfileClient              infra.Ipv6NdraProfilesClient
	ProjectIpv6NdraProfileClient       project_infra.Ipv6NdraProfilesClient
	IPBlockClient                      project_infra.IpBlocksClient
	InfraIPBlockClient                 infra.IpBlocksClient
	StaticRouteClient                  vpcs.StaticRoutesClient
	NATRuleClient                      nat.NatRulesClient
	VpcGroupClient                     vpcs.GroupsClient
	PortClient                         subnets.PortsClient
	PortStateClient                    ports.StateClient
	SegmentsClient                     infra.SegmentsClient
	SegmentPortsClient                 infra_segments.PortsClient
	SegmentPortStateClient             segment_ports.StateClient
	IPPoolClient                       subnets.IpPoolsClient
	IPAllocationClient                 ip_pools.IpAllocationsClient
	DhcpServerConfigStatsClient        dhcp_server_config.StatsClient
	SubnetDHCPServerLeasesClient       subnet_state.DhcpServerLeasesClient
	IPAddressUsageClient               vpcs.IpAddressUsageClient
	VPCIPBlockUsageClient              vpc_ip_blocks.UsageClient
	VPCIPBlockAllocationStateClient    vpc_ip_blocks.AllocationStateClient
	InfraIPBlockUsageClient            infra_ip_blocks.UsageClient
	SubnetsClient                      vpcs.SubnetsClient
	IPAddressAllocationClient          vpcs.IpAddressAllocationsClient
	VpcEndpointClient                  vpcs.VpcEndpointsClient
	VpcEndpointStatusClient            vpc_endpoints.StatusClient
	VPCEndpointStatisticsClient        vpc_endpoints.StatisticsClient
	VpcServiceEndpointClient           vpcs.VpcServiceEndpointsClient
	VpcServiceEndpointStatusClient     vpc_service_endpoints.StatusClient
	VPCServiceEndpointStatisticsClient vpc_service_endpoints.StatisticsClient
	VPCLBSClient                       vpcs.VpcLbsClient
	VpcLbVirtualServersClient          vpcs.VpcLbVirtualServersClient
	VpcLbPoolsClient                   vpcs.VpcLbPoolsClient
	VpcAttachmentClient                vpcs.AttachmentsClient
	ProjectClient                      orgs.ProjectsClient
	TransitGatewayClient               projects.TransitGatewaysClient
	TransitGatewayAttachmentClient     transit_gateways.AttachmentsClient
	TransitGatewayStateClient          transit_gateways.StateClient
	ShareClient                        infra.SharesClient
	SharedResourceClient               infra_shares.ResourcesClient
	LbAppProfileClient                 infra.LbAppProfilesClient
	LbPersistenceProfilesClient        infra.LbPersistenceProfilesClient
	LbMonitorProfilesClient            infra.LbMonitorProfilesClient
	SubnetConnectionBindingMapsClient  subnets.SubnetConnectionBindingMapsClient
	DynamicIPReservationsClient        subnets.DynamicIpReservationsClient
	StaticIPReservationsClient         subnets.StaticIpReservationsClient
	PortSettingsClient                 subnets.PortSettingsClient
	NsxApiClient                       *nsxt.APIClient
	VifsClient                         fabric.VifsClient
	DnsZoneClient                      dns_services.ZonesClient
	DnsAutoRecordConfigsClient         projects.DnsAutoRecordConfigsClient
	DnsRecordsClient                   projects.DnsRecordsClient

	NSXChecker    NSXHealthChecker
	NSXVerChecker NSXVersionChecker
}

var (
	nsx320Version = [3]int64{3, 2, 0}
	nsx401Version = [3]int64{4, 0, 1}
	nsx411Version = [3]int64{4, 1, 1}
	nsx412Version = [3]int64{4, 1, 2}
	nsx413Version = [3]int64{4, 1, 3}
	nsx910Version = [3]int64{9, 1, 0}
	nsx912Version = [3]int64{9, 1, 2}
	nsx920Version = [3]int64{9, 2, 0}
)

type NSXHealthChecker struct {
	cluster *Cluster
}

type NSXVersionChecker struct {
	cluster          *Cluster
	mu               sync.RWMutex
	featureSupported [AllFeatures]bool
	cacheGeneration  uint64
}

func (ck *NSXHealthChecker) CheckNSXHealth(req *http.Request) error {
	health := ck.cluster.Health()
	if GREEN == health || ORANGE == health {
		return nil
	} else {
		log.Debug("NSX cluster status is down: ", " Current status: ", health)
		return errors.New("NSX Current Status is down")
	}
}

func restConnector(c *Cluster) client.Connector {
	return c.NewRestConnector()
}

func restConnectorAllowOverwrite(c *Cluster) client.Connector {
	return c.NewRestConnectorAllowOverwrite()
}

// GetClient preserves the existing constructor API for callers without error handling.
// New callers should use NewClient to handle initialization failures explicitly.
func GetClient(cf *config.NSXOperatorConfig) *Client {
	client, err := NewClient(cf)
	if err != nil {
		log.Error(err, "Failed to initialize NSX client")
	}
	return client
}

// NewMigrationClient opts into workflow clients for migration handlers. Ordinary
// NSX operator clients do not initialize these migration-only clients.
func NewMigrationClient(cf *config.NSXOperatorConfig) (*Client, error) {
	client, err := NewClient(cf)
	if err != nil {
		return nil, err
	}
	client.WorkflowsClient = nsx_policy.NewWorkflowsClient(client.RestConnector)
	client.WorkflowValidationResultsClient = workflows.NewDvpg_validation_resultsClient(client.RestConnector)
	return client, nil
}

// NewClient initializes NSX connectivity and reports configuration/constructor errors.
func NewClient(cf *config.NSXOperatorConfig) (*Client, error) {
	if cf == nil || cf.NsxConfig == nil || cf.VCConfig == nil {
		return nil, errors.New("NSX and VC configuration must be provided")
	}
	if len(cf.NsxApiManagers) == 0 {
		return nil, errors.New("at least one NSX API manager must be provided")
	}
	// Set log level for vsphere-automation-sdk-go
	logger := logrus.New()
	vspherelog.SetLogger(logger)
	// This is the overall timeout for NSX client
	// NSX server does not have timeout, some of the request may take over one minute.
	defaultHttpTimeout := 180
	if cf.HttpTimeout > 0 {
		defaultHttpTimeout = cf.HttpTimeout
	}
	isLeafCert := len(cf.LeafCertFile) > 0
	c := NewConfig(strings.Join(cf.NsxApiManagers, ","), cf.NsxApiUser, cf.NsxApiPassword, cf.CertificateFiles(), isLeafCert, 10, 3, defaultHttpTimeout, 20, cf.Insecure, true, true,
		ratelimiter.AIMD, cf.GetTokenProvider(), nil, cf.Thumbprint)
	c.EnvoyHost = cf.EnvoyHost
	c.EnvoyPort = cf.EnvoyPort
	cluster, err := NewCluster(c)
	if err != nil {
		return nil, fmt.Errorf("creating NSX cluster: %w", err)
	}

	connector := restConnector(cluster)
	connectorAllowOverwrite := restConnectorAllowOverwrite(cluster)

	queryClient := search.NewQueryClient(connector)
	groupClient := domains.NewGroupsClient(connector)
	securityClient := domains.NewSecurityPoliciesClient(connector)
	ruleClient := security_policies.NewRulesClient(connector)
	infraClient := nsx_policy.NewInfraClient(connector)
	statusClient := restore.NewStatusClient(restConnector(cluster))

	clusterControlPlanesClient := enforcement_points.NewClusterControlPlanesClient(connector)
	hostTransportNodesClient := enforcement_points.NewHostTransportNodesClient(connector)
	realizedEntitiesClient := infra_realized.NewRealizedEntitiesClient(connector)
	realizedEntityClient := infra_realized.NewRealizedEntityClient(connector)
	mpQueryClient := mpsearch.NewQueryClient(connector)
	certificatesClient := trust_management.NewCertificatesClient(connector)
	principalIdentitiesClient := trust_management.NewPrincipalIdentitiesClient(connector)
	withCertificateClient := principal_identities.NewWithCertificateClient(connector)

	lbAppProfileClient := infra.NewLbAppProfilesClient(connector)
	lbPersistenceProfilesClient := infra.NewLbPersistenceProfilesClient(connector)
	lbMonitorProfilesClient := infra.NewLbMonitorProfilesClient(connector)

	orgRootClient := nsx_policy.NewOrgRootClient(connector)
	orgsClient := nsx_policy.NewOrgsClient(connector)
	projectInfraClient := projects.NewInfraClient(connector)
	projectClient := orgs.NewProjectsClient(connector)
	vpcClient := projects.NewVpcsClient(connector)
	vpcStateClient := vpcs.NewStateClient(connector)
	vpcConnectivityProfilesClient := projects.NewVpcConnectivityProfilesClient(connector)
	vpcServiceProfileClient := projects.NewVpcServiceProfilesClient(connector)
	ipv6NdraProfileClient := infra.NewIpv6NdraProfilesClient(connector)
	projectIpv6NdraProfileClient := project_infra.NewIpv6NdraProfilesClient(connector)
	ipBlockClient := project_infra.NewIpBlocksClient(connector)
	infraIPBlockClient := infra.NewIpBlocksClient(connector)
	staticRouteClient := vpcs.NewStaticRoutesClient(connector)
	natRulesClient := nat.NewNatRulesClient(connector)
	vpcGroupClient := vpcs.NewGroupsClient(connector)
	portClient := subnets.NewPortsClient(connectorAllowOverwrite)
	portStateClient := ports.NewStateClient(connector)
	segmentsClient := infra.NewSegmentsClient(connector)
	segmentPortsClient := infra_segments.NewPortsClient(connectorAllowOverwrite)
	segmentPortStateClient := segment_ports.NewStateClient(connector)
	ipPoolClient := subnets.NewIpPoolsClient(connector)
	ipAllocationClient := ip_pools.NewIpAllocationsClient(connector)
	statsClient := dhcp_server_config.NewStatsClient(connector)
	subnetDHCPServerLeasesClient := subnet_state.NewDhcpServerLeasesClient(connector)
	ipAddressUsageClient := vpcs.NewIpAddressUsageClient(connector)
	vpcIpBlockUsageClient := vpc_ip_blocks.NewUsageClient(connector)
	vpcIPBlockAllocationStateClient := vpc_ip_blocks.NewAllocationStateClient(connector)
	infraIPBlockUsageClient := infra_ip_blocks.NewUsageClient(connector)
	subnetsClient := vpcs.NewSubnetsClient(connector)
	subnetStatusClient := subnets.NewStatusClient(connector)
	ipAddressAllocationClient := vpcs.NewIpAddressAllocationsClient(connectorAllowOverwrite)
	vpcEndpointClient := vpcs.NewVpcEndpointsClient(connectorAllowOverwrite)
	vpcEndpointStatusClient := vpc_endpoints.NewStatusClient(connector)
	vpcServiceEndpointClient := vpcs.NewVpcServiceEndpointsClient(connectorAllowOverwrite)
	vpcServiceEndpointStatusClient := vpc_service_endpoints.NewStatusClient(connector)
	vpcLBSClient := vpcs.NewVpcLbsClient(connector)
	vpcEndpointStatisticsClient := vpc_endpoints.NewStatisticsClient(connector)
	vpcServiceEndpointStatisticsClient := vpc_service_endpoints.NewStatisticsClient(connector)
	vpcLbVirtualServersClient := vpcs.NewVpcLbVirtualServersClient(connector)
	vpcLbPoolsClient := vpcs.NewVpcLbPoolsClient(connector)
	vpcAttachmentClient := vpcs.NewAttachmentsClient(connector)

	vpcSecurityClient := vpcs.NewSecurityPoliciesClient(connector)
	vpcRuleClient := vpc_sp.NewRulesClient(connector)

	transitGatewayClient := projects.NewTransitGatewaysClient(connector)
	transitGatewayAttachmentClient := transit_gateways.NewAttachmentsClient(connector)
	transitGatewayStateClient := transit_gateways.NewStateClient(connector)

	subnetConnectionBindingMapsClient := subnets.NewSubnetConnectionBindingMapsClient(connector)
	DynamicIPReservationsClient := subnets.NewDynamicIpReservationsClient(connector)
	StaticIPReservationsClient := subnets.NewStaticIpReservationsClient(connector)
	portSettingsClient := subnets.NewPortSettingsClient(connector)

	nsxApiClient, err := CreateNsxtApiClient(cf, cluster.client)
	if err != nil {
		for _, endpoint := range cluster.endpoints {
			close(endpoint.stop)
		}
		cluster.client.CloseIdleConnections()
		cluster.noBalancerClient.CloseIdleConnections()
		return nil, fmt.Errorf("creating NSX management API client: %w", err)
	}
	vifsClient := fabric.NewVifsClient(connector)
	dnsZoneClient := dns_services.NewZonesClient(connector)
	dnsAutoRecordConfigsClient := projects.NewDnsAutoRecordConfigsClient(connector)
	dnsRecordsClient := projects.NewDnsRecordsClient(connector)

	nsxChecker := &NSXHealthChecker{
		cluster: cluster,
	}
	nsxClient := &Client{
		NsxConfig:                  cf,
		RestConnector:              connector,
		QueryClient:                queryClient,
		GroupClient:                groupClient,
		SecurityClient:             securityClient,
		RuleClient:                 ruleClient,
		InfraClient:                infraClient,
		StatusClient:               statusClient,
		Cluster:                    cluster,
		ClusterControlPlanesClient: clusterControlPlanesClient,
		HostTransPortNodesClient:   hostTransportNodesClient,
		RealizedEntitiesClient:     realizedEntitiesClient,
		RealizedEntityClient:       realizedEntityClient,
		MPQueryClient:              mpQueryClient,
		CertificatesClient:         certificatesClient,
		PrincipalIdentitiesClient:  principalIdentitiesClient,
		WithCertificateClient:      withCertificateClient,

		// Health clients are now using REST API directly

		OrgRootClient:                      orgRootClient,
		OrgsClient:                         orgsClient,
		ProjectInfraClient:                 projectInfraClient,
		VPCClient:                          vpcClient,
		VPCStateClient:                     vpcStateClient,
		VPCConnectivityProfilesClient:      vpcConnectivityProfilesClient,
		VpcServiceProfileClient:            vpcServiceProfileClient,
		Ipv6NdraProfileClient:              ipv6NdraProfileClient,
		ProjectIpv6NdraProfileClient:       projectIpv6NdraProfileClient,
		IPBlockClient:                      ipBlockClient,
		InfraIPBlockClient:                 infraIPBlockClient,
		ShareClient:                        infra.NewSharesClient(connector),
		SharedResourceClient:               infra_shares.NewResourcesClient(connector),
		StaticRouteClient:                  staticRouteClient,
		NATRuleClient:                      natRulesClient,
		VpcGroupClient:                     vpcGroupClient,
		PortClient:                         portClient,
		PortStateClient:                    portStateClient,
		SegmentsClient:                     segmentsClient,
		SegmentPortsClient:                 segmentPortsClient,
		SegmentPortStateClient:             segmentPortStateClient,
		SubnetStatusClient:                 subnetStatusClient,
		VPCSecurityClient:                  vpcSecurityClient,
		VPCRuleClient:                      vpcRuleClient,
		VPCLBSClient:                       vpcLBSClient,
		VpcLbVirtualServersClient:          vpcLbVirtualServersClient,
		VpcLbPoolsClient:                   vpcLbPoolsClient,
		VpcAttachmentClient:                vpcAttachmentClient,
		ProjectClient:                      projectClient,
		NSXChecker:                         *nsxChecker,
		NSXVerChecker:                      NSXVersionChecker{cluster: cluster},
		IPPoolClient:                       ipPoolClient,
		IPAllocationClient:                 ipAllocationClient,
		DhcpServerConfigStatsClient:        statsClient,
		SubnetDHCPServerLeasesClient:       subnetDHCPServerLeasesClient,
		IPAddressUsageClient:               ipAddressUsageClient,
		VPCIPBlockUsageClient:              vpcIpBlockUsageClient,
		VPCIPBlockAllocationStateClient:    vpcIPBlockAllocationStateClient,
		InfraIPBlockUsageClient:            infraIPBlockUsageClient,
		SubnetsClient:                      subnetsClient,
		IPAddressAllocationClient:          ipAddressAllocationClient,
		VpcEndpointClient:                  vpcEndpointClient,
		VpcEndpointStatusClient:            vpcEndpointStatusClient,
		VPCEndpointStatisticsClient:        vpcEndpointStatisticsClient,
		VpcServiceEndpointClient:           vpcServiceEndpointClient,
		VpcServiceEndpointStatusClient:     vpcServiceEndpointStatusClient,
		VPCServiceEndpointStatisticsClient: vpcServiceEndpointStatisticsClient,
		TransitGatewayClient:               transitGatewayClient,
		TransitGatewayAttachmentClient:     transitGatewayAttachmentClient,
		TransitGatewayStateClient:          transitGatewayStateClient,
		SubnetConnectionBindingMapsClient:  subnetConnectionBindingMapsClient,
		DynamicIPReservationsClient:        DynamicIPReservationsClient,
		StaticIPReservationsClient:         StaticIPReservationsClient,
		PortSettingsClient:                 portSettingsClient,
		LbAppProfileClient:                 lbAppProfileClient,
		LbPersistenceProfilesClient:        lbPersistenceProfilesClient,
		LbMonitorProfilesClient:            lbMonitorProfilesClient,
		NsxApiClient:                       nsxApiClient,
		VifsClient:                         vifsClient,
		DnsZoneClient:                      dnsZoneClient,
		DnsAutoRecordConfigsClient:         dnsAutoRecordConfigsClient,
		DnsRecordsClient:                   dnsRecordsClient,
	}
	nsxClient.Cluster.SetOnProductVersionChanged(func(oldVer, newVer string) {
		nsxClient.resetNSXVersionFeatureCache()
		log.Info("NSX product version changed; cleared cached feature support gates", "oldVersion", oldVer, "newVersion", newVer)
	})
	// NSX version check will be restarted during SecurityPolicy reconcile
	// So, it's unnecessary to exit even if failed in the first time
	if !nsxClient.NSXCheckVersion(SecurityPolicy) {
		err := errors.New("SecurityPolicy feature support check failed")
		log.Error(err, "Initial NSX version check for SecurityPolicy got error")
	}
	if !nsxClient.NSXCheckVersion(ServiceAccount) {
		err := errors.New("NSXServiceAccount feature support check failed")
		log.Error(err, "Initial NSX version check for NSXServiceAccount got error")
	}
	if !nsxClient.NSXCheckVersion(ServiceAccountRestore) {
		err := errors.New("NSXServiceAccountRestore feature support check failed")
		log.Error(err, "Initial NSX version check for NSXServiceAccountRestore got error")
	}
	if !nsxClient.NSXCheckVersion(ServiceAccountCertRotation) {
		err := errors.New("ServiceAccountCertRotation feature support check failed")
		log.Error(err, "Initial NSX version check for ServiceAccountCertRotation got error")
	}

	return nsxClient, nil
}

func CreateNsxtApiClient(config *config.NSXOperatorConfig, client *http.Client) (*nsxt.APIClient, error) {
	var defaultRetryOnStatusCodes = []int{
		http.StatusRequestTimeout,     // 408
		http.StatusTooManyRequests,    // 429
		http.StatusBadGateway,         // 502
		http.StatusServiceUnavailable, // 503
		http.StatusGatewayTimeout,     // 504
	}
	//TODO: check if the retriesConfig could be removed
	retriesConfig := nsxt.ClientRetriesConfiguration{
		MaxRetries:      2,
		RetryMinDelay:   500,
		RetryMaxDelay:   5000,
		RetryOnStatuses: defaultRetryOnStatusCodes,
	}

	cfg := nsxt.Configuration{
		BasePath:             "/api/v1",
		Host:                 config.NsxApiManagers[0],
		Scheme:               "https",
		UserAgent:            "inventory/1.0",
		UserName:             config.NsxApiPassword,
		Password:             config.NsxApiUser,
		CAFile:               config.NsxApiCertFile,
		Insecure:             config.Insecure,
		RetriesConfiguration: retriesConfig,
		HTTPClient:           client,
		// using jwt instead of session
		SkipSessionAuth: true,
	}

	nsxClient, err := nsxt.NewAPIClient(&cfg)
	if err != nil {
		return nil, err
	}
	return nsxClient, nil
}

func (client *Client) resetNSXVersionFeatureCache() {
	checker := &client.NSXVerChecker
	checker.mu.Lock()
	defer checker.mu.Unlock()
	clear(checker.featureSupported[:])
	checker.cacheGeneration++
}

func (client *Client) NSXCheckVersion(feature int) bool {
	supported, err := client.CheckVersion(feature)
	if err != nil {
		log.Error(err, "NSX version check failed")
	}
	return supported
}

// CheckVersion distinguishes an unsupported feature from a failed version lookup.
func (client *Client) CheckVersion(feature int) (bool, error) {
	if client == nil || client.NSXVerChecker.cluster == nil {
		return false, errors.New("NSX version checker is unavailable")
	}
	checker := &client.NSXVerChecker
	checker.mu.RLock()
	cached, generation := checker.featureSupported[feature], checker.cacheGeneration
	checker.mu.RUnlock()
	if cached {
		return true, nil
	}

	nsxVersion, err := checker.cluster.GetVersion()
	if err != nil {
		return false, fmt.Errorf("get NSX version: %w", err)
	}
	err = nsxVersion.Validate()
	if err != nil {
		return false, fmt.Errorf("validate NSX version: %w", err)
	}

	if !nsxVersion.featureSupported(feature) {
		log.Warn(FeaturesName[feature]+" feature is not supported", "current NSX version", nsxVersion.ProductVersion)
		return false, nil
	}
	checker.mu.Lock()
	// A version refresh may have invalidated the feature cache during lookup.
	if checker.cacheGeneration == generation {
		checker.featureSupported[feature] = true
	}
	checker.mu.Unlock()
	return true, nil
}

func (client *Client) FeatureEnabled(feature int) bool {
	checker := &client.NSXVerChecker
	checker.mu.RLock()
	defer checker.mu.RUnlock()
	return checker.featureSupported[feature]
}

// ValidateLicense validates NSX license. init is used to indicate whether nsx-operator is init or not
// if not init, nsx-operator will check if license has been updated.
// once license updated, operator will restart
// if FeatureContainer license is false, operatore will restart
func (client *Client) ValidateLicense(init bool) error {
	log.Info("Checking NSX license")
	oldContainerLicense := util.IsLicensed(util.FeatureContainer)
	oldDfwLicense := util.GetDFWLicense()
	err := client.NSXChecker.cluster.FetchLicense()
	if err != nil {
		return err
	}
	if !util.IsLicensed(util.FeatureContainer) {
		err = errors.New("NSX license check failed")
		log.Error(err, "Container license is not supported")
		return err
	}
	if config.HasVPCNamespaces() {
		if !util.IsLicensed(util.FeatureVPC) {
			err = errors.New("NSX license check failed")
			log.Error(err, "VPC license is not supported")
			return err
		}
	}
	if !init {
		newContainerLicense := util.IsLicensed(util.FeatureContainer)
		newDfwLicense := util.GetDFWLicense()
		if newContainerLicense != oldContainerLicense || newDfwLicense != oldDfwLicense {
			log.Info("License updated, reset", "container license new value", newContainerLicense, "DFW license new value", newDfwLicense, "container license old value", oldContainerLicense, "DFW license old value", oldDfwLicense)
			return errors.New("license updated")
		}
	}
	return nil
}
