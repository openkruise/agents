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

package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openkruise/agents/pkg/identity/identityapi"
	"github.com/openkruise/agents/pkg/identity/sdk"
)

func TestSharedClientIsolatesUsersAndObservesFileRotation(t *testing.T) {
	var exchanges atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+identityapi.ExchangePrincipalTokenPath, func(w http.ResponseWriter, r *http.Request) {
		var req identityapi.ExchangePrincipalTokenRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode exchange: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		exchanges.Add(1)
		workload := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		writeExchange(t, w, workload+":"+string(req.IDToken))
	})
	mux.HandleFunc("POST "+identityapi.GetResourceOAuth2TokenPath, func(w http.ResponseWriter, r *http.Request) {
		writeResource(t, w, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	})
	client, path := newClient(t, mux)
	for _, round := range []struct {
		name  string
		alice string
		bob   string
		calls int32
	}{
		{"initial", "agent-1:id-alice", "agent-1:id-bob", 2},
		{"cached", "agent-1:id-alice", "agent-1:id-bob", 2},
		{"rotated", "agent-2:id-alice", "agent-2:id-bob", 4},
	} {
		t.Run(round.name, func(t *testing.T) {
			if round.name == "rotated" {
				if err := os.WriteFile(path+".new", []byte("agent-2\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".new", path); err != nil {
					t.Fatal(err)
				}
			}
			t.Run("users", func(t *testing.T) {
				for _, user := range []struct{ name, want string }{{"alice", round.alice}, {"bob", round.bob}} {
					t.Run(user.name, func(t *testing.T) {
						t.Parallel()
						ctx := sdk.WithUserSession(t.Context(), sdk.UserSession{ID: "session-" + user.name, IDToken: identityapi.Sensitive("id-" + user.name)})
						result, err := client.GetResourceOAuth2Token(ctx, "github", "repo")
						if err != nil {
							t.Fatal(err)
						}
						if result.Kind != sdk.TokenReady || result.AccessToken != identityapi.Sensitive(user.want) {
							t.Errorf("unexpected resource result for %s", user.name)
						}
					})
				}
			})
			if got := exchanges.Load(); got != round.calls {
				t.Errorf("exchanges: got %d, want %d", got, round.calls)
			}
		})
	}
}

func TestLogoutDoesNotDiscardAnotherUsersInFlightPrincipal(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var exchanges atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+identityapi.ExchangePrincipalTokenPath, func(w http.ResponseWriter, r *http.Request) {
		if exchanges.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		writeExchange(t, w, "bob-principal")
	})
	mux.HandleFunc("POST "+identityapi.GetResourceOAuth2TokenPath, func(w http.ResponseWriter, _ *http.Request) {
		writeResource(t, w, "bob-resource")
	})
	client, _ := newClient(t, mux)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = sdk.WithUserSession(ctx, sdk.UserSession{ID: "bob-session", IDToken: "bob-id"})
	done := make(chan error, 1)
	go func() {
		_, err := client.GetResourceOAuth2Token(ctx, "github")
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		close(release)
		t.Fatal("Bob's exchange did not start")
	}
	client.ClearUserSession("alice-session")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	result, err := client.GetResourceOAuth2Token(ctx, "github")
	if err != nil || result == nil || result.AccessToken != "bob-resource" {
		t.Fatalf("Bob's session must stay usable: %v", err)
	}
	if got := exchanges.Load(); got != 1 {
		t.Errorf("Alice's logout discarded Bob's principal: got %d exchanges, want 1", got)
	}
}

