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

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/common"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/autopause"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/controller/sandboxset"
	"github.com/openkruise/agents/pkg/externalhook"
	"github.com/openkruise/agents/pkg/features"
	claimengine "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
	annotationutils "github.com/openkruise/agents/pkg/utils/annotations"
	"github.com/openkruise/agents/pkg/utils/csiutils"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
	"github.com/openkruise/agents/pkg/utils/sidecarutils"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

type commonControl struct {
	client.Client
	recorder        record.EventRecorder
	cache           cache.Provider
	storageRegistry storages.VolumeMountProviderRegistry
	pickCache       sync.Map
	// runtimeTLSBundle is the client TLS bundle for reaching TLS-capable
	// agent-runtimes during claim post-processing. Nil means this controller is
	// not configured for runtime TLS, in which case claiming a sandbox that
	// already advertises the capability fails instead of downgrading to
	// plaintext (see runtime.TransportOptionsFor).
	runtimeTLSBundle *runtimeclient.TLSBundle
}

var ErrInvalidClaimSpec = errors.New("invalid SandboxClaim spec")

func NewCommonControl(c client.Client, recorder record.EventRecorder, cache cache.Provider,
	runtimeTLSBundle *runtimeclient.TLSBundle) ClaimControl {
	// Note: sandboxClient and cache can be nil for unit tests
	// In production, SetupWithManager always provides these dependencies

	control := &commonControl{
		Client:           c,
		recorder:         recorder,
		cache:            cache,
		storageRegistry:  storages.NewStorageProvider(),
		pickCache:        sync.Map{},
		runtimeTLSBundle: runtimeTLSBundle,
	}

	return control
}

