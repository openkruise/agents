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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/openkruise/agents/pkg/configreload"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils/logs"
)

type lookupKeyStorage struct {
	byKey      map[string]*models.CreatedTeamAPIKey
	calls      []string
	operations []string
}

func TestReadyBeforeConfigRoutes(t *testing.T) {
	auth := &keys.Config{}
	for _, tt := range []struct {
		keyConfig    *keys.Config
		method, path string
	}{
		{nil, http.MethodGet, "/v2/sandboxes"},
		{auth, http.MethodGet, "/kruise/api/v2/sandboxes"},
		{auth, http.MethodPost, "/kruise/api/sandboxes/test/traffic-access-token"},
		{auth, http.MethodGet, "/api-keys"},
		{auth, http.MethodGet, "/kruise/api/api-keys"},
	} {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			controller := NewController(ControllerOptions{ReadyBeforeConfig: true, KeyConfig: tt.keyConfig})
			store := &lookupKeyStorage{}
			if tt.keyConfig != nil {
				controller.keys = store
			}
			controller.registerRoutes()
			req := httptest.NewRequest(tt.method, tt.path, nil)
			req.Header.Set(models.HeaderApiKey, "test-key")
			w := httptest.NewRecorder()
			controller.mux.ServeHTTP(w, req)
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			require.Contains(t, w.Body.String(), `"code":503`)
			require.Contains(t, w.Body.String(), `"request_id"`)
			require.Empty(t, store.calls, "waiting requests must not touch authentication storage")
		})
	}
}

func (s *lookupKeyStorage) Reload(context.Context, map[string]string) (configreload.Result, error) {
	return configreload.Accepted, nil
}
func (s *lookupKeyStorage) Run()  {}
func (s *lookupKeyStorage) Stop() {}

func (s *lookupKeyStorage) LoadByKey(ctx context.Context, key string) (*models.CreatedTeamAPIKey, bool) {
	s.calls = append(s.calls, key)
	s.operations = append(s.operations, tracing.TraceOperationFromContext(ctx))
	user, ok := s.byKey[key]
	return user, ok
}

func (s *lookupKeyStorage) LoadByID(_ context.Context, id string) (*models.CreatedTeamAPIKey, bool) {
	for _, user := range s.byKey {
		if user.ID.String() == id {
			return user, true
		}
	}
	return nil, false
}

func (s *lookupKeyStorage) CreateKey(context.Context, *models.CreatedTeamAPIKey, keys.CreateKeyOptions) (*models.CreatedTeamAPIKey, error) {
	return nil, nil
}

func (s *lookupKeyStorage) DeleteKey(context.Context, *models.CreatedTeamAPIKey) error {
	return nil
}

func (s *lookupKeyStorage) ListByOwnerTeam(context.Context, *models.CreatedTeamAPIKey) ([]*models.TeamAPIKey, error) {
	return nil, nil
}

func (s *lookupKeyStorage) ListLimited(context.Context) ([]*models.CreatedTeamAPIKey, error) {
	return nil, nil
}

func (s *lookupKeyStorage) ListTeams(context.Context, *models.CreatedTeamAPIKey) ([]*models.ListedTeam, error) {
	return nil, nil
}

func (s *lookupKeyStorage) FindTeamByName(context.Context, string) (*models.Team, bool, error) {
	return nil, false, nil
}

