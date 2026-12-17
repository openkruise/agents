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
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

func TestCatalogBuildList(t *testing.T) {
	i, c := NewTestInfra(t)
	v := readyBuildVersion()
	v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "checkpoint-id"}}
	createBuildObject(t, c, v)
	unmanaged := v.DeepCopy()
	unmanaged.Name, unmanaged.UID, unmanaged.ResourceVersion = "unmanaged", "unmanaged-uid", ""
	unmanaged.Labels = nil
	require.NoError(t, c.Create(t.Context(), unmanaged))
	empty := unmanaged.DeepCopy()
	empty.Name, empty.UID, empty.ResourceVersion = "empty-group", "empty-uid", ""
	empty.Labels = map[string]string{v1alpha1.LabelTemplateName: ""}
	require.NoError(t, c.Create(t.Context(), empty))
	builds, err := i.ListTemplateBuilds(t.Context(), "default", "")
	require.NoError(t, err)
	require.Len(t, builds, 1)
	assert.Equal(t, v.Name, builds[0].BuildID)
	assert.Equal(t, v.CreationTimestamp.Time, builds[0].CreatedAt)
	named, err := i.ListTemplateBuilds(t.Context(), v.Namespace, v.Labels[v1alpha1.LabelTemplateName])
	require.NoError(t, err)
	assert.Equal(t, builds, named)
	missing, err := i.ListTemplateBuilds(t.Context(), v.Namespace, "missing")
	require.NoError(t, err)
	assert.Empty(t, missing)
	other, err := i.ListTemplateBuilds(t.Context(), "other", "")
	require.NoError(t, err)
	assert.Empty(t, other)

	candidates, err := i.ListTemplateBuildCandidates(t.Context(), v.Namespace, "app")
	require.NoError(t, err)
	assert.Equal(t, []infra.TemplateBuildCandidate{{
		BuildID: v.Name, UID: string(v.UID), CreatedAt: v.CreationTimestamp.Time, Deliverable: true, CheckpointID: "checkpoint-id",
	}}, candidates)
	for _, name := range []string{"missing", ""} {
		missing, err := i.ListTemplateBuildCandidates(t.Context(), v.Namespace, name)
		require.NoError(t, err)
		assert.Empty(t, missing, "an empty candidate name must not list all Builds")
	}
}

func TestGetAndFindReadyTemplateBuild(t *testing.T) {
	for _, tt := range []struct {
		name     string
		misses   int
		readErr  error
		ordinary bool
		code     managererrors.ErrorCode
	}{
		{name: "ready"},
		{name: "informer lag", misses: 1},
		{name: "missing", misses: 100, code: managererrors.ErrorNotFound},
		{name: "unavailable", readErr: apierrors.NewServiceUnavailable("unavailable"), code: managererrors.ErrorUnavailable},
		{name: "ordinary template", ordinary: true, code: managererrors.ErrorNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			if tt.ordinary {
				delete(v.Labels, v1alpha1.LabelTemplateName)
			}
			createBuildObject(t, c, v)
			gets := 0
			i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					gets++
					if tt.readErr != nil {
						return tt.readErr
					}
					if gets <= tt.misses {
						return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, key.Name)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			build, err := i.GetTemplateBuild(t.Context(), infra.GetTemplateBuildOptions{Namespace: v.Namespace, Name: "app", BuildID: v.Name})
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			} else {
				require.NoError(t, err)
				assert.Equal(t, v.Name, build.BuildID)
				assert.Equal(t, tt.misses+1, gets)
			}
			// Exact ID lookup never waits for cache propagation, unlike status reads.
			gets = 0
			resolved, err := i.FindReadyTemplateBuild(t.Context(), v.Namespace, v.Name)
			assert.Equal(t, 1, gets)
			switch {
			case tt.readErr != nil:
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			case tt.misses > 0 || tt.ordinary:
				require.NoError(t, err)
				assert.Nil(t, resolved)
			default:
				require.NoError(t, err)
				assert.Equal(t, &build, resolved)
			}
		})
	}
}

func TestTemplateBuildReadiness(t *testing.T) {
	tests := []struct {
		name              string
		mutate            func(*v1alpha1.SandboxTemplate)
		ready             bool
		phase, checkpoint string
	}{
		{name: "static", ready: true, phase: "Ready"},
		{name: "accelerated static", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.ArtifactsAcceleration = &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}
		}, ready: true, phase: "Ready"},
		{name: "draft", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = ""
			v.Status.Phase = v1alpha1.SandboxTemplatePhasePending
		}, phase: "Pending"},
		{name: "unsubmitted ready", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = ""
		}, phase: "Ready"},
		{name: "deleting", mutate: func(v *v1alpha1.SandboxTemplate) { now := metav1.Now(); v.DeletionTimestamp = &now }, phase: "Ready"},
		{name: "pending", mutate: func(v *v1alpha1.SandboxTemplate) { v.Status.Phase = v1alpha1.SandboxTemplatePhasePending }, phase: "Pending"},
		{name: "stale", mutate: func(v *v1alpha1.SandboxTemplate) { v.Generation++ }},
		{name: "capture missing", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
		}, phase: "Ready"},
		{name: "capture disabled", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: false}
		}, ready: true, phase: "Ready"},
		{name: "steps missing capture", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.BuildOptions = &v1alpha1.SandboxTemplateBuildOptions{Steps: []v1alpha1.TemplateBuildStep{{}}}
		}, phase: "Ready"},
		{name: "capture", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
		}, ready: true, phase: "Ready", checkpoint: "cp-id"},
		{name: "empty capture", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint}}
		}, phase: "Ready"},
		{name: "unknown artifact", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: "unknown", Value: "other"}}
		}, phase: "Ready"},
		{name: "multiple artifacts", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Value: "cp-id"}, {Type: "unknown"}}
		}, phase: "Ready", checkpoint: "cp-id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := readyBuildVersion()
			v.Status.Conditions = []metav1.Condition{{Type: v1alpha1.SandboxTemplateConditionBuildReady, Message: "diagnostic"}}
			if tt.mutate != nil {
				tt.mutate(v)
			}
			b := templateBuildFromVersion(v)
			assert.Equal(t, tt.phase, b.Phase)
			assert.Equal(t, tt.checkpoint, b.CheckpointID)
			assert.Equal(t, tt.ready, b.Deliverable)
			assert.Equal(t, "app", b.Name)
			assert.Equal(t, string(v.UID), b.UID)
			if tt.phase == "" {
				assert.Empty(t, b.Message)
			} else {
				assert.Equal(t, "diagnostic", b.Message)
			}
		})
	}
}

