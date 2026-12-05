package clean

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/vmware-tanzu/nsx-operator/pkg/config"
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
)

var (
	cf = &config.NSXOperatorConfig{
		NsxConfig: &config.NsxConfig{
			NsxApiManagers: []string{"10.0.0.1"},
			NsxApiUser:     "admin",
			NsxApiPassword: "secret",
		},
	}
)

func TestClean_ValidationFailed(t *testing.T) {
	ctx := context.Background()
	log := logr.Discard()
	debug := false
	logLevel := 0
	invalidCf := &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{}}

	err := Clean(ctx, invalidCf, &log, debug, logLevel)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to validate config")
}

func TestClean_GetClientFailed(t *testing.T) {
	ctx := context.Background()

	log := logr.Discard()
	debug := false
	logLevel := 0

	patches := gomonkey.ApplyFunc(nsx.GetClient, func(_ *config.NSXOperatorConfig) *nsx.Client {
		return nil
	})
	defer patches.Reset()

	err := Clean(ctx, cf, &log, debug, logLevel)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get nsx client")
}

func TestClean_InitError(t *testing.T) {
	ctx := context.Background()

	log := logr.Discard()
	debug := false
	logLevel := 0

	patches := gomonkey.ApplyFunc(nsx.GetClient, func(_ *config.NSXOperatorConfig) *nsx.Client {
		return &nsx.Client{}
	})
	defer patches.Reset()

	patches.ApplyFunc(InitializeCleanupService, func(_ *config.NSXOperatorConfig, _ *nsx.Client, _ *logr.Logger) (*CleanupService, error) {
		return nil, errors.New("init cleanup service failed")
	})

	err := Clean(ctx, cf, &log, debug, logLevel)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "init cleanup service failed")
}

func TestCleanGuestRegistrationsBeforeVPCDiscovery(t *testing.T) {
	for _, test := range []struct {
		name   string
		vpcErr error
	}{
		{name: "VPC unavailable on VVF", vpcErr: errVPCCleanupUnavailable},
		{name: "VPC discovery fails", vpcErr: errors.New("authentication failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := *cf
			cfg.CoeConfig = &config.CoeConfig{Cluster: "supervisor"}
			log := logr.Discard()
			guestCleanupCalled := false
			patches := gomonkey.ApplyFuncReturn(nsx.GetClient, &nsx.Client{})
			defer patches.Reset()
			patches.ApplyFunc(cleanGuestRegistrations, func(_ context.Context, service common.Service) error {
				assert.Equal(t, "supervisor", service.NSXConfig.Cluster)
				assert.Empty(t, service.NSXConfig.CleanupStateFile)
				guestCleanupCalled = true
				return nil
			})
			patches.ApplyFunc(InitializeCleanupService, func(_ *config.NSXOperatorConfig, _ *nsx.Client, _ *logr.Logger) (*CleanupService, error) {
				assert.True(t, guestCleanupCalled)
				return nil, test.vpcErr
			})
			err := Clean(context.Background(), &cfg, &log, false, 0)
			assert.True(t, guestCleanupCalled)
			if errors.Is(test.vpcErr, errVPCCleanupUnavailable) {
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, test.vpcErr)
			}
		})
	}
}

func TestClean_Cleanup(t *testing.T) {
	ctx := context.Background()

	debug := false
	logLevel := 0

	patches := gomonkey.ApplyFunc(nsx.GetClient, func(_ *config.NSXOperatorConfig) *nsx.Client {
		return &nsx.Client{}
	})
	defer patches.Reset()
	patches.ApplyFunc(nsx.GetClient, func(_ *config.NSXOperatorConfig) *nsx.Client {
		return &nsx.Client{}
	})

	cleanupService := &CleanupService{
		vpcService: &vpc.VPCService{},
	}
	clean := &MockCleanup{}
	cleanupService.AddCleanupService(func() (interface{}, error) {
		return clean, nil
	})

	patches.ApplyFunc(InitializeCleanupService, func(_ *config.NSXOperatorConfig, _ *nsx.Client, _ *logr.Logger) (*CleanupService, error) {
		return cleanupService, nil
	})
	patches.ApplyMethod(reflect.TypeOf(cleanupService.vpcService), "ListAutoCreatedVPCPaths", func(_ *vpc.VPCService) sets.Set[string] {
		return sets.New[string]("/orgs/default/projects/p1/vpcs/vpc-1")
	})
	patches.ApplyMethod(reflect.TypeOf(cleanupService.vpcService), "DeleteVPC", func(_ *vpc.VPCService, path string) error {
		return nil
	})

	err := Clean(ctx, cf, nil, debug, logLevel)
	assert.Nil(t, err)
	assert.True(t, clean.vpcPreCleanupCalled)
	assert.True(t, clean.vpcChildrenCleanupCalled)
	assert.True(t, clean.infraCleanupCalled)
	assert.ElementsMatch(t, []string{"/orgs/default/projects/p1/vpcs/vpc-1", ""}, clean.cleanedVPCs)
}

