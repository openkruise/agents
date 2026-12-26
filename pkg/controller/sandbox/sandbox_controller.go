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

package sandbox

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"reflect"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	"github.com/openkruise/agents/pkg/discovery"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/pausedretention"
	"github.com/openkruise/agents/pkg/revision"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxroute"
	crroute "github.com/openkruise/agents/pkg/sandboxroute/projection"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
	timeoututils "github.com/openkruise/agents/pkg/utils/timeout"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

func init() {
	flag.IntVar(&concurrentReconciles, "sandbox-workers", concurrentReconciles, "Max concurrent reconciles for Sandbox controller.")
	flag.DurationVar(&maxPendingTimeout, "max-pending-timeout", maxPendingTimeout,
		"Maximum time a Sandbox may remain Pending before consuming its SandboxSet startup budget. "+
			"Values below 15s are normalized to 15s and values above 3590s are capped at 3590s.")
	flag.DurationVar(&recycleTimeout, "recycle-timeout", recycleTimeout, "Timeout for sandbox recycle operations.")
	flag.DurationVar(&recycleGracePeriod, "recycle-grace-period", recycleGracePeriod, "Grace period after recycle before sandbox returns to pool.")
	flag.DurationVar(&recycleFailureShutdownGrace, "recycle-failure-shutdown-grace", recycleFailureShutdownGrace, "Grace period before shutting down a sandbox after recycle failure.")
	flag.StringVar(&csiResetSignalDir, "csi-reset-signal-dir", csiResetSignalDir,
		"Directory inside the sandbox where a reset signal file is written before recycle when the sandbox carries CSI mounts, "+
			"so a stopping csi-sidecar can unmount stale volumes during prestop/SIGTERM. Empty disables the behavior.")
	flag.StringVar(&csiResetSignalFileName, "csi-reset-signal-file", csiResetSignalFileName,
		"Name of the reset signal file written into --csi-reset-signal-dir before recycle.")
	flag.StringVar(&checkpointIDAnnotationKey, "checkpoint-id-annotation-key", checkpointIDAnnotationKey,
		"Annotation key for the checkpoint ID used to restore the pod's writable layer during CheckpointRestore upgrade. "+
			"If empty, no checkpoint ID annotation is set on pods.")
}

var (
	concurrentReconciles        = 500
	sandboxControllerKind       = agentsv1alpha1.GroupVersion.WithKind("Sandbox")
	maxPendingTimeout           = 50 * time.Second
	recycleTimeout              = 60 * time.Second
	recycleGracePeriod          = 10 * time.Second
	recycleFailureShutdownGrace = 5 * time.Minute
	csiResetSignalDir           = ""
	csiResetSignalFileName      = "reset"
	checkpointIDAnnotationKey   = ""
)

const (
	eventReasonSandboxTerminating = "SandboxTerminating"
	minimumPendingTimeout         = 15 * time.Second
	maximumPendingTimeout         = 3590 * time.Second
	checkpointCreationWaitTimeout = 5 * time.Minute
	checkpointWaitRequeueInterval = 5 * time.Second
	// The total sync budget covers sender readiness, parallel requests, and retries,
	// bounding the additional network waiting in reconcile.
	controllerRouteSyncTimeout = 200 * time.Millisecond
	// staleCacheRequeueInterval bounds the retry after the resourceVersion
	// expectation guard times out, so a pending transition (e.g. a wake) is
	// retried shortly instead of being deferred to the next informer resync.
	staleCacheRequeueInterval = 5 * time.Second
)

// MaxPendingTimeout returns the normalized process-wide Sandbox Pending timeout.
func MaxPendingTimeout() time.Duration {
	return min(max(maxPendingTimeout, minimumPendingTimeout), maximumPendingTimeout)
}

type sandboxPhaseTransition struct {
	oldPhase agentsv1alpha1.SandboxPhase
	newPhase agentsv1alpha1.SandboxPhase
}

var sandboxPhaseTransitionMessages = map[sandboxPhaseTransition]string{
	{oldPhase: "", newPhase: agentsv1alpha1.SandboxPending}:                              "Start sandbox",
	{oldPhase: agentsv1alpha1.SandboxPending, newPhase: agentsv1alpha1.SandboxRunning}:   "Sandbox started",
	{oldPhase: agentsv1alpha1.SandboxRunning, newPhase: agentsv1alpha1.SandboxPaused}:    "Pause sandbox",
	{oldPhase: agentsv1alpha1.SandboxPaused, newPhase: agentsv1alpha1.SandboxResuming}:   "Resume sandbox",
	{oldPhase: agentsv1alpha1.SandboxPaused, newPhase: agentsv1alpha1.SandboxRunning}:    "Resume sandbox",
	{oldPhase: agentsv1alpha1.SandboxResuming, newPhase: agentsv1alpha1.SandboxRunning}:  "Sandbox resumed",
	{oldPhase: agentsv1alpha1.SandboxRunning, newPhase: agentsv1alpha1.SandboxUpgrading}: "Upgrade sandbox",
	{oldPhase: agentsv1alpha1.SandboxPaused, newPhase: agentsv1alpha1.SandboxUpgrading}:  "Upgrade paused sandbox",
	{oldPhase: agentsv1alpha1.SandboxUpgrading, newPhase: agentsv1alpha1.SandboxRunning}: "Sandbox upgraded",
	{oldPhase: agentsv1alpha1.SandboxRunning, newPhase: agentsv1alpha1.SandboxRecycling}: "Recycle sandbox",
	{oldPhase: agentsv1alpha1.SandboxRecycling, newPhase: agentsv1alpha1.SandboxRunning}: "Sandbox recycled",
}

var sandboxPhaseTargetMessages = map[agentsv1alpha1.SandboxPhase]string{
	agentsv1alpha1.SandboxSucceeded: "Sandbox succeeded",
	agentsv1alpha1.SandboxFailed:    "Sandbox failed",
}

// Enqueuer is the contract the Sandbox controller depends on for async
// metric cleanup. sandboxmetricsgc.Reconciler satisfies it.
type Enqueuer interface {
	Enqueue(namespace, name string)
}

// Add registers the sandbox controller. runtimeTLSBundle is the client TLS
// bundle for reaching TLS-capable agent-runtimes; nil disables runtime TLS
// for this controller (all sandboxes are served over the legacy paths).
// syncRouteWithPeers is an optional active route sync callback; nil disables sync.
func Add(mgr manager.Manager, metricsCleanup Enqueuer, runtimeTLSBundle *runtimeclient.TLSBundle, syncRouteWithPeers func(context.Context, sandboxroute.Route) error) error {
	if !utilfeature.DefaultFeatureGate.Enabled(features.SandboxGate) || !discovery.DiscoverGVK(sandboxControllerKind) {
		return nil
	}
	if metricsCleanup == nil {
		return fmt.Errorf("sandbox: metricsCleanup enqueuer is required")
	}
	if effective := MaxPendingTimeout(); effective != maxPendingTimeout {
		klog.Warningf("Invalid max-pending-timeout %s; using %s", maxPendingTimeout, effective)
	}

	rateLimiter := core.NewRateLimiter()
	recorder := mgr.GetEventRecorderFor("sandbox")
	// A hook attempt synchronously occupies one reconcile worker until the
	// command exits or times out. Limit hooks to one quarter of the workers so
	// ordinary Sandbox lifecycle reconciles retain most of the worker capacity.
	// The floor of 8 keeps small deployments from serializing every hook
	// through a single slot (e.g. --sandbox-workers=4) while still bounding
	// hook concurrency below the reconcile pool.
	lifecycleHooks := core.NewLifecycleHookManager(max(8, concurrentReconciles/4),
		core.NewPauseResumeLifecycleHookFunc(runtimeTLSBundle), recorder)
	// Wrap the client so any Kubernetes write performed anywhere in this
	// controller's call tree marks the Reconcile iteration as real work,
	// keeping it from being dropped as no-op by the FilteringSpanProcessor.
	// With tracing disabled this returns the manager's client unwrapped.
	cli := tracing.NewWriteTrackingClient(mgr.GetClient())
	checkpointControl := core.NewCheckpointControl(cli, recorder)
	podControl := core.NewPodControl(cli, recorder, core.GeneratePodFromSandbox)
	podControl.SetCheckpointIDAnnotationKey(checkpointIDAnnotationKey)
	// The runtime client TLS material is the single switch for runtime HTTPS:
	// it both enables the client side (below) and lets new pods advertise the
	// capability, so a stamped sandbox is always one this controller can reach.
	podControl.SetAdvertiseRuntimeTLS(runtimeTLSBundle != nil)
	err := (&SandboxReconciler{
		Client:            cli,
		Scheme:            mgr.GetScheme(),
		checkpointControl: checkpointControl,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:            cli,
			APIReader:         mgr.GetAPIReader(),
			Recorder:          recorder,
			RateLimiter:       rateLimiter,
			LifecycleHooks:    lifecycleHooks,
			CheckpointControl: checkpointControl,
			PodControl:        podControl,
			RuntimeTLSBundle:  runtimeTLSBundle,
			RecycleConfig: core.SandboxRecycleConfig{
				Timeout:                recycleTimeout,
				GracePeriod:            recycleGracePeriod,
				FailureShutdownGrace:   recycleFailureShutdownGrace,
				CSIResetSignalDir:      csiResetSignalDir,
				CSIResetSignalFileName: csiResetSignalFileName,
			},
		}),
		rateLimiter:    rateLimiter,
		lifecycleHooks: lifecycleHooks,
		metricsCleanup: metricsCleanup,
		recorder:       recorder,
		// Only a controller that writes the checkpoint ID annotation restores
		// shared checkpoints, so only it can have marked one in use.
		releaseCheckpointsInUse: checkpointIDAnnotationKey != "",

		syncRouteWithPeers: syncRouteWithPeers,
	}).SetupWithManager(mgr)
	if err != nil {
		return err
	}
	klog.Infof("Started SandboxReconciler successfully")
	return nil
}

