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

// Package issuerclient calls the Agent Token issuer over control-plane mTLS.
package issuerclient

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"k8s.io/client-go/transport"

	"github.com/openkruise/agents/pkg/identity/identityapi"
)

const (
	issueTimeout         = 10 * time.Second
	maxResponseBytes     = 64 << 10
	managedActionHeader  = "X-Api-Action-Name"
	managedIssueAction   = "GetIdentityToken"
	managedRefreshAction = "RefreshToken"
)

// Config uses certificates dedicated to the issuer connection. A zero Config
// leaves the client disabled; a partially configured client is an error.
type Config struct {
	URL, CAFile, CertFile, KeyFile, BearerTokenFile string
}

func (c *Config) BindFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.URL, "agent-token-issuer-url", c.URL, "HTTPS origin of the Agent Token control-plane issuer")
	fs.StringVar(&c.CAFile, "agent-token-issuer-ca-file", c.CAFile, "CA bundle for the Agent Token issuer server certificate")
	fs.StringVar(&c.CertFile, "agent-token-issuer-client-cert-file", c.CertFile, "Dedicated control-plane client certificate for the Agent Token issuer")
	fs.StringVar(&c.KeyFile, "agent-token-issuer-client-key-file", c.KeyFile, "Private key for the Agent Token issuer client certificate")
	fs.StringVar(&c.BearerTokenFile, "agent-token-issuer-bearer-token-file", c.BearerTokenFile, "Projected control-plane ServiceAccount token file for the managed Agent Token issuer; omit for the mTLS-only community issuer")
}

type Client struct {
	origin          string
	http            *http.Client
	bearerTokenFile string
	pairs           *ttlcache.Cache[workloadKey, identityapi.IssueAgentTokenResponse]
}

type workloadKey struct {
	request identityapi.IssueAgentTokenRequest
	podUID  string
}

const maxCachedPairs = 4096

func New(c Config) (*Client, error) {
	if c == (Config{}) {
		return nil, nil
	}
	u, err := url.Parse(c.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		(u.EscapedPath() != "" && u.EscapedPath() != "/") || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("agent token issuer URL must be an HTTPS origin")
	}
	if c.CAFile == "" || c.CertFile == "" || c.KeyFile == "" {
		return nil, fmt.Errorf("agent token issuer requires dedicated TLS files")
	}
	if c.BearerTokenFile != "" {
		if _, err := readBearer(c.BearerTokenFile); err != nil {
			return nil, err
		}
	}
	tlsCfg, err := transport.TLSConfigFor(&transport.Config{TLS: transport.TLSConfig{
		CAFile: c.CAFile, CertFile: c.CertFile, KeyFile: c.KeyFile,
	}})
	if err != nil {
		return nil, fmt.Errorf("load agent token issuer TLS configuration: %w", err)
	}
	if tlsCfg.RootCAs == nil || tlsCfg.RootCAs.Equal(x509.NewCertPool()) {
		return nil, fmt.Errorf("agent token issuer CA bundle is empty")
	}
	cert, err := tlsCfg.GetClientCertificate(nil)
	if err != nil {
		return nil, fmt.Errorf("load agent token issuer client certificate: %w", err)
	}
	now := time.Now()
	if cert.Leaf == nil || now.Before(cert.Leaf.NotBefore) || !now.Before(cert.Leaf.NotAfter) {
		return nil, fmt.Errorf("agent token issuer client certificate is not currently valid")
	}
	// Do not use environment proxies or forward the credential on redirects.
	// Client-go reloads the client key pair for new connections; CA changes
	// require a restart to establish the new trust bundle.
	dialer := &net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}
	h := &http.Client{
		Timeout:       issueTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext: dialer.DialContext, TLSClientConfig: tlsCfg, ForceAttemptHTTP2: true,
			TLSHandshakeTimeout: 4 * time.Second, IdleConnTimeout: 30 * time.Second,
			MaxIdleConnsPerHost: 8, MaxResponseHeaderBytes: 32 << 10,
		},
	}
	u.Path, u.RawPath = "", ""
	result := &Client{origin: u.String(), http: h, bearerTokenFile: c.BearerTokenFile}
	if c.BearerTokenFile != "" {
		result.pairs = ttlcache.New(
			ttlcache.WithCapacity[workloadKey, identityapi.IssueAgentTokenResponse](maxCachedPairs),
			ttlcache.WithDisableTouchOnHit[workloadKey, identityapi.IssueAgentTokenResponse](),
		)
	}
	return result, nil
}

