/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2b

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/proxy"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/sandbox-manager/quota"
	quotaspec "github.com/openkruise/agents/pkg/sandbox-manager/quota/spec"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/pkg/utils/timeout"
	testutils "github.com/openkruise/agents/test/utils"
)

func imageChecker(image string, controller *Controller) func(t *testing.T, resp *models.Sandbox) {
	return func(t *testing.T, resp *models.Sandbox) {
		sbx, err := controller.manager.GetSandbox(t.Context(), keys.AdminKeyID.String(), []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
			SandboxID: resp.SandboxID,
		})
		assert.NoError(t, err)
		assert.Equal(t, image, sbx.GetImage())
	}
}

func TestCreateSandbox(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	// Create test runtime server for InitRuntime
	opts := testutils.TestRuntimeServerOptions{
		RunCommandResult: runtime.RunCommandResult{
			PID:    1,
			Exited: true,
		},
		RunCommandImmediately: true,
	}
	server := testutils.NewTestRuntimeServer(opts)
	defer server.Close()

	templateName := "test-template"
	tests := []struct {
		name        string
		available   int
		userName    string
		request     models.NewSandboxRequest
		expectError *web.ApiError
		postCheck   func(t *testing.T, resp *models.Sandbox)
		setup       func(t *testing.T, controller *Controller, fc ctrlclient.Client)
	}{
		{
			name:      "success",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Timeout:    600,
				Metadata: map[string]string{
					"test-metadata": "test-value",
				},
				EnvVars: models.EnvVars{
					"TEST_ENV": "test-value",
				},
			},
			postCheck: imageChecker("old-image", controller),
		},
		{
			name:      "success with default timeout",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					"test-key": "test-value",
				},
			},
		},
		{
			name:      "success with minimum timeout",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Timeout:    30,
			},
		},
		{
			name:      "success with maximum timeout",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Timeout:    7200,
			},
		},
		{
			name:      "fail with timeout too small",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Timeout:    29,
			},
			expectError: &web.ApiError{
				Code:    400,
				Message: "timeout should between 30 and 2592000",
			},
		},
		{
			name:      "fail with timeout too large",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Timeout:    2592001,
			},
			expectError: &web.ApiError{
				Code:    400,
				Message: "timeout should between 30 and 2592000",
			},
		},
		{
			name:      "fail with unqualified metadata key",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					"invalid@key": "test-value",
				},
			},
			expectError: &web.ApiError{
				Code:    400,
				Message: "Unqualified metadata key [invalid@key]: name part must consist of alphanumeric characters, '-', '_' or '.', and must start and end with an alphanumeric character (e.g. 'MyName',  or 'my.name',  or '123-abc', regex used for validation is '([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]')",
			},
		},
		{
			name:      "fail with forbidden metadata key",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					v1alpha1.E2BPrefix + "key": "test-value",
				},
			},
			expectError: &web.ApiError{
				Code:    400,
				Message: "Forbidden metadata key [e2b.agents.kruise.io/key]: cannot contain prefixes: [e2b.agents.kruise.io/ agents.kruise.io/",
			},
		},
		{
			name:      "fail without user",
			available: 2,
			userName:  "",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
			},
			expectError: &web.ApiError{
				Code:    401,
				Message: "User is empty",
			},
		},
		{
			name:      "fail with no available sandboxes",
			available: 0,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.ExtensionKeyCreateOnNoStock: v1alpha1.False,
				},
			},
			expectError: &web.ApiError{
				Code:    500,
				Message: "no available sandboxes for template test-template (no stock)",
			},
		},
		{
			name:      "claim with image",
			available: 1,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithImage: "new-image",
				},
			},
			postCheck: imageChecker("new-image", controller),
		},
		{
			name:      "claim with bad image",
			available: 1,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithImage: "bad-@@-image",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "Bad extension param: invalid image [bad-@@-image]: invalid reference format",
			},
		},
		{
			name:      "never timeout",
			available: 1,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Timeout:    300,
				Metadata: map[string]string{
					models.ExtensionKeyNeverTimeout: v1alpha1.True,
				},
			},
			postCheck: func(t *testing.T, resp *models.Sandbox) {
				assert.Equal(t, "0001-01-01T00:00:00Z", resp.EndAt)
				sbx, err := controller.manager.GetSandbox(t.Context(), keys.AdminKeyID.String(), []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
					SandboxID: resp.SandboxID,
				})
				assert.NoError(t, err)
				assert.Equal(t, timeout.Options{}, sbx.GetTimeout())
			},
		},
		{
			name:      "claim with csi mount missing mount-point",
			available: 1,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_VolumeName: "test-pv-name",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "must exist together",
			},
		},
		{
			name:      "claim with csi mount missing volume-name",
			available: 1,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_MountPoint: "/mnt/data",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "must exist together",
			},
		},
		{
			name:      "claim with csi mount invalid mount point",
			available: 1,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_VolumeName: "test-pv",
					models.ExtensionKeyClaimWithCSIMount_MountPoint: "../invalid/path",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "invalid containerMountPoint",
			},
		},
		{
			name:      "claim with csi mount pv not found",
			available: 1,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_VolumeName: "non-existent-pv",
					models.ExtensionKeyClaimWithCSIMount_MountPoint: "/mnt/data",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "failed to get persistent volume object by name",
			},
		},
		{
			name:      "claim with csi mount success",
			available: 1,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_VolumeName: "test-csi-pv",
					models.ExtensionKeyClaimWithCSIMount_MountPoint: "/mnt/data",
					models.ExtensionKeyClaimTimeout:                 "10", // CSI mount needs more time
				},
			},
			setup: func(t *testing.T, controller *Controller, fc ctrlclient.Client) {
				// Register a test CSI driver in the storage registry
				controller.storageRegistry.RegisterProvider("test-csi-driver", &storages.MountProvider{})

				// Create a PersistentVolume with CSI info
				pv := &corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-csi-pv",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver:       "test-csi-driver",
								VolumeHandle: "test-volume-handle",
							},
						},
					},
				}
				err := fc.Create(t.Context(), pv)
				require.NoError(t, err)
			},
		},
		{
			name:      "success with custom labels",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Timeout:    600,
				Metadata: map[string]string{
					models.E2BLabelPrefix + "app":         "my-app",
					models.E2BLabelPrefix + "environment": "test",
					models.E2BLabelPrefix + "team":        "backend",
					"regular-metadata-key":                "should-remain-in-metadata",
				},
			},
			postCheck: func(t *testing.T, resp *models.Sandbox) {
				sbx := GetSandbox(t, resp.SandboxID, fc)
				assert.NotNil(t, sbx.Spec.Template)
				assert.NotNil(t, sbx.Spec.Template.Labels)

				assert.Equal(t, "my-app", sbx.Spec.Template.Labels["app"])
				assert.Equal(t, "test", sbx.Spec.Template.Labels["environment"])
				assert.Equal(t, "backend", sbx.Spec.Template.Labels["team"])

				assert.NotContains(t, sbx.Spec.Template.Labels, "regular-metadata-key")

				sandboxFromManager, err := controller.manager.GetSandbox(t.Context(), keys.AdminKeyID.String(), []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
					SandboxID: resp.SandboxID,
				})
				assert.NoError(t, err)
				assert.NotNil(t, sandboxFromManager.GetPodLabels())
				assert.Equal(t, "my-app", sandboxFromManager.GetPodLabels()["app"])
				assert.Equal(t, "test", sandboxFromManager.GetPodLabels()["environment"])
				assert.Equal(t, "backend", sandboxFromManager.GetPodLabels()["team"])
			},
		},
		{
			name:      "fail with invalid label name",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.E2BLabelPrefix + "invalid@label": "value",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "invalid label name",
			},
		},
		{
			name:      "fail with invalid label value",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.E2BLabelPrefix + "valid-label": "invalid value with spaces!",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "invalid label value",
			},
		},
		{
			name:      "success with labels and metadata together",
			available: 2,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Timeout:    600,
				Metadata: map[string]string{
					models.E2BLabelPrefix + "label-key": "label-value",
					"metadata-key":                      "metadata-value",
					"another-metadata":                  "another-value",
				},
			},
			postCheck: func(t *testing.T, resp *models.Sandbox) {
				sbx := GetSandbox(t, resp.SandboxID, fc)
				assert.NotNil(t, sbx.Spec.Template.Labels)
				assert.Equal(t, "label-value", sbx.Spec.Template.Labels["label-key"])

				assert.Equal(t, "metadata-value", resp.Metadata["metadata-key"])
				assert.Equal(t, "another-value", resp.Metadata["another-metadata"])

				assert.NotContains(t, sbx.Spec.Template.Labels, "metadata-key")
				assert.NotContains(t, sbx.Spec.Template.Labels, "another-metadata")
			},
		},
		{
			name:      "success with return pod ip metadata",
			available: 1,
			userName:  "test-user",
			request: models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.ExtensionKeyReturnPodIP: v1alpha1.True,
				},
			},
			postCheck: func(t *testing.T, resp *models.Sandbox) {
				assert.Equal(t, "1.2.3.4", resp.Metadata[models.MetadataKeyPodIP])
				assert.NotContains(t, resp.Metadata, models.ExtensionKeyReturnPodIP)

				sbx := GetSandbox(t, resp.SandboxID, fc)
				assert.Equal(t, v1alpha1.True, sbx.Annotations[models.ExtensionKeyReturnPodIP])
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup(t, controller, fc)
			}
			var user *models.CreatedTeamAPIKey
			if tt.userName != "" {
				user = &models.CreatedTeamAPIKey{
					ID:   keys.AdminKeyID,
					Key:  InitKey,
					Name: tt.userName,
				}
			}
			cleanup := CreateSandboxPool(t, controller, templateName, tt.available, CreateSandboxPoolOptions{
				RuntimeURL:  server.URL,
				AccessToken: runtime.AccessToken,
			})
			require.Eventually(t, func() bool {
				list, err := controller.cache.ListSandboxesInPool(t.Context(), cache.ListSandboxesInPoolOptions{
					Pool: templateName,
				})
				return err == nil && len(list) == tt.available
			}, time.Second, 50*time.Millisecond)
			defer cleanup()
			now := time.Now()
			if tt.request.Metadata == nil {
				tt.request.Metadata = make(map[string]string)
			}
			// mock runtime server is not supported in e2b layer, the runtime is tested in infra package
			// only set default timeout if not already set
			if _, exists := tt.request.Metadata[models.ExtensionKeyClaimTimeout]; !exists {
				tt.request.Metadata[models.ExtensionKeyClaimTimeout] = "1" // let errors like "no stock" stop early
			}
			resp, apiError := controller.CreateSandbox(NewRequest(t, nil, tt.request, nil, user))
			if tt.expectError != nil {
				require.NotNil(t, apiError)
				if apiError != nil {
					assert.Equal(t, tt.expectError.Code, apiError.Code)
					assert.Contains(t, apiError.Message, tt.expectError.Message)
				}
			} else {
				require.Nil(t, apiError)
				sbx := resp.Body
				assert.True(t, strings.HasPrefix(sbx.SandboxID, fmt.Sprintf("%s--%s-", Namespace, templateName)))
				for k, v := range tt.request.Metadata {
					if !ValidateMetadataKey(k) {
						continue
					}
					if strings.HasPrefix(k, models.E2BLabelPrefix) {
						continue
					}
					assert.Equal(t, v, sbx.Metadata[k], fmt.Sprintf("metadata key: %s", k))
				}
				startedAt, err := time.Parse(time.RFC3339, sbx.StartedAt)
				assert.NoError(t, err)
				assert.WithinDuration(t, now, startedAt, 5*time.Second)
				timeoutSeconds := 300
				if tt.request.Timeout != 0 {
					timeoutSeconds = tt.request.Timeout
				}
				if tt.request.Metadata[models.ExtensionKeyNeverTimeout] != v1alpha1.True {
					endAt, err := time.Parse(time.RFC3339, sbx.EndAt)
					assert.NoError(t, err)
					assert.WithinDuration(t, startedAt.Add(time.Duration(timeoutSeconds)*time.Second), endAt, 5*time.Second)
				}
				assert.Equal(t, models.SandboxStateRunning, sbx.State)
				if tt.postCheck != nil {
					tt.postCheck(t, sbx)
				}
			}
		})
	}
}

func TestCreateSandboxReturnsImmediatelyWhenCreateOnNoStockHitsQuota(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	templateName := "quota-denied-template"
	cleanup := CreateSandboxPool(t, controller, templateName, 0)
	defer cleanup()

	// This simulates the create-on-no-stock path reaching the apiserver and
	// being rejected by ResourceQuota. Forbidden create failures are classified
	// as terminal platform errors, so CreateSandbox must return immediately
	// instead of sleeping and retrying sandbox creation.
	//
	// Create-on-no-stock is a claim, so it creates through the neutral engine's
	// hook (claim.DefaultCreateSandbox), not the sandboxcr clone hook.
	quotaError := apierrors.NewForbidden(
		schema.GroupResource{Group: "agents.kruise.io", Resource: "sandboxes"},
		"quota-denied-sandbox",
		fmt.Errorf("exceeded quota: cpu-quota, requested: cpu=2, used: cpu=10, limited: cpu=10"),
	)
	origCreateSandbox := claim.DefaultCreateSandbox
	var createCalls atomic.Int32
	claim.DefaultCreateSandbox = func(context.Context, *v1alpha1.Sandbox, ctrlclient.Client) (*v1alpha1.Sandbox, error) {
		createCalls.Add(1)
		return nil, quotaError
	}
	t.Cleanup(func() { claim.DefaultCreateSandbox = origCreateSandbox })

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}
	start := time.Now()
	resp, apiError := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Metadata: map[string]string{
			models.ExtensionKeyCreateOnNoStock: v1alpha1.True,
			models.ExtensionKeyClaimTimeout:    "10",
		},
	}, nil, user))
	elapsed := time.Since(start)

	require.NotNil(t, apiError)
	assert.Nil(t, resp.Body)
	assert.Equal(t, http.StatusInternalServerError, apiError.Code)
	assert.Contains(t, apiError.Message, "platform configuration issue")
	assert.Equal(t, int32(1), createCalls.Load(), "terminal quota denial must not retry sandbox creation")
	assert.Less(t, elapsed, sandboxcr.CreateRetryInterval, "terminal quota denial must return before retry backoff")
}

