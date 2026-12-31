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

package sandboxcr

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/cache/controllers"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/pkg/utils/timeout"
	testutils "github.com/openkruise/agents/test/utils"
)

func ConvertPodToSandboxCR(pod *corev1.Pod) *v1alpha1.Sandbox {
	sbx := &v1alpha1.Sandbox{
		ObjectMeta: pod.ObjectMeta,
		Spec: v1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: pod.Spec,
				},
			},
		},
		Status: v1alpha1.SandboxStatus{
			Phase: v1alpha1.SandboxPhase(pod.Status.Phase),
			PodInfo: v1alpha1.PodInfo{
				PodIP: pod.Status.PodIP,
			},
		},
	}
	cond := utils.GetPodCondition(&pod.Status, corev1.PodReady)
	if cond != nil {
		sbx.Status.Conditions = append(sbx.Status.Conditions, metav1.Condition{
			Type:   string(v1alpha1.SandboxConditionReady),
			Status: metav1.ConditionStatus(cond.Status),
		})
	}
	if strings.HasPrefix(pod.Name, "paused") {
		sbx.Spec.Paused = true
	}
	return sbx
}

func TestSetMemoryPersistence(t *testing.T) {
	tests := []struct {
		name     string
		contents []string
		enabled  *bool
		want     []string
	}{
		{
			name:     "nil inherits existing contents",
			contents: []string{"memory", "filesystem", "memory", "ip"},
			want:     []string{"memory", "filesystem", "memory", "ip"},
		},
		{
			name:     "true adds memory once and preserves other contents",
			contents: []string{"filesystem", "ip", "memory", "custom", "memory"},
			enabled:  ptr.To(true),
			want:     []string{"filesystem", "ip", "memory", "custom"},
		},
		{
			name:     "true appends memory when absent",
			contents: []string{"filesystem", "ip"},
			enabled:  ptr.To(true),
			want:     []string{"filesystem", "ip", "memory"},
		},
		{
			name:     "false removes every memory entry",
			contents: []string{"memory", "filesystem", "memory", "ip"},
			enabled:  ptr.To(false),
			want:     []string{"filesystem", "ip"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := append([]string(nil), tt.contents...)
			sbx := &Sandbox{Sandbox: &v1alpha1.Sandbox{Spec: v1alpha1.SandboxSpec{
				PersistentContents: tt.contents,
			}}}

			setMemoryPersistence(sbx, tt.enabled)

			assert.Equal(t, tt.want, sbx.Spec.PersistentContents)
			assert.Equal(t, original, tt.contents, "the source slice must remain unchanged")
		})
	}
}

func TestSandbox_SaveTimeoutWithPolicy(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	short := timeout.Options{ShutdownTime: base.Add(10 * time.Minute)}
	next := timeout.Options{ShutdownTime: short.ShutdownTime.Add(time.Second)}
	long := timeout.Options{ShutdownTime: base.Add(20 * time.Minute)}
	shortAutoPause := timeout.Options{PauseTime: short.ShutdownTime, ShutdownTime: base.Add(time.Hour)}
	longAutoPause := timeout.Options{PauseTime: long.ShutdownTime, ShutdownTime: base.Add(2 * time.Hour)}
	const retentionKey = v1alpha1.AnnotationReservePausedSandboxDuration

	tests := []struct {
		name               string
		current            timeout.Options
		requested          timeout.Options
		policy             timeout.UpdatePolicy
		initialRetention   string
		requestedRetention *string
		wantRetention      string
		expectUpdated      bool
		expectTimeout      timeout.Options
		expectError        string
	}{
		{
			name:    "always updates deadline and stores new retention",
			current: short, requested: long, policy: timeout.UpdatePolicyAlways,
			requestedRetention: ptr.To("30m"), wantRetention: "30m",
			expectUpdated: true, expectTimeout: long,
		},
		{
			name:    "always updates deadline and replaces existing retention",
			current: short, requested: long, policy: timeout.UpdatePolicyAlways,
			initialRetention: "10m", requestedRetention: ptr.To("30m"), wantRetention: "30m",
			expectUpdated: true, expectTimeout: long,
		},
		{
			name:    "equal deadline skips the write without backfilling retention",
			current: short, requested: short, policy: timeout.UpdatePolicyAlways,
			requestedRetention: ptr.To("30m"), expectTimeout: short,
		},
		{
			name:    "extend only rejects a shorter auto-pause deadline without backfilling retention",
			current: longAutoPause, requested: shortAutoPause, policy: timeout.UpdatePolicyExtendOnly,
			requestedRetention: ptr.To("30m"), expectTimeout: longAutoPause,
		},
		{
			name:    "extend only skips a later shutdown in the same stored second",
			current: short, requested: timeout.Options{ShutdownTime: next.ShutdownTime.Add(-time.Nanosecond)},
			policy: timeout.UpdatePolicyExtendOnly, expectTimeout: short,
		},
		{
			name:    "extend only skips a same-second pause without changing retention",
			current: shortAutoPause, requested: timeout.Options{PauseTime: shortAutoPause.PauseTime.Add(time.Millisecond), ShutdownTime: longAutoPause.ShutdownTime},
			policy: timeout.UpdatePolicyExtendOnly, expectTimeout: shortAutoPause,
			initialRetention: "10m", requestedRetention: ptr.To("30m"), wantRetention: "10m",
		},
		{
			name:    "extend only writes the next second",
			current: short, requested: next, policy: timeout.UpdatePolicyExtendOnly,
			expectUpdated: true, expectTimeout: next,
		},
		{
			name: "extend only updates when requested timeout extends current timeout",
			current: timeout.Options{
				ShutdownTime: base.Add(10 * time.Minute),
			},
			requested: timeout.Options{
				ShutdownTime: base.Add(25 * time.Minute),
			},
			policy:        timeout.UpdatePolicyExtendOnly,
			expectUpdated: true,
			expectTimeout: timeout.Options{ShutdownTime: base.Add(25 * time.Minute)},
		},
		{
			name: "extend only skips when requested timeout shortens current timeout",
			current: timeout.Options{
				ShutdownTime: base.Add(25 * time.Minute),
			},
			requested: timeout.Options{
				ShutdownTime: base.Add(10 * time.Minute),
			},
			policy:        timeout.UpdatePolicyExtendOnly,
			expectUpdated: false,
			expectTimeout: timeout.Options{ShutdownTime: base.Add(25 * time.Minute)},
		},
		{
			name: "unsupported policy returns error without mutating timeout",
			current: timeout.Options{
				ShutdownTime: base.Add(10 * time.Minute),
			},
			requested: timeout.Options{
				ShutdownTime: base.Add(20 * time.Minute),
			},
			policy:      timeout.UpdatePolicy("Invalid"),
			expectError: "unsupported timeout update policy",
			expectTimeout: timeout.Options{
				ShutdownTime: base.Add(10 * time.Minute),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			infraInstance, fc := NewTestInfra(t)

			sbx := createTestSandboxWithDefaults("test-sandbox", "default")
			setTimeout(sbx, tt.current)
			if tt.initialRetention != "" {
				sbx.Annotations = map[string]string{retentionKey: tt.initialRetention}
			}
			CreateSandboxWithStatus(t, fc, sbx)

			var sandbox infra.Sandbox
			require.Eventually(t, func() bool {
				var err error
				sandbox, err = infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
					SandboxID: sandboxid.Resolve(sbx),
					Namespace: sbx.Namespace,
				})
				return err == nil
			}, time.Second, 10*time.Millisecond)

			result, err := sandbox.SaveTimeoutWithPolicy(t.Context(), infra.SaveTimeoutOptions{
				Timeout:         tt.requested,
				PausedRetention: tt.requestedRetention,
			}, tt.policy)
			if tt.expectError != "" {
				require.ErrorContains(t, err, tt.expectError)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expectUpdated, result.Updated)
				info := sandbox.Describe()
				assert.True(t, timeout.Equal(tt.expectTimeout, timeout.Options{ShutdownTime: info.ShutdownTime, PauseTime: info.PauseTime}))
			}

			var updated v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(sbx), &updated))
			assert.True(t, timeout.Equal(tt.expectTimeout, timeout.GetTimeoutFromSandbox(&updated)))
			if tt.wantRetention == "" {
				assert.NotContains(t, updated.Annotations, retentionKey)
			} else {
				assert.Equal(t, tt.wantRetention, updated.Annotations[retentionKey])
			}
		})
	}
}

