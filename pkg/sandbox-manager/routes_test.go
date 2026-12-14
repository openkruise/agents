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

package sandbox_manager

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openkruise/agents/pkg/proxy"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxstate"
)

func TestSandboxManagerHandleSandboxRouteEventDiscardsEmpty(t *testing.T) {
	manager := &SandboxManager{}
	manager.handleSandboxRouteEvent(t.Context(), sandboxroute.Event{})
}

func TestSandboxManagerHandleSandboxRouteEvent(t *testing.T) {
	for _, tt := range []struct {
		name     string
		deleteRV string
		replayRV string
	}{
		{name: "versioned delete fences the event version", deleteRV: "11", replayRV: "11"},
		{name: "key-only delete fences the stored version", replayRV: "10"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			manager := &SandboxManager{proxy: proxy.NewServer(config.InitOptions(config.SandboxManagerOptions{}))}
			route := sandboxroute.Route{
				ID: "opaque-id", Namespace: "team-a", Name: "sandbox", UID: "uid-a", ResourceVersion: "10",
				IP: "10.0.0.1", State: sandboxstate.Running, Owner: "owner-a",
			}
			manager.handleSandboxRouteEvent(t.Context(), sandboxroute.Event{Upsert: &route})
			stored, present := manager.proxy.LoadRoute(route.ID)
			require.True(t, present)
			assert.Equal(t, route, stored)

			manager.handleSandboxRouteEvent(t.Context(), sandboxroute.Event{Delete: &sandboxroute.Route{
				Namespace: route.Namespace, Name: route.Name, ResourceVersion: tt.deleteRV,
			}})
			_, present = manager.proxy.LoadRoute(route.ID)
			require.False(t, present)

			route.ResourceVersion = tt.replayRV
			manager.handleSandboxRouteEvent(t.Context(), sandboxroute.Event{Upsert: &route})
			_, present = manager.proxy.LoadRoute(route.ID)
			assert.False(t, present, "replaying the fenced version must not restore the route")
		})
	}
}
