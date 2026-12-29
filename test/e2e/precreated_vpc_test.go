package e2e

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/realizestate"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
	pkgutil "github.com/vmware-tanzu/nsx-operator/pkg/util"
)

const (
	preVPCLabelKey  = "prevpc-test"
	podImage        = "netfvt-docker-local.packages.vcfd.broadcom.net/humanux/http_https_echo:latest"
	containerName   = "netexec-container"
	noNatVPCProfile = "no-nat"

	lbServicePort     = int32(8080)
	podPort           = int32(80)
	resourceReadyTime = 5 * time.Minute

	vcNamespaceLookupTimeout        = 30 * time.Second
	vcNamespaceLookupRequestTimeout = 10 * time.Second
	vcNamespaceLookupInterval       = 2 * time.Second

	nsPrivilegedLabel = "pod-security.kubernetes.io/enforce"
)

var (
	projectPathFormat         = "/orgs/%s/projects/%s"
	connectivityProfileFormat = "/orgs/%s/projects/%s/vpc-connectivity-profiles/%s"
)

func TestPreCreatedVPC(t *testing.T) {
	TrackTest(t)
	// Do NOT run in parallel - subtests share VPC connectivity profile resources
	// initialize vpc profile id
	getDefaultVPCProfileID(t)
	tests := []struct {
		name                 string
		enableNat            bool
		createLb             bool
		noProfile            bool
		networkInfoCondition func(networkInfo *v1alpha1.NetworkInfo) (bool, error)
	}{
		{
			name:      "testPreCreatedVPCWithSNATAndLB",
			enableNat: true,
			createLb:  true,
			networkInfoCondition: func(networkInfo *v1alpha1.NetworkInfo) (bool, error) {
				if len(networkInfo.VPCs) > 0 && len(networkInfo.VPCs[0].LoadBalancerIPAddresses) > 0 &&
					len(networkInfo.VPCs[0].DefaultSNATIP) > 0 && len(networkInfo.VPCs[0].PrivateIPs) > 0 {
					return true, nil
				}
				return false, nil
			},
		},
		{
			name:      "testPreCreatedVPCWithSNAT",
			enableNat: true,
			createLb:  false,
			networkInfoCondition: func(networkInfo *v1alpha1.NetworkInfo) (bool, error) {
				if len(networkInfo.VPCs) > 0 && len(networkInfo.VPCs[0].LoadBalancerIPAddresses) == 0 &&
					len(networkInfo.VPCs[0].DefaultSNATIP) > 0 && len(networkInfo.VPCs[0].PrivateIPs) > 0 {
					return true, nil
				}
				return false, nil
			},
		},
		{
			name:      "testPreCreatedVPCWithLB",
			enableNat: false,
			createLb:  true,
			networkInfoCondition: func(networkInfo *v1alpha1.NetworkInfo) (bool, error) {
				if len(networkInfo.VPCs) > 0 && len(networkInfo.VPCs[0].LoadBalancerIPAddresses) > 0 &&
					len(networkInfo.VPCs[0].DefaultSNATIP) == 0 && len(networkInfo.VPCs[0].PrivateIPs) > 0 {
					return true, nil
				}
				return false, nil
			},
		},
		{
			name:      "testPreCreatedVPCWithNoSNATAndNoLB",
			enableNat: false,
			createLb:  false,
			networkInfoCondition: func(networkInfo *v1alpha1.NetworkInfo) (bool, error) {
				if len(networkInfo.VPCs) > 0 && len(networkInfo.VPCs[0].LoadBalancerIPAddresses) == 0 &&
					len(networkInfo.VPCs[0].DefaultSNATIP) == 0 && len(networkInfo.VPCs[0].PrivateIPs) > 0 {
					return true, nil
				}
				return false, nil
			},
		},
		{
			name:      "testPreCreatedVPCWithNoProfile",
			enableNat: false,
			createLb:  false,
			noProfile: true,
			networkInfoCondition: func(networkInfo *v1alpha1.NetworkInfo) (bool, error) {
				if len(networkInfo.VPCs) > 0 && len(networkInfo.VPCs[0].LoadBalancerIPAddresses) == 0 &&
					len(networkInfo.VPCs[0].DefaultSNATIP) == 0 && len(networkInfo.VPCs[0].PrivateIPs) > 0 {
					return true, nil
				}
				return false, nil
			},
		},
	}

	// Test: create NetworkConfig and NS using the pre-created VPC
	// Sessions are now automatically managed - created on first use and reused globally
	useVCAPI := testData.useWCPSetup()

	err := testData.createVPCConnectivityProfileWithoutNat()
	require.NoError(t, err, "Failed to create VPCConnectivityProfile without SNAT")
	registerE2EResourceCleanup(t, func() {
		err := testData.nsxClient.VPCConnectivityProfilesClient.Delete(defaultOrg, defaultProject, noNatVPCProfile)
		if err != nil {
			log.Error(err, "Failed to delete VPC connectivity profile", "Name", noNatVPCProfile)
		}
	})

	// SequentialTests: These tests share VPC connectivity profile resources and MUST run sequentially
	RunSubtest(t, "SequentialTests", func(t *testing.T) {
		for _, tt := range tests {
			RunSubtest(t, tt.name, func(t *testing.T) {
				orgID, projectID, vpcID := setupVPC(t, tt.enableNat, tt.createLb, tt.noProfile)
				nsName := fmt.Sprintf("test-prevpc-%s", getRandomString())
				projectPath := fmt.Sprintf(projectPathFormat, orgID, projectID)
				namespaceSafe := true
				registerE2EResourceCleanup(t, func() {
					path := fmt.Sprintf(common.VPCKey, orgID, projectID, vpcID)
					if !namespaceSafe {
						t.Errorf("retain pre-created VPC %s because namespace cleanup failed", path)
						return
					}
					log.Info("Deleting the created VPC from NSX", "path", path)
					ctx := context.Background()
					if pollErr := wait.PollUntilContextTimeout(ctx, 10*time.Second, resourceReadyTime, true, func(ctx context.Context) (done bool, err error) {
						if err := testData.nsxClient.VPCClient.Delete(orgID, projectID, vpcID, common.Bool(true)); err != nil {
							return false, nil
						}
						log.Info("The pre-created VPC is successfully deleted", "path", path)
						return true, nil
					}); pollErr != nil {
						log.Error(pollErr, "Failed to delete the pre-created VPC within 5m after the test", "path", path)
					}
				})
				var profilePath string
				if tt.noProfile {
					profilePath = ""
				} else if tt.enableNat {
					profilePath = fmt.Sprintf(connectivityProfileFormat, orgID, projectID, defaultVPCProfile)
				} else {
					profilePath = fmt.Sprintf(connectivityProfileFormat, orgID, projectID, noNatVPCProfile)
				}
				preCreatedVPCPath := fmt.Sprintf(common.VPCKey, orgID, projectID, vpcID)
				log.Info("Created VPC on NSX", "path", preCreatedVPCPath)

				vpcConfigName, err := createVPCNamespace(nsName, projectPath, profilePath, preCreatedVPCPath, nil, useVCAPI)
				if err != nil {
					namespaceRegistry.Lock()
					_, vcNamespaceTracked := namespaceRegistry.vc[nsName]
					_, k8sNamespaceTracked := namespaceRegistry.k8s[nsName]
					namespaceRegistry.Unlock()
					namespaceSafe = !vcNamespaceTracked && !k8sNamespaceTracked
					if namespaceSafe && vpcConfigName != "" {
						configExists, checkErr := vpcNetworkConfigurationExists(vpcConfigName)
						namespaceSafe = !configExists && checkErr == nil
						if checkErr != nil {
							log.Error(checkErr, "Cannot confirm VPCNetworkConfiguration cleanup; retaining pre-created VPC", "name", vpcConfigName)
						}
					}
				} else {
					namespaceSafe = false
				}
				require.NoError(t, err, "VPCNetworkConfiguration and Namespace should be created")
				namespaceDeleted := false
				registerE2EResourceCleanup(t, func() {
					if !namespaceDeleted {
						if cleanupErr := deleteVPCNamespace(nsName, vpcConfigName, useVCAPI); cleanupErr != nil {
							t.Errorf("cleanup pre-created VPC namespace %q: %v", nsName, cleanupErr)
						} else {
							namespaceSafe = true
						}
					}
				})
				log.Info("Created test Namespace", "Namespace", nsName)

				// Wait until the created NetworkInfo is ready.
				getNetworkInfoWithCondition(t, nsName, nsName, tt.networkInfoCondition)
				log.Info("New Namespace's networkInfo is ready", "Namespace", nsName)

				if tt.createLb && tt.enableNat {
					testPodToLBService(t, nsName)
				} else if tt.enableNat {
					podName := "prevpc-podvm"
					// Wait until Pod has allocated IP
					_, err := testData.createPod(nsName, podName, containerName, podImage, corev1.ProtocolTCP, podPort)
					require.NoErrorf(t, err, "Failed to create Pod '%s/%s'", nsName, podName)
					_, err = testData.podWaitForIPs(resourceReadyTime, podName, nsName)
					require.NoErrorf(t, err, "Pod '%s/%s' is not ready within time %s", nsName, podName, resourceReadyTime.String())
					log.Info("Pod for the LoadBalancer Service in the Namespace is ready", "Namespace", nsName, "Pod", podName)
				}

				require.NoError(t, deleteVPCNamespace(nsName, vpcConfigName, useVCAPI))
				namespaceDeleted = true
				namespaceSafe = true
				_, err = testData.nsxClient.VPCClient.Get(orgID, projectID, vpcID)
				require.NoError(t, err, "Pre-Created VPC should exist after the K8s Namespace is deleted")
			})
		}
	})
}

