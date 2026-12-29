package subnet

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	subnetservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnet"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/subnetport"
)

func TestHasSubnetSpecChanged(t *testing.T) {
	tests := []struct {
		name         string
		originalSpec *v1alpha1.SubnetSpec
		newSpec      *v1alpha1.SubnetSpec
		expected     bool
	}{
		{
			name: "No changes",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			expected: false,
		},
		{
			name: "ConnectivityState changed",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateDisconnected,
				},
			},
			expected: true,
		},
		{
			name: "VLANConnection no changed",
			originalSpec: &v1alpha1.SubnetSpec{
				VLANConnectionName: "gatewayconnection-103",
			},
			newSpec: &v1alpha1.SubnetSpec{
				VLANConnectionName: "gatewayconnection-103",
			},
			expected: false,
		},
		{
			name: "VLANConnection changed",
			originalSpec: &v1alpha1.SubnetSpec{
				VLANConnectionName: "",
			},
			newSpec: &v1alpha1.SubnetSpec{
				VLANConnectionName: "gatewayconnection-103",
			},
			expected: true,
		},
		{
			name: "DHCP Mode changed",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
				SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
					Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeDeactivated),
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
				SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
					Mode: v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeServer),
				},
			},
			expected: true,
		},
		{
			name: "ReservedIPRanges not changed",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
				SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
					DHCPServerAdditionalConfig: v1alpha1.DHCPServerAdditionalConfig{
						ReservedIPRanges: []string{"172.26.0.4-172.26.0.10"},
					},
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
				SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
					DHCPServerAdditionalConfig: v1alpha1.DHCPServerAdditionalConfig{
						ReservedIPRanges: []string{"172.26.0.4-172.26.0.10"},
					},
				},
			},
			expected: false,
		},
		{
			name: "ReservedIPRanges changed from nil to value",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
				SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
					DHCPServerAdditionalConfig: v1alpha1.DHCPServerAdditionalConfig{
						ReservedIPRanges: []string{"172.26.0.4-172.26.0.10"},
					},
				},
			},
			expected: true,
		},
		{
			name: "ReservedIPRanges changed from value to nil",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
				SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
					DHCPServerAdditionalConfig: v1alpha1.DHCPServerAdditionalConfig{
						ReservedIPRanges: []string{"172.26.0.4-172.26.0.10"},
					},
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			expected: true,
		},
		{
			name: "ReservedIPRanges changed value",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
				SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
					DHCPServerAdditionalConfig: v1alpha1.DHCPServerAdditionalConfig{
						ReservedIPRanges: []string{"172.26.0.4-172.26.0.10"},
					},
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
				SubnetDHCPConfig: v1alpha1.SubnetDHCPConfig{
					DHCPServerAdditionalConfig: v1alpha1.DHCPServerAdditionalConfig{
						ReservedIPRanges: []string{"172.26.0.4-172.26.0.10", "172.26.0.13"},
					},
				},
			},
			expected: true,
		},
		{
			name: "VPCName changed",
			originalSpec: &v1alpha1.SubnetSpec{
				VPCName: "vpc-1",
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				VPCName: "vpc-2",
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			expected: true,
		},
		{
			name: "IPv4SubnetSize changed",
			originalSpec: &v1alpha1.SubnetSpec{
				IPv4SubnetSize: 24,
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				IPv4SubnetSize: 28,
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			expected: true,
		},
		{
			name: "AccessMode changed",
			originalSpec: &v1alpha1.SubnetSpec{
				AccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePublic),
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AccessMode: v1alpha1.AccessMode(v1alpha1.AccessModePrivate),
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			expected: true,
		},
		{
			name: "IPAddresses changed",
			originalSpec: &v1alpha1.SubnetSpec{
				IPAddresses: []string{"192.168.1.0/24"},
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				IPAddresses: []string{"192.168.2.0/24"},
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			expected: true,
		},
		{
			name: "StaticIPAllocation.Enabled changed from true to false - spec changed",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(false),
					},
				},
			},
			expected: true,
		},
		{
			name: "StaticIPAllocation.Enabled changed from false to true - spec changed",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(false),
					},
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			expected: true,
		},
		{
			name: "StaticIPAllocation.Enabled changed from set to nil",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: nil,
					},
				},
			},
			expected: true,
		},
		{
			name: "StaticIPAllocation.Enabled not changed - both nil",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			expected: false,
		},
		{
			name: "StaticIPAllocation.Enabled not changed - both true",
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			newSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
					StaticIPAllocation: v1alpha1.StaticIPAllocation{
						Enabled: common.Bool(true),
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := createFakeSubnetReconciler(nil)
			result := r.hasSubnetSpecChanged(tt.originalSpec, tt.newSpec)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestHasStatusChanged(t *testing.T) {
	tests := []struct {
		name           string
		originalStatus *v1alpha1.SubnetStatus
		newStatus      *v1alpha1.SubnetStatus
		expected       bool
	}{
		{
			name: "No changes",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
				Shared:              true,
			},
			newStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
				Shared:              true,
			},
			expected: false,
		},
		{
			name: "NetworkAddresses changed",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
				Shared:              true,
			},
			newStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24", "10.0.1.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
				Shared:              true,
			},
			expected: true,
		},
		{
			name: "GatewayAddresses changed",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
				Shared:              true,
			},
			newStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1", "10.0.1.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
				Shared:              true,
			},
			expected: true,
		},
		{
			name: "DHCPServerAddresses changed",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
				Shared:              true,
			},
			newStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2", "10.0.1.2"},
				Shared:              true,
			},
			expected: true,
		},
		{
			name: "Shared changed",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
				Shared:              true,
			},
			newStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses:    []string{"10.0.0.0/24"},
				GatewayAddresses:    []string{"10.0.0.1"},
				DHCPServerAddresses: []string{"10.0.0.2"},
				Shared:              false,
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := createFakeSubnetReconciler(nil)
			result := r.hasStatusChanged(tt.originalStatus, tt.newStatus)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestUpdateSubnetIfNeeded(t *testing.T) {
	tests := []struct {
		name                string
		originalStatus      *v1alpha1.SubnetStatus
		originalSpec        *v1alpha1.SubnetSpec
		updateSubnetErr     error
		statusChanged       bool
		specChanged         bool
		updateClientErr     error
		expectedErrContains string
	}{
		{
			name: "Status changed and update succeeds",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses: []string{"10.0.0.0/24"},
				GatewayAddresses: []string{"10.0.0.1"},
				Shared:           true,
			},
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			updateSubnetErr: nil,
			statusChanged:   true,
			specChanged:     false,
			updateClientErr: nil,
		},
		{
			name: "Spec changed and update succeeds",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses: []string{"10.0.0.0/24"},
				GatewayAddresses: []string{"10.0.0.1"},
				Shared:           true,
			},
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			updateSubnetErr: nil,
			statusChanged:   false,
			specChanged:     true,
			updateClientErr: nil,
		},
		{
			name: "Status changed but update fails",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses: []string{"10.0.0.0/24"},
				GatewayAddresses: []string{"10.0.0.1"},
				Shared:           true,
			},
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			updateSubnetErr:     nil,
			statusChanged:       true,
			specChanged:         false,
			updateClientErr:     fmt.Errorf("update failed"),
			expectedErrContains: "failed to update shared Subnet status",
		},
		{
			name: "Spec changed but update fails",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses: []string{"10.0.0.0/24"},
				GatewayAddresses: []string{"10.0.0.1"},
				Shared:           true,
			},
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			updateSubnetErr:     nil,
			statusChanged:       false,
			specChanged:         true,
			updateClientErr:     fmt.Errorf("update failed"),
			expectedErrContains: "failed to update shared Subnet spec",
		},
		{
			name: "Subnet update error",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses: []string{"10.0.0.0/24"},
				GatewayAddresses: []string{"10.0.0.1"},
				Shared:           true,
			},
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			updateSubnetErr:     fmt.Errorf("update subnet error"),
			statusChanged:       false,
			specChanged:         true,
			updateClientErr:     nil,
			expectedErrContains: "update subnet error",
		},
		{
			name: "No changes",
			originalStatus: &v1alpha1.SubnetStatus{
				NetworkAddresses: []string{"10.0.0.0/24"},
				GatewayAddresses: []string{"10.0.0.1"},
				Shared:           true,
			},
			originalSpec: &v1alpha1.SubnetSpec{
				AdvancedConfig: v1alpha1.SubnetAdvancedConfig{
					ConnectivityState: v1alpha1.ConnectivityStateConnected,
				},
			},
			updateSubnetErr: nil,
			statusChanged:   false,
			specChanged:     false,
			updateClientErr: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			namespacedName := types.NamespacedName{Namespace: "default", Name: "test-subnet"}

			subnetCR := &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-subnet",
					Namespace: "default",
				},
				Spec:   *tt.originalSpec,
				Status: *tt.originalStatus,
			}

			r := createFakeSubnetReconciler([]client.Object{subnetCR})

			nsxSubnet := &model.VpcSubnet{
				Id:   common.String("subnet-id"),
				Path: common.String("/projects/project1/vpcs/vpc1/subnets/subnet1"),
			}

			// Create a status list for testing
			statusList := []model.VpcSubnetStatus{
				{
					NetworkAddress:    common.String("10.0.0.0/24"),
					GatewayAddress:    common.String("10.0.0.1"),
					DhcpServerAddress: common.String("10.0.0.2"),
				},
			}

			// Mock MapNSXSubnetToSubnetCR
			patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService), "MapNSXSubnetToSubnetCR",
				func(_ *subnetservice.SubnetService, subnetCR *v1alpha1.Subnet, _ *model.VpcSubnet) {
					subnetCR.Spec.AccessMode = v1alpha1.AccessMode(v1alpha1.AccessModePublic)
					subnetCR.Spec.IPv4SubnetSize = 24
					subnetCR.Spec.IPAddresses = []string{"192.168.1.0/24"}
					subnetCR.Spec.SubnetDHCPConfig.Mode = v1alpha1.DHCPConfigMode(v1alpha1.DHCPConfigModeServer)
				})

			// Mock MapNSXSubnetStatusToSubnetCRStatus
			patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "MapNSXSubnetStatusToSubnetCRStatus",
				func(_ *subnetservice.SubnetService, subnetCR *v1alpha1.Subnet, statusList []model.VpcSubnetStatus) {
					// Verify the status list is passed correctly
					assert.Equal(t, 1, len(statusList))
					assert.Equal(t, "10.0.0.0/24", *statusList[0].NetworkAddress)
					assert.Equal(t, "10.0.0.1", *statusList[0].GatewayAddress)
					assert.Equal(t, "10.0.0.2", *statusList[0].DhcpServerAddress)

					// Set the status fields
					subnetCR.Status.NetworkAddresses = []string{"10.0.0.0/24"}
					subnetCR.Status.GatewayAddresses = []string{"10.0.0.1"}
					subnetCR.Status.DHCPServerAddresses = []string{"10.0.0.2"}
					subnetCR.Status.Shared = true
				})

			patches.ApplyPrivateMethod(reflect.TypeOf(r), "hasStatusChanged",
				func(_ *SubnetReconciler, originalStatus, newStatus *v1alpha1.SubnetStatus) bool {
					return tt.statusChanged
				})

			patches.ApplyPrivateMethod(reflect.TypeOf(r), "hasSubnetSpecChanged",
				func(_ *SubnetReconciler, originalSpec, newSpec *v1alpha1.SubnetSpec) bool {
					return tt.specChanged
				})

			// Always mock the client methods regardless of updateSubnetErr
			if tt.specChanged {
				patches.ApplyMethod(reflect.TypeOf(r.Client), "Update",
					func(_ client.Client, _ context.Context, _ client.Object, _ ...client.UpdateOption) error {
						return tt.updateClientErr
					})
			}

			if tt.statusChanged {
				patches.ApplyMethod(reflect.TypeOf(r.Client), "Status",
					func(_ client.Client) client.StatusWriter {
						return &fakeStatusWriter{updateErr: tt.updateClientErr}
					})
			}

			var err error
			if tt.updateSubnetErr != nil {
				err = tt.updateSubnetErr
			} else {
				err = r.updateSubnetIfNeeded(ctx, subnetCR, nsxSubnet, statusList, namespacedName)
			}

			if tt.expectedErrContains != "" {
				assert.Error(t, err)
				if err != nil {
					assert.Contains(t, err.Error(), tt.expectedErrContains)
				}
			} else {
				assert.NoError(t, err)
			}

			patches.Reset()
		})
	}
}

