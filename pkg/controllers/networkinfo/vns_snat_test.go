package networkinfo

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/orgs/projects/transit_gateways"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/vpc"
)

type freshVNSProjectsClient struct {
	orgs.ProjectsClient
	project model.Project
}

func (c freshVNSProjectsClient) Get(_, _ string, _ *bool) (model.Project, error) {
	return c.project, nil
}

type freshVNSTransitGatewayAttachmentsClient struct {
	transit_gateways.AttachmentsClient
	result model.TransitGatewayAttachmentListResult
}

func (c freshVNSTransitGatewayAttachmentsClient) List(string, string, string, *string, *bool, *bool, *string, *int64, *bool, *string) (model.TransitGatewayAttachmentListResult, error) {
	return c.result, nil
}

func TestReconcileReadyVNSReportsLBCapability(t *testing.T) {
	ctx := context.Background()
	system := &v1alpha1.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: common.SystemVPCNetworkConfigurationName},
		Spec:       v1alpha1.VPCNetworkConfigurationSpec{NSXProject: "/orgs/default/projects/ape", VPCConnectivityProfile: "/orgs/default/projects/ape/vpc-connectivity-profiles/default"},
		Status:     v1alpha1.VPCNetworkConfigurationStatus{Conditions: []v1alpha1.Condition{{Type: v1alpha1.ServiceClusterReady, Status: corev1.ConditionTrue}}},
	}
	r := createNetworkInfoReconciler([]client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}},
		&v1alpha1.NetworkInfo{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", Namespace: "kube-system"}}, system,
	})
	p := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, _ context.Context, _ string) (string, error) {
		return common.SystemVPCNetworkConfigurationName, nil
	})
	defer p.Reset()
	p.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
		return system, true, nil
	})
	p.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) { return vpc.NSXLB, nil })
	p.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
		return v1alpha1.FullStackVPC, nil
	})
	p.ApplyMethod(reflect.TypeOf(r.Service), "GetVpcConnectivityProfile", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string) (*model.VpcConnectivityProfile, error) {
		return &model.VpcConnectivityProfile{ServiceGateway: &model.VpcServiceGatewayConfig{Enable: common.Bool(true)}}, nil
	})
	wantErr := errors.New("stop after capability check")
	p.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, _ context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider, _ bool, _ bool) (*model.Vpc, error) {
		return nil, wantErr
	})
	var capability *bool
	p.ApplyFunc(setVPCNetworkConfigurationStatusWithLBCapability, func(_ context.Context, _ client.Client, _ *v1alpha1.VPCNetworkConfiguration, ready bool) {
		capability = &ready
	})
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kube-system", Name: "kube-system"}})
	require.ErrorIs(t, err, wantErr)
	require.NotNil(t, capability)
	require.True(t, *capability)
}

func TestReconcileFreshVNSProfileUsesProjectBinding(t *testing.T) {
	ctx := context.Background()
	profilePath := "/orgs/default/projects/ape/vpc-connectivity-profiles/default"
	system := &v1alpha1.VPCNetworkConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: common.SystemVPCNetworkConfigurationName},
		Spec: v1alpha1.VPCNetworkConfigurationSpec{
			NSXProject:             "/orgs/default/projects/ape",
			VPCConnectivityProfile: profilePath,
		},
	}
	r := createNetworkInfoReconciler([]client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}},
		&v1alpha1.NetworkInfo{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", Namespace: "kube-system"}},
		system,
	})
	p := gomonkey.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkconfigNameFromNS", func(_ *vpc.VPCService, _ context.Context, _ string) (string, error) {
		return common.SystemVPCNetworkConfigurationName, nil
	})
	defer p.Reset()
	p.ApplyMethod(reflect.TypeOf(r.Service), "GetVPCNetworkConfig", func(_ *vpc.VPCService, _ string) (*v1alpha1.VPCNetworkConfiguration, bool, error) {
		return system, true, nil
	})
	p.ApplyMethod(reflect.TypeOf(r.Service), "GetLBProvider", func(_ *vpc.VPCService) (vpc.LBProvider, error) {
		return vpc.NSXLB, nil
	})
	p.ApplyMethod(reflect.TypeOf(r.Service), "GetNetworkStackFromNC", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration) (v1alpha1.NetworkStackType, error) {
		return v1alpha1.FullStackVPC, nil
	})
	profile := model.VpcConnectivityProfile{
		ExternalIpBlocks:   []string{"/orgs/default/projects/ape/ip-blocks/external"},
		TransitGatewayPath: common.String("/orgs/default/projects/ape/transit-gateways/tgw"),
		ServiceGateway:     &model.VpcServiceGatewayConfig{Enable: common.Bool(true)},
	}
	profileClient := r.Service.Service.NSXClient.VPCConnectivityProfilesClient
	p.ApplyMethodSeq(reflect.TypeOf(profileClient), "Get", []gomonkey.OutputCell{{
		Values: gomonkey.Params{profile, nil}, Times: 2,
	}})
	r.Service.Service.NSXClient.ProjectClient = freshVNSProjectsClient{project: model.Project{
		SiteInfos: []model.SiteInfo{{EdgeClusterPaths: []string{
			"/infra/sites/default/enforcement-points/default/virtual-network-service-clusters/vns-1",
		}}},
	}}
	r.Service.Service.NSXClient.TransitGatewayAttachmentClient = freshVNSTransitGatewayAttachmentsClient{
		result: model.TransitGatewayAttachmentListResult{Results: []model.TransitGatewayAttachment{{
			ConnectionPath: common.String("/infra/distributed-vlan-connections/dv-1"),
		}}},
	}
	wantErr := errors.New("stop after VNS capability check")
	p.ApplyMethod(reflect.TypeOf(r.Service), "CreateOrUpdateVPC", func(_ *vpc.VPCService, _ context.Context, _ *v1alpha1.NetworkInfo, _ *v1alpha1.VPCNetworkConfiguration, _ vpc.LBProvider, _ bool, _ bool) (*model.Vpc, error) {
		return nil, wantErr
	})

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "kube-system", Name: "kube-system"}})
	require.ErrorIs(t, err, wantErr)

	gotSystem := &v1alpha1.VPCNetworkConfiguration{}
	require.NoError(t, r.Client.Get(ctx, client.ObjectKey{Name: common.SystemVPCNetworkConfigurationName}, gotSystem))
	require.True(t, conditionStatus(gotSystem.Status.Conditions, v1alpha1.ServiceClusterReady, corev1.ConditionTrue))
	require.True(t, conditionStatus(gotSystem.Status.Conditions, v1alpha1.LBCapability, corev1.ConditionTrue))
}

