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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

func TestResolveIntOrPercent(t *testing.T) {
	tests := []struct {
		name     string
		val      intstr.IntOrString
		total    int32
		expected int32
	}{
		{
			name:     "absolute value",
			val:      intstr.FromInt32(10),
			total:    100,
			expected: 10,
		},
		{
			name:     "percentage 70% of 10",
			val:      intstr.FromString("70%"),
			total:    10,
			expected: 7,
		},
		{
			name:     "percentage 70% of 4 rounds up",
			val:      intstr.FromString("70%"),
			total:    4,
			expected: 3,
		},
		{
			name:     "percentage 60% of 4 rounds up",
			val:      intstr.FromString("60%"),
			total:    4,
			expected: 3,
		},
		{
			name:     "percentage 80% of 4 rounds up",
			val:      intstr.FromString("80%"),
			total:    4,
			expected: 4,
		},
		{
			name:     "percentage 10% of 100",
			val:      intstr.FromString("10%"),
			total:    100,
			expected: 10,
		},
		{
			name:     "zero absolute",
			val:      intstr.FromInt32(0),
			total:    50,
			expected: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := resolveIntOrPercent(tt.val, tt.total)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// Tolerance coverage is in TestComputeWatermarks.

func TestClampToBounds(t *testing.T) {
	tests := []struct {
		name              string
		minReplicas       int32
		maxReplicas       int32
		desired           int32
		expected          int32
		expectLimited     bool
		expectLimitReason string
	}{
		{
			name:        "within bounds",
			minReplicas: 5,
			maxReplicas: 20,
			desired:     10,
			expected:    10,
		},
		{
			name:              "below min",
			minReplicas:       5,
			maxReplicas:       20,
			desired:           2,
			expected:          5,
			expectLimited:     true,
			expectLimitReason: "TooFewReplicas",
		},
		{
			name:              "above max",
			minReplicas:       5,
			maxReplicas:       20,
			desired:           30,
			expected:          20,
			expectLimited:     true,
			expectLimitReason: "TooManyReplicas",
		},
		{
			name:        "nil minReplicas defaults to 0",
			minReplicas: 0,
			maxReplicas: 10,
			desired:     0,
			expected:    0,
		},
		{
			name:        "desired equals min",
			minReplicas: 5,
			maxReplicas: 20,
			desired:     5,
			expected:    5,
		},
		{
			name:        "desired equals max",
			minReplicas: 5,
			maxReplicas: 20,
			desired:     20,
			expected:    20,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reconciler{}
			pa := &agentsv1alpha1.PoolAutoscaler{
				Spec: agentsv1alpha1.PoolAutoscalerSpec{
					MinReplicas: tt.minReplicas,
					MaxReplicas: tt.maxReplicas,
				},
			}
			result, limited, limitReason := r.clampToBounds(pa, tt.desired)
			assert.Equal(t, tt.expected, result)
			assert.Equal(t, tt.expectLimited, limited)
			assert.Equal(t, tt.expectLimitReason, limitReason)
		})
	}
}

func TestComputeDesiredReplicas(t *testing.T) {
	tests := []struct {
		name                string
		capacityPolicy      *agentsv1alpha1.CapacityPolicy
		minReplicas         int32
		maxReplicas         int32
		specReplicas        int32
		statusReplicas      int32
		available           int32
		expectedDesired     int32
		expectedReason      string
		expectedLimitReason string
	}{
		{
			name:            "no scaling policy returns spec unchanged",
			capacityPolicy:  nil,
			specReplicas:    10,
			statusReplicas:  10,
			available:       10,
			expectedDesired: 10,
			expectedReason:  "no scaling policy",
		},
		{
			name: "scale-up in progress (spec > status) — wait",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(10),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(2)
					return &v
				}(),
			},
			specReplicas:    10,
			statusReplicas:  5,
			available:       0, // below lower, but spec > status → wait
			expectedDesired: 10,
			expectedReason:  "waiting for previous scale-up to complete",
		},
		{
			name: "absolute: steady state within tolerance — no change",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(10),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(2)
					return &v
				}(),
			},
			specReplicas:    10,
			statusReplicas:  10,
			available:       10,
			expectedDesired: 10,
			expectedReason:  "within tolerance",
		},
		{
			name: "absolute: available below lower — scale up by deficit",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(7),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			minReplicas:     2,
			maxReplicas:     20,
			specReplicas:    5,
			statusReplicas:  5,
			available:       4, // below lower=6, deficit=7-4=3
			expectedDesired: 8, // statusReplicas(5) + 3 = 8
			expectedReason:  "available below lower watermark",
		},
		{
			name: "scale-up blocked by insufficient samples (guard removed, scales normally)",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(7),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			minReplicas:     2,
			maxReplicas:     20,
			specReplicas:    5,
			statusReplicas:  5,
			available:       4, // below lower=6, deficit=7-4=3
			expectedDesired: 8, // 5 + 3 = 8 (warm-up check is now in the controller)
			expectedReason:  "available below lower watermark",
		},
		{
			name: "scale-up clamped to maxReplicas",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(7),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			minReplicas:         2,
			maxReplicas:         7,
			specReplicas:        5,
			statusReplicas:      5,
			available:           4, // below lower=6, raw desired=8 > max=7
			expectedDesired:     7,
			expectedReason:      "scale-up limited by maxReplicas",
			expectedLimitReason: "TooManyReplicas",
		},
		{
			name: "already at maxReplicas — no scale-up",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(7),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			minReplicas:         2,
			maxReplicas:         5,
			specReplicas:        5,
			statusReplicas:      5,
			available:           4, // below lower=6, raw desired=8 > max=5=spec
			expectedDesired:     5,
			expectedReason:      "already at maxReplicas, scale-up skipped",
			expectedLimitReason: "TooManyReplicas",
		},
		{
			name: "absolute: all replicas stuck creating — scale up by deficit",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(7),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			minReplicas:     2,
			maxReplicas:     20,
			specReplicas:    10,
			statusReplicas:  10,
			available:       4,  // below lower=6, deficit=7-4=3
			expectedDesired: 13, // 10 + 3 = 13
			expectedReason:  "available below lower watermark",
		},
		{
			name: "absolute: available in dead zone — stable",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(10),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(5)
					return &v
				}(),
			},
			specReplicas:    5,
			statusReplicas:  5,
			available:       5,
			expectedDesired: 5,
			expectedReason:  "within tolerance",
		},
		{
			name: "absolute: scale down by excess",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(7),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			minReplicas:     5,
			maxReplicas:     20,
			specReplicas:    10,
			statusReplicas:  10,
			available:       9, // above upper=8, excess=9-7=2
			expectedDesired: 8, // 10 - 2 = 8
			expectedReason:  "available above upper watermark",
		},
		{
			name: "scale-down clamped to minReplicas",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(7),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			minReplicas:         9,
			maxReplicas:         20,
			specReplicas:        10,
			statusReplicas:      10,
			available:           9, // above upper=8, raw desired=8 < min=9
			expectedDesired:     9,
			expectedReason:      "scale-down limited by minReplicas",
			expectedLimitReason: "TooFewReplicas",
		},
		{
			name: "already at minReplicas — no scale-down",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromString("50%"),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromString("10%")
					return &v
				}(),
			},
			minReplicas: 20,
			maxReplicas: 40,
			// Pool pinned at the minimum: spec = status = available = min.
			// target=10, upper=12; available(20) > upper, raw desired=10 < min=20.
			specReplicas:        20,
			statusReplicas:      20,
			available:           20,
			expectedDesired:     20,
			expectedReason:      "already at minReplicas, scale-down skipped",
			expectedLimitReason: "", // N5: spec == min, no limit reported
		},
		{
			name: "insufficient samples no longer block scale-down (guard removed)",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(7),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			minReplicas:     5,
			maxReplicas:     20,
			specReplicas:    10,
			statusReplicas:  10,
			available:       9, // above upper=8, excess=9-7=2
			expectedDesired: 8, // 10-2=8 (warm-up check is now in the controller)
			expectedReason:  "available above upper watermark",
		},
		{
			name: "percentage: convergence step 10→7",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromString("70%"),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromString("10%")
					return &v
				}(),
			},
			minReplicas:     5,
			maxReplicas:     20,
			specReplicas:    10,
			statusReplicas:  10,
			available:       10, // target=7, excess=10-7=3
			expectedDesired: 7,  // 10-3=7
			expectedReason:  "available above upper watermark",
		},
		{
			name: "percentage: low readiness — scale up by deficit",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromString("70%"),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromString("10%")
					return &v
				}(),
			},
			minReplicas:     2,
			maxReplicas:     20,
			specReplicas:    10,
			statusReplicas:  10,
			available:       5,  // target=7, lower=6, 5<6; deficit=7-5=2
			expectedDesired: 12, // 10 + 2 = 12
			expectedReason:  "available below lower watermark",
		},
		{
			name: "percentage: scale up with 50% target",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromString("50%"),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromString("10%")
					return &v
				}(),
			},
			minReplicas:     2,
			maxReplicas:     20,
			specReplicas:    10,
			statusReplicas:  10,
			available:       3,  // target=ceil(10*50%)=5, lower=ceil(10*40%)=4; deficit=5-3=2
			expectedDesired: 12, // 10 + 2 = 12
			expectedReason:  "available below lower watermark",
		},
		{
			name: "percentage: above upper watermark — scale down",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromString("50%"),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromString("20%")
					return &v
				}(),
			},
			minReplicas:     5,
			maxReplicas:     20,
			specReplicas:    10,
			statusReplicas:  10,
			available:       8, // target=ceil(10*50%)=5, upper=ceil(10*70%)=7; 8>7, excess=8-5=3
			expectedDesired: 7, // 10 - 3 = 7
			expectedReason:  "available above upper watermark",
		},
		{
			name: "scale-down in progress (spec < status) — wait",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(7),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			specReplicas:    8,  // spec just lowered
			statusReplicas:  10, // status still lagging behind
			available:       9,  // above upper=8, but spec < status → wait
			expectedDesired: 8,
			expectedReason:  "waiting for previous scale-down to complete",
		},
		{
			name: "scale-down guard not triggered when spec equals status",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(7),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			minReplicas:     5,
			maxReplicas:     20,
			specReplicas:    10,
			statusReplicas:  10,
			available:       9, // above upper=8, excess=9-7=2
			expectedDesired: 8, // 10 - 2 = 8
			expectedReason:  "available above upper watermark",
		},
		{
			name: "percentage: minReplicas=1 pool can bootstrap",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromString("50%"),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromString("10%")
					return &v
				}(),
			},
			minReplicas:     1,
			maxReplicas:     10,
			specReplicas:    1,
			statusReplicas:  1,
			available:       0, // target=ceil(1*50%)=1, lower=ceil(1*40%)=1; 0<1, deficit=1-0=1
			expectedDesired: 2, // 1 + 1 = 2
			expectedReason:  "available below lower watermark",
		},
		{
			name: "absolute target on empty pool scales up",
			capacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(3),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(1)
					return &v
				}(),
			},
			minReplicas:     0,
			maxReplicas:     10,
			specReplicas:    0,
			statusReplicas:  0,
			available:       0, // target=3, lower=2; deficit=3
			expectedDesired: 3,
			expectedReason:  "available below lower watermark",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reconciler{
				monitors: make(map[types.NamespacedName]*capacityMonitor),
			}
			pa := &agentsv1alpha1.PoolAutoscaler{
				Spec: agentsv1alpha1.PoolAutoscalerSpec{
					MinReplicas:    tt.minReplicas,
					MaxReplicas:    tt.maxReplicas,
					CapacityPolicy: tt.capacityPolicy,
				},
			}
			pa.Name = "test-pa"
			pa.Namespace = "default"

			result, err := r.computeDesiredReplicas(
				context.Background(), pa,
				tt.specReplicas, tt.statusReplicas, tt.available,
			)
			assert.NoError(t, err)
			assert.Equal(t, tt.expectedDesired, result.desiredReplicas, "desired replicas mismatch")
			assert.Contains(t, result.reason, tt.expectedReason)
			assert.Equal(t, tt.expectedLimitReason, result.limitReason, "limitReason mismatch")
		})
	}
}

