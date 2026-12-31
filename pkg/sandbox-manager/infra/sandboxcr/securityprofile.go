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

package sandboxcr

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
)

type inlineSecurityProfile struct {
	Rules    []agentsv1alpha1.SecurityRule         `json:"rules,omitempty"`
	TCPRules []agentsv1alpha1.TCPRule              `json:"tcpRules,omitempty"`
	Inputs   []agentsv1alpha1.SecurityProfileInput `json:"inputs,omitempty"`
	Audit    []agentsv1alpha1.AuditAction          `json:"audit,omitempty"`
}

func (i *Infra) parseSecurityProfileOptions(native infra.SecurityProfileOptions, headerRulesProvided bool) (string, []agentsv1alpha1.SecurityRule, error) {
	if native.Rules != nil {
		rules, err := parseInlineSecurityRules(*native.Rules)
		if err != nil {
			return "", nil, managererrors.WrapError(managererrors.ErrorBadRequest, errors.Join(infra.ErrInvalidInlineSecurityRules, err), "%s", err)
		}
		if native.Profile != nil {
			return "", nil, infra.ErrInlineSecurityRulesWithProfile
		}
		if !i.networkPolicyAnnotations && headerRulesProvided {
			return "", nil, infra.ErrNetworkHeadersWithInlineRules
		}
		return "", rules, nil
	}
	if native.Profile != nil {
		profile, err := parseInlineSecurityProfile(*native.Profile)
		if err != nil {
			return "", nil, managererrors.WrapError(managererrors.ErrorBadRequest, errors.Join(infra.ErrInvalidInlineSecurityProfile, err), "%s", err)
		}
		return profile, nil, nil
	}
	return "", nil, nil
}

func parseInlineSecurityProfile(raw string) (string, error) {
	if len(raw) > maxSecurityRulesBytes {
		return "", fmt.Errorf("profile exceeds %d bytes", maxSecurityRulesBytes)
	}
	var profile *inlineSecurityProfile
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&profile); err != nil {
		return "", fmt.Errorf("invalid profile: %w", redactDecodeError(err))
	}
	if _, err := decoder.Token(); err != io.EOF {
		return "", fmt.Errorf("expected one profile JSON object")
	}
	if profile == nil {
		return "", fmt.Errorf("expected one profile JSON object")
	}
	// Secret references are only substituted in network header rules; the
	// remaining profile fields are checked on the decoded profile re-encoded as
	// JSON, so inputs and other non-rule fields are covered as well and an
	// escaped "$" in the raw text cannot bypass the check. This precedes every
	// validator that echoes user input.
	if err := rejectInlineSecretPlaceholders("rules", profile.Rules); err != nil {
		return "", err
	}
	decoded, err := json.Marshal(profile)
	if err != nil {
		return "", fmt.Errorf("invalid profile: %w", err)
	}
	if strings.Contains(string(decoded), infra.SecretPlaceholderPrefix) {
		return "", fmt.Errorf("profile: secret placeholders are only supported in network.rules")
	}
	if len(profile.Audit) > 0 {
		return "", fmt.Errorf("audit is not supported in inline profiles")
	}
	inputNames := make(map[string]struct{}, len(profile.Inputs))
	for i, input := range profile.Inputs {
		if input.ConfigMap != nil {
			return "", fmt.Errorf("inputs[%d].configMap is not supported in inline profiles", i)
		}
		if len(validation.IsDNS1123Label(input.Name)) > 0 {
			return "", fmt.Errorf("inputs[%d].name %q must be a lowercase DNS label", i, input.Name)
		}
		if _, exists := inputNames[input.Name]; exists {
			return "", fmt.Errorf("inputs[%d]: duplicate name %q", i, input.Name)
		}
		inputNames[input.Name] = struct{}{}
		if len(input.Inline) == 0 {
			return "", fmt.Errorf("inputs[%d].inline must contain at least one entry", i)
		}
	}
	if err := validateInlineSecurityRules("rules", profile.Rules); err != nil {
		return "", err
	}
	for i, rule := range profile.Rules {
		if strings.HasPrefix(rule.Name, "agentio-e2b-") {
			return "", fmt.Errorf("rules[%d].name %q uses a reserved prefix", i, rule.Name)
		}
		for j, match := range rule.Match {
			for k, domain := range match.Domains {
				name := strings.ToLower(strings.TrimSuffix(domain, "."))
				if name != "*" && len(validation.IsDNS1123Subdomain(strings.TrimPrefix(name, "*."))) > 0 {
					return "", fmt.Errorf("rules[%d].match[%d].domains[%d]: invalid domain %q", i, j, k, domain)
				}
			}
			for k, path := range match.Paths {
				if path.Value == "" {
					return "", fmt.Errorf("rules[%d].match[%d].paths[%d].value is required", i, j, k)
				}
			}
		}
	}
	if err := validateInlineTCPRules(profile.TCPRules); err != nil {
		return "", err
	}
	// encoding/json decodes null into a zero TCPMatch, which means match all.
	// Check the wire value before persisting a profile containing an explicit null.
	if len(profile.TCPRules) > 0 && strings.Contains(raw, "null") {
		var wire struct {
			TCPRules []struct {
				Match []*struct{} `json:"match"`
			} `json:"tcpRules"`
		}
		if err := json.Unmarshal([]byte(raw), &wire); err != nil {
			return "", fmt.Errorf("invalid tcpRules: %w", err)
		}
		for i, rule := range wire.TCPRules {
			for j, match := range rule.Match {
				if match == nil {
					return "", fmt.Errorf("tcpRules[%d].match[%d]: expected an object", i, j)
				}
			}
		}
	}
	encoded, err := json.Marshal(profile)
	if err != nil {
		return "", fmt.Errorf("encode profile: %w", err)
	}
	if len(encoded) > maxSecurityRulesBytes {
		return "", fmt.Errorf("normalized profile exceeds %d bytes", maxSecurityRulesBytes)
	}
	return string(encoded), nil
}

