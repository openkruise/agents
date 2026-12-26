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
	"fmt"
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/servers/e2b/adapters"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils/logs"
)

func (sc *Controller) registerRoutes() {
	// GET /kruise/api/health stays on the business listener. The sandbox-gateway
	// forwards /kruise/api/* there, including when GET /health is served only
	// from a dedicated metrics listener.
	sc.mux.HandleFunc("GET "+adapters.CustomPrefix+"/api/health", healthHandler)

	// Sandbox management endpoints.
	// e2b SDK 2.51.0 creates through POST /v2/sandboxes. The v1 handler already
	// applies the API default timeout when the field is omitted and ignores secure.
	registerE2BRoute(sc, http.MethodPost, "/sandboxes", sc.CreateSandbox, traceOperation(traceOpCreate), sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodPost, "/v2/sandboxes", sc.CreateSandbox, traceOperation(traceOpCreate), sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/v2/sandboxes", sc.ListSandboxes, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/sandboxes/{sandboxID}", sc.DescribeSandbox, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodDelete, "/sandboxes/{sandboxID}", sc.DeleteSandbox, traceOperation(traceOpKill), sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodPut, "/sandboxes/{sandboxID}/network", sc.UpdateSandboxNetwork, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodPost, "/sandboxes/{sandboxID}/pause", sc.PauseSandbox, traceOperation(traceOpPause), sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodPost, "/sandboxes/{sandboxID}/resume", sc.ResumeSandbox, traceOperation(traceOpResume), sc.CheckBusinessReady, sc.CheckApiKey)
	// e2b SDK 2.51.0 connects through POST /v2/sandboxes/{sandboxID}/connect.
	// ConnectSandboxV2 accepts an omitted body and applies the 300-second default.
	registerE2BRoute(sc, http.MethodPost, "/sandboxes/{sandboxID}/connect", sc.ConnectSandbox, traceOperation(traceOpResume), sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodPost, "/v2/sandboxes/{sandboxID}/connect", sc.ConnectSandboxV2, traceOperation(traceOpResume), sc.CheckBusinessReady, sc.CheckApiKey)
	web.RegisterRoute(sc.handleBusiness, http.MethodPost, adapters.CustomPrefix+"/api/sandboxes/{sandboxID}/traffic-access-token", sc.RefreshTrafficAccessToken, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodPost, "/sandboxes/{sandboxID}/timeout", sc.SetSandboxTimeout, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodPost, "/sandboxes/{sandboxID}/snapshots", sc.CreateSnapshot, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/snapshots", sc.ListSnapshots, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodPost, "/v3/templates", sc.ReserveTemplate, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodPost, "/v2/templates/{templateID}/builds/{buildID}", sc.SubmitTemplate, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/templates/{templateID}/builds/{buildID}/status", sc.GetTemplateBuildStatus, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/templates/{templateID}/files/{hash}", sc.GetTemplateFileUpload, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/templates", sc.ListTemplates, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/v2/templates", sc.ListTemplatesV2, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/v2/templates/{templateID}", sc.GetTemplateV2, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/templates/{templateID}", sc.GetTemplate, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodDelete, "/templates/{templateID}", sc.DeleteTemplate, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/templates/aliases/{alias}", sc.GetTemplateAlias, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodPost, "/templates/tags", sc.AssignTemplateTags, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodDelete, "/templates/tags", sc.RemoveTemplateTags, sc.CheckBusinessReady, sc.CheckApiKey)
	// /templates/{templateID}/tags and /builds cannot be registered beside
	// /templates/aliases/{alias}: the ServeMux patterns tie on specificity.
	// The alias route stays specific and GetTemplateCollection dispatches every
	// other three-segment qualifier, including "tags" and "builds".
	registerE2BRoute(sc, http.MethodGet, "/templates/{templateID}/{qualifier}", sc.GetTemplateCollection, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/templates/{templateID}/tags/groups", sc.ListTemplateTagGroups, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/templates/{templateID}/tags/count", sc.CountTemplateTags, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/templates/{templateID}/tags/exists", sc.TemplateTagExists, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/templates/{templateID}/tags/{tag}/assignments", sc.ListTemplateTagAssignments, sc.CheckBusinessReady, sc.CheckApiKey)
	registerE2BRoute(sc, http.MethodGet, "/browser/{sandboxID}/json/version", sc.BrowserUse, sc.CheckBusinessReady, sc.CheckApiKey)

	// Volume management endpoints, opt-in via --e2b-enable-volume-api.
	if sc.enableVolumeAPI {
		registerE2BRoute(sc, http.MethodPost, "/volumes", sc.CreateVolume, sc.CheckBusinessReady, sc.CheckApiKey)
		registerE2BRoute(sc, http.MethodGet, "/volumes", sc.ListVolumes, sc.CheckBusinessReady, sc.CheckApiKey)
		registerE2BRoute(sc, http.MethodGet, "/volumes/{volumeID}", sc.GetVolume, sc.CheckBusinessReady, sc.CheckApiKey)
		registerE2BRoute(sc, http.MethodDelete, "/volumes/{volumeID}", sc.DeleteVolume, sc.CheckBusinessReady, sc.CheckApiKey)
	}

	// API Keys management endpoints
	if sc.keyCfg != nil {
		registerE2BRoute(sc, http.MethodGet, "/teams", sc.ListTeams, sc.CheckBusinessReady, sc.CheckApiKey)
		registerE2BRoute(sc, http.MethodGet, "/api-keys/compatible", sc.GetCompatibleAPIKey, sc.CheckBusinessReady, sc.CheckApiKey)
		registerE2BRoute(sc, http.MethodGet, "/api-keys", sc.ListAPIKeys, sc.CheckBusinessReady, sc.CheckApiKey)
		registerE2BRoute(sc, http.MethodPost, "/api-keys", sc.CreateAPIKey, sc.CheckBusinessReady, sc.CheckApiKey, sc.CheckCreateAPIKeyPermission)
		registerE2BRoute(sc, http.MethodDelete, "/api-keys/{apiKeyID}", sc.DeleteAPIKey, sc.CheckBusinessReady, sc.CheckApiKey, sc.CheckDeleteAPIKeyPermission)
	}
}

