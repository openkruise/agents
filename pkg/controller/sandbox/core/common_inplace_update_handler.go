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
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
)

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

// HandleInPlaceUpdateCommon handles the common inplace update logic.
//
// Return values:
//   - done: true when the inplace update flow has finished (completed, failed
//     terminally, or was a no-op) and the caller may continue with the regular
//     status sync. false means the update is still in progress and the caller
//     must early-return so transient conditions (Ready=False/InplaceUpdate)
//     are not overwritten by syncStatusFromPod.
//
// Tracing: no explicit write marking here. Pod mutations via control.Update go
// through the write-tracking client, which marks the Reconcile automatically;
// condition changes on newStatus are persisted by updateSandboxStatus, whose
// status patch is tracked the same way.
func handleInPlaceUpdateCommon(
	ctx context.Context,
	handler InPlaceUpdateHandler,
	pod *corev1.Pod,
	box *agentsv1alpha1.Sandbox,
	newStatus *agentsv1alpha1.SandboxStatus,
) (done bool, err error) {
	_, hashImmutablePart := HashSandbox(box)
	// old Pod do not include Labels[pod-template-hash] and do not support inplace update.
	// Check if inplace update is supported
	if pod.Labels[agentsv1alpha1.PodLabelTemplateHash] == "" {
		return true, nil
		// todo, update inplaceupdate condition
	} else if box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] != "" &&
		box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] != hashImmutablePart {
		klog.FromContext(ctx).Info("sandbox hash-immutable-part changed, and does not permit in-place upgrades", "sandbox", klog.KObj(box),
			"old hash", box.Annotations[agentsv1alpha1.SandboxHashImmutablePart],
			"new hash", hashImmutablePart)
		handler.GetRecorder().Eventf(box, corev1.EventTypeWarning, "InplaceUpdateForbidden",
			"InplaceUpdate only support image, resources, metadata")
		return true, nil
	}

	// Check if revision is consistent
	if pod.Labels[agentsv1alpha1.PodLabelTemplateHash] == newStatus.UpdateRevision {
		// If the InplaceUpdate condition is already in a terminal state
		// (Succeeded, or a failure such as resize subresource not available,
		// infeasible, deferred), skip re-evaluation. When the resize subresource
		// call fails, the pod spec is never updated, so spec==status (both old
		// values) would cause isPodResourceResizeCompleted to falsely report
		// completion.
		if isInplaceUpdateTerminal(newStatus) {
			return true, nil
		}

		completed, terminalErr := inplaceupdate.IsInplaceUpdateCompleted(ctx, pod)
		if !completed {
			if terminalErr != nil {
				msg := fmt.Sprintf("in-place resource resize failed: %v", terminalErr)
				klog.FromContext(ctx).Info(msg, "sandbox", klog.KObj(box))
				handler.GetRecorder().Eventf(box, corev1.EventTypeWarning, "InplaceUpdateFailed", "%s", msg)
				utils.SetSandboxCondition(newStatus, metav1.Condition{
					Type:               string(agentsv1alpha1.SandboxConditionInplaceUpdate),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxInplaceUpdateReasonFailed,
					Message:            msg,
					LastTransitionTime: metav1.Now(),
				})
				return true, nil
			}
			return false, nil
		}
		cond := metav1.Condition{
			Type:               string(agentsv1alpha1.SandboxConditionInplaceUpdate),
			Status:             metav1.ConditionTrue,
			Reason:             agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded,
			LastTransitionTime: metav1.Now(),
			Message:            "",
		}
		utils.SetSandboxCondition(newStatus, cond)
		return true, nil
	}

	// Check if there's already an ongoing update
	state, err := inplaceupdate.GetPodInPlaceUpdateState(pod)
	if err != nil {
		return false, err
		// state!=nil indicates that an in-place upgrade has already been performed previously.
	} else if state != nil {
		// currently, multiple in-place updates are not supported.
		klog.FromContext(ctx).Info("currently, multiple in-place updates are not supported", "sandbox", klog.KObj(box))
		handler.GetRecorder().Eventf(box, corev1.EventTypeWarning, "InplaceUpdateForbidden",
			"currently, multiple in-place updates are not supported")
		completed, terminalErr := inplaceupdate.IsInplaceUpdateCompleted(ctx, pod)
		if !completed {
			if terminalErr != nil {
				klog.FromContext(ctx).Info("previous in-place resize is infeasible, skipping", "sandbox", klog.KObj(box), "error", terminalErr)
			}
			return false, nil
		}
		// A completed in-place update must not suppress later metadata changes.
		if !isMetadataOnlyChange(pod, box) {
			return true, nil
		}
		metadataChanged := false
		for key, value := range box.Spec.Template.Labels {
			current, exists := pod.Labels[key]
			if !agentsv1alpha1.IsPodIdentityLabel(key) && (!exists || current != value) {
				metadataChanged = true
				break
			}
		}
		for key, value := range box.Spec.Template.Annotations {
			if current, exists := pod.Annotations[key]; !exists || current != value {
				metadataChanged = true
				break
			}
		}
		if !metadataChanged {
			return true, nil
		}
	}

	// Memory downscale is rejected at the claim write path (SetResources) and
	// at claim admission; here we only surface an advisory event. A hard
	// failure would misclassify pods whose memory was raised by the
	// environment (LimitRange minimums, admission webhooks, VPA actuation) as
	// downscales and permanently block unrelated image/metadata rollouts.
	if downscaleErr := inplaceupdate.CheckMemoryDownscale(box, pod); downscaleErr != nil {
		klog.FromContext(ctx).Info("skipping memory downscale", "sandbox", klog.KObj(box), "reason", downscaleErr.Error())
		handler.GetRecorder().Eventf(box, corev1.EventTypeWarning, "MemoryDownscaleSkipped", "%s", downscaleErr.Error())
	}

	// If only metadata (labels/annotations) changed, directly patch the pod metadata
	// without going through the in-place update flow. This avoids unnecessarily
	// setting the InplaceUpdate condition and Ready=False, which would block
	// sandbox readiness for metadata-only changes.
	if isMetadataOnlyChange(pod, box) {
		klog.FromContext(ctx).Info("metadata-only change detected, patching pod metadata directly", "sandbox", klog.KObj(box))
		opts := inplaceupdate.InPlaceUpdateOptions{
			Pod:      pod,
			Box:      box,
			Revision: newStatus.UpdateRevision,
		}
		control := handler.GetInPlaceUpdateControl()
		// PatchPod traces this pod mutation; retention is handled by the
		// write-tracking client underneath.
		patchCtx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerPatchPod)
		_, updateErr := control.Update(patchCtx, opts)
		tracing.EndSpan(patchCtx, span, updateErr)
		if updateErr != nil {
			msg := updateErr.Error()
			handler.GetRecorder().Eventf(box, corev1.EventTypeWarning, "InplaceUpdateFailed", "%s", msg)
			return false, updateErr
		}
		return true, nil
	}

	// Pre-check: reject resize if it would change the pod's QoS class
	origQoS, newQoS, qosChanged := inplaceupdate.CheckResizeQoSChange(box, pod)
	if qosChanged {
		msg := fmt.Sprintf("resource resize would change QoS class from %s to %s, resize rejected", origQoS, newQoS)
		klog.FromContext(ctx).Info(msg, "sandbox", klog.KObj(box))
		handler.GetRecorder().Eventf(box, corev1.EventTypeWarning, "InplaceUpdateFailed", "%s", msg)
		cond := metav1.Condition{
			Type:               string(agentsv1alpha1.SandboxConditionInplaceUpdate),
			Status:             metav1.ConditionFalse,
			Reason:             agentsv1alpha1.SandboxInplaceUpdateReasonFailed,
			Message:            msg,
			LastTransitionTime: metav1.Now(),
		}
		utils.SetSandboxCondition(newStatus, cond)
		return true, nil
	}

	// Start inplace update sandbox
	cond := metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionInplaceUpdate),
		Status:             metav1.ConditionFalse,
		Reason:             agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdating,
		LastTransitionTime: metav1.Now(),
	}
	utils.SetSandboxCondition(newStatus, cond)
	readyCond := metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionReady),
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             agentsv1alpha1.SandboxReadyReasonInplaceUpdating,
		Message:            "inplace update is incompleted",
	}
	utils.SetSandboxCondition(newStatus, readyCond)

	opts := inplaceupdate.InPlaceUpdateOptions{
		Pod:      pod,
		Box:      box,
		Revision: newStatus.UpdateRevision,
	}
	control := handler.GetInPlaceUpdateControl()
	// PatchPod traces this pod mutation (resize + metadata/image patch);
	// retention is handled by the write-tracking client underneath.
	patchCtx, span := tracing.StartControllerSpan(ctx, tracing.SpanControllerPatchPod)
	changed, err := control.Update(patchCtx, opts)
	tracing.EndSpan(patchCtx, span, err)
	if err != nil {
		msg := err.Error()
		handler.GetRecorder().Eventf(box, corev1.EventTypeWarning, "InplaceUpdateFailed", "%s", msg)
		reason := agentsv1alpha1.SandboxInplaceUpdateReasonFailed
		var resizeErr *inplaceupdate.ResizeNotSupportedError
		if errors.As(err, &resizeErr) {
			reason = agentsv1alpha1.SandboxInplaceUpdateReasonUnsupportedResize
		}
		utils.SetSandboxCondition(newStatus, metav1.Condition{
			Type:   string(agentsv1alpha1.SandboxConditionInplaceUpdate),
			Status: metav1.ConditionFalse,
			Reason: reason,
			// We need truncate msg here, K8s API errors can embed full PodSpec diffs that are too verbose for conditions.
			Message:            utils.TruncateConditionMessage(msg),
			LastTransitionTime: metav1.Now(),
		})
		// ResizeNotSupportedError is returned when both the pods/resize subresource
		// (K8s 1.33+) and the direct spec patch fallback (K8s 1.27-1.32) fail,
		// which typically means InPlacePodVerticalScaling is not enabled, so we
		// need treat this as terminal.
		// ResizeInfeasibleError is returned when the API server synchronously
		// rejected the resize as infeasible (K8s >= 1.36 PodResizeValidator
		// admission); retrying the same rejected request can never succeed.
		// control.Update blocks the image/metadata patch on this error, so the
		// pod keeps its consistent old spec; this is terminal as well.
		var infeasibleErr *inplaceupdate.ResizeInfeasibleError
		if errors.As(err, &resizeErr) || errors.As(err, &infeasibleErr) {
			return true, nil
		}
		return false, err
	} else if !changed {
		return true, nil
	}

	// The pod was patched and the in-place update is now in progress: done=false
	// so the caller early-returns without overwriting transient conditions. The
	// PatchPod span above already marked the Reconcile as a write.
	return false, nil
}

