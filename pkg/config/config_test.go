/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestConfig_VCConfig(t *testing.T) {
	vcConfig := &VCConfig{}
	expect := errors.New("invalid field " + "VcEndPoint")
	err := vcConfig.validate()
	assert.Equal(t, err, expect)

	vcConfig.VCEndPoint = "10.0.0.1"
	expect = errors.New("invalid field " + "SsoDomain")
	err = vcConfig.validate()
	assert.Equal(t, err, expect)

	vcConfig.SsoDomain = "vsphere@local"
	expect = errors.New("invalid field " + "HttpsPort")
	err = vcConfig.validate()
	assert.Equal(t, err, expect)

	vcConfig.HttpsPort = 443
	err = vcConfig.validate()
	assert.Equal(t, err, nil)

	vcConfig.VCUser = ""
	vcConfig.VCPassword = "test"
	err = vcConfig.validate()
	assert.NotEqual(t, err, nil)

	vcConfig.VCUser = "test1"
	vcConfig.VCPassword = "test"
	err = vcConfig.validate()
	assert.Equal(t, err, nil)

}

func TestConfig_CoeConfig(t *testing.T) {
	coeConfig := &CoeConfig{}
	expect := errors.New("invalid field " + "Cluster")
	err := coeConfig.validate()
	assert.Equal(t, err, expect)

	coeConfig.Cluster = "10.0.0.1"
	err = coeConfig.validate()
	assert.Equal(t, err, nil)

}

func TestConfig_NsxConfig(t *testing.T) {
	nsxConfig := &NsxConfig{}
	expect := errors.New("invalid field " + "NsxApiManagers")
	err := nsxConfig.validate(false)
	assert.Equal(t, err, expect)

	nsxConfig.NsxApiManagers = []string{"10.0.0.1"}
	expect = errors.New("no ca file or thumbprint or nsx username/password provided")
	err = nsxConfig.validate(false)
	assert.Equal(t, err, expect)

	nsxConfig.Thumbprint = []string{"0a:fc"}
	err = nsxConfig.validate(false)
	assert.Equal(t, err, nil)

	nsxConfig.CaFile = []string{"0a:fc", "ob:fd"}
	expect = errors.New("ca or cert file count not match manager count")
	err = nsxConfig.validate(false)
	assert.Equal(t, err, expect)

	// Insecure == true
	nsxConfig.CaFile = []string{"0a:fc", "ob:fd"}
	nsxConfig.Insecure = true
	err = nsxConfig.validate(false)
	assert.Equal(t, err, nil)

	nsxConfig.CaFile = []string{}
	nsxConfig.Insecure = false
	nsxConfig.Thumbprint = []string{"0a:fc", "ob:fd"}
	expect = errors.New("thumbprint count not match manager count")
	err = nsxConfig.validate(false)
	assert.Equal(t, err, expect)
}

func TestValidateCertPreservesCAWhenLeafIsPreferred(t *testing.T) {
	ca := t.TempDir() + "/ca.pem"
	leaf := t.TempDir() + "/leaf.pem"
	assert.NoError(t, os.WriteFile(ca, []byte("ca"), 0600))
	assert.NoError(t, os.WriteFile(leaf, []byte("leaf"), 0600))
	cfg := &NsxConfig{NsxApiManagers: []string{"manager"}, CaFile: []string{ca}, LeafCertFile: []string{leaf}}
	assert.NoError(t, cfg.ValidateConfigFromCmd())
	assert.Equal(t, []string{ca}, cfg.CaFile)
	assert.Equal(t, []string{leaf}, cfg.CertificateFiles())
	cfg.LeafCertFile = nil
	assert.Equal(t, []string{ca}, cfg.CertificateFiles())
}

func TestConfig_NewNSXOperatorConfigFromFile(t *testing.T) {
	// failed to open ini file
	_, err := NewNSXOperatorConfigFromFile()
	_, ok := err.(*fs.PathError)
	assert.Equal(t, ok, true)

	configFilePath = "../mock/nsxop.ini"
	_, err = NewNSXOperatorConfigFromFile()
	assert.Equal(t, err, nil)

	configFilePath = "../mock/nsxop_err.ini"
	_, err = NewNSXOperatorConfigFromFile()
	assert.NotNil(t, err)
}

