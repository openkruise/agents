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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	claimengine "github.com/openkruise/agents/pkg/lifecycle/claim"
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

// AdoptPooledPod acquires a donor Pod and re-parents it to box. It reports
// adopted=false with a nil error when the sandbox should fall back to creating a
// Pod: no pool configured, no usable donor, or reclaimTimeout elapsed. Any other
// failure is returned so the caller retries the reconcile.
//
// The adopt sequence is ordered so a crash at any point leaves a state the next
// reconcile can finish or unwind:
//
//	A1 mark the sandbox with AnnotationReclaimAdoptedFrom,
//	A2 patch the Pod's controller reference and sandbox labels,
//	A3 write status.podInfo.name and drop the marker,
//	A4 delete the donor Sandbox object with the Orphan policy.
//
// A1 before A2 means a crash in between leaves a marker whose donor is still locked
// and still owns its Pod, so the retry simply starts over with a fresh candidate.
// A3 before A4 means a crash in between leaves an orphaned donor object, which the
// retry deletes — the Pod is already parented to the resuming sandbox and must not
// be touched again.
func (r *ReclaimControl) AdoptPooledPod(ctx context.Context, args EnsureFuncArgs) (bool, error) {
	box, newStatus := args.Box, args.NewStatus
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
		r.recorder.Eventf(box, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimFailed,
			"reclaim cannot adopt a pooled pod while volumeClaimTemplates is set, creating a pod instead")
		return false, nil
	}

	// A previous attempt may have crashed mid-adoption. Recover it before looking
	// for a new donor, otherwise a half-adopted Pod would be leaked and its donor
	// would stay locked forever.
	if recovered, err := r.recoverInterruptedAdoption(ctx, box, newStatus); err != nil {
		return false, err
	} else if recovered {
		return true, nil
	}

	pool := reclaimPoolFor(box, strategy)
	if pool == "" {
		r.recorder.Eventf(box, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
			"no pool configured for reclaim")
		return false, nil
	}
	if reclaimTimedOut(newStatus, strategy.ReclaimTimeout.Duration) {
		r.recorder.Eventf(box, corev1.EventTypeWarning, agentsv1alpha1.SandboxResumeReasonReclaimTimeout,
			"no usable donor pod within %s", strategy.ReclaimTimeout.Duration)
		return false, nil
	}

	result, err := claimengine.PickForReclaim(ctx, claimengine.ReclaimPickOptions{
		Namespace:           box.Namespace,
		Pool:                pool,
		User:                box.Name,
		LockString:          string(box.UID),
		Runtimes:            box.Spec.Runtimes,
		UpdateRevision:      box.Status.UpdateRevision,
		RequireSameRevision: *strategy.RequireSameRevision,
	}, &r.pickCache, r.pool)
	if err != nil {
		if IsReclaimNoStock(err) {
			klog.FromContext(ctx).Info("Reclaim found no usable donor", "sandbox", klog.KObj(box), "pool", pool)
			return false, nil
		}
		return false, err
	}

	donor, pod := result.Donor, result.Pod
	if err := r.markAdoptingFrom(ctx, box, donor); err != nil {
		return false, err
	}
	if err := r.reparentPod(ctx, box, donor, pod); err != nil {
		return false, err
	}
	r.recordAdoption(box, newStatus, pod)
	if err := r.releaseDonor(ctx, box, donor); err != nil {
		return false, err
	}

	klog.FromContext(ctx).Info("Reclaim adopted a pooled pod",
		"sandbox", klog.KObj(box), "pod", klog.KObj(pod), "donor", klog.KObj(donor),
		"reclaimCount", newStatus.ReclaimCount)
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

// reclaimTimedOut measures the wait from the Resumed condition's last transition,
// which is seeded when the resume starts. A missing condition, or one already True,
// means there is nothing to time out.
func reclaimTimedOut(newStatus *agentsv1alpha1.SandboxStatus, timeout time.Duration) bool {
	if timeout <= 0 {
		return false
	}
	cond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionResumed))
	if cond == nil || cond.Status == metav1.ConditionTrue || cond.LastTransitionTime.IsZero() {
		return false
	}
	return time.Since(cond.LastTransitionTime.Time) > timeout
}