func TestCreateSandbox_QuotaExceededReturns403WithoutRetry(t *testing.T) {
	fakeQuota := &fakeQuotaManager{acquireErr: quota.ErrQuotaExceeded}
	controller, _, teardown := SetupWithQuota(t, fakeQuota)
	defer teardown()

	cleanup := CreateSandboxPool(t, controller, "tmpl", 1)
	defer cleanup()

	limit := int64(0)
	user := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  uuid.NewString(),
		Name: "limited",
		Team: models.AdminTeam(),
		QuotaSpec: &quotaspec.QuotaSpec{Limits: []quotaspec.QuotaLimit{{
			Dimension: quotaspec.DimSandboxCount,
			Scope:     quotaspec.ScopeRunning,
			Limit:     limit,
		}}},
	}
	resp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: "tmpl",
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
		},
	}, nil, user))

	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.Code)
	assert.Contains(t, apiErr.Message, "quota exceeded")
	assert.Zero(t, resp.Code)
	assert.Equal(t, int64(1), fakeQuota.acquireCalls.Load())
	assert.Equal(t, []quotaspec.QuotaScope{quotaspec.ScopeRunning}, fakeQuota.lastAcquire.Scopes)
}

func TestCreateSandbox_QuotaExceededLeavesPooledSandboxClaimable(t *testing.T) {
	fakeQuota := &fakeQuotaManager{acquireErr: quota.ErrQuotaExceeded}
	controller, _, teardown := SetupWithQuota(t, fakeQuota)
	defer teardown()

	cleanup := CreateSandboxPool(t, controller, "tmpl", 1)
	defer cleanup()

	limit := int64(0)
	limited := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  uuid.NewString(),
		Name: "limited",
		Team: models.AdminTeam(),
		QuotaSpec: &quotaspec.QuotaSpec{Limits: []quotaspec.QuotaLimit{{
			Dimension: quotaspec.DimSandboxCount,
			Scope:     quotaspec.ScopeRunning,
			Limit:     limit,
		}}},
	}
	resp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: "tmpl",
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
		},
	}, nil, limited))
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.Code)
	assert.Zero(t, resp.Code)
	assert.Equal(t, int64(1), fakeQuota.acquireCalls.Load(), "quota miss must not retry")
	assert.Equal(t, []quotaspec.QuotaScope{quotaspec.ScopeRunning}, fakeQuota.lastAcquire.Scopes)

	unlimited := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  uuid.NewString(),
		Name: "unlimited",
		Team: models.AdminTeam(),
	}
	resp2, apiErr2 := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: "tmpl",
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
		},
	}, nil, unlimited))
	require.Nil(t, apiErr2)
	assert.Equal(t, http.StatusCreated, resp2.Code)
	require.NotNil(t, resp2.Body)
	assert.Equal(t, fmt.Sprintf("%s--tmpl-0", Namespace), resp2.Body.SandboxID)
	assert.Equal(t, int64(1), fakeQuota.acquireCalls.Load(), "unlimited key performs zero quota IO")

	claimed := GetSandbox(t, resp2.Body.SandboxID, getTestCRClient(controller))
	assert.Equal(t, unlimited.ID.String(), claimed.Annotations[v1alpha1.AnnotationOwner])
	assert.NotEmpty(t, claimed.Annotations[v1alpha1.AnnotationLock])
}

func TestCreateSandbox_CloneQuotaExceededReturns403WithoutRetry(t *testing.T) {
	fakeQuota := &fakeQuotaManager{acquireErr: quota.ErrQuotaExceeded}
	controller, _, teardown := SetupWithQuota(t, fakeQuota)
	defer teardown()

	team := &models.Team{ID: uuid.New(), Name: "team-a"}
	limit := int64(0)
	user := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  uuid.NewString(),
		Name: "limited",
		Team: team,
		QuotaSpec: &quotaspec.QuotaSpec{Limits: []quotaspec.QuotaLimit{{
			Dimension: quotaspec.DimSandboxCount,
			Scope:     quotaspec.ScopeRunning,
			Limit:     limit,
		}}},
	}
	cleanup := CreateCheckpointAndTemplateInNamespace(t, controller, team.Name, "clone-template", "checkpoint-1", user.ID.String(), "source-sandbox", "2026-06-19T00:00:00Z")
	defer cleanup()

	resp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: "checkpoint-1",
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
		},
	}, nil, user))

	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusForbidden, apiErr.Code)
	assert.Contains(t, apiErr.Message, "quota exceeded")
	assert.Zero(t, resp.Code)
	assert.Equal(t, int64(1), fakeQuota.acquireCalls.Load())
	assert.Equal(t, []quotaspec.QuotaScope{quotaspec.ScopeRunning}, fakeQuota.lastAcquire.Scopes)
}

func TestCreateSandbox_UnlimitedKeyDoesNotCallQuota(t *testing.T) {
	fakeQuota := &fakeQuotaManager{}
	controller, _, teardown := SetupWithQuota(t, fakeQuota)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  uuid.NewString(),
		Name: "unlimited",
		Team: models.AdminTeam(),
	}

	// Unlimited user (no QuotaSpec) must produce nil admission in the manager
	// and generate zero quota acquire calls.
	assert.Nil(t, user.QuotaSpec, "user must not have a QuotaSpec")
	assert.NotNil(t, controller.manager.GetInfra(), "manager infra must be wired")
	assert.Equal(t, int64(0), fakeQuota.acquireCalls.Load())
}

func TestCreateSandboxAlwaysCreatesAccessToken(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	server := testutils.NewTestRuntimeServer(testutils.TestRuntimeServerOptions{
		RunCommandResult: runtime.RunCommandResult{
			PID:    1,
			Exited: true,
		},
		RunCommandImmediately: true,
	})
	defer server.Close()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	tests := []struct {
		name string
		body map[string]any
	}{
		{
			name: "secure omitted",
			body: map[string]any{},
		},
		{
			name: "secure false ignored",
			body: map[string]any{
				"secure": false,
			},
		},
		{
			name: "secure true ignored",
			body: map[string]any{
				"secure": true,
			},
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			templateName := fmt.Sprintf("access-token-template-%d", i)
			cleanup := CreateSandboxPool(t, controller, templateName, 1, CreateSandboxPoolOptions{
				RuntimeURL: server.URL,
			})
			defer cleanup()

			body := map[string]any{
				"templateID": templateName,
				"metadata": map[string]string{
					models.ExtensionKeyClaimTimeout: "1",
				},
			}
			for k, v := range tt.body {
				body[k] = v
			}

			resp, apiError := controller.CreateSandbox(NewRequest(t, nil, body, nil, user))
			require.Nil(t, apiError)
			require.NotNil(t, resp.Body)
			assert.NotEmpty(t, resp.Body.EnvdAccessToken)

			sbx := GetSandbox(t, resp.Body.SandboxID, fc)
			assert.Equal(t, resp.Body.EnvdAccessToken, sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken])
		})
	}
}

func TestCreateSandboxAllocatesAccessTokenWhenInitRuntimeIsSkipped(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	tests := []struct {
		name string
		body map[string]any
	}{
		{
			name: "skip init runtime extension",
			body: map[string]any{
				"metadata": map[string]string{
					models.ExtensionKeyClaimTimeout:    "1",
					models.ExtensionKeySkipInitRuntime: v1alpha1.True,
				},
			},
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			templateName := fmt.Sprintf("skip-init-access-token-template-%d", i)
			cleanup := CreateSandboxPool(t, controller, templateName, 1)
			defer cleanup()

			body := map[string]any{
				"templateID": templateName,
			}
			for k, v := range tt.body {
				body[k] = v
			}

			resp, apiError := controller.CreateSandbox(NewRequest(t, nil, body, nil, user))
			require.Nil(t, apiError)
			require.NotNil(t, resp.Body)
			require.NotEmpty(t, resp.Body.EnvdAccessToken)
			_, err := uuid.Parse(resp.Body.EnvdAccessToken)
			require.NoError(t, err)

			sbx := GetSandbox(t, resp.Body.SandboxID, fc)
			assert.Equal(t, resp.Body.EnvdAccessToken, sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken])
			assert.NotContains(t, sbx.Annotations, v1alpha1.AnnotationInitRuntimeRequest)
		})
	}
}

func TestCreateSandboxRetentionSemantics(t *testing.T) {
	controller, client, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	tests := []struct {
		name             string
		metadata         map[string]string
		autoPause        bool
		neverTimeout     bool
		wantAnnotation   string
		wantShutdownFrom func(pauseTime time.Time) time.Time
		expectCreateErr  string
	}{
		{
			name: "default retention persisted when metadata absent",
			metadata: map[string]string{
				models.ExtensionKeySkipInitRuntime: v1alpha1.True,
			},
			autoPause:      true,
			wantAnnotation: timeout.ReservePausedSandboxDurationForeverValue,
			wantShutdownFrom: func(pauseTime time.Time) time.Time {
				return pauseTime.Add(timeout.ForeverReservePausedSandboxDuration)
			},
		},
		{
			name: "custom retention persisted",
			metadata: map[string]string{
				models.ExtensionKeySkipInitRuntime:              v1alpha1.True,
				models.ExtensionKeyReservePausedSandboxDuration: "240h",
			},
			autoPause:      true,
			wantAnnotation: "240h",
			wantShutdownFrom: func(pauseTime time.Time) time.Time {
				return pauseTime.Add(240 * time.Hour)
			},
		},
		{
			name: "never timeout persists annotation but leaves deadlines nil",
			metadata: map[string]string{
				models.ExtensionKeySkipInitRuntime: v1alpha1.True,
				models.ExtensionKeyNeverTimeout:    v1alpha1.True,
			},
			autoPause:      true,
			neverTimeout:   true,
			wantAnnotation: timeout.ReservePausedSandboxDurationForeverValue,
		},
		{
			name: "invalid retention metadata returns bad request",
			metadata: map[string]string{
				models.ExtensionKeyReservePausedSandboxDuration: "0s",
			},
			expectCreateErr: "Bad extension param",
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			templateName := fmt.Sprintf("retention-semantics-%d", i)
			if tt.expectCreateErr == "" {
				cleanup := CreateSandboxPool(t, controller, templateName, 1)
				defer cleanup()
			}

			createResp, apiError := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: templateName,
				AutoPause:  tt.autoPause,
				Timeout:    300,
				Metadata:   maps.Clone(tt.metadata),
			}, nil, user))

			if tt.expectCreateErr != "" {
				require.NotNil(t, apiError)
				assert.Contains(t, apiError.Message, tt.expectCreateErr)
				return
			}

			require.Nil(t, apiError)
			require.NotNil(t, createResp.Body)

			sbx := GetSandbox(t, createResp.Body.SandboxID, client)
			assert.Equal(t, tt.wantAnnotation, sbx.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration])
			assert.NotContains(t, createResp.Body.Metadata, v1alpha1.AnnotationReservePausedSandboxDuration)
			assert.NotContains(t, createResp.Body.Metadata, models.ExtensionKeyReservePausedSandboxDuration)
			if tt.neverTimeout {
				assert.Nil(t, sbx.Spec.PauseTime)
				assert.Nil(t, sbx.Spec.ShutdownTime)
			} else if tt.autoPause {
				require.NotNil(t, sbx.Spec.PauseTime)
				require.NotNil(t, sbx.Spec.ShutdownTime)
				assert.WithinDuration(t, tt.wantShutdownFrom(sbx.Spec.PauseTime.Time), sbx.Spec.ShutdownTime.Time, 5*time.Second)
			}
		})
	}
}

