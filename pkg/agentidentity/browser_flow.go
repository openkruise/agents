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
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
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
	"github.com/openkruise/agents/pkg/identity/jwtissuer"
)

const (
	loginCookiePrefix    = "__Host-kruise-oidc-"
	githubCookiePrefix   = "__Host-kruise-github-"
	githubCallbackIssuer = "https://github.com/login/oauth"
)

func (s *resourceService) startBrowser(w http.ResponseWriter, r *http.Request) {
	if !browserHeaders(w, r) {
		return
	}
	query, err := browserQuery(r, "launch")
	if err != nil || !validOAuthState(query.Get("launch")) {
		browserResult(w, http.StatusBadRequest)
		return
	}
	now := time.Now()
	launch := authzcode.State(query.Get("launch"))
	pending, err := s.sessions.FindPendingByLaunch(r.Context(), launch, now)
	if err != nil {
		browserResult(w, http.StatusBadRequest)
		return
	}
	if _, err := s.sessionAccess(r.Context(), pending); err != nil {
		browserResult(w, http.StatusForbidden)
		return
	}
	if pending.BrowserDigest != "" {
		proof := readBrowserProof(r, githubCookiePrefix+pending.Key.StateDigest)
		if !authzcode.StateDigest(pending.BrowserDigest).Matches(proof) {
			browserResult(w, http.StatusForbidden)
			return
		}
		browserRedirect(w, pending.AuthorizationURL)
		return
	}
	idp := s.browser[pending.UserIssuer]
	if idp == nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	doc, err := idp.discover(r.Context())
	if err != nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	state, digest, err := authzcode.NewState()
	if err != nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	proof, proofDigest, err := authzcode.NewState()
	if err != nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	nonce, _, err := authzcode.NewState()
	if err != nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	verifier, _, err := authzcode.NewVerifier()
	if err != nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	login := &delegation.Session{
		Key:           delegation.SessionKey{Namespace: pending.Key.Namespace, StateDigest: string(digest)},
		AgentIdentity: pending.AgentIdentity, CredentialProvider: pending.CredentialProvider, ProviderUID: pending.ProviderUID,
		UserIssuer: pending.UserIssuer, UserSubject: pending.UserSubject, CreatedAt: now, ExpiresAt: pending.ExpiresAt,
		ProviderConfig: idp.browserFingerprint(doc), ParentLaunch: string(launch), LoginNonce: string(nonce),
		BrowserDigest: string(proofDigest), Verifier: string(verifier),
	}
	if err := s.sessions.Create(r.Context(), login); err != nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	setBrowserCookie(w, loginCookiePrefix+string(digest), proof, login.ExpiresAt)
	browserRedirect(w, idp.oauth(doc).AuthCodeURL(string(state), oauth2.S256ChallengeOption(string(verifier)), oauth2.SetAuthURLParam("nonce", string(nonce))))
}

