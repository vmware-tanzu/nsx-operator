/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	mockdns "github.com/vmware-tanzu/nsx-operator/pkg/mock/dnsrecordprovider"
	servicecommon "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
	extann "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/annotations"
	extdns "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/endpoint"
)

// stubValidatedRows mimics ValidateEndpointsByZone for *.example.com under /zones/t.
func stubValidatedRows(eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
	const zpath = "/orgs/org1/projects/proj1/dns-services/dns1/zones/t"
	var rows []dns.EndpointRow
	for _, ep := range eps {
		if ep == nil {
			continue
		}
		dn := strings.ToLower(strings.TrimSpace(ep.DNSName))
		if !strings.HasSuffix(dn, ".example.com") {
			return nil, nil, fmt.Errorf("hostname %q does not match stub allowed domain", ep.DNSName)
		}
		rel := strings.TrimSuffix(dn, ".example.com")
		rel = strings.TrimPrefix(rel, ".")
		rows = append(rows, *dns.NewEndpointRow(ep, zpath, rel))
	}
	return rows, map[string]string{zpath: "example.com"}, nil
}

func TestTargetsFromLoadBalancerIngress_table(t *testing.T) {
	tests := []struct {
		name    string
		ingress []v1.LoadBalancerIngress
		want    []string
	}{
		{
			name: "ip_and_hostname",
			ingress: []v1.LoadBalancerIngress{
				{IP: "10.0.0.1"},
				{Hostname: "lb.vendor.example"},
			},
			want: []string{"10.0.0.1", "lb.vendor.example"},
		},
		{
			name:    "empty",
			ingress: nil,
			want:    nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := targetsFromLoadBalancerIngress(tt.ingress)
			if tt.want == nil {
				require.Empty(t, got)
				return
			}
			assert.ElementsMatch(t, tt.want, []string(got))
		})
	}
}

