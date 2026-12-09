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
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
)

func readyBuildVersion() *v1alpha1.SandboxTemplate {
	return &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "st-01234567890123456789", UID: types.UID("version-uid"), Generation: 1, CreationTimestamp: metav1.NewTime(time.Unix(100, 0)), Labels: map[string]string{v1alpha1.LabelTemplateName: "app", "scope": "manager"}},
		Spec:       v1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: sandboxtemplate.BuildContainerName, Image: "busybox:1.37"}}}}},
		Status:     v1alpha1.SandboxTemplateStatus{Phase: v1alpha1.SandboxTemplatePhaseReady, ObservedGeneration: 1},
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
			assert.Equal(t, tt.ready, isBuildDeliverable(v))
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

func TestTemplateScopeLabels(t *testing.T) {
	tests := []struct {
		name, namespace, selector string
		want                      map[string]string
		invalid                   bool
	}{
		{name: "empty", want: map[string]string{}},
		{name: "equal and exists", selector: "scope=manager,enabled", want: map[string]string{"scope": "manager", "enabled": "true"}},
		{name: "in", selector: "scope in (b,a)", want: map[string]string{"scope": "a"}},
		{name: "double equals", selector: "scope==manager", want: map[string]string{"scope": "manager"}},
		{name: "negative", selector: "scope!=other,!disabled", want: map[string]string{}},
		{name: "namespace", namespace: "other", invalid: true},
		{name: "syntax", selector: "scope in (", invalid: true},
		{name: "unsatisfiable", selector: "scope=a,scope=b", invalid: true},
		{name: "claimed", selector: v1alpha1.LabelSandboxIsClaimed + "=true", invalid: true},
		{name: "selector requires Version label", selector: v1alpha1.LabelTemplateName + "=app", invalid: true},
		{name: "selector excludes Version label", selector: "!" + v1alpha1.LabelTemplateName, invalid: true},
		{name: "selector excludes another template", selector: v1alpha1.LabelTemplateName + "!=other", want: map[string]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i := &Infra{sandboxNamespace: tt.namespace, sandboxLabelSelector: tt.selector}
			got, err := i.templateScopeLabels("default", "app")
			if tt.invalid {
				assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
			} else {
				require.NoError(t, err)
				tt.want[v1alpha1.LabelTemplateName] = "app"
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

func TestCreateTemplateBuild(t *testing.T) {
	for _, tt := range []struct {
		name, fail string
		code       managererrors.ErrorCode
	}{
		{name: "reservation"},
		{name: "version rejected", fail: "version", code: managererrors.ErrorConflict},
		{name: "scope rejected", fail: "scope", code: managererrors.ErrorUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			i.sandboxLabelSelector = "scope=manager"
			if tt.fail == "scope" {
				i.sandboxNamespace = "elsewhere"
			}
			wc := i.Cache.GetClient().(client.WithWatch)
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(wc, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if version, ok := obj.(*v1alpha1.SandboxTemplate); ok {
						if tt.fail == "version" {
							return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "sandboxtemplates"}, version.Name)
						}
						version.UID = "reserved-uid"
					}
					return c.Create(ctx, obj, opts...)
				},
			})}
			ctx := t.Context()
			b, err := i.CreateTemplateBuild(ctx, infra.CreateTemplateBuildOptions{
				Namespace: "default", Name: "app", BuildID: "st-reserved",
				CPUCount: 2, MemoryMB: 1536, Runtimes: []string{"agent-runtime"},
			})
			if tt.fail != "" {
				require.Error(t, err)
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			assert.False(t, b.Submitted)
			assert.Equal(t, "reserved-uid", b.UID)
			var v v1alpha1.SandboxTemplate
			require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: b.BuildID}, &v))
			assert.Equal(t, "manager", v.Labels["scope"])
			assert.Equal(t, "app", v.Labels[v1alpha1.LabelTemplateName])
			assert.Equal(t, v1alpha1.SandboxTemplateBackendKubernetes, v.Spec.Backend)
			require.Len(t, v.Spec.Template.Spec.Containers, 1)
			container := v.Spec.Template.Spec.Containers[0]
			assert.Empty(t, container.Image)
			assert.Equal(t, int64(2), container.Resources.Requests.Cpu().Value())
			assert.Equal(t, int64(1536*1024*1024), container.Resources.Requests.Memory().Value())
			assert.Equal(t, container.Resources.Requests, container.Resources.Limits)
			assert.Equal(t, []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}}, v.Spec.Runtimes)
			var boxes v1alpha1.SandboxList
			require.NoError(t, c.List(ctx, &boxes))
			assert.Empty(t, boxes.Items, "only the build controller materializes the Sandbox")
		})
	}
}

