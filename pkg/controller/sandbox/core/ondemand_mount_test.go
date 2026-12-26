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
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/agent-runtime/storages"
	"github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/csiutils"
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
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:       testOndemandCSIDriver,
					VolumeHandle: name,
				},
			},
		},
	}
}

func TestMergeOndemandVolumesMount(t *testing.T) {
	mountA := agentsv1alpha1.CSIMountConfig{PvName: "pv-a", MountPath: "/data/a"}
	mountB := agentsv1alpha1.CSIMountConfig{PvName: "pv-b", MountPath: "/data/b"}

	tests := []struct {
		name        string
		existing    []agentsv1alpha1.CSIMountConfig
		incoming    []agentsv1alpha1.CSIMountConfig
		want        []agentsv1alpha1.CSIMountConfig
		wantChanged bool
		wantErr     string
	}{
		{
			name:        "empty incoming keeps existing unchanged",
			existing:    []agentsv1alpha1.CSIMountConfig{mountA},
			incoming:    nil,
			want:        []agentsv1alpha1.CSIMountConfig{mountA},
			wantChanged: false,
		},
		{
			name:        "no existing annotation creates from incoming",
			existing:    nil,
			incoming:    []agentsv1alpha1.CSIMountConfig{mountA},
			want:        []agentsv1alpha1.CSIMountConfig{mountA},
			wantChanged: true,
		},
		{
			name:        "existing annotation merges new mountPath",
			existing:    []agentsv1alpha1.CSIMountConfig{mountA},
			incoming:    []agentsv1alpha1.CSIMountConfig{mountB},
			want:        []agentsv1alpha1.CSIMountConfig{mountA, mountB},
			wantChanged: true,
		},
		{
			name:        "identical existing mountPath is idempotently skipped",
			existing:    []agentsv1alpha1.CSIMountConfig{mountA, mountB},
			incoming:    []agentsv1alpha1.CSIMountConfig{mountA},
			want:        []agentsv1alpha1.CSIMountConfig{mountA, mountB},
			wantChanged: false,
		},
		{
			name:        "existing mountPath with different config is rejected",
			existing:    []agentsv1alpha1.CSIMountConfig{mountA},
			incoming:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-other", MountPath: "/data/a"}},
			wantErr:     `mountPath "/data/a" is already configured with a different volume`,
			wantChanged: false,
		},
		{
			name:        "existing mountPath with different subPath is rejected",
			existing:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", SubPath: "old"}},
			incoming:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", SubPath: "new"}},
			wantErr:     `mountPath "/data/a" is already configured with a different volume`,
			wantChanged: false,
		},
		{
			name:        "existing mountPath with different readOnly is rejected",
			existing:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", ReadOnly: true}},
			incoming:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", ReadOnly: false}},
			wantErr:     `mountPath "/data/a" is already configured with a different volume`,
			wantChanged: false,
		},
		{
			name:        "existing mountPath with different attributes is rejected",
			existing:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{"k": "v1"}}},
			incoming:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{"k": "v2"}}},
			wantErr:     `mountPath "/data/a" is already configured with a different volume`,
			wantChanged: false,
		},
		{
			name:        "identical mountPath with same attributes is idempotently skipped",
			existing:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{"k": "v"}}},
			incoming:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{"k": "v"}}},
			want:        []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{"k": "v"}}},
			wantChanged: false,
		},
		{
			name:     "empty mountPath is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a"}},
			wantErr:  "empty mountPath",
		},
		{
			name:     "duplicate incoming mountPath is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{mountA, mountA},
			wantErr:  `declares mountPath "/data/a" more than once`,
		},
		{
			name:     "relative mountPath is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "data/a"}},
			wantErr:  `invalid mountPath "data/a"`,
		},
		{
			name:     "traversal mountPath is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/../etc/shadow"}},
			wantErr:  "must not contain '..' segments",
		},
		{
			name:     "NUL mountPath is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/\x00x"}},
			wantErr:  "must not contain NUL bytes",
		},
		{
			name:     "root mountPath is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/"}},
			wantErr:  "must not be the filesystem root",
		},
		{
			name:     "unnormalized mountPath is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a/"}},
			wantErr:  `is not normalized; use "/data/a"`,
		},
		{
			name:     "protected mountPath is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/etc/ondemand"}},
			wantErr:  "conflicts with protected path",
		},
		{
			name:     "empty pvName is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{MountPath: "/data/a"}},
			wantErr:  `mountPath "/data/a" has an empty pvName`,
		},
		{
			name:     "overlong mountPath is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/" + strings.Repeat("a", maxOndemandMountPathLen)}},
			wantErr:  "mountPath is too long",
		},
		{
			name:     "overlong subPath is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", SubPath: strings.Repeat("s", maxOndemandMountSubPathLen+1)}},
			wantErr:  "subPath for mountPath",
		},
		{
			name:     "overlong pvName is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: strings.Repeat("p", maxOndemandMountPvNameLen+1), MountPath: "/data/a"}},
			wantErr:  "pvName for mountPath",
		},
		{
			name: "too many attributes are rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a",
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
			name:     "empty attribute key is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{"": "v"}}},
			wantErr:  "attribute key of invalid length",
		},
		{
			name:     "overlong attribute key is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{strings.Repeat("k", maxOndemandMountAttributeKeyLen+1): "v"}}},
			wantErr:  "attribute key of invalid length",
		},
		{
			name:     "overlong attribute value is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", Attributes: map[string]string{"k": strings.Repeat("v", maxOndemandMountAttributeValueLen+1)}}},
			wantErr:  "attribute value too long",
		},
		{
			name:     "overlong mountPath component is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/" + strings.Repeat("a", maxOndemandMountPathComponentLen+1)}},
			wantErr:  "path component too long",
		},
		{
			name:     "overlong mountID is rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a", MountID: strings.Repeat("m", maxOndemandMountIDLen+1)}},
			wantErr:  "mountID for mountPath",
		},
		{
			name: "ancestor/descendant incoming mountPaths are rejected",
			incoming: []agentsv1alpha1.CSIMountConfig{
				{PvName: "pv-a", MountPath: "/data"},
				{PvName: "pv-b", MountPath: "/data/sub"},
			},
			wantErr: `mountPath "/data" overlaps with mountPath "/data/sub"`,
		},
		{
			name:     "new mountPath nested under existing mountPath is rejected",
			existing: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data"}},
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-b", MountPath: "/data/sub"}},
			wantErr:  `mountPath "/data" overlaps with mountPath "/data/sub"`,
		},
		{
			name:     "new mountPath that is an ancestor of existing mountPath is rejected",
			existing: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/sub"}},
			incoming: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-b", MountPath: "/data"}},
			wantErr:  `mountPath "/data/sub" overlaps with mountPath "/data"`,
		},
		{
			name:        "sibling mountPaths sharing a string prefix are allowed",
			existing:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data"}},
			incoming:    []agentsv1alpha1.CSIMountConfig{{PvName: "pv-b", MountPath: "/data2"}},
			want:        []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data"}, {PvName: "pv-b", MountPath: "/data2"}},
			wantChanged: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, changed, err := MergeOndemandVolumesMount(tt.existing, tt.incoming)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantChanged, changed)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestReconcileOndemandVolumesMount(t *testing.T) {
	mountA := agentsv1alpha1.CSIMountConfig{PvName: "pv-a", MountPath: "/data/a"}
	mountB := agentsv1alpha1.CSIMountConfig{PvName: "pv-b", MountPath: "/data/b"}

	newSandbox := func(existing []agentsv1alpha1.CSIMountConfig, spec []agentsv1alpha1.CSIMountConfig) *agentsv1alpha1.Sandbox {
		box := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
			Spec:       agentsv1alpha1.SandboxSpec{OndemandVolumesMount: spec},
		}
		if existing != nil {
			raw, err := json.Marshal(existing)
			require.NoError(t, err)
			box.Annotations = map[string]string{agentsv1alpha1.AnnotationCSIVolumeConfig: string(raw)}
		}
		return box
	}
	fixedStorageAuth := func(context.Context, client.Client, []agentsv1alpha1.CSIMountConfig) (string, string, error) {
		return "security.agents.kruise.io/storage-auth", `[{"credentialProviderName":"cp-a"}]`, nil
	}

	tests := []struct {
		name            string
		sandbox         *agentsv1alpha1.Sandbox
		objects         []client.Object
		setup           func(t *testing.T)
		wantConfig      []agentsv1alpha1.CSIMountConfig
		wantRawConfig   string
		wantMarker      bool
		wantStorageAuth string
		wantAuthAbsent  bool
		wantEvent       string
		wantErr         string
	}{
		{
			name:       "empty spec leaves sandbox untouched",
			sandbox:    newSandbox([]agentsv1alpha1.CSIMountConfig{mountA}, nil),
			wantConfig: []agentsv1alpha1.CSIMountConfig{mountA},
		},
		{
			name:       "missing annotation is created from spec",
			sandbox:    newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects:    []client.Object{testOndemandPV("pv-a")},
			wantConfig: []agentsv1alpha1.CSIMountConfig{mountA},
			wantMarker: true,
		},
		{
			name:       "existing annotation is merged with new mountPath",
			sandbox:    newSandbox([]agentsv1alpha1.CSIMountConfig{mountA}, []agentsv1alpha1.CSIMountConfig{mountB}),
			objects:    []client.Object{testOndemandPV("pv-a"), testOndemandPV("pv-b")},
			wantConfig: []agentsv1alpha1.CSIMountConfig{mountA, mountB},
			wantMarker: true,
		},
		{
			name:       "identical mountPath is idempotently skipped",
			sandbox:    newSandbox([]agentsv1alpha1.CSIMountConfig{mountA}, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects:    []client.Object{testOndemandPV("pv-a")},
			wantConfig: []agentsv1alpha1.CSIMountConfig{mountA},
		},
		{
			name: "conflicting mountPath is rejected without patching",
			sandbox: newSandbox([]agentsv1alpha1.CSIMountConfig{mountA},
				[]agentsv1alpha1.CSIMountConfig{{PvName: "pv-b", MountPath: "/data/a"}}),
			objects:    []client.Object{testOndemandPV("pv-a"), testOndemandPV("pv-b")},
			wantConfig: []agentsv1alpha1.CSIMountConfig{mountA},
			wantEvent:  `mountPath "/data/a" is already configured with a different volume`,
		},
		{
			name: "mixed conflict and new mountPath rejects the whole update",
			sandbox: newSandbox([]agentsv1alpha1.CSIMountConfig{mountA},
				[]agentsv1alpha1.CSIMountConfig{
					{PvName: "pv-b", MountPath: "/data/a"},
					mountB,
				}),
			objects:    []client.Object{testOndemandPV("pv-a"), testOndemandPV("pv-b")},
			wantConfig: []agentsv1alpha1.CSIMountConfig{mountA},
			wantEvent:  `mountPath "/data/a" is already configured with a different volume`,
		},
		{
			name: "corrupt existing annotation is rejected without overwriting",
			sandbox: func() *agentsv1alpha1.Sandbox {
				box := newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA})
				box.Annotations = map[string]string{agentsv1alpha1.AnnotationCSIVolumeConfig: "{"}
				return box
			}(),
			objects:       []client.Object{testOndemandPV("pv-a")},
			wantRawConfig: "{",
			wantEvent:     "failed to decode",
		},
		{
			name:       "missing persistent volume is retryable without patching",
			sandbox:    newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA}),
			wantErr:    `invalid ondemand volume mount for mountPath "/data/a"`,
			wantMarker: false,
		},
		{
			name:    "unsupported driver is rejected terminally",
			sandbox: newSandbox(nil, []agentsv1alpha1.CSIMountConfig{{PvName: "pv-other", MountPath: "/data/other"}}),
			objects: []client.Object{&corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pv-other"},
				Spec: corev1.PersistentVolumeSpec{
					PersistentVolumeSource: corev1.PersistentVolumeSource{
						CSI: &corev1.CSIPersistentVolumeSource{Driver: "unsupported.csi.driver", VolumeHandle: "pv-other"},
					},
				},
			}},
			wantEvent: "driver unsupported.csi.driver is not supported in current environment",
		},
		{
			name:            "storage-auth annotation is rebuilt from merged mounts",
			sandbox:         newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects:         []client.Object{testOndemandPV("pv-a")},
			setup:           func(t *testing.T) { csiutils.BuildStorageAuthAnnotation = fixedStorageAuth },
			wantConfig:      []agentsv1alpha1.CSIMountConfig{mountA},
			wantMarker:      true,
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
			name: "storage-auth annotation is removed when hook reports no eligible mounts",
			sandbox: func() *agentsv1alpha1.Sandbox {
				box := newSandbox([]agentsv1alpha1.CSIMountConfig{mountA}, []agentsv1alpha1.CSIMountConfig{mountB})
				box.Annotations[agentsv1alpha1.AnnotationStorageAuth] = `[{"credentialProviderName":"cp-old"}]`
				return box
			}(),
			objects: []client.Object{testOndemandPV("pv-a"), testOndemandPV("pv-b")},
			setup: func(t *testing.T) {
				csiutils.BuildStorageAuthAnnotation = func(context.Context, client.Client, []agentsv1alpha1.CSIMountConfig) (string, string, error) {
					return "", "", nil
				}
			},
			wantConfig:     []agentsv1alpha1.CSIMountConfig{mountA, mountB},
			wantMarker:     true,
			wantAuthAbsent: true,
		},
		{
			name:    "retryable storage-auth failure is returned for retry",
			sandbox: newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA}),
			objects: []client.Object{testOndemandPV("pv-a")},
			setup: func(t *testing.T) {
				csiutils.BuildStorageAuthAnnotation = func(context.Context, client.Client, []agentsv1alpha1.CSIMountConfig) (string, string, error) {
					return "", "", apierrors.NewServiceUnavailable("apiserver overloaded")
				}
			},
			wantErr: "apiserver overloaded",
		},
		{
			name: "annotation total size budget is enforced before persisting",
			sandbox: func() *agentsv1alpha1.Sandbox {
				box := newSandbox(nil, []agentsv1alpha1.CSIMountConfig{mountA})
				box.Annotations = map[string]string{
					"filler": strings.Repeat("x", maxSandboxAnnotationsBytes-len("filler")-16),
				}
				return box
			}(),
			objects:   []client.Object{testOndemandPV("pv-a")},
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

			_, err := ReconcileOndemandVolumesMount(context.Background(), cli, cli, recorder, tt.sandbox, testOndemandRegistry())
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx"}, updated))

			if tt.wantRawConfig != "" {
				assert.Equal(t, tt.wantRawConfig, updated.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig])
			} else if tt.wantConfig != nil {
				raw, ok := updated.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig]
				require.True(t, ok, "expected csi-volume-config annotation")
				var got []agentsv1alpha1.CSIMountConfig
				require.NoError(t, json.Unmarshal([]byte(raw), &got))
				assert.Equal(t, tt.wantConfig, got)
			} else {
				assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationCSIVolumeConfig)
			}
			if tt.wantMarker {
				assert.Equal(t, ondemandRemountRequestedValue, updated.Annotations[agentsv1alpha1.AnnotationCSIVolumeRemountRequested])
			} else {
				assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationCSIVolumeRemountRequested)
			}
			if tt.wantStorageAuth != "" {
				assert.Equal(t, tt.wantStorageAuth, updated.Annotations[agentsv1alpha1.AnnotationStorageAuth])
			}
			if tt.wantAuthAbsent {
				assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationStorageAuth)
			}

			if tt.wantEvent != "" {
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, EventReasonOndemandVolumeMountRejected)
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

