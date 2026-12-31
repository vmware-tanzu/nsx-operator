// This file is for e2e security policy tests, these tests abide by consistent flow.
// Create namespace -> Create pods -> Create security policy -> Check nsx-t resource existing
// -> Ping or nc from pod -> Delete security policy -> Check nsx-t resource not existing -> Ping or nc from pod -> Delete pods
// -> Delete security policy(defer function to avoid garbage residue) -> Delete namespace(all pods in namespace will be deleted)
// Note that there are some points to consider:
// 1. Each test run in a separate namespace, and the namespace should be deleted after the test.
// 2. Deleting a namespace will delete all pods in the namespace, but the security policy will reside,
//    so basically `defer deleteYAML` should follow `applyYAML`.
// 3. Self-defined assert function is in order to panic when error occurs, and the remained tests will be skipped.
// 4. Each test case maintains idempotency, regardless of whether the case ends successfully or quits halfway,
//    it does not affect the next execution. So we should carefully consider the garbage residue problem.
// 5. It is designed to run in sequence, parallel execution has not been tested.
// 6. There is time delay at nsx-t side, so we need to wait for the resource to be ready or deleted.

package e2e

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

func TestSecurityPolicy(t *testing.T) {
	TrackTest(t)

	// Clean up shared namespaces when all subtests complete
	registerE2EResourceCleanup(t, func() {
		if err := CleanupVCNamespaces(
			NsSecurityPolicyBasic,
			NsSecurityPolicyAddDeleteRule,
			NsSecurityPolicyMatchExpr,
			NsSecurityPolicyVPCFromIngress,
			NsSecurityPolicyVPCToEgress,
			NsSecurityPolicyNPWithoutPodWeb,
			NsSecurityPolicyNPWithPodClient,
			NsSecurityPolicyNPWithPodWeb,
			NsSecurityPolicyNativeInv,
			NsSecurityPolicyVMNamedPort,
			NsNetworkPolicyMultipleIn,
			NsIPv6PolicyVC,
		); err != nil {
			t.Errorf("cleanup security policy VC namespaces: %v", err)
		}
	})
	StartParallel(t)

	// ParallelTests: Subtests use independent VC namespaces and can run in parallel
	RunSubtest(t, "ParallelTests", func(t *testing.T) {
		RunSubtest(t, "testSecurityPolicyBasicTraffic", func(t *testing.T) {
			t.Parallel()
			testSecurityPolicyBasicTraffic(t)
		})
		RunSubtest(t, "testSecurityPolicyAddDeleteRule", func(t *testing.T) {
			t.Parallel()
			testSecurityPolicyAddDeleteRule(t)
		})
		RunSubtest(t, "testSecurityPolicyMatchExpression", func(t *testing.T) {
			t.Parallel()
			testSecurityPolicyMatchExpression(t)
		})
		RunSubtest(t, "testSecurityPolicyVPCFromFieldIngress", func(t *testing.T) {
			t.Parallel()
			testSecurityPolicyVPCFromFieldIngress(t)
		})
		RunSubtest(t, "testSecurityPolicyVPCToFieldEgress", func(t *testing.T) {
			t.Parallel()
			testSecurityPolicyVPCToFieldEgress(t)
		})
		RunSubtest(t, "testSecurityPolicyNamedPortWithoutPod", func(t *testing.T) {
			t.Parallel()
			testSecurityPolicyNamedPortWithoutPod(t)
		})
		RunSubtest(t, "testSecurityPolicyNamedPorWithPod", func(t *testing.T) {
			t.Parallel()
			testSecurityPolicyNamedPorWithPod(t)
		})
		RunSubtest(t, "testSecurityPolicyNativeInventoryGroup", func(t *testing.T) {
			t.Parallel()
			testSecurityPolicyNativeInventoryGroup(t)
		})
		RunSubtest(t, "testSecurityPolicyVMNamedPort", func(t *testing.T) {
			t.Parallel()
			testSecurityPolicyVMNamedPort(t)
		})
		RunSubtest(t, "testNetworkPolicyMultipleIn", func(t *testing.T) {
			t.Parallel()
			testNetworkPolicyMultipleIn(t)
		})
	})

	// IPv6-only tests: run only when cluster has IPv6 Pod CIDR configured.
	// They use an isolated VC namespace and can run in parallel with other security policy subtests.
	RunSubtest(t, "IPv6SecurityPolicyTests", func(t *testing.T) {
		if clusterInfo.podV6NetworkCIDR == "" {
			t.Skip("cluster does not support IPv6 Pod CIDR")
		}
		// Allow this suite to run concurrently with other security policy subtests.
		t.Parallel()
		RunSubtest(t, "testIPv6SecurityPolicy", func(t *testing.T) { testIPv6SecurityPolicy(t) })
		RunSubtest(t, "testIPv6NetworkPolicy", func(t *testing.T) { testIPv6NetworkPolicy(t) })
		RunSubtest(t, "testDualStackNetworkPolicy", func(t *testing.T) { testDualStackNetworkPolicy(t) })
	})
}

