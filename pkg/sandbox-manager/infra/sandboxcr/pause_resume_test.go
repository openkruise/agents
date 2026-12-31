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
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/runtime"

	"github.com/openkruise/agents/api/v1alpha1"
	cachepkg "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxstate"
	utestutils "github.com/openkruise/agents/pkg/utils/testutils"
	"github.com/openkruise/agents/pkg/utils/timeout"
	testutils "github.com/openkruise/agents/test/utils"
)

type apiReaderOverrideCache struct {
	cachepkg.Provider
	apiReader ctrl.Reader
	client    ctrl.Client
}

func (c *apiReaderOverrideCache) GetAPIReader() ctrl.Reader {
	if c.apiReader == nil {
		return c.Provider.GetAPIReader()
	}
	return c.apiReader
}

func (c *apiReaderOverrideCache) GetClient() ctrl.Client {
	if c.client == nil {
		return c.Provider.GetClient()
	}
	return c.client
}

func assertTimePtrEqual(t *testing.T, want, got *metav1.Time, msg string) {
	t.Helper()
	if want == nil {
		assert.Nil(t, got, msg)
		return
	}
	require.NotNil(t, got, msg)
	wantTime := timeout.NormalizeTime(want.Time)
	gotTime := timeout.NormalizeTime(got.Time)
	assert.True(t, wantTime.Equal(gotTime), "%s: want=%s got=%s", msg, wantTime, gotTime)
}

func timePtrOrNil(t time.Time) *metav1.Time {
	if t.IsZero() {
		return nil
	}
	return &metav1.Time{Time: timeout.NormalizeTime(t)}
}

func mutateTimeout(ctx context.Context, c ctrl.Client, key types.NamespacedName, opts timeout.Options) error {
	var current v1alpha1.Sandbox
	if err := c.Get(ctx, key, &current); err != nil {
		return err
	}
	modified := current.DeepCopy()
	modified.Spec.PauseTime = timePtrOrNil(opts.PauseTime)
	modified.Spec.ShutdownTime = timePtrOrNil(opts.ShutdownTime)
	return c.Patch(ctx, modified, ctrl.MergeFrom(&current))
}

// TestSandbox_ResumeConcurrent tests concurrent resume operations on the same sandbox
func TestSandbox_ResumeConcurrent(t *testing.T) {
	utestutils.InitLogOutput()
	sandbox := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.LabelSandboxIsClaimed: "true",
			},
			Annotations: map[string]string{},
		},
		Status: v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxPaused,
			PodInfo: v1alpha1.PodInfo{
				PodIP: "10.0.0.1",
			},
		},
		Spec: v1alpha1.SandboxSpec{
			Paused: true,
		},
	}

	// Initialize the sandbox as paused (similar to "resume paused / paused sandbox" test case)
	sandbox.Status.Phase = v1alpha1.SandboxPaused
	sandbox.Status.Conditions = append(sandbox.Status.Conditions, metav1.Condition{
		Type:   string(v1alpha1.SandboxConditionPaused),
		Status: metav1.ConditionTrue,
	})
	state, reason := utils.GetSandboxState(sandbox)
	assert.Equal(t, sandboxstate.Paused, state, reason)

	cache, fc, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	require.NoError(t, cache.Run(t.Context()))
	defer cache.Stop(t.Context())
	CreateSandboxWithStatus(t, fc, sandbox)
	time.Sleep(10 * time.Millisecond)

	// Register sandbox key for wait simulation
	mockMgr := cache.GetMockManager()
	mockMgr.AddWaitReconcileKey(sandbox)

	// Channel to collect results from goroutines
	resultCh := make(chan error, 3)

	start := time.Now()
	// Start three goroutines calling Resume
	for i := 0; i < 3; i++ {
		s := AsSandbox(sandbox, cache)
		go func() {
			err := s.Resume(t.Context(), infra.ResumeOptions{})
			resultCh <- err
		}()
	}

	// After 0.5 seconds, update the sandbox phase to Running and Ready condition to True
	time.AfterFunc(500*time.Millisecond, func() {
		var sbxToUpdate v1alpha1.Sandbox
		if err := fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: sandbox.Name}, &sbxToUpdate); err != nil {
			return
		}
		modified := sbxToUpdate.DeepCopy()
		modified.Status.Phase = v1alpha1.SandboxRunning
		SetSandboxCondition(modified, string(v1alpha1.SandboxConditionReady), metav1.ConditionTrue, "Resume", "")
		_ = fc.Status().Patch(t.Context(), modified, ctrl.MergeFrom(&sbxToUpdate))
	})

	// Wait for all goroutines to complete
	results := make([]error, 3)
	for i := 0; i < 3; i++ {
		results[i] = <-resultCh
	}

	// Check that all goroutines returned nil (no error)
	for i, result := range results {
		if result != nil {
			t.Errorf("Goroutine %d returned error: %v", i, result)
		}
	}

	assert.True(t, time.Since(start) >= 500*time.Millisecond)

	// Verify that the sandbox is in Running state
	var updatedSbx v1alpha1.Sandbox
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "test-sandbox"}, &updatedSbx))
	state, reason = utils.GetSandboxState(&updatedSbx)
	assert.Equal(t, sandboxstate.Running, state, reason)
	assert.False(t, updatedSbx.Spec.Paused)
}

//goland:noinspection GoDeprecation
func TestSandbox_Pause(t *testing.T) {
	utestutils.InitLogOutput()
	tests := []struct {
		name                   string
		initSandbox            func(sbx *v1alpha1.Sandbox)
		expectedState          string
		expectError            string
		expectTimeoutUpdate    bool
		simulatePauseCompleted bool // use time.AfterFunc to simulate underlying pause completion
		useShortTimeout        bool // simulate underlying not completing by using short context timeout
	}{
		{
			name: "pause running sandbox - operation completed successfully",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxRunning
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				})
				sbx.Spec.Paused = false
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Running, state, reason)
			},
			expectedState:          sandboxstate.Paused,
			expectError:            "",
			expectTimeoutUpdate:    true,
			simulatePauseCompleted: true,
		},
		{
			name: "pause running sandbox - underlying operation not completed",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxRunning
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				})
				sbx.Spec.Paused = false
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Running, state, reason)
			},
			expectedState:   "",
			expectError:     "timed out after",
			useShortTimeout: true,
		},
		{
			name: "pause running / available sandbox",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxRunning
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				})
				sbx.Spec.Paused = false
				sbx.OwnerReferences = GetSbsOwnerReference()
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Available, state, reason)
			},
			expectedState: sandboxstate.Available,
			expectError:   "sandbox is not pausable, reason: SandboxStateNotAllowed",
		},
		{
			name: "pause already paused sandbox",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxPaused
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				})
				sbx.Spec.Paused = true
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Paused, state, reason)
			},
			expectedState: sandboxstate.Paused,
			expectError:   "",
		},
		{
			name: "pause killing sandbox",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxTerminating
				sbx.Spec.Paused = false
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Dead, state, reason)
			},
			expectedState: sandboxstate.Dead,
			expectError:   "sandbox is not pausable, reason: SandboxPhaseNotAllowed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := testutils.NewTestRuntimeServer(testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
			})
			defer server.Close()

			now := time.Now()
			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxIsClaimed: "true",
					},
					Annotations: map[string]string{
						v1alpha1.AnnotationRuntimeURL: server.URL,
					},
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxRunning,
					PodInfo: v1alpha1.PodInfo{
						PodIP: "10.0.0.1",
					},
				},
				Spec: v1alpha1.SandboxSpec{
					ShutdownTime: &metav1.Time{Time: now.Add(2 * time.Hour)},
					PauseTime:    &metav1.Time{Time: now.Add(time.Hour)},
				},
			}

			tt.initSandbox(sandbox)

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, sandbox)
			time.Sleep(10 * time.Millisecond)

			s := AsSandbox(sandbox, cache)
			opts := infra.PauseOptions{
				Timeout: &timeout.Options{
					ShutdownTime: now.Add(time.Hour),
					PauseTime:    now.Add(time.Minute),
				},
			}

			if tt.simulatePauseCompleted {
				// The task uses the real cache. Any extra caller-side Get after
				// the write would turn its successful observation into a failure.
				var written atomic.Bool
				c := interceptor.NewClient(fc.(ctrl.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, c ctrl.WithWatch, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
						if written.Load() {
							return assert.AnError
						}
						return c.Get(ctx, key, obj, opts...)
					},
					Update: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, opts ...ctrl.UpdateOption) error {
						err := c.Update(ctx, obj, opts...)
						if err == nil {
							written.Store(true)
						}
						return err
					},
				})
				s.Cache = &apiReaderOverrideCache{Provider: cache, client: c, apiReader: c}
				mockMgr := cache.GetMockManager()
				mockMgr.AddWaitReconcileKey(sandbox)
				modified := s.Sandbox.DeepCopy()
				mergeFrom := ctrl.MergeFrom(s.Sandbox)
				time.AfterFunc(20*time.Millisecond, func() {
					modified.Status.Phase = v1alpha1.SandboxPaused
					SetSandboxCondition(modified, string(v1alpha1.SandboxConditionPaused), metav1.ConditionTrue, "Pause", "Paused by user")
					require.NoError(t, fc.Status().Patch(t.Context(), modified, mergeFrom))
				})
			}

			var pauseCtx context.Context
			var pauseCancel context.CancelFunc
			if tt.useShortTimeout {
				pauseCtx, pauseCancel = context.WithTimeout(t.Context(), 150*time.Millisecond)
			} else {
				pauseCtx, pauseCancel = context.WithTimeout(t.Context(), 5*time.Second)
			}
			defer pauseCancel()

			err = s.Pause(pauseCtx, opts)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}

			require.NoError(t, err)

			state, reason := utils.GetSandboxState(s.Sandbox)
			assert.Equal(t, tt.expectedState, state, reason)
			assert.True(t, s.Sandbox.Spec.Paused)
			if tt.expectTimeoutUpdate && opts.Timeout != nil && !opts.Timeout.ShutdownTime.IsZero() {
				// milliseconds will be removed by k8s
				assert.WithinDuration(t, opts.Timeout.ShutdownTime, s.Sandbox.Spec.ShutdownTime.Time, time.Second)
			}
			if tt.expectTimeoutUpdate && opts.Timeout != nil && !opts.Timeout.PauseTime.IsZero() {
				assert.WithinDuration(t, opts.Timeout.PauseTime, s.Sandbox.Spec.PauseTime.Time, time.Second)
			}
		})
	}
}

