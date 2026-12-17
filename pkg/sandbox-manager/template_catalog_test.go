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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	testutils "github.com/openkruise/agents/test/utils"
)

func createCatalogVersion(t *testing.T, c client.Client, version *v1alpha1.SandboxTemplate) {
	t.Helper()
	require.NoError(t, c.Create(t.Context(), version))
	require.NoError(t, c.Status().Update(t.Context(), version))
}

func interceptCatalogClient(m *SandboxManager, funcs interceptor.Funcs) {
	backend := m.infra.(*sandboxcr.Infra)
	backend.Cache = cachetest.InterceptClient(backend.Cache, funcs)
}

func TestCatalogSelectionListScope(t *testing.T) {
	const pin, shaped = "st-00000000000000000000", "st-aaaaaaaaaaaaaaaaaaaa"
	for _, tt := range []struct {
		name, id, selector string
	}{
		{"logical name", "app", "app"},
		{"exact ID shadows group", pin, ""},
		{"absent ID falls back to group", shaped, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			// The exact ID and a same-named group must be resolved from one snapshot.
			for name, id := range map[string]string{"app": pin, pin: "st-11111111111111111111", shaped: "st-22222222222222222222"} {
				createCatalogVersion(t, c, testutils.NewTemplateVersion("team-a", name, id, v1alpha1.SandboxTemplatePhaseReady, 100))
			}
			lists := 0
			interceptCatalogClient(m, interceptor.Funcs{List: func(ctx context.Context, underlying client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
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
			exists, err = m.TemplateExists(t.Context(), "team-a", tt.id)
			require.NoError(t, err)
			assert.False(t, exists, "a deleting pin must not fall through to the group")
			if tt.id == pin {
				var sibling v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "team-a", Name: "st-11111111111111111111"}, &sibling))
				assert.Nil(t, sibling.DeletionTimestamp)
			}
		})
	}
}

func TestDeleteCatalogTemplateDecisionAndUIDGuard(t *testing.T) {
	m, c := setupTestManager(t)
	_, err := m.DeleteCatalogTemplate(t.Context(), "pools", "", "app")
	assert.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
	for _, missing := range []string{"missing", ""} {
		handled, err := m.DeleteCatalogTemplate(t.Context(), "pools", "team-a", missing)
		require.NoError(t, err)
		assert.False(t, handled)
	}

	v := testutils.NewTemplateVersion("team-a", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhasePending, 100)
	createCatalogVersion(t, c, v)
	// A pending Build still owns its name. Both lookup and deletion must
	// report a conflict instead of falling back to the legacy pool.
	pool := &v1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Namespace: "pools", Name: "app"}}
	require.NoError(t, c.Create(t.Context(), pool))
	_, err = m.ResolveTemplateBuild(t.Context(), pool.Namespace, ResolveTemplateBuildOptions{Namespace: v.Namespace, Name: pool.Name})
	assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
	handled, err := m.DeleteCatalogTemplate(t.Context(), pool.Namespace, v.Namespace, pool.Name)
	assert.True(t, handled)
	assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
	require.NoError(t, c.Delete(t.Context(), pool))

	// The selected UID is stale by the time the delete reads the object.
	interceptCatalogClient(m, interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if err := c.List(ctx, list, opts...); err != nil {
			return err
		}
		if versions, ok := list.(*v1alpha1.SandboxTemplateList); ok {
			require.Len(t, versions.Items, 1)
			versions.Items[0].UID = "previous-uid"
		}
		return nil
	}})
	handled, err = m.DeleteCatalogTemplate(t.Context(), "pools", v.Namespace, "app")
	assert.True(t, handled)
	assert.Equal(t, managererrors.ErrorConflict, managererrors.GetErrCode(err))
	assert.ErrorContains(t, err, "replaced")
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
	assert.Nil(t, v.DeletionTimestamp)
}

func TestTemplateCatalogReadErrors(t *testing.T) {
	m, _ := setupTestManager(t, config.SandboxManagerOptions{SandboxNamespace: "builds"})
	cause := errors.New("catalog read unavailable")
	reads := 0
	fail := func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		assert.LessOrEqual(t, time.Until(deadline), templateRequestTimeout)
		reads++
		return cause
	}
	interceptCatalogClient(m, interceptor.Funcs{
		Get: func(ctx context.Context, _ client.WithWatch, _ client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			return fail(ctx)
		},
		List: func(ctx context.Context, _ client.WithWatch, _ client.ObjectList, _ ...client.ListOption) error {
			return fail(ctx)
		},
	})
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
		assert.ErrorIs(t, err, cause)
		assert.Equal(t, 1, reads)
		reads = 0
	}
	// Namespaces outside the cache scope must not trigger reads.
	entries, err := m.ListTemplateCatalog(ctx, "sandbox-system")
	require.NoError(t, err)
	assert.Empty(t, entries)
	for _, name := range []string{"app", "st-01234567890123456789"} {
		build, err := m.ResolveTemplateBuild(ctx, "", ResolveTemplateBuildOptions{Namespace: "sandbox-system", Name: name})
		require.NoError(t, err)
		assert.Nil(t, build)
		assert.Zero(t, reads)
		_, err = m.ResolveTemplateBuild(ctx, "pools", ResolveTemplateBuildOptions{Namespace: "builds", Name: name})
		check(err)
	}
	_, err = m.ListTemplateCatalog(ctx, "builds")
	check(err)
	_, err = m.TemplateExists(ctx, "builds", "app")
	check(err)
	_, err = m.GetCatalogEntry(ctx, "pools", "builds", "app")
	check(err)
	_, err = m.DeleteCatalogTemplate(ctx, "pools", "builds", "app")
	check(err)
}

