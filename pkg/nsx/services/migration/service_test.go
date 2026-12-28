/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package migration

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	vapierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	vapidata "github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	nsxmodel "github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/utils/ptr"

	"github.com/vmware-tanzu/nsx-operator/pkg/config"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx"
)

func TestClientIsLazyAndSharedAcrossConcurrentHandlers(t *testing.T) {
	var loads, builds atomic.Int32
	want := &nsx.Client{}
	s := NewService()
	s.loadConfig = func() (*config.NSXOperatorConfig, error) { loads.Add(1); return &config.NSXOperatorConfig{}, nil }
	s.newClient = func(*config.NSXOperatorConfig) (*nsx.Client, error) { builds.Add(1); return want, nil }
	require.Zero(t, loads.Load(), "construction must not require NSX configuration")
	var wg sync.WaitGroup
	results := make(chan *nsx.Client, 12)
	errors := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); c, err := s.Client(); results <- c; errors <- err }()
	}
	wg.Wait()
	close(results)
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	for client := range results {
		require.Same(t, want, client)
	}
	require.Equal(t, int32(1), loads.Load())
	require.Equal(t, int32(1), builds.Load())
}

type workflowClientStub struct {
	delete func(string) error
	get    func(string) (*vapidata.StructValue, error)
}

func (s workflowClientStub) Delete(id string) error                       { return s.delete(id) }
func (s workflowClientStub) Get(id string) (*vapidata.StructValue, error) { return s.get(id) }
func (workflowClientStub) List(*string, *string, *int64, *bool, *string) (nsxmodel.PolicyWorkflowListResult, error) {
	return nsxmodel.PolicyWorkflowListResult{}, nil
}
func (workflowClientStub) Update(string, *vapidata.StructValue) (*vapidata.StructValue, error) {
	return nil, nil
}

func TestDeleteWorkflowIsIdempotentForRecordedMissingWorkflow(t *testing.T) {
	notFound := vapierrors.NewNotFound()
	var deleted string
	s := NewService()
	s.loadConfig = func() (*config.NSXOperatorConfig, error) { return &config.NSXOperatorConfig{}, nil }
	s.newClient = func(*config.NSXOperatorConfig) (*nsx.Client, error) {
		return &nsx.Client{WorkflowsClient: workflowClientStub{delete: func(id string) error {
			deleted = id
			return notFound
		}}}, nil
	}

	require.NoError(t, s.DeleteWorkflow(context.Background(), "workflow-1"))
	require.Equal(t, "workflow-1", deleted)
	require.ErrorContains(t, s.DeleteWorkflow(context.Background(), ""), "workflow ID is required")
}

func TestWorkflowCleanupRecognizesSDKNotFoundValue(t *testing.T) {
	notFound := *vapierrors.NewNotFound()
	s := &Service{client: &nsx.Client{WorkflowsClient: workflowClientStub{
		get:    func(string) (*vapidata.StructValue, error) { return nil, notFound },
		delete: func(string) error { return notFound },
	}}}
	exists, err := s.CheckWorkflowForCommit(context.Background(), "workflow-1")
	require.NoError(t, err)
	require.False(t, exists)
	require.NoError(t, s.DeleteWorkflow(context.Background(), "workflow-1"))
}

