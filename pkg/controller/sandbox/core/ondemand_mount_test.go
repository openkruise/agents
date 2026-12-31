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

package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/csiutils"
	utilruntime "github.com/openkruise/agents/pkg/utils/runtime"
)

const testOndemandCSIDriver = "test.ondemand.csi.driver"

func testOndemandScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	return scheme
}

func testOndemandRegistry() storages.VolumeMountProviderRegistry {
	registry := storages.NewStorageProvider()
	registry.RegisterProvider(testOndemandCSIDriver, &storages.MountProvider{})
	return registry
}

func testOndemandPV(name string) *corev1.PersistentVolume {
	return testOndemandPVWithDriver(name, testOndemandCSIDriver)
}

func testOndemandPVWithDriver(name, driver string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:       driver,
					VolumeHandle: name,
				},
			},
		},
	}
}

func ondemandHashFor(t *testing.T, mounts []agentsv1alpha1.CSIMountConfig) string {
	t.Helper()
	hash, err := OndemandMountConfigHash(mounts)
	require.NoError(t, err)
	return hash
}

func ondemandConditionFor(reason string) metav1.Condition {
	return ondemandConditionForType(string(agentsv1alpha1.SandboxConditionOndemandVolumesMount), reason)
}

func ondemandAppendConditionFor(reason string) metav1.Condition {
	return ondemandConditionForType(string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend), reason)
}

func ondemandConditionForType(condType, reason string) metav1.Condition {
	status := metav1.ConditionTrue
	message := ondemandMountConditionSucceededMessage
	switch reason {
	case agentsv1alpha1.SandboxOndemandVolumesMountReasonPending:
		status = metav1.ConditionFalse
		message = ondemandMountConditionPendingMessage
	case agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected:
		status = metav1.ConditionFalse
		message = ondemandMountConditionRejectedMessage
	case agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed:
		status = metav1.ConditionFalse
		message = ondemandMountConditionFailedMessage
	}
	return metav1.Condition{
		Type:    condType,
		Status:  status,
		Reason:  reason,
		Message: message,
	}
}

