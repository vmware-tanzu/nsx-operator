package e2e

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v12 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

const (
	testInfraNetworkConfigName = "system"

	infraVPCNamespace       = "kube-system"
	sharedInfraVPCNamespace = "kube-public"

	customizedPrivateCIDR1 = "172.29.0.0/16"
	customizedPrivateCIDR2 = "172.39.0.0/16"
	customizedPrivateCIDR3 = "172.39.0.0/16"
)

var testCustomizedNetworkConfigName = "selfdefinedconfig-" + getRandomString()

var e2eNetworkInfoNamespace = fmt.Sprintf("customized-ns-%s", getRandomString())
var e2eNetworkInfoNamespaceShare0 = fmt.Sprintf("shared-vpc-ns-0-%s", getRandomString())
var e2eNetworkInfoNamespaceShare1 = fmt.Sprintf("shared-vpc-ns-1-%s", getRandomString())

func TestNetworkInfo(t *testing.T) {
	TrackTest(t)
	StartParallel(t)

	// ParallelTests: These tests use independent resources and can run concurrently
	RunSubtest(t, "ParallelTests", func(t *testing.T) {
		RunSubtest(t, "testInfraNetworkInfo", func(t *testing.T) {
			StartParallel(t)
			testInfraNetworkInfo(t)
		})
		RunSubtest(t, "testDefaultNetworkInfo", func(t *testing.T) {
			StartParallel(t)
			testDefaultNetworkInfo(t)
		})
		RunSubtest(t, "testLBBackendIPsPopulated", func(t *testing.T) {
			StartParallel(t)
			testLBBackendIPsPopulated(t)
		})
		RunSubtest(t, "testDualStackLBBackendIPs", func(t *testing.T) {
			StartParallel(t)
			testDualStackLBBackendIPs(t)
		})
		RunSubtest(t, "testLBBackendIPsIdempotent", func(t *testing.T) {
			StartParallel(t)
			testLBBackendIPsIdempotent(t)
		})
	})

	// SequentialTests: These tests share testCustomizedNetworkConfigName (VPCNetworkConfiguration)
	// and MUST run sequentially to avoid race conditions
	RunSubtest(t, "SequentialTests", func(t *testing.T) {

		customizeNetworkconfig := &v1alpha1.VPCNetworkConfiguration{
			ObjectMeta: v1.ObjectMeta{Name: testCustomizedNetworkConfigName},
			Spec: v1alpha1.VPCNetworkConfigurationSpec{
				DefaultSubnetSize: 32,
				NSXProject:        "/orgs/default/projects/project-quality",
				PrivateIPs:        []string{"172.29.0.0/16", "172.39.0.0/16"},
				VPCConnectivityProfile: fmt.Sprintf("/orgs/default/projects/project-quality/vpc-connectivity-profiles/%s",
					defaultVPCProfile),
			},
		}
		err := createOwnedVPCNetworkConfiguration(customizeNetworkconfig)
		require.NoError(t, err)

		registerE2EResourceCleanup(t, func() {
			cleanupOK := true
			for _, namespace := range []string{e2eNetworkInfoNamespace, e2eNetworkInfoNamespaceShare0, e2eNetworkInfoNamespaceShare1} {
				namespaceRegistry.Lock()
				_, tracked := namespaceRegistry.k8s[namespace]
				namespaceRegistry.Unlock()
				if !tracked {
					continue
				}
				if err := testData.deleteNamespace(namespace); err != nil {
					t.Errorf("delete Kubernetes namespace %q: %v", namespace, err)
					cleanupOK = false
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			namespaces, listErr := testData.clientset.CoreV1().Namespaces().List(ctx, v1.ListOptions{})
			cancel()
			if listErr != nil {
				t.Errorf("check namespaces referencing VPCNetworkConfiguration %q: %v", testCustomizedNetworkConfigName, listErr)
				cleanupOK = false
			} else {
				for _, namespace := range namespaces.Items {
					if namespace.Annotations[common.AnnotationVPCNetworkConfig] == testCustomizedNetworkConfigName {
						t.Errorf("retain VPCNetworkConfiguration %q: namespace %q still references it", testCustomizedNetworkConfigName, namespace.Name)
						cleanupOK = false
					}
				}
			}
			if cleanupOK {
				if err := deleteVPCNetworkConfiguration(testCustomizedNetworkConfigName); err != nil {
					t.Errorf("delete VPCNetworkConfiguration %q: %v", testCustomizedNetworkConfigName, err)
				}
			}
		})
		RunSubtest(t, "testCustomizedNetworkInfo", func(t *testing.T) {
			testCustomizedNetworkInfo(t)
		})
		RunSubtest(t, "testSharedNSXVPC", func(t *testing.T) {
			testSharedNSXVPC(t)
		})
		RunSubtest(t, "testUpdateVPCNetworkconfigNetworkInfo", func(t *testing.T) {
			testUpdateVPCNetworkconfigNetworkInfo(t)
		})
	})
}

// Test Customized NetworkInfo
func testCustomizedNetworkInfo(t *testing.T) {
	ns := e2eNetworkInfoNamespace
	namespace := &v12.Namespace{
		ObjectMeta: v1.ObjectMeta{
			Name: ns,
			Annotations: map[string]string{
				common.AnnotationVPCNetworkConfig: testCustomizedNetworkConfigName,
			},
		},
	}
	require.NoError(t, testData.createK8sNamespace(namespace))
	registerE2EResourceCleanup(t, func() {
		if err := testData.deleteNamespace(ns); err != nil {
			t.Errorf("delete Kubernetes namespace %q: %v", ns, err)
		}
	})

	// For networkinfo CR, its CR name is the same as namespace
	assureNetworkInfo(t, ns, ns)
	assureNamespace(t, ns)

	vpcPath := getVPCPathFromVPCNetworkConfiguration(t, testCustomizedNetworkConfigName)
	require.NoError(t, testData.waitForResourceExistByPath(vpcPath, true))

	// Delete namespace and wait for VPC to be cleaned up from VPCNetworkConfiguration status
	// This is important because the next test (testSharedNSXVPC) uses the same VPCNetworkConfiguration
	require.NoError(t, testData.deleteNamespace(ns))
	assureNetworkInfoDeleted(t, ns)
	// Wait for VPC to be deleted from NSX and VPCNetworkConfiguration status to be cleared
	require.NoError(t, testData.waitForResourceExistByPath(vpcPath, false))
	assureVPCNetworkConfigurationStatusEmpty(t, testCustomizedNetworkConfigName)
}

// Test Infra NetworkInfo
func testInfraNetworkInfo(t *testing.T) {
	// Check namespace cr existence
	assureNamespace(t, infraVPCNamespace)

	// Check networkinfo cr existence
	networkInfo := assureNetworkInfo(t, infraVPCNamespace, infraVPCNamespace)
	require.NotNil(t, networkInfo)

	vpcPath := getVPCPathFromVPCNetworkConfiguration(t, testInfraNetworkConfigName)
	require.NoError(t, testData.waitForResourceExistByPath(vpcPath, true))

	// kube-public namespace should have its own NetworkInfo CR
	// Check networkinfo cr existence
	assureNetworkInfo(t, sharedInfraVPCNamespace, sharedInfraVPCNamespace)
}

// Test Default NetworkInfo
func testDefaultNetworkInfo(t *testing.T) {
	// If no annotation on namespace, then NetworkInfo will use default network config to create vpc under each ns
	ns := fmt.Sprintf("networkinfo-default-%s", getRandomString())
	setupTest(t, ns)
	defer deferE2EResourceCleanup(t, func() {
		teardownTest(t, ns)
	})

	// Check namespace cr existence
	assureNamespace(t, ns)

	// Check networkinfo cr existence
	assureNetworkInfo(t, ns, ns)

	// TODO: for default network config, it maybe shared by multiple ns, and the vpc[0] may not be its VPC
	// in WCP scenario, there will be no shared network config, skip this part, leave for future if we need to
	// support non-WCP scenarios.
	// vpcPath, _ := testData.getCRPropertiesByJson(
	//      defaultTimeout, networkConfigCRType, TestDefaultNetworkConfigName, "", ".status.vpcs[0].vpcPath")
	// err := testData.waitForResourceExistByPath(vpcPath, true)
	// assert.NoError(t, err)

	// delete namespace and check all resources are deleted
	// normally, when deleting ns, if using shared vpc, then no vpc will be deleted
	// if using normal vpc, in ns deletion, the networkconfig CR will also be deleted, so there is no
	// need to check vpcPath deletion on network config CR anymore
	require.NoError(t, testData.deleteNamespace(ns))
	assureNetworkInfoDeleted(t, ns)
}

// ns1 share vpc with ns, each ns should have its own NetworkInfo
// delete ns1, vpc should not be deleted
func testSharedNSXVPC(t *testing.T) {
	ns := e2eNetworkInfoNamespaceShare0
	ns1 := e2eNetworkInfoNamespaceShare1

	namespace := &v12.Namespace{
		ObjectMeta: v1.ObjectMeta{
			Name: ns,
			Annotations: map[string]string{
				common.AnnotationVPCNetworkConfig: testCustomizedNetworkConfigName,
			},
		},
	}
	require.NoError(t, testData.createK8sNamespace(namespace))
	registerE2EResourceCleanup(t, func() {
		if err := testData.deleteNamespace(ns); err != nil {
			t.Errorf("delete namespace %q: %v", ns, err)
		}
	})

	namespace1 := &v12.Namespace{
		ObjectMeta: v1.ObjectMeta{
			Name: ns1,
			Annotations: map[string]string{
				common.AnnotationVPCNetworkConfig:   testCustomizedNetworkConfigName,
				common.AnnotationSharedVPCNamespace: ns,
			},
		},
	}
	require.NoError(t, testData.createK8sNamespace(namespace1))
	registerE2EResourceCleanup(t, func() {
		if err := testData.deleteNamespace(ns1); err != nil {
			t.Errorf("delete namespace %q: %v", ns1, err)
		}
	})

	// Check namespace cr existence
	assureNamespace(t, ns)
	assureNamespace(t, ns1)

	// Check networkinfo cr existence
	assureNetworkInfo(t, ns, ns)
	assureNetworkInfo(t, ns1, ns1)

	vpcPath := getVPCPathFromVPCNetworkConfiguration(t, testCustomizedNetworkConfigName)

	// delete ns1 and check vpc not deleted
	require.NoError(t, testData.deleteNamespace(ns1))
	assureNetworkInfoDeleted(t, ns1)
	require.NoError(t, testData.waitForResourceExistByPath(vpcPath, true))
}

// update vpcnetworkconfig, and check vpc is updated
func testUpdateVPCNetworkconfigNetworkInfo(t *testing.T) {
	ns := fmt.Sprintf("update-ns-%s", getRandomString())

	// Create the namespace with the required annotation using the clientset
	namespace := &v12.Namespace{
		ObjectMeta: v1.ObjectMeta{
			Name: ns,
			Annotations: map[string]string{
				common.AnnotationVPCNetworkConfig: testCustomizedNetworkConfigName,
			},
		},
	}
	require.NoError(t, testData.createK8sNamespace(namespace))
	registerE2EResourceCleanup(t, func() {
		if err := testData.deleteNamespace(ns); err != nil {
			t.Errorf("delete namespace %q: %v", ns, err)
		}
	})

	// Check namespace cr existence
	assureNamespace(t, ns)

	// Check networkinfo cr existence
	networkInfo := assureNetworkInfo(t, ns, ns)
	require.NotNil(t, networkInfo)

	networkInfoNew := getNetworkInfoWithCondition(t, ns, networkInfo.Name, func(networkInfo *v1alpha1.NetworkInfo) (bool, error) {
		if len(networkInfo.VPCs) > 0 && len(networkInfo.VPCs[0].PrivateIPs) > 0 {
			return true, nil
		}
		return false, nil
	})
	privateIPs := networkInfoNew.VPCs[0].PrivateIPs
	assert.Contains(t, privateIPs, customizedPrivateCIDR1, "privateIPs %s should contain %s", privateIPs, customizedPrivateCIDR1)
	assert.Contains(t, privateIPs, customizedPrivateCIDR2, "privateIPs %s should contain %s", privateIPs, customizedPrivateCIDR1)

	customizeNetworkconfig, err := testData.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Get(context.TODO(), testCustomizedNetworkConfigName, v1.GetOptions{})
	require.NoError(t, err)
	customizeNetworkconfig.Spec.PrivateIPs = append(customizeNetworkconfig.Spec.PrivateIPs, "172.49.0.0/16")
	_, err = testData.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Update(context.TODO(), customizeNetworkconfig, v1.UpdateOptions{})
	require.NoError(t, err)

	networkInfoNew = getNetworkInfoWithCondition(t, ns, networkInfo.Name, func(networkInfo *v1alpha1.NetworkInfo) (bool, error) {
		if len(networkInfo.VPCs) > 0 && len(networkInfo.VPCs[0].PrivateIPs) > 0 {
			return true, nil
		}
		return false, nil
	})
	privateIPs = networkInfoNew.VPCs[0].PrivateIPs
	assert.Contains(t, privateIPs, customizedPrivateCIDR3, "privateIPs %s should contain %s", privateIPs, customizedPrivateCIDR3)
}

func assureNetworkInfo(t *testing.T, ns, networkInfoName string) (res *v1alpha1.NetworkInfo) {
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer deadlineCancel()
	err := wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		res, err = testData.crdClientset.CrdV1alpha1().NetworkInfos(ns).Get(ctx, networkInfoName, v1.GetOptions{})
		log.Trace("Get NetworkInfos", "res", res, "Namespace", ns, "Name", networkInfoName)
		if err != nil {
			if errors.IsNotFound(err) {
				return false, nil
			}
			return false, fmt.Errorf("error when waiting for %s", networkInfoName)
		}
		return true, nil
	})
	require.NoError(t, err)
	return
}

