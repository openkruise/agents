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
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	timeoututils "github.com/openkruise/agents/pkg/utils/timeout"
)

func TestSetSandboxTimeoutWithNeverTimeout(t *testing.T) {
	controller, client, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()
	templateName := "test-never-timeout"

	cleanup := CreateSandboxPool(t, controller, templateName, 1)
	defer cleanup()

	// Step 1: Create sandbox with never-timeout=true
	createResp, err := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Timeout:    300,
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
			models.ExtensionKeyNeverTimeout:    v1alpha1.True,
		},
	}, nil, user))
	assert.Nil(t, err)
	assert.Equal(t, models.SandboxStateRunning, createResp.Body.State)

	// Step 2: Check timeout - EndAt should be zero time (never timeout)
	// When never-timeout is set, EndAt is formatted as RFC3339 zero value "0001-01-01T00:00:00Z"
	endAtTime, parseErr := time.Parse(time.RFC3339, createResp.Body.EndAt)
	assert.NoError(t, parseErr)
	require.True(t, endAtTime.IsZero(), "EndAt should be zero time for never-timeout sandbox")
	sbx := GetSandbox(t, createResp.Body.SandboxID, client)
	require.Nil(t, sbx.Spec.ShutdownTime)
	require.Nil(t, sbx.Spec.PauseTime)

	// Step 3: Call SetSandboxTimeout
	_, apiError := controller.SetSandboxTimeout(NewRequest(t, nil, models.SetTimeoutRequest{
		TimeoutSeconds: 600,
	}, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))
	assert.Nil(t, apiError)

	// Step 4: Check timeout again - should still be zero time (never timeout)
	describeResp, err := controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))
	assert.Nil(t, err)
	endAtTime, parseErr = time.Parse(time.RFC3339, describeResp.Body.EndAt)
	assert.NoError(t, parseErr)
	require.True(t, endAtTime.IsZero(), "EndAt should still be zero time after SetSandboxTimeout for never-timeout sandbox")
	sbx = GetSandbox(t, createResp.Body.SandboxID, client)
	require.Nil(t, sbx.Spec.ShutdownTime)
	require.Nil(t, sbx.Spec.PauseTime)

	// Step 5: Pause the sandbox first (required before ResumeSandbox)
	pauseSandboxHelper(t, controller, client, createResp.Body.SandboxID, false, false, user)
	// Wait for pause to complete by checking state
	describeResp, err = controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))
	assert.Nil(t, err)
	assert.Equal(t, models.SandboxStatePaused, describeResp.Body.State)
	sbx = GetSandbox(t, createResp.Body.SandboxID, client)
	require.Nil(t, sbx.Spec.ShutdownTime)
	require.Nil(t, sbx.Spec.PauseTime)

	// Step 6: Test ResumeSandbox - should also preserve never-timeout behavior
	simulateSandboxUpdate(t, client, createResp.Body.SandboxID, func(sbx *v1alpha1.Sandbox) bool {
		return sbx.Spec.Paused == false
	}, DoSetSandboxStatus(v1alpha1.SandboxRunning, metav1.ConditionFalse, metav1.ConditionTrue))
	_, apiError = controller.ResumeSandbox(NewRequest(t, nil, models.SetTimeoutRequest{
		TimeoutSeconds: 600,
	}, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))
	assert.Nil(t, apiError)

	// Step 7: Check timeout after ResumeSandbox - should still be zero time
	describeResp, err = controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))
	assert.Nil(t, err)
	endAtTime, parseErr = time.Parse(time.RFC3339, describeResp.Body.EndAt)
	assert.NoError(t, parseErr)
	require.True(t, endAtTime.IsZero(), "EndAt should still be zero time after ResumeSandbox for never-timeout sandbox")
	sbx = GetSandbox(t, createResp.Body.SandboxID, client)
	require.Nil(t, sbx.Spec.ShutdownTime)
	require.Nil(t, sbx.Spec.PauseTime)

	// Step 8: Test ConnectSandbox on running sandbox (should skip resume and preserve never-timeout)
	// ConnectSandbox on running sandbox should also preserve never-timeout behavior
	connectResp, apiError := controller.ConnectSandbox(NewRequest(t, nil, models.SetTimeoutRequest{
		TimeoutSeconds: 600,
	}, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))
	require.Nil(t, apiError)
	assert.Equal(t, models.SandboxStateRunning, connectResp.Body.State)
	// Step 9: Check timeout after ConnectSandbox - should still be zero time
	endAtTime, parseErr = time.Parse(time.RFC3339, connectResp.Body.EndAt)
	assert.NoError(t, parseErr)
	require.True(t, endAtTime.IsZero(), fmt.Sprintf("EndAt should still be zero time after ConnectSandbox for never-timeout sandbox, actual: %s", endAtTime))
	sbx = GetSandbox(t, createResp.Body.SandboxID, client)
	require.Nil(t, sbx.Spec.ShutdownTime)
	require.Nil(t, sbx.Spec.PauseTime)
}

