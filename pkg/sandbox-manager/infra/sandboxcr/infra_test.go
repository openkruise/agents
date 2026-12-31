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

package sandboxcr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/google/uuid"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/logs"
	"github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
	utestutils "github.com/openkruise/agents/pkg/utils/testutils"
	testutils "github.com/openkruise/agents/test/utils"
)

func TestNamespaceExistsKeepsLookupError(t *testing.T) {
	_, fc, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	lookupErr := apierrors.NewInternalError(errors.New("namespace lookup unavailable"))
	failing := interceptor.NewClient(fc.(client.WithWatch), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return lookupErr
		},
	})
	backend := &Infra{Cache: staticClientProvider{client: failing}}
	exists, err := backend.NamespaceExists(t.Context(), "team-a")
	require.ErrorIs(t, err, lookupErr)
	assert.False(t, exists)
}

func createTestSandbox(name, user string, phase v1alpha1.SandboxPhase, ready bool) *v1alpha1.Sandbox {
	sbx := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: user,
			},
			Labels: map[string]string{
				v1alpha1.LabelSandboxIsClaimed: "true",
			},
		},
		Status: v1alpha1.SandboxStatus{
			Phase: phase,
		},
	}

	if ready {
		sbx.Status.Conditions = []metav1.Condition{
			{
				Type:   string(v1alpha1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			},
		}
	}

	return sbx
}

//goland:noinspection GoDeprecation
func NewTestInfra(t *testing.T, opts ...config.SandboxManagerOptions) (*Infra, client.Client) {
	options := config.SandboxManagerOptions{}
	if len(opts) > 0 {
		options = opts[0]
	}
	options = config.InitOptions(options)
	cache, fc, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	infraInstance := NewInfraBuilder(options).
		WithCache(cache).
		WithAPIReader(fc).
		WithRouteReader(stubRouteReader{}).
		Build()
	if err := infraInstance.Run(t.Context()); err != nil {
		t.Fatalf("failed to run test infra: %v", err)
	}
	return infraInstance.(*Infra), fc
}

func TestInfraClaimSandbox_LogsExcludeStartupSecrets(t *testing.T) {
	for _, tt := range []struct {
		name     string
		skipInit bool
		fault    string
	}{
		{name: "init succeeds"},
		{name: "init skipped", skipInit: true},
		{name: "completion fails after init", fault: "record-denied"},
		{name: "completion fails with init skipped", skipInit: true, fault: "record-denied"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const token = "SECRET_STARTUP_ACCESS_TOKEN"
			const metadataKey = "SECRET_METADATA_KEY"
			const metadataValue = "SECRET_METADATA_VALUE"
			const claimSecret = "SECRET_CLAIM_CREDENTIAL"
			data := runtimeconfig.StartupData{
				EnvVars: map[string]string{"SECRET_ENV_NAME": "SECRET_ENV_VALUE"},
				Command: []string{"SECRET_COMMAND_EXEC", "SECRET_COMMAND_ARG1", "SECRET_COMMAND_ARG2"},
			}
			uid := types.UID(uuid.NewString())
			rt := newStartupPublicationRuntime(t, tt.fault, string(uid), "pod-uid", data)
			box := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				Name: "claimed", Namespace: "default", UID: uid, CreationTimestamp: metav1.Now(),
				Labels: map[string]string{v1alpha1.LabelSandboxTemplate: "test-template"}, OwnerReferences: GetSbsOwnerReference(),
				Annotations: map[string]string{v1alpha1.AnnotationRuntimeURL: rt.server.URL},
			}, Spec: v1alpha1.SandboxSpec{StartupMode: v1alpha1.StartupModeDeferred,
				EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:test"}}}}}},
				Status: v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxRunning,
					PodInfo:    v1alpha1.PodInfo{PodUID: "pod-uid", PodIP: "127.0.0.1"},
					Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}}}
			cache, cli, err := cachetest.NewTestCache(t, box, startupPublicationPod(box))
			require.NoError(t, err)
			i := &Infra{Cache: rt.withCompletionChecks(cache, cli), claimLockChannel: make(chan struct{}, 1)}
			opts := claim.Options{
				User: "owner", Namespace: "default", Template: "test-template", CandidateCounts: 3,
				ClaimTimeout: time.Second, WaitReadyTimeout: time.Second, AccessToken: token,
				InitRuntime: &runtimeconfig.InitRuntimeOptions{SkipInit: tt.skipInit, SkipRefresh: true,
					ReInit: tt.fault != "", AccessToken: token, EnvVars: data.EnvVars, Command: data.Command},
				UserMetadataKeys: &v1alpha1.UpdatedMetadataInClaim{Annotations: []string{metadataKey}},
				Claim: &v1alpha1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
					metadataKey: metadataValue, "credential": claimSecret,
				}}},
				Modifier: func(s claim.Handle) error {
					annotations := s.GetAnnotations()
					annotations[metadataKey] = metadataValue
					s.SetAnnotations(annotations)
					return nil
				},
			}
			originalRequest, err := json.Marshal(opts.InitRuntime)
			require.NoError(t, err)
			originalClaim := opts.Claim.DeepCopy()
			var output strings.Builder
			// Only the call's logger is captured; fixture/server logs cannot contaminate it.
			ctx := klog.NewContext(t.Context(), funcr.NewJSON(func(line string) {
				output.WriteString(line + "\n")
			}, funcr.Options{Verbosity: logs.DebugLogLevel}))
			claimed, metrics, err := claim.TryClaimSandbox(ctx, opts, &i.pickCache, i.Cache, i.claimLockChannel, nil)
			if tt.fault != "" {
				require.ErrorContains(t, err, "test completion denied")
			} else {
				require.NoError(t, err)
				require.NotNil(t, claimed)
			}
			assert.Equal(t, 0, metrics.Retries)
			// Also verify Infra.claimSandbox's debug options log excludes secrets.
			uid2 := types.UID(uuid.NewString())
			rt2 := newStartupPublicationRuntime(t, "", string(uid2), "pod-uid-2", runtimeconfig.StartupData{EnvVars: data.EnvVars})
			box2 := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				Name: "claimed-infra", Namespace: "default", UID: uid2, CreationTimestamp: metav1.Now(),
				Labels: map[string]string{v1alpha1.LabelSandboxTemplate: "test-template"}, OwnerReferences: GetSbsOwnerReference(),
				Annotations: map[string]string{v1alpha1.AnnotationRuntimeURL: rt2.server.URL},
			}, Spec: v1alpha1.SandboxSpec{StartupMode: v1alpha1.StartupModeDeferred,
				EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:test"}}}}}},
				Status: v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxRunning,
					PodInfo:    v1alpha1.PodInfo{PodUID: "pod-uid-2", PodIP: "127.0.0.1"},
					Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}}}
			cache2, cli2, err := cachetest.NewTestCache(t, box2, startupPublicationPod(box2))
			require.NoError(t, err)
			i2 := &Infra{Cache: rt2.withCompletionChecks(cache2, cli2), claimLockChannel: make(chan struct{}, 1)}
			infraClaimOpts := createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
				User: "owner", Namespace: "default", Source: "test-template",
				CreateTimeout: time.Second, WaitReadyTimeout: time.Second, AccessToken: token,
				Metadata:    map[string]string{metadataKey: metadataValue},
				InitRuntime: &infra.InitRuntimeOptions{SkipInit: tt.skipInit, EnvVars: data.EnvVars},
			}}
			claimed2, _, err := i2.claimSandbox(ctx, infraClaimOpts)
			require.NoError(t, err)
			require.NotNil(t, claimed2)
			for _, secret := range []string{token, metadataKey, metadataValue, claimSecret,
				"SECRET_ENV_NAME", "SECRET_ENV_VALUE", "SECRET_COMMAND_EXEC", "SECRET_COMMAND_ARG1", "SECRET_COMMAND_ARG2"} {
				assert.NotContains(t, output.String(), secret)
			}
			initLogs, claimLogs := 0, 0
			for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
				entry := map[string]any{}
				require.NoError(t, json.Unmarshal([]byte(line), &entry))
				switch entry["msg"] {
				case "starting to init runtime":
					initLogs++
					assert.Equal(t, float64(0), entry["level"])
					if initLogs == 1 {
						assert.Equal(t, opts.InitRuntime.ReInit, entry["reInit"])
						assert.Equal(t, true, entry["skipRefresh"])
						assert.Equal(t, float64(1), entry["envCount"])
						assert.Equal(t, float64(3), entry["commandArgCount"])
					}
					assert.NotContains(t, entry, "opts")
				case "claim sandbox options":
					claimLogs++
					assert.Equal(t, float64(logs.DebugLogLevel), entry["level"])
					for key, value := range map[string]any{
						"namespace": opts.Namespace, "template": opts.Template,
						"claimTimeout": opts.ClaimTimeout.String(), "waitReadyTimeout": opts.WaitReadyTimeout.String(),
						"initRequested": true, "skipInit": tt.skipInit,
					} {
						assert.Equal(t, value, entry[key], key)
					}
					assert.NotContains(t, entry, "options")
				}
			}
			assert.Equal(t, 1, claimLogs, "the actual V5 claim log must execute")
			if tt.skipInit {
				assert.Zero(t, initLogs)
			} else {
				assert.Equal(t, 2, initLogs, "both claim paths must log normal init without secrets")
			}

			// Logging must not redact persisted replay data, caller input, or runtime payloads.
			stored := &v1alpha1.Sandbox{}
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), stored))
			request, err := runtime.GetInitRuntimeRequest(stored)
			require.NoError(t, err)
			require.NotNil(t, request)
			assert.Equal(t, data.EnvVars, request.EnvVars)
			assert.Equal(t, data.Command, request.Command)
			assert.Equal(t, token, request.AccessToken)
			assert.Equal(t, tt.skipInit, request.SkipInit)
			assert.Equal(t, token, stored.Annotations[v1alpha1.AnnotationRuntimeAccessToken])
			assert.Equal(t, metadataValue, stored.Annotations[metadataKey])
			assert.Contains(t, stored.Annotations[v1alpha1.AnnotationUpdatedMetadataInClaim], metadataKey)
			unchangedRequest, err := json.Marshal(opts.InitRuntime)
			require.NoError(t, err)
			assert.Equal(t, originalRequest, unchangedRequest)
			assert.Equal(t, originalClaim, opts.Claim)
			assert.Equal(t, token, opts.AccessToken)
			rt.mu.Lock()
			defer rt.mu.Unlock()
			assert.Equal(t, "export SECRET_ENV_NAME='SECRET_ENV_VALUE'\n", rt.files[startupPublicationStage+"/env.sh"])
			assert.Equal(t, "exec -- 'SECRET_COMMAND_EXEC' 'SECRET_COMMAND_ARG1' 'SECRET_COMMAND_ARG2'\n", rt.files[startupPublicationStage+"/cmd.sh"])
			if tt.skipInit {
				assert.Empty(t, rt.initToken)
			} else {
				assert.Equal(t, token, rt.initToken)
			}
		})
	}
}

