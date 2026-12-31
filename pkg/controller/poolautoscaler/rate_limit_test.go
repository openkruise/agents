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
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

func TestRateLimitChange(t *testing.T) {
	const up, down = "ScaleUpRateLimited", "ScaleDownRateLimited"
	at := func(second int64) time.Time { return time.Unix(second, 0) }
	now := at(300)
	rules := func(selection agentsv1alpha1.ScalingPolicySelect, policies ...agentsv1alpha1.CapacityScalingPolicy) *agentsv1alpha1.CapacityScalingRules {
		r := &agentsv1alpha1.CapacityScalingRules{Policies: policies}
		if selection != "" {
			r.SelectPolicy = &selection
		}
		return r
	}
	fixed := agentsv1alpha1.CapacityScalingPolicy{Type: agentsv1alpha1.ReplicasScalingPolicy, Value: 50, PeriodSeconds: 300}
	percent := func(value int32) agentsv1alpha1.CapacityScalingPolicy {
		return agentsv1alpha1.CapacityScalingPolicy{Type: agentsv1alpha1.PercentScalingPolicy, Value: value, PeriodSeconds: 300}
	}
	short := agentsv1alpha1.CapacityScalingPolicy{Type: agentsv1alpha1.ReplicasScalingPolicy, Value: 20, PeriodSeconds: 120}
	history := []scaleEvent{{at(120), 100, 50}, {at(180), 50, 60}, {at(240), 60, 55}}

	tests := []struct {
		name             string
		current, bounded int32
		rules            *agentsv1alpha1.CapacityScalingRules
		events           []scaleEvent
		want             int32
		reason, errField string
	}{
		{"no rules", 500, 20, nil, nil, 20, "", ""},
		{"no policies", 20, 500, rules("Min"), nil, 500, "", ""},
		{"unchanged", 20, 20, rules("Disabled"), nil, 20, "", ""},
		{"disabled", 500, 20, rules("Disabled"), nil, 500, "ScalingDisabled", ""},
		{"disabled with policies", 20, 500, rules("Disabled", fixed), nil, 20, "ScalingDisabled", ""},
		{"implicit max", 500, 20, rules("", fixed, percent(20)), nil, 400, down, ""},
		{"minimum", 500, 20, rules("Min", fixed, percent(20)), nil, 450, down, ""},
		{"exact allowance", 470, 450, rules("", fixed), []scaleEvent{{at(240), 500, 470}}, 450, "", ""},
		{"no refund", 490, 20, rules("", fixed), []scaleEvent{{at(180), 500, 470}, {at(240), 470, 490}}, 470, down, ""},
		{"overdrawn", 465, 20, rules("", fixed), []scaleEvent{{at(180), 500, 425}, {at(240), 425, 465}}, 465, down, ""},
		{"one ns before expiry", 450, 20, rules("", fixed), []scaleEvent{{at(0).Add(time.Nanosecond), 500, 450}}, 450, down, ""},
		{"at expiry", 450, 20, rules("", fixed), []scaleEvent{{at(0), 500, 450}}, 400, down, ""},
		{"future ignored", 450, 20, rules("", fixed), []scaleEvent{{now.Add(time.Nanosecond), 450, 400}}, 400, down, ""},
		{"zero seed", 0, 20, rules("", percent(20)), nil, 1, up, ""},
		{"seed already spent", 1, 20, rules("", percent(20)), []scaleEvent{{at(240), 0, 1}}, 1, up, ""},
		{"round up", 3, 0, rules("", percent(20)), nil, 2, down, ""},
		{"large product", 2_000_000_000, 0, rules("", percent(80)), nil, 400_000_000, down, ""},
		{"large quota", 2_000_000_000, math.MaxInt32, rules("", percent(math.MaxInt32)), nil, math.MaxInt32, "", ""},
		{"external change", 300, 20, rules("", percent(20)), []scaleEvent{{at(180), 100, 80}}, 300, down, ""},
		{"after down expires", 50, 100, rules("", percent(50)), history[:1], 75, up, ""},
		{"interior suffix min", 55, 120, rules("Min", percent(50), short), history, 70, up, ""},
		{"interior suffix max", 55, 120, rules("Max", percent(50), short), history, 75, up, ""},
		{"simultaneous writes", 70, 130, rules("", percent(50)), []scaleEvent{{now, 100, 50}, {now, 50, 70}}, 100, up, ""},
		{"simultaneous expiry", 70, 130, rules("", percent(50)), []scaleEvent{{at(0), 100, 50}, {at(0), 50, 70}}, 105, up, ""},
		{"invalid without policies", 500, 20, rules("Unknown"), nil, 500, "", "spec.capacityPolicy.scaleDown.selectPolicy"},
		{"invalid while disabled", 20, 500, rules("Disabled", fixed, percent(0)), nil, 20, "", "spec.capacityPolicy.scaleUp.policies[1].value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original, events := tt.rules.DeepCopy(), slices.Clone(tt.events)
			policy := &agentsv1alpha1.CapacityPolicy{}
			if tt.bounded > tt.current {
				policy.ScaleUp = tt.rules
			} else {
				policy.ScaleDown = tt.rules
			}
			pa := newPoolAutoscaler("pa", "ns", "pool", math.MaxInt32, policy)
			m := &capacityMonitor{scaleEvents: tt.events}
			got, reason, err := (&Reconciler{}).applyRateLimit(pa, m, tt.current, tt.bounded, now)
			if tt.errField != "" {
				require.ErrorContains(t, err, tt.errField)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.reason, reason)
			require.Equal(t, original, tt.rules)
			require.Equal(t, events, tt.events)
		})
	}
}