// SandboxReconciler reconciles a Sandbox object
type SandboxReconciler struct {
	client.Client
	Scheme            *runtime.Scheme
	controls          map[string]core.SandboxControl
	rateLimiter       *core.RateLimiter
	lifecycleHooks    *core.LifecycleHookManager
	checkpointControl *core.CheckpointControl
	metricsCleanup    Enqueuer
	recorder          record.EventRecorder
	messageRegexCache compiledMessageRegexCache
	// releaseCheckpointsInUse enables releasing the shared checkpoints a
	// sandbox's pod was restored from once that pod is gone.
	releaseCheckpointsInUse bool

	syncRouteWithPeers func(context.Context, sandboxroute.Route) error
}

// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxtemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=checkpoints,verbs=get;list;watch;create;delete;patch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=trafficpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxes/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=pods/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core,resources=pods/ephemeralcontainers,verbs=get;update;patch
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;update;patch
// +kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps.kruise.io,resources=podprobemarkers,verbs=get;list;watch;create;update;patch;delete

func (r *SandboxReconciler) Reconcile(ctx context.Context, req ctrl.Request) (crl ctrl.Result, err error) {
	// Fetch the sandbox instance first: the name of the Pod serving a Sandbox is
	// only knowable from the Sandbox's own recorded pointer, so the Pod lookup has
	// to follow. Reconcile requests therefore always carry a Sandbox key.
	box := &agentsv1alpha1.Sandbox{}
	err = r.Get(ctx, req.NamespacedName, box)
	if err != nil {
		if errors.IsNotFound(err) {
			box.Namespace = req.NamespacedName.Namespace
			box.Name = req.NamespacedName.Name
			core.ResourceVersionExpectations.Delete(box)
			core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
			forgetSandboxCreationResult(req.Namespace, req.Name)
			r.rateLimiter.Forget(req.Namespace, req.Name)
			r.metricsCleanup.Enqueue(req.NamespacedName.Namespace, req.NamespacedName.Name)
			// A resumed sandbox has no finalizer, so the checkpoint its pod
			// was restored from may still be marked in use when the sandbox
			// is gone. The pod's deletion event brings its name back here.
			// The Sandbox is fetched first, so the pod has to be looked up
			// here: a pod that outlived its Sandbox still maps the artifacts.
			if r.releaseCheckpointsInUse {
				orphan := &corev1.Pod{}
				key := types.NamespacedName{Namespace: req.Namespace, Name: agentsv1alpha1.PodNameFor(box)}
				switch err := r.Get(ctx, key, orphan); {
				case err == nil:
					// The pod is still there; keep the mark until it is gone.
				case errors.IsNotFound(err):
					return reconcile.Result{}, r.checkpointControl.ReleaseCheckpointRestorePods(ctx, req.Namespace, req.Name)
				default:
					return reconcile.Result{}, err
				}
			}
		}
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(box))

	// fetch pod
	pod := &corev1.Pod{}
	podKey := types.NamespacedName{Namespace: box.Namespace, Name: agentsv1alpha1.PodNameFor(box)}
	switch err = r.Get(ctx, podKey, pod); {
	case client.IgnoreNotFound(err) != nil:
		return reconcile.Result{}, err
	case errors.IsNotFound(err):
		// A missing Pod is a normal steady state (paused, terminated, not yet
		// created), not an error to surface to the workqueue.
		pod, err = nil, nil
	}
	if pod != nil && box.Status.PodInfo.Name != "" && !utils.IsPodOwnedBySandbox(pod, box) {
		logger.Error(
			fmt.Errorf("pod %s/%s is not owned by sandbox %s/%s", pod.Namespace, pod.Name, box.Namespace, box.Name),
			"Sandbox status bound pod owner reference no longer belongs to sandbox",
			"sandboxUID", box.UID,
			"pod", klog.KObj(pod), "podOwner", metav1.GetControllerOf(pod))
		return reconcile.Result{}, nil
	}
	// Record sandbox lifecycle metrics on every reconcile
	recordSandboxMetrics(box, pod)

	if box.Spec.Template == nil {
		if !box.DeletionTimestamp.IsZero() {
			newStatus := box.Status.DeepCopy()
			args := core.EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus}
			return r.handleTerminating(ctx, args)
		}
		logger.Info("sandbox template is nil, and ignore")
		return reconcile.Result{}, nil
	}

	logger.Info("Began to process Sandbox for reconcile")
	if result, wait := r.waitForExpectations(ctx, logger, box, pod); wait {
		return result, nil
	}

	defer func() { r.applyCreationRateLimitRequeue(ctx, box, &crl, err) }()

	newStatus := box.Status.DeepCopy()
	if box.Annotations == nil {
		box.Annotations = map[string]string{}
	}

	// Create the Reconcile span before the first operation that may write
	// resources or fail (PVC ensure, hash annotation, timers, status update),
	// so those operations are covered by the trace. Iterations that turn out
	// to be pure reads are dropped by FilteringSpanProcessor, so starting the
	// span this early does not produce noise.
	ctx, reconcileSpan := tracing.StartReconcileSpan(ctx, box)
	reconcileSpan.SetAttributes(attribute.String(tracing.AttrSandboxPhase, string(box.Status.Phase)))
	ctx, logger = annotateReconcileSpan(ctx, logger, box, reconcileSpan)
	// End the Reconcile span with the final Reconcile error via defer: a
	// failing iteration is marked failed and always retained even when the
	// error path is not wrapped in its own child span. Keep the closure: a
	// direct defer tracing.EndSpan(ctx, reconcileSpan, err) would evaluate err
	// while still nil and record every failed Reconcile as successful.
	defer func() { tracing.EndSpan(ctx, reconcileSpan, err) }()

	if err := r.releaseCheckpointsAfterPodGone(ctx, box, pod); err != nil {
		return reconcile.Result{}, err
	}

	args := core.EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus}

	// ensure sandbox terminating
	if !box.DeletionTimestamp.IsZero() {
		return r.reconcileTerminating(ctx, logger, args)
	}

	// Process VolumeClaimTemplates for persistent data recovery during sleep/wake operations
	if err := r.ensureVolumeClaimTemplates(ctx, box); err != nil {
		logger.Error(err, "failed to ensure volume claim templates")
		return reconcile.Result{}, err
	}

	// if sandbox phase = Failed, Success
	if isSandboxCompletedPhase(box.Status.Phase) {
		return r.handleCompletedSandboxShutdown(ctx, box, metav1.Now())
	}

	// add hash annotation for in-place update detection
	if box, err = r.addSandboxHashAnnotation(ctx, box); err != nil {
		return reconcile.Result{}, err
	}

	// Check ShutdownTime and PauseTime.
	result, done, timerErr := r.checkTimers(ctx, box, metav1.Now())
	if done {
		return result, timerErr
	}
	requeueAfter := result.RequeueAfter

	// calculate sandbox status
	var shouldRequeue bool
	newStatus, shouldRequeue = r.calculateStatus(ctx, args)
	if shouldRequeue {
		return reconcile.Result{RequeueAfter: requeueAfter}, r.updateSandboxStatus(ctx, *newStatus, box)
	}

	if box.Status.Phase != newStatus.Phase {
		logger.Info("Sandbox phase started", "phase", string(newStatus.Phase), "previousPhase", string(box.Status.Phase))
	}

	// Refresh the phase attribute now that calculateStatus determined the
	// phase this iteration actually handles.
	reconcileSpan.SetAttributes(attribute.String(tracing.AttrSandboxPhase, string(newStatus.Phase)))

	phaseBefore := newStatus.Phase

	var earlyResult *reconcile.Result
	var endPhaseSpan func(error)
	requeueAfter, earlyResult, endPhaseSpan, err = r.ensurePhase(ctx, logger, args, newStatus.Phase, requeueAfter)
	if endPhaseSpan != nil {
		// The closure captures err via the named return variable so every exit
		// path ends the Paused span exactly once with the final error.
		defer func() { endPhaseSpan(err) }()
	}
	if earlyResult != nil {
		return *earlyResult, err
	}
	if err != nil {
		if retErr := r.updateSandboxStatus(ctx, *newStatus, box); retErr != nil {
			logger.Error(retErr, "failed to persist upgrade status on error")
		}
		return reconcile.Result{}, err
	}
	if newStatus.Phase != phaseBefore {
		logger.Info("Sandbox phase finished", "phase", string(phaseBefore), "nextPhase", string(newStatus.Phase))
	}

	// Handle auto-pause policy (probe-driven pause/resume decisions).
	// Evaluated after calculateStatus and Ensure* so that probe conditions
	// synced in the current reconcile cycle are available. Phase transitions
	// triggered by Spec.Paused patching take effect in the next reconcile.
	if autoPauseTakesOver(box) {
		autoPauseRequeue, err := r.handleAutoPause(ctx, box, newStatus)
		if err != nil {
			return ctrl.Result{}, err
		}
		if autoPauseRequeue > 0 {
			requeueAfter = earlierRequeue(requeueAfter, autoPauseRequeue)
		}
	}

	return ctrl.Result{RequeueAfter: requeueAfter}, r.updateSandboxStatus(ctx, *newStatus, box)
}