func TestInfra_SelectSandboxes(t *testing.T) {
	utestutils.InitLogOutput()
	unlabeled := createTestSandbox("unlabeled", "user1", v1alpha1.SandboxRunning, true)
	delete(unlabeled.Labels, v1alpha1.LabelSandboxIsClaimed)
	pool := createTestSandbox("pool", "user1", v1alpha1.SandboxRunning, true)
	pool.Labels[v1alpha1.LabelSandboxIsClaimed] = v1alpha1.False
	tests := []struct {
		name        string
		sandboxes   []client.Object
		user        string
		expectNames []string
	}{
		{
			name: "select all sandboxes for user",
			sandboxes: []client.Object{
				createTestSandbox("sandbox-1", "user1", v1alpha1.SandboxRunning, true),
				createTestSandbox("sandbox-2", "user1", v1alpha1.SandboxRunning, true),
				createTestSandbox("sandbox-3", "user2", v1alpha1.SandboxRunning, true),
				unlabeled,
				pool,
			},
			user:        "user1",
			expectNames: []string{"sandbox-1", "sandbox-2"},
		},
		{
			name: "select with no matching user",
			sandboxes: []client.Object{
				createTestSandbox("sandbox-1", "user1", v1alpha1.SandboxRunning, true),
				createTestSandbox("sandbox-2", "user1", v1alpha1.SandboxRunning, true),
			},
			user: "user2",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			managerCache, _, err := cachetest.NewTestCache(t, tt.sandboxes...)
			require.NoError(t, err)
			infraInstance := &Infra{Cache: managerCache}
			result, err := infraInstance.SelectSandboxes(t.Context(), infra.SelectSandboxesOptions{User: tt.user})
			require.NoError(t, err)
			var gotNames []string
			for _, sandbox := range result {
				gotNames = append(gotNames, sandbox.GetName())
			}
			assert.ElementsMatch(t, tt.expectNames, gotNames)
		})
	}
}

func TestInfra_SelectSandboxesWithOptions_NamespaceScoped(t *testing.T) {
	infraInstance, c := NewTestInfra(t)
	sandboxes := []*v1alpha1.Sandbox{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "sandbox-a",
				Namespace:   "team-a",
				Annotations: map[string]string{v1alpha1.AnnotationOwner: "same-user"},
				Labels:      map[string]string{v1alpha1.LabelSandboxIsClaimed: v1alpha1.True},
			},
			Status: v1alpha1.SandboxStatus{
				Phase:      v1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
				PodInfo:    v1alpha1.PodInfo{PodIP: "10.0.0.1"},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "sandbox-b",
				Namespace:   "team-b",
				Annotations: map[string]string{v1alpha1.AnnotationOwner: "same-user"},
				Labels:      map[string]string{v1alpha1.LabelSandboxIsClaimed: v1alpha1.True},
			},
			Status: v1alpha1.SandboxStatus{
				Phase:      v1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
				PodInfo:    v1alpha1.PodInfo{PodIP: "10.0.0.2"},
			},
		},
	}
	for _, sbx := range sandboxes {
		CreateSandboxWithStatus(t, c, sbx)
	}

	result, err := infraInstance.SelectSandboxes(t.Context(), infra.SelectSandboxesOptions{
		Namespace: "team-a",
		User:      "same-user",
	})
	require.NoError(t, err)
	require.Len(t, result, 1)
	assert.Equal(t, "sandbox-a", result[0].GetName())
	assert.Equal(t, "team-a", result[0].GetNamespace())
}

func TestInfra_SelectSandboxesWithOptions_WithoutUserReturnsNamespaceScopedResults(t *testing.T) {
	infraInstance, c := NewTestInfra(t)
	for _, sbx := range []*v1alpha1.Sandbox{
		createTestSandbox("sandbox-a", "user-a", v1alpha1.SandboxRunning, true),
		createTestSandbox("sandbox-b", "user-b", v1alpha1.SandboxRunning, true),
	} {
		sbx.Namespace = "team-a"
		CreateSandboxWithStatus(t, c, sbx)
	}
	result, err := infraInstance.SelectSandboxes(t.Context(), infra.SelectSandboxesOptions{
		Namespace: "team-a",
	})
	require.NoError(t, err)
	require.Len(t, result, 2)
}

func TestInfra_SelectSandboxesRejectsDuplicateID(t *testing.T) {
	first := createTestSandbox("sandbox-a", "user", v1alpha1.SandboxRunning, true)
	first.UID = "original"
	first.Labels[v1alpha1.LabelSandboxID] = "shared-id"
	second := first.DeepCopy()
	second.Name = "sandbox-b"
	second.UID = "other"
	managerCache, _, err := cachetest.NewTestCache(t, first, second)
	require.NoError(t, err)

	result, err := (&Infra{Cache: managerCache}).SelectSandboxes(t.Context(), infra.SelectSandboxesOptions{User: "user"})
	require.ErrorIs(t, err, infra.ErrSandboxIDAmbiguous)
	assert.Empty(t, result)

	// A pending write can make the cached fields stale, but not the instance ID.
	pending := first.DeepCopy()
	pending.ResourceVersion = "9999"
	expectations.ResourceVersionExpectationExpect(pending)
	t.Cleanup(func() { expectations.ResourceVersionExpectationDelete(pending) })
	result, err = (&Infra{Cache: managerCache}).SelectSandboxes(t.Context(), infra.SelectSandboxesOptions{User: "user"})
	require.ErrorIs(t, err, infra.ErrSandboxIDAmbiguous)
	assert.Empty(t, result)
}

func TestInfra_GetSandbox(t *testing.T) {
	reservedFailed := createTestSandbox("reserved-failed", "user1", v1alpha1.SandboxRunning, true)
	reservedFailed.Labels[v1alpha1.LabelSandboxReservedFailed] = v1alpha1.True

	tests := []struct {
		name        string
		sandboxes   []*v1alpha1.Sandbox
		sandboxID   string
		expectError bool
	}{
		{
			name: "get existing sandbox",
			sandboxes: []*v1alpha1.Sandbox{
				createTestSandbox("sandbox-1", "user1", v1alpha1.SandboxRunning, true),
				createTestSandbox("sandbox-2", "user2", v1alpha1.SandboxRunning, true),
			},
			sandboxID:   "default--sandbox-1",
			expectError: false,
		},
		{
			name: "get non-existing sandbox",
			sandboxes: []*v1alpha1.Sandbox{
				createTestSandbox("sandbox-1", "user1", v1alpha1.SandboxRunning, true),
			},
			sandboxID:   "non-existent",
			expectError: true,
		},
		{
			name:        "reserved failed sandbox is a definitive miss",
			sandboxes:   []*v1alpha1.Sandbox{reservedFailed},
			sandboxID:   "default--reserved-failed",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			infraInstance, fc := NewTestInfra(t)

			// Create sandboxes
			for _, sbx := range tt.sandboxes {
				CreateSandboxWithStatus(t, fc, sbx)
			}
			time.Sleep(100 * time.Millisecond)

			// Test GetClaimedSandbox
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			result, err := infraInstance.GetSandbox(ctx, infra.GetSandboxOptions{
				SandboxID: tt.sandboxID,
			})
			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, result)
				assert.ErrorIs(t, err, infra.ErrSandboxNotFound)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, result)
			}
		})
	}
}

func TestStandaloneRouteDoesNotSignalDelivery(t *testing.T) {
	box := makeClaimedSandbox("team-a", "direct", "10.0.0.1")
	delete(box.Labels, v1alpha1.LabelSandboxIsClaimed)
	box.ResourceVersion = "10"
	provider, _, err := cachetest.NewTestCache(t, box)
	require.NoError(t, err)
	route, err := AsSandbox(box, provider).GetRoute(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, box.Annotations[v1alpha1.AnnotationOwner])
	require.Empty(t, route.Owner)
	instance := &Infra{Cache: provider, Routes: stubRouteReader{route.ID: route}}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = instance.GetSandbox(ctx, infra.GetSandboxOptions{Namespace: box.Namespace, SandboxID: route.ID})
	require.ErrorIs(t, err, infra.ErrSandboxNotFound)
}