func TestConfig_GetTokenProvider(t *testing.T) {
	vcConfig := &VCConfig{}
	vcConfig.VCEndPoint = "127.0.0.1"
	vcConfig.SsoDomain = "vsphere@local"
	vcConfig.HttpsPort = 443
	vcConfig.VCUser = "admin"
	vcConfig.VCPassword = "password"
	nsxConfig := &NSXOperatorConfig{VCConfig: vcConfig, NsxConfig: &NsxConfig{}}
	tokenProvider := nsxConfig.GetTokenProvider()
	assert.NotNil(t, tokenProvider)

	newTokenProvider := nsxConfig.GetTokenProvider()
	assert.Equal(t, tokenProvider, newTokenProvider)

	nsxConfig.LibMode = true
	newTokenProvider = nsxConfig.GetTokenProvider()
	assert.True(t, tokenProvider != newTokenProvider)
}

func TestConfig_GetHA(t *testing.T) {
	configFilePath = "../mock/nsxop.ini"
	cf, err := NewNSXOperatorConfigFromFile()
	assert.Equal(t, err, nil)
	assert.Equal(t, cf.HAEnabled(), true)
}

func TestNSXOperatorConfig_CACache(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	cert := &x509.Certificate{SerialNumber: big.NewInt(1)}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	require.NoError(t, err)
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	path := filepath.Join(t.TempDir(), "manager.pem")
	cfg := NewNSXOpertorConfig()
	cfg.CaFile = []string{string(data), path}
	// A failed first read must not cache a partial bundle.
	initial, err := cfg.CachedCACert()
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "ca_file entry 2")
	require.Empty(t, initial)
	require.NoError(t, os.WriteFile(path, data, 0600))
	want := string(data) + "\n" + string(data) + "\n"
	current, err := cfg.CachedCACert()
	require.NoError(t, err)
	require.Equal(t, want, string(current))

	for _, invalid := range []string{
		"", "invalid", string(data) + "-----BEGIN CERTIFICATE-----",
		"-----BEGIN CERTIFICATE-----\ntruncated\n" + string(data),
		string(data) + "-----BEGIN CERTIFICATE-----\n!\n-----END CERTIFICATE-----\n" + string(data),
	} {
		require.NoError(t, os.WriteFile(path, []byte(invalid), 0600))
		current, err := cfg.CachedCACert()
		require.NoError(t, err)
		require.Equal(t, want, string(current))

		fresh := NewNSXOpertorConfig()
		fresh.CaFile = cfg.CaFile
		partial, err := fresh.CachedCACert()
		require.EqualError(t, err, fmt.Sprintf("invalid NSX certificate bundle in ca_file entry 2 (%q)", path))
		require.Empty(t, partial)
	}
	fresh := NewNSXOpertorConfig()
	fresh.CaFile = cfg.CaFile
	fresh.LeafCertFile = []string{path}
	_, err = fresh.CachedCACert()
	require.EqualError(t, err, fmt.Sprintf("invalid NSX certificate bundle in nsx_leaf_cert_file entry 1 (%q)", path))
	fresh.LeafCertFile = []string{"-----BEGIN CERTIFICATE-----\ntruncated"}
	_, err = fresh.CachedCACert()
	require.EqualError(t, err, "invalid NSX certificate bundle in nsx_leaf_cert_file entry 1 (inline PEM)")
	fresh.LeafCertFile = []string{string(data)}
	bundle, err := fresh.CachedCACert()
	require.NoError(t, err)
	require.Equal(t, string(data)+"\n", string(bundle))
	empty, err := NewNSXOpertorConfig().CachedCACert()
	require.NoError(t, err)
	require.Empty(t, empty)
}

func TestNsxConfig_VpcWcpEnhanceEnabled(t *testing.T) {
	f := false
	tr := true
	assert.False(t, (*NsxConfig)(nil).VpcWcpEnhanceEnabled())
	assert.False(t, (&NsxConfig{}).VpcWcpEnhanceEnabled())
	assert.False(t, (&NsxConfig{VpcWcpEnhance: nil}).VpcWcpEnhanceEnabled())
	assert.True(t, (&NsxConfig{VpcWcpEnhance: &tr}).VpcWcpEnhanceEnabled())
	assert.False(t, (&NsxConfig{VpcWcpEnhance: &f}).VpcWcpEnhanceEnabled())
}

