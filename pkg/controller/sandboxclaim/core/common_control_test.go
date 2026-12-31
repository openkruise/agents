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

package core

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/autopause"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/externalhook"
	"github.com/openkruise/agents/pkg/features"
	claimengine "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils/csiutils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/pkg/utils/sidecarutils"
	testutils "github.com/openkruise/agents/test/utils"
)

func TestEnsureClaimResumesInterruptedStartup(t *testing.T) {
	for _, tt := range []struct {
		name               string
		fail, notReady     bool
		readyStatusDelayed bool
		poolDroppedProbe   bool
	}{
		{name: "successful recovery"}, {name: "delivery failure", fail: true}, {name: "temporary NotReady", notReady: true},
		{name: "recovery holds the replica slot before Ready is persisted", readyStatusDelayed: true},
		{name: "recovery does not revalidate against a pool that removed a probe", poolDroppedProbe: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			processServer := testutils.NewTestRuntimeServer(testutils.TestRuntimeServerOptions{
				RunCommandImmediately: true,
				RunCommandResult: runtimeclient.RunCommandResult{Exited: true,
					Stdout: []string{"/mnt/envd/claim/.startup-TEST000000\n"}},
			})
			defer processServer.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/files" {
					processServer.Config.Handler.ServeHTTP(w, r)
					return
				}
				if r.Method == http.MethodGet {
					http.NotFound(w, r)
					return
				}
				if tt.fail {
					http.Error(w, "failed", http.StatusForbidden)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			claim := &agentsv1alpha1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "claim-uid"}, Spec: agentsv1alpha1.SandboxClaimSpec{SkipInitRuntime: true, WaitReadyTimeout: &metav1.Duration{Duration: 50 * time.Millisecond}}}
			pool := &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool"}, Spec: agentsv1alpha1.SandboxSetSpec{StartupMode: agentsv1alpha1.StartupModeDeferred}}
			box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "owned", Namespace: "default", UID: "box-uid", Labels: map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True}, Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner: string(claim.UID), agentsv1alpha1.AnnotationRuntimeURL: server.URL,
				agentsv1alpha1.AnnotationRuntimeAccessToken: runtimeclient.AccessToken,
				agentsv1alpha1.AnnotationInitRuntimeRequest: `{"skipInit":true}`,
			}}, Spec: agentsv1alpha1.SandboxSpec{StartupMode: agentsv1alpha1.StartupModeDeferred}, Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning, PodInfo: agentsv1alpha1.PodInfo{PodUID: "pod-uid", PodIP: "127.0.0.1"}, Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}}}
			if tt.notReady || tt.readyStatusDelayed {
				box.Status.Conditions[0].Status = metav1.ConditionFalse
				box.Status.Conditions[0].Reason = "StartupDeliveryPending"
			}
			if tt.poolDroppedProbe {
				claim.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{Pause: &agentsv1alpha1.PausePolicy{
					WhenProbedIdleState: &agentsv1alpha1.ProbedIdleStateRule{Probe: "Active"},
				}}
				box.Spec.AutoPausePolicy = claim.Spec.AutoPausePolicy.DeepCopy()
				box.Spec.Probes = []agentsv1alpha1.Probe{{Name: "Active"}}
				_, validationErr := (&commonControl{}).buildClaimOptions(t.Context(), claim, pool)
				require.ErrorIs(t, validationErr, ErrInvalidClaimSpec)
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: box.Name, Namespace: box.Namespace, UID: box.Status.PodInfo.PodUID,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, agentsv1alpha1.GroupVersion.WithKind("Sandbox"))},
			}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
			if tt.notReady {
				pod.Status.Conditions[0].Status = corev1.ConditionFalse
			}
			spare := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "spare", Namespace: box.Namespace, UID: "spare-uid",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, agentsv1alpha1.SandboxSetControllerKind)},
				Labels:          map[string]string{agentsv1alpha1.LabelSandboxPool: pool.Name, agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.False}},
				Spec: box.Spec, Status: *box.Status.DeepCopy()}
			spare.Status.Conditions[0].Status = metav1.ConditionTrue
			provider, cli, err := cachetest.NewTestCache(t, box, pod, spare)
			require.NoError(t, err)
			control := NewCommonControl(cli, record.NewFakeRecorder(20), provider, nil).(*commonControl)
			status := &agentsv1alpha1.SandboxClaimStatus{}
			strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: pool, NewStatus: status})
			if tt.fail || tt.notReady {
				require.Error(t, err)
				assert.Zero(t, status.ClaimedReplicas)
				assert.False(t, strategy.Immediate)
			} else {
				require.NoError(t, err)
				assert.Zero(t, status.ClaimedReplicas)
				assert.False(t, strategy.Immediate)
				assertOwned := func() *agentsv1alpha1.Sandbox {
					owned, err := provider.ListSandboxes(t.Context(), cache.ListSandboxesOptions{User: string(claim.UID), Namespace: claim.Namespace})
					require.NoError(t, err)
					require.Len(t, owned, 1)
					require.Equal(t, box.UID, owned[0].UID)
					request, err := runtimeclient.GetInitRuntimeRequest(owned[0])
					require.NoError(t, err)
					require.True(t, request.StartupDelivered)
					return owned[0]
				}
				stored := assertOwned()
				if tt.readyStatusDelayed {
					strategy, err = control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: pool, NewStatus: status})
					require.NoError(t, err)
					assert.Zero(t, status.ClaimedReplicas)
					assert.False(t, strategy.Immediate)
					stored = assertOwned().DeepCopy()
					stored.Status.Conditions[0].Status = metav1.ConditionTrue
					require.NoError(t, cli.Status().Update(t.Context(), stored))
				}
				strategy, err = control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: pool, NewStatus: status})
				require.NoError(t, err)
				assert.EqualValues(t, 1, status.ClaimedReplicas)
				assert.True(t, strategy.Immediate)
				assertOwned()
			}
		})
	}
}

// ownershipSnapshotCache lets a test change ownership right after the
// controller's first ownership read, as an informer would between two reads.
type ownershipSnapshotCache struct {
	cache.Provider
	afterList func()
	once      sync.Once
}

func (c *ownershipSnapshotCache) ListSandboxes(ctx context.Context, opts cache.ListSandboxesOptions) ([]*agentsv1alpha1.Sandbox, error) {
	boxes, err := c.Provider.ListSandboxes(ctx, opts)
	c.once.Do(c.afterList)
	return boxes, err
}

func TestEnsureClaimClaimingCountsOwnershipFromRecoverySnapshot(t *testing.T) {
	for _, tt := range []struct {
		name     string
		replicas int32
	}{
		{name: "a Ready flip after the ownership read is not a deficit", replicas: 1},
		{name: "a genuine deficit still proceeds to pick in the same pass", replicas: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claim := &agentsv1alpha1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "claim-uid"}, Spec: agentsv1alpha1.SandboxClaimSpec{
				Replicas: ptr.To(tt.replicas), SkipInitRuntime: true, WaitReadyTimeout: &metav1.Duration{Duration: 50 * time.Millisecond},
			}}
			pool := &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool"}, Spec: agentsv1alpha1.SandboxSetSpec{StartupMode: agentsv1alpha1.StartupModeDeferred}}
			box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "owned", Namespace: "default", UID: "box-uid", Labels: map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True}, Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner:              string(claim.UID),
				agentsv1alpha1.AnnotationInitRuntimeRequest: `{"skipInit":true,"startupDelivered":true,"startupPodUID":"pod-uid"}`,
			}}, Spec: agentsv1alpha1.SandboxSpec{StartupMode: agentsv1alpha1.StartupModeDeferred}, Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning, PodInfo: agentsv1alpha1.PodInfo{PodUID: "pod-uid"}, Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: box.Name, Namespace: box.Namespace, UID: box.Status.PodInfo.PodUID,
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, agentsv1alpha1.GroupVersion.WithKind("Sandbox"))},
			}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
			provider, cli, err := cachetest.NewTestCache(t, pool, box, pod)
			require.NoError(t, err)
			flipped := &ownershipSnapshotCache{Provider: provider, afterList: func() {
				// The informer observes A losing Ready after recovery has read it.
				stored := &agentsv1alpha1.Sandbox{}
				require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), stored))
				stored.Status.Conditions[0].Status = metav1.ConditionFalse
				stored.Status.Conditions[0].Reason = "StartupDeliveryPending"
				require.NoError(t, cli.Status().Update(t.Context(), stored))
			}}
			recorder := record.NewFakeRecorder(20)
			control := NewCommonControl(cli, recorder, flipped, nil).(*commonControl)
			status := &agentsv1alpha1.SandboxClaimStatus{}
			strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: pool, NewStatus: status})
			require.NoError(t, err)
			owned, err := provider.ListSandboxes(t.Context(), cache.ListSandboxesOptions{User: string(claim.UID), Namespace: claim.Namespace})
			require.NoError(t, err)
			ownedUIDs := make([]types.UID, 0, len(owned))
			for _, item := range owned {
				ownedUIDs = append(ownedUIDs, item.UID)
			}
			assert.Equal(t, []types.UID{box.UID}, ownedUIDs)
			assert.EqualValues(t, 1, status.ClaimedReplicas)
			if tt.replicas == 1 {
				// The delivered instance is counted from the recovery snapshot.
				assert.True(t, strategy.Immediate)
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, "ClaimCompleted")
				default:
					t.Fatal("the satisfied Claim must complete")
				}
			} else {
				// The pool is empty, so picking reports no stock in this same pass
				// instead of waiting for ownership that already settled.
				assert.Equal(t, ClaimRetryInterval, strategy.After)
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, "NoAvailableSandboxes")
				default:
					t.Fatal("a genuine deficit must reach the pick in the same pass")
				}
			}
		})
	}
}

func TestBuildDeferredClaimOptions(t *testing.T) {
	for _, tt := range []struct {
		name     string
		mode     agentsv1alpha1.StartupMode
		command  []string
		key      string
		wantErr  bool
		wantData bool
	}{
		{name: "command-less Deferred retains startup data", mode: agentsv1alpha1.StartupModeDeferred, wantData: true},
		{name: "command override", mode: agentsv1alpha1.StartupModeDeferred, wantData: true, command: []string{"printf", "claim"}},
		{name: "Immediate skips /init without retaining startup data", mode: agentsv1alpha1.StartupModeImmediate},
		{name: "immediate rejects command", command: []string{"printf"}, wantErr: true},
		{name: "reserved env rejected", mode: agentsv1alpha1.StartupModeDeferred, key: "_rwe_cmd_script", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claim := &agentsv1alpha1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{UID: "claim-uid"}, Spec: agentsv1alpha1.SandboxClaimSpec{SkipInitRuntime: true, Command: tt.command, EnvVars: map[string]string{"APP_MODE": "test"}}}
			if tt.key != "" {
				claim.Spec.EnvVars = map[string]string{tt.key: "value"}
			}
			pool := &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool"}, Spec: agentsv1alpha1.SandboxSetSpec{StartupMode: tt.mode, TemplateRef: &agentsv1alpha1.SandboxTemplateRef{Name: "not-looked-up"}}}
			opts, err := (&commonControl{}).buildClaimOptions(t.Context(), claim, pool)
			if tt.wantErr {
				require.ErrorIs(t, err, ErrInvalidClaimSpec)
				return
			}
			require.NoError(t, err)
			if tt.wantData {
				require.NotNil(t, opts.InitRuntime)
				assert.True(t, opts.InitRuntime.SkipInit)
				assert.Equal(t, tt.command, opts.InitRuntime.Command)
				assert.Equal(t, claim.Spec.EnvVars, opts.InitRuntime.EnvVars)
			} else {
				assert.Nil(t, opts.InitRuntime)
			}
		})
	}
}

func TestNewCommonControl(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	fakeRecorder := record.NewFakeRecorder(10)

	// NewCommonControl should handle nil cache/client gracefully
	control := NewCommonControl(fakeClient, fakeRecorder, nil, nil)

	require.NotNil(t, control, "NewCommonControl() returned nil")

	// Check it implements the interface
	var _ ClaimControl = control
}

func TestRequeueStrategy_Factories(t *testing.T) {
	tests := []struct {
		name             string
		factory          func() RequeueStrategy
		expectedStrategy RequeueStrategy
	}{
		{
			name:    "RequeueImmediately",
			factory: RequeueImmediately,
			expectedStrategy: RequeueStrategy{
				Immediate: true,
				After:     0,
			},
		},
		{
			name:    "NoRequeue",
			factory: NoRequeue,
			expectedStrategy: RequeueStrategy{
				Immediate: false,
				After:     0,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.factory()
			assert.Equal(t, tt.expectedStrategy.Immediate, got.Immediate, "Immediate mismatch")
			assert.Equal(t, tt.expectedStrategy.After, got.After, "After mismatch")
		})
	}

	// Test RequeueAfter separately with different durations
	t.Run("RequeueAfter", func(t *testing.T) {
		durations := []time.Duration{
			1 * time.Second,
			5 * time.Minute,
			1 * time.Hour,
		}
		for _, d := range durations {
			t.Run(d.String(), func(t *testing.T) {
				got := RequeueAfter(d)
				assert.False(t, got.Immediate, "RequeueAfter(%v).Immediate should be false", d)
				assert.Equal(t, d, got.After, "RequeueAfter(%v).After mismatch", d)
			})
		}
	})
}

func TestNewClaimControl(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	fakeRecorder := record.NewFakeRecorder(10)

	controls := NewClaimControl(fakeClient, fakeRecorder, nil, nil)

	require.NotNil(t, controls, "NewClaimControl() returned nil")

	// Verify the map contains expected control
	commonControl, exists := controls[CommonControlName]
	require.True(t, exists, "NewClaimControl() missing CommonControlName key")
	require.NotNil(t, commonControl, "NewClaimControl() CommonControl is nil")

	// Verify it implements the interface
	var _ ClaimControl = commonControl
}

// TestNewClaimControl_ForwardsRuntimeTLSBundle pins the bundle handoff from
// NewClaimControl down to the concrete control. commonControl is the only place
// that can supply the bundle to TryClaimSandbox, so a dropped argument here
// would silently reintroduce failing claims for TLS-capable sandboxes.
func TestNewClaimControl_ForwardsRuntimeTLSBundle(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	bundle := &runtimeclient.TLSBundle{CABundle: []byte("test-ca")}

	controls := NewClaimControl(fakeClient, record.NewFakeRecorder(10), nil, bundle)

	control, exists := controls[CommonControlName]
	require.True(t, exists, "NewClaimControl() missing CommonControlName key")
	cc, ok := control.(*commonControl)
	require.True(t, ok, "CommonControlName should map to *commonControl")
	assert.Same(t, bundle, cc.runtimeTLSBundle, "runtime TLS bundle must be forwarded to commonControl")
}

func TestCommonControl_BuildClaimOptionsScopesToClaimNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()
	control := NewCommonControl(fakeClient, record.NewFakeRecorder(10), nil, nil).(*commonControl)

	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-claim",
			Namespace: "team-a",
			UID:       "test-uid",
		},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName:    "shared-pool",
			SkipInitRuntime: true,
		},
	}
	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-pool",
			Namespace: "team-a",
		},
	}

	opts, err := control.buildClaimOptions(context.Background(), claim, sandboxSet)
	require.NoError(t, err)
	assert.Equal(t, claim.Namespace, opts.Namespace)
}

func TestCommonControl_BuildCheckpointClaimSandbox(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	requestedMounts := []agentsv1alpha1.CSIMountConfig{{PvName: "claim-pv", MountPath: "/claim-data", SubPath: "claim", ReadOnly: true}}
	for _, tt := range []struct {
		name               string
		configurationDelta bool
		podDelta           string
		mounts             []agentsv1alpha1.CSIMountConfig
		emptyGeneratedAuth bool
		memory             bool
		withRuntime        bool
		disableProbes      bool
		mutate             func(*agentsv1alpha1.SandboxClaim, *agentsv1alpha1.Checkpoint, *agentsv1alpha1.SandboxSpec)
		wantInvalid        bool
		wantWebhookTrigger bool
	}{
		{name: "invalid recovery template label", wantInvalid: true, mutate: func(_ *agentsv1alpha1.SandboxClaim, cp *agentsv1alpha1.Checkpoint, _ *agentsv1alpha1.SandboxSpec) {
			cp.Status.SandboxTemplateName = "invalid/name"
		}},
		{name: "incompatible runtime override", wantInvalid: true, mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, _ *agentsv1alpha1.SandboxSpec) {
			claim.Spec.Runtimes = []agentsv1alpha1.RuntimeConfig{{Name: "other-runtime"}}
		}},
		{name: "same runtime override", withRuntime: true, mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, spec *agentsv1alpha1.SandboxSpec) {
			claim.Spec.Runtimes = spec.DeepCopy().Runtimes
		}},
		{name: "runtime cannot skip identity initialization", withRuntime: true, wantInvalid: true, mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, _ *agentsv1alpha1.SandboxSpec) {
			claim.Spec.SkipInitRuntime = true
		}},
		{name: "envVars require a runtime", wantInvalid: true, mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, _ *agentsv1alpha1.SandboxSpec) {
			claim.Spec.EnvVars = map[string]string{"NEW_ENV": "value"}
		}},
		{name: "mounts require a runtime", wantInvalid: true, mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, _ *agentsv1alpha1.SandboxSpec) {
			claim.Spec.DynamicVolumesMount = requestedMounts
		}},
		{name: "disabled probe overrides", disableProbes: true, wantInvalid: true, mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, _ *agentsv1alpha1.SandboxSpec) {
			claim.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{}
		}},
		{name: "invalid probe handler", wantInvalid: true, mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, _ *agentsv1alpha1.SandboxSpec) {
			claim.Spec.Probes = []agentsv1alpha1.Probe{{Name: "idle"}}
		}},
		{name: "merged probes exceed the limit", wantInvalid: true, mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, spec *agentsv1alpha1.SandboxSpec) {
			for i := 0; i < autopause.MaxSandboxProbes; i++ {
				spec.Probes = append(spec.Probes, agentsv1alpha1.Probe{Name: fmt.Sprintf("probe-%d", i)})
			}
			claim.Spec.Probes = []agentsv1alpha1.Probe{{Name: "extra", Probe: corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}}}
		}},
		{name: "empty policy is rejected", wantInvalid: true, mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, _ *agentsv1alpha1.SandboxSpec) {
			claim.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{}
		}},
		{name: "merge probes and apply policy", mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, _ *agentsv1alpha1.SandboxSpec) {
			claim.Spec.Probes = []agentsv1alpha1.Probe{{Name: "idle", Probe: corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}}}
			claim.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{Resume: &agentsv1alpha1.ResumePolicy{OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{}}}
		}},
		{name: "empty deltas inherit the baseline"},
		{name: "apply configuration differences only to the Sandbox CR", configurationDelta: true, podDelta: `{"spec":{"containers":[{"name":"injected","image":"runtime:v1"}]}}`},
		{name: "Claim does not decode or apply Pod patches", configurationDelta: true, podDelta: `{"spec":{"containers":"invalid"}}`},
		{name: "empty mount list does not inherit Checkpoint annotations", mounts: []agentsv1alpha1.CSIMountConfig{}},
		{name: "empty generated authorization preserves explicit Claim authorization", mounts: requestedMounts, emptyGeneratedAuth: true},
		{name: "use explicit dynamic mounts from the Claim", mounts: requestedMounts},
		{name: "memory snapshot uses explicit dynamic mounts from the Claim", mounts: requestedMounts, memory: true},
		{name: "template-armed external webhook copied to sandbox metadata", wantWebhookTrigger: true, mutate: func(_ *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint, spec *agentsv1alpha1.SandboxSpec) {
			if spec.Template.Annotations == nil {
				spec.Template.Annotations = map[string]string{}
			}
			spec.Template.Annotations[agentsv1alpha1.AnnotationExternalSandboxWebhook] = "true"
			if spec.Template.Labels == nil {
				spec.Template.Labels = map[string]string{}
			}
			spec.Template.Labels[agentsv1alpha1.AnnotationExternalSandboxWebhook] = "true"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			originalGates := map[string]bool{
				string(features.AutoPauseControllerGate): utilfeature.DefaultFeatureGate.Enabled(features.AutoPauseControllerGate),
				string(features.KruiseIntegrationGate):   utilfeature.DefaultFeatureGate.Enabled(features.KruiseIntegrationGate),
			}
			require.NoError(t, utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
				string(features.AutoPauseControllerGate): !tt.disableProbes,
				string(features.KruiseIntegrationGate):   true,
			}))
			t.Cleanup(func() { require.NoError(t, utilfeature.DefaultMutableFeatureGate.SetFromMap(originalGates)) })
			tpl := &agentsv1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "baseline", Namespace: "default", UID: "template-uid"},
				Spec: agentsv1alpha1.SandboxTemplateSpec{
					Template:           &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}}}},
					PersistentContents: []string{agentsv1alpha1.CheckpointPersistentContentFilesystem},
				},
			}
			if len(tt.mounts) > 0 || tt.withRuntime {
				tpl.Spec.Runtimes = []agentsv1alpha1.RuntimeConfig{{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime}}
			}
			cp := &agentsv1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: tpl.Namespace, Annotations: map[string]string{
					agentsv1alpha1.AnnotationCSIVolumeConfig: `[{"pvName":"source-pv","mountPath":"/source-data"}]`,
				}},
				Status: agentsv1alpha1.CheckpointStatus{Phase: agentsv1alpha1.CheckpointSucceeded, CheckpointId: "snapshot-id", SandboxTemplateName: tpl.Name, SandboxTemplateUID: tpl.UID},
			}
			if tt.memory {
				cp.Spec.PersistentContents = []string{agentsv1alpha1.CheckpointPersistentContentMemory}
			}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tpl).Build()
			wantImage := "app:v1"
			if tt.configurationDelta {
				wantImage = "app:v2"
				source := &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: tpl.Namespace, UID: "source-uid"},
					Spec:       agentsv1alpha1.SandboxSpec{EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: tpl.Spec.Template.DeepCopy()}},
				}
				source.Spec.Template.Spec.Containers[0].Image = wantImage
				source.Spec.Template.Annotations = map[string]string{"business": "source"}
				raw, err := sandboxtemplate.BuildSandboxTemplateDelta(tpl, source)
				require.NoError(t, err)
				cp.Status.SandboxTemplateDelta = raw
			}
			if tt.podDelta != "" {
				cp.Status.PodTemplateDelta.Raw = []byte(tt.podDelta)
			}
			spec, err := sandboxtemplate.BuildSandboxSpecFromCheckpoint(context.Background(), cli, cp)
			require.NoError(t, err)
			claim := &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: tpl.Namespace, UID: "claim-uid"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					CheckpointName: cp.Name,
					Annotations: map[string]string{
						"business":                                  "claim",
						agentsv1alpha1.AnnotationStorageAuth:        "storage-scope",
						agentsv1alpha1.AnnotationTokenRefreshStatus: "token-status",
					},
					DynamicVolumesMount: tt.mounts,
				},
			}
			control := NewCommonControl(cli, record.NewFakeRecorder(10), nil, nil).(*commonControl)
			if len(tt.mounts) > 0 {
				pv := &corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: tt.mounts[0].PvName},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
							Driver: "nasplugin.csi.alibabacloud.com", VolumeHandle: tt.mounts[0].PvName,
							VolumeAttributes: map[string]string{"path": "/shares/data"},
						}},
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
					},
				}
				mountCache, _, err := cachetest.NewTestCache(t, pv)
				require.NoError(t, err)
				control.cache = mountCache
				storageRegistry := storages.NewStorageProvider()
				storageRegistry.RegisterProvider(pv.Spec.CSI.Driver, &storages.MountProvider{})
				control.storageRegistry = storageRegistry
			}
			if tt.mutate != nil {
				tt.mutate(claim, cp, spec)
			}
			before := spec.DeepCopy()
			if tt.emptyGeneratedAuth {
				original := csiutils.BuildStorageAuthAnnotation
				called := false
				t.Cleanup(func() { csiutils.BuildStorageAuthAnnotation = original; assert.True(t, called) })
				csiutils.BuildStorageAuthAnnotation = func(context.Context, client.Client, []agentsv1alpha1.CSIMountConfig) (string, string, error) {
					called = true
					return agentsv1alpha1.AnnotationStorageAuth, "", nil
				}
			}
			box, err := control.buildCheckpointClaimSandbox(context.Background(), claim, cp, spec)
			assert.Equal(t, before, spec, "creating replicas must not modify the shared restore configuration")
			if tt.wantInvalid {
				require.ErrorIs(t, err, ErrInvalidClaimSpec)
				require.Nil(t, box)
				return
			}
			require.NoError(t, err)
			if len(claim.Spec.Probes) > 0 {
				assert.Equal(t, claim.Spec.Probes, box.Spec.Probes)
				assert.Equal(t, claim.Spec.AutoPausePolicy, box.Spec.AutoPausePolicy)
			}
			if checkpointHasAgentRuntime(spec) {
				initRequest, err := runtimeclient.GetInitRuntimeRequest(box)
				require.NoError(t, err)
				require.NotNil(t, initRequest)
				assert.NotEmpty(t, initRequest.AccessToken)
				assert.Equal(t, box.Annotations[agentsv1alpha1.AnnotationRuntimeAccessToken], initRequest.AccessToken)
				assert.Equal(t, claim.Spec.EnvVars, initRequest.EnvVars)
			}
			require.Len(t, box.Spec.Template.Spec.Containers, 1, "Pod injection content must not be mixed into the Sandbox template")
			assert.Equal(t, wantImage, box.Spec.Template.Spec.Containers[0].Image)
			assert.Equal(t, "claim", box.Spec.Template.Annotations["business"])
			assert.Equal(t, "storage-scope", box.Annotations[agentsv1alpha1.AnnotationStorageAuth])
			assert.Equal(t, "token-status", box.Annotations[agentsv1alpha1.AnnotationTokenRefreshStatus])
			assert.NotContains(t, box.Spec.Template.Annotations, agentsv1alpha1.AnnotationStorageAuth)
			assert.NotContains(t, box.Spec.Template.Annotations, agentsv1alpha1.AnnotationTokenRefreshStatus)
			assert.Equal(t, cp.Name, box.Annotations[agentsv1alpha1.AnnotationCheckpointName])
			assert.NotContains(t, box.Annotations, agentsv1alpha1.AnnotationClaimTime)
			assert.NotContains(t, box.Annotations, agentsv1alpha1.AnnotationRestoreFrom)
			assert.NotContains(t, box.Spec.Template.Annotations, agentsv1alpha1.AnnotationRestoreFrom)
			assert.NotContains(t, box.Spec.Template.Annotations, agentsv1alpha1.AnnotationCheckpointName)
			assert.Equal(t, agentsv1alpha1.ClaimMethodCheckpoint, box.Labels[agentsv1alpha1.LabelSandboxClaimMethod])
			if tt.wantWebhookTrigger {
				assert.Equal(t, "true", box.Annotations[agentsv1alpha1.AnnotationExternalSandboxWebhook])
				assert.Equal(t, "true", box.Labels[agentsv1alpha1.AnnotationExternalSandboxWebhook])
			}
			assert.Equal(t, tpl.Name, box.Annotations[agentsv1alpha1.AnnotationSandboxTemplate])
			assert.Equal(t, claim.Name, box.Labels[agentsv1alpha1.LabelSandboxClaimName])
			assert.Equal(t, tpl.Spec.PersistentContents, box.Spec.PersistentContents)
			assert.Empty(t, box.Spec.OndemandVolumesMount)
			if len(tt.mounts) > 0 {
				var gotMounts []agentsv1alpha1.CSIMountConfig
				require.NoError(t, json.Unmarshal([]byte(box.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig]), &gotMounts))
				assert.Equal(t, tt.mounts, gotMounts)
			} else {
				assert.NotContains(t, box.Annotations, agentsv1alpha1.AnnotationCSIVolumeConfig)
			}
			assert.Empty(t, box.OwnerReferences)
			other, err := control.buildCheckpointClaimSandbox(context.Background(), claim, cp, spec)
			require.NoError(t, err)
			box.Spec.Template.Spec.Containers[0].Image = "changed:v1"
			box.Spec.Template.Annotations["business"] = "changed"
			assert.Equal(t, wantImage, other.Spec.Template.Spec.Containers[0].Image)
			assert.Equal(t, "claim", other.Spec.Template.Annotations["business"])
			assert.Equal(t, before, spec, "replicas must not affect each other or modify the shared restore configuration")
		})
	}
}

