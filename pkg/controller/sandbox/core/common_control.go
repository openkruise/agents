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
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/distribution/reference"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
	utilruntime "github.com/openkruise/agents/pkg/utils/runtime"
)

const CommonControlName = "common"

// Container waiting reasons defined by kubelet (not exported as public constants in K8s API).
const (
	// WaitingReasonPodInitializing indicates init containers are still running.
	WaitingReasonPodInitializing = "PodInitializing"
	// WaitingReasonContainerCreating indicates the container is being created (image pull, volume mount, etc.).
	WaitingReasonContainerCreating = "ContainerCreating"

	SandboxFinalizer = "agents.kruise.io/sandbox"

	PodConditionContainersPaused  = "ContainersPaused"
	PodConditionContainersResumed = "ContainersResumed"
	PodConditionResetComplete     = "ResetComplete"

	PodConditionResetReasonSucceeded = "ResetSucceeded"
	PodConditionResetReasonFailed    = "ResetFailed"
	PodConditionResetReasonTimeout   = "ResetTimeout"
)

type commonControl struct {
	client.Client
	recorder             record.EventRecorder
	inplaceUpdateControl *inplaceupdate.InPlaceUpdateControl
	rateLimiter          *RateLimiter
	checkpointControl    *CheckpointControl
	podControl           *PodControl
	probeManager         *PodProbeManager
	lifecycleHookFunc    LifecycleHookFunc
	lifecycleHooks       *LifecycleHookManager
	initializer          SandboxInitializer
	recycleControl       *SandboxRecycleControl
	upgradeControl       *UpgradeControl
	reclaimControl       *ReclaimControl
	syncStatusFromPod    func(pod *corev1.Pod, newStatus *agentsv1alpha1.SandboxStatus, syncReadyCondition bool)
}

// ResumeFunc resumes a paused sandbox: creates the pod if missing and sets
// the Resumed condition when the pod is running. It does NOT change the
// sandbox phase — that responsibility stays with EnsureSandboxResumed, which
// is why the upgrade path can reuse it.
type ResumeFunc func(ctx context.Context, args EnsureFuncArgs) error

func NewCommonControl(args SandboxControlArgs) SandboxControl {
	lifecycleHookFunc := NewLifecycleHookFunc(args.RuntimeTLSBundle)
	lifecycleHooks := args.LifecycleHooks
	// The Sandbox controller injects a shared manager sized from its worker
	// count. This single-slot fallback only supports standalone and test
	// construction where no controller-level manager is available.
	if lifecycleHooks == nil {
		lifecycleHooks = NewLifecycleHookManager(1, NewPauseResumeLifecycleHookFunc(args.RuntimeTLSBundle), args.Recorder)
	}

	initializer := &defaultSandboxInitializer{
		client:          args.Client,
		apiReader:       args.APIReader,
		storageRegistry: storages.NewStorageProvider(),
		recorder:        args.Recorder,
		tlsBundle:       args.RuntimeTLSBundle,
	}
	control := &commonControl{
		Client:               args.Client,
		recorder:             args.Recorder,
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(args.Client, inplaceupdate.DefaultGeneratePatchBodyFunc),
		rateLimiter:          args.RateLimiter,
		checkpointControl:    args.CheckpointControl,
		podControl:           args.PodControl,
		probeManager:         NewPodProbeManager(args.Client, args.Recorder),
		lifecycleHookFunc:    lifecycleHookFunc,
		lifecycleHooks:       lifecycleHooks,
		initializer:          initializer,
		recycleControl:       NewSandboxRecycleControl(args.Client, args.Recorder, args.RecycleConfig),
		reclaimControl:       NewReclaimControl(args.Client, args.Recorder),
		syncStatusFromPod: func(pod *corev1.Pod, newStatus *agentsv1alpha1.SandboxStatus, syncReadyCondition bool) {
			defaultSyncStatusFromPod(pod, newStatus, syncReadyCondition, classifyStartupFailure)
		},
	}
	control.upgradeControl = NewUpgradeControl(args.Client, args.CheckpointControl, args.PodControl, args.Recorder, lifecycleHookFunc, initializer, control.syncStatusFromPod, control.handleResume, control.inplaceUpdateControl)
	return control
}

