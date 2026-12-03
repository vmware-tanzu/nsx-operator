/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +genclient:onlyVerbs=get

// SubnetIPPoolAllocations is a sub-resource of SubnetIPPool that lists all IP allocations from a specific static IP pool.
// The name format is "<subnet-cr-name>:<pool-name>".
type SubnetIPPoolAllocations struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	// IPAddressAllocations contains the list of IP addresses currently allocated from the pool.
	// +optional
	IPAddressAllocations []IPAddressAllocationEntry `json:"ipAddressAllocations,omitempty" protobuf:"bytes,3,rep,name=ipAddressAllocations"`
}

// IPAddressAllocationEntry represents a single IP address allocation from a static IP pool.
type IPAddressAllocationEntry struct {
	// Name is the identifier of the allocation.
	Name string `json:"name" protobuf:"bytes,1,opt,name=name"`
	// AllocationIP is the IP address allocated from the static IP pool.
	// +optional
	AllocationIP string `json:"allocationIP,omitempty" protobuf:"bytes,2,opt,name=allocationIP"`
}

func init() {
	SchemeBuilder.Register(&SubnetIPPoolAllocations{})
}
