/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package config

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"go.uber.org/zap"
	"gopkg.in/ini.v1"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/auth"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/auth/jwt"
)

// TODO replace to yaml
const (
	nsxOperatorDefaultConf = "/etc/nsx-operator/nsxop.ini"
	vcHostCACertPath       = "/etc/vmware/wcp/tls/vmca.pem"
	// LicenseInterval is the timeout for checking license status
	LicenseInterval = 86400
	// LicenseIntervalForDFW is the timeout for checking license status while no DFW license enabled
	LicenseIntervalForDFW = 1800
	defaultWebhookPort    = 9981
	WebhookCertDir        = "/etc/nsx-operator/webhook-certs"
	EASCertFile           = "eas.crt"
	EASKeyFile            = "eas.key"
)

var (
	LogLevel               int
	ProbeAddr, MetricsAddr string
	WebhookServerPort      int
	configFilePath         = ""
	configLog              *zap.SugaredLogger
	tokenProvider          auth.TokenProvider
)

// TODO delete unnecessary config
type NSXOperatorConfig struct {
	*DefaultConfig
	*CoeConfig
	*NsxConfig
	*K8sConfig
	*VCConfig
	*HAConfig
	configCache      *configCache
	LibMode          bool
	CleanupStateFile string `ini:"-"`
}

func init() {
	zapLogger, _ := zap.NewProduction()
	configLog = zapLogger.Sugar()
}

func (operatorConfig *NSXOperatorConfig) HAEnabled() bool {
	if operatorConfig.EnableHA == nil || *operatorConfig.EnableHA {
		return true
	}
	return false
}

// Keep the lock and bundle together when a caller copies the operator config.
type configCache struct {
	mu    sync.Mutex
	nsxCA []byte
}