func TestInfra_CheckpointClaimBecomesVisibleOnDelivery(t *testing.T) {
	box := makeClaimedSandbox("team-a", "checkpoint-replica", "10.0.0.1")
	box.ResourceVersion = "10"
	box.Labels[v1alpha1.LabelSandboxClaimMethod] = v1alpha1.ClaimMethodCheckpoint
	box.Labels[v1alpha1.LabelSandboxSource] = v1alpha1.SandboxSourceK8s
	box.Annotations[v1alpha1.AnnotationLock] = "checkpoint-lock"
	provider, fakeClient, err := cachetest.NewTestCache(t, box)
	require.NoError(t, err)

	id := sandboxid.Resolve(box)
	instance := &Infra{Cache: provider, Routes: stubRouteReader{id: {ResourceVersion: box.ResourceVersion, Owner: box.Annotations[v1alpha1.AnnotationOwner]}}}
	lookup := infra.GetSandboxOptions{Namespace: box.Namespace, SandboxID: id}
	owner := box.Annotations[v1alpha1.AnnotationOwner]
	selection := infra.SelectSandboxesOptions{Namespace: box.Namespace, User: owner}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	_, err = instance.GetSandbox(ctx, lookup)
	require.ErrorIs(t, err, infra.ErrSandboxNotFound)
	sandboxes, err := instance.SelectSandboxes(ctx, selection)
	require.NoError(t, err)
	require.Empty(t, sandboxes)
	quota, err := instance.ListLiveQuotaSandboxesByOwner(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, quota)
	_, err = AsSandbox(box, provider).GetRoute(ctx)
	require.ErrorContains(t, err, "not eligible")

	box.Annotations[v1alpha1.AnnotationClaimTime] = time.Now().Format(time.RFC3339)
	require.NoError(t, fakeClient.Update(ctx, box))
	delivered, err := instance.GetSandbox(ctx, lookup)
	require.NoError(t, err)
	route, err := delivered.GetRoute(ctx)
	require.NoError(t, err)
	assert.Equal(t, id, route.ID)
	assert.Equal(t, box.ResourceVersion, route.ResourceVersion)
	sandboxes, err = instance.SelectSandboxes(ctx, selection)
	require.NoError(t, err)
	require.Len(t, sandboxes, 1)
	quota, err = instance.ListLiveQuotaSandboxesByOwner(ctx, owner)
	require.NoError(t, err)
	require.Len(t, quota, 1)
	assert.Equal(t, "checkpoint-lock", quota[0].LockString)
}

func TestInfra_GetClaimedSandboxWithOptions_NamespaceScoped(t *testing.T) {
	infraInstance, fc := NewTestInfra(t)
	sbx := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "sandbox-a",
			Namespace:   "team-a",
			Annotations: map[string]string{v1alpha1.AnnotationOwner: "same-user"},
			Labels:      map[string]string{v1alpha1.LabelSandboxIsClaimed: v1alpha1.True},
		},
		Status: v1alpha1.SandboxStatus{
			Phase:      v1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
			PodInfo:    v1alpha1.PodInfo{PodIP: "10.0.0.1"},
		},
	}
	CreateSandboxWithStatus(t, fc, sbx)
	sandboxID := sandboxid.Resolve(sbx)

	got, err := infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
		Namespace: "team-a",
		SandboxID: sandboxID,
	})
	require.NoError(t, err)
	assert.Equal(t, "team-a", got.GetNamespace())
	assert.Equal(t, "sandbox-a", got.GetName())

	got, err = infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
		Namespace: "team-b",
		SandboxID: sandboxID,
	})
	require.ErrorIs(t, err, infracache.ErrSandboxNotFound)
	assert.Nil(t, got)
}

func TestInfra_GetSandbox_InitialCacheRead(t *testing.T) {
	cacheUnavailable := errors.New("cache unavailable")
	ambiguousID := fmt.Errorf("initial lookup: %w", infracache.ErrSandboxIDAmbiguous)
	tests := []struct {
		name         string
		sandbox      *v1alpha1.Sandbox
		cacheErr     error
		expectErrors []error
		expectCalls  int64
	}{
		{
			name:        "cache hit reads once",
			sandbox:     makeClaimedSandbox("team-a", "cache-hit", "10.0.0.10"),
			expectCalls: 1,
		},
		{
			name:         "cache miss without route returns not found",
			cacheErr:     fmt.Errorf("initial lookup: %w", infracache.ErrSandboxNotFound),
			expectErrors: []error{infra.ErrSandboxNotFound},
			expectCalls:  1,
		},
		{
			name:         "ambiguous ID fails even if a retry would find one sandbox",
			sandbox:      makeClaimedSandbox("team-a", "cache-hit", "10.0.0.10"),
			cacheErr:     ambiguousID,
			expectErrors: []error{infra.ErrSandboxIDAmbiguous, ambiguousID},
			expectCalls:  1,
		},
		{
			name:        "transient non-not-found cache error retries",
			sandbox:     makeClaimedSandbox("team-a", "cache-hit", "10.0.0.10"),
			cacheErr:    cacheUnavailable,
			expectCalls: 2,
		},
		{
			name:         "transient error followed by definitive miss returns not found",
			cacheErr:     cacheUnavailable,
			expectErrors: []error{infra.ErrSandboxNotFound},
			expectCalls:  2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			retryCache := &retryingClaimedSandboxCache{sandbox: tt.sandbox, succeedAfter: 1}
			if tt.cacheErr != nil {
				retryCache.transientErrors = []error{tt.cacheErr}
			}
			infraInstance, stub := newInfraWithRetryingCache(retryCache)
			got, err := infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
				Namespace: "team-a",
				SandboxID: "team-a--cache-hit",
			})

			if len(tt.expectErrors) > 0 {
				for _, wantErr := range tt.expectErrors {
					assert.ErrorIs(t, err, wantErr)
				}
				assert.Nil(t, got)
			} else {
				require.NoError(t, err)
				require.NotNil(t, got)
				assert.Equal(t, "cache-hit", got.GetName())
			}
			assert.Equal(t, tt.expectCalls, retryCache.getCalls.Load())
			assert.Equal(t, int64(0), stub.getCalls.Load())
		})
	}
}

func TestInfra_GetSandbox_CacheMissWithRoutePollsUntilCacheHit(t *testing.T) {
	sbx := makeClaimedSandbox("team-a", "cache-hit", "10.0.0.10")
	id := sandboxid.Resolve(sbx)
	retryCache := &retryingClaimedSandboxCache{sandbox: sbx, succeedAfter: 3}
	infraInstance, stub := newInfraWithRetryingCache(retryCache)
	infraInstance.Routes.(stubRouteReader)[id] = sandboxroute.Route{Namespace: sbx.Namespace, Owner: "user-x"}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	got, err := infraInstance.GetSandbox(ctx, infra.GetSandboxOptions{Namespace: "team-a", SandboxID: id, User: "user-x"})

	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, int64(3), retryCache.getCalls.Load())
	assert.Equal(t, int64(0), stub.getCalls.Load())
}

func TestInfra_GetSandbox_CacheMissWithRouteReturnsContextError(t *testing.T) {
	retryCache := &retryingClaimedSandboxCache{}
	infraInstance, stub := newInfraWithRetryingCache(retryCache)
	id := "team-a--missing"
	setRouteResourceVersion(infraInstance, id, "21")

	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
	defer cancel()
	got, err := infraInstance.GetSandbox(ctx, infra.GetSandboxOptions{Namespace: "team-a", SandboxID: id})

	require.Error(t, err)
	assert.Nil(t, got)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.GreaterOrEqual(t, retryCache.getCalls.Load(), int64(2))
	assert.Equal(t, int64(0), stub.getCalls.Load())
}

func TestInfra_GetSandbox_CanceledContextIsNotConvertedToNotFound(t *testing.T) {
	retryCache := &retryingClaimedSandboxCache{}
	infraInstance, stub := newInfraWithRetryingCache(retryCache)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	got, err := infraInstance.GetSandbox(ctx, infra.GetSandboxOptions{SandboxID: "team-a--missing"})

	assert.Nil(t, got)
	assert.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, infracache.ErrSandboxNotFound)
	assert.Equal(t, int64(0), stub.getCalls.Load())
}

func TestInfra_GetSandbox_StopsWaitingOnStandaloneRoute(t *testing.T) {
	retryCache := &retryingClaimedSandboxCache{}
	instance, _ := newInfraWithRetryingCache(retryCache)
	opts := infra.GetSandboxOptions{Namespace: "team-a", SandboxID: "team-a--example", User: "user"}
	setRouteResourceVersion(instance, opts.SandboxID, "20")
	retryCache.afterCall = func(call int64) {
		if call == 2 {
			instance.Routes.(stubRouteReader)[opts.SandboxID] = sandboxroute.Route{Namespace: opts.Namespace, ResourceVersion: "21"}
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err := instance.GetSandbox(ctx, opts)
	require.ErrorIs(t, err, infra.ErrSandboxNotFound)
	assert.Equal(t, int64(2), retryCache.getCalls.Load())
}

func TestInfra_GetSandbox_RetainsRouteRVObservedBeforePoll(t *testing.T) {
	apiSbx := makeClaimedSandbox("team-a", "route-disappears", "10.0.0.10")
	apiSbx.ResourceVersion = "20"
	cacheSbx := apiSbx.DeepCopy()
	cacheSbx.ResourceVersion = "10"
	retryCache := &retryingClaimedSandboxCache{sandbox: cacheSbx, succeedAfter: 2}
	infraInstance, stub := newInfraWithRetryingCache(retryCache, apiSbx)
	id := sandboxid.Resolve(apiSbx)
	setRouteResourceVersion(infraInstance, id, "20")
	retryCache.afterCall = func(call int64) {
		if call == 2 {
			delete(infraInstance.Routes.(stubRouteReader), id)
		}
	}

	got, err := infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{Namespace: "team-a", SandboxID: id})

	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "20", got.(*Sandbox).ResourceVersion)
	assert.Equal(t, int64(2), retryCache.getCalls.Load())
	assert.Equal(t, int64(1), stub.getCalls.Load())
}

