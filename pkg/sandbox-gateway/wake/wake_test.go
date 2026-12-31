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
	"github.com/openkruise/agents/pkg/utils/expectations"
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

func TestCanWakeReadsSandboxOnce(t *testing.T) {
	box := newPausedSandbox("sbx", "default", nil)
	box.Spec.AutoPausePolicy.Resume.OnIngressTraffic.RequestMatches = []agentsv1alpha1.IngressTrafficRequestMatch{{
		Headers: []agentsv1alpha1.IngressTrafficHeaderMatch{{Name: "X-Wake", Values: []string{"yes"}}},
	}}
	provider, client, err := cachetest.NewTestCache(t, box)
	require.NoError(t, err)
	counted := &wakeTestCache{Provider: provider, Client: client}
	reads := 0
	waker := &Waker{cache: cachetest.InterceptClient(counted, interceptor.Funcs{
		Get: func(ctx context.Context, c ctrl.WithWatch, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
			reads++
			return c.Get(ctx, key, obj, opts...)
		},
	})}

	// Even when the route lacks the wake flag, the same read supplies the
	// UID, the newly enabled rule and its request matchers.
	route := sandboxroute.Route{Namespace: box.Namespace, Name: box.Name, UID: box.UID}
	assert.True(t, waker.CanWake(t.Context(), route, func(string) []string { return []string{"yes"} }))
	assert.Equal(t, 1, reads)
	assert.Zero(t, counted.apiReads)
}

type wakeTestCache struct {
	cachepkg.Provider
	ctrl.Client
	apiReads int
}

func (c *wakeTestCache) GetClient() ctrl.Client { return c.Client }

func (c *wakeTestCache) GetAPIReader() ctrl.Reader { return c }

func (c *wakeTestCache) Get(ctx context.Context, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
	c.apiReads++
	return c.Client.Get(ctx, key, obj, opts...)
}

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
			Paused:          true,
			AutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{Resume: &agentsv1alpha1.ResumePolicy{OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{}}},
			ShutdownTime:    shutdownTime,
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

func useWakeRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	routes := registry.NewRegistry()
	previousRegistry := registry.GetRegistry
	registry.GetRegistry = func() *registry.Registry { return routes }
	t.Cleanup(func() { registry.GetRegistry = previousRegistry })
	return routes
}

