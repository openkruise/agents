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

package policy

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

func TestReadRuntimeTimeoutPolicyNotSet(t *testing.T) {
	for _, metadata := range []*metav1.ObjectMeta{nil, {}} {
		action, runFor, err := ReadRuntimeTimeoutPolicy(metadata)
		assert.ErrorIs(t, err, ErrRuntimeTimeoutPolicyNotSet)
		assert.Empty(t, action)
		assert.Zero(t, runFor)
	}
}

func TestReadRuntimeTimeoutPolicyInvalid(t *testing.T) {
	for _, tt := range []struct {
		value   string
		wantErr string
	}{
		{"", "expected none or <action>:<duration>"},
		{"stop:30s", "expected kill or pause"},
		{"pause:300", "invalid duration"},
		{"pause:1.5s", "must be a positive whole number of seconds"},
		{"pause:0s", "must be a positive whole number of seconds"},
		{"kill:-1s", "must be a positive whole number of seconds"},
	} {
		t.Run(tt.value, func(t *testing.T) {
			metadata := &metav1.ObjectMeta{Annotations: map[string]string{v1alpha1.AnnotationRuntimeTimeoutPolicy: tt.value}}
			_, _, err := ReadRuntimeTimeoutPolicy(metadata)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestApplyPauseIntent(t *testing.T) {
	pauseTime := metav1.NewTime(time.Now())
	shutdown := metav1.NewTime(time.Now().Add(time.Hour))
	for _, tt := range []struct {
		name          string
		policy        string
		retention     string
		wantApplied   bool
		wantPauseTime *metav1.Time
		wantShutdown  *metav1.Time
		wantRetention string
		wantStale     bool
	}{
		{
			name: "pause keeps the independent shutdown", policy: "pause:5m0s", retention: "1h",
			wantApplied: true, wantShutdown: &shutdown, wantRetention: "1h",
		},
		{
			name: "kill retires the running shutdown", policy: "kill:5m0s", retention: "1h",
			wantApplied: true, wantRetention: "1h",
		},
		{
			name: "unconfigured retention defaults to forever", policy: "pause:5m0s",
			wantApplied: true, wantShutdown: &shutdown, wantRetention: timeout.ReservePausedSandboxDurationForeverValue,
		},
		{
			name: "none keeps the running shutdown", policy: v1alpha1.RuntimeTimeoutActionNone,
			wantApplied: true, wantShutdown: &shutdown,
		},
		{
			name:          "legacy delivery keeps every timer",
			wantPauseTime: &pauseTime, wantShutdown: &shutdown, wantStale: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			box := &v1alpha1.Sandbox{Spec: v1alpha1.SandboxSpec{PauseTime: &pauseTime, ShutdownTime: &shutdown}}
			box.Annotations = map[string]string{v1alpha1.AnnotationPauseExpiresAt: "2026-01-01T00:00:00Z"}
			if tt.policy != "" {
				box.Annotations[v1alpha1.AnnotationRuntimeTimeoutPolicy] = tt.policy
			}
			if tt.retention != "" {
				box.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration] = tt.retention
			}

			assert.Equal(t, tt.wantApplied, ApplyPauseIntent(box))
			assert.Equal(t, tt.wantPauseTime, box.Spec.PauseTime)
			assert.Equal(t, tt.wantShutdown, box.Spec.ShutdownTime)
			assert.Equal(t, tt.wantRetention, box.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration])
			_, stale := box.Annotations[v1alpha1.AnnotationPauseExpiresAt]
			assert.Equal(t, tt.wantStale, stale)
		})
	}
}

func TestCompletedPauseClock(t *testing.T) {
	start := time.Now().UTC().Truncate(time.Second)
	box := &v1alpha1.Sandbox{}
	box.Spec.Paused = true
	box.Status.Phase = v1alpha1.SandboxPaused
	box.Status.Conditions = []metav1.Condition{{Type: string(v1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(start)}}
	box.Annotations = map[string]string{v1alpha1.AnnotationRuntimeTimeoutPolicy: "pause:1m0s", v1alpha1.AnnotationReservePausedSandboxDuration: "1h0.5s"}
	deadline, reason, err := DeletionDeadline(box)
	require.NoError(t, err)
	assert.Equal(t, "PausedRetentionExpired", reason)
	assert.Equal(t, start.Add(time.Hour+500*time.Millisecond), deadline)
	renewed := start.Add(50*time.Minute + 42*time.Millisecond)
	box.Annotations[v1alpha1.AnnotationPauseExpiresAt] = renewed.Format(time.RFC3339Nano)
	deadline, err = PauseDeadline(box)
	require.NoError(t, err)
	assert.Equal(t, renewed, deadline)
	box.Annotations[v1alpha1.AnnotationPauseExpiresAt] = "invalid"
	_, err = PauseDeadline(box)
	assert.Error(t, err)
	box.Annotations[v1alpha1.AnnotationPauseExpiresAt] = renewed.Format(time.RFC3339Nano)
	box.Spec.Paused = false
	deadline, _, err = DeletionDeadline(box)
	require.NoError(t, err)
	assert.True(t, deadline.IsZero())
	box.Spec.Paused = true
	absolute := metav1.NewTime(start.Add(3 * time.Hour))
	box.Spec.ShutdownTime = &absolute
	delete(box.Annotations, v1alpha1.AnnotationRuntimeTimeoutPolicy)
	deadline, reason, err = DeletionDeadline(box)
	require.NoError(t, err)
	assert.Equal(t, "ShutdownTimeReached", reason)
	assert.Equal(t, absolute.Time, deadline)

	// Invalid managed data must not expire the object through its pause clock,
	// while the independent shutdown deadline still applies.
	box.Annotations[v1alpha1.AnnotationRuntimeTimeoutPolicy] = "pause:1m0s"
	box.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration] = "bad"
	deadline, reason, err = DeletionDeadline(box)
	require.Error(t, err)
	assert.Equal(t, "ShutdownTimeReached", reason)
	assert.Equal(t, absolute.Time, deadline)
}

func TestPauseDeadlineRuntimePolicy(t *testing.T) {
	completed := time.Now().UTC().Truncate(time.Second)
	for _, tt := range []struct {
		name     string
		runtime  string
		shutdown time.Time
		want     time.Time
		wantErr  bool
	}{
		{name: "legacy layout without policy"},
		{name: "legacy layout bounded by shutdown", shutdown: completed.Add(2 * time.Hour), want: completed.Add(2 * time.Hour)},
		{name: "policy none", runtime: v1alpha1.RuntimeTimeoutActionNone},
		{name: "invalid policy", runtime: "stop:30s", shutdown: completed.Add(2 * time.Hour), wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			box := &v1alpha1.Sandbox{}
			box.Spec.Paused = true
			box.Status.Phase = v1alpha1.SandboxPaused
			box.Status.Conditions = []metav1.Condition{{
				Type:               string(v1alpha1.SandboxConditionPaused),
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.NewTime(completed),
			}}
			box.Annotations = map[string]string{v1alpha1.AnnotationReservePausedSandboxDuration: "1h"}
			if tt.runtime != "" {
				box.Annotations[v1alpha1.AnnotationRuntimeTimeoutPolicy] = tt.runtime
			}
			if !tt.shutdown.IsZero() {
				box.Spec.ShutdownTime = &metav1.Time{Time: tt.shutdown}
			}
			deadline, err := PauseDeadline(box)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.want, deadline)
		})
	}
}
