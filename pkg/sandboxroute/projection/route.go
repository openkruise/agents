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

// Package projection converts Sandbox CR observations to shared route values.
package projection

import (
	"errors"
	"time"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
)

// FromSandbox constructs a Route from a Sandbox CR. ID, access-token,
// and traffic-auth derivation are centralized here so every component
// projects routes with identical compatibility policy.
func FromSandbox(sandbox *agentsv1alpha1.Sandbox) (sandboxroute.Route, error) {
	if sandbox == nil {
		return sandboxroute.Route{}, errors.New("project route: sandbox is nil")
	}

	ip := sandbox.Status.PodInfo.PodIP
	// known-limit: Legacy peers route any Running payload. The legacy Route
	// projects addressless observations as Creating. A paused standalone
	// Sandbox can lose its Pod IP and still needs a non-serving wake route.
	state := sandboxstate.Creating
	if sandboxobservation.IsReservedFailedSandbox(sandbox.Labels) {
		state = sandboxstate.Dead
	} else if ip != "" || (sandbox.Status.Phase == agentsv1alpha1.SandboxPaused &&
		sandboxobservation.StandaloneWakeEnabled(sandbox)) {
		state, _ = sandboxobservation.LifecycleState(sandbox, time.Now())
	}
	annotations := sandbox.GetAnnotations()

	route := sandboxroute.Route{
		IP:                 ip,
		ID:                 sandboxid.Resolve(sandbox),
		Namespace:          sandbox.Namespace,
		Name:               sandbox.Name,
		UID:                sandbox.UID,
		Owner:              annotations[agentsv1alpha1.AnnotationOwner],
		State:              state,
		ResourceVersion:    sandbox.ResourceVersion,
		AccessToken:        sandboxobservation.AccessToken(sandbox),
		RequireTrafficAuth: sandboxobservation.RequiresTrafficAuth(sandbox),
		WakeOnTraffic:      sandboxobservation.WakeOnIngressTrafficEnabled(sandbox),
		TemplateBuild:      sandboxtemplate.VersionOwnerReference(sandbox) != nil,
	}
	if err := route.Validate(); err != nil {
		return sandboxroute.Route{}, err
	}
	return route, nil
}
