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
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/utils/network"
)

// validInlineRulesJSON is the minimal accepted inline security-rules payload.
const validInlineRulesJSON = `[{"name":"trace-header","match":[{"domains":["api.example.com"]}],` +
	`"actions":{"headerManipulation":{"set":[{"name":"x-e2e-trace","value":"abc123"}]}}}]`

func TestResolveSecurityRules_NetworkRules(t *testing.T) {
	tests := []struct {
		name        string
		allowOut    []string
		rules       map[string][]models.SandboxNetworkRule
		wantRules   int
		expectError string
	}{
		{
			name:     "transform headers become one rule per domain",
			allowOut: []string{"api.example.com", "api.other.com"},
			rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{
					Headers: map[string]string{"X-E2E-Trace": "abc"},
				}}},
				"api.other.com": {{Transform: &models.SandboxNetworkTransform{
					Headers: map[string]string{"Authorization": "Bearer t"},
				}}},
			},
			wantRules: 2,
		},
		{
			name:     "same domain rules merge with later value replacing",
			allowOut: []string{"api.example.com"},
			rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {
					{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-A": "first", "X-B": "keep"}}},
					{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-A": "second"}}},
				},
			},
			wantRules: 1,
		},
		{
			name: "rule without transform produces no security rule",
			rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{}},
			},
			wantRules: 0,
		},
		{
			name: "domains folding to the same sanitized name both accepted",
			rules: map[string][]models.SandboxNetworkRule{
				"a_b.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-A": "1"}}}},
				"a-b.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-B": "2"}}}},
			},
			wantRules: 2,
		},
		{
			name: "open-egress mode accepts transforms without allowOut",
			rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-A": "1"}}}},
			},
			wantRules: 1,
		},
		{
			name:     "transform domain absent from allowOut accepted",
			allowOut: []string{"api.other.com"},
			rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-A": "1"}}}},
			},
			wantRules: 1,
		},
		{
			name:     "wildcard rule domain accepted alongside concrete allowOut",
			allowOut: []string{"api.example.com"},
			rules: map[string][]models.SandboxNetworkRule{
				"*.example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-A": "1"}}}},
			},
			wantRules: 1,
		},
		{
			name: "empty domain key rejected",
			rules: map[string][]models.SandboxNetworkRule{
				"": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-A": "1"}}}},
			},
			expectError: "empty domain key",
		},
		{
			name: "case-variant duplicate keys in one map rejected",
			rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-A": "one", "x-a": "two"}}}},
			},
			expectError: "same header",
		},
		{
			name: "case-variant domain keys rejected with domain-level error",
			rules: map[string][]models.SandboxNetworkRule{
				"Example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"x-one": "1"}}}},
				"example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"x-two": "2"}}}},
			},
			expectError: "same domain",
		},
		{
			name: "Host header in transform rejected",
			rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"Host": "evil.com"}}}},
			},
			expectError: "Host cannot be modified",
		},
		{
			name: "invalid header name rejected",
			rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X A": "1"}}}},
			},
			expectError: "header name",
		},
		{
			name: "header name over limit rejected",
			rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{strings.Repeat("h", network.MaxHeaderNameLength+1): "1"}}}},
			},
			expectError: "header name exceeds 256 characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := &models.NewSandboxRequest{
				Network: &models.SandboxNetworkConfig{AllowOut: tt.allowOut, Rules: tt.rules},
			}
			got, err := resolveSecurityRules(request)
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}
			require.NoError(t, err)
			if tt.wantRules == 0 {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, tt.wantRules, len(got))
		})
	}
}

// Domains keep their header assignments and names are normalized to lowercase.
func TestResolveSecurityRules_NetworkNormalizedShape(t *testing.T) {
	request := &models.NewSandboxRequest{
		Network: &models.SandboxNetworkConfig{
			AllowOut: []string{"a.example.com", "b.example.com"},
			Rules: map[string][]models.SandboxNetworkRule{
				"b.example.com": {{Transform: &models.SandboxNetworkTransform{
					Headers: map[string]string{"X-B": "2", "X-A": "1"},
				}}},
				"a.example.com": {{Transform: &models.SandboxNetworkTransform{
					Headers: map[string]string{"X-E2E-Trace": "abc"},
				}}},
			},
		},
	}

	got, err := resolveSecurityRules(request)
	require.NoError(t, err)

	assert.Equal(t, map[string]map[string]string{
		"a.example.com": {"x-e2e-trace": "abc"},
		"b.example.com": {"x-a": "1", "x-b": "2"},
	}, got)
}

