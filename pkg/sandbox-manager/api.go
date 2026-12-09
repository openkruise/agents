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

package sandbox_manager

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/klog/v2"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	infraid "github.com/openkruise/agents/pkg/sandbox-manager/infra/id"
	"github.com/openkruise/agents/pkg/sandbox-manager/quota"
	quotaspec "github.com/openkruise/agents/pkg/sandbox-manager/quota/spec"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils/pagination"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

// CreateSandboxOptions combines the request with the caller's quota policy.
type CreateSandboxOptions struct {
	Infra infra.CreateSandboxOptions
	Quota *quotaspec.QuotaSpec
}

// DeleteSandboxOptions carries the sandbox, user identity, and optional quota spec
// needed for delete and post-delete quota release.
type DeleteSandboxOptions struct {
	Sandbox *SandboxView
	User    string
	Quota   *quotaspec.QuotaSpec
}

// quotaAdmission builds a SandboxAdmission that enforces the given quota spec via
// the manager's QuotaEnforcer. Returns nil when enforcement is not applicable.
func (m *SandboxManager) quotaAdmission(user string, spec *quotaspec.QuotaSpec) *infra.SandboxAdmission {
	if m == nil || m.quota == nil || spec == nil || !spec.IsLimited() {
		return nil
	}
	quotaSpec := spec.DeepCopy()
	return &infra.SandboxAdmission{
		Acquire: func(ctx context.Context, lockString string, resource infra.SandboxResource) error {
			err := m.quota.Acquire(ctx, quota.AcquireRequest{
				User:       user,
				LockString: lockString,
				Quota:      quotaSpec,
				Footprint:  quota.FootprintFromResource(resource),
				Scopes:     []quotaspec.QuotaScope{quotaspec.ScopeRunning},
			})
			if errors.Is(err, quota.ErrQuotaExceeded) {
				return managererrors.NewError(managererrors.ErrorQuotaExceeded, "api-key quota exceeded")
			}
			return err
		},
		Release: func(ctx context.Context, lockString string) error {
			return m.quota.Release(ctx, quota.ReleaseRequest{User: user, LockString: lockString})
		},
	}
}

func (m *SandboxManager) releaseQuotaAfterDelete(ctx context.Context, sbx infra.Sandbox, user string, spec *quotaspec.QuotaSpec) {
	if m.quota == nil || !spec.IsLimited() {
		return
	}
	if sbx.GetOwner() != user {
		return
	}
	allocationID := sbx.GetQuotaAllocationID()
	if allocationID == "" {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), infra.SandboxAdmissionReleaseTimeout)
	defer cancel()
	if err := m.quota.Release(releaseCtx, quota.ReleaseRequest{User: user, LockString: allocationID}); err != nil {
		klog.FromContext(releaseCtx).Error(err, "failed to release quota after accepted sandbox delete", "owner", user, "lockString", allocationID)
	}
}

// CreateSandbox delegates source resolution and delivery to the selected backend.
func (m *SandboxManager) CreateSandbox(ctx context.Context, opts CreateSandboxOptions) (_ *SandboxView, err error) {
	ctx, span := tracing.StartManagerSpan(ctx, tracing.SpanManagerCreateSandbox)
	defer func() { tracing.EndSpan(ctx, span, err) }()

	request := opts.Infra
	request.Admission = m.quotaAdmission(request.User, opts.Quota)
	request.GenerateID = m.identityGenerator()
	request.AccessToken = config.NewDefaultAccessToken()
	request.TrafficAccessTokenValidity = m.trafficTokenOptions.RequestedValidity
	request.ControlPlaneSource = v1alpha1.SandboxSourceE2B

	sandbox, err := m.infra.CreateSandbox(ctx, request)
	if err != nil {
		return nil, err
	}

	// Sync can refresh the observation. Capture the response afterwards.
	if syncErr := m.syncRoute(ctx, sandbox); syncErr != nil {
		klog.FromContext(ctx).Error(syncErr, "failed to sync route with peers after creation")
	}
	return m.newSandboxView(sandbox), nil
}

// GetSandbox returns a sandbox owned by user and optionally filters it by state.
// When expectedStates is empty, ownership is still checked but any claimed state
// is accepted. When expectedStates is non-empty, the sandbox state must match one
// of the provided values.
func (m *SandboxManager) GetSandbox(ctx context.Context, user string, expectedStates []string, opts infra.GetSandboxOptions) (*SandboxView, error) {
	sbx, err := m.getSandbox(ctx, user, expectedStates, opts)
	if err != nil {
		return nil, err
	}
	return m.newSandboxView(sbx), nil
}