//goland:noinspection GoDeprecation
func TestSandbox_SaveTimeoutWithPolicy_OnConflict(t *testing.T) {
	scheme := k8sruntime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	var interceptedUpdates atomic.Int32
	var firstTwoUpdates sync.WaitGroup
	firstTwoUpdates.Add(2)
	releaseUpdates := make(chan struct{})

	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, idx := range infracache.GetIndexFuncs() {
		builder = builder.WithIndex(idx.Obj, idx.FieldName, idx.Extract)
	}
	builder = builder.WithStatusSubresource(&v1alpha1.Sandbox{})
	builder = builder.WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*v1alpha1.Sandbox); ok {
				if interceptedUpdates.Add(1) <= 2 {
					firstTwoUpdates.Done()
					<-releaseUpdates
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	fc := builder.Build()

	mgrBuilder, err := controllers.NewMockManagerBuilder(t)
	require.NoError(t, err)
	mgr := mgrBuilder.
		WithScheme(scheme).
		WithClient(fc).
		WithWaitSimulation().
		Build()

	testCache, err := infracache.NewCache(mgr, false)
	require.NoError(t, err)
	mgr.SetWaitHooks(testCache.GetWaitHooks())

	infraImpl := newInfraWithCache(t, testCache, fc)

	base := time.Now().Truncate(time.Second)
	current := timeout.Options{ShutdownTime: base.Add(10 * time.Minute)}
	requested := timeout.Options{ShutdownTime: base.Add(20 * time.Minute)}

	sbx := createTestSandboxWithDefaults("test-sandbox", "default")
	setTimeout(sbx, current)
	CreateSandboxWithStatus(t, fc, sbx)

	var sandboxA infra.Sandbox
	var sandboxB infra.Sandbox
	require.Eventually(t, func() bool {
		var getErr error
		sandboxA, getErr = infraImpl.GetSandbox(t.Context(), infra.GetSandboxOptions{
			SandboxID: sandboxid.Resolve(sbx),
			Namespace: sbx.Namespace,
		})
		if getErr != nil {
			return false
		}
		sandboxB, getErr = infraImpl.GetSandbox(t.Context(), infra.GetSandboxOptions{
			SandboxID: sandboxid.Resolve(sbx),
			Namespace: sbx.Namespace,
		})
		return getErr == nil
	}, time.Second, 10*time.Millisecond)

	type saveResult struct {
		result infra.TimeoutUpdateResult
		err    error
	}

	results := make(chan saveResult, 2)
	go func() {
		result, saveErr := sandboxA.SaveTimeoutWithPolicy(t.Context(), infra.SaveTimeoutOptions{
			Timeout: requested,
		}, timeout.UpdatePolicyAlways)
		results <- saveResult{result: result, err: saveErr}
	}()
	go func() {
		result, saveErr := sandboxB.SaveTimeoutWithPolicy(t.Context(), infra.SaveTimeoutOptions{
			Timeout: requested,
		}, timeout.UpdatePolicyAlways)
		results <- saveResult{result: result, err: saveErr}
	}()

	firstTwoUpdates.Wait()
	close(releaseUpdates)

	first := <-results
	second := <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)

	updatedCount := 0
	for _, item := range []saveResult{first, second} {
		if item.result.Updated {
			updatedCount++
		}
	}
	assert.Equal(t, 1, updatedCount)
	assert.Equal(t, int32(2), interceptedUpdates.Load())
	assert.True(t, timeout.Equal(requested, sandboxA.(*Sandbox).GetTimeout()))
	assert.True(t, timeout.Equal(requested, sandboxB.(*Sandbox).GetTimeout()))

	var updated v1alpha1.Sandbox
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: sbx.Namespace, Name: sbx.Name}, &updated))
	assert.True(t, timeout.Equal(requested, timeout.GetTimeoutFromSandbox(&updated)))
}

