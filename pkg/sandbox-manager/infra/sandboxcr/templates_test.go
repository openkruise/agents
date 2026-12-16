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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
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
			key := client.ObjectKey{Namespace: "default", Name: "st-reserved"}
			err := i.CreateTemplateBuild(ctx, infra.CreateTemplateBuildOptions{
				Namespace: key.Namespace, Name: "app", BuildID: key.Name,
				CPUCount: 2, MemoryMB: 1536, Runtimes: []string{"agent-runtime"},
			})
			if tt.fail != "" {
				require.Error(t, err)
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			var v v1alpha1.SandboxTemplate
			require.NoError(t, c.Get(ctx, key, &v))
			assert.Equal(t, types.UID("reserved-uid"), v.UID)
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
	wantSteps := []v1alpha1.TemplateBuildStep{
		{Command: &v1alpha1.TemplateBuildCommand{Command: "echo ready", User: "worker", Cwd: "/work", Env: map[string]string{"A": "1"}}},
		{Copy: &v1alpha1.TemplateBuildCopy{Src: "src", Dest: "/work/", User: "worker", Mode: ptr.To(int32(0755)), FilesHash: strings.Repeat("a", 64)}},
	}
	tests := []struct {
		name      string
		mutate    func(*v1alpha1.SandboxTemplate, *infra.SubmitTemplateBuildOptions)
		patchErr  error
		conflicts int
		code      managererrors.ErrorCode
	}{
		{name: "accept"}, {name: "idempotent", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Template.Spec.Containers[0].Image = o.Image
			v.Spec.Runtimes = append(v.Spec.Runtimes, v1alpha1.RuntimeConfig{Name: "custom"})
			o.Runtimes = []string{"custom", "agent-runtime"}
			v.Spec.BuildOptions = &v1alpha1.SandboxTemplateBuildOptions{Steps: wantSteps}
			v.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
			v.Spec.ArtifactsAcceleration = &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}
			v.Spec.PersistentContents = []string{v1alpha1.PersistentContentFilesystem}
		}},
		{name: "different definition", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Template.Spec.Containers[0].Image = "other:1"
		}, code: managererrors.ErrorConflict},
		{name: "runtime mismatch", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) { o.Runtimes = []string{"other"} }, code: managererrors.ErrorConflict},
		{name: "runtime missing", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Runtimes = append(v.Spec.Runtimes, v1alpha1.RuntimeConfig{Name: "custom"})
			o.Runtimes = []string{"agent-runtime"}
		}, code: managererrors.ErrorConflict},
		{name: "runtime multiplicity changed", mutate: func(v *v1alpha1.SandboxTemplate, o *infra.SubmitTemplateBuildOptions) {
			v.Spec.Runtimes = []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "custom"}, {Name: "custom"}}
			o.Runtimes = []string{"custom", "agent-runtime", "agent-runtime"}
		}, code: managererrors.ErrorConflict},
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
			o := infra.SubmitTemplateBuildOptions{
				Namespace: v.Namespace, Name: "app", BuildID: v.Name, Image: "busybox:1.37",
				Steps: []sandboxtemplate.BuildStep{
					{Command: &sandboxtemplate.BuildCommand{Command: "echo ready", User: "worker", Cwd: "/work", Env: map[string]string{"A": "1"}}},
					{Copy: &sandboxtemplate.BuildCopy{Src: "src", Dest: "/work/", User: "worker", Mode: ptr.To(int32(0755)), FilesHash: strings.Repeat("a", 64)}},
				},
				CaptureFilesystem: true, AccelerateArtifacts: true,
			}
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
			err := i.SubmitTemplateBuild(t.Context(), o)
			if tt.code != "" {
				require.Error(t, err)
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			var got v1alpha1.SandboxTemplate
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), &got))
			assert.Equal(t, o.Image, got.Spec.Template.Spec.Containers[0].Image)
			assert.Equal(t, v.Spec.Runtimes, got.Spec.Runtimes)
			assert.Equal(t, &v1alpha1.SandboxTemplateBuildOptions{Steps: wantSteps}, got.Spec.BuildOptions)
			assert.Equal(t, &v1alpha1.CheckpointStrategy{Enable: true}, got.Spec.Checkpoint)
			assert.Equal(t, &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}, got.Spec.ArtifactsAcceleration)
			assert.Equal(t, []string{v1alpha1.PersistentContentFilesystem}, got.Spec.PersistentContents)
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
			err := i.SubmitTemplateBuild(t.Context(), infra.SubmitTemplateBuildOptions{Namespace: v.Namespace, Name: "app", BuildID: v.Name, Image: "busybox:1.37"})
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestGetAndFindReadyTemplateBuild(t *testing.T) {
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
			resolved, err := i.FindReadyTemplateBuild(t.Context(), v.Namespace, v.Name)
			require.NoError(t, err)
			require.NotNil(t, resolved)
			assert.Equal(t, b, *resolved)
		})
	}
	t.Run("pending", func(t *testing.T) {
		i, c := NewTestInfra(t)
		v := readyBuildVersion()
		v.Status.Phase = v1alpha1.SandboxTemplatePhasePending
		require.NoError(t, c.Create(t.Context(), v))
		require.NoError(t, c.Status().Update(t.Context(), v))
		b, err := i.FindReadyTemplateBuild(t.Context(), v.Namespace, v.Name)
		assert.Nil(t, b)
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
				_, err := i.ListTemplateBuildCandidates(ctx, v.Namespace, "app")
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			if tt.notBuild {
				b, err := i.FindReadyTemplateBuild(ctx, v.Namespace, v.Name)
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
				_, err = i.FindReadyTemplateBuild(ctx, v.Namespace, v.Name)
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			}
			if tt.misses > 0 {
				gets = 0
				b, err := i.FindReadyTemplateBuild(ctx, v.Namespace, v.Name)
				require.NoError(t, err)
				assert.Nil(t, b)
				assert.Equal(t, 1, gets)
			}
		})
	}
	t.Run("submit canceled", func(t *testing.T) {
		i, _ := NewTestInfra(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := i.SubmitTemplateBuild(ctx, infra.SubmitTemplateBuildOptions{Namespace: "default", BuildID: "missing"})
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
	opts := infra.CloneSandboxOptions{Namespace: v.Namespace, CheckPointID: b.CheckpointID, TemplateBuild: &b}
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

	v.Status.Artifacts[0].Name = ""
	require.NoError(t, c.Status().Update(t.Context(), v))
	_, _, _, err = findCheckpointAndTemplateById(t.Context(), opts, i.Cache, CloneAttemptMetrics{})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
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

func createDeliveryBuild(t *testing.T, c client.Client, captured bool) *v1alpha1.SandboxTemplate {
	t.Helper()
	v := readyBuildVersion()
	if captured {
		v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
	}
	require.NoError(t, c.Create(t.Context(), v))
	require.NoError(t, c.Status().Update(t.Context(), v))
	if captured {
		cp := &v1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "artifact", UID: "cp-uid", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(v, v1alpha1.SandboxTemplateControllerKind)}},
			Status:     v1alpha1.CheckpointStatus{CheckpointId: "cp-id", Phase: v1alpha1.CheckpointSucceeded},
		}
		require.NoError(t, c.Create(t.Context(), cp))
		require.NoError(t, c.Status().Update(t.Context(), cp))
	}
	return v
}