func TestSubmitTemplateBuild(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(*v1alpha1.SandboxTemplate, *infra.SubmitTemplateBuildOptions)
		patchErr  error
		conflicts int
		code      managererrors.ErrorCode
	}{
		{name: "accept"}, {name: "idempotent", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Template.Spec.Containers[0].Image = o.Image
			v.Spec.BuildOptions = o.BuildOptions.DeepCopy()
			v.Spec.Checkpoint = o.Checkpoint.DeepCopy()
			v.Spec.ArtifactsAcceleration = o.ArtifactsAcceleration.DeepCopy()
			v.Spec.PersistentContents = o.PersistentContents
		}},
		{name: "different definition", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Template.Spec.Containers[0].Image = "other:1"
		}, code: managererrors.ErrorConflict},
		{name: "runtime mismatch", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) { o.Runtimes = []string{"other"} }, code: managererrors.ErrorConflict},
		{name: "matching runtimes", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			o.Runtimes = []string{"agent-runtime"}
		}},
		{name: "nil pod", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) { v.Spec.Template = nil }, code: managererrors.ErrorBadRequest},
		{name: "missing container", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Template.Spec.Containers[0].Name = "other"
		}, code: managererrors.ErrorBadRequest},
		{name: "conflict retry", conflicts: 1}, {name: "conflict exhausted", conflicts: 100, code: managererrors.ErrorUnavailable},
		{name: "write failure", patchErr: apierrors.NewServiceUnavailable("unavailable"), code: managererrors.ErrorUnavailable},
		{name: "wrong template", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) { o.Name = "other" }, code: managererrors.ErrorNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			v.Status = v1alpha1.SandboxTemplateStatus{}
			v.Spec.Template.Spec.Containers[0].Image = ""
			v.Spec.Runtimes = []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}}
			o := infra.SubmitTemplateBuildOptions{Namespace: v.Namespace, Name: "app", BuildID: v.Name, Image: "busybox:1.37", BuildOptions: &v1alpha1.SandboxTemplateBuildOptions{Steps: []v1alpha1.TemplateBuildStep{{}}}, Checkpoint: &v1alpha1.CheckpointStrategy{Enable: true}, ArtifactsAcceleration: &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}, PersistentContents: []string{v1alpha1.PersistentContentFilesystem}}
			if tt.mutate != nil {
				tt.mutate(v, &o)
			}
			require.NoError(t, c.Create(t.Context(), v))
			calls := 0
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(i.Cache.GetClient().(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				calls++
				if calls <= tt.conflicts {
					return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name, errors.New("changed"))
				}
				if tt.patchErr != nil {
					return tt.patchErr
				}
				return c.Patch(ctx, obj, p, opts...)
			}})}
			b, err := i.SubmitTemplateBuild(t.Context(), o)
			if tt.code != "" {
				require.Error(t, err)
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			assert.True(t, b.Submitted)
			var got v1alpha1.SandboxTemplate
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), &got))
			assert.Equal(t, o.Image, got.Spec.Template.Spec.Containers[0].Image)
			assert.Equal(t, o.BuildOptions, got.Spec.BuildOptions)
			assert.Equal(t, o.Checkpoint, got.Spec.Checkpoint)
			assert.Equal(t, o.ArtifactsAcceleration, got.Spec.ArtifactsAcceleration)
			assert.Equal(t, o.PersistentContents, got.Spec.PersistentContents)
			if tt.name == "idempotent" {
				assert.Zero(t, calls)
			}
			if tt.conflicts > 0 {
				assert.Equal(t, tt.conflicts+1, calls)
			}
		})
	}
}

func draftSibling(name string, created int64, mutate func(*v1alpha1.SandboxTemplate)) *v1alpha1.SandboxTemplate {
	v := readyBuildVersion()
	v.Name = name
	v.UID = types.UID(name + "-uid")
	v.CreationTimestamp = metav1.NewTime(time.Unix(created, 0))
	v.Status = v1alpha1.SandboxTemplateStatus{}
	v.Spec.Template.Spec.Containers[0].Image = ""
	if mutate != nil {
		mutate(v)
	}
	return v
}