// EnsureClaimClaiming handles the logic for claiming sandboxes
func (c *commonControl) EnsureClaimClaiming(ctx context.Context, args ClaimArgs) (RequeueStrategy, error) {
	log := logf.FromContext(ctx)
	claim, sandboxSet := args.Claim, args.SandboxSet
	if claim.Spec.CheckpointName != "" {
		return c.ensureCheckpointClaim(ctx, args)
	}

	// Step 1: Get desired replicas
	desiredReplicas := getDesiredReplicas(claim)

	// Step 2: Get current count from status
	statusCount := claim.Status.ClaimedReplicas

	waitForCount, err := c.resumeDeferredClaims(ctx, claim)
	if err != nil {
		return RequeueAfter(ClaimRetryInterval), err
	}
	if waitForCount {
		// The completion annotation and Sandbox Ready are written separately.
		// Do not pick more stock until the recovered ownership can be counted.
		return RequeueAfter(ClaimRetryInterval), nil
	}

	// Step 3: Recovery logic - query actual count to prevent loss
	// This handles edge cases:
	// - Controller crashes after claiming but before status update
	// - Status update fails due to network issues
	// TODO: Known edge case - if the following sequence happens:
	//   1. Sandboxes are successfully claimed
	//   2. Controller crashes before status update
	//   3. User manually deletes some claimed sandboxes
	//   4. Controller restarts
	//   Then the controller will create new sandboxes to reach the desired replicas,
	//   even though the user intentionally deleted them, it's an extremely rare case.
	actualCount, err := c.countClaimedSandboxes(ctx, claim)
	if err != nil {
		return NoRequeue(), fmt.Errorf("failed to count claimed sandboxes: %w", err)
	}

	// Step 4: Use max(statusCount, actualCount) to get current count
	currentCount := statusCount
	if actualCount > currentCount {
		log.Info("Status count mismatch, using actual count",
			"statusCount", statusCount,
			"actualCount", actualCount)
		currentCount = actualCount
	}

	// Step 5: Update status with current count
	args.NewStatus.ClaimedReplicas = currentCount

	// Step 6: Check if already completed
	if currentCount >= desiredReplicas {
		log.Info("All replicas claimed",
			"claimed", currentCount,
			"desired", desiredReplicas)
		c.recorder.Event(claim, "Normal", "ClaimCompleted",
			fmt.Sprintf("Successfully claimed %d/%d sandboxes", currentCount, desiredReplicas))
		args.NewStatus.Message = fmt.Sprintf("Completed: %d/%d claimed", currentCount, desiredReplicas)
		sandboxSetClaimsTotal.WithLabelValues(claim.Namespace, "success").Inc()
		// Requeue immediately to transition to Completed phase
		return RequeueImmediately(), nil
	}

	// Step 7: Precondition
	if claim.Spec.InplaceUpdate != nil {
		if res := claim.Spec.InplaceUpdate.Resources; res != nil && (len(res.Requests) > 0 || len(res.Limits) > 0) {
			if !utilfeature.DefaultFeatureGate.Enabled(features.SandboxInPlaceResourceResizeGate) {
				msg := fmt.Sprintf("in-place resource resize is disabled by feature gate %s", features.SandboxInPlaceResourceResizeGate)
				log.Info(msg)
				c.recorder.Event(claim, "Warning", "FeatureGateDisabled", msg)
				TransitionToCompleted(args.NewStatus, "FeatureGateDisabled", msg)
				return NoRequeue(), nil
			}
		}
	}

	// Step 7.1: Validate the inplace update request up front so invalid input
	// fails fast with an accurate reason instead of spinning until
	// ClaimTimeout with a misleading NoAvailableSandboxes event. Only
	// sandbox-independent rules are checked here; revision-dependent checks
	// (memory downscale, QoS class change) run per candidate in
	// the neutral claim engine.
	if claim.Spec.InplaceUpdate != nil && claim.Spec.InplaceUpdate.Resources != nil {
		res := claim.Spec.InplaceUpdate.Resources
		if err := claimengine.ValidateResizeResources(res.Requests, res.Limits); err != nil {
			msg := err.Error()
			log.Info(msg)
			c.recorder.Event(claim, "Warning", "InvalidInplaceUpdateResources", msg)
			TransitionToCompleted(args.NewStatus, "InvalidInplaceUpdateResources", msg)
			return NoRequeue(), nil
		}
	}

	// Step 8: Calculate batch size
	remaining := desiredReplicas - currentCount
	batchSize := min(int(remaining), MaxClaimBatchSize)

	// Step 8: Perform claim, bounded by an explicit ClaimTimeout so a slow
	// external approval cannot hold a reconcile worker and locked sandbox past
	// the user-configured deadline. A nil ClaimTimeout keeps the established
	// contract of waiting for pool stock indefinitely.
	hasClaimDeadline := claim.Spec.ClaimTimeout != nil && claim.Spec.ClaimTimeout.Duration > 0 &&
		args.NewStatus.ClaimStartTime != nil && !args.NewStatus.ClaimStartTime.IsZero()
	claimStart := time.Now()
	claimCtx := ctx
	cancel := func() {}
	if hasClaimDeadline {
		claimStart = args.NewStatus.ClaimStartTime.Time
		claimCtx, cancel = context.WithDeadline(ctx, claimStart.Add(claim.Spec.ClaimTimeout.Duration))
	}
	claimed, err := c.claimSandboxes(claimCtx, claim, sandboxSet, batchSize)
	cancel()
	args.NewStatus.ClaimedReplicas = currentCount + int32(claimed) // #nosec G115 -- K8s object count
	if err != nil {
		if reason := externalWebhookTerminalReason(err); reason != "" {
			// Terminal configuration error, invalid gate metadata, or definitive
			// external refusal: retrying only burns pool instances until ClaimTimeout.
			// Complete with the real reason, retaining any instances this batch
			// already claimed.
			msg := err.Error()
			log.Info("External webhook terminal failure, completing claim without retry", "reason", reason, "err", err)
			c.recorder.Event(claim, "Warning", reason, msg)
			TransitionToCompleted(args.NewStatus, reason, msg)
			if claimed > 0 {
				sandboxset.IncSandboxesClaimedTotal(sandboxSet.Namespace, sandboxSet.Name, claimed)
			}
			sandboxSetClaimsTotal.WithLabelValues(claim.Namespace, "failed").Inc()
			return NoRequeue(), nil
		}
		if errors.Is(err, ErrInvalidClaimSpec) {
			// Strip the generic "failed to build claim options" wrapper so users
			// see the actual validation reason in status and events. This must be
			// checked before the timeout branch: an already-expired deadline must
			// not mask invalid input as ClaimTimeoutReached.
			msg := err.Error()
			if inner := errors.Unwrap(err); inner != nil {
				msg = inner.Error()
			}
			log.Info("Invalid SandboxClaim spec, completing claim without retry", "err", err)
			c.recorder.Event(claim, "Warning", "InvalidClaimSpec", msg)
			TransitionToCompleted(args.NewStatus, "InvalidClaimSpec", msg)
			return NoRequeue(), nil
		}
		if hasClaimDeadline && errors.Is(claimCtx.Err(), context.DeadlineExceeded) {
			elapsed := time.Since(claimStart)
			log.Info("Claim timeout reached while claiming sandboxes", "elapsed", elapsed, "err", err)
			transitionToCompletedWithTimeout(args.NewStatus, elapsed, claim)
			return RequeueImmediately(), nil
		}
		log.Error(err, "Claim attempts completed with errors",
			"claimed", claimed, "attempted", batchSize)
	}

	// Step 9: Update final count and status
	finalCount := args.NewStatus.ClaimedReplicas
	args.NewStatus.Message = fmt.Sprintf("Claiming sandboxes: %d/%d claimed", finalCount, desiredReplicas)

	// Step 10: Record results and determine requeue strategy
	if claimed > 0 {
		sandboxset.IncSandboxesClaimedTotal(sandboxSet.Namespace, sandboxSet.Name, claimed)
		log.Info("Claimed sandboxes in this cycle",
			"claimed", claimed,
			"total", finalCount,
			"desired", desiredReplicas)
		c.recorder.Event(claim, "Normal", "SandboxClaimed",
			fmt.Sprintf("Claimed %d sandbox(es), total: %d/%d", claimed, finalCount, desiredReplicas))
		// Made progress, requeue immediately to continue claiming
		return RequeueImmediately(), nil
	}

	// No progress - no available sandboxes
	log.Info("No available sandboxes, will retry",
		"retryInterval", ClaimRetryInterval)
	c.recorder.Event(claim, "Warning", "NoAvailableSandboxes",
		fmt.Sprintf("No available sandboxes in pool %s", sandboxSet.Name))
	sandboxSetClaimsTotal.WithLabelValues(claim.Namespace, "failed").Inc()
	// Retry after interval to avoid busy loop
	return RequeueAfter(ClaimRetryInterval), nil
}

