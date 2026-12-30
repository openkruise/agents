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

	"github.com/stretchr/testify/require"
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
	specPath := field.NewPath("spec")

	tests := []struct {
		name       string
		strategy   *agentsv1alpha1.PauseStrategy
		pvcCount   int
		contents   []string
		wantFields []string
	}{
		{"nil strategy is accepted", nil, 1, []string{"memory"}, nil},
		{"stop keeps PVCs and memory", stop, 1, []string{"memory", "ip"}, nil},
		{"stop accepts an unused hibernate strategy", &agentsv1alpha1.PauseStrategy{
			Type: agentsv1alpha1.PauseStrategyStop, HibernateStrategy: hibernate.HibernateStrategy,
		}, 0, nil, nil},
		{"hibernate keeps its own strategy", hibernate, 0, []string{"memory"}, nil},
		{"reclaim without PVCs or state", reclaim, 0, []string{"filesystem"}, nil},
		{"reclaim rejects PVC templates", reclaim, 1, nil,
			[]string{"spec.volumeClaimTemplates"}},
		{"reclaim rejects memory", reclaim, 0, []string{"filesystem", "memory"},
			[]string{"spec.persistentContents"}},
		{"reclaim rejects ip", reclaim, 0, []string{"ip"},
			[]string{"spec.persistentContents"}},
		{"reclaim reports every violation once", reclaimWithHibernate, 1, []string{"memory", "ip"},
			[]string{"spec.volumeClaimTemplates", "spec.persistentContents",
				"spec.pauseStrategy.hibernateStrategy"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ValidateReclaimPauseStrategy(tt.strategy, tt.pvcCount, nil, tt.contents, specPath)
			// Even when both memory and IP are requested, report one error per field.
			require.Len(t, got, len(tt.wantFields))
			for i, want := range tt.wantFields {
				require.Equal(t, want, got[i].Field)
				if want == "spec.pauseStrategy.hibernateStrategy" {
					require.Equal(t, "hibernateStrategy is not valid with pauseStrategy.type=Reclaim", got[i].Detail)
				}
			}
		})
	}
}
