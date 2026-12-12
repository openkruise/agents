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
	"maps"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/runtime"

	"go.opentelemetry.io/otel/attribute"
)

var (
	DefaultPostProcessClonedSandbox = postProcessClonedSandbox
	DefaultCreateSandboxTemplate    = createSandboxTemplate
	DefaultCreateCheckpoint         = createCheckpoint
)

// deleteCheckpointLookupBackoff retries GetCheckpoint on delete cache misses
// without waiting for phase=Succeeded. Shorter than utils.CacheBackoff so a
// true NotFound fails in ~3s instead of ~100s.
var deleteCheckpointLookupBackoff = wait.Backoff{
	Duration: 100 * time.Millisecond,
	Factor:   2.0,
	Steps:    5,
	Jitter:   1.1,
}

func ValidateAndInitCloneOptions(opts infra.CloneSandboxOptions) (infra.CloneSandboxOptions, error) {
	if opts.User == "" {
		return infra.CloneSandboxOptions{}, fmt.Errorf("user is required")
	}
	if opts.CheckPointID == "" {
		return infra.CloneSandboxOptions{}, fmt.Errorf("checkpoint id is required")
	}
	if opts.Name != "" && opts.GenerateName != "" {
		return infra.CloneSandboxOptions{}, fmt.Errorf("name and generateName are mutually exclusive")
	}
	if opts.WaitReadyTimeout <= 0 {
		opts.WaitReadyTimeout = consts.DefaultWaitReadyTimeout
	}
	if opts.CloneTimeout <= 0 {
		opts.CloneTimeout = DefaultCloneTimeout
	}
	if opts.ReserveFailedSandboxFor == nil {
		opts.ReserveFailedSandboxFor = ptr.To(claim.DefaultReserveFailedSandboxFor)
	}
	return opts, nil
}

func ValidateAndInitCheckpointOptions(opts infra.CreateCheckpointOptions) infra.CreateCheckpointOptions {
	if opts.WaitSuccessTimeout <= 0 {
		opts.WaitSuccessTimeout = consts.DefaultWaitCheckpointTimeout
	}
	return opts
}

