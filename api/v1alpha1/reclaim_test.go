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
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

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

func TestReclaimStrategyFor(t *testing.T) {
	pool := "pool-a"
	custom := 5 * time.Second

	t.Run("nil for a non-reclaim sandbox", func(t *testing.T) {
		box := &Sandbox{Spec: SandboxSpec{PauseStrategy: &PauseStrategy{Type: PauseStrategyStop}}}
		if got := ReclaimStrategyFor(box); got != nil {
			t.Errorf("ReclaimStrategyFor() = %+v, want nil", got)
		}
	})

	t.Run("fills every default", func(t *testing.T) {
		box := &Sandbox{Spec: SandboxSpec{PauseStrategy: &PauseStrategy{Type: PauseStrategyReclaim}}}
		got := ReclaimStrategyFor(box)
		if got == nil {
			t.Fatal("ReclaimStrategyFor() = nil, want defaults")
		}
		if got.PoolName != nil {
			t.Errorf("poolName = %v, want nil", *got.PoolName)
		}
		if *got.RequireSameRevision {
			t.Error("requireSameRevision = true, want false")
		}
		if !*got.CreateOnNoStock {
			t.Error("createOnNoStock = false, want true")
		}
		if got.ReclaimTimeout.Duration != DefaultReclaimTimeout {
			t.Errorf("reclaimTimeout = %s, want %s", got.ReclaimTimeout.Duration, DefaultReclaimTimeout)
		}
	})

	t.Run("keeps explicit values", func(t *testing.T) {
		box := &Sandbox{Spec: SandboxSpec{PauseStrategy: &PauseStrategy{
			Type: PauseStrategyReclaim,
			ReclaimStrategy: &ReclaimStrategy{
				PoolName:            &pool,
				RequireSameRevision: func() *bool { b := true; return &b }(),
				CreateOnNoStock:     func() *bool { b := false; return &b }(),
				ReclaimTimeout:      &metav1.Duration{Duration: custom},
			},
		}}}
		got := ReclaimStrategyFor(box)
		if got.PoolName == nil || *got.PoolName != pool {
			t.Errorf("poolName = %v, want %q", got.PoolName, pool)
		}
		if !*got.RequireSameRevision {
			t.Error("requireSameRevision = false, want true")
		}
		if *got.CreateOnNoStock {
			t.Error("createOnNoStock = true, want false")
		}
		if got.ReclaimTimeout.Duration != custom {
			t.Errorf("reclaimTimeout = %s, want %s", got.ReclaimTimeout.Duration, custom)
		}
	})

	t.Run("does not alias the caller's object", func(t *testing.T) {
		box := &Sandbox{Spec: SandboxSpec{PauseStrategy: &PauseStrategy{
			Type:            PauseStrategyReclaim,
			ReclaimStrategy: &ReclaimStrategy{PoolName: &pool},
		}}}
		got := ReclaimStrategyFor(box)
		replacement := "pool-b"
		got.PoolName = &replacement
		if *box.Spec.PauseStrategy.ReclaimStrategy.PoolName != pool {
			t.Errorf("spec poolName mutated to %q, want %q",
				*box.Spec.PauseStrategy.ReclaimStrategy.PoolName, pool)
		}
		// Writing through a defaulted pointer must not corrupt a package-level
		// default shared by later callers.
		*got.RequireSameRevision = true
		if other := ReclaimStrategyFor(box); *other.RequireSameRevision {
			t.Error("requireSameRevision default leaked between calls")
		}
	})
}
