/* Copyright © 2024 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package securitypolicy

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/bindings"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"

	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/ratelimiter"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

func Test_indexBySecurityPolicyUIDForT1(t *testing.T) {
	mId, mTag, mScope := "11111", "11111", common.TagScopeSecurityPolicyCRUID
	m := &model.Group{
		Id:   &mId,
		Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
	}
	s := &model.SecurityPolicy{
		Id:   &mId,
		Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
	}
	r := &model.Rule{
		Id:   &mId,
		Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
	}
	indexByUID := indexBySecurityPolicyUIDForScope(common.TagScopeSecurityPolicyCRUID)

	t.Run("1", func(t *testing.T) {
		got, _ := indexByUID(s)
		if !reflect.DeepEqual(got, []string{"11111"}) {
			t.Errorf("indexBySecurityPolicyUID() = %v, want %v", got, model.Tag{Tag: &mTag, Scope: &mScope})
		}
	})
	t.Run("2", func(t *testing.T) {
		got, _ := indexByUID(m)
		if !reflect.DeepEqual(got, []string{"11111"}) {
			t.Errorf("indexBySecurityPolicyUID() = %v, want %v", got, model.Tag{Tag: &mTag, Scope: &mScope})
		}
	})
	t.Run("3", func(t *testing.T) {
		got, _ := indexByUID(r)
		if !reflect.DeepEqual(got, []string{"11111"}) {
			t.Errorf("indexBySecurityPolicyUID() = %v, want %v", got, model.Tag{Tag: &mTag, Scope: &mScope})
		}
	})
}

func Test_indexBySecurityPolicyUIDForVPC(t *testing.T) {
	mId, mTag, mScope := "11111", "11111", common.TagScopeSecurityPolicyUID
	m := &model.Group{
		Id:   &mId,
		Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
	}
	s := &model.SecurityPolicy{
		Id:   &mId,
		Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
	}
	r := &model.Rule{
		Id:   &mId,
		Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
	}
	indexByUID := indexBySecurityPolicyUIDForScope(common.TagScopeSecurityPolicyUID)

	t.Run("1", func(t *testing.T) {
		got, _ := indexByUID(s)
		if !reflect.DeepEqual(got, []string{"11111"}) {
			t.Errorf("indexBySecurityPolicyUID() = %v, want %v", got, model.Tag{Tag: &mTag, Scope: &mScope})
		}
	})
	t.Run("2", func(t *testing.T) {
		got, _ := indexByUID(m)
		if !reflect.DeepEqual(got, []string{"11111"}) {
			t.Errorf("indexBySecurityPolicyUID() = %v, want %v", got, model.Tag{Tag: &mTag, Scope: &mScope})
		}
	})
	t.Run("3", func(t *testing.T) {
		got, _ := indexByUID(r)
		if !reflect.DeepEqual(got, []string{"11111"}) {
			t.Errorf("indexBySecurityPolicyUID() = %v, want %v", got, model.Tag{Tag: &mTag, Scope: &mScope})
		}
	})
}

func TestSecurityPolicyStoresKeepModeSpecificIndexesIsolated(t *testing.T) {
	t1Service := &SecurityPolicyService{VPCMode: false}
	t1Service.setUpStore(common.TagScopeSecurityPolicyCRUID, false)
	vpcService := &SecurityPolicyService{VPCMode: true}
	vpcService.setUpStore(common.TagScopeSecurityPolicyUID, false)

	sharedID := "same-nsx-resource-id"
	t1UID := "t1-policy-uid"
	vpcUID := "vpc-policy-uid"
	ruleHash := "same-rule-hash"
	tags := []model.Tag{
		{Scope: String(common.TagScopeSecurityPolicyCRUID), Tag: String(t1UID)},
		{Scope: String(common.TagScopeSecurityPolicyUID), Tag: String(vpcUID)},
		{Scope: String(common.TagScopeRuleHash), Tag: String(ruleHash)},
	}

	require.NoError(t, t1Service.securityPolicyStore.Add(&model.SecurityPolicy{Id: String(sharedID), Tags: tags}))
	require.NoError(t, vpcService.securityPolicyStore.Add(&model.SecurityPolicy{Id: String(sharedID), Tags: tags}))
	require.NoError(t, t1Service.ruleStore.Add(&model.Rule{Id: String(sharedID), Tags: tags}))
	require.NoError(t, vpcService.ruleStore.Add(&model.Rule{Id: String(sharedID), Tags: tags}))

	assert.Equal(t, sets.New[string](t1UID), t1Service.securityPolicyStore.ListIndexFuncValues(common.TagScopeSecurityPolicyCRUID))
	assert.Empty(t, t1Service.securityPolicyStore.ListIndexFuncValues(common.TagScopeSecurityPolicyUID))
	assert.Equal(t, sets.New[string](vpcUID), vpcService.securityPolicyStore.ListIndexFuncValues(common.TagScopeSecurityPolicyUID))
	assert.Empty(t, vpcService.securityPolicyStore.ListIndexFuncValues(common.TagScopeSecurityPolicyCRUID))

	assert.Len(t, t1Service.ruleStore.GetByIndexUUIDAndHash(SPIndexByUUIDAndRuleHashFuncKey, t1UID, ruleHash), 1)
	assert.Empty(t, t1Service.ruleStore.GetByIndexUUIDAndHash(SPIndexByUUIDAndRuleHashFuncKey, vpcUID, ruleHash))
	assert.Len(t, vpcService.ruleStore.GetByIndexUUIDAndHash(SPIndexByUUIDAndRuleHashFuncKey, vpcUID, ruleHash), 1)
	assert.Empty(t, vpcService.ruleStore.GetByIndexUUIDAndHash(SPIndexByUUIDAndRuleHashFuncKey, t1UID, ruleHash))
}

func Test_filterTag(t *testing.T) {
	tagScope := common.TagValueScopeSecurityPolicyUID
	tags1 := []model.Tag{{Tag: common.String("sp-uid"), Scope: common.String(common.TagValueScopeSecurityPolicyUID)}}
	tags2 := []model.Tag{{Tag: common.String("cluster-id"), Scope: common.String("cluster")}}
	var emptyRes []string
	type args struct {
		tags     []model.Tag
		tagScope string
	}
	tests := []struct {
		name string
		args args
		want []string
	}{
		{"hit", args{tags: tags1, tagScope: tagScope}, []string{"sp-uid"}},
		{"not-hit", args{tags: tags2, tagScope: tagScope}, emptyRes},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := filterTag(tt.args.tags, tt.args.tagScope); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("%s failed: filterTag() = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func Test_KeyFunc(t *testing.T) {
	Id := "11111"
	g := &model.Group{Id: &Id}
	s := &model.SecurityPolicy{Id: &Id}
	r := &model.Rule{Id: &Id}
	t.Run("1", func(t *testing.T) {
		got, _ := keyFunc(s)
		if got != "11111" {
			t.Errorf("keyFunc() = %v, want %v", got, "11111")
		}
	})
	t.Run("2", func(t *testing.T) {
		got, _ := keyFunc(g)
		if got != "11111" {
			t.Errorf("keyFunc() = %v, want %v", got, "11111")
		}
	})
	t.Run("3", func(t *testing.T) {
		got, _ := keyFunc(r)
		if got != "11111" {
			t.Errorf("keyFunc() = %v, want %v", got, "11111")
		}
	})
}

func Test_InitializeRuleStore(t *testing.T) {
	config2 := nsx.NewConfig("localhost", "1", "1", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, []string{})
	cluster, _ := nsx.NewCluster(config2)
	rc := cluster.NewRestConnector()

	service := SecurityPolicyService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				QueryClient:   &fakeQueryClient{},
				RestConnector: rc,
				NsxConfig: &config.NSXOperatorConfig{
					CoeConfig: &config.CoeConfig{
						Cluster: "k8scl-one:test",
					},
				},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
	}
	ruleCacheIndexer := cache.NewIndexer(keyFunc, cache.Indexers{common.TagScopeSecurityPolicyCRUID: indexBySecurityPolicyUIDForScope(common.TagScopeSecurityPolicyCRUID)})
	ruleStore := &RuleStore{ResourceStore: common.ResourceStore{
		Indexer:     ruleCacheIndexer,
		BindingType: model.RuleBindingType(),
	}}

	wg := sync.WaitGroup{}
	fatalErrors := make(chan error, 3)
	wg.Add(3)

	var tc *bindings.TypeConverter
	patches2 := gomonkey.ApplyMethod(reflect.TypeOf(tc), "ConvertToGolang",
		func(_ *bindings.TypeConverter, d data.DataValue, b bindings.BindingType) (interface{}, []error) {
			mId, mTag, mScope := "11111", "11111", "11111"
			m := model.Rule{
				Id:   &mId,
				Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
			}
			var j interface{} = m
			return j, nil
		})
	defer patches2.Reset()

	service.InitializeResourceStore(&wg, fatalErrors, ResourceTypeRule, nil, ruleStore)
	assert.Empty(t, fatalErrors)
	assert.Equal(t, []string{"11111"}, ruleStore.ListKeys())
}

func Test_InitializeGroupStore(t *testing.T) {
	config2 := nsx.NewConfig("localhost", "1", "1", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, []string{})
	cluster, _ := nsx.NewCluster(config2)
	rc := cluster.NewRestConnector()

	service := SecurityPolicyService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				QueryClient:   &fakeQueryClient{},
				RestConnector: rc,
				NsxConfig: &config.NSXOperatorConfig{
					CoeConfig: &config.CoeConfig{
						Cluster: "k8scl-one:test",
					},
				},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
	}
	groupCacheIndexer := cache.NewIndexer(keyFunc, cache.Indexers{common.TagScopeSecurityPolicyCRUID: indexBySecurityPolicyUIDForScope(common.TagScopeSecurityPolicyCRUID)})
	groupStore := &GroupStore{ResourceStore: common.ResourceStore{
		Indexer:     groupCacheIndexer,
		BindingType: model.GroupBindingType(),
	}}

	wg := sync.WaitGroup{}
	fatalErrors := make(chan error, 3)
	wg.Add(3)

	var tc *bindings.TypeConverter
	patches2 := gomonkey.ApplyMethod(reflect.TypeOf(tc), "ConvertToGolang",
		func(_ *bindings.TypeConverter, d data.DataValue, b bindings.BindingType) (interface{}, []error) {
			mId, mTag, mScope := "11111", "11111", "11111"
			m := model.Group{
				Id:   &mId,
				Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
			}
			var j interface{} = m
			return j, nil
		})
	defer patches2.Reset()

	service.InitializeResourceStore(&wg, fatalErrors, ResourceTypeGroup, nil, groupStore)
	assert.Empty(t, fatalErrors)
	assert.Equal(t, []string{"11111"}, groupStore.ListKeys())
}

func Test_InitializeSecurityPolicyStore(t *testing.T) {
	config2 := nsx.NewConfig("localhost", "1", "1", []string{}, false, 10, 3, 20, 20, true, true, true, ratelimiter.AIMD, nil, nil, []string{})
	cluster, _ := nsx.NewCluster(config2)
	rc := cluster.NewRestConnector()

	service := SecurityPolicyService{
		Service: common.Service{
			NSXClient: &nsx.Client{
				QueryClient:   &fakeQueryClient{},
				RestConnector: rc,
				NsxConfig: &config.NSXOperatorConfig{
					CoeConfig: &config.CoeConfig{
						Cluster: "k8scl-one:test",
					},
				},
			},
			NSXConfig: &config.NSXOperatorConfig{
				CoeConfig: &config.CoeConfig{
					Cluster: "k8scl-one:test",
				},
			},
		},
	}
	securityPolicyCacheIndexer := cache.NewIndexer(keyFunc, cache.Indexers{common.TagScopeSecurityPolicyCRUID: indexBySecurityPolicyUIDForScope(common.TagScopeSecurityPolicyCRUID)})
	securityPolicyStore := &SecurityPolicyStore{ResourceStore: common.ResourceStore{
		Indexer:     securityPolicyCacheIndexer,
		BindingType: model.SecurityPolicyBindingType(),
	}}

	wg := sync.WaitGroup{}
	fatalErrors := make(chan error, 3)
	wg.Add(3)

	var tc *bindings.TypeConverter
	patches2 := gomonkey.ApplyMethod(reflect.TypeOf(tc), "ConvertToGolang",
		func(_ *bindings.TypeConverter, d data.DataValue, b bindings.BindingType) (interface{}, []error) {
			mId, mTag, mScope := "11111", "11111", "11111"
			m := model.SecurityPolicy{
				Id:   &mId,
				Tags: []model.Tag{{Tag: &mTag, Scope: &mScope}},
			}
			var j interface{} = m
			return j, nil
		})
	defer patches2.Reset()

	service.InitializeResourceStore(&wg, fatalErrors, ResourceTypeSecurityPolicy, nil, securityPolicyStore)
	assert.Empty(t, fatalErrors)
	assert.Equal(t, []string{"11111"}, securityPolicyStore.ListKeys())
}

func Test_SecurityPolicyStore_Apply(t *testing.T) {
	securityPolicyCacheIndexer := cache.NewIndexer(keyFunc, cache.Indexers{common.TagScopeSecurityPolicyCRUID: indexBySecurityPolicyUIDForScope(common.TagScopeSecurityPolicyCRUID)})
	resourceStore := common.ResourceStore{
		Indexer:     securityPolicyCacheIndexer,
		BindingType: model.SecurityPolicyBindingType(),
	}
	securityPolicyStore := &SecurityPolicyStore{ResourceStore: resourceStore}
	type args struct {
		i interface{}
	}
	tests := []struct {
		name    string
		args    args
		wantErr assert.ErrorAssertionFunc
	}{
		{"normal", args{i: &model.SecurityPolicy{Id: String("1")}}, assert.NoError},
		{"nil untyped interface", args{i: nil}, assert.NoError},
		{"nil typed interface", args{i: (*model.SecurityPolicy)(nil)}, assert.NoError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.wantErr(t, securityPolicyStore.Apply(tt.args.i), fmt.Sprintf("Apply(%v)", tt.args.i))
		})
	}
}

func Test_RuleStore_Apply(t *testing.T) {
	ruleCacheIndexer := cache.NewIndexer(keyFunc, cache.Indexers{common.TagScopeSecurityPolicyCRUID: indexBySecurityPolicyUIDForScope(common.TagScopeSecurityPolicyCRUID)})
	resourceStore := common.ResourceStore{
		Indexer:     ruleCacheIndexer,
		BindingType: model.RuleBindingType(),
	}
	ruleStore := &RuleStore{ResourceStore: resourceStore}
	type args struct {
		i interface{}
	}
	sp := model.SecurityPolicy{
		DisplayName:    &spName,
		Id:             &spID,
		Scope:          []string{"/infra/domains/k8scl-one/groups/sp_uidA_scope"},
		SequenceNumber: &seq0,
		Rules: []model.Rule{
			{
				DisplayName:       &ruleNameWithPodSelector00,
				Id:                &ruleIDPort000,
				DestinationGroups: []string{"ANY"},
				Direction:         &nsxRuleDirectionIn,
				Scope:             []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_scope"},
				SequenceNumber:    &seq0,
				Services:          []string{"ANY"},
				SourceGroups:      []string{"/infra/domains/k8scl-one/groups/sp_uidA_0_src"},
				Action:            &nsxRuleActionAllow,
				Tags:              basicTags,
			},
			{
				DisplayName:       &ruleNameWithNsSelector00,
				Id:                &ruleIDPort100,
				DestinationGroups: []string{"ANY"},
				Direction:         &nsxRuleDirectionIn,
				Scope:             []string{"ANY"},
				SequenceNumber:    &seq1,
				Services:          []string{"ANY"},
				SourceGroups:      []string{"/infra/domains/k8scl-one/groups/sp_uidA_1_src"},
				Action:            &nsxRuleActionAllow,
				Tags:              basicTags,
			},
		},
	}
	tests := []struct {
		name    string
		args    args
		wantErr assert.ErrorAssertionFunc
	}{
		{"normal", args{i: &sp.Rules}, assert.NoError},
		{"nil untyped interface", args{i: nil}, assert.NoError},
		{"nil typed interface", args{i: (*[]model.Rule)(nil)}, assert.NoError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.wantErr(t, ruleStore.Apply(tt.args.i), fmt.Sprintf("Apply(%v)", tt.args.i))
		})
	}
}

func Test_GroupStore_Apply(t *testing.T) {
	groupCacheIndexer := cache.NewIndexer(keyFunc, cache.Indexers{common.TagScopeSecurityPolicyCRUID: indexBySecurityPolicyUIDForScope(common.TagScopeSecurityPolicyCRUID)})
	resourceStore := common.ResourceStore{
		Indexer:     groupCacheIndexer,
		BindingType: model.GroupBindingType(),
	}
	groupStore := &GroupStore{ResourceStore: resourceStore}
	type args struct {
		i interface{}
	}
	groups := []model.Group{{Id: String("1")}, {Id: String("2")}}
	tests := []struct {
		name    string
		args    args
		wantErr assert.ErrorAssertionFunc
	}{
		{"normal", args{i: &groups}, assert.NoError},
		{"nil untyped interface", args{i: nil}, assert.NoError},
		{"nil typed interface", args{i: (*[]model.Group)(nil)}, assert.NoError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.wantErr(t, groupStore.Apply(tt.args.i), fmt.Sprintf("Apply(%v)", tt.args.i))
		})
	}
}

func Test_ShareStore_Apply(t *testing.T) {
	shareCacheIndexer := cache.NewIndexer(keyFunc, cache.Indexers{common.TagScopeSecurityPolicyCRUID: indexBySecurityPolicyUIDForScope(common.TagScopeSecurityPolicyCRUID)})
	resourceStore := common.ResourceStore{
		Indexer:     shareCacheIndexer,
		BindingType: model.ShareBindingType(),
	}
	shareStore := &ShareStore{ResourceStore: resourceStore}
	type args struct {
		i interface{}
	}
	shares := []model.Share{{Id: String("1")}, {Id: String("2")}}
	tests := []struct {
		name    string
		args    args
		wantErr assert.ErrorAssertionFunc
	}{
		{"normal", args{i: &shares}, assert.NoError},
		{"nil untyped interface", args{i: nil}, assert.NoError},
		{"nil typed interface", args{i: (*[]model.Share)(nil)}, assert.NoError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.wantErr(t, shareStore.Apply(tt.args.i), fmt.Sprintf("Apply(%v)", tt.args.i))
		})
	}
}

func Test_filterRuleHash(t *testing.T) {
	tests := []struct {
		name        string
		tags        []model.Tag
		tagScope    string
		expected    []string
		expectedLen int
	}{
		{
			name: "both SP uid and hash present",
			tags: []model.Tag{
				{
					Scope: String(common.TagValueScopeSecurityPolicyUID),
					Tag:   String("sp-policy-uid-123"),
				},
				{
					Scope: String(common.TagScopeRuleHash),
					Tag:   String("rule-hash-abc"),
				},
			},
			tagScope:    common.TagValueScopeSecurityPolicyUID,
			expected:    []string{"sp-policy-uid-123:rule-hash-abc"},
			expectedLen: 1,
		},
		{
			name: "both NP uid and hash present",
			tags: []model.Tag{
				{
					Scope: String(common.TagScopeNetworkPolicyUID),
					Tag:   String("np-policy-uid-123"),
				},
				{
					Scope: String(common.TagScopeRuleHash),
					Tag:   String("rule-hash-abc"),
				},
			},
			tagScope:    common.TagScopeNetworkPolicyUID,
			expected:    []string{"np-policy-uid-123:rule-hash-abc"},
			expectedLen: 1,
		},
		{
			name: "only uid present",
			tags: []model.Tag{
				{
					Scope: String(common.TagValueScopeSecurityPolicyUID),
					Tag:   String("sp-policy-uid-123"),
				},
			},
			tagScope:    common.TagValueScopeSecurityPolicyUID,
			expected:    []string(nil),
			expectedLen: 0,
		},
		{
			name: "only hash present",
			tags: []model.Tag{
				{
					Scope: String(common.TagScopeRuleHash),
					Tag:   String("rule-hash-def"),
				},
			},
			tagScope:    common.TagValueScopeSecurityPolicyUID,
			expected:    []string(nil),
			expectedLen: 0,
		},
		{
			name: "multiple tags with matching uid and hash",
			tags: []model.Tag{
				{
					Scope: String("other-scope"),
					Tag:   String("other-value"),
				},
				{
					Scope: String(common.TagValueScopeSecurityPolicyUID),
					Tag:   String("policy-uid-789"),
				},
				{
					Scope: String(common.TagScopeRuleHash),
					Tag:   String("rule-hash-xyz"),
				},
				{
					Scope: String("another-scope"),
					Tag:   String("another-value"),
				},
			},
			tagScope:    common.TagValueScopeSecurityPolicyUID,
			expected:    []string{"policy-uid-789:rule-hash-xyz"},
			expectedLen: 1,
		},
		{
			name:        "empty tag slice",
			tags:        []model.Tag{},
			tagScope:    common.TagValueScopeSecurityPolicyUID,
			expected:    []string(nil),
			expectedLen: 0,
		},
		{
			name: "hash nil scope and tag values",
			tags: []model.Tag{
				{
					Scope: nil,
					Tag:   String("other-value"),
				},
				{
					Scope: String(common.TagValueScopeSecurityPolicyUID),
					Tag:   String("policy-uid-789"),
				},
				{
					Scope: String(common.TagScopeRuleHash),
					Tag:   String("rule-hash-xyz"),
				},
				{
					Scope: String("another-scope"),
					Tag:   nil,
				},
			},
			tagScope:    common.TagValueScopeSecurityPolicyUID,
			expected:    []string{"policy-uid-789:rule-hash-xyz"},
			expectedLen: 1,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			result := filterRuleHash(tt.tags, tt.tagScope)
			assert.Equal(t, tt.expected, result)
			assert.Equal(t, tt.expectedLen, len(result))
		})
	}
}

func Test_indexRuleFunc(t *testing.T) {
	tests := []struct {
		name        string
		obj         interface{}
		expected    []string
		wantErr     bool
		errContains string
	}{
		{
			name: "rule with rule ID tag",
			obj: &model.Rule{
				Id: String("rule-1"),
				Tags: []model.Tag{
					{
						Scope: String(common.TagScopeRuleID),
						Tag:   String("rule-id-value-1"),
					},
				},
			},
			expected: []string{"rule-id-value-1"},
			wantErr:  false,
		},
		{
			name: "rule with no rule ID tags",
			obj: &model.Rule{
				Id: String("rule-2"),
				Tags: []model.Tag{
					{
						Scope: String(common.TagScopeRuleHash),
						Tag:   String("hash-value"),
					},
					{
						Scope: String(common.TagValueScopeSecurityPolicyUID),
						Tag:   String("policy-uid"),
					},
				},
			},
			expected: []string{},
			wantErr:  false,
		},
		{
			name:        "non-rule object",
			obj:         &model.Group{},
			expected:    nil,
			wantErr:     true,
			errContains: "indexRuleFunc doesn't support unknown type",
		},
		{
			name:        "nil object",
			obj:         nil,
			expected:    nil,
			wantErr:     true,
			errContains: "indexRuleFunc doesn't support unknown type",
		},
		{
			name:        "string object",
			obj:         "not-a-rule",
			expected:    nil,
			wantErr:     true,
			errContains: "indexRuleFunc doesn't support unknown type",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			result, err := indexRuleFunc(tt.obj)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errContains)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestRuleStore_getByIndexUUIDAndHash(t *testing.T) {
	ruleCacheIndexer := cache.NewIndexer(keyFunc,
		cache.Indexers{
			SPIndexByUUIDAndRuleHashFuncKey: indexSPByUUIDAndRuleHashForScope(common.TagScopeSecurityPolicyUID),
			NPIndexByUUIDAndRuleHashFuncKey: indexNPByUUIDAndRuleHash,
			common.TagScopeRuleID:           indexRuleFunc,
		})
	resourceStore := common.ResourceStore{
		Indexer:     ruleCacheIndexer,
		BindingType: model.RuleBindingType(),
	}
	ruleStore := &RuleStore{ResourceStore: resourceStore}

	spRuleTags := appendRuleIDAndHashTags(vpcBasicTags, "2c822e90", "spA-2c822e90_re0bz")
	npRuleTags := appendRuleIDAndHashTags(npAllowBasicTags, "67410606", "npB-67410606_9u8w9")
	rules := []model.Rule{
		{
			Id:   String("rule-1-80"),
			Tags: spRuleTags,
		},
		{
			Id:   String("rule-2-80"),
			Tags: npRuleTags,
		},
		{
			Id:   String("rule-3-88"),
			Tags: spRuleTags,
		},
	}
	ruleStore.Apply(&rules)

	tests := []struct {
		name              string
		indexKey          string
		uuid              string
		hash              string
		expectedRuleCount int
		expectedRuleIDs   []string
	}{
		{
			name:              "SecurityPolicy Key index",
			indexKey:          SPIndexByUUIDAndRuleHashFuncKey,
			uuid:              tagValuePolicyCRUID,
			hash:              "2c822e90",
			expectedRuleCount: 2,
			expectedRuleIDs:   []string{"rule-1-80", "rule-3-88"},
		},
		{
			name:              "NetworkPolicy Key index",
			indexKey:          NPIndexByUUIDAndRuleHashFuncKey,
			uuid:              string(npWithNsSelecotr.UID + "_allow"),
			hash:              "67410606",
			expectedRuleCount: 1,
			expectedRuleIDs:   []string{"rule-2-80"},
		},
		{
			name:              "no matching rules with invalid key",
			indexKey:          "spUUIDAndRuleHash",
			uuid:              tagValuePolicyCRUID,
			hash:              "2c822e90",
			expectedRuleCount: 0,
			expectedRuleIDs:   []string{},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			result := ruleStore.GetByIndexUUIDAndHash(tt.indexKey, tt.uuid, tt.hash)

			assert.Equal(t, tt.expectedRuleCount, len(result))
			if tt.expectedRuleCount > 0 {
				resultIDs := make([]string, 0, len(result))
				for _, rule := range result {
					resultIDs = append(resultIDs, *rule.Id)
				}
				assert.ElementsMatch(t, tt.expectedRuleIDs, resultIDs)
			}
		})
	}
}
