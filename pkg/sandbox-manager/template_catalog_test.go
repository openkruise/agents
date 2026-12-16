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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/cache/controllers"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
)

func catalogVersion(namespace, name, id string, phase v1alpha1.SandboxTemplateBuildPhase, created int64) *v1alpha1.SandboxTemplate {
	resources := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("512Mi")}
	return &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: id, UID: types.UID(id + "-uid"), CreationTimestamp: metav1.NewTime(time.Unix(created, 0)), Labels: map[string]string{v1alpha1.LabelTemplateName: name}, Finalizers: []string{"test/retain"}},
		Spec:       v1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "runtime", Image: "busybox:1.37", Resources: corev1.ResourceRequirements{Requests: resources, Limits: resources.DeepCopy()}}}}}},
		Status:     v1alpha1.SandboxTemplateStatus{Phase: phase},
	}
}

func createCatalogVersion(t *testing.T, c client.Client, version *v1alpha1.SandboxTemplate) {
	t.Helper()
	require.NoError(t, c.Create(t.Context(), version))
	require.NoError(t, c.Status().Update(t.Context(), version))
}

func interceptCatalogClient(t *testing.T, m *SandboxManager, c client.Client, funcs interceptor.Funcs) {
	t.Helper()
	builder, err := controllers.NewMockManagerBuilder(t)
	require.NoError(t, err)
	cache, err := infracache.NewCache(builder.WithScheme(c.Scheme()).WithClient(interceptor.NewClient(c.(client.WithWatch), funcs)).Build(), false)
	require.NoError(t, err)
	m.infra.(*sandboxcr.Infra).Cache = &cachetest.Cache{Cache: cache}
}

func TestCatalogBuildSelectionPinsBeforeNames(t *testing.T) {
	pin := "st-00000000000000000000"
	builds := []infra.TemplateBuild{
		{Name: pin, BuildID: "st-22222222222222222222"},
		{Name: "app", BuildID: pin},
		{Name: "app", BuildID: "st-11111111111111111111", Deleting: true},
	}
	for _, tt := range []struct {
		name, id                     string
		includeDeleting, deletingPin bool
		want                         []string
	}{
		{name: "exact pin wins", id: pin, want: []string{pin}},
		{name: "deleted pin does not fall through", id: pin, deletingPin: true},
		{name: "delete includes pin", id: pin, deletingPin: true, includeDeleting: true, want: []string{pin}},
		{name: "group excludes deleting", id: "app", want: []string{pin}},
		{name: "delete snapshot includes deleting", id: "app", includeDeleting: true, want: []string{pin, "st-11111111111111111111"}},
		{name: "absent pin falls through to group", id: "st-aaaaaaaaaaaaaaaaaaaa", want: []string{"st-33333333333333333333"}},
		{name: "empty"},
		{name: "absent", id: "missing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := append([]infra.TemplateBuild{}, builds...)
			input[1].Deleting = tt.deletingPin
			input = append(input, infra.TemplateBuild{Name: "st-aaaaaaaaaaaaaaaaaaaa", BuildID: "st-33333333333333333333"})
			selected := catalogBuildSelection(input, tt.id, tt.includeDeleting)
			got := make([]string, 0, len(selected))
			for _, build := range selected {
				got = append(got, build.BuildID)
			}
			assert.Equal(t, append([]string{}, tt.want...), got)
		})
	}
}