func TestVolumeAPIRouteGating(t *testing.T) {
	routes := []struct {
		method, path string
		// methodMismatch marks paths where no POST route exists but the
		// GET/DELETE volumeID wildcards match the path: ServeMux rejects the
		// method with 405 instead of falling through to CreateVolume.
		methodMismatch bool
	}{
		{method: http.MethodPost, path: "/volumes"},
		{method: http.MethodGet, path: "/volumes"},
		{method: http.MethodGet, path: "/volumes/pv-test"},
		{method: http.MethodDelete, path: "/volumes/pv-test"},
		{method: http.MethodPost, path: "/volumes/connect", methodMismatch: true},
		{method: http.MethodGet, path: adapters.CustomPrefix + "/api/volumes"},
		{method: http.MethodPost, path: adapters.CustomPrefix + "/api/volumes/connect", methodMismatch: true},
	}
	for _, enable := range []bool{false, true} {
		controller := NewController(ControllerOptions{
			ReadyBeforeConfig: true,
			KeyConfig:         &keys.Config{},
			EnableVolumeAPI:   enable,
		})
		controller.registerRoutes()
		for _, rt := range routes {
			t.Run(fmt.Sprintf("enable=%v %s %s", enable, rt.method, rt.path), func(t *testing.T) {
				req := httptest.NewRequest(rt.method, rt.path, nil)
				w := httptest.NewRecorder()
				controller.mux.ServeHTTP(w, req)
				switch {
				case enable && rt.methodMismatch:
					require.Equal(t, http.StatusMethodNotAllowed, w.Code)
				case enable:
					// Registered routes reject with 503 before authentication
					// while business admission is closed.
					require.Equal(t, http.StatusServiceUnavailable, w.Code)
				default:
					require.Equal(t, http.StatusNotFound, w.Code)
				}
			})
		}
	}
}

// TestCollectionRoutesRejectDeeperPaths guards against the trailing-slash
// subtree fall-through: POST /sandboxes/<x>, /v2/sandboxes/<x> and
// /api-keys/<x> must not reach the create handlers and create resources.
// Where a GET/DELETE wildcard matches the path the mux answers 405; otherwise
// it answers 404. Both are mux defaults, never handler-generated JSON errors.
func TestCollectionRoutesRejectDeeperPaths(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	for _, tt := range []struct {
		path       string
		wantStatus int
		wantBody   string
	}{
		{"/sandboxes/legacy-connect", http.StatusMethodNotAllowed, "Method Not Allowed\n"},
		{"/sandboxes/a/b", http.StatusNotFound, "404 page not found\n"},
		{"/v2/sandboxes/legacy-connect", http.StatusNotFound, "404 page not found\n"},
		{"/api-keys/legacy-connect", http.StatusMethodNotAllowed, "Method Not Allowed\n"},
		{adapters.CustomPrefix + "/api/sandboxes/legacy-connect", http.StatusMethodNotAllowed, "Method Not Allowed\n"},
		{adapters.CustomPrefix + "/api/v2/sandboxes/legacy-connect", http.StatusNotFound, "404 page not found\n"},
		{adapters.CustomPrefix + "/api/api-keys/legacy-connect", http.StatusMethodNotAllowed, "Method Not Allowed\n"},
	} {
		t.Run(tt.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(`{"templateID":"some-template","name":"leaked"}`))
			req.Header.Set(models.HeaderApiKey, InitKey)
			rec := httptest.NewRecorder()
			controller.mux.ServeHTTP(rec, req)
			require.Equal(t, tt.wantStatus, rec.Code)
			require.Equal(t, tt.wantBody, rec.Body.String(), "must be the mux default, not a handler response")
		})
	}

	sandboxList := &v1alpha1.SandboxList{}
	require.NoError(t, fc.List(t.Context(), sandboxList))
	assert.Empty(t, sandboxList.Items, "rejected requests must not create a Sandbox")
}

func TestConnectRouteTraceOperation(t *testing.T) {
	for _, suffix := range []string{
		"/sandboxes/test-sandbox/connect",
		"/v2/sandboxes/test-sandbox/connect",
	} {
		for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
			path := prefix + suffix
			t.Run(path, func(t *testing.T) {
				storage := &lookupKeyStorage{}
				controller := &Controller{mux: http.NewServeMux(), keys: storage}
				controller.registerRoutes()

				req := httptest.NewRequest(http.MethodPost, path, nil)
				req.Header.Set(models.HeaderApiKey, "invalid-key")
				rec := httptest.NewRecorder()
				controller.mux.ServeHTTP(rec, req)

				// Check the trace label during authentication, before any Sandbox state lookup.
				require.Equal(t, http.StatusUnauthorized, rec.Code)
				assert.Equal(t, []string{"invalid-key"}, storage.calls)
				assert.Equal(t, []string{traceOpResume}, storage.operations)
			})
		}
	}
}