// TestResolveSecurityRules_NoInput verifies requests without either entry keep
// today's behavior: no annotation value is produced.
func TestResolveSecurityRules_NoInput(t *testing.T) {
	got, err := resolveSecurityRules(&models.NewSandboxRequest{})
	require.NoError(t, err)
	assert.Empty(t, got)

	// network present but without rules is still no input
	request := &models.NewSandboxRequest{
		Network: &models.SandboxNetworkConfig{AllowOut: []string{"api.example.com"}},
	}
	got, err = resolveSecurityRules(request)
	require.NoError(t, err)
	assert.Empty(t, got)
}

// TestCreateSandbox_SecurityRules verifies both input forms and their validation during delivery.
func TestCreateSandbox_SecurityRules(t *testing.T) {
	controller, client, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()
	const template = "test-inline-rules"
	defer CreateSandboxPool(t, controller, template, 4)()

	t.Run("metadata supplies native rules", func(t *testing.T) {
		created, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: template,
			Metadata: map[string]string{
				models.ExtensionKeySecurityRules:   validInlineRulesJSON,
				models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True,
			},
		}, nil, user))
		require.Nil(t, apiErr)
		sbx := GetSandbox(t, created.Body.SandboxID, client)
		assert.JSONEq(t, validInlineRulesJSON, sbx.Annotations[agentsv1alpha1.AnnotationSecurityRules])
		assert.NotContains(t, sbx.Annotations, models.ExtensionKeySecurityRules)
	})

	for _, tt := range []struct {
		name     string
		allowOut []string
	}{
		{"listed transform domain", []string{"api.example.com"}},
		{"open egress", nil},
		{"unlisted transform domain", []string{"api.other.com"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			created, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: template,
				Metadata:   map[string]string{models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True},
				Network: &models.SandboxNetworkConfig{
					AllowOut: tt.allowOut,
					Rules: map[string][]models.SandboxNetworkRule{
						"api.example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-E2E-Trace": "abc"}}}},
					},
				},
			}, nil, user))
			require.Nil(t, apiErr)
			sbx := GetSandbox(t, created.Body.SandboxID, client)
			var rules []map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(sbx.Annotations[agentsv1alpha1.AnnotationSecurityRules]), &rules))
			require.Len(t, rules, 1)
			assert.JSONEq(t, `[{"domains":["api.example.com"]}]`, string(rules[0]["match"]))
			assert.JSONEq(t, `{"headerManipulation":{"set":[{"name":"x-e2e-trace","value":"abc"}]}}`, string(rules[0]["actions"]))
		})
	}

	conflictMessage := fmt.Sprintf("metadata key %q and network.rules are mutually exclusive: use exactly one entry for inline security rules", models.ExtensionKeySecurityRules)
	for _, tt := range []struct {
		name       string
		inline     string
		transforms []models.SandboxNetworkRule
		want       string
	}{
		{"inline and headers", validInlineRulesJSON, []models.SandboxNetworkRule{{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-A": "1"}}}}, conflictMessage},
		{"inline and an empty transform", validInlineRulesJSON, []models.SandboxNetworkRule{{}}, conflictMessage},
		{"conflict precedes native rule validation", `[{}]`, []models.SandboxNetworkRule{{}}, conflictMessage},
		{"invalid headers precede the source conflict", validInlineRulesJSON, []models.SandboxNetworkRule{{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"Host": "example.com"}}}}, `network.rules["api.example.com"][0].transform.headers: Host cannot be modified`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: template,
				Metadata:   map[string]string{models.ExtensionKeySecurityRules: tt.inline},
				Network:    &models.SandboxNetworkConfig{Rules: map[string][]models.SandboxNetworkRule{"api.example.com": tt.transforms}},
			}, nil, user))
			require.NotNil(t, apiErr)
			require.Equal(t, 400, apiErr.Code)
			require.Equal(t, tt.want, apiErr.Message)
		})
	}

	for _, tt := range []struct {
		name  string
		rules string
	}{
		{name: "invalid timeout precedes the source conflict", rules: validInlineRulesJSON},
		{name: "invalid timeout precedes malformed inline rules", rules: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				Timeout: -1, TemplateID: "missing-template",
				Metadata: map[string]string{models.ExtensionKeySecurityRules: tt.rules},
				Network:  &models.SandboxNetworkConfig{Rules: map[string][]models.SandboxNetworkRule{"api.example.com": {{}}}},
			}, nil, user))
			require.NotNil(t, apiErr)
			require.Equal(t, 400, apiErr.Code)
			require.Contains(t, apiErr.Message, "timeout should between")
		})
	}

	t.Run("unsupported egressProxy shape rejected with 400", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: "t",
			Network: &models.SandboxNetworkConfig{
				EgressProxy: json.RawMessage(`{"address":"http://proxy:8080"}`),
			},
		}, nil, user)
		_, apiErr := controller.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, 400, apiErr.Code)
		assert.Contains(t, apiErr.Message, "egressProxy is not supported")
	})

	t.Run("empty metadata value rejected with 400", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: template,
			Metadata: map[string]string{
				models.ExtensionKeySecurityRules: "",
			},
		}, nil, user)
		_, apiErr := controller.CreateSandbox(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, 400, apiErr.Code)
		assert.Equal(t, fmt.Sprintf("Bad extension param: metadata key %q must not be empty: provide a security-rules JSON array or omit the key", models.ExtensionKeySecurityRules), apiErr.Message)
	})

	t.Run("empty metadata value plus network rules rejected with 400", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: template,
			Metadata: map[string]string{
				models.ExtensionKeySecurityRules: "",
			},
			Network: &models.SandboxNetworkConfig{
				Rules: map[string][]models.SandboxNetworkRule{
					"api.example.com": {{Transform: &models.SandboxNetworkTransform{
						Headers: map[string]string{"X-A": "1"},
					}}},
				},
			},
		}, nil, user)
		_, apiErr := controller.CreateSandbox(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, 400, apiErr.Code)
		assert.Contains(t, apiErr.Message, "must not be empty")
	})

	t.Run("trailing second JSON value rejected with 400", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: template,
			Metadata: map[string]string{
				models.ExtensionKeySecurityRules: validInlineRulesJSON + validInlineRulesJSON,
			},
		}, nil, user)
		_, apiErr := controller.CreateSandbox(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, 400, apiErr.Code)
		assert.Contains(t, apiErr.Message, "exactly one security-rules JSON array value")
	})

	t.Run("case-insensitive duplicate set names rejected with 400", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: template,
			Metadata: map[string]string{
				models.ExtensionKeySecurityRules: `[{"name":"r1","match":[{"domains":["api.example.com"]}],` +
					`"actions":{"headerManipulation":{"set":[{"name":"x-dup","value":"a"},{"name":"x-dup","value":"b"}]}}}]`,
			},
		}, nil, user)
		_, apiErr := controller.CreateSandbox(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, 400, apiErr.Code)
		assert.Contains(t, apiErr.Message, "appears more than once in set")
	})
}