func TestReconcileLoadBalancerServiceDNS(t *testing.T) {
	ctx := context.Background()
	scheme := serviceLbTestScheme(t)

	makeLbSvc := func(ns, name, uid, hostname, ip string) *v1.Service {
		svc := &v1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid)},
			Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
		}
		if hostname != "" {
			svc.Annotations = map[string]string{extann.HostnameKey: hostname}
		}
		if ip != "" {
			svc.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: ip}}
		}
		return svc
	}

	tests := []struct {
		name      string
		svc       *v1.Service
		setupMock func(m *mockdns.MockDNSRecordProvider)
		wantErr   bool
	}{
		{
			name: "hostname_with_ip_publishes",
			svc:  makeLbSvc("ns1", "lb", "u1", "app.example.com", "203.0.113.5"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
						rows, allowed, err := stubValidatedRows(eps)
						return rows, allowed, err
					}).Times(1)
				m.EXPECT().CreateOrUpdateRecords(gomock.Any(), gomock.Any()).Return(true, nil).Times(1)
			},
		},
		{
			name: "dnsZoneValidationError_deletesOutsideAllowed",
			svc:  makeLbSvc("ns1", "lb", "u4", "app.example.com", "203.0.113.6"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				allowed := map[string]string{"/zones/t": "example.com"}
				m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					nil, allowed, &dns.DNSZoneValidationError{Msg: "zone mismatch"}).Times(1)
				m.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindService, "ns1", "lb").Return(false, nil).Times(1)
			},
		},
		{
			name: "owned_by_gateway",
			svc: func() *v1.Service {
				s := makeLbSvc("ns1", "lb-gw", "u10", "app.example.com", "203.0.113.5")
				s.OwnerReferences = []metav1.OwnerReference{{Kind: "Gateway", Name: "gw1"}}
				return s
			}(),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				// Should skip DNS batch and delete any existing records
				m.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindService, "ns1", "lb-gw").Return(true, nil).Times(1)
			},
		},
		{
			name: "validate_endpoints_returns_zero_rows",
			svc:  makeLbSvc("ns1", "lb-zero-rows", "u11", "app.example.com", "203.0.113.5"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, nil).Times(1)
				m.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindService, "ns1", "lb-zero-rows").Return(true, nil).Times(1)
			},
		},
		{
			name: "validate_endpoints_returns_error",
			svc:  makeLbSvc("ns1", "lb-val-err", "u12", "app.example.com", "203.0.113.5"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, fmt.Errorf("some other error")).Times(1)
			},
			wantErr: true,
		},
		{
			name: "empty_targets",
			svc:  makeLbSvc("ns1", "lb-empty-targets", "u9", "app.example.com", ""),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				// No interactions expected, just returns nil, nil, nil internally
				m.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindService, "ns1", "lb-empty-targets").Return(true, nil).Times(1)
			},
		},
		{
			name: "dnsZoneValidationError_deletesOutsideAllowed_error",
			svc:  makeLbSvc("ns1", "lb-err2", "u5", "app.example.com", "203.0.113.6"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				allowed := map[string]string{"/zones/t": "example.com"}
				m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					nil, allowed, &dns.DNSZoneValidationError{Msg: "zone mismatch"}).Times(1)
				m.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindService, "ns1", "lb-err2").Return(false, fmt.Errorf("mock delete error")).Times(1)
			},
			wantErr: true,
		},
		{
			name: "stale_dns_records_deletes_error",
			svc:  makeLbSvc("ns1", "lb-stale-err", "u7", "app.example.com", "203.0.113.6"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, nil).Times(1)
				m.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindService, "ns1", "lb-stale-err").Return(false, fmt.Errorf("mock error")).Times(1)
			},
			wantErr: true,
		},
		{
			name: "create_or_update_dns_records_error",
			svc:  makeLbSvc("ns1", "lb-create-err", "u8", "app.example.com", "203.0.113.6"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
						rows, allowed, err := stubValidatedRows(eps)
						return rows, allowed, err
					}).Times(1)
				m.EXPECT().CreateOrUpdateRecords(gomock.Any(), gomock.Any()).Return(false, fmt.Errorf("mock create error")).Times(1)
			},
			wantErr: true,
		},
		{
			name: "no_annotation_skips",
			svc:  makeLbSvc("ns1", "lb", "u3", "", "203.0.113.5"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				m.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindService, "ns1", "lb").Return(false, nil).Times(1)
			},
		},
		{
			name: "invalid_annotation_extra_commas_and_spaces",
			svc:  makeLbSvc("ns1", "lb", "u4", "  app.example.com  , ,  ", "203.0.113.5"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				allowed := map[string]string{"/zones/t": "example.com"}
				m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(namespace string, owner *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
						require.Len(t, eps, 3)
						require.Equal(t, "app.example.com", eps[0].DNSName)
						require.Equal(t, "", eps[1].DNSName)
						require.Equal(t, "", eps[2].DNSName)
						return []dns.EndpointRow{*dns.NewEndpointRow(&extdns.Endpoint{DNSName: "app.example.com", Targets: []string{"203.0.113.5"}, RecordType: "A"}, "/zones/t", "app")}, allowed, nil
					}).Times(1)
				m.EXPECT().CreateOrUpdateRecords(gomock.Any(), gomock.Any()).Return(true, nil).Times(1)
			},
		},
		{
			name: "invalid_annotation_wildcard",
			svc:  makeLbSvc("ns1", "lb", "u5", "*.example.com", "203.0.113.5"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				allowed := map[string]string{"/zones/t": "example.com"}
				m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
					func(namespace string, owner *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
						require.Len(t, eps, 1)
						require.Equal(t, "*.example.com", eps[0].DNSName)
						return nil, allowed, nil
					}).Times(1)
				m.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindService, "ns1", "lb").Return(false, nil).Times(1)
			},
		},
		{
			name: "invalid_annotation_empty_hostname",
			svc:  makeLbSvc("ns1", "lb", "u6", " , ", "203.0.113.5"),
			setupMock: func(m *mockdns.MockDNSRecordProvider) {
				allowed := map[string]string{"/zones/t": "example.com"}
				m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(
					nil, allowed, &dns.DNSZoneValidationError{Msg: "empty hostname"}).Times(1)

				m.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindService, "ns1", "lb").Return(false, nil).Times(1)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockCtl := gomock.NewController(t)
			t.Cleanup(func() { mockCtl.Finish() })
			m := mockdns.NewMockDNSRecordProvider(mockCtl)
			assignDNSListStubs(m)
			tt.setupMock(m)
			r := &ServiceLbReconciler{
				Client: serviceLbFakeClient(scheme, false, tt.svc),
				DNS:    m,
			}
			err := r.reconcileLoadBalancerServiceDNS(ctx, tt.svc)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestServiceLbReconciler_Reconcile_dnsOnDelete(t *testing.T) {
	ctx := context.Background()
	scheme := serviceLbTestScheme(t)
	mockCtl := gomock.NewController(t)
	t.Cleanup(func() { mockCtl.Finish() })
	m := mockdns.NewMockDNSRecordProvider(mockCtl)
	assignDNSListStubs(m)
	m.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindService, "ns1", "gone").Return(false, nil).Times(1)
	r := &ServiceLbReconciler{
		Client:   serviceLbFakeClient(scheme, false),
		DNS:      m,
		Recorder: fakeRecorder{},
	}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns1", Name: "gone"}})
	require.NoError(t, err)
}

