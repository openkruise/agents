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
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openkruise/agents/pkg/servers/e2b/models"
)

var (
	testRandomPart  = "${e2b.secrets.v2." + strings.Repeat("a", 43) + "}"
	otherRandomPart = "${e2b.secrets.v2." + strings.Repeat("b", 43) + "}"
)

func headerRule(name, value string) models.SandboxNetworkRule {
	return models.SandboxNetworkRule{Transform: &models.SandboxNetworkTransform{
		Headers: map[string]string{name: value},
	}}
}

func TestScanSecretPlaceholders(t *testing.T) {
	tests := []struct {
		name       string
		value      string
		wantRefs   []string
		wantRandom bool
		wantErr    error
	}{
		{name: "no placeholder", value: "Bearer plain"},
		{name: "name placeholder", value: "Bearer ${e2b.secrets.db}", wantRefs: []string{"e2b.secrets.db"}},
		{name: "randomized placeholder", value: testRandomPart, wantRefs: []string{"e2b.secrets.v2." + strings.Repeat("a", 43)}, wantRandom: true},
		{name: "two references", value: "${e2b.secrets.a}${e2b.secrets.b}", wantRefs: []string{"e2b.secrets.a", "e2b.secrets.b"}},
		{name: "other template text is ignored", value: "${HOME} ${e2bx.y} ${e2b.secrets} ${e2b.other.x} ${e2b.${x}}"},
		// Like E2B, only the two known starts are parsed: other ${...} text around
		// a reference is opaque and the reference still counts.
		{name: "reference wrapped in other template text", value: "${x.${e2b.secrets.db}}", wantRefs: []string{"e2b.secrets.db"}},
		{name: "reference after an e2b-named template", value: "${e2b.other.${e2b.secrets.db}}", wantRefs: []string{"e2b.secrets.db"}},
		{name: "unclosed", value: "Bearer ${e2b.secrets.db", wantErr: errUnclosedPlaceholder},
		{name: "unclosed identity token", value: "${e2b.identity.tokens.github", wantErr: errUnclosedPlaceholder},
		// A placeholder inside the name of another is nested.
		{name: "nested", value: "${e2b.secrets.${e2b.secrets.db}}", wantErr: errNestedPlaceholder},
		{name: "nested identity token", value: "${e2b.secrets.${e2b.identity.tokens.github}}", wantErr: errNestedPlaceholder},
		// Unknown template text in the name is not nested; it fails the name check.
		{name: "template text in the name", value: "${e2b.secrets.${x}}", wantErr: errMalformedSecretPlaceholder},
		{name: "empty name", value: "${e2b.secrets.}", wantErr: errMalformedSecretPlaceholder},
		{name: "invalid name", value: "${e2b.secrets.bad name}", wantErr: errMalformedSecretPlaceholder},
		{name: "malformed randomized", value: "${e2b.secrets.v2.short}", wantErr: errMalformedRandomized},
		{name: "identity token", value: "${e2b.identity.tokens.github}", wantErr: errIdentityTokenPlaceholder},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refs, randomized, err := scanSecretPlaceholders(tt.value)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantRefs, refs)
			assert.Equal(t, tt.wantRandom, randomized)
		})
	}
}