func TestCatalogSelectionListScope(t *testing.T) {
	const pin = "st-00000000000000000000"
	for _, tt := range []struct {
		name, id, selector string
	}{
		{name: "logical name", id: "app", selector: "app"},
		{name: "exact build ID", id: pin},
		{name: "build-shaped logical name", id: "st-aaaaaaaaaaaaaaaaaaaa"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			createCatalogVersion(t, c, catalogVersion("team-a", "app", pin, v1alpha1.SandboxTemplatePhaseReady, 100))
			createCatalogVersion(t, c, catalogVersion("team-a", "st-aaaaaaaaaaaaaaaaaaaa", "st-11111111111111111111", v1alpha1.SandboxTemplatePhaseReady, 200))
			lists := 0
			interceptCatalogClient(t, m, c, interceptor.Funcs{List: func(ctx context.Context, underlying client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*v1alpha1.SandboxTemplateList); ok {
					lists++
					options := (&client.ListOptions{}).ApplyOptions(opts)
					assert.Equal(t, "team-a", options.Namespace)
					if tt.selector != "" {
						require.NotNil(t, options.FieldSelector)
						assert.Equal(t, "templateName="+tt.selector, options.FieldSelector.String())
					} else {
						require.NotNil(t, options.LabelSelector)
						assert.True(t, options.LabelSelector.Matches(labels.Set{v1alpha1.LabelTemplateName: "other"}))
						assert.True(t, options.LabelSelector.Matches(labels.Set{v1alpha1.LabelTemplateName: "app"}))
					}
				}
				return underlying.List(ctx, list, opts...)
			}})
			exists, err := m.TemplateExists(t.Context(), "team-a", tt.id)
			require.NoError(t, err)
			assert.True(t, exists)
			assert.Equal(t, 1, lists)
			handled, err := m.DeleteCatalogTemplate(t.Context(), "pools", "team-a", tt.id)
			require.NoError(t, err)
			assert.True(t, handled)
			assert.Equal(t, 2, lists)
		})
	}
}

func TestDeleteCatalogRequiresNamespace(t *testing.T) {
	m, c := setupTestManager(t)
	for _, namespace := range []string{"team-a", "team-b"} {
		createCatalogVersion(t, c, catalogVersion(namespace, "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhasePending, 100))
	}
	_, err := m.DeleteCatalogTemplate(t.Context(), "pools", "", "app")
	assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
	entries, err := m.ListTemplateCatalog(t.Context(), "")
	require.NoError(t, err)
	assert.Len(t, entries, 2)
}

func TestDeleteCatalogTemplateDecisionAndUIDGuard(t *testing.T) {
	for _, tt := range []struct {
		name, id, legacy string
		replace          bool
		wantHandled      bool
		code             managererrors.ErrorCode
	}{
		{name: "missing", id: "missing"},
		{name: "empty"},
		{name: "group deletion", id: "app", wantHandled: true},
		{name: "pin deletes only one", id: "st-00000000000000000000", wantHandled: true},
		{name: "pool ambiguity", id: "app", legacy: "pool", wantHandled: true, code: managererrors.ErrorConflict},
		{name: "checkpoint ambiguity", id: "app", legacy: "checkpoint", wantHandled: true, code: managererrors.ErrorConflict},
		{name: "selection UID replaced", id: "app", replace: true, wantHandled: true, code: managererrors.ErrorConflict},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			first := catalogVersion("team-a", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhasePending, 100)
			second := catalogVersion("team-a", "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhasePending, 200)
			createCatalogVersion(t, c, first)
			createCatalogVersion(t, c, second)
			switch tt.legacy {
			case "pool":
				require.NoError(t, c.Create(t.Context(), &v1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Namespace: "pools", Name: "app"}}))
			case "checkpoint":
				cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Namespace: "pools", Name: "legacy"}, Status: v1alpha1.CheckpointStatus{CheckpointId: "app"}}
				require.NoError(t, c.Create(t.Context(), cp))
				require.NoError(t, c.Status().Update(t.Context(), cp))
			}
			if tt.replace {
				interceptCatalogClient(t, m, c, interceptor.Funcs{List: func(ctx context.Context, underlying client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					err := underlying.List(ctx, list, opts...)
					if _, ok := list.(*v1alpha1.SandboxTemplateList); ok && err == nil {
						first.Finalizers = nil
						require.NoError(t, c.Update(ctx, first))
						require.NoError(t, c.Delete(ctx, first))
						replacement := catalogVersion(first.Namespace, "app", first.Name, v1alpha1.SandboxTemplatePhasePending, 300)
						replacement.UID = "replacement-uid"
						createCatalogVersion(t, c, replacement)
					}
					return err
				}})
			}
			handled, err := m.DeleteCatalogTemplate(t.Context(), "pools", "team-a", tt.id)
			assert.Equal(t, tt.wantHandled, handled)
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			} else {
				require.NoError(t, err)
			}
			for _, v := range []*v1alpha1.SandboxTemplate{first, second} {
				stored := &v1alpha1.SandboxTemplate{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), stored))
				shouldDelete := tt.wantHandled && tt.code == "" && (tt.id == "app" || v == first)
				if shouldDelete {
					assert.NotNil(t, stored.DeletionTimestamp)
				} else {
					assert.Nil(t, stored.DeletionTimestamp)
				}
				if tt.replace && v == first {
					assert.Equal(t, types.UID("replacement-uid"), stored.UID)
				}
			}
			if tt.wantHandled && tt.code == "" {
				handled, err = m.DeleteCatalogTemplate(t.Context(), "pools", "team-a", tt.id)
				assert.True(t, handled)
				require.NoError(t, err, "duplicate deletion must be idempotent")
			}
		})
	}
}