// TestReconcileLoadBalancerServiceDNS_nonZoneValidationErrUpdatesCondition verifies that when
// buildLoadBalancerServiceDNSBatch returns a plain (non-DNSZoneValidationError) error, the
// reconciler still sets the Ready condition to False/DNSRecordFailed and returns the error.
func TestReconcileLoadBalancerServiceDNS_nonZoneValidationErrUpdatesCondition(t *testing.T) {
	ctx := context.Background()
	scheme := serviceLbTestScheme(t)
	mockCtl := gomock.NewController(t)
	t.Cleanup(func() { mockCtl.Finish() })
	m := mockdns.NewMockDNSRecordProvider(mockCtl)
	assignDNSListStubs(m)

	infraErr := fmt.Errorf("vpc service unavailable")
	m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil, infraErr).Times(1)

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "ns1",
			Name:        "lb",
			UID:         "u-infra",
			Annotations: map[string]string{extann.HostnameKey: "app.example.com"},
			Generation:  2,
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
		Status: v1.ServiceStatus{
			LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "203.0.113.5"}}},
		},
	}
	r := &ServiceLbReconciler{
		Client: serviceLbFakeClient(scheme, true, svc),
		DNS:    m,
	}
	err := r.reconcileLoadBalancerServiceDNS(ctx, svc)
	require.ErrorIs(t, err, infraErr)

	got := &v1.Service{}
	require.NoError(t, r.Client.Get(ctx, types.NamespacedName{Namespace: "ns1", Name: "lb"}, got))
	c := meta.FindStatusCondition(got.Status.Conditions, serviceDNSReadyConditionType)
	require.NotNil(t, c, "Ready condition must be set even for non-DNSZoneValidationError")
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, reasonServiceDNSRecordFailed, c.Reason)
	assert.Contains(t, c.Message, "vpc service unavailable")
}

