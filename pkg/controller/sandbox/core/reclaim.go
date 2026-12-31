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

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalhook"
	claimengine "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/revision"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	annotationutils "github.com/openkruise/agents/pkg/utils/annotations"
	utilruntime "github.com/openkruise/agents/pkg/utils/runtime"
)

// ReclaimControl adopts a warm Pod from the Sandbox's original SandboxSet.
// The donor Pod keeps its name, so consumers resolve it through PodNameFor.
type ReclaimControl struct {
	client.Client
	recorder    record.EventRecorder
	pickCache   sync.Map
	initializer *defaultSandboxInitializer
}

// NewReclaimControl builds the control on top of the controller's own client.
func NewReclaimControl(cli client.Client, recorder record.EventRecorder) *ReclaimControl {
	return &ReclaimControl{Client: cli, recorder: recorder}
}

// reclaimAdoption records the exact objects involved before the donor lock or
// Pod owner change. Names locate resources and UIDs fence name reuse.
type reclaimAdoption struct {
	DonorName  string    `json:"donorName"`
	DonorUID   types.UID `json:"donorUID"`
	PodName    string    `json:"podName"`
	PodUID     types.UID `json:"podUID"`
	Generation int64     `json:"generation,omitempty"`
}

// reclaimState lives for one reconcile. A saved marker can identify a Pod
// before its binding is durable. Only our own transfer supplies a locked donor.
type reclaimState struct {
	control   *ReclaimControl
	donor     *agentsv1alpha1.Sandbox
	pod       *corev1.Pod
	marker    string
	adoption  *reclaimAdoption
	claimKeys agentsv1alpha1.UpdatedMetadataInClaim

	// The handshake and the post-binding storage calls use the same transport.
	initDone   <-chan error
	cancelInit context.CancelFunc
	rtOpts     []utilruntime.Option
}

func (args EnsureFuncArgs) isReclaimResume() bool {
	return isDirectReclaimResume(args.Box, args.NewStatus) ||
		(args.NewStatus.Phase == agentsv1alpha1.SandboxResuming && args.Box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] != "")
}

// reclaimResume releases a donor only after its binding has been saved.
// Confirmed transfers are cleaned up after the Running status write.
func (r *commonControl) reclaimResume(ctx context.Context, args EnsureFuncArgs) error {
	err := r.resolveReclaimPod(ctx, args)
	resumed := sandboxobservation.Condition(args.NewStatus, string(agentsv1alpha1.SandboxConditionResumed))
	if err == nil && resumed != nil && resumed.Status == metav1.ConditionTrue {
		utils.RemoveSandboxCondition(args.NewStatus, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
	}
	// AdvanceReclaim installs args.Pod only once the binding is durable.
	if !args.freshTransfer() || args.Pod == nil || reclaimConfirmed(args.NewStatus) {
		return err
	}
	// The binding is durable but the Pod must wait or fall back. Release
	// the donor and keep the pause finalizer until resume succeeds.
	if cleanupErr := args.reclaim.finishTransfer(ctx, args.Box, false); cleanupErr != nil {
		args.Box.Status.DeepCopyInto(args.NewStatus)
		return errors.Join(err, cleanupErr)
	}
	return err
}

func (r *commonControl) resolveReclaimPod(ctx context.Context, args EnsureFuncArgs) error {
	box, pod, status := args.Box, args.Pod, args.NewStatus
	resumed := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionResumed))
	adopted := isReclaimAdoptionCondition(resumed) && resumed.Status == metav1.ConditionFalse
	cold := resumed != nil && resumed.Reason == agentsv1alpha1.SandboxResumeReasonReclaimColdStart
	if adopted {
		// Keep the bound revision for the normal upgrade path after resume.
		status.UpdateRevision = box.Status.UpdateRevision
	}

	// A saved marker takes precedence. Never pick another donor during cold fallback.
	hasMarker := box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] != ""
	needsDonor := pod == nil && !adopted && !cold
	if !args.freshTransfer() && (hasMarker || needsDonor) {
		if handled, err := r.reclaimControl.AdoptPooledPod(ctx, args); err != nil || handled {
			return err
		}
	}

	switch {
	case cold && pod != nil && pod.UID == box.Status.PodInfo.PodUID:
		return deleteSandboxPod(ctx, r.Client, box, pod)
	case UpdateStatusIfPodCompleted(pod, status):
		setReclaimResumeCondition(status, agentsv1alpha1.SandboxResumeReasonReclaimFailed, status.Message)
		utils.RemoveSandboxCondition(status, string(agentsv1alpha1.SandboxConditionPaused))
		return nil
	case adopted:
		if !matchesReclaimBinding(box, pod) {
			r.reclaimControl.fallbackToColdStart(args, "adopted Pod or its revision changed during resume")
			return nil
		}
		ready, reason, err := r.reclaimControl.checkTransferredPod(ctx, box, pod)
		if err != nil {
			return err
		}
		r.reclaimControl.confirmTransfer(args, ready, reason)
		return nil
	default:
		return r.resumePod(ctx, args)
	}
}

