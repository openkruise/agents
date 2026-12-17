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
	"errors"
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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/pkg/configreload"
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

// TestCheckApiKey_SandboxOwnership tests CheckApiKey with sandbox ownership validation
func TestCheckApiKey_SandboxOwnership(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()

	templateName := "test-template-auth"

	// Create admin user
	adminUser := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}

	// Create a regular user
	ctx := logs.NewContext()
	regularUser, err := controller.keys.CreateKey(ctx, adminUser, keys.CreateKeyOptions{Name: "regular-user", TeamName: "regular-team"})
	require.NoError(t, err)
	require.NotNil(t, regularUser)

	// Create another user for non-owner test
	anotherUser, err := controller.keys.CreateKey(ctx, adminUser, keys.CreateKeyOptions{Name: "another-user", TeamName: "another-team"})
	require.NoError(t, err)
	require.NotNil(t, anotherUser)
	refreshKeyStorageForTest(t, controller)

	adminCleanup := CreateSandboxPool(t, controller, templateName, 2)
	defer adminCleanup()
	regularCleanup := CreateSandboxPool(t, controller, templateName, 2, CreateSandboxPoolOptions{Namespace: regularUser.Team.Name})
	defer regularCleanup()

	// Create sandbox owned by regular user
	createResp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: "true",
		},
	}, nil, regularUser))
	require.Nil(t, apiErr)
	require.NotNil(t, createResp)
	sandboxID := createResp.Body.SandboxID

	// Create sandbox owned by admin user
	adminCreateResp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: "true",
		},
	}, nil, adminUser))
	require.Nil(t, apiErr)
	require.NotNil(t, adminCreateResp)
	adminSandboxID := adminCreateResp.Body.SandboxID

	tests := []struct {
		name         string
		apiKeyHeader string
		sandboxID    string
		expectError  bool
		expectedCode int
		expectedMsg  string
	}{
		{
			name:         "owner can access own sandbox",
			apiKeyHeader: regularUser.Key,
			sandboxID:    sandboxID,
			expectError:  false,
		},
		{
			name:         "admin can access admin-owned sandbox",
			apiKeyHeader: InitKey,
			sandboxID:    adminSandboxID,
			expectError:  false,
		},
		{
			name:         "regular user cannot access admin-owned sandbox",
			apiKeyHeader: regularUser.Key,
			sandboxID:    adminSandboxID,
			expectError:  true,
			expectedCode: http.StatusNotFound,
			expectedMsg:  "Sandbox route not found, maybe it is crashed or killed: " + adminSandboxID,
		},
		{
			name:         "non-owner cannot access sandbox",
			apiKeyHeader: anotherUser.Key,
			sandboxID:    sandboxID,
			expectError:  true,
			expectedCode: http.StatusNotFound,
			expectedMsg:  "Sandbox route not found, maybe it is crashed or killed: " + sandboxID,
		},
		{
			name:         "admin cannot access other user's sandbox",
			apiKeyHeader: InitKey,
			sandboxID:    sandboxID,
			expectError:  true,
			expectedCode: http.StatusNotFound,
			expectedMsg:  "Sandbox route not found, maybe it is crashed or killed: " + sandboxID,
		},
		{
			name:         "sandbox not found",
			apiKeyHeader: InitKey,
			sandboxID:    "non-existent-sandbox",
			expectError:  true,
			expectedCode: http.StatusNotFound,
			expectedMsg:  "Sandbox route not found, maybe it is crashed or killed: non-existent-sandbox",
		},
		{
			name:         "no sandboxID in path - success",
			apiKeyHeader: regularUser.Key,
			sandboxID:    "",
			expectError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://localhost/test", nil)
			require.NoError(t, err)

			if tt.apiKeyHeader != "" {
				req.Header.Set(models.HeaderApiKey, tt.apiKeyHeader)
			}

			if tt.sandboxID != "" {
				req.SetPathValue("sandboxID", tt.sandboxID)
			}

			ctx := logs.NewContext()
			_, apiErr := controller.CheckApiKey(ctx, req)

			if tt.expectError {
				assert.NotNil(t, apiErr)
				if apiErr != nil {
					assert.Equal(t, tt.expectedCode, apiErr.Code)
					assert.Equal(t, tt.expectedMsg, apiErr.Message)
				}
			} else {
				assert.Nil(t, apiErr)
			}
		})
	}

	// Authentication disabled resolves the caller to AnonymousUser, whose ID is AdminKeyID,
	// so an AdminKeyID-owned sandbox passes on the plain owner comparison alone. This is why
	// dropping the former AnonymousUser.ID exemption cannot regress the auth-disabled path.
	// A dedicated Controller with keys=nil isolates this from the running server Setup started,
	// so the assertion neither races on nor mutates shared state.
	t.Run("auth disabled caller can access AdminKeyID-owned sandbox", func(t *testing.T) {
		anonController := &Controller{manager: controller.manager, mgrOpts: controller.mgrOpts}

		req, err := http.NewRequest(http.MethodGet, "http://localhost/test", nil)
		require.NoError(t, err)
		req.SetPathValue("sandboxID", adminSandboxID)

		_, apiErr := anonController.CheckApiKey(logs.NewContext(), req)
		assert.Nil(t, apiErr)
	})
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

	tests := []struct {
		name      string
		teamName  string
		expectErr bool
		wantCode  int
		wantMsg   string
	}{
		{name: "valid namespace passes", teamName: "team-a", expectErr: false},
		{name: "empty namespace rejected", expectErr: true, wantCode: http.StatusBadRequest, wantMsg: "must not be empty"},
		{name: "double-dash rejected even when namespace exists", teamName: "team--blue", expectErr: true, wantCode: http.StatusBadRequest, wantMsg: "must not contain"},
		{name: "double-dash at start", teamName: "--prefix", expectErr: true, wantCode: http.StatusBadRequest, wantMsg: "must not contain"},
		{name: "double-dash at end", teamName: "team--", expectErr: true, wantCode: http.StatusBadRequest, wantMsg: "must not contain"},
		{name: "triple dash contains the reserved separator", teamName: "a---b", expectErr: true, wantCode: http.StatusBadRequest, wantMsg: "must not contain"},
		{name: "missing namespace returns 400 too but for different reason", teamName: "no-such-ns", expectErr: true, wantCode: http.StatusBadRequest, wantMsg: "does not exist"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiErr := controller.validateTeamNamespace(t.Context(), tt.teamName)
			if !tt.expectErr {
				assert.Nil(t, apiErr)
				return
			}
			require.NotNil(t, apiErr)
			assert.Equal(t, tt.wantCode, apiErr.Code)
			assert.Contains(t, apiErr.Message, tt.wantMsg)
		})
	}

	t.Run("non-NotFound lookup error maps to 500", func(t *testing.T) {
		failing := interceptor.NewClient(fc.(ctrlclient.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
				if _, ok := obj.(*corev1.Namespace); ok {
					return apierrors.NewInternalError(errors.New("namespace lookup unavailable"))
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		controller.teamNamespaceReader = failing

		apiErr := controller.validateTeamNamespace(t.Context(), "team-a")
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusInternalServerError, apiErr.Code)
		assert.Contains(t, apiErr.Message, "Failed to validate")
	})
}

func TestCheckApiKey_CreateDoesNotValidateVolumeOwnership(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()
	for _, volume := range []struct {
		name     string
		owner    string
		prebound bool
	}{
		{name: "owned", owner: keys.AdminKeyID.String()},
		{name: "foreign", owner: uuid.NewString()},
		{name: "foreign-pending", owner: uuid.NewString(), prebound: true},
	} {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name: volume.name, Namespace: "sandbox-system",
				Annotations: map[string]string{v1alpha1.AnnotationOwner: volume.owner},
			},
			Spec:   corev1.PersistentVolumeClaimSpec{VolumeName: "pv-" + volume.name},
			Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
		}
		if volume.prebound {
			pvc.Spec.VolumeName = ""
			pvc.Status.Phase = corev1.ClaimPending
		}
		require.NoError(t, fc.Create(t.Context(), pvc))
		require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-" + volume.name},
			Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{
				Namespace: pvc.Namespace, Name: pvc.Name, UID: pvc.UID,
			}},
		}))
	}
	require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-standalone"}}))
	require.NoError(t, fc.Create(t.Context(), &v1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "volume-template", Namespace: "sandbox-system"}}))
	for _, path := range []string{"/sandboxes", "/v2/sandboxes", adapters.CustomPrefix + "/api/sandboxes", adapters.CustomPrefix + "/api/v2/sandboxes", "/sandboxes/"} {
		for _, tt := range []struct {
			name     string
			volumeID string
			denied   bool
		}{
			{name: "owned", volumeID: "pv-owned"},
			{name: "bare PV", volumeID: "pv-standalone", denied: true},
			{name: "missing volume", volumeID: "pv-missing", denied: true},
			{name: "foreign", volumeID: "pv-foreign", denied: true},
			{name: "foreign prebound", volumeID: "pv-foreign-pending", denied: true},
		} {
			t.Run(path+"/"+tt.name, func(t *testing.T) {
				request := models.NewSandboxRequest{
					TemplateID: "volume-template",
					Metadata: map[string]string{
						models.ExtensionKeySandboxName:                   "new-sandbox",
						models.ExtensionKeyClaimWithCSIMount_MountConfig: fmt.Sprintf(`[{"pvName":%q,"mountPath":"/data"}]`, tt.volumeID),
					},
				}
				req := NewRequest(t, nil, request, nil, adminTestUser())
				req.Method = http.MethodPost
				req.URL.Path = path
				req.Header.Set(models.HeaderApiKey, InitKey)
				ctx, apiErr := controller.CheckApiKey(req.Context(), req)
				require.Nil(t, apiErr)
				_, apiErr = controller.CreateSandbox(req.WithContext(ctx))
				require.NotNil(t, apiErr)
				if tt.denied {
					assert.Equal(t, http.StatusBadRequest, apiErr.Code)
					assert.Contains(t, apiErr.Message, fmt.Sprintf("volume %q not found", tt.volumeID))
				} else {
					assert.Equal(t, "sandbox-name and sandbox-generate-name are only supported for clone", apiErr.Message)
				}
			})
		}
	}
	t.Run("subtree route cannot skip CSI authorization", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: "volume-template",
			Metadata:   map[string]string{models.ExtensionKeyClaimWithCSIMount_MountConfig: `[{"pvName":"pv-foreign","mountPath":"/data"}]`},
		}, nil, adminTestUser())
		req.Method, req.URL.Path, req.Pattern = http.MethodPost, "/sandboxes/deeper", "POST /sandboxes/"
		req.Header.Set(models.HeaderApiKey, InitKey)
		ctx, apiErr := controller.CheckApiKey(req.Context(), req)
		require.Nil(t, apiErr)
		_, apiErr = controller.CreateSandbox(req.WithContext(ctx))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.Code)
	})
}

