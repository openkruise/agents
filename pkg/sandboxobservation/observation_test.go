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

package sandboxobservation

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

func TestCondition(t *testing.T) {
	status := &agentsv1alpha1.SandboxStatus{
		Conditions: []metav1.Condition{
			{
				Type:    "Ready",
				Status:  metav1.ConditionTrue,
				Reason:  "TestReason",
				Message: "Test message",
			},
			{
				Type:    "Progressing",
				Status:  metav1.ConditionFalse,
				Reason:  "TestReason2",
				Message: "Test message2",
			},
		},
	}

	tests := []struct {
		name     string
		condType string
		expected *metav1.Condition
	}{
		{
			name:     "find existing condition",
			condType: "Ready",
			expected: &metav1.Condition{
				Type:    "Ready",
				Status:  metav1.ConditionTrue,
				Reason:  "TestReason",
				Message: "Test message",
			},
		},
		{
			name:     "find non-existing condition",
			condType: "NonExisting",
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := Condition(status, tt.condType)
			if tt.expected == nil {
				if result != nil {
					t.Errorf("Expected nil, got %v", result)
				}
				return
			}

			if result == nil {
				t.Errorf("Expected condition, got nil")
				return
			}

			if result.Type != tt.expected.Type {
				t.Errorf("Expected type %s, got %s", tt.expected.Type, result.Type)
			}
			if result.Status != tt.expected.Status {
				t.Errorf("Expected status %s, got %s", tt.expected.Status, result.Status)
			}
			if result.Reason != tt.expected.Reason {
				t.Errorf("Expected reason %s, got %s", tt.expected.Reason, result.Reason)
			}
			if result.Message != tt.expected.Message {
				t.Errorf("Expected message %s, got %s", tt.expected.Message, result.Message)
			}
		})
	}
}

func TestTimeout(t *testing.T) {
	shutdown := time.Date(2026, time.January, 1, 0, 2, 0, 0, time.UTC)
	pause := shutdown.Add(-time.Minute)
	shutdownTime := metav1.NewTime(shutdown.Add(750 * time.Millisecond))
	pauseTime := metav1.NewTime(pause.Add(500 * time.Millisecond))

	for _, tt := range []struct {
		name     string
		shutdown *metav1.Time
		pause    *metav1.Time
		want     timeout.Options
	}{
		{name: "no deadlines"},
		{name: "shutdown only", shutdown: &shutdownTime, want: timeout.Options{ShutdownTime: shutdown}},
		{name: "pause only", pause: &pauseTime, want: timeout.Options{PauseTime: pause}},
		{
			name:     "both deadlines",
			shutdown: &shutdownTime,
			pause:    &pauseTime,
			want:     timeout.Options{ShutdownTime: shutdown, PauseTime: pause},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{ShutdownTime: tt.shutdown, PauseTime: tt.pause},
			}
			assert.Equal(t, tt.want, Timeout(sandbox))
		})
	}
}

func TestControlledBySandboxSet(t *testing.T) {
	tests := []struct {
		name     string
		sandbox  *agentsv1alpha1.Sandbox
		expected bool
	}{
		{
			name: "Sandbox controlled by SandboxSet",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "agents.kruise.io/v1alpha1",
							Kind:       "SandboxSet",
							Controller: &[]bool{true}[0],
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "Sandbox not controlled by anything",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{},
				},
			},
			expected: false,
		},
		{
			name: "Sandbox controlled by non-SandboxSet resource",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "apps/v1",
							Kind:       "Deployment",
							Controller: &[]bool{true}[0],
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "Sandbox with nil controller reference",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: "agents.kruise.io/v1alpha1",
							Kind:       "SandboxSet",
							Controller: nil,
						},
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ControlledBySandboxSet(tt.sandbox)
			if result != tt.expected {
				t.Errorf("ControlledBySandboxSet() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestIsReservedFailedSandbox(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		expect bool
	}{
		{
			name:   "nil labels",
			labels: nil,
			expect: false,
		},
		{
			name:   "missing label",
			labels: map[string]string{},
			expect: false,
		},
		{
			name: "reserved failed true",
			labels: map[string]string{
				agentsv1alpha1.LabelSandboxReservedFailed: agentsv1alpha1.True,
			},
			expect: true,
		},
		{
			name: "reserved failed false",
			labels: map[string]string{
				agentsv1alpha1.LabelSandboxReservedFailed: agentsv1alpha1.False,
			},
			expect: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expect, IsReservedFailedSandbox(tt.labels))
		})
	}
}

func TestAccessToken(t *testing.T) {
	tests := []struct {
		name     string
		obj      metav1.Object
		expected string
	}{
		{
			name:     "nil object returns empty string",
			obj:      nil,
			expected: "",
		},
		{
			name: "sandbox with runtime access token annotation returns runtime token",
			obj: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationRuntimeAccessToken: "runtime-token",
					},
				},
			},
			expected: "runtime-token",
		},
		{
			name: "sandbox-claim with only legacy envd token falls back to legacy",
			obj: &agentsv1alpha1.SandboxClaim{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationEnvdAccessToken: "envd-token",
					},
				},
			},
			expected: "envd-token",
		},
		{
			name: "runtime token takes precedence over legacy envd token",
			obj: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationRuntimeAccessToken: "runtime-token",
						agentsv1alpha1.AnnotationEnvdAccessToken:    "envd-token",
					},
				},
			},
			expected: "runtime-token",
		},
		{
			name:     "object without annotations returns empty string",
			obj:      &agentsv1alpha1.Sandbox{},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, AccessToken(tt.obj))
		})
	}
}
