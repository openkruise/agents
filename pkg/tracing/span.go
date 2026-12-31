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

package tracing

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Span name constants for sandbox-manager.
const (
	SpanManagerCreateSandbox     = "manager.CreateSandbox"
	SpanManagerClaimSandbox      = "manager.ClaimSandbox"
	SpanManagerCloneSandbox      = "manager.CloneSandbox"
	SpanManagerDeleteSandbox     = "manager.DeleteSandbox"
	SpanManagerPauseSandbox      = "manager.PauseSandbox"
	SpanManagerResumeSandbox     = "manager.ResumeSandbox"
	SpanManagerCreateSnapshot    = "manager.CreateSnapshot"
	SpanManagerWaitForCheckpoint = "manager.WaitForCheckpoint"

	SpanInfraClaimSandbox     = "infra.ClaimSandbox"
	SpanInfraCloneSandbox     = "infra.CloneSandbox"
	SpanInfraCreateCheckpoint = "infra.CreateCheckpoint"
	SpanInfraProcessCSIMounts = "infra.ProcessCSIMounts"
	SpanInfraPause            = "infra.Pause"
	SpanInfraResume           = "infra.Resume"
	SpanInfraKill             = "infra.Kill"

	SpanProxySyncRoute = "proxy.syncRoute"
)

// Span name constants for sandbox-controller. All controller Span names are
// purely observational: they decide what shows up as a named segment in trace
// UIs, never whether the Reconcile iteration is retained. Retention is decided
// by the write-tracking client (see NewWriteTrackingClient in processor.go)
// and by failures alone.
const (
	SpanControllerReconcile             = "controller.Reconcile"
	SpanControllerEnsureSandboxRunning  = "controller.EnsureSandboxRunning"
	SpanControllerEnsureSandboxUpdated  = "controller.EnsureSandboxUpdated"
	SpanControllerEnsureSandboxPaused   = "controller.EnsureSandboxPaused"
	SpanControllerEnsureSandboxResumed  = "controller.EnsureSandboxResumed"
	SpanControllerEnsureSandboxUpgraded = "controller.EnsureSandboxUpgraded"
	SpanControllerEnsureSandboxRecycled = "controller.EnsureSandboxRecycled"
	SpanControllerCreatePod             = "controller.CreatePod"
	SpanControllerDeletePod             = "controller.DeletePod"
	SpanControllerPatchPod              = "controller.PatchPod"
	SpanControllerCreatePVC             = "controller.CreatePVC"
	SpanControllerPatchSandbox          = "controller.PatchSandbox"
	SpanControllerDeleteSandbox         = "controller.DeleteSandbox"
	SpanControllerRemoveFinalizer       = "controller.RemoveFinalizer"
	SpanControllerCheckpoint            = "controller.Checkpoint"
	SpanControllerAgentRuntimeInit      = "controller.AgentRuntimeInit"
	SpanControllerPrePauseHook          = "controller.PrePauseHook"
	SpanControllerPostResumeHook        = "controller.PostResumeHook"
	SpanControllerUpdateStatus          = "controller.updateSandboxStatus"

	// SpanControllerAssumePodCheckpointed covers the checkpoint validation flow
	// before pod deletion on pause (image validation + checkpoint polling).
	SpanControllerAssumePodCheckpointed = "controller.AssumePodCheckpointed"
	// SpanControllerCheckpointCleanup covers pod-info checkpoint cleanup; each
	// actual deletion inside is traced by SpanControllerDeleteCheckpoint.
	SpanControllerCheckpointCleanup = "controller.CheckpointCleanup"
	SpanControllerDeleteCheckpoint  = "controller.DeleteCheckpoint"
)

