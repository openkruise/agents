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

package e2b

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/utils/network"
)

const (
	maxHeaderRuleDomains       = 64
	maxHeadersPerDomain        = 16
	securityProfileMetadataKey = "e2b.agents.kruise.io/security-profile"
)

// rejectUnsupportedNetworkFeatures fails requests that carry the upstream
// top-level egressProxy / maskRequestHost fields. Neither is supported by
// the L7 egress policy engine, and dropping them silently would let callers
// believe proxying or host masking is in effect.
func rejectUnsupportedNetworkFeatures(egressProxy json.RawMessage, maskRequestHost *string) error {
	if len(egressProxy) > 0 && string(egressProxy) != "null" {
		return fmt.Errorf("network.egressProxy is not supported by the L7 egress policy engine")
	}
	if maskRequestHost != nil {
		return fmt.Errorf("network.maskRequestHost is not supported by the L7 egress policy engine")
	}
	return nil
}

// rejectPlaceholdersInCreateRequest fails when placeholder text appears in a
// create request field other than a network header value. Metadata keys and
// network fields are checked by index or path, never by content. It also
// reports whether any submitted header value references a secret.
func rejectPlaceholdersInCreateRequest(request *models.NewSandboxRequest) (bool, error) {
	keys := make([]string, 0, len(request.Metadata))
	for key := range request.Metadata {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for i, key := range keys {
		if err := rejectPlaceholdersOutsideHeaderValue(fmt.Sprintf("metadata[%d]", i), key); err != nil {
			return false, err
		}
	}
	if request.Network == nil {
		return false, nil
	}
	if err := rejectPlaceholdersInDestinations(request.Network.AllowOut, request.Network.DenyOut); err != nil {
		return false, err
	}
	return validateSecretPlaceholders(request.Network.Rules)
}

// resolveSecurityRules extracts outbound header assignments from a create request.
func resolveSecurityRules(request *models.NewSandboxRequest) (map[string]map[string]string, error) {
	if request.Network == nil || len(request.Network.Rules) == 0 {
		return nil, nil
	}
	return translateNetworkHeaderRules(request.Network.Rules)
}

// resolveSecurityRulesUpdate returns nil for omitted rules and an empty map
// for an explicit replacement with no effective header transforms. It also
// reports whether the submitted rules referenced a secret, including a value a
// later transform replaced.
func resolveSecurityRulesUpdate(req *models.SandboxNetworkUpdateConfig) (map[string]map[string]string, bool, error) {
	if err := rejectUnsupportedNetworkFeatures(req.EgressProxy, req.MaskRequestHost); err != nil {
		return nil, false, err
	}
	if req.Rules == nil {
		return nil, false, nil
	}
	// Omitted rules keep the existing chain, so they are not validated here.
	referenced, err := validateSecretPlaceholders(req.Rules)
	if err != nil {
		return nil, false, err
	}
	rules, err := translateNetworkHeaderRules(req.Rules)
	return rules, referenced && err == nil, err
}

// translateNetworkHeaderRules merges E2B transforms into assignments per domain.
func translateNetworkHeaderRules(networkRules map[string][]models.SandboxNetworkRule) (map[string]map[string]string, error) {
	rules := make(map[string]map[string]string, len(networkRules))
	// DNS names are case-insensitive, so case-variant keys are the same domain;
	// rejecting them here surfaces the input problem instead of a downstream
	// generated-name collision.
	seenDomains := make(map[string]string, len(networkRules))
	for domain := range networkRules {
		if domain == "" {
			return nil, fmt.Errorf("network.rules: empty domain key is not allowed")
		}
		if len(domain) > 253 {
			return nil, fmt.Errorf("network.rules[%q]: domain exceeds 253 characters", domain)
		}
		lower := strings.ToLower(domain)
		if prev, dup := seenDomains[lower]; dup {
			return nil, fmt.Errorf("network.rules: %q and %q are the same domain (domains are case-insensitive)",
				prev, domain)
		}
		seenDomains[lower] = domain
		set, err := translateDomainTransforms(domain, networkRules[domain])
		if err != nil {
			return nil, err
		}
		if len(set) == 0 {
			// A domain whose rules carry no effective transform needs no L7
			// rule; L4 allowOut/denyOut keep governing it.
			continue
		}
		rules[domain] = set
	}
	if len(rules) > maxHeaderRuleDomains {
		return nil, fmt.Errorf("security-rules: %d rules exceed the maximum of %d", len(rules), maxHeaderRuleDomains)
	}
	return rules, nil
}

// Later transforms replace earlier assignments to the same case-insensitive header.
func translateDomainTransforms(domain string, domainRules []models.SandboxNetworkRule) (map[string]string, error) {
	merged := map[string]string{}
	for i, rule := range domainRules {
		if rule.Transform == nil {
			continue
		}
		inThisMap := make(map[string]string, len(rule.Transform.Headers))
		for name, value := range rule.Transform.Headers {
			if err := network.ValidateHeaderAssignment(name, value); err != nil {
				return nil, fmt.Errorf("network.rules[%q][%d].transform.headers: %v", domain, i, err)
			}
			lower := strings.ToLower(name)
			if prev, dup := inThisMap[lower]; dup {
				return nil, fmt.Errorf("network.rules[%q][%d].transform.headers: %q and %q are the same header (names are case-insensitive)",
					domain, i, prev, name)
			}
			inThisMap[lower] = name
			merged[lower] = value
		}
	}

	if len(merged) > maxHeadersPerDomain {
		return nil, fmt.Errorf("network.rules[%q]: %d set entries exceed the maximum of %d", domain, len(merged), maxHeadersPerDomain)
	}
	return merged, nil
}