// TestResolveSecurityRulesUpdate pins the PUT replacement semantics: absent
// keeps, explicit empty clears, and a non-empty map is validated like the
// creation path.
func TestResolveSecurityRulesUpdate(t *testing.T) {
	t.Run("absent rules keep the existing chain", func(t *testing.T) {
		got, err := resolveSecurityRulesUpdate(&models.SandboxNetworkUpdateConfig{
			AllowOut: []string{"1.2.3.4"},
		})
		require.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("top-level maskRequestHost rejected", func(t *testing.T) {
		_, err := resolveSecurityRulesUpdate(&models.SandboxNetworkUpdateConfig{
			MaskRequestHost: ptrString("masked.example.com"),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "maskRequestHost is not supported")
	})

	t.Run("top-level egressProxy rejected", func(t *testing.T) {
		_, err := resolveSecurityRulesUpdate(&models.SandboxNetworkUpdateConfig{
			EgressProxy: json.RawMessage(`{"address":"http://proxy:8080"}`),
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "egressProxy is not supported")
	})

	t.Run("explicit empty object clears the chain", func(t *testing.T) {
		got, err := resolveSecurityRulesUpdate(&models.SandboxNetworkUpdateConfig{
			Rules: map[string][]models.SandboxNetworkRule{},
		})
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("rules without effective transform clear the chain", func(t *testing.T) {
		got, err := resolveSecurityRulesUpdate(&models.SandboxNetworkUpdateConfig{
			Rules: map[string][]models.SandboxNetworkRule{"api.example.com": {{}}},
		})
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.Empty(t, got)
	})

	t.Run("open-egress replacement without allowOut accepted", func(t *testing.T) {
		got, err := resolveSecurityRulesUpdate(&models.SandboxNetworkUpdateConfig{
			Rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{
					Headers: map[string]string{"X-A": "1"},
				}}},
			},
		})
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.NotEmpty(t, got)
	})

	t.Run("replacement domain absent from the update's allowOut accepted", func(t *testing.T) {
		got, err := resolveSecurityRulesUpdate(&models.SandboxNetworkUpdateConfig{
			AllowOut: []string{"api.other.com"},
			Rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{
					Headers: map[string]string{"X-A": "1"},
				}}},
			},
		})
		require.NoError(t, err)
		assert.NotNil(t, got)
		assert.NotEmpty(t, got)
	})

	t.Run("valid replacement produces the normalized chain", func(t *testing.T) {
		got, err := resolveSecurityRulesUpdate(&models.SandboxNetworkUpdateConfig{
			AllowOut: []string{"api.example.com"},
			Rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{
					Headers: map[string]string{"X-E2E-Trace": "updated"},
				}}},
			},
		})
		require.NoError(t, err)
		assert.NotNil(t, got)
		rules := got
		require.Len(t, rules, 1)
		assert.Equal(t, map[string]string{"x-e2e-trace": "updated"}, rules["api.example.com"])
	})
}

