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
	"fmt"
	"maps"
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
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/sidecarutils"
)

// simplePodGenFunc is a minimal PodGenerateFunc for testing that returns a
// basic pod without requiring a full sandbox template.
func simplePodGenFunc(_ context.Context, args PodGenerateArgs) (*corev1.Pod, error) {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            args.Box.Name,
			Namespace:       args.Box.Namespace,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(args.Box, sandboxControllerKind)},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "main", Image: "nginx:latest"},
			},
		},
	}, nil
}

func TestCreatePod(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	baseBox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			UID:       types.UID("sandbox-uid-001"),
		},
	}

	tests := []struct {
		name                    string
		createErr               error // error returned by the fake client Create; nil means success
		generateErr             error // error returned by the pod generator; nil means success
		existingPod             *corev1.Pod
		newStatus               *agentsv1alpha1.SandboxStatus
		expectError             string
		expectPod               bool   // whether a non-nil pod should be returned
		expectEvent             bool   // whether a Warning event should be emitted
		expectCond              bool   // whether a Ready=False condition should be set
		expectReason            string // expected condition reason
		expectMessage           string // expected substring in condition message and event
		expectCreateExpectation bool   // whether a pending create expectation should remain
	}{
		{
			name:                    "create succeeds - no event, no condition",
			createErr:               nil,
			newStatus:               &agentsv1alpha1.SandboxStatus{},
			expectError:             "",
			expectPod:               true,
			expectEvent:             false,
			expectCond:              false,
			expectCreateExpectation: true,
		},
		{
			name:          "pod generation fails - emits event and sets condition",
			generateErr:   fmt.Errorf("injection template runtime-aio not found"),
			newStatus:     &agentsv1alpha1.SandboxStatus{},
			expectError:   "injection template runtime-aio not found",
			expectPod:     false,
			expectEvent:   true,
			expectCond:    true,
			expectReason:  agentsv1alpha1.SandboxReadyReasonPodCreateFailed,
			expectMessage: "injection template runtime-aio not found",
		},
		{
			name:          "create fails with generic error - emits event and sets condition",
			createErr:     fmt.Errorf("pvc test-pvc is invalid"),
			newStatus:     &agentsv1alpha1.SandboxStatus{},
			expectError:   "pvc test-pvc is invalid",
			expectPod:     false,
			expectEvent:   true,
			expectCond:    true,
			expectReason:  agentsv1alpha1.SandboxReadyReasonPodCreateFailed,
			expectMessage: "pvc test-pvc is invalid",
		},
		{
			name:        "AlreadyExists is treated as idempotent success and records binding, no event, no condition",
			createErr:   apierrors.NewAlreadyExists(schema.GroupResource{Resource: "pods"}, "test-sandbox"),
			existingPod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"}},
			newStatus:   &agentsv1alpha1.SandboxStatus{},
			expectError: "",
			expectPod:   true,
			expectEvent: false,
			expectCond:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.existingPod != nil {
				pod := tt.existingPod.DeepCopy()
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(baseBox, sandboxControllerKind)}
				builder = builder.WithObjects(pod)
			}
			var fc client.Client
			if tt.createErr != nil {
				fc = builder.WithInterceptorFuncs(interceptor.Funcs{
					Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
						return tt.createErr
					},
				}).Build()
			} else {
				fc = builder.Build()
			}

			recorder := record.NewFakeRecorder(10)
			genFn := simplePodGenFunc
			if tt.generateErr != nil {
				genFn = func(_ context.Context, _ PodGenerateArgs) (*corev1.Pod, error) {
					return nil, tt.generateErr
				}
			}
			podControl := NewPodControl(fc, recorder, genFn)

			box := baseBox.DeepCopy()
			args := CreatePodArgs{
				Box:       box,
				NewStatus: tt.newStatus,
			}
			key := utils.GetControllerKey(box)
			ScaleExpectation.DeleteExpectations(key)
			t.Cleanup(func() { ScaleExpectation.DeleteExpectations(key) })

			pod, err := podControl.CreatePod(context.TODO(), args)

			// Error assertion
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				require.NoError(t, err)
			}

			// Pod assertion
			if tt.expectPod {
				require.NotNil(t, pod)
				if !tt.expectCond && tt.expectError == "" {
					assert.Equal(t, pod.Name, tt.newStatus.PodInfo.Name)
				}
			} else {
				assert.Nil(t, pod)
			}

			// Event assertion
			if tt.expectEvent {
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, "PodCreateFailed")
					if tt.expectMessage != "" {
						assert.Contains(t, event, tt.expectMessage)
					}
				default:
					t.Error("expected a Warning event to be recorded")
				}
			} else {
				select {
				case <-recorder.Events:
					t.Error("did not expect any event to be recorded")
				default:
					// expected - no event
				}
			}

			// Condition assertion
			if tt.expectCond {
				require.NotNil(t, tt.newStatus, "NewStatus should not be nil when expecting condition")
				cond := sandboxobservation.Condition(tt.newStatus, string(agentsv1alpha1.SandboxConditionReady))
				require.NotNil(t, cond, "expected Ready condition to be set")
				assert.Equal(t, metav1.ConditionFalse, cond.Status)
				assert.Equal(t, tt.expectReason, cond.Reason)
				if tt.expectMessage != "" {
					assert.Contains(t, cond.Message, tt.expectMessage)
				}
			} else {
				cond := sandboxobservation.Condition(tt.newStatus, string(agentsv1alpha1.SandboxConditionReady))
				assert.Nil(t, cond, "did not expect Ready condition to be set")
			}

			pendingCreate := ScaleExpectation.GetExpectations(key)[expectations.Create]
			assert.Equal(t, tt.expectCreateExpectation, pendingCreate.Has("test-sandbox"))
		})
	}
}