func TestInitializeClearsRemountRequestedMarker(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx",
			Namespace: "default",
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationCSIVolumeRemountRequested: ondemandRemountRequestedValue,
			},
		},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()

	require.NoError(t, Initialize(context.Background(), box, &box.Status, cli, cli, testOndemandRegistry()))
	assert.NotContains(t, box.Annotations, agentsv1alpha1.AnnotationCSIVolumeRemountRequested)

	updated := &agentsv1alpha1.Sandbox{}
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx"}, updated))
	assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationCSIVolumeRemountRequested)
}

func TestInitializeKeepsRemountRequestedMarkerOnMountFailure(t *testing.T) {
	// csi-volume-config references a PV that does not exist, so Initialize fails
	// while resolving mounts and must keep the marker armed for retry.
	raw, err := json.Marshal([]agentsv1alpha1.CSIMountConfig{{PvName: "missing-pv", MountPath: "/data"}})
	require.NoError(t, err)
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sbx",
			Namespace: "default",
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationCSIVolumeConfig:           string(raw),
				agentsv1alpha1.AnnotationCSIVolumeRemountRequested: ondemandRemountRequestedValue,
			},
		},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()

	err = Initialize(context.Background(), box, &box.Status, cli, cli, testOndemandRegistry())
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "missing-pv"), "unexpected error: %v", err)

	updated := &agentsv1alpha1.Sandbox{}
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx"}, updated))
	assert.Equal(t, ondemandRemountRequestedValue, updated.Annotations[agentsv1alpha1.AnnotationCSIVolumeRemountRequested])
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

