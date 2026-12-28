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
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"k8s.io/klog/v2"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/servers/e2b/keys"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils/pagination"
)

const (
	// maxSecretRequestBytes bounds create and update bodies before decoding.
	maxSecretRequestBytes = 256 * 1024
	// secretPageLimit is both the default and the maximum page size.
	secretPageLimit         = 100
	includePlaceholderQuery = "includePlaceholder"
)

// secretTeam resolves the team that owns the caller's secrets. Keys without a
// team, admin keys and auth-disabled requests all belong to the admin team.
func secretTeam(ctx context.Context) string {
	return keys.TeamForKey(GetUserFromContext(ctx)).Name
}

// decodeSecretBody reads a bounded JSON body. Decoder errors can quote input
// characters, so the response carries a fixed reason instead of the error.
func decodeSecretBody(r *http.Request, dst any) *web.ApiError {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxSecretRequestBytes+1))
	if err != nil {
		return badRequest("failed to read request body")
	}
	if len(body) > maxSecretRequestBytes {
		return badRequest("request body exceeds the maximum of %d bytes", maxSecretRequestBytes)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return badRequest("invalid request body: expected a JSON object matching the secret schema")
	}
	return nil
}

// secretApiError maps secret domain errors. Backend failures expose only their
// fixed category; the underlying error never carries object content.
func secretApiError(ctx context.Context, err error, action string) *web.ApiError {
	switch managererrors.GetErrCode(err) {
	case managererrors.ErrorNotFound:
		return &web.ApiError{Code: http.StatusNotFound, Message: "Secret not found"}
	case managererrors.ErrorConflict:
		return &web.ApiError{Code: http.StatusConflict, Message: "A secret with this name already exists in this team"}
	case managererrors.ErrorQuotaExceeded:
		return &web.ApiError{Code: http.StatusForbidden, Message: "Secret limit reached: delete a secret before creating another"}
	case managererrors.ErrorInternal:
		var domainErr *managererrors.Error
		if errors.As(err, &domainErr) {
			return &web.ApiError{Code: http.StatusInternalServerError, Message: domainErr.Message}
		}
	}
	klog.FromContext(ctx).Error(err, "Unhandled secret storage error", "action", action)
	return &web.ApiError{Code: http.StatusInternalServerError, Message: "Secret storage backend failed"}
}

// convertSecret projects storage metadata to the API model. placeholder controls
// whether the reference is returned; the value is never available here.
func convertSecret(info *sandboxmanager.SecretInfo, placeholder bool) *models.Secret {
	secret := &models.Secret{
		SecretID:              info.ID,
		Name:                  info.Name,
		CurrentVersion:        info.CurrentVersion,
		Metadata:              info.Metadata,
		CreatedAt:             info.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:             info.UpdatedAt.UTC().Format(time.RFC3339),
		RandomizedPlaceholder: info.RandomizedPlaceholder != "",
	}
	// The mode is not a credential and is reported on its own, as in E2B. The
	// randomized placeholder is the credential itself, so it is disclosed only
	// with the reference.
	if placeholder {
		secret.Placeholder = models.SecretPlaceholderFor(info.Name, info.RandomizedPlaceholder)
	}
	return secret
}

// CreateSecret stores a new team secret.
func (sc *Controller) CreateSecret(r *http.Request) (web.ApiResponse[*models.Secret], *web.ApiError) {
	ctx := r.Context()
	team := secretTeam(ctx)

	var req models.NewSecret
	if apiErr := decodeSecretBody(r, &req); apiErr != nil {
		return web.ApiResponse[*models.Secret]{}, apiErr
	}
	name, err := models.CanonicalSecretName(req.Name)
	if err != nil {
		return web.ApiResponse[*models.Secret]{}, badRequest("Invalid secret name: %v", err)
	}
	if err := models.ValidateSecretValue(req.Value); err != nil {
		return web.ApiResponse[*models.Secret]{}, badRequest("Invalid secret value: %v", err)
	}
	if err := models.ValidateSecretMetadata(req.Metadata); err != nil {
		return web.ApiResponse[*models.Secret]{}, badRequest("Invalid secret metadata: %v", err)
	}
	randomized := ""
	if req.RandomizedPlaceholder != nil && *req.RandomizedPlaceholder {
		var err error
		if randomized, err = models.NewRandomizedPlaceholder(); err != nil {
			klog.FromContext(ctx).Error(err, "Failed to generate randomized placeholder", "team", team, "name", name)
			return web.ApiResponse[*models.Secret]{}, &web.ApiError{Code: http.StatusInternalServerError, Message: "Failed to generate randomized placeholder"}
		}
	}

	info, err := sc.manager.CreateSecret(ctx, sandboxmanager.CreateSecretOptions{
		Team:                  team,
		Name:                  name,
		Value:                 req.Value,
		Metadata:              req.Metadata,
		RandomizedPlaceholder: randomized,
	})
	if err != nil {
		return web.ApiResponse[*models.Secret]{}, secretApiError(ctx, err, "create")
	}
	return web.ApiResponse[*models.Secret]{Code: http.StatusCreated, Body: convertSecret(info, true)}, nil
}

// parseSecretQuery accepts only the allowed query parameters. Unlike
// parseTemplateQuery it never names an unsupported one: a caller may have put
// a placeholder in the parameter name, and the message reaches both the
// response and the error log of the web framework.
func parseSecretQuery(raw, kind string, allowed ...string) (url.Values, *web.ApiError) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return nil, badRequest("invalid %s query", kind)
	}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if !slices.Contains(allowed, name) {
			return nil, badRequest("unsupported query parameter")
		}
		if len(values[name]) != 1 {
			return nil, badRequest("query parameter must occur once")
		}
	}
	return values, nil
}

