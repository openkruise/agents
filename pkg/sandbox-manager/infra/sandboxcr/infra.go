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
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"

	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/logs"
	"github.com/openkruise/agents/pkg/utils/runtime"
)

var DefaultDeleteSandboxTemplate = deleteSandboxTemplate

func deleteSandboxTemplate(ctx context.Context, c client.Client, namespace, name string) error {
	return c.Delete(ctx, &v1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}})
}

var DefaultDeleteCheckpointCR = deleteCheckpointCR

func deleteCheckpointCR(ctx context.Context, c client.Client, namespace, name string) error {
	return c.Delete(ctx, &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}})
}

type InfraBuilder struct {
	instance *Infra
}

var _ infra.Builder = (*InfraBuilder)(nil)

func NewInfraBuilder(opts config.SandboxManagerOptions) *InfraBuilder {
	if opts.EnableDeprecatedResponseMetrics {
		enableLegacyClaimMetrics()
	}
	return &InfraBuilder{
		instance: &Infra{
			networkPolicyAnnotations: opts.NetworkPolicyAnnotations,
			StorageRegistry:          storages.NewStorageProvider(),
			claimLockChannel:         make(chan struct{}, opts.MaxClaimWorkers),
			createLimiter:            rate.NewLimiter(rate.Limit(opts.MaxCreateQPS), opts.MaxCreateQPS),
			systemNamespace:          opts.SystemNamespace,
			sandboxNamespace:         opts.SandboxNamespace,
			sandboxLabelSelector:     opts.SandboxLabelSelector,
		},
	}
}

func (b *InfraBuilder) WithCache(cache cache.Provider) *InfraBuilder {
	b.instance.Cache = cache
	return b
}

func (b *InfraBuilder) WithAPIReader(reader client.Reader) *InfraBuilder {
	b.instance.APIReader = reader
	return b
}

func (b *InfraBuilder) WithRouteReader(reader sandboxroute.Reader) *InfraBuilder {
	b.instance.Routes = reader
	return b
}

// WithRuntimeTLSBundle supplies the client TLS bundle used to reach TLS-capable
// agent-runtimes during claim/clone post-processing. A nil bundle (the default)
// keeps every runtime call on the legacy plaintext paths.
func (b *InfraBuilder) WithRuntimeTLSBundle(bundle *runtime.TLSBundle) *InfraBuilder {
	b.instance.RuntimeTLSBundle = bundle
	return b
}

func (b *InfraBuilder) Build() infra.Infrastructure {
	return b.instance
}

type Infra struct {
	Cache     cache.Provider
	APIReader client.Reader
	Routes    sandboxroute.Reader

	// RuntimeTLSBundle is the client TLS bundle for reaching TLS-capable
	// agent-runtimes; nil disables runtime TLS for this manager, so every
	// sandbox is served over the legacy plaintext paths.
	RuntimeTLSBundle *runtime.TLSBundle

	networkPolicyAnnotations bool

	// StorageRegistry resolves drivers for CSI mounts before claim attempts.
	StorageRegistry storages.VolumeMountProviderRegistry

	// For claiming sandbox
	pickCache        sync.Map
	claimLockChannel chan struct{}
	createLimiter    *rate.Limiter

	// Cache scope that Manager-created template Build resources must match.
	systemNamespace      string
	sandboxNamespace     string
	sandboxLabelSelector string
}

func (i *Infra) Run(ctx context.Context) error {
	return i.Cache.Run(ctx)
}

func (i *Infra) Stop(ctx context.Context) {
	i.Cache.Stop(ctx)
}

// createRetryBackoff returns the bounded, context-aware exponential backoff
// shared by the claim and clone retry loops. The step
// count caps how many sandbox creations a single operation may trigger.
func createRetryBackoff() wait.Backoff {
	return wait.Backoff{
		Steps:    CreateMaxRetrySteps,
		Duration: CreateRetryInterval,
		Factor:   CreateRetryBackoffFactor,
		Jitter:   CreateRetryJitter,
		Cap:      CreateRetryIntervalCap,
	}
}

