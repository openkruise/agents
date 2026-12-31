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
	"encoding/json"
	"fmt"
	"math"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

func withCSIMountCountLimit(t *testing.T, limit int) {
	t.Helper()
	orig := claim.CSIMountCountLimit
	claim.CSIMountCountLimit = limit
	t.Cleanup(func() { claim.CSIMountCountLimit = orig })
}

func csiMountOptionsWithCount(n int) *runtimeconfig.CSIMountOptions {
	return &runtimeconfig.CSIMountOptions{MountOptionList: make([]runtimeconfig.MountConfig, n)}
}

func csiMountConfigAnnotation(t *testing.T, n int) string {
	t.Helper()
	cfgs := make([]v1alpha1.CSIMountConfig, n)
	for i := range cfgs {
		cfgs[i] = v1alpha1.CSIMountConfig{
			PvName:    fmt.Sprintf("pv-%d", i),
			MountPath: fmt.Sprintf("/mnt/%d", i),
		}
	}
	raw, err := json.Marshal(cfgs)
	require.NoError(t, err)
	return string(raw)
}

func TestValidateAndInitClaimOptions_CSIMountLimit(t *testing.T) {
	base := claim.Options{
		User:        "test-user",
		Template:    "test-template",
		InitRuntime: &runtimeconfig.InitRuntimeOptions{},
	}

	tests := []struct {
		name      string
		limit     int
		mount     *runtimeconfig.CSIMountOptions
		wantError bool
	}{
		{name: "max int limit allows 11 mounts", limit: math.MaxInt, mount: csiMountOptionsWithCount(11)},
		{name: "limit 10 allows 10 mounts", limit: 10, mount: csiMountOptionsWithCount(10)},
		{name: "limit 10 rejects 11 mounts", limit: 10, mount: csiMountOptionsWithCount(11), wantError: true},
		{name: "nil CSIMount is unrestricted", limit: 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withCSIMountCountLimit(t, tt.limit)
			opts := base
			opts.CSIMount = tt.mount
			_, err := claim.ValidateAndInitClaimOptions(opts)
			if !tt.wantError {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, claim.CodeBadRequest, claim.GetErrCode(err))
		})
	}
}

func createTestMountVolume(t *testing.T, backend *Infra) {
	t.Helper()
	backend.StorageRegistry.RegisterProvider("test-driver", &storages.MountProvider{})
	require.NoError(t, backend.Cache.GetClient().Create(t.Context(), &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "test-volume"},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{Driver: "test-driver", VolumeHandle: "test-volume"},
		}},
	}))
}

func cloneTestMounts(t *testing.T, backend *Infra, count int) []infra.MountConfig {
	t.Helper()
	if count == 0 {
		return nil
	}
	createTestMountVolume(t, backend)
	mounts := make([]infra.MountConfig, 0, count)
	for index := range count {
		mounts = append(mounts, infra.MountConfig{VolumeID: "test-volume", MountPath: fmt.Sprintf("/mnt/data-%d", index)})
	}
	return mounts
}

