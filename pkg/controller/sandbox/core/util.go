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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
)

// GeneratePVCName generates a persistent volume claim name from template name and sandbox name
func GeneratePVCName(templateName, sandboxName string) (string, error) {
	if templateName == "" || sandboxName == "" {
		return "", fmt.Errorf("template name and sandbox name cannot be empty")
	}

	name := fmt.Sprintf("%s-%s", templateName, sandboxName)

	return name, nil
}

func GetControllerKey(obj client.Object) string {
	return types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}.String()
}

// minPauseGracePeriodSeconds is the grace period of a pause when the Sandbox
// does not set one, and the minimum when it does. A Sandbox with a lower value,
// such as the 1 second in the examples, gets the minimum. This also keeps a
// value of 0 from removing the Pod object while its containers may still run.
const minPauseGracePeriodSeconds int64 = 5

// pauseGracePeriodSeconds returns the grace period for deleting the Pod of a
// pausing Sandbox. It is the terminationGracePeriodSeconds of the Pod template
// in the Sandbox spec, but at least minPauseGracePeriodSeconds.
//
// The value comes from the Sandbox spec and not from the Pod, because the API
// server sets the field to 30 on every Pod that leaves it unset. Only the
// Sandbox spec shows whether the user set it.
func pauseGracePeriodSeconds(box *agentsv1alpha1.Sandbox) int64 {
	if box.Spec.Template == nil {
		return minPauseGracePeriodSeconds
	}
	seconds := ptr.Deref(box.Spec.Template.Spec.TerminationGracePeriodSeconds, minPauseGracePeriodSeconds)
	// A legacy Sandbox can carry the 30 that a webhook stored for an unset field.
	// See the gate for why an explicit 30 is ignored as well.
	if seconds == corev1.DefaultTerminationGracePeriodSeconds &&
		utilfeature.DefaultFeatureGate.Enabled(features.SandboxPauseLegacyGracePeriodGate) {
		return minPauseGracePeriodSeconds
	}
	return max(seconds, minPauseGracePeriodSeconds)
}

// ensureStopPaused handles the Stop pause strategy: directly delete the pod.
// The deletion uses the grace period from pauseGracePeriodSeconds.
// waitForPodDeletion controls whether to wait until the Pod object is gone;
// otherwise, a successful deletion request completes the pause.
// successReason is recorded in the Paused condition when the pause completes.
func ensureStopPaused(
	ctx context.Context,
	cli client.Client,
	args EnsureFuncArgs,
	successReason string,
	waitForPodDeletion bool,
) error {
	pod, box, newStatus := args.Pod, args.Box, args.NewStatus
	cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
	if pod != nil {
		if pod.DeletionTimestamp.IsZero() {
			key := GetControllerKey(box)
			// Hold further reconciles until the deletion is observed so a resume
			// cannot adopt the terminating pod.
			ScaleExpectation.ExpectScale(key, expectations.Delete, pod.Name)
			gracePeriodSeconds := pauseGracePeriodSeconds(box)
			// Keep the pause incomplete if deletion fails so a subsequent reconcile can retry.
			err := cli.Delete(ctx, pod,
				client.Preconditions{UID: &pod.UID},
				&client.DeleteOptions{GracePeriodSeconds: ptr.To(gracePeriodSeconds)})
			if err != nil {
				ScaleExpectation.ObserveScale(key, expectations.Delete, pod.Name)
				if !errors.IsNotFound(err) {
					klog.FromContext(ctx).Error(err, "Delete pod failed", "sandbox", klog.KObj(box))
					return err
				}
			}
			klog.FromContext(ctx).Info("Delete pod success", "sandbox", klog.KObj(box), "gracePeriodSeconds", gracePeriodSeconds)
		}
		if waitForPodDeletion {
			klog.FromContext(ctx).Info("Sandbox wait pod paused", "sandbox", klog.KObj(box))
			return nil
		}
	}
	// The Pod is gone or the caller's deletion completion requirement is satisfied.
	// Pass a fresh condition rather than mutating cond in place. cond points
	// into newStatus.Conditions, so mutating it made the SetSandboxCondition
	// call below a guaranteed no-op (its currentCond is the same, already
	// mutated element) and the LastTransitionTime write happened through the
	// raw pointer — refreshing it every reconcile, defeating the DeepEqual
	// short-circuit in updateSandboxStatus and driving a status-write hot loop
	// while the sandbox stays Paused. Letting SetSandboxCondition own the
	// update means LastTransitionTime advances only on a real Status transition.
	utils.SetSandboxCondition(newStatus, metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionPaused),
		Status:             metav1.ConditionTrue,
		Reason:             successReason,
		Message:            cond.Message,
		LastTransitionTime: metav1.Now(),
	})
	klog.FromContext(ctx).Info("Pod deletion requirement satisfied, pause phase completed", "sandbox", klog.KObj(box))
	return nil
}