func testPodToLBService(t *testing.T, nsName string) {
	// Test create LB Service inside the NS
	podName := "prevpc-service-pod"
	svcName := "prevpc-loadbalancer"
	err := createLBService(nsName, svcName, podName)
	require.NoError(t, err, "K8s LoadBalancer typed Service should be created")
	log.Info("Created LoadBalancer Service in the Namespace", "Namespace", nsName, "Service", svcName)

	// Wait until Pod has allocated IP
	_, err = testData.podWaitForIPs(resourceReadyTime, podName, nsName)
	require.NoErrorf(t, err, "Pod '%s/%s' is not ready within time %s", nsName, podName, resourceReadyTime.String())
	log.Info("Server Pod for the LoadBalancer Service in the Namespace is ready", "Namespace", nsName, "Service", svcName, "Pod", podName)

	// Wait until LoadBalancer Service has external IP.
	svc, err := testData.serviceWaitFor(resourceReadyTime, nsName, svcName, func(svc *corev1.Service) (bool, error) {
		lbStatuses := svc.Status.LoadBalancer.Ingress
		if len(lbStatuses) == 0 {
			return false, nil
		}
		lbStatus := lbStatuses[0]
		if lbStatus.IP == "" {
			return false, nil
		}
		return true, nil
	})
	require.NoErrorf(t, err, "K8s LoadBalancer typed Service should get an external IP within time %s", resourceReadyTime)
	svcUID := svc.UID
	lbIP := svc.Status.LoadBalancer.Ingress[0].IP
	log.Info("Load Balancer Service has been assigned with external IP", "Namespace", nsName, "Service", svcName, "ExternalIP", lbIP)

	// Create client Pod inside the NS
	clientPodName := "prevpc-client-pod"
	ctx, cancel := context.WithTimeout(context.Background(), resourceReadyTime)
	defer cancel()
	err = wait.PollUntilContextCancel(ctx, 3*time.Second, false, func(ctx context.Context) (bool, error) {
		_, createErr := testData.createPod(nsName, clientPodName, containerName, podImage, corev1.ProtocolTCP, podPort)
		if createErr == nil {
			return true, nil
		}
		msg := createErr.Error()
		if strings.Contains(msg, "failed calling webhook") ||
			strings.Contains(msg, "validate-quota-on-pod.k8s.io") ||
			strings.Contains(msg, "connection refused") {
			log.Info("Retrying client Pod create due to transient webhook error", "namespace", nsName, "pod", clientPodName, "error", createErr)
			return false, nil
		}
		return false, createErr
	})
	require.NoErrorf(t, err, "Client Pod '%s/%s' should be created", nsName, clientPodName)
	_, err = testData.podWaitForIPs(resourceReadyTime, clientPodName, nsName)
	require.NoErrorf(t, err, "Client Pod '%s/%s' is not ready within time %s", nsName, clientPodName, resourceReadyTime.String())
	log.Info("Client Pod in the Namespace is ready", "Namespace", nsName, "Service", svcName, "Pod", clientPodName)

	// Test traffic from client Pod to LB Service
	require.True(t, checkTrafficByCurl(nsName, clientPodName, containerName, lbIP, lbServicePort, true), "LoadBalancer traffic should work")
	log.Info("Verified traffic from client Pod to the LoadBalancer Service")

	// Test NSX LB VS should be removed after K8s LB Service is deleted
	err = testData.deleteService(nsName, svcName)
	require.NoError(t, err, "Service should be deleted")
	log.Info("Deleted the LoadBalancer Service")
	// NSX LB resources cleanup can occasionally take longer than the default ready time.
	// Use a longer timeout here to reduce test flakiness.
	err = testData.waitForLBVSDeletion(2*resourceReadyTime, string(svcUID))
	require.NoErrorf(t, err, "NSX resources should be removed after K8s LoadBalancer Service is deleted")
	log.Info("NSX resources for the LoadBalancer Service are removed")
}