func TestSupersedeTemplateBuilds(t *testing.T) {
	i, c := NewTestInfra(t)
	keep := draftSibling("st-keep0000000000000000000", 400, nil)
	older := draftSibling("st-old00000000000000000000", 100, nil)
	initializing := draftSibling("st-initializing", 150, func(v *v1alpha1.SandboxTemplate) {
		v.Status.Phase = v1alpha1.SandboxTemplatePhaseInitializing
	})
	sameSecond := draftSibling("st-same0000000000000000000", 400, nil)
	newer := draftSibling("st-new00000000000000000000", 500, nil)
	submitted := draftSibling("st-sub000000000000000000000", 200, func(v *v1alpha1.SandboxTemplate) { v.Spec.Template.Spec.Containers[0].Image = "busybox:1.37" })
	ready := draftSibling("st-ready00000000000000000000", 300, func(v *v1alpha1.SandboxTemplate) {
		v.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
		v.Status.Phase = v1alpha1.SandboxTemplatePhaseReady
	})
	deleting := draftSibling("st-deleting000000000000000000", 50, func(v *v1alpha1.SandboxTemplate) {
		v.Finalizers = []string{"keep"}
	})
	failed := draftSibling("st-failed0000000000000000000", 60, func(v *v1alpha1.SandboxTemplate) { v.Status.Phase = v1alpha1.SandboxTemplatePhaseFailed })
	for _, v := range []*v1alpha1.SandboxTemplate{keep, older, initializing, sameSecond, newer, submitted, ready, deleting, failed} {
		require.NoError(t, c.Create(t.Context(), v))
	}
	require.NoError(t, c.Status().Update(t.Context(), initializing))
	require.NoError(t, c.Delete(t.Context(), deleting))
	opts := infra.SupersedeTemplateBuildsOptions{Namespace: "default", Name: "app", KeepBuildID: keep.Name}
	require.NoError(t, i.SupersedeTemplateBuilds(t.Context(), opts))
	var got v1alpha1.SandboxTemplate
	// Supersession requests the Draft's deletion; the fake client removes it
	// outright, while production keeps it Terminating until the
	// ownerReference garbage collection releases its build sandbox.
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(older), &got)), "superseded Draft must be deleted")
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(initializing), &got)), "superseded Initializing Draft must be deleted")
	for _, untouched := range []*v1alpha1.SandboxTemplate{keep, sameSecond, newer, submitted, ready, deleting, failed} {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(untouched), &got))
		assert.Equal(t, untouched.Status.Phase, got.Status.Phase, untouched.Name)
		assert.Empty(t, got.Status.Conditions, untouched.Name)
	}
	// A repeated supersede is idempotent: the Draft is already gone.
	require.NoError(t, i.SupersedeTemplateBuilds(t.Context(), opts))
	require.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKeyFromObject(older), &got)))
	// An older reserve request can finish after the newer one that superseded it:
	// its own Draft is already deleted, so its supersede scan fails instead of
	// touching the newer Builds.
	opts.KeepBuildID = older.Name
	require.Error(t, i.SupersedeTemplateBuilds(t.Context(), opts))
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(keep), &got))
	assert.Empty(t, got.Status.Phase)
}

func TestSupersededDraftSubmittedDuringDelete(t *testing.T) {
	i, c := NewTestInfra(t)
	v := draftSibling("st-older000000000000000000", 100, nil)
	require.NoError(t, c.Create(t.Context(), v))
	calls := 0
	i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			calls++
			current := &v1alpha1.SandboxTemplate{}
			require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), current))
			current.Spec.Template.Spec.Containers[0].Image = "busybox:1.37"
			require.NoError(t, c.Update(ctx, current))
			return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name, errors.New("concurrent submission"))
		},
	})}
	require.NoError(t, i.deleteSupersededDraft(t.Context(), v))
	assert.Equal(t, 1, calls, "the retry must not delete the submitted Version")
	current := &v1alpha1.SandboxTemplate{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), current))
	assert.True(t, sandboxtemplate.IsSubmitted(current))
	assert.Nil(t, current.DeletionTimestamp)
}

