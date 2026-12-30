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
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxroute"
)

func TestSandboxIssueTrafficAccessToken(t *testing.T) {
	expiration := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	rootErr := errors.New("provider unavailable")
	tests := []struct {
		name                string
		namespace           string
		providerError       error
		validateError       error
		missingSandbox      bool
		replacedSandbox     bool
		expectError         string
		expectErrorIs       error
		expectProviderCalls int
		expectValidateCalls int
	}{
		{name: "success", namespace: "default", expectProviderCalls: 1, expectValidateCalls: 2},
		{name: "other namespace does not see the sandbox", namespace: "other", expectError: infra.ErrSandboxNotFound.Error(), expectErrorIs: infra.ErrSandboxNotFound},
		{name: "provider failure is returned", providerError: rootErr, expectError: rootErr.Error(), expectProviderCalls: 1, expectValidateCalls: 1},
		{name: "policy rejection prevents issuance", validateError: errors.New("not authorized"), expectError: "not authorized", expectValidateCalls: 1},
		{name: "replacement before signing is rejected", replacedSandbox: true, expectError: "changed during traffic access token issuance"},
		{name: "lookup miss is translated", missingSandbox: true, expectError: infra.ErrSandboxNotFound.Error(), expectErrorIs: infra.ErrSandboxNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			infraInstance, cachedClient := NewTestInfra(t, config.SandboxManagerOptions{})
			infraInstance.APIReader = nil
			sandbox := makeClaimedSandbox("default", "traffic-token", "10.0.0.1")
			sandbox.Annotations[identity.AnnotationEnableJwtAuth] = v1alpha1.True
			sandboxID := sandboxid.Resolve(sandbox)
			if !tt.missingSandbox {
				observed := sandbox
				if tt.replacedSandbox {
					observed = sandbox.DeepCopy()
					observed.UID = "replacement"
				}
				CreateSandboxWithStatus(t, cachedClient, observed)
				require.Eventually(t, func() bool {
					_, err := infraInstance.Cache.GetClaimedSandbox(t.Context(), infracache.GetClaimedSandboxOptions{SandboxID: sandboxID})
					return err == nil
				}, time.Second, 10*time.Millisecond)
			}

			var gotOpts identity.TokenOptions
			providerCalls := 0
			fake := &mockIdentityProvider{issueTokenWithOptsFunc: func(_ context.Context, _ *v1alpha1.Sandbox, opts identity.TokenOptions) (*identity.TokenResponse, error) {
				providerCalls++
				gotOpts = opts
				if tt.providerError != nil {
					return nil, tt.providerError
				}
				return &identity.TokenResponse{AccessToken: "signed-token", AccessTokenExpiration: expiration.Format(time.RFC3339)}, nil
			}}
			identity.RegisterProvider(fake)
			t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })

			validateCalls := 0
			bound := &Sandbox{Sandbox: sandbox, Cache: infraInstance.Cache, boundInfra: infraInstance}
			result, err := bound.IssueTrafficAccessToken(t.Context(), infra.IssueTrafficAccessTokenOptions{
				Namespace:         tt.namespace,
				RequestedValidity: time.Hour,
				Validate: func(infra.Sandbox) error {
					validateCalls++
					return tt.validateError
				},
			})
			if tt.expectError != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.expectError)
				if tt.expectErrorIs != nil {
					assert.ErrorIs(t, err, tt.expectErrorIs)
				}
				assert.Empty(t, result)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "signed-token", result.Token)
				assert.Equal(t, expiration, result.Expiration)
			}
			assert.Equal(t, tt.expectValidateCalls, validateCalls)
			assert.Equal(t, tt.expectProviderCalls, providerCalls)
			if tt.expectProviderCalls > 0 {
				assert.Equal(t, identity.TokenKindAccessToken, gotOpts.Kind)
				assert.Equal(t, time.Hour, gotOpts.RequestedValidity)
			}
			assert.NotContains(t, sandbox.Annotations, "trafficAccessToken")
		})
	}
}

func TestSandboxIssueTrafficAccessTokenValidation(t *testing.T) {
	tests := []struct {
		name        string
		infra       *Infra
		opts        infra.IssueTrafficAccessTokenOptions
		expectError string
	}{
		{name: "sandbox lookup is checked before the validator", expectError: "sandbox lookup is required"},
		{name: "sandbox lookup is required with a validator", opts: infra.IssueTrafficAccessTokenOptions{Validate: func(infra.Sandbox) error { return nil }}, expectError: "sandbox lookup is required"},
		{name: "validator is required", infra: &Infra{}, expectError: "validator is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &Sandbox{Sandbox: makeClaimedSandbox("default", "sandbox", ""), boundInfra: tt.infra}
			_, err := sandbox.IssueTrafficAccessToken(t.Context(), tt.opts)
			require.ErrorContains(t, err, tt.expectError)
		})
	}
}