func (m *SandboxManager) getSandbox(ctx context.Context, user string, expectedStates []string, opts infra.GetSandboxOptions) (infra.Sandbox, error) {
	log := klog.FromContext(ctx).WithValues("sandboxID", opts.SandboxID)
	if user == "" {
		return nil, managererrors.NewError(managererrors.ErrorBadRequest, "user is required")
	}
	log.Info("try to get claimed sandbox")
	// A matching route can outlive the Sandbox in the informer cache.
	// Cap the initial lookup at two seconds even for token refreshes with
	// a longer caller deadline. Issuance and post-issuance checks have
	// independent timeouts.
	lookupCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	opts.User = user
	sbx, err := m.infra.GetSandbox(lookupCtx, opts)
	// A late cache hit must not start token issuance after the lookup deadline.
	// Treat late misses the same way so a timeout cannot reveal ownership.
	if lookupErr := lookupCtx.Err(); lookupErr != nil {
		err = lookupErr
	}
	if err != nil {
		// A definitive miss is a normal client outcome. Inconclusive reads and
		// detected identity conflicts are backend faults.
		if errors.Is(err, infra.ErrSandboxNotFound) {
			log.Info("sandbox not found", "err", err)
			return nil, managererrors.NewError(managererrors.ErrorNotFound, "sandbox %s not found", opts.SandboxID)
		}
		if errors.Is(err, infra.ErrSandboxIDAmbiguous) {
			log.Error(err, "sandbox ID is ambiguous")
			return nil, managererrors.WrapError(managererrors.ErrorInternal, err, "sandbox %s has conflicting identities", opts.SandboxID)
		}
		// Ownership is still unknown. Keep backend coordinates out of the public message.
		log.Error(err, "failed to get sandbox")
		return nil, managererrors.WrapError(managererrors.ErrorInternal, err, "failed to get sandbox %s", opts.SandboxID)
	}

	state, reason := sbx.GetState()
	if len(expectedStates) == 0 || slices.Contains(expectedStates, state) {
		return sbx, nil
	}
	log.Error(nil, "sandbox state is not expected", "state", state, "reason", reason, "expectedStates", expectedStates)
	// A provisioning sandbox still exists and is only not ready yet, so it is a
	// conflict rather than a rejected state.
	code := managererrors.ErrorBadRequest
	if state == sandboxstate.Provisioning {
		code = managererrors.ErrorConflict
	}
	return nil, managererrors.NewError(code, "sandbox %s is not healthy (state %s, reason %s)", opts.SandboxID, state, reason)
}

// ListSandboxesOptions specifies the lookup scope, filters, and pagination.
type ListSandboxesOptions struct {
	Scope        infra.SelectSandboxesOptions
	Limit        int // A non-positive limit returns all matching items without a next token.
	NextToken    string
	Descending   bool
	States       []string // Empty means no state filter.
	Metadata     map[string]string
	Template     string
	StartedAfter *time.Time // Inclusive.
}

func (m *SandboxManager) ListSandboxes(ctx context.Context, opts ListSandboxesOptions) ([]infra.SandboxInfo, string, error) {
	sandboxes, err := m.infra.SelectSandboxes(ctx, opts.Scope)
	if err != nil {
		if errors.Is(err, infra.ErrSandboxIDAmbiguous) {
			return nil, "", managererrors.WrapError(managererrors.ErrorInternal, err, "failed to list sandboxes")
		}
		return nil, "", managererrors.WrapError(managererrors.ErrorNotFound, err, "failed to list sandboxes: %v", err)
	}
	type listItem struct {
		sandbox infra.Sandbox
		key     string
	}
	candidates := make([]listItem, 0, len(sandboxes))
	for _, sbx := range sandboxes {
		state, _ := sbx.GetState()
		if len(opts.States) != 0 && !slices.Contains(opts.States, state) {
			continue
		}
		if !sbx.MatchesMetadata(opts.Metadata) {
			continue
		}
		claimedAt, err := time.Parse(time.RFC3339Nano, sbx.ClaimTimeKey())
		if err != nil || claimedAt.IsZero() || (opts.StartedAfter != nil && claimedAt.Before(*opts.StartedAfter)) {
			continue
		}
		if opts.Template != "" && sbx.GetTemplate() != opts.Template {
			continue
		}
		candidates = append(candidates, listItem{sandbox: sbx, key: claimedAt.UTC().Format(pagination.TimeKeyLayout)})
	}
	p := pagination.Paginator[listItem]{
		Limit:              opts.Limit,
		NextToken:          opts.NextToken,
		NormalizeCursorKey: pagination.NormalizeTimeKey,
		Descending:         opts.Descending,
		GetKey:             func(item listItem) string { return item.key },
		GetUniqueKey:       func(item listItem) string { return item.sandbox.GetSandboxID() },
		Filter:             func(listItem) bool { return true },
	}
	items, nextToken := p.Apply(candidates)
	page := make([]infra.SandboxInfo, len(items))
	for i, item := range items {
		page[i] = item.sandbox.Describe()
	}
	return page, nextToken, nil
}