type countingReader struct {
	client.Reader

	getCalls atomic.Int32
}

func (r *countingReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	r.getCalls.Add(1)
	return r.Reader.Get(ctx, key, obj, opts...)
}

func (r *countingReader) Calls() int32 {
	return r.getCalls.Load()
}

type retryUpdateTestProvider struct {
	infracache.Provider

	client         client.Client
	apiReader      *countingReader
	clientGetCalls atomic.Int32
	claimedSandbox *v1alpha1.Sandbox
}

func (p *retryUpdateTestProvider) GetClaimedSandbox(_ context.Context, options infracache.GetClaimedSandboxOptions) (*v1alpha1.Sandbox, error) {
	expectedID := sandboxid.Resolve(p.claimedSandbox)
	if options.SandboxID != expectedID {
		return nil, errors.New("unexpected sandbox ID")
	}
	return p.claimedSandbox.DeepCopy(), nil
}

func (p *retryUpdateTestProvider) GetClient() client.Client {
	return p.client
}

func (p *retryUpdateTestProvider) GetAPIReader() client.Reader {
	return p.apiReader
}

func newRetryUpdateTestCache(
	t *testing.T,
	sbx *v1alpha1.Sandbox,
	claimedSandbox *v1alpha1.Sandbox,
	updateInterceptor func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error,
) (*retryUpdateTestProvider, client.Client) {
	t.Helper()

	scheme := k8sruntime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, idx := range infracache.GetIndexFuncs() {
		builder = builder.WithIndex(idx.Obj, idx.FieldName, idx.Extract)
	}
	builder = builder.WithStatusSubresource(&v1alpha1.Sandbox{})
	builder = builder.WithObjects(sbx)
	if updateInterceptor != nil {
		builder = builder.WithInterceptorFuncs(interceptor.Funcs{Update: updateInterceptor})
	}

	fc := builder.Build()
	provider := &retryUpdateTestProvider{
		apiReader:      &countingReader{Reader: fc},
		claimedSandbox: claimedSandbox,
	}
	provider.client = interceptor.NewClient(fc, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			provider.clientGetCalls.Add(1)
			return c.Get(ctx, key, obj, opts...)
		},
	})
	return provider, fc
}

func TestSandbox_retryUpdate(t *testing.T) {
	tests := []struct {
		name                string
		initialPaused       bool
		wrapperPaused       *bool
		wrapperRV           string
		claimedPaused       *bool
		cancelBefore        bool
		modifier            func(t *testing.T) ModifierFunc
		expectUpdated       bool
		expectUpdateCalls   int32
		expectClientGets    int32
		expectPaused        bool
		expectWrapperPaused *bool
		expectError         string
	}{
		{
			name:          "modifier returns false skips update and refreshes sandbox",
			initialPaused: false,
			wrapperPaused: ptr.To(true),
			claimedPaused: ptr.To(true),
			modifier: func(t *testing.T) ModifierFunc {
				return func(sbx *v1alpha1.Sandbox) (bool, error) {
					assert.False(t, sbx.Spec.Paused)
					return false, nil
				}
			},
			expectUpdated:     false,
			expectUpdateCalls: 0,
			expectClientGets:  1,
			expectPaused:      false,
		},
		{
			name:          "modifier sees newer wrapper when informer lags",
			initialPaused: false,
			wrapperPaused: ptr.To(true),
			wrapperRV:     "9999999999",
			modifier: func(t *testing.T) ModifierFunc {
				return func(sbx *v1alpha1.Sandbox) (bool, error) {
					assert.True(t, sbx.Spec.Paused)
					return false, nil
				}
			},
			expectUpdated:       false,
			expectUpdateCalls:   0,
			expectClientGets:    1,
			expectPaused:        false,
			expectWrapperPaused: ptr.To(true),
		},
		{
			name:          "canceled context stops before first read",
			initialPaused: true,
			cancelBefore:  true,
			modifier: func(t *testing.T) ModifierFunc {
				return func(sbx *v1alpha1.Sandbox) (bool, error) {
					t.Error("modifier must not run on canceled context")
					return false, nil
				}
			},
			expectUpdated:     false,
			expectUpdateCalls: 0,
			expectClientGets:  0,
			expectPaused:      true,
			expectError:       context.Canceled.Error(),
		},
		{
			name:          "modifier returns true updates sandbox",
			initialPaused: true,
			modifier: func(t *testing.T) ModifierFunc {
				return func(sbx *v1alpha1.Sandbox) (bool, error) {
					sbx.Spec.Paused = false
					return true, nil
				}
			},
			expectUpdated:     true,
			expectUpdateCalls: 1,
			expectClientGets:  1,
			expectPaused:      false,
		},
		{
			name:          "modifier error aborts update",
			initialPaused: true,
			modifier: func(t *testing.T) ModifierFunc {
				return func(sbx *v1alpha1.Sandbox) (bool, error) {
					sbx.Spec.Paused = false
					return false, errors.New("modifier failed")
				}
			},
			expectUpdated:     false,
			expectUpdateCalls: 0,
			expectClientGets:  1,
			expectPaused:      true,
			expectError:       "modifier failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var updateCalls atomic.Int32
			sbx := createTestSandboxWithDefaults("test-sandbox", "default")
			sbx.UID = "test-uid"
			sbx.Spec.Paused = tt.initialPaused
			claimedSandbox := sbx.DeepCopy()
			if tt.claimedPaused != nil {
				claimedSandbox.Spec.Paused = *tt.claimedPaused
			}

			testCache, fc := newRetryUpdateTestCache(t, sbx, claimedSandbox, func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				updateCalls.Add(1)
				return c.Update(ctx, obj, opts...)
			})
			wrapper := sbx.DeepCopy()
			if tt.wrapperPaused != nil {
				wrapper.Spec.Paused = *tt.wrapperPaused
			}
			if tt.wrapperRV != "" {
				wrapper.ResourceVersion = tt.wrapperRV
			}
			s := AsSandbox(wrapper, testCache)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancelBefore {
				cancel()
			}

			updated, err := s.retryUpdate(ctx, tt.modifier(t))
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.expectUpdated, updated)
			assert.Equal(t, tt.expectUpdateCalls, updateCalls.Load())
			assert.Equal(t, tt.expectClientGets, testCache.clientGetCalls.Load())
			assert.Equal(t, int32(0), testCache.apiReader.Calls())
			expectWrapperPaused := tt.expectPaused
			if tt.expectWrapperPaused != nil {
				expectWrapperPaused = *tt.expectWrapperPaused
			}
			assert.Equal(t, expectWrapperPaused, s.Sandbox.Spec.Paused)

			var stored v1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: sbx.Namespace, Name: sbx.Name}, &stored))
			assert.Equal(t, tt.expectPaused, stored.Spec.Paused)
		})
	}
}

