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

package e2b

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/templatebuild"
	testutils "github.com/openkruise/agents/test/utils"
)

func newCatalogFixture(t *testing.T, c client.Client, namespace, name, id string, phase v1alpha1.SandboxTemplateBuildPhase, created int64, mutate func(*v1alpha1.SandboxTemplate)) *v1alpha1.SandboxTemplate {
	t.Helper()
	v := testutils.NewTemplateVersion(namespace, name, id, phase, created)
	if mutate != nil {
		mutate(v)
	}
	require.NoError(t, c.Create(t.Context(), v))
	require.NoError(t, c.Status().Update(t.Context(), v))
	return v
}

func TestTemplateCatalogListAndDetails(t *testing.T) {
	lists := 0
	sc, c, cleanup := setupWithInfraCache(t, nil, false, func(p infracache.Provider) infracache.Provider {
		return cachetest.InterceptClient(p, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if _, ok := list.(*v1alpha1.SandboxTemplateList); ok {
					lists++
				}
				return c.List(ctx, list, opts...)
			},
		})
	})
	defer cleanup()
	ready := newCatalogFixture(t, c, "sandbox-system", "app", testutils.TemplateBuildID(0), v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	newCatalogFixture(t, c, ready.Namespace, "app", testutils.TemplateBuildID(1), v1alpha1.SandboxTemplatePhasePending, 200, nil)
	newCatalogFixture(t, c, "team-b", "hidden", testutils.TemplateBuildID(2), v1alpha1.SandboxTemplatePhaseReady, 300, nil)
	defer CreateSandboxPool(t, sc, "legacy-pool", 0, CreateSandboxPoolOptions{Namespace: "team-b"})()
	resp, err := sc.ListTemplates(NewRequest(t, nil, nil, nil, adminTestUser()))
	require.Nil(t, err)
	assert.Equal(t, 1, lists, "a list reads the template catalog once")
	require.Len(t, resp.Body, 2, "admin pools have cluster scope but Builds use the reservation namespace")
	byName := map[string]*models.TemplateInfo{}
	for _, info := range resp.Body {
		byName[info.TemplateID] = info
	}
	require.Contains(t, byName, "legacy-pool")
	assert.True(t, byName["legacy-pool"].Public)
	legacy, apiErr := sc.GetTemplateV2(NewRequest(t, nil, nil, map[string]string{"templateID": "legacy-pool"}, adminTestUser()))
	require.Nil(t, apiErr)
	require.NotNil(t, legacy.Body.DefaultBuild)
	require.NoError(t, uuid.Validate(legacy.Body.DefaultBuild.BuildID))
	assert.Equal(t, byName["legacy-pool"].BuildID, legacy.Body.DefaultBuild.BuildID)
	info := byName["app"]
	require.NotNil(t, info)
	assert.Equal(t, testutils.TemplateBuildID(0), info.BuildID)
	assert.Equal(t, "ready", info.BuildStatus)
	assert.Equal(t, 2, info.BuildCount)
	assert.Equal(t, 2, info.CPUCount)
	assert.Equal(t, 512, info.MemoryMB)
	assert.False(t, info.Public)
	assert.Equal(t, []string{}, info.Aliases)
	assert.Equal(t, []string{"app"}, info.Names)
	assert.Equal(t, envdVersion, info.EnvdVersion)
	lists = 0
	for _, id := range []string{"app:default", "app:" + testutils.TemplateBuildID(0)} {
		detail, err := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": id}, adminTestUser()))
		require.Nil(t, err)
		want := 1
		if id == "app:default" {
			want = 2
			assert.Equal(t, "waiting", detail.Body.BuildStatus)
			assert.Equal(t, testutils.TemplateBuildID(1), detail.Body.Builds[0].BuildID)
		}
		require.Len(t, detail.Body.Builds, want)
		assert.Equal(t, want, detail.Body.BuildCount)
		assert.Equal(t, "app", detail.Body.TemplateID)
		assert.Equal(t, testutils.TemplateBuildID(0), detail.Body.BuildID)
		assert.Equal(t, detail.Body.BuildID, detail.Body.Builds[want-1].BuildID)
		assert.Nil(t, detail.Body.Builds[want-1].FinishedAt, "unknown finish time must not be fabricated")
	}
	assert.Equal(t, 1, lists, "one group read for the name and none for an exact pin")
	_, err = sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app:" + testutils.TemplateBuildID(1)}, adminTestUser()))
	assertTemplateError(t, err, 404) // An exact pin cannot fall back to another Ready Build.
}

