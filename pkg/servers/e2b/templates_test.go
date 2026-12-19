/*
Copyright 2025.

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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/proxy"
	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
)

type templateViewCacheSpy struct {
	infracache.Provider
	result    []*v1alpha1.SandboxSet
	listErr   error
	pickErr   error
	called    bool
	namespace string
}

func (s *templateViewCacheSpy) ListSandboxSets(_ context.Context, opts infracache.ListSandboxSetsOptions) ([]*v1alpha1.SandboxSet, error) {
	s.called = true
	s.namespace = opts.Namespace
	return s.result, s.listErr
}

func (s *templateViewCacheSpy) PickSandboxSet(ctx context.Context, opts infracache.PickSandboxSetOptions) (*v1alpha1.SandboxSet, error) {
	if s.pickErr != nil {
		return nil, s.pickErr
	}
	return s.Provider.PickSandboxSet(ctx, opts)
}

func TestDeleteTemplate(t *testing.T) {
	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	teamAUser := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  "team-a-key",
		Name: "team-a-user",
		Team: &models.Team{
			Name: "team-a",
		},
	}

	tests := []struct {
		name                     string
		templateID               string
		setupTemplate            bool // whether to create checkpoint + template using CreateCheckpointAndTemplate
		setupSandboxSetNamespace string
		mockDeleteTemplate       error // mock error for DefaultDeleteSandboxTemplate
		templateLookupError      error
		user                     *models.CreatedTeamAPIKey // user for the request
		expectStatus             int
		expectError              bool
		expectErrorMessage       string
	}{
		{
			name:          "delete template successfully",
			templateID:    "test-tmpl-delete-success",
			setupTemplate: true,
			user:          user,
			expectStatus:  http.StatusNoContent,
		},
		{
			name:               "delete template with infra error",
			templateID:         "test-tmpl-delete-error",
			setupTemplate:      true,
			mockDeleteTemplate: fmt.Errorf("mock delete template error"),
			user:               user,
			expectStatus:       http.StatusInternalServerError,
			expectError:        true,
		},
		{
			name:                "template lookup failure prevents checkpoint deletion",
			templateID:          "test-tmpl-lookup-error",
			setupTemplate:       true,
			templateLookupError: fmt.Errorf("template cache unavailable"),
			user:                user,
			expectStatus:        http.StatusInternalServerError,
			expectError:         true,
			expectErrorMessage:  "Failed to check template",
		},
		{
			name:          "user is nil returns unauthorized",
			templateID:    "test-tmpl-no-user",
			setupTemplate: false,
			user:          nil,
			expectStatus:  http.StatusUnauthorized,
			expectError:   true,
		},
		{
			name:                     "sandboxset-backed template delete is unsupported for team user",
			templateID:               "test-sbs-delete-unsupported",
			setupSandboxSetNamespace: "team-a",
			user:                     teamAUser,
			expectStatus:             http.StatusUnauthorized,
			expectError:              true,
			expectErrorMessage:       "SandboxSet-backed templates",
		},
		{
			name:                     "team user does not see sandboxset-backed template in another namespace",
			templateID:               "test-sbs-delete-other-namespace",
			setupSandboxSetNamespace: "team-b",
			user:                     teamAUser,
			expectStatus:             http.StatusNoContent,
		},
		{
			name:                     "sandboxset-backed template delete is unsupported for admin across namespaces",
			templateID:               "test-sbs-delete-unsupported-admin",
			setupSandboxSetNamespace: "team-a",
			user:                     user,
			expectStatus:             http.StatusUnauthorized,
			expectError:              true,
			expectErrorMessage:       "SandboxSet-backed templates",
		},
		{
			name:          "non-owner user returns 204 (idempotent)",
			templateID:    "test-tmpl-non-owner",
			setupTemplate: true,
			user: &models.CreatedTeamAPIKey{
				ID:   uuid.New(),
				Key:  "different-key",
				Name: "different-user",
			},
			expectStatus: http.StatusNoContent,
		},
		{
			name:          "template not found",
			templateID:    "test-tmpl-not-found",
			setupTemplate: false,
			user:          user,
			expectStatus:  http.StatusNoContent,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, fc, teardown := Setup(t)
			defer teardown()

			if tt.setupTemplate {
				_ = CreateCheckpointAndTemplate(t, controller, tt.templateID)
				// Set owner annotation on the checkpoint
				cp := &v1alpha1.Checkpoint{}
				err := fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: Namespace, Name: tt.templateID}, cp)
				require.NoError(t, err)
				if cp.Annotations == nil {
					cp.Annotations = map[string]string{}
				}
				cp.Annotations[v1alpha1.AnnotationOwner] = user.ID.String()
				err = fc.Update(t.Context(), cp)
				require.NoError(t, err)
			}
			if tt.setupSandboxSetNamespace != "" {
				cleanup := CreateSandboxPool(t, controller, tt.templateID, 0, CreateSandboxPoolOptions{
					Namespace: tt.setupSandboxSetNamespace,
				})
				defer cleanup()
			}

			// Set up decorator mock for template deletion
			if tt.mockDeleteTemplate != nil {
				orig := sandboxcr.DefaultDeleteSandboxTemplate
				sandboxcr.DefaultDeleteSandboxTemplate = func(ctx context.Context, c ctrlclient.Client, namespace, name string) error {
					return tt.mockDeleteTemplate
				}
				t.Cleanup(func() { sandboxcr.DefaultDeleteSandboxTemplate = orig })
			}
			var lookupCache *templateLookupTestCache
			if tt.templateLookupError != nil {
				instance := controller.manager.GetInfra().(*sandboxcr.Infra)
				lookupCache = &templateLookupTestCache{Provider: instance.Cache, templateErr: tt.templateLookupError}
				instance.Cache = lookupCache
			}

			synctest.Test(t, func(t *testing.T) {
				req := NewRequest(t, nil, nil, map[string]string{
					"templateID": tt.templateID,
				}, tt.user)

				resp, apiErr := controller.DeleteTemplate(req)
				if lookupCache != nil {
					assert.Zero(t, lookupCache.checkpointLookups)
					require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: Namespace, Name: tt.templateID}, &v1alpha1.Checkpoint{}))
				}

				if tt.expectError {
					require.NotNil(t, apiErr)
					if apiErr.Code == 0 {
						apiErr.Code = http.StatusInternalServerError
					}
					assert.Equal(t, tt.expectStatus, apiErr.Code)
					if tt.expectErrorMessage != "" {
						assert.Contains(t, apiErr.Message, tt.expectErrorMessage)
					}
				} else {
					require.Nil(t, apiErr)
					assert.Equal(t, tt.expectStatus, resp.Code)
				}
			})
		})
	}
}

func TestDeleteCheckpointNamespaceIsolationWithSameID(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	ownerID := uuid.New()
	teamAUser := &models.CreatedTeamAPIKey{
		ID:   ownerID,
		Key:  "team-a-key",
		Name: "team-a-user",
		Team: &models.Team{
			Name: "team-a",
		},
	}
	adminUser := &models.CreatedTeamAPIKey{
		ID:   ownerID,
		Key:  "admin-key",
		Name: "admin-user",
		Team: models.AdminTeam(),
	}

	cleanupA := CreateCheckpointAndTemplateInNamespace(t, controller, "team-a", "shared-checkpoint", "shared-checkpoint-id", ownerID.String(), "team-a-sandbox", "2024-07-01T00:00:01Z")
	defer cleanupA()
	cleanupB := CreateCheckpointAndTemplateInNamespace(t, controller, "team-b", "shared-checkpoint", "shared-checkpoint-id", ownerID.String(), "team-b-sandbox", "2024-07-01T00:00:02Z")
	defer cleanupB()

	resp, apiErr := controller.DeleteTemplate(NewRequest(t, nil, nil, map[string]string{
		"templateID": "shared-checkpoint-id",
	}, teamAUser))
	require.Nil(t, apiErr)
	assert.Equal(t, http.StatusNoContent, resp.Code)

	require.Eventually(t, func() bool {
		cp := &v1alpha1.Checkpoint{}
		err := fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: "team-a", Name: "shared-checkpoint"}, cp)
		return apierrors.IsNotFound(err)
	}, time.Second, 10*time.Millisecond)

	teamBCP := &v1alpha1.Checkpoint{}
	require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKey{Namespace: "team-b", Name: "shared-checkpoint"}, teamBCP))

	teamAResp, apiErr := controller.ListSnapshots(NewRequest(t, nil, nil, nil, teamAUser))
	require.Nil(t, apiErr)
	assert.Empty(t, teamAResp.Body)

	adminResp, apiErr := controller.ListSnapshots(NewRequest(t, nil, nil, nil, adminUser))
	require.Nil(t, apiErr)
	require.Len(t, adminResp.Body, 1)
	assert.Equal(t, "shared-checkpoint-id", adminResp.Body[0].SnapshotID)
}

// TestListTemplates tests the ListTemplates method
func TestListTemplates(t *testing.T) {
	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}
	teamAUser := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  "team-a-key",
		Name: "team-a-user",
		Team: &models.Team{
			Name: "team-a",
		},
	}

	tests := []struct {
		name         string
		setupPools   func(t *testing.T, controller *Controller, fc ctrlclient.Client) []func()
		queryTeamID  string
		user         *models.CreatedTeamAPIKey
		expectStatus int
		expectError  bool
		expectCount  int
		validateFunc func(t *testing.T, templates []*models.TemplateInfo)
	}{
		{
			name: "admin lists templates across namespaces",
			setupPools: func(t *testing.T, controller *Controller, fc ctrlclient.Client) []func() {
				cleanup1 := CreateSandboxPool(t, controller, "test-pool-1", 2, CreateSandboxPoolOptions{Namespace: "team-a"})
				cleanup2 := CreateSandboxPool(t, controller, "test-pool-2", 1, CreateSandboxPoolOptions{Namespace: "team-b"})
				return []func(){cleanup1, cleanup2}
			},
			queryTeamID:  "",
			user:         user,
			expectStatus: http.StatusOK,
			expectError:  false,
			expectCount:  2,
			validateFunc: func(t *testing.T, templates []*models.TemplateInfo) {
				templateNames := make(map[string]bool)
				for _, tmpl := range templates {
					templateNames[tmpl.TemplateID] = true
					assert.NotEmpty(t, tmpl.TemplateID)
					assert.NotEmpty(t, tmpl.BuildID)
					assert.Equal(t, tmpl.TemplateID, tmpl.BuildID)
					assert.True(t, tmpl.Public)
					assert.NotEmpty(t, tmpl.Aliases)
					assert.NotEmpty(t, tmpl.Names)
					assert.Equal(t, "0.1.1", tmpl.EnvdVersion)
					assert.NotEmpty(t, tmpl.BuildStatus)
				}
				assert.True(t, templateNames["test-pool-1"])
				assert.True(t, templateNames["test-pool-2"])
			},
		},
		{
			name: "list templates ignores query teamID and uses caller team namespace",
			setupPools: func(t *testing.T, controller *Controller, fc ctrlclient.Client) []func() {
				cleanup1 := CreateSandboxPool(t, controller, "team-a-pool", 1, CreateSandboxPoolOptions{Namespace: "team-a"})
				cleanup2 := CreateSandboxPool(t, controller, "team-b-pool", 1, CreateSandboxPoolOptions{Namespace: "team-b"})
				return []func(){cleanup1, cleanup2}
			},
			queryTeamID:  "team-b",
			user:         teamAUser,
			expectStatus: http.StatusOK,
			expectError:  false,
			expectCount:  1,
			validateFunc: func(t *testing.T, templates []*models.TemplateInfo) {
				assert.Len(t, templates, 1)
				assert.Equal(t, "team-a-pool", templates[0].TemplateID)
			},
		},
		{
			name:         "list templates with no pools",
			setupPools:   func(t *testing.T, controller *Controller, fc ctrlclient.Client) []func() { return nil },
			queryTeamID:  "",
			user:         user,
			expectStatus: http.StatusOK,
			expectError:  false,
			expectCount:  0,
		},
		{
			name:         "user is nil returns error",
			setupPools:   func(t *testing.T, controller *Controller, fc ctrlclient.Client) []func() { return nil },
			queryTeamID:  "",
			user:         nil,
			expectStatus: http.StatusInternalServerError,
			expectError:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, fc, teardown := Setup(t)
			defer teardown()

			var cleanups []func()
			if tt.setupPools != nil {
				cleanups = tt.setupPools(t, controller, fc)
			}
			for _, cleanup := range cleanups {
				defer cleanup()
			}

			// Create request with query parameters
			req := NewRequest(t, map[string]string{"teamID": tt.queryTeamID}, nil, nil, tt.user)

			resp, apiErr := controller.ListTemplates(req)

			if tt.expectError {
				require.NotNil(t, apiErr)
				assert.Equal(t, tt.expectStatus, apiErr.Code)
			} else {
				require.Nil(t, apiErr)
				assert.Equal(t, tt.expectStatus, resp.Code)
				assert.NotNil(t, resp.Body)
				assert.Equal(t, tt.expectCount, len(resp.Body))
				if tt.validateFunc != nil {
					tt.validateFunc(t, resp.Body)
				}
			}
		})
	}
}

func TestTemplateNamespaceIsolationWithSameName(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	teamAUser := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  "team-a-key",
		Name: "team-a-user",
		Team: &models.Team{
			Name: "team-a",
		},
	}
	teamBUser := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  "team-b-key",
		Name: "team-b-user",
		Team: &models.Team{
			Name: "team-b",
		},
	}
	adminUser := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  "admin-key",
		Name: "admin",
		Team: models.AdminTeam(),
	}

	cleanupA := CreateSandboxPool(t, controller, "shared-template", 0, CreateSandboxPoolOptions{
		Namespace:  "team-a",
		CPURequest: "1000m",
		Memory:     "128Mi",
	})
	defer cleanupA()
	cleanupB := CreateSandboxPool(t, controller, "shared-template", 0, CreateSandboxPoolOptions{
		Namespace:  "team-b",
		CPURequest: "2000m",
		Memory:     "256Mi",
	})
	defer cleanupB()

	tests := []struct {
		name       string
		user       *models.CreatedTeamAPIKey
		expectCPUs []int
	}{
		{
			name:       "team-a sees only team-a template",
			user:       teamAUser,
			expectCPUs: []int{1},
		},
		{
			name:       "team-b sees only team-b template",
			user:       teamBUser,
			expectCPUs: []int{2},
		},
		{
			name:       "admin lists same-name templates across namespaces",
			user:       adminUser,
			expectCPUs: []int{1, 2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, apiErr := controller.ListTemplates(NewRequest(t, nil, nil, nil, tt.user))
			require.Nil(t, apiErr)
			assert.Equal(t, http.StatusOK, resp.Code)
			require.Len(t, resp.Body, len(tt.expectCPUs))

			gotCPUs := make([]int, 0, len(resp.Body))
			for _, tmpl := range resp.Body {
				assert.Equal(t, "shared-template", tmpl.TemplateID)
				gotCPUs = append(gotCPUs, tmpl.CPUCount)
			}
			assert.ElementsMatch(t, tt.expectCPUs, gotCPUs)
		})
	}

	getTests := []struct {
		name      string
		user      *models.CreatedTeamAPIKey
		expectCPU int
	}{
		{
			name:      "team-a gets same-name template from team-a namespace",
			user:      teamAUser,
			expectCPU: 1,
		},
		{
			name:      "team-b gets same-name template from team-b namespace",
			user:      teamBUser,
			expectCPU: 2,
		},
	}

	for _, tt := range getTests {
		t.Run(tt.name, func(t *testing.T) {
			resp, apiErr := controller.GetTemplate(NewRequest(t, nil, nil, map[string]string{
				"templateID": "shared-template",
			}, tt.user))
			require.Nil(t, apiErr)
			require.NotNil(t, resp.Body)
			require.Len(t, resp.Body.Builds, 1)
			assert.Equal(t, tt.expectCPU, resp.Body.Builds[0].CPUCount)
		})
	}

	t.Run("team-a cannot get template that only exists in team-b", func(t *testing.T) {
		cleanup := CreateSandboxPool(t, controller, "team-b-only-template", 0, CreateSandboxPoolOptions{Namespace: "team-b"})
		defer cleanup()

		_, apiErr := controller.GetTemplate(NewRequest(t, nil, nil, map[string]string{
			"templateID": "team-b-only-template",
		}, teamAUser))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusNotFound, apiErr.Code)
	})
}

func TestListTemplatesUsesCacheProvider(t *testing.T) {
	baseCache, _, err := cachetest.NewTestCache(t)
	require.NoError(t, err)

	created := metav1.NewTime(time.Date(2026, 1, 1, 9, 0, 0, 0, time.FixedZone("UTC+8", 8*60*60)))
	template := &v1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{
		Name:              "spy-template",
		Namespace:         "team-a",
		CreationTimestamp: created,
		DeletionTimestamp: &created,
	}}
	limits := corev1.ResourceList{
		corev1.ResourceCPU:              resource.MustParse("1500m"),
		corev1.ResourceMemory:           resource.MustParse("512Mi"),
		corev1.ResourceEphemeralStorage: resource.MustParse("2Gi"),
	}
	template.Spec.Template = &corev1.PodTemplateSpec{}
	template.Spec.Template.Spec.Containers = []corev1.Container{{Resources: corev1.ResourceRequirements{Limits: limits}}}
	spyCache := &templateViewCacheSpy{
		Provider: baseCache,
		result:   []*v1alpha1.SandboxSet{template},
	}

	opts := config.InitOptions(config.SandboxManagerOptions{
		SystemNamespace:    "sandbox-system",
		MemberlistBindPort: config.DefaultMemberlistBindPort,
	})
	manager, err := sandboxmanager.NewSandboxManagerBuilder(opts).
		WithRequestAdapter(adapters.DefaultAdapterFactory(TestServerPort, "")).
		WithCustomInfra(func() (infra.Builder, error) {
			return sandboxcr.NewInfraBuilder(opts).
				WithCache(spyCache).
				WithAPIReader(spyCache.GetAPIReader()).
				WithRouteReader(proxy.NewServer(opts)), nil
		}).
		Build()
	require.NoError(t, err)

	controller := &Controller{
		domain:  "example.com",
		cache:   spyCache,
		manager: manager,
	}
	user := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  "team-a-key",
		Name: "team-a-user",
		Team: &models.Team{
			Name: "team-a",
		},
	}

	resp, apiErr := controller.ListTemplates(NewRequest(t, nil, nil, nil, user))
	require.Nil(t, apiErr)
	require.True(t, spyCache.called)
	assert.Equal(t, "team-a", spyCache.namespace)
	assert.Equal(t, http.StatusOK, resp.Code)
	require.Len(t, resp.Body, 1)
	assert.Equal(t, "spy-template", resp.Body[0].TemplateID)
	assert.Equal(t, 1, resp.Body[0].CPUCount)
	assert.Equal(t, 512, resp.Body[0].MemoryMB)
	assert.Equal(t, 2048, resp.Body[0].DiskSizeMB)
	assert.Equal(t, "deleting", resp.Body[0].BuildStatus)
	assert.Equal(t, "2026-01-01T09:00:00+08:00", resp.Body[0].CreatedAt.Format(time.RFC3339))

	// The listing fixture is absent from the name index used by the detail endpoint.
	spyCache.called = false
	_, apiErr = controller.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "spy-template"}, user))
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusNotFound, apiErr.Code)
	assert.False(t, spyCache.called)

	t.Run("cache read failure returns internal server error", func(t *testing.T) {
		spyCache.result = nil
		spyCache.listErr = errors.New("cache read failed")
		resp, apiErr := controller.ListTemplates(NewRequest(t, nil, nil, nil, user))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusInternalServerError, apiErr.Code)
		assert.Equal(t, "Failed to list templates: cache read failed", apiErr.Message)
		assert.Nil(t, resp.Body)
	})
}

func TestTemplatesCacheUnavailable(t *testing.T) {
	opts := config.InitOptions(config.SandboxManagerOptions{})
	manager, err := sandboxmanager.NewSandboxManagerBuilder(opts).
		WithCustomInfra(func() (infra.Builder, error) {
			return sandboxcr.NewInfraBuilder(opts).WithCache(nil), nil
		}).
		Build()
	require.NoError(t, err)
	controller := &Controller{manager: manager}
	user := &models.CreatedTeamAPIKey{Team: models.AdminTeam()}

	t.Run("list", func(t *testing.T) {
		_, apiErr := controller.ListTemplates(NewRequest(t, nil, nil, nil, user))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusInternalServerError, apiErr.Code)
		assert.Equal(t, "Cache not available", apiErr.Message)
	})
	t.Run("get", func(t *testing.T) {
		_, apiErr := controller.GetTemplate(NewRequest(t, nil, nil, map[string]string{"templateID": "test-template"}, user))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusInternalServerError, apiErr.Code)
		assert.Equal(t, "Cache not available", apiErr.Message)
	})
}

// TestGetTemplate tests the GetTemplate method
func TestGetTemplate(t *testing.T) {
	user := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}

	tests := []struct {
		name               string
		setupPool          func(t *testing.T, controller *Controller, fc ctrlclient.Client) func()
		templateID         string
		user               *models.CreatedTeamAPIKey
		cacheErr           error
		cancelRequest      bool
		expectStatus       int
		expectErrorMessage string
		validateFunc       func(t *testing.T, template *models.Template)
	}{
		{
			name: "admin gets template across namespaces",
			setupPool: func(t *testing.T, controller *Controller, fc ctrlclient.Client) func() {
				return CreateSandboxPool(t, controller, "test-tmpl-get", 2, CreateSandboxPoolOptions{Namespace: "team-a"})
			},
			templateID:   "test-tmpl-get",
			user:         user,
			expectStatus: http.StatusOK,
			validateFunc: func(t *testing.T, template *models.Template) {
				assert.Equal(t, "test-tmpl-get", template.TemplateID)
				assert.True(t, template.Public)
				assert.NotEmpty(t, template.Aliases)
				assert.NotEmpty(t, template.Names)
				assert.NotEmpty(t, template.Builds)
				assert.Len(t, template.Builds, 1)

				build := template.Builds[0]
				assert.Equal(t, "test-tmpl-get", build.BuildID)
				assert.Equal(t, "0.1.1", build.EnvdVersion)
				assert.NotEmpty(t, build.Status)
				assert.True(t, build.CPUCount >= 0)
				assert.True(t, build.MemoryMB >= 0)
			},
		},
		{
			name:               "template not found",
			templateID:         "non-existent-template",
			user:               user,
			expectStatus:       http.StatusNotFound,
			expectErrorMessage: "Template not found: non-existent-template",
		},
		{
			name:               "cache read failure with a backend not-found error",
			templateID:         "test-tmpl",
			user:               user,
			cacheErr:           managererrors.NewError(managererrors.ErrorNotFound, "informer index unavailable"),
			expectStatus:       http.StatusInternalServerError,
			expectErrorMessage: "Failed to get template",
		},
		{
			name:               "request canceled before lookup",
			templateID:         "test-tmpl",
			user:               user,
			cancelRequest:      true,
			expectStatus:       http.StatusInternalServerError,
			expectErrorMessage: "Failed to get template",
		},
		{
			name:               "user is nil returns error",
			templateID:         "test-tmpl",
			expectStatus:       http.StatusInternalServerError,
			expectErrorMessage: "User not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, fc, teardown := Setup(t)
			defer teardown()

			var cleanup func()
			if tt.setupPool != nil {
				cleanup = tt.setupPool(t, controller, fc)
			}
			if cleanup != nil {
				defer cleanup()
			}

			if tt.cacheErr != nil {
				instance := controller.manager.GetInfra().(*sandboxcr.Infra)
				instance.Cache = &templateViewCacheSpy{Provider: instance.Cache, pickErr: tt.cacheErr}
			}
			req := NewRequest(t, nil, nil, map[string]string{
				"templateID": tt.templateID,
			}, tt.user)
			if tt.cancelRequest {
				ctx, cancel := context.WithCancel(req.Context())
				cancel()
				req = req.WithContext(ctx)
			}

			resp, apiErr := controller.GetTemplate(req)

			if tt.expectErrorMessage != "" {
				require.NotNil(t, apiErr)
				assert.Equal(t, tt.expectStatus, apiErr.Code)
				assert.Equal(t, tt.expectErrorMessage, apiErr.Message)
			} else {
				require.Nil(t, apiErr)
				assert.Equal(t, tt.expectStatus, resp.Code)
				assert.NotNil(t, resp.Body)
				if tt.validateFunc != nil {
					tt.validateFunc(t, resp.Body)
				}
			}
		})
	}
}

// TestListTemplatesV2Route covers #1236: E2B SDK >= 2.64 Template.list()
// calls GET /v2/templates, on the native and the customized path.
func TestListTemplatesV2Route(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()
	cleanup := CreateSandboxPool(t, controller, "test-pool-v2", 1, CreateSandboxPoolOptions{Namespace: "team-a"})
	defer cleanup()

	for _, path := range []string{"/v2/templates?limit=10", adapters.CustomPrefix + "/api/v2/templates?limit=10"} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set(models.HeaderApiKey, InitKey)
			rec := httptest.NewRecorder()
			controller.mux.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		})
	}
}

func TestListTemplatesV2Paging(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()
	for _, name := range []string{"tpl-c", "tpl-a", "tpl-b"} {
		cleanup := CreateSandboxPool(t, controller, name, 1, CreateSandboxPoolOptions{Namespace: "team-a"})
		defer cleanup()
	}

	tests := []struct {
		name     string
		query    string
		code     int
		wantIDs  []string
		wantNext string
	}{
		{name: "default limit returns all", query: "", code: http.StatusOK, wantIDs: []string{"tpl-a", "tpl-b", "tpl-c"}},
		{name: "first page", query: "?limit=2", code: http.StatusOK, wantIDs: []string{"tpl-a", "tpl-b"}, wantNext: "tpl-b"},
		{name: "second page", query: "?limit=2&nextToken=tpl-b", code: http.StatusOK, wantIDs: []string{"tpl-c"}},
		{name: "exact page has no token", query: "?limit=3", code: http.StatusOK, wantIDs: []string{"tpl-a", "tpl-b", "tpl-c"}},
		{name: "token past end", query: "?nextToken=tpl-z", code: http.StatusOK, wantIDs: []string{}},
		{name: "limit zero", query: "?limit=0", code: http.StatusBadRequest},
		{name: "limit too large", query: "?limit=101", code: http.StatusBadRequest},
		{name: "limit not a number", query: "?limit=x", code: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v2/templates"+tt.query, nil)
			req.Header.Set(models.HeaderApiKey, InitKey)
			rec := httptest.NewRecorder()
			controller.mux.ServeHTTP(rec, req)
			require.Equal(t, tt.code, rec.Code, rec.Body.String())
			if tt.code != http.StatusOK {
				return
			}
			var got []models.TemplateInfo
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			ids := []string{}
			for _, tpl := range got {
				ids = append(ids, tpl.TemplateID)
			}
			assert.Equal(t, tt.wantIDs, ids)
			assert.Equal(t, tt.wantNext, rec.Header().Get("X-Next-Token"))
		})
	}
}

// An admin lists templates from all namespaces, so one templateID can appear
// more than once. Paging must not drop a duplicate at a page boundary.
func TestListTemplatesV2PagingDuplicateIDs(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()
	for _, p := range []struct{ name, ns string }{{"aaa", "team-a"}, {"dup", "team-a"}, {"dup", "team-b"}, {"zzz", "team-a"}} {
		cleanup := CreateSandboxPool(t, controller, p.name, 1, CreateSandboxPoolOptions{Namespace: p.ns})
		defer cleanup()
	}

	// limit 2 ends a page inside the dup run; limit 1 starts a page with it.
	for _, limit := range []int{1, 2} {
		t.Run(fmt.Sprintf("limit %d", limit), func(t *testing.T) {
			var all []string
			token := ""
			for page := 0; page < 10; page++ {
				path := fmt.Sprintf("/v2/templates?limit=%d", limit)
				if token != "" {
					path += "&nextToken=" + token
				}
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set(models.HeaderApiKey, InitKey)
				rec := httptest.NewRecorder()
				controller.mux.ServeHTTP(rec, req)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var got []models.TemplateInfo
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
				require.NotEmpty(t, got)
				for _, tpl := range got {
					all = append(all, tpl.TemplateID)
				}
				if token = rec.Header().Get("X-Next-Token"); token == "" {
					break
				}
			}
			assert.Equal(t, []string{"aaa", "dup", "dup", "zzz"}, all)
		})
	}
}