func (r *commonControl) EnsureSandboxRecycled(ctx context.Context, args EnsureFuncArgs) (time.Duration, error) {
	return r.recycleControl.ensureSandboxRecycled(ctx, args)
}

func isCheckpointClaimSandbox(box *agentsv1alpha1.Sandbox) bool {
	return box.Labels[agentsv1alpha1.LabelSandboxClaimMethod] == agentsv1alpha1.ClaimMethodCheckpoint &&
		box.Annotations[agentsv1alpha1.AnnotationCheckpointName] != ""
}

func getCloneCheckpoint(ctx context.Context, c client.Client, box *agentsv1alpha1.Sandbox) (*agentsv1alpha1.Checkpoint, error) {
	name := box.Annotations[agentsv1alpha1.AnnotationCheckpointName]
	cp := &agentsv1alpha1.Checkpoint{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, cp); err != nil {
		return nil, fmt.Errorf("get clone checkpoint %s: %w", name, err)
	}
	if !cp.DeletionTimestamp.IsZero() || cp.Status.Phase != agentsv1alpha1.CheckpointSucceeded {
		return nil, fmt.Errorf("checkpoint %s is deleting or has not succeeded", cp.Name)
	}
	if cp.Status.CheckpointId == "" {
		return nil, fmt.Errorf("checkpoint %s has no remote snapshot data", cp.Name)
	}
	return cp, nil
}

func (r *commonControl) EnsureSandboxRunning(ctx context.Context, args EnsureFuncArgs) (time.Duration, error) {
	pod, box, newStatus := args.Pod, args.Box, args.NewStatus
	// If the Pod does not exist, it must first be created.
	if pod == nil {
		if requeueAfter, shouldReturn := r.rateLimiter.getRateLimitDuration(ctx, pod, box); shouldReturn {
			return requeueAfter, nil
		}
		podArgs := CreatePodArgs{Box: box, NewStatus: newStatus, AdvertiseRuntimeTLS: true, GenerateName: args.GenerateName}
		if isCheckpointClaimSandbox(box) {
			cp, err := getCloneCheckpoint(ctx, r.Client, box)
			if err != nil {
				logf.FromContext(ctx).Error(err, "Failed to get checkpoint claim source", "sandbox", klog.KObj(box), "checkpoint", box.Annotations[agentsv1alpha1.AnnotationCheckpointName])
				return 0, err
			}
			podArgs.PodTemplateDelta, podArgs.CheckpointID = &cp.Status.PodTemplateDelta, cp.Status.CheckpointId
		}
		_, err := r.podControl.CreatePod(ctx, podArgs)
		return 0, err
	}

	r.syncStatusFromPod(pod, newStatus, true)
	if pod.Status.Phase == corev1.PodRunning {
		newStatus.Phase = agentsv1alpha1.SandboxRunning
		if ready := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionReady)); ready != nil && ready.Status == metav1.ConditionTrue {
			_, err := fenceDeferredStartupReady(box, pod, newStatus)
			if err == nil {
				err = fenceDeferredStartupHealth(box, newStatus)
			}
			return 0, err
		}
	}

	return 0, nil
}