type fakeStatusWriter struct {
	updateErr error
}

func (f *fakeStatusWriter) Create(_ context.Context, _ client.Object, _ client.Object, _ ...client.SubResourceCreateOption) error {
	return nil
}

func (f *fakeStatusWriter) Update(_ context.Context, _ client.Object, _ ...client.SubResourceUpdateOption) error {
	return f.updateErr
}

func (f *fakeStatusWriter) Patch(_ context.Context, _ client.Object, _ client.Patch, _ ...client.SubResourcePatchOption) error {
	return nil
}

func (f *fakeStatusWriter) Apply(_ context.Context, _ runtime.ApplyConfiguration, _ ...client.SubResourceApplyOption) error {
	return nil
}

func TestPollAllSharedSubnets(t *testing.T) {
	tests := []struct {
		name                    string
		sharedSubnetsMap        map[string][]types.NamespacedName
		expectedUniqueResources int // Number of unique associated resources
		expectedEnqueueCalls    int // Number of times enqueueSubnetForReconciliation should be called
		initialCache            map[string]struct {
			Subnet     *model.VpcSubnet
			StatusList []model.VpcSubnetStatus
		}
	}{
		{
			name:                    "Empty shared subnets map",
			sharedSubnetsMap:        map[string][]types.NamespacedName{},
			expectedUniqueResources: 0,
			expectedEnqueueCalls:    0,
			initialCache: map[string]struct {
				Subnet     *model.VpcSubnet
				StatusList []model.VpcSubnetStatus
			}{
				"project1:vpc1:subnet1": {Subnet: &model.VpcSubnet{}},
			},
		},
		{
			name: "One shared subnet",
			sharedSubnetsMap: map[string][]types.NamespacedName{
				"project1:vpc1:subnet1": {{Namespace: "default", Name: "test-subnet-1"}},
			},
			expectedUniqueResources: 1,
			expectedEnqueueCalls:    1,
		},
		{
			name: "Multiple shared subnets with different resources",
			sharedSubnetsMap: map[string][]types.NamespacedName{
				"project1:vpc1:subnet1": {{Namespace: "default", Name: "test-subnet-1"}},
				"project1:vpc1:subnet2": {{Namespace: "default", Name: "test-subnet-2"}},
				"project1:vpc1:subnet3": {{Namespace: "default", Name: "test-subnet-3"}},
			},
			expectedUniqueResources: 3,
			expectedEnqueueCalls:    3,
		},
		{
			name: "Multiple shared subnets with some shared resources",
			sharedSubnetsMap: map[string][]types.NamespacedName{
				"project1:vpc1:subnet1": {
					{Namespace: "default", Name: "test-subnet-1"},
					{Namespace: "default", Name: "test-subnet-2"}, // Same resource as subnet-1
				},
				"project1:vpc1:subnet2": {{Namespace: "default", Name: "test-subnet-3"}},
			},
			expectedUniqueResources: 2, // Only 2 unique resources
			expectedEnqueueCalls:    3, // But 3 subnets to update
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create subnet CRs for each namespaced name in the test
			var subnetCRs []client.Object
			for _, namespacedNames := range tt.sharedSubnetsMap {
				for _, namespacedName := range namespacedNames {
					subnetCR := &v1alpha1.Subnet{
						ObjectMeta: metav1.ObjectMeta{
							Name:      namespacedName.Name,
							Namespace: namespacedName.Namespace,
						},
						Spec: v1alpha1.SubnetSpec{
							IPv4SubnetSize: 24,
							IPAddresses:    []string{"192.168.1.0/24"},
						},
					}
					subnetCRs = append(subnetCRs, subnetCR)
				}
			}

			r := createFakeSubnetReconciler(subnetCRs)
			r.SubnetService.NSXSubnetCache = tt.initialCache

			// Set up the SharedSubnetResourceMap
			for associatedResource, namespacedNames := range tt.sharedSubnetsMap {
				for _, namespacedName := range namespacedNames {
					if r.SubnetService.SharedSubnetResourceMap[associatedResource] == nil {
						r.SubnetService.SharedSubnetResourceMap[associatedResource] = sets.New(namespacedName)
					} else {
						r.SubnetService.SharedSubnetResourceMap[associatedResource].Insert(namespacedName)
					}
				}
			}

			// Track calls to key functions
			getNSXSubnetCalls := make(map[string]int)
			getSubnetStatusCalls := make(map[string]int)
			enqueueSubnetCalls := make(map[types.NamespacedName]bool)

			// Mock GetNSXSubnetByAssociatedResource
			patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetNSXSubnetByAssociatedResource",
				func(_ *subnetservice.SubnetService, associatedResource string) (*model.VpcSubnet, error) {
					getNSXSubnetCalls[associatedResource]++
					return &model.VpcSubnet{
						Id:   common.String("subnet-id-" + associatedResource),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/" + associatedResource),
					}, nil
				})

			// Mock GetSubnetStatus
			patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetSubnetStatus",
				func(_ *subnetservice.SubnetService, nsxSubnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
					resourceID := *nsxSubnet.Id
					getSubnetStatusCalls[resourceID]++
					return []model.VpcSubnetStatus{
						{
							NetworkAddress:    common.String("10.0.0.0/24"),
							GatewayAddress:    common.String("10.0.0.1"),
							DhcpServerAddress: common.String("10.0.0.2"),
						},
					}, nil
				})

			// Mock UpdateNSXSubnetCache to avoid nil pointer dereference
			patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "UpdateNSXSubnetCache",
				func(_ *subnetservice.SubnetService, associatedResource string, nsxSubnet *model.VpcSubnet, statusList []model.VpcSubnetStatus) {
					// Just a stub implementation
				})

			// Mock enqueueSubnetForReconciliation to track calls
			patches.ApplyPrivateMethod(reflect.TypeOf(r), "enqueueSubnetForReconciliation",
				func(_ *SubnetReconciler, ctx context.Context, namespacedName types.NamespacedName) {
					enqueueSubnetCalls[namespacedName] = true
				})

			var subnetportService *subnetport.SubnetPortService
			patches.ApplyMethod(reflect.TypeOf(subnetportService), "DeletePortCount", func(_ common.SubnetPortServiceProvider, subnetPath string) {})

			// Call the actual function being tested
			r.pollAllSharedSubnets()

			// Verify the number of unique resources
			assert.Equal(t, tt.expectedUniqueResources, len(getNSXSubnetCalls),
				"Number of unique resources (GetNSXSubnetByAssociatedResource calls) should match expected")

			// Verify each unique resource only had GetNSXSubnetByAssociatedResource called once
			for resource, count := range getNSXSubnetCalls {
				assert.Equal(t, 1, count,
					"GetNSXSubnetByAssociatedResource should be called exactly once for resource %s", resource)
			}

			// Verify each unique subnet ID only had GetSubnetStatus called once
			for subnetID, count := range getSubnetStatusCalls {
				assert.Equal(t, 1, count,
					"GetSubnetStatus should be called exactly once for subnet ID %s", subnetID)
			}

			// Verify the number of enqueueSubnetForReconciliation calls
			assert.Equal(t, tt.expectedEnqueueCalls, len(enqueueSubnetCalls),
				"Number of enqueueSubnetForReconciliation calls should match expected")

			// Verify each subnet was enqueued
			for _, namespacedNames := range tt.sharedSubnetsMap {
				for _, namespacedName := range namespacedNames {
					assert.True(t, enqueueSubnetCalls[namespacedName],
						"Subnet %s should have been enqueued for reconciliation", namespacedName)
				}
			}

			patches.Reset()
		})
	}
}

func TestPollAllSharedSubnetsConcurrentRace(t *testing.T) {
	// Create subnet CRs
	numResources := 3
	var subnetCRs []client.Object
	for i := 0; i < numResources; i++ {
		subnetCR := &v1alpha1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("test-subnet-%d", i),
				Namespace: "default",
			},
		}
		subnetCRs = append(subnetCRs, subnetCR)
	}

	r := createFakeSubnetReconciler(subnetCRs)
	r.SubnetService.NSXSubnetCache = make(map[string]struct {
		Subnet     *model.VpcSubnet
		StatusList []model.VpcSubnetStatus
	})

	for i := 0; i < numResources; i++ {
		resKey := fmt.Sprintf("project1:vpc1:subnet-%d", i)
		r.SubnetService.AddSharedSubnetToResourceMap(resKey, types.NamespacedName{
			Namespace: "default",
			Name:      fmt.Sprintf("test-subnet-%d", i),
		})
	}

	// Mock GetNSXSubnetByAssociatedResource to simulate slight network latency
	patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetNSXSubnetByAssociatedResource",
		func(_ *subnetservice.SubnetService, associatedResource string) (*model.VpcSubnet, error) {
			time.Sleep(2 * time.Millisecond)
			return &model.VpcSubnet{
				Id:   common.String("subnet-id-" + associatedResource),
				Path: common.String("/projects/project1/vpcs/vpc1/subnets/" + associatedResource),
			}, nil
		})
	defer patches.Reset()

	patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetSubnetStatus",
		func(_ *subnetservice.SubnetService, nsxSubnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
			time.Sleep(2 * time.Millisecond)
			return []model.VpcSubnetStatus{
				{NetworkAddress: common.String("10.0.0.0/24")},
			}, nil
		})

	patches.ApplyPrivateMethod(reflect.TypeOf(r), "enqueueSubnetForReconciliation",
		func(_ *SubnetReconciler, ctx context.Context, namespacedName types.NamespacedName) {
		})

	var subnetportService *subnetport.SubnetPortService
	patches.ApplyMethod(reflect.TypeOf(subnetportService), "DeletePortCount",
		func(_ common.SubnetPortServiceProvider, subnetPath string) {})

	stopWriter := make(chan struct{})
	writerDone := make(chan struct{})

	// Concurrently write to SharedSubnetResourceMap AND NSXSubnetCache while pollAllSharedSubnets is running
	go func() {
		defer close(writerDone)
		i := 0
		for {
			select {
			case <-stopWriter:
				return
			default:
				resKey := fmt.Sprintf("project1:vpc1:subnet-%d", (i/4)%numResources)
				nn := types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("test-subnet-%d", (i/4)%numResources)}

				switch i % 4 {
				case 0:
					r.SubnetService.AddSharedSubnetToResourceMap(resKey, nn)
				case 1:
					r.SubnetService.RemoveSharedSubnetFromResourceMap(resKey, nn)
				case 2:
					r.SubnetService.UpdateNSXSubnetCache(resKey, &model.VpcSubnet{
						Id:   common.String("subnet-id-" + resKey),
						Path: common.String("/projects/project1/vpcs/vpc1/subnets/" + resKey),
					}, nil)
				case 3:
					r.SubnetService.RemoveSubnetFromCache(resKey, "concurrent-test")
				}
				i++
				time.Sleep(200 * time.Microsecond)
			}
		}
	}()

	// Run pollAllSharedSubnets multiple times concurrently with the writer
	for iter := 0; iter < 5; iter++ {
		assert.NotPanics(t, func() {
			r.pollAllSharedSubnets()
		})
	}

	close(stopWriter)
	<-writerDone

	// Assert cleanup: remove all shared subnets, then run pollAllSharedSubnets to verify all cache entries are purged
	for i := 0; i < numResources; i++ {
		resKey := fmt.Sprintf("project1:vpc1:subnet-%d", i)
		nn := types.NamespacedName{Namespace: "default", Name: fmt.Sprintf("test-subnet-%d", i)}
		r.SubnetService.RemoveSharedSubnetFromResourceMap(resKey, nn)
	}
	assert.Empty(t, r.SubnetService.GetSharedSubnetResourceMapSnapshot(), "SharedSubnetResourceMap should be empty after removing all subnets")

	r.pollAllSharedSubnets()
	assert.Empty(t, r.SubnetService.GetNSXSubnetCacheKeys(), "NSXSubnetCache should be empty after polling with no shared subnets")
}