// waitForExpectations gates the reconcile on scale and resourceVersion
// expectations. A true wait return means the caller must return the result
// and wait for cache events (or a short retry when the cache is known stale).
func (r *SandboxReconciler) waitForExpectations(ctx context.Context, logger klog.Logger, box *agentsv1alpha1.Sandbox, pod *corev1.Pod) (reconcile.Result, bool) {
	if pod != nil {
		core.ScaleExpectation.ObserveScale(utils.GetControllerKey(box), expectations.Create, pod.Name)
	}
	if isSatisfied, unsatisfiedDuration, _ := core.ScaleExpectation.SatisfiedExpectations(utils.GetControllerKey(box)); !isSatisfied {
		if unsatisfiedDuration < expectations.ExpectationTimeout {
			logger.Info("Not satisfied ScaleExpectation for Sandbox, wait for cache event")
			return reconcile.Result{RequeueAfter: expectations.ExpectationTimeout - unsatisfiedDuration}, true
		}
		logger.Info("ScaleExpectation unsatisfied overtime for Sandbox, wait for cache event timeout", "timeout", unsatisfiedDuration)
		core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
	}
	// If resourceVersion expectations have not satisfied yet, just skip this reconcile
	core.ResourceVersionExpectations.Observe(box)
	if isSatisfied, unsatisfiedDuration := core.ResourceVersionExpectations.IsSatisfied(box); !isSatisfied {
		if unsatisfiedDuration < expectations.ExpectationTimeout {
			logger.Info("Not satisfied resourceVersion for Sandbox, wait for cache event")
			return reconcile.Result{RequeueAfter: expectations.ExpectationTimeout - unsatisfiedDuration}, true
		}
		logger.Info("ResourceVersionExpectations unsatisfied overtime for Sandbox, wait for cache event timeout", "timeout", unsatisfiedDuration)
		core.ResourceVersionExpectations.Delete(box)
		// The cache is known to be stale relative to our last write. Rather than
		// reconcile against it (which can compute a no-op transition and then
		// return a far-future requeueAfter, deferring a pending wake to the next
		// informer resync), retry shortly so the cache has time to catch up.
		return reconcile.Result{RequeueAfter: staleCacheRequeueInterval}, true
	}

	if pod != nil {
		core.ResourceVersionExpectations.Observe(pod)
		if isSatisfied, unsatisfiedDuration := core.ResourceVersionExpectations.IsSatisfied(pod); !isSatisfied {
			if unsatisfiedDuration < expectations.ExpectationTimeout {
				klog.FromContext(ctx).Info("Not satisfied resourceVersion for Pod, wait for cache event", "pod", klog.KObj(pod))
				return reconcile.Result{RequeueAfter: expectations.ExpectationTimeout - unsatisfiedDuration}, true
			}
			klog.FromContext(ctx).Info("ResourceVersionExpectations unsatisfied overtime for Pod, wait for cache event timeout", "pod", klog.KObj(pod), "timeout", unsatisfiedDuration)
			core.ResourceVersionExpectations.Delete(pod)
			// Do not continue with a known-stale cached Pod; requeue briefly before reading it again.
			return reconcile.Result{RequeueAfter: staleCacheRequeueInterval}, true
		}
	}
	return reconcile.Result{}, false
}

// applyCreationRateLimitRequeue extends the requeue for high-priority sandboxes
// still tracked by the creation rate limiter. It runs deferred with the final
// reconcile error: a failed iteration must not consume rate-limit budget.
func (r *SandboxReconciler) applyCreationRateLimitRequeue(ctx context.Context, box *agentsv1alpha1.Sandbox, crl *ctrl.Result, err error) {
	if !utilfeature.DefaultFeatureGate.Enabled(features.SandboxCreatePodRateLimitGate) ||
		!core.IsHighPrioritySandbox(ctx, box) || err != nil {
		return
	}

	// At this point, the sandbox status may have changed, so we need to process it
	if inCreatingTrack := r.rateLimiter.UpdateRateLimiter(box); inCreatingTrack {
		requeueDuration := box.CreationTimestamp.Time.Add(time.Duration(core.MaxSandboxCreateDelay()) * time.Second).Sub(time.Now())
		// Keep an earlier requeue, such as a ShutdownTime or PauseTime deadline.
		crl.RequeueAfter = earlierRequeue(crl.RequeueAfter, requeueDuration)
	}
}

// annotateReconcileSpan records condition values at the start of this Reconcile
// iteration so the before->after transition is visible when comparing this span
// with the child updateSandboxStatus span. It extends the given logger (which
// keeps its sandbox key-value) with the trace ID and, when present, the user
// operation that started the trace (propagated via baggage in the CR
// annotation) so logs can be filtered by operation, and returns the context
// carrying that logger.
func annotateReconcileSpan(ctx context.Context, logger klog.Logger, box *agentsv1alpha1.Sandbox, span trace.Span) (context.Context, klog.Logger) {
	for _, cond := range box.Status.Conditions {
		span.SetAttributes(attribute.String(
			tracing.AttrConditionPrefix+cond.Type,
			fmt.Sprintf("%s:%s", cond.Status, cond.Reason),
		))
	}
	if traceID := tracing.TraceIDFromContext(ctx); traceID != "" {
		logValues := []any{tracing.TraceIDLogKey, traceID}
		if op := tracing.TraceOperationFromContext(ctx); op != "" {
			logValues = append(logValues, tracing.TraceOperationLogKey, op)
		}
		logger = logger.WithValues(logValues...)
		ctx = klog.NewContext(ctx, logger)
	}
	return ctx, logger
}

// reconcileTerminating drives deletion of a sandbox whose DeletionTimestamp is
// set, logging the start and successful finish of the delete flow.
func (r *SandboxReconciler) reconcileTerminating(ctx context.Context, logger klog.Logger, args core.EnsureFuncArgs) (ctrl.Result, error) {
	box := args.Box
	if box.Status.Phase != agentsv1alpha1.SandboxFailed && box.Status.Phase != agentsv1alpha1.SandboxSucceeded {
		logger.Info("Sandbox Delete started", "previousPhase", string(box.Status.Phase))
	}
	result, termErr := r.handleTerminating(ctx, args)
	if termErr == nil {
		logger.Info("Sandbox Delete finished")
	}
	return result, termErr
}

// ensurePhase runs the phase-specific Ensure* control for the calculated status
// phase and returns the merged requeue delay. A non-nil result means the caller
// must return it directly without persisting status. A non-nil endSpan must be
// deferred with the caller's final reconcile error: the Paused span deliberately
// records the outcome of the whole iteration, including the final status write.
func (r *SandboxReconciler) ensurePhase(ctx context.Context, logger klog.Logger, args core.EnsureFuncArgs, phase agentsv1alpha1.SandboxPhase, requeueAfter time.Duration) (time.Duration, *reconcile.Result, func(error), error) {
	switch phase {
	case agentsv1alpha1.SandboxPending:
		ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerEnsureSandboxRunning)
		// Keep the ShutdownTime/PauseTime requeue: a Pod that stays Pending
		// (e.g. unschedulable) sends no further events.
		runningRequeue, runningErr := r.getControl(args.Pod).EnsureSandboxRunning(ctx, args)
		tracing.EndSpan(ctx, span, runningErr)
		return earlierRequeue(requeueAfter, runningRequeue), nil, nil, runningErr
	case agentsv1alpha1.SandboxRunning:
		ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerEnsureSandboxUpdated)
		updatedRequeue, updateErr := r.getControl(args.Pod).EnsureSandboxUpdated(ctx, args)
		tracing.EndSpan(ctx, span, updateErr)
		return earlierRequeue(requeueAfter, updatedRequeue), nil, nil, updateErr
	case agentsv1alpha1.SandboxPaused:
		ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerEnsureSandboxPaused)
		endSpan := func(err error) { tracing.EndSpan(ctx, span, err) }
		// A zero requeue means the pre-pause gates are clear: the pause may
		// proceed to EnsureSandboxPaused, which is idempotent for a pause an
		// earlier controller already completed.
		requeue, prepareErr := r.preparePausedPhase(ctx, args)
		if prepareErr != nil {
			return 0, &reconcile.Result{}, endSpan, prepareErr
		}
		if requeue > 0 {
			return earlierRequeue(requeueAfter, requeue), nil, endSpan, nil
		}
		// Once the pre-pause checkpoint gate and the PrePause hook are done (or
		// the pause was already completed by an earlier controller, which
		// preparePausedPhase short-circuits without executing the hook),
		// EnsureSandboxPaused drives the pause state machine to completion
		// (Paused reaches Status=True once the pod is fully deleted for Stop, or
		// once pod deletion is accepted for checkpoint-based pauses) and is
		// idempotent once pause finishes.
		return requeueAfter, nil, endSpan, r.getControl(args.Pod).EnsureSandboxPaused(ctx, args)
	case agentsv1alpha1.SandboxResuming:
		ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerEnsureSandboxResumed)
		// Once the resume succeeds, run the common resume finalization: drop
		// the Paused condition and remove the pause finalizer.
		resumeErr := r.getControl(args.Pod).EnsureSandboxResumed(ctx, args)
		resumedCond := sandboxobservation.Condition(args.NewStatus, string(agentsv1alpha1.SandboxConditionResumed))
		if resumeErr == nil && resumedCond != nil && resumedCond.Status == metav1.ConditionTrue {
			// Retirement must succeed before the resume is finalised: finishing
			// here with an old Succeeded checkpoint still present would restore
			// that stale state on the next pause.
			if finErr := r.finalizeResumePhase(ctx, args); finErr != nil {
				tracing.EndSpan(ctx, span, finErr)
				return requeueAfter, nil, nil, finErr
			}
		}
		tracing.EndSpan(ctx, span, resumeErr)
		return requeueAfter, nil, nil, resumeErr
	case agentsv1alpha1.SandboxUpgrading:
		ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerEnsureSandboxUpgraded)
		upgradeErr := r.getControl(args.Pod).EnsureSandboxUpgraded(ctx, args)
		tracing.EndSpan(ctx, span, upgradeErr)
		if deadline := core.InstallerUpgradeDeadline(args.Box, args.NewStatus); !deadline.IsZero() {
			requeueAfter = earlierRequeue(requeueAfter, max(time.Until(deadline), time.Millisecond))
			if upgradeErr != nil {
				// Controller-runtime ignores RequeueAfter on errors, so schedule bounded retries explicitly.
				logger.Error(upgradeErr, "installer upgrade will retry before its deadline")
				requeueAfter = earlierRequeue(requeueAfter, time.Second)
				upgradeErr = nil
			}
		}
		return requeueAfter, nil, nil, upgradeErr
	case agentsv1alpha1.SandboxRecycling:
		ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerEnsureSandboxRecycled)
		recycleRequeue, recycleErr := r.getControl(args.Pod).EnsureSandboxRecycled(ctx, args)
		tracing.EndSpan(ctx, span, recycleErr)
		// Keep the timer requeue from checkTimers: a retained failed recycle
		// waits for its ShutdownTime while EnsureSandboxRecycled returns 0.
		return earlierRequeue(requeueAfter, recycleRequeue), nil, nil, recycleErr
	default:
		logger.Info("sandbox status phase is invalid", "phase", args.Box.Status.Phase)
		return 0, &reconcile.Result{RequeueAfter: requeueAfter}, nil, nil
	}
}

