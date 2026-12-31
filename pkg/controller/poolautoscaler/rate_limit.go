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
	"cmp"
	"time"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

const (
	reasonScaleUpRateLimited   = "ScaleUpRateLimited"
	reasonScaleDownRateLimited = "ScaleDownRateLimited"
	reasonScalingDisabled      = "ScalingDisabled"
)

// scaleEvent records a successful replica change at the time of its acknowledgement.
type scaleEvent struct {
	at            time.Time
	before, after int32
}

// limitChange applies a validated, nonempty set of active rules. Events
// are ordered by acknowledgement time, with ties in write order.
func limitChange(now time.Time, current, bounded int32, rules *agentsv1alpha1.CapacityScalingRules, events []scaleEvent) int32 {
	sign := int64(cmp.Compare(bounded, current))
	selectMin := rules.SelectPolicy != nil && *rules.SelectPolicy == agentsv1alpha1.MinChangePolicySelect
	allowed := remainingChange(now, current, sign, rules.Policies[0], events)
	for _, policy := range rules.Policies[1:] {
		room := remainingChange(now, current, sign, policy, events)
		if selectMin {
			allowed = min(allowed, room)
		} else {
			allowed = max(allowed, room)
		}
	}
	if allowed >= sign*(int64(bounded)-int64(current)) {
		return bounded
	}
	target := int64(current) + sign*allowed
	return int32(target) // #nosec G115 -- the allowance check bounds target between two int32 inputs.
}

func remainingChange(now time.Time, current int32, sign int64, policy agentsv1alpha1.CapacityScalingPolicy, events []scaleEvent) int64 {
	percentQuota := func(base int32) int64 {
		if base == 0 && sign > 0 {
			return 1
		}
		return (int64(base)*int64(policy.Value) + 99) / 100
	}

	// A new write may eventually be the only one left in the window.
	percent := policy.Type == agentsv1alpha1.PercentScalingPolicy
	room := int64(policy.Value)
	if percent {
		room = percentQuota(current)
	}
	cutoff := now.Add(-time.Duration(policy.PeriodSeconds) * time.Second)
	var used int64
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if !e.at.After(cutoff) {
			break
		}
		if e.at.After(now) {
			continue
		}
		used += max(0, sign*(int64(e.after)-int64(e.before)))

		// As older writes expire, each remaining suffix can have a different
		// percentage base. Writes at the same instant always expire together.
		if percent && (i == 0 || !events[i-1].at.Equal(e.at)) {
			room = min(room, percentQuota(e.before)-used)
		}
	}
	if !percent {
		room -= used
	}
	return max(0, room)
}
