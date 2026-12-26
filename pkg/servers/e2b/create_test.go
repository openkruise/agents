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
	"errors"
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
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/sandbox-manager/quota"
	quotaspec "github.com/openkruise/agents/pkg/sandbox-manager/quota/spec"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils/timeout"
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

func TestBuildLifecycleOptions(t *testing.T) {
	for _, tt := range []struct {
		name                                string
		autoPause, autoResume, neverTimeout bool
		retention                           string
		wantPause, wantShutdown             *time.Duration
	}{
		{name: "shutdown only", wantShutdown: ptr.To(5 * time.Minute)},
		{name: "shutdown with wake enabled", autoResume: true, wantShutdown: ptr.To(5 * time.Minute)},
		{name: "shutdown relative to pause", autoPause: true, retention: "10m",
			wantPause: ptr.To(5 * time.Minute), wantShutdown: ptr.To(10 * time.Minute)},
		{name: "wake after auto pause", autoPause: true, autoResume: true, retention: "forever",
			wantPause: ptr.To(5 * time.Minute), wantShutdown: ptr.To(timeout.ForeverReservePausedSandboxDuration)},
		{name: "never timeout clears both deadlines", autoPause: true, neverTimeout: true},
		{name: "never timeout still allows wake", autoPause: true, autoResume: true, neverTimeout: true, retention: "forever"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := buildLifecycleOptions(models.NewSandboxRequest{
				Timeout:    300,
				AutoPause:  tt.autoPause,
				AutoResume: models.SandboxAutoResumeConfig{Enabled: tt.autoResume},
				Extensions: models.NewSandboxRequestExtension{
					NeverTimeout:                 tt.neverTimeout,
					ReservePausedSandboxDuration: tt.retention,
				},
			})
			assert.Equal(t, &infra.SandboxTimeoutOffsets{PauseAfter: tt.wantPause, ShutdownAfter: tt.wantShutdown}, opts.RelativeTimeout)
			assert.Equal(t, tt.autoResume, opts.WakeOnIngressTraffic)
			assert.Equal(t, &tt.retention, opts.PausedRetention)
		})
	}
}

func TestBuildMountOptions(t *testing.T) {
	for _, tt := range []struct {
		name    string
		configs []v1alpha1.CSIMountConfig
		want    []infra.MountConfig
	}{
		{name: "no mounts", configs: []v1alpha1.CSIMountConfig{}},
		{
			name: "mount identity and access options",
			configs: []v1alpha1.CSIMountConfig{{
				MountID: "mount-a", PvName: "pv-a", MountPath: "/data", SubPath: "user", ReadOnly: true,
			}},
			want: []infra.MountConfig{{
				MountID: "mount-a", VolumeID: "pv-a", MountPath: "/data", SubPath: "user", ReadOnly: true,
			}},
		},
		{
			name: "preserve order and per-mount provider attributes",
			configs: []v1alpha1.CSIMountConfig{
				{PvName: "pv-oss", MountPath: "/models", Attributes: map[string]string{"credentialProviderName": "reader", "kmsKeyId": "key"}},
				{PvName: "pv-nas", MountPath: "/workspace"},
				{PvName: "pv-bucket", MountPath: "/output", Attributes: map[string]string{"bucketSpace": "results", "bucketSpacePrefix": "job", "region": "cn-hangzhou"}},
			},
			want: []infra.MountConfig{
				{VolumeID: "pv-oss", MountPath: "/models", Attributes: map[string]string{"credentialProviderName": "reader", "kmsKeyId": "key"}},
				{VolumeID: "pv-nas", MountPath: "/workspace"},
				{VolumeID: "pv-bucket", MountPath: "/output", Attributes: map[string]string{"bucketSpace": "results", "bucketSpacePrefix": "job", "region": "cn-hangzhou"}},
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var request models.NewSandboxRequest
			request.Extensions.CSIMount.MountConfigs = tt.configs
			assert.Equal(t, tt.want, buildMountOptions(request))
		})
	}
}