func TestCatalogDeletingBuildHiddenFromOperations(t *testing.T) {
	i, c := NewTestInfra(t)
	v := readyBuildVersion()
	v.Finalizers = []string{"keep"}
	createBuildObject(t, c, v)
	require.NoError(t, c.Delete(t.Context(), v))
	builds, err := i.ListTemplateBuilds(t.Context(), v.Namespace, "")
	require.NoError(t, err)
	require.Len(t, builds, 1)
	assert.True(t, builds[0].Deleting)
	_, err = i.GetTemplateBuild(t.Context(), infra.GetTemplateBuildOptions{Namespace: v.Namespace, BuildID: v.Name})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	err = i.SubmitTemplateBuild(t.Context(), infra.SubmitTemplateBuildOptions{Namespace: v.Namespace, BuildID: v.Name, Image: "busybox:1.37"})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	_, err = i.FindReadyTemplateBuild(t.Context(), v.Namespace, v.Name)
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	candidates, err := i.ListTemplateBuildCandidates(t.Context(), v.Namespace, "app")
	require.NoError(t, err)
	assert.Equal(t, []infra.TemplateBuildCandidate{{
		BuildID: v.Name, UID: string(v.UID), CreatedAt: v.CreationTimestamp.Time,
	}}, candidates)
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
	assert.NotNil(t, v.DeletionTimestamp)
}

func TestTemplateBuildCheckpoint(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*v1alpha1.Checkpoint, *infra.TemplateBuild)
	}{
		{name: "valid"}, {name: "empty id", mutate: func(cp *v1alpha1.Checkpoint, b *infra.TemplateBuild) { b.CheckpointID = "" }}, {name: "checkpoint id", mutate: func(cp *v1alpha1.Checkpoint, b *infra.TemplateBuild) { cp.Status.CheckpointId = "other" }}, {name: "missing owner", mutate: func(cp *v1alpha1.Checkpoint, b *infra.TemplateBuild) { cp.OwnerReferences = nil }}, {name: "owner uid", mutate: func(cp *v1alpha1.Checkpoint, b *infra.TemplateBuild) { cp.OwnerReferences[0].UID = "other" }}, {name: "deleting", mutate: func(cp *v1alpha1.Checkpoint, b *infra.TemplateBuild) {
			now := metav1.Now()
			cp.DeletionTimestamp = &now
		}}, {name: "pending", mutate: func(cp *v1alpha1.Checkpoint, b *infra.TemplateBuild) { cp.Status.Phase = v1alpha1.CheckpointPending }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, cp := capturedBuildFixture()
			b := templateBuildFromVersion(v)
			if tt.mutate != nil {
				tt.mutate(cp, &b)
			}
			err := validateTemplateBuildCheckpoint(v, &b, cp)
			if tt.name == "valid" {
				require.NoError(t, err)
			} else {
				assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
			}
		})
	}
}

func TestCapturedTemplateCheckpointLookup(t *testing.T) {
	i, c := NewTestInfra(t)
	v, cp := capturedBuildFixture()
	createBuildObject(t, c, v)
	b := templateBuildFromVersion(v)
	cp.Name = "other"
	createBuildObject(t, c, cp)
	opts := infra.CloneSandboxOptions{Namespace: v.Namespace, CheckPointID: b.CheckpointID, TemplateBuild: &b}
	_, _, _, err := findCheckpointAndTemplateById(t.Context(), opts, i.Cache, CloneAttemptMetrics{})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err), "a different object with the same backend ID is not the published artifact")
	cp = cp.DeepCopy()
	cp.Name, cp.ResourceVersion, cp.UID = "artifact", "", ""
	createBuildObject(t, c, cp)
	template, got, _, err := findCheckpointAndTemplateById(t.Context(), opts, i.Cache, CloneAttemptMetrics{})
	require.NoError(t, err)
	assert.Equal(t, v.Name, template.Name)
	assert.Equal(t, "artifact", got.Name)

	v.Status.Artifacts[0].Name = ""
	require.NoError(t, c.Status().Update(t.Context(), v))
	_, _, _, err = findCheckpointAndTemplateById(t.Context(), opts, i.Cache, CloneAttemptMetrics{})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
}
