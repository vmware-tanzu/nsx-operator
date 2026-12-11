/* Copyright © 2024 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package securitypolicy

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/legacy/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/mock"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	allowAction  = v1alpha1.RuleActionAllow
	allowDrop    = v1alpha1.RuleActionDrop
	directionIn  = v1alpha1.RuleDirectionIn
	directionOut = v1alpha1.RuleDirectionOut

	tagScopeVersion              = common.TagScopeVersion
	tagScopeGroupType            = common.TagScopeGroupType
	tagScopeCluster              = common.TagScopeCluster
	tagScopeNamespace            = common.TagScopeNamespace
	tagScopeNamespaceUID         = common.TagScopeNamespaceUID
	tagScopeSecurityPolicyCRName = common.TagScopeSecurityPolicyCRName
	tagScopeSecurityPolicyCRUID  = common.TagScopeSecurityPolicyCRUID
	tagScopeSecurityPolicyName   = common.TagScopeSecurityPolicyName
	tagScopeSecurityPolicyUID    = common.TagScopeSecurityPolicyUID
	tagScopeRuleID               = common.TagScopeRuleID
	tagScopeSelectorHash         = common.TagScopeSelectorHash
	spName                       = "spA"
	spName1                      = "spB"
	spGroupName                  = "spA_scope"
	spID                         = "sp_uidA"
	spID2                        = "sp_uidB"
	spGroupID                    = "sp_uidA_scope"
	seq0                         = int64(0)
	seq1                         = int64(1)
	seq2                         = int64(2)
	ruleNameWithPodSelector00    = "rule-with-pod-selector"
	ruleNameWithNsSelector00     = "rule-with-ns-selector"
	cidr                         = "192.168.1.1/24"
	ruleID0                      = "sp_uidA_0"
	ruleID1                      = "sp_uidA_1"
	ruleIDPort000                = "sp_uidA_0_0_0"
	ruleIDPort100                = "sp_uidA_1_0_0"
	nsxRuleDirectionIn           = "IN"
	nsxRuleActionAllow           = "ALLOW"
	nsxRuleDirectionOut          = "OUT"
	nsxRuleActionDrop            = "DROP"
	clusterName                  = "k8scl-one"
	tagValueVersion              = strings.Join(common.TagValueVersion, ".")
	tagValueGroupScope           = common.TagValueGroupScope
	tagValueGroupSource          = common.TagValueGroupSource
	tagValueNS                   = "ns1"
	tagValueNSUID                = "us1UID"
	tagValuePolicyCRName         = "spA"
	tagValuePolicyCRUID          = "uidA"
	tagValuePodSelectorHash      = "a42321575d78a6c340c6963c7a82c86c7217f847"
	tagValueRuleSrcHash          = "52ec44a8f417d08f05720333292c24acfb108dab"
	timeStamp                    = int64(1641892699021)

	podSelectorMatchExpression = []metav1.LabelSelectorRequirement{
		{
			Key:      "k1",
			Operator: metav1.LabelSelectorOpIn,
			Values: []string{
				"a1",
				"a2",
			},
		},
		{
			Key:      "k2",
			Operator: metav1.LabelSelectorOpNotIn,
			Values: []string{
				"a2",
				"a3",
			},
		},
		{
			Key:      "k2",
			Operator: metav1.LabelSelectorOpNotIn,
			Values: []string{
				"a3",
				"a4",
			},
		},
	}

	vmSelectorMatchExpression = []metav1.LabelSelectorRequirement{
		{
			Key:      "k3",
			Operator: metav1.LabelSelectorOpDoesNotExist,
		},
		{
			Key:      "k4",
			Operator: metav1.LabelSelectorOpExists,
		},
	}

	nsSelectorMatchExpression = []metav1.LabelSelectorRequirement{
		{
			Key:      "k5",
			Operator: metav1.LabelSelectorOpDoesNotExist,
		},
		{
			Key:      "k6",
			Operator: metav1.LabelSelectorOpExists,
		},
	}

	service = &SecurityPolicyService{
		Service: common.Service{
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one",
				},
			},
		},
	}

	spWithPodSelector = v1alpha1.SecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "spA", UID: "uidA"},
		Spec: v1alpha1.SecurityPolicySpec{
			AppliedTo: []v1alpha1.SecurityPolicyTarget{
				{
					PodSelector: &metav1.LabelSelector{
						MatchLabels:      map[string]string{"pod_selector_1": "pod_value_1"},
						MatchExpressions: podSelectorMatchExpression,
					},
				},
			},
			Rules: []v1alpha1.SecurityPolicyRule{
				{
					Action:    &allowAction,
					Direction: &directionIn,
					Name:      "rule-with-pod-ns-selector",
					AppliedTo: []v1alpha1.SecurityPolicyTarget{
						{
							PodSelector: &metav1.LabelSelector{
								MatchLabels:      map[string]string{"pod_selector_1": "pod_value_1"},
								MatchExpressions: podSelectorMatchExpression,
							},
						},
					},
					From: []v1alpha1.SecurityPolicyPeer{
						{
							PodSelector: &metav1.LabelSelector{
								MatchLabels:      map[string]string{"pod_selector_1": "pod_value_1"},
								MatchExpressions: podSelectorMatchExpression,
							},
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels:      map[string]string{"ns1": "spA"},
								MatchExpressions: nsSelectorMatchExpression,
							},
						},
					},
				},
				{
					Action:    &allowAction,
					Direction: &directionIn,
					Name:      "rule-with-ns-selector",
					Ports: []v1alpha1.SecurityPolicyPort{
						{
							Protocol: corev1.ProtocolUDP,
							Port:     intstr.IntOrString{Type: intstr.Int, IntVal: 53},
						},
					},
					From: []v1alpha1.SecurityPolicyPeer{
						{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels:      map[string]string{"ns1": "spA"},
								MatchExpressions: nsSelectorMatchExpression,
							},
						},
					},
				},
			},
			Priority: 0,
		},
	}

	spWithVMSelector = v1alpha1.SecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "spB", UID: "uidB"},
		Spec: v1alpha1.SecurityPolicySpec{
			AppliedTo: []v1alpha1.SecurityPolicyTarget{
				{
					VMSelector: &metav1.LabelSelector{
						MatchLabels:      map[string]string{"VM_selector_1": "VM_value_1"},
						MatchExpressions: vmSelectorMatchExpression,
					},
				},
			},
			Rules: []v1alpha1.SecurityPolicyRule{
				{
					Action:    &allowDrop,
					Direction: &directionOut,
					Name:      "rule-with-VM-selector",
					AppliedTo: []v1alpha1.SecurityPolicyTarget{
						{
							VMSelector: &metav1.LabelSelector{
								MatchLabels:      map[string]string{"VM_selector_1": "VM_value_1"},
								MatchExpressions: vmSelectorMatchExpression,
							},
						},
					},
					To: []v1alpha1.SecurityPolicyPeer{
						{
							VMSelector: &metav1.LabelSelector{
								MatchLabels:      map[string]string{"VM_selector_1": "VM_value_1"},
								MatchExpressions: vmSelectorMatchExpression,
							},
						},
					},
				},
				{
					Action:    &allowDrop,
					Direction: &directionOut,
					Name:      "rule-with-ns-selector",
					To: []v1alpha1.SecurityPolicyPeer{
						{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{},
							},
						},
					},
				},
				{
					Action:    &allowDrop,
					Direction: &directionOut,
					To: []v1alpha1.SecurityPolicyPeer{
						{
							IPBlocks: []v1alpha1.IPBlock{
								{CIDR: cidr},
							},
						},
					},
				},
			},
			Priority: 0,
		},
	}

	basicTags = []model.Tag{
		{
			Scope: &tagScopeCluster,
			Tag:   &clusterName,
		},
		{
			Scope: &tagScopeVersion,
			Tag:   &tagValueVersion,
		},
		{
			Scope: &tagScopeNamespace,
			Tag:   &tagValueNS,
		},
		{
			Scope: &tagScopeNamespaceUID,
			Tag:   &tagValueNSUID,
		},
		{
			Scope: &tagScopeSecurityPolicyCRName,
			Tag:   &tagValuePolicyCRName,
		},
		{
			Scope: &tagScopeSecurityPolicyCRUID,
			Tag:   &tagValuePolicyCRUID,
		},
	}

	vpcBasicTags = []model.Tag{
		{
			Scope: &tagScopeCluster,
			Tag:   &clusterName,
		},
		{
			Scope: &tagScopeVersion,
			Tag:   &tagValueVersion,
		},
		{
			Scope: &tagScopeNamespace,
			Tag:   &tagValueNS,
		},
		{
			Scope: &tagScopeNamespaceUID,
			Tag:   &tagValueNSUID,
		},
		{
			Scope: &tagScopeSecurityPolicyName,
			Tag:   &tagValuePolicyCRName,
		},
		{
			Scope: &tagScopeSecurityPolicyUID,
			Tag:   &tagValuePolicyCRUID,
		},
	}

	basicTagsForSpWithVMSelector = []model.Tag{
		{
			Scope: &tagScopeCluster,
			Tag:   &clusterName,
		},
		{
			Scope: &tagScopeVersion,
			Tag:   &tagValueVersion,
		},
		{
			Scope: &tagScopeNamespace,
			Tag:   &tagValueNS,
		},
		{
			Scope: &tagScopeNamespaceUID,
			Tag:   &tagValueNSUID,
		},
		{
			Scope: &tagScopeSecurityPolicyCRName,
			Tag:   String(spWithVMSelector.Name),
		},
		{
			Scope: &tagScopeSecurityPolicyCRUID,
			Tag:   String(string(spWithVMSelector.UID)),
		},
	}

	vpcBasicTagsForSpWithVMSelector = []model.Tag{
		{
			Scope: &tagScopeCluster,
			Tag:   &clusterName,
		},
		{
			Scope: &tagScopeVersion,
			Tag:   &tagValueVersion,
		},
		{
			Scope: &tagScopeNamespace,
			Tag:   &tagValueNS,
		},
		{
			Scope: &tagScopeNamespaceUID,
			Tag:   &tagValueNSUID,
		},
		{
			Scope: &tagScopeSecurityPolicyName,
			Tag:   String(spWithVMSelector.Name),
		},
		{
			Scope: &tagScopeSecurityPolicyUID,
			Tag:   String(string(spWithVMSelector.UID)),
		},
	}

	// Create the NetworkPolicy object
	npWithNsSelecotr = networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "np-app-access",
			Namespace: "ns1",
			UID:       "uidNP",
		},

		Spec: networkingv1.NetworkPolicySpec{
			PolicyTypes: []networkingv1.PolicyType{
				networkingv1.PolicyTypeIngress,
				networkingv1.PolicyTypeEgress,
			},
			PodSelector: metav1.LabelSelector{
				MatchLabels: map[string]string{
					"role": "db",
				},
			},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{
					From: []networkingv1.NetworkPolicyPeer{
						{
							PodSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"app": "coffee",
								},
							},
						},
						{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"ns-name": "ns-3",
								},
							},
						},
					},
					Ports: []networkingv1.NetworkPolicyPort{
						{
							Protocol: func() *corev1.Protocol {
								proto := corev1.ProtocolTCP
								return &proto
							}(),
							Port: &intstr.IntOrString{
								IntVal: 6001,
							},
						},
					},
				},
			},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					To: []networkingv1.NetworkPolicyPeer{
						{
							PodSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"app": "mysql",
								},
							},
						},
						{
							NamespaceSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"ns-name": "ns-2",
								},
							},
						},
					},
					Ports: []networkingv1.NetworkPolicyPort{
						{
							Protocol: func() *corev1.Protocol {
								proto := corev1.ProtocolTCP
								return &proto
							}(),
							Port: &intstr.IntOrString{
								IntVal: 3366,
							},
						},
					},
				},
			},
		},
	}

	npAllowBasicTags = []model.Tag{
		{
			Scope: &tagScopeCluster,
			Tag:   &clusterName,
		},
		{
			Scope: &tagScopeVersion,
			Tag:   &tagValueVersion,
		},
		{
			Scope: &tagScopeNamespace,
			Tag:   &tagValueNS,
		},
		{
			Scope: &tagScopeNamespaceUID,
			Tag:   &tagValueNSUID,
		},
		{
			Scope: common.String(common.TagScopeNetworkPolicyName),
			Tag:   String(npWithNsSelecotr.Name),
		},
		{
			Scope: common.String(common.TagScopeNetworkPolicyUID),
			Tag:   String(string(npWithNsSelecotr.UID + "_allow")),
		},
	}

	npIsolationBasicTags = []model.Tag{
		{
			Scope: &tagScopeCluster,
			Tag:   &clusterName,
		},
		{
			Scope: &tagScopeVersion,
			Tag:   &tagValueVersion,
		},
		{
			Scope: &tagScopeNamespace,
			Tag:   &tagValueNS,
		},
		{
			Scope: &tagScopeNamespaceUID,
			Tag:   &tagValueNSUID,
		},
		{
			Scope: common.String(common.TagScopeNetworkPolicyName),
			Tag:   String(npWithNsSelecotr.Name),
		},
		{
			Scope: common.String(common.TagScopeNetworkPolicyUID),
			Tag:   String(string(npWithNsSelecotr.UID + "_isolation")),
		},
	}
)

type emptySecurityPolicyQueryClient struct{}

func (*emptySecurityPolicyQueryClient) List(_ string, _ *string, _ *string, _ *int64, _ *bool, _ *string) (model.SearchResponse, error) {
	return model.SearchResponse{}, nil
}

func TestGetSecurityServiceUsesClusterModeWhenPerNamespaceProvidersDisabled(t *testing.T) {
	tests := []struct {
		name           string
		clusterVPCMode bool
	}{
		{name: "legacy T1", clusterVPCMode: false},
		{name: "legacy VPC", clusterVPCMode: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ResetSecurityServiceForTest()
			config.SetPerNamespaceProvidersSupportedForTest(false)
			config.SetMixedModeStateForTest(!tt.clusterVPCMode, tt.clusterVPCMode)
			t.Cleanup(func() {
				ResetSecurityServiceForTest()
				config.SetPerNamespaceProvidersSupportedForTest(false)
				config.SetMixedModeStateForTest(false, false)
			})

			fakeService := fakeSecurityPolicyService()
			fakeService.NSXConfig.EnableVPCNetwork = tt.clusterVPCMode
			commonService := fakeService.Service
			vpcService := &vpc.VPCService{}

			initializations := 0
			patch := gomonkey.ApplyFunc(InitializeSecurityPolicy, func(service common.Service, vpcService common.VPCServiceProvider, vpcMode bool, forCleanUp bool) (*SecurityPolicyService, error) {
				initializations++
				return &SecurityPolicyService{Service: service, VPCMode: vpcMode}, nil
			})
			t.Cleanup(patch.Reset)

			serviceFromOppositeMode := GetSecurityService(commonService, vpcService, !tt.clusterVPCMode)
			serviceFromClusterMode := GetSecurityService(commonService, vpcService, tt.clusterVPCMode)

			require.Same(t, serviceFromOppositeMode, serviceFromClusterMode)
			assert.Equal(t, tt.clusterVPCMode, serviceFromClusterMode.VPCMode)
			assert.Equal(t, clusterName, serviceFromClusterMode.NSXConfig.CoeConfig.Cluster)
			assert.Equal(t, tt.clusterVPCMode, serviceFromClusterMode.NSXConfig.EnableVPCNetwork)
			assert.Equal(t, 1, initializations)

			lock.RLock()
			assert.Len(t, securityServices, 1)
			lock.RUnlock()
		})
	}
}

func TestGetSecurityServiceCachesEachModeConcurrently(t *testing.T) {
	ResetSecurityServiceForTest()
	config.SetPerNamespaceProvidersSupportedForTest(true)
	config.SetMixedModeStateForTest(true, true)
	t.Cleanup(func() {
		ResetSecurityServiceForTest()
		config.SetPerNamespaceProvidersSupportedForTest(false)
		config.SetMixedModeStateForTest(false, false)
	})

	fakeService := fakeSecurityPolicyService()
	commonService := fakeService.Service
	commonService.NSXClient.QueryClient = &emptySecurityPolicyQueryClient{}
	vpcService := &vpc.VPCService{}

	const callers = 64
	services := make([]*SecurityPolicyService, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := range callers {
		go func(index int) {
			defer wg.Done()
			services[index] = GetSecurityService(commonService, vpcService, index%2 == 1)
		}(i)
	}
	wg.Wait()

	t1Service := services[0]
	vpcModeService := services[1]
	require.NotNil(t, t1Service)
	require.NotNil(t, vpcModeService)
	assert.False(t, t1Service.VPCMode)
	assert.True(t, vpcModeService.VPCMode)
	assert.NotSame(t, t1Service, vpcModeService)
	for i, service := range services {
		if i%2 == 0 {
			assert.Same(t, t1Service, service)
		} else {
			assert.Same(t, vpcModeService, service)
		}
	}
	lock.RLock()
	defer lock.RUnlock()
	assert.Len(t, securityServices, 2)
}

func Test_InitializeSecurityPolicy(t *testing.T) {
	config.SetMixedModeStateForTest(false, true)
	fakeService := fakeSecurityPolicyService()
	fakeService.NSXConfig.EnableVPCNetwork = true
	commonService := fakeService.Service

	vpcService := &vpc.VPCService{}

	patch := gomonkey.ApplyMethod(reflect.TypeOf(&commonService), "InitializeCommonStore", func(_ *common.Service, wg *sync.WaitGroup,
		fatalErrors chan error, org string, project string, resourceTypeValue string, tags []model.Tag, store common.Store,
	) {
		wg.Done()
	})
	defer patch.Reset()

	_, err := InitializeSecurityPolicy(commonService, vpcService, true, true)
	if err != nil {
		t.Error(err)
	}
}

func TestInitializeSecurityPolicyFiltersStoresByOwnerScope(t *testing.T) {
	ownerScopes := sets.New(
		common.TagScopeSecurityPolicyCRUID,
		common.TagScopeSecurityPolicyUID,
		common.TagScopeNetworkPolicyUID,
	)

	for _, testCase := range []struct {
		name                string
		vpcMode             bool
		expectedQueryCounts map[string]int
	}{
		{
			name:    "T1 only loads legacy SecurityPolicy resources",
			vpcMode: false,
			expectedQueryCounts: map[string]int{
				fmt.Sprintf("%s|%s|", common.ResourceTypeGroup, common.TagScopeSecurityPolicyCRUID):          1,
				fmt.Sprintf("%s|%s|", common.ResourceTypeSecurityPolicy, common.TagScopeSecurityPolicyCRUID): 1,
				fmt.Sprintf("%s|%s|", common.ResourceTypeRule, common.TagScopeSecurityPolicyCRUID):           1,
			},
		},
		{
			name:    "VPC loads SecurityPolicy and NetworkPolicy resources separately",
			vpcMode: true,
			expectedQueryCounts: map[string]int{
				fmt.Sprintf("%s|%s|%s", common.ResourceTypeGroup, common.TagScopeSecurityPolicyUID, common.TagValueShareNotCreated):        1,
				fmt.Sprintf("%s|%s|", common.ResourceTypeSecurityPolicy, common.TagScopeSecurityPolicyUID):                                 1,
				fmt.Sprintf("%s|%s|", common.ResourceTypeRule, common.TagScopeSecurityPolicyUID):                                           1,
				fmt.Sprintf("%s|%s|%s", common.ResourceTypeGroup, common.TagScopeSecurityPolicyUID, common.TagValueShareCreatedForInfra):   1,
				fmt.Sprintf("%s|%s|%s", common.ResourceTypeShare, common.TagScopeSecurityPolicyUID, common.TagValueShareCreatedForInfra):   1,
				fmt.Sprintf("%s|%s|%s", common.ResourceTypeGroup, common.TagScopeSecurityPolicyUID, common.TagValueShareCreatedForProject): 1,
				fmt.Sprintf("%s|%s|%s", common.ResourceTypeShare, common.TagScopeSecurityPolicyUID, common.TagValueShareCreatedForProject): 1,
				fmt.Sprintf("%s|%s|%s", common.ResourceTypeGroup, common.TagScopeNetworkPolicyUID, common.TagValueShareNotCreated):         1,
				fmt.Sprintf("%s|%s|", common.ResourceTypeSecurityPolicy, common.TagScopeNetworkPolicyUID):                                  1,
				fmt.Sprintf("%s|%s|", common.ResourceTypeRule, common.TagScopeNetworkPolicyUID):                                            1,
				fmt.Sprintf("%s|%s|%s", common.ResourceTypeGroup, common.TagScopeNetworkPolicyUID, common.TagValueShareCreatedForInfra):    1,
				fmt.Sprintf("%s|%s|%s", common.ResourceTypeShare, common.TagScopeNetworkPolicyUID, common.TagValueShareCreatedForInfra):    1,
				fmt.Sprintf("%s|%s|%s", common.ResourceTypeGroup, common.TagScopeNetworkPolicyUID, common.TagValueShareCreatedForProject):  1,
				fmt.Sprintf("%s|%s|%s", common.ResourceTypeShare, common.TagScopeNetworkPolicyUID, common.TagValueShareCreatedForProject):  1,
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			service := &SecurityPolicyService{VPCMode: testCase.vpcMode}
			service.setUpStore(service.securityPolicyUIDTagScope(), false)
			queryCounts := make(map[string]int)
			for _, query := range service.storeInitializations() {
				ownerScope := ""
				ownerTagCount := 0
				shareCreatedFor := ""
				for _, tag := range query.tagFilters {
					if tag.Scope != nil && ownerScopes.Has(*tag.Scope) {
						ownerTagCount++
						ownerScope = *tag.Scope
						assert.Nil(t, tag.Tag, "owner filters match the presence of the UID scope")
					}
					if tag.Scope != nil && *tag.Scope == common.TagScopeNSXShareCreatedFor {
						if assert.NotNil(t, tag.Tag) {
							shareCreatedFor = *tag.Tag
						}
					}
				}
				assert.Equal(t, 1, ownerTagCount, "a store query must have exactly one owner scope")
				queryCounts[fmt.Sprintf("%s|%s|%s", query.resourceType, ownerScope, shareCreatedFor)]++
			}
			assert.Equal(t, testCase.expectedQueryCounts, queryCounts)
		})
	}
}

func Test_ListSecurityPolicyID(t *testing.T) {
	service := &SecurityPolicyService{
		Service: common.Service{
			NSXClient: nil,
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					EnableVPCNetwork: true,
				},
			},
		},
		VPCMode: true,
	}
	service.setUpStore(common.TagScopeSecurityPolicyUID, false)

	group := model.Group{}
	scope := common.TagScopeSecurityPolicyUID
	uuid := "111111111"
	id := "1234"
	group.Id = &id
	group.UniqueId = &uuid

	group.Tags = []model.Tag{{Scope: &scope, Tag: &id}}
	err := service.groupStore.Add(&group)
	if err != nil {
		t.Fatalf("Failed to add group to store: %v", err)
	}

	id1 := "4567"
	uuid1 := "111111112"
	group1 := model.Group{}
	group1.Id = &id1
	group1.UniqueId = &uuid1
	group1.Tags = []model.Tag{{Scope: &scope, Tag: &id1}}
	err = service.groupStore.Add(&group1)
	if err != nil {
		t.Fatalf("Failed to add group to store: %v", err)
	}

	policy := model.SecurityPolicy{}
	id2 := "1235"
	policy.Id = &id2
	policy.UniqueId = &uuid
	policy.Tags = []model.Tag{{Scope: &scope, Tag: &id2}}
	err = service.securityPolicyStore.Add(&policy)
	if err != nil {
		t.Fatalf("Failed to add policy to store: %v", err)
	}

	id3 := "projectShareId"
	uuid3 := "projectShareIdUID"
	share := model.Share{}
	share.Id = &id3
	share.UniqueId = &uuid3
	share.Tags = []model.Tag{{Scope: &scope, Tag: &id3}}
	share.Path = String(fmt.Sprintf("/orgs/default/projects/p1/infra/shares/%s", id3))
	err = service.projectShareStore.Add(&share)
	if err != nil {
		t.Fatalf("Failed to add share to store: %v", err)
	}

	id4 := "infraShareId"
	uuid4 := "infraShareIdUID"
	share1 := model.Share{}
	share1.Id = &id4
	share1.UniqueId = &uuid4
	share1.Tags = []model.Tag{{Scope: &scope, Tag: &id4}}
	share1.Path = String(fmt.Sprintf("/infra/shares/%s", id4))
	err = service.infraShareStore.Add(&share1)
	if err != nil {
		t.Fatalf("Failed to add share to store: %v", err)
	}

	tests := []struct {
		name    string
		want    sets.Set[string]
		wantErr bool
	}{
		{
			name:    "test",
			wantErr: false,
		},
	}

	tests[0].want = sets.New[string]()
	tests[0].want.Insert(id)
	tests[0].want.Insert(id1)
	tests[0].want.Insert(id2)
	tests[0].want.Insert(id3)
	tests[0].want.Insert(id4)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := service.ListSecurityPolicyID()
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("SecurityPolicyService.ListSecurityPolicyID() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_createOrUpdateGroups(t *testing.T) {
	VPCInfo := make([]common.VPCResourceInfo, 1)
	VPCInfo[0].OrgID = "default"
	VPCInfo[0].ProjectID = "projectQuality"
	VPCInfo[0].VPCID = "vpc1"
	mId, mTag, mScope := "spA_uidA_scope", "uidA", tagScopeSecurityPolicyUID
	markDelete := true

	g1 := model.Group{
		Id:              &mId,
		Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
		MarkedForDelete: &markDelete,
	}

	type args struct {
		spObj      *v1alpha1.SecurityPolicy
		createdFor string
	}
	tests := []struct {
		name                string
		prepareFunc         func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                args
		inputGroups         []*model.Group
		wantErr             bool
		wantGroupStoreCount int
	}{
		{
			name: "success createOrUpdateGroups for VPC",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(s), "getVPCInfo",
					func(s *SecurityPolicyService, spNameSpace string) (*common.VPCResourceInfo, error) {
						return &VPCInfo[0], nil
					})

				patches.ApplyMethodSeq(s.NSXClient.VpcGroupClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})

				return patches
			},
			args: args{
				spObj:      &spWithPodSelector,
				createdFor: common.ResourceTypeSecurityPolicy,
			},
			inputGroups: []*model.Group{
				&g1,
			},
			wantErr:             false,
			wantGroupStoreCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.SetMixedModeStateForTest(false, true)
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService := fakeSecurityPolicyService()
			fakeService.NSXConfig.EnableVPCNetwork = true
			mockVPCService := mock.MockVPCServiceProvider{}
			fakeService.vpcService = &mockVPCService
			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			patches := tt.prepareFunc(t, fakeService)
			defer patches.Reset()

			if err := fakeService.createOrUpdateGroups(tt.args.spObj, tt.inputGroups); (err != nil) != tt.wantErr {
				t.Errorf("createOrUpdateGroups error = %v, wantErr %v", err, tt.wantErr)
			}

			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			existingGroups := fakeService.groupStore.GetByIndex(tt.args.createdFor, string(tt.args.spObj.UID))

			for _, group := range existingGroups {
				assert.Equal(t, nil, *(*group).MarkedForDelete)
			}
		})
	}
}

func Test_GetUpdateRules(t *testing.T) {
	r1 := model.Rule{
		DisplayName:       String("nsxrule1"),
		Id:                String("nsxrule_1"),
		DestinationGroups: []string{"ANY"},
		Direction:         &nsxRuleDirectionIn,
		Scope:             []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_scope"},
		SequenceNumber:    &seq0,
		Services:          []string{"ANY"},
		SourceGroups:      []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_src"},
		Action:            &nsxRuleActionAllow,
	}

	tests := []struct {
		name          string
		existingRules []*model.Rule
		expectedRules []model.Rule
		finalRulesLen int
	}{
		{
			name: "test-rule-nochange",
			existingRules: []*model.Rule{
				&r1,
			},
			expectedRules: []model.Rule{
				{
					DisplayName:       String("nsxrule1"),
					Id:                String("nsxrule_1"),
					DestinationGroups: []string{"ANY"},
					Direction:         &nsxRuleDirectionIn,
					Scope:             []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_scope"},
					SequenceNumber:    &seq0,
					Services:          []string{"ANY"},
					SourceGroups:      []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_src"},
					Action:            &nsxRuleActionAllow,
				},
			},
			finalRulesLen: 0,
		},
		{
			name: "test-rule-change",
			existingRules: []*model.Rule{
				&r1,
			},
			expectedRules: []model.Rule{
				{
					DisplayName:       String("nsxrule1"),
					Id:                String("nsxrule_1"),
					DestinationGroups: []string{"ANY"},
					Direction:         &nsxRuleDirectionIn,
					Scope:             []string{"/infra/domains/k8scl-one/groups/sp_uidA_1_scope"},
					SequenceNumber:    &seq0,
					Services:          []string{"ANY"},
					SourceGroups:      []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_src"},
					Action:            &nsxRuleActionAllow,
				},
			},
			finalRulesLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			finalRules := service.getUpdateRules(tt.existingRules, tt.expectedRules)
			assert.Equal(t, tt.finalRulesLen, len(finalRules))
		})
	}
}

func Test_GetUpdateGroups(t *testing.T) {
	mId, mTag, mTag2, mScope := "11111", "11111", "22222", tagScopeSecurityPolicyUID
	markDelete := true

	g1 := model.Group{
		Id:              &mId,
		Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
		MarkedForDelete: &markDelete,
	}

	tests := []struct {
		name           string
		existingGroups []*model.Group
		expectedGroups []model.Group
		finalGroupsLen int
	}{
		{
			name: "test-group-nochange",
			existingGroups: []*model.Group{
				&g1,
			},
			expectedGroups: []model.Group{
				{
					Id:              &mId,
					Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
					MarkedForDelete: &markDelete,
				},
			},
			finalGroupsLen: 0,
		},
		{
			name: "test-group-change",
			existingGroups: []*model.Group{
				&g1,
			},
			expectedGroups: []model.Group{
				{
					Id:              String("nsxgroup"),
					Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
					MarkedForDelete: &markDelete,
				},
			},
			finalGroupsLen: 2,
		},
		{
			name: "test-group-change1",
			existingGroups: []*model.Group{
				&g1,
			},
			expectedGroups: []model.Group{
				{
					Id:              &mId,
					Tags:            []model.Tag{{Tag: &mTag2, Scope: &mScope}},
					MarkedForDelete: &markDelete,
				},
			},
			finalGroupsLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			finalGroups := service.getUpdateGroups(tt.existingGroups, tt.expectedGroups)
			assert.Equal(t, tt.finalGroupsLen, len(finalGroups))
		})
	}
}

func Test_GetUpdateShares(t *testing.T) {
	mId, mTag, mScope := "11111", "11111", tagScopeSecurityPolicyUID

	s1 := model.Share{
		Id:         &mId,
		Tags:       []model.Tag{{Tag: &mTag, Scope: &mScope}},
		SharedWith: []string{"/org/default/project/default/vpc/vpc1"},
	}

	tests := []struct {
		name           string
		existingShares []*model.Share
		expectedShares []model.Share
		finalSharesLen int
	}{
		{
			name: "test-share-nochange",
			existingShares: []*model.Share{
				&s1,
			},
			expectedShares: []model.Share{
				{
					Id:         &mId,
					Tags:       []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith: []string{"/org/default/project/default/vpc/vpc1"},
				},
			},
			finalSharesLen: 0,
		},
		{
			name: "test-share-change",
			existingShares: []*model.Share{
				&s1,
			},
			expectedShares: []model.Share{
				{
					Id:         String("nsxshare"),
					Tags:       []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith: []string{"/org/default/project/default/vpc/vpc1"},
				},
			},
			finalSharesLen: 2,
		},
		{
			name: "test-sahre-change1",
			existingShares: []*model.Share{
				&s1,
			},
			expectedShares: []model.Share{
				{
					Id:         &mId,
					Tags:       []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith: []string{"/org/default/project/default/vpc/vpc2"},
				},
			},
			finalSharesLen: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			finalShares := service.getUpdateShares(tt.existingShares, tt.expectedShares)
			assert.Equal(t, tt.finalSharesLen, len(finalShares))
		})
	}
}

func Test_GetMarkDeleteRules(t *testing.T) {
	sp := types.UID("sp_test")
	markNoDelete := false

	r1 := model.Rule{
		DisplayName:       String("nsxrule1"),
		Id:                String("nsxrule_1"),
		DestinationGroups: []string{"ANY"},
		Direction:         &nsxRuleDirectionIn,
		Scope:             []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_scope"},
		SequenceNumber:    &seq0,
		Services:          []string{"ANY"},
		SourceGroups:      []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_src"},
		Action:            &nsxRuleActionAllow,
		MarkedForDelete:   &markNoDelete,
	}

	tests := []struct {
		name          string
		existingRules []*model.Rule
	}{
		{
			name: "test-rule-delete",
			existingRules: []*model.Rule{
				&r1,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deleteRules := service.getMarkDeleteRules(tt.existingRules, sp)
			for i := len(deleteRules) - 1; i >= 0; i-- {
				assert.Equal(t, MarkedForDelete, *(deleteRules[i].MarkedForDelete))
			}
		})
	}
}

func Test_GetMarkDeleteGroups(t *testing.T) {
	sp := types.UID("sp_test")
	mId, mTag, mScope := "11111", "11111", "nsx-op/security_policy_cr_uid"
	markNoDelete := false

	g1 := model.Group{
		Id:              &mId,
		Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
		MarkedForDelete: &markNoDelete,
	}

	tests := []struct {
		name           string
		existingGroups []*model.Group
	}{
		{
			name: "test-group-delete",
			existingGroups: []*model.Group{
				&g1,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deleteGroups := service.getMarkDeleteGroups(tt.existingGroups, sp)
			for i := len(deleteGroups) - 1; i >= 0; i-- {
				assert.Equal(t, MarkedForDelete, *(deleteGroups[i].MarkedForDelete))
			}
		})
	}
}

func Test_GetMarkDeleteShares(t *testing.T) {
	sp := types.UID("sp_test")
	mId, mTag, mScope := "11111", "11111", "nsx-op/security_policy_cr_uid"
	markNoDelete := false

	s1 := model.Share{
		Id:              &mId,
		Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
		SharedWith:      []string{"/org/default/project/default/vpc/vpc1"},
		MarkedForDelete: &markNoDelete,
	}

	tests := []struct {
		name           string
		existingShares []*model.Share
	}{
		{
			name: "test-share-nochange",
			existingShares: []*model.Share{
				&s1,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deleteShares := service.getMarkDeleteShares(tt.existingShares, sp)
			for i := len(deleteShares) - 1; i >= 0; i-- {
				assert.Equal(t, MarkedForDelete, *(deleteShares)[i].MarkedForDelete)
			}
		})
	}
}

func Test_GetStaleUpdateShares(t *testing.T) {
	mId, mTag, mScope := "11111", "11111", "nsx-op/security_policy_cr_uid"
	markNoDelete := false
	markDelete := true

	s1 := []model.Share{
		{
			Id:              &mId,
			Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
			SharedWith:      []string{"/org/default/project/default/vpc/vpc1"},
			MarkedForDelete: &markNoDelete,
		},
		{
			Id:              String("22222"),
			Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
			SharedWith:      []string{"/org/default/project/default/vpc/vpc2"},
			MarkedForDelete: &markDelete,
		},
	}

	tests := []struct {
		name           string
		existingShares []model.Share
	}{
		{
			name:           "test-get-share-stale-update",
			existingShares: s1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staleShares, updateShares := service.getStaleUpdateShares(tt.existingShares)
			for i := len(staleShares) - 1; i >= 0; i-- {
				assert.Equal(t, MarkedForDelete, *(staleShares)[i].MarkedForDelete)
			}
			for i := len(updateShares) - 1; i >= 0; i-- {
				assert.Equal(t, false, *(updateShares)[i].MarkedForDelete)
			}
		})
	}
}

func Test_GetStaleUpdateGroups(t *testing.T) {
	mId, mTag, mScope := "11111", "11111", "nsx-op/security_policy_cr_uid"
	markNoDelete := false
	markDelete := true

	g1 := []model.Group{
		{
			Id:              &mId,
			Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
			MarkedForDelete: &markNoDelete,
		},
		{
			Id:              String("22222"),
			Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
			MarkedForDelete: &markDelete,
		},
	}

	tests := []struct {
		name           string
		existingGroups []model.Group
	}{
		{
			name:           "test-group-stale-update",
			existingGroups: g1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staleGroups, updateGroups := service.getStaleUpdateGroups(tt.existingGroups)
			for i := len(staleGroups) - 1; i >= 0; i-- {
				assert.Equal(t, MarkedForDelete, *(staleGroups[i].MarkedForDelete))
			}
			for i := len(updateGroups) - 1; i >= 0; i-- {
				assert.Equal(t, false, *(updateGroups[i].MarkedForDelete))
			}
		})
	}
}

func Test_DeleteSecurityPolicy(t *testing.T) {
	spPath := "/orgs/default/projects/projectQuality/vpcs/vpc1"

	type args struct {
		uid        types.UID
		createdFor string
	}
	tests := []struct {
		name                         string
		prepareFunc                  func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                         args
		inputPolicy                  *model.SecurityPolicy
		wantErr                      bool
		wantSecurityPolicyStoreCount int
		wantRuleStoreCount           int
		wantGroupStoreCount          int
		wantProjectGroupStoreCount   int
		wantProjectShareStoreCount   int
		wantInfraGroupStoreCount     int
		wantInfraShareStoreCount     int
	}{
		{
			name: "success DeleteSecurityPolicy for VPC",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "spA_uidA_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				mProjGId := "spA_uidA_2c822e90_src"
				g = make([]model.Group, 0)
				g2 := &g
				projectGroup := model.Group{
					Id:   &mProjGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g2 = append(*g2, projectGroup)
				assert.NoError(t, s.projectGroupStore.Apply(g2))

				mSId := "share_projectQuality_group_spA_uidA_2c822e90_src"
				sh := make([]model.Share, 0)
				s1 := &sh
				projectShare := model.Share{
					Id:         &mSId,
					Tags:       []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith: []string{"/org/default/project/projectQuality/vpcs/vpc1"},
				}
				*s1 = append(*s1, projectShare)
				assert.NoError(t, s.projectShareStore.Apply(s1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			inputPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             common.String("spA_uidA"),
				Scope:          []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/spA_uidA_scope"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &ruleNameWithPodSelector00,
						Id:                &ruleID0,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
					{
						DisplayName:       &ruleNameWithNsSelector00,
						Id:                &ruleID1,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"/orgs/default/projects/projectQuality/infra/domains/default/groups/spA_uidA_2c822e90_src"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
				},
				Tags: vpcBasicTags,
				Path: &spPath,
			},
			wantErr:                      false,
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          0,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService := fakeSecurityPolicyService()
			fakeService.NSXConfig.EnableVPCNetwork = true
			mockVPCService := mock.MockVPCServiceProvider{}
			fakeService.vpcService = &mockVPCService
			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			assert.NoError(t, fakeService.securityPolicyStore.Apply(tt.inputPolicy))
			assert.NoError(t, fakeService.ruleStore.Apply(&tt.inputPolicy.Rules))

			patches := tt.prepareFunc(t, fakeService)
			patches.ApplyMethod(reflect.TypeOf(fakeService.vpcService), "IsDefaultNSXProject",
				func(_ *mock.MockVPCServiceProvider, orgID, projectID string) (bool, error) {
					return false, nil
				})
			defer patches.Reset()

			if err := fakeService.DeleteSecurityPolicy(tt.args.uid, false, tt.args.createdFor); (err != nil) != tt.wantErr {
				t.Errorf("DeleteSecurityPolicy error = %v, wantErr %v", err, tt.wantErr)
			}
			assert.Equal(t, tt.wantSecurityPolicyStoreCount, len(fakeService.securityPolicyStore.ListKeys()))
			assert.Equal(t, tt.wantRuleStoreCount, len(fakeService.ruleStore.ListKeys()))
			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))
		})
	}
}

func Test_deleteT1SecurityPolicy(t *testing.T) {
	spPath := "/infra/domains/k8scl-one/"

	type args struct {
		uid        types.UID
		createdFor string
	}
	tests := []struct {
		name                         string
		prepareFunc                  func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                         args
		inputPolicy                  *model.SecurityPolicy
		wantErr                      bool
		wantSecurityPolicyStoreCount int
		wantRuleStoreCount           int
		wantGroupStoreCount          int
		wantProjectGroupStoreCount   int
		wantProjectShareStoreCount   int
		wantInfraGroupStoreCount     int
		wantInfraShareStoreCount     int
	}{
		{
			name: "success deleteT1SecurityPolicy",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "sp_uidA_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyCRUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				msrcGId := "sp_uidA_1_src"
				g = make([]model.Group, 0)
				g2 := &g
				srcGroup := model.Group{
					Id:   &msrcGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g2 = append(*g2, srcGroup)
				assert.NoError(t, s.groupStore.Apply(g2))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			inputPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             common.String("sp_uidA"),
				Scope:          []string{"/infra/domains/k8scl-one/groups/sp_uidA_scope"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &ruleNameWithPodSelector00,
						Id:                &ruleID0,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              basicTags,
					},
					{
						DisplayName:       &ruleNameWithNsSelector00,
						Id:                &ruleID1,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"/infra/domains/k8scl-one/groups/groups/sp_uidA_1_src"},
						Action:            &nsxRuleActionAllow,
						Tags:              basicTags,
					},
				},
				Tags: basicTags,
				Path: &spPath,
			},
			wantErr:                      false,
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          0,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
		{
			name: "error deleteT1SecurityPolicy",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "sp_uidA_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyCRUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			inputPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             common.String("sp_uidA"),
				Scope:          []string{"/infra/domains/k8scl-one/groups/groups/sp_uidA_scope"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &ruleNameWithPodSelector00,
						Id:                &ruleID0,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              basicTags,
					},
				},
				Tags: basicTags,
				Path: &spPath,
			},
			wantErr:                      true,
			wantSecurityPolicyStoreCount: 1,
			wantRuleStoreCount:           1,
			wantGroupStoreCount:          1,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeService := fakeSecurityPolicyService()
			fakeService.NSXConfig.EnableVPCNetwork = false
			fakeService.VPCMode = false
			fakeService.setUpStore(common.TagScopeSecurityPolicyCRUID, false)

			assert.NoError(t, fakeService.securityPolicyStore.Apply(tt.inputPolicy))
			assert.NoError(t, fakeService.ruleStore.Apply(&tt.inputPolicy.Rules))

			patches := tt.prepareFunc(t, fakeService)
			defer patches.Reset()

			if err := fakeService.deleteT1SecurityPolicy(tt.args.uid); (err != nil) != tt.wantErr {
				t.Errorf("deleteT1SecurityPolicy error = %v, wantErr %v", err, tt.wantErr)
			}
			assert.Equal(t, tt.wantSecurityPolicyStoreCount, len(fakeService.securityPolicyStore.ListKeys()))
			assert.Equal(t, tt.wantRuleStoreCount, len(fakeService.ruleStore.ListKeys()))
			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))
		})
	}
}

func Test_deleteVPCSecurityPolicy(t *testing.T) {
	spPath := "/orgs/default/projects/projectQuality/vpcs/vpc1"

	type args struct {
		uid        types.UID
		createdFor string
	}
	tests := []struct {
		name                         string
		prepareFunc                  func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                         args
		inputPolicy                  *model.SecurityPolicy
		wantErr                      bool
		wantSecurityPolicyStoreCount int
		wantRuleStoreCount           int
		wantGroupStoreCount          int
		wantProjectGroupStoreCount   int
		wantProjectShareStoreCount   int
		wantInfraGroupStoreCount     int
		wantInfraShareStoreCount     int
	}{
		{
			name: "success deleteVPCSecurityPolicy",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "spA_uidA_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				mProjGId := "spA_uidA_2c822e90_src"
				g = make([]model.Group, 0)
				g2 := &g
				projectGroup := model.Group{
					Id:   &mProjGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g2 = append(*g2, projectGroup)
				assert.NoError(t, s.projectGroupStore.Apply(g2))

				mSId := "share_projectQuality_group_spA_uidA_2c822e90_src"
				sh := make([]model.Share, 0)
				s1 := &sh
				projectShare := model.Share{
					Id:         &mSId,
					Tags:       []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith: []string{"/org/default/project/projectQuality/vpcs/vpc1"},
				}
				*s1 = append(*s1, projectShare)
				assert.NoError(t, s.projectShareStore.Apply(s1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.VPCSecurityClient, "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			inputPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             common.String("spA_uidA"),
				Scope:          []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/spA_uidA_scope"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &ruleNameWithPodSelector00,
						Id:                &ruleID0,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
					{
						DisplayName:       &ruleNameWithNsSelector00,
						Id:                &ruleID1,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"/orgs/default/projects/projectQuality/infra/domains/default/groups/spA_uidA_2c822e90_src"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
				},
				Tags: vpcBasicTags,
				Path: &spPath,
			},
			wantErr:                      false,
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          0,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
		{
			name: "error deleteVPCSecurityPolicy in deleting security policy",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "sp_uidA_2c822e99_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.VPCSecurityClient, "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			inputPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             common.String("spA_uidA"),
				Scope:          []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/spA_uidA_scope"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &ruleNameWithPodSelector00,
						Id:                &ruleID0,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
				},
				Tags: vpcBasicTags,
				Path: &spPath,
			},
			wantErr:                      true,
			wantSecurityPolicyStoreCount: 1,
			wantRuleStoreCount:           1,
			wantGroupStoreCount:          1,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
		{
			name: "error deleteVPCSecurityPolicy in deleting groups",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "sp_uidA_2c822e99_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.VPCSecurityClient, "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})

				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			inputPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             common.String("spA_uidA"),
				Scope:          []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/spA_uidA_scope"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &ruleNameWithPodSelector00,
						Id:                &ruleID0,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
				},
				Tags: vpcBasicTags,
				Path: &spPath,
			},
			wantErr:                      false, // In this case, the error is logged but not returned
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          1,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService := fakeSecurityPolicyService()
			mockVPCService := mock.MockVPCServiceProvider{}
			fakeService.vpcService = &mockVPCService
			fakeService.NSXConfig.EnableVPCNetwork = true
			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			assert.NoError(t, fakeService.securityPolicyStore.Apply(tt.inputPolicy))
			assert.NoError(t, fakeService.ruleStore.Apply(&tt.inputPolicy.Rules))

			patches := tt.prepareFunc(t, fakeService)
			patches.ApplyMethod(reflect.TypeOf(fakeService.vpcService), "IsDefaultNSXProject",
				func(_ *mock.MockVPCServiceProvider, orgID, projectID string) (bool, error) {
					return false, nil
				})
			defer patches.Reset()

			if err := fakeService.deleteVPCSecurityPolicy(tt.args.uid, false, tt.args.createdFor); (err != nil) != tt.wantErr {
				t.Errorf("deleteVPCSecurityPolicy error = %v, wantErr %v", err, tt.wantErr)
			}
			assert.Equal(t, tt.wantSecurityPolicyStoreCount, len(fakeService.securityPolicyStore.ListKeys()))
			assert.Equal(t, tt.wantRuleStoreCount, len(fakeService.ruleStore.ListKeys()))
			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))
		})
	}
}

func Test_deleteVPCSecurityPolicyInDefaultProject(t *testing.T) {
	spPath := "/orgs/default/projects/default/vpcs/vpc1"

	type args struct {
		uid        types.UID
		createdFor string
	}
	tests := []struct {
		name                         string
		prepareFunc                  func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                         args
		inputPolicy                  *model.SecurityPolicy
		wantErr                      bool
		wantSecurityPolicyStoreCount int
		wantRuleStoreCount           int
		wantGroupStoreCount          int
		wantProjectGroupStoreCount   int
		wantProjectShareStoreCount   int
		wantInfraGroupStoreCount     int
		wantInfraShareStoreCount     int
	}{
		{
			name: "success deleteVPCSecurityPolicy for default project",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "spA_uidA_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				mInfraGId := "spA_uidA_2c822e90_src"
				g = make([]model.Group, 0)
				g2 := &g
				infraGroup := model.Group{
					Id:   &mInfraGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g2 = append(*g2, infraGroup)
				assert.NoError(t, s.infraGroupStore.Apply(g2))

				mSId := "share_default_group_spA_uidA_2c822e90_src"
				sh := make([]model.Share, 0)
				s1 := &sh
				infraShare := model.Share{
					Id:         &mSId,
					Tags:       []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith: []string{"/org/default/project/default"},
				}
				*s1 = append(*s1, infraShare)
				assert.NoError(t, s.infraShareStore.Apply(s1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.VPCSecurityClient, "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			inputPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             common.String("spA_uidA"),
				Scope:          []string{"/orgs/default/projects/default/vpcs/vpc1/groups/spA_uidA_scope"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &ruleNameWithPodSelector00,
						Id:                &ruleID0,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
					{
						DisplayName:       &ruleNameWithNsSelector00,
						Id:                &ruleID1,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"/infra/domains/default/groups/spA_uidA_2c822e90_src"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
				},
				Tags: vpcBasicTags,
				Path: &spPath,
			},
			wantErr:                      false,
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          0,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
		{
			name: "error deleteVPCSecurityPolicy in deleting security policy for default project",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "sp_uidA_2c822e99_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.VPCSecurityClient, "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			inputPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             common.String("spA_uidA"),
				Scope:          []string{"/orgs/default/projects/default/vpcs/vpc1/groups/spA_uidA_scope"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &ruleNameWithPodSelector00,
						Id:                &ruleID0,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
				},
				Tags: vpcBasicTags,
				Path: &spPath,
			},
			wantErr:                      true,
			wantSecurityPolicyStoreCount: 1,
			wantRuleStoreCount:           1,
			wantGroupStoreCount:          1,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
		{
			name: "error deleteVPCSecurityPolicy in deleting VPC group for default project",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "spA_uidA_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				mInfraGId := "spA_uidA_2c822e90_src"
				g = make([]model.Group, 0)
				g2 := &g
				infraGroup := model.Group{
					Id:   &mInfraGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g2 = append(*g2, infraGroup)
				assert.NoError(t, s.infraGroupStore.Apply(g2))

				mSId := "share_default_group_spA_uidA_2c822e90_src"
				sh := make([]model.Share, 0)
				s1 := &sh
				infraShare := model.Share{
					Id:         &mSId,
					Tags:       []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith: []string{"/org/default/project/default"},
				}
				*s1 = append(*s1, infraShare)
				assert.NoError(t, s.infraShareStore.Apply(s1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.VPCSecurityClient, "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			inputPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             common.String("spA_uidA"),
				Scope:          []string{"/orgs/default/projects/default/vpcs/vpc1/groups/spA_uidA_scope"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &ruleNameWithPodSelector00,
						Id:                &ruleID0,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
					{
						DisplayName:       &ruleNameWithNsSelector00,
						Id:                &ruleID1,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"/infra/domains/default/groups/spA_uidA_2c822e90_src"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
				},
				Tags: vpcBasicTags,
				Path: &spPath,
			},
			wantErr:                      false,
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          1,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     1,
			wantInfraShareStoreCount:     1,
		},
		{
			name: "error deleteVPCSecurityPolicy in deleting infra group for default project",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "spA_uidA_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				mInfraGId := "spA_uidA_2c822e90_src"
				g = make([]model.Group, 0)
				g2 := &g
				infraGroup := model.Group{
					Id:   &mInfraGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g2 = append(*g2, infraGroup)
				assert.NoError(t, s.infraGroupStore.Apply(g2))

				mSId := "share_default_group_spA_uidA_2c822e90_src"
				sh := make([]model.Share, 0)
				s1 := &sh
				infraShare := model.Share{
					Id:         &mSId,
					Tags:       []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith: []string{"/org/default/project/default"},
				}
				*s1 = append(*s1, infraShare)
				assert.NoError(t, s.infraShareStore.Apply(s1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.VPCSecurityClient, "Delete", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			inputPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             common.String("spA_uidA"),
				Scope:          []string{"/orgs/default/projects/default/vpcs/vpc1/groups/spA_uidA_scope"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &ruleNameWithPodSelector00,
						Id:                &ruleID0,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
					{
						DisplayName:       &ruleNameWithNsSelector00,
						Id:                &ruleID1,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"/infra/domains/default/groups/spA_uidA_2c822e90_src"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
				},
				Tags: vpcBasicTags,
				Path: &spPath,
			},
			wantErr:                      false,
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          1,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     1,
			wantInfraShareStoreCount:     1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService := fakeSecurityPolicyService()
			mockVPCService := mock.MockVPCServiceProvider{}
			fakeService.vpcService = &mockVPCService
			fakeService.NSXConfig.EnableVPCNetwork = true
			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			assert.NoError(t, fakeService.securityPolicyStore.Apply(tt.inputPolicy))
			assert.NoError(t, fakeService.ruleStore.Apply(&tt.inputPolicy.Rules))

			patches := tt.prepareFunc(t, fakeService)
			patches.ApplyMethod(reflect.TypeOf(fakeService.vpcService), "IsDefaultNSXProject",
				func(_ *mock.MockVPCServiceProvider, orgID, projectID string) (bool, error) {
					return true, nil
				})
			defer patches.Reset()

			if err := fakeService.deleteVPCSecurityPolicy(tt.args.uid, false, tt.args.createdFor); (err != nil) != tt.wantErr {
				t.Errorf("deleteVPCSecurityPolicy error = %v, wantErr %v", err, tt.wantErr)
			}
			assert.Equal(t, tt.wantSecurityPolicyStoreCount, len(fakeService.securityPolicyStore.ListKeys()))
			assert.Equal(t, tt.wantRuleStoreCount, len(fakeService.ruleStore.ListKeys()))
			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))
		})
	}
}

func Test_CreateOrUpdateSecurityPolicy(t *testing.T) {
	VPCInfo := make([]common.VPCResourceInfo, 1)
	VPCInfo[0].OrgID = "default"
	VPCInfo[0].ProjectID = "projectQuality"
	VPCInfo[0].VPCID = "vpc1"

	type args struct {
		spObj      *v1alpha1.SecurityPolicy
		createdFor string
	}
	tests := []struct {
		name                         string
		prepareFunc                  func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                         args
		expectedPolicy               *model.SecurityPolicy
		wantErr                      bool
		wantSecurityPolicyStoreCount int
		wantRuleStoreCount           int
		wantGroupStoreCount          int
		wantProjectGroupStoreCount   int
		wantProjectShareStoreCount   int
		wantInfraGroupStoreCount     int
		wantInfraShareStoreCount     int
	}{
		{
			name: "success CreateUpdateSecurityPolicy for VPC",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(s), "getVPCInfo",
					func(s *SecurityPolicyService, spNameSpace string) (*common.VPCResourceInfo, error) {
						return &VPCInfo[0], nil
					})

				patches.ApplyFuncSeq(nsxutil.IsLicensed, []gomonkey.OutputCell{{
					Values: gomonkey.Params{true},
					Times:  1,
				}})

				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})

				patches.ApplyMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
					func(s *common.Service, ns string) types.UID {
						return types.UID(tagValueNSUID)
					})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				spObj:      &spWithPodSelector,
			},
			expectedPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             &spID,
				SequenceNumber: &seq0,
				Rules:          []model.Rule{},
				Tags:           vpcBasicTags,
				Path:           ptr.To("/orgs/default/projects/projectQuality/vpcs/vpc1/security-policies/sp_uidA"),
			},
			wantErr:                      false,
			wantSecurityPolicyStoreCount: 1,
			wantRuleStoreCount:           2,
			wantGroupStoreCount:          2,
			wantProjectGroupStoreCount:   2,
			wantProjectShareStoreCount:   2,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
		{
			name: "Skip to create security policy since no license ",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				patches := gomonkey.ApplyFuncSeq(nsxutil.GetDFWLicense, []gomonkey.OutputCell{{
					Values: gomonkey.Params{false},
					Times:  1,
				}})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				spObj:      &spWithPodSelector,
			},
			expectedPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             &spID,
				SequenceNumber: &seq0,
				Rules:          []model.Rule{},
				Tags:           vpcBasicTags,
				Path:           ptr.To("/orgs/default/projects/projectQuality/vpcs/vpc1/security-policies/sp_uidA"),
			},
			wantErr:                      true,
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          0,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService := fakeSecurityPolicyService()
			fakeService.NSXConfig.EnableVPCNetwork = true
			mockVPCService := mock.MockVPCServiceProvider{}
			fakeService.vpcService = &mockVPCService
			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			patches := tt.prepareFunc(t, fakeService)
			patches.ApplyMethod(reflect.TypeOf(fakeService.vpcService), "IsDefaultNSXProject",
				func(_ *mock.MockVPCServiceProvider, orgID, projectID string) (bool, error) {
					return false, nil
				})
			patches.ApplyMethodSeq(fakeService.NSXClient.VPCSecurityClient, "Get", []gomonkey.OutputCell{{
				Values: gomonkey.Params{*(tt.expectedPolicy), nil},
				Times:  1,
			}})
			patches.ApplyPrivateMethod(reflect.TypeOf(fakeService), "checkSecurityPolicyRealizationState",
				func(s *SecurityPolicyService, sp *model.SecurityPolicy, spPath string) error {
					return nil
				})
			defer patches.Reset()

			if err := fakeService.CreateOrUpdateSecurityPolicy(tt.args.spObj); (err != nil) != tt.wantErr {
				t.Errorf("CreateOrUpdateSecurityPolicy error = %v, wantErr %v", err, tt.wantErr)
			}

			assert.Equal(t, tt.wantSecurityPolicyStoreCount, len(fakeService.securityPolicyStore.ListKeys()))
			assert.Equal(t, tt.wantRuleStoreCount, len(fakeService.ruleStore.ListKeys()))
			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))
		})
	}
}

func Test_CreateOrUpdateSecurityPolicyFromNetworkPolicy(t *testing.T) {
	VPCInfo := make([]common.VPCResourceInfo, 1)
	VPCInfo[0].OrgID = "default"
	VPCInfo[0].ProjectID = "projectQuality"
	VPCInfo[0].VPCID = "vpc1"

	tests := []struct {
		name                           string
		prepareFunc                    func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		npObj                          *networkingv1.NetworkPolicy
		expAllowPolicy                 *model.SecurityPolicy
		expIsolationPolicy             *model.SecurityPolicy
		wantSPStoreCountBeforeCreate   int
		wantRuleStoreCountBeforeCreate int
		wantErr                        bool
		wantSPStoreCount               int
		wantRuleStoreCount             int
		wantGroupStoreCount            int
		wantProjectGroupStoreCount     int
		wantProjectShareStoreCount     int
		wantInfraGroupStoreCount       int
		wantInfraShareStoreCount       int
	}{
		{
			name:  "success CreateUpdateSecurityPolicy From NetworkPolicy",
			npObj: &npWithNsSelecotr,
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(s), "getVPCInfo",
					func(s *SecurityPolicyService, spNameSpace string) (*common.VPCResourceInfo, error) {
						return &VPCInfo[0], nil
					})

				patches.ApplyFuncSeq(nsxutil.IsLicensed, []gomonkey.OutputCell{{
					Values: gomonkey.Params{true},
					Times:  1,
				}})

				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  2,
				}})

				patches.ApplyMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
					func(s *common.Service, ns string) types.UID {
						return types.UID(tagValueNSUID)
					})

				return patches
			},
			expAllowPolicy: &model.SecurityPolicy{
				DisplayName:    common.String("np-app-access"),
				Id:             common.String("np-app-access-allow_8cuq8"),
				Scope:          []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/np-app-access-allow-scope_aoqj8"},
				SequenceNumber: Int64(int64(common.PriorityNetworkPolicyAllowRule)),
				Rules:          []model.Rule{},
				Tags:           npAllowBasicTags,
				Path:           ptr.To("/orgs/default/projects/projectQuality/vpcs/vpc1/security-policies/np-app-access-allow_8cuq8"),
			},
			expIsolationPolicy: &model.SecurityPolicy{
				DisplayName:    common.String("np-app-access"),
				Id:             common.String("np-app-access-isolation_aoqj8"),
				Scope:          []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/np-app-access-isolation-scope_aoqj8"},
				SequenceNumber: Int64(int64(common.PriorityNetworkPolicyIsolationRule)),
				Rules:          []model.Rule{},
				Tags:           npIsolationBasicTags,
				Path:           ptr.To("/orgs/default/projects/projectQuality/vpcs/vpc1/security-policies/np-app-access-isolation_aoqj8"),
			},
			wantErr:                        false,
			wantSPStoreCountBeforeCreate:   0,
			wantRuleStoreCountBeforeCreate: 0,
			wantSPStoreCount:               2,
			wantRuleStoreCount:             4,
			wantGroupStoreCount:            2,
			wantProjectGroupStoreCount:     2,
			wantProjectShareStoreCount:     2,
			wantInfraGroupStoreCount:       0,
			wantInfraShareStoreCount:       0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService := fakeSecurityPolicyService()
			mockVPCService := mock.MockVPCServiceProvider{}
			fakeService.vpcService = &mockVPCService
			fakeService.NSXConfig.EnableVPCNetwork = true
			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			patches := tt.prepareFunc(t, fakeService)
			patches.ApplyMethod(reflect.TypeOf(fakeService.vpcService), "IsDefaultNSXProject",
				func(_ *mock.MockVPCServiceProvider, orgID, projectID string) (bool, error) {
					return false, nil
				})
			patches.ApplyMethodSeq(fakeService.NSXClient.VPCSecurityClient, "Get", []gomonkey.OutputCell{
				{
					Values: gomonkey.Params{*(tt.expAllowPolicy), nil},
					Times:  1, // First call returns expAllowPolicy
				},
				{
					Values: gomonkey.Params{*(tt.expIsolationPolicy), nil},
					Times:  1, // Second call returns expIsolationPolicy
				},
			})
			patches.ApplyPrivateMethod(reflect.TypeOf(fakeService), "checkSecurityPolicyRealizationState",
				func(s *SecurityPolicyService, sp *model.SecurityPolicy, spPath string) error {
					return nil
				})
			defer patches.Reset()

			assert.Equal(t, tt.wantSPStoreCountBeforeCreate, len(fakeService.securityPolicyStore.ListKeys()))
			assert.Equal(t, tt.wantRuleStoreCountBeforeCreate, len(fakeService.ruleStore.ListKeys()))

			if err := fakeService.CreateOrUpdateSecurityPolicy(tt.npObj); (err != nil) != tt.wantErr {
				t.Errorf("CreateOrUpdateSecurityPolicy error = %v, wantErr %v", err, tt.wantErr)
			}

			assert.Equal(t, tt.wantSPStoreCount, len(fakeService.securityPolicyStore.ListKeys()))
			assert.Equal(t, tt.wantRuleStoreCount, len(fakeService.ruleStore.ListKeys()))
			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))
		})
	}
}

func Test_createOrUpdateT1SecurityPolicy(t *testing.T) {
	config.SetMixedModeStateForTest(true, false)
	fakeService := fakeSecurityPolicyService()
	fakeService.NSXConfig.EnableVPCNetwork = false

	podSelectorRule0IDPort000 := fakeService.buildExpandedRuleID(&spWithPodSelector, 0, "", nil)
	podSelectorRule1IDPort000 := fakeService.buildExpandedRuleID(&spWithPodSelector, 1, "", nil)

	podSelectorRule0Name00, _ := fakeService.buildRuleDisplayName(&spWithPodSelector.Spec.Rules[0], common.ResourceTypeSecurityPolicy, nil)
	podSelectorRule1Name00, _ := fakeService.buildRuleDisplayName(&spWithPodSelector.Spec.Rules[1], common.ResourceTypeSecurityPolicy, nil)

	type args struct {
		spObj      *v1alpha1.SecurityPolicy
		createdFor string
	}
	tests := []struct {
		name                         string
		prepareFunc                  func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                         args
		expectedPolicy               *model.SecurityPolicy
		wantErr                      bool
		wantSecurityPolicyStoreCount int
		wantRuleStoreCount           int
		wantGroupStoreCount          int
		wantProjectGroupStoreCount   int
		wantProjectShareStoreCount   int
		wantInfraGroupStoreCount     int
		wantInfraShareStoreCount     int
	}{
		{
			name: "success createUpdateT1SecurityPolicy",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})

				patches.ApplyMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
					func(s *common.Service, ns string) types.UID {
						return types.UID(tagValueNSUID)
					})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				spObj:      &spWithPodSelector,
			},
			expectedPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             &spID,
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &podSelectorRule0Name00,
						Id:                &podSelectorRule0IDPort000,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              basicTags,
					},
					{
						DisplayName:       &podSelectorRule1Name00,
						Id:                &podSelectorRule1IDPort000,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              basicTags,
					},
				},
				Tags: basicTags,
			},
			wantErr:                      false,
			wantSecurityPolicyStoreCount: 1,
			wantRuleStoreCount:           2,
			wantGroupStoreCount:          4,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
		{
			name: "error createUpdateT1SecurityPolicy",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				patches := gomonkey.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})
				patches.ApplyMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
					func(s *common.Service, ns string) types.UID {
						return types.UID(tagValueNSUID)
					})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				spObj:      &spWithPodSelector,
			},
			expectedPolicy:               &model.SecurityPolicy{},
			wantErr:                      true,
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          0,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyCRName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyCRUID

			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			patches := tt.prepareFunc(t, fakeService)
			patches.ApplyMethodSeq(fakeService.NSXClient.SecurityClient, "Get", []gomonkey.OutputCell{{
				Values: gomonkey.Params{*(tt.expectedPolicy), nil},
				Times:  1,
			}})
			defer patches.Reset()

			if err := fakeService.createOrUpdateT1SecurityPolicy(tt.args.spObj, tt.args.createdFor); (err != nil) != tt.wantErr {
				t.Errorf("createOrUpdateT1SecurityPolicy error = %v, wantErr %v", err, tt.wantErr)
			}

			assert.Equal(t, tt.wantSecurityPolicyStoreCount, len(fakeService.securityPolicyStore.ListKeys()))
			assert.Equal(t, tt.wantRuleStoreCount, len(fakeService.ruleStore.ListKeys()))
			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))
		})
	}
}

func setupNonDefaultProjectPolicy(t *testing.T) (*SecurityPolicyService, *v1alpha1.SecurityPolicy) {
	t.Helper()
	service := fakeSecurityPolicyService()
	service.VPCMode = true
	service.NSXClient.Cluster = &nsx.Cluster{}
	service.NSXConfig.NsxConfig = &config.NsxConfig{VpcWcpEnhance: ptr.To(true)}
	service.setUpStore(common.TagScopeSecurityPolicyUID, false)

	info := common.VPCResourceInfo{OrgID: "default", ProjectID: "project-one", VPCID: "vpc-one"}
	provider := &mock.MockVPCServiceProvider{}
	provider.On("ListVPCInfo", "ns1").Return([]common.VPCResourceInfo{info})
	provider.On("IsDefaultNSXProject", info.OrgID, info.ProjectID).Return(false, nil)
	service.vpcService = provider

	patches := gomonkey.ApplyMethodReturn(service.NSXClient, "NSXCheckVersion", true)
	patches.ApplyMethodReturn(&service.Service, "GetNamespaceUID", types.UID("namespace-uid"))
	t.Cleanup(patches.Reset)

	policy := &v1alpha1.SecurityPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "policy", UID: "policy-uid"},
		Spec: v1alpha1.SecurityPolicySpec{
			AppliedTo: []v1alpha1.SecurityPolicyTarget{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "server"}}}},
			Rules: []v1alpha1.SecurityPolicyRule{{
				Action: &allowAction, Direction: &directionIn,
				From: []v1alpha1.SecurityPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "one"}}}},
			}},
		},
	}
	return service, policy
}

func TestNativePeerGroupRejectionIsReported(t *testing.T) {
	service, policy := setupNonDefaultProjectPolicy(t)
	rejection := errors.New("nsx error code: 500059, message: Member type used across all conditions in a nested expression should be of compatible type")
	patches := gomonkey.ApplyMethodReturn(service.NSXClient.InfraClient, "Patch", rejection)
	t.Cleanup(patches.Reset)

	for _, name := range []string{"first", "second"} {
		policy.Name, policy.UID = name, types.UID(name)
		require.ErrorIs(t, service.createOrUpdateVPCSecurityPolicy(policy, common.ResourceTypeSecurityPolicy), rejection)
		require.True(t, service.isNamespaceGroupSupported())
	}
	require.Empty(t, service.securityPolicyStore.ListKeys())
	require.Empty(t, service.projectGroupStore.ListKeys())
}

func TestNonDefaultProjectPeerGroupUpgrade(t *testing.T) {
	service, policy := setupNonDefaultProjectPolicy(t)
	service.NSXConfig.NsxConfig.VpcWcpEnhance = ptr.To(false)
	info, err := service.getVPCInfo(policy.Namespace)
	require.NoError(t, err)
	storedPolicy, _, _, err := service.buildSecurityPolicy(policy, common.ResourceTypeSecurityPolicy, info, false)
	require.NoError(t, err)
	storedPolicy.Path = ptr.To(info.GetVPCPath() + "/security-policies/" + *storedPolicy.Id)
	storedPolicy.Rules = nil // GET returns the policy without its child rules.
	patches := gomonkey.ApplyMethodReturn(service.NSXClient.VPCSecurityClient, "Get", *storedPolicy, nil)
	patches.ApplyPrivateMethod(service, "checkSecurityPolicyRealizationState", func(*SecurityPolicyService, *model.SecurityPolicy, string) error { return nil })
	t.Cleanup(patches.Reset)

	reconcile := func() error {
		return service.createOrUpdateVPCSecurityPolicy(policy, common.ResourceTypeSecurityPolicy)
	}
	require.NoError(t, reconcile())
	owner := string(policy.UID)
	index := common.TagScopeSecurityPolicyUID
	oldGroups := service.projectGroupStore.GetByIndex(index, owner)
	oldShares := service.projectShareStore.GetByIndex(index, owner)
	require.Len(t, oldGroups, 1)
	require.Len(t, oldShares, 1)
	oldRules := service.ruleStore.GetByIndex(index, owner)
	require.Len(t, oldRules, 1)
	require.Equal(t, []string{*oldGroups[0].Path}, oldRules[0].SourceGroups)

	// Capture the actual Project subtree. Its deletions must be in the same
	// OrgRoot patch as the rule that now references the Infra group.
	group, share := *oldGroups[0], *oldShares[0]
	otherTags := []model.Tag{{Scope: ptr.To(index), Tag: ptr.To("other-uid")}}
	require.NoError(t, service.projectGroupStore.Add(&model.Group{Id: ptr.To("other-group"), Tags: otherTags}))
	require.NoError(t, service.projectShareStore.Add(&model.Share{Id: ptr.To("other-share"), Tags: otherTags}))
	group.MarkedForDelete, share.MarkedForDelete = ptr.To(true), ptr.To(true)
	expectedDeletes, err := service.wrapHierarchyProjectResources([]model.Share{share}, []model.Group{group})
	require.NoError(t, err)
	var calls []string
	patches.ApplyMethodFunc(service.NSXClient.InfraClient, "Patch", func(model.Infra, *bool) error {
		calls = append(calls, "infra")
		return nil
	})
	orgError := errors.New("updating rule references failed")
	patches.ApplyMethodFunc(service.NSXClient.OrgRootClient, "Patch", func(root model.OrgRoot, _ *bool) error {
		calls = append(calls, "org")
		org, errs := NewConverter().ConvertToGolang(root.Children[0], model.ChildResourceReferenceBindingType())
		require.Empty(t, errs)
		project, errs := NewConverter().ConvertToGolang(org.(model.ChildResourceReference).Children[0], model.ChildResourceReferenceBindingType())
		require.Empty(t, errs)
		projectRef := project.(model.ChildResourceReference)
		require.Equal(t, info.ProjectID, *projectRef.Id)
		require.Contains(t, projectRef.Children, expectedDeletes[0])
		return orgError
	})

	service.NSXConfig.NsxConfig.VpcWcpEnhance = ptr.To(true)
	require.ErrorIs(t, reconcile(), orgError)
	require.Equal(t, []string{"infra", "org"}, calls)
	require.Len(t, service.projectGroupStore.GetByIndex(index, owner), 1)
	require.Len(t, service.projectShareStore.GetByIndex(index, owner), 1)
	require.Nil(t, oldGroups[0].MarkedForDelete)
	require.Nil(t, oldShares[0].MarkedForDelete)

	orgError = nil
	calls = nil
	require.NoError(t, reconcile())
	require.Equal(t, []string{"infra", "org"}, calls)
	require.Empty(t, service.projectGroupStore.GetByIndex(index, owner))
	require.Empty(t, service.projectShareStore.GetByIndex(index, owner))
	groups := service.infraGroupStore.GetByIndex(index, owner)
	shares := service.infraShareStore.GetByIndex(index, owner)
	require.Len(t, groups, 1)
	require.Len(t, shares, 1)
	require.Equal(t, "/infra/domains/default/groups/"+*groups[0].Id, *groups[0].Path)
	require.Equal(t, []string{"/orgs/" + info.OrgID + "/projects/" + info.ProjectID}, shares[0].SharedWith)
	rules := service.ruleStore.GetByIndex(index, owner)
	require.Len(t, rules, 1)
	require.Equal(t, []string{*groups[0].Path}, rules[0].SourceGroups)

	// Restarting after an older upgrade can leave only a Project group.
	// It must still be removed when the desired policy and Infra scope match.
	require.NoError(t, service.projectGroupStore.Add(oldGroups[0]))
	expectedDeletes, err = service.wrapHierarchyProjectResources(nil, []model.Group{group})
	require.NoError(t, err)
	calls = nil
	require.NoError(t, reconcile())
	require.Equal(t, []string{"org"}, calls)
	require.Empty(t, service.projectGroupStore.GetByIndex(index, owner))
	require.Len(t, service.infraGroupStore.GetByIndex(index, owner), 1)

	calls = nil
	require.NoError(t, reconcile())
	require.Empty(t, calls)
	require.Equal(t, []string{"other-group"}, service.projectGroupStore.ListKeys())
	require.Equal(t, []string{"other-share"}, service.projectShareStore.ListKeys())
}

func Test_createOrUpdateVPCSecurityPolicy(t *testing.T) {
	config.SetMixedModeStateForTest(false, true)
	VPCInfo := make([]common.VPCResourceInfo, 1)
	VPCInfo[0].OrgID = "default"
	VPCInfo[0].ProjectID = "projectQuality"
	VPCInfo[0].VPCID = "vpc1"

	fakeService := fakeSecurityPolicyService()
	fakeService.NSXConfig.EnableVPCNetwork = true
	mockVPCService := mock.MockVPCServiceProvider{}
	fakeService.vpcService = &mockVPCService

	podSelectorRule0IDPort000 := fakeService.buildExpandedRuleID(&spWithPodSelector, 0, "", nil)
	podSelectorRule1IDPort000 := fakeService.buildExpandedRuleID(&spWithPodSelector, 1, "", nil)

	podSelectorRule0Name00, _ := fakeService.buildRuleDisplayName(&spWithPodSelector.Spec.Rules[0], common.ResourceTypeSecurityPolicy, nil)
	podSelectorRule1Name00, _ := fakeService.buildRuleDisplayName(&spWithPodSelector.Spec.Rules[1], common.ResourceTypeSecurityPolicy, nil)

	type args struct {
		spObj      *v1alpha1.SecurityPolicy
		createdFor string
	}
	tests := []struct {
		name                         string
		prepareFunc                  func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                         args
		expectedPolicy               *model.SecurityPolicy
		wantErr                      bool
		wantSecurityPolicyStoreCount int
		wantRuleStoreCount           int
		wantGroupStoreCount          int
		wantProjectGroupStoreCount   int
		wantProjectShareStoreCount   int
		wantInfraGroupStoreCount     int
		wantInfraShareStoreCount     int
	}{
		{
			name: "success createUpdateVPCSecurityPolicy",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(s), "getVPCInfo",
					func(s *SecurityPolicyService, spNameSpace string) (*common.VPCResourceInfo, error) {
						return &VPCInfo[0], nil
					})

				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})

				patches.ApplyMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
					func(s *common.Service, ns string) types.UID {
						return types.UID(tagValueNSUID)
					})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				spObj:      &spWithPodSelector,
			},
			expectedPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             &spID,
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &podSelectorRule0Name00,
						Id:                &podSelectorRule0IDPort000,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
					{
						DisplayName:       &podSelectorRule1Name00,
						Id:                &podSelectorRule1IDPort000,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
				},
				Tags: vpcBasicTags,
				Path: ptr.To("/orgs/default/projects/projectQuality/vpcs/vpc1/security-policies/sp_uidA"),
			},
			wantErr:                      false,
			wantSecurityPolicyStoreCount: 1,
			wantRuleStoreCount:           2,
			wantGroupStoreCount:          2,
			wantProjectGroupStoreCount:   2,
			wantProjectShareStoreCount:   2,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
		{
			name: "error createUpdateVPCSecurityPolicy",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(s), "getVPCInfo",
					func(s *SecurityPolicyService, spNameSpace string) (*common.VPCResourceInfo, error) {
						return &VPCInfo[0], nil
					})

				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})

				patches.ApplyMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
					func(s *common.Service, ns string) types.UID {
						return types.UID(tagValueNSUID)
					})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				spObj:      &spWithPodSelector,
			},
			expectedPolicy:               &model.SecurityPolicy{},
			wantErr:                      true,
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          0,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			patches := tt.prepareFunc(t, fakeService)
			patches.ApplyMethod(reflect.TypeOf(fakeService.vpcService), "IsDefaultNSXProject",
				func(_ *mock.MockVPCServiceProvider, orgID, projectID string) (bool, error) {
					return false, nil
				})
			patches.ApplyMethodSeq(fakeService.NSXClient.VPCSecurityClient, "Get", []gomonkey.OutputCell{{
				Values: gomonkey.Params{*(tt.expectedPolicy), nil},
				Times:  1,
			}})
			patches.ApplyPrivateMethod(reflect.TypeOf(fakeService), "checkSecurityPolicyRealizationState",
				func(s *SecurityPolicyService, sp *model.SecurityPolicy, spPath string) error {
					return nil
				})
			defer patches.Reset()

			if err := fakeService.createOrUpdateVPCSecurityPolicy(tt.args.spObj, tt.args.createdFor); (err != nil) != tt.wantErr {
				t.Errorf("createOrUpdateVPCSecurityPolicy error = %v, wantErr %v", err, tt.wantErr)
			}

			assert.Equal(t, tt.wantSecurityPolicyStoreCount, len(fakeService.securityPolicyStore.ListKeys()))
			assert.Equal(t, tt.wantRuleStoreCount, len(fakeService.ruleStore.ListKeys()))
			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))
		})
	}
}

func Test_createOrUpdateVPCSecurityPolicyInDefaultProject(t *testing.T) {
	config.SetMixedModeStateForTest(false, true)
	VPCInfo := make([]common.VPCResourceInfo, 1)
	VPCInfo[0].OrgID = "default"
	VPCInfo[0].ProjectID = "default"
	VPCInfo[0].VPCID = "vpc1"

	fakeService := fakeSecurityPolicyService()
	fakeService.NSXConfig.EnableVPCNetwork = true
	mockVPCService := mock.MockVPCServiceProvider{}
	fakeService.vpcService = &mockVPCService

	podSelectorRule0IDPort000 := fakeService.buildExpandedRuleID(&spWithPodSelector, 0, "", nil)
	podSelectorRule1IDPort000 := fakeService.buildExpandedRuleID(&spWithPodSelector, 1, "", nil)

	podSelectorRule0Name00, _ := fakeService.buildRuleDisplayName(&spWithPodSelector.Spec.Rules[0], common.ResourceTypeSecurityPolicy, nil)
	podSelectorRule1Name00, _ := fakeService.buildRuleDisplayName(&spWithPodSelector.Spec.Rules[1], common.ResourceTypeSecurityPolicy, nil)

	type args struct {
		spObj      *v1alpha1.SecurityPolicy
		createdFor string
	}
	tests := []struct {
		name                         string
		prepareFunc                  func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                         args
		expectedPolicy               *model.SecurityPolicy
		wantErr                      bool
		wantSecurityPolicyStoreCount int
		wantRuleStoreCount           int
		wantGroupStoreCount          int
		wantProjectGroupStoreCount   int
		wantProjectShareStoreCount   int
		wantInfraGroupStoreCount     int
		wantInfraShareStoreCount     int
	}{
		{
			name: "success createUpdateVPCSecurityPolicy in default project",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(s), "getVPCInfo",
					func(s *SecurityPolicyService, spNameSpace string) (*common.VPCResourceInfo, error) {
						return &VPCInfo[0], nil
					})

				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})

				patches.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})

				patches.ApplyMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
					func(s *common.Service, ns string) types.UID {
						return types.UID(tagValueNSUID)
					})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				spObj:      &spWithPodSelector,
			},
			expectedPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             &spID,
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       &podSelectorRule0Name00,
						Id:                &podSelectorRule0IDPort000,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
					{
						DisplayName:       &podSelectorRule1Name00,
						Id:                &podSelectorRule1IDPort000,
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						Tags:              vpcBasicTags,
					},
				},
				Tags: vpcBasicTags,
				Path: ptr.To("/orgs/default/projects/default/vpcs/vpc1/security-policies/sp_uidA"),
			},
			wantErr:                      false,
			wantSecurityPolicyStoreCount: 1,
			wantRuleStoreCount:           2,
			wantGroupStoreCount:          2,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     2,
			wantInfraShareStoreCount:     2,
		},
		{
			name: "error createUpdateVPCSecurityPolicy in default project",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(s), "getVPCInfo",
					func(s *SecurityPolicyService, spNameSpace string) (*common.VPCResourceInfo, error) {
						return &VPCInfo[0], nil
					})

				patches.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})

				patches.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})

				patches.ApplyPrivateMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
					func(s *common.Service, ns string) types.UID {
						return types.UID(tagValueNSUID)
					})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				spObj:      &spWithPodSelector,
			},
			expectedPolicy:               &model.SecurityPolicy{},
			wantErr:                      true,
			wantSecurityPolicyStoreCount: 0,
			wantRuleStoreCount:           0,
			wantGroupStoreCount:          0,
			wantProjectGroupStoreCount:   0,
			wantProjectShareStoreCount:   0,
			wantInfraGroupStoreCount:     0,
			wantInfraShareStoreCount:     0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			patches := tt.prepareFunc(t, fakeService)
			patches.ApplyMethod(reflect.TypeOf(fakeService.vpcService), "IsDefaultNSXProject",
				func(_ *mock.MockVPCServiceProvider, orgID, projectID string) (bool, error) {
					return true, nil
				})
			patches.ApplyMethodSeq(fakeService.NSXClient.VPCSecurityClient, "Get", []gomonkey.OutputCell{{
				Values: gomonkey.Params{*(tt.expectedPolicy), nil},
				Times:  1,
			}})
			patches.ApplyPrivateMethod(reflect.TypeOf(fakeService), "checkSecurityPolicyRealizationState", func(_ *SecurityPolicyService, sp *model.SecurityPolicy, spPath string) error {
				return nil
			})
			defer patches.Reset()

			if err := fakeService.createOrUpdateVPCSecurityPolicy(tt.args.spObj, tt.args.createdFor); (err != nil) != tt.wantErr {
				t.Errorf("createOrUpdateVPCSecurityPolicy error = %v, wantErr %v", err, tt.wantErr)
			}

			assert.Equal(t, tt.wantSecurityPolicyStoreCount, len(fakeService.securityPolicyStore.ListKeys()))
			assert.Equal(t, tt.wantRuleStoreCount, len(fakeService.ruleStore.ListKeys()))
			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))
		})
	}
}

func Test_GetFinalSecurityPolicyResourceForT1(t *testing.T) {
	config.SetMixedModeStateForTest(true, false)
	fakeService := fakeSecurityPolicyService()

	type args struct {
		spObj      *v1alpha1.SecurityPolicy
		createdFor string
	}
	tests := []struct {
		name                      string
		prepareFunc               func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                      args
		expectedPolicy            *model.SecurityPolicy
		wantErr                   bool
		wantSecurityPolicyChanged bool
		wantRuleStoreCount        int
		wantGroupStoreCount       int
		wantShareStoreCount       int
		wantShareGroupStoreCount  int
	}{
		{
			name: "GetFinalSecurityPolicyResourceForT1",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				s.NSXConfig.EnableVPCNetwork = false

				patches := gomonkey.ApplyMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
					func(s *common.Service, ns string) types.UID {
						return types.UID(tagValueNSUID)
					})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				spObj:      &spWithPodSelector,
			},
			expectedPolicy: &model.SecurityPolicy{
				DisplayName:    &spName,
				Id:             &spID,
				Scope:          []string{"/infra/domains/k8scl-one/groups/sp_uidA_scope"},
				SequenceNumber: &seq0,
				Rules:          []model.Rule{},
				Tags:           basicTags,
			},
			wantErr:                   false,
			wantSecurityPolicyChanged: true,
			wantRuleStoreCount:        2,
			wantGroupStoreCount:       4,
			wantShareStoreCount:       0,
			wantShareGroupStoreCount:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyCRName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyCRUID

			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			patches := tt.prepareFunc(t, fakeService)
			defer patches.Reset()

			var finalSecurityPolicy *model.SecurityPolicy
			var finalGroups []model.Group
			var shares vpcShareResources
			var isChanged bool
			var err error

			if finalSecurityPolicy, finalGroups, shares, isChanged, err = fakeService.getFinalSecurityPolicyResource(tt.args.spObj, tt.args.createdFor, nil, false); (err != nil) != tt.wantErr {
				t.Errorf("getFinalSecurityPolicyResource error = %v, wantErr %v", err, tt.wantErr)
			}

			assert.Equal(t, *tt.expectedPolicy.Id, *finalSecurityPolicy.Id)
			assert.Equal(t, tt.expectedPolicy.Scope[0], finalSecurityPolicy.Scope[0])
			assert.Equal(t, true, isChanged)
			assert.Equal(t, tt.wantGroupStoreCount, len(finalGroups))
			assert.Equal(t, tt.wantRuleStoreCount, len(finalSecurityPolicy.Rules))

			if fakeService.NSXConfig.EnableVPCNetwork {
				assert.Equal(t, tt.wantShareStoreCount, len(shares.project.shares))
				assert.Equal(t, tt.wantShareGroupStoreCount, len(shares.project.groups))
			} else {
				assert.Equal(t, vpcShareResources{}, shares)
			}
		})
	}
}

func Test_GetFinalSecurityPolicyResourceForVPC(t *testing.T) {
	config.SetMixedModeStateForTest(false, true)
	VPCInfo := make([]common.VPCResourceInfo, 1)
	VPCInfo[0].OrgID = "default"
	VPCInfo[0].ProjectID = "projectQuality"
	VPCInfo[0].VPCID = "vpc1"

	fakeService := fakeSecurityPolicyService()
	mockVPCService := mock.MockVPCServiceProvider{}
	fakeService.vpcService = &mockVPCService

	serviceEntry := getRuleServiceEntries(53, 0, "UDP")

	ruleTags1 := appendRuleIDAndHashTags(vpcBasicTags, "1e510e8ad94c103f4727e2bfc28bc637cb752831", "spA-1e510e8ad94c103f4727e2bfc28bc637cb752831_re0bz")
	ruleTags2 := appendRuleIDAndHashTags(vpcBasicTags, "304ea84a85a12eae03f799a546ec5bfe1ffaaa64", "spA-304ea84a85a12eae03f799a546ec5bfe1ffaaa64_re0bz")

	type args struct {
		spObj      *v1alpha1.SecurityPolicy
		createdFor string
	}
	tests := []struct {
		name                      string
		prepareFunc               func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                      args
		expectedPolicy            *model.SecurityPolicy
		wantErr                   bool
		wantSecurityPolicyChanged bool
		wantRuleStoreCount        int
		wantGroupStoreCount       int
		wantShareStoreCount       int
		wantShareGroupStoreCount  int
	}{
		{
			name: "GetFinalSecurityPolicyResourceForVPCMode",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				s.NSXConfig.EnableVPCNetwork = true

				common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
				common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

				patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
					func(s *common.Service, ns string) types.UID {
						return types.UID(tagValueNSUID)
					})

				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				spObj:      &spWithPodSelector,
			},
			expectedPolicy: &model.SecurityPolicy{
				DisplayName:    common.String("spA"),
				Id:             common.String("spA_re0bz"),
				Scope:          []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/spA-scope_re0bz"},
				SequenceNumber: &seq0,
				Rules: []model.Rule{
					{
						DisplayName:       common.String("rule-with-pod-ns-selector_ingress_allow"),
						Id:                common.String("spA-1e510e8ad94c103f4727e2bfc28bc637cb752831_re0bz_all"),
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/spA-1e510e8ad94c103f4727e2bfc28bc637cb752831-scope_re0bz"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"/orgs/default/projects/projectQuality/infra/domains/default/groups/spA-1e510e8ad94c103f4727e2bfc28bc637cb752831-src_re0bz"},
						Action:            &nsxRuleActionAllow,
						Tags:              ruleTags1,
					},
					{
						DisplayName:       common.String("rule-with-ns-selector_ingress_allow"),
						Id:                common.String("spA-304ea84a85a12eae03f799a546ec5bfe1ffaaa64_re0bz_53"),
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"/orgs/default/projects/projectQuality/infra/domains/default/groups/spA-304ea84a85a12eae03f799a546ec5bfe1ffaaa64-src_re0bz"},
						Action:            &nsxRuleActionAllow,
						ServiceEntries:    []*data.StructValue{serviceEntry},
						Tags:              ruleTags2,
					},
				},
				Tags: vpcBasicTags,
			},
			wantErr:                   false,
			wantSecurityPolicyChanged: true,
			wantRuleStoreCount:        2,
			wantGroupStoreCount:       2,
			wantShareStoreCount:       2,
			wantShareGroupStoreCount:  2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			patches := tt.prepareFunc(t, fakeService)
			defer patches.Reset()

			var finalSecurityPolicy *model.SecurityPolicy
			var finalGroups []model.Group
			var shares vpcShareResources
			var isChanged bool
			var err error

			if finalSecurityPolicy, finalGroups, shares, isChanged, err = fakeService.getFinalSecurityPolicyResource(tt.args.spObj, tt.args.createdFor, &VPCInfo[0], false); (err != nil) != tt.wantErr {
				t.Errorf("getFinalSecurityPolicyResource error = %v, wantErr %v", err, tt.wantErr)
			}

			assert.Equal(t, *tt.expectedPolicy.Id, *finalSecurityPolicy.Id)
			assert.Equal(t, tt.expectedPolicy.Scope[0], finalSecurityPolicy.Scope[0])
			assert.Equal(t, true, isChanged)
			assert.Equal(t, tt.wantGroupStoreCount, len(finalGroups))
			assert.Equal(t, tt.wantRuleStoreCount, len(finalSecurityPolicy.Rules))

			if fakeService.NSXConfig.EnableVPCNetwork {
				assert.Equal(t, tt.wantShareStoreCount, len(shares.project.shares))
				assert.Equal(t, tt.wantShareGroupStoreCount, len(shares.project.groups))
			} else {
				assert.Equal(t, vpcShareResources{}, shares)
			}
			assert.ElementsMatch(t, tt.expectedPolicy.Rules, finalSecurityPolicy.Rules)
		})
	}
}

func Test_ConvertNetworkPolicyToInternalSecurityPolicies(t *testing.T) {
	VPCInfo := make([]common.VPCResourceInfo, 1)
	VPCInfo[0].OrgID = "default"
	VPCInfo[0].ProjectID = "projectQuality"
	VPCInfo[0].VPCID = "vpc1"

	fakeService := fakeSecurityPolicyService()
	fakeService.NSXConfig.EnableVPCNetwork = true
	mockVPCService := mock.MockVPCServiceProvider{}
	fakeService.vpcService = &mockVPCService

	tests := []struct {
		name                      string
		npObj                     *networkingv1.NetworkPolicy
		expPolicyAllowSection     *v1alpha1.SecurityPolicy
		expPolicyIsolationSection *v1alpha1.SecurityPolicy
	}{
		{
			name:  "Convert NetworkPolicy",
			npObj: &npWithNsSelecotr,
			expPolicyAllowSection: &v1alpha1.SecurityPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "np-app-access", UID: "uidNP_allow"},
				Spec: v1alpha1.SecurityPolicySpec{
					AppliedTo: []v1alpha1.SecurityPolicyTarget{
						{
							PodSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"role": "db"},
							},
						},
					},
					Rules: []v1alpha1.SecurityPolicyRule{
						{
							Action:    &allowAction,
							Direction: &directionIn,
							From: []v1alpha1.SecurityPolicyPeer{
								{
									PodSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{"app": "coffee"},
									},
								},
								{
									PodSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{},
									},
									NamespaceSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{"ns-name": "ns-3"},
									},
								},
							},
							Ports: []v1alpha1.SecurityPolicyPort{
								{
									Protocol: corev1.ProtocolTCP,
									Port:     intstr.IntOrString{Type: intstr.Int, IntVal: 6001},
								},
							},
						},
						{
							Action:    &allowAction,
							Direction: &directionOut,
							To: []v1alpha1.SecurityPolicyPeer{
								{
									PodSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{"app": "mysql"},
									},
								},
								{
									PodSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{},
									},
									NamespaceSelector: &metav1.LabelSelector{
										MatchLabels: map[string]string{"ns-name": "ns-2"},
									},
								},
							},
							Ports: []v1alpha1.SecurityPolicyPort{
								{
									Protocol: corev1.ProtocolTCP,
									Port:     intstr.IntOrString{Type: intstr.Int, IntVal: 3366},
								},
							},
						},
					},
					Priority: common.PriorityNetworkPolicyAllowRule,
				},
			},
			expPolicyIsolationSection: &v1alpha1.SecurityPolicy{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "np-app-access", UID: "uidNP_isolation"},
				Spec: v1alpha1.SecurityPolicySpec{
					AppliedTo: []v1alpha1.SecurityPolicyTarget{
						{
							PodSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{"role": "db"},
							},
						},
					},
					Rules: []v1alpha1.SecurityPolicyRule{
						{
							Action:    &allowDrop,
							Direction: &directionIn,
							Name:      "ingress_isolation",
						},
						{
							Action:    &allowDrop,
							Direction: &directionOut,
							Name:      "egress_isolation",
						},
					},
					Priority: common.PriorityNetworkPolicyIsolationRule,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			observedPolicy, err := fakeService.convertNetworkPolicyToInternalSecurityPolicies(tt.npObj)
			assert.Equal(t, nil, err)
			assert.Equal(t, 2, len(observedPolicy))
			assert.Equal(t, tt.expPolicyAllowSection, observedPolicy[0])
			assert.Equal(t, tt.expPolicyIsolationSection, observedPolicy[1])
		})
	}
}

func Test_GetFinalSecurityPolicyResourceFromNetworkPolicy(t *testing.T) {
	config.SetMixedModeStateForTest(false, true)
	VPCInfo := make([]common.VPCResourceInfo, 1)
	VPCInfo[0].OrgID = "default"
	VPCInfo[0].ProjectID = "projectQuality"
	VPCInfo[0].VPCID = "vpc1"

	fakeService := fakeSecurityPolicyService()
	fakeService.NSXConfig.EnableVPCNetwork = true
	mockVPCService := mock.MockVPCServiceProvider{}
	fakeService.vpcService = &mockVPCService

	ingressServiceEntry := getRuleServiceEntries(6001, 0, "TCP")
	egressServiceEntry := getRuleServiceEntries(3366, 0, "TCP")

	allowRuleTags1 := appendRuleIDAndHashTags(npAllowBasicTags, "411340818595b23e32e713f0737ff9ec3e777dd2", "np-app-access-allow-411340818595b23e32e713f0737ff9ec3e777dd2_aoqj8")
	allowRuleTags2 := appendRuleIDAndHashTags(npAllowBasicTags, "d66432a3d57a030336da5b01097ea3157436b396", "np-app-access-allow-d66432a3d57a030336da5b01097ea3157436b396_aoqj8")

	isolationRuleTags1 := appendRuleIDAndHashTags(npIsolationBasicTags, "114fed106ef3b5eae2a583f312435e84c02ca97f", "np-app-access-isolation-114fed106ef3b5eae2a583f312435e84c02ca97f_aoqj8")
	isolationRuleTags2 := appendRuleIDAndHashTags(npIsolationBasicTags, "8cae63abb024b98f33fcd199b0e9fd40552f8c15", "np-app-access-isolation-8cae63abb024b98f33fcd199b0e9fd40552f8c15_aoqj8")

	patches := gomonkey.ApplyMethod(reflect.TypeOf(&fakeService.Service), "GetNamespaceUID",
		func(s *common.Service, ns string) types.UID {
			return types.UID(tagValueNSUID)
		})
	defer patches.Reset()

	tests := []struct {
		name                                    string
		npObj                                   *networkingv1.NetworkPolicy
		expAllowPolicy                          *model.SecurityPolicy
		expIsolationPolicy                      *model.SecurityPolicy
		wantErr                                 bool
		wantSecurityPolicyChanged               bool
		wantSecurityPolicyStoreCount            int
		wantRuleStoreCount                      int
		wantAllowPolicyGroupStoreCount          int
		wantIsolationPolicyGroupStoreCount      int
		wantAllowPolicyShareStoreCount          int
		wantAllowPolicyShareGroupStoreCount     int
		wantIsolationPolicyShareStoreCount      int
		wantIsolationPolicyShareGroupStoreCount int
	}{
		{
			name:  "Get SecurityPolicy from NetworkPolicy",
			npObj: &npWithNsSelecotr,
			expAllowPolicy: &model.SecurityPolicy{
				DisplayName:    common.String("np-app-access"),
				Id:             common.String("np-app-access-allow_aoqj8"),
				Scope:          []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/np-app-access-allow-scope_aoqj8"},
				SequenceNumber: Int64(int64(common.PriorityNetworkPolicyAllowRule)),
				Rules: []model.Rule{
					{
						DisplayName:       common.String("TCP.6001_ingress_allow"),
						Id:                common.String("np-app-access-allow-411340818595b23e32e713f0737ff9ec3e777dd2_aoqj8_6001"),
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"/orgs/default/projects/projectQuality/infra/domains/default/groups/np-app-access-allow-411340818595b23e32e713f0737ff9ec3e777dd2-src_aoqj8"},
						Action:            &nsxRuleActionAllow,
						ServiceEntries:    []*data.StructValue{ingressServiceEntry},
						Tags:              allowRuleTags1,
					},
					{
						DisplayName:       common.String("TCP.3366_egress_allow"),
						Id:                common.String("np-app-access-allow-d66432a3d57a030336da5b01097ea3157436b396_aoqj8_3366"),
						DestinationGroups: []string{"/orgs/default/projects/projectQuality/infra/domains/default/groups/np-app-access-allow-d66432a3d57a030336da5b01097ea3157436b396-dst_aoqj8"},
						Direction:         &nsxRuleDirectionOut,
						Scope:             []string{"ANY"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionAllow,
						ServiceEntries:    []*data.StructValue{egressServiceEntry},
						Tags:              allowRuleTags2,
					},
				},
				Tags: npAllowBasicTags,
			},
			expIsolationPolicy: &model.SecurityPolicy{
				DisplayName:    common.String("np-app-access"),
				Id:             common.String("np-app-access-isolation_aoqj8"),
				Scope:          []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/np-app-access-isolation-scope_aoqj8"},
				SequenceNumber: Int64(int64(common.PriorityNetworkPolicyIsolationRule)),
				Rules: []model.Rule{
					{
						DisplayName:       common.String("ingress_isolation"),
						Id:                common.String("np-app-access-isolation-114fed106ef3b5eae2a583f312435e84c02ca97f_aoqj8_all"),
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionIn,
						Scope:             []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/np-app-access-isolation-scope_aoqj8"},
						SequenceNumber:    &seq0,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionDrop,
						Tags:              isolationRuleTags1,
					},
					{
						DisplayName:       common.String("egress_isolation"),
						Id:                common.String("np-app-access-isolation-8cae63abb024b98f33fcd199b0e9fd40552f8c15_aoqj8_all"),
						DestinationGroups: []string{"ANY"},
						Direction:         &nsxRuleDirectionOut,
						Scope:             []string{"/orgs/default/projects/projectQuality/vpcs/vpc1/groups/np-app-access-isolation-scope_aoqj8"},
						SequenceNumber:    &seq1,
						Services:          []string{"ANY"},
						SourceGroups:      []string{"ANY"},
						Action:            &nsxRuleActionDrop,
						Tags:              isolationRuleTags2,
					},
				},
				Tags: npIsolationBasicTags,
			},
			wantErr:                                 false,
			wantSecurityPolicyChanged:               true,
			wantRuleStoreCount:                      2,
			wantAllowPolicyGroupStoreCount:          1,
			wantIsolationPolicyGroupStoreCount:      1,
			wantAllowPolicyShareStoreCount:          2,
			wantAllowPolicyShareGroupStoreCount:     2,
			wantIsolationPolicyShareStoreCount:      0,
			wantIsolationPolicyShareGroupStoreCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)
			var finalAllowSecurityPolicy *model.SecurityPolicy
			var finalIsolationSecurityPolicy *model.SecurityPolicy
			var finalGroups []model.Group
			var shares vpcShareResources
			var isChanged bool

			convertSecurityPolicy, err := fakeService.convertNetworkPolicyToInternalSecurityPolicies(tt.npObj)
			assert.Equal(t, nil, err)

			if finalAllowSecurityPolicy, finalGroups, shares, isChanged, err = fakeService.getFinalSecurityPolicyResource(convertSecurityPolicy[0], common.ResourceTypeNetworkPolicy, &VPCInfo[0], false); (err != nil) != tt.wantErr {
				t.Errorf("getFinalSecurityPolicyResource error = %v, wantErr %v", err, tt.wantErr)
			}
			assert.Equal(t, *tt.expAllowPolicy.Id, *finalAllowSecurityPolicy.Id)
			assert.Equal(t, tt.expAllowPolicy.Scope[0], finalAllowSecurityPolicy.Scope[0])
			assert.Equal(t, true, isChanged)
			assert.Equal(t, tt.wantRuleStoreCount, len(finalAllowSecurityPolicy.Rules))
			assert.Equal(t, tt.wantAllowPolicyGroupStoreCount, len(finalGroups))
			assert.Equal(t, tt.wantAllowPolicyShareStoreCount, len(shares.project.shares))
			assert.Equal(t, tt.wantAllowPolicyShareGroupStoreCount, len(shares.project.groups))
			assert.ElementsMatch(t, tt.expAllowPolicy.Rules, finalAllowSecurityPolicy.Rules)

			if finalIsolationSecurityPolicy, finalGroups, shares, isChanged, err = fakeService.getFinalSecurityPolicyResource(convertSecurityPolicy[1], common.ResourceTypeNetworkPolicy, &VPCInfo[0], false); (err != nil) != tt.wantErr {
				t.Errorf("getFinalSecurityPolicyResource error = %v, wantErr %v", err, tt.wantErr)
			}
			assert.Equal(t, *tt.expIsolationPolicy.Id, *finalIsolationSecurityPolicy.Id)
			assert.Equal(t, tt.expIsolationPolicy.Scope[0], finalIsolationSecurityPolicy.Scope[0])
			assert.Equal(t, true, isChanged)
			assert.Equal(t, tt.wantRuleStoreCount, len(finalIsolationSecurityPolicy.Rules))
			assert.Equal(t, tt.wantIsolationPolicyGroupStoreCount, len(finalGroups))
			assert.Equal(t, tt.wantIsolationPolicyShareStoreCount, len(shares.project.shares))
			assert.Equal(t, tt.wantIsolationPolicyShareGroupStoreCount, len(shares.project.groups))
			assert.ElementsMatch(t, tt.expIsolationPolicy.Rules, finalIsolationSecurityPolicy.Rules)
		})
	}
}

func Test_ListSecurityPolicyByName(t *testing.T) {
	common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
	common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID
	fakeService := fakeSecurityPolicyService()
	fakeService.NSXConfig.EnableVPCNetwork = true

	fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

	sp1 := &model.SecurityPolicy{
		DisplayName: &spName,
		Id:          common.String(spID),
		Tags: []model.Tag{
			{Scope: util.Ptr(common.TagValueScopeSecurityPolicyName), Tag: util.Ptr("sp1")},
			{Scope: util.Ptr(common.TagValueScopeSecurityPolicyUID), Tag: util.Ptr("uid1")},
			{Scope: util.Ptr(common.TagScopeNamespace), Tag: util.Ptr("namespace1")},
		},
	}

	sp2 := &model.SecurityPolicy{
		DisplayName: &spName1,
		Id:          common.String(spID2),
		Tags: []model.Tag{
			{Scope: util.Ptr(common.TagValueScopeSecurityPolicyName), Tag: util.Ptr("sp2")},
			{Scope: util.Ptr(common.TagValueScopeSecurityPolicyUID), Tag: util.Ptr("uid2")},
			{Scope: util.Ptr(common.TagScopeNamespace), Tag: util.Ptr("namespace1")},
		},
	}

	fakeService.securityPolicyStore.Apply(sp1)
	fakeService.securityPolicyStore.Apply(sp2)

	// Test case: List SecurityPolicy by name
	result := fakeService.ListSecurityPolicyByName("namespace1", "sp1")
	assert.Len(t, result, 1)
	name := nsxutil.FindTag(result[0].Tags, common.TagValueScopeSecurityPolicyName)
	assert.Equal(t, "sp1", name)

	// Test case: No SecurityPolicy found
	result = fakeService.ListSecurityPolicyByName("namespace1", "nonexistent")
	assert.Len(t, result, 0)
}

func Test_ListNetworkPolicyByName(t *testing.T) {
	common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
	common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID
	fakeService := fakeSecurityPolicyService()
	fakeService.NSXConfig.EnableVPCNetwork = true

	fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

	sp1 := &model.SecurityPolicy{
		DisplayName: &spName,
		Id:          common.String(spID),
		Tags: []model.Tag{
			{Scope: util.Ptr(common.TagScopeNetworkPolicyName), Tag: util.Ptr("np1")},
			{Scope: util.Ptr(common.TagScopeNetworkPolicyUID), Tag: util.Ptr("uid1_allow")},
			{Scope: util.Ptr(common.TagScopeNamespace), Tag: util.Ptr("namespace1")},
		},
	}

	sp2 := &model.SecurityPolicy{
		DisplayName: &spName1,
		Id:          common.String(spID2),
		Tags: []model.Tag{
			{Scope: util.Ptr(common.TagScopeNetworkPolicyName), Tag: util.Ptr("np1")},
			{Scope: util.Ptr(common.TagScopeNetworkPolicyUID), Tag: util.Ptr("uid1_isolation")},
			{Scope: util.Ptr(common.TagScopeNamespace), Tag: util.Ptr("namespace1")},
		},
	}

	fakeService.securityPolicyStore.Apply(sp1)
	fakeService.securityPolicyStore.Apply(sp2)

	// Test case: List NetworkPolicy by name
	result := fakeService.ListNetworkPolicyByName("namespace1", "np1")
	assert.Len(t, result, 2)
	name := nsxutil.FindTag(result[0].Tags, common.TagScopeNetworkPolicyName)
	assert.Equal(t, "np1", name)
	name = nsxutil.FindTag(result[1].Tags, common.TagScopeNetworkPolicyName)
	assert.Equal(t, "np1", name)

	// Test case: No NetworkPolicy found
	result = fakeService.ListNetworkPolicyByName("namespace1", "nonexistent")
	assert.Len(t, result, 0)
}

func Test_deleteVPCSecurityPolicyGC(t *testing.T) {
	markNoDelete := false

	type args struct {
		uid        types.UID
		createdFor string
	}
	tests := []struct {
		name                       string
		prepareFunc                func(*testing.T, *SecurityPolicyService) *gomonkey.Patches
		args                       args
		wantErr                    bool
		wantGroupStoreCount        int
		wantProjectGroupStoreCount int
		wantProjectShareStoreCount int
		wantInfraGroupStoreCount   int
		wantInfraShareStoreCount   int
	}{
		{
			name: "success GC VPCGroups and ProjectSharesGroups",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "spA_uidA_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
					Path: ptr.To("/orgs/default/projects/projectQuality/vpcs/vpc1/groups/spA_uidA_scope"),
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				mProjGId := "spA_uidA_2c822e90_src"
				g = make([]model.Group, 0)
				g2 := &g
				projectGroup := model.Group{
					Id:   &mProjGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
				}
				*g2 = append(*g2, projectGroup)
				assert.NoError(t, s.projectGroupStore.Apply(g2))

				mSId := "share_projectQuality_group_spA_uidA_2c822e90_src"
				sh := make([]model.Share, 0)
				s1 := &sh
				projectShare := model.Share{
					Id:         &mSId,
					Tags:       []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith: []string{"/org/default/project/projectQuality/vpcs/vpc1"},
				}
				*s1 = append(*s1, projectShare)
				assert.NoError(t, s.projectShareStore.Apply(s1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				patches.ApplyMethod(reflect.TypeOf(s.vpcService), "IsDefaultNSXProject",
					func(_ *mock.MockVPCServiceProvider, orgID, projectID string) (bool, error) {
						return false, nil
					})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			wantErr:                    false,
			wantGroupStoreCount:        0,
			wantProjectGroupStoreCount: 0,
			wantProjectShareStoreCount: 0,
		},
		{
			name: "success GC VPCGroups and InfraSharesGroups",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mGId := "spA_uidA_scope"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				vpcg := make([]model.Group, 0)
				g1 := &vpcg
				scopeGroup := model.Group{
					Id:   &mGId,
					Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
					Path: ptr.To("/orgs/default/projects/default/vpcs/vpc1/groups/spA_uidA_scope"),
				}
				*g1 = append(*g1, scopeGroup)
				assert.NoError(t, s.groupStore.Apply(g1))

				mInfraGId := "spA_uidA_2c822e90_src"
				projectg := make([]model.Group, 0)
				g2 := &projectg
				infraGroup := model.Group{
					Id:              &mInfraGId,
					Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
					MarkedForDelete: &markNoDelete,
				}
				*g2 = append(*g2, infraGroup)
				assert.NoError(t, s.infraGroupStore.Apply(g2))

				mSId := "share_default_group_spA_uidA_2c822e90_src"
				sh := make([]model.Share, 0)
				s1 := &sh
				infraShare := model.Share{
					Id:              &mSId,
					Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith:      []string{"/org/default/project/default"},
					MarkedForDelete: &markNoDelete,
				}
				*s1 = append(*s1, infraShare)
				assert.NoError(t, s.infraShareStore.Apply(s1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.OrgRootClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				patches.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			wantErr:                  false,
			wantGroupStoreCount:      0,
			wantInfraGroupStoreCount: 0,
			wantInfraShareStoreCount: 0,
		},
		{
			name: "success GC InfraSharesGroups",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mInfraGId := "spA_uidA_2c822e90_src"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				infraGroup := model.Group{
					Id:              &mInfraGId,
					Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
					MarkedForDelete: &markNoDelete,
				}
				*g1 = append(*g1, infraGroup)
				assert.NoError(t, s.infraGroupStore.Apply(g1))

				mSId := "share_default_group_spA_uidA_2c822e90_src"
				sh := make([]model.Share, 0)
				s1 := &sh
				infraShare := model.Share{
					Id:              &mSId,
					Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith:      []string{"/org/default/project/default"},
					MarkedForDelete: &markNoDelete,
				}
				*s1 = append(*s1, infraShare)
				assert.NoError(t, s.infraShareStore.Apply(s1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{nil},
					Times:  1,
				}})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			wantErr:                  false,
			wantInfraGroupStoreCount: 0,
			wantInfraShareStoreCount: 0,
		},

		{
			name: "error gcInfraSharesGroups",
			prepareFunc: func(t *testing.T, s *SecurityPolicyService) *gomonkey.Patches {
				mInfraGId := "spA_uidA_2c822e90_src"
				mTag, mScope := tagValuePolicyCRUID, tagScopeSecurityPolicyUID
				g := make([]model.Group, 0)
				g1 := &g
				infraGroup := model.Group{
					Id:              &mInfraGId,
					Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
					MarkedForDelete: &markNoDelete,
				}
				*g1 = append(*g1, infraGroup)
				assert.NoError(t, s.infraGroupStore.Apply(g1))

				mSId := "share_default_group_spA_uidA_2c822e90_src"
				sh := make([]model.Share, 0)
				s1 := &sh
				infraShare := model.Share{
					Id:              &mSId,
					Tags:            []model.Tag{{Tag: &mTag, Scope: &mScope}},
					SharedWith:      []string{"/org/default/project/default"},
					MarkedForDelete: &markNoDelete,
				}
				*s1 = append(*s1, infraShare)
				assert.NoError(t, s.infraShareStore.Apply(s1))

				patches := gomonkey.ApplyMethodSeq(s.NSXClient.InfraClient, "Patch", []gomonkey.OutputCell{{
					Values: gomonkey.Params{fmt.Errorf("mock error")},
					Times:  1,
				}})
				return patches
			},
			args: args{
				createdFor: common.ResourceTypeSecurityPolicy,
				uid:        types.UID(tagValuePolicyCRUID),
			},
			wantErr:                  false,
			wantInfraGroupStoreCount: 1,
			wantInfraShareStoreCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService := fakeSecurityPolicyService()
			mockVPCService := mock.MockVPCServiceProvider{}
			fakeService.vpcService = &mockVPCService
			fakeService.NSXConfig.EnableVPCNetwork = true
			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			patches := tt.prepareFunc(t, fakeService)
			defer patches.Reset()

			if err := fakeService.deleteVPCSecurityPolicy(tt.args.uid, true, tt.args.createdFor); (err != nil) != tt.wantErr {
				t.Errorf("deleteVPCSecurityPolicyGC error = %v, wantErr %v", err, tt.wantErr)
			}

			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))

			existingGroups := fakeService.infraGroupStore.GetByIndex(tt.args.createdFor, string(tt.args.uid))
			for _, group := range existingGroups {
				if tt.name == "error gcInfraSharesGroups" {
					assert.Equal(t, false, *(*group).MarkedForDelete)
				} else {
					assert.Equal(t, true, *(*group).MarkedForDelete)
				}
			}

			existingShares := fakeService.infraShareStore.GetByIndex(tt.args.createdFor, string(tt.args.uid))
			for _, share := range existingShares {
				if tt.name == "error gcInfraSharesGroups" {
					assert.Equal(t, false, *(*share).MarkedForDelete)
				} else {
					assert.Equal(t, true, *(*share).MarkedForDelete)
				}
			}
		})
	}
}

func Test_convertNetworkPolicyPortToSecurityPolicyPort(t *testing.T) {
	fakeService := fakeSecurityPolicyService()

	tests := []struct {
		name    string
		npPort  *networkingv1.NetworkPolicyPort
		want    *v1alpha1.SecurityPolicyPort
		wantErr bool
	}{
		{
			name: "with protocol and port",
			npPort: &networkingv1.NetworkPolicyPort{
				Protocol: func() *corev1.Protocol {
					proto := corev1.ProtocolTCP
					return &proto
				}(),
				Port: &intstr.IntOrString{Type: intstr.Int, IntVal: 80},
			},
			want: &v1alpha1.SecurityPolicyPort{
				Protocol: corev1.ProtocolTCP,
				Port:     intstr.IntOrString{Type: intstr.Int, IntVal: 80},
			},
			wantErr: false,
		},
		{
			name: "with protocol only",
			npPort: &networkingv1.NetworkPolicyPort{
				Protocol: func() *corev1.Protocol {
					proto := corev1.ProtocolTCP
					return &proto
				}(),
			},
			want: &v1alpha1.SecurityPolicyPort{
				Protocol: corev1.ProtocolTCP,
			},
			wantErr: false,
		},
		{
			name: "with port only",
			npPort: &networkingv1.NetworkPolicyPort{
				Port: &intstr.IntOrString{Type: intstr.Int, IntVal: 80},
			},
			want: &v1alpha1.SecurityPolicyPort{
				Port: intstr.IntOrString{Type: intstr.Int, IntVal: 80},
			},
			wantErr: false,
		},
		{
			name:    "with nil port",
			npPort:  &networkingv1.NetworkPolicyPort{},
			want:    &v1alpha1.SecurityPolicyPort{},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := fakeService.convertNetworkPolicyPortToSecurityPolicyPort(tt.npPort)
			if (err != nil) != tt.wantErr {
				t.Errorf("convertNetworkPolicyPortToSecurityPolicyPort() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func Test_applyVPCGroupShareStore(t *testing.T) {
	VPCInfo := make([]common.VPCResourceInfo, 1)
	VPCInfo[0].OrgID = "default"
	VPCInfo[0].ProjectID = "default"
	VPCInfo[0].VPCID = "vpc1"

	fakeService := fakeSecurityPolicyService()
	fakeService.NSXConfig.EnableVPCNetwork = true
	mockVPCService := mock.MockVPCServiceProvider{}
	fakeService.vpcService = &mockVPCService

	type args struct {
		groups           []model.Group
		shares           []model.Share
		shareGoups       []model.Group
		isDefaultProject bool
	}
	tests := []struct {
		name                       string
		args                       args
		wantErr                    bool
		wantGroupStoreCount        int
		wantProjectGroupStoreCount int
		wantProjectShareStoreCount int
		wantInfraGroupStoreCount   int
		wantInfraShareStoreCount   int
	}{
		{
			name: "success applyVPCGroupShareStore in non-default project",
			args: args{
				groups:           []model.Group{{Id: String("1")}, {Id: String("2")}},
				shares:           []model.Share{{Id: String("3-share")}},
				shareGoups:       []model.Group{{Id: String("3")}},
				isDefaultProject: false,
			},
			wantErr:                    false,
			wantGroupStoreCount:        2,
			wantProjectGroupStoreCount: 1,
			wantProjectShareStoreCount: 1,
			wantInfraGroupStoreCount:   0,
			wantInfraShareStoreCount:   0,
		},
		{
			name: "success applyVPCGroupShareStore in default project",
			args: args{
				groups:           []model.Group{{Id: String("1")}, {Id: String("2")}},
				shares:           []model.Share{{Id: String("3-share")}},
				shareGoups:       []model.Group{{Id: String("3")}},
				isDefaultProject: true,
			},
			wantErr:                    false,
			wantGroupStoreCount:        2,
			wantProjectGroupStoreCount: 0,
			wantProjectShareStoreCount: 0,
			wantInfraGroupStoreCount:   1,
			wantInfraShareStoreCount:   1,
		},
		{
			name: "pass nil applyVPCGroupShareStore in non-default project",
			args: args{
				groups:           nil,
				shares:           nil,
				shareGoups:       nil,
				isDefaultProject: false,
			},
			wantErr:                    false,
			wantGroupStoreCount:        0,
			wantProjectGroupStoreCount: 0,
			wantProjectShareStoreCount: 0,
			wantInfraGroupStoreCount:   0,
			wantInfraShareStoreCount:   0,
		},
		{
			name: "pass nil to applyVPCGroupShareStore in default project",
			args: args{
				groups:           nil,
				shares:           nil,
				shareGoups:       nil,
				isDefaultProject: true,
			},
			wantErr:                    false,
			wantGroupStoreCount:        0,
			wantProjectGroupStoreCount: 0,
			wantProjectShareStoreCount: 0,
			wantInfraGroupStoreCount:   0,
			wantInfraShareStoreCount:   0,
		},
		{
			name: "pass empty list to applyVPCGroupShareStore in non-default project",
			args: args{
				groups:           []model.Group{},
				shares:           []model.Share{},
				shareGoups:       []model.Group{},
				isDefaultProject: false,
			},
			wantErr:                    false,
			wantGroupStoreCount:        0,
			wantProjectGroupStoreCount: 0,
			wantProjectShareStoreCount: 0,
			wantInfraGroupStoreCount:   0,
			wantInfraShareStoreCount:   0,
		},
		{
			name: "pass empty list to applyVPCGroupShareStore in default project",
			args: args{
				groups:           nil,
				shares:           nil,
				shareGoups:       nil,
				isDefaultProject: true,
			},
			wantErr:                    false,
			wantGroupStoreCount:        0,
			wantProjectGroupStoreCount: 0,
			wantProjectShareStoreCount: 0,
			wantInfraGroupStoreCount:   0,
			wantInfraShareStoreCount:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
			common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID

			fakeService.setUpStore(common.TagValueScopeSecurityPolicyUID, false)

			resources := shareResources{shares: tt.args.shares, groups: tt.args.shareGoups}
			shares := vpcShareResources{project: resources}
			if tt.args.isDefaultProject {
				shares = vpcShareResources{infra: resources}
			}
			if err := fakeService.applyVPCGroupShareStore(tt.args.groups, shares); (err != nil) != tt.wantErr {
				t.Errorf("applyVPCGroupShareStore error = %v, wantErr %v", err, tt.wantErr)
			}

			assert.Equal(t, tt.wantGroupStoreCount, len(fakeService.groupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectGroupStoreCount, len(fakeService.projectGroupStore.ListKeys()))
			assert.Equal(t, tt.wantProjectShareStoreCount, len(fakeService.projectShareStore.ListKeys()))
			assert.Equal(t, tt.wantInfraGroupStoreCount, len(fakeService.infraGroupStore.ListKeys()))
			assert.Equal(t, tt.wantInfraShareStoreCount, len(fakeService.infraShareStore.ListKeys()))
		})
	}
}

func Test_normalizeSecurityPolicyRules_FromToAliases(t *testing.T) {
	inDir := v1alpha1.RuleDirectionIn
	outDir := v1alpha1.RuleDirectionOut

	fromPeer := v1alpha1.SecurityPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"from": "peer"}},
	}
	toPeer := v1alpha1.SecurityPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"to": "peer"}},
	}
	legacySrcPeer := v1alpha1.SecurityPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"legacy": "src"}},
	}
	legacyDstPeer := v1alpha1.SecurityPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"legacy": "dst"}},
	}

	tests := []struct {
		name     string
		rule     v1alpha1.SecurityPolicyRule
		wantFrom []v1alpha1.SecurityPolicyPeer
		wantTo   []v1alpha1.SecurityPolicyPeer
	}{
		{
			name: "from/to only — kept as is",
			rule: v1alpha1.SecurityPolicyRule{
				Direction: &inDir,
				From:      []v1alpha1.SecurityPolicyPeer{fromPeer},
				To:        []v1alpha1.SecurityPolicyPeer{toPeer},
			},
			wantFrom: []v1alpha1.SecurityPolicyPeer{fromPeer},
			wantTo:   []v1alpha1.SecurityPolicyPeer{toPeer},
		},
		{
			name: "sources/destinations only — migrated to from/to (upgrade)",
			rule: v1alpha1.SecurityPolicyRule{
				Direction:    &outDir,
				Sources:      []v1alpha1.SecurityPolicyPeer{legacySrcPeer}, //nolint:staticcheck
				Destinations: []v1alpha1.SecurityPolicyPeer{legacyDstPeer}, //nolint:staticcheck
			},
			wantFrom: []v1alpha1.SecurityPolicyPeer{legacySrcPeer},
			wantTo:   []v1alpha1.SecurityPolicyPeer{legacyDstPeer},
		},
		{
			name: "both set — from/to takes priority",
			rule: v1alpha1.SecurityPolicyRule{
				Direction:    &inDir,
				Sources:      []v1alpha1.SecurityPolicyPeer{legacySrcPeer}, //nolint:staticcheck
				Destinations: []v1alpha1.SecurityPolicyPeer{legacyDstPeer}, //nolint:staticcheck
				From:         []v1alpha1.SecurityPolicyPeer{fromPeer},
				To:           []v1alpha1.SecurityPolicyPeer{toPeer},
			},
			wantFrom: []v1alpha1.SecurityPolicyPeer{fromPeer},
			wantTo:   []v1alpha1.SecurityPolicyPeer{toPeer},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sp := &v1alpha1.SecurityPolicy{
				Spec: v1alpha1.SecurityPolicySpec{
					Rules: []v1alpha1.SecurityPolicyRule{tt.rule},
				},
			}
			normalizeSecurityPolicyRules(sp)

			r := sp.Spec.Rules[0]
			assert.Equal(t, tt.wantFrom, r.From)
			assert.Nil(t, r.Sources) //nolint:staticcheck
			assert.Equal(t, tt.wantTo, r.To)
			assert.Nil(t, r.Destinations) //nolint:staticcheck
		})
	}
}

func Test_convertNetworkPolicyPeerToSecurityPolicyPeer_IPv6(t *testing.T) {
	fakeService := fakeSecurityPolicyService()

	tests := []struct {
		name     string
		npPeer   *networkingv1.NetworkPolicyPeer
		expected *v1alpha1.SecurityPolicyPeer
		wantErr  bool
	}{
		{
			name: "IPv6 IPBlock without except",
			npPeer: &networkingv1.NetworkPolicyPeer{
				IPBlock: &networkingv1.IPBlock{
					CIDR: "2001:db8::/32",
				},
			},
			expected: &v1alpha1.SecurityPolicyPeer{
				IPBlocks: []v1alpha1.IPBlock{
					{CIDR: "2001:db8::/32"},
				},
			},
		},
		{
			name: "IPv6 IPBlock with except",
			npPeer: &networkingv1.NetworkPolicyPeer{
				IPBlock: &networkingv1.IPBlock{
					CIDR:   "fd00::/112",
					Except: []string{"fd00::a/128"},
				},
			},
			expected: &v1alpha1.SecurityPolicyPeer{
				IPBlocks: []v1alpha1.IPBlock{
					{CIDR: "fd00::-fd00::9"},
					{CIDR: "fd00::b-fd00::ffff"},
				},
			},
		},
		{
			name: "IPv6 IPBlock with multiple excepts",
			npPeer: &networkingv1.NetworkPolicyPeer{
				IPBlock: &networkingv1.IPBlock{
					CIDR:   "fd00::/112",
					Except: []string{"fd00::a/128", "fd00::14/128"},
				},
			},
			expected: &v1alpha1.SecurityPolicyPeer{
				IPBlocks: []v1alpha1.IPBlock{
					{CIDR: "fd00::-fd00::9"},
					{CIDR: "fd00::b-fd00::13"},
					{CIDR: "fd00::15-fd00::ffff"},
				},
			},
		},
		{
			name: "IPv4 IPBlock with except still works",
			npPeer: &networkingv1.NetworkPolicyPeer{
				IPBlock: &networkingv1.IPBlock{
					CIDR:   "172.17.0.0/16",
					Except: []string{"172.17.1.0/24"},
				},
			},
			expected: &v1alpha1.SecurityPolicyPeer{
				IPBlocks: []v1alpha1.IPBlock{
					{CIDR: "172.17.0.0-172.17.0.255"},
					{CIDR: "172.17.2.0-172.17.255.255"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := fakeService.convertNetworkPolicyPeerToSecurityPolicyPeer(tt.npPeer)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}