// Check the actual Pod against the target template, both on transfer and recovery.
// PVCs and probes can change without a revision change.
func (r *ReclaimControl) checkTransferredPod(ctx context.Context, box *agentsv1alpha1.Sandbox, pod *corev1.Pod) (ready bool, reason string, err error) {
	probesMatch := pod.Annotations[agentsv1alpha1.AnnotationPodProbe] == buildPodProbeAnnotation(box, pod)
	reason, err = reclaimPickOptions(box).TransferredPodRejectReason(ctx, r.Client, pod, probesMatch)
	if err != nil || reason != "" {
		return false, reason, err
	}
	return podIsReady(pod) && pod.Status.Phase == corev1.PodRunning && isContainersConsistent(ctx, pod, box), "", nil
}

func (r *ReclaimControl) confirmTransfer(args EnsureFuncArgs, ready bool, reason string) {
	if reason != "" {
		r.fallbackToColdStart(args, "transferred Pod is incompatible with the receiver: "+reason)
	} else if ready {
		markResumeSucceeded(args.Box, args.NewStatus)
		args.NewStatus.ReclaimCount++
	}
}

// Only the runtime handshake may precede binding. Approval and lifecycle
// hooks stay on the ordinary serialized path.
func canOverlapReclaimInit(box *agentsv1alpha1.Sandbox) bool {
	if box.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] == "" {
		return false
	}
	if externalhook.Enabled(box.Annotations, box.Labels) {
		return false
	}
	hasHook := box.Spec.Lifecycle != nil && box.Spec.Lifecycle.PostResume != nil
	return !hasHook && !RequiresInstallerUpgrade(box) && box.Annotations[agentsv1alpha1.AnnotationCleanup] != agentsv1alpha1.True
}

// ReclaimResumePending keeps the installer behind runtime initialization and
// PostResume. A busy hook can remain pending after initialization succeeds.
func ReclaimResumePending(box *agentsv1alpha1.Sandbox) bool {
	hook := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionPostResumeHook))
	return reclaimInitPending(box) || (hook != nil && !lifecycleHookConditionTerminal(hook) && reclaimConfirmed(&box.Status))
}

// Initialization can retry after the transfer marker was cleared.
func reclaimInitPending(box *agentsv1alpha1.Sandbox) bool {
	// An in-place upgrade keeps the transferred Pod and its pending init.
	inPlace := box.Status.Phase == agentsv1alpha1.SandboxUpgrading && RequiresInplaceUpgrade(box)
	if box.Status.Phase != agentsv1alpha1.SandboxRunning && !inPlace {
		return false
	}
	initialized := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.RuntimeInitialized))
	return initialized != nil && initialized.Status != metav1.ConditionTrue && reclaimConfirmed(&box.Status)
}

func reclaimConfirmed(status *agentsv1alpha1.SandboxStatus) bool {
	resumed := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionResumed))
	return isReclaimAdoptionCondition(resumed) && resumed.Status == metav1.ConditionTrue
}

// ReclaimInitNeedsVersion uses the observed status because an in-place retry
// can move from Upgrading to Running between token refresh and Ready.
func ReclaimInitNeedsVersion(box *agentsv1alpha1.Sandbox) bool {
	return reclaimInitPending(box) && canOverlapReclaimInit(box)
}

// A restart or conflict can leave the marker on an already confirmed Pod.
// A subsequent pause or deletion must run its normal hooks.
func committedReclaim(box *agentsv1alpha1.Sandbox) bool {
	raw := box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]
	if raw == "" || box.Status.Phase != agentsv1alpha1.SandboxRunning {
		return false
	}
	marker, ok := decodeAdoptionMarker(raw)
	pod := box.Status.PodInfo
	return ok && marker.PodName == pod.Name && marker.PodUID == pod.PodUID && reclaimConfirmed(&box.Status)
}

func (args EnsureFuncArgs) freshTransfer() bool {
	return args.reclaim != nil && args.reclaim.donor != nil
}

func matchesReclaimBinding(box *agentsv1alpha1.Sandbox, pod *corev1.Pod) bool {
	return pod != nil && pod.UID == box.Status.PodInfo.PodUID &&
		pod.Labels[agentsv1alpha1.PodLabelTemplateHash] == box.Status.UpdateRevision
}

