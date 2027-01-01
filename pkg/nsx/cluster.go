/* Copyright © 2021 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package nsx

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	policyclient "github.com/vmware/vsphere-automation-sdk-go/runtime/protocol/client"

	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/auth"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/ratelimiter"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

// ClusterHealth indicates cluster status.
type ClusterHealth string

const (
	// RED means all endpoints status are DOWN.
	RED ClusterHealth = "RED"
	// ORANGE means not all endpoints status are UP.
	ORANGE ClusterHealth = "ORANGE"
	// GREEN means endpoints status are UP.
	GREEN ClusterHealth = "GREEN"
)

const (
	EnvoyUrlWithCert       = "http://%s:%d/external-cert/http1/%s"
	EnvoyUrlWithThumbprint = "http://%s:%d/external-tp/http1/%s/%s"
	LicenseAPI             = "api/v1/licenses/licensed-features"
)

const (
	NSXGetDelay              = 2 * time.Second
	GetNsxVersionInterval    = 30 * time.Minute
	defaultConnectionTimeout = 30 * time.Second
)

// Cluster consists of endpoint and provides http.Client used to send http requests.
type Cluster struct {
	config           *Config
	endpoints        []*Endpoint
	transport        *Transport
	client           *http.Client
	noBalancerClient *http.Client
	sync.Mutex
	versionMu          sync.Mutex
	nsxVersion         *NsxVersion
	lastTimeGetVersion time.Time
	// onProductVersionChanged is invoked after a successful HTTP refresh when product_version changes (non-empty old and new, and different).
	onProductVersionChanged func(oldVersion, newVersion string)
}
type NsxVersion struct {
	// Node version will be updated once MP is updated, while the NSX functionality
	// works only after the product version is updated.
	ProductVersion string `json:"product_version"`
}

var (
	jarCache = NewJar()
	log      = logger.Log
	once     sync.Once
)

// NewCluster creates a cluster based on nsx Config.
func NewCluster(config *Config) (*Cluster, error) {
	log.Info("Creating cluster")
	cluster := &Cluster{}
	cluster.config = config
	cluster.nsxVersion = &NsxVersion{}
	cluster.transport = cluster.createTransport(time.Duration(config.ConnIdleTimeout))
	cluster.client = cluster.createHTTPClient(cluster.transport, time.Duration(config.HTTPTimeout))
	cluster.noBalancerClient = cluster.createNoBalancerClient(time.Duration(config.HTTPTimeout), time.Duration(config.ConnIdleTimeout))

	r := ratelimiter.NewRateLimiter(config.APIRateMode)
	eps, err := cluster.createEndpoints(config.APIManagers, cluster.client, cluster.noBalancerClient, r, config.TokenProvider)
	if err != nil {
		log.Error(err, "Failed to create cluster")
		return nil, err
	}

	cluster.endpoints = eps
	cluster.transport.endpoints = eps
	cluster.transport.config = cluster.config
	cluster.loadCAforEnvoy()
	for _, ep := range cluster.endpoints {
		envoyUrl := cluster.CreateServerUrl(ep.Host(), ep.Scheme())
		ep.SetEnvoyUrl(envoyUrl)
	}
	cluster.createAuthSessions()
	for _, ep := range cluster.endpoints {
		ep.setUserPassword(config.Username, config.Password)
		ep.setup()
		if ep.Status() == UP {
			break
		}
	}
	for _, ep := range cluster.endpoints {
		go ep.KeepAlive()
	}

	return cluster, err
}

// Convert colon separated thumbprint to colon-free for envoy sidecar
func thumbprintToUrlPath(thumbprint string) string {
	return strings.ReplaceAll(strings.ToUpper(thumbprint), ":", "")
}

// loadCAforEnvoy should be called after endpoint is created
func (cluster *Cluster) loadCAforEnvoy() {
	if !cluster.UsingEnvoy() {
		return
	}
	for i, caFile := range cluster.config.CAFile {
		cert := util.CertPemBytesToHeader(caFile)
		if cert != "" {
			cluster.endpoints[i].caFile = cert
			log.Info("Load CA for envoy sidecar", "caFile", caFile)
			return
		} else {
			log.Info("Failed to load CA for envoy sidecar", "caFile", caFile)
		}
	}

	for i, thumbprint := range cluster.config.Thumbprint {
		cluster.endpoints[i].Thumbprint = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(thumbprint, ":", "")))
	}
}

func (cluster *Cluster) CreateServerUrl(host string, scheme string) string {
	serverUrl := ""
	if cluster.UsingEnvoy() {
		envoyUrl := ""
		index := strings.Index(host, ":")
		mgrIP := ""
		if index == -1 {
			mgrIP = host + "/443"
		} else {
			mgrIP = strings.ReplaceAll(host, ":", "/")
		}

		cf := cluster.config
		if len(cf.CAFile) > 0 {
			envoyUrl = fmt.Sprintf(EnvoyUrlWithCert, cf.EnvoyHost, cf.EnvoyPort, mgrIP)
		} else if len(cf.Thumbprint) > 0 {
			thumbprint := thumbprintToUrlPath(cf.Thumbprint[0])
			envoyUrl = fmt.Sprintf(
				EnvoyUrlWithThumbprint, cf.EnvoyHost, cf.EnvoyPort, mgrIP, thumbprint)
		}
		serverUrl = envoyUrl
	} else {
		serverUrl = fmt.Sprintf("%s://%s", scheme, host)
	}

	once.Do(func() {
		log.Debug("Create serverUrl", "serverUrl", serverUrl)
	})
	return serverUrl
}

// NewRestConnector creates a RestConnector used for SDK client.
func (cluster *Cluster) NewRestConnector() policyclient.Connector {
	nsxtUrl := cluster.CreateServerUrl(cluster.endpoints[0].Host(), cluster.endpoints[0].Scheme())
	connector := policyclient.NewConnector(nsxtUrl, policyclient.UsingRest(nil), policyclient.WithHttpClient(cluster.client))
	connector.NewExecutionContext()
	return connector
}
func SetAllowOverwriteHeader(req *http.Request) error {
	// Set the header X-Allow-Overwrite to True
	req.Header.Set("X-Allow-Overwrite", "True")
	return nil
}
func (cluster *Cluster) NewRestConnectorAllowOverwrite() policyclient.Connector {
	nsxtUrl := cluster.CreateServerUrl(cluster.endpoints[0].Host(), cluster.endpoints[0].Scheme())
	policyclient.WithRequestProcessors()
	connector := policyclient.NewConnector(nsxtUrl, policyclient.UsingRest(nil), policyclient.WithHttpClient(cluster.client), policyclient.WithRequestProcessors(SetAllowOverwriteHeader))
	connector.NewExecutionContext()
	return connector
}

func (cluster *Cluster) UsingEnvoy() bool {
	return cluster.config.EnvoyPort != 0
}

func (cluster *Cluster) getThumbprint(addr string) string {
	host := addr[:strings.Index(addr, ":")]
	var thumbprint string
	tpCount := len(cluster.config.Thumbprint)
	if tpCount == 1 {
		thumbprint = cluster.config.Thumbprint[0]
	}
	if tpCount > 1 {
		for index, ep := range cluster.endpoints {
			epHost := ep.Host()
			if pos := strings.Index(ep.Host(), ":"); pos > 0 {
				epHost = epHost[:pos]
			}
			if epHost == host {
				thumbprint = cluster.config.Thumbprint[index]
				break
			}
		}
	}
	return thumbprint
}

func (cluster *Cluster) getCaFile(addr string) string {
	host := addr[:strings.Index(addr, ":")]
	var cafile string
	tpCount := len(cluster.config.CAFile)
	if tpCount == 1 {
		cafile = cluster.config.CAFile[0]
	}
	if tpCount > 1 {
		for index, ep := range cluster.endpoints {
			epHost := ep.Host()
			if pos := strings.Index(ep.Host(), ":"); pos > 0 {
				epHost = epHost[:pos]
			}
			if epHost == host {
				cafile = cluster.config.CAFile[index]
				break
			}
		}
	}
	return cafile
}

// getDialTLSContext returns a DialTLSContext callback that selects TLS verification
// settings for each target endpoint. A certificate supplied as a file path or
// inline PEM takes precedence over a thumbprint: GetTLSConfigForCert applies
// IsLeafCert to select CA trust or exact certificate pinning. With no configured
// certificate, the callback verifies the endpoint's thumbprint, or uses system
// root CAs if no thumbprint is configured.
func (cluster *Cluster) getDialTLSContext(timeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { // #nosec G402: ignore insecure options
		var config *tls.Config
		cafile := cluster.getCaFile(addr)
		caCount := len(cluster.config.CAFile)

		if caCount > 0 {
			log.Info("Create Transport", "auth_type", "ca_cert", "ca_file", cafile, "caCount", caCount)
			caCert := []byte(cafile)
			var err error
			if block, _ := pem.Decode(caCert); block == nil {
				caCert, err = os.ReadFile(cafile)
				if err != nil {
					log.Error(err, "Create transport", "read ca file", cafile)
					return nil, err
				}
			}

			config, err = util.GetTLSConfigForCert(caCert, cluster.config.IsLeafCert)
			if err != nil {
				log.Error(err, "Create transport", "get TLS config from cert", cafile)
				return nil, err
			}
		} else {
			thumbprint := cluster.getThumbprint(addr)
			tpCount := len(cluster.config.Thumbprint)

			if tpCount > 0 {
				log.Info("Create Transport", "auth_type", "thumbprint", "tpCount", tpCount)
				// #nosec G402: ignore insecure options
				config = &tls.Config{
					InsecureSkipVerify: true,
					VerifyConnection: func(cs tls.ConnectionState) error {
						if err := util.VerifyNsxCertWithThumbprint(cs.PeerCertificates[0].Raw, thumbprint); err != nil {
							return err
						}
						return nil
					},
				}
			} else {
				log.Info("Create Transport", "auth_type", "system_root_ca", "reason", "Insecure=false but no CA or Thumbprint provided")
				config = &tls.Config{}
			}
		}
		dialer := &tls.Dialer{
			NetDialer: &net.Dialer{Timeout: timeout},
			Config:    config,
		}
		conn, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			log.Error(err, "Failed to do transport connect to", "addr", addr)
			return nil, err

		}
		return conn, nil
	}
}

func (cluster *Cluster) createTransport(idle time.Duration) *Transport {
	log.Info("Cluster envoy mode", "envoy mode", cluster.UsingEnvoy())
	return &Transport{Base: cluster.createHTTPTransport(time.Duration(cluster.config.HTTPTimeout)*time.Second, idle*time.Second)}
}

func (cluster *Cluster) createHTTPClient(tr *Transport, timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: tr,
		Timeout:   timeout * time.Second,
	}
}

func (cluster *Cluster) createNoBalancerClient(timeout, idle time.Duration) *http.Client {
	return &http.Client{
		Transport: cluster.createHTTPTransport(timeout*time.Second, idle*time.Second),
		Timeout:   timeout * time.Second,
	}
}

func (cluster *Cluster) createHTTPTransport(timeout, idle time.Duration) *http.Transport {
	// Transport can keep dialing after the request times out. Bound connection
	// establishment independently, including custom TLS handshakes.
	if timeout <= 0 {
		timeout = defaultConnectionTimeout
	}
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: timeout}).DialContext,
		TLSHandshakeTimeout: timeout,
		IdleConnTimeout:     idle,
	}
	if !cluster.config.Insecure {
		transport.DialTLSContext = cluster.getDialTLSContext(timeout)
	} else {
		// #nosec G402: ignore insecure options
		transport.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true,
		}
	}
	return transport
}

func (cluster *Cluster) createEndpoints(apiManagers []string, client *http.Client, noBClient *http.Client, r ratelimiter.RateLimiter, tokenProvider auth.TokenProvider) ([]*Endpoint, error) {
	eps := make([]*Endpoint, len(apiManagers))
	for i := range eps {
		ep, err := NewEndpoint(apiManagers[i], client, noBClient, r, tokenProvider)
		if err != nil {
			return nil, err
		}
		eps[i] = ep
	}
	return eps, nil
}

func (cluster *Cluster) createAuthSessions() {
	for _, ep := range cluster.endpoints {
		ep.createAuthSession(cluster.config.ClientCertProvider, cluster.config.TokenProvider, cluster.config.Username, cluster.config.Password, jarCache)
	}
}

// Health checks cluster health status.
func (cluster *Cluster) Health() ClusterHealth {
	down := 0
	up := 0
	for _, ep := range cluster.endpoints {
		if ep.Status() == UP {
			up++
		} else {
			down++
		}
	}

	if down == len(cluster.endpoints) {
		return RED
	}
	if up == len(cluster.endpoints) {
		return GREEN
	}
	return ORANGE
}

// SetonProductVersionChanged registers a callback run after GetVersion successfully refreshes
// from NSX and detects a non-empty product_version change. Used to invalidate client-side
// feature caches. Safe to call once during operator init; fn may be nil to clear.
func (cluster *Cluster) SetOnProductVersionChanged(fn func(oldVersion, newVersion string)) {
	cluster.Mutex.Lock()
	defer cluster.Mutex.Unlock()
	cluster.onProductVersionChanged = fn
}

func (cluster *Cluster) GetVersion() (*NsxVersion, error) {
	var onChange func()
	cluster.versionMu.Lock()
	defer func() {
		cluster.versionMu.Unlock()
		if onChange != nil {
			onChange()
		}
	}()
	if cluster.nsxVersion != nil && len(cluster.nsxVersion.ProductVersion) > 0 && time.Since(cluster.lastTimeGetVersion) < GetNsxVersionInterval {
		log.Debug("Get version from cache", "version", cluster.nsxVersion.ProductVersion)
		return cluster.nsxVersion, nil
	}

	oldVersion := ""
	if cluster.nsxVersion != nil {
		oldVersion = cluster.nsxVersion.ProductVersion
	}

	ep := cluster.endpoints[0]
	serverUrl := cluster.CreateServerUrl(cluster.endpoints[0].Host(), cluster.endpoints[0].Scheme())
	req, err := http.NewRequest("GET", fmt.Sprintf("%s/api/v1/node/version", serverUrl), nil)
	if err != nil {
		log.Error(err, "Failed to create HTTP request")
		return nil, err
	}
	log.Debug("Get version", "url", req.URL)
	err = ep.UpdateHttpRequestAuth(req)
	if err != nil {
		log.Error(err, "Failed to keep alive update auth")
		return nil, err
	}
	ep.UpdateCAforEnvoy(req)
	resp, err := ep.noBalancerClient.Do(req)
	if err != nil {
		log.Error(err, "Failed to get NSX version")
		return nil, err
	}
	// Decode into a new snapshot so earlier callers can still read their version.
	version := &NsxVersion{}
	err, _ = util.HandleHTTPResponse(resp, version, true)
	if err == nil {
		cluster.nsxVersion = version
		cluster.lastTimeGetVersion = time.Now()
		newVersion := version.ProductVersion
		if oldVersion != "" && newVersion != "" && oldVersion != newVersion {
			cluster.Mutex.Lock()
			cb := cluster.onProductVersionChanged
			cluster.Mutex.Unlock()
			if cb != nil {
				onChange = func() { cb(oldVersion, newVersion) }
			}
		}
	} else {
		cluster.nsxVersion = &NsxVersion{}
	}
	return cluster.nsxVersion, err
}

// HttpGet sends an http GET request to the cluster, exported for use
func (cluster *Cluster) HttpGet(url string) (map[string]interface{}, error) {
	resp, err := cluster.httpAction(url, "GET")
	if err != nil {
		log.Error(err, "Failed to do HTTP GET operation")
		return nil, err
	}
	respJson := make(map[string]interface{})
	err, _ = util.HandleHTTPResponse(resp, &respJson, true)
	return respJson, err
}

// HttpGetAndDecode sends an http GET request to the cluster and decode the response to result
func (cluster *Cluster) HttpGetAndDecode(url string, result interface{}) error {
	resp, err := cluster.httpAction(url, "GET")
	if err != nil {
		log.Error(err, "Failed to do HTTP GET operation")
		return err
	}
	err, _ = util.HandleHTTPResponse(resp, result, true)
	return err
}

func (cluster *Cluster) httpAction(url, method string, requestBody ...interface{}) (*http.Response, error) {
	ep := cluster.endpoints[0]
	serverUrl := cluster.CreateServerUrl(cluster.endpoints[0].Host(), cluster.endpoints[0].Scheme())
	url = fmt.Sprintf("%s/%s", serverUrl, url)

	var bodyReader io.Reader
	if len(requestBody) > 0 && requestBody[0] != nil {
		// Convert request body to JSON
		requestBodyBytes, err := json.Marshal(requestBody[0])
		if err != nil {
			log.Error(err, "Failed to marshal request body")
			return nil, fmt.Errorf("failed to marshal request body: %v", err)
		}
		bodyReader = bytes.NewBuffer(requestBodyBytes)
	}

	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		log.Error(err, "Failed to create HTTP request")
		return nil, err
	}

	// Set headers for JSON content if we have a request body
	if len(requestBody) > 0 && requestBody[0] != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
	}

	log.Debug(method+" url", "url", req.URL)
	resp, err := ep.client.Do(req)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// HttpDelete sends an http DELETE request to the cluster, exported for use
func (cluster *Cluster) HttpDelete(url string) error {
	_, err := cluster.httpAction(url, "DELETE")
	if err != nil {
		log.Error(err, "Failed to do HTTP DELETE operation")
		return err
	}
	return nil
}

// HttpPost sends an http POST request to the cluster with a JSON body, exported for use
func (cluster *Cluster) HttpPost(url string, requestBody interface{}) (map[string]interface{}, error) {
	resp, err := cluster.httpAction(url, "POST", requestBody)
	if err != nil {
		log.Error(err, "Failed to do HTTP POST operation")
		return nil, err
	}

	respJson := make(map[string]interface{})
	err, _ = util.HandleHTTPResponse(resp, &respJson, true)
	return respJson, err
}

// HttpPostNoResponse sends a POST request when the caller does not need a response body.
func (cluster *Cluster) HttpPostNoResponse(url string, requestBody interface{}) error {
	resp, err := cluster.httpAction(url, "POST", requestBody)
	if err != nil {
		log.Error(err, "Failed to do HTTP POST operation")
		return err
	}
	err, _ = util.HandleHTTPResponse(resp, nil, true)
	return err
}

// HttpPatch sends an http PATCH request to the cluster with a JSON body, exported for use
func (cluster *Cluster) HttpPatch(url string, requestBody interface{}) (map[string]interface{}, error) {
	resp, err := cluster.httpAction(url, "PATCH", requestBody)
	if err != nil {
		log.Error(err, "Failed to do HTTP PATCH operation")
		return nil, err
	}

	respJson := make(map[string]interface{})
	err, _ = util.HandleHTTPResponse(resp, &respJson, true)
	return respJson, err
}

func (nsxVersion *NsxVersion) Validate() error {
	re, _ := regexp.Compile(`^([\d]+).([\d]+).([\d]+)`)
	result := re.Find([]byte(nsxVersion.ProductVersion))
	if len(result) < 1 {
		err := errors.New("error version format")
		log.Error(err, "Failed to check NSX version", "version", nsxVersion.ProductVersion)
		return err
	}

	return nil
}

func (nsxVersion *NsxVersion) featureSupported(feature int) bool {
	var minVersion [3]int64
	validFeature := false
	switch feature {
	case VPC:
		minVersion = nsx411Version
		validFeature = true
	case SecurityPolicy:
		minVersion = nsx320Version
		validFeature = true
	case ServiceAccount:
		minVersion = nsx401Version
		validFeature = true
	case StaticRoute:
		minVersion = nsx401Version
		validFeature = true
	case ServiceAccountRestore:
		minVersion = nsx412Version
		validFeature = true
	case ServiceAccountCertRotation:
		minVersion = nsx413Version
		validFeature = true
	case VPCPreferredDefaultSNATIP:
		minVersion = nsx910Version
		validFeature = true
	case SubnetIPReservation:
		minVersion = nsx910Version
		validFeature = true
	case SubnetMinimalSize8:
		minVersion = nsx910Version
		validFeature = true
	case VTEPLessMode:
		minVersion = nsx910Version
		validFeature = true
	case RestoreVIF:
		minVersion = nsx920Version
		validFeature = true
	case StaticIPReservation:
		minVersion = nsx920Version
		validFeature = true
	case StatefulSetPod:
		minVersion = nsx912Version
		validFeature = true
	case IPv6:
		minVersion = nsx920Version
		validFeature = true
	case SubnetAssociation:
		minVersion = nsx920Version
		validFeature = true
	case NamespaceGroup:
		minVersion = nsx920Version
		validFeature = true
	case SubnetPortSetting, VpcIngressEgressSeparation:
		minVersion = nsx920Version
		validFeature = true
	case DNSRecord, DNSAutoRecord, ServiceAccountMultiTenancy:
		minVersion = nsx920Version
		validFeature = true
	}

	if validFeature {
		// only compared major.minor.patch
		// ProductVersion should have at least three sections
		// each section only have digital value
		buff := strings.Split(nsxVersion.ProductVersion, ".")
		if len(buff) < 3 {
			log.Error(errors.New("invalid version format"), "ProductVersion should have at least three sections", "version", nsxVersion.ProductVersion)
			return false
		}
		sections := make([]int64, len(buff))
		for i, str := range buff {
			val, err := strconv.ParseInt(str, 10, 64)
			if err != nil {
				log.Error(err, "Failed to parse NSX version")
				return false
			}
			sections[i] = val
		}

		for i := 0; i < 3; i++ {
			if sections[i] > minVersion[i] {
				return true
			}
			if sections[i] < minVersion[i] {
				return false
			}
		}
		return true
	}
	return false
}

func (cluster *Cluster) FetchLicense() error {
	resp, err := cluster.httpAction(LicenseAPI, "GET")
	if err != nil {
		log.Error(err, "Failed to get NSX license")
		return err
	}
	nsxLicense := &util.NsxLicense{}
	err, _ = util.HandleHTTPResponse(resp, nsxLicense, true)
	if err != nil {
		return err
	}
	util.UpdateFeatureLicense(nsxLicense)
	return nil
}