// EnsureClaimCompleted handles claim in Completed phase
func (c *commonControl) EnsureClaimCompleted(ctx context.Context, args ClaimArgs) (RequeueStrategy, error) {
	log := logf.FromContext(ctx)
	claim := args.Claim

	log.V(1).Info("EnsureClaimCompleted called", "phase", args.NewStatus.Phase)

	if claim.Spec.CheckpointName != "" && claim.UID != "" {
		strategy, err := c.cleanupCheckpointClaimSandboxes(ctx, claim)
		if err != nil || strategy.Immediate || strategy.After > 0 {
			return strategy, err
		}
	}

	// Check if TTL cleanup is needed
	if claim.Spec.TTLAfterCompleted != nil && args.NewStatus.CompletionTime != nil {
		ttl := claim.Spec.TTLAfterCompleted.Duration
		// Negative TTL means never delete - skip TTL cleanup
		if ttl < 0 {
			log.V(1).Info("TTL is negative, skipping automatic deletion (never delete)", "ttl", ttl)
			return NoRequeue(), nil
		}
		elapsed := time.Since(args.NewStatus.CompletionTime.Time)

		log.Info("Checking TTL for cleanup", "ttl", ttl, "elapsed", elapsed, "completionTime", args.NewStatus.CompletionTime.Time)

		// Check if TTL expired
		if elapsed >= ttl {
			log.Info("TTL expired, deleting SandboxClaim", "ttl", ttl, "elapsed", elapsed)
			c.recorder.Event(claim, "Normal", "SandboxClaimTTLDelete", fmt.Sprintf("Deleting SandboxClaim after TTL of %v", ttl))
			if err := c.Delete(ctx, claim); err != nil {
				// The informer cache can lag behind a deletion by the user or another
				// actor. The claim is already gone, so TTL cleanup has nothing left to
				// do and must not count the deletion as a TTL expiration.
				if apierrors.IsNotFound(err) {
					log.Info("SandboxClaim already deleted, skipping TTL deletion")
					return NoRequeue(), nil
				}
				log.Error(err, "failed to delete SandboxClaim")
				// Return error to trigger exponential backoff retry
				return NoRequeue(), err
			}

			sandboxClaimExpiredTotal.WithLabelValues(claim.Namespace).Inc()
			log.Info("SandboxClaim deleted successfully due to TTL expiration")
			return NoRequeue(), nil
		}

		// TTL not yet expired, calculate remaining time
		remaining := ttl - elapsed
		log.V(1).Info("TTL not yet expired, will requeue", "remaining", remaining)
		return RequeueAfter(remaining), nil
	}

	// No TTL configured, no need to requeue
	log.V(1).Info("No TTL cleanup configured", "hasTTL", claim.Spec.TTLAfterCompleted != nil, "hasCompletionTime", args.NewStatus.CompletionTime != nil)
	return NoRequeue(), nil
}

