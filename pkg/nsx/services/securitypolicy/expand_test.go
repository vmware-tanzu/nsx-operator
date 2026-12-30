/* Copyright © 2024 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package securitypolicy

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	gomonkey "github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"go.uber.org/mock/gomock"
	core_v1 "k8s.io/api/core/v1"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/legacy/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	pkg_mock "github.com/vmware-tanzu/nsx-operator/pkg/mock"
	mock_client "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

func TestSecurityPolicyService_buildRuleIPGroup(t *testing.T) {
	sp := &v1alpha1.SecurityPolicy{
		ObjectMeta: v1.ObjectMeta{Namespace: "ns1", Name: "spA", UID: "uidA"},
		Spec: v1alpha1.SecurityPolicySpec{
			Rules: []v1alpha1.SecurityPolicyRule{
				{
					Action:    &allowAction,
					Direction: &directionIn,
					From: []v1alpha1.SecurityPolicyPeer{
						{
							PodSelector: &v1.LabelSelector{
								MatchLabels: map[string]string{"pod_selector_1": "pod_value_1"},
							},
						},
					},
				},
			},
		},
	}

	nsxRule := model.Rule{
		DisplayName:       &ruleNameWithPodSelector00,
		Id:                &ruleIDPort000,
		DestinationGroups: []string{"ANY"},
		Direction:         &nsxRuleDirectionIn,
		Scope:             []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_scope"},
		SequenceNumber:    &seq0,
		Services:          []string{"ANY"},
		SourceGroups:      []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_src"},
		Action:            &nsxRuleActionAllow,
		ServiceEntries:    []*data.StructValue{},
		Tags:              basicTags,
	}
	ips := []string{"1.1.1.1", "2.2.2.2"}

	policyGroupID := fmt.Sprintf("%s_ipset", ruleIDPort000)
	policyGroupName := fmt.Sprintf("%s_ipset", ruleNameWithPodSelector00)
	addresses := data.NewListValue()
	for _, ip := range ips {
		addresses.Add(data.NewStringValue(ip))
	}
	blockExpression := data.NewStructValue(
		"",
		map[string]data.DataValue{
			"resource_type": data.NewStringValue("IPAddressExpression"),
			"ip_addresses":  addresses,
		},
	)
	s := &SecurityPolicyService{Service: common.Service{}}
	patches := gomonkey.ApplyMethod(reflect.TypeOf(&s.Service), "GetNamespaceUID",
		func(s *common.Service, ns string) types.UID {
			return types.UID(tagValueNSUID)
		})
	defer patches.Reset()
	ipGroup := model.Group{
		Id:          &policyGroupID,
		DisplayName: &policyGroupName,
		Expression:  []*data.StructValue{blockExpression},
		// build ipset group tags from input securitypolicy and securitypolicy rule
		Tags: service.buildPeerTags(sp, &sp.Spec.Rules[0], "", false, VPCScopeGroup, common.ResourceTypeSecurityPolicy),
	}

	type args struct {
		obj *model.Rule
		ips []string
	}
	tests := []struct {
		name string
		args args
		want *model.Group
	}{
		{"1", args{&nsxRule, ips}, &ipGroup},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, service.buildRuleIPSetGroup(sp, &sp.Spec.Rules[0], tt.args.obj, tt.args.ips, 0, "", common.ResourceTypeSecurityPolicy), "buildRuleIPSetGroup(%v, %v)",
				tt.args.obj, tt.args.ips)
		})
	}
}

func TestSecurityPolicyService_getPodSelectors(t *testing.T) {
	podSelector2 := &v1.LabelSelector{
		MatchLabels:      map[string]string{"pod_selector_1": "pod_value_1"},
		MatchExpressions: podSelectorMatchExpression,
	}
	sp := v1alpha1.SecurityPolicy{
		ObjectMeta: v1.ObjectMeta{Namespace: "ns1", Name: "spA", UID: "uidA"},
		Spec:       v1alpha1.SecurityPolicySpec{},
	}

	sp1 := v1alpha1.SecurityPolicy{
		ObjectMeta: v1.ObjectMeta{Namespace: "ns1", Name: "spA", UID: "uidA"},
		Spec: v1alpha1.SecurityPolicySpec{
			AppliedTo: []v1alpha1.SecurityPolicyTarget{
				{
					PodSelector: podSelector2,
				},
			},
		},
	}

	podSelector := &v1.LabelSelector{
		MatchLabels:      map[string]string{"pod_selector_1": "pod_value_1"},
		MatchExpressions: podSelectorMatchExpression,
	}
	rule := v1alpha1.SecurityPolicyRule{
		Action:    &allowAction,
		Direction: &directionIn,
		Name:      "rule-with-pod-selector",
		AppliedTo: []v1alpha1.SecurityPolicyTarget{
			{
				PodSelector: podSelector,
			},
		},
		From: []v1alpha1.SecurityPolicyPeer{
			{
				PodSelector: &v1.LabelSelector{
					MatchLabels:      map[string]string{"pod_selector_1": "pod_value_1"},
					MatchExpressions: podSelectorMatchExpression,
				},
				NamespaceSelector: &v1.LabelSelector{
					MatchLabels:      map[string]string{"ns1": "spA"},
					MatchExpressions: nsSelectorMatchExpression,
				},
			},
		},
	}
	rule2 := v1alpha1.SecurityPolicyRule{
		Action:    &allowAction,
		Direction: &directionIn,
		Name:      "rule-with-pod-selector-2",
		AppliedTo: []v1alpha1.SecurityPolicyTarget{},
		From: []v1alpha1.SecurityPolicyPeer{
			{
				PodSelector: &v1.LabelSelector{
					MatchLabels:      map[string]string{"pod_selector_1": "pod_value_1"},
					MatchExpressions: podSelectorMatchExpression,
				},
				NamespaceSelector: &v1.LabelSelector{
					MatchLabels:      map[string]string{"ns1": "spA"},
					MatchExpressions: nsSelectorMatchExpression,
				},
			},
		},
	}
	rule3 := v1alpha1.SecurityPolicyRule{
		Action:    &allowAction,
		Direction: &directionOut,
		Name:      "rule-with-pod-selector-3",
		AppliedTo: []v1alpha1.SecurityPolicyTarget{},
		Destinations: []v1alpha1.SecurityPolicyPeer{
			{
				PodSelector: podSelector,
				NamespaceSelector: &v1.LabelSelector{
					MatchLabels:      map[string]string{"ns1": "spA"},
					MatchExpressions: nsSelectorMatchExpression,
				},
			},
		},
	}
	rule4 := v1alpha1.SecurityPolicyRule{
		Action:    &allowAction,
		Direction: &directionOut,
		Name:      "rule-with-ipblock",
		AppliedTo: []v1alpha1.SecurityPolicyTarget{},
		Destinations: []v1alpha1.SecurityPolicyPeer{
			{
				IPBlocks: []v1alpha1.IPBlock{
					{
						CIDR: "40.200.123.123/32",
					},
				},
			},
		},
	}
	type fields struct {
		Client                     client.Client
		NSXClient                  *nsx.Client
		NSXConfig                  *config.NSXOperatorConfig
		GroupCacheIndexer          cache.Indexer
		SecurityPolicyCacheIndexer cache.Indexer
		RuleCacheIndexer           cache.Indexer
	}
	type args struct {
		obj  *v1alpha1.SecurityPolicy
		rule *v1alpha1.SecurityPolicyRule
	}

	labelSelector, _ := v1.LabelSelectorAsSelector(podSelector)
	labelSelector2, _ := v1.LabelSelectorAsSelector(podSelector2)
	var s *SecurityPolicyService
	patches := gomonkey.ApplyMethod(reflect.TypeOf(s), "ResolveNamespace",
		func(s *SecurityPolicyService, _ *v1.LabelSelector) (*core_v1.NamespaceList, error) {
			ns := core_v1.NamespaceList{
				Items: []core_v1.Namespace{
					{
						TypeMeta: v1.TypeMeta{},
						ObjectMeta: v1.ObjectMeta{
							Name:   "ns1",
							Labels: map[string]string{"ns1": "spA"},
						},
					},
					{
						TypeMeta: v1.TypeMeta{},
						ObjectMeta: v1.ObjectMeta{
							Name:   "ns2",
							Labels: map[string]string{"ns2": "spA"},
						},
					},
				},
			}
			return &ns, nil
		})
	defer patches.Reset()

	tests := []struct {
		name    string
		fields  fields
		args    args
		want    client.ListOptions
		wantErr assert.ErrorAssertionFunc
		wantLen int
	}{
		{"1", fields{}, args{&sp, &rule}, client.ListOptions{LabelSelector: labelSelector, Namespace: "ns1"}, nil, 1},
		{"2", fields{}, args{&sp1, &rule2}, client.ListOptions{LabelSelector: labelSelector2, Namespace: "ns1"}, nil, 1},
		{"3", fields{}, args{&sp1, &rule3}, client.ListOptions{LabelSelector: labelSelector, Namespace: "ns1"}, nil, 2},
		{"4", fields{}, args{&sp1, &rule4}, client.ListOptions{}, nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service := &SecurityPolicyService{}
			got, _ := service.getPodSelectors(tt.args.obj, tt.args.rule)
			assert.Equal(t, tt.wantLen, len(got), "getPodSelector(%v, %v) should return %d selector", tt.args.obj, tt.args.rule, tt.wantLen)
			if tt.wantLen > 0 {
				assert.Equalf(t, tt.want, got[0], "getPodSelector(%v, %v)", tt.args.obj, tt.args.rule)
			}
		})
	}
}

var secPolicy = &v1alpha1.SecurityPolicy{
	ObjectMeta: v1.ObjectMeta{Namespace: "ns1", Name: "p1", UID: "uid1"},
	Spec: v1alpha1.SecurityPolicySpec{
		Rules: []v1alpha1.SecurityPolicyRule{
			{
				Name:      "rule1",
				Action:    &allowAction,
				Direction: &directionIn,
				Ports:     []v1alpha1.SecurityPolicyPort{},
			},
			{
				Name:      "rule2",
				Action:    &allowAction,
				Direction: &directionIn,
				Ports: []v1alpha1.SecurityPolicyPort{
					{
						Protocol: "TCP",
						Port:     intstr.IntOrString{Type: intstr.Int, IntVal: 1000},
					},
					{
						Protocol: "UDP",
						Port:     intstr.IntOrString{Type: intstr.Int, IntVal: 1234},
						EndPort:  1235,
					},
				},
			},
			{
				Action:    &allowAction,
				Direction: &directionIn,
				Ports: []v1alpha1.SecurityPolicyPort{
					{
						Protocol: "TCP",
						Port:     intstr.IntOrString{Type: intstr.String, StrVal: "http"}, // http port is 443
					},
					{
						Protocol: "UDP",
						Port:     intstr.IntOrString{Type: intstr.Int, IntVal: 1236},
						EndPort:  1237,
					},
				},
			},
		},
		AppliedTo: []v1alpha1.SecurityPolicyTarget{
			{
				PodSelector: &v1.LabelSelector{
					MatchLabels: map[string]string{"pod_selector_1": "pod_value_1"},
				},
			},
		},
	},
}

func Test_ExpandRule(t *testing.T) {
	testSecPolicy := secPolicy.DeepCopy()
	testSecPolicy.Spec.Rules = append(testSecPolicy.Spec.Rules, v1alpha1.SecurityPolicyRule{
		Name:      "rule4",
		Action:    &allowAction,
		Direction: &directionOut,
		Ports: []v1alpha1.SecurityPolicyPort{
			{
				Protocol: "TCP",
				Port:     intstr.IntOrString{Type: intstr.String, StrVal: "http"},
			},
		},
		To: []v1alpha1.SecurityPolicyPeer{},
	})
	testSecPolicy.Spec.Rules = append(testSecPolicy.Spec.Rules, v1alpha1.SecurityPolicyRule{
		Name:      "rule5",
		Action:    &allowAction,
		Direction: &directionOut,
		Ports: []v1alpha1.SecurityPolicyPort{
			{
				Protocol: "TCP",
				Port:     intstr.IntOrString{Type: intstr.String, StrVal: "http"},
			},
		},
		To: []v1alpha1.SecurityPolicyPeer{
			{
				IPBlocks: []v1alpha1.IPBlock{
					{CIDR: "192.168.1.0/24"},
				},
			},
		},
	})
	ruleTagsFn := func(policyType string) []model.Tag {
		return []model.Tag{
			{Scope: common.String("nsx-op/cluster"), Tag: common.String("k8scl-one")},
			{Scope: common.String("nsx-op/version"), Tag: common.String("1.0.0")},
			{Scope: common.String("nsx-op/namespace"), Tag: common.String("ns1")},
			{Scope: common.String("nsx-op/namespace_uid"), Tag: common.String("ns1-uid")},
			{Scope: common.String(fmt.Sprintf("nsx-op/%s_name", policyType)), Tag: common.String("p1")},
			{Scope: common.String(fmt.Sprintf("nsx-op/%s_uid", policyType)), Tag: common.String("uid1")},
		}
	}
	npRuleTags := ruleTagsFn("network_policy")
	spT1RuleTags := ruleTagsFn("security_policy_cr")
	spVPCRuleTags := ruleTagsFn("security_policy")

	mockCtl := gomock.NewController(t)
	k8sClient := mock_client.NewMockClient(mockCtl)
	k8sClient.EXPECT().Get(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(
		func(_ context.Context, _ client.ObjectKey, obj client.Object, option ...client.GetOption) error {
			namespace, _ := obj.(*core_v1.Namespace)
			namespace.UID = types.UID("ns1-uid")
			return nil
		}).AnyTimes()
	k8sClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Do(
		func(_ context.Context, objList client.ObjectList, opts ...*client.ListOptions) error {
			podsList, _ := objList.(*core_v1.PodList)
			podsList.Items = []core_v1.Pod{
				{
					Spec: core_v1.PodSpec{
						Containers: []core_v1.Container{
							{
								Ports: []core_v1.ContainerPort{
									{
										Name:          "http",
										Protocol:      "TCP",
										ContainerPort: 8080,
									},
								},
							},
						},
					},
					Status: core_v1.PodStatus{
						Phase: core_v1.PodRunning,
						PodIP: "1.1.1.1",
					},
				},
			}
			return nil
		},
	).AnyTimes()

	mockVPCService := pkg_mock.MockVPCServiceProvider{}
	VPCInfo := make([]common.VPCResourceInfo, 1)
	VPCInfo[0].OrgID = "default"
	VPCInfo[0].ProjectID = "pro1"
	VPCInfo[0].VPCID = "vpc1"

	getTestIPsetGroup := func(id string, displayName string, ruleId string, isVPC bool, policyType string) *model.Group {
		groupTags := []model.Tag{
			{Scope: common.String("nsx-op/group_type"), Tag: common.String("destination")},
			{Scope: common.String("nsx-op/rule_id"), Tag: common.String(ruleId)},
			{Scope: common.String("nsx-op/selector_hash"), Tag: common.String("2be88ca4242c76e8253ac62474851065032d6833")},
		}
		groupTags = append(groupTags, ruleTagsFn(policyType)...)

		path := fmt.Sprintf("/infra/domains/k8scl-one/groups/%s", id)

		if isVPC {
			groupTags = append(groupTags,
				model.Tag{Scope: common.String("nsx-op/nsx_share_created_for"), Tag: common.String("notShared")})
			path = fmt.Sprintf("/orgs/default/projects/pro1/vpcs/vpc1/groups/%s", id)
		}

		addresses := data.NewListValue()
		addresses.Add(data.NewStringValue("1.1.1.1"))

		return &model.Group{
			Id:          common.String(id),
			DisplayName: common.String(displayName),
			Tags:        groupTags,
			Path:        common.String(path),
			Expression: []*data.StructValue{
				data.NewStructValue(
					"",
					map[string]data.DataValue{
						"resource_type": data.NewStringValue("IPAddressExpression"),
						"ip_addresses":  addresses,
					},
				),
			},
		}
	}

	npRuleTags1 := appendRuleIDAndHashTags(npRuleTags, "26e848bd5724c09acc141b8c30b05d59533e694b", "p1-26e848bd5724c09acc141b8c30b05d59533e694b_ogcol")
	npRuleTags2 := appendRuleIDAndHashTags(npRuleTags, "2a54787ab7a813c379d67051283b4de550d38360", "p1-2a54787ab7a813c379d67051283b4de550d38360_ogcol")
	npRuleTags3 := appendRuleIDAndHashTags(npRuleTags, "94b44028488f3e719879abbc27c75e5cb44872b7", "p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol")
	spVPCRuleTags1 := appendRuleIDAndHashTags(spVPCRuleTags, "94b44028488f3e719879abbc27c75e5cb44872b7", "p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol")

	for _, tc := range []struct {
		name        string
		vpcEnabled  bool
		ruleIdx     int
		ruleBasedID string
		createdFor  string
		expGroups   []*model.Group
		expRules    []*model.Rule
		expErr      string
	}{
		{
			name:       "VPC: rule without and ports for NetworkPolicy",
			vpcEnabled: true,
			ruleIdx:    0,
			createdFor: common.ResourceTypeNetworkPolicy,
			expRules: []*model.Rule{
				{
					Id:             common.String("p1-26e848bd5724c09acc141b8c30b05d59533e694b_ogcol_all"),
					DisplayName:    common.String("rule1"),
					Direction:      common.String(string("IN")),
					SequenceNumber: Int64(int64(0)),
					Action:         common.String(string("ALLOW")),
					Services:       []string{"ANY"},
					Tags:           npRuleTags1,
				},
			},
		}, {
			name:       "VPC: named rule without named ports for NetworkPolicy",
			vpcEnabled: true,
			ruleIdx:    1,
			createdFor: common.ResourceTypeNetworkPolicy,
			expRules: []*model.Rule{
				{
					Id:             common.String("p1-2a54787ab7a813c379d67051283b4de550d38360_ogcol_1000_1234.1235"),
					DisplayName:    common.String("rule2"),
					Direction:      common.String(string("IN")),
					SequenceNumber: Int64(int64(1)),
					Action:         common.String(string("ALLOW")),
					Services:       []string{"ANY"},
					ServiceEntries: []*data.StructValue{
						getRuleServiceEntries(1000, 0, "TCP"),
						getRuleServiceEntries(1234, 1235, "UDP"),
					},
					Tags: npRuleTags2,
				},
			},
		}, {
			name:       "VPC: rule with named ports for NetworkPolicy",
			vpcEnabled: true,
			ruleIdx:    2,
			createdFor: common.ResourceTypeNetworkPolicy,
			expGroups: []*model.Group{
				getTestIPsetGroup("p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol_8080_ipset", "TCP.http_UDP.1236.1237.TCP.8080_ingress_allow_ipset", "p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol", true, "network_policy"),
			},
			expRules: []*model.Rule{
				{
					Id:                common.String("p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol_8080"),
					DisplayName:       common.String("TCP.http_UDP.1236.1237.TCP.8080_ingress_allow"),
					Direction:         common.String("IN"),
					SequenceNumber:    Int64(int64(2)),
					Action:            common.String("ALLOW"),
					Services:          []string{"ANY"},
					ServiceEntries:    []*data.StructValue{getRuleServiceEntries(8080, 0, "TCP")},
					Tags:              npRuleTags3,
					DestinationGroups: []string{"/orgs/default/projects/pro1/vpcs/vpc1/groups/p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol_8080_ipset"},
				}, {
					Id:             common.String("p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol_1236.1237"),
					DisplayName:    common.String("TCP.http_UDP.1236.1237.UDP.1236.1237_ingress_allow"),
					Direction:      common.String("IN"),
					SequenceNumber: Int64(int64(2)),
					Action:         common.String("ALLOW"),
					Services:       []string{"ANY"},
					ServiceEntries: []*data.StructValue{getRuleServiceEntries(1236, 1237, "UDP")},
					Tags:           npRuleTags3,
				},
			},
		}, {
			name:       "VPC: rule with named ports for SecurityPolicy",
			vpcEnabled: true,
			ruleIdx:    2,
			createdFor: common.ResourceTypeSecurityPolicy,
			expGroups: []*model.Group{
				getTestIPsetGroup("p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol_8080_ipset", "TCP.http_UDP.1236.1237.TCP.8080_ingress_allow_ipset", "p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol", true, "security_policy"),
			},
			expRules: []*model.Rule{
				{
					Id:                common.String("p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol_8080"),
					DisplayName:       common.String("TCP.http_UDP.1236.1237.TCP.8080_ingress_allow"),
					Direction:         common.String("IN"),
					SequenceNumber:    Int64(int64(2)),
					Action:            common.String("ALLOW"),
					Services:          []string{"ANY"},
					ServiceEntries:    []*data.StructValue{getRuleServiceEntries(8080, 0, "TCP")},
					Tags:              spVPCRuleTags1,
					DestinationGroups: []string{"/orgs/default/projects/pro1/vpcs/vpc1/groups/p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol_8080_ipset"},
				}, {
					Id:             common.String("p1-94b44028488f3e719879abbc27c75e5cb44872b7_ogcol_1236.1237"),
					DisplayName:    common.String("TCP.http_UDP.1236.1237.UDP.1236.1237_ingress_allow"),
					Direction:      common.String("IN"),
					SequenceNumber: Int64(int64(2)),
					Action:         common.String("ALLOW"),
					Services:       []string{"ANY"},
					ServiceEntries: []*data.StructValue{getRuleServiceEntries(1236, 1237, "UDP")},
					Tags:           spVPCRuleTags1,
				},
			},
		}, {
			name:       "T1: rule with named ports for SecurityPolicy",
			vpcEnabled: false,
			ruleIdx:    2,
			createdFor: common.ResourceTypeSecurityPolicy,
			expGroups: []*model.Group{
				getTestIPsetGroup("sp_uid1_94b44028488f3e719879abbc27c75e5cb44872b7_2_0_0_ipset", "TCP.http_UDP.1236.1237.TCP.8080_ingress_allow_ipset", "sp_uid1_94b44028488f3e719879abbc27c75e5cb44872b7_2", false, "security_policy_cr"),
			},
			expRules: []*model.Rule{
				{
					Id:                common.String("sp_uid1_94b44028488f3e719879abbc27c75e5cb44872b7_2_0_0"),
					DisplayName:       common.String("TCP.http_UDP.1236.1237.TCP.8080_ingress_allow"),
					Direction:         common.String("IN"),
					SequenceNumber:    Int64(int64(2)),
					Action:            common.String("ALLOW"),
					Services:          []string{"ANY"},
					ServiceEntries:    []*data.StructValue{getRuleServiceEntries(8080, 0, "TCP")},
					Tags:              spT1RuleTags,
					DestinationGroups: []string{"/infra/domains/k8scl-one/groups/sp_uid1_94b44028488f3e719879abbc27c75e5cb44872b7_2_0_0_ipset"},
				}, {
					Id:             common.String("sp_uid1_94b44028488f3e719879abbc27c75e5cb44872b7_2_1_0"),
					DisplayName:    common.String("TCP.http_UDP.1236.1237.UDP.1236.1237_ingress_allow"),
					Direction:      common.String("IN"),
					SequenceNumber: Int64(int64(2)),
					Action:         common.String("ALLOW"),
					Services:       []string{"ANY"},
					ServiceEntries: []*data.StructValue{getRuleServiceEntries(1236, 1237, "UDP")},
					Tags:           spT1RuleTags,
				},
			},
		}, {
			name:       "VPC: rule with named ports for SecurityPolicy but empty To (Egress)",
			vpcEnabled: true,
			ruleIdx:    3,
			createdFor: common.ResourceTypeSecurityPolicy,
			expErr:     "Allow-all egress rules are not supported with named port",
		}, {
			name:       "VPC: rule with named ports for SecurityPolicy but IPBlocks in To (Egress)",
			vpcEnabled: true,
			ruleIdx:    4,
			createdFor: common.ResourceTypeSecurityPolicy,
			expErr:     "ipBlock selectors in egress rules are not supported with named port",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.SetMixedModeStateForTest(!tc.vpcEnabled, tc.vpcEnabled)
			// Initial the security policy related tags. This is executed in `InitializeSecurityPolicy` in
			// function logic.
			if tc.vpcEnabled {
				common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyName
				common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyUID
			} else {
				common.TagValueScopeSecurityPolicyName = common.TagScopeSecurityPolicyCRName
				common.TagValueScopeSecurityPolicyUID = common.TagScopeSecurityPolicyCRUID
			}
			svc := &SecurityPolicyService{
				Service: common.Service{
					Client: k8sClient,
					NSXConfig: &config.NSXOperatorConfig{
						CoeConfig: &config.CoeConfig{
							EnableVPCNetwork: tc.vpcEnabled,
							Cluster:          "k8scl-one",
						},
					},
				},
				VPCMode:    tc.vpcEnabled,
				vpcService: &mockVPCService,
			}
			svc.setUpStore(common.TagValueScopeSecurityPolicyUID, false)
			ruleBaseID := svc.buildRuleID(testSecPolicy, tc.ruleIdx, tc.createdFor)

			rule := testSecPolicy.Spec.Rules[tc.ruleIdx]
			nsxGroups, nsxRules, err := svc.expandRule(testSecPolicy, &rule, tc.ruleIdx, ruleBaseID, tc.createdFor, &VPCInfo[0])
			if tc.expErr != "" {
				require.EqualError(t, err, tc.expErr)
				// The error must be a *ValidationError so that controllers matching it via
				// errors.As can surface a validation failure to the user.
				var validationErr *nsxutil.ValidationError
				assert.True(t, errors.As(err, &validationErr))
			} else {
				require.NoError(t, err)
			}
			assert.ElementsMatch(t, tc.expGroups, nsxGroups)
			assert.ElementsMatch(t, tc.expRules, nsxRules)
		})
	}
}

// TestResolveNamespace tests the ResolveNamespace function
func Test_ResolveNamespace(t *testing.T) {
	mockCtl := gomock.NewController(t)
	defer mockCtl.Finish()

	// Create a mock client
	k8sClient := mock_client.NewMockClient(mockCtl)

	// Prepare test data
	labelSelector := &v1.LabelSelector{
		MatchLabels: map[string]string{"env": "test"},
	}
	expectedNamespaceList := &core_v1.NamespaceList{
		Items: []core_v1.Namespace{
			{ObjectMeta: v1.ObjectMeta{Name: "test-namespace"}},
		},
	}

	selector, err := v1.LabelSelectorAsSelector(labelSelector)
	assert.NoError(t, err)
	expectedSelector := selector

	// Set up the mock to expect a List call with the correct options
	k8sClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&client.ListOptions{})).
		DoAndReturn(func(ctx context.Context, list *core_v1.NamespaceList, opts ...client.ListOption) error {
			// Verify the selector matches
			listOpts := opts[0].(*client.ListOptions)
			assert.Equal(t, expectedSelector.String(), listOpts.LabelSelector.String())

			// Return the expected namespace list
			*list = *expectedNamespaceList
			return nil
		})

	// Create the service and call the function
	service := &SecurityPolicyService{
		Service: common.Service{
			Client: k8sClient,
		},
	}

	nsList, err := service.ResolveNamespace(labelSelector)

	// Verify results
	assert.NoError(t, err)
	assert.Equal(t, expectedNamespaceList, nsList)
}

func Test_ResolveNamespaceForNsSelectorMatchExpression(t *testing.T) {
	mockCtl := gomock.NewController(t)
	defer mockCtl.Finish()

	// Create a mock client
	k8sClient := mock_client.NewMockClient(mockCtl)

	// With matchExpression Exists/NotExist operator
	nsLabelSelector := &v1.LabelSelector{
		MatchExpressions: nsSelectorMatchExpression,
	}

	expectedNamespaceList := &core_v1.NamespaceList{
		Items: []core_v1.Namespace{
			{ObjectMeta: v1.ObjectMeta{Name: "test-namespace"}},
		},
	}

	selector, err := v1.LabelSelectorAsSelector(nsLabelSelector)
	assert.NoError(t, err)
	expectedSelector := selector

	// Set up the mock to expect a List call with the correct options
	k8sClient.EXPECT().List(gomock.Any(), gomock.Any(), gomock.AssignableToTypeOf(&client.ListOptions{})).
		DoAndReturn(func(ctx context.Context, list *core_v1.NamespaceList, opts ...client.ListOption) error {
			// Verify the selector matches
			listOpts := opts[0].(*client.ListOptions)
			assert.Equal(t, expectedSelector.String(), listOpts.LabelSelector.String())

			// Return the expected namespace list
			*list = *expectedNamespaceList
			return nil
		})

	// Create the service and call the function
	service := &SecurityPolicyService{
		Service: common.Service{
			Client: k8sClient,
		},
	}

	nsList, err := service.ResolveNamespace(nsLabelSelector)

	// Verify results
	assert.NoError(t, err)
	assert.Equal(t, expectedNamespaceList, nsList)
}

func getRuleServiceEntries(portStart, portEnd int, protocol string) *data.StructValue {
	return buildRuleServiceEntries(v1alpha1.SecurityPolicyPort{
		Protocol: core_v1.Protocol(protocol),
		Port:     intstr.FromInt32(int32(portStart)),
		EndPort:  portEnd,
	})
}

func TestResolveNamedPortSkipsVMDestinations(t *testing.T) {
	ns := &core_v1.Namespace{ObjectMeta: v1.ObjectMeta{Name: "ns1", Labels: map[string]string{"kubernetes.io/metadata.name": "ns1"}}}
	pod := &core_v1.Pod{ObjectMeta: v1.ObjectMeta{Name: "other", Namespace: "ns1", Labels: map[string]string{"app": "other"}},
		Spec:   core_v1.PodSpec{Containers: []core_v1.Container{{Ports: []core_v1.ContainerPort{{Name: "http", Protocol: "TCP", ContainerPort: 6001}}}}},
		Status: core_v1.PodStatus{Phase: "Running", PodIP: "10.0.0.1"}}
	selectedPod := pod.DeepCopy()
	selectedPod.Name = "selected"
	selectedPod.Labels = map[string]string{"app": "selected"}
	selectedPod.Status.PodIP = "10.0.0.2"
	selectedPod.Spec.Containers[0].Ports[0].ContainerPort = 8080
	s := &SecurityPolicyService{Service: common.Service{Client: fake.NewClientBuilder().WithObjects(ns, pod, selectedPod).Build()}}
	sp := &v1alpha1.SecurityPolicy{ObjectMeta: v1.ObjectMeta{Namespace: "ns1"}}
	n := &v1.LabelSelector{MatchLabels: ns.Labels}
	vm := v1alpha1.SecurityPolicyPeer{NamespaceSelector: n, VMSelector: &v1.LabelSelector{MatchLabels: map[string]string{"nptcp1": "tcp1"}}}
	port := v1alpha1.SecurityPolicyPort{Protocol: "TCP", Port: intstr.FromString("http")}
	for _, tc := range []struct {
		name  string
		peers []v1alpha1.SecurityPolicyPeer
		want  []nsxutil.PortAddress
	}{
		{"vm", []v1alpha1.SecurityPolicyPeer{vm}, nil},
		{"namespace", []v1alpha1.SecurityPolicyPeer{{NamespaceSelector: n}}, []nsxutil.PortAddress{{Port: 6001, IPs: []string{"10.0.0.1"}}, {Port: 8080, IPs: []string{"10.0.0.2"}}}},
		{"mixed", []v1alpha1.SecurityPolicyPeer{vm, {PodSelector: &v1.LabelSelector{MatchLabels: map[string]string{"app": "selected"}}}}, []nsxutil.PortAddress{{Port: 8080, IPs: []string{"10.0.0.2"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rule := &v1alpha1.SecurityPolicyRule{Direction: &directionOut, To: tc.peers, Ports: []v1alpha1.SecurityPolicyPort{port}}
			got, err := s.resolveNamedPort(sp, rule, port)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, got)
		})
	}
}