func TestK8sConfig_PodV2Enabled(t *testing.T) {
	f := false
	tr := true
	assert.False(t, (*K8sConfig)(nil).PodV2Enabled())
	assert.False(t, (&K8sConfig{}).PodV2Enabled())
	assert.False(t, (&K8sConfig{PodV2: nil}).PodV2Enabled())
	assert.True(t, (&K8sConfig{PodV2: &tr}).PodV2Enabled())
	assert.False(t, (&K8sConfig{PodV2: &f}).PodV2Enabled())
}

func TestNsxConfig_RestoreVifEnabled(t *testing.T) {
	f := false
	tr := true
	assert.False(t, (*NsxConfig)(nil).RestoreVifEnabled())
	assert.False(t, (&NsxConfig{}).RestoreVifEnabled())
	assert.False(t, (&NsxConfig{RestoreVif: nil}).RestoreVifEnabled())
	assert.True(t, (&NsxConfig{RestoreVif: &tr}).RestoreVifEnabled())
	assert.False(t, (&NsxConfig{RestoreVif: &f}).RestoreVifEnabled())
}

func TestNsxConfig_GetServiceSize(t *testing.T) {
	type fields struct {
		ServiceSize string
	}
	tests := []struct {
		name   string
		fields fields
		want   string
	}{{
		name: "default",
		fields: fields{
			ServiceSize: "",
		},
		want: model.LBService_SIZE_SMALL,
	}, {
		name: "large",
		fields: fields{
			ServiceSize: model.LBService_SIZE_LARGE,
		},
		want: model.LBService_SIZE_LARGE,
	},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nsxConfig := &NsxConfig{
				NSXLBSize: tt.fields.ServiceSize,
			}
			assert.Equalf(t, tt.want, nsxConfig.GetNSXLBSize(), "GetNSXLBSize()")
		})
	}
}

func TestK8sConfig_PodV2Ini(t *testing.T) {
	iniContent := `
[DEFAULT]
[coe]
cluster = k8scl-one
[ha]
[k8s]
pod_v2 = true
[nsx_v3]
nsx_api_managers = 127.0.0.1
nsx_api_password = admin
nsx_api_user = admin
thumbprint = 81:49:DD:B7:E8:79:55:5D:9E:75:A9:FA:A6:7D:CB:EA:A4:CA:12:C6
[vc]
`
	tmpFile, err := os.CreateTemp("", "nsxop_podv2_*.ini")
	assert.NoError(t, err)
	defer os.Remove(tmpFile.Name())
	_, err = tmpFile.WriteString(iniContent)
	assert.NoError(t, err)
	tmpFile.Close()

	oldConfigPath := configFilePath
	defer func() { configFilePath = oldConfigPath }()
	configFilePath = tmpFile.Name()

	cfg, err := NewNSXOperatorConfigFromFile()
	assert.NoError(t, err)
	assert.NotNil(t, cfg.K8sConfig.PodV2)
	assert.True(t, cfg.K8sConfig.PodV2Enabled())
}

func TestK8sConfig_SupportReusePortEnabled(t *testing.T) {
	assert.False(t, (*K8sConfig)(nil).SupportReusePortEnabled())
	assert.False(t, (&K8sConfig{}).SupportReusePortEnabled())
	assert.False(t, (&K8sConfig{SupportReusePort: false}).SupportReusePortEnabled())
	assert.True(t, (&K8sConfig{SupportReusePort: true}).SupportReusePortEnabled())

	assert.False(t, (*NSXOperatorConfig)(nil).SupportReusePortEnabled())
	assert.False(t, (&NSXOperatorConfig{}).SupportReusePortEnabled())
	assert.False(t, (&NSXOperatorConfig{K8sConfig: &K8sConfig{SupportReusePort: false}}).SupportReusePortEnabled())
	assert.True(t, (&NSXOperatorConfig{K8sConfig: &K8sConfig{SupportReusePort: true}}).SupportReusePortEnabled())
}