func TestSandbox_PauseWritesRetentionWhenUpdateWins(t *testing.T) {
	tests := []struct {
		name         string
		reserveValue string
	}{
		{name: "writes reserve annotation when update wins", reserveValue: "30m"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxIsClaimed: "true",
					},
					Annotations: map[string]string{
						"existing": "kept",
					},
				},
				Spec: v1alpha1.SandboxSpec{
					ShutdownTime: &metav1.Time{Time: now.Add(2 * time.Hour)},
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxRunning,
					Conditions: []metav1.Condition{
						{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
					},
				},
			}
			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, sandbox)
			time.Sleep(10 * time.Millisecond)

			s := AsSandbox(sandbox, cache)
			cache.GetMockManager().AddWaitReconcileKey(sandbox)
			modified := s.Sandbox.DeepCopy()
			mergeFrom := ctrl.MergeFrom(s.Sandbox)
			time.AfterFunc(20*time.Millisecond, func() {
				modified.Status.Phase = v1alpha1.SandboxPaused
				SetSandboxCondition(modified, string(v1alpha1.SandboxConditionPaused), metav1.ConditionTrue, "Pause", "Paused by user")
				require.NoError(t, fc.Status().Patch(t.Context(), modified, mergeFrom))
			})
			pauseCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, s.Pause(pauseCtx, infra.PauseOptions{
				Timeout:         &timeout.Options{ShutdownTime: now.Add(time.Hour)},
				PausedRetention: &tt.reserveValue,
			}))

			var updated v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}, &updated))
			assert.True(t, updated.Spec.Paused)
			assert.Equal(t, "kept", updated.Annotations["existing"])
			assert.Equal(t, tt.reserveValue, updated.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration])
		})
	}
}

func TestSandbox_PauseSkipsSideEffectsWhenLatestAlreadyPaused(t *testing.T) {
	value := "30m"
	tests := []struct {
		name string
		opts infra.PauseOptions
	}{
		{
			name: "does not update timeout when latest already paused",
			opts: infra.PauseOptions{
				Timeout: &timeout.Options{
					ShutdownTime: time.Now().Add(3 * time.Hour),
					PauseTime:    time.Now().Add(90 * time.Minute),
				},
				PausedRetention: &value,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxIsClaimed: "true",
					},
					Annotations: map[string]string{},
				},
				Spec: v1alpha1.SandboxSpec{
					Paused:       false,
					ShutdownTime: &metav1.Time{Time: now.Add(2 * time.Hour)},
					PauseTime:    &metav1.Time{Time: now.Add(time.Hour)},
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxRunning,
					PodInfo: v1alpha1.PodInfo{
						PodIP: "10.0.0.1",
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(v1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					},
				},
			}

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, sandbox)
			time.Sleep(10 * time.Millisecond)

			key := types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}
			var clientGets atomic.Int32
			cacheClient, ok := cache.GetClient().(ctrl.WithWatch)
			require.True(t, ok)
			client := interceptor.NewClient(cacheClient, interceptor.Funcs{
				Get: func(ctx context.Context, c ctrl.WithWatch, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
					if clientGets.Add(1) != 1 {
						return c.Get(ctx, key, obj, opts...)
					}
					var current v1alpha1.Sandbox
					if err := fc.Get(ctx, key, &current); err != nil {
						return err
					}
					modified := current.DeepCopy()
					modified.Spec.Paused = true
					if err := fc.Patch(ctx, modified, ctrl.MergeFrom(&current)); err != nil {
						return err
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			s := AsSandbox(sandbox.DeepCopy(), &apiReaderOverrideCache{
				Provider: cache,
				client:   client,
			})
			mockMgr := cache.GetMockManager()
			mockMgr.AddWaitReconcileKey(sandbox)
			modified := sandbox.DeepCopy()
			mergeFrom := ctrl.MergeFrom(sandbox)
			patchErrCh := make(chan error, 1)
			time.AfterFunc(20*time.Millisecond, func() {
				modified.Status.Phase = v1alpha1.SandboxPaused
				modified.Status.Conditions = []metav1.Condition{
					{Type: string(v1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue, Reason: "Pause"},
				}
				patchErrCh <- fc.Status().Patch(t.Context(), modified, mergeFrom)
			})

			pauseCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, s.Pause(pauseCtx, tt.opts))
			select {
			case err := <-patchErrCh:
				require.NoError(t, err)
			default:
			}

			var updatedSbx v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), key, &updatedSbx))
			assert.True(t, updatedSbx.Spec.Paused)
			require.NotNil(t, updatedSbx.Spec.ShutdownTime)
			require.NotNil(t, updatedSbx.Spec.PauseTime)
			assert.WithinDuration(t, now.Add(2*time.Hour), updatedSbx.Spec.ShutdownTime.Time, time.Second)
			assert.WithinDuration(t, now.Add(time.Hour), updatedSbx.Spec.PauseTime.Time, time.Second)
			_, gotAnnotation := updatedSbx.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration]
			assert.False(t, gotAnnotation)
		})
	}
}

