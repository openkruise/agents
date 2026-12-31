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
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utiluuid "k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils/logs/logstest"
)

// secretCreationBase is the creation time of the first stored secret; every
// later one is a second later so that list order is deterministic.
var secretCreationBase = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// setupSecretsAPI is Setup with an Infra cache that assigns Secret UIDs and
// increasing second-precision creation timestamps, as the apiserver does.
func setupSecretsAPI(t *testing.T) (*Controller, ctrlclient.Client, func()) {
	t.Helper()
	var created atomic.Int64
	return setupWithInfraCache(t, nil, false, func(provider infracache.Provider) infracache.Provider {
		return cachetest.InterceptClient(provider, interceptor.Funcs{
			Create: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.CreateOption) error {
				if secret, ok := obj.(*corev1.Secret); ok && secret.UID == "" {
					secret.UID = utiluuid.NewUUID()
					secret.CreationTimestamp = metav1.NewTime(secretCreationBase.Add(time.Duration(created.Add(1)) * time.Second))
				}
				return c.Create(ctx, obj, opts...)
			},
		})
	})
}

func secretTeamUser(team string) *models.CreatedTeamAPIKey {
	return &models.CreatedTeamAPIKey{ID: uuid.New(), Name: team + "-user", Team: &models.Team{Name: team}}
}

func marshalSecret(t *testing.T, secret *models.Secret) string {
	t.Helper()
	raw, err := json.Marshal(secret)
	require.NoError(t, err)
	return string(raw)
}