func TestValidateOndemandVolumesMount(t *testing.T) {
	mountA := agentsv1alpha1.CSIMountConfig{PvName: "pv-a", MountPath: "/data/a"}
	mountB := agentsv1alpha1.CSIMountConfig{PvName: "pv-b", MountPath: "/data/b"}

	tests := []struct {
		name    string
		mounts  []agentsv1alpha1.CSIMountConfig
		wantErr string
	}{
		{name: "empty list is valid"},
		{name: "valid single mount", mounts: []agentsv1alpha1.CSIMountConfig{mountA}},
		{name: "valid multiple mounts", mounts: []agentsv1alpha1.CSIMountConfig{mountA, mountB}},
		{
			name:    "empty mountPath is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a"}},
			wantErr: "empty mountPath",
		},
		{
			name:    "relative mountPath is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "data/a"}},
			wantErr: `invalid mountPath "data/a"`,
		},
		{
			name:    "traversal mountPath is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/../etc/shadow"}},
			wantErr: "must not contain '..' segments",
		},
		{
			name:    "NUL mountPath is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/\x00x"}},
			wantErr: "must not contain NUL bytes",
		},
		{
			name:    "root mountPath is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/"}},
			wantErr: "must not be the filesystem root",
		},
		{
			name:    "unnormalized mountPath is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a/"}},
			wantErr: `is not normalized; use "/data/a"`,
		},
		{
			name:    "protected mountPath is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/etc/ondemand"}},
			wantErr: "conflicts with protected path",
		},
		{
			name:    "empty pvName is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{MountPath: "/data/a"}},
			wantErr: `mountPath "/data/a" has an empty pvName`,
		},
		{
			name:    "overlong mountPath is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/" + strings.Repeat("a", maxOndemandMountPathLen)}},
			wantErr: "mountPath is too long",
		},
		{
			name:    "overlong subPath is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", SubPath: strings.Repeat("s", maxOndemandMountSubPathLen+1)}},
			wantErr: "subPath for mountPath",
		},
		{
			name:    "overlong pvName is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: strings.Repeat("p", maxOndemandMountPvNameLen+1), MountPath: "/data/a"}},
			wantErr: "pvName for mountPath",
		},
		{
			name:    "overlong mountPath component is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/" + strings.Repeat("a", maxOndemandMountPathComponentLen+1)}},
			wantErr: "path component too long",
		},
		{
			name:    "overlong mountID is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", MountID: strings.Repeat("m", maxOndemandMountIDLen+1)}},
			wantErr: "mountID for mountPath",
		},
		{
			name: "too many attributes are rejected",
			mounts: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a",
				Attributes: func() map[string]string {
					m := make(map[string]string, maxOndemandMountAttributes+1)
					for i := 0; i <= maxOndemandMountAttributes; i++ {
						m[fmt.Sprintf("k%d", i)] = "v"
					}
					return m
				}()}},
			wantErr: "attributes; the limit is",
		},
		{
			name:    "empty attribute key is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{"": "v"}}},
			wantErr: "attribute key of invalid length",
		},
		{
			name:    "overlong attribute key is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{strings.Repeat("k", maxOndemandMountAttributeKeyLen+1): "v"}}},
			wantErr: "attribute key of invalid length",
		},
		{
			name:    "overlong attribute value is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{"k": strings.Repeat("v", maxOndemandMountAttributeValueLen+1)}}},
			wantErr: "attribute value too long",
		},
		{
			name:    "duplicate incoming mountPath is rejected",
			mounts:  []agentsv1alpha1.CSIMountConfig{mountA, mountA},
			wantErr: `declares mountPath "/data/a" more than once`,
			// duplicate is checked before normalization; error message matches.
		},
		{
			name: "ancestor/descendant mountPaths are rejected",
			mounts: []agentsv1alpha1.CSIMountConfig{
				{PvName: "pv-a", MountPath: "/data"},
				{PvName: "pv-b", MountPath: "/data/sub"},
			},
			wantErr: `mountPath "/data" overlaps with mountPath "/data/sub"`,
		},
		{
			name: "ancestor/descendant mountPaths in reverse order are rejected",
			mounts: []agentsv1alpha1.CSIMountConfig{
				{PvName: "pv-b", MountPath: "/data/sub"},
				{PvName: "pv-a", MountPath: "/data"},
			},
			wantErr: `mountPath "/data/sub" overlaps with mountPath "/data"`,
		},
		{
			name: "sibling mountPaths sharing a string prefix are allowed",
			mounts: []agentsv1alpha1.CSIMountConfig{
				{PvName: "pv-a", MountPath: "/data"},
				{PvName: "pv-b", MountPath: "/data2"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateOndemandVolumesMount(tt.mounts)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestOndemandMountPathsOverlap(t *testing.T) {
	tests := []struct {
		first  string
		second string
		want   bool
	}{
		{first: "/data", second: "/data", want: false},
		{first: "/data", second: "/data/sub", want: true},
		{first: "/data/sub", second: "/data", want: true},
		{first: "/data", second: "/data2", want: false},
		{first: "/data/a", second: "/data/b", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.first+" vs "+tt.second, func(t *testing.T) {
			assert.Equal(t, tt.want, ondemandMountPathsOverlap(tt.first, tt.second))
		})
	}
}

func TestOndemandMountConfigHash(t *testing.T) {
	mountA := agentsv1alpha1.CSIMountConfig{PvName: "pv-a", MountPath: "/data/a"}
	mountB := agentsv1alpha1.CSIMountConfig{PvName: "pv-b", MountPath: "/data/b"}
	h1, err := OndemandMountConfigHash([]agentsv1alpha1.CSIMountConfig{mountA, mountB})
	require.NoError(t, err)
	h2, err := OndemandMountConfigHash([]agentsv1alpha1.CSIMountConfig{mountB, mountA})
	require.NoError(t, err)
	assert.Equal(t, h1, h2, "hash must not depend on entry order")
	h3, err := OndemandMountConfigHash([]agentsv1alpha1.CSIMountConfig{mountA})
	require.NoError(t, err)
	assert.NotEqual(t, h1, h3)
}

func TestReconcileOndemandVolumesMount(t *testing.T) {
	mountA := agentsv1alpha1.CSIMountConfig{PvName: "pv-a", MountPath: "/data/a"}
	mountB := agentsv1alpha1.CSIMountConfig{PvName: "pv-b", MountPath: "/data/b"}

	newSandbox := func(annotations map[string]string, spec []agentsv1alpha1.CSIMountConfig, conditions ...metav1.Condition) *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default", Annotations: annotations},
			Spec:       agentsv1alpha1.SandboxSpec{OndemandVolumesMount: spec},
			Status:     agentsv1alpha1.SandboxStatus{Conditions: conditions},
		}
	}
	fixedStorageAuth := func(context.Context, client.Client, []agentsv1alpha1.CSIMountConfig) (string, string, error) {
		return "security.agents.kruise.io/storage-auth", `[{"credentialProviderName":"cp-a"}]`, nil
	}

	tests := []struct {
		name            string
		sandbox         *agentsv1alpha1.Sandbox
		objects         []client.Object
		setup           func(t *testing.T)
		wantStorageAuth string
		wantAuthAbsent  bool
		wantEvent       string
	}{
		{
			name:    "empty spec leaves sandbox untouched",
			sandbox: newSandbox(map[string]string{agentsv1alpha1.AnnotationCSIVolumeConfig: `[{"pvName":"legacy","mountPath":"/legacy"}]`}, nil),
		},
		{
			name:    "valid spec arms pending without writing settled hash",
			sandbox: newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects: []client.Object{testOndemandPV("pv-a")},
		},
		{
			name: "partial spec omitting still-mounted legacy paths is rejected",
			sandbox: newSandbox(map[string]string{
				agentsv1alpha1.AnnotationCSIVolumeConfig: `[{"pvName":"legacy","mountPath":"/legacy"}]`,
			}, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects:   []client.Object{testOndemandPV("pv-a")},
			wantEvent: "must include still-mounted legacy paths: /legacy",
		},
		{
			name: "pending condition with same hash revalidates",
			sandbox: newSandbox(map[string]string{
				agentsv1alpha1.AnnotationCSIMountConfigHash: ondemandHashFor(t, []agentsv1alpha1.CSIMountConfig{mountA}),
			}, []agentsv1alpha1.CSIMountConfig{mountA},
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonPending)),
			objects: []client.Object{testOndemandPV("pv-a")},
		},
		{
			name: "succeeded condition with same hash skips validation",
			sandbox: newSandbox(map[string]string{
				agentsv1alpha1.AnnotationCSIMountConfigHash: ondemandHashFor(t, []agentsv1alpha1.CSIMountConfig{mountA}),
			}, []agentsv1alpha1.CSIMountConfig{mountA},
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded)),
		},
		{
			name: "rejected condition with same hash skips validation",
			sandbox: newSandbox(map[string]string{
				agentsv1alpha1.AnnotationCSIMountConfigHash: ondemandHashFor(t, []agentsv1alpha1.CSIMountConfig{mountA}),
			}, []agentsv1alpha1.CSIMountConfig{mountA},
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected)),
		},
		{
			name: "same hash with cleared condition revalidates and re-arms pending",
			sandbox: newSandbox(map[string]string{
				agentsv1alpha1.AnnotationCSIMountConfigHash: ondemandHashFor(t, []agentsv1alpha1.CSIMountConfig{mountA}),
			}, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects: []client.Object{testOndemandPV("pv-a")},
		},
		{
			name: "changed spec revalidates despite settled condition for old hash",
			sandbox: newSandbox(map[string]string{
				agentsv1alpha1.AnnotationCSIMountConfigHash: ondemandHashFor(t, []agentsv1alpha1.CSIMountConfig{mountA}),
			}, []agentsv1alpha1.CSIMountConfig{mountB},
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded)),
			objects: []client.Object{testOndemandPV("pv-b")},
		},
		{
			name:      "invalid mountPath is rejected without patching",
			sandbox:   newSandbox(nil, []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/../etc"}}),
			objects:   []client.Object{testOndemandPV("pv-a")},
			wantEvent: "must not contain '..' segments",
		},
		{
			name:      "missing persistent volume is rejected terminally",
			sandbox:   newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA}),
			wantEvent: "failed to get persistent volume",
		},
		{
			name:      "unsupported driver is rejected terminally",
			sandbox:   newSandbox(nil, []agentsv1alpha1.CSIMountConfig{{PvName: "pv-other", MountPath: "/data/other"}}),
			objects:   []client.Object{testOndemandPVWithDriver("pv-other", "unsupported.csi.driver")},
			wantEvent: "driver unsupported.csi.driver is not supported in current environment",
		},
		{
			name:            "storage-auth annotation is rebuilt from spec mounts",
			sandbox:         newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects:         []client.Object{testOndemandPV("pv-a")},
			setup:           func(t *testing.T) { csiutils.BuildStorageAuthAnnotation = fixedStorageAuth },
			wantStorageAuth: `[{"credentialProviderName":"cp-a"}]`,
		},
		{
			name: "unchanged storage-auth annotation skips patch",
			sandbox: newSandbox(map[string]string{
				agentsv1alpha1.AnnotationStorageAuth: `[{"credentialProviderName":"cp-a"}]`,
			}, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects:         []client.Object{testOndemandPV("pv-a")},
			setup:           func(t *testing.T) { csiutils.BuildStorageAuthAnnotation = fixedStorageAuth },
			wantStorageAuth: `[{"credentialProviderName":"cp-a"}]`,
		},
		{
			name:    "storage-auth build error rejects the update",
			sandbox: newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects: []client.Object{testOndemandPV("pv-a")},
			setup: func(t *testing.T) {
				csiutils.BuildStorageAuthAnnotation = func(context.Context, client.Client, []agentsv1alpha1.CSIMountConfig) (string, string, error) {
					return "", "", fmt.Errorf("hook failed")
				}
			},
			wantEvent: "failed to build storage auth annotation",
		},
		{
			name:    "transient storage-auth failure is rejected after bounded retries",
			sandbox: newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects: []client.Object{testOndemandPV("pv-a")},
			setup: func(t *testing.T) {
				csiutils.BuildStorageAuthAnnotation = func(context.Context, client.Client, []agentsv1alpha1.CSIMountConfig) (string, string, error) {
					return "", "", apierrors.NewServiceUnavailable("apiserver overloaded")
				}
			},
			wantEvent: "apiserver overloaded",
		},
		{
			name: "storage-auth annotation is removed when hook reports no eligible mounts",
			sandbox: newSandbox(map[string]string{
				agentsv1alpha1.AnnotationStorageAuth: `[{"credentialProviderName":"cp-old"}]`,
			}, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects: []client.Object{testOndemandPV("pv-a")},
			setup: func(t *testing.T) {
				csiutils.BuildStorageAuthAnnotation = func(context.Context, client.Client, []agentsv1alpha1.CSIMountConfig) (string, string, error) {
					return "", "", nil
				}
			},
			wantAuthAbsent: true,
		},
		{
			name:      "annotation total size budget is enforced before persisting",
			sandbox:   newSandbox(map[string]string{"filler": strings.Repeat("x", maxSandboxAnnotationsBytes-10)}, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects:   []client.Object{testOndemandPV("pv-a")},
			setup:     func(t *testing.T) { csiutils.BuildStorageAuthAnnotation = fixedStorageAuth },
			wantEvent: "exceeding the limit",
		},
		{
			name:    "mount count over the limit is rejected",
			sandbox: newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA, mountB}),
			objects: []client.Object{testOndemandPV("pv-a"), testOndemandPV("pv-b")},
			setup: func(t *testing.T) {
				original := claim.CSIMountCountLimit
				claim.CSIMountCountLimit = 1
				t.Cleanup(func() { claim.CSIMountCountLimit = original })
			},
			wantEvent: "at most 1 CSI mounts are allowed, got 2",
		},
		{
			name: "legacy csi-volume-config mount covered by spec is accepted",
			sandbox: newSandbox(map[string]string{
				agentsv1alpha1.AnnotationCSIVolumeConfig: `[{"pvName":"pv-a","mountPath":"/data/a"}]`,
			}, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects: []client.Object{testOndemandPV("pv-a")},
			setup: func(t *testing.T) {
				original := claim.CSIMountCountLimit
				claim.CSIMountCountLimit = 1
				t.Cleanup(func() { claim.CSIMountCountLimit = original })
			},
		},
	}
	originalHook := csiutils.BuildStorageAuthAnnotation
	t.Cleanup(func() { csiutils.BuildStorageAuthAnnotation = originalHook })

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			csiutils.BuildStorageAuthAnnotation = originalHook
			if tt.setup != nil {
				tt.setup(t)
			}
			objects := append([]client.Object{tt.sandbox}, tt.objects...)
			cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(objects...).Build()
			recorder := record.NewFakeRecorder(10)

			_, err := ReconcileOndemandVolumesMount(context.Background(), cli, recorder, tt.sandbox, &tt.sandbox.Status, testOndemandRegistry())
			require.NoError(t, err)

			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx"}, updated))

			assert.Equal(t, tt.sandbox.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig],
				updated.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig],
				"the on-demand reconcile must not write or change the legacy config annotation")
			if tt.wantStorageAuth != "" {
				assert.Equal(t, tt.wantStorageAuth, updated.Annotations[agentsv1alpha1.AnnotationStorageAuth])
			}
			if tt.wantAuthAbsent {
				assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationStorageAuth)
			}
			for key := range updated.Annotations {
				assert.NotContains(t, key, "csi-volume-remount-requested", "no remount marker annotation may be written")
			}
			if tt.wantEvent != "" {
				assert.Equal(t, ondemandHashFor(t, tt.sandbox.Spec.OndemandVolumesMount),
					updated.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash],
					"terminal rejection records the rejected hash")
			} else if len(tt.sandbox.Spec.OndemandVolumesMount) == 0 {
				assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationCSIMountConfigHash)
			} else {
				assert.Equal(t, tt.sandbox.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash],
					updated.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash],
					"arm-time reconcile must not overwrite the settled hash")
			}
			cond := sandboxobservation.Condition(&tt.sandbox.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
			if cond != nil {
				assert.NotContains(t, cond.Message, "config=", "condition message must stay human-readable")
			}
			if tt.wantEvent != "" {
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, EventReasonOndemandVolumesMountRejected)
					assert.Contains(t, event, tt.wantEvent)
				default:
					t.Fatalf("expected rejection event containing %q", tt.wantEvent)
				}
				cond := sandboxobservation.Condition(&tt.sandbox.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
				require.NotNil(t, cond, "terminal validation rejection must settle the condition")
				assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected, cond.Reason)
			} else {
				select {
				case event := <-recorder.Events:
					t.Fatalf("unexpected event: %s", event)
				default:
				}
			}
		})
	}
}