func CloneSandbox(ctx context.Context, opts infra.CloneSandboxOptions, cache infracache.Provider) (cloned infra.Sandbox, metrics CloneAttemptMetrics, err error) {
	ctx, span := tracing.StartManagerSpan(ctx, tracing.SpanInfraCloneSandbox,
		attribute.String(tracing.AttrCloneCheckpointID, opts.CheckPointID),
	)
	// Keep the closure: a direct defer tracing.EndSpan(ctx, span, err) would
	// evaluate err while still nil and record every failure as success.
	defer func() { tracing.EndSpan(ctx, span, err) }()
	log := klog.FromContext(ctx).WithValues("checkpointID", opts.CheckPointID)
	opts.LockString = claim.ChooseLockString(opts.Admission, opts.LockString)
	admitted := false

	select {
	case <-ctx.Done():
		err = ctx.Err()
		return
	default:
	}

	// Step 1: get checkpoint and template from cache or API server
	tmpl, cp, metrics, err := findCheckpointAndTemplateById(ctx, opts, cache, metrics)
	if err != nil {
		return nil, metrics, err
	}
	log = log.WithValues("template", klog.KObj(tmpl), "checkpoint", klog.KObj(cp))

	// Step 2: block on the create rate limiter so a single Infra.createLimiter
	// gates both claim and clone create traffic. Unlike newSandboxFromSandboxSet
	// (which uses Allow() and fails fast with a retriable error), clone blocks
	// here because the lookup above already proved this attempt is worth doing.
	if metrics, err = waitCloneCreateLimiter(ctx, opts, metrics); err != nil {
		return nil, metrics, err
	}

	// Step 3: create new sandbox from checkpoint.
	// Create failures are retriable by product choice: callers prefer a delayed
	// success over a 500. The trade-off is orphan amplification — if a Create
	// timed out on the client side after apiserver had already persisted the
	// CR, the retry produces a second CR that this code path will not see
	// (GenerateName, no IsAlreadyExists signal). Such orphans must be reaped
	// out-of-band (e.g. by a janitor reconciler).
	sbx, initRuntimeOpts, err := prepareSandboxFromCheckpoint(ctx, opts, tmpl, cp, cache)
	if err != nil {
		return nil, metrics, err
	}
	// Resolve the effective CSI mounts once, before any sandbox CR is created:
	// a request-provided CSIMount wins over the annotation restored from the
	// checkpoint. The limit check and the csi-mount step both act on this
	// single resolved result so they can never count different mount sets, and
	// an unparsable or unresolvable config fails fast before create.
	if opts.CSIMount == nil {
		opts.CSIMount, err = runtime.ResolveCSIMountFromAnnotation(ctx, sbx.Sandbox, sbx.Cache.GetClient(), sbx.Cache, sbx.storageRegistry)
		if err != nil {
			return nil, metrics, err
		}
	}
	if err = claim.EnforceCSIMountLimit(opts.CSIMount); err != nil {
		log.Error(err, "CSI mount limit exceeded",
			"limit", claim.CSIMountCountLimit,
			"count", len(opts.CSIMount.MountOptionList))
		return nil, metrics, err
	}
	if opts.Admission != nil && opts.Admission.Acquire != nil {
		if err = opts.Admission.Acquire(ctx, opts.LockString, sbx.GetResource()); err != nil {
			log.Error(err, "failed to acquire sandbox admission", "lockString", opts.LockString)
			return nil, metrics, err
		}
		admitted = true
	}
	sbx, metrics, err = createPreparedSandbox(ctx, opts, sbx, cache, metrics)
	if err != nil {
		if admitted && claim.ShouldReleaseAdmissionAfterLockError(err) {
			claim.ReleaseAdmission(ctx, opts.Admission, opts.LockString)
		}
		if managererrors.GetErrCode(err) == managererrors.ErrorQuotaExceeded || claim.IsSandboxCreateNotAttempted(err) {
			return nil, metrics, err
		}
		if !wait.Interrupted(err) {
			// When the user explicitly specified a name and the sandbox already
			// exists, retrying is pointless — the name collision is deterministic.
			// Return the raw AlreadyExists error so upper layers (api.go) can map
			// it to ErrorConflict instead of ErrorInternal.
			if opts.Name != "" && apierrors.IsAlreadyExists(err) {
				return nil, metrics, err
			}
			err = classifyCreateError(err, "failed to create sandbox from checkpoint")
		}
		return nil, metrics, err
	}
	created := sbx
	defer func() {
		clearFailedSandbox(ctx, created, err, opts.ReserveFailedSandboxFor, opts.Admission, opts.LockString)
		err = cloneErrorAfterCreate(err, opts.Name, created)
	}()
	if opts.TemplateBuild != nil {
		if err = fenceTemplateBuild(ctx, cache.GetClient(), opts.TemplateBuild); err != nil {
			return nil, metrics, err
		}
	}

	// Step 4: wait for sandbox ready
	if metrics, err = cloneWaitSandboxReady(ctx, sbx, opts, cache, metrics); err != nil {
		// Preserve context cancellation / deadline so the outer retry loop can
		// stop instead of treating it as a retriable wrap.
		if !wait.Interrupted(err) {
			err = claim.RetriableError{Message: fmt.Sprintf("failed to wait for sandbox ready: %s", err)}
		}
		return
	}

	// Resolve the per-sandbox runtime transport once for the runtime calls below
	// (re-init handshake and CSI mounts). This MUST run after the wait-ready gate
	// so the cloned sandbox already advertises the capabilities of the pod that
	// actually runs it: a checkpoint does not carry the runtime TLS port
	// annotation, so the clone only gets it when the controller stamps it while
	// creating the pod, and cloneWaitSandboxReady refreshes this object. Resolving
	// any earlier reads a pre-stamp snapshot and silently selects plaintext for a
	// TLS-only runtime. A resolution failure means the sandbox declares the TLS
	// capability while this manager cannot honor it, which is a configuration
	// error: surface it instead of silently downgrading to plaintext.
	rtOpts, rtErr := runtime.TransportOptionsFor(sbx.Sandbox, opts.RuntimeTLSBundle)
	if rtErr != nil {
		log.Error(rtErr, "failed to resolve runtime transport")
		err = rtErr
		return
	}

	// Step 5: re-init runtime
	if metrics, err = cloneReInitRuntime(ctx, sbx, opts, initRuntimeOpts, metrics, rtOpts...); err != nil {
		return
	}

	// Step 6: process security token
	// Issue and propagate the identity-provider security token before performing
	// access-token issuance and CSI mounts, mirroring the claim flow ordering.
	// rtOpts rides along so the credential is delivered over the same transport
	// as the re-init handshake.
	if identity.IsIDTokenRequested(sbx.Sandbox) {
		metrics.SecurityToken, err = identity.ProcessSandboxToken(ctx, cache.GetClient(), sbx.Sandbox, rtOpts...)
		metrics.Total += metrics.SecurityToken
		if err != nil {
			if !wait.Interrupted(err) {
				err = claim.RetriableError{Message: fmt.Sprintf("security token processing failed: %s", err)}
			}
			return
		}
	}

	// Step 7: issue traffic access token
	// Mint a new traffic access token for the cloned sandbox. The token is bound
	// to the clone's identity and stays only on the transient wrapper returned to
	// the API layer; it is never persisted to the Sandbox or Checkpoint.
	if identity.IsAccessTokenRequested(sbx.Sandbox) {
		start := time.Now()
		accessResp, issueErr := identity.IssueSandboxAccessToken(ctx, sbx.Sandbox, identity.TokenOptions{
			RequestedValidity: opts.TrafficAccessTokenValidity,
		})
		metrics.TrafficToken = time.Since(start)
		metrics.Total += metrics.TrafficToken
		if issueErr != nil {
			err = issueErr
			if !wait.Interrupted(err) {
				err = claim.RetriableError{Message: issueErr.Error()}
			}
			return
		}
		sbx.trafficToken = accessResp
	}

	// Step 8: csi mount
	// opts.CSIMount was resolved once before create; only the mount happens here.
	if opts.CSIMount != nil {
		log.Info("starting to perform csi mount")
		metrics.CSIMount, err = traceCSIMounts(ctx, sbx.Sandbox, *opts.CSIMount, rtOpts...)
		metrics.Total += metrics.CSIMount
		if err != nil {
			log.Error(err, "failed to perform csi mount")
			err = fmt.Errorf("failed to perform csi mount: %s", err)
			return
		}
		log.Info("csi mount completed", "cost", metrics.CSIMount)
	}

	cloned = sbx
	return
}

