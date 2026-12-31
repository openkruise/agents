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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildTrafficPolicy(t *testing.T) {
	owner := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", UID: "test-uid"},
	}
	selector := metav1.LabelSelector{
		MatchLabels: map[string]string{agentsv1alpha1.LabelSandboxName: "test-sandbox"},
	}
	tests := []struct {
		name            string
		allowOutCIDRs   []string
		allowOutDomains []string
		denyOut         []string
		expectNil       bool
		expectRuleCount int
		// ruleChecks: slice of actions to verify rule ordering
		ruleChecks []agentsv1alpha1.RuleAction
		// peerChecks: slice of slice of strings per rule — each string is either a CIDR or FQDN
		peerChecks [][]string
		// fqdnChecks: slice of slice of FQDNs per rule (empty if no FQDN in that rule)
		fqdnChecks [][]string
	}{
		{
			name:            "whitelist CIDR only — allow only",
			allowOutCIDRs:   []string{"1.2.3.4/32"},
			allowOutDomains: nil,
			denyOut:         nil,
			expectNil:       false,
			expectRuleCount: 1,
			ruleChecks:      []agentsv1alpha1.RuleAction{agentsv1alpha1.RuleActionAllow},
			peerChecks:      [][]string{{"1.2.3.4/32"}},
			fqdnChecks:      [][]string{nil},
		},
		{
			name:            "whitelist + denyOut — allow + explicit deny",
			allowOutCIDRs:   []string{"1.2.3.4/32"},
			allowOutDomains: nil,
			denyOut:         []string{"10.0.0.0/8", "172.16.0.0/12"},
			expectNil:       false,
			expectRuleCount: 2,
			ruleChecks: []agentsv1alpha1.RuleAction{
				agentsv1alpha1.RuleActionAllow,
				agentsv1alpha1.RuleActionReject,
			},
			peerChecks: [][]string{
				{"1.2.3.4/32"},
				{"10.0.0.0/8", "172.16.0.0/12"},
			},
			fqdnChecks: [][]string{nil, nil},
		},
		{
			name:            "whitelist FQDN only — allow FQDN",
			allowOutCIDRs:   nil,
			allowOutDomains: []string{"api.example.com"},
			denyOut:         nil,
			expectNil:       false,
			expectRuleCount: 1,
			ruleChecks:      []agentsv1alpha1.RuleAction{agentsv1alpha1.RuleActionAllow},
			peerChecks:      [][]string{nil},
			fqdnChecks:      [][]string{{"api.example.com"}},
		},
		{
			name:            "whitelist FQDN with explicit DNS CIDR",
			allowOutCIDRs:   []string{"8.8.8.8/32"},
			allowOutDomains: []string{"api.example.com"},
			denyOut:         nil,
			expectNil:       false,
			expectRuleCount: 1,
			ruleChecks:      []agentsv1alpha1.RuleAction{agentsv1alpha1.RuleActionAllow},
			peerChecks:      [][]string{{"8.8.8.8/32"}},
			fqdnChecks:      [][]string{{"api.example.com"}},
		},
		{
			name:            "whitelist CIDR + FQDN + denyOut — allow (mixed peers) + explicit deny",
			allowOutCIDRs:   []string{"1.2.3.4/32"},
			allowOutDomains: []string{"api.example.com"},
			denyOut:         []string{"10.0.0.0/8"},
			expectNil:       false,
			expectRuleCount: 2,
			ruleChecks: []agentsv1alpha1.RuleAction{
				agentsv1alpha1.RuleActionAllow,
				agentsv1alpha1.RuleActionReject,
			},
			peerChecks: [][]string{
				{"1.2.3.4/32"},
				{"10.0.0.0/8"},
			},
			fqdnChecks: [][]string{
				{"api.example.com"},
				nil,
			},
		},
		{
			name:            "blacklist only — reject denyOut entries",
			allowOutCIDRs:   nil,
			allowOutDomains: nil,
			denyOut:         []string{"10.0.0.0/8"},
			expectNil:       false,
			expectRuleCount: 1,
			ruleChecks:      []agentsv1alpha1.RuleAction{agentsv1alpha1.RuleActionReject},
			peerChecks:      [][]string{{"10.0.0.0/8"}},
			fqdnChecks:      [][]string{nil},
		},
		{
			name:            "empty config returns nil",
			allowOutCIDRs:   nil,
			allowOutDomains: nil,
			denyOut:         nil,
			expectNil:       true,
			expectRuleCount: 0,
		},
		{
			name:            "denyOut with bare IP gets normalized to CIDR",
			allowOutCIDRs:   []string{"8.8.8.8/32"},
			allowOutDomains: nil,
			denyOut:         []string{"8.8.4.4"},
			expectNil:       false,
			expectRuleCount: 2,
			ruleChecks: []agentsv1alpha1.RuleAction{
				agentsv1alpha1.RuleActionAllow,
				agentsv1alpha1.RuleActionReject,
			},
			peerChecks: [][]string{
				{"8.8.8.8/32"},
				{"8.8.4.4/32"},
			},
			fqdnChecks: [][]string{nil, nil},
		},
		{
			name:            "allowOut contains 0.0.0.0/0 — no default deny",
			allowOutCIDRs:   []string{"0.0.0.0/0"},
			allowOutDomains: nil,
			denyOut:         nil,
			expectNil:       false,
			expectRuleCount: 1,
			ruleChecks:      []agentsv1alpha1.RuleAction{agentsv1alpha1.RuleActionAllow},
			peerChecks:      [][]string{{"0.0.0.0/0"}},
			fqdnChecks:      [][]string{nil},
		},
		{
			name:            "allowOut contains 0.0.0.0/0 + denyOut — no default deny",
			allowOutCIDRs:   []string{"0.0.0.0/0"},
			allowOutDomains: nil,
			denyOut:         []string{"10.0.0.0/8"},
			expectNil:       false,
			expectRuleCount: 2,
			ruleChecks: []agentsv1alpha1.RuleAction{
				agentsv1alpha1.RuleActionAllow,
				agentsv1alpha1.RuleActionReject,
			},
			peerChecks: [][]string{
				{"0.0.0.0/0"},
				{"10.0.0.0/8"},
			},
			fqdnChecks: [][]string{nil, nil},
		},
		{
			name:            "allowOut contains ::/0 (IPv6 all-traffic) — no default deny",
			allowOutCIDRs:   []string{"::/0"},
			allowOutDomains: nil,
			denyOut:         nil,
			expectNil:       false,
			expectRuleCount: 1,
			ruleChecks:      []agentsv1alpha1.RuleAction{agentsv1alpha1.RuleActionAllow},
			peerChecks:      [][]string{{"::/0"}},
			fqdnChecks:      [][]string{nil},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tp := buildTrafficPolicy(tt.allowOutCIDRs, tt.allowOutDomains, tt.denyOut, "default", "test-sandbox-id", owner, selector)
			if tt.expectNil {
				assert.Nil(t, tp)
				return
			}
			require.NotNil(t, tp)
			require.NotNil(t, tp.Spec.Egress)
			rules := tp.Spec.Egress.Rules
			assert.Len(t, rules, tt.expectRuleCount)

			for i, expectedAction := range tt.ruleChecks {
				require.Less(t, i, len(rules), "fewer rules than expected")
				assert.Equal(t, expectedAction, rules[i].Action, "rule %d action mismatch", i)
				if i < len(tt.peerChecks) {
					var gotCIDRs []string
					for _, peer := range rules[i].To {
						if peer.CIDR != "" {
							gotCIDRs = append(gotCIDRs, peer.CIDR)
						}
					}
					assert.Equal(t, tt.peerChecks[i], gotCIDRs, "rule %d peer CIDRs mismatch", i)
				}
				if i < len(tt.fqdnChecks) {
					var gotFQDNs []string
					for _, peer := range rules[i].To {
						if peer.FQDN != "" {
							gotFQDNs = append(gotFQDNs, peer.FQDN)
						}
					}
					assert.Equal(t, tt.fqdnChecks[i], gotFQDNs, "rule %d peer FQDNs mismatch", i)
				}
			}

			// Verify metadata
			assert.Equal(t, "tp-", tp.GenerateName)
			assert.Equal(t, "default", tp.Namespace)
			assert.Equal(t, selector, tp.Spec.Selector)
			assert.Equal(t, e2bPerSandboxTrafficPolicyPriority, tp.Spec.Priority)
			// Verify OwnerReference is set
			require.Len(t, tp.OwnerReferences, 1)
			assert.Equal(t, "Sandbox", tp.OwnerReferences[0].Kind)
			assert.Equal(t, "test-sandbox", tp.OwnerReferences[0].Name)
			assert.Equal(t, "test-uid", string(tp.OwnerReferences[0].UID))
		})
	}
}

