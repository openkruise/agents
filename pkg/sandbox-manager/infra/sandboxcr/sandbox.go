/*
Copyright 2025 The Kruise Authors.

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
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxroute"
	crroute "github.com/openkruise/agents/pkg/sandboxroute/projection"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/logs"
	"github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/pkg/utils/timeout"

	"go.opentelemetry.io/otel/attribute"
)

// ModifierFunc mutates the sandbox and decides whether retryUpdate should persist it.
// It returns:
//   - changed: true when the provided sandbox was modified and should be updated;
//     false when no update should be issued.
//   - err:     non-nil to abort retryUpdate immediately.
type ModifierFunc = claim.ModifierFunc

type Sandbox struct {
	*agentsv1alpha1.Sandbox
	Cache           cache.Provider
	boundInfra      *Infra // bound by GetSandbox for scoped token revalidation
	storageRegistry storages.VolumeMountProviderRegistry
	// trafficToken holds the access token response minted for accessing this
	// sandbox through the sandbox gateway. It is transient and per-operation: set
	// in memory during claim or clone and never persisted to the CR, so
	// Replacing the Sandbox observation does not clear it.
	trafficToken *identity.TokenResponse
	// After a lifecycle operation, confirm the observation before publishing it.
	routeNeedsRefresh bool
}

func setMemoryPersistence(sbx *Sandbox, enabled *bool) {
	claim.SetMemoryPersistence(sbx.Sandbox, enabled)
}

func (s *Sandbox) GetIP() string {
	return s.Status.PodInfo.PodIP
}

func (s *Sandbox) GetSandboxID() string {
	return sandboxid.Resolve(s.Sandbox)
}

func (s *Sandbox) GetOwner() string {
	return s.Annotations[agentsv1alpha1.AnnotationOwner]
}

func (s *Sandbox) GetQuotaAllocationID() string {
	return quotaLockStringOf(s.Sandbox)
}

func (s *Sandbox) GetRoute(ctx context.Context) (sandboxroute.Route, error) {
	if s.routeNeedsRefresh {
		if err := s.inplaceRefresh(ctx, false); err != nil {
			return sandboxroute.Route{}, fmt.Errorf("refresh sandbox route observation: %w", err)
		}
		s.routeNeedsRefresh = false
	}
	if !utils.IsSandboxDelivered(s.Sandbox) {
		return sandboxroute.Route{}, fmt.Errorf("cannot project a route for an undelivered sandbox")
	}
	return crroute.FromSandbox(s.Sandbox)
}

func (s *Sandbox) GetTemplate() string {
	return utils.GetTemplateFromSandbox(s.Sandbox)
}

func (s *Sandbox) inplaceRefresh(ctx context.Context, deepcopy bool) error {
	cr, err := claim.InplaceRefresh(ctx, s.Cache, s.Sandbox, deepcopy)
	if err != nil {
		return err
	}
	s.Sandbox = cr
	return nil
}

// refreshFunc returns a RefreshFunc callback that refreshes this sandbox and returns the latest object.
// This allows InitRuntime in utils/runtime to refresh sandbox state without depending on the sandboxcr package.
func (s *Sandbox) refreshFunc() runtime.RefreshFunc {
	return func(ctx context.Context) (*agentsv1alpha1.Sandbox, error) {
		// Post-init steps may update annotations on this wrapper. Keep newer
		// informer state private instead of sharing its maps with those writes.
		if err := s.inplaceRefresh(ctx, true); err != nil {
			return nil, err
		}
		return s.Sandbox, nil
	}
}

// retryUpdate loads the latest sandbox from informer first, applies modifier, and retries on conflict.
// Conflict retries refresh from APIReader to avoid cleaning stale informer data.
//
// Returns:
//   - updated: true if a real Update was issued and the sandbox was written back; false if no update was needed.
//   - err:     non-nil when either refresh/update failed or modifier/Update returned an error.
func (s *Sandbox) retryUpdate(ctx context.Context, modifier ModifierFunc) (bool, error) {
	cr, updated, err := claim.RetryUpdate(ctx, s.Cache, s.Sandbox, modifier)
	if err != nil {
		return false, err
	}
	s.Sandbox = cr
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(s.Sandbox))
	if updated {
		log.Info("sandbox updated successfully")
	} else {
		log.Info("sandbox update skipped")
	}
	return updated, nil
}

// retryPatch mirrors retryUpdate but persists the mutation with a
// MergeFromWithOptimisticLock patch instead of a full Update. The patch body
// only carries the fields the modifier changed plus the resourceVersion
// precondition, so callers backed by a field-stripping informer cache (the
// sandbox-gateway cache, see stripSandboxCacheFields) cannot erase stripped
// fields such as spec.embeddedSandboxTemplate on the API server.
//
// Returns the same contract as retryUpdate.
func (s *Sandbox) retryPatch(ctx context.Context, modifier ModifierFunc) (bool, error) {
	cr, updated, err := claim.RetryPatch(ctx, s.Cache, s.Sandbox, modifier)
	if err != nil {
		return false, err
	}
	s.Sandbox = cr
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(s.Sandbox))
	if updated {
		log.Info("sandbox patched successfully")
	} else {
		log.Info("sandbox patch skipped")
	}
	return updated, nil
}

func (s *Sandbox) refreshFromAPIReader(ctx context.Context) error {
	latest, err := claim.RefreshFromAPIReader(ctx, s.Cache, s.Sandbox)
	if err != nil {
		return err
	}
	s.Sandbox = latest
	return nil
}

// Kill uses the pre-delete observation for best-effort route withdrawal.
func (s *Sandbox) Kill(ctx context.Context) (*sandboxroute.Route, error) {
	if err := claim.Kill(ctx, s.Cache, s.Sandbox); err != nil {
		return nil, err
	}
	if s.ResourceVersion == "" {
		return nil, nil
	}
	return &sandboxroute.Route{
		ID: s.GetSandboxID(), Namespace: s.Namespace, Name: s.Name,
		UID: s.UID, ResourceVersion: s.ResourceVersion, State: sandboxstate.Dead,
	}, nil
}

// A replacement at the same location cannot serve the original request.
func mapSandboxInstanceError(err error) error {
	if apierrors.IsNotFound(err) || errors.Is(err, claim.ErrSandboxIdentityChanged) {
		return fmt.Errorf("%w: %w", infra.ErrSandboxNotFound, err)
	}
	return err
}

// GetTrafficAccessToken returns the transient access token minted during claim or clone
// for accessing this sandbox through the sandbox gateway. It is empty unless
// the sandbox opted in via AnnotationEnableJwtAuth.
func (s *Sandbox) GetTrafficAccessToken() string {
	if s.trafficToken == nil {
		return ""
	}
	return s.trafficToken.AccessToken
}

// GetTrafficAccessTokenExpiration returns the expiration time (RFC3339) of the
// transient traffic token minted during claim or clone. It is empty unless the sandbox
// opted in via AnnotationEnableJwtAuth.
func (s *Sandbox) GetTrafficAccessTokenExpiration() string {
	if s.trafficToken == nil {
		return ""
	}
	return s.trafficToken.AccessTokenExpiration
}

func setTimeout(sbx *agentsv1alpha1.Sandbox, opts timeout.Options) {
	claim.ApplyTimeout(sbx, opts)
}

func setPausedRetention(sbx *agentsv1alpha1.Sandbox, value *string) {
	if value != nil {
		claim.MergeExtraAnnotations(sbx, map[string]string{agentsv1alpha1.AnnotationReservePausedSandboxDuration: *value})
	}
}

func (s *Sandbox) SetTimeout(opts timeout.Options) {
	setTimeout(s.Sandbox, opts)
}

// EnableWakeOnIngressTraffic arms the wake-on-ingress-traffic resume rule. A
// positive pauseTimeout becomes the rule's PauseTimeout so a traffic wake
// re-arms auto-pause with it; a non-positive value leaves PauseTimeout unset
// and the wake does not re-arm auto-pause.
func (s *Sandbox) EnableWakeOnIngressTraffic(pauseTimeout time.Duration) {
	claim.EnableWakeOnIngressTraffic(s.Sandbox, pauseTimeout)
}

// ClearWakeOnIngressTraffic removes the wake-on-ingress-traffic resume rule
// and prunes now-empty parent policy nodes so a pooled spec stays
// byte-identical to a fresh one.
func (s *Sandbox) ClearWakeOnIngressTraffic() {
	claim.ClearWakeOnIngressTraffic(s.Sandbox)
}

func (s *Sandbox) GetPodLabels() map[string]string { return claim.GetPodLabels(s.Sandbox) }

func (s *Sandbox) SetPodLabels(labels map[string]string) { claim.SetPodLabels(s.Sandbox, labels) }

func (s *Sandbox) GetPodAnnotations() map[string]string { return claim.GetPodAnnotations(s.Sandbox) }

func (s *Sandbox) SetPodAnnotations(annotations map[string]string) {
	claim.SetPodAnnotations(s.Sandbox, annotations)
}

// SaveTimeoutWithPolicy updates timeout with given policy. Available timeout update policies:
//   - Always: overwrite timeout whenever the requested value differs from current.
//   - ExtendOnly: only extend to a later effective end time.
func (s *Sandbox) SaveTimeoutWithPolicy(ctx context.Context, opts infra.SaveTimeoutOptions, policy timeout.UpdatePolicy) (infra.TimeoutUpdateResult, error) {
	log := klog.FromContext(ctx).V(logs.DebugLogLevel).WithValues("sandbox", klog.KObj(s.Sandbox), "policy", policy)
	result := infra.TimeoutUpdateResult{}

	updated, err := s.retryUpdate(ctx, func(sbx *agentsv1alpha1.Sandbox) (bool, error) {
		if sandboxobservation.IsReservedFailedSandbox(sbx.Labels) {
			return false, infra.ErrSandboxNotFound
		}
		if state, _ := utils.GetSandboxState(sbx); state != sandboxstate.Running {
			return false, managererrors.NewError(managererrors.ErrorConflict, "sandbox %s is not running", sandboxid.Resolve(sbx))
		}
		current := timeout.GetTimeoutFromSandbox(sbx)
		log.Info("data fetched before saving timeout", "current", current)

		shouldUpdate := false
		switch policy {
		case timeout.UpdatePolicyAlways:
			shouldUpdate = !timeout.Equal(current, opts.Timeout)
		case timeout.UpdatePolicyExtendOnly:
			shouldUpdate = timeout.ShouldExtendTimeout(current, opts.Timeout)
		default:
			return false, fmt.Errorf("unsupported timeout update policy %q", policy)
		}

		if !shouldUpdate {
			return false, nil
		}
		setTimeout(sbx, opts.Timeout)
		setPausedRetention(sbx, opts.PausedRetention)
		return true, nil
	})
	if err != nil {
		log.Error(err, "failed to update sandbox timeout after retries")
		return infra.TimeoutUpdateResult{}, mapSandboxInstanceError(err)
	}
	result.Updated = updated

	log.Info("sandbox timeout updated successfully", "updated", result.Updated, "timeout", s.GetTimeout())
	return result, nil
}

func (s *Sandbox) GetTimeout() timeout.Options {
	return timeout.GetTimeoutFromSandbox(s.Sandbox)
}

func (s *Sandbox) GetResource() infra.SandboxResource {
	return claim.GetResource(s.Sandbox)
}

func validatePause(sbx *agentsv1alpha1.Sandbox) error {
	if pausable, reason := utils.IsSandboxPausable(sbx); !pausable {
		return managererrors.NewError(managererrors.ErrorConflict, "sandbox is not pausable, reason: %s", reason)
	}
	return nil
}

func (s *Sandbox) Pause(ctx context.Context, opts infra.PauseOptions) (err error) {
	ctx, span := tracing.StartManagerSpan(ctx, tracing.SpanInfraPause)
	// Keep the closure: a direct defer tracing.EndSpan(ctx, span, err) would
	// evaluate err while still nil and record every failure as success.
	defer func() { tracing.EndSpan(ctx, span, err) }()
	log := klog.FromContext(ctx)
	if err := s.refreshFromAPIReader(ctx); err != nil {
		return err
	}
	if err := validatePause(s.Sandbox); err != nil {
		return err
	}

	cond := GetSandboxCondition(s.Sandbox, agentsv1alpha1.SandboxConditionPaused)
	if s.Status.Phase == agentsv1alpha1.SandboxPaused {
		if cond.Status == metav1.ConditionTrue {
			log.Info("sandbox is already paused")
			s.routeNeedsRefresh = true
			return nil
		}
	}

	pauseTask, err := s.Cache.NewSandboxPauseTask(ctx, s.Sandbox)
	if err != nil {
		return err
	}
	defer pauseTask.Release()
	updated, err := s.retryUpdate(ctx, func(sbx *agentsv1alpha1.Sandbox) (bool, error) {
		if sbx.Spec.Paused {
			// Pause is first-writer-wins: only the request that flips Spec.Paused
			// from false to true may update timeout fields or annotations.
			return false, nil
		}
		if err := validatePause(sbx); err != nil {
			return false, err
		}
		sbx.Spec.Paused = true
		if opts.Timeout != nil {
			current := timeout.GetTimeoutFromSandbox(sbx)
			if !timeout.Equal(current, *opts.Timeout) {
				setTimeout(sbx, *opts.Timeout)
			}
		}
		setPausedRetention(sbx, opts.PausedRetention)
		return true, nil
	})
	if err != nil {
		log.Error(err, "failed to update sandbox")
		return err
	}
	if !updated {
		log.Info("skip update sandbox as it is already set to paused")
	}
	log.Info("waiting sandbox pause")
	start := time.Now()
	paused, err := pauseTask.WaitForObject(s.Sandbox, pauseWaitMaxTimeout)
	if err != nil {
		var conflict *cache.SandboxPauseConflictError
		if errors.As(err, &conflict) {
			err = managererrors.WrapError(managererrors.ErrorConflict, err, "%s", conflict)
		} else {
			err = sandboxWaitTimeoutError(err, "pause", sandboxid.Resolve(s.Sandbox))
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			log.Info("stop waiting sandbox pause: request canceled by client (disconnected or client-side timeout)",
				"err", err, "ctxErr", ctxErr)
			return err
		}
		log.Error(err, "failed to wait sandbox pause")
		return err
	}
	// The waiter checks the UID and only accepts snapshots at or beyond our spec write.
	s.Sandbox = paused.DeepCopy()
	s.routeNeedsRefresh = true
	log.Info("sandbox paused", "cost", time.Since(start))
	return nil
}

// pauseWaitMaxTimeout is a defensive upper bound for callers without a
// deadline. A PrePause hook adds up to its timeout (60 seconds by default)
// to the pause wait, so the previous one-minute limit could expire before
// an accepted pause completed. Request context cancellation remains the normal
// deadline for API callers.
const pauseWaitMaxTimeout = 10 * time.Minute

// resumeWaitMaxTimeout is a defensive upper bound for resumeTask.Wait. The real
// timeout is expected to come from the request ctx; this value only guards
// callers that pass a ctx without a deadline so Resume cannot block forever.
const resumeWaitMaxTimeout = 10 * time.Minute

func validateResume(sbx *agentsv1alpha1.Sandbox, precondition func(*agentsv1alpha1.Sandbox) error) error {
	if resumable, reason := utils.IsSandboxResumable(sbx); !resumable {
		return managererrors.NewError(managererrors.ErrorConflict, "sandbox is not resumable, reason: %s", reason)
	}
	if precondition != nil {
		return precondition(sbx)
	}
	return nil
}

func (s *Sandbox) Resume(ctx context.Context, opts infra.ResumeOptions) error {
	return s.ResumeWithPrecondition(ctx, nil, func(*agentsv1alpha1.Sandbox) *timeout.Options {
		return opts.Timeout
	})
}

// ResumeWithPrecondition checks a caller's read-only constraint on the refreshed
// object and on the exact version used for each optimistic patch attempt.
// timeoutFor derives deadlines from that same version only when it still needs
// to be resumed. A nil callback or result preserves both deadlines.
func (s *Sandbox) ResumeWithPrecondition(
	ctx context.Context,
	precondition func(*agentsv1alpha1.Sandbox) error,
	timeoutFor func(*agentsv1alpha1.Sandbox) *timeout.Options,
) (err error) {
	ctx, span := tracing.StartManagerSpan(ctx, tracing.SpanInfraResume)
	// Keep the closure: a direct defer tracing.EndSpan(ctx, span, err) would
	// evaluate err while still nil and record every failure as success.
	defer func() { tracing.EndSpan(ctx, span, err) }()
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(s.Sandbox))

	if err := s.refreshFromAPIReader(ctx); err != nil {
		return err
	}

	if err := validateResume(s.Sandbox, precondition); err != nil {
		return err
	}
	resumeTask, err := s.Cache.NewSandboxResumeTask(ctx, s.Sandbox)
	if err != nil {
		return err
	}
	defer resumeTask.Release()

	cond := GetSandboxCondition(s.Sandbox, agentsv1alpha1.SandboxConditionReady)
	if cond.Status == metav1.ConditionTrue {
		log.Info("sandbox is already resumed")
		s.routeNeedsRefresh = true
		return nil
	}

	state, reason := s.GetState()
	log.Info("try to resume sandbox", "state", state, "reason", reason)
	resumeModifier := func(sbx *agentsv1alpha1.Sandbox) (bool, error) {
		if err := validateResume(sbx, precondition); err != nil {
			return false, err
		}
		if !sbx.Spec.Paused {
			// First-writer-wins: the loser must not overwrite the winner's
			// fresh PauseTime, otherwise the controller would auto-pause.
			return false, nil
		}
		if timeoutFor != nil {
			if deadlines := timeoutFor(sbx); deadlines != nil {
				setTimeout(sbx, *deadlines)
			}
		}
		sbx.Spec.Paused = false
		return true, nil
	}
	if _, err := s.retryPatch(ctx, resumeModifier); err != nil {
		log.Error(err, "failed to update sandbox spec.paused")
		return err
	}
	log.Info("waiting sandbox resume")
	start := time.Now()
	resumed, err := resumeTask.WaitForObject(s.Sandbox, resumeWaitMaxTimeout)
	if err != nil {
		err = sandboxWaitTimeoutError(err, "resume", sandboxid.Resolve(s.Sandbox))
		// A canceled request context surfaces here as "client rate limiter Wait
		// returned an error: context canceled" from client-go, which is misleading:
		// it is not a throttling failure but a propagation of ctx.Err(). Log it at
		// Info level so it is not mistaken for a server-side error in metrics or
		// alerting pipelines that watch klog ERROR.
		if ctxErr := ctx.Err(); ctxErr != nil {
			log.Info("stop waiting sandbox resume: request canceled by client (disconnected or client-side timeout)",
				"err", err, "ctxErr", ctxErr)
			return err
		}
		log.Error(err, "failed to wait sandbox resume")
		return err
	}
	s.Sandbox = resumed.DeepCopy()
	s.routeNeedsRefresh = true
	log.Info("sandbox resumed", "cost", time.Since(start))
	expectations.ResourceVersionExpectationExpect(s.Sandbox)
	return nil
}

func (s *Sandbox) GetState() (string, string) {
	return utils.GetSandboxState(s.Sandbox)
}

func (s *Sandbox) GetClaimTime() (time.Time, error) {
	claimTimestamp := s.GetAnnotations()[agentsv1alpha1.AnnotationClaimTime]
	return time.Parse(time.RFC3339, claimTimestamp)
}

// CSIMount creates a dynamic mount point in Sandbox with `sandbox-storage` cli.
// It delegates to the runtime package's CSIMount function to avoid circular dependencies.
func (s *Sandbox) CSIMount(ctx context.Context, driver string, request string) error {
	return runtime.CSIMount(ctx, s.Sandbox, driver, request)
}

func (s *Sandbox) CreateCheckpoint(ctx context.Context, opts infra.CreateCheckpointOptions) (checkpointID string, err error) {
	// Apply defaults before recording span attributes so the recorded timeout
	// reflects the effective value instead of 0 when the caller leaves it unset.
	opts = ValidateAndInitCheckpointOptions(opts)
	ctx, span := tracing.StartManagerSpan(ctx, tracing.SpanInfraCreateCheckpoint,
		attribute.Float64(tracing.AttrCheckpointDuration, opts.WaitSuccessTimeout.Seconds()),
	)
	// Keep the closure: a direct defer tracing.EndSpan(ctx, span, err) would
	// evaluate err while still nil and record every failure as success.
	defer func() { tracing.EndSpan(ctx, span, err) }()
	log := klog.FromContext(ctx)
	log.Info("create checkpoint options", "options", opts)
	return CreateCheckpoint(ctx, s.Sandbox, s.Cache, opts)
}

var _ infra.Sandbox = &Sandbox{}
var _ claim.Handle = &Sandbox{}

func AsSandbox(sbx *agentsv1alpha1.Sandbox, cache cache.Provider) *Sandbox {
	return &Sandbox{
		Cache:           cache,
		Sandbox:         sbx,
		storageRegistry: storages.NewStorageProvider(),
	}
}
