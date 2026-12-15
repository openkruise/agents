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

package claim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/autopause"
	infracache "github.com/openkruise/agents/pkg/cache"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/externalhook"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/lifecycle/pool"
	"github.com/openkruise/agents/pkg/sandboxmetrics"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
	"github.com/openkruise/agents/pkg/utils/logs"
	"github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
	timeoututils "github.com/openkruise/agents/pkg/utils/timeout"
)

// EnforceCSIMountLimit rejects a mount set larger than CSIMountCountLimit.
// A nil mount (no CSI mounts requested) always passes. It is exported so the
// sandbox-manager clone path shares one limit definition with the engine.
func EnforceCSIMountLimit(mount *runtimeconfig.CSIMountOptions) error {
	if mount != nil && len(mount.MountOptionList) > CSIMountCountLimit {
		return NewError(CodeBadRequest,
			"at most %d CSI mounts are allowed, got %d", CSIMountCountLimit, len(mount.MountOptionList))
	}
	return nil
}

// ValidateAndInitClaimOptions validates a claim request and fills in backend
// defaults. It must be called before TryClaimSandbox.
func ValidateAndInitClaimOptions(opts Options) (Options, error) {
	if opts.User == "" {
		return Options{}, fmt.Errorf("user is required")
	}
	// Owner is also synced to a pod label (AnnotationOwner key). Annotation
	// values are unrestricted but label values are not, so reject early.
	if errs := content.IsLabelValue(opts.User); len(errs) > 0 {
		return Options{}, fmt.Errorf("invalid owner %q for pod label %s: %s", opts.User, v1alpha1.AnnotationOwner, strings.Join(errs, "; "))
	}
	if opts.Template == "" {
		return Options{}, fmt.Errorf("template is required")
	}
	if opts.InitRuntime != nil && opts.AccessToken != opts.InitRuntime.AccessToken {
		return Options{}, NewError(CodeBadRequest,
			"claim access token must match runtime initialization access token")
	}
	if opts.CSIMount != nil {
		// for csi mount, init runtime is required
		if opts.InitRuntime == nil || opts.InitRuntime.SkipInit {
			return Options{}, fmt.Errorf("init runtime is required when csi mount is specified")
		}
		if err := EnforceCSIMountLimit(opts.CSIMount); err != nil {
			return Options{}, err
		}
	}
	if opts.InplaceUpdate != nil && opts.InplaceUpdate.Image == "" && opts.InplaceUpdate.Resources == nil {
		return Options{}, fmt.Errorf("inplace update requires at least one of image or resources to be set")
	}
	if err := validateInplaceUpdateResources(opts.InplaceUpdate); err != nil {
		return Options{}, err
	}
	if opts.CandidateCounts <= 0 {
		opts.CandidateCounts = DefaultPoolingCandidateCounts
	}
	if opts.ClaimTimeout <= 0 {
		opts.ClaimTimeout = DefaultClaimTimeout
	}
	if opts.WaitReadyTimeout <= 0 {
		opts.WaitReadyTimeout = DefaultWaitReadyTimeout
	}
	if opts.ReserveFailedSandboxFor == nil {
		opts.ReserveFailedSandboxFor = ptr.To(DefaultReserveFailedSandboxFor)
	}
	return opts, nil
}

// validateInplaceUpdateResources validates in-place update resource targets
// through the shared ValidateResizeResources.
func validateInplaceUpdateResources(inplace *InplaceUpdateOptions) error {
	if inplace == nil || inplace.Resources == nil {
		return nil
	}
	return ValidateResizeResources(inplace.Resources.Requests, inplace.Resources.Limits)
}

// ValidateResizeResources validates in-place resize targets shared by the E2B
// create path and the SandboxClaim controller. Unsupported resource names are
// rejected, values must be positive, and requests must not exceed limits.
// Validation runs in a fixed order so error messages are deterministic
// regardless of map iteration order. All returned errors are classified as
// CodeBadRequest so callers map them to HTTP 400.
func ValidateResizeResources(requests, limits corev1.ResourceList) error {
	if len(requests) == 0 && len(limits) == 0 {
		return NewError(CodeBadRequest, "resources must specify at least one of requests or limits")
	}
	unknown := unsupportedResourceNames(requests, limits)
	if len(unknown) > 0 {
		names := make([]string, 0, len(unknown))
		for _, name := range unknown {
			names = append(names, string(name))
		}
		return NewError(CodeBadRequest,
			"resources %s are not supported for in-place resize", strings.Join(names, ", "))
	}
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		if quantity, ok := requests[name]; ok {
			if quantity.IsZero() || quantity.Cmp(resource.Quantity{}) < 0 {
				return NewError(CodeBadRequest, "target %s must be a positive value", name)
			}
		}
		if quantity, ok := limits[name]; ok {
			if quantity.IsZero() || quantity.Cmp(resource.Quantity{}) < 0 {
				return NewError(CodeBadRequest, "target %s must be a positive value", name)
			}
		}
		req, hasReq := requests[name]
		lim, hasLim := limits[name]
		if hasReq && hasLim && req.Cmp(lim) > 0 {
			return NewError(CodeBadRequest, "target %s request %s must not exceed limit %s", name, req.String(), lim.String())
		}
	}
	return nil
}

// unsupportedResourceNames returns the sorted resource names present in the
// given lists that are not allowed for in-place resize, so all invalid keys
// can be reported deterministically.
func unsupportedResourceNames(requests, limits corev1.ResourceList) []corev1.ResourceName {
	seen := make(map[corev1.ResourceName]struct{}, len(requests)+len(limits))
	for name := range requests {
		if !supportedResizeResources[name] {
			seen[name] = struct{}{}
		}
	}
	for name := range limits {
		if !supportedResizeResources[name] {
			seen[name] = struct{}{}
		}
	}
	names := make([]corev1.ResourceName, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return names[i] < names[j] })
	return names
}

func ReleaseAdmission(ctx context.Context, admission *SandboxAdmission, lockString string) {
	if admission == nil || admission.Acquire == nil || admission.Release == nil || lockString == "" {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), quotaReleaseTimeout)
	defer cancel()
	if err := admission.Release(releaseCtx, lockString); err != nil {
		klog.FromContext(releaseCtx).Error(err, "failed to release sandbox admission", "lockString", lockString)
	}
}

