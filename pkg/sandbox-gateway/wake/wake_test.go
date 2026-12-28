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

package wake

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	cachepkg "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/cache/controllers"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-gateway/registry"
	"github.com/openkruise/agents/pkg/sandboxroute"
	crroute "github.com/openkruise/agents/pkg/sandboxroute/projection"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

func TestInitWakerAndGetWaker(t *testing.T) {
	// Reset before test
	defaultWaker.Store(nil)
	t.Cleanup(func() { defaultWaker.Store(nil) })

	// Before init, GetWaker returns nil
	if w := GetWaker(); w != nil {
		t.Error("GetWaker() should return nil before InitWaker is called")
	}

	// InitWaker(nil) clears the waker, so GetWaker keeps returning nil
	InitWaker(nil)
	if w := GetWaker(); w != nil {
		t.Error("GetWaker() should return nil after InitWaker(nil)")
	}
}

func TestWakeEnabled(t *testing.T) {
	tests := []struct {
		name        string
		sandboxName string
		sandboxNS   string
		withRule    bool
		createSbx   bool
		wakerNil    bool
		want        bool
	}{
		{
			name:        "rule present",
			sandboxName: "sbx-wake",
			sandboxNS:   "default",
			withRule:    true,
			createSbx:   true,
			want:        true,
		},
		{
			name:        "rule absent",
			sandboxName: "sbx-no-wake",
			sandboxNS:   "default",
			createSbx:   true,
			want:        false,
		},
		{
			name:        "sandbox not found",
			sandboxName: "sbx-missing",
			sandboxNS:   "default",
			createSbx:   false,
			want:        false,
		},
		{
			name:     "nil waker returns false",
			wakerNil: true,
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.wakerNil {
				var nilWaker *Waker
				assert.False(t, nilWaker.WakeEnabled(context.Background(), "default", "sbx"))
				return
			}

			var initObjs []ctrl.Object
			if tt.createSbx {
				sbx := &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tt.sandboxName,
						Namespace: tt.sandboxNS,
					},
				}
				if tt.withRule {
					sbx.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{
						Resume: &agentsv1alpha1.ResumePolicy{
							OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{},
						},
					}
				}
				initObjs = append(initObjs, sbx)
			}

			cacheProvider, _, err := cachetest.NewTestCache(t, initObjs...)
			require.NoError(t, err)

			waker := &Waker{cache: cacheProvider}
			got := waker.WakeEnabled(context.Background(), tt.sandboxNS, tt.sandboxName)
			assert.Equal(t, tt.want, got)
		})
	}
}

type wakeTestCache struct {
	cachepkg.Provider
	client ctrl.Client
}

func (c *wakeTestCache) GetClient() ctrl.Client { return c.client }

func (c *wakeTestCache) GetAPIReader() ctrl.Reader { return c.client }

// newPausedSandbox creates a Sandbox CR in Paused state with Paused condition True.
func newPausedSandbox(name, namespace string, shutdownTime *metav1.Time) *agentsv1alpha1.Sandbox {
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       types.UID("uid-" + name),
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxIsClaimed: "true",
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			Paused:       true,
			ShutdownTime: shutdownTime,
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxPaused,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionTrue,
				},
			},
			PodInfo: agentsv1alpha1.PodInfo{
				PodIP: "10.0.0.1",
			},
		},
	}
	return sbx
}

func TestWakeSkipsUndeliveredSandboxWithOldRoute(t *testing.T) {
	sbx := newPausedSandbox("unlabeled", "default", nil)
	delete(sbx.Labels, agentsv1alpha1.LabelSandboxIsClaimed)
	sbx.ResourceVersion = "10"
	cacheProvider, fc, err := cachetest.NewTestCache(t, sbx)
	require.NoError(t, err)

	oldRoute, err := crroute.FromSandbox(sbx)
	require.NoError(t, err)
	routes := registry.NewRegistry()
	require.Equal(t, sandboxroute.EventResultApplied, routes.Upsert(oldRoute).Result)
	previousRegistry := registry.GetRegistry
	registry.GetRegistry = func() *registry.Registry { return routes }
	t.Cleanup(func() { registry.GetRegistry = previousRegistry })

	waker := &Waker{cache: cacheProvider}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.ErrorContains(t, waker.Wake(ctx, sbx.Namespace, sbx.Name, sbx.UID), "undelivered sandbox")
	var observed agentsv1alpha1.Sandbox
	require.NoError(t, fc.Get(t.Context(), ctrl.ObjectKeyFromObject(sbx), &observed))
	assert.True(t, observed.Spec.Paused)
	currentRoute, found := routes.Get(oldRoute.ID)
	require.True(t, found)
	assert.Equal(t, oldRoute, currentRoute)
}