func TestSecretHandlersLifecycle(t *testing.T) {
	controller, _, teardown := setupSecretsAPI(t)
	defer teardown()
	admin, other := adminTestUser(), secretTeamUser("team-b")

	created, apiErr := controller.CreateSecret(NewRequest(t, nil, models.NewSecret{
		Name: "API_KEY", Value: "v1", Metadata: map[string]string{"env": "prod"},
	}, nil, admin))
	require.Nil(t, apiErr)
	require.Equal(t, http.StatusCreated, created.Code)
	first := created.Body
	assert.Regexp(t, regexp.MustCompile(`^sec_[0-9a-f]{32}$`), first.SecretID)
	// Names are stored in their canonical lower-case form.
	assert.Equal(t, "api_key", first.Name)
	assert.Equal(t, int64(1), first.CurrentVersion)
	assert.Equal(t, map[string]string{"env": "prod"}, first.Metadata)
	assert.Equal(t, "${e2b.secrets.api_key}", first.Placeholder)
	// E2B reports the mode as a boolean on its own: false for a name reference.
	assert.False(t, first.RandomizedPlaceholder)
	assert.Contains(t, marshalSecret(t, first), `"randomizedPlaceholder":false`)
	assert.Equal(t, "2026-01-01T00:00:01Z", first.CreatedAt)
	updatedAt, err := time.Parse(time.RFC3339, first.UpdatedAt)
	require.NoError(t, err)
	assert.False(t, updatedAt.Before(secretCreationBase))

	randomized, apiErr := controller.CreateSecret(NewRequest(t, nil, models.NewSecret{
		Name: "random", Value: "v1", RandomizedPlaceholder: ptr.To(true),
	}, nil, admin))
	require.Nil(t, apiErr)
	// The reference itself is the placeholder; the flag only reports the mode.
	assert.Regexp(t, regexp.MustCompile(`^\$\{e2b\.secrets\.v2\.[A-Za-z0-9_-]{43}\}$`), randomized.Body.Placeholder)
	assert.True(t, randomized.Body.RandomizedPlaceholder)
	assert.Contains(t, marshalSecret(t, randomized.Body), `"randomizedPlaceholder":true`)
	assert.Equal(t, map[string]string{}, randomized.Body.Metadata)

	t.Run("create rejects a duplicate name in the team", func(t *testing.T) {
		resp, apiErr := controller.CreateSecret(NewRequest(t, nil, models.NewSecret{Name: "api_key", Value: "again"}, nil, admin))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusConflict, apiErr.Code)
		assert.Equal(t, "A secret with this name already exists in this team", apiErr.Message)
		assert.Nil(t, resp.Body)
	})

	t.Run("another team may reuse the name", func(t *testing.T) {
		resp, apiErr := controller.CreateSecret(NewRequest(t, nil, models.NewSecret{Name: "api_key", Value: "theirs"}, nil, other))
		require.Nil(t, apiErr)
		assert.Equal(t, http.StatusCreated, resp.Code)
		assert.NotEqual(t, first.SecretID, resp.Body.SecretID)
	})

	t.Run("list returns only the caller's team", func(t *testing.T) {
		resp, apiErr := controller.ListSecrets(NewRequest(t, nil, nil, nil, admin))
		require.Nil(t, apiErr)
		require.Len(t, resp.Body, 2)
		assert.Equal(t, "api_key", resp.Body[0].Name)
		assert.Equal(t, "random", resp.Body[1].Name)
		assert.Equal(t, "${e2b.secrets.api_key}", resp.Body[0].Placeholder)
		assert.Empty(t, resp.Headers)
	})

	t.Run("get by ID and by name", func(t *testing.T) {
		for _, id := range []string{first.SecretID, "api_key"} {
			resp, apiErr := controller.GetSecret(NewRequest(t, nil, nil, map[string]string{"secretID": id}, admin))
			require.Nil(t, apiErr, id)
			assert.Equal(t, http.StatusOK, resp.Code)
			assert.Equal(t, first.SecretID, resp.Body.SecretID)
			assert.Equal(t, "${e2b.secrets.api_key}", resp.Body.Placeholder)
		}
	})

	t.Run("get with includePlaceholder=false omits the reference", func(t *testing.T) {
		resp, apiErr := controller.GetSecret(NewRequest(t, map[string]string{"includePlaceholder": "false"}, nil, map[string]string{"secretID": first.SecretID}, admin))
		require.Nil(t, apiErr)
		assert.Equal(t, first.SecretID, resp.Body.SecretID)
		assert.NotContains(t, marshalSecret(t, resp.Body), `"placeholder"`)

		// The mode stays visible; only the reference, which is the credential,
		// is withheld.
		resp, apiErr = controller.GetSecret(NewRequest(t, map[string]string{"includePlaceholder": "false"}, nil, map[string]string{"secretID": randomized.Body.SecretID}, admin))
		require.Nil(t, apiErr)
		assert.Equal(t, randomized.Body.SecretID, resp.Body.SecretID)
		body := marshalSecret(t, resp.Body)
		assert.NotContains(t, body, `"placeholder"`)
		assert.True(t, resp.Body.RandomizedPlaceholder)
		assert.Contains(t, body, `"randomizedPlaceholder":true`)
		assert.NotContains(t, body, randomized.Body.Placeholder)
	})

	t.Run("get rejects other includePlaceholder values", func(t *testing.T) {
		// An empty value is present in the query, so it is not the default.
		for _, value := range []string{"yes", "", "1"} {
			_, apiErr := controller.GetSecret(NewRequest(t, map[string]string{"includePlaceholder": value}, nil, map[string]string{"secretID": first.SecretID}, admin))
			require.NotNil(t, apiErr, value)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code, value)
			assert.Equal(t, "includePlaceholder must be true or false", apiErr.Message, value)
		}
	})

	t.Run("another team cannot see the secret", func(t *testing.T) {
		// By name the other team would address its own secret, so only the ID and
		// a name it does not hold prove isolation.
		for _, id := range []string{first.SecretID, "random"} {
			resp, apiErr := controller.GetSecret(NewRequest(t, nil, nil, map[string]string{"secretID": id}, other))
			require.NotNil(t, apiErr, id)
			assert.Equal(t, http.StatusNotFound, apiErr.Code)
			assert.Equal(t, "Secret not found", apiErr.Message)
			assert.Nil(t, resp.Body)
		}
	})

	t.Run("update the value increments the version and returns no placeholder", func(t *testing.T) {
		resp, apiErr := controller.UpdateSecret(NewRequest(t, nil, models.SecretUpdate{Value: ptr.To("v2")}, map[string]string{"secretID": first.SecretID}, admin))
		require.Nil(t, apiErr)
		assert.Equal(t, http.StatusOK, resp.Code)
		assert.Equal(t, int64(2), resp.Body.CurrentVersion)
		assert.Equal(t, map[string]string{"env": "prod"}, resp.Body.Metadata)
		assert.NotContains(t, marshalSecret(t, resp.Body), `"placeholder"`)

		got, apiErr := controller.GetSecret(NewRequest(t, nil, nil, map[string]string{"secretID": first.SecretID}, admin))
		require.Nil(t, apiErr)
		assert.Equal(t, int64(2), got.Body.CurrentVersion)
	})

	t.Run("update of a randomized secret returns no reference", func(t *testing.T) {
		resp, apiErr := controller.UpdateSecret(NewRequest(t, nil, models.SecretUpdate{Value: ptr.To("v2")}, map[string]string{"secretID": randomized.Body.SecretID}, admin))
		require.Nil(t, apiErr)
		assert.Equal(t, http.StatusOK, resp.Code)
		assert.Equal(t, int64(2), resp.Body.CurrentVersion)
		body := marshalSecret(t, resp.Body)
		assert.NotContains(t, body, `"placeholder"`)
		assert.True(t, resp.Body.RandomizedPlaceholder)
		assert.NotContains(t, body, randomized.Body.Placeholder)
	})

	t.Run("update with no field is rejected", func(t *testing.T) {
		_, apiErr := controller.UpdateSecret(NewRequest(t, nil, models.SecretUpdate{}, map[string]string{"secretID": first.SecretID}, admin))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		assert.Equal(t, "value or metadata is required", apiErr.Message)
	})

	t.Run("another team cannot update the secret", func(t *testing.T) {
		_, apiErr := controller.UpdateSecret(NewRequest(t, nil, models.SecretUpdate{Value: ptr.To("hijack")}, map[string]string{"secretID": first.SecretID}, other))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusNotFound, apiErr.Code)

		got, apiErr := controller.GetSecret(NewRequest(t, nil, nil, map[string]string{"secretID": first.SecretID}, admin))
		require.Nil(t, apiErr)
		assert.Equal(t, int64(2), got.Body.CurrentVersion)
	})

	t.Run("delete", func(t *testing.T) {
		_, apiErr := controller.DeleteSecret(NewRequest(t, nil, nil, map[string]string{"secretID": first.SecretID}, other))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusNotFound, apiErr.Code)

		resp, apiErr := controller.DeleteSecret(NewRequest(t, nil, nil, map[string]string{"secretID": first.SecretID}, admin))
		require.Nil(t, apiErr)
		assert.Equal(t, http.StatusNoContent, resp.Code)

		_, apiErr = controller.GetSecret(NewRequest(t, nil, nil, map[string]string{"secretID": first.SecretID}, admin))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusNotFound, apiErr.Code)

		_, apiErr = controller.DeleteSecret(NewRequest(t, nil, nil, map[string]string{"secretID": first.SecretID}, admin))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusNotFound, apiErr.Code)

		list, apiErr := controller.ListSecrets(NewRequest(t, nil, nil, nil, admin))
		require.Nil(t, apiErr)
		require.Len(t, list.Body, 1)
		assert.Equal(t, "random", list.Body[0].Name)
	})

	t.Run("list of a team without secrets is an empty array", func(t *testing.T) {
		resp, apiErr := controller.ListSecrets(NewRequest(t, nil, nil, nil, secretTeamUser("team-c")))
		require.Nil(t, apiErr)
		assert.Equal(t, http.StatusOK, resp.Code)
		assert.Empty(t, resp.Body)
		assert.NotNil(t, resp.Body)
	})
}

