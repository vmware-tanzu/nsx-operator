/* Copyright © 2022 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NSXServiceAccountProxyType defines the proxy type used for NSX connectivity
// +kubebuilder:validation:Enum=VMCIProxy;SupervisorManagementProxy
type NSXServiceAccountProxyType string

const (
	VMCIProxy                 NSXServiceAccountProxyType = "VMCIProxy"
	SupervisorManagementProxy NSXServiceAccountProxyType = "SupervisorManagementProxy"
)

// NSXServiceAccountSpec defines the desired state of NSXServiceAccount
type NSXServiceAccountSpec struct {
	VPCName string `json:"vpcName,omitempty"`
	// EnableCertRotation enables cert rotation feature in this cluster when NSXT >=4.1.3
	EnableCertRotation bool `json:"enableCertRotation,omitempty"`
	// Proxy specifies the proxy type for NSX connectivity
	// Defaults to SupervisorManagementProxy if not specified
	// +kubebuilder:default=SupervisorManagementProxy
	Proxy NSXServiceAccountProxyType `json:"proxy,omitempty"`
}

type NSXProxyEndpointAddress struct {
	Hostname string `json:"hostname,omitempty"`
	//+kubebuilder:validation:Format=ip
	IP string `json:"ip,omitempty"`
}

type NSXProxyProtocol string

const (
	NSXProxyProtocolTCP NSXProxyProtocol = "TCP"
)

type NSXProxyEndpointPort struct {
	Name     string           `json:"name,omitempty"`
	Port     uint16           `json:"port,omitempty"`
	Protocol NSXProxyProtocol `json:"protocol,omitempty"`
}

type NSXProxyEndpoint struct {
	Addresses []NSXProxyEndpointAddress `json:"addresses,omitempty"`
	Ports     []NSXProxyEndpointPort    `json:"ports,omitempty"`
}

type NSXSecret struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

type NSXRestoreStatus struct {
	Id             string `json:"id,omitempty"`
	Status         string `json:"status,omitempty"`
	RestoreEndTime int64  `json:"restoreEndTime,omitempty"`
}

type NSXServiceAccountPhase string

const (
	NSXServiceAccountPhaseRealized   NSXServiceAccountPhase = "realized"
	NSXServiceAccountPhaseInProgress NSXServiceAccountPhase = "inProgress"
	NSXServiceAccountPhaseFailed     NSXServiceAccountPhase = "failed"

	ConditionTypeRealized             string = "Realized"
	ConditionReasonRealizationSuccess string = "RealizationSuccess"
	ConditionReasonRealizationError   string = "RealizationError"
)

// NSXServiceAccountStatus defines the observed state of NSXServiceAccount
type NSXServiceAccountStatus struct {
	Phase  NSXServiceAccountPhase `json:"phase,omitempty"`
	Reason string                 `json:"reason,omitempty"`
	// Represents the realization status of a NSXServiceAccount's current state.
	// Known .status.conditions.type is: "Realized"
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	VPCPath    string             `json:"vpcPath,omitempty"`
	// MultiTenancy indicates that the account has been realized with a tenant-scoped VPC.
	// +optional
	MultiTenancy     bool              `json:"multiTenancy,omitzero"`
	NSXManagers      []string          `json:"nsxManagers,omitempty"`
	ProxyEndpoints   NSXProxyEndpoint  `json:"proxyEndpoints,omitempty"`
	ClusterID        string            `json:"clusterID,omitempty"`
	ClusterName      string            `json:"clusterName,omitempty"`
	Secrets          []NSXSecret       `json:"secrets,omitempty"`
	NSXRestoreStatus *NSXRestoreStatus `json:"nsxRestoreStatus,omitempty"`
}

// +genclient
//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:storageversion

// NSXServiceAccount is the Schema for the nsxserviceaccounts API
type NSXServiceAccount struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NSXServiceAccountSpec   `json:"spec,omitempty"`
	Status NSXServiceAccountStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// NSXServiceAccountList contains a list of NSXServiceAccount
type NSXServiceAccountList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NSXServiceAccount `json:"items"`
}

func init() {
	SchemeBuilder.Register(&NSXServiceAccount{}, &NSXServiceAccountList{})
}
