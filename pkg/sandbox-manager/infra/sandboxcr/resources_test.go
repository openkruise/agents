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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxresource"
)

func TestResourceUnits(t *testing.T) {
	i, c := NewTestInfra(t)
	pod := &corev1.PodTemplateSpec{}
	pod.Spec.Containers = []corev1.Container{
		{Name: "app", Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:              resource.MustParse("250m"),
				corev1.ResourceMemory:           resource.MustParse("256.5Mi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("4Gi"),
			},
			Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")},
		}},
		{Name: "worker", Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")},
		}},
	}
	check := func(units []sandboxresource.ResourceUnit) {
		t.Helper()
		require.Len(t, units, 2)
		app, worker := units[0], units[1]
		assert.Equal(t, "app", app.Name)
		assert.Equal(t, int64(250), app.Requests.CPUMilli)
		assert.Equal(t, int64(513<<19), app.Requests.MemoryBytes)
		assert.Equal(t, int64(4<<30), app.Requests.DiskBytes, "PVC storage is not local disk")
		assert.Equal(t, int64(500), app.Limits.CPUMilli)
		assert.Zero(t, app.Limits.MemoryBytes)
		assert.Equal(t, "worker", worker.Name)
		assert.Empty(t, worker.Requests)
		assert.Equal(t, int64(512<<20), worker.Limits.MemoryBytes)
	}
	sandbox := &v1alpha1.Sandbox{}
	sandbox.Spec.Template = pod
	check(AsSandbox(sandbox, nil).Describe().Resources)

	version := &v1alpha1.SandboxTemplate{}
	version.Namespace, version.Name = "team-a", "version"
	version.Spec.Template = pod
	require.NoError(t, c.Create(t.Context(), version))

	pool := &v1alpha1.SandboxSet{}
	pool.Namespace, pool.Name = version.Namespace, "pool"
	pool.Spec.Template = pod
	pool.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{}}
	pool.Spec.VolumeClaimTemplates[0].Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}
	check(i.templateInfoOf(t.Context(), pool).Resources)

	pool.Spec.Template = nil
	pool.Spec.TemplateRef = &v1alpha1.SandboxTemplateRef{Name: version.Name}
	check(i.templateInfoOf(t.Context(), pool).Resources)
	pool.Namespace = "team-b"
	missing := i.templateInfoOf(t.Context(), pool)
	assert.Equal(t, "pool", missing.Name)
	assert.Empty(t, missing.Resources, "never read a workload from another namespace")
}
