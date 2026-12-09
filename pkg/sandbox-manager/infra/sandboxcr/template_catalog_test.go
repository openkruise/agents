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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/templatebuild"
	testutils "github.com/openkruise/agents/test/utils"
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
	assert.Equal(t, readyBuildID, builds[0].BuildID)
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

	candidates, err := i.ListTemplateBuildCandidates(t.Context(), v.Namespace, "app", "")
	require.NoError(t, err)
	assert.Equal(t, []infra.TemplateBuildCandidate{{
		BuildID: readyBuildID, UID: string(v.UID), AssignedAt: v.CreationTimestamp.Time, Deliverable: true, CheckpointID: "checkpoint-id",
	}}, candidates)
	for _, name := range []string{"missing", ""} {
		missing, err := i.ListTemplateBuildCandidates(t.Context(), v.Namespace, name, "")
		require.NoError(t, err)
		assert.Empty(t, missing, "an empty candidate name must not list all Builds")
	}
}

func TestGetAndFindReadyTemplateBuild(t *testing.T) {
	for _, tt := range []struct {
		name              string
		missing, ordinary bool
	}{
		{name: "ready"}, {name: "missing", missing: true}, {name: "ordinary template", ordinary: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			if tt.ordinary {
				delete(v.Labels, v1alpha1.LabelTemplateName)
			}
			if !tt.missing {
				createBuildObject(t, c, v)
			}
			build, err := i.GetTemplateBuild(t.Context(), infra.GetTemplateBuildOptions{Namespace: v.Namespace, Name: "app", BuildID: readyBuildID})
			resolved, findErr := i.FindReadyTemplateBuild(t.Context(), v.Namespace, readyBuildID)
			require.NoError(t, findErr)
			if tt.missing || tt.ordinary {
				assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
				assert.Nil(t, resolved)
			} else {
				require.NoError(t, err)
				assert.Equal(t, readyBuildID, build.BuildID)
				assert.Equal(t, &build, resolved)
			}
		})
	}
}