func TestInfra_GetSandbox_StalenessFallback(t *testing.T) {
	tests := []struct {
		name           string
		sandboxID      string
		cacheRV        string
		routeRV        string
		expectRV       bool
		expectAPICalls int64
		replaced       bool
		foreign        bool
		checkpoint     bool
	}{
		{
			name:           "newer route refreshes by cached object key",
			sandboxID:      "opaque-sandbox-id",
			cacheRV:        "10",
			routeRV:        "20",
			expectAPICalls: 1,
		},
		{
			name:           "unsatisfied resource version expectation refreshes",
			cacheRV:        "10",
			expectRV:       true,
			expectAPICalls: 1,
		},
		{
			name:           "newer route refreshes a checkpoint informer hit before delivery",
			cacheRV:        "10",
			routeRV:        "20",
			expectAPICalls: 1,
			checkpoint:     true,
		},
		{
			name:           "unsatisfied version expectation refreshes a checkpoint informer hit before delivery",
			cacheRV:        "10",
			expectRV:       true,
			expectAPICalls: 1,
			checkpoint:     true,
		},
		{
			name:           "equal route resource version uses cache",
			cacheRV:        "20",
			routeRV:        "20",
			expectAPICalls: 0,
		},
		{
			name:           "refreshed owner is outside the requested scope",
			cacheRV:        "10",
			routeRV:        "20",
			expectAPICalls: 1,
			foreign:        true,
		},
		{
			name:           "newer route cannot redirect lookup to a different UID",
			cacheRV:        "10",
			routeRV:        "20",
			expectAPICalls: 1,
			replaced:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiSbx := makeClaimedSandbox("team-a", "stale-sandbox", "10.0.0.1")
			apiSbx.ResourceVersion = "20"
			if tt.sandboxID != "" {
				apiSbx.Labels[v1alpha1.LabelSandboxID] = tt.sandboxID
			}
			cacheSbx := apiSbx.DeepCopy()
			cacheSbx.ResourceVersion = tt.cacheRV
			if tt.foreign {
				apiSbx.Annotations[v1alpha1.AnnotationOwner] = "other"
			}
			if tt.checkpoint {
				cacheSbx.Labels[v1alpha1.LabelSandboxClaimMethod] = v1alpha1.ClaimMethodCheckpoint
				apiSbx.Labels[v1alpha1.LabelSandboxClaimMethod] = v1alpha1.ClaimMethodCheckpoint
				apiSbx.Annotations[v1alpha1.AnnotationClaimTime] = "2026-12-18T00:00:00Z"
			}
			if tt.replaced {
				apiSbx.UID = "replacement"
			}
			if tt.expectRV {
				expectations.ResourceVersionExpectationExpect(apiSbx)
				t.Cleanup(func() { expectations.ResourceVersionExpectationDelete(apiSbx) })
			}

			retryCache := &retryingClaimedSandboxCache{sandbox: cacheSbx, succeedAfter: 1}
			infraInstance, stub := newInfraWithRetryingCache(retryCache, apiSbx)
			id := tt.sandboxID
			if id == "" {
				id = sandboxid.Resolve(apiSbx)
			}
			if tt.routeRV != "" {
				setRouteResourceVersion(infraInstance, id, tt.routeRV)
			}

			got, err := infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
				Namespace: "team-a",
				SandboxID: id,
				User:      "user-x",
			})
			assert.Equal(t, tt.expectAPICalls, stub.getCalls.Load())
			if tt.foreign {
				require.ErrorIs(t, err, infra.ErrSandboxNotFound)
				require.Nil(t, got)
				return
			}
			if tt.replaced {
				require.ErrorIs(t, err, infra.ErrSandboxNotFound)
				require.ErrorIs(t, err, claim.ErrSandboxIdentityChanged)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, "20", got.(*Sandbox).ResourceVersion)
		})
	}
}

func TestInfra_GetClaimedSandbox_StaleCacheFallback_APIReaderRequiresClaimedLabel(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
	}{
		{
			name:   "missing claimed label",
			labels: nil,
		},
		{
			name:   "claimed label false",
			labels: map[string]string{v1alpha1.LabelSandboxIsClaimed: v1alpha1.False},
		},
		{
			name: "checkpoint restore has not completed delivery",
			labels: map[string]string{
				v1alpha1.LabelSandboxIsClaimed:   v1alpha1.True,
				v1alpha1.LabelSandboxClaimMethod: v1alpha1.ClaimMethodCheckpoint,
				v1alpha1.LabelSandboxSource:      v1alpha1.SandboxSourceK8s,
			},
		},
		{
			name: "resolved ID no longer matches request",
			labels: map[string]string{
				v1alpha1.LabelSandboxIsClaimed: v1alpha1.True,
				v1alpha1.LabelSandboxID:        "short-id-after-assignment",
			},
		},
		{
			name: "reserved failed label",
			labels: map[string]string{
				v1alpha1.LabelSandboxIsClaimed:      v1alpha1.True,
				v1alpha1.LabelSandboxReservedFailed: v1alpha1.True,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiSbx := makeClaimedSandbox("team-a", "sbx-unclaimed", "10.0.0.4")
			apiSbx.ResourceVersion = "10"
			apiSbx.Labels = tt.labels

			infraInstance, fc, stub := newInfraWithStubAPIReader(t, apiSbx)
			cacheSbx := makeClaimedSandbox("team-a", "sbx-unclaimed", "10.0.0.4")
			cacheSbx.ResourceVersion = ""
			CreateSandboxWithStatus(t, fc, cacheSbx)
			time.Sleep(100 * time.Millisecond)

			// Deliberately request by legacy ID: one sub-case assigns a short-ID
			// label and expects the resolved-ID mismatch to reject the lookup.
			id := sandboxid.Legacy(apiSbx.Namespace, apiSbx.Name)
			setRouteResourceVersion(infraInstance, id, "10")

			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			got, err := infraInstance.GetSandbox(ctx, infra.GetSandboxOptions{
				Namespace: "team-a",
				SandboxID: id,
			})

			require.Error(t, err)
			assert.Nil(t, got)
			assert.ErrorIs(t, err, infracache.ErrSandboxNotFound)
			assert.Equal(t, int64(1), stub.getCalls.Load())
		})
	}
}

func TestInfra_GetClaimedSandbox_StaleCacheFallback_APIReaderNotFound_WrapsCacheNotFound(t *testing.T) {
	cacheSbx := makeClaimedSandbox("team-a", "missing-api", "10.0.0.5")
	infraInstance, fc, stub := newInfraWithStubAPIReader(t)
	CreateSandboxWithStatus(t, fc, cacheSbx)
	time.Sleep(100 * time.Millisecond)

	id := sandboxid.Resolve(cacheSbx)
	setRouteResourceVersion(infraInstance, id, "999")

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	got, err := infraInstance.GetSandbox(ctx, infra.GetSandboxOptions{
		Namespace: "team-a",
		SandboxID: id,
	})

	require.Error(t, err)
	assert.Nil(t, got)
	assert.ErrorIs(t, err, infracache.ErrSandboxNotFound)
	assert.Equal(t, int64(1), stub.getCalls.Load())
}

func TestInfra_DeleteCheckpointWithOptions_NamespaceScoped(t *testing.T) {
	infraInstance, fc := NewTestInfra(t)
	for _, namespace := range []string{"team-a", "team-b"} {
		tmpl := &v1alpha1.SandboxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-template", Namespace: namespace},
		}
		require.NoError(t, fc.Create(t.Context(), tmpl))
		cp := &v1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "checkpoint-template",
				Namespace:   namespace,
				Annotations: map[string]string{v1alpha1.AnnotationOwner: "test-user"},
			},
			Status: v1alpha1.CheckpointStatus{CheckpointId: "shared-checkpoint-id"},
		}
		require.NoError(t, fc.Create(t.Context(), cp))
		require.NoError(t, fc.Status().Update(t.Context(), cp))
	}

	err := infraInstance.DeleteCheckpoint(t.Context(), infra.DeleteCheckpointOptions{
		Namespace:    "team-a",
		CheckpointID: "shared-checkpoint-id",
	})
	require.NoError(t, err)

	err = fc.Get(t.Context(), types.NamespacedName{Namespace: "team-a", Name: "checkpoint-template"}, &v1alpha1.SandboxTemplate{})
	require.Error(t, err)
	err = fc.Get(t.Context(), types.NamespacedName{Namespace: "team-a", Name: "checkpoint-template"}, &v1alpha1.Checkpoint{})
	require.Error(t, err)

	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "team-b", Name: "checkpoint-template"}, &v1alpha1.SandboxTemplate{}))
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "team-b", Name: "checkpoint-template"}, &v1alpha1.Checkpoint{}))
}

func TestInfra_DeleteCheckpoint_OwnerVerification(t *testing.T) {
	tests := []struct {
		name        string
		owner       string
		cpOwner     string
		expectError string
	}{
		{
			name:        "owner matches - deletion succeeds",
			owner:       "test-user",
			cpOwner:     "test-user",
			expectError: "",
		},
		{
			name:        "owner mismatch - deletion denied",
			owner:       "different-user",
			cpOwner:     "test-user",
			expectError: "is not owned by user",
		},
		{
			name:        "empty owner - skip verification, deletion succeeds",
			owner:       "",
			cpOwner:     "test-user",
			expectError: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			infraInstance, fc := NewTestInfra(t)

			namespace := "default"
			checkpointID := "cp-owner-test"

			tmpl := &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: checkpointID, Namespace: namespace},
				Spec: v1alpha1.SandboxTemplateSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "main", Image: "test"}},
						},
					},
				},
			}
			require.NoError(t, fc.Create(t.Context(), tmpl))

			cp := &v1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{
					Name:        checkpointID,
					Namespace:   namespace,
					Annotations: map[string]string{v1alpha1.AnnotationOwner: tt.cpOwner},
				},
				Status: v1alpha1.CheckpointStatus{CheckpointId: checkpointID},
			}
			require.NoError(t, fc.Create(t.Context(), cp))
			require.NoError(t, fc.Status().Update(t.Context(), cp))

			err := infraInstance.DeleteCheckpoint(t.Context(), infra.DeleteCheckpointOptions{
				Namespace:    namespace,
				CheckpointID: checkpointID,
				User:         tt.owner,
			})

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func createTestSandboxWithDefaults(name string, namespace string) *v1alpha1.Sandbox {
	return &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				v1alpha1.LabelSandboxIsClaimed: "true",
			},
		},
		Status: v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			},
			PodInfo: v1alpha1.PodInfo{
				PodIP: "10.0.0.1",
			},
		},
	}
}