func earlierRequeue(current, candidate time.Duration) time.Duration {
	if candidate <= 0 {
		return current
	}
	if current <= 0 || candidate < current {
		return candidate
	}
	return current
}

// preparePausedPhase drives everything that must happen before the
// control-specific EnsureSandboxPaused logic may run: it initializes the
// Paused condition (adding the pause finalizer and seeding the PrePauseHook
// marker), sets Ready to false, waits for any in-progress external Checkpoint,
// and executes the prePause hook to a terminal result. It returns the
// requeue delay the caller should schedule while a gate is still open
// (checkpoint poll interval or the hook's retry hint); zero means the pause
// may proceed to EnsureSandboxPaused, which is idempotent for a pause an
// earlier controller already completed.
func (r *SandboxReconciler) preparePausedPhase(ctx context.Context, args core.EnsureFuncArgs) (time.Duration, error) {
	box, newStatus := args.Box, args.NewStatus
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(box))
	cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
	if cond == nil {
		// Add finalizer on first entry into paused state to ensure
		// controller-mediated cleanup if the sandbox is deleted while paused.
		if !controllerutil.ContainsFinalizer(box, core.SandboxFinalizer) {
			if _, err := utils.PatchFinalizer(ctx, r.Client, box, utils.AddFinalizerOpType, core.SandboxFinalizer); err != nil {
				return 0, fmt.Errorf("failed to add finalizer for paused sandbox: %w", err)
			}
			logger.Info("Add finalizer for paused sandbox")
		}
		cond = &metav1.Condition{
			Type:               string(agentsv1alpha1.SandboxConditionPaused),
			Status:             metav1.ConditionFalse,
			Reason:             agentsv1alpha1.SandboxPausedReasonPending,
			LastTransitionTime: metav1.Now(),
		}
		utils.SetSandboxCondition(newStatus, *cond)
		r.lifecycleHooks.BeginPrePause(box, newStatus)
		logger.Info("Paused condition initialized")
	}
	// The paused phase sets condition ready to false.
	if rCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionReady)); rCond != nil && rCond.Status == metav1.ConditionTrue {
		rCond.Status = metav1.ConditionFalse
		rCond.LastTransitionTime = metav1.Now()
		utils.SetSandboxCondition(newStatus, *rCond)
		logger.Info("The paused phase sets condition ready to false")
	}

	// The hook executes in the same reconcile that seeds its marker: the
	// command's terminal result and the seeded conditions persist in one
	// status write. A crash after execution but before that write replays the
	// command on restart, which the at-least-once hook contract permits.
	waiting, waitErr := r.waitForExistingCheckpoint(ctx, args, cond)
	if waitErr != nil {
		return 0, waitErr
	}
	if waiting {
		return checkpointWaitRequeueInterval, nil
	}

	// A completed pause is terminal for this cycle. In particular, do not
	// synthesize or execute PrePause when a newer controller observes a pause
	// that an older controller already completed. EnsureSandboxPaused's
	// idempotent completion handling takes over from here.
	if cond.Status == metav1.ConditionTrue {
		return 0, nil
	}

	hookProgress := r.lifecycleHooks.ReconcilePrePause(ctx, box, args.Pod, args.NewStatus)
	if !hookProgress.Terminal {
		// Non-terminal (no execution slot): retry with the hook's own delay.
		if hookProgress.RequeueAfter > 0 {
			return hookProgress.RequeueAfter, nil
		}
		return checkpointWaitRequeueInterval, nil
	}
	// Terminal result: the pod may be deleted in the same reconcile. The
	// terminal condition and the deletion share one status write; if that
	// write fails the reconcile errors and retries, replaying the command
	// within the at-least-once contract.
	return 0, nil
}

// waitForExistingCheckpoint gates the pause on Checkpoints created outside the
// pause flow: while one is pending or creating, the pause must wait. Only the
// initial pause entry is gated; once this controller starts its own
// checkpoint, CheckpointControl is responsible for driving that checkpoint.
func (r *SandboxReconciler) waitForExistingCheckpoint(ctx context.Context, args core.EnsureFuncArgs, cond *metav1.Condition) (bool, error) {
	box, newStatus := args.Box, args.NewStatus
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(box))
	if cond.Status != metav1.ConditionFalse ||
		(cond.Reason != agentsv1alpha1.SandboxPausedReasonPending &&
			cond.Reason != agentsv1alpha1.SandboxPausedReasonWaitingForExistingCheckpoint) {
		return false, nil
	}
	checkpoints := &agentsv1alpha1.CheckpointList{}
	if err := r.List(ctx, checkpoints,
		client.InNamespace(box.Namespace),
		client.MatchingFields{fieldindex.IndexNameForCheckpointSandboxName: box.Name},
		client.UnsafeDisableDeepCopy,
	); err != nil {
		return false, fmt.Errorf("failed to list checkpoints for sandbox %s/%s: %w", box.Namespace, box.Name, err)
	}
	now := time.Now()
	activeCheckpoints := make([]*agentsv1alpha1.Checkpoint, 0, len(checkpoints.Items))
	for i := range checkpoints.Items {
		checkpoint := &checkpoints.Items[i]
		if !checkpoint.DeletionTimestamp.IsZero() ||
			(checkpoint.Status.Phase != "" &&
				checkpoint.Status.Phase != agentsv1alpha1.CheckpointPending &&
				checkpoint.Status.Phase != agentsv1alpha1.CheckpointCreating) {
			continue
		}
		if !checkpoint.CreationTimestamp.IsZero() && now.Sub(checkpoint.CreationTimestamp.Time) > checkpointCreationWaitTimeout {
			logger.Info("Ignore timed-out in-progress checkpoint before pause",
				"checkpoint", klog.KObj(checkpoint), "phase", checkpoint.Status.Phase,
				"age", now.Sub(checkpoint.CreationTimestamp.Time))
			continue
		}
		activeCheckpoints = append(activeCheckpoints, checkpoint)
	}

	var blockingCheckpoint *agentsv1alpha1.Checkpoint
	if len(activeCheckpoints) > 0 {
		blockingCheckpoint = slices.MaxFunc(activeCheckpoints, func(a, b *agentsv1alpha1.Checkpoint) int {
			return cmp.Or(
				a.CreationTimestamp.Time.Compare(b.CreationTimestamp.Time),
				cmp.Compare(b.Name, a.Name),
			)
		})
	}
	if blockingCheckpoint != nil {
		phase := string(blockingCheckpoint.Status.Phase)
		if phase == "" {
			phase = "<empty>"
		}
		message := fmt.Sprintf("Pause is waiting for existing checkpoint %s to complete (phase: %s)", blockingCheckpoint.Name, phase)
		recordEvent := cond.Reason != agentsv1alpha1.SandboxPausedReasonWaitingForExistingCheckpoint || cond.Message != message
		cond.Reason = agentsv1alpha1.SandboxPausedReasonWaitingForExistingCheckpoint
		cond.Message = message
		utils.SetSandboxCondition(newStatus, *cond)
		if recordEvent && r.recorder != nil {
			r.recorder.Event(box, corev1.EventTypeNormal, agentsv1alpha1.SandboxPausedReasonWaitingForExistingCheckpoint, message)
		}
		logger.Info("Wait for in-progress checkpoint before pause",
			"checkpoint", klog.KObj(blockingCheckpoint), "phase", blockingCheckpoint.Status.Phase)
		return true, nil
	}
	// Restore the initial pause state once no in-progress checkpoint blocks the
	// flow, so CheckpointControl can start and report its own checkpoint state.
	if cond.Reason == agentsv1alpha1.SandboxPausedReasonWaitingForExistingCheckpoint || cond.Message != "" {
		cond.Reason = agentsv1alpha1.SandboxPausedReasonPending
		cond.Message = ""
		utils.SetSandboxCondition(newStatus, *cond)
	}
	return false, nil
}

