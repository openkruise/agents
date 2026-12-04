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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
)

// markTemplateTerminating holds the SandboxSet with a finalizer so deletion only
// sets deletionTimestamp and the template stays readable while terminating.
func markTemplateTerminating(t *testing.T, fc ctrlclient.Client, namespace, name string) {
	t.Helper()
	sbs := &v1alpha1.SandboxSet{}
	require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: namespace, Name: name}, sbs))
	sbs.Finalizers = append(sbs.Finalizers, "e2b.test/hold")
	require.NoError(t, fc.Update(t.Context(), sbs))
	require.NoError(t, fc.Delete(t.Context(), sbs))
}

func TestGetTemplateV2(t *testing.T) {
	admin := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	teamAUser := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  "team-a-key",
		Name: "team-a-user",
		Team: &models.Team{Name: "team-a"},
	}

	tests := []struct {
		name               string
		templateID         string
		namespace          string
		terminating        bool
		user               *models.CreatedTeamAPIKey
		expectStatus       int
		expectErrorMessage string
		validateFunc       func(t *testing.T, info *models.TemplateV2)
	}{
		{
			name:         "projects the single build as the default build",
			templateID:   "tmpl-v2-info",
			namespace:    "team-a",
			user:         admin,
			expectStatus: http.StatusOK,
			validateFunc: func(t *testing.T, info *models.TemplateV2) {
				assert.Equal(t, "tmpl-v2-info", info.TemplateID)
				assert.Equal(t, []string{"tmpl-v2-info"}, info.Names)
				assert.True(t, info.Public)
				assert.False(t, info.IsDefault)
				assert.Nil(t, info.CreatedBy)
				assert.Nil(t, info.LastSpawnedAt)
				assert.Zero(t, info.SpawnCount)
				assert.Equal(t, 1, info.BuildCount)
				assert.Equal(t, "ready", info.BuildStatus)
				require.NotNil(t, info.DefaultBuild)
				assert.Equal(t, "tmpl-v2-info", info.DefaultBuild.BuildID)
				assert.Equal(t, "ready", info.DefaultBuild.Status)
				assert.Equal(t, "0.1.1", info.DefaultBuild.EnvdVersion)
				assert.Equal(t, info.CreatedAt, info.DefaultBuild.CreatedAt)
				assert.Equal(t, info.CreatedAt, info.UpdatedAt)
			},
		},
		{
			name:         "team user reads the template in its own namespace",
			templateID:   "tmpl-v2-info",
			namespace:    "team-a",
			user:         teamAUser,
			expectStatus: http.StatusOK,
			validateFunc: func(t *testing.T, info *models.TemplateV2) {
				assert.Equal(t, "tmpl-v2-info", info.TemplateID)
				require.NotNil(t, info.DefaultBuild)
			},
		},
		{
			name:         "terminating template keeps buildStatus and omits defaultBuild",
			templateID:   "tmpl-v2-terminating",
			namespace:    "team-a",
			terminating:  true,
			user:         admin,
			expectStatus: http.StatusOK,
			validateFunc: func(t *testing.T, info *models.TemplateV2) {
				assert.Equal(t, "deleting", info.BuildStatus)
				assert.Nil(t, info.DefaultBuild)
				assert.Equal(t, 1, info.BuildCount)
			},
		},
		{
			name:               "template in another namespace is not found",
			templateID:         "tmpl-v2-team-b",
			namespace:          "team-b",
			user:               teamAUser,
			expectStatus:       http.StatusNotFound,
			expectErrorMessage: "Template not found: tmpl-v2-team-b",
		},
		{
			name:               "template does not exist",
			templateID:         "absent-template",
			user:               admin,
			expectStatus:       http.StatusNotFound,
			expectErrorMessage: "Template not found: absent-template",
		},
		{
			name:               "user is nil returns error",
			templateID:         "tmpl-v2-info",
			expectStatus:       http.StatusInternalServerError,
			expectErrorMessage: "User not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, fc, teardown := Setup(t)
			defer teardown()

			if tt.namespace != "" {
				cleanup := CreateSandboxPool(t, controller, tt.templateID, 0, CreateSandboxPoolOptions{Namespace: tt.namespace})
				defer cleanup()
				if tt.terminating {
					markTemplateTerminating(t, fc, tt.namespace, tt.templateID)
				}
			}

			resp, apiErr := controller.GetTemplateV2(NewRequest(t, nil, nil, map[string]string{
				"templateID": tt.templateID,
			}, tt.user))

			if tt.expectErrorMessage != "" {
				require.NotNil(t, apiErr)
				assert.Equal(t, tt.expectStatus, apiErr.Code)
				assert.Equal(t, tt.expectErrorMessage, apiErr.Message)
				return
			}
			require.Nil(t, apiErr)
			assert.Equal(t, tt.expectStatus, resp.Code)
			require.NotNil(t, resp.Body)
			tt.validateFunc(t, resp.Body)
		})
	}
}