func TestWakeRejectsStaleStandaloneRoute(t *testing.T) {
	box := newPausedSandbox("direct", "default", nil)
	box.Labels = nil
	box.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{
		Resume: &agentsv1alpha1.ResumePolicy{OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{}},
	}
	provider, cli, err := cachetest.NewTestCache(t, box)
	require.NoError(t, err)
	waker := &Waker{cache: provider}
	require.ErrorContains(t, waker.Wake(t.Context(), box.Namespace, box.Name, "old-uid"), "no longer eligible")
	require.NoError(t, cli.Get(t.Context(), ctrl.ObjectKeyFromObject(box), box))
	require.True(t, box.Spec.Paused)
	box.Spec.AutoPausePolicy = nil
	require.NoError(t, cli.Update(t.Context(), box))
	require.ErrorContains(t, waker.Wake(t.Context(), box.Namespace, box.Name, box.UID), "undelivered")
	require.NoError(t, cli.Get(t.Context(), ctrl.ObjectKeyFromObject(box), box))
	require.True(t, box.Spec.Paused)
}

func TestStandaloneWakeChecksWriteTarget(t *testing.T) {
	removeRule := func(box *agentsv1alpha1.Sandbox) { box.Spec.AutoPausePolicy = nil }
	requireHeader := func(box *agentsv1alpha1.Sandbox) {
		box.Spec.AutoPausePolicy.Resume.OnIngressTraffic.RequestMatches = []agentsv1alpha1.IngressTrafficRequestMatch{{
			Headers: []agentsv1alpha1.IngressTrafficHeaderMatch{{Name: "x-wake", Values: []string{"yes"}}},
		}}
	}
	for _, tt := range []struct {
		name    string
		change  func(*agentsv1alpha1.Sandbox)
		inCache bool
		atPatch bool
	}{
		{name: "adopted", change: func(box *agentsv1alpha1.Sandbox) {
			parent := &metav1.ObjectMeta{Name: "service", UID: "parent"}
			box.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(parent, agentsv1alpha1.GroupVersion.WithKind("SessionService"))}
		}},
		{name: "retained failure", change: func(box *agentsv1alpha1.Sandbox) {
			box.Labels = map[string]string{agentsv1alpha1.LabelSandboxReservedFailed: agentsv1alpha1.True}
		}},
		{name: "rule removed", change: removeRule},
		{name: "rule removed during patch", change: removeRule, atPatch: true},
		{name: "rule removal already observed", change: removeRule, inCache: true},
		{name: "expired", change: func(box *agentsv1alpha1.Sandbox) {
			past := metav1.NewTime(time.Now().Add(-time.Hour))
			box.Spec.ShutdownTime = &past
		}},
		{name: "new matcher rejects request", change: requireHeader},
		{name: "new matcher rejects request during patch", change: requireHeader, atPatch: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			observed := newPausedSandbox("standalone", "default", nil)
			observed.ResourceVersion = "10"
			observed.Labels = nil
			observed.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{
				Resume: &agentsv1alpha1.ResumePolicy{OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{}},
			}
			provider, cli, err := cachetest.NewTestCache(t, observed)
			require.NoError(t, err)
			changed := observed.DeepCopy()
			tt.change(changed)
			if !tt.atPatch {
				require.NoError(t, cli.Update(t.Context(), changed))
			}
			// Keep the informer behind the API reader. A concurrent edit at
			// Patch must conflict with the optimistic resourceVersion.
			attempts, writes := 0, 0
			cache := cachetest.InterceptClient(provider, interceptor.Funcs{
				Get: func(ctx context.Context, c ctrl.WithWatch, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
					if tt.inCache {
						return c.Get(ctx, key, obj, opts...)
					}
					observed.DeepCopyInto(obj.(*agentsv1alpha1.Sandbox))
					return nil
				},
				Patch: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, patch ctrl.Patch, opts ...ctrl.PatchOption) error {
					attempts++
					if tt.atPatch && attempts == 1 {
						require.NoError(t, cli.Update(ctx, changed))
					}
					err := c.Patch(ctx, obj, patch, opts...)
					if err == nil {
						writes++
					}
					return err
				},
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			err = (&Waker{cache: cache}).Wake(ctx, observed.Namespace, observed.Name, observed.UID)
			var stored agentsv1alpha1.Sandbox
			require.NoError(t, cli.Get(t.Context(), ctrl.ObjectKeyFromObject(observed), &stored))
			require.Equal(t, observed.UID, stored.UID)
			t.Logf("attempts=%d writes=%d rv=%s paused=%t", attempts, writes, stored.ResourceVersion, stored.Spec.Paused)
			assert.True(t, stored.Spec.Paused)
			assert.Equal(t, changed.ResourceVersion, stored.ResourceVersion)
			assert.Zero(t, writes)
			if tt.atPatch {
				assert.Equal(t, 1, attempts)
			} else {
				assert.Zero(t, attempts)
			}
			assert.Error(t, err)
			assert.NoError(t, ctx.Err(), "rejection must precede the readiness wait")
		})
	}
}