func assureNetworkInfoDeleted(t *testing.T, ns string) {
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer deadlineCancel()
	err := wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		err = testData.crdClientset.CrdV1alpha1().NetworkInfos(ns).Delete(ctx, ns, v1.DeleteOptions{})
		if err != nil {
			if errors.IsNotFound(err) {
				return true, nil
			}
			return false, fmt.Errorf("error when deleting Namespace %s", ns)
		}
		_, err = testData.crdClientset.CrdV1alpha1().NetworkInfos(ns).Get(ctx, ns, v1.GetOptions{})
		log.Trace("Deleting NetworkInfos", "Namespace", ns, "Name", ns)
		if err != nil {
			if errors.IsNotFound(err) {
				return true, nil
			}
			return false, fmt.Errorf("error when waiting for %s", ns)
		}
		return false, nil
	})
	require.NoError(t, err)
}

func assureNamespace(t *testing.T, ns string) (res *v12.Namespace) {
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer deadlineCancel()
	err := wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		res, err = testData.clientset.CoreV1().Namespaces().Get(ctx, ns, v1.GetOptions{})
		log.Trace("Get Namespaces", "Name", ns)
		if err != nil {
			if errors.IsNotFound(err) {
				return false, nil
			}
			return false, fmt.Errorf("error when waiting for Namespaces %s", ns)
		}
		return true, nil
	})
	require.NoError(t, err)
	return res
}

