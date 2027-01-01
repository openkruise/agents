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
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"
)

func parseOAuthURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Opaque != "" ||
		u.Fragment != "" || u.RawQuery != "" || u.ForceQuery {
		return nil, errors.New("expected an absolute HTTPS URL without query, fragment or user information")
	}
	return u, nil
}

// tokenEndpointPolicy limits where provider configuration can send credentials.
// An empty policy accepts no token endpoints.
type tokenEndpointPolicy map[string]struct{}

func parseTokenEndpointPolicy(raw string) (tokenEndpointPolicy, error) {
	allowed := make(tokenEndpointPolicy)
	if raw == "" {
		return allowed, nil
	}
	for _, part := range strings.Split(raw, ",") {
		endpoint := strings.TrimSpace(part)
		parsed, err := parseOAuthURL(endpoint)
		if err != nil || parsed.String() != endpoint {
			return nil, errors.New("--oauth2-token-endpoints must contain exact absolute HTTPS URLs without query, fragment or user information")
		}
		allowed[endpoint] = struct{}{}
	}
	return allowed, nil
}

func (p tokenEndpointPolicy) allows(endpoint string) bool {
	_, ok := p[endpoint]
	return ok
}

type tokenEndpointTransport struct {
	base    http.RoundTripper
	allowed tokenEndpointPolicy
}

func (t tokenEndpointTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !t.allowed.allows(r.URL.String()) {
		return nil, errors.New("OAuth2 token endpoint is not allowed")
	}
	return t.base.RoundTrip(r)
}

func oidcCertificateRoots(authority string) (*x509.CertPool, error) {
	if authority == "" {
		return nil, nil
	}
	data := bytes.TrimSpace([]byte(authority))
	if len(data) == 0 {
		return nil, errors.New("expected at least one PEM-encoded CA certificate")
	}
	const beginCertificate = "-----BEGIN CERTIFICATE-----"
	roots := x509.NewCertPool()
	for len(data) != 0 {
		if !bytes.HasPrefix(data, []byte(beginCertificate)) {
			return nil, errors.New("expected only PEM-encoded CA certificates")
		}
		block, rest := pem.Decode(data)
		// Decode can skip a malformed block to find a later valid one.
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 ||
			bytes.Contains(data[len(beginCertificate):len(data)-len(rest)], []byte("-----BEGIN ")) {
			return nil, errors.New("expected only PEM-encoded CA certificates")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse CA certificate: %w", err)
		}
		if !cert.IsCA || (cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0) {
			return nil, errors.New("certificate is not allowed to sign certificates")
		}
		roots.AddCert(cert)
		data = bytes.TrimSpace(rest)
	}
	return roots, nil
}

func oauthOutbound(addresses []string) *http.Client {
	return oauthOutboundWithRoots(addresses, nil)
}

func oauthOutboundWithRoots(addresses []string, roots *x509.CertPool) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		TLSHandshakeTimeout:    5 * time.Second,
		ResponseHeaderTimeout:  8 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
		IdleConnTimeout:        time.Minute,
		MaxIdleConns:           16,
		ForceAttemptHTTP2:      true,
		// Do not use environment proxies: validate and pin each resolved
		// address before dialing so DNS cannot change the destination later.
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if len(addresses) != 0 && !slices.Contains(addresses, address) {
				return nil, errors.New("OAuth destination is not allowed")
			}
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				ip = ip.Unmap()
				if !allowedOAuthIP(ip) {
					continue
				}
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, errors.New("OAuth destination has no allowed address")
		},
	}
	return &http.Client{
		Transport:     oauthTLSTransport{transport},
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type oauthTLSTransport struct{ *http.Transport }

func (t oauthTLSTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" || r.URL.User != nil {
		return nil, errors.New("OAuth destination must use HTTPS without URL credentials")
	}
	return t.Transport.RoundTrip(r)
}

var (
	sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")
	oauthMetadataIPs   = [...]netip.Addr{netip.MustParseAddr("100.100.100.200"), netip.MustParseAddr("fd00:ec2::254")}
)

func allowedOAuthIP(ip netip.Addr) bool {
	return ip.IsGlobalUnicast() && ip.Zone() == "" && !ip.IsPrivate() &&
		!sharedAddressSpace.Contains(ip) && !slices.Contains(oauthMetadataIPs[:], ip)
}