func TestCreateRouteTraceOperation(t *testing.T) {
	for _, suffix := range []string{"/sandboxes", "/v2/sandboxes"} {
		for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
			path := prefix + suffix
			t.Run(path, func(t *testing.T) {
				storage := &lookupKeyStorage{}
				controller := &Controller{mux: http.NewServeMux(), keys: storage}
				controller.registerRoutes()

				req := httptest.NewRequest(http.MethodPost, path, nil)
				req.Header.Set(models.HeaderApiKey, "invalid-key")
				rec := httptest.NewRecorder()
				controller.mux.ServeHTTP(rec, req)

				require.Equal(t, http.StatusUnauthorized, rec.Code)
				assert.Equal(t, []string{"invalid-key"}, storage.calls)
				assert.Equal(t, []string{traceOpCreate}, storage.operations)
			})
		}
	}
}

// TestCheckApiKey_WithRealSetup tests CheckApiKey with full Setup
func TestCheckApiKey_WithRealSetup(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	// The Setup creates admin key with InitKey
	adminUser := adminTestUser()

	// Create a regular user key using CreateKey API
	ctx := logs.NewContext()
	regularUser, err := controller.keys.CreateKey(ctx, adminUser, keys.CreateKeyOptions{Name: "regular-user", TeamName: "regular-team"})
	require.NoError(t, err)
	require.NotNil(t, regularUser)
	refreshKeyStorageForTest(t, controller)

	tests := []struct {
		name          string
		apiKeyHeader  string
		expectError   bool
		expectedCode  int
		expectedMsg   string
		expectCtxUser bool
		expectedUser  *models.CreatedTeamAPIKey
	}{
		{
			name:          "valid admin API key",
			apiKeyHeader:  InitKey,
			expectError:   false,
			expectCtxUser: true,
			expectedUser:  adminUser,
		},
		{
			name:          "valid regular user API key",
			apiKeyHeader:  regularUser.Key,
			expectError:   false,
			expectCtxUser: true,
			expectedUser:  regularUser,
		},
		{
			name:          "valid E2B SDK compatible regular user API key",
			apiKeyHeader:  keys.EncodeForE2BSDK(regularUser.Key),
			expectError:   false,
			expectCtxUser: true,
			expectedUser:  regularUser,
		},
		{
			name:         "invalid API key",
			apiKeyHeader: "invalid-key",
			expectError:  true,
			expectedCode: http.StatusUnauthorized,
			expectedMsg:  "Invalid API Key",
		},
		{
			name:         "empty X-API-KEY header",
			apiKeyHeader: "",
			expectError:  true,
			expectedCode: http.StatusUnauthorized,
			expectedMsg:  "Invalid API Key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://localhost/test", nil)
			require.NoError(t, err)

			if tt.apiKeyHeader != "" {
				req.Header.Set(models.HeaderApiKey, tt.apiKeyHeader)
			}

			ctx := logs.NewContext()
			newCtx, apiErr := controller.CheckApiKey(ctx, req)

			if tt.expectError {
				assert.NotNil(t, apiErr)
				if apiErr != nil {
					assert.Equal(t, tt.expectedCode, apiErr.Code)
					assert.Equal(t, tt.expectedMsg, apiErr.Message)
					if tt.apiKeyHeader != "" {
						assert.NotContains(t, apiErr.Message, tt.apiKeyHeader)
						if decoded, ok := keys.DecodeFromE2BSDKCompatible(tt.apiKeyHeader); ok {
							assert.NotContains(t, apiErr.Message, decoded)
						}
					}
				}
			} else {
				assert.Nil(t, apiErr)
				if tt.expectCtxUser {
					user := GetUserFromContext(newCtx)
					assert.NotNil(t, user)
					if user != nil && tt.expectedUser != nil {
						assert.Equal(t, tt.expectedUser.ID, user.ID)
					}
				}
			}
		})
	}
}

