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

package credential

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/openkruise/agents/pkg/identity/authzcode"
)

var ErrScopeNotAllowed = errors.New("credential: scope is not allowed")
var ErrOAuth2Unavailable = errors.New("credential: OAuth2 server is unavailable")

// OAuth2Config identifies the client configuration without exposing its secret.
func (p *Provider) OAuth2Config() (uid, fingerprint, callback string, err error) {
	if p.uid == "" || p.callbackURL == "" || p.issuer == "" || p.config.ClientID == "" ||
		p.config.Endpoint.AuthURL == "" || p.config.Endpoint.TokenURL == "" || len(p.scopes) == 0 {
		return "", "", "", ErrProviderNotReady
	}
	return p.uid, p.fingerprint, p.callbackURL, nil
}

// Issuer is the authorization server identifier expected in the callback.
func (p *Provider) Issuer() string { return p.issuer }

// Endpoints returns the authorization and token endpoints without any credentials.
func (p *Provider) Endpoints() (authorization, token string) {
	return p.config.Endpoint.AuthURL, p.config.Endpoint.TokenURL
}

// RequestScopes canonicalizes requested scopes within the provider's exact allowlist.
func (p *Provider) RequestScopes(requested []string) ([]string, error) {
	if len(requested) == 0 {
		requested = p.scopes
	}
	if !validScopes(requested) {
		return nil, ErrScopeNotAllowed
	}
	for _, scope := range requested {
		if !slices.Contains(p.scopes, scope) {
			return nil, ErrScopeNotAllowed
		}
	}
	return canonicalScopes(requested), nil
}

// TokenScopes reads the decoded scope. RFC 6749 lets the server omit it when
// unchanged from the request or original grant. Callers must reject scope
// values discarded by x/oauth2 before using this fallback.
func TokenScopes(token *oauth2.Token, unchanged []string) ([]string, error) {
	raw := token.Extra("scope")
	if raw == nil {
		return slices.Clone(unchanged), nil
	}
	value, ok := raw.(string)
	if !ok {
		return nil, ErrScopeNotAllowed
	}
	scopes := strings.Split(value, " ")
	if !validScopes(scopes) {
		return nil, ErrScopeNotAllowed
	}
	return canonicalScopes(scopes), nil
}

func validScopes(scopes []string) bool {
	if len(scopes) == 0 || len(scopes) > 32 {
		return false
	}
	for _, scope := range scopes {
		if len(scope) == 0 || len(scope) > 256 {
			return false
		}
		for i := range len(scope) {
			c := scope[i]
			if c < '!' || c > '~' || c == '"' || c == '\\' {
				return false
			}
		}
	}
	return true
}

func canonicalScopes(scopes []string) []string {
	out := slices.Clone(scopes)
	slices.Sort(out)
	return slices.Compact(out)
}

// AuthorizationURL builds the consent URL for a code flow with PKCE.
func (p *Provider) AuthorizationURL(state authzcode.State, verifier authzcode.Verifier, scopes []string) string {
	return p.flowConfig(scopes).AuthCodeURL(string(state), oauth2.S256ChallengeOption(string(verifier)))
}

// ExchangeCode exchanges one code without retaining upstream response text.
func (p *Provider) ExchangeCode(ctx context.Context, outbound *http.Client, code string, verifier authzcode.Verifier) (*oauth2.Token, error) {
	if _, _, _, err := p.OAuth2Config(); err != nil {
		return nil, err
	}
	if outbound == nil || code == "" || verifier == "" {
		return nil, ErrOAuth2Unavailable
	}
	client, response := captureTokenResponse(outbound)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	started := time.Now()
	token, err := p.flowConfig(nil).Exchange(context.WithValue(ctx, oauth2.HTTPClient, client), code, oauth2.VerifierOption(string(verifier)))
	if err != nil || token == nil || token.AccessToken == "" || !strings.EqualFold(token.TokenType, "Bearer") {
		return nil, &CodeExchangeError{
			Reason: codeExchangeFailure(err), HTTPStatus: response.status, Elapsed: time.Since(started),
		}
	}
	if response.scopeWasDiscarded(token) {
		return nil, ErrScopeNotAllowed
	}
	return token, nil
}

// CodeExchangeError contains only diagnostic fields safe to log. The upstream
// error can contain OAuth credentials and must not be retained.
type CodeExchangeError struct {
	Reason     string
	HTTPStatus int
	Elapsed    time.Duration
}

func (*CodeExchangeError) Error() string { return ErrOAuth2Unavailable.Error() }
func (*CodeExchangeError) Unwrap() error { return ErrOAuth2Unavailable }

func codeExchangeFailure(err error) string {
	var retrieve *oauth2.RetrieveError
	var requestErr *url.Error
	var networkErr net.Error
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	switch {
	case errors.As(err, &retrieve):
		switch retrieve.ErrorCode {
		case "invalid_request", "invalid_client", "invalid_grant", "unauthorized_client", "unsupported_grant_type", "invalid_scope":
			return retrieve.ErrorCode
		case "":
			return "upstream_http_error"
		default:
			return "oauth_error"
		}
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkErr) && networkErr.Timeout():
		return "timeout"
	case errors.As(err, &dnsErr):
		return "dns_error"
	case errors.As(err, &certErr):
		return "tls_certificate_error"
	case errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &requestErr):
		return "transport_error"
	default:
		return "invalid_token_response"
	}
}

// tokenResponseTransport is scoped to one exchange or refresh.
type tokenResponseTransport struct {
	base   http.RoundTripper
	status int
	body   bytes.Buffer
}

func captureTokenResponse(outbound *http.Client) (*http.Client, *tokenResponseTransport) {
	client := *outbound
	transport := &tokenResponseTransport{base: client.Transport}
	if transport.base == nil {
		transport.base = http.DefaultTransport
	}
	client.Transport = transport
	return &client, transport
}

func (t *tokenResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(req)
	if err != nil || res == nil {
		return res, err
	}
	t.status = res.StatusCode
	if t.status < 200 || t.status >= 300 || res.Body == nil {
		return res, nil
	}
	// Match x/oauth2's response formats, including when only the media type
	// part of the header parses successfully.
	mediaType, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err == nil || errors.Is(err, mime.ErrInvalidMediaParameter) {
		switch mediaType {
		case "application/x-www-form-urlencoded", "text/plain":
			return res, nil
		}
	}
	// Capture only the bytes x/oauth2 reads (bounded to 1 MiB), without
	// changing its body, error handling, or close behavior.
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(res.Body, &t.body), res.Body}
	return res, nil
}

// scopeWasDiscarded disambiguates nil from Extra: a present JSON scope,
// including explicit null, must not be treated as unchanged.
func (t *tokenResponseTransport) scopeWasDiscarded(token *oauth2.Token) bool {
	if t.body.Len() == 0 || token.Extra("scope") != nil {
		return false
	}
	var fields map[string]json.RawMessage
	err := json.Unmarshal(t.body.Bytes(), &fields)
	return err != nil || fields["scope"] != nil
}

func (p *Provider) flowConfig(scopes []string) *oauth2.Config {
	// Do not copy oauth2.Config: it includes an auth-style cache and lock.
	return &oauth2.Config{
		ClientID: p.config.ClientID, ClientSecret: p.config.ClientSecret, Endpoint: p.config.Endpoint,
		RedirectURL: p.callbackURL, Scopes: scopes,
	}
}
