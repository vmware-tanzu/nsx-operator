/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package serviceendpoint

import (
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/require"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"

	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
)

func TestInitializeServiceEndpointStoreResult(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "search error"}[fail], func(t *testing.T) {
			expected := errors.New("store initialization failed")
			s := common.Service{NSXClient: &nsx.Client{NsxConfig: &config.NSXOperatorConfig{CoeConfig: &config.CoeConfig{Cluster: "test"}}}}
			patches := gomonkey.ApplyMethod(reflect.TypeOf(&s), "InitializeResourceStore", func(_ *common.Service, wg *sync.WaitGroup, errs chan error, _ string, _ []model.Tag, _ common.Store) {
				defer wg.Done()
				if fail {
					errs <- expected
				}
			})
			defer patches.Reset()
			result, err := InitializeServiceEndpoint(s, nil)
			require.NotNil(t, result)
			if fail {
				require.ErrorIs(t, err, expected)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