func TestTemplateCatalogSelection(t *testing.T) {
	const (
		olderID, newerID       = "st-00000000000000000000", "st-11111111111111111111"
		ready, pending, failed = v1alpha1.SandboxTemplatePhaseReady, v1alpha1.SandboxTemplatePhasePending, v1alpha1.SandboxTemplatePhaseFailed
	)
	for _, tt := range []struct {
		name                          string
		older, newer                  v1alpha1.SandboxTemplateBuildPhase
		tie, invalid, deleting, stale bool
		want                          string
		count                         int
	}{
		{name: "ready beats newer pending", older: ready, newer: pending, want: olderID, count: 2},
		{name: "ready beats newer failed", older: ready, newer: failed, want: olderID, count: 2},
		{name: "unready group newest", older: pending, newer: failed, want: newerID, count: 2},
		{name: "tie uses build name", older: ready, newer: ready, tie: true, want: newerID, count: 2},
		{name: "projection does not impose manager policy", older: pending, newer: ready, invalid: true, want: newerID, count: 2},
		{name: "cleanup excluded", older: pending, newer: ready, deleting: true, want: olderID, count: 1},
		{name: "latest created ready", older: ready, newer: ready, want: newerID, count: 2},
		{name: "unready tie uses build name", older: pending, newer: failed, tie: true, want: newerID, count: 2},
		{name: "stale ready cannot replace ready", older: ready, newer: ready, stale: true, want: olderID, count: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			older := testutils.NewTemplateVersion("team-a", "app", olderID, tt.older, 100)
			newer := testutils.NewTemplateVersion("team-a", "app", newerID, tt.newer, 200)
			if tt.tie {
				newer.CreationTimestamp = older.CreationTimestamp
			}
			if tt.invalid {
				newer.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("500m")
			}
			if tt.stale {
				newer.Generation = 2
			}
			createCatalogVersion(t, c, older)
			createCatalogVersion(t, c, newer)
			if tt.deleting {
				require.NoError(t, c.Delete(t.Context(), newer))
			}
			entries, err := m.ListTemplateCatalog(t.Context(), "team-a")
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, tt.want, entries[0].Build.BuildID)
			assert.Equal(t, tt.count, entries[0].BuildCount)
			detail, err := m.GetCatalogEntry(t.Context(), "pools", "team-a", "app")
			require.NoError(t, err)
			assert.Equal(t, &entries[0], detail, "list and detail must pick the same default and latest Build")
			if tt.older == ready || (tt.newer == ready && !tt.deleting) {
				build, err := m.ResolveTemplateBuild(t.Context(), "pools", ResolveTemplateBuildOptions{Namespace: "team-a", Name: "app"})
				require.NoError(t, err)
				require.NotNil(t, build)
				assert.Equal(t, tt.want, build.BuildID)
			}
			if tt.invalid {
				assert.False(t, entries[0].Build.ProjectionValid)
			}
		})
	}
}