// TestCreateSelectNetworkPolicy_RoundTrip verifies that network config
// written via CreateNetworkPolicy can be fully read back via
// SelectNetworkPolicy. The read-back returns the explicit TrafficPolicy
// configuration (no auto-injected entries).
// Round-trip safety is guaranteed by buildTrafficPolicy's faithful encoding.
func TestCreateSelectNetworkPolicy_RoundTrip(t *testing.T) {
	tests := []struct {
		name           string
		network        infra.SandboxNetworkConfig
		expectAllowOut []string
		expectDenyOut  []string
	}{
		{
			name: "whitelist + denyOut round-trip preserves both",
			network: infra.SandboxNetworkConfig{
				AllowOut: []string{"1.2.3.4", "api.example.com"},
				DenyOut:  []string{"10.0.0.0/8", "172.16.0.0/12"},
			},
			expectAllowOut: []string{"1.2.3.4/32", "api.example.com"},
			expectDenyOut:  []string{"10.0.0.0/8", "172.16.0.0/12"},
		},
		{
			name: "whitelist only round-trip",
			network: infra.SandboxNetworkConfig{
				AllowOut: []string{"1.2.3.4"},
			},
			expectAllowOut: []string{"1.2.3.4/32"},
			expectDenyOut:  nil,
		},
		{
			name: "blacklist only round-trip",
			network: infra.SandboxNetworkConfig{
				DenyOut: []string{"8.8.8.8/32"},
			},
			expectAllowOut: nil,
			expectDenyOut:  []string{"8.8.8.8/32"},
		},
		{
			name: "whitelist + bare IP denyOut gets normalized",
			network: infra.SandboxNetworkConfig{
				AllowOut: []string{"1.1.1.1"},
				DenyOut:  []string{"8.8.4.4"},
			},
			expectAllowOut: []string{"1.1.1.1/32"},
			expectDenyOut:  []string{"8.8.4.4/32"},
		},
		{
			name: "legacy policy preserves IPv4-mapped IPv6 destinations",
			network: infra.SandboxNetworkConfig{
				AllowOut: []string{"::ffff:192.0.2.10"},
				DenyOut:  []string{"::ffff:192.0.2.0/120"},
			},
			expectAllowOut: []string{"::ffff:192.0.2.10/128"},
			expectDenyOut:  []string{"::ffff:192.0.2.0/120"},
		},
		{
			name: "FQDN only round-trip preserves domains",
			network: infra.SandboxNetworkConfig{
				AllowOut: []string{"api.example.com"},
			},
			expectAllowOut: []string{"api.example.com"},
			expectDenyOut:  nil,
		},
		{
			name: "mixed CIDR + FQDN + denyOut round-trip",
			network: infra.SandboxNetworkConfig{
				AllowOut: []string{"1.2.3.4", "api.example.com"},
				DenyOut:  []string{"10.0.0.0/8"},
			},
			expectAllowOut: []string{"1.2.3.4/32", "api.example.com"},
			expectDenyOut:  []string{"10.0.0.0/8"},
		},
		{
			name: "allowOut 0.0.0.0/0 round-trip preserves allow-all",
			network: infra.SandboxNetworkConfig{
				AllowOut: []string{"0.0.0.0/0"},
			},
			expectAllowOut: []string{"0.0.0.0/0"},
			expectDenyOut:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			infraInstance, fc := NewTestInfra(t)

			sbx := createTestSandbox("network-rt-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true)
			sbx.UID = "sandbox-uid"
			CreateSandboxWithStatus(t, fc, sbx)

			// Wait for cache to sync
			var sandbox infra.Sandbox
			require.Eventually(t, func() bool {
				var err error
				sandbox, err = infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
					SandboxID: sandboxid.Resolve(sbx),
					Namespace: sbx.Namespace,
				})
				return err == nil
			}, time.Second, 10*time.Millisecond)

			// Create network CRs
			require.NoError(t, sandbox.(*Sandbox).createNetworkPolicy(t.Context(), tt.network))

			// Read back
			result, err := sandbox.SelectNetworkPolicy(t.Context())
			require.NoError(t, err)
			require.NotNil(t, result, "SelectNetworkPolicy should return non-nil config")

			assert.ElementsMatch(t, tt.expectAllowOut, result.AllowOut)
			assert.ElementsMatch(t, tt.expectDenyOut, result.DenyOut)
		})
	}
}

// TestUpdateSelectNetworkPolicy_RoundTrip verifies that UpdateNetworkPolicy
// (replace semantics) also preserves denyOut in whitelist mode and FQDN entries.
func TestUpdateSelectNetworkPolicy_RoundTrip(t *testing.T) {
	infraInstance, fc := NewTestInfra(t)
	infraInstance.networkPolicyAnnotations = true

	// This existing sandbox still uses TrafficPolicy after the default changes.
	sbx := createTestSandbox("network-update-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true)
	sbx.UID = "sandbox-uid"
	CreateSandboxWithStatus(t, fc, sbx)

	var sandbox infra.Sandbox
	require.Eventually(t, func() bool {
		var err error
		sandbox, err = infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
			SandboxID: sandboxid.Resolve(sbx),
			Namespace: sbx.Namespace,
		})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	// Step 1: Create with allowOut only
	require.NoError(t, sandbox.(*Sandbox).createNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{
		AllowOut: []string{"1.2.3.4"},
	}))

	require.ErrorIs(t, sandbox.UpdateNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{
		AllowOut: []string{"*.example.com"},
	}), infra.ErrInvalidNetworkAllowOut)

	result, err := sandbox.SelectNetworkPolicy(t.Context())
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, []string{"1.2.3.4/32"}, result.AllowOut)
	assert.Nil(t, result.DenyOut)

	// Simulate a legacy policy so the update verifies priority migration too.
	sandboxID := sandboxid.Resolve(sbx)
	tpList := &agentsv1alpha1.TrafficPolicyList{}
	require.NoError(t, fc.List(t.Context(), tpList,
		ctrlclient.InNamespace(sbx.Namespace),
		ctrlclient.MatchingFields{cache.IndexTrafficPolicySandboxID: sandboxID},
	))
	require.Len(t, tpList.Items, 1)
	legacyPolicy := &tpList.Items[0]
	legacyPolicy.Spec.Priority = 1000
	require.NoError(t, fc.Update(t.Context(), legacyPolicy))

	// Step 2: Update to allowOut + denyOut (whitelist mode with deny)
	require.NoError(t, sandbox.UpdateNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{
		AllowOut: []string{"1.2.3.4"},
		DenyOut:  []string{"10.0.0.0/8"},
	}))

	tpList = &agentsv1alpha1.TrafficPolicyList{}
	require.NoError(t, fc.List(t.Context(), tpList,
		ctrlclient.InNamespace(sbx.Namespace),
		ctrlclient.MatchingFields{cache.IndexTrafficPolicySandboxID: sandboxID},
	))
	require.Len(t, tpList.Items, 1)
	updatedPolicy := &tpList.Items[0]
	assert.Equal(t, e2bPerSandboxTrafficPolicyPriority, updatedPolicy.Spec.Priority)
	require.NotNil(t, updatedPolicy.Spec.Egress)
	assert.Equal(t, []agentsv1alpha1.TrafficPolicyRule{
		{
			Action: agentsv1alpha1.RuleActionAllow,
			To:     []agentsv1alpha1.TrafficPolicyPeer{{CIDR: "1.2.3.4/32"}},
		},
		{
			Action: agentsv1alpha1.RuleActionReject,
			To:     []agentsv1alpha1.TrafficPolicyPeer{{CIDR: "10.0.0.0/8"}},
		},
	}, updatedPolicy.Spec.Egress.Rules)

	result, err = sandbox.SelectNetworkPolicy(t.Context())
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, []string{"1.2.3.4/32"}, result.AllowOut)
	assert.ElementsMatch(t, []string{"10.0.0.0/8"}, result.DenyOut)

	// Step 3: Update to add FQDN entries
	require.NoError(t, sandbox.UpdateNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{
		AllowOut: []string{"1.2.3.4", "api.example.com"},
		DenyOut:  []string{"10.0.0.0/8"},
	}))

	result, err = sandbox.SelectNetworkPolicy(t.Context())
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.ElementsMatch(t, []string{"1.2.3.4/32", "api.example.com"}, result.AllowOut)
	assert.ElementsMatch(t, []string{"10.0.0.0/8"}, result.DenyOut)

	// Step 4: Update to clear all (empty config)
	require.NoError(t, sandbox.UpdateNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{}))

	result, err = sandbox.SelectNetworkPolicy(t.Context())
	require.NoError(t, err)
	assert.Nil(t, result, "after clearing all rules, SelectNetworkPolicy should return nil")
}

