/*
Copyright © 2026 Broadcom, Inc. All Rights Reserved.
SPDX-License-Identifier: Apache-2.0
*/
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +genclient
// +genclient:onlyVerbs=get,list
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced

// SubnetIPPool represents a single static IP pool and its usage statistics for a Subnet.
// The name format is "<subnet-cr-name>:<pool-name>".
// LIST requires the "subnetName" field selector in the request namespace.
type SubnetIPPool struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// SubnetName specifies the name of the parent Subnet CR.
	// +optional
	SubnetName string `json:"subnetName,omitempty"`
	// IPAddressType indicates the type of IP addresses in this pool (IPv4 or IPv6).
	// +optional
	IPAddressType IPAddressType `json:"ipAddressType,omitempty"`
	// PoolUsage contains the usage statistics of the IP pool.
	// +optional
	PoolUsage *IPPoolUsage `json:"poolUsage,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

// +kubebuilder:object:root=true

// SubnetIPPoolList is a list of SubnetIPPool.
type SubnetIPPoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []SubnetIPPool `json:"items"`
}

// IPPoolUsage represents the usage statistics of a static IP pool.
type IPPoolUsage struct {
	// TotalIPsCount is the exact total number of IP addresses in the pool, as a decimal string.
	// +optional
	TotalIPsCount string `json:"totalIPsCount,omitempty"`
	// AvailableIPsCount is the exact number of available IP addresses, as a decimal string.
	// +optional
	AvailableIPsCount string `json:"availableIPsCount,omitempty"`
	// AllocatedIPsCount is the exact number of allocated IP addresses, including addresses pending release, as a decimal string.
	// +optional
	AllocatedIPsCount string `json:"allocatedIPsCount,omitempty"`
	// RequestedIPAllocations is the number of IP allocations that have been requested from this pool.
	// +optional
	RequestedIPAllocations int64 `json:"requestedIPAllocations,omitempty"`
	// ReservedIPs is the number of IP addresses in the pool that are reserved and not available for workload allocation.
	// They are reserved as part of dynamic or static IP reservations.
	// +optional
	ReservedIPs string `json:"reservedIPs,omitempty"`
}

func init() {
	SchemeBuilder.Register(&SubnetIPPool{}, &SubnetIPPoolList{})
}