func TestSecretCreateValidation(t *testing.T) {
	controller, _, teardown := setupSecretsAPI(t)
	defer teardown()
	user := adminTestUser()

	tests := []struct {
		name        string
		body        any
		rawBody     string
		wantMessage string
	}{
		{name: "invalid name", body: models.NewSecret{Name: "db password", Value: "v"}, wantMessage: "Invalid secret name: name may only contain letters, digits, '_' and '-'"},
		{name: "reserved prefix", body: models.NewSecret{Name: "sec_db", Value: "v"}, wantMessage: `Invalid secret name: name must not start with the reserved prefix "sec_"`},
		{name: "missing name", body: models.NewSecret{Value: "v"}, wantMessage: "Invalid secret name: name must contain 1 to 128 characters"},
		{name: "empty value", body: models.NewSecret{Name: "db"}, wantMessage: "Invalid secret value: value is required"},
		{name: "oversized value", body: models.NewSecret{Name: "db", Value: strings.Repeat("v", 16*1024+1)}, wantMessage: "Invalid secret value: value exceeds the maximum of 16384 bytes"},
		{name: "too many metadata entries", body: models.NewSecret{Name: "db", Value: "v", Metadata: map[string]string{}}, wantMessage: "Invalid secret metadata: metadata exceeds the maximum of 32 entries"},
		{name: "malformed body", rawBody: `{"name":"db","value":`, wantMessage: "invalid request body: expected a JSON object matching the secret schema"},
		{name: "oversized body", rawBody: `{"name":"db","value":"` + strings.Repeat("v", maxSecretRequestBytes) + `"}`, wantMessage: "request body exceeds the maximum of 262144 bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "too many metadata entries" {
				metadata := map[string]string{}
				for i := 0; i < 33; i++ {
					metadata["key-"+strings.Repeat("0", i)] = "v"
				}
				tt.body = models.NewSecret{Name: "db", Value: "v", Metadata: metadata}
			}
			var req *http.Request
			if tt.rawBody != "" {
				req = httptest.NewRequest(http.MethodPost, "/secrets", strings.NewReader(tt.rawBody))
				req = req.WithContext(context.WithValue(req.Context(), userContextKey, user))
			} else {
				req = NewRequest(t, nil, tt.body, nil, user)
			}
			resp, apiErr := controller.CreateSecret(req)
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Equal(t, tt.wantMessage, apiErr.Message)
			assert.Nil(t, resp.Body)
		})
	}

	// Nothing was stored.
	list, apiErr := controller.ListSecrets(NewRequest(t, nil, nil, nil, user))
	require.Nil(t, apiErr)
	assert.Empty(t, list.Body)
}

