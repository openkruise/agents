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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache"
	sandboxmanager "github.com/openkruise/agents/pkg/sandbox-manager"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
)

// generateCIDREntries returns n unique valid CIDR entries for testing
// entry-count limits.
func generateCIDREntries(n int) []string {
	entries := make([]string, n)
	for i := range entries {
		entries[i] = fmt.Sprintf("10.%d.%d.0/24", i/256, i%256)
	}
	return entries
}

func TestValidateDenyOut(t *testing.T) {
	tests := []struct {
		name        string
		denyOut     []string
		expectError string
	}{
		{
			name:        "valid CIDR entries",
			denyOut:     []string{"10.0.0.0/8", "192.168.1.0/24"},
			expectError: "",
		},
		{
			name:        "valid bare IP entries",
			denyOut:     []string{"8.8.8.8", "1.1.1.1"},
			expectError: "",
		},
		{
			name:        "valid mixed CIDR and IP",
			denyOut:     []string{"10.0.0.0/8", "8.8.8.8"},
			expectError: "",
		},
		{
			name:        "valid IPv6 CIDR",
			denyOut:     []string{"::1/128", "2001:db8::/32"},
			expectError: "",
		},
		{
			name:        "empty list is valid",
			denyOut:     []string{},
			expectError: "",
		},
		{
			name:        "nil list is valid",
			denyOut:     nil,
			expectError: "",
		},
		{
			name:        "plain domain rejected",
			denyOut:     []string{"example.com"},
			expectError: "domains are not supported in denyOut",
		},
		{
			name:        "wildcard domain rejected",
			denyOut:     []string{"*.example.com"},
			expectError: "domains are not supported in denyOut",
		},
		{
			name:        "multi-level domain rejected",
			denyOut:     []string{"api.openai.com"},
			expectError: "domains are not supported in denyOut",
		},
		{
			name:        "domain mixed with valid CIDR rejected",
			denyOut:     []string{"10.0.0.0/8", "evil.com"},
			expectError: "domains are not supported in denyOut",
		},
		{
			name:        "all-traffic CIDR is valid",
			denyOut:     []string{"0.0.0.0/0"},
			expectError: "",
		},
		{
			name:        "denyOut exceeds max entries",
			denyOut:     generateCIDREntries(maxNetworkEntriesPerList + 1),
			expectError: "denyOut list exceeds maximum",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateDenyOut(tt.denyOut)
			if tt.expectError == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			}
		})
	}
}

func TestValidateAllowOut(t *testing.T) {
	tests := []struct {
		name        string
		allowOut    []string
		expectError string
	}{
		{
			name:        "valid CIDR entries",
			allowOut:    []string{"10.0.0.0/8", "192.168.1.0/24"},
			expectError: "",
		},
		{
			name:        "valid bare IP entries",
			allowOut:    []string{"8.8.8.8", "1.1.1.1"},
			expectError: "",
		},
		{
			name:        "valid domain entries",
			allowOut:    []string{"example.com", "api.openai.com"},
			expectError: "",
		},
		{
			name:     "valid wildcard domains",
			allowOut: []string{"*.example.com", "*.api.example.com"},
		},
		{
			name:        "wildcard in middle rejected",
			allowOut:    []string{"api.*.github.com"},
			expectError: "invalid allowOut entry",
		},
		{
			name:        "wildcard at end rejected",
			allowOut:    []string{"example.com.*"},
			expectError: "invalid allowOut entry",
		},
		{
			name:        "wildcard without dot rejected",
			allowOut:    []string{"*example.com"},
			expectError: "invalid allowOut entry",
		},
		{
			name:        "bare wildcard rejected",
			allowOut:    []string{"*"},
			expectError: "invalid allowOut entry",
		},
		{
			name:        "valid mixed CIDR IP and domains",
			allowOut:    []string{"10.0.0.0/8", "8.8.8.8", "api.example.com", "*.github.com"},
			expectError: "",
		},
		{
			name:        "empty list is valid",
			allowOut:    []string{},
			expectError: "",
		},
		{
			name:        "nil list is valid",
			allowOut:    nil,
			expectError: "",
		},
		{
			name:        "garbage string rejected",
			allowOut:    []string{">>>invalid"},
			expectError: "invalid allowOut entry",
		},
		{
			name:        "single label rejected",
			allowOut:    []string{"localhost"},
			expectError: "invalid allowOut entry",
		},
		{
			name:        "empty string rejected",
			allowOut:    []string{""},
			expectError: "invalid allowOut entry",
		},
		{
			name:        "TLD too short rejected",
			allowOut:    []string{"example.a"},
			expectError: "invalid allowOut entry",
		},
		{
			name:        "invalid entry mixed with valid rejected",
			allowOut:    []string{"10.0.0.0/8", ">>>bad"},
			expectError: "invalid allowOut entry",
		},
		{
			name:        "allowOut exceeds max entries",
			allowOut:    generateCIDREntries(maxNetworkEntriesPerList + 1),
			expectError: "allowOut list exceeds maximum",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAllowOut(tt.allowOut)
			if tt.expectError == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			}
		})
	}
}