// Issue always requests fresh issuance from the community issuer. The managed
// issuer can renew a cached binding; its token pair never reaches the runtime.
func (c *Client) Issue(ctx context.Context, binding identityapi.IssueAgentTokenRequest, podUID string, renew bool) (identityapi.IssueAgentTokenResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, issueTimeout)
	defer cancel()
	if c.bearerTokenFile == "" {
		result, _, err := c.call(ctx, identityapi.IssueAgentTokenPath, "", binding)
		return result, err
	}

	key := workloadKey{request: binding, podUID: podUID}
	if renew && podUID != "" {
		if cached := c.pairs.Get(key); cached != nil {
			pair := cached.Value()
			result, status, err := c.call(ctx, "/", managedRefreshAction, identityapi.RefreshAgentTokenRequest{
				AccessToken: pair.AccessToken, RefreshToken: pair.RefreshToken,
			})
			if err == nil {
				c.cachePair(key, result)
				return result, nil
			}
			if status != http.StatusUnauthorized {
				return result, err
			}
		}
	}
	result, _, err := c.call(ctx, "/", managedIssueAction, binding)
	if err == nil && podUID != "" {
		c.cachePair(key, result)
	}
	return result, err
}

func (c *Client) cachePair(key workloadKey, pair identityapi.IssueAgentTokenResponse) {
	now := time.Now()
	ttl := min(pair.AccessTokenExpiration.Sub(now), pair.RefreshTokenExpiration.Sub(now))
	if ttl > 0 {
		c.pairs.DeleteExpired()
		c.pairs.Set(key, pair, ttl)
	}
}

func (c *Client) call(ctx context.Context, path, managedAction string, request any) (identityapi.IssueAgentTokenResponse, int, error) {
	var result identityapi.IssueAgentTokenResponse
	body, err := json.Marshal(request)
	if err != nil {
		return result, 0, fmt.Errorf("encode agent token request: %w", err)
	}
	// The informer may lag Pod creation. Retry only temporary unavailability.
	for attempt := 0; ; attempt++ {
		result, status, err := c.request(ctx, path, managedAction, body)
		if status != http.StatusServiceUnavailable || attempt == 3 {
			return result, status, err
		}
		timer := time.NewTimer(time.Duration(1<<attempt) * 200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, 0, fmt.Errorf("wait for agent token issuer: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

func readBearer(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read agent token issuer ServiceAccount credential: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" || len(token) > 16<<10 || strings.ContainsAny(token, " \t\r\n,") {
		return "", fmt.Errorf("invalid agent token issuer ServiceAccount credential file")
	}
	return token, nil
}

func (c *Client) request(ctx context.Context, path, managedAction string, body []byte) (identityapi.IssueAgentTokenResponse, int, error) {
	var result identityapi.IssueAgentTokenResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.origin+path, bytes.NewReader(body))
	if err != nil {
		return result, 0, fmt.Errorf("build agent token issuer request: %w", err)
	}
	if c.bearerTokenFile != "" {
		// Reopen the projected file so kubelet can rotate its short-lived credential.
		bearer, err := readBearer(c.bearerTokenFile)
		if err != nil {
			return result, 0, err
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set(managedActionHeader, managedAction)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return result, 0, fmt.Errorf("call agent token issuer: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result, resp.StatusCode, fmt.Errorf("agent token issuer returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	now := time.Now()
	if err != nil || len(data) > maxResponseBytes || json.Unmarshal(data, &result) != nil ||
		result.AccessToken == "" || !result.AccessTokenExpiration.After(now) ||
		(c.bearerTokenFile != "" && (result.RefreshToken == "" || result.SandboxClientID == "" || !result.RefreshTokenExpiration.After(now))) {
		return identityapi.IssueAgentTokenResponse{}, resp.StatusCode, fmt.Errorf("agent token issuer returned an invalid response")
	}
	return result, resp.StatusCode, nil
}
