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
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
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
	ready := newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	pending := newCatalogFixture(t, c, ready.Namespace, "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhasePending, 200, nil)
	newCatalogFixture(t, c, "team-b", "hidden", "st-22222222222222222222", v1alpha1.SandboxTemplatePhaseReady, 300, nil)
	defer CreateSandboxPool(t, sc, "legacy-pool", 0, CreateSandboxPoolOptions{Namespace: "team-b"})()
	resp, err := sc.ListTemplates(NewRequest(t, nil, nil, nil, adminTestUser()))
	require.Nil(t, err)
	require.Len(t, resp.Body, 2, "admin pools have cluster scope but Builds use the reservation namespace")
	byName := map[string]*models.TemplateInfo{}
	for _, info := range resp.Body {
		byName[info.TemplateID] = info
	}
	require.Contains(t, byName, "legacy-pool")
	assert.True(t, byName["legacy-pool"].Public)
	info := byName["app"]
	require.NotNil(t, info)
	assert.Equal(t, ready.Name, info.BuildID)
	assert.Equal(t, "ready", info.BuildStatus)
	assert.Equal(t, 2, info.BuildCount)
	assert.Equal(t, 2, info.CPUCount)
	assert.Equal(t, 512, info.MemoryMB)
	assert.False(t, info.Public)
	assert.Equal(t, []string{}, info.Aliases)
	assert.Equal(t, []string{"app"}, info.Names)
	assert.Equal(t, envdVersion, info.EnvdVersion)
	lists = 0
	for _, id := range []string{"app:default", ready.Name} {
		detail, err := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": id}, adminTestUser()))
		require.Nil(t, err)
		require.Len(t, detail.Body.Builds, 1)
		assert.Equal(t, "app", detail.Body.TemplateID)
		assert.Equal(t, ready.Name, detail.Body.Builds[0].BuildID)
		assert.True(t, detail.Body.Builds[0].FinishedAt.IsZero(), "unknown finish time must not be fabricated")
	}
	assert.Equal(t, 1, lists, "one group read for the name and none for an exact pin")
	_, err = sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": pending.Name}, adminTestUser()))
	assertTemplateError(t, err, 404) // An exact pin cannot fall back to another Ready Build.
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
			newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, func(v *v1alpha1.SandboxTemplate) {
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
	v := newCatalogFixture(t, c, "team-a", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhasePending, 100, nil)
	newCatalogFixture(t, c, "team-b", "other", "st-22222222222222222222", v1alpha1.SandboxTemplatePhaseReady, 300, nil)
	resp, err := sc.ListTemplates(NewRequest(t, map[string]string{"teamID": "team-b"}, nil, nil, user))
	require.Nil(t, err)
	require.Len(t, resp.Body, 1)
	assert.Equal(t, "waiting", resp.Body[0].BuildStatus)
	assert.Equal(t, v.Name, resp.Body[0].BuildID)
	_, err = sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, user))
	assertTemplateError(t, err, 404)
	for _, pool := range []string{"legacy-pool", "legacy.pool", "tags"} {
		defer CreateSandboxPool(t, sc, pool, 0, CreateSandboxPoolOptions{Namespace: v.Namespace})()
	}
	defer CreateSandboxPool(t, sc, "foreign", 0, CreateSandboxPoolOptions{Namespace: "team-b"})()
	alias := func(name string) *http.Request {
		return NewRequest(t, nil, nil, map[string]string{"alias": name}, user)
	}
	for _, name := range []string{"app", "app:default", v.Name, "legacy-pool", "legacy.pool", "tags"} {
		got, err := sc.GetTemplateAlias(alias(name))
		require.Nil(t, err, name)
		assert.Equal(t, strings.TrimSuffix(name, ":default"), got.Body.TemplateID)
		assert.False(t, got.Body.Public)
	}
	require.NoError(t, c.Delete(t.Context(), v))
	for _, name := range []string{"app", v.Name, "other", "foreign", "", "app:other", "missing", "legacy.name"} {
		_, err := sc.GetTemplateAlias(alias(name))
		assertTemplateError(t, err, 404)
	}
	_, err = sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app"}, nil))
	assertTemplateError(t, err, 401)
}