func TestCommonControl_EnsureCheckpointClaim(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{runtimeclient.RuntimeServerSNI},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	require.NoError(t, err)
	bundle := &runtimeclient.TLSBundle{CABundle: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
	for _, tt := range []struct {
		name                                    string
		ready, delivered, mount                 bool
		initFailure, mountFailure               bool
		invalidInit, invalidMount, patchFailure bool
		claimTimeout, readyTimeout              bool
		missingCheckpoint, missingTemplate      bool
		replicas                                int32
		existingReplicas                        *int32
		wantCalls                               []string
		wantClaimed                             int32
		wantCompleted, wantErr                  bool
		wantCheckpointReads, wantTemplateReads  int
	}{
		{name: "Claim initializes after the Pod is ready", ready: true, replicas: 1, wantCalls: []string{"init"}, wantClaimed: 1, wantCompleted: true},
		{name: "unready Pod is neither initialized nor delivered", replicas: 1},
		{name: "full replica slots do not read a missing Checkpoint", replicas: 2, missingCheckpoint: true},
		{name: "full replica slots do not read a missing template", replicas: 2, missingTemplate: true},
		{name: "excess replicas do not read restore configuration", replicas: 1, existingReplicas: ptr.To(int32(2)), missingCheckpoint: true, missingTemplate: true},
		{name: "remaining replica slots require the Checkpoint", replicas: 2, existingReplicas: ptr.To(int32(1)), missingCheckpoint: true, wantCompleted: true, wantCheckpointReads: 1},
		{name: "remaining replica slots require the template", replicas: 2, existingReplicas: ptr.To(int32(1)), missingTemplate: true, wantCompleted: true, wantCheckpointReads: 1, wantTemplateReads: 1},
		{name: "delivered replica is not initialized again", ready: true, delivered: true, replicas: 1, wantClaimed: 1, wantCompleted: true},
		{name: "Claim mounts OSS after init completes", ready: true, mount: true, replicas: 1, wantCalls: []string{"init", "mount"}, wantClaimed: 1, wantCompleted: true},
		{name: "each replica is initialized and mounted separately", ready: true, mount: true, replicas: 2, wantCalls: []string{"init", "mount", "init", "mount"}, wantClaimed: 2, wantCompleted: true},
		{name: "init failure prevents delivery and mounting", ready: true, mount: true, initFailure: true, replicas: 1, wantCalls: []string{"init"}, wantErr: true},
		{name: "OSS mount failure prevents delivery", ready: true, mount: true, mountFailure: true, replicas: 1, wantCalls: []string{"init", "mount"}, wantErr: true},
		{name: "timed-out Claim does not execute init", ready: true, claimTimeout: true, replicas: 1, wantCompleted: true},
		{name: "replica wait timeout prevents init", ready: true, readyTimeout: true, replicas: 1, wantCompleted: true},
		{name: "unready replica wait timeout completes the Claim", readyTimeout: true, replicas: 1, wantCompleted: true},
		{name: "invalid init annotation prevents delivery", ready: true, invalidInit: true, replicas: 1, wantErr: true},
		{name: "invalid mount annotation prevents initialization", ready: true, invalidMount: true, replicas: 1, wantErr: true},
		{name: "delivery marker patch failure preserves the error", ready: true, patchFailure: true, replicas: 1, wantCalls: []string{"init"}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := make(chan string, 10)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				switch r.URL.Path {
				case "/init":
					var request struct {
						EnvVars     map[string]string `json:"envVars"`
						AccessToken string            `json:"accessToken"`
					}
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					assert.Equal(t, map[string]string{"CLAIM_ENV": "new"}, request.EnvVars)
					assert.Equal(t, "claim-token", request.AccessToken)
					calls <- "init"
					if tt.initFailure {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				case "/v1/storage/mounts":
					var request runtimeclient.CreateMountRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					assert.Equal(t, "ossplugin.csi.alibabacloud.com", request.Driver)
					assert.Equal(t, "/claim-data", request.PublishRequest.GetTargetPath())
					calls <- "mount"
					w.Header().Set("Content-Type", "application/json")
					assert.NoError(t, json.NewEncoder(w).Encode(runtimeclient.CreateMountResponse{Success: !tt.mountFailure, MountPath: "/claim-data", Message: "mount result"}))
				default:
					http.NotFound(w, r)
				}
			}))
			server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}
			server.StartTLS()
			t.Cleanup(server.Close)
			host, port, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(t, err)
			claim := &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "claim-uid"},
				Spec: agentsv1alpha1.SandboxClaimSpec{CheckpointName: "snapshot", Replicas: &tt.replicas,
					ClaimTimeout: &metav1.Duration{Duration: time.Minute}, WaitReadyTimeout: &metav1.Duration{Duration: time.Minute}},
			}
			start := metav1.Now()
			if tt.claimTimeout {
				start = metav1.NewTime(time.Now().Add(-2 * time.Minute))
			}
			status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming, ClaimStartTime: &start}
			tpl := &agentsv1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "baseline", Namespace: claim.Namespace, UID: "template-uid"},
				Spec:       agentsv1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}}}}},
			}
			cp := &agentsv1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: claim.Spec.CheckpointName, Namespace: claim.Namespace},
				Status: agentsv1alpha1.CheckpointStatus{Phase: agentsv1alpha1.CheckpointSucceeded, CheckpointId: "snapshot-id", SandboxTemplateName: tpl.Name, SandboxTemplateUID: tpl.UID}}
			pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "claim-pv"}, Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "ossplugin.csi.alibabacloud.com", VolumeHandle: "claim-pv"}},
				AccessModes:            []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			}}
			objects := []client.Object{pv}
			if !tt.missingCheckpoint {
				objects = append(objects, cp)
			}
			if !tt.missingTemplate {
				objects = append(objects, tpl)
			}
			existingReplicas := tt.replicas
			if tt.existingReplicas != nil {
				existingReplicas = *tt.existingReplicas
			}
			for i := int32(0); i < existingReplicas; i++ {
				box := &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("replica-%d", i), Namespace: claim.Namespace, UID: types.UID(fmt.Sprintf("replica-uid-%d", i)), CreationTimestamp: metav1.Now(),
						Annotations: map[string]string{agentsv1alpha1.AnnotationOwner: string(claim.UID), agentsv1alpha1.AnnotationRuntimeAccessToken: "claim-token",
							agentsv1alpha1.AnnotationRuntimeTLSPort: port, agentsv1alpha1.AnnotationInitRuntimeRequest: `{"envVars":{"CLAIM_ENV":"new"},"accessToken":"claim-token"}`}},
					Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxPending, PodInfo: agentsv1alpha1.PodInfo{PodIP: host}},
				}
				if tt.ready {
					box.Status.Phase = agentsv1alpha1.SandboxRunning
					box.Status.Conditions = []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}
				}
				if tt.delivered {
					box.Annotations[agentsv1alpha1.AnnotationClaimTime] = time.Now().Format(time.RFC3339)
				}
				if tt.mount {
					box.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig] = `[{"pvName":"claim-pv","mountPath":"/claim-data"}]`
				}
				if tt.readyTimeout {
					box.CreationTimestamp = metav1.NewTime(time.Now().Add(-2 * time.Minute))
				}
				if tt.invalidInit {
					box.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] = "{"
				}
				if tt.invalidMount {
					box.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig] = "{"
				}
				objects = append(objects, box)
			}
			testCache, cli, err := cachetest.NewTestCache(t, objects...)
			require.NoError(t, err)
			watchedClient, ok := cli.(client.WithWatch)
			require.True(t, ok)
			checkpointReads, templateReads := 0, 0
			patchErr := fmt.Errorf("injected delivery marker patch failure")
			countingClient := interceptor.NewClient(watchedClient, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if tt.patchFailure {
						return patchErr
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					switch obj.(type) {
					case *agentsv1alpha1.Checkpoint:
						checkpointReads++
					case *agentsv1alpha1.SandboxTemplate:
						templateReads++
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			control := NewCommonControl(countingClient, record.NewFakeRecorder(10), testCache, bundle).(*commonControl)
			registry := storages.NewStorageProvider()
			registry.RegisterProvider(pv.Spec.CSI.Driver, &storages.MountProvider{})
			control.storageRegistry = registry
			t.Cleanup(func() { checkpointClaimCreateExpectations.DeleteExpectations(string(claim.UID)) })
			strategy, err := control.ensureCheckpointClaim(t.Context(), ClaimArgs{Claim: claim, NewStatus: status})
			if tt.wantErr {
				require.Error(t, err)
				if tt.patchFailure {
					require.ErrorIs(t, err, patchErr)
				}
				if tt.invalidInit {
					var syntaxErr *json.SyntaxError
					require.ErrorAs(t, err, &syntaxErr)
				}
				if tt.invalidMount {
					require.ErrorContains(t, err, "failed to unmarshal csi mount options")
				}
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantClaimed, status.ClaimedReplicas)
			assert.Equal(t, tt.wantCompleted, status.Phase == agentsv1alpha1.SandboxClaimPhaseCompleted)
			if !tt.wantCompleted && !tt.wantErr {
				assert.Equal(t, RequeueAfter(ClaimRetryInterval), strategy)
				assert.Equal(t, fmt.Sprintf("Restoring checkpoint: %d/%d delivered; waiting for readiness, initialization and mounts", tt.wantClaimed, tt.replicas), status.Message)
			}
			var gotCalls []string
			for len(calls) > 0 {
				gotCalls = append(gotCalls, <-calls)
			}
			assert.Equal(t, tt.wantCalls, gotCalls)
			for i := int32(0); i < existingReplicas; i++ {
				box := &agentsv1alpha1.Sandbox{}
				require.NoError(t, cli.Get(t.Context(), client.ObjectKey{Namespace: claim.Namespace, Name: fmt.Sprintf("replica-%d", i)}, box))
				assert.Equal(t, tt.wantClaimed > 0, box.Annotations[agentsv1alpha1.AnnotationClaimTime] != "")
				for _, condition := range box.Status.Conditions {
					assert.NotEqual(t, string(agentsv1alpha1.RuntimeInitialized), condition.Type)
				}
			}
			if tt.wantClaimed > 0 || (!tt.wantCompleted && !tt.wantErr) {
				_, err = control.ensureCheckpointClaim(t.Context(), ClaimArgs{Claim: claim, NewStatus: status})
				require.NoError(t, err)
				assert.Empty(t, calls, "repeated reconciliations must not execute init or mount again")
			}
			assert.Equal(t, tt.wantCheckpointReads, checkpointReads, "only read Checkpoints when creating replicas")
			assert.Equal(t, tt.wantTemplateReads, templateReads, "only read templates when creating replicas")
		})
	}
}

func TestEnsureCheckpointClaimRejectsInvalidDeferredStartupData(t *testing.T) {
	var runtimeCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		runtimeCalls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	start := metav1.Now()
	replicas := int32(2)
	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "claim-uid"},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			CheckpointName:   "snapshot",
			Replicas:         &replicas,
			EnvVars:          map[string]string{"PATH": "/custom"},
			ClaimTimeout:     &metav1.Duration{Duration: time.Minute},
			WaitReadyTimeout: &metav1.Duration{Duration: time.Minute},
		},
	}
	status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming, ClaimStartTime: &start}
	tpl := &agentsv1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "baseline", Namespace: claim.Namespace, UID: "template-uid"},
		Spec: agentsv1alpha1.SandboxTemplateSpec{
			StartupMode: agentsv1alpha1.StartupModeDeferred,
			Runtimes:    []agentsv1alpha1.RuntimeConfig{{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime}},
			Template: &corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{agentsv1alpha1.AnnotationRuntimeURL: server.URL}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}}},
			},
		},
	}
	cp := &agentsv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{Name: claim.Spec.CheckpointName, Namespace: claim.Namespace},
		Status: agentsv1alpha1.CheckpointStatus{
			Phase:               agentsv1alpha1.CheckpointSucceeded,
			CheckpointId:        "snapshot-id",
			SandboxTemplateName: tpl.Name,
			SandboxTemplateUID:  tpl.UID,
		},
	}
	testCache, cli, err := cachetest.NewTestCache(t, cp, tpl)
	require.NoError(t, err)
	watchedClient, ok := cli.(client.WithWatch)
	require.True(t, ok)
	creates := 0
	countingClient := interceptor.NewClient(watchedClient, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			creates++
			return c.Create(ctx, obj, opts...)
		},
	})
	recorder := record.NewFakeRecorder(10)
	control := NewCommonControl(countingClient, recorder, testCache, nil).(*commonControl)
	t.Cleanup(func() { checkpointClaimCreateExpectations.DeleteExpectations(string(claim.UID)) })

	_, err = control.ensureCheckpointClaim(t.Context(), ClaimArgs{Claim: claim, NewStatus: status})
	require.NoError(t, err)
	assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
	assert.Zero(t, status.ClaimedReplicas)
	assert.Contains(t, status.Message, "PATH")
	assert.Contains(t, status.Message, "reserved")
	cond := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
	require.NotNil(t, cond)
	assert.Equal(t, "InvalidClaimSpec", cond.Reason)
	assert.Contains(t, cond.Message, "PATH")
	assert.Contains(t, cond.Message, "reserved")
	assert.Zero(t, creates)
	assert.Zero(t, runtimeCalls)
	list := &agentsv1alpha1.SandboxList{}
	require.NoError(t, cli.List(t.Context(), list, client.InNamespace(claim.Namespace)))
	assert.Empty(t, list.Items)
}