// TestComputeDesiredReplicas_StuckCreatingNoRepeatScaleUp is a regression test
// for the runaway scale-up bug: when sandboxes stay in Creating for a long
// time, statusReplicas catches up with specReplicas while available remains 0.
// The in-progress guard (specReplicas > avgReplicas) prevents repeated scale-ups:
// after the first scale-up sets a higher spec, subsequent evaluations see
// specReplicas > avgReplicas and wait.
func TestComputeDesiredReplicas_StuckCreatingNoRepeatScaleUp(t *testing.T) {
	r := &Reconciler{
		monitors: make(map[types.NamespacedName]*capacityMonitor),
	}
	pa := &agentsv1alpha1.PoolAutoscaler{
		Spec: agentsv1alpha1.PoolAutoscalerSpec{
			MaxReplicas: 100,
			CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
				TargetAvailable: intstr.FromInt32(10),
				Tolerance: func() *intstr.IntOrString {
					v := intstr.FromInt32(2)
					return &v
				}(),
			},
		},
	}
	pa.Name = "test-pa"
	pa.Namespace = "default"

	// First evaluation: spec=10, status=10, available=0 → triggers scale-up.
	// deficit = 10 - 0 = 10, desired = 10 + 10 = 20.
	result, err := r.computeDesiredReplicas(context.Background(), pa, 10, 10, 0)
	require.NoError(t, err)
	assert.Equal(t, int32(20), result.desiredReplicas)
	assert.Contains(t, result.reason, "available below lower watermark")

	// After the first scale-up: spec=20, status=10 (still creating), available=0.
	// Now specReplicas(20) > avgReplicas(10) → the in-progress guard fires.
	for i := 0; i < 5; i++ {
		result, err = r.computeDesiredReplicas(context.Background(), pa, 20, 10, 0)
		require.NoError(t, err)
		assert.Equal(t, int32(20), result.desiredReplicas, "iteration %d must not scale up again", i)
		assert.Contains(t, result.reason, "waiting for previous scale-up to complete")
	}
}

