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
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
)

func newCatalogFixture(t *testing.T, c client.Client, namespace, name, id string, phase v1alpha1.SandboxTemplateBuildPhase, created int64, mutate func(*v1alpha1.SandboxTemplate)) *v1alpha1.SandboxTemplate {
	t.Helper()
	resources := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("512Mi")}
	v := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: id, UID: types.UID(id + "-uid"), CreationTimestamp: metav1.NewTime(time.Unix(created, 0)), Labels: map[string]string{v1alpha1.LabelTemplateName: name}, Finalizers: []string{"test/retain"}},
		Spec:       v1alpha1.SandboxTemplateSpec{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "runtime", Image: "busybox:1.37", Resources: corev1.ResourceRequirements{Requests: resources, Limits: resources.DeepCopy()}}}}}},
		Status:     v1alpha1.SandboxTemplateStatus{Phase: phase},
	}
	if mutate != nil {
		mutate(v)
	}
	require.NoError(t, c.Create(t.Context(), v))
	require.NoError(t, c.Status().Update(t.Context(), v))
	return v
}

// catalogClientOverride retains the cache indexes while counting direct reads.
type catalogClientOverride struct {
	infracache.Provider
	client client.Client
}

func (c *catalogClientOverride) GetClient() client.Client {
	return c.client
}

func TestTemplateV1DetailReadsBuildGroupOnce(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	newCatalogFixture(t, c, "sandbox-system", "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhasePending, 200, nil)

	backend := sc.manager.GetInfra().(*sandboxcr.Infra)
	original := backend.Cache
	lists := 0
	backend.Cache = &catalogClientOverride{Provider: original, client: interceptor.NewClient(original.GetClient().(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*v1alpha1.SandboxTemplateList); ok {
				lists++
			}
			return c.List(ctx, list, opts...)
		},
	})}
	t.Cleanup(func() { backend.Cache = original })
	response, apiErr := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
	require.Nil(t, apiErr)
	require.Len(t, response.Body.Builds, 1)
	assert.Equal(t, "st-00000000000000000000", response.Body.Builds[0].BuildID)
	assert.Equal(t, 1, lists)
}

func TestNewTemplateCatalogListAndDetails(t *testing.T) {
	for _, tt := range []struct {
		name       string
		phase      v1alpha1.SandboxTemplateBuildPhase
		status     string
		detailCode int
		mutate     func(*v1alpha1.SandboxTemplate)
	}{
		{name: "ready", phase: v1alpha1.SandboxTemplatePhaseReady, status: "ready", detailCode: 200},
		{name: "pending", phase: v1alpha1.SandboxTemplatePhasePending, status: "waiting", detailCode: 404},
		{name: "building", phase: v1alpha1.SandboxTemplatePhaseBuilding, status: "building", detailCode: 404},
		{name: "failed", phase: v1alpha1.SandboxTemplatePhaseFailed, status: "error", detailCode: 404},
		{name: "draft", phase: v1alpha1.SandboxTemplatePhasePending, status: "waiting", detailCode: 404, mutate: func(v *v1alpha1.SandboxTemplate) { v.Spec.Template.Spec.Containers[0].Image = "" }},
		{name: "stale phase", phase: v1alpha1.SandboxTemplatePhaseReady, status: "waiting", detailCode: 404, mutate: func(v *v1alpha1.SandboxTemplate) { v.Generation = 2 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sc, c, cleanup := Setup(t)
			defer cleanup()
			v := newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", tt.phase, 100, tt.mutate)
			resp, apiErr := sc.ListTemplates(NewRequest(t, nil, nil, nil, adminTestUser()))
			require.Nil(t, apiErr)
			require.Equal(t, http.StatusOK, resp.Code)
			require.Len(t, resp.Body, 1)
			info := resp.Body[0]
			assert.Equal(t, "app", info.TemplateID)
			assert.Equal(t, v.Name, info.BuildID)
			assert.Equal(t, tt.status, info.BuildStatus)
			assert.Equal(t, 2, info.CPUCount)
			assert.Equal(t, 512, info.MemoryMB)
			assert.Equal(t, 1, info.BuildCount)
			assert.False(t, info.Public)
			assert.Equal(t, []string{}, info.Aliases)
			assert.Equal(t, []string{"app"}, info.Names)
			assert.Equal(t, envdVersion, info.EnvdVersion)
			for _, id := range []string{"app:default", v.Name} {
				details, err := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": id}, adminTestUser()))
				if tt.detailCode != 200 {
					require.NotNil(t, err)
					assert.Equal(t, tt.detailCode, err.Code)
				} else {
					require.Nil(t, err)
					assert.Equal(t, 200, details.Code)
					require.Len(t, details.Body.Builds, 1)
					assert.Equal(t, v.Name, details.Body.Builds[0].BuildID)
					assert.Equal(t, envdVersion, details.Body.Builds[0].EnvdVersion)
					assert.Equal(t, "app", details.Body.TemplateID)
					assert.True(t, details.Body.Builds[0].FinishedAt.IsZero(), "unknown finish time must not be fabricated")
				}
				existence, err := sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": id}, adminTestUser()))
				require.Nil(t, err)
				assert.Equal(t, 200, existence.Code)
				assert.False(t, existence.Body.Public)
				requested := id
				if id == "app:default" {
					requested = "app"
				}
				assert.Equal(t, requested, existence.Body.TemplateID)
			}
		})
	}
}