func TestSandbox_PauseRetryRejectsExpiredDeadline(t *testing.T) {
	cache, fc, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	require.NoError(t, cache.Run(t.Context()))
	defer cache.Stop(t.Context())
	sandbox := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "pause-retry", Namespace: "default"},
		Status:     v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxRunning},
	}
	SetSandboxCondition(sandbox, string(v1alpha1.SandboxConditionReady), metav1.ConditionTrue, "Ready", "")
	CreateSandboxWithStatus(t, fc, sandbox)
	key := ctrl.ObjectKeyFromObject(sandbox)
	expired := timeout.Options{ShutdownTime: time.Now().Add(-time.Minute)}
	cacheClient := cache.GetClient().(ctrl.WithWatch)
	updateAttempts := 0
	client := interceptor.NewClient(cacheClient, interceptor.Funcs{
		Update: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, opts ...ctrl.UpdateOption) error {
			updateAttempts++
			if updateAttempts == 1 {
				// A concurrent deadline update wins the first write.
				if err := mutateTimeout(ctx, fc, key, expired); err != nil {
					return err
				}
				return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("sandboxes").GroupResource(), key.Name, fmt.Errorf("deadline changed"))
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	s := AsSandbox(sandbox, &apiReaderOverrideCache{Provider: cache, client: client})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	err = s.Pause(ctx, infra.PauseOptions{Timeout: &timeout.Options{ShutdownTime: time.Now().Add(time.Hour)}})
	require.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
	require.ErrorContains(t, err, "ShutdownTimeReached")
	assert.Equal(t, 1, updateAttempts)
	var stored v1alpha1.Sandbox
	require.NoError(t, fc.Get(ctx, key, &stored))
	assert.False(t, stored.Spec.Paused)
	assertTimePtrEqual(t, timePtrOrNil(expired.ShutdownTime), stored.Spec.ShutdownTime, "concurrent deadline")
}

func TestSandbox_PauseWaitRejectsLifecycleConflict(t *testing.T) {
	tests := []struct {
		name   string
		change func(context.Context, ctrl.Client, *v1alpha1.Sandbox) error
		reason string
	}{
		{
			name: "expired",
			change: func(ctx context.Context, client ctrl.Client, sandbox *v1alpha1.Sandbox) error {
				sandbox.Spec.ShutdownTime = timePtrOrNil(time.Now().Add(-time.Minute))
				return client.Update(ctx, sandbox)
			},
			reason: "ShutdownTimeReached",
		},
		{
			name: "deletion started",
			change: func(ctx context.Context, client ctrl.Client, sandbox *v1alpha1.Sandbox) error {
				return client.Delete(ctx, sandbox)
			},
			reason: "SandboxIsTerminating",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "pause-wait-conflict",
					Namespace:  "default",
					Finalizers: []string{"agents.kruise.io/test"},
				},
				Spec:   v1alpha1.SandboxSpec{ShutdownTime: timePtrOrNil(time.Now().Add(time.Hour))},
				Status: v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxRunning},
			}
			SetSandboxCondition(sandbox, string(v1alpha1.SandboxConditionReady), metav1.ConditionTrue, "Ready", "")
			CreateSandboxWithStatus(t, fc, sandbox)

			writeCompleted := false
			client := interceptor.NewClient(cache.GetClient().(ctrl.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, opts ...ctrl.UpdateOption) error {
					if err := c.Update(ctx, obj, opts...); err != nil {
						return err
					}
					writeCompleted = true
					require.NoError(t, tt.change(ctx, fc, obj.(*v1alpha1.Sandbox).DeepCopy()))
					return nil
				},
			})
			s := AsSandbox(sandbox, &apiReaderOverrideCache{Provider: cache, client: client})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err = s.Pause(ctx, infra.PauseOptions{})
			require.True(t, writeCompleted)
			require.ErrorContains(t, err, tt.reason)
			require.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
			var conflict *cachepkg.SandboxPauseConflictError
			require.ErrorAs(t, err, &conflict)
			assert.Equal(t, tt.reason, conflict.Reason)
			var stored v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), ctrl.ObjectKeyFromObject(sandbox), &stored))
			assert.True(t, stored.Spec.Paused)
		})
	}
}

func TestSandbox_PauseWaitUsesPostWriteDeadline(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprintf("currentDeadlineExpired=%t", expired), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before := &v1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{Name: "pause-retention", Namespace: "default", ResourceVersion: "10"},
					Spec:       v1alpha1.SandboxSpec{ShutdownTime: timePtrOrNil(time.Now().Add(time.Second))},
					Status:     v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxRunning},
				}
				SetSandboxCondition(before, string(v1alpha1.SandboxConditionReady), metav1.ConditionTrue, "Ready", "")
				// Keep the waiter's informer at the pre-write version while the API accepts the extension.
				informer, _, err := cachetest.NewTestCache(t, before.DeepCopy())
				require.NoError(t, err)
				_, api, err := cachetest.NewTestCache(t, before.DeepCopy())
				require.NoError(t, err)
				s := AsSandbox(before, &apiReaderOverrideCache{Provider: informer, apiReader: api, client: api})
				extended := time.Now().Add(time.Hour)
				done := make(chan error, 1)
				go func() {
					done <- s.Pause(t.Context(), infra.PauseOptions{Timeout: &timeout.Options{ShutdownTime: extended}})
				}()
				synctest.Wait()
				value, found := informer.GetWaitHooks().Load(cacheutils.WaitHookKey(before))
				require.True(t, found)
				entry := value.(*cacheutils.WaitEntry[*v1alpha1.Sandbox])
				time.Sleep(2 * time.Second)
				entry.RequestRead()
				synctest.Wait()
				entry.Observe(before)
				select {
				case err := <-done:
					t.Fatalf("pre-write deadline completed Pause: %v", err)
				default:
				}

				var current v1alpha1.Sandbox
				require.NoError(t, api.Get(t.Context(), ctrl.ObjectKeyFromObject(before), &current))
				require.True(t, current.Spec.Paused)
				assertTimePtrEqual(t, timePtrOrNil(extended), current.Spec.ShutdownTime, "extended deadline")
				if expired {
					current.Spec.ShutdownTime = before.Spec.ShutdownTime
					require.NoError(t, api.Update(t.Context(), &current))
				} else {
					current.Status.Phase = v1alpha1.SandboxPaused
					SetSandboxCondition(&current, string(v1alpha1.SandboxConditionPaused), metav1.ConditionTrue, "DeletePod", "")
					require.NoError(t, api.Status().Update(t.Context(), &current))
				}
				entry.Observe(&current)
				err = <-done
				if expired {
					require.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
					require.ErrorContains(t, err, "ShutdownTimeReached")
				} else {
					require.NoError(t, err)
					require.Equal(t, current.ResourceVersion, s.ResourceVersion)
				}
			})
		})
	}
}

func TestSandbox_PauseRefreshesBeforePreconditionChecks(t *testing.T) {
	tests := []struct {
		name string
	}{
		{
			name: "local running wrapper treats latest paused sandbox as already paused",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			latest := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxIsClaimed: "true",
					},
					Annotations: map[string]string{},
				},
				Spec: v1alpha1.SandboxSpec{
					Paused: true,
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxPaused,
					Conditions: []metav1.Condition{
						{
							Type:   string(v1alpha1.SandboxConditionPaused),
							Status: metav1.ConditionTrue,
						},
					},
				},
			}
			local := latest.DeepCopy()
			local.Spec.Paused = false
			local.Status.Phase = v1alpha1.SandboxRunning
			local.Status.Conditions = []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			}

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, latest)
			time.Sleep(10 * time.Millisecond)

			s := AsSandbox(local, cache)
			err = s.Pause(t.Context(), infra.PauseOptions{})
			require.NoError(t, err)

			var updatedSbx v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: latest.Namespace, Name: latest.Name}, &updatedSbx))
			assert.True(t, updatedSbx.Spec.Paused)
		})
	}
}

func TestSandbox_PauseAlreadyPausedShortCircuitsWithActiveResumeWaitHook(t *testing.T) {
	sandbox := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.LabelSandboxIsClaimed: "true",
			},
			Annotations: map[string]string{},
		},
		Spec: v1alpha1.SandboxSpec{
			Paused: true,
		},
		Status: v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxPaused,
			Conditions: []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				},
			},
		},
	}

	cache, fc, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	require.NoError(t, cache.Run(t.Context()))
	defer cache.Stop(t.Context())
	CreateSandboxWithStatus(t, fc, sandbox)
	time.Sleep(10 * time.Millisecond)

	waitCtx, waitCancel := context.WithCancel(t.Context())
	defer waitCancel()
	waitDone := make(chan error, 1)
	go func() {
		task, taskErr := cache.NewSandboxResumeTask(waitCtx, sandbox)
		if taskErr != nil {
			waitDone <- taskErr
			return
		}
		defer task.Release()
		waitDone <- task.Wait(time.Hour)
	}()

	key := cacheutils.WaitHookKey[*v1alpha1.Sandbox](sandbox)
	require.Eventually(t, func() bool {
		_, exists := cache.GetWaitHooks().Load(key)
		return exists
	}, 2*time.Second, 10*time.Millisecond)

	s := AsSandbox(sandbox, cache)
	err = s.Pause(t.Context(), infra.PauseOptions{})
	require.NoError(t, err)

	// Synthetic guard: production should not leave a Resume hook after the sandbox is already paused.
	val, ok := cache.GetWaitHooks().Load(key)
	require.True(t, ok)
	entry := val.(*cacheutils.WaitEntry[*v1alpha1.Sandbox])
	assert.Equal(t, cacheutils.WaitActionResume, entry.Action)
	waitCancel()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("resume wait hook did not release")
	}
}