func TestCreatePodCheckpointAnnotation(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	baseBox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
	}

	tests := []struct {
		name             string
		checkpointID     string
		annotationKey    string // empty means not configured (default)
		expectAnnotation bool
		expectKey        string
		expectValue      string
	}{
		{
			name:             "annotation key not configured - no annotation set",
			checkpointID:     "cp-123",
			annotationKey:    "",
			expectAnnotation: false,
		},
		{
			name:             "annotation key configured with checkpoint ID - annotation set",
			checkpointID:     "cp-123",
			annotationKey:    "agents.kruise.io/checkpoint-id",
			expectAnnotation: true,
			expectKey:        "agents.kruise.io/checkpoint-id",
			expectValue:      "cp-123",
		},
		{
			name:             "annotation key configured but checkpoint ID empty - no annotation set",
			checkpointID:     "",
			annotationKey:    "agents.kruise.io/checkpoint-id",
			expectAnnotation: false,
		},
		{
			name:             "custom annotation key - annotation set with custom key",
			checkpointID:     "cp-456",
			annotationKey:    "custom.io/my-checkpoint",
			expectAnnotation: true,
			expectKey:        "custom.io/my-checkpoint",
			expectValue:      "cp-456",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := fake.NewClientBuilder().WithScheme(scheme).Build()
			recorder := record.NewFakeRecorder(10)
			podControl := NewPodControl(fc, recorder, simplePodGenFunc)
			if tt.annotationKey != "" {
				podControl.SetCheckpointIDAnnotationKey(tt.annotationKey)
			}

			box := baseBox.DeepCopy()
			args := CreatePodArgs{
				Box:          box,
				NewStatus:    &agentsv1alpha1.SandboxStatus{},
				CheckpointID: tt.checkpointID,
			}

			pod, err := podControl.CreatePod(context.TODO(), args)
			require.NoError(t, err)
			require.NotNil(t, pod)

			if tt.expectAnnotation {
				assert.Equal(t, tt.expectValue, pod.Annotations[tt.expectKey],
					"checkpoint annotation should be set with key %q", tt.expectKey)
			} else {
				// Verify no checkpoint-related annotation exists.
				// The pod may still have the CreatedBy annotation from generation.
				for k := range pod.Annotations {
					assert.NotContains(t, k, "checkpoint", "unexpected checkpoint annotation: %s", k)
				}
			}
		})
	}
}