func TestUpdateSharedSubnetWithError(t *testing.T) {
	// This test verifies that updateSharedSubnetWithError correctly handles different subnet states

	// Create a test subnet that exists and is not being deleted
	existingSubnet := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-subnet",
			Namespace: "default",
		},
	}

	// Create a test subnet that exists but is being deleted
	deletingSubnet := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-subnet-deleting",
			Namespace:         "default",
			DeletionTimestamp: &metav1.Time{Time: time.Now()},
			Finalizers:        []string{"test-finalizer"},
		},
	}

	// Create a fake client with the test subnets
	objects := []client.Object{existingSubnet, deletingSubnet}
	r := createFakeSubnetReconciler(objects)

	// Mock the clearSubnetAddresses method to avoid calling it
	patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(r), "clearSubnetAddresses",
		func(_ *SubnetReconciler, _ client.Object) {
			// Do nothing, just mock the method
		})
	defer patches.Reset()

	// Test case 1: Subnet exists and is not being deleted
	// The function should get the subnet and not return early
	err := fmt.Errorf("test error")
	r.updateSharedSubnetWithError(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-subnet"}, "", err, "test error type")

	// Test case 2: Subnet exists but is being deleted
	// The function should get the subnet and return early because the subnet is being deleted
	r.updateSharedSubnetWithError(context.Background(), types.NamespacedName{Namespace: "default", Name: "test-subnet-deleting"}, "", err, "test error type")

	// Test case 3: Subnet does not exist
	// The function should try to get the subnet, fail, and return early
	r.updateSharedSubnetWithError(context.Background(), types.NamespacedName{Namespace: "default", Name: "non-existent-subnet"}, "", err, "test error type")
}

func TestClearSubnetAddresses(t *testing.T) {
	// Create a test subnet with addresses
	subnet := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-subnet", Namespace: "default"},
		Status: v1alpha1.SubnetStatus{
			NetworkAddresses:    []string{"10.0.0.0/24"},
			GatewayAddresses:    []string{"10.0.0.1"},
			DHCPServerAddresses: []string{"10.0.0.2"},
		},
	}

	// Create a fake reconciler
	r := createFakeSubnetReconciler([]client.Object{subnet})

	// Call the function being tested
	r.clearSubnetAddresses(subnet)

	// Verify that the addresses were cleared
	assert.Empty(t, subnet.Status.NetworkAddresses)
	assert.Empty(t, subnet.Status.GatewayAddresses)
	assert.Empty(t, subnet.Status.DHCPServerAddresses)
}

func TestHandleNSXSubnetError(t *testing.T) {
	tests := []struct {
		name                string
		validSubnets        map[types.NamespacedName]bool
		expectedUpdateCalls int
	}{
		{
			name:                "No valid subnets",
			validSubnets:        map[types.NamespacedName]bool{},
			expectedUpdateCalls: 0,
		},
		{
			name: "One valid subnet",
			validSubnets: map[types.NamespacedName]bool{
				{Namespace: "default", Name: "test-subnet"}: true,
			},
			expectedUpdateCalls: 1,
		},
		{
			name: "Multiple valid subnets",
			validSubnets: map[types.NamespacedName]bool{
				{Namespace: "default", Name: "test-subnet-1"}: true,
				{Namespace: "default", Name: "test-subnet-2"}: true,
				{Namespace: "default", Name: "test-subnet-3"}: true,
			},
			expectedUpdateCalls: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a fake reconciler
			r := createFakeSubnetReconciler(nil)

			// Create a set of valid subnets
			validSubnets := sets.New[types.NamespacedName]()
			for namespacedName := range tt.validSubnets {
				validSubnets.Insert(namespacedName)
			}

			// Mock the updateSharedSubnetWithError method to track if it's called
			updateCalls := 0
			patches := gomonkey.ApplyPrivateMethod(reflect.TypeOf(r), "updateSharedSubnetWithError",
				func(_ *SubnetReconciler, _ context.Context, namespacedName types.NamespacedName, _ string, _ error, _ string) {
					updateCalls++
					assert.True(t, tt.validSubnets[namespacedName], "updateSharedSubnetWithError should only be called for valid subnets")
				})

			// Mock the RemoveSubnetFromCache method to avoid nil pointer dereference
			patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "RemoveSubnetFromCache",
				func(_ *subnetservice.SubnetService, _ string, _ string) {
					// Do nothing
				})
			defer patches.Reset()

			// Call the function being tested
			r.handleNSXSubnetError(context.Background(), fmt.Errorf("test error"), validSubnets, "test-resource", "test error type")

			// Verify the results
			assert.Equal(t, tt.expectedUpdateCalls, updateCalls, "updateSharedSubnetWithError should be called %d times", tt.expectedUpdateCalls)
		})
	}
}

func TestSyncPortConfigsForNamespaceSubnet(t *testing.T) {
	ctx := context.Background()
	ps1ID := "port-config-1"
	ps2ID := "port-config-2"
	psOldID := "port-config-orphan"
	assocRes := "proj-1:vpc-1:subnet-1"

	subnetCR := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-subnet-1",
			UID:       "subnet-uid",
			Namespace: "ns-test",
			Annotations: map[string]string{
				common.AnnotationAssociatedResource: assocRes,
			},
		},
	}

	orphanCR := &v1alpha1.SubnetPortSetting{
		ObjectMeta: metav1.ObjectMeta{
			Name:            psOldID,
			OwnerReferences: portConfigTestOwnerReferences(subnetCR),
			Namespace:       "ns-test",
			Annotations: map[string]string{
				common.AnnotationAssociatedResource: fmt.Sprintf("%s:%s", assocRes, psOldID),
			},
		},
		Spec: v1alpha1.SubnetPortSettingSpec{
			SubnetName: "shared-subnet-1",
		},
		Status: v1alpha1.SubnetPortSettingStatus{
			Conditions: []v1alpha1.Condition{
				{
					Type:   v1alpha1.Ready,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	existingCR := &v1alpha1.SubnetPortSetting{
		ObjectMeta: metav1.ObjectMeta{
			Name:            ps1ID,
			OwnerReferences: portConfigTestOwnerReferences(subnetCR),
			Namespace:       "ns-test",
			Annotations: map[string]string{
				common.AnnotationAssociatedResource: fmt.Sprintf("%s:%s", assocRes, ps1ID),
			},
		},
		Spec: v1alpha1.SubnetPortSettingSpec{
			SubnetName: "shared-subnet-1",
		},
	}

	r := createFakeSubnetReconciler([]client.Object{subnetCR, orphanCR, existingCR})

	portSettings := []model.VpcSubnetPortSetting{
		{Id: &ps1ID},
		{Id: &ps2ID},
	}

	err := r.syncPortConfigsForNamespaceSubnet(ctx, subnetCR, portSettings, assocRes)
	assert.NoError(t, err)

	// Verify ps-1 exists and condition updated to Ready
	ps1CR := &v1alpha1.SubnetPortSetting{}
	err = r.Client.Get(ctx, types.NamespacedName{Namespace: "ns-test", Name: ps1ID}, ps1CR)
	assert.NoError(t, err)
	assert.Equal(t, "shared-subnet-1", ps1CR.Spec.SubnetName)
	assert.NotEmpty(t, ps1CR.Status.Conditions)
	assert.Equal(t, v1alpha1.Ready, ps1CR.Status.Conditions[0].Type)
	assert.Equal(t, corev1.ConditionTrue, ps1CR.Status.Conditions[0].Status)

	// Verify ps-2 is newly created with Ready condition and AnnotationAssociatedResource
	ps2CR := &v1alpha1.SubnetPortSetting{}
	err = r.Client.Get(ctx, types.NamespacedName{Namespace: "ns-test", Name: ps2ID}, ps2CR)
	assert.NoError(t, err)
	assert.Equal(t, "shared-subnet-1", ps2CR.Spec.SubnetName)
	assert.Equal(t, fmt.Sprintf("%s:%s", assocRes, ps2ID), ps2CR.Annotations[common.AnnotationAssociatedResource])
	assert.NotEmpty(t, ps2CR.Status.Conditions)
	assert.Equal(t, v1alpha1.Ready, ps2CR.Status.Conditions[0].Type)
	assert.Equal(t, corev1.ConditionTrue, ps2CR.Status.Conditions[0].Status)

	// Verify orphan CR (psOldID) is deleted
	orphanCheck := &v1alpha1.SubnetPortSetting{}
	err = r.Client.Get(ctx, types.NamespacedName{Namespace: "ns-test", Name: psOldID}, orphanCheck)
	assert.Error(t, err)
}

func TestSyncPortConfigs_NameConflict(t *testing.T) {
	ctx := context.Background()
	psID := "default"
	assocRes := "proj-1:vpc-1:subnet-2"

	// Subnet-2 being synced
	subnetCR2 := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-subnet-2",
			UID:       "subnet-2-uid",
			Namespace: "ns-test",
			Annotations: map[string]string{
				common.AnnotationAssociatedResource: assocRes,
			},
		},
	}

	// Another existing CR already occupies name "default" for subnet-1
	existingCRFromSubnet1 := &v1alpha1.SubnetPortSetting{
		ObjectMeta: metav1.ObjectMeta{
			Name:      psID,
			Namespace: "ns-test",
			Annotations: map[string]string{
				common.AnnotationAssociatedResource: "proj-1:vpc-1:subnet-1:default",
			},
		},
		Spec: v1alpha1.SubnetPortSettingSpec{
			SubnetName: "shared-subnet-1",
		},
	}

	r := createFakeSubnetReconciler([]client.Object{subnetCR2, existingCRFromSubnet1})

	portSettings := []model.VpcSubnetPortSetting{
		{Id: &psID},
	}

	err := r.syncPortConfigsForNamespaceSubnet(ctx, subnetCR2, portSettings, assocRes)
	require.ErrorContains(t, err, "conflicts")
	list := &v1alpha1.SubnetPortSettingList{}
	require.NoError(t, r.Client.List(ctx, list, client.InNamespace("ns-test")))
	require.Len(t, list.Items, 1)
	assert.Equal(t, "shared-subnet-1", list.Items[0].Spec.SubnetName)
	assert.Equal(t, "proj-1:vpc-1:subnet-1:default", list.Items[0].Annotations[common.AnnotationAssociatedResource])
	assert.Empty(t, list.Items[0].Status.Conditions)
}

func TestPollAndSyncPortConfigs(t *testing.T) {
	ctx := context.Background()
	psID := "port-config-test"
	assocRes := "proj-1:vpc-1:subnet-1"

	subnetCR := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "shared-subnet-1",
			UID:         "subnet-uid",
			Namespace:   "ns-test",
			Annotations: map[string]string{common.AnnotationAssociatedResource: assocRes},
		},
	}

	r := createFakeSubnetReconciler([]client.Object{subnetCR})
	enabled := true
	r.SubnetService.NSXConfig.NsxConfig.VpcWcpEnhance = &enabled

	patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService), "ListPortSettingsByAssociatedResource",
		func(_ *subnetservice.SubnetService, _ string) ([]model.VpcSubnetPortSetting, error) {
			return []model.VpcSubnetPortSetting{
				{Id: &psID},
			}, nil
		})
	defer patches.Reset()
	patches.ApplyMethod(reflect.TypeOf(r.SubnetService.NSXClient), "NSXCheckVersion",
		func(_ *nsx.Client, feature int) bool {
			assert.Equal(t, nsx.SubnetPortSetting, feature)
			return true
		})

	namespacedNames := sets.New[types.NamespacedName](
		types.NamespacedName{Namespace: "ns-test", Name: "shared-subnet-1"},
	)

	r.pollAndSyncPortConfigs(ctx, assocRes, namespacedNames)

	// Verify SubnetPortSetting was created
	createdCR := &v1alpha1.SubnetPortSetting{}
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: "ns-test", Name: psID}, createdCR)
	assert.NoError(t, err)
	assert.Equal(t, "shared-subnet-1", createdCR.Spec.SubnetName)
	assert.NotEmpty(t, createdCR.Status.Conditions)
	assert.Equal(t, v1alpha1.Ready, createdCR.Status.Conditions[0].Type)
	assert.Equal(t, corev1.ConditionTrue, createdCR.Status.Conditions[0].Status)
}