func TestCheckApiKey_CanonicalizesE2BSDKCompatibleKeys(t *testing.T) {
	rawKey := "legacy-raw-key"
	rawUser := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  rawKey,
		Name: "legacy-user",
		Team: &models.Team{Name: "team-a"},
	}
	encodedRawKey := keys.EncodeForE2BSDK(rawKey)

	e2bLikeRawKey := "e2b_000000000000000"
	e2bLikeUser := &models.CreatedTeamAPIKey{
		ID:   uuid.New(),
		Key:  e2bLikeRawKey,
		Name: "e2b-like-user",
		Team: &models.Team{Name: "team-a"},
	}
	encodedE2bLikeKey := keys.EncodeForE2BSDK(e2bLikeRawKey)
	emptyKeyAdmin := &models.CreatedTeamAPIKey{ID: keys.AdminKeyID, Team: models.AdminTeam()}

	tests := []struct {
		name      string
		stored    map[string]*models.CreatedTeamAPIKey
		header    *string
		wantUser  *models.CreatedTeamAPIKey
		wantCalls []string
	}{
		{
			name:      "raw key authenticates directly",
			stored:    map[string]*models.CreatedTeamAPIKey{rawKey: rawUser},
			header:    ptr.To(rawKey),
			wantUser:  rawUser,
			wantCalls: []string{rawKey},
		},
		{
			name:      "compatible key authenticates as decoded raw key",
			stored:    map[string]*models.CreatedTeamAPIKey{rawKey: rawUser},
			header:    ptr.To(encodedRawKey),
			wantUser:  rawUser,
			wantCalls: []string{rawKey},
		},
		{
			name:      "E2B-like raw key authenticates directly",
			stored:    map[string]*models.CreatedTeamAPIKey{e2bLikeRawKey: e2bLikeUser},
			header:    ptr.To(e2bLikeRawKey),
			wantUser:  e2bLikeUser,
			wantCalls: []string{e2bLikeRawKey},
		},
		{
			name:      "E2B-like key authenticates as decoded raw key",
			stored:    map[string]*models.CreatedTeamAPIKey{e2bLikeRawKey: e2bLikeUser},
			header:    ptr.To(encodedE2bLikeKey),
			wantUser:  e2bLikeUser,
			wantCalls: []string{e2bLikeRawKey},
		},
		{
			name:   "missing header rejects stored empty admin key",
			stored: map[string]*models.CreatedTeamAPIKey{"": emptyKeyAdmin},
		},
		{
			name:   "empty header rejects stored empty admin key",
			stored: map[string]*models.CreatedTeamAPIKey{"": emptyKeyAdmin},
			header: ptr.To(""),
		},
		{
			name:   "compatible empty key rejects stored empty admin key",
			stored: map[string]*models.CreatedTeamAPIKey{"": emptyKeyAdmin},
			header: ptr.To(keys.EncodeForE2BSDK("")),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			storage := &lookupKeyStorage{byKey: tt.stored}
			controller := &Controller{keys: storage}
			req, err := http.NewRequest(http.MethodGet, "http://localhost/test", nil)
			require.NoError(t, err)
			if tt.header != nil {
				req.Header.Set(models.HeaderApiKey, *tt.header)
			}

			newCtx, apiErr := controller.CheckApiKey(logs.NewContext(), req)

			if tt.wantUser == nil {
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusUnauthorized, apiErr.Code)
				assert.Equal(t, "Invalid API Key", apiErr.Message)
				assert.Nil(t, GetUserFromContext(newCtx))
			} else {
				require.Nil(t, apiErr)
				user := GetUserFromContext(newCtx)
				require.NotNil(t, user)
				assert.Equal(t, tt.wantUser.ID, user.ID)
			}
			assert.Equal(t, tt.wantCalls, storage.calls)
		})
	}
}

func TestCheckApiKeyOnlyAuthenticates(t *testing.T) {
	user := adminTestUser()
	for _, pathKey := range []string{"sandboxID", "volumeID"} {
		t.Run(pathKey, func(t *testing.T) {
			// No Manager is installed. Authentication must not load the resource.
			sc := &Controller{keys: &lookupKeyStorage{byKey: map[string]*models.CreatedTeamAPIKey{InitKey: user}}}
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.SetPathValue(pathKey, "missing")
			req.Header.Set(models.HeaderApiKey, InitKey)
			ctx, err := sc.CheckApiKey(t.Context(), req)
			require.Nil(t, err)
			assert.Equal(t, user, GetUserFromContext(ctx))

			sc.keys = nil
			ctx, err = sc.CheckApiKey(t.Context(), req)
			require.Nil(t, err)
			assert.Same(t, AnonymousUser, GetUserFromContext(ctx))
		})
	}
}

