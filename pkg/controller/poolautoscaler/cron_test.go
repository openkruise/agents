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

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

func TestEvaluateCronPolicies(t *testing.T) {
	utc := "UTC"

	tests := []struct {
		name            string
		policies        []agentsv1alpha1.CronScalingPolicy
		now             time.Time
		existingStatus  []agentsv1alpha1.CronScalingPolicyStatus
		expectedTarget  int32
		expectedReason  string
		expectNoTrigger bool
		expectError     string
	}{
		{
			name: "newly created PA — no retroactive trigger",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "scale-up", Schedule: "0 8 * * *", TargetReplicas: 100, TimeZone: &utc},
			},
			now:             time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC),
			expectNoTrigger: true,
		},
		{
			name: "schedule fires after baseline",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "scale-up", Schedule: "0 8 * * *", TargetReplicas: 100, TimeZone: &utc},
			},
			now: time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			existingStatus: []agentsv1alpha1.CronScalingPolicyStatus{
				{Name: "scale-up", LastScheduleTime: timePtr(2026, 7, 3, 7, 0, 0)},
			},
			expectedTarget: 100,
			expectedReason: "cron policy \"scale-up\" triggered",
		},
		{
			name: "two policies — only the one that fired since last check wins",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "scale-up", Schedule: "0 8 * * *", TargetReplicas: 100, TimeZone: &utc},
				{Name: "scale-down", Schedule: "0 20 * * *", TargetReplicas: 20, TimeZone: &utc},
			},
			now: time.Date(2026, 7, 3, 21, 0, 0, 0, time.UTC),
			existingStatus: []agentsv1alpha1.CronScalingPolicyStatus{
				{Name: "scale-up", LastScheduleTime: timePtr(2026, 7, 3, 8, 0, 0)},
				{Name: "scale-down", LastScheduleTime: timePtr(2026, 7, 2, 20, 0, 0)}, // yesterday
			},
			expectedTarget: 20,
			expectedReason: "cron policy \"scale-down\" triggered",
		},
		{
			name: "no new trigger since last check — keep current",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "scale-up", Schedule: "0 8 * * *", TargetReplicas: 100, TimeZone: &utc},
			},
			now: time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			existingStatus: []agentsv1alpha1.CronScalingPolicyStatus{
				{Name: "scale-up", LastScheduleTime: timePtr(2026, 7, 3, 8, 0, 0)}, // already applied
			},
			expectNoTrigger: true,
		},
		{
			name: "every-minute policy fires on each reconcile",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "frequent", Schedule: "* * * * *", TargetReplicas: 5, TimeZone: &utc},
			},
			now: time.Date(2026, 7, 3, 10, 30, 15, 0, time.UTC),
			existingStatus: []agentsv1alpha1.CronScalingPolicyStatus{
				{Name: "frequent", LastScheduleTime: timePtr(2026, 7, 3, 10, 29, 0)},
			},
			expectedTarget: 5,
			expectedReason: "cron policy \"frequent\" triggered",
		},
		{
			name: "stale baseline on a frequent policy still finds its latest trigger",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "every-minute", Schedule: "* * * * *", TargetReplicas: 50, TimeZone: &utc},
				{Name: "daily", Schedule: "0 8 * * *", TargetReplicas: 100, TimeZone: &utc},
			},
			now: time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			existingStatus: []agentsv1alpha1.CronScalingPolicyStatus{
				{Name: "every-minute", LastScheduleTime: timePtr(2026, 7, 1, 0, 0, 0)}, // e.g. after a controller outage
				{Name: "daily", LastScheduleTime: timePtr(2026, 7, 2, 8, 0, 0)},
			},
			expectedTarget: 50,
			expectedReason: "cron policy \"every-minute\" triggered at 2026-07-03T09:00:00Z",
		},
		{
			name: "stale baseline in a non-UTC timezone still finds the latest trigger",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "every-minute", Schedule: "* * * * *", TargetReplicas: 50, TimeZone: strPtr("Asia/Shanghai")},
				{Name: "morning", Schedule: "0 8 * * *", TargetReplicas: 100, TimeZone: strPtr("Asia/Shanghai")},
			},
			now: time.Date(2026, 7, 3, 1, 0, 0, 0, time.UTC), // Beijing 9am
			existingStatus: []agentsv1alpha1.CronScalingPolicyStatus{
				{Name: "every-minute", LastScheduleTime: timePtr(2026, 7, 1, 0, 0, 0)},
				{Name: "morning", LastScheduleTime: timePtr(2026, 7, 2, 0, 0, 0)},
			},
			expectedTarget: 50,
			expectedReason: "cron policy \"every-minute\" triggered at 2026-07-03T09:00:00+08:00",
		},
		{
			name: "timezone support",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "morning", Schedule: "0 8 * * *", TargetReplicas: 50, TimeZone: strPtr("Asia/Shanghai")},
			},
			now: time.Date(2026, 7, 3, 1, 0, 0, 0, time.UTC), // Beijing 9am
			existingStatus: []agentsv1alpha1.CronScalingPolicyStatus{
				{Name: "morning", LastScheduleTime: timePtr(2026, 7, 2, 0, 0, 0)},
			},
			expectedTarget: 50,
			expectedReason: "cron policy \"morning\" triggered",
		},
		{
			name: "invalid cron expression",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "bad", Schedule: "NOT VALID", TargetReplicas: 10, TimeZone: &utc},
			},
			now:         time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC),
			expectError: "invalid cron expression",
		},
		{
			name: "invalid timezone",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "bad-tz", Schedule: "0 8 * * *", TargetReplicas: 10, TimeZone: strPtr("Invalid/Zone")},
			},
			now:         time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC),
			expectError: "invalid timezone",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target, reason, statuses, err := evaluateCronPolicies(
				context.Background(), tt.policies, tt.now, tt.existingStatus,
			)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}

			require.NoError(t, err)
			assert.Len(t, statuses, len(tt.policies))

			if tt.expectNoTrigger {
				assert.Contains(t, reason, "no cron policy has triggered yet")
				return
			}

			assert.Equal(t, tt.expectedTarget, target)
			assert.Contains(t, reason, tt.expectedReason)
		})
	}
}