func TestCheckApiKey_VolumeOwnership(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	adminUser := &models.CreatedTeamAPIKey{
		ID:   keys.AdminKeyID,
		Key:  InitKey,
		Name: "admin",
		Team: models.AdminTeam(),
	}

	// Create a regular user in regular-team namespace
	ctx := logs.NewContext()
	regularUser, err := controller.keys.CreateKey(ctx, adminUser, keys.CreateKeyOptions{Name: "regular-user", TeamName: "regular-team"})
	require.NoError(t, err)
	require.NotNil(t, regularUser)

	// Create another user in another-team namespace for non-owner test
	anotherUser, err := controller.keys.CreateKey(ctx, adminUser, keys.CreateKeyOptions{Name: "another-user", TeamName: "another-team"})
	require.NoError(t, err)
	require.NotNil(t, anotherUser)

	// Create another key in the admin namespace to exercise the owner check instead of
	// returning NotFound during namespace-scoped volume lookup.
	otherAdminKey, err := controller.keys.CreateKey(ctx, adminUser, keys.CreateKeyOptions{Name: "other-admin-key"})
	require.NoError(t, err)
	require.NotNil(t, otherAdminKey)
	refreshKeyStorageForTest(t, controller)

	// Create namespaces for regular teams (admin uses sandbox-system as fallback)
	require.NoError(t, fc.Create(t.Context(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "regular-team"},
	}))
	require.NoError(t, fc.Create(t.Context(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "another-team"},
	}))

	// Create PVCs in each user's namespace. Ownership resolves through the PVC
	// volume-name index to the bound PVC's owner annotation; the volumeID in the
	// URL path is the PV name.

	// PVC owned by regular user in regular-team namespace
	pvcOwnedByRegular := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-regular-user",
			Namespace: "regular-team",
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: regularUser.ID.String(),
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName:       "pv-regular-vol",
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			StorageClassName: ptr.To("standard"),
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	require.NoError(t, fc.Create(t.Context(), pvcOwnedByRegular))

	// PVC owned by admin in sandbox-system namespace (admin's namespace fallback)
	pvcOwnedByAdmin := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pvc-admin-user",
			Namespace: "sandbox-system",
			Annotations: map[string]string{
				v1alpha1.AnnotationOwner: adminUser.ID.String(),
			},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName:       "pv-admin-vol",
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			StorageClassName: ptr.To("standard"),
		},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	require.NoError(t, fc.Create(t.Context(), pvcOwnedByAdmin))

	pvWithClaim := func(name, namespace, pvcName string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: corev1.PersistentVolumeSpec{
				ClaimRef: &corev1.ObjectReference{Namespace: namespace, Name: pvcName},
			},
		}
	}
	require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-unowned", Namespace: "sandbox-system"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-unowned"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}))
	for _, pv := range []*corev1.PersistentVolume{
		pvWithClaim("pv-unowned", "sandbox-system", "pvc-unowned"),
		pvWithClaim("pv-regular-vol", "regular-team", "pvc-regular-user"),
		pvWithClaim("pv-admin-vol", "sandbox-system", "pvc-admin-user"),
		{ObjectMeta: metav1.ObjectMeta{Name: "pv-unclaimed"}},
	} {
		require.NoError(t, fc.Create(t.Context(), pv))
	}

	tests := []struct {
		name         string
		apiKeyHeader string
		volumeID     string
		method       string
		expectError  bool
		expectedCode int
		expectedMsg  string
	}{
		{
			name:         "owner can access own volume",
			apiKeyHeader: regularUser.Key,
			volumeID:     "pv-regular-vol",
			expectError:  false,
		},
		{
			name:         "admin can access admin-owned volume",
			apiKeyHeader: InitKey,
			volumeID:     "pv-admin-vol",
			expectError:  false,
		},
		{
			name:         "non-owner admin-team key cannot access admin-owned volume",
			apiKeyHeader: otherAdminKey.Key,
			volumeID:     "pv-admin-vol",
			expectError:  true,
			expectedCode: http.StatusNotFound,
			expectedMsg:  "Volume not found: pv-admin-vol",
		},
		{
			name:         "non-owner cannot access volume in same namespace",
			apiKeyHeader: anotherUser.Key,
			volumeID:     "pv-regular-vol",
			expectError:  true,
			expectedCode: http.StatusNotFound,
			expectedMsg:  "Volume not found: pv-regular-vol",
		},
		{
			name:         "admin cannot access other user's volume in different namespace",
			apiKeyHeader: InitKey,
			volumeID:     "pv-regular-vol",
			expectError:  true,
			expectedCode: http.StatusNotFound,
			expectedMsg:  "Volume not found: pv-regular-vol",
		},
		{
			name:         "unclaimed PV is not a volume",
			apiKeyHeader: anotherUser.Key,
			volumeID:     "pv-unclaimed",
			expectError:  true,
			expectedCode: http.StatusNotFound,
			expectedMsg:  "Volume not found: pv-unclaimed",
		},
		{
			name:         "volume not found",
			apiKeyHeader: InitKey,
			volumeID:     "non-existent-volume",
			expectError:  true,
			expectedCode: http.StatusNotFound,
			expectedMsg:  "Volume not found: non-existent-volume",
		},
		{
			name: "unowned volume is readable", apiKeyHeader: InitKey, volumeID: "pv-unowned",
		},
		{
			name: "unowned volume can be deleted", apiKeyHeader: InitKey, volumeID: "pv-unowned", method: http.MethodDelete,
		},
		{
			name: "owned volume can be deleted", apiKeyHeader: InitKey, volumeID: "pv-admin-vol", method: http.MethodDelete,
		},
		{
			name: "foreign-owned volume cannot be deleted", apiKeyHeader: otherAdminKey.Key, volumeID: "pv-admin-vol", method: http.MethodDelete,
			expectError: true, expectedCode: http.StatusNotFound, expectedMsg: "Volume not found: pv-admin-vol",
		},
		{
			name:         "no volumeID in path - success",
			apiKeyHeader: regularUser.Key,
			volumeID:     "",
			expectError:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			method := tt.method
			if method == "" {
				method = http.MethodGet
			}
			req, err := http.NewRequest(method, "http://localhost/test", nil)
			require.NoError(t, err)

			if tt.apiKeyHeader != "" {
				req.Header.Set(models.HeaderApiKey, tt.apiKeyHeader)
			}

			if tt.volumeID != "" {
				req.SetPathValue("volumeID", tt.volumeID)
			}

			ctx := logs.NewContext()
			_, apiErr := controller.CheckApiKey(ctx, req)

			if tt.expectError {
				assert.NotNil(t, apiErr)
				if apiErr != nil {
					assert.Equal(t, tt.expectedCode, apiErr.Code)
					assert.Equal(t, tt.expectedMsg, apiErr.Message)
				}
			} else {
				assert.Nil(t, apiErr)
			}
		})
	}

	// Mirror of the sandbox-side auth-disabled case: AnonymousUser is AdminKeyID and
	// pv-admin-vol resolves through the volume-name index to the AdminKeyID-owned PVC, so
	// dropping the former AnonymousUser.ID exemption cannot regress the auth-disabled
	// volume path. A dedicated Controller with keys=nil isolates this from the running server.
	t.Run("auth disabled caller can access AdminKeyID-owned volume", func(t *testing.T) {
		anonController := &Controller{manager: controller.manager, mgrOpts: controller.mgrOpts}

		req, err := http.NewRequest(http.MethodGet, "http://localhost/test", nil)
		require.NoError(t, err)
		req.SetPathValue("volumeID", "pv-admin-vol")

		_, apiErr := anonController.CheckApiKey(logs.NewContext(), req)
		assert.Nil(t, apiErr)
	})
}
