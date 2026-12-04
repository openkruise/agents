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
	"time"

	"k8s.io/client-go/transport"

	"github.com/openkruise/agents/pkg/identity/identityapi"
)

const (
	issueTimeout     = 10 * time.Second
	maxResponseBytes = 64 << 10
)

// Config uses certificates dedicated to the issuer connection. A zero Config
// leaves the client disabled; a partially configured client is an error.
type Config struct {
	URL, CAFile, CertFile, KeyFile string
}

func (c *Config) BindFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.URL, "agent-token-issuer-url", c.URL, "HTTPS origin of the Agent Token control-plane issuer")
	fs.StringVar(&c.CAFile, "agent-token-issuer-ca-file", c.CAFile, "CA bundle for the Agent Token issuer server certificate")
	fs.StringVar(&c.CertFile, "agent-token-issuer-client-cert-file", c.CertFile, "Dedicated control-plane client certificate for the Agent Token issuer")
	fs.StringVar(&c.KeyFile, "agent-token-issuer-client-key-file", c.KeyFile, "Private key for the Agent Token issuer client certificate")
}

type Client struct {
	endpoint string
	http     *http.Client
}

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
		return nil, fmt.Errorf("agent token issuer requires dedicated CA, client certificate and key files")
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
	u.Path, u.RawPath = identityapi.IssueAgentTokenPath, ""
	return &Client{endpoint: u.String(), http: h}, nil
}

func (c *Client) Issue(ctx context.Context, binding identityapi.IssueAgentTokenRequest) (identityapi.IssueAgentTokenResponse, error) {
	var result identityapi.IssueAgentTokenResponse
	if binding.Namespace == "" || binding.SandboxName == "" || binding.SandboxUID == "" {
		return result, fmt.Errorf("agent token issuance requires a namespace, sandbox name and UID")
	}
	body, err := json.Marshal(binding)
	if err != nil {
		return result, fmt.Errorf("encode agent token binding: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, issueTimeout)
	defer cancel()
	// The informer may lag a Sandbox creation. Only retry the issuer's
	// temporary-unavailability response, within the same deadline.
	for attempt := 0; ; attempt++ {
		result, status, err := c.issue(ctx, body)
		if status != http.StatusServiceUnavailable || attempt == 3 {
			return result, err
		}
		timer := time.NewTimer(time.Duration(1<<attempt) * 200 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return result, fmt.Errorf("wait for agent token issuer: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

func (c *Client) issue(ctx context.Context, body []byte) (identityapi.IssueAgentTokenResponse, int, error) {
	var result identityapi.IssueAgentTokenResponse
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return result, 0, fmt.Errorf("build agent token issuer request: %w", err)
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
	if err != nil || len(data) > maxResponseBytes || json.Unmarshal(data, &result) != nil ||
		result.AgentToken == "" || !result.ExpiresAt.After(time.Now()) {
		return identityapi.IssueAgentTokenResponse{}, resp.StatusCode, fmt.Errorf("agent token issuer returned an invalid response")
	}
	return result, resp.StatusCode, nil
}
