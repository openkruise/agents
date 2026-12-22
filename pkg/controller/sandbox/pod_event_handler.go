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
	"context"
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
)

// SandboxPodEventHandler watches Pods created by the Sandbox controller.
// When CachePodLabelSelector feature gate is enabled, the informer cache is already
// filtered by label selector so all events are guaranteed to be agent-related pods.
// When disabled, annotation-based filtering is applied to skip unrelated pods.
type SandboxPodEventHandler struct {
	cache client.Reader
}

// Pod events can drive a wake independently of Sandbox updates. A cache miss
// or a stale owner must still enqueue the original key at normal priority.
func (e *SandboxPodEventHandler) enqueue(ctx context.Context, pod client.Object, key client.ObjectKey, w workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if ref := utils.GetSandboxControllerOwnerReference(pod); ref != nil && e.cache != nil {
		box := &agentsv1alpha1.Sandbox{}
		if err := e.cache.Get(ctx, key, box, client.UnsafeDisableDeepCopy); err != nil {
			if client.IgnoreNotFound(err) != nil {
				logf.FromContext(ctx).Error(err, "Failed to read cached Sandbox for queue priority", "sandbox", key)
			}
		} else if box.UID == ref.UID {
			enqueueSandbox(w, box)
			return
		}
	}
	w.Add(reconcile.Request{NamespacedName: key})
}

func (e *SandboxPodEventHandler) Create(ctx context.Context, evt event.TypedCreateEvent[client.Object], w workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if !isAgentPod(evt.Object) {
		return
	}
	e.enqueue(ctx, evt.Object, utils.SandboxKeyForPod(evt.Object), w)
}

func (e *SandboxPodEventHandler) Update(ctx context.Context, evt event.TypedUpdateEvent[client.Object], w workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if !isAgentPod(evt.ObjectNew) {
		return
	}
	oldObj := evt.ObjectOld.(*corev1.Pod)
	newObj := evt.ObjectNew.(*corev1.Pod)
	sandboxKey := utils.SandboxKeyForPod(newObj)
	if oldObj.DeletionTimestamp.IsZero() && !newObj.DeletionTimestamp.IsZero() {
		core.ScaleExpectation.ObserveScale(sandboxKey.String(), expectations.Delete, newObj.GetName())
	}
	if isActivePodUpdate(oldObj, newObj) {
		e.enqueue(ctx, newObj, sandboxKey, w)
	}
}

func (e *SandboxPodEventHandler) Delete(ctx context.Context, evt event.TypedDeleteEvent[client.Object], w workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if !isAgentPod(evt.Object) {
		return
	}
	core.ResourceVersionExpectations.Delete(evt.Object)
	sandboxKey := utils.SandboxKeyForPod(evt.Object)
	core.ScaleExpectation.ObserveScale(sandboxKey.String(), expectations.Delete, evt.Object.GetName())
	e.enqueue(ctx, evt.Object, sandboxKey, w)
}

// isAgentPod excludes non-sandbox pods that share the label-filtered Pod cache.
func isAgentPod(obj client.Object) bool {
	if createdBy := obj.GetLabels()[utils.PodLabelCreatedBy]; createdBy != "" {
		return createdBy == utils.CreatedBySandbox
	}
	if utilfeature.DefaultFeatureGate.Enabled(features.CachePodLabelSelectorGate) {
		return true
	}
	return obj.GetAnnotations()[utils.PodAnnotationCreatedBy] != ""
}

func (e *SandboxPodEventHandler) Generic(context.Context, event.TypedGenericEvent[client.Object], workqueue.TypedRateLimitingInterface[reconcile.Request]) {
}