// TestCreatePodStampsRuntimeTLSAnnotation verifies the write-once runtime TLS
// stamp performed by CreatePod: when the controller is configured with runtime
// client TLS material, the call site opts in via AdvertiseRuntimeTLS and the
// sandbox declares the agent-runtime runtime, the canonical TLS port is
// persisted onto the sandbox before the pod is created; an already stamped
// value is never overwritten; an opted-out call site (resume path), a
// controller without TLS material or a sandbox without the agent-runtime
// runtime leaves the sandbox untouched; and a stamp failure aborts pod
// creation.
func TestCreatePodStampsRuntimeTLSAnnotation(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name           string
		tlsConfigured  bool // controller holds runtime client TLS material
		advertise      bool // CreatePodArgs.AdvertiseRuntimeTLS
		withoutRuntime bool // sandbox does not declare the agent-runtime runtime
		boxAnnotations map[string]string
		patchErr       error // error returned by the fake client Patch
		expectError    string
		wantValue      string // expected sandbox annotation value after CreatePod, "" means absent
		wantPodCreated bool
	}{
		{
			name:           "tls configured and call site opted in, sandbox gets stamped before create",
			tlsConfigured:  true,
			advertise:      true,
			wantValue:      "49984",
			wantPodCreated: true,
		},
		{
			name:           "already stamped value is kept (write-once)",
			tlsConfigured:  true,
			advertise:      true,
			boxAnnotations: map[string]string{agentsv1alpha1.AnnotationRuntimeTLSPort: "50000"},
			wantValue:      "50000",
			wantPodCreated: true,
		},
		{
			name:           "call site not opted in (resume path) leaves sandbox untouched",
			tlsConfigured:  true,
			advertise:      false,
			wantValue:      "",
			wantPodCreated: true,
		},
		{
			name:           "controller without runtime client TLS material leaves sandbox untouched",
			tlsConfigured:  false,
			advertise:      true,
			wantValue:      "",
			wantPodCreated: true,
		},
		{
			name:           "sandbox without agent-runtime runtime is not stamped",
			tlsConfigured:  true,
			advertise:      true,
			withoutRuntime: true,
			wantValue:      "",
			wantPodCreated: true,
		},
		{
			name:           "stamp failure aborts pod creation",
			tlsConfigured:  true,
			advertise:      true,
			patchErr:       fmt.Errorf("patch denied"),
			expectError:    "failed to stamp runtime TLS annotation",
			wantValue:      "", // persisted sandbox must stay unpolluted
			wantPodCreated: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "stamp-sbx",
					Namespace:   "default",
					Annotations: tt.boxAnnotations,
				},
			}
			if !tt.withoutRuntime {
				box.Spec.Runtimes = []agentsv1alpha1.RuntimeConfig{
					{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
				}
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box)
			if tt.patchErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
						return tt.patchErr
					},
				})
			}
			fc := builder.Build()

			podControl := NewPodControl(fc, record.NewFakeRecorder(10), simplePodGenFunc)
			podControl.SetAdvertiseRuntimeTLS(tt.tlsConfigured)

			pod, err := podControl.CreatePod(context.TODO(), CreatePodArgs{
				Box:                 box,
				NewStatus:           &agentsv1alpha1.SandboxStatus{},
				AdvertiseRuntimeTLS: tt.advertise,
			})

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				assert.Nil(t, pod)
			} else {
				require.NoError(t, err)
				require.NotNil(t, pod)
			}

			// The persisted sandbox is the consumer-visible view; on the success
			// path the in-memory sandbox must agree with it so later status
			// writes in the same reconcile observe the stamp. On a stamp failure
			// the reconcile aborts and the mutated in-memory object is discarded,
			// so only the persisted view is asserted.
			if tt.patchErr == nil {
				assert.Equal(t, tt.wantValue, box.Annotations[agentsv1alpha1.AnnotationRuntimeTLSPort])
			}
			persisted := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fc.Get(context.TODO(),
				types.NamespacedName{Namespace: "default", Name: "stamp-sbx"}, persisted))
			assert.Equal(t, tt.wantValue, persisted.Annotations[agentsv1alpha1.AnnotationRuntimeTLSPort])

			createdPod := &corev1.Pod{}
			getErr := fc.Get(context.TODO(), types.NamespacedName{Namespace: "default", Name: "stamp-sbx"}, createdPod)
			if tt.wantPodCreated {
				assert.NoError(t, getErr, "expected the pod to be created")
			} else {
				assert.True(t, apierrors.IsNotFound(getErr), "expected pod creation to be aborted")
			}
		})
	}
}