type deliveryFenceWrites struct {
	patches int
	creates int
}

func interceptDeliveryFenceWrites(i *Infra, patchFailures ...error) *deliveryFenceWrites {
	writes := &deliveryFenceWrites{}
	i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(i.Cache.GetClient().(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*v1alpha1.SandboxTemplate); ok {
				attempt := writes.patches
				writes.patches++
				if attempt < len(patchFailures) && patchFailures[attempt] != nil {
					return patchFailures[attempt]
				}
			}
			return c.Patch(ctx, obj, p, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*v1alpha1.Sandbox); ok {
				writes.creates++
				obj.SetName("delivered")
				obj.SetUID("delivery-uid")
			}
			return c.Create(ctx, obj, opts...)
		},
	})}
	return writes
}

func exerciseTemplateDelivery(t *testing.T, i *Infra, build *infra.TemplateBuild, admission *infra.SandboxAdmission, reserveFor *time.Duration, retry bool) error {
	t.Helper()
	ctx := t.Context()
	if build.CheckpointID != "" {
		opts, err := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{
			Namespace: build.Namespace, CheckPointID: build.CheckpointID, User: "user",
			TemplateBuild: build, Admission: admission, ReserveFailedSandboxFor: reserveFor,
		})
		require.NoError(t, err)
		if retry {
			_, metrics, err := i.CloneSandbox(ctx, opts)
			assert.NotZero(t, metrics.Total)
			return err
		}
		_, _, err = CloneSandbox(ctx, opts, i.Cache)
		return err
	}
	opts := claim.Options{
		Namespace: build.Namespace, Template: build.Name, User: "user",
		Admission: admission, ReserveFailedSandboxFor: reserveFor,
	}
	if retry {
		_, metrics, err := i.ClaimSandbox(ctx, infra.ClaimSandboxOptions{Options: opts, TemplateBuild: build})
		assert.Equal(t, 1, metrics.Retries)
		return err
	}
	opts, err := claim.ValidateAndInitClaimOptions(opts)
	require.NoError(t, err)
	_, _, err = claim.TryClaimSandbox(ctx, withBuildClaimHooks(opts, *build, i.Cache), &i.pickCache, i.Cache, i.claimLockChannel, i.createLimiter)
	return err
}