func TestCommonControl_CheckpointClaimCreation(t *testing.T) {
	for _, tt := range []struct {
		name         string
		mutate       func(*agentsv1alpha1.SandboxClaim, *agentsv1alpha1.Checkpoint)
		failure      string
		pending      bool
		expired      bool
		wantErr      bool
		wantReason   string
		wantCreated  int
		wantStrategy RequeueStrategy
	}{
		{name: "create the missing replicas", wantCreated: 2, wantStrategy: RequeueAfter(ClaimRetryInterval)},
		{name: "deleting Claim clears creation expectations", pending: true, mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint) {
			now := metav1.Now()
			claim.DeletionTimestamp = &now
		}},
		{name: "missing UID", wantReason: "InvalidClaimSpec", mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint) { claim.UID = "" }},
		{name: "two sources", wantReason: "InvalidClaimSpec", mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint) {
			claim.Spec.TemplateName = "pool"
		}},
		{name: "reserved identity annotation", wantReason: "InvalidClaimSpec", mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint) {
			claim.Spec.Annotations = map[string]string{agentsv1alpha1.AnnotationSandboxTemplate: "spoofed"}
		}},
		{name: "invalid delivery label", wantReason: "InvalidClaimSpec", mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint) { claim.Name = "invalid/name" }},
		{name: "zero replicas", wantReason: "InvalidClaimSpec", mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint) {
			claim.Spec.Replicas = ptr.To(int32(0))
		}},
		{name: "list failure", failure: "list", wantErr: true},
		{name: "Checkpoint read failure", failure: "checkpoint", wantErr: true},
		{name: "template read failure", failure: "template", wantErr: true},
		{name: "invalid restored template type", wantErr: true, mutate: func(_ *agentsv1alpha1.SandboxClaim, cp *agentsv1alpha1.Checkpoint) {
			cp.Status.SandboxTemplateDelta.Raw = []byte(`{"templatePatch":{"spec":{"containers":"invalid"}},"configurationPatch":{}}`)
		}},
		{name: "invalid runtime overrides complete the Claim", wantReason: "InvalidClaimSpec", mutate: func(claim *agentsv1alpha1.SandboxClaim, _ *agentsv1alpha1.Checkpoint) {
			claim.Spec.Runtimes = []agentsv1alpha1.RuntimeConfig{{Name: "other"}}
		}},
		{name: "uncertain Create failure is terminal", failure: "create", wantReason: "CheckpointRestoreFailed"},
		{name: "cancellation before Create", failure: "cancel", wantErr: true},
		{name: "wait for an unobserved creation", pending: true, wantStrategy: RequeueAfter(ClaimRetryInterval)},
		{name: "expired creation expectation completes the Claim", pending: true, expired: true, wantReason: "CheckpointRestoreFailed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			claim := &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "creation-claim-uid"},
				Spec:       agentsv1alpha1.SandboxClaimSpec{CheckpointName: "snapshot", Replicas: ptr.To(int32(2))},
			}
			tpl := &agentsv1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "baseline", Namespace: claim.Namespace, UID: "template-uid"},
				Spec:       agentsv1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}}}}},
			}
			cp := &agentsv1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: claim.Spec.CheckpointName, Namespace: claim.Namespace},
				Status:     agentsv1alpha1.CheckpointStatus{Phase: agentsv1alpha1.CheckpointSucceeded, CheckpointId: "snapshot-id", SandboxTemplateName: tpl.Name, SandboxTemplateUID: tpl.UID},
			}
			if tt.mutate != nil {
				tt.mutate(claim, cp)
			}
			claimKey := string(claim.UID)
			t.Cleanup(func() { checkpointClaimCreateExpectations.DeleteExpectations(claimKey) })
			if tt.pending {
				checkpointClaimCreateExpectations.ExpectScale(claimKey, expectations.Create, "unobserved")
			}
			if tt.expired {
				original := expectations.ExpectationTimeout
				expectations.ExpectationTimeout = -time.Second
				t.Cleanup(func() { expectations.ExpectationTimeout = original })
			}
			testCache, cli, err := cachetest.NewTestCache(t, cp, tpl)
			require.NoError(t, err)
			watchedClient, ok := cli.(client.WithWatch)
			require.True(t, ok)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			injectedErr := apierrors.NewForbidden(agentsv1alpha1.GroupVersion.WithResource("sandboxes").GroupResource(), "replica", fmt.Errorf("injected failure"))
			creates := 0
			controlledClient := interceptor.NewClient(watchedClient, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if tt.failure == "list" {
						return injectedErr
					}
					return c.List(ctx, list, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					switch obj.(type) {
					case *agentsv1alpha1.Checkpoint:
						if tt.failure == "checkpoint" {
							return injectedErr
						}
					case *agentsv1alpha1.SandboxTemplate:
						if tt.failure == "template" {
							return injectedErr
						}
					}
					err := c.Get(ctx, key, obj, opts...)
					if _, ok := obj.(*agentsv1alpha1.SandboxTemplate); ok && tt.failure == "cancel" {
						cancel()
					}
					return err
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					creates++
					if tt.failure == "create" {
						return injectedErr
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			recorder := record.NewFakeRecorder(10)
			control := NewCommonControl(controlledClient, recorder, testCache, nil).(*commonControl)
			start := metav1.Now()
			status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming, ClaimStartTime: &start}
			strategy, err := control.EnsureClaimClaiming(ctx, ClaimArgs{Claim: claim, NewStatus: status})
			if tt.wantErr {
				require.Error(t, err)
				if tt.failure == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
				}
				if tt.failure == "list" || tt.failure == "checkpoint" || tt.failure == "template" {
					require.ErrorIs(t, err, injectedErr)
				}
			} else {
				require.NoError(t, err)
			}
			if tt.wantReason != "" {
				assert.Equal(t, RequeueImmediately(), strategy)
				assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
				condition := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
				require.NotNil(t, condition)
				assert.Equal(t, tt.wantReason, condition.Reason)
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, "Warning "+tt.wantReason)
				default:
					t.Fatal("missing failure event")
				}
			} else {
				assert.Equal(t, tt.wantStrategy, strategy)
			}
			assert.Zero(t, status.ClaimedReplicas)
			boxes := &agentsv1alpha1.SandboxList{}
			require.NoError(t, cli.List(t.Context(), boxes))
			require.Len(t, boxes.Items, tt.wantCreated)
			if tt.wantCreated > 0 {
				assert.Equal(t, tt.wantCreated, creates)
				for _, box := range boxes.Items {
					assert.Equal(t, string(claim.UID), box.Annotations[agentsv1alpha1.AnnotationOwner])
					assert.Equal(t, cp.Name, box.Annotations[agentsv1alpha1.AnnotationCheckpointName])
					assert.Empty(t, box.Annotations[agentsv1alpha1.AnnotationClaimTime])
					assert.Empty(t, box.OwnerReferences)
				}
				strategy, err = control.EnsureClaimClaiming(ctx, ClaimArgs{Claim: claim, NewStatus: status})
				require.NoError(t, err)
				assert.Equal(t, RequeueAfter(ClaimRetryInterval), strategy)
				assert.Equal(t, tt.wantCreated, creates, "observing the replicas must not create replacements")
				assert.Empty(t, checkpointClaimCreateExpectations.GetExpectations(claimKey))
			} else if tt.failure != "create" {
				assert.Zero(t, creates)
			}
			if !claim.DeletionTimestamp.IsZero() {
				assert.Empty(t, checkpointClaimCreateExpectations.GetExpectations(claimKey))
			}
		})
	}
}

func TestCommonControl_EnsureClaimClaiming(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name             string
		claim            *agentsv1alpha1.SandboxClaim
		sandboxSet       *agentsv1alpha1.SandboxSet
		newStatus        *agentsv1alpha1.SandboxClaimStatus
		setupSandboxes   func(*testing.T) []*agentsv1alpha1.Sandbox
		expectedStrategy RequeueStrategy
		expectError      bool
		expectEvent      string
		checkStatus      func(*testing.T, *agentsv1alpha1.SandboxClaimStatus)
	}{
		{
			name: "no available sandboxes - should retry after interval",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Replicas:     int32Ptr(2),
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase:           agentsv1alpha1.SandboxClaimPhaseClaiming,
				ClaimedReplicas: 0,
			},
			setupSandboxes: func(t *testing.T) []*agentsv1alpha1.Sandbox {
				// No available sandboxes
				return nil
			},
			expectedStrategy: RequeueAfter(ClaimRetryInterval),
			expectError:      false,
			checkStatus: func(t *testing.T, status *agentsv1alpha1.SandboxClaimStatus) {
				assert.Equal(t, int32(0), status.ClaimedReplicas, "ClaimedReplicas mismatch")
			},
		},
		{
			name: "invalid reserved identity key - should complete without retry",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-invalid",
					Namespace: "default",
					UID:       "test-uid-invalid",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Replicas:     int32Ptr(1),
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxID: "spoofed-id",
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase:           agentsv1alpha1.SandboxClaimPhaseClaiming,
				ClaimedReplicas: 0,
			},
			expectedStrategy: NoRequeue(),
			expectError:      false,
			checkStatus: func(t *testing.T, status *agentsv1alpha1.SandboxClaimStatus) {
				assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
				assert.Contains(t, status.Message, agentsv1alpha1.LabelSandboxID)
				// User-facing message must show the validation reason,
				// not the internal claim-options wrapping.
				assert.NotContains(t, status.Message, "failed to build claim options")
				condition := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
				require.NotNil(t, condition)
				assert.Equal(t, "InvalidClaimSpec", condition.Reason)
				assert.Contains(t, condition.Message, agentsv1alpha1.LabelSandboxID)
				assert.NotContains(t, condition.Message, "failed to build claim options")
			},
		},
		{
			name: "invalid auto-pause policy completes without claiming or retry",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-invalid-policy",
					Namespace: "default",
					UID:       "test-uid-invalid-policy",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "test-template",
					Replicas:        int32Ptr(1),
					AutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-template", Namespace: "default"},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase: agentsv1alpha1.SandboxClaimPhaseClaiming,
			},
			expectedStrategy: NoRequeue(),
			expectEvent:      "Warning InvalidClaimSpec",
			checkStatus: func(t *testing.T, status *agentsv1alpha1.SandboxClaimStatus) {
				assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
				assert.Zero(t, status.ClaimedReplicas)
				condition := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
				require.NotNil(t, condition)
				assert.Equal(t, "InvalidClaimSpec", condition.Reason)
				assert.Contains(t, condition.Message, "at least one of pause.whenProbedIdleState")
			},
		},
		{
			name: "replicas already met - should transition to completed",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-2",
					Namespace: "default",
					UID:       "test-uid-2",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Replicas:     int32Ptr(2),
				},
				Status: agentsv1alpha1.SandboxClaimStatus{
					ClaimedReplicas: 2, // Already claimed 2
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase:           agentsv1alpha1.SandboxClaimPhaseClaiming,
				ClaimedReplicas: 2,
			},
			setupSandboxes: func(t *testing.T) []*agentsv1alpha1.Sandbox {
				// Create 2 sandboxes already claimed
				sandboxes := []*agentsv1alpha1.Sandbox{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "sandbox-1",
							Namespace: "default",
							Annotations: map[string]string{
								agentsv1alpha1.AnnotationOwner: "test-uid-2",
							},
							Labels: map[string]string{
								agentsv1alpha1.LabelSandboxTemplate:  "test-template",
								agentsv1alpha1.LabelSandboxIsClaimed: "true",
								agentsv1alpha1.LabelSandboxClaimName: "test-claim-2",
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "sandbox-2",
							Namespace: "default",
							Annotations: map[string]string{
								agentsv1alpha1.AnnotationOwner: "test-uid-2",
							},
							Labels: map[string]string{
								agentsv1alpha1.LabelSandboxTemplate:  "test-template",
								agentsv1alpha1.LabelSandboxIsClaimed: "true",
								agentsv1alpha1.LabelSandboxClaimName: "test-claim-2",
							},
						},
					},
				}
				return sandboxes
			},
			expectedStrategy: RequeueImmediately(), // Should requeue to transition to Completed
			expectError:      false,
			checkStatus: func(t *testing.T, status *agentsv1alpha1.SandboxClaimStatus) {
				assert.Equal(t, int32(2), status.ClaimedReplicas, "ClaimedReplicas mismatch")
			},
		},
		{
			name: "actualCount > statusCount - recovery from status update failure",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-3",
					Namespace: "default",
					UID:       "test-uid-3",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Replicas:     int32Ptr(3),
				},
				Status: agentsv1alpha1.SandboxClaimStatus{
					ClaimedReplicas: 1, // Status shows only 1 claimed
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase:           agentsv1alpha1.SandboxClaimPhaseClaiming,
				ClaimedReplicas: 1, // Initial status count
			},
			setupSandboxes: func(t *testing.T) []*agentsv1alpha1.Sandbox {
				// Create 2 sandboxes that are already claimed (simulating crash after claim but before status update)
				// The status says 1, but actually 2 are claimed
				sandboxes := []*agentsv1alpha1.Sandbox{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "sandbox-3a",
							Namespace: "default",
							Annotations: map[string]string{
								agentsv1alpha1.AnnotationOwner: "test-uid-3",
							},
							Labels: map[string]string{
								agentsv1alpha1.LabelSandboxTemplate:  "test-template",
								agentsv1alpha1.LabelSandboxIsClaimed: "true",
								agentsv1alpha1.LabelSandboxClaimName: "test-claim-3",
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "sandbox-3b",
							Namespace: "default",
							Annotations: map[string]string{
								agentsv1alpha1.AnnotationOwner: "test-uid-3",
							},
							Labels: map[string]string{
								agentsv1alpha1.LabelSandboxTemplate:  "test-template",
								agentsv1alpha1.LabelSandboxIsClaimed: "true",
								agentsv1alpha1.LabelSandboxClaimName: "test-claim-3",
							},
						},
					},
				}
				return sandboxes
			},
			expectedStrategy: RequeueAfter(ClaimRetryInterval), // Should retry to claim remaining 1
			expectError:      false,
			checkStatus: func(t *testing.T, status *agentsv1alpha1.SandboxClaimStatus) {
				assert.Equal(t, int32(2), status.ClaimedReplicas, "Expected ClaimedReplicas to be recovered to 2 (actualCount)")
			},
		},
		{
			name: "skip dead sandboxes",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-4",
					Namespace: "default",
					UID:       "test-uid-4",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Replicas:     int32Ptr(3),
				},
				Status: agentsv1alpha1.SandboxClaimStatus{
					ClaimedReplicas: 1, // Status shows only 1 claimed
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase:           agentsv1alpha1.SandboxClaimPhaseClaiming,
				ClaimedReplicas: 1, // Initial status count
			},
			setupSandboxes: func(t *testing.T) []*agentsv1alpha1.Sandbox {
				// Create 2 sandboxes that are already claimed (simulating crash after claim but before status update)
				// The status says 1, but actually 2 are claimed, including 1 dead sandbox
				sandboxes := []*agentsv1alpha1.Sandbox{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "sandbox-dead",
							Namespace: "default",
							Annotations: map[string]string{
								agentsv1alpha1.AnnotationOwner: "test-uid-4",
							},
							Labels: map[string]string{
								agentsv1alpha1.LabelSandboxTemplate:  "test-template",
								agentsv1alpha1.LabelSandboxIsClaimed: "true",
								agentsv1alpha1.LabelSandboxClaimName: "test-claim-3",
							},
						},
						Status: agentsv1alpha1.SandboxStatus{
							Phase: agentsv1alpha1.SandboxRunning,
							Conditions: []metav1.Condition{
								{
									Type:   string(agentsv1alpha1.SandboxConditionReady),
									Status: metav1.ConditionFalse,
								},
							},
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "sandbox-alive",
							Namespace: "default",
							Annotations: map[string]string{
								agentsv1alpha1.AnnotationOwner: "test-uid-4",
							},
							Labels: map[string]string{
								agentsv1alpha1.LabelSandboxTemplate:  "test-template",
								agentsv1alpha1.LabelSandboxIsClaimed: "true",
								agentsv1alpha1.LabelSandboxClaimName: "test-claim-3",
							},
						},
						Status: agentsv1alpha1.SandboxStatus{
							Phase: agentsv1alpha1.SandboxRunning,
							Conditions: []metav1.Condition{
								{
									Type:   string(agentsv1alpha1.SandboxConditionReady),
									Status: metav1.ConditionTrue,
								},
							},
						},
					},
				}
				return sandboxes
			},
			expectedStrategy: RequeueAfter(ClaimRetryInterval), // Should retry to claim remaining 1
			expectError:      false,
			checkStatus: func(t *testing.T, status *agentsv1alpha1.SandboxClaimStatus) {
				assert.Equal(t, int32(1), status.ClaimedReplicas, "Expected ClaimedReplicas to be still 1 (dead sandbox skipped)")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache, fakeClient, err := cachetest.NewTestCache(t, tt.claim, tt.sandboxSet)
			require.NoError(t, err, "Failed to create cache")

			// Start cache
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// Setup sandboxes
			if tt.setupSandboxes != nil {
				for _, sbx := range tt.setupSandboxes(t) {
					require.NoError(t, fakeClient.Create(ctx, sbx))
				}
			}

			fakeRecorder := record.NewFakeRecorder(100)

			control := NewCommonControl(fakeClient, fakeRecorder, cache, nil)

			args := ClaimArgs{
				Claim:      tt.claim,
				SandboxSet: tt.sandboxSet,
				NewStatus:  tt.newStatus,
			}

			strategy, err := control.EnsureClaimClaiming(ctx, args)

			// Check error
			if tt.expectError {
				assert.Error(t, err, "Expected error but got nil")
			} else {
				assert.NoError(t, err, "Unexpected error")
			}

			// Check requeue strategy
			if !tt.expectError {
				assert.Equal(t, tt.expectedStrategy, strategy)
			}

			// Check status updates
			if tt.checkStatus != nil && !tt.expectError {
				tt.checkStatus(t, tt.newStatus)
			}
			if tt.expectEvent != "" {
				select {
				case event := <-fakeRecorder.Events:
					assert.Contains(t, event, tt.expectEvent)
				default:
					t.Fatalf("expected event containing %q", tt.expectEvent)
				}
			}
		})
	}
}

func newClaimablePool() (*agentsv1alpha1.SandboxClaim, *agentsv1alpha1.SandboxSet, *agentsv1alpha1.Sandbox) {
	sbsName := "claimable-template"
	sbsUID := types.UID("sbs-uid-claimable")
	claimUID := types.UID("claim-uid-claimable")
	true_ := true

	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      sbsName,
			Namespace: "default",
			UID:       sbsUID,
		},
	}

	// Create an available sandbox in the pool:
	// - owned by SandboxSet (OwnerReference)
	// - Phase=Running, Ready=True, PodIP set
	// - has template label
	availableSandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "available-sbx-1",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: agentsv1alpha1.GroupVersion.String(),
					Kind:       "SandboxSet",
					Name:       sbsName,
					UID:        sbsUID,
					Controller: &true_,
				},
			},
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxTemplate: sbsName,
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			},
			PodInfo: agentsv1alpha1.PodInfo{
				PodIP: "10.0.0.1",
			},
		},
	}

	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "claimable-claim",
			Namespace: "default",
			UID:       claimUID,
		},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName:    sbsName,
			Replicas:        int32Ptr(1),
			SkipInitRuntime: true, // skip InitRuntime to avoid connecting to pod
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxClaimMethod: "forged-by-user",
				"user-label":                           "user-value",
			},
		},
	}

	return claim, sandboxSet, availableSandbox
}

func TestCommonControl_EnsureClaimClaiming_WarmPoolConflict(t *testing.T) {
	conflict := apierrors.NewConflict(agentsv1alpha1.Resource("sandboxes"), "warm", fmt.Errorf("modified"))
	for _, tt := range []struct {
		name        string
		writeErr    error
		failures    int
		wantUpdates int
		wantClaimed int32
		wantRequeue RequeueStrategy
	}{
		{"repick through the tenth attempt", conflict, 9, 10, 1, RequeueImmediately()},
		{"stop after ten conflicts", conflict, 10, 10, 0, RequeueAfter(ClaimRetryInterval)},
		{"unknown write outcome", apierrors.NewTimeoutError("unknown", 0), 1, 1, 0, RequeueAfter(ClaimRetryInterval)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				claim, set, ready := newClaimablePool()
				candidate := func(i int) *agentsv1alpha1.Sandbox {
					sbx := ready.DeepCopy()
					sbx.Name = fmt.Sprintf("warm-%d", i)
					sbx.UID = types.UID(sbx.Name)
					t.Cleanup(func() { expectations.ResourceVersionExpectationDelete(sbx) })
					return sbx
				}
				pool, fc, err := cachetest.NewTestCache(t, claim, set, candidate(0))
				require.NoError(t, err)
				updates := 0
				intercepted := cachetest.InterceptClient(pool, interceptor.Funcs{
					Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
						assert.Equal(t, fmt.Sprintf("warm-%d", updates), obj.GetName())
						updates++
						if updates <= tt.failures {
							// Only a fresh pool lookup can see the next ready sandbox.
							next := candidate(updates)
							assert.NoError(t, c.Create(ctx, next))
							next.Status = ready.Status
							assert.NoError(t, c.Status().Update(ctx, next))
							return tt.writeErr
						}
						return c.Update(ctx, obj, opts...)
					},
				})
				control := NewCommonControl(fc, record.NewFakeRecorder(10), intercepted, nil)
				status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming}
				start := time.Now()
				strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: set, NewStatus: status})
				require.NoError(t, err)
				assert.Zero(t, time.Since(start), "a warm lock conflict must not delay the next pick")
				assert.Equal(t, tt.wantUpdates, updates)
				assert.Equal(t, tt.wantClaimed, status.ClaimedReplicas)
				assert.Equal(t, tt.wantRequeue, strategy)
			})
		})
	}
}

func TestCommonControl_EnsureClaimClaiming_ClaimedGreaterThanZero(t *testing.T) {
	// This test covers the `if claimed > 0` branch in EnsureClaimClaiming,
	// ensuring sandboxset.IncSandboxesClaimedTotal is invoked.
	claim, sandboxSet, availableSandbox := newClaimablePool()
	cache, fakeClient, err := cachetest.NewTestCache(t, claim, sandboxSet, availableSandbox)
	require.NoError(t, err, "Failed to create cache")

	ctx := context.Background()
	fakeRecorder := record.NewFakeRecorder(100)
	control := NewCommonControl(fakeClient, fakeRecorder, cache, nil)

	newStatus := &agentsv1alpha1.SandboxClaimStatus{
		Phase:           agentsv1alpha1.SandboxClaimPhaseClaiming,
		ClaimedReplicas: 0,
	}

	args := ClaimArgs{
		Claim:      claim,
		SandboxSet: sandboxSet,
		NewStatus:  newStatus,
	}

	strategy, err := control.EnsureClaimClaiming(ctx, args)
	assert.NoError(t, err, "Unexpected error")

	// claimed > 0, should requeue immediately to continue
	assert.True(t, strategy.Immediate, "Expected RequeueImmediately when claimed > 0")
	assert.Equal(t, int32(1), newStatus.ClaimedReplicas, "ClaimedReplicas should be 1")

	claimed := &agentsv1alpha1.Sandbox{}
	require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(availableSandbox), claimed))
	assert.Equal(t, agentsv1alpha1.ClaimMethodHotStart, claimed.Labels[agentsv1alpha1.LabelSandboxClaimMethod], "controller claim must overwrite user-supplied claim method")

	var updated agentsv1alpha1.UpdatedMetadataInClaim
	require.NoError(t, json.Unmarshal([]byte(claimed.Annotations[agentsv1alpha1.AnnotationUpdatedMetadataInClaim]), &updated))
	assert.Contains(t, updated.Labels, "user-label")
	assert.NotContains(t, updated.Labels, agentsv1alpha1.LabelSandboxClaimMethod, "system claim method must not enter recycle metadata")
}