func (sc *Controller) handleBusiness(pattern string, handler http.Handler) {
	sc.mux.Handle(pattern, sc.activity.wrap(handler))
}

func registerE2BRoute[T any](sc *Controller, method, path string, handler web.Handler[T], middlewares ...web.MiddleWare) {
	// Native E2B API
	web.RegisterRoute(sc.handleBusiness, method, path, handler, middlewares...)
	// Customized E2B API
	web.RegisterRoute(sc.handleBusiness, method, adapters.CustomPrefix+"/api"+path, handler, middlewares...)
}

// CheckBusinessReady rejects requests before authentication, including in auth-disabled mode.
// While waiting for the config Secret, any HTTP error satisfies the contract if
// the request does not reach business handling. Earlier validation may return 400.
func (sc *Controller) CheckBusinessReady(ctx context.Context, _ *http.Request) (context.Context, *web.ApiError) {
	if !sc.businessReady() {
		klog.FromContext(ctx).Info("Control API request rejected while business admission is closed", "status", http.StatusServiceUnavailable)
		return ctx, &web.ApiError{Code: http.StatusServiceUnavailable, Message: "service initialization incomplete"}
	}
	return ctx, nil
}

func healthHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, err := fmt.Fprintf(w, "OK")
	if err != nil {
		klog.ErrorS(err, "Failed to write health check response")
	}
}