func resourceRequest(t *testing.T, sc *Controller, method, path, key string, status int) string {
	t.Helper()
	return resourceRequestOn(t, sc.mux, method, path, key, status)
}

func resourceRequestOn(t *testing.T, handler http.Handler, method, path, key string, status int) string {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set(models.HeaderApiKey, key)
	// Error bodies include the request ID. Hold it fixed for comparisons.
	req.Header.Set("X-Request-ID", "0123456789abcdef0123456789abcdef")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	require.Equal(t, status, rec.Code, rec.Body.String())
	return rec.Body.String()
}

func TestSandboxResourceAuthorization(t *testing.T) {
	quota := &fakeQuotaManager{}
	sc, _, teardown := SetupWithQuota(t, quota)
	defer teardown()
	owner, err := sc.keys.CreateKey(t.Context(), adminTestUser(), keys.CreateKeyOptions{Name: "owner", TeamName: "team-a"})
	require.NoError(t, err)
	other, err := sc.keys.CreateKey(t.Context(), adminTestUser(), keys.CreateKeyOptions{Name: "other", TeamName: "team-a"})
	require.NoError(t, err)
	refreshKeyStorageForTest(t, sc)

	const path = "/sandboxes/team-a--example"
	missing := resourceRequest(t, sc, http.MethodGet, path, other.Key, http.StatusNotFound)
	resourceRequest(t, sc, http.MethodDelete, path, other.Key, http.StatusNoContent)
	// Create directly in the backend, without publishing a local route.
	CreateClaimedSandboxCR(t, sc, "team-a", "example", "template", owner.ID.String(), nil)
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		for _, key := range []string{other.Key, InitKey} {
			got := resourceRequest(t, sc, http.MethodGet, prefix+path, key, http.StatusNotFound)
			assert.Equal(t, missing, got)
			resourceRequest(t, sc, http.MethodDelete, prefix+path, key, http.StatusNoContent)
		}
		resourceRequest(t, sc, http.MethodGet, prefix+path, owner.Key, http.StatusOK)
	}
	assert.Zero(t, quota.releaseCalls.Load())

	// A global route must not turn an out-of-scope cache miss into a timeout.
	routes := getTestInfraRoutes(sc)
	for _, tc := range []struct {
		name, namespace, routeOwner string
		build                       bool
	}{
		{"other-team", "team-b", owner.ID.String(), false},
		{"other-key", "team-a", other.ID.String(), false},
		{"build", "team-a", owner.ID.String(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := sandboxroute.Route{ID: tc.name, Namespace: tc.namespace, Name: tc.name, Owner: tc.routeOwner,
				UID: "uid", ResourceVersion: "1", TemplateBuild: tc.build}
			routes.SetRoute(route)
			_, found := routes.LoadRoute(route.ID)
			require.True(t, found)
			resourceRequest(t, sc, http.MethodGet, "/sandboxes/"+route.ID, owner.Key, http.StatusNotFound)
			resourceRequest(t, sc, http.MethodDelete, "/sandboxes/"+route.ID, InitKey, http.StatusNoContent)
			resourceRequest(t, sc, http.MethodPost, adapters.CustomPrefix+"/api/sandboxes/"+route.ID+"/traffic-access-token", owner.Key, http.StatusNotFound)
		})
	}
}

// TestCheckApiKey_AnonymousUserAdminKeyCompatibility protects the one-way transition from
// authentication disabled to enabled: the canonical admin key adopts anonymously owned resources.
func TestCheckApiKey_AnonymousUserAdminKeyCompatibility(t *testing.T) {
	assert.Equal(t, keys.AdminKeyID, AnonymousUser.ID, "AnonymousUser resources should remain accessible to the canonical admin key")
	assert.Equal(t, "auth-disabled", AnonymousUser.Name, "AnonymousUser should have auth-disabled name")
	assert.Equal(t, models.AdminTeam(), AnonymousUser.Team, "AnonymousUser should carry canonical admin team")
}