func TestWakeStaleInformer(t *testing.T) {
	for _, tt := range []struct {
		name      string
		ready     bool
		change    func(*agentsv1alpha1.Sandbox)
		wantError string
	}{
		{name: "missing sandbox", wantError: "not found"},
		{name: "undelivered sandbox", wantError: "not eligible", change: func(box *agentsv1alpha1.Sandbox) {
			box.Labels[agentsv1alpha1.LabelSandboxIsClaimed] = agentsv1alpha1.False
		}},
		{name: "removed rule", wantError: ErrRuleMismatch.Error(), change: func(box *agentsv1alpha1.Sandbox) {
			box.Spec.AutoPausePolicy = nil
		}},
		{name: "deletion after Ready", ready: true, wantError: "not eligible", change: func(box *agentsv1alpha1.Sandbox) {
			now := metav1.Now()
			box.DeletionTimestamp = &now
			box.Finalizers = []string{"test"}
		}},
		{name: "another resume won", ready: true, change: func(box *agentsv1alpha1.Sandbox) {
			// A lagging informer must not trigger another live read on Ready.
			expectations.ResourceVersionExpectationExpect(box)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cached := newPausedSandbox("stale", "default", nil)
			cached.ResourceVersion = "10"
			original, err := crroute.OrdinaryRoute(cached)
			require.NoError(t, err)
			routes := useWakeRegistry(t)
			require.Equal(t, sandboxroute.EventResultApplied, routes.Upsert(original).Result)
			if tt.ready {
				cached.ResourceVersion = "11"
				cached.Spec.Paused = false
				cached.Status.Phase = agentsv1alpha1.SandboxRunning
				cached.Status.Conditions = []metav1.Condition{
					{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
				}
			}
			var objects []ctrl.Object
			if tt.change != nil {
				latest := cached.DeepCopy()
				latest.ResourceVersion = "12"
				tt.change(latest)
				t.Cleanup(func() { expectations.ResourceVersionExpectationDelete(latest) })
				objects = append(objects, latest)
			}
			provider, client, err := cachetest.NewTestCache(t, objects...)
			require.NoError(t, err)
			counted := &wakeTestCache{Provider: provider, Client: client}
			waker := &Waker{cache: cachetest.InterceptClient(counted, interceptor.Funcs{
				Get: func(_ context.Context, _ ctrl.WithWatch, _ ctrl.ObjectKey, obj ctrl.Object, _ ...ctrl.GetOption) error {
					cached.DeepCopyInto(obj.(*agentsv1alpha1.Sandbox))
					return nil
				},
				Patch: func(context.Context, ctrl.WithWatch, ctrl.Object, ctrl.Patch, ...ctrl.PatchOption) error {
					t.Fatal("unexpected resume write")
					return nil
				},
			})}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			route, err := waker.Wake(ctx, original, nil)
			assert.Equal(t, 1, counted.apiReads)
			if tt.wantError == "" {
				require.NoError(t, err)
				assert.True(t, route.CanRouteTraffic())
				assert.Equal(t, "12", route.ResourceVersion)
				return
			}
			require.ErrorContains(t, err, tt.wantError)
			current, found := routes.Get(original.ID)
			require.True(t, found)
			assert.Equal(t, original, current)
		})
	}
}

func TestWakeRechecksConflictingWrite(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantError string
		change    func(*agentsv1alpha1.Sandbox)
	}{
		{"lost eligibility", "not eligible", func(box *agentsv1alpha1.Sandbox) {
			box.Labels = map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: "false"}
		}},
		{"another resume won", "", func(box *agentsv1alpha1.Sandbox) {
			box.Spec.Paused = false
			box.Spec.AutoPausePolicy = nil
			box.Status.Phase = agentsv1alpha1.SandboxRunning
			box.Status.Conditions = []metav1.Condition{
				{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
			}
		}},
		{"same name replacement", "no longer authorized", func(box *agentsv1alpha1.Sandbox) {
			box.UID = "replacement"
		}},
		{"rotated credential", "no longer authorized", func(box *agentsv1alpha1.Sandbox) {
			box.Annotations = map[string]string{agentsv1alpha1.AnnotationRuntimeAccessToken: "rotated"}
		}},
		{"changed matcher", ErrRuleMismatch.Error(), func(box *agentsv1alpha1.Sandbox) {
			box.Spec.AutoPausePolicy.Resume.OnIngressTraffic.RequestMatches = []agentsv1alpha1.IngressTrafficRequestMatch{{
				Headers: []agentsv1alpha1.IngressTrafficHeaderMatch{{Name: "X-Wake", Values: []string{"yes"}}},
			}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box := newPausedSandbox("direct", "default", nil)
			box.Labels = nil
			box.ResourceVersion = "10"
			original, err := crroute.OrdinaryRoute(box)
			require.NoError(t, err)
			provider, _, err := cachetest.NewTestCache(t, box)
			require.NoError(t, err)
			stored := fake.NewClientBuilder().WithScheme(provider.GetClient().Scheme()).WithObjects(box).Build()
			writes := 0
			concurrent := interceptor.NewClient(stored, interceptor.Funcs{
				Patch: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, patch ctrl.Patch, opts ...ctrl.PatchOption) error {
					writes++
					if writes == 1 {
						changed := box.DeepCopy()
						tc.change(changed)
						require.NoError(t, c.Update(ctx, changed))
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			counted := &wakeTestCache{Provider: provider, Client: concurrent}
			waker := &Waker{cache: counted}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, err = waker.Wake(ctx, original, nil)
			require.Equal(t, 2, counted.apiReads, "one initial read and one conflict retry")
			require.Equal(t, 1, writes, "only the initial, conflicting patch should be attempted")
			require.NoError(t, stored.Get(ctx, ctrl.ObjectKeyFromObject(box), box))
			if tc.wantError == "" {
				require.NoError(t, err)
				assert.False(t, box.Spec.Paused)
				return
			}
			require.ErrorContains(t, err, tc.wantError)
			assert.True(t, box.Spec.Paused)
		})
	}
}

func TestWakeDeadlines(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		direct                 bool
		pauseOnly              bool
		retention              bool
		shutdownOnly           bool
		autoPause              bool
		ruleTimeout            time.Duration
		clearTimeoutOnConflict bool
		updatedAfterRead       bool
		delayedInformer        bool
		staleReady             bool
		wantPause              time.Duration
	}{
		{name: "auto-pause-clears-stale-deadline", autoPause: true},
		{name: "direct-preserves-shutdown-on-conflict", direct: true, autoPause: true, ruleTimeout: 10 * time.Minute, clearTimeoutOnConflict: true},
		{name: "direct-rearms-without-shutdown", direct: true, autoPause: true, pauseOnly: true, ruleTimeout: 10 * time.Minute, wantPause: 10 * time.Minute},
		{name: "direct-with-paused-retention", direct: true, autoPause: true, retention: true},
		{name: "direct-with-retention-keeps-no-shutdown", direct: true, autoPause: true, pauseOnly: true, retention: true},
		{name: "unrelated-update-before-wake", delayedInformer: true},
		{name: "informer-advances-before-patch", updatedAfterRead: true, autoPause: true, ruleTimeout: 10 * time.Minute},
		{name: "peer-pause-before-informer", staleReady: true},
		{name: "timeout-below-resume-floor", autoPause: true, ruleTimeout: 30 * time.Second, wantPause: 5 * time.Minute},
		{name: "timeout-above-resume-floor", autoPause: true, ruleTimeout: 10 * time.Minute, wantPause: 10 * time.Minute},
		{name: "negative-timeout-clears-stale-deadline", autoPause: true, ruleTimeout: -5 * time.Second},
		{name: "unlimited"},
		{name: "shutdown-only", shutdownOnly: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			useWakeRegistry(t)
			sbx := newPausedSandbox(tt.name, "default", nil)
			sbx.ResourceVersion = "10"
			if (tt.autoPause && !tt.pauseOnly) || tt.shutdownOnly {
				sbx.Spec.ShutdownTime = &metav1.Time{Time: time.Now().Add(2 * time.Hour)}
			}
			if tt.autoPause {
				sbx.Spec.PauseTime = &metav1.Time{Time: time.Now().Add(time.Hour)}
			}
			if tt.ruleTimeout != 0 {
				sbx.Spec.AutoPausePolicy.Resume.OnIngressTraffic.PauseTimeout = &metav1.Duration{Duration: tt.ruleTimeout}
			}
			if tt.direct {
				sbx.Labels = nil
			}
			if tt.retention {
				sbx.Annotations = map[string]string{agentsv1alpha1.AnnotationReservePausedSandboxDuration: "2h"}
			}
			original, err := crroute.OrdinaryRoute(sbx)
			require.NoError(t, err)
			provider, client, err := cachetest.NewTestCache(t, sbx)
			require.NoError(t, err)
			if tt.delayedInformer {
				updated := sbx.DeepCopy()
				updated.Annotations = map[string]string{"unrelated": "changed"}
				require.NoError(t, client.Update(t.Context(), updated))
			}
			wantShutdown := timeout.GetTimeoutFromSandbox(sbx).ShutdownTime
			attempts := 0
			counted := &wakeTestCache{Provider: provider, Client: client}
			waker := &Waker{cache: cachetest.InterceptClient(counted, interceptor.Funcs{
				Get: func(ctx context.Context, c ctrl.WithWatch, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
					if tt.updatedAfterRead && attempts == 0 {
						updated := sbx.DeepCopy()
						updated.Spec.AutoPausePolicy.Resume.OnIngressTraffic.PauseTimeout = nil
						require.NoError(t, c.Update(ctx, updated))
					}
					if tt.staleReady {
						// The peer already published Paused@10.
						older := obj.(*agentsv1alpha1.Sandbox)
						sbx.DeepCopyInto(older)
						older.ResourceVersion = "9"
						older.Spec.Paused = false
						older.Status.Phase = agentsv1alpha1.SandboxRunning
						older.Status.Conditions = []metav1.Condition{
							{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
						}
						return nil
					}
					if tt.delayedInformer || tt.clearTimeoutOnConflict {
						sbx.DeepCopyInto(obj.(*agentsv1alpha1.Sandbox))
						return nil
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, c ctrl.WithWatch, obj ctrl.Object, patch ctrl.Patch, opts ...ctrl.PatchOption) error {
					attempts++
					if tt.clearTimeoutOnConflict && attempts == 1 {
						changed := sbx.DeepCopy()
						changed.Spec.AutoPausePolicy.Resume.OnIngressTraffic.PauseTimeout = nil
						wantShutdown = wantShutdown.Add(time.Hour)
						changed.Spec.ShutdownTime = &metav1.Time{Time: wantShutdown}
						require.NoError(t, c.Update(ctx, changed))
					}
					// The controller cannot finish resume before the spec write wins.
					if err := c.Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					running := obj.(*agentsv1alpha1.Sandbox).DeepCopy()
					running.Status.Phase = agentsv1alpha1.SandboxRunning
					running.Status.Conditions = []metav1.Condition{
						{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
					}
					return c.Status().Update(ctx, running)
				},
			})}

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			start := timeout.NormalizeTime(time.Now())
			confirmed, err := waker.Wake(ctx, original, nil)
			end := timeout.NormalizeTime(time.Now())
			require.NoError(t, err)
			require.True(t, confirmed.CanRouteTraffic())
			require.Equal(t, attempts, counted.apiReads, "one live read per write attempt")
			if tt.clearTimeoutOnConflict {
				require.Equal(t, 2, attempts)
			} else {
				require.Equal(t, 1, attempts)
			}
			var updated agentsv1alpha1.Sandbox
			require.NoError(t, client.Get(ctx, ctrl.ObjectKeyFromObject(sbx), &updated))
			assert.False(t, updated.Spec.Paused)

			if tt.autoPause && (!tt.direct || (tt.retention && !wantShutdown.IsZero())) {
				require.NotNil(t, updated.Spec.ShutdownTime)
				d := timeout.ForeverReservePausedSandboxDuration
				assert.WithinRange(t, updated.Spec.ShutdownTime.Time, start.Add(d), end.Add(d))
			} else if wantShutdown.IsZero() {
				assert.Nil(t, updated.Spec.ShutdownTime)
			} else {
				require.NotNil(t, updated.Spec.ShutdownTime)
				assert.Equal(t, wantShutdown, updated.Spec.ShutdownTime.Time.UTC())
			}
			if tt.wantPause == 0 {
				assert.Nil(t, updated.Spec.PauseTime)
			} else {
				require.NotNil(t, updated.Spec.PauseTime)
				assert.WithinRange(t, updated.Spec.PauseTime.Time, start.Add(tt.wantPause), end.Add(tt.wantPause))
			}
		})
	}
}

func TestWakeRouteConfirmationAfterResume(t *testing.T) {
	tests := []struct {
		name             string
		clearExpectation bool
		replaceIdentity  bool
		wantErr          error
		wantIP           string
	}{
		{name: "deadline expired uses bounded confirmation", wantIP: "10.0.0.2"},
		{name: "newer observation clears expectation during confirmation", clearExpectation: true, wantErr: ErrRouteNotReady},
		{name: "replaced instance stops route publication", replaceIdentity: true, wantErr: claim.ErrSandboxIdentityChanged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := useWakeRegistry(t)

			synctest.Test(t, func(t *testing.T) {
				const requestTimeout = time.Second
				paused := newPausedSandbox("wake-route-deadline", "default", nil)
				paused.ResourceVersion = "10"
				builder, err := controllers.NewMockManagerBuilder(t)
				require.NoError(t, err)
				stored := fake.NewClientBuilder().WithScheme(builder.Build().GetScheme()).
					WithStatusSubresource(paused).WithObjects(paused).Build()
				var newer *agentsv1alpha1.Sandbox
				deadlineAware := interceptor.NewClient(stored, interceptor.Funcs{
					Get: func(ctx context.Context, c ctrl.WithWatch, key ctrl.ObjectKey, obj ctrl.Object, opts ...ctrl.GetOption) error {
						if err := ctx.Err(); err != nil {
							return err
						}
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if newer != nil {
							// Reconciliation advances after the read captured the older Ready object.
							expectations.ResourceVersionExpectationObserve(newer)
						}
						return nil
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
				waker := &Waker{cache: &wakeTestCache{Provider: waitCache, Client: deadlineAware}}
				finished := make(chan error, 1)
				original, err := crroute.FromSandbox(paused)
				require.NoError(t, err)
				go func() {
					_, err := waker.Wake(requestCtx, original, nil)
					finished <- err
				}()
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

				if tt.clearExpectation {
					newer = latest.DeepCopy()
					newer.ResourceVersion = "1000"
					expectations.ResourceVersionExpectationExpect(newer)
					t.Cleanup(func() { expectations.ResourceVersionExpectationDelete(newer) })
				} else if tt.replaceIdentity {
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