func TestSandboxIssueTrafficAccessTokenRejectsReplacementOnRevalidationFallback(t *testing.T) {
	original := makeClaimedSandbox("default", "traffic-token", "10.0.0.1")
	original.ResourceVersion = "10"
	original.Annotations[identity.AnnotationEnableJwtAuth] = v1alpha1.True
	replacement := original.DeepCopy()
	replacement.UID = "replacement"
	replacement.ResourceVersion = "20"
	cache := &retryingClaimedSandboxCache{sandbox: original, succeedAfter: 1}
	infraInstance, reader := newInfraWithRetryingCache(cache, replacement)
	sandboxID := sandboxid.Resolve(original)
	identity.RegisterProvider(&mockIdentityProvider{issueTokenWithOptsFunc: func(context.Context, *v1alpha1.Sandbox, identity.TokenOptions) (*identity.TokenResponse, error) {
		setRouteResourceVersion(infraInstance, sandboxID, replacement.ResourceVersion)
		return &identity.TokenResponse{AccessToken: "signed-token", AccessTokenExpiration: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, nil
	}})
	t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })

	bound := &Sandbox{Sandbox: original, Cache: cache, boundInfra: infraInstance}
	result, err := bound.IssueTrafficAccessToken(t.Context(), infra.IssueTrafficAccessTokenOptions{
		Validate: func(infra.Sandbox) error { return nil },
	})
	require.ErrorIs(t, err, claim.ErrSandboxIdentityChanged)
	require.NotErrorIs(t, err, infra.ErrSandboxNotFound)
	require.Empty(t, result)
	require.Equal(t, int64(1), reader.getCalls.Load())
}

func TestSandboxIssueTrafficAccessTokenRevalidationIsBounded(t *testing.T) {
	const signedToken = "signed-token"
	// newVanishingSandbox returns a bound Sandbox whose informer lookup sees the
	// Sandbox until the provider runs, then keeps a route for it so the
	// revalidation lookup polls instead of failing fast.
	newVanishingSandbox := func(t *testing.T) *Sandbox {
		t.Helper()
		sandbox := makeClaimedSandbox("default", "revalidation-timeout", "10.0.0.1")
		// Match the retained route version so the initial observation stays on the
		// informer cache path and never needs an APIReader fallback.
		sandbox.ResourceVersion = "10"
		cached := &retryingClaimedSandboxCache{sandbox: sandbox, succeedAfter: 1}
		identity.RegisterProvider(&mockIdentityProvider{issueTokenWithOptsFunc: func(context.Context, *v1alpha1.Sandbox, identity.TokenOptions) (*identity.TokenResponse, error) {
			cached.sandbox = nil
			return &identity.TokenResponse{AccessToken: signedToken, AccessTokenExpiration: time.Now().Add(time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339)}, nil
		}})
		t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })
		sandboxID := sandboxid.Resolve(sandbox)
		routes := stubRouteReader{sandboxID: {ResourceVersion: sandbox.ResourceVersion, Owner: sandbox.Annotations[v1alpha1.AnnotationOwner]}}
		return &Sandbox{Sandbox: sandbox, Cache: cached, boundInfra: &Infra{Cache: cached, Routes: routes}}
	}

	t.Run("another owner's route cannot prolong revalidation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sandbox := newVanishingSandbox(t)
			sandbox.boundInfra.Routes.(stubRouteReader)[sandbox.GetSandboxID()] = sandboxroute.Route{
				Namespace: sandbox.Namespace, Owner: "other", ResourceVersion: sandbox.ResourceVersion,
			}
			result, err := sandbox.IssueTrafficAccessToken(t.Context(), infra.IssueTrafficAccessTokenOptions{
				Namespace: sandbox.Namespace,
				Validate:  func(infra.Sandbox) error { return nil },
			})
			require.ErrorIs(t, err, infra.ErrSandboxNotFound)
			assert.Empty(t, result)
		})
	})

	t.Run("revalidation deadline fails the refresh", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sandbox := newVanishingSandbox(t)

			start := time.Now()
			result, err := sandbox.IssueTrafficAccessToken(t.Context(), infra.IssueTrafficAccessTokenOptions{
				Validate: func(infra.Sandbox) error { return nil },
			})
			require.ErrorContains(t, err, "revalidating sandbox "+sandbox.GetSandboxID()+" after traffic access token issuance timed out")
			assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
			assert.NotContains(t, err.Error(), signedToken)
			assert.Empty(t, result)
			// The revalidation must stop at its own bound, not the caller's budget.
			assert.GreaterOrEqual(t, time.Since(start), trafficTokenRevalidateTimeout)
			assert.LessOrEqual(t, time.Since(start), trafficTokenRevalidateTimeout+RetryInterval)
		})
	})

	t.Run("caller deadline wins when it is shorter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sandbox := newVanishingSandbox(t)
			callerCtx, cancel := context.WithTimeout(t.Context(), trafficTokenRevalidateTimeout/2)
			defer cancel()

			result, err := sandbox.IssueTrafficAccessToken(callerCtx, infra.IssueTrafficAccessTokenOptions{
				Validate: func(infra.Sandbox) error { return nil },
			})
			// A caller that ran out of budget keeps its own error instead of
			// being relabeled as a revalidation timeout.
			require.ErrorIs(t, err, context.DeadlineExceeded)
			assert.NotContains(t, err.Error(), "revalidating sandbox")
			assert.Empty(t, result)
		})
	})
}

