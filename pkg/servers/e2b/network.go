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
	"errors"
	"fmt"
	"net/http"

	"k8s.io/klog/v2"

	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	"github.com/openkruise/agents/pkg/servers/web"
	"github.com/openkruise/agents/pkg/utils/network"
)

// maxNetworkEntriesPerList is the limit for each E2B allowOut and denyOut list.
const maxNetworkEntriesPerList = 100

func networkPolicyBadRequest(err error) *web.ApiError {
	switch {
	case errors.Is(err, infra.ErrSecretPlaceholderRequiresAnnotation):
		return badRequest("network.rules reference secrets, but the annotation backend is disabled: enable --e2b-network-annotation")
	case errors.Is(err, infra.ErrSecretPlaceholderRequiresRecreation):
		return badRequest("network.rules reference secrets, but this sandbox cannot resolve them: recreate the sandbox")
	case errors.Is(err, infra.ErrNetworkHeadersWithInlineRules):
		return badRequest("metadata key %q and network.rules are mutually exclusive: use exactly one entry for inline security rules", models.ExtensionKeySecurityRules)
	case errors.Is(err, infra.ErrNetworkHeadersWithInlineProfile):
		return badRequest("network.rules and a native security profile cannot be combined in this mode. Enable --e2b-network-annotation and create a new sandbox to use both.")
	case errors.Is(err, infra.ErrInlineSecurityRulesWithProfile):
		return badRequest("metadata keys %q and %q are mutually exclusive", securityProfileMetadataKey, models.ExtensionKeySecurityRules)
	case errors.Is(err, infra.ErrEmptyInlineSecurityRules):
		return badRequest("Bad extension param: metadata key %q must not be empty: provide a security-rules JSON array or omit the key", models.ExtensionKeySecurityRules)
	}

	var policyErr *managererrors.Error
	if !errors.As(err, &policyErr) || policyErr.Code != managererrors.ErrorBadRequest {
		return nil
	}
	switch {
	case errors.Is(policyErr, infra.ErrInvalidInlineSecurityRules):
		return badRequest("Bad extension param: metadata %q: %s", models.ExtensionKeySecurityRules, policyErr.Message)
	case errors.Is(policyErr, infra.ErrInvalidInlineSecurityProfile):
		return badRequest("metadata %q: %s", securityProfileMetadataKey, policyErr.Message)
	case errors.Is(policyErr, infra.ErrInvalidNetworkAllowOut):
		return badRequest("%s: network.allowOut: %s", policyErr.Code, policyErr.Message)
	case errors.Is(policyErr, infra.ErrInvalidNetworkDenyOut):
		return badRequest("%s: network.denyOut: %s", policyErr.Code, policyErr.Message)
	case errors.Is(policyErr, infra.ErrInvalidNetworkHeaderRules):
		return badRequest("%s: network.rules: %s", policyErr.Code, policyErr.Message)
	default:
		return badRequest("%s", err)
	}
}

// validateAllowOut checks destination syntax. The backend determines wildcard support.
func validateAllowOut(allowOut []string) error {
	if len(allowOut) > maxNetworkEntriesPerList {
		return fmt.Errorf("allowOut list exceeds maximum of %d entries", maxNetworkEntriesPerList)
	}
	for _, entry := range allowOut {
		if !network.IsCIDROrIP(entry) && !network.IsFQDN(entry) && !network.IsWildcardFQDN(entry) {
			return fmt.Errorf("invalid allowOut entry: %q is not a valid CIDR, IP, or domain", entry)
		}
	}
	return nil
}

// validateDenyOut checks that all denyOut entries are valid CIDR or bare IP addresses.
func validateDenyOut(denyOut []string) error {
	if len(denyOut) > maxNetworkEntriesPerList {
		return fmt.Errorf("denyOut list exceeds maximum of %d entries", maxNetworkEntriesPerList)
	}
	for _, entry := range denyOut {
		if !network.IsCIDROrIP(entry) {
			return fmt.Errorf("domains are not supported in denyOut: %q is not a valid CIDR or IP address", entry)
		}
	}
	return nil
}

func validateNetworkDestinations(allowOut, denyOut []string) error {
	if err := validateAllowOut(allowOut); err != nil {
		return err
	}
	return validateDenyOut(denyOut)
}

// UpdateSandboxNetwork replaces the sandbox's network rules with the new configuration.
func (sc *Controller) UpdateSandboxNetwork(r *http.Request) (web.ApiResponse[struct{}], *web.ApiError) {
	ctx := r.Context()
	log := klog.FromContext(ctx)
	sandboxID := r.PathValue("sandboxID")

	var req models.SandboxNetworkUpdateConfig
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return web.ApiResponse[struct{}]{}, badRequest("%s", decodeErrorMessage(err, "sandbox network"))
	}

	// Placeholder position checks run before destination validation, whose
	// errors echo the entry.
	if err := rejectPlaceholdersInDestinations(req.AllowOut, req.DenyOut); err != nil {
		return web.ApiResponse[struct{}]{}, badRequest("%s", err)
	}
	if err := validateNetworkDestinations(req.AllowOut, req.DenyOut); err != nil {
		return web.ApiResponse[struct{}]{}, badRequest("%s", err)
	}

	// Resolve the L7 rule replacement before touching any resource so a
	// validation failure returns 400 with nothing written. Nil rules keep
	// the existing chain; an explicit empty object clears it.
	headerRules, referenced, err := resolveSecurityRulesUpdate(&req)
	if err != nil {
		return web.ApiResponse[struct{}]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		}
	}

	policy := infra.SandboxNetworkConfig{
		AllowOut:              req.AllowOut,
		DenyOut:               req.DenyOut,
		AllowInternetAccess:   req.AllowInternetAccess,
		HeaderRules:           headerRules,
		RulesReferenceSecrets: referenced,
	}
	sbx, apiErr := sc.getSandboxOfUser(ctx, sandboxID, liveSandboxStates)
	if apiErr != nil {
		return web.ApiResponse[struct{}]{}, apiErr
	}
	if err := sc.manager.UpdateNetworkPolicy(ctx, sbx, policy); err != nil {
		if errors.Is(err, infra.ErrSandboxNotFound) {
			return web.ApiResponse[struct{}]{}, withSandboxResourceContext(&web.ApiError{
				Code: http.StatusNotFound, Message: err.Error(),
			}, sbx)
		}
		if managererrors.GetErrCode(err) == managererrors.ErrorConflict {
			return web.ApiResponse[struct{}]{}, withSandboxResourceContext(&web.ApiError{
				Code: http.StatusConflict, Message: err.Error(),
			}, sbx)
		}
		if apiErr := networkPolicyBadRequest(err); apiErr != nil {
			return web.ApiResponse[struct{}]{}, withSandboxResourceContext(apiErr, sbx)
		}
		log.Error(err, "failed to update sandbox network policy")
		message := fmt.Sprintf("Failed to update sandbox network configuration: %v", err)
		var policyErr *managererrors.Error
		if errors.As(err, &policyErr) && policyErr.Code == managererrors.ErrorInternal {
			message = policyErr.Message
		}
		return web.ApiResponse[struct{}]{}, withSandboxResourceContext(&web.ApiError{
			Code:    http.StatusInternalServerError,
			Message: message,
		}, sbx)
	}

	log.Info("sandbox network updated", "sandboxID", sandboxID)
	return web.ApiResponse[struct{}]{
		Code: http.StatusNoContent,
	}, nil
}