func getNetworkInfoWithCondition(t *testing.T, ns, networkInfoName string, condition func(networkInfo *v1alpha1.NetworkInfo) (bool, error)) (networkInfo *v1alpha1.NetworkInfo) {
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer deadlineCancel()
	err := wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		networkInfo, err = testData.crdClientset.CrdV1alpha1().NetworkInfos(ns).Get(ctx, networkInfoName, v1.GetOptions{})
		if err != nil {
			log.Trace("Check networkinfo status", "error", err)
			if errors.IsNotFound(err) {
				return false, nil
			}
			return false, fmt.Errorf("error when waiting for vpcnetworkinfo status: %s", networkInfoName)
		}
		return condition(networkInfo)
	})
	require.NoError(t, err)
	return networkInfo
}

func getVPCPathFromVPCNetworkConfiguration(t *testing.T, ncName string) (vpcPath string) {
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer deadlineCancel()
	var lastErr error
	err := wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		resp, err := testData.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Get(ctx, ncName, v1.GetOptions{})
		if err != nil {
			lastErr = err
			log.Trace("Check VPC path of vpcnetworkconfigurations", "error", err)
			if isRetryableAPIError(err) {
				return false, nil
			}
			return false, fmt.Errorf("error when waiting for vpcnetworkconfigurations VPC path: %s: %v", ncName, err)
		}
		lastErr = nil
		if len(resp.Status.VPCs) > 0 && resp.Status.VPCs[0].VPCPath != "" {
			vpcPath = resp.Status.VPCs[0].VPCPath
			return true, nil
		}
		return false, nil
	})
	require.NoErrorf(t, err, "waiting for VPC path of %s; last GET error: %v", ncName, lastErr)
	return vpcPath
}