func TestTemplateCatalogReadErrors(t *testing.T) {
	for _, operation := range []string{"list", "exists", "details", "resolve", "delete"} {
		t.Run(operation, func(t *testing.T) {
			m, c := setupTestManager(t)
			cause := errors.New("catalog read unavailable")
			reads := 0
			interceptCatalogClient(t, m, c, interceptor.Funcs{List: func(ctx context.Context, underlying client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*v1alpha1.SandboxTemplateList); ok {
					deadline, ok := ctx.Deadline()
					require.True(t, ok)
					assert.LessOrEqual(t, time.Until(deadline), templateRequestTimeout)
					reads++
					return cause
				}
				return underlying.List(ctx, list, opts...)
			}})
			var err error
			switch operation {
			case "list":
				_, err = m.ListTemplateCatalog(t.Context(), "team-a")
			case "exists":
				_, err = m.TemplateExists(t.Context(), "team-a", "app")
			case "details":
				_, err = m.GetCatalogEntry(t.Context(), "pools", "team-a", "app")
			case "resolve":
				_, err = m.ResolveTemplateBuild(t.Context(), "pools", ResolveTemplateBuildOptions{Namespace: "team-a", Name: "app"})
			case "delete":
				_, err = m.DeleteCatalogTemplate(t.Context(), "pools", "team-a", "app")
			}
			assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
			assert.ErrorIs(t, err, cause)
			assert.Equal(t, 1, reads)
		})
	}
}

