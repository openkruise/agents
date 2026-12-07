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
	"strings"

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
	case errors.Is(err, infra.ErrNetworkHeadersWithInlineRules):
		return badRequest("metadata key %q and network.rules are mutually exclusive: use exactly one entry for inline security rules", models.ExtensionKeySecurityRules)
	case errors.Is(err, infra.ErrNetworkHeadersWithInlineProfile):
		var policyErr *managererrors.Error
		if errors.As(err, &policyErr) {
			return badRequest("%s", policyErr.Message)
		}
		return badRequest("%s", infra.ErrNetworkHeadersWithInlineProfile)
	case managererrors.GetErrCode(err) == managererrors.ErrorBadRequest:
		return badRequest("%s", err.Error())
	default:
		return nil
	}
}

// validateAllowOut checks that allowOut entries are valid CIDR, IP, or FQDN.
// Wildcard domains are not supported.
func validateAllowOut(allowOut []string) error {
	if len(allowOut) > maxNetworkEntriesPerList {
		return fmt.Errorf("allowOut list exceeds maximum of %d entries", maxNetworkEntriesPerList)
	}
	for _, entry := range allowOut {
		if strings.Contains(entry, "*") {
			return fmt.Errorf("invalid allowOut entry: %q wildcard domains are not supported, use a concrete domain instead", entry)
		}
		if !network.IsCIDROrIP(entry) && !network.IsFQDN(entry) {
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
		return web.ApiResponse[struct{}]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: fmt.Sprintf("Failed to decode request body: %v", err),
		}
	}

	if err := validateNetworkDestinations(req.AllowOut, req.DenyOut); err != nil {
		return web.ApiResponse[struct{}]{}, badRequest("%s", err)
	}

	// Resolve the L7 rule replacement before touching any resource so a
	// validation failure returns 400 with nothing written. Nil rules keep
	// the existing chain; an explicit empty object clears it.
	headerRules, err := resolveSecurityRulesUpdate(&req)
	if err != nil {
		return web.ApiResponse[struct{}]{}, &web.ApiError{
			Code:    http.StatusBadRequest,
			Message: err.Error(),
		}
	}

	policy := infra.SandboxNetworkConfig{
		AllowOut:            req.AllowOut,
		DenyOut:             req.DenyOut,
		AllowInternetAccess: req.AllowInternetAccess,
		HeaderRules:         headerRules,
	}
	user := GetUserFromContext(ctx)
	if user == nil {
		return web.ApiResponse[struct{}]{}, &web.ApiError{Message: userNotFoundMessage}
	}
	lookup := infra.GetSandboxOptions{SandboxID: sandboxID, Namespace: sc.getNamespaceOfUser(user)}
	if err := sc.manager.UpdateNetworkPolicy(ctx, user.ID.String(), lookup, policy); err != nil {
		var failure *managererrors.NetworkPolicyError
		if !errors.As(err, &failure) {
			return web.ApiResponse[struct{}]{}, sandboxLookupAPIError(sandboxID, err)
		}
		if failure.Resource == nil {
			return web.ApiResponse[struct{}]{}, badRequest("%s", failure.Err)
		}
		if apiErr := networkPolicyBadRequest(failure.Err); apiErr != nil {
			return web.ApiResponse[struct{}]{}, withSandboxResourceName(apiErr, *failure.Resource)
		}
		log.Error(err, "failed to update sandbox network policy")
		message := "Failed to update sandbox network configuration"
		var policyErr *managererrors.Error
		if errors.As(err, &policyErr) && policyErr.Code == managererrors.ErrorInternal {
			message = policyErr.Message
		}
		return web.ApiResponse[struct{}]{}, withSandboxResourceName(&web.ApiError{
			Code:    http.StatusInternalServerError,
			Message: message,
		}, *failure.Resource)
	}

	return web.ApiResponse[struct{}]{Code: http.StatusNoContent}, nil
}