func registerObservabilityRoutes(mux *http.ServeMux) {
	// Prometheus metrics endpoint for exporting metrics.
	// GET /health shares this listener: a dedicated metrics port serves it
	// there, and a shared port keeps it on the business listener with /metrics.
	mux.Handle("GET /metrics", promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /health", healthHandler)
}

// User-facing trace operation verbs recorded in baggage and surfaced as the
// "traceOperation" field in cross-component logs. Users think in terms of
// create/pause/resume/kill regardless of which HTTP route triggered the
// operation. The verb is bound once per HTTP request at the entry point, so
// internal sub-operations (e.g. anything a delete does under the hood) always
// inherit the entry verb.
const (
	traceOpCreate = "create"
	traceOpPause  = "pause"
	traceOpResume = "resume"
	traceOpKill   = "kill"
)

// traceOperation returns a middleware that overrides the trace operation
// recorded in baggage with a short user-facing verb (e.g. "create", "kill")
// instead of the default "METHOD /route" pattern set by the web framework.
// The verb propagates to the controller via the trace-baggage CR annotation
// and surfaces as the "traceOperation" field in cross-component logs.
func traceOperation(operation string) web.MiddleWare {
	return func(ctx context.Context, _ *http.Request) (context.Context, *web.ApiError) {
		return tracing.WithTraceOperation(ctx, operation), nil
	}
}

// AnonymousUser owns resources created while authentication is disabled. Reusing AdminKeyID
// lets the canonical admin key access those resources after authentication is enabled.
var AnonymousUser = &models.CreatedTeamAPIKey{
	ID:   keys.AdminKeyID,
	Name: "auth-disabled",
	Team: models.AdminTeam(),
}

// CheckApiKey implements common ApiKey validation
func (sc *Controller) CheckApiKey(ctx context.Context, r *http.Request) (context.Context, *web.ApiError) {
	logger := klog.FromContext(ctx)
	middleWareLog := logger.WithValues("middleware", "CheckApiKey")
	apiKey := r.Header.Get(models.HeaderApiKey)
	var user *models.CreatedTeamAPIKey
	var ok bool
	if sc.keys == nil {
		user = AnonymousUser
	} else {
		// There's no such an existing key that can be decoded in the world,
		// so it's unnecessary to fallback to the original api-key. Check raw api-key only.
		rawAPIKey := keys.ToStoredRawAPIKey(apiKey)
		if rawAPIKey != "" {
			user, ok = sc.keys.LoadByKey(ctx, rawAPIKey)
		}
		if !ok {
			middleWareLog.V(logs.DebugLogLevel).Info("failed to load key by API-KEY")
			return ctx, &web.ApiError{
				Code:    http.StatusUnauthorized,
				Message: "Invalid API Key",
			}
		}
	}
	if sandboxID := r.PathValue("sandboxID"); sandboxID != "" {
		middleWareLog = middleWareLog.WithValues("sandboxID", sandboxID)
		owner, ok := sc.manager.GetOwnerOfSandbox(sandboxID)
		if !ok {
			middleWareLog.V(logs.DebugLogLevel).Info("failed to get owner of sandbox")
			return ctx, &web.ApiError{
				Code:    http.StatusNotFound,
				Message: fmt.Sprintf("Sandbox route not found, maybe it is crashed or killed: %s", sandboxID),
			}
		}
		// An ownership mismatch returns the same not-found response as a missing route so
		// authenticated callers cannot probe which sandbox IDs exist. That makes this log
		// the only signal separating a denial from a genuine miss.
		if owner != user.ID.String() {
			middleWareLog.Info("sandbox owner mismatch", "owner", owner, "user", user.ID.String())
			return ctx, &web.ApiError{
				Code:    http.StatusNotFound,
				Message: fmt.Sprintf("Sandbox route not found, maybe it is crashed or killed: %s", sandboxID),
			}
		}
	}
	if volumeID := r.PathValue("volumeID"); volumeID != "" {
		middleWareLog = middleWareLog.WithValues("volumeID", volumeID)
		namespace := sc.getNamespaceOfUser(user)
		if namespace == "" {
			namespace = sc.mgrOpts.SystemNamespace
		}
		// GetVolume enforces the ownership rule: a missing volume yields an
		// ErrorNotFound, and a foreign-owned volume yields a nil result with
		// the denial logged by Infra. Both map to the same not-found response
		// so authenticated callers cannot probe which volume IDs exist.
		volume, err := sc.manager.GetVolume(ctx, namespace, volumeID, user.ID.String())
		if err != nil || volume == nil {
			if err != nil && managererrors.GetErrCode(err) != managererrors.ErrorNotFound {
				middleWareLog.Error(err, "failed to get volume")
			} else if err == nil {
				middleWareLog.V(logs.DebugLogLevel).Info("volume not accessible")
			}
			return ctx, &web.ApiError{
				Code:    http.StatusNotFound,
				Message: fmt.Sprintf("Volume not found: %s", volumeID),
			}
		}
	}
	ctx = klog.NewContext(ctx, logger.WithValues("user", user.Name))
	ctx = context.WithValue(ctx, userContextKey, user)
	return ctx, nil
}

// contextKey is an unexported type for context keys defined in this package,
// so they cannot collide with keys set by other packages on the same request.
type contextKey string

const (
	userContextKey             contextKey = "user"
	newAPIKeyRequestContextKey contextKey = "newAPIKeyRequest"
	targetAPIKeyContextKey     contextKey = "targetAPIKey"
)

func (sc *Controller) CheckCreateAPIKeyPermission(ctx context.Context, r *http.Request) (context.Context, *web.ApiError) {
	log := klog.FromContext(ctx).WithValues("middleware", "CheckCreateAPIKeyPermission").V(logs.DebugLogLevel)
	user := GetUserFromContext(ctx)
	if user == nil {
		log.Info("failed to get user from context")
		return ctx, &web.ApiError{
			Code:    http.StatusUnauthorized,
			Message: "User not found",
		}
	}

	// Parse caller team and target team
	var request models.NewTeamAPIKey
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return ctx, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		}
	}
	if apiErr := validateCreateAPIKeyRequest(&request); apiErr != nil {
		return ctx, apiErr
	}

	callerTeam := keys.TeamForKey(user)
	targetTeamName := request.TeamName
	if targetTeamName == "" {
		targetTeamName = callerTeam.Name
	}
	if targetTeamName == "" {
		return ctx, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: "teamName is required",
		}
	}

	// Only admin can create API key for other team
	isAdmin := callerTeam.Name == models.AdminTeamName
	if request.QuotaSpec != nil && !isAdmin {
		return ctx, &web.ApiError{
			Code:    http.StatusForbidden,
			Message: "only admin can set api-key quota",
		}
	}
	if !isAdmin && targetTeamName != callerTeam.Name {
		return ctx, &web.ApiError{
			Code:    http.StatusForbidden,
			Message: "You are not allowed to create an API key for another team",
		}
	}

	// Namespace-scoped teams must still have a namespace; admin is cluster-scoped.
	if targetTeamName != models.AdminTeamName {
		if apiErr := sc.validateTeamNamespace(ctx, targetTeamName); apiErr != nil {
			return ctx, apiErr
		}
	}

	request.TeamName = targetTeamName
	ctx = context.WithValue(ctx, newAPIKeyRequestContextKey, &request)
	return ctx, nil
}