func (r *commonControl) EnsureSandboxUpdated(ctx context.Context, args EnsureFuncArgs) (time.Duration, error) {
	pod, box, newStatus := args.Pod, args.Box, args.NewStatus
	// If a Pod is no longer present in the Running state, it should be considered an abnormal situation.
	if pod == nil {
		newStatus.Phase = agentsv1alpha1.SandboxFailed
		newStatus.Message = "Sandbox Pod Not Found"
		return 0, nil
	}

	if box.Spec.StartupMode == agentsv1alpha1.StartupModeDeferred && box.Labels[agentsv1alpha1.LabelSandboxIsClaimed] == agentsv1alpha1.True {
		r.syncStatusFromPod(pod, newStatus, false)
	}
	initialDelivery, err := fenceDeferredStartupReady(box, pod, newStatus)
	if err != nil {
		return 0, err
	}
	// Claim-time image/resize changes must progress even when the application
	// has not been released. Leave replay and post-resume ordering unchanged.
	updatedBeforeDelivery := initialDelivery && !RequiresUpgradeSandbox(box)
	if updatedBeforeDelivery {
		if done, err := r.handleInplaceUpdateSandbox(ctx, args); err != nil || !done {
			return 0, err
		}
		if isInplaceUpdateDeliveryBlocked(newStatus) {
			return 0, nil
		}
	}

	// Withhold Ready before any runtime call, including failures and waits for
	// Pod readiness. Initialization must also gate postResume and other hooks.
	if runtimeInitializationPending(newStatus) {
		if runtimeInitExternalWebhookTerminal(newStatus) {
			// A terminal external webhook outcome is final for this initialization;
			// do not hammer the external service or reopen Ready on every reconcile.
			return 0, nil
		}
		// Initialization and deferred delivery must target the current Pod, not
		// the identity retained from before resume.
		r.syncStatusFromPod(pod, newStatus, false)
		pCond := utils.GetPodCondition(&pod.Status, corev1.PodReady)
		if pCond == nil || pCond.Status != corev1.ConditionTrue {
			klog.FromContext(ctx).Info("Waiting for pod ready before initialization", "sandbox", klog.KObj(box))
			return 0, nil
		}
		// Trace the initialization so its latency is observable in Jaeger;
		// the writes it performs are tracked by the write-tracking client.
		ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerAgentRuntimeInit)
		stopped, err := initializeRuntimeUnlessTerminal(ctx, r.initializer, box, newStatus)
		tracing.EndSpan(ctx, span, err)
		pending := runtimeInitializationPending(newStatus)
		if err != nil {
			return 0, err
		}
		if stopped {
			return 0, nil
		}
		if pending {
			return time.Second, nil
		}
	}

	// The PostResumeHook marker (seeded by markResumeSucceeded when a postResume
	// hook is configured) gates Ready: while it is non-terminal, the hook runs
	// and Ready stays unpublished. Pod readiness is already guaranteed here:
	// the runtime-initialization branch above waits for it before completing,
	// and a hook attempt against a not-ready pod only fails terminally within
	// the single-attempt policy — the same recovery a transient mid-run pod
	// failure produces, so a separate recheck adds no protection.
	if postResumeCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPostResumeHook)); postResumeCond != nil {
		if progress := r.lifecycleHooks.reconcilePostResume(ctx, box, pod, newStatus); !progress.Terminal {
			// The only non-terminal outcome is a busy execution slot: hold Ready
			// back while the hook remains pending and retry with its delay.
			r.syncStatusFromPod(pod, newStatus, false)
			return progress.RequeueAfter, nil
		}
		// Hook terminal: fall through — the tail of this function syncs status
		// and publishes Ready in the same reconcile.
	}

	// Sandboxes without an upgrade policy apply template changes in place
	// directly from the Running phase, without entering the upgrade lifecycle
	// (PreUpgrade -> UpgradePod -> PostUpgrade). This is the SandboxClaim
	// delivery path: the sandbox must stay Running so the claim can be served.
	// Every explicit upgrade policy — including InplaceUpdate and InstallerUpdate —
	// is excluded here because it runs through the Upgrading phase instead.
	if !updatedBeforeDelivery && !RequiresUpgradeSandbox(box) {
		done, err := r.handleInplaceUpdateSandbox(ctx, args)
		if err != nil {
			return 0, err
		}
		if !done {
			// In-place update still in progress: early-return so that
			// syncStatusFromPod does not overwrite the transient
			// Ready=False/InplaceUpdate conditions set during the update.
			return 0, nil
		}
		if isInplaceUpdateDeliveryBlocked(newStatus) {
			// A delivery-blocking failure stays unready: early-return so that
			// syncStatusFromPod cannot reopen Ready from the old Pod.
			return 0, nil
		}
	}
	r.syncStatusFromPod(pod, newStatus, true)

	// Ensure probe configurations are valid and take effect on the pod.
	if err := r.probeManager.EnsureProbe(ctx, box, pod, newStatus); err != nil {
		klog.ErrorS(err, "failed to ensure pod probe", "sandbox", klog.KObj(box))
		return 0, err
	}
	return 0, fenceDeferredStartupHealth(box, newStatus)
}

// fenceDeferredStartupHealth withholds successful delivery accounting without
// asking the lifecycle initializer to replay an already-published startup.
func fenceDeferredStartupHealth(box *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus) error {
	if box.Spec.StartupMode != agentsv1alpha1.StartupModeDeferred || box.Labels[agentsv1alpha1.LabelSandboxIsClaimed] != agentsv1alpha1.True {
		return nil
	}
	request, err := utilruntime.GetInitRuntimeRequest(box)
	if err == nil && request != nil && request.StartupHealthPending {
		utils.SetSandboxCondition(status, metav1.Condition{
			Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse,
			Reason: "StartupHealthPending", Message: "Waiting for post-publication application health", LastTransitionTime: metav1.Now(),
		})
	}
	return err
}