// AdvanceReclaim starts the next pass from our own status write. Retire the
// donor only after confirmation and carry the cleanup version into Running.
func (args *EnsureFuncArgs) AdvanceReclaim(ctx context.Context, saved *agentsv1alpha1.Sandbox) (bool, error) {
	if !args.canAdvanceReclaim(saved) {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if saved.Status.Phase == agentsv1alpha1.SandboxRunning {
		if err := args.reclaim.finishTransfer(ctx, saved, true); err != nil {
			return false, err
		}
	}
	args.Box, args.Pod = saved, args.reclaim.pod
	args.NewStatus = saved.Status.DeepCopy()
	return true, nil
}

func (args EnsureFuncArgs) canAdvanceReclaim(saved *agentsv1alpha1.Sandbox) bool {
	if saved == nil || !args.freshTransfer() {
		return false
	}
	if !saved.DeletionTimestamp.IsZero() || saved.Generation != args.NewStatus.ObservedGeneration {
		return false
	}
	// With the binding already verified, only Resuming -> Running makes progress.
	if args.Pod != nil {
		return saved.Status.Phase == agentsv1alpha1.SandboxRunning
	}
	marker := saved.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]
	pod := args.reclaim.pod
	if marker != args.Box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] ||
		!matchesReclaimBinding(saved, pod) || !utils.IsPodOwnedBySandbox(pod, saved) {
		return false
	}
	return isDirectReclaimResume(saved, &saved.Status) || committedReclaim(saved)
}

// AdoptPooledPod handles a saved transfer first. If no donor is available,
// return false so the caller can cold-start in this reconcile.
func (r *ReclaimControl) AdoptPooledPod(ctx context.Context, args EnsureFuncArgs) (bool, error) {
	receiver, newStatus := args.Box, args.NewStatus
	if args.reclaim == nil {
		args.reclaim = &reclaimState{}
	}
	// Decode before locking a donor. The original SandboxClaim may have expired.
	if raw := receiver.Annotations[agentsv1alpha1.AnnotationUpdatedMetadataInClaim]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &args.reclaim.claimKeys); err != nil {
			return false, fmt.Errorf("decode claim metadata keys for %s: %w", klog.KObj(receiver), err)
		}
	}
	switch {
	case receiver.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] != "":
		return r.continueAdoption(ctx, &args)
	case !isDirectReclaimResume(receiver, newStatus):
		return false, nil
	case utils.SandboxHasPVCVolumes(receiver):
		// The running donor cannot attach new claims.
		r.recorder.Eventf(receiver, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimFailed,
			"reclaim cannot adopt a pooled pod with PVC volumes, creating a pod instead")
		return false, nil
	case receiver.Labels[agentsv1alpha1.LabelSandboxPool] == "":
		logf.FromContext(ctx).Info("No pool configured for Reclaim, falling back to cold start",
			"receiver", klog.KObj(receiver), "reason", agentsv1alpha1.SandboxResumeReasonReclaimNoStock)
		r.recorder.Eventf(receiver, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
			"no pool configured for reclaim")
		return false, nil
	case missingReclaimApprover(receiver):
		// Keep inventory available while the receiver cannot pass initialization.
		setReclaimResumeCondition(newStatus, agentsv1alpha1.SandboxResumeReasonReclaimFailed, externalhook.ErrMisconfigured.Error())
		return false, externalhook.ErrMisconfigured
	}
	opts := reclaimPickOptions(receiver)
	opts.BeforeLock = func(ctx context.Context, result *claimengine.ReclaimPickResult) error {
		return r.writeAdoptionMarker(ctx, result.Donor, receiver, result.Pod)
	}
	result, err := claimengine.PickForReclaim(ctx, opts, &r.pickCache, r.Client)
	switch {
	case errors.Is(err, claimengine.ErrNoReclaimCandidate):
		const message = "no usable donor in the pool, creating a Pod instead"
		logf.FromContext(ctx).Info("No available Reclaim donor, falling back to cold start",
			"pool", receiver.Labels[agentsv1alpha1.LabelSandboxPool], "receiver", klog.KObj(receiver),
			"reason", agentsv1alpha1.SandboxResumeReasonReclaimNoStock, "detail", err.Error())
		setReclaimResumeCondition(newStatus, agentsv1alpha1.SandboxResumeReasonReclaimNoStock, message)
		r.recorder.Event(receiver, corev1.EventTypeNormal, agentsv1alpha1.SandboxResumeReasonReclaimNoStock, message)
		return false, nil
	case err != nil:
		return false, err
	}
	logReclaimHandoff(ctx, "Locked Reclaim donor", receiver, result.Donor.Name, podInfoFor(result.Pod))
	return r.adoptDonorPod(ctx, args, result.Donor, result.Pod)
}