// CachedCACert loads the trust bundle for this operator process.
// An unsuccessful first read is retried on the next call.
func (operatorConfig *NSXOperatorConfig) CachedCACert() ([]byte, error) {
	cache := operatorConfig.configCache
	if cache == nil {
		return nil, fmt.Errorf("initialize the NSX CA cache with NewNSXOpertorConfig")
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.nsxCA != nil {
		return cache.nsxCA, nil
	}
	sources, option := operatorConfig.certificateSources()
	bundle := []byte{}
	for i, source := range sources {
		data := []byte(source)
		inline := strings.HasPrefix(strings.TrimSpace(source), "-----BEGIN CERTIFICATE-----")
		if !inline {
			var err error
			data, err = os.ReadFile(source)
			if err != nil {
				return nil, fmt.Errorf("read NSX certificate bundle from %s entry %d: %w", option, i+1, err)
			}
		}
		if !validCertificateBundle(data) {
			if inline {
				return nil, fmt.Errorf("invalid NSX certificate bundle in %s entry %d (inline PEM)", option, i+1)
			}
			return nil, fmt.Errorf("invalid NSX certificate bundle in %s entry %d (%q)", option, i+1, source)
		}
		bundle = append(bundle, data...)
		bundle = append(bundle, '\n')
	}
	cache.nsxCA = bundle
	return bundle, nil
}

func validCertificateBundle(data []byte) bool {
	for {
		// pem.Decode searches ahead for a decodable block. Reject any skipped
		// input, including a malformed certificate before a valid one.
		const begin = "-----BEGIN CERTIFICATE-----"
		if !bytes.HasPrefix(bytes.TrimSpace(data), []byte(begin)) {
			return false
		}
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" ||
			bytes.Count(data[:len(data)-len(rest)], []byte("-----BEGIN ")) != 1 {
			return false
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return false
		}
		if len(bytes.TrimSpace(rest)) == 0 {
			return true
		}
		data = rest
	}
}

type DefaultConfig struct {
	Debug         bool `ini:"debug"`
	AntreaNSXOnly bool `ini:"antrea_nsx_only"`
}

type CoeConfig struct {
	Cluster          string `ini:"cluster"`
	EnableVPCNetwork bool   `ini:"enable_vpc_network"`
	EnableSha        bool   `ini:"enable_sha"`
	// EnableNetworkMigration opts into migration address allocation and shared-owner synchronization.
	// It is read at startup and defaults to false.
	EnableNetworkMigration bool `ini:"enable_network_migration"`
}

// NetworkMigrationEnabled reports whether migration support is explicitly enabled.
// It is independent of the migration operator process and other VPC feature flags.
func (operatorConfig *NSXOperatorConfig) NetworkMigrationEnabled() bool {
	return operatorConfig != nil && operatorConfig.CoeConfig != nil && operatorConfig.EnableNetworkMigration
}

type NsxConfig struct {
	NsxApiUser                string   `ini:"nsx_api_user"`
	NsxApiPassword            string   `ini:"nsx_api_password"`
	NsxApiCertFile            string   `ini:"nsx_api_cert_file"`
	NsxApiPrivateKeyFile      string   `ini:"nsx_api_private_key_file"`
	NsxApiManagers            []string `ini:"nsx_api_managers"`
	CaFile                    []string `ini:"ca_file"`
	LeafCertFile              []string `ini:"nsx_leaf_cert_file"`
	Thumbprint                []string `ini:"thumbprint"`
	Insecure                  bool     `ini:"insecure"`
	SingleTierSrTopology      bool     `ini:"single_tier_sr_topology"`
	EnforcementPoint          string   `ini:"enforcement_point"`
	DefaultProject            string   `ini:"default_project"`
	DefaultSubnetSize         int      `ini:"default_subnet_size"`
	HttpTimeout               int      `ini:"http_timeout"`
	EnvoyHost                 string   `ini:"envoy_host"`
	EnvoyPort                 int      `ini:"envoy_port"`
	LicenseValidationInterval int      `ini:"license_validation_interval"`
	UseAVILoadBalancer        bool     `ini:"use_avi_lb"`
	UseNSXLoadBalancer        *bool    `ini:"use_native_loadbalancer"`
	RelaxNSXLBScaleValication bool     `ini:"relax_scale_validation"`
	NSXLBSize                 string   `ini:"service_size"`
	InventoryBatchPeriod      int      `ini:"inventory_batch_period"`
	InventoryBatchSize        int      `ini:"inventory_batch_size"`
	EnableInventory           bool     `ini:"enable_inventory"`
	// VpcWcpEnhance controls StatefulSet pod SubnetPort behavior together with NSX version.
	// When omitted (nil), treated as false; only an explicit true enables the enhancement path.
	VpcWcpEnhance *bool `ini:"vpc_wcp_enhance"`
	// RestoreVif controls whether SubnetPort vif should be restored during restore mode.
	RestoreVif *bool `ini:"restore_vif"`
	// TnIdCheckInterval is the interval in seconds to check TN ID for node.
	TnIdCheckInterval int `ini:"tn_id_check_interval"`
}

type K8sConfig struct {
	BaseLinePolicyType string `ini:"baseline_policy_type"`
	EnableNCPEvent     bool   `ini:"enable_ncp_event"`
	EnableVNetCRD      bool   `ini:"enable_vnet_crd"`
	EnableRestore      bool   `ini:"enable_restore"`
	EnablePromMetrics  bool   `ini:"enable_prometheus_metrics"`
	KubeConfigFile     string `ini:"kubeconfig"`
	// Controlled by FSS
	EnableAntreaNSXInterworking bool `ini:"enable_antrea_nsx_interworking"`
	SupportReusePort            bool `ini:"support_reuse_port"`
	// IPFamily is the raw ip_family value from the [k8s] ini section.
	// Expected values: "IPv4" (default), "IPv6", or "DualStack".
	// Use GetIPAddressType() to obtain the canonical v1alpha1.IPAddressType.
	IPFamily string `ini:"ip_family"`
	// PodV2 controls whether Pod 2.0 (decoupled CR-based) path is enabled.
	// When omitted (nil), treated as false; only an explicit true enables the enhancement path.
	PodV2 *bool `ini:"pod_v2"`
}

// SupportReusePortEnabled reports whether cpVM SubnetPort reuse is enabled by config.
func (k *K8sConfig) SupportReusePortEnabled() bool {
	if k == nil {
		return false
	}
	return k.SupportReusePort
}

// SupportReusePortEnabled reports whether cpVM SubnetPort reuse is enabled by config.
func (operatorConfig *NSXOperatorConfig) SupportReusePortEnabled() bool {
	if operatorConfig == nil || operatorConfig.K8sConfig == nil {
		return false
	}
	return operatorConfig.K8sConfig.SupportReusePortEnabled()
}

// GetIPAddressType parses the raw IPFamily string and returns the canonical
// v1alpha1.IPAddressType value. "IPv4" → IPV4, "IPv6" → IPV6,
// "DualStack" → IPV4IPV6. Empty or unrecognised values default to IPv4.
func (k *K8sConfig) GetIPAddressType() v1alpha1.IPAddressType {
	return ParseIPFamily(k.IPFamily)
}

// ParseIPFamily converts a raw ip_family config value to the canonical
// v1alpha1.IPAddressType constant. Recognised values (case-insensitive):
// "IPv4" / "ipv4", "IPv6" / "ipv6", "DualStack" / "dualstack".
// Empty string and any unrecognised value default to IPv4-only.
func ParseIPFamily(s string) v1alpha1.IPAddressType {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ipv6":
		return v1alpha1.IPAddressTypeIPv6
	case "dualstack":
		return v1alpha1.IPAddressTypeIPv4IPv6
	default:
		return v1alpha1.IPAddressTypeIPv4
	}
}