func TestComputeWatermarks(t *testing.T) {
	tests := []struct {
		name            string
		targetAvailable intstr.IntOrString
		tolerance       *intstr.IntOrString
		base            int32
		expectedTarget  int32
		expectedLower   int32
		expectedUpper   int32
	}{
		{
			name:            "absolute target and tolerance",
			targetAvailable: intstr.FromInt32(10),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromInt32(5)
				return &v
			}(),
			base:           100,
			expectedTarget: 10,
			expectedLower:  5,
			expectedUpper:  15,
		},
		{
			name:            "percentage 70%/10% with base=4 (proposal t0)",
			targetAvailable: intstr.FromString("70%"),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromString("10%")
				return &v
			}(),
			base:           4,
			expectedTarget: 3, // ceil(4*0.7) = ceil(2.8) = 3
			expectedLower:  3, // ceil(4*0.6) = ceil(2.4) = 3
			expectedUpper:  4, // ceil(4*0.8) = ceil(3.2) = 4
		},
		{
			name:            "percentage 70%/10% with base=7 (proposal t4)",
			targetAvailable: intstr.FromString("70%"),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromString("10%")
				return &v
			}(),
			base:           7,
			expectedTarget: 5, // ceil(7*0.7) = ceil(4.9) = 5
			expectedLower:  5, // ceil(7*0.6) = ceil(4.2) = 5
			expectedUpper:  6, // ceil(7*0.8) = ceil(5.6) = 6
		},
		{
			name:            "percentage 70%/10% with base=12 (proposal t6)",
			targetAvailable: intstr.FromString("70%"),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromString("10%")
				return &v
			}(),
			base:           12,
			expectedTarget: 9,  // ceil(12*0.7) = ceil(8.4) = 9
			expectedLower:  8,  // ceil(12*0.6) = ceil(7.2) = 8
			expectedUpper:  10, // ceil(12*0.8) = ceil(9.6) = 10
		},
		{
			name:            "percentage 70%/10% with base=21 (proposal t8)",
			targetAvailable: intstr.FromString("70%"),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromString("10%")
				return &v
			}(),
			base:           21,
			expectedTarget: 15, // ceil(21*0.7) = ceil(14.7) = 15
			expectedLower:  13, // ceil(21*0.6) = ceil(12.6) = 13
			expectedUpper:  17, // ceil(21*0.8) = ceil(16.8) = 17
		},
		{
			name:            "percentage 70%/10% with base=36 (proposal t10)",
			targetAvailable: intstr.FromString("70%"),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromString("10%")
				return &v
			}(),
			base:           36,
			expectedTarget: 26, // ceil(36*0.7) = ceil(25.2) = 26
			expectedLower:  22, // ceil(36*0.6) = ceil(21.6) = 22
			expectedUpper:  29, // ceil(36*0.8) = ceil(28.8) = 29
		},
		{
			name:            "nil tolerance defaults to 10%",
			targetAvailable: intstr.FromString("70%"),
			tolerance:       nil,
			base:            10,
			expectedTarget:  7, // ceil(10*0.7) = 7
			expectedLower:   6, // ceil(10*0.6) = 6
			expectedUpper:   8, // ceil(10*0.8) = 8
		},
		{
			name:            "absolute target with default percentage tolerance",
			targetAvailable: intstr.FromInt32(5),
			tolerance:       nil,
			base:            100,
			expectedTarget:  5,
			expectedLower:   4, // tol = ceil(5*10%) = 1
			expectedUpper:   6,
		},
		{
			name:            "absolute target with explicit percentage tolerance",
			targetAvailable: intstr.FromInt32(5),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromString("10%")
				return &v
			}(),
			base:           100,
			expectedTarget: 5,
			expectedLower:  4, // tol = ceil(5*10%) = 1, anchored to target not pool
			expectedUpper:  6,
		},
		{
			name:            "absolute target with large percentage tolerance still keeps scale-up reachable",
			targetAvailable: intstr.FromInt32(5),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromString("50%")
				return &v
			}(),
			base:           100,
			expectedTarget: 5,
			expectedLower:  2, // tol = ceil(5*50%) = 3; must stay > 0 so scale-up can fire
			expectedUpper:  8,
		},
		{
			name:            "absolute target with absolute tolerance",
			targetAvailable: intstr.FromInt32(10),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromInt32(3)
				return &v
			}(),
			base:           100,
			expectedTarget: 10,
			expectedLower:  7,
			expectedUpper:  13,
		},
		{
			name:            "percentage target with absolute tolerance",
			targetAvailable: intstr.FromString("70%"),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromInt32(5)
				return &v
			}(),
			base:           100,
			expectedTarget: 70,
			expectedLower:  65,
			expectedUpper:  75,
		},
		{
			name:            "small absolute target with percentage tolerance keeps tol >= 1",
			targetAvailable: intstr.FromInt32(1),
			tolerance: func() *intstr.IntOrString {
				v := intstr.FromString("10%")
				return &v
			}(),
			base:           100,
			expectedTarget: 1,
			expectedLower:  0, // tol = ceil(1*10%) = 1, lower clamped to 0
			expectedUpper:  2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target, lower, upper := computeWatermarks(tt.targetAvailable, tt.tolerance, tt.base)
			assert.Equal(t, tt.expectedTarget, target, "target mismatch")
			assert.Equal(t, tt.expectedLower, lower, "lower watermark mismatch")
			assert.Equal(t, tt.expectedUpper, upper, "upper watermark mismatch")
		})
	}
}

func TestRecordScale(t *testing.T) {
	t.Run("record scale up sets lastScaleUpAt", func(t *testing.T) {
		m := &capacityMonitor{
			lastScaleDownAt: time.Now().Add(-5 * time.Second),
		}
		now := time.Now()
		m.recordScale(scaleEvent{at: now, before: 5, after: 10}, false)
		assert.Equal(t, now, m.lastScaleUpAt)
		// lastScaleDownAt unchanged
		assert.False(t, m.lastScaleDownAt.IsZero())
	})

	t.Run("record scale down sets lastScaleDownAt", func(t *testing.T) {
		m := &capacityMonitor{
			lastScaleUpAt: time.Now().Add(-5 * time.Second),
		}
		now := time.Now()
		m.recordScale(scaleEvent{at: now, before: 10, after: 5}, false)
		assert.Equal(t, now, m.lastScaleDownAt)
		// lastScaleUpAt unchanged
		assert.False(t, m.lastScaleUpAt.IsZero())
	})

	t.Run("record scale does not clear samples", func(t *testing.T) {
		now := time.Now()
		m := &capacityMonitor{
			samples: []sample{
				{timestamp: now.Add(-30 * time.Second), available: 5, statusReplicas: 10},
				{timestamp: now.Add(-15 * time.Second), available: 6, statusReplicas: 10},
			},
		}
		m.recordScale(scaleEvent{at: now, before: 5, after: 10}, false)
		assert.Len(t, m.samples, 2)
	})
}

