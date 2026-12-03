// Copyright © 2026 Broadcom, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package vdnmapping

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// VDNPlan is the complete list of planned DVPGs for one source VDN.
type VDNPlan struct {
	SourceName string
	SourceUID  types.UID
	DVPGs      []DVPGConversion
}

type Preparation struct {
	Ready       bool
	WorkflowIDs map[string]string // Keyed by plain DVPG MoID within this VDN.
}

// Preparer is the VDN mapping step of Execute. Its caller retains the returned
// workflow IDs for the duration of cutover and rollback, including on retries.
type Preparer struct {
	Converter *Converter
	Publisher Publisher
}

func (p Preparer) Reconcile(ctx context.Context, plan VDNPlan) (Preparation, error) {
	if p.Converter == nil || p.Publisher.Reader == nil || p.Publisher.Writer == nil || plan.SourceName == "" || plan.SourceUID == "" || len(plan.DVPGs) == 0 || len(plan.DVPGs) > 64 {
		return Preparation{}, fmt.Errorf("VDN preparation requires a converter, publisher, source identity, and 1 to 64 DVPGs")
	}
	mapping := Mapping{SourceName: plan.SourceName, SourceUID: plan.SourceUID, SubnetPath: plan.DVPGs[0].SubnetPath, PortSettings: map[string]string{}}
	var dvcID string
	for _, conversion := range plan.DVPGs {
		if _, exists := mapping.PortSettings[conversion.PortGroupID]; exists || conversion.SubnetPath != mapping.SubnetPath || conversion.VCenterUUID != plan.DVPGs[0].VCenterUUID {
			return Preparation{}, fmt.Errorf("VDN %s requires distinct DVPGs from one vCenter on one target Subnet", plan.SourceName)
		}
		if err := conversion.validate(); err != nil {
			return Preparation{}, err
		}
		id := *conversion.Workflow.DvpgSpec[0].DistributedVlanConnectionConfig.DistributedVlanConnectionId
		if dvcID != "" && id != dvcID {
			return Preparation{}, fmt.Errorf("VDN %s requires one DVC for the shared target Subnet", plan.SourceName)
		}
		dvcID = id
		mapping.PortSettings[conversion.PortGroupID] = ""
	}
	if err := p.Publisher.checkSource(ctx, mapping); err != nil {
		return Preparation{}, err
	}
	existing, err := p.Publisher.findLink(ctx, mapping)
	if err != nil {
		return Preparation{}, err
	}
	linkedSettings := mappedPortSettings(existing)
	if _, _, err := p.Publisher.stagingShare(ctx, mapping.SubnetPath); err != nil {
		return Preparation{}, err
	}
	result := Preparation{WorkflowIDs: make(map[string]string, len(plan.DVPGs))}
	for _, conversion := range plan.DVPGs {
		converted, err := p.Converter.reconcile(ctx, conversion, linkedSettings[conversion.PortGroupID])
		if converted.WorkflowID != "" {
			result.WorkflowIDs[conversion.PortGroupID] = converted.WorkflowID
		}
		if err != nil || converted.PortSettingPath == "" {
			return result, err
		}
		mapping.PortSettings[conversion.PortGroupID] = converted.PortSettingPath
	}
	link, err := p.Publisher.Reconcile(ctx, mapping)
	if err != nil || link == nil || link.GetGeneration() == 0 {
		return result, err
	}
	status, _, err := unstructured.NestedMap(link.Object, "status")
	if err != nil {
		return result, err
	}
	var observed struct {
		Conditions []metav1.Condition `json:"conditions"`
	}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(status, &observed); err != nil {
		return result, err
	}
	condition := meta.FindStatusCondition(observed.Conditions, "Ready")
	result.Ready = condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == link.GetGeneration()
	return result, nil
}