func TestCloneSandbox_CSIMountLimit(t *testing.T) {
	withCSIMountCountLimit(t, 10)

	tests := []struct {
		name         string
		requestCount int
		annoRaw      string
		wantCreate   bool
		wantErr      string
		wantCode     managererrors.ErrorCode
	}{
		{
			name:         "request 11 rejected before create",
			requestCount: 11,
			wantErr:      "CSI mounts",
			wantCode:     managererrors.ErrorBadRequest,
		},
		{
			name:         "request 3 overrides checkpoint 11",
			requestCount: 3,
			annoRaw:      csiMountConfigAnnotation(t, 11),
			wantCreate:   true,
		},
		{
			name:    "unparsable checkpoint annotation rejected before create",
			annoRaw: "not-json",
			wantErr: "csi mount config",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{
				MaxClaimWorkers: 1,
				MaxCreateQPS:    1000,
			})
			const checkpointID = "csi-mnt-lim"
			var annotations map[string]string
			if tt.annoRaw != "" {
				annotations = map[string]string{v1alpha1.AnnotationCSIVolumeConfig: tt.annoRaw}
			}
			createCloneTestSource(t, fc, testInfra.Cache, newCloneTestTemplate(checkpointID), annotations)

			var created atomic.Int32
			origCreateSandbox := DefaultCreateSandbox
			DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
				created.Add(1)
				return nil, apierrors.NewBadRequest("sandbox create rejected")
			}
			t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

			sbx, _, err := testInfra.cloneSandbox(t.Context(), createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
				User:             "test-user",
				Source:           checkpointID,
				WaitReadyTimeout: 20 * time.Millisecond,
				CreateTimeout:    time.Second,
				Mounts:           cloneTestMounts(t, testInfra, tt.requestCount),
				UserNamespace:    "sandbox-system",
			}})
			require.Error(t, err)
			assert.Nil(t, sbx)
			if tt.wantCreate {
				assert.Equal(t, int32(1), created.Load(), "sandbox create should be attempted")
				assert.Contains(t, err.Error(), "sandbox create rejected")
				assert.NotContains(t, err.Error(), "CSI mounts")
				return
			}
			assert.Equal(t, int32(0), created.Load(), "sandbox create must not run")
			if tt.wantCode != "" {
				assert.Equal(t, tt.wantCode, managererrors.GetErrCode(err))
			}
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestCloneSandboxRestoredMountAuthorization(t *testing.T) {
	for _, tt := range []struct {
		name        string
		foreign     bool
		wantErr     string
		wantCode    managererrors.ErrorCode
		wantCreated bool
	}{
		{name: "restored shared volume passes", wantErr: "sandbox create rejected", wantCreated: true},
		{name: "restored foreign volume is rejected before create", foreign: true, wantErr: `volume "pv-foreign" not found`, wantCode: managererrors.ErrorBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{
				MaxClaimWorkers: 1,
				MaxCreateQPS:    1000,
			})
			const checkpointID = "restored-mount-auth"
			volumeID := "test-volume"
			createTestMountVolume(t, testInfra)
			if tt.foreign {
				volumeID = "pv-foreign"
				require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{Name: "pvc-foreign", Namespace: "other-team"},
					Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pv-foreign"},
					Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
				}))
				require.NoError(t, fc.Create(t.Context(), &corev1.PersistentVolume{
					ObjectMeta: metav1.ObjectMeta{Name: "pv-foreign"},
					Spec: corev1.PersistentVolumeSpec{
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{Driver: "test-driver", VolumeHandle: "pv-foreign"},
						},
						ClaimRef: &corev1.ObjectReference{Namespace: "other-team", Name: "pvc-foreign"},
					},
				}))
			}
			raw, err := json.Marshal([]v1alpha1.CSIMountConfig{{PvName: volumeID, MountPath: "/mnt/0"}})
			require.NoError(t, err)
			createCloneTestSource(t, fc, testInfra.Cache, newCloneTestTemplate(checkpointID), map[string]string{
				v1alpha1.AnnotationCSIVolumeConfig: string(raw),
			})

			var created atomic.Int32
			origCreateSandbox := DefaultCreateSandbox
			DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
				created.Add(1)
				return nil, apierrors.NewBadRequest("sandbox create rejected")
			}
			t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

			// No request mounts: the effective set is restored from the
			// checkpoint annotation and must be authorized against the caller's
			// team namespace before any create.
			_, _, err = testInfra.cloneSandbox(t.Context(), createOptions{CreateSandboxOptions: infra.CreateSandboxOptions{
				User:             "test-user",
				Source:           checkpointID,
				WaitReadyTimeout: 20 * time.Millisecond,
				CreateTimeout:    time.Second,
				UserNamespace:    "sandbox-system",
			}})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			if tt.wantCode != "" {
				assert.Equal(t, tt.wantCode, managererrors.GetErrCode(err))
			}
			if tt.wantCreated {
				assert.Equal(t, int32(1), created.Load(), "authorized restore must reach create")
			} else {
				assert.Zero(t, created.Load(), "denied restore must not reach create")
			}
		})
	}
}