func TestTemplateCatalogSelection(t *testing.T) {
	for _, tt := range []struct {
		name                                                  string
		older, newer                                          v1alpha1.SandboxTemplateBuildPhase
		tie, invalid, deleting, draft, stale, missingArtifact bool
		want                                                  string
		count                                                 int
	}{
		{name: "ready beats newer pending", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhasePending, want: "st-00000000000000000000", count: 2},
		{name: "ready beats newer failed", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhaseFailed, want: "st-00000000000000000000", count: 2},
		{name: "unready group newest", older: v1alpha1.SandboxTemplatePhasePending, newer: v1alpha1.SandboxTemplatePhaseFailed, want: "st-11111111111111111111", count: 2},
		{name: "tie uses build name", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhaseReady, tie: true, want: "st-11111111111111111111", count: 2},
		{name: "projection does not impose manager policy", older: v1alpha1.SandboxTemplatePhasePending, newer: v1alpha1.SandboxTemplatePhaseReady, invalid: true, want: "st-11111111111111111111", count: 2},
		{name: "cleanup excluded", older: v1alpha1.SandboxTemplatePhasePending, newer: v1alpha1.SandboxTemplatePhaseReady, deleting: true, want: "st-00000000000000000000", count: 1},
		{name: "latest created ready", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhaseReady, want: "st-11111111111111111111", count: 2},
		{name: "unready tie uses build name", older: v1alpha1.SandboxTemplatePhasePending, newer: v1alpha1.SandboxTemplatePhaseFailed, tie: true, want: "st-11111111111111111111", count: 2},
		{name: "unsubmitted ready cannot replace ready", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhaseReady, draft: true, want: "st-00000000000000000000", count: 2},
		{name: "ready without artifact cannot replace ready", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhaseReady, missingArtifact: true, want: "st-00000000000000000000", count: 2},
		{name: "stale ready cannot replace ready", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhaseReady, stale: true, want: "st-00000000000000000000", count: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			older := catalogVersion("team-a", "app", "st-00000000000000000000", tt.older, 100)
			newer := catalogVersion("team-a", "app", "st-11111111111111111111", tt.newer, 200)
			if tt.tie {
				newer.CreationTimestamp = older.CreationTimestamp
			}
			if tt.invalid {
				newer.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("500m")
			}
			if tt.draft {
				newer.Spec.Template.Spec.Containers[0].Image = ""
			}
			if tt.stale {
				newer.Generation = 2
			}
			if tt.missingArtifact {
				newer.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
			}
			createCatalogVersion(t, c, older)
			createCatalogVersion(t, c, newer)
			if tt.deleting {
				require.NoError(t, c.Delete(t.Context(), newer))
			}
			createCatalogVersion(t, c, catalogVersion("team-b", "app", "st-22222222222222222222", v1alpha1.SandboxTemplatePhaseReady, 300))
			entries, err := m.ListTemplateCatalog(t.Context(), "team-a")
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, tt.want, entries[0].Build.BuildID)
			assert.Equal(t, tt.count, entries[0].BuildCount)
			if tt.older == v1alpha1.SandboxTemplatePhaseReady || (tt.newer == v1alpha1.SandboxTemplatePhaseReady && !tt.deleting) {
				build, err := m.ResolveTemplateBuild(t.Context(), "pools", ResolveTemplateBuildOptions{Namespace: "team-a", Name: "app"})
				require.NoError(t, err)
				require.NotNil(t, build)
				assert.Equal(t, tt.want, build.BuildID)
			}
			if tt.invalid {
				assert.False(t, entries[0].Build.ProjectionValid)
			}
			all, err := m.ListTemplateCatalog(t.Context(), "")
			require.NoError(t, err)
			assert.Len(t, all, 2, "same logical name in different namespaces must not merge")
		})
	}
}

