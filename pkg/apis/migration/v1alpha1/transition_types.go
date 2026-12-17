/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Action selects an explicit migration operation.
// +kubebuilder:validation:Enum=Evaluate;Execute;Rollback;Commit;Finalize
type Action string

const (
	// ActionEvaluate discovers and validates source configuration, identifies inputs and reserves the source LB SNAT address when required.
	ActionEvaluate Action = "Evaluate"
	// ActionExecute prepares target resources and migrates workloads to the target network.
	ActionExecute Action = "Execute"
	// ActionRollback restores an eligible Namespace batch before its Commit checkpoint.
	// Infrastructure transitions do not support Rollback.
	ActionRollback Action = "Rollback"
	// ActionCommit commits a verified Namespace batch and closes its rollback window.
	ActionCommit Action = "Commit"
	// ActionFinalize commits remaining infrastructure workflows and retires legacy resources.
	ActionFinalize Action = "Finalize"
)

// ActionState describes the execution outcome of the last checkpointed action.
// +kubebuilder:validation:Enum=Running;Succeeded;Failed
type ActionState string

const (
	// ActionStateRunning means the action is checkpointed or still in progress.
	ActionStateRunning ActionState = "Running"
	// ActionStateSucceeded means the action finished successfully.
	ActionStateSucceeded ActionState = "Succeeded"
	// ActionStateFailed means the action failed and may have left partial changes.
	ActionStateFailed ActionState = "Failed"
)

// TransitionSpec identifies the source, target and requested operation.
type TransitionSpec struct {
	// SourceMode is the source network stack.
	// +required
	// +kubebuilder:validation:Enum=VSPHERE_VDS
	// +kubebuilder:validation:MinLength=1
	SourceMode string `json:"sourceMode,omitempty"`
	// TargetMode is the target network stack.
	// +required
	// +kubebuilder:validation:Enum=NSX_VPC
	// +kubebuilder:validation:MinLength=1
	TargetMode string `json:"targetMode,omitempty"`
	// Action selects the operation to reconcile. Operations never auto-advance.
	// +required
	Action Action `json:"action,omitempty"`
}

// DHCPNetworkConfiguration describes existing addressing for a DHCP-backed source VDN.
// It does not request a new DHCP network. Values may be corrected during Evaluate;
// the parent transition freezes configuration when execution starts.
type DHCPNetworkConfiguration struct {
	// VDNName identifies a discovered source VSphereDistributedNetwork within the Supervisor.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	VDNName string `json:"vdnName,omitempty"`
	// DHCPRange describes the existing inclusive DHCP pool, not free-IP inventory.
	// +optional
	DHCPRange *IPAddressRange `json:"dhcpRange,omitempty"`
	// SubnetMask is a contiguous dotted-decimal IPv4 mask used to derive the subnet CIDR.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern="^((255[.])*(254|252|248|240|224|192|128|0)([.]0)*|255[.]255[.]255[.]255)$"
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="subnetMask must be a contiguous IPv4 mask in dotted-decimal form"
	SubnetMask string `json:"subnetMask,omitempty"`
	// GatewayAddress supplies the existing IPv4 gateway without a prefix length.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="gatewayAddress must be a plain IPv4 address"
	GatewayAddress string `json:"gatewayAddress,omitempty"`
}

// IPAddressRange describes inclusive lower and upper IP address bounds.
type IPAddressRange struct {
	// Start is the first IPv4 address in the existing DHCP range.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="start must be a plain IPv4 address"
	Start string `json:"start,omitempty"`
	// End is the last IPv4 address in the existing DHCP range.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="end must be a plain IPv4 address"
	End string `json:"end,omitempty"`
}

// LoadBalancerProvider identifies a requested or discovered load balancer implementation.
// Field-specific enums restrict the providers supported by the migration release.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=32
type LoadBalancerProvider string

// RequiredInput describes administrator input needed to proceed.
type RequiredInput struct {
	// FieldName identifies the missing spec field by its full path, including any VDN selector.
	// For example: spec.networkConfiguration.controlPlaneAndServiceDHCPNetworks[vdnName=vdn-cp].
	// +required
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:MinLength=1
	FieldName string `json:"fieldName,omitempty"`
	// Description explains how to supply the input.
	// +required
	// +kubebuilder:validation:MaxLength=4096
	// +kubebuilder:validation:MinLength=1
	Description string `json:"description,omitempty"`
}