// TestGetUserFromContext tests the GetUserFromContext helper function
func TestGetUserFromContext(t *testing.T) {
	tests := []struct {
		name       string
		ctxValue   any
		expectNil  bool
		expectedID uuid.UUID
	}{
		{
			name:       "valid user",
			ctxValue:   &models.CreatedTeamAPIKey{ID: keys.AdminKeyID, Name: "admin"},
			expectNil:  false,
			expectedID: keys.AdminKeyID,
		},
		{
			name:      "nil value",
			ctxValue:  nil,
			expectNil: true,
		},
		{
			name:      "wrong type - string",
			ctxValue:  "user",
			expectNil: true,
		},
		{
			name:      "wrong type - int",
			ctxValue:  123,
			expectNil: true,
		},
		{
			name:      "wrong type - map",
			ctxValue:  map[string]string{"id": "test"},
			expectNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.ctxValue != nil {
				ctx = context.WithValue(ctx, userContextKey, tt.ctxValue)
			}

			user := GetUserFromContext(ctx)

			if tt.expectNil {
				assert.Nil(t, user)
			} else {
				assert.NotNil(t, user)
				if user != nil {
					assert.Equal(t, tt.expectedID, user.ID)
				}
			}
		})
	}
}

func TestValidateTeamNamespace(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	// Create a real Kubernetes namespace whose name happens to contain "--" so we can
	// prove the rejection comes from the validator, not from "namespace not found".
	require.NoError(t, fc.Create(t.Context(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "team--blue"},
	}))
	require.NoError(t, fc.Create(t.Context(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "team-a"},
	}))

	for _, tt := range []struct {
		name, teamName, wantError string
	}{
		{name: "valid namespace passes", teamName: "team-a"},
		{name: "empty namespace rejected", wantError: "must not be empty"},
		{name: "double-dash rejected even when namespace exists", teamName: "team--blue", wantError: "must not contain"},
		{name: "double-dash at start", teamName: "--prefix", wantError: "must not contain"},
		{name: "double-dash at end", teamName: "team--", wantError: "must not contain"},
		{name: "triple dash contains the reserved separator", teamName: "a---b", wantError: "must not contain"},
		{name: "missing namespace returns 400 too but for different reason", teamName: "no-such-ns", wantError: "does not exist"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			apiErr := controller.validateTeamNamespace(t.Context(), tt.teamName)
			if tt.wantError == "" {
				assert.Nil(t, apiErr)
				return
			}
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, tt.wantError)
		})
	}
}

func TestVolumeResourceAuthorization(t *testing.T) {
	base, fc, teardown := Setup(t)
	defer teardown()
	sc := NewController(ControllerOptions{EnableVolumeAPI: true, Manager: base.mgrOpts})
	sc.manager, sc.keys = base.manager, base.keys
	sc.registerRoutes()
	other, err := sc.keys.CreateKey(t.Context(), adminTestUser(), keys.CreateKeyOptions{Name: "other"})
	require.NoError(t, err)
	refreshKeyStorageForTest(t, base)

	const path = "/volumes/pv-admin"
	missingGet := resourceRequest(t, sc, http.MethodGet, path, other.Key, http.StatusNotFound)
	missingDelete := resourceRequest(t, sc, http.MethodDelete, path, other.Key, http.StatusNotFound)
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-admin", Namespace: sc.mgrOpts.SystemNamespace,
			Annotations: map[string]string{v1alpha1.AnnotationOwner: keys.AdminKeyID.String()}},
		Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-admin"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	require.NoError(t, fc.Create(t.Context(), pvc))
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		assert.Equal(t, missingGet, resourceRequest(t, sc, http.MethodGet, prefix+path, other.Key, http.StatusNotFound))
		assert.Equal(t, missingDelete, resourceRequest(t, sc, http.MethodDelete, prefix+path, other.Key, http.StatusNotFound))
		resourceRequest(t, sc, http.MethodGet, prefix+path, InitKey, http.StatusOK)
	}

	// Pre-existing unowned claims remain readable but cannot be deleted.
	pvc.Annotations = nil
	require.NoError(t, fc.Update(t.Context(), pvc))
	assert.Equal(t, missingDelete, resourceRequest(t, sc, http.MethodDelete, path, other.Key, http.StatusNotFound))
	resourceRequest(t, sc, http.MethodGet, path, other.Key, http.StatusOK)
}