func assureVPCNetworkConfigurationStatusEmpty(t *testing.T, ncName string) {
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), vpcNetworkConfigTimeout)
	defer deadlineCancel()
	var lastObservedVPCs []v1alpha1.VPCInfo
	var lastGetError error
	err := wait.PollUntilContextTimeout(deadlineCtx, time.Second, vpcNetworkConfigTimeout, false, func(ctx context.Context) (done bool, err error) {
		resp, err := testData.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Get(ctx, ncName, v1.GetOptions{})
		if err != nil {
			lastGetError = err
			log.Trace("Check VPCNetworkConfiguration status", "error", err)
			if isRetryableAPIError(err) {
				return false, nil
			}
			return false, fmt.Errorf("error when getting VPCNetworkConfiguration %s: %v", ncName, err)
		}
		lastGetError = nil
		lastObservedVPCs = append(lastObservedVPCs[:0], resp.Status.VPCs...)
		if len(resp.Status.VPCs) == 0 {
			return true, nil
		}
		log.Trace("Waiting for VPCNetworkConfiguration status to be empty", "ncName", ncName, "currentVPCs", resp.Status.VPCs)
		return false, nil
	})
	if err != nil {
		require.NoErrorf(t, err, "timed out waiting for VPCNetworkConfiguration %q status to clear; last status.vpcs=%+v, last GET error=%v", ncName, lastObservedVPCs, lastGetError)
	}
}