// claimSandboxes attempts to claim up to batchSize sandboxes from the pool
//
// It drives the neutral claim engine in pkg/lifecycle/claim directly, so this
// controller keeps a dependency closure free of pkg/sandbox-manager/** and
// pkg/servers/**.
func (c *commonControl) claimSandboxes(ctx context.Context, claim *agentsv1alpha1.SandboxClaim, sandboxSet *agentsv1alpha1.SandboxSet, batchSize int) (int, error) {
	log := logf.FromContext(ctx)

	// Validate and build claim options
	opts, err := c.buildClaimOptions(ctx, claim, sandboxSet)
	if err != nil {
		return 0, fmt.Errorf("failed to build claim options: %w", err)
	}

	claimLockChannel := make(chan struct{}, batchSize) // set to max batch size, not controlled
	limiter := rate.NewLimiter(rate.Inf, batchSize)
	// Attempt to claim sandboxes concurrently using DoItSlowly
	claimedCount, err := utils.DoItSlowly(batchSize, InitialClaimBatchSize, func() error {
		// Repick within this replica's worker. Exhausted attempts follow the
		// normal batch requeue policy, even when ClaimTimeout is unset.
		for attempt := 1; ; attempt++ {
			sbx, claimMetrics, claimErr := claimengine.TryClaimSandbox(ctx, opts, &c.pickCache, c.cache, claimLockChannel, limiter)
			// Record bound instances even when post-processing failed.
			recordSandboxClaims(claimMetrics.ClaimResults)
			if claimErr == nil {
				log.Info("Successfully claimed sandbox",
					"sandbox", sbx.GetName(),
					"totalCost", claimMetrics.Total,
					"pickAndLock", claimMetrics.PickAndLock,
					"initRuntime", claimMetrics.InitRuntime)
				return nil
			}
			var retry claimengine.RetriableError
			if attempt < claimengine.DefaultMaxClaimAttempts && ctx.Err() == nil &&
				errors.As(claimErr, &retry) && retry.WarmPoolConflict {
				continue
			}
			log.Error(claimErr, "Failed to claim sandbox")
			return claimErr
		}
	})

	if claimedCount > 0 {
		log.Info("Claimed sandboxes successfully", "count", claimedCount, "attempted", batchSize)
	}

	return claimedCount, err
}

// externalWebhookTerminalReason maps the external gate terminal errors onto
// their claim completion reasons.
func externalWebhookTerminalReason(err error) string {
	switch {
	case errors.Is(err, externalhook.ErrInvalidMetadata):
		return "ExternalWebhookInvalidMetadata"
	case errors.Is(err, externalhook.ErrRejected):
		return "ExternalWebhookRejected"
	case errors.Is(err, externalhook.ErrMisconfigured):
		return "ExternalWebhookMisconfigured"
	}
	return ""
}

// validateClaimReservedKeys rejects claim specs that set system-owned
// sandbox identity keys or try to disable the external webhook trigger.
func validateClaimReservedKeys(claim *agentsv1alpha1.SandboxClaim) error {
	if _, exists := claim.Spec.Annotations[agentsv1alpha1.AnnotationSandboxTemplate]; exists {
		return fmt.Errorf("%w: baseline template annotation is system-owned", ErrInvalidClaimSpec)
	}
	if _, exists := claim.Spec.Labels[agentsv1alpha1.LabelSandboxID]; exists {
		return fmt.Errorf("%w: label %q is reserved and cannot be set by SandboxClaim", ErrInvalidClaimSpec, agentsv1alpha1.LabelSandboxID)
	}
	if _, exists := claim.Spec.Annotations[agentsv1alpha1.AnnotationSandboxID]; exists {
		return fmt.Errorf("%w: annotation %q is reserved and cannot be set by SandboxClaim", ErrInvalidClaimSpec, agentsv1alpha1.AnnotationSandboxID)
	}
	// A claim may arm the gate by setting the external webhook trigger to
	// "true", but any other value (including false) is rejected so a claim
	// cannot disable a template-armed gate.
	for _, metadata := range []struct {
		kind   string
		values map[string]string
	}{
		{kind: "annotation", values: claim.Spec.Annotations},
		{kind: "label", values: claim.Spec.Labels},
	} {
		if value, exists := metadata.values[agentsv1alpha1.AnnotationExternalSandboxWebhook]; exists && !strings.EqualFold(value, "true") {
			return fmt.Errorf("%w: %s %q may only be set to \"true\" by SandboxClaim", ErrInvalidClaimSpec, metadata.kind, agentsv1alpha1.AnnotationExternalSandboxWebhook)
		}
	}
	return nil
}