// TestReconcileOndemandVolumesMountLegacyMigrationCompatibility covers only the
// one-time cleanup/migration paths for retired intermediate builds; new controller
// state never writes the legacy marker or config=<hash> condition message.
func TestReconcileOndemandVolumesMountLegacyMigrationCompatibility(t *testing.T) {
	mounts := []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a"}}
	mountB := agentsv1alpha1.CSIMountConfig{PvName: "pv-b", MountPath: "/data/b"}
	hash := ondemandHashFor(t, mounts)
	hashB := ondemandHashFor(t, []agentsv1alpha1.CSIMountConfig{mountB})

	tests := []struct {
		name             string
		marker           string
		extraAnnotations map[string]string
		spec             []agentsv1alpha1.CSIMountConfig
		objects          []client.Object
		statusConditions []metav1.Condition
		wantCondStatus   metav1.ConditionStatus
		wantCondReason   string
		wantCondMessage  string
		wantVolumeHash   string
		wantEvent        string
	}{
		{
			name:            "applied marker migrates to succeeded and skips validation",
			marker:          "applied:" + hash,
			spec:            mounts,
			wantCondStatus:  metav1.ConditionTrue,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
			wantCondMessage: ondemandMountConditionSucceededMessage,
		},
		{
			name:            "rejected marker migrates to rejected and skips validation",
			marker:          "rejected:" + hash,
			spec:            mounts,
			wantCondStatus:  metav1.ConditionFalse,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected,
			wantCondMessage: ondemandMountConditionRejectedMessage,
		},
		{
			name:            "pending marker is removed and revalidated",
			marker:          "pending:" + hash,
			spec:            mounts,
			objects:         []client.Object{testOndemandPV("pv-a")},
			wantCondStatus:  metav1.ConditionFalse,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
			wantCondMessage: ondemandMountConditionPendingMessage,
		},
		{
			name:            "legacy true marker is removed and revalidated",
			marker:          "true",
			spec:            mounts,
			objects:         []client.Object{testOndemandPV("pv-a")},
			wantCondStatus:  metav1.ConditionFalse,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
			wantCondMessage: ondemandMountConditionPendingMessage,
		},
		{
			name:            "stale marker with different hash is removed and revalidated",
			marker:          "applied:" + hashB,
			spec:            mounts,
			objects:         []client.Object{testOndemandPV("pv-a")},
			wantCondStatus:  metav1.ConditionFalse,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
			wantCondMessage: ondemandMountConditionPendingMessage,
		},
		{
			name:            "malformed marker is removed and revalidated",
			marker:          "bogus",
			spec:            mounts,
			objects:         []client.Object{testOndemandPV("pv-a")},
			wantCondStatus:  metav1.ConditionFalse,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
			wantCondMessage: ondemandMountConditionPendingMessage,
		},
		{
			name:   "marker is cleaned when annotation hash and condition already match desired hash",
			marker: "applied:" + hashB,
			extraAnnotations: map[string]string{
				agentsv1alpha1.AnnotationCSIMountConfigHash: hash,
			},
			spec: mounts,
			statusConditions: []metav1.Condition{
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded),
			},
			wantCondStatus:  metav1.ConditionTrue,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
			wantCondMessage: ondemandMountConditionSucceededMessage,
		},
		{
			name:           "rejected validation removes legacy marker and records rejected condition",
			marker:         "applied:" + hashB,
			spec:           []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/../etc"}},
			objects:        []client.Object{testOndemandPV("pv-a")},
			wantCondStatus: metav1.ConditionFalse,
			wantCondReason: agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected,
			wantEvent:      "must not contain '..' segments",
		},
		{
			name:   "legacy condition message hash migrates to annotation",
			marker: "applied:" + hash,
			spec:   mounts,
			statusConditions: []metav1.Condition{{
				Type:    string(agentsv1alpha1.SandboxConditionOndemandVolumesMount),
				Status:  metav1.ConditionTrue,
				Reason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
				Message: "config=" + hash,
			}},
			wantCondStatus:  metav1.ConditionTrue,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
			wantCondMessage: ondemandMountConditionSucceededMessage,
		},
		{
			name:   "legacy rejected condition message migrates detail to human message",
			marker: "true",
			spec:   mounts,
			statusConditions: []metav1.Condition{{
				Type:    string(agentsv1alpha1.SandboxConditionOndemandVolumesMount),
				Status:  metav1.ConditionFalse,
				Reason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected,
				Message: "config=" + hash + ": runtime rejected",
			}},
			wantCondStatus:  metav1.ConditionFalse,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected,
			wantCondMessage: ondemandMountConditionRejectedMessage + ": runtime rejected",
		},
		{
			name:            "unknown marker state is removed and revalidated",
			marker:          "unknown:" + hash,
			spec:            mounts,
			objects:         []client.Object{testOndemandPV("pv-a")},
			wantCondStatus:  metav1.ConditionFalse,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
			wantCondMessage: ondemandMountConditionPendingMessage,
		},
		{
			name:   "legacy pending condition message migrates to pending",
			marker: "true",
			spec:   mounts,
			statusConditions: []metav1.Condition{{
				Type:    string(agentsv1alpha1.SandboxConditionOndemandVolumesMount),
				Status:  metav1.ConditionFalse,
				Reason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
				Message: "config=" + hash,
			}},
			wantCondStatus:  metav1.ConditionFalse,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
			wantCondMessage: ondemandMountConditionPendingMessage,
		},
		{
			name:   "annotation hash normalizes legacy condition message",
			marker: "applied:" + hashB,
			extraAnnotations: map[string]string{
				agentsv1alpha1.AnnotationCSIMountConfigHash: hash,
			},
			spec: mounts,
			statusConditions: []metav1.Condition{{
				Type:    string(agentsv1alpha1.SandboxConditionOndemandVolumesMount),
				Status:  metav1.ConditionTrue,
				Reason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
				Message: "config=" + hash,
			}},
			wantCondStatus:  metav1.ConditionTrue,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
			wantCondMessage: ondemandMountConditionSucceededMessage,
		},
		{
			name:   "annotation budget keeps previous volume hash while deleting legacy marker",
			marker: "applied:" + hash,
			extraAnnotations: map[string]string{
				"filler": strings.Repeat("x", maxSandboxAnnotationsBytes-10),
				agentsv1alpha1.AnnotationCSIMountConfigHash: "oldhash",
			},
			spec:            mounts,
			wantCondStatus:  metav1.ConditionTrue,
			wantCondReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
			wantCondMessage: ondemandMountConditionSucceededMessage,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			annotations := map[string]string{legacyOndemandRemountAnnotation: tt.marker}
			for k, v := range tt.extraAnnotations {
				annotations[k] = v
			}
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "sbx",
					Namespace:   "default",
					Annotations: annotations,
				},
				Spec:   agentsv1alpha1.SandboxSpec{OndemandVolumesMount: tt.spec},
				Status: agentsv1alpha1.SandboxStatus{Conditions: tt.statusConditions},
			}
			objects := append([]client.Object{box}, tt.objects...)
			cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(objects...).Build()
			recorder := record.NewFakeRecorder(10)

			_, err := ReconcileOndemandVolumesMount(context.Background(), cli, recorder, box, &box.Status, testOndemandRegistry())
			require.NoError(t, err)

			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx"}, updated))
			assert.NotContains(t, updated.Annotations, legacyOndemandRemountAnnotation,
				"legacy marker must be removed from metadata")
			if tt.name == "pending marker is removed and revalidated" ||
				tt.name == "legacy true marker is removed and revalidated" ||
				tt.name == "stale marker with different hash is removed and revalidated" ||
				tt.name == "malformed marker is removed and revalidated" ||
				tt.name == "unknown marker state is removed and revalidated" {
				assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationCSIMountConfigHash,
					"arm-time validation must not write the settled hash")
			} else {
				assert.Equal(t, ondemandHashFor(t, tt.spec), updated.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash])
			}

			cond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
			require.NotNil(t, cond)
			assert.Equal(t, tt.wantCondStatus, cond.Status)
			assert.Equal(t, tt.wantCondReason, cond.Reason)
			if tt.wantCondMessage != "" {
				assert.Equal(t, tt.wantCondMessage, cond.Message)
			}
			assert.NotContains(t, cond.Message, "config=")
			if tt.wantEvent != "" {
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, EventReasonOndemandVolumesMountRejected)
					assert.Contains(t, event, tt.wantEvent)
				default:
					t.Fatalf("expected rejection event containing %q", tt.wantEvent)
				}
			} else {
				select {
				case event := <-recorder.Events:
					t.Fatalf("unexpected event: %s", event)
				default:
				}
			}
		})
	}
}