func (m *SandboxManager) ListCheckpoints(ctx context.Context, opts infra.SelectSucceededCheckpointsOptions, p *pagination.Paginator[infra.CheckpointInfo]) ([]infra.CheckpointInfo, string, error) {
	checkpoints, err := m.infra.SelectSucceededCheckpoints(ctx, opts)
	if err != nil {
		return nil, "", managererrors.NewError(managererrors.ErrorNotFound, "failed to list checkpoints: %v", err)
	}
	var nextToken string
	if p != nil {
		checkpoints, nextToken = p.Apply(checkpoints)
	}
	return checkpoints, nextToken, nil
}

func (m *SandboxManager) DeleteCheckpoint(ctx context.Context, user string, opts infra.DeleteCheckpointOptions) error {
	log := klog.FromContext(ctx).WithValues("checkpointID", opts.CheckpointID)
	opts.User = user
	if err := m.infra.DeleteCheckpoint(ctx, opts); err != nil {
		log.Error(err, "failed to delete checkpoint")
		return err
	}
	log.Info("checkpoint deleted by infra")
	return nil
}

func (m *SandboxManager) ListTemplates(ctx context.Context, namespace string) ([]infra.TemplateInfo, error) {
	return m.infra.ListTemplates(ctx, namespace)
}

func (m *SandboxManager) GetTemplate(ctx context.Context, namespace, name string) (infra.TemplateInfo, error) {
	return m.infra.GetTemplate(ctx, namespace, name)
}

func (m *SandboxManager) HasTemplate(ctx context.Context, opts infra.HasTemplateOptions) (bool, error) {
	return m.infra.HasTemplate(ctx, opts)
}

func (m *SandboxManager) HasCheckpoint(ctx context.Context, opts infra.HasCheckpointOptions) (bool, error) {
	return m.infra.HasCheckpoint(ctx, opts)
}

// InfraOpenKruise identifies the OpenKruise backend for namespace lookups.
const InfraOpenKruise = infraid.OpenKruise

// NamespaceExists resolves the namespace on the explicitly named Infra.
func (m *SandboxManager) NamespaceExists(ctx context.Context, backend infraid.ID, namespace string) (bool, error) {
	if backend == "" || backend != m.infraID {
		return false, fmt.Errorf("infra %q is not configured", backend)
	}
	return m.infra.NamespaceExists(ctx, namespace)
}

func (m *SandboxManager) syncRoute(ctx context.Context, sbx infra.Sandbox) (err error) {
	ctx, span := tracing.StartManagerSpan(ctx, tracing.SpanProxySyncRoute)
	// Keep the closure: a direct defer tracing.EndSpan(ctx, span, err) would
	// evaluate err while still nil and record every failure as success.
	defer func() { tracing.EndSpan(ctx, span, err) }()
	route, err := sbx.GetRoute(ctx)
	if err != nil {
		return err
	}
	return m.publishRoute(ctx, route)
}

