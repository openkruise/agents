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

package agentidentity

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"k8s.io/klog/v2"

	"github.com/openkruise/agents/pkg/agentidentity/credential"
	"github.com/openkruise/agents/pkg/identity/authzcode"
	"github.com/openkruise/agents/pkg/identity/delegation"
	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/jwtissuer"
)

const (
	githubCallbackIssuer = "https://github.com/login/oauth"
	maxGitHubCodeSize    = 1024
	maxCompletionSize    = 6144
)

var errInvalidCallbackQuery = errors.New("invalid OAuth callback query")

type githubCompletion struct {
	Code      string    `json:"code"`
	Version   string    `json:"version"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (s *resourceService) completionContext(principalID, digest string) []string {
	return []string{"github-authorization-completion-v1", s.publicURL, s.completionURL, principalID, digest}
}

func (s *resourceService) githubCallback(w http.ResponseWriter, r *http.Request) {
	setRequestID(w)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		browserResult(w, http.StatusMethodNotAllowed)
		return
	}
	query, err := browserQuery(r, "code", "state", "error", "error_description", "iss")
	if err != nil || !validCallbackQuery(query) || (query.Has("iss") && query.Get("iss") != githubCallbackIssuer) || query.Has("error") {
		browserResult(w, http.StatusBadRequest)
		return
	}
	digest := string(authzcode.State(query.Get("state")).Digest())
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	pending, err := s.pendingGitHubCallback(ctx, digest)
	if err != nil {
		browserResult(w, http.StatusBadRequest)
		return
	}
	if _, err := s.sessionAccess(ctx, pending); err != nil {
		browserResult(w, http.StatusForbidden)
		return
	}
	now := time.Now()
	if pending.Expired(now) {
		browserResult(w, http.StatusBadRequest)
		return
	}
	expires := now.Add(time.Minute)
	if pending.ExpiresAt.Before(expires) {
		expires = pending.ExpiresAt
	}
	payload, err := json.Marshal(githubCompletion{Code: query.Get("code"), Version: pending.Version, ExpiresAt: expires})
	if err != nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	sealed, err := s.completionKeys.Seal(payload, s.completionContext(pending.PrincipalID, digest)...)
	if err != nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	completion := base64.RawURLEncoding.EncodeToString(sealed)
	if len(completion) > maxCompletionSize {
		browserResult(w, http.StatusBadRequest)
		return
	}
	// The destination is validated at startup, never supplied by the caller.
	params := url.Values{"state": {query.Get("state")}, "completion": {completion}}
	w.Header().Set("Location", s.completionURL+"?"+params.Encode())
	w.WriteHeader(http.StatusSeeOther)
}

func (s *resourceService) pendingGitHubCallback(ctx context.Context, digest string) (*delegation.Session, error) {
	if s.completionURL == "" || s.completionKeys == nil {
		return nil, errAuthorizationCompletionNotConfigured
	}
	key, err := s.sessions.ResolveStateDigest(ctx, digest)
	if err != nil || key.Slot == "" {
		return nil, delegation.ErrNotPending
	}
	pending, err := s.sessions.Get(ctx, key)
	if err != nil || pending.Status != delegation.StatusPending || pending.Expired(time.Now()) ||
		pending.PrincipalID == "" || pending.CompletionURL != s.completionURL {
		return nil, delegation.ErrNotPending
	}
	return pending, nil
}

func (s *resourceService) completeAuthorization(w http.ResponseWriter, r *http.Request) {
	id := setRequestID(w)
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	raw, err := requestBearerToken(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "missing or malformed bearer token")
		return
	}
	principal, err := s.issuer.VerifyPrincipalToken(raw)
	if err != nil || !time.Now().Before(principal.ExpiresAt) {
		writeError(w, http.StatusUnauthorized, "invalid or expired principal token")
		return
	}
	var req identityapi.CompleteResourceOAuth2AuthorizationRequest
	if err := decodeJSONRequest(w, r, 8<<10, map[string]any{"state": &req.State, "completion": &req.Completion}); err != nil ||
		!validOAuthState(string(req.State)) || req.Completion == "" || len(req.Completion) > maxCompletionSize || s.completionKeys == nil {
		writeError(w, http.StatusBadRequest, "invalid authorization completion")
		return
	}
	digest := string(authzcode.State(req.State).Digest())
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(string(req.Completion))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid authorization completion")
		return
	}
	payload, err := s.completionKeys.Open(sealed, s.completionContext(principal.ID, digest)...)
	var completion githubCompletion
	if err != nil || json.Unmarshal(payload, &completion) != nil || completion.Code == "" || len(completion.Code) > maxGitHubCodeSize ||
		completion.Version == "" || !time.Now().Before(completion.ExpiresAt) {
		writeError(w, http.StatusBadRequest, "invalid authorization completion")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	pending, err := s.pendingGitHubCallback(ctx, digest)
	if err != nil || pending.Version != completion.Version || pending.PrincipalID != principal.ID ||
		pending.UserIssuer != principal.UserIssuer || pending.UserSubject != principal.UserSubject ||
		pending.Key.Namespace != principal.Agent.Namespace || pending.AgentIdentity != principal.Agent.AgentIdentityName || pending.SandboxUID != principal.Agent.SandboxUID {
		writeError(w, http.StatusBadRequest, "invalid authorization completion")
		return
	}
	access, err := s.sessionAccess(ctx, pending)
	if err != nil {
		writeResourceError(w, err)
		return
	}
	now := time.Now()
	if !now.Before(completion.ExpiresAt) || !now.Before(principal.ExpiresAt) {
		writeError(w, http.StatusBadRequest, "invalid authorization completion")
		return
	}
	claimed, err := s.sessions.BeginCompletionExchange(ctx, pending.Key, pending.Version, s.completionURL, now)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid authorization completion")
		return
	}
	outcome := delegation.StatusFailed
	defer func() { s.finishAuthorization(r.Context(), id, claimed, outcome) }()
	if stage, err := s.completeGitHub(ctx, claimed, access, completion.Code); err != nil {
		klog.InfoS("GitHub authorization failed", "requestID", id, "stage", stage, "reason", githubAuthorizationFailureReason(err))
		writeError(w, http.StatusServiceUnavailable, "GitHub authorization could not be completed")
		return
	}
	outcome = delegation.StatusCompleted
	writeJSONResponse(w, http.StatusOK, identityapi.CompleteResourceOAuth2AuthorizationResponse{RequestID: id})
}

func (s *resourceService) completeGitHub(ctx context.Context, session *delegation.Session, access resourceAccess, code string) (string, error) {
	key := delegation.DelegationKey{
		Namespace: session.Key.Namespace, AgentIdentity: session.AgentIdentity, CredentialProvider: session.CredentialProvider,
		UserIssuer: session.UserIssuer, UserSubject: session.UserSubject,
	}
	previous, err := s.delegations.Get(ctx, key)
	if err != nil && !errors.Is(err, delegation.ErrNotFound) {
		return "read_delegation", err
	}
	if session.Expired(time.Now()) {
		return "exchange_code", delegation.ErrExpired
	}
	token, err := access.provider.ExchangeGitHubCode(ctx, s.github, code, authzcode.Verifier(session.Verifier))
	if err != nil {
		return "exchange_code", err
	}
	probe, err := s.probeGitHub(ctx, token.AccessToken)
	if err != nil {
		return "probe_github_user", err
	}
	if !scopesFit(session.Scopes, probe.scopes) || !tokenScopesFit(token, session.Scopes) {
		return "check_scopes", credential.ErrScopeNotAllowed
	}
	if _, err := s.sessionAccess(ctx, session); err != nil {
		return "recheck_access", err
	}
	if session.Expired(time.Now()) {
		return "write_delegation", delegation.ErrExpired
	}
	record := &delegation.Delegation{
		Key: key, AgentIdentityUID: session.AgentIdentityUID, ProviderUID: session.ProviderUID, ProviderConfig: session.ProviderConfig,
		AccessToken: token.AccessToken, RefreshToken: token.RefreshToken, AccessTokenExpiresAt: token.Expiry, TokenType: token.Type(),
		ExternalAccountID: probe.account, Scopes: probe.scopes, State: delegation.DelegationActive, UpdatedAt: time.Now(),
	}
	if previous != nil {
		record.Version = previous.Version
	}
	// A concurrent authorization or refresh wins. Never redeem the code again
	// or overwrite a credential based on a version read after the exchange.
	if err := s.delegations.Put(ctx, record); err != nil {
		return "write_delegation", err
	}
	return "", nil
}

func githubAuthorizationFailureReason(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, delegation.ErrExpired):
		return "session_expired"
	case errors.Is(err, delegation.ErrConflict):
		return "storage_conflict"
	case errors.Is(err, credential.ErrScopeNotAllowed):
		return "scope_not_allowed"
	case errors.Is(err, credential.ErrGitHubUnavailable):
		return "github_unavailable"
	default:
		return "operation_failed"
	}
}

func tokenScopesFit(token *oauth2.Token, requested []string) bool {
	raw := token.Extra("scope")
	if raw == nil || raw == "" {
		return true // /user is the source of truth when the token response omits scope.
	}
	value, ok := raw.(string)
	return ok && scopesFit(requested, strings.Fields(strings.ReplaceAll(value, ",", " ")))
}

func (s *resourceService) sessionAccess(ctx context.Context, session *delegation.Session) (resourceAccess, error) {
	access, err := s.access(ctx, jwtissuer.AgentBinding{
		Namespace: session.Key.Namespace, SandboxUID: session.SandboxUID, AgentIdentityName: session.AgentIdentity,
	}, session.UserIssuer, session.CredentialProvider, session.Scopes)
	if err != nil {
		return access, err
	}
	if access.identityUID != session.AgentIdentityUID || access.providerUID != session.ProviderUID || access.config != session.ProviderConfig ||
		access.callback != session.RedirectURI || access.sandboxName != session.SandboxName || !slices.Equal(access.scopes, session.Scopes) {
		return access, errResourceDenied
	}
	return access, nil
}

func (s *resourceService) finishAuthorization(ctx context.Context, requestID string, session *delegation.Session, outcome delegation.SessionStatus) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	for {
		err := s.sessions.Finish(ctx, session, outcome)
		if !errors.Is(err, delegation.ErrConflict) {
			klog.InfoS("GitHub authorization ended", "requestID", requestID, "result", outcome, "cleaned", err == nil)
			return
		}
		select {
		case <-ctx.Done():
			klog.InfoS("GitHub authorization ended", "requestID", requestID, "result", outcome, "cleaned", false)
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func browserResult(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write([]byte("Authorization could not be completed. Return to the application.")); err != nil {
		klog.V(4).InfoS("Browser response could not be written", "requestID", w.Header().Get("X-Request-ID"))
	}
}

func browserQuery(r *http.Request, allowed ...string) (url.Values, error) {
	if len(r.URL.RawQuery) > 8<<10 {
		return nil, errInvalidCallbackQuery
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, errInvalidCallbackQuery
	}
	for key, values := range query {
		if !slices.Contains(allowed, key) || len(values) != 1 || values[0] == "" {
			return nil, errInvalidCallbackQuery
		}
	}
	return query, nil
}

func validOAuthState(value string) bool {
	if len(value) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(decoded) == 32
}

func validCallbackQuery(query url.Values) bool {
	return validOAuthState(query.Get("state")) && (query.Has("code") != query.Has("error")) &&
		len(query.Get("code")) <= maxGitHubCodeSize && (!query.Has("error_description") || query.Has("error"))
}