func TestCapacityRetryWaitsForNewSample(t *testing.T) {
	now := time.Unix(100, 0)
	next := now.Add(time.Duration(samplingIntervalSeconds) * time.Second)
	m := &capacityMonitor{}
	require.True(t, m.addSampleIfDue(10, 10, now))

	// A reversed increase must not defer a subsequent decrease. If that
	// decrease also makes no progress, both directions must wait.
	m.deferRetryIfNoProgress(10, 15, 9)
	require.False(t, m.shouldScale(sourceCapacity, 9, 15))
	require.True(t, m.shouldScale(sourceCapacity, 9, 5))
	m.deferRetryIfNoProgress(9, 5, 9)
	require.False(t, m.addSampleIfDue(9, 9, next.Add(-time.Nanosecond)))
	assert.False(t, m.shouldScale(sourceCapacity, 9, 5))
	assert.False(t, m.shouldScale(sourceCapacity, 9, 15))

	require.True(t, m.addSampleIfDue(9, 9, next))
	assert.True(t, m.shouldScale(sourceCapacity, 9, 5))
	assert.True(t, m.shouldScale(sourceCapacity, 9, 15))
}

func TestAddSampleIfDue(t *testing.T) {
	expectedCap := int(observationWindowSeconds/samplingIntervalSeconds) + 1 // 7 with default 30/5

	tests := []struct {
		name           string
		lastSampleAt   time.Time
		now            time.Time
		available      int32
		statusReplicas int32
		expectedAdded  bool
		expectedLen    int
		expectedCap    int // -1 means don't check
	}{
		{
			name:           "first sample added",
			lastSampleAt:   time.Time{},
			now:            time.Now(),
			available:      10,
			statusReplicas: 20,
			expectedAdded:  true,
			expectedLen:    1,
			expectedCap:    expectedCap,
		},
		{
			name:           "sample within interval rejected",
			lastSampleAt:   time.Now(),
			now:            time.Now().Add(time.Duration(samplingIntervalSeconds) * time.Second / 2), // half the sampling interval
			available:      10,
			statusReplicas: 20,
			expectedAdded:  false,
			expectedLen:    0,
			expectedCap:    -1,
		},
		{
			name:           "sample after interval added",
			lastSampleAt:   time.Now().Add(-time.Duration(samplingIntervalSeconds) * time.Second * 2), // twice the sampling interval
			now:            time.Now(),
			available:      10,
			statusReplicas: 20,
			expectedAdded:  true,
			expectedLen:    1,
			expectedCap:    expectedCap,
		},
		{
			name:           "pre-allocation on first use",
			lastSampleAt:   time.Time{},
			now:            time.Now(),
			available:      1,
			statusReplicas: 1,
			expectedAdded:  true,
			expectedLen:    1,
			expectedCap:    expectedCap,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &capacityMonitor{
				lastSampleAt: tt.lastSampleAt,
			}
			added := m.addSampleIfDue(tt.available, tt.statusReplicas, tt.now)
			assert.Equal(t, tt.expectedAdded, added)
			assert.Len(t, m.samples, tt.expectedLen)
			if tt.expectedCap >= 0 {
				assert.Equal(t, tt.expectedCap, cap(m.samples))
			}
		})
	}
}

func TestPruneSamples(t *testing.T) {
	window := time.Duration(observationWindowSeconds) * time.Second

	tests := []struct {
		name          string
		setupSamples  func(now time.Time) []sample
		expectedLen   int
		expectedAvail int32 // available of first remaining sample (0 means don't check)
	}{
		{
			name: "all samples within window",
			setupSamples: func(now time.Time) []sample {
				return []sample{
					{timestamp: now.Add(-window / 2), available: 5, statusReplicas: 10},
					{timestamp: now.Add(-window / 4), available: 6, statusReplicas: 10},
				}
			},
			expectedLen:   2,
			expectedAvail: 0,
		},
		{
			name: "old samples pruned",
			setupSamples: func(now time.Time) []sample {
				return []sample{
					{timestamp: now.Add(-window * 2), available: 5, statusReplicas: 10},
					{timestamp: now.Add(-window / 2), available: 6, statusReplicas: 10},
				}
			},
			expectedLen:   1,
			expectedAvail: 6,
		},
		{
			name: "boundary - exactly at window edge (inclusive)",
			setupSamples: func(now time.Time) []sample {
				return []sample{
					{timestamp: now.Add(-window), available: 5, statusReplicas: 10}, // exactly at cutoff, now retained
					{timestamp: now.Add(-window / 3), available: 6, statusReplicas: 10},
				}
			},
			expectedLen:   2,
			expectedAvail: 5,
		},
		{
			name: "empty samples",
			setupSamples: func(now time.Time) []sample {
				return nil
			},
			expectedLen:   0,
			expectedAvail: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			m := &capacityMonitor{
				samples: tt.setupSamples(now),
			}
			m.pruneSamples(now)
			assert.Len(t, m.samples, tt.expectedLen)
			if tt.expectedAvail > 0 && tt.expectedLen > 0 {
				assert.Equal(t, tt.expectedAvail, m.samples[0].available)
			}
		})
	}
}

func TestWindowIsWarm(t *testing.T) {
	tests := []struct {
		name     string
		samples  []sample
		expected bool
	}{
		{
			name:     "zero samples",
			samples:  nil,
			expected: false,
		},
		{
			name: "single sample",
			samples: []sample{
				{timestamp: time.Now()},
			},
			expected: false,
		},
		{
			name: "2 samples span 10s (less than half window)",
			samples: func() []sample {
				now := time.Now()
				return []sample{
					{timestamp: now.Add(-10 * time.Second)},
					{timestamp: now},
				}
			}(),
			expected: false,
		},
		{
			name: "2 samples span 15s (exactly half window)",
			samples: func() []sample {
				now := time.Now()
				return []sample{
					{timestamp: now.Add(-15 * time.Second)},
					{timestamp: now},
				}
			}(),
			expected: true,
		},
		{
			name: "5 samples span 25s",
			samples: func() []sample {
				now := time.Now()
				return []sample{
					{timestamp: now.Add(-25 * time.Second)},
					{timestamp: now.Add(-20 * time.Second)},
					{timestamp: now.Add(-15 * time.Second)},
					{timestamp: now.Add(-10 * time.Second)},
					{timestamp: now},
				}
			}(),
			expected: true,
		},
		{
			name: "cadence 6s with 5 samples (span 24s) - previously blocked scenario",
			samples: func() []sample {
				now := time.Now()
				// Simulates reconcile cadence > samplingInterval (6s > 5s).
				// Under the old sampleCount guard this would permanently block
				// because only 5 samples fit the window (< expectedSamples=6).
				return []sample{
					{timestamp: now.Add(-24 * time.Second)},
					{timestamp: now.Add(-18 * time.Second)},
					{timestamp: now.Add(-12 * time.Second)},
					{timestamp: now.Add(-6 * time.Second)},
					{timestamp: now},
				}
			}(),
			expected: true, // span=24s >= 15s (half of 30s window)
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &capacityMonitor{
				samples: tt.samples,
			}
			assert.Equal(t, tt.expected, m.windowIsWarm())
		})
	}
}

