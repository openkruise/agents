/*
Copyright 2026.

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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/sandbox-manager/quota"
	quotaspec "github.com/openkruise/agents/pkg/sandbox-manager/quota/spec"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/csiutils"
	"github.com/openkruise/agents/pkg/utils/runtime"
	testutils "github.com/openkruise/agents/test/utils"
)

type fakeQuotaManager struct {
	acquireErr         error
	releaseErr         error
	acquireCalls       atomic.Int64
	releaseCalls       atomic.Int64
	cleanupCalls       atomic.Int64
	releaseHasDeadline atomic.Bool

	mu          sync.Mutex
	lastAcquire quota.AcquireRequest
	lastRelease quota.ReleaseRequest
	lastCleanup string
}

func (f *fakeQuotaManager) Acquire(_ context.Context, req quota.AcquireRequest) error {
	f.mu.Lock()
	f.lastAcquire = req
	f.mu.Unlock()
	f.acquireCalls.Add(1)
	return f.acquireErr
}

func (f *fakeQuotaManager) Release(ctx context.Context, req quota.ReleaseRequest) error {
	if _, ok := ctx.Deadline(); ok {
		f.releaseHasDeadline.Store(true)
	}
	f.mu.Lock()
	f.lastRelease = req
	f.mu.Unlock()
	f.releaseCalls.Add(1)
	return f.releaseErr
}

func (f *fakeQuotaManager) Cleanup(_ context.Context, user string) error {
	f.mu.Lock()
	f.lastCleanup = user
	f.mu.Unlock()
	f.cleanupCalls.Add(1)
	return nil
}

// TestResolveServerTimeout verifies that a positive seconds value yields a
// finite timeout, while an absent (zero) or non-positive value yields
// noServerTimeout, leaving the operation bounded only by the client context.
func TestResolveServerTimeout(t *testing.T) {
	tests := []struct {
		name     string
		seconds  int
		expected time.Duration
	}{
		{
			name:     "absent or non-positive yields no server timeout",
			seconds:  0,
			expected: noServerTimeout,
		},
		{
			name:     "positive yields finite timeout",
			seconds:  30,
			expected: 30 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, resolveServerTimeout(tt.seconds))
		})
	}
}

// TestCsiMountOptionsConfigRecord tests the csiMountOptionsConfigRecord function
func TestCsiMountOptionsConfigRecord(t *testing.T) {
	tests := []struct {
		name                  string
		request               models.NewSandboxRequest
		initialAnnotations    map[string]string
		expectedAnnotationKey string
		expectedAnnotationVal string
		shouldSet             bool
	}{
		{
			name: "empty mount configs",
			request: models.NewSandboxRequest{
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{},
					},
				},
			},
			shouldSet: false,
		},
		{
			name: "single mount config with all fields",
			request: models.NewSandboxRequest{
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								MountID:   "mount-123",
								PvName:    "pv-nas-001",
								MountPath: "/data",
								SubPath:   "subdir",
								ReadOnly:  true,
							},
						},
					},
				},
				Metadata: map[string]string{
					"user-id": "user-456",
				},
			},
			initialAnnotations:    map[string]string{},
			expectedAnnotationKey: models.ExtensionKeyClaimWithCSIMount_MountConfig,
			expectedAnnotationVal: `[{"mountID":"mount-123","pvName":"pv-nas-001","mountPath":"/data","subPath":"subdir","readOnly":true}]`,
			shouldSet:             true,
		},
		{
			name: "multiple mount configs with optional fields omitted",
			request: models.NewSandboxRequest{
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "pv-nas-001",
								MountPath: "/data",
							},
							{
								PvName:    "pv-oss-002",
								MountPath: "/models",
								ReadOnly:  true,
							},
						},
					},
				},
			},
			initialAnnotations:    map[string]string{"existing-key": "existing-val"},
			expectedAnnotationKey: models.ExtensionKeyClaimWithCSIMount_MountConfig,
			expectedAnnotationVal: `[{"pvName":"pv-nas-001","mountPath":"/data"},{"pvName":"pv-oss-002","mountPath":"/models","readOnly":true}]`,
			shouldSet:             true,
		},
		{
			name: "with metadata merging",
			request: models.NewSandboxRequest{
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "pv-test",
								MountPath: "/workspace",
							},
						},
					},
				},
			},
			initialAnnotations: map[string]string{
				"old-key": "old-val",
			},
			expectedAnnotationKey: models.ExtensionKeyClaimWithCSIMount_MountConfig,
			expectedAnnotationVal: `[{"pvName":"pv-test","mountPath":"/workspace"}]`,
			shouldSet:             true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create mock sandbox
			mockSbx := &sandboxcr.Sandbox{
				Sandbox: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "test-sandbox",
						Namespace:   "default",
						Annotations: tt.initialAnnotations,
					},
				},
			}

			// Create controller instance
			ctrl := &Controller{}

			// Call the function
			ctx := context.Background()
			ctrl.csiMountOptionsConfigRecord(ctx, mockSbx, tt.request)

			// Verify results
			annotations := mockSbx.GetAnnotations()

			if !tt.shouldSet {
				// Should not set any annotation when mount configs are empty
				if len(annotations) != len(tt.initialAnnotations) {
					t.Errorf("expected no annotations to be added, got %d", len(annotations))
				}
				return
			}

			// Check if expected annotation is set
			val, exists := annotations[tt.expectedAnnotationKey]
			if !exists {
				t.Errorf("expected annotation %q to exist", tt.expectedAnnotationKey)
				return
			}

			// Verify the annotation value (parse JSON for comparison to avoid ordering issues)
			var expectedConfigs, actualConfigs []v1alpha1.CSIMountConfig
			if err := json.Unmarshal([]byte(tt.expectedAnnotationVal), &expectedConfigs); err != nil {
				t.Fatalf("failed to unmarshal expected value: %v", err)
			}
			if err := json.Unmarshal([]byte(val), &actualConfigs); err != nil {
				t.Fatalf("failed to unmarshal actual value: %v", err)
			}

			if !reflect.DeepEqual(expectedConfigs, actualConfigs) {
				t.Errorf("csi mount config mismatch:\nexpected: %#v\ngot:      %#v", expectedConfigs, actualConfigs)
			}

			if !reflect.DeepEqual(expectedConfigs, actualConfigs) {
				t.Errorf("csi mount config mismatch:\nexpected: %#v\ngot:      %#v", expectedConfigs, actualConfigs)
			}

			// Verify existing annotations are preserved
			if tt.initialAnnotations != nil {
				for k, v := range tt.initialAnnotations {
					if annotations[k] != v {
						t.Errorf("expected existing annotation %q=%q, got %q", k, v, annotations[k])
					}
				}
			}
		})
	}
}

func TestCreateSandboxWithClaim_CSIMount(t *testing.T) {
	tests := []struct {
		name               string
		request            models.NewSandboxRequest
		expectCSIMount     bool
		expectedMountCount int
	}{
		{
			name: "no csi mount configs",
			request: models.NewSandboxRequest{
				TemplateID: "test-template",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{},
					},
				},
			},
			expectCSIMount: false,
		},
		{
			name: "single csi mount config",
			request: models.NewSandboxRequest{
				TemplateID: "test-template",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "test-pv",
								MountPath: "/data",
								SubPath:   "subdir",
								ReadOnly:  true,
							},
						},
					},
				},
			},
			expectCSIMount:     true,
			expectedMountCount: 1,
		},
		{
			name: "multiple csi mount configs",
			request: models.NewSandboxRequest{
				TemplateID: "test-template",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "pv-nas-001",
								MountPath: "/workspace",
							},
							{
								PvName:    "pv-oss-002",
								MountPath: "/models",
								ReadOnly:  true,
							},
							{
								PvName:    "pv-disk-003",
								MountPath: "/storage",
								SubPath:   "data",
							},
						},
					},
				},
			},
			expectCSIMount:     true,
			expectedMountCount: 3,
		},
		{
			name: "csi mount with credentialProviderName attribute for agent-identity storage auth",
			request: models.NewSandboxRequest{
				TemplateID: "test-template",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:     "pv-oss-rrsa",
								MountPath:  "/data",
								Attributes: map[string]string{"credentialProviderName": "my-cred-provider"},
								SubPath:    "user-files",
							},
							{
								PvName:    "pv-nas-normal",
								MountPath: "/workspace",
							},
						},
					},
				},
			},
			expectCSIMount:     true,
			expectedMountCount: 2,
		},
		{
			name: "csi mount with kmsKeyId attribute for KMS server-side encryption",
			request: models.NewSandboxRequest{
				TemplateID: "test-template",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "pv-oss-kms",
								MountPath: "/data-encrypted",
								SubPath:   "user-kms-data",
								Attributes: map[string]string{
									"credentialProviderName": "oss-rw",
									"kmsKeyId":               "cmk-12345",
								},
							},
						},
					},
				},
			},
			expectCSIMount:     true,
			expectedMountCount: 1,
		},
		{
			name: "csi mount with bucketSpace attribute for AgenticBucket",
			request: models.NewSandboxRequest{
				TemplateID: "test-template",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "pv-oss-agentic",
								MountPath: "/data",
								Attributes: map[string]string{
									"credentialProviderName": "oss-bs-rw",
									"bucketSpace":            "my-space-xxx-bs-apsr",
								},
							},
						},
					},
				},
			},
			expectCSIMount:     true,
			expectedMountCount: 1,
		},
		{
			name: "csi mount with bucketSpacePrefix and region for AgenticBucket",
			request: models.NewSandboxRequest{
				TemplateID: "test-template",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "pv-oss-agentic",
								MountPath: "/data",
								SubPath:   "user-data",
								Attributes: map[string]string{
									"credentialProviderName": "oss-bs-rw",
									"bucketSpacePrefix":      "sandbox-a",
									"region":                 "cn-hangzhou",
								},
							},
						},
					},
				},
			},
			expectCSIMount:     true,
			expectedMountCount: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Verify the request structure is valid
			if len(tt.request.Extensions.CSIMount.MountConfigs) != tt.expectedMountCount {
				t.Errorf("expected %d mount configs, got %d", tt.expectedMountCount,
					len(tt.request.Extensions.CSIMount.MountConfigs))
			}

			// Check if CSI mount configs are properly set
			hasCSIMount := len(tt.request.Extensions.CSIMount.MountConfigs) > 0
			if hasCSIMount != tt.expectCSIMount {
				t.Errorf("expectCSIMount mismatch: expected %v, got %v", tt.expectCSIMount, hasCSIMount)
			}

			// Verify Attributes survive JSON marshal/unmarshal round-trip
			for i, mc := range tt.request.Extensions.CSIMount.MountConfigs {
				if mc.Attributes == nil {
					continue
				}
				data, err := json.Marshal(mc)
				if err != nil {
					t.Fatalf("mount config[%d]: failed to marshal: %v", i, err)
				}
				var decoded v1alpha1.CSIMountConfig
				if err := json.Unmarshal(data, &decoded); err != nil {
					t.Fatalf("mount config[%d]: failed to unmarshal: %v", i, err)
				}
				for k, v := range mc.Attributes {
					got, ok := decoded.Attributes[k]
					if !ok {
						t.Errorf("mount config[%d]: attribute %q lost after JSON round-trip", i, k)
					} else if got != v {
						t.Errorf("mount config[%d]: attribute %q = %q, want %q", i, k, got, v)
					}
				}
			}
		})
	}
}

func TestCreateSandboxWithClone_CSIMount(t *testing.T) {
	tests := []struct {
		name               string
		request            models.NewSandboxRequest
		expectCSIMount     bool
		expectedMountCount int
		hasInplaceUpdate   bool
	}{
		{
			name: "clone with csi mount",
			request: models.NewSandboxRequest{
				TemplateID: "test-checkpoint",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "test-pv",
								MountPath: "/data",
							},
						},
					},
				},
			},
			expectCSIMount:     true,
			expectedMountCount: 1,
		},
		{
			name: "clone with multiple csi mounts",
			request: models.NewSandboxRequest{
				TemplateID: "test-checkpoint",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "pv-1",
								MountPath: "/mnt/data1",
							},
							{
								PvName:    "pv-2",
								MountPath: "/mnt/data2",
								ReadOnly:  true,
							},
						},
					},
				},
			},
			expectCSIMount:     true,
			expectedMountCount: 2,
		},
		{
			name: "clone with inplace update and csi mount",
			request: models.NewSandboxRequest{
				TemplateID: "test-checkpoint",
				Extensions: models.NewSandboxRequestExtension{
					InplaceUpdate: models.InplaceUpdateExtension{
						Image: "new-image",
					},
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "test-pv",
								MountPath: "/data",
							},
						},
					},
				},
			},
			expectCSIMount:     true,
			expectedMountCount: 1,
			hasInplaceUpdate:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Verify the request structure is valid
			if len(tt.request.Extensions.CSIMount.MountConfigs) != tt.expectedMountCount {
				t.Errorf("expected %d mount configs, got %d", tt.expectedMountCount,
					len(tt.request.Extensions.CSIMount.MountConfigs))
			}

			// Check if CSI mount configs are properly set
			hasCSIMount := len(tt.request.Extensions.CSIMount.MountConfigs) > 0
			if hasCSIMount != tt.expectCSIMount {
				t.Errorf("expectCSIMount mismatch: expected %v, got %v", tt.expectCSIMount, hasCSIMount)
			}

			// Check inplace update
			hasInplaceUpdate := tt.request.Extensions.InplaceUpdate.Image != ""
			if hasInplaceUpdate != tt.hasInplaceUpdate {
				t.Errorf("hasInplaceUpdate mismatch: expected %v, got %v", tt.hasInplaceUpdate, hasInplaceUpdate)
			}
		})
	}
}

func TestCreateSandboxWithClaim_NamingExtensionRejected(t *testing.T) {
	user := &models.CreatedTeamAPIKey{ID: uuid.New(), Name: "test-user"}
	tests := []struct {
		name      string
		extension models.NewSandboxRequestExtension
	}{
		{
			name: "sandbox name",
			extension: models.NewSandboxRequestExtension{
				Name: "test-sandbox",
			},
		},
		{
			name: "sandbox generate name",
			extension: models.NewSandboxRequestExtension{
				GenerateName: "test-sandbox-",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &Controller{}
			request := models.NewSandboxRequest{
				TemplateID: "test-template",
				Extensions: tt.extension,
			}

			var apiErr *web.ApiError
			require.NotPanics(t, func() {
				_, apiErr = ctrl.createSandboxWithClaim(context.Background(), request, user, "")
			})
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, "only supported for clone")
		})
	}
}

func TestCreateSandboxWithClone_InplaceUpdateRejected(t *testing.T) {
	tests := []struct {
		name        string
		inplace     models.InplaceUpdateExtension
		expectError string
	}{
		{
			name: "image update rejected",
			inplace: models.InplaceUpdateExtension{
				Image: "nginx:latest",
			},
			expectError: "InplaceUpdate is not supported for clone",
		},
		{
			name: "memory resize rejected",
			inplace: models.InplaceUpdateExtension{
				Resources: &models.InplaceUpdateResourcesExtension{
					Requests: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
				},
			},
			expectError: "InplaceUpdate is not supported for clone",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := &Controller{}
			request := models.NewSandboxRequest{
				TemplateID: "test-checkpoint",
				Extensions: models.NewSandboxRequestExtension{
					InplaceUpdate: tt.inplace,
				},
			}
			user := &models.CreatedTeamAPIKey{ID: uuid.New(), Name: "test-user"}

			_, apiErr := ctrl.createSandboxWithClone(context.Background(), request, user, "")
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, tt.expectError)
		})
	}
}

// TestCreateSandboxWithClone_Naming asserts that Extensions.Name and
// Extensions.GenerateName flow through the controller into the
// CloneSandboxOptions and onto the resulting Sandbox ObjectMeta.
func TestCreateSandboxWithClone_Naming(t *testing.T) {
	controller, _, teardown := setupWithQuota(t, nil, true)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Name: "team-a-user",
		Team: &models.Team{Name: "team-a"},
	}
	cleanupCP := CreateCheckpointAndTemplateInNamespace(
		t, controller, "team-a", "tmpl", "cp-id",
		user.ID.String(), "src-sbx", "2024-07-01T00:00:01Z",
	)
	defer cleanupCP()

	var capturedName, capturedGenerateName string
	var capturedNetwork, capturedProfile string
	origCreateSandbox := sandboxcr.DefaultCreateSandbox
	sandboxcr.DefaultCreateSandbox = func(ctx context.Context, sbx *agentsv1alpha1.Sandbox, c ctrlclient.Client) (*agentsv1alpha1.Sandbox, error) {
		capturedName = sbx.Name
		capturedGenerateName = sbx.GenerateName
		capturedNetwork = sbx.Annotations[agentsv1alpha1.AnnotationE2BNetwork]
		capturedProfile = sbx.Annotations[agentsv1alpha1.AnnotationSecurityProfile]
		// The fake client does not auto-resolve GenerateName; assign a unique
		// Name so Create succeeds. Capture happens before mutation.
		if sbx.Name == "" {
			sbx.Name = sbx.GenerateName + uuid.NewString()[:8]
		}
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		created.Status = agentsv1alpha1.SandboxStatus{
			Phase:              agentsv1alpha1.SandboxRunning,
			ObservedGeneration: created.Generation,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
					Reason: agentsv1alpha1.SandboxReadyReasonPodReady,
				},
			},
			PodInfo: agentsv1alpha1.PodInfo{PodIP: "1.2.3.4"},
		}
		if err := c.Status().Update(ctx, created); err != nil {
			return nil, err
		}
		return created, nil
	}
	t.Cleanup(func() { sandboxcr.DefaultCreateSandbox = origCreateSandbox })

	tests := []struct {
		name               string
		ext                models.NewSandboxRequestExtension
		expectName         string
		expectGenerateName string
	}{
		{
			name: "explicit name passes through",
			ext: models.NewSandboxRequestExtension{
				Name:            "explicit-sbx",
				CreateOnNoStock: true,
			},
			expectName:         "explicit-sbx",
			expectGenerateName: "",
		},
		{
			name: "explicit generateName passes through",
			ext: models.NewSandboxRequestExtension{
				GenerateName:    "pool-",
				CreateOnNoStock: true,
			},
			expectName:         "",
			expectGenerateName: "pool-",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capturedName = ""
			capturedGenerateName = ""
			request := models.NewSandboxRequest{
				TemplateID: "cp-id",
				Timeout:    600,
				Extensions: tt.ext,
			}
			_, apiErr := controller.createSandboxWithClone(t.Context(), request, user, "")
			require.Nil(t, apiErr)
			assert.Equal(t, tt.expectName, capturedName, "ObjectMeta.Name should reflect Extensions.Name")
			assert.Equal(t, tt.expectGenerateName, capturedGenerateName, "ObjectMeta.GenerateName should reflect Extensions.GenerateName")
		})
	}

	t.Run("clone persists network and native profile annotations", func(t *testing.T) {
		const profile = `{"tcpRules":[{"name":"deny-ssh","match":[{"ports":[22]}],"action":"Deny"}]}`
		_, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID:          "cp-id",
			AllowInternetAccess: ptr.To(false),
			Metadata:            map[string]string{securityProfileMetadataKey: profile},
		}, nil, user))
		require.Nil(t, apiErr)
		require.JSONEq(t, `{"allowInternetAccess":false,"network":{}}`, capturedNetwork)
		require.JSONEq(t, profile, capturedProfile)
	})
}

func TestCreateSandbox_SecurityProfile(t *testing.T) {
	ctrl, client, teardown := Setup(t)
	defer teardown()
	const template = "test-native-profile"
	defer CreateSandboxPool(t, ctrl, template, 8)()
	const validProfile = `{"tcpRules":[{"name":"deny-ssh","match":[{"cidrs":["10.23.0.0/16"],"ports":[22]}],"action":"Deny"}]}`
	const legacyRule = `{"name":"block","match":[{"domains":["api.example.com"]}],"actions":{"block":{"statusCode":403}}}`
	const legacyRules = "[" + legacyRule + "]"
	const httpRule = `{"rules":[{"name":"http","match":[{"domains":["api.example.com"]}],"actions":`
	overRuleLimit := "[" + strings.Repeat("{},", 64) + "{}]"
	tests := []struct {
		name        string
		profile     string
		legacy      string
		network     *models.SandboxNetworkConfig
		internet    *bool
		wantProfile string
		wantMessage string
	}{
		{name: "both metadata keys", profile: validProfile, legacy: legacyRules, wantMessage: fmt.Sprintf("metadata keys %q and %q are mutually exclusive", securityProfileMetadataKey, models.ExtensionKeySecurityRules)},
		{name: "profile with allowOut", profile: validProfile, network: &models.SandboxNetworkConfig{AllowOut: []string{"192.0.2.10"}}},
		{name: "profile with denyOut", profile: validProfile, network: &models.SandboxNetworkConfig{DenyOut: []string{"10.0.0.0/8"}}},
		{name: "profile with an empty transform", profile: validProfile, network: &models.SandboxNetworkConfig{Rules: map[string][]models.SandboxNetworkRule{"api.example.com": {{}}}}},
		{name: "profile with internet disabled", profile: validProfile, internet: ptr.To(false)},
		{name: "profile alone", profile: validProfile},
		{name: "profile audit", profile: `{"audit":[{"name":"requests","webhook":{"url":"https://audit.example.com/events"}}]}`, wantMessage: "audit is not supported"},
		{name: "inputs only", profile: `{"inputs":[{"name":"settings","inline":{"region":"west"}}]}`},
		{name: "ConfigMap input", profile: `{"inputs":[{"name":"settings","configMap":{"name":"settings","namespace":"platform"}}]}`, wantMessage: "inputs[0].configMap is not supported"},
		{name: "invalid input name", profile: `{"inputs":[{"name":"BAD_NAME","inline":{"region":"west"}}]}`, wantMessage: "inputs[0].name"},
		{name: "missing input source", profile: `{"inputs":[{"name":"settings"}]}`, wantMessage: "inputs[0].inline"},
		{name: "duplicate inputs", profile: `{"inputs":[{"name":"settings","inline":{"region":"west"}},{"name":"settings","inline":{"region":"east"}}]}`, wantMessage: "inputs[1]: duplicate name"},
		{name: "shared profile selector", profile: `{"selector":{}}`, wantMessage: "unknown field"},
		{name: "shared profile priority", profile: `{"priority":1}`, wantMessage: "unknown field"},
		{name: "null profile", profile: "null", wantMessage: "one profile JSON object"},
		{name: "multiple profiles", profile: "{} {}", wantMessage: "one profile JSON object"},
		{name: "profile size limit", profile: `{"inputs":[{"name":"settings","inline":{"data":"` + strings.Repeat("x", 32*1024) + `"}}]}`, wantMessage: "profile exceeds"},
		{name: "HTTP rule count limit", profile: `{"rules":` + overRuleLimit + `}`, wantMessage: "rules exceed the maximum"},
		{name: "TCP rule count limit", profile: `{"tcpRules":` + overRuleLimit + `}`, wantMessage: "tcpRules: at most"},
		{name: "reserved HTTP rule name", profile: `{"rules":[{"name":"agentio-e2b-user","match":[{"domains":["api.example.com"]}],"actions":{"block":{}}}]}`, wantMessage: "reserved prefix"},
		{name: "empty HTTP rule name", profile: `{"rules":[{"match":[{"domains":["api.example.com"]}],"actions":{"block":{}}}]}`, wantMessage: "rules[0].name is required"},
		{name: "duplicate HTTP rule name", profile: `{"rules":[` + legacyRule + "," + legacyRule + `]}`, wantMessage: "duplicates rules[0].name"},
		{name: "HTTP rule missing match", profile: `{"rules":[{"name":"block","actions":{"block":{}}}]}`, wantMessage: "rules[0].match must contain at least one entry"},
		{name: "HTTP match missing domain", profile: `{"rules":[{"name":"block","match":[{"ports":[443]}],"actions":{"block":{}}}]}`, wantMessage: "rules[0].match[0].domains is required"},
		{name: "invalid HTTP domain", profile: `{"rules":[{"name":"block","match":[{"domains":["bad_domain.example"]}],"actions":{"block":{}}}]}`, wantMessage: "invalid domain"},
		{name: "invalid HTTP method", profile: `{"rules":[{"name":"block","match":[{"domains":["api.example.com"],"methods":["invalid"]}],"actions":{"block":{}}}]}`, wantMessage: "not a valid HTTP method"},
		{name: "invalid HTTP port", profile: `{"rules":[{"name":"block","match":[{"domains":["api.example.com"],"ports":[0]}],"actions":{"block":{}}}]}`, wantMessage: "outside 1-65535"},
		{name: "invalid HTTP path regex", profile: `{"rules":[{"name":"block","match":[{"domains":["api.example.com"],"paths":[{"type":"Regex","value":"["}]}],"actions":{"block":{}}}]}`, wantMessage: "does not compile"},
		{name: "empty HTTP path matcher", profile: `{"rules":[{"name":"block","match":[{"domains":["api.example.com"],"paths":[{}]}],"actions":{"block":{}}}]}`, wantMessage: "paths[0].value is required"},
		{name: "bypass", profile: httpRule + `{"bypass":true}}]}`, wantMessage: "rules[0].actions.bypass"},
		{name: "credential transformation", profile: httpRule + `{"tokenTransformation":{}}}]}`, wantMessage: "rules[0].actions.tokenTransformation"},
		{name: "MCP tool policy", profile: httpRule + `{"mcpToolPolicy":{}}}]}`, wantMessage: "rules[0].actions.mcpToolPolicy"},
		{name: "HTTP callout", profile: httpRule + `{"httpCallout":{}}}]}`, wantMessage: "only block and headerManipulation"},
		{name: "proxy action", profile: httpRule + `{"proxy":{}}}]}`, wantMessage: "only block and headerManipulation"},
		{name: "TLS action", profile: httpRule + `{"tls":{"action":"Deny"}}}]}`, wantMessage: "only block and headerManipulation"},
		{name: "rule audit", profile: httpRule + `{"block":{},"audit":[{"name":"requests","webhook":{"url":"https://audit.example.com/events"}}]}}]}`, wantMessage: "rules[0].actions.audit"},
		{name: "set Host", profile: httpRule + `{"headerManipulation":{"set":[{"name":"host","value":"api.example.com"}]}}}]}`, wantMessage: "Host cannot be modified"},
		{name: "remove Host", profile: httpRule + `{"headerManipulation":{"remove":["host"]}}}]}`, wantMessage: "Host cannot be modified"},
		{name: "header with line break", profile: httpRule + `{"headerManipulation":{"set":[{"name":"x-test","value":"value\r\n"}]}}}]}`, wantMessage: "contains a control character"},
		{name: "default block status", profile: httpRule + `{"block":{}}}]}`, wantProfile: httpRule + `{"block":{"statusCode":403}}}]}`},
		{name: "reserved TCP rule name", profile: `{"tcpRules":[{"name":"agentio-e2b-user","match":[{}],"action":"Allow"}]}`, wantMessage: "invalid or reserved name"},
		{name: "unknown TCP action", profile: `{"tcpRules":[{"name":"egress","match":[{}],"action":"Reject"}]}`, wantMessage: "action must be Allow or Deny"},
		{name: "TCP rule missing match", profile: `{"tcpRules":[{"name":"egress","action":"Deny"}]}`, wantMessage: "match must contain at least one clause"},
		{name: "IPv4 and IPv6 matches", profile: `{"tcpRules":[{"name":"allow-api","match":[{"cidrs":["192.0.2.1","2001:db8::/32"],"ports":[443]}],"action":"Allow"}]}`},
		{name: "invalid CIDR", profile: `{"tcpRules":[{"name":"deny","match":[{"cidrs":["bad"]}],"action":"Deny"}]}`, wantMessage: "invalid IP or CIDR"},
		{name: "invalid port", profile: `{"tcpRules":[{"name":"deny","match":[{"ports":[0]}],"action":"Deny"}]}`, wantMessage: "outside 1-65535"},
		{name: "null match", profile: `{"tcpRules":[{"name":"allow","match":[null],"action":"Allow"}]}`, wantMessage: "expected an object"},
		{name: "duplicate name", profile: `{"tcpRules":[{"name":"same","match":[{}],"action":"Allow"},{"name":"same","match":[{}],"action":"Deny"}]}`, wantMessage: "duplicate name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metadata := map[string]string{securityProfileMetadataKey: tt.profile, models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True}
			if tt.legacy != "" {
				metadata[models.ExtensionKeySecurityRules] = tt.legacy
			}
			created, apiErr := ctrl.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: template, Metadata: metadata, Network: tt.network, AllowInternetAccess: tt.internet,
			}, nil, adminTestUser()))
			if tt.wantMessage == "" {
				require.Nil(t, apiErr)
				wantProfile := tt.profile
				if tt.wantProfile != "" {
					wantProfile = tt.wantProfile
				}
				sandbox := GetSandbox(t, created.Body.SandboxID, client)
				require.JSONEq(t, wantProfile, sandbox.Annotations[agentsv1alpha1.AnnotationSecurityProfile])
				return
			}
			require.NotNil(t, apiErr)
			require.Equal(t, http.StatusBadRequest, apiErr.Code)
			require.Contains(t, apiErr.Message, tt.wantMessage)
		})
	}
}

func TestParseCreateSandboxRequest(t *testing.T) {
	ctrl, _, teardown := Setup(t)
	defer teardown()

	for _, tt := range []struct {
		name string
		body string
		want *bool
	}{
		{name: "memory persistence inherited", body: `{"templateID":"t1"}`},
		{name: "memory persistence enabled", body: `{"templateID":"t1","autoPauseMemory":true}`, want: ptr.To(true)},
		{name: "memory persistence disabled", body: `{"templateID":"t1","autoPauseMemory":false}`, want: ptr.To(false)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v2/sandboxes", strings.NewReader(tt.body))
			got, apiErr := ctrl.parseCreateSandboxRequest(req)
			require.Nil(t, apiErr)
			assert.Equal(t, tt.want, got.AutoPauseMemory)
		})
	}

	t.Run("invalid json", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader("{"))
		_, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		assert.NotEmpty(t, apiErr.Message)
	})

	t.Run("invalid extension", func(t *testing.T) {
		body := `{
			"templateID":"t1",
			"metadata":{
				"` + models.ExtensionKeyClaimWithCPULimit + `":"bad"
			}
		}`
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
		_, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		assert.Contains(t, apiErr.Message, "Bad extension param")
	})

	t.Run("unqualified metadata key", func(t *testing.T) {
		body := `{
			"templateID":"t1",
			"metadata":{"bad/key/":"v"}
		}`
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
		_, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		assert.Contains(t, apiErr.Message, "Unqualified metadata key")
	})

	t.Run("forbidden metadata key prefix", func(t *testing.T) {
		// covers both blacklisted prefixes, including the reserved claim-method key
		for _, key := range []string{v1alpha1.E2BPrefix + "custom-key", agentsv1alpha1.LabelSandboxClaimMethod} {
			raw, err := json.Marshal(models.NewSandboxRequest{
				TemplateID: "t1",
				Metadata:   map[string]string{key: "v"},
			})
			require.NoError(t, err)

			req := httptest.NewRequest(http.MethodPost, "/sandboxes", bytes.NewReader(raw))
			_, apiErr := ctrl.parseCreateSandboxRequest(req)
			require.NotNil(t, apiErr, "key %s", key)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, "Forbidden metadata key")
		}
	})

	t.Run("timeout defaults when omitted", func(t *testing.T) {
		raw, err := json.Marshal(models.NewSandboxRequest{
			TemplateID: "t1",
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", bytes.NewReader(raw))

		got, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.Nil(t, apiErr)
		assert.Equal(t, models.DefaultTimeoutSeconds, got.Timeout)
	})

	t.Run("timeout out of range", func(t *testing.T) {
		raw, err := json.Marshal(models.NewSandboxRequest{
			TemplateID: "t1",
			Timeout:    ctrl.maxTimeout + 1,
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", bytes.NewReader(raw))

		_, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		assert.Contains(t, apiErr.Message, "timeout should between")
	})

	t.Run("valid volumeMounts", func(t *testing.T) {
		body := `{
			"templateID":"t1",
			"volumeMounts":[
				{"name":"pv-nas-001","path":"/data"},
				{"name":"pv-oss-002","path":"/models"}
			]
		}`
		ctrl := &Controller{maxTimeout: 3600}
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
		got, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.Nil(t, apiErr)
		require.Len(t, got.VolumeMounts, 2)
		assert.Equal(t, "pv-nas-001", got.VolumeMounts[0].Name)
		assert.Equal(t, "/data", got.VolumeMounts[0].Path)
		assert.Equal(t, "pv-oss-002", got.VolumeMounts[1].Name)
		assert.Equal(t, "/models", got.VolumeMounts[1].Path)
		// CSI mount configs are merged later by mergeVolumeMounts, which
		// resolves volume names to volume IDs.
		assert.Empty(t, got.Extensions.CSIMount.MountConfigs)
	})

	t.Run("autoResume parsed from JSON body", func(t *testing.T) {
		body := `{
			"templateID":"t1",
			"autoResume":{"enabled":true}
		}`
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
		got, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.Nil(t, apiErr)
		assert.True(t, got.AutoResume.Enabled)
	})

	t.Run("autoResume absent defaults to disabled", func(t *testing.T) {
		body := `{"templateID":"t1"}`
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
		got, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.Nil(t, apiErr)
		assert.False(t, got.AutoResume.Enabled)
	})

	t.Run("volumeMounts with empty name", func(t *testing.T) {
		body := `{
			"templateID":"t1",
			"volumeMounts":[
				{"name":"","path":"/data"}
			]
		}`
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
		_, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		assert.Contains(t, apiErr.Message, "volumeMounts[0].name cannot be empty")
	})

	t.Run("volumeMounts with invalid path", func(t *testing.T) {
		body := `{
			"templateID":"t1",
			"volumeMounts":[
				{"name":"pv-001","path":"invalid/path"}
			]
		}`
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
		_, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		assert.Contains(t, apiErr.Message, "volumeMounts[0].path is invalid: mount point must start with '/'")
	})

	t.Run("volumeMounts with duplicate paths", func(t *testing.T) {
		body := `{
			"templateID":"t1",
			"volumeMounts":[
				{"name":"pv-001","path":"/data"},
				{"name":"pv-002","path":"/data"}
			]
		}`
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
		_, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		assert.Contains(t, apiErr.Message, `volumeMounts[1].path "/data" is duplicated`)
	})

	t.Run("empty volumeMounts array", func(t *testing.T) {
		body := `{
			"templateID":"t1",
			"volumeMounts":[]
		}`
		req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(body))
		got, apiErr := ctrl.parseCreateSandboxRequest(req)
		require.Nil(t, apiErr)
		assert.Empty(t, got.VolumeMounts)
		assert.Empty(t, got.Extensions.CSIMount.MountConfigs)
	})
}

func TestMergeVolumeMounts(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}

	// Volumes are referenced by name in volumeMounts; the merge must resolve
	// them to volume IDs (the underlying PV names).
	fc := getTestCRClient(controller)
	for _, pvc := range []*corev1.PersistentVolumeClaim{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "harness-data",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					v1alpha1.AnnotationOwner: user.ID.String(),
				},
			},
			Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-data-001"},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "model-weights",
				Namespace: "sandbox-system",
				Annotations: map[string]string{
					v1alpha1.AnnotationOwner: user.ID.String(),
				},
			},
			Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-models-002"},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		},
	} {
		require.NoError(t, fc.Create(t.Context(), pvc))
	}
	// A PV without a bound PVC is not a volume and must not resolve.
	require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-unclaimed"},
	}))
	// A PVC that has not bound a PV yet is not a volume and must not resolve.
	require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pending-volume",
			Namespace: "sandbox-system",
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: user.ID.String(),
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
	}))

	tests := []struct {
		name        string
		body        string
		wantConfigs []agentsv1alpha1.CSIMountConfig
		expectError string
		errorCode   int
	}{
		{
			name: "volume names resolve to volume IDs on append",
			body: `{
				"templateID":"t1",
				"volumeMounts":[
					{"name":"harness-data","path":"/data"},
					{"name":"model-weights","path":"/models"}
				]
			}`,
			wantConfigs: []agentsv1alpha1.CSIMountConfig{
				{PvName: "pv-data-001", MountPath: "/data"},
				{PvName: "pv-models-002", MountPath: "/models"},
			},
		},
		{
			name: "merge with single csi volume metadata",
			body: `{
				"templateID":"t1",
				"metadata":{
					"` + models.ExtensionKeyClaimWithCSIMount_VolumeName + `":"oss-pv-sandbox-system",
					"` + models.ExtensionKeyClaimWithCSIMount_MountPoint + `":"/data-oss",
					"` + models.ExtensionKeyClaimWithCSIMount_SubPath + `":"data-subPath"
				},
				"volumeMounts":[
					{"name":"model-weights","path":"/volume-path"}
				]
			}`,
			wantConfigs: []agentsv1alpha1.CSIMountConfig{
				{PvName: "oss-pv-sandbox-system", MountPath: "/data-oss", SubPath: "data-subPath"},
				{PvName: "pv-models-002", MountPath: "/volume-path"},
			},
		},
		{
			name: "conflict on same mountPath keeps metadata",
			body: `{
				"templateID":"t1",
				"metadata":{"` + models.ExtensionKeyClaimWithCSIMount_MountConfig + `":` + fmt.Sprintf("%q", `[{"pvName":"metadata-pv","mountPath":"/data","subPath":"sub","readOnly":true}]`) + `},
				"volumeMounts":[
					{"name":"harness-data","path":"/data"},
					{"name":"model-weights","path":"/models"}
				]
			}`,
			wantConfigs: []agentsv1alpha1.CSIMountConfig{
				{PvName: "metadata-pv", MountPath: "/data", SubPath: "sub", ReadOnly: true},
				{PvName: "pv-models-002", MountPath: "/models"},
			},
		},
		{
			name: "metadata without pvName borrows resolved volume ID",
			body: `{
				"templateID":"t1",
				"metadata":{"` + models.ExtensionKeyClaimWithCSIMount_MountConfig + `":` + fmt.Sprintf("%q", `[{"mountPath":"/data","subPath":"sub","readOnly":true}]`) + `},
				"volumeMounts":[
					{"name":"harness-data","path":"/data"}
				]
			}`,
			wantConfigs: []agentsv1alpha1.CSIMountConfig{
				{PvName: "pv-data-001", MountPath: "/data", SubPath: "sub", ReadOnly: true},
			},
		},
		{
			name: "metadata without pvName mixes backfill and appended paths",
			body: `{
				"templateID":"t1",
				"metadata":{"` + models.ExtensionKeyClaimWithCSIMount_MountConfig + `":` + fmt.Sprintf("%q", `[{"mountPath":"/data"},{"pvName":"metadata-pv","mountPath":"/models"}]`) + `},
				"volumeMounts":[
					{"name":"harness-data","path":"/data"},
					{"name":"model-weights","path":"/extra"}
				]
			}`,
			wantConfigs: []agentsv1alpha1.CSIMountConfig{
				{PvName: "pv-data-001", MountPath: "/data"},
				{PvName: "metadata-pv", MountPath: "/models"},
				{PvName: "pv-models-002", MountPath: "/extra"},
			},
		},
		{
			name: "PV without PVC is not resolvable as a volume name",
			body: `{
				"templateID":"t1",
				"volumeMounts":[
					{"name":"pv-unclaimed","path":"/data"}
				]
			}`,
			expectError: `volume "pv-unclaimed" not found`,
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "unknown volume name rejected",
			body: `{
				"templateID":"t1",
				"volumeMounts":[
					{"name":"no-such-volume","path":"/data"}
				]
			}`,
			expectError: `volume "no-such-volume" not found`,
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "unbound PVC name rejected",
			body: `{
				"templateID":"t1",
				"volumeMounts":[
					{"name":"pending-volume","path":"/data"}
				]
			}`,
			expectError: `volume "pending-volume" not found`,
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "metadata without pvName cannot borrow an unbound volume",
			body: `{
				"templateID":"t1",
				"metadata":{"` + models.ExtensionKeyClaimWithCSIMount_MountConfig + `":` + fmt.Sprintf("%q", `[{"mountPath":"/data"}]`) + `},
				"volumeMounts":[
					{"name":"pending-volume","path":"/data"}
				]
			}`,
			expectError: `volume "pending-volume" not found`,
			errorCode:   http.StatusBadRequest,
		},
		{
			name: "metadata without pvName and no matching mount rejected",
			body: `{
				"templateID":"t1",
				"metadata":{"` + models.ExtensionKeyClaimWithCSIMount_MountConfig + `":` + fmt.Sprintf("%q", `[{"mountPath":"/data","subPath":"sub"}]`) + `},
				"volumeMounts":[
					{"name":"harness-data","path":"/other"}
				]
			}`,
			expectError: `csi mount config at mountPath "/data" has no pvName and no matching volumeMount`,
			errorCode:   http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/sandboxes", strings.NewReader(tt.body))
			got, apiErr := controller.parseCreateSandboxRequest(req)
			require.Nil(t, apiErr)
			apiErr = controller.mergeVolumeMounts(t.Context(), &got, user)
			if tt.expectError != "" {
				require.NotNil(t, apiErr)
				assert.Equal(t, tt.errorCode, apiErr.Code)
				assert.Contains(t, apiErr.Message, tt.expectError)
				return
			}
			require.Nil(t, apiErr)
			assert.Equal(t, tt.wantConfigs, got.Extensions.CSIMount.MountConfigs)
		})
	}
}

func TestValidateCSIMountOwners(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()
	user, err := controller.keys.CreateKey(t.Context(), adminTestUser(), keys.CreateKeyOptions{Name: "test-user"})
	require.NoError(t, err)
	refreshKeyStorageForTest(t, controller)
	foreignOwner := uuid.New().String()
	for _, volume := range []struct {
		name      string
		namespace string
		volumeID  string
		owner     *string
	}{
		{name: "owned", namespace: "sandbox-system", volumeID: "pv-owned", owner: ptr.To(user.ID.String())},
		{name: "foreign", namespace: "sandbox-system", volumeID: "pv-foreign", owner: &foreignOwner},
		{name: "unowned", namespace: "sandbox-system", volumeID: "pv-unowned"},
		{name: "empty-owner", namespace: "sandbox-system", volumeID: "pv-empty-owner", owner: ptr.To("")},
		{name: "key-value-owner", namespace: "sandbox-system", volumeID: "pv-key-value-owner", owner: &user.Key},
		{name: "admin-owned", namespace: "sandbox-system", volumeID: "pv-admin-owned", owner: ptr.To(keys.AdminKeyID.String())},
		{name: "owned", namespace: "other-team", volumeID: "pv-owned-other-team", owner: ptr.To(user.ID.String())},
		{name: "foreign", namespace: "other-team", volumeID: "pv-foreign-other-team", owner: &foreignOwner},
	} {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: volume.name, Namespace: volume.namespace},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: volume.volumeID},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		if volume.owner != nil {
			pvc.Annotations = map[string]string{v1alpha1.AnnotationOwner: *volume.owner}
		}
		require.NoError(t, fc.Create(t.Context(), pvc))
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: volume.volumeID},
			Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{
				Namespace: pvc.Namespace, Name: pvc.Name, UID: pvc.UID,
			}},
		}
		require.NoError(t, fc.Create(t.Context(), pv))
	}
	require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-standalone"},
	}))
	for idx := range 2 {
		require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("foreign-duplicate-%d", idx), Namespace: "sandbox-system",
				Annotations: map[string]string{v1alpha1.AnnotationOwner: foreignOwner},
			},
			Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-foreign-ambiguous"},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}))
	}

	for _, tt := range []struct {
		name         string
		volumeIDs    []string
		volumeMounts []models.VolumeMount
		errorCode    int
		expectError  string
	}{
		{name: "no mounts"},
		{name: "owner matches key ID", volumeIDs: []string{"pv-owned"}},
		{name: "no owner annotation", volumeIDs: []string{"pv-unowned"}},
		{name: "empty owner annotation", volumeIDs: []string{"pv-empty-owner"}},
		{name: "raw PV without PVC", volumeIDs: []string{"pv-standalone"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-standalone" not found`},
		{name: "missing volume", volumeIDs: []string{"pv-missing"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-missing" not found`},
		{name: "owner matches in another namespace", volumeIDs: []string{"pv-owned-other-team"}},
		{name: "foreign owner", volumeIDs: []string{"pv-foreign"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-foreign" not found`},
		{name: "all foreign PVCs hide ambiguous binding", volumeIDs: []string{"pv-foreign-ambiguous"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-foreign-ambiguous" not found`},
		{name: "owner must match key ID not key value", volumeIDs: []string{"pv-key-value-owner"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-key-value-owner" not found`},
		{name: "admin-owned volume has no exemption", volumeIDs: []string{"pv-admin-owned"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-admin-owned" not found`},
		{name: "foreign owner in another namespace", volumeIDs: []string{"pv-foreign-other-team"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-foreign-other-team" not found`},
		{name: "all mounts are checked", volumeIDs: []string{"pv-unowned", "pv-owned", "pv-foreign"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-foreign" not found`},
		{
			name: "metadata cannot override an owned volume with a foreign volume", volumeIDs: []string{"pv-foreign"},
			volumeMounts: []models.VolumeMount{{Name: "owned", Path: "/data-0"}},
			errorCode:    http.StatusBadRequest, expectError: `volume "pv-foreign" not found`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mounts := make([]v1alpha1.CSIMountConfig, 0, len(tt.volumeIDs))
			for idx, volumeID := range tt.volumeIDs {
				mounts = append(mounts, v1alpha1.CSIMountConfig{PvName: volumeID, MountPath: fmt.Sprintf("/data-%d", idx)})
			}
			raw, err := json.Marshal(mounts)
			require.NoError(t, err)
			request := models.NewSandboxRequest{
				TemplateID:   "test-template",
				VolumeMounts: tt.volumeMounts,
				Metadata:     map[string]string{models.ExtensionKeyClaimWithCSIMount_MountConfig: string(raw)},
			}
			parsed, apiErr := controller.parseCreateSandboxRequest(NewRequest(t, nil, request, nil, user))
			require.Nil(t, apiErr)
			require.Nil(t, controller.mergeVolumeMounts(t.Context(), &parsed, user))
			ownerErr := controller.manager.ValidateVolumeMountOwners(t.Context(), tt.volumeIDs, user.ID.String())
			if ownerErr != nil {
				apiErr = mapInfraErrorToApiError(ownerErr)
			}
			if tt.expectError == "" {
				require.Nil(t, apiErr)
				assert.Equal(t, mounts, parsed.Extensions.CSIMount.MountConfigs)
				return
			}
			require.NotNil(t, apiErr)
			assert.Equal(t, tt.errorCode, apiErr.Code)
			assert.Contains(t, apiErr.Message, tt.expectError)

			req := NewRequest(t, nil, request, nil, user)
			req.Method = http.MethodPost
			req.URL.Path = "/sandboxes"
			req.Header.Set(models.HeaderApiKey, user.Key)
			ctx, checkErr := controller.CheckApiKey(req.Context(), req)
			require.Nil(t, checkErr)
			_, createErr := controller.CreateSandbox(req.WithContext(ctx))
			require.NotNil(t, createErr)
			assert.Equal(t, apiErr, createErr)
		})
	}
	sandboxes := &v1alpha1.SandboxList{}
	require.NoError(t, fc.List(t.Context(), sandboxes))
	assert.Empty(t, sandboxes.Items)
}

func TestCreateSandboxCSIMountFilteredPVC(t *testing.T) {
	for _, tt := range []struct {
		name      string
		scope     cache.CacheScope
		namespace string
	}{
		{name: "namespace filter", scope: cache.CacheScope{SandboxNamespace: "sandbox-system"}, namespace: "other-team"},
		{name: "label filter", scope: cache.CacheScope{SandboxLabelSelector: "pool=test"}, namespace: "sandbox-system"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			controller, fc, teardown := setupWithInfraCache(t, nil, false, func(p cache.Provider) cache.Provider {
				byObject, err := cache.BuildCacheConfig(tt.scope)
				require.NoError(t, err)
				for obj, cfg := range byObject {
					if _, ok := obj.(*corev1.PersistentVolumeClaim); !ok {
						continue
					}
					visible := func(obj ctrlclient.Object) bool {
						if cfg.Namespaces != nil {
							if _, ok := cfg.Namespaces[obj.GetNamespace()]; !ok {
								return false
							}
						}
						return cfg.Label == nil || cfg.Label.Matches(labels.Set(obj.GetLabels()))
					}
					filtered := interceptor.NewClient(p.GetClient().(ctrlclient.WithWatch), interceptor.Funcs{
						Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
							if _, ok := obj.(*corev1.PersistentVolumeClaim); ok && cfg.Namespaces != nil {
								if _, watched := cfg.Namespaces[key.Namespace]; !watched {
									return fmt.Errorf("unable to get: %v because of unknown namespace for the cache", key)
								}
							}
							if err := c.Get(ctx, key, obj, opts...); err != nil {
								return err
							}
							if _, ok := obj.(*corev1.PersistentVolumeClaim); ok && !visible(obj) {
								return apierrors.NewNotFound(corev1.Resource("persistentvolumeclaims"), key.Name)
							}
							return nil
						},
						List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
							if err := c.List(ctx, list, opts...); err != nil {
								return err
							}
							if pvcs, ok := list.(*corev1.PersistentVolumeClaimList); ok {
								items := pvcs.Items[:0]
								for idx := range pvcs.Items {
									if visible(&pvcs.Items[idx]) {
										items = append(items, pvcs.Items[idx])
									}
								}
								pvcs.Items = items
							}
							return nil
						},
					})
					return &listFailingCacheProvider{Provider: p, client: filtered}
				}
				t.Fatal("PVC cache configuration not found")
				return p
			})
			defer teardown()

			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "foreign", Namespace: tt.namespace,
					Annotations: map[string]string{v1alpha1.AnnotationOwner: uuid.New().String()},
				},
				Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-foreign"},
				Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
			}
			require.NoError(t, fc.Create(t.Context(), pvc))
			require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pv-foreign"},
				Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{
					Namespace: pvc.Namespace, Name: pvc.Name, UID: pvc.UID,
				}},
			}))
			request := models.NewSandboxRequest{
				TemplateID: "test-template",
				Metadata: map[string]string{
					models.ExtensionKeyClaimWithCSIMount_MountConfig: `[{"pvName":"pv-foreign","mountPath":"/data"}]`,
				},
			}
			instance := controller.manager.GetInfra().(*sandboxcr.Infra)
			var apiReads int
			var readErr error
			instance.APIReader = interceptor.NewClient(fc.(ctrlclient.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
					assert.IsType(t, &corev1.PersistentVolumeClaim{}, obj)
					assert.Equal(t, ctrlclient.ObjectKeyFromObject(pvc), key)
					apiReads++
					if readErr != nil {
						return readErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(context.Context, ctrlclient.WithWatch, ctrlclient.ObjectList, ...ctrlclient.ListOption) error {
					t.Fatal("unexpected APIReader.List")
					return nil
				},
			})
			user := adminTestUser()
			for _, tc := range []struct {
				name      string
				owner     string
				readErr   error
				claimUID  types.UID
				prebound  bool
				errorCode int
			}{
				{name: "foreign owner is rejected", owner: uuid.New().String(), errorCode: http.StatusBadRequest},
				{name: "foreign prebound claim is rejected", owner: uuid.New().String(), prebound: true, errorCode: http.StatusBadRequest},
				{name: "matching owner is returned", owner: user.ID.String()},
				{name: "matching prebound claim is rejected", owner: user.ID.String(), prebound: true, errorCode: http.StatusBadRequest},
				{name: "unowned volume is allowed"},
				{name: "read failure rejects creation", owner: user.ID.String(), readErr: apierrors.NewInternalError(fmt.Errorf("injected PVC read failure")), errorCode: http.StatusInternalServerError},
				{name: "inconsistent binding rejects creation", owner: user.ID.String(), claimUID: "previous-claim", errorCode: http.StatusInternalServerError},
				{name: "foreign owner is denied before inconsistent binding", owner: uuid.New().String(), claimUID: "previous-claim", errorCode: http.StatusBadRequest},
			} {
				t.Run(tc.name, func(t *testing.T) {
					pvc.Annotations = map[string]string{v1alpha1.AnnotationOwner: tc.owner}
					pvc.Spec.VolumeName = "pv-foreign"
					pvc.Status.Phase = corev1.ClaimBound
					if tc.prebound {
						pvc.Spec.VolumeName = ""
						pvc.Status.Phase = corev1.ClaimPending
					}
					require.NoError(t, fc.Update(t.Context(), pvc))
					pv := &corev1.PersistentVolume{}
					require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKey{Name: "pv-foreign"}, pv))
					pv.Spec.ClaimRef.UID = pvc.UID
					if tc.claimUID != "" {
						pv.Spec.ClaimRef.UID = tc.claimUID
					}
					require.NoError(t, fc.Update(t.Context(), pv))
					apiReads, readErr = 0, tc.readErr
					volume, err := controller.manager.GetVolume(t.Context(), "", "pv-foreign", user.ID.String())
					assert.Equal(t, 1, apiReads)
					foreign := tc.owner != "" && tc.owner != user.ID.String()
					if tc.readErr != nil || tc.claimUID != "" || tc.prebound || foreign {
						require.Error(t, err)
					} else {
						require.NoError(t, err)
					}
					if tc.readErr == nil && !foreign {
						require.NotNil(t, volume)
						assert.Equal(t, tc.owner, volume.Owner)
					} else {
						assert.Nil(t, volume)
					}
					req := NewRequest(t, nil, request, nil, user)
					req.Method = http.MethodPost
					req.URL.Path = "/sandboxes"
					req.Header.Set(models.HeaderApiKey, user.Key)
					ctx, apiErr := controller.CheckApiKey(req.Context(), req)
					require.Nil(t, apiErr)
					if tc.errorCode == 0 {
						require.NoError(t, controller.manager.ValidateVolumeMountOwners(t.Context(), []string{"pv-foreign"}, user.ID.String()))
					} else {
						_, apiErr = controller.CreateSandbox(req.WithContext(ctx))
						require.NotNil(t, apiErr)
						assert.Equal(t, tc.errorCode, apiErr.Code)
						if tc.errorCode == http.StatusBadRequest {
							assert.Contains(t, apiErr.Message, `volume "pv-foreign" not found`)
						} else {
							assert.Contains(t, apiErr.Message, "Failed to validate CSI volume ownership")
						}
					}
					assert.Equal(t, 2, apiReads)
				})
			}
		})
	}
}

// listFailingCacheProvider overrides only GetClient so Infra reads hit the
// injected client while every other cache behavior stays real.
type listFailingCacheProvider struct {
	cache.Provider
	client ctrlclient.Client
}

func (p *listFailingCacheProvider) GetClient() ctrlclient.Client { return p.client }

func TestMergeVolumeMountsListVolumesError(t *testing.T) {
	controller, _, teardown := setupWithInfraCache(t, nil, false, func(p cache.Provider) cache.Provider {
		failingClient := interceptor.NewClient(p.GetClient().(ctrlclient.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
				if _, ok := obj.(*corev1.PersistentVolume); ok {
					return apierrors.NewInternalError(fmt.Errorf("injected PV read failure"))
				}
				return c.Get(ctx, key, obj, opts...)
			},
			List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
				if _, ok := list.(*corev1.PersistentVolumeClaimList); ok {
					return apierrors.NewInternalError(fmt.Errorf("injected PVC list failure"))
				}
				return c.List(ctx, list, opts...)
			},
		})
		return &listFailingCacheProvider{Provider: p, client: failingClient}
	})
	defer teardown()

	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "test-user",
	}
	request := &models.NewSandboxRequest{
		VolumeMounts: []models.VolumeMount{{Name: "harness-data", Path: "/data"}},
	}
	apiErr := controller.mergeVolumeMounts(t.Context(), request, user)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusInternalServerError, apiErr.Code)
	assert.Contains(t, apiErr.Message, "Failed to list volumes")

	t.Run("CSI ownership lookup failure rejects creation", func(t *testing.T) {
		request := models.NewSandboxRequest{
			TemplateID: "test-template",
			Metadata: map[string]string{
				models.ExtensionKeyClaimWithCSIMount_MountConfig: `[{"pvName":"test-pv","mountPath":"/data"}]`,
			},
		}
		req := NewRequest(t, nil, request, nil, user)
		req.Method = http.MethodPost
		req.URL.Path = "/sandboxes"
		req.Header.Set(models.HeaderApiKey, user.Key)
		ctx, apiErr := controller.CheckApiKey(req.Context(), req)
		require.Nil(t, apiErr)
		_, apiErr = controller.CreateSandbox(req.WithContext(ctx))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusInternalServerError, apiErr.Code)
		assert.Contains(t, apiErr.Message, "Failed to validate CSI volume ownership")
	})
}

func TestBasicSandboxCreateModifier(t *testing.T) {
	tests := []struct {
		name                   string
		request                models.NewSandboxRequest
		initialLabels          map[string]string
		initialWakeRule        *agentsv1alpha1.IngressTrafficRule
		maxTimeout             int
		expectAnnotations      map[string]string
		expectLabels           map[string]string
		expectWakeRule         bool
		expectWakePauseTimeout time.Duration
	}{
		{
			name: "metadata propagated to annotations",
			request: models.NewSandboxRequest{
				TemplateID: "t1",
				Timeout:    300,
				Metadata:   map[string]string{"user-key": "user-val"},
			},
			maxTimeout:        3600,
			expectAnnotations: map[string]string{"user-key": "user-val"},
		},
		{
			name: "returnPodIP extension sets annotation",
			request: models.NewSandboxRequest{
				TemplateID: "t1",
				Timeout:    300,
				Extensions: models.NewSandboxRequestExtension{ReturnPodIP: true},
			},
			maxTimeout: 3600,
			expectAnnotations: map[string]string{
				models.ExtensionKeyReturnPodIP: agentsv1alpha1.True,
			},
		},
		{
			name: "labels propagated from extensions",
			request: models.NewSandboxRequest{
				TemplateID: "t1",
				Timeout:    300,
				Extensions: models.NewSandboxRequestExtension{
					Labels: map[string]string{"env": "test"},
				},
			},
			maxTimeout:   3600,
			expectLabels: map[string]string{"env": "test"},
		},
		{
			// Auto-pause sandboxes get the request timeout as the wake rule's
			// PauseTimeout, so a traffic wake re-arms auto-pause with it.
			name: "autoResume enabled sets wake rule with request timeout",
			request: models.NewSandboxRequest{
				TemplateID: "t1",
				Timeout:    300,
				AutoPause:  true,
				AutoResume: models.SandboxAutoResumeConfig{Enabled: true},
			},
			maxTimeout:             3600,
			expectWakeRule:         true,
			expectWakePauseTimeout: 300 * time.Second,
		},
		{
			// Never-timeout sandboxes never carry a PauseTime, so the wake
			// rule gets no PauseTimeout and a wake must not re-arm auto-pause.
			name: "autoResume enabled never-timeout sets wake rule without pause timeout",
			request: models.NewSandboxRequest{
				TemplateID: "t1",
				Timeout:    300,
				AutoPause:  true,
				AutoResume: models.SandboxAutoResumeConfig{Enabled: true},
				Extensions: models.NewSandboxRequestExtension{NeverTimeout: true},
			},
			maxTimeout:     3600,
			expectWakeRule: true,
		},
		{
			// An existing wake rule is replaced by the rule for this request.
			name: "autoResume enabled replaces an existing wake rule",
			request: models.NewSandboxRequest{
				TemplateID: "t1",
				Timeout:    300,
				AutoPause:  true,
				AutoResume: models.SandboxAutoResumeConfig{Enabled: true},
			},
			initialWakeRule: &agentsv1alpha1.IngressTrafficRule{
				PauseTimeout: &metav1.Duration{Duration: 999 * time.Second},
			},
			maxTimeout:             3600,
			expectWakeRule:         true,
			expectWakePauseTimeout: 300 * time.Second,
		},
		{
			// Shutdown-only lifecycle: the wake rule applies regardless; the
			// gateway never injects a PauseTime into non-auto-pause sandboxes,
			// so the rule gets no PauseTimeout.
			name: "autoResume enabled without auto-pause sets wake rule",
			request: models.NewSandboxRequest{
				TemplateID: "t1",
				Timeout:    300,
				AutoPause:  false,
				AutoResume: models.SandboxAutoResumeConfig{Enabled: true},
			},
			initialWakeRule: &agentsv1alpha1.IngressTrafficRule{
				PauseTimeout: &metav1.Duration{Duration: 999 * time.Second},
			},
			maxTimeout:     3600,
			expectWakeRule: true,
		},
		{
			name: "autoResume disabled clears wake rule",
			request: models.NewSandboxRequest{
				TemplateID: "t1",
				Timeout:    300,
				AutoResume: models.SandboxAutoResumeConfig{Enabled: false},
			},
			maxTimeout: 3600,
		},
		{
			// An existing wake rule is removed when this request disables autoResume.
			name: "autoResume disabled clears an existing wake rule",
			request: models.NewSandboxRequest{
				TemplateID: "t1",
				Timeout:    300,
				AutoResume: models.SandboxAutoResumeConfig{Enabled: false},
			},
			initialWakeRule: &agentsv1alpha1.IngressTrafficRule{
				PauseTimeout: &metav1.Duration{Duration: 300 * time.Second},
			},
			maxTimeout: 3600,
		},
		{
			name: "autoResume absent clears wake rule",
			request: models.NewSandboxRequest{
				TemplateID: "t1",
				Timeout:    300,
			},
			maxTimeout: 3600,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockSbx := &sandboxcr.Sandbox{
				Sandbox: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
						Labels:    tt.initialLabels,
					},
				},
			}
			if tt.initialWakeRule != nil {
				mockSbx.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{
					Resume: &agentsv1alpha1.ResumePolicy{
						OnIngressTraffic: tt.initialWakeRule,
					},
				}
			}

			c := &Controller{maxTimeout: tt.maxTimeout}
			c.basicSandboxCreateModifier(context.Background(), mockSbx, tt.request)

			annotations := mockSbx.GetAnnotations()
			for k, v := range tt.expectAnnotations {
				got, ok := annotations[k]
				assert.True(t, ok, "expected annotation %q to exist", k)
				assert.Equal(t, v, got, "annotation %q value mismatch", k)
			}

			labels := mockSbx.GetLabels()
			for k, v := range tt.expectLabels {
				got, ok := labels[k]
				assert.True(t, ok, "expected label %q to exist", k)
				assert.Equal(t, v, got, "label %q value mismatch", k)
			}

			assert.Equal(t, tt.expectWakeRule, utils.WakeOnIngressTrafficEnabled(mockSbx.Sandbox))
			if tt.expectWakeRule {
				assert.Equal(t, tt.expectWakePauseTimeout, utils.WakeOnIngressTrafficPauseTimeout(mockSbx.Sandbox),
					"the wake rule PauseTimeout must reflect the caller-provided value")
			}
		})
	}
}

func TestMapInfraErrorToApiError(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		expectedCode int
	}{
		{
			name:         "ErrorBadRequest maps to 400",
			err:          managererrors.NewError(managererrors.ErrorBadRequest, "quota exceeded"),
			expectedCode: http.StatusBadRequest,
		},
		{
			name:         "ErrorNotFound maps to 400",
			err:          managererrors.NewError(managererrors.ErrorNotFound, "template not found"),
			expectedCode: http.StatusBadRequest,
		},
		{
			name:         "ErrorConflict maps to 409",
			err:          managererrors.NewError(managererrors.ErrorConflict, "sandbox already exists"),
			expectedCode: http.StatusConflict,
		},
		{
			name:         "ErrorInternal maps to 500",
			err:          managererrors.NewError(managererrors.ErrorInternal, "platform issue"),
			expectedCode: http.StatusInternalServerError,
		},
		{
			name:         "ErrorQuotaExceeded maps to 403",
			err:          managererrors.NewError(managererrors.ErrorQuotaExceeded, "api-key quota exceeded"),
			expectedCode: http.StatusForbidden,
		},
		{
			name:         "plain error maps to 500",
			err:          fmt.Errorf("some unknown error"),
			expectedCode: http.StatusInternalServerError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiErr := mapInfraErrorToApiError(tt.err)
			assert.Equal(t, tt.expectedCode, apiErr.Code)
			assert.Contains(t, apiErr.Message, tt.err.Error())
		})
	}
}

func TestCreateSandboxMemoryPersistence(t *testing.T) {
	// Reuse the existing create seam to simulate controller readiness for clones.
	originalCreate := sandboxcr.DefaultCreateSandbox
	sandboxcr.DefaultCreateSandbox = func(ctx context.Context, sbx *agentsv1alpha1.Sandbox, c ctrlclient.Client) (*agentsv1alpha1.Sandbox, error) {
		if sbx.Name == "" {
			sbx.Name = sbx.GenerateName + uuid.NewString()[:8]
		}
		created, err := originalCreate(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		created.Status = agentsv1alpha1.SandboxStatus{
			Phase:              agentsv1alpha1.SandboxRunning,
			ObservedGeneration: created.Generation,
			Conditions:         []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
			PodInfo:            agentsv1alpha1.PodInfo{PodIP: "1.2.3.4"},
		}
		if err := c.Status().Update(ctx, created); err != nil {
			return nil, err
		}
		return created, nil
	}
	t.Cleanup(func() { sandboxcr.DefaultCreateSandbox = originalCreate })

	for _, source := range []string{"pool", "clone"} {
		for _, tt := range []struct {
			name    string
			memory  *bool
			initial []string
			want    []string
		}{
			{name: "inherit", initial: []string{"ip", "memory", "filesystem"}, want: []string{"ip", "memory", "filesystem"}},
			{name: "enable", memory: ptr.To(true), initial: []string{"ip", "filesystem"}, want: []string{"ip", "filesystem", "memory"}},
			{name: "disable", memory: ptr.To(false), initial: []string{"ip", "memory", "filesystem"}, want: []string{"ip", "filesystem"}},
		} {
			t.Run(source+"/"+tt.name, func(t *testing.T) {
				controller, client, teardown := Setup(t)
				defer teardown()
				user := adminTestUser()
				templateID := "memory-policy"
				if source == "pool" {
					cleanup := CreateSandboxPool(t, controller, templateID, 1)
					defer cleanup()
					box := &agentsv1alpha1.Sandbox{}
					require.NoError(t, client.Get(t.Context(), types.NamespacedName{Namespace: Namespace, Name: templateID + "-0"}, box))
					box.Spec.PersistentContents = tt.initial
					require.NoError(t, client.Update(t.Context(), box))
					require.Eventually(t, func() bool {
						pool, err := controller.cache.ListSandboxesInPool(t.Context(), cache.ListSandboxesInPoolOptions{Namespace: Namespace, Pool: templateID})
						return err == nil && len(pool) == 1 && reflect.DeepEqual(pool[0].Spec.PersistentContents, tt.initial)
					}, time.Second, 10*time.Millisecond)
				} else {
					cleanup := CreateCheckpointAndTemplateInNamespace(t, controller, Namespace, "memory-template", templateID, user.ID.String(), "source-sandbox", "2024-07-01T00:00:01Z")
					defer cleanup()
					tmpl := &agentsv1alpha1.SandboxTemplate{}
					require.NoError(t, client.Get(t.Context(), types.NamespacedName{Namespace: Namespace, Name: "memory-template"}, tmpl))
					tmpl.Spec.PersistentContents = tt.initial
					require.NoError(t, client.Update(t.Context(), tmpl))
				}

				body := map[string]any{
					"templateID": templateID,
					"metadata":   map[string]string{models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True},
				}
				if tt.memory != nil {
					body["autoPauseMemory"] = *tt.memory
				}
				resp, apiErr := controller.CreateSandbox(NewRequest(t, nil, body, nil, user))
				require.Nil(t, apiErr)
				require.Equal(t, http.StatusCreated, resp.Code)
				assert.Equal(t, tt.want, GetSandbox(t, resp.Body.SandboxID, client).Spec.PersistentContents)
				if source == "clone" {
					stored := &agentsv1alpha1.SandboxTemplate{}
					require.NoError(t, client.Get(t.Context(), types.NamespacedName{Namespace: Namespace, Name: "memory-template"}, stored))
					assert.Equal(t, tt.initial, stored.Spec.PersistentContents)
				}
			})
		}
	}
}

func TestCreateSandboxWaitsForEitherSource(t *testing.T) {
	const templateID = "create-source"
	const cloneMessage = "InplaceUpdate is not supported for clone"
	const claimMessage = "sandbox-name and sandbox-generate-name are only supported for clone"
	for _, tt := range []struct {
		name          string
		template      bool
		checkpoint    bool
		templateErr   error
		checkpointErr error
		block         bool
		visibleAt     time.Duration
		deadline      time.Duration
		elapsed       time.Duration
		status        int
		message       string
	}{
		{name: "visible snapshot", checkpoint: true, status: 400, message: cloneMessage},
		{name: "visible template", template: true, status: 400, message: claimMessage},
		{name: "delayed snapshot with template read error", checkpoint: true, templateErr: fmt.Errorf("template cache unavailable"), visibleAt: 250 * time.Millisecond, elapsed: 300 * time.Millisecond, status: 400, message: cloneMessage},
		{name: "delayed snapshot", checkpoint: true, visibleAt: 250 * time.Millisecond, elapsed: 300 * time.Millisecond, status: 400, message: cloneMessage},
		{name: "delayed template with checkpoint read error", template: true, checkpointErr: fmt.Errorf("checkpoint cache unavailable"), visibleAt: 250 * time.Millisecond, elapsed: 300 * time.Millisecond, status: 400, message: claimMessage},
		{name: "delayed template", template: true, visibleAt: 250 * time.Millisecond, elapsed: 300 * time.Millisecond, status: 400, message: claimMessage},
		{name: "snapshot after last tick", checkpoint: true, visibleAt: 4950 * time.Millisecond, elapsed: 5 * time.Second, status: 400, message: cloneMessage},
		{name: "both absent", elapsed: 5 * time.Second, status: 400, message: "Template or Checkpoint not found"},
		{name: "request deadline", deadline: 250 * time.Millisecond, elapsed: 250 * time.Millisecond, status: 500, message: context.DeadlineExceeded.Error()},
		{name: "already expired request", deadline: -1, status: 500, message: context.DeadlineExceeded.Error()},
		{name: "lookup budget", block: true, elapsed: 6 * time.Second, status: 400, message: "Template or Checkpoint not found"},
		{name: "lookup budget with template read error", templateErr: fmt.Errorf("template cache unavailable"), block: true, elapsed: 6 * time.Second, status: 500, message: "Failed to check template"},
		{name: "lookup budget with checkpoint read error", checkpointErr: fmt.Errorf("checkpoint cache unavailable"), block: true, elapsed: 6 * time.Second, status: 500, message: "Failed to check checkpoint"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			controller, client, teardown := Setup(t)
			defer teardown()
			instance := controller.manager.GetInfra().(*sandboxcr.Infra)
			// Exercise the real cache lookup with an indexed fake store.
			instance.Cache = &templateLookupTestCache{
				Provider: instance.Cache.(*cachetest.Cache).Cache, templateErr: tt.templateErr, checkpointErr: tt.checkpointErr,
				block: tt.block,
			}
			synctest.Test(t, func(t *testing.T) {
				publish := func() {
					if tt.template {
						err := client.Create(t.Context(), &v1alpha1.SandboxSet{
							ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: templateID},
						})
						assert.NoError(t, err)
					}
					if tt.checkpoint {
						cp := &v1alpha1.Checkpoint{
							ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: "checkpoint"},
						}
						if assert.NoError(t, client.Create(t.Context(), cp)) {
							cp.Status = v1alpha1.CheckpointStatus{CheckpointId: templateID, Phase: v1alpha1.CheckpointSucceeded}
							assert.NoError(t, client.Status().Update(t.Context(), cp))
						}
					}
				}
				if tt.visibleAt == 0 {
					publish()
				} else {
					time.AfterFunc(tt.visibleAt, publish)
				}
				// The two extensions have distinct, existing branch-specific errors.
				// This observes source selection without creating a Sandbox.
				request := NewRequest(t, nil, models.NewSandboxRequest{
					TemplateID: templateID,
					Metadata: map[string]string{
						models.ExtensionKeySandboxName:    "new-sandbox",
						models.ExtensionKeyClaimWithImage: "test-image",
					},
				}, nil, adminTestUser())
				if tt.deadline != 0 {
					ctx, cancel := context.WithTimeout(request.Context(), tt.deadline)
					defer cancel()
					request = request.WithContext(ctx)
				}
				start := time.Now()
				_, apiErr := controller.CreateSandbox(request)
				require.NotNil(t, apiErr)
				assert.Equal(t, tt.status, apiErr.Code)
				assert.Equal(t, tt.message, apiErr.Message)
				assert.Equal(t, tt.elapsed, time.Since(start))
				if tt.deadline == 0 {
					assert.NoError(t, request.Context().Err())
				}
			})
		})
	}
}

type templateLookupTestCache struct {
	cache.Provider
	templateErr       error
	checkpointErr     error
	block             bool
	checkpointLookups int
}

func (c *templateLookupTestCache) PickSandboxSet(ctx context.Context, opts cache.PickSandboxSetOptions) (*v1alpha1.SandboxSet, error) {
	if c.templateErr != nil {
		return nil, c.templateErr
	}
	if c.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.Provider.PickSandboxSet(ctx, opts)
}

func (c *templateLookupTestCache) GetCheckpoint(ctx context.Context, opts cache.GetCheckpointOptions) (*v1alpha1.Checkpoint, error) {
	c.checkpointLookups++
	if c.checkpointErr != nil {
		return nil, c.checkpointErr
	}
	if c.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.Provider.GetCheckpoint(ctx, opts)
}

func TestCreateSandbox_TopLevelLookupErrors(t *testing.T) {
	for _, tt := range []struct {
		name          string
		templateErr   error
		checkpointErr error
		status        int
		message       string
	}{
		{
			name: "template lookup failure", templateErr: fmt.Errorf("template cache unavailable"),
			status: http.StatusInternalServerError, message: "Failed to check template",
		},
		{
			name: "checkpoint lookup failure", checkpointErr: context.DeadlineExceeded,
			status: http.StatusInternalServerError, message: "Failed to check checkpoint",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fakeQuota := &fakeQuotaManager{}
			controller, client, teardown := SetupWithQuota(t, fakeQuota)
			defer teardown()
			instance := controller.manager.GetInfra().(*sandboxcr.Infra)
			lookupCache := &templateLookupTestCache{
				Provider: instance.Cache, templateErr: tt.templateErr, checkpointErr: tt.checkpointErr,
			}
			instance.Cache = lookupCache
			user := quotaLimitedUser([]quotaspec.QuotaLimit{{
				Dimension: quotaspec.DimLimitsCPU,
				Scope:     quotaspec.ScopeRunning,
				Limit:     4000,
			}})

			synctest.Test(t, func(t *testing.T) {
				resp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
					TemplateID: "missing-template",
					Metadata: map[string]string{
						models.ExtensionKeySkipInitRuntime: v1alpha1.True,
					},
				}, nil, user))

				require.NotNil(t, apiErr)
				assert.Equal(t, tt.status, apiErr.Code)
				assert.Equal(t, tt.message, apiErr.Message)
				assert.Zero(t, resp.Code)
			})
			assert.Zero(t, fakeQuota.acquireCalls.Load())
			sandboxes := &v1alpha1.SandboxList{}
			require.NoError(t, client.List(t.Context(), sandboxes))
			assert.Empty(t, sandboxes.Items)
		})
	}
}

func TestCreateSandbox_MemoryOverridePropagatedToClaimedSandbox(t *testing.T) {
	fakeQuota := &fakeQuotaManager{}
	controller, client, teardown := SetupWithQuota(t, fakeQuota)
	defer teardown()

	cleanup := CreateSandboxPool(t, controller, "memory-override-tmpl", 1, CreateSandboxPoolOptions{
		CPURequest: "100m",
		Memory:     "128Mi",
	})
	defer cleanup()

	user := quotaLimitedUser([]quotaspec.QuotaLimit{{
		Dimension: quotaspec.DimSandboxCount,
		Scope:     quotaspec.ScopeRunning,
		Limit:     10,
	}})
	// Keep requests == limits so the resize preserves the pool's Guaranteed QoS
	// class; a request/limit split would change QoS and be rejected.
	resp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: "memory-override-tmpl",
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime:        v1alpha1.True,
			models.ExtensionKeyClaimWithMemoryRequest: "512Mi",
			models.ExtensionKeyClaimWithMemoryLimit:   "512Mi",
		},
	}, nil, user))

	require.Nil(t, apiErr)
	require.Equal(t, http.StatusCreated, resp.Code)
	require.NotNil(t, resp.Body)
	// The request must proceed past request parsing into the claim flow, so
	// quota acquisition happens exactly once (the old behavior rejected
	// memory overrides before quota was ever acquired).
	assert.Equal(t, int64(1), fakeQuota.acquireCalls.Load())

	claimed := GetSandbox(t, resp.Body.SandboxID, client)
	resources := claimed.Spec.Template.Spec.Containers[0].Resources
	assert.Equal(t, resource.MustParse("512Mi"), resources.Requests[corev1.ResourceMemory])
	assert.Equal(t, resource.MustParse("512Mi"), resources.Limits[corev1.ResourceMemory])
	// Unrelated resources must be preserved by the memory override.
	assert.Equal(t, resource.MustParse("100m"), resources.Requests[corev1.ResourceCPU])
}

func TestCreateSandbox_InvalidResourceOverrideReturns400(t *testing.T) {
	fakeQuota := &fakeQuotaManager{}
	controller, _, teardown := SetupWithQuota(t, fakeQuota)
	defer teardown()

	cleanup := CreateSandboxPool(t, controller, "invalid-override-tmpl", 1, CreateSandboxPoolOptions{
		CPURequest: "100m",
		Memory:     "256Mi",
	})
	defer cleanup()

	user := quotaLimitedUser([]quotaspec.QuotaLimit{{
		Dimension: quotaspec.DimSandboxCount,
		Scope:     quotaspec.ScopeRunning,
		Limit:     10,
	}})
	// A memory downscale is client input error and must map to HTTP 400,
	// not 500, and must not lock or consume the pooled sandbox.
	resp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: "invalid-override-tmpl",
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime:        v1alpha1.True,
			models.ExtensionKeyClaimWithMemoryRequest: "128Mi",
		},
	}, nil, user))

	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.Code)
	assert.Contains(t, apiErr.Message, "downscale")
	assert.Zero(t, resp.Code)
}

func quotaLimitedUser(limits []quotaspec.QuotaLimit) *models.CreatedTeamAPIKey {
	return &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  uuid.NewString(),
		Name: "limited",
		Team: models.AdminTeam(),
		QuotaSpec: &quotaspec.QuotaSpec{
			Limits: limits,
		},
	}
}

func createSandboxSetTemplateRefFixture(t *testing.T, controller *Controller, namespace, sandboxSetName, templateRefName, cpu, memory string) {
	t.Helper()
	fc := getTestCRClient(controller)

	sbt := &agentsv1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      templateRefName,
			Namespace: namespace,
			UID:       types.UID(uuid.NewString()),
		},
		Spec: agentsv1alpha1.SandboxTemplateSpec{
			Template: podTemplateWithLimits(cpu, memory),
		},
	}
	require.NoError(t, fc.Create(t.Context(), sbt))

	sbs := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxSetName,
			Namespace: namespace,
		},
		Spec: agentsv1alpha1.SandboxSetSpec{
			Replicas:    0,
			TemplateRef: &agentsv1alpha1.SandboxTemplateRef{Name: templateRefName},
		},
	}
	require.NoError(t, fc.Create(t.Context(), sbs))
}

func createSandboxSetWithoutTemplateRefFixture(t *testing.T, controller *Controller, namespace, sandboxSetName, templateRefName string) {
	t.Helper()
	fc := getTestCRClient(controller)

	sbs := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sandboxSetName,
			Namespace: namespace,
		},
		Spec: agentsv1alpha1.SandboxSetSpec{
			Replicas:    0,
			TemplateRef: &agentsv1alpha1.SandboxTemplateRef{Name: templateRefName},
		},
	}
	require.NoError(t, fc.Create(t.Context(), sbs))
}

func createCheckpointTemplateWithLimitsFixture(t *testing.T, controller *Controller, namespace, name, checkpointID, owner, sandboxID, creationTime, cpu, memory string) {
	t.Helper()
	fc := getTestCRClient(controller)
	createdAt, err := time.Parse(time.RFC3339, creationTime)
	require.NoError(t, err)

	sbt := &agentsv1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(uuid.NewString()),
		},
		Spec: agentsv1alpha1.SandboxTemplateSpec{
			Template: podTemplateWithLimits(cpu, memory),
		},
	}
	require.NoError(t, fc.Create(t.Context(), sbt))

	cp := &agentsv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			UID:               types.UID(uuid.NewString()),
			CreationTimestamp: metav1.NewTime(createdAt),
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxTemplate: name,
			},
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner:     owner,
				agentsv1alpha1.AnnotationSandboxID: sandboxID,
			},
		},
		Status: agentsv1alpha1.CheckpointStatus{
			Phase:        agentsv1alpha1.CheckpointSucceeded,
			CheckpointId: checkpointID,
		},
	}
	require.NoError(t, fc.Create(t.Context(), cp))
	require.NoError(t, fc.Status().Update(t.Context(), cp))
	require.Eventually(t, func() bool {
		_, err := controller.cache.GetCheckpoint(t.Context(), cache.GetCheckpointOptions{
			Namespace:    namespace,
			CheckpointID: checkpointID,
		})
		return err == nil
	}, time.Second, 10*time.Millisecond)
}

func podTemplateWithLimits(cpu, memory string) *corev1.PodTemplateSpec {
	return &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "main",
				Image: "test-image",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse(cpu),
						corev1.ResourceMemory: resource.MustParse(memory),
					},
				},
			}},
		},
	}
}

// TestBasicSandboxCreateModifier_PodLabels verifies that basicSandboxCreateModifier
// propagates request labels to both the Sandbox CR and the pod template, preserves
// labels that are already there, and never stamps sandbox identity labels: the
// controller owns LabelSandboxUID and LabelSandboxName on the generated pod, and a
// sandbox name is not bounded by the 63-character label-value limit.
func TestBasicSandboxCreateModifier_PodLabels(t *testing.T) {
	tests := []struct {
		name              string
		existingLabels    map[string]string
		userLabels        map[string]string
		existingPodLabels map[string]string
	}{
		{
			name:              "accepts omitted request labels",
			existingLabels:    nil,
			userLabels:        nil,
			existingPodLabels: nil,
		},
		{
			name:              "propagates user labels",
			existingLabels:    nil,
			userLabels:        map[string]string{"team": "dev", "env": "staging"},
			existingPodLabels: nil,
		},
		{
			name:              "preserves existing labels",
			existingLabels:    map[string]string{"existing-cr-label": "value"},
			userLabels:        map[string]string{"team": "dev"},
			existingPodLabels: map[string]string{"app": "agent", "version": "v1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockSbx := &sandboxcr.Sandbox{
				Sandbox: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
						Labels:    tt.existingLabels,
					},
					Spec: agentsv1alpha1.SandboxSpec{},
				},
			}
			// Always initialize Spec.Template so MergePodLabels/SetPodLabels can store labels
			mockSbx.Spec.Template = &corev1.PodTemplateSpec{}
			if tt.existingPodLabels != nil {
				mockSbx.Spec.Template.Labels = tt.existingPodLabels
			}

			ctrl := &Controller{}
			request := models.NewSandboxRequest{
				Extensions: models.NewSandboxRequestExtension{
					NeverTimeout: true,
					Labels:       tt.userLabels,
				},
			}

			ctrl.basicSandboxCreateModifier(context.Background(), mockSbx, request)

			crLabels := mockSbx.GetLabels()
			require.NotNil(t, crLabels, "sandbox CR labels should not be nil after modifier")
			assert.NotContains(t, crLabels, agentsv1alpha1.LabelSandboxName,
				"LabelSandboxName should not be set on sandbox CR labels")

			// Verify user-provided labels are set on sandbox CR metadata labels
			for k, v := range tt.userLabels {
				assert.Equal(t, v, crLabels[k], "user label %q should be on sandbox CR labels", k)
			}

			// Verify existing CR labels are preserved
			for k, v := range tt.existingLabels {
				assert.Equal(t, v, crLabels[k], "existing CR label %q should be preserved", k)
			}

			podLabels := mockSbx.GetPodLabels()
			assert.NotContains(t, podLabels, agentsv1alpha1.LabelSandboxName,
				"LabelSandboxName should not be set on the pod template")

			// Verify user-provided labels are propagated to the pod template
			for k, v := range tt.userLabels {
				assert.Equal(t, v, podLabels[k], "user label %q should be propagated to pod template", k)
			}

			// Verify existing pod template labels are preserved
			for k, v := range tt.existingPodLabels {
				assert.Equal(t, v, podLabels[k], "existing pod template label %q should be preserved", k)
			}
		})
	}
}

func TestInjectStorageAuthAnnotation(t *testing.T) {
	tests := []struct {
		name               string
		initialAnnotations map[string]string
		key                string
		value              string
		expectAnnotation   bool
		expectedKey        string
		expectedValue      string
	}{
		{
			name:             "both key and value non-empty injects annotation",
			key:              "security.agents.kruise.io/storage-auth",
			value:            `[{"credentialProviderName":"my-provider"}]`,
			expectAnnotation: true,
			expectedKey:      "security.agents.kruise.io/storage-auth",
			expectedValue:    `[{"credentialProviderName":"my-provider"}]`,
		},
		{
			name:             "empty key skips injection",
			key:              "",
			value:            `[{"credentialProviderName":"my-provider"}]`,
			expectAnnotation: false,
		},
		{
			name:             "empty value skips injection",
			key:              "security.agents.kruise.io/storage-auth",
			value:            "",
			expectAnnotation: false,
		},
		{
			name:             "both key and value empty skips injection",
			key:              "",
			value:            "",
			expectAnnotation: false,
		},
		{
			name:               "nil annotations map creates new map and injects",
			initialAnnotations: nil,
			key:                "security.agents.kruise.io/storage-auth",
			value:              `[{"credentialProviderName":"rrsa-provider"}]`,
			expectAnnotation:   true,
			expectedKey:        "security.agents.kruise.io/storage-auth",
			expectedValue:      `[{"credentialProviderName":"rrsa-provider"}]`,
		},
		{
			name:               "existing annotations are preserved",
			initialAnnotations: map[string]string{"existing-key": "existing-val"},
			key:                "security.agents.kruise.io/storage-auth",
			value:              `[{"credentialProviderName":"provider-x"}]`,
			expectAnnotation:   true,
			expectedKey:        "security.agents.kruise.io/storage-auth",
			expectedValue:      `[{"credentialProviderName":"provider-x"}]`,
		},
		{
			name:             "storage-auth with kmsKeyId attribute is injected",
			key:              "security.agents.kruise.io/storage-auth",
			value:            `[{"credentialProviderName":"oss-rw","attributes":{"bucket-name":"my-bucket","kms-key-id":"cmk-12345"}}]`,
			expectAnnotation: true,
			expectedKey:      "security.agents.kruise.io/storage-auth",
			expectedValue:    `[{"credentialProviderName":"oss-rw","attributes":{"bucket-name":"my-bucket","kms-key-id":"cmk-12345"}}]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockSbx := &sandboxcr.Sandbox{
				Sandbox: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:        "test-sandbox",
						Namespace:   "default",
						Annotations: tt.initialAnnotations,
					},
				},
			}

			ctrl := &Controller{}
			ctrl.injectStorageAuthAnnotation(mockSbx, tt.key, tt.value)

			annotations := mockSbx.GetAnnotations()

			if !tt.expectAnnotation {
				// Verify no new annotation was added
				if tt.initialAnnotations == nil {
					assert.Nil(t, annotations, "annotations should remain nil when injection is skipped")
				} else {
					assert.Equal(t, len(tt.initialAnnotations), len(annotations),
						"no new annotations should be added when injection is skipped")
				}
				return
			}

			require.NotNil(t, annotations, "annotations should not be nil after injection")
			val, exists := annotations[tt.expectedKey]
			assert.True(t, exists, "expected annotation key %q to exist", tt.expectedKey)
			assert.Equal(t, tt.expectedValue, val, "annotation value mismatch")

			// Verify existing annotations are preserved
			for k, v := range tt.initialAnnotations {
				assert.Equal(t, v, annotations[k], "existing annotation %q should be preserved", k)
			}
		})
	}
}

// TestBuildCSIMountOptions verifies that buildCSIMountOptions correctly handles
// empty mount configs, errors from CSI mount config building, and successful
// CSI mount option construction.
func TestBuildCSIMountOptions(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	// Register a test CSI driver
	controller.storageRegistry.RegisterProvider("test-csi-driver", &storages.MountProvider{})

	// Create a PersistentVolume with CSI info
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-build-csi-pv",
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
	require.NoError(t, fc.Create(t.Context(), pv))

	tests := []struct {
		name           string
		request        models.NewSandboxRequest
		expectErr      string
		expectNilMount bool
		expectDriver   string
	}{
		{
			name: "no mount configs returns nil",
			request: models.NewSandboxRequest{
				TemplateID: "test-template",
			},
			expectNilMount: true,
		},
		{
			name: "pv not found returns error",
			request: models.NewSandboxRequest{
				TemplateID: "test-template",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "non-existent-pv",
								MountPath: "/mnt/data",
							},
						},
					},
				},
			},
			expectErr: "failed to get persistent volume object by name",
		},
		{
			name: "valid csi mount returns options",
			request: models.NewSandboxRequest{
				TemplateID: "test-template",
				Extensions: models.NewSandboxRequestExtension{
					CSIMount: models.CSIMountExtension{
						MountConfigs: []v1alpha1.CSIMountConfig{
							{
								PvName:    "test-build-csi-pv",
								MountPath: "/mnt/data",
							},
						},
					},
				},
			},
			expectNilMount: false,
			expectDriver:   "test-csi-driver",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			csiMount, err := controller.buildCSIMountOptions(t.Context(), tt.request)
			if tt.expectErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectErr)
				assert.Nil(t, csiMount)
				return
			}

			require.NoError(t, err)
			if tt.expectNilMount {
				assert.Nil(t, csiMount)
				return
			}

			require.NotNil(t, csiMount)
			require.Len(t, csiMount.MountOptionList, 1)
			assert.Equal(t, tt.expectDriver, csiMount.MountOptionList[0].Driver)
			// The resolved mount carries the typed CSI request, not a pre-encoded blob.
			require.NotNil(t, csiMount.MountOptionList[0].PublishRequest)
			assert.NotEmpty(t, csiMount.MountOptionList[0].PublishRequest.GetTargetPath())
		})
	}
}

// TestCreateSandboxWithClone_StorageAuthHook verifies that the
// BuildStorageAuthAnnotation hook is invoked during clone when CSI mounts
// are present, that errors from the hook yield a 500 response, and that
// successful hook results inject the annotation onto the sandbox.
func TestCreateSandboxWithClone_StorageAuthHook(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	server := testutils.NewTestRuntimeServer(testutils.TestRuntimeServerOptions{
		RunCommandResult:      runtime.RunCommandResult{PID: 1, Exited: true},
		RunCommandImmediately: true,
	})
	t.Cleanup(server.Close)

	// Register a CSI driver and create a PV
	controller.storageRegistry.RegisterProvider("test-auth-csi-driver", &storages.MountProvider{})
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-auth-pv",
		},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:       "test-auth-csi-driver",
					VolumeHandle: "test-auth-volume-handle",
				},
			},
		},
	}
	require.NoError(t, fc.Create(t.Context(), pv))

	// Create checkpoint + template for clone
	cleanupCP := CreateCheckpointAndTemplateInNamespace(
		t, controller, "team-a", "auth-tmpl", "auth-cp-id",
		uuid.NewString(), "src-sbx", "2024-07-01T00:00:01Z",
	)
	defer cleanupCP()

	user := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Name: "auth-team-user",
		Team: &models.Team{Name: "team-a"},
	}

	// Simulate the controller publishing a ready Sandbox with a local Runtime.
	origCreateSandbox := sandboxcr.DefaultCreateSandbox
	sandboxcr.DefaultCreateSandbox = func(ctx context.Context, sbx *agentsv1alpha1.Sandbox, c ctrlclient.Client) (*agentsv1alpha1.Sandbox, error) {
		if sbx.Name == "" {
			sbx.Name = sbx.GenerateName + uuid.NewString()[:8]
		}
		sbx.Annotations[agentsv1alpha1.AnnotationRuntimeURL] = server.URL
		sbx.Annotations[agentsv1alpha1.AnnotationRuntimeAccessToken] = runtime.AccessToken
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		created.Status = agentsv1alpha1.SandboxStatus{
			Phase:              agentsv1alpha1.SandboxRunning,
			ObservedGeneration: created.Generation,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
					Reason: agentsv1alpha1.SandboxReadyReasonPodReady,
				},
			},
			PodInfo: agentsv1alpha1.PodInfo{PodIP: "1.2.3.4"},
		}
		if err := c.Status().Update(ctx, created); err != nil {
			return nil, err
		}
		return created, nil
	}
	t.Cleanup(func() { sandboxcr.DefaultCreateSandbox = origCreateSandbox })

	baseRequest := models.NewSandboxRequest{
		TemplateID: "auth-cp-id",
		Timeout:    600,
		Extensions: models.NewSandboxRequestExtension{
			CSIMount: models.CSIMountExtension{
				MountConfigs: []v1alpha1.CSIMountConfig{
					{
						PvName:    "test-auth-pv",
						MountPath: "/mnt/data",
					},
				},
			},
			CreateOnNoStock: true,
		},
	}

	t.Run("hook returns error yields 500", func(t *testing.T) {
		origHook := csiutils.BuildStorageAuthAnnotation
		csiutils.BuildStorageAuthAnnotation = func(ctx context.Context, client ctrlclient.Client, mounts []v1alpha1.CSIMountConfig) (string, string, error) {
			return "", "", fmt.Errorf("mock auth build failure")
		}
		t.Cleanup(func() { csiutils.BuildStorageAuthAnnotation = origHook })

		_, apiErr := controller.createSandboxWithClone(t.Context(), baseRequest, user, "")
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusInternalServerError, apiErr.Code)
		assert.Contains(t, apiErr.Message, "mock auth build failure")
	})

	t.Run("buildCSIMountOptions error yields 400", func(t *testing.T) {
		// Use a non-existent PV so buildCSIMountOptions returns an error,
		// exercising the error-wrapping path in createSandboxWithClone.
		errRequest := baseRequest
		errRequest.Extensions.CSIMount.MountConfigs = []v1alpha1.CSIMountConfig{
			{
				PvName:    "non-existent-pv",
				MountPath: "/mnt/data",
			},
		}

		_, apiErr := controller.createSandboxWithClone(t.Context(), errRequest, user, "")
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		assert.Contains(t, apiErr.Message, "failed to get persistent volume object by name")
	})

	const storageAuthKey = "security.agents.kruise.io/storage-auth"
	readClonedSandbox := func(t *testing.T) *agentsv1alpha1.Sandbox {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		resp, apiErr := controller.createSandboxWithClone(ctx, baseRequest, user, "")
		require.Nil(t, apiErr)
		require.Equal(t, http.StatusCreated, resp.Code)
		require.NotNil(t, resp.Body)
		require.NotEmpty(t, resp.Body.SandboxID)
		return GetSandbox(t, resp.Body.SandboxID, fc)
	}

	t.Run("hook succeeds injects annotation", func(t *testing.T) {
		origHook := csiutils.BuildStorageAuthAnnotation
		csiutils.BuildStorageAuthAnnotation = func(ctx context.Context, client ctrlclient.Client, mounts []v1alpha1.CSIMountConfig) (string, string, error) {
			return storageAuthKey, `[{"provider":"test"}]`, nil
		}
		t.Cleanup(func() { csiutils.BuildStorageAuthAnnotation = origHook })

		assert.Equal(t, `[{"provider":"test"}]`, readClonedSandbox(t).Annotations[storageAuthKey])
	})

	t.Run("hook nil does not inject annotation", func(t *testing.T) {
		origHook := csiutils.BuildStorageAuthAnnotation
		csiutils.BuildStorageAuthAnnotation = nil
		t.Cleanup(func() { csiutils.BuildStorageAuthAnnotation = origHook })

		assert.NotContains(t, readClonedSandbox(t).Annotations, storageAuthKey)
	})
}
