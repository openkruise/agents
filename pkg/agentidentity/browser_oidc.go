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
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"golang.org/x/oauth2"

	"github.com/openkruise/agents/pkg/identity/authzcode"
	"github.com/openkruise/agents/pkg/identity/oidc"
)

const (
	browserStartPath    = "/oauth2/start"
	browserCallbackPath = "/oauth2/browser-callback"
)

var errBrowserIdentity = errors.New("browser identity could not be verified")

type browserClientConfig struct {
	Issuer           string   `json:"issuer"`
	ClientID         string   `json:"clientId"`
	ClientSecretFile string   `json:"clientSecretFile"`
	PrivateCIDRs     []string `json:"privateCIDRs,omitempty"`
}

type browserClient struct {
	issuer  string
	address string
	config  *oauth2.Config
	client  *http.Client
	keys    *jwksCache
}

type browserDiscovery struct {
	Issuer   string `json:"issuer"`
	AuthURL  string `json:"authorization_endpoint"`
	TokenURL string `json:"token_endpoint"`
	JWKSURI  string `json:"jwks_uri"`
}

func readBrowserClientConfigs(path string) ([]browserClientConfig, error) {
	data, err := readOAuthFile(path)
	if err != nil {
		return nil, fmt.Errorf("read browser OIDC config: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var configs []browserClientConfig
	if err := decoder.Decode(&configs); err != nil || len(configs) == 0 || len(configs) > 32 {
		return nil, errors.New("browser OIDC config must be a non-empty JSON array of at most 32 clients")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing data in browser OIDC config")
	}
	return configs, nil
}

func (cfg browserClientConfig) outbound() (*http.Client, string, error) {
	u, err := parseOAuthURL(cfg.Issuer)
	if err != nil {
		return nil, "", err
	}
	private := make([]netip.Prefix, 0, len(cfg.PrivateCIDRs))
	for _, raw := range cfg.PrivateCIDRs {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil || prefix.Bits() == 0 {
			return nil, "", errors.New("browser OIDC privateCIDRs must contain explicit IP prefixes")
		}
		private = append(private, prefix.Masked())
	}
	address := oauthAddress(u)
	return oauthOutbound([]string{address}, private), address, nil
}

func (cfg browserClientConfig) discoveryURL() string {
	return strings.TrimRight(cfg.Issuer, "/") + oidc.WellKnownPath
}

func loadBrowserClients(path, redirectURL string) (map[string]*browserClient, error) {
	configs, err := readBrowserClientConfigs(path)
	if err != nil {
		return nil, err
	}
	clients := make(map[string]*browserClient, len(configs))
	for _, cfg := range configs {
		outbound, address, err := cfg.outbound()
		if err != nil {
			return nil, err
		}
		if cfg.ClientID == "" || cfg.ClientSecretFile == "" || clients[cfg.Issuer] != nil {
			return nil, errors.New("browser OIDC client has duplicate issuer or missing credentials")
		}
		secret, err := readOAuthFile(cfg.ClientSecretFile)
		if err != nil {
			return nil, fmt.Errorf("read browser OIDC client secret: %w", err)
		}
		value := strings.TrimSpace(string(secret))
		if value == "" {
			return nil, errors.New("browser OIDC client secret is empty")
		}
		keys := newJWKSCache()
		keys.httpClient = outbound
		clients[cfg.Issuer] = &browserClient{
			issuer: cfg.Issuer, address: address, client: outbound, keys: keys,
			config: &oauth2.Config{ClientID: cfg.ClientID, ClientSecret: value, RedirectURL: redirectURL, Scopes: []string{"openid"}},
		}
	}
	return clients, nil
}

func readOAuthFile(path string) ([]byte, error) {
	const maxFile = 64 << 10
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxFile+1))
	if err == nil && len(data) > maxFile {
		return nil, errors.New("OAuth configuration file is too large")
	}
	return data, err
}

func (c *browserClient) discover(ctx context.Context) (browserDiscovery, error) {
	const maxDiscovery = 64 << 10
	var doc browserDiscovery
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.issuer, "/")+oidc.WellKnownPath, nil)
	if err != nil {
		return doc, errBrowserIdentity
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return doc, errBrowserIdentity
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return doc, errBrowserIdentity
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscovery+1))
	if err != nil || len(data) > maxDiscovery || json.Unmarshal(data, &doc) != nil || doc.Issuer != c.issuer {
		return doc, errBrowserIdentity
	}
	for _, endpoint := range []string{doc.AuthURL, doc.TokenURL, doc.JWKSURI} {
		u, err := parseOAuthURL(endpoint)
		if err != nil || oauthAddress(u) != c.address {
			return doc, errBrowserIdentity
		}
	}
	return doc, nil
}

func (c *browserClient) oauth(doc browserDiscovery) *oauth2.Config {
	return &oauth2.Config{
		ClientID: c.config.ClientID, ClientSecret: c.config.ClientSecret, RedirectURL: c.config.RedirectURL, Scopes: c.config.Scopes,
		Endpoint: oauth2.Endpoint{AuthURL: doc.AuthURL, TokenURL: doc.TokenURL, AuthStyle: oauth2.AuthStyleInHeader},
	}
}

func (c *browserClient) verifyCode(ctx context.Context, doc browserDiscovery, code string, verifier authzcode.Verifier, nonce string) (string, error) {
	token, err := c.oauth(doc).Exchange(context.WithValue(ctx, oauth2.HTTPClient, c.client), code, oauth2.VerifierOption(string(verifier)))
	if err != nil {
		return "", errBrowserIdentity
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok || len(raw) > maxExchangeRequestBodySize {
		return "", errBrowserIdentity
	}
	parsed, err := jwt.ParseSigned(raw, oidc.SignatureAlgorithms)
	if err != nil || len(parsed.Headers) != 1 {
		return "", errBrowserIdentity
	}
	key, err := c.keys.keyFor(ctx, doc.JWKSURI, parsed.Headers[0])
	if err != nil {
		return "", errBrowserIdentity
	}
	var claims jwt.Claims
	var extra struct {
		Nonce string `json:"nonce"`
		AZP   string `json:"azp"`
	}
	id := c.config.ClientID
	if parsed.Claims(key.Key, &claims, &extra) != nil || claims.Expiry == nil || claims.IssuedAt == nil ||
		claims.Subject == "" || !slices.Contains(claims.Audience, id) ||
		((len(claims.Audience) > 1 || extra.AZP != "") && extra.AZP != id) || nonce == "" ||
		subtle.ConstantTimeCompare([]byte(nonce), []byte(extra.Nonce)) != 1 ||
		claims.ValidateWithLeeway(jwt.Expected{Issuer: c.issuer, Time: time.Now()}, oidc.DefaultClockSkew) != nil {
		return "", errBrowserIdentity
	}
	return claims.Subject, nil
}