func TestInfra_CloneSandbox(t *testing.T) {
	utestutils.InitLogOutput()
	runtimeOpts := testutils.TestRuntimeServerOptions{
		RunCommandResult: runtime.RunCommandResult{
			PID:    1,
			Exited: true,
		},
		RunCommandImmediately: true,
	}
	server := testutils.NewTestRuntimeServer(runtimeOpts)
	defer server.Close()

	infraInstance, fc := NewTestInfra(t)

	checkpointID := "test-checkpoint-123"
	user := "test-user"

	// Define context key types for sandbox override
	type infraSbxOverrideKey struct{}
	type infraSbxOverride struct {
		Name       string
		RuntimeURL string
	}

	// Decorator: DefaultCreateSandbox - set sandbox ready after creation
	origCreateSandbox := DefaultCreateSandbox
	DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		if override, ok := ctx.Value(infraSbxOverrideKey{}).(infraSbxOverride); ok {
			if override.Name != "" {
				sbx.Name = override.Name
			}
			if override.RuntimeURL != "" {
				if sbx.Annotations == nil {
					sbx.Annotations = map[string]string{}
				}
				sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = override.RuntimeURL
			}
		}
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		// Update Sandbox status to Ready
		created.Status = v1alpha1.SandboxStatus{
			Phase:              v1alpha1.SandboxRunning,
			ObservedGeneration: created.Generation,
			Conditions: []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
					Reason: v1alpha1.SandboxReadyReasonPodReady,
				},
			},
			PodInfo: v1alpha1.PodInfo{
				PodIP: "1.2.3.4",
			},
		}
		err = c.Status().Update(ctx, created)
		if err != nil {
			return nil, err
		}
		return created, nil
	}
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	// Create SandboxTemplate with same name as checkpoint
	sbt := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      checkpointID, // Same name as checkpoint
			Namespace: "default",
		},
		Spec: v1alpha1.SandboxTemplateSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "main",
							Image: "test-image",
						},
					},
				},
			},
		},
	}
	err := fc.Create(t.Context(), sbt)
	require.NoError(t, err)

	// Create Checkpoint with same name as SandboxTemplate
	cp := &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      checkpointID,
			Namespace: "default",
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

	// Wait for checkpoint to be cached
	require.Eventually(t, func() bool {
		_, err := infraInstance.Cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: checkpointID})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	// Build context with sbxOverride
	ctx := context.WithValue(t.Context(), infraSbxOverrideKey{}, infraSbxOverride{
		Name:       "test-sandbox-clone-infra",
		RuntimeURL: server.URL,
	})

	// Call CloneSandbox
	opts := infra.CreateSandboxOptions{
		User:             user,
		Source:           checkpointID,
		WaitReadyTimeout: 30 * time.Second,
	}
	sbx, metrics, err := infraInstance.cloneSandbox(ctx, createOptions{CreateSandboxOptions: opts})

	// Verify results
	require.NoError(t, err)
	require.NotNil(t, sbx)
	native := sbx
	assert.Equal(t, user, native.Annotations[v1alpha1.AnnotationOwner])
	assert.Equal(t, checkpointID, native.Labels[v1alpha1.LabelSandboxTemplate])
	assert.Equal(t, "true", native.Labels[v1alpha1.LabelSandboxIsClaimed])
	assert.NotEmpty(t, native.Annotations[v1alpha1.AnnotationClaimTime])

	assert.Greater(t, metrics.Total, time.Duration(0))
}

func TestInfra_CloneSandboxRetriesWaitReadyFailure(t *testing.T) {
	infraInstance, fc := NewTestInfra(t)
	checkpointID := "clone-retry-wait-ready"
	createCloneTestCheckpoint(t, fc, infraInstance.Cache, checkpointID)

	origCreateSandbox := DefaultCreateSandbox
	attempts := 0
	firstSandboxName := "clone-retry-first"
	DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		attempts++
		sbx.Name = fmt.Sprintf("clone-retry-%d", attempts)
		sbx.UID = types.UID(uuid.NewString())
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		if attempts == 1 {
			firstSandboxName = created.Name
			return created, nil
		}
		markSandboxReadyForTest(t, ctx, c, created, "1.2.3.4")
		return created, nil
	}
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	opts := infra.CreateSandboxOptions{
		User:             "test-user",
		Source:           checkpointID,
		WaitReadyTimeout: 20 * time.Millisecond,
		// 5s allows the second attempt to run after the 1s exponential
		// backoff initial wait, while the first attempt fails fast on
		// WaitReady (20ms).
		CreateTimeout: 5 * time.Second,
		OpenKruise:    infra.OpenKruiseCreateOptions{ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxNever)},
	}
	sbx, metrics, err := infraInstance.cloneSandbox(t.Context(), createOptions{CreateSandboxOptions: opts})
	require.NoError(t, err)
	require.NotNil(t, sbx)
	assert.Equal(t, 2, attempts)
	assert.Greater(t, metrics.Total, time.Duration(0))

	got := &v1alpha1.Sandbox{}
	err = fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: firstSandboxName}, got)
	assert.True(t, apierrors.IsNotFound(err))
}

func TestInfra_CloneSandboxDoesNotRetryCreateFailure(t *testing.T) {
	tests := []struct {
		name        string
		createErr   error
		expectError string
	}{
		{
			name:        "transient create error is terminal",
			createErr:   fmt.Errorf("etcdserver: leader changed"),
			expectError: "etcdserver: leader changed",
		},
		{
			name:        "validation create error is terminal",
			createErr:   fmt.Errorf("sandbox validation failed"),
			expectError: "sandbox validation failed",
		},
		{
			name:        "always-failing create stops after first attempt",
			createErr:   fmt.Errorf("apiserver unavailable"),
			expectError: "apiserver unavailable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			infraInstance, fc := NewTestInfra(t)
			checkpointID := "clone-retry-create"
			createCloneTestCheckpoint(t, fc, infraInstance.Cache, checkpointID)

			origCreateSandbox := DefaultCreateSandbox
			attempts := 0
			DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
				attempts++
				return nil, tt.createErr
			}
			t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

			opts := infra.CreateSandboxOptions{
				User:             "test-user",
				Source:           checkpointID,
				WaitReadyTimeout: 30 * time.Second,
				// 8s accommodates exponential backoff (1s, 2s, 4s) so
				// transient retries succeed and the always-failing case
				// still hits the deadline after multiple attempts.
				CreateTimeout: 8 * time.Second,
				OpenKruise:    infra.OpenKruiseCreateOptions{ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxNever)},
			}
			sbx, metrics, err := infraInstance.cloneSandbox(t.Context(), createOptions{CreateSandboxOptions: opts})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectError)
			assert.Nil(t, sbx)
			assert.Equal(t, 1, attempts)
			assert.Greater(t, metrics.Total, time.Duration(0))
			assert.Empty(t, metrics.CreationResults)
		})
	}
}

func TestInfra_CloneSandboxDoesNotRetryCSIMountFailure(t *testing.T) {
	server := testutils.NewTestRuntimeServer(testutils.TestRuntimeServerOptions{
		RunCommandResult: runtime.RunCommandResult{
			PID:      1,
			ExitCode: 1,
			Stderr:   []string{"mount error"},
			Exited:   true,
		},
		RunCommandImmediately: true,
	})
	defer server.Close()

	infraInstance, fc := NewTestInfra(t)
	checkpointID := "clone-csi-no-retry"
	createCloneTestCheckpoint(t, fc, infraInstance.Cache, checkpointID)

	origCreateSandbox := DefaultCreateSandbox
	attempts := 0
	DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		attempts++
		sbx.Name = fmt.Sprintf("clone-csi-no-retry-%d", attempts)
		sbx.UID = types.UID(uuid.NewString())
		if sbx.Annotations == nil {
			sbx.Annotations = map[string]string{}
		}
		sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = server.URL
		sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken] = runtime.AccessToken
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		markSandboxReadyForTest(t, ctx, c, created, "1.2.3.4")
		return created, nil
	}
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	opts := infra.CreateSandboxOptions{
		User:             "test-user",
		Source:           checkpointID,
		WaitReadyTimeout: 30 * time.Second,
		CreateTimeout:    300 * time.Millisecond,
		Mounts:           cloneTestMounts(t, infraInstance, 1),
	}
	sbx, metrics, err := infraInstance.cloneSandbox(t.Context(), createOptions{CreateSandboxOptions: opts})
	require.Error(t, err)
	assert.Nil(t, sbx)
	assert.Contains(t, err.Error(), "failed to perform csi mount")
	assert.Equal(t, 1, attempts)
	assert.Greater(t, metrics.Total, time.Duration(0))
}