func cloneErrorAfterCreate(err error, name string, created *Sandbox) error {
	// Retrying an exact name after creation can collide with the retained
	// instance or reuse its legacy ID for a new instance. Keep the failure
	// message and remove the retry marker so the outer loop stops.
	var retriable claim.RetriableError
	if name != "" && created.GetLabels()[sandboxid.LabelKey] == "" && errors.As(err, &retriable) {
		return errors.New(err.Error())
	}
	return err
}

// findCheckpointAndTemplateById resolves a published Build artifact or a legacy checkpoint and its companion template.
func findCheckpointAndTemplateById(ctx context.Context, opts infra.CloneSandboxOptions, cache infracache.Provider, metrics CloneAttemptMetrics) (*v1alpha1.SandboxTemplate, *v1alpha1.Checkpoint, CloneAttemptMetrics, error) {
	log := klog.FromContext(ctx).WithValues("checkpointID", opts.CheckPointID, "step", "1.findCheckpointAndTemplate")
	start := time.Now()

	if opts.TemplateBuild != nil {
		// Ready Versions publish the exact Checkpoint resource name. Avoid the
		// legacy backend-ID lookup and its long wait for a pending checkpoint.
		build := opts.TemplateBuild
		if opts.Namespace != build.Namespace || opts.CheckPointID != build.CheckpointID || build.CheckpointID == "" {
			return nil, nil, metrics, managererrors.NewError(managererrors.ErrorBadRequest, "clone options do not match the resolved template Build")
		}
		c := cache.GetClient()
		version, err := getPinnedReadyVersion(ctx, c, build)
		if err != nil {
			return nil, nil, metrics, err
		}
		cp := &v1alpha1.Checkpoint{}
		key := client.ObjectKey{Namespace: version.Namespace, Name: version.Status.Artifacts[0].Name}
		err = c.Get(ctx, key, cp)
		if apierrors.IsNotFound(err) && !opts.SkipWaitCheckpoint {
			err = wait.ExponentialBackoffWithContext(ctx, templateCacheBackoff, func(ctx context.Context) (bool, error) {
				getErr := c.Get(ctx, key, cp)
				return getErr == nil, client.IgnoreNotFound(getErr)
			})
			if wait.Interrupted(err) && ctx.Err() == nil {
				err = apierrors.NewNotFound(v1alpha1.GroupVersion.WithResource("checkpoints").GroupResource(), key.Name)
			}
		}
		if err != nil {
			return nil, nil, metrics, templateError(err, "get template build checkpoint %s", key.Name)
		}
		if err := validateTemplateBuildCheckpoint(version, build, cp); err != nil {
			return nil, nil, metrics, err
		}
		metrics.GetTemplate = time.Since(start)
		metrics.Total += metrics.GetTemplate
		log.Info("template build checkpoint found", "buildID", build.BuildID, "template", klog.KObj(version), "checkpoint", klog.KObj(cp), "cost", metrics.GetTemplate)
		return version, cp, metrics, nil
	}

	// Try to get checkpoint from cache first
	var checkpoint *v1alpha1.Checkpoint
	retryFunc := utils.RetryIfContextNotCanceled(ctx)
	err := retry.OnError(utils.CacheBackoff, func(err error) bool {
		return !opts.SkipWaitCheckpoint && retryFunc(err)
	}, func() error {
		cp, err := cache.GetCheckpoint(ctx, infracache.GetCheckpointOptions{Namespace: opts.Namespace, CheckpointID: opts.CheckPointID})
		if err != nil {
			return err
		}
		checkpoint = cp
		return nil
	})
	if err != nil {
		log.Error(err, "checkpoint not found in cache")
		return nil, nil, metrics, err
	}

	// Legacy checkpoints have a companion SandboxTemplate of the same name.
	key := client.ObjectKey{Namespace: checkpoint.Namespace, Name: checkpoint.Name}
	template := &v1alpha1.SandboxTemplate{}
	if err = utils.GetFromInformerOrApiServer(ctx, template, key, cache.GetClient(), cache.GetAPIReader()); err != nil {
		log.Error(err, "failed to get sandbox template", "key", key)
		return nil, nil, metrics, err
	}

	metrics.GetTemplate = time.Since(start)
	metrics.Total += metrics.GetTemplate
	log.Info("checkpoint and template found", "cost", metrics.GetTemplate, "template", klog.KObj(template), "checkpoint", klog.KObj(checkpoint))
	return template, checkpoint, metrics, nil
}

