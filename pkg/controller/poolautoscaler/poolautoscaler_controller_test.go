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

package poolautoscaler

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/features"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
)

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

func newTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	return scheme
}

func newTestReconciler(objs ...client.Object) *Reconciler {
	scheme := newTestScheme()
	fc := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&agentsv1alpha1.PoolAutoscaler{}).
		WithIndex(&agentsv1alpha1.PoolAutoscaler{}, scaleTargetRefNameIndex, func(obj client.Object) []string {
			pa := obj.(*agentsv1alpha1.PoolAutoscaler)
			if pa.Spec.ScaleTargetRef.Name == "" {
				return nil
			}
			return []string{pa.Spec.ScaleTargetRef.Name}
		}).
		Build()
	return &Reconciler{
		Client:   fc,
		recorder: record.NewFakeRecorder(100),
		monitors: make(map[types.NamespacedName]*capacityMonitor),
	}
}

func boolPtr(v bool) *bool {
	return &v
}

func intOrStrPtr(v intstr.IntOrString) *intstr.IntOrString {
	return &v
}

func newPoolAutoscaler(name, namespace, sbsName string, maxReplicas int32, capacityPolicy *agentsv1alpha1.CapacityPolicy) *agentsv1alpha1.PoolAutoscaler {
	return &agentsv1alpha1.PoolAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: agentsv1alpha1.PoolAutoscalerSpec{
			ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
				Kind: "SandboxSet",
				Name: sbsName,
			},
			MaxReplicas:    maxReplicas,
			CapacityPolicy: capacityPolicy,
		},
	}
}

func newSandboxSet(name, namespace string, specReplicas, statusReplicas, availableReplicas int32) *agentsv1alpha1.SandboxSet {
	return &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  namespace,
			Generation: 1,
		},
		Spec: agentsv1alpha1.SandboxSetSpec{
			Replicas: specReplicas,
		},
		Status: agentsv1alpha1.SandboxSetStatus{
			ObservedGeneration: 1,
			Replicas:           statusReplicas,
			AvailableReplicas:  availableReplicas,
			Conditions: []metav1.Condition{{
				Type:               string(agentsv1alpha1.SandboxSetConditionScalingLimited),
				Status:             metav1.ConditionFalse,
				ObservedGeneration: 1,
				Reason:             "StartupBudgetAvailable",
			}},
		},
	}
}

// ---------------------------------------------------------------------------
// Reconcile tests
// ---------------------------------------------------------------------------