func TestSandbox_retryUpdate_ConflictRefreshesFromAPIReader(t *testing.T) {
	sbx := createTestSandboxWithDefaults("test-sandbox", "default")
	sbx.Spec.Paused = true

	var updateAttempts atomic.Int32
	key := types.NamespacedName{Namespace: sbx.Namespace, Name: sbx.Name}
	staleClaimedSandbox := sbx.DeepCopy()
	testCache, fc := newRetryUpdateTestCache(t, sbx, staleClaimedSandbox, func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if updateAttempts.Add(1) == 1 {
			latest := &v1alpha1.Sandbox{}
			require.NoError(t, c.Get(ctx, key, latest))
			patched := latest.DeepCopy()
			patched.Spec.Paused = false
			require.NoError(t, c.Patch(ctx, patched, client.MergeFrom(latest)))
			return apierrors.NewConflict(
				schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "sandboxes"},
				obj.GetName(),
				errors.New("forced conflict"),
			)
		}
		return c.Update(ctx, obj, opts...)
	})

	s := AsSandbox(sbx.DeepCopy(), testCache)
	updated, err := s.retryUpdate(t.Context(), func(sbx *v1alpha1.Sandbox) (bool, error) {
		if !sbx.Spec.Paused {
			return false, nil
		}
		sbx.Spec.Paused = false
		return true, nil
	})

	require.NoError(t, err)
	assert.False(t, updated)
	assert.Equal(t, int32(1), updateAttempts.Load())
	assert.Equal(t, int32(1), testCache.clientGetCalls.Load())
	assert.Equal(t, int32(1), testCache.apiReader.Calls())
	assert.False(t, s.Sandbox.Spec.Paused)

	var stored v1alpha1.Sandbox
	require.NoError(t, fc.Get(t.Context(), key, &stored))
	assert.False(t, stored.Spec.Paused)
}

func TestSandbox_SaveTimeoutWithPolicyPreservesConcurrentPause(t *testing.T) {
	sbx := createTestSandboxWithDefaults("test-sandbox", "default")
	sbx.UID = "original"
	sbx.ResourceVersion = "1000"
	now := time.Now().Truncate(time.Second)
	sbx.Spec.ShutdownTime = &metav1.Time{Time: now.Add(time.Hour)}
	pausedDeadline := &metav1.Time{Time: now.Add(2 * time.Hour)}

	var attempts int
	testCache, stored := newRetryUpdateTestCache(t, sbx, sbx.DeepCopy(), func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		attempts++
		if attempts == 1 {
			paused := &v1alpha1.Sandbox{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), paused))
			paused.Spec.Paused = true
			paused.Spec.ShutdownTime = pausedDeadline
			require.NoError(t, c.Update(ctx, paused))
		}
		return c.Update(ctx, obj, opts...)
	})

	s := AsSandbox(sbx.DeepCopy(), testCache)
	result, err := s.SaveTimeoutWithPolicy(t.Context(), infra.SaveTimeoutOptions{
		Timeout:         timeout.Options{ShutdownTime: now.Add(3 * time.Hour)},
		PausedRetention: ptr.To("forever"),
	}, timeout.UpdatePolicyAlways)
	require.ErrorContains(t, err, "is not running")
	assert.False(t, result.Updated)
	assert.Equal(t, 1, attempts)
	paused := &v1alpha1.Sandbox{}
	require.NoError(t, stored.Get(t.Context(), client.ObjectKeyFromObject(sbx), paused))
	assert.True(t, paused.Spec.Paused)
	assert.True(t, pausedDeadline.Equal(paused.Spec.ShutdownTime))
}

