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
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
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
	if agentsv1alpha1.PauseStrategyTypeFor(receiver) != agentsv1alpha1.PauseStrategyReclaim {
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

	opts := reclaimPickOptions(args)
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

func reclaimPickOptions(args EnsureFuncArgs) claimengine.ReclaimPickOptions {
	opts := claimengine.ReclaimPickOptions{
		Receiver:            args.Box,
		TargetRevision:      args.NewStatus.UpdateRevision,
		ProbeUpdatesEnabled: probeFeatureEnabled() && kruiseIntegrationEnabled(),
	}
	// Recreate and CheckpointRestore would need a replacement Pod to apply drift.
	// Other policies can reuse the in-place engine during resume.
	if !RequiresPodReplacementUpgrade(args.Box) {
		_, opts.InPlaceImmutableHash = revision.HashPodTemplate(args.Box.Spec.Template)
	}
	return opts
}

func missingReclaimApprover(receiver *agentsv1alpha1.Sandbox) bool {
	return externalhook.Enabled(receiver.Annotations, receiver.Labels) && !externalhook.HasApprover()
}

func canReclaimFromPool(box *agentsv1alpha1.Sandbox) bool {
	return agentsv1alpha1.PauseStrategyTypeFor(box) == agentsv1alpha1.PauseStrategyReclaim &&
		box.Labels[agentsv1alpha1.LabelSandboxPool] != "" && !utils.SandboxHasPVCVolumes(box)
}

// IsReclaimWake identifies a direct wake from the initial unpause through
// delivery. Background upgrades, pool polling and cold starts share normal priority.
func IsReclaimWake(box *agentsv1alpha1.Sandbox) bool {
	if box.Spec.Paused || !box.DeletionTimestamp.IsZero() || !canReclaimFromPool(box) {
		return false
	}
	status := &box.Status
	resumed := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionResumed))
	switch status.Phase {
	case agentsv1alpha1.SandboxPaused:
		// The first event arrives before calculateStatus enters Resuming.
		paused := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionPaused))
		return paused != nil && paused.Status == metav1.ConditionTrue
	case agentsv1alpha1.SandboxResuming:
		if resumed != nil && resumed.Reason == agentsv1alpha1.SandboxResumeReasonReclaimColdStart {
			return false // The marker can outlive the fallback decision.
		}
		return isReclaimAdoptionCondition(resumed) || box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] != "" ||
			(resumed != nil && resumed.Reason == agentsv1alpha1.SandboxResumeReasonCreatePod)
	case agentsv1alpha1.SandboxRunning:
		if !isReclaimAdoptionCondition(resumed) || resumed.Status != metav1.ConditionTrue || sandboxobservation.Ready(box) {
			return false
		}
		init := sandboxobservation.Condition(status, string(agentsv1alpha1.RuntimeInitialized))
		hook := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionPostResumeHook))
		return (init != nil && init.Reason == agentsv1alpha1.SandboxConditionRuntimeInitReasonPending) ||
			(hook != nil && hook.Reason == agentsv1alpha1.SandboxLifecycleHookReasonPending)
	}
	return false
}

// ReclaimResumeRequeueAfter schedules another pool check while a resume is
// waiting for stock. Pool members' watch events enqueue their own Sandboxes.
func ReclaimResumeRequeueAfter(receiver *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus, now time.Time) time.Duration {
	if status.Phase != agentsv1alpha1.SandboxResuming {
		upgrade := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionUpgrading))
		if status.Phase != agentsv1alpha1.SandboxUpgrading || upgrade == nil || upgrade.Reason != agentsv1alpha1.SandboxUpgradingReasonResuming {
			return 0
		}
	}
	cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionResumed))
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != agentsv1alpha1.SandboxResumeReasonReclaimNoStock {
		return 0
	}
	if !canReclaimFromPool(receiver) {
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
	patch := client.MergeFromWithOptions(receiver.DeepCopy(), client.MergeFromWithOptimisticLock{})
	metav1.SetMetaDataAnnotation(&receiver.ObjectMeta, agentsv1alpha1.AnnotationReclaimAdoptedFrom, string(marker))
	if err := r.Client.Patch(ctx, receiver, patch); err != nil {
		return fmt.Errorf("failed to mark reclaim adoption on %s: %w", klog.KObj(receiver), err)
	}
	return nil
}