func TestReconcile(t *testing.T) {
	tests := []struct {
		name              string
		objs              []client.Object
		setupMonitors     func(r *Reconciler)
		req               ctrl.Request
		expectError       string
		expectSBSReplicas *int32
		expectDesired     *int32
		expectSuspended   *bool
		// expectScalingActiveReason, when non-empty, asserts that the
		// ScalingActive condition has this reason. Its expected status is
		// ConditionFalse unless expectScalingActiveStatus overrides it.
		expectScalingActiveReason string
		// expectScalingActiveStatus, when non-empty, overrides the expected
		// ScalingActive status (defaults to ConditionFalse).
		expectScalingActiveStatus metav1.ConditionStatus
		expectEventReason         string
	}{
		{
			name:        "PoolAutoscaler not found - returns nil",
			objs:        nil,
			req:         ctrl.Request{NamespacedName: types.NamespacedName{Name: "nonexistent", Namespace: "default"}},
			expectError: "",
		},
		{
			name: "PoolAutoscaler suspended - updates status with suspended=true",
			objs: []client.Object{
				&agentsv1alpha1.PoolAutoscaler{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-pa",
						Namespace: "default",
					},
					Spec: agentsv1alpha1.PoolAutoscalerSpec{
						ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
							Kind: "SandboxSet",
							Name: "test-sbs",
						},
						MaxReplicas: 20,
						Suspend:     boolPtr(true),
					},
				},
			},
			req:             ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pa", Namespace: "default"}},
			expectError:     "",
			expectSuspended: boolPtr(true),
			// The Suspended condition must survive updateStatus: it must not
			// be overwritten by the generic ScalingActive=True/ValidPolicy.
			expectScalingActiveReason: "Suspended",
		},
		{
			name: "SandboxSet not found - returns error",
			objs: []client.Object{
				newPoolAutoscaler("test-pa", "default", "nonexistent-sbs", 20,
					&agentsv1alpha1.CapacityPolicy{
						TargetAvailable: intstr.FromInt32(10),
						Tolerance:       intOrStrPtr(intstr.FromInt32(2)),
					}),
			},
			req:         ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pa", Namespace: "default"}},
			expectError: "not found",
		},
		{
			name: "scale up - available below lower watermark",
			objs: []client.Object{
				newPoolAutoscaler("test-pa", "default", "test-sbs", 20,
					&agentsv1alpha1.CapacityPolicy{
						TargetAvailable: intstr.FromInt32(10),
						Tolerance:       intOrStrPtr(intstr.FromInt32(2)),
					}),
				newSandboxSet("test-sbs", "default", 5, 5, 5),
			},
			// Scale-up requires a fully populated observation window; pre-fill
			// the monitor with a full window of samples matching the fixture.
			setupMonitors: func(r *Reconciler) {
				now := time.Now()
				interval := time.Duration(samplingIntervalSeconds) * time.Second
				monitor := &capacityMonitor{targetRef: "test-sbs", lastSampleAt: now}
				for i := observationWindowSeconds / samplingIntervalSeconds; i > 0; i-- {
					monitor.samples = append(monitor.samples, sample{
						timestamp:      now.Add(-time.Duration(i-1) * interval),
						available:      5,
						statusReplicas: 5,
					})
				}
				r.monitors[types.NamespacedName{Namespace: "default", Name: "test-pa"}] = monitor
			},
			req:               ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pa", Namespace: "default"}},
			expectError:       "",
			expectSBSReplicas: int32Ptr(10),
			expectDesired:     int32Ptr(10),
			// Counterpart to the warm-up case below: once the window is warm the
			// capacity policy is genuinely driving scaling, so ScalingActive is True.
			expectScalingActiveReason: "ValidPolicy",
			expectScalingActiveStatus: metav1.ConditionTrue,
		},
		{
			name: "scale up blocked by SandboxSet ScalingLimited",
			objs: []client.Object{
				newPoolAutoscaler("test-pa", "default", "test-sbs", 20,
					&agentsv1alpha1.CapacityPolicy{
						TargetAvailable: intstr.FromInt32(10),
						Tolerance:       intOrStrPtr(intstr.FromInt32(2)),
					}),
				func() *agentsv1alpha1.SandboxSet {
					sbs := newSandboxSet("test-sbs", "default", 5, 5, 5)
					sbs.Status.Conditions[0].Status = metav1.ConditionTrue
					sbs.Status.Conditions[0].Reason = "StartupBudgetExhausted"
					return sbs
				}(),
			},
			setupMonitors: func(r *Reconciler) {
				now := time.Now()
				interval := time.Duration(samplingIntervalSeconds) * time.Second
				monitor := &capacityMonitor{targetRef: "test-sbs", lastSampleAt: now}
				for i := observationWindowSeconds / samplingIntervalSeconds; i > 0; i-- {
					monitor.samples = append(monitor.samples, sample{
						timestamp:      now.Add(-time.Duration(i-1) * interval),
						available:      5,
						statusReplicas: 5,
					})
				}
				r.monitors[types.NamespacedName{Namespace: "default", Name: "test-pa"}] = monitor
			},
			req:               ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pa", Namespace: "default"}},
			expectError:       "",
			expectSBSReplicas: int32Ptr(5),
			expectDesired:     int32Ptr(5),
			expectEventReason: "ScaleBlocked",
		},
		{
			name: "cron scale up bypasses stabilization window",
			objs: []client.Object{
				func() *agentsv1alpha1.PoolAutoscaler {
					pa := newPoolAutoscaler("test-pa", "default", "test-sbs", 20,
						&agentsv1alpha1.CapacityPolicy{
							TargetAvailable: intstr.FromInt32(10),
							ScaleUp: &agentsv1alpha1.CapacityScalingRules{
								StabilizationWindowSeconds: int32Ptr(300),
							},
						})
					pa.Spec.CronPolicies = []agentsv1alpha1.CronScalingPolicy{{
						Name:           "scale-up",
						Schedule:       "* * * * *",
						TargetReplicas: 10,
					}}
					return pa
				}(),
				newSandboxSet("test-sbs", "default", 5, 5, 5),
			},
			setupMonitors: func(r *Reconciler) {
				r.monitors[types.NamespacedName{Namespace: "default", Name: "test-pa"}] = &capacityMonitor{
					targetRef:     "test-sbs",
					lastScaleUpAt: time.Now(),
				}
			},
			req:               ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pa", Namespace: "default"}},
			expectError:       "",
			expectSBSReplicas: int32Ptr(10),
			expectDesired:     int32Ptr(10),
		},
		{
			name: "cron scale up remains blocked by SandboxSet ScalingLimited",
			objs: []client.Object{
				func() *agentsv1alpha1.PoolAutoscaler {
					pa := newPoolAutoscaler("test-pa", "default", "test-sbs", 20, nil)
					pa.Spec.CronPolicies = []agentsv1alpha1.CronScalingPolicy{{
						Name:           "scale-up",
						Schedule:       "* * * * *",
						TargetReplicas: 10,
					}}
					return pa
				}(),
				func() *agentsv1alpha1.SandboxSet {
					sbs := newSandboxSet("test-sbs", "default", 5, 5, 5)
					sbs.Status.Conditions[0].Status = metav1.ConditionTrue
					sbs.Status.Conditions[0].Reason = "StartupBudgetExhausted"
					return sbs
				}(),
			},
			req:               ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pa", Namespace: "default"}},
			expectError:       "",
			expectSBSReplicas: int32Ptr(5),
			expectDesired:     int32Ptr(5),
		},
		{
			name: "scale down - available above upper watermark",
			objs: []client.Object{
				newPoolAutoscaler("test-pa", "default", "test-sbs", 20,
					&agentsv1alpha1.CapacityPolicy{
						TargetAvailable: intstr.FromInt32(7),
						Tolerance:       intOrStrPtr(intstr.FromInt32(1)),
					}),
				newSandboxSet("test-sbs", "default", 10, 10, 9),
			},
			// Scale-down requires a fully populated observation window; pre-fill
			// the monitor with a full window of samples matching the fixture.
			setupMonitors: func(r *Reconciler) {
				now := time.Now()
				interval := time.Duration(samplingIntervalSeconds) * time.Second
				monitor := &capacityMonitor{targetRef: "test-sbs", lastSampleAt: now}
				for i := observationWindowSeconds / samplingIntervalSeconds; i > 0; i-- {
					monitor.samples = append(monitor.samples, sample{
						timestamp:      now.Add(-time.Duration(i-1) * interval),
						available:      9,
						statusReplicas: 10,
					})
				}
				r.monitors[types.NamespacedName{Namespace: "default", Name: "test-pa"}] = monitor
			},
			req:               ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pa", Namespace: "default"}},
			expectError:       "",
			expectSBSReplicas: int32Ptr(8),
			expectDesired:     int32Ptr(8),
		},
		{
			name: "no scaling needed - available within tolerance",
			objs: []client.Object{
				newPoolAutoscaler("test-pa", "default", "test-sbs", 20,
					&agentsv1alpha1.CapacityPolicy{
						TargetAvailable: intstr.FromInt32(10),
						Tolerance:       intOrStrPtr(intstr.FromInt32(5)),
					}),
				newSandboxSet("test-sbs", "default", 10, 10, 10),
			},
			req:               ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pa", Namespace: "default"}},
			expectError:       "",
			expectSBSReplicas: int32Ptr(10),
			expectDesired:     int32Ptr(10),
		},
		{
			name: "recreated SandboxSet starts a fresh observation window",
			objs: []client.Object{
				newPoolAutoscaler("test-pa", "default", "test-sbs", 30,
					&agentsv1alpha1.CapacityPolicy{TargetAvailable: intstr.FromInt32(5)}),
				func() *agentsv1alpha1.SandboxSet {
					sbs := newSandboxSet("test-sbs", "default", 5, 5, 5)
					sbs.UID = "new-pool"
					return sbs
				}(),
			},
			setupMonitors: func(r *Reconciler) {
				// The previous pool had no available sandboxes for three samples.
				monitor := &capacityMonitor{targetRef: "test-sbs", targetUID: "old-pool"}
				now := time.Now()
				for i := 3; i > 0; i-- {
					monitor.addSampleIfDue(0, 5, now.Add(-time.Duration(i*samplingIntervalSeconds)*time.Second))
				}
				r.monitors[types.NamespacedName{Namespace: "default", Name: "test-pa"}] = monitor
			},
			req:                       ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pa", Namespace: "default"}},
			expectSBSReplicas:         int32Ptr(5),
			expectDesired:             int32Ptr(5),
			expectScalingActiveReason: "InsufficientObservationWindow",
		},
		{
			name: "capacity scaling blocked during observation window warm-up",
			objs: []client.Object{
				newPoolAutoscaler("test-pa", "default", "test-sbs", 20,
					&agentsv1alpha1.CapacityPolicy{
						TargetAvailable: intstr.FromInt32(10),
						Tolerance:       intOrStrPtr(intstr.FromInt32(2)),
					}),
				newSandboxSet("test-sbs", "default", 5, 5, 5),
			},
			// No setupMonitors: the reconcile creates the monitor and records a
			// single sample, so windowIsWarm() is false and the capacity path is
			// blocked even though available (5) is below the lower watermark.
			req:         ctrl.Request{NamespacedName: types.NamespacedName{Name: "test-pa", Namespace: "default"}},
			expectError: "",
			// spec.replicas must stay unchanged: no scale-up during warm-up.
			expectSBSReplicas: int32Ptr(5),
			// Scaling is genuinely inactive while warming up, so ScalingActive
			// reports False (the harness default), like the suspended case.
			expectScalingActiveReason: "InsufficientObservationWindow",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newTestReconciler(tt.objs...)
			if tt.setupMonitors != nil {
				tt.setupMonitors(r)
			}
			result, err := r.Reconcile(context.Background(), tt.req)

			if tt.expectError == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			}

			// Check SBS replicas if expected
			if tt.expectSBSReplicas != nil {
				sbs := &agentsv1alpha1.SandboxSet{}
				err := r.Get(context.Background(), types.NamespacedName{Name: "test-sbs", Namespace: "default"}, sbs)
				require.NoError(t, err)
				assert.Equal(t, *tt.expectSBSReplicas, sbs.Spec.Replicas, "SandboxSet spec.replicas mismatch")
			}

			// Check PA status if expected
			if tt.expectDesired != nil || tt.expectSuspended != nil || tt.expectScalingActiveReason != "" {
				pa := &agentsv1alpha1.PoolAutoscaler{}
				err := r.Get(context.Background(), tt.req.NamespacedName, pa)
				require.NoError(t, err)
				if tt.expectDesired != nil {
					assert.Equal(t, *tt.expectDesired, pa.Status.DesiredReplicas, "DesiredReplicas mismatch")
				}
				if tt.expectSuspended != nil {
					assert.Equal(t, *tt.expectSuspended, pa.Status.Suspended, "Suspended mismatch")
				}
				if tt.expectScalingActiveReason != "" {
					var scalingActive *metav1.Condition
					for i := range pa.Status.Conditions {
						if pa.Status.Conditions[i].Type == string(agentsv1alpha1.PoolAutoscalerConditionScalingActive) {
							scalingActive = &pa.Status.Conditions[i]
						}
					}
					require.NotNil(t, scalingActive, "ScalingActive condition must be persisted")
					wantStatus := metav1.ConditionFalse
					if tt.expectScalingActiveStatus != "" {
						wantStatus = tt.expectScalingActiveStatus
					}
					assert.Equal(t, wantStatus, scalingActive.Status, "ScalingActive status mismatch")
					assert.Equal(t, tt.expectScalingActiveReason, scalingActive.Reason, "ScalingActive reason mismatch")
				}
			}

			// For normal reconcile cases with a SandboxSet present, verify requeue
			if tt.expectError == "" && tt.expectSBSReplicas != nil {
				assert.True(t, result.RequeueAfter > 0, "expected requeue for normal reconcile")
			}

			if tt.expectEventReason != "" {
				recorder := r.recorder.(*record.FakeRecorder)
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, tt.expectEventReason)
				default:
					t.Fatalf("expected event with reason %q", tt.expectEventReason)
				}
			}
		})
	}
}

func replicaRateRules(seconds int32) *agentsv1alpha1.CapacityScalingRules {
	return &agentsv1alpha1.CapacityScalingRules{
		StabilizationWindowSeconds: int32Ptr(60),
		Policies: []agentsv1alpha1.CapacityScalingPolicy{
			{Type: agentsv1alpha1.ReplicasScalingPolicy, Value: 50, PeriodSeconds: seconds},
		},
	}
}