func TestAggregatedValues(t *testing.T) {
	tests := []struct {
		name           string
		samples        []sample
		expectedAvail  int32
		expectedStatus int32
		expectedOk     bool
	}{
		{
			name:           "empty samples",
			samples:        nil,
			expectedAvail:  0,
			expectedStatus: 0,
			expectedOk:     false,
		},
		{
			name: "single sample",
			samples: []sample{
				{timestamp: time.Now(), available: 7, statusReplicas: 20},
			},
			expectedAvail:  7,
			expectedStatus: 20,
			expectedOk:     true,
		},
		{
			name: "multiple samples",
			samples: []sample{
				{timestamp: time.Now().Add(-30 * time.Second), available: 10, statusReplicas: 20},
				{timestamp: time.Now().Add(-20 * time.Second), available: 8, statusReplicas: 20},
				{timestamp: time.Now().Add(-10 * time.Second), available: 6, statusReplicas: 20},
			},
			expectedAvail:  8, // (10+8+6)/3 = 8
			expectedStatus: 20,
			expectedOk:     true,
		},
		{
			name: "rounding uses math.Round",
			samples: []sample{
				{timestamp: time.Now().Add(-10 * time.Second), available: 7, statusReplicas: 20},
				{timestamp: time.Now(), available: 8, statusReplicas: 20},
			},
			expectedAvail:  8, // (7+8)/2 = 7.5 rounds to 8
			expectedStatus: 20,
			expectedOk:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &capacityMonitor{
				samples: tt.samples,
			}
			avail, status, _, ok := m.aggregatedValues()
			assert.Equal(t, tt.expectedAvail, avail)
			assert.Equal(t, tt.expectedStatus, status)
			assert.Equal(t, tt.expectedOk, ok)
		})
	}
}

func TestObserveAndAggregate(t *testing.T) {
	tests := []struct {
		name              string
		setupMonitor      func(m *capacityMonitor)
		rawAvailable      int32
		rawStatusReplicas int32
		hasSecondCall     bool
		secondAvailable   int32
		secondStatus      int32
		expectedAvail     int32
		expectedStatus    int32
	}{
		{
			name: "no samples - warm-up fallback",
			setupMonitor: func(m *capacityMonitor) {
				// empty monitor — first sample will be added with raw values
			},
			rawAvailable:      10,
			rawStatusReplicas: 20,
			expectedAvail:     10,
			expectedStatus:    20,
		},
		{
			name: "single sample",
			setupMonitor: func(m *capacityMonitor) {
				now := time.Now()
				m.samples = []sample{
					{timestamp: now, available: 10, statusReplicas: 20},
				}
				m.lastSampleAt = now
			},
			rawAvailable:      5, // different from existing sample
			rawStatusReplicas: 10,
			expectedAvail:     10, // returns existing sample's value, not raw
			expectedStatus:    20,
		},
		{
			name: "multiple samples average",
			setupMonitor: func(m *capacityMonitor) {
				now := time.Now()
				window := time.Duration(observationWindowSeconds) * time.Second
				m.samples = []sample{
					{timestamp: now.Add(-window * 2 / 3), available: 10, statusReplicas: 20},
					{timestamp: now.Add(-window / 2), available: 8, statusReplicas: 20},
					{timestamp: now.Add(-window / 4), available: 6, statusReplicas: 20},
				}
				m.lastSampleAt = now // recent enough to prevent new sample addition
			},
			rawAvailable:      5,
			rawStatusReplicas: 10,
			expectedAvail:     8, // (10+8+6)/3 = 8
			expectedStatus:    20,
		},
		{
			name: "sampling interval enforced",
			setupMonitor: func(m *capacityMonitor) {
				// empty monitor — first call will add a sample
			},
			rawAvailable:      10,
			rawStatusReplicas: 20,
			hasSecondCall:     true,
			secondAvailable:   5,
			secondStatus:      10,
			expectedAvail:     10, // second call returns first sample's value
			expectedStatus:    20,
		},
		{
			name: "window expiry prunes old samples",
			setupMonitor: func(m *capacityMonitor) {
				oldTime := time.Now().Add(-120 * time.Second)
				m.samples = []sample{
					{timestamp: oldTime, available: 100, statusReplicas: 100},
				}
				m.lastSampleAt = oldTime
			},
			rawAvailable:      5,
			rawStatusReplicas: 10,
			expectedAvail:     5, // old sample pruned, only new sample (5, 10)
			expectedStatus:    10,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			monitor := &capacityMonitor{}
			tt.setupMonitor(monitor)

			avail, status, _ := monitor.observeAndAggregate(
				context.Background(), tt.rawAvailable, tt.rawStatusReplicas,
			)

			if tt.hasSecondCall {
				avail, status, _ = monitor.observeAndAggregate(
					context.Background(), tt.secondAvailable, tt.secondStatus,
				)
			}

			assert.Equal(t, tt.expectedAvail, avail)
			assert.Equal(t, tt.expectedStatus, status)
		})
	}
}

func TestResolveScaleUpCooldown(t *testing.T) {
	policyWithScaleUpWindow := func(window *int32) *agentsv1alpha1.CapacityPolicy {
		return &agentsv1alpha1.CapacityPolicy{
			ScaleUp: &agentsv1alpha1.CapacityScalingRules{StabilizationWindowSeconds: window},
		}
	}
	tests := []struct {
		name                 string
		policy               *agentsv1alpha1.CapacityPolicy
		sbxMaxPendingTimeout time.Duration
		expected             time.Duration
	}{
		{name: "unset pending timeout uses default cooldown", expected: 60 * time.Second},
		{name: "nil policy uses default", sbxMaxPendingTimeout: 50 * time.Second, expected: 60 * time.Second},
		{name: "nil scale up uses default", policy: &agentsv1alpha1.CapacityPolicy{}, sbxMaxPendingTimeout: 50 * time.Second, expected: 60 * time.Second},
		{name: "omitted window uses default", policy: policyWithScaleUpWindow(nil), sbxMaxPendingTimeout: 50 * time.Second, expected: 60 * time.Second},
		{name: "configured value below pending minimum is raised", policy: policyWithScaleUpWindow(int32Ptr(30)), sbxMaxPendingTimeout: 50 * time.Second, expected: 60 * time.Second},
		{name: "configured value at pending minimum is unchanged", policy: policyWithScaleUpWindow(int32Ptr(60)), sbxMaxPendingTimeout: 50 * time.Second, expected: 60 * time.Second},
		{name: "configured value above pending minimum is unchanged", policy: policyWithScaleUpWindow(int32Ptr(120)), sbxMaxPendingTimeout: 60 * time.Second, expected: 120 * time.Second},
		{name: "large pending timeout raises default cooldown", sbxMaxPendingTimeout: 120 * time.Second, expected: 130 * time.Second},
		{name: "maximum pending timeout produces 3600 second cooldown", sbxMaxPendingTimeout: 3590 * time.Second, expected: 3600 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, resolveScaleUpCooldown(tt.policy, tt.sbxMaxPendingTimeout))
		})
	}
}