// A caller may put a placeholder in a query parameter name. The name reaches
// neither the response nor the error the web framework logs.
func TestSecretQueryErrorsOmitParameterName(t *testing.T) {
	controller, _, teardown := setupSecretsAPI(t)
	defer teardown()
	user := adminTestUser()
	// unknownName stands in for a placeholder sent as a parameter name.
	const unknownName = "e2b-secrets-v2-stand-in"

	tests := []struct {
		name string
		call func() *web.ApiError
	}{
		{"list", func() *web.ApiError {
			_, apiErr := controller.ListSecrets(NewRequest(t, map[string]string{unknownName: "1"}, nil, nil, user))
			return apiErr
		}},
		{"get", func() *web.ApiError {
			_, apiErr := controller.GetSecret(NewRequest(t, map[string]string{unknownName: "1"}, nil, map[string]string{"secretID": "db"}, user))
			return apiErr
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiErr := tt.call()
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Equal(t, "unsupported query parameter", apiErr.Message)
			// The framework logs the error value, so it is checked as well.
			assert.NotContains(t, apiErr.Error(), unknownName)
		})
	}
}

func TestSecretListPagination(t *testing.T) {
	controller, _, teardown := setupSecretsAPI(t)
	defer teardown()
	user := adminTestUser()
	for _, name := range []string{"one", "two", "three"} {
		_, apiErr := controller.CreateSecret(NewRequest(t, nil, models.NewSecret{Name: name, Value: "v"}, nil, user))
		require.Nil(t, apiErr)
	}

	page, apiErr := controller.ListSecrets(NewRequest(t, map[string]string{"limit": "2"}, nil, nil, user))
	require.Nil(t, apiErr)
	require.Len(t, page.Body, 2)
	assert.Equal(t, "one", page.Body[0].Name)
	assert.Equal(t, "two", page.Body[1].Name)
	next, ok := page.Headers["X-Next-Token"]
	require.True(t, ok, "a partial page carries X-Next-Token")

	page, apiErr = controller.ListSecrets(NewRequest(t, map[string]string{"limit": "2", "nextToken": next}, nil, nil, user))
	require.Nil(t, apiErr)
	require.Len(t, page.Body, 1)
	assert.Equal(t, "three", page.Body[0].Name)
	assert.NotContains(t, page.Headers, "X-Next-Token")

	for name, query := range map[string]map[string]string{
		"zero limit":        {"limit": "0"},
		"limit over 100":    {"limit": "101"},
		"non-numeric limit": {"limit": "many"},
		"invalid token":     {"nextToken": "not-a-token"},
		"unknown parameter": {"cursor": "x"},
	} {
		t.Run(name, func(t *testing.T) {
			_, apiErr := controller.ListSecrets(NewRequest(t, query, nil, nil, user))
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
		})
	}

	_, apiErr = controller.ListSecrets(NewRequest(t, map[string]string{"limit": "101"}, nil, nil, user))
	require.NotNil(t, apiErr)
	assert.Equal(t, "limit must be between 1 and 100", apiErr.Message)
	_, apiErr = controller.ListSecrets(NewRequest(t, map[string]string{"nextToken": "not-a-token"}, nil, nil, user))
	require.NotNil(t, apiErr)
	assert.Equal(t, "invalid nextToken", apiErr.Message)
}