// Check each possible target against per-second replica counts. After the
// proposed write the count stays constant until the write leaves the window.
func replayAllows(levels []int32, target, sign int32, policy agentsv1alpha1.CapacityScalingPolicy) bool {
	now, period := len(levels), int(policy.PeriodSeconds)
	for end := now; end < now+period; end++ {
		start := max(0, end-period)
		quota := policy.Value
		if policy.Type == agentsv1alpha1.PercentScalingPolicy {
			quota = int32(math.Ceil(float64(levels[start]) * float64(policy.Value) / 100))
			if sign > 0 && levels[start] == 0 {
				quota = 1
			}
		}
		used := sign * (target - levels[now-1])
		for second := start + 1; second < now; second++ {
			used += max(0, sign*(levels[second]-levels[second-1]))
		}
		if used > quota {
			return false
		}
	}
	return true
}

func TestRateLimitRollingWindows(t *testing.T) {
	rng := rand.New(rand.NewPCG(975, 1))
	for trial := range 2500 {
		percent := agentsv1alpha1.CapacityScalingPolicy{
			Type:          agentsv1alpha1.PercentScalingPolicy,
			Value:         []int32{20, 33, 50, 100, 150}[rng.IntN(5)],
			PeriodSeconds: 2 + rng.Int32N(8),
		}
		fixed := agentsv1alpha1.CapacityScalingPolicy{
			Type:          agentsv1alpha1.ReplicasScalingPolicy,
			Value:         1 + rng.Int32N(5),
			PeriodSeconds: 2 + rng.Int32N(8),
		}
		rules := &agentsv1alpha1.CapacityScalingRules{Policies: []agentsv1alpha1.CapacityScalingPolicy{percent, fixed}}
		required := 1
		switch trial % 5 {
		case 0:
			rules.Policies = rules.Policies[:1]
		case 1:
			rules.Policies = rules.Policies[1:]
		case 2, 3:
			required = len(rules.Policies)
			rules.SelectPolicy = ptr.To(agentsv1alpha1.MinChangePolicySelect)
		case 4:
			rules.SelectPolicy = ptr.To(agentsv1alpha1.MaxChangePolicySelect)
		}

		// Alternate policy order without changing which rules must pass.
		if trial%2 == 0 {
			slices.Reverse(rules.Policies)
		}
		levels := []int32{rng.Int32N(13)}
		var events []scaleEvent
		for range 6 {
			current := levels[len(levels)-1]
			for range rng.IntN(3) {
				levels = append(levels, current)
			}
			now := time.Unix(int64(len(levels)), 0)
			bounded := (current + 1 + rng.Int32N(12)) % 13
			sign := int32(1)
			if bounded < current {
				sign = -1
			}
			want := bounded
			for ; want != current; want -= sign {
				permitted := 0
				for _, policy := range rules.Policies {
					if replayAllows(levels, want, sign, policy) {
						permitted++
					}
				}
				if permitted >= required {
					break
				}
			}
			got := limitChange(now, current, bounded, rules, events)
			if got != want {
				t.Fatalf("trial %d, levels %v, requested %d, policies %v: got %d, want %d",
					trial, levels, bounded, rules.Policies, got, want)
			}
			if got != current {
				events = append(events, scaleEvent{now, current, got})
			}
			levels = append(levels, got)
		}
	}
}