// SandboxUpdateOps must resume the previous template before applying its
// patch. Adopting the target version here could skip the upgrade hooks.
func isDirectReclaimResume(receiver *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus) bool {
	return status.Phase == agentsv1alpha1.SandboxResuming &&
		receiver.Annotations[agentsv1alpha1.AnnotationUpgradeResumeTrigger] != agentsv1alpha1.True &&
		agentsv1alpha1.PauseStrategyTypeFor(receiver) == agentsv1alpha1.PauseStrategyReclaim
}

func reclaimPickOptions(receiver *agentsv1alpha1.Sandbox) claimengine.ReclaimPickOptions {
	return claimengine.ReclaimPickOptions{
		Receiver:            receiver,
		ProbeUpdatesEnabled: probeFeatureEnabled() && kruiseIntegrationEnabled(),
	}
}

func missingReclaimApprover(receiver *agentsv1alpha1.Sandbox) bool {
	return externalhook.Enabled(receiver.Annotations, receiver.Labels) && !externalhook.HasApprover()
}

// TODO: Evaluate higher queue priority for direct Reclaim wakes across Sandbox
// events, Pod events and retries. Measure p99 wake latency and pool refill
// throughput under bulk creation before enabling it.

func setReclaimResumeCondition(status *agentsv1alpha1.SandboxStatus, reason, message string) {
	utils.SetSandboxCondition(status, metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionResumed),
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	})
}

func (r *ReclaimControl) writeAdoptionMarker(ctx context.Context, donor, receiver *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	marker, err := json.Marshal(reclaimAdoption{
		DonorName: donor.Name, DonorUID: donor.UID, PodName: pod.Name, PodUID: pod.UID, Generation: receiver.Generation,
	})
	if err != nil {
		return fmt.Errorf("encode reclaim adoption marker: %w", err)
	}
	updated := receiver.DeepCopy()
	metav1.SetMetaDataAnnotation(&updated.ObjectMeta, agentsv1alpha1.AnnotationReclaimAdoptedFrom, string(marker))
	return r.patchReceiver(ctx, receiver, updated, "mark reclaim adoption")
}

// Use the locked donor returned by the API server. A failed delete leaves
// the receiver marker intact for recovery.
func (s *reclaimState) finishTransfer(ctx context.Context, receiver *agentsv1alpha1.Sandbox, confirmed bool) error {
	if _, err := retireReclaimDonor(ctx, s.control.Client, s.donor); err != nil {
		return err
	}
	s.donor = nil // The next status write must not advance this transfer again.
	return s.control.clearTransfer(ctx, receiver, confirmed)
}

// A pending resume must keep the pause finalizer until the Pod is confirmed.
func (r *ReclaimControl) clearTransfer(ctx context.Context, receiver *agentsv1alpha1.Sandbox, confirmed bool) error {
	updated := receiver.DeepCopy()
	delete(updated.Annotations, agentsv1alpha1.AnnotationReclaimAdoptedFrom)
	if confirmed {
		controllerutil.RemoveFinalizer(updated, SandboxFinalizer)
	}
	return r.patchReceiver(ctx, receiver, updated, "clear reclaim marker")
}

