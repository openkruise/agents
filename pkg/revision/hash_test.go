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

package revision_test

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openkruise/agents/pkg/revision"
)

func TestHashPodTemplate_LegacyCompatibility(t *testing.T) {
	template := &corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      map[string]string{"app": "sandbox"},
			Annotations: map[string]string{"example.com/owner": "team-a"},
		},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{
				Name:  "setup",
				Image: "setup:v1",
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m")},
				},
			}},
			Containers: []corev1.Container{{
				Name:  "app",
				Image: "app:v1",
				Env:   []corev1.EnvVar{{Name: "WORKERS", Value: "2"}},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
				},
			}},
		},
	}
	updated := template.DeepCopy()
	updated.Spec.Containers[0].Image = "app:v2"
	updated.Spec.Containers[0].Resources.Requests[corev1.ResourceCPU] = resource.MustParse("250m")

	// These values come from core.HashSandbox before the revision package refactor (6cb2cfe07).
	const wantImmutableHash = "f426wb76f"
	tests := []struct {
		name             string
		template         *corev1.PodTemplateSpec
		wantFullRevision string
	}{
		{name: "original template", template: template, wantFullRevision: "98x9z87d6"},
		{name: "image and CPU change", template: updated, wantFullRevision: "b28b9f8x4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			full, immutable := revision.HashPodTemplate(tt.template)
			if full != tt.wantFullRevision {
				t.Errorf("full revision = %q, want %q", full, tt.wantFullRevision)
			}
			if immutable != wantImmutableHash {
				t.Errorf("immutable hash = %q, want %q", immutable, wantImmutableHash)
			}
		})
	}
}
