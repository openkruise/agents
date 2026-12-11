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
	"strings"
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

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	claimengine "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
)

// reclaimDriftRevision labels the case where the adopted Pod was built from a
// different SandboxSet revision than the resuming sandbox's own
// status.updateRevision. Adoption still succeeds; the difference is reported
// through the SandboxResumeReasonReclaimDrift condition reason so it is never
// silent.
const reclaimDriftRevision = claimengine.ReclaimDriftRevision

// clientPoolReader serves the pool listing a reclaim acquisition needs straight
// from the controller's client. The sandbox controller already owns a manager with
// a Sandbox informer and its field indexes, so building a pkg/cache.Cache here would
// re-register the same indexes and fail to start.
type clientPoolReader struct {
	cli client.Client
}

func (p clientPoolReader) ListPoolSandboxes(ctx context.Context, namespace, pool string) ([]*agentsv1alpha1.Sandbox, error) {
	list := &agentsv1alpha1.SandboxList{}
	if err := p.cli.List(ctx, list,
		client.InNamespace(namespace),
		client.MatchingLabels{agentsv1alpha1.LabelSandboxPool: pool}); err != nil {
		return nil, err
	}
	out := make([]*agentsv1alpha1.Sandbox, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, &list.Items[i])
	}
	return out, nil
}

func (p clientPoolReader) GetClient() client.Client { return p.cli }

// ReclaimControl adopts a warm Pod from a SandboxSet pool for a sandbox that was
// paused with the Reclaim strategy. It is the resume-side counterpart of the pause
// path, which simply deletes the Pod and keeps the Sandbox object.
//
// Adoption breaks the historical assumption that the Pod name equals the Sandbox
// name: the donor Pod keeps its own immutable name and the resuming sandbox records
// it in status.podInfo.name. Everything downstream resolves the Pod through
// agentsv1alpha1.PodNameFor, so the mismatch stays contained.
type ReclaimControl struct {
	client.Client
	recorder  record.EventRecorder
	pool      claimengine.ReclaimPool
	pickCache sync.Map
}

// NewReclaimControl builds the control on top of the controller's own client.
func NewReclaimControl(cli client.Client, recorder record.EventRecorder) *ReclaimControl {
	return &ReclaimControl{Client: cli, recorder: recorder, pool: clientPoolReader{cli: cli}}
}

// IsReclaimNoStock reports whether err means "the pool cannot serve this resume"
// as opposed to a transient failure worth retrying.
func IsReclaimNoStock(err error) bool {
	return errors.Is(err, claimengine.ErrNoReclaimCandidate)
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
	box, newStatus := args.Box, args.NewStatus
	if marker := box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]; marker != "" {
		return r.resumeAdoption(ctx, args, marker)
	}
	strategy := agentsv1alpha1.ReclaimStrategyFor(box)
	if strategy == nil {
		return false, nil
	}
	// A sandbox that still carries PVC templates cannot be resumed onto a donor Pod:
	// pod.spec.volumes is immutable and the volume bindings were created for the
	// original Pod. The SandboxSet webhook rejects this combination, so reaching it
	// means the sandbox was created directly or predates the rule; degrade to a cold
	// start, which re-creates the PVC bindings exactly as the Stop strategy does,
	// instead of adopting a Pod that can never mount them.
	if len(box.Spec.VolumeClaimTemplates) > 0 {
		if !*strategy.CreateOnNoStock {
			r.recorder.Eventf(box, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
				"volumeClaimTemplates prevents pooled Pod adoption")
			setReclaimResumeCondition(newStatus, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
				"volumeClaimTemplates prevents pooled Pod adoption", time.Now())
			return true, nil
		}
		r.recorder.Eventf(box, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimFailed,
			"reclaim cannot adopt a pooled pod while volumeClaimTemplates is set, creating a pod instead")
		return false, nil
	}

	pool := reclaimPoolFor(box, strategy)
	if pool == "" {
		if !*strategy.CreateOnNoStock {
			setReclaimResumeCondition(newStatus, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
				"no pool configured for reclaim", time.Now())
			return true, nil
		}
		r.recorder.Eventf(box, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
			"no pool configured for reclaim")
		return false, nil
	}
	now := time.Now()
	if *strategy.CreateOnNoStock && reclaimWaitRemaining(newStatus, strategy.ReclaimTimeout.Duration, now) <= 0 {
		reason := agentsv1alpha1.SandboxResumeReasonReclaimTimeout
		message := fmt.Sprintf("no usable donor pod within %s, falling back to creating a pod", strategy.ReclaimTimeout.Duration)
		if cond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionResumed)); cond == nil || cond.Reason != reason {
			r.recorder.Event(box, corev1.EventTypeWarning, reason, message)
		}
		setReclaimResumeCondition(newStatus, reason, message, now)
		return false, nil
	}

	result, err := claimengine.PickForReclaim(ctx, claimengine.ReclaimPickOptions{
		Namespace:           box.Namespace,
		Pool:                pool,
		User:                box.Name,
		LockString:          string(box.UID),
		Runtimes:            box.Spec.Runtimes,
		UpdateRevision:      newStatus.UpdateRevision,
		RequireSameRevision: *strategy.RequireSameRevision,
		Prepare: func(ctx context.Context, result *claimengine.ReclaimPickResult) error {
			return r.markAdoptingFrom(ctx, box, result.Donor, result.Pod)
		},
	}, &r.pickCache, r.pool)
	if err != nil {
		if IsReclaimNoStock(err) {
			klog.FromContext(ctx).Info("Reclaim found no usable donor", "sandbox", klog.KObj(box), "pool", pool)
			setReclaimResumeCondition(newStatus, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
				"waiting for a usable donor pod in the pool", now)
			return true, nil
		}
		return false, err
	}

	donor, pod := result.Donor, result.Pod
	if err := r.reparentPod(ctx, box, donor, pod); err != nil {
		return false, err
	}
	r.recordAdoption(box, newStatus, pod)
	return true, nil
}