func TestLogoutSeparatesNewRequestsFromAnOldExchange(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{}, 1)
	defer close(release)
	var exchanges atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+identityapi.ExchangePrincipalTokenPath, func(w http.ResponseWriter, r *http.Request) {
		call := exchanges.Add(1)
		if call == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		writeExchange(t, w, fmt.Sprintf("principal-%d", call))
	})
	mux.HandleFunc("POST "+identityapi.GetResourceOAuth2TokenPath, func(w http.ResponseWriter, r *http.Request) {
		writeResource(t, w, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	})
	client, _ := newClient(t, mux)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = sdk.WithUserSession(ctx, sdk.UserSession{ID: "session", IDToken: "id-token"})
	done := make(chan struct {
		result *sdk.ResourceResult
		err    error
	}, 1)
	go func() {
		result, err := client.GetResourceOAuth2Token(ctx, "github")
		done <- struct {
			result *sdk.ResourceResult
			err    error
		}{result, err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("original exchange did not start")
	}
	client.ClearUserSession("session")
	result, err := client.GetResourceOAuth2Token(ctx, "github")
	if err != nil || result == nil || result.AccessToken != "principal-2" {
		t.Fatalf("new request joined the logged-out exchange: %v", err)
	}
	release <- struct{}{}
	first := <-done
	if first.err != nil || first.result == nil || first.result.AccessToken != "principal-1" {
		t.Fatalf("original caller did not finish its own exchange: %v", first.err)
	}
	result, err = client.GetResourceOAuth2Token(ctx, "github")
	if err != nil || result == nil || result.AccessToken != "principal-2" {
		t.Fatalf("old exchange replaced the new session's cached principal: %v", err)
	}
	if got := exchanges.Load(); got != 2 {
		t.Errorf("exchanges: got %d, want 2", got)
	}
}

func TestResourceRetryIsLimitedToOneUnauthorizedResponse(t *testing.T) {
	for _, tt := range []struct {
		name   string
		first  int
		second int
		calls  int32
		status int
	}{
		{"stale principal", http.StatusUnauthorized, http.StatusOK, 2, 0},
		{"still unauthorized", http.StatusUnauthorized, http.StatusUnauthorized, 2, http.StatusUnauthorized},
		{"forbidden", http.StatusForbidden, 0, 1, http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var exchanges, resources atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("POST "+identityapi.ExchangePrincipalTokenPath, func(w http.ResponseWriter, _ *http.Request) {
				writeExchange(t, w, fmt.Sprintf("principal-%d", exchanges.Add(1)))
			})
			mux.HandleFunc("POST "+identityapi.GetResourceOAuth2TokenPath, func(w http.ResponseWriter, r *http.Request) {
				call := resources.Add(1)
				if r.Header.Get("Authorization") != fmt.Sprintf("Bearer principal-%d", call) {
					t.Error("resource request did not use the expected principal")
				}
				switch {
				case call == 1:
					w.WriteHeader(tt.first)
				case call == 2 && tt.second == http.StatusOK:
					writeResource(t, w, "resource-token")
				case call == 2 && tt.second != 0:
					w.WriteHeader(tt.second)
				default:
					t.Error("unexpected resource retry")
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			client, _ := newClient(t, mux)
			ctx := sdk.WithUserSession(t.Context(), sdk.UserSession{ID: "session", IDToken: "id-token"})
			result, err := client.GetResourceOAuth2Token(ctx, "github")
			if tt.status == 0 {
				if err != nil || result.Kind != sdk.TokenReady || result.AccessToken != "resource-token" {
					t.Fatalf("expected resource token after a new exchange: %v", err)
				}
			} else {
				var response *sdk.ResponseError
				if !errors.As(err, &response) || response.Status != tt.status {
					t.Errorf("got %v, want HTTP %d", err, tt.status)
				}
			}
			if exchanges.Load() != tt.calls || resources.Load() != tt.calls {
				t.Errorf("got %d exchanges and %d resource requests; want %d each", exchanges.Load(), resources.Load(), tt.calls)
			}
		})
	}
}

func TestWaitStopsWithoutRequestsWhenWindowClosed(t *testing.T) {
	client, _ := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("closed authorization window must not send requests")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	for _, tt := range []struct {
		name     string
		expires  time.Time
		canceled bool
		wantErr  error
	}{
		{"expired authorization", time.Now().Add(-time.Minute), false, sdk.ErrAuthorizationExpired},
		{"canceled caller", time.Now().Add(time.Minute), true, context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.canceled {
				cancel()
			}
			_, err := client.WaitForResourceOAuth2Token(ctx, "github", &sdk.ResourceResult{
				Kind: sdk.AuthorizationRequired, ExpiresAt: &tt.expires,
			})
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("wait error: got %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestWaitPollsWithOriginalPrincipal(t *testing.T) {
	for _, tt := range []struct {
		name    string
		status  int
		cleared bool
	}{
		{"agent file rotated", http.StatusOK, false},
		{"principal rejected", http.StatusUnauthorized, false},
		{"session cleared", 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var exchanges, resources atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("POST "+identityapi.ExchangePrincipalTokenPath, func(w http.ResponseWriter, _ *http.Request) {
				writeExchange(t, w, fmt.Sprintf("principal-%d", exchanges.Add(1)))
			})
			mux.HandleFunc("POST "+identityapi.GetResourceOAuth2TokenPath, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer principal-1" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if resources.Add(1) == 1 {
					err := json.NewEncoder(w).Encode(identityapi.GetResourceOAuth2TokenResponse{
						AuthorizationRequired: &identityapi.OAuth2AuthorizationRequired{
							AuthorizationURL: "https://identity.example/oauth2/start?launch=fixture", ExpiresAt: time.Now().Add(time.Minute),
						},
					})
					if err != nil {
						t.Errorf("write authorization reply: %v", err)
					}
					return
				}
				if tt.status == http.StatusOK {
					writeResource(t, w, "resource-token")
					return
				}
				w.WriteHeader(tt.status)
			})
			client, path := newClient(t, mux)
			ctx := sdk.WithUserSession(t.Context(), sdk.UserSession{ID: "session", IDToken: "id-token"})
			pending, err := client.GetResourceOAuth2Token(ctx, "github", "repo:status")
			if err != nil || pending.Kind != sdk.AuthorizationRequired {
				t.Fatalf("expected authorization required: %v", err)
			}
			if tt.status == http.StatusOK {
				if err := os.WriteFile(path+".new", []byte("agent-2\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(path+".new", path); err != nil {
					t.Fatal(err)
				}
			}
			if tt.cleared {
				client.ClearUserSession("session")
			}
			got, err := client.WaitForResourceOAuth2Token(ctx, "github", pending, "repo:status")
			if tt.cleared {
				if err == nil || got != nil {
					t.Error("cleared session must stop waiting for authorization")
				}
			} else if tt.status == http.StatusOK {
				if err != nil || got.Kind != sdk.TokenReady || got.AccessToken != "resource-token" {
					t.Errorf("expected token under the original principal: %v", err)
				}
			} else {
				var response *sdk.ResponseError
				if !errors.As(err, &response) || response.Status != tt.status {
					t.Errorf("got %v, want HTTP %d", err, tt.status)
				}
			}
			wantResources := int32(2)
			if tt.cleared {
				wantResources = 1
			}
			if exchanges.Load() != 1 || resources.Load() != wantResources {
				t.Errorf("got %d exchanges and %d resource requests; want one exchange and %d resource requests", exchanges.Load(), resources.Load(), wantResources)
			}
		})
	}
}

func TestCompleteAuthorizationUsesOriginalSessionAndPrincipal(t *testing.T) {
	var exchanges, completions atomic.Int32
	var ready atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+identityapi.ExchangePrincipalTokenPath, func(w http.ResponseWriter, _ *http.Request) {
		writeExchange(t, w, fmt.Sprintf("principal-%d", exchanges.Add(1)))
	})
	mux.HandleFunc("POST "+identityapi.GetResourceOAuth2TokenPath, func(w http.ResponseWriter, _ *http.Request) {
		if ready.Load() {
			writeResource(t, w, "resource-token")
			return
		}
		if err := json.NewEncoder(w).Encode(identityapi.GetResourceOAuth2TokenResponse{
			AuthorizationRequired: &identityapi.OAuth2AuthorizationRequired{
				AuthorizationURL: "https://github.com/login/oauth/authorize?state=fixture-state", ExpiresAt: time.Now().Add(time.Minute),
			},
		}); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("POST "+identityapi.CompleteResourceOAuth2AuthorizationPath, func(w http.ResponseWriter, r *http.Request) {
		completions.Add(1)
		var body identityapi.CompleteResourceOAuth2AuthorizationRequest
		if r.Header.Get("Authorization") != "Bearer principal-1" || json.NewDecoder(r.Body).Decode(&body) != nil ||
			body.State != "fixture-state" || body.Completion != "fixture-completion" {
			t.Error("completion did not use the original Principal Token and expected payload")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ready.Store(true)
		if err := json.NewEncoder(w).Encode(identityapi.CompleteResourceOAuth2AuthorizationResponse{RequestID: "fixture-request"}); err != nil {
			t.Error(err)
		}
	})
	client, _ := newClient(t, mux)
	ctx := sdk.WithUserSession(t.Context(), sdk.UserSession{ID: "original", IDToken: "user-token"})
	pending, err := client.GetResourceOAuth2Token(ctx, "github", "read:user")
	if err != nil || pending.Kind != sdk.AuthorizationRequired {
		t.Fatalf("expected authorization required: %v", err)
	}
	for _, tc := range []struct {
		ctx   context.Context
		state identityapi.Sensitive
	}{
		{t.Context(), "fixture-state"},
		{sdk.WithUserSession(t.Context(), sdk.UserSession{ID: "different", IDToken: "user-token"}), "fixture-state"},
		{sdk.WithUserSession(t.Context(), sdk.UserSession{ID: "original", IDToken: "different-token"}), "fixture-state"},
		{ctx, "different-state"},
	} {
		if err := client.CompleteResourceOAuth2Authorization(tc.ctx, pending, tc.state, "fixture-completion"); err == nil {
			t.Error("accepted invalid authorization completion")
		}
	}
	if err := client.CompleteResourceOAuth2Authorization(ctx, pending, "fixture-state", "fixture-completion"); err != nil {
		t.Fatal(err)
	}
	got, err := client.WaitForResourceOAuth2Token(ctx, "github", pending, "read:user")
	if err != nil || got.Kind != sdk.TokenReady || got.AccessToken != "resource-token" {
		t.Fatalf("waiting did not resume after completion: %v", err)
	}
	client.ClearUserSession("original")
	if err := client.CompleteResourceOAuth2Authorization(ctx, pending, "fixture-state", "fixture-completion"); err == nil {
		t.Error("accepted a cleared session")
	}
	if _, err := client.GetResourceOAuth2Token(ctx, "github", "read:user"); err != nil {
		t.Fatal(err)
	}
	if err := client.CompleteResourceOAuth2Authorization(ctx, pending, "fixture-state", "fixture-completion"); err == nil {
		t.Error("accepted a newly issued Principal Token for the old attempt")
	}
	if exchanges.Load() != 2 || completions.Load() != 1 {
		t.Fatalf("got %d principal exchanges and %d completion requests; want 2 and 1", exchanges.Load(), completions.Load())
	}
}

func newClient(t *testing.T, handler http.Handler) (*sdk.Client, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent-token")
	if err := os.WriteFile(path, []byte("agent-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	client, err := sdk.NewClient(sdk.WithEndpoint(server.URL), sdk.WithHTTPClient(server.Client()), sdk.WithAgentTokenSource(sdk.FileAgentTokenSource(path)))
	if err != nil {
		t.Fatal(err)
	}
	return client, path
}

func writeExchange(t *testing.T, w http.ResponseWriter, token string) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(identityapi.ExchangePrincipalTokenResponse{
		PrincipalToken: identityapi.Sensitive(token), ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Errorf("write exchange reply: %v", err)
	}
}

func writeResource(t *testing.T, w http.ResponseWriter, token string) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(identityapi.GetResourceOAuth2TokenResponse{
		Ready: &identityapi.OAuth2TokenReady{AccessToken: identityapi.Sensitive(token), TokenType: "Bearer"},
	}); err != nil {
		t.Errorf("write resource reply: %v", err)
	}
}