func TestSandbox_PauseConflictsWithActiveResumeWaitHookBeforeMutation(t *testing.T) {
	tests := []struct {
		name              string
		initialSpecPaused bool
		expectError       string
	}{
		{
			name:              "active resume hook rejects pause without mutating spec paused",
			initialSpecPaused: false,
			expectError:       "another action(Resume)'s wait task already exists",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxIsClaimed: "true",
					},
					Annotations: map[string]string{},
				},
				Spec: v1alpha1.SandboxSpec{
					Paused: tt.initialSpecPaused,
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxRunning,
					Conditions: []metav1.Condition{
						{
							Type:   string(v1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					},
				},
			}

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, sandbox)
			time.Sleep(10 * time.Millisecond)

			resumeTask, taskErr := cache.NewSandboxResumeTask(t.Context(), sandbox)
			require.NoError(t, taskErr)
			defer resumeTask.Release()

			s := AsSandbox(sandbox, cache)
			err = s.Pause(t.Context(), infra.PauseOptions{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectError)

			var updatedSbx v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}, &updatedSbx))
			assert.Equal(t, tt.initialSpecPaused, updatedSbx.Spec.Paused)
		})
	}
}

//goland:noinspection GoDeprecation
func TestSandbox_Resume(t *testing.T) {
	utestutils.InitLogOutput()
	tests := []struct {
		name                    string
		initSandbox             func(sbx *v1alpha1.Sandbox)
		expectedState           string
		expectError             string
		initErrCode             int
		withInitRuntime         bool
		simulateResumeCompleted bool // use time.AfterFunc to simulate underlying resume completion
		useShortTimeout         bool // simulate underlying not completing by using short context timeout
		withEmbeddedTemplate    bool // seed spec.embeddedSandboxTemplate and assert the resume patch preserves it
	}{
		{
			name: "resume paused sandbox - operation completed successfully",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxPaused
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				})
				sbx.Spec.Paused = true
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Paused, state, reason)
			},
			expectedState:           sandboxstate.Running,
			expectError:             "",
			simulateResumeCompleted: true,
		},
		{
			name: "resume paused sandbox preserves embedded template",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxPaused
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				})
				sbx.Spec.Paused = true
				// The gateway informer cache strips the embedded template
				// (#724); the resume patch must not erase it on the API
				// server while unpausing.
				sbx.Spec.EmbeddedSandboxTemplate = v1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx:latest"}}},
					},
				}
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Paused, state, reason)
			},
			expectedState:           sandboxstate.Running,
			expectError:             "",
			simulateResumeCompleted: true,
			withEmbeddedTemplate:    true,
		},
		{
			name: "resume paused sandbox - underlying operation not completed",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxPaused
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				})
				sbx.Spec.Paused = true
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Paused, state, reason)
			},
			expectedState:   "",
			expectError:     "timed out after",
			useShortTimeout: true,
		},
		{
			name: "resume paused sandbox with init runtime success",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxPaused
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				})
				sbx.Spec.Paused = true
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Paused, state, reason)
			},
			expectedState:           sandboxstate.Running,
			expectError:             "",
			initErrCode:             0,
			withInitRuntime:         true,
			simulateResumeCompleted: true,
		},
		{
			name: "resume paused sandbox with init runtime 401 (ReInit success)",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxPaused
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				})
				sbx.Spec.Paused = true
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Paused, state, reason)
			},
			expectedState:           sandboxstate.Running,
			expectError:             "",
			initErrCode:             401,
			withInitRuntime:         true,
			simulateResumeCompleted: true,
		},
		{
			name: "resume paused sandbox with controller post-resume init failure (runtime 500)",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxPaused
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				})
				sbx.Spec.Paused = true
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Paused, state, reason)
			},
			// When controller's Initialize fails (e.g. runtime returns 500), it sets
			// PostResumeInit=False and does NOT set Ready=True. E2B Resume times out
			// because NewSandboxResumeTask gates on Ready=True.
			expectedState:   "",
			expectError:     "timed out after",
			initErrCode:     500,
			withInitRuntime: true,
			useShortTimeout: true,
		},
		{
			name: "resume pausing sandbox",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxPaused
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionFalse,
				})
				sbx.Spec.Paused = true
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Paused, state, reason)
			},
			expectedState: "",
			expectError:   "sandbox is not resumable, reason: SandboxIsPausing",
		},
		{
			name: "resume already running sandbox",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxRunning
				sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				})
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Running, state, reason)
			},
			expectedState: sandboxstate.Running,
			expectError:   "",
		},
		{
			name: "resume killing sandbox",
			initSandbox: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxTerminating
				sbx.Spec.Paused = true
				state, reason := utils.GetSandboxState(sbx)
				assert.Equal(t, sandboxstate.Dead, state, reason)
			},
			expectedState: "",
			expectError:   "sandbox is not resumable, reason: SandboxPhaseNotAllowed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shutdownTime := time.Now().Add(2 * time.Hour)
			pauseTime := time.Now().Add(1 * time.Hour)
			serverOpts := testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
				InitErrCode:           tt.initErrCode,
			}
			server := testutils.NewTestRuntimeServer(serverOpts)
			defer server.Close()

			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxIsClaimed: "true",
					},
					Annotations: map[string]string{
						v1alpha1.AnnotationRuntimeURL: server.URL,
					},
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxRunning,
					PodInfo: v1alpha1.PodInfo{
						PodIP: "10.0.0.1",
					},
				},
				Spec: v1alpha1.SandboxSpec{
					ShutdownTime: &metav1.Time{Time: shutdownTime},
					PauseTime:    &metav1.Time{Time: pauseTime},
				},
			}

			if tt.withInitRuntime {
				initRuntimeOpts := config.InitRuntimeOptions{
					EnvVars: map[string]string{
						"TEST_VAR": "test_value",
					},
					AccessToken: "test-token",
				}
				initRuntimeJSON, err := json.Marshal(initRuntimeOpts)
				require.NoError(t, err)
				sandbox.Annotations[v1alpha1.AnnotationInitRuntimeRequest] = string(initRuntimeJSON)
			}

			tt.initSandbox(sandbox)

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, sandbox)
			time.Sleep(10 * time.Millisecond)

			s := AsSandbox(sandbox, cache)

			if tt.simulateResumeCompleted {
				// Register sandbox key for wait simulation
				mockMgr := cache.GetMockManager()
				mockMgr.AddWaitReconcileKey(sandbox)
				modified := s.Sandbox.DeepCopy()
				mergeFrom := ctrl.MergeFrom(s.Sandbox)
				time.AfterFunc(20*time.Millisecond, func() {
					modified.Status.Phase = v1alpha1.SandboxRunning
					modified.Status.Conditions = []metav1.Condition{
						{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "Resume"},
					}
					_ = fc.Status().Patch(t.Context(), modified, mergeFrom)
				})
			}

			var resumeCtx context.Context
			var resumeCancel context.CancelFunc
			if tt.useShortTimeout {
				resumeCtx, resumeCancel = context.WithTimeout(t.Context(), 150*time.Millisecond)
			} else {
				resumeCtx, resumeCancel = context.WithTimeout(t.Context(), 5*time.Second)
			}
			defer resumeCancel()

			err = s.Resume(resumeCtx, infra.ResumeOptions{})

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}

			require.NoError(t, err)
			var updatedSbx v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "test-sandbox"}, &updatedSbx))

			state, reason := utils.GetSandboxState(&updatedSbx)
			assert.Equal(t, tt.expectedState, state, reason)
			assert.False(t, updatedSbx.Spec.Paused)
			require.NotNil(t, updatedSbx.Spec.ShutdownTime)
			require.NotNil(t, updatedSbx.Spec.PauseTime)
			assert.WithinDuration(t, shutdownTime, updatedSbx.Spec.ShutdownTime.Time, time.Second)
			assert.WithinDuration(t, pauseTime, updatedSbx.Spec.PauseTime.Time, time.Second)
			if tt.withEmbeddedTemplate {
				require.NotNil(t, updatedSbx.Spec.Template,
					"resume patch must not erase the inline template")
				require.Len(t, updatedSbx.Spec.Template.Spec.Containers, 1)
				assert.Equal(t, "main", updatedSbx.Spec.Template.Spec.Containers[0].Name)
				assert.Equal(t, "nginx:latest", updatedSbx.Spec.Template.Spec.Containers[0].Image)
			}
		})
	}
}

