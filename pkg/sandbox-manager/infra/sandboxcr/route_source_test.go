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
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/sandboxroute"
)

func TestSandboxGetRouteRequiresDelivery(t *testing.T) {
	sandbox := routeSourceSandbox()
	adapter := AsSandbox(sandbox, nil)
	_, err := adapter.GetRoute(t.Context())
	require.NoError(t, err)
	delete(sandbox.Labels, agentsv1alpha1.LabelSandboxIsClaimed)
	_, err = adapter.GetRoute(t.Context())
	require.ErrorContains(t, err, "undelivered sandbox")

	t.Run("check the refreshed observation", func(t *testing.T) {
		delivered := routeSourceSandbox()
		newer := delivered.DeepCopy()
		newer.ResourceVersion = "11"
		delete(newer.Labels, agentsv1alpha1.LabelSandboxIsClaimed)
		newer.Labels[agentsv1alpha1.LabelSandboxReservedFailed] = agentsv1alpha1.True
		provider, _, err := cachetest.NewTestCache(t, newer)
		require.NoError(t, err)

		adapter := AsSandbox(delivered, provider)
		adapter.routeNeedsRefresh = true
		_, err = adapter.GetRoute(t.Context())
		require.ErrorContains(t, err, "undelivered sandbox")
		assert.Equal(t, newer.ResourceVersion, adapter.ResourceVersion)
	})
}

func TestSandboxRouteSourceWithdrawsLegacyInventoryRoute(t *testing.T) {
	provider := &routeEventProvider{}
	source := &sandboxRouteSource{cache: provider}
	routes := sandboxroute.NewStore()
	require.NoError(t, source.Subscribe(t.Context(), func(_ context.Context, event sandboxroute.Event) {
		require.NotNil(t, event.Delete)
		routes.Delete(*event.Delete)
	}))

	sandbox := routeSourceSandbox()
	delete(sandbox.Labels, agentsv1alpha1.LabelSandboxIsClaimed)
	legacy := sandboxroute.Route{
		ID: "legacy-id", Namespace: sandbox.Namespace, Name: sandbox.Name,
		UID: sandbox.UID, IP: sandbox.Status.PodInfo.PodIP, ResourceVersion: sandbox.ResourceVersion,
	}
	routes.Upsert(legacy)
	_, found := routes.Get(legacy.ID)
	require.True(t, found)

	provider.handler.OnDelete(sandbox)
	_, found = routes.Get(legacy.ID)
	assert.False(t, found)
}

func TestSandboxRouteSourceSubscribe(t *testing.T) {
	provider := &routeEventProvider{}
	source := &sandboxRouteSource{cache: provider}

	var events []sandboxroute.Event
	err := source.Subscribe(t.Context(), func(_ context.Context, event sandboxroute.Event) {
		events = append(events, event)
	})
	require.NoError(t, err)
	require.NotNil(t, provider.handler)

	sandbox := routeSourceSandbox()
	undelivered := sandbox.DeepCopy()
	for _, labels := range []map[string]string{nil, {agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.False}} {
		undelivered.Labels = labels
		provider.handler.OnAdd(undelivered, false)
	}
	require.Empty(t, events)
	provider.handler.OnUpdate(undelivered, sandbox)
	require.Len(t, events, 1)
	require.NotNil(t, events[0].Upsert)
	assert.Equal(t, "10.0.0.1", events[0].Upsert.IP)

	updated := sandbox.DeepCopy()
	updated.ResourceVersion = "11"
	provider.handler.OnUpdate(sandbox, updated)
	require.Len(t, events, 2)
	require.NotNil(t, events[1].Upsert)
	assert.Equal(t, "11", events[1].Upsert.ResourceVersion)

	terminating := updated.DeepCopy()
	terminating.ResourceVersion = "12"
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	provider.handler.OnUpdate(updated, terminating)
	require.Len(t, events, 3)
	provider.handler.OnDelete(terminating)
	deletion := sandboxroute.Event{Delete: &sandboxroute.Route{
		Namespace: "team-a", Name: "sandbox-a", ResourceVersion: "12",
	}}
	assert.Equal(t, []sandboxroute.Event{deletion, deletion}, events[2:])

	reserved := sandbox.DeepCopy()
	reserved.ResourceVersion = "13"
	reserved.Labels = map[string]string{agentsv1alpha1.LabelSandboxReservedFailed: agentsv1alpha1.True}
	provider.handler.OnUpdate(updated, reserved)
	provider.handler.OnDelete(reserved)
	reservedDeletion := sandboxroute.Event{Delete: &sandboxroute.Route{
		Namespace: "team-a", Name: "sandbox-a", ResourceVersion: "13",
	}}
	assert.Equal(t, []sandboxroute.Event{reservedDeletion, reservedDeletion}, events[4:])

	build := routeSourceSandbox()
	delete(build.Labels, agentsv1alpha1.LabelSandboxIsClaimed)
	version := &agentsv1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Name: "version", UID: "version-uid"}}
	build.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(version, agentsv1alpha1.SandboxTemplateControllerKind)}
	provider.handler.OnAdd(build, false)
	require.Len(t, events, 7)
	require.NotNil(t, events[6].Upsert)
	assert.True(t, events[6].Upsert.TemplateBuild)
}

