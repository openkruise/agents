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
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/openkruise/agents/pkg/identity/authzcode"
)

const (
	githubOrigin = "https://github.com"
	githubAuth   = githubOrigin + "/login/oauth/authorize"
	githubToken  = githubOrigin + "/login/oauth/access_token"
	githubUser   = "https://api.github.com/user"
)

var ErrScopeNotAllowed = errors.New("credential: scope is not allowed")
var ErrGitHubUnavailable = errors.New("credential: GitHub is unavailable")

// GitHubConfig returns the identity of the current GitHub client configuration.
func (p *Provider) GitHubConfig() (uid, fingerprint, callback string, err error) {
	if p.issuer != githubOrigin || p.config.Endpoint.AuthURL != githubAuth || p.config.Endpoint.TokenURL != githubToken ||
		p.uid == "" || p.callbackURL == "" || len(p.scopes) == 0 {
		return "", "", "", ErrProviderNotReady
	}
	return p.uid, p.fingerprint, p.callbackURL, nil
}

// RequestScopes canonicalizes requested scopes within the provider's exact
// allowlist. Scope implication is used for checking grants, not for widening an
// operator's list of scopes that an agent may request.
func (p *Provider) RequestScopes(requested []string) ([]string, error) {
	if len(requested) == 0 {
		requested = p.scopes
	}
	if len(requested) == 0 || len(requested) > 32 {
		return nil, ErrScopeNotAllowed
	}
	for _, scope := range requested {
		if len(scope) == 0 || len(scope) > 256 || strings.ContainsAny(scope, " ,\t\r\n") || !slices.Contains(p.scopes, scope) {
			return nil, ErrScopeNotAllowed
		}
	}
	out := slices.Clone(requested)
	slices.Sort(out)
	return slices.Compact(out), nil
}

// GitHubAuthorizationURL builds the consent URL for a code flow with PKCE.
func (p *Provider) GitHubAuthorizationURL(state authzcode.State, verifier authzcode.Verifier, scopes []string) string {
	cfg := p.githubFlowConfig(scopes)
	return cfg.AuthCodeURL(string(state), oauth2.S256ChallengeOption(string(verifier)))
}

// ExchangeGitHubCode exchanges one code without returning provider response
// text, which may include secrets or a reflected request.
func (p *Provider) ExchangeGitHubCode(ctx context.Context, outbound *http.Client, code string, verifier authzcode.Verifier) (*oauth2.Token, error) {
	if _, _, _, err := p.GitHubConfig(); err != nil {
		return nil, err
	}
	if outbound == nil || code == "" || verifier == "" {
		return nil, ErrGitHubUnavailable
	}
	cfg := p.githubFlowConfig(nil)
	client := *outbound
	transport := &githubExchangeTransport{base: client.Transport}
	if transport.base == nil {
		transport.base = http.DefaultTransport
	}
	client.Transport = transport
	started := time.Now()
	token, err := cfg.Exchange(context.WithValue(ctx, oauth2.HTTPClient, &client), code, oauth2.VerifierOption(string(verifier)))
	if err != nil || token == nil || token.AccessToken == "" || !strings.EqualFold(token.Type(), "Bearer") {
		return nil, &GitHubCodeExchangeError{
			Reason: githubCodeExchangeFailure(err), HTTPStatus: transport.status, Elapsed: time.Since(started),
		}
	}
	return token, nil
}

// GitHubCodeExchangeError contains only diagnostic fields safe to log.
// Never retain the upstream error, which may include OAuth credentials.
type GitHubCodeExchangeError struct {
	Reason     string
	HTTPStatus int
	Elapsed    time.Duration
}

func (*GitHubCodeExchangeError) Error() string { return ErrGitHubUnavailable.Error() }
func (*GitHubCodeExchangeError) Unwrap() error { return ErrGitHubUnavailable }

func githubCodeExchangeFailure(err error) string {
	var retrieve *oauth2.RetrieveError
	var requestErr *url.Error
	var networkErr net.Error
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	switch {
	case errors.As(err, &retrieve):
		switch retrieve.ErrorCode {
		case "incorrect_client_credentials", "redirect_uri_mismatch", "bad_verification_code", "unverified_user_email":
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
	case errors.As(err, &requestErr):
		return "transport_error"
	default:
		return "invalid_token_response"
	}
}

// githubExchangeTransport captures the status even when oauth2 cannot parse the response.
type githubExchangeTransport struct {
	base   http.RoundTripper
	status int
}

func (t *githubExchangeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(req)
	if res != nil {
		t.status = res.StatusCode
	}
	return res, err
}

func (p *Provider) githubFlowConfig(scopes []string) *oauth2.Config {
	// Do not copy oauth2.Config: it includes an auth-style cache and lock.
	return &oauth2.Config{
		ClientID: p.config.ClientID, ClientSecret: p.config.ClientSecret, Endpoint: p.config.Endpoint,
		RedirectURL: p.callbackURL, Scopes: scopes,
	}
}

// ProbeGitHubToken verifies the access token against the fixed /user endpoint.
// Only 401 is evidence that a previously stored token is no longer usable.
func ProbeGitHubToken(ctx context.Context, outbound *http.Client, accessToken string) (accountID string, scopes []string, err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, githubUser, nil)
	if err != nil {
		return "", nil, ErrGitHubUnavailable
	}
	request.Header.Set("Authorization", "Bearer "+accessToken)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := outbound.Do(request)
	if err != nil {
		return "", nil, ErrGitHubUnavailable
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return "", nil, ErrReauthorizationRequired
	case http.StatusOK:
	default:
		return "", nil, ErrGitHubUnavailable
	}
	var user struct {
		ID int64 `json:"id"`
	}
	const maxUserResponse = 64 << 10
	body, err := io.ReadAll(io.LimitReader(response.Body, maxUserResponse+1))
	if err != nil || len(body) > maxUserResponse || json.Unmarshal(body, &user) != nil || user.ID <= 0 {
		return "", nil, ErrGitHubUnavailable
	}
	scopes = strings.FieldsFunc(strings.Join(response.Header.Values("X-OAuth-Scopes"), ","), func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
	slices.Sort(scopes)
	return strconv.FormatInt(user.ID, 10), slices.Compact(scopes), nil
}

// GitHubScopesCover checks scope implications documented by GitHub. An unknown
// scope is only evidence for the identical scope, never for a name prefix.
func GitHubScopesCover(granted, required []string) bool {
	for _, want := range required {
		if !slices.ContainsFunc(granted, func(have string) bool { return githubImplies(have, want) }) {
			return false
		}
	}
	return true
}

func githubImplies(have, want string) bool {
	if have == want {
		return true
	}
	switch have {
	case "repo":
		return slices.Contains([]string{"repo:status", "repo_deployment", "public_repo", "repo:invite", "security_events"}, want)
	case "user":
		return slices.Contains([]string{"read:user", "user:email", "user:follow"}, want)
	case "admin:org", "admin:public_key", "admin:repo_hook", "admin:org_hook", "admin:gpg_key", "admin:ssh_signing_key":
		name := strings.TrimPrefix(have, "admin:")
		return want == "write:"+name || want == "read:"+name
	case "write:org", "write:public_key", "write:repo_hook", "write:gpg_key", "write:ssh_signing_key":
		return want == "read:"+strings.TrimPrefix(have, "write:")
	}
	return false
}