func TestReconcileOndemandVolumesMountClearsStateWhenSpecEmpty(t *testing.T) {
	mounts := []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a"}}
	hash := ondemandHashFor(t, mounts)
	tests := []struct {
		name        string
		annotations map[string]string
		conditions  []metav1.Condition
	}{
		{
			name: "removes condition and keeps settled hash for recycle",
			annotations: map[string]string{
				agentsv1alpha1.AnnotationCSIMountConfigHash: hash,
			},
			conditions: []metav1.Condition{
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded),
			},
		},
		{
			name: "removes condition and legacy marker while keeping settled hash",
			annotations: map[string]string{
				legacyOndemandRemountAnnotation:             "applied:" + hash,
				agentsv1alpha1.AnnotationCSIMountConfigHash: hash,
			},
			conditions: []metav1.Condition{
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded),
			},
		},
		{
			name: "no-op when state is already empty",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default", Annotations: tt.annotations},
				Status:     agentsv1alpha1.SandboxStatus{Conditions: tt.conditions},
			}
			cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()
			_, err := ReconcileOndemandVolumesMount(context.Background(), cli, record.NewFakeRecorder(10), box, &box.Status, testOndemandRegistry())
			require.NoError(t, err)
			assert.Nil(t, sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount)))
			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx"}, updated))
			assert.NotContains(t, updated.Annotations, legacyOndemandRemountAnnotation)
			if tt.annotations[agentsv1alpha1.AnnotationCSIMountConfigHash] != "" {
				assert.Equal(t, tt.annotations[agentsv1alpha1.AnnotationCSIMountConfigHash],
					updated.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash],
					"clearing spec keeps last settled config hash for recycle reset signal")
			} else {
				assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationCSIMountConfigHash)
			}
		})
	}
}