// TestCreatePodRuntimeInjectionProfile verifies that CreatePod detects the
// runtime injection profile of the pod a checkpoint delta was taken from and
// passes it to the generator, so the injection reproduces that profile. A
// malformed delta falls back to selecting the profile from the configuration.
func TestCreatePodRuntimeInjectionProfile(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	baseBox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
	}

	tests := []struct {
		name        string
		delta       *runtime.RawExtension
		wantProfile string
	}{
		{
			name:        "no delta",
			wantProfile: "",
		},
		{
			name:        "delta without raw content",
			delta:       &runtime.RawExtension{},
			wantProfile: "",
		},
		{
			name: "all-in-one delta",
			delta: &runtime.RawExtension{Raw: []byte(
				`{"spec":{"initContainers":[{"name":"agent-runtime","image":"runtimed:aio","env":[{"name":"RUNTIMED_ENABLED_SERVICES","value":"agent-runtime"}]}]}}`)},
			wantProfile: sidecarutils.RuntimeInjectionProfileAllInOne,
		},
		{
			name: "legacy delta",
			delta: &runtime.RawExtension{Raw: []byte(
				`{"spec":{"initContainers":[{"name":"agent-runtime","image":"runtime:legacy"}]}}`)},
			wantProfile: sidecarutils.RuntimeInjectionProfileLegacy,
		},
		{
			name: "delta without the agent-runtime container",
			delta: &runtime.RawExtension{Raw: []byte(
				`{"spec":{"containers":[{"name":"main","image":"nginx"}]}}`)},
			wantProfile: "",
		},
		{
			name:        "malformed delta",
			delta:       &runtime.RawExtension{Raw: []byte(`{"spec":`)},
			wantProfile: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotProfile string
			gen := func(_ context.Context, args PodGenerateArgs) (*corev1.Pod, error) {
				gotProfile = args.RuntimeInjectionProfile
				return simplePodGenFunc(context.Background(), args)
			}
			podControl := NewPodControl(fake.NewClientBuilder().WithScheme(scheme).Build(), record.NewFakeRecorder(10), gen)

			pod, err := podControl.CreatePod(context.TODO(), CreatePodArgs{
				Box:              baseBox.DeepCopy(),
				NewStatus:        &agentsv1alpha1.SandboxStatus{},
				PodTemplateDelta: tt.delta,
			})

			require.NoError(t, err)
			require.NotNil(t, pod)
			assert.Equal(t, tt.wantProfile, gotProfile)
		})
	}
}