func TestServiceLbReconciler_updateServiceDNSReadyCondition_table(t *testing.T) {
	ctx := context.Background()
	scheme := serviceLbTestScheme(t)

	tests := []struct {
		name       string
		configured []string
		err        error
		wantStatus metav1.ConditionStatus
		wantReason string
		wantMsg    string
	}{
		{
			name:       "success_sets_true_with_configured_hostnames",
			configured: []string{"app.example.com", "api.example.com"},
			err:        nil,
			wantStatus: metav1.ConditionTrue,
			wantReason: reasonServiceDNSRecordConfigured,
			wantMsg:    "app.example.com,api.example.com",
		},
		{
			name:       "error_sets_false_with_error_message",
			configured: []string{"app.example.com"},
			err:        fmt.Errorf("zone validation failed"),
			wantStatus: metav1.ConditionFalse,
			wantReason: reasonServiceDNSRecordFailed,
			wantMsg:    "zone validation failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := &v1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "lb", Generation: 3},
				Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
			}
			r := &ServiceLbReconciler{Client: serviceLbFakeClient(scheme, true, svc)}
			nn := types.NamespacedName{Namespace: "ns1", Name: "lb"}
			require.NoError(t, r.updateServiceDNSReadyCondition(ctx, svc, tt.configured, tt.err))
			got := &v1.Service{}
			require.NoError(t, r.Client.Get(ctx, nn, got))
			c := meta.FindStatusCondition(got.Status.Conditions, serviceDNSReadyConditionType)
			require.NotNil(t, c)
			assert.Equal(t, tt.wantStatus, c.Status)
			assert.Equal(t, tt.wantReason, c.Reason)
			assert.Equal(t, tt.wantMsg, c.Message)
			assert.Equal(t, int64(3), c.ObservedGeneration)
		})
	}
}

func TestServiceLbReconciler_DNSReadyTracksAppliedHostname(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "ns1", Name: "lb"}
	transition := metav1.Unix(100, 0)
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: key.Namespace, Name: key.Name,
			Annotations: map[string]string{
				extann.HostnameKey:       "new.example.com, second.example.com",
				extann.LegacyHostnameKey: "legacy.example.com",
			},
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
		Status: v1.ServiceStatus{Conditions: []metav1.Condition{{
			Type: serviceDNSReadyConditionType, Status: metav1.ConditionTrue,
			Reason: reasonServiceDNSRecordConfigured, Message: "old.example.com",
			LastTransitionTime: transition,
		}}},
	}
	r := &ServiceLbReconciler{Client: serviceLbFakeClient(serviceLbTestScheme(t), true, svc)}
	read := func() *metav1.Condition {
		current := &v1.Service{}
		require.NoError(t, r.Client.Get(ctx, key, current))
		return meta.FindStatusCondition(current.Status.Conditions, serviceDNSReadyConditionType)
	}
	stale := svc.DeepCopy()
	stale.Annotations[extann.HostnameKey] = "obsolete.example.com"
	require.NoError(t, r.updateServiceDNSReadyCondition(ctx, stale, []string{"obsolete.example.com"}, nil))
	require.Equal(t, "old.example.com", read().Message)

	require.NoError(t, r.updateServiceDNSReadyCondition(ctx, svc, []string{"new.example.com", "second.example.com"}, nil))
	ready := read()
	require.Equal(t, metav1.ConditionTrue, ready.Status)
	require.Equal(t, "new.example.com,second.example.com", ready.Message)
	require.True(t, ready.LastTransitionTime.Equal(&transition))
}