// finalizeResumePhase performs the common cleanup once a resume succeeds,
// mirroring preparePausedPhase on the pause side: it drops the Paused
// condition, which was kept through Resuming, and the probe state left behind
// by the pod the pause deleted, so the next pause cycle starts fresh. It also
// reclaims the checkpoint the resume just consumed and removes the finalizer
// added when the sandbox entered the paused phase.
//
// Reclaiming the checkpoint is what keeps "a sandbox holds at most one active
// checkpoint at a time" true for the next pause: ensureCheckpointCR treats any
// checkpoint the sandbox still owns as the current round's, so a spent one
// left behind makes the next pause skip its own dump and the following resume
// restore the state captured by the previous pause. Deleting the CR is what
// releases the artifacts too - the node agent reclaims them through its
// finalizer - so the disk is never freed without the CR going first.
//
// Checkpoint cleanup and finalizer removal are both best-effort: a failure is
// logged but does not block the resume, because EnsureSandboxTerminated
// removes the finalizer as a fallback when the sandbox is deleted, and a
// checkpoint left behind is reclaimed by the sandbox's owner reference.
func (r *SandboxReconciler) finalizeResumePhase(ctx context.Context, args core.EnsureFuncArgs) error {
	box, newStatus := args.Box, args.NewStatus
	utils.RemoveSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
	resetProbeDrivenState(newStatus)
	// Only a Hibernate pause records a checkpoint, so only it has one to
	// reclaim here. Scoping the cleanup to that strategy keeps checkpoints a
	// sandbox owns for any other reason out of the resume path.
	if box.Spec.PauseStrategy != nil && box.Spec.PauseStrategy.Type == agentsv1alpha1.PauseStrategyHibernate {
		// Retirement must succeed before the resume is finalised: finishing here
		// with an old Succeeded checkpoint still present would restore that stale
		// state on the next pause. Returning the error requeues the reconcile.
		if err := r.checkpointControl.CleanupCheckpoints(ctx, box); err != nil {
			return err
		}
	}
	if !controllerutil.ContainsFinalizer(box, core.SandboxFinalizer) {
		return nil
	}
	if _, err := utils.PatchFinalizer(ctx, r.Client, box, utils.RemoveFinalizerOpType, core.SandboxFinalizer); err != nil {
		klog.FromContext(ctx).Error(err, "failed to remove finalizer after resume, proceeding anyway", "sandbox", klog.KObj(box))
		return nil
	}
	klog.FromContext(ctx).Info("Removed finalizer after resume", "sandbox", klog.KObj(box))
	return nil
}

func sandboxRouteDeletion(box *agentsv1alpha1.Sandbox) sandboxroute.Route {
	// Peer deletion uses resource identity and version, including for instances
	// that never acquired a public ID.
	return sandboxroute.Route{
		Namespace:       box.Namespace,
		Name:            box.Name,
		ResourceVersion: box.ResourceVersion,
		State:           sandboxstate.Dead,
	}
}

func (r *SandboxReconciler) handleTerminating(ctx context.Context, args core.EnsureFuncArgs) (ctrl.Result, error) {
	pod, box, _ := args.Pod, args.Box, args.NewStatus
	reservedFailed := sandboxobservation.IsReservedFailedSandbox(box.Labels)
	if r.syncRouteWithPeers != nil && (reservedFailed || utils.IsSandboxDelivered(box) || sandboxtemplate.VersionOwnerReference(box) != nil) {
		// Use the observed deleting object and its RV; NotFound carries no version evidence and must not fabricate a deletion fence.
		route := sandboxRouteDeletion(box)
		var err error
		if !reservedFailed {
			route, err = crroute.FromSandbox(box)
			route.State = sandboxstate.Dead
		}
		if err == nil {
			syncCtx, cancel := context.WithTimeout(ctx, controllerRouteSyncTimeout)
			err = r.syncRouteWithPeers(syncCtx, route)
			cancel()
		}
		if err != nil {
			klog.FromContext(ctx).Error(err, "failed to sync terminating Sandbox route", "sandbox", klog.KObj(box))
		}
	}
	// A retained Sandbox may outlive its Pod. Start runtime cleanup even if
	// looking up the SessionService or repairing retention metadata fails.
	if pod != nil {
		recordEvent := pod.DeletionTimestamp.IsZero()
		if err := r.getControl(pod).EnsureSandboxTerminated(ctx, args); err != nil {
			return ctrl.Result{}, err
		}
		if recordEvent {
			r.recordSandboxTerminatingEvent(box)
		}
	}
	if controllerutil.ContainsFinalizer(box, sessionbinding.SessionRetentionFinalizer) {
		changed, err := r.reconcileSessionRetention(ctx, box)
		if err != nil {
			return ctrl.Result{}, err
		}
		if changed {
			// Reobserve metadata before removing the Sandbox finalizer.
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
	}
	if pod == nil {
		return ctrl.Result{}, r.getControl(nil).EnsureSandboxTerminated(ctx, args)
	}
	return ctrl.Result{}, nil
}

// reconcileSessionRetention restores discovery for a live owner or releases orphaned bindings.
func (r *SandboxReconciler) reconcileSessionRetention(ctx context.Context, box *agentsv1alpha1.Sandbox) (changed bool, err error) {
	if owner := metav1.GetControllerOf(box); owner != nil {
		if owner.Kind != "SessionService" || owner.APIVersion != agentsv1alpha1.GroupVersion.String() {
			return false, nil
		}
		var parent agentsv1alpha1.SessionService
		err := r.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: owner.Name}, &parent)
		if err != nil && !errors.IsNotFound(err) {
			return false, fmt.Errorf("get SessionService for retained Sandbox %s: %w", box.Name, err)
		}
		if err == nil && parent.UID == owner.UID && parent.DeletionTimestamp.IsZero() {
			if box.Labels[sessionbinding.SessionServiceUIDLabel] == string(owner.UID) {
				return false, nil
			}
			// Keep the journal for migration or Strict expiry under its verified owner.
			updated := box.DeepCopy()
			if updated.Labels == nil {
				updated.Labels = make(map[string]string)
			}
			updated.Labels[sessionbinding.SessionServiceUIDLabel] = string(owner.UID)
			if err := r.Patch(ctx, updated, client.MergeFromWithOptions(box, client.MergeFromWithOptimisticLock{})); err != nil {
				return false, fmt.Errorf("restore SessionService UID label on Sandbox %s: %w", box.Name, err)
			}
			klog.FromContext(ctx).V(1).Info("Restored SessionService membership label", "sandbox", klog.KObj(box), "sandboxUID", box.UID, "sessionService", klog.KObj(&parent))
			return true, nil
		}
	}
	updated := box.DeepCopy()
	controllerutil.RemoveFinalizer(updated, sessionbinding.SessionRetentionFinalizer)
	if updated.Annotations == nil {
		updated.Annotations = map[string]string{}
	}
	updated.Annotations[sessionbinding.BindingsAnnotation] = "{}"
	if err := r.Patch(ctx, updated, client.MergeFromWithOptions(box, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, fmt.Errorf("release orphaned Sandbox %s session retention: %w", box.Name, err)
	}
	klog.FromContext(ctx).V(1).Info("Released orphaned session retention", "sandbox", klog.KObj(box), "sandboxUID", box.UID)
	return true, nil
}

func isSandboxCompletedPhase(phase agentsv1alpha1.SandboxPhase) bool {
	return phase == agentsv1alpha1.SandboxFailed || phase == agentsv1alpha1.SandboxSucceeded
}

func pauseTimeReached(pauseTime *metav1.Time, now metav1.Time) bool {
	return pauseTime != nil && !pauseTime.After(now.Time)
}

func (r *SandboxReconciler) addSandboxHashAnnotation(ctx context.Context, box *agentsv1alpha1.Sandbox) (*agentsv1alpha1.Sandbox, error) {
	if !box.DeletionTimestamp.IsZero() || box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] != "" {
		return box, nil
	}

	originObj := box.DeepCopy()
	patch := client.MergeFrom(box)
	if originObj.Annotations == nil {
		originObj.Annotations = make(map[string]string)
	}
	_, hashImmutablePart := revision.HashPodTemplate(box.Spec.Template)
	originObj.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = hashImmutablePart
	patchCtx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerPatchSandbox)
	err := client.IgnoreNotFound(r.Patch(patchCtx, originObj, patch))
	tracing.EndSpan(patchCtx, span, err)
	if err != nil {
		klog.FromContext(ctx).Error(err, "failed to patch sandbox hash annotation", "sandbox", klog.KObj(box))
		return nil, fmt.Errorf("failed to patch hash annotation: %w", err)
	}
	klog.FromContext(ctx).Info("patch sandbox hash annotation success", "sandbox", klog.KObj(box))
	return originObj, nil
}

