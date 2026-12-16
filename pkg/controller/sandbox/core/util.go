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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

// HashSandbox calculates the hash value using sandbox.spec.template
func HashSandbox(box *agentsv1alpha1.Sandbox) (string, string) {
	if box.Spec.Template == nil {
		return "", ""
	}

	// hash using sandbox.spec.template
	by, _ := json.Marshal(*box.Spec.Template)
	hash := utils.HashData(by)

	// hash using sandbox.spec.template without image and resources
	tempClone := box.Spec.Template.DeepCopy()
	tempClone.Labels = nil
	tempClone.Annotations = nil
	for i := range tempClone.Spec.Containers {
		container := &tempClone.Spec.Containers[i]
		container.Image = ""
		container.Resources = corev1.ResourceRequirements{}
	}
	for i := range tempClone.Spec.InitContainers {
		container := &tempClone.Spec.InitContainers[i]
		container.Image = ""
		container.Resources = corev1.ResourceRequirements{}
	}
	by, _ = json.Marshal(*tempClone)
	hashImmutablePart := utils.HashData(by)
	return hash, hashImmutablePart
}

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

// ensureStopPaused handles the Stop pause strategy: directly delete the pod.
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
	cond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
	// A Pod no longer owned by this Sandbox must not be deleted: the binding in
	// status may be stale, and the Pod could belong to another Sandbox that
	// reused the name.
	if pod == nil || !podOwnedBySandbox(pod, box) {
		if pod != nil {
			klog.FromContext(ctx).Info("Skipping deletion of pod not owned by this sandbox, pause phase completed",
				"sandbox", klog.KObj(box), "pod", klog.KObj(pod))
		}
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
		klog.FromContext(ctx).Info("Pod deletion completed, pause phase completed", "sandbox", klog.KObj(box))
		return nil
	}
	if pod.DeletionTimestamp.IsZero() {
		key := GetControllerKey(box)
		// Hold further reconciles until the deletion is observed so a resume
		// cannot adopt the terminating pod.
		ScaleExpectation.ExpectScale(key, expectations.Delete, pod.Name)
		// Keep the pause incomplete if deletion fails so a subsequent reconcile can retry.
		err := cli.Delete(ctx, pod,
			client.Preconditions{UID: &pod.UID},
			&client.DeleteOptions{GracePeriodSeconds: ptr.To(int64(5))})
		if err != nil {
			ScaleExpectation.ObserveScale(key, expectations.Delete, pod.Name)
			if !errors.IsNotFound(err) {
				klog.FromContext(ctx).Error(err, "Delete pod failed", "sandbox", klog.KObj(box))
				return err
			}
		}
		klog.FromContext(ctx).Info("Delete pod success", "sandbox", klog.KObj(box))
	}
	if waitForPodDeletion {
		klog.FromContext(ctx).Info("Sandbox wait pod paused", "sandbox", klog.KObj(box))
		return nil
	}
	// The caller's deletion completion requirement is satisfied.
	// Pass a fresh condition rather than mutating cond in place.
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
	cond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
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
	for i := range pod.OwnerReferences {
		ref := &pod.OwnerReferences[i]
		if isSandboxOwnerRef(ref) {
			if ref.UID == box.UID {
				return "", false
			}
			return ref.UID, true
		}
	}
	return "", false
}

func isSandboxOwnerRef(ref *metav1.OwnerReference) bool {
	return ref != nil &&
		ref.Kind == agentsv1alpha1.SandboxControllerKind.Kind &&
		ref.APIVersion == agentsv1alpha1.SchemeGroupVersion.String()
}

// sandboxControllerOwnerRef returns the controller owner reference of pod when
// it points at a Sandbox.
func sandboxControllerOwnerRef(pod *corev1.Pod) *metav1.OwnerReference {
	ref := metav1.GetControllerOf(pod)
	if !isSandboxOwnerRef(ref) {
		return nil
	}
	return ref
}

// podOwnedBySandbox reports whether pod is controlled by box. Status bindings
// can be stale, so deletion and adoption paths must verify ownership before
// acting on a bound Pod.
func podOwnedBySandbox(pod *corev1.Pod, box *agentsv1alpha1.Sandbox) bool {
	if pod == nil || box == nil {
		return false
	}
	ref := sandboxControllerOwnerRef(pod)
	return ref != nil && ref.UID == box.UID && ref.Name == box.Name
}

// foreignSandboxPodOwner returns the owner UID and name of a Sandbox that is not
// box but owns pod. A same-name owner with a different UID is a previous
// generation of box waiting for garbage collection, not a foreign Sandbox.
func foreignSandboxPodOwner(pod *corev1.Pod, box *agentsv1alpha1.Sandbox) (types.UID, string, bool) {
	for i := range pod.OwnerReferences {
		ref := &pod.OwnerReferences[i]
		if !isSandboxOwnerRef(ref) {
			continue
		}
		if ref.UID != box.UID && ref.Name != box.Name {
			return ref.UID, ref.Name, true
		}
	}
	return "", "", false
}

// alternatePodName returns a deterministic Pod name for box that differs from
// box.Name. Deriving it from the Sandbox UID keeps the name stable across
// reconciles so a retry after a status write failure finds the same Pod.
func alternatePodName(box *agentsv1alpha1.Sandbox) string {
	sum := sha256.Sum256([]byte(box.UID))
	suffix := hex.EncodeToString(sum[:8])
	base := box.Name
	if base == "" {
		base = "sandbox"
	}
	maxBase := validation.DNS1123SubdomainMaxLength - len(suffix) - 1
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-.")
	}
	if base == "" {
		base = "sandbox"
	}
	return base + "-" + suffix
}