func TestValidateOndemandMountsDefaultsNilDependencies(t *testing.T) {
	mount := agentsv1alpha1.CSIMountConfig{PvName: "pv-nil-dep", MountPath: "/data/nil"}
	pv := testOndemandPVWithDriver("pv-nil-dep", "test.nil.deps.csi.driver")
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(pv).Build()

	err := validateOndemandMounts(context.Background(), cli, nil, []agentsv1alpha1.CSIMountConfig{mount})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not supported in current environment")
}

func TestValidateOndemandMountDependencies(t *testing.T) {
	secretName := "publish-secret"
	newPV := func(attrs map[string]string, ref *corev1.SecretReference) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pv-dep"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					CSI: &corev1.CSIPersistentVolumeSource{
						Driver:               testOndemandCSIDriver,
						VolumeHandle:         "pv-dep",
						VolumeAttributes:     attrs,
						NodePublishSecretRef: ref,
					},
				},
			},
		}
	}
	tests := []struct {
		name    string
		pv      *corev1.PersistentVolume
		extra   []client.Object
		wantErr string
	}{
		{
			name: "pv without csi is left to the generator",
			pv:   &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-dep"}},
		},
		{
			name: "agent identity skips publish secret read",
			pv:   newPV(map[string]string{"authType": "agent-identity"}, &corev1.SecretReference{Name: "missing-secret"}),
		},
		{
			name: "no publish secret ref passes",
			pv:   newPV(nil, nil),
		},
		{
			name:    "missing secret in default namespace is reported",
			pv:      newPV(nil, &corev1.SecretReference{Name: "missing-secret"}),
			wantErr: "failed to get publish secret",
		},
		{
			name: "non-default secret namespace is left to the generator",
			pv:   newPV(nil, &corev1.SecretReference{Name: secretName, Namespace: "other"}),
		},
		{
			name: "existing secret in default namespace passes",
			pv:   newPV(nil, &corev1.SecretReference{Name: secretName}),
			extra: []client.Object{&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: utils.DefaultSandboxDeployNamespace},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := append([]client.Object{tt.pv}, tt.extra...)
			cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(objs...).Build()
			err := validateOndemandMountDependencies(context.Background(), cli,
				agentsv1alpha1.CSIMountConfig{PvName: "pv-dep", MountPath: "/data/dep"})
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestReconcileOndemandVolumesMountRetriesTransientDependencyRead(t *testing.T) {
	mount := agentsv1alpha1.CSIMountConfig{PvName: "pv-a", MountPath: "/data/a"}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
		Spec:       agentsv1alpha1.SandboxSpec{OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{mount}},
	}
	var attempts int32
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).
		WithObjects(box, testOndemandPV("pv-a")).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == "pv-a" && atomic.AddInt32(&attempts, 1) < ondemandMountValidationAttempts {
					return apierrors.NewNotFound(schema.GroupResource{Resource: "persistentvolumes"}, key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()

	got, err := ReconcileOndemandVolumesMount(context.Background(), cli, record.NewFakeRecorder(10), box, &box.Status, testOndemandRegistry())
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.GreaterOrEqual(t, atomic.LoadInt32(&attempts), int32(ondemandMountValidationAttempts),
		"transient cache misses must be retried within the same reconcile")
	assert.NotContains(t, got.Annotations, agentsv1alpha1.AnnotationCSIVolumeConfig)
	assert.NotContains(t, got.Annotations, agentsv1alpha1.AnnotationCSIMountConfigHash,
		"arm-time validation must wait for Initialize to write the settled hash")
	cond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	require.NotNil(t, cond)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonPending, cond.Reason)
}

func TestReconcileOndemandVolumesMountRejectsAfterRetryExhaustion(t *testing.T) {
	mount := agentsv1alpha1.CSIMountConfig{PvName: "pv-retry", MountPath: "/data/retry"}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
		Spec:       agentsv1alpha1.SandboxSpec{OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{mount}},
	}
	var attempts int32
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).
		WithObjects(box).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == "pv-retry" {
					atomic.AddInt32(&attempts, 1)
					return apierrors.NewNotFound(schema.GroupResource{Resource: "persistentvolumes"}, key.Name)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	recorder := record.NewFakeRecorder(10)

	got, err := ReconcileOndemandVolumesMount(context.Background(), cli, recorder, box, &box.Status, testOndemandRegistry())
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, int32(ondemandMountValidationAttempts), atomic.LoadInt32(&attempts),
		"dependency reads must be bounded to the configured attempts")
	cond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	require.NotNil(t, cond)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected, cond.Reason)
	assert.Contains(t, cond.Message, "failed to get persistent volume")
	assert.Equal(t, ondemandHashFor(t, []agentsv1alpha1.CSIMountConfig{mount}),
		got.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash])
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, EventReasonOndemandVolumesMountRejected)
	default:
		t.Fatal("expected terminal rejection event after retries are exhausted")
	}
}

