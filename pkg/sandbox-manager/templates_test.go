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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
)

func TestCreateTemplateBuild(t *testing.T) {
	tests := []struct {
		name        string
		canceled    bool
		cpu, memory int64
		code        managererrors.ErrorCode
	}{
		{name: "defaults", cpu: 1, memory: 1024},
		{name: "canceled", cpu: 1, memory: 1024, canceled: true, code: managererrors.ErrorUnavailable},
		{name: "zero cpu", memory: 1024, code: managererrors.ErrorBadRequest},
		{name: "negative cpu", cpu: -1, memory: 1024, code: managererrors.ErrorBadRequest},
		{name: "zero memory", cpu: 1, code: managererrors.ErrorBadRequest},
		{name: "memory overflow", cpu: 1, memory: math.MaxInt64/(1024*1024) + 1, code: managererrors.ErrorBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.canceled {
				cancel()
			}
			buildID, err := m.CreateTemplateBuild(ctx, infra.CreateTemplateBuildOptions{Namespace: "default", Name: "app", CPUCount: tt.cpu, MemoryMB: tt.memory, Runtimes: []string{"custom", "agent-runtime", "custom"}})
			if tt.canceled {
				assert.Empty(t, buildID)
				assert.ErrorIs(t, err, context.Canceled)
			}
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			assert.Regexp(t, templateBuildIDPattern, buildID)
			v := &v1alpha1.SandboxTemplate{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: buildID}, v))
			assert.Equal(t, []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "custom"}}, v.Spec.Runtimes)
			assert.Empty(t, v.Spec.Template.Spec.Containers[0].Image)
		})
	}
}

func TestCreateTemplateBuildSupersedesUnsubmitted(t *testing.T) {
	opts := infra.CreateTemplateBuildOptions{Namespace: "default", Name: "app", CPUCount: 1, MemoryMB: 1024}
	t.Run("same-second drafts are not superseded", func(t *testing.T) {
		m, c := setupTestManager(t)
		first, err := m.CreateTemplateBuild(t.Context(), opts)
		require.NoError(t, err)
		second, err := m.CreateTemplateBuild(t.Context(), opts)
		require.NoError(t, err)
		assert.NotEqual(t, first, second)
		// The fake client leaves both creation timestamps unset.
		for _, buildID := range []string{first, second} {
			var version v1alpha1.SandboxTemplate
			require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: opts.Namespace, Name: buildID}, &version))
			assert.Empty(t, version.Status.Phase)
			assert.Empty(t, version.Status.Conditions)
		}
	})
	t.Run("submitted sibling retained", func(t *testing.T) {
		m, c := setupTestManager(t)
		first, err := m.CreateTemplateBuild(t.Context(), opts)
		require.NoError(t, err)
		err = m.SubmitTemplateBuild(t.Context(), infra.SubmitTemplateBuildOptions{Namespace: opts.Namespace, Name: opts.Name, BuildID: first, Image: "busybox:1.37"})
		require.NoError(t, err)
		_, err = m.CreateTemplateBuild(t.Context(), opts)
		require.NoError(t, err)
		var submitted v1alpha1.SandboxTemplate
		require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: opts.Namespace, Name: first}, &submitted))
		assert.NotEqual(t, v1alpha1.SandboxTemplatePhaseFailed, submitted.Status.Phase)
		assert.Empty(t, submitted.Status.Conditions)
	})
}

func TestSubmitTemplateBuild(t *testing.T) {
	tests := []struct {
		name, image                     string
		steps                           []sandboxtemplate.BuildStep
		code                            managererrors.ErrorCode
		capture, acceleration, canceled bool
	}{
		{name: "static", image: "busybox:1.37"},
		{name: "canceled", image: "busybox:1.37", canceled: true, code: managererrors.ErrorUnavailable},
		{name: "empty steps", image: "busybox:1.37", steps: []sandboxtemplate.BuildStep{}},
		{name: "acceleration", image: "busybox:1.37", acceleration: true},
		{name: "capture", image: "busybox:1.37", steps: []sandboxtemplate.BuildStep{{Command: &sandboxtemplate.BuildCommand{Command: "echo ready"}}}, capture: true},
		{name: "invalid image", image: "INVALID IMAGE", code: managererrors.ErrorBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			v := &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "st-01234567890123456789", Labels: map[string]string{v1alpha1.LabelTemplateName: "app"}},
				Spec: v1alpha1.SandboxTemplateSpec{
					Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "business"}}}},
					Runtimes: []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "custom"}},
				},
			}
			require.NoError(t, c.Create(t.Context(), v))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.canceled {
				cancel()
			}
			err := m.SubmitTemplateBuild(ctx, infra.SubmitTemplateBuildOptions{
				Namespace: v.Namespace, Name: "app", BuildID: v.Name, Image: tt.image, Runtimes: []string{"custom", "custom"},
				Steps: tt.steps, CaptureFilesystem: !tt.capture, AccelerateArtifacts: tt.acceleration,
			})
			if tt.canceled {
				require.ErrorIs(t, err, context.Canceled)
				assert.NotContains(t, err.Error(), "changed during submission")
			}
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
			assert.Equal(t, tt.image, v.Spec.Template.Spec.Containers[0].Image)
			if tt.capture {
				require.NotNil(t, v.Spec.BuildOptions)
				require.Len(t, v.Spec.BuildOptions.Steps, 1)
				assert.Equal(t, "echo ready", v.Spec.BuildOptions.Steps[0].Command.Command)
				assert.Equal(t, []string{v1alpha1.PersistentContentFilesystem}, v.Spec.PersistentContents)
			} else {
				assert.Nil(t, v.Spec.BuildOptions)
				assert.Empty(t, v.Spec.PersistentContents)
			}
			assert.Equal(t, tt.capture, v.Spec.Checkpoint != nil && v.Spec.Checkpoint.Enable)
			assert.Equal(t, tt.acceleration, v.Spec.ArtifactsAcceleration != nil && v.Spec.ArtifactsAcceleration.Enable)
			got, err := m.GetTemplateBuild(t.Context(), infra.GetTemplateBuildOptions{Namespace: v.Namespace, BuildID: v.Name})
			require.NoError(t, err)
			assert.True(t, got.Submitted)
		})
	}
}