// TestSecurityPolicyBasicTraffic verifies that the basic traffic of security policy.
// This is the very basic, blocking all in and out traffic between pods should take effect.
func testSecurityPolicyBasicTraffic(t *testing.T) {
	// Use dedicated pre-created VC namespace
	ns := NsSecurityPolicyBasic
	securityPolicyName := "isolate-policy-1"
	ruleName0 := "all_ingress_isolation"
	ruleName1 := "all_egress_isolation"

	// Create pods
	deploymentName := "server-client"
	_, err := testData.createDeployment(ns, deploymentName, containerName, podImage, corev1.ProtocolTCP, podPort, 2)
	require.NoErrorf(t, err, "Deloyment '%s/%s' should be created", ns, deploymentName)
	serverClientIPs, serverClientNames, err := testData.deploymentWaitForIPsOrNames(2*defaultTimeout, ns, deploymentName, 2)
	require.NoError(t, err, "Error when waiting for IP for Deployment '%s/%s'", ns, deploymentName)

	serverPodName := serverClientNames[0]
	clientPodName := serverClientNames[1]
	serverPodIP := serverClientIPs[0]

	log.Info("Server and Client Pod in the Namespace is ready", "Namespace", ns, "ServerPod", serverPodName, "ClientPod", clientPodName)

	// Test traffic from client Pod to server Pod
	require.True(t, checkTrafficByCurl(ns, clientPodName, containerName, serverPodIP, podPort, true), "Basic traffic should work")
	log.Info("Verified traffic from client Pod to the server Pod")

	// Create security policy
	nsIsolationPath, _ := filepath.Abs("./manifest/testSecurityPolicy/ns-isolation-policy.yaml")
	require.NoError(t, applyYAML(nsIsolationPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(nsIsolationPath, ns)
	})
	assureSecurityPolicyReady(t, ns, securityPolicyName)

	// Check nsx-t resource existing
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleName0, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleName1, true))

	// Test traffic from client Pod to server Pod
	require.True(t, checkTrafficByCurl(ns, clientPodName, containerName, serverPodIP, podPort, false), "Basic traffic should not work")
	log.Info("Verified traffic was blocked from client Pod to the server Pod")

	// Delete security policy
	require.NoError(t, deleteYAML(nsIsolationPath, ns))
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	err = wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		resp, err := testData.crdClientset.CrdV1alpha1().SecurityPolicies(ns).Get(ctx, securityPolicyName, v1.GetOptions{})
		log.Trace("Check resource", "resp", resp)
		if err != nil {
			if errors.IsNotFound(err) {
				return true, nil
			}
			return false, fmt.Errorf("error when waiting for SecurityPolicy %s/%s to be deleted: %w", ns, securityPolicyName, err)
		}
		return false, nil
	})
	deadlineCancel()
	require.NoError(t, err)

	// Check nsx-t resource not existing
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, false))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleName0, false))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleName1, false))

	// Test traffic from client Pod to server Pod
	require.True(t, checkTrafficByCurl(ns, clientPodName, containerName, serverPodIP, podPort, true), "Basic traffic should work")
	log.Info("Verified traffic from client Pod to the server Pod")
}

// TestSecurityPolicyAddDeleteRule verifies that when adding or deleting rule, the security policy will be updated.
// This is once a bug which is fixed later. When adding or deleting rule of one security policy repeatedly,
// the nsx-t side should keep consistent.
func testSecurityPolicyAddDeleteRule(t *testing.T) {
	// Use dedicated pre-created VC namespace
	ns := NsSecurityPolicyAddDeleteRule
	securityPolicyName := "isolate-policy-1"
	ruleName0 := "all_ingress_isolation"
	ruleName1 := "all_egress_isolation"

	// Create security policy
	nsIsolationPath, _ := filepath.Abs("./manifest/testSecurityPolicy/ns-isolation-policy.yaml")
	require.NoError(t, applyYAML(nsIsolationPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(nsIsolationPath, ns)
	})
	assureSecurityPolicyReady(t, ns, securityPolicyName)

	// Check nsx-t resource existing
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleName0, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleName1, true))

	// Update security policy
	nsIsolationPath, _ = filepath.Abs("./manifest/testSecurityPolicy/ns-isolation-policy-1.yaml")
	require.NoError(t, applyYAML(nsIsolationPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(nsIsolationPath, ns)
	})
	assureSecurityPolicyReady(t, ns, securityPolicyName)

	// Check nsx-t resource existing
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleName0, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleName1, false))

	// Delete security policy
	_ = deleteYAML(nsIsolationPath, ns)

	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	err := wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		resp, err := testData.crdClientset.CrdV1alpha1().SecurityPolicies(ns).Get(ctx, securityPolicyName, v1.GetOptions{})
		log.Trace("Check resource", "resp", resp)
		if err != nil {
			if errors.IsNotFound(err) {
				return true, nil
			}
			return false, fmt.Errorf("error when waiting for Security Policy %s", securityPolicyName)
		}
		return false, nil
	})
	deadlineCancel()
	require.NoError(t, err)

	// Check nsx-t resource not existing
	require.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, false))
}