// Each write uses the version returned by the previous successful patch.
func (r *ReclaimControl) patchReceiver(ctx context.Context, receiver, updated *agentsv1alpha1.Sandbox, action string) error {
	if err := r.Patch(ctx, updated, client.MergeFromWithOptions(receiver, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("failed to %s on %s: %w", action, klog.KObj(receiver), err)
	}
	*receiver = *updated
	// A failed status write must not let a retry miss the saved transfer marker.
	ResourceVersionExpectations.Expect(receiver)
	return nil
}

// Apply the same instance overrides to the running Pod and the template used
// for recreation. Untracked template metadata follows the pool revision.
func (args EnsureFuncArgs) stampReclaimMetadata(meta *metav1.ObjectMeta) {
	labels := claimengine.GetPodLabels(args.Box)
	for _, key := range args.reclaim.claimKeys.Labels {
		if value, ok := labels[key]; ok && !annotationutils.IsBlackListed(key) && key != agentsv1alpha1.PodLabelTemplateHash {
			metav1.SetMetaDataLabel(meta, key, value)
		}
	}
	annotations := claimengine.GetPodAnnotations(args.Box)
	for _, key := range args.reclaim.claimKeys.Annotations {
		if value, ok := annotations[key]; ok && !annotationutils.IsBlackListed(key) && key != agentsv1alpha1.AnnotationPodProbe {
			metav1.SetMetaDataAnnotation(meta, key, value)
		}
	}
	// Claim sets these independently of the user-supplied keys.
	for _, key := range []string{agentsv1alpha1.AnnotationOwner, agentsv1alpha1.LabelAllowInternetAccess} {
		if value, ok := labels[key]; ok {
			metav1.SetMetaDataLabel(meta, key, value)
		} else {
			delete(meta.Labels, key)
		}
	}
}

// adoptDonorPod also resumes a transfer interrupted between the Pod and
// Sandbox writes. Never copy the live Pod spec with injected runtime state.
func (r *ReclaimControl) adoptDonorPod(ctx context.Context, args EnsureFuncArgs, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) (bool, error) {
	receiver := args.Box
	template := donor.Spec.Template.DeepCopy()
	args.stampReclaimMetadata(&template.ObjectMeta)
	hash, immutable := revision.HashPodTemplate(template)
	// Selection and recovery only pass a Pod controlled by the donor or receiver.
	// Replace just the donor reference, preserving other owners.
	controller := metav1.GetControllerOfNoCopy(pod)
	if controller.UID == donor.UID {
		orig := pod.DeepCopy()
		*controller = *metav1.NewControllerRef(receiver, sandboxControllerKind)
		stampSandboxPodIdentity(pod, receiver)
		pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = hash
		args.stampReclaimMetadata(&pod.ObjectMeta)
		metav1.SetMetaDataAnnotation(&pod.ObjectMeta, agentsv1alpha1.AnnotationOwner, receiver.Name)
		if err := r.Patch(ctx, pod, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
			return false, fmt.Errorf("failed to reparent adopted pod %s: %w", klog.KObj(pod), err)
		}
		ResourceVersionExpectations.Expect(pod)
		logReclaimHandoff(ctx, "Transferred Reclaim Pod ownership", receiver, donor.Name, podInfoFor(pod))
		args.reclaim.control = r
		args.reclaim.donor, args.reclaim.pod = donor, pod
	} else if pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != hash {
		return r.markTransferredPodColdStart(args, pod)
	}

	target := receiver
	if args.NewStatus.UpdateRevision != hash || receiver.Annotations[agentsv1alpha1.SandboxHashImmutablePart] != immutable {
		target = receiver.DeepCopy()
		target.Spec.Template = template
		metav1.SetMetaDataAnnotation(&target.ObjectMeta, agentsv1alpha1.SandboxHashImmutablePart, immutable)
	}

	// Only the first successful ownership patch can start /init before binding.
	// Recovery always persists Resuming and rechecks the bound Pod.
	var ready bool
	var reason string
	firstTransfer := args.freshTransfer() && args.reclaim.marker == "" && receiver.Status.Phase == agentsv1alpha1.SandboxPaused
	if firstTransfer && pod.Labels[agentsv1alpha1.PodLabelTemplateHash] == hash && utils.IsPodOwnedBySandbox(pod, receiver) {
		var err error
		ready, reason, err = r.checkTransferredPod(ctx, target, pod)
		if err != nil {
			return false, err
		}
		if ready && canOverlapReclaimInit(target) {
			args.reclaim.startInit(ctx, target, pod)
		}
	}

	if target != receiver {
		if err := r.patchReceiver(ctx, receiver, target, "refresh reclaim template"); err != nil {
			return false, err
		}
	}
	r.recordAdoptionBinding(receiver, args.NewStatus, pod)
	args.NewStatus.ObservedGeneration = receiver.Generation
	r.confirmTransfer(args, ready, reason)
	return true, nil
}

// Preserve the binding so the fallback can delete only the transferred Pod.
func (r *ReclaimControl) markTransferredPodColdStart(args EnsureFuncArgs, pod *corev1.Pod) (bool, error) {
	args.NewStatus.PodInfo = podInfoFor(pod)
	r.fallbackToColdStart(args, "cannot confirm that the transferred Pod matches the receiver")
	return true, nil
}

func logReclaimHandoff(ctx context.Context, message string, receiver *agentsv1alpha1.Sandbox, donor string, pod agentsv1alpha1.PodInfo) {
	logf.FromContext(ctx).Info(message, "pool", receiver.Labels[agentsv1alpha1.LabelSandboxPool],
		"receiver", klog.KObj(receiver), "donor", klog.KRef(receiver.Namespace, donor),
		"pod", klog.KRef(receiver.Namespace, pod.Name), "podUID", pod.PodUID)
}

// LogReclaimBindingSaved reports only a new binding confirmed by the status patch.
func LogReclaimBindingSaved(ctx context.Context, previous, saved *agentsv1alpha1.Sandbox) {
	marker := saved.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]
	pod := saved.Status.PodInfo
	if marker == "" || previous.Status.PodInfo.PodUID == pod.PodUID {
		return
	}
	adoption, ok := decodeAdoptionMarker(marker)
	resumed := sandboxobservation.Condition(&saved.Status, string(agentsv1alpha1.SandboxConditionResumed))
	if ok && adoption.PodUID == pod.PodUID && isReclaimAdoptionCondition(resumed) {
		logReclaimHandoff(ctx, "Saved Reclaim Pod binding", saved, adoption.DonorName, pod)
	}
}