func TestServiceLbReconciler_updateServiceDNSReadyCondition_skipsObsoleteResult(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "ns1", Name: "lb"}
	current := func() *v1.Service {
		return &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: key.Namespace, Name: key.Name, UID: "uid-1", Generation: 3,
				Annotations: map[string]string{extann.HostnameKey: "App.example.com"},
			},
			Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
			Status: v1.ServiceStatus{LoadBalancer: v1.LoadBalancerStatus{
				Ingress: []v1.LoadBalancerIngress{{IP: "203.0.113.1"}, {IP: "203.0.113.2"}},
			}},
		}
	}
	tests := []struct {
		name        string
		reconciled  func(*v1.Service)
		wantWritten bool
	}{
		{name: "unchanged_service_is_written", reconciled: func(*v1.Service) {}, wantWritten: true},
		{name: "uid_changed_is_skipped", reconciled: func(s *v1.Service) { s.UID = "uid-0" }},
		{name: "generation_changed_is_skipped", reconciled: func(s *v1.Service) { s.Generation = 2 }},
		{
			name:       "hostname_changed_is_skipped",
			reconciled: func(s *v1.Service) { s.Annotations[extann.HostnameKey] = "other.example.com" },
		},
		{
			// Raw-text comparison: a case-only edit is a change, so the old result must not be written.
			name:       "case_only_hostname_change_is_skipped",
			reconciled: func(s *v1.Service) { s.Annotations[extann.HostnameKey] = "app.example.com" },
		},
		{
			// The records were built from the previous ingress targets, so the result must not be written.
			name: "ingress_ip_changed_is_skipped",
			reconciled: func(s *v1.Service) {
				s.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.1"}, {IP: "203.0.113.9"}}
			},
		},
		{
			name:       "ingress_removed_is_skipped",
			reconciled: func(s *v1.Service) { s.Status.LoadBalancer.Ingress = nil },
		},
		{
			name: "ingress_target_added_is_skipped",
			reconciled: func(s *v1.Service) {
				s.Status.LoadBalancer.Ingress = append(s.Status.LoadBalancer.Ingress, v1.LoadBalancerIngress{Hostname: "lb.example.com"})
			},
		},
		{
			// Targets are compared after the normalization used to build the records (sorted, unique,
			// trimmed), so a reorder or a duplicate does not make the result obsolete.
			name: "ingress_reordered_is_written",
			reconciled: func(s *v1.Service) {
				s.Status.LoadBalancer.Ingress = []v1.LoadBalancerIngress{{IP: "203.0.113.2"}, {IP: "203.0.113.1"}, {IP: " 203.0.113.1 "}}
			},
			wantWritten: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored := current()
			r := &ServiceLbReconciler{Client: serviceLbFakeClient(serviceLbTestScheme(t), true, stored)}
			reconciled := current()
			tt.reconciled(reconciled)
			require.NoError(t, r.updateServiceDNSReadyCondition(ctx, reconciled, []string{"App.example.com"}, nil))
			got := &v1.Service{}
			require.NoError(t, r.Client.Get(ctx, key, got))
			c := meta.FindStatusCondition(got.Status.Conditions, serviceDNSReadyConditionType)
			if !tt.wantWritten {
				assert.Nil(t, c)
				return
			}
			require.NotNil(t, c)
			assert.Equal(t, "App.example.com", c.Message)
		})
	}
}

func TestServiceLbReconciler_updateServiceDNSReadyCondition_legacyHostnameAnnotation(t *testing.T) {
	ctx := context.Background()
	key := types.NamespacedName{Namespace: "ns1", Name: "lb"}
	legacyOnly := func(value string) *v1.Service {
		return &v1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: key.Namespace, Name: key.Name, UID: "uid-1", Generation: 1,
				Annotations: map[string]string{extann.LegacyHostnameKey: value},
			},
			Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
		}
	}
	tests := []struct {
		name        string
		stored      *v1.Service
		wantWritten bool
	}{
		{name: "unchanged_legacy_annotation_is_written", stored: legacyOnly("legacy.example.com"), wantWritten: true},
		{name: "changed_legacy_annotation_is_skipped", stored: legacyOnly("other.example.com")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &ServiceLbReconciler{Client: serviceLbFakeClient(serviceLbTestScheme(t), true, tt.stored)}
			reconciled := legacyOnly("legacy.example.com")
			require.NoError(t, r.updateServiceDNSReadyCondition(ctx, reconciled, []string{"legacy.example.com"}, nil))
			got := &v1.Service{}
			require.NoError(t, r.Client.Get(ctx, key, got))
			c := meta.FindStatusCondition(got.Status.Conditions, serviceDNSReadyConditionType)
			if !tt.wantWritten {
				assert.Nil(t, c)
				return
			}
			require.NotNil(t, c)
			assert.Equal(t, metav1.ConditionTrue, c.Status)
			assert.Equal(t, "legacy.example.com", c.Message)
		})
	}
}

