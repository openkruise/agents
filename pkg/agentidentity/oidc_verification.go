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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"strings"

	"github.com/openkruise/agents/pkg/identity/oidc"
)

type oidcVerificationConfig struct {
	Issuer       string   `json:"issuer"`
	PrivateCIDRs []string `json:"privateCIDRs,omitempty"`
	// 兼容旧配置，但不再使用这两个字段或读取 client secret。
	ClientID         string `json:"clientId"`
	ClientSecretFile string `json:"clientSecretFile"`
}

type oidcVerificationClient struct {
	keys *jwksCache
}

func readOIDCVerificationConfigs(path string) ([]oidcVerificationConfig, error) {
	data, err := readOAuthFile(path)
	if err != nil {
		return nil, fmt.Errorf("read OIDC verification config: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var configs []oidcVerificationConfig
	if err := decoder.Decode(&configs); err != nil || len(configs) == 0 || len(configs) > 32 {
		return nil, errors.New("OIDC verification config must be a non-empty JSON array of at most 32 issuers")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing data in OIDC verification config")
	}
	return configs, nil
}

func (cfg oidcVerificationConfig) outbound() (*http.Client, string, error) {
	u, err := parseOAuthURL(cfg.Issuer)
	if err != nil {
		return nil, "", err
	}
	private := make([]netip.Prefix, 0, len(cfg.PrivateCIDRs))
	for _, raw := range cfg.PrivateCIDRs {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil || prefix.Bits() == 0 {
			return nil, "", errors.New("OIDC verification privateCIDRs must contain explicit IP prefixes")
		}
		private = append(private, prefix.Masked())
	}
	address := oauthAddress(u)
	return oauthOutbound([]string{address}, private), address, nil
}

func (cfg oidcVerificationConfig) discoveryURL() string {
	return strings.TrimRight(cfg.Issuer, "/") + oidc.WellKnownPath
}

func loadOIDCVerificationClients(path string) (map[string]*oidcVerificationClient, error) {
	configs, err := readOIDCVerificationConfigs(path)
	if err != nil {
		return nil, err
	}
	clients := make(map[string]*oidcVerificationClient, len(configs))
	for _, cfg := range configs {
		outbound, _, err := cfg.outbound()
		if err != nil {
			return nil, err
		}
		if clients[cfg.Issuer] != nil {
			return nil, errors.New("duplicate OIDC verification issuer")
		}
		keys := newJWKSCache()
		keys.httpClient = outbound
		clients[cfg.Issuer] = &oidcVerificationClient{keys: keys}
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