// TestSecurityPolicyMatchExpression verifies that the traffic of security policy when match expression applied.
// This test is to verify the match expression, NotIn/In operator feature of security policy. It should apply
// to the specified pod.
func testSecurityPolicyMatchExpression(t *testing.T) {
	// Use dedicated pre-created VC namespace
	ns := NsSecurityPolicyMatchExpr
	securityPolicyName := "expression-policy-1"
	ruleName := "expression-policy-1-rule"

	// Create pods
	podPath, _ := filepath.Abs("./manifest/testSecurityPolicy/allow-client-a-via-pod-selector-with-match-expressions.yaml")
	require.NoError(t, applyYAML(podPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(podPath, ns)
	})

	clientA := "client-a"
	clientB := "client-b"
	podA := "pod-a"
	// Wait for pods
	_, err := testData.podWaitForIPs(podStartupTimeout, clientA, ns)
	require.NoError(t, err, "Error when waiting for IP for Pod %s", clientA)
	_, err = testData.podWaitForIPs(podStartupTimeout, clientB, ns)
	require.NoError(t, err, "Error when waiting for IP for Pod %s", clientB)
	iPs, err := testData.podWaitForIPs(podStartupTimeout, podA, ns)
	require.NoError(t, err, "Error when waiting for IP for Pod %s", podA)

	// Test traffic from clientA to podA
	require.True(t, checkTrafficByCurl(ns, clientA, clientA, iPs.ipv4.String(), podPort, true), "TestSecurityPolicyMatchExpression traffic should work")
	log.Info("Verified traffic from client Pod to PodA")
	// Test traffic from clientB to podA
	require.True(t, checkTrafficByCurl(ns, clientB, clientB, iPs.ipv4.String(), podPort, true), "TestSecurityPolicyMatchExpression traffic should work")
	log.Info("Verified traffic from client Pod to PodB")

	// Create security policy
	nsIsolationPath, _ := filepath.Abs("./manifest/testSecurityPolicy/match-expression.yaml")
	require.NoError(t, applyYAML(nsIsolationPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(nsIsolationPath, ns)
	})
	assureSecurityPolicyReady(t, ns, securityPolicyName)

	// Check nsx-t resource existing
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleName, true))

	// Test traffic from clientA to podA
	require.True(t, checkTrafficByCurl(ns, clientA, clientA, iPs.ipv4.String(), podPort, true), "TestSecurityPolicyMatchExpression traffic should work")
	log.Info("Verified traffic from client Pod to PodA")
	// Test traffic from clientB to podA
	require.True(t, checkTrafficByCurl(ns, clientB, clientB, iPs.ipv4.String(), podPort, false), "TestSecurityPolicyMatchExpression traffic should not work")
	log.Info("Verified traffic from client Pod to PodB")

	// Delete security policy
	_ = deleteYAML(nsIsolationPath, ns)

	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	err = wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		resp, err := testData.crdClientset.CrdV1alpha1().SecurityPolicies(ns).Get(ctx, securityPolicyName, v1.GetOptions{})
		log.Trace("Check resource", "resp", resp)
		if err != nil {
			if errors.IsNotFound(err) {
				return true, nil
			}
			return false, fmt.Errorf("error when waiting for Security Policy %s", securityPolicyName)
		}
		return false, nil
	})
	deadlineCancel()
	require.NoError(t, err)

	// Check nsx-t resource not existing
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, false))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleName, false))

	// Test traffic from clientA to podA
	require.True(t, checkTrafficByCurl(ns, clientA, clientA, iPs.ipv4.String(), podPort, true), "TestSecurityPolicyMatchExpression traffic should work")
	log.Info("Verified traffic from client Pod to PodA")
	// Test traffic from clientB to podA
	require.True(t, checkTrafficByCurl(ns, clientB, clientB, iPs.ipv4.String(), podPort, true), "TestSecurityPolicyMatchExpression traffic should work")
	log.Info("Verified traffic from client Pod to PodB")
}