func TestTemplateUUIDNameCollidesWithBuildID(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	user := adminTestUser()
	name, id := testutils.TemplateBuildID(0), testutils.TemplateBuildID(1)
	newCatalogFixture(t, c, "sandbox-system", "app", name, v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	req := func(ref string) *http.Request {
		return NewRequest(t, nil, nil, map[string]string{"templateID": ref}, user)
	}
	alias := func() *http.Request {
		return NewRequest(t, nil, nil, map[string]string{"alias": name}, user)
	}
	_, err := sc.GetTemplate(req(name))
	assertTemplateError(t, err, http.StatusNotFound)
	_, err = sc.GetTemplateAlias(alias())
	assertTemplateError(t, err, http.StatusNotFound)

	draft, err := sc.ReserveTemplate(NewRequest(t, nil, map[string]string{"name": name}, nil, user))
	require.Nil(t, err)
	assert.Equal(t, name, draft.Body.TemplateID)
	newCatalogFixture(t, c, "sandbox-system", name, id, v1alpha1.SandboxTemplatePhaseReady, 200, nil)
	for _, pin := range []string{name, draft.Body.BuildID} {
		_, err = sc.GetTemplate(req(name + ":" + pin))
		assertTemplateError(t, err, http.StatusNotFound)
	}
	for _, ref := range []string{name, name + ":default", name + ":" + id} {
		detail, err := sc.GetTemplate(req(ref))
		require.Nil(t, err, ref)
		assert.Equal(t, id, detail.Body.BuildID, ref)
	}
	v2, err := sc.GetTemplateV2(req(name))
	require.Nil(t, err)
	require.NotNil(t, v2.Body.DefaultBuild)
	assert.Equal(t, id, v2.Body.DefaultBuild.BuildID)
	found, err := sc.GetTemplateAlias(alias())
	require.Nil(t, err)
	assert.Equal(t, name, found.Body.TemplateID)
	assigned, err := sc.AssignTemplateTags(NewRequest(t, nil, map[string]any{"target": name, "tags": []string{"stable"}}, nil, user))
	require.Nil(t, err)
	assert.Equal(t, id, assigned.Body.BuildID)

	_, err = sc.DeleteTemplate(req(name))
	require.Nil(t, err)
	_, err = sc.GetTemplateAlias(alias())
	assertTemplateError(t, err, http.StatusNotFound)
	original, err := sc.GetTemplate(req("app:" + name))
	require.Nil(t, err)
	assert.Equal(t, name, original.Body.BuildID)
}

func TestE2BListSkipsTemplatesWithoutCatalog(t *testing.T) {
	tmpl := sandboxmanager.TemplateInfo{Name: "app", State: templatebuild.Running}
	for _, v2 := range []bool{false, true} {
		assert.Nil(t, listedTemplateInfo(tmpl, v2))
	}
}

func TestTemplateCatalogProjection(t *testing.T) {
	for _, tt := range []struct {
		name              string
		containers        []corev1.Container
		cpu, memory, disk int
	}{
		{
			name: "resolve per unit and dimension before rounding totals",
			containers: []corev1.Container{
				{Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("200m"),
						corev1.ResourceMemory:           resource.MustParse("256.5Mi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("512Ki"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:      resource.MustParse("800m"),
						"test.example/resource": resource.MustParse("1"),
					},
				}},
				{Name: "worker", Image: "busybox", Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1200m")},
					Limits: corev1.ResourceList{
						corev1.ResourceMemory:           resource.MustParse("256.5Mi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("512Ki"),
					},
				}},
			},
			cpu: 2, memory: 513, disk: 1,
		},
		{
			name: "request only and fractional sizes",
			containers: []corev1.Container{{Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("1100m"),
					corev1.ResourceMemory:           resource.MustParse("512.25Mi"),
					corev1.ResourceEphemeralStorage: resource.MustParse("1"),
				},
			}}},
			cpu: 2, memory: 513, disk: 1,
		},
		{
			name:       "no declarations",
			containers: []corev1.Container{{}},
			cpu:        1, memory: 128,
		},
		{
			name: "limit only below minimum",
			containers: []corev1.Container{{Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("300m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
			}}},
			cpu: 1, memory: 128,
		},
		{
			name: "round each native amount up to millicores and bytes before summing",
			containers: []corev1.Container{
				{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1725200u"),
					corev1.ResourceMemory: resource.MustParse("512.1Mi"),
				}}},
				{Name: "worker", Image: "busybox", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("108900u"),
					corev1.ResourceMemory: resource.MustParse("512.9Mi"),
				}}},
				{Name: "helper", Image: "busybox", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("165900u"),
				}}},
			},
			// 1726 + 109 + 166 = 2001m. The two memory amounts sum to 1025 MiB plus one byte.
			cpu: 3, memory: 1026,
		},
		{
			name: "native conversion and multi-unit totals exceeding int64",
			containers: []corev1.Container{
				{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceCPU:              resource.MustParse("10P"),
					corev1.ResourceEphemeralStorage: resource.MustParse("4Ei"),
				}}},
				{Name: "worker", Image: "busybox", Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("4Ei")},
				}},
			},
			cpu: math.MaxInt32, memory: 128, disk: math.MaxInt32,
		},
		{
			name: "int32 ceiling",
			containers: []corev1.Container{{Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10000000000"), corev1.ResourceMemory: resource.MustParse("2Pi")},
			}}},
			cpu: math.MaxInt32, memory: math.MaxInt32,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sc, c := setupTemplateAPI(t)
			newCatalogFixture(t, c, "sandbox-system", "app", testutils.TemplateBuildID(0), v1alpha1.SandboxTemplatePhaseReady, 100, func(v *v1alpha1.SandboxTemplate) {
				business := v.Spec.Template.Spec.Containers[0]
				business.Resources = tt.containers[0].Resources
				v.Spec.Template.Spec.Containers = append([]corev1.Container{business}, tt.containers[1:]...)
			})
			check := func(cpu, memory, disk int) {
				t.Helper()
				assert.Equal(t, tt.cpu, cpu)
				assert.Equal(t, tt.memory, memory)
				assert.Equal(t, tt.disk, disk)
			}
			for _, v2 := range []bool{false, true} {
				resp, err := sc.listTemplates(NewRequest(t, nil, nil, nil, adminTestUser()), v2)
				require.Nil(t, err)
				require.Len(t, resp.Body, 1)
				info := resp.Body[0]
				check(info.CPUCount, info.MemoryMB, info.DiskSizeMB)
			}
			detail, err := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			require.Nil(t, err)
			require.Len(t, detail.Body.Builds, 1)
			build := detail.Body.Builds[0]
			check(build.CPUCount, build.MemoryMB, build.DiskSizeMB)
			history, err := sc.ListTemplateBuilds(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			require.Nil(t, err)
			require.Len(t, history.Body, 1)
			check(history.Body[0].CPUCount, history.Body[0].MemoryMB, history.Body[0].DiskSizeMB)
			v2, err := sc.GetTemplateV2(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			require.Nil(t, err)
			current := v2.Body.DefaultBuild
			require.NotNil(t, current)
			check(current.CPUCount, current.MemoryMB, current.DiskSizeMB)
			_, err = sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app"}, adminTestUser()))
			assert.Nil(t, err)
		})
	}
}