func TestNewTemplateCatalogProjection(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*v1alpha1.SandboxTemplate)
	}{
		{name: "multiple business containers", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Template.Spec.Containers = append(v.Spec.Template.Spec.Containers, v.Spec.Template.Spec.Containers[0])
		}},
		{name: "fractional CPU", mutate: func(v *v1alpha1.SandboxTemplate) {
			for _, r := range []corev1.ResourceList{v.Spec.Template.Spec.Containers[0].Resources.Requests, v.Spec.Template.Spec.Containers[0].Resources.Limits} {
				r[corev1.ResourceCPU] = resource.MustParse("500m")
			}
		}},
		{name: "fractional MiB", mutate: func(v *v1alpha1.SandboxTemplate) {
			for _, r := range []corev1.ResourceList{v.Spec.Template.Spec.Containers[0].Resources.Requests, v.Spec.Template.Spec.Containers[0].Resources.Limits} {
				r[corev1.ResourceMemory] = resource.MustParse("12345")
			}
		}},
		{name: "unequal limits", mutate: func(v *v1alpha1.SandboxTemplate) {
			v.Spec.Template.Spec.Containers[0].Resources.Limits[corev1.ResourceMemory] = resource.MustParse("1Gi")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sc, c, cleanup := Setup(t)
			defer cleanup()
			newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, tt.mutate)
			_, err := sc.ListTemplates(NewRequest(t, nil, nil, nil, adminTestUser()))
			require.NotNil(t, err)
			assert.Equal(t, 400, err.Code)
			_, err = sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			require.NotNil(t, err)
			assert.Equal(t, 400, err.Code)
			_, err = sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app"}, adminTestUser()))
			assert.Nil(t, err, "existence does not require a consumable resource projection")
		})
	}
}

func TestNewTemplateCatalogDefaultsAndScope(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	user := &models.CreatedTeamAPIKey{ID: uuid.New(), Name: "team-a-key", Team: &models.Team{Name: "team-a"}}
	newCatalogFixture(t, c, "team-a", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	newCatalogFixture(t, c, "team-a", "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhasePending, 200, nil)
	newCatalogFixture(t, c, "team-b", "other", "st-22222222222222222222", v1alpha1.SandboxTemplatePhaseReady, 300, nil)
	resp, err := sc.ListTemplates(NewRequest(t, map[string]string{"teamID": "team-b"}, nil, nil, user))
	require.Nil(t, err)
	require.Len(t, resp.Body, 1)
	assert.Equal(t, "st-00000000000000000000", resp.Body[0].BuildID)
	assert.Equal(t, 2, resp.Body[0].BuildCount)
	_, err = sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "other"}, user))
	require.NotNil(t, err)
	assert.Equal(t, 404, err.Code)
	for _, id := range []string{"", "app:other", "tags", "legacy.name"} {
		_, err = sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": id}, user))
		require.NotNil(t, err)
		assert.Equal(t, 404, err.Code)
	}
	_, err = sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app"}, nil))
	require.NotNil(t, err)
	assert.Equal(t, 401, err.Code)
}

