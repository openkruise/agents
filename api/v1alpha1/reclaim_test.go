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

import "testing"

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
			if got := PauseStrategyTypeFor(tt.box); got != tt.want {
				t.Errorf("PauseStrategyTypeFor() = %q, want %q", got, tt.want)
			}
		})
	}
}