// parseSecretPage validates the list query string.
func parseSecretPage(raw string) (string, int, *web.ApiError) {
	values, apiErr := parseSecretQuery(raw, "secret list", limitQuery, nextTokenQuery)
	if apiErr != nil {
		return "", 0, apiErr
	}
	token := values.Get(nextTokenQuery)
	if token != "" && !pagination.ValidStableToken(token) {
		return "", 0, badRequest("invalid nextToken")
	}
	limit := secretPageLimit
	if values.Has(limitQuery) {
		parsed, err := strconv.Atoi(values.Get(limitQuery))
		if err != nil || parsed < 1 || parsed > secretPageLimit {
			return "", 0, badRequest("limit must be between 1 and %d", secretPageLimit)
		}
		limit = parsed
	}
	return token, limit, nil
}

// ListSecrets returns the team's secrets ordered by creation time, then ID.
func (sc *Controller) ListSecrets(r *http.Request) (web.ApiResponse[[]*models.Secret], *web.ApiError) {
	ctx := r.Context()
	team := secretTeam(ctx)
	token, limit, apiErr := parseSecretPage(r.URL.RawQuery)
	if apiErr != nil {
		return web.ApiResponse[[]*models.Secret]{}, apiErr
	}

	infos, err := sc.manager.ListSecrets(ctx, team)
	if err != nil {
		return web.ApiResponse[[]*models.Secret]{}, secretApiError(ctx, err, "list")
	}
	secrets := make([]*models.Secret, 0, len(infos))
	for _, info := range infos {
		secrets = append(secrets, convertSecret(info, true))
	}
	paginator := pagination.Paginator[*models.Secret]{
		Limit:        limit,
		NextToken:    token,
		GetKey:       func(s *models.Secret) string { return s.CreatedAt },
		GetUniqueKey: func(s *models.Secret) string { return s.SecretID },
		Filter:       func(*models.Secret) bool { return true },
	}
	body, next := paginator.Apply(secrets)
	if body == nil {
		body = []*models.Secret{}
	}
	response := web.ApiResponse[[]*models.Secret]{Code: http.StatusOK, Body: body}
	if next != "" {
		response.Headers = map[string]string{"X-Next-Token": next}
	}
	return response, nil
}

// GetSecret returns one secret. includePlaceholder=false omits the reference;
// the randomized mode is still reported.
func (sc *Controller) GetSecret(r *http.Request) (web.ApiResponse[*models.Secret], *web.ApiError) {
	ctx := r.Context()
	team := secretTeam(ctx)
	values, apiErr := parseSecretQuery(r.URL.RawQuery, "secret get", includePlaceholderQuery)
	if apiErr != nil {
		return web.ApiResponse[*models.Secret]{}, apiErr
	}
	// Only an absent parameter selects the default; an empty value is invalid.
	include := true
	if values.Has(includePlaceholderQuery) {
		switch values.Get(includePlaceholderQuery) {
		case agentsv1alpha1.True:
		case agentsv1alpha1.False:
			include = false
		default:
			return web.ApiResponse[*models.Secret]{}, badRequest("includePlaceholder must be true or false")
		}
	}

	secretID := r.PathValue("secretID")
	info, err := sc.manager.GetSecret(ctx, team, secretID)
	if err != nil {
		return web.ApiResponse[*models.Secret]{}, secretApiError(ctx, err, "get")
	}
	return web.ApiResponse[*models.Secret]{Code: http.StatusOK, Body: convertSecret(info, include)}, nil
}

// UpdateSecret replaces the value and/or metadata of a secret.
func (sc *Controller) UpdateSecret(r *http.Request) (web.ApiResponse[*models.Secret], *web.ApiError) {
	ctx := r.Context()
	team := secretTeam(ctx)

	var req models.SecretUpdate
	if apiErr := decodeSecretBody(r, &req); apiErr != nil {
		return web.ApiResponse[*models.Secret]{}, apiErr
	}
	if req.Value == nil && req.Metadata == nil {
		return web.ApiResponse[*models.Secret]{}, badRequest("value or metadata is required")
	}
	if req.Value != nil {
		if err := models.ValidateSecretValue(*req.Value); err != nil {
			return web.ApiResponse[*models.Secret]{}, badRequest("Invalid secret value: %v", err)
		}
	}
	if err := models.ValidateSecretMetadata(req.Metadata); err != nil {
		return web.ApiResponse[*models.Secret]{}, badRequest("Invalid secret metadata: %v", err)
	}

	secretID := r.PathValue("secretID")
	info, err := sc.manager.UpdateSecret(ctx, sandboxmanager.UpdateSecretOptions{
		Team:     team,
		SecretID: secretID,
		Value:    req.Value,
		Metadata: req.Metadata,
	})
	if err != nil {
		return web.ApiResponse[*models.Secret]{}, secretApiError(ctx, err, "update")
	}
	// Updates never return the placeholder; the mode is still reported.
	return web.ApiResponse[*models.Secret]{Code: http.StatusOK, Body: convertSecret(info, false)}, nil
}

// DeleteSecret removes a secret.
func (sc *Controller) DeleteSecret(r *http.Request) (web.ApiResponse[struct{}], *web.ApiError) {
	ctx := r.Context()
	team := secretTeam(ctx)
	secretID := r.PathValue("secretID")
	if err := sc.manager.DeleteSecret(ctx, team, secretID); err != nil {
		return web.ApiResponse[struct{}]{}, secretApiError(ctx, err, "delete")
	}
	return web.ApiResponse[struct{}]{Code: http.StatusNoContent}, nil
}