// findCheckpointForDelete locates a checkpoint by status.checkpointId for
// deletion. Unlike findCheckpointAndTemplateById it retries cache misses
// briefly and tolerates a missing SandboxTemplate.
func findCheckpointForDelete(ctx context.Context, cache infracache.Provider, namespace, checkpointID string) (*v1alpha1.SandboxTemplate, *v1alpha1.Checkpoint, error) {
	log := klog.FromContext(ctx).WithValues("checkpointID", checkpointID, "namespace", namespace)
	var checkpoint *v1alpha1.Checkpoint
	retryFunc := utils.RetryIfContextNotCanceled(ctx)
	err := retry.OnError(deleteCheckpointLookupBackoff, retryFunc, func() error {
		cp, err := cache.GetCheckpoint(ctx, infracache.GetCheckpointOptions{Namespace: namespace, CheckpointID: checkpointID})
		if err != nil {
			return err
		}
		checkpoint = cp
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	key := client.ObjectKey{Namespace: checkpoint.Namespace, Name: checkpoint.Name}
	template := &v1alpha1.SandboxTemplate{}
	err = utils.GetFromInformerOrApiServer(ctx, template, key, cache.GetClient(), cache.GetAPIReader())
	if apierrors.IsNotFound(err) {
		log.Info("sandbox template missing; deleting checkpoint only", "key", key)
		return nil, checkpoint, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return template, checkpoint, nil
}

// waitCloneCreateLimiter blocks on opts.CreateLimiter (when set) and records
// the wait cost in metrics so callers see it under metrics.Wait / metrics.Total.
// The limiter itself is the same Infra.createLimiter used by
// newSandboxFromSandboxSet, so claim and clone share one rate-limit choke
// point; the gating style differs (blocking Wait here vs non-blocking Allow
// there) and callers should not assume identical back-pressure semantics.
func waitCloneCreateLimiter(ctx context.Context, opts infra.CloneSandboxOptions, metrics CloneAttemptMetrics) (CloneAttemptMetrics, error) {
	if opts.CreateLimiter == nil {
		return metrics, nil
	}
	log := klog.FromContext(ctx).WithValues("checkpointID", opts.CheckPointID, "step", "2.waitCreateLimiter")
	log.Info("waiting for create sandbox limiter")
	start := time.Now()
	waitErr := opts.CreateLimiter.Wait(ctx)
	cost := time.Since(start)
	metrics.Wait += cost
	metrics.Total += cost
	if waitErr != nil {
		// rate.Limiter.Wait can return its own "rate: Wait(n=1) would exceed
		// context deadline" sentinel when, at the moment Wait inspected the
		// context, the wall-clock had already passed ctx.Deadline() but
		// ctx.Done() was not yet observable. That is the same outcome as a
		// plain deadline expiry, just surfaced through a different branch in
		// the limiter. Normalize it so callers (and wait.Interrupted in the
		// outer retry loop) always see the canonical context error and tests
		// do not depend on which branch the runtime happens to pick.
		if !errors.Is(waitErr, context.Canceled) && !errors.Is(waitErr, context.DeadlineExceeded) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				waitErr = ctxErr
			} else if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
				waitErr = context.DeadlineExceeded
			}
		}
		log.Error(waitErr, "failed to wait create sandbox limiter")
		return metrics, waitErr
	}
	log.Info("create sandbox limiter waited", "cost", cost)
	return metrics, nil
}

func prepareSandboxFromCheckpoint(ctx context.Context, opts infra.CloneSandboxOptions, tmpl *v1alpha1.SandboxTemplate, cp *v1alpha1.Checkpoint, cache infracache.Provider) (*Sandbox, *config.InitRuntimeOptions, error) {
	log := klog.FromContext(ctx).WithValues("checkpointID", opts.CheckPointID, "step", "3.prepareSandboxFromCheckpoint")
	var initRuntimeOpts *config.InitRuntimeOptions
	if opts.InitRuntime != nil {
		override := *opts.InitRuntime
		initRuntimeOpts = &override
	} else if sandboxtemplate.VersionOwnerReference(cp) == nil {
		// Keep legacy snapshot initialization, but never replay a Build uploader's
		// runtime credentials into a delivered Sandbox.
		var err error
		initRuntimeOpts, err = runtime.GetInitRuntimeRequest(cp)
		if err != nil {
			log.Error(err, "failed to get init runtime request")
			return nil, nil, err
		}
		if initRuntimeOpts != nil {
			initRuntimeOpts.AccessToken = config.NewDefaultAccessToken()
		}
	}
	sbx, err := newSandboxFromTemplate(opts, tmpl, cache)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to modify cloned sandbox: %w", err)
	}
	if initRuntimeOpts != nil {
		marshaled, err := json.Marshal(initRuntimeOpts) // #nosec G117 -- the init annotation is the designated persistence for the envd token, same as claim
		if err != nil {
			return nil, nil, fmt.Errorf("failed to marshal init runtime request: %w", err)
		}
		sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken] = initRuntimeOpts.AccessToken
		sbx.Annotations[v1alpha1.AnnotationInitRuntimeRequest] = string(marshaled)
	} else {
		sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken] = config.NewDefaultAccessToken()
	}
	requestJWTAuth, requestJWTAuthProvided := sbx.Annotations[identity.AnnotationEnableJwtAuth]
	RestoreAnnotationsFromCheckpoint(cp, sbx.Sandbox)
	// Explicit clone settings take precedence over values restored from the checkpoint.
	if requestJWTAuthProvided {
		sbx.Annotations[identity.AnnotationEnableJwtAuth] = requestJWTAuth
	}
	// When the clone request explicitly provides CSI mount configs, they take
	// precedence over the csi-volume-config restored from the checkpoint. This
	// keeps the persisted annotation consistent with the mount performed in the
	// csi-mount step, so later re-mounts (resume / in-place update / pod
	// recreation) reuse the user-provided config instead of the checkpoint one.
	if opts.CSIMount != nil && opts.CSIMount.MountOptionListRaw != "" {
		sbx.Annotations[v1alpha1.AnnotationCSIVolumeConfig] = opts.CSIMount.MountOptionListRaw
	}
	DefaultPostProcessClonedSandbox(sbx.Sandbox)
	delete(sbx.Labels, v1alpha1.LabelSandboxClaimMethod)
	return sbx, initRuntimeOpts, nil
}