// TestGeneratePodFromSandboxRuntimeInjectionGate verifies that the generator
// passes the controller-owned RuntimeAIO feature gate and the resume profile
// into the injector: the gate alone selects the profile of a new pod, while a
// resume keeps the profile its checkpoint delta was taken from even with the
// gate off. A missing all-in-one template falls back to legacy for new pods.
func TestGeneratePodFromSandboxRuntimeInjectionGate(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	configData := map[string]string{
		sidecarutils.KEY_RUNTIME_INJECTION_CONFIG: `{"mainContainer":{},"csiSidecar":[{"name":"agent-runtime","image":"runtime:legacy"}],"volume":[]}`,
		sidecarutils.KEY_CSI_INJECTION_CONFIG:     `{"mainContainer":{},"csiSidecar":[{"name":"csi-sidecar","image":"csi:legacy"},{"name":"csi-agent-sidecar","image":"csi-agent:legacy"}],"volume":[]}`,
		sidecarutils.KeyRuntimeAIOInjectionConfig: `{"mainContainer":{},"initContainers":[{"name":"agent-runtime","image":"runtimed:aio","restartPolicy":"Always","env":[{"name":"RUNTIMED_ENABLED_SERVICES","valueFrom":{"fieldRef":{"fieldPath":"metadata.annotations['agents.kruise.io/runtimed-plugins']"}}}]}],"volume":[]}`,
	}

	legacyInit := []string{"csi-sidecar=csi:legacy", "csi-agent-sidecar=csi-agent:legacy", "agent-runtime=runtime:legacy"}
	aioInit := []string{"agent-runtime=runtimed:aio"}

	tests := []struct {
		name          string
		gate          bool
		omitAIO       bool
		resumeProfile string
		checkpoint    *runtime.RawExtension
		wantErr       error
		wantInit      []string
		wantServices  string
	}{
		{
			name:     "gate off injects the legacy profile",
			wantInit: legacyInit,
		},
		{
			name:         "gate on injects the all-in-one profile",
			gate:         true,
			wantInit:     aioInit,
			wantServices: "agent-runtime,csi",
		},
		{
			name:     "gate on falls back to legacy without the all-in-one template",
			gate:     true,
			omitAIO:  true,
			wantInit: legacyInit,
		},
		{
			name:          "gate on resumes a legacy pod with the legacy profile",
			gate:          true,
			resumeProfile: sidecarutils.RuntimeInjectionProfileLegacy,
			wantInit:      legacyInit,
		},
		{
			name:          "gate off resumes an all-in-one pod with its recorded profile",
			resumeProfile: sidecarutils.RuntimeInjectionProfileAllInOne,
			wantInit:      aioInit,
			wantServices:  "agent-runtime,csi",
		},
		{
			name: "checkpoint preserves historical runtime first ordering",
			gate: true,
			checkpoint: &runtime.RawExtension{Raw: []byte(`{"spec":{"initContainers":[
				{"name":"agent-runtime","image":"runtime:checkpoint"},
				{"name":"csi-sidecar","image":"csi:checkpoint"},
				{"name":"csi-agent-sidecar","image":"csi-agent:checkpoint"}
			]}}`)},
			wantInit: []string{"agent-runtime=runtime:checkpoint", "csi-sidecar=csi:checkpoint", "csi-agent-sidecar=csi-agent:checkpoint"},
		},
		{
			name: "checkpoint preserves CSI first ordering",
			gate: true,
			checkpoint: &runtime.RawExtension{Raw: []byte(`{"spec":{"initContainers":[
				{"name":"csi-sidecar","image":"csi:checkpoint"},
				{"name":"csi-agent-sidecar","image":"csi-agent:checkpoint"},
				{"name":"agent-runtime","image":"runtime:checkpoint"}
			]}}`)},
			wantInit: []string{"csi-sidecar=csi:checkpoint", "csi-agent-sidecar=csi-agent:checkpoint", "agent-runtime=runtime:checkpoint"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, utilfeature.DefaultMutableFeatureGate.Set(fmt.Sprintf("RuntimeAIO=%t", tt.gate)))
			t.Cleanup(func() {
				_ = utilfeature.DefaultMutableFeatureGate.Set("RuntimeAIO=false")
			})

			data := maps.Clone(configData)
			if tt.omitAIO {
				delete(data, sidecarutils.KeyRuntimeAIOInjectionConfig)
			}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sidecarutils.SandboxInjectionConfigName,
					Namespace: utils.DefaultSandboxDeployNamespace,
				},
				Data: data,
			}).Build()

			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "aio-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime},
						{Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount},
					},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "app", Image: "nginx:latest"}},
							},
						},
					},
				},
			}

			var pod *corev1.Pod
			var err error
			if tt.checkpoint != nil {
				control := NewPodControl(cli, record.NewFakeRecorder(10), GeneratePodFromSandbox)
				pod, err = control.CreatePod(context.Background(), CreatePodArgs{
					Box:              sandbox,
					NewStatus:        &agentsv1alpha1.SandboxStatus{UpdateRevision: "rev-aio"},
					IsResume:         true,
					PodTemplateDelta: tt.checkpoint,
				})
				t.Cleanup(func() { ScaleExpectation.DeleteExpectations(utils.GetControllerKey(sandbox)) })
			} else {
				pod, err = GeneratePodFromSandbox(context.Background(), PodGenerateArgs{
					Client:                  cli,
					Box:                     sandbox,
					NewStatus:               &agentsv1alpha1.SandboxStatus{UpdateRevision: "rev-aio"},
					RuntimeInjectionProfile: tt.resumeProfile,
				})
			}

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				assert.Nil(t, pod)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, pod)

			var gotInit []string
			for _, c := range pod.Spec.InitContainers {
				gotInit = append(gotInit, c.Name+"="+c.Image)
			}
			assert.Equal(t, tt.wantInit, gotInit)
			assert.Equal(t, tt.wantServices, pod.Annotations[sidecarutils.AnnotationRuntimedPlugins])
		})
	}
}