func (i *Infra) claimSandbox(ctx context.Context, request createOptions) (*Sandbox, claim.Metrics, error) {
	log := klog.FromContext(ctx)
	metrics := claim.Metrics{}
	defer func() {
		trace.SpanFromContext(ctx).SetAttributes(
			attribute.String(tracing.AttrClaimLockType, string(metrics.LockType)),
			attribute.Int(tracing.AttrClaimRetries, metrics.Retries),
			attribute.Float64(tracing.AttrClaimDuration, metrics.Total.Seconds()),
		)
	}()

	opts, err := i.claimOptions(ctx, request.CreateSandboxOptions)
	if err != nil {
		log.Error(err, "invalid claim options")
		// Convert at the Infra boundary so a typed *claim.Error (e.g. resize
		// validation BadRequest) keeps its code for HTTP status mapping rather
		// than escaping unclassified and being re-wrapped as Internal upstream.
		return nil, metrics, buildClaimError(err, nil, nil)
	}
	if request.build != nil {
		opts.PrepareNewSandbox = func(ctx context.Context) (*claim.Sandbox, error) {
			return newSandboxFromTemplateBuild(ctx, request.build, i.Cache)
		}
	}

	claimCtx, cancel := context.WithTimeout(ctx, opts.ClaimTimeout)
	defer cancel()

	// All attempts share the claim deadline and creation budget.
	log.V(logs.DebugLogLevel).Info("starting claim", "namespace", opts.Namespace, "template", opts.Template)
	backoff := createRetryBackoff()
	for round := 1; round <= CreateMaxRetrySteps; round++ {
		if err = claimCtx.Err(); err != nil {
			break
		}
		metrics.Retries = round - 1
		log.Info("try to claim sandbox", "retries", metrics.Retries)
		claimed, tryMetrics, claimErr := claim.TryClaimSandbox(claimCtx, opts, &i.pickCache, i.Cache, i.claimLockChannel, i.createLimiter)
		metrics.Total += tryMetrics.Total
		metrics.Wait += tryMetrics.Wait
		metrics.PickAndLock += tryMetrics.PickAndLock
		metrics.WaitReady += tryMetrics.WaitReady
		metrics.InitRuntime += tryMetrics.InitRuntime
		metrics.SecurityToken += tryMetrics.SecurityToken
		metrics.TrafficToken += tryMetrics.TrafficToken
		metrics.CSIMount += tryMetrics.CSIMount
		metrics.LockType = tryMetrics.LockType
		metrics.CreationResults = append(metrics.CreationResults, tryMetrics.CreationResults...)
		metrics.ClaimResults = append(metrics.ClaimResults, tryMetrics.ClaimResults...)
		metrics.MergePickSandboxFailures(tryMetrics.PickSandboxFailures)
		if tryMetrics.LastError != nil {
			metrics.LastError = managerErrorFromClaim(tryMetrics.LastError)
		}
		if claimErr == nil {
			// A successful retry is this claim's outcome: an error recorded by an
			// earlier attempt no longer describes the result, and it cannot be
			// serialized into a metrics snapshot anyway. Failures stay visible
			// through PickSandboxFailures and the returned error.
			metrics.LastError = nil
			// The neutral engine returns a *claim.Sandbox; wrap it back into the
			// fat sandboxcr.Sandbox the Manager/API layers consume, carrying over
			// the transient traffic token that is never persisted to the CR.
			wrapped := AsSandbox(claimed.Sandbox, i.Cache)
			wrapped.trafficToken = claimed.TrafficToken()
			return wrapped, metrics, nil
		}
		metrics.RetryCost += tryMetrics.Total
		err = claimErr
		var retry claim.RetriableError
		if round == CreateMaxRetrySteps || !errors.As(err, &retry) ||
			errors.As(err, &claim.TerminalMutationError{}) || errors.As(err, &claim.TerminalValidationError{}) {
			break
		}
		// A competing claim can leave other warm sandboxes immediately available.
		if retry.WarmPoolConflict {
			continue
		}
		select {
		case <-claimCtx.Done():
			return nil, metrics, buildClaimError(claimCtx.Err(), metrics.LastError, metrics.PickSandboxFailures)
		case <-time.After(backoff.Step()):
		}
		// Step exhausts the backoff when its next interval exceeds the cap.
		if backoff.Steps == 0 {
			break
		}
	}
	return nil, metrics, buildClaimError(err, metrics.LastError, metrics.PickSandboxFailures)
}