// reclaimPoolFor resolves the pool the donor must come from: the explicit override
// wins, otherwise the pool label the sandbox was created with.
func reclaimPoolFor(box *agentsv1alpha1.Sandbox, strategy *agentsv1alpha1.ReclaimStrategy) string {
	if strategy.PoolName != nil && *strategy.PoolName != "" {
		return *strategy.PoolName
	}
	return box.Labels[agentsv1alpha1.LabelSandboxPool]
}

// ReclaimResumeRequeueAfter schedules another pool check while a resume is
// waiting for stock. Pool members' watch events enqueue their own Sandboxes.
func ReclaimResumeRequeueAfter(box *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus, now time.Time) time.Duration {
	if status.Phase != agentsv1alpha1.SandboxResuming {
		upgrade := utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionUpgrading))
		if status.Phase != agentsv1alpha1.SandboxUpgrading || upgrade == nil || upgrade.Reason != agentsv1alpha1.SandboxUpgradingReasonResuming {
			return 0
		}
	}
	cond := utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionResumed))
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != agentsv1alpha1.SandboxResumeReasonReclaimNoStock {
		return 0
	}
	strategy := agentsv1alpha1.ReclaimStrategyFor(box)
	if strategy == nil || len(box.Spec.VolumeClaimTemplates) > 0 || reclaimPoolFor(box, strategy) == "" {
		return 0
	}
	const poolCheckInterval = time.Second
	if !*strategy.CreateOnNoStock {
		return poolCheckInterval
	}
	return min(poolCheckInterval, max(time.Millisecond, reclaimWaitRemaining(status, strategy.ReclaimTimeout.Duration, now)))
}

// A change of reason while Resumed is False keeps its original transition time.
func reclaimWaitRemaining(status *agentsv1alpha1.SandboxStatus, timeout time.Duration, now time.Time) time.Duration {
	cond := utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionResumed))
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.LastTransitionTime.IsZero() {
		return timeout
	}
	return cond.LastTransitionTime.Add(timeout).Sub(now)
}