func TestListTemplateBuilds(t *testing.T) {
	admin := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	teamAUser := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  "team-a-key",
		Name: "team-a-user",
		Team: &models.Team{Name: "team-a"},
	}

	tests := []struct {
		name               string
		templateID         string
		setupPool          bool
		namespace          string
		terminating        bool
		query              map[string]string
		user               *models.CreatedTeamAPIKey
		expectStatus       int
		expectErrorMessage string
		expectCount        int
		validateFunc       func(t *testing.T, builds []*models.TemplateBuildWithTags)
	}{
		{
			name:         "returns the single build tagged default",
			templateID:   "tmpl-builds",
			setupPool:    true,
			namespace:    "team-a",
			user:         admin,
			expectStatus: http.StatusOK,
			expectCount:  1,
			validateFunc: func(t *testing.T, builds []*models.TemplateBuildWithTags) {
				build := builds[0]
				assert.Equal(t, []string{"default"}, build.Tags)
				assert.Equal(t, "tmpl-builds", build.BuildID)
				assert.Equal(t, "ready", build.Status)
				assert.Equal(t, "0.1.1", build.EnvdVersion)
			},
		},
		{
			name:         "limit one returns the whole page",
			templateID:   "tmpl-builds",
			setupPool:    true,
			namespace:    "team-a",
			query:        map[string]string{"limit": "1"},
			user:         admin,
			expectStatus: http.StatusOK,
			expectCount:  1,
		},
		{
			name:         "statuses filter keeps a matching build",
			templateID:   "tmpl-builds",
			setupPool:    true,
			namespace:    "team-a",
			query:        map[string]string{"statuses": "building,ready"},
			user:         admin,
			expectStatus: http.StatusOK,
			expectCount:  1,
		},
		{
			name:         "statuses filter drops a non-matching build",
			templateID:   "tmpl-builds",
			setupPool:    true,
			namespace:    "team-a",
			query:        map[string]string{"statuses": "building,error"},
			user:         admin,
			expectStatus: http.StatusOK,
			expectCount:  0,
		},
		{
			name:         "tags filter keeps the default tag",
			templateID:   "tmpl-builds",
			setupPool:    true,
			namespace:    "team-a",
			query:        map[string]string{"tags": "default"},
			user:         admin,
			expectStatus: http.StatusOK,
			expectCount:  1,
		},
		{
			name:         "tags filter drops an unknown tag",
			templateID:   "tmpl-builds",
			setupPool:    true,
			namespace:    "team-a",
			query:        map[string]string{"tags": "v2"},
			user:         admin,
			expectStatus: http.StatusOK,
			expectCount:  0,
		},
		{
			name:         "combined filters must both match",
			templateID:   "tmpl-builds",
			setupPool:    true,
			namespace:    "team-a",
			query:        map[string]string{"statuses": "ready", "tags": "v2"},
			user:         admin,
			expectStatus: http.StatusOK,
			expectCount:  0,
		},
		{
			name:         "terminating build keeps the deleting status",
			templateID:   "tmpl-builds-terminating",
			setupPool:    true,
			namespace:    "team-a",
			terminating:  true,
			user:         admin,
			expectStatus: http.StatusOK,
			expectCount:  1,
			validateFunc: func(t *testing.T, builds []*models.TemplateBuildWithTags) {
				assert.Equal(t, "deleting", builds[0].Status)
				assert.Equal(t, []string{"default"}, builds[0].Tags)
			},
		},
		{
			name:         "statuses ready drops a terminating build",
			templateID:   "tmpl-builds-terminating",
			setupPool:    true,
			namespace:    "team-a",
			terminating:  true,
			query:        map[string]string{"statuses": "ready"},
			user:         admin,
			expectStatus: http.StatusOK,
			expectCount:  0,
		},
		{
			name:         "next token past the only page returns an empty page",
			templateID:   "tmpl-builds",
			setupPool:    true,
			namespace:    "team-a",
			query:        map[string]string{"nextToken": "9999-01-01T00:00:00Z"},
			user:         admin,
			expectStatus: http.StatusOK,
			expectCount:  0,
		},
		{
			name:               "limit zero is rejected before lookup",
			templateID:         "tmpl-builds",
			query:              map[string]string{"limit": "0"},
			user:               admin,
			expectStatus:       http.StatusBadRequest,
			expectErrorMessage: "Invalid limit: 0, must be between 1 and 100",
		},
		{
			name:               "limit above the maximum is rejected",
			templateID:         "tmpl-builds",
			query:              map[string]string{"limit": "101"},
			user:               admin,
			expectStatus:       http.StatusBadRequest,
			expectErrorMessage: "Invalid limit: 101, must be between 1 and 100",
		},
		{
			name:               "limit that is not a number is rejected",
			templateID:         "tmpl-builds",
			query:              map[string]string{"limit": "x"},
			user:               admin,
			expectStatus:       http.StatusBadRequest,
			expectErrorMessage: "Invalid limit: x, must be between 1 and 100",
		},
		{
			name:               "template in another namespace is not found",
			templateID:         "tmpl-builds-team-b",
			setupPool:          true,
			namespace:          "team-b",
			user:               teamAUser,
			expectStatus:       http.StatusNotFound,
			expectErrorMessage: "Template not found: tmpl-builds-team-b",
		},
		{
			name:               "template does not exist",
			templateID:         "absent-template",
			user:               admin,
			expectStatus:       http.StatusNotFound,
			expectErrorMessage: "Template not found: absent-template",
		},
		{
			name:               "user is nil returns error",
			templateID:         "tmpl-builds",
			expectStatus:       http.StatusInternalServerError,
			expectErrorMessage: "User not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, fc, teardown := Setup(t)
			defer teardown()

			if tt.setupPool {
				cleanup := CreateSandboxPool(t, controller, tt.templateID, 0, CreateSandboxPoolOptions{Namespace: tt.namespace})
				defer cleanup()
				if tt.terminating {
					markTemplateTerminating(t, fc, tt.namespace, tt.templateID)
				}
			}

			resp, apiErr := controller.ListTemplateBuilds(NewRequest(t, tt.query, nil, map[string]string{
				"templateID": tt.templateID,
			}, tt.user))

			if tt.expectErrorMessage != "" {
				require.NotNil(t, apiErr)
				assert.Equal(t, tt.expectStatus, apiErr.Code)
				assert.Equal(t, tt.expectErrorMessage, apiErr.Message)
				return
			}
			require.Nil(t, apiErr)
			assert.Equal(t, tt.expectStatus, resp.Code)
			assert.Len(t, resp.Body, tt.expectCount)
			// One build never fills a page, so no continuation token is issued.
			assert.Empty(t, resp.Headers["x-next-token"])
			if tt.validateFunc != nil {
				tt.validateFunc(t, resp.Body)
			}
		})
	}
}