func TestTemplateCatalogScopeAndAliasFallback(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	user := &models.CreatedTeamAPIKey{ID: uuid.New(), Team: &models.Team{Name: "team-a"}}
	v := newCatalogFixture(t, c, "team-a", "app", testutils.TemplateBuildID(0), v1alpha1.SandboxTemplatePhasePending, 100, nil)
	newCatalogFixture(t, c, "team-b", "other", testutils.TemplateBuildID(2), v1alpha1.SandboxTemplatePhaseReady, 300, nil)
	resp, err := sc.ListTemplates(NewRequest(t, map[string]string{"teamID": "team-b"}, nil, nil, user))
	require.Nil(t, err)
	require.Len(t, resp.Body, 1)
	assert.Equal(t, "waiting", resp.Body[0].BuildStatus)
	assert.Equal(t, testutils.TemplateBuildID(0), resp.Body[0].BuildID)
	_, err = sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, user))
	assertTemplateError(t, err, 404)
	for _, pool := range []string{"legacy-pool", "legacy.pool", "tags"} {
		defer CreateSandboxPool(t, sc, pool, 0, CreateSandboxPoolOptions{Namespace: v.Namespace})()
	}
	defer CreateSandboxPool(t, sc, "foreign", 0, CreateSandboxPoolOptions{Namespace: "team-b"})()
	alias := func(name string) *http.Request {
		return NewRequest(t, nil, nil, map[string]string{"alias": name}, user)
	}
	normalized, apiErr := sc.GetTemplateAlias(alias(" App "))
	require.Nil(t, apiErr)
	assert.Equal(t, "app", normalized.Body.TemplateID)
	for _, name := range []string{"app", "app:default", "legacy-pool", "legacy.pool", "tags"} {
		got, err := sc.GetTemplateAlias(alias(name))
		require.Nil(t, err, name)
		assert.Equal(t, strings.TrimSuffix(name, ":default"), got.Body.TemplateID)
		assert.False(t, got.Body.Public)
	}
	require.NoError(t, c.Delete(t.Context(), v))
	for _, name := range []string{"app", testutils.TemplateBuildID(0), "other", "foreign", "", "app:other", "missing", "legacy.name"} {
		_, err := sc.GetTemplateAlias(alias(name))
		assertTemplateError(t, err, 404)
	}
	_, err = sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app"}, nil))
	assertTemplateError(t, err, 401)
}