// An adopted Pod retains its name. Always publish the actual binding.
func podInfoFor(pod *corev1.Pod) agentsv1alpha1.PodInfo {
	return agentsv1alpha1.PodInfo{
		Name: pod.Name, PodUID: pod.UID,
		PodIP: pod.Status.PodIP, NodeName: pod.Spec.NodeName,
	}
}

// fenceDeferredStartupReady applies to both the first Running transition and
// subsequent updates. Its result identifies an unfinished initial delivery.
func fenceDeferredStartupReady(box *agentsv1alpha1.Sandbox, pod *corev1.Pod, status *agentsv1alpha1.SandboxStatus) (bool, error) {
	if box.Spec.StartupMode != agentsv1alpha1.StartupModeDeferred || box.Labels[agentsv1alpha1.LabelSandboxIsClaimed] != agentsv1alpha1.True {
		return false, nil
	}
	request, err := utilruntime.GetInitRuntimeRequest(box)
	if err == nil && request == nil {
		err = fmt.Errorf("claimed Deferred sandbox has no recorded startup data")
	}
	if err != nil {
		utils.SetSandboxCondition(status, metav1.Condition{
			Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionFalse,
			Reason:  agentsv1alpha1.SandboxConditionRuntimeInitReasonFailed,
			Message: utils.TruncateConditionMessage(fmt.Sprintf("Runtime initialization failed: %v", err)), LastTransitionTime: metav1.Now(),
		})
		runtimeInitializationPending(status)
		return false, err
	}
	if request.StartupDelivered && request.StartupPodUID == string(pod.UID) {
		return false, nil
	}
	if condition := sandboxobservation.Condition(status, string(agentsv1alpha1.RuntimeInitialized)); condition == nil || condition.Status == metav1.ConditionTrue {
		utils.SetSandboxCondition(status, metav1.Condition{
			Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionFalse,
			Reason:  agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
			Message: "Waiting for deferred startup delivery to the current pod", LastTransitionTime: metav1.Now(),
		})
	}
	runtimeInitializationPending(status)
	return !request.StartupDelivered, nil
}

// runtimeInitializationPending holds Ready back when Initialize returned without
// completing (for example, while the manager finishes deferred startup delivery).
// Preserve the initializer's reason and message instead of reporting an error.
func runtimeInitializationPending(newStatus *agentsv1alpha1.SandboxStatus) bool {
	cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
	if cond == nil || cond.Status == metav1.ConditionTrue {
		return false
	}
	utils.SetSandboxCondition(newStatus, metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionReady),
		Status:             metav1.ConditionFalse,
		Reason:             cond.Reason,
		Message:            cond.Message,
		LastTransitionTime: metav1.Now(),
	})
	return true
}