func TestReconcileOndemandVolumesMountPatchFailure(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
		Spec: agentsv1alpha1.SandboxSpec{
			OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a"}},
		},
	}
	originalHook := csiutils.BuildStorageAuthAnnotation
	csiutils.BuildStorageAuthAnnotation = func(context.Context, client.Client, []agentsv1alpha1.CSIMountConfig) (string, string, error) {
		return agentsv1alpha1.AnnotationStorageAuth, `[{"credentialProviderName":"cp-a"}]`, nil
	}
	t.Cleanup(func() { csiutils.BuildStorageAuthAnnotation = originalHook })
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).
		WithObjects(box, testOndemandPV("pv-a")).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return fmt.Errorf("patch rejected")
			},
		}).Build()

	got, err := ReconcileOndemandVolumesMount(context.Background(), cli, record.NewFakeRecorder(10), box, &box.Status, testOndemandRegistry())
	require.Error(t, err)
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), "failed to patch sandbox")
	assert.Contains(t, err.Error(), "patch rejected")
}

func TestReconcileOndemandVolumesMountNilRecorder(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
		Spec: agentsv1alpha1.SandboxSpec{
			OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/../etc"}},
		},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()

	got, err := ReconcileOndemandVolumesMount(context.Background(), cli, nil, box, &box.Status, testOndemandRegistry())
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, ondemandHashFor(t, box.Spec.OndemandVolumesMount), got.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash])
	cond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	require.NotNil(t, cond)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected, cond.Reason)
}

func TestOndemandMountConditionHelpers(t *testing.T) {
	mounts := []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a"}}
	hash := ondemandHashFor(t, mounts)

	gotHash, detail, ok := parseLegacyOndemandConditionHash(&metav1.Condition{Message: "config=" + hash + ": boom"})
	assert.True(t, ok)
	assert.Equal(t, hash, gotHash)
	assert.Equal(t, "boom", detail)
	_, _, ok = parseLegacyOndemandConditionHash(&metav1.Condition{Message: "other"})
	assert.False(t, ok)
	_, _, ok = parseLegacyOndemandConditionHash(nil)
	assert.False(t, ok)

	initialType := string(agentsv1alpha1.SandboxConditionOndemandVolumesMount)
	appendType := string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend)
	status := &agentsv1alpha1.SandboxStatus{}
	markOndemandMountResult(status, mounts, initialType, nil)
	got := sandboxobservation.Condition(status, initialType)
	require.NotNil(t, got)
	assert.Equal(t, metav1.ConditionTrue, got.Status)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded, got.Reason)
	assert.Equal(t, ondemandMountConditionSucceededMessage, got.Message)
	assert.NotContains(t, got.Message, "config=")

	markOndemandMountResult(status, mounts, initialType, fmt.Errorf("runtime failed"))
	got = sandboxobservation.Condition(status, initialType)
	require.NotNil(t, got)
	assert.Equal(t, metav1.ConditionFalse, got.Status)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed, got.Reason)
	assert.Equal(t, ondemandMountConditionFailedMessage+": runtime failed", got.Message)
	assert.NotContains(t, got.Message, "config=")

	markOndemandMountResult(status, mounts, appendType, fmt.Errorf("append failed"))
	appendCond := sandboxobservation.Condition(status, appendType)
	require.NotNil(t, appendCond)
	assert.Equal(t, metav1.ConditionFalse, appendCond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed, appendCond.Reason)
	assert.Equal(t, ondemandMountConditionFailedMessage+": append failed", appendCond.Message)
	got = sandboxobservation.Condition(status, initialType)
	require.NotNil(t, got)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed, got.Reason,
		"append result must not overwrite the initial mount condition")

	markOndemandMountResult(status, nil, initialType, nil)
	got = sandboxobservation.Condition(status, initialType)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonFailed, got.Reason, "empty spec must not touch the condition")
}