func (r *SandboxReconciler) updateSandboxStatus(ctx context.Context, newStatus agentsv1alpha1.SandboxStatus, box *agentsv1alpha1.Sandbox) error {
	if reflect.DeepEqual(box.Status, newStatus) {
		return nil
	}
	oldPhase := box.Status.Phase
	var oldRoute sandboxroute.Route
	var oldRouteErr error
	if r.syncRouteWithPeers != nil && (utils.IsSandboxDelivered(box) || sandboxtemplate.VersionOwnerReference(box) != nil) {
		oldRoute, oldRouteErr = crroute.FromSandbox(box)
	}

	// phase.after records the phase this status patch writes. It has
	// independent value on the shouldRequeue early-return path, where the
	// Reconcile span's phase attribute has not been refreshed; the full
	// before->after transition is recorded in logs and K8s Events.
	statusAttrs := []attribute.KeyValue{
		attribute.String(tracing.AttrPhaseAfter, string(newStatus.Phase)),
	}
	for _, cond := range newStatus.Conditions {
		statusAttrs = append(statusAttrs, attribute.String(
			tracing.AttrConditionPrefix+cond.Type,
			fmt.Sprintf("%s:%s", cond.Status, cond.Reason),
		))
	}
	ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerUpdateStatus, statusAttrs...)

	type podInfoPatch struct {
		agentsv1alpha1.PodInfo
		PodIP string `json:"podIP"`
	}
	// The UID precondition keeps a same-name replacement from receiving this
	// status or reporting its completion. Completion counting is best-effort
	// under concurrent writers because the cached old status is not CAS-guarded.
	patchBytes, err := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{"uid": box.UID},
		"status": struct {
			agentsv1alpha1.SandboxStatus
			// Explicit null removes abandoned conditions despite omitempty on SandboxStatus.
			Conditions []metav1.Condition `json:"conditions"`
			PodInfo    podInfoPatch       `json:"podInfo"`
		}{
			SandboxStatus: newStatus,
			Conditions:    newStatus.Conditions,
			PodInfo:       podInfoPatch{PodInfo: newStatus.PodInfo, PodIP: newStatus.PodInfo.PodIP},
		},
	})
	if err != nil {
		tracing.EndSpan(ctx, span, err)
		return fmt.Errorf("marshal sandbox status patch: %w", err)
	}
	rcvObject := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: box.Namespace, Name: box.Name}}
	err = r.Status().Patch(ctx, rcvObject, client.RawPatch(types.MergePatchType, patchBytes))
	tracing.EndSpan(ctx, span, client.IgnoreNotFound(err))
	if errors.IsNotFound(err) {
		// No status write occurred: leave expectations, metrics and box untouched.
		return nil
	}
	if err != nil {
		klog.FromContext(ctx).Error(err, "update sandbox status failed", "sandbox", klog.KObj(box), "patchStatus", string(patchBytes))
		return err
	}
	core.ResourceVersionExpectations.Expect(rcvObject)
	reservedFailed := sandboxobservation.IsReservedFailedSandbox(rcvObject.Labels)
	if r.syncRouteWithPeers != nil && (reservedFailed || utils.IsSandboxDelivered(rcvObject) || sandboxtemplate.VersionOwnerReference(rcvObject) != nil) {
		newRoute := sandboxRouteDeletion(rcvObject)
		var routeErr error
		if !reservedFailed {
			newRoute, routeErr = crroute.FromSandbox(rcvObject)
			routeErr = cmp.Or(oldRouteErr, routeErr)
		}
		if routeErr != nil {
			klog.FromContext(ctx).Error(routeErr, "failed to project Sandbox route, skipping peer sync", "sandbox", klog.KObj(box))
		} else if reservedFailed ||
			(newRoute.State != sandboxstate.Dead && (oldRoute.CanRouteTraffic() != newRoute.CanRouteTraffic() || oldRoute.IP != newRoute.IP)) {
			// Status is already persisted; peer sync is best-effort acceleration, while informers ensure eventual convergence.
			syncCtx, cancel := context.WithTimeout(ctx, controllerRouteSyncTimeout)
			err := r.syncRouteWithPeers(syncCtx, newRoute)
			cancel()
			if err != nil {
				klog.FromContext(ctx).Error(err, "failed to sync Sandbox route with peers", "sandbox", klog.KObj(box))
			}
		}
	}
	recordSandboxLifecycleCompletions(box, rcvObject.Status, newStatus)
	klog.FromContext(ctx).Info("update sandbox status success", "sandbox", klog.KObj(box), "status", utils.DumpJson(newStatus))
	box.ResourceVersion = rcvObject.ResourceVersion
	box.Status = newStatus
	r.recordSandboxPhaseEvent(box, oldPhase, newStatus)
	// Update metrics after status change (pod=nil: container metrics already recorded in Reconcile)
	recordSandboxMetrics(box, nil)
	return nil
}

func (r *SandboxReconciler) recordSandboxPhaseEvent(box *agentsv1alpha1.Sandbox, oldPhase agentsv1alpha1.SandboxPhase, newStatus agentsv1alpha1.SandboxStatus) {
	if r.recorder == nil || oldPhase == newStatus.Phase || newStatus.Phase == "" {
		return
	}

	eventType := corev1.EventTypeNormal
	if newStatus.Phase == agentsv1alpha1.SandboxFailed {
		eventType = corev1.EventTypeWarning
	}
	message := sandboxPhaseEventMessage(oldPhase, newStatus.Phase)
	if newStatus.Message != "" {
		message = fmt.Sprintf("%s: %s", message, newStatus.Message)
	}
	r.recorder.Event(box, eventType, sandboxPhaseEventReason(newStatus.Phase), message)
}

func (r *SandboxReconciler) recordSandboxTerminatingEvent(box *agentsv1alpha1.Sandbox) {
	if r.recorder == nil || box == nil || box.DeletionTimestamp.IsZero() {
		return
	}
	r.recorder.Eventf(box, corev1.EventTypeNormal, eventReasonSandboxTerminating,
		"Sandbox deletion is in progress from phase %s", phaseForEvent(box.Status.Phase))
}

func sandboxPhaseEventMessage(oldPhase, newPhase agentsv1alpha1.SandboxPhase) string {
	if message, ok := sandboxPhaseTransitionMessages[sandboxPhaseTransition{oldPhase: oldPhase, newPhase: newPhase}]; ok {
		return message
	}
	if message, ok := sandboxPhaseTargetMessages[newPhase]; ok {
		return message
	}
	return fmt.Sprintf("Sandbox phase changed from %s to %s", phaseForEvent(oldPhase), newPhase)
}

func sandboxPhaseEventReason(phase agentsv1alpha1.SandboxPhase) string {
	if phase == "" {
		return "SandboxPhaseChanged"
	}
	return "Sandbox" + string(phase)
}

func phaseForEvent(phase agentsv1alpha1.SandboxPhase) string {
	if phase == "" {
		return "<empty>"
	}
	return string(phase)
}

func (r *SandboxReconciler) calculateStatus(ctx context.Context, args core.EnsureFuncArgs) (*agentsv1alpha1.SandboxStatus, bool) {
	pod, box, newStatus := args.Pod, args.Box, args.NewStatus
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(box))

	hash, _ := revision.HashPodTemplate(box.Spec.Template)
	newStatus.ObservedGeneration = box.Generation
	newStatus.UpdateRevision = hash
	if newStatus.Phase == "" {
		newStatus.Phase = agentsv1alpha1.SandboxPending
	}

	switch newStatus.Phase {
	case agentsv1alpha1.SandboxPending:
		// A leftover pod from a previous sandbox generation with the same name
		// (issue #756) must not drive status: treat it as absent so its terminal
		// phase cannot complete the new sandbox.
		if pod != nil {
			if _, stale := core.StaleSandboxPodOwner(pod, box); stale {
				pod = nil
			}
		}
		updateStatusIfPodCompleted(pod, newStatus)
		if isSandboxCompletedPhase(newStatus.Phase) {
			return newStatus, true
		}
	case agentsv1alpha1.SandboxRunning:
		// Recycle trigger takes priority over Pod terminal detection.
		// If recycle is requested, always enter Recycling regardless of Pod state —
		// doRecycle's terminal phase check properly handles dead Pods via
		// handleRecycleFailed (which deletes the sandbox and cleans up metadata).
		// This prevents the sandbox from getting stuck in Failed with dirty
		// claim metadata when the Pod dies between claim-release and the next reconcile.
		if isRecycleTriggered(box) {
			if hasPVCVolumes(box) {
				r.rejectRecycle(ctx, box, newStatus, "recycle is not supported for sandboxes with persistent volume claims")
			} else {
				logger.Info("Detected recycle trigger")
				newStatus.Phase = agentsv1alpha1.SandboxRecycling
				utils.RemoveSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionRecycling))
				break
			}
		}

		// Pod terminal detection (only when recycle is NOT triggered)
		if pod == nil || !pod.DeletionTimestamp.IsZero() {
			newStatus.Phase = agentsv1alpha1.SandboxFailed
			newStatus.Message = "Pod Not Found"
		} else {
			updateStatusIfPodCompleted(pod, newStatus)
		}
		if isSandboxCompletedPhase(newStatus.Phase) {
			return newStatus, true
		}

		// If a pod template change requires the upgrade lifecycle, transition to Upgrading
		// first; otherwise, if the sandbox is paused, transition to Paused.
		// To prevent loss of state information, the state immediately before Paused must currently be Running.
		// Note: upgrade detection takes priority over spec.paused for all sandboxes. A user
		// pausing a running sandbox with a pending template change will see it upgrade first
		// and pause afterwards. This is intentional — upgrading from Running is safer than
		// upgrading from Paused (which requires a resume-then-upgrade detour).
		requiresInstall := core.RequiresInstallerUpgrade(box) &&
			box.Spec.UpgradePolicy.PatchVersion != "" &&
			box.Spec.UpgradePolicy.PatchVersion != box.Status.InstalledPatchVersion
		if requiresInstall ||
			(newStatus.UpdateRevision != box.Status.UpdateRevision &&
				(core.RequiresPodReplacementUpgrade(box) || core.RequiresInplaceUpgrade(box))) {
			if requiresInstall {
				logger.Info("Detected installer upgrade trigger",
					"patchVersion", box.Spec.UpgradePolicy.PatchVersion,
					"installedPatchVersion", box.Status.InstalledPatchVersion)
			} else {
				logger.Info("Detected upgrade trigger",
					"oldRevision", box.Status.UpdateRevision,
					"newRevision", newStatus.UpdateRevision)
			}
			newStatus.Phase = agentsv1alpha1.SandboxUpgrading
			utils.RemoveSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
			// Entering Upgrading from Running must not carry a Paused condition.
			utils.RemoveSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
			if requiresInstall {
				newStatus.UpgradingPatchVersion = box.Spec.UpgradePolicy.PatchVersion
				// Persist the attempt token before executing hooks or injecting an installer.
				return newStatus, true
			}
		} else if box.Spec.Paused {
			// The paused and resumed condition are exclusive
			utils.RemoveSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionResumed))
			newStatus.Phase = agentsv1alpha1.SandboxPaused
		}

	case agentsv1alpha1.SandboxPaused:
		// Paused state does not support recycle; reject immediately.
		if isRecycleTriggered(box) {
			r.rejectRecycle(ctx, box, newStatus, "recycle is not supported in Paused state")
		}

		cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
		// When pause has completed successfully, check for resume first so
		// that an explicit un-pause takes priority over upgrade. Only when
		// the sandbox is still paused do we check for the upgrade trigger
		// annotation.
		if cond != nil && cond.Status == metav1.ConditionTrue {
			if !box.Spec.Paused {
				// Do NOT remove SandboxConditionPaused here: it is kept through
				// Resuming and removed by finalizeResumePhase once Resumed=True.
				newStatus.Phase = agentsv1alpha1.SandboxResuming
				rCond := metav1.Condition{
					Type:               string(agentsv1alpha1.SandboxConditionResumed),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
					LastTransitionTime: metav1.Now(),
				}
				utils.SetSandboxCondition(newStatus, rCond)
			} else if box.Annotations[agentsv1alpha1.AnnotationUpgradeResumeTrigger] == agentsv1alpha1.True {
				// Two-phase upgrade: the annotation triggers resume with the
				// OLD template. The actual template patch happens in phase 2
				// after resume succeeds (SandboxUpgradingReasonResumeSucceed).
				logger.Info("Detected upgrade resume trigger annotation")
				newStatus.Phase = agentsv1alpha1.SandboxUpgrading
				utils.RemoveSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				// Do NOT remove SandboxConditionPaused here: the upgrade Resuming stage
				// relies on it to decide whether the sandbox must be woken up first.
				if core.RequiresInstallerUpgrade(box) {
					newStatus.UpgradingPatchVersion = box.Spec.UpgradePolicy.PatchVersion
					return newStatus, true
				}
			}
		} else {
			// Sandbox is still pausing, not ready for upgrade or resume.
			// Preserve the old UpdateRevision so that template changes
			// (e.g., from SandboxUpdateOps) can be detected once the pause
			// completes. If we let the new hash propagate here, the status
			// update would persist it, and when the pause finishes the
			// revision comparison would see no change — silently skipping
			// the upgrade.
			newStatus.UpdateRevision = box.Status.UpdateRevision
			logger.Info("sandbox pause not completed yet")
		}

	case agentsv1alpha1.SandboxRecycling:
		// Recycle lifecycle (progress checking, grace period, success/failure
		// transitions) is handled entirely by EnsureSandboxRecycled.

	case agentsv1alpha1.SandboxUpgrading:
		if core.RequiresInstallerUpgrade(box) {
			if policy := box.Spec.UpgradePolicy; policy.PatchVersion != "" &&
				policy.PatchVersion != newStatus.UpgradingPatchVersion {
				upgradeCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				if upgradeCond == nil {
					newStatus.UpgradingPatchVersion = policy.PatchVersion
					return newStatus, true
				}
				if upgradeCond.Status == metav1.ConditionFalse &&
					(upgradeCond.Reason == agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed ||
						upgradeCond.Reason == agentsv1alpha1.SandboxUpgradingReasonInstallingFailed ||
						upgradeCond.Reason == agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed) {
					logger.Info("patch version changed during installer upgrade, resetting condition Upgrading reason",
						"previousReason", upgradeCond.Reason,
						"patchVersion", policy.PatchVersion,
						"upgradingPatchVersion", newStatus.UpgradingPatchVersion)
					upgradeCond.Reason = agentsv1alpha1.SandboxUpgradingReasonPreUpgrade
					upgradeCond.Message = ""
					utils.SetSandboxCondition(newStatus, *upgradeCond)
					newStatus.UpgradingPatchVersion = policy.PatchVersion
					return newStatus, true
				}
			}
		} else if newStatus.UpdateRevision != box.Status.UpdateRevision {
			// This indicates the podTemplate has changed again during an ongoing upgrade.
			// Determine the resume step after the desired template changes during an ongoing upgrade.
			upgradeCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
			if upgradeCond != nil {
				resumeReason := determineUpgradeResumeReason(pod, newStatus, upgradeCond)
				logger.Info("podTemplate changed during upgrade, resetting condition Upgrading reason",
					"previousReason", upgradeCond.Reason,
					"oldRevision", box.Status.UpdateRevision,
					"newRevision", newStatus.UpdateRevision,
					"resumeReason", resumeReason)
				upgradeCond.Reason = resumeReason
				upgradeCond.Message = ""
				utils.SetSandboxCondition(newStatus, *upgradeCond)
			}
		}
	}
	// When the revision changes and the sandbox is not upgraded through an
	// UpgradePolicy, the InplaceUpdate condition left by the previous round must
	// be cleared, otherwise the new round may reuse its terminal state.
	if newStatus.UpdateRevision != box.Status.UpdateRevision && !core.RequiresUpgradeSandbox(box) {
		utils.RemoveSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
	}
	return newStatus, false
}