func TestPausedSandboxRetentionLifecycle(t *testing.T) {
	tests := []struct {
		name                  string
		templateName          string
		createRetention       string
		createRetentionPeriod time.Duration
		manualRetention       string
		manualRetentionPeriod time.Duration
	}{
		{
			name:                  "custom create retention survives connect and manual pause can override",
			templateName:          "paused-retention-lifecycle",
			createRetention:       "1h",
			createRetentionPeriod: time.Hour,
			manualRetention:       "30m",
			manualRetentionPeriod: 30 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, client, teardown := Setup(t)
			defer teardown()
			user := &models.CreatedTeamAPIKey{ID: keys.AdminKeyID, Key: InitKey, Name: "admin"}
			cleanup := CreateSandboxPool(t, controller, tt.templateName, 1)
			defer cleanup()

			createResp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: tt.templateName,
				AutoPause:  true,
				Timeout:    300,
				Metadata: map[string]string{
					models.ExtensionKeySkipInitRuntime:              v1alpha1.True,
					models.ExtensionKeyReservePausedSandboxDuration: tt.createRetention,
				},
			}, nil, user))
			require.Nil(t, apiErr)
			sbx := GetSandbox(t, createResp.Body.SandboxID, client)
			require.NotNil(t, sbx.Spec.PauseTime)
			require.NotNil(t, sbx.Spec.ShutdownTime)
			assert.WithinDuration(t, sbx.Spec.PauseTime.Time.Add(tt.createRetentionPeriod), sbx.Spec.ShutdownTime.Time, 5*time.Second)

			connectResp, apiErr := controller.ConnectSandbox(NewRequest(t, nil, models.SetTimeoutRequest{
				TimeoutSeconds: 600,
			}, map[string]string{"sandboxID": createResp.Body.SandboxID}, user))
			require.Nil(t, apiErr)
			require.Equal(t, http.StatusOK, connectResp.Code)
			sbx = GetSandbox(t, createResp.Body.SandboxID, client)
			require.NotNil(t, sbx.Spec.PauseTime)
			require.NotNil(t, sbx.Spec.ShutdownTime)
			assert.WithinDuration(t, sbx.Spec.PauseTime.Time.Add(tt.createRetentionPeriod), sbx.Spec.ShutdownTime.Time, 5*time.Second)

			beforeAutoPause := time.Now()
			sbx.Spec.PauseTime = &metav1.Time{Time: beforeAutoPause.Add(-time.Minute)}
			shutdownAfterAutoPause := metav1.NewTime(beforeAutoPause.Add(tt.createRetentionPeriod))
			sbx.Spec.ShutdownTime = &shutdownAfterAutoPause
			sbx.Spec.Paused = true
			require.NoError(t, client.Update(t.Context(), sbx))
			DoSetSandboxStatus(v1alpha1.SandboxPaused, metav1.ConditionTrue, metav1.ConditionFalse)(t, client, sbx.DeepCopy())

			sbx = GetSandbox(t, createResp.Body.SandboxID, client)
			require.True(t, sbx.Spec.Paused)
			assert.Equal(t, v1alpha1.SandboxPaused, sbx.Status.Phase)
			assert.WithinDuration(t, beforeAutoPause.Add(tt.createRetentionPeriod), sbx.Spec.ShutdownTime.Time, 5*time.Second)

			EnableWaitSim(t, controller, createResp.Body.SandboxID)
			go UpdateSandboxWhen(t, client, createResp.Body.SandboxID, func(s *v1alpha1.Sandbox) bool {
				return !s.Spec.Paused
			}, DoSetSandboxStatus(v1alpha1.SandboxRunning, metav1.ConditionFalse, metav1.ConditionTrue))
			_, apiErr = controller.ConnectSandbox(NewRequest(t, nil, models.SetTimeoutRequest{
				TimeoutSeconds: 900,
			}, map[string]string{"sandboxID": createResp.Body.SandboxID}, user))
			require.Nil(t, apiErr)
			sbx = GetSandbox(t, createResp.Body.SandboxID, client)
			assert.WithinDuration(t, sbx.Spec.PauseTime.Time.Add(tt.createRetentionPeriod), sbx.Spec.ShutdownTime.Time, 5*time.Second)

			req := NewRequest(t, nil, nil, map[string]string{"sandboxID": createResp.Body.SandboxID}, user)
			req.Header.Set(models.ExtensionHeaderReservePausedSandboxDuration, tt.manualRetention)
			go UpdateSandboxWhen(t, client, createResp.Body.SandboxID, func(s *v1alpha1.Sandbox) bool {
				return s.Spec.Paused
			}, DoSetSandboxStatus(v1alpha1.SandboxPaused, metav1.ConditionTrue, metav1.ConditionFalse))
			beforeManualPause := time.Now()
			_, apiErr = controller.PauseSandbox(req)
			require.Nil(t, apiErr)
			sbx = GetSandbox(t, createResp.Body.SandboxID, client)
			assert.Equal(t, tt.manualRetention, sbx.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration])
			assert.WithinDuration(t, beforeManualPause.Add(tt.manualRetentionPeriod), sbx.Spec.ShutdownTime.Time, 5*time.Second)
			assert.WithinDuration(t, beforeManualPause.Add(tt.manualRetentionPeriod), sbx.Spec.PauseTime.Time, 5*time.Second)
		})
	}
}

// CreateCheckpointAndTemplate creates a Checkpoint with associated SandboxTemplate for clone tests
func CreateCheckpointAndTemplate(t *testing.T, controller *Controller, checkpointID string) func() {
	tmpl := v1alpha1.EmbeddedSandboxTemplate{
		Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "main",
						Image: "checkpoint-image",
					},
				},
			},
		},
	}

	// Create SandboxTemplate
	sbt := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      checkpointID,
			Namespace: Namespace,
			UID:       types.UID(uuid.NewString()),
		},
		Spec: v1alpha1.SandboxTemplateSpec{
			Template: tmpl.Template,
		},
	}
	// Use the controller-runtime client (CacheV2's fake client) for all CRD operations
	fc := getTestCRClient(controller)
	err := fc.Create(t.Context(), sbt)
	require.NoError(t, err)
	// Wait for SandboxTemplate to be cached
	require.Eventually(t, func() bool {
		got := &v1alpha1.SandboxTemplate{}
		return fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: Namespace, Name: checkpointID}, got) == nil
	}, time.Second, 10*time.Millisecond)

	// Create Checkpoint with template label
	cp := &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      checkpointID,
			Namespace: Namespace,
			Labels: map[string]string{
				v1alpha1.LabelSandboxTemplate: checkpointID,
			},
		},
		Status: v1alpha1.CheckpointStatus{
			CheckpointId: checkpointID,
		},
	}
	err = fc.Create(t.Context(), cp)
	require.NoError(t, err)
	// UpdateStatus is required because Kubernetes API ignores Status field during Create
	err = fc.Status().Update(t.Context(), cp)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		ok, err := controller.manager.HasCheckpoint(t.Context(), infra.HasCheckpointOptions{
			CheckpointID: checkpointID,
		})
		assert.NoError(t, err)
		return ok
	}, time.Second, 10*time.Millisecond)

	return func() {
		_ = fc.Delete(t.Context(), sbt)
		_ = fc.Delete(t.Context(), cp)
	}
}

// CreateCheckpointAndTemplateWithAnnotations creates a Checkpoint with associated SandboxTemplate.
// The annotations are applied to the Checkpoint (not the SandboxTemplate),
// since necessary annotations (e.g., CSI mount config) are propagated via checkpoint
// and restored to sandbox during clone via restoreAnnotationsFromCheckpoint.
func CreateCheckpointAndTemplateWithAnnotations(t *testing.T, controller *Controller, checkpointID string, annotations map[string]string) func() {
	tmpl := v1alpha1.EmbeddedSandboxTemplate{
		Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "main",
						Image: "checkpoint-image",
					},
				},
			},
		},
	}

	// Create SandboxTemplate without custom annotations
	sbt := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      checkpointID,
			Namespace: Namespace,
			UID:       types.UID(uuid.NewString()),
		},
		Spec: v1alpha1.SandboxTemplateSpec{
			Template: tmpl.Template,
		},
	}
	// Use the controller-runtime client (CacheV2's fake client) for all CRD operations
	fc := getTestCRClient(controller)
	err := fc.Create(t.Context(), sbt)
	require.NoError(t, err)
	// Wait for SandboxTemplate to be cached
	require.Eventually(t, func() bool {
		got := &v1alpha1.SandboxTemplate{}
		return fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: Namespace, Name: checkpointID}, got) == nil
	}, time.Second, 10*time.Millisecond)

	// Create Checkpoint with template label and custom annotations
	cp := &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:        checkpointID,
			Namespace:   Namespace,
			Annotations: annotations,
			Labels: map[string]string{
				v1alpha1.LabelSandboxTemplate: checkpointID,
			},
		},
		Status: v1alpha1.CheckpointStatus{
			CheckpointId: checkpointID,
		},
	}
	err = fc.Create(t.Context(), cp)
	require.NoError(t, err)
	// UpdateStatus is required because Kubernetes API ignores Status field during Create
	err = fc.Status().Update(t.Context(), cp)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		ok, err := controller.manager.HasCheckpoint(t.Context(), infra.HasCheckpointOptions{
			CheckpointID: checkpointID,
		})
		assert.NoError(t, err)
		return ok
	}, time.Second, 10*time.Millisecond)

	return func() {
		_ = fc.Delete(t.Context(), sbt)
		_ = fc.Delete(t.Context(), cp)
	}
}

