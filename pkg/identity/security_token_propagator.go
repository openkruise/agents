/*
Copyright 2025.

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

package identity

import (
	"context"

	"k8s.io/klog/v2"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	agentsruntime "github.com/openkruise/agents/pkg/utils/runtime"
)

// SecurityTokenPropagator writes an issued security token into the sandbox runtime,
// and is invoked only after issuance succeeded. sbx supplies the runtime URL and
// access token; tokenResp is the credential to deliver.
//
// rtOpts is the transport resolved by the caller (see runtime.TransportOptionsFor) and
// must be forwarded to the runtime client (e.g. WriteFileWithRuntime) so the credential
// uses the same transport as the rest of the flow; an empty slice keeps the legacy
// plaintext path. The community baseline registers no propagators; enterprise
// deployments register them via RegisterSecurityTokenPropagator.
type SecurityTokenPropagator func(ctx context.Context, sbx *agentsv1alpha1.Sandbox, tokenResp *TokenResponse,
	rtOpts ...agentsruntime.Option) error

// securityTokenPropagators holds all registered propagator functions.
// Enterprise packages register handlers here during init() via RegisterSecurityTokenPropagator().
// These are consumed by initSecureProvider() when creating the secureIdentityProvider.
// Community code does not register any handlers — the slice stays empty.
//
// IMPORTANT: This slice MUST only be modified during init() phase via RegisterSecurityTokenPropagator().
// It is NOT safe to modify at runtime due to concurrent reads from multiple goroutines.
var securityTokenPropagators []SecurityTokenPropagator

// RegisterSecurityTokenPropagator appends a propagator to the global registry.
// Enterprise packages call this during init() to register token processing handlers
// (e.g., WriteSecurityTokenToRuntime). The registered propagators are incorporated into
// the secureIdentityProvider when initSecureProvider() runs.
func RegisterSecurityTokenPropagator(propagator SecurityTokenPropagator) {
	securityTokenPropagators = append(securityTokenPropagators, propagator)
	klog.Infof("security token propagator registered, total: %d", len(securityTokenPropagators))
}

// SecurityTokenPropagatorCount returns the number of registered security token propagators.
func SecurityTokenPropagatorCount() int {
	return len(securityTokenPropagators)
}