// Peer fanout ignores client cancellation because bounded retries and Sandbox
// informers make it a short, best-effort operation.
func (m *SandboxManager) publishRoute(ctx context.Context, route sandboxroute.Route) error {
	span := trace.SpanFromContext(ctx)
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KRef(route.Namespace, route.Name))
	start := time.Now()
	span.SetAttributes(attribute.String(tracing.AttrRouteID, route.ID))
	result := m.proxy.SetRoute(route)
	sandboxroute.LogMutation(log, "upsert", route, result)
	err := m.proxy.SyncRouteWithPeers(context.WithoutCancel(ctx), route)
	duration := time.Since(start).Seconds()
	span.SetAttributes(attribute.Bool(tracing.AttrPeersSynced, err == nil))
	if err != nil {
		log.Error(err, "failed to sync route with peers")
		sandboxRouteSyncTotal.WithLabelValues(route.Namespace, "sync_with_peers", metricResultFailure).Inc()
		return err
	}
	sandboxRouteSyncDuration.WithLabelValues(route.Namespace, "sync_with_peers").Observe(duration)
	sandboxRouteSyncTotal.WithLabelValues(route.Namespace, "sync_with_peers", metricResultSuccess).Inc()
	log.Info("route synced with peers", "cost", time.Since(start), "route", route)
	return nil
}

// pauseResumeConfig carries the operation-specific parts of the shared
// pause/resume orchestration in runPauseResume: span name, log verb,
// metrics vectors, and the underlying sandbox operation.
type pauseResumeConfig struct {
	spanName string
	opName   string
	total    *prometheus.CounterVec
	// responses is the deprecated *_responses alias of total.
	responses *prometheus.CounterVec
	duration  *prometheus.HistogramVec
	op        func(ctx context.Context) error
}

// pauseResumeRouteConfirmationTimeout bounds route confirmation after a pause
// or resume already completed. A waiter can observe success at the request
// deadline, so route confirmation still gets a live, bounded context without
// extending the pause or resume operation itself.
const pauseResumeRouteConfirmationTimeout = 30 * time.Second

// runPauseResume owns the orchestration shared by PauseSandbox and
// ResumeSandbox: span lifecycle, timing/result metrics, and route sync.
// Operation-specific behavior is provided via pauseResumeConfig.
func (m *SandboxManager) runPauseResume(ctx context.Context, sbx infra.Sandbox, cfg pauseResumeConfig) (err error) {
	ctx, span := tracing.StartManagerSpan(ctx, cfg.spanName)
	// Keep the closure: a direct defer tracing.EndSpan(ctx, span, err) would
	// evaluate err while still nil and record every failure as success.
	defer func() { tracing.EndSpan(ctx, span, err) }()
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KRef(sbx.GetNamespace(), sbx.GetName()))
	start := time.Now()
	if err := cfg.op(ctx); err != nil {
		log.Error(err, fmt.Sprintf("failed to %s sandbox", cfg.opName))
		incResult(cfg.total, cfg.responses, sbx.GetNamespace(), metricResultFailure)
		return err
	}
	incResult(cfg.total, cfg.responses, sbx.GetNamespace(), metricResultSuccess)
	cfg.duration.WithLabelValues(sbx.GetNamespace()).Observe(time.Since(start).Seconds())
	routeCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		routeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), pauseResumeRouteConfirmationTimeout)
		defer cancel()
	}
	if err := m.syncRoute(routeCtx, sbx); err != nil {
		log.Error(err, fmt.Sprintf("failed to sync route with peers after %s", cfg.opName))
	}
	return nil
}

// PauseSandbox pauses a sandbox and syncs route with peers
func (m *SandboxManager) PauseSandbox(ctx context.Context, view *SandboxView, opts infra.PauseOptions) error {
	sbx, err := m.boundHandle(view)
	if err != nil {
		return err
	}
	return m.runPauseResume(ctx, sbx, pauseResumeConfig{
		spanName:  tracing.SpanManagerPauseSandbox,
		opName:    "pause",
		total:     sandboxPauseTotal,
		responses: sandboxPauseResponses,
		duration:  sandboxPauseDuration,
		op:        func(ctx context.Context) error { return sbx.Pause(ctx, opts) },
	})
}

// ResumeSandbox resumes a sandbox and syncs route with peers
func (m *SandboxManager) ResumeSandbox(ctx context.Context, view *SandboxView, opts infra.ResumeOptions) (*SandboxView, error) {
	sbx, err := m.boundHandle(view)
	if err != nil {
		return nil, err
	}
	err = m.runPauseResume(ctx, sbx, pauseResumeConfig{
		spanName:  tracing.SpanManagerResumeSandbox,
		opName:    "resume",
		total:     sandboxResumeTotal,
		responses: sandboxResumeResponses,
		duration:  sandboxResumeDuration,
		op:        func(ctx context.Context) error { return sbx.Resume(ctx, opts) },
	})
	if err != nil {
		return nil, err
	}
	return m.newSandboxView(sbx), nil
}