func TestTemplateBuildIDValidation(t *testing.T) {
	m, c := setupTestManager(t)
	reads := 0
	interceptCatalogClient(t, m, c, interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			reads++
			deadline, ok := ctx.Deadline()
			assert.True(t, ok)
			assert.LessOrEqual(t, time.Until(deadline), templateRequestTimeout)
			return errors.New("read failed")
		},
	})
	const invalidID = "st-short"
	err := m.SubmitTemplateBuild(t.Context(), infra.SubmitTemplateBuildOptions{BuildID: invalidID, Image: "busybox:1.37"})
	assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
	_, err = m.GetTemplateBuild(t.Context(), infra.GetTemplateBuildOptions{BuildID: invalidID})
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	assert.Zero(t, reads)
	_, err = m.GetTemplateBuild(t.Context(), infra.GetTemplateBuildOptions{BuildID: "st-01234567890123456789"})
	assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
	assert.Equal(t, 1, reads)
}

func TestResolveTemplateBuild(t *testing.T) {
	tests := []struct {
		name                                              string
		pin, pending, pool, checkpoint, missing, boolName bool
		code                                              managererrors.ErrorCode
	}{
		{name: "template name"},
		{name: "pinned", pin: true},
		{name: "build shaped template name", boolName: true},
		{name: "not ready", pending: true, code: managererrors.ErrorNotFound},
		{name: "pool ambiguous", pool: true, code: managererrors.ErrorConflict},
		{name: "checkpoint ambiguous", checkpoint: true, code: managererrors.ErrorConflict},
		{name: "pending pool ambiguous", pool: true, pending: true, code: managererrors.ErrorConflict},
		{name: "missing", missing: true},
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
			b, err := m.ResolveTemplateBuild(t.Context(), "pools", ResolveTemplateBuildOptions{Namespace: "builds", Name: requested})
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
			m, c := setupTestManager(t, config.SandboxManagerOptions{SandboxNamespace: "builds"})
			cause := errors.New("cache transport failed")
			reads := 0
			interceptCatalogClient(t, m, c, interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					reads++
					return cause
				},
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					reads++
					return cause
				},
			})
			// An admin's template namespace can be outside the watched pool namespace.
			b, err := m.ResolveTemplateBuild(t.Context(), "", ResolveTemplateBuildOptions{Namespace: "sandbox-system", Name: name})
			require.NoError(t, err)
			assert.Nil(t, b)
			entries, err := m.ListTemplateCatalog(t.Context(), "sandbox-system")
			require.NoError(t, err)
			assert.Empty(t, entries)
			assert.Zero(t, reads)

			b, err = m.ResolveTemplateBuild(t.Context(), "pools", ResolveTemplateBuildOptions{Namespace: "builds", Name: name})
			assert.Nil(t, b)
			assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
			assert.ErrorIs(t, err, cause)
			assert.Equal(t, 1, reads)
		})
	}
}

func TestClaimTemplateBuildSkipsPoolLookup(t *testing.T) {
	m, _ := setupTestManager(t)
	_, err := m.ClaimSandbox(t.Context(), ClaimSandboxOptions{Infra: infra.ClaimSandboxOptions{
		Options:       claim.Options{Namespace: "default", Template: "app", User: "user"},
		TemplateBuild: &infra.TemplateBuild{Namespace: "default", BuildID: "missing", Name: "app"},
	}})
	require.Error(t, err)
	assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
	assert.Contains(t, err.Error(), "template build missing")
}
