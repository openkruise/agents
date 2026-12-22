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

// Package sdk lets a Sandbox application request user-delegated credentials.
package sdk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/openkruise/agents/pkg/identity/identityapi"
)

const (
	maxTokenSize    = 16 << 10
	maxResponseSize = 64 << 10
	principalMargin = 30 * time.Second
	requestTimeout  = 30 * time.Second
	tokenCacheLimit = 1024
)

// AgentTokenSource returns the current workload credential.
type AgentTokenSource interface {
	AgentToken(context.Context) (identityapi.Sensitive, error)
}

// FileAgentTokenSource reads the current token on every call. An empty path
// selects the standard Sandbox credential file.
type FileAgentTokenSource string

func (f FileAgentTokenSource) AgentToken(ctx context.Context) (identityapi.Sensitive, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	path := string(f)
	if path == "" {
		path = identityapi.AgentTokenFile
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open Agent Token file: %w", err)
	}
	defer file.Close()
	buf, err := io.ReadAll(io.LimitReader(file, maxTokenSize+1))
	if err != nil {
		return "", fmt.Errorf("read Agent Token file: %w", err)
	}
	value := strings.TrimSpace(string(buf))
	if len(buf) > maxTokenSize || value == "" || strings.ContainsAny(value, " \t\r\n") {
		return "", errors.New("Agent Token file does not contain a single token")
	}
	return identityapi.Sensitive(value), nil
}

// UserSession contains the current web application's authenticated session.
// ID must identify the session rather than just the user.
type UserSession struct {
	ID      string                `json:"-"`
	IDToken identityapi.Sensitive `json:"-"`
}

type userSessionKey struct{}

// WithUserSession binds the authenticated user to this call chain.
func WithUserSession(ctx context.Context, session UserSession) context.Context {
	return context.WithValue(ctx, userSessionKey{}, session)
}

type ResultKind string

const (
	TokenReady            ResultKind = "ready"
	AuthorizationRequired ResultKind = "authorization_required"
)

type ResourceResult struct {
	Kind             ResultKind
	AccessToken      identityapi.Sensitive
	TokenType        string
	GrantedScopes    []string
	ExpiresAt        *time.Time
	AuthorizationURL identityapi.Sensitive
	RequestID        string
	pending          *pendingAuthorization
}

// ResponseError exposes the identity service's status and correlation ID,
// without embedding upstream-generated response text.
type ResponseError struct {
	Status    int
	RequestID string
}

func (e *ResponseError) Error() string {
	return fmt.Sprintf("identity service returned HTTP %d", e.Status)
}

var ErrAuthorizationExpired = errors.New("identity authorization window expired")

type clientConfig struct {
	endpoint string
	source   AgentTokenSource
	http     *http.Client
}

type Option func(*clientConfig)

func WithEndpoint(endpoint string) Option { return func(c *clientConfig) { c.endpoint = endpoint } }
func WithAgentTokenSource(source AgentTokenSource) Option {
	return func(c *clientConfig) { c.source = source }
}

// WithHTTPClient allows configuring a transport with additional trusted CAs.
// The SDK still forbids redirects and applies a bounded request timeout.
func WithHTTPClient(client *http.Client) Option { return func(c *clientConfig) { c.http = client } }

// Client is concurrency-safe. Callers provide the user session separately on
// each request; the client never holds a mutable current user.
type Client struct {
	endpoint string
	source   AgentTokenSource
	http     *http.Client
	flights  singleflight.Group
	mu       sync.Mutex
	cache    map[principalKey]*identityapi.ExchangePrincipalTokenResponse
}

type principalKey struct {
	session  [sha256.Size]byte
	user     [sha256.Size]byte
	workload [sha256.Size]byte
}

type pendingAuthorization struct {
	key       principalKey
	digest    [sha256.Size]byte
	expiresAt time.Time
	state     [sha256.Size]byte
	request   identityapi.GetResourceOAuth2TokenRequest
}

func (k principalKey) flightKey() string {
	return hex.EncodeToString(k.session[:]) + hex.EncodeToString(k.user[:]) + hex.EncodeToString(k.workload[:])
}

