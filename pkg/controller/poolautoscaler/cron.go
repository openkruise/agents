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
	"fmt"
	"time"

	"github.com/robfig/cron/v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// ReasonNoCronTriggered is the reason returned when no cron policy has triggered.
const ReasonNoCronTriggered = "no cron policy has triggered yet"

// maxCronScanIterations caps the number of schedule evaluations in
// findTriggerSince, preventing an unbounded scan when a very old baseline
// is combined with a high-frequency schedule.
const maxCronScanIterations = 1000

// cronPolicyResult holds the evaluation result of a single cron policy.
type cronPolicyResult struct {
	name           string
	targetReplicas int32
	triggerTime    time.Time
}

// evaluateCronPolicies determines the desired replicas from cron policies.
//
// Unlike the previous implementation which looked back 24 hours and retroactively
// applied past schedules, this version only reacts to NEW triggers — schedules that
// fired AFTER the last recorded execution time. This matches CronJob semantics:
// creating or editing a PoolAutoscaler does not retroactively change replicas.
//
// The baseline for each policy is its lastScheduleTime in status. A policy with no
// recorded time uses one minute before now, so older runs are ignored.
//
// specChanged reports that the spec was edited since existingStatus was written. A
// policy that then has a run more than one minute overdue loses its recorded time
// and is treated as a policy with no record.
func evaluateCronPolicies(
	ctx context.Context,
	policies []agentsv1alpha1.CronScalingPolicy,
	now time.Time,
	existingStatus []agentsv1alpha1.CronScalingPolicyStatus,
	specChanged bool,
) (int32, string, []agentsv1alpha1.CronScalingPolicyStatus, error) {
	if len(policies) == 0 {
		return 0, "", nil, fmt.Errorf("no cron policies configured")
	}

	var mostRecent *cronPolicyResult
	appliedStatuses := make([]agentsv1alpha1.CronScalingPolicyStatus, 0, len(policies))

	for i := range policies {
		policy := &policies[i]

		loc := time.Local
		if policy.TimeZone != nil && *policy.TimeZone != "" {
			var err error
			loc, err = time.LoadLocation(*policy.TimeZone)
			if err != nil {
				return 0, "", nil, fmt.Errorf("invalid timezone %q in policy %q: %w", *policy.TimeZone, policy.Name, err)
			}
		}

		schedule, err := cronParser.Parse(policy.Schedule)
		if err != nil {
			return 0, "", nil, fmt.Errorf("invalid cron expression %q in policy %q: %w", policy.Schedule, policy.Name, err)
		}

		// Determine the baseline: only triggers AFTER this time are considered new.
		// For existing policies, use lastScheduleTime as baseline, except after a
		// spec edit that leaves a run overdue (see below).
		// For newly added policies (no status record), use 'now - 1 minute' as baseline.
		// Cron has minute-level granularity, so subtracting 1 minute ensures the
		// current minute's trigger is captured on the first reconcile, while still
		// preventing retroactive triggers from hours/days ago.
		// NOTE: the synthetic 'now - 1 minute' baseline is only used as the starting
		// point for findTriggerSince below — it is never written to status. Only real
		// trigger times (or the previously recorded lastScheduleTime) end up in
		// status.LastScheduleTime.
		lastScheduleTime := findExistingScheduleTime(policy.Name, existingStatus)
		baseline := now.Add(-time.Minute)
		if lastScheduleTime != nil {
			// After an edit, an overdue run may come from the new schedule or time
			// zone. Status does not record which schedule lastScheduleTime belongs
			// to, so any spec edit also discards a run that was really missed. That
			// is better than scaling the pool for a run that was never scheduled.
			// Drop the record instead of only skipping the run: later reconciles no
			// longer see the edit and would apply it.
			next := schedule.Next(lastScheduleTime.In(loc))
			if specChanged && !next.IsZero() && !next.After(baseline) {
				lastScheduleTime = nil
			} else {
				baseline = lastScheduleTime.Time
			}
		}

		nowInTZ := now.In(loc)
		lastTriggerTime := findTriggerSince(ctx, schedule, baseline.In(loc), nowInTZ)

		status := agentsv1alpha1.CronScalingPolicyStatus{Name: policy.Name}
		if !lastTriggerTime.IsZero() {
			t := metav1.NewTime(lastTriggerTime)
			status.LastScheduleTime = &t
		} else {
			// No new trigger: keep only the previously recorded schedule time.
			status.LastScheduleTime = lastScheduleTime
		}
		appliedStatuses = append(appliedStatuses, status)

		if lastTriggerTime.IsZero() {
			continue
		}

		if mostRecent == nil || lastTriggerTime.After(mostRecent.triggerTime) {
			mostRecent = &cronPolicyResult{
				name:           policy.Name,
				targetReplicas: policy.TargetReplicas,
				triggerTime:    lastTriggerTime,
			}
		}
	}

	if mostRecent == nil {
		return 0, ReasonNoCronTriggered, appliedStatuses, nil
	}

	reason := fmt.Sprintf("cron policy %q triggered at %s", mostRecent.name, mostRecent.triggerTime.Format(time.RFC3339))
	return mostRecent.targetReplicas, reason, appliedStatuses, nil
}

// findTriggerSince finds the most recent time the schedule fired in the window (since, now].
// Returns zero time if no trigger occurred in that window.
//
// Defensive limits:
//   - A zero 'next' from the schedule means it can never fire (e.g. Feb 31) — stop.
//   - The scan is capped at maxCronScanIterations; when the cap is hit, the most
//     recent trigger found so far is returned (still a valid trigger in the window).
//   - The context is checked each iteration so cancellation exits promptly.
func findTriggerSince(ctx context.Context, schedule cron.Schedule, since, now time.Time) time.Time {
	var lastTrigger time.Time
	candidate := since
	for i := 0; i < maxCronScanIterations; i++ {
		select {
		case <-ctx.Done():
			return lastTrigger
		default:
		}
		next := schedule.Next(candidate)
		if next.IsZero() || next.After(now) {
			break
		}
		lastTrigger = next
		candidate = next
	}
	return lastTrigger
}

// findExistingScheduleTime looks up a policy's last schedule time from existing status.
func findExistingScheduleTime(name string, existing []agentsv1alpha1.CronScalingPolicyStatus) *metav1.Time {
	for i := range existing {
		if existing[i].Name == name {
			return existing[i].LastScheduleTime
		}
	}
	return nil
}