// Attribute key constants for Spans.
const (
	// AttrRequestID carries the normalized request ID on the manager root Span.
	AttrRequestID        = "request.id"
	AttrSandboxID        = "sandbox.id"
	AttrSandboxName      = "sandbox.name"
	AttrSandboxNamespace = "sandbox.namespace"
	AttrSandboxPhase     = "sandbox.phase"
	AttrCheckpointName   = "checkpoint.name"
	// AttrCheckpointRejected records whether AssumePodCheckpointed rejected the
	// pause (validation failed or checkpoint not yet complete).
	AttrCheckpointRejected = "checkpoint.rejected"
	AttrPhaseAfter         = "phase.after"
	// AttrConditionPrefix is the prefix for span attributes that record
	// individual Sandbox condition values as "Status:Reason", e.g.
	// "condition.RuntimeInitialized" = "False:Pending".
	AttrConditionPrefix     = "condition."
	AttrClaimLockType       = "claim.lock_type"
	AttrClaimRetries        = "claim.retries"
	AttrClaimDuration       = "claim.duration"
	AttrCloneCheckpointID   = "clone.checkpoint_id"
	AttrSnapshotKeepRunning = "snapshot.keep_running"
	AttrSnapshotTTL         = "snapshot.ttl"
	AttrCheckpointDuration  = "checkpoint.duration"
	AttrCSIVolumeCount      = "csi.volume_count"
	AttrCSIDrivers          = "csi.drivers"
	AttrRouteID             = "route.id"
	AttrPeersSynced         = "peers.synced"

	// AttrReconcileNoop marks a Reconcile (or its EnsureSandbox* child) Span that
	// performed no real write operation. Spans carrying this attribute are dropped
	// by FilteringSpanProcessor to keep empty Reconcile iterations out of traces.
	AttrReconcileNoop = "reconcile.noop"
)

// Tracer scope names used by the Start* helpers below. Keeping them private
// to this package guarantees every span carries the right otel.scope.name in
// trace UIs, telling which component emitted it.
const (
	// managerTracerName scopes all sandbox-manager spans.
	managerTracerName = "sandbox-manager"
	// controllerTracerName scopes all sandbox-controller spans (Reconcile and
	// operation spans alike), symmetric with managerTracerName.
	controllerTracerName = "sandbox-controller"
)

// traceIDKey is the context key for storing the trace ID extracted from
// the Reconcile span. Callers can use TraceIDFromContext to retrieve it and
// inject it into their logging framework (e.g., klog.FromContext).
type traceIDKey struct{}

// TraceIDFromContext returns the trace ID stored in ctx by StartReconcileSpan.
// Returns empty string if no trace ID is present (e.g., tracing disabled or
// StartReconcileSpan was not called).
func TraceIDFromContext(ctx context.Context) string {
	if id, ok := ctx.Value(traceIDKey{}).(string); ok {
		return id
	}
	return ""
}

// StartReconcileSpan creates a Span for a controller-runtime Reconcile iteration.
// It extracts the trace context from the CR's annotations to establish a parent-child
// relationship with the sandbox-manager root Span. Multiple Reconcile iterations
// for the same user operation produce sibling Spans (same TraceID, different SpanID).
//
// The controller never originates traces: every trace starts at a sandbox-manager
// request. If the CR carries no valid trace-context annotation (e.g., a sandbox
// paused or resumed via kubectl, or a pool sandbox created by SandboxSet), a
// no-op Span is returned, so neither the Reconcile Span nor any child Span
// started by StartControllerSpan becomes an orphan root trace.
//
// This function is for controller Reconcile entry points only. To instrument
// an operation inside a Reconcile, use StartControllerSpan + EndSpan instead.
//
// IMPORTANT: The caller must invoke this AFTER all early-return paths that indicate
// "no work to do" (e.g., Sandbox not found, terminal state, expectation unsatisfied).
// This avoids creating noise Spans for no-op Reconciles.
func StartReconcileSpan(ctx context.Context, obj client.Object) (context.Context, trace.Span) {
	// Extract trace context from CR annotations.
	annotations := obj.GetAnnotations()
	ctx = ExtractTraceContext(ctx, annotations)
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx, trace.SpanFromContext(context.Background())
	}

	// Attach a fresh write flag so downstream writes issued through the
	// write-tracking client can mark this Reconcile as having performed real
	// work. Reconcile and EnsureSandbox* Spans with neither a write nor a
	// failure are dropped by FilteringSpanProcessor (see EndSpan). Skipped
	// entirely when tracing is disabled so mode "none" pays not even the
	// context allocation.
	if Enabled() {
		ctx = withWriteFlag(ctx)
	}

	tracer := Tracer(controllerTracerName)
	attrs := []attribute.KeyValue{
		attribute.String(AttrSandboxID, string(obj.GetUID())),
		attribute.String(AttrSandboxNamespace, obj.GetNamespace()),
		attribute.String(AttrSandboxName, obj.GetName()),
	}
	ctx, span := tracer.Start(ctx, SpanControllerReconcile,
		trace.WithAttributes(attrs...),
		trace.WithSpanKind(trace.SpanKindInternal),
	)
	// Store trace ID in context so callers can inject it into their logger
	// for unified trace-log correlation across manager and controller.
	if span.SpanContext().TraceID().IsValid() {
		ctx = context.WithValue(ctx, traceIDKey{}, span.SpanContext().TraceID().String())
	}
	return ctx, span
}