func TestStandaloneWakeTimeout(t *testing.T) {
	disableAutoPause := func(box *agentsv1alpha1.Sandbox) { box.Spec.PauseTime = nil }
	changeTimeout := func(d time.Duration) func(*agentsv1alpha1.Sandbox) {
		return func(box *agentsv1alpha1.Sandbox) {
			box.Spec.AutoPausePolicy.Resume.OnIngressTraffic.PauseTimeout = &metav1.Duration{Duration: d}
		}
	}
	const forever = timeout.ForeverReservePausedSandboxDuration
	for _, tt := range []struct {
		name              string
		startShutdownOnly bool
		change            func(*agentsv1alpha1.Sandbox)
		atPatch           bool
		wantPause         time.Duration
		wantShutdown      time.Duration
	}{
		{name: "auto-pause", wantPause: 10 * time.Minute, wantShutdown: forever},
		{name: "shutdown only with current cache", startShutdownOnly: true, wantShutdown: time.Hour},
		{name: "shutdown only with stale cache", change: disableAutoPause, wantShutdown: time.Hour},
		{name: "shutdown only after conflict", change: disableAutoPause, atPatch: true, wantShutdown: time.Hour},
		{
			name: "auto-pause enabled after conflict", startShutdownOnly: true, atPatch: true,
			change: func(box *agentsv1alpha1.Sandbox) {
				box.Spec.PauseTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
			},
			wantPause: 10 * time.Minute, wantShutdown: forever,
		},
		{name: "no deadlines after conflict", atPatch: true, change: func(box *agentsv1alpha1.Sandbox) {
			box.Spec.PauseTime, box.Spec.ShutdownTime = nil, nil
		}},
		{name: "new interval with stale cache", change: changeTimeout(20 * time.Minute), wantPause: 20 * time.Minute, wantShutdown: forever},
		{name: "new interval below floor after conflict", change: changeTimeout(30 * time.Second), atPatch: true, wantPause: 5 * time.Minute, wantShutdown: forever},
		{name: "no rearm after conflict", change: changeTimeout(0), atPatch: true, wantShutdown: forever},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				now := time.Now()
				deadline := func(offset time.Duration) *metav1.Time {
					if offset == 0 {
						return nil
					}
					return &metav1.Time{Time: now.Add(offset)}
				}
				box := newPausedSandbox("timeout", "default", deadline(time.Hour))
				box.Labels = nil
				if !tt.startShutdownOnly {
					box.Spec.PauseTime = deadline(-time.Minute)
				}
				box.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{
					Resume: &agentsv1alpha1.ResumePolicy{OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{
						PauseTimeout: &metav1.Duration{Duration: 10 * time.Minute},
					}},
				}
				provider, cli, err := cachetest.NewTestCacheWithSandboxStatusNotifications(t)
				require.NoError(t, err)
				require.NoError(t, cli.Create(t.Context(), box))
				require.NoError(t, cli.Status().Update(t.Context(), box))
				latest := box.DeepCopy()
				if tt.change != nil {
					tt.change(latest)
					if !tt.atPatch {
						require.NoError(t, cli.Update(t.Context(), latest))
					}
				}

				attempts, writes := 0, 0
				cache := cachetest.InterceptClient(provider, interceptor.Funcs{
					// Keep the informer at the initial version throughout the wake.
					Get: func(ctx context.Context, c ctrl.WithWatch, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
						box.DeepCopyInto(obj.(*agentsv1alpha1.Sandbox))
						return nil
					},
					Patch: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, patch ctrl.Patch, opts ...ctrl.PatchOption) error {
						attempts++
						if tt.atPatch && attempts == 1 {
							if err := cli.Update(ctx, latest); err != nil {
								return err
							}
						}
						if err := c.Patch(ctx, obj, patch, opts...); err != nil {
							return err
						}
						writes++
						// Only notify readiness after a successful resume write.
						ready := obj.(*agentsv1alpha1.Sandbox).DeepCopy()
						ready.Status.Phase = agentsv1alpha1.SandboxRunning
						ready.Status.Conditions = []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}
						return cli.Status().Update(ctx, ready)
					},
				})
				require.NoError(t, (&Waker{cache: cache}).Wake(t.Context(), box.Namespace, box.Name, box.UID))
				var stored agentsv1alpha1.Sandbox
				require.NoError(t, cli.Get(t.Context(), ctrl.ObjectKeyFromObject(box), &stored))
				require.Equal(t, box.UID, stored.UID)
				require.False(t, stored.Spec.Paused)
				require.Equal(t, 1, writes)
				if tt.atPatch {
					require.Equal(t, 2, attempts)
				} else {
					require.Equal(t, 1, attempts)
				}
				assert.Equal(t, deadline(tt.wantPause), stored.Spec.PauseTime)
				assert.Equal(t, deadline(tt.wantShutdown), stored.Spec.ShutdownTime)
			})
		})
	}
}

func TestConcurrentStandaloneWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		box := newPausedSandbox("concurrent", "default", nil)
		box.Labels = nil
		box.Spec.PauseTime = &metav1.Time{Time: time.Now().Add(-time.Minute)}
		box.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{
			Resume: &agentsv1alpha1.ResumePolicy{OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{
				PauseTimeout: &metav1.Duration{Duration: 10 * time.Minute},
			}},
		}
		provider, cli, err := cachetest.NewTestCacheWithSandboxStatusNotifications(t)
		require.NoError(t, err)
		require.NoError(t, cli.Create(t.Context(), box))
		require.NoError(t, cli.Status().Update(t.Context(), box))

		// Both callers must reach the same version before either can write.
		var attempts, writes atomic.Int32
		start := make(chan struct{})
		cache := cachetest.InterceptClient(provider, interceptor.Funcs{
			Patch: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, patch ctrl.Patch, opts ...ctrl.PatchOption) error {
				attempts.Add(1)
				<-start
				err := c.Patch(ctx, obj, patch, opts...)
				if err == nil {
					writes.Add(1)
				}
				return err
			},
		})
		waker := &Waker{cache: cache}
		results := make(chan error, 2)
		for range 2 {
			go func() { results <- waker.Wake(t.Context(), box.Namespace, box.Name, box.UID) }()
		}
		synctest.Wait()
		close(start)
		synctest.Wait()
		var stored agentsv1alpha1.Sandbox
		require.NoError(t, cli.Get(t.Context(), ctrl.ObjectKeyFromObject(box), &stored))
		require.Equal(t, box.UID, stored.UID)
		require.False(t, stored.Spec.Paused)
		require.Empty(t, results, "both calls must wait for readiness")
		stored.Status.Phase = agentsv1alpha1.SandboxRunning
		stored.Status.Conditions = []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}
		require.NoError(t, cli.Status().Update(t.Context(), &stored))
		for range 2 {
			require.NoError(t, <-results)
		}
		require.EqualValues(t, 2, attempts.Load())
		require.EqualValues(t, 1, writes.Load())
		var final agentsv1alpha1.Sandbox
		require.NoError(t, cli.Get(t.Context(), ctrl.ObjectKeyFromObject(box), &final))
		require.NotNil(t, stored.Spec.PauseTime)
		require.NotNil(t, stored.Spec.ShutdownTime)
		require.Equal(t, stored.Spec.PauseTime, final.Spec.PauseTime)
		require.Equal(t, stored.Spec.ShutdownTime, final.Spec.ShutdownTime)
	})
}

