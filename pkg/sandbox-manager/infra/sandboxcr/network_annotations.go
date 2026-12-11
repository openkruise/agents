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
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/utils/network"
)

// networkPolicyAnnotation is the network policy format consumed by Agentio.
type networkPolicyAnnotation struct {
	AllowInternetAccess *bool                   `json:"allowInternetAccess,omitempty"`
	Network             networkAnnotationConfig `json:"network"`
}

type networkAnnotationConfig struct {
	AllowOut []string                           `json:"allowOut,omitempty"`
	DenyOut  []string                           `json:"denyOut,omitempty"`
	Rules    map[string][]networkAnnotationRule `json:"rules,omitempty"`
}

type networkAnnotationRule struct {
	Transform *networkHeaderTransform `json:"transform,omitempty"`
}

type networkHeaderTransform struct {
	Headers map[string]string `json:"headers,omitempty"`
}

func buildNetworkPolicyAnnotation(policy infra.SandboxNetworkConfig) (networkPolicyAnnotation, error) {
	for _, destination := range policy.AllowOut {
		// Agentio applies the DNS length limit to the suffix of wildcard domains.
		domain := strings.TrimPrefix(destination, "*.")
		if len(domain) <= validation.DNS1123SubdomainMaxLength && network.IsFQDN(domain) {
			continue
		}
		if !isValidTCPDestination(destination) {
			return networkPolicyAnnotation{}, managererrors.WrapError(managererrors.ErrorBadRequest, infra.ErrInvalidNetworkAllowOut, "invalid IP, CIDR, or domain %q", destination)
		}
	}
	for _, destination := range policy.DenyOut {
		if !isValidTCPDestination(destination) {
			return networkPolicyAnnotation{}, managererrors.WrapError(managererrors.ErrorBadRequest, infra.ErrInvalidNetworkDenyOut, "invalid IP or CIDR %q", destination)
		}
	}

	rules, err := networkAnnotationRules(policy.HeaderRules)
	if err != nil {
		return networkPolicyAnnotation{}, err
	}
	return networkPolicyAnnotation{
		AllowInternetAccess: policy.AllowInternetAccess,
		Network:             networkAnnotationConfig{AllowOut: policy.AllowOut, DenyOut: policy.DenyOut, Rules: rules},
	}, nil
}

func networkAnnotationRules(rules map[string]map[string]string) (map[string][]networkAnnotationRule, error) {
	normalized := make(map[string][]networkAnnotationRule, len(rules))
	for domain, headers := range rules {
		name := strings.ToLower(strings.TrimSuffix(domain, "."))
		if len(validation.IsDNS1123Subdomain(strings.TrimPrefix(name, "*."))) != 0 {
			return nil, managererrors.WrapError(managererrors.ErrorBadRequest, infra.ErrInvalidNetworkHeaderRules, "invalid transform domain %q", domain)
		}
		if _, found := normalized[name]; found {
			return nil, managererrors.WrapError(managererrors.ErrorBadRequest, infra.ErrInvalidNetworkHeaderRules, "duplicate transform domain %q", name)
		}
		normalized[name] = []networkAnnotationRule{{Transform: &networkHeaderTransform{Headers: headers}}}
	}
	return normalized, nil
}

func encodeInlineRules(rules []agentsv1alpha1.SecurityRule) (string, error) {
	if len(rules) == 0 {
		return "", nil
	}
	if err := validateInlineSecurityRules("security-rules", rules); err != nil {
		return "", err
	}
	raw, err := json.Marshal(rules)
	if len(raw) > maxSecurityRulesBytes {
		return "", fmt.Errorf("security-rules: serialized rules exceed the maximum of %d bytes", maxSecurityRulesBytes)
	}
	return string(raw), err
}

// encodeHeaderRules retains the legacy rule names, ordering and serialized size limit.
func encodeHeaderRules(headers map[string]map[string]string) (string, error) {
	rules := make([]agentsv1alpha1.SecurityRule, 0, len(headers))
	for _, domain := range slices.Sorted(maps.Keys(headers)) {
		assignments := headers[domain]
		set := make([]agentsv1alpha1.HeaderValue, 0, len(assignments))
		for _, name := range slices.Sorted(maps.Keys(assignments)) {
			set = append(set, agentsv1alpha1.HeaderValue{Name: name, Value: assignments[name]})
		}
		rules = append(rules, agentsv1alpha1.SecurityRule{
			Name:    securityRuleNameForDomain(domain),
			Match:   []agentsv1alpha1.RuleMatch{{Domains: []string{domain}}},
			Actions: agentsv1alpha1.SecurityRuleActions{HeaderManipulation: &agentsv1alpha1.HeaderManipulationAction{Set: set}},
		})
	}
	return encodeInlineRules(rules)
}