func TestConfiguredDNSHostnames(t *testing.T) {
	const zpath = "/orgs/org1/projects/proj1/dns-services/dns1/zones/t"
	row := func(name, recordType string) dns.EndpointRow {
		return *dns.NewEndpointRow(extdns.NewEndpointWithTTL(name, recordType, 0, "203.0.113.5"), zpath, "")
	}
	tests := []struct {
		name  string
		batch *dns.AggregatedDNSEndpoints
		want  []string
	}{
		{name: "nil_batch", batch: nil, want: nil},
		{name: "no_rows", batch: &dns.AggregatedDNSEndpoints{}, want: nil},
		{
			name: "dedupes_record_types_and_keeps_row_order",
			batch: &dns.AggregatedDNSEndpoints{Rows: []dns.EndpointRow{
				row("b.example.com", extdns.RecordTypeA),
				row("b.example.com", extdns.RecordTypeAAAA),
				row("a.example.com", extdns.RecordTypeA),
			}},
			want: []string{"b.example.com", "a.example.com"},
		},
		{
			name:  "skips_rows_without_endpoint",
			batch: &dns.AggregatedDNSEndpoints{Rows: []dns.EndpointRow{{}, row("a.example.com", extdns.RecordTypeA)}},
			want:  []string{"a.example.com"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, configuredDNSHostnames(tt.batch))
		})
	}
}

func TestReconcileLoadBalancerServiceDNS_readyMessageListsOnlyConfiguredHostnames(t *testing.T) {
	ctx := context.Background()
	mockCtl := gomock.NewController(t)
	t.Cleanup(func() { mockCtl.Finish() })
	m := mockdns.NewMockDNSRecordProvider(mockCtl)
	assignDNSListStubs(m)

	// A DNS label longer than 63 characters is dropped while building endpoints.
	tooLong := strings.Repeat("a", 64) + ".example.com"
	m.EXPECT().ValidateEndpointsByZone(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ string, _ *dns.ResourceRef, eps []*extdns.Endpoint) ([]dns.EndpointRow, map[string]string, error) {
			// Wildcards are skipped without an error, as in DNSRecordService.ValidateEndpointsByZone.
			var kept []*extdns.Endpoint
			for _, ep := range eps {
				if !strings.HasPrefix(ep.DNSName, "*.") {
					kept = append(kept, ep)
				}
			}
			return stubValidatedRows(kept)
		}).Times(1)
	var applied *dns.AggregatedDNSEndpoints
	m.EXPECT().CreateOrUpdateRecords(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, batch *dns.AggregatedDNSEndpoints) (bool, error) {
			applied = batch
			return true, nil
		}).Times(1)

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns1", Name: "lb", UID: "u-1", Generation: 1,
			Annotations: map[string]string{extann.HostnameKey: "app.example.com,*.example.com," + tooLong + ",api.example.com"},
		},
		Spec: v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
		Status: v1.ServiceStatus{
			LoadBalancer: v1.LoadBalancerStatus{Ingress: []v1.LoadBalancerIngress{{IP: "203.0.113.5"}, {IP: "2001:db8::5"}}},
		},
	}
	r := &ServiceLbReconciler{Client: serviceLbFakeClient(serviceLbTestScheme(t), true, svc), DNS: m}
	require.NoError(t, r.reconcileLoadBalancerServiceDNS(ctx, svc))
	require.NotNil(t, applied)
	require.Len(t, applied.Rows, 4, "A and AAAA rows for each configured hostname")

	got := &v1.Service{}
	require.NoError(t, r.Client.Get(ctx, types.NamespacedName{Namespace: "ns1", Name: "lb"}, got))
	c := meta.FindStatusCondition(got.Status.Conditions, serviceDNSReadyConditionType)
	require.NotNil(t, c)
	assert.Equal(t, metav1.ConditionTrue, c.Status)
	assert.Equal(t, reasonServiceDNSRecordConfigured, c.Reason)
	assert.Equal(t, "app.example.com,api.example.com", c.Message)
}

