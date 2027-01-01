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
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	securityv1alpha1 "github.com/openkruise/agents/api/security/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-identity-manager/authorization"
	"github.com/openkruise/agents/pkg/agent-identity-manager/credential"
	"github.com/openkruise/agents/pkg/identity/authzcode"
	"github.com/openkruise/agents/pkg/identity/delegation"
	"github.com/openkruise/agents/pkg/identity/tokenapi"
)

func TestOAuth2CallbackCompletesDelegationForResourcePolling(t *testing.T) {
	const origin = "https://issuer.example"
	const callback = origin + securityv1alpha1.CallbackPath
	const refreshToken = "fixture-refresh-not-for-agent"
	const firstCode = "fixture-code-a"
	const secondCode = "fixture-code-b"
	const rejectedCode = "fixture-code-rejected"
	const expandedCode = "fixture-code-expanded"
	const nullScopeCode = "fixture-code-null-scope"
	const emptyFormScopeCode = "fixture-code-empty-form-scope"
	const repeatedJSONScopeCode = "fixture-code-repeated-json-scope"
	const oversizedResponseCode = "fixture-code-oversized-response"
	const firstIssuer = "https://consent-a.example/tenant"
	const secondIssuer = "https://consent-b.example"
	const firstAccess = "fixture-access-a"
	const secondAccess = "fixture-access-b"
	var exchanges atomic.Int32
	var firstChallenge, secondChallenge atomic.Value
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		w.Header().Set("Content-Type", "application/json")
		challenge, wantID, wantSecret := firstChallenge.Load(), "client-a", "secret-a"
		if r.URL.Path == "/b/token" {
			challenge, wantID, wantSecret = secondChallenge.Load(), "client-b", "secret-b"
		} else if r.URL.Path != "/a/token" {
			t.Errorf("unexpected token path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		id, secret, basic := r.BasicAuth()
		if r.Method != http.MethodPost || !basic || id != wantID || secret != wantSecret ||
			r.FormValue("grant_type") != "authorization_code" || r.FormValue("redirect_uri") != callback ||
			r.FormValue("client_secret") != "" || string(authzcode.Verifier(r.FormValue("code_verifier")).Challenge()) != challenge {
			t.Error("unexpected authorization code exchange parameters")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.FormValue("code") {
		case firstCode:
			if r.URL.Path != "/a/token" || exchanges.Load() != 1 {
				t.Error("first provider code sent to the wrong token endpoint or submitted more than once")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
			form := url.Values{"access_token": {firstAccess}, "token_type": {"Bearer"}, "refresh_token": {refreshToken}}
			if _, err := io.WriteString(w, form.Encode()); err != nil {
				t.Errorf("write token response: %v", err)
			}
		case secondCode:
			if r.URL.Path != "/b/token" {
				t.Error("second provider code sent to the wrong token endpoint")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			encodeBrowserFixture(t, w, map[string]string{"access_token": secondAccess, "token_type": "Bearer"})
		case rejectedCode:
			w.WriteHeader(http.StatusBadRequest)
			encodeBrowserFixture(t, w, map[string]string{"error": "invalid_grant", "error_description": rejectedCode})
		case expandedCode:
			encodeBrowserFixture(t, w, map[string]string{"access_token": "must-not-be-returned", "token_type": "Bearer", "scope": "write:items read:items"})
		case nullScopeCode:
			encodeBrowserFixture(t, w, map[string]any{"access_token": "must-not-be-returned", "token_type": "Bearer", "scope": nil})
		case emptyFormScopeCode:
			w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
			if _, err := io.WriteString(w, "access_token=must-not-be-returned&token_type=Bearer&scope="); err != nil {
				t.Errorf("write token response: %v", err)
			}
		case repeatedJSONScopeCode:
			if _, err := io.WriteString(w, `{"access_token":"must-not-be-returned","token_type":"Bearer","scope":null,"\u0073cope":"read:items"}`); err != nil {
				t.Errorf("write token response: %v", err)
			}
		case oversizedResponseCode:
			w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
			if _, err := io.WriteString(w, "access_token=must-not-be-returned&token_type=Bearer&extension="+strings.Repeat("x", 1<<20)); err != nil {
				t.Errorf("write token response: %v", err)
			}
		default:
			t.Error("unexpected authorization code")
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	defer close(release)
	provider := credentialProvider()
	provider.UID = "provider-a-uid"
	provider.Spec.OAuth2.Discovery = securityv1alpha1.OAuth2Discovery{Issuer: firstIssuer, AuthorizationEndpoint: firstIssuer + "/authorize", TokenEndpoint: server.URL + "/a/token"}
	provider.Spec.OAuth2.Client.ClientID = "client-a"
	provider.Spec.OAuth2.UserDelegation.AllowedScopes = []string{"write:items", "read:items"}
	firstSecret := clientSecret("secret-a")
	provider = reconcileProvider(t, callback, provider, firstSecret)
	otherProvider := provider.DeepCopy()
	otherProvider.Name, otherProvider.UID, otherProvider.ResourceVersion = "external-b", "provider-b-uid", ""
	otherProvider.Spec.OAuth2.Discovery = securityv1alpha1.OAuth2Discovery{Issuer: secondIssuer, AuthorizationEndpoint: secondIssuer + "/authorize", TokenEndpoint: server.URL + "/b/token"}
	otherProvider.Spec.OAuth2.Client.ClientID = "client-b"
	otherSecret := clientSecret("secret-b")
	otherSecret.Name = "external-b-client"
	otherProvider.Spec.OAuth2.Client.ClientSecret.SecretKeyRef.Name = otherSecret.Name
	subject := readyIdentity(exchangeTestIdentity, "idp")
	subject.UID = "identity-uid"
	role := agentRole("delegates",
		agentRoleRule(securityv1alpha1.ActionExchangePrincipalToken, "*"),
		agentRoleRule(securityv1alpha1.ActionGetResourceOAuth2Token, "CredentialProvider/"+provider.Name),
		agentRoleRule(securityv1alpha1.ActionGetResourceOAuth2Token, "CredentialProvider/"+otherProvider.Name))
	fixture := newExchangeFixture(t, subject, role, agentRoleBinding("delegates", role.Name, subject.Name), provider, otherProvider, firstSecret, otherSecret)
	kube := interceptor.NewClient(fixture.handler.reader.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			// The fake client does not assign Secret UIDs.
			if _, ok := obj.(*corev1.Secret); ok && obj.GetUID() == "" {
				obj.SetUID("fixture-record-uid")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	keys := userInfoKeyringForTest(t)
	sessions, err := delegation.NewSecretSessionStore(kube, keys, "storage")
	require(t, err)
	records, err := delegation.NewSecretDelegationStore(kube, keys, "storage")
	require(t, err)
	policy, err := parseTokenEndpointPolicy(server.URL + "/a/token," + server.URL + "/b/token")
	require(t, err)
	outbound := &http.Client{Transport: tokenEndpointTransport{base: server.Client().Transport, allowed: policy}}
	newReplica := func() http.Handler {
		svc := &resourceService{
			reader: kube, issuer: fixture.issuer, authorizer: authorization.New(kube), sessions: sessions, delegations: records,
			refresher: credential.NewRefresher(kube, records, outbound), callbackURL: callback, oauthClient: outbound, tokenEndpoints: policy,
		}
		mux, err := issuerMux(fixture.issuer, fixture.handler, svc)
		require(t, err)
		return mux
	}
	first, second := newReplica(), newReplica()
	issued, err := fixture.issuer.IssueControlPlaneAgentToken(tokenapi.IssueAgentTokenRequest{
		Agent:   tokenapi.AgentReference{Namespace: testNamespace, AgentName: subject.Name},
		Sandbox: tokenapi.SandboxReference{SandboxName: "sandbox", SandboxID: "sandbox-id"},
	})
	require(t, err)
	exchange := postExchange(first, "Bearer "+string(issued.AccessToken), idTokenRequestBody(fixture))
	if exchange.Code != http.StatusOK {
		t.Fatalf("principal exchange: got HTTP %d", exchange.Code)
	}
	var principal tokenapi.ExchangePrincipalTokenResponse
	require(t, json.Unmarshal(exchange.Body.Bytes(), &principal))
	for _, tt := range []struct {
		name, method, body, mediaType string
		authorization                 []string
		status                        int
	}{
		{name: "non-POST request", method: http.MethodGet, status: http.StatusMethodNotAllowed},
		{name: "missing authorization", status: http.StatusUnauthorized},
		{name: "duplicate authorization", authorization: []string{"Bearer first", "Bearer second"}, status: http.StatusUnauthorized},
		{name: "invalid principal", authorization: []string{"Bearer invalid"}, status: http.StatusUnauthorized},
		{name: "unsupported media type", body: `{}`, mediaType: "text/plain", status: http.StatusBadRequest},
		{name: "missing JSON", status: http.StatusBadRequest},
		{name: "JSON array", body: `[]`, status: http.StatusBadRequest},
		{name: "invalid JSON key", body: `{name:"external"}`, status: http.StatusBadRequest},
		{name: "invalid field type", body: `{"credential_provider_name":7}`, status: http.StatusBadRequest},
		{name: "truncated object", body: `{"credential_provider_name":"external"`, status: http.StatusBadRequest},
		{name: "trailing JSON object", body: `{} {}`, status: http.StatusBadRequest},
		{name: "trailing invalid JSON", body: `{} !`, status: http.StatusBadRequest},
		{name: "invalid provider name", body: `{"credential_provider_name":"INVALID"}`, status: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			method := tt.method
			if method == "" {
				method = http.MethodPost
			}
			r := httptest.NewRequest(method, tokenapi.GetResourceOAuth2TokenPath, strings.NewReader(tt.body))
			r.Header.Set("Content-Type", "application/json")
			if tt.mediaType != "" {
				r.Header.Set("Content-Type", tt.mediaType)
			}
			for _, value := range tt.authorization {
				r.Header.Add("Authorization", value)
			}
			if tt.status == http.StatusBadRequest {
				r.Header.Set("Authorization", "Bearer "+string(principal.PrincipalToken))
			}
			w := httptest.NewRecorder()
			first.ServeHTTP(w, r)
			if w.Code != tt.status || w.Header().Get("X-Request-ID") == "" || exchanges.Load() != 0 {
				t.Fatalf("HTTP %d, want %d with a request ID and no upstream call", w.Code, tt.status)
			}
			if tt.status == http.StatusMethodNotAllowed && w.Header().Get("Allow") != http.MethodPost {
				t.Errorf("Allow header: got %q, want POST", w.Header().Get("Allow"))
			}
		})
	}
	resource := func(replica http.Handler, provider string, scopes []string, want int) tokenapi.GetResourceOAuth2TokenResponse {
		t.Helper()
		body, err := json.Marshal(tokenapi.GetResourceOAuth2TokenRequest{CredentialProviderName: provider, RequestedScopes: scopes})
		require(t, err)
		r := httptest.NewRequest(http.MethodPost, tokenapi.GetResourceOAuth2TokenPath, strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+string(principal.PrincipalToken))
		w := httptest.NewRecorder()
		replica.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("resource endpoint: got HTTP %d, want %d", w.Code, want)
		}
		if strings.Contains(w.Body.String(), refreshToken) {
			t.Fatal("resource endpoint exposed refresh token")
		}
		var response tokenapi.GetResourceOAuth2TokenResponse
		if want == http.StatusOK {
			require(t, json.Unmarshal(w.Body.Bytes(), &response))
		}
		return response
	}
	authorizationLink := func(result tokenapi.GetResourceOAuth2TokenResponse) *url.URL {
		t.Helper()
		if result.Ready != nil || result.AuthorizationRequired == nil {
			t.Fatal("expected authorization_required")
		}
		link, err := url.Parse(string(result.AuthorizationRequired.AuthorizationURL))
		require(t, err)
		return link
	}
	callbackQuery := func(link *url.URL, code, issuer string) url.Values {
		return url.Values{"code": {code}, "state": {link.Query().Get("state")}, "iss": {issuer}}
	}
	resource(first, provider.Name, []string{"admin"}, http.StatusBadRequest)
	link := authorizationLink(resource(first, provider.Name, nil, http.StatusOK))
	q := link.Query()
	if link.Scheme != "https" || link.Host != "consent-a.example" || link.Path != "/tenant/authorize" ||
		q.Get("redirect_uri") != callback || q.Get("response_type") != "code" || q.Get("client_id") != "client-a" ||
		q.Get("scope") != "read:items write:items" || !validOAuthState(q.Get("state")) ||
		q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatal("expected an authorization link for the configured provider with default scopes and S256 PKCE")
	}
	firstChallenge.Store(q.Get("code_challenge"))
	for _, tt := range []struct {
		name, method, query string
		status              int
	}{
		{name: "non-GET callback", method: http.MethodPost, status: http.StatusMethodNotAllowed},
		{name: "oversized query", method: http.MethodGet, query: "code=" + strings.Repeat("x", 8<<10), status: http.StatusBadRequest},
		{name: "invalid query encoding", method: http.MethodGet, query: "code=%zz", status: http.StatusBadRequest},
		{name: "invalid state length", method: http.MethodGet, query: "state=short&code=unused&iss=" + url.QueryEscape(firstIssuer), status: http.StatusBadRequest},
		{name: "authorization denied upstream", method: http.MethodGet, query: url.Values{
			"state": {q.Get("state")}, "iss": {firstIssuer}, "error": {"access_denied"}, "error_description": {"fixture-denial-details"},
		}.Encode(), status: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, callback+"?"+tt.query, nil)
			w := httptest.NewRecorder()
			first.ServeHTTP(w, r)
			if w.Code != tt.status || exchanges.Load() != 0 {
				t.Fatalf("HTTP %d, want %d without an upstream exchange", w.Code, tt.status)
			}
			if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "fixture-denial-details") {
				t.Fatal("callback rejection must not cache or echo upstream details")
			}
		})
	}
	otherLink := authorizationLink(resource(second, otherProvider.Name, []string{"read:items"}, http.StatusOK))
	if otherLink.Host != "consent-b.example" || otherLink.Query().Get("client_id") != "client-b" ||
		otherLink.Query().Get("redirect_uri") != callback || otherLink.Query().Get("state") == q.Get("state") {
		t.Fatal("second provider did not receive its own authorization attempt on the shared callback")
	}
	for _, iss := range [][]string{nil, {secondIssuer}, {firstIssuer, firstIssuer}, {""}} {
		query := callbackQuery(link, firstCode, firstIssuer)
		query["iss"] = iss
		if got := browserFixtureRequest(first, callback+"?"+query.Encode()); got.Code != http.StatusBadRequest || exchanges.Load() != 0 {
			t.Fatalf("invalid callback issuer: HTTP %d or unexpected exchange", got.Code)
		}
	}
	query := callbackQuery(link, firstCode, firstIssuer)
	wrongState, _, err := authzcode.NewState()
	require(t, err)
	query.Set("state", string(wrongState))
	if got := browserFixtureRequest(first, callback+"?"+query.Encode()); got.Code != http.StatusBadRequest || exchanges.Load() != 0 {
		t.Fatalf("unknown state: HTTP %d or unexpected exchange", got.Code)
	}
	address := callback + "?" + callbackQuery(link, firstCode, firstIssuer).Encode()
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- browserFixtureRequest(second, address) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("callback did not reach the configured token endpoint")
	}
	waiting := authorizationLink(resource(first, provider.Name, []string{}, http.StatusOK))
	if waiting.String() != link.String() {
		t.Fatal("polling on another replica replaced the in-flight attempt")
	}
	if got := browserFixtureRequest(first, address); got.Code != http.StatusBadRequest || exchanges.Load() != 1 {
		t.Fatalf("concurrent callback: HTTP %d or repeated exchange", got.Code)
	}
	// Release the exchange without closing the channel twice on failure.
	select {
	case release <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("exchange did not wait for release")
	}
	select {
	case got := <-result:
		body := got.Body.String()
		if got.Code != http.StatusOK || got.Header().Get("Location") != "" || got.Header().Get("Set-Cookie") != "" ||
			got.Header().Get("Cache-Control") != "no-store" || got.Header().Get("Referrer-Policy") != "no-referrer" ||
			!strings.Contains(body, "window.close()") {
			t.Fatalf("callback did not return the local success page: HTTP %d", got.Code)
		}
		for _, sensitive := range []string{firstCode, firstAccess, refreshToken, q.Get("state")} {
			if strings.Contains(body, sensitive) {
				t.Error("callback response exposed OAuth material")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("callback did not finish")
	}
	if got := browserFixtureRequest(first, address); got.Code != http.StatusBadRequest || exchanges.Load() != 1 {
		t.Fatalf("replayed callback: HTTP %d or repeated exchange", got.Code)
	}
	ready := resource(first, provider.Name, nil, http.StatusOK).Ready
	if ready == nil || ready.AccessToken != firstAccess || !slices.Equal(ready.GrantedScopes, []string{"read:items", "write:items"}) {
		t.Fatal("completed delegation did not yield the requested credential")
	}
	// A different provider cannot use the first delegation, even with the same scopes.
	failedCodes := []string{rejectedCode, expandedCode, nullScopeCode, emptyFormScopeCode, repeatedJSONScopeCode, oversizedResponseCode}
	for i, code := range failedCodes {
		secondChallenge.Store(otherLink.Query().Get("code_challenge"))
		badAddress := callback + "?" + callbackQuery(otherLink, code, secondIssuer).Encode()
		failed := browserFixtureRequest(first, badAddress)
		if body := failed.Body.String(); failed.Code != http.StatusServiceUnavailable || exchanges.Load() != int32(i+2) ||
			strings.Contains(body, "window.close()") || strings.Contains(body, code) {
			t.Fatalf("%s: unsafe failure or unexpected exchange: HTTP %d", code, failed.Code)
		}
		if got := browserFixtureRequest(second, badAddress); got.Code != http.StatusBadRequest || exchanges.Load() != int32(i+2) {
			t.Fatalf("failed callback replay: HTTP %d or repeated exchange", got.Code)
		}
		otherLink = authorizationLink(resource(second, otherProvider.Name, []string{"read:items"}, http.StatusOK))
	}
	secondChallenge.Store(otherLink.Query().Get("code_challenge"))
	if got := browserFixtureRequest(first, callback+"?"+callbackQuery(otherLink, secondCode, secondIssuer).Encode()); got.Code != http.StatusOK {
		t.Fatalf("second provider failed with HTTP %d", got.Code)
	}
	ready = resource(second, otherProvider.Name, []string{"read:items"}, http.StatusOK).Ready
	if ready == nil || ready.AccessToken != secondAccess || !slices.Equal(ready.GrantedScopes, []string{"read:items"}) {
		t.Fatal("omitted scope did not preserve the second provider's requested scope")
	}
	oldLink := authorizationLink(resource(first, provider.Name, []string{"read:items"}, http.StatusOK))
	require(t, kube.Delete(t.Context(), provider))
	resource(second, provider.Name, nil, http.StatusNotFound)
	replacement := provider.DeepCopy()
	replacement.UID, replacement.ResourceVersion = "replacement-provider-uid", ""
	require(t, kube.Create(t.Context(), replacement))
	if got := browserFixtureRequest(first, callback+"?"+callbackQuery(oldLink, firstCode, firstIssuer).Encode()); got.Code != http.StatusForbidden || exchanges.Load() != int32(len(failedCodes)+2) {
		t.Fatalf("old state accepted the same-name replacement: HTTP %d or unexpected exchange", got.Code)
	}
	removed, err := sessions.SweepOrphanedProviders(t.Context(), func(_ context.Context, namespace, name, uid string) (bool, error) {
		return namespace == provider.Namespace && name == provider.Name && uid == string(provider.UID), nil
	})
	require(t, err)
	if removed != 1 {
		t.Fatalf("removed %d sessions, want the orphaned attempt", removed)
	}
	if fresh := authorizationLink(resource(second, provider.Name, []string{"read:items"}, http.StatusOK)); fresh.String() == oldLink.String() {
		t.Fatal("replacement provider reused the old authorization attempt")
	}

	var currentSubject securityv1alpha1.AgentIdentity
	require(t, kube.Get(t.Context(), client.ObjectKeyFromObject(subject), &currentSubject))
	currentSubject.Status.Conditions = nil
	require(t, kube.Update(t.Context(), &currentSubject))
	resource(second, otherProvider.Name, []string{"read:items"}, http.StatusPreconditionFailed)
	require(t, kube.Delete(t.Context(), &currentSubject))
	resource(second, otherProvider.Name, []string{"read:items"}, http.StatusNotFound)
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