type VCConfig struct {
	VCEndPoint string `ini:"vc_endpoint"`
	SsoDomain  string `ini:"sso_domain"`
	HttpsPort  int    `ini:"https_port"`
	VCUser     string `ini:"user"`
	VCPassword string `ini:"password"`
	VCCAFile   string `ini:"ca_file"`
}

type HAConfig struct {
	EnableHA *bool `ini:"enable"`
}

type Validate interface {
	validate() error
}

// RegisterFlags registers shared NSX options without parsing the command line.
// Additional binaries can register their own flags before choosing when to parse.
func RegisterFlags(flags *flag.FlagSet) {
	flags.StringVar(&configFilePath, "nsxconfig", nsxOperatorDefaultConf, "NSX Operator configuration file path")
	flags.StringVar(&ProbeAddr, "health-probe-bind-address", ":8384", "The address the probe endpoint binds to.")
	flags.StringVar(&MetricsAddr, "metrics-bind-address", ":8093", "The address the metrics endpoint binds to.")
	flags.IntVar(&LogLevel, "log-level", 0, "Use zap-core log system.")
	flags.IntVar(&WebhookServerPort, "webhook-server-port", defaultWebhookPort, "Port number to expose the controller webhook server")
}

func AddFlags() {
	RegisterFlags(flag.CommandLine)
	flag.Parse()
}

func UpdateConfigFilePath(configFile string) {
	configFilePath = configFile
}