func buildClaimError(err error, lastError error, failures []infra.PickSandboxFailure) error {
	if err == nil {
		return nil
	}
	// Preserve classified terminal errors. An exhausted retry can also carry a
	// classified cause, but still needs the accumulated attempt diagnostics.
	var retryErr claim.RetriableError
	retriable := errors.As(err, &retryErr) && !errors.As(err, &claim.TerminalMutationError{}) && !errors.As(err, &claim.TerminalValidationError{})
	// The neutral engine reports terminal failures as *claim.Error carrying a
	// category. claim.ErrorCode intentionally mirrors the managererrors codes
	// (same underlying strings), so convert it directly to preserve the HTTP
	// status mapping for BadRequest / Conflict / NotFound / Internal.
	if !retriable && claim.GetErrCode(err) != "" {
		return managerErrorFromClaim(err)
	}
	// Preserve an already-classified manager error (e.g. a typed quota-exceeded
	// error surfaced by an injected admission hook) so its ErrorCode reaches the
	// HTTP layer unchanged.
	var mErr *managererrors.Error
	if !retriable && errors.As(err, &mErr) {
		return err
	}
	// Retry exhausted or interrupted: wrap as Internal. On retry exhaustion the
	// caller already promoted lastError into err, so appending it again would
	// duplicate the whole message (stderr included).
	base := fmt.Sprintf("%v", err)
	if lastError != nil && lastError.Error() != err.Error() {
		base = fmt.Sprintf("%s, last error: %v", base, lastError)
	}
	if len(failures) > 0 {
		raw, marshalErr := json.Marshal(failures)
		if marshalErr == nil {
			base = fmt.Sprintf("%s, pick sandbox failures: %s", base, string(raw))
		}
	}
	return managererrors.WrapError(managererrors.ErrorInternal, err, "%s", base)
}

