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
	"fmt"
	"time"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/identity"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
)

// trafficTokenRevalidateTimeout bounds the observation and validation after
// issuance, even when a retained route makes a cache miss retryable.
const trafficTokenRevalidateTimeout = 2 * time.Second

// IssueTrafficAccessToken issues a token for the current Sandbox
// observation. The signed token binds the Sandbox ID and UID, which the gateway
// checks against the selected route.
func (i *Infra) IssueTrafficAccessToken(ctx context.Context, opts infra.IssueTrafficAccessTokenOptions) (infra.TrafficAccessToken, error) {
	if opts.Sandbox == nil {
		return infra.TrafficAccessToken{}, fmt.Errorf("authorized sandbox is required")
	}
	if opts.Validate == nil {
		return infra.TrafficAccessToken{}, fmt.Errorf("traffic token validator is required")
	}
	sandboxID := opts.Sandbox.GetSandboxID()
	namespace, name, uid := opts.Sandbox.GetNamespace(), opts.Sandbox.GetName(), opts.Sandbox.GetUID()
	validate := func(observed *v1alpha1.Sandbox) error {
		if observed.Namespace != namespace || observed.Name != name || observed.UID != uid || sandboxid.Resolve(observed) != sandboxID {
			return managererrors.NewError(managererrors.ErrorUnavailable, "sandbox %s changed during traffic access token issuance", sandboxID)
		}
		return opts.Validate(AsSandbox(observed, i.Cache))
	}
	lookupOpts := infra.GetSandboxOptions{Namespace: opts.Namespace, SandboxID: sandboxID}
	initial, err := i.getSandboxObservation(ctx, lookupOpts)
	if err != nil {
		return infra.TrafficAccessToken{}, err
	}
	if err := validate(initial); err != nil {
		return infra.TrafficAccessToken{}, err
	}

	response, err := identity.IssueSandboxAccessToken(ctx, initial, identity.TokenOptions{RequestedValidity: opts.RequestedValidity})
	if err != nil {
		return infra.TrafficAccessToken{}, err
	}

	// Verify the same instance and its current policy after the provider returns.
	// The revalidation carries its own deadline: the provider may have consumed
	// most of the caller's budget, and a Sandbox that disappeared while it ran
	// would otherwise keep polling the informer cache until that budget runs out.
	revalidateCtx, cancelRevalidate := context.WithTimeout(ctx, trafficTokenRevalidateTimeout)
	defer cancelRevalidate()
	fresh, err := i.getSandboxObservation(revalidateCtx, lookupOpts)
	if err == nil {
		err = validate(fresh)
	}
	revalidationErr := revalidateCtx.Err()
	// The caller can be canceled before cancellation reaches revalidateCtx.
	if callerErr := ctx.Err(); callerErr != nil {
		return infra.TrafficAccessToken{}, callerErr
	}
	if revalidationErr != nil {
		return infra.TrafficAccessToken{}, managererrors.NewError(managererrors.ErrorUnavailable,
			"revalidating sandbox %s after traffic access token issuance timed out", sandboxID)
	}
	if err != nil {
		return infra.TrafficAccessToken{}, err
	}

	expiresAt, err := time.Parse(time.RFC3339, response.AccessTokenExpiration)
	if err != nil {
		return infra.TrafficAccessToken{}, fmt.Errorf("parse validated traffic access token expiration: %w", err)
	}
	if !expiresAt.After(time.Now()) {
		return infra.TrafficAccessToken{}, managererrors.NewError(managererrors.ErrorUnavailable, "traffic access token expired during sandbox revalidation")
	}
	return infra.TrafficAccessToken{Token: response.AccessToken, Expiration: expiresAt}, nil
}