// TransitionStatus persists shared progress and resumable workflow state.
type TransitionStatus struct {
	// Conditions report the current operation's readiness and failures.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// ObservedGeneration is the desired-state generation last inspected, even if its action was blocked.
	// It indicates status freshness and does not mean the action ran or succeeded.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Phase describes current progress; Blocked means prerequisites or handlers are unavailable.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:MinLength=1
	Phase string `json:"phase,omitempty"`
	// LastAction identifies the most recently checkpointed operation, regardless of outcome.
	// +optional
	LastAction Action `json:"lastAction,omitempty"`
	// ActionState reports whether lastAction is running, succeeded, or failed.
	// +optional
	ActionState ActionState `json:"actionState,omitempty"`
	// ActionGeneration is the desired-state generation checkpointed for lastAction.
	// It stays unchanged when a newer request is blocked, so previous success cannot satisfy that request.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ActionGeneration int64 `json:"actionGeneration,omitempty"`
	// IrreversibleAction identifies the action whose point of no return has been persisted.
	// It is set only after prerequisite checks and before irreversible external changes.
	// Once set, only that action may be resumed and this checkpoint cannot be cleared.
	// +optional
	// +kubebuilder:validation:Enum=Commit;Finalize
	IrreversibleAction string `json:"irreversibleAction,omitempty"`
	// NSXWorkflows records the external workflow handles for each source VDN.
	// +optional
	// +listType=map
	// +listMapKey=vdnName
	// +kubebuilder:validation:MaxItems=1000
	NSXWorkflows []NSXWorkflowStatus `json:"nsxWorkflows,omitempty"`
	// RequiredInputs describe administrator inputs required before proceeding.
	// +optional
	// +listType=map
	// +listMapKey=fieldName
	// +kubebuilder:validation:MaxItems=1000
	RequiredInputs []RequiredInput `json:"requiredInputs,omitempty"`
	// OptionalInputs describe optional overrides the UI may offer during Evaluate.
	// Omitting these inputs uses defaults and does not block evaluation. Handlers
	// publish/clear them with RequiredInputs for ObservedGeneration, remove frozen
	// resource names, and revalidate live eligibility before accepting overrides.
	// This is advisory UI information, not a resource inventory or a review gate.
	// +optional
	// +listType=map
	// +listMapKey=fieldName
	// +kubebuilder:validation:MaxItems=5000
	OptionalInputs []OptionalInput `json:"optionalInputs,omitempty"`
}

// NSXWorkflowStatus records resumable NSX conversion workflows for one source VDN.
// +kubebuilder:validation:XValidation:rule="has(self.workflowIDs) != has(self.workflowID)",message="exactly one workflow ID representation is required"
type NSXWorkflowStatus struct {
	// VDNName identifies the source VSphereDistributedNetwork for this workflow.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	VDNName string `json:"vdnName,omitempty"`
	// WorkflowID is retained for upgrades from the original single-handle status.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	WorkflowID string `json:"workflowID,omitempty"`
	// WorkflowIDs lists the NSX workflow handles for all backing DVPGs that
	// required conversion. The same workflow can occur on several VDNs.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1000
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	WorkflowIDs []string `json:"workflowIDs,omitempty"`
}

// RecordedWorkflowIDs returns all handles, including a legacy single handle.
func (s NSXWorkflowStatus) RecordedWorkflowIDs() []string {
	if s.WorkflowID != "" {
		return []string{s.WorkflowID}
	}
	return s.WorkflowIDs
}

// NSXResourceName is used as both NSX resource ID and display name.
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=255
// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.-]+$`
// +kubebuilder:validation:XValidation:rule="self != '.' && self != '..'",message="resource name cannot be a dot path segment"
type NSXResourceName string

// VDNResourceNaming identifies a source VDN by its Kubernetes name, not an
// internal resource key. Shared topology must resolve to consistent names.
// Omitted names use deterministic generated names and do not block Evaluate.
type VDNResourceNaming struct {
	// VDNName identifies a source VSphereDistributedNetwork used by the batch.
	// Unknown VDNs and conflicting names for shared topology are rejected by Evaluate.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	VDNName string `json:"vdnName"`
	// TGWName overrides the generated name when a new same-span TGW is needed.
	// +optional
	TGWName NSXResourceName `json:"tgwName,omitempty"`
	// VPCName overrides the generated name of a new VPC for this VDN.
	// +optional
	VPCName NSXResourceName `json:"vpcName,omitempty"`
	// DVCName overrides the generated name when a new DVC is needed.
	// +optional
	DVCName NSXResourceName `json:"dvcName,omitempty"`
	// SubnetName overrides the generated name of a new VLAN extension subnet.
	// All backing DVPGs must use the same discovered VLAN and share one subnet
	// under the resolved VPC/span. Evaluate must reject inconsistent VLANs.
	// Existing compatible resources are reused without creation names.
	// +optional
	SubnetName NSXResourceName `json:"subnetName,omitempty"`
}

// OptionalInput describes an optional administrator input; omission uses defaults.
// It has the same fieldName/description shape as RequiredInput without blocking progress.
type OptionalInput struct {
	// FieldName identifies the optional spec field by its full path, including any VDN selector.
	// For example: spec.networkConfiguration.resourceNaming.networks[vdnName=vdn-cp].tgwName.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	FieldName string `json:"fieldName"`
	// Description identifies the VDN/resource and explains the default on omission.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	Description string `json:"description"`
}