// TryClaimSandbox attempts to claim a sandbox based on the provided Options.
// The returned sandbox is valid only when nil error is returned. Once a non-nil
// sandbox is returned, the sandbox object should not be used anymore and needs
// appropriate handling.
//
// ValidateAndInitClaimOptions must be called before this function.
func TryClaimSandbox(ctx context.Context, opts Options, pickCache *sync.Map, cache infracache.Provider,
	claimLockChannel chan struct{}, createLimiter *rate.Limiter) (claimed *Sandbox, metrics Metrics, err error) {
	attemptStart := time.Now()
	ctx = logs.Extend(ctx, "tryClaimId", uuid.NewString()[:8])
	// Trace the whole claim attempt as a child span. Use a deferred closure
	// (instead of defer span.End()) so the total claim duration and the final
	// error, which are only known at return time, can be attached before ending.
	ctx, span := tracing.StartManagerSpan(ctx, tracing.SpanInfraClaimSandbox)
	defer func() {
		span.SetAttributes(attribute.Float64(tracing.AttrClaimDuration, metrics.Total.Seconds()))
		tracing.EndSpan(ctx, span, err)
	}()
	log := klog.FromContext(ctx)

	select {
	case <-ctx.Done():
		err = fmt.Errorf("context canceled while retrying: %v", ctx.Err())
		log.Error(ctx.Err(), "context canceled while retrying")
		return
	default:
	}

	var freeWorkerOnce func()
	freeWorkerOnce, metrics.Wait, err = acquireClaimWorker(ctx, claimLockChannel)
	if err != nil {
		return
	}

	var pickedSandboxKey string
	var lockString string
	startupPublished := false
	defer func() {
		freeWorkerOnce()
		// Never clean up a Sandbox once Deferred startup was published or may have been published.
		if !startupPublished && !errors.Is(err, runtime.ErrStartupPublicationUncertain) {
			err = ClearFailedSandbox(ctx, claimed, err, opts.ReserveFailedSandboxFor, opts.Admission, lockString)
		}
		if err != nil {
			key := pickedSandboxKey
			if claimed == nil {
				key = "" // no sandbox locked
			}
			metrics.RecordPickSandboxFailure(key, err)
		}
		metrics.LastError = err
		log.Info("try claim sandbox result", "metrics", metrics.String())
	}()
	// Step 1: Pick an available sandbox
	var sbx *Sandbox
	var lockType LockType
	pickStart := time.Now()
	sbx, lockType, err = pickAnAvailableSandbox(ctx, opts, pickCache, cache)
	if err != nil {
		log.Error(err, "failed to select available sandbox")
		return
	}
	if sbx != nil && sbx.Sandbox != nil {
		pickedSandboxKey = DefaultGetPickFailureKey(sbx.Sandbox)
	}
	// Clean up pickCache based on lockType:
	// - LockTypeUpdate/LockTypeSpeculate: delete from pickCache (picked from pool)
	// - LockTypeCreate: no deletion needed (newly created, not in pickCache)
	defer func() {
		if sbx != nil && sbx.Sandbox != nil && (lockType == LockTypeUpdate || lockType == LockTypeSpeculate) {
			pickCache.Delete(getPickKey(sbx.Sandbox))
		}
	}()
	log.Info("sandbox picked", "sandbox", klog.KObj(sbx.Sandbox), "lockType", lockType)

	// External webhook feasibility: an armed sandbox needs a registered
	// approver and valid parameters. Gate enforcement follows the candidate's
	// own metadata (plus claim overrides), matching the SandboxSet revision
	// rollout semantics; check before modifying or locking so a permanent
	// configuration error never burns pool instances.
	if sbx != nil && sbx.Sandbox != nil {
		annotations, labels := mergedExternalWebhookMetadata(sbx.Sandbox, opts.Claim)
		if externalhook.Enabled(annotations, labels) {
			if !externalhook.HasApprover() {
				err = fmt.Errorf("%w: sandbox %s/%s arms the external webhook", externalhook.ErrMisconfigured, sbx.Namespace, sbx.Name)
				log.Error(err, "external webhook cannot run for picked sandbox")
				return
			}
			if metaErr := externalhook.ValidateMetadata(annotations, labels); metaErr != nil {
				err = fmt.Errorf("%w: sandbox %s/%s has invalid external webhook metadata: %v", externalhook.ErrInvalidMetadata, sbx.Namespace, sbx.Name, metaErr)
				log.Error(err, "external webhook cannot run for picked sandbox")
				return
			}
		}
	}

	if lockType == LockTypeCreate && createLimiter != nil {
		if !createLimiter.Allow() {
			err = NoAvailableError(opts.Template, "sandbox creation is not allowed by rate limiter")
			return
		}
	}

	// Step 2: Modify and lock sandbox. All modifications to be applied to the Sandbox should be performed here.
	if err = modifyPickedSandbox(sbx, lockType, opts); err != nil {
		log.Error(err, "failed to modify picked sandbox")
		err = fmt.Errorf("failed to modify picked sandbox: %w", err)
		return
	}

	claimMethod := sbx.Labels[v1alpha1.LabelSandboxClaimMethod]
	lockString = utils.NewLockString()
	if err = lockPickedSandbox(ctx, sbx, lockType, opts, lockString, cache); err != nil {
		return
	}
	// The picked sandbox key may be changed after lock, for example, when lockType is LockTypeCreate
	if sbx != nil && sbx.Sandbox != nil {
		pickedSandboxKey = DefaultGetPickFailureKey(sbx.Sandbox)
	}
	metrics.LockType = lockType
	metrics.PickAndLock = time.Since(pickStart)
	metrics.Total += metrics.PickAndLock
	expectations.ResourceVersionExpectationExpect(sbx)
	log = log.WithValues("sandbox", klog.KObj(sbx.Sandbox))
	log.Info("sandbox locked", "cost", metrics.PickAndLock, "type", metrics.LockType)
	claimed = sbx
	boundUID, boundNamespace := string(sbx.UID), sbx.Namespace
	// Deferred calls run in reverse order, so this result is accumulated before the
	// failure cleanup drops the sandbox.
	defer func() {
		result := sandboxmetrics.ClaimResultSuccess
		if err != nil {
			result = sandboxmetrics.ClaimResultFailure
		}
		metrics.ClaimResults = append(metrics.ClaimResults, sandboxmetrics.SandboxClaimResult{
			UID: boundUID, Namespace: boundNamespace,
			Method: claimMethod, Result: result,
			Duration: time.Since(attemptStart),
		})
	}()
	freeWorkerOnce() // free worker early

	// Step 3: Built-in post processes. Return the locked sandbox for cleanup
	// unless Deferred startup has already been published successfully.
	startupPublished, err = runClaimPostProcesses(ctx, sbx, lockType, opts, cache, &metrics)
	return
}

func acquireClaimWorker(ctx context.Context, claimLockChannel chan struct{}) (func(), time.Duration, error) {
	log := klog.FromContext(ctx)
	log.Info("waiting for a free claim worker")
	startWaiting := time.Now()
	freeWorkerOnce := sync.OnceFunc(func() {
		<-claimLockChannel // free the worker
	})
	select {
	case <-ctx.Done():
		err := fmt.Errorf("context canceled before getting a free claim worker: %v", ctx.Err())
		log.Error(ctx.Err(), "failed to get a free claim worker")
		return func() {}, 0, err
	case claimLockChannel <- struct{}{}:
		wait := time.Since(startWaiting)
		log.Info("got a free claim worker", "cost", wait)
		return freeWorkerOnce, wait, nil
	}
}