func TestCommonControl_EnsureClaimClaiming_ResourceResizeFeatureGatePrecondition(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	makeClaim := func(name string) *agentsv1alpha1.SandboxClaim {
		return &agentsv1alpha1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				UID:       types.UID(name + "-uid"),
			},
			Spec: agentsv1alpha1.SandboxClaimSpec{
				TemplateName: "test-template",
				Replicas:     int32Ptr(1),
				InplaceUpdate: &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{
					Resources: &agentsv1alpha1.SandboxClaimInplaceUpdateResourcesOptions{
						Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
					},
				},
			},
		}
	}

	makeSandboxSet := func() *agentsv1alpha1.SandboxSet {
		return &agentsv1alpha1.SandboxSet{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-template",
				Namespace: "default",
			},
		}
	}

	t.Run("feature gate disabled transitions claim to completed", func(t *testing.T) {
		cache, fakeClient, err := cachetest.NewTestCache(t)
		require.NoError(t, err)

		err = utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
			string(features.SandboxInPlaceResourceResizeGate): false,
		})
		require.NoError(t, err)
		defer func() {
			_ = utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
				string(features.SandboxInPlaceResourceResizeGate): true,
			})
		}()

		claim := makeClaim("gate-disabled")
		sbs := makeSandboxSet()
		newStatus := &agentsv1alpha1.SandboxClaimStatus{
			Phase: agentsv1alpha1.SandboxClaimPhaseClaiming,
		}

		control := NewCommonControl(fakeClient, record.NewFakeRecorder(10), cache, nil)

		strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{
			Claim:      claim,
			SandboxSet: sbs,
			NewStatus:  newStatus,
		})
		require.NoError(t, err)
		assert.Equal(t, NoRequeue(), strategy)
		assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, newStatus.Phase)
		assert.Contains(t, newStatus.Message, "disabled by feature gate")
		cond := GetClaimCondition(newStatus, string(agentsv1alpha1.SandboxClaimConditionCompleted))
		require.NotNil(t, cond)
		assert.Equal(t, "FeatureGateDisabled", cond.Reason)
	})

	t.Run("feature gate enabled continues claiming flow", func(t *testing.T) {
		cache, fakeClient, err := cachetest.NewTestCache(t)
		require.NoError(t, err)

		err = utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
			string(features.SandboxInPlaceResourceResizeGate): true,
		})
		require.NoError(t, err)

		claim := makeClaim("gate-enabled")
		sbs := makeSandboxSet()
		newStatus := &agentsv1alpha1.SandboxClaimStatus{
			Phase: agentsv1alpha1.SandboxClaimPhaseClaiming,
		}

		control := NewCommonControl(fakeClient, record.NewFakeRecorder(10), cache, nil)

		strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{
			Claim:      claim,
			SandboxSet: sbs,
			NewStatus:  newStatus,
		})
		require.NoError(t, err)
		assert.Equal(t, RequeueAfter(ClaimRetryInterval), strategy)
		assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseClaiming, newStatus.Phase)
		assert.Equal(t, int32(0), newStatus.ClaimedReplicas)
	})
}

func TestValidateClaimReservedKeys(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
		labels      map[string]string
		wantErr     string
	}{
		{
			name:        "webhook trigger annotation true allowed",
			annotations: map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "true"},
		},
		{
			name:   "webhook trigger label true allowed",
			labels: map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "TRUE"},
		},
		{
			name:        "webhook trigger annotation false rejected",
			annotations: map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "false"},
			wantErr:     agentsv1alpha1.AnnotationExternalSandboxWebhook,
		},
		{
			name:    "webhook trigger label false rejected",
			labels:  map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "false"},
			wantErr: agentsv1alpha1.AnnotationExternalSandboxWebhook,
		},
		{
			name:    "webhook trigger label empty rejected",
			labels:  map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: ""},
			wantErr: agentsv1alpha1.AnnotationExternalSandboxWebhook,
		},
		{
			name:        "unrelated tenant metadata allowed",
			annotations: map[string]string{"network.agents.alibabacloud.com/k": "v"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claim := &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "tpl",
					Annotations:  tt.annotations,
					Labels:       tt.labels,
				},
			}
			err := validateClaimReservedKeys(claim)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrInvalidClaimSpec)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestCommonControl_BuildClaimOptionsPreLockExternalWebhookMetadata(t *testing.T) {
	externalhook.RegisterMetadataValidator(nil)
	t.Cleanup(func() { externalhook.RegisterMetadataValidator(nil) })
	calls := 0
	externalhook.RegisterMetadataValidator(func(annotations, labels map[string]string) error {
		calls++
		if annotations["network.agents.alibabacloud.com/bad"] != "" || labels["network.agents.alibabacloud.com/bad"] != "" {
			return fmt.Errorf("bad gate parameters")
		}
		return nil
	})

	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)
	control := NewCommonControl(fake.NewClientBuilder().WithScheme(scheme).Build(), record.NewFakeRecorder(10), nil, nil).(*commonControl)

	tests := []struct {
		name              string
		claim             *agentsv1alpha1.SandboxClaim
		sandboxSet        *agentsv1alpha1.SandboxSet
		wantErr           bool
		wantValidatorCall bool
	}{
		{
			name: "claim-armed bad metadata rejected before lock",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "uid"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "pool",
					SkipInitRuntime: true,
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
						"network.agents.alibabacloud.com/bad":           "x",
					},
				},
			},
			sandboxSet:        &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			wantErr:           true,
			wantValidatorCall: true,
		},
		{
			name: "template-armed claim without claim trigger skips early metadata validation",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "uid"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "pool",
					SkipInitRuntime: true,
					Labels:          map[string]string{"network.agents.alibabacloud.com/bad": "x"},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSetSpec{EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "true"},
					}},
				}},
			},
			wantErr:           false,
			wantValidatorCall: false,
		},
		{
			name: "unarmed claim skips metadata validation",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "uid"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "pool",
					SkipInitRuntime: true,
					Annotations:     map[string]string{"network.agents.alibabacloud.com/bad": "x"},
				},
			},
			sandboxSet:        &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			wantValidatorCall: false,
		},
		{
			name: "claim-armed valid metadata passes",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "uid"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "pool",
					SkipInitRuntime: true,
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
						"network.agents.alibabacloud.com/ok":            "v",
					},
				},
			},
			sandboxSet:        &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			wantValidatorCall: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls = 0
			_, err := control.buildClaimOptions(context.Background(), tt.claim, tt.sandboxSet)
			if tt.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrInvalidClaimSpec)
				assert.ErrorIs(t, err, externalhook.ErrInvalidMetadata)
				assert.Contains(t, err.Error(), "bad gate parameters")
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantValidatorCall, calls > 0)
		})
	}
}

func TestCommonControl_BuildClaimOptionsTemplateRefErrorPropagates(t *testing.T) {
	externalhook.RegisterMetadataValidator(func(_, _ map[string]string) error { return nil })
	t.Cleanup(func() { externalhook.RegisterMetadataValidator(nil) })

	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)
	control := NewCommonControl(fake.NewClientBuilder().WithScheme(scheme).Build(), record.NewFakeRecorder(10), nil, nil).(*commonControl)

	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "uid"},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName: "pool",
			Annotations:  map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "true"},
		},
	}
	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"},
		Spec: agentsv1alpha1.SandboxSetSpec{
			TemplateRef: &agentsv1alpha1.SandboxTemplateRef{Name: "missing-template"},
		},
	}
	_, err := control.buildClaimOptions(context.Background(), claim, sandboxSet)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing-template")
}

func TestCommonControl_EnsureClaimClaiming_ExternalWebhookMisconfigured(t *testing.T) {
	externalhook.Register(nil)
	t.Cleanup(func() { externalhook.Register(nil) })

	const sbsName = "gate-template"
	sbsUID := types.UID("gate-sbs-uid")
	true_ := true

	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: sbsName, Namespace: "default", UID: sbsUID},
	}
	armedSandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "armed-sbx-1",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
			},
			Labels: map[string]string{agentsv1alpha1.LabelSandboxTemplate: sbsName},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: agentsv1alpha1.GroupVersion.String(),
				Kind:       "SandboxSet",
				Name:       sbsName,
				UID:        sbsUID,
				Controller: &true_,
			}},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{{
				Type:   string(agentsv1alpha1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}},
			PodInfo: agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
		},
	}
	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "armed-claim",
			Namespace: "default",
			UID:       types.UID("armed-claim-uid"),
		},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName:    sbsName,
			Replicas:        int32Ptr(1),
			SkipInitRuntime: true,
		},
	}

	cache, fakeClient, err := cachetest.NewTestCache(t, claim, sandboxSet, armedSandbox)
	require.NoError(t, err)

	fakeRecorder := record.NewFakeRecorder(10)
	control := NewCommonControl(fakeClient, fakeRecorder, cache, nil)
	newStatus := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming}

	strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{
		Claim:      claim,
		SandboxSet: sandboxSet,
		NewStatus:  newStatus,
	})
	require.NoError(t, err)
	assert.Equal(t, NoRequeue(), strategy)
	assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, newStatus.Phase)
	assert.Equal(t, int32(0), newStatus.ClaimedReplicas)
	assert.Contains(t, newStatus.Message, "external webhook")
	cond := GetClaimCondition(newStatus, string(agentsv1alpha1.SandboxClaimConditionCompleted))
	require.NotNil(t, cond)
	assert.Equal(t, "ExternalWebhookMisconfigured", cond.Reason)
	select {
	case event := <-fakeRecorder.Events:
		assert.Contains(t, event, "Warning ExternalWebhookMisconfigured")
	default:
		t.Fatal("expected ExternalWebhookMisconfigured warning event")
	}

	got := &agentsv1alpha1.Sandbox{}
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(armedSandbox), got))
	assert.NotEqual(t, agentsv1alpha1.True, got.Labels[agentsv1alpha1.LabelSandboxIsClaimed])
}

type rejectingGateApprover struct{}

func (rejectingGateApprover) Approve(context.Context, *agentsv1alpha1.Sandbox) error {
	return fmt.Errorf("%w: declined", externalhook.ErrRejected)
}

type blockingGateApprover struct{}

func (blockingGateApprover) Approve(ctx context.Context, _ *agentsv1alpha1.Sandbox) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestCommonControl_EnsureClaimClaiming_ExternalWebhookRejected(t *testing.T) {
	externalhook.Register(rejectingGateApprover{})
	t.Cleanup(func() { externalhook.Register(nil) })

	const sbsName = "reject-template"
	sbsUID := types.UID("reject-sbs-uid")
	controller := true
	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: sbsName, Namespace: "default", UID: sbsUID},
	}
	armedSandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "reject-sbx-1",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
			},
			Labels: map[string]string{agentsv1alpha1.LabelSandboxTemplate: sbsName},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: agentsv1alpha1.GroupVersion.String(),
				Kind:       "SandboxSet",
				Name:       sbsName,
				UID:        sbsUID,
				Controller: &controller,
			}},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{{
				Type:   string(agentsv1alpha1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}},
			PodInfo: agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
		},
	}
	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "reject-claim", Namespace: "default", UID: types.UID("reject-claim-uid")},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName:    sbsName,
			Replicas:        int32Ptr(1),
			SkipInitRuntime: true,
		},
	}
	poolCache, fakeClient, err := cachetest.NewTestCache(t, claim, sandboxSet, armedSandbox)
	require.NoError(t, err)
	recorder := record.NewFakeRecorder(10)
	control := NewCommonControl(fakeClient, recorder, poolCache, nil)
	status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming}

	strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: sandboxSet, NewStatus: status})
	require.NoError(t, err)
	assert.Equal(t, NoRequeue(), strategy)
	assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
	assert.Contains(t, status.Message, "declined")
	cond := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
	require.NotNil(t, cond)
	assert.Equal(t, "ExternalWebhookRejected", cond.Reason)
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, "Warning ExternalWebhookRejected")
	default:
		t.Fatal("expected ExternalWebhookRejected warning event")
	}
}

func TestCommonControl_EnsureClaimClaiming_ExternalWebhookInvalidMetadata(t *testing.T) {
	externalhook.Register(rejectingGateApprover{})
	t.Cleanup(func() { externalhook.Register(nil) })
	externalhook.RegisterMetadataValidator(func(annotations, labels map[string]string) error {
		if annotations["network.agents.alibabacloud.com/bad"] != "" {
			return fmt.Errorf("bad gate parameters")
		}
		return nil
	})
	t.Cleanup(func() { externalhook.RegisterMetadataValidator(nil) })

	const sbsName = "invalid-metadata-template"
	sbsUID := types.UID("invalid-metadata-sbs-uid")
	true_ := true
	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: sbsName, Namespace: "default", UID: sbsUID},
		Spec: agentsv1alpha1.SandboxSetSpec{EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
			Template: &corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
				agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
			}}},
		}},
	}
	armedSandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "invalid-metadata-sbx-1",
			Namespace:         "default",
			CreationTimestamp: metav1.Now(),
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
				"network.agents.alibabacloud.com/bad":           "x",
			},
			Labels: map[string]string{agentsv1alpha1.LabelSandboxTemplate: sbsName},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: agentsv1alpha1.GroupVersion.String(),
				Kind:       "SandboxSet",
				Name:       sbsName,
				UID:        sbsUID,
				Controller: &true_,
			}},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{{
				Type:   string(agentsv1alpha1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}},
			PodInfo: agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
		},
	}
	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid-metadata-claim", Namespace: "default", UID: types.UID("invalid-metadata-claim-uid")},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName:    sbsName,
			Replicas:        int32Ptr(1),
			SkipInitRuntime: true,
		},
	}
	poolCache, fakeClient, err := cachetest.NewTestCache(t, claim, sandboxSet, armedSandbox)
	require.NoError(t, err)
	recorder := record.NewFakeRecorder(10)
	control := NewCommonControl(fakeClient, recorder, poolCache, nil)
	status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming}

	strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: sandboxSet, NewStatus: status})
	require.NoError(t, err)
	assert.Equal(t, NoRequeue(), strategy)
	assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
	cond := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
	require.NotNil(t, cond)
	assert.Equal(t, "ExternalWebhookInvalidMetadata", cond.Reason)
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, "Warning ExternalWebhookInvalidMetadata")
	default:
		t.Fatal("expected ExternalWebhookInvalidMetadata warning event")
	}
}

func TestCommonControl_CheckpointClaimWebhookGuards(t *testing.T) {
	tpl := func(armed bool) *agentsv1alpha1.SandboxTemplate {
		tmpl := &agentsv1alpha1.SandboxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "baseline", Namespace: "default", UID: "template-uid"},
			Spec:       agentsv1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}}}}},
		}
		if armed {
			tmpl.Spec.Template.Annotations = map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "true"}
		}
		return tmpl
	}
	newClaim := func() *agentsv1alpha1.SandboxClaim {
		return &agentsv1alpha1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-claim", Namespace: "default", UID: "checkpoint-claim-uid"},
			Spec: agentsv1alpha1.SandboxClaimSpec{
				CheckpointName: "snapshot",
				Replicas:       ptr.To(int32(1)),
				ClaimTimeout:   &metav1.Duration{Duration: time.Minute},
			},
		}
	}
	newCheckpoint := func() *agentsv1alpha1.Checkpoint {
		return &agentsv1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Name: "snapshot", Namespace: "default"},
			Status: agentsv1alpha1.CheckpointStatus{
				Phase: agentsv1alpha1.CheckpointSucceeded, CheckpointId: "snapshot-id",
				SandboxTemplateName: "baseline", SandboxTemplateUID: "template-uid",
			},
		}
	}
	run := func(t *testing.T, claim *agentsv1alpha1.SandboxClaim, objects ...client.Object) (*commonControl, client.Client, *record.FakeRecorder) {
		t.Helper()
		cache, cli, err := cachetest.NewTestCache(t, objects...)
		require.NoError(t, err)
		t.Cleanup(func() { checkpointClaimCreateExpectations.DeleteExpectations(string(claim.UID)) })
		recorder := record.NewFakeRecorder(10)
		return NewCommonControl(cli, recorder, cache, nil).(*commonControl), cli, recorder
	}
	start := metav1.Now()

	t.Run("missing approver fails before creating a replica", func(t *testing.T) {
		externalhook.Register(nil)
		t.Cleanup(func() { externalhook.Register(nil) })
		claim := newClaim()
		control, cli, recorder := run(t, claim, newCheckpoint(), tpl(true))
		status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming, ClaimStartTime: &start}
		strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, NewStatus: status})
		require.NoError(t, err)
		assert.Equal(t, RequeueImmediately(), strategy)
		assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
		cond := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
		require.NotNil(t, cond)
		assert.Equal(t, "ExternalWebhookMisconfigured", cond.Reason)
		select {
		case event := <-recorder.Events:
			assert.Contains(t, event, "Warning ExternalWebhookMisconfigured")
		default:
			t.Fatal("expected ExternalWebhookMisconfigured event")
		}
		boxes := &agentsv1alpha1.SandboxList{}
		require.NoError(t, cli.List(t.Context(), boxes))
		assert.Empty(t, boxes.Items, "precheck must reject before creating restore replicas")
	})

	t.Run("invalid metadata fails before creating a replica", func(t *testing.T) {
		externalhook.Register(rejectingGateApprover{})
		t.Cleanup(func() { externalhook.Register(nil) })
		externalhook.RegisterMetadataValidator(func(annotations, labels map[string]string) error {
			if annotations["network.agents.alibabacloud.com/bad"] != "" {
				return fmt.Errorf("bad gate parameters")
			}
			return nil
		})
		t.Cleanup(func() { externalhook.RegisterMetadataValidator(nil) })
		claim := newClaim()
		claim.Spec.Annotations = map[string]string{"network.agents.alibabacloud.com/bad": "x"}
		control, _, recorder := run(t, claim, newCheckpoint(), tpl(true))
		status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming, ClaimStartTime: &start}
		strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, NewStatus: status})
		require.NoError(t, err)
		assert.Equal(t, RequeueImmediately(), strategy)
		assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
		cond := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
		require.NotNil(t, cond)
		assert.Equal(t, "ExternalWebhookInvalidMetadata", cond.Reason)
		select {
		case event := <-recorder.Events:
			assert.Contains(t, event, "Warning ExternalWebhookInvalidMetadata")
		default:
			t.Fatal("expected ExternalWebhookInvalidMetadata event")
		}
	})

	t.Run("template-only metadata is not rejected by the restore precheck", func(t *testing.T) {
		externalhook.Register(rejectingGateApprover{})
		t.Cleanup(func() { externalhook.Register(nil) })
		externalhook.RegisterMetadataValidator(func(annotations, labels map[string]string) error {
			if annotations["network.agents.alibabacloud.com/bad"] != "" {
				return fmt.Errorf("bad gate parameters")
			}
			return nil
		})
		t.Cleanup(func() { externalhook.RegisterMetadataValidator(nil) })
		armed := tpl(true)
		armed.Spec.Template.Annotations["network.agents.alibabacloud.com/bad"] = "x"
		armed.Spec.Template.Labels = map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "true"}
		claim := newClaim()
		control, cli, _ := run(t, claim, newCheckpoint(), armed)
		status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming, ClaimStartTime: &start}
		strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, NewStatus: status})
		require.NoError(t, err)
		assert.Equal(t, RequeueAfter(ClaimRetryInterval), strategy)
		assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseClaiming, status.Phase)
		boxes := &agentsv1alpha1.SandboxList{}
		require.NoError(t, cli.List(t.Context(), boxes))
		require.Len(t, boxes.Items, 1, "effective restore metadata must mirror the builder")
		assert.Equal(t, "true", boxes.Items[0].Labels[agentsv1alpha1.AnnotationExternalSandboxWebhook])
		assert.Equal(t, "true", boxes.Items[0].Annotations[agentsv1alpha1.AnnotationExternalSandboxWebhook])
	})

	t.Run("runtime webhook rejection completes the claim", func(t *testing.T) {
		externalhook.Register(rejectingGateApprover{})
		t.Cleanup(func() { externalhook.Register(nil) })
		claim := newClaim()
		replica := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name: "replica-0", Namespace: "default", UID: "replica-uid", CreationTimestamp: metav1.Now(),
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationOwner:                  string(claim.UID),
					agentsv1alpha1.AnnotationExternalSandboxWebhook: "true",
				},
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase:      agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
				PodInfo:    agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
			},
		}
		control, _, recorder := run(t, claim, newCheckpoint(), tpl(true), replica)
		status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming, ClaimStartTime: &start}
		strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, NewStatus: status})
		require.NoError(t, err)
		assert.Equal(t, RequeueImmediately(), strategy)
		assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
		cond := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
		require.NotNil(t, cond)
		assert.Equal(t, "ExternalWebhookRejected", cond.Reason)
		select {
		case event := <-recorder.Events:
			assert.Contains(t, event, "Warning ExternalWebhookRejected")
		default:
			t.Fatal("expected ExternalWebhookRejected event")
		}
	})
}

func TestCommonControl_EnsureClaimClaiming_ClaimTimeoutBoundsWebhookWait(t *testing.T) {
	externalhook.Register(blockingGateApprover{})
	t.Cleanup(func() { externalhook.Register(nil) })

	sbs := &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "gate-template", Namespace: "default", UID: "gate-sbs-uid"}}
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name: "armed-sbx", Namespace: "default", CreationTimestamp: metav1.Now(),
			Annotations:     map[string]string{agentsv1alpha1.AnnotationExternalSandboxWebhook: "true"},
			Labels:          map[string]string{agentsv1alpha1.LabelSandboxTemplate: sbs.Name},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sbs, agentsv1alpha1.SandboxSetControllerKind)},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase:      agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
			PodInfo:    agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
		},
	}
	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "timeout-claim", Namespace: "default", UID: "timeout-claim-uid"},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName: sbs.Name,
			Replicas:     ptr.To(int32(1)),
			ClaimTimeout: &metav1.Duration{Duration: 80 * time.Millisecond},
		},
	}
	cache, cli, err := cachetest.NewTestCache(t, sbs, sbx)
	require.NoError(t, err)
	control := NewCommonControl(cli, record.NewFakeRecorder(10), cache, nil)
	start := metav1.Now()
	status := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming, ClaimStartTime: &start}

	started := time.Now()
	strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: sbs, NewStatus: status})
	elapsed := time.Since(started)
	require.NoError(t, err)
	assert.Equal(t, RequeueImmediately(), strategy)
	assert.Less(t, elapsed, time.Second, "claim timeout must bound the synchronous webhook wait")
	assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
	cond := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionTimedOut))
	require.NotNil(t, cond)
	assert.Equal(t, "ClaimTimeoutReached", cond.Reason)
}