func deleteVPCNamespace(nsName, vpcConfigName string, usingVCAPI bool) error {
	if usingVCAPI {
		return testData.deleteVCNamespace(nsName)
	}

	return deleteVPCNamespaceOnK8s(nsName, vpcConfigName)
}

func deleteVPCNamespaceOnK8s(nsName, vpcConfigName string) error {
	if err := testData.deleteNamespace(nsName); err != nil {
		return fmt.Errorf("delete Kubernetes namespace %q before its VPCNetworkConfiguration: %w", nsName, err)
	}
	return deleteVPCNetworkConfiguration(vpcConfigName)
}

func setupVPC(tb testing.TB, enableNat bool, createLb bool, noProfile bool) (string, string, string) {
	systemVPC, err := testData.waitForSystemNetworkConfigReady(5 * time.Minute)
	require.NoError(tb, err)

	nsxProjectPath := systemVPC.Spec.NSXProject
	reExp := regexp.MustCompile(`/orgs/([^/]+)/projects/([^/]+)([/\S+]*)`)
	matches := reExp.FindStringSubmatch(nsxProjectPath)
	orgID, projectID := matches[1], matches[2]
	systemVPCStatus := systemVPC.Status.VPCs[0]
	useNSXLB := systemVPCStatus.NSXLoadBalancerPath != ""

	vpcID := fmt.Sprintf("testvpc-%s", getRandomString())
	if err := testData.createVPC(orgID, projectID, vpcID, []string{customizedPrivateCIDR1}, useNSXLB, enableNat, createLb, noProfile); err != nil {
		tb.Fatalf("Unable to create a VPC on NSX: %v", err)
	}
	return orgID, projectID, vpcID
}

