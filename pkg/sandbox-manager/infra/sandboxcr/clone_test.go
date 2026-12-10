/*
Copyright 2025.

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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandbox-manager/config"
	"github.com/openkruise/agents/pkg/sandbox-manager/consts"
	managererrors "github.com/openkruise/agents/pkg/sandbox-manager/errors"
	"github.com/openkruise/agents/pkg/sandbox-manager/infra"
	"github.com/openkruise/agents/pkg/sandboxid"
	"github.com/openkruise/agents/pkg/servers/e2b/models"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/runtime"
	utestutils "github.com/openkruise/agents/pkg/utils/testutils"
	testutils "github.com/openkruise/agents/test/utils"
)

func TestValidateAndInitCloneOptions(t *testing.T) {
	tests := []struct {
		name        string
		opts        infra.CloneSandboxOptions
		expectError string
		expectOpts  infra.CloneSandboxOptions
	}{
		{
			name: "valid options",
			opts: infra.CloneSandboxOptions{
				User:         "test-user",
				CheckPointID: "test-checkpoint",
			},
			expectOpts: infra.CloneSandboxOptions{
				User:             "test-user",
				CheckPointID:     "test-checkpoint",
				WaitReadyTimeout: 0, // will be set to default
			},
		},
		{
			name: "empty user",
			opts: infra.CloneSandboxOptions{
				CheckPointID: "test-checkpoint",
			},
			expectError: "user is required",
		},
		{
			name: "empty checkpoint id",
			opts: infra.CloneSandboxOptions{
				User: "test-user",
			},
			expectError: "checkpoint id is required",
		},
		{
			name: "custom wait ready timeout",
			opts: infra.CloneSandboxOptions{
				User:             "test-user",
				CheckPointID:     "test-checkpoint",
				WaitReadyTimeout: 60 * time.Second,
			},
			expectOpts: infra.CloneSandboxOptions{
				User:             "test-user",
				CheckPointID:     "test-checkpoint",
				WaitReadyTimeout: 60 * time.Second,
			},
		},
		{
			name: "both name and generateName",
			opts: infra.CloneSandboxOptions{
				User:         "test-user",
				CheckPointID: "test-checkpoint",
				Name:         "a",
				GenerateName: "b-",
			},
			expectError: "mutually exclusive",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := ValidateAndInitCloneOptions(tt.opts)
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expectOpts.User, result.User)
				assert.Equal(t, tt.expectOpts.CheckPointID, result.CheckPointID)
				if tt.opts.WaitReadyTimeout > 0 {
					assert.Equal(t, tt.expectOpts.WaitReadyTimeout, result.WaitReadyTimeout)
				}
			}
		})
	}
}

func TestValidateAndInitCloneOptions_ReserveFailedSandboxFor(t *testing.T) {
	tests := []struct {
		name        string
		opts        infra.CloneSandboxOptions
		expectFor   time.Duration
		expectInput bool // expects the returned pointer to be the same instance as input
	}{
		{
			name: "unset defaults to DefaultReserveFailedSandboxFor",
			opts: infra.CloneSandboxOptions{
				User:         "test-user",
				CheckPointID: "test-checkpoint",
			},
			expectFor: consts.ReserveFailedSandboxNever,
		},
		{
			name: "explicit never deletes immediately",
			opts: infra.CloneSandboxOptions{
				User:                    "test-user",
				CheckPointID:            "test-checkpoint",
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxNever),
			},
			expectFor:   consts.ReserveFailedSandboxNever,
			expectInput: true,
		},
		{
			name: "explicit finite reserve",
			opts: infra.CloneSandboxOptions{
				User:                    "test-user",
				CheckPointID:            "test-checkpoint",
				ReserveFailedSandboxFor: ptr.To(90 * time.Minute),
			},
			expectFor:   90 * time.Minute,
			expectInput: true,
		},
		{
			name: "explicit forever reserve",
			opts: infra.CloneSandboxOptions{
				User:                    "test-user",
				CheckPointID:            "test-checkpoint",
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxForever),
			},
			expectFor:   consts.ReserveFailedSandboxForever,
			expectInput: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateAndInitCloneOptions(tt.opts)
			require.NoError(t, err)
			require.NotNil(t, got.ReserveFailedSandboxFor)
			assert.Equal(t, tt.expectFor, *got.ReserveFailedSandboxFor)
			if tt.expectInput {
				assert.Same(t, tt.opts.ReserveFailedSandboxFor, got.ReserveFailedSandboxFor)
			}
		})
	}
}

func TestValidateAndInitCheckpointOptions(t *testing.T) {
	tests := []struct {
		name       string
		opts       infra.CreateCheckpointOptions
		expectOpts infra.CreateCheckpointOptions
	}{
		{
			name:       "default timeout",
			opts:       infra.CreateCheckpointOptions{},
			expectOpts: infra.CreateCheckpointOptions{WaitSuccessTimeout: consts.DefaultWaitCheckpointTimeout},
		},
		{
			name: "custom timeout",
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 60 * time.Second,
			},
			expectOpts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 60 * time.Second,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ValidateAndInitCheckpointOptions(tt.opts)
			assert.Equal(t, tt.expectOpts.WaitSuccessTimeout, result.WaitSuccessTimeout)
		})
	}
}

func TestNewSandboxFromTemplate_DeepCopiesTemplate(t *testing.T) {
	tests := []struct {
		name          string
		mutate        func(*Sandbox)
		verifyInitial func(*testing.T, *v1alpha1.SandboxTemplate)
	}{
		{
			name: "pod template labels are decoupled from source template",
			mutate: func(sbx *Sandbox) {
				sbx.SetPodLabels(map[string]string{"mutated": "true"})
				sbx.SetImage("nginx:new")
			},
			verifyInitial: func(t *testing.T, tmpl *v1alpha1.SandboxTemplate) {
				require.NotNil(t, tmpl.Spec.Template)
				assert.Equal(t, map[string]string{"origin": "true"}, tmpl.Spec.Template.Labels)
				require.Len(t, tmpl.Spec.Template.Spec.Containers, 1)
				assert.Equal(t, "nginx:old", tmpl.Spec.Template.Spec.Containers[0].Image)
			},
		},
		{
			name: "volume claim templates are decoupled from source template",
			mutate: func(sbx *Sandbox) {
				sbx.Spec.VolumeClaimTemplates[0].Name = "mutated-pvc"
			},
			verifyInitial: func(t *testing.T, tmpl *v1alpha1.SandboxTemplate) {
				require.Len(t, tmpl.Spec.VolumeClaimTemplates, 1)
				assert.Equal(t, "data", tmpl.Spec.VolumeClaimTemplates[0].Name)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl := &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "checkpoint-template",
					Namespace: "default",
				},
				Spec: v1alpha1.SandboxTemplateSpec{
					Template: &corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{
							Labels: map[string]string{"origin": "true"},
						},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:  "runtime",
									Image: "nginx:old",
								},
							},
						},
					},
					VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
						{
							ObjectMeta: metav1.ObjectMeta{Name: "data"},
						},
					},
				},
			}

			sbx, err := newSandboxFromTemplate(infra.CloneSandboxOptions{
				User:         "test-user",
				CheckPointID: "checkpoint-template",
			}, tmpl, nil)
			require.NoError(t, err)
			tt.mutate(sbx)
			tt.verifyInitial(t, tmpl)
		})
	}
}

func TestNewSandboxFromTemplate_NamingAndClaimIsolation(t *testing.T) {
	tmpl := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "checkpoint-template",
			Namespace: "default",
		},
		Spec: v1alpha1.SandboxTemplateSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "main", Image: "nginx"},
					},
				},
			},
		},
	}

	tests := []struct {
		name               string
		opts               infra.CloneSandboxOptions
		expectName         string
		expectGenerateName string
	}{
		{
			name: "explicit name",
			opts: infra.CloneSandboxOptions{
				User:               "test-user",
				CheckPointID:       "checkpoint-template",
				Name:               "my-sbx",
				ControlPlaneSource: v1alpha1.SandboxSourceE2B,
			},
			expectName:         "my-sbx",
			expectGenerateName: "",
		},
		{
			name: "explicit generateName",
			opts: infra.CloneSandboxOptions{
				User:               "test-user",
				CheckPointID:       "checkpoint-template",
				GenerateName:       "pool-",
				ControlPlaneSource: v1alpha1.SandboxSourceK8s,
			},
			expectName:         "",
			expectGenerateName: "pool-",
		},
		{
			name: "default fallback",
			opts: infra.CloneSandboxOptions{
				User:         "test-user",
				CheckPointID: "checkpoint-template",
			},
			expectName:         "",
			expectGenerateName: "checkpoint-template-",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts.Modifier = func(sbx claim.Handle) error {
				sbx.SetAnnotations(map[string]string{"user.example/key": "keep"})
				sbx.SetLabels(map[string]string{v1alpha1.LabelSandboxSource: "forged", v1alpha1.LabelSandboxClaimMethod: v1alpha1.ClaimMethodHotStart})
				return nil
			}
			sbx, err := newSandboxFromTemplate(tt.opts, tmpl, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.expectName, sbx.GetName())
			assert.Equal(t, tt.expectGenerateName, sbx.GetGenerateName())
			wantSource := v1alpha1.SandboxSourceK8s
			if tt.opts.ControlPlaneSource == v1alpha1.SandboxSourceE2B {
				wantSource = v1alpha1.SandboxSourceE2B
			}
			assert.Equal(t, wantSource, sbx.Labels[v1alpha1.LabelSandboxSource])
			assert.NotContains(t, sbx.Labels, v1alpha1.LabelSandboxClaimMethod)
			assert.Equal(t, "keep", sbx.Annotations["user.example/key"])
		})
	}
}

// TestNewSandboxFromTemplate_StripsPodIdentityLabels verifies that
// controller-owned pod identity labels inherited from the checkpointed
// template do not reach the cloned Sandbox. Older servers persisted an
// unresolved (empty) sandbox name there on clone, and replaying it would leave
// the new Pod pointing at the source sandbox's identity.
func TestNewSandboxFromTemplate_StripsPodIdentityLabels(t *testing.T) {
	tests := []struct {
		name           string
		templateLabels map[string]string
		expectLabels   map[string]string
	}{
		{
			name: "identity labels stripped and user labels kept",
			templateLabels: map[string]string{
				"app":                     "keep",
				v1alpha1.LabelSandboxName: "",
				v1alpha1.LabelSandboxUID:  "stale-uid",
			},
			expectLabels: map[string]string{"app": "keep"},
		},
		{
			name:           "no labels stays nil",
			templateLabels: nil,
			expectLabels:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl := &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-template", Namespace: "default"},
				Spec: v1alpha1.SandboxTemplateSpec{
					Template: &corev1.PodTemplateSpec{
						ObjectMeta: metav1.ObjectMeta{Labels: tt.templateLabels},
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
						},
					},
				},
			}

			sbx, err := newSandboxFromTemplate(infra.CloneSandboxOptions{
				User:         "test-user",
				CheckPointID: "checkpoint-template",
			}, tmpl, nil)
			require.NoError(t, err)

			require.NotNil(t, sbx.Spec.Template)
			assert.Equal(t, tt.expectLabels, sbx.Spec.Template.Labels)
			// The caller's template must not be mutated: it may be shared through
			// the cache and still legitimately describe the checkpointed sandbox.
			assert.Equal(t, tt.templateLabels, tmpl.Spec.Template.Labels)
		})
	}
}

func TestNewSandboxFromTemplate_StampsCloneLockString(t *testing.T) {
	tmpl := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "checkpoint-template",
			Namespace: "default",
		},
		Spec: v1alpha1.SandboxTemplateSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "runtime",
							Image: "nginx:old",
						},
					},
				},
			},
		},
	}

	sbx, err := newSandboxFromTemplate(infra.CloneSandboxOptions{
		User:       "user-1",
		LockString: "lock-1",
	}, tmpl, nil)
	require.NoError(t, err)

	require.NotNil(t, sbx.Annotations)
	assert.Equal(t, "user-1", sbx.Annotations[v1alpha1.AnnotationOwner])
	assert.Equal(t, "lock-1", sbx.Annotations[v1alpha1.AnnotationLock])
}

// TestNewSandboxFromTemplate_CarriesPauseConfiguration verifies that the pause
// configuration recorded on the SandboxTemplate reaches the cloned Sandbox.
// Dropping it would silently produce a clone that never auto-pauses even though
// its checkpoint source did, and nothing else in the clone path restores it.
func TestNewSandboxFromTemplate_CarriesPauseConfiguration(t *testing.T) {
	tests := []struct {
		name string
		spec v1alpha1.SandboxTemplateSpec
	}{
		{
			name: "full pause configuration",
			spec: v1alpha1.SandboxTemplateSpec{
				PauseStrategy: &v1alpha1.PauseStrategy{
					Type: v1alpha1.PauseStrategyHibernate,
					HibernateStrategy: &v1alpha1.HibernateStrategy{
						Type: v1alpha1.HibernateStrategySnapshot,
					},
				},
				Probes: []v1alpha1.Probe{
					{
						Name: "Active",
						Probe: corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								Exec: &corev1.ExecAction{Command: []string{"/bin/check-active"}},
							},
							PeriodSeconds: 30,
						},
					},
					{
						Name: "Cron",
						Probe: corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								Exec: &corev1.ExecAction{Command: []string{"/bin/next-job"}},
							},
							PeriodSeconds: 60,
						},
					},
				},
				AutoPausePolicy: &v1alpha1.AutoPausePolicy{
					Pause: &v1alpha1.PausePolicy{
						WhenProbedIdleState: &v1alpha1.ProbedIdleStateRule{
							Probe:             "Active",
							MessageRegex:      "^inactive$",
							ThresholdDuration: &metav1.Duration{Duration: 10 * time.Minute},
						},
					},
					Resume: &v1alpha1.ResumePolicy{
						WhenProbedScheduleTime: &v1alpha1.ProbedScheduleTimeRule{
							Probe:      "Cron",
							TimeFormat: "unix",
							LeadTime:   &metav1.Duration{Duration: time.Minute},
						},
					},
				},
			},
		},
		{
			name: "probes without a policy",
			spec: v1alpha1.SandboxTemplateSpec{
				Probes: []v1alpha1.Probe{{Name: "Active"}},
			},
		},
		{
			name: "no pause configuration at all",
			spec: v1alpha1.SandboxTemplateSpec{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := *tt.spec.DeepCopy()
			spec.Template = &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "nginx"}},
				},
			}
			tmpl := &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: "cp-1", Namespace: "default"},
				Spec:       spec,
			}

			sbx, err := newSandboxFromTemplate(infra.CloneSandboxOptions{
				User:         "test-user",
				CheckPointID: "cp-1",
			}, tmpl, nil)
			require.NoError(t, err)

			assert.Equal(t, tt.spec.PauseStrategy, sbx.Spec.PauseStrategy)
			assert.Equal(t, tt.spec.Probes, sbx.Spec.Probes)
			assert.Equal(t, tt.spec.AutoPausePolicy, sbx.Spec.AutoPausePolicy)
		})
	}
}

// TestPrepareSandboxFromCheckpoint_CSIMountConfigPrecedence verifies that a
// request-supplied CSI mount config (opts.CSIMount.MountOptionListRaw) overrides
// the csi-volume-config annotation restored from the checkpoint, while an absent
// or empty request config leaves the checkpoint-restored annotation untouched.
func TestPrepareSandboxFromCheckpoint_CSIMountConfigPrecedence(t *testing.T) {
	const (
		checkpointCSIConfig = `[{"pvName":"oss-pv","mountPath":"/oss-data/sub3","subPath":"read-write-01"}]`
		userCSIConfig       = `[{"pvName":"oss-pv","mountPath":"/oss-data/sub3","subPath":"read-write-01","attributes":{"credentialProviderName":"oss-rw"}}]`
	)

	tmpl := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-1", Namespace: "default"},
		Spec: v1alpha1.SandboxTemplateSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "test-image"}},
				},
			},
		},
	}

	tests := []struct {
		name              string
		csiMount          *config.CSIMountOptions
		checkpointCSIAnno string
		expectCSIAnno     string
		injectClaimMethod bool
	}{
		{
			name:              "custom post-processing must not turn Clone into a pool claim",
			injectClaimMethod: true,
		},
		{
			name:              "user-provided csi mount config overrides checkpoint",
			csiMount:          &config.CSIMountOptions{MountOptionListRaw: userCSIConfig},
			checkpointCSIAnno: checkpointCSIConfig,
			expectCSIAnno:     userCSIConfig,
		},
		{
			name:              "no user csi mount config keeps checkpoint",
			csiMount:          nil,
			checkpointCSIAnno: checkpointCSIConfig,
			expectCSIAnno:     checkpointCSIConfig,
		},
		{
			name:              "empty user raw keeps checkpoint",
			csiMount:          &config.CSIMountOptions{MountOptionListRaw: ""},
			checkpointCSIAnno: checkpointCSIConfig,
			expectCSIAnno:     checkpointCSIConfig,
		},
		{
			name:              "user-provided csi mount config with no checkpoint annotation",
			csiMount:          &config.CSIMountOptions{MountOptionListRaw: userCSIConfig},
			checkpointCSIAnno: "",
			expectCSIAnno:     userCSIConfig,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cp := &v1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: "cp-1", Namespace: "default"},
			}
			cp.Annotations = map[string]string{}
			if tt.checkpointCSIAnno != "" {
				cp.Annotations[v1alpha1.AnnotationCSIVolumeConfig] = tt.checkpointCSIAnno
			}
			if tt.injectClaimMethod {
				original := DefaultPostProcessClonedSandbox
				DefaultPostProcessClonedSandbox = func(sbx *v1alpha1.Sandbox) {
					sbx.Labels[v1alpha1.LabelSandboxClaimMethod] = v1alpha1.ClaimMethodHotStart
					sbx.Annotations["user.example/key"] = "keep"
				}
				t.Cleanup(func() { DefaultPostProcessClonedSandbox = original })
			}

			opts := infra.CloneSandboxOptions{
				User:         "test-user",
				CheckPointID: "cp-1",
				CSIMount:     tt.csiMount,
			}

			sbx, _, err := prepareSandboxFromCheckpoint(t.Context(), opts, tmpl, cp, nil)
			require.NoError(t, err)
			require.NotNil(t, sbx)
			assert.Equal(t, tt.expectCSIAnno, sbx.GetAnnotations()[v1alpha1.AnnotationCSIVolumeConfig])
			assert.NotContains(t, sbx.Labels, v1alpha1.LabelSandboxClaimMethod)
			if tt.injectClaimMethod {
				assert.Equal(t, "keep", sbx.Annotations["user.example/key"])
			}
		})
	}
}

func TestPrepareSandboxFromCheckpoint_JWTAuthMerge(t *testing.T) {
	tmpl := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-jwt", Namespace: "default"},
		Spec: v1alpha1.SandboxTemplateSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test-image"}}},
			},
		},
	}

	tests := []struct {
		name              string
		checkpointSetting *string
		requestSetting    *string
		expectSetting     *string
	}{
		{name: "both unset"},
		{name: "request explicitly disables", requestSetting: ptr.To(v1alpha1.False), expectSetting: ptr.To(v1alpha1.False)},
		{name: "request enables", requestSetting: ptr.To(v1alpha1.True), expectSetting: ptr.To(v1alpha1.True)},
		{name: "checkpoint disables", checkpointSetting: ptr.To(v1alpha1.False), expectSetting: ptr.To(v1alpha1.False)},
		{name: "request strengthens disabled checkpoint", checkpointSetting: ptr.To(v1alpha1.False), requestSetting: ptr.To(v1alpha1.True), expectSetting: ptr.To(v1alpha1.True)},
		{name: "inherits enabled checkpoint", checkpointSetting: ptr.To(v1alpha1.True), expectSetting: ptr.To(v1alpha1.True)},
		{name: "request keeps enabled checkpoint", checkpointSetting: ptr.To(v1alpha1.True), requestSetting: ptr.To(v1alpha1.True), expectSetting: ptr.To(v1alpha1.True)},
		{name: "request disables enabled checkpoint", checkpointSetting: ptr.To(v1alpha1.True), requestSetting: ptr.To(v1alpha1.False), expectSetting: ptr.To(v1alpha1.False)},
		{name: "non-standard request value is preserved", requestSetting: ptr.To("True"), expectSetting: ptr.To("True")},
		{name: "non-standard checkpoint value is inherited", checkpointSetting: ptr.To("1"), expectSetting: ptr.To("1")},
		{name: "non-standard request overrides enabled checkpoint", checkpointSetting: ptr.To(v1alpha1.True), requestSetting: ptr.To("True"), expectSetting: ptr.To("True")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cp := &v1alpha1.Checkpoint{ObjectMeta: metav1.ObjectMeta{Name: "cp-jwt", Namespace: "default"}}
			if tt.checkpointSetting != nil {
				cp.Annotations = map[string]string{identity.AnnotationEnableJwtAuth: *tt.checkpointSetting}
			}
			opts := infra.CloneSandboxOptions{User: "test-user", CheckPointID: "cp-jwt"}
			if tt.requestSetting != nil {
				opts.Modifier = func(sbx claim.Handle) error {
					annotations := sbx.GetAnnotations()
					annotations[identity.AnnotationEnableJwtAuth] = *tt.requestSetting
					sbx.SetAnnotations(annotations)
					return nil
				}
			}

			sbx, _, err := prepareSandboxFromCheckpoint(t.Context(), opts, tmpl, cp, nil)
			require.NoError(t, err)
			value, present := sbx.GetAnnotations()[identity.AnnotationEnableJwtAuth]
			if tt.expectSetting == nil {
				assert.False(t, present)
				return
			}
			assert.True(t, present)
			assert.Equal(t, *tt.expectSetting, value)
		})
	}
}

func TestPrepareSandboxFromCheckpoint_TokenRotation(t *testing.T) {
	tmpl := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-token", Namespace: "default"},
		Spec: v1alpha1.SandboxTemplateSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test-image"}}},
			},
		},
	}

	tests := []struct {
		name           string
		checkpointInit string
		expectInit     bool
		expectEnvVars  map[string]string
	}{
		{
			name:           "rotates source token and keeps env vars",
			checkpointInit: `{"envVars":{"FOO":"bar"},"accessToken":"source-token"}`,
			expectInit:     true,
			expectEnvVars:  map[string]string{"FOO": "bar"},
		},
		{
			name:           "mints token when checkpoint init has none",
			checkpointInit: `{}`,
			expectInit:     true,
		},
		{
			name:           "no init annotation keeps clone uninitiated",
			checkpointInit: "",
			expectInit:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cp := &v1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: "cp-token", Namespace: "default"},
			}
			if tt.checkpointInit != "" {
				cp.Annotations = map[string]string{v1alpha1.AnnotationInitRuntimeRequest: tt.checkpointInit}
			}
			opts := infra.CloneSandboxOptions{User: "test-user", CheckPointID: "cp-token"}

			sbx, initRuntimeOpts, err := prepareSandboxFromCheckpoint(t.Context(), opts, tmpl, cp, nil)
			require.NoError(t, err)
			require.NotNil(t, sbx)

			if !tt.expectInit {
				assert.Nil(t, initRuntimeOpts)
				// Without an init request the clone skips /init, but it still gets
				// an independent gateway credential minted at preparation time.
				assert.NotEmpty(t, sbx.GetAnnotations()[v1alpha1.AnnotationRuntimeAccessToken])
				assert.NotContains(t, sbx.GetAnnotations(), v1alpha1.AnnotationInitRuntimeRequest)
				return
			}

			require.NotNil(t, initRuntimeOpts)
			token := sbx.GetAnnotations()[v1alpha1.AnnotationRuntimeAccessToken]
			assert.NotEmpty(t, token)
			assert.NotEqual(t, "source-token", token)
			assert.Equal(t, token, initRuntimeOpts.AccessToken)

			var persisted config.InitRuntimeOptions
			require.NoError(t, json.Unmarshal([]byte(sbx.GetAnnotations()[v1alpha1.AnnotationInitRuntimeRequest]), &persisted))
			assert.Equal(t, token, persisted.AccessToken)
			assert.Equal(t, tt.expectEnvVars, persisted.EnvVars)

			// The checkpoint itself must keep the source token untouched.
			assert.Equal(t, tt.checkpointInit, cp.Annotations[v1alpha1.AnnotationInitRuntimeRequest])

			// A later resume/recreate cycle reads the persisted annotation and
			// must re-init with the rotated token; the resume caller opts into
			// ReInit itself, the parser stays policy-free.
			resumed, err := runtime.GetInitRuntimeRequest(sbx.Sandbox)
			require.NoError(t, err)
			require.NotNil(t, resumed)
			assert.False(t, resumed.ReInit)
			assert.Equal(t, token, resumed.AccessToken)
		})
	}
}

func TestFindCheckpointAndTemplateById_NamespaceScoped(t *testing.T) {
	objects := []client.Object{
		&v1alpha1.SandboxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "cp-a", Namespace: "team-a"},
		},
		&v1alpha1.SandboxTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "cp-b", Namespace: "team-b"},
		},
		&v1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Name: "cp-a", Namespace: "team-a"},
			Status:     v1alpha1.CheckpointStatus{CheckpointId: "shared-checkpoint-id"},
		},
		&v1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{Name: "cp-b", Namespace: "team-b"},
			Status:     v1alpha1.CheckpointStatus{CheckpointId: "shared-checkpoint-id"},
		},
	}
	cache, _, err := cachetest.NewTestCache(t, objects...)
	require.NoError(t, err)

	tmpl, cp, _, err := findCheckpointAndTemplateByID(t.Context(), infra.CloneSandboxOptions{
		Namespace:          "team-b",
		CheckPointID:       "shared-checkpoint-id",
		SkipWaitCheckpoint: true,
	}, cache, CloneAttemptMetrics{})
	require.NoError(t, err)
	assert.Equal(t, "team-b", cp.Namespace)
	assert.Equal(t, "cp-b", cp.Name)
	assert.Equal(t, "team-b", tmpl.Namespace)
	assert.Equal(t, "cp-b", tmpl.Name)
}

func TestCloneSandboxRejectsInternalForkCheckpointBeforeTemplateLookup(t *testing.T) {
	tests := []struct {
		name      string
		allowFork bool
		code      managererrors.ErrorCode
	}{
		{name: "public clone rejects fork checkpoint", code: managererrors.ErrorBadRequest},
		{name: "fork clone continues to template lookup", allowFork: true, code: managererrors.ErrorUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const checkpointID = "internal-fork-checkpoint"
			cp := &v1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{
					Name:      checkpointID,
					Namespace: "default",
					Labels:    map[string]string{v1alpha1.CheckpointLabelFork: v1alpha1.True},
				},
				Status: v1alpha1.CheckpointStatus{CheckpointId: checkpointID},
			}
			cache, _, err := cachetest.NewTestCache(t, cp)
			require.NoError(t, err)

			_, _, err = CloneSandbox(t.Context(), infra.CloneSandboxOptions{
				Namespace:           "default",
				User:                "test-user",
				CheckPointID:        checkpointID,
				SkipWaitCheckpoint:  true,
				AllowForkCheckpoint: tt.allowFork,
			}, cache)

			require.Error(t, err)
			if tt.code == managererrors.ErrorUnknown {
				assert.Equal(t, managererrors.ErrorUnknown, managererrors.GetErrCode(err))
				assert.Contains(t, err.Error(), "not found")
				return
			}
			assert.Equal(t, tt.code, managererrors.GetErrCode(err))
			assert.Contains(t, err.Error(), "is internal")
		})
	}
}

func createCloneTestCheckpoint(t *testing.T, c client.Client, cache infracache.Provider, checkpointID string) {
	t.Helper()
	sbt := &v1alpha1.SandboxTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: checkpointID, Namespace: "default"},
		Spec: v1alpha1.SandboxTemplateSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "test-image"}},
				},
			},
		},
	}
	require.NoError(t, c.Create(t.Context(), sbt))

	cp := &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      checkpointID,
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.LabelSandboxTemplate: checkpointID,
			},
		},
		Status: v1alpha1.CheckpointStatus{CheckpointId: checkpointID},
	}
	require.NoError(t, c.Create(t.Context(), cp))
	require.Eventually(t, func() bool {
		_, err := cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: checkpointID})
		return err == nil
	}, time.Second, 10*time.Millisecond)
}

func TestCloneSandboxMemoryPersistenceIsPersistedPerCreate(t *testing.T) {
	testInfra, fc := NewTestInfra(t)
	const checkpointID = "memory-persistence-clone"
	createCloneTestCheckpoint(t, fc, testInfra.Cache, checkpointID)

	sourceContents := []string{"filesystem", "memory", "memory", "ip"}
	template := &v1alpha1.SandboxTemplate{}
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: checkpointID}, template))
	template.Spec.PersistentContents = sourceContents
	require.NoError(t, fc.Update(t.Context(), template))
	require.Eventually(t, func() bool {
		observed := &v1alpha1.SandboxTemplate{}
		err := testInfra.Cache.GetClient().Get(t.Context(), types.NamespacedName{Namespace: "default", Name: checkpointID}, observed)
		return err == nil && assert.ObjectsAreEqual(sourceContents, observed.Spec.PersistentContents)
	}, time.Second, 10*time.Millisecond)

	origCreateSandbox := DefaultCreateSandbox
	DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		markSandboxReadyForTest(t, ctx, c, created, "1.2.3.4")
		return created, nil
	}
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	cloned, _, err := testInfra.CloneSandbox(t.Context(), infra.CloneSandboxOptions{
		User:              "test-user",
		CheckPointID:      checkpointID,
		Name:              "clone-memory-persistence",
		CloneTimeout:      time.Second,
		WaitReadyTimeout:  time.Second,
		MemoryPersistence: ptr.To(false),
	})
	require.NoError(t, err)
	require.NotNil(t, cloned)

	persisted := &v1alpha1.Sandbox{}
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: cloned.GetName()}, persisted))
	assert.Equal(t, []string{"filesystem", "ip"}, persisted.Spec.PersistentContents)

	storedTemplate := &v1alpha1.SandboxTemplate{}
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: checkpointID}, storedTemplate))
	assert.Equal(t, sourceContents, storedTemplate.Spec.PersistentContents)
}

// admissionQuotaTracker is the shared claim/clone admission recorder: it
// enforces a capacity limit and keeps ordered acquire/release events.
type admissionQuotaTracker struct {
	t        *testing.T
	limit    int
	mu       sync.Mutex
	held     map[string]struct{}
	acquires []string
	releases []string
	events   []string
}

func newAdmissionQuotaTracker(t *testing.T, limit int) *admissionQuotaTracker {
	t.Helper()
	return &admissionQuotaTracker{
		t:     t,
		limit: limit,
		held:  map[string]struct{}{},
	}
}

func (q *admissionQuotaTracker) admission() *infra.SandboxAdmission {
	return &infra.SandboxAdmission{
		Acquire: q.acquire,
		Release: q.release,
	}
}

func (q *admissionQuotaTracker) acquire(ctx context.Context, lockString string, _ infra.SandboxResource) error {
	q.t.Helper()

	q.mu.Lock()
	defer q.mu.Unlock()

	require.NotEmpty(q.t, lockString)
	q.acquires = append(q.acquires, lockString)
	q.events = append(q.events, "acquire:"+lockString)
	if _, exists := q.held[lockString]; exists {
		q.t.Fatalf("duplicate admission acquire for %q", lockString)
	}
	if len(q.held) >= q.limit {
		return managererrors.NewError(managererrors.ErrorQuotaExceeded, "api-key quota exceeded")
	}
	q.held[lockString] = struct{}{}
	return nil
}

func (q *admissionQuotaTracker) release(ctx context.Context, lockString string) error {
	q.t.Helper()

	assertShortQuotaReleaseDeadline(q.t, ctx)

	q.mu.Lock()
	defer q.mu.Unlock()

	q.releases = append(q.releases, lockString)
	q.events = append(q.events, "release:"+lockString)
	if _, exists := q.held[lockString]; !exists {
		q.t.Fatalf("release called for unheld lockString %q", lockString)
	}
	delete(q.held, lockString)
	return nil
}

func (q *admissionQuotaTracker) acquireCalls() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.acquires...)
}

func (q *admissionQuotaTracker) releaseCalls() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.releases...)
}

func (q *admissionQuotaTracker) eventsSnapshot() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.events...)
}

func (q *admissionQuotaTracker) heldLockStrings() []string {
	q.mu.Lock()
	defer q.mu.Unlock()

	locks := make([]string, 0, len(q.held))
	for lockString := range q.held {
		locks = append(locks, lockString)
	}
	return locks
}

func (q *admissionQuotaTracker) liveCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.held)
}

func TestCloneSandbox_AdmissionReceivesPreparedResource(t *testing.T) {
	tests := []struct {
		name       string
		modifier   func(claim.Handle) error
		wantReqCPU int64
		wantLimCPU int64
	}{
		{
			name: "clone admission sees modifier-updated cpu limit",
			modifier: func(sbx claim.Handle) error {
				return claim.SetResources(sbx.(*Sandbox).Sandbox, nil, corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("2"),
				})
			},
			wantReqCPU: 500,
			wantLimCPU: 2000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{
				MaxClaimWorkers: 1,
				MaxCreateQPS:    1000,
			})
			checkpointID := "clone-admission-resource"
			sbt := &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: checkpointID, Namespace: "default"},
				Spec: v1alpha1.SandboxTemplateSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{
								Name:  "main",
								Image: "test-image",
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("500m"),
									},
									Limits: corev1.ResourceList{
										corev1.ResourceCPU: resource.MustParse("1000m"),
									},
								},
							}},
						},
					},
				},
			}
			require.NoError(t, fc.Create(t.Context(), sbt))
			cp := &v1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{
					Name:      checkpointID,
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxTemplate: checkpointID,
					},
				},
				Status: v1alpha1.CheckpointStatus{CheckpointId: checkpointID},
			}
			require.NoError(t, fc.Create(t.Context(), cp))
			require.Eventually(t, func() bool {
				_, err := testInfra.Cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: checkpointID})
				return err == nil
			}, time.Second, 10*time.Millisecond)

			origCreateSandbox := DefaultCreateSandbox
			DefaultCreateSandbox = func(context.Context, *v1alpha1.Sandbox, client.Client) (*v1alpha1.Sandbox, error) {
				return nil, apierrors.NewBadRequest("sandbox create rejected")
			}
			t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

			recorder := &resourceRecordingAdmission{}
			opts, err := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{
				User:                    "test-user",
				CheckPointID:            checkpointID,
				WaitReadyTimeout:        20 * time.Millisecond,
				CloneTimeout:            time.Second,
				Modifier:                tt.modifier,
				Admission:               recorder.admission(),
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxNever),
			})
			require.NoError(t, err)

			sbx, _, err := testInfra.CloneSandbox(t.Context(), opts)
			require.Error(t, err)
			assert.Nil(t, sbx)
			assert.Contains(t, err.Error(), "sandbox create rejected")
			require.Len(t, recorder.resources, 1)
			assert.Equal(t, tt.wantReqCPU, recorder.resources[0].Requests.CPUMilli)
			assert.Equal(t, tt.wantLimCPU, recorder.resources[0].Limits.CPUMilli)
		})
	}
}

func TestCloneSandbox_AdmissionQuotaExceededIsTerminalBeforeCreate(t *testing.T) {
	testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{
		MaxClaimWorkers: 1,
		MaxCreateQPS:    1000,
	})
	checkpointID := "clone-admission-terminal"
	createCloneTestCheckpoint(t, fc, testInfra.Cache, checkpointID)

	origCreateSandbox := DefaultCreateSandbox
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	limiter := rate.NewLimiter(rate.Every(time.Hour), 1)
	createCalls := 0
	DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		createCalls++
		t.Fatalf("DefaultCreateSandbox should not be called when admission rejects before create")
		return nil, nil
	}

	quota := newAdmissionQuotaTracker(t, 0)
	opts, err := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{
		User:                    "test-user",
		CheckPointID:            checkpointID,
		WaitReadyTimeout:        20 * time.Millisecond,
		CloneTimeout:            time.Second,
		CreateLimiter:           limiter,
		Admission:               quota.admission(),
		ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxNever),
	})
	require.NoError(t, err)

	sbx, _, err := testInfra.CloneSandbox(t.Context(), opts)
	require.Error(t, err)
	assert.Nil(t, sbx)
	assert.Equal(t, managererrors.ErrorQuotaExceeded, managererrors.GetErrCode(err))
	assert.Zero(t, createCalls)
	assert.Len(t, quota.acquireCalls(), 1)
	assert.Empty(t, quota.releaseCalls())
	assert.True(t, limiter.Allow(), "quota rejection must not consume create limiter capacity")
}

func TestInfraCloneSandbox_ModifierErrorStopsBeforeCreate(t *testing.T) {
	const expectError = "modifier rejected clone"
	testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{})
	const checkpointID = "modifier-error-clone"
	createCloneTestCheckpoint(t, fc, testInfra.Cache, checkpointID)

	origCreateSandbox := DefaultCreateSandbox
	createCalls := 0
	DefaultCreateSandbox = func(context.Context, *v1alpha1.Sandbox, client.Client) (*v1alpha1.Sandbox, error) {
		createCalls++
		return nil, errors.New("unexpected sandbox create")
	}
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	modifierErr := claim.NoAvailableError(checkpointID, expectError)
	modifierCalls := 0
	admissionCalls := 0
	cloned, metrics, err := testInfra.CloneSandbox(t.Context(), infra.CloneSandboxOptions{
		User:         "test-user",
		CheckPointID: checkpointID,
		CloneTimeout: time.Second,
		Modifier: func(claim.Handle) error {
			modifierCalls++
			return modifierErr
		},
		Admission: &infra.SandboxAdmission{
			Acquire: func(context.Context, string, infra.SandboxResource) error {
				admissionCalls++
				return nil
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), expectError)
	assert.ErrorIs(t, err, modifierErr)
	assert.Nil(t, cloned)
	assert.Equal(t, 1, modifierCalls)
	assert.Zero(t, admissionCalls)
	assert.Zero(t, createCalls)
	assert.Empty(t, metrics.CreationResults, "a rejected Modifier produces no new instance")
}

func TestCloneSandbox_ReleasesQuotaAfterKilledFailedCloneAllowsRetryWithFreshLockString(t *testing.T) {
	setFastCreateRetryForTest(t)
	tests := []struct {
		name        string
		firstFailed bool
	}{
		{name: "unknown first timeout records only the second Ready"},
		{name: "preserve the first Failed and second Ready", firstFailed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{
				MaxClaimWorkers: 1,
				MaxCreateQPS:    1000,
			})
			checkpointID := "clone-quota-release-retry"
			createCloneTestCheckpoint(t, fc, testInfra.Cache, checkpointID)

			origCreateSandbox := DefaultCreateSandbox
			t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

			quota := newAdmissionQuotaTracker(t, 1)
			var createdNames []string
			var createdUIDs []string
			createCalls := 0
			DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
				createCalls++
				require.NotEmpty(t, sbx.Annotations[v1alpha1.AnnotationLock])
				assert.Equal(t, "test-user", sbx.Annotations[v1alpha1.AnnotationOwner])
				assert.NotContains(t, sbx.Labels, v1alpha1.LabelSandboxClaimMethod)
				if createCalls == 2 {
					require.Len(t, quota.acquireCalls(), 2)
					assert.NotEqual(t, quota.acquireCalls()[0], quota.acquireCalls()[1])
					assert.Equal(t, quota.acquireCalls()[1], sbx.Annotations[v1alpha1.AnnotationLock])
				}
				sbx.Name = fmt.Sprintf("clone-quota-release-%d", createCalls)
				sbx.UID = types.UID(uuid.NewString())
				createdNames = append(createdNames, sbx.Name)
				createdUIDs = append(createdUIDs, string(sbx.UID))
				created, err := origCreateSandbox(ctx, sbx, c)
				if err != nil {
					return nil, err
				}
				if createCalls == 2 {
					markSandboxReadyForTest(t, ctx, c, created, "1.2.3.4")
				} else if tt.firstFailed {
					created.Status = v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxFailed, Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse, Reason: v1alpha1.SandboxReadyReasonStartContainerFailed}}}
					require.NoError(t, c.Status().Update(ctx, created))
				}
				return created, nil
			}

			opts, err := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{
				User:                    "test-user",
				CheckPointID:            checkpointID,
				WaitReadyTimeout:        20 * time.Millisecond,
				CloneTimeout:            time.Second,
				ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxNever),
				Admission:               quota.admission(),
			})
			require.NoError(t, err)

			sbx, metrics, err := testInfra.CloneSandbox(t.Context(), opts)
			require.NoError(t, err)
			require.NotNil(t, sbx)
			assert.Equal(t, "clone-quota-release-2", sbx.GetName())
			require.Len(t, createdNames, 2)
			wantResults := []infra.SandboxCreationResult{{UID: createdUIDs[1], Namespace: "default", Ready: true}}
			if tt.firstFailed {
				wantResults = append([]infra.SandboxCreationResult{{UID: createdUIDs[0], Namespace: "default"}}, wantResults...)
			}
			assert.Equal(t, wantResults, metrics.CreationResults, "outer retries accumulate all observed instance outcomes")
			assert.Len(t, quota.acquireCalls(), 2)
			assert.Len(t, quota.releaseCalls(), 1)
			assert.Equal(t, quota.acquireCalls()[0], quota.releaseCalls()[0])
			assert.ElementsMatch(t, []string{quota.acquireCalls()[1]}, quota.heldLockStrings())

			firstAttempt := &v1alpha1.Sandbox{}
			err = fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: createdNames[0]}, firstAttempt)
			assert.True(t, apierrors.IsNotFound(err))

			secondAttempt := &v1alpha1.Sandbox{}
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: createdNames[1]}, secondAttempt))
		})
	}
}

func TestCloneSandbox_ForeverReserveRetainsQuotaOnWaitReadyFailure(t *testing.T) {
	setFastCreateRetryForTest(t)

	testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{
		MaxClaimWorkers: 1,
		MaxCreateQPS:    1000,
	})
	checkpointID := "clone-quota-default-reserve"
	createCloneTestCheckpoint(t, fc, testInfra.Cache, checkpointID)

	origCreateSandbox := DefaultCreateSandbox
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	quota := newAdmissionQuotaTracker(t, 1)
	const firstSandboxName = "clone-quota-default-reserve-1"
	createCalls := 0
	DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		createCalls++
		if createCalls > 1 {
			t.Fatalf("DefaultCreateSandbox should not be called after quota is retained by the reserved failed clone")
		}
		sbx.Name = firstSandboxName
		return origCreateSandbox(ctx, sbx, c)
	}

	opts, err := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{
		User:                    "test-user",
		CheckPointID:            checkpointID,
		WaitReadyTimeout:        20 * time.Millisecond,
		CloneTimeout:            time.Second,
		Admission:               quota.admission(),
		ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxForever),
	})
	require.NoError(t, err)

	sbx, _, err := testInfra.CloneSandbox(t.Context(), opts)
	require.Error(t, err)
	assert.Nil(t, sbx)
	assert.Equal(t, managererrors.ErrorQuotaExceeded, managererrors.GetErrCode(err))
	assert.Equal(t, 1, createCalls)
	assert.Len(t, quota.acquireCalls(), 2)
	assert.Empty(t, quota.releaseCalls())

	reserved := &v1alpha1.Sandbox{}
	require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: firstSandboxName}, reserved))
	assert.Nil(t, reserved.Spec.ShutdownTime)
	assert.Equal(t, v1alpha1.True, reserved.Labels[v1alpha1.LabelSandboxReservedFailed])
	assert.ElementsMatch(t, []string{quota.acquireCalls()[0]}, quota.heldLockStrings())
}

func TestCloneSandbox_AmbiguousCreateFailureRetainsAdmissionAndStopsRetry(t *testing.T) {
	setFastCreateRetryForTest(t)

	testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{
		MaxClaimWorkers: 1,
		MaxCreateQPS:    1000,
	})
	checkpointID := "clone-transient-create-failure"
	createCloneTestCheckpoint(t, fc, testInfra.Cache, checkpointID)

	origCreateSandbox := DefaultCreateSandbox
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	quota := newAdmissionQuotaTracker(t, 1)
	createCalls := 0
	DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		createCalls++
		if createCalls == 1 {
			return nil, apierrors.NewServerTimeout(v1alpha1.Resource("sandboxes"), "create", 1)
		}
		sbx.Name = "clone-transient-create-success"
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		markSandboxReadyForTest(t, ctx, c, created, "1.2.3.5")
		return created, nil
	}

	opts, err := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{
		User:             "test-user",
		CheckPointID:     checkpointID,
		WaitReadyTimeout: 20 * time.Millisecond,
		CloneTimeout:     time.Second,
		Admission:        quota.admission(),
	})
	require.NoError(t, err)

	sbx, metrics, err := testInfra.CloneSandbox(t.Context(), opts)
	require.Error(t, err)
	assert.Nil(t, sbx)
	assert.Empty(t, metrics.CreationResults, "ambiguous Create responses have no attributable instance outcome")
	assert.Contains(t, err.Error(), "could not be completed")

	acquires := quota.acquireCalls()
	require.Len(t, acquires, 1)
	assert.Empty(t, quota.releaseCalls())
	assert.Equal(t, 1, quota.liveCount())
	assert.ElementsMatch(t, []string{acquires[0]}, quota.heldLockStrings())
	assert.Equal(t, 1, createCalls, "ambiguous create failure must not retry with a second CR create")
}

func TestCloneSandbox_RetryAfterCreateUsesPublicIdentity(t *testing.T) {
	setFastCreateRetryForTest(t)

	const checkpointID = "clone-retry-identity"
	const exactName = "exact-clone"
	const downstreamDetail = "private-runtime-diagnostic"
	tests := []struct {
		name       string
		exact      bool
		shortID    bool
		reserveFor time.Duration
		wantRetry  bool
		runtimeErr bool
	}{
		{name: "legacy exact name keeps the failed instance", exact: true, reserveFor: consts.ReserveFailedSandboxForever},
		{name: "legacy exact name still stops after deleting the failed instance", exact: true},
		{name: "short ID retries the exact name with a new ID", exact: true, shortID: true, wantRetry: true},
		{name: "legacy generated name retries with a new name", wantRetry: true},
		{name: "legacy exact name reports runtime failure with downstream detail", exact: true, reserveFor: consts.ReserveFailedSandboxForever, runtimeErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInfra, fc := NewTestInfra(t)
			createCloneTestCheckpoint(t, fc, testInfra.Cache, checkpointID)
			var runtimeURL string
			if tt.runtimeErr {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPost || r.URL.Path != "/init" {
						http.NotFound(w, r)
						return
					}
					http.Error(w, downstreamDetail, http.StatusUnprocessableEntity)
				}))
				t.Cleanup(server.Close)
				runtimeURL = server.URL
				checkpoint := &v1alpha1.Checkpoint{}
				require.NoError(t, fc.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: checkpointID}, checkpoint))
				checkpoint.Annotations = map[string]string{v1alpha1.AnnotationInitRuntimeRequest: `{"accessToken":"checkpoint-token"}`}
				require.NoError(t, fc.Update(t.Context(), checkpoint))
				require.Eventually(t, func() bool {
					observed, err := testInfra.Cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: checkpointID})
					return err == nil && observed.Annotations[v1alpha1.AnnotationInitRuntimeRequest] != ""
				}, time.Second, 10*time.Millisecond)
			}
			opts := infra.CloneSandboxOptions{
				User:                    "test-user",
				CheckPointID:            checkpointID,
				WaitReadyTimeout:        100 * time.Millisecond,
				CloneTimeout:            3 * time.Second,
				ReserveFailedSandboxFor: ptr.To(tt.reserveFor),
			}
			if tt.exact {
				opts.Name = exactName
			} else {
				opts.GenerateName = "generated-clone-"
			}
			if tt.shortID {
				nextID := 0
				opts.Modifier = func(sbx claim.Handle) error {
					nextID++
					labels := sbx.GetLabels()
					labels[v1alpha1.LabelSandboxID] = fmt.Sprintf("short-%d", nextID)
					sbx.SetLabels(labels)
					return nil
				}
			}

			origCreate := DefaultCreateSandbox
			t.Cleanup(func() { DefaultCreateSandbox = origCreate })
			var attempts []string
			DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
				if sbx.Name == "" {
					// The fake client does not generate a different suffix per attempt.
					sbx.Name = fmt.Sprintf("%s%d", sbx.GenerateName, len(attempts)+1)
				}
				sbx.UID = types.UID(uuid.NewString())
				if tt.runtimeErr {
					sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = runtimeURL
				}
				attempts = append(attempts, sandboxid.Resolve(sbx))
				created, err := origCreate(ctx, sbx, c)
				if err == nil && (len(attempts) > 1 || tt.runtimeErr) {
					markSandboxReadyForTest(t, ctx, c, created, "1.2.3.4")
				}
				return created, err
			}

			cloned, _, err := testInfra.CloneSandbox(t.Context(), opts)
			if tt.wantRetry {
				require.NoError(t, err)
				require.Len(t, attempts, 2)
				assert.NotEqual(t, attempts[0], attempts[1])
				assert.Equal(t, attempts[1], cloned.GetSandboxID())
				return
			}

			if tt.runtimeErr {
				require.ErrorContains(t, err, "failed to init runtime")
				assert.Contains(t, err.Error(), downstreamDetail, "terminal error keeps the original failure detail")
			} else {
				require.ErrorContains(t, err, "failed to wait for sandbox ready")
			}
			assert.Equal(t, managererrors.ErrorInternal, managererrors.GetErrCode(err))
			assert.Nil(t, cloned)
			assert.Equal(t, []string{"default--" + exactName}, attempts)
			persisted := &v1alpha1.Sandbox{}
			getErr := fc.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: exactName}, persisted)
			if tt.reserveFor == consts.ReserveFailedSandboxForever {
				require.NoError(t, getErr)
				assert.Equal(t, v1alpha1.True, persisted.Labels[v1alpha1.LabelSandboxReservedFailed])
			} else {
				assert.True(t, apierrors.IsNotFound(getErr), "failed clone should be deleted: %v", getErr)
			}
		})
	}
}

func TestCloneSandbox_CleansFailedCreatedSandbox(t *testing.T) {
	tests := []struct {
		name           string
		reserveFor     time.Duration
		expectDeleted  bool
		expectShutdown bool
		failed         bool
	}{
		{name: "deletion preserves the observed startup Failed outcome", failed: true, expectDeleted: true},
		{
			name:          "reserve for zero deletes failed created sandbox",
			reserveFor:    consts.ReserveFailedSandboxNever,
			expectDeleted: true,
		},
		{
			name:           "reserve for duration writes shutdown time",
			reserveFor:     time.Hour,
			expectShutdown: true,
		},
		{
			name:       "reserve forever keeps sandbox without shutdown time",
			reserveFor: consts.ReserveFailedSandboxForever,
		},
	}

	origCreateSandbox := DefaultCreateSandbox
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())

			checkpointID := fmt.Sprintf("clone-cleanup-%d", i)
			createCloneTestCheckpoint(t, fc, cache, checkpointID)

			sandboxName := fmt.Sprintf("failed-clone-cleanup-%d", i)
			DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
				sbx.Name = sandboxName
				sbx.UID = types.UID(uuid.NewString())
				created, err := origCreateSandbox(ctx, sbx, c)
				if err != nil {
					return nil, err
				}
				if tt.failed {
					created.Status = v1alpha1.SandboxStatus{Phase: v1alpha1.SandboxFailed, Conditions: []metav1.Condition{{Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse, Reason: v1alpha1.SandboxReadyReasonStartContainerFailed}}}
					require.NoError(t, c.Status().Update(ctx, created))
				}
				return created, nil
			}

			opts := infra.CloneSandboxOptions{
				User:                    "test-user",
				CheckPointID:            checkpointID,
				WaitReadyTimeout:        20 * time.Millisecond,
				CloneTimeout:            200 * time.Millisecond,
				ReserveFailedSandboxFor: ptr.To(tt.reserveFor),
			}
			sbx, metrics, err := CloneSandbox(t.Context(), opts, cache)
			require.Error(t, err)
			if tt.failed {
				require.Len(t, metrics.CreationResults, 1)
				assert.False(t, metrics.CreationResults[0].Ready)
				assert.NotEmpty(t, metrics.CreationResults[0].UID)
			} else {
				assert.Empty(t, metrics.CreationResults, "unknown timeout must not imply instance startup failure")
			}
			assert.Nil(t, sbx)
			assert.Contains(t, err.Error(), "failed to wait for sandbox ready")

			got := &v1alpha1.Sandbox{}
			err = fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: sandboxName}, got)
			if tt.expectDeleted {
				assert.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			if tt.expectShutdown {
				require.NotNil(t, got.Spec.ShutdownTime)
				assert.WithinDuration(t, time.Now().Add(time.Hour), got.Spec.ShutdownTime.Time, 5*time.Second)
				assert.Equal(t, v1alpha1.True, got.Labels[v1alpha1.LabelSandboxReservedFailed])
				return
			}
			assert.Nil(t, got.Spec.ShutdownTime)
			if tt.reserveFor == consts.ReserveFailedSandboxForever {
				assert.Equal(t, v1alpha1.True, got.Labels[v1alpha1.LabelSandboxReservedFailed])
			}
		})
	}
}

func TestCloneSandbox_GeneratesDefaultLockStringPerAttempt(t *testing.T) {
	testInfra, fc := NewTestInfra(t)
	checkpointID := "clone-lockstring-attempt"
	createCloneTestCheckpoint(t, fc, testInfra.Cache, checkpointID)

	origCreateSandbox := DefaultCreateSandbox
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })
	lockStrings := make([]string, 0, 2)
	DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		lockStrings = append(lockStrings, sbx.Annotations[v1alpha1.AnnotationLock])
		return nil, apierrors.NewBadRequest("stop retry")
	}

	opts, err := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{
		User:         "test-user",
		CheckPointID: checkpointID,
	})
	require.NoError(t, err)

	tests := []struct {
		name string
	}{
		{name: "first attempt"},
		{name: "second attempt with reused validated options"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, metrics, err := CloneSandbox(t.Context(), opts, testInfra.Cache)
			require.Error(t, err)
			assert.Empty(t, metrics.CreationResults, "rejected Create produces no instance outcome")
			assert.Contains(t, err.Error(), "stop retry")
		})
	}

	require.Len(t, lockStrings, 2)
	assert.NotEmpty(t, lockStrings[0])
	assert.NotEmpty(t, lockStrings[1])
	assert.NotEqual(t, lockStrings[0], lockStrings[1])
}

func TestCloneSandbox(t *testing.T) {
	utestutils.InitLogOutput()

	checkpointID := "test-checkpoint-123"
	user := "test-user"

	// Define context key types for sandbox override
	type sbxOverrideKey struct{}
	type sbxOverride struct {
		Name        string
		RuntimeURL  string
		AccessToken string
	}

	// Decorator: DefaultCreateSandbox - set sandbox ready after creation
	origCreateSandbox := DefaultCreateSandbox
	DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		if override, ok := ctx.Value(sbxOverrideKey{}).(sbxOverride); ok {
			if override.Name != "" {
				sbx.Name = override.Name
			}
			if override.RuntimeURL != "" {
				if sbx.Annotations == nil {
					sbx.Annotations = map[string]string{}
				}
				sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = override.RuntimeURL
			}
			if override.AccessToken != "" {
				if sbx.Annotations == nil {
					sbx.Annotations = map[string]string{}
				}
				sbx.Annotations[v1alpha1.AnnotationRuntimeAccessToken] = override.AccessToken
			}
		}
		sbx.UID = types.UID(uuid.NewString())
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		// Update Sandbox status to Ready
		// checkSandboxReady checks: state == SandboxStateRunning && PodIP != ""
		// GetSandboxState requires: Phase == Running, not controlled by SandboxSet, Ready condition is true
		created.Status = v1alpha1.SandboxStatus{
			Phase:              v1alpha1.SandboxRunning,
			ObservedGeneration: created.Generation,
			Conditions: []metav1.Condition{
				{
					Type:   string(v1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
					Reason: v1alpha1.SandboxReadyReasonPodReady,
				},
			},
			PodInfo: v1alpha1.PodInfo{
				PodIP: "1.2.3.4",
			},
		}
		err = c.Status().Update(ctx, created)
		if err != nil {
			return nil, err
		}
		return created, nil
	}
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	tests := []struct {
		name                  string
		opts                  infra.CloneSandboxOptions
		serverOpts            testutils.TestRuntimeServerOptions
		initRuntime           *config.InitRuntimeOptions
		sbxOverride           sbxOverride
		checkpointAnnotations map[string]string
		forkCheckpoint        bool
		preProcess            func(t *testing.T, cache infracache.Provider, c client.Client)
		postCheck             func(t *testing.T, sbx infra.Sandbox, metrics CloneAttemptMetrics)
		expectError           string
		expectTerminal        bool
		expectInterrupted     bool
		readyBeforeFailure    bool
	}{
		{
			name: "successful clone",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
			},
			sbxOverride: sbxOverride{Name: "test-sandbox-clone-1"},
			postCheck: func(t *testing.T, sbx infra.Sandbox, metrics CloneAttemptMetrics) {
				assert.NotNil(t, sbx)
				assert.Equal(t, user, sbx.GetAnnotations()[v1alpha1.AnnotationOwner])
				assert.Equal(t, checkpointID, sbx.GetLabels()[v1alpha1.LabelSandboxTemplate])
				assert.Equal(t, "true", sbx.GetLabels()[v1alpha1.LabelSandboxIsClaimed])
				assert.NotContains(t, sbx.GetLabels(), v1alpha1.LabelSandboxClaimMethod)
				assert.NotEmpty(t, sbx.GetAnnotations()[v1alpha1.AnnotationClaimTime])
				// Verify metrics are recorded
				assert.GreaterOrEqual(t, metrics.GetTemplate, time.Duration(0))
				assert.GreaterOrEqual(t, metrics.CreateSandbox, time.Duration(0))
				assert.GreaterOrEqual(t, metrics.WaitReady, time.Duration(0))
				assert.GreaterOrEqual(t, metrics.Total, time.Duration(0))
			},
		},
		{
			name: "clone with modifier",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
				Modifier: func(sbx claim.Handle) error {
					sbx.SetAnnotations(map[string]string{
						"custom-annotation": "custom-value",
					})
					return nil
				},
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
			},
			sbxOverride: sbxOverride{Name: "test-sandbox-clone-2"},
			postCheck: func(t *testing.T, sbx infra.Sandbox, metrics CloneAttemptMetrics) {
				assert.Equal(t, "custom-value", sbx.GetAnnotations()["custom-annotation"])
				assert.Equal(t, user, sbx.GetAnnotations()[v1alpha1.AnnotationOwner])
			},
		},
		{
			name: "re-init runtime success",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
			},
			initRuntime: &config.InitRuntimeOptions{
				AccessToken: "test-access-token",
				EnvVars: map[string]string{
					"VAR1": "value1",
					"VAR2": "value2",
				},
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
				InitErrCode:           0,
			},
			sbxOverride: sbxOverride{Name: "test-sandbox-clone-3"},
			postCheck: func(t *testing.T, sbx infra.Sandbox, metrics CloneAttemptMetrics) {
				assert.NotNil(t, sbx)
				assert.GreaterOrEqual(t, metrics.InitRuntime, time.Duration(0))
				// The fork must not reuse the source token from the checkpoint.
				token := sbx.GetAnnotations()[v1alpha1.AnnotationRuntimeAccessToken]
				assert.NotEmpty(t, token)
				assert.NotEqual(t, "test-access-token", token)
				// The persisted init request must carry the rotated token and
				// keep the checkpoint env vars for later resume/recreate cycles.
				var persisted config.InitRuntimeOptions
				require.NoError(t, json.Unmarshal([]byte(sbx.GetAnnotations()[v1alpha1.AnnotationInitRuntimeRequest]), &persisted))
				assert.Equal(t, token, persisted.AccessToken)
				assert.Equal(t, map[string]string{"VAR1": "value1", "VAR2": "value2"}, persisted.EnvVars)
			},
		},
		{
			name: "fork clone rotates runtime access token",
			opts: infra.CloneSandboxOptions{
				User:                user,
				CheckPointID:        checkpointID,
				WaitReadyTimeout:    30 * time.Second,
				AllowForkCheckpoint: true,
			},
			forkCheckpoint: true,
			initRuntime: &config.InitRuntimeOptions{
				AccessToken: "source-token",
				EnvVars:     map[string]string{"VAR1": "value1"},
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult:      runtime.RunCommandResult{PID: 1, Exited: true},
				RunCommandImmediately: true,
			},
			sbxOverride: sbxOverride{Name: "test-sandbox-fork-token"},
			postCheck: func(t *testing.T, sbx infra.Sandbox, _ CloneAttemptMetrics) {
				gotToken := sbx.GetAnnotations()[v1alpha1.AnnotationRuntimeAccessToken]
				require.NotEmpty(t, gotToken)
				assert.NotEqual(t, "source-token", gotToken)
				var request config.InitRuntimeOptions
				require.NoError(t, json.Unmarshal([]byte(sbx.GetAnnotations()[v1alpha1.AnnotationInitRuntimeRequest]), &request))
				assert.Equal(t, gotToken, request.AccessToken)
			},
		},
		{
			name: "re-init runtime 401 fails with rotated token",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
			},
			initRuntime: &config.InitRuntimeOptions{
				AccessToken: "test-access-token",
				EnvVars: map[string]string{
					"VAR1": "value1",
				},
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
				InitErrCode:           401,
			},
			sbxOverride:        sbxOverride{Name: "test-sandbox-clone-4"},
			expectError:        "failed to init runtime",
			expectTerminal:     true,
			readyBeforeFailure: true,
		},
		{
			name: "re-init runtime 500 error",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
			},
			initRuntime: &config.InitRuntimeOptions{
				AccessToken: "test-access-token",
				EnvVars: map[string]string{
					"VAR1": "value1",
				},
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
				InitErrCode:           500,
			},
			sbxOverride:        sbxOverride{Name: "test-sandbox-clone-5"},
			expectError:        "failed to init runtime",
			readyBeforeFailure: true,
		},
		{
			name: "re-init runtime cancellation is preserved",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
				CloneTimeout:     2 * time.Second,
			},
			initRuntime: &config.InitRuntimeOptions{
				AccessToken: "test-access-token",
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately:  true,
				InitBlockUntilCanceled: true,
			},
			sbxOverride:        sbxOverride{Name: "test-sandbox-clone-interrupted"},
			expectError:        "context deadline exceeded",
			expectInterrupted:  true,
			readyBeforeFailure: true,
		},
		{
			name: "checkpoint not found",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     "non-existent-checkpoint",
				WaitReadyTimeout: 30 * time.Second,
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
			},
			expectError: "not found",
		},
		{
			name: "checkpoint without template label",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     "checkpoint-no-template",
				WaitReadyTimeout: 30 * time.Second,
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
			},
			preProcess: func(t *testing.T, cache infracache.Provider, c client.Client) {
				// Create checkpoint without template label
				cp := &v1alpha1.Checkpoint{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "checkpoint-no-template",
						Namespace: "default",
						Labels:    map[string]string{},
					},
					Status: v1alpha1.CheckpointStatus{
						CheckpointId: "checkpoint-no-template",
					},
				}
				require.NoError(t, c.Create(t.Context(), cp))
				// Wait for checkpoint to be cached
				require.Eventually(t, func() bool {
					_, err := cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: "checkpoint-no-template"})
					return err == nil
				}, time.Second, 10*time.Millisecond)
			},
			expectError: "not found",
		},
		{
			name: "template not found",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     "checkpoint-no-sbt",
				WaitReadyTimeout: 30 * time.Second,
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
			},
			preProcess: func(t *testing.T, cache infracache.Provider, c client.Client) {
				// Create checkpoint - CloneSandbox now looks for SandboxTemplate with same name as checkpoint
				cp := &v1alpha1.Checkpoint{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "checkpoint-no-sbt",
						Namespace: "default",
						Labels: map[string]string{
							v1alpha1.LabelSandboxTemplate: "checkpoint-no-sbt",
						},
					},
					Status: v1alpha1.CheckpointStatus{
						CheckpointId: "checkpoint-no-sbt",
					},
				}
				require.NoError(t, c.Create(t.Context(), cp))
				// Wait for checkpoint to be cached
				require.Eventually(t, func() bool {
					_, err := cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: "checkpoint-no-sbt"})
					return err == nil
				}, time.Second, 10*time.Millisecond)
			},
			expectError: "not found",
		},
		{
			name: "csi mount success",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
				CSIMount: &config.CSIMountOptions{
					MountOptionList: []config.MountConfig{
						{
							Driver:         "test-driver",
							PublishRequest: &csi.NodePublishVolumeRequest{VolumeId: "test-volume", TargetPath: "/mnt/data"},
						},
					},
				},
			},
			initRuntime: &config.InitRuntimeOptions{},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:      1,
					ExitCode: 0,
					Exited:   true,
				},
				RunCommandImmediately: true,
			},
			// The rotated token minted at prepare time is installed by /init and
			// already stamped on the clone, so no access-token override is needed.
			sbxOverride: sbxOverride{Name: "test-sandbox-csi-mount-1"},
			postCheck: func(t *testing.T, sbx infra.Sandbox, metrics CloneAttemptMetrics) {
				assert.NotNil(t, sbx)
				assert.Greater(t, metrics.InitRuntime, time.Duration(0), "InitRuntime metric should be greater than 0")
				assert.Greater(t, metrics.CSIMount, time.Duration(0), "CSIMount metric should be greater than 0")
				assert.GreaterOrEqual(t, metrics.Total, metrics.CSIMount, "Total should include CSIMount time")
			},
		},
		{
			name: "csi mount failure - non-zero exit code",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
				CSIMount: &config.CSIMountOptions{
					MountOptionList: []config.MountConfig{
						{
							Driver:         "test-driver",
							PublishRequest: &csi.NodePublishVolumeRequest{VolumeId: "test-volume", TargetPath: "/mnt/data"},
						},
					},
				},
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:      1,
					ExitCode: 1,
					Stderr:   []string{"mount error"},
					Exited:   true,
				},
				RunCommandImmediately: true,
			},
			sbxOverride:        sbxOverride{Name: "test-sandbox-csi-mount-2", AccessToken: runtime.AccessToken},
			expectError:        "failed to perform csi mount",
			readyBeforeFailure: true,
		},
		{
			name: "annotation fallback - invalid json in checkpoint annotation",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
			},
			sbxOverride: sbxOverride{Name: "test-sandbox-anno-invalid-json"},
			checkpointAnnotations: map[string]string{
				models.ExtensionKeyClaimWithCSIMount_MountConfig: "not-valid-json",
			},
			expectError: "failed to parse csi mount config from annotation",
		},
		{
			name: "annotation fallback - valid json but pv not found",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
			},
			sbxOverride: sbxOverride{Name: "test-sandbox-anno-pv-missing"},
			checkpointAnnotations: map[string]string{
				models.ExtensionKeyClaimWithCSIMount_MountConfig: `[{"pvName":"non-existent-pv","mountPath":"/data"}]`,
			},
			expectError: "failed to generate csi mount options config",
		},
		{
			name: "annotation fallback - no csi annotation in checkpoint",
			opts: infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
			},
			serverOpts: testutils.TestRuntimeServerOptions{
				RunCommandResult: runtime.RunCommandResult{
					PID:    1,
					Exited: true,
				},
				RunCommandImmediately: true,
			},
			sbxOverride: sbxOverride{Name: "test-sandbox-anno-none"},
			checkpointAnnotations: map[string]string{
				"some-other-annotation": "value",
			},
			postCheck: func(t *testing.T, sbx infra.Sandbox, metrics CloneAttemptMetrics) {
				assert.NotNil(t, sbx)
				// No CSI mount should have happened
				assert.Equal(t, time.Duration(0), metrics.CSIMount)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := testutils.NewTestRuntimeServer(tt.serverOpts)
			defer server.Close()

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())

			tt.opts.CloneTimeout = 500 * time.Millisecond

			// Create SandboxTemplate with same name as checkpoint
			// CloneSandbox now looks for template by checkpoint.Name, not by label
			sbt := &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      checkpointID, // Same name as checkpoint
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxClaimMethod: v1alpha1.ClaimMethodHotStart,
					},
				},
				Spec: v1alpha1.SandboxTemplateSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{
									Name:  "main",
									Image: "test-image",
								},
							},
						},
					},
				},
			}
			require.NoError(t, fc.Create(t.Context(), sbt))

			// Create Checkpoint with same name as SandboxTemplate
			if tt.opts.CheckPointID != "non-existent-checkpoint" && tt.name != "checkpoint without template label" && tt.name != "template not found" {
				cpAnnotations := make(map[string]string)
				for k, v := range tt.checkpointAnnotations {
					cpAnnotations[k] = v
				}
				cp := &v1alpha1.Checkpoint{
					ObjectMeta: metav1.ObjectMeta{
						Name:        checkpointID,
						Namespace:   "default",
						Annotations: cpAnnotations,
						Labels: map[string]string{
							v1alpha1.LabelSandboxTemplate: checkpointID,
						},
					},
					Status: v1alpha1.CheckpointStatus{
						CheckpointId: checkpointID,
					},
				}
				if tt.forkCheckpoint {
					cp.Labels[v1alpha1.CheckpointLabelFork] = v1alpha1.True
				}
				if tt.initRuntime != nil {
					initRuntimeAnnotation, err := json.Marshal(tt.initRuntime)
					require.NoError(t, err)
					cp.Annotations[v1alpha1.AnnotationInitRuntimeRequest] = string(initRuntimeAnnotation)
				}
				require.NoError(t, fc.Create(t.Context(), cp))
				// Wait for checkpoint to be cached
				require.Eventually(t, func() bool {
					_, err := cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: checkpointID})
					return err == nil
				}, time.Second, 10*time.Millisecond)
			}

			// Run preProcess if defined
			if tt.preProcess != nil {
				tt.preProcess(t, cache, fc)
				// Wait a bit for preProcess to create resources
				time.Sleep(50 * time.Millisecond)
			}

			// Build context with sbxOverride if needed
			ctx := t.Context()
			if tt.sbxOverride.Name != "" || tt.sbxOverride.RuntimeURL != "" {
				override := tt.sbxOverride
				if override.RuntimeURL == "" {
					override.RuntimeURL = server.URL
				}
				ctx = context.WithValue(ctx, sbxOverrideKey{}, override)
			}
			if tt.opts.CloneTimeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.opts.CloneTimeout)
				defer cancel()
			}

			// Call CloneSandbox
			sbx, metrics, err := CloneSandbox(ctx, tt.opts, cache)
			assertCloneAttemptTotalConsistent(t, metrics)
			if tt.expectError == "" || tt.readyBeforeFailure {
				require.Len(t, metrics.CreationResults, 1, "delivery failure after Ready preserves creation success")
				assert.True(t, metrics.CreationResults[0].Ready)
				assert.NotEmpty(t, metrics.CreationResults[0].UID)
				assert.Equal(t, "default", metrics.CreationResults[0].Namespace)
			} else {
				assert.Empty(t, metrics.CreationResults, "pre-create validation and template failures produce no new instance")
			}

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				if tt.expectTerminal {
					var retryErr claim.RetriableError
					assert.False(t, errors.As(err, &retryErr), "a deterministic init failure must stop the clone retry loop")
				}
				if tt.expectInterrupted {
					assert.ErrorIs(t, err, context.DeadlineExceeded)
					var retryErr claim.RetriableError
					assert.False(t, errors.As(err, &retryErr), "cancellation must surface as-is, not as a retriable failure")
				}
			} else {
				require.NoError(t, err)
				require.NotNil(t, sbx)
				if tt.postCheck != nil {
					tt.postCheck(t, sbx, metrics)
				}
			}
		})
	}
}

func assertCloneAttemptTotalConsistent(t *testing.T, metrics CloneAttemptMetrics) {
	t.Helper()
	stageTotal := metrics.Wait + metrics.GetTemplate + metrics.CreateSandbox + metrics.WaitReady +
		metrics.InitRuntime + metrics.SecurityToken + metrics.TrafficToken + metrics.CSIMount
	assert.Equal(t, stageTotal, metrics.Total)
}

func TestCloneSandbox_WithRateLimiter(t *testing.T) {
	utestutils.InitLogOutput()

	checkpointID := "test-checkpoint"
	user := "test-user"

	infraInstance, fc := NewTestInfra(t)
	infraInstance.createLimiter = rate.NewLimiter(rate.Limit(1), 0)
	createCloneTestCheckpoint(t, fc, infraInstance.Cache, checkpointID)

	opts := infra.CloneSandboxOptions{
		User:             user,
		CheckPointID:     checkpointID,
		WaitReadyTimeout: 30 * time.Second,
	}

	sbx, metrics, err := infraInstance.CloneSandbox(t.Context(), opts)

	assert.Nil(t, sbx, "sandbox should be nil when rate limited")
	assert.Error(t, err, "should return error when rate limited")
	assert.Contains(t, err.Error(), "rate:", "error should indicate rate limit")
	// The limiter wait happens before the create stage, so the total clone
	// cost covers it. This mirrors ClaimSandbox where the limiter is gated
	// after the pick/lock stage.
	assert.Greater(t, metrics.Total, time.Duration(0), "total should include limiter wait cost")
	assert.Empty(t, metrics.CreationResults)

	t.Run("attempt timings", func(t *testing.T) {
		attemptOpts := opts
		attemptOpts.CreateLimiter = infraInstance.createLimiter
		_, metrics, err := CloneSandbox(t.Context(), attemptOpts, infraInstance.Cache)
		require.ErrorContains(t, err, "rate:")
		assert.Greater(t, metrics.Wait, time.Duration(0))
		assert.GreaterOrEqual(t, metrics.Total, metrics.Wait)
		assertCloneAttemptTotalConsistent(t, metrics)
	})
}

func TestCloneSandbox_ContextCanceled(t *testing.T) {
	utestutils.InitLogOutput()

	cache, fc, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	require.NoError(t, cache.Run(t.Context()))
	defer cache.Stop(t.Context())

	template := "test-template"
	checkpointID := "test-checkpoint"
	user := "test-user"

	// Create SandboxSet
	sbs := &v1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      template,
			Namespace: "default",
		},
		Spec: v1alpha1.SandboxSetSpec{
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "main",
								Image: "test-image",
							},
						},
					},
				},
			},
		},
	}
	require.NoError(t, fc.Create(t.Context(), sbs))

	// Wait for SandboxSet to be cached
	require.Eventually(t, func() bool {
		_, err := cache.PickSandboxSet(t.Context(), infracache.PickSandboxSetOptions{Name: template})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	// Create Checkpoint
	cp := &v1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      checkpointID,
			Namespace: "default",
			Labels: map[string]string{
				v1alpha1.LabelSandboxTemplate: template,
			},
		},
		Status: v1alpha1.CheckpointStatus{
			CheckpointId: checkpointID,
		},
	}
	require.NoError(t, fc.Create(t.Context(), cp))
	// Wait for checkpoint to be cached
	require.Eventually(t, func() bool {
		_, err := cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: checkpointID})
		return err == nil
	}, time.Second, 10*time.Millisecond)

	// Create canceled context
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	opts := infra.CloneSandboxOptions{
		User:             user,
		CheckPointID:     checkpointID,
		WaitReadyTimeout: 30 * time.Second,
	}

	// Call CloneSandbox with canceled context
	sbx, _, err := CloneSandbox(ctx, opts, cache)

	assert.Nil(t, sbx, "sandbox should be nil when context is canceled")
	assert.Error(t, err, "should return error when context is canceled")
	// When context is canceled during waitForSandboxReady, the error is "context canceled"
	// When context is canceled before, it could be different errors
	isContextError := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		(err != nil && assert.Contains(t, err.Error(), "context canceled"))
	assert.True(t, isContextError, "error should indicate context canceled, got: %v", err)
}

func newTestSandbox(name string) *v1alpha1.Sandbox {
	return &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "default",
			Annotations: map[string]string{},
		},
		Spec: v1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "main", Image: "test-image"},
						},
					},
				},
			},
		},
	}
}

func TestCreateCheckPoint(t *testing.T) {
	utestutils.InitLogOutput()

	// Define context key types
	type cpStatusKey struct{}
	type tmplOverrideKey struct{}
	type tmplOverride struct {
		Name string
		UID  types.UID
	}
	// Error injection types
	type injectErrKey struct{}
	type injectErrTarget string
	const (
		injectErrTemplate   injectErrTarget = "template"
		injectErrCheckpoint injectErrTarget = "checkpoint"
		injectErrRefresh    injectErrTarget = "refresh"
		injectPending       injectErrTarget = "pending"
		injectEmptyID       injectErrTarget = "empty-id"
		injectDeleting      injectErrTarget = "deleting"
	)

	// Decorator 1: DefaultCreateSandboxTemplate (only for error injection now;
	// after the flip, the SandboxTemplate inherits its Name from the Checkpoint).
	origCreateSandboxTemplate := DefaultCreateSandboxTemplate
	DefaultCreateSandboxTemplate = func(ctx context.Context, c client.Client, tmpl *v1alpha1.SandboxTemplate) (*v1alpha1.SandboxTemplate, error) {
		if target, ok := ctx.Value(injectErrKey{}).(injectErrTarget); ok && target == injectErrTemplate {
			return nil, fmt.Errorf("injected error: template creation failed")
		}
		return origCreateSandboxTemplate(ctx, c, tmpl)
	}
	t.Cleanup(func() { DefaultCreateSandboxTemplate = origCreateSandboxTemplate })

	// Decorator 2: DefaultCreateCheckpoint
	origCreateCheckpoint := DefaultCreateCheckpoint
	DefaultCreateCheckpoint = func(ctx context.Context, c client.Client, cp *v1alpha1.Checkpoint) (*v1alpha1.Checkpoint, error) {
		if target, ok := ctx.Value(injectErrKey{}).(injectErrTarget); ok && target == injectErrCheckpoint {
			return nil, fmt.Errorf("injected error: checkpoint creation failed")
		}
		// After the flip the Checkpoint is the first object created (with GenerateName).
		// Apply the test override here so the rest of the flow sees a deterministic
		// Name and UID.
		if override, ok := ctx.Value(tmplOverrideKey{}).(tmplOverride); ok {
			if override.Name != "" {
				cp.Name = override.Name
				cp.GenerateName = ""
			}
			if override.UID != "" {
				cp.UID = override.UID
			}
		}
		if status, ok := ctx.Value(cpStatusKey{}).(v1alpha1.CheckpointStatus); ok {
			cp.Status = status
		}
		created, err := origCreateCheckpoint(ctx, c, cp)
		if err != nil {
			return nil, err
		}
		return created, nil
	}
	t.Cleanup(func() { DefaultCreateCheckpoint = origCreateCheckpoint })

	// identitySandbox stands in for a sandbox whose template still carries the
	// pod identity labels an older server could persist there.
	identitySandbox := newTestSandbox("test-sandbox-identity")
	identitySandbox.Spec.Template.Labels = map[string]string{
		"app":                     "keep",
		v1alpha1.LabelSandboxName: "test-sandbox-source",
		v1alpha1.LabelSandboxUID:  "source-uid",
	}

	// table-driven tests
	tests := []struct {
		name         string
		sandbox      *v1alpha1.Sandbox
		cpStatus     v1alpha1.CheckpointStatus
		tmplOverride tmplOverride
		opts         infra.CreateCheckpointOptions
		injectErr    injectErrTarget
		deleteFails  bool
		expectError  string
		postCheck    func(t *testing.T, id string, c client.Client)
	}{
		{
			name:    "successful checkpoint creation",
			sandbox: newTestSandbox("test-sandbox-1"),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-123",
			},
			tmplOverride: tmplOverride{Name: "tmpl-1", UID: "uid-1"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-123", id)
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-1"}, &cp))
				assert.Equal(t, "tmpl-1", cp.Name)
				assert.Equal(t, "test-sandbox-1", *cp.Spec.PodName)
				assert.Equal(t, "default--test-sandbox-1", cp.Annotations[v1alpha1.AnnotationSandboxID])
				assert.Empty(t, cp.OwnerReferences, "checkpoint should have no owner references")
				assert.Equal(t, "cp-id-123", cp.Labels[v1alpha1.CheckpointLabelID])
				var tmpl v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-1"}, &tmpl))
				require.Len(t, tmpl.OwnerReferences, 1)
				assert.Equal(t, "Checkpoint", tmpl.OwnerReferences[0].Kind)
				assert.Equal(t, "tmpl-1", tmpl.OwnerReferences[0].Name)
				assert.Equal(t, types.UID("uid-1"), tmpl.OwnerReferences[0].UID)
				// Verify PersistentContents: sandbox has no PersistentContents, so both template and checkpoint should be empty
				assert.Empty(t, tmpl.Spec.PersistentContents, "template PersistentContents should be empty when sandbox has no PersistentContents")
				assert.Empty(t, cp.Spec.PersistentContents, "checkpoint PersistentContents should be empty when sandbox has no PersistentContents")
			},
		},
		{
			name: "checkpoint records the short label identity of the source",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sandbox-short-id")
				sbx.Labels = map[string]string{v1alpha1.LabelSandboxID: "opaque-short-id"}
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-short",
			},
			tmplOverride: tmplOverride{Name: "tmpl-short-id", UID: "uid-short-id"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-short", id)
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-short-id"}, &cp))
				assert.Equal(t, "opaque-short-id", cp.Annotations[v1alpha1.AnnotationSandboxID])
			},
		},
		{
			name:    "checkpoint template drops the pod identity labels of the source",
			sandbox: identitySandbox,
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-identity",
			},
			tmplOverride: tmplOverride{Name: "tmpl-identity", UID: "uid-identity"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-identity", id)
				var tmpl v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-identity"}, &tmpl))
				require.NotNil(t, tmpl.Spec.Template)
				assert.NotContains(t, tmpl.Spec.Template.Labels, v1alpha1.LabelSandboxName)
				assert.NotContains(t, tmpl.Spec.Template.Labels, v1alpha1.LabelSandboxUID)
				assert.Equal(t, "keep", tmpl.Spec.Template.Labels["app"], "non-identity labels must be preserved")
				// The source may be shared through the cache; checkpointing must not
				// mutate it.
				assert.Equal(t, "test-sandbox-source", identitySandbox.Spec.Template.Labels[v1alpha1.LabelSandboxName])
				assert.Equal(t, "source-uid", identitySandbox.Spec.Template.Labels[v1alpha1.LabelSandboxUID])
			},
		},
		{
			name: "template records the pause configuration of the source",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sandbox-auto-pause")
				sbx.Spec.PauseStrategy = &v1alpha1.PauseStrategy{Type: v1alpha1.PauseStrategyHibernate}
				sbx.Spec.Probes = []v1alpha1.Probe{
					{
						Name: "Active",
						Probe: corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								Exec: &corev1.ExecAction{Command: []string{"/bin/check-active"}},
							},
							PeriodSeconds: 30,
						},
					},
				}
				sbx.Spec.AutoPausePolicy = &v1alpha1.AutoPausePolicy{
					Pause: &v1alpha1.PausePolicy{
						WhenProbedIdleState: &v1alpha1.ProbedIdleStateRule{
							Probe:             "Active",
							MessageRegex:      "^inactive$",
							ThresholdDuration: &metav1.Duration{Duration: 10 * time.Minute},
						},
					},
				}
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-auto-pause",
			},
			tmplOverride: tmplOverride{Name: "tmpl-auto-pause", UID: "uid-auto-pause"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				var tmpl v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-auto-pause"}, &tmpl))
				// The policy names a probe, so both must survive together: a template
				// carrying only one of them yields clones whose rules never fire.
				require.NotNil(t, tmpl.Spec.PauseStrategy)
				assert.Equal(t, v1alpha1.PauseStrategyHibernate, tmpl.Spec.PauseStrategy.Type)
				require.Len(t, tmpl.Spec.Probes, 1)
				assert.Equal(t, "Active", tmpl.Spec.Probes[0].Name)
				require.NotNil(t, tmpl.Spec.AutoPausePolicy)
				require.NotNil(t, tmpl.Spec.AutoPausePolicy.Pause)
				require.NotNil(t, tmpl.Spec.AutoPausePolicy.Pause.WhenProbedIdleState)
				assert.Equal(t, "Active", tmpl.Spec.AutoPausePolicy.Pause.WhenProbedIdleState.Probe)
			},
		},
		{
			name:    "checkpoint with all options",
			sandbox: newTestSandbox("test-sandbox-2"),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-opts",
			},
			tmplOverride: tmplOverride{Name: "tmpl-2", UID: "uid-2"},
			opts: infra.CreateCheckpointOptions{
				KeepRunning:        ptr.To(true),
				TTL:                ptr.To("30m"),
				PersistentContents: []string{"memory", "filesystem"},
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-opts", id)
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-2"}, &cp))
				assert.Equal(t, "tmpl-2", cp.Name)
				assert.Equal(t, "test-sandbox-2", *cp.Spec.PodName)
				assert.Empty(t, cp.OwnerReferences, "checkpoint should have no owner references")
				var tmpl v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-2"}, &tmpl))
				require.Len(t, tmpl.OwnerReferences, 1)
				assert.Equal(t, "Checkpoint", tmpl.OwnerReferences[0].Kind)
				assert.Equal(t, "tmpl-2", tmpl.OwnerReferences[0].Name)
				assert.Equal(t, types.UID("uid-2"), tmpl.OwnerReferences[0].UID)
				// Verify options
				require.NotNil(t, cp.Spec.KeepRunning)
				assert.True(t, *cp.Spec.KeepRunning)
				require.NotNil(t, cp.Spec.TtlAfterFinished)
				assert.Equal(t, "30m", *cp.Spec.TtlAfterFinished)
				// Verify PersistentContents: opts.PersistentContents should override template's PersistentContents
				assert.Empty(t, tmpl.Spec.PersistentContents, "template PersistentContents should be empty when sandbox has no PersistentContents")
				assert.Equal(t, []string{"memory", "filesystem"}, cp.Spec.PersistentContents, "checkpoint PersistentContents should use opts.PersistentContents")
			},
		},
		{
			name: "checkpoint with init runtime annotation",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sandbox-3")
				sbx.Annotations[v1alpha1.AnnotationInitRuntimeRequest] = `{"accessToken":"test-token","envVars":{"VAR1":"value1"}}`
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-rt",
			},
			tmplOverride: tmplOverride{Name: "tmpl-3", UID: "uid-3"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-rt", id)
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-3"}, &cp))
				assert.Equal(t, "tmpl-3", cp.Name)
				assert.Equal(t, "test-sandbox-3", *cp.Spec.PodName)
				assert.Empty(t, cp.OwnerReferences, "checkpoint should have no owner references")
				var tmpl v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-3"}, &tmpl))
				require.Len(t, tmpl.OwnerReferences, 1)
				assert.Equal(t, "Checkpoint", tmpl.OwnerReferences[0].Kind)
				assert.Equal(t, "tmpl-3", tmpl.OwnerReferences[0].Name)
				assert.Equal(t, types.UID("uid-3"), tmpl.OwnerReferences[0].UID)
				// Verify init runtime annotation
				assert.Equal(t, `{"accessToken":"test-token","envVars":{"VAR1":"value1"}}`, cp.Annotations[v1alpha1.AnnotationInitRuntimeRequest])
			},
		},
		{
			name: "fork checkpoint strips source runtime access token",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sandbox-fork-token")
				sbx.Annotations[v1alpha1.AnnotationInitRuntimeRequest] = `{"accessToken":"source-token","envVars":{"VAR1":"value1"}}`
				return sbx
			}(),
			cpStatus:     v1alpha1.CheckpointStatus{Phase: v1alpha1.CheckpointSucceeded, CheckpointId: "cp-id-fork-token"},
			tmplOverride: tmplOverride{Name: "tmpl-fork-token", UID: "uid-fork-token"},
			opts: infra.CreateCheckpointOptions{
				Fork:               true,
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, _ string, c client.Client) {
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-fork-token"}, &cp))
				assert.Equal(t, v1alpha1.True, cp.Labels[v1alpha1.CheckpointLabelFork])
				var initRuntimeOpts config.InitRuntimeOptions
				require.NoError(t, json.Unmarshal([]byte(cp.Annotations[v1alpha1.AnnotationInitRuntimeRequest]), &initRuntimeOpts))
				assert.Empty(t, initRuntimeOpts.AccessToken)
				assert.Equal(t, "value1", initRuntimeOpts.EnvVars["VAR1"])
			},
		},
		{
			name:    "checkpoint failed",
			sandbox: newTestSandbox("test-sandbox-4"),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:   v1alpha1.CheckpointFailed,
				Message: "disk full",
			},
			tmplOverride: tmplOverride{Name: "tmpl-4", UID: "uid-4"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			expectError: "failed",
		},
		{
			name:    "checkpoint succeeded with empty id",
			sandbox: newTestSandbox("test-sandbox-5"),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "",
			},
			tmplOverride: tmplOverride{Name: "tmpl-5", UID: "uid-5"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			expectError: "has no checkpoint id",
		},
		{
			name:    "checkpoint terminating",
			sandbox: newTestSandbox("test-sandbox-6"),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:   v1alpha1.CheckpointTerminating,
				Message: "terminating",
			},
			tmplOverride: tmplOverride{Name: "tmpl-6", UID: "uid-6"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			expectError: "failed",
		},
		{
			name:    "sandbox template creation failed",
			sandbox: newTestSandbox("test-sbx-tmpl-fail"),
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			injectErr:   injectErrTemplate,
			expectError: "failed to create sandbox template",
		},
		{
			name:    "checkpoint creation failed",
			sandbox: newTestSandbox("test-sbx-cp-fail"),
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			tmplOverride: tmplOverride{Name: "tmpl-fail", UID: "uid-fail"},
			injectErr:    injectErrCheckpoint,
			expectError:  "failed to create checkpoint",
		},
		{
			name: "checkpoint with sandbox PersistentContents - opts overrides",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sandbox-pc")
				sbx.Spec.PersistentContents = []string{"memory"}
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-pc",
			},
			tmplOverride: tmplOverride{Name: "tmpl-pc", UID: "uid-pc"},
			opts: infra.CreateCheckpointOptions{
				PersistentContents: []string{"memory", "filesystem"},
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-pc", id)
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-pc"}, &cp))
				var tmpl v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-pc"}, &tmpl))
				// Verify PersistentContents logic:
				// 1. Template should inherit from sandbox.Spec.PersistentContents
				assert.Equal(t, []string{"memory"}, tmpl.Spec.PersistentContents, "template should inherit sandbox's PersistentContents")
				// 2. Checkpoint should use opts.PersistentContents (override template's)
				assert.Equal(t, []string{"memory", "filesystem"}, cp.Spec.PersistentContents, "checkpoint should use opts.PersistentContents override")
			},
		},
		{
			name: "checkpoint with multiple runtimes",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sandbox-runtimes-multi")
				sbx.Spec.Runtimes = []v1alpha1.RuntimeConfig{
					{Name: v1alpha1.RuntimeConfigForInjectCsiMount},
					{Name: v1alpha1.RuntimeConfigForInjectAgentRuntime},
				}
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-runtimes-multi",
			},
			tmplOverride: tmplOverride{Name: "tmpl-runtimes-multi", UID: "uid-runtimes-multi"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-runtimes-multi", id)
				var tmpl v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-runtimes-multi"}, &tmpl))
				require.Len(t, tmpl.Spec.Runtimes, 2, "template should have 2 runtimes")
				assert.Equal(t, v1alpha1.RuntimeConfigForInjectCsiMount, tmpl.Spec.Runtimes[0].Name)
				assert.Equal(t, v1alpha1.RuntimeConfigForInjectAgentRuntime, tmpl.Spec.Runtimes[1].Name)
			},
		},
		{
			name: "checkpoint with single runtime",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sandbox-runtimes-single")
				sbx.Spec.Runtimes = []v1alpha1.RuntimeConfig{
					{Name: v1alpha1.RuntimeConfigForInjectAgentRuntime},
				}
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-runtimes-single",
			},
			tmplOverride: tmplOverride{Name: "tmpl-runtimes-single", UID: "uid-runtimes-single"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-runtimes-single", id)
				var tmpl v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-runtimes-single"}, &tmpl))
				require.Len(t, tmpl.Spec.Runtimes, 1, "template should have 1 runtime")
				assert.Equal(t, v1alpha1.RuntimeConfigForInjectAgentRuntime, tmpl.Spec.Runtimes[0].Name)
			},
		},
		{
			name: "checkpoint with no runtimes",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sandbox-runtimes-none")
				// No Runtimes set
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-runtimes-none",
			},
			tmplOverride: tmplOverride{Name: "tmpl-runtimes-none", UID: "uid-runtimes-none"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-runtimes-none", id)
				var tmpl v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-runtimes-none"}, &tmpl))
				assert.Nil(t, tmpl.Spec.Runtimes, "template Runtimes should be nil when sandbox has no Runtimes")
			},
		},
		{
			name: "checkpoint with CSI mount annotation - propagated to checkpoint",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sandbox-csi")
				sbx.Annotations[models.ExtensionKeyClaimWithCSIMount_MountConfig] = `[{"driver":"nfs","source":"/data"}]`
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-csi",
			},
			tmplOverride: tmplOverride{Name: "tmpl-csi", UID: "uid-csi"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-csi", id)
				// Verify CSI mount annotation is propagated to checkpoint
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-csi"}, &cp))
				assert.Equal(t, `[{"driver":"nfs","source":"/data"}]`, cp.Annotations[models.ExtensionKeyClaimWithCSIMount_MountConfig],
					"CSI mount annotation should be propagated to checkpoint")
			},
		},
		{
			name:    "checkpoint without CSI mount annotation - checkpoint has no CSI annotation",
			sandbox: newTestSandbox("test-sandbox-no-csi"),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-no-csi",
			},
			tmplOverride: tmplOverride{Name: "tmpl-no-csi", UID: "uid-no-csi"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-no-csi", id)
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-no-csi"}, &cp))
				assert.Empty(t, cp.Annotations[models.ExtensionKeyClaimWithCSIMount_MountConfig],
					"checkpoint should not have CSI mount annotation when sandbox doesn't have one")
			},
		},
		{
			name: "checkpoint with sandbox PersistentContents - inherit from template",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sandbox-inherit")
				sbx.Spec.PersistentContents = []string{"filesystem"}
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-inherit",
			},
			tmplOverride: tmplOverride{Name: "tmpl-inherit", UID: "uid-inherit"},
			opts: infra.CreateCheckpointOptions{
				// No PersistentContents in opts, should inherit from template
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-inherit", id)
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-inherit"}, &cp))
				var tmpl v1alpha1.SandboxTemplate
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-inherit"}, &tmpl))
				// Verify PersistentContents logic:
				// 1. Template should inherit from sandbox.Spec.PersistentContents
				assert.Equal(t, []string{"filesystem"}, tmpl.Spec.PersistentContents, "template should inherit sandbox's PersistentContents")
				// 2. Checkpoint should inherit from template (opts.PersistentContents is empty)
				assert.Equal(t, []string{"filesystem"}, cp.Spec.PersistentContents, "checkpoint should inherit template's PersistentContents when opts is empty")
			},
		},
		{
			name:         "refresh failure submits deletion",
			sandbox:      newTestSandbox("refresh-fail"),
			tmplOverride: tmplOverride{Name: "refresh-fail"},
			cpStatus:     v1alpha1.CheckpointStatus{Phase: v1alpha1.CheckpointSucceeded, CheckpointId: "ready-id"},
			injectErr:    injectErrRefresh,
			expectError:  "failed to refresh checkpoint",
		},
		{
			name:        "refreshed checkpoint is pending with an id",
			sandbox:     newTestSandbox("pending"),
			cpStatus:    v1alpha1.CheckpointStatus{Phase: v1alpha1.CheckpointSucceeded, CheckpointId: "ready-id"},
			injectErr:   injectPending,
			expectError: "is not ready after wait",
		},
		{
			name:        "refreshed checkpoint succeeded without an id",
			sandbox:     newTestSandbox("empty-id"),
			cpStatus:    v1alpha1.CheckpointStatus{Phase: v1alpha1.CheckpointSucceeded, CheckpointId: "ready-id"},
			injectErr:   injectEmptyID,
			expectError: "is not ready after wait",
		},
		{
			name:        "refreshed checkpoint is deleting with a ready id",
			sandbox:     newTestSandbox("deleting"),
			cpStatus:    v1alpha1.CheckpointStatus{Phase: v1alpha1.CheckpointSucceeded, CheckpointId: "ready-id"},
			injectErr:   injectDeleting,
			expectError: "is not ready after wait",
		},
		{
			name:         "template creation failure includes cleanup error",
			sandbox:      newTestSandbox("test-sbx-tmpl-fail-cleanup-err"),
			tmplOverride: tmplOverride{Name: "tmpl-cleanup-err", UID: "uid-cleanup-err"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			injectErr:   injectErrTemplate,
			deleteFails: true,
			expectError: "failed to create sandbox template",
			postCheck: func(t *testing.T, id string, c client.Client) {
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-cleanup-err"}, &cp),
					"checkpoint remains when cleanup delete fails")
			},
		},
		{
			name: "sandbox identity labels - name fits the label-value limit",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox("test-sbx-labels-short")
				sbx.UID = types.UID("2f6b0f3a-7d19-4c62-9b8e-5a41c0d7e213")
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-labels-short",
			},
			tmplOverride: tmplOverride{Name: "tmpl-labels-short", UID: "uid-labels-short"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-labels-short", id)
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-labels-short"}, &cp))
				assert.Equal(t, "2f6b0f3a-7d19-4c62-9b8e-5a41c0d7e213", cp.Labels[v1alpha1.CheckpointLabelSandboxUID])
				assert.Equal(t, "test-sbx-labels-short", cp.Labels[v1alpha1.CheckpointLabelSandboxName])
			},
		},
		{
			name: "sandbox identity labels - name exceeds the label-value limit",
			sandbox: func() *v1alpha1.Sandbox {
				sbx := newTestSandbox(strings.Repeat("a", 100))
				sbx.UID = types.UID("8c1d4e60-3b57-4a2f-9e08-6d24b7f1a359")
				return sbx
			}(),
			cpStatus: v1alpha1.CheckpointStatus{
				Phase:        v1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id-labels-long",
			},
			tmplOverride: tmplOverride{Name: "tmpl-labels-long", UID: "uid-labels-long"},
			opts: infra.CreateCheckpointOptions{
				WaitSuccessTimeout: 5 * time.Second,
			},
			postCheck: func(t *testing.T, id string, c client.Client) {
				assert.Equal(t, "cp-id-labels-long", id)
				var cp v1alpha1.Checkpoint
				require.NoError(t, c.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: "tmpl-labels-long"}, &cp))
				// The over-long name must be dropped rather than invalidate the Checkpoint.
				for k, v := range cp.Labels {
					assert.Empty(t, validation.IsQualifiedName(k), "label key %q must be valid", k)
					assert.Empty(t, validation.IsValidLabelValue(v), "label value for %q must be valid", v)
				}
				assert.Equal(t, "8c1d4e60-3b57-4a2f-9e08-6d24b7f1a359", cp.Labels[v1alpha1.CheckpointLabelSandboxUID])
				assert.NotContains(t, cp.Labels, v1alpha1.CheckpointLabelSandboxName)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			cacheClient, ok := fc.(client.WithWatch)
			require.True(t, ok)
			provider := &apiReaderOverrideCache{Provider: cache, client: interceptor.NewClient(cacheClient, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if err := c.Get(ctx, key, obj, opts...); err != nil {
						return err
					}
					if cp, ok := obj.(*v1alpha1.Checkpoint); ok {
						switch tt.injectErr {
						case injectErrRefresh:
							return apierrors.NewServiceUnavailable("injected refresh failure")
						case injectPending:
							cp.Status.Phase = v1alpha1.CheckpointPending
						case injectEmptyID:
							cp.Status.CheckpointId = ""
						case injectDeleting:
							cp.DeletionTimestamp = ptr.To(metav1.Now())
						}
					}
					return nil
				},
			})}

			if tt.deleteFails {
				origTimeout := claim.DefaultCleanupTimeout
				claim.DefaultCleanupTimeout = 200 * time.Millisecond
				t.Cleanup(func() { claim.DefaultCleanupTimeout = origTimeout })
			}

			deletes := 0
			deleteErr := errors.New("injected delete failure")
			origDel := DefaultDeleteCheckpointCR
			DefaultDeleteCheckpointCR = func(ctx context.Context, c client.Client, namespace, name string) error {
				deletes++
				require.NoError(t, ctx.Err(), "cleanup must have an active context")
				if tt.deleteFails {
					return deleteErr
				}
				return origDel(ctx, c, namespace, name)
			}
			t.Cleanup(func() { DefaultDeleteCheckpointCR = origDel })

			ctx := t.Context()
			ctx = context.WithValue(ctx, cpStatusKey{}, tt.cpStatus)
			ctx = context.WithValue(ctx, tmplOverrideKey{}, tt.tmplOverride)
			if tt.injectErr != "" {
				ctx = context.WithValue(ctx, injectErrKey{}, tt.injectErr)
			}

			id, err := AsSandbox(tt.sandbox, provider).CreateCheckpoint(ctx, tt.opts)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				assert.Empty(t, id)
				if tt.injectErr != injectErrCheckpoint {
					assert.Greater(t, deletes, 0, "deletion must be submitted before returning")
				}
				if tt.deleteFails {
					assert.ErrorIs(t, err, deleteErr)
				} else {
					list := &v1alpha1.CheckpointList{}
					require.NoError(t, fc.List(t.Context(), list))
					assert.Empty(t, list.Items)
				}
			} else {
				require.NoError(t, err)
				assert.Zero(t, deletes, "successful checkpoint must be retained")
			}
			if tt.postCheck != nil {
				tt.postCheck(t, id, fc)
			}
		})
	}
}

func TestCreateCheckpoint_WaitFailureCleanup(t *testing.T) {
	for _, tt := range []struct {
		name        string
		cancel      bool
		finalizer   bool
		retryDelete bool
	}{
		{name: "canceled request", cancel: true},
		{name: "finalizer does not block return", finalizer: true},
		{name: "transient delete failure", retryDelete: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			origCreate := DefaultCreateCheckpoint
			DefaultCreateCheckpoint = func(ctx context.Context, c client.Client, cp *v1alpha1.Checkpoint) (*v1alpha1.Checkpoint, error) {
				if tt.finalizer {
					cp.Finalizers = []string{"test.example/cleanup"}
				}
				return origCreate(ctx, c, cp)
			}
			origTemplate := DefaultCreateSandboxTemplate
			DefaultCreateSandboxTemplate = func(ctx context.Context, c client.Client, tmpl *v1alpha1.SandboxTemplate) (*v1alpha1.SandboxTemplate, error) {
				created, err := origTemplate(ctx, c, tmpl)
				if tt.cancel {
					cancel()
				}
				return created, err
			}
			deletes := 0
			var firstDelete time.Time
			origDelete := DefaultDeleteCheckpointCR
			DefaultDeleteCheckpointCR = func(ctx context.Context, c client.Client, namespace, name string) error {
				deletes++
				require.NoError(t, ctx.Err())
				_, hasDeadline := ctx.Deadline()
				require.True(t, hasDeadline, "cleanup must be bounded")
				if firstDelete.IsZero() {
					firstDelete = time.Now()
				}
				// Outlast retry.DefaultBackoff (~300ms) so a cleanup that gives up
				// after that window cannot pass.
				if tt.retryDelete && time.Since(firstDelete) < 500*time.Millisecond {
					return apierrors.NewServiceUnavailable("temporary failure")
				}
				return origDelete(ctx, c, namespace, name)
			}
			t.Cleanup(func() {
				DefaultCreateCheckpoint = origCreate
				DefaultCreateSandboxTemplate = origTemplate
				DefaultDeleteCheckpointCR = origDelete
			})

			started := time.Now()
			id, err := CreateCheckpoint(ctx, newTestSandbox("wait-failure"), cache,
				infra.CreateCheckpointOptions{WaitSuccessTimeout: 10 * time.Millisecond})
			if tt.finalizer {
				assert.Less(t, time.Since(started), 2*time.Second, "cleanup must not wait for physical deletion")
			}
			require.Error(t, err)
			assert.Empty(t, id)
			if tt.cancel {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorContains(t, err, "timed out after 10ms")
				require.ErrorContains(t, err, "Check the sandbox status")
			}
			wantDeletes := 1
			if tt.retryDelete {
				wantDeletes++
			}
			assert.Equal(t, wantDeletes, deletes)
			list := &v1alpha1.CheckpointList{}
			require.NoError(t, fc.List(t.Context(), list))
			if tt.finalizer {
				require.Len(t, list.Items, 1)
				assert.NotNil(t, list.Items[0].DeletionTimestamp)
			} else {
				assert.Empty(t, list.Items)
			}
			cache.GetWaitHooks().Range(func(key, value any) bool {
				t.Errorf("wait hook retained after failure: %v", key)
				return true
			})
		})
	}
}

func TestPatchCheckpointIDLabel(t *testing.T) {
	for _, tt := range []struct {
		name   string
		labels map[string]string
	}{
		{name: "existing labels", labels: map[string]string{"existing": "label"}},
		{name: "nil labels"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			cp := &v1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: "cp-patch-label", Namespace: "default", Labels: tt.labels},
			}
			require.NoError(t, fc.Create(t.Context(), cp))
			cp.Status.CheckpointId = "cp-id-patch"

			// The production cache serves reads with UnsafeDisableDeepCopy, so the
			// object handed to patchCheckpointIDLabel may share its Labels map with
			// the informer store and must be treated as read-only.
			before := cp.DeepCopy()
			require.NoError(t, patchCheckpointIDLabel(t.Context(), fc, cp))
			assert.Equal(t, before.Labels, cp.Labels, "the passed object must stay unmutated")

			updated := &v1alpha1.Checkpoint{}
			require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(cp), updated))
			assert.Equal(t, "cp-id-patch", updated.Labels[v1alpha1.CheckpointLabelID])
			for key, value := range before.Labels {
				assert.Equal(t, value, updated.Labels[key])
			}
		})
	}
}

func TestCloneSandboxAdmissionUsesPersistedLockString(t *testing.T) {
	testInfra, fc := NewTestInfra(t, config.SandboxManagerOptions{
		MaxClaimWorkers: 1,
		MaxCreateQPS:    1000,
	})
	checkpointID := "clone-lockstring-precondition"
	createCloneTestCheckpoint(t, fc, testInfra.Cache, checkpointID)

	origCreateSandbox := DefaultCreateSandbox
	t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

	DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
		sbx.Name = "clone-lockstring-sbx"
		created, err := origCreateSandbox(ctx, sbx, c)
		if err != nil {
			return nil, err
		}
		created.Status = v1alpha1.SandboxStatus{
			Phase:              v1alpha1.SandboxRunning,
			ObservedGeneration: created.Generation,
			Conditions: []metav1.Condition{{
				Type:   string(v1alpha1.SandboxConditionReady),
				Status: metav1.ConditionTrue,
				Reason: v1alpha1.SandboxReadyReasonPodReady,
			}},
			PodInfo: v1alpha1.PodInfo{PodIP: "1.2.3.4"},
		}
		require.NoError(t, c.Status().Update(ctx, created))
		return created, nil
	}

	var acquired string
	quota := newAdmissionQuotaTracker(t, 1)
	origAcquire := quota.admission().Acquire
	opts, err := ValidateAndInitCloneOptions(infra.CloneSandboxOptions{
		User:         "user-1",
		CheckPointID: checkpointID,
		Admission: &infra.SandboxAdmission{
			Acquire: func(ctx context.Context, lockString string, res infra.SandboxResource) error {
				acquired = lockString
				return origAcquire(ctx, lockString, res)
			},
			Release: quota.admission().Release,
		},
		WaitReadyTimeout:        20 * time.Millisecond,
		CloneTimeout:            time.Second,
		ReserveFailedSandboxFor: ptr.To(consts.ReserveFailedSandboxNever),
	})
	require.NoError(t, err)

	sbx, _, err := testInfra.CloneSandbox(t.Context(), opts)
	require.NoError(t, err)
	require.NotNil(t, sbx)
	require.NotEmpty(t, acquired)
	assert.Equal(t, acquired, sbx.GetAnnotations()[v1alpha1.AnnotationLock])
}

//goland:noinspection GoDeprecation
func TestCloneSandbox_SecurityToken(t *testing.T) {
	utestutils.InitLogOutput()

	// Enable SecurityIdentityProviderGate for all sub-tests
	require.NoError(t, utilfeature.DefaultMutableFeatureGate.Set("SecurityIdentityProvider=true"))
	t.Cleanup(func() {
		require.NoError(t, utilfeature.DefaultMutableFeatureGate.Set("SecurityIdentityProvider=false"))
	})

	checkpointID := "clone-sec-token-cp"
	user := "test-user"

	tests := []struct {
		name         string
		mockProvider *mockIdentityProvider
		addAgentName bool
		expectError  string
		postCheck    func(t *testing.T, sbx infra.Sandbox, metrics CloneAttemptMetrics)
	}{
		{
			name: "issue security token success and propagate",
			mockProvider: &mockIdentityProvider{
				issueTokenFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error) {
					return &identity.TokenResponse{AccessToken: "clone-secure-token-123"}, nil
				},
				propagateFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox, tokenResp *identity.TokenResponse) error {
					return nil
				},
			},
			addAgentName: true,
			postCheck: func(t *testing.T, sbx infra.Sandbox, metrics CloneAttemptMetrics) {
				annotations := sbx.GetAnnotations()
				// SecurityToken metrics should be recorded
				assert.Greater(t, metrics.SecurityToken, time.Duration(0))
				// TokenRefreshStatus annotation should be set
				raw := annotations[identity.AgentKeyTokenRefreshStatus]
				assert.NotEmpty(t, raw)
				var decoded identity.TokenRefreshStatus
				require.NoError(t, json.Unmarshal([]byte(raw), &decoded))
			},
		},
		{
			name: "issue security token failure returns retriable error",
			mockProvider: &mockIdentityProvider{
				issueTokenFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error) {
					return nil, fmt.Errorf("identity provider unavailable")
				},
				propagateFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox, tokenResp *identity.TokenResponse) error {
					t.Fatalf("PropagateSecurityToken must not be called when IssueToken fails")
					return nil
				},
			},
			addAgentName: true,
			expectError:  "failed to issue security token",
		},
		{
			name: "propagate security token failure returns retriable error",
			mockProvider: &mockIdentityProvider{
				issueTokenFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error) {
					return &identity.TokenResponse{AccessToken: "clone-secure-token-456"}, nil
				},
				propagateFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox, tokenResp *identity.TokenResponse) error {
					return fmt.Errorf("propagation failed")
				},
			},
			addAgentName: true,
			expectError:  "propagation failed",
		},
		{
			name: "skips security token issuance when agent-name annotation is absent",
			mockProvider: &mockIdentityProvider{
				issueTokenFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox) (*identity.TokenResponse, error) {
					t.Fatalf("IssueToken must not be called when agent-name annotation is absent")
					return nil, nil
				},
				propagateFunc: func(ctx context.Context, sbx *v1alpha1.Sandbox, tokenResp *identity.TokenResponse) error {
					t.Fatalf("PropagateSecurityToken must not be called when agent-name annotation is absent")
					return nil
				},
			},
			addAgentName: false,
			postCheck: func(t *testing.T, sbx infra.Sandbox, metrics CloneAttemptMetrics) {
				annotations := sbx.GetAnnotations()
				assert.Empty(t, annotations[identity.AgentKeyTokenRefreshStatus],
					"TokenRefreshStatus annotation must NOT be written when the provider branch is skipped")
				assert.Equal(t, time.Duration(0), metrics.SecurityToken,
					"SecurityToken metric must remain zero when the provider branch is skipped")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup runtime server for InitRuntime
			server := testutils.NewTestRuntimeServer(testutils.TestRuntimeServerOptions{
				RunCommandResult:      runtime.RunCommandResult{PID: 1, Exited: true},
				RunCommandImmediately: true,
			})
			defer server.Close()

			// Save and restore the registered provider
			identity.RegisterProvider(tt.mockProvider)
			t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })

			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())

			// Create SandboxTemplate with same name as checkpoint
			sbt := &v1alpha1.SandboxTemplate{
				ObjectMeta: metav1.ObjectMeta{
					Name:      checkpointID,
					Namespace: "default",
				},
				Spec: v1alpha1.SandboxTemplateSpec{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "main", Image: "test-image"},
							},
						},
					},
				},
			}
			require.NoError(t, fc.Create(t.Context(), sbt))

			// Create Checkpoint
			cp := &v1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{
					Name:      checkpointID,
					Namespace: "default",
					Labels: map[string]string{
						v1alpha1.LabelSandboxTemplate: checkpointID,
					},
				},
				Status: v1alpha1.CheckpointStatus{
					CheckpointId: checkpointID,
				},
			}
			require.NoError(t, fc.Create(t.Context(), cp))
			require.Eventually(t, func() bool {
				_, err := cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: checkpointID})
				return err == nil
			}, time.Second, 10*time.Millisecond)

			// Decorator: DefaultCreateSandbox - set sandbox ready after creation and
			// optionally add the agent-name annotation to opt into the identity provider path.
			origCreateSandbox := DefaultCreateSandbox
			DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
				if sbx.Annotations == nil {
					sbx.Annotations = map[string]string{}
				}
				sbx.Annotations[v1alpha1.AnnotationRuntimeURL] = server.URL
				if tt.addAgentName {
					sbx.Annotations[identity.AnnotationAgentName] = "test-agent"
				}
				created, err := origCreateSandbox(ctx, sbx, c)
				if err != nil {
					return nil, err
				}
				// Update Sandbox status to Ready
				created.Status = v1alpha1.SandboxStatus{
					Phase:              v1alpha1.SandboxRunning,
					ObservedGeneration: created.Generation,
					Conditions: []metav1.Condition{
						{
							Type:   string(v1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
							Reason: v1alpha1.SandboxReadyReasonPodReady,
						},
					},
					PodInfo: v1alpha1.PodInfo{
						PodIP: "1.2.3.4",
					},
				}
				if err = c.Status().Update(ctx, created); err != nil {
					return nil, err
				}
				return created, nil
			}
			t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

			opts := infra.CloneSandboxOptions{
				User:             user,
				CheckPointID:     checkpointID,
				WaitReadyTimeout: 30 * time.Second,
				CloneTimeout:     500 * time.Millisecond,
			}

			ctx, cancel := context.WithTimeout(t.Context(), opts.CloneTimeout)
			defer cancel()

			sbx, metrics, cloneErr := CloneSandbox(ctx, opts, cache)
			assertCloneAttemptTotalConsistent(t, metrics)

			if tt.expectError != "" {
				require.Error(t, cloneErr)
				assert.Contains(t, cloneErr.Error(), tt.expectError)
				var retryErr claim.RetriableError
				assert.True(t, errors.As(cloneErr, &retryErr), "error should be a claim.RetriableError")
			} else {
				require.NoError(t, cloneErr)
				require.NotNil(t, sbx)
			}

			if tt.postCheck != nil {
				tt.postCheck(t, sbx, metrics)
			}
		})
	}
}

func TestCloneSandbox_TrafficAccessToken(t *testing.T) {
	const expiration = "2099-01-01T00:00:00Z"
	const tokenValidity = 45 * time.Minute

	tests := []struct {
		name              string
		checkpointSetting string
		providerResponse  *identity.TokenResponse
		providerError     error
		expectError       string
		expectToken       bool
		expectInterrupted bool
	}{
		{
			name:              "issues token for cloned sandbox identity",
			checkpointSetting: v1alpha1.True,
			providerResponse:  &identity.TokenResponse{AccessToken: "clone-traffic-token", AccessTokenExpiration: expiration},
			expectToken:       true,
		},
		{
			name:              "skips issuance when JWT auth is disabled",
			checkpointSetting: v1alpha1.False,
		},
		{
			name:              "provider error fails clone",
			checkpointSetting: v1alpha1.True,
			providerError:     errors.New("traffic token provider unavailable"),
			expectError:       "traffic token provider unavailable",
		},
		{
			name:              "context cancellation is preserved",
			checkpointSetting: v1alpha1.True,
			providerError:     context.Canceled,
			expectError:       context.Canceled.Error(),
			expectInterrupted: true,
		},
		{
			name:              "empty token fails clone",
			checkpointSetting: v1alpha1.True,
			providerResponse:  &identity.TokenResponse{AccessTokenExpiration: expiration},
			expectError:       "empty access token",
		},
		{
			name:              "invalid expiration fails clone",
			checkpointSetting: v1alpha1.True,
			providerResponse:  &identity.TokenResponse{AccessToken: "clone-traffic-token", AccessTokenExpiration: "not-a-time"},
			expectError:       "invalid access token expiration",
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache, fc, err := cachetest.NewTestCache(t)
			require.NoError(t, err)
			require.NoError(t, cache.Run(t.Context()))
			defer cache.Stop(t.Context())

			checkpointID := fmt.Sprintf("clone-traffic-token-%d", i)
			createCloneTestCheckpoint(t, fc, cache, checkpointID)
			cp := &v1alpha1.Checkpoint{}
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: checkpointID}, cp))
			cp.Annotations = map[string]string{identity.AnnotationEnableJwtAuth: tt.checkpointSetting}
			require.NoError(t, fc.Update(t.Context(), cp))
			require.Eventually(t, func() bool {
				cached, err := cache.GetCheckpoint(t.Context(), infracache.GetCheckpointOptions{CheckpointID: checkpointID})
				return err == nil && cached.GetAnnotations()[identity.AnnotationEnableJwtAuth] == tt.checkpointSetting
			}, time.Second, 10*time.Millisecond)

			sandboxName := fmt.Sprintf("cloned-traffic-token-%d", i)
			sandboxUID := types.UID(fmt.Sprintf("cloned-uid-%d", i))
			providerCalled := false
			identity.RegisterProvider(&mockIdentityProvider{
				issueTokenWithOptsFunc: func(_ context.Context, sbx *v1alpha1.Sandbox, opts identity.TokenOptions) (*identity.TokenResponse, error) {
					providerCalled = true
					assert.Equal(t, identity.TokenKindAccessToken, opts.Kind)
					assert.Equal(t, tokenValidity, opts.RequestedValidity)
					assert.Equal(t, sandboxName, sbx.Name)
					assert.Equal(t, sandboxUID, sbx.UID)
					return tt.providerResponse, tt.providerError
				},
			})
			t.Cleanup(func() { identity.RegisterProvider(identity.NewDefaultIdentityProvider()) })

			origCreateSandbox := DefaultCreateSandbox
			DefaultCreateSandbox = func(ctx context.Context, sbx *v1alpha1.Sandbox, c client.Client) (*v1alpha1.Sandbox, error) {
				sbx.Name = sandboxName
				sbx.UID = sandboxUID
				created, createErr := origCreateSandbox(ctx, sbx, c)
				if createErr != nil {
					return nil, createErr
				}
				markSandboxReadyForTest(t, ctx, c, created, "1.2.3.4")
				return created, nil
			}
			t.Cleanup(func() { DefaultCreateSandbox = origCreateSandbox })

			sbx, metrics, cloneErr := CloneSandbox(t.Context(), infra.CloneSandboxOptions{
				User:                       "test-user",
				CheckPointID:               checkpointID,
				WaitReadyTimeout:           time.Second,
				ReserveFailedSandboxFor:    ptr.To(consts.ReserveFailedSandboxNever),
				TrafficAccessTokenValidity: tokenValidity,
			}, cache)
			assertCloneAttemptTotalConsistent(t, metrics)

			if tt.expectError != "" {
				require.Error(t, cloneErr)
				assert.Contains(t, cloneErr.Error(), tt.expectError)
				assert.Nil(t, sbx)
				assert.True(t, providerCalled)
				var retryErr claim.RetriableError
				if tt.expectInterrupted {
					assert.ErrorIs(t, cloneErr, context.Canceled)
					assert.False(t, errors.As(cloneErr, &retryErr))
				} else {
					assert.True(t, errors.As(cloneErr, &retryErr))
				}
				stored := &v1alpha1.Sandbox{}
				deleteErr := fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: sandboxName}, stored)
				assert.True(t, apierrors.IsNotFound(deleteErr), "failed clone must clean up the new sandbox")
				return
			}

			require.NoError(t, cloneErr)
			require.NotNil(t, sbx)
			assert.Equal(t, tt.expectToken, providerCalled)
			if tt.expectToken {
				assert.Equal(t, "clone-traffic-token", sbx.GetTrafficAccessToken())
				assert.Equal(t, expiration, sbx.GetTrafficAccessTokenExpiration())
				assert.Greater(t, metrics.TrafficToken, time.Duration(0))
			} else {
				assert.Empty(t, sbx.GetTrafficAccessToken())
				assert.Empty(t, sbx.GetTrafficAccessTokenExpiration())
				assert.Zero(t, metrics.TrafficToken)
			}
			stored := &v1alpha1.Sandbox{}
			require.NoError(t, fc.Get(t.Context(), types.NamespacedName{Namespace: "default", Name: sandboxName}, stored))
			for _, value := range stored.Annotations {
				assert.NotEqual(t, sbx.GetTrafficAccessToken(), value)
				assert.NotEqual(t, sbx.GetTrafficAccessTokenExpiration(), value)
			}
		})
	}
}

func TestPauseResumeLifecycleExcludesUpgradeHooks(t *testing.T) {
	lifecycle := &v1alpha1.SandboxLifecycle{
		PrePause:    &v1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"flush"}}},
		PostResume:  &v1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"restore"}}},
		PreUpgrade:  &v1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"backup"}}},
		PostUpgrade: &v1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"migrate"}}},
	}

	copied := pauseResumeLifecycle(lifecycle)
	require.NotNil(t, copied)
	assert.Equal(t, []string{"flush"}, copied.PrePause.Exec.Command)
	assert.Equal(t, []string{"restore"}, copied.PostResume.Exec.Command)
	assert.Nil(t, copied.PreUpgrade)
	assert.Nil(t, copied.PostUpgrade)

	copied.PrePause.Exec.Command[0] = "changed"
	assert.Equal(t, []string{"flush"}, lifecycle.PrePause.Exec.Command)
}