func validateInlineTCPRules(rules []agentsv1alpha1.TCPRule) error {
	if len(rules) > maxSecurityRules {
		return fmt.Errorf("tcpRules: at most %d rules are allowed", maxSecurityRules)
	}
	names := make(map[string]struct{}, len(rules))
	for i, rule := range rules {
		if rule.Name == "" || len(rule.Name) > 253 || strings.HasPrefix(rule.Name, "agentio-e2b-") {
			return fmt.Errorf("tcpRules[%d]: invalid or reserved name %q", i, rule.Name)
		}
		if _, exists := names[rule.Name]; exists {
			return fmt.Errorf("tcpRules[%d]: duplicate name %q", i, rule.Name)
		}
		names[rule.Name] = struct{}{}
		if rule.Action != agentsv1alpha1.TCPActionAllow && rule.Action != agentsv1alpha1.TCPActionDeny {
			return fmt.Errorf("tcpRules[%d]: action must be Allow or Deny", i)
		}
		if len(rule.Match) == 0 {
			return fmt.Errorf("tcpRules[%d]: match must contain at least one clause", i)
		}
		for j, match := range rule.Match {
			for _, value := range match.CIDRs {
				if !isValidTCPDestination(value) {
					return fmt.Errorf("tcpRules[%d].match[%d]: invalid IP or CIDR %q", i, j, value)
				}
			}
			for _, port := range match.Ports {
				if port < 1 || port > 65535 {
					return fmt.Errorf("tcpRules[%d].match[%d]: port %d is outside 1-65535", i, j, port)
				}
			}
		}
	}
	return nil
}

func isValidTCPDestination(value string) bool {
	if prefix, err := netip.ParsePrefix(value); err == nil {
		return !prefix.Addr().Is4In6()
	}
	addr, err := netip.ParseAddr(value)
	return err == nil && addr.Zone() == "" && !addr.Is4In6()
}
