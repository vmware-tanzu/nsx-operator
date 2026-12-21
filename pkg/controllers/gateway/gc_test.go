package gateway

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	mockclient "github.com/vmware-tanzu/nsx-operator/pkg/mock/controller-runtime/client"
	mockdns "github.com/vmware-tanzu/nsx-operator/pkg/mock/dnsrecordprovider"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/dns"
)

func TestGCContributorBeforePrimary(t *testing.T) {
	env := setupTestEnv(t)
	r := env.reconciler
	r.apiResources.routeReconcilers = []routeReconciler{newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](r, dns.ResourceKindHTTPRoute, newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })}
	env.client.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
		list.(*gatewayv1.HTTPRouteList).Items = []gatewayv1.HTTPRoute{{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "live"}}}
		return nil
	})
	primary := types.NamespacedName{Namespace: "ns", Name: "primary"}
	contributor := types.NamespacedName{Namespace: "ns", Name: "contributor"}
	env.dns.EXPECT().ListRecordOwnerResource().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(primary)})
	env.dns.EXPECT().ListRecordContributors().Return(map[string]sets.Set[types.NamespacedName]{dns.ResourceKindHTTPRoute: sets.New(contributor, types.NamespacedName{Namespace: "ns", Name: "live"})})
	first := env.dns.EXPECT().DeleteContributionsByOwnerNN(gomock.Any(), dns.ResourceKindHTTPRoute, "ns", "contributor").Return(true, nil)
	env.dns.EXPECT().DeleteRecordByOwnerNN(gomock.Any(), dns.ResourceKindHTTPRoute, "ns", "primary").Return(true, nil).After(first)
	require.NoError(t, gcOwnerMissingDNSRecords(env.ctx, r, nil))
}

func TestCollectGarbage(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name           string
		gatewayEnabled bool
		setupMock      func(*mockclient.MockClient, *mockdns.MockDNSRecordProvider, *GatewayReconciler)
		wantErr        bool
	}{
		{
			name:           "success",
			gatewayEnabled: true,
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, r *GatewayReconciler) {
				c.EXPECT().List(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				c.EXPECT().Get(ctx, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
				d.EXPECT().ListRecordOwnerResource().Return(map[string]sets.Set[types.NamespacedName]{
					"Gateway": sets.New(types.NamespacedName{Namespace: "ns", Name: "gw1"}),
				}).AnyTimes()
				d.EXPECT().ListRecordContributors().Return(nil).AnyTimes()
				d.EXPECT().ListReferredGatewayNN().Return(sets.New(types.NamespacedName{Namespace: "ns", Name: "gw1"})).AnyTimes()
				d.EXPECT().DeleteRecordByOwnerNN(ctx, gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
			},
			wantErr: false,
		},
		{
			name:           "gateway-disabled",
			gatewayEnabled: false,
			setupMock:      func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, r *GatewayReconciler) {},
			wantErr:        false,
		},
		{
			name:           "list-gateway-error",
			gatewayEnabled: true,
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, r *GatewayReconciler) {
				c.EXPECT().List(ctx, gomock.Any(), gomock.Any()).Return(assert.AnError).Times(1)
			},
			wantErr: true,
		},
		{
			name:           "list-route-error",
			gatewayEnabled: true,
			setupMock: func(c *mockclient.MockClient, d *mockdns.MockDNSRecordProvider, r *GatewayReconciler) {
				rr := newRouteReconciler[*HTTPRoute, gatewayv1.HTTPRoute, *gatewayv1.HTTPRoute](
					r, "HTTPRoute", newHTTPRoute, func() client.ObjectList { return &gatewayv1.HTTPRouteList{} })
				r.apiResources.routeReconcilers = []routeReconciler{rr}

				// Return nil for Gateway list, then error for Route list
				c.EXPECT().List(ctx, gomock.AssignableToTypeOf(&gatewayv1.GatewayList{}), gomock.Any()).Return(nil).Times(1)
				c.EXPECT().List(ctx, gomock.AssignableToTypeOf(&gatewayv1.HTTPRouteList{}), gomock.Any()).Return(assert.AnError).Times(1)

				d.EXPECT().ListRecordOwnerResource().Return(nil).AnyTimes()
				d.EXPECT().ListRecordContributors().Return(nil).AnyTimes()
				d.EXPECT().ListReferredGatewayNN().Return(nil).AnyTimes()
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := setupTestEnv(t)
			r := env.reconciler
			r.apiResources.gatewayEnabled = tc.gatewayEnabled
			r.apiResources.listenerSetEnabled = tc.gatewayEnabled
			r.StatusUpdater = setupMockStatusUpdater(env.ctrl)

			tc.setupMock(env.client, env.dns, r)

			err := r.CollectGarbage(env.ctx)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