// recordAdoptionBinding publishes the binding and leaves ordinary resume to initialize
// the runtime, remount storage, and run the post-resume hook.
func (r *ReclaimControl) recordAdoptionBinding(receiver *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus, pod *corev1.Pod) {
	status.PodInfo = podInfoFor(pod)
	status.UpdateRevision = pod.Labels[agentsv1alpha1.PodLabelTemplateHash]
	reason := agentsv1alpha1.SandboxResumeReasonReclaimAdopt
	message := fmt.Sprintf("adopted pod %s from the pool", pod.Name)
	if previous := receiver.Status.UpdateRevision; previous != "" && previous != status.UpdateRevision {
		reason = agentsv1alpha1.SandboxResumeReasonReclaimDrift
		message = fmt.Sprintf("adopted pod %s from a different pool revision", pod.Name)
	}
	setReclaimResumeCondition(status, reason, message)
	r.recorder.Eventf(receiver, corev1.EventTypeNormal, reason, "%s", message)
}

func (r *ReclaimControl) fallbackToColdStart(args EnsureFuncArgs, message string) {
	setReclaimResumeCondition(args.NewStatus, agentsv1alpha1.SandboxResumeReasonReclaimColdStart, message)
	r.recorder.Event(args.Box, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimColdStart, message)
}

func decodeAdoptionMarker(marker string) (reclaimAdoption, bool) {
	var a reclaimAdoption
	err := json.Unmarshal([]byte(marker), &a)
	return a, err == nil && a.DonorName != "" && a.DonorUID != "" && a.PodName != "" && a.PodUID != ""
}

// PrepareReclaim exposes an unbound Pod to the expectation gate and reuses
// that observation during recovery, including a missing or replaced Pod.
func (args *EnsureFuncArgs) PrepareReclaim(ctx context.Context, reader client.Reader) (*corev1.Pod, error) {
	box := args.Box
	marker := box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]
	if marker == "" {
		if args.Pod == nil && agentsv1alpha1.PauseStrategyTypeFor(box) == agentsv1alpha1.PauseStrategyReclaim {
			args.reclaim = &reclaimState{}
		}
		return nil, nil
	}
	adoption, pod, err := args.observeAdoption(ctx, reader, marker)
	args.reclaim = &reclaimState{marker: marker, adoption: adoption, pod: pod}
	if pod == args.Pod {
		return nil, err // The ordinary expectation gate already covers args.Pod.
	}
	return pod, err
}

func (args EnsureFuncArgs) observeAdoption(ctx context.Context, reader client.Reader, marker string) (*reclaimAdoption, *corev1.Pod, error) {
	if state := args.reclaim; state != nil && state.marker == marker {
		return state.adoption, state.pod, nil
	}
	a, valid := decodeAdoptionMarker(marker)
	if !valid {
		return nil, nil, nil
	}
	if args.Pod != nil && args.Pod.UID == a.PodUID {
		return &a, args.Pod, nil
	}
	pod := &corev1.Pod{}
	key := client.ObjectKey{Namespace: args.Box.Namespace, Name: a.PodName}
	if err := reader.Get(ctx, key, pod); client.IgnoreNotFound(err) != nil {
		return nil, nil, fmt.Errorf("read reclaim pod %s: %w", key, err)
	}
	if pod.UID != a.PodUID {
		pod = nil
	}
	return &a, pod, nil
}

// CancelInterruptedReclaim retries confirmed cleanup or finishes a transfer before pause or deletion.
// The first binding write may have failed while the receiver still reports Paused.
// On deletion, it restores args.Pod for normal termination. Only a new pause
// waits here for the transferred Pod to disappear.
func (args *EnsureFuncArgs) CancelInterruptedReclaim(ctx context.Context, cli client.Client, recorder record.EventRecorder) (bool, error) {
	box := args.Box
	if box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] == "" {
		return false, nil
	}
	if !stoppingReclaim(box) && !committedReclaim(box) {
		return false, nil
	}
	pending, err := NewReclaimControl(cli, recorder).continueAdoption(ctx, args)
	if err != nil || !pending || !args.Box.DeletionTimestamp.IsZero() {
		return false, err
	}
	return true, deleteSandboxPod(ctx, cli, args.Box, args.Pod)
}

func stoppingReclaim(box *agentsv1alpha1.Sandbox) bool {
	// An upgrade can resume a Pod while spec.paused is still true.
	return !box.DeletionTimestamp.IsZero() || (box.Spec.Paused && box.Status.Phase != agentsv1alpha1.SandboxUpgrading)
}