func TestResolveTemplateBuildReadsSelectedVersion(t *testing.T) {
	const pin = "st-11111111111111111111"
	pending := func(v *v1alpha1.SandboxTemplate) { v.Status.Phase = v1alpha1.SandboxTemplatePhasePending }
	for _, tt := range []struct {
		name, template, buildID string
		vanished                bool
		mutate                  func(*v1alpha1.SandboxTemplate)
	}{
		{name: "named", template: "app"},
		{name: "Build-shaped name", template: pin},
		{name: "explicit Build ID", template: "app", buildID: pin},
		{name: "unready exact Build ID", template: pin, mutate: pending},
		{name: "selected Build no longer Ready", template: "app", mutate: pending},
		{name: "selected Build disappeared", template: "app", vanished: true},
		{name: "selected Build replaced", template: "app", mutate: func(v *v1alpha1.SandboxTemplate) { v.UID = "replacement" }},
		{name: "selected artifact changed", template: "app", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Status.Artifacts[0].Value = "new-checkpoint"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			winner := testutils.NewTemplateVersion("team-a", "app", pin, v1alpha1.SandboxTemplatePhaseReady, 200)
			winner.Status.Artifacts = []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint, Name: "artifact", Value: "checkpoint"}}
			createCatalogVersion(t, c, winner)
			createCatalogVersion(t, c, testutils.NewTemplateVersion(winner.Namespace, tt.template, "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100))

			gets, lists := 0, 0
			interceptCatalogClient(m, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					lists++
					selector := (&client.ListOptions{}).ApplyOptions(opts).FieldSelector
					require.NotNil(t, selector)
					assert.Equal(t, "templateName=app", selector.String())
					return c.List(ctx, list, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					gets++
					require.Equal(t, client.ObjectKeyFromObject(winner), key)
					if tt.vanished {
						return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxtemplates"}, key.Name)
					}
					err := c.Get(ctx, key, obj, opts...)
					if err == nil && tt.mutate != nil {
						tt.mutate(obj.(*v1alpha1.SandboxTemplate))
					}
					return err
				},
			})
			opts := ResolveTemplateBuildOptions{Namespace: winner.Namespace, Name: tt.template, BuildID: tt.buildID}
			build, err := m.ResolveTemplateBuild(t.Context(), "pools", opts)
			assert.Equal(t, 1, gets)
			if tt.template == pin || tt.buildID != "" {
				assert.Zero(t, lists)
			} else {
				assert.Equal(t, 1, lists)
			}
			if tt.vanished || tt.mutate != nil {
				assert.Equal(t, managererrors.ErrorNotFound, managererrors.GetErrCode(err))
				assert.Nil(t, build)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, build)
			assert.Equal(t, pin, build.BuildID)
			assert.Equal(t, "checkpoint", build.CheckpointID)
		})
	}
}

func TestTemplateCatalogExistenceAndDetails(t *testing.T) {
	m, c := setupTestManager(t)
	const name = "st-aaaaaaaaaaaaaaaaaaaa"
	for _, ns := range []string{"team-a", "team-b"} {
		createCatalogVersion(t, c, testutils.NewTemplateVersion(ns, name, "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100))
	}
	all, err := m.ListTemplateCatalog(t.Context(), "")
	require.NoError(t, err)
	assert.Len(t, all, 2, "same logical name in different namespaces must not merge")
	// An absent exact ID falls through to the logical name.
	build, err := m.ResolveTemplateBuild(t.Context(), "pools", ResolveTemplateBuildOptions{Namespace: "team-a", Name: name})
	require.NoError(t, err)
	require.NotNil(t, build)
	assert.Equal(t, "st-00000000000000000000", build.BuildID)
	detail, err := m.GetCatalogEntry(t.Context(), "pools", "team-c", name)
	require.NoError(t, err)
	assert.Nil(t, detail)
}

func TestDeleteCatalogSnapshotAndPartialFailure(t *testing.T) {
	for _, tt := range []struct {
		name    string
		partial bool
	}{
		{"group deletion", false},
		{"retry failed pin", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, c := setupTestManager(t)
			v := testutils.NewTemplateVersion("team-a", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100)
			captured := testutils.NewTemplateVersion(v.Namespace, "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhaseReady, 200)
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
			newBuild := testutils.NewTemplateVersion(v.Namespace, "app", "st-22222222222222222222", v1alpha1.SandboxTemplatePhasePending, 300)
			deletes := 0
			// A catalog delete must not enumerate consumers or patch deletion intent.
			interceptCatalogClient(m, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					options := (&client.ListOptions{}).ApplyOptions(opts)
					if options.Namespace == v.Namespace {
						_, isVersion := list.(*v1alpha1.SandboxTemplateList)
						require.True(t, isVersion, "only Versions may be listed in the target namespace")
					}
					return c.List(ctx, list, opts...)
				},
				Delete: func(ctx context.Context, underlying client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deletes++
					switch deletes {
					case 1:
						createCatalogVersion(t, c, newBuild)
					case 2:
						if tt.partial {
							return apierrors.NewServiceUnavailable("second delete failed")
						}
					}
					return underlying.Delete(ctx, obj, opts...)
				},
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					t.Fatal("catalog deletion must not patch resources")
					return nil
				},
			})
			handled, err := m.DeleteCatalogTemplate(t.Context(), "pools", v.Namespace, "app")
			require.True(t, handled)
			if tt.partial {
				assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, 2, deletes)
			checkDeletion := func(obj client.Object, deleting bool) {
				t.Helper()
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(obj), obj))
				assert.Equal(t, deleting, obj.GetDeletionTimestamp() != nil, obj.GetName())
			}
			checkDeletion(v, true)
			checkDeletion(captured, !tt.partial)
			checkDeletion(newBuild, false)
			// Retry just the failed pin. Repeating the accepted deletion must be safe.
			for range 2 {
				handled, err = m.DeleteCatalogTemplate(t.Context(), "pools", v.Namespace, captured.Name)
				require.NoError(t, err)
				assert.True(t, handled)
			}
			checkDeletion(captured, true)
			for _, consumer := range []client.Object{newBuild, pool, box} {
				checkDeletion(consumer, false)
			}
		})
	}
}