// Simulate the existing observation window after the previous write has converged.
// Keep the same monitor, including its cooldowns and successful writes.
func warmRateMonitor(m *capacityMonitor, replicas int32) {
	now := time.Now()
	m.samples = []sample{
		{timestamp: now.Add(-20 * time.Second), available: replicas, statusReplicas: replicas},
		{timestamp: now, available: replicas, statusReplicas: replicas},
	}
	m.lastSampleAt = now
}

func TestReconcileRateLimitGradualScaleDown(t *testing.T) {
	ctx := t.Context()
	down := replicaRateRules(300)
	selection := agentsv1alpha1.MinChangePolicySelect
	down.SelectPolicy = &selection
	down.Policies = append(down.Policies, agentsv1alpha1.CapacityScalingPolicy{
		Type: agentsv1alpha1.PercentScalingPolicy, Value: 20, PeriodSeconds: 300,
	})
	pa := newPoolAutoscaler("pa", "default", "pool", 1000, &agentsv1alpha1.CapacityPolicy{
		TargetAvailable: intstr.FromInt32(20), ScaleDown: down,
	})
	sbs := newSandboxSet("pool", "default", 500, 500, 500)
	r := newTestReconciler(pa, sbs)
	key := client.ObjectKeyFromObject(pa)
	m := r.getOrCreateMonitorFor(key, pa.UID, sbs.Name, sbs.UID)
	var requests []int32
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			requests = append(requests, obj.(*agentsv1alpha1.SandboxSet).Spec.Replicas)
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	for _, step := range []struct {
		elapsed time.Duration
		want    int32
		writes  int
	}{
		{0, 450, 1},
		{61 * time.Second, 450, 1},  // cooldown ended but budget exhausted
		{301 * time.Second, 400, 2}, // first write left the window
	} {
		if step.elapsed != 0 {
			// Age the real first write. Exact expiry is tested in limitChange.
			m.scaleEvents[0].at = time.Now().Add(-step.elapsed)
			m.lastScaleDownAt = m.scaleEvents[0].at
		}
		warmRateMonitor(m, sbs.Spec.Replicas)
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, err)
		require.Positive(t, result.RequeueAfter)
		require.NoError(t, r.Get(ctx, key, pa))
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(sbs), sbs))
		require.Equal(t, step.want, sbs.Spec.Replicas)
		assert.Equal(t, step.want, pa.Status.DesiredReplicas)
		condition := apiMeta.FindStatusCondition(pa.Status.Conditions, "ScalingLimited")
		require.NotNil(t, condition)
		assert.Equal(t, metav1.ConditionTrue, condition.Status)
		assert.Equal(t, reasonScaleDownRateLimited, condition.Reason)
		assert.Contains(t, condition.Message, fmt.Sprintf("20 limited to %d", step.want))
		require.Len(t, requests, step.writes)
		require.Len(t, m.scaleEvents, step.writes)
		assert.Equal(t, scaleEvent{at: m.lastScaleDownAt, before: step.want + 50, after: step.want}, m.scaleEvents[step.writes-1])
		sbs.Status.Replicas, sbs.Status.AvailableReplicas = step.want, step.want
		require.NoError(t, r.Update(ctx, sbs))
	}
	assert.Equal(t, []int32{450, 400}, requests)
}

// Simulate admission changing the first request and accepting subsequent retries.
func rewriteFirstScale(r *Reconciler, applied int32, requests *[]int32) {
	r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			pool := obj.(*agentsv1alpha1.SandboxSet)
			*requests = append(*requests, pool.Spec.Replicas)
			if len(*requests) == 1 {
				pool.Spec.Replicas = applied
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
}

func TestReconcileRateLimitPatchResult(t *testing.T) {
	for _, tc := range []struct {
		name    string
		applied int32
		event   string
		next    int32
	}{
		{"smaller change", 475, "ScaledDown", 450},
		{"unchanged", 500, "", 450},
		{"larger change", 420, "ScaledDown", 420},
		{"reversed", 520, "ScaledUp", 470},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			down := replicaRateRules(300)
			pa := newPoolAutoscaler("pa", "default", "pool", 1000, &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(20), ScaleDown: down,
			})
			sbs := newSandboxSet("pool", "default", 500, 500, 500)
			r := newTestReconciler(pa, sbs)
			key := client.ObjectKeyFromObject(pa)
			m := r.getOrCreateMonitorFor(key, pa.UID, sbs.Name, sbs.UID)
			warmRateMonitor(m, 500)
			var requests []int32
			rewriteFirstScale(r, tc.applied, &requests)
			req := ctrl.Request{NamespacedName: key}
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.Equal(t, []int32{450}, requests)
			require.NoError(t, r.Get(ctx, key, pa))
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(sbs), sbs))
			assert.Equal(t, tc.applied, sbs.Spec.Replicas)
			assert.Equal(t, int32(450), pa.Status.DesiredReplicas)
			assert.Equal(t, tc.applied == 500, pa.Status.LastScaleTime == nil)
			assert.Equal(t, tc.applied > 500, !m.lastScaleUpAt.IsZero())
			assert.Equal(t, tc.applied < 500, !m.lastScaleDownAt.IsZero())
			events := r.recorder.(*record.FakeRecorder).Events
			if tc.event == "" {
				assert.Empty(t, m.scaleEvents)
				assert.Empty(t, events)
			} else {
				require.Len(t, m.scaleEvents, 1)
				at := m.lastScaleDownAt
				if tc.applied > 500 {
					at = m.lastScaleUpAt
				}
				assert.Equal(t, scaleEvent{at: at, before: 500, after: tc.applied}, m.scaleEvents[0])
				require.Len(t, events, 1)
				assert.Contains(t, <-events, fmt.Sprintf("%s Scaled default/pool from 500 to %d", tc.event, tc.applied))
			}

			// A watch may enqueue the object again before the next observation.
			recorded := len(m.scaleEvents)
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.Equal(t, []int32{450}, requests)
			require.Len(t, m.scaleEvents, recorded)

			// Let status converge and collect a new sample after the cooldown.
			sbs.Status.Replicas, sbs.Status.AvailableReplicas = tc.applied, tc.applied
			require.NoError(t, r.Update(ctx, sbs))
			if tc.applied < 500 {
				m.lastScaleDownAt = time.Now().Add(-time.Minute)
				m.scaleEvents[0].at = m.lastScaleDownAt
			}
			m.lastSampleAt = time.Now().Add(-20 * time.Second)
			m.samples = []sample{{timestamp: m.lastSampleAt, available: tc.applied, statusReplicas: tc.applied}}
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(sbs), sbs))
			assert.Equal(t, tc.next, sbs.Spec.Replicas)
			if tc.next == tc.applied {
				assert.Len(t, requests, 1)
			} else {
				assert.Equal(t, []int32{450, tc.next}, requests)
			}
		})
	}
}

func TestReconcileRateLimitWriteFailures(t *testing.T) {
	ctx := t.Context()
	pa := newPoolAutoscaler("pa", "default", "pool", 1000, &agentsv1alpha1.CapacityPolicy{
		TargetAvailable: intstr.FromInt32(20), ScaleDown: replicaRateRules(300),
	})
	sbs := newSandboxSet("pool", "default", 500, 500, 500)
	key := client.ObjectKeyFromObject(pa)
	r := newTestReconciler(pa, sbs)
	m := r.getOrCreateMonitorFor(key, pa.UID, sbs.Name, sbs.UID)
	warmRateMonitor(m, 500)
	underlying := r.Client.(client.WithWatch)
	req := ctrl.Request{NamespacedName: key}
	r.Client = interceptor.NewClient(underlying, interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return apierrors.NewConflict(agentsv1alpha1.GroupVersion.WithResource("sandboxsets").GroupResource(), sbs.Name, errors.New("stale version"))
		},
	})
	_, err := r.Reconcile(ctx, req)
	require.True(t, apierrors.IsConflict(err))
	assert.Empty(t, m.scaleEvents)
	assert.True(t, m.lastScaleDownAt.IsZero())

	// The failed scale persisted conditions, so the next status write is a patch.
	statusErr := errors.New("status unavailable")
	r.Client = interceptor.NewClient(underlying, interceptor.Funcs{
		SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
			return statusErr
		},
	})
	_, err = r.Reconcile(ctx, req)
	require.ErrorIs(t, err, statusErr)
	require.Len(t, m.scaleEvents, 1)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(sbs), sbs))
	require.Equal(t, int32(450), sbs.Spec.Replicas)
	r.Client = underlying
	warmRateMonitor(m, 450)
	m.scaleEvents[0].at = time.Now().Add(-time.Minute)
	m.lastScaleDownAt = m.scaleEvents[0].at
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, key, pa))
	assert.Equal(t, int32(450), pa.Status.DesiredReplicas)
	assert.Len(t, m.scaleEvents, 1)
}

