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
	// TotalIPs is the total number of IP addresses in the pool.
	// +optional
	TotalIPs int64 `json:"totalIPs,omitempty"`
	// RequestedIPAllocations is the number of IP allocations that have been requested from this pool.
	// +optional
	RequestedIPAllocations int64 `json:"requestedIPAllocations,omitempty"`
	// AllocatedIPAllocations is the number of IP allocations that have been committed.
	// This field may temporarily mismatch RequestedIPAllocations due to a delay when releasing a deallocated IP address.
	// +optional
	AllocatedIPAllocations int64 `json:"allocatedIPAllocations,omitempty"`
	// AvailableIPs is the number of IP addresses still available for allocation.
	// +optional
	AvailableIPs int64 `json:"availableIPs,omitempty"`
	// ReservedIPs is the number of IP addresses in the pool that are reserved and not available for workload allocation.
	// They are reserved as part of dynamic or static IP reservations.
	// +optional
	ReservedIPs string `json:"reservedIPs,omitempty"`
}

func init() {
	SchemeBuilder.Register(&SubnetIPPool{}, &SubnetIPPoolList{})
}
