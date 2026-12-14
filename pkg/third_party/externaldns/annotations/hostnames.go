// Copyright 2025 The Kubernetes Authors.
// Copyright 2026 Broadcom, Inc.
//
// SPDX-License-Identifier: Apache-2.0
//
// Derived from sigs.k8s.io/external-dns/source/annotations/processors.go (hostname helpers).
// Attribution: see package doc.go.

package annotations

import (
	"strings"
)

// SplitHostnameAnnotation tokenizes a comma-separated hostname annotation string, stripping whitespace.
func SplitHostnameAnnotation(input string) []string {
	return strings.Split(strings.TrimSpace(strings.ReplaceAll(input, " ", "")), ",")
}

// HostnameAnnotationValue returns the raw hostname annotation value, preferring the stable
// hostname annotation with fallback to the legacy alpha annotation when the stable key is absent.
// ok is false when neither annotation is set.
func HostnameAnnotationValue(input map[string]string, hostnameKeys ...string) (value string, ok bool) {
	key := HostnameKey
	if len(hostnameKeys) > 0 {
		key = hostnameKeys[0]
		if key == "" {
			return "", false
		}
	}

	if annotation, found := input[key]; found {
		return annotation, true
	}

	// Fall back to legacy alpha prefix if standard prefix key is absent.
	if strings.HasPrefix(key, AnnotationKeyPrefix) {
		legacyKey := LegacyAnnotationPrefix + strings.TrimPrefix(key, AnnotationKeyPrefix)
		if annotation, found := input[legacyKey]; found {
			return annotation, true
		}
	}
	return "", false
}

// HostnamesFromAnnotations extracts hostnames from annotations, preferring the stable
// hostname annotation with fallback to the legacy alpha annotation.
func HostnamesFromAnnotations(input map[string]string, hostnameKeys ...string) []string {
	annotation, ok := HostnameAnnotationValue(input, hostnameKeys...)
	if !ok {
		return nil
	}
	return SplitHostnameAnnotation(annotation)
}