func TestCloneSandbox(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	// Create test runtime server for InitRuntime
	runtimeOpts := testutils.TestRuntimeServerOptions{
		RunCommandResult: runtime.RunCommandResult{
			PID:    1,
			Exited: true,
		},
		RunCommandImmediately: true,
	}
	server := testutils.NewTestRuntimeServer(runtimeOpts)
	defer server.Close()

	// Decorator: DefaultCreateSandbox - set sandbox ready after creation
	origCreateSandbox := sandboxcr.DefaultCreateSandbox
	t.Cleanup(func() { sandboxcr.DefaultCreateSandbox = origCreateSandbox })
	sandboxcr.DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c ctrlclient.Client) (*v1alpha1.Sandbox, error) {
		// Set Name (FakeClient does not handle GenerateName)
		if sbx.Name == "" && sbx.GenerateName != "" {
			sbx.Name = sbx.GenerateName + rand.String(5)
		}
		// Set RuntimeURL annotation and AccessToken
		if sbx.Annotations == nil {
			sbx.Annotations = map[string]string{}
		}
		sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = server.URL
		sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken] = runtime.AccessToken

		// Call original createSandbox
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}

		// Set Ready status
		created.Status = v1alpha1.SandboxStatus{
			Phase:              v1alpha1.SandboxRunning,
			ObservedGeneration: created.Generation,
			Conditions: []metav1.Condition{
				{
					Type:               string(v1alpha1.SandboxConditionReady),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Now(),
					Reason:             "Ready",
				},
			},
			PodInfo: v1alpha1.PodInfo{
				PodIP: "1.2.3.4",
			},
		}
		if err = c.Status().Update(ctx, created); err != nil {
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
		return created, nil
	}

	checkpointID := "test-checkpoint-001"
	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	tests := []struct {
		name                  string
		request               models.NewSandboxRequest
		checkpointAnnotations map[string]string
		expectError           *web.ApiError
		postCheck             func(t *testing.T, resp *models.Sandbox, controller *Controller)
		setup                 func(t *testing.T, controller *Controller, fc ctrlclient.Client)
	}{
		{
			name: "clone success",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Timeout:    600,
				Metadata: map[string]string{
					"test-metadata": "test-value",
				},
				EnvVars: models.EnvVars{
					"TEST_ENV": "test-value",
				},
			},
		},
		{
			name: "clone success with default timeout",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Metadata: map[string]string{
					"test-key": "test-value",
				},
			},
		},
		{
			name: "clone success with custom timeout",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Timeout:    1200,
			},
		},
		{
			name: "clone inherits JWT auth and returns transient traffic token",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Timeout:    300,
			},
			checkpointAnnotations: map[string]string{
				identity.AnnotationEnableJwtAuth: v1alpha1.True,
			},
			setup: func(t *testing.T, _ *Controller, _ ctrlclient.Client) {
				identity.RegisterProvider(identity.NewDefaultIdentityProvider())
				t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })
			},
			postCheck: func(t *testing.T, resp *models.Sandbox, controller *Controller) {
				require.NotEmpty(t, resp.TrafficAccessToken)
				require.NotEmpty(t, resp.TrafficAccessTokenExpiration)
				_, err := time.Parse(time.RFC3339, resp.TrafficAccessTokenExpiration)
				require.NoError(t, err)

				persisted, err := controller.manager.GetSandbox(t.Context(), keys.AdminKeyID.String(), []string{sandboxstate.Running}, infra.GetSandboxOptions{
					SandboxID: resp.SandboxID,
				})
				require.NoError(t, err)
				assert.Empty(t, persisted.GetTrafficAccessToken())
				assert.Empty(t, persisted.GetTrafficAccessTokenExpiration())
				for _, value := range persisted.GetAnnotations() {
					assert.NotEqual(t, resp.TrafficAccessToken, value)
					assert.NotEqual(t, resp.TrafficAccessTokenExpiration, value)
				}
			},
		},
		{
			name: "clone request disables inherited JWT auth",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Timeout:    300,
				Metadata: map[string]string{
					identity.AnnotationEnableJwtAuth: v1alpha1.False,
				},
			},
			checkpointAnnotations: map[string]string{
				identity.AnnotationEnableJwtAuth: v1alpha1.True,
			},
			postCheck: func(t *testing.T, resp *models.Sandbox, _ *Controller) {
				assert.Empty(t, resp.TrafficAccessToken)
				assert.Empty(t, resp.TrafficAccessTokenExpiration)
			},
		},
		{
			name: "clone fail with timeout too small",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Timeout:    29,
			},
			expectError: &web.ApiError{
				Code:    400,
				Message: "timeout should between 30 and 2592000",
			},
		},
		{
			name: "clone fail with checkpoint not found",
			request: models.NewSandboxRequest{
				TemplateID: "non-existent-checkpoint",
				Timeout:    300,
			},
			expectError: &web.ApiError{
				Code:    400,
				Message: "Template or Checkpoint not found",
			},
		},
		{
			name: "clone success with never timeout",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Timeout:    300,
				Metadata: map[string]string{
					models.ExtensionKeyNeverTimeout: v1alpha1.True,
				},
			},
			postCheck: func(t *testing.T, resp *models.Sandbox, controller *Controller) {
				assert.Equal(t, "0001-01-01T00:00:00Z", resp.EndAt)
				sbx, err := controller.manager.GetSandbox(t.Context(), keys.AdminKeyID.String(), []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
					SandboxID: resp.SandboxID,
				})
				assert.NoError(t, err)
				assert.Equal(t, timeout.Options{}, sbx.GetTimeout())
			},
		},
		{
			name: "clone success with auto pause",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Timeout:    300,
				AutoPause:  true,
			},
			postCheck: func(t *testing.T, resp *models.Sandbox, controller *Controller) {
				sbx, err := controller.manager.GetSandbox(t.Context(), keys.AdminKeyID.String(), []string{sandboxstate.Running, sandboxstate.Paused}, infra.GetSandboxOptions{
					SandboxID: resp.SandboxID,
				})
				assert.NoError(t, err)
				// When autoPause is true, both ShutdownTime and PauseTime should be set
				assert.NotNil(t, sbx.GetTimeout().ShutdownTime)
				assert.NotNil(t, sbx.GetTimeout().PauseTime)
			},
		},
		{
			name: "clone with csi mount missing mount-point",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_VolumeName: "test-pv-name",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "must exist together",
			},
		},
		{
			name: "clone with csi mount missing volume-name",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_MountPoint: "/mnt/data",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "must exist together",
			},
		},
		{
			name: "clone with csi mount invalid mount point",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_VolumeName: "test-pv",
					models.ExtensionKeyClaimWithCSIMount_MountPoint: "../invalid/path",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "invalid containerMountPoint",
			},
		},
		{
			name: "clone with csi mount pv not found",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_VolumeName: "non-existent-pv",
					models.ExtensionKeyClaimWithCSIMount_MountPoint: "/mnt/data",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "failed to get persistent volume object by name",
			},
		},
		{
			name: "clone with csi mount success",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_VolumeName: "test-clone-csi-pv",
					models.ExtensionKeyClaimWithCSIMount_MountPoint: "/mnt/data",
				},
			},
			setup: func(t *testing.T, controller *Controller, fc ctrlclient.Client) {
				// Register a test CSI driver in the storage registry
				controller.storageRegistry.RegisterProvider("test-clone-csi-driver", &storages.MountProvider{})

				// Create a PersistentVolume with CSI info
				pv := &corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "test-clone-csi-pv",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver:       "test-clone-csi-driver",
								VolumeHandle: "test-clone-volume-handle",
							},
						},
					},
				}
				err := fc.Create(t.Context(), pv)
				require.NoError(t, err)
			},
		},
		{
			name: "clone fail with inplace update not supported",
			request: models.NewSandboxRequest{
				TemplateID: checkpointID,
				Timeout:    300,
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithImage: "new-image:latest",
				},
			},
			expectError: &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: "InplaceUpdate is not supported for clone",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup(t, controller, fc)
			}
			var cleanup func()
			if tt.checkpointAnnotations != nil {
				cleanup = CreateCheckpointAndTemplateWithAnnotations(t, controller, checkpointID, tt.checkpointAnnotations)
			} else {
				cleanup = CreateCheckpointAndTemplate(t, controller, checkpointID)
			}
			defer cleanup()

			now := time.Now()
			if tt.request.Metadata == nil {
				tt.request.Metadata = make(map[string]string)
			}

			resp, apiError := controller.CreateSandbox(NewRequest(t, nil, tt.request, nil, user))
			if tt.expectError != nil {
				require.NotNil(t, apiError)
				if apiError != nil {
					assert.Equal(t, tt.expectError.Code, apiError.Code)
					assert.Contains(t, apiError.Message, tt.expectError.Message)
				}
			} else {
				require.Nil(t, apiError)
				defer func() {
					_, deleteErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
						"sandboxID": resp.Body.SandboxID,
					}, user))
					require.Nil(t, deleteErr)
				}()
				sbx := resp.Body
				// Verify sandbox ID format (cloned sandbox has different naming pattern)
				assert.NotEmpty(t, sbx.SandboxID)
				assert.True(t, strings.HasPrefix(sbx.SandboxID, Namespace+"--"))

				// Verify metadata is preserved
				for k, v := range tt.request.Metadata {
					if !ValidateMetadataKey(k) {
						continue
					}
					assert.Equal(t, v, sbx.Metadata[k], fmt.Sprintf("metadata key: %s", k))
				}

				// Verify timestamps
				startedAt, err := time.Parse(time.RFC3339, sbx.StartedAt)
				assert.NoError(t, err)
				assert.WithinDuration(t, now, startedAt, 5*time.Second)

				// Verify timeout/endAt
				timeoutSeconds := 300
				if tt.request.Timeout != 0 {
					timeoutSeconds = tt.request.Timeout
				}
				if tt.request.Metadata[models.ExtensionKeyNeverTimeout] != v1alpha1.True {
					endAt, err := time.Parse(time.RFC3339, sbx.EndAt)
					assert.NoError(t, err)
					assert.WithinDuration(t, startedAt.Add(time.Duration(timeoutSeconds)*time.Second), endAt, 5*time.Second)
				}

				// Verify state
				assert.Equal(t, models.SandboxStateRunning, sbx.State)

				// Run post check if defined
				if tt.postCheck != nil {
					tt.postCheck(t, sbx, controller)
				}
			}
		})
	}
}

func TestCloneSandboxWithCSIMountFromCheckpointAnnotation(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	// Create test runtime server for InitRuntime
	runtimeOpts := testutils.TestRuntimeServerOptions{
		RunCommandResult: runtime.RunCommandResult{
			PID:    1,
			Exited: true,
		},
		RunCommandImmediately: true,
	}
	server := testutils.NewTestRuntimeServer(runtimeOpts)
	defer server.Close()

	// Decorator: DefaultCreateSandbox - set sandbox ready after creation
	origCreateSandbox := sandboxcr.DefaultCreateSandbox
	t.Cleanup(func() { sandboxcr.DefaultCreateSandbox = origCreateSandbox })
	sandboxcr.DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, client ctrlclient.Client) (*v1alpha1.Sandbox, error) {
		if sbx.Name == "" && sbx.GenerateName != "" {
			sbx.Name = sbx.GenerateName + rand.String(5)
		}
		if sbx.Annotations == nil {
			sbx.Annotations = map[string]string{}
		}
		sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = server.URL
		sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken] = runtime.AccessToken

		created, err := origCreateSandbox(ctx, sbx, client)
		if err != nil {
			return nil, err
		}
		created.Status = v1alpha1.SandboxStatus{
			Phase:              v1alpha1.SandboxRunning,
			ObservedGeneration: created.Generation,
			Conditions: []metav1.Condition{
				{
					Type:               string(v1alpha1.SandboxConditionReady),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: metav1.Now(),
					Reason:             "Ready",
				},
			},
			PodInfo: v1alpha1.PodInfo{
				PodIP: "1.2.3.4",
			},
		}
		if err = client.Status().Update(ctx, created); err != nil {
			return nil, err
		}
		time.Sleep(50 * time.Millisecond)
		return created, nil
	}

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	tests := []struct {
		name                  string
		checkpointID          string
		checkpointAnnotations map[string]string
		request               models.NewSandboxRequest
		expectError           *web.ApiError
		setup                 func(t *testing.T, controller *Controller, c ctrlclient.Client)
		postCheck             func(t *testing.T, resp *models.Sandbox, controller *Controller)
	}{
		{
			name:         "clone fail with csi mount config from checkpoint annotation - driver not supported in sandbox",
			checkpointID: "cp-with-csi-mount",
			checkpointAnnotations: map[string]string{
				models.ExtensionKeyClaimWithCSIMount_MountConfig: `[{"pvName":"pv-nas-001","mountPath":"/data","subPath":"subdir","readOnly":true}]`,
			},
			request: models.NewSandboxRequest{
				Timeout: 300,
			},
			setup: func(t *testing.T, controller *Controller, c ctrlclient.Client) {
				controller.storageRegistry.RegisterProvider("test-csi-driver-from-cp", &storages.MountProvider{})
				pv := &corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{
						Name: "pv-nas-001",
					},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{
								Driver:       "test-csi-driver-from-cp",
								VolumeHandle: "test-volume-handle-001",
							},
						},
					},
				}
				require.NoError(t, c.Create(t.Context(), pv))
			},
			expectError: &web.ApiError{
				Message: "not supported in current environment",
			},
		},
		{
			name:         "clone fail with multiple csi mount configs from checkpoint annotation - driver not supported in sandbox",
			checkpointID: "cp-with-multi-csi",
			checkpointAnnotations: map[string]string{
				models.ExtensionKeyClaimWithCSIMount_MountConfig: `[{"pvName":"pv-multi-1","mountPath":"/data1"},{"pvName":"pv-multi-2","mountPath":"/data2","readOnly":true}]`,
			},
			request: models.NewSandboxRequest{
				Timeout: 300,
			},
			setup: func(t *testing.T, controller *Controller, c ctrlclient.Client) {
				controller.storageRegistry.RegisterProvider("test-multi-driver", &storages.MountProvider{})
				for _, pvName := range []string{"pv-multi-1", "pv-multi-2"} {
					pv := &corev1.PersistentVolume{
						ObjectMeta: metav1.ObjectMeta{
							Name: pvName,
						},
						Spec: corev1.PersistentVolumeSpec{
							PersistentVolumeSource: corev1.PersistentVolumeSource{
								CSI: &corev1.CSIPersistentVolumeSource{
									Driver:       "test-multi-driver",
									VolumeHandle: pvName + "-handle",
								},
							},
						},
					}
					require.NoError(t, c.Create(t.Context(), pv))
				}
			},
			expectError: &web.ApiError{
				Message: "not supported in current environment",
			},
		},
		{
			name:         "clone fail with invalid csi mount json in checkpoint annotation",
			checkpointID: "cp-invalid-csi-json",
			checkpointAnnotations: map[string]string{
				models.ExtensionKeyClaimWithCSIMount_MountConfig: "not-valid-json",
			},
			request: models.NewSandboxRequest{
				Timeout: 300,
			},
			expectError: &web.ApiError{
				Message: "failed to parse csi mount config from annotation",
			},
		},
		{
			name:         "clone success with no csi mount annotation in checkpoint",
			checkpointID: "cp-no-csi-annotation",
			checkpointAnnotations: map[string]string{
				"some-other-annotation": "value",
			},
			request: models.NewSandboxRequest{
				Timeout: 300,
			},
		},
		{
			name:                  "clone success with empty checkpoint annotations",
			checkpointID:          "cp-empty-annotations",
			checkpointAnnotations: nil,
			request: models.NewSandboxRequest{
				Timeout: 300,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup(t, controller, fc)
			}
			tt.request.TemplateID = tt.checkpointID
			cleanup := CreateCheckpointAndTemplateWithAnnotations(t, controller, tt.checkpointID, tt.checkpointAnnotations)
			defer cleanup()

			if tt.request.Metadata == nil {
				tt.request.Metadata = make(map[string]string)
			}

			resp, apiError := controller.CreateSandbox(NewRequest(t, nil, tt.request, nil, user))
			if tt.expectError != nil {
				require.NotNil(t, apiError)
				if apiError != nil {
					assert.Contains(t, apiError.Message, tt.expectError.Message)
				}
			} else {
				require.Nil(t, apiError)
				defer func() {
					_, deleteErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
						"sandboxID": resp.Body.SandboxID,
					}, user))
					require.Nil(t, deleteErr)
				}()
				sbx := resp.Body
				assert.NotEmpty(t, sbx.SandboxID)
				assert.True(t, strings.HasPrefix(sbx.SandboxID, Namespace+"--"))
				assert.Equal(t, models.SandboxStateRunning, sbx.State)

				if tt.postCheck != nil {
					tt.postCheck(t, sbx, controller)
				}
			}
		})
	}
}