// testSecurityPolicyVPCFromFieldIngress verifies VPC SecurityPolicy ingress rules using the preferred `from`
// field (crd.nsx.vmware.com/v1alpha1).
func testSecurityPolicyVPCFromFieldIngress(t *testing.T) {
	// Use dedicated pre-created VC namespace
	ns := NsSecurityPolicyVPCFromIngress
	securityPolicyName := "vpc-from-field-policy-1"
	ruleAllow := "sp_from_allow"
	ruleDrop := "sp_from_drop"

	podsPath, _ := filepath.Abs("./manifest/testSecurityPolicy/vpc-from-field-ingress-pods.yaml")
	policyPath, _ := filepath.Abs("./manifest/testSecurityPolicy/vpc-from-field-ingress-policy.yaml")

	require.NoError(t, applyYAML(podsPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(podsPath, ns)
	})

	srvIP, err := testData.podWaitForIPs(podStartupTimeout, "fr-srv", ns)
	require.NoError(t, err, "wait for fr-srv IP")
	_, err = testData.podWaitForIPs(podStartupTimeout, "frclient-allow", ns)
	require.NoError(t, err, "wait for frclient-allow")
	_, err = testData.podWaitForIPs(podStartupTimeout, "frclient-deny", ns)
	require.NoError(t, err, "wait for frclient-deny")

	// Pods may be Running before the HTTP process is actually listening; gate on server readiness.
	require.NoError(t, waitForHTTPEndpointReady(ns, "fr-srv", "fr-srv", srvIP.ipv4.String(), podPort, defaultTimeout), "fr-srv http endpoint should be ready")

	require.True(t, checkTrafficByCurl(ns, "frclient-allow", "frclient-allow", srvIP.ipv4.String(), podPort, true), "allow client -> server before policy")
	require.True(t, checkTrafficByCurl(ns, "frclient-deny", "frclient-deny", srvIP.ipv4.String(), podPort, true), "deny client -> server before policy")

	require.NoError(t, applyYAML(policyPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(policyPath, ns)
	})

	assureSecurityPolicyReady(t, ns, securityPolicyName)

	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleAllow, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleDrop, true))

	require.True(t, checkTrafficByCurl(ns, "frclient-allow", "frclient-allow", srvIP.ipv4.String(), podPort, true), "allow client -> server with policy")
	require.True(t, checkTrafficByCurl(ns, "frclient-deny", "frclient-deny", srvIP.ipv4.String(), podPort, false), "deny client -> server blocked with policy")

	_ = deleteYAML(policyPath, ns)
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	err = wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		_, err = testData.crdClientset.CrdV1alpha1().SecurityPolicies(ns).Get(ctx, securityPolicyName, v1.GetOptions{})
		if err != nil {
			if errors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}
		return false, nil
	})
	deadlineCancel()
	require.NoError(t, err)

	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, false))

	require.True(t, checkTrafficByCurl(ns, "frclient-allow", "frclient-allow", srvIP.ipv4.String(), podPort, true), "allow client -> server after delete")
	require.True(t, checkTrafficByCurl(ns, "frclient-deny", "frclient-deny", srvIP.ipv4.String(), podPort, true), "deny client -> server after delete")
}

// testSecurityPolicyVPCToFieldEgress verifies VPC SecurityPolicy egress rules using the preferred `to` field.
func testSecurityPolicyVPCToFieldEgress(t *testing.T) {
	// Use dedicated pre-created VC namespace
	ns := NsSecurityPolicyVPCToEgress
	securityPolicyName := "vpc-to-field-policy-1"
	ruleAllow := "sp_to_allow"
	ruleDrop := "sp_to_drop"

	podsPath, _ := filepath.Abs("./manifest/testSecurityPolicy/vpc-to-field-egress-pods.yaml")
	policyPath, _ := filepath.Abs("./manifest/testSecurityPolicy/vpc-to-field-egress-policy.yaml")

	require.NoError(t, applyYAML(podsPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(podsPath, ns)
	})

	srvIP, err := testData.podWaitForIPs(podStartupTimeout, "te-srv", ns)
	require.NoError(t, err, "wait for te-srv IP")
	otherIP, err := testData.podWaitForIPs(podStartupTimeout, "te-other", ns)
	require.NoError(t, err, "wait for te-other IP")
	_, err = testData.podWaitForIPs(podStartupTimeout, "te-cli", ns)
	require.NoError(t, err, "wait for te-cli")

	// Ensure both peers are actually serving HTTP before asserting baseline reachability.
	require.NoError(t, waitForHTTPEndpointReady(ns, "te-srv", "te-srv", srvIP.ipv4.String(), podPort, defaultTimeout), "te-srv http endpoint should be ready")
	require.NoError(t, waitForHTTPEndpointReady(ns, "te-other", "te-other", otherIP.ipv4.String(), podPort, defaultTimeout), "te-other http endpoint should be ready")

	require.True(t, checkTrafficByCurl(ns, "te-cli", "te-cli", srvIP.ipv4.String(), podPort, true), "client -> server before policy")
	require.True(t, checkTrafficByCurl(ns, "te-cli", "te-cli", otherIP.ipv4.String(), podPort, true), "client -> other before policy")

	require.NoError(t, applyYAML(policyPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(policyPath, ns)
	})

	assureSecurityPolicyReady(t, ns, securityPolicyName)

	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleAllow, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleDrop, true))

	require.True(t, checkTrafficByCurl(ns, "te-cli", "te-cli", srvIP.ipv4.String(), podPort, true), "client -> allowed peer with policy")
	require.True(t, checkTrafficByCurl(ns, "te-cli", "te-cli", otherIP.ipv4.String(), podPort, false), "client -> other blocked with policy")

	_ = deleteYAML(policyPath, ns)
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	err = wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		_, err = testData.crdClientset.CrdV1alpha1().SecurityPolicies(ns).Get(ctx, securityPolicyName, v1.GetOptions{})
		if err != nil {
			if errors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}
		return false, nil
	})
	deadlineCancel()
	require.NoError(t, err)

	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, false))

	require.True(t, checkTrafficByCurl(ns, "te-cli", "te-cli", srvIP.ipv4.String(), podPort, true), "client -> server after delete")
	require.True(t, checkTrafficByCurl(ns, "te-cli", "te-cli", otherIP.ipv4.String(), podPort, true), "client -> other after delete")
}