func TestResolveTemplateBuildReadsSelectedVersion(t *testing.T) {
	markPending := func(v *v1alpha1.SandboxTemplate) {
		v.Status.Phase = v1alpha1.SandboxTemplatePhasePending
	}
	for _, tt := range []struct {
		name                    string
		pin, explicit, vanished bool
		mutate                  func(*v1alpha1.SandboxTemplate)
		code                    managererrors.ErrorCode
	}{
		{name: "named"},
		{name: "Build-shaped name", pin: true},
		{name: "explicit Build ID", explicit: true},
		{name: "unready exact Build ID", pin: true, code: managererrors.ErrorNotFound, mutate: markPending},
		{name: "selected Build no longer Ready", code: managererrors.ErrorNotFound, mutate: markPending},
		{name: "selected Build disappeared", vanished: true, code: managererrors.ErrorNotFound},
		{name: "selected Build replaced", code: managererrors.ErrorNotFound, mutate: func(v *v1alpha1.SandboxTemplate) {
			v.UID = "replacement"
		}},
		{name: "selected artifact changed", code: managererrors.ErrorNotFound, mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Artifacts[0].Value = "new-checkpoint"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			winner := catalogVersion("team-a", "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhaseReady, 200)
			winner.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "checkpoint"}}
			createCatalogVersion(t, c, winner)
			older := catalogVersion(winner.Namespace, "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100)
			if tt.pin {
				older.Labels[v1alpha1.LabelTemplateName] = winner.Name
			}
			createCatalogVersion(t, c, older)

			var gets []client.ObjectKey
			lists := 0
			interceptCatalogClient(t, m, c, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*v1alpha1.SandboxTemplateList); ok {
						lists++
						options := (&client.ListOptions{}).ApplyOptions(opts)
						require.NotNil(t, options.FieldSelector)
						assert.Equal(t, "templateName=app", options.FieldSelector.String())
					}
					return c.List(ctx, list, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					version, ok := obj.(*v1alpha1.SandboxTemplate)
					if !ok {
						return c.Get(ctx, key, obj, opts...)
					}
					gets = append(gets, key)
					if tt.vanished {
						return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, key.Name)
					}
					if err := c.Get(ctx, key, version, opts...); err != nil {
						return err
					}
					if tt.mutate != nil {
						tt.mutate(version)
					}
					return nil
				},
			})
			opts := ResolveTemplateBuildOptions{Namespace: winner.Namespace, Name: "app"}
			if tt.pin {
				opts.Name = winner.Name
			}
			if tt.explicit {
				opts.BuildID = winner.Name
			}
			build, err := m.ResolveTemplateBuild(t.Context(), "pools", opts)
			assert.Equal(t, []client.ObjectKey{client.ObjectKeyFromObject(winner)}, gets)
			if tt.pin || tt.explicit {
				assert.Zero(t, lists)
			} else {
				assert.Equal(t, 1, lists)
			}
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				assert.Nil(t, build)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, build)
			assert.Equal(t, winner.Name, build.BuildID)
			assert.Equal(t, "checkpoint", build.CheckpointID)
		})
	}
}

func TestTemplateCatalogExistenceAndDetails(t *testing.T) {
	for _, tt := range []struct {
		name, id, namespace   string
		ready, marker, exists bool
		code                  managererrors.ErrorCode
	}{
		{name: "pending group exists", id: "app", namespace: "team-a", exists: true, code: managererrors.ErrorNotFound},
		{name: "pending pin exists", id: "st-00000000000000000000", namespace: "team-a", exists: true, code: managererrors.ErrorNotFound},
		{name: "ready default", id: "app", namespace: "team-a", ready: true, exists: true},
		{name: "ready pin", id: "st-00000000000000000000", namespace: "team-a", ready: true, exists: true},
		{name: "other namespace", id: "app", namespace: "team-b", ready: true},
		{name: "missing", id: "missing", namespace: "team-a", ready: true},
		{name: "empty", namespace: "team-a"},
		{name: "cleanup hidden", id: "app", namespace: "team-a", ready: true, marker: true, code: managererrors.ErrorNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			v := catalogVersion("team-a", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhasePending, 100)
			if tt.ready {
				v.Status.Phase = v1alpha1.SandboxTemplatePhaseReady
			}
			createCatalogVersion(t, c, v)
			if tt.marker {
				require.NoError(t, c.Delete(t.Context(), v))
			}
			exists, err := m.TemplateExists(t.Context(), tt.namespace, tt.id)
			require.NoError(t, err)
			assert.Equal(t, tt.exists, exists)
			if tt.id == "" {
				return
			}
			build, err := m.ResolveTemplateBuild(t.Context(), "pools", ResolveTemplateBuildOptions{Namespace: tt.namespace, Name: tt.id})
			if tt.code != "" {
				assert.Equal(t, tt.code, managererrors.GetErrCode(err))
				return
			}
			require.NoError(t, err)
			if tt.exists {
				require.NotNil(t, build)
				assert.Equal(t, v.Name, build.BuildID)
			} else {
				assert.Nil(t, build)
			}
		})
	}
	m, c := setupTestManager(t)
	v := catalogVersion("team-a", "st-aaaaaaaaaaaaaaaaaaaa", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100)
	createCatalogVersion(t, c, v)
	exists, err := m.TemplateExists(t.Context(), v.Namespace, v.Labels[v1alpha1.LabelTemplateName])
	require.NoError(t, err)
	assert.True(t, exists, "absent Build-shaped ID falls through to the logical name")
}