func TestServiceLbReconciler_removeServiceDNSReadyCondition(t *testing.T) {
	ctx := context.Background()
	scheme := serviceLbTestScheme(t)
	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns1", Name: "lb"},
		Spec:       v1.ServiceSpec{Type: v1.ServiceTypeLoadBalancer},
		Status: v1.ServiceStatus{
			Conditions: []metav1.Condition{{
				Type: serviceDNSReadyConditionType, Status: metav1.ConditionTrue, Reason: reasonServiceDNSRecordConfigured,
			}},
		},
	}
	r := &ServiceLbReconciler{Client: serviceLbFakeClient(scheme, true, svc)}
	nn := types.NamespacedName{Namespace: "ns1", Name: "lb"}
	require.NoError(t, r.removeServiceDNSReadyCondition(ctx, nn))
	got := &v1.Service{}
	require.NoError(t, r.Client.Get(ctx, nn, got))
	assert.Nil(t, meta.FindStatusCondition(got.Status.Conditions, serviceDNSReadyConditionType))
}

func TestIsOwnedByGateway(t *testing.T) {
	tests := []struct {
		name      string
		ownerRefs []metav1.OwnerReference
		want      bool
	}{
		{
			name:      "no_owner_refs",
			ownerRefs: nil,
			want:      false,
		},
		{
			name:      "owned_by_gateway",
			ownerRefs: []metav1.OwnerReference{{Kind: "Gateway", Name: "parent"}},
			want:      true,
		},
		{
			name:      "owned_by_deployment",
			ownerRefs: []metav1.OwnerReference{{Kind: "Deployment", Name: "parent"}},
			want:      false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isOwnedByGateway(tt.ownerRefs))
		})
	}
}

func TestParseDNSHostnamesFromAnnotation(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		want        []string
	}{
		{
			name:        "nil annotations",
			annotations: nil,
			want:        nil,
		},
		{
			name:        "empty annotations",
			annotations: map[string]string{},
			want:        nil,
		},
		{
			name:        "skip annotation ignored on service",
			annotations: map[string]string{servicecommon.AnnotationsDNSSkip: "true", extann.HostnameKey: "example.com"},
			want:        []string{"example.com"},
		},
		{
			name:        "stable annotation",
			annotations: map[string]string{extann.HostnameKey: "stable.example.com"},
			want:        []string{"stable.example.com"},
		},
		{
			name:        "alpha annotation fallback",
			annotations: map[string]string{extann.LegacyHostnameKey: "alpha.example.com"},
			want:        []string{"alpha.example.com"},
		},
		{
			name: "both annotations stable wins",
			annotations: map[string]string{
				extann.HostnameKey:       "stable.example.com",
				extann.LegacyHostnameKey: "alpha.example.com",
			},
			want: []string{"stable.example.com"},
		},
		{
			name: "stable empty overrides alpha fallback",
			annotations: map[string]string{
				extann.HostnameKey:       "",
				extann.LegacyHostnameKey: "alpha.example.com",
			},
			want: []string{""},
		},
		{
			name:        "stable empty string alone",
			annotations: map[string]string{extann.HostnameKey: ""},
			want:        []string{""},
		},
		{
			name:        "stable whitespace string alone",
			annotations: map[string]string{extann.HostnameKey: "   "},
			want:        []string{""},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseDNSHostnamesFromAnnotation(tc.annotations)
			assert.Equal(t, tc.want, got)
		})
	}
}