// isRecycleTriggered returns true when the recycle annotation and the recycle-enabled
// annotation are both set to "true" on the sandbox.
func isRecycleTriggered(box *agentsv1alpha1.Sandbox) bool {
	return box.Annotations[agentsv1alpha1.AnnotationCleanup] == agentsv1alpha1.True &&
		box.Annotations[agentsv1alpha1.AnnotationCleanupEnabled] == agentsv1alpha1.True
}

// hasPVCVolumes returns true if the sandbox has VolumeClaimTemplates or its pod
// template references any PersistentVolumeClaim volumes.
func hasPVCVolumes(box *agentsv1alpha1.Sandbox) bool {
	if len(box.Spec.VolumeClaimTemplates) > 0 {
		return true
	}
	if box.Spec.Template != nil {
		for _, vol := range box.Spec.Template.Spec.Volumes {
			if vol.PersistentVolumeClaim != nil {
				return true
			}
		}
	}
	return false
}

// rejectRecycle sets a Recycling condition with reason RecycleRejected and records a
// Warning event. The sandbox stays in its current phase (Running or Paused).
// The msg parameter provides the specific rejection reason.
func (r *SandboxReconciler) rejectRecycle(ctx context.Context, box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus, msg string) {
	// Avoid duplicate events if the condition is already set to RecycleRejected
	// with the same message.
	if existing := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionRecycling)); existing != nil &&
		existing.Reason == agentsv1alpha1.SandboxRecyclingReasonRejected && existing.Message == msg {
		return
	}

	utils.SetSandboxCondition(newStatus, metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionRecycling),
		Status:             metav1.ConditionFalse,
		Reason:             agentsv1alpha1.SandboxRecyclingReasonRejected,
		Message:            msg,
		LastTransitionTime: metav1.Now(),
	})

	if r.recorder != nil {
		r.recorder.Event(box, corev1.EventTypeWarning, agentsv1alpha1.SandboxRecyclingReasonRejected, msg)
	}

	klog.FromContext(ctx).Info("Recycling rejected", "sandbox", klog.KObj(box), "reason", msg)
}

func determineUpgradeResumeReason(
	pod *corev1.Pod,
	newStatus *agentsv1alpha1.SandboxStatus,
	upgradeCond *metav1.Condition,
) string {
	if upgradeCond == nil || !utilfeature.DefaultFeatureGate.Enabled(features.SandboxUpgradeResumeFromFailedStepGate) {
		return agentsv1alpha1.SandboxUpgradingReasonPreUpgrade
	}

	switch upgradeCond.Reason {
	case agentsv1alpha1.SandboxUpgradingReasonResuming:
		return agentsv1alpha1.SandboxUpgradingReasonResuming
	case agentsv1alpha1.SandboxUpgradingReasonResumeSucceed:
		// Template was patched after resume succeeded.
		// Proceed to PreUpgrade to start the actual upgrade.
		return agentsv1alpha1.SandboxUpgradingReasonPreUpgrade
	case agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed:
		return agentsv1alpha1.SandboxUpgradingReasonPreUpgrade
	case agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed:
		return agentsv1alpha1.SandboxUpgradingReasonUpgradePod
	case agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed:
		if pod != nil && pod.Labels[agentsv1alpha1.PodLabelTemplateHash] == newStatus.UpdateRevision {
			return agentsv1alpha1.SandboxUpgradingReasonPostUpgrade
		}
		return agentsv1alpha1.SandboxUpgradingReasonUpgradePod
	default:
		return agentsv1alpha1.SandboxUpgradingReasonPreUpgrade
	}
}

func updateStatusIfPodCompleted(pod *corev1.Pod, newStatus *agentsv1alpha1.SandboxStatus) {
	if pod == nil || !pod.DeletionTimestamp.IsZero() {
		return
	}
	if pod.Status.Phase == corev1.PodSucceeded {
		newStatus.Phase = agentsv1alpha1.SandboxSucceeded
		newStatus.Message = "Pod status phase is Succeeded"
	} else if pod.Status.Phase == corev1.PodFailed {
		newStatus.Phase = agentsv1alpha1.SandboxFailed
		newStatus.Message = "Pod status phase is Failed"
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *SandboxReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrentReconciles}).
		For(&agentsv1alpha1.Sandbox{}).
		Named("sandbox-controller").
		Watches(&agentsv1alpha1.Sandbox{}, &SandboxEventHandler{}).
		Watches(&corev1.Pod{}, &SandboxPodEventHandler{}).
		Watches(&agentsv1alpha1.Checkpoint{}, &CheckpointEventHandler{})
	if discovery.DiscoverGVK(agentsv1alpha1.GroupVersion.WithKind("SessionService")) {
		b = b.Watches(&agentsv1alpha1.SessionService{}, r.sessionServiceDeletionHandler())
	}
	return b.Complete(r)
}

