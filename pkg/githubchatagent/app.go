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

// Package githubchatagent implements the GitHub delegation demo application.
package githubchatagent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/openkruise/agents/pkg/identity/sdk"
)

type config struct {
	Origin             string      `json:"origin"`
	Issuer             string      `json:"issuer"`
	ClientID           string      `json:"clientId"`
	ClientSecretFile   string      `json:"clientSecretFile"`
	IdentityEndpoint   string      `json:"identityEndpoint"`
	AgentTokenFile     string      `json:"agentTokenFile"`
	CredentialProvider string      `json:"credentialProvider"`
	Scopes             []string    `json:"scopes"`
	Model              modelConfig `json:"model"`
}

type app struct {
	cfg      config
	http     *http.Client
	oauth    *oauth2.Config
	jwks     string
	sdk      *sdk.Client
	model    *chatModel
	ctx      context.Context
	mu       sync.Mutex
	logins   map[string]login
	sessions map[string]*session
}

// NewHandler loads the JSON configuration and starts the session maintenance loop.
// Cancel ctx to stop the loop and cancel outstanding chat turns.
func NewHandler(ctx context.Context, configFile string) (http.Handler, error) {
	file, err := os.Open(configFile)
	if err != nil {
		return nil, errors.New("could not open the chat agent configuration file")
	}
	defer file.Close()
	var cfg config
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&cfg) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("invalid chat agent configuration")
	}
	a, err := newApp(ctx, cfg)
	if err != nil {
		return nil, err
	}
	go a.maintainSessions()
	return a.handler(), nil
}

func newApp(ctx context.Context, cfg config) (*app, error) {
	origin, err := httpsURL(cfg.Origin)
	if err != nil || origin.Path != "" {
		return nil, errors.New("origin must be an HTTPS origin without a path")
	}
	issuer, err := httpsURL(cfg.Issuer)
	if err != nil {
		return nil, errors.New("issuer must be a valid HTTPS URL")
	}
	if cfg.ClientID == "" || cfg.ClientSecretFile == "" || cfg.CredentialProvider == "" {
		return nil, errors.New("missing OIDC client or credential provider configuration")
	}
	if !slices.Equal(cfg.Scopes, []string{"read:user"}) {
		return nil, errors.New("chat agent requires exactly the GitHub read:user scope")
	}
	secret, err := os.ReadFile(cfg.ClientSecretFile)
	if err != nil || len(secret) == 0 {
		return nil, errors.New("OIDC client secret file is unavailable or empty")
	}
	client := &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
			ForceAttemptHTTP2:   true,
			TLSHandshakeTimeout: 5 * time.Second,
			IdleConnTimeout:     30 * time.Second,
		},
	}
	model, err := newChatModel(cfg.Model, client)
	if err != nil {
		return nil, err
	}
	identity, err := sdk.NewClient(sdk.WithEndpoint(cfg.IdentityEndpoint), sdk.WithHTTPClient(client), sdk.WithAgentTokenSource(sdk.FileAgentTokenSource(cfg.AgentTokenFile)))
	if err != nil {
		return nil, err
	}
	var doc struct {
		Issuer        string `json:"issuer"`
		Authorization string `json:"authorization_endpoint"`
		Token         string `json:"token_endpoint"`
		JWKS          string `json:"jwks_uri"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.Issuer+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, errors.New("could not create OIDC discovery request")
	}
	if err := fetchJSON(client, req, &doc); err != nil {
		client.CloseIdleConnections()
		return nil, errors.New("could not load the OIDC discovery document")
	}
	if doc.Issuer != cfg.Issuer {
		client.CloseIdleConnections()
		return nil, errors.New("OIDC discovery issuer does not match configuration")
	}
	for _, endpoint := range []string{doc.Authorization, doc.Token, doc.JWKS} {
		u, err := httpsURL(endpoint)
		if err != nil || u.Host != issuer.Host {
			client.CloseIdleConnections()
			return nil, errors.New("OIDC endpoints must use the issuer HTTPS host and port")
		}
	}
	return &app{
		cfg: cfg, http: client, model: model, sdk: identity, jwks: doc.JWKS, ctx: ctx,
		logins: make(map[string]login), sessions: make(map[string]*session),
		oauth: &oauth2.Config{
			ClientID: cfg.ClientID, ClientSecret: string(secret), RedirectURL: cfg.Origin + "/oidc/callback",
			Scopes: []string{"openid", "profile"}, Endpoint: oauth2.Endpoint{AuthURL: doc.Authorization, TokenURL: doc.Token},
		},
	}, nil
}

func httpsURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("invalid HTTPS URL")
	}
	return u, nil
}

func fetchJSON(client *http.Client, req *http.Request, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("unexpected upstream HTTP status")
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if len(data) > limit {
		return errors.New("upstream response exceeds size limit")
	}
	return json.Unmarshal(data, out)
}

func (a *app) maintainSessions() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	defer a.http.CloseIdleConnections()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-ticker.C:
			a.mu.Lock()
			a.pruneLocked()
			a.mu.Unlock()
		}
	}
}

func (a *app) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", a.chatHome)
	mux.HandleFunc("GET /authorization-popup.js", serveAuthorizationPopup)
	mux.HandleFunc("GET /login", a.startLogin)
	mux.HandleFunc("GET /oidc/callback", a.callback)
	mux.HandleFunc("POST /chat", a.chat)
	mux.HandleFunc("POST /logout", a.logout)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		mux.ServeHTTP(w, r)
	})
}