func TestCommonControl_EnsureClaimClaiming_ClaimTimeoutContract(t *testing.T) {
	newControl := func(t *testing.T, claim *agentsv1alpha1.SandboxClaim) (*commonControl, *agentsv1alpha1.SandboxSet) {
		t.Helper()
		sbs := &agentsv1alpha1.SandboxSet{
			ObjectMeta: metav1.ObjectMeta{Name: "timeout-contract-template", Namespace: "default", UID: types.UID("timeout-contract-sbs-uid")},
		}
		cacheProvider, cli, err := cachetest.NewTestCache(t, claim, sbs)
		require.NoError(t, err)
		return NewCommonControl(cli, record.NewFakeRecorder(10), cacheProvider, nil).(*commonControl), sbs
	}
	start := metav1.NewTime(time.Now().Add(-2 * time.Minute))
	newStatus := func() *agentsv1alpha1.SandboxClaimStatus {
		return &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming, ClaimStartTime: &start}
	}

	t.Run("nil ClaimTimeout keeps waiting for pool stock", func(t *testing.T) {
		claim := &agentsv1alpha1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "nil-timeout-claim", Namespace: "default", UID: types.UID("nil-timeout-claim-uid")},
			Spec: agentsv1alpha1.SandboxClaimSpec{
				TemplateName:    "timeout-contract-template",
				Replicas:        ptr.To(int32(1)),
				CreateOnNoStock: false,
				SkipInitRuntime: true,
			},
		}
		control, sbs := newControl(t, claim)
		status := newStatus()
		strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: sbs, NewStatus: status})
		require.NoError(t, err)
		assert.Equal(t, RequeueAfter(ClaimRetryInterval), strategy)
		assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseClaiming, status.Phase)
		assert.Equal(t, int32(0), status.ClaimedReplicas)
		assert.Nil(t, GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionTimedOut)))
	})

	t.Run("expired explicit timeout does not mask invalid claim spec", func(t *testing.T) {
		claim := &agentsv1alpha1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "invalid-after-timeout-claim", Namespace: "default", UID: types.UID("invalid-after-timeout-claim-uid")},
			Spec: agentsv1alpha1.SandboxClaimSpec{
				TemplateName: "timeout-contract-template",
				Replicas:     ptr.To(int32(1)),
				ClaimTimeout: &metav1.Duration{Duration: time.Minute},
				Labels:       map[string]string{agentsv1alpha1.LabelSandboxID: "spoofed-id"},
			},
		}
		control, sbs := newControl(t, claim)
		status := newStatus()
		strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: sbs, NewStatus: status})
		require.NoError(t, err)
		assert.Equal(t, NoRequeue(), strategy)
		assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, status.Phase)
		cond := GetClaimCondition(status, string(agentsv1alpha1.SandboxClaimConditionCompleted))
		require.NotNil(t, cond)
		assert.Equal(t, "InvalidClaimSpec", cond.Reason)
	})
}

func TestCommonControl_EnsureClaimClaiming_ProbePoolReuse(t *testing.T) {
	makeSandbox := func(nodeName string) *agentsv1alpha1.Sandbox {
		true_ := true
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "probe-gate-sandbox",
				Namespace:         "default",
				CreationTimestamp: metav1.Now(),
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: agentsv1alpha1.GroupVersion.String(),
					Kind:       "SandboxSet",
					Name:       "probe-gate-template",
					UID:        types.UID("probe-gate-sbs-uid"),
					Controller: &true_,
				}},
				Labels: map[string]string{agentsv1alpha1.LabelSandboxTemplate: "probe-gate-template"},
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				}},
				PodInfo:  agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
				NodeName: nodeName,
			},
		}
	}
	makeClaim := func(withProbes bool) *agentsv1alpha1.SandboxClaim {
		claim := &agentsv1alpha1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "probe-gate-claim", Namespace: "default", UID: types.UID("probe-gate-claim-uid")},
			Spec: agentsv1alpha1.SandboxClaimSpec{
				TemplateName:    "probe-gate-template",
				Replicas:        int32Ptr(1),
				SkipInitRuntime: true,
				CreateOnNoStock: false,
			},
		}
		if withProbes {
			claim.Spec.Probes = []agentsv1alpha1.Probe{{
				Name:  "Active",
				Probe: corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}},
			}}
		}
		return claim
	}
	setExecutionGates := func(t *testing.T, autoPause, kruise bool) {
		t.Helper()
		const autoPauseGate = string(features.AutoPauseControllerGate)
		const kruiseGate = string(features.KruiseIntegrationGate)
		original := map[string]bool{
			autoPauseGate: utilfeature.DefaultFeatureGate.Enabled(features.AutoPauseControllerGate),
			kruiseGate:    utilfeature.DefaultFeatureGate.Enabled(features.KruiseIntegrationGate),
		}
		require.NoError(t, utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
			autoPauseGate: autoPause,
			kruiseGate:    kruise,
		}))
		t.Cleanup(func() {
			require.NoError(t, utilfeature.DefaultMutableFeatureGate.SetFromMap(original))
		})
	}

	tests := []struct {
		name        string
		autoPause   bool
		kruise      bool
		withProbes  bool
		withSandbox bool
		virtualNode bool
		wantRetry   bool
	}{
		{
			name:       "execution gates off keeps probe claim retryable when no stock exists",
			withProbes: true,
			wantRetry:  true,
			// A disabled create-on-no-stock setting makes this distinguish a
			// retryable no-progress claim from terminal feature-gate rejection.
		},
		{
			name:        "execution gates on overlays probes onto a warm real-node sandbox",
			autoPause:   true,
			kruise:      true,
			withProbes:  true,
			withSandbox: true,
		},
		{
			name:        "plain claim still reuses a virtual-kubelet sandbox when execution gates are off",
			withSandbox: true,
			virtualNode: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setExecutionGates(t, tt.autoPause, tt.kruise)
			sbs := &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "probe-gate-template", Namespace: "default", UID: types.UID("probe-gate-sbs-uid")},
			}
			claim := makeClaim(tt.withProbes)
			objects := []client.Object{claim, sbs}
			var sbx *agentsv1alpha1.Sandbox
			if tt.withSandbox {
				nodeName := "real-node"
				labels := map[string]string{}
				if tt.virtualNode {
					nodeName = "virtual-node"
					labels["type"] = "virtual-kubelet"
				}
				objects = append(objects, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: labels}})
				sbx = makeSandbox(nodeName)
				objects = append(objects, sbx)
			}
			cache, fakeClient, err := cachetest.NewTestCache(t, objects...)
			require.NoError(t, err)

			newStatus := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming}
			control := NewCommonControl(fakeClient, record.NewFakeRecorder(10), cache, nil)
			strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{Claim: claim, SandboxSet: sbs, NewStatus: newStatus})
			require.NoError(t, err)
			if tt.wantRetry {
				assert.Equal(t, RequeueAfter(ClaimRetryInterval), strategy)
				assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseClaiming, newStatus.Phase)
				assert.Equal(t, int32(0), newStatus.ClaimedReplicas)
				return
			}
			assert.Equal(t, RequeueImmediately(), strategy)
			assert.Equal(t, int32(1), newStatus.ClaimedReplicas)
			got := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(sbx), got))
			assert.Equal(t, agentsv1alpha1.True, got.Labels[agentsv1alpha1.LabelSandboxIsClaimed])
			if tt.withProbes {
				require.Len(t, got.Spec.Probes, 1)
				assert.Equal(t, "Active", got.Spec.Probes[0].Name)
			}
		})
	}
}

func TestCommonControl_EnsureClaimClaiming_ResizeIncompatibleSandboxRetries(t *testing.T) {
	claim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-claim-resize-downscale",
			Namespace: "default",
			UID:       types.UID("test-uid-resize-downscale"),
		},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName: "test-template",
			Replicas:     int32Ptr(1),
			InplaceUpdate: &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{
				Resources: &agentsv1alpha1.SandboxClaimInplaceUpdateResourcesOptions{
					Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
				},
			},
		},
	}
	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-template", Namespace: "default"},
	}
	provider, fakeClient, err := cachetest.NewTestCache(t)
	require.NoError(t, err)

	// The only warm sandbox runs 256Mi, so a 128Mi claim is a downscale: every
	// candidate is incompatible and the claim must keep retrying.
	warm := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "warm-sbx",
			Namespace:         "default",
			Labels:            map[string]string{agentsv1alpha1.LabelSandboxTemplate: "test-template"},
			Annotations:       map[string]string{},
			CreationTimestamp: metav1.Now(),
			OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(sandboxSet, agentsv1alpha1.SandboxSetControllerKind)},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name: "main",
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
							},
						}},
					},
				},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase:      agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}},
			PodInfo:    agentsv1alpha1.PodInfo{PodIP: "1.2.3.4"},
		},
	}
	require.NoError(t, fakeClient.Create(t.Context(), warm))
	require.NoError(t, fakeClient.Status().Update(t.Context(), warm))
	require.Eventually(t, func() bool {
		objs, err := provider.ListSandboxesInPool(t.Context(), cache.ListSandboxesInPoolOptions{Pool: "test-template"})
		return err == nil && len(objs) == 1
	}, 200*time.Millisecond, 5*time.Millisecond)

	newStatus := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming}
	control := NewCommonControl(fakeClient, record.NewFakeRecorder(10), provider, nil)

	strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{
		Claim:      claim,
		SandboxSet: sandboxSet,
		NewStatus:  newStatus,
	})
	require.NoError(t, err)
	assert.Equal(t, RequeueAfter(ClaimRetryInterval), strategy)
	assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseClaiming, newStatus.Phase)
	assert.Equal(t, int32(0), newStatus.ClaimedReplicas)
	// The sandbox must stay in the pool, untouched by the failed attempt.
	got := &agentsv1alpha1.Sandbox{}
	require.NoError(t, fakeClient.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "warm-sbx"}, got))
	assert.Empty(t, got.Annotations[agentsv1alpha1.AnnotationOwner])
}

func TestCommonControl_EnsureClaimClaiming_InvalidInplaceUpdateResourcesFailsFast(t *testing.T) {
	sandboxSet := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Name: "test-template", Namespace: "default"},
	}

	tests := []struct {
		name      string
		requests  corev1.ResourceList
		limits    corev1.ResourceList
		expectMsg string
	}{
		{
			name:      "cpu request exceeding limit",
			requests:  corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")},
			limits:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
			expectMsg: "must not exceed limit",
		},
		{
			name:      "unsupported resource",
			requests:  corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			expectMsg: "not supported for in-place resize",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache, fakeClient, err := cachetest.NewTestCache(t)
			require.NoError(t, err)

			claim := &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-invalid-resize",
					Namespace: "default",
					UID:       types.UID("test-uid-invalid-resize"),
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Replicas:     int32Ptr(1),
					InplaceUpdate: &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{
						Resources: &agentsv1alpha1.SandboxClaimInplaceUpdateResourcesOptions{
							Requests: tt.requests,
							Limits:   tt.limits,
						},
					},
				},
			}
			newStatus := &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming}
			control := NewCommonControl(fakeClient, record.NewFakeRecorder(10), cache, nil)

			strategy, err := control.EnsureClaimClaiming(t.Context(), ClaimArgs{
				Claim:      claim,
				SandboxSet: sandboxSet,
				NewStatus:  newStatus,
			})
			require.NoError(t, err)
			assert.Equal(t, NoRequeue(), strategy)
			assert.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, newStatus.Phase)
			assert.Equal(t, int32(0), newStatus.ClaimedReplicas)
			assert.Contains(t, newStatus.Message, tt.expectMsg)
			cond := GetClaimCondition(newStatus, string(agentsv1alpha1.SandboxClaimConditionCompleted))
			require.NotNil(t, cond)
			assert.Equal(t, "InvalidInplaceUpdateResources", cond.Reason)
		})
	}
}

func TestCommonControl_EnsureClaimCompleted(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()
	pastTime := metav1.NewTime(now.Add(-10 * time.Second))
	futureTime := metav1.NewTime(now.Add(-1 * time.Second))
	checkpointClaim := func(ttl *metav1.Duration, reserve bool) *agentsv1alpha1.SandboxClaim {
		return &agentsv1alpha1.SandboxClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-claim", Namespace: "default", UID: "checkpoint-claim-uid"},
			Spec: agentsv1alpha1.SandboxClaimSpec{
				CheckpointName: "snapshot", Replicas: ptr.To(int32(2)), ClaimTimeout: &metav1.Duration{Duration: time.Second},
				TTLAfterCompleted: ttl, ReserveFailedSandbox: reserve,
			},
		}
	}

	tests := []struct {
		name               string
		claim              *agentsv1alpha1.SandboxClaim
		newStatus          *agentsv1alpha1.SandboxClaimStatus
		expectedStrategy   RequeueStrategy
		expectError        bool
		expectDeleted      bool
		expectedRequeueMin time.Duration // minimum expected requeue time (for TTL not yet expired)
		checkpoint         bool
		cleanupFailure     string
		expectUndelivered  bool
		expectReserved     bool
		pendingCreate      bool
		creationWait       time.Duration
		creationLost       bool
		restoreFailure     bool
	}{
		{
			name: "no TTL configured - should not requeue",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					// No TTLAfterCompleted
				},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase:          agentsv1alpha1.SandboxClaimPhaseCompleted,
				CompletionTime: &now,
			},
			expectedStrategy: NoRequeue(),
			expectError:      false,
			expectDeleted:    false,
		},
		{
			name: "TTL configured but no completion time - should not requeue",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:      "test-template",
					TTLAfterCompleted: &metav1.Duration{Duration: 5 * time.Second},
				},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase: agentsv1alpha1.SandboxClaimPhaseCompleted,
				// No CompletionTime
			},
			expectedStrategy: NoRequeue(),
			expectError:      false,
			expectDeleted:    false,
		},
		{
			name: "TTL expired - should delete claim",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:      "test-template",
					TTLAfterCompleted: &metav1.Duration{Duration: 5 * time.Second},
				},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase:          agentsv1alpha1.SandboxClaimPhaseCompleted,
				CompletionTime: &pastTime, // 10 seconds ago, TTL is 5 seconds
			},
			expectedStrategy: NoRequeue(),
			expectError:      false,
			expectDeleted:    true,
		},
		{
			name: "TTL not yet expired - should requeue after remaining time",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:      "test-template",
					TTLAfterCompleted: &metav1.Duration{Duration: 10 * time.Second},
				},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase:          agentsv1alpha1.SandboxClaimPhaseCompleted,
				CompletionTime: &futureTime, // 1 second ago, TTL is 10 seconds, should requeue after ~9s
			},
			expectedStrategy:   RequeueAfter(9 * time.Second), // placeholder, will check range
			expectError:        false,
			expectDeleted:      false,
			expectedRequeueMin: 8 * time.Second, // allow some tolerance
		},
		{
			name: "TTL is negative - should never delete",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:      "test-template",
					TTLAfterCompleted: &metav1.Duration{Duration: -1 * time.Second}, // negative means never delete
				},
			},
			newStatus: &agentsv1alpha1.SandboxClaimStatus{
				Phase:          agentsv1alpha1.SandboxClaimPhaseCompleted,
				CompletionTime: &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}, // completed 10 min ago
			},
			expectedStrategy: NoRequeue(),
			expectError:      false,
			expectDeleted:    false,
		},
		{
			name:  "checkpoint timeout cleans undelivered replica without TTL",
			claim: checkpointClaim(nil, false), checkpoint: true,
		},
		{
			name:  "checkpoint restore failure cleans undelivered replica",
			claim: checkpointClaim(nil, false), checkpoint: true, restoreFailure: true,
		},
		{
			name:  "checkpoint cleanup precedes expired Claim TTL",
			claim: checkpointClaim(&metav1.Duration{}, false), checkpoint: true, expectDeleted: true,
		},
		{
			name:  "checkpoint cleanup does not depend on negative Claim TTL",
			claim: checkpointClaim(&metav1.Duration{Duration: -time.Second}, false), checkpoint: true,
		},
		{
			name:  "checkpoint failure retention preserves undelivered replica",
			claim: checkpointClaim(&metav1.Duration{}, true), checkpoint: true, expectDeleted: true,
			expectUndelivered: true, expectReserved: true,
		},
		{
			name:  "checkpoint delete failure keeps Claim for retry",
			claim: checkpointClaim(&metav1.Duration{}, false), checkpoint: true,
			cleanupFailure: "delete", expectError: true, expectUndelivered: true,
		},
		{
			name:  "checkpoint list failure keeps Claim for retry",
			claim: checkpointClaim(&metav1.Duration{}, false), checkpoint: true,
			cleanupFailure: "list", expectError: true, expectUndelivered: true,
		},
		{
			name:  "checkpoint retention patch failure keeps Claim for retry",
			claim: checkpointClaim(&metav1.Duration{}, true), checkpoint: true,
			cleanupFailure: "patch", expectError: true, expectUndelivered: true,
		},
		{
			name:  "checkpoint delivery racing cleanup is protected by resourceVersion",
			claim: checkpointClaim(&metav1.Duration{}, false), checkpoint: true,
			cleanupFailure: "delivery", expectError: true, expectUndelivered: true,
		},
		{
			name:  "checkpoint cleanup tolerates an already deleted replica",
			claim: checkpointClaim(&metav1.Duration{}, false), checkpoint: true,
			cleanupFailure: "not-found", expectDeleted: true,
		},
		{
			name:  "checkpoint cleanup waits for an unobserved creation before TTL",
			claim: checkpointClaim(&metav1.Duration{}, false), checkpoint: true,
			pendingCreate: true, expectedStrategy: RequeueAfter(ClaimRetryInterval),
		},
		{
			name:  "checkpoint cleanup keeps expectations just before five minutes",
			claim: checkpointClaim(&metav1.Duration{}, false), checkpoint: true,
			pendingCreate: true, creationWait: 5*time.Minute - time.Nanosecond,
			expectedStrategy: RequeueAfter(ClaimRetryInterval),
		},
		{
			name:  "checkpoint cleanup clears lost creation expectations at five minutes",
			claim: checkpointClaim(&metav1.Duration{}, false), checkpoint: true,
			pendingCreate: true, creationWait: 5 * time.Minute, creationLost: true,
			expectedStrategy: RequeueAfter(ClaimRetryInterval),
		},
		{
			name:  "checkpoint cleanup clears expectations after five minutes and cleans a late replica",
			claim: checkpointClaim(&metav1.Duration{}, false), checkpoint: true,
			pendingCreate: true, creationWait: 5*time.Minute + time.Nanosecond,
			expectedStrategy: RequeueAfter(ClaimRetryInterval),
		},
	}

	for _, tt := range tests {
		run := func(t *testing.T) {
			objects := []client.Object{tt.claim}
			var replicas []*agentsv1alpha1.Sandbox
			if tt.checkpoint {
				if tt.restoreFailure {
					tt.claim.Spec.ClaimTimeout = nil
				}
				claimStartTime := metav1.NewTime(time.Now().Add(-10 * time.Second))
				tt.newStatus = &agentsv1alpha1.SandboxClaimStatus{Phase: agentsv1alpha1.SandboxClaimPhaseClaiming, ClaimStartTime: &claimStartTime}
				for _, name := range []string{"delivered", "undelivered", "other-claim", "other-namespace", "pool-replica"} {
					box := &agentsv1alpha1.Sandbox{
						ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: tt.claim.Namespace, UID: types.UID(name),
							Labels:      map[string]string{agentsv1alpha1.LabelSandboxClaimName: tt.claim.Name, agentsv1alpha1.LabelSandboxClaimMethod: agentsv1alpha1.ClaimMethodCheckpoint},
							Annotations: map[string]string{agentsv1alpha1.AnnotationOwner: string(tt.claim.UID)}},
						Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxPending},
					}
					switch name {
					case "delivered":
						box.Annotations[agentsv1alpha1.AnnotationClaimTime] = now.Format(time.RFC3339)
						box.Status.Phase = agentsv1alpha1.SandboxRunning
						box.Status.Conditions = []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}
					case "undelivered":
						if tt.restoreFailure {
							box.Status.Phase = agentsv1alpha1.SandboxFailed
						}
						if tt.claim.Spec.ReserveFailedSandbox {
							deadline := metav1.NewTime(now.Add(time.Hour).Truncate(time.Second))
							box.Spec.ShutdownTime = &deadline
						}
					case "other-claim":
						box.Annotations[agentsv1alpha1.AnnotationOwner] = "previous-claim-uid"
					case "other-namespace":
						box.Namespace = "other"
					case "pool-replica":
						box.Labels[agentsv1alpha1.LabelSandboxClaimMethod] = agentsv1alpha1.ClaimMethodColdStart
					}
					replicas = append(replicas, box)
					if name != "undelivered" || !tt.pendingCreate {
						objects = append(objects, box)
					}
				}
			}
			cleanupStarted, failureInjected := false, false
			var deletes []string
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithIndex(&agentsv1alpha1.Sandbox{}, cache.IndexUser, func(obj client.Object) []string {
					return []string{obj.GetAnnotations()[agentsv1alpha1.AnnotationOwner]}
				}).
				WithStatusSubresource(&agentsv1alpha1.SandboxClaim{}, &agentsv1alpha1.Sandbox{}).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, cli client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if cleanupStarted && tt.cleanupFailure == "list" && !failureInjected {
							failureInjected = true
							return apierrors.NewForbidden(agentsv1alpha1.Resource("sandboxes"), "", fmt.Errorf("list denied"))
						}
						return cli.List(ctx, list, opts...)
					},
					Patch: func(ctx context.Context, cli client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if cleanupStarted && tt.cleanupFailure == "patch" && !failureInjected {
							failureInjected = true
							return apierrors.NewForbidden(agentsv1alpha1.Resource("sandboxes"), obj.GetName(), fmt.Errorf("patch denied"))
						}
						return cli.Patch(ctx, obj, patch, opts...)
					},
					Delete: func(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deletes = append(deletes, obj.GetName())
						if obj.GetName() == "undelivered" {
							options := (&client.DeleteOptions{}).ApplyOptions(opts)
							require.NotNil(t, options.Preconditions)
							assert.Equal(t, ptr.To(obj.GetUID()), options.Preconditions.UID)
							assert.Equal(t, ptr.To(obj.GetResourceVersion()), options.Preconditions.ResourceVersion)
							if !failureInjected {
								switch tt.cleanupFailure {
								case "delete":
									failureInjected = true
									return apierrors.NewForbidden(agentsv1alpha1.Resource("sandboxes"), obj.GetName(), fmt.Errorf("delete denied"))
								case "delivery":
									failureInjected = true
									latest := &agentsv1alpha1.Sandbox{}
									require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(obj), latest))
									latest.Annotations[agentsv1alpha1.AnnotationClaimTime] = now.Format(time.RFC3339)
									require.NoError(t, cli.Update(ctx, latest))
								case "not-found":
									failureInjected = true
									require.NoError(t, cli.Delete(ctx, obj))
								}
							}
						}
						return cli.Delete(ctx, obj, opts...)
					},
				}).Build()

			fakeRecorder := record.NewFakeRecorder(10)

			control := NewCommonControl(fakeClient, fakeRecorder, nil, nil)

			args := ClaimArgs{
				Claim:     tt.claim,
				NewStatus: tt.newStatus,
			}

			ctx := t.Context()
			if tt.checkpoint {
				t.Cleanup(func() { checkpointClaimCreateExpectations.DeleteExpectations(string(tt.claim.UID)) })
				if tt.pendingCreate {
					checkpointClaimCreateExpectations.ExpectScale(string(tt.claim.UID), expectations.Create, "undelivered")
				}
				_, err := control.EnsureClaimClaiming(ctx, args)
				require.NoError(t, err)
				require.Equal(t, agentsv1alpha1.SandboxClaimPhaseCompleted, args.NewStatus.Phase)
				require.Equal(t, int32(1), args.NewStatus.ClaimedReplicas)
				cleanupStarted = true
			}
			if tt.creationWait > 0 {
				satisfied, _, _ := checkpointClaimCreateExpectations.SatisfiedExpectations(string(tt.claim.UID))
				require.False(t, satisfied)
				time.Sleep(tt.creationWait)
			}
			strategy, err := control.EnsureClaimCompleted(ctx, args)

			// Check error
			if tt.expectError {
				assert.Error(t, err, "Expected error but got nil")
			} else {
				assert.NoError(t, err, "Unexpected error")
			}

			// Check if claim was deleted
			if tt.expectDeleted {
				deletedClaim := &agentsv1alpha1.SandboxClaim{}
				err := fakeClient.Get(ctx, client.ObjectKeyFromObject(tt.claim), deletedClaim)
				assert.Error(t, err, "Expected claim to be deleted, but it still exists")
				// For TTL deletion, strategy should be NoRequeue
				assert.False(t, strategy.Immediate, "Expected NoRequeue after deletion")
				assert.Equal(t, time.Duration(0), strategy.After, "Expected NoRequeue after deletion")
			} else {
				// Claim should still exist
				existingClaim := &agentsv1alpha1.SandboxClaim{}
				err := fakeClient.Get(ctx, client.ObjectKeyFromObject(tt.claim), existingClaim)
				assert.NoError(t, err, "Expected claim to still exist")
			}

			if tt.checkpoint {
				for _, box := range replicas {
					actual := &agentsv1alpha1.Sandbox{}
					err := fakeClient.Get(ctx, client.ObjectKeyFromObject(box), actual)
					if box.Name == "undelivered" && !tt.expectUndelivered {
						assert.True(t, apierrors.IsNotFound(err), "undelivered replica must not be left running: %v", err)
					} else {
						require.NoError(t, err, "unrelated or delivered replica must be preserved")
						assert.Equal(t, box.Spec.ShutdownTime, actual.Spec.ShutdownTime)
						if box.Name == "undelivered" {
							assert.Equal(t, tt.expectReserved, actual.Labels[agentsv1alpha1.LabelSandboxReservedFailed] == agentsv1alpha1.True)
						}
					}
				}
				if tt.expectDeleted && !tt.claim.Spec.ReserveFailedSandbox {
					assert.Equal(t, []string{"undelivered", tt.claim.Name}, deletes, "replica cleanup must precede Claim TTL")
				}
				if tt.pendingCreate {
					assert.Equal(t, tt.expectedStrategy, strategy)
					satisfied, _, _ := checkpointClaimCreateExpectations.SatisfiedExpectations(string(tt.claim.UID))
					assert.Equal(t, tt.creationWait >= 5*time.Minute, satisfied, "only timed-out expectations may be cleared")
					if !tt.creationLost {
						require.NoError(t, fakeClient.Create(ctx, replicas[1]))
					}
				}
				if tt.expectError || tt.pendingCreate {
					_, err = control.EnsureClaimCompleted(ctx, args)
					require.NoError(t, err, "cleanup must succeed on retry")
					assert.True(t, apierrors.IsNotFound(fakeClient.Get(ctx, client.ObjectKeyFromObject(tt.claim), &agentsv1alpha1.SandboxClaim{})))
					assert.Empty(t, checkpointClaimCreateExpectations.GetExpectations(string(tt.claim.UID)))
					if tt.creationLost {
						assert.Equal(t, []string{tt.claim.Name}, deletes, "lost creations must not block Claim TTL")
					}
					remaining := &agentsv1alpha1.Sandbox{}
					err = fakeClient.Get(ctx, client.ObjectKeyFromObject(replicas[1]), remaining)
					if tt.cleanupFailure == "delivery" || tt.claim.Spec.ReserveFailedSandbox {
						require.NoError(t, err)
					} else {
						assert.True(t, apierrors.IsNotFound(err))
					}
				}
			}

			// Check requeue strategy for "TTL not yet expired" case
			if tt.name == "TTL not yet expired - should requeue after remaining time" {
				assert.False(t, strategy.Immediate, "Expected delayed requeue, got immediate requeue")
				assert.GreaterOrEqual(t, strategy.After, tt.expectedRequeueMin, "Requeue After too short")
				assert.LessOrEqual(t, strategy.After, 10*time.Second, "Requeue After too long")
			}
		}
		t.Run(tt.name, func(t *testing.T) {
			if tt.creationWait > 0 {
				synctest.Test(t, run)
			} else {
				run(t)
			}
		})
	}
}