func (i *Infra) networkAnnotations(network infra.SandboxNetworkOptions) (map[string]string, error) {
	policy := network.NetworkConfig
	if !i.networkPolicyAnnotations {
		if err := validateTrafficPolicyAllowOut(policy.AllowOut); err != nil {
			return nil, err
		}
	}
	var profile string
	var rules []agentsv1alpha1.SecurityRule
	var err error
	if network.SecurityProfile != nil {
		profile, rules, err = i.parseSecurityProfileOptions(*network.SecurityProfile, policy.HeaderRules != nil)
		if err != nil {
			return nil, err
		}
		if !i.networkPolicyAnnotations && len(policy.HeaderRules) > 0 && profile != "" {
			return nil, errLegacyNetworkHeadersWithProfile
		}
	}
	// The E2B header rule budget also applies in annotation mode.
	rulesJSON, err := encodeHeaderRules(policy.HeaderRules)
	if err != nil {
		return nil, err
	}
	var networkJSON string
	if i.networkPolicyAnnotations {
		annotation, err := buildNetworkPolicyAnnotation(policy)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(annotation)
		if err != nil {
			return nil, fmt.Errorf("encode sandbox network policy: %w", err)
		}
		networkJSON = string(raw)
		rulesJSON = ""
	}
	if rules != nil {
		rulesJSON, err = encodeInlineRules(rules)
		if err != nil {
			return nil, err
		}
	}

	return map[string]string{
		agentsv1alpha1.AnnotationE2BNetwork:      networkJSON,
		agentsv1alpha1.AnnotationSecurityRules:   rulesJSON,
		agentsv1alpha1.AnnotationSecurityProfile: profile,
	}, nil
}

// withNetworkPolicy applies the policy in the claim or clone's existing persistence step.
func (i *Infra) withNetworkPolicy(modifier func(claim.Handle) error, network *infra.SandboxNetworkOptions) (func(claim.Handle) error, error) {
	if network == nil {
		return modifier, nil
	}
	policyAnnotations, err := i.networkAnnotations(*network)
	if err != nil {
		if managererrors.GetErrCode(err) == managererrors.ErrorUnknown {
			err = managererrors.WrapError(managererrors.ErrorBadRequest, err, "%s", err)
		}
		return nil, err
	}
	allowInternet := agentsv1alpha1.True
	if allowed := network.NetworkConfig.AllowInternetAccess; !i.networkPolicyAnnotations && allowed != nil && !*allowed {
		allowInternet = agentsv1alpha1.False
	}
	return func(sbx claim.Handle) error {
		if modifier != nil {
			if err := modifier(sbx); err != nil {
				return err
			}
		}
		annotations := sbx.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		for key, value := range policyAnnotations {
			if value == "" {
				delete(annotations, key)
			} else {
				annotations[key] = value
			}
		}
		sbx.SetAnnotations(annotations)

		labels := sbx.GetLabels()
		if labels == nil {
			labels = make(map[string]string)
		}
		labels[agentsv1alpha1.LabelAllowInternetAccess] = allowInternet
		sbx.SetLabels(labels)
		claim.MergePodLabels(sbx, map[string]string{agentsv1alpha1.LabelAllowInternetAccess: allowInternet})
		return nil
	}, nil
}

func (s *Sandbox) updateNetworkPolicyAnnotation(ctx context.Context, policy infra.SandboxNetworkConfig) error {
	// The same header rule budget applies to legacy and annotation-backed policies.
	if _, err := encodeHeaderRules(policy.HeaderRules); err != nil {
		return managererrors.WrapError(managererrors.ErrorBadRequest, err, "%s", err)
	}
	annotation, err := buildNetworkPolicyAnnotation(policy)
	if err != nil {
		return err
	}
	return s.updateAnnotationValue(ctx, agentsv1alpha1.AnnotationE2BNetwork, func(currentValue string) (string, error) {
		next := annotation
		if policy.HeaderRules == nil {
			var current networkPolicyAnnotation
			if err := json.Unmarshal([]byte(currentValue), &current); err != nil {
				return "", fmt.Errorf("decode sandbox network policy: %w", err)
			}
			next.Network.Rules = current.Network.Rules
		}
		raw, err := json.Marshal(next)
		return string(raw), err
	})
}