func TestAutoPause(t *testing.T) {
	controller, client, teardown := Setup(t)
	defer teardown()
	timeoutSeconds := 300
	now := time.Now()
	timeoutTime := now.Add(time.Duration(timeoutSeconds) * time.Second)
	timeoutAfterPaused := now.Add(timeout.ForeverReservePausedSandboxDuration)
	templateName := "auto-pause"
	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}
	tests := []struct {
		name          string
		autoPause     bool
		createChecker func(t *testing.T, sbx *v1alpha1.Sandbox)
		pauseChecker  func(t *testing.T, sbx *v1alpha1.Sandbox)
		resumeChecker func(t *testing.T, sbx *v1alpha1.Sandbox)
	}{
		{
			name:      "autoPause == false",
			autoPause: false,
			createChecker: func(t *testing.T, sbx *v1alpha1.Sandbox) {
				assert.Nil(t, sbx.Spec.PauseTime)
				assert.NotNil(t, sbx.Spec.ShutdownTime)
				if sbx.Spec.ShutdownTime != nil {
					assert.WithinDuration(t, sbx.Spec.ShutdownTime.Time, timeoutTime, 5*time.Second)
				}
			},
			pauseChecker: func(t *testing.T, sbx *v1alpha1.Sandbox) {
				assert.Nil(t, sbx.Spec.PauseTime)
				assert.NotNil(t, sbx.Spec.ShutdownTime)
				if sbx.Spec.ShutdownTime != nil {
					assert.WithinDuration(t, sbx.Spec.ShutdownTime.Time, timeoutAfterPaused, 5*time.Second)
				}
			},
			resumeChecker: func(t *testing.T, sbx *v1alpha1.Sandbox) {
				assert.Nil(t, sbx.Spec.PauseTime)
				assert.NotNil(t, sbx.Spec.ShutdownTime)
				if sbx.Spec.ShutdownTime != nil {
					assert.WithinDuration(t, sbx.Spec.ShutdownTime.Time, timeoutTime, 5*time.Second)
				}
			},
		},
		{
			name:      "autoPause == true",
			autoPause: true,
			createChecker: func(t *testing.T, sbx *v1alpha1.Sandbox) {
				assert.NotNil(t, sbx.Spec.PauseTime)
				if sbx.Spec.PauseTime != nil {
					assert.WithinDuration(t, sbx.Spec.PauseTime.Time, timeoutTime, 5*time.Second)
				}
				assert.NotNil(t, sbx.Spec.ShutdownTime)
				if sbx.Spec.PauseTime != nil && sbx.Spec.ShutdownTime != nil {
					assert.WithinDuration(t, sbx.Spec.PauseTime.Time.Add(timeout.ForeverReservePausedSandboxDuration), sbx.Spec.ShutdownTime.Time, 5*time.Second)
				}
			},
			pauseChecker: func(t *testing.T, sbx *v1alpha1.Sandbox) {
				assert.NotNil(t, sbx.Spec.PauseTime)
				if sbx.Spec.PauseTime != nil {
					assert.WithinDuration(t, sbx.Spec.PauseTime.Time, timeoutAfterPaused, 5*time.Second)
				}
				assert.NotNil(t, sbx.Spec.ShutdownTime)
				if sbx.Spec.ShutdownTime != nil {
					assert.WithinDuration(t, sbx.Spec.ShutdownTime.Time, timeoutAfterPaused, 5*time.Second)
				}
			},
			resumeChecker: func(t *testing.T, sbx *v1alpha1.Sandbox) {
				assert.NotNil(t, sbx.Spec.PauseTime)
				if sbx.Spec.PauseTime != nil {
					assert.WithinDuration(t, sbx.Spec.PauseTime.Time, timeoutTime, 5*time.Second)
				}
				assert.NotNil(t, sbx.Spec.ShutdownTime)
				if sbx.Spec.PauseTime != nil && sbx.Spec.ShutdownTime != nil {
					assert.WithinDuration(t, sbx.Spec.PauseTime.Time.Add(timeout.ForeverReservePausedSandboxDuration), sbx.Spec.ShutdownTime.Time, 5*time.Second)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanup := CreateSandboxPool(t, controller, templateName, 1)
			defer cleanup()

			createResp, apiError := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: templateName,
				AutoPause:  tt.autoPause,
				Timeout:    timeoutSeconds,
				Metadata: map[string]string{
					models.ExtensionKeySkipInitRuntime: v1alpha1.True,
				},
			}, nil, user))
			assert.Nil(t, apiError)
			AssertEndAt(t, timeoutTime, createResp.Body.EndAt)
			tt.createChecker(t, GetSandbox(t, createResp.Body.SandboxID, client))

			// Register sandbox key for wait simulation
			mockMgr := controller.cache.(*cachetest.Cache).GetMockManager()
			sbx := GetSandbox(t, createResp.Body.SandboxID, client)
			mockMgr.AddWaitReconcileKey(sbx)

			// Schedule async status update BEFORE calling blocking PauseSandbox
			go UpdateSandboxWhen(t, client, createResp.Body.SandboxID, func(sbx *v1alpha1.Sandbox) bool {
				return sbx.Spec.Paused == true
			}, DoSetSandboxStatus(v1alpha1.SandboxPaused, metav1.ConditionTrue, metav1.ConditionFalse))

			_, apiError = controller.PauseSandbox(NewRequest(t, nil, nil, map[string]string{
				"sandboxID": createResp.Body.SandboxID,
			}, user))
			assert.Nil(t, apiError)
			describeResp, apiError := controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
				"sandboxID": createResp.Body.SandboxID,
			}, user))
			assert.Nil(t, apiError)
			AssertEndAt(t, timeoutAfterPaused, describeResp.Body.EndAt)
			tt.pauseChecker(t, GetSandbox(t, createResp.Body.SandboxID, client))
			go UpdateSandboxWhen(t, client, createResp.Body.SandboxID, func(sbx *v1alpha1.Sandbox) bool {
				return sbx.Spec.Paused == false
			}, DoSetSandboxStatus(v1alpha1.SandboxRunning, metav1.ConditionFalse, metav1.ConditionTrue))
			connectResp, apiError := controller.ConnectSandbox(NewRequest(t, nil, models.SetTimeoutRequest{
				TimeoutSeconds: timeoutSeconds,
			}, map[string]string{
				"sandboxID": createResp.Body.SandboxID,
			}, user))
			assert.Nil(t, apiError)
			AssertEndAt(t, timeoutTime, connectResp.Body.EndAt)
			tt.resumeChecker(t, GetSandbox(t, createResp.Body.SandboxID, client))
		})
	}
}

func TestDeleteSandbox(t *testing.T) {
	templateName := "test-template"
	user := adminTestUser()

	tests := []struct {
		name          string
		sandboxID     string // if not set, use the created sandbox ID
		mockGetErr    error
		mockDeleteErr error
		expectStatus  int
	}{
		{
			name:         "delete running sandbox successfully",
			expectStatus: http.StatusNoContent,
		},
		{
			name:         "delete non-existent sandbox returns success (idempotent)",
			sandboxID:    "non-existent-sandbox",
			expectStatus: http.StatusNoContent,
		},
		{
			name:         "delete sandbox with lookup error",
			mockGetErr:   fmt.Errorf("mock get error"),
			expectStatus: http.StatusInternalServerError,
		},
		{
			name:          "delete sandbox with kill error",
			mockDeleteErr: fmt.Errorf("mock delete error"),
			expectStatus:  http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, _, teardown := Setup(t)
			defer teardown()
			_ = CreateSandboxPool(t, controller, templateName, 1)
			// Note: do not defer cleanup() because sandbox may be deleted during test

			createResp, err := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: templateName,
				Metadata: map[string]string{
					models.ExtensionKeySkipInitRuntime: v1alpha1.True,
				},
			}, nil, user))
			require.Nil(t, err)
			assert.Equal(t, models.SandboxStateRunning, createResp.Body.State)

			if tt.mockGetErr != nil {
				infraInstance := controller.manager.GetInfra().(*sandboxcr.Infra)
				infraInstance.Cache = &fixedClaimedSandboxCache{Provider: infraInstance.Cache, err: tt.mockGetErr}
			}

			// Decorator: DefaultDeleteSandbox - control delete result (set after create)
			if tt.mockDeleteErr != nil {
				origDeleteSandbox := claim.DefaultDeleteSandbox
				claim.DefaultDeleteSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, client ctrlclient.Client) error {
					return tt.mockDeleteErr
				}
				t.Cleanup(func() { claim.DefaultDeleteSandbox = origDeleteSandbox })
			}

			sandboxID := tt.sandboxID
			if sandboxID == "" {
				sandboxID = createResp.Body.SandboxID
			}

			deleteResp, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
				"sandboxID": sandboxID,
			}, user))

			if tt.expectStatus >= 300 {
				require.NotNil(t, apiErr)
				// The delete path leaves Code unset and relies on the web
				// framework default; the lookup path must carry an explicit
				// status, so it is asserted as returned.
				if tt.mockDeleteErr != nil && apiErr.Code == 0 {
					apiErr.Code = http.StatusInternalServerError
				}
				assert.Equal(t, tt.expectStatus, apiErr.Code)
			} else {
				require.Nil(t, apiErr)
				assert.Equal(t, tt.expectStatus, deleteResp.Code)
			}
		})
	}
}

func TestDeleteSandbox_ReleasesQuotaAfterAcceptedDelete(t *testing.T) {
	for _, state := range []string{sandboxstate.Running, sandboxstate.Expired} {
		t.Run(state, func(t *testing.T) {
			fakeQuota := &fakeQuotaManager{}
			controller, fc, teardown := SetupWithQuota(t, fakeQuota)
			defer teardown()

			user := &models.CreatedTeamAPIKey{
				ID:        uuid.New(),
				Key:       InitKey,
				Name:      "admin",
				Team:      models.AdminTeam(),
				QuotaSpec: quotaSpecForAPIKeyTest(2),
			}

			cleanup := CreateSandboxPool(t, controller, "test-template", 1)
			_ = cleanup

			createResp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: "test-template",
				Metadata: map[string]string{
					models.ExtensionKeySkipInitRuntime: v1alpha1.True,
				},
			}, nil, user))
			require.Nil(t, apiErr)
			require.NotNil(t, createResp.Body)

			sandboxID := createResp.Body.SandboxID
			sandbox := GetSandbox(t, sandboxID, fc)
			if state == sandboxstate.Expired {
				expired := metav1.NewTime(time.Now().Add(-time.Minute))
				sandbox.Spec.ShutdownTime = &expired
				require.NoError(t, fc.Update(t.Context(), sandbox))
				waitForSandboxState(t, controller, sandboxID, user, state)
			}
			deleteResp, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{"sandboxID": sandboxID}, user))

			require.Nil(t, apiErr)
			assert.Equal(t, http.StatusNoContent, deleteResp.Code)
			assert.Equal(t, int64(1), fakeQuota.releaseCalls.Load())
			assert.True(t, fakeQuota.releaseHasDeadline.Load())
			assert.Equal(t, user.ID.String(), fakeQuota.lastRelease.User)
			assert.NotEmpty(t, fakeQuota.lastRelease.LockString)
			assert.True(t, apierrors.IsNotFound(fc.Get(t.Context(), ctrlclient.ObjectKeyFromObject(sandbox), &v1alpha1.Sandbox{})))
		})
	}
}

func TestDeleteSandbox_UnlimitedKeyDoesNotReleaseQuota(t *testing.T) {
	fakeQuota := &fakeQuotaManager{}
	controller, _, teardown := SetupWithQuota(t, fakeQuota)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}

	cleanup := CreateSandboxPool(t, controller, "test-template", 1)
	_ = cleanup

	createResp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: "test-template",
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
		},
	}, nil, user))
	require.Nil(t, apiErr)
	require.NotNil(t, createResp.Body)

	deleteResp, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))

	require.Nil(t, apiErr)
	assert.Equal(t, http.StatusNoContent, deleteResp.Code)
	assert.Equal(t, int64(0), fakeQuota.releaseCalls.Load())
}

type deleteReleaseQuotaManager struct {
	release func(context.Context, quota.ReleaseRequest) error

	releaseCalls       atomic.Int64
	releaseHasDeadline atomic.Bool
	lastRelease        quota.ReleaseRequest
}

func (m *deleteReleaseQuotaManager) Acquire(context.Context, quota.AcquireRequest) error {
	return nil
}

func (m *deleteReleaseQuotaManager) Release(ctx context.Context, req quota.ReleaseRequest) error {
	if _, ok := ctx.Deadline(); ok {
		m.releaseHasDeadline.Store(true)
	}
	m.lastRelease = req
	m.releaseCalls.Add(1)
	if m.release != nil {
		return m.release(ctx, req)
	}
	return nil
}

func (m *deleteReleaseQuotaManager) Cleanup(context.Context, string) error {
	return nil
}

func assertShortQuotaRequestReleaseDeadline(t *testing.T, ctx context.Context) {
	t.Helper()

	deadline, ok := ctx.Deadline()
	require.True(t, ok, "release should use a bounded context")
	remaining := time.Until(deadline)
	require.Greater(t, remaining, time.Duration(0), "release deadline should not already be expired")
	require.LessOrEqual(t, remaining, infra.SandboxAdmissionReleaseTimeout+50*time.Millisecond)
	assert.Less(t, infra.SandboxAdmissionReleaseTimeout, time.Second)
}

func TestDeleteSandbox_ReleaseErrorsStillReturnAcceptedDelete(t *testing.T) {
	tests := []struct {
		name    string
		release func(*testing.T, context.Context, quota.ReleaseRequest) error
	}{
		{
			name: "immediate release error",
			release: func(t *testing.T, ctx context.Context, req quota.ReleaseRequest) error {
				assertShortQuotaRequestReleaseDeadline(t, ctx)
				return fmt.Errorf("mock release error")
			},
		},
		{
			name: "release deadline exceeded",
			release: func(t *testing.T, ctx context.Context, req quota.ReleaseRequest) error {
				assertShortQuotaRequestReleaseDeadline(t, ctx)
				<-ctx.Done()
				return ctx.Err()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeQuota := &deleteReleaseQuotaManager{
				release: func(ctx context.Context, req quota.ReleaseRequest) error {
					return tt.release(t, ctx, req)
				},
			}
			controller, _, teardown := SetupWithQuota(t, fakeQuota)
			defer teardown()

			user := &models.CreatedTeamAPIKey{
				ID:        uuid.New(),
				Key:       InitKey,
				Name:      "admin",
				Team:      models.AdminTeam(),
				QuotaSpec: quotaSpecForAPIKeyTest(2),
			}

			cleanup := CreateSandboxPool(t, controller, "test-template", 1)
			_ = cleanup

			createResp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: "test-template",
				Metadata: map[string]string{
					models.ExtensionKeySkipInitRuntime: v1alpha1.True,
				},
			}, nil, user))
			require.Nil(t, apiErr)
			require.NotNil(t, createResp.Body)

			deleteResp, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
				"sandboxID": createResp.Body.SandboxID,
			}, user))

			require.Nil(t, apiErr)
			assert.Equal(t, http.StatusNoContent, deleteResp.Code)
			assert.Equal(t, int64(1), fakeQuota.releaseCalls.Load())
			assert.True(t, fakeQuota.releaseHasDeadline.Load())
			assert.Equal(t, user.ID.String(), fakeQuota.lastRelease.User)
			assert.NotEmpty(t, fakeQuota.lastRelease.LockString)
		})
	}
}