// resolveTemplate resolves an inline or referenced SandboxTemplate for the
// pool, returning nil when the SandboxSet carries neither.
func (c *commonControl) resolveTemplate(ctx context.Context, sandboxSet *agentsv1alpha1.SandboxSet) (*corev1.PodTemplateSpec, error) {
	if sandboxSet == nil {
		return nil, nil
	}
	if sandboxSet.Spec.TemplateRef != nil && c.Client == nil {
		return nil, fmt.Errorf("cannot resolve sandbox template %q: client is not configured", sandboxSet.Spec.TemplateRef.Name)
	}
	return utils.GetTemplateSpec(ctx, c.Client, sandboxSet.Namespace, &sandboxSet.Spec)
}

// validateExternalWebhookMetadata validates claim-armed gate metadata before
// option construction. Template-armed candidates are validated per candidate in
// the claim engine once the candidate's own metadata is known.
func (c *commonControl) validateExternalWebhookMetadata(claim *agentsv1alpha1.SandboxClaim) error {
	if !externalhook.HasMetadataValidator() || !externalhook.Enabled(claim.Spec.Annotations, claim.Spec.Labels) {
		return nil
	}
	if err := externalhook.ValidateMetadata(claim.Spec.Annotations, claim.Spec.Labels); err != nil {
		return fmt.Errorf("%w: %w: %v", ErrInvalidClaimSpec, externalhook.ErrInvalidMetadata, err)
	}
	return nil
}

func validateClaimOverrides(claim *agentsv1alpha1.SandboxClaim, sandboxSet *agentsv1alpha1.SandboxSet) error {
	if sandboxSet.Spec.StartupMode != agentsv1alpha1.StartupModeDeferred && len(claim.Spec.Command) > 0 {
		return fmt.Errorf("%w: spec.command requires startupMode=Deferred", ErrInvalidClaimSpec)
	}
	if sandboxSet.Spec.StartupMode == agentsv1alpha1.StartupModeDeferred {
		if err := runtimeclient.ValidateStartupData(runtimeconfig.StartupData{EnvVars: claim.Spec.EnvVars, Command: claim.Spec.Command}); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidClaimSpec, err)
		}
	}
	return validateClaimReservedKeys(claim)
}