// TestSecretRoutes exercises the secrets endpoints through the real router:
// they exist only when enabled, require an API key and never allow caching.
func TestSecretRoutes(t *testing.T) {
	for _, path := range []string{"/secrets", adapters.CustomPrefix + "/api/secrets"} {
		t.Run(path, func(t *testing.T) {
			base, _, teardown := Setup(t)
			defer teardown()

			rec := httptest.NewRecorder()
			base.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			assert.Equal(t, http.StatusNotFound, rec.Code, "the secrets API is opt-in")

			sc := &Controller{
				mux:              http.NewServeMux(),
				keys:             base.keys,
				manager:          base.manager,
				mgrOpts:          base.mgrOpts,
				enableSecretsAPI: true,
			}
			sc.registerRoutes()

			serve := func(method, body string, authenticated bool) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				if authenticated {
					req.Header.Set(models.HeaderApiKey, InitKey)
				}
				rec := httptest.NewRecorder()
				sc.mux.ServeHTTP(rec, req)
				return rec
			}

			rec = serve(http.MethodPost, `{"name":"db","value":"v"}`, false)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

			rec = serve(http.MethodPost, `{"name":"db","value":"v"}`, true)
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

			rec = serve(http.MethodGet, "", true)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			assert.Contains(t, rec.Body.String(), `"name":"db"`)

			synctest.Test(t, func(t *testing.T) {
				drained := waitForTestDrain(sc)
				// The fake clock only advances while every goroutine in the bubble is
				// blocked, so the idle second has to be slept by this one.
				time.Sleep(2 * time.Second)
				requireDrainSealed(t, drained)
				rec := httptest.NewRecorder()
				sc.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
				assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			})
		})
	}
}

// TestSecretLogsExcludePlaceholder drives the secrets routes through the real
// router with a randomized placeholder in every position a caller controls and
// checks that neither it nor the value reaches a log line, while access logs
// keep the route pattern instead of the raw path.
func TestSecretLogsExcludePlaceholder(t *testing.T) {
	logs := logstest.New(t)
	base, _, teardown := Setup(t)
	defer teardown()
	sc := &Controller{
		mux:              http.NewServeMux(),
		keys:             base.keys,
		manager:          base.manager,
		mgrOpts:          base.mgrOpts,
		enableSecretsAPI: true,
	}
	sc.registerRoutes()

	// testRandomPart has the shape of a generated random part.
	placeholder := "${e2b.secrets.v2." + testRandomPart + "}"
	const value = "s3cr3t-value"
	serve := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set(models.HeaderApiKey, InitKey)
		rec := httptest.NewRecorder()
		sc.mux.ServeHTTP(rec, req)
		return rec
	}
	addressed := "/secrets/" + url.PathEscape(placeholder)
	for _, want := range []struct {
		rec  *httptest.ResponseRecorder
		code int
	}{
		{serve(http.MethodPost, "/secrets", `{"name":"db","value":"`+value+`","randomizedPlaceholder":true}`), http.StatusCreated},
		{serve(http.MethodPost, "/secrets", `{"name":"`+placeholder+`","value":"v"}`), http.StatusBadRequest},
		{serve(http.MethodGet, addressed, ""), http.StatusNotFound},
		{serve(http.MethodDelete, addressed, ""), http.StatusNotFound},
	} {
		require.Equal(t, want.code, want.rec.Code, want.rec.Body.String())
	}

	logged := logs.String()
	assert.Contains(t, logged, "Secret created")
	assert.Contains(t, logged, "path=GET /secrets/{secretID}")
	for _, secret := range []string{placeholder, testRandomPart, "e2b.secrets", value} {
		assert.NotContains(t, logged, secret)
	}
}

// testNamePlaceholder is the name-based reference; testRandomPart (defined in
// secret_placeholder_test.go) is the randomized one.
const testNamePlaceholder = "${e2b.secrets.db}"

