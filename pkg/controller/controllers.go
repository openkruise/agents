/*
Copyright 2025 The Kruise Authors.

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

package controller

import (
	"context"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/openkruise/agents/pkg/controller/commit"
	"github.com/openkruise/agents/pkg/controller/poolautoscaler"
	"github.com/openkruise/agents/pkg/controller/sandbox"
	"github.com/openkruise/agents/pkg/controller/sandboxclaim"
	"github.com/openkruise/agents/pkg/controller/sandboxset"
	"github.com/openkruise/agents/pkg/controller/sandboxtemplate"
	"github.com/openkruise/agents/pkg/controller/sandboxupdateops"
	"github.com/openkruise/agents/pkg/controller/securitytokenrefresh"
	"github.com/openkruise/agents/pkg/controller/sessionservice"
	"github.com/openkruise/agents/pkg/sandboxroute"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
)

// Deps bundles process-wide dependencies passed to controller Add funcs.
// New dependencies should be appended here rather than introducing extra
// AddFunc parameters across all controllers.
type Deps struct {
	MetricsCleanup sandbox.Enqueuer
	// RuntimeTLSBundle is the client TLS bundle for reaching TLS-capable
	// agent-runtimes. Nil disables runtime TLS for the whole process.
	RuntimeTLSBundle *runtimeclient.TLSBundle
	// SyncRouteWithPeers is an optional route publishing callback; nil disables active sync.
	SyncRouteWithPeers   func(context.Context, sandboxroute.Route) error
	TemplateBuildTimeout time.Duration
	// TemplateBuildLeaderElectionDisabled mirrors the Manager's
	// --leader-elect flag so the build controller can warn when workers
	// will race across replicas.
	TemplateBuildLeaderElectionDisabled bool
}

func SetupWithManager(m manager.Manager, deps Deps) error {
	sbxMaxPendingTimeout := sandbox.MaxPendingTimeout()
	if err := sandbox.Add(m, deps.MetricsCleanup, deps.RuntimeTLSBundle, deps.SyncRouteWithPeers); err != nil {
		return err
	}
	if err := sandboxset.Add(m, sbxMaxPendingTimeout); err != nil {
		return err
	}
	if err := sandboxclaim.Add(m, deps.RuntimeTLSBundle); err != nil {
		return err
	}
	if err := sandboxupdateops.Add(m); err != nil {
		return err
	}
	if err := securitytokenrefresh.Add(m, deps.RuntimeTLSBundle); err != nil {
		return err
	}
	if err := commit.Add(m); err != nil {
		return err
	}
	if err := poolautoscaler.Add(m, sbxMaxPendingTimeout); err != nil {
		return err
	}
	if err := sessionservice.Add(m); err != nil {
		return err
	}
	if err := sandboxtemplate.Add(m, sandboxtemplate.Options{Timeout: deps.TemplateBuildTimeout, RuntimeTLSBundle: deps.RuntimeTLSBundle, LeaderElectionDisabled: deps.TemplateBuildLeaderElectionDisabled}); err != nil {
		return err
	}
	return nil
}