func TestApplyStabilizationWindow_Cooldown(t *testing.T) {
	tests := []struct {
		name             string
		specReplicas     int32
		desiredReplicas  int32
		scaleUpWindow    *int32
		scaleDownWindow  *int32
		setupMonitor     func(m *capacityMonitor)
		lastScaleTimeAgo time.Duration // if > 0, sets pa.Status.LastScaleTime to now-lastScaleTimeAgo
		expected         int32
	}{
		{
			name:            "first scale up - no cooldown",
			specReplicas:    10,
			desiredReplicas: 15,
			scaleUpWindow:   int32Ptr(60),
			scaleDownWindow: int32Ptr(60),
			setupMonitor: func(m *capacityMonitor) {
				// lastScaleUpAt is zero (default) — first scale is immediate
			},
			expected: 15,
		},
		{
			name:            "scale up in cooldown",
			specReplicas:    10,
			desiredReplicas: 15,
			scaleUpWindow:   int32Ptr(60),
			scaleDownWindow: int32Ptr(60),
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleUpAt = time.Now().Add(-10 * time.Second) // recent, within 60s cooldown
			},
			expected: 10, // returns spec (blocked by cooldown)
		},
		{
			name:            "scale up cooldown expired",
			specReplicas:    10,
			desiredReplicas: 15,
			scaleUpWindow:   int32Ptr(60),
			scaleDownWindow: int32Ptr(60),
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleUpAt = time.Now().Add(-100 * time.Second) // 100s > 60s cooldown
			},
			expected: 15,
		},
		{
			name:            "first scale down - no cooldown",
			specReplicas:    10,
			desiredReplicas: 5,
			scaleUpWindow:   int32Ptr(60),
			scaleDownWindow: int32Ptr(60),
			setupMonitor: func(m *capacityMonitor) {
				// lastScaleDownAt is zero (default) — first scale is immediate
			},
			expected: 5,
		},
		{
			name:            "scale down in cooldown",
			specReplicas:    10,
			desiredReplicas: 5,
			scaleUpWindow:   int32Ptr(60),
			scaleDownWindow: int32Ptr(60),
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleDownAt = time.Now().Add(-10 * time.Second) // recent, within 60s cooldown
			},
			expected: 10, // returns spec (blocked by cooldown)
		},
		{
			name:            "scale down cooldown expired",
			specReplicas:    10,
			desiredReplicas: 5,
			scaleUpWindow:   int32Ptr(60),
			scaleDownWindow: int32Ptr(60),
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleDownAt = time.Now().Add(-100 * time.Second) // 100s > 60s cooldown
			},
			expected: 5,
		},
		{
			name:            "scale down is not blocked by recent scale up",
			specReplicas:    10,
			desiredReplicas: 5,
			scaleUpWindow:   int32Ptr(60),
			scaleDownWindow: int32Ptr(60),
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleUpAt = time.Now().Add(-10 * time.Second)
			},
			expected: 5,
		},
		{
			name:            "dead zone - no scaling",
			specReplicas:    10,
			desiredReplicas: 10,
			scaleUpWindow:   int32Ptr(60),
			scaleDownWindow: int32Ptr(60),
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleUpAt = time.Now().Add(-10 * time.Second)
				m.lastScaleDownAt = time.Now().Add(-10 * time.Second)
			},
			expected: 10,
		},
		{
			name:            "scale up window zero is normalized to minimum cooldown",
			specReplicas:    10,
			desiredReplicas: 15,
			scaleUpWindow:   int32Ptr(0),
			scaleDownWindow: int32Ptr(0),
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleUpAt = time.Now().Add(-1 * time.Second)
			},
			expected: 10,
		},
		{
			name:            "omitted scale up window uses default cooldown",
			specReplicas:    10,
			desiredReplicas: 15,
			scaleUpWindow:   nil,
			scaleDownWindow: int32Ptr(60),
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleUpAt = time.Now().Add(-30 * time.Second)
			},
			expected: 10,
		},
		{
			// Regression: scale-up cooldown must also observe the most recent
			// scale-down recorded on the monitor. Without this the controller
			// would allow a scale-up right after a scale-down flush.
			name:            "scale up blocked by recent scale down on monitor",
			specReplicas:    10,
			desiredReplicas: 15,
			scaleUpWindow:   int32Ptr(60),
			scaleDownWindow: int32Ptr(60),
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleUpAt = time.Now().Add(-120 * time.Second) // outside cooldown
				m.lastScaleDownAt = time.Now().Add(-5 * time.Second) // inside cooldown
			},
			expected: 10,
		},
		{
			// Regression: persisted pa.Status.LastScaleTime must dominate when
			// it is newer than the in-memory monitor, so a fresh controller
			// process still honors cooldown after a restart.
			name:             "scale up blocked by persisted Status.LastScaleTime",
			specReplicas:     10,
			desiredReplicas:  15,
			scaleUpWindow:    int32Ptr(60),
			scaleDownWindow:  int32Ptr(60),
			setupMonitor:     func(m *capacityMonitor) {},
			lastScaleTimeAgo: 10 * time.Second,
			expected:         10,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reconciler{}
			pa := &agentsv1alpha1.PoolAutoscaler{
				Spec: agentsv1alpha1.PoolAutoscalerSpec{
					CapacityPolicy: &agentsv1alpha1.CapacityPolicy{
						ScaleUp: &agentsv1alpha1.CapacityScalingRules{
							StabilizationWindowSeconds: tt.scaleUpWindow,
						},
						ScaleDown: &agentsv1alpha1.CapacityScalingRules{
							StabilizationWindowSeconds: tt.scaleDownWindow,
						},
					},
				},
			}
			if tt.lastScaleTimeAgo > 0 {
				t := metav1.NewTime(time.Now().Add(-tt.lastScaleTimeAgo))
				pa.Status.LastScaleTime = &t
			}

			monitor := &capacityMonitor{}
			tt.setupMonitor(monitor)

			result, blocked, _ := r.applyStabilizationWindow(
				pa, monitor, tt.specReplicas, tt.desiredReplicas,
			)
			assert.Equal(t, tt.expected, result)
			assert.Equal(t, tt.expected != tt.desiredReplicas, blocked)
		})
	}
}