// isMetadataOnlyChange returns true if the only difference between the pod and
// the sandbox template is metadata (labels/annotations), with no image or
// resource changes. When this is the case, the controller can directly patch
// the pod metadata without going through the full in-place update flow.
//
// Resource comparison is subset-based: only the resources declared in the
// sandbox template are checked against the pod. Extra resources injected into
// the pod (e.g., by LimitRanger or other admission webhooks) are ignored so
// that metadata-only changes are not mistakenly treated as in-place updates.
func isMetadataOnlyChange(pod *corev1.Pod, box *agentsv1alpha1.Sandbox) bool {
	if box.Spec.Template == nil {
		return false
	}
	originContainers := make(map[string]corev1.Container, len(box.Spec.Template.Spec.Containers))
	for i := range box.Spec.Template.Spec.Containers {
		obj := box.Spec.Template.Spec.Containers[i]
		originContainers[obj.Name] = obj
	}
	for i := range pod.Spec.Containers {
		container := pod.Spec.Containers[i]
		origin, ok := originContainers[container.Name]
		if !ok {
			continue
		}
		if origin.Image != container.Image {
			return false
		}
		if !inplaceupdate.IsResourceSatisfied(origin.Resources, container.Resources) {
			return false
		}
	}
	return true
}

// isInplaceUpdateTerminal returns true if the InplaceUpdate condition has already
// reached a terminal state that should not be re-evaluated.
func isInplaceUpdateTerminal(newStatus *agentsv1alpha1.SandboxStatus) bool {
	cond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
	if cond == nil {
		return false
	}
	switch cond.Reason {
	case agentsv1alpha1.SandboxInplaceUpdateReasonFailed,
		agentsv1alpha1.SandboxInplaceUpdateReasonUnsupportedResize,
		agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded:
		return true
	}
	return false
}
