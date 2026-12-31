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

package wake

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/pausedretention"
	"github.com/openkruise/agents/pkg/proxy"
	"github.com/openkruise/agents/pkg/sandbox-gateway/registry"
	"github.com/openkruise/agents/pkg/sandbox-gateway/server"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra/sandboxcr"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxroute"
	crroute "github.com/openkruise/agents/pkg/sandboxroute/projection"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

// Waker resumes paused sandboxes and syncs their routes locally and to peers.
type Waker struct {
	cache cache.Provider
}

var defaultWaker atomic.Pointer[Waker]

// ErrRuleMismatch means the current wake rule no longer permits the request.
var ErrRuleMismatch = errors.New("request no longer matches sandbox wake rule")

var ErrRouteNotReady = errors.New("sandbox route is not ready after wake")

// InitWaker initializes the package-level Waker with the given cache provider.
// Gateway startup guarantees a non-nil cacheProvider after cache.NewCache
// succeeds; passing nil clears the Waker (used by tests to restore the
// default state).
func InitWaker(cacheProvider cache.Provider) {
	if cacheProvider == nil {
		defaultWaker.Store(nil)
		return
	}
	defaultWaker.Store(&Waker{cache: cacheProvider})
}

// GetWaker returns the package-level Waker. Returns nil if InitWaker has not
// been called yet.
func GetWaker() *Waker {
	return defaultWaker.Load()
}

// CanWake checks the original instance and its wake rule against one informer
// observation. Wake rechecks authorization before each resume write.
func (w *Waker) CanWake(ctx context.Context, route sandboxroute.Route, headerValues func(string) []string) bool {
	key, ok := route.ObjectKey()
	if !ok {
		return false
	}
	var sbx agentsv1alpha1.Sandbox
	if err := w.cache.GetClient().Get(ctx, key, &sbx); err != nil {
		if !apierrors.IsNotFound(err) {
			klog.FromContext(ctx).Error(err, "read sandbox for traffic wake", "sandbox", key)
		}
		return false
	}
	if sbx.UID != route.UID {
		klog.FromContext(ctx).Info("stale wake route: sandbox UID mismatch", "sandbox", key, "routeUID", route.UID)
		return false
	}
	// The informer can observe a newly enabled rule before the route registry.
	if !route.WakeOnTraffic && !sandboxobservation.WakeOnIngressTrafficEnabled(&sbx) {
		return false
	}
	return utils.WakeOnIngressTrafficRequestMatches(&sbx, headerValues)
}

// MatchesTarget checks that the request still addresses the instance it was
// authorized for. Legacy Sandbox IDs can be reused after a same-name recreation.
func MatchesTarget(original, current sandboxroute.Route) bool {
	return original.ID == current.ID && original.UID == current.UID &&
		original.RequireTrafficAuth == current.RequireTrafficAuth &&
		subtle.ConstantTimeCompare([]byte(original.AccessToken), []byte(current.AccessToken)) == 1
}