// markAdoptingFrom is step A1: stamp the donor name on the resuming sandbox so a
// crash after the Pod patch stays recoverable. The name rather than the UID is
// stored because recovery has to look the donor up, and Sandbox objects carry no
// UID label to list by. Identity is still checked before the donor is deleted: the
// donor was locked with this sandbox as its owner, so a name that has been reused
// by a different sandbox fails that check and is left alone.
func (r *ReclaimControl) markAdoptingFrom(ctx context.Context, box, donor *agentsv1alpha1.Sandbox) error {
	if box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] == donor.Name {
		return nil
	}
	patch := client.MergeFrom(box.DeepCopy())
	metav1.SetMetaDataAnnotation(&box.ObjectMeta,
		agentsv1alpha1.AnnotationReclaimAdoptedFrom, donor.Name)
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
	if pod.Labels == nil {
		pod.Labels = map[string]string{}
	}
	pod.Labels[agentsv1alpha1.LabelSandboxUID] = string(box.UID)
	pod.Labels[agentsv1alpha1.LabelSandboxName] = box.Name
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[agentsv1alpha1.AnnotationOwner] = box.Name
	// The Pod no longer belongs to the pool, so the donor-side marker goes with the
	// same write.
	delete(pod.Annotations, agentsv1alpha1.AnnotationReclaimDonorOf)
	if err := r.Client.Patch(ctx, pod, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("failed to reparent adopted pod %s: %w", klog.KObj(pod), err)
	}
	return nil
}

// recordAdoption is step A3: write the Pod identity into the sandbox status and flip
// the Resumed condition. Drift is reported rather than hidden. The caller persists
// newStatus through the ordinary status update at the end of the reconcile.
func (r *ReclaimControl) recordAdoption(
	box *agentsv1alpha1.Sandbox,
	newStatus *agentsv1alpha1.SandboxStatus,
	pod *corev1.Pod,
) []string {
	var drift []string
	if revision := pod.Labels[agentsv1alpha1.PodLabelTemplateHash]; revision != "" &&
		newStatus.UpdateRevision != "" && revision != newStatus.UpdateRevision {
		drift = append(drift, reclaimDriftRevision)
	}

	newStatus.ReclaimCount++
	// Recorded from the Pod rather than derived from the Sandbox name. This is the
	// one place where the two differ, and every consumer resolves the Pod through
	// agentsv1alpha1.PodNameFor.
	newStatus.PodInfo = agentsv1alpha1.PodInfo{
		Name:     pod.Name,
		PodIP:    pod.Status.PodIP,
		NodeName: pod.Spec.NodeName,
		PodUID:   pod.UID,
	}
	if box.Annotations != nil {
		delete(box.Annotations, agentsv1alpha1.AnnotationReclaimAdoptedFrom)
	}

	reason := agentsv1alpha1.SandboxResumeReasonReclaimAdopt
	message := fmt.Sprintf("adopted pod %s from the pool", pod.Name)
	if len(drift) > 0 {
		reason = agentsv1alpha1.SandboxResumeReasonReclaimDrift
		message = fmt.Sprintf("adopted pod %s from the pool with drift: %v", pod.Name, drift)
	}
	utils.SetSandboxCondition(newStatus, metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionResumed),
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	})
	r.recorder.Eventf(box, corev1.EventTypeNormal, reason, "%s", message)
	return drift
}

// releaseDonor is step A4: delete the donor Sandbox object with the Orphan
// propagation policy so the adopted Pod survives, and clear the marker written in
// step A1. Dropping one owned sandbox makes the SandboxSet scale a replacement back
// into the pool, so replenishment needs no extra accounting.
func (r *ReclaimControl) releaseDonor(ctx context.Context, box, donor *agentsv1alpha1.Sandbox) error {
	if err := orphanDelete(ctx, r.Client, donor); err != nil {
		return fmt.Errorf("failed to orphan-delete reclaim donor %s: %w", klog.KObj(donor), err)
	}
	return r.clearAdoptionMarker(ctx, box)
}