func TestCreateSandboxStorageAuthFailureClassification(t *testing.T) {
	for _, tt := range []struct {
		name                                 string
		hasVolume, skipInit, providerFailure bool
		wantCode                             int
	}{
		{name: "claim missing volume", wantCode: http.StatusBadRequest},
		{name: "claim provider error", hasVolume: true, providerFailure: true, wantCode: http.StatusInternalServerError},
		{name: "missing volume before skip init", skipInit: true, wantCode: http.StatusBadRequest},
		{name: "provider error before skip init", skipInit: true, hasVolume: true, providerFailure: true, wantCode: http.StatusInternalServerError},
		{name: "resolved mount requires init", skipInit: true, hasVolume: true, wantCode: http.StatusInternalServerError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			quotaManager := &fakeQuotaManager{}
			controller, fc, teardown := SetupWithQuota(t, quotaManager)
			defer teardown()
			user := adminTestUser()
			user.QuotaSpec = quotaSpecForAPIKeyTest(2)
			const template = "storage-auth-template"
			defer CreateSandboxPool(t, controller, template, 1)()
			if tt.hasVolume {
				createTestCSIVolumes(t, controller, "storage-auth-test-pv")
			}
			const secret = "must-not-escape-storage-provider-error"
			hookCalls := 0
			setStorageAuthHook(t, func(context.Context, ctrlclient.Client, []v1alpha1.CSIMountConfig) (string, string, error) {
				hookCalls++
				if !tt.providerFailure {
					return "", "", nil
				}
				return v1alpha1.AnnotationStorageAuth, secret, errors.New("storage provider unavailable")
			})

			metadata := map[string]string{
				models.ExtensionKeyClaimWithCSIMount_VolumeName: "storage-auth-test-pv",
				models.ExtensionKeyClaimWithCSIMount_MountPoint: "/data",
			}
			if tt.skipInit {
				metadata[models.ExtensionKeySkipInitRuntime] = "true"
			}
			request := models.NewSandboxRequest{TemplateID: template, Metadata: metadata}
			_, apiErr := controller.CreateSandbox(NewRequest(t, nil, request, nil, user))
			require.NotNil(t, apiErr)
			assert.Equal(t, tt.wantCode, apiErr.Code)
			if tt.hasVolume {
				assert.Equal(t, 1, hookCalls)
			} else {
				assert.Zero(t, hookCalls)
			}
			switch {
			case !tt.hasVolume:
				assert.Contains(t, apiErr.Message, "storage-auth-test-pv")
			case tt.providerFailure:
				assert.Contains(t, apiErr.Message, "storage provider unavailable")
			default:
				assert.Contains(t, apiErr.Message, "init runtime is required")
			}
			assert.NotContains(t, apiErr.Message, secret)
			assert.Zero(t, quotaManager.acquireCalls.Load())
			after := &v1alpha1.SandboxList{}
			require.NoError(t, fc.List(t.Context(), after))
			require.Len(t, after.Items, 1, "failure must leave the original pool unclaimed")
			sbx := after.Items[0]
			assert.Equal(t, v1alpha1.False, sbx.Labels[v1alpha1.LabelSandboxIsClaimed])
			assert.Empty(t, sbx.Annotations[v1alpha1.AnnotationOwner])
			assert.Empty(t, sbx.Annotations[v1alpha1.AnnotationLock])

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
				_, apiErr = ctrl.createSandboxWithClaim(context.Background(), request, user, "", nil)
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
					CSIMount:      models.CSIMountExtension{MountConfigs: []v1alpha1.CSIMountConfig{{PvName: "test-pv", MountPath: "/data"}}},
				},
			}
			user := &models.CreatedTeamAPIKey{ID: uuid.New(), Name: "test-user"}

			_, apiErr := ctrl.createSandboxWithClone(context.Background(), request, user, "", nil)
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
				Name: "explicit-sbx",
			},
			expectName:         "explicit-sbx",
			expectGenerateName: "",
		},
		{
			name: "explicit generateName passes through",
			ext: models.NewSandboxRequestExtension{
				GenerateName: "pool-",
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
			_, apiErr := controller.createSandboxWithClone(t.Context(), request, user, "", nil)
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

	for _, key := range []string{
		v1alpha1.E2BPrefix + "custom-key", v1alpha1.LabelSandboxClaimMethod,
		v1alpha1.AnnotationStorageAuth, v1alpha1.AnnotationTokenRefreshStatus,
		models.E2BLabelPrefix + v1alpha1.AnnotationStorageAuth,
		models.E2BLabelPrefix + v1alpha1.AnnotationTokenRefreshStatus,
	} {
		t.Run("forbidden metadata "+key, func(t *testing.T) {
			req := NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: "t1",
				Metadata:   map[string]string{key: "v"},
			}, nil, nil)
			_, apiErr := ctrl.parseCreateSandboxRequest(req)
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, strings.TrimPrefix(key, models.E2BLabelPrefix))
		})
	}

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