// TestSecurityPolicyNamedPortWithoutPod verifies that the traffic of security policy when named port applied.
// This test is to verify the named port feature of security policy.
// When appliedTo is in policy level and there's no pod holding the related named ports.
func testSecurityPolicyNamedPortWithoutPod(t *testing.T) {
	// Use dedicated pre-created VC namespace
	nsWeb := NsSecurityPolicyNPWithoutPodWeb
	securityPolicyCRName := "named-port-policy-without-pod"
	webA := "web"
	labelWeb := "tcp-deployment"
	ruleName0 := "named-port-rule"
	ruleName1 := "all_ingress_isolation"
	ruleName2 := "all_egress_isolation"

	// Create all
	yamlPath, _ := filepath.Abs("./manifest/testSecurityPolicy/named-port-without-pod.yaml")
	require.NoError(t, applyYAML(yamlPath, nsWeb))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(yamlPath, nsWeb)
	})

	psb, err := testData.deploymentWaitForNames(defaultTimeout, nsWeb, labelWeb)
	log.Trace("Pods", "pods", psb)
	require.NoError(t, err, "Error when waiting for IP for Pod %s", webA)
	assureSecurityPolicyReady(t, nsWeb, securityPolicyCRName)

	// Check NSX resource existing
	err = testData.waitForResourceExistOrNot(nsWeb, common.ResourceTypeSecurityPolicy, securityPolicyCRName, true)
	assert.NoError(t, err)
	err = testData.waitForResourceExistOrNot(nsWeb, common.ResourceTypeRule, ruleName0, false)
	assert.NoError(t, err)
	err = testData.waitForResourceExistOrNot(nsWeb, common.ResourceTypeRule, ruleName1, true)
	assert.NoError(t, err)
	err = testData.waitForResourceExistOrNot(nsWeb, common.ResourceTypeRule, ruleName2, true)
	assert.NoError(t, err)
}