func setReclaimResumeCondition(status *agentsv1alpha1.SandboxStatus, reason, message string, now time.Time) {
	if cond := utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionResumed)); cond != nil && cond.LastTransitionTime.IsZero() {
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

func (r *ReclaimControl) markAdoptingFrom(ctx context.Context, box, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	marker, err := json.Marshal(reclaimAdoption{
		DonorName: donor.Name, DonorUID: donor.UID, PodName: pod.Name, PodUID: pod.UID, Generation: box.Generation,
	})
	if err != nil {
		return fmt.Errorf("encode reclaim adoption marker: %w", err)
	}
	patch := client.MergeFromWithOptions(box.DeepCopy(), client.MergeFromWithOptimisticLock{})
	metav1.SetMetaDataAnnotation(&box.ObjectMeta, agentsv1alpha1.AnnotationReclaimAdoptedFrom, string(marker))
	if err := r.Client.Patch(ctx, box, patch); err != nil {
		return fmt.Errorf("failed to mark reclaim adoption on %s: %w", klog.KObj(box), err)
	}
	return nil
}

// reparentPod is step A2: point the donor Pod's controller reference at the resuming
// sandbox and re-stamp the identity labels every downstream lookup uses.
func (r *ReclaimControl) reparentPod(ctx context.Context, box, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	orig := pod.DeepCopy()
	// The donor's controller reference must go first, otherwise
	// SetControllerReference refuses to install a second one.
	ownerRefs := make([]metav1.OwnerReference, 0, len(pod.OwnerReferences))
	for _, ref := range pod.OwnerReferences {
		if ref.UID == donor.UID {
			continue
		}
		ownerRefs = append(ownerRefs, ref)
	}
	pod.OwnerReferences = ownerRefs
	if err := controllerutil.SetControllerReference(box, pod, r.Client.Scheme()); err != nil {
		return fmt.Errorf("failed to set controller reference on adopted pod %s: %w", klog.KObj(pod), err)
	}
	stampSandboxPodIdentity(pod, box)
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[agentsv1alpha1.AnnotationOwner] = box.Name
	if err := r.Client.Patch(ctx, pod, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("failed to reparent adopted pod %s: %w", klog.KObj(pod), err)
	}
	return nil
}

// recordAdoption publishes the binding and leaves ordinary resume to initialize
// the runtime, remount storage, and run the post-resume hook.
func (r *ReclaimControl) recordAdoption(box *agentsv1alpha1.Sandbox, status *agentsv1alpha1.SandboxStatus, pod *corev1.Pod) {
	status.ReclaimCount++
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
		message = fmt.Sprintf("adopted pod %s from the pool with drift: [%s]", pod.Name, reclaimDriftRevision)
	}
	setReclaimResumeCondition(status, reason, message, time.Now())
	r.recorder.Eventf(box, corev1.EventTypeNormal, reason, "%s", message)
}

func (r *ReclaimControl) resumeAdoption(ctx context.Context, args EnsureFuncArgs, marker string) (bool, error) {
	box := args.Box
	adoption, usable, err := r.decodeAdoptionMarker(ctx, box, marker)
	if err != nil || !usable {
		return false, err
	}

	adoption, donor, pod, err := r.resolveAdoptionTargets(ctx, box, adoption)
	if err != nil {
		return false, err
	}

	deleting := !box.DeletionTimestamp.IsZero()
	if pod != nil && metav1.IsControlledBy(pod, box) {
		// Consult the persisted status. A failed status write leaves both the
		// marker and the locked donor intact and the count can be retried.
		bound := box.Status.PodInfo.Name == pod.Name && box.Status.PodInfo.PodUID == pod.UID
		if !deleting && !bound && pod.DeletionTimestamp.IsZero() {
			r.recordAdoption(box, args.NewStatus, pod)
			return true, nil
		}
		if err := r.finishAdoption(ctx, box, donor); err != nil {
			return false, err
		}
		// If the Pod was found after the reconciler's lookup, let the marker
		// update trigger another pass before considering a new Pod.
		return !deleting && pod.DeletionTimestamp.IsZero() && (args.Pod == nil || args.Pod.UID != pod.UID), nil
	}

	strategy := agentsv1alpha1.ReclaimStrategyFor(box)
	cancel := deleting || strategy == nil || len(box.Spec.VolumeClaimTemplates) != 0 ||
		(adoption.Generation != 0 && adoption.Generation != box.Generation)
	if donor == nil || pod == nil || !metav1.IsControlledBy(pod, donor) ||
		!pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning ||
		cancel || !donor.DeletionTimestamp.IsZero() {
		return false, r.releaseAdoption(ctx, box, donor)
	}
	if *strategy.RequireSameRevision && args.NewStatus.UpdateRevision != "" &&
		pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != args.NewStatus.UpdateRevision {
		return false, r.releaseAdoption(ctx, box, donor)
	}
	locked, err := r.ensureDonorLocked(ctx, box, donor)
	if err != nil || !locked {
		return false, err
	}
	if err := r.reparentPod(ctx, box, donor, pod); err != nil {
		return false, err
	}
	r.recordAdoption(box, args.NewStatus, pod)
	return true, nil
}