// adoptDonorPod transfers a locked donor's Pod and records the new binding
// only after the ownership change succeeds.
func (r *ReclaimControl) adoptDonorPod(ctx context.Context, args EnsureFuncArgs, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) (bool, error) {
	receiver := args.Box
	orig := pod.DeepCopy()
	// The donor's controller reference must go first, otherwise
	// SetControllerReference refuses to install a second one.
	pod.OwnerReferences = slices.DeleteFunc(pod.OwnerReferences, func(ref metav1.OwnerReference) bool {
		return ref.UID == donor.UID
	})
	if err := controllerutil.SetControllerReference(receiver, pod, r.Client.Scheme()); err != nil {
		return false, fmt.Errorf("failed to set controller reference on adopted pod %s: %w", klog.KObj(pod), err)
	}
	stampSandboxPodIdentity(pod, receiver)
	// Claim stores the user identity in the template label, independently of the Sandbox name.
	if owner, ok := claimengine.GetPodLabels(receiver)[agentsv1alpha1.AnnotationOwner]; ok {
		pod.Labels[agentsv1alpha1.AnnotationOwner] = owner
	} else {
		delete(pod.Labels, agentsv1alpha1.AnnotationOwner)
	}
	metav1.SetMetaDataAnnotation(&pod.ObjectMeta, agentsv1alpha1.AnnotationOwner, receiver.Name)
	if err := r.Client.Patch(ctx, pod, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		return false, fmt.Errorf("failed to reparent adopted pod %s: %w", klog.KObj(pod), err)
	}
	r.recordAdoption(receiver, args.NewStatus, pod)
	return true, nil
}

// recordAdoption publishes the binding and leaves ordinary resume to initialize
// the runtime, remount storage, and run the post-resume hook.
func (r *ReclaimControl) recordAdoption(receiver *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus, pod *corev1.Pod) {
	status.PodInfo = agentsv1alpha1.PodInfo{
		Name:     pod.Name,
		PodIP:    pod.Status.PodIP,
		NodeName: pod.Spec.NodeName,
		PodUID:   pod.UID,
	}
	reason := agentsv1alpha1.SandboxResumeReasonReclaimAdopt
	message := fmt.Sprintf("adopted pod %s from the pool", pod.Name)
	if revision := pod.Labels[agentsv1alpha1.PodLabelTemplateHash]; revision != "" &&
		status.UpdateRevision != "" && revision != status.UpdateRevision {
		reason = agentsv1alpha1.SandboxResumeReasonReclaimDrift
		message = fmt.Sprintf("adopted pod %s from the pool with drift: [revision]", pod.Name)
	}
	setReclaimResumeCondition(status, reason, message, time.Now())
	r.recorder.Eventf(receiver, corev1.EventTypeNormal, reason, "%s", message)
}

// A replacement policy may have been selected after the Pod was bound.
func reclaimTargetMatches(args EnsureFuncArgs) bool {
	receiver, pod := args.Box, args.Pod
	if pod == nil || pod.UID != receiver.Status.PodInfo.PodUID {
		return false
	}
	return !RequiresPodReplacementUpgrade(receiver) || pod.Labels[agentsv1alpha1.PodLabelTemplateHash] == args.NewStatus.UpdateRevision
}

