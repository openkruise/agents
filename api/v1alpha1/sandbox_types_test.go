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

package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestPodNameFor pins the resolution order every Pod lookup depends on: the recorded
// pointer wins, the Sandbox name is the fallback. The fallback is what keeps every
// pre-existing Sandbox — and every Sandbox whose status predates this field — working
// without a migration, so it must not silently change.
func TestPodNameFor(t *testing.T) {
	boxWith := func(podName string) *Sandbox {
		return &Sandbox{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "sbx-1"},
			Status:     SandboxStatus{PodInfo: PodInfo{Name: podName}},
		}
	}

	tests := []struct {
		name     string
		box      *Sandbox
		expected string
	}{
		{
			name:     "nil sandbox resolves to the empty name",
			box:      nil,
			expected: "",
		},
		{
			name:     "recorded pointer wins over the sandbox name",
			box:      boxWith("donor-pod"),
			expected: "donor-pod",
		},
		{
			name:     "recorded pointer equal to the sandbox name",
			box:      boxWith("sbx-1"),
			expected: "sbx-1",
		},
		{
			name:     "unset pointer falls back to the sandbox name",
			box:      boxWith(""),
			expected: "sbx-1",
		},
		{
			name:     "status left untouched falls back to the sandbox name",
			box:      &Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "sbx-1"}},
			expected: "sbx-1",
		},
		{
			name: "pod identity fields do not participate in the fallback",
			box: &Sandbox{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "sbx-1"},
				Status: SandboxStatus{PodInfo: PodInfo{
					PodIP:    "10.0.0.5",
					NodeName: "node-1",
					PodUID:   "pod-uid-123",
				}},
			},
			expected: "sbx-1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, PodNameFor(tt.box))
		})
	}
}

func TestPauseStrategyTypeFor(t *testing.T) {
	tests := []struct {
		name string
		box  *Sandbox
		want PauseStrategyType
	}{
		{"nil sandbox", nil, PauseStrategyStop},
		{"no strategy", &Sandbox{}, PauseStrategyStop},
		{"untyped strategy", &Sandbox{Spec: SandboxSpec{PauseStrategy: &PauseStrategy{}}}, PauseStrategyStop},
		{"stop", &Sandbox{Spec: SandboxSpec{PauseStrategy: &PauseStrategy{Type: PauseStrategyStop}}}, PauseStrategyStop},
		{"hibernate", &Sandbox{Spec: SandboxSpec{PauseStrategy: &PauseStrategy{Type: PauseStrategyHibernate}}}, PauseStrategyHibernate},
		{"reclaim", &Sandbox{Spec: SandboxSpec{PauseStrategy: &PauseStrategy{Type: PauseStrategyReclaim}}}, PauseStrategyReclaim},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, PauseStrategyTypeFor(tt.box))
		})
	}
}