func TestSetTimeout(t *testing.T) {
	controller, client, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()
	templateName := "test"

	start := time.Now()

	tests := []struct {
		name                          string
		autoPause                     bool
		phase                         v1alpha1.SandboxPhase
		ready                         metav1.ConditionStatus
		timeout                       int
		initialAnnotation             string
		removeAnnotationBeforeRequest bool
		expectStatus                  int
		expectSandboxResource         bool
		expectMessage                 string
		checker                       func(t *testing.T, sbx *v1alpha1.Sandbox, timeout time.Duration)
	}{
		{
			name:    "default",
			phase:   v1alpha1.SandboxRunning,
			timeout: 30,
			checker: func(t *testing.T, sbx *v1alpha1.Sandbox, timeout time.Duration) {
				assert.WithinDuration(t, start.Add(timeout), sbx.Spec.ShutdownTime.Time, 2*time.Second)
				assert.Nil(t, sbx.Spec.PauseTime)
			},
		},
		{
			name:         "default, too small",
			phase:        v1alpha1.SandboxRunning,
			timeout:      -1,
			expectStatus: http.StatusInternalServerError,
		},
		{
			name:         "default, too big",
			phase:        v1alpha1.SandboxRunning,
			timeout:      models.DefaultMaxTimeout + 1,
			expectStatus: http.StatusInternalServerError,
		},
		{
			name:      "auto pause",
			phase:     v1alpha1.SandboxRunning,
			autoPause: true,
			timeout:   30,
			checker: func(t *testing.T, sbx *v1alpha1.Sandbox, timeout time.Duration) {
				assert.WithinDuration(t, start.Add(timeout), sbx.Spec.PauseTime.Time, 2*time.Second)
				assert.WithinDuration(t, sbx.Spec.PauseTime.Time.Add(timeoututils.ForeverReservePausedSandboxDuration), sbx.Spec.ShutdownTime.Time, 5*time.Second)
			},
		},
		{
			name:              "set-timeout auto-pause uses custom retention",
			phase:             v1alpha1.SandboxRunning,
			autoPause:         true,
			timeout:           300,
			initialAnnotation: "30m",
			checker: func(t *testing.T, sbx *v1alpha1.Sandbox, timeout time.Duration) {
				require.NotNil(t, sbx.Spec.PauseTime)
				require.NotNil(t, sbx.Spec.ShutdownTime)
				assert.WithinDuration(t, sbx.Spec.PauseTime.Time.Add(30*time.Minute), sbx.Spec.ShutdownTime.Time, 5*time.Second)
			},
		},
		{
			name:                          "set-timeout auto-pause missing annotation backfills default on accepted update",
			phase:                         v1alpha1.SandboxRunning,
			autoPause:                     true,
			timeout:                       600,
			removeAnnotationBeforeRequest: true,
			checker: func(t *testing.T, sbx *v1alpha1.Sandbox, timeout time.Duration) {
				assert.Equal(t, timeoututils.ReservePausedSandboxDurationForeverValue, sbx.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration])
				require.NotNil(t, sbx.Spec.PauseTime)
				require.NotNil(t, sbx.Spec.ShutdownTime)
				assert.WithinDuration(t, sbx.Spec.PauseTime.Time.Add(timeoututils.ForeverReservePausedSandboxDuration), sbx.Spec.ShutdownTime.Time, 5*time.Second)
			},
		},
		{
			name:              "set-timeout auto-pause invalid annotation fails open and backfills default",
			phase:             v1alpha1.SandboxRunning,
			autoPause:         true,
			timeout:           600,
			initialAnnotation: "invalid",
			checker: func(t *testing.T, sbx *v1alpha1.Sandbox, timeout time.Duration) {
				assert.Equal(t, timeoututils.ReservePausedSandboxDurationForeverValue, sbx.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration])
				require.NotNil(t, sbx.Spec.PauseTime)
				require.NotNil(t, sbx.Spec.ShutdownTime)
				assert.WithinDuration(t, sbx.Spec.PauseTime.Time.Add(timeoututils.ForeverReservePausedSandboxDuration), sbx.Spec.ShutdownTime.Time, 5*time.Second)
			},
		},
		{
			name:                  "not running",
			phase:                 v1alpha1.SandboxPaused,
			timeout:               30,
			expectStatus:          http.StatusInternalServerError,
			expectSandboxResource: true,
		},
		{
			// A claimed sandbox that is still provisioning is a lookup conflict,
			// which this endpoint turns into 500.
			name:          "provisioning",
			phase:         v1alpha1.SandboxRunning,
			ready:         metav1.ConditionFalse,
			timeout:       30,
			expectStatus:  http.StatusInternalServerError,
			expectMessage: "is not healthy",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleanup := CreateSandboxPool(t, controller, templateName, 1)
			defer cleanup()
			initTimeoutSeconds := 30
			initEndAt := start.Add(time.Duration(initTimeoutSeconds) * time.Second)

			createResp, err := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
				TemplateID: templateName,
				AutoPause:  tt.autoPause,
				Timeout:    initTimeoutSeconds,
				Metadata: map[string]string{
					models.ExtensionKeySkipInitRuntime: v1alpha1.True,
				},
			}, nil, user))
			assert.Nil(t, err)
			assert.Equal(t, models.SandboxStateRunning, createResp.Body.State)
			AssertEndAt(t, initEndAt, createResp.Body.EndAt)

			if tt.initialAnnotation != "" || tt.removeAnnotationBeforeRequest {
				sbx := GetSandbox(t, createResp.Body.SandboxID, client)
				if sbx.Annotations == nil {
					sbx.Annotations = map[string]string{}
				}
				if tt.removeAnnotationBeforeRequest {
					delete(sbx.Annotations, v1alpha1.AnnotationReservePausedSandboxDuration)
				} else {
					sbx.Annotations[v1alpha1.AnnotationReservePausedSandboxDuration] = tt.initialAnnotation
				}
				require.NoError(t, client.Update(t.Context(), sbx))
			}

			ready := tt.ready
			if ready == "" {
				ready = metav1.ConditionTrue
			}
			UpdateSandboxWhen(t, client, createResp.Body.SandboxID, Immediately,
				DoSetSandboxStatus(tt.phase, metav1.ConditionFalse, ready))

			_, apiError := controller.SetSandboxTimeout(NewRequest(t, nil, models.SetTimeoutRequest{
				TimeoutSeconds: tt.timeout,
			}, map[string]string{
				"sandboxID": createResp.Body.SandboxID,
			}, user))

			if tt.expectStatus != 0 {
				assert.NotNil(t, apiError)
				if apiError != nil {
					assert.Equal(t, tt.expectStatus, apiError.Code)
					if tt.expectSandboxResource {
						assert.Contains(t, apiError.Message, createResp.Body.SandboxID)
						assert.Contains(t, apiError.Message, "sandboxResource=")
					}
					if tt.expectMessage != "" {
						assert.Contains(t, apiError.Message, tt.expectMessage)
					}
				}
			} else {
				assert.Nil(t, apiError)
				describeResp, err := controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
					"sandboxID": createResp.Body.SandboxID,
				}, user))
				assert.Nil(t, err)
				timeoutDuration := time.Duration(tt.timeout) * time.Second
				AssertEndAt(t, start.Add(timeoutDuration), describeResp.Body.EndAt)
				tt.checker(t, GetSandbox(t, createResp.Body.SandboxID, client), timeoutDuration)
			}
		})
	}
}

