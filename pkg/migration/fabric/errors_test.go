/*
Copyright © 2026 Broadcom, Inc. All Rights Reserved.

	SPDX-License-Identifier: Apache-2.0
*/
package fabric

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"

	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

func TestTranslateNSXErrorPreservesWrappedCause(t *testing.T) {
	kind := apierrors.ErrorTypeEnum("INVALID_REQUEST")
	raw := apierrors.InvalidRequest{Data: &data.StructValue{}, ErrorType: &kind}
	original := fmt.Errorf("read NSX resource: %w", raw)
	translated := translateNSXError(errors.Join(errors.New("checkpoint"), original))
	var converted *nsxutil.NSXApiError
	require.ErrorAs(t, translated, &converted)
	require.Equal(t, kind, converted.Type())
	var preserved apierrors.InvalidRequest
	require.ErrorAs(t, translated, &preserved)
}
