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
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	securityv1alpha1 "github.com/openkruise/agents/api/security/v1alpha1"
	"github.com/openkruise/agents/pkg/agentidentity/authorization"
	"github.com/openkruise/agents/pkg/agentidentity/credential"
	"github.com/openkruise/agents/pkg/identity/authzcode"
	"github.com/openkruise/agents/pkg/identity/delegation"
	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/jwtissuer"
)

var errResourceDenied = errors.New("provider access denied")
var errAgentNotReady = errors.New("agent identity not ready")
var errBrowserNotConfigured = errors.New("browser login not configured for issuer")

type resourceService struct {
	reader      client.Reader
	issuer      *jwtissuer.Issuer
	authorizer  *authorization.Authorizer
	sessions    *delegation.SecretSessionStore
	delegations *delegation.SecretDelegationStore
	refresher   *credential.Refresher
	browser     map[string]*browserClient
	publicURL   string
	github      *http.Client
	probeMu     sync.Mutex
	probes      map[[sha256.Size]byte]githubProbe
	probeEpoch  uint64
}

type githubProbe struct {
	account string
	scopes  []string
	until   time.Time
}

type resourceAccess struct {
	identityUID string
	sandboxName string
	providerUID string
	config      string
	callback    string
	provider    *credential.Provider
	scopes      []string
}

func (s *resourceService) access(ctx context.Context, binding jwtissuer.AgentBinding, userIssuer, providerName string, scopes []string) (resourceAccess, error) {
	var access resourceAccess
	sandbox, err := validateActiveWorkload(ctx, s.reader, binding)
	if err != nil {
		return access, err
	}
	var identity securityv1alpha1.AgentIdentity
	if err := s.reader.Get(ctx, client.ObjectKey{Namespace: binding.Namespace, Name: binding.AgentIdentityName}, &identity); err != nil {
		if apierrors.IsNotFound(err) {
			return access, errAgentNotReady
		}
		return access, err
	}
	if identity.UID == "" || !isAgentIdentityReady(&identity) {
		return access, errAgentNotReady
	}
	if _, err := authConfigForIssuer(ctx, s.reader, binding.Namespace, &identity, userIssuer); err != nil {
		return access, err
	}
	decision, err := s.authorizer.Authorize(ctx, authorization.Request{
		Namespace: binding.Namespace, AgentIdentity: binding.AgentIdentityName,
		Action: securityv1alpha1.ActionGetResourceOAuth2Token, Resource: "CredentialProvider/" + providerName,
	})
	if err != nil {
		return access, err
	}
	if !decision.Allowed {
		return access, errResourceDenied
	}
	provider, err := credential.LoadProvider(ctx, s.reader, client.ObjectKey{Namespace: binding.Namespace, Name: providerName})
	if err != nil {
		return access, err
	}
	uid, config, callback, err := provider.GitHubConfig()
	if err != nil || callback != s.publicURL+securityv1alpha1.CallbackPath {
		return access, credential.ErrProviderNotReady
	}
	requested, err := provider.RequestScopes(scopes)
	if err != nil {
		return access, err
	}
	access = resourceAccess{
		identityUID: string(identity.UID), sandboxName: sandbox.Name, providerUID: uid,
		config: config, callback: callback, provider: provider, scopes: requested,
	}
	return access, nil
}