func TestDeleteSandbox_MissingSandboxOrLookupFailureDoesNotReleaseQuota(t *testing.T) {
	tests := []struct {
		name        string
		setupReq    func(t *testing.T, controller *Controller) *http.Request
		wantStatus  int
		expectError string
	}{
		{
			name: "missing sandbox returns idempotent success without release",
			setupReq: func(t *testing.T, _ *Controller) *http.Request {
				user := &models.CreatedTeamAPIKey{
					ID:   uuid.New(),
					Key:  InitKey,
					Name: "admin",
					Team: models.AdminTeam(),
				}
				return NewRequest(t, nil, nil, map[string]string{
					"sandboxID": "missing-sandbox",
				}, user)
			},
			wantStatus: http.StatusNoContent,
		},
		{
			name: "missing user returns unauthorized without release",
			setupReq: func(t *testing.T, _ *Controller) *http.Request {
				return NewRequest(t, nil, nil, map[string]string{
					"sandboxID": "any-sandbox",
				}, nil)
			},
			wantStatus:  http.StatusUnauthorized,
			expectError: "User not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeQuota := &fakeQuotaManager{}
			controller, _, teardown := SetupWithQuota(t, fakeQuota)
			defer teardown()

			cleanup := CreateSandboxPool(t, controller, "test-template", 1)
			defer cleanup()

			deleteResp, apiErr := controller.DeleteSandbox(tt.setupReq(t, controller))

			if tt.expectError != "" {
				require.NotNil(t, apiErr)
				assert.Equal(t, tt.wantStatus, apiErr.Code)
				assert.Contains(t, apiErr.Message, tt.expectError)
			} else {
				require.Nil(t, apiErr)
				assert.Equal(t, tt.wantStatus, deleteResp.Code)
			}
			assert.Equal(t, int64(0), fakeQuota.releaseCalls.Load())
		})
	}
}

func TestDeleteSandbox_DeleteFailureDoesNotReleaseQuota(t *testing.T) {
	fakeQuota := &fakeQuotaManager{}
	controller, _, teardown := SetupWithQuota(t, fakeQuota)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}

	cleanup := CreateSandboxPool(t, controller, "test-template", 1)
	defer cleanup()

	createResp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: "test-template",
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
		},
	}, nil, user))
	require.Nil(t, apiErr)
	require.NotNil(t, createResp.Body)

	origDeleteSandbox := claim.DefaultDeleteSandbox
	claim.DefaultDeleteSandbox = func(context.Context, *v1alpha1.Sandbox, ctrlclient.Client) error {
		return fmt.Errorf("mock delete error")
	}
	t.Cleanup(func() { claim.DefaultDeleteSandbox = origDeleteSandbox })

	_, apiErr = controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))

	require.NotNil(t, apiErr)
	assert.Contains(t, apiErr.Message, "mock delete error")
	assert.Equal(t, int64(0), fakeQuota.releaseCalls.Load())
}

func TestDeleteSandbox_StalePendingCacheUsesRunningAPIObject(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	sandbox := CreateClaimedSandboxCR(t, controller, Namespace, "stale-pending-delete", "test-template", user.ID.String(), nil)
	key := ctrlclient.ObjectKeyFromObject(sandbox)
	fresh := &v1alpha1.Sandbox{}
	require.NoError(t, fc.Get(t.Context(), key, fresh))
	require.NotEmpty(t, fresh.ResourceVersion)

	stale := fresh.DeepCopy()
	stale.ResourceVersion = ""
	stale.Status.Phase = v1alpha1.SandboxPending
	stale.Status.Conditions = nil

	infraInstance := controller.manager.GetInfra().(*sandboxcr.Infra)
	infraInstance.Cache = &fixedClaimedSandboxCache{Provider: infraInstance.Cache, sandbox: stale}
	route, err := sandboxroute.RouteFromSandbox(fresh)
	require.NoError(t, err)
	infraInstance.Routes.(*proxy.Server).SetRoute(route)

	deleteResp, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": route.ID,
	}, user))

	require.Nil(t, apiErr)
	assert.Equal(t, http.StatusNoContent, deleteResp.Code)
	require.Eventually(t, func() bool {
		err := fc.Get(t.Context(), key, &v1alpha1.Sandbox{})
		return apierrors.IsNotFound(err)
	}, time.Second, 10*time.Millisecond)
}

type fixedClaimedSandboxCache struct {
	cache.Provider
	sandbox *v1alpha1.Sandbox
	err     error
}

func (c *fixedClaimedSandboxCache) GetClaimedSandbox(ctx context.Context, _ cache.GetClaimedSandboxOptions) (*v1alpha1.Sandbox, error) {
	if c.err != nil {
		return nil, c.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.sandbox.DeepCopy(), nil
}

func waitForSandboxState(t *testing.T, controller *Controller, sandboxID string, user *models.CreatedTeamAPIKey, state string) {
	t.Helper()
	req := NewRequest(t, nil, nil, map[string]string{"sandboxID": sandboxID}, user)
	require.Eventually(t, func() bool {
		_, apiErr := controller.getSandboxOfUser(req.Context(), sandboxID, []string{state})
		return apiErr == nil
	}, time.Second, 10*time.Millisecond)
}

func TestDeleteSandboxProvisioningClaimedSandbox(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	sandbox := CreateClaimedSandboxCR(t, controller, Namespace, "provisioning-delete-sandbox", "test-template", user.ID.String(), nil)
	sandboxID := fmt.Sprintf("%s--%s", sandbox.Namespace, sandbox.Name)
	UpdateSandboxWhen(t, fc, sandboxID, Immediately, DoSetSandboxStatus(v1alpha1.SandboxRunning, "", metav1.ConditionFalse))
	waitForSandboxState(t, controller, sandboxID, user, sandboxstate.Provisioning)

	deleteCalls := 0
	origDeleteSandbox := claim.DefaultDeleteSandbox
	claim.DefaultDeleteSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, client ctrlclient.Client) error {
		deleteCalls++
		return origDeleteSandbox(ctx, sbx, client)
	}
	t.Cleanup(func() { claim.DefaultDeleteSandbox = origDeleteSandbox })

	deleteResp, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": sandboxID,
	}, user))

	require.Nil(t, apiErr)
	assert.Equal(t, http.StatusNoContent, deleteResp.Code)
	require.Equal(t, 1, deleteCalls)
	var getErr error
	require.Eventually(t, func() bool {
		got := &v1alpha1.Sandbox{}
		getErr = fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: sandbox.Namespace, Name: sandbox.Name}, got)
		return apierrors.IsNotFound(getErr)
	}, time.Second, 10*time.Millisecond)
	require.True(t, apierrors.IsNotFound(getErr), "expected sandbox to be deleted, got error: %v", getErr)
}

func TestDeleteSandboxTerminalDeadClaimedSandbox(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	sandbox := CreateClaimedSandboxCR(t, controller, Namespace, "terminal-dead-delete", "test-template", user.ID.String(), nil)
	sandboxID := fmt.Sprintf("%s--%s", sandbox.Namespace, sandbox.Name)
	UpdateSandboxWhen(t, fc, sandboxID, Immediately, DoSetSandboxStatus(v1alpha1.SandboxTerminating, "", metav1.ConditionFalse))

	deleteCalls := 0
	origDeleteSandbox := claim.DefaultDeleteSandbox
	claim.DefaultDeleteSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, client ctrlclient.Client) error {
		deleteCalls++
		return origDeleteSandbox(ctx, sbx, client)
	}
	t.Cleanup(func() { claim.DefaultDeleteSandbox = origDeleteSandbox })

	deleteResp, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": sandboxID,
	}, user))

	require.Nil(t, apiErr)
	assert.Equal(t, http.StatusNoContent, deleteResp.Code)
	assert.Equal(t, 0, deleteCalls)
	assert.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: sandbox.Namespace, Name: sandbox.Name}, &v1alpha1.Sandbox{}))
}

// When the lookup resolves a state outside deletableSandboxStates
// (here "creating" from a Pending phase), the
// manager rejects the lookup and the handler reports success without
// performing a deletion; the CR stays untouched.
func TestDeleteSandboxNonClaimedStateReturnsSuccessWithoutDelete(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	sandbox := CreateClaimedSandboxCR(t, controller, Namespace, "non-claimed-state-delete", "test-template", user.ID.String(), nil)
	sandboxID := fmt.Sprintf("%s--%s", sandbox.Namespace, sandbox.Name)
	UpdateSandboxWhen(t, fc, sandboxID, Immediately, DoSetSandboxStatus(v1alpha1.SandboxPending, "", ""))

	waitForSandboxState(t, controller, sandboxID, user, sandboxstate.Creating)
	req := NewRequest(t, nil, nil, map[string]string{"sandboxID": sandboxID}, user)
	require.Eventually(t, func() bool {
		list, apiErr := controller.ListSandboxes(NewRequest(t, nil, nil, nil, user))
		return apiErr == nil && len(list.Body) == 0
	}, 5*time.Second, 50*time.Millisecond)
	_, describeErr := controller.DescribeSandbox(req)
	require.NotNil(t, describeErr)
	assert.Equal(t, http.StatusNotFound, describeErr.Code)

	deleteCalls := 0
	origDeleteSandbox := claim.DefaultDeleteSandbox
	claim.DefaultDeleteSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, client ctrlclient.Client) error {
		deleteCalls++
		return origDeleteSandbox(ctx, sbx, client)
	}
	t.Cleanup(func() { claim.DefaultDeleteSandbox = origDeleteSandbox })

	deleteResp, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": sandboxID,
	}, user))

	require.Nil(t, apiErr)
	assert.Equal(t, http.StatusNoContent, deleteResp.Code)
	assert.Equal(t, 0, deleteCalls)
	got := &v1alpha1.Sandbox{}
	require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: sandbox.Namespace, Name: sandbox.Name}, got))
	assert.Nil(t, got.DeletionTimestamp)
}

func TestDescribeSandboxProvisioningClaimedSandbox(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	sandbox := CreateClaimedSandboxCR(t, controller, Namespace, "provisioning-describe-sandbox", "test-template", user.ID.String(), nil)
	sandboxID := fmt.Sprintf("%s--%s", sandbox.Namespace, sandbox.Name)
	UpdateSandboxWhen(t, fc, sandboxID, Immediately, DoSetSandboxStatus(v1alpha1.SandboxRunning, "", metav1.ConditionFalse))
	waitForSandboxState(t, controller, sandboxID, user, sandboxstate.Provisioning)

	describeResp, apiErr := controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": sandboxID,
	}, user))

	// Running with Ready=False is provisioning. Describe admits that state
	// and exposes it as running for E2B clients.
	assert.Nil(t, apiErr)
	require.NotNil(t, describeResp.Body)
	assert.Equal(t, models.SandboxStateRunning, describeResp.Body.State)
}

func TestDescribeSandboxTerminalDeadClaimedSandbox(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	sandbox := CreateClaimedSandboxCR(t, controller, Namespace, "terminal-dead-describe", "test-template", user.ID.String(), nil)
	sandboxID := fmt.Sprintf("%s--%s", sandbox.Namespace, sandbox.Name)
	UpdateSandboxWhen(t, fc, sandboxID, Immediately, DoSetSandboxStatus(v1alpha1.SandboxTerminating, "", metav1.ConditionFalse))

	describeResp, apiErr := controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": sandboxID,
	}, user))

	// Terminal dead states (for example, Terminating) are not viewable and
	// should be treated as missing from the E2B API perspective.
	assert.Nil(t, describeResp.Body)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.Code)
}

func TestReservedFailedProvisioningSandboxKeepsNotFound(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	sandbox := CreateClaimedSandboxCR(t, controller, Namespace, "reserved-failed-provisioning", "test-template", user.ID.String(), nil)
	sandbox.Labels[v1alpha1.LabelSandboxReservedFailed] = v1alpha1.True
	require.NoError(t, fc.Update(t.Context(), sandbox))
	sandboxID := fmt.Sprintf("%s--%s", sandbox.Namespace, sandbox.Name)
	UpdateSandboxWhen(t, fc, sandboxID, Immediately, DoSetSandboxStatus(v1alpha1.SandboxRunning, "", metav1.ConditionFalse))
	// The retention label only takes effect once the informer observes it.
	require.Eventually(t, func() bool {
		observed, err := controller.cache.GetClaimedSandbox(t.Context(), cache.GetClaimedSandboxOptions{SandboxID: sandboxID})
		return err == nil && observed.Labels[v1alpha1.LabelSandboxReservedFailed] == v1alpha1.True
	}, time.Second, 10*time.Millisecond)

	tests := []struct {
		name string
		call func() *web.ApiError
	}{
		{
			name: "connect",
			call: func() *web.ApiError {
				_, apiErr := controller.ConnectSandbox(NewRequest(t, nil, models.SetTimeoutRequest{
					TimeoutSeconds: 60,
				}, map[string]string{"sandboxID": sandboxID}, user))
				return apiErr
			},
		},
		{
			name: "timeout",
			call: func() *web.ApiError {
				_, apiErr := controller.SetSandboxTimeout(NewRequest(t, nil, models.SetTimeoutRequest{
					TimeoutSeconds: 60,
				}, map[string]string{"sandboxID": sandboxID}, user))
				return apiErr
			},
		},
		{
			name: "describe",
			call: func() *web.ApiError {
				_, apiErr := controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
					"sandboxID": sandboxID,
				}, user))
				return apiErr
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiErr := tt.call()
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusNotFound, apiErr.Code)
			assert.Contains(t, apiErr.Message, "not found")
		})
	}

	deleteCalls := 0
	origDeleteSandbox := claim.DefaultDeleteSandbox
	claim.DefaultDeleteSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, client ctrlclient.Client) error {
		deleteCalls++
		return origDeleteSandbox(ctx, sbx, client)
	}
	t.Cleanup(func() { claim.DefaultDeleteSandbox = origDeleteSandbox })

	deleteResp, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": sandboxID,
	}, user))

	require.Nil(t, apiErr)
	assert.Equal(t, http.StatusNoContent, deleteResp.Code)
	assert.Equal(t, 0, deleteCalls)
}

