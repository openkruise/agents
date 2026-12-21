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

package util

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
)

func TestValidateReclaimPauseStrategy(t *testing.T) {
	reclaim := &agentsv1alpha1.PauseStrategy{Type: agentsv1alpha1.PauseStrategyReclaim}
	stop := &agentsv1alpha1.PauseStrategy{Type: agentsv1alpha1.PauseStrategyStop}
	hibernate := &agentsv1alpha1.PauseStrategy{
		Type:              agentsv1alpha1.PauseStrategyHibernate,
		HibernateStrategy: &agentsv1alpha1.HibernateStrategy{Type: agentsv1alpha1.HibernateStrategySnapshot},
	}
	reclaimWithHibernate := &agentsv1alpha1.PauseStrategy{
		Type:              agentsv1alpha1.PauseStrategyReclaim,
		HibernateStrategy: &agentsv1alpha1.HibernateStrategy{},
	}
	onePVC := []corev1.PersistentVolumeClaim{{}}
	specPath := field.NewPath("spec")

	tests := []struct {
		name       string
		strategy   *agentsv1alpha1.PauseStrategy
		pvcCount   int
		contents   []string
		wantFields []string
	}{
		{"nil strategy is accepted", nil, len(onePVC), []string{"memory"}, nil},
		{"stop keeps PVCs and memory", stop, len(onePVC), []string{"memory", "ip"}, nil},
		{"stop accepts an unused hibernate strategy", &agentsv1alpha1.PauseStrategy{
			Type: agentsv1alpha1.PauseStrategyStop, HibernateStrategy: hibernate.HibernateStrategy,
		}, 0, nil, nil},
		{"hibernate keeps its own strategy", hibernate, 0, []string{"memory"}, nil},
		{"reclaim without PVCs or state", reclaim, 0, []string{"filesystem"}, nil},
		{"reclaim rejects PVC templates", reclaim, len(onePVC), nil,
			[]string{"spec.volumeClaimTemplates"}},
		{"reclaim rejects memory", reclaim, 0, []string{"filesystem", "memory"},
			[]string{"spec.persistentContents"}},
		{"reclaim rejects ip", reclaim, 0, []string{"ip"},
			[]string{"spec.persistentContents"}},
		{"reclaim reports every violation once", reclaimWithHibernate, len(onePVC), []string{"memory"},
			[]string{"spec.volumeClaimTemplates", "spec.persistentContents",
				"spec.pauseStrategy.hibernateStrategy"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ValidateReclaimPauseStrategy(tt.strategy, tt.pvcCount, nil, tt.contents, specPath)
			if len(tt.wantFields) == 0 {
				if len(got) != 0 {
					t.Fatalf("ValidateReclaimPauseStrategy() = %v, want no errors", got.ToAggregate())
				}
				return
			}
			// persistentContents is reported once even when several values are
			// incompatible, so the caller sees one actionable error per field.
			if len(got) != len(tt.wantFields) {
				t.Fatalf("ValidateReclaimPauseStrategy() returned %d errors (%v), want %d",
					len(got), got.ToAggregate(), len(tt.wantFields))
			}
			for i, want := range tt.wantFields {
				if want == "spec.pauseStrategy.hibernateStrategy" && got[i].Detail != "hibernateStrategy is not valid with pauseStrategy.type=Reclaim" {
					t.Errorf("unexpected hibernateStrategy error: %s", got[i].Detail)
				}
				if got[i].Field != want {
					t.Errorf("error[%d].Field = %q, want %q", i, got[i].Field, want)
				}
			}
		})
	}
}