// buildClaimOptions constructs claim.Options for TryClaimSandbox
func (c *commonControl) buildClaimOptions(ctx context.Context, claim *agentsv1alpha1.SandboxClaim, sandboxSet *agentsv1alpha1.SandboxSet) (claimengine.Options, error) {
	if err := validateClaimOverrides(claim, sandboxSet); err != nil {
		return claimengine.Options{}, err
	}
	if err := c.validateExternalWebhookMetadata(claim); err != nil {
		return claimengine.Options{}, err
	}
	// finalProbes is the effective probe set the policy is validated against:
	// the pool probes when the claim carries none, otherwise the merged set.
	finalProbes := sandboxSet.Spec.Probes
	if len(claim.Spec.Probes) > 0 {
		if errs := autopause.ValidateProbes(claim.Spec.Probes, field.NewPath("spec", "probes")); len(errs) > 0 {
			return claimengine.Options{}, fmt.Errorf("%w: %v", ErrInvalidClaimSpec, errs.ToAggregate())
		}
		finalProbes = autopause.MergeProbes(sandboxSet.Spec.Probes, claim.Spec.Probes)
		if len(finalProbes) > autopause.MaxSandboxProbes {
			return claimengine.Options{}, fmt.Errorf("%w: merged probes exceed the Sandbox limit of %d", ErrInvalidClaimSpec, autopause.MaxSandboxProbes)
		}
	}
	if claim.Spec.AutoPausePolicy != nil {
		// A policy may reference probes the claim itself carries, so validate
		// it against the merged set rather than the pool probes alone.
		if errs := autopause.ValidateAutoPausePolicy(claim.Spec.AutoPausePolicy, finalProbes, field.NewPath("spec", "autoPausePolicy")); len(errs) > 0 {
			return claimengine.Options{}, fmt.Errorf("%w: %v", ErrInvalidClaimSpec, errs.ToAggregate())
		}
	}
	var reserveFailedSandboxFor *time.Duration
	if claim.Spec.ReserveFailedSandbox {
		reserveFailedSandboxFor = ptr.To(claimengine.ReserveFailedSandboxForever)
	}
	// known-limit: Recycled Sandboxes reset spec only; existing VKPod execution
	// config may remain stale even when probe claims skip virtual-node candidates.
	// Future recycle support should recreate the Pod or reapply platform config.

	// storageAuthAnnotation holds the annotation key-value pair built by the
	// BuildStorageAuthAnnotation hook (populated later, captured by reference).
	var storageAuthKey, storageAuthValue string

	opts := claimengine.Options{
		Namespace:   claim.Namespace,
		User:        string(claim.UID), // Use UID to ensure uniqueness across claim recreations
		Template:    sandboxSet.Name,
		AccessToken: runtimeconfig.NewDefaultAccessToken(),
		ProbeUpdatesEnabled: utilfeature.DefaultFeatureGate.Enabled(features.AutoPauseControllerGate) &&
			utilfeature.DefaultFeatureGate.Enabled(features.KruiseIntegrationGate),
		Modifier: func(sbx claimengine.Handle) error {
			return applyClaimMetadata(sbx, claim, &storageAuthKey, &storageAuthValue)
		},
		AutoPausePolicy:         claim.Spec.AutoPausePolicy,
		Probes:                  claim.Spec.Probes,
		ReserveFailedSandboxFor: reserveFailedSandboxFor,
		CreateOnNoStock:         claim.Spec.CreateOnNoStock,
		UserMetadataKeys:        claimengine.BuildUserMetadataKeys(claim.Spec.Labels, claim.Spec.Annotations),
		Claim:                   claim,
		// A SandboxClaim is handled by agent-sandbox-controller alone, so it owns the
		// operation metrics of every instance claimed here.
		ControlPlaneSource: agentsv1alpha1.SandboxSourceK8s,
		// Set here because this control bypasses Infrastructure.ClaimSandbox
		// (see the runtimeTLSBundle field doc).
		RuntimeTLSBundle: c.runtimeTLSBundle,
	}

	if claim.Spec.InplaceUpdate != nil {
		opts.InplaceUpdate = &claimengine.InplaceUpdateOptions{
			Image: claim.Spec.InplaceUpdate.Image,
		}
		if res := claim.Spec.InplaceUpdate.Resources; res != nil && (len(res.Requests) > 0 || len(res.Limits) > 0) {
			opts.InplaceUpdate.Resources = &claimengine.InplaceUpdateResourcesOptions{
				Requests: res.Requests,
				Limits:   res.Limits,
			}
		}
	}

	if claim.Spec.WaitReadyTimeout != nil {
		opts.WaitReadyTimeout = claim.Spec.WaitReadyTimeout.Duration
	}

	if err := c.applyInitRuntimeOptions(ctx, &opts, claim, sandboxSet); err != nil {
		return opts, err
	}
	if len(claim.Spec.DynamicVolumesMount) > 0 {
		var err error
		opts.CSIMount, storageAuthKey, storageAuthValue, err = c.buildCSIMountOptions(ctx, claim.Spec.DynamicVolumesMount)
		if err != nil {
			return opts, err
		}
	}

	if len(claim.Spec.Runtimes) > 0 {
		opts.RuntimeConfig = claim.Spec.Runtimes
	}

	return claimengine.ValidateAndInitClaimOptions(opts)
}