func TestReconcileRateLimitRetry(t *testing.T) {
	disabled := agentsv1alpha1.DisabledPolicySelect
	withScaleUp := func(target int32, up *agentsv1alpha1.CapacityScalingRules) *agentsv1alpha1.CapacityPolicy {
		return &agentsv1alpha1.CapacityPolicy{TargetAvailable: intstr.FromInt32(target), ScaleUp: up}
	}
	for _, tt := range []struct {
		name   string
		policy *agentsv1alpha1.CapacityPolicy
		legacy bool
		change func(*agentsv1alpha1.PoolAutoscalerSpec)
		want   []int32
	}{
		{name: "legacy bound correction without capacity policy", legacy: true, want: []int32{450}},
		{name: "legacy cooldown only", policy: withScaleUp(20, &agentsv1alpha1.CapacityScalingRules{StabilizationWindowSeconds: int32Ptr(60)}), legacy: true, want: []int32{20}},
		{name: "opposite direction limited", policy: withScaleUp(20, replicaRateRules(300)), want: []int32{20, 20}},
		{name: "opposite direction disabled", policy: withScaleUp(20, &agentsv1alpha1.CapacityScalingRules{SelectPolicy: &disabled}), want: []int32{20, 20}},
		{name: "scale up", policy: withScaleUp(800, replicaRateRules(300)), want: []int32{550, 550}},
		{
			name: "opposite demand can proceed", policy: withScaleUp(20, replicaRateRules(300)), want: []int32{20, 550},
			change: func(spec *agentsv1alpha1.PoolAutoscalerSpec) {
				spec.CapacityPolicy.TargetAvailable = intstr.FromInt32(800)
			},
		},
		{
			name: "removing policies restores legacy behavior", policy: withScaleUp(20, replicaRateRules(300)), want: []int32{20, 20},
			change: func(spec *agentsv1alpha1.PoolAutoscalerSpec) { spec.CapacityPolicy.ScaleUp = nil },
		},
		{
			name: "cron can proceed", policy: withScaleUp(20, replicaRateRules(300)), want: []int32{20, 100},
			change: func(spec *agentsv1alpha1.PoolAutoscalerSpec) {
				spec.CronPolicies = []agentsv1alpha1.CronScalingPolicy{{Name: "scheduled", Schedule: "* * * * *", TargetReplicas: 100}}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			pa := newPoolAutoscaler("pa", "default", "pool", 1000, tt.policy)
			if tt.policy == nil {
				pa.Spec.MaxReplicas = 450
			}
			sbs := newSandboxSet("pool", "default", 500, 500, 500)
			r := newTestReconciler(pa, sbs)
			key := client.ObjectKeyFromObject(pa)
			m := r.getOrCreateMonitorFor(key, pa.UID, sbs.Name, sbs.UID)
			warmRateMonitor(m, 500)
			var requests []int32
			rewriteFirstScale(r, 500, &requests)
			req := ctrl.Request{NamespacedName: key}
			for range 2 {
				result, err := r.Reconcile(ctx, req)
				require.NoError(t, err)
				require.Positive(t, result.RequeueAfter)
			}
			require.Equal(t, tt.want[:1], requests)
			require.NoError(t, r.Get(ctx, key, pa))
			assert.Equal(t, tt.legacy, pa.Status.LastScaleTime != nil)
			assert.Equal(t, tt.legacy, !m.lastScaleDownAt.IsZero())
			assert.True(t, m.lastScaleUpAt.IsZero())
			assert.Empty(t, m.scaleEvents)
			assert.Len(t, m.samples, 2)

			// Either change the policy within this sample or allow a fresh one.
			if tt.change != nil {
				tt.change(&pa.Spec)
				require.NoError(t, r.Update(ctx, pa))
			} else {
				m.lastSampleAt = m.lastSampleAt.Add(-time.Duration(samplingIntervalSeconds) * time.Second)
			}
			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			assert.Equal(t, tt.want, requests)
		})
	}
}

func TestReconcileRateLimitPrecedence(t *testing.T) {
	disabled := agentsv1alpha1.DisabledPolicySelect
	off := &agentsv1alpha1.CapacityScalingRules{SelectPolicy: &disabled}
	invalid := replicaRateRules(0)
	for _, tt := range []struct {
		name                       string
		current, target            int32
		rules                      *agentsv1alpha1.CapacityScalingRules
		cold, cooling, gated, cron bool
		want                       int32
		reason, errField           string
	}{
		{name: "partial scale up", current: 100, target: 250, rules: replicaRateRules(300), want: 150, reason: reasonScaleUpRateLimited},
		{name: "startup budget blocks partial increase", current: 100, target: 250, rules: replicaRateRules(300), gated: true, want: 100, reason: "DesiredWithinRange"},
		{name: "disabled without rules", current: 100, target: 250, rules: off, want: 100, reason: reasonScalingDisabled},
		{name: "cron skips rate limit and cooldown", current: 100, target: 250, rules: replicaRateRules(300), cold: true, cooling: true, cron: true, want: 250, reason: "DesiredWithinRange"},
		{name: "startup budget still blocks cron", current: 100, target: 250, rules: off, cold: true, gated: true, cron: true, want: 100, reason: "DesiredWithinRange"},
		{name: "correct only excess above maximum", current: 600, target: 20, rules: replicaRateRules(300), want: 500, reason: reasonScaleDownRateLimited},
		{name: "disabled keeps required correction", current: 600, target: 20, rules: off, want: 500, reason: reasonScalingDisabled},
		{name: "warmup retains bound reason", current: 600, target: 20, rules: off, cold: true, want: 500, reason: "TooManyReplicas"},
		{name: "cooldown suppresses correction", current: 600, target: 20, rules: off, cooling: true, want: 600, reason: "DesiredWithinRange"},
		{name: "validate before warmup correction", current: 600, target: 20, rules: invalid, cold: true, want: 600, errField: "spec.capacityPolicy.scaleDown.policies[0].periodSeconds"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			policy := &agentsv1alpha1.CapacityPolicy{TargetAvailable: intstr.FromInt32(tt.target)}
			if tt.target > tt.current {
				policy.ScaleUp = tt.rules
			} else {
				policy.ScaleDown = tt.rules
			}
			pa := newPoolAutoscaler("pa", "default", "pool", 500, policy)
			if tt.cron {
				pa.Spec.CronPolicies = []agentsv1alpha1.CronScalingPolicy{{Name: "scheduled", Schedule: "* * * * *", TargetReplicas: tt.target}}
			}
			sbs := newSandboxSet("pool", "default", tt.current, tt.current, tt.current)
			if tt.gated {
				sbs.Status.Conditions[0].Status = metav1.ConditionTrue
			}
			r := newTestReconciler(pa, sbs)
			key := client.ObjectKeyFromObject(pa)
			m := r.getOrCreateMonitorFor(key, pa.UID, sbs.Name, sbs.UID)
			if !tt.cold {
				warmRateMonitor(m, tt.current)
			}
			if tt.cooling {
				m.lastScaleDownAt = time.Now()
			}
			ctx := t.Context()
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			if tt.errField != "" {
				require.ErrorContains(t, err, tt.errField)
				assert.True(t, m.lastScaleDownAt.IsZero())
			} else {
				require.NoError(t, err)
				require.NoError(t, r.Get(ctx, key, pa))
				condition := apiMeta.FindStatusCondition(pa.Status.Conditions, "ScalingLimited")
				require.NotNil(t, condition)
				assert.Equal(t, tt.reason, condition.Reason)
				assert.Equal(t, tt.want, pa.Status.DesiredReplicas)
				assert.Equal(t, tt.current == tt.want, pa.Status.LastScaleTime == nil)
			}
			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(sbs), sbs))
			assert.Equal(t, tt.want, sbs.Spec.Replicas)
			if tt.current != tt.want && len(tt.rules.Policies) > 0 {
				require.Len(t, m.scaleEvents, 1)
				assert.Equal(t, tt.want, m.scaleEvents[0].after)
			} else {
				assert.Empty(t, m.scaleEvents)
			}
		})
	}
}