func (r *ReclaimControl) continueAdoption(ctx context.Context, args *EnsureFuncArgs) (bool, error) {
	receiver := args.Box
	marker := receiver.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]
	adoption, pod, err := args.observeAdoption(ctx, r.Client, marker)
	if err != nil {
		return false, err
	}
	if adoption == nil {
		// Discard an unusable marker so the receiver can retry and the donor can release its lock.
		r.recorder.Event(receiver, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimFailed,
			"discarding malformed reclaim adoption marker")
		return false, r.clearTransfer(ctx, receiver, false)
	}

	donor, err := r.recordedDonor(ctx, receiver.Namespace, adoption)
	if err != nil {
		return false, err
	}
	stopping := stoppingReclaim(receiver)
	owned := utils.IsPodOwnedBySandbox(pod, receiver)
	live := pod != nil && pod.DeletionTimestamp.IsZero()
	bound := receiver.Status.PodInfo.PodUID == adoption.PodUID
	if live && !stopping && !bound {
		changed := adoption.Generation != 0 && adoption.Generation != receiver.Generation
		if handled, err := r.resumeUnboundTransfer(ctx, *args, donor, pod, changed); err != nil || handled {
			return handled, err
		}
	}

	// Recovery has no ownership patch response. Verify the lock and Pod
	// before discarding the marker, even for a saved binding.
	switch {
	case holdsReclaimLock(donor, receiver) && donor.DeletionTimestamp.IsZero():
		_, err = releaseReclaimDonor(ctx, r.Client, donor, pod)
	case !bound && !owned && live:
		// Verify stale ownership before losing the only record of an unbound transfer.
		_, err = verifyReclaimPodVersion(ctx, r.Client, pod)
	}
	if err != nil {
		return false, err
	}
	if committedReclaim(receiver) {
		// A later pause or deletion must run its normal lifecycle.
		return false, r.clearTransfer(ctx, receiver, !stopping)
	}
	if owned && stopping {
		// The marker may be the only record of the transferred Pod until it is gone.
		args.Pod = pod
		return true, nil
	}
	if err := r.clearTransfer(ctx, receiver, false); err != nil {
		return false, err
	}
	// Let the marker update trigger another pass if the first lookup missed the Pod.
	return owned && live && args.Pod != pod, nil
}

// A transferred Pod can outlive its donor. Never release a replacement's lock.
func (r *ReclaimControl) recordedDonor(ctx context.Context, namespace string, adoption *reclaimAdoption) (*agentsv1alpha1.Sandbox, error) {
	donor := &agentsv1alpha1.Sandbox{}
	key := client.ObjectKey{Namespace: namespace, Name: adoption.DonorName}
	if err := r.Get(ctx, key, donor); client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("read reclaim donor %s: %w", key, err)
	}
	if donor.UID != adoption.DonorUID {
		return nil, nil
	}
	return donor, nil
}

// The owner identifies which step was interrupted. A receiver edit prevents
// a new transfer, but cannot undo an ownership change that already succeeded.
func (r *ReclaimControl) resumeUnboundTransfer(ctx context.Context, args EnsureFuncArgs, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod, changed bool) (bool, error) {
	receiver := args.Box
	if !utils.IsPodOwnedBySandbox(pod, receiver) {
		if changed || donor == nil {
			return false, nil
		}
		return r.retryDonorTransfer(ctx, args, donor, pod)
	}

	// Our own template patch may have advanced generation before the binding failed.
	hash := pod.Labels[agentsv1alpha1.PodLabelTemplateHash]
	if hash == "" {
		return r.markTransferredPodColdStart(args, pod)
	}
	// Bind the actual revision and leave later edits to the normal upgrade path.
	if changed || args.NewStatus.UpdateRevision == hash {
		r.recordAdoptionBinding(receiver, args.NewStatus, pod)
		return true, nil
	}
	// Only a locked donor can finish an interrupted template write.
	if !holdsReclaimLock(donor, receiver) || donor.Spec.Template == nil {
		return r.markTransferredPodColdStart(args, pod)
	}
	return r.adoptDonorPod(ctx, args, donor, pod)
}

// Retry the recorded donor only. A competing claim wins the lock.
func (r *ReclaimControl) retryDonorTransfer(ctx context.Context, args EnsureFuncArgs, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) (bool, error) {
	receiver := args.Box
	if !isDirectReclaimResume(receiver, args.NewStatus) || utils.SandboxHasPVCVolumes(receiver) || missingReclaimApprover(receiver) {
		return false, nil
	}
	opts := reclaimPickOptions(receiver)
	reason, err := opts.DonorRejectReason(ctx, r.Client, donor)
	if err != nil || reason != "" || opts.PodRejectReason(donor, pod) != "" {
		return false, err
	}
	switch {
	case donor.Annotations[agentsv1alpha1.AnnotationLock] == "":
		if err := claimengine.LockReclaimDonor(ctx, r.Client, donor, receiver); err != nil {
			return false, err
		}
		logReclaimHandoff(ctx, "Locked Reclaim donor", receiver, donor.Name, podInfoFor(pod))
	case !holdsReclaimLock(donor, receiver):
		return false, nil
	}
	return r.adoptDonorPod(ctx, args, donor, pod)
}

