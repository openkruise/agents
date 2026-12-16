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
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

func TestRetryBuildMutation(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, "build", errors.New("stale RV"))
	businessConflict := managererrors.NewError(managererrors.ErrorConflict, "identity changed")
	for _, tt := range []struct {
		name  string
		errs  []error
		code  managererrors.ErrorCode
		calls int
	}{
		{"retry RV conflict", []error{conflict, nil}, "", 2},
		{"bounded retries", []error{conflict, conflict}, managererrors.ErrorUnavailable, 2},
		{"business conflict", []error{businessConflict}, managererrors.ErrorConflict, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			err := retryBuildMutation(t.Context(), wait.Backoff{Steps: 2}, "test mutation", "build", func(context.Context) error {
				calls++
				return tt.errs[calls-1]
			})
			assert.Equal(t, tt.calls, calls)
			if tt.code == "" {
				require.NoError(t, err)
			} else {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				assert.Contains(t, err.Error(), "build")
				assert.ErrorIs(t, err, tt.errs[tt.calls-1])
			}
		})
	}
}

func TestCatalogDeletePreconditions(t *testing.T) {
	for _, tt := range []struct {
		name                              string
		replace, deleting, missing, stale bool
		code                              managererrors.ErrorCode
		calls                             int
	}{
		{name: "foreground UID RV", calls: 1},
		{name: "replacement never deleted", replace: true, code: managererrors.ErrorConflict},
		{name: "already deleting", deleting: true},
		{name: "already absent", missing: true},
		{name: "RV race retries", stale: true, calls: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			v.Finalizers = []string{"keep"}
			build := templateBuildFromVersion(v)
			if tt.replace {
				v.UID = "replacement"
			}
			if !tt.missing {
				require.NoError(t, c.Create(t.Context(), v))
				if tt.deleting {
					require.NoError(t, c.Delete(t.Context(), v))
				}
			}
			calls := 0
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					calls++
					options := (&client.DeleteOptions{}).ApplyOptions(opts)
					require.NotNil(t, options.Preconditions)
					require.NotNil(t, options.Preconditions.UID)
					require.NotNil(t, options.Preconditions.ResourceVersion)
					assert.Equal(t, obj.GetUID(), *options.Preconditions.UID)
					assert.Equal(t, obj.GetResourceVersion(), *options.Preconditions.ResourceVersion)
					require.NotNil(t, options.PropagationPolicy)
					assert.Equal(t, metav1.DeletePropagationForeground, *options.PropagationPolicy)
					if tt.stale && calls == 1 {
						current := &v1alpha1.SandboxTemplate{}
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), current))
						current.Annotations = map[string]string{"concurrent": "preserved"}
						require.NoError(t, c.Update(ctx, current))
						return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxtemplates"}, obj.GetName(), errors.New("stale RV"))
					}
					return c.Delete(ctx, obj, opts...)
				},
			})}
			err := i.DeleteTemplateBuild(t.Context(), build)
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			} else {
				require.NoError(t, err)
				require.NoError(t, i.DeleteTemplateBuild(t.Context(), build))
			}
			assert.Equal(t, tt.calls, calls)
			if tt.missing {
				return
			}
			stored := &v1alpha1.SandboxTemplate{}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), stored))
			assert.Equal(t, []string{"keep"}, stored.Finalizers)
			if tt.code != "" {
				assert.Nil(t, stored.DeletionTimestamp)
				assert.Equal(t, v.UID, stored.UID)
			} else {
				assert.NotNil(t, stored.DeletionTimestamp)
			}
			if tt.stale {
				assert.Equal(t, "preserved", stored.Annotations["concurrent"])
			}
		})
	}
}

func TestCatalogBuildList(t *testing.T) {
	i, c := NewTestInfra(t)
	v := readyBuildVersion()
	v.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "checkpoint-id"}}
	require.NoError(t, c.Create(t.Context(), v))
	require.NoError(t, c.Status().Update(t.Context(), v))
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
	missingCandidates, err := i.ListTemplateBuildCandidates(t.Context(), v.Namespace, "missing")
	require.NoError(t, err)
	assert.Empty(t, missingCandidates)
}

func TestCatalogDeletingBuildHiddenFromOperations(t *testing.T) {
	i, c := NewTestInfra(t)
	v := readyBuildVersion()
	v.Finalizers = []string{"keep"}
	require.NoError(t, c.Create(t.Context(), v))
	require.NoError(t, c.Status().Update(t.Context(), v))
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

func TestCatalogInfrastructureErrors(t *testing.T) {
	for _, stage := range []string{"get", "delete", "delete notfound"} {
		t.Run(stage, func(t *testing.T) {
			i, c := NewTestInfra(t)
			v := readyBuildVersion()
			require.NoError(t, c.Create(t.Context(), v))
			cause := errors.New("transport unavailable")
			i.Cache = &apiReaderOverrideCache{Provider: i.Cache, client: interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if stage == "get" {
						return cause
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					if stage == "delete notfound" {
						return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, v.Name)
					}
					return cause
				},
			})}
			err := i.DeleteTemplateBuild(t.Context(), templateBuildFromVersion(v))
			if stage == "delete notfound" {
				require.NoError(t, err)
			} else {
				assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
				assert.ErrorIs(t, err, cause)
			}
		})
	}
}