func LoadConfigFromFile() (*NSXOperatorConfig, error) {
	configLog.Infof("Loading NSX Operator configuration file: %s", configFilePath)
	nsxOperatorConfig := NewNSXOpertorConfig()

	cfg := ini.Empty()
	err := ini.ReflectFrom(cfg, nsxOperatorConfig)
	if err != nil {
		return nil, err
	}
	cfg, err = ini.Load(configFilePath)
	if err != nil {
		return nil, err
	}
	err = cfg.Section("DEFAULT").MapTo(nsxOperatorConfig.DefaultConfig)
	if err != nil {
		return nil, err
	}
	err = cfg.Section("coe").MapTo(nsxOperatorConfig.CoeConfig)
	if err != nil {
		return nil, err
	}
	err = cfg.Section("nsx_v3").MapTo(nsxOperatorConfig.NsxConfig)
	if err != nil {
		return nil, err
	}
	err = cfg.Section("k8s").MapTo(nsxOperatorConfig.K8sConfig)
	if err != nil {
		return nil, err
	}
	err = cfg.Section("vc").MapTo(nsxOperatorConfig.VCConfig)
	if err != nil {
		return nil, err
	}
	err = cfg.Section("ha").MapTo(nsxOperatorConfig.HAConfig)
	if err != nil {
		return nil, err
	}

	if err := nsxOperatorConfig.validate(); err != nil {
		return nil, err
	}

	configLog.Infof("Network migration support enabled: %t", nsxOperatorConfig.NetworkMigrationEnabled())
	return nsxOperatorConfig, nil
}

func NewNSXOperatorConfigFromFile() (*NSXOperatorConfig, error) {
	nsxOperatorConfig, err := LoadConfigFromFile()
	if err != nil {
		configLog.Error("Failed to load NSX Operator configuration file: %v", err)
		return nil, err
	}
	return nsxOperatorConfig, nil
}

func NewNSXOpertorConfig() *NSXOperatorConfig {
	defaultNSXOperatorConfig := &NSXOperatorConfig{
		DefaultConfig: &DefaultConfig{},
		CoeConfig:     &CoeConfig{EnableSha: true},
		NsxConfig: &NsxConfig{
			InventoryBatchPeriod: 5,
			InventoryBatchSize:   50,
			TnIdCheckInterval:    300,
		},
		K8sConfig:   &K8sConfig{},
		VCConfig:    &VCConfig{},
		HAConfig:    &HAConfig{},
		configCache: &configCache{},
	}
	return defaultNSXOperatorConfig
}

func (operatorConfig *NSXOperatorConfig) IsAntreaNSXOnly() bool {
	return operatorConfig != nil && operatorConfig.DefaultConfig != nil && operatorConfig.AntreaNSXOnly
}

func (operatorConfig *NSXOperatorConfig) applyAntreaNSXOnly() {
	if !operatorConfig.IsAntreaNSXOnly() {
		return
	}
	if operatorConfig.CoeConfig != nil {
		operatorConfig.CoeConfig.EnableVPCNetwork = false
	}
	if operatorConfig.K8sConfig == nil {
		operatorConfig.K8sConfig = &K8sConfig{}
	}
	operatorConfig.K8sConfig.EnableAntreaNSXInterworking = true
}

func (operatorConfig *NSXOperatorConfig) validate() error {
	operatorConfig.applyAntreaNSXOnly()
	if err := operatorConfig.CoeConfig.validate(); err != nil {
		return err
	}
	if err := operatorConfig.NsxConfig.validate(operatorConfig.CoeConfig.EnableVPCNetwork); err != nil {
		return err
	}
	// TODO, verify if user&pwd, cert, jwt has any of them provided
	return nil
}

// it's not thread safe
func (operatorConfig *NSXOperatorConfig) GetTokenProvider() auth.TokenProvider {
	if operatorConfig.LibMode {
		return operatorConfig.createTokenProvider()
	}
	if tokenProvider == nil {
		operatorConfig.createTokenProvider()
	}
	return tokenProvider
}