func lockPickedSandbox(ctx context.Context, sbx *Sandbox, lockType LockType, opts Options, lockString string,
	cache infracache.Provider) error {
	log := klog.FromContext(ctx)
	if admission := opts.Admission; admission != nil && admission.Acquire != nil {
		if err := admission.Acquire(ctx, lockString, sbx.GetResource()); err != nil {
			log.Error(err, "failed to acquire sandbox admission", "lockString", lockString)
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		ReleaseAdmission(ctx, opts.Admission, lockString)
		return err
	}

	err := performLockSandbox(ctx, sbx, lockType, opts, lockString, cache)
	if err == nil {
		return nil
	}
	log.Error(err, "failed to lock sandbox")
	if IsSandboxWriteRejected(err) {
		ReleaseAdmission(ctx, opts.Admission, lockString)
	}
	conflict := apierrors.IsConflict(err)
	if conflict {
		expectations.ResourceVersionExpectationExpect(&metav1.ObjectMeta{
			UID:             sbx.GetUID(),
			ResourceVersion: expectations.GetNewerResourceVersion(sbx),
		})
	}
	if lockType == LockTypeCreate {
		return ClassifyCreateError(err, "failed to lock sandbox via create")
	}
	if conflict {
		return RetriableError{
			Message:          fmt.Sprintf("failed to lock sandbox: %s", err),
			cause:            err,
			WarmPoolConflict: lockType == LockTypeUpdate,
		}
	}
	// Non-conflict update errors: keep raw (already stops retry loop)
	return err
}

// mergedExternalWebhookMetadata returns the metadata that modifyPickedSandbox
// will leave on the claimed sandbox: candidate metadata with claim overrides.
func mergedExternalWebhookMetadata(sbx *v1alpha1.Sandbox, claim *v1alpha1.SandboxClaim) (map[string]string, map[string]string) {
	if sbx == nil {
		return nil, nil
	}
	if claim == nil || (len(claim.Spec.Annotations) == 0 && len(claim.Spec.Labels) == 0) {
		return sbx.Annotations, sbx.Labels
	}
	annotations := sbx.Annotations
	if len(sbx.Annotations) > 0 || len(claim.Spec.Annotations) > 0 {
		annotations = make(map[string]string, len(sbx.Annotations)+len(claim.Spec.Annotations))
		for k, v := range sbx.Annotations {
			annotations[k] = v
		}
		for k, v := range claim.Spec.Annotations {
			annotations[k] = v
		}
	}
	labels := sbx.Labels
	if len(sbx.Labels) > 0 || len(claim.Spec.Labels) > 0 {
		labels = make(map[string]string, len(sbx.Labels)+len(claim.Spec.Labels))
		for k, v := range sbx.Labels {
			labels[k] = v
		}
		for k, v := range claim.Spec.Labels {
			labels[k] = v
		}
	}
	return annotations, labels
}

func RunClaimPostProcesses(ctx context.Context, sbx *Sandbox, lockType LockType, opts Options,
	cache infracache.Provider, metrics *Metrics) error {
	_, err := runClaimPostProcesses(ctx, sbx, lockType, opts, cache, metrics)
	return err
}

func runClaimPostProcesses(ctx context.Context, sbx *Sandbox, lockType LockType, opts Options,
	cache infracache.Provider, metrics *Metrics) (bool, error) {
	log := klog.FromContext(ctx)

	if lockType == LockTypeCreate || lockType == LockTypeSpeculate || opts.InplaceUpdate != nil {
		log.Info("should wait for sandbox ready", "inplaceUpdate", opts.InplaceUpdate != nil)
		var err error
		var creation *SandboxCreationResult
		metrics.WaitReady, creation, err = WaitForSandboxReady(ctx, sbx, opts.WaitReadyTimeout, cache, lockType == LockTypeCreate)
		if creation != nil {
			metrics.CreationResults = append(metrics.CreationResults, *creation)
		}
		metrics.Total += metrics.WaitReady
		if err != nil {
			log.Error(err, "failed to wait for sandbox ready", "cost", metrics.WaitReady)
			if wait.Interrupted(err) {
				return false, err
			}
			return false, RetriableError{Message: fmt.Sprintf("failed to wait for sandbox ready: %s", err), cause: err}
		}
		log.Info("sandbox is ready", "cost", metrics.WaitReady)
	}

	// External webhook gate: an armed sandbox waits for the registered
	// approver's synchronous approval before runtime initialization receives
	// access tokens and before tokens are delivered / CSI volumes mount.
	// Misconfiguration and explicit rejection are terminal; transient approval
	// failures are retriable.
	if err := externalhook.WaitForApproval(ctx, sbx.Sandbox); err != nil {
		if errors.Is(err, externalhook.ErrMisconfigured) || errors.Is(err, externalhook.ErrRejected) {
			return fmt.Errorf("external webhook cannot run: %w", err)
		}
		log.Error(err, "external webhook did not approve, claim blocked")
		return RetriableError{Message: fmt.Sprintf("external webhook failed: %s", err)}
	}

	// Resolve the per-sandbox runtime transport once for both runtime calls
	// below (init handshake and CSI mounts). This MUST run after the wait-ready
	// gate so the sandbox already advertises the capabilities of the pod that
	// actually runs it: the controller stamps AnnotationRuntimeTLSPort before
	// creating the pod and WaitForSandboxReady refreshes this object, so
	// resolving any earlier reads a pre-stamp snapshot and silently selects
	// plaintext for a TLS-only runtime. A resolution failure means the sandbox
	// declares the TLS capability while this manager cannot honor it, which is a
	// configuration error: return it as non-retriable rather than silently
	// downgrading to plaintext.
	rtOpts, err := runtime.TransportOptionsFor(sbx.Sandbox, opts.RuntimeTLSBundle)
	if err != nil {
		log.Error(err, "failed to resolve runtime transport")
		return false, err
	}

	if opts.InitRuntime != nil && !opts.InitRuntime.SkipInit {
		log.Info("starting to init runtime", "reInit", opts.InitRuntime.ReInit, "skipRefresh", opts.InitRuntime.SkipRefresh,
			"envCount", len(opts.InitRuntime.EnvVars), "commandArgCount", len(opts.InitRuntime.Command))
		var err error
		metrics.InitRuntime, err = runtime.InitRuntime(ctx, sbx.Sandbox, *opts.InitRuntime, sbx.RefreshFunc(), rtOpts...)
		if err != nil {
			log.Error(err, "failed to init runtime")
			return false, RetriableError{Message: fmt.Sprintf("failed to init runtime: %s", err)}
		}
		metrics.Total += metrics.InitRuntime
		log.Info("runtime inited", "cost", metrics.InitRuntime)
	}

	// TODO: these post-process steps (security token, access token, CSI mount)
	// currently run sequentially. Independent steps could be executed in
	// parallel to reduce the overall claim latency; revisit once the ordering
	// constraints between them are formalized.
	//
	// Issue and propagate the identity-provider security token before performing
	// CSI mounts. This ordering ensures the runtime sidecar (initialized above)
	// receives the token first, and any downstream storage authentication
	// decisions made by the provider can rely on the sandbox annotations already
	// injected by modifyPickedSandbox.
	if identity.IsIDTokenRequested(sbx.Sandbox) {
		var err error
		// rtOpts rides along so the credential is delivered over the same transport
		// the /init handshake and the CSI mounts use.
		metrics.SecurityToken, err = identity.ProcessSandboxToken(ctx, cache.GetClient(), sbx.Sandbox, rtOpts...)
		if err != nil {
			return false, RetriableError{Message: fmt.Sprintf("failed to process security token: %s", err)}
		}
		metrics.Total += metrics.SecurityToken
	}

	// Mint the sandbox access token when the sandbox opts in. The token is kept
	// in memory on the claimed sandbox (never persisted to the CR) so the API
	// layer can return it to the client. Failure is retriable and blocks the
	// claim, mirroring the security-token step above: a sandbox the client cannot
	// reach through the gateway should not be returned as successfully claimed.
	if identity.IsAccessTokenRequested(sbx.Sandbox) {
		start := time.Now()
		accessResp, err := identity.IssueSandboxAccessToken(ctx, sbx.Sandbox, identity.TokenOptions{
			RequestedValidity: opts.TrafficAccessTokenValidity,
		})
		metrics.TrafficToken = time.Since(start)
		if err != nil {
			return false, RetriableError{Message: err.Error()}
		}
		if accessResp != nil {
			sbx.trafficToken = accessResp
		}
		metrics.Total += metrics.TrafficToken
	}

	if opts.CSIMount != nil {
		log.Info("starting to perform csi mount")
		var err error
		metrics.CSIMount, err = TraceCSIMounts(ctx, sbx.Sandbox, *opts.CSIMount, rtOpts...)
		if err != nil {
			log.Error(err, "failed to perform csi mount")
			return false, fmt.Errorf("failed to perform csi mount: %s", err)
		}
		metrics.Total += metrics.CSIMount
		log.Info("csi mount completed", "cost", metrics.CSIMount)
	}

	if sbx.Spec.StartupMode == v1alpha1.StartupModeDeferred {
		published, err := runtime.DeliverStartupData(ctx, sbx.Sandbox, cache.GetClient(), rtOpts...)
		if err != nil && !published && !errors.Is(err, runtime.ErrStartupPublicationUncertain) && !wait.Interrupted(err) {
			err = RetriableError{Message: fmt.Sprintf("failed to deliver startup data: %v", err), cause: err}
		}
		return published, err
	}
	return false, nil
}

// ResumeDeferredClaim completes the recorded post-processing of a claimed
// Deferred sandbox without picking or locking another instance.
func ResumeDeferredClaim(ctx context.Context, box *v1alpha1.Sandbox, opts Options, cache infracache.Provider) error {
	if box.Spec.StartupMode != v1alpha1.StartupModeDeferred {
		return nil
	}
	request, err := runtime.GetInitRuntimeRequest(box)
	if err != nil {
		return err
	}
	if request == nil {
		return fmt.Errorf("claimed Deferred sandbox has no recorded startup data")
	}
	if request.StartupDelivered {
		return nil
	}
	opts.InitRuntime = request
	opts.InplaceUpdate = nil
	sbx := NewSandbox(box.DeepCopy(), cache)
	_, err = runClaimPostProcesses(ctx, sbx, LockTypeSpeculate, opts, cache, &Metrics{})
	return err
}

// ClearFailedSandbox cleans up (or reserves) a failed sandbox according to
// reserveFor. A nil reserveFor falls back to DefaultReserveFailedSandboxFor.
// It is exported so the sandbox-manager clone path reuses the same cleanup and
// admission-release semantics as the claim engine.
func ClearFailedSandbox(ctx context.Context, sbx *Sandbox, err error, reserveFor *time.Duration, admission *SandboxAdmission, lockString string) error {
	if err == nil || sbx == nil {
		return err
	}
	effective := ptr.Deref(reserveFor, DefaultReserveFailedSandboxFor)
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultCleanupTimeout)
	defer cancel()
	log := klog.FromContext(cleanupCtx).WithValues("sandbox", klog.KObj(sbx))

	if effective != 0 {
		// Keep any existing ShutdownTime as the original upper bound for indefinite retention.
		var deadlines timeoututils.Options
		if effective > 0 {
			deadlines.ShutdownTime = time.Now().Add(effective)
		}
		log.Info("reserving failed sandbox", "reason", err, "duration", effective)
		updateErr := reserveFailedSandbox(cleanupCtx, sbx, deadlines)
		if updateErr == nil {
			return err
		}
		log.Error(updateErr, "failed to reserve failed sandbox, deleting it instead")
	}

	log.Info("the failed sandbox will be deleted", "reason", err)
	if deleteFailedSandbox(cleanupCtx, sbx, log) {
		ReleaseAdmission(ctx, admission, lockString)
	} else if errors.As(err, &RetriableError{}) {
		// A retry would use a fresh lock while the original sandbox may still
		// hold its reservation. Keep that reservation and stop this request.
		return NewError(CodeInternal, "%v (failed sandbox cleanup unconfirmed)", err)
	}
	return err
}