func TestSandboxIssueTrafficAccessTokenRejectsContextEndDuringValidation(t *testing.T) {
	tests := []struct {
		name           string
		callerDeadline time.Duration
		cancelCaller   bool
		wantCause      error
	}{
		{name: "revalidation deadline"},
		{name: "shorter caller deadline", callerDeadline: trafficTokenRevalidateTimeout / 2, wantCause: context.DeadlineExceeded},
		{name: "caller cancellation", cancelCaller: true, wantCause: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sandbox := makeClaimedSandbox("default", "validation-timeout", "10.0.0.1")
				cached := &retryingClaimedSandboxCache{sandbox: sandbox, succeedAfter: 1}
				bound := &Sandbox{Sandbox: sandbox, Cache: cached, boundInfra: &Infra{Cache: cached}}
				const signedToken = "signed-token"
				identity.RegisterProvider(&mockIdentityProvider{issueTokenWithOptsFunc: func(context.Context, *v1alpha1.Sandbox, identity.TokenOptions) (*identity.TokenResponse, error) {
					return &identity.TokenResponse{AccessToken: signedToken, AccessTokenExpiration: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}, nil
				}})
				t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })

				callerCtx, cancelCaller := context.WithCancel(t.Context())
				defer cancelCaller()
				if tt.callerDeadline > 0 {
					var cancelDeadline context.CancelFunc
					callerCtx, cancelDeadline = context.WithTimeout(callerCtx, tt.callerDeadline)
					defer cancelDeadline()
				}

				validateCalls := 0
				result, err := bound.IssueTrafficAccessToken(callerCtx, infra.IssueTrafficAccessTokenOptions{
					Validate: func(infra.Sandbox) error {
						validateCalls++
						if validateCalls == 2 {
							switch {
							case tt.cancelCaller:
								cancelCaller()
							case tt.callerDeadline > 0:
								<-callerCtx.Done()
							default:
								time.Sleep(trafficTokenRevalidateTimeout + time.Millisecond)
							}
						}
						return nil
					},
				})
				require.Equal(t, 2, validateCalls)
				if tt.wantCause == nil {
					require.ErrorContains(t, err, "revalidating sandbox "+sandboxid.Resolve(sandbox)+" after traffic access token issuance timed out")
					assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
				} else {
					require.ErrorIs(t, err, tt.wantCause)
					assert.NotContains(t, err.Error(), "revalidating sandbox")
				}
				assert.NotContains(t, err.Error(), signedToken)
				assert.Empty(t, result)
			})
		})
	}
}

func TestSandboxIssueTrafficAccessTokenExpiresDuringRevalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sandbox := makeClaimedSandbox("default", "revalidation-expiry", "10.0.0.1")
		cached, _, err := cachetest.NewTestCache(t, sandbox)
		require.NoError(t, err)
		bound := &Sandbox{Sandbox: sandbox, Cache: cached, boundInfra: &Infra{Cache: cached}}
		expiresAt := time.Now().Add(time.Second).UTC().Truncate(time.Second)
		const signedToken = "signed-token"
		identity.RegisterProvider(&mockIdentityProvider{issueTokenWithOptsFunc: func(context.Context, *v1alpha1.Sandbox, identity.TokenOptions) (*identity.TokenResponse, error) {
			return &identity.TokenResponse{AccessToken: signedToken, AccessTokenExpiration: expiresAt.Format(time.RFC3339)}, nil
		}})
		t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })

		validateCalls := 0
		result, err := bound.IssueTrafficAccessToken(t.Context(), infra.IssueTrafficAccessTokenOptions{
			Validate: func(infra.Sandbox) error {
				validateCalls++
				if validateCalls == 2 {
					require.True(t, expiresAt.After(time.Now()))
					time.Sleep(time.Until(expiresAt))
				}
				return nil
			},
		})
		require.Equal(t, 2, validateCalls)
		require.True(t, expiresAt.Equal(time.Now()))
		require.ErrorContains(t, err, "traffic access token expired during sandbox revalidation")
		assert.Equal(t, managererrors.ErrorUnavailable, managererrors.GetErrCode(err))
		assert.NotContains(t, err.Error(), signedToken)
		assert.Empty(t, result)
	})
}