func TestSandbox_ResumeConflictsWithActivePauseWaitHook(t *testing.T) {
	sandbox := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.LabelSandboxIsClaimed: "true",
			},
			Annotations: map[string]string{},
		},
		Spec: v1alpha1.SandboxSpec{
			Paused: false,
		},
		Status: v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			},
		},
	}

	cache, fc, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	require.NoError(t, cache.Run(t.Context()))
	defer cache.Stop(t.Context())
	CreateSandboxWithStatus(t, fc, sandbox)
	time.Sleep(10 * time.Millisecond)

	waitCtx, waitCancel := context.WithCancel(t.Context())
	defer waitCancel()
	waitDone := make(chan error, 1)
	go func() {
		task, taskErr := cache.NewSandboxPauseTask(waitCtx, sandbox)
		if taskErr != nil {
			waitDone <- taskErr
			return
		}
		defer task.Release()
		waitDone <- task.Wait(time.Hour)
	}()

	key := cacheutils.WaitHookKey[*v1alpha1.Sandbox](sandbox)
	require.Eventually(t, func() bool {
		_, exists := cache.GetWaitHooks().Load(key)
		return exists
	}, 2*time.Second, 10*time.Millisecond)

	s := AsSandbox(sandbox, cache)
	err = s.Resume(t.Context(), infra.ResumeOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "another action(Pause)'s wait task already exists")

	waitCancel()
	select {
	case waitErr := <-waitDone:
		require.Error(t, waitErr)
	case <-time.After(2 * time.Second):
		t.Fatal("pause wait hook did not release")
	}
	_, exists := cache.GetWaitHooks().Load(key)
	assert.False(t, exists)
}

func TestSandbox_ResumeConflictsWithActivePauseWaitHookBeforeMutation(t *testing.T) {
	tests := []struct {
		name              string
		initialSpecPaused bool
		expectError       string
	}{
		{
			name:              "active pause hook rejects resume without mutating spec paused",
			initialSpecPaused: true,
			expectError:       "another action(Pause)'s wait task already exists",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxIsClaimed: "true",
					},
					Annotations: map[string]string{},
				},
				Spec: v1alpha1.SandboxSpec{
					Paused: tt.initialSpecPaused,
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxPaused,
					PodInfo: v1alpha1.PodInfo{
						PodIP: "10.0.0.1",
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(v1alpha1.SandboxConditionPaused),
							Status: metav1.ConditionTrue,
						},
					},
				},
			}

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, sandbox)
			time.Sleep(10 * time.Millisecond)

			pauseTask, taskErr := cache.NewSandboxPauseTask(t.Context(), sandbox)
			require.NoError(t, taskErr)
			defer pauseTask.Release()

			s := AsSandbox(sandbox, cache)
			err = s.Resume(t.Context(), infra.ResumeOptions{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.expectError)

			var updatedSbx v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}, &updatedSbx))
			assert.Equal(t, tt.initialSpecPaused, updatedSbx.Spec.Paused)
		})
	}
}

func TestSandbox_ResumeRequiresObservedVersion(t *testing.T) {
	observed := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "paused", UID: "original", ResourceVersion: "10"},
		Spec:       v1alpha1.SandboxSpec{Paused: true},
		Status: v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxPaused,
			Conditions: []metav1.Condition{
				{Type: string(v1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue},
			},
		},
	}
	// A newer version already exists before Resume starts. Neither the initial
	// read nor a conflict retry may apply options computed from version 10 to it.
	latest := observed.DeepCopy()
	latest.ResourceVersion = "11"
	provider, client, err := cachetest.NewTestCache(t, latest)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err = AsSandbox(observed, provider).Resume(ctx, infra.ResumeOptions{
		OpenKruise: infra.OpenKruiseResumeOptions{RequireObservedVersion: true},
		Timeout:    &timeout.Options{PauseTime: time.Now().Add(time.Hour)},
	})
	require.True(t, apierrors.IsConflict(err), "expected a version conflict, got %v", err)
	require.NoError(t, client.Get(ctx, ctrl.ObjectKeyFromObject(observed), latest))
	assert.True(t, latest.Spec.Paused)
	assert.Nil(t, latest.Spec.PauseTime)
}

func TestSandbox_ResumeRefreshesBeforePreconditionChecksAndUpdatesLatest(t *testing.T) {
	tests := []struct {
		name string
	}{
		{
			name: "local running wrapper resumes latest paused sandbox",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			latest := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxIsClaimed: "true",
					},
					Annotations: map[string]string{},
				},
				Spec: v1alpha1.SandboxSpec{
					Paused: true,
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxPaused,
					PodInfo: v1alpha1.PodInfo{
						PodIP: "10.0.0.1",
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(v1alpha1.SandboxConditionPaused),
							Status: metav1.ConditionTrue,
						},
					},
				},
			}
			local := latest.DeepCopy()
			local.Spec.Paused = false
			local.Status.Phase = v1alpha1.SandboxRunning
			local.Status.Conditions = []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
				},
			}

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, latest)
			time.Sleep(10 * time.Millisecond)

			s := AsSandbox(local, cache)
			mockMgr := cache.GetMockManager()
			mockMgr.AddWaitReconcileKey(latest)
			patchErrCh := make(chan error, 1)
			time.AfterFunc(20*time.Millisecond, func() {
				var current v1alpha1.Sandbox
				if err := fc.Get(t.Context(), types.NamespacedName{Namespace: latest.Namespace, Name: latest.Name}, &current); err != nil {
					patchErrCh <- err
					return
				}
				modified := current.DeepCopy()
				modified.Status.Phase = v1alpha1.SandboxRunning
				modified.Status.Conditions = []metav1.Condition{
					{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "Resume"},
				}
				patchErrCh <- fc.Status().Patch(t.Context(), modified, ctrl.MergeFrom(&current))
			})

			resumeCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, s.Resume(resumeCtx, infra.ResumeOptions{}))
			select {
			case err := <-patchErrCh:
				require.NoError(t, err)
			default:
			}

			var updatedSbx v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: latest.Namespace, Name: latest.Name}, &updatedSbx))
			assert.False(t, updatedSbx.Spec.Paused)
			state, reason := utils.GetSandboxState(&updatedSbx)
			assert.Equal(t, sandboxstate.Running, state, reason)
		})
	}
}

func TestSandbox_ResumeAllowsAlreadyResumedLatestForStalePausedWrapper(t *testing.T) {
	tests := []struct {
		name     string
		reclaim  bool
		replaced bool
	}{
		{
			name: "local paused wrapper treats latest running sandbox as already resumed",
		},
		{name: "stale Reclaim pause conflicts with a completed resume", reclaim: true},
		{name: "stale Reclaim pause cannot resume a replacement", reclaim: true, replaced: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			latest := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					UID:       "original-uid",
					Labels: map[string]string{
						v1alpha1.LabelSandboxIsClaimed: "true",
					},
					Annotations: map[string]string{},
				},
				Spec: v1alpha1.SandboxSpec{
					Paused: false,
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxRunning,
					PodInfo: v1alpha1.PodInfo{
						PodIP: "10.0.0.1",
					},
					Conditions: []metav1.Condition{
						{
							Type:   string(v1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					},
				},
			}
			local := latest.DeepCopy()
			local.Spec.Paused = true
			local.Status.Phase = v1alpha1.SandboxPaused
			local.Status.Conditions = []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				},
			}

			if tt.reclaim {
				local.Spec.PauseStrategy = &v1alpha1.PauseStrategy{Type: v1alpha1.PauseStrategyReclaim}
				local.Status.Conditions[0].Reason = v1alpha1.SandboxPausedReasonReclaimPauseSucceed
				local.ResourceVersion = "1"
				if tt.replaced {
					latest.UID = "replacement-uid"
				}
			}

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, latest)
			time.Sleep(10 * time.Millisecond)

			s := AsSandbox(local, cache)
			if tt.reclaim {
				// Keep the resume waiter on the old pause even after the API reports Ready.
				informer, _, err := cachetest.NewTestCache(t, local.DeepCopy())
				require.NoError(t, err)
				s.Cache = &apiReaderOverrideCache{Provider: informer, apiReader: fc, client: fc}
			}
			resumeCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err = s.Resume(resumeCtx, infra.ResumeOptions{})
			if tt.replaced {
				require.ErrorIs(t, err, claim.ErrSandboxIdentityChanged)
				assert.Equal(t, local.UID, s.UID)
				return
			}
			require.NoError(t, err)

			var updatedSbx v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: latest.Namespace, Name: latest.Name}, &updatedSbx))
			assert.False(t, updatedSbx.Spec.Paused)
			assert.Equal(t, latest.ResourceVersion, updatedSbx.ResourceVersion)
			assert.Equal(t, latest.ResourceVersion, s.ResourceVersion)
			state, reason := utils.GetSandboxState(&updatedSbx)
			assert.Equal(t, sandboxstate.Running, state, reason)

			require.NoError(t, fc.Delete(t.Context(), &updatedSbx))
			replacement := latest.DeepCopy()
			replacement.UID = "replacement-uid"
			replacement.ResourceVersion = ""
			require.NoError(t, fc.Create(t.Context(), replacement))
			require.Eventually(t, func() bool {
				var observed v1alpha1.Sandbox
				err := cache.GetClient().Get(t.Context(), ctrl.ObjectKeyFromObject(replacement), &observed)
				return err == nil && observed.UID == replacement.UID
			}, time.Second, 10*time.Millisecond)

			_, err = s.GetRoute(t.Context())
			require.ErrorIs(t, err, claim.ErrSandboxIdentityChanged)
			assert.Equal(t, latest.UID, s.UID)
		})
	}
}