func createPreparedSandbox(ctx context.Context, opts infra.CloneSandboxOptions, sbx *Sandbox, cache infracache.Provider, metrics CloneAttemptMetrics) (*Sandbox, CloneAttemptMetrics, error) {
	if opts.TemplateBuild != nil {
		if err := fenceTemplateBuild(ctx, cache.GetClient(), opts.TemplateBuild); err != nil {
			return nil, metrics, claim.MarkSandboxCreateNotAttempted(err)
		}
	}
	log := klog.FromContext(ctx).WithValues("checkpointID", opts.CheckPointID, "step", "3.createSandboxFromCheckpoint")
	start := time.Now()
	log.Info("creating new sandbox from checkpoint")
	created, err := DefaultCreateSandbox(ctx, sbx.Sandbox, cache.GetClient())
	if err != nil {
		log.Error(err, "failed to create sandbox")
		return nil, metrics, err
	}
	sbx.Sandbox = created
	log = log.WithValues("sandbox", klog.KObj(sbx))
	metrics.CreateSandbox = time.Since(start)
	metrics.Total += metrics.CreateSandbox
	log.Info("sandbox created, waiting it ready", "cost", metrics.CreateSandbox)
	return sbx, metrics, nil
}

// cloneWaitSandboxReady waits for the sandbox to be ready
func cloneWaitSandboxReady(ctx context.Context, sbx *Sandbox, opts infra.CloneSandboxOptions, cache infracache.Provider, metrics CloneAttemptMetrics) (CloneAttemptMetrics, error) {
	log := klog.FromContext(ctx).WithValues("checkpointID", opts.CheckPointID, "step", "4.waitSandboxReady")
	var err error
	var creation *infra.SandboxCreationResult
	metrics.WaitReady, creation, err = waitForSandboxReady(ctx, sbx, opts.WaitReadyTimeout, cache, true)
	if creation != nil {
		metrics.CreationResults = append(metrics.CreationResults, *creation)
	}
	metrics.Total += metrics.WaitReady
	if err != nil {
		log.Error(err, "failed to wait sandbox ready", "cost", metrics.WaitReady)
		return metrics, err
	}
	return metrics, nil
}

// cloneReInitRuntime re-initializes the runtime if needed
func cloneReInitRuntime(ctx context.Context, sbx *Sandbox, opts infra.CloneSandboxOptions, initRuntimeOpts *config.InitRuntimeOptions, metrics CloneAttemptMetrics, rtOpts ...runtime.Option) (CloneAttemptMetrics, error) {
	log := klog.FromContext(ctx).WithValues("checkpointID", opts.CheckPointID, "step", "5.reInitRuntime")
	if initRuntimeOpts == nil {
		return metrics, nil
	}
	log.Info("re-init runtime")
	var err error
	metrics.InitRuntime, err = runtime.InitRuntime(ctx, sbx.Sandbox, *initRuntimeOpts, sbx.refreshFunc(), rtOpts...)
	metrics.Total += metrics.InitRuntime
	if err != nil {
		log.Error(err, "failed to init runtime")
		if wait.Interrupted(err) {
			return metrics, err
		}
		var apiErr *runtime.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized {
			// A 401 against the rotated token is deterministic: envd still
			// holds the source token. Keep it terminal so retries do not
			// amplify orphaned clones.
			return metrics, fmt.Errorf("failed to init runtime: %w", err)
		}
		return metrics, claim.RetriableError{Message: fmt.Sprintf("failed to init runtime: %s", err)}
	}
	return metrics, nil
}

func pauseResumeLifecycle(lifecycle *v1alpha1.SandboxLifecycle) *v1alpha1.SandboxLifecycle {
	if lifecycle == nil || (lifecycle.PrePause == nil && lifecycle.PostResume == nil) {
		return nil
	}
	return &v1alpha1.SandboxLifecycle{
		PrePause:   lifecycle.PrePause.DeepCopy(),
		PostResume: lifecycle.PostResume.DeepCopy(),
	}
}