func TestTemplateBuildDeliveryFenceLifecycle(t *testing.T) {
	resource := schema.GroupResource{Resource: "sandboxtemplates"}
	notFound := apierrors.NewNotFound(resource, readyBuildVersion().Name)
	conflict := apierrors.NewConflict(resource, readyBuildVersion().Name, errors.New("changed"))
	for _, path := range []string{"claim", "clone"} {
		for _, tt := range []struct {
			name                             string
			patchFailures                    []error
			retry, postCreate, wantRetriable bool
		}{
			{name: "not found", patchFailures: []error{notFound}},
			{name: "conflict", patchFailures: []error{conflict}, wantRetriable: true},
			{name: "conflict retry", patchFailures: []error{conflict, notFound}, retry: true},
			{name: "post-create cleanup", patchFailures: []error{nil, notFound}, postCreate: true},
		} {
			t.Run(path+"/"+tt.name, func(t *testing.T) {
				i, c := NewTestInfra(t)
				b := templateBuildFromVersion(createDeliveryBuild(t, c, path == "clone"))
				writes := interceptDeliveryFenceWrites(i, tt.patchFailures...)
				var admission *infra.SandboxAdmission
				var reserveFor *time.Duration
				releases := 0
				if tt.postCreate {
					var zero time.Duration
					reserveFor = &zero
				} else {
					admission = &infra.SandboxAdmission{
						Acquire: func(context.Context, string, infra.SandboxResource) error { return nil },
						Release: func(context.Context, string) error { releases++; return nil },
					}
				}
				err := exerciseTemplateDelivery(t, i, &b, admission, reserveFor, tt.retry)
				require.Error(t, err)
				assert.Equal(t, len(tt.patchFailures), writes.patches)
				if tt.postCreate {
					assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
					assert.Equal(t, 1, writes.creates)
					assert.True(t, apierrors.IsNotFound(c.Get(t.Context(), client.ObjectKey{Namespace: b.Namespace, Name: "delivered"}, &v1alpha1.Sandbox{})))
					return
				}
				assert.Zero(t, writes.creates)
				assert.Equal(t, len(tt.patchFailures), releases)
				if !tt.retry {
					assert.True(t, claim.IsSandboxCreateNotAttempted(err))
				}
				if tt.wantRetriable {
					assert.ErrorAs(t, err, &claim.RetriableError{})
					return
				}
				assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
				if !tt.retry {
					if path == "claim" {
						err = buildClaimError(err, nil, nil)
					} else {
						err = buildCloneError(err)
					}
					assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
				}
			})
		}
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
			assert.Equal(t, v.Name, sbx.Annotations[v1alpha1.AnnotationSandboxTemplate])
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