func TestInfra_CloneSandboxTinyTimeoutStillAttempts(t *testing.T) {
	infraInstance, _ := NewTestInfra(t)
	lookup := &checkpointLookupTestCache{Provider: infraInstance.Cache}
	infraInstance.Cache = lookup

	sbx, _, err := infraInstance.cloneSandbox(t.Context(), createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
		User:          "test-user",
		Source:        "missing-checkpoint",
		CreateTimeout: RetryInterval / 2,
	}})

	assert.Nil(t, sbx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(1), lookup.calls.Load())
}

func createTestCheckpoint(name, user string, namespace string, phase v1alpha1.CheckpointPhase) *v1alpha1.Checkpoint {
	return &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID(uuid.NewString()),
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: user,
			},
		},
		Status: v1alpha1.CheckpointStatus{
			Phase:        phase,
			CheckpointId: name + "-id",
		},
	}
}

func CreateCheckpointWithStatus(t *testing.T, c client.Client, cp *v1alpha1.Checkpoint) {
	require.NoError(t, c.Create(t.Context(), cp))
	// Update status
	require.NoError(t, c.Update(t.Context(), cp))
}

func EnsureCheckpointInCache(t *testing.T, cache infracache.Provider, cp *v1alpha1.Checkpoint) {
	require.Eventually(t, func() bool {
		_, err := cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: cp.Status.CheckpointId})
		return err == nil
	}, time.Second, 10*time.Millisecond, "get checkpoint from cache timeout")
}

func TestInfra_SelectSucceededCheckpoints(t *testing.T) {
	utestutils.InitLogOutput()

	tests := []struct {
		name                string
		checkpoints         []*v1alpha1.Checkpoint
		user                string
		expectCheckpointIDs []string
	}{
		{
			name: "only return succeeded checkpoints for user",
			checkpoints: []*v1alpha1.Checkpoint{
				createTestCheckpoint("cp-succeeded-1", "user1", "default", v1alpha1.CheckpointSucceeded),
				createTestCheckpoint("cp-succeeded-2", "user1", "default", v1alpha1.CheckpointSucceeded),
				createTestCheckpoint("cp-pending", "user1", "default", v1alpha1.CheckpointPending),
				createTestCheckpoint("cp-failed", "user1", "default", v1alpha1.CheckpointFailed),
				createTestCheckpoint("cp-creating", "user1", "default", v1alpha1.CheckpointCreating),
			},
			user:                "user1",
			expectCheckpointIDs: []string{"cp-succeeded-1-id", "cp-succeeded-2-id"},
		},
		{
			name: "return empty list when user has no succeeded checkpoints",
			checkpoints: []*v1alpha1.Checkpoint{
				createTestCheckpoint("cp-pending", "user1", "default", v1alpha1.CheckpointPending),
				createTestCheckpoint("cp-failed", "user1", "default", v1alpha1.CheckpointFailed),
				createTestCheckpoint("cp-creating", "user1", "default", v1alpha1.CheckpointCreating),
			},
			user:                "user1",
			expectCheckpointIDs: []string{},
		},
		{
			name:                "return empty list when user has no checkpoints",
			checkpoints:         []*v1alpha1.Checkpoint{},
			user:                "user1",
			expectCheckpointIDs: []string{},
		},
		{
			name: "filter checkpoints by user",
			checkpoints: []*v1alpha1.Checkpoint{
				createTestCheckpoint("cp-user1-succeeded", "user1", "default", v1alpha1.CheckpointSucceeded),
				createTestCheckpoint("cp-user2-succeeded", "user2", "default", v1alpha1.CheckpointSucceeded),
				createTestCheckpoint("cp-user3-succeeded", "user3", "default", v1alpha1.CheckpointSucceeded),
			},
			user:                "user1",
			expectCheckpointIDs: []string{"cp-user1-succeeded-id"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			infraInstance, fc := NewTestInfra(t)

			// Create checkpoints
			for _, cp := range tt.checkpoints {
				CreateCheckpointWithStatus(t, fc, cp)
			}

			// Wait for all checkpoints to be cached
			for _, cp := range tt.checkpoints {
				if cp.Status.CheckpointId != "" {
					EnsureCheckpointInCache(t, infraInstance.Cache, cp)
				}
			}

			// Test SelectSucceededCheckpoints
			results, err := infraInstance.SelectSucceededCheckpoints(t.Context(), infra.SelectSucceededCheckpointsOptions{User: tt.user})
			assert.NoError(t, err)
			assert.Len(t, results, len(tt.expectCheckpointIDs))

			// Verify the returned checkpoint IDs
			var gotIDs []string
			for _, result := range results {
				gotIDs = append(gotIDs, result.CheckpointID)
			}
			assert.ElementsMatch(t, tt.expectCheckpointIDs, gotIDs)
		})
	}
}

type stubAPIReader struct {
	objs     map[client.ObjectKey]*v1alpha1.Sandbox
	getCalls atomic.Int64
}

type retryingClaimedSandboxCache struct {
	infracache.Provider
	sandbox         *v1alpha1.Sandbox
	succeedAfter    int64
	transientErrors []error
	afterCall       func(int64)
	getCalls        atomic.Int64
}

func (c *retryingClaimedSandboxCache) GetClaimedSandbox(ctx context.Context, _ infracache.GetClaimedSandboxOptions) (*v1alpha1.Sandbox, error) {
	call := c.getCalls.Add(1)
	if c.afterCall != nil {
		c.afterCall(call)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	if int(call) <= len(c.transientErrors) {
		return nil, c.transientErrors[call-1]
	}
	if c.sandbox != nil && c.succeedAfter > 0 && call >= c.succeedAfter {
		return c.sandbox.DeepCopy(), nil
	}
	return nil, infracache.ErrSandboxNotFound
}

func (r *stubAPIReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	r.getCalls.Add(1)
	sbx, ok := r.objs[key]
	if !ok {
		return apierrors.NewNotFound(v1alpha1.GroupVersion.WithResource("sandboxes").GroupResource(), key.Name)
	}
	target, ok := obj.(*v1alpha1.Sandbox)
	if !ok {
		return apierrors.NewBadRequest("stubAPIReader: expected *v1alpha1.Sandbox")
	}
	*target = *sbx.DeepCopy()
	return nil
}

func (r *stubAPIReader) List(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
	panic("stubAPIReader.List: unexpected call from GetClaimedSandbox path")
}

type stubRouteReader map[string]sandboxroute.Route

func (r stubRouteReader) LoadRoute(sandboxID string) (sandboxroute.Route, bool) {
	route, ok := r[sandboxID]
	return route, ok
}

func setRouteResourceVersion(infraInstance *Infra, sandboxID, resourceVersion string) {
	infraInstance.Routes.(stubRouteReader)[sandboxID] = sandboxroute.Route{Namespace: "team-a", ResourceVersion: resourceVersion, Owner: "user"}
}

func newInfraWithRetryingCache(cache *retryingClaimedSandboxCache, apiObjects ...*v1alpha1.Sandbox) (*Infra, *stubAPIReader) {
	options := config.InitOptions(config.SandboxManagerOptions{})
	stub := &stubAPIReader{objs: make(map[client.ObjectKey]*v1alpha1.Sandbox, len(apiObjects))}
	for _, sbx := range apiObjects {
		stub.objs[client.ObjectKey{Namespace: sbx.Namespace, Name: sbx.Name}] = sbx.DeepCopy()
	}
	infraInstance := NewInfraBuilder(options).
		WithCache(cache).
		WithAPIReader(stub).
		WithRouteReader(stubRouteReader{}).
		Build().(*Infra)
	return infraInstance, stub
}

func newInfraWithStubAPIReader(t *testing.T, apiObjects ...*v1alpha1.Sandbox) (*Infra, client.Client, *stubAPIReader) {
	t.Helper()
	options := config.InitOptions(config.SandboxManagerOptions{})
	c, fc, err := cachetest.NewTestCache(t)
	require.NoError(t, err)

	stub := &stubAPIReader{objs: make(map[client.ObjectKey]*v1alpha1.Sandbox, len(apiObjects))}
	for _, sbx := range apiObjects {
		stub.objs[client.ObjectKey{Namespace: sbx.Namespace, Name: sbx.Name}] = sbx.DeepCopy()
	}

	infraInstance := NewInfraBuilder(options).
		WithCache(c).
		WithAPIReader(stub).
		WithRouteReader(stubRouteReader{}).
		Build().(*Infra)
	require.NoError(t, infraInstance.Run(t.Context()))
	return infraInstance, fc, stub
}

func makeClaimedSandbox(namespace, name, podIP string) *v1alpha1.Sandbox {
	return &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			UID:         types.UID(uuid.NewString()),
			Annotations: map[string]string{v1alpha1.AnnotationOwner: "user-x"},
			Labels:      map[string]string{v1alpha1.LabelSandboxIsClaimed: v1alpha1.True},
		},
		Status: v1alpha1.SandboxStatus{
			Phase:      v1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
			PodInfo:    v1alpha1.PodInfo{PodIP: podIP},
		},
	}
}