func TestNewTemplateCatalogGroupingAndPoolMerge(t *testing.T) {
	for _, tt := range []struct {
		name               string
		older, newer       v1alpha1.SandboxTemplateBuildPhase
		tie, marker        bool
		wantID, wantStatus string
		count              int
	}{
		{name: "ready over pending", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhasePending, wantID: "st-00000000000000000000", wantStatus: "ready", count: 2},
		{name: "ready over failed", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhaseFailed, wantID: "st-00000000000000000000", wantStatus: "ready", count: 2},
		{name: "newest unready", older: v1alpha1.SandboxTemplatePhasePending, newer: v1alpha1.SandboxTemplatePhaseFailed, wantID: "st-11111111111111111111", wantStatus: "error", count: 2},
		{name: "ready tie", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhaseReady, tie: true, wantID: "st-11111111111111111111", wantStatus: "ready", count: 2},
		{name: "latest ready", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhaseReady, wantID: "st-11111111111111111111", wantStatus: "ready", count: 2},
		{name: "cleanup omitted", older: v1alpha1.SandboxTemplatePhaseReady, newer: v1alpha1.SandboxTemplatePhaseReady, marker: true, wantID: "st-00000000000000000000", wantStatus: "ready", count: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sc, c, cleanup := Setup(t)
			defer cleanup()
			newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", tt.older, 100, nil)
			newer := newCatalogFixture(t, c, "sandbox-system", "app", "st-11111111111111111111", tt.newer, 200, func(v *v1alpha1.SandboxTemplate) {
				if tt.tie {
					v.CreationTimestamp = metav1.NewTime(time.Unix(100, 0))
				}
			})
			if tt.marker {
				require.NoError(t, c.Delete(t.Context(), newer))
			}
			newCatalogFixture(t, c, "team-b", "hidden", "st-22222222222222222222", v1alpha1.SandboxTemplatePhaseReady, 300, nil)
			poolCleanup := CreateSandboxPool(t, sc, "legacy-pool", 0, CreateSandboxPoolOptions{Namespace: "team-b"})
			defer poolCleanup()
			resp, apiErr := sc.ListTemplates(NewRequest(t, nil, nil, nil, adminTestUser()))
			require.Nil(t, apiErr)
			require.Len(t, resp.Body, 2, "admin pools retain cluster scope but Builds use the reservation namespace")
			byName := map[string]*models.TemplateInfo{}
			for _, info := range resp.Body {
				byName[info.TemplateID] = info
			}
			require.Contains(t, byName, "legacy-pool")
			assert.True(t, byName["legacy-pool"].Public)
			require.Contains(t, byName, "app")
			assert.Equal(t, tt.wantID, byName["app"].BuildID)
			assert.Equal(t, tt.wantStatus, byName["app"].BuildStatus)
			assert.Equal(t, tt.count, byName["app"].BuildCount)
			details, apiErr := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			if tt.wantStatus == "ready" {
				require.Nil(t, apiErr)
				require.Len(t, details.Body.Builds, 1)
				assert.Equal(t, tt.wantID, details.Body.Builds[0].BuildID)
			} else {
				require.NotNil(t, apiErr)
				assert.Equal(t, 404, apiErr.Code)
			}
		})
	}
}