// stalePortConfigClient simulates the informer not seeing recently created mirrors.
type stalePortConfigClient struct {
	client.Client
}

func (c *stalePortConfigClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if settings, ok := list.(*v1alpha1.SubnetPortSettingList); ok {
		settings.Items = nil
		return nil
	}
	return c.Client.List(ctx, list, opts...)
}

func TestSyncPortConfigs_StaleCache(t *testing.T) {
	ctx := context.Background()
	subnetCR := &v1alpha1.Subnet{
		ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns-test", UID: "subnet-uid",
			Annotations: map[string]string{common.AnnotationAssociatedResource: "proj:vpc:subnet"}},
	}
	foreign := &v1alpha1.SubnetPortSetting{
		ObjectMeta: metav1.ObjectMeta{Name: "foreign", Namespace: subnetCR.Namespace,
			Annotations: map[string]string{common.AnnotationAssociatedResource: "proj:vpc:other:default"}},
		Spec: v1alpha1.SubnetPortSettingSpec{SubnetName: "other"},
	}
	r := createFakeSubnetReconciler([]client.Object{subnetCR, foreign})
	r.Client = &stalePortConfigClient{Client: r.Client}
	settings := []model.VpcSubnetPortSetting{{Id: common.String("default")}}
	for range 3 {
		require.NoError(t, r.syncPortConfigsForNamespaceSubnet(ctx, subnetCR, settings, "proj:vpc:subnet"))
	}
	list := &v1alpha1.SubnetPortSettingList{}
	require.NoError(t, r.APIReader.List(ctx, list, client.InNamespace(subnetCR.Namespace)))
	require.Len(t, list.Items, 2, "a stale informer must not create duplicate mirrors")
	for _, setting := range list.Items {
		if setting.Spec.SubnetName == subnetCR.Name {
			require.Len(t, setting.OwnerReferences, 1)
			assert.Equal(t, subnetCR.UID, setting.OwnerReferences[0].UID)
			assert.Equal(t, "proj:vpc:subnet:default", setting.Annotations[common.AnnotationAssociatedResource])
			assert.Equal(t, corev1.ConditionTrue, setting.Status.Conditions[0].Status)
		}
	}
}

func TestCreatePortConfig_AlreadyExistsSameSource(t *testing.T) {
	ctx := context.Background()
	subnetCR := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns-test", UID: "subnet-uid"}}
	r := createFakeSubnetReconciler([]client.Object{subnetCR})
	first, err := r.createPortConfig(ctx, subnetCR, "default", "proj:vpc:subnet", "default")
	require.NoError(t, err)
	second, err := r.createPortConfig(ctx, subnetCR, "default", "proj:vpc:subnet", "default")
	require.NoError(t, err)
	assert.Equal(t, first.UID, second.UID)
	assert.Equal(t, first.Name, second.Name)
	list := &v1alpha1.SubnetPortSettingList{}
	require.NoError(t, r.APIReader.List(ctx, list))
	assert.Len(t, list.Items, 1)
}

func TestSyncPortConfigs_AllMirrorsAndSourceIdentity(t *testing.T) {
	ctx := context.Background()
	assoc := "proj:vpc:subnet"
	subnetCR := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns-test", UID: "subnet-uid",
		Annotations: map[string]string{common.AnnotationAssociatedResource: assoc}}}
	var objects = []client.Object{subnetCR}
	for _, name := range []string{"first", "duplicate", "foreign"} {
		source := assoc + ":default"
		if name == "foreign" {
			source = "proj:vpc:other:default"
		}
		objects = append(objects, &v1alpha1.SubnetPortSetting{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: subnetCR.Namespace,
				OwnerReferences: portConfigTestOwnerReferences(subnetCR),
				Annotations:     map[string]string{common.AnnotationAssociatedResource: source}},
			Spec: v1alpha1.SubnetPortSettingSpec{SubnetName: subnetCR.Name},
		})
	}
	r := createFakeSubnetReconciler(objects)
	settings := []model.VpcSubnetPortSetting{{Id: common.String("default")}}
	require.NoError(t, r.syncPortConfigsForNamespaceSubnet(ctx, subnetCR, settings, assoc))
	for _, name := range []string{"first", "duplicate"} {
		cr := &v1alpha1.SubnetPortSetting{}
		assert.True(t, apierrors.IsNotFound(r.Client.Get(ctx, client.ObjectKey{Namespace: subnetCR.Namespace, Name: name}, cr)))
	}
	canonical := &v1alpha1.SubnetPortSetting{}
	require.NoError(t, r.Client.Get(ctx, client.ObjectKey{Namespace: subnetCR.Namespace, Name: "default"}, canonical))
	assert.Equal(t, corev1.ConditionTrue, canonical.Status.Conditions[0].Status)
	require.NoError(t, r.syncPortConfigsForNamespaceSubnet(ctx, subnetCR, nil, assoc))
	list := &v1alpha1.SubnetPortSettingList{}
	require.NoError(t, r.APIReader.List(ctx, list))
	require.Len(t, list.Items, 1, "all orphan mirrors must be removed without touching a foreign source")
	assert.Equal(t, "foreign", list.Items[0].Name)
	assert.Empty(t, list.Items[0].Status.Conditions)
}

func TestSharedSubnetFailureInvalidatesPortConfigs(t *testing.T) {
	for _, poll := range []bool{true, false} {
		for _, sourceErr := range []error{errors.New("NSX returned 404 NOT_FOUND"), context.DeadlineExceeded} {
			t.Run(fmt.Sprintf("poll=%t/error=%s", poll, sourceErr), func(t *testing.T) {
				ctx := context.Background()
				assoc := "proj:vpc:subnet"
				subnetCR := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns-test", UID: "subnet-uid",
					Annotations: map[string]string{common.AnnotationAssociatedResource: assoc}}}
				setting := &v1alpha1.SubnetPortSetting{
					ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: subnetCR.Namespace,
						OwnerReferences: portConfigTestOwnerReferences(subnetCR),
						Annotations:     map[string]string{common.AnnotationAssociatedResource: assoc + ":default"}},
					Spec: v1alpha1.SubnetPortSettingSpec{SubnetName: subnetCR.Name},
					Status: v1alpha1.SubnetPortSettingStatus{Conditions: []v1alpha1.Condition{
						{Type: v1alpha1.Ready, Status: corev1.ConditionTrue},
						{Type: v1alpha1.UpdateFailure, Status: corev1.ConditionFalse, Reason: "KeepOtherConditions"},
					}},
				}
				r := createFakeSubnetReconciler([]client.Object{subnetCR, setting})
				enabled := true
				r.SubnetService.NSXConfig.NsxConfig.VpcWcpEnhance = &enabled
				r.SubnetPortService.(*subnetport.SubnetPortService).SubnetPortStore = &subnetport.SubnetPortStore{}
				key := client.ObjectKeyFromObject(subnetCR)
				r.SubnetService.AddSharedSubnetToResourceMap(assoc, key)
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetNSXSubnetByAssociatedResource",
					func(_ *subnetservice.SubnetService, _ string) (*model.VpcSubnet, error) { return nil, sourceErr })
				defer patches.Reset()
				patches.ApplyMethod(reflect.TypeOf(r.SubnetService.NSXClient), "NSXCheckVersion",
					func(_ *nsx.Client, feature int) bool {
						assert.Equal(t, nsx.SubnetPortSetting, feature)
						return true
					})
				if poll {
					r.pollAllSharedSubnets()
				} else {
					for range 2 {
						_, err := r.handleSharedSubnet(ctx, subnetCR, key, assoc)
						require.ErrorIs(t, err, sourceErr, "failed synchronization must release the source for retry")
					}
				}
				retained := &v1alpha1.SubnetPortSetting{}
				require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(setting), retained))
				require.Len(t, retained.Status.Conditions, 2)
				assert.Equal(t, corev1.ConditionFalse, retained.Status.Conditions[0].Status)
				assert.Contains(t, retained.Status.Conditions[0].Message, sourceErr.Error())
				assert.Equal(t, setting.Status.Conditions[1], retained.Status.Conditions[1])
				settings := []model.VpcSubnetPortSetting{{Id: common.String("default")}}
				require.NoError(t, r.syncPortConfigsForNamespaceSubnet(ctx, subnetCR, settings, assoc))
				require.NoError(t, r.Client.Get(ctx, client.ObjectKeyFromObject(setting), retained))
				assert.Equal(t, corev1.ConditionTrue, retained.Status.Conditions[0].Status)
				assert.Equal(t, "PortSettingRealized", retained.Status.Conditions[0].Reason)
				require.NoError(t, r.Client.Get(ctx, key, &v1alpha1.Subnet{}), "the parent CR must also be retained")
			})
		}
	}
}