func deleteVPCNetworkConfiguration(ncName string) error {
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), vpcNetworkConfigTimeout)
	defer deadlineCancel()
	deleteErr := testData.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Delete(deadlineCtx, ncName, v1.DeleteOptions{})
	if deleteErr != nil && !errors.IsNotFound(deleteErr) {
		return fmt.Errorf("delete VPCNetworkConfiguration %q: %w", ncName, deleteErr)
	}
	return wait.PollUntilContextTimeout(deadlineCtx, time.Second, vpcNetworkConfigTimeout, false, func(ctx context.Context) (done bool, err error) {
		_, err = testData.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Get(ctx, ncName, v1.GetOptions{})
		if err != nil {
			log.Trace("Check stale vpcnetworkconfigurations", "error", err)
			if errors.IsNotFound(err) {
				return true, nil
			}
			if isRetryableAPIError(err) {
				return false, nil
			}
			return false, fmt.Errorf("error checking deletion of VPCNetworkConfiguration %q: %w", ncName, err)
		}
		return false, nil
	})
}

// createOwnedVPCNetworkConfiguration identifies a create whose response is lost.
func createOwnedVPCNetworkConfiguration(config *v1alpha1.VPCNetworkConfiguration) error {
	config = config.DeepCopy()
	if config.Annotations == nil {
		config.Annotations = make(map[string]string)
	}
	token := getRandomString() + getRandomString()
	config.Annotations[namespaceCleanupAnnotation] = token
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	_, createErr := testData.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Create(ctx, config, v1.CreateOptions{})
	cancel()
	if createErr == nil || errors.IsAlreadyExists(createErr) {
		return createErr
	}
	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var observed *v1alpha1.VPCNetworkConfiguration
	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		var getErr error
		observed, getErr = testData.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Get(ctx, config.Name, v1.GetOptions{})
		if errors.IsNotFound(getErr) {
			return false, nil
		}
		return getErr == nil, getErr
	})
	if err != nil {
		return fmt.Errorf("create VPCNetworkConfiguration %q failed (%v); cannot resolve creation result: %w", config.Name, createErr, err)
	}
	if observed.Annotations[namespaceCleanupAnnotation] != token {
		return fmt.Errorf("create VPCNetworkConfiguration %q failed (%v); observed configuration has different owner", config.Name, createErr)
	}
	uid := observed.UID
	deleteCtx, deleteCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer deleteCancel()
	err = testData.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Delete(deleteCtx, config.Name, v1.DeleteOptions{Preconditions: &v1.Preconditions{UID: &uid}})
	if err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("create VPCNetworkConfiguration %q failed (%v); cleanup failed: %w", config.Name, createErr, err)
	}
	return createErr
}

