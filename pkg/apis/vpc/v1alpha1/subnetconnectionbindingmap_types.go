/* Copyright © 2024-2025 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

type SubnetAssociation string

const (
	// SubnetAssociationTrunk means targetSubnetName is the trunk Subnet in the binding.
	// This is the default when subnetAssociation is unset.
	SubnetAssociationTrunk SubnetAssociation = "Trunk"
	// SubnetAssociationBranch means TargetSubnetName is the branch Subnet in the binding.
	// SubnetConnectionBindingMap is created under SubnetName (trunk Subnet).
	SubnetAssociationBranch SubnetAssociation = "Branch"
)

// +kubebuilder:validation:XValidation:rule="has(self.targetSubnetSetName) && !has(self.targetSubnetName) || !has(self.targetSubnetSetName) && has(self.targetSubnetName)",message="Only one of targetSubnetSetName or targetSubnetName can be specified"
// +kubebuilder:validation:XValidation:rule="!has(self.targetSubnetName) || (self.subnetName != self.targetSubnetName)",message="subnetName and targetSubnetName must be different"
// +kubebuilder:validation:XValidation:rule="!(has(self.subnetAssociation) && self.subnetAssociation == 'Branch' && has(self.targetSubnetSetName))",message="targetSubnetSetName is not supported when subnetAssociation is Branch"
// +kubebuilder:validation:XValidation:rule="(has(self.subnetAssociation) ? self.subnetAssociation : 'Trunk') == (has(oldSelf.subnetAssociation) ? oldSelf.subnetAssociation : 'Trunk')",message="subnetAssociation is immutable",fieldPath=".subnetAssociation"
type SubnetConnectionBindingMapSpec struct {
	// SubnetName is the Subnet name which this SubnetConnectionBindingMap is associated.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="subnetName is immutable"
	SubnetName string `json:"subnetName"`
	// TargetSubnetSetName specifies the target SubnetSet which a Subnet is connected to.
	// +kubebuilder:validation:Optional
	TargetSubnetSetName string `json:"targetSubnetSetName,omitempty"`
	// TargetSubnetName specifies the target Subnet which a Subnet is connected to.
	// +kubebuilder:validation:Optional
	TargetSubnetName string `json:"targetSubnetName,omitempty"`
	// SubnetAssociation indicates the role of TargetSubnetName in the binding.
	// Trunk: TargetSubnetName is the trunk Subnet (default behavior).
	// Branch: TargetSubnetName is the branch Subnet; SubnetName is the trunk Subnet that hosts the binding map.
	// The role is immutable after creation. Omitting this field is equivalent to Trunk.
	// Supported starting with VCF 9.2.0.
	// +kubebuilder:validation:Enum=Trunk;Branch
	// +kubebuilder:validation:Optional
	SubnetAssociation SubnetAssociation `json:"subnetAssociation,omitempty"`
	// VLANTrafficTag is the VLAN tag configured in the binding. Note, the value of VLANTrafficTag should be
	// unique on the target Subnet or SubnetSet. When omitted, the system automatically allocates a VLAN ID.
	// +kubebuilder:validation:Maximum:=4094
	// +kubebuilder:validation:Minimum:=1
	// +kubebuilder:validation:Optional
	VLANTrafficTag *int64 `json:"vlanTrafficTag,omitempty"`
}

// SubnetConnectionBindingMapStatus defines the observed state of SubnetConnectionBindingMap.
type SubnetConnectionBindingMapStatus struct {
	// Conditions described if the SubnetConnectionBindingMaps is configured on NSX or not.
	// Condition type ""
	Conditions []Condition `json:"conditions,omitempty"`
	// VLANTrafficTag is the realized VLAN traffic tag for this binding.
	VLANTrafficTag *int64 `json:"vlanTrafficTag,omitempty"`
}

// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:storageversion
// +kubebuilder:resource:scope="Namespaced",path=subnetconnectionbindingmaps,shortName=subnetbinding;subnetbindings
// +kubebuilder:selectablefield:JSONPath=`.spec.subnetName`

// SubnetConnectionBindingMap is the Schema for the SubnetConnectionBindingMap API.
// +kubebuilder:printcolumn:name="subnet",type=string,JSONPath=`.spec.subnetName`,description="The Subnet which the SubnetConnectionBindingMap is associated"
// +kubebuilder:printcolumn:name="targetSubnet",type=string,JSONPath=`.spec.targetSubnetName`,description="The target Subnet which the SubnetConnectionBindingMap is connected to"
// +kubebuilder:printcolumn:name="targetSubnetSet",type=string,JSONPath=`.spec.targetSubnetSetName`,description="The target SubnetSet which the SubnetConnectionBindingMap is connected to"
// +kubebuilder:printcolumn:name="vlanTrafficTag",type=integer,JSONPath=`.status.vlanTrafficTag`,description="VLAN traffic tag used in the NSX SubnetConnectionBindingMap"
// +kubebuilder:printcolumn:name="subnetAssociation",type=string,JSONPath=`.spec.subnetAssociation`,description="Trunk or Branch association for targetSubnetName"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.spec) || has(self.spec)",message="spec is required once set"
type SubnetConnectionBindingMap struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              SubnetConnectionBindingMapSpec   `json:"spec,omitempty"`
	Status            SubnetConnectionBindingMapStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// SubnetConnectionBindingMapList contains a list of SubnetConnectionBindingMap.
type SubnetConnectionBindingMapList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []SubnetConnectionBindingMap `json:"items,omitempty"`
}

// VLANTrafficTagPtr returns a pointer to the given VLAN traffic tag value.
func VLANTrafficTagPtr(v int64) *int64 {
	return &v
}

// HasVlanTrafficTag reports whether spec.vlanTrafficTag is set.
func (s *SubnetConnectionBindingMapSpec) HasVlanTrafficTag() bool {
	return s.VLANTrafficTag != nil
}

func init() {
	SchemeBuilder.Register(&SubnetConnectionBindingMap{}, &SubnetConnectionBindingMapList{})
}

// IsBranchAssociation reports whether TargetSubnetName is the branch Subnet.
func (s SubnetConnectionBindingMapSpec) IsBranchAssociation() bool {
	return s.SubnetAssociation == SubnetAssociationBranch
}
