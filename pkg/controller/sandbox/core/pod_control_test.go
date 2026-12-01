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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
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
	"github.com/openkruise/agents/pkg/utils"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/sidecarutils"
)

// simplePodGenFunc is a minimal PodGenerateFunc for testing that returns a
// basic pod without requiring a full sandbox template.
func simplePodGenFunc(_ context.Context, args PodGenerateArgs) (*corev1.Pod, error) {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      args.Box.Name,
			Namespace: args.Box.Namespace,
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
		},
	}

	tests := []struct {
		name          string
		createErr     error // error returned by the fake client Create; nil means success
		generateErr   error // error returned by the pod generator; nil means success
		newStatus     *agentsv1alpha1.SandboxStatus
		expectError   string
		expectPod     bool   // whether a non-nil pod should be returned
		expectEvent   bool   // whether a Warning event should be emitted
		expectCond    bool   // whether a Ready=False condition should be set
		expectReason  string // expected condition reason
		expectMessage string // expected substring in condition message and event
	}{
		{
			name:        "create succeeds - no event, no condition",
			createErr:   nil,
			newStatus:   &agentsv1alpha1.SandboxStatus{},
			expectError: "",
			expectPod:   true,
			expectEvent: false,
			expectCond:  false,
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
			name:        "create fails with AlreadyExists - no event, no condition, returns pod",
			createErr:   apierrors.NewAlreadyExists(schema.GroupResource{Resource: "pods"}, "test-sandbox"),
			newStatus:   &agentsv1alpha1.SandboxStatus{},
			expectError: "",
			expectPod:   true,
			expectEvent: false,
			expectCond:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fc client.Client
			if tt.createErr != nil {
				fc = fake.NewClientBuilder().WithScheme(scheme).
					WithInterceptorFuncs(interceptor.Funcs{
						Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
							return tt.createErr
						},
					}).Build()
			} else {
				fc = fake.NewClientBuilder().WithScheme(scheme).Build()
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
				assert.NotNil(t, pod)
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
				cond := utils.GetSandboxCondition(tt.newStatus, string(agentsv1alpha1.SandboxConditionReady))
				require.NotNil(t, cond, "expected Ready condition to be set")
				assert.Equal(t, metav1.ConditionFalse, cond.Status)
				assert.Equal(t, tt.expectReason, cond.Reason)
				if tt.expectMessage != "" {
					assert.Contains(t, cond.Message, tt.expectMessage)
				}
			} else {
				cond := utils.GetSandboxCondition(tt.newStatus, string(agentsv1alpha1.SandboxConditionReady))
				assert.Nil(t, cond, "did not expect Ready condition to be set")
			}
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

func TestCreatePodOSSPreparation(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	for _, tt := range []struct {
		name                                                                            string
		existing, ready, noNode, cordoned, failed, wrongOwner, noKey, badDelta, wrongID bool
		createErr, deleteErr                                                            bool
		deleting, revokeBeforeDelete, goneBeforeDelete, replacedBeforeDelete            bool
		wantErr                                                                         string
		wantPod, wantPrepare                                                            bool
	}{
		{name: "initial restore creates only a preparation Pod", wantErr: "waiting for checkpoint preparation", wantPrepare: true},
		{name: "incomplete download blocks restore Pod creation", existing: true, wantErr: "waiting for checkpoint preparation", wantPrepare: true},
		{name: "verified artifacts pin restore to the download node", existing: true, ready: true, wantPod: true},
		{name: "do not consume a deleting preparation Pod", existing: true, ready: true, deleting: true, wantErr: "waiting for checkpoint preparation", wantPrepare: true},
		{name: "revoked readiness blocks restore", existing: true, ready: true, revokeBeforeDelete: true, wantErr: "waiting for checkpoint preparation", wantPrepare: true},
		{name: "deleted preparation Pod invalidates stale readiness", existing: true, ready: true, goneBeforeDelete: true, wantErr: "waiting for checkpoint preparation"},
		{name: "stale readiness must not delete a same-name replacement", existing: true, ready: true, replacedBeforeDelete: true, wantErr: "waiting for checkpoint preparation", wantPrepare: true},
		{name: "reselect after the download node disappears", existing: true, ready: true, noNode: true, wantErr: "waiting for checkpoint preparation"},
		{name: "reselect after the download node is cordoned", existing: true, ready: true, cordoned: true, wantErr: "waiting for checkpoint preparation"},
		{name: "reselect after preparation Pod failure", existing: true, failed: true, wantErr: "waiting for checkpoint preparation"},
		{name: "reject mismatched ownership", existing: true, wrongOwner: true, wantErr: "ownership mismatch", wantPrepare: true},
		{name: "fail closed without restore annotation configuration", noKey: true, wantErr: "checkpoint-id-annotation-key"},
		{name: "fail closed on a malformed delta", badDelta: true, wantErr: "apply OSS checkpoint delta"},
		{name: "fail closed on a mismatched checkpoint ID", wrongID: true, wantErr: "ID mismatch"},
		{name: "preparation Pod creation failure is retryable", createErr: true, wantErr: "create denied"},
		{name: "preparation Pod deletion failure blocks restore", existing: true, ready: true, deleteErr: true, wantErr: "delete denied", wantPrepare: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			box := newCheckpointTestSandbox()
			t.Cleanup(func() { ScaleExpectation.DeleteExpectations(GetControllerKey(box)) })
			cp := newCheckpointTestCP("remote-checkpoint", box, agentsv1alpha1.CheckpointSucceeded)
			cp.UID = "checkpoint-uid"
			cp.Status.CheckpointId = "cp-checkpoint-uid"
			cp.Status.CheckpointLocation = &agentsv1alpha1.CheckpointSource{Type: agentsv1alpha1.CheckpointSourceTypeRemote, Remote: &agentsv1alpha1.RemoteCheckpointSource{Endpoint: "oss://test-bucket", Path: "default/cp-checkpoint-uid", SHA256: strings.Repeat("a", 64)}}
			desired, err := simplePodGenFunc(ctx, PodGenerateArgs{Box: box})
			require.NoError(t, err)
			prepare := buildPreparationPod(box, desired, cp, "pause:test")
			prepare.UID = "prepare-uid"
			prepare.Spec.NodeName = "node-b"
			if tt.ready {
				prepare.Annotations[agentsv1alpha1.CheckpointPrepareReadyAnnotation] = "prepare-uid:node-b:" + cp.Status.CheckpointLocation.Remote.SHA256
			}
			if tt.wrongOwner {
				prepare.OwnerReferences[0].UID = "wrong"
			}
			if tt.failed {
				prepare.Status.Phase = corev1.PodFailed
			}
			if tt.deleting {
				prepare.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
				prepare.Finalizers = []string{"test.example/hold"}
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box, cp)
			if tt.existing {
				builder = builder.WithObjects(prepare)
			}
			if !tt.noNode {
				builder = builder.WithObjects(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-b"}, Spec: corev1.NodeSpec{Unschedulable: tt.cordoned}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}})
			}
			deleteCalls := 0
			builder = builder.WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if tt.createErr {
						return fmt.Errorf("create denied")
					}
					return cli.Create(ctx, obj, opts...)
				},
				Delete: func(ctx context.Context, cli client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleteCalls++
					if tt.deleteErr {
						return fmt.Errorf("delete denied")
					}
					if tt.ready && !tt.noNode && !tt.cordoned {
						options := (&client.DeleteOptions{}).ApplyOptions(opts)
						require.NotNil(t, options.Preconditions)
						require.NotNil(t, options.Preconditions.UID)
						require.NotNil(t, options.Preconditions.ResourceVersion)
						assert.Equal(t, obj.GetUID(), *options.Preconditions.UID)
						assert.Equal(t, obj.GetResourceVersion(), *options.Preconditions.ResourceVersion)
					}
					if tt.revokeBeforeDelete {
						current := &corev1.Pod{}
						require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(obj), current))
						delete(current.Annotations, agentsv1alpha1.CheckpointPrepareReadyAnnotation)
						require.NoError(t, cli.Update(ctx, current))
					}
					if tt.goneBeforeDelete || tt.replacedBeforeDelete {
						require.NoError(t, cli.Delete(ctx, obj))
						if tt.replacedBeforeDelete {
							replacement := prepare.DeepCopy()
							replacement.UID = "new-prepare-uid"
							replacement.ResourceVersion = ""
							delete(replacement.Annotations, agentsv1alpha1.CheckpointPrepareReadyAnnotation)
							require.NoError(t, cli.Create(ctx, replacement))
						}
					}
					return cli.Delete(ctx, obj, opts...)
				},
			})
			cli := builder.Build()
			control := NewPodControl(cli, record.NewFakeRecorder(10), simplePodGenFunc)
			if !tt.noKey {
				control.SetCheckpointIDAnnotationKey("runtime.example/checkpoint")
			}
			args := CreatePodArgs{Box: box, NewStatus: &agentsv1alpha1.SandboxStatus{}, CheckpointID: cp.Status.CheckpointId, RemoteCheckpoint: cp}
			if tt.badDelta {
				args.PodTemplateDelta = &runtime.RawExtension{Raw: []byte(`{"spec":`)}
			}
			if tt.wrongID {
				args.CheckpointID = "wrong"
			}
			pod, err := control.CreatePod(ctx, args)
			if tt.deleting {
				assert.Zero(t, deleteCalls)
			}
			if tt.revokeBeforeDelete || tt.goneBeforeDelete || tt.replacedBeforeDelete {
				assert.Equal(t, 1, deleteCalls)
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, pod)
			} else {
				require.NoError(t, err)
			}
			got := &corev1.Pod{}
			err = cli.Get(ctx, types.NamespacedName{Namespace: box.Namespace, Name: box.Name}, got)
			if tt.wantPod {
				require.NoError(t, err)
				assert.Empty(t, got.Spec.NodeName)
				assert.Equal(t, cp.Status.CheckpointId, got.Annotations["runtime.example/checkpoint"])
				require.NotNil(t, got.Spec.Affinity)
				for _, term := range got.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
					assert.Contains(t, term.MatchFields, corev1.NodeSelectorRequirement{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"node-b"}})
				}
			} else {
				assert.True(t, apierrors.IsNotFound(err), "the workload Pod must not be created before the restore gate opens")
			}
			err = cli.Get(ctx, types.NamespacedName{Namespace: box.Namespace, Name: preparationPodName(cp)}, got)
			if tt.wantPrepare {
				require.NoError(t, err)
				assert.Empty(t, got.Annotations["runtime.example/checkpoint"])
				if tt.revokeBeforeDelete || tt.replacedBeforeDelete {
					assert.Empty(t, got.Annotations[agentsv1alpha1.CheckpointPrepareReadyAnnotation])
				}
				if tt.replacedBeforeDelete {
					assert.Equal(t, types.UID("new-prepare-uid"), got.UID)
				}
			} else {
				assert.True(t, apierrors.IsNotFound(err))
			}
		})
	}
}