func TestSandbox_GetSandboxID(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   string
	}{
		{name: "legacy fallback without label", want: "team-a--sandbox-a"},
		{name: "short label wins", labels: map[string]string{v1alpha1.LabelSandboxID: "short-id"}, want: "short-id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := AsSandbox(&v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				Namespace: "team-a", Name: "sandbox-a", Labels: tt.labels,
			}}, nil)
			assert.Equal(t, tt.want, s.GetSandboxID())
		})
	}
}

func TestSandbox_GetTemplate(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{
			name: "returns sandbox pool label",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1alpha1.LabelSandboxTemplate: "test-template",
					},
				},
			},
			want: "test-template",
		},
		{
			name: "empty template",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						v1alpha1.LabelSandboxTemplate: "",
					},
				},
			},
			want: "",
		},
		{
			name: "no template label",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{},
				},
			},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := AsSandbox(ConvertPodToSandboxCR(tt.pod), nil)
			if got := s.GetTemplate(); got != tt.want {
				t.Errorf("GetTemplate() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestSandbox_GetResource(t *testing.T) {
	cpuQuantity1, _ := resource.ParseQuantity("1000m")
	cpuQuantity2, _ := resource.ParseQuantity("500m")
	memoryQuantity1, _ := resource.ParseQuantity("1024Mi")
	memoryQuantity2, _ := resource.ParseQuantity("512Mi")

	tests := []struct {
		name string
		pod  *corev1.Pod
		want infra.SandboxResource
	}{
		{
			name: "single container with resources",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    cpuQuantity1,
									corev1.ResourceMemory: memoryQuantity1,
								},
							},
						},
					},
				},
			},
			want: infra.SandboxResource{
				Requests: infra.ResourceList{
					CPUMilli: 1000,
					MemoryMB: 1024,
				},
			},
		},
		{
			name: "requests and limits are reported separately",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("512Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1500m"),
								corev1.ResourceMemory: resource.MustParse("1537Mi"),
							},
						},
					}},
				},
			},
			want: infra.SandboxResource{
				Requests: infra.ResourceList{
					CPUMilli: 500,
					MemoryMB: 512,
				},
				Limits: infra.ResourceList{
					CPUMilli: 1500,
					MemoryMB: 1537,
				},
			},
		},
		{
			name: "request memory floors while limit memory ceilings",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceMemory: *resource.NewQuantity(1024*1024+1, resource.BinarySI),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceMemory: *resource.NewQuantity(1024*1024+1, resource.BinarySI),
							},
						},
					}},
				},
			},
			want: infra.SandboxResource{
				Requests: infra.ResourceList{
					MemoryMB: 1,
				},
				Limits: infra.ResourceList{
					MemoryMB: 2,
				},
			},
		},
		{
			name: "multiple containers with resources",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:              cpuQuantity1,
									corev1.ResourceMemory:           memoryQuantity1,
									corev1.ResourceEphemeralStorage: resource.MustParse("1Gi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceMemory:           resource.MustParse("0"),
									corev1.ResourceEphemeralStorage: resource.MustParse("2Gi"),
								},
							},
						},
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:              cpuQuantity2,
									corev1.ResourceMemory:           memoryQuantity2,
									corev1.ResourceEphemeralStorage: resource.MustParse("256Mi"),
								},
							},
						},
					},
				},
			},
			want: infra.SandboxResource{
				Requests: infra.ResourceList{
					CPUMilli:   1500,
					MemoryMB:   1536,
					DiskSizeMB: 1280,
				},
				Limits: infra.ResourceList{DiskSizeMB: 2048},
			},
		},
		{
			name: "no containers",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{},
				},
			},
			want: infra.SandboxResource{},
		},
		{
			name: "containers without resources",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{},
							},
						},
					},
				},
			},
			want: infra.SandboxResource{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := AsSandbox(ConvertPodToSandboxCR(tt.pod), nil)
			got := s.GetResource()
			assert.Equal(t, tt.want.Requests, got.Requests)
			assert.Equal(t, tt.want.Limits, got.Limits)
		})
	}
}

func TestSandbox_InplaceRefresh(t *testing.T) {
	initialSandbox := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				"initial":                      "value",
				v1alpha1.LabelSandboxIsClaimed: "true",
			},
		},
	}

	cache, fc, err := cachetest.NewTestCache(t)
	assert.NoError(t, err)
	require.NoError(t, cache.Run(t.Context()))
	defer cache.Stop(t.Context())
	require.NoError(t, fc.Create(t.Context(), initialSandbox))
	time.Sleep(10 * time.Millisecond)

	updatedSandbox := initialSandbox.DeepCopy()
	updatedSandbox.Labels["updated"] = "new-value"
	require.NoError(t, fc.Update(t.Context(), updatedSandbox))
	time.Sleep(10 * time.Millisecond)

	s := AsSandbox(initialSandbox, cache)

	assert.Equal(t, "value", s.Sandbox.Labels["initial"])
	assert.Empty(t, s.Sandbox.Labels["updated"])

	err = s.inplaceRefresh(t.Context(), false)
	assert.NoError(t, err)

	assert.Equal(t, "value", s.Sandbox.Labels["initial"])
	assert.Equal(t, "new-value", s.Sandbox.Labels["updated"])

	err = s.inplaceRefresh(t.Context(), true)
	assert.NoError(t, err)
	assert.Equal(t, "value", s.Sandbox.Labels["initial"])
	assert.Equal(t, "new-value", s.Sandbox.Labels["updated"])
}

