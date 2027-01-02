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

package projection

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/sandboxroute"
	"github.com/openkruise/agents/pkg/sandboxstate"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
)

func TestFromSandboxDerivation(t *testing.T) {
	const jwtAnnotation = "security.agents.kruise.io/enable-jwt-auth"
	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "ns", Name: "name", UID: "uid", ResourceVersion: "7",
			Labels: map[string]string{sandboxid.LabelKey: "short-id"},
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationOwner:              "owner",
				agentsv1alpha1.AnnotationRuntimeAccessToken: "runtime-token",
				agentsv1alpha1.AnnotationEnvdAccessToken:    "legacy-token",
				jwtAnnotation:                               "true",
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			AutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{
				Resume: &agentsv1alpha1.ResumePolicy{OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{}},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase:   agentsv1alpha1.SandboxRunning,
			PodInfo: agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
			Conditions: []metav1.Condition{{
				Type:   string(agentsv1alpha1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
			}},
		},
	}

	t.Run("running sandbox with traffic options", func(t *testing.T) {
		route, err := FromSandbox(sandbox)
		require.NoError(t, err)
		assert.Equal(t, sandboxroute.Route{
			ID: "short-id", Namespace: "ns", Name: "name", UID: "uid", ResourceVersion: "7",
			IP: "10.0.0.1", State: sandboxstate.Running, Owner: "owner",
			AccessToken: "runtime-token", RequireTrafficAuth: true, WakeOnTraffic: true,
		}, route)
		assert.True(t, route.CanRouteTraffic())
	})
	t.Run("legacy ID and token", func(t *testing.T) {
		legacy := sandbox.DeepCopy()
		legacy.Labels = nil
		delete(legacy.Annotations, agentsv1alpha1.AnnotationRuntimeAccessToken)
		legacy.Annotations[jwtAnnotation] = "True"
		legacy.Spec.AutoPausePolicy = nil
		route, err := FromSandbox(legacy)
		require.NoError(t, err)
		assert.Equal(t, "ns--name", route.ID)
		assert.Equal(t, "legacy-token", route.AccessToken)
		assert.False(t, route.RequireTrafficAuth)
		assert.False(t, route.WakeOnTraffic)
	})
	t.Run("ready sandbox without IP projects creating for legacy peers", func(t *testing.T) {
		addressless := sandbox.DeepCopy()
		addressless.Status.PodInfo.PodIP = ""
		route, err := FromSandbox(addressless)
		require.NoError(t, err)
		assert.Equal(t, sandboxstate.Creating, route.State)
		assert.Empty(t, route.IP)
		assert.False(t, route.CanRouteTraffic())
	})
	t.Run("upgrading sandbox is not projected as paused", func(t *testing.T) {
		upgrading := sandbox.DeepCopy()
		upgrading.Status.Phase = agentsv1alpha1.SandboxUpgrading
		upgrading.Status.Conditions[0].Status = metav1.ConditionFalse
		route, err := FromSandbox(upgrading)
		require.NoError(t, err)
		assert.Equal(t, sandboxstate.Provisioning, route.State)
		assert.False(t, route.CanRouteTraffic())
	})
	t.Run("retained failure projects dead with or without an address", func(t *testing.T) {
		for _, ip := range []string{"10.0.0.1", ""} {
			retained := sandbox.DeepCopy()
			retained.Labels[agentsv1alpha1.LabelSandboxReservedFailed] = agentsv1alpha1.True
			retained.Status.PodInfo.PodIP = ip
			route, err := FromSandbox(retained)
			require.NoError(t, err)
			assert.Equal(t, sandboxstate.Dead, route.State)
			assert.Equal(t, ip, route.IP)
			assert.False(t, route.CanRouteTraffic())
		}
	})
	t.Run("sandbox with expired shutdown time keeps its non-running state", func(t *testing.T) {
		expired := sandbox.DeepCopy()
		shutdown := metav1.NewTime(time.Now().Add(-time.Hour))
		expired.Spec.ShutdownTime = &shutdown
		route, err := FromSandbox(expired)
		require.NoError(t, err)
		assert.Equal(t, sandboxstate.Expired, route.State)
		assert.Equal(t, "10.0.0.1", route.IP)
		assert.False(t, route.CanRouteTraffic())
	})
}