func TestInfra_DeleteCheckpoint_NewShape_SkipsExplicitTemplateDelete(t *testing.T) {
	infraInstance, fc := NewTestInfra(t)

	var deleteCpCount, deleteTmplCount int

	origDelCp := DefaultDeleteCheckpointCR
	DefaultDeleteCheckpointCR = func(ctx context.Context, c client.Client, namespace, name string) error {
		deleteCpCount++
		return origDelCp(ctx, c, namespace, name)
	}
	t.Cleanup(func() { DefaultDeleteCheckpointCR = origDelCp })

	origDelTmpl := DefaultDeleteSandboxTemplate
	DefaultDeleteSandboxTemplate = func(ctx context.Context, c client.Client, namespace, name string) error {
		deleteTmplCount++
		return origDelTmpl(ctx, c, namespace, name)
	}
	t.Cleanup(func() { DefaultDeleteSandboxTemplate = origDelTmpl })

	const namespace = "default"
	const cpName = "cp-new-shape"
	const cpUID types.UID = "cp-new-shape-uid"

	// Create the Checkpoint first (mirroring production order) with an explicit
	// UID so the SandboxTemplate's OwnerReference resolves deterministically.
	cp := &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cpName,
			Namespace:   namespace,
			UID:         cpUID,
			Annotations: map[string]string{v1alpha1.AnnotationOwner: "test-user"},
		},
		Status: v1alpha1.CheckpointStatus{CheckpointId: cpName},
	}
	require.NoError(t, fc.Create(t.Context(), cp))
	require.NoError(t, fc.Status().Update(t.Context(), cp))

	tmpl := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cpName,
			Namespace: namespace,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         v1alpha1.CheckpointControllerKind.GroupVersion().String(),
					Kind:               v1alpha1.CheckpointControllerKind.Kind,
					Name:               cpName,
					UID:                cpUID,
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				},
			},
		},
		Spec: v1alpha1.SandboxTemplateSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "test"}},
				},
			},
		},
	}
	require.NoError(t, fc.Create(t.Context(), tmpl))

	err := infraInstance.DeleteCheckpoint(t.Context(), infra.DeleteCheckpointOptions{
		Namespace:    namespace,
		CheckpointID: cpName,
	})
	require.NoError(t, err)

	assert.Equal(t, 1, deleteCpCount, "DefaultDeleteCheckpointCR must be called exactly once")
	assert.Equal(t, 0, deleteTmplCount, "DefaultDeleteSandboxTemplate must not be called for new-shape data; GC handles cascade")
}

func TestInfra_DeleteCheckpoint_IgnoresNotFoundDuringDeletes(t *testing.T) {
	tests := []struct {
		name             string
		checkpointID     string
		deleteCheckpoint error
		deleteTemplate   error
		expectCheckpoint int
		expectTemplate   int
	}{
		{
			name:             "checkpoint delete not found is ignored",
			checkpointID:     "cp-delete-not-found",
			deleteCheckpoint: apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "checkpoints"}, "cp-delete-not-found"),
			expectCheckpoint: 1,
			expectTemplate:   1,
		},
		{
			name:             "legacy template delete not found is ignored",
			checkpointID:     "cp-template-not-found",
			deleteTemplate:   apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "sandboxtemplates"}, "cp-template-not-found"),
			expectCheckpoint: 1,
			expectTemplate:   1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			infraInstance, fc := NewTestInfra(t)

			const namespace = "default"
			cpName := tt.checkpointID
			cpUID := types.UID(tt.checkpointID + "-uid")

			cp := &v1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{
					Name:        cpName,
					Namespace:   namespace,
					UID:         cpUID,
					Annotations: map[string]string{v1alpha1.AnnotationOwner: "test-user"},
				},
				Status: v1alpha1.CheckpointStatus{CheckpointId: cpName},
			}
			require.NoError(t, fc.Create(t.Context(), cp))
			require.NoError(t, fc.Status().Update(t.Context(), cp))

			tmpl := &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cpName,
					Namespace: namespace,
				},
				Spec: v1alpha1.SandboxTemplateSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "main", Image: "test"}},
						},
					},
				},
			}
			require.NoError(t, fc.Create(t.Context(), tmpl))

			var deleteCpCount, deleteTmplCount int
			origDelCp := DefaultDeleteCheckpointCR
			DefaultDeleteCheckpointCR = func(ctx context.Context, c client.Client, namespace, name string) error {
				deleteCpCount++
				if tt.deleteCheckpoint != nil {
					return tt.deleteCheckpoint
				}
				return origDelCp(ctx, c, namespace, name)
			}
			t.Cleanup(func() { DefaultDeleteCheckpointCR = origDelCp })

			origDelTmpl := DefaultDeleteSandboxTemplate
			DefaultDeleteSandboxTemplate = func(ctx context.Context, c client.Client, namespace, name string) error {
				deleteTmplCount++
				if tt.deleteTemplate != nil {
					return tt.deleteTemplate
				}
				return origDelTmpl(ctx, c, namespace, name)
			}
			t.Cleanup(func() { DefaultDeleteSandboxTemplate = origDelTmpl })

			err := infraInstance.DeleteCheckpoint(t.Context(), infra.DeleteCheckpointOptions{
				Namespace:    namespace,
				CheckpointID: cpName,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.expectCheckpoint, deleteCpCount)
			assert.Equal(t, tt.expectTemplate, deleteTmplCount)
		})
	}
}

func TestInfra_HasCheckpointWait(t *testing.T) {
	for _, tt := range []struct {
		name      string
		visibleAt time.Duration
		deadline  time.Duration
		wantErr   error
		found     bool
		elapsed   time.Duration
	}{
		{name: "visible", found: true},
		{name: "delayed", visibleAt: 250 * time.Millisecond, found: true, elapsed: 300 * time.Millisecond},
		{name: "missing", visibleAt: -1, elapsed: 5 * time.Second},
		{name: "parent deadline", visibleAt: -1, deadline: 250 * time.Millisecond, wantErr: context.DeadlineExceeded, elapsed: 250 * time.Millisecond},
		{name: "already expired", visibleAt: -1, deadline: -1, wantErr: context.DeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			instance := &Infra{Cache: c}
			synctest.Test(t, func(t *testing.T) {
				publish := func() {
					cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: "checkpoint", Namespace: "team-a"}}
					if assert.NoError(t, fc.Create(t.Context(), cp)) {
						cp.Status.CheckpointId = "snapshot"
						assert.NoError(t, fc.Status().Update(t.Context(), cp))
					}
				}
				if tt.visibleAt == 0 {
					publish()
				} else if tt.visibleAt > 0 {
					time.AfterFunc(tt.visibleAt, publish)
				}
				ctx := t.Context()
				if tt.deadline != 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tt.deadline)
					defer cancel()
				}
				start := time.Now()
				found, err := instance.HasCheckpoint(ctx, infra.HasCheckpointOptions{Namespace: "team-a", CheckpointID: "snapshot"})
				if tt.wantErr != nil {
					assert.ErrorIs(t, err, tt.wantErr)
				} else {
					assert.NoError(t, err)
				}
				assert.Equal(t, tt.found, found)
				assert.Equal(t, tt.elapsed, time.Since(start))
			})
		})
	}
}

type checkpointLookupTestCache struct {
	infracache.Provider
	calls atomic.Int32
	err   error
}

func (g *checkpointLookupTestCache) GetCheckpoint(ctx context.Context, opts infracache.GetCheckpointOptions) (*v1alpha1.Checkpoint, error) {
	g.calls.Add(1)
	if g.err != nil {
		return nil, g.err
	}
	return g.Provider.GetCheckpoint(ctx, opts)
}

func TestInfra_DeleteCheckpoint_MissingTemplateDeletesCheckpoint(t *testing.T) {
	for _, tt := range []struct {
		name      string
		visibleAt time.Duration
		elapsed   time.Duration
	}{
		{name: "template missing"},
		{name: "template missing after delayed checkpoint", visibleAt: 250 * time.Millisecond, elapsed: 300 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			infraInstance, fc := NewTestInfra(t)
			var deleteTmplCount int
			origDelTmpl := DefaultDeleteSandboxTemplate
			DefaultDeleteSandboxTemplate = func(ctx context.Context, c client.Client, namespace, name string) error {
				deleteTmplCount++
				return origDelTmpl(ctx, c, namespace, name)
			}
			t.Cleanup(func() { DefaultDeleteSandboxTemplate = origDelTmpl })
			synctest.Test(t, func(t *testing.T) {
				const namespace = "default"
				const cpName = "cp-orphan-no-tmpl"
				cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: cpName, Namespace: namespace}}
				publish := func() {
					if assert.NoError(t, fc.Create(t.Context(), cp)) {
						cp.Status.CheckpointId = cpName
						assert.NoError(t, fc.Status().Update(t.Context(), cp))
					}
				}
				if tt.visibleAt == 0 {
					publish()
				} else {
					time.AfterFunc(tt.visibleAt, publish)
				}
				start := time.Now()
				err := infraInstance.DeleteCheckpoint(t.Context(), infra.DeleteCheckpointOptions{Namespace: namespace, CheckpointID: cpName})
				require.NoError(t, err)
				assert.Equal(t, tt.elapsed, time.Since(start))
				assert.Zero(t, deleteTmplCount)
				require.True(t, apierrors.IsNotFound(fc.Get(t.Context(), client.ObjectKeyFromObject(cp), &v1alpha1.Checkpoint{})))
			})
		})
	}
}