// TestTemplateReadRoutes covers the gap in #1250: both reads must answer on the
// native and the customized entry point instead of returning 404.
func TestTemplateReadRoutes(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()
	cleanup := CreateSandboxPool(t, controller, "tmpl-routes", 0, CreateSandboxPoolOptions{Namespace: "team-a"})
	defer cleanup()

	serve := func(t *testing.T, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set(models.HeaderApiKey, InitKey)
		rec := httptest.NewRecorder()
		controller.mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec
	}

	for _, path := range []string{
		"/v2/templates/tmpl-routes",
		adapters.CustomPrefix + "/api/v2/templates/tmpl-routes",
		"/templates/tmpl-routes/builds",
		adapters.CustomPrefix + "/api/templates/tmpl-routes/builds",
	} {
		t.Run(path, func(t *testing.T) {
			serve(t, path)
		})
	}

	t.Run("info body carries every required TemplateV2 field", func(t *testing.T) {
		rec := serve(t, "/v2/templates/tmpl-routes")
		var info map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &info))
		for _, field := range []string{
			"templateID", "names", "public", "createdAt", "updatedAt", "createdBy",
			"lastSpawnedAt", "spawnCount", "buildCount", "isDefault", "buildStatus", "defaultBuild",
		} {
			assert.Contains(t, info, field)
		}
		assert.Equal(t, "null", string(info["createdBy"]))
		assert.Equal(t, "null", string(info["lastSpawnedAt"]))
	})

	t.Run("builds body flattens the build next to its tags", func(t *testing.T) {
		rec := serve(t, "/templates/tmpl-routes/builds")
		var builds []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &builds))
		require.Len(t, builds, 1)
		for _, field := range []string{"buildID", "status", "createdAt", "updatedAt", "cpuCount", "memoryMB", "tags"} {
			assert.Contains(t, builds[0], field)
		}
		assert.NotContains(t, builds[0], "Build")
		assert.Equal(t, `["default"]`, string(builds[0]["tags"]))
		assert.Empty(t, rec.Header().Get("x-next-token"))
	})
}
