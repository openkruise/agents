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

package sandbox_manager

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/controllers"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

func TestCreateTemplateBuild(t *testing.T) {
	tests := []struct {
		name        string
		cpu, memory int64
		code        managererrors.ErrorCode
	}{
		{name: "defaults", cpu: 1, memory: 1024},
		{name: "zero cpu", memory: 1024, code: managererrors.ErrorBadRequest},
		{name: "negative cpu", cpu: -1, memory: 1024, code: managererrors.ErrorBadRequest},
		{name: "zero memory", cpu: 1, code: managererrors.ErrorBadRequest},
		{name: "memory overflow", cpu: 1, memory: math.MaxInt64/(1024*1024) + 1, code: managererrors.ErrorBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			b, err := m.CreateTemplateBuild(t.Context(), infra.CreateTemplateBuildOptions{Namespace: "default", Name: "app", CPUCount: tt.cpu, MemoryMB: tt.memory, Runtimes: []string{"custom", "agent-runtime", "custom"}})
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			assert.Regexp(t, templateBuildIDPattern, b.BuildID)
			assert.False(t, b.Submitted)
			v := &v1alpha1.SandboxTemplate{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: b.Namespace, Name: b.BuildID}, v))
			assert.Equal(t, []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "custom"}}, v.Spec.Runtimes)
			assert.Empty(t, v.Spec.Template.Spec.Containers[0].Image)
		})
	}
}

func TestCreateTemplateBuildSupersedesUnsubmitted(t *testing.T) {
	t.Run("same-second drafts are not superseded", func(t *testing.T) {
		m, c := setupTestManager(t)
		first, err := m.CreateTemplateBuild(t.Context(), infra.CreateTemplateBuildOptions{Namespace: "default", Name: "app", CPUCount: 1, MemoryMB: 1024})
		require.NoError(t, err)
		second, err := m.CreateTemplateBuild(t.Context(), infra.CreateTemplateBuildOptions{Namespace: "default", Name: "app", CPUCount: 1, MemoryMB: 1024})
		require.NoError(t, err)
		assert.NotEqual(t, first.BuildID, second.BuildID)
		// The fake client leaves both creation timestamps unset.
		for _, build := range []infra.TemplateBuild{first, second} {
			var version v1alpha1.SandboxTemplate
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: build.Namespace, Name: build.BuildID}, &version))
			assert.Empty(t, version.Status.Phase)
			assert.Empty(t, version.Status.Conditions)
		}
	})
	t.Run("submitted sibling retained", func(t *testing.T) {
		m, c := setupTestManager(t)
		first, err := m.CreateTemplateBuild(t.Context(), infra.CreateTemplateBuildOptions{Namespace: "default", Name: "app", CPUCount: 1, MemoryMB: 1024})
		require.NoError(t, err)
		_, err = m.SubmitTemplateBuild(t.Context(), infra.SubmitTemplateBuildOptions{Namespace: "default", Name: "app", BuildID: first.BuildID, Image: "busybox:1.37"})
		require.NoError(t, err)
		_, err = m.CreateTemplateBuild(t.Context(), infra.CreateTemplateBuildOptions{Namespace: "default", Name: "app", CPUCount: 1, MemoryMB: 1024})
		require.NoError(t, err)
		var submitted v1alpha1.SandboxTemplate
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: first.BuildID}, &submitted))
		assert.NotEqual(t, v1alpha1.SandboxTemplatePhaseFailed, submitted.Status.Phase)
		assert.Empty(t, submitted.Status.Conditions)
	})
}

func TestSubmitTemplateBuild(t *testing.T) {
	tests := []struct {
		name, image           string
		options               *v1alpha1.SandboxTemplateBuildOptions
		checkpoint            *v1alpha1.CheckpointStrategy
		imageAcceleration     *v1alpha1.ArtifactsAccelerationStrategy
		code                  managererrors.ErrorCode
		capture, acceleration bool
	}{
		{name: "static", image: "busybox:1.37"},
		{name: "empty options", image: "busybox:1.37", options: &v1alpha1.SandboxTemplateBuildOptions{}, checkpoint: &v1alpha1.CheckpointStrategy{Enable: true}},
		{name: "acceleration", image: "busybox:1.37", imageAcceleration: &v1alpha1.ArtifactsAccelerationStrategy{Enable: true}, acceleration: true},
		{name: "capture", image: "busybox:1.37", options: &v1alpha1.SandboxTemplateBuildOptions{Steps: []v1alpha1.TemplateBuildStep{{}}}, capture: true},
		{name: "invalid image", image: "INVALID IMAGE", code: managererrors.ErrorBadRequest},
		{name: "start command", image: "busybox:1.37", options: &v1alpha1.SandboxTemplateBuildOptions{StartCommand: &v1alpha1.TemplateBuildCommand{Command: "start"}}, code: managererrors.ErrorBadRequest},
		{name: "ready command", image: "busybox:1.37", options: &v1alpha1.SandboxTemplateBuildOptions{ReadyCommand: &v1alpha1.TemplateBuildCommand{Command: "ready"}}, code: managererrors.ErrorBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			v := &v1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "st-reserved", Labels: map[string]string{v1alpha1.LabelTemplateName: "app"}}, Spec: v1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "business"}}}}, Runtimes: []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "custom"}}}}
			require.NoError(t, c.Create(t.Context(), v))
			b, err := m.SubmitTemplateBuild(t.Context(), infra.SubmitTemplateBuildOptions{Namespace: v.Namespace, Name: "app", BuildID: v.Name, Image: tt.image, BuildOptions: tt.options, Checkpoint: tt.checkpoint, ArtifactsAcceleration: tt.imageAcceleration, PersistentContents: []string{"ignored"}, Runtimes: []string{"custom", "custom"}})
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			assert.True(t, b.Submitted)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
			assert.Equal(t, tt.image, v.Spec.Template.Spec.Containers[0].Image)
			if tt.capture {
				require.NotNil(t, v.Spec.BuildOptions)
			} else {
				assert.Nil(t, v.Spec.BuildOptions)
			}
			assert.Equal(t, tt.capture, v.Spec.Checkpoint != nil && v.Spec.Checkpoint.Enable)
			assert.Equal(t, tt.acceleration, v.Spec.ArtifactsAcceleration != nil && v.Spec.ArtifactsAcceleration.Enable)
			if tt.capture {
				assert.Equal(t, []string{v1alpha1.PersistentContentFilesystem}, v.Spec.PersistentContents)
			} else {
				assert.Empty(t, v.Spec.PersistentContents)
			}
			got, e := m.GetTemplateBuild(t.Context(), infra.GetTemplateBuildOptions{Namespace: v.Namespace, BuildID: v.Name})
			require.NoError(t, e)
			assert.Equal(t, b, got)
		})
	}
}

