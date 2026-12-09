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

package infra

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
)

// TestClaimMetrics_String tests the String() method of ClaimMetrics
func TestClaimMetrics_String(t *testing.T) {
	tests := []struct {
		name            string
		metrics         ClaimMetrics
		wantContains    []string
		shouldNotHave   []string
		checkSingleLine bool
	}{
		{
			name: "normal metrics without error",
			metrics: ClaimMetrics{
				Retries:     3,
				Total:       5 * time.Second,
				Wait:        1 * time.Second,
				RetryCost:   2 * time.Second,
				PickAndLock: 500 * time.Millisecond,
				WaitReady:   1500 * time.Millisecond,
				InitRuntime: 800 * time.Millisecond,
				CSIMount:    200 * time.Millisecond,
				LastError:   nil,
			},
			wantContains: []string{
				"Retries: 3",
				"Total: 5s",
				"Wait: 1s",
				"RetryCost: 2s",
				"PickAndLock: 500ms",
				"WaitReady: 1.5s",
				"InitRuntime: 800ms",
				"CSIMount: 200ms",
			},
			checkSingleLine: true,
		},
		{
			name: "metrics with simple error",
			metrics: ClaimMetrics{
				Retries:   2,
				Total:     3 * time.Second,
				LastError: errors.New("simple error message"),
			},
			wantContains: []string{
				"Retries: 2",
				"Total: 3s",
				"LastError: simple error message",
			},
			checkSingleLine: true,
		},
		{
			name: "metrics with error containing newline",
			metrics: ClaimMetrics{
				Retries:   1,
				Total:     2 * time.Second,
				LastError: errors.New("error with\nnewline"),
			},
			wantContains: []string{
				"Retries: 1",
				"LastError: error with newline",
			},
			shouldNotHave: []string{
				"\n",
			},
			checkSingleLine: true,
		},
		{
			name: "metrics with error containing multiple newlines",
			metrics: ClaimMetrics{
				Retries:   2,
				Total:     4 * time.Second,
				LastError: errors.New("line1\nline2\nline3\nline4"),
			},
			wantContains: []string{
				"Retries: 2",
				"LastError: line1 line2 line3 line4",
			},
			shouldNotHave: []string{
				"\n",
			},
			checkSingleLine: true,
		},
		{
			name: "metrics with error containing carriage return",
			metrics: ClaimMetrics{
				Retries:   1,
				Total:     1 * time.Second,
				LastError: errors.New("error with\rcarriage return"),
			},
			wantContains: []string{
				"LastError: error with carriage return",
			},
			shouldNotHave: []string{
				"\r",
			},
			checkSingleLine: true,
		},
		{
			name: "metrics with error containing tab",
			metrics: ClaimMetrics{
				Retries:   1,
				Total:     1 * time.Second,
				LastError: errors.New("error with\ttab"),
			},
			wantContains: []string{
				"LastError: error with tab",
			},
			shouldNotHave: []string{
				"\t",
			},
			checkSingleLine: true,
		},
		{
			name: "metrics with error containing mixed control characters",
			metrics: ClaimMetrics{
				Retries:   3,
				Total:     5 * time.Second,
				LastError: errors.New("error\nwith\rmixed\tcontrol\ncharacters"),
			},
			wantContains: []string{
				"Retries: 3",
				"LastError: error with mixed control characters",
			},
			shouldNotHave: []string{
				"\n",
				"\r",
				"\t",
			},
			checkSingleLine: true,
		},
		{
			name: "metrics with error containing consecutive newlines",
			metrics: ClaimMetrics{
				Retries:   1,
				Total:     2 * time.Second,
				LastError: errors.New("error\n\n\nwith\n\nconsecutive\nnewlines"),
			},
			wantContains: []string{
				"LastError: error   with  consecutive newlines",
			},
			shouldNotHave: []string{
				"\n",
			},
			checkSingleLine: true,
		},
		{
			name: "zero values",
			metrics: ClaimMetrics{
				Retries:     0,
				Total:       0,
				Wait:        0,
				RetryCost:   0,
				PickAndLock: 0,
				WaitReady:   0,
				InitRuntime: 0,
				CSIMount:    0,
				LastError:   nil,
			},
			wantContains: []string{
				"Retries: 0",
				"Total: 0s",
			},
			checkSingleLine: true,
		},
		{
			name: "empty error message",
			metrics: ClaimMetrics{
				Retries:   1,
				Total:     1 * time.Second,
				LastError: errors.New(""),
			},
			wantContains:    []string{"Retries: 1"},
			checkSingleLine: true,
		},
		{
			name: "very long multiline error stays single-line",
			metrics: ClaimMetrics{
				Retries:   10,
				Total:     30 * time.Second,
				LastError: errors.New(strings.Repeat("error\nmessage\n", 100)),
			},
			wantContains:    []string{"error message"},
			checkSingleLine: true,
		},
		{
			name:            "zero security token duration",
			metrics:         ClaimMetrics{},
			wantContains:    []string{"SecurityToken: 0s"},
			checkSingleLine: true,
		},
		{
			name: "non-zero security token duration",
			metrics: ClaimMetrics{
				SecurityToken: 250 * time.Millisecond,
			},
			wantContains:    []string{"SecurityToken: 250ms"},
			checkSingleLine: true,
		},
		{
			name: "realistic scenario with multiline k8s error",
			metrics: ClaimMetrics{
				Retries:     5,
				Total:       15 * time.Second,
				Wait:        2 * time.Second,
				RetryCost:   10 * time.Second,
				PickAndLock: 3 * time.Second,
				LastError:   errors.New("failed to lock sandbox: Operation cannot be fulfilled on sandboxes.agents.kruise.io \"sbx-test\":\nthe object has been modified; please apply your changes to the latest version and try again\nresourceVersion: 12345"),
			},
			wantContains: []string{
				"Retries: 5",
				"Total: 15s",
				"failed to lock sandbox",
				"the object has been modified",
				"resourceVersion: 12345",
			},
			shouldNotHave: []string{
				"\n",
			},
			checkSingleLine: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.metrics.String()

			// Check if output is single-line
			if tt.checkSingleLine {
				if strings.Contains(got, "\n") {
					t.Errorf("ClaimMetrics.String() output contains newline, should be single-line.\nGot: %s", got)
				}
				if strings.Contains(got, "\r") {
					t.Errorf("ClaimMetrics.String() output contains carriage return, should be single-line.\nGot: %s", got)
				}
				if strings.Contains(got, "\t") {
					t.Errorf("ClaimMetrics.String() output contains tab, should be single-line.\nGot: %s", got)
				}
			}

			// Check if output contains expected strings
			for _, want := range tt.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("ClaimMetrics.String() output missing expected substring.\nWant substring: %s\nGot: %s", want, got)
				}
			}

			// Check if output does not contain unwanted strings
			for _, unwanted := range tt.shouldNotHave {
				if strings.Contains(got, unwanted) {
					t.Errorf("ClaimMetrics.String() output contains unwanted substring.\nUnwanted: %q\nGot: %s", unwanted, got)
				}
			}

			// Verify the output starts with expected prefix
			if !strings.HasPrefix(got, "ClaimMetrics{") {
				t.Errorf("ClaimMetrics.String() output should start with 'ClaimMetrics{'\nGot: %s", got)
			}

			// Verify the output ends with expected suffix
			if !strings.HasSuffix(got, "}") {
				t.Errorf("ClaimMetrics.String() output should end with '}'\nGot: %s", got)
			}
		})
	}
}