// testSecurityPolicyNamedPorWithPod verifies that the traffic of security policy when named port applied.
// This test is to verify the named port feature of security policy.
// When appliedTo is in policy level and there's running pods holding the related named ports.
func testSecurityPolicyNamedPorWithPod(t *testing.T) {
	// Use dedicated pre-created VC namespaces
	nsClient := NsSecurityPolicyNPWithPodClient
	nsWeb := NsSecurityPolicyNPWithPodWeb
	securityPolicyCRName := "named-port-policy-with-pod"
	ruleName0 := "named-port-rule"
	ruleName1 := "all_ingress_isolation"
	ruleName2 := "all_egress_isolation"

	// Create all
	yamlPath, err := filepath.Abs("./manifest/testSecurityPolicy/named-port-with-pod-client.yaml")
	require.NoError(t, err, "resolve client Pod manifest path")
	require.NoError(t, applyYAML(yamlPath, nsClient), "apply client Pod manifest")
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(yamlPath, nsClient)
	})

	yamlPath, err = filepath.Abs("./manifest/testSecurityPolicy/named-port-with-pod-web.yaml")
	require.NoError(t, err, "resolve web Pod manifest path")
	require.NoError(t, applyYAML(yamlPath, nsWeb), "apply web Pod manifest")
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(yamlPath, nsWeb)
	})

	clientA := "client"
	webA := "web"
	labelWeb := "tcp-deployment"
	// Wait for pods
	clientPodIPs, err := testData.podWaitForIPs(podStartupTimeout, clientA, nsClient)
	t.Logf("client Pods are %v", clientPodIPs)
	require.NoError(t, err, "Error when waiting for IP for Pod %s", clientA)
	namedPortPodIPs, _, err := testData.deploymentWaitForIPsOrNames(defaultTimeout, nsWeb, labelWeb, 2)
	t.Logf("NamedPort Pods are %v", namedPortPodIPs)
	require.NoError(t, err, "Error when waiting for IP for Pod %s", webA)
	assureSecurityPolicyReady(t, nsWeb, securityPolicyCRName)

	// Check nsx-t resource existing
	err = testData.waitForResourceExistOrNot(nsWeb, common.ResourceTypeSecurityPolicy, securityPolicyCRName, true)
	assert.NoError(t, err)
	err = testData.waitForResourceExistOrNot(nsWeb, common.ResourceTypeRule, ruleName0, true)
	assert.NoError(t, err)
	err = testData.waitForResourceExistOrNot(nsWeb, common.ResourceTypeRule, ruleName1, true)
	assert.NoError(t, err)
	err = testData.waitForResourceExistOrNot(nsWeb, common.ResourceTypeRule, ruleName2, true)
	assert.NoError(t, err)

	// Test traffic from client to pod0
	require.True(t, checkTrafficByCurl(nsClient, clientA, clientA, namedPortPodIPs[0], podPort, true), "testSecurityPolicyNamedPort traffic should work")
	log.Info("Verified traffic from client Pod to Pod0")
	// Test traffic from clientA to pod1
	require.True(t, checkTrafficByCurl(nsClient, clientA, clientA, namedPortPodIPs[1], podPort, true), "testSecurityPolicyNamedPort traffic should work")
	log.Info("Verified traffic from client Pod to Pod1")
}

func testSecurityPolicyVMNamedPort(t *testing.T) {
	ns := NsSecurityPolicyVMNamedPort
	const policyName = "vm-named-port-policy"
	const allowRule = "vm_named_port_allow"
	const dropRule = "vm_named_port_drop"
	ctx := context.Background()

	podsPath, err := filepath.Abs("./manifest/testSecurityPolicy/vm-named-port-pods.yaml")
	require.NoError(t, err)
	require.NoError(t, applyYAML(podsPath, ns))
	t.Cleanup(func() { _ = deleteYAML(podsPath, ns) })

	serverIP, err := testData.podWaitForIPs(podStartupTimeout, "vm-port-server", ns)
	require.NoError(t, err)
	_, err = testData.podWaitForIPs(podStartupTimeout, "vm-port-client", ns)
	require.NoError(t, err)
	require.NoError(t, waitForHTTPEndpointReady(ns, "vm-port-server", "vm-port-server", serverIP.ipv4.String(), 80, defaultTimeout))
	require.True(t, checkTrafficByCurl(ns, "vm-port-client", "vm-port-client", serverIP.ipv4.String(), 80, true))

	actionAllow, actionDrop := v1alpha1.RuleActionAllow, v1alpha1.RuleActionDrop
	direction := v1alpha1.RuleDirectionOut
	label := func(key, value string) *v1.LabelSelector {
		return &v1.LabelSelector{MatchLabels: map[string]string{key: value}}
	}
	policy := &v1alpha1.SecurityPolicy{
		ObjectMeta: v1.ObjectMeta{Name: policyName, Namespace: ns},
		Spec: v1alpha1.SecurityPolicySpec{
			Priority:  10,
			AppliedTo: []v1alpha1.SecurityPolicyTarget{{PodSelector: label("vm-port-test", "client")}},
			Rules: []v1alpha1.SecurityPolicyRule{
				{Name: allowRule, Action: &actionAllow, Direction: &direction,
					To:    []v1alpha1.SecurityPolicyPeer{{NamespaceSelector: label("kubernetes.io/metadata.name", ns), PodSelector: label("vm-port-test", "server")}},
					Ports: []v1alpha1.SecurityPolicyPort{{Protocol: corev1.ProtocolTCP, Port: intstr.FromString("web-port")}}},
				{Name: dropRule, Action: &actionDrop, Direction: &direction},
			},
		},
	}
	policies := testData.crdClientset.CrdV1alpha1().SecurityPolicies(ns)
	_, err = policies.Create(ctx, policy, v1.CreateOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = policies.Delete(context.Background(), policyName, v1.DeleteOptions{}) })
	assureSecurityPolicyReady(t, ns, policyName)
	require.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, allowRule, true))
	require.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, dropRule, true))
	require.True(t, checkTrafficByCurl(ns, "vm-port-client", "vm-port-client", serverIP.ipv4.String(), 80, true))

	// The Pod has the same labels as the VM selector, but it is not a VM.
	policy, err = policies.Get(ctx, policyName, v1.GetOptions{})
	require.NoError(t, err)
	policy.Spec.Rules[0].To[0].PodSelector = nil
	policy.Spec.Rules[0].To[0].VMSelector = label("nptcp1", "tcp1")
	_, err = policies.Update(ctx, policy, v1.UpdateOptions{})
	require.NoError(t, err)
	require.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, allowRule, false))
	require.True(t, checkTrafficByCurl(ns, "vm-port-client", "vm-port-client", serverIP.ipv4.String(), 80, false))
}

