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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils"
)

// Project decides publication for every OpenKruise producer. Losing eligibility
// must withdraw an existing route at the observed version, even during replay.
func Project(box *agentsv1alpha1.Sandbox) (sandboxroute.Event, error) {
	if box == nil {
		return sandboxroute.Event{}, errors.New("project route: sandbox is nil")
	}
	if box.DeletionTimestamp != nil || sandboxobservation.IsReservedFailedSandbox(box.Labels) || !publishable(box) {
		// An empty version would be interpreted as an unversioned tombstone.
		if box.ResourceVersion == "" {
			return sandboxroute.Event{}, errors.New("project route: missing deletion resource version")
		}
		return sandboxroute.Event{Delete: &sandboxroute.Route{
			Namespace: box.Namespace, Name: box.Name, ResourceVersion: box.ResourceVersion,
		}}, nil
	}
	route, err := FromSandbox(box)
	if err != nil {
		return sandboxroute.Event{}, err
	}
	if !route.TemplateBuild && !utils.IsSandboxDelivered(box) {
		// Direct creation carries no evidence of manager ownership or cache lag.
		route.Owner = ""
	}
	return sandboxroute.Event{Upsert: &route}, nil
}

// publishable reports whether box qualifies to publish a route. Private
// SessionService members never qualify; delivered and template build instances
// do; everything else qualifies only as a standalone direct creation.
func publishable(box *agentsv1alpha1.Sandbox) bool {
	controller := metav1.GetControllerOfNoCopy(box)
	// SessionService members are private. The label catches the steady state,
	// and the owner reference covers the window while labels are repaired.
	if _, member := box.Labels[sessionbinding.SessionServiceUIDLabel]; member ||
		(controller != nil && controller.APIVersion == agentsv1alpha1.GroupVersion.String() && controller.Kind == "SessionService") {
		return false
	}
	// Delivered instances and template build workers publish routes; build
	// workers only ever serve upload traffic (see OrdinaryRoute).
	if utils.IsSandboxDelivered(box) || sandboxtemplate.VersionOwnerReference(box) != nil {
		return true
	}
	// Standalone objects have their final identity at creation. Any other
	// controller owns the instance, so it cannot use the standalone fallback.
	if controller != nil {
		return false
	}
	// Even empty or malformed claim markers disqualify inventory from this
	// fallback; undelivered pool inventory must never publish.
	for _, key := range []string{
		agentsv1alpha1.LabelSandboxIsClaimed, agentsv1alpha1.LabelSandboxPool,
		agentsv1alpha1.LabelSandboxClaimName, agentsv1alpha1.LabelSandboxClaimMethod,
	} {
		if _, found := box.Labels[key]; found {
			return false
		}
	}
	// No controller and no claim or pool markers: a standalone direct creation.
	return true
}

// WithdrawOnTermination also covers routes published by older controllers
// for delivered SessionService members. Never broadcast idle pool inventory.
func WithdrawOnTermination(box *agentsv1alpha1.Sandbox) bool {
	return sandboxobservation.IsReservedFailedSandbox(box.Labels) || utils.IsSandboxDelivered(box) || publishable(box)
}

// StatusChange selects best-effort peer updates after a status patch. Avoid
// broadcasting every inventory update while still withdrawing a lost route.
func StatusChange(before, after *agentsv1alpha1.Sandbox) (*sandboxroute.Route, error) {
	event, err := Project(after)
	if err != nil {
		return nil, err
	}
	if event.Delete != nil {
		// Withdraw only routes that could exist; reserved failures still clear
		// stale routes from older controllers.
		if !publishable(before) && !sandboxobservation.IsReservedFailedSandbox(after.Labels) {
			return nil, nil
		}
		// Dead marks a deletion on the peer refresh protocol.
		event.Delete.State = sandboxstate.Dead
		return event.Delete, nil
	}
	next := event.Upsert
	if next.State == sandboxstate.Dead {
		return nil, nil
	}
	old, err := Project(before)
	if err != nil {
		return nil, err
	}
	if old.Upsert == nil || old.Upsert.CanRouteTraffic() != next.CanRouteTraffic() || old.Upsert.IP != next.IP {
		return next, nil
	}
	return nil, nil
}

// OrdinaryRoute excludes private members and build uploads from traffic wake.
func OrdinaryRoute(box *agentsv1alpha1.Sandbox) (sandboxroute.Route, error) {
	event, err := Project(box)
	if err != nil {
		return sandboxroute.Route{}, err
	}
	if event.Upsert == nil || event.Upsert.TemplateBuild {
		return sandboxroute.Route{}, errors.New("sandbox is not eligible for ordinary routing")
	}
	return *event.Upsert, nil
}

// FromSandbox extracts identity and traffic credentials, including for
// verified private access. Use Project to decide route publication.
func FromSandbox(sandbox *agentsv1alpha1.Sandbox) (sandboxroute.Route, error) {
	if sandbox == nil {
		return sandboxroute.Route{}, errors.New("project route: sandbox is nil")
	}

	ip := sandbox.Status.PodInfo.PodIP
	// known-limit: Legacy peers route any Running payload. The legacy Route
	// keeps addressless workloads non-running. Paused must remain visible
	// even without an address so that traffic can trigger resume.
	state := sandboxstate.Creating
	if sandboxobservation.IsReservedFailedSandbox(sandbox.Labels) {
		state = sandboxstate.Dead
	} else if ip != "" || sandbox.Status.Phase == agentsv1alpha1.SandboxPaused {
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