// applyClaimMetadata propagates the claim's annotations, labels, and timeouts
// onto a claimed sandbox handle. storageAuthKey/Value are read through pointers
// at modifier time: the BuildStorageAuthAnnotation hook populates them after
// the options (and this closure) are constructed.
func applyClaimMetadata(sbx claimengine.Handle, claim *agentsv1alpha1.SandboxClaim, storageAuthKey, storageAuthValue *string) error {
	// propagate annotations to sandbox
	if len(claim.Spec.Annotations) > 0 {
		annotations := sbx.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		for k, v := range claim.Spec.Annotations {
			annotations[k] = v
		}
		sbx.SetAnnotations(annotations)
	}

	// inject storage-auth annotation for agent-identity storage mounts
	if *storageAuthKey != "" && *storageAuthValue != "" {
		annotations := sbx.GetAnnotations()
		if annotations == nil {
			annotations = make(map[string]string)
		}
		annotations[*storageAuthKey] = *storageAuthValue
		sbx.SetAnnotations(annotations)
	}

	// propagate labels to sandbox
	labels := sbx.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[agentsv1alpha1.LabelSandboxClaimName] = claim.Name

	for k, v := range claim.Spec.Labels {
		labels[k] = v
	}
	sbx.SetLabels(labels)

	// propagate labels to podtemplate
	labels = sbx.GetPodLabels()
	if labels == nil {
		labels = make(map[string]string)
	}

	for k, v := range claim.Spec.Labels {
		labels[k] = v
	}
	sbx.SetPodLabels(labels)

	// Only propagate non-reserved user annotations to the Pod template.
	claimengine.MergePodAnnotations(sbx, annotationutils.FilterBlackListed(claim.Spec.Annotations))

	if claim.Spec.PauseTime != nil || claim.Spec.ShutdownTime != nil {
		to := timeout.Options{}
		if claim.Spec.PauseTime != nil {
			to.PauseTime = claim.Spec.PauseTime.Time
		}
		if claim.Spec.ShutdownTime != nil {
			to.ShutdownTime = claim.Spec.ShutdownTime.Time
		}
		sbx.SetTimeout(to)
	}
	return nil
}

// applyInitRuntimeOptions keeps Deferred startup data even when /init is skipped.
func (c *commonControl) applyInitRuntimeOptions(ctx context.Context, opts *claimengine.Options, claim *agentsv1alpha1.SandboxClaim, sandboxSet *agentsv1alpha1.SandboxSet) error {
	deferred := sandboxSet.Spec.StartupMode == agentsv1alpha1.StartupModeDeferred
	shouldInit := false
	if !claim.Spec.SkipInitRuntime {
		var err error
		shouldInit, err = c.hasClaimAgentRuntime(ctx, claim, sandboxSet)
		if err != nil {
			return err
		}
	}
	if deferred || shouldInit {
		opts.InitRuntime = &runtimeconfig.InitRuntimeOptions{
			EnvVars:     claim.Spec.EnvVars,
			Command:     claim.Spec.Command,
			AccessToken: opts.AccessToken,
			SkipInit:    !shouldInit,
		}
	}
	return nil
}

func (c *commonControl) hasClaimAgentRuntime(ctx context.Context, claim *agentsv1alpha1.SandboxClaim, sandboxSet *agentsv1alpha1.SandboxSet) (bool, error) {
	logger := logf.FromContext(ctx).WithValues("SandboxClaim", klog.KObj(claim))
	hasAgentRuntime := false
	// Check condition A: Runtimes field contains agent-runtime
	for _, rt := range sandboxSet.Spec.Runtimes {
		if rt.Name == agentsv1alpha1.RuntimeConfigForInjectAgentRuntime {
			hasAgentRuntime = true
			break
		}
	}
	// Check condition B: an agent runtime init container in the template. Older
	// templates name it "runtime", while the injected runtime sidecar is named
	// "agent-runtime".
	if !hasAgentRuntime {
		podTemplateSpec, err := c.resolveTemplate(ctx, sandboxSet)
		if err != nil {
			if sandboxSet.Spec.TemplateRef != nil {
				logger.Error(err, "failed to get sandbox template for checking agent runtime", "template", sandboxSet.Spec.TemplateRef.Name)
			} else {
				logger.Error(err, "failed to get sandbox template for checking agent runtime")
			}
			return false, err
		}

		if podTemplateSpec != nil {
			for _, container := range podTemplateSpec.Spec.InitContainers {
				if container.Name == common.RuntimeInitContainerName || container.Name == sidecarutils.ContainerNameRuntimeAgent {
					hasAgentRuntime = true
					break
				}
			}
		}
	}

	if !hasAgentRuntime {
		logger.Error(fmt.Errorf("agent-runtime not configured in SandboxSet"), "SkipInitRuntime is false but no agent-runtime found, skip InitRuntime")
	}
	return hasAgentRuntime, nil
}

