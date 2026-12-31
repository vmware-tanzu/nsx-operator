/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"context"
	"fmt"
	"strings"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

// NSXPortReader reads a specific port and checks its Kubernetes owner tag.
// The result is intent evidence; callers must separately check realization.
type NSXPortReader struct{ Client func() (*nsx.Client, error) }

func (r NSXPortReader) Read(ctx context.Context, path string, owner types.UID) (*model.VpcSubnetPort, error) {
	parts := strings.Split(path, "/")
	if len(parts) != 11 || parts[0] != "" || parts[1] != "orgs" || parts[3] != "projects" || parts[5] != "vpcs" || parts[7] != "subnets" || parts[9] != "ports" || owner == "" {
		return nil, fmt.Errorf("invalid port path or owner identity")
	}
	for _, i := range []int{2, 4, 6, 8, 10} {
		if parts[i] == "" || strings.ContainsAny(parts[i], " \t\r\n?#") {
			return nil, fmt.Errorf("invalid port path %q", path)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.Client == nil {
		return nil, fmt.Errorf("NSX client is unavailable")
	}
	c, err := r.Client()
	if err != nil {
		return nil, err
	}
	if c == nil || c.PortClient == nil {
		return nil, fmt.Errorf("NSX port client is unavailable")
	}
	port, err := c.PortClient.Get(parts[2], parts[4], parts[6], parts[8], parts[10])
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ptr.Deref(port.Path, "") != path || ptr.Deref(port.MarkedForDelete, false) {
		return nil, fmt.Errorf("NSX port %q has a mismatched path or is deleting", path)
	}
	count := 0
	for _, tag := range port.Tags {
		if ptr.Deref(tag.Scope, "") == common.TagScopeSubnetPortCRUID {
			count++
			if ptr.Deref(tag.Tag, "") != string(owner) {
				return nil, fmt.Errorf("NSX port %q has a different owner", path)
			}
		}
	}
	if count != 1 {
		return nil, fmt.Errorf("NSX port %q has missing or ambiguous ownership", path)
	}
	return &port, nil
}