func (s *resourceService) browserCallback(w http.ResponseWriter, r *http.Request) {
	if !browserHeaders(w, r) {
		return
	}
	query, err := browserQuery(r, "code", "state", "error", "error_description", "iss", "session_state")
	if err != nil || !validCallbackQuery(query) {
		browserResult(w, http.StatusBadRequest)
		return
	}
	digest := string(authzcode.State(query.Get("state")).Digest())
	cookie := loginCookiePrefix + digest
	proof := readBrowserProof(r, cookie)
	if proof == "" {
		browserResult(w, http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	key, err := s.sessions.ResolveStateDigest(ctx, digest)
	if err != nil || key.Slot != "" {
		browserResult(w, http.StatusBadRequest)
		return
	}
	login, err := s.sessions.Get(ctx, key)
	if err != nil || login.ParentLaunch == "" || login.LoginNonce == "" || !authzcode.StateDigest(login.BrowserDigest).Matches(proof) {
		browserResult(w, http.StatusBadRequest)
		return
	}
	if supplied := query.Get("iss"); supplied != "" && supplied != login.UserIssuer {
		browserResult(w, http.StatusBadRequest)
		return
	}
	idp := s.browser[login.UserIssuer]
	if idp == nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	pending, err := s.sessions.FindPendingByLaunch(ctx, authzcode.State(login.ParentLaunch), time.Now())
	if err != nil || pending.UserIssuer != login.UserIssuer || pending.UserSubject != login.UserSubject {
		browserResult(w, http.StatusBadRequest)
		return
	}
	if _, err := s.sessionAccess(ctx, pending); err != nil {
		browserResult(w, http.StatusForbidden)
		return
	}
	claimed, err := s.sessions.BeginExchange(ctx, key, time.Now())
	if err != nil {
		browserResult(w, http.StatusBadRequest)
		return
	}
	setBrowserCookie(w, cookie, "", time.Time{})
	outcome := delegation.StatusFailed
	defer func() { s.finishBrowser(r.Context(), w.Header().Get("X-Request-ID"), claimed, outcome) }()
	if query.Get("error") != "" {
		browserResult(w, http.StatusBadRequest)
		return
	}
	doc, err := idp.discover(ctx)
	if err != nil || idp.browserFingerprint(doc) != claimed.ProviderConfig {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	subject, err := idp.verifyCode(ctx, doc, query.Get("code"), authzcode.Verifier(claimed.Verifier), claimed.LoginNonce)
	if err != nil || subject != pending.UserSubject {
		browserResult(w, http.StatusForbidden)
		return
	}
	if _, err := s.sessionAccess(ctx, pending); err != nil {
		browserResult(w, http.StatusForbidden)
		return
	}
	githubProof, _, err := authzcode.NewState()
	if err != nil {
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	bound, err := s.sessions.BindBrowser(ctx, pending.Key, pending.Version, githubProof, time.Now())
	if err != nil {
		browserResult(w, http.StatusBadRequest)
		return
	}
	outcome = delegation.StatusCompleted
	setBrowserCookie(w, githubCookiePrefix+bound.Key.StateDigest, githubProof, bound.ExpiresAt)
	browserRedirect(w, bound.AuthorizationURL)
}

func (s *resourceService) githubCallback(w http.ResponseWriter, r *http.Request) {
	if !browserHeaders(w, r) {
		return
	}
	query, err := browserQuery(r, "code", "state", "error", "error_description", "iss")
	if err != nil || !validCallbackQuery(query) || (query.Has("iss") && query.Get("iss") != githubCallbackIssuer) {
		browserResult(w, http.StatusBadRequest)
		return
	}
	digest := string(authzcode.State(query.Get("state")).Digest())
	cookie := githubCookiePrefix + digest
	proof := readBrowserProof(r, cookie)
	if proof == "" {
		browserResult(w, http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	key, err := s.sessions.ResolveStateDigest(ctx, digest)
	if err != nil || key.Slot == "" {
		browserResult(w, http.StatusBadRequest)
		return
	}
	pending, err := s.sessions.Get(ctx, key)
	if err != nil || pending.Expired(time.Now()) || !authzcode.StateDigest(pending.BrowserDigest).Matches(proof) {
		browserResult(w, http.StatusBadRequest)
		return
	}
	access, err := s.sessionAccess(ctx, pending)
	if err != nil {
		browserResult(w, http.StatusForbidden)
		return
	}
	claimed, err := s.sessions.BeginBoundExchange(ctx, key, pending.Version, proof, time.Now())
	if err != nil {
		browserResult(w, http.StatusBadRequest)
		return
	}
	setBrowserCookie(w, cookie, "", time.Time{})
	requestID := w.Header().Get("X-Request-ID")
	outcome := delegation.StatusFailed
	defer func() { s.finishBrowser(r.Context(), requestID, claimed, outcome) }()
	if query.Get("error") != "" {
		browserResult(w, http.StatusBadRequest)
		return
	}
	if stage, err := s.completeGitHub(ctx, claimed, access, query.Get("code")); err != nil {
		klog.InfoS("[DEBUG-github-delegation] GitHub authorization failed", "requestID", requestID, "stage", stage, "reason", githubAuthorizationFailureReason(err))
		browserResult(w, http.StatusServiceUnavailable)
		return
	}
	outcome = delegation.StatusCompleted
	browserResult(w, http.StatusOK)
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

func (s *resourceService) finishBrowser(ctx context.Context, requestID string, session *delegation.Session, outcome delegation.SessionStatus) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	for {
		err := s.sessions.Finish(ctx, session, outcome)
		if !errors.Is(err, delegation.ErrConflict) {
			klog.InfoS("Browser authorization ended", "requestID", requestID, "result", outcome, "cleaned", err == nil)
			return
		}
		select {
		case <-ctx.Done():
			klog.InfoS("Browser authorization ended", "requestID", requestID, "result", outcome, "cleaned", false)
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (c *browserClient) browserFingerprint(doc browserDiscovery) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q/%q/%q/%q/%q/%q", c.issuer, c.config.ClientID, c.config.RedirectURL, doc.AuthURL, doc.TokenURL, doc.JWKSURI)))
}

func browserHeaders(w http.ResponseWriter, r *http.Request) bool {
	setRequestID(w)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		browserResult(w, http.StatusMethodNotAllowed)
		return false
	}
	return true
}

func browserResult(w http.ResponseWriter, status int) {
	message := "Authorization could not be completed. Return to the application."
	if status == http.StatusOK {
		message = "Authorization completed. Return to the application."
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write([]byte(message)); err != nil {
		klog.V(4).InfoS("Browser response could not be written", "requestID", w.Header().Get("X-Request-ID"))
	}
}

func browserRedirect(w http.ResponseWriter, location string) {
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusSeeOther)
}

func browserQuery(r *http.Request, allowed ...string) (url.Values, error) {
	if len(r.URL.RawQuery) > 8<<10 {
		return nil, errBrowserIdentity
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, errBrowserIdentity
	}
	for key, values := range query {
		if !slices.Contains(allowed, key) || len(values) != 1 || values[0] == "" {
			return nil, errBrowserIdentity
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
		(!query.Has("error_description") || query.Has("error"))
}

func readBrowserProof(r *http.Request, name string) authzcode.State {
	cookies := r.CookiesNamed(name)
	if len(cookies) != 1 || !validOAuthState(cookies[0].Value) {
		return ""
	}
	return authzcode.State(cookies[0].Value)
}

func setBrowserCookie(w http.ResponseWriter, name string, value authzcode.State, expires time.Time) {
	cookie := &http.Cookie{Name: name, Value: string(value), Expires: expires.UTC(), Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode}
	if value == "" {
		cookie.Expires = time.Unix(1, 0).UTC()
		cookie.MaxAge = -1
	}
	http.SetCookie(w, cookie)
}