func TestCustomTemplateRoutes(t *testing.T) {
	base, c := setupTemplateAPI(t)
	const path = "/v1/templates"
	require.Nil(t, base.customServer)
	require.Nil(t, NewController(ControllerOptions{CustomPort: 8081}).customServer)

	sc := NewController(ControllerOptions{CustomPort: 8081, KeyConfig: base.keyCfg, Manager: base.mgrOpts})
	sc.manager, sc.keys = base.manager, base.keys
	sc.registerRoutes()
	require.NotNil(t, sc.customServer)
	templates := sc.customServer.Handler
	for _, prefix := range []string{"", adapters.CustomPrefix + "/api"} {
		resourceRequest(t, sc, http.MethodGet, prefix+path, InitKey, http.StatusNotFound)
	}
	resourceRequestOn(t, templates, http.MethodGet, adapters.CustomPrefix+"/api"+path, InitKey, http.StatusNotFound)
	resourceRequestOn(t, templates, http.MethodGet, "/templates", InitKey, http.StatusNotFound)
	resourceRequestOn(t, templates, http.MethodGet, path, "", http.StatusUnauthorized)
	newKey := func(name, team string) string {
		t.Helper()
		user, err := sc.keys.CreateKey(t.Context(), adminTestUser(), keys.CreateKeyOptions{Name: name, TeamName: team})
		require.NoError(t, err)
		return user.Key
	}
	creator := newKey("creator", "team-a")
	member := newKey("member", "team-a")
	other := newKey("other", "team-b")
	refreshKeyStorageForTest(t, base)
	create := func(body string, code int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set(models.HeaderApiKey, creator)
		rec := httptest.NewRecorder()
		templates.ServeHTTP(rec, req)
		require.Equal(t, code, rec.Code, rec.Body.String())
		return rec
	}
	for _, tt := range []struct{ body, field string }{
		{`{"name":"app:default","spec":{}}`, "tag"},
		{`{"name":"aliases","spec":{}}`, "name"},
		{`{"name":"app.dev","spec":{}}`, "name"},
		{`{"name":"app","namespace":"team-b"}`, "namespace"},
		{`{"name":"app","spec":{"containers":[{"name":"app"}]}}`, "image"},
		{`{"name":"app","options":{"runCommands":[]}}`, "runCommands"},
		{`{"name":"app","options":{"checkpoint":true}}`, "checkpoint"},
		{`{"name":"app","backend":"unavailable"}`, "backend"},
		{`{"name":"blank","backend":"","spec":{"containers":[{"name":"app","image":"app"}]}}`, "backend"},
		{`{"name":"null","backend":null,"spec":{"containers":[{"name":"app","image":"app"}]}}`, "backend"},
		{`{"name":"invalid","backend":1,"spec":{"containers":[{"name":"app","image":"app"}]}}`, "backend"},
		{`{"name":"repeated","backend":"k8s","backend":"k8s","spec":{"containers":[{"name":"app","image":"app"}]}}`, "backend"},
		{`{"name":"conflict","backend":"substrate","backend":"k8s","spec":{"containers":[{"name":"app","image":"app"}]}}`, "backend"},
	} {
		rec := create(tt.body, http.StatusBadRequest)
		assert.Contains(t, rec.Body.String(), tt.field)
	}
	const body = `{"name":"My_App","metadata":{"labels":{"env":"test"}},"spec":{"containers":[{"name":"app","image":"app:v1"},{"name":"side","image":"side:v1"}]}}`
	rec := create(body, http.StatusCreated)
	const detail = path + "/my_app"
	assert.Equal(t, detail, rec.Header().Get("Location"))
	const pending = `{"name":"my_app","templateId":"my_app","status":"Pending","backend":"k8s"}`
	assert.JSONEq(t, pending, rec.Body.String())
	create(body, http.StatusConflict)
	assert.JSONEq(t, pending, resourceRequestOn(t, templates, http.MethodGet, detail+"?backend=k8s", member, http.StatusOK))
	assert.JSONEq(t, "[]", resourceRequestOn(t, templates, http.MethodGet, path, other, http.StatusOK))
	resourceRequestOn(t, templates, http.MethodGet, detail, other, http.StatusNotFound)
	resourceRequestOn(t, templates, http.MethodDelete, detail, other, http.StatusNoContent)
	for _, query := range []string{"?backend=", "?backend=other", "?backend=k8s&backend=other", "?namespace=team-b", "?backend=%zz"} {
		resourceRequestOn(t, templates, http.MethodDelete, detail+query, member, http.StatusBadRequest)
	}
	var versions v1alpha1.SandboxTemplateList
	require.NoError(t, c.List(t.Context(), &versions))
	require.Len(t, versions.Items, 1)
	v := &versions.Items[0]
	assert.Equal(t, "team-a", v.Namespace)
	assert.Equal(t, "test", v.Labels["env"])
	assert.Len(t, v.Spec.Template.Spec.Containers, 2)
	v.Status.ObservedGeneration = v.Generation
	v.Status.Conditions = []metav1.Condition{{Type: v1alpha1.SandboxTemplateConditionBuildReady, Message: "private registry diagnostic"}}
	for _, tt := range []struct {
		phase     v1alpha1.SandboxTemplateBuildPhase
		artifacts []v1alpha1.SandboxTemplateArtifact
		want      string
	}{
		{
			phase: v1alpha1.SandboxTemplatePhaseReady,
			want:  `{"name":"my_app","templateId":"my_app","status":"Ready","backend":"k8s"}`,
		},
		{
			phase:     v1alpha1.SandboxTemplatePhaseReady,
			artifacts: []v1alpha1.SandboxTemplateArtifact{{Type: v1alpha1.SandboxTemplateArtifactCheckpoint}},
			want:      `{"name":"my_app","templateId":"my_app","status":"Failed","backend":"k8s","message":"Template has no deliverable build."}`,
		},
		{
			phase: v1alpha1.SandboxTemplatePhaseFailed,
			want:  `{"name":"my_app","templateId":"my_app","status":"Failed","backend":"k8s","message":"Template build failed."}`,
		},
	} {
		v.Status.Phase, v.Status.Artifacts = tt.phase, tt.artifacts
		require.NoError(t, c.Status().Update(t.Context(), v))
		assert.JSONEq(t, tt.want, resourceRequestOn(t, templates, http.MethodGet, detail, member, http.StatusOK))
		assert.JSONEq(t, "["+tt.want+"]", resourceRequestOn(t, templates, http.MethodGet, path, member, http.StatusOK))
	}
	assert.Contains(t, resourceRequest(t, sc, http.MethodGet, "/templates", member, http.StatusOK), `"templateID":"my_app"`)
	// Keep the Version in storage after deletion so reads must filter it out.
	v.Finalizers = append(v.Finalizers, "test.example.com/hold")
	require.NoError(t, c.Update(t.Context(), v))
	for range 2 {
		assert.Empty(t, resourceRequestOn(t, templates, http.MethodDelete, detail, member, http.StatusNoContent))
	}
	require.NoError(t, c.List(t.Context(), &versions))
	require.Len(t, versions.Items, 1)
	require.NotNil(t, versions.Items[0].DeletionTimestamp)
	// Deleting Versions remain reserved until the name index no longer contains them.
	create(body, http.StatusConflict)
	resourceRequestOn(t, templates, http.MethodGet, detail, creator, http.StatusNotFound)
	assert.JSONEq(t, "[]", resourceRequestOn(t, templates, http.MethodGet, path, creator, http.StatusOK))
	assert.NotContains(t, resourceRequest(t, sc, http.MethodGet, "/templates", member, http.StatusOK), `"templateID":"my_app"`)
}
