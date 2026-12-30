/* Copyright © 2021 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package nsx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/ratelimiter"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

func TestNewCluster(t *testing.T) {
	result := `{
		"healthy" : true,
		"components_health" : "POLICY:UP, SEARCH:UP, MANAGER:UP, NODE_MGMT:UP, UI:UP"
	  }`
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(result))
	}))
	defer ts.Close()
	index := strings.Index(ts.URL, "//")
	a := ts.URL[index+2:]
	thumbprint := []string{"123"}
	config := NewConfig(a, "admin", "passw0rd", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, thumbprint)
	_, err := NewCluster(config)
	assert.True(t, err == nil, fmt.Sprintf("Created cluster failed %v", err))
}

func TestHttpPostNoResponse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{name: "empty OK", status: http.StatusOK},
		{name: "empty created", status: http.StatusCreated},
		{name: "empty accepted", status: http.StatusAccepted},
		{name: "JSON response", status: http.StatusOK, body: `{"id":"port-1"}`},
		{name: "bad request", status: http.StatusBadRequest, body: `{"error_message":"invalid port"}`, wantErr: true},
		{name: "server error", status: http.StatusInternalServerError, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/policy/api/v1/infra/segments/seg-1/ports/port-1", r.URL.Path)
				assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.JSONEq(t, `{"id":"port-1"}`, string(body))
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()

			cluster := &Cluster{config: &Config{}, endpoints: []*Endpoint{{
				provider: &address{host: strings.TrimPrefix(server.URL, "http://"), scheme: "http"},
				client:   server.Client(),
			}}}
			err := cluster.HttpPostNoResponse("policy/api/v1/infra/segments/seg-1/ports/port-1", json.RawMessage(`{"id":"port-1"}`))
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
	t.Run("connection failure", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		server.Close()
		cluster := &Cluster{config: &Config{}, endpoints: []*Endpoint{{
			provider: &address{host: strings.TrimPrefix(server.URL, "http://"), scheme: "http"},
			client:   server.Client(),
		}}}
		assert.Error(t, cluster.HttpPostNoResponse("policy/api/v1/infra/segments/seg-1/ports/port-1", json.RawMessage(`{"id":"port-1"}`)))
	})
}

func TestCluster_getThumbprint(t *testing.T) {
	// one api server, one thumbprint
	thumbprint := []string{"123"}
	host := "127.0.0.1:443"

	cluster := &Cluster{}
	cluster.config = &Config{}
	cluster.config.Thumbprint = thumbprint
	tb := cluster.getThumbprint(host)
	assert.Equal(t, tb, "123")

	// two api server share one thumbprint
	ep1 := &Endpoint{}
	ep2 := &Endpoint{}
	patch := gomonkey.ApplyMethod(reflect.TypeOf(ep1), "KeepAlive", func(_ *Endpoint) {
	})
	defer patch.Reset()
	cluster.endpoints = []*Endpoint{ep1, ep2}
	cluster.endpoints[0].provider = &address{host: "127.0.0.1:443"}
	cluster.endpoints[1].provider = &address{host: "127.0.0.2:443"}
	tb = cluster.getThumbprint(host)
	assert.Equal(t, tb, "123")

	// two api server, two thumbprint
	thumbprint = []string{"123", "234"}
	cluster.config.Thumbprint = thumbprint
	tb = cluster.getThumbprint("127.0.0.1:443")
	assert.Equal(t, tb, "123")
	tb = cluster.getThumbprint("127.0.0.2:443")
	assert.Equal(t, tb, "234")

	// two api server no port, two thumbprint
	cluster.endpoints[0].provider = &address{host: "127.0.0.1"}
	cluster.endpoints[1].provider = &address{host: "127.0.0.2"}
	tb = cluster.getThumbprint("127.0.0.1:443")
	assert.Equal(t, tb, "123")
	tb = cluster.getThumbprint("127.0.0.2:443")
	assert.Equal(t, tb, "234")
}

func TestCluster_NewRestConnector(t *testing.T) {
	result := `{
		"healthy" : true,
		"components_health" : "POLICY:UP, SEARCH:UP, MANAGER:UP, NODE_MGMT:UP, UI:UP"
	  }`
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(result))
	}))
	defer ts.Close()
	index := strings.Index(ts.URL, "//")
	a := ts.URL[index+2:]
	thumbprint := []string{"123"}
	config := NewConfig(a, "admin", "passw0rd", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, thumbprint)
	c, _ := NewCluster(config)
	con := c.NewRestConnector()
	assert.NotNil(t, con)
}

func TestCluster_createTransport(t *testing.T) {
	result := `{
		"healthy" : true,
		"components_health" : "POLICY:UP, SEARCH:UP, MANAGER:UP, NODE_MGMT:UP, UI:UP"
	  }`
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(result))
	}))
	defer ts.Close()
	index := strings.Index(ts.URL, "//")
	a := ts.URL[index+2:]
	thumbprint := []string{"123"}
	config := NewConfig(a, "admin", "passw0rd", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, thumbprint)
	c, _ := NewCluster(config)
	assert.NotNil(t, c.createTransport(10))
}

func TestCluster_Health(t *testing.T) {
	cluster := &Cluster{}
	addr := &address{host: "10.0.0.1", scheme: "https"}
	addr1 := &address{host: "10.0.0.2", scheme: "https"}
	addr2 := &address{host: "10.0.0.3", scheme: "https"}
	eps := []*Endpoint{{status: DOWN}, {status: DOWN}, {status: DOWN}}
	eps[0].provider = addr
	eps[1].provider = addr1
	eps[2].provider = addr2
	cluster.endpoints = eps
	for _, ep := range cluster.endpoints {
		ep.setStatus(UP)
	}
	health := cluster.Health()
	assert.Equal(t, health, GREEN)

	eps[0].setStatus(DOWN)
	health = cluster.Health()
	assert.Equal(t, health, ORANGE)

	for _, ep := range cluster.endpoints {
		ep.setStatus(DOWN)
	}
	health = cluster.Health()
	assert.Equal(t, health, RED)
}

func TestCluster_enableFeature(t *testing.T) {
	// Test case for enabling feature SecurityPolicy
	nsxVersion := &NsxVersion{}
	nsxVersion.ProductVersion = "3.1.3.3.0.18844962"
	assert.False(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.False(t, nsxVersion.featureSupported(ServiceAccount))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountRestore))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountCertRotation))
	nsxVersion.ProductVersion = "3.2.0.3.0.18844962"
	assert.True(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.False(t, nsxVersion.featureSupported(ServiceAccount))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountRestore))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountCertRotation))
	nsxVersion.ProductVersion = "3.11.0.3.0.18844962"
	assert.True(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.False(t, nsxVersion.featureSupported(ServiceAccount))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountRestore))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountCertRotation))
	nsxVersion.ProductVersion = "4.0.0"
	assert.True(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.False(t, nsxVersion.featureSupported(ServiceAccount))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountRestore))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountCertRotation))
	nsxVersion.ProductVersion = "4.0.1"
	assert.True(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.True(t, nsxVersion.featureSupported(ServiceAccount))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountRestore))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountCertRotation))
	nsxVersion.ProductVersion = "4.1.0"
	assert.True(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.True(t, nsxVersion.featureSupported(ServiceAccount))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountRestore))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountCertRotation))
	nsxVersion.ProductVersion = "4.1.2"
	assert.True(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.True(t, nsxVersion.featureSupported(ServiceAccount))
	assert.True(t, nsxVersion.featureSupported(ServiceAccountRestore))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountCertRotation))
	nsxVersion.ProductVersion = "4.1.3"
	assert.True(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.True(t, nsxVersion.featureSupported(ServiceAccount))
	assert.True(t, nsxVersion.featureSupported(ServiceAccountRestore))
	assert.True(t, nsxVersion.featureSupported(ServiceAccountCertRotation))
	nsxVersion.ProductVersion = "3.2.0"
	assert.True(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.False(t, nsxVersion.featureSupported(ServiceAccount))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountRestore))
	assert.False(t, nsxVersion.featureSupported(ServiceAccountCertRotation))
	nsxVersion.ProductVersion = "4.2.0"
	assert.True(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.True(t, nsxVersion.featureSupported(ServiceAccount))
	assert.True(t, nsxVersion.featureSupported(ServiceAccountRestore))
	assert.True(t, nsxVersion.featureSupported(ServiceAccountCertRotation))
	assert.False(t, nsxVersion.featureSupported(IPv6))
	assert.False(t, nsxVersion.featureSupported(SubnetAssociation))

	nsxVersion.ProductVersion = "9.2.0"
	assert.True(t, nsxVersion.featureSupported(IPv6))
	assert.True(t, nsxVersion.featureSupported(SubnetAssociation))
	assert.True(t, nsxVersion.featureSupported(DNSAutoRecord))
	nsxVersion.ProductVersion = "9.1.99"
	assert.False(t, nsxVersion.featureSupported(DNSAutoRecord))

	// Test case for short version strings (less than 3 segments)
	nsxVersion.ProductVersion = "4.1"
	assert.False(t, nsxVersion.featureSupported(SecurityPolicy))
	assert.False(t, nsxVersion.featureSupported(ServiceAccount))

	nsxVersion.ProductVersion = "4"
	assert.False(t, nsxVersion.featureSupported(SecurityPolicy))

	// Test case for invalid non-integer version
	nsxVersion.ProductVersion = "4.x"
	assert.False(t, nsxVersion.featureSupported(SecurityPolicy))

	// Test case for invalid feature
	feature := 3
	nsxVersion.ProductVersion = "3.1.3.3.0.18844962"
	assert.False(t, nsxVersion.featureSupported(feature))
	nsxVersion.ProductVersion = "3.2.0"
	assert.False(t, nsxVersion.featureSupported(feature))
}

func TestNsxVersion_DNSRecord(t *testing.T) {
	for _, tc := range []struct {
		version   string
		supported bool
	}{
		{"9.1.2", false},
		{"9.2.0", true},
		{"9.2.0.25883044", true},
		{"9.3.0", true},
		{"10.0.0", true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			version := &NsxVersion{ProductVersion: tc.version}
			assert.Equal(t, tc.supported, version.featureSupported(DNSRecord))
		})
	}
}

func TestNsxVersion_92Features(t *testing.T) {
	tests := []struct {
		version   string
		supported bool
	}{
		{version: "4.2.0", supported: false},
		{version: "9.0.0", supported: false},
		{version: "9.1.2", supported: false},
		{version: "9.1.99", supported: false},
		{version: "9.2.0", supported: true},
		{version: "9.2.0.0.12345", supported: true},
		{version: "9.2.1", supported: true},
		{version: "9.3.0", supported: true},
		{version: "10.0.0", supported: true},
		{version: "9.2", supported: false},
		{version: "9.x.0", supported: false},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			version := &NsxVersion{ProductVersion: tt.version}
			assert.Equal(t, tt.supported, version.featureSupported(SubnetPortSetting))
			assert.Equal(t, tt.supported, version.featureSupported(VpcIngressEgressSeparation))
		})
	}
}

func TestNsxVersion_ServiceAccountMultiTenancy(t *testing.T) {
	for _, tc := range []struct {
		version   string
		supported bool
	}{
		{"4.2.0", false},
		{"9.1.2", false},
		{"9.2.0", true},
		{"9.2.0.0.12345", true},
		{"9.3.0", true},
		{"9.2", false},
		{"9.x.0", false},
	} {
		t.Run(tc.version, func(t *testing.T) {
			assert.Equal(t, tc.supported, (&NsxVersion{ProductVersion: tc.version}).featureSupported(ServiceAccountMultiTenancy))
		})
	}
}

func TestCluster_validate(t *testing.T) {
	nsxVersion := &NsxVersion{}
	nsxVersion.ProductVersion = "12"
	expect := errors.New("error version format")
	err := nsxVersion.Validate()
	assert.Equal(t, err, expect)

	nsxVersion.ProductVersion = "12.3"
	err = nsxVersion.Validate()
	assert.Equal(t, err, expect)

	nsxVersion.ProductVersion = "3.2.3.3.0.18844962"
	err = nsxVersion.Validate()
	assert.Equal(t, err, nil)

	nsxVersion.ProductVersion = "3.2.3"
	err = nsxVersion.Validate()
	assert.Equal(t, err, nil)
}

func TestCluster_getVersion(t *testing.T) {
	resVersion := `{
                    "node_version": "3.1.3.3.0.18844962",
                    "product_version": "3.1.3.3.0.18844959"
                    }`
	resHealth := `{
					"healthy" : true,
					"components_health" : "MANAGER:UP, SEARCH:UP, UI:UP, NODE_MGMT:UP"
					}`
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if strings.Contains(r.URL.Path, "reverse-proxy/node/health") {
			w.Write([]byte(resHealth))
		} else {
			w.Write([]byte(resVersion))
		}
	}))
	defer ts.Close()
	thumbprint := []string{"123"}
	index := strings.Index(ts.URL, "//")
	a := ts.URL[index+2:]
	config := NewConfig(a, "admin", "passw0rd", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, thumbprint)
	cluster, _ := NewCluster(config)
	nsxVersion, err := cluster.GetVersion()
	assert.Equal(t, err, nil)
	assert.Equal(t, nsxVersion.ProductVersion, "3.1.3.3.0.18844959")
}

func TestCluster_GetVersion_invokesOnProductVersionChangedWhenProductVersionChanges(t *testing.T) {
	var (
		callbackCalls int
		gotOld        string
		gotNew        string
	)
	versionCalls := 0
	resHealth := `{
					"healthy" : true,
					"components_health" : "MANAGER:UP, SEARCH:UP, UI:UP, NODE_MGMT:UP"
					}`
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if strings.Contains(r.URL.Path, "reverse-proxy/node/health") {
			w.Write([]byte(resHealth))
			return
		}
		if strings.Contains(r.URL.Path, "/api/v1/node/version") {
			versionCalls++
			var body string
			if versionCalls == 1 {
				body = `{"node_version":"9.1.0.0.0.10000000","product_version":"9.1.0.0200.25524170"}`
			} else {
				body = `{"node_version":"9.2.0.0.0.20000000","product_version":"9.2.0.0.25588556"}`
			}
			_, _ = w.Write([]byte(body))
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer ts.Close()
	thumbprint := []string{"123"}
	index := strings.Index(ts.URL, "//")
	a := ts.URL[index+2:]
	config := NewConfig(a, "admin", "passw0rd", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, thumbprint)
	cluster, err := NewCluster(config)
	assert.NoError(t, err)

	cluster.SetOnProductVersionChanged(func(oldV, newV string) {
		callbackCalls++
		gotOld, gotNew = oldV, newV
	})

	ver1, err := cluster.GetVersion()
	assert.NoError(t, err)
	assert.Equal(t, "9.1.0.0200.25524170", ver1.ProductVersion)
	assert.Equal(t, 0, callbackCalls, "first successful fetch has no prior product_version, callback must not run")

	cluster.lastTimeGetVersion = time.Now().Add(-40 * time.Minute)
	ver2, err := cluster.GetVersion()
	assert.NoError(t, err)
	assert.Equal(t, "9.2.0.0.25588556", ver2.ProductVersion)
	assert.Equal(t, 1, callbackCalls)
	assert.Equal(t, "9.1.0.0200.25524170", gotOld)
	assert.Equal(t, "9.2.0.0.25588556", gotNew)
}

func TestCluster_GetVersion_noOnProductVersionChangedWhenVersionUnchanged(t *testing.T) {
	var callbackCalls int
	versionCalls := 0
	resHealth := `{
					"healthy" : true,
					"components_health" : "MANAGER:UP, SEARCH:UP, UI:UP, NODE_MGMT:UP"
					}`
	const sameVersion = `{"node_version":"9.1.0.0.0.10000000","product_version":"9.1.0"}`
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if strings.Contains(r.URL.Path, "reverse-proxy/node/health") {
			w.Write([]byte(resHealth))
			return
		}
		if strings.Contains(r.URL.Path, "/api/v1/node/version") {
			versionCalls++
			_, _ = w.Write([]byte(sameVersion))
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer ts.Close()
	thumbprint := []string{"123"}
	index := strings.Index(ts.URL, "//")
	a := ts.URL[index+2:]
	config := NewConfig(a, "admin", "passw0rd", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, thumbprint)
	cluster, err := NewCluster(config)
	assert.NoError(t, err)

	cluster.SetOnProductVersionChanged(func(_, _ string) {
		callbackCalls++
	})

	_, err = cluster.GetVersion()
	assert.NoError(t, err)
	cluster.lastTimeGetVersion = time.Now().Add(-40 * time.Minute)
	_, err = cluster.GetVersion()
	assert.NoError(t, err)
	assert.Equal(t, 0, callbackCalls)
}

func TestCluster_GetVersion_noPanicWhenOnProductVersionChangedNil(t *testing.T) {
	versionCalls := 0
	resHealth := `{
					"healthy" : true,
					"components_health" : "MANAGER:UP, SEARCH:UP, UI:UP, NODE_MGMT:UP"
					}`
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if strings.Contains(r.URL.Path, "reverse-proxy/node/health") {
			w.Write([]byte(resHealth))
			return
		}
		if strings.Contains(r.URL.Path, "/api/v1/node/version") {
			versionCalls++
			if versionCalls == 1 {
				_, _ = w.Write([]byte(`{"node_version":"4.1.0.0.0.1","product_version":"4.1.0"}`))
			} else {
				_, _ = w.Write([]byte(`{"node_version":"4.1.1.0.0.1","product_version":"4.1.1"}`))
			}
			return
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer ts.Close()
	thumbprint := []string{"123"}
	index := strings.Index(ts.URL, "//")
	a := ts.URL[index+2:]
	config := NewConfig(a, "admin", "passw0rd", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, thumbprint)
	cluster, err := NewCluster(config)
	assert.NoError(t, err)

	cluster.SetOnProductVersionChanged(nil)
	_, err = cluster.GetVersion()
	assert.NoError(t, err)
	cluster.lastTimeGetVersion = time.Now().Add(-40 * time.Minute)
	_, err = cluster.GetVersion()
	assert.NoError(t, err)
}

func TestCluster_CreateServerUrl(t *testing.T) {
	type fields struct {
		config           *Config
		endpoints        []*Endpoint
		transport        *Transport
		client           *http.Client
		noBalancerClient *http.Client
	}
	type args struct {
		host   string
		scheme string
	}
	tests := []struct {
		name   string
		fields fields
		args   args
		want   string
	}{
		{
			name: "envoy, with thumbprint",
			fields: fields{
				config: &Config{
					Thumbprint: []string{"123"},
					EnvoyPort:  1080,
					EnvoyHost:  "localhost",
				},
			},
			want: "http://localhost:1080/external-tp/http1/domain-c9/443/123",
			args: args{
				host:   "domain-c9",
				scheme: "https",
			},
		},
		{
			name: "envoy, with ca",
			fields: fields{
				config: &Config{
					CAFile:     []string{"./ca.cert"},
					EnvoyPort:  1080,
					EnvoyHost:  "localhost",
					Thumbprint: []string{},
				},
			},
			want: "http://localhost:1080/external-cert/http1/domain-c9/443",
			args: args{
				host:   "domain-c9",
				scheme: "https",
			},
		},
		{
			name: "envoy, no ca, thumbprint",
			fields: fields{
				config: &Config{
					EnvoyPort: 1080,
					EnvoyHost: "localhost",
				},
			},
			want: "",
			args: args{
				host:   "domain-c9",
				scheme: "https",
			},
		},
		{
			name: "not envoy",
			fields: fields{
				config: &Config{
					EnvoyPort: 0,
				},
			},
			want: "https://domain-c9",
			args: args{
				host:   "domain-c9",
				scheme: "https",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &Cluster{
				config:           tt.fields.config,
				endpoints:        tt.fields.endpoints,
				transport:        tt.fields.transport,
				client:           tt.fields.client,
				noBalancerClient: tt.fields.noBalancerClient,
				Mutex:            sync.Mutex{},
			}
			if got := cluster.CreateServerUrl(tt.args.host, tt.args.scheme); got != tt.want {
				t.Errorf("Cluster.CreateServerUrl() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFetchLicense(t *testing.T) {
	address := address{
		host:   "1.2.3.4",
		scheme: "https",
	}
	// Success case
	cluster := &Cluster{endpoints: []*Endpoint{{
		provider: &address,
	}}}
	cluster.config = &Config{EnvoyPort: 0}

	// Request creation failure
	patch := gomonkey.ApplyFunc(http.NewRequest,
		func(method, url string, body io.Reader) (*http.Request, error) {
			return nil, errors.New("request error")
		})
	err := cluster.FetchLicense()
	assert.Error(t, err)
	patch.Reset()

	// HTTP error
	patch = gomonkey.ApplyFunc((*http.Client).Do,
		func(client *http.Client, req *http.Request) (*http.Response, error) {
			return nil, errors.New("http error")
		})

	err = cluster.FetchLicense()
	assert.Error(t, err)
	patch.Reset()

	// normal case
	patch = gomonkey.ApplyFunc((*http.Client).Do,
		func(client *http.Client, req *http.Request) (*http.Response, error) {
			res := &nsxutil.NsxLicense{
				Results: []struct {
					FeatureName string `json:"feature_name"`
					IsLicensed  bool   `json:"is_licensed"`
				}{{
					FeatureName: "CONTAINER",
					IsLicensed:  true,
				},
					{
						FeatureName: "DFW",
						IsLicensed:  true,
					},
				},
				ResultCount: 2,
			}

			jsonBytes, _ := json.Marshal(res)

			return &http.Response{
				StatusCode: 200,
				Body:       io.NopCloser(bytes.NewReader(jsonBytes)),
				Header: http.Header{
					"Content-Type": []string{"application/json"},
				},
				Request: req,
			}, nil
		})
	defer patch.Reset()
	err = cluster.FetchLicense()
	assert.Nil(t, err)

}
func TestCluster_getDialTLSContext(t *testing.T) {
	cluster := &Cluster{
		config: &Config{},
	}

	// Test 1: CA file provided
	cluster.config.CAFile = []string{"/tmp/dummy.crt"}
	dialFunc := cluster.getDialTLSContext(time.Second)
	assert.NotNil(t, dialFunc)

	// Test 2: Thumbprint provided
	cluster.config.CAFile = nil
	cluster.config.Thumbprint = []string{"12:34:56"}
	dialFunc = cluster.getDialTLSContext(time.Second)
	assert.NotNil(t, dialFunc)

	// Test 3: Neither CA nor Thumbprint provided (Insecure=false)
	cluster.config.CAFile = nil
	cluster.config.Thumbprint = nil
	dialFunc = cluster.getDialTLSContext(time.Second)
	assert.NotNil(t, dialFunc)
}

func TestClusterDialTLSContextTimeoutCoversTLSHandshake(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()

	accepted := make(chan net.Conn, 1)
	closed := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		accepted <- conn
		// Read the ClientHello but never send a ServerHello.
		_, _ = io.Copy(io.Discard, conn)
		close(closed)
	}()

	cluster := &Cluster{config: &Config{}}
	const timeout = 200 * time.Millisecond
	conn, err := cluster.getDialTLSContext(timeout)(context.Background(), "tcp", listener.Addr().String())
	if conn != nil {
		_ = conn.Close()
	}
	var timeoutErr net.Error
	require.ErrorAs(t, err, &timeoutErr)
	require.True(t, timeoutErr.Timeout(), "TLS handshake should fail on the dialer timeout: %v", err)

	select {
	case conn := <-accepted:
		defer conn.Close()
	case <-time.After(time.Second):
		t.Fatal("TLS dial did not reach the stalled peer")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("TLS timeout left the connection open")
	}
}

func TestClusterTLSContextCancellationClosesConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	closed := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		accepted <- conn
		_, _ = io.Copy(io.Discard, conn)
		close(closed)
	}()

	cluster := &Cluster{config: &Config{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		conn, err := cluster.getDialTLSContext(time.Second)(ctx, "tcp", listener.Addr().String())
		if conn != nil {
			_ = conn.Close()
		}
		done <- err
	}()
	select {
	case conn := <-accepted:
		defer conn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("TLS dial did not reach the peer")
	}
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("TLS dial did not honor context cancellation")
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("canceled TLS dial left its socket open")
	}
}

func TestClusterConnectionDeadlineDoesNotLimitResponseBody(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		// Stay open longer than the connection deadline after completing TLS.
		timer := time.NewTimer(200 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			_, _ = io.WriteString(w, "healthy")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	for _, insecure := range []bool{false, true} {
		t.Run(fmt.Sprintf("insecure=%t", insecure), func(t *testing.T) {
			cluster := &Cluster{config: &Config{
				Insecure:   insecure,
				Thumbprint: []string{fmt.Sprintf("%x", sha256.Sum256(server.Certificate().Raw))},
			}}
			client := &http.Client{
				Transport: cluster.createHTTPTransport(100*time.Millisecond, time.Second),
				Timeout:   2 * time.Second,
			}
			defer client.CloseIdleConnections()
			resp, err := client.Get(server.URL)
			require.NoError(t, err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, "healthy", string(body))
		})
	}
}