func TestTemplateCatalogLegacyAmbiguity(t *testing.T) {
	for _, kind := range []string{"pool", "checkpoint"} {
		t.Run(kind, func(t *testing.T) {
			sc, c := setupTemplateAPI(t)
			// V1 resolves only Ready Builds. V2 details and deletion still check for conflicts.
			v := newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhasePending, 100, nil)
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
	v := newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		for _, suffix := range []string{"", "/"} {
			for _, path := range []string{"/templates", "/v2/templates", "/templates/app", "/templates/aliases/app", "/v2/templates/app"} {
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
	for _, path := range []string{"/templates/app:default", adapters.CustomPrefix + "/api/templates/app"} {
		rec := serveTemplateRequest(sc.mux, http.MethodDelete, path, "")
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assert.Empty(t, rec.Body.String(), "accepted and duplicate DELETE must have no body")
	}
	_, err := sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app"}, adminTestUser()))
	assertTemplateError(t, err, http.StatusNotFound)
}

func TestTemplateV2DetailAndList(t *testing.T) {
	sc, c := setupTemplateAPI(t)
	const older = "st-00000000000000000000"
	const newer = "st-11111111111111111111"
	ready := newCatalogFixture(t, c, "sandbox-system", "app", older, v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	newCatalogFixture(t, c, "sandbox-system", "app", newer, v1alpha1.SandboxTemplatePhaseBuilding, 200, nil)
	newCatalogFixture(t, c, "sandbox-system", "draft", "st-22222222222222222222", v1alpha1.SandboxTemplatePhasePending, 300, nil)
	newCatalogFixture(t, c, "team-b", "app", "st-33333333333333333333", v1alpha1.SandboxTemplatePhaseReady, 400, nil)
	newCatalogFixture(t, c, "sandbox-system", "custom", "st-55555555555555555555", v1alpha1.SandboxTemplatePhaseReady, 450, func(v *v1alpha1.SandboxTemplate) {
		v.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = resource.MustParse("4")
	})
	req := func(id string, query map[string]string) *http.Request {
		return NewRequest(t, query, nil, map[string]string{"templateID": id}, adminTestUser())
	}
	detail, err := sc.GetTemplateV2(req("app", nil))
	require.Nil(t, err)
	require.Equal(t, "building", detail.Body.BuildStatus)
	require.NotNil(t, detail.Body.DefaultBuild)
	buildID := detail.Body.DefaultBuild.BuildID
	assert.NoError(t, uuid.Validate(buildID))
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
	assert.Equal(t, older, list.Body[0].BuildID)
	assert.Equal(t, "building", list.Body[0].BuildStatus)
	token := list.Headers["X-Next-Token"]
	require.NotEmpty(t, token)
	list, err = sc.ListTemplatesV2(req("", map[string]string{"limit": "1", "nextToken": token}))
	require.Nil(t, err)
	require.Len(t, list.Body, 1)
	assert.Equal(t, "custom", list.Body[0].TemplateID)
	assert.Equal(t, 4, list.Body[0].CPUCount)
	token = list.Headers["X-Next-Token"]
	require.NotEmpty(t, token)
	list, err = sc.ListTemplatesV2(req("", map[string]string{"limit": "1", "nextToken": token}))
	require.Nil(t, err)
	require.Len(t, list.Body, 1)
	assert.Equal(t, "draft", list.Body[0].TemplateID)
	assert.Empty(t, list.Headers["X-Next-Token"])

	for _, raw := range []string{"limit=0", "limit=101", "limit=", "limit=1&limit=2", "unknown=1", "nextToken=garbage"} {
		_, _, err := parseTemplatePage(raw)
		assertTemplateError(t, err, 400)
	}

	defer CreateSandboxPool(t, sc, "legacy-pool", 1)()
	legacy, err := sc.GetTemplateV2(req("legacy-pool", nil))
	require.Nil(t, err)
	require.NotNil(t, legacy.Body.DefaultBuild)
	assert.NoError(t, uuid.Validate(legacy.Body.DefaultBuild.BuildID))

	assert.NotEqual(t, legacy.Body.DefaultBuild.BuildID, buildID)

	// A Ready phase with a missing artifact cannot become the default.
	newCatalogFixture(t, c, ready.Namespace, "app", "st-44444444444444444444", v1alpha1.SandboxTemplatePhaseReady, 500, func(v *v1alpha1.SandboxTemplate) {
		v.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
	})
	detail, err = sc.GetTemplateV2(req("app", nil))
	require.Nil(t, err)
	require.NotNil(t, detail.Body.DefaultBuild)
	assert.Equal(t, buildID, detail.Body.DefaultBuild.BuildID)
	require.NoError(t, c.Delete(t.Context(), ready))
	detail, err = sc.GetTemplateV2(req("app", nil))
	require.Nil(t, err)
	assert.Nil(t, detail.Body.DefaultBuild)
}