func (i *Infra) cloneSandbox(ctx context.Context, opts createOptions) (*Sandbox, CloneAttemptMetrics, error) {
	log := klog.FromContext(ctx)
	metrics := CloneAttemptMetrics{}
	var err error
	opts.CreateSandboxOptions, err = ValidateAndInitCloneOptions(opts.CreateSandboxOptions)
	if err != nil {
		log.Error(err, "invalid clone options")
		return nil, metrics, err
	}
	log.V(logs.DebugLogLevel).Info("starting clone", "namespace", opts.Namespace, "checkpointID", opts.Source)
	mounts, err := i.resolveRequestMounts(ctx, opts.Mounts, opts.Metadata)
	if err != nil {
		return nil, metrics, err
	}

	cloneCtx, cancel := context.WithTimeout(ctx, opts.CreateTimeout)
	defer cancel()

	network, err := i.prepareNetworkPolicy(opts.Network, opts.OpenKruise.SecurityProfile)
	if err != nil {
		return nil, metrics, err
	}

	metrics.Retries = -1 // starts from 0
	var clonedSandbox *Sandbox
	// Bounded, context-aware create retry (see claimSandbox for the rationale).
	var lastErr error
	waitErr := wait.ExponentialBackoffWithContext(cloneCtx, createRetryBackoff(), func(context.Context) (bool, error) {
		metrics.Retries++
		cloned, tryMetrics, cloneErr := i.tryCloneSandbox(cloneCtx, opts, mounts, network)
		metrics.Merge(tryMetrics)
		if cloneErr == nil {
			clonedSandbox = cloned
			return true, nil
		}
		metrics.LastError = cloneErr
		lastErr = cloneErr
		if errors.As(cloneErr, &claim.TerminalMutationError{}) || errors.As(cloneErr, &claim.TerminalValidationError{}) {
			return false, cloneErr
		}
		if errors.As(cloneErr, &claim.RetriableError{}) {
			return false, nil
		}
		// Terminal error: stop retrying and preserve its ErrorCode.
		return false, cloneErr
	})
	if waitErr != nil {
		// On retry-budget exhaustion (cloneCtx still live) surface the last
		// attempt error; on context cancellation/timeout keep the context error.
		finalErr := waitErr
		if cloneCtx.Err() == nil && lastErr != nil {
			finalErr = lastErr
		}
		log.Error(finalErr, "failed to clone sandbox", "metrics", metrics.String())
		return nil, metrics, buildCloneError(finalErr)
	}
	log.Info("sandbox cloned", "sandbox", klog.KRef(clonedSandbox.GetNamespace(), clonedSandbox.GetName()), "metrics", metrics.String())
	return clonedSandbox, metrics, nil
}

// buildCloneError keeps an already-classified manager error (so its
// ErrorCode reaches the HTTP layer) and wraps any other error as ErrorInternal.
func buildCloneError(err error) error {
	if err == nil {
		return nil
	}
	var mErr *managererrors.Error
	if errors.As(err, &mErr) {
		return err
	}
	// The clone path reaches shared engine primitives (for example the CSI mount
	// limit guard) that report failures as *claim.Error. Convert it the same way
	// buildClaimError does so its category reaches the HTTP layer instead of
	// being flattened to ErrorInternal.
	if claim.GetErrCode(err) != "" {
		return managerErrorFromClaim(err)
	}
	if apierrors.IsAlreadyExists(err) {
		return managererrors.WrapError(managererrors.ErrorConflict, err, "%v", err)
	}
	return managererrors.WrapError(managererrors.ErrorInternal, err, "%v", err)
}

func (i *Infra) DeleteCheckpoint(ctx context.Context, opts infra.DeleteCheckpointOptions) error {
	log := klog.FromContext(ctx).WithValues("checkpointID", opts.CheckpointID, "namespace", opts.Namespace)

	tmpl, cp, err := findCheckpointForDelete(ctx, i.Cache, opts.Namespace, opts.CheckpointID)
	if err != nil {
		log.Error(err, "failed to find checkpoint")
		// Absence stays NotFound so E2B delete remains 204. A cache list failure
		// or a non-NotFound template read must not be reported as a successful delete.
		if errors.Is(err, cache.ErrCheckpointNotFound) || apierrors.IsNotFound(err) {
			return managererrors.NewError(managererrors.ErrorNotFound, "%s", err.Error())
		}
		return managererrors.NewError(managererrors.ErrorInternal, "%s", err.Error())
	}

	if user := opts.User; user != "" && cp.GetAnnotations()[v1alpha1.AnnotationOwner] != user {
		return managererrors.NewError(managererrors.ErrorNotAllowed, "checkpoint %s is not owned by user %s", opts.CheckpointID, user)
	}

	// Legacy data (template is not controlled by the checkpoint): delete the
	// template first so a later retry can still find the checkpoint if this
	// template delete fails. New-shape data omits this step and relies on GC.
	if tmpl != nil && !metav1.IsControlledBy(tmpl, cp) {
		log.Info("template not controlled by checkpoint, deleting explicitly", "template", klog.KObj(tmpl))
		if err := client.IgnoreNotFound(DefaultDeleteSandboxTemplate(ctx, i.Cache.GetClient(), tmpl.Namespace, tmpl.Name)); err != nil {
			log.Error(err, "failed to delete sandbox template")
			return managererrors.NewError(managererrors.ErrorInternal, "%s", err.Error())
		}
	}

	log.Info("deleting checkpoint", "checkpoint", klog.KObj(cp))
	if err := client.IgnoreNotFound(DefaultDeleteCheckpointCR(ctx, i.Cache.GetClient(), cp.Namespace, cp.Name)); err != nil {
		log.Error(err, "failed to delete checkpoint")
		return managererrors.NewError(managererrors.ErrorInternal, "%s", err.Error())
	}

	log.Info("checkpoint deleted successfully")
	return nil
}