// recoverInterruptedAdoption finishes or unwinds an adoption a crash left behind.
// It reports recovered=true when the Pod is already parented to box, in which case
// only the donor object may still need deleting.
func (r *ReclaimControl) recoverInterruptedAdoption(
	ctx context.Context,
	box *agentsv1alpha1.Sandbox,
	newStatus *agentsv1alpha1.SandboxStatus,
) (bool, error) {
	donorName := box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]
	if donorName == "" {
		return false, nil
	}

	// A status that already points at a Pod not named after the sandbox means step
	// A2 succeeded, so only A4 can be missing: finish it and report the adoption.
	if newStatus.PodInfo.Name != "" && newStatus.PodInfo.Name != box.Name {
		pod := &corev1.Pod{}
		key := client.ObjectKey{Namespace: box.Namespace, Name: newStatus.PodInfo.Name}
		if err := r.Client.Get(ctx, key, pod); err == nil {
			if ref := metav1.GetControllerOf(pod); ref != nil && ref.UID == box.UID {
				if err := r.deleteDonorByName(ctx, box, donorName); err != nil {
					return false, err
				}
				return true, nil
			}
		}
	}

	// Otherwise the Pod was never re-parented. Drop the donor object so its lock and
	// its pool slot are released, then start over with a fresh candidate.
	if err := r.deleteDonorByName(ctx, box, donorName); err != nil {
		return false, err
	}
	return false, nil
}

// deleteDonorByName removes the donor Sandbox object and clears the marker. The
// Orphan policy is used unconditionally: for a donor whose Pod is already
// re-parented it is what keeps that Pod alive, and for an unre-parented donor the
// Pod stays owned by the donor object, which is what the pool expects to reclaim.
//
// The donor is only deleted when it still names this sandbox as its owner. The lock
// written during acquisition makes that a reliable identity check, so a name reused
// by an unrelated sandbox is left alone.
func (r *ReclaimControl) deleteDonorByName(ctx context.Context, box *agentsv1alpha1.Sandbox, donorName string) error {
	donor := &agentsv1alpha1.Sandbox{}
	key := client.ObjectKey{Namespace: box.Namespace, Name: donorName}
	err := r.Client.Get(ctx, key, donor)
	switch {
	case client.IgnoreNotFound(err) != nil:
		return fmt.Errorf("failed to read reclaim donor %s: %w", key, err)
	case err == nil && donor.Annotations[agentsv1alpha1.AnnotationOwner] == box.Name:
		if delErr := orphanDelete(ctx, r.Client, donor); delErr != nil {
			return fmt.Errorf("failed to delete reclaim donor %s: %w", key, delErr)
		}
	}
	return r.clearAdoptionMarker(ctx, box)
}

// orphanDelete deletes an object without cascading to its dependents.
func orphanDelete(ctx context.Context, cli client.Client, obj client.Object) error {
	orphan := metav1.DeletePropagationOrphan
	return client.IgnoreNotFound(cli.Delete(ctx, obj, &client.DeleteOptions{PropagationPolicy: &orphan}))
}

// clearAdoptionMarker removes the step-A1 marker from the in-memory object and, when
// the marker was actually persisted, from the cluster as well.
func (r *ReclaimControl) clearAdoptionMarker(ctx context.Context, box *agentsv1alpha1.Sandbox) error {
	if _, ok := box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]; !ok {
		return nil
	}
	patch := client.MergeFrom(box.DeepCopy())
	delete(box.Annotations, agentsv1alpha1.AnnotationReclaimAdoptedFrom)
	if err := r.Client.Patch(ctx, box, patch); err != nil {
		return fmt.Errorf("failed to clear reclaim marker on %s: %w", klog.KObj(box), err)
	}
	return nil
}