// defaultSyncStatusFromPod is the default implementation of syncStatusFromPod.
// It synchronizes Pod identity and, when requested, normalizes Ready failures
// through the controller-specific startup failure normalizer.
func defaultSyncStatusFromPod(
	pod *corev1.Pod,
	newStatus *agentsv1alpha1.SandboxStatus,
	syncReadyCondition bool,
	normalizePodStartupFailure func(*corev1.Pod) (reason, message string, failed bool),
) {
	newStatus.NodeName = pod.Spec.NodeName
	newStatus.SandboxIp = pod.Status.PodIP
	newStatus.PodInfo = podInfoFor(pod)
	if !syncReadyCondition {
		return
	}
	pCond := utils.GetPodCondition(&pod.Status, corev1.PodReady)
	cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionReady))
	reason, message, failed := "", "", false
	if normalizePodStartupFailure != nil {
		reason, message, failed = normalizePodStartupFailure(pod)
	}
	// Keep ordinary Pending Pods condition-free. Unclassified startup delays
	// remain governed by the SandboxSet ResourcePending timeout.
	if cond == nil && pCond == nil && !failed {
		return
	}
	if cond == nil {
		cond = &metav1.Condition{
			Type:               string(agentsv1alpha1.SandboxConditionReady),
			Status:             metav1.ConditionFalse,
			LastTransitionTime: metav1.Now(),
			Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
		}
	}
	if pCond != nil && string(pCond.Status) != string(cond.Status) {
		cond.Status = metav1.ConditionStatus(pCond.Status)
		cond.LastTransitionTime = pCond.LastTransitionTime
		if cond.LastTransitionTime.IsZero() {
			cond.LastTransitionTime = metav1.Now()
		}
		if cond.Status == metav1.ConditionTrue {
			// Flipping to Ready clears any prior failure classification.
			cond.Reason = agentsv1alpha1.SandboxReadyReasonPodReady
			cond.Message = ""
		} else {
			// Preserve non-startup failure reasons until they are superseded by
			// the normalizer or the Pod becomes Ready.
			cond.Message = pCond.Message
		}
	}
	if failed && cond.Status != metav1.ConditionFalse {
		cond.Status = metav1.ConditionFalse
		cond.LastTransitionTime = metav1.Now()
	}
	if cond.Status == metav1.ConditionFalse {
		if failed {
			cond.Reason = reason
			cond.Message = message
		} else if cond.Reason == agentsv1alpha1.SandboxReadyReasonStartContainerFailed ||
			cond.Reason == agentsv1alpha1.SandboxReadyReasonUnschedulable {
			// Only normalizer-owned startup failures are cleared on recovery.
			cond.Reason = agentsv1alpha1.SandboxReadyReasonPodReady
			cond.Message = ""
		}
	}
	utils.SetSandboxCondition(newStatus, *cond)
}

func (r *commonControl) EnsureSandboxPaused(ctx context.Context, args EnsureFuncArgs) error {
	reason := agentsv1alpha1.SandboxPausedReasonStopPauseSucceed
	if agentsv1alpha1.PauseStrategyTypeFor(args.Box) == agentsv1alpha1.PauseStrategyReclaim {
		reason = agentsv1alpha1.SandboxPausedReasonReclaimPauseSucceed
	}
	return ensureStopPaused(ctx, r.Client, args, reason, true)
}

func (r *commonControl) EnsureSandboxResumed(ctx context.Context, args EnsureFuncArgs) error {
	if err := r.handleResume(ctx, args); err != nil {
		return err
	}
	pod, _, newStatus := args.Pod, args.Box, args.NewStatus
	resumedCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionResumed))
	if pod != nil && resumedCond != nil && resumedCond.Status == metav1.ConditionTrue {
		newStatus.Phase = agentsv1alpha1.SandboxRunning
		r.syncStatusFromPod(pod, newStatus, false)
	}
	return nil
}

// handleResume obtains a Pod and prepares ordinary runtime initialization.
// The caller transitions to Running once Resumed becomes True.
func (r *commonControl) handleResume(ctx context.Context, args EnsureFuncArgs) error {
	if args.isReclaimResume() {
		return r.reclaimResume(ctx, args)
	}
	return r.resumePod(ctx, args)
}

func (r *commonControl) resumePod(ctx context.Context, args EnsureFuncArgs) error {
	pod, box, newStatus := args.Pod, args.Box, args.NewStatus
	// Consider the scenario where a pod is paused and immediately resumed,
	// pod phase may be Running, but the actual state could be Terminating.
	if pod != nil && !pod.DeletionTimestamp.IsZero() {
		return fmt.Errorf("the pods created in the previous stage are still in the terminating state")
	}

	// first create pod
	if pod == nil {
		_, err := r.podControl.CreatePod(ctx, CreatePodArgs{Box: box, NewStatus: newStatus, IsResume: true, GenerateName: args.GenerateName})
		return err
	}

	// when pod is running, transition sandbox from resuming to running
	if pod.Status.Phase == corev1.PodRunning && isContainersConsistent(ctx, pod, box) {
		// Unconditionally set Resumed=True (instead of flipping an existing
		// False) so the upgrade Resuming stage works even when Resumed was
		// not pre-seeded.
		markResumeSucceeded(box, newStatus)
	}
	return nil
}