func TestCreatePodRecoversReplacementAfterStatusWriteFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			UID:       types.UID("sandbox-uid-001"),
		},
		Status: agentsv1alpha1.SandboxStatus{
			PodInfo: agentsv1alpha1.PodInfo{Name: "old-pod-name"},
		},
	}
	fc := fake.NewClientBuilder().WithScheme(scheme).Build()
	recorder := record.NewFakeRecorder(10)
	control := NewPodControl(fc, recorder, simplePodGenFunc)

	// Simulate the controller looking up the stale binding before creating.
	staleLookup := &corev1.Pod{}
	assert.True(t, apierrors.IsNotFound(fc.Get(context.Background(), client.ObjectKey{Namespace: sandbox.Namespace, Name: agentsv1alpha1.PodNameFor(sandbox)}, staleLookup)))

	firstStatus := &agentsv1alpha1.SandboxStatus{UpdateRevision: "rev1"}
	firstPod, err := control.CreatePod(context.Background(), CreatePodArgs{Box: sandbox, NewStatus: firstStatus})
	require.NoError(t, err)
	require.NotNil(t, firstPod)
	assert.Equal(t, sandbox.Name, firstPod.Name)
	assert.Equal(t, firstPod.Name, firstStatus.PodInfo.Name)

	// The status write failed: box.Status still points at old-pod-name.
	assert.Equal(t, "old-pod-name", sandbox.Status.PodInfo.Name)

	secondStatus := &agentsv1alpha1.SandboxStatus{UpdateRevision: "rev1"}
	recoveredPod, err := control.CreatePod(context.Background(), CreatePodArgs{Box: sandbox, NewStatus: secondStatus})
	require.NoError(t, err)
	require.NotNil(t, recoveredPod)
	assert.Equal(t, firstPod.Name, recoveredPod.Name)
	assert.Equal(t, firstPod.Name, secondStatus.PodInfo.Name)

	pods := &corev1.PodList{}
	require.NoError(t, fc.List(context.Background(), pods, client.InNamespace(sandbox.Namespace)))
	assert.Len(t, pods.Items, 1)
	owner := metav1.GetControllerOf(&pods.Items[0])
	require.NotNil(t, owner)
	assert.Equal(t, sandbox.UID, owner.UID)
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected event: %s", event)
	default:
	}
}

