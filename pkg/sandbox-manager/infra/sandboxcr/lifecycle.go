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

package sandboxcr

import (
	"errors"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/policy"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

func (s *Sandbox) observeLifecycle() infra.LifecycleObservation {
	action, _, err := policy.ReadRuntimeTimeoutPolicy(&s.Sandbox.ObjectMeta)
	var observation infra.LifecycleObservation
	policyPresent := !errors.Is(err, policy.ErrRuntimeTimeoutPolicyNotSet)
	if policyPresent {
		if err != nil || action == agentsv1alpha1.RuntimeTimeoutActionNone {
			return observation
		}
		observation.Timed = true
		observation.TimeoutAction = action
		observation.WakeOnIngressTraffic = sandboxobservation.WakeOnIngressTrafficEnabled(s.Sandbox)
	} else if s.Sandbox.Spec.PauseTime.IsZero() && s.Sandbox.Spec.ShutdownTime.IsZero() {
		return observation
	}
	duration, explicit, _ := policy.ReadRetention(s.Sandbox)
	if explicit {
		observation.PauseRetention = duration
	} else if policyPresent || duration == timeout.ForeverReservePausedSandboxDuration {
		// A managed delivery requires explicit retention to expose an expiry.
		// A legacy pause with the forever sentinel also hides its concrete deadline.
		return observation
	}
	// Here: a managed sandbox with an explicit retention, or a legacy sandbox
	// that carries a timer and a retention that is not forever.
	// Below: report the earliest time the paused sandbox stops being kept.
	if agentsv1alpha1.IsUpgradeResumeTriggered(s.Sandbox.Annotations) {
		// An upgrade resume ends the pause by resuming, so it has no deadline.
		return observation
	}
	deadline, err := policy.PauseDeadline(s.Sandbox)
	if err != nil || deadline.IsZero() {
		return observation
	}
	if shutdown := s.Sandbox.Spec.ShutdownTime; !shutdown.IsZero() && shutdown.Time.Before(deadline) {
		deadline = shutdown.Time
	}
	observation.ExpiresAt = deadline
	return observation
}