func TestCommonControl_buildClaimOptions(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		Build()

	fakeRecorder := record.NewFakeRecorder(10)

	ctx := context.Background()
	shutdownTime := metav1.Now()
	pauseTime := metav1.NewTime(shutdownTime.Time.Add(time.Hour))
	oldDeadline := metav1.NewTime(shutdownTime.Time.Add(-time.Hour))
	timeoutDuration := metav1.Duration{Duration: 3 * time.Minute}
	idlePolicy := &agentsv1alpha1.AutoPausePolicy{
		Pause: &agentsv1alpha1.PausePolicy{
			WhenProbedIdleState: &agentsv1alpha1.ProbedIdleStateRule{
				Probe:             "Active",
				MessageRegex:      "^inactive$",
				ThresholdDuration: &metav1.Duration{Duration: time.Minute},
			},
		},
	}
	wakePolicy := &agentsv1alpha1.AutoPausePolicy{
		Resume: &agentsv1alpha1.ResumePolicy{
			OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{},
		},
	}
	activeProbe := agentsv1alpha1.Probe{
		Name: "Active",
		Probe: corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: []string{"true"}},
			},
		},
	}
	extraProbe := agentsv1alpha1.Probe{
		Name: "Extra",
		Probe: corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: []string{"true"}},
			},
		},
	}
	maxPoolProbes := make([]agentsv1alpha1.Probe, 0, autopause.MaxSandboxProbes)
	for i := range autopause.MaxSandboxProbes {
		maxPoolProbes = append(maxPoolProbes, agentsv1alpha1.Probe{Name: fmt.Sprintf("pool-%d", i)})
	}
	probePolicyClaim := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "test-uid-probes"},
		Spec: agentsv1alpha1.SandboxClaimSpec{
			TemplateName:    "pool",
			AutoPausePolicy: idlePolicy,
			Probes:          []agentsv1alpha1.Probe{activeProbe},
		},
	}

	tests := []struct {
		name                    string
		claim                   *agentsv1alpha1.SandboxClaim
		sandboxSet              *agentsv1alpha1.SandboxSet
		initObjs                []client.Object
		expectError             bool
		expectErrorContains     string
		autoPauseControllerGate bool
		kruiseIntegrationGate   bool
		// runtimeTLSBundle is the bundle handed to NewCommonControl; nil keeps
		// the control on the legacy plaintext runtime paths.
		runtimeTLSBundle *runtimeclient.TLSBundle
		validate         func(t *testing.T, opts claimengine.Options)
	}{
		{
			name: "basic claim without optional fields",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid-123",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Equal(t, "test-uid-123", opts.User, "User mismatch")
				assert.Equal(t, "test-template", opts.Template, "Template mismatch")
				require.NotNil(t, opts.Modifier, "Modifier should not be nil")
				assert.Nil(t, opts.InplaceUpdate, "InplaceUpdate should be nil when not specified")

				// Test modifier by applying it to a mock sandbox
				mockSandbox := &claimengine.Sandbox{
					Sandbox: &agentsv1alpha1.Sandbox{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-sandbox",
							Namespace: "default",
							Labels: map[string]string{
								"existing-label": "existing-value",
							},
						},
					},
				}
				require.NoError(t, opts.Modifier(mockSandbox))

				// Verify modifier set the claim name label correctly
				assert.Equal(t, "test-claim", mockSandbox.Labels[agentsv1alpha1.LabelSandboxClaimName], "LabelSandboxClaimName mismatch")
				assert.Equal(t, "existing-value", mockSandbox.Labels["existing-label"], "existing-label should be preserved")
			},
		},
		{
			name: "claim with labels and annotations",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid-456",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Labels: map[string]string{
						"env":  "test",
						"team": "platform",
					},
					Annotations: map[string]string{
						"description":                               "test annotation",
						agentsv1alpha1.AnnotationStorageAuth:        "storage-scope",
						agentsv1alpha1.AnnotationTokenRefreshStatus: "token-status",
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Equal(t, "test-uid-456", opts.User, "User mismatch")
				require.NotNil(t, opts.Modifier, "Modifier should not be nil")

				// Test modifier by applying it to a mock sandbox
				mockSandbox := &claimengine.Sandbox{
					Sandbox: &agentsv1alpha1.Sandbox{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-sandbox",
							Namespace: "default",
							Labels: map[string]string{
								"existing-label": "existing-value",
							},
						},
						Spec: agentsv1alpha1.SandboxSpec{
							EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
								Template: &corev1.PodTemplateSpec{},
							},
						},
					},
				}
				require.NoError(t, opts.Modifier(mockSandbox))

				// Verify modifier set labels and annotations correctly
				assert.Equal(t, "test-claim", mockSandbox.Labels[agentsv1alpha1.LabelSandboxClaimName], "LabelSandboxClaimName mismatch")
				assert.Equal(t, "test", mockSandbox.Labels["env"], "env label mismatch")
				assert.Equal(t, "platform", mockSandbox.Labels["team"], "team label mismatch")
				assert.Equal(t, "existing-value", mockSandbox.Labels["existing-label"], "existing-label should be preserved")
				assert.Equal(t, "test annotation", mockSandbox.Annotations["description"], "description annotation mismatch")
				assert.Equal(t, "storage-scope", mockSandbox.Annotations[agentsv1alpha1.AnnotationStorageAuth])
				assert.Equal(t, "token-status", mockSandbox.Annotations[agentsv1alpha1.AnnotationTokenRefreshStatus])
				assert.Equal(t, "test annotation", mockSandbox.GetPodAnnotations()["description"])
				assert.NotContains(t, mockSandbox.GetPodAnnotations(), agentsv1alpha1.AnnotationStorageAuth)
				assert.NotContains(t, mockSandbox.GetPodAnnotations(), agentsv1alpha1.AnnotationTokenRefreshStatus)
			},
		},
		{
			name: "claim with shutdownTime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid-789",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					ShutdownTime: &shutdownTime,
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Equal(t, "test-uid-789", opts.User, "User mismatch")
				require.NotNil(t, opts.Modifier, "Modifier should not be nil")

				// Test modifier by applying it to a mock sandbox
				mockSandbox := &claimengine.Sandbox{
					Sandbox: &agentsv1alpha1.Sandbox{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-sandbox",
							Namespace: "default",
						},
						Spec: agentsv1alpha1.SandboxSpec{PauseTime: oldDeadline.DeepCopy(), ShutdownTime: oldDeadline.DeepCopy()},
					},
				}
				require.NoError(t, opts.Modifier(mockSandbox))

				// Verify modifier set the claim name label and shutdown annotation
				assert.Equal(t, "test-claim", mockSandbox.Labels[agentsv1alpha1.LabelSandboxClaimName], "LabelSandboxClaimName mismatch")
				expectedShutdownTime := shutdownTime.Time.Round(0).Truncate(time.Second).UTC()
				assert.Equal(t, expectedShutdownTime, mockSandbox.Spec.ShutdownTime.Time, "ShutdownTime mismatch")
				assert.Nil(t, mockSandbox.Spec.PauseTime)
			},
		},
		{
			name: "nil pause overlay preserves pool policy and both deadlines",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid-inherit",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-template", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Probes:          []agentsv1alpha1.Probe{activeProbe},
					AutoPausePolicy: idlePolicy,
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Nil(t, opts.AutoPausePolicy, "nil claim overlay must not replace the pool policy")
				mockSandbox := &claimengine.Sandbox{
					Sandbox: &agentsv1alpha1.Sandbox{
						Spec: agentsv1alpha1.SandboxSpec{
							AutoPausePolicy: idlePolicy.DeepCopy(),
							PauseTime:       oldDeadline.DeepCopy(),
							ShutdownTime:    oldDeadline.DeepCopy(),
						},
					},
				}
				require.NoError(t, opts.Modifier(mockSandbox))
				assert.Equal(t, idlePolicy, mockSandbox.Spec.AutoPausePolicy)
				assert.Equal(t, &oldDeadline, mockSandbox.Spec.PauseTime)
				assert.Equal(t, &oldDeadline, mockSandbox.Spec.ShutdownTime)
			},
		},
		{
			name: "claim with pauseTime only",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid-pause",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					PauseTime:    &pauseTime,
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-template", Namespace: "default"},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				mockSandbox := &claimengine.Sandbox{
					Sandbox: &agentsv1alpha1.Sandbox{
						Spec: agentsv1alpha1.SandboxSpec{
							AutoPausePolicy: idlePolicy.DeepCopy(),
							PauseTime:       oldDeadline.DeepCopy(),
							ShutdownTime:    oldDeadline.DeepCopy(),
						},
					},
				}
				require.NoError(t, opts.Modifier(mockSandbox))
				require.NotNil(t, mockSandbox.Spec.PauseTime)
				assert.Equal(t, pauseTime.Time.Round(0).Truncate(time.Second).UTC(), mockSandbox.Spec.PauseTime.Time)
				assert.Nil(t, mockSandbox.Spec.ShutdownTime)
				assert.Equal(t, idlePolicy, mockSandbox.Spec.AutoPausePolicy)
			},
		},
		{
			name: "claim with pauseTime and shutdownTime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid-both-deadlines",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					PauseTime:    &pauseTime,
					ShutdownTime: &shutdownTime,
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-template", Namespace: "default"},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				mockSandbox := &claimengine.Sandbox{
					Sandbox: &agentsv1alpha1.Sandbox{
						Spec: agentsv1alpha1.SandboxSpec{PauseTime: oldDeadline.DeepCopy(), ShutdownTime: oldDeadline.DeepCopy()},
					},
				}
				require.NoError(t, opts.Modifier(mockSandbox))
				require.NotNil(t, mockSandbox.Spec.PauseTime)
				require.NotNil(t, mockSandbox.Spec.ShutdownTime)
				assert.Equal(t, pauseTime.Time.Round(0).Truncate(time.Second).UTC(), mockSandbox.Spec.PauseTime.Time)
				assert.Equal(t, shutdownTime.Time.Round(0).Truncate(time.Second).UTC(), mockSandbox.Spec.ShutdownTime.Time)
			},
		},
		{
			name: "onIngressTraffic policy is valid without sandboxset probes",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid-wake",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "test-template",
					AutoPausePolicy: wakePolicy,
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-template", Namespace: "default"},
			},
			expectError: false,
		},
		{
			name: "idle autoPausePolicy is valid when sandboxset defines the probe",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid-idle",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "test-template",
					AutoPausePolicy: idlePolicy,
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-template", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Probes: []agentsv1alpha1.Probe{activeProbe},
				},
			},
			expectError: false,
		},
		{
			name: "autoPausePolicy referencing missing probe is rejected",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "pool",
					AutoPausePolicy: idlePolicy,
				},
			},
			sandboxSet:          &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			expectError:         true,
			expectErrorContains: "must reference a probe name defined in spec.probes",
		},
		{
			name:        "claim probes and policy pass through with both execution gates off",
			claim:       probePolicyClaim,
			sandboxSet:  &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			expectError: false,
		},
		{
			name:                    "claim probes and policy pass through with auto-pause gate only",
			claim:                   probePolicyClaim,
			sandboxSet:              &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			autoPauseControllerGate: true,
			expectError:             false,
		},
		{
			name:                  "claim probes and policy pass through with Kruise gate only",
			claim:                 probePolicyClaim,
			sandboxSet:            &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			kruiseIntegrationGate: true,
			expectError:           false,
		},
		{
			name:                    "claim probes and policy pass through with both execution gates on",
			claim:                   probePolicyClaim,
			sandboxSet:              &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			autoPauseControllerGate: true,
			kruiseIntegrationGate:   true,
			expectError:             false,
		},
		{
			name: "claim probes without policy pass through",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "test-uid-probes"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "pool",
					Probes:       []agentsv1alpha1.Probe{activeProbe},
				},
			},
			sandboxSet:  &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			expectError: false,
		},
		{
			name: "duplicate claim probe names are rejected",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "test-uid-probes"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "pool",
					Probes:       []agentsv1alpha1.Probe{activeProbe, activeProbe},
				},
			},
			sandboxSet:          &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			expectError:         true,
			expectErrorContains: "Duplicate value",
		},
		{
			name: "merged probes exceeding the sandbox limit are rejected",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "test-uid-probes"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "pool",
					// "Extra" does not clash with any pool name, so the merged
					// set has MaxSandboxProbes+1 entries.
					Probes: []agentsv1alpha1.Probe{extraProbe},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"},
				Spec:       agentsv1alpha1.SandboxSetSpec{Probes: maxPoolProbes},
			},
			expectError:         true,
			expectErrorContains: "exceed the Sandbox limit",
		},
		{
			name: "claim with inplaceUpdate - image only",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid-update",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					InplaceUpdate: &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{
						Image: "nginx:latest",
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.InplaceUpdate, "InplaceUpdate should not be nil")
				assert.Equal(t, "nginx:latest", opts.InplaceUpdate.Image, "InplaceUpdate.Image mismatch")
				assert.NotZero(t, opts.WaitReadyTimeout, "WaitReadyTimeout should be set to default, got 0")
			},
		},
		{
			name: "claim with inplaceUpdate - image and timeout",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "default",
					UID:       "test-uid-update-timeout",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					InplaceUpdate: &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{
						Image: "redis:7.0",
					},
					WaitReadyTimeout: &timeoutDuration,
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.InplaceUpdate, "InplaceUpdate should not be nil")
				assert.Equal(t, "redis:7.0", opts.InplaceUpdate.Image, "InplaceUpdate.Image mismatch")
				assert.Equal(t, 3*time.Minute, opts.WaitReadyTimeout, "WaitReadyTimeout mismatch")
			},
		},
		{
			name: "claim with inplaceUpdate resources",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-resource-resize",
					Namespace: "default",
					UID:       "test-uid-resource-resize",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					InplaceUpdate: &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{
						Resources: &agentsv1alpha1.SandboxClaimInplaceUpdateResourcesOptions{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("512Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("1Gi"),
							},
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				if opts.InplaceUpdate == nil || opts.InplaceUpdate.Resources == nil {
					t.Fatal("InplaceUpdate.Resources should not be nil")
				}
				reqCPU := opts.InplaceUpdate.Resources.Requests[corev1.ResourceCPU]
				if reqCPU.String() != "500m" {
					t.Errorf("InplaceUpdate.Resources.Requests[cpu] = %v, want 500m", reqCPU.String())
				}
				reqMemory := opts.InplaceUpdate.Resources.Requests[corev1.ResourceMemory]
				if reqMemory.String() != "512Mi" {
					t.Errorf("InplaceUpdate.Resources.Requests[memory] = %v, want 512Mi", reqMemory.String())
				}
			},
		},
		{
			name: "claim with zero cpu target",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-invalid-cpu-resize",
					Namespace: "default",
					UID:       "test-uid-invalid-cpu-resize",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					InplaceUpdate: &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{
						Resources: &agentsv1alpha1.SandboxClaimInplaceUpdateResourcesOptions{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")},
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: true,
		},
		{
			name: "reserve failed sandbox converts to forever duration",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-reserve-failed",
					Namespace: "default",
					UID:       "test-uid-reserve",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:         "test-template",
					ReserveFailedSandbox: true,
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.ReserveFailedSandboxFor)
				assert.Equal(t, time.Duration(-1), *opts.ReserveFailedSandboxFor)
			},
		},
		{
			name: "reserve failed sandbox omitted defaults to backend default",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-reserve-failed-default",
					Namespace: "default",
					UID:       "test-uid-reserve-default",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.ReserveFailedSandboxFor)
				assert.Equal(t, claimengine.ReserveFailedSandboxNever, *opts.ReserveFailedSandboxFor)
			},
		},
		{
			name: "claim with all fields",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-full",
					Namespace: "default",
					UID:       "test-uid-full",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Labels: map[string]string{
						"app": "test",
					},
					Annotations: map[string]string{
						"note": "test",
					},
					ShutdownTime: &shutdownTime,
					InplaceUpdate: &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{
						Image: "postgres:16",
					},
					WaitReadyTimeout: &timeoutDuration,
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				if opts.User != "test-uid-full" {
					t.Errorf("User = %v, want %v", opts.User, "test-uid-full")
				}
				if opts.Template != "test-template" {
					t.Errorf("Template = %v, want %v", opts.Template, "test-template")
				}
				if opts.Modifier == nil {
					t.Error("Modifier should not be nil")
				}
				if opts.InplaceUpdate == nil {
					t.Fatal("InplaceUpdate should not be nil")
				}
				if opts.InplaceUpdate.Image != "postgres:16" {
					t.Errorf("InplaceUpdate.Image = %v, want %v", opts.InplaceUpdate.Image, "postgres:16")
				}
				if opts.WaitReadyTimeout != 3*time.Minute {
					t.Errorf("WaitReadyTimeout = %v, want %v", opts.WaitReadyTimeout, 3*time.Minute)
				}
			},
		},
		{
			name: "claim with runtimes",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-runtimes",
					Namespace: "default",
					UID:       "test-uid-runtimes",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Equal(t, "test-uid-runtimes", opts.User, "User mismatch")
				assert.Len(t, opts.RuntimeConfig, 2, "RuntimeConfig length mismatch")
				assert.Equal(t, agentsv1alpha1.RuntimeConfigForInjectCsiMount, opts.RuntimeConfig[0].Name, "RuntimeConfig[0].Name mismatch")
				assert.Equal(t, agentsv1alpha1.RuntimeConfigForInjectAgentRuntime, opts.RuntimeConfig[1].Name, "RuntimeConfig[1].Name mismatch")
			},
		},
		{
			name: "claim with single runtime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-single-runtime",
					Namespace: "default",
					UID:       "test-uid-single-runtime",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Len(t, opts.RuntimeConfig, 1, "RuntimeConfig length mismatch")
				assert.Equal(t, agentsv1alpha1.RuntimeConfigForInjectCsiMount, opts.RuntimeConfig[0].Name, "RuntimeConfig[0].Name mismatch")
			},
		},
		{
			name: "claim without runtimes should have nil RuntimeConfig",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-no-runtime",
					Namespace: "default",
					UID:       "test-uid-no-runtime",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Nil(t, opts.RuntimeConfig, "RuntimeConfig should be nil when Runtimes is not specified")
			},
		},
		{
			name: "SkipInitRuntime=false (default) should set InitRuntime with EnvVars and AccessToken",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-skip-false",
					Namespace: "default",
					UID:       "test-uid-skip-false",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"KEY1": "value1",
						"KEY2": "value2",
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.InitRuntime, "InitRuntime should not be nil when SkipInitRuntime is false")
				assert.Equal(t, "value1", opts.InitRuntime.EnvVars["KEY1"], "InitRuntime.EnvVars[KEY1] mismatch")
				assert.Equal(t, "value2", opts.InitRuntime.EnvVars["KEY2"], "InitRuntime.EnvVars[KEY2] mismatch")
				assert.NotEmpty(t, opts.InitRuntime.AccessToken, "InitRuntime.AccessToken should not be empty")
			},
		},
		{
			name: "SkipInitRuntime=true should not set InitRuntime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-skip-true",
					Namespace: "default",
					UID:       "test-uid-skip-true",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "test-template",
					SkipInitRuntime: true,
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Nil(t, opts.InitRuntime, "InitRuntime should be nil when SkipInitRuntime is true")
			},
		},
		{
			name: "SkipInitRuntime=true with EnvVars should still not set InitRuntime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-skip-true-env",
					Namespace: "default",
					UID:       "test-uid-skip-true-env",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "test-template",
					SkipInitRuntime: true,
					EnvVars: map[string]string{
						"KEY1": "value1",
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Nil(t, opts.InitRuntime, "InitRuntime should be nil when SkipInitRuntime is true, even with EnvVars")
			},
		},
		{
			name: "SkipInitRuntime=false with Runtimes agent-runtime should set InitRuntime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-runtimes",
					Namespace: "default",
					UID:       "test-uid-runtimes",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"ENV1": "val1",
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.InitRuntime, "InitRuntime should not be nil when Runtimes contains agent-runtime")
				assert.Equal(t, "val1", opts.InitRuntime.EnvVars["ENV1"], "InitRuntime.EnvVars[ENV1] mismatch")
				assert.NotEmpty(t, opts.InitRuntime.AccessToken, "InitRuntime.AccessToken should not be empty")
			},
		},
		{
			name: "SkipInitRuntime=false with runtime initContainer should set InitRuntime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-initcontainer",
					Namespace: "default",
					UID:       "test-uid-initcontainer",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								InitContainers: []corev1.Container{
									{Name: "runtime", Image: "test-image"},
								},
							},
						},
					},
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.InitRuntime, "InitRuntime should not be nil when initContainer named runtime exists")
				assert.NotEmpty(t, opts.InitRuntime.AccessToken, "InitRuntime.AccessToken should not be empty")
			},
		},
		{
			name: "SkipInitRuntime=false with agent-runtime initContainer should set InitRuntime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-agent-runtime-initcontainer",
					Namespace: "default",
					UID:       "test-uid-agent-runtime-initcontainer",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								InitContainers: []corev1.Container{
									{
										Name:          sidecarutils.ContainerNameRuntimeAgent,
										Image:         "agent-runtime:latest",
										RestartPolicy: ptr.To(corev1.ContainerRestartPolicyAlways),
									},
								},
							},
						},
					},
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.InitRuntime, "InitRuntime should not be nil when initContainer named agent-runtime exists")
				assert.NotEmpty(t, opts.InitRuntime.AccessToken, "InitRuntime.AccessToken should not be empty")
			},
		},
		{
			name: "SkipInitRuntime=false without runtime config should skip InitRuntime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-no-runtime",
					Namespace: "default",
					UID:       "test-uid-no-runtime",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"KEY1": "value1",
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Nil(t, opts.InitRuntime, "InitRuntime should be nil when no agent-runtime is configured")
			},
		},
		{
			name: "SkipInitRuntime=false with both Runtimes and initContainer should set InitRuntime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-both",
					Namespace: "default",
					UID:       "test-uid-both",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"BOTH_KEY": "both_val",
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								InitContainers: []corev1.Container{
									{Name: "runtime", Image: "test-image"},
								},
							},
						},
					},
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.InitRuntime, "InitRuntime should not be nil when both Runtimes and initContainer are configured")
				assert.Equal(t, "both_val", opts.InitRuntime.EnvVars["BOTH_KEY"], "InitRuntime.EnvVars[BOTH_KEY] mismatch")
				assert.NotEmpty(t, opts.InitRuntime.AccessToken, "InitRuntime.AccessToken should not be empty")
			},
		},
		{
			name: "SkipInitRuntime=false with templateRef referencing template with runtime initContainer should set InitRuntime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-tempref-has-runtime",
					Namespace: "default",
					UID:       "uid-tempref-has-runtime",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template-ref-pool",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template-ref-pool",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					TemplateRef: &agentsv1alpha1.SandboxTemplateRef{
						Name: "my-template-with-runtime",
					},
				},
			},
			initObjs: []client.Object{
				&agentsv1alpha1.SandboxTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-template-with-runtime",
						Namespace: "default",
					},
					Spec: agentsv1alpha1.SandboxTemplateSpec{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								InitContainers: []corev1.Container{
									{Name: "runtime", Image: "agent-runtime-image"},
								},
							},
						},
					},
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.InitRuntime, "InitRuntime should not be nil when referenced SandboxTemplate has runtime initContainer")
				assert.NotEmpty(t, opts.InitRuntime.AccessToken)
			},
		},
		{
			name: "SkipInitRuntime=false with templateRef referencing template without runtime initContainer should skip InitRuntime",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-tempref-no-runtime",
					Namespace: "default",
					UID:       "uid-tempref-no-runtime",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template-ref-pool",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template-ref-pool",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					TemplateRef: &agentsv1alpha1.SandboxTemplateRef{
						Name: "my-template-without-runtime",
					},
				},
			},
			initObjs: []client.Object{
				&agentsv1alpha1.SandboxTemplate{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-template-without-runtime",
						Namespace: "default",
					},
					Spec: agentsv1alpha1.SandboxTemplateSpec{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								InitContainers: []corev1.Container{
									{Name: "other-init", Image: "other-image"},
								},
							},
						},
					},
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Nil(t, opts.InitRuntime, "InitRuntime should be nil when referenced SandboxTemplate does not have runtime initContainer")
			},
		},
		{
			name: "SkipInitRuntime=false with templateRef referencing missing template should return error",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-tempref-missing",
					Namespace: "default",
					UID:       "uid-tempref-missing",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template-ref-pool",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template-ref-pool",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					TemplateRef: &agentsv1alpha1.SandboxTemplateRef{
						Name: "does-not-exist",
					},
				},
			},
			expectError: true,
		},
		{
			// The control calls sandboxcr.TryClaimSandbox directly and thus
			// bypasses the Infra-level bundle injection, so the configured
			// bundle must reach the options or claiming a TLS-capable sandbox
			// fails in runtime.TransportOptionsFor.
			name: "runtime TLS bundle is propagated to claim options",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-tls",
					Namespace: "default",
					UID:       "test-uid-tls",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			// A syntactically invalid CABundle is fine here: buildClaimOptions
			// only forwards the pointer and never decodes the PEM. Tests that
			// actually dial the runtime need a real bundle instead.
			runtimeTLSBundle: &runtimeclient.TLSBundle{CABundle: []byte("test-ca")},
			expectError:      false,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.RuntimeTLSBundle, "RuntimeTLSBundle should be propagated from the control")
				assert.Equal(t, []byte("test-ca"), opts.RuntimeTLSBundle.CABundle, "RuntimeTLSBundle.CABundle mismatch")
			},
		},
		{
			name: "nil runtime TLS bundle leaves claim options without a bundle",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-no-tls",
					Namespace: "default",
					UID:       "test-uid-no-tls",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			runtimeTLSBundle: nil,
			expectError:      false,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.Nil(t, opts.RuntimeTLSBundle, "RuntimeTLSBundle should stay nil when the control is not configured for runtime TLS")
			},
		},
		{
			name: "non-empty reserved sandbox ID label is rejected",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "pool",
					Labels:       map[string]string{agentsv1alpha1.LabelSandboxID: "injected-id"},
				},
			},
			sandboxSet:          &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			expectError:         true,
			expectErrorContains: "is reserved and cannot be set by SandboxClaim",
		},
		{
			name: "empty reserved sandbox ID label entry is rejected",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "pool",
					Labels:       map[string]string{agentsv1alpha1.LabelSandboxID: ""},
				},
			},
			sandboxSet:          &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			expectError:         true,
			expectErrorContains: "is reserved and cannot be set by SandboxClaim",
		},
		{
			name: "non-empty reserved sandbox ID annotation is rejected",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "pool",
					Annotations:  map[string]string{agentsv1alpha1.AnnotationSandboxID: "injected-id"},
				},
			},
			sandboxSet:          &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			expectError:         true,
			expectErrorContains: "is reserved and cannot be set by SandboxClaim",
		},
		{
			name: "empty reserved sandbox ID annotation entry is rejected",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "pool",
					Annotations:  map[string]string{agentsv1alpha1.AnnotationSandboxID: ""},
				},
			},
			sandboxSet:          &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: "default"}},
			expectError:         true,
			expectErrorContains: "is reserved and cannot be set by SandboxClaim",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const autoPauseGate = string(features.AutoPauseControllerGate)
			const kruiseGate = string(features.KruiseIntegrationGate)
			originalGates := map[string]bool{
				autoPauseGate: utilfeature.DefaultFeatureGate.Enabled(features.AutoPauseControllerGate),
				kruiseGate:    utilfeature.DefaultFeatureGate.Enabled(features.KruiseIntegrationGate),
			}
			require.NoError(t, utilfeature.DefaultMutableFeatureGate.SetFromMap(map[string]bool{
				autoPauseGate: tt.autoPauseControllerGate,
				kruiseGate:    tt.kruiseIntegrationGate,
			}))
			t.Cleanup(func() {
				require.NoError(t, utilfeature.DefaultMutableFeatureGate.SetFromMap(originalGates))
			})

			var testClient client.Client
			if len(tt.initObjs) > 0 {
				testClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.initObjs...).Build()
			} else {
				testClient = fakeClient
			}
			testControl := NewCommonControl(testClient, fakeRecorder, nil, tt.runtimeTLSBundle).(*commonControl)
			opts, err := testControl.buildClaimOptions(ctx, tt.claim, tt.sandboxSet)
			if (err != nil) != tt.expectError {
				t.Errorf("buildClaimOptions() error = %v, expectError %v", err, tt.expectError)
				return
			}
			if tt.expectErrorContains != "" {
				assert.Contains(t, err.Error(), tt.expectErrorContains)
				assert.ErrorIs(t, err, ErrInvalidClaimSpec)
				assert.Nil(t, opts.Modifier)
			}
			if !tt.expectError {
				assert.NotEmpty(t, opts.AccessToken)
				assert.Equal(t, tt.autoPauseControllerGate && tt.kruiseIntegrationGate, opts.ProbeUpdatesEnabled)
				assert.Equal(t, tt.claim.Spec.Probes, opts.Probes)
				assert.Equal(t, tt.claim.Spec.AutoPausePolicy, opts.AutoPausePolicy)
				if opts.InitRuntime != nil {
					assert.Equal(t, opts.InitRuntime.AccessToken, opts.AccessToken)
				}
				if tt.validate != nil {
					tt.validate(t, opts)
				}
			}
		})
	}
}

