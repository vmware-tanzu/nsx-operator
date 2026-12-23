/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	netapi "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestObserveVDNSubnetLink(t *testing.T) {
	subnet := "/orgs/default/projects/project/vpcs/vpc/subnets/subnet"
	mapping := LinkMapping{SubnetPath: subnet, DVPGMappings: map[string]string{"dvpg-a": subnet + "/port-settings/a", "dvpg-b": subnet + "/port-settings/b"}}
	source := &netapi.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn", UID: "source-uid"}}
	newLink := func() *netapi.VDNSubnetLink {
		return &netapi.VDNSubnetLink{
			TypeMeta:   metav1.TypeMeta{APIVersion: vdnSubnetLinkAPIVersion, Kind: vdnSubnetLinkKind},
			ObjectMeta: metav1.ObjectMeta{Name: "link", UID: "link-uid", Generation: 2, OwnerReferences: []metav1.OwnerReference{{APIVersion: vdnSubnetLinkAPIVersion, Kind: "VSphereDistributedNetwork", Name: "vdn", UID: "source-uid"}}},
			Spec:       netapi.VDNSubnetLinkSpec{SourceVDN: netapi.VSphereDistributedNetworkRef{Name: "vdn"}, SubnetPath: subnet, DVPGMappings: []netapi.VDNSubnetLinkDVPGMapping{{PortGroupID: "dvpg-a", PortSettingPath: mapping.DVPGMappings["dvpg-a"]}, {PortGroupID: "dvpg-b", PortSettingPath: mapping.DVPGMappings["dvpg-b"]}}},
			Status:     &netapi.VDNSubnetLinkStatus{Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 2}}},
		}
	}
	observe := func(link *netapi.VDNSubnetLink, vdn *netapi.VSphereDistributedNetwork) (LinkObservation, error) {
		return ObserveVDNSubnetLink(link, vdn, mapping)
	}
	got, err := observe(newLink(), source)
	require.NoError(t, err)
	require.True(t, got.Ready)
	// Typed clients may omit TypeMeta after decoding; the Go type still identifies the resource.
	withoutTypeMeta := newLink()
	withoutTypeMeta.TypeMeta = metav1.TypeMeta{}
	got, err = observe(withoutTypeMeta, source)
	require.NoError(t, err)
	require.True(t, got.Ready)
	wrongType := newLink()
	wrongType.Kind = "Other"
	_, err = observe(wrongType, source)
	require.ErrorContains(t, err, "invalid VDNSubnetLink identity")
	missingUID := newLink()
	missingUID.SetUID("")
	_, err = observe(missingUID, source)
	require.ErrorContains(t, err, "invalid VDNSubnetLink identity")
	for _, generation := range []int64{0, 1} {
		link := newLink()
		link.Status.Conditions[0].ObservedGeneration = generation
		got, err = observe(link, source)
		require.NoError(t, err)
		require.False(t, got.Ready)
	}
	link := newLink()
	link.Generation = 0
	got, err = observe(link, source)
	require.NoError(t, err)
	require.False(t, got.Ready)
	link = newLink()
	link.Status.Conditions[0].ObservedGeneration = -1
	_, err = observe(link, source)
	require.ErrorContains(t, err, "observedGeneration")
	link = newLink()
	link.Status.Conditions = append(link.Status.Conditions, link.Status.Conditions[0])
	_, err = observe(link, source)
	require.ErrorContains(t, err, "duplicate Ready")
	replacement := source.DeepCopy()
	replacement.UID = "replacement"
	_, err = observe(newLink(), replacement)
	require.ErrorContains(t, err, "owner identity")
	deletingLink := newLink()
	deletedAt := metav1.Now()
	deletingLink.SetDeletionTimestamp(&deletedAt)
	_, err = observe(deletingLink, replacement)
	require.ErrorContains(t, err, "owner identity")
	got, err = observe(deletingLink, source)
	require.NoError(t, err)
	require.False(t, got.Ready)
	deleting := source.DeepCopy()
	now := metav1.NewTime(time.Now())
	deleting.DeletionTimestamp = &now
	_, err = observe(newLink(), deleting)
	require.ErrorContains(t, err, "source VDN is deleting")
	link = newLink()
	link.Spec.DVPGMappings[1].PortSettingPath = mapping.DVPGMappings["dvpg-a"]
	_, err = observe(link, source)
	require.ErrorContains(t, err, "mapping mismatch")
	link = newLink()
	link.Spec.DVPGMappings = link.Spec.DVPGMappings[:1]
	_, err = observe(link, source)
	require.ErrorContains(t, err, "count mismatch")
	got, err = observe(nil, source)
	require.NoError(t, err)
	require.False(t, got.Ready)
	_, err = observe(newLink(), nil)
	require.ErrorContains(t, err, "source VDN is missing")
	_, err = observe(nil, nil)
	require.ErrorContains(t, err, "source VDN is missing")
}