func TestRoutePublication(t *testing.T) {
	const claimed = agentsv1alpha1.LabelSandboxIsClaimed
	for _, tt := range []struct {
		name       string
		labels     map[string]string
		controller string
		publish    bool
	}{
		{name: "direct", publish: true},
		{name: "inventory", labels: map[string]string{claimed: "false", agentsv1alpha1.LabelSandboxPool: "pool"}},
		{name: "empty claim", labels: map[string]string{claimed: ""}},
		{name: "invalid claim", labels: map[string]string{claimed: "yes"}},
		{name: "pool label alone", labels: map[string]string{agentsv1alpha1.LabelSandboxPool: "pool"}, publish: true},
		{name: "claimed pool", labels: map[string]string{claimed: "true", agentsv1alpha1.LabelSandboxPool: "pool"}, publish: true},
		{name: "undelivered checkpoint replica", labels: map[string]string{claimed: "true", agentsv1alpha1.LabelSandboxClaimMethod: agentsv1alpha1.ClaimMethodCheckpoint}},
		{name: "template build", controller: "SandboxTemplate", publish: true},
		{name: "other controller", controller: "Worker"},
		{name: "member label", labels: map[string]string{claimed: "true", sessionbinding.SessionServiceUIDLabel: "member"}},
		{name: "member during label repair", labels: map[string]string{claimed: "true"}, controller: "SessionService"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns", Name: "sandbox", UID: "uid", ResourceVersion: "7", Labels: tt.labels,
				Annotations: map[string]string{agentsv1alpha1.AnnotationOwner: "owner"},
			}}
			if tt.controller != "" {
				box.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, agentsv1alpha1.GroupVersion.WithKind(tt.controller))}
			}
			box.Status.Phase = agentsv1alpha1.SandboxPaused
			event, err := PublicationEvent(box)
			require.NoError(t, err)
			if tt.publish {
				require.NotNil(t, event.Upsert)
				assert.Equal(t, sandboxstate.Paused, event.Upsert.State)
				route, err := OrdinaryRoute(box)
				require.NoError(t, err)
				assert.Equal(t, *event.Upsert, route)
				assert.Equal(t, tt.controller == "SandboxTemplate", route.TemplateBuild)
				if tt.labels[claimed] == "true" {
					assert.Equal(t, "owner", route.Owner)
				} else {
					assert.Empty(t, route.Owner)
				}
			} else {
				assert.Equal(t, &sandboxroute.Route{Namespace: "ns", Name: "sandbox", ResourceVersion: "7"}, event.Delete)
			}
		})
	}
}

func TestFromSandboxRejectsInvalidInput(t *testing.T) {
	_, err := FromSandbox(nil)
	require.ErrorContains(t, err, "sandbox is nil")
	_, err = FromSandbox(&agentsv1alpha1.Sandbox{})
	require.ErrorContains(t, err, "namespace and name must not be empty")
}

func TestFromSandboxTemplateBuild(t *testing.T) {
	version := &agentsv1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Name: "version", UID: "version-uid"}}
	buildOwner := *metav1.NewControllerRef(version, agentsv1alpha1.SandboxTemplateControllerKind)
	nonController := buildOwner
	nonController.Controller = nil
	unrelatedController := buildOwner
	unrelatedController.Kind = "SandboxSet"

	tests := []struct {
		name      string
		id        string
		owners    []metav1.OwnerReference
		wantBuild bool
	}{
		{name: "controller template owner", id: "opaque-id", owners: []metav1.OwnerReference{buildOwner}, wantBuild: true},
		{name: "non-controller template owner", id: "opaque-id", owners: []metav1.OwnerReference{nonController}},
		{name: "build-looking ID alone", id: "st-build"},
		{name: "unrelated controller", id: "opaque-id", owners: []metav1.OwnerReference{unrelatedController}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				Namespace: "ns", Name: "worker", UID: "worker-uid", ResourceVersion: "7",
				Labels: map[string]string{sandboxid.LabelKey: tt.id}, OwnerReferences: tt.owners,
			}}
			route, err := FromSandbox(sandbox)
			require.NoError(t, err)
			assert.Equal(t, tt.id, route.ID)
			assert.Equal(t, tt.wantBuild, route.TemplateBuild)
		})
	}
}