// isContainersConsistent verifies that every init container's image in pod.Spec
// matches the corresponding image reported in pod.Status. Returns false if any mismatch or
// missing status is found, indicating the caller should wait for the status to converge.
func isContainersConsistent(ctx context.Context, pod *corev1.Pod, box *agentsv1alpha1.Sandbox) bool {
	initStatusImages := make(map[string]string, len(pod.Status.InitContainerStatuses))
	for _, initStatus := range pod.Status.InitContainerStatuses {
		initStatusImages[initStatus.Name] = initStatus.Image
	}
	for _, initContainer := range pod.Spec.InitContainers {
		statusImage, found := initStatusImages[initContainer.Name]
		if !found {
			klog.FromContext(ctx).Info("init container status not found, waiting",
				"sandbox", klog.KObj(box),
				"container", initContainer.Name)
			return false
		}
		if !imageRefsEqual(initContainer.Image, statusImage) {
			klog.FromContext(ctx).Info("init container image mismatch between spec and status, waiting",
				"sandbox", klog.KObj(box),
				"container", initContainer.Name,
				"specImage", initContainer.Image,
				"statusImage", statusImage)
			return false
		}
	}
	return true
}

// imageRefsEqual compares two image references accounting for registry normalization.
// Container runtimes may expand short names (e.g. "img:latest" → "docker.io/library/img:latest").
func imageRefsEqual(a, b string) bool {
	if a == b {
		return true
	}
	return normalizeImageRef(a) == normalizeImageRef(b)
}

func normalizeImageRef(img string) string {
	named, err := reference.ParseNormalizedNamed(img)
	if err != nil {
		return img
	}
	return reference.TagNameOnly(named).String()
}

// EnsureSandboxUpgraded delegates to UpgradeControl which manages the full upgrade
// state machine: Resuming → PreUpgrade → (Checkpointing) → UpgradePod → PostUpgrade → Succeeded.
func (r *commonControl) EnsureSandboxUpgraded(ctx context.Context, args EnsureFuncArgs) error {
	if err := r.upgradeControl.EnsureSandboxUpgraded(ctx, args); err != nil {
		return err
	}
	// A successful upgrade completes the internal resume without running the
	// postResume hook: clear the marker markResumeSucceeded seeded so the
	// Running path does not pick it up. An abandoned upgrade keeps the marker
	// and the normal Running path executes the hook.
	if args.NewStatus.Phase == agentsv1alpha1.SandboxRunning {
		upgradeCond := sandboxobservation.Condition(args.NewStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
		if upgradeCond != nil && upgradeCond.Reason == agentsv1alpha1.SandboxUpgradingReasonSucceeded {
			r.lifecycleHooks.ClearActivePostResume(args.Box, args.NewStatus)
		}
	}
	return nil
}

func (r *commonControl) EnsureSandboxTerminated(ctx context.Context, args EnsureFuncArgs) error {
	pod, box, _ := args.Pod, args.Box, args.NewStatus
	var err error
	if pod == nil {
		if controllerutil.ContainsFinalizer(box, SandboxFinalizer) {
			ctx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerRemoveFinalizer)
			_, err = utils.PatchFinalizer(ctx, r.Client, box, utils.RemoveFinalizerOpType, SandboxFinalizer)
			tracing.EndSpan(ctx, span, err)
			if err != nil {
				klog.FromContext(ctx).Error(err, "update sandbox finalizer failed", "sandbox", klog.KObj(box))
				return err
			}
			klog.FromContext(ctx).Info("remove sandbox finalizer success", "sandbox", klog.KObj(box))
		}
		return nil
	}
	return deleteSandboxPod(ctx, r.Client, box, pod)
}

func deleteSandboxPod(ctx context.Context, cli client.Client, box *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	if !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	ctx, deleteSpan := tracing.StartControllerSpan(ctx, tracing.SpanControllerDeletePod)
	err := client.IgnoreNotFound(cli.Delete(ctx, pod, podDeletePreconditions(pod)))
	tracing.EndSpan(ctx, deleteSpan, err)
	if err != nil {
		klog.FromContext(ctx).Error(err, "delete pod failed", "sandbox", klog.KObj(box))
		return err
	}
	klog.FromContext(ctx).Info("delete pod success", "sandbox", klog.KObj(box))
	return nil
}

// CommonInPlaceUpdateHandler implements the inplace update handler for common controller
type CommonInPlaceUpdateHandler struct {
	control  *inplaceupdate.InPlaceUpdateControl
	recorder record.EventRecorder
}