func (i *Infra) GetCache() cache.Provider {
	return i.Cache
}

func (i *Infra) NamespaceExists(ctx context.Context, namespace string) (bool, error) {
	if i.Cache == nil {
		return false, managererrors.NewError(managererrors.ErrorUnavailable, "namespace cache unavailable")
	}
	// The first lookup may need to synchronize a lazily registered informer.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var resource corev1.Namespace
	err := i.Cache.GetClient().Get(ctx, client.ObjectKey{Name: namespace}, &resource)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (i *Infra) HasTemplate(ctx context.Context, opts infra.HasTemplateOptions) (bool, error) {
	_, err := i.Cache.PickSandboxSet(ctx, cache.PickSandboxSetOptions{Namespace: opts.Namespace, Name: opts.Name, NoWait: opts.NoWait})
	if errors.Is(err, cache.ErrSandboxSetNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (i *Infra) HasCheckpoint(ctx context.Context, opts infra.HasCheckpointOptions) (bool, error) {
	_, err := i.Cache.GetCheckpoint(ctx, cache.GetCheckpointOptions{Namespace: opts.Namespace, CheckpointID: opts.CheckpointID, NoWait: opts.NoWait})
	if errors.Is(err, cache.ErrCheckpointNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (i *Infra) ListTemplates(ctx context.Context, namespace string) ([]infra.TemplateInfo, error) {
	if i.Cache == nil {
		return nil, managererrors.NewError(managererrors.ErrorUnavailable, "template cache unavailable")
	}
	sandboxSets, err := i.Cache.ListSandboxSets(ctx, cache.ListSandboxSetsOptions{Namespace: namespace})
	if err != nil {
		return nil, err
	}
	out := make([]infra.TemplateInfo, 0, len(sandboxSets))
	for _, sandboxSet := range sandboxSets {
		out = append(out, i.templateInfoOf(ctx, sandboxSet))
	}
	return out, nil
}

func (i *Infra) GetTemplate(ctx context.Context, namespace, name string) (infra.TemplateInfo, error) {
	if i.Cache == nil {
		return infra.TemplateInfo{}, managererrors.NewError(managererrors.ErrorUnavailable, "template cache unavailable")
	}
	template, err := i.Cache.PickSandboxSet(ctx, cache.PickSandboxSetOptions{Namespace: namespace, Name: name})
	if err != nil {
		if errors.Is(err, cache.ErrSandboxSetNotFound) {
			return infra.TemplateInfo{}, managererrors.WrapError(managererrors.ErrorNotFound, err, "template %s not found", name)
		}
		return infra.TemplateInfo{}, managererrors.WrapError(managererrors.ErrorInternal, err, "failed to get template %s: %v", name, err)
	}
	return i.templateInfoOf(ctx, template), nil
}

func (i *Infra) templateInfoOf(ctx context.Context, tmpl *v1alpha1.SandboxSet) infra.TemplateInfo {
	template := tmpl.Spec.Template
	if ref := tmpl.Spec.TemplateRef; template == nil && ref != nil {
		// A missing workload does not remove the pool from the catalog.
		key := client.ObjectKey{Namespace: tmpl.Namespace, Name: ref.Name}
		var version v1alpha1.SandboxTemplate
		err := i.Cache.GetClient().Get(ctx, key, &version)
		log := klog.FromContext(ctx)
		switch {
		case err == nil:
			template = version.Spec.Template
		case apierrors.IsNotFound(err):
			log.V(2).Info("template resources unavailable", "template", key, "err", err)
		default:
			log.Error(err, "failed to read template resources", "template", key)
		}
	}
	return infra.TemplateInfo{
		Namespace:   tmpl.Namespace,
		Name:        tmpl.Name,
		Resources:   templateResources(template),
		CreatedAt:   tmpl.CreationTimestamp.Time,
		Terminating: !tmpl.DeletionTimestamp.IsZero(),
	}
}

// isDeliveredSandboxInstance excludes template build sandboxes from both
// inventory and instance lookup, even if they carry delivery markers.
func isDeliveredSandboxInstance(sbx *v1alpha1.Sandbox) bool {
	return utils.IsSandboxDelivered(sbx) && sandboxtemplate.VersionOwnerReference(sbx) == nil
}

func (i *Infra) SelectSandboxes(ctx context.Context, opts infra.SelectSandboxesOptions) ([]infra.Sandbox, error) {
	objects, err := i.Cache.ListSandboxes(ctx, cache.ListSandboxesOptions{
		Namespace: opts.Namespace,
		User:      opts.User,
	})
	if err != nil {
		return nil, err
	}
	// Detect conflicts within this scoped read before filtering or pagination
	// in Manager can hide one of the two instances.
	byID := make(map[string]*v1alpha1.Sandbox, len(objects))
	sandboxes := make([]infra.Sandbox, 0, len(objects))
	for _, obj := range objects {
		if !isDeliveredSandboxInstance(obj) {
			continue
		}
		id := sandboxid.Resolve(obj)
		if previous := byID[id]; previous != nil {
			if err := claim.VerifySandboxIdentity(previous, obj); err != nil {
				klog.FromContext(ctx).Error(err, "conflicting sandbox ID in list",
					"sandboxID", id,
					"firstSandbox", klog.KObj(previous), "firstUID", previous.UID,
					"secondSandbox", klog.KObj(obj), "secondUID", obj.UID)
				return nil, fmt.Errorf("%w: %w", infra.ErrSandboxIDAmbiguous, err)
			}
			continue
		}
		byID[id] = obj
		if !expectations.ResourceVersionExpectationSatisfied(obj) {
			continue
		}
		sandboxes = append(sandboxes, AsSandbox(obj, i.Cache))
	}
	return sandboxes, nil
}

func (i *Infra) SelectSucceededCheckpoints(ctx context.Context, opts infra.SelectSucceededCheckpointsOptions) ([]infra.CheckpointInfo, error) {
	checkpoints, err := i.Cache.ListCheckpoints(ctx, cache.ListCheckpointsOptions{
		Namespace: opts.Namespace,
		User:      opts.User,
	})
	if err != nil {
		return nil, err
	}
	return selectSucceededCheckpoints(checkpoints), nil
}

func selectSucceededCheckpoints(checkpoints []*v1alpha1.Checkpoint) []infra.CheckpointInfo {
	results := make([]infra.CheckpointInfo, 0, len(checkpoints))
	for _, checkpoint := range checkpoints {
		if checkpoint.Status.Phase != v1alpha1.CheckpointSucceeded {
			continue
		}
		// we assume the CheckpointId of a succeeded checkpoint is not empty
		results = append(results, AsCheckpointInfo(checkpoint))
	}
	return results
}

type claimedSandboxLookup struct {
	sandbox              *v1alpha1.Sandbox
	routeResourceVersion string
	hasRoute             bool
}

// readClaimedSandbox reads the informer cache once and records a hit. When the
// read fails after the caller's context ends, the caller's context error takes
// precedence over the cache error.
func (i *Infra) readClaimedSandbox(ctx context.Context, opts infra.GetSandboxOptions, lookup *claimedSandboxLookup) error {
	got, err := i.Cache.GetClaimedSandbox(ctx, cache.GetClaimedSandboxOptions{Namespace: opts.Namespace, SandboxID: opts.SandboxID})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if sandboxobservation.IsReservedFailedSandbox(got.Labels) {
		return fmt.Errorf("%w: sandbox %s is reserved after failure", infra.ErrSandboxNotFound, opts.SandboxID)
	}
	lookup.sandbox = got
	lookup.observeRoute(i.Routes, opts)
	return nil
}

// lookupSandbox reads the informer cache once. A confirmed ID conflict fails
// immediately. A real miss returns immediately unless an existing route says
// cache propagation may still be in progress.
// Other initial cache errors get one delayed retry through pollClaimedSandbox.
// A retained route keeps polling until the cache observes the Sandbox or the
// caller's context ends.
func (i *Infra) lookupSandbox(ctx context.Context, opts infra.GetSandboxOptions) (claimedSandboxLookup, error) {
	var lookup claimedSandboxLookup
	err := i.readClaimedSandbox(ctx, opts, &lookup)
	if err == nil || errors.Is(err, cache.ErrSandboxIDAmbiguous) || errors.Is(err, infra.ErrSandboxNotFound) {
		return lookup, err
	}
	if errors.Is(err, cache.ErrSandboxNotFound) && !lookup.observeRoute(i.Routes, opts) {
		return lookup, err
	}
	return i.pollClaimedSandbox(ctx, opts, lookup)
}

// pollClaimedSandbox retries the informer cache until a claimed Sandbox is
// found, a definitive miss or other error is returned, or ctx is done. The
// first retry waits for RetryInterval so the initial cache read is never
// immediately duplicated.
func (i *Infra) pollClaimedSandbox(ctx context.Context, opts infra.GetSandboxOptions, lookup claimedSandboxLookup) (claimedSandboxLookup, error) {
	err := wait.PollUntilContextCancel(ctx, RetryInterval, false, func(pollCtx context.Context) (bool, error) {
		err := i.readClaimedSandbox(pollCtx, opts, &lookup)
		if err == nil {
			return true, nil
		}
		if errors.Is(err, cache.ErrSandboxNotFound) {
			if lookup.observeRoute(i.Routes, opts) {
				return false, nil
			}
			return false, err
		}
		return false, err
	})
	return lookup, err
}

// observeRoute retains the newest route resourceVersion seen during lookup.
// A route disappearing while the informer catches up must not erase evidence
// that the cache-hit object is stale.
func (l *claimedSandboxLookup) observeRoute(reader sandboxroute.Reader, opts infra.GetSandboxOptions) bool {
	if reader == nil {
		return l.hasRoute
	}
	route, ok := reader.LoadRoute(opts.SandboxID)
	if !ok {
		return l.hasRoute
	}
	// Only an in-scope user route can justify waiting on a miss. On a hit,
	// retain version evidence even if the cached owner is stale.
	if l.sandbox == nil && (route.Owner == "" || route.TemplateBuild ||
		(opts.Namespace != "" && route.Namespace != opts.Namespace) ||
		(opts.User != "" && route.Owner != opts.User)) {
		return false
	}
	if !l.hasRoute || expectations.IsResourceVersionStrictlyNewer(l.routeResourceVersion, route.ResourceVersion) {
		l.routeResourceVersion = route.ResourceVersion
		l.hasRoute = true
	}
	return true
}

// isSandboxStale reports whether the cache-hit Sandbox should be refreshed via
// the APIReader fallback. It is only called after lookupSandbox returns a
// cache-hit Sandbox and emits fallback metrics and debug logging internally
// when it returns true.
func isSandboxStale(ctx context.Context, lookup claimedSandboxLookup) bool {
	cacheRV := lookup.sandbox.GetResourceVersion()
	var reason string
	switch {
	case !expectations.ResourceVersionExpectationSatisfied(lookup.sandbox):
		reason = fallbackReasonRVExpectation
	case lookup.hasRoute &&
		lookup.routeResourceVersion != "" &&
		expectations.IsResourceVersionStrictlyNewer(cacheRV, lookup.routeResourceVersion):
		reason = fallbackReasonCacheLagging
	default:
	}
	if reason != "" {
		klog.FromContext(ctx).V(logs.DebugLogLevel).Info("informer cache result requires APIReader fallback",
			"sandbox", klog.KObj(lookup.sandbox), "reason", reason,
			"routeRV", lookup.routeResourceVersion, "cacheRV", cacheRV)
		sandboxFallbackTotal.WithLabelValues(lookup.sandbox.Namespace, reason).Inc()
		return true
	}
	return false
}

func (i *Infra) getSandboxFromAPIReader(ctx context.Context, original *v1alpha1.Sandbox, sandboxID string) (*v1alpha1.Sandbox, error) {
	fresh := &v1alpha1.Sandbox{}
	if err := i.APIReader.Get(ctx, client.ObjectKeyFromObject(original), fresh); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: %s", cache.ErrSandboxNotFound, sandboxID)
		}
		return nil, err
	}
	if !isDeliveredSandboxInstance(fresh) || sandboxid.Resolve(fresh) != sandboxID || sandboxobservation.IsReservedFailedSandbox(fresh.Labels) {
		return nil, fmt.Errorf("%w: %s", cache.ErrSandboxNotFound, sandboxID)
	}
	if err := claim.VerifySandboxIdentity(original, fresh); err != nil {
		return nil, err
	}
	return fresh, nil
}

// GetSandbox returns a claimed Sandbox, preferring the informer cache and
// falling back to the APIReader when the cache lags.
//
// A cache miss never falls back to the APIReader because it has no unambiguous
// object key. A route observed with the miss is only a propagation signal: it
// enables polling until the cache hits or the caller's context ends.
func (i *Infra) GetSandbox(ctx context.Context, opts infra.GetSandboxOptions) (infra.Sandbox, error) {
	sandbox, err := i.getSandboxObservation(ctx, opts)
	if err != nil {
		if errors.Is(err, claim.ErrSandboxIdentityChanged) {
			return nil, fmt.Errorf("%w: %w", infra.ErrSandboxNotFound, err)
		}
		return nil, err
	}
	bound := AsSandbox(sandbox, i.Cache)
	if opts.User != "" && bound.GetOwner() != opts.User {
		return nil, infra.ErrSandboxNotFound
	}
	bound.boundInfra = i
	return bound, nil
}

func (i *Infra) getSandboxObservation(ctx context.Context, opts infra.GetSandboxOptions) (*v1alpha1.Sandbox, error) {
	lookup, err := i.lookupSandbox(ctx, opts)
	if err != nil {
		return nil, wrapGetSandboxError(err)
	}

	if !isSandboxStale(ctx, lookup) {
		if !isDeliveredSandboxInstance(lookup.sandbox) {
			return nil, fmt.Errorf("%w: sandbox %s has not been delivered", infra.ErrSandboxNotFound, opts.SandboxID)
		}
		return lookup.sandbox, nil
	}

	fresh, err := i.getSandboxFromAPIReader(ctx, lookup.sandbox, opts.SandboxID)
	if err != nil {
		return nil, wrapGetSandboxError(err)
	}
	return fresh, nil
}

func wrapGetSandboxError(err error) error {
	switch {
	case errors.Is(err, cache.ErrSandboxNotFound):
		return fmt.Errorf("%w: %w", infra.ErrSandboxNotFound, err)
	case errors.Is(err, cache.ErrSandboxIDAmbiguous):
		return fmt.Errorf("%w: %w", infra.ErrSandboxIDAmbiguous, err)
	}
	return err
}
