package vpc

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

type vnsStateClient struct {
	state model.VpcState
	err   error
	calls int
}

func (c *vnsStateClient) Get(org, project, vpc string, enforcementPoint, source *string) (model.VpcState, error) {
	c.calls++
	return c.state, c.err
}

func TestGetVNSLBSNATIPs(t *testing.T) {
	path := "/orgs/default/projects/ape/vpcs/test-vpc"
	state := model.VpcState{VnsServiceClusterStatus: []model.VnsServiceClusterStatus{
		{ConfiguredServices: []string{"NAT"}, PerNodeStatus: []model.VnsNodeStatus{{ServicePorts: []model.VnsServicePort{{PortIps: []string{"10.0.0.1/24"}}}}}},
		{ConfiguredServices: []string{"NAT", "LOAD_BALANCER"}, PerNodeStatus: []model.VnsNodeStatus{
			{ServicePorts: []model.VnsServicePort{{PortIps: []string{"100.64.32.4/24", "fd01:0:0:2c02::4/64"}}}},
			{ServicePorts: []model.VnsServicePort{{PortIps: []string{"100.64.32.4/24", "fd01:0:0:2c02::4/64"}}}},
		}},
	}}
	for _, tc := range []struct {
		name    string
		path    *string
		state   model.VpcState
		apiErr  error
		want    []string
		wantErr string
		calls   int
	}{
		{name: "dual stack duplicate nodes", path: &path, state: state, want: []string{"100.64.32.4", "fd01:0:0:2c02::4"}, calls: 1},
		{name: "nil path", wantErr: "VPC path is nil"},
		{name: "invalid path", path: common.String("invalid"), wantErr: "invalid"},
		{name: "API error", path: &path, apiErr: errors.New("state unavailable"), wantErr: "state unavailable", calls: 1},
		{name: "no LB cluster", path: &path, state: model.VpcState{VnsServiceClusterStatus: state.VnsServiceClusterStatus[:1]}, wantErr: "service port IPs not found", calls: 1},
		{name: "no ports", path: &path, state: model.VpcState{VnsServiceClusterStatus: []model.VnsServiceClusterStatus{{ConfiguredServices: []string{"LOAD_BALANCER"}}}}, wantErr: "service port IPs not found", calls: 1},
		{name: "invalid CIDR", path: &path, state: model.VpcState{VnsServiceClusterStatus: []model.VnsServiceClusterStatus{{ConfiguredServices: []string{"LOAD_BALANCER"}, PerNodeStatus: []model.VnsNodeStatus{{ServicePorts: []model.VnsServicePort{{PortIps: []string{"not-a-cidr"}}}}}}}}, wantErr: "invalid VNS service port IP", calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &vnsStateClient{state: tc.state, err: tc.apiErr}
			service := &VPCService{Service: common.Service{NSXClient: &nsx.Client{VPCStateClient: client}}}
			got, err := service.GetVNSLBSNATIPs(model.Vpc{Path: tc.path})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
			require.Equal(t, tc.calls, client.calls)
		})
	}
}