func TestSubmitTemplateBuildSupersession(t *testing.T) {
	for _, tt := range []struct {
		name    string
		self    func(*v1alpha1.SandboxTemplate)
		sibling *v1alpha1.SandboxTemplate
		code    managererrors.ErrorCode
	}{
		{name: "newer unsubmitted sibling", sibling: draftSibling("st-newer000000000000000000", 200, nil), code: managererrors.ErrorConflict},
		{name: "newer submitted sibling", sibling: draftSibling("st-newer000000000000000000", 200, func(v *v1alpha1.SandboxTemplate) { v.Spec.Template.Spec.Containers[0].Image = "busybox:1.37" })},
		{name: "equal timestamp not superseding", sibling: draftSibling("st-zzzzzzzzzzzzzzzzzzz9", 100, nil)},
		{name: "terminal failed draft", self: func(v *v1alpha1.SandboxTemplate) { v.Status.Phase = v1alpha1.SandboxTemplatePhaseFailed }, code: managererrors.ErrorConflict},
		{name: "unexpected ready draft", self: func(v *v1alpha1.SandboxTemplate) { v.Status.Phase = v1alpha1.SandboxTemplatePhaseReady }, code: managererrors.ErrorConflict},
		{name: "initializing draft", self: func(v *v1alpha1.SandboxTemplate) { v.Status.Phase = v1alpha1.SandboxTemplatePhaseInitializing }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			v.Status = v1alpha1.SandboxTemplateStatus{}
			v.Spec.Template.Spec.Containers[0].Image = ""
			v.Spec.Runtimes = []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}}
			if tt.self != nil {
				tt.self(v)
			}
			require.NoError(t, c.Create(t.Context(), v))
			if tt.sibling != nil {
				require.NoError(t, c.Create(t.Context(), tt.sibling))
			}
			_, err := i.SubmitTemplateBuild(t.Context(), infra.SubmitTemplateBuildOptions{Namespace: v.Namespace, Name: "app", BuildID: v.Name, Image: "busybox:1.37"})
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestGetAndResolveTemplateBuild(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*v1alpha1.SandboxTemplate)
		getName string
		code    managererrors.ErrorCode
	}{
		{name: "named", getName: "app"}, {name: "build scoped"}, {name: "wrong name", getName: "other", code: managererrors.ErrorNotFound}, {name: "not a build", mutate: func(v *v1alpha1.SandboxTemplate) { delete(v.Labels, v1alpha1.LabelTemplateName) }, code: managererrors.ErrorNotFound}, {name: "deleting", mutate: func(v *v1alpha1.SandboxTemplate) {
			now := metav1.Now()
			v.DeletionTimestamp = &now
			v.Finalizers = []string{"keep"}
		}, code: managererrors.ErrorNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			if tt.mutate != nil {
				tt.mutate(v)
			}
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
			if tt.name == "deleting" {
				require.NoError(t, c.Delete(t.Context(), v))
			}
			b, err := i.GetTemplateBuild(t.Context(), infra.GetTemplateBuildOptions{Namespace: v.Namespace, Name: tt.getName, BuildID: v.Name})
			if tt.code != "" {
				require.Error(t, err)
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, v.Name, b.BuildID)
			resolved, err := i.ResolveTemplateBuild(t.Context(), infra.ResolveTemplateBuildOptions{Namespace: v.Namespace, BuildID: v.Name})
			require.NoError(t, err)
			require.NotNil(t, resolved)
			assert.Equal(t, b, *resolved)
		})
	}
	t.Run("latest ready and tie break", func(t *testing.T) {
		i, c := NewTestInfra(t)
		for _, name := range []string{"a", "b", "pending"} {
			v := readyBuildVersion()
			v.Name = name
			if name == "pending" {
				v.CreationTimestamp = metav1.NewTime(time.Unix(200, 0))
				v.Status.Phase = v1alpha1.SandboxTemplatePhasePending
			}
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
		}
		b, err := i.ResolveTemplateBuild(t.Context(), infra.ResolveTemplateBuildOptions{Namespace: "default", Name: "app"})
		require.NoError(t, err)
		require.NotNil(t, b)
		assert.Equal(t, "b", b.BuildID)
		b, err = i.ResolveTemplateBuild(t.Context(), infra.ResolveTemplateBuildOptions{Namespace: "default", Name: "absent"})
		require.NoError(t, err)
		assert.Nil(t, b)
		b, err = i.ResolveTemplateBuild(t.Context(), infra.ResolveTemplateBuildOptions{Namespace: "default", BuildID: "missing"})
		require.NoError(t, err)
		assert.Nil(t, b)
		_, err = i.ResolveTemplateBuild(t.Context(), infra.ResolveTemplateBuildOptions{Namespace: "default", BuildID: "pending"})
		assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	})
	t.Run("only pending", func(t *testing.T) {
		i, c := NewTestInfra(t)
		v := readyBuildVersion()
		v.Status.Phase = v1alpha1.SandboxTemplatePhasePending
		require.NoError(t, c.Create(t.Context(), v))
		require.NoError(t, c.Status().Update(t.Context(), v))
		_, err := i.ResolveTemplateBuild(t.Context(), infra.ResolveTemplateBuildOptions{Namespace: "default", Name: "app"})
		assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	})
}