// Helper function for tests
func int32Ptr(i int32) *int32 {
	return &i
}

func TestBuildClaimOptions_CSIMount_ConfigValidation(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	// Create test PersistentVolumes for integration tests
	testPVs := []client.Object{
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv-nas",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver:       "nasplugin.csi.alibabacloud.com",
						VolumeHandle: "test-pv-nas",
						VolumeAttributes: map[string]string{
							"path": "/shares/data",
						},
					},
				},
				AccessModes: []corev1.PersistentVolumeAccessMode{
					corev1.ReadWriteMany,
				},
			},
		},
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv-oss",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver:       "ossplugin.csi.alibabacloud.com",
						VolumeHandle: "test-pv-oss",
						VolumeAttributes: map[string]string{
							"bucket": "my-test-bucket",
						},
					},
				},
				AccessModes: []corev1.PersistentVolumeAccessMode{
					corev1.ReadOnlyMany,
				},
			},
		},
	}

	cache, fakeClient, err := cachetest.NewTestCache(t, testPVs...)
	require.NoError(t, err, "Failed to create cache")

	fakeRecorder := record.NewFakeRecorder(10)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Create storage registry and manually register supported drivers
	storageRegistry := storages.NewStorageProvider()
	storageRegistry.RegisterProvider("nasplugin.csi.alibabacloud.com", &storages.MountProvider{})
	storageRegistry.RegisterProvider("ossplugin.csi.alibabacloud.com", &storages.MountProvider{})

	control := NewCommonControl(fakeClient, fakeRecorder, cache, nil)
	// Inject the storage registry into the control
	commonControl := control.(*commonControl)
	commonControl.storageRegistry = storageRegistry

	tests := []struct {
		name               string
		claim              *agentsv1alpha1.SandboxClaim
		sandboxSet         *agentsv1alpha1.SandboxSet
		expectError        bool
		errorContains      string
		expectedMountCount int
		expectedDriver     string
		validate           func(t *testing.T, opts claimengine.Options)
	}{
		{
			name: "claim without CSI mount configs",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-no-csi",
					Namespace: "default",
					UID:       "test-uid-no-csi",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"ENV1": "value1",
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				// CSIMount should be nil when no configs specified
				assert.Nil(t, opts.CSIMount, "CSIMount should be nil when no configs specified")
				// InitRuntime should be set by default (SkipInitRuntime defaults to false)
				assert.NotNil(t, opts.InitRuntime, "InitRuntime should be set by default when SkipInitRuntime is false")
			},
		},
		{
			name: "claim with empty CSI mount configs slice",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-empty-csi",
					Namespace: "default",
					UID:       "test-uid-empty-csi",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:        "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				// CSIMount should be nil when configs slice is empty
				assert.Nil(t, opts.CSIMount, "CSIMount should be nil when configs slice is empty")
			},
		},
		{
			name: "claim with nil DynamicVolumesMount",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-nil-csi",
					Namespace: "default",
					UID:       "test-uid-nil-csi",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:        "test-template",
					DynamicVolumesMount: nil,
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				// CSIMount should be nil when DynamicVolumesMount is nil
				assert.Nil(t, opts.CSIMount, "CSIMount should be nil when DynamicVolumesMount is nil")
			},
		},
		{
			name: "claim with InplaceUpdate but no CSI mount",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-inplace-no-csi",
					Namespace: "default",
					UID:       "test-uid-inplace-no-csi",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					InplaceUpdate: &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{
						Image: "nginx:latest",
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				// InplaceUpdate should be set
				assert.NotNil(t, opts.InplaceUpdate, "InplaceUpdate should not be nil")
				if opts.InplaceUpdate != nil {
					assert.Equal(t, "nginx:latest", opts.InplaceUpdate.Image, "InplaceUpdate.Image mismatch")
				}
				// CSIMount should still be nil
				assert.Nil(t, opts.CSIMount, "CSIMount should be nil when no CSI configs specified")
			},
		},
		{
			name: "claim with ShutdownTime but no CSI mount",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-shutdown-no-csi",
					Namespace: "default",
					UID:       "test-uid-shutdown-no-csi",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					ShutdownTime: &metav1.Time{Time: time.Now()},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				// CSIMount should be nil
				assert.Nil(t, opts.CSIMount, "CSIMount should be nil when no CSI configs specified")
			},
		},
		{
			name: "claim with all optional fields except CSI mount",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-all-no-csi",
					Namespace: "default",
					UID:       "test-uid-all-no-csi",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Labels: map[string]string{
						"app": "test",
					},
					Annotations: map[string]string{
						"description": "test",
					},
					EnvVars: map[string]string{
						"KEY1": "val1",
					},
					InplaceUpdate: &agentsv1alpha1.SandboxClaimInplaceUpdateOptions{
						Image: "redis:7.0",
					},
					WaitReadyTimeout: &metav1.Duration{Duration: 5 * time.Minute},
					ShutdownTime:     &metav1.Time{Time: time.Now()},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError: false,
			validate: func(t *testing.T, opts claimengine.Options) {
				// All other fields should be processed normally
				assert.NotNil(t, opts.InplaceUpdate, "InplaceUpdate should not be nil")
				assert.Equal(t, 5*time.Minute, opts.WaitReadyTimeout, "WaitReadyTimeout mismatch")
				// CSIMount should still be nil
				assert.Nil(t, opts.CSIMount, "CSIMount should be nil when no CSI configs specified")
			},
		},
		{
			name: "single CSI mount config structure validation",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-single",
					Namespace: "default",
					UID:       "test-uid-csi-single",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/data",
							SubPath:   "subdir",
							ReadOnly:  true,
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			expectedDriver:     "nasplugin.csi.alibabacloud.com",
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.Len(t, opts.CSIMount.MountOptionList, 1, "Expected 1 mount config")
			},
		},
		{
			name: "multiple CSI mount configs structure validation",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-multi",
					Namespace: "default",
					UID:       "test-uid-csi-multi",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/workspace",
						},
						{
							PvName:    "test-pv-oss",
							MountPath: "/models",
							ReadOnly:  true,
						},
						{
							PvName:    "test-pv-nas",
							MountPath: "/storage",
							SubPath:   "data",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 3,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.Len(t, opts.CSIMount.MountOptionList, 3, "Expected 3 mount configs")
			},
		},
		{
			name: "CSI mount with env vars structure validation",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-env",
					Namespace: "default",
					UID:       "test-uid-csi-env",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"ENV1": "value1",
						"ENV2": "value2",
						"ENV3": "value3",
					},
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/data",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.NotNil(t, opts.InitRuntime, "InitRuntime should not be nil")
				if opts.InitRuntime != nil {
					assert.Len(t, opts.InitRuntime.EnvVars, 3, "Expected 3 env vars")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, err := commonControl.buildClaimOptions(ctx, tt.claim, tt.sandboxSet)

			// Check error expectations
			if tt.expectError {
				require.Error(t, err, "Expected error but got nil")
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains, "Error message mismatch")
				}
				return
			}

			// For non-error cases, verify no error occurred
			assert.NoError(t, err, "Unexpected error")

			// Verify mount count
			if tt.expectedMountCount > 0 {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.Len(t, opts.CSIMount.MountOptionList, tt.expectedMountCount, "Mount config count mismatch")

				// Verify driver if specified
				if tt.expectedDriver != "" && len(opts.CSIMount.MountOptionList) > 0 {
					assert.Equal(t, tt.expectedDriver, opts.CSIMount.MountOptionList[0].Driver, "Driver mismatch")
				}
			}

			// Run custom validation if provided
			if tt.validate != nil {
				tt.validate(t, opts)
			}
		})
	}
}