// TestSetSandboxTimeoutStillShortensRunningSandbox locks scope: POST /timeout must still apply a shorter
// timeout for running sandboxes; the connect-only "do not shorten" guard must not affect this endpoint.
func TestSetSandboxTimeoutStillShortensRunningSandbox(t *testing.T) {
	controller, client, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()
	templateName := "test-timeout-shorten-scope"

	cleanup := CreateSandboxPool(t, controller, templateName, 1)
	defer cleanup()

	initialTimeoutSeconds := 600
	createResp, err := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Timeout:    initialTimeoutSeconds,
		Metadata: map[string]string{
			models.ExtensionKeySkipInitRuntime: v1alpha1.True,
		},
	}, nil, user))
	require.Nil(t, err)
	assert.Equal(t, models.SandboxStateRunning, createResp.Body.State)

	shorterSeconds := 300
	beforeSet := time.Now()
	_, apiError := controller.SetSandboxTimeout(NewRequest(t, nil, models.SetTimeoutRequest{
		TimeoutSeconds: shorterSeconds,
	}, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))
	assert.Nil(t, apiError)

	describeResp, err := controller.DescribeSandbox(NewRequest(t, nil, nil, map[string]string{
		"sandboxID": createResp.Body.SandboxID,
	}, user))
	assert.Nil(t, err)
	AssertEndAt(t, beforeSet.Add(time.Duration(shorterSeconds)*time.Second), describeResp.Body.EndAt)

	sbx := GetSandbox(t, createResp.Body.SandboxID, client)
	require.NotNil(t, sbx.Spec.ShutdownTime)
	assert.Nil(t, sbx.Spec.PauseTime)
	assert.WithinDuration(t, beforeSet.Add(time.Duration(shorterSeconds)*time.Second), sbx.Spec.ShutdownTime.Time, 5*time.Second)
}