func TestTemplateBuildReadErrors(t *testing.T) {
	for _, tt := range []struct {
		name             string
		misses           int
		getErr, listErr  error
		cancel, notBuild bool
		code             managererrors.ErrorCode
	}{
		{name: "informer lag", misses: 1}, {name: "missing", misses: 100, code: managererrors.ErrorNotFound}, {name: "get unavailable", getErr: apierrors.NewServiceUnavailable("unavailable"), code: managererrors.ErrorUnavailable}, {name: "canceled", cancel: true, code: managererrors.ErrorUnavailable}, {name: "list unavailable", listErr: apierrors.NewServiceUnavailable("unavailable"), code: managererrors.ErrorUnavailable}, {name: "ordinary template", notBuild: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			if tt.notBuild {
				delete(v.Labels, v1alpha1.LabelTemplateName)
			}
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
			gets := 0
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(i.Cache.GetClient().(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					gets++
					if tt.getErr != nil {
						return tt.getErr
					}
					if gets <= tt.misses {
						return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, key.Name)
					}
					return c.Get(ctx, key, obj, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if tt.listErr != nil {
						return tt.listErr
					}
					return c.List(ctx, list, opts...)
				},
			})}
			ctx := t.Context()
			if tt.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if tt.listErr != nil {
				_, err := i.ResolveTemplateBuild(ctx, infra.ResolveTemplateBuildOptions{Namespace: v.Namespace, Name: "app"})
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			if tt.notBuild {
				b, err := i.ResolveTemplateBuild(ctx, infra.ResolveTemplateBuildOptions{Namespace: v.Namespace, BuildID: v.Name})
				require.NoError(t, err)
				assert.Nil(t, b)
				return
			}
			_, err := i.GetTemplateBuild(ctx, infra.GetTemplateBuildOptions{Namespace: v.Namespace, BuildID: v.Name})
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			} else {
				require.NoError(t, err)
				assert.Equal(t, 2, gets)
			}
			if tt.getErr != nil {
				_, err = i.ResolveTemplateBuild(ctx, infra.ResolveTemplateBuildOptions{Namespace: v.Namespace, BuildID: v.Name})
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			}
		})
	}
	t.Run("submit canceled", func(t *testing.T) {
		i, _ := NewTestInfra(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := i.SubmitTemplateBuild(ctx, infra.SubmitTemplateBuildOptions{Namespace: "default", BuildID: "missing"})
		assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
	})
}