func TestValidateNetworkDestinations(t *testing.T) {
	tests := []struct {
		name      string
		allowOut  []string
		denyOut   []string
		wantError string
	}{
		{
			name:     "valid allowOut and denyOut",
			allowOut: []string{"192.0.2.10", "api.example.com"},
			denyOut:  []string{"10.0.0.0/8", "2001:db8::/32"},
		},
		{
			name:      "invalid allowOut is reported first",
			allowOut:  []string{"*.*.example.com"},
			denyOut:   []string{"example.com"},
			wantError: "invalid allowOut entry",
		},
		{
			name:      "invalid denyOut",
			allowOut:  []string{"api.example.com"},
			denyOut:   []string{"example.com"},
			wantError: "domains are not supported in denyOut",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateNetworkDestinations(tt.allowOut, tt.denyOut)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestUpdateSandboxNetwork_InvalidBody verifies that a malformed JSON body
// results in a 400 Bad Request response.
func TestUpdateSandboxNetwork_InvalidBody(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()

	// Construct a request with invalid JSON body that cannot be decoded.
	req, err := http.NewRequest(http.MethodPut,
		fmt.Sprintf("http://127.0.0.1:%d", TestServerPort),
		strings.NewReader("invalid json"))
	require.NoError(t, err)
	req.SetPathValue("sandboxID", "non-existent--sandbox")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, user))

	resp, apiErr := controller.UpdateSandboxNetwork(req)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.Code)
	assert.Contains(t, apiErr.Message, "Failed to decode request body")
	_ = resp
}

// TestUpdateSandboxNetwork_ValidationError verifies that invalid network
// parameters are rejected with a 400 Bad Request before the sandbox is looked up.
func TestUpdateSandboxNetwork_ValidationError(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()

	tests := []struct {
		name        string
		req         models.SandboxNetworkUpdateConfig
		expectError string
	}{
		{
			name: "malformed wildcard domain in allowOut rejected",
			req: models.SandboxNetworkUpdateConfig{
				AllowOut: []string{"api.*.example.com"},
			},
			expectError: "invalid allowOut entry",
		},
		{
			name: "domain in denyOut rejected",
			req: models.SandboxNetworkUpdateConfig{
				DenyOut: []string{"example.com"},
			},
			expectError: "domains are not supported in denyOut",
		},
		{
			name: "invalid allowOut entry rejected",
			req: models.SandboxNetworkUpdateConfig{
				AllowOut: []string{">>>invalid"},
			},
			expectError: "invalid allowOut entry",
		},
		{
			name: "allowOut exceeds max entries",
			req: models.SandboxNetworkUpdateConfig{
				AllowOut: generateCIDREntries(maxNetworkEntriesPerList + 1),
			},
			expectError: "allowOut list exceeds maximum",
		},
		{
			name: "denyOut exceeds max entries",
			req: models.SandboxNetworkUpdateConfig{
				DenyOut: generateCIDREntries(maxNetworkEntriesPerList + 1),
			},
			expectError: "denyOut list exceeds maximum",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, tt.req, map[string]string{
				"sandboxID": "non-existent--sandbox",
			}, user))
			require.NotNil(t, apiErr)
			assert.Equal(t, http.StatusBadRequest, apiErr.Code)
			assert.Contains(t, apiErr.Message, tt.expectError)
			_ = resp
		})
	}
}

