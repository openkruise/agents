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

func TestCronResumeBeforeFirstRun(t *testing.T) {
	utc := "UTC"
	policies := []agentsv1alpha1.CronScalingPolicy{
		{Name: "hourly", Schedule: "0 * * * *", TargetReplicas: 10, TimeZone: &utc},
		{Name: "daily", Schedule: "0 8 * * *", TargetReplicas: 20, TimeZone: &utc},
	}
	var statuses []agentsv1alpha1.CronScalingPolicyStatus
	check := func(now time.Time, resuming bool, want int32) {
		t.Helper()
		target, _, updated, err := evaluateCronPolicies(t.Context(), policies, now, statuses, resuming)
		require.NoError(t, err)
		require.Equal(t, want, target)
		require.Len(t, updated, 2)
		statuses = updated
	}

	// Neither policy has ever fired. A second pause spans the 01:00 run.
	start := time.Date(2026, 7, 3, 0, 10, 0, 0, time.UTC)
	check(start, true, 0)
	resume := start.Add(time.Hour)
	check(resume, true, 0)
	check(resume.Add(time.Minute), false, 0)
	for _, status := range statuses {
		assert.Nil(t, status.LastScheduleTime)
		require.NotNil(t, status.ResumeTime)
		assert.True(t, status.ResumeTime.Time.Equal(resume))
	}

	// At 02:01 only the hourly policy has fired since the last resume.
	check(resume.Add(51*time.Minute), false, 10)
	require.NotNil(t, statuses[0].LastScheduleTime)
	assert.True(t, statuses[0].LastScheduleTime.Time.Equal(resume.Add(50*time.Minute)))
	assert.Nil(t, statuses[0].ResumeTime)
	assert.Nil(t, statuses[1].LastScheduleTime)
	require.NotNil(t, statuses[1].ResumeTime)
	assert.True(t, statuses[1].ResumeTime.Time.Equal(resume))
}

func TestEvaluateCronPolicies(t *testing.T) {
	utc := "UTC"

	tests := []struct {
		name            string
		policies        []agentsv1alpha1.CronScalingPolicy
		now             time.Time
		existingStatus  []agentsv1alpha1.CronScalingPolicyStatus
		resuming        bool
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
			name: "resume skips earlier runs but applies the run due this minute",
			policies: []agentsv1alpha1.CronScalingPolicy{
				{Name: "hourly", Schedule: "0 * * * *", TargetReplicas: 10, TimeZone: &utc},
			},
			now: time.Date(2026, 7, 3, 10, 0, 30, 0, time.UTC),
			existingStatus: []agentsv1alpha1.CronScalingPolicyStatus{
				{Name: "hourly", LastScheduleTime: timePtr(2026, 7, 3, 8, 0, 0)},
			},
			resuming:       true,
			expectedTarget: 10,
			expectedReason: "cron policy \"hourly\" triggered at 2026-07-03T10:00:00Z",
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
				context.Background(), tt.policies, tt.now, tt.existingStatus, tt.resuming,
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
	tests := []struct {
		name     string
		schedule string
		since    time.Time
		now      time.Time
		hasMatch bool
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
			name:     "never-firing schedule (Feb 31) — no unbounded scan",
			schedule: "0 0 31 2 *",
			since:    time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			hasMatch: false,
		},
		{
			name:     "very old baseline with high-frequency schedule — iteration cap",
			schedule: "* * * * *",
			since:    time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
			now:      time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC),
			hasMatch: true, // scan stops at the cap and returns the last computed trigger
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