func NewClient(options ...Option) (*Client, error) {
	cfg := clientConfig{source: FileAgentTokenSource(""), http: &http.Client{}}
	for _, option := range options {
		if option != nil {
			option(&cfg)
		}
	}
	u, err := url.Parse(cfg.endpoint)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.Opaque != "" || (u.EscapedPath() != "" && u.EscapedPath() != "/") || cfg.source == nil || cfg.http == nil {
		return nil, errors.New("identity client requires an HTTPS origin, Agent Token source and HTTP client")
	}
	outbound := *cfg.http
	outbound.Jar = nil
	outbound.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if outbound.Timeout <= 0 || outbound.Timeout > requestTimeout {
		outbound.Timeout = requestTimeout
	}
	return &Client{
		endpoint: u.Scheme + "://" + u.Host, source: cfg.source, http: &outbound,
		cache: make(map[principalKey]*identityapi.ExchangePrincipalTokenResponse),
	}, nil
}

// ClearUserSession discards cached tokens for a logged-out application session.
// It does not revoke issued tokens; the application must stop passing that session.
func (c *Client) ClearUserSession(id string) {
	key := sha256.Sum256([]byte(id))
	c.mu.Lock()
	defer c.mu.Unlock()
	for saved := range c.cache {
		if saved.session == key {
			delete(c.cache, saved)
			c.flights.Forget(saved.flightKey())
		}
	}
}

func (c *Client) GetResourceOAuth2Token(ctx context.Context, provider string, scopes ...string) (*ResourceResult, error) {
	session, ok := ctx.Value(userSessionKey{}).(UserSession)
	if !ok || session.ID == "" || session.IDToken == "" {
		return nil, errors.New("identity request requires an authenticated user session")
	}
	if provider == "" {
		return nil, errors.New("identity request requires a credential provider")
	}
	body := identityapi.GetResourceOAuth2TokenRequest{CredentialProviderName: provider, RequestedScopes: scopes}
	for attempt := 0; attempt < 2; attempt++ {
		agentToken, err := c.source.AgentToken(ctx)
		if err != nil {
			return nil, err
		}
		key := principalKey{
			session: sha256.Sum256([]byte(session.ID)), user: sha256.Sum256([]byte(session.IDToken)),
			workload: sha256.Sum256([]byte(agentToken)),
		}
		principal, err := c.principal(ctx, key, session.IDToken, agentToken)
		if err != nil {
			return nil, err
		}
		result, err := c.getResource(ctx, principal, body)
		if err == nil {
			if result.Kind == AuthorizationRequired {
				result.pending = &pendingAuthorization{
					key: key, digest: sha256.Sum256([]byte(principal)), expiresAt: *result.ExpiresAt,
					request: identityapi.GetResourceOAuth2TokenRequest{CredentialProviderName: provider, RequestedScopes: slices.Clone(scopes)},
				}
				u, _ := url.Parse(string(result.AuthorizationURL)) // getResource already validated the URL.
				if q, err := url.ParseQuery(u.RawQuery); err == nil && len(q["state"]) == 1 && q.Get("state") != "" {
					result.pending.state = sha256.Sum256([]byte(q.Get("state")))
				}
			}
			return result, nil
		}
		var response *ResponseError
		if attempt != 0 || !errors.As(err, &response) || response.Status != http.StatusUnauthorized {
			return nil, err
		}
		c.mu.Lock()
		if cached := c.cache[key]; cached != nil && cached.PrincipalToken == principal {
			delete(c.cache, key)
			c.flights.Forget(key.flightKey())
		}
		c.mu.Unlock()
	}
	return nil, errors.New("identity retry exhausted")
}

