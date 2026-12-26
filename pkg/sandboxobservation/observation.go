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

// Package sandboxobservation reads lifecycle and traffic values from native Sandbox objects.
package sandboxobservation

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/policy"
	"github.com/openkruise/agents/pkg/sandboxstate"
)

// AnnotationEnableJWTAuth is the annotation that opts a Sandbox into JWT traffic authentication.
// It is a strict boolean toggle: only the exact value "true" opts in, and any other value
// (including "1" or "True") leaves the Sandbox out.
const AnnotationEnableJWTAuth = "security.agents.kruise.io/enable-jwt-auth"

// IsReservedFailedSandbox reports whether a Sandbox is retained for failure debugging.
func IsReservedFailedSandbox(labels map[string]string) bool {
	return labels[agentsv1alpha1.LabelSandboxReservedFailed] == agentsv1alpha1.True
}

// RequiresTrafficAuth reports whether the Sandbox opts into JWT traffic authentication
// through AnnotationEnableJWTAuth.
func RequiresTrafficAuth(sbx *agentsv1alpha1.Sandbox) bool {
	if sbx == nil {
		return false
	}
	return sbx.GetAnnotations()[AnnotationEnableJWTAuth] == agentsv1alpha1.True
}

// ExpirationReason reports which effective deletion deadline has been reached.
func ExpirationReason(sbx *agentsv1alpha1.Sandbox, now time.Time) string {
	// The controller reports invalid policy data and still honors an independent
	// shutdown deadline. An invalid pause policy cannot expire an object.
	deadline, reason, _ := policy.DeletionDeadline(sbx)
	if !deadline.IsZero() && !deadline.After(now) {
		return reason
	}
	return ""
}

// LifecycleState maps a native observation to a lifecycle state and diagnostic reason.
func LifecycleState(sbx *agentsv1alpha1.Sandbox, now time.Time) (state string, reason string) {
	if sbx.DeletionTimestamp != nil {
		return sandboxstate.Dead, sandboxstate.ReasonResourceDeleted
	}
	if reason := ExpirationReason(sbx, now); reason != "" {
		return sandboxstate.Expired, reason
	}
	if sbx.Status.Phase == agentsv1alpha1.SandboxPending {
		return sandboxstate.Creating, sandboxstate.ReasonResourcePending
	}
	if sbx.Status.Phase == agentsv1alpha1.SandboxSucceeded {
		return sandboxstate.Dead, sandboxstate.ReasonResourceSucceeded
	}
	if sbx.Status.Phase == agentsv1alpha1.SandboxFailed {
		return sandboxstate.Dead, sandboxstate.ReasonResourceFailed
	}
	if sbx.Status.Phase == agentsv1alpha1.SandboxTerminating {
		return sandboxstate.Dead, sandboxstate.ReasonResourceTerminating
	}

	sandboxReady := Ready(sbx)
	if ControlledBySandboxSet(sbx) {
		if sandboxReady {
			return sandboxstate.Available, sandboxstate.ReasonResourceControlledBySbsAndReady
		}
		return sandboxstate.Creating, sandboxstate.ReasonResourceControlledBySbsButNotReady
	}
	if sbx.Status.Phase != agentsv1alpha1.SandboxRunning {
		// Paused and Resuming phases are both treated as paused state
		return sandboxstate.Paused, sandboxstate.ReasonNotRunningResourceClaimed
	}
	if sbx.Spec.Paused {
		return sandboxstate.Paused, sandboxstate.ReasonRunningResourceClaimedAndPaused
	}
	if sandboxReady {
		return sandboxstate.Running, sandboxstate.ReasonRunningResourceClaimedAndReady
	}
	return sandboxstate.Provisioning, sandboxstate.ReasonRunningResourceClaimedButNotReady
}

// Condition finds the first condition with the given type in a Sandbox status.
func Condition(status *agentsv1alpha1.SandboxStatus, condType string) *metav1.Condition {
	for i := range status.Conditions {
		c := &status.Conditions[i]
		if c.Type == condType {
			return c
		}
	}
	return nil
}

// ControlledBySandboxSet reports whether a SandboxSet controls this resource.
func ControlledBySandboxSet(sbx *agentsv1alpha1.Sandbox) bool {
	controller := metav1.GetControllerOfNoCopy(sbx)
	if controller == nil {
		return false
	}
	return controller.Kind == agentsv1alpha1.SandboxSetControllerKind.Kind &&
		// ** REMEMBER TO MODIFY THIS WHEN A NEW API VERSION(LIKE v1beta1) IS ADDED **
		controller.APIVersion == agentsv1alpha1.SandboxSetControllerKind.GroupVersion().String()
}

// Ready reports whether the Sandbox Ready condition is true.
func Ready(sbx *agentsv1alpha1.Sandbox) bool {
	readyCond := Condition(&sbx.Status, string(agentsv1alpha1.SandboxConditionReady))
	return readyCond != nil && readyCond.Status == metav1.ConditionTrue
}

// AccessToken reads the runtime token, falling back to the legacy envd token.
func AccessToken(obj metav1.Object) string {
	if obj == nil {
		return ""
	}
	annotations := obj.GetAnnotations()
	if t := annotations[agentsv1alpha1.AnnotationRuntimeAccessToken]; t != "" {
		return t
	}
	return annotations[agentsv1alpha1.AnnotationEnvdAccessToken] // legacy
}

// WakeOnIngressTrafficEnabled reports whether the Sandbox declares an ingress wake rule.
func WakeOnIngressTrafficEnabled(sbx *agentsv1alpha1.Sandbox) bool {
	return sbx != nil && sbx.Spec.AutoPausePolicy != nil &&
		sbx.Spec.AutoPausePolicy.Resume != nil &&
		sbx.Spec.AutoPausePolicy.Resume.OnIngressTraffic != nil
}