func assureSecurityPolicyReady(t *testing.T, ns, spName string) {
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	defer deadlineCancel()
	err := wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		resp, err := testData.crdClientset.CrdV1alpha1().SecurityPolicies(ns).Get(ctx, spName, v1.GetOptions{})
		log.Trace("Get resources", "SecurityPolicies", resp, "Namespace", ns, "Name", spName)
		if err != nil {
			return false, fmt.Errorf("error when waiting for  %s", spName)
		}
		for _, con := range resp.Status.Conditions {
			if con.Type == v1alpha1.Ready {
				return true, nil
			}
		}
		return false, nil
	})
	require.NoError(t, err)
}

// testNetworkPolicyMultipleIn verifies that multiple In expressions on the same key are properly intersected.
func testNetworkPolicyMultipleIn(t *testing.T) {
	// Use dedicated pre-created VC namespace
	ns := NsNetworkPolicyMultipleIn
	npName := "test-np-multiple-in"

	// Create pods
	podPath, _ := filepath.Abs("./manifest/testNetworkPolicy/np_multiple_in_pods.yaml")
	require.NoError(t, applyYAML(podPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(podPath, ns)
	})

	frontend := "frontend"
	backend := "backend"
	db := "db"
	target := "target-pod"

	// Wait for pods
	_, err := testData.podWaitForIPs(podStartupTimeout, frontend, ns)
	assert.NoError(t, err, "Error when waiting for IP for Pod %s", frontend)
	_, err = testData.podWaitForIPs(podStartupTimeout, backend, ns)
	assert.NoError(t, err, "Error when waiting for IP for Pod %s", backend)
	_, err = testData.podWaitForIPs(podStartupTimeout, db, ns)
	assert.NoError(t, err, "Error when waiting for IP for Pod %s", db)
	iPs, err := testData.podWaitForIPs(podStartupTimeout, target, ns)
	assert.NoError(t, err, "Error when waiting for IP for Pod %s", target)

	// Test traffic before policy
	require.True(t, checkTrafficByCurl(ns, frontend, frontend, iPs.ipv4.String(), podPort, true), "Traffic should work before policy")
	require.True(t, checkTrafficByCurl(ns, backend, backend, iPs.ipv4.String(), podPort, true), "Traffic should work before policy")
	require.True(t, checkTrafficByCurl(ns, db, db, iPs.ipv4.String(), podPort, true), "Traffic should work before policy")

	// Create NetworkPolicy
	npPath, _ := filepath.Abs("./manifest/testNetworkPolicy/np_multiple_in.yaml")
	require.NoError(t, applyYAML(npPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(npPath, ns)
	})

	// Wait for NetworkPolicy -> SecurityPolicy to be created
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, npName, true))

	// Test traffic after policy
	// Only backend should be allowed because intersection of ["frontend", "backend"] and ["backend", "db"] is ["backend"]
	require.True(t, checkTrafficByCurl(ns, frontend, frontend, iPs.ipv4.String(), podPort, false), "Traffic from frontend should be blocked")
	require.True(t, checkTrafficByCurl(ns, backend, backend, iPs.ipv4.String(), podPort, true), "Traffic from backend should be allowed")
	require.True(t, checkTrafficByCurl(ns, db, db, iPs.ipv4.String(), podPort, false), "Traffic from db should be blocked")

	// Delete NetworkPolicy
	_ = deleteYAML(npPath, ns)

	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	err = wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		_, err = testData.clientset.NetworkingV1().NetworkPolicies(ns).Get(ctx, npName, v1.GetOptions{})
		if err != nil {
			if errors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}
		return false, nil
	})
	deadlineCancel()
	require.NoError(t, err)

	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, npName, false))

	// Test traffic after delete
	require.True(t, checkTrafficByCurl(ns, frontend, frontend, iPs.ipv4.String(), podPort, true), "Traffic from frontend should work after delete")
	require.True(t, checkTrafficByCurl(ns, backend, backend, iPs.ipv4.String(), podPort, true), "Traffic from backend should work after delete")
	require.True(t, checkTrafficByCurl(ns, db, db, iPs.ipv4.String(), podPort, true), "Traffic from db should work after delete")
}