// decodeAdoptionMarker parses the receiver's adoption marker. A malformed
// marker carries no recoverable adoption state, and a permanent error would
// wedge the resume forever, so it is discarded with a warning event: the
// resume picks again and the donor-side stale-lock heal cleans up. The bool
// reports whether the marker is usable.
func (r *ReclaimControl) decodeAdoptionMarker(ctx context.Context, box *agentsv1alpha1.Sandbox, marker string) (reclaimAdoption, bool, error) {
	adoption := reclaimAdoption{DonorName: marker}
	if strings.HasPrefix(marker, "{") {
		if err := json.Unmarshal([]byte(marker), &adoption); err != nil || adoption.DonorName == "" ||
			adoption.DonorUID == "" || adoption.PodName == "" || adoption.PodUID == "" {
			r.recorder.Eventf(box, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimFailed,
				"discarding malformed reclaim adoption marker")
			return adoption, false, r.clearAdoptionMarker(ctx, box)
		}
	}
	return adoption, true, nil
}

// resolveAdoptionTargets reads the donor Sandbox and the recorded Pod, fencing
// name reuse with the recorded UIDs. Older markers held only a donor name; the
// Pod is then resolved through a lock this Sandbox holds or through its
// published binding.
func (r *ReclaimControl) resolveAdoptionTargets(ctx context.Context, box *agentsv1alpha1.Sandbox, adoption reclaimAdoption) (reclaimAdoption, *agentsv1alpha1.Sandbox, *corev1.Pod, error) {
	donor := &agentsv1alpha1.Sandbox{}
	donorKey := client.ObjectKey{Namespace: box.Namespace, Name: adoption.DonorName}
	err := r.Client.Get(ctx, donorKey, donor)
	switch {
	case apierrors.IsNotFound(err):
		donor = nil
	case err != nil:
		return adoption, nil, nil, fmt.Errorf("read reclaim donor %s: %w", donorKey, err)
	case adoption.DonorUID != "" && donor.UID != adoption.DonorUID:
		donor = nil
	}
	if adoption.PodName == "" {
		if holdsReclaimLock(donor, box) {
			adoption.DonorUID = donor.UID
			adoption.PodName = agentsv1alpha1.PodNameFor(donor)
			adoption.PodUID = donor.Status.PodInfo.PodUID
		} else {
			adoption.PodName, adoption.PodUID = box.Status.PodInfo.Name, box.Status.PodInfo.PodUID
			donor = nil
		}
	}

	var pod *corev1.Pod
	if adoption.PodName != "" {
		current := &corev1.Pod{}
		podKey := client.ObjectKey{Namespace: box.Namespace, Name: adoption.PodName}
		err := r.Client.Get(ctx, podKey, current)
		if client.IgnoreNotFound(err) != nil {
			return adoption, nil, nil, fmt.Errorf("read reclaim pod %s: %w", podKey, err)
		}
		if err == nil && (adoption.PodUID == "" || current.UID == adoption.PodUID) {
			pod = current
		}
	}
	return adoption, donor, pod, nil
}

// ensureDonorLocked takes the reclaim lock on the donor unless this Sandbox
// already holds it. A donor any other writer has touched since the pick is
// released from the adoption: the marker is cleared and the resume picks
// again, so false is returned without an error.
func (r *ReclaimControl) ensureDonorLocked(ctx context.Context, box *agentsv1alpha1.Sandbox, donor *agentsv1alpha1.Sandbox) (bool, error) {
	if holdsReclaimLock(donor, box) {
		return true, nil
	}
	state, _ := utils.GetSandboxState(donor)
	if donor.Annotations[agentsv1alpha1.AnnotationLock] != "" ||
		donor.Labels[agentsv1alpha1.LabelSandboxIsClaimed] == agentsv1alpha1.True || state != sandboxstate.Available {
		return false, r.clearAdoptionMarker(ctx, box)
	}
	utils.LockSandbox(donor, string(box.UID), box.Name)
	metav1.SetMetaDataAnnotation(&donor.ObjectMeta, agentsv1alpha1.AnnotationReclaimDonorOf, box.Name)
	if err := r.Client.Update(ctx, donor); err != nil {
		return false, fmt.Errorf("lock reclaim donor %s: %w", klog.KObj(donor), err)
	}
	return true, nil
}