func (h *CommonInPlaceUpdateHandler) GetInPlaceUpdateControl() *inplaceupdate.InPlaceUpdateControl {
	return h.control
}

func (h *CommonInPlaceUpdateHandler) GetRecorder() record.EventRecorder {
	return h.recorder
}

func podIsReady(pod *corev1.Pod) bool {
	if pod == nil || !pod.DeletionTimestamp.IsZero() {
		return false
	}
	cond := utils.GetPodCondition(&pod.Status, corev1.PodReady)
	return cond != nil && cond.Status == corev1.ConditionTrue
}

func inplaceWaitMessage(pod *corev1.Pod) string {
	if pod == nil {
		return "waiting for Pod"
	}
	if msg := describeInplaceWaitReason(pod); msg != "" {
		return utils.TruncateConditionMessage(msg)
	}
	for _, cond := range pod.Status.Conditions {
		if (cond.Type == corev1.PodResizePending || cond.Type == corev1.PodResizeInProgress) && cond.Status == corev1.ConditionTrue {
			return utils.TruncateConditionMessage(fmt.Sprintf("waiting for resource resize: %s: %s", cond.Reason, cond.Message))
		}
	}
	return "waiting for target configuration and Pod readiness"
}

// inplaceWriteErrorMessage extracts stable error categories and fields; Reconcile logs the full error.
func inplaceWriteErrorMessage(err error) string {
	operation := "cannot deliver in-place update"
	var resizeErr *inplaceupdate.ResizeNotSupportedError
	if errors.As(err, &resizeErr) {
		operation += ": in-place pod resize not supported"
	}

	var apiStatus apierrors.APIStatus
	if errors.As(err, &apiStatus) {
		// K8s API errors can embed full PodSpec diffs that are too verbose for conditions.
		status := apiStatus.Status()
		reason := string(status.Reason)
		if reason == "" {
			reason = "API error"
		}
		msg := operation + ": " + reason
		if status.Code > 0 {
			msg += fmt.Sprintf(" (HTTP %d)", status.Code)
		}
		if status.Details != nil {
			var fields []string
			for _, cause := range status.Details.Causes {
				if cause.Field != "" {
					fields = append(fields, cause.Field)
				}
			}
			slices.Sort(fields)
			fields = slices.Compact(fields)
			if len(fields) > 0 {
				msg += "; fields: " + strings.Join(fields, ", ")
			}
		}
		return msg
	}
	if errors.Is(err, context.Canceled) {
		return operation + ": context canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return operation + ": timeout"
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) {
		if networkErr.Timeout() {
			return operation + ": network timeout"
		}
		return operation + ": network error"
	}
	return operation + ": unexpected error (see controller logs for details)"
}

// isInplaceUpdateTerminal returns true if the InplaceUpdate condition has already
// reached a terminal state that should not be re-evaluated.
func isInplaceUpdateTerminal(newStatus *agentsv1alpha1.SandboxStatus) bool {
	cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
	if cond == nil {
		return false
	}
	switch cond.Reason {
	case agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdateRejected,
		agentsv1alpha1.SandboxInplaceUpdateReasonImmutableTemplateMismatch,
		agentsv1alpha1.SandboxInplaceUpdateReasonFailed,
		agentsv1alpha1.SandboxInplaceUpdateReasonUnsupportedResize,
		agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded:
		return true
	}
	return false
}

// isInplaceUpdateDeliveryBlocked reports whether InplaceUpdate records a terminal failure that blocks delivery.
// Immutable template mismatches and legacy Failed conditions leave Ready to Pod synchronization.
func isInplaceUpdateDeliveryBlocked(newStatus *agentsv1alpha1.SandboxStatus) bool {
	cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
	return cond != nil && (cond.Reason == agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdateRejected ||
		cond.Reason == agentsv1alpha1.SandboxInplaceUpdateReasonUnsupportedResize)
}

