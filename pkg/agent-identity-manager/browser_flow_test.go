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

package agentidentitymanager

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	securityv1alpha1 "github.com/openkruise/agents/api/security/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-identity-manager/authorization"
	"github.com/openkruise/agents/pkg/agent-identity-manager/credential"
	"github.com/openkruise/agents/pkg/identity/authzcode"
	"github.com/openkruise/agents/pkg/identity/delegation"
	"github.com/openkruise/agents/pkg/identity/identityapi"
)

func TestGitHubCallbackCompletesDelegationForResourcePolling(t *testing.T) {
	const origin = "https://issuer.example"
	const callback = origin + securityv1alpha1.CallbackPath
	const githubAccess = "fixture-github-access"
	const githubRefresh = "fixture-github-refresh"
	const githubCode = "fixture-github-code"
	const rejectedCode = "fixture-rejected-code"
	provider := reconcileProvider(t, callback, credentialProvider(), clientSecret("fixture-secret"))
	provider.UID = "provider-uid"
	subject := readyIdentity(exchangeTestIdentity, "idp")
	subject.UID = "identity-uid"
	role := agentRole("delegates",
		agentRoleRule(securityv1alpha1.ActionExchangePrincipalToken, "*"),
		agentRoleRule(securityv1alpha1.ActionGetResourceOAuth2Token, "CredentialProvider/"+provider.Name))
	fixture := newExchangeFixture(t, subject, role, agentRoleBinding("delegates", role.Name, subject.Name), provider, clientSecret("fixture-secret"))
	kube := interceptor.NewClient(fixture.handler.reader.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			// The fake client does not assign Secret UIDs.
			if _, ok := obj.(*corev1.Secret); ok && obj.GetUID() == "" {
				obj.SetUID("fixture-record-uid")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	storeKeys := userInfoKeyringForTest(t)
	var githubExchanges, githubProbeStatus atomic.Int32
	var githubChallenge atomic.Value
	type probePause struct{ started, release chan struct{} }
	var nextProbe atomic.Pointer[probePause]
	pauseNextProbe := func() *probePause {
		pause := &probePause{started: make(chan struct{}), release: make(chan struct{})}
		nextProbe.Store(pause)
		return pause
	}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Host + r.URL.Path {
		case "github.com/login/oauth/access_token":
			githubExchanges.Add(1)
			if r.Method != http.MethodPost || r.FormValue("redirect_uri") != callback ||
				string(authzcode.Verifier(r.FormValue("code_verifier")).Challenge()) != githubChallenge.Load() {
				t.Error("unexpected token exchange parameters")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			switch r.FormValue("code") {
			case rejectedCode:
				encodeBrowserFixture(t, w, map[string]string{"error": "bad_verification_code", "error_description": rejectedCode})
			case githubCode:
				encodeBrowserFixture(t, w, map[string]string{"access_token": githubAccess, "refresh_token": githubRefresh, "token_type": "Bearer", "scope": "repo:status"})
			default:
				t.Error("unexpected authorization code")
				w.WriteHeader(http.StatusBadRequest)
			}
		case "api.github.com/user":
			if pause := nextProbe.Swap(nil); pause != nil {
				close(pause.started)
				select {
				case <-pause.release:
				case <-r.Context().Done():
					return
				}
			}
			if r.Header.Get("Authorization") != "Bearer "+githubAccess {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch status := int(githubProbeStatus.Load()); status {
			case 0:
			case -1:
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				if err := conn.Close(); err != nil {
					t.Error(err)
				}
				return
			default:
				w.WriteHeader(status)
				return
			}
			w.Header().Set("X-OAuth-Scopes", "repo:status")
			encodeBrowserFixture(t, w, map[string]int{"id": 123})
		default:
			t.Error("unexpected OAuth upstream path")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)
	local, err := url.Parse(upstream.URL)
	require(t, err)
	outbound := &http.Client{Transport: browserFixtureTransport{local: local.Host, base: upstream.Client().Transport}}
	sessions, err := delegation.NewSecretSessionStore(kube, storeKeys, "storage")
	require(t, err)
	records, err := delegation.NewSecretDelegationStore(kube, storeKeys, "storage")
	require(t, err)
	services := make(map[http.Handler]*resourceService)
	newReplica := func() http.Handler {
		svc := &resourceService{
			reader: kube, issuer: fixture.issuer, authorizer: authorization.New(kube), sessions: sessions, delegations: records,
			refresher: credential.NewGitHubRefresher(kube, records, outbound), callbackURL: callback, github: outbound,
			probes: make(map[[32]byte]githubProbe),
		}
		mux, err := issuerMux(fixture.issuer, fixture.handler, svc)
		require(t, err)
		services[mux] = svc
		return mux
	}
	first, second := newReplica(), newReplica()
	issued, err := fixture.issuer.IssueControlPlaneAgentToken(identityapi.IssueAgentTokenRequest{
		Agent:   identityapi.AgentReference{Namespace: testNamespace, AgentName: subject.Name},
		Sandbox: identityapi.SandboxReference{SandboxName: "sandbox", SandboxID: "sandbox-id"},
	})
	require(t, err)
	issuePrincipal := func() string {
		exchange := postExchange(first, "Bearer "+string(issued.AccessToken), idTokenRequestBody(fixture))
		if exchange.Code != http.StatusOK {
			t.Fatalf("principal exchange: got HTTP %d", exchange.Code)
		}
		var principal identityapi.ExchangePrincipalTokenResponse
		require(t, json.Unmarshal(exchange.Body.Bytes(), &principal))
		return string(principal.PrincipalToken)
	}
	principal := issuePrincipal()
	resource := func(replica http.Handler, scope string, want int) identityapi.GetResourceOAuth2TokenResponse {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, identityapi.GetResourceOAuth2TokenPath,
			strings.NewReader(`{"credential_provider_name":"github","requested_scopes":["`+scope+`"]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+principal)
		w := httptest.NewRecorder()
		replica.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("resource endpoint: got HTTP %d, want %d", w.Code, want)
		}
		var result identityapi.GetResourceOAuth2TokenResponse
		if want == http.StatusOK {
			require(t, json.Unmarshal(w.Body.Bytes(), &result))
		}
		if strings.Contains(w.Body.String(), githubRefresh) {
			t.Fatal("resource endpoint exposed refresh token")
		}
		return result
	}
	resource(first, "repo", http.StatusBadRequest)
	pending := resource(first, "repo:status", http.StatusOK)
	if pending.Ready != nil || pending.AuthorizationRequired == nil {
		t.Fatal("expected an authorization link")
	}
	link := pending.AuthorizationRequired.AuthorizationURL
	github, err := url.Parse(string(link))
	require(t, err)
	q := github.Query()
	state := q.Get("state")
	if github.Scheme != "https" || github.Host != "github.com" || github.Path != "/login/oauth/authorize" ||
		q.Get("redirect_uri") != callback || !validOAuthState(state) || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatal("expected a direct GitHub authorization link with state and S256 PKCE")
	}
	githubChallenge.Store(q.Get("code_challenge"))
	other := resource(second, "repo:status", http.StatusOK)
	if other.AuthorizationRequired == nil || other.AuthorizationRequired.AuthorizationURL != link {
		t.Fatal("same principal did not receive the same link on the second replica")
	}
	for _, path := range []string{"/oauth2/start", "/oauth2/browser-callback"} {
		if got := browserFixtureRequest(first, origin+path); got.Code != http.StatusNotFound {
			t.Fatalf("retired browser route returned HTTP %d", got.Code)
		}
	}
	retired := httptest.NewRecorder()
	first.ServeHTTP(retired, httptest.NewRequest(http.MethodPost, origin+"/oauth2/complete-resource-oauth2-authorization", nil))
	if retired.Code != http.StatusNotFound {
		t.Fatalf("retired completion route returned HTTP %d", retired.Code)
	}
	callbackQuery := url.Values{"code": {githubCode}, "state": {state}}
	for _, values := range [][]string{{"https://other.example"}, {githubCallbackIssuer, githubCallbackIssuer}, {""}} {
		callbackQuery["iss"] = values
		if got := browserFixtureRequest(first, callback+"?"+callbackQuery.Encode()); got.Code != http.StatusBadRequest || githubExchanges.Load() != 0 {
			t.Fatalf("invalid callback issuer: HTTP %d or unexpected exchange", got.Code)
		}
	}
	callbackQuery.Set("iss", githubCallbackIssuer)
	wrongState, _, err := authzcode.NewState()
	require(t, err)
	callbackQuery.Set("state", string(wrongState))
	if got := browserFixtureRequest(first, callback+"?"+callbackQuery.Encode()); got.Code != http.StatusBadRequest || githubExchanges.Load() != 0 {
		t.Fatalf("unknown callback state: HTTP %d or unexpected exchange", got.Code)
	}
	callbackQuery.Set("state", state)
	key, err := sessions.ResolveStateDigest(t.Context(), string(authzcode.State(state).Digest()))
	require(t, err)
	session, err := sessions.Get(t.Context(), key)
	require(t, err)
	delegationKey := delegation.DelegationKey{Namespace: session.Key.Namespace, UserIssuer: session.UserIssuer,
		UserSubject: session.UserSubject, AgentIdentity: session.AgentIdentity, CredentialProvider: session.CredentialProvider}
	address := callback + "?" + callbackQuery.Encode()
	pause := pauseNextProbe()
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- browserFixtureRequest(second, address) }()
	select {
	case <-pause.started:
	case <-time.After(5 * time.Second):
		close(pause.release)
		t.Fatal("GitHub callback did not exchange directly")
	}
	t.Run("poll and repeat callback while exchanging", func(t *testing.T) {
		waiting := resource(first, "repo:status", http.StatusOK)
		if waiting.Ready != nil || waiting.AuthorizationRequired == nil || waiting.AuthorizationRequired.AuthorizationURL != link {
			t.Fatal("polling while exchanging did not return the original authorization link")
		}
		if got := browserFixtureRequest(first, address); got.Code != http.StatusBadRequest || githubExchanges.Load() != 1 {
			t.Fatalf("concurrent callback: HTTP %d or repeated exchange", got.Code)
		}
	})
	close(pause.release)
	select {
	case got := <-result:
		body := got.Body.String()
		if got.Code != http.StatusOK || got.Header().Get("Location") != "" || got.Header().Get("Set-Cookie") != "" ||
			got.Header().Get("Cache-Control") != "no-store" || got.Header().Get("Referrer-Policy") != "no-referrer" ||
			!strings.HasPrefix(got.Header().Get("Content-Type"), "text/html") ||
			!strings.Contains(body, "GitHub 授权完成") || !strings.Contains(body, "window.close()") {
			t.Fatalf("callback did not return the local success page: HTTP %d", got.Code)
		}
		for _, sensitive := range []string{githubCode, githubAccess, githubRefresh, state} {
			if strings.Contains(body, sensitive) {
				t.Error("callback response exposed OAuth material")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GitHub callback did not finish")
	}
	if got := browserFixtureRequest(first, address); got.Code != http.StatusBadRequest || githubExchanges.Load() != 1 {
		t.Fatalf("replayed callback: HTTP %d or repeated exchange", got.Code)
	}
	if _, err := sessions.Get(t.Context(), key); !errors.Is(err, delegation.ErrNotFound) {
		t.Fatal("completed authorization session was not removed")
	}
	record, err := records.Get(t.Context(), delegationKey)
	require(t, err)
	if record.RefreshToken != githubRefresh {
		t.Fatal("GitHub refresh token was not saved")
	}
	ready := resource(first, "repo:status", http.StatusOK)
	if ready.Ready == nil || ready.AuthorizationRequired != nil || ready.Ready.AccessToken != githubAccess {
		t.Fatal("completed delegation did not yield a ready resource token")
	}
	t.Run("probe completed after cache invalidation is not reused", func(t *testing.T) {
		replica := newReplica()
		pause := pauseNextProbe()
		r := httptest.NewRequest(http.MethodPost, identityapi.GetResourceOAuth2TokenPath,
			strings.NewReader(`{"credential_provider_name":"github","requested_scopes":["repo:status"]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+principal)
		result := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			w := httptest.NewRecorder()
			replica.ServeHTTP(w, r)
			result <- w
		}()
		select {
		case <-pause.started:
		case <-time.After(5 * time.Second):
			close(pause.release)
			t.Fatal("GitHub probe did not start")
		}
		services[replica].clearProbes()
		close(pause.release)
		select {
		case w := <-result:
			if w.Code != http.StatusOK {
				t.Fatalf("in-flight resource request: HTTP %d", w.Code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("GitHub probe did not finish")
		}
		githubProbeStatus.Store(http.StatusForbidden)
		resource(replica, "repo:status", http.StatusServiceUnavailable)
		githubProbeStatus.Store(0)
	})
	for _, tc := range []struct {
		name   string
		status int32
	}{
		{"forbidden", http.StatusForbidden},
		{"rate limited", http.StatusTooManyRequests},
		{"connection closed", -1},
	} {
		t.Run("temporary GitHub probe failure/"+tc.name, func(t *testing.T) {
			replica := newReplica()
			githubProbeStatus.Store(tc.status)
			resource(replica, "repo:status", http.StatusServiceUnavailable)
			githubProbeStatus.Store(0)
			recovered := resource(replica, "repo:status", http.StatusOK)
			if recovered.Ready == nil || recovered.Ready.AccessToken != githubAccess || recovered.AuthorizationRequired != nil {
				t.Fatal("temporary probe failure cleared a still-valid delegation")
			}
		})
	}
	t.Run("unauthorized GitHub probe requires a new grant", func(t *testing.T) {
		githubProbeStatus.Store(http.StatusUnauthorized)
		revoked := resource(newReplica(), "repo:status", http.StatusOK)
		if revoked.AuthorizationRequired == nil || revoked.Ready != nil {
			t.Fatal("401 from GitHub did not require reauthorization")
		}
		githubProbeStatus.Store(0)
		after := resource(newReplica(), "repo:status", http.StatusOK)
		if after.AuthorizationRequired == nil || after.Ready != nil {
			t.Fatal("revoked delegation was reused by another replica")
		}
	})
	failedAttempt := resource(second, "repo:status", http.StatusOK)
	if failedAttempt.AuthorizationRequired == nil || failedAttempt.Ready != nil {
		t.Fatal("expected an authorization link for the failed exchange scenario")
	}
	failedURL, err := url.Parse(string(failedAttempt.AuthorizationRequired.AuthorizationURL))
	require(t, err)
	githubChallenge.Store(failedURL.Query().Get("code_challenge"))
	failureQuery := url.Values{"code": {rejectedCode}, "state": {failedURL.Query().Get("state")}}
	failureAddress := callback + "?" + failureQuery.Encode()
	failed := browserFixtureRequest(first, failureAddress)
	if body := failed.Body.String(); failed.Code != http.StatusServiceUnavailable || githubExchanges.Load() != 2 ||
		failed.Header().Get("Location") != "" || !strings.Contains(body, "GitHub 授权未完成") ||
		strings.Contains(body, "window.close()") || strings.Contains(body, rejectedCode) {
		t.Fatalf("callback did not show a safe failure response: HTTP %d", failed.Code)
	}
	if got := browserFixtureRequest(second, failureAddress); got.Code != http.StatusBadRequest || githubExchanges.Load() != 2 {
		t.Fatalf("failed callback replay: HTTP %d or repeated exchange", got.Code)
	}
	beforeDeletion := resource(second, "repo:status", http.StatusOK)
	if beforeDeletion.Ready != nil || beforeDeletion.AuthorizationRequired == nil || beforeDeletion.AuthorizationRequired.AuthorizationURL == failedAttempt.AuthorizationRequired.AuthorizationURL {
		t.Fatal("failed exchange did not leave the resource requiring a fresh authorization")
	}
	oldLink := beforeDeletion.AuthorizationRequired.AuthorizationURL
	oldURL, err := url.Parse(string(oldLink))
	require(t, err)
	callbackQuery.Set("state", oldURL.Query().Get("state"))
	oldKey, err := sessions.ResolveStateDigest(t.Context(), string(authzcode.State(callbackQuery.Get("state")).Digest()))
	require(t, err)
	require(t, kube.Delete(t.Context(), provider))
	resource(second, "repo:status", http.StatusNotFound)
	newProvider := provider.DeepCopy()
	newProvider.UID, newProvider.ResourceVersion = "replacement-provider-uid", ""
	require(t, kube.Create(t.Context(), newProvider))
	if stale := browserFixtureRequest(first, callback+"?"+callbackQuery.Encode()); stale.Code != http.StatusForbidden {
		t.Fatalf("old authorization accepted the same-name replacement: HTTP %d", stale.Code)
	}
	orphaned := func(ctx context.Context, namespace, name, uid string) (bool, error) {
		var current securityv1alpha1.CredentialProvider
		err := kube.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &current)
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
		return apierrors.IsNotFound(err) || string(current.UID) != uid, nil
	}
	removed, err := sessions.SweepOrphanedProviders(t.Context(), orphaned)
	require(t, err)
	if removed != 1 {
		t.Fatalf("removed %d sessions, want the pending attempt", removed)
	}
	if _, err := sessions.Get(t.Context(), oldKey); !errors.Is(err, delegation.ErrNotFound) {
		t.Fatal("orphaned authorization session survived")
	}
	fresh := resource(second, "repo:status", http.StatusOK)
	if fresh.Ready != nil || fresh.AuthorizationRequired == nil || fresh.AuthorizationRequired.AuthorizationURL == oldLink {
		t.Fatal("replacement Provider did not require an independent new authorization")
	}
}

// browserFixtureTransport sends OAuth fixture traffic to a local TLS server
// while preserving the original Host for assertions.
type browserFixtureTransport struct {
	local string
	base  http.RoundTripper
}

func (f browserFixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Host, cloned.URL.Host = req.URL.Host, f.local
	return f.base.RoundTrip(cloned)
}

func encodeBrowserFixture(t *testing.T, w io.Writer, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encode OAuth fixture response: %v", err)
	}
}

func browserFixtureRequest(mux http.Handler, address string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, address, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}