type MockCleanup struct {
	CleanupFunc              func(ctx context.Context) error
	vpcPreCleanupCalled      bool
	vpcChildrenCleanupCalled bool
	infraCleanupCalled       bool

	cleanedVPCs []string
}

func (m *MockCleanup) Cleanup(ctx context.Context) error {
	return m.CleanupFunc(ctx)
}

func (m *MockCleanup) CleanupBeforeVPCDeletion(ctx context.Context) error {
	m.vpcPreCleanupCalled = true
	return nil
}

func (m *MockCleanup) CleanupVPCChildResources(ctx context.Context, vpcPath string) error {
	m.vpcChildrenCleanupCalled = true
	m.cleanedVPCs = append(m.cleanedVPCs, vpcPath)
	return nil
}

func (m *MockCleanup) CleanupInfraResources(ctx context.Context) error {
	m.infraCleanupCalled = true
	return nil
}

func TestInitializeCleanupService_Success(t *testing.T) {
	fakeService := common.Service{}
	nsxClient := &nsx.Client{}
	cf := &config.NSXOperatorConfig{
		CoeConfig: &config.CoeConfig{Cluster: "test-cluster"},
	}
	log := logr.Discard() // Use a discard logger instead of nil
	type securityPolicyInitialization struct {
		vpcMode    bool
		forCleanup bool
	}
	securityPolicyInitializations := make([]securityPolicyInitialization, 0, 2)

	patches := gomonkey.ApplyFunc(vpc.InitializeVPC, func(service common.Service) (*vpc.VPCService, error) {
		return &vpc.VPCService{}, nil
	})
	defer patches.Reset()

	patches.ApplyFunc(subnet.InitializeSubnetService, func(service common.Service, _ common.SubnetPortServiceProvider) (*subnet.SubnetService, error) {
		return &subnet.SubnetService{}, nil
	})
	patches.ApplyFunc(securitypolicy.InitializeSecurityPolicy, func(service common.Service, vpcService common.VPCServiceProvider, vpcMode bool, forCleanup bool) (*securitypolicy.SecurityPolicyService, error) {
		securityPolicyInitializations = append(securityPolicyInitializations, securityPolicyInitialization{vpcMode: vpcMode, forCleanup: forCleanup})
		return &securitypolicy.SecurityPolicyService{VPCMode: vpcMode}, nil
	})
	patches.ApplyFunc(sr.InitializeStaticRoute, func(service common.Service, vpcService common.VPCServiceProvider) (*sr.StaticRouteService, error) {
		return &sr.StaticRouteService{}, nil
	})
	patches.ApplyFunc(subnetport.InitializeSubnetPort, func(service common.Service) (*subnetport.SubnetPortService, error) {
		return &subnetport.SubnetPortService{}, nil
	})
	patches.ApplyFunc(ipaddressallocation.InitializeIPAddressAllocation, func(service common.Service, vpcService common.VPCServiceProvider, flag bool) (*ipaddressallocation.IPAddressAllocationService, error) {
		return &ipaddressallocation.IPAddressAllocationService{}, nil
	})
	patches.ApplyFunc(dns.InitializeDNSRecordService, func(service common.Service, vpcService common.VPCServiceProvider) (*dns.DNSRecordService, error) {
		return &dns.DNSRecordService{}, nil
	})
	patches.ApplyFunc(subnetbinding.InitializeService, func(service common.Service) (*subnetbinding.BindingService, error) {
		return &subnetbinding.BindingService{}, nil
	})
	patches.ApplyFunc(subnetipreservation.InitializeService, func(service common.Service) (*subnetipreservation.IPReservationService, error) {
		return &subnetipreservation.IPReservationService{}, nil
	})
	patches.ApplyFunc(inventory.InitializeService, func(service common.Service, _ bool) (*inventory.InventoryService, error) {
		return &inventory.InventoryService{}, nil
	})
	patches.ApplyFunc(nsxserviceaccount.InitializeNSXServiceAccount, func(service common.Service) (*nsxserviceaccount.NSXServiceAccountService, error) {
		return &nsxserviceaccount.NSXServiceAccountService{}, nil
	})

	// Mock the NewHealthCleaner function to avoid nil pointer dereference
	patches.ApplyFunc(NewHealthCleaner, func(service common.Service, log *logr.Logger, nsxClient *nsx.Client, clusterID string) *HealthCleaner {
		return &HealthCleaner{
			Service:   fakeService,
			log:       log,
			nsxClient: nsxClient,
			clusterID: "test-cluster",
		}
	})

	cleanupService, err := InitializeCleanupService(cf, nsxClient, &log)
	assert.NoError(t, err)
	assert.NotNil(t, cleanupService)
	assert.Equal(t, []securityPolicyInitialization{
		{vpcMode: false, forCleanup: false},
		{vpcMode: true, forCleanup: true},
	}, securityPolicyInitializations)
	// Only the VPC service participates in VPC cleanup; the T1 wrapper is infra-only.
	assert.Len(t, cleanupService.vpcPreCleaners, 7)
	assert.Len(t, cleanupService.vpcChildrenCleaners, 5)
	assert.Len(t, cleanupService.infraCleaners, 5)
}