// stripPodIdentityLabels drops controller-owned pod identity labels from a pod
// template. They describe the sandbox a template was captured from, so neither a
// checkpoint nor a clone may carry them: the sandbox controller stamps the
// target's own identity when it creates the Pod. A nil template is a no-op.
func stripPodIdentityLabels(tmpl *corev1.PodTemplateSpec) {
	if tmpl == nil {
		return
	}
	for k := range tmpl.Labels {
		if v1alpha1.IsPodIdentityLabel(k) {
			delete(tmpl.Labels, k)
		}
	}
}

// newSandboxFromTemplate returns a Sandbox object whose annotations and labels are not nil.
func newSandboxFromTemplate(opts infra.CloneSandboxOptions, tmpl *v1alpha1.SandboxTemplate, cache infracache.Provider) (*Sandbox, error) {
	tmplCopy := tmpl.DeepCopy()
	// Drop controller-owned pod identity labels inherited from the checkpointed
	// template: they describe the source sandbox, not this clone, and an older
	// server could persist an unresolved (empty) sandbox name there. The
	// sandbox controller stamps the clone's own identity when creating the Pod.
	stripPodIdentityLabels(tmplCopy.Spec.Template)
	meta := metav1.ObjectMeta{
		Namespace:   tmplCopy.Namespace,
		Labels:      map[string]string{},
		Annotations: map[string]string{},
	}
	if opts.TemplateBuild != nil {
		meta.Labels = maps.Clone(tmplCopy.Labels)
		delete(meta.Labels, v1alpha1.LabelTemplateName)
	}
	switch {
	case opts.Name != "":
		meta.Name = opts.Name
	case opts.GenerateName != "":
		meta.GenerateName = opts.GenerateName
	case opts.TemplateBuild != nil:
		meta.GenerateName = "sbx-" + strings.TrimPrefix(opts.TemplateBuild.BuildID, sandboxtemplate.BuildIDPrefix) + "-"
	default:
		// Use checkpoint id as the prefix to avoid name length explosion caused by repeated checkpoints.
		meta.GenerateName = opts.CheckPointID + "-"
	}
	sbx := AsSandbox(&v1alpha1.Sandbox{
		ObjectMeta: meta,
		Spec: v1alpha1.SandboxSpec{
			PersistentContents: tmplCopy.Spec.PersistentContents,
			Runtimes:           tmplCopy.Spec.Runtimes,
			// Pause behavior travels with the template. A clone that dropped these
			// would keep running forever while its source sandbox auto-pauses, so
			// every field the template carries about pausing is copied here.
			PauseStrategy:   tmplCopy.Spec.PauseStrategy,
			Probes:          tmplCopy.Spec.Probes,
			AutoPausePolicy: tmplCopy.Spec.AutoPausePolicy,
			Lifecycle:       tmplCopy.Spec.Lifecycle,
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
				Template:             tmplCopy.Spec.Template,
				VolumeClaimTemplates: tmplCopy.Spec.VolumeClaimTemplates,
			},
		},
	}, cache)
	if opts.Modifier != nil {
		if err := opts.Modifier(sbx); err != nil {
			return nil, claim.TerminalMutationError{Stage: "modifier", Err: err}
		}
	}
	setMemoryPersistence(sbx, opts.MemoryPersistence)
	labels := sbx.GetLabels()
	delete(labels, v1alpha1.LabelSandboxClaimMethod)
	labels[v1alpha1.LabelSandboxTemplate] = tmplCopy.Name
	if opts.TemplateBuild != nil {
		labels[v1alpha1.LabelSandboxTemplate] = opts.TemplateBuild.Name
	}
	labels[v1alpha1.LabelSandboxIsClaimed] = v1alpha1.True
	// A clone is delivered straight to its caller, so the cloning control plane owns
	// the new instance and exposes its operation metrics.
	labels[v1alpha1.LabelSandboxSource] = ControlPlaneSourceOrDefault(opts.ControlPlaneSource)
	sbx.SetLabels(labels)

	annotations := sbx.GetAnnotations()
	annotations[v1alpha1.AnnotationOwner] = opts.User
	annotations[v1alpha1.AnnotationLock] = opts.LockString
	annotations[v1alpha1.AnnotationClaimTime] = time.Now().Format(time.RFC3339)
	if opts.CheckPointID != "" {
		annotations[v1alpha1.AnnotationRestoreFrom] = opts.CheckPointID
	}
	sbx.SetAnnotations(annotations)

	return sbx, nil
}

func postProcessClonedSandbox(*v1alpha1.Sandbox) {}

func createSandboxTemplate(ctx context.Context, c client.Client, tmpl *v1alpha1.SandboxTemplate) (*v1alpha1.SandboxTemplate, error) {
	if err := c.Create(ctx, tmpl); err != nil {
		return nil, err
	}
	return tmpl, nil
}

func createCheckpoint(ctx context.Context, c client.Client, cp *v1alpha1.Checkpoint) (*v1alpha1.Checkpoint, error) {
	// Inject trace context into annotations so the checkpoint-controller
	// can establish parent-child span relationship.
	cp.Annotations = tracing.InjectTraceContext(ctx, cp.Annotations)
	if err := c.Create(ctx, cp); err != nil {
		return nil, err
	}
	return cp, nil
}