func TestSharedSubnetFailureSkipsDisabledPortConfigs(t *testing.T) {
	enabled, disabled := true, false
	for _, tc := range []struct {
		name      string
		flag      *bool
		supported bool
	}{
		{name: "omitted flag", supported: true},
		{name: "disabled flag", flag: &disabled, supported: true},
		{name: "unsupported version", flag: &enabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			assoc := "proj:vpc:subnet"
			parent := &v1alpha1.Subnet{
				ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns-test", UID: "subnet-uid",
					Annotations: map[string]string{common.AnnotationAssociatedResource: assoc}},
				Status: v1alpha1.SubnetStatus{NetworkAddresses: []string{"192.0.2.0/24"},
					Conditions: []v1alpha1.Condition{{Type: v1alpha1.Ready, Status: corev1.ConditionTrue}}},
			}
			setting := &v1alpha1.SubnetPortSetting{
				ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: parent.Namespace,
					Annotations: map[string]string{common.AnnotationAssociatedResource: assoc + ":default"}},
				Spec:   v1alpha1.SubnetPortSettingSpec{SubnetName: parent.Name},
				Status: v1alpha1.SubnetPortSettingStatus{Conditions: []v1alpha1.Condition{{Type: v1alpha1.Ready, Status: corev1.ConditionTrue}}},
			}
			r := createFakeSubnetReconciler([]client.Object{parent, setting})
			r.SubnetService.NSXConfig.NsxConfig.VpcWcpEnhance = tc.flag
			before := &v1alpha1.SubnetPortSetting{}
			require.NoError(t, r.APIReader.Get(ctx, client.ObjectKeyFromObject(setting), before))
			patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService.NSXClient), "NSXCheckVersion",
				func(_ *nsx.Client, feature int) bool {
					assert.Equal(t, nsx.SubnetPortSetting, feature)
					return tc.supported
				})
			defer patches.Reset()
			lists := 0
			patches.ApplyPrivateMethod(reflect.TypeOf(r), "listPortConfigs",
				func(_ *SubnetReconciler, _ context.Context, _ *v1alpha1.Subnet, _ string) ([]v1alpha1.SubnetPortSetting, error) {
					lists++
					return nil, errors.New("PortSettings must not be queried while disabled")
				})

			r.updateSharedSubnetWithError(ctx, client.ObjectKeyFromObject(parent), assoc, context.DeadlineExceeded, "NSX subnet")

			assert.Zero(t, lists)
			after := &v1alpha1.SubnetPortSetting{}
			require.NoError(t, r.APIReader.Get(ctx, client.ObjectKeyFromObject(setting), after))
			assert.Equal(t, before, after, "disabled mirror status must remain unchanged on parent failure")
			storedParent := &v1alpha1.Subnet{}
			require.NoError(t, r.APIReader.Get(ctx, client.ObjectKeyFromObject(parent), storedParent))
			require.Len(t, storedParent.Status.Conditions, 1)
			assert.Equal(t, corev1.ConditionFalse, storedParent.Status.Conditions[0].Status)
			assert.Empty(t, storedParent.Status.NetworkAddresses)
		})
	}
}

func TestPollingAndOnDemandSerializePortConfigs(t *testing.T) {
	for _, pollFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("poll-first=%t", pollFirst), func(t *testing.T) {
			ctx := context.Background()
			assoc := "proj:vpc:subnet"
			subnetCR := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns-test", UID: "subnet-uid",
				Annotations: map[string]string{common.AnnotationAssociatedResource: assoc}}}
			otherSubnet := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "ns-other", UID: "other-uid",
				Annotations: map[string]string{common.AnnotationAssociatedResource: "proj:vpc:other"}}}
			r := createFakeSubnetReconciler([]client.Object{subnetCR, otherSubnet})
			enabled := true
			r.SubnetService.NSXConfig.NsxConfig.VpcWcpEnhance = &enabled
			key := client.ObjectKeyFromObject(subnetCR)
			r.SubnetService.AddSharedSubnetToResourceMap(assoc, key)
			r.getQueue("subnet", nil)
			var parentFetches, statusFetches atomic.Int32
			patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetNSXSubnetByAssociatedResource",
				func(_ *subnetservice.SubnetService, source string) (*model.VpcSubnet, error) {
					if source == assoc {
						parentFetches.Add(1)
					}
					id := strings.Split(source, ":")[2]
					return &model.VpcSubnet{Id: common.String(id), Path: common.String("/orgs/default/projects/proj/vpcs/vpc/subnets/" + id)}, nil
				})
			defer patches.Reset()
			patches.ApplyMethod(reflect.TypeOf(r.SubnetService.NSXClient), "NSXCheckVersion",
				func(_ *nsx.Client, feature int) bool {
					assert.Equal(t, nsx.SubnetPortSetting, feature)
					return true
				})
			patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetSubnetStatus",
				func(_ *subnetservice.SubnetService, nsxSubnet *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
					if *nsxSubnet.Id == "subnet" {
						statusFetches.Add(1)
					}
					return []model.VpcSubnetStatus{{NetworkAddress: common.String("10.0.0.0/24")}}, nil
				})
			patches.ApplyPrivateMethod(reflect.TypeOf(r), "updateSubnetIfNeeded",
				func(_ *SubnetReconciler, _ context.Context, _ *v1alpha1.Subnet, _ *model.VpcSubnet, _ []model.VpcSubnetStatus, _ types.NamespacedName) error {
					return nil
				})
			firstSnapshot := make(chan struct{})
			releaseSnapshot := make(chan struct{})
			release := sync.OnceFunc(func() { close(releaseSnapshot) })
			var calls atomic.Int32
			patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "ListPortSettingsByAssociatedResource",
				func(_ *subnetservice.SubnetService, source string) ([]model.VpcSubnetPortSetting, error) {
					if source == assoc && calls.Add(1) == 1 {
						close(firstSnapshot)
						<-releaseSnapshot
					}
					return []model.VpcSubnetPortSetting{{Id: common.String("default")}}, nil
				})
			ownerDone := make(chan error, 1)
			go func() {
				defer close(ownerDone)
				if pollFirst {
					r.pollAllSharedSubnets()
					ownerDone <- nil
				} else {
					_, err := r.handleSharedSubnet(ctx, subnetCR, key, assoc)
					ownerDone <- err
				}
			}()
			defer func() {
				release()
				select {
				case <-ownerDone:
				case <-time.After(5 * time.Second):
					t.Error("initial source synchronization did not finish")
				}
			}()
			select {
			case <-firstSnapshot:
			case <-time.After(5 * time.Second):
				t.Fatal("initial source synchronization did not start")
			}

			r.SubnetService.AddSharedSubnetToResourceMap("proj:vpc:other", client.ObjectKeyFromObject(otherSubnet))

			// A busy source requeues promptly, while a different source can finish its NSX I/O.
			workersDone := make(chan error, 1)
			go func() {
				result, err := r.handleSharedSubnet(ctx, subnetCR.DeepCopy(), key, assoc)
				if err == nil && result != ResultRequeueAfter10sec {
					err = fmt.Errorf("busy source returned %v instead of a delayed requeue", result)
				}
				if err == nil {
					_, err = r.handleSharedSubnet(ctx, otherSubnet, client.ObjectKeyFromObject(otherSubnet), "proj:vpc:other")
				}
				workersDone <- err
			}()
			select {
			case err := <-workersDone:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("reconciliation workers blocked behind an unrelated source")
			}
			assert.EqualValues(t, 1, calls.Load())

			pollDone := make(chan struct{})
			if !pollFirst {
				go func() {
					defer close(pollDone)
					r.pollAllSharedSubnets()
				}()
			}
			release()
			require.NoError(t, <-ownerDone)
			if pollFirst {
				_, err := r.handleSharedSubnet(ctx, subnetCR, key, assoc)
				require.NoError(t, err)
			} else {
				select {
				case <-pollDone:
				case <-time.After(5 * time.Second):
					t.Fatal("polling did not refresh the busy source")
				}
				assert.EqualValues(t, 2, parentFetches.Load(), "polling must refresh the parent after on-demand synchronization")
				assert.EqualValues(t, 2, statusFetches.Load(), "polling must refresh parent status too")
			}
			if pollFirst {
				assert.EqualValues(t, 1, calls.Load(), "on-demand reconciliation must reuse the polling snapshot")
			} else {
				assert.EqualValues(t, 2, calls.Load(), "polling must force discovery after an on-demand snapshot")
			}
			list := &v1alpha1.SubnetPortSettingList{}
			require.NoError(t, r.APIReader.List(ctx, list, client.InNamespace(subnetCR.Namespace)))
			require.Len(t, list.Items, 1)
			assert.Equal(t, corev1.ConditionTrue, list.Items[0].Status.Conditions[0].Status)
		})
	}
}

func TestSyncPortConfigsPreservesUnrelatedCRs(t *testing.T) {
	assoc := "proj:vpc:subnet"
	for _, annotation := range []map[string]string{
		nil,
		{common.AnnotationAssociatedResource: ""},
		{common.AnnotationAssociatedResource: "proj:vpc:other:default"},
		{common.AnnotationAssociatedResource: assoc + ":"},
	} {
		t.Run(fmt.Sprint(annotation), func(t *testing.T) {
			ctx := context.Background()
			subnetCR := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns-test", UID: "subnet-uid",
				Annotations: map[string]string{common.AnnotationAssociatedResource: assoc}}}
			unrelated := &v1alpha1.SubnetPortSetting{
				ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: subnetCR.Namespace, Annotations: annotation,
					OwnerReferences: portConfigTestOwnerReferences(subnetCR)},
				Spec: v1alpha1.SubnetPortSettingSpec{SubnetName: subnetCR.Name},
				Status: v1alpha1.SubnetPortSettingStatus{Conditions: []v1alpha1.Condition{
					{Type: v1alpha1.Ready, Status: corev1.ConditionTrue, Reason: "UserManaged"},
				}},
			}
			r := createFakeSubnetReconciler([]client.Object{subnetCR, unrelated})
			enabled := true
			r.SubnetService.NSXConfig.NsxConfig.VpcWcpEnhance = &enabled
			patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService.NSXClient), "NSXCheckVersion",
				func(_ *nsx.Client, feature int) bool {
					assert.Equal(t, nsx.SubnetPortSetting, feature)
					return true
				})
			defer patches.Reset()
			key := client.ObjectKeyFromObject(unrelated)
			before := &v1alpha1.SubnetPortSetting{}
			require.NoError(t, r.Client.Get(ctx, key, before))
			settings := []model.VpcSubnetPortSetting{{Id: common.String("default")}}
			require.ErrorContains(t, r.syncPortConfigsForNamespaceSubnet(ctx, subnetCR, settings, assoc), "conflicts")
			list := &v1alpha1.SubnetPortSettingList{}
			require.NoError(t, r.APIReader.List(ctx, list))
			require.Len(t, list.Items, 1, "an unrelated name conflict must not create a generated-name mirror")
			require.NoError(t, r.markPortConfigsNotReady(ctx, subnetCR, context.DeadlineExceeded))
			require.NoError(t, r.syncPortConfigsForNamespaceSubnet(ctx, subnetCR, nil, assoc))
			require.NoError(t, r.APIReader.List(ctx, list))
			require.Len(t, list.Items, 1, "orphan cleanup must retain the unrelated CR")
			after := &v1alpha1.SubnetPortSetting{}
			require.NoError(t, r.Client.Get(ctx, key, after))
			assert.Equal(t, before, after, "synchronization, parent failure and cleanup must leave unrelated CRs unchanged")
		})
	}
}