func TestDeleteCatalogTemplateLeavesConsumers(t *testing.T) {
	m, c := setupTestManager(t)
	v := catalogVersion("team-a", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100)
	captured := catalogVersion(v.Namespace, "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhaseReady, 200)
	captured.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "cp-id"}}
	createCatalogVersion(t, c, v)
	createCatalogVersion(t, c, captured)
	pool := &v1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "external-pool"},
		Spec:       v1alpha1.SandboxSetSpec{TemplateRef: &v1alpha1.SandboxTemplateRef{Name: v.Name}},
	}
	box := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "delivered", Annotations: map[string]string{v1alpha1.AnnotationRestoreFrom: "cp-id"}}}
	require.NoError(t, c.Create(t.Context(), pool))
	require.NoError(t, c.Create(t.Context(), box))
	// A catalog delete must not enumerate consumers or patch deletion intent.
	interceptCatalogClient(t, m, c, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			options := (&client.ListOptions{}).ApplyOptions(opts)
			if options.Namespace == v.Namespace {
				_, isVersion := list.(*v1alpha1.SandboxTemplateList)
				require.True(t, isVersion, "only Versions may be listed in the target namespace")
			}
			return c.List(ctx, list, opts...)
		},
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			t.Fatal("catalog deletion must not patch resources")
			return nil
		},
	})
	handled, err := m.DeleteCatalogTemplate(t.Context(), "pools", v.Namespace, "app")
	require.NoError(t, err)
	assert.True(t, handled)
	for _, build := range []*v1alpha1.SandboxTemplate{v, captured} {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(build), build))
		assert.NotNil(t, build.DeletionTimestamp)
	}
	for _, consumer := range []client.Object{pool, box} {
		require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(consumer), consumer))
		assert.Nil(t, consumer.GetDeletionTimestamp())
	}
}

func TestDeleteCatalogTemplateSnapshotAndPartialFailure(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "new build survives", true: "partial deletion can retry"}[partial], func(t *testing.T) {
			m, c := setupTestManager(t)
			first := catalogVersion("team-a", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhasePending, 100)
			second := catalogVersion("team-a", "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhasePending, 200)
			newBuild := catalogVersion("team-a", "app", "st-22222222222222222222", v1alpha1.SandboxTemplatePhasePending, 300)
			createCatalogVersion(t, c, first)
			createCatalogVersion(t, c, second)
			deletes := 0
			interceptCatalogClient(t, m, c, interceptor.Funcs{
				Delete: func(ctx context.Context, underlying client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*v1alpha1.SandboxTemplate); ok {
						deletes++
						if deletes == 1 {
							createCatalogVersion(t, c, newBuild)
						}
						if partial && deletes == 2 {
							return apierrors.NewServiceUnavailable("second delete failed")
						}
					}
					return underlying.Delete(ctx, obj, opts...)
				},
			})
			handled, err := m.DeleteCatalogTemplate(t.Context(), "pools", first.Namespace, "app")
			assert.True(t, handled)
			if partial {
				assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(newBuild), newBuild))
			assert.Nil(t, newBuild.DeletionTimestamp)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(first), first))
			assert.NotNil(t, first.DeletionTimestamp)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(second), second))
			assert.Equal(t, 2, deletes)
			if partial {
				assert.Nil(t, second.DeletionTimestamp)
				// Retry the failed Build specifically, preserving the new sibling.
				handled, err = m.DeleteCatalogTemplate(t.Context(), "pools", second.Namespace, second.Name)
				require.NoError(t, err)
				assert.True(t, handled)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(second), second))
				assert.NotNil(t, second.DeletionTimestamp)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(newBuild), newBuild))
				assert.Nil(t, newBuild.DeletionTimestamp)
			} else {
				assert.NotNil(t, second.DeletionTimestamp)
			}
		})
	}
}