func TestInfra_DeleteCheckpoint_LegacyTemplateDeleteFailureAllowsRetry(t *testing.T) {
	infraInstance, fc := NewTestInfra(t)

	// Simulate a stale cache observation: the cached client misses the
	// SandboxTemplate while the API reader still has it, so the legacy lookup
	// must fall back to the API server before deleting the template explicitly.
	cacheClient, ok := infraInstance.Cache.GetClient().(client.WithWatch)
	require.True(t, ok)
	infraInstance.Cache = &apiReaderOverrideCache{
		Provider:  infraInstance.Cache,
		apiReader: fc,
		client: interceptor.NewClient(cacheClient, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, isTemplate := obj.(*v1alpha1.SandboxTemplate); isTemplate {
					return apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "sandboxtemplates"}, key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}),
	}

	const namespace = "default"
	const cpName = "cp-legacy-retry"
	cp := &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{Name: cpName, Namespace: namespace},
		Status:     v1alpha1.CheckpointStatus{CheckpointId: cpName},
	}
	require.NoError(t, fc.Create(t.Context(), cp))
	tmpl := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: cpName, Namespace: namespace},
	}
	require.NoError(t, fc.Create(t.Context(), tmpl))

	origDelTmpl := DefaultDeleteSandboxTemplate
	DefaultDeleteSandboxTemplate = func(ctx context.Context, c client.Client, namespace, name string) error {
		return fmt.Errorf("injected template delete failure")
	}
	t.Cleanup(func() { DefaultDeleteSandboxTemplate = origDelTmpl })

	err := infraInstance.DeleteCheckpoint(t.Context(), infra.DeleteCheckpointOptions{
		Namespace:    namespace,
		CheckpointID: cpName,
	})
	require.Error(t, err)
	assert.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(err))
	require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(cp), &v1alpha1.Checkpoint{}),
		"checkpoint must remain after legacy template delete failure")

	DefaultDeleteSandboxTemplate = origDelTmpl

	err = infraInstance.DeleteCheckpoint(t.Context(), infra.DeleteCheckpointOptions{
		Namespace:    namespace,
		CheckpointID: cpName,
	})
	require.NoError(t, err)
	require.True(t, apierrors.IsNotFound(fc.Get(t.Context(), client.ObjectKeyFromObject(cp), &v1alpha1.Checkpoint{})))
	require.True(t, apierrors.IsNotFound(fc.Get(t.Context(), client.ObjectKeyFromObject(tmpl), &v1alpha1.SandboxTemplate{})))
}

func TestInfra_DeleteCheckpoint_LookupErrorClassification(t *testing.T) {
	const namespace = "default"
	const cpName = "cp-lookup-class"

	t.Run("absent checkpoint is not found", func(t *testing.T) {
		infraInstance, _ := NewTestInfra(t)
		synctest.Test(t, func(t *testing.T) {
			err := infraInstance.DeleteCheckpoint(t.Context(), infra.DeleteCheckpointOptions{
				Namespace:    namespace,
				CheckpointID: cpName,
			})
			require.Error(t, err)
			assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
			assert.Contains(t, err.Error(), "not found in cache")
		})
	})

	t.Run("cache infrastructure error is internal", func(t *testing.T) {
		infraInstance, fc := NewTestInfra(t)
		cp := &v1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Name: cpName, Namespace: namespace},
			Status:     v1alpha1.CheckpointStatus{CheckpointId: cpName},
		}
		require.NoError(t, fc.Create(t.Context(), cp))
		infraInstance.Cache = &checkpointLookupTestCache{
			Provider: infraInstance.Cache,
			err:      apierrors.NewServiceUnavailable("injected cache list failure"),
		}

		err := infraInstance.DeleteCheckpoint(t.Context(), infra.DeleteCheckpointOptions{
			Namespace:    namespace,
			CheckpointID: cpName,
		})
		require.Error(t, err)
		assert.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(err))
		require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(cp), &v1alpha1.Checkpoint{}))
	})

	t.Run("template read failure on apiReader fallback is internal", func(t *testing.T) {
		infraInstance, fc := NewTestInfra(t)
		cacheClient, ok := infraInstance.Cache.GetClient().(client.WithWatch)
		require.True(t, ok)
		apiReader, ok := fc.(client.WithWatch)
		require.True(t, ok)
		infraInstance.Cache = &apiReaderOverrideCache{
			Provider: infraInstance.Cache,
			apiReader: interceptor.NewClient(apiReader, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, isTemplate := obj.(*v1alpha1.SandboxTemplate); isTemplate {
						return apierrors.NewServiceUnavailable("injected template read failure")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}),
			client: interceptor.NewClient(cacheClient, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, isTemplate := obj.(*v1alpha1.SandboxTemplate); isTemplate {
						return apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "sandboxtemplates"}, key.Name)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}),
		}

		cp := &v1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Name: cpName, Namespace: namespace},
			Status:     v1alpha1.CheckpointStatus{CheckpointId: cpName},
		}
		require.NoError(t, fc.Create(t.Context(), cp))
		require.NoError(t, fc.Create(t.Context(), &v1alpha1.SandboxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: cpName, Namespace: namespace},
		}))

		err := infraInstance.DeleteCheckpoint(t.Context(), infra.DeleteCheckpointOptions{
			Namespace:    namespace,
			CheckpointID: cpName,
		})
		require.Error(t, err)
		assert.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(err))
		assert.Contains(t, err.Error(), "injected template read failure")
		require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(cp), &v1alpha1.Checkpoint{}))
	})
}

func TestInfra_HasCheckpointLookupErrors(t *testing.T) {
	for _, tt := range []struct {
		name     string
		cacheErr error
	}{
		{name: "cache unavailable", cacheErr: apierrors.NewServiceUnavailable("injected cache list failure")},
		{
			name:     "missing API resource is a cache read failure",
			cacheErr: apierrors.NewNotFound(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "checkpoints"}, ""),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			instance, _ := NewTestInfra(t)
			instance.Cache = &checkpointLookupTestCache{Provider: instance.Cache, err: tt.cacheErr}
			found, err := instance.HasCheckpoint(t.Context(), infra.HasCheckpointOptions{Namespace: "default", CheckpointID: "test-checkpoint"})
			assert.False(t, found)
			require.ErrorIs(t, err, tt.cacheErr)
		})
	}
}

func TestBuildClaimError_PreservesTerminalError(t *testing.T) {
	tests := []struct {
		name            string
		err             error
		lastError       error
		failures        []infra.PickSandboxFailure
		expectErrorCode managererrors.ErrorCode
		expectCause     bool
	}{
		{
			name:            "nil error returns nil",
			err:             nil,
			expectErrorCode: "",
		},
		{
			name:            "terminal ErrorBadRequest preserved",
			err:             managererrors.NewError(managererrors.ErrorBadRequest, "quota exceeded"),
			lastError:       nil,
			expectErrorCode: managererrors.ErrorBadRequest,
			expectCause:     true,
		},
		{
			name:            "terminal ErrorInternal preserved",
			err:             managererrors.NewError(managererrors.ErrorInternal, "RBAC issue"),
			lastError:       nil,
			expectErrorCode: managererrors.ErrorInternal,
			expectCause:     true,
		},
		{
			name:            "non-terminal error wrapped as Internal",
			err:             fmt.Errorf("retry exhausted"),
			lastError:       fmt.Errorf("last attempt failed"),
			expectErrorCode: managererrors.ErrorInternal,
			expectCause:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildClaimError(tt.err, tt.lastError, tt.failures)
			if tt.err == nil {
				assert.Nil(t, result)
				return
			}
			code := managererrors.GetErrCode(result)
			assert.Equal(t, tt.expectErrorCode, code)
			assert.Equal(t, tt.expectCause, errors.Is(result, tt.err))
		})
	}
}

func TestBuildCloneError(t *testing.T) {
	classified := managererrors.NewError(managererrors.ErrorBadRequest, "classified error")
	alreadyExists := apierrors.NewAlreadyExists(schema.GroupResource{
		Group:    "agents.kruise.io",
		Resource: "sandboxes",
	}, "test-sandbox")
	ordinary := errors.New("ordinary error")
	tests := []struct {
		name        string
		err         error
		expectError string
		expectCode  managererrors.ErrorCode
		expectCause bool
		expectSame  bool
	}{
		{
			name: "nil error returns nil",
		},
		{
			name:        "classified manager error passes through",
			err:         classified,
			expectError: "classified error",
			expectCode:  managererrors.ErrorBadRequest,
			expectCause: true,
			expectSame:  true,
		},
		{
			name:        "already exists remains conflict and preserves cause",
			err:         alreadyExists,
			expectError: "already exists",
			expectCode:  managererrors.ErrorConflict,
			expectCause: true,
		},
		{
			name:        "ordinary error becomes internal and preserves cause",
			err:         ordinary,
			expectError: ordinary.Error(),
			expectCode:  managererrors.ErrorInternal,
			expectCause: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := buildCloneError(tt.err)
			if tt.err == nil {
				require.NoError(t, result)
				return
			}
			require.Error(t, result)
			assert.Contains(t, result.Error(), tt.expectError)
			assert.Equal(t, tt.expectCode, managererrors.GetErrCode(result))
			assert.Equal(t, tt.expectCause, errors.Is(result, tt.err))
			if tt.expectSame {
				assert.Same(t, tt.err, result)
			}
		})
	}
}

func TestFinishCreationError(t *testing.T) {
	tests := []struct {
		name            string
		err             error
		operation       string
		expectErrorCode managererrors.ErrorCode
		expectContains  string
	}{
		{
			name:            "BadRequest classification is preserved as-is",
			err:             managererrors.NewError(managererrors.ErrorBadRequest, "quota exceeded"),
			operation:       "claim",
			expectErrorCode: managererrors.ErrorBadRequest,
			// Preserved verbatim, not re-wrapped with operation.
			expectContains: "quota exceeded",
		},
		{
			name:            "Internal classification is preserved as-is",
			err:             managererrors.NewError(managererrors.ErrorInternal, "platform issue"),
			operation:       "claim",
			expectErrorCode: managererrors.ErrorInternal,
			expectContains:  "platform issue",
		},
		{
			name:            "NotFound classification is preserved as-is",
			err:             managererrors.NewError(managererrors.ErrorNotFound, "template missing"),
			operation:       "claim",
			expectErrorCode: managererrors.ErrorNotFound,
			expectContains:  "template missing",
		},
		{
			name:            "untyped error is wrapped as Internal with context",
			err:             fmt.Errorf("retry exhausted"),
			operation:       "claim",
			expectErrorCode: managererrors.ErrorInternal,
			expectContains:  "failed to claim sandbox: retry exhausted",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := finishCreation(t.Context(), createOptions{}, nil, tt.err, tt.operation)
			assert.Equal(t, tt.expectErrorCode, managererrors.GetErrCode(result))
			assert.Contains(t, result.Error(), tt.expectContains)
		})
	}
}
