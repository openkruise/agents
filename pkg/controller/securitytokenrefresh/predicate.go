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

package securitytokenrefresh

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalhook"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/sandboxobservation"
)

// needsRefreshPredicate filters Sandbox events down to the subset that this controller
// is interested in:
//
//   - The sandbox has been claimed (label LabelSandboxIsClaimed == "true").
//   - The sandbox carries a security-token refresh status annotation produced by the
//     claim flow. Sandboxes without this annotation are not under the
//     SecurityIdentityProvider regime and must be ignored.
//   - The sandbox is not being deleted.
//
// On Update events, the predicate additionally short-circuits unrelated noise:
// only mutations of the token-status annotation itself or transitions into a
// serving or recoverable Running runtime are treated as relevant, because
// expiration-driven requeues are handled via RequeueAfter rather than arbitrary
// status churn from the sandbox controller.
func needsRefreshPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return isRefreshTarget(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if !isRefreshTarget(e.ObjectNew) {
				return false
			}
			// Re-enqueue when a serving runtime appears (no runtime -> serving
			// runtime) or when a resumed sandbox enters Running while runtime
			// initialization is still pending. While there is no serving runtime
			// the reconciler defers refresh, so we must re-evaluate on both
			// edges rather than depend on Initialize's annotation rewrite to wake
			// us up; this keeps the refresh controller self-sufficient and avoids
			// stalling permanently if PodReady waits on a fresh security token.
			if !hasServingRuntime(e.ObjectOld) && hasServingRuntime(e.ObjectNew) {
				return true
			}
			if !canRecoverUninitRuntime(e.ObjectOld) && canRecoverUninitRuntime(e.ObjectNew) {
				return true
			}
			oldRaw := tokenStatusAnnotation(e.ObjectOld)
			newRaw := tokenStatusAnnotation(e.ObjectNew)
			return oldRaw != newRaw
		},
		DeleteFunc: func(_ event.DeleteEvent) bool {
			// Deletion is handled by the sandbox controller / GC; nothing to refresh.
			return false
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return isRefreshTarget(e.Object)
		},
	}
}

// isRefreshTarget reports whether the given object is a claimed, alive sandbox
// that carries a meaningful token-status annotation. The annotation must not
// only be present, but also decode into a status that actually has an access
// token expiration to refresh; otherwise the workqueue would be woken up for
// sandboxes that have nothing to do (e.g. a stale `{}` payload).
//
// Malformed annotation payloads are intentionally treated as a refresh target:
// the reconciler will surface a TokenStatusDecodeFailed event so the bad
// payload becomes observable instead of being silently dropped here.
func isRefreshTarget(obj client.Object) bool {
	if obj == nil || !obj.GetDeletionTimestamp().IsZero() {
		return false
	}
	if obj.GetLabels()[agentsv1alpha1.LabelSandboxIsClaimed] != agentsv1alpha1.True {
		return false
	}
	raw := tokenStatusAnnotation(obj)
	if raw == "" {
		return false
	}
	status, err := decodeTokenRefreshStatus(raw)
	if err != nil {
		// Let the reconciler surface the decode failure as an event.
		return true
	}
	return status != nil && status.AccessTokenExpiration != ""
}

// hasServingRuntime reports whether the sandbox has a live, initialized runtime pod
// that can receive a propagated token. It checks only Phase and RuntimeInitialized,
// never Ready: an expired token can itself fail the business container probe, so
// gating on Ready would deadlock the refresh.
//
// Phase must be Running, which excludes Paused, Resuming, Pending and
// recreate-Upgrading. RuntimeInitialized is written only by the resume/recreate
// re-init cycle, so absent means a Running pod is already serving, while present
// and non-True means re-init is still in progress.
func hasServingRuntime(obj client.Object) bool {
	box, ok := obj.(*agentsv1alpha1.Sandbox)
	if !ok {
		return false
	}
	if box.Status.Phase != agentsv1alpha1.SandboxRunning {
		return false
	}
	cond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.RuntimeInitialized))
	return cond == nil || cond.Status == metav1.ConditionTrue
}

// canRecoverUninitRuntime reports whether a Running sandbox whose
// RuntimeInitialized condition is still non-True is eligible for bounded
// fallback token refresh.
//
// On resume, markResumeSucceeded sets RuntimeInitialized=False(Pending) when
// the Pod enters Running, and EnsureSandboxUpdated waits for aggregate PodReady
// before running Initialize (which calls reinitSecurityToken). If a workload's
// readiness probe depends on a valid security token, PodReady cannot turn True
// until the token is refreshed, so deferring indefinitely on RuntimeInitialized
// would reintroduce the readiness deadlock.
//
// External-webhook-armed sandboxes and terminal external-webhook rejections are
// excluded: Initialize must obtain synchronous external webhook approval before
// credentials may be delivered.
func canRecoverUninitRuntime(obj client.Object) bool {
	box, ok := obj.(*agentsv1alpha1.Sandbox)
	if !ok || box == nil {
		return false
	}
	if box.Status.Phase != agentsv1alpha1.SandboxRunning {
		return false
	}
	cond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.RuntimeInitialized))
	if cond == nil || cond.Status == metav1.ConditionTrue {
		return false
	}
	if externalhook.Enabled(box.Annotations, box.Labels) {
		return false
	}
	switch cond.Reason {
	case agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected,
		agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata:
		return false
	}
	return true
}

// tokenStatusAnnotation returns the raw value of the token-status annotation,
// or an empty string when missing. It centralises annotation access so callers
// stay decoupled from the constant key.
func tokenStatusAnnotation(obj client.Object) string {
	if obj == nil {
		return ""
	}
	return obj.GetAnnotations()[identity.AgentKeyTokenRefreshStatus]
}