func TestConfig_AntreaNSXOnly(t *testing.T) {
	var nilCfg *NSXOperatorConfig
	assert.False(t, nilCfg.IsAntreaNSXOnly())
	assert.False(t, (&NSXOperatorConfig{}).IsAntreaNSXOnly())

	cfg := NewNSXOpertorConfig()
	cfg.EnableVPCNetwork = true
	assert.False(t, cfg.IsAntreaNSXOnly())
	cfg.applyAntreaNSXOnly()
	assert.True(t, cfg.EnableVPCNetwork)
	assert.False(t, cfg.EnableAntreaNSXInterworking)

	cfg.AntreaNSXOnly = true
	cfg.applyAntreaNSXOnly()
	assert.True(t, cfg.IsAntreaNSXOnly())
	assert.False(t, cfg.EnableVPCNetwork)
	assert.True(t, cfg.EnableAntreaNSXInterworking)
}

func TestConfig_AntreaNSXOnlyFromConfigFile(t *testing.T) {
	// Only [DEFAULT] holds the standalone flag.
	f1, err := os.CreateTemp("", "nsxop_coe_antrea_*.ini")
	assert.Nil(t, err)
	defer os.Remove(f1.Name())
	_, err = f1.WriteString(`
[DEFAULT]
[coe]
cluster = k8scl-one
antrea_nsx_only = true
[nsx_v3]
nsx_api_managers = 127.0.0.1
nsx_api_user = admin
nsx_api_password = admin
thumbprint = 81:49:DD:B7:E8:79:55:5D:9E:75:A9:FA:A6:7D:CB:EA:A4:CA:12:C6
[vc]
`)
	assert.Nil(t, err)
	f1.Close()

	oldPath := configFilePath
	defer func() { configFilePath = oldPath }()

	configFilePath = f1.Name()
	loadedCfg, err := NewNSXOperatorConfigFromFile()
	assert.Nil(t, err)
	assert.False(t, loadedCfg.IsAntreaNSXOnly())
	assert.False(t, loadedCfg.CoeConfig.EnableVPCNetwork)
	assert.False(t, loadedCfg.K8sConfig.EnableAntreaNSXInterworking)

	// A true flag under [DEFAULT] enables standalone startup.
	f2, err := os.CreateTemp("", "nsxop_default_antrea_*.ini")
	assert.Nil(t, err)
	defer os.Remove(f2.Name())
	_, err = f2.WriteString(`
[DEFAULT]
antrea_nsx_only = true
[coe]
cluster = k8scl-one
enable_vpc_network = true
[k8s]
enable_antrea_nsx_interworking = false
[nsx_v3]
nsx_api_managers = 127.0.0.1
nsx_api_user = admin
nsx_api_password = admin
thumbprint = 81:49:DD:B7:E8:79:55:5D:9E:75:A9:FA:A6:7D:CB:EA:A4:CA:12:C6
[vc]
`)
	assert.Nil(t, err)
	f2.Close()

	configFilePath = f2.Name()
	loadedCfg2, err := NewNSXOperatorConfigFromFile()
	assert.Nil(t, err)
	assert.True(t, loadedCfg2.IsAntreaNSXOnly())
	assert.True(t, loadedCfg2.EnableAntreaNSXInterworking)
	assert.False(t, loadedCfg2.EnableVPCNetwork)
}

func TestVCConfigCredentialValidationDoesNotLogCredentials(t *testing.T) {
	const secret = "synthetic-password-for-log-regression"
	const username = "synthetic-user-for-log-regression"
	tests := []struct {
		name      string
		user      string
		password  string
		wantError bool
		wantLog   string
	}{
		{name: "missing user", password: secret, wantError: true, wantLog: "VCUser is missing"},
		{name: "missing password", user: username, wantError: true, wantLog: "VCPassword is missing"},
		{name: "complete credentials", user: username, password: secret},
		{name: "no credentials"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			original := configLog
			configLog = zap.New(core).Sugar()
			t.Cleanup(func() { configLog = original })

			config := &VCConfig{VCEndPoint: "vc.example", SsoDomain: "example.local", HttpsPort: 443, VCUser: tt.user, VCPassword: tt.password}
			err := config.validate()
			if tt.wantError {
				require.Error(t, err)
				require.Contains(t, logs.All()[0].Message, tt.wantLog)
			} else {
				require.NoError(t, err)
			}
			for _, entry := range logs.All() {
				assert.NotContains(t, entry.Message, secret)
				assert.NotContains(t, entry.Message, username)
				assert.NotContains(t, entry.ContextMap(), secret)
				assert.NotContains(t, entry.ContextMap(), username)
			}
		})
	}
}