func TestTemplateBuildDeliveryFence(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*infra.TemplateBuild)
		patchErr error
		code     managererrors.ErrorCode
		retry    bool
	}{
		{name: "missing version", mutate: func(b *infra.TemplateBuild) { b.BuildID = "missing" }, code: managererrors.ErrorNotFound},
		{name: "stale version", code: managererrors.ErrorNotFound},
		{name: "ready"}, {name: "uid changed", mutate: func(b *infra.TemplateBuild) { b.UID = "other" }, code: managererrors.ErrorNotFound}, {name: "name changed", mutate: func(b *infra.TemplateBuild) { b.Name = "other" }, code: managererrors.ErrorNotFound}, {name: "artifact changed", mutate: func(b *infra.TemplateBuild) { b.CheckpointID = "other" }, code: managererrors.ErrorNotFound},
		{name: "unavailable", patchErr: apierrors.NewServiceUnavailable("unavailable"), code: managererrors.ErrorUnavailable},
		{name: "conflict", patchErr: apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, "build", errors.New("changed")), retry: true}, {name: "deleted", patchErr: apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, "build"), code: managererrors.ErrorNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
			b := templateBuildFromVersion(v)
			if tt.name == "stale version" {
				v.Generation++
				require.NoError(t, c.Update(t.Context(), v))
			}
			if tt.mutate != nil {
				tt.mutate(&b)
			}
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(i.Cache.GetClient().(client.WithWatch), interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
				if tt.patchErr != nil {
					return tt.patchErr
				}
				return c.Patch(ctx, obj, p, opts...)
			}})}
			err := fenceTemplateBuild(t.Context(), i.Cache.GetClient(), &b)
			if tt.name == "missing version" || tt.name == "stale version" {
				_, coldErr := newSandboxFromTemplateBuild(t.Context(), &b, "", i.Cache)
				assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(coldErr))
			}
			if tt.retry {
				assert.ErrorAs(t, err, &claim.RetriableError{})
			} else if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			} else {
				require.NoError(t, err)
			}
		})
	}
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
			v := readyBuildVersion()
			v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
			b := templateBuildFromVersion(v)
			cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "artifact", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}}, Status: v1alpha1.CheckpointStatus{CheckpointId: "cp-id", Phase: v1alpha1.CheckpointSucceeded}}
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
	v := readyBuildVersion()
	v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
	require.NoError(t, c.Create(t.Context(), v))
	require.NoError(t, c.Status().Update(t.Context(), v))
	b := templateBuildFromVersion(v)
	cp := &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "other", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}},
		Status:     v1alpha1.CheckpointStatus{CheckpointId: "cp-id", Phase: v1alpha1.CheckpointSucceeded},
	}
	require.NoError(t, c.Create(t.Context(), cp))
	require.NoError(t, c.Status().Update(t.Context(), cp))
	opts := infra.CloneSandboxOptions{Namespace: v.Namespace, CheckPointID: b.CheckpointID, TemplateBuild: &b, SkipWaitCheckpoint: true}
	_, _, _, err := findCheckpointAndTemplateById(t.Context(), opts, i.Cache, CloneAttemptMetrics{})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err), "a different object with the same backend ID is not the published artifact")
	cp = cp.DeepCopy()
	cp.Name, cp.ResourceVersion, cp.UID = "artifact", "", ""
	require.NoError(t, c.Create(t.Context(), cp))
	require.NoError(t, c.Status().Update(t.Context(), cp))
	template, got, _, err := findCheckpointAndTemplateById(t.Context(), opts, i.Cache, CloneAttemptMetrics{})
	require.NoError(t, err)
	assert.Equal(t, v.Name, template.Name)
	assert.Equal(t, "artifact", got.Name)
}

func TestTemplateBuildSandboxExclusions(t *testing.T) {
	i, _ := NewTestInfra(t)
	v := readyBuildVersion()
	reserved := createTestSandbox("reserved", "user", v1alpha1.SandboxRunning, true)
	reserved.UID = "reserved-uid"
	reserved.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}
	delivered := createTestSandbox("delivered", "user", v1alpha1.SandboxRunning, true)
	delivered.UID = "delivered-uid"
	got := i.asSandboxes([]*v1alpha1.Sandbox{reserved, delivered})
	require.Len(t, got, 1)
	_, ok := quotaSnapshotFromSandbox(reserved)
	assert.False(t, ok)
	_, ok = quotaSnapshotFromSandbox(delivered)
	assert.True(t, ok)
}

