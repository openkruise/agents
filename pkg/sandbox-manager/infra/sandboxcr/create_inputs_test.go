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
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/utils/timeout"
)

func TestApplyLifecycleOptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(750 * time.Millisecond)
		anchor := time.Now().UTC().Truncate(time.Second)
		inherited := timeout.Options{
			PauseTime:    anchor.Add(time.Hour),
			ShutdownTime: anchor.Add(2 * time.Hour),
		}
		pauseAfter, shutdownAfter := 2500*time.Millisecond, 4800*time.Millisecond
		for _, tt := range []struct {
			name     string
			options  infra.LifecycleOptions
			want     timeout.Options
			wantWake *v1alpha1.IngressTrafficRule
		}{
			{
				name: "inherit deadlines and clear wake",
				want: inherited,
			},
			{
				name:     "inherit deadlines and arm wake without a pause timeout",
				options:  infra.LifecycleOptions{WakeOnIngressTraffic: true},
				want:     inherited,
				wantWake: &v1alpha1.IngressTrafficRule{},
			},
			{
				name:    "empty offsets clear both deadlines",
				options: infra.LifecycleOptions{RelativeTimeout: &infra.SandboxTimeoutOffsets{}},
			},
			{
				name: "shutdown alone is relative to the start of the attempt",
				options: infra.LifecycleOptions{
					RelativeTimeout:      &infra.SandboxTimeoutOffsets{ShutdownAfter: &shutdownAfter},
					WakeOnIngressTraffic: true,
				},
				want:     timeout.Options{ShutdownTime: anchor.Add(5 * time.Second)},
				wantWake: &v1alpha1.IngressTrafficRule{},
			},
			{
				name: "shutdown is relative to the normalized pause deadline",
				options: infra.LifecycleOptions{
					RelativeTimeout:      &infra.SandboxTimeoutOffsets{PauseAfter: &pauseAfter, ShutdownAfter: &shutdownAfter},
					WakeOnIngressTraffic: true,
				},
				want: timeout.Options{
					PauseTime:    anchor.Add(3 * time.Second),
					ShutdownTime: anchor.Add(7 * time.Second),
				},
				wantWake: &v1alpha1.IngressTrafficRule{PauseTimeout: &metav1.Duration{Duration: pauseAfter}},
			},
		} {
			sbx := claim.NewSandbox(&v1alpha1.Sandbox{}, nil)
			sbx.SetTimeout(inherited)
			sbx.EnableWakeOnIngressTraffic(time.Minute)

			applyLifecycleOptions(sbx, tt.options)

			require.Equal(t, tt.want, sbx.GetTimeout(), tt.name)
			if tt.wantWake == nil {
				require.Nil(t, sbx.Spec.AutoPausePolicy, tt.name)
			} else {
				require.NotNil(t, sbx.Spec.AutoPausePolicy, tt.name)
				require.NotNil(t, sbx.Spec.AutoPausePolicy.Resume, tt.name)
				require.Equal(t, tt.wantWake, sbx.Spec.AutoPausePolicy.Resume.OnIngressTraffic, tt.name)
			}
		}
	})
}

func TestApplyLifecycleOptionsReanchorsEachAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		options := infra.LifecycleOptions{RelativeTimeout: &infra.SandboxTimeoutOffsets{
			PauseAfter: ptr.To(time.Minute), ShutdownAfter: ptr.To(time.Hour),
		}}
		first := claim.NewSandbox(&v1alpha1.Sandbox{}, nil)
		second := claim.NewSandbox(&v1alpha1.Sandbox{}, nil)
		applyLifecycleOptions(first, options)
		retryDelay := 5 * time.Second
		time.Sleep(retryDelay)
		applyLifecycleOptions(second, options)
		require.Equal(t, first.GetTimeout().PauseTime.Add(retryDelay), second.GetTimeout().PauseTime)
		require.Equal(t, first.GetTimeout().ShutdownTime.Add(retryDelay), second.GetTimeout().ShutdownTime)
	})
}

func TestValidateLifecycleTimeout(t *testing.T) {
	require.NoError(t, validateLifecycleTimeout(nil))
	for _, tt := range []struct {
		field   string
		offsets *infra.SandboxTimeoutOffsets
	}{
		{"pauseAfter", &infra.SandboxTimeoutOffsets{PauseAfter: ptr.To(-time.Second)}},
		{"shutdownAfter", &infra.SandboxTimeoutOffsets{ShutdownAfter: ptr.To(-time.Second)}},
	} {
		t.Run(tt.field, func(t *testing.T) {
			lifecycle := infra.LifecycleOptions{RelativeTimeout: tt.offsets}
			_, claimErr := (&Infra{}).claimOptions(t.Context(), infra.ClaimSandboxOptions{Lifecycle: lifecycle})
			_, cloneErr := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{
				User: "user", CheckPointID: "checkpoint", Lifecycle: lifecycle,
			})
			for _, err := range []error{claimErr, cloneErr} {
				require.Equal(t, managererrors.ErrorBadRequest, managererrors.GetErrCode(err))
				require.ErrorContains(t, err, tt.field+" must not be negative")
			}
		})
	}
}