func TestMonitorScaleHistory(t *testing.T) {
	// Growing the window must see the same history regardless of whether a
	// short window was evaluated just before or after its expiry.
	for _, elapsed := range []time.Duration{59 * time.Second, 60 * time.Second, 61 * time.Second} {
		t.Run(elapsed.String(), func(t *testing.T) {
			pa := newPoolAutoscaler("pa", "ns", "pool", 1000, &agentsv1alpha1.CapacityPolicy{
				ScaleDown: replicaRateRules(60),
			})
			key := types.NamespacedName{Namespace: pa.Namespace, Name: pa.Name}
			r := newTestReconciler(pa)
			m := r.getOrCreateMonitorFor(key, pa.UID, "pool", "pool-uid")
			now := time.Now()
			first := scaleEvent{at: now, before: 500, after: 450}
			m.recordScale(first, true)
			r.syncScaleHistory(key, pa, now.Add(elapsed))
			pa.Spec.CapacityPolicy.ScaleDown = replicaRateRules(300)
			target, reason, err := r.applyRateLimit(pa, m, 450, 20, now.Add(62*time.Second))
			require.NoError(t, err)
			assert.Equal(t, int32(450), target)
			assert.Equal(t, reasonScaleDownRateLimited, reason)

			// Changing direction or disabling with a list keeps both directions.
			pa.Spec.CapacityPolicy.ScaleUp = pa.Spec.CapacityPolicy.ScaleDown
			pa.Spec.CapacityPolicy.ScaleDown = nil
			disabled := agentsv1alpha1.DisabledPolicySelect
			pa.Spec.CapacityPolicy.ScaleUp.SelectPolicy = &disabled
			second := scaleEvent{at: now.Add(10 * time.Minute), before: 450, after: 470}
			m.recordScale(second, true)
			r.syncScaleHistory(key, pa, now.Add(30*time.Minute-time.Nanosecond))
			assert.Equal(t, []scaleEvent{first, second}, m.scaleEvents)
			r.syncScaleHistory(key, pa, now.Add(30*time.Minute))
			assert.Equal(t, []scaleEvent{second}, m.scaleEvents)
			pa.Spec.CapacityPolicy.ScaleUp.Policies = nil
			r.syncScaleHistory(key, pa, now.Add(31*time.Minute))
			assert.Empty(t, m.scaleEvents)
			assert.Equal(t, now, m.lastScaleDownAt)
			assert.Equal(t, second.at, m.lastScaleUpAt)
		})
	}
}

// TestApplyStabilizationWindow_DefaultWindow tests the fallback logic when
// ScaleUp/ScaleDown or their StabilizationWindowSeconds are nil.
// - nil ScaleUp -> default 60s cooldown
// - nil ScaleDown -> defaultScaleDownStabilization = 300 (300s cooldown)
func TestApplyStabilizationWindow_DefaultWindow(t *testing.T) {
	tests := []struct {
		name            string
		specReplicas    int32
		desiredReplicas int32
		setupMonitor    func(m *capacityMonitor)
		expected        int32
	}{
		{
			name:            "nil ScaleUp and ScaleDown - scale up uses default 60s cooldown",
			specReplicas:    10,
			desiredReplicas: 15,
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleUpAt = time.Now().Add(-1 * time.Second)
			},
			expected: 10,
		},
		{
			name:            "nil ScaleUp and ScaleDown - scale down uses default 300s cooldown, within cooldown",
			specReplicas:    10,
			desiredReplicas: 5,
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleDownAt = time.Now().Add(-10 * time.Second) // within 300s default
			},
			expected: 10, // blocked by default 300s cooldown
		},
		{
			name:            "nil ScaleUp and ScaleDown - scale down uses default 300s cooldown, expired",
			specReplicas:    10,
			desiredReplicas: 5,
			setupMonitor: func(m *capacityMonitor) {
				m.lastScaleDownAt = time.Now().Add(-400 * time.Second) // beyond 300s default
			},
			expected: 5, // allowed
		},
		{
			name:            "nil ScaleUp and ScaleDown - first scale down no cooldown",
			specReplicas:    10,
			desiredReplicas: 5,
			setupMonitor: func(m *capacityMonitor) {
				// lastScaleDownAt is zero - first scale is immediate even with default 300s
			},
			expected: 5,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reconciler{}
			// CapacityPolicy with nil ScaleUp/ScaleDown - triggers default fallback logic
			pa := &agentsv1alpha1.PoolAutoscaler{
				Spec: agentsv1alpha1.PoolAutoscalerSpec{
					CapacityPolicy: &agentsv1alpha1.CapacityPolicy{},
				},
			}
			monitor := &capacityMonitor{}
			tt.setupMonitor(monitor)

			result, blocked, _ := r.applyStabilizationWindow(
				pa, monitor, tt.specReplicas, tt.desiredReplicas,
			)
			assert.Equal(t, tt.expected, result)
			assert.Equal(t, tt.expected != tt.desiredReplicas, blocked)
		})
	}
}

// TestGetOrCreateMonitor_CreationPath verifies the first observation on a new monitor.
func TestGetOrCreateMonitor_CreationPath(t *testing.T) {
	r := &Reconciler{monitors: make(map[types.NamespacedName]*capacityMonitor)}
	key := types.NamespacedName{Namespace: "default", Name: "test-pa"}

	// Ensure no monitor exists before the call
	_, exists := r.monitors[key]
	assert.False(t, exists)

	monitor := r.getOrCreateMonitorFor(key, "pa-1", "test-sbs", "pool-1")
	avgAvail, avgStatus, sampleCount := monitor.observeAndAggregate(context.Background(), 10, 20)

	// With a single sample added, aggregated values equal the raw values
	assert.Equal(t, int32(10), avgAvail)
	assert.Equal(t, int32(20), avgStatus)
	assert.Equal(t, 1, sampleCount)

	// Monitor was created
	m, ok := r.monitors[key]
	assert.True(t, ok)
	assert.NotNil(t, m)
	assert.Len(t, m.samples, 1) // first sample was added
}