func reserveFailedSandbox(ctx context.Context, sbx *Sandbox, opts timeoututils.Options) error {
	_, err := sbx.RetryUpdate(ctx, func(s *v1alpha1.Sandbox) (bool, error) {
		labels := s.GetLabels()
		if labels == nil {
			labels = make(map[string]string, 1)
		}
		changed := labels[v1alpha1.LabelSandboxReservedFailed] != v1alpha1.True
		labels[v1alpha1.LabelSandboxReservedFailed] = v1alpha1.True
		s.SetLabels(labels)

		if !opts.ShutdownTime.IsZero() && !timeoututils.Equal(timeoututils.GetTimeoutFromSandbox(s), opts) {
			ApplyTimeout(s, opts)
			changed = true
		}
		return changed, nil
	})
	return err
}

func deleteFailedSandbox(ctx context.Context, sbx *Sandbox, log klog.Logger) bool {
	if killErr := sbx.Kill(ctx); killErr != nil {
		if apierrors.IsNotFound(killErr) {
			log.Info("sandbox already deleted")
			return true
		}
		log.Error(killErr, "failed to delete failed sandbox")
		return false
	}
	log.Info("sandbox deleted")
	return true
}

func getPickKey(sbx *v1alpha1.Sandbox) string {
	return client.ObjectKeyFromObject(sbx).String()
}

// DefaultGetPickFailureKey resolves the failure-attribution key for a picked
// sandbox. Tests override it.
var DefaultGetPickFailureKey = getPickFailureKey

func getPickFailureKey(sbx *v1alpha1.Sandbox) string {
	if sbx.GetName() == "" {
		return ""
	}
	return getPickKey(sbx)
}

func pickAnAvailableSandbox(ctx context.Context, opts Options, pickCache *sync.Map, cache infracache.Provider) (*Sandbox, LockType, error) {
	template := opts.Template
	ctx = logs.Extend(ctx, "action", "pickAnAvailableSandbox")
	log := klog.FromContext(ctx).WithValues("template", template).V(logs.DebugLogLevel)
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if opts.PrepareNewSandbox != nil {
		sbx, err := opts.PrepareNewSandbox(ctx)
		if err != nil {
			return nil, "", err
		}
		return sbx, LockTypeCreate, nil
	}
	objects, err := cache.ListSandboxesInPool(ctx, infracache.ListSandboxesInPoolOptions{Namespace: opts.Namespace, Pool: template})
	if err != nil {
		return nil, "", err
	}
	if len(objects) == 0 {
		if opts.CreateOnNoStock {
			log.Info("will create a new sandbox", "reason", "NoStock")
			return newSandboxFromSandboxSet(ctx, opts, cache)
		}
		return nil, "", NoAvailableError(template, "no stock")
	}

	// Revision only affects ordering, so don't wait for it on the claim path.
	var updateRevision string
	if sbs, sErr := cache.PickSandboxSet(ctx, infracache.PickSandboxSetOptions{Namespace: opts.Namespace, Name: template, NoWait: true}); sErr == nil && sbs != nil {
		updateRevision = sbs.Status.UpdateRevision
	}

	// The claim-required probes derive from the claim's auto-pause policy minus
	// the probes the claim itself carries: candidates do not need to pre-declare
	// those, they are merged onto the picked sandbox at claim time.
	requiredProbeNames := autopause.RequiredProbeNames(opts.AutoPausePolicy, opts.Probes)
	sel, err := collectCandidates(ctx, opts, objects, requiredProbeNames, cache, log)
	if err != nil {
		return nil, "", err
	}
	log.Info("candidates collected", "available", len(sel.available), "speculating", len(sel.speculating))

	// Try updated candidates first to reduce conflicts with SandboxSet rolling
	// update which targets old-version sandboxes.
	updatedCandidates, oldCandidates := splitCandidatesByRevision(sel.available, updateRevision)

	// Step 1: try to pick from updated (newest version) candidates first
	log.Info("picking from available candidates", "updated", len(updatedCandidates), "old", len(oldCandidates))
	sbx, pickErr := pickFromCandidates(ctx, updatedCandidates, pickCache)
	if pickErr != nil && len(oldCandidates) > 0 {
		// fall back to old candidates
		log.Info("falling back to old available candidates")
		sbx, pickErr = pickFromCandidates(ctx, oldCandidates, pickCache)
	}
	if pickErr == nil {
		return NewSandbox(sbx, cache), LockTypeUpdate, nil
	}
	log.Error(pickErr, "failed to pick from available candidates")

	// Step 2: select from speculated candidates
	if opts.SpeculateCreatingDuration > 0 {
		log.Info("picking from speculated candidates")
		sbx, pickErr = pickFromCandidates(ctx, sel.speculating, pickCache)
		if pickErr == nil {
			log.Info("will speculate creating sandbox", "sandbox", klog.KObj(sbx))
			return NewSandbox(sbx, cache), LockTypeSpeculate, nil
		}
	}

	// Step 3: create new sandbox
	if opts.CreateOnNoStock {
		log.Info("will create a new sandbox")
		return newSandboxFromSandboxSet(ctx, opts, cache)
	}
	return nil, "", sel.pickFailureError(log, template, requiredProbeNames, pickErr)
}

// candidateSelection holds the classified pool candidates plus the skip
// diagnostics surfaced when nothing is pickable.
type candidateSelection struct {
	available         []*v1alpha1.Sandbox
	speculating       []*v1alpha1.Sandbox
	resizeSkipReason  error
	probeUpdateSkips  probeUpdateSkipTally
	missingProbeNames map[string]struct{}
}

// collectCandidates classifies pool candidates into available and speculated
// groups. It tracks the resize-incompatible skip reason so it can be surfaced
// when nothing else is available; resize skips never terminate the claim
// because the pool changes over time.
func collectCandidates(ctx context.Context, opts Options, objects []*v1alpha1.Sandbox, requiredProbeNames []string, cache infracache.Provider, log klog.Logger) (candidateSelection, error) {
	cnt := opts.CandidateCounts
	sel := candidateSelection{
		available:         make([]*v1alpha1.Sandbox, 0, cnt),
		speculating:       make([]*v1alpha1.Sandbox, 0, cnt),
		missingProbeNames: make(map[string]struct{}),
	}
	for _, obj := range objects {
		if err := ctx.Err(); err != nil {
			return candidateSelection{}, err
		}
		if len(sel.available) >= cnt {
			if opts.SpeculateCreatingDuration == 0 || len(sel.speculating) >= cnt {
				break
			}
		}
		if !expectations.ResourceVersionExpectationSatisfied(obj) {
			log.Info("skip out-dated sandbox cache", "sandbox", klog.KObj(obj))
			continue
		}
		if checkErr := preCheckCandidate(obj, opts.InplaceUpdate); checkErr != nil {
			log.Error(checkErr, "skip invalid sandbox", "sandbox", klog.KObj(obj), "resourceVersion", obj.GetResourceVersion())
			var resizeIncompatible *candidateResizeIncompatibleError
			if errors.As(checkErr, &resizeIncompatible) {
				sel.resizeSkipReason = checkErr
			}
			continue
		}
		if missing := missingRequiredProbeNames(obj.Spec.Probes, requiredProbeNames); len(missing) > 0 {
			for _, name := range missing {
				sel.missingProbeNames[name] = struct{}{}
			}
			log.Info("skip sandbox without claim-required probes", "sandbox", klog.KObj(obj), "missingProbes", missing)
			continue
		}
		// Old candidates may have more probes than the current SandboxSet.
		// Only merge to count when the combined lengths could exceed the limit.
		if len(obj.Spec.Probes)+len(opts.Probes) > autopause.MaxSandboxProbes && len(autopause.MergeProbes(obj.Spec.Probes, opts.Probes)) > autopause.MaxSandboxProbes {
			log.Info("skip sandbox whose merged probes exceed the limit", "sandbox", klog.KObj(obj))
			continue
		}
		if len(opts.Probes) > 0 {
			if checkErr := checkCandidateProbeUpdates(ctx, obj.Status.NodeName, opts.ProbeUpdatesEnabled, cache.GetClient()); checkErr != nil {
				if err := ctx.Err(); err != nil {
					return candidateSelection{}, err
				}
				if errors.Is(checkErr, context.Canceled) || errors.Is(checkErr, context.DeadlineExceeded) {
					return candidateSelection{}, checkErr
				}
				sel.probeUpdateSkips.add(checkErr)
				log.Info("skip sandbox that cannot update probes", "sandbox", klog.KObj(obj), "reason", checkErr)
				continue
			}
		}
		state, _ := utils.GetSandboxState(obj)
		switch state {
		case sandboxstate.Available:
			if len(sel.available) >= cnt {
				continue
			}
			if obj.Status.PodInfo.PodIP == "" {
				log.Info("skip available sandbox without podIP", "sandbox", klog.KObj(obj))
				continue
			}
			sel.available = append(sel.available, obj)
		case sandboxstate.Creating:
			if opts.SpeculateCreatingDuration == 0 || len(sel.speculating) >= cnt {
				continue
			}
			creationDuration := time.Since(obj.CreationTimestamp.Time)
			if creationDuration >= opts.SpeculateCreatingDuration {
				sel.speculating = append(sel.speculating, obj)
			}
		}
	}
	return sel, nil
}