func TestWake(t *testing.T) {
	shutdownTime := time.Now().Add(2 * time.Hour)
	pauseTime := time.Now().Add(1 * time.Hour)

	tests := []struct {
		name         string
		sandboxName  string
		sandboxNS    string
		wakeRule     *agentsv1alpha1.IngressTrafficRule
		shutdownTime *metav1.Time
		pauseTime    *metav1.Time
		// wantPauseSeconds, when > 0, asserts the fresh PauseTime written by
		// the wake is now + wantPauseSeconds (i.e. the resume timeout floor
		// has been applied to the effective value).
		wantPauseSeconds int
		// wantNoPauseTime asserts the wake left no PauseTime behind, i.e.
		// auto-pause was not re-armed (and the stale PauseTime was cleared).
		wantNoPauseTime bool
		skipCreate      bool
		simulateResume  bool
		expectError     string
	}{
		{
			name:        "sandbox not found returns error",
			sandboxName: "nonexistent",
			sandboxNS:   "default",
			skipCreate:  true,
			expectError: "not found",
		},
		{
			// The rule carries no PauseTimeout and none is defaulted: the wake
			// must clear the stale PauseTime so the controller does not
			// re-pause immediately.
			name:            "wake without rule pause timeout does not re-arm auto-pause",
			sandboxName:     "sbx-no-rearm",
			sandboxNS:       "default",
			wakeRule:        &agentsv1alpha1.IngressTrafficRule{},
			shutdownTime:    &metav1.Time{Time: shutdownTime},
			pauseTime:       &metav1.Time{Time: pauseTime},
			wantNoPauseTime: true,
			simulateResume:  true,
		},
		{
			// A sandbox without any wake rule behaves the same way: the wake
			// (driven by the registry flag) does not re-arm auto-pause.
			name:            "wake without wake rule does not re-arm auto-pause",
			sandboxName:     "sbx-no-rule",
			sandboxNS:       "default",
			shutdownTime:    &metav1.Time{Time: shutdownTime},
			pauseTime:       &metav1.Time{Time: pauseTime},
			wantNoPauseTime: true,
			simulateResume:  true,
		},
		{
			name:        "wake with rule pause timeout below resume floor is raised to floor",
			sandboxName: "sbx-rule-below-floor",
			sandboxNS:   "default",
			wakeRule: &agentsv1alpha1.IngressTrafficRule{
				// The create API allows wake timeouts as short as 30s; the
				// written PauseTime must not expire mid-resume.
				PauseTimeout: &metav1.Duration{Duration: 30 * time.Second},
			},
			shutdownTime:     &metav1.Time{Time: shutdownTime},
			pauseTime:        &metav1.Time{Time: pauseTime},
			wantPauseSeconds: 300,
			simulateResume:   true,
		},
		{
			name:        "wake with rule pause timeout above resume floor unchanged",
			sandboxName: "sbx-rule-above-floor",
			sandboxNS:   "default",
			wakeRule: &agentsv1alpha1.IngressTrafficRule{
				PauseTimeout: &metav1.Duration{Duration: 600 * time.Second},
			},
			shutdownTime:     &metav1.Time{Time: shutdownTime},
			pauseTime:        &metav1.Time{Time: pauseTime},
			wantPauseSeconds: 600,
			simulateResume:   true,
		},
		{
			name:        "non-positive rule pause timeout does not re-arm auto-pause",
			sandboxName: "sbx-rule-non-positive",
			sandboxNS:   "default",
			wakeRule: &agentsv1alpha1.IngressTrafficRule{
				PauseTimeout: &metav1.Duration{Duration: -5 * time.Second},
			},
			shutdownTime:    &metav1.Time{Time: shutdownTime},
			pauseTime:       &metav1.Time{Time: pauseTime},
			wantNoPauseTime: true,
			simulateResume:  true,
		},
		{
			name:           "wake preserves nil ShutdownTime",
			sandboxName:    "sbx-nil-shutdown",
			sandboxNS:      "default",
			shutdownTime:   nil,
			pauseTime:      nil,
			simulateResume: true,
		},
		{
			// Shutdown-only sandbox (no PauseTime): wake must not inject a
			// PauseTime that would convert it into auto-pause mode.
			name:            "wake shutdown-only sandbox preserves nil PauseTime",
			sandboxName:     "sbx-shutdown-only",
			sandboxNS:       "default",
			shutdownTime:    &metav1.Time{Time: shutdownTime},
			pauseTime:       nil,
			wantNoPauseTime: true,
			simulateResume:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skipCreate {
				// Test with no sandbox in the cluster
				cacheProvider, _, err := cachetest.NewTestCache(t)
				require.NoError(t, err)
				require.NoError(t, cacheProvider.Run(t.Context()))
				t.Cleanup(func() { cacheProvider.Stop(t.Context()) })

				waker := &Waker{cache: cacheProvider}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				err = waker.Wake(ctx, tt.sandboxNS, tt.sandboxName, "missing")
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}

			sbx := newPausedSandbox(tt.sandboxName, tt.sandboxNS, tt.shutdownTime)
			if tt.pauseTime != nil {
				sbx.Spec.PauseTime = tt.pauseTime
			}
			if tt.wakeRule != nil {
				sbx.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{
					Resume: &agentsv1alpha1.ResumePolicy{
						OnIngressTraffic: tt.wakeRule,
					},
				}
			}

			cacheProvider, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cacheProvider.Run(t.Context()))
			t.Cleanup(func() { cacheProvider.Stop(t.Context()) })

			// Create sandbox with status
			require.NoError(t, fc.Create(t.Context(), sbx))
			require.NoError(t, fc.Status().Update(t.Context(), sbx))
			time.Sleep(10 * time.Millisecond)

			waker := &Waker{cache: cacheProvider}

			if tt.simulateResume {
				mockMgr := cacheProvider.GetMockManager()
				mockMgr.AddWaitReconcileKey(sbx)

				modified := sbx.DeepCopy()
				mergeFrom := ctrl.MergeFrom(sbx)
				time.AfterFunc(20*time.Millisecond, func() {
					modified.Status.Phase = agentsv1alpha1.SandboxRunning
					modified.Status.Conditions = []metav1.Condition{
						{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "Resume"},
					}
					_ = fc.Status().Patch(t.Context(), modified, mergeFrom)
				})
			}

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			err = waker.Wake(ctx, tt.sandboxNS, tt.sandboxName, sbx.UID)
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}
			require.NoError(t, err)

			// Verify the sandbox was unpaused
			var updated agentsv1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), ctrl.ObjectKey{Namespace: tt.sandboxNS, Name: tt.sandboxName}, &updated))
			assert.False(t, updated.Spec.Paused, "sandbox should be unpaused after wake")

			// Auto-pause wakes overwrite ShutdownTime with the "forever"
			// retention horizon (now + 100 years); other modes leave it
			// untouched.
			if tt.pauseTime != nil && tt.shutdownTime != nil {
				require.NotNil(t, updated.Spec.ShutdownTime, "ShutdownTime should be set for auto-pause wakes")
				wantShutdown := time.Now().Add(timeout.ForeverReservePausedSandboxDuration)
				assert.WithinDuration(t, wantShutdown, updated.Spec.ShutdownTime.Time, 10*time.Second,
					"auto-pause wake must set ShutdownTime to the forever retention horizon")
			} else if tt.shutdownTime != nil {
				require.NotNil(t, updated.Spec.ShutdownTime, "ShutdownTime should be preserved")
				assert.WithinDuration(t, tt.shutdownTime.Time, updated.Spec.ShutdownTime.Time, time.Second)
			}

			// Verify PauseTime is not injected for never-timeout or shutdown-only sandboxes
			if tt.pauseTime == nil {
				assert.Nil(t, updated.Spec.PauseTime, "PauseTime should not be injected for non-auto-pause sandboxes")
			}

			// Without a positive rule PauseTimeout the wake must not leave a
			// PauseTime behind, otherwise the controller would re-pause the
			// sandbox immediately.
			if tt.wantNoPauseTime {
				assert.Nil(t, updated.Spec.PauseTime, "wake without PauseTimeout must clear the stale PauseTime")
			}

			// Verify the fresh PauseTime carries the floored effective timeout
			if tt.wantPauseSeconds > 0 {
				require.NotNil(t, updated.Spec.PauseTime, "PauseTime should be written for auto-pause sandboxes")
				wantPauseTime := time.Now().Add(time.Duration(tt.wantPauseSeconds) * time.Second)
				assert.WithinDuration(t, wantPauseTime, updated.Spec.PauseTime.Time, 10*time.Second,
					"fresh PauseTime must reflect the effective (floored) wake timeout")
			}
		})
	}
}