// TestCreatePodPinsRestoreNode verifies the node pinning CreatePod applies for
// a node-local checkpoint: the restored pod must land on the node holding the
// artifacts, the requirement must be ANDed into every pre-existing node
// selector term (terms are ORed against each other, so appending a term would
// widen the constraint instead of narrowing it), and a pod without a restore
// node must keep its generated affinity untouched.
func TestCreatePodPinsRestoreNode(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	zoneTerm := func(zone string) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{
			MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key:      "topology.kubernetes.io/zone",
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{zone},
			}},
		}
	}
	preferred := []corev1.PreferredSchedulingTerm{{Weight: 10, Preference: zoneTerm("zone-a")}}

	tests := []struct {
		name            string
		restoreNodeName string
		affinity        *corev1.Affinity
		// wantTerms is the number of required node selector terms the pod must
		// end up with; each of them must carry the metadata.name requirement.
		wantTerms int
		// wantPinned is false when no node pinning must be applied at all.
		wantPinned bool
	}{
		{
			name:            "no restore node leaves the generated pod alone",
			restoreNodeName: "",
			wantPinned:      false,
		},
		{
			name:            "pod without affinity gets a single pinning term",
			restoreNodeName: "node-1",
			wantTerms:       1,
			wantPinned:      true,
		},
		{
			name:            "pod with an empty affinity gets a single pinning term",
			restoreNodeName: "node-1",
			affinity:        &corev1.Affinity{},
			wantTerms:       1,
			wantPinned:      true,
		},
		{
			name:            "preferred-only node affinity gains a required pinning term",
			restoreNodeName: "node-1",
			affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: preferred,
			}},
			wantTerms:  1,
			wantPinned: true,
		},
		{
			name:            "an empty required term list is replaced rather than extended",
			restoreNodeName: "node-1",
			affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{},
			}},
			wantTerms:  1,
			wantPinned: true,
		},
		{
			name:            "every existing required term is narrowed",
			restoreNodeName: "node-1",
			affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{zoneTerm("zone-a"), zoneTerm("zone-b")},
				},
			}},
			wantTerms:  2,
			wantPinned: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := fake.NewClientBuilder().WithScheme(scheme).Build()
			generate := func(ctx context.Context, args PodGenerateArgs) (*corev1.Pod, error) {
				pod, err := simplePodGenFunc(ctx, args)
				if err != nil {
					return nil, err
				}
				pod.Spec.Affinity = tt.affinity.DeepCopy()
				return pod, nil
			}
			podControl := NewPodControl(fc, record.NewFakeRecorder(10), generate)

			pod, err := podControl.CreatePod(context.TODO(), CreatePodArgs{
				Box:             &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"}},
				NewStatus:       &agentsv1alpha1.SandboxStatus{},
				IsResume:        true,
				RestoreNodeName: tt.restoreNodeName,
			})
			require.NoError(t, err)
			require.NotNil(t, pod)

			if !tt.wantPinned {
				assert.Equal(t, tt.affinity, pod.Spec.Affinity, "affinity must not be touched without a restore node")
				// The pod stays schedulable anywhere, which is what a remote
				// checkpoint (or no checkpoint at all) requires.
				assert.Empty(t, pod.Spec.NodeName)
				return
			}

			require.NotNil(t, pod.Spec.Affinity)
			require.NotNil(t, pod.Spec.Affinity.NodeAffinity)
			selector := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			require.NotNil(t, selector)
			require.Len(t, selector.NodeSelectorTerms, tt.wantTerms)
			for i, term := range selector.NodeSelectorTerms {
				assert.Contains(t, term.MatchFields, corev1.NodeSelectorRequirement{
					Key:      "metadata.name",
					Operator: corev1.NodeSelectorOpIn,
					Values:   []string{tt.restoreNodeName},
				}, "term %d must be narrowed to the restore node", i)
			}
			// Pinning goes through the scheduler, so the pod must not be bound
			// directly: a node that cannot host it has to leave the pod Pending
			// with the usual scheduling events.
			assert.Empty(t, pod.Spec.NodeName)
			// Unrelated affinity the generator produced must survive.
			if tt.affinity != nil && tt.affinity.NodeAffinity != nil &&
				len(tt.affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution) > 0 {
				assert.Equal(t, preferred, pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution)
			}
		})
	}
}