// splitCandidatesByRevision splits available candidates into updated (current
// revision) and old groups. An empty updateRevision treats every candidate as
// updated.
func splitCandidatesByRevision(available []*v1alpha1.Sandbox, updateRevision string) (updated, old []*v1alpha1.Sandbox) {
	if updateRevision == "" {
		return available, nil
	}
	updated = make([]*v1alpha1.Sandbox, 0, len(available))
	old = make([]*v1alpha1.Sandbox, 0, len(available))
	for _, c := range available {
		if c.Labels[v1alpha1.LabelTemplateHash] == updateRevision {
			updated = append(updated, c)
		} else {
			old = append(old, c)
		}
	}
	return updated, old
}

// pickFailureError explains why no candidate could be picked. When every
// candidate was skipped it prefers the most specific skip diagnostic over the
// generic pick error; otherwise it reports the pick error itself.
func (s candidateSelection) pickFailureError(log klog.Logger, template string, requiredProbeNames []string, pickErr error) error {
	if len(s.available) > 0 || len(s.speculating) > 0 {
		return NoAvailableError(template, pickErr.Error())
	}
	if s.resizeSkipReason != nil {
		// Keep the error retriable: the pool changes over time (rollout, scale-up).
		log.Info("no candidate compatible with inplace resize", "reason", s.resizeSkipReason)
		return NoAvailableError(template, fmt.Sprintf("no candidate compatible with inplace resize: %v", s.resizeSkipReason))
	}
	if len(s.missingProbeNames) > 0 {
		missing := make([]string, 0, len(s.missingProbeNames))
		for _, name := range requiredProbeNames {
			if _, ok := s.missingProbeNames[name]; ok {
				missing = append(missing, name)
			}
		}
		return NoAvailableError(template, fmt.Sprintf("no candidate declares required probes %v", missing))
	}
	if !s.probeUpdateSkips.empty() {
		return NoAvailableError(template, "no candidate supports probe updates: "+s.probeUpdateSkips.Error())
	}
	return NoAvailableError(template, pickErr.Error())
}

// probeUpdateSkipKind classifies why a pool candidate cannot receive claim probes.
type probeUpdateSkipKind int

const (
	probeUpdateSkipUnread probeUpdateSkipKind = iota
	probeUpdateSkipUnscheduled
	probeUpdateSkipVirtual
	probeUpdateSkipDisabled
)

// probeUpdateSkipError keeps the per-candidate diagnostic and a stable category
// so mixed skips can be aggregated without matching message text. Unwrap
// preserves context cancellation from the Node read.
type probeUpdateSkipError struct {
	kind  probeUpdateSkipKind
	msg   string
	cause error
}

func (e *probeUpdateSkipError) Error() string {
	return e.msg
}

func (e *probeUpdateSkipError) Unwrap() error {
	return e.cause
}

// probeUpdateSkipTally counts skip categories across the pool. Deterministic
// categories are rendered before transient node-read failures, so a cache miss
// cannot hide a virtual-kubelet, unscheduled, or disabled-gate skip.
type probeUpdateSkipTally struct {
	disabled    int
	virtual     int
	unscheduled int
	unread      int
}

func (t *probeUpdateSkipTally) add(skip *probeUpdateSkipError) {
	switch skip.kind {
	case probeUpdateSkipDisabled:
		t.disabled++
	case probeUpdateSkipVirtual:
		t.virtual++
	case probeUpdateSkipUnscheduled:
		t.unscheduled++
	default:
		t.unread++
	}
}

func (t *probeUpdateSkipTally) empty() bool {
	return t.disabled == 0 && t.virtual == 0 && t.unscheduled == 0 && t.unread == 0
}

func (t *probeUpdateSkipTally) Error() string {
	parts := make([]string, 0, 4)
	if t.disabled > 0 {
		parts = append(parts, fmt.Sprintf("probe updates disabled: %d", t.disabled))
	}
	if t.virtual > 0 {
		parts = append(parts, fmt.Sprintf("virtual-kubelet: %d", t.virtual))
	}
	if t.unscheduled > 0 {
		parts = append(parts, fmt.Sprintf("unscheduled: %d", t.unscheduled))
	}
	if t.unread > 0 {
		parts = append(parts, fmt.Sprintf("node read failed: %d", t.unread))
	}
	return strings.Join(parts, ", ")
}

// checkCandidateProbeUpdates rejects pool candidates whose existing Pods cannot
// receive claim probes. Node reads use the caller's informer-backed client.
func checkCandidateProbeUpdates(ctx context.Context, nodeName string, enabled bool, c client.Client) *probeUpdateSkipError {
	if !enabled {
		return &probeUpdateSkipError{kind: probeUpdateSkipDisabled, msg: "probe updates are disabled"}
	}
	if nodeName == "" {
		return &probeUpdateSkipError{kind: probeUpdateSkipUnscheduled, msg: "sandbox has no scheduled node"}
	}
	node := &corev1.Node{}
	if err := c.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return &probeUpdateSkipError{
			kind:  probeUpdateSkipUnread,
			msg:   fmt.Sprintf("cannot determine probe update support for node %s: %v", nodeName, err),
			cause: err,
		}
	}
	if autopause.IsVirtualKubeletNode(node) {
		return &probeUpdateSkipError{
			kind: probeUpdateSkipVirtual,
			msg:  fmt.Sprintf("node %s is a virtual-kubelet node", node.Name),
		}
	}
	return nil
}

func missingRequiredProbeNames(probes []v1alpha1.Probe, required []string) []string {
	if len(required) == 0 {
		return nil
	}
	defined := make(map[string]struct{}, len(probes))
	for i := range probes {
		defined[probes[i].Name] = struct{}{}
	}
	missing := make([]string, 0, len(required))
	for _, name := range required {
		if _, ok := defined[name]; !ok {
			missing = append(missing, name)
		}
	}
	return missing
}

func pickFromCandidates(ctx context.Context, candidates []*v1alpha1.Sandbox, pickCache *sync.Map) (*v1alpha1.Sandbox, error) {
	log := klog.FromContext(ctx).V(logs.DebugLogLevel)
	// Step 1: select from candidate
	if len(candidates) == 0 {
		return nil, errors.New("no candidate")
	}
	start := rand.IntN(len(candidates)) // #nosec G404 -- non-security random for load distribution
	i := start
	for {
		// Check if context is canceled
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("context canceled while picking sandbox: %w", ctx.Err())
		default:
		}

		obj := candidates[i]
		key := getPickKey(obj)
		if _, loaded := pickCache.LoadOrStore(key, struct{}{}); !loaded {
			// The flow of the first-level lock introduced by pickCache is:
			// Acquire pickCache -> Attempt second-level optimistic lock via k8s update api -> Release pickCache
			// This ensures that for the same object, acquiring pickCache must happen after another request completes
			// the expectation, and this check guarantees that the same object will not be selected
			if !expectations.ResourceVersionExpectationSatisfied(obj) {
				log.Info("expectation of picked candidate is out-of-date", "key", key)
				pickCache.Delete(key)
			} else {
				log.Info("candidate picked", "sandbox", klog.KObj(obj))
				return obj, nil
			}
		} else {
			log.Info("candidate picked by another request", "key", key)
		}
		i = (i + 1) % len(candidates)
		if i == start {
			break
		}
	}
	return nil, errors.New("all candidates are picked")
}

// FilteredAnnotationsOnCreation lists annotation keys stripped from a sandbox
// built cold from a SandboxSet. It is populated by the sandbox-manager driver.
var FilteredAnnotationsOnCreation []string