// TestGetOrCreateMonitorFor_IdentityChange verifies that a monitor is
// discarded and recreated when the PoolAutoscaler or target identity changes,
// so stale samples and cooldowns never leak across object lifecycles.
func TestGetOrCreateMonitorFor_IdentityChange(t *testing.T) {
	tests := []struct {
		name            string
		existingUID     types.UID
		existingTarget  string
		requestUID      types.UID
		requestTarget   string
		requestPoolUID  types.UID
		expectSameMonit bool
	}{
		{
			name:            "same uid and targetRef - monitor reused",
			existingUID:     "uid-1",
			existingTarget:  "sbs-1",
			requestUID:      "uid-1",
			requestTarget:   "sbs-1",
			requestPoolUID:  "pool-1",
			expectSameMonit: true,
		},
		{
			name:            "uid changed (PA recreated) - monitor discarded",
			existingUID:     "uid-1",
			existingTarget:  "sbs-1",
			requestUID:      "uid-2",
			requestTarget:   "sbs-1",
			requestPoolUID:  "pool-1",
			expectSameMonit: false,
		},
		{
			name:            "targetRef changed (PA retargeted) - monitor discarded",
			existingUID:     "uid-1",
			existingTarget:  "sbs-1",
			requestUID:      "uid-1",
			requestTarget:   "sbs-2",
			requestPoolUID:  "pool-1",
			expectSameMonit: false,
		},
		{
			name:            "same target name with a new SandboxSet UID - monitor discarded",
			existingUID:     "uid-1",
			existingTarget:  "sbs-1",
			requestUID:      "uid-1",
			requestTarget:   "sbs-1",
			requestPoolUID:  "pool-2",
			expectSameMonit: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reconciler{monitors: make(map[types.NamespacedName]*capacityMonitor)}
			key := types.NamespacedName{Namespace: "default", Name: "test-pa"}
			existing := &capacityMonitor{
				paUID:     tt.existingUID,
				targetRef: tt.existingTarget,
				targetUID: "pool-1",
				samples: []sample{
					{timestamp: time.Now(), available: 5, statusReplicas: 10},
				},
				lastScaleUpAt: time.Now(),
				scaleEvents:   []scaleEvent{{at: time.Now(), before: 5, after: 10}},
			}
			r.monitors[key] = existing

			got := r.getOrCreateMonitorFor(key, tt.requestUID, tt.requestTarget, tt.requestPoolUID)

			if tt.expectSameMonit {
				assert.Same(t, existing, got)
				assert.Len(t, got.samples, 1)
				assert.Len(t, got.scaleEvents, 1)
			} else {
				assert.NotSame(t, existing, got)
				assert.Empty(t, got.samples, "stale samples must not leak into the new monitor")
				assert.Empty(t, got.scaleEvents, "stale events must not leak into the new monitor")
				assert.True(t, got.lastScaleUpAt.IsZero(), "stale cooldowns must not leak into the new monitor")
				assert.Equal(t, tt.requestUID, got.paUID)
				assert.Equal(t, tt.requestTarget, got.targetRef)
				assert.Equal(t, tt.requestPoolUID, got.targetUID)
				assert.Same(t, got, r.monitors[key], "new monitor must replace the stale one")
			}
		})
	}
}

// TestDeleteMonitor verifies that deleteMonitor removes the capacity
// monitor for a given key, is a no-op for non-existent keys, and does
// not affect other monitors.
func TestDeleteMonitor(t *testing.T) {
	t.Run("removes existing monitor", func(t *testing.T) {
		r := &Reconciler{monitors: make(map[types.NamespacedName]*capacityMonitor)}
		key := types.NamespacedName{Namespace: "default", Name: "test-pa"}
		r.monitors[key] = &capacityMonitor{
			samples: []sample{
				{timestamp: time.Now(), available: 5, statusReplicas: 10},
			},
		}

		r.deleteMonitor(key)

		_, exists := r.monitors[key]
		assert.False(t, exists)
	})

	t.Run("no-op when monitor does not exist", func(t *testing.T) {
		r := &Reconciler{monitors: make(map[types.NamespacedName]*capacityMonitor)}
		key := types.NamespacedName{Namespace: "default", Name: "nonexistent"}

		// Should not panic
		r.deleteMonitor(key)

		_, exists := r.monitors[key]
		assert.False(t, exists)
	})

	t.Run("other monitors unaffected", func(t *testing.T) {
		r := &Reconciler{monitors: make(map[types.NamespacedName]*capacityMonitor)}
		key1 := types.NamespacedName{Namespace: "default", Name: "pa-1"}
		key2 := types.NamespacedName{Namespace: "default", Name: "pa-2"}
		r.monitors[key1] = &capacityMonitor{}
		r.monitors[key2] = &capacityMonitor{}

		r.deleteMonitor(key1)

		_, exists1 := r.monitors[key1]
		assert.False(t, exists1)
		_, exists2 := r.monitors[key2]
		assert.True(t, exists2)
	})
}

func int32Ptr(v int32) *int32 {
	return &v
}

// ---------------------------------------------------------------------------
// computeCronDesiredReplicas tests
// ---------------------------------------------------------------------------

func TestComputeCronDesiredReplicas(t *testing.T) {
	utc := "UTC"
	tests := []struct {
		name           string
		cronPolicies   []agentsv1alpha1.CronScalingPolicy
		specReplicas   int32
		now            time.Time
		creationTime   time.Time
		expectReplicas int32
		expectReason   string
		expectError    string
	}{
		{
			name: "cron policy triggers - returns targetReplicas",
			cronPolicies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "scale-up", Schedule: "0 8 * * *", TargetReplicas: 50, TimeZone: &utc},
			},
			specReplicas:   10,
			now:            time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			creationTime:   time.Date(2026, 7, 3, 7, 0, 0, 0, time.UTC),
			expectReplicas: 50,
			expectReason:   "cron policy \"scale-up\" triggered",
			expectError:    "",
		},
		{
			name: "no cron policy triggered - returns specReplicas",
			cronPolicies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "scale-up", Schedule: "0 8 * * *", TargetReplicas: 50, TimeZone: &utc},
			},
			specReplicas:   10,
			now:            time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC),
			creationTime:   time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC), // just created
			expectReplicas: 10,
			expectReason:   "no cron policy has triggered yet",
			expectError:    "",
		},
		{
			name: "error from evaluateCronPolicies - returns specReplicas and error",
			cronPolicies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "bad", Schedule: "INVALID", TargetReplicas: 10, TimeZone: &utc},
			},
			specReplicas:   10,
			now:            time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC),
			creationTime:   time.Date(2026, 7, 3, 0, 0, 0, 0, time.UTC),
			expectReplicas: 10,
			expectReason:   "",
			expectError:    "invalid cron expression",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &Reconciler{}
			// Build initial AppliedCronPolicies from creationTime to simulate existing baseline
			var appliedCron []agentsv1alpha1.CronScalingPolicyStatus
			if !tt.creationTime.IsZero() {
				for _, p := range tt.cronPolicies {
					t := metav1.NewTime(tt.creationTime)
					appliedCron = append(appliedCron, agentsv1alpha1.CronScalingPolicyStatus{Name: p.Name, LastScheduleTime: &t})
				}
			}
			pa := &agentsv1alpha1.PoolAutoscaler{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-pa",
					Namespace:         "default",
					CreationTimestamp: metav1.NewTime(tt.creationTime),
				},
				Spec: agentsv1alpha1.PoolAutoscalerSpec{
					CronPolicies: tt.cronPolicies,
				},
				Status: agentsv1alpha1.PoolAutoscalerStatus{
					AppliedCronPolicies: appliedCron,
				},
			}
			replicas, reason, _, err := r.computeCronDesiredReplicas(context.Background(), pa, tt.specReplicas, tt.now)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				assert.Equal(t, tt.expectReplicas, replicas)
				assert.Empty(t, reason)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expectReplicas, replicas)
				assert.Contains(t, reason, tt.expectReason)
			}
		})
	}
}