func placeholderNetwork(placeholder string) *models.SandboxNetworkConfig {
	return &models.SandboxNetworkConfig{Rules: map[string][]models.SandboxNetworkRule{
		"api.example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-Token": "Bearer " + placeholder}}}},
	}}
}

// overriddenPlaceholderNetwork submits a reference that the next transform
// replaces, so the merged rules carry the plain value only.
func overriddenPlaceholderNetwork() *models.SandboxNetworkConfig {
	return &models.SandboxNetworkConfig{Rules: map[string][]models.SandboxNetworkRule{
		"api.example.com": {
			{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-Token": "Bearer " + testNamePlaceholder}}},
			{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-Token": "Bearer static"}}},
		},
	}}
}

// TestSecretPlaceholderRulesOnCreate covers the data plane of sandbox creation:
// placeholder rules are recorded verbatim with the owning team when the
// annotation backend is on, and rejected without echoing them otherwise.
func TestSecretPlaceholderRulesOnCreate(t *testing.T) {
	inlineRulesWithPlaceholder := `[{"name":"r","match":[{"domains":["api.example.com"]}],"actions":{"headerManipulation":{"set":[{"name":"x-token","value":"${e2b.secrets.db}"}]}}}]`
	tests := []struct {
		name           string
		annotations    bool
		user           *models.CreatedTeamAPIKey
		teamNamespace  string
		request        models.NewSandboxRequest
		wantMessage    string
		wantAnnotation string
	}{
		{
			name:        "name placeholder is recorded with the team",
			annotations: true, user: adminTestUser(),
			request:        models.NewSandboxRequest{Network: placeholderNetwork(testNamePlaceholder)},
			wantAnnotation: `{"team":"admin","network":{"rules":{"api.example.com":[{"transform":{"headers":{"x-token":"Bearer ${e2b.secrets.db}"}}}]}}}`,
		},
		{
			name:        "randomized placeholder is recorded verbatim",
			annotations: true, user: adminTestUser(),
			request:        models.NewSandboxRequest{Network: placeholderNetwork(testRandomPart)},
			wantAnnotation: `{"team":"admin","network":{"rules":{"api.example.com":[{"transform":{"headers":{"x-token":"Bearer ` + testRandomPart + `"}}}]}}}`,
		},
		{
			name:        "a team key records its own team",
			annotations: true, user: secretTeamUser("team-b"), teamNamespace: "team-b",
			request:        models.NewSandboxRequest{Network: placeholderNetwork(testNamePlaceholder)},
			wantAnnotation: `{"team":"team-b","network":{"rules":{"api.example.com":[{"transform":{"headers":{"x-token":"Bearer ${e2b.secrets.db}"}}}]}}}`,
		},
		{
			name:        "annotation backend disabled",
			user:        adminTestUser(),
			request:     models.NewSandboxRequest{Network: placeholderNetwork(testNamePlaceholder)},
			wantMessage: "network.rules reference secrets, but the annotation backend is disabled: enable --e2b-network-annotation",
		},
		{
			// A later transform replaces the reference, so the merged rules keep
			// none; without the backend the request is still rejected.
			name: "annotation backend disabled rejects an overridden reference", user: adminTestUser(),
			request:     models.NewSandboxRequest{Network: overriddenPlaceholderNetwork()},
			wantMessage: "network.rules reference secrets, but the annotation backend is disabled: enable --e2b-network-annotation",
		},
		{
			// With the backend the overriding value is what gets recorded.
			name: "annotation backend records the overriding value", annotations: true, user: adminTestUser(),
			request:        models.NewSandboxRequest{Network: overriddenPlaceholderNetwork()},
			wantAnnotation: `{"team":"admin","network":{"rules":{"api.example.com":[{"transform":{"headers":{"x-token":"Bearer static"}}}]}}}`,
		},
		{
			name:        "identity token placeholder",
			annotations: true, user: adminTestUser(),
			request:     models.NewSandboxRequest{Network: placeholderNetwork("${e2b.identity.tokens.github}")},
			wantMessage: "network.rules[0][0].transform.headers: identity token placeholders are not supported",
		},
		{
			name:        "unclosed placeholder",
			annotations: true, user: adminTestUser(),
			request:     models.NewSandboxRequest{Network: placeholderNetwork("${e2b.secrets.db")},
			wantMessage: "network.rules[0][0].transform.headers: unclosed placeholder",
		},
		{
			name:        "placeholder in allowOut",
			annotations: true, user: adminTestUser(),
			request:     models.NewSandboxRequest{Network: &models.SandboxNetworkConfig{AllowOut: []string{testRandomPart}}},
			wantMessage: "network.allowOut[0]: placeholders are only allowed in header values",
		},
		{
			name:        "placeholder in a metadata key",
			annotations: true, user: adminTestUser(),
			request:     models.NewSandboxRequest{Metadata: map[string]string{"${e2b.secrets.db}": "v"}},
			wantMessage: "metadata[0]: placeholders are only allowed in header values",
		},
		{
			name:        "placeholder in inline security rules",
			annotations: true, user: adminTestUser(),
			request:     models.NewSandboxRequest{Metadata: map[string]string{models.ExtensionKeySecurityRules: inlineRulesWithPlaceholder}},
			wantMessage: "secret placeholders are only supported in network.rules",
		},
		{
			// The decoder reports an unknown key by name; the name must not echo.
			name:        "placeholder as an inline security rules field name",
			annotations: true, user: adminTestUser(),
			request:     models.NewSandboxRequest{Metadata: map[string]string{models.ExtensionKeySecurityRules: `[{"${e2b.secrets.db}":"v"}]`}},
			wantMessage: "placeholder text is not allowed in field names",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, c, teardown := setupWithQuota(t, nil, tt.annotations)
			defer teardown()
			const template = "test-secret-placeholders"
			defer CreateSandboxPool(t, controller, template, 1, CreateSandboxPoolOptions{Namespace: tt.teamNamespace})()

			tt.request.TemplateID = template
			// No runtime runs in tests; skip its initialisation so delivery completes.
			if tt.request.Metadata == nil {
				tt.request.Metadata = map[string]string{}
			}
			tt.request.Metadata[models.ExtensionKeySkipInitRuntime] = agentsv1alpha1.True
			resp, apiErr := controller.CreateSandbox(NewRequest(t, nil, tt.request, nil, tt.user))
			if tt.wantMessage != "" {
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusBadRequest, apiErr.Code)
				assert.Contains(t, apiErr.Message, tt.wantMessage)
				// Errors never echo the submitted placeholder.
				assert.NotContains(t, apiErr.Message, "e2b.secrets")
				return
			}
			require.Nil(t, apiErr)
			require.Equal(t, http.StatusCreated, resp.Code)
			annotation := GetSandbox(t, resp.Body.SandboxID, c).Annotations[agentsv1alpha1.AnnotationE2BNetwork]
			require.JSONEq(t, tt.wantAnnotation, annotation)
		})
	}
}