// Reconcile the bound Pod before initialization or PostResume can run on the
// old image. A matching hash can still have an in-flight update to observe.
func (r *commonControl) prepareAdoptedPod(ctx context.Context, args EnsureFuncArgs) (bool, error) {
	pod, receiver, status := args.Pod, args.Box, args.NewStatus
	step, err := handleInPlaceUpdateCommon(ctx, r.inplaceUpdateControl, r.recorder, pod, receiver, status.UpdateRevision)
	if step != inplaceUpdateStepFailed {
		return step == inplaceUpdateStepSucceeded && podIsReady(pod), err
	}

	if !reclaimNeedsColdStart(err) {
		return false, err
	}
	message := err.Error()
	var apiStatus apierrors.APIStatus
	if errors.As(err, &apiStatus) {
		message = inplaceWriteErrorMessage(err)
	}
	r.reclaimControl.fallbackToColdStart(args, utils.TruncateConditionMessage(message))
	return false, nil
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

// Admission can report an infeasible resize as Forbidden. Preserve ordinary
// permission errors and malformed configuration for the caller to diagnose.
func reclaimNeedsColdStart(err error) bool {
	var infeasible *inplaceupdate.ResizeInfeasibleError
	if errors.As(err, &infeasible) || errors.Is(err, errImmutableTemplateMismatch) {
		return true
	}
	if inplaceupdate.ClassifyError(err) == inplaceupdate.InplaceUpdateUnsupportedResize {
		return !apierrors.IsForbidden(err) && !apierrors.IsUnauthorized(err)
	}
	// Local incompatibilities and kubelet resize rejections have no underlying API error.
	var rejected *inplaceupdate.Error
	return errors.As(err, &rejected) && rejected.Class == inplaceupdate.InplaceUpdateRejected && rejected.Cause == nil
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

	// Use the phase because upgrades can resume a Pod while spec.paused is true.
	stopping := !receiver.DeletionTimestamp.IsZero() || args.NewStatus.Phase == agentsv1alpha1.SandboxPaused
	changed := adoption.Generation != 0 && adoption.Generation != receiver.Generation
	if utils.IsPodOwnedBySandbox(pod, receiver) {
		// A failed status write leaves the marker and donor intact. Publish
		// the binding before removing the donor, unless the Pod must be removed.
		bound := receiver.Status.PodInfo.Name == pod.Name && receiver.Status.PodInfo.PodUID == pod.UID
		if !stopping && !bound && pod.DeletionTimestamp.IsZero() {
			r.recordAdoption(receiver, args.NewStatus, pod)
			if changed {
				r.fallbackToColdStart(args, "receiver changed before the adopted Pod binding was saved")
			}
			return true, nil
		}
		if err := r.finishAdoption(ctx, donor, receiver, pod); err != nil {
			return false, err
		}
		if stopping {
			// The marker may be the only record of the transferred Pod until it is gone.
			return true, r.removeAdoptedPod(ctx, receiver, pod)
		}
		if err := r.clearAdoptionMarker(ctx, receiver); err != nil {
			return false, err
		}
		// If the Pod was found after the reconciler's lookup, let the marker
		// update trigger another pass before considering a new Pod.
		return pod.DeletionTimestamp.IsZero() && (args.Pod == nil || args.Pod.UID != pod.UID), nil
	}

	cancel := stopping || changed || donor == nil || agentsv1alpha1.PauseStrategyTypeFor(receiver) != agentsv1alpha1.PauseStrategyReclaim ||
		utils.SandboxHasPVCVolumes(receiver) || missingReclaimApprover(receiver)
	if !cancel {
		opts := reclaimPickOptions(args)
		reason, err := opts.CheckDonor(ctx, r.Client, donor)
		if err != nil {
			return false, err
		}
		cancel = reason != "" || opts.PodRejection(donor, pod) != ""
	}
	if cancel {
		if err := r.finishAdoption(ctx, donor, receiver, pod); err != nil {
			return false, err
		}
		return false, r.clearAdoptionMarker(ctx, receiver)
	}
	locked, err := r.ensureDonorLocked(ctx, donor, receiver)
	if err != nil || !locked {
		return false, err
	}
	return r.adoptDonorPod(ctx, args, donor, pod)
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

// ensureDonorLocked takes the reclaim lock on the donor unless this Sandbox
// already holds it. A donor any other writer has touched since the pick is
// released from the adoption: the marker is cleared and the resume picks
// again, so false is returned without an error.
func (r *ReclaimControl) ensureDonorLocked(ctx context.Context, donor, receiver *agentsv1alpha1.Sandbox) (bool, error) {
	if holdsReclaimLock(donor, receiver) {
		return true, nil
	}
	if donor.Annotations[agentsv1alpha1.AnnotationLock] != "" {
		return false, r.clearAdoptionMarker(ctx, receiver)
	}
	err := claimengine.LockReclaimDonor(ctx, r.Client, donor, string(receiver.UID), receiver.Name)
	return err == nil, err
}

func holdsReclaimLock(donor, receiver *agentsv1alpha1.Sandbox) bool {
	return donor != nil && donor.Annotations[agentsv1alpha1.AnnotationLock] == string(receiver.UID) &&
		donor.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf] == receiver.Name
}

func (r *ReclaimControl) finishAdoption(ctx context.Context, donor, receiver *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	if !holdsReclaimLock(donor, receiver) || !donor.DeletionTimestamp.IsZero() {
		return nil
	}
	_, err := releaseReclaimDonor(ctx, r.Client, donor, pod)
	return err
}

func (r *ReclaimControl) clearAdoptionMarker(ctx context.Context, receiver *agentsv1alpha1.Sandbox) error {
	patch := client.MergeFromWithOptions(receiver.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(receiver.Annotations, agentsv1alpha1.AnnotationReclaimAdoptedFrom)
	if err := r.Client.Patch(ctx, receiver, patch); err != nil {
		return fmt.Errorf("failed to clear reclaim marker on %s: %w", klog.KObj(receiver), err)
	}
	return nil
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