func TestSharedSubnetPollIgnoresChangedSource(t *testing.T) {
	ctx := context.Background()
	oldSource, newSource := "proj:vpc:old", "proj:vpc:new"
	subnetCR := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns-test", UID: "subnet-uid",
		Annotations: map[string]string{common.AnnotationAssociatedResource: newSource}},
		Status: v1alpha1.SubnetStatus{NetworkAddresses: []string{"10.0.0.0/24"}}}
	var objects = []client.Object{subnetCR}
	for _, source := range []string{oldSource, newSource} {
		objects = append(objects, &v1alpha1.SubnetPortSetting{
			ObjectMeta: metav1.ObjectMeta{Name: strings.Split(source, ":")[2], Namespace: subnetCR.Namespace,
				Annotations: map[string]string{common.AnnotationAssociatedResource: source + ":default"}},
			Spec:   v1alpha1.SubnetPortSettingSpec{SubnetName: subnetCR.Name},
			Status: v1alpha1.SubnetPortSettingStatus{Conditions: []v1alpha1.Condition{{Type: v1alpha1.Ready, Status: corev1.ConditionTrue}}},
		})
	}
	r := createFakeSubnetReconciler(objects)
	enabled := true
	r.SubnetService.NSXConfig.NsxConfig.VpcWcpEnhance = &enabled
	before := &v1alpha1.SubnetPortSettingList{}
	require.NoError(t, r.APIReader.List(ctx, before))
	parentBefore := &v1alpha1.Subnet{}
	key := client.ObjectKeyFromObject(subnetCR)
	require.NoError(t, r.APIReader.Get(ctx, key, parentBefore))
	patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService), "ListPortSettingsByAssociatedResource",
		func(_ *subnetservice.SubnetService, _ string) ([]model.VpcSubnetPortSetting, error) { return nil, nil })
	defer patches.Reset()
	patches.ApplyMethod(reflect.TypeOf(r.SubnetService.NSXClient), "NSXCheckVersion",
		func(_ *nsx.Client, feature int) bool {
			assert.Equal(t, nsx.SubnetPortSetting, feature)
			return true
		})
	r.pollAndSyncPortConfigs(ctx, oldSource, sets.New(key))
	r.updateSharedSubnetWithError(ctx, key, oldSource, context.DeadlineExceeded, "NSX subnet")
	after := &v1alpha1.SubnetPortSettingList{}
	require.NoError(t, r.APIReader.List(ctx, after))
	assert.Equal(t, before, after)
	parentAfter := &v1alpha1.Subnet{}
	require.NoError(t, r.APIReader.Get(ctx, key, parentAfter))
	assert.Equal(t, parentBefore, parentAfter)
}

func TestPortConfigSyncFeatureGate(t *testing.T) {
	enabled, disabled := true, false
	configurations := []struct {
		name           string
		operatorConfig *config.NSXOperatorConfig
		enabled        bool
		supported      bool
	}{
		{name: "nil operator config", supported: true},
		{name: "nil NSX config", operatorConfig: &config.NSXOperatorConfig{}, supported: true},
		{name: "omitted flag", operatorConfig: &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{}}, supported: true},
		{name: "disabled flag", operatorConfig: &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{VpcWcpEnhance: &disabled}}, supported: true},
		{name: "enabled flag", operatorConfig: &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{VpcWcpEnhance: &enabled}}, enabled: true, supported: true},
		{name: "unsupported version", operatorConfig: &config.NSXOperatorConfig{NsxConfig: &config.NsxConfig{VpcWcpEnhance: &enabled}}, enabled: true},
	}
	for _, poll := range []bool{false, true} {
		for _, cfg := range configurations {
			supported := cfg.supported
			t.Run(fmt.Sprintf("%s/poll=%t/supported=%t", cfg.name, poll, supported), func(t *testing.T) {
				ctx := context.Background()
				assoc := "proj:vpc:subnet"
				subnetCR := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns-test", UID: "subnet-uid",
					Annotations: map[string]string{common.AnnotationAssociatedResource: assoc}}}
				matching := &v1alpha1.SubnetPortSetting{
					ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: subnetCR.Namespace,
						OwnerReferences: portConfigTestOwnerReferences(subnetCR),
						Annotations:     map[string]string{common.AnnotationAssociatedResource: assoc + ":default"}},
					Spec: v1alpha1.SubnetPortSettingSpec{SubnetName: subnetCR.Name},
					Status: v1alpha1.SubnetPortSettingStatus{Conditions: []v1alpha1.Condition{
						{Type: v1alpha1.Ready, Status: corev1.ConditionFalse, Reason: "PreviousFailure"},
					}},
				}
				orphan := matching.DeepCopy()
				orphan.Name = "orphan"
				orphan.Annotations[common.AnnotationAssociatedResource] = assoc + ":orphan"
				unrelated := matching.DeepCopy()
				unrelated.Name = "unrelated"
				unrelated.Annotations[common.AnnotationAssociatedResource] = "proj:vpc:other:default"
				r := createFakeSubnetReconciler([]client.Object{subnetCR, matching, orphan, unrelated})
				r.SubnetService.NSXConfig = cfg.operatorConfig
				featureEnabled := supported && cfg.enabled
				before := map[string]*v1alpha1.SubnetPortSetting{}
				for _, setting := range []*v1alpha1.SubnetPortSetting{matching, orphan, unrelated} {
					stored := &v1alpha1.SubnetPortSetting{}
					require.NoError(t, r.APIReader.Get(ctx, client.ObjectKeyFromObject(setting), stored))
					before[setting.Name] = stored
				}

				versionChecks, lists := 0, 0
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService.NSXClient), "NSXCheckVersion",
					func(_ *nsx.Client, feature int) bool {
						assert.Equal(t, nsx.SubnetPortSetting, feature)
						versionChecks++
						return supported
					})
				defer patches.Reset()
				patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "ListPortSettingsByAssociatedResource",
					func(_ *subnetservice.SubnetService, source string) ([]model.VpcSubnetPortSetting, error) {
						assert.Equal(t, assoc, source)
						lists++
						return []model.VpcSubnetPortSetting{{Id: common.String("default")}, {Id: common.String("new")}}, nil
					})

				if poll {
					parentFetches, statusFetches, enqueues := 0, 0, 0
					parent := &model.VpcSubnet{Id: common.String("subnet")}
					status := []model.VpcSubnetStatus{{NetworkAddress: common.String("10.0.0.0/24")}}
					patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetNSXSubnetByAssociatedResource",
						func(_ *subnetservice.SubnetService, source string) (*model.VpcSubnet, error) {
							assert.Equal(t, assoc, source)
							parentFetches++
							return parent, nil
						})
					patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetSubnetStatus",
						func(_ *subnetservice.SubnetService, actual *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
							assert.Equal(t, parent, actual)
							statusFetches++
							return status, nil
						})
					patches.ApplyPrivateMethod(reflect.TypeOf(r), "enqueueSubnetForReconciliation",
						func(_ *SubnetReconciler, _ context.Context, _ types.NamespacedName) { enqueues++ })
					r.pollSharedSubnet(ctx, assoc, sets.New(client.ObjectKeyFromObject(subnetCR)))
					assert.Equal(t, 1, parentFetches)
					assert.Equal(t, 1, statusFetches)
					assert.Equal(t, 1, enqueues)
					assert.Equal(t, parent, r.SubnetService.NSXSubnetCache[assoc].Subnet)
					assert.Equal(t, status, r.SubnetService.NSXSubnetCache[assoc].StatusList)
				} else {
					if !featureEnabled {
						patches.ApplyPrivateMethod(reflect.TypeOf(r), "syncPortConfigsForNamespaceSubnet",
							func(_ *SubnetReconciler, _ context.Context, _ *v1alpha1.Subnet, _ []model.VpcSubnetPortSetting, _ string) error {
								t.Error("disabled feature must skip PortConfig synchronization")
								return nil
							})
					}
					patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetNSXSubnetByAssociatedResource",
						func(_ *subnetservice.SubnetService, _ string) (*model.VpcSubnet, error) {
							return &model.VpcSubnet{Id: common.String("subnet")}, nil
						})
					patches.ApplyMethod(reflect.TypeOf(r.SubnetService), "GetSubnetStatus",
						func(_ *subnetservice.SubnetService, _ *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
							return nil, nil
						})
					patches.ApplyPrivateMethod(reflect.TypeOf(r), "updateSubnetIfNeeded",
						func(_ *SubnetReconciler, _ context.Context, _ *v1alpha1.Subnet, _ *model.VpcSubnet, _ []model.VpcSubnetStatus, _ types.NamespacedName) error {
							return nil
						})
					result, err := r.handleSharedSubnet(ctx, subnetCR, client.ObjectKeyFromObject(subnetCR), assoc)
					require.NoError(t, err)
					assert.Equal(t, ResultNormal, result)
					storedParent := &v1alpha1.Subnet{}
					require.NoError(t, r.APIReader.Get(ctx, client.ObjectKeyFromObject(subnetCR), storedParent))
					require.Len(t, storedParent.Status.Conditions, 1)
					assert.Equal(t, v1alpha1.Ready, storedParent.Status.Conditions[0].Type)
					assert.Equal(t, corev1.ConditionTrue, storedParent.Status.Conditions[0].Status)
				}

				assert.Equal(t, 1, versionChecks)
				after := &v1alpha1.SubnetPortSettingList{}
				require.NoError(t, r.APIReader.List(ctx, after))
				if !featureEnabled {
					assert.Zero(t, lists, "disabled feature must skip PortSettings List")
					require.Len(t, after.Items, len(before))
					for i := range after.Items {
						assert.Equal(t, before[after.Items[i].Name], &after.Items[i], "skipping must preserve matching and unrelated mirrors")
					}
					return
				}
				assert.Equal(t, 1, lists)
				require.Len(t, after.Items, 3)
				for i := range after.Items {
					setting := &after.Items[i]
					switch setting.Name {
					case "unrelated":
						assert.Equal(t, before[setting.Name], setting)
					case "default", "new":
						require.NotEmpty(t, setting.Status.Conditions)
						assert.Equal(t, corev1.ConditionTrue, setting.Status.Conditions[0].Status)
						assert.Equal(t, "PortSettingRealized", setting.Status.Conditions[0].Reason)
					default:
						t.Errorf("unexpected mirror %s remains after snapshot synchronization", setting.Name)
					}
				}
			})
		}
	}
}

// sharedPortSettingsCacheFixture keeps discovery and mirror synchronization real.
// Only NSX responses, parent field mapping, and the enqueue callback are replaced.
type sharedPortSettingsCacheFixture struct {
	r                             *SubnetReconciler
	parents                       []*v1alpha1.Subnet
	ids                           []string
	listErr, parentErr, statusErr error
	lists, enqueues               int
}

