/*
Copyright © 2026 Broadcom, Inc. All Rights Reserved.

	SPDX-License-Identifier: Apache-2.0
*/
package transition

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	api "github.com/vmware-tanzu/nsx-operator/pkg/apis/migration/v1alpha1"
)

type workloadVerifierFunc func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)

func (f workloadVerifierFunc) VerifyWorkloadAttachments(ctx context.Context, req Request, batch *api.NamespaceNetworkTransition) (bool, string, error) {
	return f(ctx, req, batch)
}

type lbVerifierFunc func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error)

func (f lbVerifierFunc) VerifyLoadBalancerHandoff(ctx context.Context, req Request, batch *api.NamespaceNetworkTransition) (bool, string, error) {
	return f(ctx, req, batch)
}

func TestNamespaceVerificationIntegrations(t *testing.T) {
	req := prepareStageRequest()
	batch := req.Object.(*api.NamespaceNetworkTransition)
	ctx := context.Background()
	v := NamespaceVerification{}
	ready, msg, err := v.VerifyAttachmentsAndTraffic(ctx, req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Contains(t, msg, "1.4.7")
	v.Workloads = workloadVerifierFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
		return true, "", nil
	})
	ready, msg, err = v.VerifyAttachmentsAndTraffic(ctx, req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Contains(t, msg, "1.4.8")
	v.LoadBalancers = lbVerifierFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
		return false, "pending vip", nil
	})
	ready, msg, err = v.VerifyAttachmentsAndTraffic(ctx, req, batch)
	require.NoError(t, err)
	require.False(t, ready)
	require.Equal(t, "pending vip", msg)
	v.LoadBalancers = lbVerifierFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
		return false, "", errors.New("backend")
	})
	_, _, err = v.VerifyAttachmentsAndTraffic(ctx, req, batch)
	require.ErrorContains(t, err, "backend")
	v.LoadBalancers = lbVerifierFunc(func(context.Context, Request, *api.NamespaceNetworkTransition) (bool, string, error) {
		return true, "", nil
	})
	ready, _, err = v.VerifyAttachmentsAndTraffic(ctx, req, batch)
	require.NoError(t, err)
	require.True(t, ready)
}