func createVPCNamespace(nsName, projectPath, profilePath, vpcPath string, privateIPs []string, usingVCAPI bool) (string, error) {
	if usingVCAPI {
		return "", testData.createPreVPCNamespaceByVCenter(nsName, vpcPath)
	}

	vpcConfigName := fmt.Sprintf("%s-vpcconfig-%s", nsName, getRandomString())
	if err := createVPCNamespaceOnK8s(nsName, vpcConfigName, projectPath, profilePath, vpcPath, privateIPs); err != nil {
		return vpcConfigName, err
	}
	return vpcConfigName, nil
}

func vpcNetworkConfigurationExists(name string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := testData.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	return true, nil
}

func createVPCNamespaceOnK8s(nsName, vpcConfigName, projectPath, profilePath, vpcPath string, privateIPs []string) error {
	vpcNetConfig := &v1alpha1.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{
			Name: vpcConfigName,
		},
		Spec: v1alpha1.VPCNetworkConfigurationSpec{
			NSXProject:             projectPath,
			VPCConnectivityProfile: profilePath,
			VPC:                    vpcPath,
			PrivateIPs:             privateIPs,
		},
	}

	if err := createOwnedVPCNetworkConfiguration(vpcNetConfig); err != nil {
		log.Error(err, "Failed to create VPCNetworkConfiguration", "name", vpcNetConfig)
		return err
	}

	if err := testData.createNamespace(nsName, func(ns *corev1.Namespace) {
		if ns.Annotations == nil {
			ns.Annotations = map[string]string{}
		}
		ns.Annotations[common.AnnotationVPCNetworkConfig] = vpcConfigName
		if ns.Labels == nil {
			ns.Labels = map[string]string{}
		}
		ns.Labels[nsPrivilegedLabel] = "privileged"
	}); err != nil {
		// The create response may be lost after the API server persisted the
		// namespace. Keep its referenced configuration until that namespace is gone.
		lookupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		var createdNamespace *corev1.Namespace
		var lastGetErr error
		getErr := wait.PollUntilContextTimeout(lookupCtx, time.Second, 30*time.Second, false, func(ctx context.Context) (bool, error) {
			observedNamespace, err := testData.clientset.CoreV1().Namespaces().Get(ctx, nsName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return false, nil
			}
			if err != nil {
				lastGetErr = err
				return false, err
			}
			createdNamespace = observedNamespace
			return true, nil
		})
		cancel()
		if createdNamespace == nil && lastGetErr != nil {
			return fmt.Errorf("namespace create failed (%v), cannot determine whether namespace exists: %w", err, lastGetErr)
		}
		if createdNamespace == nil && !errors.Is(getErr, context.DeadlineExceeded) {
			if getErr != nil {
				return fmt.Errorf("namespace create failed (%v), cannot confirm namespace %q is absent: %w", err, nsName, getErr)
			}
			return fmt.Errorf("namespace create failed (%v), lookup ended without finding namespace %q", err, nsName)
		}
		if createdNamespace != nil && createdNamespace.Annotations[common.AnnotationVPCNetworkConfig] == vpcConfigName {
			if deleteErr := testData.deleteNamespace(nsName); deleteErr != nil {
				return fmt.Errorf("namespace create failed (%v), and created namespace cleanup failed: %w", err, deleteErr)
			}
		}
		if delErr := deleteVPCNetworkConfiguration(vpcConfigName); delErr != nil {
			return fmt.Errorf("namespace create failed (%v), and VPCNetworkConfiguration cleanup failed: %w", err, delErr)
		}
		if createdNamespace == nil {
			// The namespace stayed absent throughout the full observation window,
			// and its VPCNetworkConfiguration has been removed successfully.
			untrackK8sNamespace(nsName)
		}
		return err
	}
	return nil
}