// Wake publishes and returns the confirmed route for the original authenticated target.
func (w *Waker) Wake(ctx context.Context, original sandboxroute.Route, headers map[string][]string) (sandboxroute.Route, error) {
	key, ok := original.ObjectKey()
	if !ok {
		return sandboxroute.Route{}, fmt.Errorf("missing sandbox key for traffic wake")
	}
	log := klog.FromContext(ctx).WithValues("sandbox", key)
	var sandbox *sandboxcr.Sandbox
	// Retry the whole decision: both authorization and deadlines depend on
	// the exact version that Resume will patch.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Read once in place of Resume, then use any newer informer
		// observation as RetryPatch does before writing.
		live := &agentsv1alpha1.Sandbox{}
		if err := w.cache.GetAPIReader().Get(ctx, key, live); err != nil {
			return err
		}
		box, err := claim.RefreshFromInformer(ctx, w.cache, live)
		if err != nil {
			return err
		}
		current, err := crroute.OrdinaryRoute(box)
		if err != nil {
			return err
		}
		if !MatchesTarget(original, current) {
			return fmt.Errorf("request no longer authorized to wake sandbox")
		}
		var opts infra.ResumeOptions
		opts.OpenKruise.RequireObservedVersion = true
		// If another resume won, only join its wait. The winner owns the deadlines.
		if box.Spec.Paused {
			if !current.WakeOnTraffic || !utils.WakeOnIngressTrafficRequestMatches(box, func(name string) []string { return headers[name] }) {
				return ErrRuleMismatch
			}
			opts.Timeout = wakeTimeout(box)
			log.Info("waking sandbox via traffic", "autoPause", opts.Timeout != nil,
				"hasDeadline", opts.Timeout != nil || box.Spec.ShutdownTime != nil,
				"rearmPauseTime", opts.Timeout != nil && !opts.Timeout.PauseTime.IsZero())
		}
		sandbox = sandboxcr.AsSandbox(box, w.cache)
		return sandbox.Resume(ctx, opts)
	})
	if err != nil {
		if ctx.Err() != nil {
			return sandboxroute.Route{}, ctx.Err()
		}
		return sandboxroute.Route{}, err
	}
	route, err := w.getRouteAfterResume(ctx, sandbox.Sandbox)
	if err != nil {
		return sandboxroute.Route{}, fmt.Errorf("get route after wake: %w", err)
	}
	if !MatchesTarget(original, route) {
		return sandboxroute.Route{}, fmt.Errorf("sandbox identity or credentials changed during wake")
	}
	result := registry.GetRegistry().Upsert(route)
	sandboxroute.LogMutation(log, "upsert", route, result)

	if pm := server.GetPeerManager(); pm != nil {
		if err := proxy.SyncRouteWithPeers(ctx, pm, route, server.GetPeerOutbound()); err != nil {
			// Log but don't fail the wake — the local registry is updated,
			// and peers will eventually catch up via their own informers.
			log.Error(err, "failed to sync route with peers after wake")
		}
	}

	return route, nil
}

// wakeTimeout clears the stale pause deadline unless the rule re-arms it.
func wakeTimeout(box *agentsv1alpha1.Sandbox) *timeout.Options {
	if box.Spec.PauseTime == nil {
		return nil
	}
	now := time.Now()
	// Direct creations keep an absent shutdown deadline, regardless of retention.
	opts := &timeout.Options{ShutdownTime: timeout.GetTimeoutFromSandbox(box).ShutdownTime}
	_, hasRetention := box.Annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration]
	if utils.IsSandboxDelivered(box) || (hasRetention && box.Spec.ShutdownTime != nil) {
		opts.ShutdownTime = pausedretention.PausedShutdownTime(now, timeout.ForeverReservePausedSandboxDuration)
	}
	if d := utils.WakeOnIngressTrafficPauseTimeout(box); d > 0 {
		// As in Connect, leave enough time for resume to finish before the next pause.
		seconds := timeout.ApplyResumeTimeoutFloor(int(d/time.Second), timeout.DefaultMinResumeTimeoutSeconds)
		opts.PauseTime = now.Add(time.Duration(seconds) * time.Second)
	}
	return opts
}

// Resume can observe readiness just as the wake deadline expires. Allow a
// bounded confirmation of that success without extending the write.
func (w *Waker) getRouteAfterResume(ctx context.Context, resumed *agentsv1alpha1.Sandbox) (sandboxroute.Route, error) {
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
	}
	// Reconciliation can clear the expectation after the informer returns an older snapshot.
	expected := expectations.ExpectedResourceVersion(resumed)
	box, err := claim.RefreshFromInformer(ctx, w.cache, resumed)
	if err != nil {
		return sandboxroute.Route{}, err
	}
	if box.DeletionTimestamp != nil ||
		!expectations.IsResourceVersionNewerOrEqual(expected, box.ResourceVersion) ||
		!expectations.ResourceVersionExpectationSatisfied(box) {
		return sandboxroute.Route{}, ErrRouteNotReady
	}
	return crroute.OrdinaryRoute(box)
}