func (c *Client) principal(ctx context.Context, key principalKey, idToken, agentToken identityapi.Sensitive) (identityapi.Sensitive, error) {
	c.mu.Lock()
	record := c.cache[key]
	if record != nil && record.PrincipalToken != "" && time.Until(record.ExpiresAt) > principalMargin {
		token := record.PrincipalToken
		c.mu.Unlock()
		return token, nil
	}
	if record == nil {
		if len(c.cache) >= tokenCacheLimit {
			for k, v := range c.cache {
				if time.Until(v.ExpiresAt) <= principalMargin || k.session == key.session {
					delete(c.cache, k)
					c.flights.Forget(k.flightKey())
				}
			}
			if len(c.cache) >= tokenCacheLimit {
				for k := range c.cache {
					delete(c.cache, k)
					c.flights.Forget(k.flightKey())
					break
				}
			}
		}
		record = &identityapi.ExchangePrincipalTokenResponse{}
		c.cache[key] = record
	}
	flight := c.flights.DoChan(key.flightKey(), func() (any, error) {
		exchangeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
		defer cancel()
		var reply identityapi.ExchangePrincipalTokenResponse
		if err := c.post(exchangeCtx, identityapi.ExchangePrincipalTokenPath, agentToken,
			identityapi.ExchangePrincipalTokenRequest{IDToken: idToken}, &reply); err != nil {
			return nil, err
		}
		if reply.PrincipalToken == "" || !reply.ExpiresAt.After(time.Now()) {
			return nil, errors.New("identity exchange returned an invalid Principal Token")
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.cache[key] == record {
			*record = reply
		}
		return reply.PrincipalToken, nil
	})
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case result := <-flight:
		if result.Err != nil {
			return "", result.Err
		}
		return result.Val.(identityapi.Sensitive), nil
	}
}

// CompleteResourceOAuth2Authorization submits a browser continuation from the
// application's backend. Keep required server-side and use the same authenticated
// session and SDK client that started the request. Completion never mints a token.
func (c *Client) CompleteResourceOAuth2Authorization(ctx context.Context, required *ResourceResult, state, completion identityapi.Sensitive) error {
	if required == nil || required.Kind != AuthorizationRequired || !required.pending.matchesSession(ctx) {
		return errors.New("completion requires the original authorization result and user session")
	}
	pending := required.pending
	if state == "" || sha256.Sum256([]byte(state)) != pending.state || completion == "" || len(completion) > 6144 {
		return errors.New("invalid authorization completion")
	}
	ctx, cancel := context.WithDeadline(ctx, pending.expiresAt)
	defer cancel()
	if err := waitContextError(ctx, pending.expiresAt); err != nil {
		return err
	}
	principal, err := c.originalPrincipal(pending)
	if err != nil {
		return err
	}
	var reply identityapi.CompleteResourceOAuth2AuthorizationResponse
	if err := c.post(ctx, identityapi.CompleteResourceOAuth2AuthorizationPath, principal,
		identityapi.CompleteResourceOAuth2AuthorizationRequest{State: state, Completion: completion}, &reply); err != nil {
		return err
	}
	if reply.RequestID == "" {
		return errors.New("identity service returned an invalid completion result")
	}
	return nil
}

func (p *pendingAuthorization) matchesSession(ctx context.Context) bool {
	session, ok := ctx.Value(userSessionKey{}).(UserSession)
	return p != nil && ok && p.key.session == sha256.Sum256([]byte(session.ID)) && p.key.user == sha256.Sum256([]byte(session.IDToken))
}

func (c *Client) originalPrincipal(p *pendingAuthorization) (identityapi.Sensitive, error) {
	c.mu.Lock()
	var cached identityapi.ExchangePrincipalTokenResponse
	if record := c.cache[p.key]; record != nil {
		cached = *record
	}
	c.mu.Unlock()
	if cached.PrincipalToken == "" || !cached.ExpiresAt.After(time.Now()) || sha256.Sum256([]byte(cached.PrincipalToken)) != p.digest {
		return "", errors.New("original Principal Token is unavailable; start a new resource request")
	}
	return cached.PrincipalToken, nil
}