func createLBService(nsName, svcName, podName string) error {
	podLabels := map[string]string{
		preVPCLabelKey: svcName,
	}
	if _, err := testData.createPod(nsName, podName, containerName, podImage, corev1.ProtocolTCP, podPort, func(pod *corev1.Pod) {
		for k, v := range podLabels {
			pod.Labels[k] = v
		}
	}); err != nil {
		log.Error(err, "Failed to create Pod", "namespace", nsName, "name", podName)
		return err
	}
	if _, err := testData.createService(nsName, svcName, lbServicePort, podPort, corev1.ProtocolTCP, podLabels, corev1.ServiceTypeLoadBalancer); err != nil {
		log.Error(err, "Failed to create LoadBalancer Service", "namespace", nsName, "name", svcName)
		return err
	}
	return nil
}

func (data *TestData) createVPCConnectivityProfileWithoutNat() error {
	defaultProfile, err := testData.nsxClient.VPCConnectivityProfilesClient.Get(defaultOrg, defaultProject, defaultVPCProfile)
	if err != nil {
		return err
	}
	profile := model.VpcConnectivityProfile{
		TransitGatewayPath: defaultProfile.TransitGatewayPath,
		ExternalIpBlocks:   defaultProfile.ExternalIpBlocks,
		PrivateTgwIpBlocks: defaultProfile.PrivateTgwIpBlocks,
		ServiceGateway:     defaultProfile.ServiceGateway,
	}
	if profile.ServiceGateway != nil && profile.ServiceGateway.NatConfig != nil && profile.ServiceGateway.NatConfig.EnableDefaultSnat != nil {
		profile.ServiceGateway.NatConfig.EnableDefaultSnat = common.Bool(false)
	} else {
		return fmt.Errorf("Default VPC connectivity profile should enable default SNAT")
	}

	err = testData.nsxClient.VPCConnectivityProfilesClient.Patch(defaultOrg, defaultProject, noNatVPCProfile, profile)
	if err != nil {
		return err
	}
	return nil
}

