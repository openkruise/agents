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
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
)

// Keep the pool wait short enough to leave time for a cold start on traffic-driven wakes.
const reclaimPoolWait = 5 * time.Second

// ReclaimControl adopts a warm Pod from the Sandbox's original SandboxSet.
// The donor Pod keeps its name, so consumers resolve it through PodNameFor.
type ReclaimControl struct {
	client.Client
	recorder  record.EventRecorder
	pickCache sync.Map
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

// AdoptPooledPod returns true while adopting a Pod or waiting for pool stock.
// Persist the marker, lock the donor, transfer the Pod and publish its binding.
// A later reconcile can then delete the donor and remove the marker.
func (r *ReclaimControl) AdoptPooledPod(ctx context.Context, args EnsureFuncArgs) (bool, error) {
	receiver, newStatus := args.Box, args.NewStatus
	if marker := receiver.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]; marker != "" {
		return r.resumeAdoption(ctx, args, marker)
	}
	if !isDirectReclaimResume(receiver, newStatus) {
		return false, nil
	}
	// Adoption cannot attach claims to the donor Pod's immutable volumes.
	if utils.SandboxHasPVCVolumes(receiver) {
		r.recorder.Eventf(receiver, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimFailed,
			"reclaim cannot adopt a pooled pod with PVC volumes, creating a pod instead")
		return false, nil
	}

	pool := receiver.Labels[agentsv1alpha1.LabelSandboxPool]
	if pool == "" {
		r.recorder.Eventf(receiver, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
			"no pool configured for reclaim")
		return false, nil
	}
	now := time.Now()
	cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionResumed))
	// Keep inventory available while the receiver cannot pass initialization.
	if missingReclaimApprover(receiver) {
		setReclaimResumeCondition(newStatus, agentsv1alpha1.SandboxResumeReasonReclaimFailed, externalhook.ErrMisconfigured.Error(), now)
		return false, externalhook.ErrMisconfigured
	}
	if reclaimWaitRemaining(cond, now) <= 0 {
		reason := agentsv1alpha1.SandboxResumeReasonReclaimTimeout
		message := fmt.Sprintf("no usable donor pod within %s, falling back to creating a pod", reclaimPoolWait)
		if cond.Reason != reason {
			r.recorder.Event(receiver, corev1.EventTypeWarning, reason, message)
		}
		setReclaimResumeCondition(newStatus, reason, message, now)
		return false, nil
	}

	opts := reclaimPickOptions(receiver)
	opts.BeforeLock = func(ctx context.Context, result *claimengine.ReclaimPickResult) error {
		return r.markAdoptingFrom(ctx, result.Donor, receiver, result.Pod)
	}
	result, err := claimengine.PickForReclaim(ctx, opts, &r.pickCache, r.Client)
	if err != nil {
		if errors.Is(err, claimengine.ErrNoReclaimCandidate) {
			logf.FromContext(ctx).Info("Reclaim found no usable donor", "sandbox", klog.KObj(receiver), "pool", pool)
			setReclaimResumeCondition(newStatus, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
				"waiting for a usable donor pod in the pool", now)
			return true, nil
		}
		return false, err
	}

	return r.adoptDonorPod(ctx, args, result.Donor, result.Pod)
}

// SandboxUpdateOps must resume the previous template before applying its
// patch. Adopting the target version here could skip the upgrade hooks.
func isDirectReclaimResume(box *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus) bool {
	return status.Phase == agentsv1alpha1.SandboxResuming &&
		box.Annotations[agentsv1alpha1.AnnotationUpgradeResumeTrigger] != agentsv1alpha1.True &&
		agentsv1alpha1.PauseStrategyTypeFor(box) == agentsv1alpha1.PauseStrategyReclaim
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

// ReclaimResumeRequeueAfter schedules another pool check while a resume is
// waiting for stock. Pool members' watch events enqueue their own Sandboxes.
func ReclaimResumeRequeueAfter(receiver *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus, now time.Time) time.Duration {
	if !isDirectReclaimResume(receiver, status) ||
		receiver.Labels[agentsv1alpha1.LabelSandboxPool] == "" || utils.SandboxHasPVCVolumes(receiver) {
		return 0
	}
	cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionResumed))
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != agentsv1alpha1.SandboxResumeReasonReclaimNoStock {
		return 0
	}
	return min(time.Second, max(time.Millisecond, reclaimWaitRemaining(cond, now)))
}