func (operatorConfig *NSXOperatorConfig) createTokenProvider() auth.TokenProvider {
	configLog.Info("Try to load VC host CA")
	var vcCaCert []byte
	var err error
	if !operatorConfig.Insecure {
		if operatorConfig.VCCAFile != "" {
			vcCaCert, err = os.ReadFile(operatorConfig.VCCAFile)
		} else {
			vcCaCert, err = os.ReadFile(vcHostCACertPath)
		}
		// If operatorConfig.VCInsecure is false, tls will use the CA to verify the server
		// certificate. If loading CA failed, tls will use the CA on local host
		if err != nil {
			configLog.Info("Fail to load CA cert from file.", " error: ", err)
		}
	}
	var provider auth.TokenProvider
	if err = operatorConfig.VCConfig.validate(); err == nil {
		if operatorConfig.EnvoyPort != 0 {
			provider, _ = jwt.NewTokenProvider(operatorConfig.EnvoyHost, operatorConfig.EnvoyPort, operatorConfig.SsoDomain, operatorConfig.VCUser, operatorConfig.VCPassword, vcCaCert, operatorConfig.Insecure, "http")
		} else {
			provider, _ = jwt.NewTokenProvider(operatorConfig.VCEndPoint, operatorConfig.HttpsPort, operatorConfig.SsoDomain, operatorConfig.VCUser, operatorConfig.VCPassword, vcCaCert, operatorConfig.Insecure, "https")
		}
	} else {
		tokenProvider = nil
		return nil
	}
	tokenProvider = provider
	return provider
}

func (vcConfig *VCConfig) validate() error {
	if len(vcConfig.VCEndPoint) == 0 {
		err := errors.New("invalid field " + "VcEndPoint")
		configLog.Info("Validate VcConfig failed", "VcEndPoint", vcConfig.VCEndPoint)
		return err
	}

	if len(vcConfig.SsoDomain) == 0 {
		err := errors.New("invalid field " + "SsoDomain")
		configLog.Info("Validate VcConfig failed", "SsoDomain", vcConfig.SsoDomain)
		return err
	}

	if vcConfig.HttpsPort == 0 {
		err := errors.New("invalid field " + "HttpsPort")
		configLog.Info("Validate VcConfig failed", "HttpsPort", vcConfig.HttpsPort)
		return err
	}
	// VCPassword, VCUser should be both empty or valid
	if (len(vcConfig.VCPassword) > 0) != (len(vcConfig.VCUser) > 0) {
		err := errors.New("invalid field " + "VCUser, VCPassword")
		if vcConfig.VCUser == "" {
			configLog.Info("Validate VcConfig failed: VCUser is missing")
		} else {
			configLog.Info("Validate VcConfig failed: VCPassword is missing")
		}
		return err
	}
	return nil
}

func removeEmptyItem(source []string) []string {
	target := make([]string, 0)
	for _, value := range source {
		if len(value) == 0 {
			continue
		}
		target = append(target, value)
	}
	return target
}

// CertificateFiles returns the preferred certificate inputs without changing the configuration.
func (nsxConfig *NsxConfig) CertificateFiles() []string {
	sources, _ := nsxConfig.certificateSources()
	return sources
}

func (nsxConfig *NsxConfig) certificateSources() ([]string, string) {
	if len(nsxConfig.LeafCertFile) > 0 {
		return nsxConfig.LeafCertFile, "nsx_leaf_cert_file"
	}
	return nsxConfig.CaFile, "ca_file"
}