func TestCreateSandboxCSIMountOwnership(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()
	user, err := controller.keys.CreateKey(t.Context(), adminTestUser(), keys.CreateKeyOptions{Name: "test-user"})
	require.NoError(t, err)
	refreshKeyStorageForTest(t, controller)
	poolCleanup := CreateSandboxPool(t, controller, "test-template", 1)
	defer poolCleanup()
	poolSandboxes := &v1alpha1.SandboxList{}
	require.NoError(t, fc.List(t.Context(), poolSandboxes))
	// A foreign owner annotation must not block a volume in the caller's team
	// namespace: ownership is the team (namespace), not the individual key.
	foreignOwner := uuid.New().String()
	for _, volume := range []struct {
		name            string
		namespace       string
		volumeID        string
		pending         bool
		controlled      bool
		ownerAnnotation string
	}{
		{name: "team-vol", namespace: "sandbox-system", volumeID: "pv-team", ownerAnnotation: foreignOwner},
		{name: "other-team-vol", namespace: "other-team", volumeID: "pv-other-team"},
		{name: "pending-vol", namespace: "sandbox-system", volumeID: "pv-pending", pending: true},
		{name: "controlled-vol", namespace: "sandbox-system", volumeID: "pv-controlled", controlled: true},
	} {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: volume.name, Namespace: volume.namespace},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: volume.volumeID},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		if volume.pending {
			pvc.Spec.VolumeName = ""
			pvc.Status.Phase = corev1.ClaimPending
		}
		if volume.controlled {
			pvc.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: "agents.kruise.io/v1alpha1", Kind: "Sandbox",
				Name: "sbx", UID: "sbx-uid", Controller: ptr.To(true),
			}}
		}
		if volume.ownerAnnotation != "" {
			pvc.Annotations = map[string]string{v1alpha1.AnnotationOwner: volume.ownerAnnotation}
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
				Name: fmt.Sprintf("ambiguous-%d", idx), Namespace: "sandbox-system",
			},
			Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-ambiguous"},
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
		{name: "missing PV is rejected", volumeIDs: []string{"pv-missing"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-missing" not found`},
		{name: "volume in another team namespace", volumeIDs: []string{"pv-other-team"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-other-team" not found`},
		{name: "pending claim is not a volume", volumeIDs: []string{"pv-pending"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-pending" not found`},
		{name: "sandbox-controlled claim is not a volume", volumeIDs: []string{"pv-controlled"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-controlled" not found`},
		{name: "ambiguous binding is an internal error", volumeIDs: []string{"pv-ambiguous"}, errorCode: http.StatusInternalServerError, expectError: "Failed to validate CSI volume ownership"},
		{name: "all mounts are checked", volumeIDs: []string{"pv-team", "pv-other-team"}, errorCode: http.StatusBadRequest, expectError: `volume "pv-other-team" not found`},
		{
			name: "metadata cannot override a team volume with a foreign-namespace volume", volumeIDs: []string{"pv-other-team"},
			volumeMounts: []models.VolumeMount{{Name: "team-vol", Path: "/data-0"}},
			errorCode:    http.StatusBadRequest, expectError: `volume "pv-other-team" not found`,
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
			// Mount authorization runs inside the backend's mount preparation,
			// so denials surface through CreateSandbox itself.
			req := NewRequest(t, nil, request, nil, user)
			req.Method = http.MethodPost
			req.URL.Path = "/sandboxes"
			req.Header.Set(models.HeaderApiKey, user.Key)
			ctx, checkErr := controller.CheckApiKey(req.Context(), req)
			require.Nil(t, checkErr)
			_, apiErr := controller.CreateSandbox(req.WithContext(ctx))
			require.NotNil(t, apiErr)
			assert.Equal(t, tt.errorCode, apiErr.Code)
			assert.Contains(t, apiErr.Message, tt.expectError)
		})
	}
	sandboxes := &v1alpha1.SandboxList{}
	require.NoError(t, fc.List(t.Context(), sandboxes))
	assert.Len(t, sandboxes.Items, len(poolSandboxes.Items), "denied mounts must not deliver sandboxes")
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
			poolCleanup := CreateSandboxPool(t, controller, "test-template", 1, CreateSandboxPoolOptions{Namespace: tt.namespace})
			defer poolCleanup()

			pvc := &corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: "foreign", Namespace: tt.namespace,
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
			user, err := controller.keys.CreateKey(t.Context(), adminTestUser(), keys.CreateKeyOptions{Name: "test-user", TeamName: tt.namespace})
			require.NoError(t, err)
			refreshKeyStorageForTest(t, controller)
			for _, tc := range []struct {
				name       string
				readErr    error
				claimUID   types.UID
				prebound   bool
				controlled bool
				errorCode  int
			}{
				{name: "bound volume is resolved"},
				{name: "prebound claim is rejected", prebound: true, errorCode: http.StatusBadRequest},
				{name: "sandbox-controlled claim is rejected", controlled: true, errorCode: http.StatusBadRequest},
				{name: "read failure rejects creation", readErr: apierrors.NewInternalError(fmt.Errorf("injected PVC read failure")), errorCode: http.StatusInternalServerError},
				{name: "stale claimRef UID does not block creation", claimUID: "previous-claim"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					pvc.Annotations = nil
					pvc.OwnerReferences = nil
					pvc.Spec.VolumeName = "pv-foreign"
					pvc.Status.Phase = corev1.ClaimBound
					if tc.prebound {
						pvc.Spec.VolumeName = ""
						pvc.Status.Phase = corev1.ClaimPending
					}
					if tc.controlled {
						pvc.OwnerReferences = []metav1.OwnerReference{{
							APIVersion: "agents.kruise.io/v1alpha1", Kind: "Sandbox",
							Name: "sbx", UID: "sbx-uid", Controller: ptr.To(true),
						}}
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
					volume, err := controller.manager.GetVolume(t.Context(), tt.namespace, "pv-foreign")
					assert.Equal(t, 1, apiReads)
					if tc.readErr != nil || tc.prebound || tc.controlled {
						require.Error(t, err)
						assert.Nil(t, volume)
					} else {
						require.NoError(t, err)
						require.NotNil(t, volume)
						assert.Equal(t, "foreign", volume.Name)
					}
					req := NewRequest(t, nil, request, nil, user)
					req.Method = http.MethodPost
					req.URL.Path = "/sandboxes"
					req.Header.Set(models.HeaderApiKey, user.Key)
					ctx, apiErr := controller.CheckApiKey(req.Context(), req)
					require.Nil(t, apiErr)
					// Authorization now runs inside the backend's mount preparation.
					_, apiErr = controller.CreateSandbox(req.WithContext(ctx))
					if tc.errorCode != 0 {
						require.NotNil(t, apiErr)
						assert.Equal(t, tc.errorCode, apiErr.Code)
						if tc.errorCode == http.StatusBadRequest {
							assert.Contains(t, apiErr.Message, `volume "pv-foreign" not found`)
						} else {
							assert.Contains(t, apiErr.Message, "Failed to validate CSI volume ownership")
						}
					} else if apiErr != nil {
						// Authorization passed; any later failure comes from mount
						// preparation or the claim machinery, not volume ownership.
						assert.NotContains(t, apiErr.Message, `volume "pv-foreign" not found`)
						assert.NotContains(t, apiErr.Message, "Failed to validate CSI volume ownership")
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
		poolCleanup := CreateSandboxPool(t, controller, "test-template", 1)
		defer poolCleanup()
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
						pool, err := getTestCache(controller).ListSandboxesInPool(t.Context(), cache.ListSandboxesInPoolOptions{Namespace: Namespace, Pool: templateID})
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
		build         bool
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
		{name: "ready build skips both legacy lookups", build: true, block: true, status: 400, message: claimMessage},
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
			if tt.build {
				newCatalogFixture(t, client, controller.templateNamespace(adminTestUser()), templateID, "st-01234567890123456789", v1alpha1.SandboxTemplatePhaseReady, 100, nil)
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
	for _, tt := range []struct {
		name      string
		metadata  map[string]string
		wantError string
	}{
		{
			name:      "memory downscale",
			metadata:  map[string]string{models.ExtensionKeyClaimWithMemoryRequest: "128Mi"},
			wantError: "downscale",
		},
		{
			// Quantity.String() would turn 1000E into 1 before the backend comparison.
			name: "large CPU request exceeds limit",
			metadata: map[string]string{
				models.ExtensionKeyClaimWithCPURequest: "1000E",
				models.ExtensionKeyClaimWithCPULimit:   "1",
			},
			wantError: "target cpu request 1e21 must not exceed limit 1",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.metadata[models.ExtensionKeySkipInitRuntime] = v1alpha1.True
			resp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: "invalid-override-tmpl", Metadata: tt.metadata,
			}, nil, user))
			assert.Zero(t, fakeQuota.acquireCalls.Load())
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, tt.wantError)
			assert.Zero(t, resp.Code)
		})
	}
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
		_, err := getTestCache(controller).GetCheckpoint(t.Context(), cache.GetCheckpointOptions{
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