// handleInplaceUpdateSandbox is the SandboxClaim delivery adapter over the shared
// in-place engine. The latest target may supersede an earlier in-place round;
// a terminal condition is preserved once the Pod carries the target revision.
// The caller skips probe and status synchronization only for delivery-blocking failures.
func (r *commonControl) handleInplaceUpdateSandbox(ctx context.Context, args EnsureFuncArgs) (done bool, err error) {
	pod, box, newStatus := args.Pod, args.Box, args.NewStatus
	logger := klog.FromContext(ctx)
	hashMatched := pod.Labels[agentsv1alpha1.PodLabelTemplateHash] == newStatus.UpdateRevision

	// Preserve terminal outcomes once the pod carries the target revision,
	// including legacy Failed and UnsupportedResize conditions. Transient write
	// failures remain InplaceUpdating and are retried instead.
	if hashMatched && isInplaceUpdateTerminal(newStatus) {
		return true, nil
	}

	result, err := handleInPlaceUpdateCommon(ctx, r.inplaceUpdateControl, r.recorder, pod, box, newStatus.UpdateRevision)
	switch result {
	case inplaceUpdateStepSucceeded:
		// Record completion only; Ready follows the Pod's readiness in the
		// caller's syncStatusFromPod, since a completed update does not imply
		// the Pod is ready yet.
		utils.SetSandboxCondition(newStatus, metav1.Condition{
			Type: string(agentsv1alpha1.SandboxConditionInplaceUpdate), Status: metav1.ConditionTrue,
			Reason: agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded, Message: "in-place update completed successfully", LastTransitionTime: metav1.Now(),
		})
		return true, nil

	case inplaceUpdateStepFailed:
		failureMessage := err.Error()
		logger.Info("in-place update failed", "sandbox", klog.KObj(box), "error", failureMessage)
		msg := utils.TruncateConditionMessage(failureMessage)
		reason := agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdateRejected
		switch {
		case errors.Is(err, errImmutableTemplateMismatch):
			reason = agentsv1alpha1.SandboxInplaceUpdateReasonImmutableTemplateMismatch
		case inplaceupdate.ClassifyError(err) == inplaceupdate.InplaceUpdateUnsupportedResize:
			reason = agentsv1alpha1.SandboxInplaceUpdateReasonUnsupportedResize
		}
		previous := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
		if previous == nil || previous.Status != metav1.ConditionFalse || previous.Reason != reason || previous.Message != msg {
			r.recorder.Eventf(box, corev1.EventTypeWarning, "InplaceUpdateFailed", "%s", failureMessage)
		}
		utils.SetSandboxCondition(newStatus, metav1.Condition{
			Type: string(agentsv1alpha1.SandboxConditionInplaceUpdate), Status: metav1.ConditionFalse,
			Reason: reason, Message: msg, LastTransitionTime: metav1.Now(),
		})
		ready := metav1.Condition{
			Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse,
			Reason: reason, Message: msg, LastTransitionTime: metav1.Now(),
		}
		if reason == agentsv1alpha1.SandboxInplaceUpdateReasonImmutableTemplateMismatch {
			// Pod sync preserves the Ready reason when the Pod stays unready.
			// Clear any gate left by an earlier update so it cannot fail the Claim.
			ready.Reason = agentsv1alpha1.SandboxReadyReasonPodReady
			ready.Message = ""
		}
		utils.SetSandboxCondition(newStatus, ready)
		return true, nil

	case inplaceUpdateStepInProgress:
		msg := ""
		report := false
		if err != nil {
			msg = utils.TruncateConditionMessage(inplaceWriteErrorMessage(err))
			// Compare the condition before writing; calculateStatus clears the old condition for a new target.
			previous := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
			report = previous == nil || previous.Status != metav1.ConditionFalse ||
				previous.Reason != agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdating || previous.Message != msg
		}
		// Preserve the legacy Claim contract: an in-place update that still needs
		// observation gates Ready until it completes, even when the old container
		// still serves during an image pull.
		utils.SetSandboxCondition(newStatus, metav1.Condition{
			Type: string(agentsv1alpha1.SandboxConditionInplaceUpdate), Status: metav1.ConditionFalse,
			// Keep transient write failures non-terminal so the next reconcile can retry.
			Reason: agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdating, Message: msg, LastTransitionTime: metav1.Now(),
		})
		utils.SetSandboxCondition(newStatus, metav1.Condition{
			Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse,
			Reason: agentsv1alpha1.SandboxReadyReasonInplaceUpdating, Message: "inplace update is incompleted", LastTransitionTime: metav1.Now(),
		})
		if report {
			r.recorder.Eventf(box, corev1.EventTypeWarning, "InplaceUpdateFailed", "%s", msg)
		}
		return false, err
	}
	return false, err
}
