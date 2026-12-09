/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package migration

import (
	"context"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/nsxworkflow"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/transition"
	"github.com/vmware-tanzu/nsx-operator/pkg/migration/vdnmapping"
	migrationservice "github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/migration"
)

type namespaceMapping struct {
	reader  client.Reader
	writer  client.Writer
	service *migrationservice.Service
}

func (m namespaceMapping) PrepareAndCheckLinks(ctx context.Context, req transition.Request, batch *api.NamespaceNetworkTransition) (bool, string, error) {
	nsxClient, err := m.service.Client()
	if err != nil {
		return false, "", err
	}
	workflows := nsxworkflow.NewClient(nsxClient)
	if workflows == nil {
		return false, "", fmt.Errorf("NSX workflow client is unavailable")
	}
	preparer := vdnmapping.Preparer{
		Converter: &vdnmapping.Converter{Workflows: workflows, PortSettings: vdnmapping.NSXPortSettings{Client: nsxClient}},
		Publisher: vdnmapping.Publisher{Reader: m.reader, Writer: m.writer},
	}
	return (transition.NamespaceMappingPreparer{Reader: m.reader, Workflows: workflows, Preparer: preparer}).PrepareAndCheckLinks(ctx, req, batch)
}