func isActivePodUpdate(oldObj, newObj *corev1.Pod) bool {
	if oldObj.Status.Phase != newObj.Status.Phase || oldObj.Status.PodIP != newObj.Status.PodIP {
		return true
	}
	if !isContainerStatusImageEqual(oldObj.Status.InitContainerStatuses, newObj.Status.InitContainerStatuses) {
		return true
	}
	rCond1 := utils.GetPodCondition(&oldObj.Status, corev1.PodReady)
	rCond2 := utils.GetPodCondition(&newObj.Status, corev1.PodReady)
	if !isPodConditionEqual(rCond1, rCond2) {
		return true
	}
	// PodScheduled drives the shared startup-failure normalizer. Observe both
	// failure and recovery so the Sandbox Ready condition stays current.
	sCond1 := utils.GetPodCondition(&oldObj.Status, corev1.PodScheduled)
	sCond2 := utils.GetPodCondition(&newObj.Status, corev1.PodScheduled)
	if !isPodConditionEqual(sCond1, sCond2) {
		return true
	}
	pCond1 := utils.GetPodCondition(&oldObj.Status, core.PodConditionContainersPaused)
	pCond2 := utils.GetPodCondition(&newObj.Status, core.PodConditionContainersPaused)
	if !isPodConditionEqual(pCond1, pCond2) {
		return true
	}
	cCond1 := utils.GetPodCondition(&oldObj.Status, core.PodConditionContainersResumed)
	cCond2 := utils.GetPodCondition(&newObj.Status, core.PodConditionContainersResumed)
	if !isPodConditionEqual(cCond1, cCond2) {
		return true
	}
	rcCond1 := utils.GetPodCondition(&oldObj.Status, core.PodConditionResetComplete)
	rcCond2 := utils.GetPodCondition(&newObj.Status, core.PodConditionResetComplete)
	if !isPodConditionEqual(rcCond1, rcCond2) {
		return true
	}
	// The final in-place write may only change spec and metadata; hash changes must wake version waiters.
	if oldObj.Labels[agentsv1alpha1.PodLabelTemplateHash] != newObj.Labels[agentsv1alpha1.PodLabelTemplateHash] {
		return true
	}
	// for in-place upgrade scenarios
	if !reflect.DeepEqual(oldObj.Status.ContainerStatuses, newObj.Status.ContainerStatuses) {
		return true
	}
	if !reflect.DeepEqual(oldObj.Status.EphemeralContainerStatuses, newObj.Status.EphemeralContainerStatuses) {
		return true
	}
	// for in-place resource resize scenarios
	// K8s 1.33+ uses PodResizePending/PodResizeInProgress conditions.
	if !isPodConditionEqual(
		utils.GetPodCondition(&oldObj.Status, corev1.PodResizePending),
		utils.GetPodCondition(&newObj.Status, corev1.PodResizePending),
	) {
		return true
	}
	if !isPodConditionEqual(
		utils.GetPodCondition(&oldObj.Status, corev1.PodResizeInProgress),
		utils.GetPodCondition(&newObj.Status, corev1.PodResizeInProgress),
	) {
		return true
	}
	// K8s 1.27-1.32 uses the pod.Status.Resize field (Proposed/InProgress/Infeasible/Deferred).
	if oldObj.Status.Resize != newObj.Status.Resize {
		return true
	}
	// Reconcile when probe results change. Probe conditions are written by the
	// platform's executors — the serverless instance's daemon on virtual-kubelet
	// nodes, kruise-daemon on real ones — not by this controller.
	if hasProbeConditionChanged(&oldObj.Status, &newObj.Status) {
		return true
	}
	return false
}

// hasProbeConditionChanged returns true if any condition with type prefixed
// by agents.kruise.io/ has been added, modified or removed between old and new
// pod status.
func hasProbeConditionChanged(oldStatus, newStatus *corev1.PodStatus) bool {
	prefix := agentsv1alpha1.ProbeConditionPrefix
	oldConds := make(map[string]corev1.PodCondition)
	for _, c := range oldStatus.Conditions {
		if strings.HasPrefix(string(c.Type), prefix) {
			oldConds[string(c.Type)] = c
		}
	}
	var newCount int
	for _, c := range newStatus.Conditions {
		if !strings.HasPrefix(string(c.Type), prefix) {
			continue
		}
		newCount++
		old, exists := oldConds[string(c.Type)]
		if !exists || old.Status != c.Status || old.Reason != c.Reason || old.Message != c.Message {
			return true
		}
	}
	// A removal leaves every surviving condition untouched, so the loop above
	// cannot see it. syncConditions mirrors probe conditions onto the Sandbox and
	// drops the ones that disappeared, which needs a reconcile of its own:
	// otherwise the sandbox keeps deciding on a probe the pod no longer reports
	// until some unrelated event arrives.
	return newCount != len(oldConds)
}

// isPodConditionEqual compares two PodConditions by Status, Reason, and Message fields.
func isPodConditionEqual(a, b *corev1.PodCondition) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Status == b.Status && a.Reason == b.Reason && a.Message == b.Message
}

// isContainerStatusImageEqual checks whether the Image field of each
// init container status is the same between old and new. It matches by
// container name so that ordering differences are tolerated.
func isContainerStatusImageEqual(old, new []corev1.ContainerStatus) bool {
	if len(old) != len(new) {
		return false
	}
	oldImages := make(map[string]string, len(old))
	for _, cs := range old {
		oldImages[cs.Name] = cs.Image
	}
	for _, cs := range new {
		if oldImages[cs.Name] != cs.Image {
			return false
		}
	}
	return true
}