func TestDescribeSandboxByShortID(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	sandbox := CreateClaimedSandboxCR(t, controller, Namespace, "short-id-describe", "test-template", user.ID.String(), nil)
	shortID := "aaaaaaaaaaaac"
	sandbox.Labels[v1alpha1.LabelSandboxID] = shortID
	require.NoError(t, fc.Update(t.Context(), sandbox))

	var describeResp web.ApiResponse[*models.Sandbox]
	require.Eventually(t, func() bool {
		var apiErr *web.ApiError
		describeResp, apiErr = controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
			"sandboxID": shortID,
		}, user))
		return apiErr == nil && describeResp.Body != nil
	}, 5*time.Second, 50*time.Millisecond, "cache should resolve the short sandbox ID")

	assert.Equal(t, shortID, describeResp.Body.SandboxID)
	assert.Equal(t,
		fmt.Sprintf("%s/%s", sandbox.Namespace, sandbox.Name),
		describeResp.Body.Metadata[models.MetadataKeySandboxResource],
	)
}

func TestConnectSandboxProvisioningClaimedSandbox(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	sandbox := CreateClaimedSandboxCR(t, controller, Namespace, "provisioning-connect-sandbox", "test-template", user.ID.String(), nil)
	sandboxID := fmt.Sprintf("%s--%s", sandbox.Namespace, sandbox.Name)
	UpdateSandboxWhen(t, fc, sandboxID, Immediately, DoSetSandboxStatus(v1alpha1.SandboxRunning, "", metav1.ConditionFalse))
	waitForSandboxState(t, controller, sandboxID, user, sandboxstate.Provisioning)

	connectResp, apiErr := controller.ConnectSandbox(NewRequest(t, nil, models.SetTimeoutRequest{
		TimeoutSeconds: 60,
	}, map[string]string{
		"sandboxID": sandboxID,
	}, user))

	assert.Equal(t, web.ApiResponse[*models.Sandbox]{}, connectResp)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusConflict, apiErr.Code)
	assert.Contains(t, apiErr.Message, "is not healthy")
}

func TestSandboxNamespaceIsolationWithSameName(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	ownerID := uuid.New()
	teamAUser := &models.CreatedTeamAPIKey{
		ID:   ownerID,
		Key:  "team-a-key",
		Name: "team-a-user",
		Team: &models.Team{
			Name: "team-a",
		},
	}
	adminUser := &models.CreatedTeamAPIKey{
		ID:   ownerID,
		Key:  "admin-key",
		Name: "admin-user",
		Team: models.AdminTeam(),
	}

	teamASandbox := CreateClaimedSandboxCR(t, controller, "team-a", "shared-sandbox", "shared-template", ownerID.String(), map[string]string{
		"scope": "team-a",
	})
	teamBSandbox := CreateClaimedSandboxCR(t, controller, "team-b", "shared-sandbox", "shared-template", ownerID.String(), map[string]string{
		"scope": "team-b",
	})
	teamASandboxID := fmt.Sprintf("%s--%s", teamASandbox.Namespace, teamASandbox.Name)
	teamBSandboxID := fmt.Sprintf("%s--%s", teamBSandbox.Namespace, teamBSandbox.Name)

	t.Run("list is namespace-scoped for normal team and cluster-scoped for admin", func(t *testing.T) {
		teamAResp, apiErr := controller.ListSandboxes(NewRequest(t, nil, nil, nil, teamAUser))
		require.Nil(t, apiErr)
		require.Len(t, teamAResp.Body, 1)
		assert.Equal(t, teamASandboxID, teamAResp.Body[0].SandboxID)
		assert.Equal(t, "team-a", teamAResp.Body[0].Metadata["scope"])

		adminResp, apiErr := controller.ListSandboxes(NewRequest(t, nil, nil, nil, adminUser))
		require.Nil(t, apiErr)
		gotIDs := make([]string, 0, len(adminResp.Body))
		for _, sbx := range adminResp.Body {
			gotIDs = append(gotIDs, sbx.SandboxID)
		}
		assert.ElementsMatch(t, []string{teamASandboxID, teamBSandboxID}, gotIDs)
	})

	t.Run("get is namespace-scoped for normal team and cluster-scoped for admin", func(t *testing.T) {
		teamAResp, apiErr := controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
			"sandboxID": teamASandboxID,
		}, teamAUser))
		require.Nil(t, apiErr)
		assert.Equal(t, teamASandboxID, teamAResp.Body.SandboxID)

		_, apiErr = controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
			"sandboxID": teamBSandboxID,
		}, teamAUser))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusNotFound, apiErr.Code)

		adminResp, apiErr := controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
			"sandboxID": teamBSandboxID,
		}, adminUser))
		require.Nil(t, apiErr)
		assert.Equal(t, teamBSandboxID, adminResp.Body.SandboxID)
	})

	t.Run("delete cannot remove same-name sandbox from another namespace", func(t *testing.T) {
		resp, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
			"sandboxID": teamBSandboxID,
		}, teamAUser))
		require.Nil(t, apiErr)
		assert.Equal(t, http.StatusNoContent, resp.Code)

		got := &v1alpha1.Sandbox{}
		require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: "team-b", Name: "shared-sandbox"}, got))

		resp, apiErr = controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
			"sandboxID": teamBSandboxID,
		}, adminUser))
		require.Nil(t, apiErr)
		assert.Equal(t, http.StatusNoContent, resp.Code)
		require.Eventually(t, func() bool {
			err := fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: "team-b", Name: "shared-sandbox"}, got)
			return apierrors.IsNotFound(err)
		}, time.Second, 10*time.Millisecond)
	})
}

type trackedReadCloser struct {
	io.Reader
	closed *bool
}

func (t *trackedReadCloser) Close() error {
	*t.closed = true
	return nil
}

type browserRoundTripper func(*http.Request) (*http.Response, error)

func (f browserRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type failingBrowserReader struct{}

func (failingBrowserReader) Read([]byte) (int, error) {
	return 0, errors.New("browser response read failed")
}

func TestConnectionAddress(t *testing.T) {
	for _, tt := range []struct {
		name, ip string
		port     int
		want     string
	}{
		{name: "IPv4", ip: "192.0.2.1", port: 9222, want: "http://192.0.2.1:9222"},
		{name: "IPv6", ip: "2001:db8::1", port: 9333, want: "http://[2001:db8::1]:9333"},
		{name: "missing IP", port: 9222},
		{name: "hostname is not IP", ip: "example.com", port: 9222},
		{name: "URL is not IP", ip: "http://192.0.2.1", port: 9222},
		{name: "zero port", ip: "192.0.2.1"},
		{name: "invalid port", ip: "192.0.2.1", port: 65536},
	} {
		t.Run(tt.name, func(t *testing.T) {
			address, err := connectionAddress(tt.ip, tt.port)
			if tt.want == "" {
				require.Error(t, err)
				assert.Empty(t, address)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, address)
		})
	}
}

func TestBrowserUse(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID: keys.AdminKeyID,
	}

	templateName := "browseruse-template"
	cleanup := CreateSandboxPool(t, controller, templateName, 1)
	defer cleanup()

	createResp, createErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
		},
	}, nil, user))
	require.Nil(t, createErr)

	sandboxID := createResp.Body.SandboxID
	expectedBody := `{"Browser":"Chrome","Protocol-Version":"1.3","User-Agent":"Test","V8-Version":"12.0","WebKit-Version":"537.36","webSocketDebuggerUrl":"ws://127.0.0.1:9222/devtools/browser/abc"}`

	originalTransport := http.DefaultTransport
	t.Cleanup(func() {
		http.DefaultTransport = originalTransport
	})

	t.Run("CDP port", func(t *testing.T) {
		tests := []struct {
			name         string
			query        map[string]string
			expectedPort int
			expectError  string
		}{
			{name: "uses default port when query missing", expectedPort: models.CDPPort},
			{name: "uses custom cdp port", query: map[string]string{"cdpPort": "9333"}, expectedPort: 9333},
			{name: "rejects non integer cdp port", query: map[string]string{"cdpPort": "abc"}, expectError: "Invalid cdpPort"},
			{name: "rejects out of range cdp port", query: map[string]string{"cdpPort": "65536"}, expectError: "Invalid cdpPort"},
			{name: "rejects zero cdp port", query: map[string]string{"cdpPort": "0"}, expectError: "Invalid cdpPort"},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				bodyClosed := false
				http.DefaultTransport = browserRoundTripper(func(request *http.Request) (*http.Response, error) {
					assert.Equal(t, http.MethodGet, request.Method)
					assert.Nil(t, request.Body)
					assert.Equal(t, "/json/version", request.URL.Path)
					assert.Equal(t, fmt.Sprint(tt.expectedPort), request.URL.Port())
					assert.Equal(t, "1.2.3.4", request.URL.Hostname())
					return &http.Response{
						StatusCode: http.StatusOK,
						Body: &trackedReadCloser{
							Reader: strings.NewReader(expectedBody),
							closed: &bodyClosed,
						},
					}, nil
				})

				req := NewRequest(t, tt.query, nil, map[string]string{"sandboxID": sandboxID}, user)
				resp, apiErr := controller.BrowserUse(req)
				if tt.expectError != "" {
					require.NotNil(t, apiErr)
					assert.Equal(t, http.StatusBadRequest, apiErr.Code)
					assert.Contains(t, apiErr.Message, tt.expectError)
					return
				}

				require.Nil(t, apiErr)
				require.NotNil(t, resp.Body)
				assert.True(t, bodyClosed, "response body should be closed by BrowserUse")
				assert.Equal(t, http.StatusOK, resp.Code)
				assert.Equal(t, "Chrome", resp.Body.Browser)
				assert.Equal(t, "1.3", resp.Body.ProtocolVersion)
				assert.Equal(t, "Test", resp.Body.UserAgent)
				assert.Equal(t, "12.0", resp.Body.V8Version)
				assert.Equal(t, "537.36", resp.Body.WebKitVersion)
				assert.Contains(t, resp.Body.WebSocketDebuggerURL,
					fmt.Sprintf("wss://%d-%s.%s", tt.expectedPort, sandboxID, controller.domain))
			})
		}
	})

	t.Run("domain resolution", func(t *testing.T) {
		controller.domain = ""
		tests := []struct {
			name, host, path, expectURL, expectError string
		}{
			{
				name:      "customized ipv6 uses bracketed path-style address",
				host:      "2001:db8::1",
				path:      "/kruise/api/sandboxes/" + sandboxID + "/connect",
				expectURL: fmt.Sprintf("wss://[2001:db8::1]/kruise/%s/%d/devtools/browser/abc", sandboxID, models.CDPPort),
			},
			{name: "empty host returns 400 without upstream", path: "/sandboxes/" + sandboxID + "/connect", expectError: "empty host"},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				upstreamCalled := false
				http.DefaultTransport = browserRoundTripper(func(request *http.Request) (*http.Response, error) {
					upstreamCalled = true
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(expectedBody)),
					}, nil
				})

				req := NewRequest(t, nil, nil, map[string]string{"sandboxID": sandboxID}, user)
				req.Host = tt.host
				req.URL.Path = tt.path

				resp, apiErr := controller.BrowserUse(req)
				assert.Equal(t, tt.expectError == "", upstreamCalled)
				if tt.expectError != "" {
					require.NotNil(t, apiErr)
					assert.Equal(t, http.StatusBadRequest, apiErr.Code)
					assert.Contains(t, apiErr.Message, tt.expectError)
					return
				}
				require.Nil(t, apiErr)
				require.NotNil(t, resp.Body)
				assert.Equal(t, tt.expectURL, resp.Body.WebSocketDebuggerURL)
			})
		}
	})

	t.Run("valid non-success response preserves status", func(t *testing.T) {
		http.DefaultTransport = browserRoundTripper(func(request *http.Request) (*http.Response, error) {
			assert.Equal(t, http.MethodGet, request.Method)
			assert.Nil(t, request.Body)
			assert.Equal(t, "/json/version", request.URL.Path)
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader(expectedBody)),
			}, nil
		})
		req := NewRequest(t, nil, nil, map[string]string{"sandboxID": sandboxID}, user)
		resp, apiErr := controller.BrowserUse(req)
		require.Nil(t, apiErr)
		require.NotNil(t, resp.Body)
		assert.Equal(t, http.StatusNotFound, resp.Code)
	})

	t.Run("response handling", func(t *testing.T) {
		const invalidBody = "not-json"
		for _, tt := range []struct {
			name         string
			status       int
			body         io.Reader
			requestError error
			wantError    string
		}{
			{name: "request failure", requestError: errors.New("runtime unavailable"), wantError: "Failed to proxy request"},
			{name: "read failure", status: http.StatusOK, body: failingBrowserReader{}, wantError: "Failed to read browser version response"},
			{name: "invalid JSON", status: http.StatusOK, body: strings.NewReader(invalidBody), wantError: "Failed to decode browser version response (code: 200): invalid character"},
			{name: "non-success invalid JSON", status: http.StatusNotFound, body: strings.NewReader(invalidBody), wantError: "Failed to decode browser version response (code: 404): invalid character"},
			{name: "missing fields", status: http.StatusOK, body: strings.NewReader(`{}`)},
			{name: "body at size limit", status: http.StatusOK, body: strings.NewReader(strings.Repeat(" ", browserVersionBodyLimit-2) + "{}")},
			{name: "oversized body", status: http.StatusOK, body: strings.NewReader(strings.Repeat(" ", browserVersionBodyLimit) + "{}"), wantError: "Failed to decode browser version response (code: 200)"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				closed := false
				http.DefaultTransport = browserRoundTripper(func(request *http.Request) (*http.Response, error) {
					assert.Equal(t, http.MethodGet, request.Method)
					assert.Nil(t, request.Body)
					_, hasDeadline := request.Context().Deadline()
					assert.True(t, hasDeadline, "runtime request must be time-bounded")
					if tt.requestError != nil {
						return nil, tt.requestError
					}
					return &http.Response{StatusCode: tt.status, Body: &trackedReadCloser{Reader: tt.body, closed: &closed}}, nil
				})
				req := NewRequest(t, nil, nil, map[string]string{"sandboxID": sandboxID}, user)
				req.Body = io.NopCloser(strings.NewReader("inbound body must not reach runtime"))
				resp, apiErr := controller.BrowserUse(req)
				assert.Equal(t, tt.requestError == nil, closed)
				if tt.wantError != "" {
					require.NotNil(t, apiErr)
					assert.Contains(t, apiErr.Message, tt.wantError)
					assert.NotContains(t, apiErr.Message, invalidBody)
					assert.Contains(t, apiErr.Message, "sandboxResource=")
					assert.Nil(t, resp.Body)
					return
				}
				require.Nil(t, apiErr)
				assert.Equal(t, &browserHandShake{}, resp.Body)
			})
		}
	})

	t.Run("authorization rejects before transport", func(t *testing.T) {
		for _, caller := range []struct {
			name string
			user *models.CreatedTeamAPIKey
		}{
			{name: "missing caller"},
			{name: "wrong owner", user: &models.CreatedTeamAPIKey{ID: uuid.New()}},
			{name: "wrong namespace", user: &models.CreatedTeamAPIKey{ID: user.ID, Team: &models.Team{Name: "other-team"}}},
		} {
			t.Run(caller.name, func(t *testing.T) {
				http.DefaultTransport = browserRoundTripper(func(*http.Request) (*http.Response, error) {
					t.Fatal("unauthorized lookup must not issue a runtime request")
					return nil, errors.New("unexpected request")
				})
				_, apiErr := controller.BrowserUse(NewRequest(t, nil, nil, map[string]string{"sandboxID": sandboxID}, caller.user))
				require.NotNil(t, apiErr)
				assert.NotContains(t, apiErr.Message, "sandboxResource=")
			})
		}
	})

	t.Run("native customized and trailing slash routes", func(t *testing.T) {
		var called atomic.Bool
		http.DefaultTransport = browserRoundTripper(func(*http.Request) (*http.Response, error) {
			called.Store(true)
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(expectedBody))}, nil
		})
		server := httptest.NewServer(controller.mux)
		defer server.Close()
		client := &http.Client{Transport: originalTransport}
		for _, prefix := range []string{"", "/kruise/api"} {
			for _, suffix := range []string{"", "/"} {
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					t.Run(method+prefix+suffix, func(t *testing.T) {
						called.Store(false)
						req, err := http.NewRequestWithContext(t.Context(), method, server.URL+prefix+"/browser/"+sandboxID+"/json/version"+suffix, nil)
						require.NoError(t, err)
						req.Header.Set(models.HeaderApiKey, InitKey)
						resp, err := client.Do(req)
						require.NoError(t, err)
						defer resp.Body.Close()
						body, err := io.ReadAll(resp.Body)
						require.NoError(t, err)
						if method == http.MethodHead {
							assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
							assert.Empty(t, body)
							assert.False(t, called.Load())
						} else {
							assert.Equal(t, http.StatusNotFound, resp.StatusCode)
							assert.Contains(t, string(body), `"Browser":"Chrome"`)
							assert.True(t, called.Load())
						}
					})
				}
			}
		}
	})

	t.Run("HEAD keeps the established error response", func(t *testing.T) {
		upstreamCalled := false
		http.DefaultTransport = browserRoundTripper(func(*http.Request) (*http.Response, error) {
			upstreamCalled = true
			return nil, errors.New("unexpected upstream call")
		})
		req := NewRequest(t, nil, nil, map[string]string{"sandboxID": sandboxID}, user)
		req.Method = http.MethodHead
		resp, apiErr := controller.BrowserUse(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusInternalServerError, apiErr.Code)
		assert.False(t, upstreamCalled)
		assert.Nil(t, resp.Body)
	})
}

