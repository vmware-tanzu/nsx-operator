package common

import (
	"context"
	"strconv"
	"strings"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// IsNCPReservedTagScope reports whether a scope belongs to the reserved NCP prefix.
func IsNCPReservedTagScope(scope string) bool {
	return strings.HasPrefix(scope, TagScopeNCPPrefix)
}

// IPPoolCount returns the exact count when present. Legacy integer fields
// provide an exact fallback for IPv4 pools only.
func IPPoolCount(exact *string, legacy *int64, ipv4 bool) string {
	if exact != nil && *exact != "" {
		return *exact
	}
	if ipv4 && legacy != nil && *legacy >= 0 {
		return strconv.FormatInt(*legacy, 10)
	}
	return ""
}

func (service *Service) GetNamespaceUID(ns string) (nsUid types.UID) {
	namespace := &corev1.Namespace{}
	namespacedName := types.NamespacedName{
		Name: ns,
	}
	if err := service.Client.Get(context.Background(), namespacedName, namespace); err != nil {
		log.Error(err, "Failed to get namespace UID", "namespace", ns)
		return ""
	}
	namespaceUid := namespace.UID
	return namespaceUid
}

func GetNamespaceUIDFromTag(tags []model.Tag) string {
	for _, tag := range tags {
		if *tag.Scope == TagScopeNamespaceUID {
			return *tag.Tag
		}
	}
	return ""
}