func TestReconcileRateLimitEarlyReturn(t *testing.T) {
	for _, tc := range []struct {
		name                                                          string
		suspended, retarget, missing, conflict, keepRules, keepEvents bool
	}{
		{name: "paused with rules", suspended: true, keepRules: true, keepEvents: true},
		{name: "paused after removal", suspended: true},
		{name: "retargeted while paused", suspended: true, retarget: true, keepRules: true},
		{name: "target unavailable after removal", missing: true},
		{name: "conflict after removal", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pa := newPoolAutoscaler("pa", "default", "pool", 500, &agentsv1alpha1.CapacityPolicy{TargetAvailable: intstr.FromInt32(20)})
			pa.Spec.Suspend = boolPtr(tc.suspended)
			if tc.keepRules {
				pa.Spec.CapacityPolicy.ScaleUp = replicaRateRules(300)
			}
			if tc.retarget {
				pa.Spec.ScaleTargetRef.Name = "other"
			}
			objs := []client.Object{pa}
			if !tc.missing {
				objs = append(objs, newSandboxSet("pool", "default", 450, 450, 450))
			}
			if tc.conflict {
				objs = append(objs, newPoolAutoscaler("older", "default", "pool", 500, pa.Spec.CapacityPolicy))
			}
			r := newTestReconciler(objs...)
			key := client.ObjectKeyFromObject(pa)
			m := r.getOrCreateMonitorFor(key, pa.UID, "pool", "")
			warmRateMonitor(m, 450)
			event := scaleEvent{at: time.Now().Add(-time.Minute), before: 500, after: 450}
			m.recordScale(event, true)
			result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
			if tc.missing {
				require.True(t, apierrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
			}
			if tc.conflict {
				assert.Equal(t, conflictRequeueInterval, result.RequeueAfter)
			}
			assert.Same(t, m, r.monitors[key])
			assert.Len(t, m.samples, 2)
			assert.Equal(t, event.at, m.lastScaleDownAt)
			assert.Equal(t, tc.keepEvents, len(m.scaleEvents) > 0)
		})
	}
}

func TestSandboxSetAllowsScaleUp(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*agentsv1alpha1.SandboxSet)
		expectOpen bool
	}{
		{name: "current false condition allows scale up", expectOpen: true},
		{
			name: "missing condition allows scale up",
			mutate: func(sbs *agentsv1alpha1.SandboxSet) {
				sbs.Status.Conditions = nil
			},
			expectOpen: true,
		},
		{
			name: "unknown condition allows scale up",
			mutate: func(sbs *agentsv1alpha1.SandboxSet) {
				sbs.Status.Conditions[0].Status = metav1.ConditionUnknown
			},
			expectOpen: true,
		},
		{
			name: "true condition against current generation blocks scale up",
			mutate: func(sbs *agentsv1alpha1.SandboxSet) {
				sbs.Status.Conditions[0].Status = metav1.ConditionTrue
			},
		},
		{
			name: "true condition with stale condition generation allows scale up",
			mutate: func(sbs *agentsv1alpha1.SandboxSet) {
				sbs.Status.Conditions[0].Status = metav1.ConditionTrue
				sbs.Status.Conditions[0].ObservedGeneration = 0
			},
			expectOpen: true,
		},
		{
			name: "true condition with stale status observed generation allows scale up",
			mutate: func(sbs *agentsv1alpha1.SandboxSet) {
				sbs.Status.Conditions[0].Status = metav1.ConditionTrue
				sbs.Status.ObservedGeneration = 0
			},
			expectOpen: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sbs := newSandboxSet("test-sbs", "default", 10, 10, 10)
			if tt.mutate != nil {
				tt.mutate(sbs)
			}
			open, _ := sandboxSetAllowsScaleUp(sbs)
			assert.Equal(t, tt.expectOpen, open)
		})
	}
}

func TestReportScaleBlockedDeduplicatesEvents(t *testing.T) {
	reconciler := newTestReconciler()
	pa := newPoolAutoscaler("test-pa", "default", "test-sbs", 20, nil)
	pa.UID = types.UID("pa-uid-1")
	sbs := newSandboxSet("test-sbs", "default", 5, 5, 5)
	sbs.UID = types.UID("sbs-uid-1")
	sbs.Status.Conditions[0].Status = metav1.ConditionTrue
	sbs.Status.Conditions[0].Reason = "StartupBudgetExhausted"

	reconciler.reportScaleBlocked(pa, sbs, "blocked")
	recorder := reconciler.recorder.(*record.FakeRecorder)
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, "ScaleBlocked")
	default:
		t.Fatal("expected initial ScaleBlocked event")
	}

	reconciler.reportScaleBlocked(pa, sbs, "blocked")
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected duplicate event: %s", event)
	default:
	}

	// A new blocked episode is signalled by Reason (or generation) changing;
	// the raw LastTransitionTime is not part of the dedupe key because it
	// mirrors Status transitions that already flip Reason.
	sbs.Status.Conditions[0].Reason = "StartupBudgetExhaustedAgain"
	reconciler.reportScaleBlocked(pa, sbs, "blocked again")
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, "ScaleBlocked")
	default:
		t.Fatal("expected event for a new blocked episode")
	}

	pa.UID = types.UID("pa-uid-2")
	reconciler.reportScaleBlocked(pa, sbs, "blocked after recreation")
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, "ScaleBlocked")
	default:
		t.Fatal("expected event for recreated PoolAutoscaler")
	}
}

// TestReportScaleBlocked_NoConditionNoEvent guards the "fail-open" policy:
// when SandboxSet does not expose a ScalingLimited condition at all, the
// reporter must stay silent so upgrades and first-time reconciles do not
// surface a spurious ScaleBlocked event.
func TestReportScaleBlocked_NoConditionNoEvent(t *testing.T) {
	reconciler := newTestReconciler()
	pa := newPoolAutoscaler("test-pa", "default", "test-sbs", 20, nil)
	pa.UID = types.UID("pa-uid-1")
	sbs := newSandboxSet("test-sbs", "default", 5, 5, 5)
	sbs.Status.Conditions = nil

	reconciler.reportScaleBlocked(pa, sbs, "should be ignored")

	recorder := reconciler.recorder.(*record.FakeRecorder)
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected event when no ScalingLimited condition is present: %s", event)
	default:
	}

	// The report state must also stay empty so a later allowed->blocked flip
	// still emits an event once a condition materializes.
	if _, ok := reconciler.scaleBlockedReported.Load(client.ObjectKeyFromObject(pa).String()); ok {
		t.Fatal("scaleBlockedReported must not be populated when no condition is present")
	}
}

// TestReconcile_ClearsScaleBlockedOnAllowed asserts the Reconcile path that
// clears any recorded ScaleBlocked report as soon as SandboxSet allows
// scale-up again. A stale entry would otherwise suppress the next legitimate
// blocked episode.
func TestReconcile_ClearsScaleBlockedOnAllowed(t *testing.T) {
	pa := newPoolAutoscaler("test-pa", "default", "test-sbs", 20,
		&agentsv1alpha1.CapacityPolicy{
			TargetAvailable: intstr.FromInt32(10),
			Tolerance:       intOrStrPtr(intstr.FromInt32(2)),
		})
	sbs := newSandboxSet("test-sbs", "default", 5, 5, 5)
	r := newTestReconciler(pa, sbs)

	key := client.ObjectKeyFromObject(pa).String()
	r.scaleBlockedReported.Store(key, scaleBlockedReport{conditionReason: "stale"})

	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: pa.Namespace, Name: pa.Name},
	})
	assert.NoError(t, err)
	if _, ok := r.scaleBlockedReported.Load(key); ok {
		t.Fatal("scaleBlockedReported must be cleared once SandboxSet allows scale-up")
	}
}

// TestReconcile_ClearsScaleBlockedOnNotFound asserts the Reconcile path that
// evicts a stored ScaleBlocked report when the PoolAutoscaler itself has been
// deleted, so a recreated object with the same name gets a fresh episode.
func TestReconcile_ClearsScaleBlockedOnNotFound(t *testing.T) {
	r := newTestReconciler()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "test-pa"}}
	r.scaleBlockedReported.Store(req.NamespacedName.String(), scaleBlockedReport{conditionReason: "stale"})

	_, err := r.Reconcile(context.Background(), req)
	assert.NoError(t, err)
	if _, ok := r.scaleBlockedReported.Load(req.NamespacedName.String()); ok {
		t.Fatal("scaleBlockedReported must be cleared on NotFound")
	}
}

// ---------------------------------------------------------------------------
// Conflict detection tests
// ---------------------------------------------------------------------------