func (sc *Controller) CheckDeleteAPIKeyPermission(ctx context.Context, r *http.Request) (context.Context, *web.ApiError) {
	logger := klog.FromContext(ctx)
	middleWareLog := logger.WithValues("middleware", "CheckDeleteAPIKeyPermission").V(logs.DebugLogLevel)
	user := GetUserFromContext(ctx)
	if user == nil {
		middleWareLog.Info("failed to get user from context")
		return ctx, &web.ApiError{
			Code:    http.StatusUnauthorized,
			Message: "User not found",
		}
	}
	apiKeyID := r.PathValue("apiKeyID")
	key, ok := sc.keys.LoadByID(ctx, apiKeyID)
	if !ok {
		return ctx, &web.ApiError{
			Code:    http.StatusNotFound,
			Message: "API key not found",
		}
	}

	userTeam := keys.TeamForKey(user)
	targetTeam := keys.TeamForKey(key)
	if userTeam.Name != targetTeam.Name && userTeam.Name != models.AdminTeamName {
		return ctx, &web.ApiError{
			Code:    http.StatusForbidden,
			Message: "You are not allowed to delete this API key",
		}
	}
	return context.WithValue(ctx, targetAPIKeyContextKey, key), nil
}

func (sc *Controller) validateTeamNamespace(ctx context.Context, teamName string) *web.ApiError {
	if teamName == "" {
		return &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: "namespace must not be empty",
		}
	}
	if strings.Contains(teamName, sandboxid.LegacySeparator) {
		return &web.ApiError{
			Code: http.StatusBadRequest,
			Message: fmt.Sprintf(
				"namespace %q must not contain %q: this sequence is reserved as the sandbox ID separator",
				teamName,
				sandboxid.LegacySeparator,
			),
		}
	}
	namespace := &corev1.Namespace{}
	if err := sc.teamNamespaceReader.Get(ctx, client.ObjectKey{Name: teamName}, namespace); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
			return &web.ApiError{
				Code:    http.StatusBadRequest,
				Message: fmt.Sprintf("Kubernetes namespace %q does not exist", teamName),
			}
		}
		return &web.ApiError{
			Code:    http.StatusInternalServerError,
			Message: fmt.Sprintf("Failed to validate Kubernetes namespace %q: %v", teamName, err),
		}
	}

	return nil
}

func GetUserFromContext(ctx context.Context) *models.CreatedTeamAPIKey {
	value := ctx.Value(userContextKey)
	user, ok := value.(*models.CreatedTeamAPIKey)
	if !ok {
		return nil
	}
	return user
}

func GetNewAPIKeyRequestFromContext(ctx context.Context) (*models.NewTeamAPIKey, bool) {
	value := ctx.Value(newAPIKeyRequestContextKey)
	request, ok := value.(*models.NewTeamAPIKey)
	return request, ok
}

func GetTargetAPIKeyFromContext(ctx context.Context) *models.CreatedTeamAPIKey {
	value := ctx.Value(targetAPIKeyContextKey)
	apiKey, ok := value.(*models.CreatedTeamAPIKey)
	if !ok {
		return nil
	}
	return apiKey
}
