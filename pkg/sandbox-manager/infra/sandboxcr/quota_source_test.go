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

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
)

func TestQuotaSnapshotFromSandbox(t *testing.T) {
	tests := []struct {
		name             string
		mutate           func(*v1alpha1.Sandbox)
		wantOwner        string
		wantAllocationID string
		wantLive         bool
		wantRunning      bool
	}{
		{
			name:             "running live sandbox",
			wantOwner:        "owner-1",
			wantAllocationID: "lock-1",
			wantLive:         true,
			wantRunning:      true,
		},
		{
			name: "paused live sandbox",
			mutate: func(sbx *v1alpha1.Sandbox) {
				sbx.Spec.Paused = true
				sbx.Status.Phase = v1alpha1.SandboxPaused
			},
			wantOwner:        "owner-1",
			wantAllocationID: "lock-1",
			wantLive:         true,
		},
		{
			name: "terminating sandbox is not live",
			mutate: func(sbx *v1alpha1.Sandbox) {
				sbx.Status.Phase = v1alpha1.SandboxTerminating
			},
			wantOwner:        "owner-1",
			wantAllocationID: "lock-1",
		},
		{
			name: "empty owner and allocation ID are preserved for quota skip",
			mutate: func(sbx *v1alpha1.Sandbox) {
				sbx.Annotations[v1alpha1.AnnotationOwner] = ""
				sbx.Annotations[v1alpha1.AnnotationLock] = ""
			},
			wantLive:    true,
			wantRunning: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sbx := quotaSourceSandbox()
			if tt.mutate != nil {
				tt.mutate(sbx)
			}

			got, ok := quotaSnapshotFromSandbox(sbx)
			require.True(t, ok)
			assert.Equal(t, tt.wantOwner, got.Owner)
			assert.Equal(t, tt.wantAllocationID, got.AllocationID)
			assert.Equal(t, tt.wantLive, got.Live)
			assert.Equal(t, tt.wantRunning, got.Running)
			require.Len(t, got.Resources, 1)
			assert.Equal(t, int64(1500), got.Resources[0].Limits.CPUMilli)
			assert.Equal(t, int64(1<<20+1), got.Resources[0].Limits.MemoryBytes)
		})
	}
}

func TestQuotaSnapshotFromSandboxIsValue(t *testing.T) {
	sbx := quotaSourceSandbox()
	got, ok := quotaSnapshotFromSandbox(sbx)
	require.True(t, ok)

	sbx.Annotations[v1alpha1.AnnotationOwner] = "changed"
	sbx.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("64Mi")

	assert.Equal(t, "owner-1", got.Owner)
	require.Len(t, got.Resources, 1)
	assert.Equal(t, int64(1<<20+1), got.Resources[0].Limits.MemoryBytes)
}

func TestQuotaEventFromObject(t *testing.T) {
	tests := []struct {
		name        string
		obj         any
		deleted     bool
		wantOK      bool
		wantDeleted bool
	}{
		{
			name:        "delete sandbox emits tombstone event",
			obj:         quotaSourceSandbox(),
			deleted:     true,
			wantOK:      true,
			wantDeleted: true,
		},
		{
			name: "delete unknown tombstone emits tombstone event",
			obj: toolscache.DeletedFinalStateUnknown{
				Key: "default/sbx",
				Obj: quotaSourceSandbox(),
			},
			deleted:     true,
			wantOK:      true,
			wantDeleted: true,
		},
		{
			name:    "invalid tombstone is ignored",
			obj:     toolscache.DeletedFinalStateUnknown{Key: "default/sbx", Obj: &corev1.Pod{}},
			deleted: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := testutil.ToFloat64(quotaSourceEventDropTotal.WithLabelValues("invalid_tombstone"))
			got, ok := quotaEventFromObject(tt.obj, tt.deleted)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, tt.wantDeleted, got.Deleted)
				assert.Equal(t, "owner-1", got.Snapshot.Owner)
				assert.Equal(t, "lock-1", got.Snapshot.AllocationID)
				return
			}
			assert.Equal(t, before+1, testutil.ToFloat64(quotaSourceEventDropTotal.WithLabelValues("invalid_tombstone")))
		})
	}
}

func TestQuotaEventFromUpdateObject(t *testing.T) {
	pool := quotaSourceSandbox()
	pool.Labels[v1alpha1.LabelSandboxIsClaimed] = v1alpha1.False
	tests := []struct {
		name   string
		oldObj any
		newObj any
		wantOK bool
	}{
		{
			name:   "unchanged snapshot is ignored",
			oldObj: quotaSourceSandbox(),
			newObj: quotaSourceSandbox(),
		},
		{
			name:   "first delivery emits occupancy even when resource and owner are unchanged",
			oldObj: pool,
			newObj: quotaSourceSandbox(),
			wantOK: true,
		},
		{
			name:   "changed resource limit emits event",
			oldObj: quotaSourceSandbox(),
			newObj: func() *v1alpha1.Sandbox {
				sbx := quotaSourceSandbox()
				sbx.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("4Mi")
				return sbx
			}(),
			wantOK: true,
		},
		{
			name:   "changed snapshot emits event",
			oldObj: quotaSourceSandbox(),
			newObj: func() *v1alpha1.Sandbox {
				sbx := quotaSourceSandbox()
				sbx.Spec.Paused = true
				sbx.Status.Phase = v1alpha1.SandboxPaused
				return sbx
			}(),
			wantOK: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := quotaEventFromUpdateObject(tt.oldObj, tt.newObj)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, "owner-1", got.Snapshot.Owner)
				assert.Equal(t, "lock-1", got.Snapshot.AllocationID)
				assert.False(t, got.Deleted)
				assert.True(t, got.Snapshot.Live)
			}
		})
	}
}

func TestQuotaSourceListLiveQuotaSandboxesByOwner(t *testing.T) {
	live := quotaSourceSandbox()
	dead := quotaSourceSandbox()
	dead.Name = "dead"
	dead.Annotations[v1alpha1.AnnotationLock] = "dead-lock"
	dead.Status.Phase = v1alpha1.SandboxTerminating
	unlabeled := quotaSourceSandbox()
	unlabeled.Name = "unlabeled"
	unlabeled.Annotations[v1alpha1.AnnotationLock] = "unlabeled-lock"
	delete(unlabeled.Labels, v1alpha1.LabelSandboxIsClaimed)
	pool := quotaSourceSandbox()
	pool.Name = "pool"
	pool.Annotations[v1alpha1.AnnotationLock] = "pool-lock"
	pool.Labels[v1alpha1.LabelSandboxIsClaimed] = v1alpha1.False
	cache, _, err := cachetest.NewTestCache(t, live, dead, unlabeled, pool)
	require.NoError(t, err)
	source := &Infra{Cache: cache}

	got, err := source.ListLiveQuotaSandboxesByOwner(t.Context(), "owner-1")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "lock-1", got[0].AllocationID)
}

func quotaSourceSandbox() *v1alpha1.Sandbox {
	return &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx",
			Labels:    map[string]string{v1alpha1.LabelSandboxIsClaimed: v1alpha1.True},
			Namespace: "default",
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: "owner-1",
				v1alpha1.AnnotationLock:  "lock-1",
			},
		},
		Spec: v1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("500m"),
								corev1.ResourceMemory: resource.MustParse("1Mi"),
							},
							Limits: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1500m"),
								corev1.ResourceMemory: *resource.NewQuantity(1024*1024+1, resource.BinarySI),
							},
						},
					}}},
				},
			},
		},
		Status: v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxRunning},
	}
}