func TestReconcile_ConflictingAutoscaler(t *testing.T) {
	newPAWithCreation := func(name string, created time.Time) *agentsv1alpha1.PoolAutoscaler {
		pa := newPoolAutoscaler(name, "default", "test-sbs", 20,
			&agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(10),
				Tolerance:       intOrStrPtr(intstr.FromInt32(5)),
			})
		pa.CreationTimestamp = metav1.NewTime(created)
		return pa
	}
	base := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name              string
		objs              []client.Object
		reconcileName     string
		expectConflict    bool
		expectWinnerInMsg string
		expectSBSReplicas int32
	}{
		{
			name: "newer PA loses to older PA",
			objs: []client.Object{
				newPAWithCreation("old-pa", base),
				newPAWithCreation("new-pa", base.Add(time.Hour)),
				newSandboxSet("test-sbs", "default", 10, 10, 10),
			},
			reconcileName:     "new-pa",
			expectConflict:    true,
			expectWinnerInMsg: "old-pa",
			expectSBSReplicas: 10,
		},
		{
			name: "older PA wins and keeps reconciling",
			objs: []client.Object{
				newPAWithCreation("old-pa", base),
				newPAWithCreation("new-pa", base.Add(time.Hour)),
				newSandboxSet("test-sbs", "default", 10, 10, 10),
			},
			reconcileName:     "old-pa",
			expectConflict:    false,
			expectSBSReplicas: 10,
		},
		{
			name: "creation timestamp tie broken by name",
			objs: []client.Object{
				newPAWithCreation("a-pa", base),
				newPAWithCreation("b-pa", base),
				newSandboxSet("test-sbs", "default", 10, 10, 10),
			},
			reconcileName:     "b-pa",
			expectConflict:    true,
			expectWinnerInMsg: "a-pa",
			expectSBSReplicas: 10,
		},
		{
			name: "single PA has no conflict",
			objs: []client.Object{
				newPAWithCreation("solo-pa", base),
				newSandboxSet("test-sbs", "default", 10, 10, 10),
			},
			reconcileName:     "solo-pa",
			expectConflict:    false,
			expectSBSReplicas: 10,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newTestReconciler(tt.objs...)
			req := ctrl.Request{NamespacedName: types.NamespacedName{Name: tt.reconcileName, Namespace: "default"}}
			result, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			// The losing PA must requeue periodically so it can take over once
			// the winner disappears; the winner reconciles at sampling cadence.
			if tt.expectConflict {
				assert.Equal(t, conflictRequeueInterval, result.RequeueAfter, "conflict loser must requeue")
			} else {
				assert.NotEqual(t, conflictRequeueInterval, result.RequeueAfter, "winner must not use the conflict requeue interval")
			}

			pa := &agentsv1alpha1.PoolAutoscaler{}
			require.NoError(t, r.Get(context.Background(), req.NamespacedName, pa))

			var scalingActive *metav1.Condition
			for i := range pa.Status.Conditions {
				if pa.Status.Conditions[i].Type == string(agentsv1alpha1.PoolAutoscalerConditionScalingActive) {
					scalingActive = &pa.Status.Conditions[i]
				}
			}

			if tt.expectConflict {
				require.NotNil(t, scalingActive, "conflict condition must be persisted to status")
				assert.Equal(t, metav1.ConditionFalse, scalingActive.Status)
				assert.Equal(t, "ConflictingAutoscaler", scalingActive.Reason)
				assert.Contains(t, scalingActive.Message, tt.expectWinnerInMsg)
			} else {
				require.NotNil(t, scalingActive)
				assert.NotEqual(t, "ConflictingAutoscaler", scalingActive.Reason)
			}

			// The losing PA must not have touched the SandboxSet.
			sbs := &agentsv1alpha1.SandboxSet{}
			require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: "test-sbs", Namespace: "default"}, sbs))
			assert.Equal(t, tt.expectSBSReplicas, sbs.Spec.Replicas)
		})
	}
}

// ---------------------------------------------------------------------------
// doScale tests
// ---------------------------------------------------------------------------

func TestDoScale(t *testing.T) {
	t.Run("patches SandboxSet spec replicas", func(t *testing.T) {
		sbs := newSandboxSet("test-sbs", "default", 10, 10, 10)
		r := newTestReconciler(sbs)

		err := r.doScale(context.Background(), sbs, 15)
		require.NoError(t, err)

		got := &agentsv1alpha1.SandboxSet{}
		err = r.Get(context.Background(), types.NamespacedName{Name: "test-sbs", Namespace: "default"}, got)
		require.NoError(t, err)
		assert.Equal(t, int32(15), got.Spec.Replicas)
	})

	t.Run("patches to lower value", func(t *testing.T) {
		sbs := newSandboxSet("test-sbs", "default", 10, 10, 10)
		r := newTestReconciler(sbs)

		err := r.doScale(context.Background(), sbs, 5)
		require.NoError(t, err)

		got := &agentsv1alpha1.SandboxSet{}
		err = r.Get(context.Background(), types.NamespacedName{Name: "test-sbs", Namespace: "default"}, got)
		require.NoError(t, err)
		assert.Equal(t, int32(5), got.Spec.Replicas)
	})

	t.Run("rejects a stale scale after the SandboxSet is replaced", func(t *testing.T) {
		ctx := context.Background()
		original := newSandboxSet("test-sbs", "default", 5, 5, 0)
		original.UID = "old-pool"
		r := newTestReconciler(original)
		key := client.ObjectKeyFromObject(original)
		snapshot := &agentsv1alpha1.SandboxSet{}
		require.NoError(t, r.Get(ctx, key, snapshot))

		// Replace the pool between the autoscaler's read and its scale request.
		require.NoError(t, r.Delete(ctx, original))
		replacement := newSandboxSet(key.Name, key.Namespace, 5, 5, 5)
		replacement.UID = "new-pool"
		require.NoError(t, r.Create(ctx, replacement))

		err := r.doScale(ctx, snapshot, 10)
		assert.True(t, apierrors.IsConflict(err), "expected a stale scale conflict, got %v", err)
		got := &agentsv1alpha1.SandboxSet{}
		require.NoError(t, r.Get(ctx, key, got))
		assert.Equal(t, replacement.UID, got.UID)
		assert.Equal(t, int32(5), got.Spec.Replicas)
	})
}

// ---------------------------------------------------------------------------
// updateStatus tests
// ---------------------------------------------------------------------------