func TestWakeRouteConfirmationAfterResume(t *testing.T) {
	tests := []struct {
		name            string
		replaceIdentity bool
		wantErr         error
		wantIP          string
	}{
		{name: "deadline expired uses bounded confirmation", wantIP: "10.0.0.2"},
		{name: "replaced instance stops route publication", replaceIdentity: true, wantErr: claim.ErrSandboxIdentityChanged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origGetRegistry := registry.GetRegistry
			reg := registry.NewRegistry()
			registry.GetRegistry = func() *registry.Registry { return reg }
			t.Cleanup(func() { registry.GetRegistry = origGetRegistry })

			synctest.Test(t, func(t *testing.T) {
				const requestTimeout = time.Second
				paused := newPausedSandbox("wake-route-deadline", "default", nil)
				paused.ResourceVersion = "10"
				builder, err := controllers.NewMockManagerBuilder(t)
				require.NoError(t, err)
				stored := fake.NewClientBuilder().WithScheme(builder.Build().GetScheme()).
					WithStatusSubresource(paused).WithObjects(paused).Build()
				deadlineAware := interceptor.NewClient(stored, interceptor.Funcs{
					Get: func(ctx context.Context, c ctrl.WithWatch, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
						if err := ctx.Err(); err != nil {
							return err
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})

				requestCtx, cancel := context.WithTimeout(t.Context(), requestTimeout)
				defer cancel()
				waitReadStarted := make(chan struct{})
				waitClient := interceptor.NewClient(stored, interceptor.Funcs{
					Get: func(ctx context.Context, _ ctrl.WithWatch, _ ctrl.ObjectKey, _ ctrl.Object, _ ...ctrl.GetOption) error {
						close(waitReadStarted)
						<-ctx.Done()
						<-requestCtx.Done()
						return ctx.Err()
					},
				})
				waitCache, err := cachepkg.NewCache(builder.WithClient(waitClient).Build(), false)
				require.NoError(t, err)
				waker := &Waker{cache: &wakeTestCache{Provider: waitCache, client: deadlineAware}}
				finished := make(chan error, 1)
				go func() { finished <- waker.Wake(requestCtx, paused.Namespace, paused.Name, paused.UID) }()
				synctest.Wait()
				select {
				case <-waitReadStarted:
				default:
					t.Fatal("Wake did not start waiting for readiness")
				}
				value, ok := waitCache.GetWaitHooks().Load(cacheutils.WaitHookKey(paused))
				require.True(t, ok)
				entry := value.(*cacheutils.WaitEntry[*agentsv1alpha1.Sandbox])

				time.Sleep(requestTimeout - time.Millisecond)
				var latest agentsv1alpha1.Sandbox
				require.NoError(t, stored.Get(t.Context(), ctrl.ObjectKeyFromObject(paused), &latest))
				require.False(t, latest.Spec.Paused)
				latest.Status.Phase = agentsv1alpha1.SandboxRunning
				latest.Status.Conditions = []metav1.Condition{
					{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
				}
				latest.Status.PodInfo.PodIP = "10.0.0.1"
				require.NoError(t, stored.Status().Update(t.Context(), &latest))
				entry.Observe(latest.DeepCopy())
				require.NoError(t, requestCtx.Err())

				if tt.replaceIdentity {
					require.NoError(t, stored.Delete(t.Context(), &latest))
					replacement := latest.DeepCopy()
					replacement.UID = "replacement-uid"
					replacement.ResourceVersion = ""
					require.NoError(t, stored.Create(t.Context(), replacement))
				} else {
					latest.Status.PodInfo.PodIP = tt.wantIP
					require.NoError(t, stored.Status().Update(t.Context(), &latest))
				}

				err = <-finished
				require.ErrorIs(t, requestCtx.Err(), context.DeadlineExceeded)
				if tt.wantErr != nil {
					require.ErrorIs(t, err, tt.wantErr)
					_, present := reg.Get("default--wake-route-deadline")
					assert.False(t, present, "failed confirmation must not publish a route")
					return
				}
				require.NoError(t, err)
				route, present := reg.Get("default--wake-route-deadline")
				require.True(t, present)
				assert.Equal(t, tt.wantIP, route.IP)
				assert.Equal(t, latest.ResourceVersion, route.ResourceVersion)
			})
		})
	}
}