func holdsReclaimLock(donor, box *agentsv1alpha1.Sandbox) bool {
	return donor != nil && donor.Annotations[agentsv1alpha1.AnnotationLock] == string(box.UID) &&
		donor.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf] == box.Name
}

func (r *ReclaimControl) finishAdoption(ctx context.Context, box, donor *agentsv1alpha1.Sandbox) error {
	if holdsReclaimLock(donor, box) {
		orphan := metav1.DeletePropagationOrphan
		err := r.Client.Delete(ctx, donor, &client.DeleteOptions{
			PropagationPolicy: &orphan,
			Preconditions:     &metav1.Preconditions{UID: &donor.UID, ResourceVersion: &donor.ResourceVersion},
		})
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("failed to orphan-delete reclaim donor %s: %w", klog.KObj(donor), err)
		}
	}
	return r.clearAdoptionMarker(ctx, box)
}

func (r *ReclaimControl) releaseAdoption(ctx context.Context, box, donor *agentsv1alpha1.Sandbox) error {
	if holdsReclaimLock(donor, box) && donor.DeletionTimestamp.IsZero() {
		delete(donor.Annotations, agentsv1alpha1.AnnotationLock)
		delete(donor.Annotations, agentsv1alpha1.AnnotationOwner)
		delete(donor.Annotations, agentsv1alpha1.AnnotationReclaimDonorOf)
		if err := r.Client.Update(ctx, donor); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("release reclaim donor %s: %w", klog.KObj(donor), err)
		}
	}
	return r.clearAdoptionMarker(ctx, box)
}

func (r *ReclaimControl) clearAdoptionMarker(ctx context.Context, box *agentsv1alpha1.Sandbox) error {
	patch := client.MergeFromWithOptions(box.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(box.Annotations, agentsv1alpha1.AnnotationReclaimAdoptedFrom)
	if err := r.Client.Patch(ctx, box, patch); err != nil {
		return fmt.Errorf("failed to clear reclaim marker on %s: %w", klog.KObj(box), err)
	}
	return nil
}

// ReleaseStaleReclaimDonorLock drops a donor's reclaim lock when the receiver
// that owes the release can no longer perform it: the receiver object is gone
// (for example a force delete bypassed its finalizers), its name was taken over
// by a different Sandbox, or it no longer carries an adoption marker. A
// receiver whose UID matches and marker is present — deleting or not — still
// owns the release through its own resume or terminating path, so the lock is
// left untouched.
func (r *ReclaimControl) ReleaseStaleReclaimDonorLock(ctx context.Context, donor *agentsv1alpha1.Sandbox) error {
	key := client.ObjectKey{Namespace: donor.Namespace, Name: donor.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf]}
	receiver := &agentsv1alpha1.Sandbox{}
	err := r.Client.Get(ctx, key, receiver)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return fmt.Errorf("read reclaim receiver %s: %w", key, err)
	case string(receiver.UID) == donor.Annotations[agentsv1alpha1.AnnotationLock] &&
		receiver.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] != "":
		return nil
	}

	delete(donor.Annotations, agentsv1alpha1.AnnotationLock)
	delete(donor.Annotations, agentsv1alpha1.AnnotationOwner)
	delete(donor.Annotations, agentsv1alpha1.AnnotationReclaimDonorOf)
	if err := r.Client.Update(ctx, donor); err != nil {
		if apierrors.IsNotFound(err) {
			// The receiver's own cleanup deleted the donor while this release
			// was in flight; there is nothing left to unlock or announce.
			return nil
		}
		return fmt.Errorf("release stale reclaim donor %s: %w", klog.KObj(donor), err)
	}
	klog.FromContext(ctx).Info("Released stale reclaim donor lock", "sandbox", klog.KObj(donor), "receiver", key.Name)
	r.recorder.Eventf(donor, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimFailed,
		"released reclaim lock: receiver %s no longer holds the adoption", key.Name)
	return nil
}