// TestSecretPlaceholderRulesOnUpdate covers PUT /network: only a request that
// submits rules is validated, {} keeps the recorded rules and {"rules":{}}
// clears them, and the recorded team is kept whatever the backend state.
func TestSecretPlaceholderRulesOnUpdate(t *testing.T) {
	const (
		placeholderRule = `"transform":{"headers":{"x-token":"Bearer ${e2b.secrets.db}"}}}]`
		plainRule       = `"transform":{"headers":{"x-token":"Bearer static"}}}]`
		recordedRule    = `"transform":{"headers":{"x-static":"v"}}}]`
		// recorded is an annotation written while the backend was on.
		recorded            = `{"team":"admin","network":{"rules":{"legacy.example.com":[{` + recordedRule + `}}}`
		placeholderRules    = `{"rules":{"api.example.com":[{` + placeholderRule + `}}`
		placeholderRecorded = `{"team":"admin","network":{"rules":{"api.example.com":[{` + placeholderRule + `}}}`
		// recordedNoTeam is an annotation from before teams were recorded.
		recordedNoTeam = `{"network":{"rules":{"legacy.example.com":[{` + recordedRule + `}}}`
		plainRules     = `{"rules":{"api.example.com":[{` + plainRule + `}}`
		plainRecorded  = `{"team":"admin","network":{"rules":{"api.example.com":[{` + plainRule + `}}}`
		plainNoTeam    = `{"network":{"rules":{"api.example.com":[{` + plainRule + `}}}`
		// overriddenRules carries a reference that the next transform replaces.
		overriddenRules = `{"rules":{"api.example.com":[{"transform":{"headers":{"x-token":"Bearer ${e2b.secrets.db}"}}},{"transform":{"headers":{"x-token":"Bearer static"}}}]}}`
		disabledMessage = "network.rules reference secrets, but the annotation backend is disabled: enable --e2b-network-annotation"
		recreateMessage = "network.rules reference secrets, but this sandbox cannot resolve them: recreate the sandbox"
	)
	tests := []struct {
		name             string
		annotations      bool
		annotation       string
		body             string
		wantMessage      string
		wantAnnotation   string
		wantNoAnnotation bool
	}{
		{
			name: "annotated sandbox keeps its team", annotations: true,
			body: placeholderRules, wantAnnotation: placeholderRecorded,
		},
		{
			name: "annotation without a team requires recreation", annotations: true, annotation: recordedNoTeam,
			body: placeholderRules, wantMessage: recreateMessage, wantAnnotation: recordedNoTeam,
		},
		{
			name: "annotation without a team keeps rules on {}", annotations: true, annotation: recordedNoTeam,
			body: `{}`, wantAnnotation: recordedNoTeam,
		},
		{
			name: "annotation without a team accepts plain rules", annotations: true, annotation: recordedNoTeam,
			body: plainRules, wantAnnotation: plainNoTeam,
		},
		{
			name: "sandbox without the annotation follows the backend switch", annotations: false,
			body: placeholderRules, wantMessage: disabledMessage, wantNoAnnotation: true,
		},
		{
			// The reference is overridden, so the merged rules keep none of it;
			// the request is still treated as one that references a secret.
			name: "annotation without a team rejects an overridden reference", annotations: true, annotation: recordedNoTeam,
			body: overriddenRules, wantMessage: recreateMessage, wantAnnotation: recordedNoTeam,
		},
		{
			name: "backend disabled rejects an overridden reference", annotations: false, annotation: recorded,
			body: overriddenRules, wantMessage: disabledMessage, wantAnnotation: recorded,
		},
		{
			name: "backend disabled rejects placeholders on a recorded sandbox", annotations: false, annotation: recorded,
			body: placeholderRules, wantMessage: disabledMessage, wantAnnotation: recorded,
		},
		{
			name: "backend disabled keeps rules on {}", annotations: false, annotation: recorded,
			body: `{}`, wantAnnotation: recorded,
		},
		{
			name: "backend disabled clears rules on {\"rules\":{}}", annotations: false, annotation: recorded,
			body: `{"rules":{}}`, wantAnnotation: `{"team":"admin","network":{}}`,
		},
		{
			name: "backend disabled accepts plain rules", annotations: false, annotation: recorded,
			body: plainRules, wantAnnotation: plainRecorded,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			controller, c, teardown := setupWithQuota(t, nil, tt.annotations)
			defer teardown()
			const template = "test-secret-update"
			defer CreateSandboxPool(t, controller, template, 1)()
			created, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: template, Metadata: map[string]string{models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True},
			}, nil, adminTestUser()))
			require.Nil(t, apiErr)
			if tt.annotation != "" {
				sandbox := GetSandbox(t, created.Body.SandboxID, c)
				patch := ctrlclient.MergeFrom(sandbox.DeepCopy())
				sandbox.Annotations[agentsv1alpha1.AnnotationE2BNetwork] = tt.annotation
				require.NoError(t, c.Patch(t.Context(), sandbox, patch))
			}
			params := map[string]string{"sandboxID": created.Body.SandboxID}

			resp, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, json.RawMessage(tt.body), params, adminTestUser()))
			after := GetSandbox(t, created.Body.SandboxID, c).Annotations[agentsv1alpha1.AnnotationE2BNetwork]
			if tt.wantMessage != "" {
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusBadRequest, apiErr.Code)
				assert.Contains(t, apiErr.Message, tt.wantMessage)
				// Errors never echo the submitted placeholder.
				assert.NotContains(t, apiErr.Message, "e2b.secrets")
				assert.NotEqual(t, http.StatusNoContent, resp.Code)
			} else {
				require.Nil(t, apiErr)
				assert.Equal(t, http.StatusNoContent, resp.Code)
			}
			if tt.wantNoAnnotation {
				assert.NotContains(t, after, agentsv1alpha1.AnnotationE2BNetwork)
				return
			}
			assert.JSONEq(t, tt.wantAnnotation, after)
		})
	}
}