func TestResolveTemplateBuild(t *testing.T) {
	tests := []struct {
		name                                              string
		pin, pending, pool, checkpoint, missing, boolName bool
		code                                              managererrors.ErrorCode
	}{
		{name: "template name"}, {name: "pinned", pin: true}, {name: "build shaped template name", boolName: true}, {name: "not ready", pending: true, code: managererrors.ErrorNotFound}, {name: "pool ambiguous", pool: true, code: managererrors.ErrorConflict}, {name: "checkpoint ambiguous", checkpoint: true, code: managererrors.ErrorConflict}, {name: "pending pool ambiguous", pool: true, pending: true, code: managererrors.ErrorConflict}, {name: "missing", missing: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			name, id := "app", "st-01234567890123456789"
			if tt.boolName {
				name = "st-aaaaaaaaaaaaaaaaaaaa"
			}
			v := &v1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Namespace: "builds", Name: id, UID: "version-uid", Labels: map[string]string{v1alpha1.LabelTemplateName: name}}, Spec: v1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "business", Image: "busybox:1.37"}}}}}, Status: v1alpha1.SandboxTemplateStatus{Phase: v1alpha1.SandboxTemplatePhaseReady}}
			if tt.pending {
				v.Status.Phase = v1alpha1.SandboxTemplatePhasePending
			}
			if !tt.missing {
				require.NoError(t, c.Create(t.Context(), v))
				require.NoError(t, c.Status().Update(t.Context(), v))
			}
			requested := name
			if tt.pin {
				requested = id
			}
			if tt.pool {
				require.NoError(t, c.Create(t.Context(), &v1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Namespace: "pools", Name: requested}}))
				require.Eventually(t, func() bool {
					has, err := m.infra.HasTemplate(t.Context(), infra.HasTemplateOptions{Namespace: "pools", Name: requested})
					return err == nil && has
				}, time.Second, 5*time.Millisecond)
			}
			if tt.checkpoint {
				cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Namespace: "pools", Name: "legacy"}, Status: v1alpha1.CheckpointStatus{CheckpointId: requested, Phase: v1alpha1.CheckpointSucceeded}}
				require.NoError(t, c.Create(t.Context(), cp))
				require.NoError(t, c.Status().Update(t.Context(), cp))
			}
			b, err := m.ResolveTemplateBuild(t.Context(), "pools", infra.ResolveTemplateBuildOptions{Namespace: "builds", Name: requested})
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			if tt.missing {
				assert.Nil(t, b)
			} else {
				require.NotNil(t, b)
				assert.Equal(t, id, b.BuildID)
				assert.Equal(t, "builds", b.Namespace)
			}
		})
	}
}

func TestResolveTemplateBuildInfraFailures(t *testing.T) {
	for _, name := range []string{"app", "st-01234567890123456789"} {
		t.Run(name, func(t *testing.T) {
			m, c := setupTestManager(t)
			cause := errors.New("cache transport failed")
			reads := 0
			wrapped := interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					reads++
					return cause
				},
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					reads++
					return cause
				},
			})
			builder, err := controllers.NewMockManagerBuilder(t)
			require.NoError(t, err)
			cache, err := infracache.NewCache(builder.WithScheme(c.Scheme()).WithClient(wrapped).Build(), false)
			require.NoError(t, err)
			m.infra.(*sandboxcr.Infra).Cache = cache
			b, err := m.ResolveTemplateBuild(t.Context(), "pools", infra.ResolveTemplateBuildOptions{Namespace: "builds", Name: name})
			assert.Nil(t, b)
			assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
			assert.ErrorIs(t, err, cause)
			assert.Equal(t, 1, reads)
		})
	}
}

func TestClaimTemplateBuildSkipsPoolLookup(t *testing.T) {
	m, _ := setupTestManager(t)
	_, err := m.ClaimSandbox(t.Context(), ClaimSandboxOptions{Infra: infra.ClaimSandboxOptions{Options: claim.Options{
		Namespace:     "default",
		Template:      "app",
		User:          "user",
		TemplateBuild: &infra.TemplateBuild{Namespace: "default", BuildID: "missing", Name: "app"},
	}}})
	require.Error(t, err)
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	assert.Contains(t, err.Error(), "template build missing")
}
