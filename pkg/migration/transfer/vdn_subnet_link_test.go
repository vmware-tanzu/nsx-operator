/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package transfer

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	netapi "github.com/vmware-tanzu/net-operator-api/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestObserveVDNSubnetLink(t *testing.T) {
	subnet := "/orgs/default/projects/project/vpcs/vpc/subnets/subnet"
	mapping := LinkMapping{SubnetPath: subnet, DVPGMappings: map[string]string{"dvpg-a": subnet + "/port-settings/a", "dvpg-b": subnet + "/port-settings/b"}}
	source := &netapi.VSphereDistributedNetwork{ObjectMeta: metav1.ObjectMeta{Name: "vdn", UID: "source-uid"}}
	newLink := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": vdnSubnetLinkAPIVersion, "kind": vdnSubnetLinkKind,
			"metadata": map[string]interface{}{"name": "link", "uid": "link-uid", "generation": int64(2), "ownerReferences": []interface{}{map[string]interface{}{"apiVersion": vdnSubnetLinkAPIVersion, "kind": "VSphereDistributedNetwork", "name": "vdn", "uid": "source-uid"}}},
			"spec":     map[string]interface{}{"sourceVDN": map[string]interface{}{"name": "vdn"}, "subnetPath": subnet, "dvpgMappings": []interface{}{map[string]interface{}{"portGroupID": "dvpg-a", "portSettingPath": mapping.DVPGMappings["dvpg-a"]}, map[string]interface{}{"portGroupID": "dvpg-b", "portSettingPath": mapping.DVPGMappings["dvpg-b"]}}},
			"status":   map[string]interface{}{"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True", "observedGeneration": int64(2)}}},
		}}
	}
	observe := func(link *unstructured.Unstructured, vdn *netapi.VSphereDistributedNetwork) (LinkObservation, error) {
		return ObserveVDNSubnetLink(link, vdn, mapping)
	}
	got, err := observe(newLink(), source)
	require.NoError(t, err)
	require.True(t, got.Ready)
	missingUID := newLink()
	missingUID.SetUID("")
	_, err = observe(missingUID, source)
	require.ErrorContains(t, err, "invalid VDNSubnetLink identity")
	for _, generation := range []interface{}{int64(2), float64(2), json.Number("2")} {
		link := newLink()
		link.Object["metadata"].(map[string]interface{})["generation"] = generation
		link.Object["status"].(map[string]interface{})["conditions"].([]interface{})[0].(map[string]interface{})["observedGeneration"] = generation
		got, err = observe(link, source)
		require.NoError(t, err)
		require.True(t, got.Ready)
	}
	linkWithNullGeneration := newLink()
	linkWithNullGeneration.Object["status"].(map[string]interface{})["conditions"].([]interface{})[0].(map[string]interface{})["observedGeneration"] = nil
	got, err = observe(linkWithNullGeneration, source)
	require.NoError(t, err)
	require.False(t, got.Ready)
	require.NotEmpty(t, got.Pending)
	for _, generation := range []interface{}{nil, float64(2.5), json.Number("not-a-number"), int64(0)} {
		link := newLink()
		link.Object["metadata"].(map[string]interface{})["generation"] = generation
		got, err = observe(link, source)
		require.NoError(t, err)
		require.False(t, got.Ready)
		require.NotEmpty(t, got.Pending)
	}
	for _, generation := range []interface{}{nil, int64(1), int64(0)} {
		link := newLink()
		condition := link.Object["status"].(map[string]interface{})["conditions"].([]interface{})[0].(map[string]interface{})
		if generation == nil {
			delete(condition, "observedGeneration")
		} else {
			condition["observedGeneration"] = generation
		}
		got, err = observe(link, source)
		require.NoError(t, err)
		require.False(t, got.Ready)
	}
	link := newLink()
	link.Object["status"].(map[string]interface{})["conditions"].([]interface{})[0].(map[string]interface{})["observedGeneration"] = float64(2.5)
	_, err = observe(link, source)
	require.ErrorContains(t, err, "observedGeneration")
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
	link.Object["spec"].(map[string]interface{})["dvpgMappings"].([]interface{})[1].(map[string]interface{})["portSettingPath"] = mapping.DVPGMappings["dvpg-a"]
	_, err = observe(link, source)
	require.ErrorContains(t, err, "mapping mismatch")
	link = newLink()
	link.Object["spec"].(map[string]interface{})["dvpgMappings"] = link.Object["spec"].(map[string]interface{})["dvpgMappings"].([]interface{})[:1]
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