// TestUpdateSandboxNetwork_RulesReplaced covers the PUT boundary end to end:
// replace writes the annotation, explicit empty clears it, absent keeps it,
// and an invalid replacement returns 400 without touching the sandbox.
func TestUpdateSandboxNetwork_RulesReplaced(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()
	templateName := "test-rules-update-template"
	cleanup := CreateSandboxPool(t, controller, templateName, 10)
	defer cleanup()
	user := adminTestUser()

	createResp, createErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True,
		},
		Network: &models.SandboxNetworkConfig{
			AllowOut: []string{"api.example.com"},
			Rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{
					Headers: map[string]string{"X-E2E-Trace": "created"},
				}}},
			},
		},
	}, nil, user))
	require.Nil(t, createErr)
	sandboxID := createResp.Body.SandboxID

	readAnnotation := func() (string, bool) {
		sbxList := &agentsv1alpha1.SandboxList{}
		require.NoError(t, getTestCRClient(controller).List(t.Context(), sbxList, ctrlclient.InNamespace(Namespace)))
		for i := range sbxList.Items {
			if sandboxid.Resolve(&sbxList.Items[i]) == sandboxID {
				v, ok := sbxList.Items[i].Annotations[agentsv1alpha1.AnnotationSecurityRules]
				return v, ok
			}
		}
		t.Fatalf("sandbox %s not found", sandboxID)
		return "", false
	}

	v, ok := readAnnotation()
	require.True(t, ok)
	assert.Contains(t, v, "created")

	t.Run("invalid replacement returns 400 and keeps the chain", func(t *testing.T) {
		_, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, models.SandboxNetworkUpdateConfig{
			AllowOut: []string{"api.example.com"},
			Rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{
					Headers: map[string]string{"Host": "evil.com"},
				}}},
			},
		}, map[string]string{"sandboxID": sandboxID}, user))
		require.NotNil(t, apiErr)
		assert.Equal(t, 400, apiErr.Code)
		assert.Contains(t, apiErr.Message, "Host cannot be modified")
		v, _ := readAnnotation()
		assert.Contains(t, v, "created", "failed update must not change the chain")
	})

	t.Run("replacement rewrites the annotation", func(t *testing.T) {
		resp, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, models.SandboxNetworkUpdateConfig{
			AllowOut: []string{"api.example.com"},
			Rules: map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{
					Headers: map[string]string{"X-E2E-Trace": "updated"},
				}}},
			},
		}, map[string]string{"sandboxID": sandboxID}, user))
		require.Nil(t, apiErr)
		assert.Equal(t, http.StatusNoContent, resp.Code)
		v, ok := readAnnotation()
		require.True(t, ok)
		assert.Contains(t, v, "updated")
		assert.NotContains(t, v, "created")
	})

	t.Run("narrowing allowOut with kept transform rules is accepted", func(t *testing.T) {
		resp, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, models.SandboxNetworkUpdateConfig{
			AllowOut: []string{"api.other.com"},
		}, map[string]string{"sandboxID": sandboxID}, user))
		require.Nil(t, apiErr)
		assert.Equal(t, http.StatusNoContent, resp.Code)
		v, ok := readAnnotation()
		require.True(t, ok)
		assert.Contains(t, v, "updated", "absent rules must keep the chain")
	})

	t.Run("absent rules keep the chain", func(t *testing.T) {
		_, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, models.SandboxNetworkUpdateConfig{
			AllowOut: []string{"1.2.3.4"},
		}, map[string]string{"sandboxID": sandboxID}, user))
		require.Nil(t, apiErr)
		v, ok := readAnnotation()
		require.True(t, ok)
		assert.Contains(t, v, "updated")
	})

	t.Run("explicit empty object clears the chain", func(t *testing.T) {
		// omitempty drops an empty map from struct marshalling, so send the
		// raw body to exercise the explicit `"rules": {}` wire shape.
		_, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, json.RawMessage(`{"rules":{}}`),
			map[string]string{"sandboxID": sandboxID}, user))
		require.Nil(t, apiErr)
		_, ok := readAnnotation()
		assert.False(t, ok, "explicit empty rules must remove the annotation")
	})
}

func ptrString(s string) *string { return &s }