func newSandboxFromSandboxSet(ctx context.Context, opts Options, cache infracache.Provider) (*Sandbox, LockType, error) {
	sbs, err := cache.PickSandboxSet(ctx, infracache.PickSandboxSetOptions{Namespace: opts.Namespace, Name: opts.Template})
	if err != nil {
		return nil, "", NoAvailableError(opts.Template, "cannot create new sandbox: "+err.Error())
	}
	var refTemplate *v1alpha1.SandboxTemplate
	if sbs.Spec.Template == nil && sbs.Spec.TemplateRef != nil {
		refTemplate = &v1alpha1.SandboxTemplate{}
		if err := cache.GetClient().Get(ctx, client.ObjectKey{
			Namespace: sbs.Namespace,
			Name:      sbs.Spec.TemplateRef.Name,
		}, refTemplate); err != nil {
			return nil, "", NoAvailableError(opts.Template, "cannot resolve sandbox template: "+err.Error())
		}
		if err := pool.ValidateResolvedTemplate(sbs, refTemplate); err != nil {
			return nil, "", NoAvailableError(opts.Template, err.Error())
		}
	}
	sbx := pool.NewSandboxFromSandboxSet(sbs, refTemplate)
	// TODO: Resolve cold-create baseline mismatches caused by stale CurrentRevision
	// as part of the SandboxSet rolling-update optimization.
	if sbs.Spec.Template != nil && sbs.Status.CurrentRevision != "" {
		sbx.Annotations[v1alpha1.AnnotationSandboxTemplate] = sbs.Status.CurrentRevision
	}
	if mergedCount := len(autopause.MergeProbes(sbx.Spec.Probes, opts.Probes)); mergedCount > autopause.MaxSandboxProbes {
		return nil, "", NoAvailableError(opts.Template,
			fmt.Sprintf("new sandbox merged probes exceed the Sandbox limit of %d (%d probes)", autopause.MaxSandboxProbes, mergedCount))
	}
	if missing := missingRequiredProbeNames(sbx.Spec.Probes, autopause.RequiredProbeNames(opts.AutoPausePolicy, opts.Probes)); len(missing) > 0 {
		return nil, "", NoAvailableError(opts.Template, fmt.Sprintf("new sandbox does not declare required probes %v", missing))
	}
	// sandbox manager creates high-priority sandbox
	sbx.Annotations[v1alpha1.SandboxAnnotationPriority] = "100"
	for _, anno := range FilteredAnnotationsOnCreation {
		delete(sbx.Annotations, anno)
	}
	return NewSandbox(sbx, cache), LockTypeCreate, nil
}

// preCheckCandidate rejects locked sandboxes, objects without a creation
// timestamp, and — for resize claims — candidates whose own resources cannot
// serve the resize (memory downscale or QoS class change). Comparing against
// the candidate's own template keeps old-revision sandboxes claimable during
// a SandboxSet rollout.
func preCheckCandidate(sbx *v1alpha1.Sandbox, inplace *InplaceUpdateOptions) error {
	lock := sbx.Annotations[v1alpha1.AnnotationLock]
	if lock != "" {
		return errors.New("sandbox is already locked")
	}
	if sbx.CreationTimestamp.IsZero() {
		return errors.New("creation timestamp is zero")
	}
	if inplace != nil && inplace.Resources != nil {
		if err := checkCandidateResize(sbx, inplace.Resources.Requests, inplace.Resources.Limits); err != nil {
			return err
		}
	}
	return nil
}

// checkCandidateResize verifies that the candidate can serve the requested
// resize, mirroring what SetResources later applies to the first container.
// Rejected conditions: no pod template, memory downscale, merged request above
// limit, or a QoS class change.
//
// QoS is evaluated against the candidate's template, not the live pod, so
// injected sidecar/admission resources may make this check skip a candidate
// conservatively; a false skip only costs a retry.
func checkCandidateResize(sbx *v1alpha1.Sandbox, requests, limits corev1.ResourceList) error {
	if sbx.Spec.Template == nil || len(sbx.Spec.Template.Spec.Containers) == 0 {
		return &candidateResizeIncompatibleError{err: NewError(CodeBadRequest,
			"cannot apply in-place resize: sandbox has no pod template")}
	}
	// DeepCopy to avoid mutating informer-cached objects.
	current := (&corev1.Pod{Spec: sbx.Spec.Template.Spec}).DeepCopy()
	resized := current.DeepCopy()
	if _, err := setContainerResources(&resized.Spec.Containers[0], requests, limits); err != nil {
		return &candidateResizeIncompatibleError{err: err}
	}
	resizedBox := &v1alpha1.Sandbox{}
	resizedBox.Spec.Template = &corev1.PodTemplateSpec{Spec: resized.Spec}
	orig, updated, changed := inplaceupdate.CheckResizeQoSChange(resizedBox, current)
	if changed {
		return &candidateResizeIncompatibleError{err: NewError(CodeBadRequest,
			"in-place resize would change pod QoS class from %s to %s", orig, updated)}
	}
	return nil
}

func claimMethodForLock(lockType LockType) (string, error) {
	switch lockType {
	case LockTypeCreate:
		return v1alpha1.ClaimMethodColdStart, nil
	case LockTypeUpdate, LockTypeSpeculate:
		// Speculation takes a pooled sandbox that is still creating.
		return v1alpha1.ClaimMethodHotStart, nil
	default:
		return "", fmt.Errorf("unsupported lock type %q", lockType)
	}
}

// modifyPickedSandbox applies the claim-time mutations to a sandbox returned by
// pickAnAvailableSandbox. It must not be called directly.
func modifyPickedSandbox(sbx *Sandbox, lockType LockType, opts Options) error {
	data := runtimeconfig.StartupData{}
	if opts.InitRuntime != nil {
		data.EnvVars, data.Command = opts.InitRuntime.EnvVars, opts.InitRuntime.Command
	}
	if sbx.Spec.StartupMode != v1alpha1.StartupModeDeferred && len(data.Command) > 0 {
		return NewError(CodeBadRequest, "claim command requires startupMode=Deferred")
	}
	if sbx.Spec.StartupMode == v1alpha1.StartupModeDeferred {
		if err := runtime.ValidateStartupData(data); err != nil {
			return NewError(CodeBadRequest, "invalid startup data: %v", err)
		}
	}
	claimMethod, err := claimMethodForLock(lockType)
	if err != nil {
		return err
	}
	if lockType != LockTypeCreate {
		sbx.Sandbox = sbx.Sandbox.DeepCopy()
	}
	// Merge the claim probes before the modifier below so every later step
	// sees the final probe set: a policy rule may reference a probe the claim
	// itself carries.
	if len(opts.Probes) > 0 {
		sbx.Spec.Probes = autopause.MergeProbes(sbx.Spec.Probes, opts.Probes)
	}
	if opts.Modifier != nil {
		if err := opts.Modifier(sbx); err != nil {
			return TerminalMutationError{Stage: "modifier", Err: err}
		}
	}
	SetMemoryPersistence(sbx.Sandbox, opts.MemoryPersistence)
	// Deep-copy the claim's policy so the sandbox spec never aliases the
	// SandboxClaim spec. Applied after the modifier on purpose: an explicitly
	// supplied claim policy replaces any policy the modifier wrote.
	if opts.AutoPausePolicy != nil {
		sbx.Spec.AutoPausePolicy = opts.AutoPausePolicy.DeepCopy()
	}
	if opts.InplaceUpdate != nil {
		if opts.InplaceUpdate.Image != "" {
			sbx.SetImage(opts.InplaceUpdate.Image)
		}
		if opts.InplaceUpdate.Resources != nil {
			if err := sbx.SetResources(opts.InplaceUpdate.Resources.Requests, opts.InplaceUpdate.Resources.Limits); err != nil {
				return TerminalValidationError{Err: err}
			}
		}
	}
	// claim sandbox
	sbx.SetOwnerReferences([]metav1.OwnerReference{}) // make SandboxSet scale up
	labels := sbx.GetLabels()
	if labels == nil {
		labels = make(map[string]string, 1)
	}
	labels[v1alpha1.LabelSandboxIsClaimed] = v1alpha1.True
	labels[v1alpha1.LabelSandboxClaimMethod] = claimMethod
	// Stamp the handling control plane on every claimed instance, hot-start and
	// cold-start alike, so its later operation metrics are attributed exactly once.
	labels[v1alpha1.LabelSandboxSource] = ControlPlaneSourceOrDefault(opts.ControlPlaneSource)
	sbx.SetLabels(labels)

	annotations := sbx.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string, 1)
	}
	annotations[v1alpha1.AnnotationClaimTime] = time.Now().Format(time.RFC3339)

	initRequest := opts.InitRuntime
	if initRequest == nil && sbx.Spec.StartupMode == v1alpha1.StartupModeDeferred {
		initRequest = &runtimeconfig.InitRuntimeOptions{SkipInit: true, AccessToken: opts.AccessToken}
	}
	if initRequest != nil && (!initRequest.SkipInit || sbx.Spec.StartupMode == v1alpha1.StartupModeDeferred) {
		// #nosec G117 -- Preserve the runtime token only in its existing replay annotation.
		initRuntimeJSON, err := json.Marshal(initRequest)
		if err != nil {
			return fmt.Errorf("failed to marshal init runtime options: %w", err)
		}
		annotations[v1alpha1.AnnotationInitRuntimeRequest] = string(initRuntimeJSON)
	}
	if opts.AccessToken != "" {
		annotations[v1alpha1.AnnotationRuntimeAccessToken] = opts.AccessToken
	}

	// record csi mount config into annotation
	if opts.CSIMount != nil {
		if opts.CSIMount.MountOptionListRaw != "" {
			// record the csi mount config to annotation
			annotations[v1alpha1.AnnotationCSIVolumeConfig] = opts.CSIMount.MountOptionListRaw
		}
	}

	metadataKeys := opts.UserMetadataKeys
	if metadataKeys == nil && annotations[v1alpha1.AnnotationUpdatedMetadataInClaim] != "" {
		metadataKeys = &v1alpha1.UpdatedMetadataInClaim{}
		if err := json.Unmarshal([]byte(annotations[v1alpha1.AnnotationUpdatedMetadataInClaim]), metadataKeys); err != nil {
			return fmt.Errorf("decode claim metadata keys: %w", err)
		}
	}
	if metadataKeys != nil {
		raw, err := json.Marshal(metadataKeys)
		if err != nil {
			return fmt.Errorf("marshal claim metadata keys: %w", err)
		}
		annotations[v1alpha1.AnnotationUpdatedMetadataInClaim] = string(raw)
	}

	sbx.SetAnnotations(annotations)
	return nil
}