func TestUpdateSandboxNetwork_HeaderRuleLimit(t *testing.T) {
	controller, client, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()

	headers := make(map[string]string)
	for i := 0; i < 16; i++ {
		headers[fmt.Sprintf("x-header-%d", i)] = strings.Repeat("v", 2048)
	}
	req := models.SandboxNetworkUpdateConfig{
		Rules: map[string][]models.SandboxNetworkRule{
			"example.com": {{Transform: &models.SandboxNetworkTransform{Headers: headers}}},
		},
	}

	_, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, req, map[string]string{"sandboxID": "non-existent--sandbox"}, user))
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusNotFound, apiErr.Code)

	for _, tt := range []struct {
		name  string
		key   string
		value string
	}{
		{"legacy", agentsv1alpha1.AnnotationSecurityRules, validInlineRulesJSON},
		{"annotated", agentsv1alpha1.AnnotationE2BNetwork, `{"network":{"allowOut":["192.0.2.10"]}}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := CreateClaimedSandboxCR(t, controller, Namespace, tt.name, "template", user.ID.String(), map[string]string{tt.key: tt.value})
			id := Namespace + "--" + sandbox.Name
			_, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, req, map[string]string{"sandboxID": id}, user))
			require.NotNil(t, apiErr)
			require.Equal(t, http.StatusBadRequest, apiErr.Code)
			require.Contains(t, apiErr.Message, "serialized rules exceed")
			require.Equal(t, tt.value, GetSandbox(t, id, client).Annotations[tt.key])
		})
	}
}

func TestUpdateSandboxNetwork_SandboxNotVisible(t *testing.T) {
	controller, client, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()

	const original = `{"network":{"allowOut":["192.0.2.1"]}}`
	annotations := map[string]string{agentsv1alpha1.AnnotationE2BNetwork: original}
	other := CreateClaimedSandboxCR(t, controller, Namespace, "other-owner", "template", "another-owner", annotations)
	reserved := CreateClaimedSandboxCR(t, controller, Namespace, "reserved", "template", user.ID.String(), annotations)
	reserved.Labels[agentsv1alpha1.LabelSandboxReservedFailed] = agentsv1alpha1.True
	require.NoError(t, client.Update(t.Context(), reserved))
	failed := CreateClaimedSandboxCR(t, controller, Namespace, "failed", "template", user.ID.String(), annotations)
	failed.Status.Phase = agentsv1alpha1.SandboxFailed
	require.NoError(t, client.Status().Update(t.Context(), failed))

	for _, name := range []string{"missing", other.Name, reserved.Name, failed.Name} {
		t.Run(name, func(t *testing.T) {
			id := Namespace + "--" + name
			_, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, models.SandboxNetworkUpdateConfig{
				AllowOut: []string{"192.0.2.2"},
			}, map[string]string{"sandboxID": id}, user))
			require.NotNil(t, apiErr)
			require.Equal(t, http.StatusNotFound, apiErr.Code)
			require.Contains(t, apiErr.Message, "Cannot get sandbox")
			require.NotContains(t, apiErr.Message, "sandboxResource=")
			if name != "missing" {
				require.Equal(t, original, GetSandbox(t, id, client).Annotations[agentsv1alpha1.AnnotationE2BNetwork])
			}
		})
	}
}

// TestUpdateSandboxNetwork_Success verifies successful network updates,
// including TrafficPolicy CR creation and deletion.
func TestUpdateSandboxNetwork_Success(t *testing.T) {
	controller, _, teardown := Setup(t)
	defer teardown()
	templateName := "test-network-template"
	cleanup := CreateSandboxPool(t, controller, templateName, 10)
	defer cleanup()
	user := adminTestUser()

	createResp, err := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True,
		},
	}, nil, user))
	require.Nil(t, err)
	sandboxID := createResp.Body.SandboxID
	params := map[string]string{"sandboxID": sandboxID}

	tests := []struct {
		name       string
		req        models.SandboxNetworkUpdateConfig
		expectCode int
		network    *models.SandboxNetworkConfig
	}{
		{
			name: "update with allowOut and denyOut creates TP",
			req: models.SandboxNetworkUpdateConfig{
				AllowOut: []string{"1.2.3.4"},
				DenyOut:  []string{"10.0.0.0/8"},
			},
			expectCode: http.StatusNoContent,
			network:    &models.SandboxNetworkConfig{AllowOut: []string{"1.2.3.4/32"}, DenyOut: []string{"10.0.0.0/8"}},
		},
		{
			name: "update with allowInternetAccess false does not create TP",
			req: models.SandboxNetworkUpdateConfig{
				AllowInternetAccess: ptr.To(false),
			},
			expectCode: http.StatusNoContent,
		},
		{
			name: "update with FQDN in allowOut creates TP",
			req: models.SandboxNetworkUpdateConfig{
				AllowOut: []string{"api.example.com"},
			},
			expectCode: http.StatusNoContent,
			network:    &models.SandboxNetworkConfig{AllowOut: []string{"api.example.com"}},
		},
		{
			name:       "update with empty config clears TP",
			req:        models.SandboxNetworkUpdateConfig{},
			expectCode: http.StatusNoContent,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, tt.req, params, user))
			require.Nil(t, apiErr)
			assert.Equal(t, tt.expectCode, resp.Code)
			described, apiErr := controller.DescribeSandbox(NewRequest(t, nil, nil, params, user))
			require.Nil(t, apiErr)
			assert.Equal(t, tt.network, described.Body.Network)

			// Verify TrafficPolicy CR state matches expectations.
			fc := getTestCRClient(controller)
			tpList := &agentsv1alpha1.TrafficPolicyList{}
			listErr := fc.List(t.Context(), tpList,
				ctrlclient.InNamespace(Namespace),
				ctrlclient.MatchingFields{cache.IndexTrafficPolicySandboxID: sandboxID},
			)
			require.NoError(t, listErr)
			if tt.network != nil {
				assert.Len(t, tpList.Items, 1, "expected one TrafficPolicy CR")
			} else {
				assert.Empty(t, tpList.Items, "expected no TrafficPolicy CRs")
			}
		})
	}
}

type commonPolicyBackend struct {
	infra.Infrastructure
	sandbox *commonPolicySandbox
	network *infra.SandboxNetworkConfig
	lookups []infra.GetSandboxOptions
}

func (b *commonPolicyBackend) Build() infra.Infrastructure { return b }

func (b *commonPolicyBackend) ClaimSandbox(ctx context.Context, opts infra.ClaimSandboxOptions) (infra.Sandbox, infra.ClaimMetrics, error) {
	if opts.OpenKruise.SecurityProfile != nil {
		return nil, infra.ClaimMetrics{}, managererrors.NewError(managererrors.ErrorBadRequest, "OpenKruise network extensions are not supported by this backend")
	}
	b.network = opts.Network
	opts.Network = nil
	sbx, metrics, err := b.Infrastructure.ClaimSandbox(ctx, opts)
	if err != nil {
		return nil, metrics, err
	}
	b.sandbox.Sandbox = sbx
	return b.sandbox, metrics, nil
}

func (b *commonPolicyBackend) GetSandbox(_ context.Context, opts infra.GetSandboxOptions) (infra.Sandbox, error) {
	b.lookups = append(b.lookups, opts)
	return b.sandbox, nil
}

type commonPolicySandbox struct {
	infra.Sandbox
	policy   infra.SandboxNetworkConfig
	writeErr error
}

func (s *commonPolicySandbox) SelectNetworkPolicy(context.Context) (*infra.SandboxNetworkConfig, error) {
	if len(s.policy.AllowOut) == 0 && len(s.policy.DenyOut) == 0 {
		return nil, nil
	}
	return &infra.SandboxNetworkConfig{AllowOut: s.policy.AllowOut, DenyOut: s.policy.DenyOut}, nil
}

func (s *commonPolicySandbox) CreateNetworkPolicy(ctx context.Context, policy infra.SandboxNetworkConfig) error {
	return s.UpdateNetworkPolicy(ctx, policy)
}

func (s *commonPolicySandbox) UpdateNetworkPolicy(_ context.Context, policy infra.SandboxNetworkConfig) error {
	if s.writeErr != nil {
		return s.writeErr
	}
	s.policy = policy
	return nil
}

func TestE2BNetworkWithCommonPolicyBackend(t *testing.T) {
	fixture, _, teardown := Setup(t)
	defer teardown()
	const template = "test-common-policy"
	defer CreateSandboxPool(t, fixture, template, 1)()
	user := adminTestUser()
	backend := &commonPolicyBackend{
		Infrastructure: fixture.manager.GetInfra(),
		sandbox:        &commonPolicySandbox{},
	}
	manager, err := sandboxmanager.NewSandboxManagerBuilder(fixture.mgrOpts).
		WithCustomInfra(func() (infra.Builder, error) { return backend, nil }).Build()
	require.NoError(t, err)
	ctrl := &Controller{manager: manager, domain: fixture.domain, maxTimeout: fixture.maxTimeout}

	created, apiErr := ctrl.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: template, AllowInternetAccess: ptr.To(false),
		Metadata: map[string]string{models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True},
		Network:  &models.SandboxNetworkConfig{AllowOut: []string{"example.com"}, DenyOut: []string{"10.0.0.0/8"}},
	}, nil, user))
	require.Nil(t, apiErr)
	require.Equal(t, infra.SandboxNetworkConfig{
		AllowOut: []string{"example.com"}, DenyOut: []string{"10.0.0.0/8"}, AllowInternetAccess: ptr.To(false),
	}, backend.sandbox.policy)
	require.NotNil(t, backend.network)
	require.Equal(t, backend.sandbox.policy, *backend.network)
	resourceName := backend.sandbox.GetGroup() + "/" + backend.sandbox.GetName()
	require.Equal(t, resourceName, created.Body.Metadata[models.MetadataKeySandboxResource])
	params := map[string]string{"sandboxID": created.Body.SandboxID}

	_, apiErr = ctrl.UpdateSandboxNetwork(NewRequest(t, nil, json.RawMessage(`{"rules":{"example.com":[{"transform":{"headers":{"X-Test":"value"}}}]}}`), params, user))
	require.Nil(t, apiErr)
	require.Equal(t, map[string]map[string]string{"example.com": {"x-test": "value"}}, backend.sandbox.policy.HeaderRules)
	require.Equal(t, []infra.GetSandboxOptions{{SandboxID: created.Body.SandboxID}}, backend.lookups)
	described, apiErr := ctrl.DescribeSandbox(NewRequest(t, nil, nil, params, user))
	require.Nil(t, apiErr)
	require.Nil(t, described.Body.Network)

	_, apiErr = ctrl.UpdateSandboxNetwork(NewRequest(t, nil, json.RawMessage(`{"allowOut":["example.com"]}`), params, user))
	require.Nil(t, apiErr)
	require.Nil(t, backend.sandbox.policy.HeaderRules)
	described, apiErr = ctrl.DescribeSandbox(NewRequest(t, nil, nil, params, user))
	require.Nil(t, apiErr)
	require.Equal(t, &models.SandboxNetworkConfig{AllowOut: []string{"example.com"}}, described.Body.Network)

	_, apiErr = ctrl.UpdateSandboxNetwork(NewRequest(t, nil, json.RawMessage(`{"rules":{}}`), params, user))
	require.Nil(t, apiErr)
	require.Equal(t, map[string]map[string]string{}, backend.sandbox.policy.HeaderRules)

	backend.sandbox.writeErr = managererrors.NewError(managererrors.ErrorConflict, "sandbox is provisioning")
	_, apiErr = ctrl.UpdateSandboxNetwork(NewRequest(t, nil, json.RawMessage(`{}`), params, user))
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusConflict, apiErr.Code)

	backend.sandbox.writeErr = fmt.Errorf("policy store unavailable")
	_, apiErr = ctrl.UpdateSandboxNetwork(NewRequest(t, nil, json.RawMessage(`{}`), params, user))
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusInternalServerError, apiErr.Code)
	require.Contains(t, apiErr.Message, "policy store unavailable")
	require.Contains(t, apiErr.Message, "sandboxResource="+resourceName)

	backend.sandbox.writeErr = fmt.Errorf("policy update: %w", infra.ErrSandboxNotFound)
	_, apiErr = ctrl.UpdateSandboxNetwork(NewRequest(t, nil, json.RawMessage(`{}`), params, user))
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusNotFound, apiErr.Code)
	require.Equal(t, "Cannot get sandbox "+created.Body.SandboxID+": sandbox not found", apiErr.Message)

	_, apiErr = ctrl.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: template, Metadata: map[string]string{securityProfileMetadataKey: "{}"},
	}, nil, user))
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusBadRequest, apiErr.Code)
	require.Contains(t, apiErr.Message, "OpenKruise network extensions are not supported")
}

type policyFailureBackend struct {
	infra.Infrastructure
	sandbox infra.Sandbox
	err     error
}

func (b *policyFailureBackend) Build() infra.Infrastructure { return b }

func (*policyFailureBackend) HasTemplate(context.Context, infra.HasTemplateOptions) (bool, error) {
	return true, nil
}

func (b *policyFailureBackend) ClaimSandbox(context.Context, infra.ClaimSandboxOptions) (infra.Sandbox, infra.ClaimMetrics, error) {
	return b.sandbox, infra.ClaimMetrics{}, b.err
}

func (b *policyFailureBackend) CloneSandbox(context.Context, infra.CloneSandboxOptions) (infra.Sandbox, infra.CloneMetrics, error) {
	return b.sandbox, infra.CloneMetrics{}, b.err
}

func TestE2BCreateNetworkFailureResourceContext(t *testing.T) {
	fixture, _, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()
	for _, tc := range []struct {
		name, wantMessage                 string
		clone, rejectDelete, earlyFailure bool
	}{
		{name: "claim", wantMessage: "Internal: failed to create network policy: policy store unavailable; clean up sandbox: true; sandboxResource=" + Namespace + "/claim"},
		{name: "clone", clone: true, rejectDelete: true, wantMessage: "Internal: failed to create network policy: policy store unavailable; clean up sandbox: false; sandboxResource=" + Namespace + "/clone"},
		{name: "failure before delivery", earlyFailure: true, wantMessage: "Internal: failed to claim sandbox: allocation failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &policyFailureBackend{Infrastructure: fixture.manager.GetInfra()}
			if tc.earlyFailure {
				backend.err = fmt.Errorf("allocation failed")
			} else {
				sbx := CreateClaimedSandboxCR(t, fixture, Namespace, tc.name, "template", user.ID.String(), nil).DeepCopy()
				if tc.rejectDelete {
					sbx.UID = "" // Kill refuses to delete without an instance UID.
				}
				backend.sandbox = &commonPolicySandbox{Sandbox: sandboxcr.AsSandbox(sbx, getTestCache(fixture)), writeErr: fmt.Errorf("policy store unavailable")}
			}
			manager, err := sandboxmanager.NewSandboxManagerBuilder(fixture.mgrOpts).
				WithCustomInfra(func() (infra.Builder, error) { return backend, nil }).Build()
			require.NoError(t, err)
			ctrl := &Controller{manager: manager}
			request := models.NewSandboxRequest{TemplateID: "template"}
			create := ctrl.createSandboxWithClaim
			if tc.clone {
				create = ctrl.createSandboxWithClone
			}
			_, apiErr := create(t.Context(), request, user, fixture.domain, nil)
			require.NotNil(t, apiErr)
			require.Equal(t, http.StatusInternalServerError, apiErr.Code)
			require.Equal(t, tc.wantMessage, apiErr.Message)
		})
	}
}

func TestE2BNetworkLegacyRejectsWildcardAllowOut(t *testing.T) {
	controller, client, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()
	const template = "legacy-wildcard-template"
	defer CreateSandboxPool(t, controller, template, 1)()

	request := models.NewSandboxRequest{
		TemplateID: "missing-template",
		Network:    &models.SandboxNetworkConfig{AllowOut: []string{"*.example.com"}},
	}
	synctest.Test(t, func(t *testing.T) {
		_, apiErr := controller.CreateSandbox(NewRequest(t, nil, request, nil, user))
		require.NotNil(t, apiErr)
		require.Equal(t, http.StatusBadRequest, apiErr.Code)
		require.Equal(t, "Template or Checkpoint not found", apiErr.Message)
	})

	request.TemplateID = template
	_, apiErr := controller.CreateSandbox(NewRequest(t, nil, request, nil, user))
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusBadRequest, apiErr.Code)
	require.Contains(t, apiErr.Message, "network.allowOut: wildcard domains are not supported in this mode")

	sandbox := CreateClaimedSandboxCR(t, controller, Namespace, "legacy-wildcard", "template", user.ID.String(), map[string]string{
		agentsv1alpha1.AnnotationSecurityRules: validInlineRulesJSON,
	})
	id := Namespace + "--" + sandbox.Name
	_, apiErr = controller.UpdateSandboxNetwork(NewRequest(t, nil,
		json.RawMessage(`{"allowOut":["*.example.com"],"rules":{}}`), map[string]string{"sandboxID": id}, user))
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusBadRequest, apiErr.Code)
	require.Contains(t, apiErr.Message, "network.allowOut: wildcard domains are not supported in this mode")
	require.Equal(t, validInlineRulesJSON, GetSandbox(t, id, client).Annotations[agentsv1alpha1.AnnotationSecurityRules])
}

func TestE2BNetworkAnnotationLifecycle(t *testing.T) {
	controller, c, teardown := setupWithQuota(t, nil, true)
	defer teardown()
	templateName := "test-annotated-network"
	defer CreateSandboxPool(t, controller, templateName, 2)()
	user := adminTestUser()
	setHeader := []models.SandboxNetworkRule{{Transform: &models.SandboxNetworkTransform{
		Headers: map[string]string{"X-Test": "initial"},
	}}}
	maxLengthDomain := strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("b", 61)
	overlongDomain := maxLengthDomain + "b"

	created, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True,
			models.ExtensionKeySecurityRules:   validInlineRulesJSON,
		},
		Network: &models.SandboxNetworkConfig{
			AllowOut:    []string{"192.0.2.10", "*.example.com", maxLengthDomain, "*." + maxLengthDomain},
			EgressProxy: json.RawMessage("null"),
			Rules:       map[string][]models.SandboxNetworkRule{"API.Example.COM": setHeader},
		},
	}, nil, user))
	require.Nil(t, apiErr)
	require.Equal(t, http.StatusCreated, created.Code)
	id := created.Body.SandboxID
	params := map[string]string{"sandboxID": id}

	sandbox := GetSandbox(t, id, c)
	initial := sandbox.Annotations[agentsv1alpha1.AnnotationE2BNetwork]
	require.JSONEq(t, fmt.Sprintf(`{"network":{
		"allowOut":["192.0.2.10","*.example.com",%q,%q],
		"rules":{"api.example.com":[{"transform":{"headers":{"x-test":"initial"}}}]}
	}}`, maxLengthDomain, "*."+maxLengthDomain), initial)
	legacyRules := sandbox.Annotations[agentsv1alpha1.AnnotationSecurityRules]
	require.JSONEq(t, validInlineRulesJSON, legacyRules)

	for _, tt := range []struct {
		wantError string
		config    models.SandboxNetworkConfig
	}{
		{"network.rules: invalid transform domain", models.SandboxNetworkConfig{
			Rules: map[string][]models.SandboxNetworkRule{"bad_domain.example": setHeader},
		}},
		{"network.rules: duplicate transform domain", models.SandboxNetworkConfig{
			Rules: map[string][]models.SandboxNetworkRule{"api.example.com": setHeader, "api.example.com.": setHeader},
		}},
		{"network.allowOut: invalid IP, CIDR, or domain", models.SandboxNetworkConfig{AllowOut: []string{"::ffff:192.0.2.10"}}},
		{"network.allowOut: invalid IP, CIDR, or domain", models.SandboxNetworkConfig{AllowOut: []string{overlongDomain}}},
		{"network.allowOut: invalid IP, CIDR, or domain", models.SandboxNetworkConfig{AllowOut: []string{"*." + overlongDomain}}},
		{"network.denyOut: invalid IP or CIDR", models.SandboxNetworkConfig{DenyOut: []string{"::ffff:192.0.2.0/120"}}},
	} {
		t.Run(tt.wantError, func(t *testing.T) {
			_, createErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: templateName, Network: &tt.config,
				Metadata: map[string]string{models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True},
			}, nil, user))
			require.NotNil(t, createErr)
			require.Equal(t, http.StatusBadRequest, createErr.Code)
			require.Contains(t, createErr.Message, tt.wantError)

			_, updateErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, models.SandboxNetworkUpdateConfig{
				AllowOut: tt.config.AllowOut,
				DenyOut:  tt.config.DenyOut,
				Rules:    tt.config.Rules,
			}, params, user))
			require.NotNil(t, updateErr)
			require.Equal(t, http.StatusBadRequest, updateErr.Code)
			require.Contains(t, updateErr.Message, tt.wantError)
			require.Equal(t, initial, GetSandbox(t, id, c).Annotations[agentsv1alpha1.AnnotationE2BNetwork])
		})
	}

	updated, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, models.SandboxNetworkUpdateConfig{
		AllowOut: []string{"192.0.2.11", "api.example.com", "*.example.net"},
		DenyOut:  []string{"10.0.0.0/8", "2001:db8::/32"},
	}, params, user))
	require.Nil(t, apiErr)
	require.Equal(t, http.StatusNoContent, updated.Code)

	sandbox = GetSandbox(t, id, c)
	require.JSONEq(t, `{"network":{"allowOut":["192.0.2.11","api.example.com","*.example.net"],"denyOut":["10.0.0.0/8","2001:db8::/32"],"rules":{"api.example.com":[{"transform":{"headers":{"x-test":"initial"}}}]}}}`, sandbox.Annotations[agentsv1alpha1.AnnotationE2BNetwork])
	described, apiErr := controller.DescribeSandbox(NewRequest(t, nil, nil, params, user))
	require.Nil(t, apiErr)
	require.Equal(t, &models.SandboxNetworkConfig{
		AllowOut: []string{"192.0.2.11", "api.example.com", "*.example.net"}, DenyOut: []string{"10.0.0.0/8", "2001:db8::/32"},
	}, described.Body.Network)

	for _, allowInternetAccess := range []bool{true, false} {
		_, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, models.SandboxNetworkUpdateConfig{
			AllowInternetAccess: ptr.To(allowInternetAccess),
			AllowOut:            []string{"192.0.2.11"},
		}, params, user))
		require.Nil(t, apiErr)
		sandbox := GetSandbox(t, id, c)
		require.JSONEq(t, fmt.Sprintf(`{"allowInternetAccess":%t,"network":{"allowOut":["192.0.2.11"],"rules":{"api.example.com":[{"transform":{"headers":{"x-test":"initial"}}}]}}}`, allowInternetAccess), sandbox.Annotations[agentsv1alpha1.AnnotationE2BNetwork])
	}

	_, apiErr = controller.UpdateSandboxNetwork(NewRequest(t, nil, json.RawMessage(`{"rules":{}}`), params, user))
	require.Nil(t, apiErr)
	sandbox = GetSandbox(t, id, c)
	require.JSONEq(t, `{"network":{}}`, sandbox.Annotations[agentsv1alpha1.AnnotationE2BNetwork])
	require.Equal(t, legacyRules, sandbox.Annotations[agentsv1alpha1.AnnotationSecurityRules])
	described, apiErr = controller.DescribeSandbox(NewRequest(t, nil, nil, params, user))
	require.Nil(t, apiErr)
	require.Nil(t, described.Body.Network)

	policies := &agentsv1alpha1.TrafficPolicyList{}
	require.NoError(t, getTestCRClient(controller).List(t.Context(), policies,
		ctrlclient.InNamespace(Namespace), ctrlclient.MatchingFields{cache.IndexTrafficPolicySandboxID: id}))
	require.Empty(t, policies.Items)

	t.Run("malformed stored annotation", func(t *testing.T) {
		patch := ctrlclient.MergeFrom(sandbox.DeepCopy())
		sandbox.Annotations[agentsv1alpha1.AnnotationE2BNetwork] = "{"
		require.NoError(t, c.Patch(t.Context(), sandbox, patch))

		described, apiErr := controller.DescribeSandbox(NewRequest(t, nil, nil, params, user))
		require.Nil(t, apiErr)
		require.Equal(t, id, described.Body.SandboxID)
		require.Nil(t, described.Body.Network)

		_, apiErr = controller.UpdateSandboxNetwork(NewRequest(t, nil, models.SandboxNetworkUpdateConfig{
			AllowOut: []string{"192.0.2.12"},
		}, params, user))
		require.NotNil(t, apiErr)
		require.Equal(t, http.StatusInternalServerError, apiErr.Code)
		require.Contains(t, apiErr.Message, "sandboxResource="+sandbox.Namespace+"/"+sandbox.Name)
		require.Equal(t, "{", GetSandbox(t, id, c).Annotations[agentsv1alpha1.AnnotationE2BNetwork])
	})
}

func TestE2BSecurityProfileNetwork(t *testing.T) {
	const profile = `{
		"inputs":[{"name":"settings","inline":{"team":"platform"}}],
		"rules":[{"name":"tag-api","match":[{"domains":["api.example.com"]}],"actions":{
			"headerManipulation":{"set":[{"name":"x-native","value":"platform"}]}
		}}],
		"tcpRules":[{"name":"deny-ssh","match":[{"ports":[22]}],"action":"Deny"}]
	}`
	for _, networkAnnotation := range []bool{false, true} {
		t.Run(fmt.Sprintf("networkAnnotation=%t", networkAnnotation), func(t *testing.T) {
			controller, c, teardown := setupWithQuota(t, nil, networkAnnotation)
			defer teardown()
			templateName := "test-security-profile"
			defer CreateSandboxPool(t, controller, templateName, 2)()
			user := adminTestUser()

			network := &models.SandboxNetworkConfig{AllowOut: []string{"api.example.com"}, DenyOut: []string{"10.0.0.0/8"}}
			network.Rules = map[string][]models.SandboxNetworkRule{
				"api.example.com": {{Transform: &models.SandboxNetworkTransform{Headers: map[string]string{"X-Test": "initial"}}}},
			}
			request := models.NewSandboxRequest{
				TemplateID:          templateName,
				AllowInternetAccess: ptr.To(false),
				Network:             network,
				Metadata: map[string]string{
					models.ExtensionKeySkipInitRuntime: agentsv1alpha1.True,
					securityProfileMetadataKey:         profile,
				},
			}
			if !networkAnnotation {
				_, apiErr := controller.CreateSandbox(NewRequest(t, nil, request, nil, user))
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusBadRequest, apiErr.Code)
				require.Contains(t, apiErr.Message, "--e2b-network-annotation")
				network.Rules = nil
			}
			created, apiErr := controller.CreateSandbox(NewRequest(t, nil, request, nil, user))
			require.Nil(t, apiErr)
			id := created.Body.SandboxID
			params := map[string]string{"sandboxID": id}
			sandbox := GetSandbox(t, id, c)
			storedProfile := sandbox.Annotations[agentsv1alpha1.AnnotationSecurityProfile]
			require.JSONEq(t, profile, storedProfile)
			require.NotContains(t, sandbox.Annotations, securityProfileMetadataKey)
			require.NotContains(t, sandbox.Annotations, agentsv1alpha1.AnnotationSecurityRules)
			policies := &agentsv1alpha1.TrafficPolicyList{}
			require.NoError(t, getTestCRClient(controller).List(t.Context(), policies,
				ctrlclient.InNamespace(Namespace), ctrlclient.MatchingFields{cache.IndexTrafficPolicySandboxID: id}))
			if networkAnnotation {
				require.Empty(t, policies.Items)
				require.Equal(t, agentsv1alpha1.True, sandbox.Labels[agentsv1alpha1.LabelAllowInternetAccess])
				require.JSONEq(t, `{"allowInternetAccess":false,"network":{"allowOut":["api.example.com"],"denyOut":["10.0.0.0/8"],"rules":{"api.example.com":[{"transform":{"headers":{"x-test":"initial"}}}]}}}`, sandbox.Annotations[agentsv1alpha1.AnnotationE2BNetwork])
			} else {
				require.Len(t, policies.Items, 1)
				require.Equal(t, agentsv1alpha1.False, sandbox.Labels[agentsv1alpha1.LabelAllowInternetAccess])
				require.NotContains(t, sandbox.Annotations, agentsv1alpha1.AnnotationE2BNetwork)
			}

			update := json.RawMessage(`{"allowOut":["192.0.2.0/24"],"rules":{"api.example.com":[{"transform":{"headers":{"x-test":"updated"}}}]}}`)
			resp, apiErr := controller.UpdateSandboxNetwork(NewRequest(t, nil, update, params, user))
			if networkAnnotation {
				require.Nil(t, apiErr)
				require.Equal(t, http.StatusNoContent, resp.Code)
				require.JSONEq(t, `{"network":{"allowOut":["192.0.2.0/24"],"rules":{"api.example.com":[{"transform":{"headers":{"x-test":"updated"}}}]}}}`, GetSandbox(t, id, c).Annotations[agentsv1alpha1.AnnotationE2BNetwork])
			} else {
				require.NotNil(t, apiErr)
				require.Equal(t, http.StatusBadRequest, apiErr.Code)
				require.Contains(t, apiErr.Message, "--e2b-network-annotation")
				described, apiErr := controller.DescribeSandbox(NewRequest(t, nil, nil, params, user))
				require.Nil(t, apiErr)
				require.Equal(t, network, described.Body.Network)
			}

			resp, apiErr = controller.UpdateSandboxNetwork(NewRequest(t, nil, json.RawMessage(`{"allowOut":["192.0.2.0/24"],"rules":{}}`), params, user))
			require.Nil(t, apiErr)
			require.Equal(t, http.StatusNoContent, resp.Code)
			sandbox = GetSandbox(t, id, c)
			require.Equal(t, storedProfile, sandbox.Annotations[agentsv1alpha1.AnnotationSecurityProfile])
			require.NotContains(t, sandbox.Annotations, agentsv1alpha1.AnnotationSecurityRules)
			described, apiErr := controller.DescribeSandbox(NewRequest(t, nil, nil, params, user))
			require.Nil(t, apiErr)
			require.Equal(t, &models.SandboxNetworkConfig{AllowOut: []string{"192.0.2.0/24"}}, described.Body.Network)
		})
	}
}