func TestValidateSecretPlaceholders(t *testing.T) {
	refs := func(n int) []models.SandboxNetworkRule {
		rules := make([]models.SandboxNetworkRule, 0, n)
		for i := 0; i < n; i++ {
			rules = append(rules, headerRule(fmt.Sprintf("X-%d", i), fmt.Sprintf("${e2b.secrets.s%d}", i)))
		}
		return rules
	}

	tests := []struct {
		name      string
		rules     map[string][]models.SandboxNetworkRule
		wantFound bool
		wantErr   string
	}{
		{name: "empty", rules: nil},
		{name: "no transform", rules: map[string][]models.SandboxNetworkRule{"api.example.com": {{}}}},
		{name: "plain header values", rules: map[string][]models.SandboxNetworkRule{"api.example.com": {headerRule("X-Test", "plain")}}},
		{name: "name placeholder", rules: map[string][]models.SandboxNetworkRule{"api.example.com": {headerRule("Authorization", "Bearer ${e2b.secrets.db}")}}, wantFound: true},
		{
			name: "randomized placeholder",
			rules: map[string][]models.SandboxNetworkRule{"api.example.com": {
				headerRule("X-A", testRandomPart), headerRule("x-b", testRandomPart),
			}},
			wantFound: true,
		},
		{name: "at the per-domain limit", rules: map[string][]models.SandboxNetworkRule{"api.example.com": refs(maxSecretReferencesPerDomain)}, wantFound: true},
		{
			name:      "repeated reference counts once",
			rules:     map[string][]models.SandboxNetworkRule{"api.example.com": append(refs(maxSecretReferencesPerDomain), headerRule("X-Again", "${e2b.secrets.s0}"))},
			wantFound: true,
		},
		{
			name:    "over the per-domain limit",
			rules:   map[string][]models.SandboxNetworkRule{"api.example.com": refs(maxSecretReferencesPerDomain + 1)},
			wantErr: fmt.Sprintf("network.rules[0]: %d distinct secret references exceed the maximum of %d", maxSecretReferencesPerDomain+1, maxSecretReferencesPerDomain),
		},
		{
			name:    "placeholder in a header name reports the position only",
			rules:   map[string][]models.SandboxNetworkRule{"api.example.com": {headerRule("${e2b.secrets.db}", "v")}},
			wantErr: "network.rules[0][0].transform.headers: placeholders are only allowed in header values",
		},
		{
			name:    "placeholder in a domain reports the sorted index only",
			rules:   map[string][]models.SandboxNetworkRule{"z.example.com": {headerRule("X-Test", "plain")}, "${e2b.secrets.db}": {headerRule("X-Test", "plain")}},
			wantErr: "network.rules[0]: placeholders are only allowed in header values",
		},
		{
			name:    "malformed placeholder reports the position only",
			rules:   map[string][]models.SandboxNetworkRule{"api.example.com": {headerRule("X-Test", "Bearer ${e2b.secrets.bad name}")}},
			wantErr: "network.rules[0][0].transform.headers: malformed secret placeholder: expected ${e2b.secrets.<name>}",
		},
		{
			name:    "identity token placeholder",
			rules:   map[string][]models.SandboxNetworkRule{"api.example.com": {headerRule("X-Test", "${e2b.identity.tokens.github}")}},
			wantErr: "network.rules[0][0].transform.headers: identity token placeholders are not supported",
		},
		{
			name:    "unclosed placeholder",
			rules:   map[string][]models.SandboxNetworkRule{"api.example.com": {headerRule("X-Test", "${e2b.secrets.db")}},
			wantErr: "network.rules[0][0].transform.headers: unclosed placeholder",
		},
		{
			name: "repeated randomized header across transforms",
			rules: map[string][]models.SandboxNetworkRule{"api.example.com": {
				headerRule("X-Token", testRandomPart), headerRule("x-token", testRandomPart),
			}},
			wantErr: "network.rules[0][1].transform.headers: a randomized placeholder is set under a header name that already carries one (header names are case-insensitive)",
		},
		{
			name: "the same randomized header name in another domain is independent",
			rules: map[string][]models.SandboxNetworkRule{
				"a.example.com": {headerRule("X-Token", testRandomPart)},
				"b.example.com": {headerRule("X-Token", testRandomPart)},
			},
			wantFound: true,
		},
		{
			name: "a value a later transform overrides still takes part",
			rules: map[string][]models.SandboxNetworkRule{"api.example.com": {
				headerRule("X-Test", "${e2b.secrets.db}"), headerRule("X-Test", "${e2b.identity.tokens.github}"),
			}},
			wantErr: "network.rules[0][1].transform.headers: identity token placeholders are not supported",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			found, err := validateSecretPlaceholders(tt.rules)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Equal(t, tt.wantErr, err.Error())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantFound, found)
		})
	}
}

func TestRejectPlaceholdersOutsideHeaderValue(t *testing.T) {
	tests := []struct {
		name    string
		values  []string
		wantErr bool
	}{
		{name: "empty"},
		{name: "plain text", values: []string{"api.example.com", "Bearer token"}},
		{name: "other template text", values: []string{"${HOME}", "${e2bx.y}"}},
		{name: "name placeholder", values: []string{"plain", "${e2b.secrets.db}"}, wantErr: true},
		{name: "randomized placeholder", values: []string{testRandomPart}, wantErr: true},
		{name: "unclosed text", values: []string{"${e2b."}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := rejectPlaceholdersOutsideHeaderValue("field", tt.values...)
			if !tt.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, errPlaceholderOutsideHeaderValue)
			assert.Equal(t, "field: placeholders are only allowed in header values", err.Error())
		})
	}
}

func TestRejectPlaceholdersInDestinations(t *testing.T) {
	require.NoError(t, rejectPlaceholdersInDestinations([]string{"api.example.com"}, []string{"10.0.0.0/8"}))

	err := rejectPlaceholdersInDestinations([]string{"api.example.com", testRandomPart}, nil)
	require.ErrorIs(t, err, errPlaceholderOutsideHeaderValue)
	// The randomized placeholder is a credential and must not be echoed.
	assert.Equal(t, "network.allowOut[1]: placeholders are only allowed in header values", err.Error())

	err = rejectPlaceholdersInDestinations(nil, []string{testRandomPart})
	require.ErrorIs(t, err, errPlaceholderOutsideHeaderValue)
	assert.Equal(t, "network.denyOut[0]: placeholders are only allowed in header values", err.Error())
}
