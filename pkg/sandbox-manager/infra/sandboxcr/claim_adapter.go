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
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxresource"
	"github.com/openkruise/agents/pkg/utils/runtime/config"
)

// claimOptions resolves request-scoped inputs once. Only the native engine
// sees the modifier, which runs on each hot or cold candidate before binding.
func (i *Infra) claimOptions(ctx context.Context, opts infra.CreateSandboxOptions) (claim.Options, error) {
	if err := validateLifecycleTimeout(opts.Lifecycle.RelativeTimeout); err != nil {
		return claim.Options{}, err
	}
	if err := validateUserMetadata(opts.Metadata, opts.OpenKruise.Labels); err != nil {
		return claim.Options{}, err
	}
	mounts, err := i.resolveRequestMounts(ctx, opts.UserNamespace, opts.Mounts, opts.Metadata)
	if err != nil {
		return claim.Options{}, err
	}
	inplace, err := nativeInplaceUpdate(opts.OpenKruise.InplaceUpdate)
	if err != nil {
		return claim.Options{}, err
	}
	var initRuntime *config.InitRuntimeOptions
	if opts.InitRuntime != nil {
		initRuntime = &config.InitRuntimeOptions{
			EnvVars:     maps.Clone(opts.InitRuntime.EnvVars),
			AccessToken: opts.AccessToken,
		}
	}
	// Only extension labels propagate to Pods. E2B metadata stays on the Sandbox.
	native, err := claim.ValidateAndInitClaimOptions(claim.Options{
		RuntimeTLSBundle:           i.RuntimeTLSBundle,
		CSIMount:                   mounts.options,
		Namespace:                  opts.Namespace,
		User:                       opts.User,
		Template:                   opts.Source,
		ControlPlaneSource:         v1alpha1.SandboxSourceE2B,
		UserMetadataKeys:           claim.BuildUserMetadataKeys(opts.OpenKruise.Labels, nil),
		Admission:                  opts.Admission,
		ReserveFailedSandboxFor:    opts.OpenKruise.ReserveFailedSandboxFor,
		InplaceUpdate:              inplace,
		InitRuntime:                initRuntime,
		AccessToken:                opts.AccessToken,
		MemoryPersistence:          opts.MemoryPersistence,
		ClaimTimeout:               opts.CreateTimeout,
		WaitReadyTimeout:           opts.WaitReadyTimeout,
		CreateOnNoStock:            ptr.Deref(opts.OpenKruise.CreateOnNoStock, true),
		TrafficAccessTokenValidity: opts.TrafficAccessTokenValidity,
	})
	if err != nil {
		return claim.Options{}, err
	}
	network, err := i.prepareNetworkPolicy(opts.Network, opts.OpenKruise.SecurityProfile)
	if err != nil {
		return claim.Options{}, err
	}
	inputs := createInputs{
		metadata:        opts.Metadata,
		labels:          opts.OpenKruise.Labels,
		returnSandboxIP: opts.OpenKruise.ReturnSandboxIP,
		lifecycle:       opts.Lifecycle,
		generateID:      opts.GenerateID,
	}
	native.Modifier = func(candidate claim.Handle) error {
		if err := applyCreateInputs(candidate, inputs); err != nil {
			return err
		}
		mounts.applyStorageAuth(candidate.GetAnnotations())
		network.applyTo(candidate)
		return nil
	}
	return native, nil
}

func nativeInplaceUpdate(opts *infra.InplaceUpdateOptions) (*claim.InplaceUpdateOptions, error) {
	if opts == nil {
		return nil, nil
	}
	requests, err := parseQuantityMap(opts.Requests)
	if err != nil {
		return nil, err
	}
	limits, err := parseQuantityMap(opts.Limits)
	if err != nil {
		return nil, err
	}
	out := &claim.InplaceUpdateOptions{Image: opts.Image}
	if len(requests) > 0 || len(limits) > 0 {
		out.Resources = &claim.InplaceUpdateResourcesOptions{Requests: requests, Limits: limits}
	}
	return out, nil
}

func parseQuantityMap(values map[string]string) (corev1.ResourceList, error) {
	if len(values) == 0 {
		return nil, nil
	}
	out := make(corev1.ResourceList, len(values))
	for name, value := range values {
		quantity, err := resource.ParseQuantity(value)
		if err != nil {
			return nil, managererrors.NewError(managererrors.ErrorBadRequest, "invalid resource %s quantity %q: %v", name, value, err)
		}
		out[corev1.ResourceName(name)] = quantity
	}
	return out, nil
}

// DefaultCreateSandbox is the clone-path create hook. Tests override it to
// intercept creation.
var DefaultCreateSandbox = claim.CreateSandbox

// waitForSandboxReady delegates to the native engine and copies the refreshed
// CR back onto the sandboxcr wrapper so subsequent clone steps observe the
// ready pod's capabilities (see the transport-resolution ordering in tryCloneSandbox).
func waitForSandboxReady(ctx context.Context, sbx *Sandbox, waitReadyTimeout time.Duration, cache infracache.Provider, observeCreation bool) (time.Duration, *claim.SandboxCreationResult, error) {
	view := claim.NewSandbox(sbx.Sandbox, sbx.Cache)
	cost, creation, err := claim.WaitForSandboxReady(ctx, view, waitReadyTimeout, cache, observeCreation)
	sbx.Sandbox = view.Sandbox
	return cost, creation, err
}

// clearFailedSandbox delegates cleanup/reserve of a failed clone to the native
// engine so both paths share one admission-release and retention policy.
func clearFailedSandbox(ctx context.Context, sbx *Sandbox, err error, reserveFor *time.Duration, admission *sandboxresource.SandboxAdmission, lockString string) error {
	if sbx == nil {
		return err
	}
	return claim.ClearFailedSandbox(ctx, claim.NewSandbox(sbx.Sandbox, sbx.Cache), err, reserveFor, admission, lockString)
}