func TestFindTriggerSince(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	tests := []struct {
		name     string
		schedule string
		since    time.Time
		now      time.Time
		hasMatch bool
		expected time.Time // when set, the exact trigger expected
	}{
		{
			name:     "trigger within window",
			schedule: "0 8 * * *",
			since:    time.Date(2026, 7, 3, 7, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			hasMatch: true,
		},
		{
			name:     "no trigger — both before schedule",
			schedule: "0 8 * * *",
			since:    time.Date(2026, 7, 3, 6, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 7, 0, 0, 0, time.UTC),
			hasMatch: false,
		},
		{
			name:     "no trigger — since is after the schedule",
			schedule: "0 8 * * *",
			since:    time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC),
			hasMatch: false,
		},
		{
			name:     "trigger exactly at since boundary — not included (since is exclusive)",
			schedule: "0 8 * * *",
			since:    time.Date(2026, 7, 3, 8, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			hasMatch: false,
		},
		{
			name:     "trigger exactly at now — included (now is inclusive)",
			schedule: "0 8 * * *",
			since:    time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 8, 0, 0, 0, time.UTC),
			hasMatch: true,
			expected: time.Date(2026, 7, 3, 8, 0, 0, 0, time.UTC),
		},
		{
			name:     "leap-day schedule with an old baseline — latest leap day",
			schedule: "0 0 29 2 *",
			since:    time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			hasMatch: true,
			expected: time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC),
		},
		{
			name:     "DST fall-back (01:30 occurs twice) — the second, EST, 01:30",
			schedule: "30 1 * * *",
			since:    time.Date(2025, 10, 30, 0, 0, 0, 0, newYork),
			now:      time.Date(2025, 11, 2, 3, 0, 0, 0, newYork),
			hasMatch: true,
			expected: time.Date(2025, 11, 2, 6, 30, 0, 0, time.UTC), // 01:30 EST
		},
		{
			name:     "DST spring-forward (02:30 is skipped) — the next day's 02:30",
			schedule: "30 2 * * *",
			since:    time.Date(2025, 3, 5, 0, 0, 0, 0, newYork),
			now:      time.Date(2025, 3, 10, 3, 0, 0, 0, newYork),
			hasMatch: true,
			expected: time.Date(2025, 3, 10, 6, 30, 0, 0, time.UTC), // 02:30 EDT
		},
		{
			name:     "never-firing schedule (Feb 31) — no unbounded scan",
			schedule: "0 0 31 2 *",
			since:    time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			hasMatch: false,
		},
		{
			name:     "very old baseline with high-frequency schedule — latest trigger",
			schedule: "* * * * *",
			since:    time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 9, 0, 30, 0, time.UTC),
			hasMatch: true,
			expected: time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
		},
		{
			name:     "very old baseline with daily schedule — latest trigger",
			schedule: "0 8 * * *",
			since:    time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			hasMatch: true,
			expected: time.Date(2026, 7, 3, 8, 0, 0, 0, time.UTC),
		},
		{
			name:     "zero-time baseline with high-frequency schedule — latest trigger",
			schedule: "* * * * *",
			since:    time.Time{},
			now:      time.Date(2026, 7, 3, 9, 0, 30, 0, time.UTC),
			hasMatch: true,
			expected: time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
		},
		{
			name:     "never-firing schedule with zero-time baseline — no trigger",
			schedule: "0 0 31 2 *",
			since:    time.Time{},
			now:      time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			hasMatch: false,
		},
		{
			name:     "dense burst far before now — latest trigger of the burst",
			schedule: "* * 1 * *", // every minute on the 1st, 1440 triggers
			since:    time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 20, 9, 0, 0, 0, time.UTC),
			hasMatch: true,
			expected: time.Date(2026, 7, 1, 23, 59, 0, 0, time.UTC),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schedule, err := cronParser.Parse(tt.schedule)
			require.NoError(t, err)
			result := findTriggerSince(context.Background(), schedule, tt.since, tt.now)
			if tt.hasMatch {
				assert.False(t, result.IsZero())
				assert.False(t, result.After(tt.now), "trigger must not be in the future")
				if !tt.expected.IsZero() {
					assert.True(t, tt.expected.Equal(result), "expected %s, got %s", tt.expected, result)
				}
			} else {
				assert.True(t, result.IsZero())
			}
		})
	}

	t.Run("cancelled context stops the scan", func(t *testing.T) {
		schedule, err := cronParser.Parse("* * * * *")
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		result := findTriggerSince(ctx, schedule,
			time.Date(2026, 7, 3, 7, 0, 0, 0, time.UTC),
			time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC))
		assert.True(t, result.IsZero(), "cancelled context must abort before computing triggers")
	})
}

func timePtr(year int, month time.Month, day, hour, min, sec int) *metav1.Time {
	t := metav1.NewTime(time.Date(year, month, day, hour, min, sec, 0, time.UTC))
	return &t
}

func strPtr(s string) *string {
	return &s
}