func TestBuildPreparationPod(t *testing.T) {
	for _, terms := range []int{0, 2} {
		t.Run(fmt.Sprintf("affinity-terms=%d", terms), func(t *testing.T) {
			box := newCheckpointTestSandbox()
			cp := newCheckpointTestCP("remote", box, agentsv1alpha1.CheckpointSucceeded)
			cp.UID = "cp-uid"
			desired, err := simplePodGenFunc(context.Background(), PodGenerateArgs{Box: box})
			require.NoError(t, err)
			desired.Labels = map[string]string{"app": "sandbox"}
			desired.Annotations = map[string]string{"runtime.example/checkpoint": "cp-uid"}
			desired.Spec.RuntimeClassName = new(string)
			*desired.Spec.RuntimeClassName = "kata"
			desired.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "example/gate"}}
			desired.Spec.Volumes = []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}}}
			desired.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}
			desired.Spec.Containers[0].Command = []string{"business"}
			desired.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "SECRET", Value: "value"}}
			desired.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}
			desired.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "business-init", Command: []string{"business-init"}}}
			if terms > 0 {
				desired.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}}, {MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"b"}}}}}}}}
			}
			before := desired.DeepCopy()
			pod := buildPreparationPod(box, desired, cp, "pause:test")
			assert.Equal(t, before, desired, "the final restore template must remain unchanged")
			assert.Equal(t, desired.Spec.RuntimeClassName, pod.Spec.RuntimeClassName)
			assert.Equal(t, desired.Spec.Volumes, pod.Spec.Volumes)
			assert.Equal(t, desired.Spec.SchedulingGates, pod.Spec.SchedulingGates)
			assert.Equal(t, desired.Spec.Containers[0].Resources, pod.Spec.Containers[0].Resources)
			assert.Equal(t, "sandbox", pod.Labels["app"])
			assert.Empty(t, pod.Annotations["runtime.example/checkpoint"])
			assert.Equal(t, "pause:test", pod.Spec.Containers[0].Image)
			assert.Empty(t, pod.Spec.Containers[0].Command)
			assert.Empty(t, pod.Spec.Containers[0].Env)
			assert.Empty(t, pod.Spec.Containers[0].VolumeMounts)
			assert.Equal(t, "pause:test", pod.Spec.InitContainers[0].Image)
			assert.Empty(t, pod.Spec.InitContainers[0].Command)
			require.Len(t, pod.Spec.ReadinessGates, 1)
			assert.Equal(t, corev1.PodConditionType(agentsv1alpha1.CheckpointPrepareLabel), pod.Spec.ReadinessGates[0].ConditionType)
			require.NotNil(t, pod.Spec.AutomountServiceAccountToken)
			assert.False(t, *pod.Spec.AutomountServiceAccountToken)
			selector := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			require.Len(t, selector.NodeSelectorTerms, max(terms, 1))
			for _, term := range selector.NodeSelectorTerms {
				assert.Contains(t, term.MatchExpressions, corev1.NodeSelectorRequirement{Key: "agents.kruise.io/checkpoint", Operator: corev1.NodeSelectorOpIn, Values: []string{"true"}})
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

	legacyInit := []string{"agent-runtime=runtime:legacy", "csi-sidecar=csi:legacy", "csi-agent-sidecar=csi-agent:legacy"}
	aioInit := []string{"agent-runtime=runtimed:aio"}

	tests := []struct {
		name          string
		gate          bool
		omitAIO       bool
		resumeProfile string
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

			pod, err := GeneratePodFromSandbox(context.Background(), PodGenerateArgs{
				Client:                  cli,
				Box:                     sandbox,
				NewStatus:               &agentsv1alpha1.SandboxStatus{UpdateRevision: "rev-aio"},
				RuntimeInjectionProfile: tt.resumeProfile,
			})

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