func TestUpdateStatus(t *testing.T) {
	tests := []struct {
		name                string
		originalStatus      agentsv1alpha1.PoolAutoscalerStatus
		wantWrite           string
		currentReplicas     int32
		desiredReplicas     int32
		available           int32
		suspended           bool
		scaled              bool
		expectLastScaleTime bool
	}{
		{
			name:                "scaled is true - sets LastScaleTime",
			wantWrite:           "update",
			currentReplicas:     10,
			desiredReplicas:     15,
			available:           5,
			suspended:           false,
			scaled:              true,
			expectLastScaleTime: true,
		},
		{
			name:                "scaled is false - no LastScaleTime",
			originalStatus:      agentsv1alpha1.PoolAutoscalerStatus{ObservedGeneration: 1},
			wantWrite:           "patch",
			currentReplicas:     10,
			desiredReplicas:     10,
			available:           10,
			suspended:           false,
			scaled:              false,
			expectLastScaleTime: false,
		},
		{
			name:                "suspended status",
			wantWrite:           "update",
			currentReplicas:     0,
			desiredReplicas:     0,
			available:           3,
			suspended:           true,
			scaled:              false,
			expectLastScaleTime: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pa := newPoolAutoscaler("test-pa", "default", "test-sbs", 20, nil)
			pa.Status = tt.originalStatus
			var writes []string
			r := newTestReconciler(pa)
			r.Client = interceptor.NewClient(r.Client.(client.WithWatch), interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
					writes = append(writes, sub+"/update")
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					writes = append(writes, sub+"/patch")
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})
			paOriginal := pa.DeepCopy()

			err := r.updateStatus(context.Background(), pa, paOriginal, tt.currentReplicas, tt.desiredReplicas, tt.available, nil, tt.suspended, tt.scaled, false, "", "", false)
			require.NoError(t, err)
			require.Equal(t, []string{"status/" + tt.wantWrite}, writes)

			got := &agentsv1alpha1.PoolAutoscaler{}
			err = r.Get(context.Background(), types.NamespacedName{Name: "test-pa", Namespace: "default"}, got)
			require.NoError(t, err)
			assert.Equal(t, tt.currentReplicas, got.Status.CurrentReplicas)
			assert.Equal(t, tt.desiredReplicas, got.Status.DesiredReplicas)
			assert.Equal(t, tt.available, got.Status.CurrentCapacity.Available)
			assert.Equal(t, tt.suspended, got.Status.Suspended)

			if tt.expectLastScaleTime {
				assert.NotNil(t, got.Status.LastScaleTime)
			} else {
				assert.Nil(t, got.Status.LastScaleTime)
			}

			if tt.suspended {
				// updateStatus must not set the generic conditions while
				// suspended; the caller-provided conditions stand as-is.
				assert.Empty(t, got.Status.Conditions, "conditions must not be overwritten while suspended")
			} else {
				// Should have conditions set
				assert.NotEmpty(t, got.Status.Conditions)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// setConditions tests
// ---------------------------------------------------------------------------

func TestSetConditions(t *testing.T) {
	tests := []struct {
		name                string
		desiredReplicas     int32
		limited             bool
		limitReason         string
		expectLimitedStatus metav1.ConditionStatus
		expectLimitedReason string
	}{
		{
			name:                "desired within range",
			desiredReplicas:     10,
			limited:             false,
			expectLimitedStatus: metav1.ConditionFalse,
			expectLimitedReason: "DesiredWithinRange",
		},
		{
			name:                "clamped to max",
			desiredReplicas:     20,
			limited:             true,
			limitReason:         "TooManyReplicas",
			expectLimitedStatus: metav1.ConditionTrue,
			expectLimitedReason: "TooManyReplicas",
		},
		{
			name:                "clamped to min",
			desiredReplicas:     5,
			limited:             true,
			limitReason:         "TooFewReplicas",
			expectLimitedStatus: metav1.ConditionTrue,
			expectLimitedReason: "TooFewReplicas",
		},
		{
			name:                "desired equals bound but not limited",
			desiredReplicas:     0,
			limited:             false,
			expectLimitedStatus: metav1.ConditionFalse,
			expectLimitedReason: "DesiredWithinRange",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reconciler{}
			pa := &agentsv1alpha1.PoolAutoscaler{
				ObjectMeta: metav1.ObjectMeta{Generation: 3},
				Spec: agentsv1alpha1.PoolAutoscalerSpec{
					MinReplicas: 5,
					MaxReplicas: 20,
				},
			}
			r.setConditions(pa, tt.desiredReplicas, tt.limited, tt.limitReason, "", false)

			// Should have 3 conditions: ScalingActive, AbleToScale, and ScalingLimited
			assert.Len(t, pa.Status.Conditions, 3)

			var scalingActive, scalingLimited *metav1.Condition
			for i := range pa.Status.Conditions {
				c := &pa.Status.Conditions[i]
				switch c.Type {
				case string(agentsv1alpha1.PoolAutoscalerConditionScalingActive):
					scalingActive = c
				case string(agentsv1alpha1.PoolAutoscalerConditionScalingLimited):
					scalingLimited = c
				}
			}

			require.NotNil(t, scalingActive)
			assert.Equal(t, metav1.ConditionTrue, scalingActive.Status)
			assert.Equal(t, "ValidPolicy", scalingActive.Reason)

			require.NotNil(t, scalingLimited)
			assert.Equal(t, tt.expectLimitedStatus, scalingLimited.Status)
			assert.Equal(t, tt.expectLimitedReason, scalingLimited.Reason)

			// All conditions must carry the observed generation
			for _, c := range pa.Status.Conditions {
				assert.Equal(t, pa.Generation, c.ObservedGeneration, "condition %s observedGeneration", c.Type)
			}
		})
	}
}

// A spec edit that changes no condition (for example maxReplicas 20 to 21 on a
// healthy autoscaler) must still move every condition to the new generation,
// otherwise `kubectl wait --for=condition=...` ignores them.
func TestSetConditions_SpecEditKeepsConditionsCurrent(t *testing.T) {
	r := &Reconciler{}
	pa := &agentsv1alpha1.PoolAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Generation: 1},
		Spec:       agentsv1alpha1.PoolAutoscalerSpec{MinReplicas: 1, MaxReplicas: 20},
	}
	r.setConditions(pa, 5, false, "", "", false)
	require.Len(t, pa.Status.Conditions, 3)
	transitions := map[string]metav1.Time{}
	for _, c := range pa.Status.Conditions {
		transitions[c.Type] = c.LastTransitionTime
	}

	pa.Generation = 2
	pa.Spec.MaxReplicas = 21
	r.setConditions(pa, 5, false, "", "", false)

	require.Len(t, pa.Status.Conditions, 3)
	for _, c := range pa.Status.Conditions {
		assert.Equal(t, int64(2), c.ObservedGeneration, "condition %s observedGeneration", c.Type)
		assert.Equal(t, transitions[c.Type], c.LastTransitionTime, "condition %s did not change state", c.Type)
	}
}

// ---------------------------------------------------------------------------
// setCondition tests
// ---------------------------------------------------------------------------

func TestSetCondition(t *testing.T) {
	t.Run("new condition is appended", func(t *testing.T) {
		pa := &agentsv1alpha1.PoolAutoscaler{}
		cond := metav1.Condition{
			Type:               "ScalingActive",
			Status:             metav1.ConditionTrue,
			Reason:             "ValidPolicy",
			Message:            "the autoscaler is able to scale",
			LastTransitionTime: metav1.Now(),
		}
		setCondition(pa, cond)
		assert.Len(t, pa.Status.Conditions, 1)
		assert.Equal(t, "ScalingActive", pa.Status.Conditions[0].Type)
		assert.Equal(t, metav1.ConditionTrue, pa.Status.Conditions[0].Status)
		assert.Equal(t, "ValidPolicy", pa.Status.Conditions[0].Reason)
	})

	t.Run("existing condition with status change - replaces with new LastTransitionTime", func(t *testing.T) {
		oldTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		pa := &agentsv1alpha1.PoolAutoscaler{
			Status: agentsv1alpha1.PoolAutoscalerStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "ScalingLimited",
						Status:             metav1.ConditionFalse,
						Reason:             "DesiredWithinRange",
						Message:            "old message",
						LastTransitionTime: oldTime,
					},
				},
			},
		}
		newCond := metav1.Condition{
			Type:               "ScalingLimited",
			Status:             metav1.ConditionTrue,
			Reason:             "TooManyReplicas",
			Message:            "new message",
			LastTransitionTime: metav1.Now(),
		}
		setCondition(pa, newCond)

		assert.Len(t, pa.Status.Conditions, 1)
		assert.Equal(t, metav1.ConditionTrue, pa.Status.Conditions[0].Status)
		assert.Equal(t, "TooManyReplicas", pa.Status.Conditions[0].Reason)
		assert.Equal(t, "new message", pa.Status.Conditions[0].Message)
		// LastTransitionTime should be updated to the new time
		assert.True(t, pa.Status.Conditions[0].LastTransitionTime.After(oldTime.Time))
	})

	t.Run("existing condition same status different reason - no LastTransitionTime change", func(t *testing.T) {
		oldTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		pa := &agentsv1alpha1.PoolAutoscaler{
			Status: agentsv1alpha1.PoolAutoscalerStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "ScalingLimited",
						Status:             metav1.ConditionTrue,
						Reason:             "TooManyReplicas",
						Message:            "old message",
						LastTransitionTime: oldTime,
					},
				},
			},
		}
		newCond := metav1.Condition{
			Type:               "ScalingLimited",
			Status:             metav1.ConditionTrue, // same status
			Reason:             "TooFewReplicas",     // different reason
			Message:            "new message",
			LastTransitionTime: metav1.Now(), // should NOT be applied
		}
		setCondition(pa, newCond)

		assert.Len(t, pa.Status.Conditions, 1)
		assert.Equal(t, "TooFewReplicas", pa.Status.Conditions[0].Reason)
		assert.Equal(t, "new message", pa.Status.Conditions[0].Message)
		// LastTransitionTime should remain unchanged
		assert.Equal(t, oldTime, pa.Status.Conditions[0].LastTransitionTime)
	})

	t.Run("existing condition same status reason and message - no change", func(t *testing.T) {
		oldTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		pa := &agentsv1alpha1.PoolAutoscaler{
			Status: agentsv1alpha1.PoolAutoscalerStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "ScalingLimited",
						Status:             metav1.ConditionTrue,
						Reason:             "TooManyReplicas",
						Message:            "same message",
						LastTransitionTime: oldTime,
					},
				},
			},
		}
		newCond := metav1.Condition{
			Type:               "ScalingLimited",
			Status:             metav1.ConditionTrue,
			Reason:             "TooManyReplicas",
			Message:            "same message",
			LastTransitionTime: metav1.Now(),
		}
		setCondition(pa, newCond)

		assert.Len(t, pa.Status.Conditions, 1)
		// Everything should remain unchanged
		assert.Equal(t, oldTime, pa.Status.Conditions[0].LastTransitionTime)
	})

	t.Run("existing condition same status reason and message - observedGeneration follows the new generation", func(t *testing.T) {
		oldTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		pa := &agentsv1alpha1.PoolAutoscaler{
			Status: agentsv1alpha1.PoolAutoscalerStatus{
				Conditions: []metav1.Condition{
					{
						Type:               "AbleToScale",
						Status:             metav1.ConditionTrue,
						Reason:             "ReadyToScale",
						Message:            "same message",
						ObservedGeneration: 1,
						LastTransitionTime: oldTime,
					},
				},
			},
		}
		setCondition(pa, metav1.Condition{
			Type:               "AbleToScale",
			Status:             metav1.ConditionTrue,
			Reason:             "ReadyToScale",
			Message:            "same message",
			ObservedGeneration: 2,
			LastTransitionTime: metav1.Now(),
		})

		assert.Len(t, pa.Status.Conditions, 1)
		assert.Equal(t, int64(2), pa.Status.Conditions[0].ObservedGeneration)
		// Nothing but the generation moved: the transition time is still the old one
		assert.Equal(t, oldTime, pa.Status.Conditions[0].LastTransitionTime)
	})
}