// TestResumeSandboxExtendOnlyPreventsStaleConnectTimeout verifies that after
// Resume sets a longer timeout, a subsequent updateConnectTimeout call with a
// shorter requested value does NOT shrink the deadline — the ExtendOnly
// policy (now the only post-Resume policy) preserves the longer timeout.
func TestResumeSandboxExtendOnlyPreventsStaleConnectTimeout(t *testing.T) {
	const (
		templateName          = "test-resume-sandbox-stale-connect-timeout"
		resumeTimeoutSeconds  = 900
		connectTimeoutSeconds = 300
	)
	controller, fc, teardown := Setup(t)
	defer teardown()
	user := adminTestUser()
	cleanup := CreateSandboxPool(t, controller, templateName, 1)
	createResp, apiErr := controller.CreateSandbox(NewRequest(t, nil, models.NewSandboxRequest{
		TemplateID: templateName,
		Timeout:    600,
		Metadata:   map[string]string{models.ExtensionKeySkipInitRuntime: v1alpha1.True},
	}, nil, user))
	require.Nil(t, apiErr)
	id := createResp.Body.SandboxID
	pauseSandboxHelper(t, controller, fc, id, false, false, user)

	req := NewRequest(t, nil, models.SetTimeoutRequest{TimeoutSeconds: resumeTimeoutSeconds}, map[string]string{"sandboxID": id}, user)
	ctx := req.Context()
	simulateSandboxUpdate(t, fc, id, func(sbx *v1alpha1.Sandbox) bool {
		return !sbx.Spec.Paused
	}, DoSetSandboxStatus(v1alpha1.SandboxRunning, metav1.ConditionFalse, metav1.ConditionTrue))
	beforeResume := time.Now()
	_, apiErr = controller.ResumeSandbox(req)
	require.Nil(t, apiErr)

	resumed := GetSandbox(t, id, fc)
	require.NotNil(t, resumed.Spec.ShutdownTime)
	assert.WithinDuration(t, beforeResume.Add(resumeTimeoutSeconds*time.Second), resumed.Spec.ShutdownTime.Time, 5*time.Second)
	view, apiErr := controller.getSandboxOfUser(ctx, id, claimedSandboxStates)
	require.Nil(t, apiErr)

	_, apiErr = controller.updateConnectTimeout(ctx, view, connectTimeoutSeconds, sandboxstate.Paused, false, resumed.Spec.ShutdownTime.Time)
	require.Nil(t, apiErr)
	retained := GetSandbox(t, id, fc)
	require.NotNil(t, retained.Spec.ShutdownTime)
	assert.True(t, retained.Spec.ShutdownTime.Equal(resumed.Spec.ShutdownTime), "a stale connect must not shorten the resumed deadline")
	deadline := retained.Spec.ShutdownTime.Time

	// A pause that wins after lookup owns the new retention deadline.
	paused := retained.DeepCopy()
	paused.Spec.Paused = true
	paused.Spec.ShutdownTime = &metav1.Time{Time: time.Now().Add(time.Minute).Truncate(time.Second)}
	require.NoError(t, fc.Update(t.Context(), paused))
	_, apiErr = controller.updateConnectTimeout(ctx, view, connectTimeoutSeconds, sandboxstate.Running, false, deadline)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusConflict, apiErr.Code)
	assert.True(t, GetSandbox(t, id, fc).Spec.ShutdownTime.Equal(paused.Spec.ShutdownTime))

	// The lookup succeeded, but the instance disappeared before renewal.
	cleanup()
	_, apiErr = controller.updateConnectTimeout(ctx, view, connectTimeoutSeconds, sandboxstate.Running, false, deadline)
	require.NotNil(t, apiErr)
	assert.Zero(t, apiErr.Code, "web defaults the HTTP status to 500 without rewriting the JSON code")
	assert.Contains(t, apiErr.Message, fmt.Sprintf("%q not found", retained.Name))
}