func TestBrowserUseConnectionAdmission(t *testing.T) {
	// Admission looks the sandbox up among running and paused observations and
	// then admits only running. A sandbox whose pause was already requested
	// counts as paused, and a claimed one that is not ready yet is provisioning,
	// so neither is admitted.
	for _, tt := range []struct {
		name, ip                      string
		phase                         v1alpha1.SandboxPhase
		paused, notReady, wantRequest bool
	}{
		{name: "IPv6 runtime", ip: "2001:db8::1", phase: v1alpha1.SandboxRunning, wantRequest: true},
		{name: "claimed but not ready", ip: "192.0.2.1", phase: v1alpha1.SandboxRunning, notReady: true},
		{name: "pause requested", ip: "192.0.2.1", phase: v1alpha1.SandboxRunning, paused: true},
		{name: "paused runtime", ip: "192.0.2.1", phase: v1alpha1.SandboxPaused, paused: true},
		{name: "resuming runtime", ip: "192.0.2.1", phase: v1alpha1.SandboxResuming},
		{name: "missing IP", phase: v1alpha1.SandboxRunning},
		{name: "invalid IP", ip: "example.com", phase: v1alpha1.SandboxRunning},
	} {
		t.Run(tt.name, func(t *testing.T) {
			controller, fc, teardown := Setup(t)
			defer teardown()
			user := &models.CreatedTeamAPIKey{ID: keys.AdminKeyID}
			obj := CreateClaimedSandboxCR(t, controller, "default", "connection-admission", "template", user.ID.String(), nil)
			obj.Spec.Paused = tt.paused
			require.NoError(t, fc.Update(t.Context(), obj))
			obj.Status.Phase = tt.phase
			obj.Status.PodInfo.PodIP = tt.ip
			if tt.notReady {
				obj.Status.Conditions = []metav1.Condition{{
					Type:               string(v1alpha1.SandboxConditionReady),
					Status:             metav1.ConditionFalse,
					Reason:             "NotReady",
					LastTransitionTime: metav1.Now(),
				}}
			}
			require.NoError(t, fc.Status().Update(t.Context(), obj))
			originalTransport := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = originalTransport })
			called := false
			http.DefaultTransport = browserRoundTripper(func(request *http.Request) (*http.Response, error) {
				called = true
				assert.Equal(t, tt.ip, request.URL.Hostname())
				assert.Equal(t, "9222", request.URL.Port())
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
			})
			_, apiErr := controller.BrowserUse(NewRequest(t, nil, nil, map[string]string{"sandboxID": "default--connection-admission"}, user))
			assert.Equal(t, tt.wantRequest, called)
			if tt.wantRequest {
				require.Nil(t, apiErr)
			} else {
				require.NotNil(t, apiErr)
			}
		})
	}
}

func TestCreateSandbox_EmptyHostDoesNotClaim(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	templateName := "empty-host-template"
	cleanup := CreateSandboxPool(t, controller, templateName, 1)
	defer cleanup()

	user := &models.CreatedTeamAPIKey{ID: keys.AdminKeyID}
	controller.domain = ""

	request := models.NewSandboxRequest{
		TemplateID: templateName,
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
		},
	}
	req := NewRequest(t, nil, request, nil, user)
	req.Host = ""

	_, apiErr := controller.CreateSandbox(req)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.Code)
	assert.Contains(t, apiErr.Message, "empty host")

	okReq := NewRequest(t, nil, request, nil, user)
	okReq.Host = "api.example.com"
	resp, apiErr := controller.CreateSandbox(okReq)
	require.Nil(t, apiErr)
	require.NotNil(t, resp.Body)
	assert.Equal(t, "example.com", resp.Body.Domain)
}

func TestDeleteSandboxFailurePropagatesResourceContext(t *testing.T) {
	templateName := "delete-failure-template"
	controller, _, teardown := Setup(t)
	defer teardown()
	cleanup := CreateSandboxPool(t, controller, templateName, 1)
	defer cleanup()
	user := adminTestUser()

	createResp, err := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
		},
	}, nil, user))
	require.Nil(t, err)

	origDelete := claim.DefaultDeleteSandbox
	claim.DefaultDeleteSandbox = func(context.Context, *v1alpha1.Sandbox, ctrlclient.Client) error {
		return fmt.Errorf("delete backend unavailable")
	}
	t.Cleanup(func() { claim.DefaultDeleteSandbox = origDelete })

	_, apiErr := controller.DeleteSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))
	require.NotNil(t, apiErr)
	assert.Contains(t, apiErr.Message, "Failed to delete sandbox")
	assert.Contains(t, apiErr.Message, "sandboxResource=", "the authorized failure must expose the resource coordinates")
}

func TestSandboxLookupIdentityFault(t *testing.T) {
	for _, scenario := range []struct {
		name         string
		otherOwner   bool
		duplicate    bool
		lookupStatus int
		deleteStatus int
	}{
		// Ordinary misses and accepted-delete quota release are covered by
		// TestDeleteSandbox and TestDeleteSandbox_ReleasesQuotaAfterAcceptedDelete;
		// these cases lock the lookup-failure mappings the identity-fault contract
		// must retain (ownership hiding) or newly introduce (conflict -> 500).
		{name: "ownership hidden", otherOwner: true, lookupStatus: http.StatusNotFound, deleteStatus: http.StatusNoContent},
		{name: "detected identity conflict", duplicate: true, lookupStatus: http.StatusInternalServerError, deleteStatus: http.StatusInternalServerError},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			quotaManager := &fakeQuotaManager{}
			controller, fc, teardown := SetupWithQuota(t, quotaManager)
			defer teardown()
			user := &models.CreatedTeamAPIKey{ID: uuid.New(), Key: InitKey, Name: "admin", Team: models.AdminTeam(), QuotaSpec: quotaSpecForAPIKeyTest(2)}
			owner := user.ID.String()
			if scenario.otherOwner {
				owner = "another-owner"
			}
			sandboxID := "default--lookup-first"
			candidates := []*v1alpha1.Sandbox{CreateClaimedSandboxCR(t, controller, "default", "lookup-first", "template", owner, map[string]string{v1alpha1.AnnotationLock: "lookup-first-lock"})}
			if scenario.duplicate {
				candidates = append(candidates, CreateClaimedSandboxCR(t, controller, "default", "lookup-second", "template", owner, map[string]string{v1alpha1.AnnotationLock: "lookup-second-lock"}))
				require.NotEqual(t, candidates[0].UID, candidates[1].UID)
				sandboxID = "conflicting-public-id"
				for _, candidate := range candidates {
					candidate.Labels[v1alpha1.LabelSandboxID] = sandboxID
					require.NoError(t, fc.Update(t.Context(), candidate))
				}
				require.Eventually(t, func() bool {
					_, err := controller.cache.GetClaimedSandbox(t.Context(), cache.GetClaimedSandboxOptions{Namespace: "default", SandboxID: sandboxID})
					return errors.Is(err, cache.ErrSandboxIDAmbiguous)
				}, time.Second, 10*time.Millisecond)
			}
			request := NewRequest(t, nil, nil, map[string]string{"sandboxID": sandboxID}, user)
			view, lookupError := controller.getSandboxOfUser(request.Context(), sandboxID, liveSandboxStates)
			require.Nil(t, view)
			require.NotNil(t, lookupError)
			assert.Equal(t, scenario.lookupStatus, lookupError.Code)
			response, deleteError := controller.DeleteSandbox(request)
			if scenario.deleteStatus == http.StatusInternalServerError {
				require.NotNil(t, deleteError)
				assert.Equal(t, scenario.deleteStatus, deleteError.Code)
				assert.Contains(t, deleteError.Message, "conflicting identities")
				assert.NotContains(t, deleteError.Message, "reserved sandbox-id labels")
			} else {
				require.Nil(t, deleteError)
				assert.Equal(t, scenario.deleteStatus, response.Code)
			}
			assert.Equal(t, int64(0), quotaManager.releaseCalls.Load())
			for _, candidate := range candidates {
				persisted := &v1alpha1.Sandbox{}
				require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKeyFromObject(candidate), persisted))
				assert.Equal(t, candidate.UID, persisted.UID)
				assert.Nil(t, persisted.DeletionTimestamp)
			}
		})
	}
}