func TestResetOndemandMountForRemount(t *testing.T) {
	mounts := []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a"}}
	initCondition := func(status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{Type: string(agentsv1alpha1.RuntimeInitialized), Status: status, Reason: reason}
	}

	tests := []struct {
		name                string
		spec                []agentsv1alpha1.CSIMountConfig
		conditions          []metav1.Condition
		wantInit            metav1.ConditionStatus
		wantReason          string
		wantInitialReason   string
		wantAppendReason    string
		wantInitialPreserve string
		currentHash         string
	}{
		{
			name: "no spec is a no-op",
		},
		{
			name:              "fresh spec arms pending runtime init",
			spec:              mounts,
			conditions:        []metav1.Condition{initCondition(metav1.ConditionTrue, agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded)},
			wantInit:          metav1.ConditionFalse,
			wantReason:        agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
			wantInitialReason: agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
		},
		{
			name:              "mount rejected retries for new spec",
			spec:              mounts,
			conditions:        []metav1.Condition{initCondition(metav1.ConditionFalse, agentsv1alpha1.SandboxConditionRuntimeInitReasonMountRejected)},
			wantInit:          metav1.ConditionFalse,
			wantReason:        agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
			wantInitialReason: agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
		},
		{
			name: "failed runtime init condition is preserved",
			spec: mounts,
			conditions: []metav1.Condition{
				initCondition(metav1.ConditionFalse, agentsv1alpha1.SandboxConditionRuntimeInitReasonFailed),
			},
			wantInit:          metav1.ConditionFalse,
			wantReason:        agentsv1alpha1.SandboxConditionRuntimeInitReasonFailed,
			wantInitialReason: agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
		},
		{
			name: "initial success arms append pending and opens runtime init",
			spec: mounts,
			conditions: []metav1.Condition{
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded),
				initCondition(metav1.ConditionTrue, agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded),
			},
			wantInit:            metav1.ConditionFalse,
			wantReason:          agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
			wantInitialReason:   agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
			wantAppendReason:    agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
			wantInitialPreserve: ondemandMountConditionSucceededMessage,
		},
		{
			name:        "settled append condition is left untouched",
			spec:        mounts,
			currentHash: "settled-hash",
			conditions: []metav1.Condition{
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded),
				ondemandAppendConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded),
				initCondition(metav1.ConditionTrue, agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded),
			},
			wantInit:          metav1.ConditionTrue,
			wantReason:        agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded,
			wantInitialReason: agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
			wantAppendReason:  agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded,
		},
		{
			name:        "settled rejected initial condition is left untouched",
			spec:        mounts,
			currentHash: "settled-hash",
			conditions: []metav1.Condition{
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected),
				initCondition(metav1.ConditionFalse, agentsv1alpha1.SandboxConditionRuntimeInitReasonMountRejected),
			},
			wantInit:          metav1.ConditionFalse,
			wantReason:        agentsv1alpha1.SandboxConditionRuntimeInitReasonMountRejected,
			wantInitialReason: agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected,
		},
		{
			name: "pending initial condition arms runtime init",
			spec: mounts,
			conditions: []metav1.Condition{
				ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonPending),
				initCondition(metav1.ConditionTrue, agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded),
			},
			wantInit:          metav1.ConditionFalse,
			wantReason:        agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
			wantInitialReason: agentsv1alpha1.SandboxOndemandVolumesMountReasonPending,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{Spec: agentsv1alpha1.SandboxSpec{OndemandVolumesMount: tt.spec}}
			if tt.currentHash != "" {
				hash, err := OndemandMountConfigHash(tt.spec)
				require.NoError(t, err)
				box.Annotations = map[string]string{agentsv1alpha1.AnnotationCSIMountConfigHash: hash}
			}
			status := &agentsv1alpha1.SandboxStatus{Conditions: tt.conditions}
			ResetOndemandMountForRemount(box, status)
			initCond := sandboxobservation.Condition(status, string(agentsv1alpha1.RuntimeInitialized))
			if tt.wantInit == "" {
				assert.Nil(t, initCond)
			} else {
				require.NotNil(t, initCond)
				assert.Equal(t, tt.wantInit, initCond.Status)
				assert.Equal(t, tt.wantReason, initCond.Reason)
			}
			initialCond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
			if tt.wantInitialReason == "" {
				assert.Nil(t, initialCond)
			} else {
				require.NotNil(t, initialCond)
				assert.Equal(t, tt.wantInitialReason, initialCond.Reason)
				assert.NotContains(t, initialCond.Message, "config=")
				if tt.wantInitialPreserve != "" {
					assert.Equal(t, tt.wantInitialPreserve, initialCond.Message)
				}
			}
			appendCond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend))
			if tt.wantAppendReason == "" {
				assert.Nil(t, appendCond)
			} else {
				require.NotNil(t, appendCond)
				assert.Equal(t, tt.wantAppendReason, appendCond.Reason)
			}
		})
	}
}

func TestIsRuntimeMountClientErrorStorageCLIExit(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "permanent exit is terminal", err: &utilruntime.StorageCLIExitError{ExitCode: int32(2)}, want: true},
		{name: "permission exit is terminal", err: &utilruntime.StorageCLIExitError{ExitCode: int32(4)}, want: true},
		{name: "invalid path exit is terminal", err: &utilruntime.StorageCLIExitError{ExitCode: int32(6)}, want: true},
		{name: "unsupported exit is terminal", err: &utilruntime.StorageCLIExitError{ExitCode: int32(5)}, want: true},
		{name: "target not ready exit is retryable", err: &utilruntime.StorageCLIExitError{ExitCode: int32(3)}, want: false},
		{name: "wrapped terminal CLI error stays terminal", err: fmt.Errorf("mount failed: %w", &utilruntime.StorageCLIExitError{ExitCode: int32(6)}), want: true},
		{name: "joined terminal errors are terminal", err: errors.Join(
			&utilruntime.StorageCLIExitError{ExitCode: int32(6)},
			&utilruntime.StorageCLIExitError{ExitCode: int32(4)}), want: true},
		{name: "mixed terminal and retryable errors stay retryable", err: errors.Join(
			&utilruntime.StorageCLIExitError{ExitCode: int32(6)},
			&utilruntime.StorageCLIExitError{ExitCode: int32(3)}), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isRuntimeMountClientError(tt.err))
		})
	}
}

func TestOndemandMountStateEdgeCases(t *testing.T) {
	assert.False(t, setOndemandVolumeHashAnnotation(nil, "h"))
	assert.False(t, setOndemandVolumeHashAnnotation(&agentsv1alpha1.Sandbox{}, ""))
	setOndemandMountCondition(nil, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount), metav1.ConditionTrue, agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded, "ok")
	normalizeLegacyOndemandCondition(nil, nil, "")
	assert.Equal(t, 1, effectiveOndemandMountCount(&agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			agentsv1alpha1.AnnotationCSIVolumeConfig: "{not-json",
		}},
		Spec: agentsv1alpha1.SandboxSpec{OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a"}}},
	}))

	box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"}}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return fmt.Errorf("patch rejected")
			},
		}).Build()
	_, err := patchOndemandAnnotationState(context.Background(), cli, box, "hash")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "patch rejected")
}

func TestReconcileOndemandVolumesMountAppendRejectionPreservesInitialCondition(t *testing.T) {
	mountA := agentsv1alpha1.CSIMountConfig{PvName: "pv-a", MountPath: "/data/a"}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx",
			Namespace: "default",
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationCSIMountConfigHash: ondemandHashFor(t, []agentsv1alpha1.CSIMountConfig{mountA}),
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{
			{PvName: "pv-b", MountPath: "/data/../etc"},
		}},
		Status: agentsv1alpha1.SandboxStatus{Conditions: []metav1.Condition{
			ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded),
		}},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()
	recorder := record.NewFakeRecorder(10)

	_, err := ReconcileOndemandVolumesMount(context.Background(), cli, recorder, box, &box.Status, testOndemandRegistry())
	require.NoError(t, err)

	initialCond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	require.NotNil(t, initialCond)
	assert.Equal(t, metav1.ConditionTrue, initialCond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonSucceeded, initialCond.Reason,
		"append validation failure must preserve the initial mount result")
	appendCond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMountAppend))
	require.NotNil(t, appendCond)
	assert.Equal(t, metav1.ConditionFalse, appendCond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected, appendCond.Reason)
	assert.Contains(t, appendCond.Message, "must not contain '..' segments")
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, EventReasonOndemandVolumesMountRejected)
	default:
		t.Fatal("expected rejection event for append validation failure")
	}
}