func TestCheckWorkflowForCommit(t *testing.T) {
	t.Run("canceled context does not initialize client", func(t *testing.T) {
		s := NewService()
		loaded := false
		s.loadConfig = func() (*config.NSXOperatorConfig, error) {
			loaded = true
			return &config.NSXOperatorConfig{}, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := s.CheckWorkflowForCommit(ctx, "workflow-1")
		require.ErrorIs(t, err, context.Canceled)
		require.False(t, loaded)
	})

	t.Run("workflow client unavailable", func(t *testing.T) {
		s := &Service{client: &nsx.Client{}}
		_, err := s.CheckWorkflowForCommit(context.Background(), "workflow-1")
		require.ErrorContains(t, err, "NSX workflow client is required")
	})

	t.Run("NSX read error is returned", func(t *testing.T) {
		wantErr := errors.New("NSX unavailable")
		s := &Service{client: &nsx.Client{WorkflowsClient: workflowClientStub{
			get: func(string) (*vapidata.StructValue, error) { return nil, wantErr },
		}}}
		_, err := s.CheckWorkflowForCommit(context.Background(), "workflow-1")
		require.ErrorIs(t, err, wantErr)
	})

	t.Run("successful conversion exists", func(t *testing.T) {
		workflow := nsxmodel.DvpgToSubnetWorkflow{
			Id:           ptr.To("workflow-1"),
			ResourceType: nsxmodel.DvpgToSubnetWorkflow__TYPE_IDENTIFIER,
			DesiredState: ptr.To(nsxmodel.DvpgToSubnetWorkflow_DESIRED_STATE_CONVERSION),
			WorkflowState: &nsxmodel.DvpgToSubnetWorkflowState{
				Status: ptr.To("SUCCESS"),
				MigrationStatus: &nsxmodel.DvpgToSubnetMigrationStatus{NsxObject: []nsxmodel.DvpgToSubnetNsxObjectMigrationStatus{{
					State: ptr.To("COMPLETED"),
				}}},
			},
		}
		value, bindingErrors := workflow.GetDataValue__()
		require.Empty(t, bindingErrors)
		structValue, ok := value.(*vapidata.StructValue)
		require.True(t, ok)
		s := &Service{client: &nsx.Client{WorkflowsClient: workflowClientStub{
			get: func(string) (*vapidata.StructValue, error) { return structValue, nil },
		}}}

		exists, err := s.CheckWorkflowForCommit(context.Background(), "workflow-1")
		require.NoError(t, err)
		require.True(t, exists)
	})
}

func TestDeleteWorkflowRetriesUnexpectedErrors(t *testing.T) {
	failure := errors.New("NSX unavailable")
	s := NewService()
	s.loadConfig = func() (*config.NSXOperatorConfig, error) { return &config.NSXOperatorConfig{}, nil }
	s.newClient = func(*config.NSXOperatorConfig) (*nsx.Client, error) {
		return &nsx.Client{WorkflowsClient: workflowClientStub{delete: func(string) error { return failure }}}, nil
	}

	require.ErrorIs(t, s.DeleteWorkflow(context.Background(), "workflow-1"), failure)
}

func TestDeleteWorkflowValidatesContextAndClient(t *testing.T) {
	t.Run("canceled context", func(t *testing.T) {
		s := NewService()
		loaded := false
		s.loadConfig = func() (*config.NSXOperatorConfig, error) {
			loaded = true
			return &config.NSXOperatorConfig{}, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		require.ErrorIs(t, s.DeleteWorkflow(ctx, "workflow-1"), context.Canceled)
		require.False(t, loaded, "canceled requests must not initialize NSX connectivity")
	})

	t.Run("workflow client unavailable", func(t *testing.T) {
		s := NewService()
		s.loadConfig = func() (*config.NSXOperatorConfig, error) { return &config.NSXOperatorConfig{}, nil }
		s.newClient = func(*config.NSXOperatorConfig) (*nsx.Client, error) { return &nsx.Client{}, nil }

		require.ErrorContains(t, s.DeleteWorkflow(context.Background(), "workflow-1"), "NSX workflow client is unavailable")
	})

	t.Run("delete succeeds", func(t *testing.T) {
		deleted := ""
		s := NewService()
		s.loadConfig = func() (*config.NSXOperatorConfig, error) { return &config.NSXOperatorConfig{}, nil }
		s.newClient = func(*config.NSXOperatorConfig) (*nsx.Client, error) {
			return &nsx.Client{WorkflowsClient: workflowClientStub{delete: func(id string) error {
				deleted = id
				return nil
			}}}, nil
		}

		require.NoError(t, s.DeleteWorkflow(context.Background(), "workflow-1"))
		require.Equal(t, "workflow-1", deleted)
	})
}

func TestFailedInitializationCanRecover(t *testing.T) {
	s := NewService()
	failure := errors.New("configuration not mounted yet")
	ready := false
	s.loadConfig = func() (*config.NSXOperatorConfig, error) {
		if !ready {
			return nil, failure
		}
		return &config.NSXOperatorConfig{}, nil
	}
	want := &nsx.Client{}
	s.newClient = func(*config.NSXOperatorConfig) (*nsx.Client, error) { return nil, nil }
	_, err := s.Client()
	require.ErrorIs(t, err, failure)
	ready = true
	_, err = s.Client()
	require.ErrorContains(t, err, "initialization failed")
	s.newClient = func(*config.NSXOperatorConfig) (*nsx.Client, error) { return want, nil }
	got, err := s.Client()
	require.NoError(t, err)
	require.Same(t, want, got)
}

func TestConstructorErrorCanRecover(t *testing.T) {
	s := NewService()
	s.loadConfig = func() (*config.NSXOperatorConfig, error) { return &config.NSXOperatorConfig{}, nil }
	failure := errors.New("constructor failed")
	s.newClient = func(*config.NSXOperatorConfig) (*nsx.Client, error) { return &nsx.Client{}, failure }
	_, err := s.Client()
	require.ErrorIs(t, err, failure)
	require.Nil(t, s.client, "a partially initialized client must not be cached")
	want := &nsx.Client{}
	s.newClient = func(*config.NSXOperatorConfig) (*nsx.Client, error) { return want, nil }
	got, err := s.Client()
	require.NoError(t, err)
	require.Same(t, want, got)
}

func TestRealConstructorRejectsMalformedEndpoint(t *testing.T) {
	s := NewService()
	cfg := config.NewNSXOpertorConfig()
	cfg.NsxApiManagers = []string{"https://[invalid"}
	cfg.Insecure = true
	s.loadConfig = func() (*config.NSXOperatorConfig, error) { return cfg, nil }
	require.NotPanics(t, func() {
		client, err := s.Client()
		require.Nil(t, client)
		require.ErrorContains(t, err, "creating NSX cluster")
	})
	require.Nil(t, s.client)
}
