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

package githubchatagent

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/sdk"
)

func TestChatAuthorizationResumesOriginalTurn(t *testing.T) {
	const (
		origin = "https://chat.example.test"
		prompt = "What is my GitHub username?"
		plain  = "Say hello without using a tool."
	)
	var authorized atomic.Bool
	var modelCalls, exchanges, githubCalls atomic.Int32
	mux := http.NewServeMux()
	tlsServer := httptest.NewTLSServer(mux)
	defer tlsServer.Close()
	launch := tlsServer.URL + "/oauth2/start?launch=test-launch"
	write := func(w http.ResponseWriter, s string) {
		t.Helper()
		w.Header().Set("Content-Type", "application/json")
		if _, err := io.WriteString(w, s); err != nil {
			t.Error("fixture response could not be written")
		}
	}
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Authorization") != "Bearer test-model-key" {
			t.Error("model request lacks its own authentication")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, secret := range []string{"test-agent-token", "test-id-token", "test-principal", "test-github-token", "test-launch"} {
			if bytes.Contains(body, []byte(secret)) {
				t.Error("delegation material reached the model")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		switch modelCalls.Add(1) {
		case 1:
			if !bytes.Contains(body, []byte(prompt)) || !bytes.Contains(body, []byte(`"tool_choice":"auto"`)) || !bytes.Contains(body, []byte(`"name":"get_github_user"`)) {
				t.Error("first model call must receive the prompt and the optional GitHub tool")
			}
			write(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"fixture-call","type":"function","function":{"name":"get_github_user","arguments":"{}"}}]}}]}`)
		case 2:
			var payload struct {
				ToolChoice string `json:"tool_choice"`
				Messages   []struct {
					Content    string `json:"content"`
					Role       string `json:"role"`
					ToolCallID string `json:"tool_call_id"`
				} `json:"messages"`
			}
			if json.Unmarshal(body, &payload) != nil || payload.ToolChoice != "none" || len(payload.Messages) != 4 || payload.Messages[1].Content != prompt || payload.Messages[2].Role != "assistant" || payload.Messages[3].Role != "tool" || payload.Messages[3].ToolCallID != "fixture-call" || payload.Messages[3].Content != `{"login":"fixture-octocat"}` {
				t.Error("follow-up must receive the original prompt and the matching, allowlisted GitHub result")
			}
			write(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Your username is fixture-octocat."}}]}`)
		case 3:
			if !bytes.Contains(body, []byte(plain)) {
				t.Error("plain question was not sent to the model")
			}
			write(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Hello!"}}]}`)
		default:
			t.Error("unexpected extra model call")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	mux.HandleFunc("POST "+identityapi.ExchangePrincipalTokenPath, func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		var input identityapi.ExchangePrincipalTokenRequest
		if r.Header.Get("Authorization") != "Bearer test-agent-token" || json.NewDecoder(r.Body).Decode(&input) != nil || input.IDToken != "test-id-token" {
			t.Error("principal exchange must use the workload file and signed-in session")
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(identityapi.ExchangePrincipalTokenResponse{PrincipalToken: "test-principal", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Error("principal fixture could not be written")
		}
	})
	mux.HandleFunc("POST "+identityapi.GetResourceOAuth2TokenPath, func(w http.ResponseWriter, r *http.Request) {
		var input identityapi.GetResourceOAuth2TokenRequest
		if r.Header.Get("Authorization") != "Bearer test-principal" || json.NewDecoder(r.Body).Decode(&input) != nil || input.CredentialProviderName != "github-3lo" || strings.Join(input.RequestedScopes, ",") != "read:user" {
			t.Error("resource polling must reuse the principal and the requested provider and scope")
		}
		if authorized.Load() {
			write(w, `{"ready":{"access_token":"test-github-token","token_type":"Bearer"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(identityapi.GetResourceOAuth2TokenResponse{AuthorizationRequired: &identityapi.OAuth2AuthorizationRequired{
			AuthorizationURL: identityapi.Sensitive(launch), ExpiresAt: time.Now().Add(time.Minute),
		}}); err != nil {
			t.Error("authorization fixture could not be written")
		}
	})
	mux.HandleFunc("GET /oauth2/start", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("launch") != "test-launch" {
			t.Error("unexpected authorization request")
		}
		authorized.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		githubCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer test-github-token" || !authorized.Load() {
			t.Error("GitHub called without a ready, delegated credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		write(w, `{"login":"fixture-octocat","email":"must-not-be-forwarded@example.test"}`)
	})

	fixtureURL, err := url.Parse(tlsServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	upstream := *tlsServer.Client()
	upstream.Transport = chatTestTransport{upstream.Transport, fixtureURL.Host}
	upstream.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	dir := t.TempDir()
	tokenPath, modelKeyPath := filepath.Join(dir, "agent-token"), filepath.Join(dir, "model-key")
	for path, value := range map[string]string{tokenPath: "test-agent-token", modelKeyPath: "test-model-key"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	identity, err := sdk.NewClient(sdk.WithEndpoint(tlsServer.URL), sdk.WithAgentTokenSource(sdk.FileAgentTokenSource(tokenPath)), sdk.WithHTTPClient(&upstream))
	if err != nil {
		t.Fatal(err)
	}
	model, err := newChatModel(modelConfig{Endpoint: tlsServer.URL + "/v1/chat/completions", Name: "fixture", APIKeyFile: modelKeyPath}, &upstream)
	if err != nil {
		t.Fatal(err)
	}
	expiry := time.Now().Add(time.Hour)
	user := &session{user: sdk.UserSession{ID: "test-session", IDToken: "test-id-token"}, csrf: "test-csrf", expires: expiry, ctx: t.Context()}
	a := &app{cfg: config{Origin: origin, CredentialProvider: "github-3lo", Scopes: []string{"read:user"}}, http: &upstream, model: model, sdk: identity, sessions: map[string]*session{"test-session": user}}
	handler := a.handler()
	request := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "test-session"})
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	post := func(prompt string) {
		t.Helper()
		body := url.Values{"csrf": {"test-csrf"}, "prompt": {prompt}}.Encode()
		if w := request(http.MethodPost, "/chat", body); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
			t.Fatalf("chat submission returned HTTP %d", w.Code)
		}
	}
	waitForPage := func(marker string) string {
		t.Helper()
		for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			page := request(http.MethodGet, "/", "").Body.String()
			if strings.Contains(page, marker) {
				return page
			}
		}
		t.Fatalf("chat page did not show %q", marker)
		return ""
	}

	post(prompt)
	pending := waitForPage("完成 GitHub 授权</a>")
	_, tail, _ := strings.Cut(pending, "请求 ID：<code>")
	turnID, _, _ := strings.Cut(tail, "</code>")
	if turnID == "" || !strings.Contains(pending, launch) || modelCalls.Load() != 1 || githubCalls.Load() != 0 {
		t.Fatal("turn must show its authorization link before GitHub or the model follow-up")
	}
	if !strings.Contains(pending, `data-turn="`+turnID+`"`) || !strings.Contains(pending, `src="/authorization-popup.js"`) {
		t.Fatal("pending turn must enable the popup and associate it with the original turn")
	}
	pendingHeaders := request(http.MethodGet, "/", "").Header()
	if !strings.Contains(pendingHeaders.Get("Content-Security-Policy"), "script-src 'self'") || pendingHeaders.Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("pending page must permit its own script without sending a referrer")
	}
	script := request(http.MethodGet, "/authorization-popup.js", "")
	if script.Code != http.StatusOK || !strings.HasPrefix(script.Header().Get("Content-Type"), "text/javascript") || script.Body.String() != authorizationPopup {
		t.Fatal("same-origin popup script is not available")
	}
	resp, err := tlsServer.Client().Get(launch)
	if err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatal("fixture authorization failed")
	}
	finished := waitForPage("Agent：Your username is fixture-octocat.")
	if !strings.Contains(finished, "请求 ID：<code>"+turnID+"</code>") || !strings.Contains(finished, "GitHub 工具返回：<code>fixture-octocat</code>") || strings.Contains(finished, launch) || exchanges.Load() != 1 || modelCalls.Load() != 2 || githubCalls.Load() != 1 {
		t.Fatal("authorization must resume the original turn and deliver the actual tool result exactly once")
	}
	if strings.Contains(finished, `/authorization-popup.js`) {
		t.Fatal("a completed authorization must not open another popup")
	}
	post(plain)
	if strings.Contains(waitForPage("Agent：Hello!"), `/authorization-popup.js`) {
		t.Fatal("an ordinary reply must not enable the popup")
	}
	if exchanges.Load() != 1 || modelCalls.Load() != 3 || githubCalls.Load() != 1 {
		t.Fatal("a plain model reply must not request credentials or call GitHub")
	}
}

type chatTestTransport struct {
	transport http.RoundTripper
	host      string
}

func (c chatTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "api.github.com" {
		req = req.Clone(req.Context())
		req.URL.Host = c.host
		req.Host = c.host
	}
	return c.transport.RoundTrip(req)
}