func TestClaimMetrics_RecordPickSandboxFailure(t *testing.T) {
	tests := []struct {
		name     string
		record   func(metrics *ClaimMetrics)
		expected []PickSandboxFailure
	}{
		{
			name: "records new failure with count one",
			record: func(metrics *ClaimMetrics) {
				metrics.RecordPickSandboxFailure("default/sbx-1", errors.New("failed to lock sandbox"))
			},
			expected: []PickSandboxFailure{
				{Key: "default/sbx-1", Reason: "failed to lock sandbox", Count: 1},
			},
		},
		{
			name: "aggregates same key and reason",
			record: func(metrics *ClaimMetrics) {
				metrics.RecordPickSandboxFailure("default/sbx-1", errors.New("failed to lock sandbox"))
				metrics.RecordPickSandboxFailure("default/sbx-1", errors.New("failed to lock sandbox"))
			},
			expected: []PickSandboxFailure{
				{Key: "default/sbx-1", Reason: "failed to lock sandbox", Count: 2},
			},
		},
		{
			name: "keeps different reasons separate and sanitizes control characters",
			record: func(metrics *ClaimMetrics) {
				metrics.RecordPickSandboxFailure("", errors.New("no available\nsandboxes"))
				metrics.RecordPickSandboxFailure("", errors.New("all candidates\tpicked"))
			},
			expected: []PickSandboxFailure{
				{Key: "", Reason: "no available sandboxes", Count: 1},
				{Key: "", Reason: "all candidates picked", Count: 1},
			},
		},
		{
			name: "ignores nil error",
			record: func(metrics *ClaimMetrics) {
				metrics.RecordPickSandboxFailure("default/sbx-1", nil)
			},
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metrics := &ClaimMetrics{}
			tt.record(metrics)
			if len(metrics.PickSandboxFailures) != len(tt.expected) {
				t.Fatalf("expected %d failures, got %d: %#v", len(tt.expected), len(metrics.PickSandboxFailures), metrics.PickSandboxFailures)
			}
			for i := range tt.expected {
				if metrics.PickSandboxFailures[i] != tt.expected[i] {
					t.Fatalf("failure[%d] = %#v, want %#v", i, metrics.PickSandboxFailures[i], tt.expected[i])
				}
			}
		})
	}
}