func TestTemplateCreationNameConflicts(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	defer CreateSandboxPool(t, sc, "pool", 0, CreateSandboxPoolOptions{Namespace: "team-a"})()
	defer CreateCheckpointAndTemplateInNamespace(t, sc, "team-a", "legacy", "snapshot", adminTestUser().ID.String(), "box", "2026-11-21T00:00:00Z")()

	team := &models.CreatedTeamAPIKey{Team: &models.Team{Name: "team-a"}}
	other := &models.CreatedTeamAPIKey{Team: &models.Team{Name: "team-b"}}
	// A bare UUID is a logical name even if another group already owns that Build ID.
	id := testutils.TemplateBuildID(7)
	newCatalogFixture(t, c, "team-a", "existing", id, v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	spec := json.RawMessage(`{"containers":[{"name":"app","image":"busybox"}]}`)
	created, apiErr := sc.createCustomTemplate(NewRequest(t, nil, map[string]any{"name": id, "spec": spec}, nil, team))
	require.Nil(t, apiErr)
	assert.Equal(t, id, created.Body.TemplateID)

	for _, name := range []string{"pool", "snapshot"} {
		custom := map[string]any{"name": name, "spec": spec}
		build := map[string]string{"name": name + ":default"}
		for _, caller := range []*models.CreatedTeamAPIKey{adminTestUser(), team} {
			_, apiErr := sc.createCustomTemplate(NewRequest(t, nil, custom, nil, caller))
			assertTemplateError(t, apiErr, http.StatusConflict)
			_, apiErr = sc.ReserveTemplate(NewRequest(t, nil, build, nil, caller))
			assertTemplateError(t, apiErr, http.StatusConflict)
		}
		var versions v1alpha1.SandboxTemplateList
		require.NoError(t, c.List(t.Context(), &versions, client.MatchingLabels{v1alpha1.LabelTemplateName: name}))
		assert.Empty(t, versions.Items)

		// Another team can use the name and add a Build to the same group.
		_, apiErr = sc.createCustomTemplate(NewRequest(t, nil, custom, nil, other))
		require.Nil(t, apiErr)
		_, apiErr = sc.ReserveTemplate(NewRequest(t, nil, build, nil, other))
		require.Nil(t, apiErr)
	}
}

func TestTemplateCreationLookupFailure(t *testing.T) {
	sc, c, cleanup := setupWithInfraCache(t, nil, false, func(p infracache.Provider) infracache.Provider {
		return &templateViewCacheSpy{Provider: p, pickErr: context.DeadlineExceeded}
	})
	defer cleanup()
	custom := map[string]any{"name": "app", "spec": json.RawMessage(`{"containers":[{"name":"app","image":"busybox"}]}`)}
	_, apiErr := sc.createCustomTemplate(NewRequest(t, nil, custom, nil, adminTestUser()))
	assertTemplateError(t, apiErr, http.StatusServiceUnavailable)
	_, apiErr = sc.ReserveTemplate(NewRequest(t, nil, map[string]string{"name": "app"}, nil, adminTestUser()))
	assertTemplateError(t, apiErr, http.StatusServiceUnavailable)
	var versions v1alpha1.SandboxTemplateList
	require.NoError(t, c.List(t.Context(), &versions))
	assert.Empty(t, versions.Items)
}

func TestTemplateCatalogLegacyAmbiguity(t *testing.T) {
	for _, kind := range []string{"pool", "checkpoint"} {
		t.Run(kind, func(t *testing.T) {
			sc, c := setupTemplateAPI(t)
			// V1 resolves only Ready Builds. V2 details and deletion still check for conflicts.
			v := newCatalogFixture(t, c, "sandbox-system", "app", testutils.TemplateBuildID(0), v1alpha1.SandboxTemplatePhasePending, 100, nil)
			if kind == "pool" {
				defer CreateSandboxPool(t, sc, "app", 0)()
			} else {
				defer CreateCheckpointAndTemplateInNamespace(t, sc, Namespace, "legacy", "app", adminTestUser().ID.String(), "box", "2026-11-21T00:00:00Z")()
			}
			_, apiErr := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			assertTemplateError(t, apiErr, 404)
			_, apiErr = sc.GetTemplateV2(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			assertTemplateError(t, apiErr, 409)
			_, apiErr = sc.DeleteTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			assertTemplateError(t, apiErr, 409)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
			assert.Nil(t, v.DeletionTimestamp)
		})
	}
}

func TestTemplateCatalogRoutes(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	v := newCatalogFixture(t, c, "sandbox-system", "app", testutils.TemplateBuildID(0), v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		for _, suffix := range []string{"", "/"} {
			for _, path := range []string{"/templates", "/v2/templates", "/templates/app", "/templates/aliases/app", "/v2/templates/app", "/templates/app/builds"} {
				rec := serveTemplateRequest(sc.mux, http.MethodGet, prefix+path+suffix, "")
				require.Equal(t, http.StatusOK, rec.Code, "%s: %s", prefix+path+suffix, rec.Body.String())
				assert.True(t, json.Valid(rec.Body.Bytes()))
			}
		}
	}
	defer CreateCheckpointAndTemplateInNamespace(t, sc, Namespace, "legacy-dev", "app:dev", adminTestUser().ID.String(), "source-sandbox", "2024-07-01T00:00:01Z")()
	synctest.Test(t, func(t *testing.T) {
		for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
			rec := serveTemplateRequest(sc.mux, http.MethodDelete, prefix+"/templates/app:dev", "")
			require.Equal(t, http.StatusNoContent, rec.Code, "%s", rec.Body.String())
			assert.Empty(t, rec.Body.String())
			err := c.Get(t.Context(), client.ObjectKey{Namespace: Namespace, Name: "legacy-dev"}, &v1alpha1.Checkpoint{})
			require.True(t, apierrors.IsNotFound(err), "expected legacy checkpoint deletion, got %v", err)
		}
	})
	require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
	assert.Nil(t, v.DeletionTimestamp)
	for _, path := range []string{"/templates/%20APP%20:default", adapters.CustomPrefix + "/api/templates/app"} {
		rec := serveTemplateRequest(sc.mux, http.MethodDelete, path, "")
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assert.Empty(t, rec.Body.String(), "accepted and duplicate DELETE must have no body")
	}
	_, err := sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app"}, adminTestUser()))
	assertTemplateError(t, err, http.StatusNotFound)
}

func TestTemplateV2DetailAndHistory(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	older, newer := testutils.TemplateBuildID(0), testutils.TemplateBuildID(1)
	ready := newCatalogFixture(t, c, "sandbox-system", "app", older, v1alpha1.SandboxTemplatePhaseReady, 100, withTagAnnotation(`{"v1":"2026-12-08T10:00:00Z"}`))
	newCatalogFixture(t, c, "sandbox-system", "app", newer, v1alpha1.SandboxTemplatePhaseBuilding, 200, withTagAnnotation(`{"v1":"2026-12-08T11:00:00Z"}`))
	newCatalogFixture(t, c, "sandbox-system", "draft", testutils.TemplateBuildID(2), v1alpha1.SandboxTemplatePhasePending, 300, nil)
	newCatalogFixture(t, c, "team-b", "app", testutils.TemplateBuildID(3), v1alpha1.SandboxTemplatePhaseReady, 400, nil)
	req := func(id string, query map[string]string) *http.Request {
		return NewRequest(t, query, nil, map[string]string{"templateID": id}, adminTestUser())
	}
	detail, err := sc.GetTemplateV2(req(" App ", nil))
	require.Nil(t, err)
	require.Equal(t, "building", detail.Body.BuildStatus)
	require.NotNil(t, detail.Body.DefaultBuild)
	assert.Equal(t, older, detail.Body.DefaultBuild.BuildID)
	status, err := sc.GetTemplateBuildStatus(NewRequest(t, nil, nil, map[string]string{
		"templateID": "app", "buildID": detail.Body.DefaultBuild.BuildID,
	}, adminTestUser()))
	require.Nil(t, err)
	assert.Equal(t, older, status.Body.BuildID)
	assert.Equal(t, "ready", detail.Body.DefaultBuild.Status)
	assert.Equal(t, envdVersion, detail.Body.DefaultBuild.EnvdVersion)
	assert.Equal(t, 2, detail.Body.BuildCount)
	assert.True(t, detail.Body.CreatedAt.Equal(time.Unix(100, 0)))
	draft, err := sc.GetTemplateV2(req("draft", nil))
	require.Nil(t, err)
	assert.Equal(t, "waiting", draft.Body.BuildStatus)
	assert.Nil(t, draft.Body.DefaultBuild)
	encoded, marshalErr := json.Marshal(draft.Body)
	require.NoError(t, marshalErr)
	assert.NotContains(t, string(encoded), "defaultBuild")
	_, err = sc.GetTemplateV2(req("missing", nil))
	assertTemplateError(t, err, 404)
	_, err = sc.GetTemplateV2(req("app:default", nil))
	assertTemplateError(t, err, 400)

	list, err := sc.ListTemplatesV2(req("", map[string]string{"limit": "1"}))
	require.Nil(t, err)
	require.Len(t, list.Body, 1)
	assert.Equal(t, "draft", list.Body[0].TemplateID)
	token := list.Headers["X-Next-Token"]
	require.NotEmpty(t, token)
	list, err = sc.ListTemplatesV2(req("", map[string]string{"limit": "1", "nextToken": token}))
	require.Nil(t, err)
	require.Len(t, list.Body, 1)
	assert.Equal(t, older, list.Body[0].BuildID)
	assert.Equal(t, "building", list.Body[0].BuildStatus)
	assert.Empty(t, list.Headers["X-Next-Token"])

	page, err := sc.ListTemplateBuilds(req(" APP ", map[string]string{"limit": "1"}))
	require.Nil(t, err)
	require.Len(t, page.Body, 1)
	assert.Equal(t, newer, page.Body[0].BuildID)
	assert.Empty(t, page.Body[0].Tags)
	token = page.Headers["X-Next-Token"]
	require.NotEmpty(t, token)
	page, err = sc.ListTemplateBuilds(req("app", map[string]string{"limit": "1", "nextToken": token}))
	require.Nil(t, err)
	require.Len(t, page.Body, 1)
	assert.Equal(t, older, page.Body[0].BuildID)
	assert.Equal(t, []string{"default", "v1"}, page.Body[0].Tags)
	assert.Empty(t, page.Headers["X-Next-Token"])
	for _, query := range []map[string]string{{"statuses": "ready"}, {"tags": " V1 "}, {"tags": " DEFAULT "}} {
		page, err := sc.ListTemplateBuilds(req("app", query))
		require.Nil(t, err)
		require.Len(t, page.Body, 1)
		assert.Equal(t, older, page.Body[0].BuildID)
	}
	page, err = sc.ListTemplateBuilds(req("app", map[string]string{"statuses": "building", "tags": "v1"}))
	require.Nil(t, err)
	assert.Empty(t, page.Body)
	_, err = sc.ListTemplateBuilds(req("missing", nil))
	assertTemplateError(t, err, 404)
	for _, raw := range []string{"statuses=invalid", "tags=v1,", "limit=0", "limit=101", "limit=", "limit=1&limit=2", "unknown=1", "nextToken=garbage"} {
		r := req("app", nil)
		r.URL.RawQuery = raw
		_, err := sc.ListTemplateBuilds(r)
		assertTemplateError(t, err, 400)
	}

	// A Ready phase with a missing artifact cannot become the default.
	newCatalogFixture(t, c, ready.Namespace, "app", testutils.TemplateBuildID(4), v1alpha1.SandboxTemplatePhaseReady, 500, func(v *v1alpha1.SandboxTemplate) {
		v.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
		withTagAnnotation(`{"v1":"2026-12-08T11:00:00Z"}`)(v)
	})
	detail, err = sc.GetTemplateV2(req("app", nil))
	require.Nil(t, err)
	require.NotNil(t, detail.Body.DefaultBuild)
	assert.Equal(t, older, detail.Body.DefaultBuild.BuildID)
	require.NoError(t, c.Delete(t.Context(), ready))
	detail, err = sc.GetTemplateV2(req("app", nil))
	require.Nil(t, err)
	assert.Nil(t, detail.Body.DefaultBuild)
	page, err = sc.ListTemplateBuilds(req("app", map[string]string{"tags": "default,v1"}))
	require.Nil(t, err)
	assert.Empty(t, page.Body)
}

func TestTemplateListCreationOrder(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	for i, name := range []string{"alpha", "zulu", "beta", "alpha"} {
		// A later rebuild of alpha must not move the template to the front.
		newCatalogFixture(t, c, "sandbox-system", name, testutils.TemplateBuildID(i),
			v1alpha1.SandboxTemplatePhaseReady, []int64{100, 200, 200, 300}[i], nil)
	}
	for _, version := range []string{"", "/v2"} {
		var ids []string
		path := version + "/templates"
		if version != "" {
			path += "?limit=1"
		}
		for {
			w := serveTemplateRequest(sc.mux, http.MethodGet, path, "")
			require.Equal(t, http.StatusOK, w.Code)
			var page []models.TemplateInfo
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
			for _, tmpl := range page {
				ids = append(ids, tmpl.TemplateID)
			}
			token := w.Header().Get("X-Next-Token")
			if token == "" {
				break
			}
			require.Less(t, len(ids), 3)
			path = version + "/templates?limit=1&nextToken=" + token
		}
		assert.Equal(t, []string{"beta", "zulu", "alpha"}, ids)
	}
}

func TestTemplateBuildHistoryCursorTies(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	want := []string{testutils.TemplateBuildID(0), testutils.TemplateBuildID(1)}
	for _, id := range want {
		newCatalogFixture(t, c, "sandbox-system", "app", id, v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	}
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		for _, suffix := range []string{"", "/builds"} {
			path := prefix + "/templates/app" + suffix + "?limit=1"
			for page, expected := range want {
				w := serveTemplateRequest(sc.mux, http.MethodGet, path, "")
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				var builds []models.TemplateBuildV2
				if suffix == "" {
					var detail models.Template
					require.NoError(t, json.Unmarshal(w.Body.Bytes(), &detail))
					assert.Equal(t, 2, detail.BuildCount)
					assert.Equal(t, want[1], detail.BuildID)
					builds = detail.Builds
				} else {
					require.NoError(t, json.Unmarshal(w.Body.Bytes(), &builds))
				}
				require.Len(t, builds, 1)
				assert.Equal(t, expected, builds[0].BuildID)
				token := w.Header().Get("X-Next-Token")
				if page == 0 {
					require.NotEmpty(t, token)
					path += "&nextToken=" + token
				} else {
					assert.Empty(t, token)
				}
			}
		}
	}
}