func (nsxConfig *NsxConfig) validateCert() error {
	if nsxConfig.Insecure {
		return nil
	}
	nsxConfig.Thumbprint = removeEmptyItem(nsxConfig.Thumbprint)
	nsxConfig.CaFile = removeEmptyItem(nsxConfig.CaFile)
	nsxConfig.LeafCertFile = removeEmptyItem(nsxConfig.LeafCertFile)
	mCount := len(nsxConfig.NsxApiManagers)
	tpCount := len(nsxConfig.Thumbprint)
	ca := nsxConfig.CertificateFiles()
	caCount := len(ca)

	// ca file has high priority than thumbprint
	// ca file(thumbprint) == 1 or equal to manager count
	if caCount == 0 && tpCount == 0 && nsxConfig.NsxApiUser == "" && nsxConfig.NsxApiPassword == "" {
		err := errors.New("no ca file or thumbprint or nsx username/password provided")
		configLog.Error(err, "Validate NsxConfig failed")
		return err
	}
	if nsxConfig.EnvoyPort != 0 && caCount == 0 && tpCount == 0 {
		err := errors.New("no ca file or thumbprint while using envoy mode")
		configLog.Error(err, "Validate NsxConfig failed")
		return err
	}
	if caCount > 0 {
		configLog.Infof("Validate CA file: %d", caCount)
		if caCount > 1 && caCount != mCount {
			err := errors.New("ca or cert file count not match manager count")
			configLog.Error(err, "Validate NsxConfig failed", "cert count", caCount, "manager count", mCount)
			return err
		}
		for _, file := range ca {
			// caFile should be a existed cert filename or raw content of a cert
			if _, err := os.Stat(file); !os.IsNotExist(err) {
				continue
			}
			block, _ := pem.Decode([]byte(file))
			if block == nil || block.Type != "CERTIFICATE" {
				err := fmt.Errorf("ca or cert file does not exist or not a valid cert %s", file)
				configLog.Error(err, "Validate NsxConfig failed")
				return err
			}
			_, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				err := fmt.Errorf("ca or cert file does not exist or not a valid cert %s", file)
				configLog.Error(err, "Validate NsxConfig failed")
				return err
			}
		}
	} else {
		configLog.Infof("Validate thumbprint: %d", tpCount)
		if tpCount > 1 && tpCount != mCount {
			err := errors.New("thumbprint count not match manager count")
			configLog.Error(err, "validate NsxConfig failed", "thumbprint count", tpCount, "manager count", mCount)
			return err
		}
	}
	return nil
}

// VpcWcpEnhanceEnabled reports whether WCP VPC enhancement for StatefulSet pod subnet ports is allowed by config.
// Missing or nil key defaults to false; only an explicit true enables.
func (nsxConfig *NsxConfig) VpcWcpEnhanceEnabled() bool {
	if nsxConfig == nil || nsxConfig.VpcWcpEnhance == nil {
		return false
	}
	return *nsxConfig.VpcWcpEnhance
}

// PodV2Enabled reports whether Pod 2.0 is allowed by config.
// Missing or nil key defaults to false; only an explicit true enables.
func (k8sConfig *K8sConfig) PodV2Enabled() bool {
	if k8sConfig == nil || k8sConfig.PodV2 == nil {
		return false
	}
	return *k8sConfig.PodV2
}

// RestoreVifEnabled reports whether restoring SubnetPort vif is supported by config.
// Missing or nil key defaults to false; only an explicit true enables.
func (nsxConfig *NsxConfig) RestoreVifEnabled() bool {
	if nsxConfig == nil || nsxConfig.RestoreVif == nil {
		return false
	}
	return *nsxConfig.RestoreVif
}

func (nsxConfig *NsxConfig) validate(enableVPC bool) error {
	nsxConfig.NsxApiManagers = removeEmptyItem(nsxConfig.NsxApiManagers)
	mCount := len(nsxConfig.NsxApiManagers)
	if mCount == 0 {
		err := errors.New("invalid field " + "NsxApiManagers")
		configLog.Error(err, "Validate NsxConfig failed", "NsxApiManagers", nsxConfig.NsxApiManagers)
		return err
	}
	if err := nsxConfig.validateCert(); err != nil {
		return err
	}
	return nil
}

func (coeConfig *CoeConfig) validate() error {
	if len(coeConfig.Cluster) == 0 {
		err := errors.New("invalid field " + "Cluster")
		configLog.Error(err, "Validate coeConfig failed")
		return err
	}
	return nil
}

func (nsxConfig *NsxConfig) ValidateConfigFromCmd() error {
	return nsxConfig.validate(true)
}

func (nsxConfig *NsxConfig) GetNSXLBSize() string {
	lbsSize := nsxConfig.NSXLBSize
	if lbsSize == "" {
		lbsSize = model.LBService_SIZE_SMALL
	}
	return lbsSize
}