// testSecurityPolicyNativeInventoryGroup verifies SecurityPolicy when native inventory-based groups
// (using member_type: Namespace and member_type: VirtualMachine) are generated.
func testSecurityPolicyNativeInventoryGroup(t *testing.T) {
	if testData.nsxClient != nil && !testData.nsxClient.NSXCheckVersion(nsx.NamespaceGroup) {
		t.Skip("NSX backend does not support NamespaceGroup feature (requires NSX 9.2.0+), skipping native inventory group test")
	}

	// Use dedicated pre-created VC namespace
	ns := NsSecurityPolicyNativeInv
	securityPolicyName := "native-inv-group-policy-1"
	ruleAllow := "sp_native_inv_allow"
	ruleDrop := "sp_native_inv_drop"

	podsPath, _ := filepath.Abs("./manifest/testSecurityPolicy/native-inventory-group-pods.yaml")
	policyPath, _ := filepath.Abs("./manifest/testSecurityPolicy/native-inventory-group-policy.yaml")

	require.NoError(t, applyYAML(podsPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(podsPath, ns)
	})

	srvIP, err := testData.podWaitForIPs(podStartupTimeout, "native-inv-srv", ns)
	require.NoError(t, err, "wait for native-inv-srv IP")
	_, err = testData.podWaitForIPs(podStartupTimeout, "native-inv-client-allow", ns)
	require.NoError(t, err, "wait for native-inv-client-allow IP")
	_, err = testData.podWaitForIPs(podStartupTimeout, "native-inv-client-deny", ns)
	require.NoError(t, err, "wait for native-inv-client-deny IP")

	// Ensure HTTP endpoint is ready before checking baseline reachability
	require.NoError(t, waitForHTTPEndpointReady(ns, "native-inv-srv", "native-inv-srv", srvIP.ipv4.String(), podPort, defaultTimeout), "native-inv-srv http endpoint should be ready")

	require.True(t, checkTrafficByCurl(ns, "native-inv-client-allow", "native-inv-client-allow", srvIP.ipv4.String(), podPort, true), "allow client -> server before policy")
	require.True(t, checkTrafficByCurl(ns, "native-inv-client-deny", "native-inv-client-deny", srvIP.ipv4.String(), podPort, true), "deny client -> server before policy")

	require.NoError(t, applyYAML(policyPath, ns))
	defer deferE2EResourceCleanup(t, func() {
		_ = deleteYAML(policyPath, ns)
	})

	assureSecurityPolicyReady(t, ns, securityPolicyName)

	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleAllow, true))
	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeRule, ruleDrop, true))

	// Verify NSX Group existence for this namespace
	groupResults, err := testData.queryResource(common.ResourceTypeGroup, []string{common.TagScopeNamespace, ns})
	if err == nil {
		log.Info("Queried NSX Groups for native inventory policy", "count", len(groupResults.Results))
		assert.NotEmpty(t, groupResults.Results, "should find at least one NSX Group for policy")
	}

	require.True(t, checkTrafficByCurl(ns, "native-inv-client-allow", "native-inv-client-allow", srvIP.ipv4.String(), podPort, true), "allow client -> server with policy")
	require.True(t, checkTrafficByCurl(ns, "native-inv-client-deny", "native-inv-client-deny", srvIP.ipv4.String(), podPort, false), "deny client -> server blocked with policy")

	_ = deleteYAML(policyPath, ns)
	deadlineCtx, deadlineCancel := context.WithTimeout(context.Background(), defaultTimeout)
	err = wait.PollUntilContextTimeout(deadlineCtx, 1*time.Second, defaultTimeout, false, func(ctx context.Context) (done bool, err error) {
		_, err = testData.crdClientset.CrdV1alpha1().SecurityPolicies(ns).Get(ctx, securityPolicyName, v1.GetOptions{})
		if err != nil {
			if errors.IsNotFound(err) {
				return true, nil
			}
			return false, err
		}
		return false, nil
	})
	deadlineCancel()
	require.NoError(t, err)

	assert.NoError(t, testData.waitForResourceExistOrNot(ns, common.ResourceTypeSecurityPolicy, securityPolicyName, false))

	require.True(t, checkTrafficByCurl(ns, "native-inv-client-allow", "native-inv-client-allow", srvIP.ipv4.String(), podPort, true), "allow client -> server after delete")
	require.True(t, checkTrafficByCurl(ns, "native-inv-client-deny", "native-inv-client-deny", srvIP.ipv4.String(), podPort, true), "deny client -> server after delete")
}