func TestSandbox_ResumeSkipsPostResumeOperationsWhenLatestAlreadyUnpaused(t *testing.T) {
	tests := []struct {
		name string
		opts infra.ResumeOptions
	}{
		{
			name: "skips post-resume operations when latest spec is already unpaused",
			opts: infra.ResumeOptions{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var initCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/init" {
					http.NotFound(w, r)
					return
				}
				initCalls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()

			initRuntimeOpts := config.InitRuntimeOptions{
				EnvVars: map[string]string{
					"TEST_VAR": "test_value",
				},
				AccessToken: "test-token",
			}
			initRuntimeJSON, err := json.Marshal(initRuntimeOpts)
			require.NoError(t, err)

			shutdownTime := time.Now().Add(2 * time.Hour)
			pauseTime := time.Now().Add(time.Hour)
			latest := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxIsClaimed: "true",
					},
					Annotations: map[string]string{
						v1alpha1.AnnotationRuntimeURL:         server.URL,
						v1alpha1.AnnotationInitRuntimeRequest: string(initRuntimeJSON),
					},
				},
				Spec: v1alpha1.SandboxSpec{
					Paused:       false,
					ShutdownTime: &metav1.Time{Time: shutdownTime},
					PauseTime:    &metav1.Time{Time: pauseTime},
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxPaused,
					Conditions: []metav1.Condition{
						{
							Type:   string(v1alpha1.SandboxConditionPaused),
							Status: metav1.ConditionTrue,
						},
					},
				},
			}
			local := latest.DeepCopy()
			local.Spec.Paused = true

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, latest)
			time.Sleep(10 * time.Millisecond)

			s := AsSandbox(local, cache)
			mockMgr := cache.GetMockManager()
			mockMgr.AddWaitReconcileKey(latest)
			patchErrCh := make(chan error, 1)
			time.AfterFunc(20*time.Millisecond, func() {
				var current v1alpha1.Sandbox
				if err := fc.Get(t.Context(), types.NamespacedName{Namespace: latest.Namespace, Name: latest.Name}, &current); err != nil {
					patchErrCh <- err
					return
				}
				modified := current.DeepCopy()
				modified.Status.Phase = v1alpha1.SandboxRunning
				modified.Status.Conditions = []metav1.Condition{
					{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "Resume"},
				}
				patchErrCh <- fc.Status().Patch(t.Context(), modified, ctrl.MergeFrom(&current))
			})

			resumeCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, s.Resume(resumeCtx, tt.opts))
			select {
			case err := <-patchErrCh:
				require.NoError(t, err)
			default:
			}

			var updatedSbx v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: latest.Namespace, Name: latest.Name}, &updatedSbx))
			assert.False(t, updatedSbx.Spec.Paused)
			assert.Equal(t, int32(0), initCalls.Load())
		})
	}
}

func TestSandbox_ResumePreservesTimeoutOnError(t *testing.T) {
	shutdownTime := time.Now().Add(2 * time.Hour)
	pauseTime := time.Now().Add(1 * time.Hour)
	sandbox := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.LabelSandboxIsClaimed: "true",
			},
		},
		Spec: v1alpha1.SandboxSpec{
			Paused:       true,
			ShutdownTime: &metav1.Time{Time: shutdownTime},
			PauseTime:    &metav1.Time{Time: pauseTime},
		},
		Status: v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxPaused,
			Conditions: []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				},
			},
		},
	}

	cache, fc, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	require.NoError(t, cache.Run(t.Context()))
	defer cache.Stop(t.Context())
	CreateSandboxWithStatus(t, fc, sandbox)
	time.Sleep(10 * time.Millisecond)

	s := AsSandbox(sandbox, cache)
	resumeCtx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	err = s.Resume(resumeCtx, infra.ResumeOptions{})
	require.Error(t, err)

	var updatedSbx v1alpha1.Sandbox
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "test-sandbox"}, &updatedSbx))
	assert.False(t, updatedSbx.Spec.Paused)
	require.NotNil(t, updatedSbx.Spec.ShutdownTime)
	require.NotNil(t, updatedSbx.Spec.PauseTime)
	assert.WithinDuration(t, shutdownTime, updatedSbx.Spec.ShutdownTime.Time, time.Second)
	assert.WithinDuration(t, pauseTime, updatedSbx.Spec.PauseTime.Time, time.Second)
}