func (s *resourceService) getResource(w http.ResponseWriter, r *http.Request) {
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
	var req identityapi.GetResourceOAuth2TokenRequest
	if err := decodeJSONRequest(w, r, 16<<10, map[string]any{
		"credential_provider_name": &req.CredentialProviderName, "requested_scopes": &req.RequestedScopes,
	}); err != nil || len(validation.IsDNS1123Subdomain(req.CredentialProviderName)) != 0 {
		writeError(w, http.StatusBadRequest, "invalid resource request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	ctx = log.IntoContext(ctx, klog.Background().WithValues("requestID", id))
	access, err := s.access(ctx, principal.Agent, principal.UserIssuer, req.CredentialProviderName, req.RequestedScopes)
	if err != nil {
		writeResourceError(w, err)
		return
	}
	key := delegation.DelegationKey{
		Namespace: principal.Agent.Namespace, AgentIdentity: principal.Agent.AgentIdentityName,
		UserIssuer: principal.UserIssuer, UserSubject: principal.UserSubject, CredentialProvider: req.CredentialProviderName,
	}
	ready, err := s.resourceReady(ctx, key, access)
	if err != nil {
		writeResourceError(w, err)
		return
	}
	if !time.Now().Before(principal.ExpiresAt) {
		writeError(w, http.StatusUnauthorized, "invalid or expired principal token")
		return
	}
	if ready != nil {
		current, err := s.access(ctx, principal.Agent, principal.UserIssuer, req.CredentialProviderName, access.scopes)
		if err != nil {
			writeResourceError(w, err)
			return
		}
		if current.identityUID != access.identityUID || current.providerUID != access.providerUID || current.config != access.config {
			writeResourceError(w, delegation.ErrConflict)
			return
		}
		klog.InfoS("Resource token ready", "requestID", id, "namespace", key.Namespace, "agentIdentity", key.AgentIdentity, "provider", key.CredentialProvider)
		writeJSONResponse(w, http.StatusOK, identityapi.GetResourceOAuth2TokenResponse{Ready: ready, RequestID: id})
		return
	}
	session, err := s.pendingResource(ctx, key, principal, access)
	if err != nil {
		writeResourceError(w, err)
		return
	}
	klog.InfoS("Resource authorization required", "requestID", id, "namespace", key.Namespace, "agentIdentity", key.AgentIdentity, "provider", key.CredentialProvider)
	writeJSONResponse(w, http.StatusOK, identityapi.GetResourceOAuth2TokenResponse{
		RequestID: id, AuthorizationRequired: &identityapi.OAuth2AuthorizationRequired{
			AuthorizationURL: identityapi.Sensitive(session.LaunchURL), ExpiresAt: session.ExpiresAt.UTC(),
		},
	})
}

func (s *resourceService) pendingResource(ctx context.Context, key delegation.DelegationKey, p *jwtissuer.VerifiedPrincipal, access resourceAccess) (*delegation.Session, error) {
	if s.browser[key.UserIssuer] == nil {
		return nil, errBrowserNotConfigured
	}
	now := time.Now()
	expires := authzcode.Expiry(now, 0)
	if p.ExpiresAt.Before(expires) {
		expires = p.ExpiresAt
	}
	state, stateDigest, err := authzcode.NewState()
	if err != nil {
		return nil, err
	}
	launch, launchDigest, err := authzcode.NewState()
	if err != nil {
		return nil, err
	}
	verifier, _, err := authzcode.NewVerifier()
	if err != nil {
		return nil, err
	}
	return s.sessions.AcquirePending(ctx, delegation.Session{
		Key:           delegation.SessionKey{Namespace: key.Namespace, StateDigest: string(stateDigest)},
		AgentIdentity: key.AgentIdentity, AgentIdentityUID: access.identityUID, SandboxName: access.sandboxName, SandboxUID: p.Agent.SandboxUID,
		UserIssuer: key.UserIssuer, UserSubject: key.UserSubject, PrincipalID: p.ID,
		CredentialProvider: key.CredentialProvider, ProviderUID: access.providerUID, ProviderConfig: access.config,
		Scopes: access.scopes, RedirectURI: access.callback, CreatedAt: now, ExpiresAt: expires, Verifier: string(verifier),
		AuthorizationURL: access.provider.GitHubAuthorizationURL(state, verifier, access.scopes), LaunchDigest: string(launchDigest),
		LaunchURL: s.publicURL + browserStartPath + "?" + url.Values{"launch": {string(launch)}}.Encode(),
	}, now)
}

func (s *resourceService) resourceReady(ctx context.Context, key delegation.DelegationKey, access resourceAccess) (*identityapi.OAuth2TokenReady, error) {
	record, err := s.delegations.Get(ctx, key)
	if errors.Is(err, delegation.ErrNotFound) {
		return nil, nil
	}
	if err != nil || !recordMatches(record, access) {
		return nil, err
	}
	record, err = s.refresher.Token(ctx, key)
	if errors.Is(err, credential.ErrReauthorizationRequired) || errors.Is(err, delegation.ErrNotFound) {
		return nil, nil
	}
	if err != nil || !recordMatches(record, access) {
		return nil, err
	}
	probe, err := s.probeGitHub(ctx, record.AccessToken)
	if errors.Is(err, credential.ErrReauthorizationRequired) {
		record.State = delegation.DelegationNeedsReauthorization
		record.AccessToken, record.RefreshToken, record.AccessTokenExpiresAt = "", "", time.Time{}
		record.UpdatedAt = time.Now()
		switch err := s.delegations.Put(ctx, record); {
		case err == nil:
			log.FromContext(ctx).Info("GitHub delegation invalidation", "result", "credentials_cleared",
				"delegation", delegation.DelegationSecretName(key), "namespace", key.Namespace,
				"agentIdentity", key.AgentIdentity, "provider", key.CredentialProvider, "reason", "github_unauthorized")
		case !errors.Is(err, delegation.ErrNotFound):
			return nil, err
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if probe.account != record.ExternalAccountID || !scopesFit(access.scopes, probe.scopes) {
		return nil, nil
	}
	var expires *time.Time
	if !record.AccessTokenExpiresAt.IsZero() {
		t := record.AccessTokenExpiresAt.UTC()
		if !time.Now().Before(t) {
			return nil, nil
		}
		expires = &t
	}
	return &identityapi.OAuth2TokenReady{
		AccessToken: identityapi.Sensitive(record.AccessToken), TokenType: "Bearer", ExpiresAt: expires, GrantedScopes: probe.scopes,
	}, nil
}

func recordMatches(r *delegation.Delegation, a resourceAccess) bool {
	return r != nil && r.State == delegation.DelegationActive && r.AgentIdentityUID == a.identityUID &&
		r.ProviderUID == a.providerUID && r.ProviderConfig == a.config && strings.EqualFold(r.TokenType, "Bearer") &&
		scopesFit(a.scopes, r.Scopes)
}

func scopesFit(requested, granted []string) bool {
	return credential.GitHubScopesCover(granted, requested) && credential.GitHubScopesCover(requested, granted)
}

func (s *resourceService) sweepProviderRecords(ctx context.Context, authoritative client.Reader) (int, error) {
	confirmed := make(map[[3]string]bool)
	orphaned := func(ctx context.Context, namespace, name, uid string) (bool, error) {
		key := client.ObjectKey{Namespace: namespace, Name: name}
		var provider securityv1alpha1.CredentialProvider
		err := s.reader.Get(ctx, key, &provider)
		if err == nil && string(provider.UID) == uid && provider.DeletionTimestamp == nil {
			return false, nil
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
		// 确认结果按不可变 UID 隔离，不能把旧 UID 的 NotFound 用于同名新记录。
		identity := [3]string{namespace, name, uid}
		if gone, ok := confirmed[identity]; ok {
			return gone, nil
		}
		// 仅后台清理疑似孤儿时使用已获授权的权威 Get，请求链路仍读缓存。
		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = authoritative.Get(checkCtx, key, &provider)
		cancel()
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
		gone := apierrors.IsNotFound(err) || string(provider.UID) != uid
		confirmed[identity] = gone
		return gone, nil
	}
	one, sessionErr := s.sessions.SweepOrphanedProviders(ctx, orphaned)
	two, recordErr := s.delegations.SweepOrphanedProviders(ctx, orphaned)
	return one + two, errors.Join(sessionErr, recordErr)
}

func (s *resourceService) clearProbes() {
	s.probeMu.Lock()
	clear(s.probes)
	s.probeEpoch++
	s.probeMu.Unlock()
}

func (s *resourceService) probeGitHub(ctx context.Context, token string) (githubProbe, error) {
	digest := sha256.Sum256([]byte(token))
	s.probeMu.Lock()
	cached, found := s.probes[digest]
	epoch := s.probeEpoch
	s.probeMu.Unlock()
	if found && time.Now().Before(cached.until) {
		return cached, nil
	}
	account, scopes, err := credential.ProbeGitHubToken(ctx, s.github, token)
	if err != nil {
		return githubProbe{}, err
	}
	result := githubProbe{account: account, scopes: slices.Clone(scopes), until: time.Now().Add(time.Minute)}
	s.probeMu.Lock()
	if len(s.probes) >= 2048 {
		clear(s.probes)
	}
	if epoch == s.probeEpoch {
		s.probes[digest] = result
	}
	s.probeMu.Unlock()
	return result, nil
}

func writeResourceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errInactiveWorkload), errors.Is(err, errIDTokenRejected):
		writeError(w, http.StatusUnauthorized, "identity is no longer active")
	case errors.Is(err, errResourceDenied):
		writeError(w, http.StatusForbidden, "not permitted")
	case errors.Is(err, credential.ErrScopeNotAllowed):
		writeError(w, http.StatusBadRequest, "requested scope is not allowed")
	case errors.Is(err, credential.ErrProviderNotFound):
		writeError(w, http.StatusNotFound, "provider not found")
	case errors.Is(err, credential.ErrProviderNotReady), errors.Is(err, errAgentNotReady), errors.Is(err, errAuthConfigNotReady), errors.Is(err, errBrowserNotConfigured):
		writeError(w, http.StatusPreconditionFailed, "resource authorization is not configured or ready")
	default:
		writeError(w, http.StatusServiceUnavailable, "resource credential unavailable")
	}
}