// TestCreatePodRestoresSharedCheckpoint verifies the pod creation for a
// checkpoint on shared storage: the pod is restricted to the checkpoint nodes
// in every required term, the checkpoint is marked in use before the pod
// exists, and any failure on the way leaves neither a pod nor a mark behind.
func TestCreatePodRestoresSharedCheckpoint(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	const annotationKey = "example.com/checkpoint-id"
	box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "sandbox-uid"}}
	newCheckpoint := func() *agentsv1alpha1.Checkpoint {
		return &agentsv1alpha1.Checkpoint{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-sandbox-cp",
				Namespace:  "default",
				Finalizers: []string{agentsv1alpha1.CheckpointFinalizer},
			},
			Status: agentsv1alpha1.CheckpointStatus{
				Phase:        agentsv1alpha1.CheckpointSucceeded,
				CheckpointId: "cp-id",
				CheckpointLocation: &agentsv1alpha1.CheckpointSource{
					Type:   agentsv1alpha1.CheckpointSourceTypeRemote,
					Remote: &agentsv1alpha1.RemoteCheckpointSource{Endpoint: "nas-1", Path: "cp-id"},
				},
			},
		}
	}
	checkpointNodeRequirement := corev1.NodeSelectorRequirement{
		Key:      agentsv1alpha1.CheckpointNodeLabel,
		Operator: corev1.NodeSelectorOpIn,
		Values:   []string{"true"},
	}
	zoneTerm := func(zone string) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{
			Key:      "topology.kubernetes.io/zone",
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{zone},
		}}}
	}

	tests := []struct {
		name          string
		annotationKey string
		affinity      *corev1.Affinity
		// staleCheckpoint hands CreatePod a copy older than the stored one.
		staleCheckpoint bool
		wantErr         bool
		wantTerms       int
	}{
		{
			name:          "pod without affinity is restricted to the checkpoint nodes",
			annotationKey: annotationKey,
			wantTerms:     1,
		},
		{
			name:          "every existing required term is narrowed",
			annotationKey: annotationKey,
			affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{zoneTerm("zone-a"), zoneTerm("zone-b")},
				},
			}},
			wantTerms: 2,
		},
		{
			// Without the annotation the runtime would cold-start the pod
			// and silently lose the checkpointed state.
			name:    "controller without the checkpoint id annotation key refuses",
			wantErr: true,
		},
		{
			name:            "stale checkpoint fails the creation",
			annotationKey:   annotationKey,
			staleCheckpoint: true,
			wantErr:         true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored := newCheckpoint()
			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stored).Build()
			generate := func(ctx context.Context, args PodGenerateArgs) (*corev1.Pod, error) {
				pod, err := simplePodGenFunc(ctx, args)
				if err != nil {
					return nil, err
				}
				pod.Spec.Affinity = tt.affinity.DeepCopy()
				return pod, nil
			}
			podControl := NewPodControl(fc, record.NewFakeRecorder(10), generate)
			podControl.SetCheckpointIDAnnotationKey(tt.annotationKey)

			cp := &agentsv1alpha1.Checkpoint{}
			require.NoError(t, fc.Get(context.TODO(), client.ObjectKeyFromObject(stored), cp))
			if tt.staleCheckpoint {
				cp.ResourceVersion = "1"
			}

			pod, err := podControl.CreatePod(context.TODO(), CreatePodArgs{
				Box:              box.DeepCopy(),
				NewStatus:        &agentsv1alpha1.SandboxStatus{},
				IsResume:         true,
				CheckpointID:     "cp-id",
				SharedCheckpoint: cp,
			})

			got := &agentsv1alpha1.Checkpoint{}
			require.NoError(t, fc.Get(context.TODO(), client.ObjectKeyFromObject(stored), got))
			created := &corev1.Pod{}
			getPodErr := fc.Get(context.TODO(), client.ObjectKeyFromObject(box), created)
			if tt.wantErr {
				require.Error(t, err)
				assert.Nil(t, pod)
				assert.True(t, apierrors.IsNotFound(getPodErr), "no pod must be created, get error = %v", getPodErr)
				assert.Equal(t, []string{agentsv1alpha1.CheckpointFinalizer}, got.Finalizers)
				return
			}
			require.NoError(t, err)
			require.NoError(t, getPodErr)
			assert.Equal(t, []string{agentsv1alpha1.CheckpointFinalizer}, got.Finalizers)
			assert.Equal(t, created.Name, got.Annotations[agentsv1alpha1.AnnotationCheckpointRestorePod])
			assert.Equal(t, "cp-id", created.Annotations[annotationKey])
			// Any checkpoint node may host the pod, so it is not pinned.
			assert.Empty(t, created.Spec.NodeName)
			require.NotNil(t, created.Spec.Affinity)
			require.NotNil(t, created.Spec.Affinity.NodeAffinity)
			selector := created.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			require.NotNil(t, selector)
			require.Len(t, selector.NodeSelectorTerms, tt.wantTerms)
			for i, term := range selector.NodeSelectorTerms {
				assert.Contains(t, term.MatchExpressions, checkpointNodeRequirement, "term %d must be narrowed to the checkpoint nodes", i)
				assert.Empty(t, term.MatchFields, "term %d must not pin a node", i)
			}
		})
	}
}