func TestTemplateBuildReadiness(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(*v1alpha1.SandboxTemplate)
		ready      bool
		state      templatebuild.State
		checkpoint string
	}{
		{name: "static", ready: true, state: templatebuild.Ready},
		{name: "accelerated static", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.ArtifactsAcceleration = &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}
		}, ready: true, state: templatebuild.Ready},
		{name: "draft", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = ""
			v.Status.Phase = v1alpha1.SandboxTemplatePhasePending
		}, state: templatebuild.Pending},
		{name: "unsubmitted ready", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = ""
		}, state: templatebuild.Pending},
		{name: "failed draft", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Image = ""
			v.Status.Phase = v1alpha1.SandboxTemplatePhaseFailed
		}, state: templatebuild.Failed},
		{name: "initializing", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Phase = v1alpha1.SandboxTemplatePhaseInitializing
		}, state: templatebuild.Running},
		{name: "deleting", mutate: func(v *v1alpha1.SandboxTemplate) { now := metav1.Now(); v.DeletionTimestamp = &now }, state: templatebuild.Ready},
		{name: "pending", mutate: func(v *v1alpha1.SandboxTemplate) { v.Status.Phase = v1alpha1.SandboxTemplatePhasePending }, state: templatebuild.Pending},
		{name: "stale", mutate: func(v *v1alpha1.SandboxTemplate) { v.Generation++ }},
		{name: "capture missing", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
		}, state: templatebuild.Ready},
		{name: "capture disabled", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: false}
		}, ready: true, state: templatebuild.Ready},
		{name: "steps missing capture", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.BuildOptions = &v1alpha1.SandboxTemplateBuildOptions{Steps: []v1alpha1.TemplateBuildStep{{}}}
		}, state: templatebuild.Ready},
		{name: "capture", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
		}, ready: true, state: templatebuild.Ready, checkpoint: "cp-id"},
		{name: "empty capture", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint}}
		}, state: templatebuild.Ready},
		{name: "unknown artifact", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: "unknown", Value: "other"}}
		}, state: templatebuild.Ready},
		{name: "multiple artifacts", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Value: "cp-id"}, {Type: "unknown"}}
		}, state: templatebuild.Ready, checkpoint: "cp-id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := readyBuildVersion()
			v.Status.Conditions = []metav1.Condition{{Type: v1alpha1.SandboxTemplateConditionBuildReady, Message: "diagnostic"}}
			if tt.mutate != nil {
				tt.mutate(v)
			}
			b := templateBuildFromVersion(v)
			assert.Equal(t, tt.state, b.State)
			assert.Equal(t, tt.checkpoint, b.CheckpointID)
			assert.Equal(t, tt.ready, b.Deliverable)
			assert.Equal(t, "app", b.Name)
			assert.Equal(t, string(v.UID), b.UID)
			if v.Generation != v.Status.ObservedGeneration {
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
	_, err = i.GetTemplateBuild(t.Context(), infra.GetTemplateBuildOptions{Namespace: v.Namespace, BuildID: readyBuildID})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	err = i.SubmitTemplateBuild(t.Context(), infra.SubmitTemplateBuildOptions{Namespace: v.Namespace, BuildID: readyBuildID, Image: "busybox:1.37"})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	_, err = i.FindReadyTemplateBuild(t.Context(), v.Namespace, readyBuildID)
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	candidates, err := i.ListTemplateBuildCandidates(t.Context(), v.Namespace, "app", "")
	require.NoError(t, err)
	assert.Equal(t, []infra.TemplateBuildCandidate{{
		BuildID: readyBuildID, UID: string(v.UID), AssignedAt: v.CreationTimestamp.Time,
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

func tagFixture(name, id string, created int64, phase v1alpha1.SandboxTemplateBuildPhase, tags string) *v1alpha1.SandboxTemplate {
	v := testutils.NewTemplateVersion("default", name, id, phase, created)
	v.Annotations = map[string]string{sandboxtemplate.TemplateTagsAnnotation: tags}
	return v
}

func TestTemplateBuildCandidatesByTag(t *testing.T) {
	i, c := NewTestInfra(t)
	fixtures := []*v1alpha1.SandboxTemplate{
		tagFixture("app", "a", 100, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T10:00:00Z"}`),
		tagFixture("app", "b", 200, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T11:00:00Z","v2":"2026-12-08T12:00:00Z"}`),
		tagFixture("app", "c", 300, v1alpha1.SandboxTemplatePhasePending, `{"v1":"2026-12-08T13:00:00Z"}`),
		tagFixture("app", "invalid", 400, v1alpha1.SandboxTemplatePhaseReady, "not json"),
		tagFixture("other", "d", 400, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T14:00:00Z"}`),
	}
	for _, v := range fixtures {
		createBuildObject(t, c, v)
	}
	for tag, ids := range map[string][]string{"v1": {"a", "b"}, "v2": {"b"}, "missing": nil} {
		candidates, err := i.ListTemplateBuildCandidates(t.Context(), "default", "app", tag)
		require.NoError(t, err)
		require.Len(t, candidates, 4)
		var got []string
		for _, candidate := range candidates {
			if candidate.Deliverable {
				got = append(got, candidate.BuildID)
			}
		}
		assert.ElementsMatch(t, ids, got)
	}
}

func TestAssignTemplateBuildTags(t *testing.T) {
	t.Run("reassignment refreshes a held tag", func(t *testing.T) {
		i, c := NewTestInfra(t)
		v := tagFixture("app", "a", 100, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T10:00:00Z"}`)
		createBuildObject(t, c, v)
		require.NoError(t, i.AssignTemplateBuildTags(t.Context(), templateBuildFromVersion(v), []string{"v1", "prod"}))
		updated := &v1alpha1.SandboxTemplate{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "st-a"}, updated))
		tags := templateTags(updated)
		assert.WithinDuration(t, time.Now(), tags["prod"], time.Minute)
		assert.Equal(t, tags["prod"], tags["v1"])

		// Removing v1 from a stale version must preserve the concurrent prod assignment.
		changed, err := i.updateBuildTags(t.Context(), v, nil, []string{"v1"})
		require.NoError(t, err)
		require.True(t, changed)
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), updated))
		assert.Equal(t, map[string]time.Time{"prod": tags["prod"]}, templateTags(updated))
		changed, err = i.updateBuildTags(t.Context(), updated, nil, []string{"v1"})
		require.NoError(t, err)
		require.False(t, changed)
	})
	t.Run("unavailable target", func(t *testing.T) {
		i, c := NewTestInfra(t)
		v := readyBuildVersion()
		v.Finalizers = []string{"keep"}
		createBuildObject(t, c, v)
		assign := func(name, id string) {
			t.Helper()
			build := infra.TemplateBuild{Namespace: v.Namespace, Name: name, BuildID: id}
			err := i.AssignTemplateBuildTags(t.Context(), build, []string{"v1"})
			assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
		}
		assign("app", "missing")
		assign("other", readyBuildID)
		require.NoError(t, c.Delete(t.Context(), v))
		assign("app", readyBuildID)
	})
}

func TestRemoveTemplateBuildTags(t *testing.T) {
	i, c := NewTestInfra(t)
	a := tagFixture("app", "a", 100, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T10:00:00Z","v2":"2026-12-08T11:00:00.5Z"}`)
	b := tagFixture("app", "b", 200, v1alpha1.SandboxTemplatePhasePending, `{"v1":"2026-12-08T12:00:00Z"}`)
	deleting := tagFixture("app", "c", 300, v1alpha1.SandboxTemplatePhaseReady, `{"v1":"2026-12-08T13:00:00Z"}`)
	for _, v := range []*v1alpha1.SandboxTemplate{a, b, deleting} {
		createBuildObject(t, c, v)
	}
	require.NoError(t, c.Delete(t.Context(), deleting))
	patches, reads := 0, 0
	i.Cache = cachetest.InterceptClient(i.Cache, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			reads++
			return c.Get(ctx, key, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			patches++
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	for range 2 {
		require.NoError(t, i.RemoveTemplateBuildTags(t.Context(), a.Namespace, "app", []string{"v1"}))
	}
	assert.Equal(t, 2, patches, "only the two live holders need a patch on the first removal")
	assert.Zero(t, reads, "the list already contains each Version")

	annotations := func(v *v1alpha1.SandboxTemplate) map[string]string {
		current := &v1alpha1.SandboxTemplate{}
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), current))
		return current.Annotations
	}
	const key = sandboxtemplate.TemplateTagsAnnotation
	assert.JSONEq(t, `{"v2":"2026-12-08T11:00:00.5Z"}`, annotations(a)[key], "unrelated tags retain their timestamps")
	assert.NotContains(t, annotations(b), key, "the last tag removes the annotation")
	assert.Equal(t, deleting.Annotations[key], annotations(deleting)[key], "deleting Builds are left alone")

	for _, name := range []string{"", "missing"} {
		err := i.RemoveTemplateBuildTags(t.Context(), "default", name, []string{"v2"})
		assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	}
	assert.Contains(t, annotations(a)[key], "v2")
}