func (data *TestData) createVPC(orgID, projectID, vpcID string, privateIPs []string, useNSXLB bool, enableNat bool, createLb bool, noProfile bool) error {
	createdVPC := &model.Vpc{
		Id:            common.String(vpcID),
		DisplayName:   common.String(fmt.Sprintf("e2e-test-pre-vpc-%s", getRandomString())),
		IpAddressType: common.String("IPV4"),
		PrivateIps:    privateIPs,
		ResourceType:  common.String(common.ResourceTypeVpc),
	}
	vpcPath := fmt.Sprintf(common.VPCKey, orgID, projectID, vpcID)
	var lbsPath string
	var createdLBS *model.LBService
	if !useNSXLB {
		loadBalancerVPCEndpointEnabled := true
		createdVPC.LoadBalancerVpcEndpoint = &model.LoadBalancerVPCEndpoint{Enabled: &loadBalancerVPCEndpointEnabled}
	} else {
		if createLb {
			lbsPath = fmt.Sprintf("%s/vpc-lbs/default", vpcPath)
			createdLBS = &model.LBService{
				Id:               common.String("default"),
				ConnectivityPath: common.String(vpcPath),
				Size:             common.String(model.LBService_SIZE_SMALL),
				ResourceType:     common.String(common.ResourceTypeLBService),
			}
		}
	}
	var profilePath string
	if enableNat {
		profilePath = fmt.Sprintf(connectivityProfileFormat, orgID, projectID, defaultVPCProfile)
	} else if !noProfile {
		profilePath = fmt.Sprintf(connectivityProfileFormat, orgID, projectID, noNatVPCProfile)
	}
	var attachment *model.VpcAttachment
	var attachmentPath string
	if !noProfile {
		attachmentPath = fmt.Sprintf("%s/attachments/default", vpcPath)
		attachment = &model.VpcAttachment{
			Id:                     common.String("default"),
			VpcConnectivityProfile: common.String(profilePath),
		}
	}
	svc := &vpc.VPCService{}
	orgRoot, err := svc.WrapHierarchyVPC(orgID, projectID, createdVPC, nil, createdLBS, attachment)
	if err != nil {
		log.Error(err, "Failed to build HAPI request for VPC related resources")
		return err
	}
	enforceRevisionCheckParam := false
	if pollErr := wait.PollUntilContextTimeout(context.Background(), 10*time.Second, 2*time.Minute, true, func(ctx context.Context) (done bool, err error) {
		if err := data.nsxClient.OrgRootClient.Patch(*orgRoot, &enforceRevisionCheckParam); err != nil {
			return false, nil
		}
		return true, nil
	}); pollErr != nil {
		return pollErr
	}

	log.Info("Successfully requested VPC on NSX", "path", vpcPath)
	realizeService := realizestate.InitializeRealizeState(common.Service{NSXClient: data.nsxClient.Client})
	if pollErr := wait.PollUntilContextTimeout(context.Background(), 10*time.Second, 5*time.Minute, true, func(ctx context.Context) (done bool, err error) {
		if err = realizeService.CheckRealizeState(pkgutil.NSXTRealizeRetry, vpcPath, []string{}); err != nil {
			log.Error(err, "NSX VPC is not yet realized", "path", vpcPath)
			return false, nil
		}
		if lbsPath != "" {
			if err := realizeService.CheckRealizeState(pkgutil.NSXTRealizeRetry, lbsPath, []string{}); err != nil {
				log.Error(err, "NSX LBS is not yet realized", "path", lbsPath)
				return false, nil
			}
		}
		if attachmentPath != "" {
			if err = realizeService.CheckRealizeState(pkgutil.NSXTRealizeRetry, attachmentPath, []string{}); err != nil {
				log.Error(err, "VPC attachment is not yet realized", "path", attachmentPath)
				return false, nil
			}
		}
		return true, nil
	}); pollErr != nil {
		log.Error(pollErr, "Failed to realize VPC and related resources within 2m")
		data.nsxClient.VPCClient.Delete(orgID, projectID, vpcID, common.Bool(true))
		if err := data.nsxClient.VPCClient.Delete(orgID, projectID, vpcID, common.Bool(true)); err != nil {
			log.Error(err, "Failed to recursively delete NSX VPC", "path", vpcPath)
		}
		return pollErr
	}
	return nil
}