// SetResources applies in-place resource resize to the first container. It
// errors on memory downscale or when the sandbox has no pod template.
func SetResources(sbx *v1alpha1.Sandbox, requests, limits corev1.ResourceList) error {
	if sbx.Spec.Template == nil {
		return NewError(CodeBadRequest, "cannot apply in-place resize: sandbox has no pod template")
	}
	pod := &corev1.Pod{
		Spec: sbx.Spec.Template.Spec,
	}
	resizedPod, _, err := buildResourceResizedPod(pod, requests, limits)
	if err != nil {
		return err
	}
	sbx.Spec.Template.Spec = resizedPod.Spec
	return nil
}

func performLockSandbox(ctx context.Context, sbx *Sandbox, lockType LockType, opts Options, lockString string, cache infracache.Provider) error {
	ctx = logs.Extend(ctx, "action", "performLockSandbox")
	log := klog.FromContext(ctx)
	c := cache.GetClient()
	utils.LockSandbox(sbx.Sandbox, lockString, opts.User)
	// Sync owner onto the pod template as a label so selectors/policies can
	// match it. Reuse AnnotationOwner as the label key so the value stays
	// aligned with the sandbox owner annotation written by LockSandbox.
	// opts.User was validated as a label value in ValidateAndInitClaimOptions.
	podLabels := sbx.GetPodLabels()
	if podLabels == nil {
		podLabels = make(map[string]string, 1)
	}
	podLabels[v1alpha1.AnnotationOwner] = opts.User
	sbx.SetPodLabels(podLabels)
	var updated *v1alpha1.Sandbox
	var err error
	if lockType == LockTypeCreate {
		log.Info("locking new sandbox via create", "sandbox", klog.KObj(sbx.Sandbox))
		updated, err = DefaultCreateSandbox(ctx, sbx.Sandbox, c)
	} else {
		log.Info("locking existing sandbox via update", "sandbox", klog.KObj(sbx.Sandbox))
		// Inject trace context into annotations before updating so the
		// sandbox-controller can establish parent-child span relationship
		// for sandboxes claimed from a pool (same guarantee as the create
		// path in CreateSandbox).
		sbx.Sandbox.Annotations = tracing.InjectTraceContext(ctx, sbx.Sandbox.Annotations)
		err = c.Update(ctx, sbx.Sandbox)
		if err == nil {
			updated = sbx.Sandbox
		}
	}
	if err != nil {
		return err
	}
	sbx.Sandbox = updated
	return nil
}

func buildResourceResizedPod(pod *corev1.Pod, requests, limits corev1.ResourceList) (*corev1.Pod, bool, error) {
	if len(pod.Spec.Containers) == 0 {
		return pod.DeepCopy(), false, nil
	}
	clone := pod.DeepCopy()
	changed, err := setContainerResources(&clone.Spec.Containers[0], requests, limits)
	if err != nil {
		return nil, false, err
	}
	return clone, changed, nil
}

// supportedResizeResources defines which resources are allowed for in-place resize.
var supportedResizeResources = map[corev1.ResourceName]bool{
	corev1.ResourceCPU:    true,
	corev1.ResourceMemory: true,
}

// setContainerResources updates the container's requests and limits for resources
// listed in supportedResizeResources. Unsupported resource types are skipped at
// this layer; callers must validate targets with ValidateResizeResources first.
// A resource is also skipped if it was not originally set on the container.
// Memory may only be increased: a target memory request or limit lower than the
// container's current value returns a BadRequest error because in-place memory
// downscale is not supported.
func setContainerResources(container *corev1.Container, requests, limits corev1.ResourceList) (bool, error) {
	if err := inplaceupdate.CheckContainerMemoryDownscale(container, requests, limits); err != nil {
		return false, WrapError(CodeBadRequest, err, "%s", err.Error())
	}
	changed := false
	for resName, target := range requests {
		if !supportedResizeResources[resName] {
			continue
		}
		cur, ok := container.Resources.Requests[resName]
		if !ok || cur.IsZero() {
			continue
		}
		if container.Resources.Requests == nil {
			container.Resources.Requests = corev1.ResourceList{}
		}
		container.Resources.Requests[resName] = target.DeepCopy()
		changed = true
	}
	for resName, target := range limits {
		if !supportedResizeResources[resName] {
			continue
		}
		cur, ok := container.Resources.Limits[resName]
		if !ok || cur.IsZero() {
			continue
		}
		if container.Resources.Limits == nil {
			container.Resources.Limits = corev1.ResourceList{}
		}
		container.Resources.Limits[resName] = target.DeepCopy()
		changed = true
	}
	// Reject merged request > limit; the apiserver would reject the pod update
	// anyway, but only after the sandbox is already locked.
	for _, resName := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		req, hasReq := container.Resources.Requests[resName]
		lim, hasLim := container.Resources.Limits[resName]
		if hasReq && hasLim && !req.IsZero() && !lim.IsZero() && req.Cmp(lim) > 0 {
			return false, NewError(CodeBadRequest,
				"in-place resize would set %s request %s above the container limit %s",
				resName, req.String(), lim.String())
		}
	}
	return changed, nil
}

func WaitForSandboxReady(ctx context.Context, sbx *Sandbox, waitReadyTimeout time.Duration, cache infracache.Provider, observeCreation bool) (cost time.Duration, creation *SandboxCreationResult, err error) {
	ctx = logs.Extend(ctx, "action", "waitForSandboxReady")
	log := klog.FromContext(ctx).V(logs.DebugLogLevel).WithValues("sandbox", klog.KObj(sbx))
	start := time.Now()
	defer func() {
		cost = time.Since(start)
	}()
	log.Info("waiting for sandbox ready", "timeout", waitReadyTimeout)
	uid := string(sbx.UID)
	// Deferred startup delivery is itself a prerequisite for Sandbox Ready.
	// Wait for the owned native Pod instead, or recovery would wait for the
	// readiness condition that only its own delivery can unblock.
	deferredPending := false
	if sbx.Spec.StartupMode == v1alpha1.StartupModeDeferred && sbx.Labels[v1alpha1.LabelSandboxIsClaimed] == v1alpha1.True {
		request, readErr := runtime.GetInitRuntimeRequest(sbx.Sandbox)
		if readErr != nil {
			return cost, nil, readErr
		}
		deferredPending = request != nil && !request.StartupDelivered
	}
	if deferredPending {
		err = waitForDeferredStartupPod(ctx, sbx, waitReadyTimeout, cache, observeCreation)
	} else {
		err = cache.NewSandboxWaitReadyTask(ctx, sbx.Sandbox).Wait(waitReadyTimeout)
	}
	if observeCreation && uid != "" {
		if err == nil && (!deferredPending || utils.IsSandboxReady(sbx.Sandbox)) {
			// Preserve observed readiness even if subsequent refresh or delivery fails.
			creation = &SandboxCreationResult{UID: uid, Namespace: sbx.Namespace, Ready: true}
		}
		// Reuse the existing informer-backed client; a read failure never revokes an
		// already observed Ready.
		fresh := &v1alpha1.Sandbox{}
		if readErr := cache.GetClient().Get(ctx, client.ObjectKeyFromObject(sbx), fresh); readErr != nil {
			log.Info("creation outcome unavailable from cache", "error", readErr)
		} else if string(fresh.UID) == uid {
			observed := sandboxCreationResult(fresh)
			if creation == nil {
				creation = observed
			} else if observed != nil && observed.Ready {
				creation.Duration = observed.Duration
			}
		}
	}
	if err != nil {
		log.Error(err, "failed to wait for sandbox ready")
		var waitErr *cacheutils.WaitNotSatisfiedError
		if errors.As(err, &waitErr) {
			if !deferredPending {
				if refreshErr := sbx.InplaceRefresh(ctx, true); refreshErr != nil {
					log.Error(refreshErr, "failed to refresh sandbox for ready failure diagnosis")
				}
			}
			err = WrapError(CodeInternal, err, "%s (wait %s). Check the sandbox status before retrying", sandboxReadyFailureMessage(sbx.Sandbox), waitErr.Timeout)
		}
		return
	}
	// The native-Pod path already refreshed a private snapshot from the
	// informer and synchronized its current Pod identity.
	if deferredPending {
		return
	}
	// Use deepcopy to avoid data race
	if err = sbx.InplaceRefresh(ctx, true); err != nil {
		log.Error(err, "failed to refresh sandbox")
		return
	}
	return
}