func TestInitializeCleanupService_VPCError(t *testing.T) {

	nsxClient := &nsx.Client{}
	cf := &config.NSXOperatorConfig{}
	log := logr.Discard() // Use a discard logger instead of nil

	expectedError := errors.New("vpc init error")
	patches := gomonkey.ApplyFunc(vpc.InitializeVPC, func(service common.Service) (*vpc.VPCService, error) {
		return nil, expectedError
	})
	defer patches.Reset()
	patches.ApplyFunc(subnet.InitializeSubnetService, func(service common.Service, _ common.SubnetPortServiceProvider) (*subnet.SubnetService, error) {
		return &subnet.SubnetService{}, nil
	})
	patches.ApplyFunc(securitypolicy.InitializeSecurityPolicy, func(service common.Service, vpcService common.VPCServiceProvider, vpcMode bool, forCleanup bool) (*securitypolicy.SecurityPolicyService, error) {
		return &securitypolicy.SecurityPolicyService{}, nil
	})
	patches.ApplyFunc(sr.InitializeStaticRoute, func(service common.Service, vpcService common.VPCServiceProvider) (*sr.StaticRouteService, error) {
		return &sr.StaticRouteService{}, nil
	})
	patches.ApplyFunc(subnetport.InitializeSubnetPort, func(service common.Service) (*subnetport.SubnetPortService, error) {
		return &subnetport.SubnetPortService{}, nil
	})
	patches.ApplyFunc(ipaddressallocation.InitializeIPAddressAllocation, func(service common.Service, vpcService common.VPCServiceProvider, flag bool) (*ipaddressallocation.IPAddressAllocationService, error) {
		return &ipaddressallocation.IPAddressAllocationService{}, nil
	})
	patches.ApplyFunc(dns.InitializeDNSRecordService, func(service common.Service, vpcService common.VPCServiceProvider) (*dns.DNSRecordService, error) {
		return &dns.DNSRecordService{}, nil
	})
	patches.ApplyFunc(subnetbinding.InitializeService, func(service common.Service) (*subnetbinding.BindingService, error) {
		return &subnetbinding.BindingService{}, nil
	})
	patches.ApplyFunc(subnetipreservation.InitializeService, func(service common.Service) (*subnetipreservation.IPReservationService, error) {
		return &subnetipreservation.IPReservationService{}, nil
	})

	cleanupService, err := InitializeCleanupService(cf, nsxClient, &log)
	assert.NoError(t, err)
	assert.NotNil(t, cleanupService)
	// Note, the services added after VPCService should fail because of the error returned in `InitializeVPC`.
	assert.Len(t, cleanupService.vpcChildrenCleaners, 3)
	// The T1 SecurityPolicy wrapper is infra-only and therefore does not inflate VPC cleaner counts.
	assert.Len(t, cleanupService.vpcPreCleaners, 4)
	assert.Len(t, cleanupService.infraCleaners, 3)
	assert.Equal(t, expectedError, cleanupService.svcErr)
}