func holdsReclaimLock(donor, receiver *agentsv1alpha1.Sandbox) bool {
	return donor != nil && donor.Annotations[agentsv1alpha1.AnnotationLock] == string(receiver.UID) &&
		donor.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf] == receiver.Name
}

// An optimistic no-op patch verifies the cached owner. A conflict leaves
// the marker and lock intact for retry. A missing Pod needs no further check.
func verifyReclaimPodVersion(ctx context.Context, cli client.Client, pod *corev1.Pod) (bool, error) {
	patch := client.MergeFromWithOptions(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
	err := cli.Patch(ctx, pod, patch)
	if client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("verify reclaim Pod ownership for %s: %w", klog.KObj(pod), err)
	}
	return err == nil, nil
}

// releaseReclaimDonor reports whether this call unlocked or retired the donor.
// A donor already deleted by another reconcile needs no action or event.
func releaseReclaimDonor(ctx context.Context, cli client.Client, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) (bool, error) {
	if utils.IsPodOwnedBySandbox(pod, donor) && pod.DeletionTimestamp.IsZero() {
		exists, err := verifyReclaimPodVersion(ctx, cli, pod)
		if err != nil {
			return false, err
		}
		if exists {
			return claimengine.UnlockReclaimDonor(ctx, cli, donor)
		}
		// The Pod disappeared during verification. Retire the donor below
		// so its stale Ready condition cannot put it back in the pool.
	}

	return retireReclaimDonor(ctx, cli, donor)
}

func retireReclaimDonor(ctx context.Context, cli client.Client, donor *agentsv1alpha1.Sandbox) (bool, error) {
	err := cli.Delete(ctx, donor, client.PropagationPolicy(metav1.DeletePropagationOrphan),
		client.Preconditions{UID: &donor.UID, ResourceVersion: &donor.ResourceVersion})
	if client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("failed to orphan-delete reclaim donor %s: %w", klog.KObj(donor), err)
	}
	return err == nil, nil
}

// IsReclaimDonor identifies a pool member reserved for a receiver.
func IsReclaimDonor(box *agentsv1alpha1.Sandbox) bool {
	return box.DeletionTimestamp.IsZero() && box.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf] != "" &&
		box.Annotations[agentsv1alpha1.AnnotationLock] != "" && sandboxobservation.ControlledBySandboxSet(box) &&
		box.Labels[agentsv1alpha1.LabelSandboxIsClaimed] != agentsv1alpha1.True
}

// ReconcileReclaimDonorLock schedules another check for an active transfer.
// If the receiver has moved on, it unlocks or retires the donor.
func ReconcileReclaimDonorLock(ctx context.Context, cli client.Client, recorder record.EventRecorder, donor *agentsv1alpha1.Sandbox) (time.Duration, error) {
	key := client.ObjectKey{Namespace: donor.Namespace, Name: donor.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf]}
	receiver := &agentsv1alpha1.Sandbox{}
	if err := cli.Get(ctx, key, receiver); client.IgnoreNotFound(err) != nil {
		return 0, fmt.Errorf("read reclaim receiver %s: %w", key, err)
	} else if err == nil && holdsReclaimLock(donor, receiver) {
		adoption, valid := decodeAdoptionMarker(receiver.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		if valid && adoption.DonorUID == donor.UID && adoption.DonorName == donor.Name {
			// Receiver updates do not enqueue the donor.
			return time.Minute, nil
		}
	}

	pod := &corev1.Pod{}
	podKey := client.ObjectKey{Namespace: donor.Namespace, Name: agentsv1alpha1.PodNameFor(donor)}
	if err := cli.Get(ctx, podKey, pod); client.IgnoreNotFound(err) != nil {
		return 0, fmt.Errorf("read reclaim donor Pod %s: %w", podKey, err)
	}
	released, err := releaseReclaimDonor(ctx, cli, donor, pod)
	if err != nil || !released {
		return 0, err
	}
	logf.FromContext(ctx).Info("Released stale reclaim donor lock", "sandbox", klog.KObj(donor), "receiver", key.Name)
	recorder.Eventf(donor, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimFailed,
		"released reclaim lock: receiver %s no longer holds the adoption", key.Name)
	return 0, nil
}