// ensureCheckpointPaused handles the Checkpoint pause strategy:
// create/validate a checkpoint first, then delete the pod.
// checkpointControl manages the Checkpoint CR lifecycle.
// Once the checkpoint succeeds, the function delegates to ensureStopPaused
// for the actual pod deletion.
func ensureCheckpointPaused(
	ctx context.Context,
	cli client.Client,
	checkpointControl *CheckpointControl,
	args EnsureFuncArgs,
) error {
	pod, box, newStatus := args.Pod, args.Box, args.NewStatus
	cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
	// Ensure checkpoint is completed before proceeding to pod deletion.
	// The scope is derived from sandbox.spec.persistentContents: requested
	// dump contents (filesystem/memory) are passed through and podInfo is
	// used when no dump content is requested, with image validation.
	scope := CheckpointScope{
		PersistentContents: checkpointContentsForPause(box),
		ValidateImages:     true,
	}
	if rejected := checkpointControl.AssumePodCheckpointed(ctx, pod, box, newStatus, cond, scope); rejected {
		return nil
	}
	// Delete the Pod after the checkpoint succeeds without waiting for the Pod object to disappear.
	return ensureStopPaused(ctx, cli, args, agentsv1alpha1.SandboxPausedReasonSnapshotPauseSucceed, false)
}

// markResumeSucceeded marks the resume as succeeded: it unconditionally sets
// Resumed=True (instead of flipping an existing False) so the upgrade Resuming
// stage works even when Resumed was not pre-seeded, resets RuntimeInitialized
// to Pending so every resume cycle triggers fresh runtime re-initialization
// and CSI re-mount, and seeds the PostResumeHook marker for the new cycle:
// Pending when a postResume hook is configured, absent otherwise. The marker
// is the hand-off signal EnsureSandboxUpdated reacts to.
func markResumeSucceeded(box *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus) {
	utils.SetSandboxCondition(newStatus, metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionResumed),
		Status:             metav1.ConditionTrue,
		Reason:             agentsv1alpha1.SandboxResumeReasonResumePod,
		LastTransitionTime: metav1.Now(),
	})
	utils.SetSandboxCondition(newStatus, metav1.Condition{
		Type:               string(agentsv1alpha1.RuntimeInitialized),
		Status:             metav1.ConditionFalse,
		Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
		Message:            "Waiting for pod ready before initialization",
		LastTransitionTime: metav1.Now(),
	})
	utils.RemoveSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionPostResumeHook))
	// No symmetric clear of the PrePauseHook marker: a resume can only begin
	// once the pause has completed (Paused=True), which requires the PrePause
	// hook to have reached a terminal result; that terminal condition is
	// retained as the record of the completed pause. The reverse case in
	// BeginPrePause clears an unfinished PostResume because a new pause can
	// supersede it.
	if box.Spec.Lifecycle != nil && box.Spec.Lifecycle.PostResume != nil {
		utils.SetSandboxCondition(newStatus, newLifecycleHookCondition(agentsv1alpha1.SandboxConditionPostResumeHook,
			agentsv1alpha1.SandboxLifecycleHookReasonPending, metav1.ConditionFalse, box.Generation,
			"waiting to execute lifecycle hook"))
	}
}

// StaleSandboxPodOwner returns the UID of the Sandbox owner reference on pod
// when it does not match the current sandbox, i.e. the pod is a leftover from
// a previous sandbox generation with the same name (see issue #756) or has been
// adopted by another Sandbox.
// Returns "", false when the pod is owned by the current sandbox or carries
// no Sandbox owner reference.
func StaleSandboxPodOwner(pod *corev1.Pod, box *agentsv1alpha1.Sandbox) (types.UID, bool) {
	ref := utils.GetSandboxOwnerReference(pod)
	if ref == nil || ref.UID == box.UID {
		return "", false
	}
	return ref.UID, true
}
