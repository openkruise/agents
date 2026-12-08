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

package e2b

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
)

func TestPausedRetentionReadback(t *testing.T) {
	controller, fc, teardown := Setup(t)
	defer teardown()

	now := time.Now().UTC().Truncate(time.Second)
	pauseTime := metav1.NewTime(now.Add(20 * time.Minute))
	shutdown := metav1.NewTime(now.Add(40 * time.Minute))
	century := metav1.NewTime(now.Add(36500 * 24 * time.Hour))
	fractionalExpiry := now.Add(time.Hour + 500*time.Millisecond)
	explicitExpiry := now.Add(2*time.Hour + 123*time.Millisecond)
	past := now.Add(-time.Minute)
	tests := []struct {
		name                string
		runtimePolicy       string
		retention           string
		expiresAt           *time.Time
		phase               v1alpha1.SandboxPhase
		paused              bool
		condition           metav1.ConditionStatus
		upgrading           bool
		autoWake            bool
		pauseTime, shutdown *metav1.Time
		wantSeconds         string
		wantExpiry          *time.Time
		wantAction          string
		wantHidden          bool
	}{
		{
			name: "running-fractional", retention: "1h500ms", phase: v1alpha1.SandboxRunning,
			pauseTime: &pauseTime, shutdown: &shutdown, wantSeconds: "3601",
		},
		{
			name: "pausing", retention: "1h", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionFalse, shutdown: &shutdown, wantSeconds: "3600",
		},
		{
			name: "paused-fractional", retention: "1h500ms", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, pauseTime: &pauseTime, shutdown: &shutdown,
			wantSeconds: "3601", wantExpiry: &shutdown.Time,
		},
		{
			name: "default-forever", retention: "forever", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, shutdown: &century, wantSeconds: "null",
		},
		{
			name: "explicit-century", retention: "876000h", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, shutdown: &century,
			wantSeconds: "3153600000", wantExpiry: &century.Time,
		},
		{
			name: "unknown-duration", retention: "invalid", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, shutdown: &shutdown,
			wantSeconds: "null", wantExpiry: &shutdown.Time,
		},
		{
			name: "no-timers", retention: "24h", phase: v1alpha1.SandboxRunning, wantSeconds: "null",
		},
		{
			name: "pause-timer-only", retention: "1h", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, pauseTime: &pauseTime, wantSeconds: "3600",
		},
		{
			name: "upgrade-wake", retention: "1h", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, upgrading: true, shutdown: &shutdown, wantSeconds: "3600",
		},
		{
			name: "resume-requested", retention: "1h", phase: v1alpha1.SandboxPaused,
			condition: metav1.ConditionTrue, shutdown: &shutdown, wantSeconds: "3600",
		},
		{
			name: "managed-fractional", runtimePolicy: "pause:5m0s", retention: "1h500ms", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, autoWake: true,
			wantSeconds: "3601", wantExpiry: &fractionalExpiry, wantAction: "pause",
		},
		{
			name: "managed-explicit-expiry", runtimePolicy: "kill:5m0s", retention: "1h", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, expiresAt: &explicitExpiry,
			wantSeconds: "3600", wantExpiry: &explicitExpiry, wantAction: "kill",
		},
		{
			name: "managed-independent-shutdown-first", runtimePolicy: "pause:5m0s", retention: "1h", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, shutdown: &shutdown, expiresAt: &explicitExpiry,
			wantSeconds: "3600", wantExpiry: &shutdown.Time, wantAction: "pause",
		},
		{
			name: "managed-incomplete-pause", runtimePolicy: "pause:5m0s", retention: "1h", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionFalse, wantSeconds: "3600", wantAction: "pause",
		},
		{
			name: "managed-default", runtimePolicy: "pause:5m0s", retention: "forever", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, wantSeconds: "null", wantAction: "pause",
		},
		{
			name: "managed-no-timers", runtimePolicy: "none", retention: "1h", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, wantSeconds: "null",
		},
		{
			name: "managed-expired-before-controller-delete", runtimePolicy: "pause:5m0s", retention: "1h", phase: v1alpha1.SandboxPaused,
			paused: true, condition: metav1.ConditionTrue, expiresAt: &past, wantHidden: true,
		},
	}
	defer CreateSandboxPool(t, controller, "retention-readback", len(tests))()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, box := claimSandboxForRetentionReadback(t, controller, fc)
			delete(box.Annotations, v1alpha1.AnnotationReservePausedSandboxDuration)
			if tt.runtimePolicy != "" {
				box.Annotations[v1alpha1.AnnotationRuntimeTimeoutPolicy] = tt.runtimePolicy
			}
			if tt.expiresAt != nil {
				box.Annotations[v1alpha1.AnnotationPauseExpiresAt] = tt.expiresAt.Format(time.RFC3339Nano)
			}
			if tt.autoWake {
				box.Spec.AutoPausePolicy = &v1alpha1.AutoPausePolicy{
					Resume: &v1alpha1.ResumePolicy{OnIngressTraffic: &v1alpha1.IngressTrafficRule{}},
				}
			}
			if tt.retention != "" {
				box.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration] = tt.retention
			}
			if tt.upgrading {
				box.Annotations[v1alpha1.AnnotationUpgradeResumeTrigger] = v1alpha1.True
			}
			box.Spec.Paused = tt.paused
			box.Spec.PauseTime = tt.pauseTime
			box.Spec.ShutdownTime = tt.shutdown
			status := box.Status
			require.NoError(t, fc.Update(t.Context(), box))
			status.Phase = tt.phase
			if tt.condition != "" {
				status.Conditions = append(status.Conditions, metav1.Condition{
					Type: string(v1alpha1.SandboxConditionPaused), Status: tt.condition, LastTransitionTime: metav1.NewTime(now),
				})
			}
			box.Status = status
			require.NoError(t, fc.Status().Update(t.Context(), box))

			require.Eventually(t, func() bool {
				cached, err := getTestCache(controller).GetClaimedSandbox(t.Context(), infracache.GetClaimedSandboxOptions{
					Namespace: box.Namespace, SandboxID: id,
				})
				return err == nil && cached.ResourceVersion == box.ResourceVersion
			}, time.Second, 10*time.Millisecond)
			wantExpiry, err := json.Marshal(tt.wantExpiry)
			require.NoError(t, err)
			wantEnd := tt.pauseTime
			if wantEnd.IsZero() {
				wantEnd = tt.shutdown
			}
			var endAt time.Time
			if wantEnd != nil {
				endAt = wantEnd.Time
			}
			check := func(fields map[string]json.RawMessage) {
				t.Helper()
				assert.Equal(t, tt.wantSeconds, string(fields["pausedRetentionSeconds"]))
				assert.JSONEq(t, string(wantExpiry), string(fields["expiresAt"]))
				assert.JSONEq(t, fmt.Sprintf("%q", endAt.Format(time.RFC3339)), string(fields["endAt"]))
				if tt.wantAction == "" {
					assert.NotContains(t, fields, "lifecycle")
				} else {
					assert.JSONEq(t, fmt.Sprintf(`{"onTimeout":%q,"autoResume":%t}`, tt.wantAction, tt.autoWake),
						string(fields["lifecycle"]))
				}
			}
			detail := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/sandboxes/"+id, nil)
			request.Header.Set("X-API-Key", InitKey)
			controller.mux.ServeHTTP(detail, request)
			if tt.wantHidden {
				require.Equal(t, http.StatusNotFound, detail.Code, detail.Body.String())
			} else {
				require.Equal(t, http.StatusOK, detail.Code, detail.Body.String())
				var fields map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(detail.Body.Bytes(), &fields))
				check(fields)
			}

			list := httptest.NewRecorder()
			request = httptest.NewRequest(http.MethodGet, "/v2/sandboxes", nil)
			request.Header.Set("X-API-Key", InitKey)
			controller.mux.ServeHTTP(list, request)
			require.Equal(t, http.StatusOK, list.Code, list.Body.String())
			var entries []map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(list.Body.Bytes(), &entries))
			var entry map[string]json.RawMessage
			for _, candidate := range entries {
				if string(candidate["sandboxID"]) == fmt.Sprintf("%q", id) {
					entry = candidate
					break
				}
			}
			if tt.wantHidden {
				assert.Nil(t, entry, "expired sandbox %s appeared in list", id)
			} else {
				require.NotNil(t, entry, "sandbox %s absent from list", id)
				check(entry)
			}
		})
	}
}

func claimSandboxForRetentionReadback(t *testing.T, controller *Controller, fc ctrlclient.Client) (string, *v1alpha1.Sandbox) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v2/sandboxes", strings.NewReader(
		`{"templateID":"retention-readback","metadata":{"e2b.agents.kruise.io/skip-init-runtime":"true"}}`))
	request.Header.Set("X-API-Key", InitKey)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	controller.mux.ServeHTTP(response, request)
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	var body struct {
		SandboxID string `json:"sandboxID"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	return body.SandboxID, GetSandbox(t, body.SandboxID, fc)
}