func newSharedPortSettingsCacheFixture(t *testing.T, namespaces int) *sharedPortSettingsCacheFixture {
	t.Helper()
	f := &sharedPortSettingsCacheFixture{}
	objects := make([]client.Object, 0, namespaces)
	for i := range namespaces {
		parent := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{
			Name: "shared", Namespace: fmt.Sprintf("ns-%d", i), UID: types.UID(fmt.Sprintf("subnet-%d", i)),
			Annotations: map[string]string{common.AnnotationAssociatedResource: "proj:vpc:subnet"},
		}}
		f.parents = append(f.parents, parent)
		objects = append(objects, parent)
	}
	f.r = createFakeSubnetReconciler(objects)
	enabled := true
	f.r.SubnetService.NSXConfig.NsxConfig.VpcWcpEnhance = &enabled
	for _, parent := range f.parents {
		f.r.SubnetService.AddSharedSubnetToResourceMap("proj:vpc:subnet", client.ObjectKeyFromObject(parent))
	}
	patches := gomonkey.ApplyMethod(reflect.TypeOf(f.r.SubnetService.NSXClient), "NSXCheckVersion",
		func(_ *nsx.Client, feature int) bool {
			assert.Equal(t, nsx.SubnetPortSetting, feature)
			return true
		})
	t.Cleanup(patches.Reset)
	patches.ApplyMethod(reflect.TypeOf(f.r.SubnetService), "GetNSXSubnetByAssociatedResource",
		func(_ *subnetservice.SubnetService, source string) (*model.VpcSubnet, error) {
			assert.Equal(t, "proj:vpc:subnet", source)
			return &model.VpcSubnet{Id: common.String("subnet"),
				Path: common.String("/orgs/default/projects/proj/vpcs/vpc/subnets/subnet")}, f.parentErr
		})
	patches.ApplyMethod(reflect.TypeOf(f.r.SubnetService), "GetSubnetStatus",
		func(_ *subnetservice.SubnetService, _ *model.VpcSubnet) ([]model.VpcSubnetStatus, error) {
			return []model.VpcSubnetStatus{{NetworkAddress: common.String("192.0.2.0/24")}}, f.statusErr
		})
	patches.ApplyMethod(reflect.TypeOf(f.r.SubnetService), "ListPortSettingsByAssociatedResource",
		func(_ *subnetservice.SubnetService, source string) ([]model.VpcSubnetPortSetting, error) {
			assert.Equal(t, "proj:vpc:subnet", source)
			f.lists++
			settings := make([]model.VpcSubnetPortSetting, 0, len(f.ids))
			for _, id := range f.ids {
				settings = append(settings, model.VpcSubnetPortSetting{Id: common.String(id)})
			}
			return settings, f.listErr
		})
	patches.ApplyPrivateMethod(reflect.TypeOf(f.r), "updateSubnetIfNeeded",
		func(_ *SubnetReconciler, _ context.Context, _ *v1alpha1.Subnet, _ *model.VpcSubnet, _ []model.VpcSubnetStatus, _ types.NamespacedName) error {
			return nil
		})
	patches.ApplyPrivateMethod(reflect.TypeOf(f.r), "enqueueSubnetForReconciliation",
		func(r *SubnetReconciler, _ context.Context, key types.NamespacedName) {
			f.enqueues++
			assert.Contains(t, f.r.SubnetService.SharedSubnetResourceMap["proj:vpc:subnet"], key)
			done, started := r.tryStartSharedSubnetSync("proj:vpc:subnet")
			assert.True(t, started, "polling must release the source before enqueueing a worker")
			if started {
				r.finishSharedSubnetSync("proj:vpc:subnet", done)
			}
		})
	return f
}

func (f *sharedPortSettingsCacheFixture) reconcileAll(t *testing.T, wantErr error) {
	t.Helper()
	for _, parent := range f.parents {
		current := &v1alpha1.Subnet{}
		key := client.ObjectKeyFromObject(parent)
		require.NoError(t, f.r.APIReader.Get(context.Background(), key, current))
		result, err := f.r.handleSharedSubnet(context.Background(), current, key, "proj:vpc:subnet")
		if wantErr != nil {
			require.ErrorIs(t, err, wantErr)
			assert.Same(t, wantErr, err)
			assert.Equal(t, ResultRequeue, result)
		} else {
			require.NoError(t, err)
			assert.Equal(t, ResultNormal, result)
		}
	}
}

func (f *sharedPortSettingsCacheFixture) assertMirrors(t *testing.T, ids []string, ready corev1.ConditionStatus) {
	t.Helper()
	for _, parent := range f.parents {
		settings := &v1alpha1.SubnetPortSettingList{}
		require.NoError(t, f.r.APIReader.List(context.Background(), settings, client.InNamespace(parent.Namespace)))
		actual := make([]string, 0, len(settings.Items))
		for _, setting := range settings.Items {
			assert.Equal(t, parent.Name, setting.Spec.SubnetName)
			assert.Equal(t, "proj:vpc:subnet:"+setting.Name, setting.Annotations[common.AnnotationAssociatedResource])
			require.Len(t, setting.Status.Conditions, 1)
			assert.Equal(t, v1alpha1.Ready, setting.Status.Conditions[0].Type)
			assert.Equal(t, ready, setting.Status.Conditions[0].Status)
			actual = append(actual, setting.Name)
		}
		assert.ElementsMatch(t, ids, actual, "namespace %s must reflect the complete snapshot", parent.Namespace)
	}
}

func TestSharedPortSettingsSnapshotAcrossNamespaces(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("initially-empty=%t", empty), func(t *testing.T) {
			f := newSharedPortSettingsCacheFixture(t, 5)
			if !empty {
				f.ids = []string{"old", "keep"}
			}
			initial := f.ids
			f.r.pollAllSharedSubnets()
			assert.Equal(t, 1, f.lists)
			assert.Equal(t, 5, f.enqueues)
			f.assertMirrors(t, initial, corev1.ConditionTrue)

			// An external change stays invisible until the next forced polling refresh.
			f.ids = []string{"keep", "new"}
			f.reconcileAll(t, nil)
			assert.Equal(t, 1, f.lists, "all namespaces must reuse even an empty polling snapshot")
			f.assertMirrors(t, initial, corev1.ConditionTrue)

			f.r.pollAllSharedSubnets()
			assert.Equal(t, 2, f.lists, "polling must force one discovery for the shared source")
			assert.Equal(t, 10, f.enqueues)
			f.assertMirrors(t, f.ids, corev1.ConditionTrue)
			f.ids = nil
			f.reconcileAll(t, nil)
			assert.Equal(t, 2, f.lists)
			f.assertMirrors(t, []string{"keep", "new"}, corev1.ConditionTrue)

			f.r.pollAllSharedSubnets()
			assert.Equal(t, 3, f.lists)
			f.assertMirrors(t, nil, corev1.ConditionTrue)
			f.reconcileAll(t, nil)
			assert.Equal(t, 3, f.lists, "successful empty discovery must remain a cache hit")
		})
	}
}

func TestSharedPortSettingsFailedRefreshDiscardsSnapshot(t *testing.T) {
	f := newSharedPortSettingsCacheFixture(t, 1)
	f.ids = []string{"old"}
	f.r.pollAllSharedSubnets()
	require.Equal(t, 1, f.lists)
	f.assertMirrors(t, f.ids, corev1.ConditionTrue)
	before := &v1alpha1.SubnetPortSettingList{}
	require.NoError(t, f.r.APIReader.List(context.Background(), before))

	f.listErr = errors.New("PortSettings discovery unavailable")
	f.ids = nil
	f.r.pollAllSharedSubnets()
	assert.Equal(t, 2, f.lists)
	f.reconcileAll(t, f.listErr)
	assert.Equal(t, 3, f.lists, "a caller must retry discovery instead of using the pre-failure snapshot")
	after := &v1alpha1.SubnetPortSettingList{}
	require.NoError(t, f.r.APIReader.List(context.Background(), after))
	assert.Equal(t, before.Items, after.Items, "failed discovery must preserve mirrors and their status")

	f.listErr = nil
	f.ids = []string{"new"}
	f.reconcileAll(t, nil)
	assert.Equal(t, 4, f.lists)
	f.assertMirrors(t, f.ids, corev1.ConditionTrue)
	f.reconcileAll(t, nil)
	assert.Equal(t, 4, f.lists, "successful recovery must publish a reusable snapshot")
}

func TestOnDemandParentFailureInvalidatesPortSettingsSnapshot(t *testing.T) {
	for _, failure := range []string{"parent", "status"} {
		t.Run(failure, func(t *testing.T) {
			f := newSharedPortSettingsCacheFixture(t, 1)
			f.ids = []string{"old"}
			f.reconcileAll(t, nil)
			require.Equal(t, 1, f.lists)
			f.assertMirrors(t, f.ids, corev1.ConditionTrue)

			// Clear only the parent data, leaving the warm PortSettings snapshot intact.
			parent, err := f.r.SubnetService.GetNSXSubnetFromCacheOrAPI("proj:vpc:subnet", false)
			require.NoError(t, err)
			sourceErr := errors.New("parent source unavailable")
			if failure == "parent" {
				f.r.SubnetService.UpdateNSXSubnetCache("proj:vpc:subnet", nil, nil)
				f.parentErr = sourceErr
			} else {
				f.r.SubnetService.UpdateNSXSubnetCache("proj:vpc:subnet", parent, nil)
				f.statusErr = sourceErr
			}
			f.reconcileAll(t, sourceErr)
			assert.Equal(t, 1, f.lists, "parent failures must stop before PortSettings discovery")
			f.assertMirrors(t, []string{"old"}, corev1.ConditionFalse)

			f.parentErr, f.statusErr = nil, nil
			f.ids = []string{"new"}
			f.listErr = errors.New("PortSettings discovery unavailable after parent recovery")
			f.reconcileAll(t, f.listErr)
			assert.Equal(t, 2, f.lists, "parent recovery must discover IDs instead of restoring stale Ready mirrors")
			f.assertMirrors(t, []string{"old"}, corev1.ConditionFalse)

			f.listErr = nil
			f.reconcileAll(t, nil)
			assert.Equal(t, 3, f.lists)
			f.assertMirrors(t, f.ids, corev1.ConditionTrue)
			f.reconcileAll(t, nil)
			assert.Equal(t, 3, f.lists)
		})
	}
}

// portConfigTestOwnerReferences makes the intended identity explicit in each fixture.
func portConfigTestOwnerReferences(parent *v1alpha1.Subnet) []metav1.OwnerReference {
	return []metav1.OwnerReference{{
		APIVersion: v1alpha1.GroupVersion.String(), Kind: "Subnet", Name: parent.Name, UID: parent.UID,
	}}
}

