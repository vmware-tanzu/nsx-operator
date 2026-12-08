/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package fabric

import (
	"errors"

	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

// Keep the original error chain while exposing an NSXApiError for callers.
// The shared converter accepts raw SDK errors, so inspect wrapped causes.
func translateNSXError(err error) error {
	if err == nil {
		return nil
	}
	var translated *nsxutil.NSXApiError
	if errors.As(err, &translated) {
		return err
	}
	var visit func(error) *nsxutil.NSXApiError
	visit = func(cause error) *nsxutil.NSXApiError {
		if cause == nil {
			return nil
		}
		converted := nsxutil.TransNSXApiError(cause)
		if api, ok := converted.(*nsxutil.NSXApiError); ok {
			return api
		}
		if multi, ok := cause.(interface{ Unwrap() []error }); ok {
			for _, child := range multi.Unwrap() {
				if api := visit(child); api != nil {
					return api
				}
			}
			return nil
		}
		return visit(errors.Unwrap(cause))
	}
	if api := visit(err); api != nil {
		return errors.Join(err, api)
	}
	return err
}