func TestClaimMetrics_MergePickSandboxFailures(t *testing.T) {
	metrics := &ClaimMetrics{
		PickSandboxFailures: []PickSandboxFailure{
			{Key: "default/sbx-1", Reason: "failed to lock sandbox", Count: 2},
		},
	}
	metrics.MergePickSandboxFailures([]PickSandboxFailure{
		{Key: "default/sbx-1", Reason: "failed to lock sandbox", Count: 3},
		{Key: "", Reason: "no available sandboxes", Count: 4},
	})

	expected := []PickSandboxFailure{
		{Key: "default/sbx-1", Reason: "failed to lock sandbox", Count: 5},
		{Key: "", Reason: "no available sandboxes", Count: 4},
	}
	if len(metrics.PickSandboxFailures) != len(expected) {
		t.Fatalf("expected %d failures, got %d: %#v", len(expected), len(metrics.PickSandboxFailures), metrics.PickSandboxFailures)
	}
	for i := range expected {
		if metrics.PickSandboxFailures[i] != expected[i] {
			t.Fatalf("failure[%d] = %#v, want %#v", i, metrics.PickSandboxFailures[i], expected[i])
		}
	}
}

func TestReserveFailedSandboxFor_JSON(t *testing.T) {
	tests := []struct {
		name       string
		options    any
		fieldName  string
		expectJSON string
	}{
		{
			name: "claim nil reserve duration keeps explicit null",
			options: ClaimSandboxOptions{
				Options: claim.Options{ReserveFailedSandboxFor: nil},
			},
			fieldName:  "reserveFailedSandboxFor",
			expectJSON: `"reserveFailedSandboxFor":null`,
		},
		{
			name: "claim reserve forever uses sentinel duration",
			options: ClaimSandboxOptions{
				Options: claim.Options{ReserveFailedSandboxFor: durationPtr(consts.ReserveFailedSandboxForever)},
			},
			fieldName:  "reserveFailedSandboxFor",
			expectJSON: `"reserveFailedSandboxFor":-1`,
		},
		{
			name: "claim reserve positive duration uses nanoseconds",
			options: ClaimSandboxOptions{
				Options: claim.Options{ReserveFailedSandboxFor: durationPtr(90 * time.Second)},
			},
			fieldName:  "reserveFailedSandboxFor",
			expectJSON: `"reserveFailedSandboxFor":90000000000`,
		},
		{
			name: "clone reserve never uses sentinel duration",
			options: CloneSandboxOptions{
				ReserveFailedSandboxFor: durationPtr(consts.ReserveFailedSandboxNever),
			},
			fieldName:  "reserveFailedSandboxFor",
			expectJSON: `"reserveFailedSandboxFor":0`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.options)
			if err != nil {
				t.Fatalf("json.Marshal() error = %v", err)
			}
			if !strings.Contains(string(got), tt.expectJSON) {
				t.Fatalf("json output missing %s, got %s", tt.expectJSON, got)
			}

			var decoded map[string]any
			if err := json.Unmarshal(got, &decoded); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if _, ok := decoded[tt.fieldName]; !ok {
				t.Fatalf("json output missing field %q: %s", tt.fieldName, got)
			}
		})
	}
}

func durationPtr(duration time.Duration) *time.Duration {
	return &duration
}