// ensureVolumeClaimTemplates creates and ensures PVCs exist for persistent data recovery during sleep/wake operations
func (r *SandboxReconciler) ensureVolumeClaimTemplates(ctx context.Context, box *agentsv1alpha1.Sandbox) error {
	if len(box.Spec.VolumeClaimTemplates) == 0 {
		return nil
	}

	for _, template := range box.Spec.VolumeClaimTemplates {
		// Generate PVC name based on template name and sandbox name
		pvcName, err := core.GeneratePVCName(template.Name, box.Name)
		if err != nil {
			klog.FromContext(ctx).Error(err, "failed to generate PVC name", "sandbox", klog.KObj(box), "template", template.Name)
			return err
		}

		// Create PVC object based on the template
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      pvcName,
				Namespace: box.Namespace,
			},
			Spec: template.Spec,
		}

		// Set the sandbox as the owner of the PVC to align their lifecycles
		if err = ctrl.SetControllerReference(box, pvc, r.Scheme); err != nil {
			klog.FromContext(ctx).Error(err, "failed to set sandbox as owner of PVC", "sandbox", klog.KObj(box), "pvc", pvcName)
			return err
		}

		// Check if PVC already exists
		existingPVC := &corev1.PersistentVolumeClaim{}
		err = r.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: pvcName}, existingPVC)

		if err == nil {
			klog.FromContext(ctx).Info("PVC already exists for persistent data recovery", "sandbox", klog.KObj(box), "pvc", pvcName)
			continue
		}

		if !errors.IsNotFound(err) {
			klog.FromContext(ctx).Error(err, "failed to get PVC", "sandbox", klog.KObj(box), "pvc", pvcName)
			return err
		}

		pvcCtx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerCreatePVC)
		err = r.Create(pvcCtx, pvc)
		tracing.EndSpan(pvcCtx, span, client.IgnoreAlreadyExists(err))
		if err == nil {
			klog.FromContext(ctx).Info("created PVC for persistent data recovery", "sandbox", klog.KObj(box), "pvc", pvcName)
			continue
		}

		if !errors.IsAlreadyExists(err) {
			klog.FromContext(ctx).Error(err, "failed to create PVC", "sandbox", klog.KObj(box), "pvc", pvcName)
			return err
		}
		klog.FromContext(ctx).Info("PVC already exists after create attempt", "sandbox", klog.KObj(box), "pvc", pvcName)
	}

	return nil
}

func (r *SandboxReconciler) checkTimers(ctx context.Context, box *agentsv1alpha1.Sandbox, now metav1.Time) (ctrl.Result, bool, error) {
	// Skip timers during reuse unless the reuse has reached a terminal
	// failure state. Only then can ShutdownTime set by reuse failure be handled.
	// handleRecycleFailed be processed. Using != avoids needing to update
	// this check when new in-progress reasons are added in the future.
	if box.Status.Phase == agentsv1alpha1.SandboxRecycling {
		recycleCond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionRecycling))
		if recycleCond == nil ||
			(recycleCond.Reason != agentsv1alpha1.SandboxRecyclingReasonFailed &&
				recycleCond.Reason != agentsv1alpha1.SandboxRecyclingReasonTimeout) {
			return ctrl.Result{}, false, nil
		}
	}

	if done, err := r.handleShutdownTimeout(ctx, box, now); done {
		return ctrl.Result{}, true, err
	}
	if box.Spec.PauseTime != nil && !box.Spec.Paused {
		// The one-shot PauseTime deadline and an AutoPausePolicy pause rule both
		// stay in force; whichever comes due first pauses the sandbox. They only
		// ever move Spec.Paused in the same direction, and a pause performed here
		// ends the reconcile, so the probe-driven loop cannot write behind it.
		if result, done, err := r.handlePauseTimeout(ctx, box, now); done {
			return result, true, err
		}
	}
	return ctrl.Result{RequeueAfter: r.calcTimeoutRequeue(box, now)}, false, nil
}

// handlePauseTimeout triggers auto-pause when PauseTime has been reached.
// It returns (result, true, err) when the caller should return immediately,
// or (_, false, nil) when reconciliation should continue.
func (r *SandboxReconciler) handlePauseTimeout(ctx context.Context, box *agentsv1alpha1.Sandbox, now metav1.Time) (ctrl.Result, bool, error) {
	if box.Spec.PauseTime == nil || box.Spec.Paused {
		return ctrl.Result{}, false, nil
	}
	if !pauseTimeReached(box.Spec.PauseTime, now) {
		return ctrl.Result{}, false, nil
	}

	klog.FromContext(ctx).Info("sandbox pause time reached", "sandbox", klog.KObj(box))
	modified := box.DeepCopy()
	// Optimistic-lock so concurrent writers surface as 409 instead of
	// silently winning a last-writer race.
	patch := client.MergeFromWithOptions(box, client.MergeFromWithOptimisticLock{})
	modified.Spec.Paused = true

	// If the sandbox has a paused-retention policy, extend ShutdownTime so the
	// sandbox is preserved for the configured duration after being paused.
	if retention, managed := r.resolveRetentionAnnotationOrDefault(ctx, box); managed {
		if box.Spec.ShutdownTime != nil {
			newShutdown := metav1.NewTime(pausedretention.PausedShutdownTime(now.Time, retention))
			modified.Spec.ShutdownTime = &newShutdown
			// Keep PauseTime aligned so the next connect/resume can preserve auto-pause mode.
			modified.Spec.PauseTime = &newShutdown
		}
	}

	patchCtx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerPatchSandbox)
	err := r.Patch(patchCtx, modified, patch)
	tracing.EndSpan(patchCtx, span, err)
	if err != nil {
		if errors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, true, nil
		}
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{}, true, nil
}

// handleShutdownTimeout deletes the sandbox when ShutdownTime has been reached.
// When a paused-retention annotation is present, the shutdown is deferred until
// after pause has had a chance to execute (pause extends ShutdownTime).
func (r *SandboxReconciler) handleShutdownTimeout(ctx context.Context, box *agentsv1alpha1.Sandbox, now metav1.Time) (bool, error) {
	if box.Spec.ShutdownTime == nil || !box.DeletionTimestamp.IsZero() {
		return false, nil
	}
	if box.Spec.ShutdownTime.After(now.Time) {
		return false, nil
	}

	// When paused retention is managed by the one-shot PauseTime path, allow a
	// due pause to run before deletion so it can extend ShutdownTime. This
	// deferral is bounded because handlePauseTimeout executes in the same
	// reconcile, whether or not an AutoPausePolicy is also configured.
	if _, hasRetention := box.Annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration]; hasRetention &&
		!box.Spec.Paused &&
		box.Spec.PauseTime != nil &&
		pauseTimeReached(box.Spec.PauseTime, now) {
		return false, nil
	}

	return true, r.deleteExpiredSandbox(ctx, box)
}

// handleCompletedSandboxShutdown enforces ShutdownTime for a sandbox in a
// terminal phase (Succeeded or Failed). Nothing else reconciles such a sandbox,
// yet it and its terminated Pod remain, and the Pod deletion webhook rejects
// Pod GC while the Sandbox exists, so skipping ShutdownTime here would leak both
// forever. A terminal sandbox never pauses, so the paused-retention deferral in
// handleShutdownTimeout does not apply.
func (r *SandboxReconciler) handleCompletedSandboxShutdown(ctx context.Context, box *agentsv1alpha1.Sandbox, now metav1.Time) (ctrl.Result, error) {
	if box.Spec.ShutdownTime == nil {
		return ctrl.Result{}, nil
	}
	if delta := box.Spec.ShutdownTime.Sub(now.Time); delta > 0 {
		return ctrl.Result{RequeueAfter: delta}, nil
	}
	return ctrl.Result{}, r.deleteExpiredSandbox(ctx, box)
}

func (r *SandboxReconciler) deleteExpiredSandbox(ctx context.Context, box *agentsv1alpha1.Sandbox) error {
	klog.FromContext(ctx).Info("sandbox shutdown time reached, deleting", "sandbox", klog.KObj(box), "shutdownTime", box.Spec.ShutdownTime, "phase", string(box.Status.Phase))
	delCtx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerDeleteSandbox)
	delErr := r.Delete(delCtx, box)
	tracing.EndSpan(delCtx, span, client.IgnoreNotFound(delErr))
	return client.IgnoreNotFound(delErr)
}

// calcTimeoutRequeue returns the nearest requeue duration based on pending
// PauseTime and ShutdownTime that have not yet been reached.
func (r *SandboxReconciler) calcTimeoutRequeue(box *agentsv1alpha1.Sandbox, now metav1.Time) time.Duration {
	var requeueAfter time.Duration
	if box.Spec.PauseTime != nil && !box.Spec.Paused {
		if delta := box.Spec.PauseTime.Sub(now.Time); delta > 0 {
			requeueAfter = delta
		}
	}
	if box.Spec.ShutdownTime != nil && box.DeletionTimestamp.IsZero() {
		if delta := box.Spec.ShutdownTime.Sub(now.Time); delta > 0 && (requeueAfter == 0 || delta < requeueAfter) {
			requeueAfter = delta
		}
	}
	return requeueAfter
}

// resolveRetentionAnnotationOrDefault parses the paused-retention annotation value.
// On parse failure, it logs a warning and returns the default retention duration
// without mutating the annotation.
func (r *SandboxReconciler) resolveRetentionAnnotationOrDefault(ctx context.Context, box *agentsv1alpha1.Sandbox) (time.Duration, bool) {
	retention, managed, err := pausedretention.ResolveReservePausedSandboxDurationAnnotation(box.Annotations)
	if err == nil {
		return retention, managed
	}
	raw := box.Annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration]

	klog.FromContext(ctx).Error(err, "invalid reserve paused sandbox annotation, using default",
		"sandbox", klog.KObj(box),
		"annotation", agentsv1alpha1.AnnotationReservePausedSandboxDuration,
		"value", raw)
	return timeoututils.ForeverReservePausedSandboxDuration, true
}

// releaseCheckpointsAfterPodGone releases the restore claims once both expectations
// are satisfied and the pod is really gone rather than not yet observed, so no pod
// can still be reading the checkpoints it was restored from.
func (r *SandboxReconciler) releaseCheckpointsAfterPodGone(ctx context.Context, box *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	if pod != nil || !r.releaseCheckpointsInUse {
		return nil
	}
	if err := r.checkpointControl.ReleaseCheckpointRestorePods(ctx, box.Namespace, box.Name); err != nil {
		klog.FromContext(ctx).Error(err, "failed to release checkpoints in use", "sandbox", klog.KObj(box))
		return err
	}
	return nil
}