func TestTemplateBuildPreCreateFenceClassification(t *testing.T) {
	for _, path := range []string{"claim", "clone"} {
		for _, failure := range []string{"not found", "conflict", "conflict retry"} {
			t.Run(path+"/"+failure, func(t *testing.T) {
				i, c := NewTestInfra(t)
				v := readyBuildVersion()
				if path == "clone" {
					v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
				}
				require.NoError(t, c.Create(t.Context(), v))
				require.NoError(t, c.Status().Update(t.Context(), v))
				b := templateBuildFromVersion(v)
				if path == "clone" {
					cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "artifact", UID: "cp-uid", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}}, Status: v1alpha1.CheckpointStatus{CheckpointId: "cp-id", Phase: v1alpha1.CheckpointSucceeded}}
					require.NoError(t, c.Create(t.Context(), cp))
					require.NoError(t, c.Status().Update(t.Context(), cp))
				}
				patches, creates, releases := 0, 0, 0
				i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(i.Cache.GetClient().(client.WithWatch), interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*v1alpha1.SandboxTemplate); ok {
							patches++
							if failure == "conflict retry" && patches == 2 {
								return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name)
							}
							if patches == 1 {
								if failure == "not found" {
									return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name)
								}
								return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name, errors.New("changed"))
							}
						}
						return c.Patch(ctx, obj, p, opts...)
					},
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*v1alpha1.Sandbox); ok {
							creates++
						}
						return c.Create(ctx, obj, opts...)
					},
				})}
				admission := &infra.SandboxAdmission{Acquire: func(context.Context, string, infra.SandboxResource) error { return nil }, Release: func(context.Context, string) error { releases++; return nil }}
				var err error
				if path == "claim" {
					options := claim.Options{Namespace: v.Namespace, Template: "app", User: "user", TemplateBuild: &b, Admission: admission}
					if failure == "conflict retry" {
						var metrics infra.ClaimMetrics
						_, metrics, err = i.ClaimSandbox(t.Context(), infra.ClaimSandboxOptions{Options: options})
						assert.Equal(t, 1, metrics.Retries)
					} else {
						opts, validationErr := claim.ValidateAndInitClaimOptions(options)
						require.NoError(t, validationErr)
						opts = withBuildClaimHooks(opts, i.Cache)
						_, _, err = claim.TryClaimSandbox(t.Context(), opts, &i.pickCache, i.Cache, i.claimLockChannel, i.createLimiter)
					}
				} else {
					opts, e := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{Namespace: v.Namespace, CheckPointID: "cp-id", User: "user", TemplateBuild: &b, Admission: admission})
					require.NoError(t, e)
					if failure == "conflict retry" {
						var metrics infra.CloneMetrics
						_, metrics, err = i.CloneSandbox(t.Context(), opts)
						assert.NotZero(t, metrics.Total)
					} else {
						_, _, err = CloneSandbox(t.Context(), opts, i.Cache)
					}
				}
				require.Error(t, err)
				if failure == "conflict retry" {
					assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
					assert.Equal(t, 2, patches)
					assert.Zero(t, creates)
					assert.Equal(t, 2, releases)
					return
				}
				assert.True(t, claim.IsSandboxCreateNotAttempted(err))
				assert.Equal(t, 1, patches)
				assert.Zero(t, creates)
				assert.Equal(t, 1, releases)
				if failure == "not found" {
					assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
					if path == "claim" {
						assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(buildClaimError(err, nil, nil)))
					} else {
						assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(buildCloneError(err)))
					}
				} else {
					assert.ErrorAs(t, err, &claim.RetriableError{})
				}
			})
		}
	}
}

func TestTemplateBuildPostCreateFenceCleanup(t *testing.T) {
	for _, path := range []string{"claim", "clone"} {
		t.Run(path, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			if path == "clone" {
				v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
			}
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
			b := templateBuildFromVersion(v)
			if path == "clone" {
				cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "artifact", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}}, Status: v1alpha1.CheckpointStatus{CheckpointId: "cp-id", Phase: v1alpha1.CheckpointSucceeded}}
				require.NoError(t, c.Create(t.Context(), cp))
				require.NoError(t, c.Status().Update(t.Context(), cp))
			}
			patches, creates := 0, 0
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(i.Cache.GetClient().(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*v1alpha1.SandboxTemplate); ok {
						patches++
						if patches == 2 {
							return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name)
						}
					}
					return c.Patch(ctx, obj, p, opts...)
				},
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*v1alpha1.Sandbox); ok {
						creates++
						obj.SetName("delivered")
						obj.SetUID("delivery-uid")
					}
					return c.Create(ctx, obj, opts...)
				},
			})}
			zero := time.Duration(0)
			var err error
			if path == "claim" {
				o, e := claim.ValidateAndInitClaimOptions(claim.Options{Namespace: v.Namespace, Template: "app", User: "user", TemplateBuild: &b, ReserveFailedSandboxFor: &zero})
				require.NoError(t, e)
				o = withBuildClaimHooks(o, i.Cache)
				_, _, err = claim.TryClaimSandbox(t.Context(), o, &i.pickCache, i.Cache, i.claimLockChannel, i.createLimiter)
			} else {
				o, e := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{Namespace: v.Namespace, User: "user", CheckPointID: "cp-id", TemplateBuild: &b, ReserveFailedSandboxFor: &zero})
				require.NoError(t, e)
				_, _, err = CloneSandbox(t.Context(), o, i.Cache)
			}
			assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
			assert.Equal(t, 2, patches)
			assert.Equal(t, 1, creates)
			assert.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKey{Namespace: v.Namespace, Name: "delivered"}, &v1alpha1.Sandbox{})))
		})
	}
}