// testLBBackendIPsPopulated verifies that LoadBalancerBackendIPs is populated for a
// VPC with LB configured, and that every entry is a valid IP or CIDR. It also confirms
// that LoadBalancerIPAddresses (the primary field) appears in the backend list.
func testLBBackendIPsPopulated(t *testing.T) {
	assureNamespace(t, infraVPCNamespace)

	networkInfo := getNetworkInfoWithCondition(t, infraVPCNamespace, infraVPCNamespace,
		func(ni *v1alpha1.NetworkInfo) (bool, error) {
			if len(ni.VPCs) == 0 {
				return false, nil
			}
			return len(ni.VPCs[0].LoadBalancerBackendIPs) > 0, nil
		})

	require.NotNil(t, networkInfo)
	require.NotEmpty(t, networkInfo.VPCs)
	vpc := networkInfo.VPCs[0]

	if vpc.LoadBalancerIPAddresses != "" {
		assert.Contains(t, vpc.LoadBalancerBackendIPs, vpc.LoadBalancerIPAddresses,
			"LoadBalancerIPAddresses must appear in LoadBalancerBackendIPs")
	}

	for _, entry := range vpc.LoadBalancerBackendIPs {
		raw := entry
		if i := strings.Index(entry, "/"); i >= 0 {
			raw = entry[:i]
		}
		assert.NotNil(t, net.ParseIP(raw),
			"LoadBalancerBackendIPs entry %q is not a valid IP or CIDR", entry)
	}
}

// testDualStackLBBackendIPs verifies that on a dual-stack cluster the backend list
// contains at least one IPv4 and one IPv6 entry, and that LoadBalancerIPAddresses
// (the primary field) is the IPv4 entry per the k8s convention.
func testDualStackLBBackendIPs(t *testing.T) {
	if clusterInfo.podV6NetworkCIDR == "" {
		t.Skip("cluster does not support IPv6; skipping dual-stack LB backend IPs test")
	}

	assureNamespace(t, infraVPCNamespace)

	networkInfo := getNetworkInfoWithCondition(t, infraVPCNamespace, infraVPCNamespace,
		func(ni *v1alpha1.NetworkInfo) (bool, error) {
			if len(ni.VPCs) == 0 {
				return false, nil
			}
			return len(ni.VPCs[0].LoadBalancerBackendIPs) >= 2, nil
		})

	require.NotNil(t, networkInfo)
	require.NotEmpty(t, networkInfo.VPCs)
	vpc := networkInfo.VPCs[0]

	var hasIPv4, hasIPv6 bool
	for _, entry := range vpc.LoadBalancerBackendIPs {
		raw := entry
		if i := strings.Index(entry, "/"); i >= 0 {
			raw = entry[:i]
		}
		ip := net.ParseIP(raw)
		require.NotNil(t, ip, "invalid IP/CIDR in LoadBalancerBackendIPs: %q", entry)
		if ip.To4() != nil {
			hasIPv4 = true
		} else {
			hasIPv6 = true
		}
	}
	assert.True(t, hasIPv4, "expected at least one IPv4 entry in LoadBalancerBackendIPs")
	assert.True(t, hasIPv6, "expected at least one IPv6 entry in LoadBalancerBackendIPs")

	if vpc.LoadBalancerIPAddresses != "" {
		raw := vpc.LoadBalancerIPAddresses
		if i := strings.Index(raw, "/"); i >= 0 {
			raw = raw[:i]
		}
		ip := net.ParseIP(raw)
		require.NotNil(t, ip, "LoadBalancerIPAddresses is not a valid IP/CIDR: %q", vpc.LoadBalancerIPAddresses)
		assert.NotNil(t, ip.To4(),
			"LoadBalancerIPAddresses should be IPv4 on a dual-stack cluster (k8s convention)")
	}
}

// testLBBackendIPsIdempotent verifies that successive reconcile loops do not produce
// spurious CR updates once LoadBalancerBackendIPs is already correctly populated.
func testLBBackendIPsIdempotent(t *testing.T) {
	assureNamespace(t, infraVPCNamespace)

	networkInfo := getNetworkInfoWithCondition(t, infraVPCNamespace, infraVPCNamespace,
		func(ni *v1alpha1.NetworkInfo) (bool, error) {
			if len(ni.VPCs) == 0 {
				return false, nil
			}
			return len(ni.VPCs[0].LoadBalancerBackendIPs) > 0, nil
		})

	require.NotNil(t, networkInfo)
	baseRV := networkInfo.ResourceVersion
	require.NotEmpty(t, baseRV, "expected non-empty ResourceVersion after initial reconcile")

	// Allow time for additional reconcile loops to run
	time.Sleep(30 * time.Second)

	updated, err := testData.crdClientset.CrdV1alpha1().NetworkInfos(infraVPCNamespace).Get(
		context.Background(), infraVPCNamespace, v1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, baseRV, updated.ResourceVersion,
		"ResourceVersion changed after idle period — spurious update detected in LoadBalancerBackendIPs reconcile")
}
