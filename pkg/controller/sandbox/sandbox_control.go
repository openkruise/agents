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
	"cmp"
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

func (r *SandboxReconciler) getControl(_ *corev1.Pod) core.SandboxControl {
	return r.controls[core.CommonControlName]
}

// resolveSandboxPod returns the cache observation and any wait for ownership.
// Only a Pod eligible for lifecycle operations is assigned to args.Pod.
func (r *SandboxReconciler) resolveSandboxPod(ctx context.Context, args *core.EnsureFuncArgs) (*corev1.Pod, *ctrl.Result, error) {
	box := args.Box
	// A replacement can exist before its binding is durable. Only look for
	// it when the recorded name fails to locate our Pod.
	name := agentsv1alpha1.PodNameFor(box)
	pod, err := r.lookupPod(ctx, box.Namespace, name)
	if err != nil || utils.IsPodOwnedBySandbox(pod, box) {
		args.Pod = pod
		return pod, nil, err
	}
	expected, _ := core.ScaleExpectation.GetExpectations(utils.GetControllerKey(box))[expectations.Create].PopAny()
	if fallback := cmp.Or(expected, box.Name); fallback != name {
		other, err := r.lookupPod(ctx, box.Namespace, fallback)
		if err != nil || utils.IsPodOwnedBySandbox(other, box) {
			args.Pod = other
			return other, nil, err
		}
		if other != nil && fallback == box.Name {
			pod = other
		}
	}
	if pod == nil {
		return nil, nil, nil
	}
	phase := box.Status.Phase
	starting := phase == "" || phase == agentsv1alpha1.SandboxPending
	waking := phase == agentsv1alpha1.SandboxPaused && !box.Spec.Paused
	creating := starting || waking || phase == agentsv1alpha1.SandboxResuming || phase == agentsv1alpha1.SandboxUpgrading
	owner := metav1.GetControllerOfNoCopy(pod)
	switch {
	case owner == nil && box.Status.PodInfo.Name == "" && (!creating || !box.DeletionTimestamp.IsZero()):
		// Legacy unbound Sandboxes can have an ownerless, same-name Pod.
		args.Pod = pod
	case acceptsExternalPod(box, pod):
		args.Pod = pod
	case !box.DeletionTimestamp.IsZero() || (box.Spec.Paused && !creating):
		return pod, nil, nil // Leave another owner's Pod alone during cleanup.
	case !creating:
		return pod, &ctrl.Result{}, nil
	case pod.Name == box.Name && utils.IsSandboxOwnerReference(owner) && owner.Name != box.Name && pod.DeletionTimestamp.IsZero():
		// A transferred Pod keeps its name even after its owner changes.
		args.GenerateName = cmp.Or(box.GenerateName, utils.GenerateSandboxName(box.Name))
	case starting && pod.Name == box.Name:
		// A previous generation's delete event requeues this Sandbox (#756).
		if owner != nil && owner.Name == box.Name {
			r.recorder.Eventf(box, corev1.EventTypeWarning, "PodOwnerMismatch", "waiting for Pod %s to be garbage collected", pod.Name)
			return pod, &ctrl.Result{}, nil
		}
		return pod, &ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return pod, nil, nil
}

// Extensions may register policies at startup for Pods managed outside a Sandbox.
// With neither policy set, normal ownership and completion rules apply.
var (
	acceptExternalSandboxPod   func(*agentsv1alpha1.Sandbox, *corev1.Pod) bool
	ignoreSandboxPodCompletion func(*corev1.Pod) bool
)

func acceptsExternalPod(box *agentsv1alpha1.Sandbox, pod *corev1.Pod) bool {
	return acceptExternalSandboxPod != nil && box.DeletionTimestamp.IsZero() &&
		utils.GetSandboxOwnerReference(pod) == nil && acceptExternalSandboxPod(box, pod)
}

func updateStatusIfPodCompleted(pod *corev1.Pod, status *agentsv1alpha1.SandboxStatus) bool {
	if ignoreSandboxPodCompletion != nil && pod != nil && utils.GetSandboxOwnerReference(pod) == nil && ignoreSandboxPodCompletion(pod) {
		return false
	}
	return core.UpdateStatusIfPodCompleted(pod, status)
}

func (r *SandboxReconciler) lookupPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, pod); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return pod, nil
}