func TestPortConfigSyncPreservesOtherParentIdentities(t *testing.T) {
	ctx := context.Background()
	assoc := "proj:vpc:subnet"
	parent := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{
		Name: "shared", Namespace: "ns-test", UID: "current-subnet-uid",
		Annotations: map[string]string{common.AnnotationAssociatedResource: assoc},
	}}
	validOwner := portConfigTestOwnerReferences(parent)[0]
	staleOwner, wrongKind, wrongName, wrongVersion := validOwner, validOwner, validOwner, validOwner
	staleOwner.UID = "previous-subnet-uid"
	wrongKind.Kind = "SubnetSet"
	wrongName.Name = "another-subnet"
	wrongVersion.APIVersion = "example.com/v1"
	for _, tc := range []struct {
		name   string
		owners []metav1.OwnerReference
	}{
		{name: "stale parent UID", owners: []metav1.OwnerReference{staleOwner}},
		{name: "ownerless"},
		{name: "wrong owner kind", owners: []metav1.OwnerReference{wrongKind}},
		{name: "wrong owner name", owners: []metav1.OwnerReference{wrongName}},
		{name: "wrong owner API version", owners: []metav1.OwnerReference{wrongVersion}},
	} {
		for _, alreadyExists := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/AlreadyExists=%t", tc.name, alreadyExists), func(t *testing.T) {
				foreign := &v1alpha1.SubnetPortSetting{
					ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: parent.Namespace, UID: "foreign-setting-uid",
						OwnerReferences: tc.owners,
						Annotations:     map[string]string{common.AnnotationAssociatedResource: assoc + ":default"}},
					Spec: v1alpha1.SubnetPortSettingSpec{SubnetName: parent.Name},
					Status: v1alpha1.SubnetPortSettingStatus{Conditions: []v1alpha1.Condition{
						{Type: v1alpha1.Ready, Status: corev1.ConditionFalse, Reason: "PreserveExistingOwner"},
					}},
				}
				orphan := foreign.DeepCopy()
				orphan.Name, orphan.UID = "orphan", "foreign-orphan-uid"
				orphan.Annotations[common.AnnotationAssociatedResource] = assoc + ":orphan"
				r := createFakeSubnetReconciler([]client.Object{parent.DeepCopy(), foreign, orphan})
				enabled := true
				r.SubnetService.NSXConfig.NsxConfig.VpcWcpEnhance = &enabled
				patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetService.NSXClient), "NSXCheckVersion",
					func(_ *nsx.Client, feature int) bool {
						assert.Equal(t, nsx.SubnetPortSetting, feature)
						return true
					})
				defer patches.Reset()
				before := &v1alpha1.SubnetPortSettingList{}
				require.NoError(t, r.APIReader.List(ctx, before))
				if alreadyExists {
					created, err := r.createPortConfig(ctx, parent, "default", assoc, "default")
					require.ErrorContains(t, err, "conflicts")
					assert.Nil(t, created)
				}
				settings := []model.VpcSubnetPortSetting{{Id: common.String("default")}}
				for range 3 {
					require.ErrorContains(t, r.syncPortConfigsForNamespaceSubnet(ctx, parent, settings, assoc), "conflicts")
					list := &v1alpha1.SubnetPortSettingList{}
					require.NoError(t, r.APIReader.List(ctx, list))
					assert.Equal(t, before.Items, list.Items)
				}
				require.NoError(t, r.markPortConfigsNotReady(ctx, parent, context.DeadlineExceeded))
				require.NoError(t, r.syncPortConfigsForNamespaceSubnet(ctx, parent, nil, assoc))
				after := &v1alpha1.SubnetPortSettingList{}
				require.NoError(t, r.APIReader.List(ctx, after))
				assert.Equal(t, before.Items, after.Items, "Ready, NotReady and orphan cleanup must preserve foreign identities verbatim")
			})
		}
	}
}

func TestListPortConfigsRejectsEmptyParentUID(t *testing.T) {
	ctx := context.Background()
	parent := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns-test"}}
	setting := &v1alpha1.SubnetPortSetting{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: parent.Namespace,
			OwnerReferences: portConfigTestOwnerReferences(parent),
			Annotations:     map[string]string{common.AnnotationAssociatedResource: "proj:vpc:subnet:default"}},
		Spec: v1alpha1.SubnetPortSettingSpec{SubnetName: parent.Name},
	}
	r := createFakeSubnetReconciler([]client.Object{parent, setting})
	listed, err := r.listPortConfigs(ctx, parent, "proj:vpc:subnet")
	require.NoError(t, err)
	assert.Empty(t, listed, "empty owner and parent UIDs cannot establish ownership")
	created, err := r.createPortConfig(ctx, parent, "default", "proj:vpc:subnet", "default")
	require.ErrorContains(t, err, "conflicts")
	assert.Nil(t, created, "AlreadyExists must also reject empty identity")
}

// portConfigDeleteRaceClient supplies the UID precondition check missing from the
// controller-runtime fake client. ResourceVersion validation remains with the fake
// client, so a same-UID update must be rejected by its real Delete implementation.
type portConfigDeleteRaceClient struct {
	client.Client
	beforeDelete func(context.Context, client.Object, *client.DeleteOptions)
}

func (c *portConfigDeleteRaceClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	options := &client.DeleteOptions{}
	options.ApplyOptions(opts)
	c.beforeDelete(ctx, obj, options)
	current := &v1alpha1.SubnetPortSetting{}
	if err := c.Client.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
		return err
	}
	if options.Preconditions != nil && options.Preconditions.UID != nil && *options.Preconditions.UID != current.UID {
		return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "subnetportsettings"},
			obj.GetName(), errors.New("UID precondition does not match the current object"))
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func TestPortConfigOrphanDeletionPreconditions(t *testing.T) {
	for _, race := range []string{"recreated", "source changed", "already deleted", "unchanged"} {
		t.Run(race, func(t *testing.T) {
			ctx := context.Background()
			assoc := "proj:vpc:subnet"
			parent := &v1alpha1.Subnet{ObjectMeta: metav1.ObjectMeta{
				Name: "shared", Namespace: "ns-test", UID: "subnet-uid",
				Annotations: map[string]string{common.AnnotationAssociatedResource: assoc},
			}}
			orphan := &v1alpha1.SubnetPortSetting{
				ObjectMeta: metav1.ObjectMeta{Name: "orphan", Namespace: parent.Namespace, UID: "observed-setting-uid", ResourceVersion: "1",
					OwnerReferences: portConfigTestOwnerReferences(parent),
					Annotations:     map[string]string{common.AnnotationAssociatedResource: assoc + ":orphan"}},
				Spec: v1alpha1.SubnetPortSettingSpec{SubnetName: parent.Name},
			}
			r := createFakeSubnetReconciler([]client.Object{parent, orphan})
			observed := &v1alpha1.SubnetPortSetting{}
			key := client.ObjectKeyFromObject(orphan)
			require.NoError(t, r.APIReader.Get(ctx, key, observed))
			baseClient := r.Client
			var survivor *v1alpha1.SubnetPortSetting
			deletes := 0
			r.Client = &portConfigDeleteRaceClient{Client: baseClient,
				beforeDelete: func(ctx context.Context, obj client.Object, options *client.DeleteOptions) {
					deletes++
					assert.Equal(t, observed.UID, obj.GetUID())
					assert.Equal(t, observed.ResourceVersion, obj.GetResourceVersion())
					require.NotNil(t, options.Preconditions)
					require.NotNil(t, options.Preconditions.UID)
					require.NotNil(t, options.Preconditions.ResourceVersion)
					assert.Equal(t, observed.UID, *options.Preconditions.UID)
					assert.Equal(t, observed.ResourceVersion, *options.Preconditions.ResourceVersion)
					switch race {
					case "recreated":
						require.NoError(t, baseClient.Delete(ctx, observed.DeepCopy()))
						replacement := observed.DeepCopy()
						replacement.UID, replacement.ResourceVersion = "replacement-setting-uid", ""
						replacement.Annotations[common.AnnotationAssociatedResource] = "proj:vpc:other:orphan"
						require.NoError(t, baseClient.Create(ctx, replacement))
						survivor = &v1alpha1.SubnetPortSetting{}
						require.NoError(t, baseClient.Get(ctx, key, survivor))
						assert.Equal(t, observed.ResourceVersion, survivor.ResourceVersion, "equal RV isolates UID precondition enforcement")
					case "source changed":
						updated := observed.DeepCopy()
						updated.Annotations[common.AnnotationAssociatedResource] = "proj:vpc:other:orphan"
						require.NoError(t, baseClient.Update(ctx, updated))
						survivor = &v1alpha1.SubnetPortSetting{}
						require.NoError(t, baseClient.Get(ctx, key, survivor))
						assert.Equal(t, observed.UID, survivor.UID)
						assert.NotEqual(t, observed.ResourceVersion, survivor.ResourceVersion)
					case "already deleted":
						require.NoError(t, baseClient.Delete(ctx, observed.DeepCopy()))
					}
				}}
			err := r.syncPortConfigsForNamespaceSubnet(ctx, parent, nil, assoc)
			assert.Equal(t, 1, deletes, "only the observed orphan should be offered for deletion")
			stored := &v1alpha1.SubnetPortSetting{}
			if survivor != nil {
				require.Error(t, err)
				assert.True(t, apierrors.IsConflict(err), "stale deletion conflict must propagate: %v", err)
				require.NoError(t, baseClient.Get(ctx, key, stored))
				assert.Equal(t, survivor, stored, "the changed object must survive stale orphan cleanup")
				require.NoError(t, r.syncPortConfigsForNamespaceSubnet(ctx, parent, nil, assoc))
				assert.Equal(t, 1, deletes, "retry must observe the foreign source and skip its deletion")
				require.NoError(t, baseClient.Get(ctx, key, stored))
				assert.Equal(t, survivor, stored, "retry must preserve the object from another source")
			} else {
				require.NoError(t, err, "successful deletion and concurrent NotFound are both harmless")
				assert.True(t, apierrors.IsNotFound(baseClient.Get(ctx, key, stored)))
			}
		})
	}
}

func TestHandleNSXSubnetError_PreservesOriginalError(t *testing.T) {
	for _, associatedResource := range []string{"project:vpc:subnet", "invalid-resource"} {
		t.Run(associatedResource, func(t *testing.T) {
			ctx := context.Background()
			objects := []client.Object{}
			names := sets.New[types.NamespacedName]()
			for _, namespace := range []string{"team-a", "team-b"} {
				names.Insert(types.NamespacedName{Namespace: namespace, Name: "shared"})
				objects = append(objects, &v1alpha1.Subnet{
					ObjectMeta: metav1.ObjectMeta{
						Namespace:   namespace,
						Name:        "shared",
						Annotations: map[string]string{common.AnnotationAssociatedResource: associatedResource},
					},
					Status: v1alpha1.SubnetStatus{
						Shared:              true,
						NetworkAddresses:    []string{"10.0.0.0/24"},
						GatewayAddresses:    []string{"10.0.0.1"},
						DHCPServerAddresses: []string{"10.0.0.2"},
					},
				})
			}
			r := createFakeSubnetReconciler(nil)
			r.Client = fake.NewClientBuilder().WithScheme(r.Client.Scheme()).WithStatusSubresource(&v1alpha1.Subnet{}).WithObjects(objects...).Build()
			r.APIReader = r.Client
			r.StatusUpdater.Client = r.Client
			recorder := record.NewFakeRecorder(10)
			r.StatusUpdater.Recorder = recorder
			deletedPaths := []string{}
			patches := gomonkey.ApplyMethod(reflect.TypeOf(r.SubnetPortService), "DeletePortCount",
				func(_ *subnetport.SubnetPortService, path string) { deletedPaths = append(deletedPaths, path) })
			defer patches.Reset()
			originalErr := fmt.Errorf("NSX subnet status request failed: service unavailable")
			r.handleNSXSubnetError(ctx, originalErr, names, associatedResource, "subnet status")
			for name := range names {
				actual := &v1alpha1.Subnet{}
				require.NoError(t, r.Client.Get(ctx, name, actual))
				require.Empty(t, actual.Status.NetworkAddresses)
				require.Empty(t, actual.Status.GatewayAddresses)
				require.Empty(t, actual.Status.DHCPServerAddresses)
				require.True(t, actual.Status.Shared)
				require.Len(t, actual.Status.Conditions, 1)
				condition := actual.Status.Conditions[0]
				assert.Equal(t, v1alpha1.Ready, condition.Type)
				assert.Equal(t, corev1.ConditionFalse, condition.Status)
				assert.Contains(t, condition.Message, originalErr.Error())
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, originalErr.Error())
					assert.Contains(t, event, "Warning")
				default:
					t.Error("missing failure event")
				}
			}
			if associatedResource == "project:vpc:subnet" {
				assert.Equal(t, []string{"/orgs/default/projects/project/vpcs/vpc/subnets/subnet"}, deletedPaths)
			} else {
				assert.Empty(t, deletedPaths)
			}
		})
	}
}