// ---------------------------------------------------------------------------
// getSandboxSet tests
// ---------------------------------------------------------------------------

func TestGetSandboxSet(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		sbs := newSandboxSet("test-sbs", "default", 10, 10, 10)
		r := newTestReconciler(sbs)
		pa := &agentsv1alpha1.PoolAutoscaler{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pa", Namespace: "default"},
			Spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "test-sbs",
				},
			},
		}
		got, err := r.getSandboxSet(context.Background(), pa)
		require.NoError(t, err)
		assert.Equal(t, "test-sbs", got.Name)
		assert.Equal(t, int32(10), got.Spec.Replicas)
	})

	t.Run("not found", func(t *testing.T) {
		r := newTestReconciler()
		pa := &agentsv1alpha1.PoolAutoscaler{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pa", Namespace: "default"},
			Spec: agentsv1alpha1.PoolAutoscalerSpec{
				ScaleTargetRef: agentsv1alpha1.CrossVersionObjectReference{
					Kind: "SandboxSet",
					Name: "nonexistent",
				},
			},
		}
		_, err := r.getSandboxSet(context.Background(), pa)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})
}

// ---------------------------------------------------------------------------
// sandboxSetToPoolAutoscaler tests
// ---------------------------------------------------------------------------

func TestSandboxSetToPoolAutoscaler(t *testing.T) {
	tests := []struct {
		name           string
		paObjs         []client.Object
		sbsName        string
		sbsNamespace   string
		expectRequests int
		expectPAName   string
	}{
		{
			name: "matching PA found - returns request",
			paObjs: []client.Object{
				newPoolAutoscaler("test-pa", "default", "test-sbs", 20, nil),
			},
			sbsName:        "test-sbs",
			sbsNamespace:   "default",
			expectRequests: 1,
			expectPAName:   "test-pa",
		},
		{
			name: "no matching PA - returns empty",
			paObjs: []client.Object{
				newPoolAutoscaler("other-pa", "default", "other-sbs", 20, nil),
			},
			sbsName:        "test-sbs",
			sbsNamespace:   "default",
			expectRequests: 0,
		},
		{
			name:           "empty list - returns empty",
			paObjs:         nil,
			sbsName:        "test-sbs",
			sbsNamespace:   "default",
			expectRequests: 0,
		},
		{
			name: "multiple PAs - only matching one returned",
			paObjs: []client.Object{
				newPoolAutoscaler("pa-1", "default", "sbs-1", 20, nil),
				newPoolAutoscaler("pa-2", "default", "sbs-2", 20, nil),
				newPoolAutoscaler("pa-3", "default", "sbs-2", 20, nil),
			},
			sbsName:        "sbs-2",
			sbsNamespace:   "default",
			expectRequests: 2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newTestReconciler(tt.paObjs...)
			sbs := &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      tt.sbsName,
					Namespace: tt.sbsNamespace,
				},
			}
			requests := r.sandboxSetToPoolAutoscaler(context.Background(), sbs)
			assert.Len(t, requests, tt.expectRequests)
			if tt.expectPAName != "" {
				require.NotEmpty(t, requests)
				assert.Equal(t, tt.expectPAName, requests[0].Name)
				assert.Equal(t, tt.sbsNamespace, requests[0].Namespace)
			}
		})
	}

	t.Run("list error returns nil", func(t *testing.T) {
		// Use a scheme without agentsv1alpha1 to cause a List error
		bareScheme := runtime.NewScheme()
		_ = clientgoscheme.AddToScheme(bareScheme)
		fc := fake.NewClientBuilder().WithScheme(bareScheme).Build()
		r := &Reconciler{
			Client:   fc,
			recorder: record.NewFakeRecorder(100),
			monitors: make(map[types.NamespacedName]*capacityMonitor),
		}
		sbs := &agentsv1alpha1.SandboxSet{
			ObjectMeta: metav1.ObjectMeta{Name: "test-sbs", Namespace: "default"},
		}
		requests := r.sandboxSetToPoolAutoscaler(context.Background(), sbs)
		assert.Nil(t, requests)
	})
}

// ---------------------------------------------------------------------------
// Add tests
// ---------------------------------------------------------------------------

func TestAdd(t *testing.T) {
	t.Run("returns nil when feature gate is disabled", func(t *testing.T) {
		featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.PoolAutoscalerGate, false)
		err := Add(nil, time.Minute)
		assert.NoError(t, err)
	})

	t.Run("returns nil when discovery is not available", func(t *testing.T) {
		// No generic client set in tests, so discovery.DiscoverGVK returns false.
		// Feature gate is enabled by default.
		err := Add(nil, time.Minute)
		assert.NoError(t, err)
	})
}

func TestValidateObservationParameters(t *testing.T) {
	tests := []struct {
		name           string
		window         int
		interval       int
		expectedWindow int
		expectedInt    int
	}{
		{
			name:           "valid parameters unchanged",
			window:         60,
			interval:       15,
			expectedWindow: 60,
			expectedInt:    15,
		},
		{
			name:           "zero interval falls back to defaults",
			window:         15,
			interval:       0,
			expectedWindow: defaultObservationWindowSeconds,
			expectedInt:    defaultSamplingIntervalSeconds,
		},
		{
			name:           "negative interval falls back to defaults",
			window:         15,
			interval:       -5,
			expectedWindow: defaultObservationWindowSeconds,
			expectedInt:    defaultSamplingIntervalSeconds,
		},
		{
			name:           "zero window falls back to defaults",
			window:         0,
			interval:       5,
			expectedWindow: defaultObservationWindowSeconds,
			expectedInt:    defaultSamplingIntervalSeconds,
		},
		{
			name:           "negative window falls back to defaults",
			window:         -15,
			interval:       5,
			expectedWindow: defaultObservationWindowSeconds,
			expectedInt:    defaultSamplingIntervalSeconds,
		},
		{
			name:           "window smaller than interval falls back to defaults",
			window:         10,
			interval:       15,
			expectedWindow: defaultObservationWindowSeconds,
			expectedInt:    defaultSamplingIntervalSeconds,
		},
		{
			name:           "window equal to interval falls back to defaults",
			window:         30,
			interval:       30,
			expectedWindow: defaultObservationWindowSeconds,
			expectedInt:    defaultSamplingIntervalSeconds,
		},
		{
			name:           "window one second longer than interval is valid",
			window:         31,
			interval:       30,
			expectedWindow: 31,
			expectedInt:    30,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origWindow, origInterval := observationWindowSeconds, samplingIntervalSeconds
			defer func() {
				observationWindowSeconds, samplingIntervalSeconds = origWindow, origInterval
			}()
			observationWindowSeconds, samplingIntervalSeconds = tt.window, tt.interval

			validateObservationParameters()

			assert.Equal(t, tt.expectedWindow, observationWindowSeconds, "window mismatch")
			assert.Equal(t, tt.expectedInt, samplingIntervalSeconds, "interval mismatch")
		})
	}
}