func TestReconcileOndemandVolumesMountNilInputs(t *testing.T) {
	got, err := ReconcileOndemandVolumesMount(context.Background(), nil, nil, nil, nil, testOndemandRegistry())
	require.NoError(t, err)
	assert.Nil(t, got)

	mount := agentsv1alpha1.CSIMountConfig{PvName: "pv-a", MountPath: "/data/a"}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
		Spec:       agentsv1alpha1.SandboxSpec{OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{mount}},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box, testOndemandPV("pv-a")).Build()
	_, err = ReconcileOndemandVolumesMount(context.Background(), cli, record.NewFakeRecorder(10), box, nil, testOndemandRegistry())
	require.NoError(t, err)
	cond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	require.NotNil(t, cond)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonPending, cond.Reason)
}
func TestReconcileOndemandVolumesMountMissingPVIsTerminal(t *testing.T) {
	mount := agentsv1alpha1.CSIMountConfig{PvName: "missing-pv", MountPath: "/data/missing"}
	hash := ondemandHashFor(t, []agentsv1alpha1.CSIMountConfig{mount})
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
		Spec:       agentsv1alpha1.SandboxSpec{OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{mount}},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()
	recorder := record.NewFakeRecorder(10)

	got, err := ReconcileOndemandVolumesMount(context.Background(), cli, recorder, box, &box.Status, testOndemandRegistry())
	require.NoError(t, err)
	require.NotNil(t, got)
	cond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected, cond.Reason)
	assert.Contains(t, cond.Message, "failed to get persistent volume")
	assert.Equal(t, hash, got.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash])
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, EventReasonOndemandVolumesMountRejected)
		assert.Contains(t, event, "missing-pv")
	default:
		t.Fatal("expected rejection event naming the missing PV")
	}

	// A second reconcile with the same rejected hash is a no-op and emits no duplicate event.
	_, err = ReconcileOndemandVolumesMount(context.Background(), cli, recorder, box, &box.Status, testOndemandRegistry())
	require.NoError(t, err)
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected duplicate event: %s", event)
	default:
	}
}

func TestReconcileOndemandVolumesMountWebhookTerminalRejects(t *testing.T) {
	mount := agentsv1alpha1.CSIMountConfig{PvName: "pv-a", MountPath: "/data/a"}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
		Spec:       agentsv1alpha1.SandboxSpec{OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{mount}},
		Status: agentsv1alpha1.SandboxStatus{Conditions: []metav1.Condition{{
			Type:    string(agentsv1alpha1.RuntimeInitialized),
			Status:  metav1.ConditionFalse,
			Reason:  agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected,
			Message: "external approver declined",
		}}},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()
	recorder := record.NewFakeRecorder(10)

	got, err := ReconcileOndemandVolumesMount(context.Background(), cli, recorder, box, &box.Status, testOndemandRegistry())
	require.NoError(t, err)
	assert.Equal(t, box, got)
	cond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount))
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected, cond.Reason)
	assert.Contains(t, cond.Message, "external webhook")
	assert.NotContains(t, box.Annotations, agentsv1alpha1.AnnotationCSIMountConfigHash)
	initCond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.RuntimeInitialized))
	require.NotNil(t, initCond)
	assert.Equal(t, agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected, initCond.Reason)
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, EventReasonOndemandVolumesMountRejected)
		assert.Contains(t, event, "external webhook")
	default:
		t.Fatal("expected webhook rejection event")
	}

	// A second reconcile with the same condition must not re-emit the event.
	_, err = ReconcileOndemandVolumesMount(context.Background(), cli, recorder, box, &box.Status, testOndemandRegistry())
	require.NoError(t, err)
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected duplicate event: %s", event)
	default:
	}
}

func TestValidateOndemandConflictsWithPodVolumeMount(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
		Spec: agentsv1alpha1.SandboxSpec{
			OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data"}},
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Name:         "main",
						Image:        "nginx",
						VolumeMounts: []corev1.VolumeMount{{Name: "static", MountPath: "/data/a"}},
					}}},
				},
			},
		},
	}
	err := validateOndemandAgainstExistingPaths(box)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `conflicts with existing pod volumeMount "/data/a"`)
}

func TestReconcileOndemandVolumesMountSpecEmptyResetsMountRejected(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "sbx",
			Namespace:   "default",
			Annotations: map[string]string{agentsv1alpha1.AnnotationCSIMountConfigHash: "oldhash"},
		},
		Status: agentsv1alpha1.SandboxStatus{Conditions: []metav1.Condition{
			ondemandConditionFor(agentsv1alpha1.SandboxOndemandVolumesMountReasonRejected),
			{
				Type:    string(agentsv1alpha1.RuntimeInitialized),
				Status:  metav1.ConditionFalse,
				Reason:  agentsv1alpha1.SandboxConditionRuntimeInitReasonMountRejected,
				Message: "runtime rejected mount",
			},
		}},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()
	_, err := ReconcileOndemandVolumesMount(context.Background(), cli, record.NewFakeRecorder(10), box, &box.Status, testOndemandRegistry())
	require.NoError(t, err)
	assert.Nil(t, sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionOndemandVolumesMount)))
	initCond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.RuntimeInitialized))
	require.NotNil(t, initCond)
	assert.Equal(t, metav1.ConditionFalse, initCond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxConditionRuntimeInitReasonPending, initCond.Reason)
	assert.Equal(t, "oldhash", box.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash])
}

func TestPatchOndemandSettledHash(t *testing.T) {
	mounts := []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a"}}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx",
			Namespace: "default",
		},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()
	require.NoError(t, patchOndemandSettledHash(context.Background(), cli, box, mounts))
	updated := &agentsv1alpha1.Sandbox{}
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx"}, updated))
	assert.Equal(t, ondemandHashFor(t, mounts), updated.Annotations[agentsv1alpha1.AnnotationCSIMountConfigHash])
}

func TestWebhookTerminalInitReason(t *testing.T) {
	for _, reason := range []string{
		agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected,
		agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata,
	} {
		got, ok := webhookTerminalInitReason(&agentsv1alpha1.SandboxStatus{Conditions: []metav1.Condition{{
			Type:   string(agentsv1alpha1.RuntimeInitialized),
			Status: metav1.ConditionFalse,
			Reason: reason,
		}}})
		assert.True(t, ok)
		assert.Equal(t, reason, got)
	}
	_, ok := webhookTerminalInitReason(&agentsv1alpha1.SandboxStatus{Conditions: []metav1.Condition{{
		Type:   string(agentsv1alpha1.RuntimeInitialized),
		Status: metav1.ConditionTrue,
		Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected,
	}}})
	assert.False(t, ok)
}
