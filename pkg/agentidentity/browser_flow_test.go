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
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"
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
	"github.com/openkruise/agents/pkg/identity/oidc"
)

func TestBrowserDelegationRequiresMatchingUserAndSingleBoundCallback(t *testing.T) {
	const origin = "https://issuer.example"
	const callback = origin + securityv1alpha1.CallbackPath
	const browserID = "identity-browser"
	const kid = "browser-key"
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

	idpKey := mustIDTokenKey(t)
	idpDoc := browserDiscovery{
		Issuer: exchangeTestIDPIssuer, AuthURL: exchangeTestIDPIssuer + "/authorize",
		TokenURL: exchangeTestIDPIssuer + "/token", JWKSURI: exchangeTestIDPIssuer + "/keys",
	}
	type codeResponse struct{ token, challenge string }
	var codes sync.Map
	var oidcExchanges, githubExchanges, githubProbeStatus atomic.Int32
	var githubChallenge atomic.Value
	var delayProbe atomic.Bool
	probeStarted, releaseProbe := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Host + r.URL.Path {
		case "idp.example.com" + oidc.WellKnownPath:
			encodeBrowserFixture(t, w, idpDoc)
		case "idp.example.com/keys":
			encodeBrowserFixture(t, w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{publicJWKFor(kid, idpKey.Public())}})
		case "idp.example.com/token":
			oidcExchanges.Add(1)
			raw, ok := codes.Load(r.FormValue("code"))
			if !ok || r.Method != http.MethodPost || r.FormValue("redirect_uri") != origin+browserCallbackPath ||
				string(authzcode.Verifier(r.FormValue("code_verifier")).Challenge()) != raw.(codeResponse).challenge {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			encodeBrowserFixture(t, w, map[string]string{"access_token": "unused", "token_type": "Bearer", "id_token": raw.(codeResponse).token})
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
	resetProbes := make(map[http.Handler]func())
	newReplica := func() http.Handler {
		sessions, err := delegation.NewSecretSessionStore(kube, storeKeys, "storage")
		require(t, err)
		records, err := delegation.NewSecretDelegationStore(kube, storeKeys, "storage")
		require(t, err)
		keys := newJWKSCache()
		keys.httpClient = outbound
		svc := &resourceService{
			reader: kube, issuer: fixture.issuer, authorizer: authorization.New(kube), sessions: sessions, delegations: records,
			refresher: credential.NewGitHubRefresher(kube, records, outbound), publicURL: origin, github: outbound,
			probes: make(map[[32]byte]githubProbe), browser: map[string]*browserClient{exchangeTestIDPIssuer: {
				issuer: exchangeTestIDPIssuer, address: "idp.example.com:443", client: outbound, keys: keys,
				config: &oauth2.Config{ClientID: browserID, ClientSecret: "fixture-secret", RedirectURL: origin + browserCallbackPath, Scopes: []string{"openid"}},
			}},
		}
		mux, err := issuerMux(fixture.issuer, fixture.handler, svc)
		require(t, err)
		resetProbes[mux] = svc.clearProbes
		return mux
	}
	first, second := newReplica(), newReplica()
	exchange := postExchange(first, "Bearer "+fixture.rawAgentToken, idTokenRequestBody(fixture))
	if exchange.Code != http.StatusOK {
		t.Fatalf("principal exchange: got HTTP %d", exchange.Code)
	}
	var principal identityapi.ExchangePrincipalTokenResponse
	require(t, json.Unmarshal(exchange.Body.Bytes(), &principal))
	resource := func(replica http.Handler, scope string, want int) identityapi.GetResourceOAuth2TokenResponse {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, identityapi.GetResourceOAuth2TokenPath,
			strings.NewReader(`{"credential_provider_name":"github","requested_scopes":["`+scope+`"]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+string(principal.PrincipalToken))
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
	launch := string(pending.AuthorizationRequired.AuthorizationURL)
	if !strings.HasPrefix(launch, origin+browserStartPath+"?") {
		t.Fatal("authorization link did not lead to browser identity verification")
	}
	other := resource(second, "repo:status", http.StatusOK)
	if other.AuthorizationRequired == nil || other.AuthorizationRequired.AuthorizationURL != pending.AuthorizationRequired.AuthorizationURL {
		t.Fatal("same principal did not receive the same link on the second replica")
	}

	for _, tt := range []struct {
		name, sub string
		badNonce  bool
		want      int
	}{{"different user", "another-user", false, http.StatusForbidden}, {"different nonce", exchangeTestSubject, true, http.StatusForbidden},
		{"matching user", exchangeTestSubject, false, http.StatusSeeOther}} {
		t.Run(tt.name, func(t *testing.T) {
			start := browserFixtureRequest(first, launch, nil)
			location, cookie := browserFixtureRedirect(t, start, idpDoc.AuthURL)
			q := location.Query()
			nonce := q.Get("nonce")
			if nonce == "" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
				t.Fatal("browser login did not request nonce and S256 PKCE")
			}
			if tt.badNonce {
				nonce = "not-the-login-nonce"
			}
			signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: idpKey}, (&jose.SignerOptions{}).WithHeader("kid", kid))
			require(t, err)
			now := time.Now()
			raw, err := jwt.Signed(signer).Claims(struct {
				jwt.Claims
				Nonce string `json:"nonce"`
			}{
				Claims: jwt.Claims{
					Issuer: exchangeTestIDPIssuer, Subject: tt.sub, Audience: jwt.Audience{browserID},
					IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(now.Add(time.Minute)),
				},
				Nonce: nonce,
			}).Serialize()
			require(t, err)
			code := q.Get("state")
			codes.Store(code, codeResponse{raw, q.Get("code_challenge")})
			loginCallback := origin + browserCallbackPath + "?" + url.Values{"code": {code}, "state": {q.Get("state")}, "iss": {exchangeTestIDPIssuer}}.Encode()
			if bad := browserFixtureRequest(second, loginCallback, nil); bad.Code != http.StatusBadRequest {
				t.Fatalf("Keycloak callback without its cookie: got HTTP %d", bad.Code)
			}
			login := browserFixtureRequest(second, loginCallback, cookie)
			if login.Code != tt.want {
				t.Fatalf("Keycloak callback: got HTTP %d, want %d", login.Code, tt.want)
			}
			if tt.want != http.StatusSeeOther {
				if login.Header().Get("Location") != "" || githubExchanges.Load() != 0 {
					t.Fatal("unverified browser progressed toward GitHub")
				}
				return
			}
			github, proof := browserFixtureRedirect(t, login, "https://github.com/login/oauth/authorize")
			if github.Query().Get("state") == q.Get("state") || github.Query().Get("code_challenge") == q.Get("code_challenge") || proof.Name == cookie.Name {
				t.Fatal("OIDC and GitHub must have independent state, PKCE and cookies")
			}
			githubChallenge.Store(github.Query().Get("code_challenge"))
			const issuer = "https://github.com/login/oauth"
			callbackQuery := url.Values{"code": {githubCode}, "state": {github.Query().Get("state")}}
			for _, tc := range []struct {
				name   string
				values []string
			}{
				{"unexpected issuer", []string{"https://other.example"}},
				{"duplicate issuer", []string{issuer, issuer}},
				{"empty issuer", []string{""}},
			} {
				callbackQuery["iss"] = tc.values
				bad := browserFixtureRequest(first, callback+"?"+callbackQuery.Encode(), proof)
				if bad.Code != http.StatusBadRequest || githubExchanges.Load() != 0 {
					t.Fatalf("GitHub callback with %s: got HTTP %d; want HTTP 400 without code exchange", tc.name, bad.Code)
				}
			}
			callbackQuery.Set("iss", issuer)
			githubCallback := callback + "?" + callbackQuery.Encode()
			wrong := *proof
			wrong.Value = cookie.Value
			for _, missingOrWrong := range []*http.Cookie{nil, &wrong} {
				bad := browserFixtureRequest(first, githubCallback, missingOrWrong)
				if bad.Code != http.StatusBadRequest || githubExchanges.Load() != 0 {
					t.Fatal("GitHub callback without its browser proof must not redeem the code")
				}
			}
			results := make(chan *httptest.ResponseRecorder, 2)
			for _, replica := range []http.Handler{first, second} {
				go func() { results <- browserFixtureRequest(replica, githubCallback, proof) }()
			}
			var success int
			for range 2 {
				result := <-results
				switch result.Code {
				case http.StatusOK:
					success++
				case http.StatusBadRequest:
				default:
					t.Errorf("unexpected GitHub callback HTTP %d", result.Code)
				}
				if result.Header().Get("Cache-Control") != "no-store" || result.Header().Get("Referrer-Policy") != "no-referrer" {
					t.Error("callback did not set privacy headers")
				}
				for _, sensitive := range []string{githubCode, githubAccess, githubRefresh, github.Query().Get("state")} {
					if strings.Contains(result.Body.String(), sensitive) {
						t.Error("callback exposed OAuth material")
					}
				}
			}
			if success != 1 || githubExchanges.Load() != 1 {
				t.Fatalf("callbacks succeeded %d times, exchanged %d times; want one of each", success, githubExchanges.Load())
			}
		})
	}
	if oidcExchanges.Load() != 3 {
		t.Fatalf("got %d Keycloak redemptions, want three", oidcExchanges.Load())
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
		r.Header.Set("Authorization", "Bearer "+string(principal.PrincipalToken))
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
		resetProbes[replica]()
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
			// Use a fresh replica so the previous successful probe cannot mask an outage.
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
	oldLaunch := string(beforeDeletion.AuthorizationRequired.AuthorizationURL)
	loginStart := browserFixtureRequest(first, oldLaunch, nil)
	loginLocation, _ := browserFixtureRedirect(t, loginStart, idpDoc.AuthURL)
	sessions, err := delegation.NewSecretSessionStore(kube, storeKeys, "storage")
	require(t, err)
	loginKey, err := sessions.ResolveStateDigest(t.Context(), string(authzcode.State(loginLocation.Query().Get("state")).Digest()))
	require(t, err)
	require(t, kube.Delete(t.Context(), provider))
	resource(second, "repo:status", http.StatusNotFound)
	newProvider := provider.DeepCopy()
	newProvider.UID, newProvider.ResourceVersion = "replacement-provider-uid", ""
	require(t, kube.Create(t.Context(), newProvider))
	if stale := browserFixtureRequest(first, oldLaunch, nil); stale.Code != http.StatusForbidden {
		t.Fatalf("old authorization link accepted the same-name replacement: HTTP %d", stale.Code)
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
	if removed != 2 {
		t.Fatalf("removed %d sessions, want the pending attempt and browser login", removed)
	}
	if _, err := sessions.Get(t.Context(), loginKey); !errors.Is(err, delegation.ErrNotFound) {
		t.Fatal("orphaned browser login survived")
	}
	fresh := resource(second, "repo:status", http.StatusOK)
	if fresh.Ready != nil || fresh.AuthorizationRequired == nil || string(fresh.AuthorizationRequired.AuthorizationURL) == oldLaunch {
		t.Fatal("replacement Provider did not require an independent new authorization")
	}
}

// browserFixtureTransport sends only the fixture's OAuth hosts to a real TLS
// server, keeping the original Host for assertions without external requests.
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

func browserFixtureRequest(mux http.Handler, address string, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, address, nil)
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func browserFixtureRedirect(t *testing.T, recorder *httptest.ResponseRecorder, target string) (*url.URL, *http.Cookie) {
	t.Helper()
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("browser redirect: got HTTP %d", recorder.Code)
	}
	u, err := url.Parse(recorder.Header().Get("Location"))
	require(t, err)
	if u.Scheme+"://"+u.Host+u.Path != target {
		t.Fatal("browser redirect had unexpected destination")
	}
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.MaxAge < 0 {
			continue
		}
		if !strings.HasPrefix(cookie.Name, "__Host-") || !cookie.Secure || !cookie.HttpOnly || cookie.Path != "/" || cookie.Domain != "" || cookie.SameSite != http.SameSiteLaxMode {
			t.Fatal("browser proof cookie was not protected")
		}
		return u, cookie
	}
	t.Fatal("browser redirect was missing its proof cookie")
	return nil, nil
}
