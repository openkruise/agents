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

package claim

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaimMetrics_String(t *testing.T) {
	for _, tt := range []struct {
		name         string
		metrics      Metrics
		wantContains []string
	}{
		{
			name: "reports timings",
			metrics: Metrics{
				Retries:       3,
				Total:         5 * time.Second,
				Wait:          time.Second,
				RetryCost:     2 * time.Second,
				PickAndLock:   500 * time.Millisecond,
				WaitReady:     1500 * time.Millisecond,
				InitRuntime:   800 * time.Millisecond,
				CSIMount:      200 * time.Millisecond,
				SecurityToken: 250 * time.Millisecond,
			},
			wantContains: []string{
				"Retries: 3", "Total: 5s", "Wait: 1s", "RetryCost: 2s",
				"PickAndLock: 500ms", "WaitReady: 1.5s", "InitRuntime: 800ms",
				"CSIMount: 200ms", "SecurityToken: 250ms",
			},
		},
		{
			name:         "reports zero values",
			wantContains: []string{"Retries: 0", "Total: 0s", "SecurityToken: 0s"},
		},
		{
			name:         "retains error detail on one line",
			metrics:      Metrics{LastError: errors.New("failed to lock sandbox:\n\nobject was modified\rresourceVersion:\t12345")},
			wantContains: []string{"LastError: failed to lock sandbox:", "object was modified", "resourceVersion: 12345"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.metrics.String()
			assert.Equal(t, -1, strings.IndexAny(got, "\n\r\t"), "expected single-line output: %q", got)
			for _, want := range tt.wantContains {
				assert.Contains(t, got, want)
			}
		})
	}
}

func TestClaimMetrics_RecordPickSandboxFailure(t *testing.T) {
	const key = "default/sbx-1"
	var metrics Metrics
	metrics.RecordPickSandboxFailure(key, nil)
	assert.Empty(t, metrics.PickSandboxFailures, "a nil error should not be recorded")

	lockErr := errors.New("failed to lock\nsandbox")
	metrics.RecordPickSandboxFailure(key, lockErr)
	metrics.RecordPickSandboxFailure(key, lockErr)
	metrics.RecordPickSandboxFailure(key, errors.New("sandbox already\tclaimed"))
	metrics.RecordPickSandboxFailure("", lockErr)

	assert.ElementsMatch(t, []PickSandboxFailure{
		{Key: key, Reason: "failed to lock sandbox", Count: 2},
		{Key: key, Reason: "sandbox already claimed", Count: 1},
		{Reason: "failed to lock sandbox", Count: 1},
	}, metrics.PickSandboxFailures)
}

func TestClaimMetrics_MergePickSandboxFailures(t *testing.T) {
	metrics := &Metrics{
		PickSandboxFailures: []PickSandboxFailure{
			{Key: "default/sbx-1", Reason: "failed to lock sandbox", Count: 2},
		},
	}
	metrics.MergePickSandboxFailures([]PickSandboxFailure{
		{Key: "default/sbx-1", Reason: "failed to lock sandbox", Count: 3},
		{Key: "", Reason: "no available sandboxes", Count: 4},
	})

	assert.ElementsMatch(t, []PickSandboxFailure{
		{Key: "default/sbx-1", Reason: "failed to lock sandbox", Count: 5},
		{Reason: "no available sandboxes", Count: 4},
	}, metrics.PickSandboxFailures)
}

// TestClaimMetricsJSONRoundTrip pins that a metrics snapshot persists and reads
// back. LastError is an error and would marshal as an empty object, which makes
// the whole snapshot unreadable, so it is excluded from JSON; the timings are
// what a snapshot needs, and failures reach callers through the returned error.
func TestClaimMetricsJSONRoundTrip(t *testing.T) {
	original := Metrics{
		Retries:   2,
		WaitReady: time.Second,
		LastError: errors.New("transient conflict"),
	}
	data, err := json.Marshal(original)
	require.NoError(t, err)
	assert.NotContains(t, string(data), `"LastError"`)
	assert.NotContains(t, string(data), "transient conflict")

	var restored Metrics
	require.NoError(t, json.Unmarshal(data, &restored))
	original.LastError = nil
	assert.Equal(t, original, restored)
}