func TestValidateNewOndemandMountsDefaultsNilDependencies(t *testing.T) {
	mount := agentsv1alpha1.CSIMountConfig{PvName: "pv-nil-dep", MountPath: "/data/nil"}
	pv := testOndemandPV("pv-nil-dep")
	pv.Spec.CSI.Driver = "test.nil.deps.csi.driver"
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(pv).Build()

	err := validateNewOndemandMounts(context.Background(), cli, nil, nil, nil, []agentsv1alpha1.CSIMountConfig{mount})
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
			err := validateOndemandMountDependencies(context.Background(), cli, cli,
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

func TestReconcileOndemandVolumesMountRetriesWhenPVNotInCache(t *testing.T) {
	mount := agentsv1alpha1.CSIMountConfig{PvName: "pv-a", MountPath: "/data/a"}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
		Spec:       agentsv1alpha1.SandboxSpec{OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{mount}},
	}
	// The cache-backed client does not hold the PV yet; the uncached APIReader
	// does. Validation reads PVs through the informer-backed client, so a cache
	// miss must be returned as a retryable error without persisting the mount.
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()
	apiReader := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(testOndemandPV("pv-a")).Build()

	got, err := ReconcileOndemandVolumesMount(context.Background(), cli, apiReader, record.NewFakeRecorder(10), box, testOndemandRegistry())
	require.Error(t, err)
	assert.Nil(t, got)
	assert.True(t, apierrors.IsNotFound(err), "expected retryable NotFound error, got %v", err)
	updated := &agentsv1alpha1.Sandbox{}
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "sbx"}, updated))
	assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationCSIVolumeConfig)
	assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationCSIVolumeRemountRequested)

	// Simulate the informer cache catching up: the retried reconcile succeeds.
	require.NoError(t, cli.Create(context.Background(), testOndemandPV("pv-a")))
	got, err = ReconcileOndemandVolumesMount(context.Background(), cli, apiReader, record.NewFakeRecorder(10), updated, testOndemandRegistry())
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, ondemandRemountRequestedValue, got.Annotations[agentsv1alpha1.AnnotationCSIVolumeRemountRequested])
	var gotMounts []agentsv1alpha1.CSIMountConfig
	require.NoError(t, json.Unmarshal([]byte(got.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig]), &gotMounts))
	assert.Equal(t, []agentsv1alpha1.CSIMountConfig{mount}, gotMounts)
}

