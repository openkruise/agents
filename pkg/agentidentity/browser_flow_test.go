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
	"bytes"
	"context"
	"encoding/base64"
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
	"github.com/openkruise/agents/pkg/agentidentity/authorization"
	"github.com/openkruise/agents/pkg/agentidentity/credential"
	"github.com/openkruise/agents/pkg/identity/authzcode"
	"github.com/openkruise/agents/pkg/identity/delegation"
	"github.com/openkruise/agents/pkg/identity/identityapi"
)

func TestGitHubDelegationRequiresOriginalPrincipalAndSingleCompletion(t *testing.T) {
	const origin = "https://issuer.example"
	const callback = origin + securityv1alpha1.CallbackPath
	const completionURL = "https://chat.example/github/authorization-complete"
	const githubAccess = "fixture-github-access"
	const githubRefresh = "fixture-github-refresh"
	const githubCode = "fixture-github-code"
	provider := reconcileProvider(t, credentialProvider(origin), clientSecret("fixture-secret"))
	provider.UID = "provider-uid"
	subject := readyIdentity(exchangeTestIdentity, "idp")
	subject.UID = "identity-uid"
	role := agentRole("delegates",
		agentRoleRule(securityv1alpha1.ActionExchangePrincipalToken, "AgentIdentity/"+subject.Name),
		agentRoleRule(securityv1alpha1.ActionGetResourceOAuth2Token, "CredentialProvider/"+provider.Name))
	fixture := newExchangeFixture(t, subject, role, agentRoleBinding("delegates", role.Name, subject.Name), provider, clientSecret("fixture-secret"))
	kube := interceptor.NewClient(fixture.handler.reader.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			// fake client 不分配 API Server 的 UID，只为存储测试补齐它。
			if _, ok := obj.(*corev1.Secret); ok && obj.GetUID() == "" {
				obj.SetUID("fixture-record-uid")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	storeKeys := userInfoKeyringForTest(t)
	var githubExchanges, githubProbeStatus atomic.Int32
	var githubChallenge atomic.Value
	var delayProbe atomic.Bool
	probeStarted, releaseProbe := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Host + r.URL.Path {
		case "github.com/login/oauth/access_token":
			githubExchanges.Add(1)
			if r.Method != http.MethodPost || r.FormValue("code") != githubCode || r.FormValue("redirect_uri") != callback ||
				string(authzcode.Verifier(r.FormValue("code_verifier")).Challenge()) != githubChallenge.Load() {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			encodeBrowserFixture(t, w, map[string]string{"access_token": githubAccess, "refresh_token": githubRefresh, "token_type": "Bearer", "scope": "repo:status"})
		case "api.github.com/user":
			if delayProbe.CompareAndSwap(true, false) {
				close(probeStarted)
				select {
				case <-releaseProbe:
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
			refresher: credential.NewGitHubRefresher(kube, records, outbound), publicURL: origin, github: outbound,
			probes: make(map[[32]byte]githubProbe), completionURL: completionURL, completionKeys: storeKeys,
		}
		mux, err := issuerMux(fixture.issuer, fixture.handler, svc)
		require(t, err)
		services[mux] = svc
		return mux
	}
	first, second := newReplica(), newReplica()
	issuePrincipal := func() string {
		exchange := postExchange(first, "Bearer "+fixture.rawAgentToken, idTokenRequestBody(fixture))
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
	callbackQuery := url.Values{"code": {githubCode}, "state": {state}}
	for _, values := range [][]string{{"https://other.example"}, {githubCallbackIssuer, githubCallbackIssuer}, {""}} {
		callbackQuery["iss"] = values
		if got := browserFixtureRequest(first, callback+"?"+callbackQuery.Encode()); got.Code != http.StatusBadRequest || githubExchanges.Load() != 0 {
			t.Fatalf("invalid callback issuer: HTTP %d or unexpected exchange", got.Code)
		}
	}
	callbackQuery.Set("iss", githubCallbackIssuer)
	result := browserFixtureRequest(second, callback+"?"+callbackQuery.Encode())
	location, err := url.Parse(result.Header().Get("Location"))
	require(t, err)
	continuation := location.Query().Get("completion")
	if result.Code != http.StatusSeeOther || location.Scheme+"://"+location.Host+location.Path != completionURL ||
		location.Query().Get("state") != state || continuation == "" || len(location.Query()) != 2 ||
		result.Header().Get("Set-Cookie") != "" || result.Header().Get("Cache-Control") != "no-store" ||
		result.Header().Get("Referrer-Policy") != "no-referrer" || githubExchanges.Load() != 0 {
		t.Fatal("callback did not redirect privately to the fixed completion URL without exchange")
	}
	for _, sensitive := range []string{githubCode, githubAccess, githubRefresh} {
		if strings.Contains(result.Header().Get("Location"), sensitive) || strings.Contains(result.Body.String(), sensitive) {
			t.Fatal("callback exposed raw OAuth material")
		}
	}
	verified, err := fixture.issuer.VerifyPrincipalToken(principal)
	require(t, err)
	digest := string(authzcode.State(state).Digest())
	key, err := sessions.ResolveStateDigest(t.Context(), digest)
	require(t, err)
	session, err := sessions.Get(t.Context(), key)
	require(t, err)
	payload, err := json.Marshal(githubCompletion{Code: githubCode, Version: session.Version, ExpiresAt: time.Now().Add(-time.Second)})
	require(t, err)
	sealed, err := storeKeys.Seal(payload, services[first].completionContext(verified.ID, digest)...)
	require(t, err)
	wrongState, _, err := authzcode.NewState()
	require(t, err)
	tampered, err := base64.RawURLEncoding.DecodeString(continuation)
	require(t, err)
	tampered[len(tampered)-1] ^= 1
	complete := func(replica http.Handler, token, state, continuation string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(identityapi.CompleteResourceOAuth2AuthorizationRequest{State: identityapi.Sensitive(state), Completion: identityapi.Sensitive(continuation)})
		r := httptest.NewRequest(http.MethodPost, identityapi.CompleteResourceOAuth2AuthorizationPath, bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		replica.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct {
		name, token, state, continuation string
		want                             int
	}{
		{"missing principal", "", state, continuation, http.StatusUnauthorized},
		{"different issuance for the same user", issuePrincipal(), state, continuation, http.StatusBadRequest},
		{"different state", principal, string(wrongState), continuation, http.StatusBadRequest},
		{"tampered continuation", principal, state, base64.RawURLEncoding.EncodeToString(tampered), http.StatusBadRequest},
		{"expired continuation", principal, state, base64.RawURLEncoding.EncodeToString(sealed), http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := complete(first, tc.token, tc.state, tc.continuation); got.Code != tc.want || githubExchanges.Load() != 0 {
				t.Fatalf("invalid completion: HTTP %d, want %d without exchange", got.Code, tc.want)
			}
		})
	}
	delegationKey := delegation.DelegationKey{Namespace: session.Key.Namespace, UserIssuer: session.UserIssuer,
		UserSubject: session.UserSubject, AgentIdentity: session.AgentIdentity, CredentialProvider: session.CredentialProvider}
	if _, err := records.Get(t.Context(), delegationKey); !errors.Is(err, delegation.ErrNotFound) {
		t.Fatal("stored credentials before successful completion")
	}
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, replica := range []http.Handler{first, second} {
		go func() { results <- complete(replica, principal, state, continuation) }()
	}
	var successes int
	for range 2 {
		got := <-results
		switch got.Code {
		case http.StatusOK:
			successes++
		case http.StatusBadRequest:
		default:
			t.Errorf("unexpected completion HTTP %d", got.Code)
		}
		for _, sensitive := range []string{githubCode, githubAccess, githubRefresh, state, continuation} {
			if strings.Contains(got.Body.String(), sensitive) {
				t.Error("completion response exposed OAuth material")
			}
		}
	}
	if got := complete(first, principal, state, continuation); got.Code != http.StatusBadRequest || successes != 1 || githubExchanges.Load() != 1 {
		t.Fatalf("expected one successful completion and exchange; got %d successes and %d exchanges", successes, githubExchanges.Load())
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
		delayProbe.Store(true)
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
		case <-probeStarted:
		case <-time.After(5 * time.Second):
			close(releaseProbe)
			t.Fatal("GitHub probe did not start")
		}
		services[replica].clearProbes()
		close(releaseProbe)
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
	beforeDeletion := resource(second, "repo:status", http.StatusOK)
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