// A change of reason while Resumed is False keeps its original transition time.
func reclaimWaitRemaining(cond *metav1.Condition, now time.Time) time.Duration {
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.LastTransitionTime.IsZero() {
		return reclaimPoolWait
	}
	return cond.LastTransitionTime.Add(reclaimPoolWait).Sub(now)
}

func setReclaimResumeCondition(status *agentsv1alpha1.SandboxStatus, reason, message string, now time.Time) {
	if cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionResumed)); cond != nil && cond.LastTransitionTime.IsZero() {
		cond.LastTransitionTime = metav1.NewTime(now)
	}
	utils.SetSandboxCondition(status, metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionResumed),
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.NewTime(now),
	})
}

func (r *ReclaimControl) markAdoptingFrom(ctx context.Context, donor, receiver *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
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

func (r *ReclaimControl) clearAdoptionMarker(ctx context.Context, receiver *agentsv1alpha1.Sandbox) error {
	updated := receiver.DeepCopy()
	delete(updated.Annotations, agentsv1alpha1.AnnotationReclaimAdoptedFrom)
	return r.patchReceiver(ctx, receiver, updated, "clear reclaim marker")
}

// Each write uses the version returned by the previous successful patch.
func (r *ReclaimControl) patchReceiver(ctx context.Context, receiver, updated *agentsv1alpha1.Sandbox, action string) error {
	if err := r.Patch(ctx, updated, client.MergeFromWithOptions(receiver, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("failed to %s on %s: %w", action, klog.KObj(receiver), err)
	}
	*receiver = *updated
	return nil
}

// Claim ownership and network access must survive both the handoff and
// a later Pod recreation from the refreshed template.
func stampReclaimLabels(meta *metav1.ObjectMeta, receiver *agentsv1alpha1.Sandbox) {
	for _, key := range []string{agentsv1alpha1.AnnotationOwner, agentsv1alpha1.LabelAllowInternetAccess} {
		if value, ok := claimengine.GetPodLabels(receiver)[key]; ok {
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
	stampReclaimLabels(&template.ObjectMeta, receiver)
	hash, immutable := revision.HashPodTemplate(template)
	if !utils.IsPodOwnedBySandbox(pod, receiver) {
		if err := r.transferPod(ctx, donor, receiver, pod, hash); err != nil {
			return false, err
		}
	} else if pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != hash {
		return r.cancelTransferredPod(args, pod)
	}

	// Write the template only after the ownership change succeeds. Keep the
	// marker until the status binding is durable.
	if args.NewStatus.UpdateRevision != hash || receiver.Annotations[agentsv1alpha1.SandboxHashImmutablePart] != immutable {
		updated := receiver.DeepCopy()
		updated.Spec.Template = template
		metav1.SetMetaDataAnnotation(&updated.ObjectMeta, agentsv1alpha1.SandboxHashImmutablePart, immutable)
		if err := r.patchReceiver(ctx, receiver, updated, "refresh reclaim template"); err != nil {
			return false, err
		}
	}
	r.recordAdoption(receiver, args.NewStatus, pod)
	args.NewStatus.UpdateRevision = hash
	args.NewStatus.ObservedGeneration = receiver.Generation
	return true, nil
}

func (r *ReclaimControl) transferPod(ctx context.Context, donor, receiver *agentsv1alpha1.Sandbox, pod *corev1.Pod, hash string) error {
	orig := pod.DeepCopy()
	// The donor's controller reference must go first, otherwise
	// SetControllerReference refuses to install a second one.
	pod.OwnerReferences = slices.DeleteFunc(pod.OwnerReferences, func(ref metav1.OwnerReference) bool {
		return ref.UID == donor.UID
	})
	if err := controllerutil.SetControllerReference(receiver, pod, r.Client.Scheme()); err != nil {
		return fmt.Errorf("failed to set controller reference on adopted pod %s: %w", klog.KObj(pod), err)
	}
	stampSandboxPodIdentity(pod, receiver)
	pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = hash
	stampReclaimLabels(&pod.ObjectMeta, receiver)
	metav1.SetMetaDataAnnotation(&pod.ObjectMeta, agentsv1alpha1.AnnotationOwner, receiver.Name)
	if err := r.Client.Patch(ctx, pod, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("failed to reparent adopted pod %s: %w", klog.KObj(pod), err)
	}
	return nil
}

// Preserve the binding so the fallback can delete only the transferred Pod.
func (r *ReclaimControl) cancelTransferredPod(args EnsureFuncArgs, pod *corev1.Pod) (bool, error) {
	args.NewStatus.PodInfo = podInfoFor(pod)
	r.fallbackToColdStart(args, "template changed or donor lost before the adopted Pod binding was saved")
	return true, nil
}

// recordAdoption publishes the binding and leaves ordinary resume to initialize
// the runtime, remount storage, and run the post-resume hook.
func (r *ReclaimControl) recordAdoption(receiver *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus, pod *corev1.Pod) {
	status.PodInfo = podInfoFor(pod)
	reason := agentsv1alpha1.SandboxResumeReasonReclaimAdopt
	message := fmt.Sprintf("adopted pod %s from the pool", pod.Name)
	if previous := receiver.Status.UpdateRevision; previous != "" && previous != pod.Labels[agentsv1alpha1.PodLabelTemplateHash] {
		reason = agentsv1alpha1.SandboxResumeReasonReclaimDrift
		message = fmt.Sprintf("adopted pod %s from a different pool revision", pod.Name)
	}
	setReclaimResumeCondition(status, reason, message, time.Now())
	r.recorder.Eventf(receiver, corev1.EventTypeNormal, reason, "%s", message)
}

func (r *ReclaimControl) removeAdoptedPod(ctx context.Context, receiver *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	if !pod.DeletionTimestamp.IsZero() || !utils.IsPodOwnedBySandbox(pod, receiver) {
		return nil
	}
	return deleteTerminatingPod(ctx, r.Client, receiver, pod)
}

func (r *ReclaimControl) fallbackToColdStart(args EnsureFuncArgs, message string) {
	setReclaimResumeCondition(args.NewStatus, agentsv1alpha1.SandboxResumeReasonReclaimColdStart, message, time.Now())
	r.recorder.Event(args.Box, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimColdStart, message)
}

func decodeAdoptionMarker(marker string) (reclaimAdoption, bool) {
	var adoption reclaimAdoption
	if err := json.Unmarshal([]byte(marker), &adoption); err != nil {
		return reclaimAdoption{}, false
	}
	return adoption, adoption.DonorName != "" && adoption.DonorUID != "" && adoption.PodName != "" && adoption.PodUID != ""
}

func (r *ReclaimControl) resumeAdoption(ctx context.Context, args EnsureFuncArgs, marker string) (bool, error) {
	receiver := args.Box
	adoption, valid := decodeAdoptionMarker(marker)
	if !valid {
		// Discard an unusable marker so the receiver can retry and the donor can release its lock.
		r.recorder.Event(receiver, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimFailed,
			"discarding malformed reclaim adoption marker")
		return false, r.clearAdoptionMarker(ctx, receiver)
	}

	donor, pod, err := r.resolveAdoptionTargets(ctx, receiver, adoption)
	if err != nil {
		return false, err
	}

	// Save the binding before releasing the donor unless the receiver is
	// stopping. An upgrade can resume a Pod while spec.paused is still true.
	stopping := !receiver.DeletionTimestamp.IsZero() || args.NewStatus.Phase == agentsv1alpha1.SandboxPaused
	changed := adoption.Generation != 0 && adoption.Generation != receiver.Generation
	owned := utils.IsPodOwnedBySandbox(pod, receiver)
	locked := holdsReclaimLock(donor, receiver)
	binding := receiver.Status.PodInfo
	bound := binding.Name == adoption.PodName && binding.PodUID == adoption.PodUID
	if owned && !stopping && !bound && pod.DeletionTimestamp.IsZero() {
		// Our own template patch may advance generation before a failed status write.
		if args.NewStatus.UpdateRevision == pod.Labels[agentsv1alpha1.PodLabelTemplateHash] {
			r.recordAdoption(receiver, args.NewStatus, pod)
			return true, nil
		}
		if changed || !locked || donor.Spec.Template == nil {
			return r.cancelTransferredPod(args, pod)
		}
		return r.adoptDonorPod(ctx, args, donor, pod)
	}
	if !owned && !stopping && !changed && donor != nil {
		ok, err := r.revalidateAndLockDonor(ctx, args, donor, pod)
		if err != nil {
			return false, err
		}
		if ok {
			return r.adoptDonorPod(ctx, args, donor, pod)
		}
	}

	// Completion and cancellation both release only this receiver's lock.
	if locked && donor.DeletionTimestamp.IsZero() {
		if _, err := releaseReclaimDonor(ctx, r.Client, donor, pod); err != nil {
			return false, err
		}
	}
	if owned && stopping {
		// The marker may be the only record of the transferred Pod until it is gone.
		return true, r.removeAdoptedPod(ctx, receiver, pod)
	}
	if err := r.clearAdoptionMarker(ctx, receiver); err != nil {
		return false, err
	}
	// Let the marker update trigger another pass if the first lookup missed the Pod.
	return owned && pod.DeletionTimestamp.IsZero() && (args.Pod == nil || args.Pod.UID != pod.UID), nil
}

// Resolve both identities independently: the transferred Pod can outlive its donor.
func (r *ReclaimControl) resolveAdoptionTargets(ctx context.Context, receiver *agentsv1alpha1.Sandbox, adoption reclaimAdoption) (*agentsv1alpha1.Sandbox, *corev1.Pod, error) {
	donor := &agentsv1alpha1.Sandbox{}
	donorKey := client.ObjectKey{Namespace: receiver.Namespace, Name: adoption.DonorName}
	if err := r.Client.Get(ctx, donorKey, donor); client.IgnoreNotFound(err) != nil {
		return nil, nil, fmt.Errorf("read reclaim donor %s: %w", donorKey, err)
	} else if apierrors.IsNotFound(err) || donor.UID != adoption.DonorUID {
		donor = nil
	}

	pod := &corev1.Pod{}
	podKey := client.ObjectKey{Namespace: receiver.Namespace, Name: adoption.PodName}
	if err := r.Client.Get(ctx, podKey, pod); client.IgnoreNotFound(err) != nil {
		return nil, nil, fmt.Errorf("read reclaim pod %s: %w", podKey, err)
	} else if apierrors.IsNotFound(err) || pod.UID != adoption.PodUID {
		pod = nil
	}
	return donor, pod, nil
}

// Revalidate a saved selection and acquire its lock if the first attempt
// stopped before locking. Never replace a competing claim's lock.
func (r *ReclaimControl) revalidateAndLockDonor(ctx context.Context, args EnsureFuncArgs, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) (bool, error) {
	receiver := args.Box
	if !isDirectReclaimResume(receiver, args.NewStatus) || utils.SandboxHasPVCVolumes(receiver) || missingReclaimApprover(receiver) {
		return false, nil
	}
	opts := reclaimPickOptions(receiver)
	reason, err := opts.CheckDonor(ctx, r.Client, donor)
	if err != nil || reason != "" || opts.PodRejection(donor, pod) != "" {
		return false, err
	}
	if donor.Annotations[agentsv1alpha1.AnnotationLock] != "" {
		return holdsReclaimLock(donor, receiver), nil
	}
	err = claimengine.LockReclaimDonor(ctx, r.Client, donor, string(receiver.UID), receiver.Name)
	return err == nil, err
}

func holdsReclaimLock(donor, receiver *agentsv1alpha1.Sandbox) bool {
	return donor != nil && donor.Annotations[agentsv1alpha1.AnnotationLock] == string(receiver.UID) &&
		donor.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf] == receiver.Name
}

// releaseReclaimDonor reports whether this call unlocked or retired the donor.
// A donor already deleted by another reconcile needs no action or event.
func releaseReclaimDonor(ctx context.Context, cli client.Client, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) (bool, error) {
	if utils.IsPodOwnedBySandbox(pod, donor) && pod.DeletionTimestamp.IsZero() {
		// The Pod cache may still show the pre-transfer owner. A conflict
		// preserves both the lock and the marker until the cache catches up.
		patch := client.MergeFromWithOptions(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
		if err := cli.Patch(ctx, pod, patch); err == nil {
			return claimengine.UnlockReclaimDonor(ctx, cli, donor)
		} else if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("verify reclaim Pod ownership before releasing donor %s: %w", klog.KObj(donor), err)
		}
		// The Pod disappeared during verification. Retire the donor below
		// so its stale Ready condition cannot put it back in the pool.
	}

	err := cli.Delete(ctx, donor, client.PropagationPolicy(metav1.DeletePropagationOrphan),
		client.Preconditions{UID: &donor.UID, ResourceVersion: &donor.ResourceVersion})
	if client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("failed to orphan-delete reclaim donor %s: %w", klog.KObj(donor), err)
	}
	return err == nil, nil
}

// ReleaseStaleReclaimDonorLock rechecks an active transfer or cleans up a
// donor when its receiver disappeared or moved on to a different adoption.
func ReleaseStaleReclaimDonorLock(ctx context.Context, cli client.Client, recorder record.EventRecorder, donor *agentsv1alpha1.Sandbox) (time.Duration, error) {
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