// WaitForResourceOAuth2Token polls with the same Principal Token that created
// required. Use the original result, session, provider and scopes. If the
// principal is no longer available, start a new request explicitly.
func (c *Client) WaitForResourceOAuth2Token(ctx context.Context, provider string, required *ResourceResult, scopes ...string) (*ResourceResult, error) {
	if required == nil || required.Kind != AuthorizationRequired || required.ExpiresAt == nil {
		return nil, errors.New("wait requires an authorization result with an expiry")
	}
	deadline := *required.ExpiresAt
	pending := required.pending
	if pending != nil && pending.expiresAt.Before(deadline) {
		deadline = pending.expiresAt
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := waitContextError(ctx, deadline); err != nil {
		return nil, err
	}
	if !pending.matchesSession(ctx) || provider != pending.request.CredentialProviderName ||
		!slices.Equal(scopes, pending.request.RequestedScopes) {
		return nil, errors.New("wait requires the original authorization result, user session, provider and scopes")
	}
	for backoff := 500 * time.Millisecond; ; backoff = min(backoff*2, 5*time.Second) {
		delay := backoff + time.Duration(rand.Int64N(int64(backoff/4)))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, waitContextError(ctx, deadline)
		case <-timer.C:
		}
		if err := waitContextError(ctx, deadline); err != nil {
			return nil, err
		}
		principal, err := c.originalPrincipal(pending)
		if err != nil {
			return nil, err
		}
		result, err := c.getResource(ctx, principal, pending.request)
		if err == nil {
			if result.Kind == TokenReady {
				return result, nil
			}
			continue
		}
		if err := waitContextError(ctx, deadline); err != nil {
			return nil, err
		}
		var response *ResponseError
		if !errors.As(err, &response) || (response.Status != http.StatusTooManyRequests && response.Status != http.StatusServiceUnavailable) {
			return nil, err
		}
	}
}

func waitContextError(ctx context.Context, deadline time.Time) error {
	err := ctx.Err()
	if errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(deadline) {
		return ErrAuthorizationExpired
	}
	return err
}

func (c *Client) getResource(ctx context.Context, principal identityapi.Sensitive, body identityapi.GetResourceOAuth2TokenRequest) (*ResourceResult, error) {
	var reply identityapi.GetResourceOAuth2TokenResponse
	if err := c.post(ctx, identityapi.GetResourceOAuth2TokenPath, principal, body, &reply); err != nil {
		return nil, err
	}
	return decodeResourceReply(reply)
}

func (c *Client) post(ctx context.Context, path string, token identityapi.Sensitive, body, out any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return errors.New("could not encode identity request")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint+path, bytes.NewReader(encoded))
	if err != nil {
		return errors.New("could not create identity request")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+string(token))
	response, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("identity service request failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return &ResponseError{Status: response.StatusCode, RequestID: response.Header.Get("X-Request-ID")}
	}
	buf, err := io.ReadAll(io.LimitReader(response.Body, maxResponseSize+1))
	if err != nil || len(buf) > maxResponseSize || json.Unmarshal(buf, out) != nil {
		return errors.New("identity service returned an invalid response")
	}
	return nil
}

func decodeResourceReply(reply identityapi.GetResourceOAuth2TokenResponse) (*ResourceResult, error) {
	switch {
	case reply.Ready != nil && reply.AuthorizationRequired == nil:
		token := reply.Ready
		if token.AccessToken == "" || !strings.EqualFold(token.TokenType, "Bearer") || (token.ExpiresAt != nil && !token.ExpiresAt.After(time.Now())) {
			break
		}
		return &ResourceResult{Kind: TokenReady, AccessToken: token.AccessToken, TokenType: token.TokenType,
			ExpiresAt: token.ExpiresAt, GrantedScopes: token.GrantedScopes, RequestID: reply.RequestID}, nil
	case reply.Ready == nil && reply.AuthorizationRequired != nil:
		auth := reply.AuthorizationRequired
		u, err := url.Parse(string(auth.AuthorizationURL))
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || auth.ExpiresAt.IsZero() {
			break
		}
		return &ResourceResult{Kind: AuthorizationRequired, AuthorizationURL: auth.AuthorizationURL,
			ExpiresAt: &auth.ExpiresAt, RequestID: reply.RequestID}, nil
	}
	return nil, errors.New("identity service returned an invalid resource result")
}