// waitForDeferredStartupPod is the claim wait predicate for an unfinished
// deferred delivery. It never publishes Sandbox Ready and uses cached Gets only.
func waitForDeferredStartupPod(ctx context.Context, sbx *Sandbox, timeout time.Duration, cache infracache.Provider, newlyCreated bool) error {
	expected := sbx.Sandbox
	key := client.ObjectKeyFromObject(sbx)
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	observed := !newlyCreated
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready, err := observeDeferredStartupPod(waitCtx, sbx, expected, key, cache, &observed)
		if waitCtx.Err() == nil && (ready || err != nil) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &cacheutils.WaitNotSatisfiedError{Object: key, Action: cacheutils.WaitActionWaitReady, Timeout: timeout}
		case <-ticker.C:
		}
	}
}

func observeDeferredStartupPod(ctx context.Context, sbx *Sandbox, expected *v1alpha1.Sandbox, key client.ObjectKey, cache infracache.Provider, observed *bool) (bool, error) {
	fresh := &v1alpha1.Sandbox{}
	if err := cache.GetClient().Get(ctx, key, fresh); err != nil {
		if !*observed && apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if expected.UID == "" || fresh.UID != expected.UID {
		return false, fmt.Errorf("sandbox %s/%s UID changed while waiting for startup delivery", key.Namespace, key.Name)
	}
	*observed = true
	// A freshly claimed wrapper can be newer than the informer. Never
	// replace its delivery record with the pre-claim warm-stock snapshot.
	freshEnough := fresh.Generation >= expected.Generation && expectations.IsResourceVersionNewerOrEqual(expected.ResourceVersion, fresh.ResourceVersion)
	if freshEnough {
		sbx.Sandbox = fresh.DeepCopy()
	}
	ready := GetSandboxCondition(fresh, v1alpha1.SandboxConditionReady)
	if freshEnough && utils.IsSandboxStartupFailureReason(ready.Reason) {
		return false, fmt.Errorf("sandbox startup failed (reason=%s): %s", ready.Reason, ready.Message)
	}
	inplace := GetSandboxCondition(fresh, v1alpha1.SandboxConditionInplaceUpdate)
	active := fresh.Status.Phase == v1alpha1.SandboxRunning && !fresh.Spec.Paused
	// Upgrade initialization can also be waiting for this same delivery.
	if fresh.Status.Phase == v1alpha1.SandboxUpgrading {
		init := GetSandboxCondition(fresh, v1alpha1.RuntimeInitialized)
		active = init.Status != metav1.ConditionTrue && init.Reason == "StartupDeliveryPending"
	}
	if freshEnough && active && fresh.Spec.StartupMode == v1alpha1.StartupModeDeferred && fresh.Labels[v1alpha1.LabelSandboxIsClaimed] == v1alpha1.True &&
		fresh.DeletionTimestamp.IsZero() && fresh.Status.ObservedGeneration == fresh.Generation &&
		inplace.Reason != v1alpha1.SandboxInplaceUpdateReasonInplaceUpdating &&
		(fresh.Spec.ShutdownTime == nil || time.Now().Before(fresh.Spec.ShutdownTime.Time)) {
		switch inplace.Reason {
		case v1alpha1.SandboxInplaceUpdateReasonFailed, v1alpha1.SandboxInplaceUpdateReasonUnsupportedResize:
			return false, fmt.Errorf("sandbox in-place update failed: %s", inplace.Message)
		}
		pod := &corev1.Pod{}
		if err := cache.GetClient().Get(ctx, key, pod); err != nil {
			if !apierrors.IsNotFound(err) {
				return false, err
			}
		} else if deferredStartupPodReady(fresh, pod) && pod.Labels[v1alpha1.PodLabelTemplateHash] == fresh.Status.UpdateRevision {
			completed, err := inplaceupdate.IsInplaceUpdateCompleted(ctx, pod)
			if err != nil {
				return false, err
			}
			if completed {
				sbx.Status.PodInfo = v1alpha1.PodInfo{PodUID: pod.UID, PodIP: pod.Status.PodIP, NodeName: pod.Spec.NodeName}
				sbx.Status.SandboxIp = pod.Status.PodIP
				sbx.Status.NodeName = pod.Spec.NodeName
				return true, nil
			}
		}
	}
	return false, nil
}

func deferredStartupPodReady(box *v1alpha1.Sandbox, pod *corev1.Pod) bool {
	owner := metav1.GetControllerOfNoCopy(pod)
	ready := utils.GetPodCondition(&pod.Status, corev1.PodReady)
	return owner != nil && owner.UID == box.UID && owner.Name == box.Name &&
		owner.Kind == "Sandbox" && owner.APIVersion == v1alpha1.GroupVersion.String() &&
		pod.UID != "" && pod.DeletionTimestamp.IsZero() && pod.Status.Phase == corev1.PodRunning &&
		ready != nil && ready.Status == corev1.ConditionTrue && pod.Status.PodIP != ""
}

// sandboxCreationResult converts only observed Ready or startup Failed states to neutral outcomes.
func sandboxCreationResult(sbx *v1alpha1.Sandbox) *SandboxCreationResult {
	if sbx.UID == "" {
		return nil
	}
	ready := GetSandboxCondition(sbx, v1alpha1.SandboxConditionReady).Status == metav1.ConditionTrue
	if !ready && sbx.Status.Phase != v1alpha1.SandboxFailed {
		return nil
	}
	result := &SandboxCreationResult{UID: string(sbx.UID), Namespace: sbx.Namespace, Ready: ready}
	condition := GetSandboxCondition(sbx, v1alpha1.SandboxConditionReady)
	if ready && !sbx.CreationTimestamp.IsZero() && !condition.LastTransitionTime.IsZero() &&
		!condition.LastTransitionTime.Before(&sbx.CreationTimestamp) {
		duration := condition.LastTransitionTime.Sub(sbx.CreationTimestamp.Time)
		result.Duration = &duration
	}
	return result
}

func sandboxReadyFailureMessage(sbx *v1alpha1.Sandbox) string {
	readyCond := GetSandboxCondition(sbx, v1alpha1.SandboxConditionReady)
	inplaceCond := GetSandboxCondition(sbx, v1alpha1.SandboxConditionInplaceUpdate)
	state, _ := utils.GetSandboxState(sbx)

	reason := sandboxReadyFailureReason(sbx, state, readyCond, inplaceCond)
	fields := []string{
		fmt.Sprintf("reason=%s", reason),
		fmt.Sprintf("state=%s", state),
		fmt.Sprintf("ready=%s", readyCond.Reason),
	}
	if inplaceCond.Reason != "" {
		fields = append(fields, fmt.Sprintf("inplaceUpdate=%s", inplaceCond.Reason))
	}
	if sbx.Status.ObservedGeneration != sbx.Generation {
		fields = append(fields, fmt.Sprintf("generation=%d/%d", sbx.Status.ObservedGeneration, sbx.Generation))
	}
	return fmt.Sprintf("sandbox %s/%s is not ready before wait timeout: %s", sbx.Namespace, sbx.Name, strings.Join(fields, ", "))
}

func sandboxReadyFailureReason(sbx *v1alpha1.Sandbox, state string, readyCond, inplaceCond metav1.Condition) string {
	if sbx.Status.ObservedGeneration != sbx.Generation {
		return "controller has not observed latest generation"
	}
	if inplaceCond.Reason == v1alpha1.SandboxInplaceUpdateReasonInplaceUpdating {
		return "inplace update is still in progress"
	}
	if utils.IsSandboxStartupFailureReason(readyCond.Reason) {
		reason := fmt.Sprintf("ready condition reports %s", readyCond.Reason)
		if readyCond.Message != "" {
			reason = fmt.Sprintf("%s: %s", reason, readyCond.Message)
		}
		return reason
	}
	if sbx.Status.PodInfo.PodIP == "" {
		return "sandbox has no pod IP"
	}
	if state != sandboxstate.Running {
		return fmt.Sprintf("sandbox state is %s", state)
	}
	if readyCond.Reason != "" {
		reason := fmt.Sprintf("ready condition reports %s", readyCond.Reason)
		if readyCond.Message != "" {
			reason = fmt.Sprintf("%s: %s", reason, readyCond.Message)
		}
		return reason
	}
	return "sandbox ready condition is not satisfied"
}