func TestNewTemplateCatalogAliasFallback(t *testing.T) {
	for _, tt := range []struct {
		name, alias, pool               string
		marker, pin, poolOtherNamespace bool
		code                            int
	}{
		{name: "no group", alias: "missing", code: 404},
		{name: "empty alias", code: 404},
		{name: "pending group", alias: "app", code: 200},
		{name: "pending pin", alias: "st-00000000000000000000", pin: true, code: 200},
		{name: "cleanup group is empty", alias: "app", marker: true, code: 404},
		{name: "cleanup pin is absent", alias: "st-00000000000000000000", marker: true, pin: true, code: 404},
		{name: "pool fallback", alias: "legacy-pool", pool: "legacy-pool", code: 200},
		{name: "non-DNS raw pool fallback", alias: "legacy.pool", pool: "legacy.pool", code: 200},
		{name: "reserved name pool fallback", alias: "tags", pool: "tags", code: 200},
		{name: "pool scope", alias: "legacy-pool", pool: "legacy-pool", poolOtherNamespace: true, code: 404},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sc, c, cleanup := Setup(t)
			defer cleanup()
			user := &models.CreatedTeamAPIKey{ID: uuid.New(), Team: &models.Team{Name: "team-a"}}
			v := newCatalogFixture(t, c, "team-a", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhasePending, 100, nil)
			if tt.marker {
				require.NoError(t, c.Delete(t.Context(), v))
			}
			if tt.pin && !tt.marker {
				newCatalogFixture(t, c, "team-a", "app", "st-11111111111111111111", v1alpha1.SandboxTemplatePhaseReady, 200, nil)
			}
			if tt.pool != "" {
				ns := "team-a"
				if tt.poolOtherNamespace {
					ns = "team-b"
				}
				poolCleanup := CreateSandboxPool(t, sc, tt.pool, 0, CreateSandboxPoolOptions{Namespace: ns})
				defer poolCleanup()
			}
			resp, apiErr := sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": tt.alias}, user))
			if tt.code == 200 {
				require.Nil(t, apiErr)
				assert.Equal(t, 200, resp.Code)
				assert.Equal(t, tt.alias, resp.Body.TemplateID)
			} else {
				require.NotNil(t, apiErr)
				assert.Equal(t, tt.code, apiErr.Code)
			}
			if tt.pin && !tt.marker {
				_, apiErr = sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": tt.alias}, user))
				require.NotNil(t, apiErr)
				assert.Equal(t, 404, apiErr.Code, "a pending pin must not select another Ready Build")
			}
		})
	}
}

func TestNewTemplateCatalogLegacyAmbiguity(t *testing.T) {
	for _, kind := range []string{"pool", "checkpoint"} {
		t.Run(kind, func(t *testing.T) {
			sc, c, cleanup := Setup(t)
			defer cleanup()
			v := newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, nil)
			if kind == "pool" {
				poolCleanup := CreateSandboxPool(t, sc, "app", 0)
				defer poolCleanup()
			} else {
				cpCleanup := CreateCheckpointAndTemplateInNamespace(t, sc, Namespace, "legacy", "app", adminTestUser().ID.String(), "box", "2026-11-21T00:00:00Z")
				defer cpCleanup()
			}
			_, apiErr := sc.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			require.NotNil(t, apiErr)
			assert.Equal(t, 409, apiErr.Code)
			_, apiErr = sc.DeleteTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			require.NotNil(t, apiErr)
			assert.Equal(t, 409, apiErr.Code)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
			assert.Nil(t, v.DeletionTimestamp)
		})
	}
}

func TestNewTemplateCatalogRoutes(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		for _, suffix := range []string{"", "/"} {
			for _, path := range []string{"/templates", "/v2/templates", "/templates/app", "/templates/aliases/app", "/v2/templates/app"} {
				req := httptest.NewRequest(http.MethodGet, prefix+path+suffix, nil)
				req.Header.Set("X-API-Key", InitKey)
				rec := httptest.NewRecorder()
				sc.mux.ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, "%s: %s", req.URL.Path, rec.Body.String())
				assert.True(t, json.Valid(rec.Body.Bytes()))
			}
		}
	}
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		req := httptest.NewRequest(http.MethodDelete, prefix+"/templates/app", nil)
		req.Header.Set("X-API-Key", InitKey)
		rec := httptest.NewRecorder()
		sc.mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusNoContent, rec.Code, "%s", rec.Body.String())
		assert.Empty(t, rec.Body.String(), "accepted and duplicate DELETE must have no body")
	}
}

func TestNewTemplateCatalogDelete(t *testing.T) {
	for _, referenced := range []bool{false, true} {
		t.Run(map[bool]string{false: "accepted idempotent", true: "referenced deletion accepted"}[referenced], func(t *testing.T) {
			sc, c, cleanup := Setup(t)
			defer cleanup()
			v := newCatalogFixture(t, c, "sandbox-system", "app", "st-00000000000000000000", v1alpha1.SandboxTemplatePhaseReady, 100, nil)
			if referenced {
				require.NoError(t, c.Create(t.Context(), &v1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Namespace: v.Namespace, Name: "external"}, Spec: v1alpha1.SandboxSetSpec{EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{TemplateRef: &v1alpha1.SandboxTemplateRef{Name: v.Name}}}}))
			}
			_, taggedErr := sc.DeleteTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app:missing"}, adminTestUser()))
			require.NotNil(t, taggedErr)
			assert.Equal(t, http.StatusBadRequest, taggedErr.Code)
			require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(v), v))
			assert.Nil(t, v.DeletionTimestamp)
			resp, err := sc.DeleteTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app:default"}, adminTestUser()))
			require.Nil(t, err)
			assert.Equal(t, 204, resp.Code)
			assert.True(t, resp.EmptyBody)
			resp, err = sc.DeleteTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "app"}, adminTestUser()))
			require.Nil(t, err)
			assert.Equal(t, 204, resp.Code)
			assert.True(t, resp.EmptyBody)
			if referenced {
				pool := &v1alpha1.SandboxSet{}
				require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: v.Namespace, Name: "external"}, pool))
				assert.Nil(t, pool.DeletionTimestamp)
			}
			_, err = sc.GetTemplateAlias(NewRequest(t, nil, nil, map[string]string{"alias": "app"}, adminTestUser()))
			require.NotNil(t, err)
			assert.Equal(t, 404, err.Code)
		})
	}
}

