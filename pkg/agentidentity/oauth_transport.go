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
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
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

func oauthPort(u *url.URL) string {
	if u.Port() != "" {
		return u.Port()
	}
	return "443"
}

func oauthAddress(u *url.URL) string { return net.JoinHostPort(u.Hostname(), oauthPort(u)) }

func oauthOutbound(addresses []string, privateRanges []netip.Prefix) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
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
				if !allowedOAuthIP(ip, privateRanges) {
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

func allowedOAuthIP(ip netip.Addr, privateRanges []netip.Prefix) bool {
	if !ip.IsGlobalUnicast() || ip.Zone() != "" || slices.Contains(oauthMetadataIPs[:], ip) {
		return false
	}
	if ip.IsPrivate() || sharedAddressSpace.Contains(ip) {
		return slices.ContainsFunc(privateRanges, func(prefix netip.Prefix) bool { return prefix.Contains(ip) })
	}
	return true
}