func TestSandbox_RuntimeRefreshKeepsCachedFieldsReadOnly(t *testing.T) {
	cached := createTestSandboxWithDefaults("runtime-refresh-readonly", "default")
	cached.UID = "runtime-refresh-readonly"
	cached.ResourceVersion = "2"
	cached.Annotations = map[string]string{"token": "old"}
	cached.Spec.Template = &corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"identity": "old"}},
	}
	before := cached.DeepCopy()
	scheme := k8sruntime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	fc := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			// Match UnsafeDisableDeepCopy: Get copies the top-level struct,
			// while nested maps and the pod template still belong to the cache.
			*obj.(*v1alpha1.Sandbox) = *cached
			return nil
		},
	}).Build()
	initial := cached.DeepCopy()
	initial.ResourceVersion = "1"
	s := AsSandbox(initial, &staticClientProvider{client: fc})

	refreshed, err := s.refreshFunc()(t.Context())
	require.NoError(t, err)
	require.Equal(t, "2", refreshed.ResourceVersion)
	require.Equal(t, cached, refreshed)
	refreshed.Annotations["token"] = "fresh"
	refreshed.Spec.Template.Labels["identity"] = "fresh"
	assert.Equal(t, before, cached, "runtime post-processing must not mutate informer fields")
}

func TestSandbox_Kill(t *testing.T) {
	tests := []struct {
		name            string
		hasDeletionTime bool
		missingUID      bool
		missingVersion  bool
	}{
		{name: "normal deletion"},
		{name: "already marked for deletion", hasDeletionTime: true},
		{name: "missing UID", missingUID: true},
		{name: "missing resource version", missingVersion: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					UID:       "test-uid",
				},
			}

			if tt.hasDeletionTime {
				now := metav1.Now()
				sandbox.DeletionTimestamp = &now
			}

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			require.NoError(t, fc.Create(t.Context(), sandbox))

			if tt.missingUID {
				sandbox.UID = ""
			}

			if tt.missingVersion {
				sandbox.ResourceVersion = ""
			}
			bound := AsSandbox(sandbox, cache)
			deletion, err := bound.Kill(t.Context())
			var stored v1alpha1.Sandbox
			getErr := fc.Get(t.Context(), client.ObjectKeyFromObject(sandbox), &stored)
			if tt.missingUID {
				require.ErrorContains(t, err, "missing UID")
				require.Nil(t, deletion)
				require.NoError(t, getErr)
				return
			}
			require.NoError(t, err)
			if tt.missingVersion {
				require.Nil(t, deletion)
			} else {
				require.Equal(t, &sandboxroute.Route{
					ID: bound.GetSandboxID(), Namespace: sandbox.Namespace, Name: sandbox.Name,
					UID: sandbox.UID, ResourceVersion: sandbox.ResourceVersion, State: sandboxstate.Dead,
				}, deletion)
			}
			if !tt.hasDeletionTime {
				assert.True(t, apierrors.IsNotFound(getErr))
			}
		})
	}
}

func TestSandbox_GetTimeout(t *testing.T) {
	now := metav1.Now()
	future := metav1.NewTime(now.Add(time.Hour))

	tests := []struct {
		name     string
		sandbox  *v1alpha1.Sandbox
		expected timeout.Options
	}{
		{
			name: "with timeout set",
			sandbox: &v1alpha1.Sandbox{
				Spec: v1alpha1.SandboxSpec{
					ShutdownTime: &future,
					PauseTime:    &now,
				},
			},
			expected: timeout.Options{
				ShutdownTime: future.Time,
				PauseTime:    now.Time,
			},
		},
		{
			name: "without shutdown time",
			sandbox: &v1alpha1.Sandbox{
				Spec: v1alpha1.SandboxSpec{
					ShutdownTime: nil,
				},
			},
			expected: timeout.Options{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Sandbox{
				Sandbox: tt.sandbox,
			}
			result := s.GetTimeout()
			assert.True(t, timeout.Equal(tt.expected, result))
		})
	}
}

func TestSandbox_SaveTimeoutWithPolicyRejectsFailedDelivery(t *testing.T) {
	original := createTestSandboxWithDefaults("retained", "default")
	original.UID = "original"
	original.ResourceVersion = "1"
	current := original.DeepCopy()
	current.Labels[v1alpha1.LabelSandboxReservedFailed] = v1alpha1.True
	current.ResourceVersion = "2"
	testCache, fc := newRetryUpdateTestCache(t, current, original, nil)
	s := AsSandbox(original, testCache)
	_, err := s.SaveTimeoutWithPolicy(t.Context(), infra.SaveTimeoutOptions{
		Timeout: timeout.Options{ShutdownTime: time.Now().Add(time.Hour)},
	}, timeout.UpdatePolicyExtendOnly)
	require.ErrorIs(t, err, infra.ErrSandboxNotFound)
	var stored v1alpha1.Sandbox
	require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(current), &stored))
	assert.Nil(t, stored.Spec.ShutdownTime)
}

func TestSandbox_SetTimeout(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name        string
		initialTime timeout.Options
		opts        timeout.Options
	}{
		{
			name:        "set timeout on sandbox without existing timeout",
			initialTime: timeout.Options{},
			opts: timeout.Options{
				ShutdownTime: now,
				PauseTime:    now,
			},
		},
		{
			name:        "update timeout on sandbox with existing timeout",
			initialTime: timeout.Options{},
			opts: timeout.Options{
				ShutdownTime: now.Add(time.Hour),
				PauseTime:    now.Add(time.Hour),
			},
		},
		{
			name: "clear existing timeout",
			initialTime: timeout.Options{
				ShutdownTime: now,
				PauseTime:    now,
			},
			opts: timeout.Options{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &v1alpha1.Sandbox{
				Spec: v1alpha1.SandboxSpec{
					ShutdownTime: ptr.To(metav1.NewTime(tt.initialTime.ShutdownTime)),
					PauseTime:    ptr.To(metav1.NewTime(tt.initialTime.PauseTime)),
				},
			}
			s := &Sandbox{
				Sandbox: sandbox,
			}

			s.SetTimeout(tt.opts)

			assert.True(t, timeout.NormalizeTime(tt.opts.ShutdownTime).Equal(timeout.NormalizeTime(getTimeFromMetaTime(s.Sandbox.Spec.ShutdownTime))))
			assert.True(t, timeout.NormalizeTime(tt.opts.PauseTime).Equal(timeout.NormalizeTime(getTimeFromMetaTime(s.Sandbox.Spec.PauseTime))))
		})
	}
}

