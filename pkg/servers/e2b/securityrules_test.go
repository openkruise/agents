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
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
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

// TestParseCreateSandboxRequest_SecurityRules covers the create API boundary:
// the reserved metadata key is consumed (so the blacklist check passes), the
// normalized policy lands on the request, and both inputs together yield 400 in legacy mode.
func TestParseCreateSandboxRequest_SecurityRules(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()

	t.Run("metadata entry produces normalized value", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: "t",
			Metadata: map[string]string{
				models.ExtensionKeySecurityRules: validInlineRulesJSON,
			},
		}, nil, user)
		parsed, apiErr := controller.parseCreateSandboxRequest(req)
		require.Nil(t, apiErr)
		assert.JSONEq(t, validInlineRulesJSON, parsed.openKruiseNetwork.SecurityRules)
		_, stillPresent := parsed.Metadata[models.ExtensionKeySecurityRules]
		assert.False(t, stillPresent, "reserved metadata key must be consumed before the blacklist check")
	})

	t.Run("network entry produces normalized value", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: "t",
			Network: &models.SandboxNetworkConfig{
				AllowOut: []string{"api.example.com"},
				Rules: map[string][]models.SandboxNetworkRule{
					"api.example.com": {{Transform: &models.SandboxNetworkTransform{
						Headers: map[string]string{"X-E2E-Trace": "abc"},
					}}},
				},
			},
		}, nil, user)
		parsed, apiErr := controller.parseCreateSandboxRequest(req)
		require.Nil(t, apiErr)
		rules := parsed.networkPolicy.HeaderRules
		require.Len(t, rules, 1)
		assert.Contains(t, rules, "api.example.com")
	})

	t.Run("both entries rejected with 400", func(t *testing.T) {
		defer CreateSandboxPool(t, controller, "t", 1)()
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: "t",
			Metadata: map[string]string{
				models.ExtensionKeySecurityRules: validInlineRulesJSON,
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
		assert.Contains(t, apiErr.Message, "mutually exclusive")
	})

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
			TemplateID: "t",
			Metadata: map[string]string{
				models.ExtensionKeySecurityRules: "",
			},
		}, nil, user)
		_, apiErr := controller.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, 400, apiErr.Code)
		assert.Contains(t, apiErr.Message, "must not be empty")
	})

	t.Run("empty metadata value plus network rules fails at parse with 400", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: "t",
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
		_, apiErr := controller.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, 400, apiErr.Code)
		assert.Contains(t, apiErr.Message, "must not be empty")
	})

	t.Run("trailing second JSON value rejected with 400", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: "t",
			Metadata: map[string]string{
				models.ExtensionKeySecurityRules: validInlineRulesJSON + validInlineRulesJSON,
			},
		}, nil, user)
		_, apiErr := controller.parseCreateSandboxRequest(req)
		require.NotNil(t, apiErr)
		assert.Equal(t, 400, apiErr.Code)
		assert.Contains(t, apiErr.Message, "exactly one security-rules JSON array value")
	})

	t.Run("open-egress transform without allowOut accepted", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: "t",
			Network: &models.SandboxNetworkConfig{
				Rules: map[string][]models.SandboxNetworkRule{
					"api.example.com": {{Transform: &models.SandboxNetworkTransform{
						Headers: map[string]string{"X-E2E-Trace": "abc"},
					}}},
				},
			},
		}, nil, user)
		parsed, apiErr := controller.parseCreateSandboxRequest(req)
		require.Nil(t, apiErr)
		rules := parsed.networkPolicy.HeaderRules
		require.Len(t, rules, 1)
		assert.Contains(t, rules, "api.example.com")
	})

	t.Run("transform domain absent from allowOut accepted", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: "t",
			Network: &models.SandboxNetworkConfig{
				AllowOut: []string{"api.other.com"},
				Rules: map[string][]models.SandboxNetworkRule{
					"api.example.com": {{Transform: &models.SandboxNetworkTransform{
						Headers: map[string]string{"X-E2E-Trace": "abc"},
					}}},
				},
			},
		}, nil, user)
		parsed, apiErr := controller.parseCreateSandboxRequest(req)
		require.Nil(t, apiErr)
		rules := parsed.networkPolicy.HeaderRules
		require.Len(t, rules, 1)
		assert.Contains(t, rules, "api.example.com")
	})

	t.Run("case-insensitive duplicate set names rejected with 400", func(t *testing.T) {
		req := NewRequest(t, nil, models.NewSandboxRequest{
			TemplateID: "t",
			Metadata: map[string]string{
				models.ExtensionKeySecurityRules: `[{"name":"r1","match":[{"domains":["api.example.com"]}],` +
					`"actions":{"headerManipulation":{"set":[{"name":"x-dup","value":"a"},{"name":"x-dup","value":"b"}]}}}]`,
			},
		}, nil, user)
		_, apiErr := controller.parseCreateSandboxRequest(req)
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