func TestReconcileOndemandVolumesMountPatchFailure(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"},
		Spec: agentsv1alpha1.SandboxSpec{
			OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a"}},
		},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).
		WithObjects(box, testOndemandPV("pv-a")).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return fmt.Errorf("patch rejected")
			},
		}).Build()

	got, err := ReconcileOndemandVolumesMount(context.Background(), cli, cli, record.NewFakeRecorder(10), box, testOndemandRegistry())
	require.Error(t, err)
	assert.Nil(t, got)
	assert.Contains(t, err.Error(), "failed to patch sandbox")
	assert.Contains(t, err.Error(), "patch rejected")
}

func TestReconcileOndemandVolumesMountNilRecorder(t *testing.T) {
	existing := []agentsv1alpha1.CSIMountConfig{{PvName: "pv-a", MountPath: "/data/a"}}
	raw, err := json.Marshal(existing)
	require.NoError(t, err)
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "sbx",
			Namespace:   "default",
			Annotations: map[string]string{agentsv1alpha1.AnnotationCSIVolumeConfig: string(raw)},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			OndemandVolumesMount: []agentsv1alpha1.CSIMountConfig{{PvName: "pv-b", MountPath: "/data/a"}},
		},
	}
	cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).
		WithObjects(box, testOndemandPV("pv-a"), testOndemandPV("pv-b")).Build()

	got, err := ReconcileOndemandVolumesMount(context.Background(), cli, cli, nil, box, testOndemandRegistry())
	require.NoError(t, err)
	assert.Equal(t, box, got)
	assert.Equal(t, string(raw), box.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig])
}

func TestClearCSIVolumeRemountRequested(t *testing.T) {
	t.Run("marker absent is a no-op", func(t *testing.T) {
		box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "sbx", Namespace: "default"}}
		cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).WithObjects(box).Build()
		require.NoError(t, clearCSIVolumeRemountRequested(context.Background(), cli, box))
	})

	t.Run("patch failure is returned", func(t *testing.T) {
		box := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "sbx",
				Namespace: "default",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationCSIVolumeRemountRequested: ondemandRemountRequestedValue,
				},
			},
		}
		cli := fake.NewClientBuilder().WithScheme(testOndemandScheme()).
			WithObjects(box).
			WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return fmt.Errorf("patch rejected")
				},
			}).Build()
		err := clearCSIVolumeRemountRequested(context.Background(), cli, box)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to clear")
		assert.Equal(t, ondemandRemountRequestedValue, box.Annotations[agentsv1alpha1.AnnotationCSIVolumeRemountRequested])
	})
}