func TestBuildClaimOptions_CSIMount_Test(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = agentsv1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	// Create test PersistentVolumes
	testPVs := []client.Object{
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv-nas",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver:       "nasplugin.csi.alibabacloud.com",
						VolumeHandle: "test-pv-nas",
						VolumeAttributes: map[string]string{
							"path": "/shares/data",
						},
					},
				},
				AccessModes: []corev1.PersistentVolumeAccessMode{
					corev1.ReadWriteMany,
				},
			},
		},
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-pv-oss",
			},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver:       "ossplugin.csi.alibabacloud.com",
						VolumeHandle: "test-pv-oss",
						VolumeAttributes: map[string]string{
							"bucket": "my-test-bucket",
						},
					},
				},
				AccessModes: []corev1.PersistentVolumeAccessMode{
					corev1.ReadOnlyMany,
				},
			},
		},
	}

	cache, fakeClient, err := cachetest.NewTestCache(t, testPVs...)
	require.NoError(t, err, "Failed to create cache")

	fakeRecorder := record.NewFakeRecorder(10)

	// Start cache
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.Sleep(300 * time.Millisecond) // Wait for cache to sync

	// Create storage registry and manually register supported drivers
	storageRegistry := storages.NewStorageProvider()
	storageRegistry.RegisterProvider("nasplugin.csi.alibabacloud.com", &storages.MountProvider{})
	storageRegistry.RegisterProvider("ossplugin.csi.alibabacloud.com", &storages.MountProvider{})

	control := NewCommonControl(fakeClient, fakeRecorder, cache, nil)
	// Inject the storage registry into the control
	commonControl := control.(*commonControl)
	commonControl.storageRegistry = storageRegistry

	tests := []struct {
		name               string
		claim              *agentsv1alpha1.SandboxClaim
		sandboxSet         *agentsv1alpha1.SandboxSet
		setup              func(t *testing.T) // optional per-test setup; use t.Cleanup for teardown
		expectError        bool
		errorContains      string
		expectedMountCount int
		expectedDriver     string
		validate           func(t *testing.T, opts claimengine.Options)
	}{
		{
			name: "single CSI mount config structure validation",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-single",
					Namespace: "default",
					UID:       "test-uid-csi-single",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/data",
							SubPath:   "subdir",
							ReadOnly:  true,
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			expectedDriver:     "nasplugin.csi.alibabacloud.com",
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.Len(t, opts.CSIMount.MountOptionList, 1, "Expected 1 mount config")
			},
		},
		{
			name: "multiple CSI mount configs structure validation",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-multi",
					Namespace: "default",
					UID:       "test-uid-csi-multi",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/workspace",
						},
						{
							PvName:    "test-pv-oss",
							MountPath: "/models",
							ReadOnly:  true,
						},
						{
							PvName:    "test-pv-nas",
							MountPath: "/storage",
							SubPath:   "data",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 3,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.Len(t, opts.CSIMount.MountOptionList, 3, "Expected 3 mount configs")
			},
		},
		{
			name: "CSI mount with env vars structure validation",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-env",
					Namespace: "default",
					UID:       "test-uid-csi-env",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"ENV1": "value1",
						"ENV2": "value2",
						"ENV3": "value3",
					},
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/data",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.NotNil(t, opts.InitRuntime, "InitRuntime should not be nil")
				if opts.InitRuntime != nil {
					assert.Len(t, opts.InitRuntime.EnvVars, 3, "Expected 3 env vars")
				}
			},
		},
		{
			name: "CSI mount with ReadOnly flag",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-readonly",
					Namespace: "default",
					UID:       "test-uid-readonly",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"TEST_ENV": "test_value",
					},
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/data",
							ReadOnly:  true,
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.Len(t, opts.CSIMount.MountOptionList, 1, "Expected 1 mount config")
				assert.NotNil(t, opts.InitRuntime, "InitRuntime should be auto-created when CSI mount is specified")
				if opts.InitRuntime != nil {
					assert.NotEmpty(t, opts.InitRuntime.AccessToken, "AccessToken should be generated")
				}
			},
		},
		{
			name: "CSI mount with special characters in paths",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-special-chars",
					Namespace: "default",
					UID:       "test-uid-special-chars",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"TEST_ENV": "test_value",
					},
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/data/my-folder_2024",
							SubPath:   "sub.dir-test",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.NotNil(t, opts.InitRuntime, "InitRuntime should be auto-created")
			},
		},
		{
			name: "CSI mount preserves InitRuntime when already set",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-preserve-init",
					Namespace: "default",
					UID:       "test-uid-preserve-init",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"ORIGINAL_VAR": "original_value",
					},
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/data",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.NotNil(t, opts.InitRuntime, "InitRuntime should not be nil")
				if opts.InitRuntime != nil {
					// Verify original env vars are preserved
					assert.Equal(t, "original_value", opts.InitRuntime.EnvVars["ORIGINAL_VAR"], "ORIGINAL_VAR should be preserved")
					// AccessToken should be generated
					assert.NotEmpty(t, opts.InitRuntime.AccessToken, "AccessToken should be generated")
				}
			},
		},
		{
			name: "CSI mount JSON marshal verification",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-json",
					Namespace: "default",
					UID:       "test-uid-json",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"TEST_ENV": "test_value",
					},
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/data1",
							ReadOnly:  false,
						},
						{
							PvName:    "test-pv-nas",
							MountPath: "/data2",
							ReadOnly:  true,
							SubPath:   "subdir",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 2,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.NotEmpty(t, opts.CSIMount.MountOptionListRaw, "MountOptionListRaw should not be empty")
				// Verify it's valid JSON
				var decoded []agentsv1alpha1.CSIMountConfig
				assert.NoError(t, json.Unmarshal([]byte(opts.CSIMount.MountOptionListRaw), &decoded), "MountOptionListRaw should be valid JSON")
				assert.Len(t, decoded, 2, "Expected 2 decoded configs")
				// Verify first config
				assert.Equal(t, "test-pv-nas", decoded[0].PvName, "First PvName mismatch")
				assert.False(t, decoded[0].ReadOnly, "First ReadOnly should be false")
				// Verify second config
				assert.Equal(t, "test-pv-nas", decoded[1].PvName, "Second PvName mismatch")
				assert.True(t, decoded[1].ReadOnly, "Second ReadOnly should be true")
				assert.Equal(t, "subdir", decoded[1].SubPath, "Second SubPath mismatch")
			},
		},
		{
			name: "CSI mount with SubPath traversal attempt should fail",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-traversal",
					Namespace: "default",
					UID:       "test-uid-traversal",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/workspace",
							SubPath:   "../../../etc/passwd",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:   true,
			errorContains: "sub path must not traverse to parent directory",
		},
		{
			name: "CSI mount with single NAS volume - integration",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-nas",
					Namespace: "default",
					UID:       "test-uid-nas",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					EnvVars: map[string]string{
						"TEST_ENV": "test_value",
					},
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/workspace",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			expectedDriver:     "nasplugin.csi.alibabacloud.com",
			validate: func(t *testing.T, opts claimengine.Options) {
				assert.NotNil(t, opts.InitRuntime, "InitRuntime should be auto-created when CSI mount is specified")
				if opts.InitRuntime != nil {
					assert.NotEmpty(t, opts.InitRuntime.AccessToken, "AccessToken should be generated")
					assert.NotNil(t, opts.InitRuntime.EnvVars, "EnvVars should not be nil")
					assert.NotEmpty(t, opts.InitRuntime.EnvVars, "EnvVars should not be empty")
				}
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.Len(t, opts.CSIMount.MountOptionList, 1, "Expected 1 mount config")
				assert.NotEmpty(t, opts.CSIMount.MountOptionListRaw, "MountOptionListRaw should not be empty")
			},
		},
		{
			name: "CSI mount with multiple volumes - integration",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-multi",
					Namespace: "default",
					UID:       "test-uid-multi",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/workspace",
						},
						{
							PvName:    "test-pv-oss",
							MountPath: "/data",
							ReadOnly:  true,
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 2,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.Len(t, opts.CSIMount.MountOptionList, 2, "Expected 2 mount configs")
				// Verify all drivers are present
				drivers := make(map[string]bool)
				for _, c := range opts.CSIMount.MountOptionList {
					drivers[c.Driver] = true
				}
				assert.True(t, drivers["nasplugin.csi.alibabacloud.com"], "Expected nasplugin.csi.alibabacloud.com driver to be present")
				assert.True(t, drivers["ossplugin.csi.alibabacloud.com"], "Expected ossplugin.csi.alibabacloud.com driver to be present")
			},
		},
		{
			name: "CSI mount with non-existent PV should fail - integration",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-notfound",
					Namespace: "default",
					UID:       "test-uid-notfound",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "non-existent-pv",
							MountPath: "/data",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:   true,
			errorContains: "failed to generate csi mount options config",
		},
		{
			name: "CSI mount with credentialProviderName attribute injects storage-auth annotation via Modifier",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-cred-provider",
					Namespace: "default",
					UID:       "test-uid-cred-provider",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					Annotations:  map[string]string{"security.agents.kruise.io/storage-auth": `[{"credentialProviderName":"custom"}]`},
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:     "test-pv-nas",
							MountPath:  "/workspace",
							Attributes: map[string]string{"credentialProviderName": "my-cred-provider"},
							SubPath:    "user-data",
						},
					},
				},
			},
			setup: func(t *testing.T) {
				originalMerge := csiutils.MergeStorageAuthAnnotation
				csiutils.MergeStorageAuthAnnotation = func(explicit, generated string) (string, error) {
					require.JSONEq(t, `[{"credentialProviderName":"custom"}]`, explicit)
					return generated[:len(generated)-1] + `,{"credentialProviderName":"custom"}]`, nil
				}
				t.Cleanup(func() { csiutils.MergeStorageAuthAnnotation = originalMerge })
				// Register the BuildStorageAuthAnnotation hook to simulate enterprise deployment
				csiutils.BuildStorageAuthAnnotation = func(_ context.Context, _ client.Client, mounts []agentsv1alpha1.CSIMountConfig) (string, string, error) {
					type storageAuthItem struct {
						CredentialProviderName string            `json:"credentialProviderName"`
						Attributes             map[string]string `json:"attributes,omitempty"`
					}
					var items []storageAuthItem
					for _, m := range mounts {
						if cpName, ok := m.Attributes["credentialProviderName"]; ok {
							items = append(items, storageAuthItem{
								CredentialProviderName: cpName,
								Attributes:             map[string]string{"sub-path": m.SubPath},
							})
						}
					}
					if len(items) == 0 {
						return "", "", nil
					}
					data, err := json.Marshal(items)
					if err != nil {
						return "", "", err
					}
					return "security.agents.kruise.io/storage-auth", string(data), nil
				}
				t.Cleanup(func() {
					csiutils.BuildStorageAuthAnnotation = nil
				})
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				// Invoke the Modifier to verify storage-auth annotation injection
				mockSandbox := &claimengine.Sandbox{
					Sandbox: &agentsv1alpha1.Sandbox{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-sandbox",
							Namespace: "default",
						},
					},
				}
				require.NoError(t, opts.Modifier(mockSandbox))
				// Verify storage-auth annotation is set with correct JSON content
				storageAuthVal := mockSandbox.GetAnnotations()["security.agents.kruise.io/storage-auth"]
				assert.NotEmpty(t, storageAuthVal, "storage-auth annotation should be injected when credentialProviderName attribute is set")
				// Parse and verify the JSON structure
				var items []map[string]interface{}
				err := json.Unmarshal([]byte(storageAuthVal), &items)
				require.NoError(t, err, "storage-auth should be valid JSON")
				require.Len(t, items, 2)
				assert.Equal(t, "custom", items[1]["credentialProviderName"])
				assert.Equal(t, "my-cred-provider", items[0]["credentialProviderName"], "credentialProviderName mismatch")
				attrs, ok := items[0]["attributes"].(map[string]interface{})
				require.True(t, ok, "attributes should be a map")
				assert.Equal(t, "user-data", attrs["sub-path"], "sub-path attribute mismatch")
			},
		},
		{
			name: "CSI mount with credentialProviderName and kmsKeyId injects storage-auth annotation with kms-key-id",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-kms",
					Namespace: "default",
					UID:       "test-uid-kms",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/workspace",
							SubPath:   "encrypted-data",
							Attributes: map[string]string{
								"credentialProviderName": "oss-rw",
								"kmsKeyId":               "cmk-12345",
							},
						},
					},
				},
			},
			setup: func(t *testing.T) {
				// Register the BuildStorageAuthAnnotation hook to simulate enterprise deployment with kmsKeyId support
				origHook := csiutils.BuildStorageAuthAnnotation
				t.Cleanup(func() { csiutils.BuildStorageAuthAnnotation = origHook })
				csiutils.BuildStorageAuthAnnotation = func(_ context.Context, _ client.Client, mounts []agentsv1alpha1.CSIMountConfig) (string, string, error) {
					type storageAuthItem struct {
						CredentialProviderName string            `json:"credentialProviderName"`
						Attributes             map[string]string `json:"attributes,omitempty"`
					}
					var items []storageAuthItem
					for _, m := range mounts {
						if cpName, ok := m.Attributes["credentialProviderName"]; ok {
							attrs := map[string]string{"sub-path": m.SubPath}
							if kmsKeyId, ok := m.Attributes["kmsKeyId"]; ok && kmsKeyId != "" {
								attrs["kms-key-id"] = kmsKeyId
							}
							items = append(items, storageAuthItem{
								CredentialProviderName: cpName,
								Attributes:             attrs,
							})
						}
					}
					if len(items) == 0 {
						return "", "", nil
					}
					data, err := json.Marshal(items)
					if err != nil {
						return "", "", err
					}
					return "security.agents.kruise.io/storage-auth", string(data), nil
				}
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				// Invoke the Modifier to verify storage-auth annotation injection
				mockSandbox := &claimengine.Sandbox{
					Sandbox: &agentsv1alpha1.Sandbox{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-sandbox",
							Namespace: "default",
						},
					},
				}
				_ = opts.Modifier(mockSandbox)
				// Verify storage-auth annotation is set with correct JSON content including kms-key-id
				storageAuthVal := mockSandbox.GetAnnotations()["security.agents.kruise.io/storage-auth"]
				assert.NotEmpty(t, storageAuthVal, "storage-auth annotation should be injected")
				// Parse and verify the JSON structure
				var items []map[string]interface{}
				err := json.Unmarshal([]byte(storageAuthVal), &items)
				require.NoError(t, err, "storage-auth should be valid JSON")
				assert.Len(t, items, 1, "Expected 1 storage auth item")
				assert.Equal(t, "oss-rw", items[0]["credentialProviderName"], "credentialProviderName mismatch")
				attrs, ok := items[0]["attributes"].(map[string]interface{})
				require.True(t, ok, "attributes should be a map")
				assert.Equal(t, "encrypted-data", attrs["sub-path"], "sub-path attribute mismatch")
				assert.Equal(t, "cmk-12345", attrs["kms-key-id"], "kms-key-id attribute mismatch")
			},
		},
		{
			name: "CSI mount with bucketSpacePrefix and region injects storage-auth annotation with agentic bucket attributes",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-agentic-bucket",
					Namespace: "default",
					UID:       "test-uid-agentic-bucket",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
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
			setup: func(t *testing.T) {
				origHook := csiutils.BuildStorageAuthAnnotation
				t.Cleanup(func() { csiutils.BuildStorageAuthAnnotation = origHook })
				csiutils.BuildStorageAuthAnnotation = func(_ context.Context, _ client.Client, mounts []agentsv1alpha1.CSIMountConfig) (string, string, error) {
					type storageAuthItem struct {
						CredentialProviderName string            `json:"credentialProviderName"`
						Attributes             map[string]string `json:"attributes,omitempty"`
					}
					var items []storageAuthItem
					for _, m := range mounts {
						if cpName, ok := m.Attributes["credentialProviderName"]; ok {
							attrs := map[string]string{}
							if m.SubPath != "" {
								attrs["sub-path"] = m.SubPath
							}
							if bs := m.Attributes["bucketSpace"]; bs != "" {
								attrs["bucket-space-name"] = bs
							} else if bsp := m.Attributes["bucketSpacePrefix"]; bsp != "" {
								attrs["bucket-space-prefix"] = bsp
								if r := m.Attributes["region"]; r != "" {
									attrs["region"] = r
								}
							}
							items = append(items, storageAuthItem{
								CredentialProviderName: cpName,
								Attributes:             attrs,
							})
						}
					}
					if len(items) == 0 {
						return "", "", nil
					}
					data, err := json.Marshal(items)
					if err != nil {
						return "", "", err
					}
					return "security.agents.kruise.io/storage-auth", string(data), nil
				}
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				mockSandbox := &claimengine.Sandbox{
					Sandbox: &agentsv1alpha1.Sandbox{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-sandbox",
							Namespace: "default",
						},
					},
				}
				opts.Modifier(mockSandbox)
				storageAuthVal := mockSandbox.GetAnnotations()["security.agents.kruise.io/storage-auth"]
				assert.NotEmpty(t, storageAuthVal, "storage-auth annotation should be injected")
				var items []map[string]interface{}
				err := json.Unmarshal([]byte(storageAuthVal), &items)
				require.NoError(t, err, "storage-auth should be valid JSON")
				assert.Len(t, items, 1, "Expected 1 storage auth item")
				assert.Equal(t, "oss-bs-rw", items[0]["credentialProviderName"], "credentialProviderName mismatch")
				attrs, ok := items[0]["attributes"].(map[string]interface{})
				require.True(t, ok, "attributes should be a map")
				assert.Equal(t, "sandbox-a", attrs["bucket-space-prefix"], "bucket-space-prefix attribute mismatch")
				assert.Equal(t, "cn-hangzhou", attrs["region"], "region attribute mismatch")
				assert.Equal(t, "user-data", attrs["sub-path"], "sub-path attribute mismatch")
			},
		},
		{
			name: "CSI mount without credentialProviderName attribute does NOT inject storage-auth annotation",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-csi-no-cred",
					Namespace: "default",
					UID:       "test-uid-no-cred",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName: "test-template",
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/workspace",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
					},
				},
			},
			expectError:        false,
			expectedMountCount: 1,
			validate: func(t *testing.T, opts claimengine.Options) {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				// Invoke the Modifier
				mockSandbox := &claimengine.Sandbox{
					Sandbox: &agentsv1alpha1.Sandbox{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "test-sandbox",
							Namespace: "default",
						},
					},
				}
				require.NoError(t, opts.Modifier(mockSandbox))
				// Verify storage-auth annotation is NOT set when credentialProviderName attribute is absent
				annotations := mockSandbox.GetAnnotations()
				_, exists := annotations["security.agents.kruise.io/storage-auth"]
				assert.False(t, exists, "storage-auth annotation should NOT be injected when credentialProviderName attribute is absent")
			},
		},
		{
			name: "SkipInitRuntime=true with CSI mount should fail validation",
			claim: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim-skip-csi",
					Namespace: "default",
					UID:       "test-uid-skip-csi",
				},
				Spec: agentsv1alpha1.SandboxClaimSpec{
					TemplateName:    "test-template",
					SkipInitRuntime: true,
					DynamicVolumesMount: []agentsv1alpha1.CSIMountConfig{
						{
							PvName:    "test-pv-nas",
							MountPath: "/data",
						},
					},
				},
			},
			sandboxSet: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-template",
					Namespace: "default",
				},
			},
			expectError:   true,
			errorContains: "init runtime is required when csi mount is specified",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setup != nil {
				tt.setup(t)
			}

			opts, err := commonControl.buildClaimOptions(ctx, tt.claim, tt.sandboxSet)

			// Check error expectations
			if tt.expectError {
				require.Error(t, err, "Expected error but got nil")
				if tt.errorContains != "" {
					assert.Contains(t, err.Error(), tt.errorContains, "Error message mismatch")
				}
				return
			}

			// For non-error cases, verify no error occurred
			assert.NoError(t, err, "Unexpected error")

			// Verify mount count
			if tt.expectedMountCount > 0 {
				require.NotNil(t, opts.CSIMount, "CSIMount should not be nil")
				assert.Len(t, opts.CSIMount.MountOptionList, tt.expectedMountCount, "Mount config count mismatch")

				// Verify driver if specified
				if tt.expectedDriver != "" && len(opts.CSIMount.MountOptionList) > 0 {
					assert.Equal(t, tt.expectedDriver, opts.CSIMount.MountOptionList[0].Driver, "Driver mismatch")
				}
			}

			// Run custom validation if provided
			if tt.validate != nil {
				tt.validate(t, opts)
			}
		})
	}
}

func TestDeferredCheckpointClaimCanPublishBeforeSandboxReady(t *testing.T) {
	const stage = "/mnt/envd/claim/.startup-TEST000000"
	processServer := testutils.NewTestRuntimeServer(testutils.TestRuntimeServerOptions{
		RunCommandImmediately: true,
		RunCommandResult:      runtimeclient.RunCommandResult{Exited: true, Stdout: []string{stage + "\n"}},
	})
	defer processServer.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/files" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		processServer.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	claim := &agentsv1alpha1.SandboxClaim{ObjectMeta: metav1.ObjectMeta{Name: "restore", Namespace: "default", UID: "claim"},
		Spec: agentsv1alpha1.SandboxClaimSpec{CheckpointName: "snapshot"}}
	box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "restored", Namespace: claim.Namespace, UID: "box",
		Labels: map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True}, Annotations: map[string]string{
			agentsv1alpha1.AnnotationOwner: string(claim.UID), agentsv1alpha1.AnnotationRuntimeURL: server.URL,
			agentsv1alpha1.AnnotationRuntimeAccessToken: runtimeclient.AccessToken,
			agentsv1alpha1.AnnotationInitRuntimeRequest: `{"skipInit":true,"startupAttempt":{}}`,
		}}, Spec: agentsv1alpha1.SandboxSpec{StartupMode: agentsv1alpha1.StartupModeDeferred},
		Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning, PodInfo: agentsv1alpha1.PodInfo{PodUID: "pod"},
			Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse, Reason: "StartupDeliveryPending"}}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: "pod",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, agentsv1alpha1.GroupVersion.WithKind("Sandbox"))}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "127.0.0.1",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	provider, cli, err := cachetest.NewTestCache(t, box, pod)
	require.NoError(t, err)
	control := NewCommonControl(cli, record.NewFakeRecorder(10), provider, nil).(*commonControl)
	status := &agentsv1alpha1.SandboxClaimStatus{}
	failure, err := control.observeCheckpointClaimReplicas(t.Context(), ClaimArgs{Claim: claim, NewStatus: status}, []agentsv1alpha1.Sandbox{*box}, 1)
	require.NoError(t, err)
	require.Empty(t, failure)
	assert.Zero(t, status.ClaimedReplicas, "publish before Sandbox Ready, but do not count it before Ready is observed")
	stored := &agentsv1alpha1.Sandbox{}
	require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), stored))
	request, err := runtimeclient.GetInitRuntimeRequest(stored)
	require.NoError(t, err)
	require.True(t, request.StartupDelivered)
	assert.NotEmpty(t, stored.Annotations[agentsv1alpha1.AnnotationClaimTime])
}
