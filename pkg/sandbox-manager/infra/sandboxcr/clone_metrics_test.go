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

package sandboxcr

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

func TestCloneAttemptMetrics_String(t *testing.T) {
	tests := []struct {
		name          string
		metrics       CloneAttemptMetrics
		wantContains  []string
		shouldNotHave []string
	}{
		{
			name: "all durations and retries",
			metrics: CloneAttemptMetrics{
				Retries:       2,
				Wait:          time.Second,
				GetTemplate:   2 * time.Second,
				CreateSandbox: 3 * time.Second,
				WaitReady:     4 * time.Second,
				InitRuntime:   5 * time.Second,
				TrafficToken:  6 * time.Second,
				CSIMount:      7 * time.Second,
				Total:         28 * time.Second,
			},
			wantContains: []string{
				"Retries: 2",
				"Wait: 1s",
				"GetTemplate: 2s",
				"CreateSandbox: 3s",
				"WaitReady: 4s",
				"InitRuntime: 5s",
				"TrafficToken: 6s",
				"CSIMount: 7s",
				"Total: 28s",
			},
		},
		{
			name: "sanitizes last error",
			metrics: CloneAttemptMetrics{
				Retries:   1,
				LastError: errors.New("clone failed\nresource conflict\ttry again"),
			},
			wantContains: []string{
				"Retries: 1",
				"LastError: clone failed resource conflict try again",
			},
			shouldNotHave: []string{
				"\n",
				"\t",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.metrics.String()
			for _, want := range tt.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("CloneAttemptMetrics.String() missing expected substring %q, got %q", want, got)
				}
			}
			for _, unwanted := range tt.shouldNotHave {
				if strings.Contains(got, unwanted) {
					t.Fatalf("CloneAttemptMetrics.String() contains unwanted substring %q, got %q", unwanted, got)
				}
			}
			if !strings.HasPrefix(got, "CloneMetrics{") {
				t.Fatalf("CloneAttemptMetrics.String() should start with CloneMetrics{, got %q", got)
			}
			if !strings.HasSuffix(got, "}") {
				t.Fatalf("CloneAttemptMetrics.String() should end with }, got %q", got)
			}
		})
	}
}

func TestCloneAttemptMetrics_Merge(t *testing.T) {
	failed := infra.SandboxCreationResult{UID: "first", Namespace: "default"}
	ready := infra.SandboxCreationResult{UID: "second", Namespace: "default", Ready: true}
	tests := []struct {
		name     string
		initial  CloneAttemptMetrics
		src      CloneAttemptMetrics
		expected CloneAttemptMetrics
	}{
		{
			name: "accumulates per-attempt durations",
			initial: CloneAttemptMetrics{
				Retries:         3,
				Wait:            time.Second,
				GetTemplate:     2 * time.Second,
				CreateSandbox:   3 * time.Second,
				WaitReady:       4 * time.Second,
				InitRuntime:     5 * time.Second,
				TrafficToken:    6 * time.Second,
				CSIMount:        7 * time.Second,
				Total:           28 * time.Second,
				LastError:       errors.New("outer retry error"),
				CreationResults: []infra.SandboxCreationResult{failed},
			},
			src: CloneAttemptMetrics{
				Retries:         9,
				Wait:            10 * time.Millisecond,
				GetTemplate:     20 * time.Millisecond,
				CreateSandbox:   30 * time.Millisecond,
				WaitReady:       40 * time.Millisecond,
				InitRuntime:     50 * time.Millisecond,
				TrafficToken:    60 * time.Millisecond,
				CSIMount:        70 * time.Millisecond,
				Total:           280 * time.Millisecond,
				LastError:       errors.New("per-attempt error"),
				CreationResults: []infra.SandboxCreationResult{ready},
			},
			expected: CloneAttemptMetrics{
				Retries:         3,
				Wait:            time.Second + 10*time.Millisecond,
				GetTemplate:     2*time.Second + 20*time.Millisecond,
				CreateSandbox:   3*time.Second + 30*time.Millisecond,
				WaitReady:       4*time.Second + 40*time.Millisecond,
				InitRuntime:     5*time.Second + 50*time.Millisecond,
				TrafficToken:    6*time.Second + 60*time.Millisecond,
				CSIMount:        7*time.Second + 70*time.Millisecond,
				Total:           28*time.Second + 280*time.Millisecond,
				LastError:       errors.New("outer retry error"),
				CreationResults: []infra.SandboxCreationResult{failed, ready},
			},
		},
		{
			name: "keeps zero values stable",
			initial: CloneAttemptMetrics{
				Retries:   1,
				LastError: errors.New("failed"),
			},
			src: CloneAttemptMetrics{},
			expected: CloneAttemptMetrics{
				Retries:   1,
				LastError: errors.New("failed"),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.initial.Merge(tt.src)
			assert.Equal(t, infra.CloneMetrics{
				Total:           tt.expected.Total,
				CreationResults: tt.expected.CreationResults,
			}, tt.initial.Neutral())
			if tt.initial.Retries != tt.expected.Retries {
				t.Fatalf("Retries = %d, want %d", tt.initial.Retries, tt.expected.Retries)
			}
			if tt.initial.Wait != tt.expected.Wait {
				t.Fatalf("Wait = %v, want %v", tt.initial.Wait, tt.expected.Wait)
			}
			if tt.initial.GetTemplate != tt.expected.GetTemplate {
				t.Fatalf("GetTemplate = %v, want %v", tt.initial.GetTemplate, tt.expected.GetTemplate)
			}
			if tt.initial.CreateSandbox != tt.expected.CreateSandbox {
				t.Fatalf("CreateSandbox = %v, want %v", tt.initial.CreateSandbox, tt.expected.CreateSandbox)
			}
			if tt.initial.WaitReady != tt.expected.WaitReady {
				t.Fatalf("WaitReady = %v, want %v", tt.initial.WaitReady, tt.expected.WaitReady)
			}
			if tt.initial.InitRuntime != tt.expected.InitRuntime {
				t.Fatalf("InitRuntime = %v, want %v", tt.initial.InitRuntime, tt.expected.InitRuntime)
			}
			if tt.initial.TrafficToken != tt.expected.TrafficToken {
				t.Fatalf("TrafficToken = %v, want %v", tt.initial.TrafficToken, tt.expected.TrafficToken)
			}
			if tt.initial.CSIMount != tt.expected.CSIMount {
				t.Fatalf("CSIMount = %v, want %v", tt.initial.CSIMount, tt.expected.CSIMount)
			}
			if tt.initial.Total != tt.expected.Total {
				t.Fatalf("Total = %v, want %v", tt.initial.Total, tt.expected.Total)
			}
			if tt.initial.LastError.Error() != tt.expected.LastError.Error() {
				t.Fatalf("LastError = %q, want %q", tt.initial.LastError.Error(), tt.expected.LastError.Error())
			}
		})
	}
}