func getTimeFromMetaTime(t *metav1.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.Time
}

func TestSandbox_WakeOnIngressTraffic(t *testing.T) {
	t.Run("only a relative pause deadline re-arms auto-pause", func(t *testing.T) {
		s := &Sandbox{Sandbox: &v1alpha1.Sandbox{}}
		opts := infra.LifecycleOptions{
			WakeOnIngressTraffic: true,
			RelativeTimeout:      &infra.SandboxTimeoutOffsets{PauseAfter: ptr.To(time.Minute)},
		}
		applyLifecycleOptions(s, opts)
		require.Equal(t, time.Minute, utils.WakeOnIngressTrafficPauseTimeout(s.Sandbox))

		opts.RelativeTimeout = &infra.SandboxTimeoutOffsets{ShutdownAfter: ptr.To(time.Hour)}
		applyLifecycleOptions(s, opts)
		require.True(t, sandboxobservation.WakeOnIngressTrafficEnabled(s.Sandbox))
		require.Zero(t, utils.WakeOnIngressTrafficPauseTimeout(s.Sandbox))
	})

	wakeRule := func(timeout time.Duration) *v1alpha1.IngressTrafficRule {
		rule := &v1alpha1.IngressTrafficRule{}
		if timeout > 0 {
			rule.PauseTimeout = &metav1.Duration{Duration: timeout}
		}
		return rule
	}

	t.Run("Enable", func(t *testing.T) {
		tests := []struct {
			name         string
			initial      *v1alpha1.AutoPausePolicy
			pauseTimeout time.Duration
			expectPolicy *v1alpha1.AutoPausePolicy
		}{
			{
				name: "on empty spec",
				expectPolicy: &v1alpha1.AutoPausePolicy{
					Resume: &v1alpha1.ResumePolicy{OnIngressTraffic: wakeRule(0)},
				},
			},
			{
				name:         "with pause timeout writes it into the rule",
				pauseTimeout: 10 * time.Minute,
				expectPolicy: &v1alpha1.AutoPausePolicy{
					Resume: &v1alpha1.ResumePolicy{OnIngressTraffic: wakeRule(10 * time.Minute)},
				},
			},
			{
				name: "replaces stale rule without keeping its pause timeout",
				initial: &v1alpha1.AutoPausePolicy{
					Resume: &v1alpha1.ResumePolicy{OnIngressTraffic: wakeRule(999 * time.Second)},
				},
				expectPolicy: &v1alpha1.AutoPausePolicy{
					Resume: &v1alpha1.ResumePolicy{OnIngressTraffic: wakeRule(0)},
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				s := &Sandbox{Sandbox: &v1alpha1.Sandbox{
					Spec: v1alpha1.SandboxSpec{AutoPausePolicy: tt.initial},
				}}

				s.EnableWakeOnIngressTraffic(tt.pauseTimeout)

				assert.Equal(t, tt.expectPolicy, s.Sandbox.Spec.AutoPausePolicy)
			})
		}
	})

	t.Run("Clear", func(t *testing.T) {
		tests := []struct {
			name         string
			initial      *v1alpha1.AutoPausePolicy
			expectPolicy *v1alpha1.AutoPausePolicy
		}{
			{
				name:         "on empty spec is a no-op",
				expectPolicy: nil,
			},
			{
				name: "clears wake rule and prunes empty parents",
				initial: &v1alpha1.AutoPausePolicy{
					Resume: &v1alpha1.ResumePolicy{OnIngressTraffic: wakeRule(10 * time.Minute)},
				},
				expectPolicy: nil,
			},
			{
				name: "keeps probed resume rule",
				initial: &v1alpha1.AutoPausePolicy{
					Resume: &v1alpha1.ResumePolicy{
						WhenProbedScheduleTime: &v1alpha1.ProbedScheduleTimeRule{},
						OnIngressTraffic:       wakeRule(10 * time.Minute),
					},
				},
				expectPolicy: &v1alpha1.AutoPausePolicy{
					Resume: &v1alpha1.ResumePolicy{WhenProbedScheduleTime: &v1alpha1.ProbedScheduleTimeRule{}},
				},
			},
			{
				name: "keeps pause policy",
				initial: &v1alpha1.AutoPausePolicy{
					Pause:  &v1alpha1.PausePolicy{},
					Resume: &v1alpha1.ResumePolicy{OnIngressTraffic: wakeRule(0)},
				},
				expectPolicy: &v1alpha1.AutoPausePolicy{
					Pause: &v1alpha1.PausePolicy{},
				},
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				s := &Sandbox{Sandbox: &v1alpha1.Sandbox{
					Spec: v1alpha1.SandboxSpec{AutoPausePolicy: tt.initial},
				}}

				s.ClearWakeOnIngressTraffic()

				assert.Equal(t, tt.expectPolicy, s.Sandbox.Spec.AutoPausePolicy)
			})
		}
	})
}