// TestSandbox_ResumeMutatorAtomicity verifies Resume() writes Spec.Paused=false
// and the placeholder timeout in the same Update payload across timeout
// shapes (real / nil / never-timeout / pausetime-only) and across the
// winner/loser branches of the first-writer-wins guard.
func TestSandbox_ResumeMutatorAtomicity(t *testing.T) {
	utestutils.InitLogOutput()

	now := time.Now().UTC().Truncate(time.Second)
	realPauseAt := metav1.NewTime(now.Add(10 * time.Minute))
	realShutdownAt := metav1.NewTime(now.Add(30 * 24 * time.Hour))
	stalePauseAt := metav1.NewTime(now.Add(-1 * time.Minute))

	type expected struct {
		paused       bool
		pauseTime    *metav1.Time // nil means "must be nil"
		shutdownTime *metav1.Time
	}

	cases := []struct {
		name           string
		initialPaused  bool
		reclaim        bool
		initialPauseAt *metav1.Time
		initialShutAt  *metav1.Time
		optsTimeout    *timeout.Options
		want           expected
	}{
		{
			name:           "winner-with-realTimeout",
			initialPaused:  true,
			initialPauseAt: &stalePauseAt,
			initialShutAt:  &realShutdownAt,
			optsTimeout: &timeout.Options{
				PauseTime:    realPauseAt.Time,
				ShutdownTime: realShutdownAt.Time,
			},
			want: expected{paused: false, pauseTime: &realPauseAt, shutdownTime: &realShutdownAt},
		},
		{
			name:          "confirmed Reclaim pause uses the observed version",
			initialPaused: true, reclaim: true,
			initialPauseAt: &stalePauseAt, initialShutAt: &realShutdownAt,
			optsTimeout: &timeout.Options{PauseTime: realPauseAt.Time, ShutdownTime: realShutdownAt.Time},
			want:        expected{pauseTime: &realPauseAt, shutdownTime: &realShutdownAt},
		},
		{
			name:           "winner-no-placeholder",
			initialPaused:  true,
			initialPauseAt: &stalePauseAt,
			initialShutAt:  &realShutdownAt,
			optsTimeout:    nil,
			want:           expected{paused: false, pauseTime: &stalePauseAt, shutdownTime: &realShutdownAt},
		},
		{
			name:           "loser-already-flipped",
			initialPaused:  false,
			initialPauseAt: &realPauseAt,
			initialShutAt:  &realShutdownAt,
			optsTimeout: &timeout.Options{
				PauseTime:    now.Add(5 * time.Minute),
				ShutdownTime: now.Add(20 * time.Minute),
			},
			want: expected{paused: false, pauseTime: &realPauseAt, shutdownTime: &realShutdownAt},
		},
		{
			name:           "never-timeout",
			initialPaused:  true,
			initialPauseAt: nil,
			initialShutAt:  nil,
			optsTimeout:    &timeout.Options{}, // zero PauseTime, zero ShutdownTime
			want:           expected{paused: false, pauseTime: nil, shutdownTime: nil},
		},
		{
			name:           "pausetime-only",
			initialPaused:  true,
			initialPauseAt: &stalePauseAt,
			initialShutAt:  nil,
			optsTimeout: &timeout.Options{
				PauseTime: realPauseAt.Time,
				// ShutdownTime left zero
			},
			want: expected{paused: false, pauseTime: &realPauseAt, shutdownTime: nil},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Winners (initialPaused=true): Phase=Paused + ConditionPaused so
			// IsSandboxResumable passes and the mutator runs (released by the
			// Ready-flip AfterFunc below). Losers (initialPaused=false):
			// Phase=Running + ConditionReady so Resume() hits the
			// "sandbox is already resumed" early-return before the patch.
			phase := v1alpha1.SandboxPaused
			conds := []metav1.Condition{
				{Type: string(v1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue, Reason: "Paused"},
			}
			if !tc.initialPaused {
				phase = v1alpha1.SandboxRunning
				conds = []metav1.Condition{
					{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "Ready"},
				}
			}

			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels:    map[string]string{v1alpha1.LabelSandboxIsClaimed: "true"},
				},
				Spec: v1alpha1.SandboxSpec{
					Paused:       tc.initialPaused,
					PauseTime:    tc.initialPauseAt,
					ShutdownTime: tc.initialShutAt,
				},
				Status: v1alpha1.SandboxStatus{
					Phase:      phase,
					Conditions: conds,
				},
			}

			if tc.reclaim {
				sandbox.UID = "reclaim-uid"
				sandbox.Spec.PauseStrategy = &v1alpha1.PauseStrategy{Type: v1alpha1.PauseStrategyReclaim}
				sandbox.Status.Conditions[0].Reason = v1alpha1.SandboxPausedReasonReclaimPauseSucceed
			}

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, sandbox)
			time.Sleep(10 * time.Millisecond)

			// Winner-only: release the resumeTask.Wait so Resume() returns.
			if tc.initialPaused {
				cache.GetMockManager().AddWaitReconcileKey(sandbox)
				time.AfterFunc(20*time.Millisecond, func() {
					modified := sandbox.DeepCopy()
					modified.Status.Phase = v1alpha1.SandboxRunning
					modified.Status.Conditions = []metav1.Condition{
						{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "Ready"},
					}
					_ = fc.Status().Patch(t.Context(), modified, ctrl.MergeFrom(sandbox))
				})
			}

			// Intercept Patch calls to capture the payload that crossed the wire.
			var patchPayloads []*v1alpha1.Sandbox
			cacheClient, ok := cache.GetClient().(ctrl.WithWatch)
			require.True(t, ok)
			interceptedClient := interceptor.NewClient(cacheClient, interceptor.Funcs{
				Patch: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, patch ctrl.Patch, opts ...ctrl.PatchOption) error {
					if sbx, ok := obj.(*v1alpha1.Sandbox); ok {
						patchPayloads = append(patchPayloads, sbx.DeepCopy())
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})

			liveReads := 0
			reader := interceptor.NewClient(fc.(ctrl.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c ctrl.WithWatch, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
					liveReads++
					return c.Get(ctx, key, obj, opts...)
				},
			})
			s := AsSandbox(sandbox.DeepCopy(), &apiReaderOverrideCache{
				Provider: cache, client: interceptedClient, apiReader: reader,
			})

			err = s.Resume(t.Context(), infra.ResumeOptions{
				Timeout: tc.optsTimeout,
			})
			require.NoError(t, err)

			assert.Equal(t, tc.reclaim, liveReads == 0, "only a confirmed Reclaim resume skips live reads")

			// Loser case: Resume early-returns; no Patch should have happened.
			if !tc.initialPaused {
				assert.Empty(t, patchPayloads, "loser path must not Patch")
			} else {
				require.Len(t, patchPayloads, 1, "exactly one Patch payload expected")
				payload := patchPayloads[0]
				assert.False(t, payload.Spec.Paused, "Paused must be false in the payload")
				assertTimePtrEqual(t, tc.want.pauseTime, payload.Spec.PauseTime, "PauseTime in payload must match expected")
				assertTimePtrEqual(t, tc.want.shutdownTime, payload.Spec.ShutdownTime, "ShutdownTime in payload must match expected")
			}

			// Re-read from fake client and assert the final persisted state.
			var final v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}, &final))
			assert.Equal(t, tc.want.paused, final.Spec.Paused)
			assertTimePtrEqual(t, tc.want.pauseTime, final.Spec.PauseTime, "final PauseTime must match expected")
			assertTimePtrEqual(t, tc.want.shutdownTime, final.Spec.ShutdownTime, "final ShutdownTime must match expected")
			// Resume must never write the reserve-paused annotation.
			_, gotAnnotationSet := final.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration]
			assert.False(t, gotAnnotationSet, "Resume must not write reserve paused annotation")
		})
	}
}

func TestSandbox_ResumeExtendOnlyConcurrent(t *testing.T) {
	utestutils.InitLogOutput()

	now := time.Now().UTC().Truncate(time.Second)
	staleOpts := timeout.Options{
		PauseTime:    now.Add(-5 * time.Minute),
		ShutdownTime: now.Add(24 * time.Hour),
	}
	placeholder := timeout.Options{
		PauseTime:    now.Add(time.Minute),
		ShutdownTime: now.Add(30 * 24 * time.Hour),
	}
	postOpts := timeout.Options{
		PauseTime:    now.Add(10 * time.Minute),
		ShutdownTime: now.Add(30 * 24 * time.Hour),
	}
	longerOpts := timeout.Options{
		PauseTime:    now.Add(20 * time.Minute),
		ShutdownTime: now.Add(30 * 24 * time.Hour),
	}
	shorterOpts := timeout.Options{
		PauseTime:    now.Add(2 * time.Minute),
		ShutdownTime: now.Add(30 * 24 * time.Hour),
	}

	cases := []struct {
		name                 string
		initialPaused        bool
		initialTimeout       timeout.Options
		concurrentTimeout    *timeout.Options
		postTimeout          timeout.Options
		expectTimeout        timeout.Options
		expectSaveWasUpdated bool
	}{
		{
			name:                 "winner-clean",
			initialPaused:        true,
			initialTimeout:       staleOpts,
			postTimeout:          postOpts,
			expectTimeout:        postOpts,
			expectSaveWasUpdated: true,
		},
		{
			name:                 "winner-concurrent-longer",
			initialPaused:        true,
			initialTimeout:       staleOpts,
			concurrentTimeout:    &longerOpts,
			postTimeout:          postOpts,
			expectTimeout:        longerOpts,
			expectSaveWasUpdated: false,
		},
		{
			name:                 "winner-concurrent-shorter",
			initialPaused:        true,
			initialTimeout:       staleOpts,
			concurrentTimeout:    &shorterOpts,
			postTimeout:          postOpts,
			expectTimeout:        postOpts,
			expectSaveWasUpdated: true,
		},
		{
			name:                 "loser-after-winner-finalized-shorter-opts",
			initialPaused:        false,
			initialTimeout:       longerOpts,
			postTimeout:          postOpts,
			expectTimeout:        longerOpts,
			expectSaveWasUpdated: false,
		},
		{
			name:                 "loser-longer-than-winner",
			initialPaused:        false,
			initialTimeout:       shorterOpts,
			postTimeout:          postOpts,
			expectTimeout:        postOpts,
			expectSaveWasUpdated: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			phase := v1alpha1.SandboxPaused
			conditions := []metav1.Condition{
				{Type: string(v1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue, Reason: "Paused"},
			}
			if !tc.initialPaused {
				phase = v1alpha1.SandboxRunning
				conditions = []metav1.Condition{
					{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "Ready"},
				}
			}

			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels:    map[string]string{v1alpha1.LabelSandboxIsClaimed: "true"},
				},
				Spec: v1alpha1.SandboxSpec{
					Paused:       tc.initialPaused,
					PauseTime:    timePtrOrNil(tc.initialTimeout.PauseTime),
					ShutdownTime: timePtrOrNil(tc.initialTimeout.ShutdownTime),
				},
				Status: v1alpha1.SandboxStatus{
					Phase:      phase,
					Conditions: conditions,
				},
			}

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, sandbox)
			time.Sleep(10 * time.Millisecond)

			key := types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}
			if tc.initialPaused {
				cache.GetMockManager().AddWaitReconcileKey(sandbox)
				time.AfterFunc(20*time.Millisecond, func() {
					var current v1alpha1.Sandbox
					if err := fc.Get(t.Context(), key, &current); err != nil {
						return
					}
					modified := current.DeepCopy()
					modified.Status.Phase = v1alpha1.SandboxRunning
					modified.Status.Conditions = []metav1.Condition{
						{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "Resume"},
					}
					_ = fc.Status().Patch(t.Context(), modified, ctrl.MergeFrom(&current))
				})
			}

			s := AsSandbox(sandbox.DeepCopy(), cache)
			resumeCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			require.NoError(t, s.Resume(resumeCtx, infra.ResumeOptions{Timeout: &placeholder}))

			if tc.concurrentTimeout != nil {
				require.NoError(t, mutateTimeout(t.Context(), fc, key, *tc.concurrentTimeout))
			}

			result, err := s.SaveTimeoutWithPolicy(t.Context(), infra.SaveTimeoutOptions{
				Timeout: tc.postTimeout,
			}, timeout.UpdatePolicyExtendOnly)
			require.NoError(t, err)
			assert.Equal(t, tc.expectSaveWasUpdated, result.Updated)

			var final v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), key, &final))
			assert.False(t, final.Spec.Paused)
			assertTimePtrEqual(t, timePtrOrNil(tc.expectTimeout.PauseTime), final.Spec.PauseTime, "final PauseTime must match expected")
			assertTimePtrEqual(t, timePtrOrNil(tc.expectTimeout.ShutdownTime), final.Spec.ShutdownTime, "final ShutdownTime must match expected")
		})
	}
}