func (data *TestData) waitForSystemNetworkConfigReady(timeout time.Duration) (*v1alpha1.VPCNetworkConfiguration, error) {
	var systemConfig *v1alpha1.VPCNetworkConfiguration
	if pollErr := wait.PollUntilContextTimeout(context.Background(), 20*time.Second, timeout, true, func(ctx context.Context) (done bool, err error) {
		systemConfig, err = data.crdClientset.CrdV1alpha1().VPCNetworkConfigurations().Get(ctx, "system", metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		if len(systemConfig.Status.VPCs) == 0 {
			return false, nil
		}
		systemVPC := systemConfig.Status.VPCs[0]
		if systemVPC.VPCPath == "" {
			return false, nil
		}
		return true, nil
	}); pollErr != nil {
		log.Error(pollErr, "Failed to wait for system VPCNetworkConfiguration to be ready", "timeout", timeout.String())
		return nil, pollErr
	}
	return systemConfig, nil
}

func (data *TestData) waitForLBVSDeletion(timeout time.Duration, svcID string) error {
	lbServiceTags := []string{"ncp/service_uid", svcID}
	if pollErr := wait.PollUntilContextTimeout(context.Background(), 10*time.Second, timeout, true, func(ctx context.Context) (done bool, err error) {
		// Check NSX VirtualServer deletion.
		vsResults, err := data.queryResource("LBVirtualServer", lbServiceTags)
		if err != nil {
			return false, err
		}
		if len(vsResults.Results) > 0 {
			return false, nil
		}
		// Check NSX LBPool deletion.
		lbPoolResults, err := data.queryResource("LBPool", lbServiceTags)
		if err != nil {
			return false, err
		}
		if len(lbPoolResults.Results) > 0 {
			return false, nil
		}
		// Check NSX IP Allocation deletion.
		ipAllocationResults, err := data.queryResource("VpcIpAddressAllocation", lbServiceTags)
		if err != nil {
			return false, err
		}
		if len(ipAllocationResults.Results) > 0 {
			return false, nil
		}
		return true, nil
	}); pollErr != nil {
		log.Error(pollErr, "Failed to delete LoadBalancer Service related resources on NSX")
		return pollErr
	}
	return nil
}

func (data *TestData) createPreVPCNamespaceByVCenter(nsName, vpcPath string) error {
	createCtx, createCancel, accepted, wasTracked := beginNamespaceCreate(nsName, true)
	if !accepted {
		return fmt.Errorf("cannot create VC namespace %q after suite cleanup has started", nsName)
	}
	defer endNamespaceCreate(nsName, true, createCancel)

	svID, err := data.vcClient.getSupervisorIDContext(createCtx)
	if err != nil {
		if !wasTracked {
			untrackVCNamespace(nsName)
		}
		return fmt.Errorf("failed to get a valid supervisor ID: %v", err)
	}
	if err := data.vcClient.ensureSessionContext(createCtx); err != nil {
		if !wasTracked {
			untrackVCNamespace(nsName)
		}
		return fmt.Errorf("failed to initialize vCenter session: %w", err)
	}
	if !trackNamespaceForCleanup(nsName, true) {
		return fmt.Errorf("cannot create VC namespace %q after suite cleanup has started", nsName)
	}
	if err := createCtx.Err(); err != nil {
		if !wasTracked {
			untrackVCNamespace(nsName)
		}
		return fmt.Errorf("cannot create VC namespace %q after suite cleanup has started: %w", nsName, err)
	}
	// Final cleanup waits for this bounded API request before sending a delete.
	requestCtx, requestCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer requestCancel()
	statusCode, err := data.vcClient.createNamespaceWithPreCreatedVPCContext(requestCtx, nsName, vpcPath, svID)
	if err != nil {
		if !wasTracked && statusCode == http.StatusConflict {
			untrackVCNamespace(nsName)
		}
		return fmt.Errorf("failed to create Namespace on VCenter: %v", err)
	}
	namespaceRegistry.Lock()
	namespaceRegistry.vc[nsName] = true
	namespaceRegistry.Unlock()
	getErr := data.waitForPreVPCNamespace(createCtx, nsName)
	if getErr != nil {
		if !errors.Is(getErr, context.Canceled) {
			deleteCtx, deleteCancel := context.WithTimeout(context.Background(), 30*time.Second)
			deleteErr := data.vcClient.deleteNamespaceContext(deleteCtx, nsName)
			deleteCancel()
			if deleteErr != nil {
				return fmt.Errorf("waiting for VC namespace %q failed (%v), and deletion failed: %w", nsName, getErr, deleteErr)
			}
		}
		return fmt.Errorf("failed waiting for VC namespace %q: %w", nsName, getErr)
	}

	return nil
}

func (data *TestData) waitForPreVPCNamespace(ctx context.Context, namespace string) error {
	var lastGetErr error
	err := wait.PollUntilContextTimeout(ctx, vcNamespaceLookupInterval, vcNamespaceLookupTimeout, false, func(ctx context.Context) (bool, error) {
		requestCtx, cancel := context.WithTimeout(ctx, vcNamespaceLookupRequestTimeout)
		_, statusCode, err := data.vcClient.getNamespaceInfoByNameContext(requestCtx, namespace)
		cancel()
		if statusCode == http.StatusNotFound {
			lastGetErr = nil
			return false, nil
		}
		if err == nil {
			return true, nil
		}
		lastGetErr = err
		if isRetryableVCNamespaceLookupError(statusCode) {
			log.Trace("Temporary error checking VC namespace; retrying", "namespace", namespace, "statusCode", statusCode, "error", err)
			return false, nil
		}
		return false, err
	})
	if err != nil && errors.Is(err, context.DeadlineExceeded) && lastGetErr != nil {
		return fmt.Errorf("timed out after %s; last VC namespace GET error: %v: %w", vcNamespaceLookupTimeout, lastGetErr, err)
	}
	return err
}

func isRetryableVCNamespaceLookupError(statusCode int) bool {
	return statusCode == 0 || statusCode == http.StatusTooManyRequests || statusCode >= http.StatusInternalServerError
}