func TestTemplateV2DetailAndList(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	const older = "st-00000000000000000000"
	const newer = "st-11111111111111111111"
	newCatalogFixture(t, c, "sandbox-system", "app", older, v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	newCatalogFixture(t, c, "sandbox-system", "app", newer, v1alpha1.SandboxTemplatePhaseBuilding, 200, nil)
	newCatalogFixture(t, c, "sandbox-system", "draft", "st-22222222222222222222", v1alpha1.SandboxTemplatePhasePending, 300, nil)
	newCatalogFixture(t, c, "team-b", "app", "st-33333333333333333333", v1alpha1.SandboxTemplatePhaseReady, 400, nil)
	req := func(id string, query map[string]string) *http.Request {
		return NewRequest(t, query, nil, map[string]string{"templateID": id}, adminTestUser())
	}
	detail, err := sc.GetTemplateV2(req("app", nil))
	require.Nil(t, err)
	require.Equal(t, "building", detail.Body.BuildStatus)
	require.NotNil(t, detail.Body.DefaultBuild)
	assert.Equal(t, older, detail.Body.DefaultBuild.BuildID)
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
	require.NotNil(t, err)
	assert.Equal(t, 404, err.Code)
	_, err = sc.GetTemplateV2(req("app:default", nil))
	require.NotNil(t, err)
	assert.Equal(t, 400, err.Code)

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
	assert.Equal(t, "draft", list.Body[0].TemplateID)
	assert.Empty(t, list.Headers["X-Next-Token"])

	for _, raw := range []string{"limit=0", "limit=101", "limit=", "limit=1&limit=2", "unknown=1", "nextToken=garbage"} {
		_, _, err := parseTemplatePage(raw)
		require.NotNil(t, err)
		assert.Equal(t, 400, err.Code)
	}
}

func TestTemplateV2DoesNotAdvertiseMissingArtifact(t *testing.T) {
	sc, c, cleanup := Setup(t)
	defer cleanup()
	const older = "st-00000000000000000000"
	const newer = "st-11111111111111111111"
	newCatalogFixture(t, c, "sandbox-system", "app", older, v1alpha1.SandboxTemplatePhaseReady, 100, nil)
	newCatalogFixture(t, c, "sandbox-system", "app", newer, v1alpha1.SandboxTemplatePhaseReady, 200, func(v *v1alpha1.SandboxTemplate) {
		v.Spec.Checkpoint = &v1alpha1.CheckpointStrategy{Enable: true}
	})
	req := func(query map[string]string) *http.Request {
		return NewRequest(t, query, nil, map[string]string{"templateID": "app"}, adminTestUser())
	}
	detail, err := sc.GetTemplateV2(req(nil))
	require.Nil(t, err)
	require.NotNil(t, detail.Body.DefaultBuild)
	assert.Equal(t, older, detail.Body.DefaultBuild.BuildID)
	// Once the valid Build leaves the catalog, the remaining Ready phase
	// must not advertise a default.
	v := &v1alpha1.SandboxTemplate{}
	require.NoError(t, c.Get(t.Context(), client.ObjectKey{Namespace: "sandbox-system", Name: older}, v))
	require.NoError(t, c.Delete(t.Context(), v))
	detail, err = sc.GetTemplateV2(req(nil))
	require.Nil(t, err)
	assert.Nil(t, detail.Body.DefaultBuild)
}