func TestSandbox_ResumeFailurePathsLeaveRealTimeout(t *testing.T) {
	utestutils.InitLogOutput()

	now := time.Now().UTC().Truncate(time.Second)
	realTimeout := timeout.Options{
		PauseTime:    now.Add(5 * time.Minute),
		ShutdownTime: now.Add(30 * 24 * time.Hour),
	}
	atomicTimeout := timeout.Options{
		PauseTime:    now.Add(2 * time.Minute),
		ShutdownTime: now.Add(20 * 24 * time.Hour),
	}
	injectedErr := fmt.Errorf("injected sandbox update failure")

	cases := []struct {
		name          string
		resumeTimeout timeout.Options
		expectTimeout timeout.Options
		run           func(t *testing.T, sandbox *v1alpha1.Sandbox, cache *cachepkg.Cache, fc ctrl.Client, resumeTimeout timeout.Options)
		expectReady   bool
	}{
		{
			name:          "wait-timeout",
			resumeTimeout: realTimeout,
			expectTimeout: realTimeout,
			run: func(t *testing.T, sandbox *v1alpha1.Sandbox, cache *cachepkg.Cache, _ ctrl.Client, resumeTimeout timeout.Options) {
				s := AsSandbox(sandbox.DeepCopy(), cache)
				resumeCtx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
				defer cancel()
				err := s.Resume(resumeCtx, infra.ResumeOptions{Timeout: &resumeTimeout})
				require.ErrorIs(t, err, cacheutils.ErrWaitNotSatisfied)
				// The caller's own deadline ends the wait, so retries can stop.
				require.ErrorIs(t, err, context.DeadlineExceeded)
				var werr *cacheutils.WaitNotSatisfiedError
				require.ErrorAs(t, err, &werr)
				assert.Equal(t, cacheutils.WaitActionResume, werr.Action)
				// The timeout is classified in the infra layer, so the HTTP layer
				// maps the status from the manager error code alone.
				assert.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(err))
				assert.Contains(t, err.Error(), "not confirmed")
			},
		},
		{
			name:          "ctx-canceled-post-mutator",
			resumeTimeout: realTimeout,
			expectTimeout: realTimeout,
			run: func(t *testing.T, sandbox *v1alpha1.Sandbox, cache *cachepkg.Cache, _ ctrl.Client, resumeTimeout timeout.Options) {
				resumeCtx, cancel := context.WithCancel(t.Context())
				cacheClient, ok := cache.GetClient().(ctrl.WithWatch)
				require.True(t, ok)
				var patches atomic.Int32
				interceptedClient := interceptor.NewClient(cacheClient, interceptor.Funcs{
					Patch: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, patch ctrl.Patch, opts ...ctrl.PatchOption) error {
						err := c.Patch(ctx, obj, patch, opts...)
						if _, ok := obj.(*v1alpha1.Sandbox); ok && patches.Add(1) == 1 {
							cancel()
						}
						return err
					},
				})
				s := AsSandbox(sandbox.DeepCopy(), &apiReaderOverrideCache{
					Provider: cache,
					client:   interceptedClient,
				})
				err := s.Resume(resumeCtx, infra.ResumeOptions{Timeout: &resumeTimeout})
				require.ErrorIs(t, err, context.Canceled)
			},
		},
		{
			name:          "save-timeout-failure-keeps-atomic-timeout",
			resumeTimeout: atomicTimeout,
			expectTimeout: atomicTimeout,
			run: func(t *testing.T, sandbox *v1alpha1.Sandbox, cache *cachepkg.Cache, fc ctrl.Client, resumeTimeout timeout.Options) {
				key := types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}
				cache.GetMockManager().AddWaitReconcileKey(sandbox)
				time.AfterFunc(20*time.Millisecond, func() {
					var current v1alpha1.Sandbox
					if err := fc.Get(t.Context(), key, &current); err != nil {
						return
					}
					modified := current.DeepCopy()
					modified.Status.Phase = v1alpha1.SandboxRunning
					modified.Status.Conditions = []metav1.Condition{
						{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "Resume"},
					}
					_ = fc.Status().Patch(t.Context(), modified, ctrl.MergeFrom(&current))
				})

				cacheClient, ok := cache.GetClient().(ctrl.WithWatch)
				require.True(t, ok)
				var updates atomic.Int32
				interceptedClient := interceptor.NewClient(cacheClient, interceptor.Funcs{
					Update: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, opts ...ctrl.UpdateOption) error {
						// Resume mutates via Patch, so the first intercepted
						// Update belongs to SaveTimeoutWithPolicy: fail it.
						if _, ok := obj.(*v1alpha1.Sandbox); ok && updates.Add(1) >= 1 {
							return injectedErr
						}
						return c.Update(ctx, obj, opts...)
					},
				})
				s := AsSandbox(sandbox.DeepCopy(), &apiReaderOverrideCache{
					Provider: cache,
					client:   interceptedClient,
				})

				resumeCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				require.NoError(t, s.Resume(resumeCtx, infra.ResumeOptions{Timeout: &resumeTimeout}))

				_, err := s.SaveTimeoutWithPolicy(t.Context(), infra.SaveTimeoutOptions{
					Timeout: realTimeout,
				}, timeout.UpdatePolicyExtendOnly)
				require.Error(t, err)
				assert.Contains(t, err.Error(), injectedErr.Error())
			},
			expectReady: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Pin GetSandboxState's clock to the same baseline as the test fixtures
			// so the hard-coded ShutdownTime never gets overtaken by real wall-clock
			// time when the suite is run far in the future.
			defer utils.SetNowFuncForTesting(func() time.Time { return now })()

			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels:    map[string]string{v1alpha1.LabelSandboxIsClaimed: "true"},
				},
				Spec: v1alpha1.SandboxSpec{
					Paused:       true,
					PauseTime:    timePtrOrNil(now.Add(-time.Minute)),
					ShutdownTime: timePtrOrNil(now.Add(24 * time.Hour)),
				},
				Status: v1alpha1.SandboxStatus{
					Phase: v1alpha1.SandboxPaused,
					Conditions: []metav1.Condition{
						{Type: string(v1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue, Reason: "Paused"},
					},
				},
			}

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			CreateSandboxWithStatus(t, fc, sandbox)
			time.Sleep(10 * time.Millisecond)

			tc.run(t, sandbox, cache.Cache, fc, tc.resumeTimeout)

			var final v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: sandbox.Namespace, Name: sandbox.Name}, &final))
			assert.False(t, final.Spec.Paused)
			assertTimePtrEqual(t, timePtrOrNil(tc.expectTimeout.PauseTime), final.Spec.PauseTime, "final PauseTime must keep expected timeout")
			assertTimePtrEqual(t, timePtrOrNil(tc.expectTimeout.ShutdownTime), final.Spec.ShutdownTime, "final ShutdownTime must keep expected timeout")
			if tc.expectReady {
				state, reason := utils.GetSandboxState(&final)
				assert.Equal(t, sandboxstate.Running, state, reason)
			}
		})
	}
}