// buildCSIMountOptions generates CSI mount options and storage-auth annotation
// metadata from the given mount configurations.
func (c *commonControl) buildCSIMountOptions(ctx context.Context, mounts []agentsv1alpha1.CSIMountConfig) (*runtimeconfig.CSIMountOptions, string, string, error) {
	logger := logf.FromContext(ctx)
	csiMountOptions := make([]runtimeconfig.MountConfig, 0, len(mounts))
	csiClient := csiutils.NewCSIMountHandler(c.cache.GetClient(), c.cache.GetAPIReader(), c.storageRegistry, utils.DefaultSandboxDeployNamespace)
	for _, mountConfig := range mounts {
		driverName, publishRequest, genErr := csiClient.GenerateNodePublishVolumeRequest(ctx, mountConfig)
		if genErr != nil {
			errMsg := "failed to generate csi mount options config for sandbox"
			// Attributes are arbitrary provider input and must not be logged. The PV
			// and target path are sufficient to identify the failed mount.
			logger.Error(genErr, errMsg, "pvName", mountConfig.PvName, "mountPath", mountConfig.MountPath)
			return nil, "", "", fmt.Errorf("%s, err: %v", errMsg, genErr)
		}
		csiMountOptions = append(csiMountOptions, runtimeconfig.MountConfig{
			Driver:         driverName,
			PublishRequest: publishRequest,
		})
	}

	opts := &runtimeconfig.CSIMountOptions{
		MountOptionList: csiMountOptions,
	}

	// json marshal csi mount config to raw string
	csiMountOptionsRaw, err := json.Marshal(mounts)
	if err != nil {
		logger.Error(err, "failed to marshal csi mount config")
		return nil, "", "", fmt.Errorf("failed to marshal csi mount config, err: %v", err)
	}
	opts.MountOptionListRaw = string(csiMountOptionsRaw)

	// Build storage-auth annotation via hook when enterprise agent-identity
	// storage authentication is enabled.
	var storageAuthKey, storageAuthValue string
	if csiutils.BuildStorageAuthAnnotation != nil {
		storageAuthKey, storageAuthValue, err = csiutils.BuildStorageAuthAnnotation(ctx, c.cache.GetClient(), mounts)
		if err != nil {
			logger.Error(err, "failed to build storage auth annotation")
			return nil, "", "", fmt.Errorf("failed to build storage auth annotation: %v", err)
		}
	}

	return opts, storageAuthKey, storageAuthValue, nil
}

// resumeDeferredClaims reports whether ownership must settle before any new pick.
func (c *commonControl) resumeDeferredClaims(ctx context.Context, claim *agentsv1alpha1.SandboxClaim) (bool, error) {
	boxes, err := c.cache.ListSandboxes(ctx, cache.ListSandboxesOptions{User: string(claim.UID), Namespace: claim.Namespace})
	if err != nil {
		return false, err
	}
	waitForCount := false
	for _, box := range boxes {
		state, _ := utils.GetSandboxState(box)
		if box.Spec.StartupMode != agentsv1alpha1.StartupModeDeferred || !box.DeletionTimestamp.IsZero() || state == sandboxstate.Expired {
			continue
		}
		request, err := runtimeclient.GetInitRuntimeRequest(box)
		if err != nil {
			return false, err
		}
		if state == sandboxstate.Dead {
			// A post-publication application failure is not an unallocated slot.
			// A prepared attempt may also have published before its final write.
			if request != nil && (request.StartupHealthPending || (!request.StartupDelivered && request.StartupAttempt != nil && request.StartupAttempt.PodUID != "")) {
				waitForCount = true
			}
			continue
		}
		if request != nil && request.StartupDelivered && !request.StartupHealthPending {
			if state == sandboxstate.Provisioning {
				waitForCount = true
			}
			continue
		}
		opts := claimengine.Options{WaitReadyTimeout: claimengine.DefaultWaitReadyTimeout, RuntimeTLSBundle: c.runtimeTLSBundle}
		if timeout := claim.Spec.WaitReadyTimeout; timeout != nil && timeout.Duration > 0 {
			opts.WaitReadyTimeout = timeout.Duration
		}
		if err := claimengine.ResumeDeferredClaim(ctx, box, opts, c.cache, func(ctx context.Context, current *agentsv1alpha1.Sandbox) (*runtimeconfig.CSIMountOptions, error) {
			return runtimeclient.ResolveCSIMountFromAnnotation(ctx, current, c.Client, c.cache, c.storageRegistry)
		}); err != nil {
			return false, err
		}
		waitForCount = true
	}
	return waitForCount, nil
}

// countClaimedSandboxes counts active sandboxes claimed by this claim.
func (c *commonControl) countClaimedSandboxes(ctx context.Context, claim *agentsv1alpha1.SandboxClaim) (int32, error) {
	return c.cache.CountActiveSandboxes(ctx, cache.ListSandboxesOptions{
		User:      string(claim.UID),
		Namespace: claim.Namespace,
	})
}