func conditionStatus(conditions []v1alpha1.Condition, conditionType v1alpha1.ConditionType, status corev1.ConditionStatus) bool {
	for _, condition := range conditions {
		if condition.Type == conditionType {
			return condition.Status == status
		}
	}
	return false
}

func TestGetNSXLBSNATIPPlacement(t *testing.T) {
	profile := &model.VpcConnectivityProfile{ServiceGateway: &model.VpcServiceGatewayConfig{Enable: common.Bool(true)}}
	edgeProfile := &model.VpcConnectivityProfile{ServiceGateway: &model.VpcServiceGatewayConfig{Enable: common.Bool(true), EdgeClusterPaths: []string{"/edge"}}}
	for _, tc := range []struct {
		name                                  string
		precreated, gateway, service, tepless bool
		profile                               *model.VpcConnectivityProfile
		validated                             *common.VPCConnectionStatus
		validationErr                         error
		wantMethod, wantInterface, wantErr    string
	}{
		{name: "unready empty profile", profile: profile},
		{name: "VNS ready", profile: profile, service: true, wantMethod: "vns"},
		{name: "CTGW takes precedence", profile: profile, gateway: true, service: true, wantMethod: "existing", wantInterface: "gateway-interface"},
		{name: "VNA service interface", profile: edgeProfile, service: true, wantMethod: "existing", wantInterface: "service-interface"},
		{name: "TEP-less allocation", profile: profile, service: true, tepless: true, wantMethod: "existing", wantInterface: "service-interface"},
		{name: "precreated unready overrides system readiness", profile: profile, precreated: true, service: true, validated: &common.VPCConnectionStatus{}},
		{name: "precreated VNS overrides system readiness", profile: profile, precreated: true, validated: &common.VPCConnectionStatus{ServiceClusterReady: true}, wantMethod: "vns"},
		{name: "precreated CTGW overrides system readiness", profile: profile, precreated: true, service: true, validated: &common.VPCConnectionStatus{GatewayConnectionReady: true}, wantMethod: "existing", wantInterface: "gateway-interface"},
		{name: "precreated validation error", profile: profile, precreated: true, validationErr: errors.New("validation failed"), wantErr: "validation failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &vpc.VPCService{}
			r := &NetworkInfoReconciler{Service: svc}
			nc := &v1alpha1.VPCNetworkConfiguration{}
			if tc.precreated {
				nc.Spec.VPC = "/orgs/default/projects/ape/vpcs/precreated"
			}
			var called string
			p := gomonkey.ApplyMethod(reflect.TypeOf(svc), "ValidateConnectionStatus", func(_ *vpc.VPCService, _ *v1alpha1.VPCNetworkConfiguration, _ string, _ bool) (*common.VPCConnectionStatus, error) {
				return tc.validated, tc.validationErr
			})
			defer p.Reset()
			p.ApplyMethod(reflect.TypeOf(svc), "GetVNSLBSNATIPs", func(_ *vpc.VPCService, _ model.Vpc) ([]string, error) {
				called = "vns"
				return []string{"100.64.32.4"}, nil
			})
			p.ApplyMethod(reflect.TypeOf(svc), "GetNSXLBSNATIP", func(_ *vpc.VPCService, _ model.Vpc, interfaceID string, tepless bool) ([]string, error) {
				called = "existing"
				require.Equal(t, tc.wantInterface, interfaceID)
				require.Equal(t, tc.tepless, tepless)
				return []string{"100.64.32.4"}, nil
			})
			got, err := r.getNSXLBSNATIP(nc, &model.Vpc{}, "/profile", tc.profile, tc.gateway, tc.service, tc.tepless)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantMethod, called)
			if tc.wantMethod == "" {
				require.Nil(t, got)
			} else {
				require.Equal(t, []string{"100.64.32.4"}, got)
			}
		})
	}
}