func TestUpdateSelectNetworkPolicy_ExistingAnnotation(t *testing.T) {
	infraInstance, fc := NewTestInfra(t)
	sbx := createTestSandbox("existing-network-annotation", "test-user", agentsv1alpha1.SandboxRunning, true)
	sbx.UID = "sandbox-uid"
	// The current default is legacy, but this sandbox was delivered in annotation mode.
	sbx.Annotations[agentsv1alpha1.AnnotationE2BNetwork] = `{"network":{"allowOut":["192.0.2.10"]}}`
	CreateSandboxWithStatus(t, fc, sbx)

	var sandbox infra.Sandbox
	require.Eventually(t, func() bool {
		var err error
		sandbox, err = infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
			SandboxID: sandboxid.Resolve(sbx),
			Namespace: sbx.Namespace,
		})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	// Describe reads the policy from the same observation as the other fields.
	sbx.Annotations[agentsv1alpha1.AnnotationE2BNetwork] = `{"network":{"allowOut":["192.0.2.11"]}}`
	require.NoError(t, fc.Update(t.Context(), sbx))
	network, err := sandbox.SelectNetworkPolicy(t.Context())
	require.NoError(t, err)
	require.Equal(t, &infra.SandboxNetworkConfig{AllowOut: []string{"192.0.2.10"}}, network)

	policy := infra.SandboxNetworkConfig{AllowOut: []string{"*.example.com"}, DenyOut: []string{"198.51.100.0/24"}}
	require.NoError(t, sandbox.UpdateNetworkPolicy(t.Context(), policy))
	network, err = sandbox.SelectNetworkPolicy(t.Context())
	require.NoError(t, err)
	require.Equal(t, &policy, network)

	var policies agentsv1alpha1.TrafficPolicyList
	require.NoError(t, fc.List(t.Context(), &policies, ctrlclient.InNamespace(sbx.Namespace)))
	require.Empty(t, policies.Items)
}