// CreateCheckpoint returns a ready checkpoint ID on success. Any error after
// creation submits deletion before returning; cleanup failures are included in err.
func CreateCheckpoint(ctx context.Context, sbx *v1alpha1.Sandbox, cache infracache.Provider, opts infra.CreateCheckpointOptions) (checkpointID string, err error) {
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(sbx))
	// Resolve the identity from the passed-in CR before any refresh so the
	// checkpoint records the point-in-time identity the caller referenced.
	sandboxID := sandboxid.Resolve(sbx)

	// Step 1: Build the Checkpoint with GenerateName. The Checkpoint is the new
	// owner of the SandboxTemplate; it carries no OwnerReferences itself.

	// Labels are for manual selection by users with kubectl.
	cpLabels := map[string]string{
		v1alpha1.AnnotationOwner:           sbx.Annotations[v1alpha1.AnnotationOwner],
		v1alpha1.CheckpointLabelSandboxUID: string(sbx.UID),
	}
	// The name label is written only to keep existing selectors working; new
	// consumers should select by CheckpointLabelSandboxUID, which is always a
	// valid label value. A sandbox name is not bounded by the 63-character
	// label-value limit, so it is skipped when too long rather than making the
	// whole Checkpoint invalid.
	if len(validation.IsValidLabelValue(sbx.Name)) == 0 {
		cpLabels[v1alpha1.CheckpointLabelSandboxName] = sbx.Name
	}
	cp := &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: sbx.Name + "-",
			Namespace:    sbx.Namespace,
			Annotations: map[string]string{
				v1alpha1.AnnotationInitRuntimeRequest: sbx.Annotations[v1alpha1.AnnotationInitRuntimeRequest],
				v1alpha1.AnnotationOwner:              sbx.Annotations[v1alpha1.AnnotationOwner],
				v1alpha1.AnnotationSandboxID:          sandboxID,
			},
			Labels: cpLabels,
		},
		Spec: v1alpha1.CheckpointSpec{
			PodName:          ptr.To(sbx.Name),
			KeepRunning:      opts.KeepRunning,
			TtlAfterFinished: opts.TTL,
		},
	}
	if len(opts.PersistentContents) > 0 {
		cp.Spec.PersistentContents = opts.PersistentContents
	} else {
		// Source falls back to the Sandbox itself (the same data the
		// SandboxTemplate would copy from), filtered to the persistent-content
		// values the Checkpoint understands.
		for _, pc := range sbx.Spec.PersistentContents {
			if pc == v1alpha1.CheckpointPersistentContentFilesystem || pc == v1alpha1.CheckpointPersistentContentMemory {
				cp.Spec.PersistentContents = append(cp.Spec.PersistentContents, pc)
			}
		}
	}
	// Propagate sandbox annotations (e.g., csi mount config) to the Checkpoint
	// before creation.
	PropagateAnnotationsToCheckpoint(sbx, cp)
	log.Info("creating checkpoint")
	cp, err = DefaultCreateCheckpoint(ctx, cache.GetClient(), cp)
	if err != nil {
		log.Error(err, "failed to create checkpoint")
		return "", fmt.Errorf("failed to create checkpoint: %w", err)
	}
	log = log.WithValues("checkpoint", klog.KObj(cp))
	log.Info("checkpoint created")
	defer func() {
		if err != nil {
			if cleanupErr := cleanupAbandonedCheckpoint(ctx, cache.GetClient(), cp.Namespace, cp.Name); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("failed to delete abandoned checkpoint %s/%s: %w", cp.Namespace, cp.Name, cleanupErr))
			}
		}
	}()

	// Step 2: Build the SandboxTemplate with the Checkpoint's name and an
	// OwnerReference pointing back at the Checkpoint, so deletion of the
	// Checkpoint cascades to the SandboxTemplate via Kubernetes GC.
	// The template must not retain the source pod's identity labels: they name
	// the sandbox the checkpoint was taken from (an older server could even have
	// persisted an unresolved, empty name), so a clone materialized from this
	// template would start out with a foreign identity until the sandbox
	// controller stamped its own. The labels are stripped on a deep copy because
	// sbx usually comes from an informer cache that may be read without deep
	// copying.
	podTemplate := sbx.Spec.Template.DeepCopy()
	stripPodIdentityLabels(podTemplate)
	tmpl := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cp.Name,
			Namespace: sbx.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion:         v1alpha1.CheckpointControllerKind.GroupVersion().String(),
					Kind:               v1alpha1.CheckpointControllerKind.Kind,
					Name:               cp.Name,
					UID:                cp.UID,
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				},
			},
		},
		Spec: v1alpha1.SandboxTemplateSpec{
			PersistentContents:   sbx.Spec.PersistentContents,
			Template:             podTemplate,
			VolumeClaimTemplates: sbx.Spec.VolumeClaimTemplates,
			Runtimes:             sbx.Spec.Runtimes,
			PauseStrategy:        sbx.Spec.PauseStrategy,
			// The probes and the policy that reads them must be recorded together:
			// an AutoPausePolicy names a probe, so a template holding the policy
			// without the probe would produce clones whose rules can never fire.
			Probes:          sbx.Spec.Probes,
			AutoPausePolicy: sbx.Spec.AutoPausePolicy,
			Lifecycle:       pauseResumeLifecycle(sbx.Spec.Lifecycle),
		},
	}
	log.Info("creating sandbox template")
	tmpl, err = DefaultCreateSandboxTemplate(ctx, cache.GetClient(), tmpl)
	if err != nil {
		log.Error(err, "failed to create sandbox template")
		return "", fmt.Errorf("failed to create sandbox template: %w", err)
	}
	log = log.WithValues("template", klog.KObj(tmpl))
	log.Info("template created")

	// Step 3: Wait for the Checkpoint to reach Succeeded.
	waitCtx, waitSpan := tracing.StartManagerSpan(ctx, tracing.SpanManagerWaitForCheckpoint,
		attribute.String(tracing.AttrCheckpointName, cp.Name),
	)
	err = cache.NewCheckpointTask(waitCtx, cp).Wait(opts.WaitSuccessTimeout)
	tracing.EndSpan(waitCtx, waitSpan, err)
	if err != nil {
		log.Error(err, "checkpoint wait failed")
		var waitErr *cacheutils.WaitNotSatisfiedError
		if errors.As(err, &waitErr) {
			return "", managererrors.WrapError(managererrors.ErrorInternal, err, "timed out after %s waiting for the checkpoint of sandbox %s. Check the sandbox status before retrying", waitErr.Timeout, sandboxid.Resolve(sbx))
		}
		return "", fmt.Errorf("failed to wait checkpoint ready: %w", err)
	}
	fresh := &v1alpha1.Checkpoint{}
	if err = cache.GetClient().Get(ctx, client.ObjectKeyFromObject(cp), fresh); err != nil {
		log.Error(err, "failed to refresh checkpoint after wait")
		return "", fmt.Errorf("failed to refresh checkpoint: %w", err)
	}
	if fresh.DeletionTimestamp != nil || fresh.Status.Phase != v1alpha1.CheckpointSucceeded || fresh.Status.CheckpointId == "" {
		return "", fmt.Errorf("checkpoint %s/%s is not ready after wait", fresh.Namespace, fresh.Name)
	}
	if err = patchCheckpointIDLabel(ctx, cache.GetClient(), fresh); err != nil {
		log.Error(err, "failed to patch checkpoint ID label, continuing", "checkpointID", fresh.Status.CheckpointId)
	}
	log.Info("checkpoint ready", "checkpointID", fresh.Status.CheckpointId)
	return fresh.Status.CheckpointId, nil
}