func TestSandboxDescribeMetadata(t *testing.T) {
	const customStorageKey = "example.com/storage"
	sbx := createTestSandboxWithDefaults("sandbox-a", "team-a")
	sbx.Labels["example.com/shared"] = "label"
	sbx.Labels["tier"] = "prod"
	sbx.Labels[v1alpha1.LabelSandboxID] = "public-id"
	sbx.Annotations = map[string]string{
		"example.com/shared":                  "annotation",
		customStorageKey:                      "plugin metadata",
		v1alpha1.AnnotationStorageAuth:        "storage metadata",
		v1alpha1.AnnotationOwner:              "owner",
		v1alpha1.AnnotationRuntimeAccessToken: "runtime-token",
	}
	sandbox := AsSandbox(sbx, nil)
	info := sandbox.Describe()
	assert.Equal(t, "public-id", info.ID)
	assert.False(t, sandbox.MatchesMetadata(map[string]string{"tier": "prod"}))
	assert.True(t, sandbox.MatchesMetadata(map[string]string{"tier": ""}))
	assert.True(t, sandbox.MatchesMetadata(map[string]string{"example.com/shared": "annotation"}))
	assert.False(t, sandbox.MatchesMetadata(map[string]string{"example.com/shared": "label"}))
	assert.False(t, sandbox.MatchesMetadata(map[string]string{v1alpha1.AnnotationOwner: "owner"}))
	assert.Equal(t, "runtime-token", sandbox.Credentials().RuntimeAccessToken)
	assert.Equal(t, map[string]string{
		"tier":                         "prod",
		"example.com/shared":           "annotation",
		customStorageKey:               "plugin metadata",
		v1alpha1.AnnotationStorageAuth: "storage metadata",
	}, info.Metadata)

	info.Metadata["example.com/shared"] = "edited"
	delete(info.Metadata, v1alpha1.AnnotationStorageAuth)
	assert.Equal(t, "annotation", sandbox.Describe().Metadata["example.com/shared"])
	assert.Equal(t, "storage metadata", sandbox.Describe().Metadata[v1alpha1.AnnotationStorageAuth])
}

func TestSandboxDescribePreservesPaginationKey(t *testing.T) {
	for _, raw := range []string{"2026-12-08T12:00:00.154+08:00", "legacy-unknown"} {
		t.Run(raw, func(t *testing.T) {
			box := &v1alpha1.Sandbox{}
			box.Annotations = map[string]string{v1alpha1.AnnotationClaimTime: raw}
			sandbox := AsSandbox(box, nil)
			info := sandbox.Describe()
			assert.Equal(t, raw, sandbox.ClaimTimeKey())
			if raw == "legacy-unknown" {
				assert.True(t, info.ClaimTime.IsZero())
				return
			}
			assert.False(t, info.ClaimTime.IsZero())
			assert.Equal(t, 154000000, info.ClaimTime.Nanosecond())
			_, offset := info.ClaimTime.Zone()
			assert.Equal(t, 8*60*60, offset)
		})
	}
}

func TestSandbox_GetClaimTime(t *testing.T) {
	now := time.Now()
	claimTimeString := now.Format(time.RFC3339)

	tests := []struct {
		name     string
		sandbox  *v1alpha1.Sandbox
		expected time.Time
	}{
		{
			name: "with claim time annotation",
			sandbox: &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						v1alpha1.AnnotationClaimTime: claimTimeString,
					},
				},
			},
			expected: now,
		},
		{
			name: "without claim time annotation",
			sandbox: &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{},
				},
			},
			expected: time.Time{},
		},
		{
			name: "with invalid claim time annotation",
			sandbox: &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						v1alpha1.AnnotationClaimTime: "invalid-time-format",
					},
				},
			},
			expected: time.Time{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Sandbox{
				Sandbox: tt.sandbox,
			}
			result, _ := s.GetClaimTime()
			if tt.name == "with claim time annotation" {
				assert.WithinDuration(t, tt.expected, result, time.Second)
			} else {
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestSandbox_CSIMount(t *testing.T) {
	tests := []struct {
		name         string
		result       runtime.RunCommandResult
		processError *string
		driver       string
		req          *csi.NodePublishVolumeRequest
		expectError  string
	}{
		{
			name: "successful csi mount",
			result: runtime.RunCommandResult{
				ExitCode: 0,
				Exited:   true,
			},
			driver: "csi-driver",
			req: &csi.NodePublishVolumeRequest{
				VolumeId: "volume-id",
			},
		},
		{
			name: "exits non-zero",
			result: runtime.RunCommandResult{
				ExitCode: 1,
				Exited:   true,
			},
			driver: "csi-driver",
			req: &csi.NodePublishVolumeRequest{
				VolumeId: "volume-id",
			},
			expectError: "command failed: [1]",
		},
		{
			name: "with process error",
			result: runtime.RunCommandResult{
				ExitCode: 0,
				Exited:   true,
			},
			req: &csi.NodePublishVolumeRequest{
				VolumeId: "volume-id",
			},
			processError: ptr.To("some error"),
			expectError:  "some error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runtimeOpts := testutils.TestRuntimeServerOptions{
				RunCommandResult:      tt.result,
				RunCommandImmediately: true,
				RunCommandError:       tt.processError,
			}
			server := testutils.NewTestRuntimeServer(runtimeOpts)
			defer server.Close()

			cache, _, err := cachetest.NewTestCache(t)
			assert.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())
			sbx := &v1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sandbox",
					Annotations: map[string]string{
						v1alpha1.AnnotationRuntimeURL:         server.URL,
						v1alpha1.AnnotationRuntimeAccessToken: runtime.AccessToken,
					},
				},
			}
			sandbox := AsSandbox(sbx, cache)
			request, err := utils.EncodeBase64Proto(tt.req)
			assert.NoError(t, err)
			err = sandbox.CSIMount(t.Context(), tt.driver, request)
			if tt.expectError != "" {
				assert.Error(t, err)
				assert.ErrorContains(t, err, tt.expectError)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