func TestSandboxRouteSourceEventValidation(t *testing.T) {
	invalid := routeSourceSandbox()
	invalid.UID = ""
	reservedWithoutVersion := routeSourceSandbox()
	reservedWithoutVersion.ResourceVersion = ""
	reservedWithoutVersion.Labels = map[string]string{agentsv1alpha1.LabelSandboxReservedFailed: agentsv1alpha1.True}
	tests := []struct {
		name     string
		obj      any
		deleting bool
		want     []sandboxroute.Event
	}{
		{
			name:     "tombstone key without namespace is discarded",
			obj:      toolscache.DeletedFinalStateUnknown{Key: "invalid"},
			deleting: true,
		},
		{
			name:     "tombstone key that fails parsing is discarded",
			obj:      toolscache.DeletedFinalStateUnknown{Key: "a/b/c"},
			deleting: true,
		},
		{
			name:     "unknown delete object type is discarded",
			obj:      "not-a-sandbox",
			deleting: true,
		},
		{name: "non-sandbox object event is discarded", obj: "not-a-sandbox"},
		{name: "nil sandbox object event is discarded", obj: (*agentsv1alpha1.Sandbox)(nil)},
		{name: "nil sandbox delete event is discarded", obj: (*agentsv1alpha1.Sandbox)(nil), deleting: true},
		{name: "retained failure without version does not emit a deletion", obj: reservedWithoutVersion},
		{name: "retained failure delete without version is discarded", obj: reservedWithoutVersion, deleting: true},
		{name: "sandbox with invalid route is discarded", obj: invalid},
		{
			name:     "key-only tombstone emits an RV-less delete",
			obj:      toolscache.DeletedFinalStateUnknown{Key: "team-a/sandbox-a"},
			deleting: true,
			want:     []sandboxroute.Event{{Delete: &sandboxroute.Route{Namespace: "team-a", Name: "sandbox-a"}}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := &sandboxRouteSource{}
			var events []sandboxroute.Event
			handle := func(_ context.Context, event sandboxroute.Event) {
				events = append(events, event)
			}
			if tt.deleting {
				source.handleDeleteEvent(t.Context(), handle, tt.obj)
			} else {
				source.handleObjectEvent(t.Context(), handle, tt.obj)
			}
			assert.Equal(t, tt.want, events)
		})
	}
}

func TestSandboxRouteSourceSubscribeValidation(t *testing.T) {
	handler := func(context.Context, sandboxroute.Event) {}

	err := (&sandboxRouteSource{cache: &routeEventProvider{}}).Subscribe(t.Context(), nil)
	require.ErrorContains(t, err, "handler must not be nil")

	err = (&sandboxRouteSource{}).Subscribe(t.Context(), handler)
	require.ErrorContains(t, err, "route cache is not configured")

	expected := errors.New("registration failed")
	provider := &routeEventProvider{err: expected}
	err = (&sandboxRouteSource{cache: provider}).Subscribe(t.Context(), handler)
	require.ErrorIs(t, err, expected)
}

type routeEventProvider struct {
	cache.Provider
	handler toolscache.ResourceEventHandler
	err     error
}

func (p *routeEventProvider) AddSandboxEventHandler(
	_ context.Context,
	handler toolscache.ResourceEventHandler,
) (cache.SandboxEventHandlerRegistration, error) {
	if p.err != nil {
		return nil, p.err
	}
	p.handler = handler
	return nil, nil
}

func routeSourceSandbox() *agentsv1alpha1.Sandbox {
	return &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "team-a",
			Name:            "sandbox-a",
			UID:             "uid-a",
			ResourceVersion: "10",
			Labels:          map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase:   agentsv1alpha1.SandboxRunning,
			PodInfo: agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
		},
	}
}