func (m *SandboxManager) SaveTimeoutWithPolicy(ctx context.Context, view *SandboxView, opts infra.SaveTimeoutOptions, policy timeout.UpdatePolicy) (*SandboxView, infra.TimeoutUpdateResult, error) {
	sbx, err := m.boundHandle(view)
	if err != nil {
		return nil, infra.TimeoutUpdateResult{}, err
	}
	result, err := sbx.SaveTimeoutWithPolicy(ctx, opts, policy)
	if err != nil {
		if errors.Is(err, infra.ErrSandboxNotFound) {
			return nil, infra.TimeoutUpdateResult{}, managererrors.WrapError(managererrors.ErrorNotFound, err, "%v", err)
		}
		return nil, infra.TimeoutUpdateResult{}, err
	}
	return m.newSandboxView(sbx), result, nil
}

func (m *SandboxManager) CreateCheckpoint(ctx context.Context, view *SandboxView, opts infra.CreateCheckpointOptions) (string, error) {
	sbx, err := m.boundHandle(view)
	if err != nil {
		return "", err
	}
	return sbx.CreateCheckpoint(ctx, opts)
}

func (m *SandboxManager) UpdateNetworkPolicy(ctx context.Context, view *SandboxView, network infra.SandboxNetworkConfig) error {
	sbx, err := m.boundHandle(view)
	if err != nil {
		return err
	}
	return sbx.UpdateNetworkPolicy(ctx, network)
}

func (m *SandboxManager) SelectNetworkPolicy(ctx context.Context, view *SandboxView) (*infra.SandboxNetworkConfig, error) {
	sbx, err := m.boundHandle(view)
	if err != nil {
		return nil, err
	}
	return sbx.SelectNetworkPolicy(ctx)
}

// deleteRouteAndSync attempts to remove the current local route and syncs the deletion with peers.
func (m *SandboxManager) deleteRouteAndSync(ctx context.Context, withdrawal sandboxroute.Route) {
	log := klog.FromContext(ctx)
	result := m.proxy.Delete(withdrawal)
	sandboxroute.LogMutation(log, "delete", withdrawal, result)
	if result.Result == sandboxroute.EventResultInvalid {
		return
	}
	// Peer fanout is detached from the request ctx so client cancellation does
	// not abort this bounded, best-effort dead-route push.
	if err := m.proxy.SyncRouteWithPeers(context.WithoutCancel(ctx), withdrawal); err != nil {
		log.Error(err, "failed to sync route with peers")
	}
}

// DeleteSandbox deletes a sandbox and syncs route with peers.
// Quota is released after the deletion is accepted.
func (m *SandboxManager) DeleteSandbox(ctx context.Context, opts DeleteSandboxOptions) (err error) {
	sbx, err := m.boundHandle(opts.Sandbox)
	if err != nil {
		return err
	}
	ctx, span := tracing.StartManagerSpan(ctx, tracing.SpanManagerDeleteSandbox)
	// Keep the closure: a direct defer tracing.EndSpan(ctx, span, err) would
	// evaluate err while still nil and record every failure as success.
	defer func() { tracing.EndSpan(ctx, span, err) }()
	log := klog.FromContext(ctx).WithValues("sandbox", klog.KRef(sbx.GetNamespace(), sbx.GetName()))

	start := time.Now()
	withdrawal, err := sbx.Kill(ctx)
	if err != nil {
		log.Error(err, "failed to delete sandbox")
		incResult(sandboxDeleteTotal, sandboxDeleteResponses, sbx.GetNamespace(), metricResultFailure)
		return err
	}
	incResult(sandboxDeleteTotal, sandboxDeleteResponses, sbx.GetNamespace(), metricResultSuccess)
	sandboxDeleteDuration.WithLabelValues(sbx.GetNamespace()).Observe(time.Since(start).Seconds())
	log.Info("sandbox deleted")

	if withdrawal != nil {
		m.deleteRouteAndSync(ctx, *withdrawal)
	}
	m.releaseQuotaAfterDelete(ctx, sbx, opts.User, opts.Quota)
	return nil
}