// StartControllerSpan starts a child Span for a specific controller-side
// operation (e.g. CreatePod, DeletePod) within the trace carried by ctx.
// Together with EndSpan it is the only pair of functions needed to instrument
// a piece of controller code:
//
//	ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerCreatePod)
//	err := c.Create(ctx, pod)
//	tracing.EndSpan(ctx, span, err)
//
// Parameters:
//   - ctx: context carrying the parent Span, e.g. the one returned by
//     StartReconcileSpan or an enclosing StartControllerSpan. If it carries no
//     valid parent Span (tracing disabled, or called outside a traced entry
//     point), a no-op Span is returned so instrumentation stays zero-cost and
//     never creates orphan root Spans.
//   - name: Span name; use one of the SpanController* constants in this file.
//     Span names are purely observational: whether the enclosing Reconcile is
//     retained is decided by the write-tracking client (any Kubernetes write)
//     and by failures, never by which Spans were created.
//   - attrs: optional attributes built with attribute.String/Int/... and the
//     Attr* keys in this file.
//
// Returns the context carrying the new Span (pass it to the instrumented
// call) and the Span itself (pass it to EndSpan).
func StartControllerSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	// If no valid parent span exists in ctx, return noop to avoid orphan spans.
	if !trace.SpanFromContext(ctx).SpanContext().IsValid() {
		return ctx, trace.SpanFromContext(context.Background())
	}

	tracer := Tracer(controllerTracerName)
	opts := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindInternal),
	}
	if len(attrs) > 0 {
		opts = append(opts, trace.WithAttributes(attrs...))
	}
	return tracer.Start(ctx, name, opts...)
}

// StartManagerRootSpan starts the root Span of a sandbox-manager trace. It is
// meant for request entry points only (one call per HTTP request, in the web
// framework); everything below the entry point uses StartManagerSpan.
//
//	ctx, rootSpan := tracing.StartManagerRootSpan(ctx, "POST /sandboxes", requestID)
//	defer func() { tracing.EndSpan(ctx, rootSpan, err) }()
//
// The closure around EndSpan is required, not stylistic; see EndSpan.
//
// Parameters:
//   - ctx: the incoming request context. It must NOT already carry a Span:
//     the manager originates traces, so this call always creates a root.
//   - name: Span name describing the request, conventionally "METHOD /path".
//   - requestID: the normalized request ID (32 hex chars, no hyphens). It is
//     stored in ctx so the custom IDGenerator makes TraceID == requestID
//     (unified trace-log correlation), and recorded as the request.id
//     attribute.
//
// Returns the context carrying the root Span (pass it to middlewares and the
// handler) and the Span itself (pass it to EndSpan).
func StartManagerRootSpan(ctx context.Context, name, requestID string) (context.Context, trace.Span) {
	// Store the request ID so the custom IDGenerator uses it as TraceID.
	ctx = WithRequestID(ctx, requestID)
	return Tracer(managerTracerName).Start(ctx, name,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String(AttrRequestID, requestID)),
	)
}