// cleanupAbandonedCheckpoint submits deletion after a failed creation request,
// even if the request context has expired. Retries span DefaultCleanupTimeout so
// a transient API failure within that budget still submits deletion.
// The SandboxTemplate is garbage-collected via the Checkpoint ownerRef; physical
// deletion may still wait for finalizers.
func cleanupAbandonedCheckpoint(ctx context.Context, c client.Client, namespace, name string) error {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), claim.DefaultCleanupTimeout)
	defer cancel()
	log := klog.FromContext(cleanupCtx).WithValues("checkpoint", klog.KRef(namespace, name))
	var lastErr error
	err := wait.PollUntilContextCancel(cleanupCtx, time.Second, true, func(ctx context.Context) (bool, error) {
		lastErr = client.IgnoreNotFound(DefaultDeleteCheckpointCR(ctx, c, namespace, name))
		if lastErr != nil {
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		if lastErr != nil {
			err = lastErr
		}
		log.Error(err, "failed to delete abandoned checkpoint")
		return err
	}
	log.Info("abandoned checkpoint deletion submitted")
	return nil
}

// patchCheckpointIDLabel mirrors status.checkpointId into a label so operators
// can select the Checkpoint with kubectl. cp may share its Labels map with the
// informer store (cache reads run with UnsafeDisableDeepCopy), so the mutation
// is applied to a deep copy and cp only serves as the patch base.
func patchCheckpointIDLabel(ctx context.Context, c client.Client, cp *v1alpha1.Checkpoint) error {
	checkpointID := cp.Status.CheckpointId
	if checkpointID == "" {
		return nil
	}
	mutated := cp.DeepCopy()
	if mutated.Labels == nil {
		mutated.Labels = make(map[string]string)
	}
	mutated.Labels[v1alpha1.CheckpointLabelID] = checkpointID
	return retry.OnError(retry.DefaultBackoff, utils.RetryIfContextNotCanceled(ctx), func() error {
		return c.Patch(ctx, mutated, client.MergeFrom(cp))
	})
}

func AsCheckpointInfo(cp *v1alpha1.Checkpoint) infra.CheckpointInfo {
	return infra.CheckpointInfo{
		Name:              cp.Name,
		Namespace:         cp.Namespace,
		Phase:             string(cp.Status.Phase),
		CheckpointID:      cp.Status.CheckpointId,
		SandboxID:         cp.Annotations[v1alpha1.AnnotationSandboxID],
		CreationTimestamp: cp.CreationTimestamp.Format(time.RFC3339),
	}
}