func TestEncodeNetworkHeaderRules(t *testing.T) {
	encoded, err := encodeHeaderRules(map[string]map[string]string{
		"b.example.com": {"x-b": "2", "x-a": "1"},
		"a.example.com": {"x-e2e-trace": "abc"},
	})
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"name":"e2b-rules-a.example.com-7653e495","match":[{"domains":["a.example.com"]}],"actions":{"headerManipulation":{"set":[{"name":"x-e2e-trace","value":"abc"}]}}},
		{"name":"e2b-rules-b.example.com-cd59d56f","match":[{"domains":["b.example.com"]}],"actions":{"headerManipulation":{"set":[{"name":"x-a","value":"1"},{"name":"x-b","value":"2"}]}}}
	]`, encoded)
}

func TestCreateNetworkPolicy(t *testing.T) {
	const previousProfile = `{"tcpRules":[{"name":"previous","match":[{"ports":[80]}],"action":"Deny"}]}`
	const previousNetwork = `{"network":{"allowOut":["192.0.2.10"]}}`
	const previousRules = `[{"name":"previous","match":[{"domains":["api.example.com"]}],"actions":{"block":{"statusCode":403}}}]`
	tests := []struct {
		name         string
		annotations  bool
		profile      *string
		rules        *string
		policy       *infra.SandboxNetworkConfig
		wantPolicy   map[string]string
		wantInternet string
	}{
		{
			name:        "annotation policy replaces pooled policy",
			annotations: true,
			policy: &infra.SandboxNetworkConfig{
				AllowInternetAccess: ptr.To(false),
			},
			profile: ptr.To(`{"tcpRules":[{"name":"current","match":[{"ports":[443]}],"action":"Deny"}]}`),
			wantPolicy: map[string]string{
				agentsv1alpha1.AnnotationSecurityProfile: `{"tcpRules":[{"name":"current","match":[{"ports":[443]}],"action":"Deny"}]}`,
				agentsv1alpha1.AnnotationE2BNetwork:      `{"allowInternetAccess":false,"network":{}}`,
			},
			wantInternet: agentsv1alpha1.True,
		},
		{
			name: "legacy policy replaces pooled policy",
			policy: &infra.SandboxNetworkConfig{
				AllowInternetAccess: ptr.To(false),
			},
			rules: ptr.To(`[{"name":"current","match":[{"domains":["api.example.com"]}],"actions":{"block":{"statusCode":403}}}]`),
			wantPolicy: map[string]string{
				agentsv1alpha1.AnnotationSecurityRules: `[{"name":"current","match":[{"domains":["api.example.com"]}],"actions":{"block":{"statusCode":403}}}]`,
			},
			wantInternet: agentsv1alpha1.False,
		},
		{
			name:         "annotation mode stamps an empty policy when network is omitted",
			annotations:  true,
			wantPolicy:   map[string]string{agentsv1alpha1.AnnotationE2BNetwork: `{"network":{}}`},
			wantInternet: agentsv1alpha1.True,
		},
		{
			name:         "annotation mode stamps an empty policy and clears previous rules",
			policy:       &infra.SandboxNetworkConfig{},
			annotations:  true,
			wantPolicy:   map[string]string{agentsv1alpha1.AnnotationE2BNetwork: `{"network":{}}`},
			wantInternet: agentsv1alpha1.True,
		},
		{
			name:         "empty legacy policy clears the old annotations",
			policy:       &infra.SandboxNetworkConfig{},
			wantInternet: agentsv1alpha1.True,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &Infra{networkPolicyAnnotations: tt.annotations}
			var security *infra.SecurityProfileOptions
			if tt.profile != nil || tt.rules != nil {
				security = &infra.SecurityProfileOptions{Profile: tt.profile, Rules: tt.rules}
			}
			policy, err := backend.prepareNetworkPolicy(tt.policy, security)
			require.NoError(t, err)
			sbx := AsSandbox(createTestSandboxWithDefaults("network-policy", "default"), nil)
			sbx.Spec.Template = &corev1.PodTemplateSpec{}
			sbx.Annotations = map[string]string{
				agentsv1alpha1.AnnotationSecurityProfile: previousProfile,
				agentsv1alpha1.AnnotationE2BNetwork:      previousNetwork,
				agentsv1alpha1.AnnotationSecurityRules:   previousRules,
				"example.com/keep":                       "value",
			}
			policy.applyTo(sbx)
			for _, key := range []string{agentsv1alpha1.AnnotationE2BNetwork, agentsv1alpha1.AnnotationSecurityRules, agentsv1alpha1.AnnotationSecurityProfile} {
				if want, found := tt.wantPolicy[key]; found {
					assert.JSONEq(t, want, sbx.Annotations[key])
				} else {
					assert.NotContains(t, sbx.Annotations, key)
				}
			}
			assert.Equal(t, "value", sbx.Annotations["example.com/keep"])
			assert.Equal(t, tt.wantInternet, sbx.Labels[agentsv1alpha1.LabelAllowInternetAccess])
			assert.Equal(t, tt.wantInternet, sbx.GetPodLabels()[agentsv1alpha1.LabelAllowInternetAccess])
		})
	}
}

// TestUpdateNetworkPolicyPlaceholdersWithoutAnnotation covers a sandbox that
// was delivered without the network annotation: with the annotation backend
// enabled a recreated sandbox would carry the annotation, while with it disabled
// the request is rejected for the same reason as on the annotated path. A
// reference that a later transform replaced is rejected the same way.
func TestUpdateNetworkPolicyPlaceholdersWithoutAnnotation(t *testing.T) {
	// overridden holds a plain value only; the flag reports the dropped reference.
	overridden := infra.SandboxNetworkConfig{
		HeaderRules:           map[string]map[string]string{"api.example.com": {"x-token": "Bearer static"}},
		RulesReferenceSecrets: true,
	}
	tests := []struct {
		name        string
		annotations bool
		policy      infra.SandboxNetworkConfig
		wantErr     error
	}{
		{name: "annotation backend enabled", annotations: true, wantErr: infra.ErrSecretPlaceholderRequiresRecreation,
			policy: infra.SandboxNetworkConfig{HeaderRules: map[string]map[string]string{"api.example.com": {"x-token": "Bearer ${e2b.secrets.db}"}}}},
		{name: "annotation backend disabled", wantErr: infra.ErrSecretPlaceholderRequiresAnnotation,
			policy: infra.SandboxNetworkConfig{HeaderRules: map[string]map[string]string{"api.example.com": {"x-token": "Bearer ${e2b.secrets.db}"}}}},
		{name: "overridden reference, annotation backend enabled", annotations: true, wantErr: infra.ErrSecretPlaceholderRequiresRecreation, policy: overridden},
		{name: "overridden reference, annotation backend disabled", wantErr: infra.ErrSecretPlaceholderRequiresAnnotation, policy: overridden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sbx := createTestSandbox("network-placeholder", "owner", agentsv1alpha1.SandboxRunning, true)
			sbx.UID = "sandbox-uid"
			sandbox := AsSandbox(sbx, nil)
			sandbox.boundInfra = &Infra{networkPolicyAnnotations: tt.annotations}

			err := sandbox.UpdateNetworkPolicy(t.Context(), tt.policy)

			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}

// TestUpdateSecurityRules verifies the annotation replacement contract: a
// non-empty value is written, the same value is a no-op, and an empty value
// removes the annotation.
func TestUpdateSecurityRules(t *testing.T) {
	infraInstance, fc := NewTestInfra(t)

	sbx := createTestSandbox("security-rules-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true)
	sbx.UID = "sandbox-uid"
	CreateSandboxWithStatus(t, fc, sbx)

	var sandbox *Sandbox
	require.Eventually(t, func() bool {
		found, err := infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
			SandboxID: sandboxid.Resolve(sbx),
			Namespace: sbx.Namespace,
		})
		if err == nil {
			sandbox = found.(*Sandbox)
		}
		return err == nil
	}, time.Second, 10*time.Millisecond)

	readAnnotation := func() (string, bool) {
		latest := &agentsv1alpha1.Sandbox{}
		require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKeyFromObject(sbx), latest))
		v, ok := latest.Annotations[agentsv1alpha1.AnnotationSecurityRules]
		return v, ok
	}

	const rulesA = `[{"name":"a"}]`
	const rulesB = `[{"name":"b"}]`

	require.NoError(t, sandbox.updateSecurityRules(t.Context(), rulesA))
	v, ok := readAnnotation()
	require.True(t, ok)
	assert.Equal(t, rulesA, v)

	// Replacement overwrites.
	require.NoError(t, sandbox.updateSecurityRules(t.Context(), rulesB))
	v, _ = readAnnotation()
	assert.Equal(t, rulesB, v)

	// Empty value removes the annotation.
	require.NoError(t, sandbox.updateSecurityRules(t.Context(), ""))
	_, ok = readAnnotation()
	assert.False(t, ok, "empty value must remove the annotation")

	// Removing again is a no-op, not an error.
	require.NoError(t, sandbox.updateSecurityRules(t.Context(), ""))
}

func TestNetworkUpdateRechecksAnnotationsOnConflict(t *testing.T) {
	const profile = `{"tcpRules":[{"name":"deny-ssh","match":[{"ports":[22]}],"action":"Deny"}]}`
	tests := []struct {
		name, annotation string
		before, after    string
		policy           infra.SandboxNetworkConfig
		wantErr          error
		wantMessage      string
	}{
		{
			name: "inline profile added", annotation: agentsv1alpha1.AnnotationSecurityProfile,
			after: profile, wantErr: infra.ErrNetworkHeadersWithInlineProfile,
			policy: infra.SandboxNetworkConfig{
				AllowOut:    []string{"api.example.com"},
				HeaderRules: map[string]map[string]string{"api.example.com": {"x-test": "updated"}},
			},
		},
		{
			name: "recorded backend changed", annotation: agentsv1alpha1.AnnotationE2BNetwork,
			before: `{"network":{}}`, wantMessage: "network backend changed",
			policy: infra.SandboxNetworkConfig{AllowOut: []string{"8.8.8.8"}, HeaderRules: map[string]map[string]string{}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sbx := createTestSandbox("network-conflict", "owner", agentsv1alpha1.SandboxRunning, true)
			sbx.UID, sbx.ResourceVersion = "sandbox-uid", "1"
			if tt.before != "" {
				sbx.Annotations[tt.annotation] = tt.before
			}
			authorized := sbx.DeepCopy()
			key := ctrlclient.ObjectKeyFromObject(sbx)
			testCache, fc := newRetryUpdateTestCache(t, sbx, authorized, func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.UpdateOption) error {
				var latest agentsv1alpha1.Sandbox
				require.NoError(t, c.Get(ctx, key, &latest))
				if latest.Annotations[tt.annotation] != tt.after {
					if tt.after == "" {
						delete(latest.Annotations, tt.annotation)
					} else {
						latest.Annotations[tt.annotation] = tt.after
					}
					require.NoError(t, c.Update(ctx, &latest))
				}
				return c.Update(ctx, obj, opts...)
			})

			err := AsSandbox(authorized, testCache).UpdateNetworkPolicy(t.Context(), tt.policy)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.ErrorContains(t, err, tt.wantMessage)
			}
			var stored agentsv1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), key, &stored))
			if tt.after == "" {
				assert.NotContains(t, stored.Annotations, tt.annotation)
			} else {
				assert.Equal(t, tt.after, stored.Annotations[tt.annotation])
			}
			assert.NotContains(t, stored.Annotations, agentsv1alpha1.AnnotationSecurityRules)
			var policies agentsv1alpha1.TrafficPolicyList
			require.NoError(t, fc.List(t.Context(), &policies))
			assert.Empty(t, policies.Items)
		})
	}
}

func TestUpdateNetworkAnnotationValue(t *testing.T) {
	const annotation = agentsv1alpha1.AnnotationE2BNetwork
	const otherAnnotation = "example.com/other"
	editErr := errors.New("edit failed")
	appendSuffix := func(current string) (string, error) { return current + "-edited", nil }
	tests := []struct {
		name        string
		edit        func(string) (string, error)
		conflict    bool
		replaced    bool
		deleted     bool
		wantErr     error
		wantSeen    []string
		wantUpdates int
		wantValue   string
		wantOther   string
	}{
		{
			name:      "edit error skips write",
			edit:      func(string) (string, error) { return "discarded", editErr },
			wantErr:   editErr,
			wantSeen:  []string{"initial"},
			wantValue: "initial",
			wantOther: "before",
		},
		{
			name:      "unchanged value skips write",
			edit:      func(current string) (string, error) { return current, nil },
			wantSeen:  []string{"initial"},
			wantValue: "initial",
			wantOther: "before",
		},
		{
			name:        "conflict reapplies edit to latest value",
			edit:        appendSuffix,
			conflict:    true,
			wantSeen:    []string{"initial", "concurrent"},
			wantUpdates: 2,
			wantValue:   "concurrent-edited",
			wantOther:   "concurrent",
		},
		{
			name:      "replacement on first read skips edit and write",
			edit:      appendSuffix,
			replaced:  true,
			wantErr:   infra.ErrSandboxNotFound,
			wantValue: "initial",
			wantOther: "before",
		},
		{
			name:        "conflict retry skips edit and write on replacement",
			edit:        appendSuffix,
			conflict:    true,
			replaced:    true,
			wantErr:     infra.ErrSandboxNotFound,
			wantSeen:    []string{"initial"},
			wantUpdates: 1,
			wantValue:   "concurrent",
			wantOther:   "concurrent",
		},
		{
			name:        "sandbox deleted before update",
			edit:        appendSuffix,
			deleted:     true,
			wantErr:     infra.ErrSandboxNotFound,
			wantSeen:    []string{"initial"},
			wantUpdates: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sbx := createTestSandboxWithDefaults("network-annotation", "default")
			sbx.UID = "original"
			sbx.ResourceVersion = "1"
			sbx.Annotations = map[string]string{
				annotation:      "initial",
				otherAnnotation: "before",
			}
			authorized := sbx.DeepCopy()
			if tt.replaced && !tt.conflict {
				sbx.UID = "replacement"
			}
			key := ctrlclient.ObjectKeyFromObject(sbx)
			updates := 0
			testCache, fc := newRetryUpdateTestCache(t, sbx, authorized, func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.UpdateOption) error {
				updates++
				if tt.deleted {
					require.NoError(t, c.Delete(ctx, obj))
				}
				if tt.conflict && updates == 1 {
					var latest agentsv1alpha1.Sandbox
					require.NoError(t, c.Get(ctx, key, &latest))
					if tt.replaced {
						require.NoError(t, c.Delete(ctx, &latest))
						latest.UID = "replacement"
						latest.ResourceVersion = ""
						require.NoError(t, c.Create(ctx, &latest))
					}
					latest.Annotations[annotation] = "concurrent"
					latest.Annotations[otherAnnotation] = "concurrent"
					require.NoError(t, c.Update(ctx, &latest))
				}
				return c.Update(ctx, obj, opts...)
			})

			sandbox := AsSandbox(authorized, testCache)
			var seen []string
			err := sandbox.updateNetworkAnnotationValue(t.Context(), annotation, func(annotations map[string]string) (string, error) {
				current := annotations[annotation]
				seen = append(seen, current)
				return tt.edit(current)
			})
			require.ErrorIs(t, err, tt.wantErr)
			assert.Equal(t, authorized.UID, sandbox.UID)
			assert.Equal(t, tt.wantSeen, seen)
			assert.Equal(t, tt.wantUpdates, updates)

			var stored agentsv1alpha1.Sandbox
			if tt.deleted {
				require.True(t, apierrors.IsNotFound(fc.Get(t.Context(), key, &stored)))
				return
			}
			require.NoError(t, fc.Get(t.Context(), key, &stored))
			assert.Equal(t, tt.wantValue, stored.Annotations[annotation])
			assert.Equal(t, tt.wantOther, stored.Annotations[otherAnnotation])
		})
	}
}

// TestUpdateNetworkPolicy_CreateWhenNoExisting verifies that UpdateNetworkPolicy
// creates a new TrafficPolicy when none exists for the sandbox (the "create"
// branch), as opposed to the "update existing" and "delete" branches already
// covered by TestUpdateSelectNetworkPolicy_RoundTrip.
func TestUpdateNetworkPolicy_CreateWhenNoExisting(t *testing.T) {
	tests := []struct {
		name           string
		network        infra.SandboxNetworkConfig
		expectAllowOut []string
		expectDenyOut  []string
	}{
		{
			name: "whitelist mode creates new TP",
			network: infra.SandboxNetworkConfig{
				AllowOut: []string{"1.2.3.4"},
				DenyOut:  []string{"10.0.0.0/8"},
			},
			expectAllowOut: []string{"1.2.3.4/32"},
			expectDenyOut:  []string{"10.0.0.0/8"},
		},
		{
			name: "blacklist mode creates new TP",
			network: infra.SandboxNetworkConfig{
				DenyOut: []string{"8.8.8.8/32"},
			},
			expectAllowOut: nil,
			expectDenyOut:  []string{"8.8.8.8/32"},
		},
		{
			name: "FQDN mode creates new TP",
			network: infra.SandboxNetworkConfig{
				AllowOut: []string{"api.example.com"},
			},
			expectAllowOut: []string{"api.example.com"},
			expectDenyOut:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			infraInstance, fc := NewTestInfra(t)

			sbx := createTestSandbox("network-update-create-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true)
			sbx.UID = "sandbox-uid"
			CreateSandboxWithStatus(t, fc, sbx)

			var sandbox infra.Sandbox
			require.Eventually(t, func() bool {
				var err error
				sandbox, err = infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
					SandboxID: sandboxid.Resolve(sbx),
					Namespace: sbx.Namespace,
				})
				return err == nil
			}, time.Second, 10*time.Millisecond)

			// Call UpdateNetworkPolicy directly without prior CreateNetworkPolicy,
			// exercising the "create new TP" branch.
			require.NoError(t, sandbox.UpdateNetworkPolicy(t.Context(), tt.network))

			// Read back to verify the TP was created.
			result, err := sandbox.SelectNetworkPolicy(t.Context())
			require.NoError(t, err)
			require.NotNil(t, result, "SelectNetworkPolicy should return non-nil config")

			assert.ElementsMatch(t, tt.expectAllowOut, result.AllowOut)
			assert.ElementsMatch(t, tt.expectDenyOut, result.DenyOut)
		})
	}
}

// TestUpdateNetworkPolicy_PreservesExternalAnnotations verifies that
// UpdateNetworkPolicy does not clobber annotations injected by other
// controllers or webhooks (e.g., last-applied-configuration, cert-manager).
func TestUpdateNetworkPolicy_PreservesExternalAnnotations(t *testing.T) {
	infraInstance, fc := NewTestInfra(t)

	sbx := createTestSandbox("network-annotation-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true)
	sbx.UID = "sandbox-uid"
	CreateSandboxWithStatus(t, fc, sbx)

	var sandbox infra.Sandbox
	require.Eventually(t, func() bool {
		var err error
		sandbox, err = infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
			SandboxID: sandboxid.Resolve(sbx),
			Namespace: sbx.Namespace,
		})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	// Step 1: Create initial TrafficPolicy.
	require.NoError(t, sandbox.(*Sandbox).createNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{
		AllowOut: []string{"1.2.3.4"},
	}))

	// Step 2: Simulate an external controller/webhook adding annotations.
	sandboxID := sandboxid.Resolve(sbx)
	tpList := &agentsv1alpha1.TrafficPolicyList{}
	require.NoError(t, fc.List(t.Context(), tpList,
		ctrlclient.InNamespace(sbx.Namespace),
		ctrlclient.MatchingFields{cache.IndexTrafficPolicySandboxID: sandboxID},
	))
	require.Len(t, tpList.Items, 1)
	tp := &tpList.Items[0]
	tp.Annotations["cert-manager.io/certificate-name"] = "my-cert"
	tp.Annotations["kubectl.kubernetes.io/last-applied-configuration"] = `{"kind":"TrafficPolicy"}`
	require.NoError(t, fc.Update(t.Context(), tp))

	// Step 3: Update network policy with new config.
	require.NoError(t, sandbox.UpdateNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{
		AllowOut: []string{"1.2.3.4"},
		DenyOut:  []string{"10.0.0.0/8"},
	}))

	// Step 4: Verify external annotations are preserved.
	tpList = &agentsv1alpha1.TrafficPolicyList{}
	require.NoError(t, fc.List(t.Context(), tpList,
		ctrlclient.InNamespace(sbx.Namespace),
		ctrlclient.MatchingFields{cache.IndexTrafficPolicySandboxID: sandboxID},
	))
	require.Len(t, tpList.Items, 1)
	updated := &tpList.Items[0]

	// External annotations must be preserved.
	assert.Equal(t, "my-cert", updated.Annotations["cert-manager.io/certificate-name"],
		"external annotation should be preserved after update")
	assert.Contains(t, updated.Annotations, "kubectl.kubernetes.io/last-applied-configuration",
		"last-applied-configuration annotation should be preserved after update")

	// Sandbox ID annotation must still be present.
	assert.Equal(t, sandboxID, updated.Annotations[agentsv1alpha1.AnnotationSandboxID],
		"sandbox ID annotation should be present after update")

	// Spec should be updated.
	result, err := sandbox.SelectNetworkPolicy(t.Context())
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, []string{"1.2.3.4/32"}, result.AllowOut)
	assert.ElementsMatch(t, []string{"10.0.0.0/8"}, result.DenyOut)
}

func TestNetworkUpdateRechecksState(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		annotation, reserved bool
	}{
		{name: "annotation expired", annotation: true},
		{name: "traffic policy expired"},
		{name: "annotation reserved after failure", annotation: true, reserved: true},
		{name: "traffic policy reserved after failure", reserved: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sbx := createTestSandbox("network-update", "owner", agentsv1alpha1.SandboxRunning, true)
			sbx.UID = "sandbox-uid"
			sbx.ResourceVersion = "1"
			if tt.annotation {
				sbx.Annotations[agentsv1alpha1.AnnotationE2BNetwork] = `{"network":{}}`
			}
			authorized := sbx.DeepCopy()
			invalidate := func(current *agentsv1alpha1.Sandbox) {
				if tt.reserved {
					current.Labels[agentsv1alpha1.LabelSandboxReservedFailed] = agentsv1alpha1.True
				} else {
					current.Spec.ShutdownTime = ptr.To(metav1.NewTime(time.Now().Add(-time.Minute)))
				}
			}
			if !tt.annotation {
				invalidate(sbx)
				sbx.ResourceVersion = "2"
			}
			testCache, fc := newRetryUpdateTestCache(t, sbx, authorized, func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.UpdateOption) error {
				// Force a conflict on the first annotation write after authorization.
				if obj.GetResourceVersion() == authorized.ResourceVersion {
					var latest agentsv1alpha1.Sandbox
					require.NoError(t, c.Get(ctx, ctrlclient.ObjectKeyFromObject(obj), &latest))
					invalidate(&latest)
					require.NoError(t, c.Update(ctx, &latest))
				}
				return c.Update(ctx, obj, opts...)
			})
			err := AsSandbox(authorized, testCache).UpdateNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{AllowOut: []string{"8.8.8.8"}})
			require.ErrorIs(t, err, infra.ErrSandboxNotFound)
			var stored agentsv1alpha1.Sandbox
			require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKeyFromObject(sbx), &stored))
			assert.Equal(t, sbx.Annotations, stored.Annotations)
			var policies agentsv1alpha1.TrafficPolicyList
			require.NoError(t, fc.List(t.Context(), &policies))
			assert.Empty(t, policies.Items)
		})
	}
}

func TestNetworkPolicyRejectsForeignObjects(t *testing.T) {
	for _, kind := range []string{"Sandbox", "Pod", "TrafficPolicy"} {
		t.Run(kind, func(t *testing.T) {
			backend, fc := NewTestInfra(t)
			original := createTestSandbox("network-owner", "owner", agentsv1alpha1.SandboxRunning, true)
			original.UID = "original"
			current := original.DeepCopy()
			if kind == "Sandbox" {
				current.UID = "replacement"
			}
			CreateSandboxWithStatus(t, fc, current)
			s := AsSandbox(original, backend.Cache)
			foreign := sandboxOwnerRef(original)
			foreign.UID = "foreign"
			policy := infra.SandboxNetworkConfig{AllowOut: []string{"8.8.8.8"}}

			if kind == "Pod" {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
					Name: original.Name, Namespace: original.Namespace,
					OwnerReferences: []metav1.OwnerReference{foreign},
				}}
				require.NoError(t, fc.Create(t.Context(), pod))
			}
			if kind == "TrafficPolicy" {
				tp := buildTrafficPolicy([]string{"1.2.3.4/32"}, nil, nil, original.Namespace, s.GetSandboxID(), original, metav1.LabelSelector{})
				tp.OwnerReferences = []metav1.OwnerReference{foreign}
				require.NoError(t, fc.Create(t.Context(), tp))
			} else {
				require.ErrorIs(t, s.createNetworkPolicy(t.Context(), policy), claim.ErrSandboxIdentityChanged)
			}
			require.ErrorIs(t, s.UpdateNetworkPolicy(t.Context(), policy), claim.ErrSandboxIdentityChanged)
			if kind != "Pod" {
				require.ErrorIs(t, s.UpdateNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{}), claim.ErrSandboxIdentityChanged)
			}
			selected, err := s.SelectNetworkPolicy(t.Context())
			require.Nil(t, selected)
			var stored agentsv1alpha1.TrafficPolicyList
			require.NoError(t, fc.List(t.Context(), &stored))
			if kind == "TrafficPolicy" {
				require.ErrorIs(t, err, claim.ErrSandboxIdentityChanged)
				require.Len(t, stored.Items, 1)
				assert.Equal(t, foreign, stored.Items[0].OwnerReferences[0])
				assert.Equal(t, "1.2.3.4/32", stored.Items[0].Spec.Egress.Rules[0].To[0].CIDR)
			} else {
				require.NoError(t, err)
				assert.Empty(t, stored.Items)
			}
		})
	}
}

func TestTrafficPolicyWriteConflict(t *testing.T) {
	for _, clear := range []bool{true, false} {
		t.Run(fmt.Sprintf("clear=%t", clear), func(t *testing.T) {
			_, fc := NewTestInfra(t)
			sbx := createTestSandbox("network-conflict", "owner", agentsv1alpha1.SandboxRunning, true)
			sbx.UID = "sandbox-uid"
			CreateSandboxWithStatus(t, fc, sbx)
			tp := buildTrafficPolicy([]string{"1.2.3.4/32"}, nil, nil, sbx.Namespace, sandboxid.Resolve(sbx), sbx, metav1.LabelSelector{})
			tp.UID = "policy-uid"
			require.NoError(t, fc.Create(t.Context(), tp))
			conflicting := interceptor.NewClient(fc.(ctrlclient.WithWatch), interceptor.Funcs{
				List: func(ctx context.Context, c ctrlclient.WithWatch, list ctrlclient.ObjectList, opts ...ctrlclient.ListOption) error {
					require.NoError(t, c.List(ctx, list, opts...))
					tp.Spec.Priority++
					return c.Update(ctx, tp)
				},
				Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
					options := (&ctrlclient.DeleteOptions{}).ApplyOptions(opts)
					require.NotNil(t, options.Preconditions)
					require.Equal(t, &tp.UID, options.Preconditions.UID)
					return c.Delete(ctx, obj, opts...)
				},
			})
			s := AsSandbox(sbx, staticClientProvider{client: conflicting})
			var policy infra.SandboxNetworkConfig
			if !clear {
				policy.AllowOut = []string{"8.8.8.8"}
			}
			err := s.UpdateNetworkPolicy(t.Context(), policy)
			require.True(t, apierrors.IsConflict(err), "expected a version conflict, got %v", err)
			assert.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(err))
			var stored agentsv1alpha1.TrafficPolicy
			require.NoError(t, fc.Get(t.Context(), ctrlclient.ObjectKeyFromObject(tp), &stored))
			require.Equal(t, tp.Spec, stored.Spec)
		})
	}
}

func TestUpdateNetworkPolicyKeepsCachedFieldsReadOnly(t *testing.T) {
	for _, failPatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("patch_failure=%t", failPatch), func(t *testing.T) {
			sbx := createTestSandbox("network-readonly", "test-user", agentsv1alpha1.SandboxRunning, true)
			sbx.UID = "sandbox-uid"
			cached := buildTrafficPolicy([]string{"1.2.3.4/32"}, nil, nil, sbx.Namespace, sandboxid.Resolve(sbx), sbx, metav1.LabelSelector{})
			cached.Name = "cached-policy"
			cached.UID = "cached-uid"
			cached.ResourceVersion = "9"
			cached.Annotations["external"] = "preserved"
			before := cached.DeepCopy()
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			patchErr := fmt.Errorf("injected patch failure")
			patched := false
			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sbx).WithInterceptorFuncs(interceptor.Funcs{
				List: func(_ context.Context, _ ctrlclient.WithWatch, list ctrlclient.ObjectList, _ ...ctrlclient.ListOption) error {
					// Unsafe cache lists shallow-copy items, retaining shared maps.
					list.(*agentsv1alpha1.TrafficPolicyList).Items = []agentsv1alpha1.TrafficPolicy{*cached}
					return nil
				},
				Patch: func(_ context.Context, _ ctrlclient.WithWatch, obj ctrlclient.Object, patch ctrlclient.Patch, _ ...ctrlclient.PatchOption) error {
					patched = true
					data, err := patch.Data(obj)
					require.NoError(t, err)
					assert.Contains(t, string(data), "8.8.8.8/32")
					assert.Contains(t, string(data), `"resourceVersion":"9"`)
					assert.Contains(t, string(data), `"uid":"cached-uid"`)
					assert.Equal(t, "preserved", obj.GetAnnotations()["external"])
					// The client owns its request/response object and can update it.
					obj.GetAnnotations()["client-response"] = "updated"
					if failPatch {
						return patchErr
					}
					return nil
				},
			}).Build()
			s := AsSandbox(sbx, &staticClientProvider{client: fc})

			err := s.UpdateNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{AllowOut: []string{"8.8.8.8"}})
			if failPatch {
				require.ErrorIs(t, err, patchErr)
			} else {
				require.NoError(t, err)
			}
			assert.True(t, patched)
			assert.Equal(t, before, cached, "patching a policy must not mutate informer fields")
		})
	}
}

// TestTrafficPolicySelectorForPod pins the selector rule: select by
// LabelSandboxUID whenever the pod carries it, fall back to LabelSandboxName for
// pods generated before the controller stamped the UID label, and use the UID
// when the name is too long to be a label value at all.
func TestTrafficPolicySelectorForPod(t *testing.T) {
	const uid = "3f2b8c1e-9d47-4a06-b1c2-8e5f0a7d3c91"

	tests := []struct {
		name      string
		sbxName   string
		podExists bool
		podLabels map[string]string
		wantKey   string
		wantValue string
	}{
		{
			name:      "pod carries the UID label",
			sbxName:   "test-sandbox",
			podExists: true,
			podLabels: map[string]string{
				agentsv1alpha1.LabelSandboxUID:  uid,
				agentsv1alpha1.LabelSandboxName: "test-sandbox",
			},
			wantKey:   agentsv1alpha1.LabelSandboxUID,
			wantValue: uid,
		},
		{
			name:      "legacy pod without the UID label",
			sbxName:   "test-sandbox",
			podExists: true,
			podLabels: map[string]string{agentsv1alpha1.LabelSandboxName: "test-sandbox"},
			wantKey:   agentsv1alpha1.LabelSandboxName,
			wantValue: "test-sandbox",
		},
		{
			name:      "no pod yet",
			sbxName:   "test-sandbox",
			wantKey:   agentsv1alpha1.LabelSandboxName,
			wantValue: "test-sandbox",
		},
		{
			name:      "name at the label-value limit on a legacy pod",
			sbxName:   strings.Repeat("a", validation.LabelValueMaxLength),
			podExists: true,
			podLabels: map[string]string{
				agentsv1alpha1.LabelSandboxName: strings.Repeat("a", validation.LabelValueMaxLength),
			},
			wantKey:   agentsv1alpha1.LabelSandboxName,
			wantValue: strings.Repeat("a", validation.LabelValueMaxLength),
		},
		{
			name:      "name one past the label-value limit on a pod without the UID label",
			sbxName:   strings.Repeat("a", validation.LabelValueMaxLength+1),
			podExists: true,
			wantKey:   agentsv1alpha1.LabelSandboxUID,
			wantValue: uid,
		},
		{
			name:      "name far past the label-value limit with no pod",
			sbxName:   strings.Repeat("a", 200),
			wantKey:   agentsv1alpha1.LabelSandboxUID,
			wantValue: uid,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			owner := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: tt.sbxName, UID: uid},
			}
			var pod *corev1.Pod
			if tt.podExists {
				pod = &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: tt.sbxName, Labels: tt.podLabels},
				}
			}

			selector := trafficPolicySelectorForPod(owner, pod)

			assert.Len(t, selector.MatchLabels, 1, "the selector must match on exactly one label")
			assert.Equal(t, tt.wantValue, selector.MatchLabels[tt.wantKey])
			for k, v := range selector.MatchLabels {
				assert.Empty(t, validation.IsQualifiedName(k), "selector key %q is not a qualified name", k)
				assert.Empty(t, validation.IsValidLabelValue(v), "selector value %q for key %q is not a valid label value", v, k)
			}
		})
	}
}

func TestTrafficPolicySelectorIgnoresStalePodUID(t *testing.T) {
	backend, fc := NewTestInfra(t)
	sbx := createTestSandbox("recreated", "owner", agentsv1alpha1.SandboxRunning, true)
	sbx.UID = "new-uid"
	CreateSandboxWithStatus(t, fc, sbx)
	old := sandboxOwnerRef(sbx)
	old.UID = "old-uid"
	require.NoError(t, fc.Create(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: sbx.Namespace, Name: sbx.Name,
		OwnerReferences: []metav1.OwnerReference{old},
		Labels:          map[string]string{agentsv1alpha1.LabelSandboxUID: string(old.UID)},
	}}))
	require.NoError(t, AsSandbox(sbx, backend.Cache).createNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{AllowOut: []string{"example.com"}}))
	var policies agentsv1alpha1.TrafficPolicyList
	require.NoError(t, fc.List(t.Context(), &policies))
	require.Len(t, policies.Items, 1)
	assert.Equal(t, map[string]string{agentsv1alpha1.LabelSandboxUID: string(sbx.UID)}, policies.Items[0].Spec.Selector.MatchLabels)
}

// TestUpdateNetworkPolicy_RecomputesStaleSelector verifies that reconciling a
// TrafficPolicy whose recorded selector no longer describes the pod converges
// back to the derived one. The selector is derived from the pod's identity
// labels on every reconcile, so recomputing it is what lets a policy matching
// nothing start matching again after its pod is recreated.
func TestUpdateNetworkPolicy_RecomputesStaleSelector(t *testing.T) {
	infraInstance, fc := NewTestInfra(t)

	sbx := createTestSandbox("network-stale-selector-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true)
	sbx.UID = "sandbox-uid"
	CreateSandboxWithStatus(t, fc, sbx)
	require.NoError(t, fc.Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       sbx.Namespace,
			Name:            sbx.Name,
			OwnerReferences: []metav1.OwnerReference{sandboxOwnerRef(sbx)},
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxUID:  string(sbx.UID),
				agentsv1alpha1.LabelSandboxName: sbx.Name,
			},
		},
	}))

	var sandbox infra.Sandbox
	require.Eventually(t, func() bool {
		var err error
		sandbox, err = infraInstance.GetSandbox(t.Context(), infra.GetSandboxOptions{
			SandboxID: sandboxid.Resolve(sbx),
			Namespace: sbx.Namespace,
		})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	require.NoError(t, sandbox.(*Sandbox).createNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{
		AllowOut: []string{"1.2.3.4"},
	}))

	sandboxID := sandboxid.Resolve(sbx)
	listPolicies := func() *agentsv1alpha1.TrafficPolicy {
		tpList := &agentsv1alpha1.TrafficPolicyList{}
		require.NoError(t, fc.List(t.Context(), tpList,
			ctrlclient.InNamespace(sbx.Namespace),
			ctrlclient.MatchingFields{cache.IndexTrafficPolicySandboxID: sandboxID},
		))
		require.Len(t, tpList.Items, 1)
		return &tpList.Items[0]
	}

	// Leave behind a selector the pod cannot satisfy: the pod carries the UID
	// label, so a name-selected policy is stale for this sandbox.
	stale := listPolicies()
	stale.Spec.Selector = metav1.LabelSelector{
		MatchLabels: map[string]string{agentsv1alpha1.LabelSandboxName: sbx.Name},
	}
	require.NoError(t, fc.Update(t.Context(), stale))

	require.NoError(t, sandbox.UpdateNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{
		AllowOut: []string{"1.2.3.4"},
		DenyOut:  []string{"10.0.0.0/8"},
	}))

	updated := listPolicies()
	assert.Equal(t, metav1.LabelSelector{
		MatchLabels: map[string]string{agentsv1alpha1.LabelSandboxUID: string(sbx.UID)},
	}, updated.Spec.Selector, "the reconcile should re-derive the selector from the pod identity labels")

	// The rules themselves must still be replaced.
	result, err := sandbox.SelectNetworkPolicy(t.Context())
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, []string{"1.2.3.4/32"}, result.AllowOut)
	assert.ElementsMatch(t, []string{"10.0.0.0/8"}, result.DenyOut)
}

// staticClientProvider is a cache.Provider test double that serves one fixed
// client. The embedded Provider is nil: tests using it only call GetClient.
type staticClientProvider struct {
	cache.Provider
	client ctrlclient.Client
}

func (p staticClientProvider) GetClient() ctrlclient.Client { return p.client }

// newPodGetErrClient builds a fake client wired with the cache's field indexes
// (so a TrafficPolicy List still succeeds) whose Get fails for Pods only.
func newPodGetErrClient(t *testing.T) ctrlclient.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, idx := range cache.GetIndexFuncs() {
		builder = builder.WithIndex(idx.Obj, idx.FieldName, idx.Extract)
	}
	return builder.WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if _, isPod := obj.(*corev1.Pod); isPod {
				return fmt.Errorf("injected pod get failure")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()
}

// TestTrafficPolicySelector_UsesBoundPodName verifies the selector inspects
// the Pod bound to the Sandbox rather than a Pod carrying the Sandbox name.
func TestTrafficPolicySelector_UsesBoundPodName(t *testing.T) {
	sbx := createTestSandbox("selector-bound-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true)
	sbx.UID = "selector-bound-uid"
	sbx.Status.PodInfo.Name = "bound-pod"

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: sbx.Namespace,
			Name:      sbx.Name,
			Labels:    map[string]string{agentsv1alpha1.LabelSandboxName: sbx.Name},
		}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace:       sbx.Namespace,
			Name:            "bound-pod",
			OwnerReferences: []metav1.OwnerReference{sandboxOwnerRef(sbx)},
			Labels:          map[string]string{agentsv1alpha1.LabelSandboxUID: string(sbx.UID)},
		}},
	).Build()

	selector, err := (&Sandbox{Sandbox: sbx}).trafficPolicySelector(t.Context(), fc)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{agentsv1alpha1.LabelSandboxUID: string(sbx.UID)}, selector.MatchLabels)
}

// TestCreateNetworkPolicyRefreshesBeforeSelector verifies the selector and
// TrafficPolicy are derived from the refreshed Sandbox observation rather than
// a stale wrapper snapshot.
func TestCreateNetworkPolicyRefreshesBeforeSelector(t *testing.T) {
	original := createTestSandbox("refresh-first-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true)
	original.UID = "sandbox-uid"
	original.ResourceVersion = "1"
	latest := original.DeepCopy()
	latest.ResourceVersion = "2"
	latest.Status.PodInfo.Name = "bound-pod"

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	var created *agentsv1alpha1.TrafficPolicy
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		latest,
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace:       original.Namespace,
			Name:            "bound-pod",
			OwnerReferences: []metav1.OwnerReference{sandboxOwnerRef(original)},
			Labels:          map[string]string{agentsv1alpha1.LabelSandboxUID: string(original.UID)},
		}},
	).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ ctrlclient.WithWatch, obj ctrlclient.Object, _ ...ctrlclient.CreateOption) error {
			created = obj.(*agentsv1alpha1.TrafficPolicy).DeepCopy()
			return nil
		},
	}).Build()
	s := &Sandbox{Sandbox: original, Cache: staticClientProvider{client: fc}}

	require.NoError(t, s.createNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{AllowOut: []string{"1.2.3.4"}}))
	require.NotNil(t, created)
	assert.Equal(t, map[string]string{agentsv1alpha1.LabelSandboxUID: string(original.UID)}, created.Spec.Selector.MatchLabels)
	assert.Equal(t, "2", s.ResourceVersion)
	route, err := s.GetRoute(t.Context())
	require.NoError(t, err)
	require.Equal(t, latest.ResourceVersion, route.ResourceVersion)
	require.Equal(t, s.Describe().IP, route.IP)
}

// TestTrafficPolicySelector_PodGetError covers the non-NotFound branch: a pod
// read that fails for any other reason must surface as an error rather than
// silently falling back to a selector that may match nothing.
func TestTrafficPolicySelector_PodGetError(t *testing.T) {
	sbx := &Sandbox{Sandbox: createTestSandbox("selector-err-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true)}

	_, err := sbx.trafficPolicySelector(t.Context(), newPodGetErrClient(t))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get pod")
}

// Cleanup must survive request cancellation, and only an accepted deletion releases quota.
func TestInstallNetworkPolicyFailure(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rejectDelete bool
	}{
		{name: "accepted"},
		{name: "rejected", rejectDelete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obj := createTestSandbox("create-err-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true)
			obj.UID = "sandbox-uid"
			obj.Annotations[agentsv1alpha1.AnnotationLock] = "reserved"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			deletes := 0
			client := interceptor.NewClient(newPodGetErrClient(t).(ctrlclient.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, target ctrlclient.Object, opts ...ctrlclient.GetOption) error {
					err := c.Get(ctx, key, target, opts...)
					if err != nil {
						cancel()
					}
					return err
				},
				Delete: func(cleanup context.Context, c ctrlclient.WithWatch, target ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
					deletes++
					require.ErrorIs(t, ctx.Err(), context.Canceled)
					require.NoError(t, cleanup.Err())
					deadline, ok := cleanup.Deadline()
					require.True(t, ok)
					require.LessOrEqual(t, time.Until(deadline), claim.DefaultCleanupTimeout)
					if tc.rejectDelete {
						return assert.AnError
					}
					return c.Delete(cleanup, target, opts...)
				},
			})
			require.NoError(t, client.Create(ctx, obj))
			sbx := AsSandbox(obj, staticClientProvider{client: client})
			var released []string
			err := sbx.installNetworkPolicy(ctx, infra.CreateSandboxOptions{
				User:    "test-user",
				Network: &infra.SandboxNetworkConfig{AllowOut: []string{"1.2.3.4"}},
				Admission: &infra.SandboxAdmission{
					Acquire: func(context.Context, string, infra.SandboxResource) error { return nil },
					Release: func(ctx context.Context, lock string) error {
						require.NoError(t, ctx.Err())
						released = append(released, lock)
						return nil
					},
				},
			})
			var installErr *managererrors.SandboxNetworkInstallError
			require.ErrorAs(t, err, &installErr)
			require.Equal(t, obj.Namespace, installErr.Namespace)
			require.Equal(t, obj.Name, installErr.Name)
			require.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(err))
			require.ErrorContains(t, err, "failed to get pod")
			require.ErrorContains(t, err, fmt.Sprintf("clean up sandbox: %t", !tc.rejectDelete))
			require.Equal(t, 1, deletes)
			if tc.rejectDelete {
				require.Empty(t, released)
			} else {
				require.Equal(t, []string{"reserved"}, released)
			}
		})
	}
}

// TestUpdateNetworkPolicy_PodGetError covers UpdateNetworkPolicy aborting when
// the selector's pod read fails, after the existing-policy List has succeeded.
func TestUpdateNetworkPolicy_PodGetError(t *testing.T) {
	sbx := &Sandbox{
		Sandbox: createTestSandbox("update-err-sandbox", "test-user", agentsv1alpha1.SandboxRunning, true),
		Cache:   staticClientProvider{client: newPodGetErrClient(t)},
	}
	sbx.UID = "sandbox-uid"
	require.NoError(t, sbx.Cache.GetClient().Create(t.Context(), sbx.Sandbox))

	err := sbx.UpdateNetworkPolicy(t.Context(), infra.SandboxNetworkConfig{AllowOut: []string{"1.2.3.4"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to get pod")
}