// StartManagerSpan starts a child Span for a specific sandbox-manager
// operation (e.g. ClaimSandbox, CreateSnapshot) within the trace carried by
// ctx. Together with EndSpan it is the only pair of functions needed to
// instrument a piece of manager code:
//
//	func (m *SandboxManager) ClaimSandbox(ctx context.Context, ...) (sandbox infra.Sandbox, err error) {
//	    ctx, span := tracing.StartManagerSpan(ctx, tracing.SpanManagerClaimSandbox)
//	    defer func() { tracing.EndSpan(ctx, span, err) }()
//	    ...
//
// The closure around EndSpan is required, not stylistic; see EndSpan.
//
// Unlike StartControllerSpan it has no no-op guard: the manager originates
// traces, so a call without a parent Span (e.g. a background task) simply
// starts a new root trace instead of being silently dropped.
//
// Parameters:
//   - ctx: context carrying the parent Span, e.g. the one installed by
//     StartManagerRootSpan or an enclosing StartManagerSpan.
//   - name: Span name; use one of the SpanManager*/SpanInfra*/SpanProxy*
//     constants in this file.
//   - attrs: optional attributes built with attribute.String/Int/... and the
//     Attr* keys in this file.
//
// Returns the context carrying the new Span (pass it to the instrumented
// call) and the Span itself (pass it to EndSpan).
func StartManagerSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	opts := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindInternal),
	}
	if len(attrs) > 0 {
		opts = append(opts, trace.WithAttributes(attrs...))
	}
	return Tracer(managerTracerName).Start(ctx, name, opts...)
}

// EndSpan ends a Span and records the outcome of the instrumented operation
// in a single call. It is the single closing function for Spans created by
// any of the Start* helpers above (StartReconcileSpan, StartControllerSpan,
// StartManagerRootSpan, StartManagerSpan):
//
//	tracing.EndSpan(ctx, span, err)
//
// When the instrumented operation has more than one exit point, register the
// call with a deferred closure over a named error result:
//
//	func doSomething(ctx context.Context) (err error) {
//	    ctx, span := tracing.StartManagerSpan(ctx, tracing.SpanManagerDoSomething)
//	    defer func() { tracing.EndSpan(ctx, span, err) }()
//
// The closure is mandatory: it must never be "simplified" to
// defer tracing.EndSpan(ctx, span, err). Arguments of a deferred call are
// evaluated when the defer statement executes, not when the deferred call
// runs (https://go.dev/ref/spec#Defer_statements), so err would be captured
// while still nil and every failure would be recorded as codes.Ok. Nothing
// fails loudly when that happens - the Span still closes, traces are still
// exported and tests still pass; the only symptom is that failed operations
// look successful in trace UIs, which is exactly the kind of bug tracing is
// supposed to surface.
//
// Parameters:
//   - ctx: the context returned by the Start call that created the Span.
//   - span: the Span to end.
//   - err: the error returned by the instrumented operation, nil on success.
//     The Span status is set to codes.Error with err's message when err is
//     non-nil, and to codes.Ok otherwise, so failed operations stand out in
//     trace UIs such as Jaeger. EndSpan is policy-neutral about error
//     classification: benign errors (e.g. an AlreadyExists that a call site
//     treats as idempotent success) must be normalized to nil by the call
//     site before calling EndSpan, because the same error can be a genuine
//     failure elsewhere (e.g. a create name collision).
//
// In addition, a Reconcile-scoped Span (one whose context carries the write
// flag installed by StartReconcileSpan) is marked no-op and dropped by the
// FilteringSpanProcessor when the Reconcile performed no write operation and
// no Span in the iteration failed, keeping empty Reconcile iterations out of
// exported traces. A Span that itself ends with a non-nil error is never
// marked no-op, and its failure also retains the whole iteration (including
// the Reconcile Span, which is ended afterwards with a nil error), so failing
// Reconciles stay visible instead of being silently dropped. Spans outside a
// Reconcile (e.g. sandbox-manager request handling) carry no write flag and
// are always exported.
func EndSpan(ctx context.Context, span trace.Span, err error) {
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		// Flag the iteration as failed so this Span and the rest of the
		// iteration (including the Reconcile Span) are retained below.
		markFailed(ctx)
	} else {
		span.SetStatus(codes.Ok, "")
	}
	if _, scoped := ctx.Value(writeFlagKey{}).(*writeFlag); scoped && err == nil && !hasWrite(ctx) && !hasFailed(ctx) {
		span.SetAttributes(attribute.Bool(AttrReconcileNoop, true))
	}
	span.End()
}