func TestTemplateBuildMaterialization(t *testing.T) {
	tests := []struct {
		name               string
		captured, override bool
	}{{name: "static"}, {name: "checkpoint skips init without inheriting build token", captured: true}, {name: "fresh init", captured: true, override: true}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			if tt.captured {
				v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
			}
			require.NoError(t, c.Create(t.Context(), v))
			require.NoError(t, c.Status().Update(t.Context(), v))
			b := templateBuildFromVersion(v)
			var sbx *claim.Sandbox
			var err error
			if !tt.captured {
				sbx, err = newSandboxFromTemplateBuild(t.Context(), &b, "", i.Cache)
				require.NoError(t, err)
				_, exists := sbx.Annotations[v1alpha1.AnnotationRestoreFrom]
				assert.False(t, exists)
			} else {
				buildInit := config.InitRuntimeOptions{AccessToken: "build-runtime-token", EnvVars: map[string]string{"BUILD": "1"}}
				raw, e := json.Marshal(buildInit)
				require.NoError(t, e)
				cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)},
					Annotations:     map[string]string{v1alpha1.AnnotationInitRuntimeRequest: string(raw)},
				}}
				opts := infra.CloneSandboxOptions{TemplateBuild: &b, CheckPointID: "cp-id"}
				if tt.override {
					opts.InitRuntime = &config.InitRuntimeOptions{AccessToken: "fresh", EnvVars: map[string]string{"NEW": "2"}}
				}
				var init *config.InitRuntimeOptions
				var prepared *Sandbox
				prepared, init, err = prepareSandboxFromCheckpoint(t.Context(), opts, v, cp, i.Cache)
				require.NoError(t, err)
				sbx = claim.NewSandbox(prepared.Sandbox, i.Cache)
				token := sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken]
				assert.NotEmpty(t, token)
				assert.NotEqual(t, buildInit.AccessToken, token, "upload credentials must not authorize the delivered Sandbox")
				if tt.override {
					assert.Equal(t, opts.InitRuntime, init)
					var saved config.InitRuntimeOptions
					require.NoError(t, json.Unmarshal([]byte(sbx.Annotations[v1alpha1.AnnotationInitRuntimeRequest]), &saved))
					assert.Equal(t, *opts.InitRuntime, saved)
					assert.Equal(t, opts.InitRuntime.AccessToken, token)
				} else {
					assert.Nil(t, init)
					assert.NotContains(t, sbx.Annotations, v1alpha1.AnnotationInitRuntimeRequest)
				}
				assert.Equal(t, "cp-id", sbx.Annotations[v1alpha1.AnnotationRestoreFrom])
			}
			assert.Equal(t, "sbx-01234567890123456789-", sbx.GenerateName)
			assert.Equal(t, "manager", sbx.Labels["scope"])
			assert.Equal(t, "app", sbx.Labels[v1alpha1.LabelSandboxTemplate])
			assert.NotContains(t, sbx.Labels, v1alpha1.LabelTemplateName)
			assert.Empty(t, sbx.OwnerReferences)
			assert.Equal(t, "busybox:1.37", sbx.Spec.Template.Spec.Containers[0].Image)
			assert.Equal(t, "app", v.Labels[v1alpha1.LabelTemplateName])
		})
	}
	t.Run("captured cannot claim", func(t *testing.T) {
		i, _ := NewTestInfra(t)
		_, err := newSandboxFromTemplateBuild(t.Context(), &infra.TemplateBuild{CheckpointID: "cp-id"}, "", i.Cache)
		assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
	})
}

func TestTemplateError(t *testing.T) {
	gr := schema.GroupResource{Resource: "sandboxtemplates"}
	tests := []struct {
		name string
		err  error
		code managererrors.ErrorCode
	}{
		{"not found", apierrors.NewNotFound(gr, "v"), managererrors.ErrorNotFound}, {"exists", apierrors.NewAlreadyExists(gr, "v"), managererrors.ErrorConflict}, {"conflict", apierrors.NewConflict(gr, "v", errors.New("changed")), managererrors.ErrorConflict}, {"bad request", apierrors.NewBadRequest("invalid"), managererrors.ErrorBadRequest}, {"invalid", apierrors.NewInvalid(v1alpha1.SandboxTemplateControllerKind.GroupKind(), "v", nil), managererrors.ErrorBadRequest}, {"unavailable", errors.New("transport"), managererrors.ErrorUnavailable},
		{"classified conflict", managererrors.NewError(managererrors.ErrorConflict, "identity changed"), managererrors.ErrorConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := templateError(tt.err, "operation %s", "v")
			assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			assert.ErrorIs(t, err, tt.err)
			assert.Contains(t, err.Error(), "operation v")
		})
	}
}
