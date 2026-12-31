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

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	"k8s.io/apimachinery/pkg/util/validation/field"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalhook"
	"github.com/openkruise/agents/pkg/revision"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
)

func TestUpgradeControlDeferredStartupPending(t *testing.T) {
	for _, stage := range []string{agentsv1alpha1.SandboxUpgradingReasonResuming, agentsv1alpha1.SandboxUpgradingReasonUpgradePod} {
		t.Run(stage, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			box := newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{
				PreUpgrade:  &agentsv1alpha1.UpgradeAction{Exec: &corev1.ExecAction{Command: []string{"pre"}}},
				PostUpgrade: &agentsv1alpha1.UpgradeAction{Exec: &corev1.ExecAction{Command: []string{"post"}}},
			}, nil)
			box.UID = "sandbox-uid"
			box.Spec.StartupMode = agentsv1alpha1.StartupModeDeferred
			box.Labels = map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True}
			box.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] = `{"skipInit":true}`
			server := httptest.NewServer(http.NotFoundHandler())
			defer server.Close()
			box.Annotations[agentsv1alpha1.AnnotationRuntimeURL] = server.URL
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: "current-pod",
				Labels: map[string]string{agentsv1alpha1.PodLabelTemplateHash: "new-rev"}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2",
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box, pod).Build()
			recorder := record.NewFakeRecorder(20)
			calls := 0
			control := NewUpgradeControl(fc, nil, nil, recorder,
				func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.UpgradeAction) (int32, string, string, error) {
					calls++
					return 0, "", "", nil
				}, &defaultSandboxInitializer{client: fc, apiReader: fc, recorder: recorder}, defaultCommonSyncStatusFromPod,
				func(context.Context, EnsureFuncArgs) error { return nil }, nil)
			status := &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxUpgrading, UpdateRevision: "new-rev",
				PodInfo: agentsv1alpha1.PodInfo{PodUID: "old-pod", PodIP: "10.0.0.1"},
				Conditions: []metav1.Condition{
					{Type: string(agentsv1alpha1.SandboxConditionUpgrading), Status: metav1.ConditionFalse, Reason: stage},
					{Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue},
					{Type: string(agentsv1alpha1.SandboxConditionResumed), Status: metav1.ConditionTrue},
				}}
			args := EnsureFuncArgs{Pod: pod, Box: box, NewStatus: status}
			require.NoError(t, control.EnsureSandboxUpgraded(t.Context(), args))
			assert.Zero(t, calls)
			assert.Equal(t, stage, hookCondition(t, status, agentsv1alpha1.SandboxConditionUpgrading).Reason)
			assert.Equal(t, "StartupDeliveryPending", hookCondition(t, status, agentsv1alpha1.RuntimeInitialized).Reason)
			assert.Equal(t, metav1.ConditionFalse, hookCondition(t, status, agentsv1alpha1.RuntimeInitialized).Status)
			assert.Equal(t, "StartupDeliveryPending", hookCondition(t, status, agentsv1alpha1.SandboxConditionReady).Reason)
			assert.Equal(t, metav1.ConditionFalse, hookCondition(t, status, agentsv1alpha1.SandboxConditionReady).Status)
			assert.Equal(t, pod.UID, status.PodInfo.PodUID)
			assert.Equal(t, pod.Status.PodIP, status.PodInfo.PodIP)
			box.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] = `{"skipInit":true,"startupDelivered":true,"startupPodUID":"current-pod"}`
			require.NoError(t, control.EnsureSandboxUpgraded(t.Context(), args))
			assert.Equal(t, metav1.ConditionTrue, hookCondition(t, status, agentsv1alpha1.RuntimeInitialized).Status)
			if stage == agentsv1alpha1.SandboxUpgradingReasonResuming {
				assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonResumeSucceed, hookCondition(t, status, agentsv1alpha1.SandboxConditionUpgrading).Reason)
				assert.Nil(t, sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionPaused)))
				assert.Zero(t, calls)
			} else {
				assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonSucceeded, hookCondition(t, status, agentsv1alpha1.SandboxConditionUpgrading).Reason)
				assert.Equal(t, metav1.ConditionTrue, hookCondition(t, status, agentsv1alpha1.SandboxConditionReady).Status)
				assert.Equal(t, 1, calls)
			}
		})
	}
}

// SandboxUpgradePolicyInplaceUpdate is a test-only constant for InplaceUpdate upgrade policy type.
const SandboxUpgradePolicyInplaceUpdate agentsv1alpha1.SandboxUpgradePolicyType = "InplaceUpdate"

// mockLifecycleHookFunc creates a mock LifecycleHookFunc for testing.
func mockLifecycleHookFunc(exitCode int32, stdout, stderr string, err error) LifecycleHookFunc {
	return func(ctx context.Context, box *agentsv1alpha1.Sandbox, action *agentsv1alpha1.UpgradeAction) (int32, string, string, error) {
		return exitCode, stdout, stderr, err
	}
}

func newUpgradeTestSandbox(lifecycle *agentsv1alpha1.SandboxLifecycle, upgradePolicy *agentsv1alpha1.SandboxUpgradePolicy) *agentsv1alpha1.Sandbox {
	// Default to Recreate policy if nil for backward compatibility in tests
	if upgradePolicy == nil {
		upgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{
			Type: agentsv1alpha1.SandboxUpgradePolicyRecreate,
		}
	}
	return &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			UID:       types.UID("sandbox-uid-001"),
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationRuntimeURL:         "http://10.0.0.1:49983",
				agentsv1alpha1.AnnotationRuntimeAccessToken: "test-token",
				agentsv1alpha1.SandboxHashImmutablePart:     "old-hash",
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			Lifecycle:     lifecycle,
			UpgradePolicy: upgradePolicy,
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "sandbox", Image: "test:v2"},
						},
					},
				},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase:     agentsv1alpha1.SandboxUpgrading,
			SandboxIp: "10.0.0.1",
		},
	}
}

func newRunningPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			UID:       types.UID("test-pod-uid"),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         agentsv1alpha1.SchemeGroupVersion.String(),
				Kind:               agentsv1alpha1.SandboxControllerKind.Kind,
				Name:               "test-sandbox",
				UID:                types.UID("sandbox-uid-001"),
				Controller:         ptr.To(true),
				BlockOwnerDeletion: ptr.To(true),
			}},
			Labels: map[string]string{
				agentsv1alpha1.PodLabelTemplateHash: "old-revision",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "sandbox", Image: "test:v1"},
			},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			PodIP:             "10.0.0.1",
			ContainerStatuses: []corev1.ContainerStatus{{Name: "sandbox", Image: "test:v1", ImageID: "img-old", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
}

func newTestCommonControl(hookFunc LifecycleHookFunc, objects ...client.Object) *commonControl {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(objects...).Build()
	checkpointCtrl := NewCheckpointControl(fakeClient, record.NewFakeRecorder(100))
	podCtrl := NewPodControl(fakeClient, record.NewFakeRecorder(100), GeneratePodFromSandbox)
	initializer := &defaultSandboxInitializer{recorder: record.NewFakeRecorder(10)}
	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(100),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		rateLimiter:          NewRateLimiter(),
		checkpointControl:    checkpointCtrl,
		podControl:           podCtrl,
		lifecycleHookFunc:    hookFunc,
		initializer:          initializer,
	}
	control.upgradeControl = NewUpgradeControl(fakeClient, checkpointCtrl, podCtrl, record.NewFakeRecorder(100), hookFunc, initializer, defaultCommonSyncStatusFromPod, nil, control.inplaceUpdateControl)
	return control
}

// prepareUpgradeStepTest seeds the Sandbox into the fake client for later patches by EnsureSandboxUpgraded.
func prepareUpgradeStepTest(t *testing.T, c client.Client, args EnsureFuncArgs) {
	t.Helper()
	stored := &agentsv1alpha1.Sandbox{}
	err := c.Get(t.Context(), client.ObjectKeyFromObject(args.Box), stored)
	if apierrors.IsNotFound(err) {
		stored = args.Box.DeepCopy()
		stored.Status = *args.NewStatus.DeepCopy()
		require.NoError(t, c.Create(t.Context(), stored))
	} else {
		require.NoError(t, err)
	}
	args.Box.ResourceVersion = stored.ResourceVersion
	args.Box.Status = *stored.Status.DeepCopy()
}

// TestUpgradePolicyPredicates covers the split of responsibilities between the
// three policy predicates: RequiresUpgradeSandbox decides whether the sandbox
// enters the Upgrading phase at all, RequiresPodReplacementUpgrade whether the
// UpgradePod step replaces the pod, and RequiresInplaceUpgrade whether it
// patches the pod in place.
func TestUpgradePolicyPredicates(t *testing.T) {
	boxWithPolicy := func(policy *agentsv1alpha1.SandboxUpgradePolicy) *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			Spec: agentsv1alpha1.SandboxSpec{UpgradePolicy: policy},
		}
	}
	tests := []struct {
		name               string
		box                *agentsv1alpha1.Sandbox
		wantUpgradeSandbox bool
		wantPodReplacement bool
		wantInplaceUpgrade bool
	}{
		{
			// The SandboxClaim path: no policy means the change is applied in place
			// from the Running phase, without the upgrade lifecycle.
			name:               "nil policy",
			box:                boxWithPolicy(nil),
			wantUpgradeSandbox: false,
			wantPodReplacement: false,
			wantInplaceUpgrade: false,
		},
		{
			name:               "empty type",
			box:                boxWithPolicy(&agentsv1alpha1.SandboxUpgradePolicy{}),
			wantUpgradeSandbox: false,
			wantPodReplacement: false,
			wantInplaceUpgrade: false,
		},
		{
			name:               "Recreate",
			box:                boxWithPolicy(&agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate}),
			wantUpgradeSandbox: true,
			wantPodReplacement: true,
			wantInplaceUpgrade: false,
		},
		{
			name:               "CheckpointRestore",
			box:                boxWithPolicy(&agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyCheckpointRestore}),
			wantUpgradeSandbox: true,
			wantPodReplacement: true,
			wantInplaceUpgrade: false,
		},
		{
			// InplaceUpdate runs the lifecycle but keeps the pod, so it must be in
			// the upgrade phase yet out of the pod-replacement path.
			name:               "InplaceUpdate",
			box:                boxWithPolicy(&agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate}),
			wantUpgradeSandbox: true,
			wantPodReplacement: false,
			wantInplaceUpgrade: true,
		},
		{
			name:               "unknown type",
			box:                boxWithPolicy(&agentsv1alpha1.SandboxUpgradePolicy{Type: "SomethingElse"}),
			wantUpgradeSandbox: false,
			wantPodReplacement: false,
			wantInplaceUpgrade: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantUpgradeSandbox, RequiresUpgradeSandbox(tt.box), "RequiresUpgradeSandbox")
			assert.Equal(t, tt.wantPodReplacement, RequiresPodReplacementUpgrade(tt.box), "RequiresPodReplacementUpgrade")
			assert.Equal(t, tt.wantInplaceUpgrade, RequiresInplaceUpgrade(tt.box), "RequiresInplaceUpgrade")
		})
	}
}

func TestExecuteUpgradeAction(t *testing.T) {
	action := &agentsv1alpha1.UpgradeAction{
		Exec:           &corev1.ExecAction{Command: []string{"/bin/bash", "-c", "echo test"}},
		TimeoutSeconds: 30,
	}
	pod := newRunningPod()
	box := newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{PreUpgrade: action}, nil)

	tests := []struct {
		name           string
		hookFunc       LifecycleHookFunc
		expectSuccess  bool
		expectContains string
	}{
		{
			name:           "error with stderr included in message",
			hookFunc:       mockLifecycleHookFunc(-1, "", "permission denied", fmt.Errorf("connection refused")),
			expectSuccess:  false,
			expectContains: "permission denied",
		},
		{
			name:           "error with stdout when stderr is empty",
			hookFunc:       mockLifecycleHookFunc(-1, "partial output", "", fmt.Errorf("timeout")),
			expectSuccess:  false,
			expectContains: "partial output",
		},
		{
			name:           "non-zero exit code with stderr included",
			hookFunc:       mockLifecycleHookFunc(1, "", "command not found", nil),
			expectSuccess:  false,
			expectContains: "command not found",
		},
		{
			name:           "message truncated when exceeding max length",
			hookFunc:       mockLifecycleHookFunc(-1, "", strings.Repeat("x", 1100), fmt.Errorf("exec failed")),
			expectSuccess:  false,
			expectContains: "...",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl := newTestCommonControl(tt.hookFunc, box.DeepCopy(), pod.DeepCopy())
			result := ctrl.upgradeControl.executeUpgradeAction(context.Background(), pod, box, action)
			assert.Equal(t, tt.expectSuccess, result.Succeeded)
			assert.Contains(t, result.Message, tt.expectContains)
			// Verify truncation: message must not exceed MaxConditionMessageLen + len("...")
			assert.LessOrEqual(t, len(result.Message), utils.MaxConditionMessageLen+3)
		})
	}
}

func TestEnsureSandboxUpgraded(t *testing.T) {
	preUpgradeHook := &agentsv1alpha1.UpgradeAction{
		Exec:           &corev1.ExecAction{Command: []string{"/bin/bash", "-c", "echo backup"}},
		TimeoutSeconds: 30,
	}
	postUpgradeHook := &agentsv1alpha1.UpgradeAction{
		Exec:           &corev1.ExecAction{Command: []string{"/bin/bash", "-c", "echo restore"}},
		TimeoutSeconds: 30,
	}
	now := metav1.Now()
	// Counts the actual hook executions for the "retry after failure" cases.
	retryHookCalls := 0

	tests := []struct {
		name            string
		pod             *corev1.Pod
		box             *agentsv1alpha1.Sandbox
		existingStatus  *agentsv1alpha1.SandboxStatus
		mockHookFunc    LifecycleHookFunc
		expectErr       bool
		expectPhase     agentsv1alpha1.SandboxPhase
		expectReason    string
		expectCondition map[string]metav1.ConditionStatus
		// When hookCalls is non-nil, verify how many times the hook was called, to
		// distinguish retry from stopping replay.
		hookCalls       *int
		expectHookCalls int
		// A non-empty boxStatusRevision overrides box.Status.UpdateRevision after storing it in the fake client,
		// simulating a new UpdateRevision calculated by calculateStatus.
		boxStatusRevision string
		// expectNoUpgrading asserts that the Upgrading condition was removed.
		expectNoUpgrading bool
	}{
		{
			name: "no lifecycle configured skips preUpgrade and proceeds to Phase 2",
			pod:  newRunningPod(),
			box:  newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
			},
			mockHookFunc:    mockLifecycleHookFunc(0, "", "", nil),
			expectErr:       false,
			expectPhase:     agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{},
		},
		{
			name: "preUpgrade hook succeeds",
			pod:  newRunningPod(),
			box: newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{
				PreUpgrade: preUpgradeHook,
			}, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
			},
			mockHookFunc: mockLifecycleHookFunc(0, "ok", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
			},
		},
		{
			name: "preUpgrade hook fails with non-zero exit code",
			pod:  newRunningPod(),
			box: newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{
				PreUpgrade: preUpgradeHook,
			}, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
			},
			mockHookFunc: mockLifecycleHookFunc(1, "", "error occurred", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "preUpgrade hook fails with executor error",
			pod:  newRunningPod(),
			box: newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{
				PreUpgrade: preUpgradeHook,
			}, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
			},
			mockHookFunc: mockLifecycleHookFunc(-1, "", "", fmt.Errorf("connection refused")),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "preUpgrade hook fails when pod is nil",
			pod:  nil,
			box: newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{
				PreUpgrade: preUpgradeHook,
			}, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "preUpgrade failed retries on next reconcile",
			pod:  newRunningPod(),
			box: newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{
				PreUpgrade: preUpgradeHook,
			}, nil),
			// Previous round already failed: this round re-runs the hook, and if it
			// still fails it stays PreUpgradeFailed.
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:      agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionUpgrading), Status: metav1.ConditionFalse, Reason: agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed}},
			},
			mockHookFunc: func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.UpgradeAction) (int32, string, string, error) {
				retryHookCalls++
				return 1, "", "still failing", nil
			},
			expectErr:   false,
			expectPhase: agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
			hookCalls:       &retryHookCalls,
			expectHookCalls: 1,
		},
		{
			name: "Recreate PreUpgradeFailed retries the hook and advances to Checkpointing",
			pod:  newRunningPod(),
			box: newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{
				PreUpgrade: preUpgradeHook,
			}, &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate}),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{{
					Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed,
					Message:            "preUpgrade hook failed",
					LastTransitionTime: now,
				}},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "ok", "", nil),
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonCheckpointing,
		},
		{
			name: "delete pod after preUpgrade succeeded (Phase 2)",
			pod:  newRunningPod(),
			box:  newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "wait for pod deletion when pod is terminating",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.DeletionTimestamp = &metav1.Time{Time: now.Time}
				p.Finalizers = []string{"fake-finalizer"}
				return p
			}(),
			box: newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "create new pod when old pod deleted",
			pod:  nil,
			box:  newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "wait for new pod to be ready before postUpgrade",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Status.Phase = corev1.PodPending
				p.Status.Conditions = nil
				return p
			}(),
			box: newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "upgrade completed cleans up conditions (pod nil)",
			pod:  nil,
			box:  newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionTrue,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						Message:            "upgrade completed",
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionTrue,
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
			},
		},
		{
			name: "postUpgrade failed blocks upgrade",
			pod:  newRunningPod(),
			box: newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{
				PostUpgrade: postUpgradeHook,
			}, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed,
						Message:            "postUpgrade hook failed",
						LastTransitionTime: now,
					},
				},
			},
			// An already-failed PostUpgrade re-runs, and if it still fails it stays
			// PostUpgradeFailed.
			mockHookFunc: mockLifecycleHookFunc(1, "", "still failing", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "Recreate PostUpgradeFailed retries the hook and completes the upgrade",
			pod:  newRunningPod(),
			box: newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{
				PostUpgrade: postUpgradeHook,
			}, &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate}),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{{
					Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed,
					Message:            "postUpgrade hook failed",
					LastTransitionTime: now,
				}},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "ok", "", nil),
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionTrue,
			},
		},
		{
			name: "postUpgrade succeeded with pod present transitions to Running",
			pod:  newRunningPod(),
			box:  newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionTrue,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						Message:            "upgrade completed",
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionTrue,
			},
		},
		{
			name: "upgrade completed cleans up conditions (with pod present for pod info)",
			pod:  nil,
			box:  newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionTrue,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						Message:            "upgrade completed",
						LastTransitionTime: now,
					},
					{
						Type:               string(agentsv1alpha1.SandboxConditionReady),
						Status:             metav1.ConditionFalse,
						Reason:             "Upgrading",
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionTrue,
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
			},
		},
		{
			name: "new pod with matching revision completes upgrade without postUpgrade",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Spec.Containers[0].Image = "test:v2"
				p.Status.ContainerStatuses[0].Image = "test:v2"
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "new-revision"
				return p
			}(),
			box: newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionReady): metav1.ConditionTrue,
			},
		},
		{
			name: "Recreate PreUpgrade selects Checkpointing without running an installer",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "old-revision"
				return p
			}(),
			box: newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
				Type: agentsv1alpha1.SandboxUpgradePolicyRecreate,
			}),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
			},
			mockHookFunc:    mockLifecycleHookFunc(0, "", "", nil),
			expectErr:       false,
			expectPhase:     agentsv1alpha1.SandboxUpgrading,
			expectReason:    agentsv1alpha1.SandboxUpgradingReasonCheckpointing,
			expectCondition: map[string]metav1.ConditionStatus{},
		},
		{
			name: "Recreate Checkpointing skips installer and proceeds to UpgradePod",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "old-revision"
				return p
			}(),
			box: newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
				Type: agentsv1alpha1.SandboxUpgradePolicyRecreate,
			}),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{{
					Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxUpgradingReasonCheckpointing,
					LastTransitionTime: now,
				}},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "old pod with mismatching revision should be deleted in phase 2",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "old-revision"
				return p
			}(),
			box: newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "ResumeSucceed with annotation removed and revision unchanged -> abandon to Running",
			pod:  newRunningPod(),
			box: func() *agentsv1alpha1.Sandbox {
				b := newUpgradeTestSandbox(nil, nil)
				b.Status.UpdateRevision = "same-revision"
				return b
			}(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "same-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionReady): metav1.ConditionFalse,
			},
			expectNoUpgrading: true,
		},
		{
			// The annotation was removed but the template was patched (UpdateRevision changed); keep waiting for PreUpgrade instead of abandoning.
			name: "ResumeSucceed with annotation removed but revision changed keeps waiting",
			pod:  newRunningPod(),
			box:  newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
						LastTransitionTime: now,
					},
				},
			},
			boxStatusRevision: "old-revision",
			mockHookFunc:      mockLifecycleHookFunc(0, "", "", nil),
			expectErr:         false,
			expectPhase:       agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
			},
		},
		{
			name: "ResumeSucceed with annotation present stays Upgrading",
			pod:  newRunningPod(),
			box: func() *agentsv1alpha1.Sandbox {
				b := newUpgradeTestSandbox(nil, nil)
				b.Status.UpdateRevision = "same-revision"
				b.Annotations[agentsv1alpha1.AnnotationUpgradeResumeTrigger] = agentsv1alpha1.True
				return b
			}(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "same-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Build objects for fake client
			var objects []client.Object
			if tt.pod != nil {
				objects = append(objects, tt.pod.DeepCopy())
			}

			control := newTestCommonControl(tt.mockHookFunc, objects...)

			// Prepare newStatus from existingStatus
			newStatus := tt.existingStatus.DeepCopy()

			args := EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       tt.box,
				NewStatus: newStatus,
			}

			prepareUpgradeStepTest(t, control.Client, args)
			if tt.boxStatusRevision != "" {
				tt.box.Status.UpdateRevision = tt.boxStatusRevision
			}
			err := control.EnsureSandboxUpgraded(context.TODO(), args)

			// Check error
			if (err != nil) != tt.expectErr {
				t.Errorf("EnsureSandboxUpgraded() error = %v, wantErr %v", err, tt.expectErr)
				return
			}
			if tt.expectNoUpgrading {
				assert.Nil(t, sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading)), "Upgrading condition should be removed")
			}

			// Check phase
			if tt.expectPhase != "" && newStatus.Phase != tt.expectPhase {
				t.Errorf("Expected phase %q, got %q", tt.expectPhase, newStatus.Phase)
			}

			// Check conditions
			for condType, expectedStatus := range tt.expectCondition {
				cond := sandboxobservation.Condition(newStatus, condType)
				if cond == nil {
					t.Errorf("Expected condition %q to exist, but it was not found", condType)
					continue
				}
				if cond.Status != expectedStatus {
					t.Errorf("Expected condition %q status to be %q, got %q (reason: %s, message: %s)",
						condType, expectedStatus, cond.Status, cond.Reason, cond.Message)
				}
			}

			if tt.expectReason != "" {
				cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				require.NotNil(t, cond)
				assert.Equal(t, tt.expectReason, cond.Reason)
			}

			// For upgrade in-progress tests (pod nil with UpgradePod reason), verify Upgrading condition is preserved
			if tt.name == "upgrade completed cleans up conditions (pod nil)" ||
				tt.name == "upgrade completed cleans up conditions (with pod present for pod info)" {
				upgradingCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				if upgradingCond == nil {
					t.Errorf("Expected Upgrading condition to exist during in-progress upgrade, but it was removed")
				}
			}

			if tt.hookCalls != nil {
				require.Equal(t, tt.expectHookCalls, *tt.hookCalls, "actual hook call count does not match expectation")
			}
		})
	}

	for _, strategy := range []agentsv1alpha1.SandboxUpgradePolicyType{
		agentsv1alpha1.SandboxUpgradePolicyRecreate,
		agentsv1alpha1.SandboxUpgradePolicyCheckpointRestore,
		agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate,
	} {
		for _, hook := range []struct {
			name   string
			reason string
			pre    bool
		}{
			{name: "PreUpgrade", reason: agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed, pre: true},
			{name: "PostUpgrade", reason: agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed},
		} {
			t.Run(fmt.Sprintf("%s/%s retries and completes", strategy, hook.name), func(t *testing.T) {
				pod := newRunningPod()
				pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = "target"
				// Do not add a shared PodReady gate once PostUpgrade has started.
				if !hook.pre {
					pod.Status.Conditions[0].Status = corev1.ConditionFalse
				}
				box := newUpgradeTestSandbox(&agentsv1alpha1.SandboxLifecycle{}, &agentsv1alpha1.SandboxUpgradePolicy{Type: strategy})
				box.UID = "hook-retry-box"
				box.Generation = 2
				box.Spec.Template.Spec = *pod.Spec.DeepCopy()
				_, immutableHash := revision.HashPodTemplate(box.Spec.Template)
				box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = immutableHash
				if hook.pre {
					box.Spec.Lifecycle.PreUpgrade = preUpgradeHook
				} else {
					box.Spec.Lifecycle.PostUpgrade = postUpgradeHook
				}
				status := &agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxUpgrading, UpdateRevision: "target",
					Conditions: []metav1.Condition{{
						Type: string(agentsv1alpha1.SandboxConditionUpgrading), Status: metav1.ConditionFalse,
						Reason: hook.reason, ObservedGeneration: 1,
					}},
				}
				cp := newUpgradeCheckpoint("hook-checkpoint", box, agentsv1alpha1.CheckpointSucceeded)
				control := newTestCommonControlWithCheckpointIndex(nil, pod.DeepCopy(), cp)
				control.upgradeControl.initializer = &mockSandboxInitializer{}
				control.upgradeControl.inplaceUpdateControl = control.inplaceUpdateControl
				calls := 0
				control.upgradeControl.lifecycleHookFunc = func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.UpgradeAction) (int32, string, string, error) {
					calls++
					// Do not clean up the Checkpoint before the hook succeeds.
					require.NoError(t, control.Get(t.Context(), client.ObjectKeyFromObject(cp), &agentsv1alpha1.Checkpoint{}))
					if calls <= 2 {
						return 1, "", "still failing", nil
					}
					return 0, "ok", "", nil
				}
				args := EnsureFuncArgs{Pod: pod, Box: box, NewStatus: status}
				prepareUpgradeStepTest(t, control.Client, args)
				events := control.upgradeControl.recorder.(*record.FakeRecorder).Events
				for attempt := 1; attempt <= 6; attempt++ {
					box.Status = *status.DeepCopy()
					require.NoError(t, control.EnsureSandboxUpgraded(t.Context(), args))
					require.Equal(t, min(attempt, 3), calls)
					cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionUpgrading))
					require.NotNil(t, cond)
					require.EqualValues(t, 1, cond.ObservedGeneration)
					if attempt <= 2 {
						require.Equal(t, hook.reason, cond.Reason)
						require.Equal(t, "hook failed with exit code 1, stderr: still failing, stdout: ", cond.Message)
						require.Equal(t, agentsv1alpha1.SandboxUpgrading, status.Phase)
						require.Equal(t, metav1.ConditionFalse, sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionReady)).Status)
						select {
						case event := <-events:
							require.Equal(t, fmt.Sprintf("Warning %s %s failed: %s", hook.reason, hook.name, cond.Message), event)
						default:
							t.Fatal("each hook failure must emit the existing event")
						}
						require.Empty(t, events)
						continue
					}
					if cond.Reason != agentsv1alpha1.SandboxUpgradingReasonSucceeded {
						// A successful PreUpgrade advances to Checkpointing; the
						// remaining steps complete on later reconciles.
						require.True(t, hook.pre)
						require.Equal(t, agentsv1alpha1.SandboxUpgradingReasonCheckpointing, cond.Reason)
						require.Empty(t, cond.Message)
						require.Equal(t, agentsv1alpha1.SandboxUpgrading, status.Phase)
						continue
					}
					require.Empty(t, cond.Message)
					require.Equal(t, agentsv1alpha1.SandboxRunning, status.Phase)
					require.Equal(t, metav1.ConditionTrue, sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionReady)).Status)
					var recorded []string
					for len(events) > 0 {
						recorded = append(recorded, <-events)
					}
					require.Contains(t, recorded, "Normal UpgradeSucceeded Upgrade completed successfully")
					break
				}
				err := control.Get(t.Context(), client.ObjectKeyFromObject(cp), &agentsv1alpha1.Checkpoint{})
				if strategy == agentsv1alpha1.SandboxUpgradePolicyCheckpointRestore {
					require.True(t, apierrors.IsNotFound(err), "successful completion must clean up the Checkpoint: %v", err)
				} else {
					require.NoError(t, err)
				}
				ScaleExpectation.DeleteExpectations(GetControllerKey(box))
			})
		}
	}
}

func newInplaceSandbox() *agentsv1alpha1.Sandbox {
	box := newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
		Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate,
	})
	// Use the template's immutable hash so the in-place update can proceed.
	_, box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = revision.HashPodTemplate(box.Spec.Template)
	return box
}

func TestEnsureInplaceUpgrade(t *testing.T) {
	tests := []struct {
		name             string
		pod              *corev1.Pod
		box              *agentsv1alpha1.Sandbox
		existingStatus   *agentsv1alpha1.SandboxStatus
		mockHookFunc     LifecycleHookFunc
		expectErr        bool
		expectPhase      agentsv1alpha1.SandboxPhase
		expectCondition  map[string]metav1.ConditionStatus
		expectMessage    string
		expectPodCreated bool
	}{
		{
			name: "inplace upgrade - update done transitions to Running",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				// spec, actual image and target match, and the Pod is Ready, so the
				// lifecycle can complete.
				p.Spec.Containers[0].Image = "test:v2"
				p.Status.ContainerStatuses[0].Image = "test:v2"
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "new-revision"
				return p
			}(),
			box: newInplaceSandbox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionReady): metav1.ConditionTrue,
			},
		},
		{
			name: "inplace upgrade - update in progress stays Upgrading",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				// spec is delivered, but the container has not yet switched to the
				// target image.
				p.Spec.Containers[0].Image = "test:v2"
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "new-revision"
				// Keep the old ImageID to verify the wait for configuration effect does
				// not falsely report success.
				if p.Annotations == nil {
					p.Annotations = map[string]string{}
				}
				p.Annotations[inplaceupdate.PodAnnotationInPlaceUpdateStateKey] =
					`{"revision":"new-revision","updateImages":true,"lastContainerStatuses":{"sandbox":{"imageID":"new-image-id","targetImage":"test:v2"}}}`
				p.Status.ContainerStatuses = []corev1.ContainerStatus{
					{Name: "sandbox", ImageID: "new-image-id"},
				}
				return p
			}(),
			box: newInplaceSandbox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			// Keep the shared Ready=False during upgrade; unapplied configuration must not succeed early.
			expectPhase: agentsv1alpha1.SandboxUpgrading,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "inplace upgrade - pod nil after checkpointing creates pod via Recreate",
			pod:  nil,
			box:  newInplaceSandbox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{{
					Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxUpgradingReasonCheckpointing,
					LastTransitionTime: metav1.Now(),
				}},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			// Checkpointing → UpgradePod → performRecreateUpgrade creates pod → stays Upgrading
			expectPhase:      agentsv1alpha1.SandboxUpgrading,
			expectPodCreated: true,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.RuntimeInitialized):        metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
			},
		},
		{
			name: "inplace upgrade - pod nil after preUpgrade creates pod via Recreate",
			pod:  nil,
			box:  newInplaceSandbox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			// performRecreateUpgrade creates pod when pod=nil → stays Upgrading
			expectPhase:      agentsv1alpha1.SandboxUpgrading,
			expectPodCreated: true,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.RuntimeInitialized):        metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionFalse,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			if tt.pod != nil {
				objects = append(objects, tt.pod.DeepCopy())
			}

			control := newTestCommonControl(tt.mockHookFunc, objects...)
			newStatus := tt.existingStatus.DeepCopy()

			args := EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       tt.box,
				NewStatus: newStatus,
			}

			prepareUpgradeStepTest(t, control.Client, args)
			err := control.EnsureSandboxUpgraded(context.TODO(), args)

			if (err != nil) != tt.expectErr {
				t.Errorf("EnsureSandboxUpgraded() error = %v, wantErr %v", err, tt.expectErr)
				return
			}

			if tt.expectPhase != "" && newStatus.Phase != tt.expectPhase {
				t.Errorf("Expected phase %q, got %q", tt.expectPhase, newStatus.Phase)
			}

			if tt.expectMessage != "" && newStatus.Message != tt.expectMessage {
				t.Errorf("Expected message %q, got %q", tt.expectMessage, newStatus.Message)
			}

			for condType, expectedStatus := range tt.expectCondition {
				cond := sandboxobservation.Condition(newStatus, condType)
				if cond == nil {
					t.Errorf("Expected condition %q to exist, but it was not found", condType)
					continue
				}
				if cond.Status != expectedStatus {
					t.Errorf("Expected condition %q status to be %q, got %q (reason: %s, message: %s)",
						condType, expectedStatus, cond.Status, cond.Reason, cond.Message)
				}
			}
			if tt.expectPodCreated {
				createdPod := &corev1.Pod{}
				require.NoError(t, control.Get(t.Context(), client.ObjectKeyFromObject(tt.box), createdPod))
				require.Equal(t, newStatus.UpdateRevision, createdPod.Labels[agentsv1alpha1.PodLabelTemplateHash])
				require.NotEmpty(t, createdPod.Spec.Containers)
				require.Equal(t, tt.box.Spec.Template.Spec.Containers[0].Image, createdPod.Spec.Containers[0].Image)
			}
		})
	}
}

// newTestUpgradeControlForInplace builds a standalone UpgradeControl backed by
// a fake client and a real InPlaceUpdateControl, so the in-place UpgradePod
// branches are exercised against actual pod labels, annotations and statuses
// rather than a mocked handler.
func newTestUpgradeControlForInplace(objects ...client.Object) *UpgradeControl {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(objects...).Build()
	checkpointCtrl := NewCheckpointControl(fakeClient, record.NewFakeRecorder(100))
	podCtrl := NewPodControl(fakeClient, record.NewFakeRecorder(100), GeneratePodFromSandbox)
	initializer := &defaultSandboxInitializer{recorder: record.NewFakeRecorder(10)}
	return NewUpgradeControl(
		fakeClient, checkpointCtrl, podCtrl, record.NewFakeRecorder(100),
		mockLifecycleHookFunc(0, "", "", nil),
		initializer, defaultCommonSyncStatusFromPod, nil,
		inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
	)
}

// TestExecuteUpgradePodStep_Branches covers the UpgradePod branches of
// executeUpgradePodStep for both the InplaceUpdate path (patching in place) and
// the Recreate path (pod replacement). The in-place branches are driven by real
// pod labels, annotations and container statuses, mirroring how the controller
// observes progress in a live cluster.
func TestExecuteUpgradePodStep_Branches(t *testing.T) {
	// box with a correct immutable-hash annotation so performInplaceUpgrade
	// proceeds past the hash guard.
	newInplaceBox := func() *agentsv1alpha1.Sandbox {
		box := newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
			Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate,
		})
		_, h := revision.HashPodTemplate(box.Spec.Template)
		box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = h
		return box
	}
	// box whose immutable-hash annotation does not match the computed hash, so
	// performInplaceUpgrade rejects the patch before touching the pod.
	newMismatchedBox := func() *agentsv1alpha1.Sandbox {
		box := newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
			Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate,
		})
		box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = "definitely-wrong-hash"
		return box
	}
	// pod that already carries the target revision label, optionally with an
	// in-place state annotation and container statuses.
	newTargetRevisionPod := func(stateJSON string, statuses ...corev1.ContainerStatus) *corev1.Pod {
		p := newRunningPod()
		p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "new-revision"
		p.Spec.Containers[0].Image = "test:v2"
		if stateJSON != "" {
			p.Annotations = map[string]string{inplaceupdate.PodAnnotationInPlaceUpdateStateKey: stateJSON}
		}
		p.Status.ContainerStatuses = statuses
		return p
	}
	upgradingPodStatus := func() *agentsv1alpha1.SandboxStatus {
		return &agentsv1alpha1.SandboxStatus{
			Phase:          agentsv1alpha1.SandboxUpgrading,
			UpdateRevision: "new-revision",
			Conditions: []metav1.Condition{
				{
					Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
					LastTransitionTime: metav1.Now(),
				},
			},
		}
	}
	condReason := func(s *agentsv1alpha1.SandboxStatus) string {
		c := sandboxobservation.Condition(s, string(agentsv1alpha1.SandboxConditionUpgrading))
		if c == nil {
			return ""
		}
		return c.Reason
	}

	tests := []struct {
		name            string
		box             *agentsv1alpha1.Sandbox
		pod             *corev1.Pod
		expectErr       bool
		expectReason    string
		expectPhase     agentsv1alpha1.SandboxPhase
		expectMsgPart   string
		initStatus      metav1.ConditionStatus
		initReason      string
		initErr         error
		initCalls       int
		denyPodGet      bool
		readyAfterPatch corev1.ConditionStatus
		patchErrors     []error
		expectMessage   string
		// startReason overrides the initial Upgrading reason (default UpgradePod) to test re-entry from UpgradePodFailed.
		startReason string
		// createErr is returned by Pod Create; podAbsent means the Pod is absent from the fake client.
		createErr error
		podAbsent bool
		// expectEvent requires an event with this prefix in the current round (only for cases without patchErrors).
		expectEvent string
		// expectInitPending asserts that RuntimeInitialized was reset to False/Pending.
		expectInitPending bool
		// A non-zero expectObservedGen asserts the failure condition's ObservedGeneration.
		expectObservedGen int64
	}{
		{
			name: "inplace conflict preserves retry error and stable message",
			box:  newInplaceBox(), pod: newRunningPod(), initStatus: metav1.ConditionFalse,
			patchErrors: []error{
				apierrors.NewConflict(corev1.Resource("pods"), "test-sandbox", fmt.Errorf("resourceVersion=101")),
				apierrors.NewConflict(corev1.Resource("pods"), "test-sandbox", fmt.Errorf("resourceVersion=202")),
			},
			expectErr: true, expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
			expectMessage: "cannot deliver in-place update: Conflict (HTTP 409)",
		},
		{
			name: "inplace timeout preserves retry error and stable message",
			box:  newInplaceBox(), pod: newRunningPod(), initStatus: metav1.ConditionFalse,
			patchErrors: []error{
				fmt.Errorf("patch attempt 1: %w", context.DeadlineExceeded),
				fmt.Errorf("patch attempt 2: %w", context.DeadlineExceeded),
			},
			expectErr: true, expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
			expectMessage: "cannot deliver in-place update: timeout",
		},
		{
			name: "inplace forbidden write reports new failures with original details",
			box:  newInplaceBox(), pod: newRunningPod(), initStatus: metav1.ConditionFalse,
			patchErrors: []error{
				apierrors.NewForbidden(corev1.Resource("pods"), "test-sandbox", fmt.Errorf("PodSpec diff at resourceVersion=101")),
				apierrors.NewForbidden(corev1.Resource("pods"), "test-sandbox", fmt.Errorf("PodSpec diff at resourceVersion=101")),
				apierrors.NewForbidden(corev1.Resource("pods"), "test-sandbox", fmt.Errorf("PodSpec diff at resourceVersion=202")),
			},
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
		},
		{
			name: "inplace invalid write reports each failure with original details",
			box:  newInplaceBox(), pod: newRunningPod(), initStatus: metav1.ConditionFalse,
			patchErrors: []error{
				&apierrors.StatusError{ErrStatus: metav1.Status{
					Reason: metav1.StatusReasonInvalid, Code: 422, Message: "PodSpec diff at resourceVersion=101",
					Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{
						{Field: "spec.containers[0].resources"}, {Field: "spec.containers[0].image"},
					}},
				}},
				&apierrors.StatusError{ErrStatus: metav1.Status{
					Reason: metav1.StatusReasonInvalid, Code: 422, Message: "PodSpec diff at resourceVersion=202",
					Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{
						{Field: "spec.containers[0].image"}, {Field: "spec.containers[0].resources"}, {Field: "spec.containers[0].image"},
					}},
				}},
			},
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
		},
		{
			name: "inplace metadata written pod loses readiness and blocks initialization and post hook",
			box:  newInplaceBox(), pod: newTargetRevisionPod(""),
			readyAfterPatch: corev1.ConditionFalse, initStatus: metav1.ConditionFalse,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod, expectMsgPart: "CrashLoopBackOff",
		},
		{
			name: "inplace metadata written pod becomes ready and supplies fresh status to initialization and post hook",
			box:  newInplaceBox(), pod: newTargetRevisionPod(""),
			readyAfterPatch: corev1.ConditionTrue, initStatus: metav1.ConditionFalse, initCalls: 1,
			expectPhase: agentsv1alpha1.SandboxRunning, expectReason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
		},
		{
			// Hash-immutable-part mismatch fails the UpgradePod step terminally
			// before any patch is delivered.
			name: "inplace hash mismatch fails terminally",
			box: func() *agentsv1alpha1.Sandbox {
				box := newMismatchedBox()
				box.Generation = 3
				return box
			}(),
			pod:               newRunningPod(),
			expectErr:         false,
			expectPhase:       agentsv1alpha1.SandboxUpgrading,
			expectReason:      agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			expectMessage:     "in-place update only supports changing container images, resources and template metadata",
			expectEvent:       "Warning " + agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			expectObservedGen: 3,
		},
		{
			// A pod without the template-hash label cannot be tracked through an
			// in-place update; the step fails instead of silently succeeding.
			name: "inplace pod without template-hash label fails terminally",
			box:  newInplaceBox(),
			pod: func() *corev1.Pod {
				p := newRunningPod()
				delete(p.Labels, agentsv1alpha1.PodLabelTemplateHash)
				return p
			}(),
			expectErr:     false,
			expectReason:  agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			expectMsgPart: "template-hash label",
		},
		{
			// First reconcile: the patch is delivered to the pod and the sandbox
			// stays in Upgrading until the kubelet applies it.
			name:         "inplace patch delivery stays Upgrading",
			box:          newInplaceBox(),
			pod:          newRunningPod(), // label old-revision != target
			expectErr:    false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			// The patch was delivered (pod label == target revision) but the image
			// has not been re-pulled yet: still in progress.
			name: "inplace waiting for image completion stays Upgrading",
			box:  newInplaceBox(),
			pod: newTargetRevisionPod(
				`{"revision":"new-revision","updateTimestamp":"2026-01-01T00:00:00Z","updateImages":true,"lastContainerStatuses":{"sandbox":{"imageID":"img-old"}}}`,
				corev1.ContainerStatus{Name: "sandbox", ImageID: "img-old"},
			),
			expectErr:    false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			// The in-place step reports corrupt state as a failure; the current SUO strategy type cannot be switched.
			name:          "inplace corrupted state fails terminally",
			box:           newInplaceBox(),
			pod:           newTargetRevisionPod(`{corrupted`),
			expectErr:     false,
			expectReason:  agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			expectMsgPart: "cannot determine in-place update progress",
		},
		{
			// The image was re-pulled (ImageID changed): the update is complete and
			// the state machine advances through PostUpgrade to Running.
			name: "inplace completed without initialization condition initializes and transitions to Running",
			box:  newInplaceBox(),
			pod: newTargetRevisionPod(
				`{"revision":"new-revision","updateTimestamp":"2026-01-01T00:00:00Z","updateImages":true,"lastContainerStatuses":{"sandbox":{"imageID":"img-old"}}}`,
				corev1.ContainerStatus{Name: "sandbox", ImageID: "img-new"},
			),
			initCalls:    1,
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
			expectEvent:  "Normal UpgradePodInplaceUpdate Pod updated in place successfully",
		},
		{
			name: "inplace applied but not ready waits before initialization and post hook",
			box:  newInplaceBox(),
			pod: func() *corev1.Pod {
				p := newTargetRevisionPod("")
				p.Status.Conditions[0].Status = corev1.ConditionFalse
				return p
			}(),
			initStatus:   metav1.ConditionFalse,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "inplace resumed pod initializes before post hook",
			box:  newInplaceBox(), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionFalse, initCalls: 1,
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
		},
		{
			name: "inplace initialized pod still initializes before post hook",
			box:  newInplaceBox(), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionTrue, initCalls: 1,
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
		},
		{
			name: "inplace initialization error is propagated",
			box:  newInplaceBox(), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionFalse, initCalls: 1,
			initErr: fmt.Errorf("runtime init failed"), expectErr: true,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "inplace external webhook rejection stops retrying",
			box:  newInplaceBox(), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionFalse, initCalls: 1,
			initErr: fmt.Errorf("%w: declined", externalhook.ErrRejected), expectErr: false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "recreate external webhook rejection stops retrying",
			box:  newUpgradeTestSandbox(nil, nil), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionFalse, initCalls: 1,
			initErr: fmt.Errorf("%w: declined", externalhook.ErrRejected), expectErr: false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "inplace terminal ExternalWebhookRejected skips initialization",
			box:  newInplaceBox(), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionFalse,
			initReason: agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected,
			initCalls:  0, expectErr: false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "recreate terminal ExternalWebhookRejected skips initialization",
			box:  newUpgradeTestSandbox(nil, nil), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionFalse,
			initReason: agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected,
			initCalls:  0, expectErr: false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "inplace external webhook invalid metadata stops retrying",
			box:  newInplaceBox(), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionFalse, initCalls: 1,
			initErr: fmt.Errorf("%w: too many parameters", externalhook.ErrInvalidMetadata), expectErr: false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "recreate external webhook invalid metadata stops retrying",
			box:  newUpgradeTestSandbox(nil, nil), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionFalse, initCalls: 1,
			initErr: fmt.Errorf("%w: too many parameters", externalhook.ErrInvalidMetadata), expectErr: false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "inplace terminal ExternalWebhookInvalidMetadata skips initialization",
			box:  newInplaceBox(), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionFalse,
			initReason: agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata,
			initCalls:  0, expectErr: false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "recreate terminal ExternalWebhookInvalidMetadata skips initialization",
			box:  newUpgradeTestSandbox(nil, nil), pod: newTargetRevisionPod(""),
			initStatus: metav1.ConditionFalse,
			initReason: agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookInvalidMetadata,
			initCalls:  0, expectErr: false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "recreate completion uses observed pod without re-reading it",
			box:  newUpgradeTestSandbox(nil, nil), pod: newTargetRevisionPod(""),
			denyPodGet: true, initCalls: 1,
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
			expectEvent:  "Normal UpgradePodReplaced Pod replaced successfully",
		},
		{
			// An infeasible resize reported by the kubelet is terminal for this
			// round: the UpgradePod step fails with the kubelet's message.
			name: "inplace infeasible resize fails terminally",
			box:  newInplaceBox(),
			pod: func() *corev1.Pod {
				p := newTargetRevisionPod(
					`{"revision":"new-revision","updateTimestamp":"2026-01-01T00:00:00Z","updateResources":true,"lastContainerStatuses":{}}`,
				)
				p.Generation = 2
				p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{
					ObservedGeneration: 2,
					Type:               corev1.PodResizePending,
					Status:             corev1.ConditionTrue,
					Reason:             corev1.PodReasonInfeasible,
					Message:            "insufficient cpu",
				})
				return p
			}(),
			expectErr:     false,
			expectReason:  agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			expectMsgPart: "pod resize is infeasible: insufficient cpu",
		},
		{
			// A resize that would change the pod's QoS class is rejected before
			// the patch is delivered.
			name: "inplace QoS change rejected fails terminally",
			box: func() *agentsv1alpha1.Sandbox {
				box := newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
					Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate,
				})
				// Template adds resources to a pod that has none: BestEffort -> Burstable.
				box.Spec.Template.Spec.Containers[0].Resources = corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
				}
				_, h := revision.HashPodTemplate(box.Spec.Template)
				box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = h
				return box
			}(),
			pod:           newRunningPod(),
			expectErr:     false,
			expectReason:  agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			expectMsgPart: "QoS class",
		},
		{
			// Recreate path: a pod that is still being deleted keeps the sandbox
			// in Upgrading (done=false).
			name: "recreate pod deleting stays Upgrading",
			box: newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
				Type: agentsv1alpha1.SandboxUpgradePolicyRecreate,
			}),
			pod: func() *corev1.Pod {
				p := newRunningPod()
				ts := metav1.Now()
				p.DeletionTimestamp = &ts
				// A finalizer keeps the fake client happy: it refuses objects with a
				// deletionTimestamp but no finalizers.
				p.Finalizers = []string{"test-finalizer"}
				return p
			}(),
			expectErr:    false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			// The old Pod was deleted: create a Pod at the target revision and reset RuntimeInitialized to Pending,
			// without retaining the old Pod's successful initialization status.
			name: "recreate pod missing creates target pod and resets initialization",
			box:  newUpgradeTestSandbox(nil, nil), pod: nil,
			initStatus:        metav1.ConditionTrue,
			expectReason:      agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
			expectInitPending: true,
		},
		{
			// Return the original create error for controller retries without writing Pending.
			name: "recreate pod create error is propagated without resetting initialization",
			box:  newUpgradeTestSandbox(nil, nil), pod: nil,
			initStatus:   metav1.ConditionTrue,
			createErr:    apierrors.NewForbidden(corev1.Resource("pods"), "test-sandbox", fmt.Errorf("exceeded quota")),
			expectErr:    true,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			// Treat NotFound from Delete as success when another component deleted the old Pod; recreate it in the next round.
			name: "recreate delete NotFound is treated as deleted",
			box:  newUpgradeTestSandbox(nil, nil), pod: newRunningPod(),
			podAbsent:    true,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			// The previous startup failure recorded UpgradePodFailed; the same step can complete after Pod readiness recovers.
			name: "recreate retries from UpgradePodFailed and completes when pod is ready",
			box:  newUpgradeTestSandbox(nil, nil), pod: newTargetRevisionPod(""),
			startReason:  agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			initCalls:    1,
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
			expectEvent:  "Normal UpgradePodReplaced Pod replaced successfully",
		},
		{
			// After a previous terminal in-place failure, the same step can complete once a new target is applied.
			name: "inplace retries from UpgradePodFailed and completes when target is applied",
			box:  newInplaceBox(), pod: newTargetRevisionPod(""),
			startReason:  agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			initCalls:    1,
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
			expectEvent:  "Normal UpgradePodInplaceUpdate Pod updated in place successfully",
		},
		{
			// A ready new Pod with failed initialization returns an error for retries without a replacement success event or PostUpgrade.
			name: "recreate initialization error is propagated",
			box:  newUpgradeTestSandbox(nil, nil), pod: newTargetRevisionPod(""),
			initCalls: 1, initErr: fmt.Errorf("runtime init failed"), expectErr: true,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.readyAfterPatch != "" {
				tt.pod.UID = "preserved-pod"
				tt.pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = "old-revision"
				tt.pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "sandbox", Image: "test:v2", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
				if tt.readyAfterPatch == corev1.ConditionTrue {
					tt.pod.Status.Conditions[0].Status = corev1.ConditionFalse
				}
			}
			var objects []client.Object
			if tt.pod != nil && !tt.podAbsent {
				objects = append(objects, tt.pod.DeepCopy())
			}
			ctrl := newTestUpgradeControlForInplace(objects...)
			t.Cleanup(func() { ScaleExpectation.DeleteExpectations(GetControllerKey(tt.box)) })
			recorder := record.NewFakeRecorder(100)
			ctrl.recorder = recorder
			if tt.createErr != nil {
				ctrl.podControl = NewPodControl(interceptor.NewClient(ctrl.Client.(client.WithWatch), interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*corev1.Pod); ok {
							return tt.createErr
						}
						return c.Create(ctx, obj, opts...)
					},
				}), record.NewFakeRecorder(10), GeneratePodFromSandbox)
			}
			patchAttempts := 0
			if len(tt.patchErrors) > 0 {
				ctrl.inplaceUpdateControl = inplaceupdate.NewInPlaceUpdateControl(interceptor.NewClient(ctrl.Client.(client.WithWatch), interceptor.Funcs{
					Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
						require.Less(t, patchAttempts, len(tt.patchErrors))
						err := tt.patchErrors[patchAttempts]
						patchAttempts++
						return err
					},
				}), inplaceupdate.DefaultGeneratePatchBodyFunc)
			}
			if tt.readyAfterPatch != "" {
				ctrl.inplaceUpdateControl = inplaceupdate.NewInPlaceUpdateControl(interceptor.NewClient(ctrl.Client.(client.WithWatch), interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						latest := &corev1.Pod{}
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), latest))
						latest.Status.Conditions[0].Status = tt.readyAfterPatch
						latest.Status.PodIP = "10.0.0.2"
						if tt.readyAfterPatch == corev1.ConditionFalse {
							latest.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff", Message: "newly unready"}}
						}
						require.NoError(t, c.Status().Update(ctx, latest))
						return c.Patch(ctx, obj, patch, opts...)
					},
				}), inplaceupdate.DefaultGeneratePatchBodyFunc)
			}
			initializer := &mockSandboxInitializer{err: tt.initErr}
			ctrl.initializer = initializer
			postCalls := 0
			tt.box.Spec.Lifecycle = &agentsv1alpha1.SandboxLifecycle{PostUpgrade: &agentsv1alpha1.UpgradeAction{
				Exec: &corev1.ExecAction{Command: []string{"post"}},
			}}
			ctrl.lifecycleHookFunc = func(_ context.Context, box *agentsv1alpha1.Sandbox, _ *agentsv1alpha1.UpgradeAction) (int32, string, string, error) {
				postCalls++
				require.Equal(t, tt.initCalls, initializer.called, "initialization must precede PostUpgrade")
				if tt.readyAfterPatch != "" {
					require.Equal(t, "10.0.0.2", box.Status.SandboxIp, "PostUpgrade must use the written Pod IP")
					require.Equal(t, types.UID("preserved-pod"), box.Status.PodInfo.PodUID)
					require.NotNil(t, initializer.initializedStatus)
					require.Equal(t, "10.0.0.2", initializer.initializedStatus.PodInfo.PodIP, "synchronize the written Pod status before initialization")
					require.Equal(t, types.UID("preserved-pod"), initializer.initializedStatus.PodInfo.PodUID)
				}
				return 0, "", "", nil
			}
			if tt.denyPodGet {
				// The completion path must use the Pod observed in this round without reading it again.
				ctrl.Client = interceptor.NewClient(ctrl.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Pod); ok {
						return apierrors.NewForbidden(corev1.Resource("pods"), key.Name, fmt.Errorf("read denied"))
					}
					return c.Get(ctx, key, obj, opts...)
				}})
			}
			newStatus := upgradingPodStatus()
			if tt.startReason != "" {
				newStatus.Conditions[0].Reason = tt.startReason
				newStatus.Conditions[0].Message = "previous UpgradePod failure"
			}
			if tt.initStatus != "" {
				reason := agentsv1alpha1.SandboxConditionRuntimeInitReasonPending
				if tt.initReason != "" {
					reason = tt.initReason
				}
				utils.SetSandboxCondition(newStatus, metav1.Condition{Type: string(agentsv1alpha1.RuntimeInitialized), Status: tt.initStatus, Reason: reason})
			}
			args := EnsureFuncArgs{Pod: tt.pod, Box: tt.box, NewStatus: newStatus}
			prepareUpgradeStepTest(t, ctrl.Client, args)
			expectedMessage := tt.expectMessage
			if len(tt.patchErrors) > 0 && !tt.expectErr {
				expectedMessage = utils.TruncateConditionMessage("cannot deliver in-place update: " + tt.patchErrors[0].Error())
			}
			err := ctrl.EnsureSandboxUpgraded(context.TODO(), args)
			if (err != nil) != tt.expectErr {
				t.Fatalf("EnsureSandboxUpgraded() error = %v, wantErr %v", err, tt.expectErr)
			}
			if tt.initErr != nil && tt.expectErr {
				require.ErrorIs(t, err, tt.initErr)
			}
			if len(tt.patchErrors) > 0 && tt.expectErr {
				require.ErrorIs(t, err, tt.patchErrors[0], "the retry error must preserve the original write error chain")
			}
			if tt.createErr != nil {
				require.ErrorIs(t, err, tt.createErr)
				initCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
				require.NotNil(t, initCond)
				require.Equal(t, tt.initStatus, initCond.Status, "create failures must not reset initialization status")
			}
			if tt.expectInitPending {
				initCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
				require.NotNil(t, initCond)
				require.Equal(t, metav1.ConditionFalse, initCond.Status)
				require.Equal(t, agentsv1alpha1.SandboxConditionRuntimeInitReasonPending, initCond.Reason)
				created := &corev1.Pod{}
				require.NoError(t, ctrl.Get(t.Context(), client.ObjectKeyFromObject(tt.box), created))
				require.Equal(t, "new-revision", created.Labels[agentsv1alpha1.PodLabelTemplateHash])
			}
			require.Equal(t, tt.initCalls, initializer.called)
			if tt.readyAfterPatch != "" {
				stored := &corev1.Pod{}
				require.NoError(t, ctrl.Get(t.Context(), client.ObjectKeyFromObject(tt.pod), stored))
				require.Equal(t, stored, tt.pod, "the Ready gate and PostUpgrade must use the final written Pod")
				require.Equal(t, tt.readyAfterPatch, utils.GetPodCondition(&tt.pod.Status, corev1.PodReady).Status)
				require.Equal(t, "new-revision", tt.pod.Labels[agentsv1alpha1.PodLabelTemplateHash])
				if tt.readyAfterPatch == corev1.ConditionFalse {
					require.Nil(t, initializer.initializedStatus)
					require.Empty(t, newStatus.PodInfo.PodIP)
				}
			}
			ready := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionReady))
			require.NotNil(t, ready)
			if tt.expectPhase == agentsv1alpha1.SandboxRunning {
				require.Equal(t, 1, postCalls)
				require.Equal(t, metav1.ConditionTrue, ready.Status)
			} else {
				require.Zero(t, postCalls)
				require.Equal(t, metav1.ConditionFalse, ready.Status)
				expectReadyReason := agentsv1alpha1.SandboxReadyReasonUpgrading
				if tt.createErr != nil {
					// CreatePod failures set the Ready reason to PodCreateFailed to identify the creation failure.
					expectReadyReason = agentsv1alpha1.SandboxReadyReasonPodCreateFailed
				}
				require.Equal(t, expectReadyReason, ready.Reason)
			}
			if tt.expectPhase != "" && newStatus.Phase != tt.expectPhase {
				t.Errorf("phase = %q, want %q", newStatus.Phase, tt.expectPhase)
			}
			if tt.expectReason != "" && condReason(newStatus) != tt.expectReason {
				t.Errorf("Upgrading reason = %q, want %q", condReason(newStatus), tt.expectReason)
			}
			if tt.expectMsgPart != "" {
				c := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				if c == nil || !strings.Contains(c.Message, tt.expectMsgPart) {
					t.Errorf("Upgrading message %q does not contain %q", c.Message, tt.expectMsgPart)
				}
			}
			if expectedMessage != "" {
				c := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				require.NotNil(t, c)
				require.Equal(t, expectedMessage, c.Message)
			}
			if tt.expectObservedGen != 0 {
				c := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				require.NotNil(t, c)
				require.Equal(t, tt.expectObservedGen, c.ObservedGeneration)
			}
			if len(tt.patchErrors) == 0 {
				var recorded []string
				for len(recorder.Events) > 0 {
					recorded = append(recorded, <-recorder.Events)
				}
				hasPrefix := func(prefix string) bool {
					for _, e := range recorded {
						if strings.HasPrefix(e, prefix) {
							return true
						}
					}
					return false
				}
				if tt.expectEvent != "" {
					require.True(t, hasPrefix(tt.expectEvent), "missing event %q in %v", tt.expectEvent, recorded)
				}
				if tt.expectPhase == agentsv1alpha1.SandboxRunning {
					require.Contains(t, recorded, "Normal UpgradeSucceeded Upgrade completed successfully")
				} else {
					// Incomplete rounds must not emit success events.
					for _, prefix := range []string{"Normal UpgradePodReplaced", "Normal UpgradePodInplaceUpdate", "Normal UpgradeSucceeded"} {
						require.False(t, hasPrefix(prefix), "unexpected event %q in %v", prefix, recorded)
					}
				}
			}
			if len(tt.patchErrors) > 0 {
				require.Empty(t, newStatus.PodInfo, "write failures must skip status synchronization")
				if !tt.expectErr {
					select {
					case event := <-recorder.Events:
						require.Equal(t, "Warning "+agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed+" "+expectedMessage, event)
					default:
						t.Fatal("terminal write failures must emit a Warning event")
					}
				}
				require.Empty(t, recorder.Events)
				// Persist the current status before retrying the same target.
				for i, patchErr := range tt.patchErrors[1:] {
					previousStatus := newStatus.DeepCopy()
					tt.box.Status = *previousStatus.DeepCopy()
					err := ctrl.EnsureSandboxUpgraded(t.Context(), args)
					if tt.expectErr {
						require.ErrorIs(t, err, patchErr)
					} else {
						require.NoError(t, err)
					}
					require.Equal(t, i+2, patchAttempts)
					if !tt.expectErr {
						previousMessage := expectedMessage
						expectedMessage = utils.TruncateConditionMessage("cannot deliver in-place update: " + patchErr.Error())
						sandboxobservation.Condition(previousStatus, string(agentsv1alpha1.SandboxConditionUpgrading)).Message = expectedMessage
						if expectedMessage != previousMessage {
							select {
							case event := <-recorder.Events:
								require.Equal(t, "Warning "+agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed+" "+expectedMessage, event)
							default:
								t.Fatal("a changed terminal write failure must emit a Warning event")
							}
						}
					}
					require.Equal(t, previousStatus, newStatus)
					require.Empty(t, recorder.Events)
				}
				require.Zero(t, initializer.called)
				require.Zero(t, postCalls)
				stored := &corev1.Pod{}
				require.NoError(t, ctrl.Get(t.Context(), client.ObjectKeyFromObject(tt.pod), stored))
				require.Equal(t, "old-revision", stored.Labels[agentsv1alpha1.PodLabelTemplateHash])
				require.Equal(t, "test:v1", stored.Spec.Containers[0].Image)
			}
			// Contract check: the upgrade path never writes the InplaceUpdate
			// condition; the outcome lives only on the Upgrading condition.
			if c := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionInplaceUpdate)); c != nil {
				t.Errorf("unexpected InplaceUpdate condition on the upgrade path: %+v", c)
			}
		})
	}
}

// A new operation can apply a rollback target after an earlier image pull
// failure while retaining the original Pod. Completion requires the target
// image to run and the Pod to become Ready.
func TestInplaceUpgradeRollbackWhileStuck(t *testing.T) {
	box := newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
		Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate,
	})
	// The new SUO rolls the template back to the original image.
	box.Spec.Template.Spec.Containers[0].Image = "test:v1"
	_, h := revision.HashPodTemplate(box.Spec.Template)
	box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = h

	// The old image was not pulled successfully, the Pod is not Ready yet, and the
	// ImageID is still the original baseline.
	pod := newRunningPod()
	pod.UID = "preserved-pod"
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = "bad-revision"
	pod.Spec.Containers[0].Image = "test:v2-bad"
	pod.Annotations = map[string]string{
		inplaceupdate.PodAnnotationInPlaceUpdateStateKey: `{"revision":"bad-revision","updateTimestamp":"2026-01-01T00:00:00Z","updateImages":true,"lastContainerStatuses":{"sandbox":{"imageID":"img-old"}}}`,
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:    "sandbox",
		ImageID: "img-old",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason:  "ImagePullBackOff",
			Message: `Back-off pulling image "test:v2-bad"`,
		}},
	}}

	ctrl := newTestUpgradeControlForInplace(pod.DeepCopy())
	// The new operation targets the image the old Pod originally used.
	newStatus := &agentsv1alpha1.SandboxStatus{
		Phase:          agentsv1alpha1.SandboxUpgrading,
		UpdateRevision: "old-revision",
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
				LastTransitionTime: metav1.Now(),
			},
		},
	}

	prepareUpgradeStepTest(t, ctrl.Client, EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	err := ctrl.EnsureSandboxUpgraded(context.TODO(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	assert.NoError(t, err)

	// The correct target is delivered; the Pod is not deleted and recreated.
	var patched corev1.Pod
	require.NoError(t, ctrl.Get(t.Context(), client.ObjectKeyFromObject(pod), &patched))
	require.Equal(t, "test:v1", patched.Spec.Containers[0].Image)
	require.Equal(t, "old-revision", patched.Labels[agentsv1alpha1.PodLabelTemplateHash])
	require.Equal(t, pod.UID, patched.UID)
	state, err := inplaceupdate.GetPodInPlaceUpdateState(&patched)
	require.NoError(t, err)
	require.NotNil(t, state)
	require.Equal(t, "old-revision", state.Revision)
	require.True(t, state.UpdateImages)
	require.Equal(t, "img-old", state.LastContainerStatuses["sandbox"].ImageID)
	require.Equal(t, "test:v1", state.LastContainerStatuses["sandbox"].TargetImage)

	// Delivery does not mean it took effect; the real backoff reason is still
	// written into Message.
	c := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
	if assert.NotNil(t, c) {
		assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonUpgradePod, c.Reason)
		assert.Contains(t, c.Message, "ImagePullBackOff", "the wait reason must be surfaced on the Upgrading condition")
	}

	// Check image completion observation and the Ready gate separately, using independent Pod and Sandbox status for each case.
	for _, tt := range []struct {
		name          string
		imageID       string
		podReady      bool
		wantSucceeded bool
	}{
		{name: "same image ID and not ready waits", imageID: "img-old"},
		{name: "same image ID and ready succeeds", imageID: "img-old", podReady: true, wantSucceeded: true},
		{name: "changed image ID but not ready waits", imageID: "img-new"},
		{name: "changed image ID and ready succeeds", imageID: "img-new", podReady: true, wantSucceeded: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			observedPod := patched.DeepCopy()
			observedPod.Status.ContainerStatuses[0].Image = "test:v1"
			observedPod.Status.ContainerStatuses[0].ImageID = tt.imageID
			observedPod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
			observedPod.Status.ContainerStatuses[0].Ready = tt.podReady
			observedPod.Status.Conditions[0].Status = corev1.ConditionFalse
			if tt.podReady {
				observedPod.Status.Conditions[0].Status = corev1.ConditionTrue
			}
			status := newStatus.DeepCopy()
			require.NoError(t, ctrl.EnsureSandboxUpgraded(t.Context(), EnsureFuncArgs{Pod: observedPod, Box: box, NewStatus: status}))
			upgradeCond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionUpgrading))
			readyCond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionReady))
			require.NotNil(t, upgradeCond)
			require.NotNil(t, readyCond)
			require.Nil(t, sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionInplaceUpdate)))
			if tt.wantSucceeded {
				require.Equal(t, agentsv1alpha1.SandboxRunning, status.Phase)
				require.Equal(t, agentsv1alpha1.SandboxUpgradingReasonSucceeded, upgradeCond.Reason)
				require.Equal(t, metav1.ConditionTrue, upgradeCond.Status)
				require.Equal(t, metav1.ConditionTrue, readyCond.Status)
			} else {
				require.Equal(t, agentsv1alpha1.SandboxUpgrading, status.Phase)
				require.Equal(t, agentsv1alpha1.SandboxUpgradingReasonUpgradePod, upgradeCond.Reason)
				require.Equal(t, metav1.ConditionFalse, upgradeCond.Status)
				require.Equal(t, metav1.ConditionFalse, readyCond.Status)
			}
		})
	}
}

// TestInplaceUpgradePatchTransientError verifies that a transient patch
// failure on the in-place path is returned as an error (so the reconcile is
// requeued and retried) instead of being recorded as a terminal step failure.
func TestInplaceUpgradePatchTransientError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	box := newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
		Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate,
	})
	_, h := revision.HashPodTemplate(box.Spec.Template)
	box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = h
	pod := newRunningPod() // label old-revision != target, image differs from template

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod.DeepCopy()).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				return fmt.Errorf("simulated transient patch error")
			},
		}).Build()
	checkpointCtrl := NewCheckpointControl(fakeClient, record.NewFakeRecorder(100))
	podCtrl := NewPodControl(fakeClient, record.NewFakeRecorder(100), GeneratePodFromSandbox)
	initializer := &defaultSandboxInitializer{recorder: record.NewFakeRecorder(10)}
	ctrl := NewUpgradeControl(fakeClient, checkpointCtrl, podCtrl, record.NewFakeRecorder(100),
		mockLifecycleHookFunc(0, "", "", nil), initializer, defaultCommonSyncStatusFromPod, nil,
		inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc))

	newStatus := &agentsv1alpha1.SandboxStatus{
		Phase:          agentsv1alpha1.SandboxUpgrading,
		UpdateRevision: "new-revision",
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
				LastTransitionTime: metav1.Now(),
			},
		},
	}
	prepareUpgradeStepTest(t, ctrl.Client, EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	err := ctrl.EnsureSandboxUpgraded(context.TODO(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "simulated transient patch error")
	// The step is not marked as terminally failed: the retry may still succeed.
	c := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
	if assert.NotNil(t, c) {
		assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonUpgradePod, c.Reason)
		assert.Equal(t, "cannot deliver in-place update: unexpected error (see controller logs for details)", c.Message)
	}
}

// TestExecuteUpgradePodStep_RecreateDeleteError covers the error-propagation
// branch of the Recreate path in executeUpgradePodStep: a pod-deletion failure
// must surface as an error rather than being silently swallowed.
func TestExecuteUpgradePodStep_RecreateDeleteError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	upgradingPodStatus := func() *agentsv1alpha1.SandboxStatus {
		return &agentsv1alpha1.SandboxStatus{
			Phase:          agentsv1alpha1.SandboxUpgrading,
			UpdateRevision: "new-revision",
			Conditions: []metav1.Condition{
				{
					Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
					LastTransitionTime: metav1.Now(),
				},
			},
		}
	}

	// A pod whose hash doesn't match UpdateRevision triggers deletion; the
	// injected Delete error surfaces through executeUpgradePodStep.
	pod := newRunningPod() // labels old-revision != UpdateRevision new-revision
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod.DeepCopy()).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				return fmt.Errorf("simulated delete error")
			},
		}).Build()
	checkpointCtrl := NewCheckpointControl(fakeClient, record.NewFakeRecorder(100))
	podCtrl := NewPodControl(fakeClient, record.NewFakeRecorder(100), GeneratePodFromSandbox)
	initializer := &defaultSandboxInitializer{recorder: record.NewFakeRecorder(10)}
	ctrl := NewUpgradeControl(fakeClient, checkpointCtrl, podCtrl, record.NewFakeRecorder(100),
		mockLifecycleHookFunc(0, "", "", nil), initializer, defaultCommonSyncStatusFromPod, nil, nil)

	box := newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate})
	newStatus := upgradingPodStatus()
	prepareUpgradeStepTest(t, ctrl.Client, EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	err := ctrl.EnsureSandboxUpgraded(context.TODO(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "simulated delete error")
}

// newTestCommonControlWithCheckpointIndex creates a commonControl with field index support
// for Checkpoint CRs, needed for CheckpointRestore upgrade tests.
func newTestCommonControlWithCheckpointIndex(hookFunc LifecycleHookFunc, objects ...client.Object) *commonControl {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForOwnerRefUID, fieldindex.OwnerIndexFunc).
		WithStatusSubresource(&agentsv1alpha1.Checkpoint{}, &agentsv1alpha1.Sandbox{}).
		WithObjects(objects...).Build()
	checkpointCtrl := NewCheckpointControl(fakeClient, record.NewFakeRecorder(100))
	podCtrl := NewPodControl(fakeClient, record.NewFakeRecorder(100), GeneratePodFromSandbox)
	initializer := &defaultSandboxInitializer{recorder: record.NewFakeRecorder(10)}
	return &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(100),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		rateLimiter:          NewRateLimiter(),
		checkpointControl:    checkpointCtrl,
		podControl:           podCtrl,
		lifecycleHookFunc:    hookFunc,
		initializer:          initializer,
		upgradeControl:       NewUpgradeControl(fakeClient, checkpointCtrl, podCtrl, record.NewFakeRecorder(100), hookFunc, initializer, defaultCommonSyncStatusFromPod, nil, nil),
	}
}

func newCheckpointRestoreSandbox(lifecycle *agentsv1alpha1.SandboxLifecycle) *agentsv1alpha1.Sandbox {
	box := newUpgradeTestSandbox(lifecycle, &agentsv1alpha1.SandboxUpgradePolicy{
		Type: agentsv1alpha1.SandboxUpgradePolicyCheckpointRestore,
	})
	box.UID = types.UID("sandbox-uid-001")
	return box
}

func newUpgradeCheckpoint(name string, box *agentsv1alpha1.Sandbox, phase agentsv1alpha1.CheckpointPhase) *agentsv1alpha1.Checkpoint {
	return &agentsv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: box.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(box, sandboxControllerKind),
			},
			Labels: map[string]string{
				agentsv1alpha1.CheckpointLabelSandboxUID:  string(box.UID),
				agentsv1alpha1.CheckpointLabelSandboxName: box.Name,
				agentsv1alpha1.CheckpointLabelType:        agentsv1alpha1.CheckpointPersistentContentFilesystem,
			},
		},
		Status: agentsv1alpha1.CheckpointStatus{
			Phase: phase,
		},
	}
}

func TestEnsureSandboxUpgraded_CheckpointRestore(t *testing.T) {
	now := metav1.Now()

	tests := []struct {
		name            string
		pod             *corev1.Pod
		box             *agentsv1alpha1.Sandbox
		existingStatus  *agentsv1alpha1.SandboxStatus
		existingCPs     []client.Object
		mockHookFunc    LifecycleHookFunc
		expectErr       bool
		expectPhase     agentsv1alpha1.SandboxPhase
		expectReason    string
		expectCondition map[string]metav1.ConditionStatus
	}{
		{
			name: "CheckpointRestore - PreUpgrade transitions to Checkpointing",
			pod:  newRunningPod(),
			box:  newCheckpointRestoreSandbox(nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonCheckpointing,
		},
		{
			name: "CheckpointRestore - Checkpointing in progress, waits",
			pod:  newRunningPod(),
			box:  newCheckpointRestoreSandbox(nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonCheckpointing,
						LastTransitionTime: now,
					},
				},
			},
			existingCPs: []client.Object{
				newUpgradeCheckpoint("test-sandbox-cp1", newCheckpointRestoreSandbox(nil), agentsv1alpha1.CheckpointCreating),
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonCheckpointing,
		},
		{
			name: "CheckpointRestore - Checkpoint succeeded, transitions to UpgradePod",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "old-revision"
				return p
			}(),
			box: newCheckpointRestoreSandbox(nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonCheckpointing,
						LastTransitionTime: now,
					},
				},
			},
			existingCPs: []client.Object{
				newUpgradeCheckpoint("test-sandbox-cp1", newCheckpointRestoreSandbox(nil), agentsv1alpha1.CheckpointSucceeded),
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "CheckpointRestore - Checkpoint failed, returns error",
			pod:  newRunningPod(),
			box:  newCheckpointRestoreSandbox(nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonCheckpointing,
						LastTransitionTime: now,
					},
				},
			},
			existingCPs: []client.Object{
				func() *agentsv1alpha1.Checkpoint {
					cp := newUpgradeCheckpoint("test-sandbox-cp1", newCheckpointRestoreSandbox(nil), agentsv1alpha1.CheckpointFailed)
					cp.Status.Message = "checkpoint timeout"
					return cp
				}(),
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    true,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonCheckpointFailed,
		},
		{
			name: "CheckpointRestore - PostUpgrade succeeds with cleanup",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "new-revision"
				p.Spec.NodeName = "node-1"
				p.Status.PodIP = "10.0.0.2"
				return p
			}(),
			box: newCheckpointRestoreSandbox(nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonPostUpgrade,
						LastTransitionTime: now,
					},
				},
			},
			existingCPs: []client.Object{
				newUpgradeCheckpoint("test-sandbox-cp1", newCheckpointRestoreSandbox(nil), agentsv1alpha1.CheckpointSucceeded),
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxRunning,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionReady):     metav1.ConditionTrue,
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionTrue,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			if tt.pod != nil {
				objects = append(objects, tt.pod.DeepCopy())
			}
			objects = append(objects, tt.existingCPs...)

			control := newTestCommonControlWithCheckpointIndex(tt.mockHookFunc, objects...)
			newStatus := tt.existingStatus.DeepCopy()

			args := EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       tt.box,
				NewStatus: newStatus,
			}

			prepareUpgradeStepTest(t, control.Client, args)
			err := control.EnsureSandboxUpgraded(context.TODO(), args)

			if (err != nil) != tt.expectErr {
				t.Errorf("EnsureSandboxUpgraded() error = %v, wantErr %v", err, tt.expectErr)
				return
			}

			if tt.expectPhase != "" && newStatus.Phase != tt.expectPhase {
				t.Errorf("Expected phase %q, got %q", tt.expectPhase, newStatus.Phase)
			}

			if tt.expectReason != "" {
				cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				if cond == nil {
					t.Errorf("Expected Upgrading condition to exist")
				} else if cond.Reason != tt.expectReason {
					t.Errorf("Expected reason %q, got %q", tt.expectReason, cond.Reason)
				}
			}

			for condType, expectedStatus := range tt.expectCondition {
				cond := sandboxobservation.Condition(newStatus, condType)
				if cond == nil {
					t.Errorf("Expected condition %q to exist", condType)
					continue
				}
				if cond.Status != expectedStatus {
					t.Errorf("Expected condition %q status %q, got %q", condType, expectedStatus, cond.Status)
				}
			}
		})
	}
}

func TestPerformRecreateUpgrade_ContainerStatuses(t *testing.T) {
	now := metav1.Now()

	tests := []struct {
		name            string
		pod             *corev1.Pod
		box             *agentsv1alpha1.Sandbox
		existingStatus  *agentsv1alpha1.SandboxStatus
		mockHookFunc    LifecycleHookFunc
		expectErr       bool
		expectPhase     agentsv1alpha1.SandboxPhase
		expectReason    string
		expectCondition map[string]metav1.ConditionStatus
	}{
		{
			name: "pod crash loop reports UpgradePodFailed",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "new-revision"
				p.Status.Phase = corev1.PodPending
				p.Status.Conditions = nil
				p.Status.ContainerStatuses = []corev1.ContainerStatus{
					{
						Name: "sandbox",
						State: corev1.ContainerState{
							Waiting: &corev1.ContainerStateWaiting{
								Reason:  "CrashLoopBackOff",
								Message: "container is in crash loop",
							},
						},
					},
				}
				return p
			}(),
			box: newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "terminated container reports UpgradePodFailed",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "new-revision"
				p.Status.Phase = corev1.PodPending
				p.Status.Conditions = nil
				p.Status.ContainerStatuses = []corev1.ContainerStatus{
					{
						Name: "sandbox",
						State: corev1.ContainerState{
							Terminated: &corev1.ContainerStateTerminated{
								Reason:   "Error",
								ExitCode: 1,
								Message:  "container exited with error",
							},
						},
					},
				}
				return p
			}(),
			box: newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "pod not ready with PodInitializing (normal transient) does not set UpgradePodFailed",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "new-revision"
				p.Status.Phase = corev1.PodPending
				p.Status.Conditions = nil
				p.Status.ContainerStatuses = []corev1.ContainerStatus{
					{
						Name: "sandbox",
						State: corev1.ContainerState{
							Waiting: &corev1.ContainerStateWaiting{
								Reason:  WaitingReasonPodInitializing,
								Message: "pod is initializing",
							},
						},
					},
				}
				return p
			}(),
			box: newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
		{
			name: "pod not ready with ContainerCreating (normal transient) does not set UpgradePodFailed",
			pod: func() *corev1.Pod {
				p := newRunningPod()
				p.Labels[agentsv1alpha1.PodLabelTemplateHash] = "new-revision"
				p.Status.Phase = corev1.PodPending
				p.Status.Conditions = nil
				p.Status.ContainerStatuses = []corev1.ContainerStatus{
					{
						Name: "sandbox",
						State: corev1.ContainerState{
							Waiting: &corev1.ContainerStateWaiting{
								Reason:  WaitingReasonContainerCreating,
								Message: "container is being created",
							},
						},
					},
				}
				return p
			}(),
			box: newUpgradeTestSandbox(nil, nil),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
						LastTransitionTime: now,
					},
				},
			},
			mockHookFunc: mockLifecycleHookFunc(0, "", "", nil),
			expectErr:    false,
			expectPhase:  agentsv1alpha1.SandboxUpgrading,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
			expectCondition: map[string]metav1.ConditionStatus{
				string(agentsv1alpha1.SandboxConditionUpgrading): metav1.ConditionFalse,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objects []client.Object
			if tt.pod != nil {
				objects = append(objects, tt.pod.DeepCopy())
			}

			control := newTestCommonControl(tt.mockHookFunc, objects...)
			newStatus := tt.existingStatus.DeepCopy()

			args := EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       tt.box,
				NewStatus: newStatus,
			}

			prepareUpgradeStepTest(t, control.Client, args)
			err := control.EnsureSandboxUpgraded(context.TODO(), args)

			if (err != nil) != tt.expectErr {
				t.Errorf("EnsureSandboxUpgraded() error = %v, wantErr %v", err, tt.expectErr)
				return
			}

			if tt.expectPhase != "" && newStatus.Phase != tt.expectPhase {
				t.Errorf("Expected phase %q, got %q", tt.expectPhase, newStatus.Phase)
			}

			if tt.expectReason != "" {
				cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				if cond == nil {
					t.Errorf("Expected Upgrading condition to exist")
				} else if cond.Reason != tt.expectReason {
					t.Errorf("Expected reason %q, got %q", tt.expectReason, cond.Reason)
				}
			}

			for condType, expectedStatus := range tt.expectCondition {
				cond := sandboxobservation.Condition(newStatus, condType)
				if cond == nil {
					t.Errorf("Expected condition %q to exist", condType)
					continue
				}
				if cond.Status != expectedStatus {
					t.Errorf("Expected condition %q status %q, got %q", condType, expectedStatus, cond.Status)
				}
			}
			events := control.upgradeControl.recorder.(*record.FakeRecorder).Events
			if tt.expectReason == agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed {
				var message, eventMessage string
				state := tt.pod.Status.ContainerStatuses[0].State
				if state.Waiting != nil {
					message = "container sandbox: CrashLoopBackOff - container is in crash loop"
					eventMessage = "Container sandbox waiting: CrashLoopBackOff - container is in crash loop"
				} else {
					message = "container sandbox: terminated with exit code 1 - Error"
					eventMessage = "Container sandbox terminated with exit code 1 - Error"
				}
				require.Equal(t, message, sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading)).Message)
				select {
				case event := <-events:
					require.Equal(t, "Warning UpgradePodFailed "+eventMessage, event)
				default:
					t.Fatal("recreate startup failures must emit an UpgradePodFailed event")
				}
			}
			require.Empty(t, events)
		})
	}
}

func TestEnsureSandboxUpgraded_BoundPodNameDifferentFromSandbox(t *testing.T) {
	newBoundPod := func() *corev1.Pod {
		p := newRunningPod()
		p.Name = "bound-pod"
		p.UID = types.UID("bound-pod-uid")
		p.Spec.NodeName = "node-1"
		p.Status.PodIP = "10.0.0.2"
		return p
	}
	tests := []struct {
		name        string
		box         func() *agentsv1alpha1.Sandbox
		withCPIndex bool
		existingCPs func(*agentsv1alpha1.Sandbox) []client.Object
	}{
		{name: "InplaceUpdate", box: newInplaceSandbox},
		{
			name: "Recreate",
			box: func() *agentsv1alpha1.Sandbox {
				return newUpgradeTestSandbox(nil, nil)
			},
		},
		{
			name:        "CheckpointRestore",
			withCPIndex: true,
			box: func() *agentsv1alpha1.Sandbox {
				return newCheckpointRestoreSandbox(nil)
			},
			existingCPs: func(box *agentsv1alpha1.Sandbox) []client.Object {
				return []client.Object{newUpgradeCheckpoint("test-sandbox-cp1", box, agentsv1alpha1.CheckpointSucceeded)}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := tt.box()
			pod := newBoundPod()
			box.Status.PodInfo = agentsv1alpha1.PodInfo{Name: pod.Name, PodUID: pod.UID}
			inPlace := box.Spec.UpgradePolicy.Type == agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate
			if !inPlace {
				pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = "new-revision"
			}
			objects := []client.Object{box.DeepCopy(), pod.DeepCopy()}
			if tt.existingCPs != nil {
				objects = append(objects, tt.existingCPs(box)...)
			}
			var control *commonControl
			if tt.withCPIndex {
				control = newTestCommonControlWithCheckpointIndex(mockLifecycleHookFunc(0, "", "", nil), objects...)
			} else {
				control = newTestCommonControl(mockLifecycleHookFunc(0, "", "", nil), objects...)
			}
			newStatus := &agentsv1alpha1.SandboxStatus{
				Phase:          agentsv1alpha1.SandboxUpgrading,
				UpdateRevision: "new-revision",
				Conditions: []metav1.Condition{{
					Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
					LastTransitionTime: metav1.Now(),
				}},
			}

			args := EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus}
			require.NoError(t, control.EnsureSandboxUpgraded(t.Context(), args))
			if inPlace {
				t.Cleanup(func() { ResourceVersionExpectations.Delete(pod) })
				require.Equal(t, agentsv1alpha1.SandboxUpgrading, newStatus.Phase)
				// Read the actual patch from the bound Pod before simulating kubelet completion.
				key := client.ObjectKey{Namespace: box.Namespace, Name: agentsv1alpha1.PodNameFor(box)}
				require.NotEqual(t, box.Name, key.Name)
				patched := &corev1.Pod{}
				require.NoError(t, control.Get(t.Context(), key, patched))
				require.Equal(t, box.Status.PodInfo.PodUID, patched.UID)
				require.Equal(t, box.Spec.Template.Spec.Containers[0].Image, patched.Spec.Containers[0].Image)
				patched.Status.ContainerStatuses[0].Image = patched.Spec.Containers[0].Image
				patched.Status.ContainerStatuses[0].ImageID = "img-new"
				require.NoError(t, control.Status().Update(t.Context(), patched))
				args.Pod = patched
				require.NoError(t, control.EnsureSandboxUpgraded(t.Context(), args))
			}
			assert.Equal(t, agentsv1alpha1.SandboxRunning, newStatus.Phase)
			assert.Equal(t, "bound-pod", newStatus.PodInfo.Name)
			assert.Equal(t, box.Status.PodInfo.PodUID, newStatus.PodInfo.PodUID)
			cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
			require.NotNil(t, cond)
			assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonSucceeded, cond.Reason)
			assert.Equal(t, metav1.ConditionTrue, cond.Status)
		})
	}
}

func TestPerformRecreateUpgrade_DeleteHook(t *testing.T) {
	hookErr := errors.New("replacement preparation failed")
	missingErr := apierrors.NewNotFound(corev1.Resource("pods"), "test-sandbox")
	for _, tc := range []struct {
		name       string
		hookErr    error
		wantErr    error
		defaultOp  bool
		deleting   bool
		matching   bool
		cancel     bool
		wantCalls  int
		wantAbsent bool
	}{
		{name: "hook deletes old pod", wantCalls: 1, wantAbsent: true},
		{name: "hook failure", hookErr: hookErr, wantErr: hookErr, wantCalls: 1},
		{name: "hook not found is idempotent", hookErr: missingErr, wantCalls: 1},
		{name: "hook respects cancellation", cancel: true, wantErr: context.Canceled, wantCalls: 1},
		{name: "nil hook uses client delete", defaultOp: true, wantAbsent: true},
		{name: "deleting old pod skips hook", deleting: true},
		{name: "replacement pod skips hook", matching: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			box, pod := newUpgradeTestSandbox(nil, nil), newRunningPod()
			control := newTestCommonControl(nil, pod.DeepCopy()).upgradeControl
			status := &agentsv1alpha1.SandboxStatus{UpdateRevision: "new-revision"}
			if tc.deleting {
				pod.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
			}
			if tc.matching {
				pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = status.UpdateRevision
				pod.Status.Conditions = nil
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			calls := 0
			if !tc.defaultOp {
				control.deletePodForUpgrade = func(hookCtx context.Context, target *agentsv1alpha1.Sandbox, oldPod *corev1.Pod) error {
					calls++
					assert.Same(t, box, target)
					assert.Same(t, pod, oldPod)
					assert.Equal(t, ctx, hookCtx)
					pending := ScaleExpectation.GetExpectations(GetControllerKey(box))
					assert.True(t, pending[expectations.Delete].Has(box.Name), "expect deletion before invoking the replacement hook")
					if tc.hookErr != nil {
						return tc.hookErr
					}
					if err := hookCtx.Err(); err != nil {
						return err
					}
					return control.Delete(hookCtx, oldPod)
				}
			}
			t.Cleanup(func() { ScaleExpectation.DeleteExpectations(GetControllerKey(box)) })
			done, err := control.performRecreateUpgrade(ctx, EnsureFuncArgs{Box: box, Pod: pod, NewStatus: status})
			assert.False(t, done)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantCalls, calls)
			getErr := control.Get(context.Background(), client.ObjectKeyFromObject(pod), &corev1.Pod{})
			if tc.wantAbsent {
				assert.True(t, apierrors.IsNotFound(getErr))
			} else {
				require.NoError(t, getErr)
			}
			satisfied, _, _ := ScaleExpectation.SatisfiedExpectations(GetControllerKey(box))
			assert.Equal(t, !tc.wantAbsent, satisfied, "hook errors and skipped deletions must not leave pending scale expectations")
		})
	}
}

func TestPerformRecreateUpgrade_CheckpointRestore_CreatePod(t *testing.T) {
	now := metav1.Now()

	// CheckpointRestore with pod=nil in UpgradePod state should create a new pod
	// with the checkpoint ID annotation.
	box := newCheckpointRestoreSandbox(nil)
	pod := newRunningPod()
	pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = "old-revision"

	// Create a checkpoint carrying both the recorded delta and the ID, as a
	// real succeeded filesystem checkpoint does, so GetCheckpointResumeData
	// returns it.
	cp := newUpgradeCheckpoint("test-sandbox-cp1", box, agentsv1alpha1.CheckpointSucceeded)
	cp.Status.PodTemplateDelta = runtime.RawExtension{Raw: []byte(`{"spec":{"containers":[]}}`)}
	cp.Status.CheckpointId = "cp-id-restore-123"

	control := newTestCommonControlWithCheckpointIndex(
		mockLifecycleHookFunc(0, "", "", nil),
		pod.DeepCopy(),
		cp,
	)

	newStatus := &agentsv1alpha1.SandboxStatus{
		Phase:          agentsv1alpha1.SandboxUpgrading,
		UpdateRevision: "new-revision",
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
				LastTransitionTime: now,
			},
		},
	}

	// First call: pod has old-revision hash, so it gets deleted (Step 1)
	args := EnsureFuncArgs{
		Pod:       pod,
		Box:       box,
		NewStatus: newStatus,
	}
	prepareUpgradeStepTest(t, control.Client, args)
	err := control.EnsureSandboxUpgraded(context.TODO(), args)
	assert.NoError(t, err)

	// Second call: pod is nil (deleted), so it creates a new pod with checkpoint ID (Step 2)
	newStatus2 := &agentsv1alpha1.SandboxStatus{
		Phase:          agentsv1alpha1.SandboxUpgrading,
		UpdateRevision: "new-revision",
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
				LastTransitionTime: now,
			},
		},
	}
	args2 := EnsureFuncArgs{
		Pod:       nil,
		Box:       box,
		NewStatus: newStatus2,
	}
	err = control.EnsureSandboxUpgraded(context.TODO(), args2)
	assert.NoError(t, err)

	// Verify a new pod was created
	createdPod := &corev1.Pod{}
	err = control.Get(context.TODO(), types.NamespacedName{Namespace: box.Namespace, Name: box.Name}, createdPod)
	assert.NoError(t, err)
	assert.Equal(t, "new-revision", createdPod.Labels[agentsv1alpha1.PodLabelTemplateHash])
}

func TestPerformRecreateUpgrade_CheckpointRestore_MissingCheckpointID(t *testing.T) {
	now := metav1.Now()

	// A checkpoint that recorded a delta but lost its ID should never happen.
	// The upgrade must block instead of creating a pod that cannot restore
	// its writable layer.
	box := newCheckpointRestoreSandbox(nil)
	cp := newUpgradeCheckpoint("test-sandbox-cp1", box, agentsv1alpha1.CheckpointSucceeded)
	cp.Status.PodTemplateDelta = runtime.RawExtension{Raw: []byte(`{"spec":{"containers":[]}}`)}

	control := newTestCommonControlWithCheckpointIndex(
		mockLifecycleHookFunc(0, "", "", nil),
		cp,
	)

	newStatus := &agentsv1alpha1.SandboxStatus{
		Phase:          agentsv1alpha1.SandboxUpgrading,
		UpdateRevision: "new-revision",
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
				LastTransitionTime: now,
			},
		},
	}

	// Directly prepare persisted progress that has already entered UpgradePod, to
	// verify the error on the create path.
	prepareUpgradeStepTest(t, control.Client, EnsureFuncArgs{Box: box, NewStatus: newStatus})
	err := control.EnsureSandboxUpgraded(context.TODO(), EnsureFuncArgs{
		Pod:       nil,
		Box:       box,
		NewStatus: newStatus,
	})
	assert.ErrorContains(t, err, "checkpoint ID not found")

	// No pod may have been created.
	createdPod := &corev1.Pod{}
	getErr := control.Get(context.TODO(), types.NamespacedName{Namespace: box.Namespace, Name: box.Name}, createdPod)
	assert.Error(t, getErr)
}

func TestExecuteUpgradeAction_NilAction(t *testing.T) {
	ctrl := newTestCommonControl(mockLifecycleHookFunc(0, "", "", nil))
	box := newUpgradeTestSandbox(nil, nil)
	result := ctrl.upgradeControl.executeUpgradeAction(context.Background(), newRunningPod(), box, nil)
	assert.True(t, result.Succeeded)
	assert.Contains(t, result.Message, "no hook configured")
}

func TestExecuteUpgradeAction_NilPod(t *testing.T) {
	ctrl := newTestCommonControl(mockLifecycleHookFunc(0, "", "", nil))
	box := newUpgradeTestSandbox(nil, nil)
	action := &agentsv1alpha1.UpgradeAction{
		Exec:           &corev1.ExecAction{Command: []string{"/bin/bash", "-c", "echo test"}},
		TimeoutSeconds: 30,
	}
	result := ctrl.upgradeControl.executeUpgradeAction(context.Background(), nil, box, action)
	assert.False(t, result.Succeeded)
	assert.Contains(t, result.Message, "pod not found")
}

// Recording an event with a nil recorder must not panic.
func TestRecordUpgradeEvent_NilRecorder(t *testing.T) {
	ctrl := &UpgradeControl{}
	require.NotPanics(t, func() {
		ctrl.recordUpgradeEvent(newUpgradeTestSandbox(nil, nil), corev1.EventTypeNormal, EventUpgradeSucceeded, "Upgrade completed successfully")
	})
}

// TestEnsureSandboxUpgraded_FullFlow drives the upgrade state machine across rounds in real reconcile order,
// persisting status between rounds to cover complete Recreate and InplaceUpdate happy paths with Pre/Post hooks.
func TestEnsureSandboxUpgraded_FullFlow(t *testing.T) {
	lifecycle := func() *agentsv1alpha1.SandboxLifecycle {
		return &agentsv1alpha1.SandboxLifecycle{
			PreUpgrade:  &agentsv1alpha1.UpgradeAction{Exec: &corev1.ExecAction{Command: []string{"pre"}}},
			PostUpgrade: &agentsv1alpha1.UpgradeAction{Exec: &corev1.ExecAction{Command: []string{"post"}}},
		}
	}
	type flow struct {
		ctrl        *UpgradeControl
		box         *agentsv1alpha1.Sandbox
		status      *agentsv1alpha1.SandboxStatus
		initializer *mockSandboxInitializer
		preCalls    int
		postCalls   int
		postIP      string
	}
	newFlow := func(t *testing.T, policy agentsv1alpha1.SandboxUpgradePolicyType, pod *corev1.Pod) *flow {
		f := &flow{initializer: &mockSandboxInitializer{}}
		f.box = newUpgradeTestSandbox(lifecycle(), &agentsv1alpha1.SandboxUpgradePolicy{Type: policy})
		f.box.UID = "full-flow-box"
		_, h := revision.HashPodTemplate(f.box.Spec.Template)
		f.box.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = h
		f.status = &agentsv1alpha1.SandboxStatus{
			Phase:          agentsv1alpha1.SandboxUpgrading,
			UpdateRevision: "new-revision",
			SandboxIp:      pod.Status.PodIP,
			Conditions: []metav1.Condition{
				{Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded},
				{Type: string(agentsv1alpha1.SandboxConditionInplaceUpdate), Status: metav1.ConditionFalse, Reason: agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdateRejected},
			},
		}
		f.ctrl = newTestUpgradeControlForInplace(pod.DeepCopy())
		f.ctrl.initializer = f.initializer
		f.ctrl.lifecycleHookFunc = func(_ context.Context, box *agentsv1alpha1.Sandbox, action *agentsv1alpha1.UpgradeAction) (int32, string, string, error) {
			switch action.Exec.Command[0] {
			case "pre":
				f.preCalls++
			case "post":
				f.postCalls++
				require.Equal(t, 1, f.initializer.called, "PostUpgrade must run after initialization")
				f.postIP = box.Status.SandboxIp
			}
			return 0, "", "", nil
		}
		prepareUpgradeStepTest(t, f.ctrl.Client, EnsureFuncArgs{Box: f.box, NewStatus: f.status})
		t.Cleanup(func() { ScaleExpectation.DeleteExpectations(GetControllerKey(f.box)) })
		return f
	}
	// reconcile simulates one round using the previously persisted status as box.Status.
	reconcile := func(t *testing.T, f *flow, pod *corev1.Pod) {
		f.box.Status = *f.status.DeepCopy()
		require.NoError(t, f.ctrl.EnsureSandboxUpgraded(t.Context(), EnsureFuncArgs{Pod: pod, Box: f.box, NewStatus: f.status}))
	}
	upgradingReason := func(f *flow) string {
		c := sandboxobservation.Condition(f.status, string(agentsv1alpha1.SandboxConditionUpgrading))
		require.NotNil(t, c)
		return c.Reason
	}
	drainEvents := func(f *flow) []string {
		events := f.ctrl.recorder.(*record.FakeRecorder).Events
		var recorded []string
		for len(events) > 0 {
			recorded = append(recorded, <-events)
		}
		return recorded
	}
	assertSucceeded := func(t *testing.T, f *flow, podEvent string) {
		require.Equal(t, agentsv1alpha1.SandboxRunning, f.status.Phase)
		c := sandboxobservation.Condition(f.status, string(agentsv1alpha1.SandboxConditionUpgrading))
		require.NotNil(t, c)
		require.Equal(t, agentsv1alpha1.SandboxUpgradingReasonSucceeded, c.Reason)
		require.Equal(t, metav1.ConditionTrue, c.Status)
		require.Empty(t, c.Message)
		ready := sandboxobservation.Condition(f.status, string(agentsv1alpha1.SandboxConditionReady))
		require.Equal(t, metav1.ConditionTrue, ready.Status)
		require.Equal(t, agentsv1alpha1.SandboxReadyReasonPodReady, ready.Reason)
		require.Equal(t, 1, f.preCalls)
		require.Equal(t, 1, f.postCalls)
		require.Equal(t, 1, f.initializer.called)
		require.Equal(t, []string{podEvent, "Normal UpgradeSucceeded Upgrade completed successfully"}, drainEvents(f))
	}
	assertWaiting := func(t *testing.T, f *flow) {
		require.Equal(t, agentsv1alpha1.SandboxUpgrading, f.status.Phase)
		require.Equal(t, agentsv1alpha1.SandboxUpgradingReasonUpgradePod, upgradingReason(f))
		ready := sandboxobservation.Condition(f.status, string(agentsv1alpha1.SandboxConditionReady))
		require.Equal(t, metav1.ConditionFalse, ready.Status)
		require.Zero(t, f.postCalls)
		require.Zero(t, f.initializer.called)
		require.Empty(t, drainEvents(f))
	}

	t.Run("Recreate", func(t *testing.T) {
		oldPod := newRunningPod()
		f := newFlow(t, agentsv1alpha1.SandboxUpgradePolicyRecreate, oldPod)

		// Round 1: run PreUpgrade and move to Checkpointing without deleting the Pod yet.
		reconcile(t, f, oldPod)
		require.Equal(t, 1, f.preCalls)
		require.Equal(t, agentsv1alpha1.SandboxUpgrading, f.status.Phase)
		require.Equal(t, agentsv1alpha1.SandboxUpgradingReasonCheckpointing, upgradingReason(f))
		require.Zero(t, f.postCalls)
		require.Zero(t, f.initializer.called)
		require.Empty(t, drainEvents(f))
		require.NoError(t, f.ctrl.Get(t.Context(), client.ObjectKeyFromObject(oldPod), &corev1.Pod{}))

		// Round 2: Checkpointing skips the checkpoint and UpgradePod deletes the old Pod.
		reconcile(t, f, oldPod)
		assertWaiting(t, f)
		err := f.ctrl.Get(t.Context(), client.ObjectKeyFromObject(oldPod), &corev1.Pod{})
		require.True(t, apierrors.IsNotFound(err), "the old Pod must be deleted: %v", err)

		// Round 3: recreate the missing Pod at the target revision and reset initialization to Pending.
		reconcile(t, f, nil)
		assertWaiting(t, f)
		initCond := sandboxobservation.Condition(f.status, string(agentsv1alpha1.RuntimeInitialized))
		require.Equal(t, metav1.ConditionFalse, initCond.Status)
		require.Equal(t, agentsv1alpha1.SandboxConditionRuntimeInitReasonPending, initCond.Reason)
		newPod := &corev1.Pod{}
		require.NoError(t, f.ctrl.Get(t.Context(), client.ObjectKeyFromObject(f.box), newPod))
		require.Equal(t, "new-revision", newPod.Labels[agentsv1alpha1.PodLabelTemplateHash])

		// Round 3: the new Pod is not Ready yet; keep waiting.
		reconcile(t, f, newPod)
		assertWaiting(t, f)
		require.Equal(t, 1, f.preCalls, "PreUpgrade must run only once")

		// Round 4: the new Pod is Ready; initialize, emit replacement success, run PostUpgrade, and complete.
		newPod.Status = corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIP:      "10.0.0.9",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		}
		require.NoError(t, f.ctrl.Status().Update(t.Context(), newPod))
		reconcile(t, f, newPod)
		assertSucceeded(t, f, "Normal UpgradePodReplaced Pod replaced successfully, proceeding to PostUpgrade")
		require.Equal(t, "10.0.0.9", f.status.SandboxIp)
		require.Equal(t, "10.0.0.9", f.postIP, "PostUpgrade must use the new Pod IP")
		require.Nil(t, sandboxobservation.Condition(f.status, string(agentsv1alpha1.SandboxConditionInplaceUpdate)))
	})

	t.Run("InplaceUpdate", func(t *testing.T) {
		enableProbeGate(t)
		pod := newRunningPod()
		pod.UID = "inplace-pod-uid"
		pod.Spec.NodeName = "node-1"
		f := newFlow(t, agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate, pod)
		f.box.Spec.Probes = []agentsv1alpha1.Probe{{
			Name: "activity",
			Probe: corev1.Probe{ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{Command: []string{"echo", "activity"}},
			}},
		}}
		require.NoError(t, f.ctrl.Create(t.Context(), virtualNode(pod.Spec.NodeName)))

		// Round 1: run PreUpgrade and move to Checkpointing without patching the Pod yet.
		reconcile(t, f, pod)
		require.Equal(t, 1, f.preCalls)
		require.Equal(t, agentsv1alpha1.SandboxUpgradingReasonCheckpointing, upgradingReason(f))
		stored := &corev1.Pod{}
		require.NoError(t, f.ctrl.Get(t.Context(), client.ObjectKeyFromObject(pod), stored))
		require.NotEqual(t, "new-revision", stored.Labels[agentsv1alpha1.PodLabelTemplateHash])

		// Round 2: Checkpointing skips the checkpoint and UpgradePod delivers the target revision in place.
		reconcile(t, f, pod)
		assertWaiting(t, f)
		stored = &corev1.Pod{}
		require.NoError(t, f.ctrl.Get(t.Context(), client.ObjectKeyFromObject(pod), stored))
		require.Equal(t, "new-revision", stored.Labels[agentsv1alpha1.PodLabelTemplateHash])
		require.Equal(t, "test:v2", stored.Spec.Containers[0].Image)
		require.NotEmpty(t, stored.Annotations[inplaceupdate.PodAnnotationInPlaceUpdateStateKey])

		// Round 3: kubelet has pulled the new image and the Pod is Ready; initialize, emit in-place success, run PostUpgrade, and complete.
		stored.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "sandbox", Image: "test:v2", ImageID: "img-new",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}
		require.NoError(t, f.ctrl.Status().Update(t.Context(), stored))
		reconcile(t, f, stored)
		assertSucceeded(t, f, "Normal UpgradePodInplaceUpdate Pod updated in place successfully, proceeding to PostUpgrade")
		require.Equal(t, types.UID("inplace-pod-uid"), f.status.PodInfo.PodUID, "in-place upgrades must preserve the original Pod")
		require.Equal(t, pod.Status.PodIP, f.postIP)

		// SandboxUpdateOps clears the policy, leaving the template revision unchanged.
		f.box.Status = *f.status.DeepCopy()
		f.box.Spec.UpgradePolicy = nil
		utils.GetPodCondition(&stored.Status, corev1.PodReady).Status = corev1.ConditionFalse
		probeType := agentsv1alpha1.ProbeConditionType("activity")
		stored.Status.Conditions = append(stored.Status.Conditions, corev1.PodCondition{
			Type: corev1.PodConditionType(probeType), Status: corev1.ConditionTrue, Message: "active",
		})
		require.NoError(t, f.ctrl.Status().Update(t.Context(), stored))
		running := &commonControl{
			Client:               f.ctrl.Client,
			inplaceUpdateControl: f.ctrl.inplaceUpdateControl,
			probeManager:         NewPodProbeManager(f.ctrl.Client, f.ctrl.recorder),
			syncStatusFromPod:    defaultCommonSyncStatusFromPod,
		}
		_, err := running.EnsureSandboxUpdated(t.Context(), EnsureFuncArgs{Pod: stored, Box: f.box, NewStatus: f.status})
		require.NoError(t, err)
		ready := sandboxobservation.Condition(f.status, string(agentsv1alpha1.SandboxConditionReady))
		assert.Equal(t, metav1.ConditionFalse, ready.Status, "Ready must follow the upgraded Pod")
		probe := sandboxobservation.Condition(f.status, probeType)
		require.NotNil(t, probe, "probe results must be synchronized after the policy is cleared")
		require.Equal(t, "active", probe.Message)
	})
}

func TestHasUpgradeAction(t *testing.T) {
	tests := []struct {
		name     string
		box      *agentsv1alpha1.Sandbox
		pre      bool
		expected bool
	}{
		{
			name:     "nil lifecycle returns false",
			box:      &agentsv1alpha1.Sandbox{},
			pre:      true,
			expected: false,
		},
		{
			name: "lifecycle with nil preUpgrade action returns false",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					Lifecycle: &agentsv1alpha1.SandboxLifecycle{},
				},
			},
			pre:      true,
			expected: false,
		},
		{
			name: "lifecycle with nil postUpgrade action returns false",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					Lifecycle: &agentsv1alpha1.SandboxLifecycle{},
				},
			},
			pre:      false,
			expected: false,
		},
		{
			name: "lifecycle with preUpgrade action but nil exec returns false",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					Lifecycle: &agentsv1alpha1.SandboxLifecycle{
						PreUpgrade: &agentsv1alpha1.UpgradeAction{},
					},
				},
			},
			pre:      true,
			expected: false,
		},
		{
			name: "lifecycle with preUpgrade action and empty command returns false",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					Lifecycle: &agentsv1alpha1.SandboxLifecycle{
						PreUpgrade: &agentsv1alpha1.UpgradeAction{
							Exec: &corev1.ExecAction{},
						},
					},
				},
			},
			pre:      true,
			expected: false,
		},
		{
			name: "lifecycle with preUpgrade action and exec command returns true",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					Lifecycle: &agentsv1alpha1.SandboxLifecycle{
						PreUpgrade: &agentsv1alpha1.UpgradeAction{
							Exec: &corev1.ExecAction{Command: []string{"echo", "test"}},
						},
					},
				},
			},
			pre:      true,
			expected: true,
		},
		{
			name: "lifecycle with postUpgrade action and exec command returns true",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					Lifecycle: &agentsv1alpha1.SandboxLifecycle{
						PostUpgrade: &agentsv1alpha1.UpgradeAction{
							Exec: &corev1.ExecAction{Command: []string{"echo", "test"}},
						},
					},
				},
			},
			pre:      false,
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, hasUpgradeAction(tt.box, tt.pre))
		})
	}
}

// TestEnsureSandboxUpgraded_Resuming covers the Resuming phase of the upgrade
// state machine, which handles paused sandboxes that need to be woken up before
// proceeding with the upgrade lifecycle.
func TestEnsureSandboxUpgraded_Resuming(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	now := metav1.Now()
	oldPodIP := "10.0.0.1"
	newPodIP := "10.0.0.2"
	newPodUID := types.UID("new-pod-uid")

	readyPod := func() *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-sandbox",
				Namespace: "default",
				UID:       newPodUID,
				Labels: map[string]string{
					agentsv1alpha1.PodLabelTemplateHash: "old-revision",
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "node-1",
				Containers: []corev1.Container{
					{Name: "sandbox", Image: "test:v1"},
				},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				PodIP: newPodIP,
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: now},
				},
			},
		}
	}

	notReadyPod := func() *corev1.Pod {
		p := readyPod()
		p.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: now},
		}
		return p
	}

	baseBox := func() *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-sandbox",
				Namespace: "default",
			},
			Spec: agentsv1alpha1.SandboxSpec{
				UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{
					Type: agentsv1alpha1.SandboxUpgradePolicyRecreate,
				},
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "sandbox", Image: "test:v2"},
							},
						},
					},
				},
			},
		}
	}

	// boxWithPreUpgrade returns a sandbox with a PreUpgrade lifecycle hook,
	// which causes the controller to call Initialize during the Resuming stage.
	boxWithPreUpgrade := func() *agentsv1alpha1.Sandbox {
		box := baseBox()
		box.Spec.Lifecycle = &agentsv1alpha1.SandboxLifecycle{
			PreUpgrade: &agentsv1alpha1.UpgradeAction{
				Exec: &corev1.ExecAction{Command: []string{"/bin/echo", "pre"}},
			},
		}
		return box
	}

	installerBox := func(postUpgrade bool) *agentsv1alpha1.Sandbox {
		box := baseBox()
		box.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{
			Type: agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate, PatchVersion: "ops-uid-1",
			Installer: &agentsv1alpha1.InstallerSpec{Image: "installer:v2"},
		}
		box.Spec.Template.Spec.Containers[0].Image = "test:v1"
		if postUpgrade {
			box.Spec.Lifecycle = &agentsv1alpha1.SandboxLifecycle{
				PostUpgrade: &agentsv1alpha1.UpgradeAction{Exec: &corev1.ExecAction{Command: []string{"restart"}}},
			}
		}
		return box
	}

	preUpgradeInstaller := installerBox(false)
	preUpgradeInstaller.Spec.Lifecycle = &agentsv1alpha1.SandboxLifecycle{
		PreUpgrade: &agentsv1alpha1.UpgradeAction{Exec: &corev1.ExecAction{Command: []string{"backup"}}},
	}

	pausedTrueCond := metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionPaused),
		Status:             metav1.ConditionTrue,
		Reason:             agentsv1alpha1.SandboxPausedReasonStopPauseSucceed,
		LastTransitionTime: now,
	}
	pausedFalseCond := metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionPaused),
		Status:             metav1.ConditionFalse,
		Reason:             agentsv1alpha1.SandboxPausedReasonPending,
		LastTransitionTime: now,
	}
	resumedTrueCond := metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionResumed),
		Status:             metav1.ConditionTrue,
		Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
		LastTransitionTime: now,
	}
	resumingCond := metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
		Status:             metav1.ConditionFalse,
		Reason:             agentsv1alpha1.SandboxUpgradingReasonResuming,
		LastTransitionTime: now,
	}
	resumingEvent := "Normal UpgradeResuming Resuming paused sandbox for upgrade"
	resumedEvent := "Normal UpgradeResumed Sandbox resumed, advancing upgrade lifecycle"
	resumeWaitMessage := "Resume triggered, waiting for pod readiness"

	installerResumeStatus := func() *agentsv1alpha1.SandboxStatus {
		return &agentsv1alpha1.SandboxStatus{
			Phase:                 agentsv1alpha1.SandboxUpgrading,
			UpgradingPatchVersion: "ops-uid-1",
			SandboxIp:             oldPodIP,
			PodInfo: agentsv1alpha1.PodInfo{
				PodIP: oldPodIP, PodUID: "old-pod-uid",
			},
			Conditions: []metav1.Condition{resumingCond, pausedTrueCond},
		}
	}

	// mockResume tracks resume calls and controls behavior.
	type mockResume struct {
		err        error
		setResumed bool
		called     int
	}

	// newControlWithResume creates an UpgradeControl with a mockable resumeFunc
	// and returns the mock initializer so tests can assert call counts.
	newControlWithResume := func(mr *mockResume, initErr error) (*UpgradeControl, *mockSandboxInitializer) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).Build()
		checkpointCtrl := NewCheckpointControl(fakeClient, record.NewFakeRecorder(100))
		podCtrl := NewPodControl(fakeClient, record.NewFakeRecorder(100), GeneratePodFromSandbox)
		initializer := &mockSandboxInitializer{err: initErr}
		resumeFn := func(ctx context.Context, args EnsureFuncArgs) error {
			mr.called++
			if mr.err != nil {
				return mr.err
			}
			if mr.setResumed {
				utils.SetSandboxCondition(args.NewStatus, metav1.Condition{
					Type:               string(agentsv1alpha1.SandboxConditionResumed),
					Status:             metav1.ConditionTrue,
					Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
					LastTransitionTime: metav1.Now(),
				})
			}
			return nil
		}
		return NewUpgradeControl(fakeClient, checkpointCtrl, podCtrl, record.NewFakeRecorder(100), mockLifecycleHookFunc(0, "", "", nil), initializer, defaultCommonSyncStatusFromPod, resumeFn, nil), initializer
	}

	tests := []struct {
		name                string
		pod                 *corev1.Pod
		box                 *agentsv1alpha1.Sandbox
		existingStatus      *agentsv1alpha1.SandboxStatus
		resumeErr           error
		resumeSetResumed    bool
		expectResumeCalled  bool
		initErr             error
		expectInitCalled    bool
		expectErr           bool
		expectReason        string
		expectMessage       string
		expectEvents        []string
		expectPausedRemoved bool
	}{
		{
			name: "paused sandbox first enters upgrade with Paused=False - initial reason is Resuming, waits",
			pod:  readyPod(),
			box:  baseBox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					pausedFalseCond,
				},
			},
			expectResumeCalled: false,
			expectErr:          false,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
		},
		{
			// Do not resume without Paused; wait for the pause flow to supply the condition.
			name: "Resuming without Paused condition waits without resuming",
			pod:  readyPod(),
			box:  baseBox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:      agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{resumingCond},
			},
			expectResumeCalled: false,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
		},
		{
			// On first entry after pausing completes, resume and enter ResumeSucceed in the same round.
			name: "paused sandbox first enters upgrade with Paused=True - resumes in the same reconcile",
			pod:  readyPod(),
			box:  baseBox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:      agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{pausedTrueCond},
			},
			resumeSetResumed:    true,
			expectResumeCalled:  true,
			expectReason:        agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
			expectEvents:        []string{resumingEvent, resumedEvent},
			expectPausedRemoved: true,
		},
		{
			// A non-empty Message indicates that the resume event was emitted; do not emit it again while waiting.
			name: "Resuming already triggered does not repeat resume event",
			pod:  notReadyPod(),
			box:  baseBox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					func() metav1.Condition {
						c := resumingCond
						c.Message = resumeWaitMessage
						return c
					}(),
					pausedTrueCond,
				},
			},
			resumeSetResumed:   true,
			expectResumeCalled: true,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
		},
		{
			// If resume created a Pod that is not yet observed, wait for the next round without initialization or removing Paused.
			name: "Resuming with Resumed=True but pod missing waits",
			pod:  nil,
			box:  boxWithPreUpgrade(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:      agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{resumingCond, pausedTrueCond},
			},
			resumeSetResumed:   true,
			expectResumeCalled: true,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
			expectEvents:       []string{resumingEvent},
		},
		{
			name: "Resuming with Paused=True, resumeFunc returns error",
			pod:  readyPod(),
			box:  baseBox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					resumingCond,
					pausedTrueCond,
				},
			},
			resumeErr:          fmt.Errorf("resume failed"),
			expectResumeCalled: true,
			expectErr:          true,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
			expectEvents:       []string{resumingEvent},
		},
		{
			name: "Resuming with Paused=True, resumeFunc succeeds but Resumed not set - waits",
			pod:  readyPod(),
			box:  baseBox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					resumingCond,
					pausedTrueCond,
				},
			},
			expectResumeCalled: true,
			expectErr:          false,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
			expectEvents:       []string{resumingEvent},
		},
		{
			name: "Resuming with Paused=True, Resumed=True, PodReady=False - waits",
			pod:  notReadyPod(),
			box:  baseBox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					resumingCond,
					pausedTrueCond,
					resumedTrueCond,
				},
			},
			resumeSetResumed:   true,
			expectResumeCalled: true,
			expectErr:          false,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
			expectEvents:       []string{resumingEvent},
		},
		{
			name: "Resuming with Paused=True, Resumed=True, PodReady=True, Initialize fails",
			pod:  readyPod(),
			box:  boxWithPreUpgrade(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:     agentsv1alpha1.SandboxUpgrading,
				SandboxIp: oldPodIP,
				PodInfo: agentsv1alpha1.PodInfo{
					PodIP:  oldPodIP,
					PodUID: types.UID("old-pod-uid"),
				},
				Conditions: []metav1.Condition{
					resumingCond,
					pausedTrueCond,
					resumedTrueCond,
				},
			},
			resumeSetResumed:   true,
			expectResumeCalled: true,
			initErr:            fmt.Errorf("init failed"),
			expectInitCalled:   true,
			expectErr:          true,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
			expectEvents:       []string{resumingEvent},
		},
		{
			name: "Resuming with Paused=True, Resumed=True, PodReady=True, webhook rejection stops retrying",
			pod:  readyPod(),
			box:  boxWithPreUpgrade(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:     agentsv1alpha1.SandboxUpgrading,
				SandboxIp: oldPodIP,
				PodInfo: agentsv1alpha1.PodInfo{
					PodIP:  oldPodIP,
					PodUID: types.UID("old-pod-uid"),
				},
				Conditions: []metav1.Condition{resumingCond, pausedTrueCond, resumedTrueCond},
			},
			resumeSetResumed:   true,
			expectResumeCalled: true,
			initErr:            fmt.Errorf("%w: declined", externalhook.ErrRejected),
			expectInitCalled:   true,
			expectErr:          false,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
			expectEvents:       []string{resumingEvent},
		},
		{
			name: "Resuming with terminal ExternalWebhookRejected skips initialization",
			pod:  readyPod(),
			box:  boxWithPreUpgrade(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{resumingCond, pausedTrueCond, resumedTrueCond, {
					Type:   string(agentsv1alpha1.RuntimeInitialized),
					Status: metav1.ConditionFalse,
					Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonExternalWebhookRejected,
				}},
			},
			resumeSetResumed:   true,
			expectResumeCalled: true,
			expectInitCalled:   false,
			expectErr:          false,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
			expectEvents:       []string{resumingEvent},
		},
		{
			name: "Resuming with Paused=True, Resumed=True, PodReady=True, Initialize succeeds - transitions to ResumeSucceed and removes Paused",
			pod:  readyPod(),
			box:  boxWithPreUpgrade(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase:     agentsv1alpha1.SandboxUpgrading,
				SandboxIp: oldPodIP,
				PodInfo: agentsv1alpha1.PodInfo{
					PodIP:  oldPodIP,
					PodUID: types.UID("old-pod-uid"),
				},
				Conditions: []metav1.Condition{
					resumingCond,
					pausedTrueCond,
					resumedTrueCond,
				},
			},
			resumeSetResumed:    true,
			expectResumeCalled:  true,
			expectInitCalled:    true,
			expectErr:           false,
			expectReason:        agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
			expectEvents:        []string{resumingEvent, resumedEvent},
			expectPausedRemoved: true,
		},
		{
			name: "Resuming with Paused=True, Resumed=True, PodReady=True, no PreUpgrade hook - skips Initialize, transitions to ResumeSucceed",
			pod:  readyPod(),
			box:  baseBox(),
			existingStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					resumingCond,
					pausedTrueCond,
					resumedTrueCond,
				},
			},
			resumeSetResumed:    true,
			expectResumeCalled:  true,
			expectInitCalled:    false,
			expectErr:           false,
			expectReason:        agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
			expectEvents:        []string{resumingEvent, resumedEvent},
			expectPausedRemoved: true,
		},
		{
			name:                "installer without lifecycle hooks advances without initialization",
			pod:                 readyPod(),
			box:                 installerBox(false),
			existingStatus:      installerResumeStatus(),
			resumeSetResumed:    true,
			expectResumeCalled:  true,
			expectReason:        agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
			expectEvents:        []string{resumingEvent, resumedEvent},
			expectPausedRemoved: true,
		},
		{
			name:                "PreUpgrade-only installer initializes the resumed pod",
			pod:                 readyPod(),
			box:                 preUpgradeInstaller,
			existingStatus:      installerResumeStatus(),
			resumeSetResumed:    true,
			expectResumeCalled:  true,
			expectInitCalled:    true,
			expectReason:        agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
			expectEvents:        []string{resumingEvent, resumedEvent},
			expectPausedRemoved: true,
		},
		{
			name:                "PostUpgrade-only installer initializes the resumed pod",
			pod:                 readyPod(),
			box:                 installerBox(true),
			existingStatus:      installerResumeStatus(),
			resumeSetResumed:    true,
			expectResumeCalled:  true,
			expectInitCalled:    true,
			expectReason:        agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
			expectEvents:        []string{resumingEvent, resumedEvent},
			expectPausedRemoved: true,
		},
		{
			name:               "installer initialization failure blocks upgrade progression",
			pod:                readyPod(),
			box:                installerBox(true),
			existingStatus:     installerResumeStatus(),
			resumeSetResumed:   true,
			expectResumeCalled: true,
			expectInitCalled:   true,
			initErr:            fmt.Errorf("runtime initialization failed"),
			expectErr:          true,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
			expectEvents:       []string{resumingEvent},
		},
		{
			name:               "installer waits for pod readiness before initialization",
			pod:                notReadyPod(),
			box:                installerBox(true),
			existingStatus:     installerResumeStatus(),
			resumeSetResumed:   true,
			expectResumeCalled: true,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
			expectEvents:       []string{resumingEvent},
		},
		{
			name:               "installer waits for resumed pod to become visible",
			box:                installerBox(true),
			existingStatus:     installerResumeStatus(),
			resumeSetResumed:   true,
			expectResumeCalled: true,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonResuming,
			expectMessage:      resumeWaitMessage,
			expectEvents:       []string{resumingEvent},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mr := &mockResume{err: tt.resumeErr, setResumed: tt.resumeSetResumed}
			ctrl, init := newControlWithResume(mr, tt.initErr)

			newStatus := tt.existingStatus.DeepCopy()
			args := EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       tt.box,
				NewStatus: newStatus,
			}

			prepareUpgradeStepTest(t, ctrl.Client, args)
			err := ctrl.EnsureSandboxUpgraded(context.TODO(), args)

			if (err != nil) != tt.expectErr {
				t.Errorf("EnsureSandboxUpgraded() error = %v, wantErr %v", err, tt.expectErr)
			}
			if tt.initErr != nil && tt.expectErr {
				require.ErrorIs(t, err, tt.initErr)
			}

			if tt.expectResumeCalled && mr.called == 0 {
				t.Error("expected resumeFunc to be called, but it was not")
			}
			if !tt.expectResumeCalled && mr.called > 0 {
				t.Error("expected resumeFunc NOT to be called, but it was")
			}

			if tt.expectInitCalled {
				require.Equal(t, 1, init.called)
				require.NotNil(t, init.initializedStatus)
				assert.Equal(t, newPodIP, init.initializedStatus.SandboxIp, "SandboxIp passed to Initialize")
				assert.Equal(t, newPodIP, init.initializedStatus.PodInfo.PodIP, "PodInfo.PodIP passed to Initialize")
				assert.Equal(t, newPodUID, init.initializedStatus.PodInfo.PodUID, "PodInfo.PodUID passed to Initialize")
				atInit := sandboxobservation.Condition(init.initializedStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				require.NotNil(t, atInit)
				assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonResuming, atInit.Reason)
				assert.Equal(t, newPodIP, newStatus.SandboxIp, "SandboxIp in newStatus")
				assert.Equal(t, newPodIP, newStatus.PodInfo.PodIP, "PodInfo.PodIP in newStatus")
				assert.Equal(t, newPodUID, newStatus.PodInfo.PodUID, "PodInfo.PodUID in newStatus")
			}
			if !tt.expectInitCalled && init.called > 0 {
				t.Error("expected Initialize NOT to be called, but it was")
			}

			upgradingCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
			if upgradingCond == nil {
				t.Error("expected Upgrading condition to exist")
			} else {
				assert.Equal(t, tt.expectReason, upgradingCond.Reason, "Upgrading reason")
				assert.Equal(t, tt.expectMessage, upgradingCond.Message, "Upgrading message")
			}

			events := ctrl.recorder.(*record.FakeRecorder).Events
			var recorded []string
			for len(events) > 0 {
				recorded = append(recorded, <-events)
			}
			assert.Equal(t, tt.expectEvents, recorded, "upgrade events")

			pausedCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
			if tt.expectPausedRemoved {
				assert.Nil(t, pausedCond, "Paused condition should be removed")
			} else if sandboxobservation.Condition(tt.existingStatus, string(agentsv1alpha1.SandboxConditionPaused)) != nil {
				assert.NotNil(t, pausedCond, "Paused condition should be kept until resume succeeds")
			}
		})
	}
}

func newInstallerTestSandbox(installer *agentsv1alpha1.InstallerSpec, patchVersion string) *agentsv1alpha1.Sandbox {
	box := newUpgradeTestSandbox(nil, &agentsv1alpha1.SandboxUpgradePolicy{
		Type:         agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate,
		PatchVersion: patchVersion,
		Installer:    installer,
	})
	box.Status.UpgradingPatchVersion = patchVersion
	return box
}

func newInstallerRunningPod() *corev1.Pod {
	pod := newRunningPod()
	// Informer pods always carry a resourceVersion, and the optimistic-lock
	// injection patch requires one. The fake client keeps this RV on the
	// seeded copy, so the fixture and the stored Pod agree.
	pod.ResourceVersion = "999"
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  "sandbox",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}},
	}}
	return pod
}

// newInstallerTestControl builds an UpgradeControl whose client intercepts
// pods/ephemeralcontainers subresource patches — unsupported by the fake
// client — and applies them like the API server: the optimistic-lock
// precondition is enforced, the patch goes through the real strategic merge
// path, and existing ephemeral containers are treated as immutable. The
// returned pointer counts subresource patch calls.
func newInstallerTestControl(t *testing.T, injectionError error, objects ...client.Object) (*UpgradeControl, *int) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()

	patchCalls := 0
	wrapped := interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object,
			patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if sub != "ephemeralcontainers" {
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			}
			patchCalls++
			if injectionError != nil {
				return injectionError
			}
			data, err := patch.Data(obj)
			if err != nil {
				return err
			}
			var current corev1.Pod
			if err := c.Get(ctx, types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}, &current); err != nil {
				return err
			}
			var lock struct {
				Metadata struct {
					ResourceVersion string `json:"resourceVersion"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(data, &lock); err != nil {
				return err
			}
			if lock.Metadata.ResourceVersion != "" && lock.Metadata.ResourceVersion != current.ResourceVersion {
				return apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, current.Name,
					fmt.Errorf("precondition resourceVersion %s does not match current %s",
						lock.Metadata.ResourceVersion, current.ResourceVersion))
			}
			original, err := json.Marshal(current)
			if err != nil {
				return err
			}
			merged, err := strategicpatch.StrategicMergePatch(original, data, &corev1.Pod{})
			if err != nil {
				return err
			}
			var updated corev1.Pod
			if err := json.Unmarshal(merged, &updated); err != nil {
				return err
			}
			if len(updated.Spec.EphemeralContainers) < len(current.Spec.EphemeralContainers) ||
				!apiequality.Semantic.DeepEqual(current.Spec.EphemeralContainers,
					updated.Spec.EphemeralContainers[:len(current.Spec.EphemeralContainers)]) {
				return apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, current.Name, field.ErrorList{
					field.Forbidden(field.NewPath("spec", "ephemeralContainers"), "existing ephemeral containers are immutable"),
				})
			}
			updated.ResourceVersion = current.ResourceVersion
			return c.Update(ctx, &updated)
		},
	})

	checkpointCtrl := NewCheckpointControl(wrapped, record.NewFakeRecorder(100))
	podCtrl := NewPodControl(wrapped, record.NewFakeRecorder(100), GeneratePodFromSandbox)
	initializer := &mockSandboxInitializer{}
	return NewUpgradeControl(wrapped, checkpointCtrl, podCtrl, record.NewFakeRecorder(100),
		mockLifecycleHookFunc(0, "", "", nil), initializer, defaultCommonSyncStatusFromPod, nil, nil), &patchCalls
}

func TestRequiresInstallerUpgrade(t *testing.T) {
	tests := []struct {
		name     string
		policy   *agentsv1alpha1.SandboxUpgradePolicy
		expected bool
	}{
		{name: "nil policy", policy: nil, expected: false},
		{name: "recreate policy", policy: &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate}, expected: false},
		{name: "checkpoint restore policy", policy: &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyCheckpointRestore}, expected: false},
		{name: "installer policy", policy: &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate}, expected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{Spec: agentsv1alpha1.SandboxSpec{UpgradePolicy: tt.policy}}
			assert.Equal(t, tt.expected, RequiresInstallerUpgrade(box))
			// RequiresPodReplacementUpgrade is unchanged for the new value.
			assert.Equal(t, tt.policy != nil &&
				(tt.policy.Type == agentsv1alpha1.SandboxUpgradePolicyRecreate ||
					tt.policy.Type == agentsv1alpha1.SandboxUpgradePolicyCheckpointRestore),
				RequiresPodReplacementUpgrade(box))
		})
	}
}

func TestInstallerContainerName(t *testing.T) {
	name := installerContainerName("ops-uid-1")
	// DNS-label shape: installer-<8 hex chars>, deterministic per patch version.
	assert.Regexp(t, `^installer-[0-9a-f]{8}$`, name)
	// The same version always yields the same name, so a retry from a stale
	// cache patches the identical entry instead of appending a duplicate.
	assert.Equal(t, name, installerContainerName("ops-uid-1"))
	// Distinct patch versions produce distinct names.
	assert.NotEqual(t, name, installerContainerName("ops-uid-2"))
}

func TestNextInstallerContainerName(t *testing.T) {
	base := installerContainerName("ops-uid-1")
	installerEC := func(name, version string) corev1.EphemeralContainer {
		return corev1.EphemeralContainer{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name: name,
				Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: version}},
			},
		}
	}
	newerEC := installerEC(installerContainerName("ops-uid-0"), "ops-uid-0")

	tests := []struct {
		name         string
		ecs          []corev1.EphemeralContainer
		regular      []corev1.Container
		init         []corev1.Container
		wantNext     string
		wantInjected string
	}{
		{
			name:     "no ephemeral containers uses the base name",
			wantNext: base,
		},
		{
			name: "unrelated entries do not affect the base name",
			ecs: []corev1.EphemeralContainer{
				{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger"}},
				newerEC,
			},
			wantNext: base,
		},
		{
			name:         "newest installer matching the version means already injected",
			ecs:          []corev1.EphemeralContainer{newerEC, installerEC(base, "ops-uid-1")},
			wantInjected: base,
		},
		{
			name:         "legacy newest installer name is returned for evaluation",
			ecs:          []corev1.EphemeralContainer{newerEC, installerEC("installer-legacy", "ops-uid-1")},
			wantInjected: "installer-legacy",
		},
		{
			name:         "trailing debug container does not hide the newest installer",
			ecs:          []corev1.EphemeralContainer{installerEC(base, "ops-uid-1"), {EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger"}}},
			wantInjected: base,
		},
		{
			name:     "buried base name gets suffix 1",
			ecs:      []corev1.EphemeralContainer{installerEC(base, "ops-uid-1"), newerEC},
			wantNext: base + "-1",
		},
		{
			name: "suffix 1 gets suffix 2",
			ecs: []corev1.EphemeralContainer{
				installerEC(base, "ops-uid-1"),
				installerEC(base+"-1", "ops-uid-1"),
				newerEC,
			},
			wantNext: base + "-2",
		},
		{
			name: "numbering follows the highest suffix, not the entry count",
			ecs: []corev1.EphemeralContainer{
				installerEC(base+"-3", "ops-uid-1"),
				installerEC(base, "ops-uid-1"),
				newerEC,
			},
			wantNext: base + "-4",
		},
		{
			name:     "legacy name without a numeric suffix counts as the first entry",
			ecs:      []corev1.EphemeralContainer{installerEC("installer-legacy", "ops-uid-1"), newerEC},
			wantNext: base + "-1",
		},
		{
			name: "entries for other versions never consume a sequence number",
			ecs: []corev1.EphemeralContainer{
				installerEC(base, "ops-uid-1"),
				installerEC(base+"-7", "ops-uid-0"),
			},
			wantNext: base + "-1",
		},
		{
			name:     "plain container occupying the base name bumps to suffix 1",
			ecs:      []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: base}}},
			wantNext: base + "-1",
		},
		{
			name: "plain containers occupying base and suffix 1 bump to suffix 2",
			ecs: []corev1.EphemeralContainer{
				{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: base}},
				{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: base + "-1"}},
			},
			wantNext: base + "-2",
		},
		{
			name: "numbering skips a suffix occupied by a plain container",
			ecs: []corev1.EphemeralContainer{
				installerEC(base, "ops-uid-1"),
				newerEC,
				{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: base + "-1"}},
			},
			wantNext: base + "-2",
		},
		{
			name:     "an unoccupied higher suffix does not bump the base name",
			ecs:      []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: base + "-5"}}},
			wantNext: base,
		},
		{
			name:     "regular container occupying the base name bumps to suffix 1",
			regular:  []corev1.Container{{Name: base}},
			wantNext: base + "-1",
		},
		{
			name:     "init container occupying the base name bumps to suffix 1",
			init:     []corev1.Container{{Name: base}},
			wantNext: base + "-1",
		},
		{
			name:     "collisions across container kinds bump until the name is free",
			regular:  []corev1.Container{{Name: base}},
			init:     []corev1.Container{{Name: base + "-1"}},
			ecs:      []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: base + "-2"}}},
			wantNext: base + "-3",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{
				EphemeralContainers: tt.ecs,
				Containers:          tt.regular,
				InitContainers:      tt.init,
			}}
			next, injected := nextInstallerContainerName(pod, "ops-uid-1")
			assert.Equal(t, tt.wantNext, next)
			assert.Equal(t, tt.wantInjected, injected)
		})
	}
}

func TestBuildInstallerEphemeralContainer(t *testing.T) {
	patchVersion := "ops-uid-1"
	box := newInstallerTestSandbox(&agentsv1alpha1.InstallerSpec{Image: "installer:1.4.0"}, patchVersion)
	target := &corev1.Container{
		Name:            "sandbox",
		SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To[int64](1000)},
	}

	t.Run("defaults", func(t *testing.T) {
		ec := buildInstallerEphemeralContainer("installer-abcd1234", box.Spec.UpgradePolicy.Installer, patchVersion, target, box)
		assert.Equal(t, "installer-abcd1234", ec.Name)
		assert.Equal(t, "installer:1.4.0", ec.Image)
		assert.Equal(t, "sandbox", ec.TargetContainerName)
		assert.Equal(t, corev1.PullIfNotPresent, ec.ImagePullPolicy)
		assert.Equal(t, corev1.TerminationMessageFallbackToLogsOnError, ec.TerminationMessagePolicy)
		assert.NotNil(t, ec.SecurityContext)
		assert.Equal(t, []corev1.Capability{"SYS_PTRACE"}, ec.SecurityContext.Capabilities.Add)
		assert.Equal(t, ptr.To[int64](1000), ec.SecurityContext.RunAsUser)

		envNames := map[string]string{}
		for _, e := range ec.Env {
			envNames[e.Name] = e.Value
		}
		assert.Equal(t, "/proc/1/root", envNames["SANDBOX_INSTALLER_TARGET_ROOT"])
		assert.Equal(t, "sandbox", envNames["SANDBOX_INSTALLER_TARGET_CONTAINER"])
		assert.Equal(t, patchVersion, envNames["SANDBOX_INSTALLER_PATCH_VERSION"])
		assert.Equal(t, box.Name, envNames["SANDBOX_NAME"])
		assert.Equal(t, box.Namespace, envNames["SANDBOX_NAMESPACE"])
		assert.Equal(t, string(box.UID), envNames["SANDBOX_UID"])
	})

	t.Run("security context override is wholesale", func(t *testing.T) {
		installer := &agentsv1alpha1.InstallerSpec{
			Image: "installer:1.4.0",
			SecurityContext: &corev1.SecurityContext{
				Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_PTRACE", "SYS_ADMIN"}},
			},
		}
		ec := buildInstallerEphemeralContainer("installer-abcd1234", installer, patchVersion, target, box)
		assert.Equal(t, []corev1.Capability{"SYS_PTRACE", "SYS_ADMIN"}, ec.SecurityContext.Capabilities.Add)
		assert.Nil(t, ec.SecurityContext.RunAsUser)
	})

	t.Run("operator env appended after contract env", func(t *testing.T) {
		installer := &agentsv1alpha1.InstallerSpec{
			Image: "installer:1.4.0",
			Env:   []corev1.EnvVar{{Name: "HARNESS_CHANNEL", Value: "stable"}},
		}
		ec := buildInstallerEphemeralContainer("installer-abcd1234", installer, patchVersion, target, box)
		assert.Equal(t, "HARNESS_CHANNEL", ec.Env[len(ec.Env)-1].Name)
	})
}

func TestPerformInstallerUpgrade(t *testing.T) {
	now := metav1.Now()
	// Detection keys on the env value, so fixtures share one container name
	// between the ephemeral container spec and its status.
	existingECName := installerContainerName("ops-uid-1")

	defaultInstaller := func() *agentsv1alpha1.InstallerSpec {
		return &agentsv1alpha1.InstallerSpec{Image: "installer:1.4.0"}
	}

	// installingStatus returns a newStatus whose Upgrading condition sits in
	// the Installing reason, plus the condition pointer.
	installingStatus := func(lastTransition metav1.Time) (*agentsv1alpha1.SandboxStatus, *metav1.Condition) {
		status := &agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxUpgrading,
			Conditions: []metav1.Condition{{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             agentsv1alpha1.SandboxUpgradingReasonInstalling,
				LastTransitionTime: lastTransition,
			}},
		}
		return status, &status.Conditions[0]
	}

	podWithEphemeral := func(ec *corev1.EphemeralContainer, status *corev1.ContainerStatus) *corev1.Pod {
		pod := newInstallerRunningPod()
		if ec != nil {
			// Injected installers always carry the contract env; detection keys on it.
			if len(ec.Env) == 0 {
				ec.Env = []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-1"}}
			}
			pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{*ec}
		}
		if status != nil {
			pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{*status}
		}
		return pod
	}

	terminatedStatus := func(exitCode int32, message string) *corev1.ContainerStatus {
		return &corev1.ContainerStatus{
			Name: existingECName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				ExitCode:   exitCode,
				Message:    message,
				FinishedAt: now,
			}},
		}
	}

	tests := []struct {
		name               string
		installer          *agentsv1alpha1.InstallerSpec
		pod                *corev1.Pod
		template           *corev1.PodTemplateSpec
		omitTemplate       bool
		expectTarget       string
		lastTransition     metav1.Time
		injectionError     error
		expectDone         bool
		expectErr          bool
		expectPatches      int
		expectEphemerals   int
		expectECName       string
		expectReason       string
		expectMsgContain   string
		expectEventContain string
	}{
		{
			name:           "first injection creates the ephemeral container",
			installer:      defaultInstaller(),
			pod:            newInstallerRunningPod(),
			expectTarget:   "sandbox",
			lastTransition: now,
			expectDone:     false,
			expectPatches:  1,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "already injected pod is detected by env value, not container name",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{
					EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "installer-legacy"},
					TargetContainerName:      "sandbox",
				},
				&corev1.ContainerStatus{
					Name:  "installer-legacy",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
				}),
			expectReason: agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "newer installer for another version appends a new container",
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
					EphemeralContainerCommon: corev1.EphemeralContainerCommon{
						Name: installerContainerName("ops-uid-0"),
						Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-0"}},
					},
				}}
				return p
			}(),
			expectTarget:     "sandbox",
			expectPatches:    1,
			expectEphemerals: 2,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "re-installing an older version appends a numbered container",
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Spec.EphemeralContainers = []corev1.EphemeralContainer{
					{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
						Name: existingECName,
						Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-1"}},
					}},
					{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
						Name: installerContainerName("ops-uid-0"),
						Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-0"}},
					}},
				}
				return p
			}(),
			expectTarget:     "sandbox",
			expectPatches:    1,
			expectEphemerals: 3,
			expectECName:     existingECName + "-1",
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "numbering continues after the highest existing suffix",
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Spec.EphemeralContainers = []corev1.EphemeralContainer{
					{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
						Name: existingECName,
						Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-1"}},
					}},
					{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
						Name: existingECName + "-1",
						Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-1"}},
					}},
					{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
						Name: installerContainerName("ops-uid-0"),
						Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-0"}},
					}},
				}
				return p
			}(),
			expectTarget:     "sandbox",
			expectPatches:    1,
			expectEphemerals: 4,
			expectECName:     existingECName + "-2",
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "debug-only pod receives the first injection",
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
					EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger"},
				}}
				return p
			}(),
			expectTarget:     "sandbox",
			expectPatches:    1,
			expectEphemerals: 2,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "trailing debug container does not hide the injected installer",
			pod: func() *corev1.Pod {
				p := podWithEphemeral(
					&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
					terminatedStatus(0, ""))
				p.Spec.EphemeralContainers = append(p.Spec.EphemeralContainers, corev1.EphemeralContainer{
					EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debugger"},
				})
				return p
			}(),
			expectDone:   true,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name:             "nil pod fails the install instead of panicking",
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "pod not found",
		},
		{
			name: "terminating pod fails the install without injecting",
			pod: func() *corev1.Pod {
				pod := newInstallerRunningPod()
				pod.DeletionTimestamp = &now
				pod.Finalizers = []string{"e2e.test/keep-terminating-pod"}
				return pod
			}(),
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "terminating",
		},
		{
			name: "explicit target container name resolves",
			installer: &agentsv1alpha1.InstallerSpec{
				Image:               "installer:1.4.0",
				TargetContainerName: "sandbox",
			},
			pod:            newInstallerRunningPod(),
			lastTransition: now,
			expectDone:     false,
			expectPatches:  1,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "default target uses inline template rather than pod container order",
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Spec.Containers = append([]corev1.Container{{Name: "sidecar", Image: "sidecar:v1"}}, p.Spec.Containers...)
				return p
			}(),
			expectTarget:  "sandbox",
			expectPatches: 1,
			expectReason:  agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "explicit target bypasses missing inline template",
			installer: &agentsv1alpha1.InstallerSpec{
				Image: "installer:1.4.0", TargetContainerName: "worker",
			},
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Spec.Containers[0].Name = "worker"
				p.Status.ContainerStatuses[0].Name = "worker"
				return p
			}(),
			omitTemplate:  true,
			expectTarget:  "worker",
			expectPatches: 1,
			expectReason:  agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name:             "missing inline template fails without injecting",
			pod:              newInstallerRunningPod(),
			omitTemplate:     true,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: `target container "" not found`,
		},
		{
			name:             "inline template without containers fails without injecting",
			pod:              newInstallerRunningPod(),
			template:         &corev1.PodTemplateSpec{},
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: `target container "" not found`,
		},
		{
			name: "completed installer is evaluated without an inline template",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				terminatedStatus(0, "")),
			omitTemplate: true,
			expectDone:   true,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "failed installer stays terminal without an inline template",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				terminatedStatus(126, "")),
			omitTemplate: true,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
		},
		{
			name:             "unknown target container name fails",
			installer:        &agentsv1alpha1.InstallerSpec{Image: "installer:1.4.0", TargetContainerName: "missing"},
			pod:              newInstallerRunningPod(),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: `target container "missing" not found`,
		},
		{
			name: "shareProcessNamespace fails before injection",
			installer: func() *agentsv1alpha1.InstallerSpec {
				i := defaultInstaller()
				return i
			}(),
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Spec.ShareProcessNamespace = ptr.To(true)
				return p
			}(),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "shareProcessNamespace",
		},
		{
			name:      "hostPID fails before injection",
			installer: defaultInstaller(),
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Spec.HostPID = true
				return p
			}(),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "hostPID",
		},
		{
			name:      "PID-namespace guard precedes installer observation",
			installer: defaultInstaller(),
			pod: func() *corev1.Pod {
				p := podWithEphemeral(
					&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
					terminatedStatus(0, ""))
				p.Spec.ShareProcessNamespace = ptr.To(true)
				return p
			}(),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "shareProcessNamespace",
		},
		{
			name: "reserved installer env prefix fails before injection",
			installer: &agentsv1alpha1.InstallerSpec{
				Image: "installer:1.4.0",
				Env:   []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_CUSTOM", Value: "x"}},
			},
			pod:              newInstallerRunningPod(),
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "reserved for the controller",
		},
		{
			name: "privileged installer fails before injection",
			installer: &agentsv1alpha1.InstallerSpec{
				Image:           "installer:1.4.0",
				SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
			},
			pod:              newInstallerRunningPod(),
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "privileged installer containers are not allowed",
		},
		{
			name: "operator env without the reserved prefix is injected",
			installer: &agentsv1alpha1.InstallerSpec{
				Image: "installer:1.4.0",
				Env:   []corev1.EnvVar{{Name: "INSTALLER_MODE", Value: "fast"}},
			},
			pod:           newInstallerRunningPod(),
			expectTarget:  "sandbox",
			expectPatches: 1,
			expectReason:  agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name:      "pod not running waits",
			installer: defaultInstaller(),
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Status.Phase = corev1.PodPending
				return p
			}(),
			expectDone:   false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name:      "target container not running waits",
			installer: defaultInstaller(),
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "sandbox"}}
				return p
			}(),
			expectDone:   false,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "exit 0 completes the install",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				terminatedStatus(0, "")),
			lastTransition: now,
			expectDone:     true,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "exit 125 reports namespace targeting unsupported",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				terminatedStatus(125, "")),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "namespace targeting",
		},
		{
			name: "exit 126 reports non-relocatable toolchain",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				terminatedStatus(126, "")),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "/proc/1/root",
		},
		{
			name: "generic non-zero exit reports truncated message",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				terminatedStatus(1, "cp: no space left on device")),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "no space left on device",
		},
		{
			name: "image pull backoff keeps waiting within the deadline",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				&corev1.ContainerStatus{
					Name:  existingECName,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
				}),
			lastTransition: now,
			expectDone:     false,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "image pull backoff past the deadline fails",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				&corev1.ContainerStatus{
					Name: existingECName,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
						Reason:  "ImagePullBackOff",
						Message: `Back-off pulling image "installer:1.4.0"`,
					}},
				}),
			lastTransition:   metav1.NewTime(time.Now().Add(-2 * time.Hour)),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: `last waiting reason: ImagePullBackOff: Back-off pulling image "installer:1.4.0"`,
		},
		{
			name: "no container status past the deadline names the container",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				nil),
			lastTransition:   metav1.NewTime(time.Now().Add(-2 * time.Hour)),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: existingECName + " did not start within timeoutSeconds",
		},
		{
			name: "running past the deadline fails",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				&corev1.ContainerStatus{
					Name:  existingECName,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(time.Now().Add(-2 * time.Hour))}},
				}),
			lastTransition:   metav1.NewTime(time.Now().Add(-2 * time.Hour)),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "timeoutSeconds",
		},
		{
			name: "operator timeout is honoured",
			installer: &agentsv1alpha1.InstallerSpec{
				Image:          "installer:1.4.0",
				TimeoutSeconds: ptr.To[int32](1),
			},
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				&corev1.ContainerStatus{
					Name:  existingECName,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(time.Now().Add(-2 * time.Hour))}},
				}),
			lastTransition:   metav1.NewTime(time.Now().Add(-2 * time.Hour)),
			expectDone:       false,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "timeoutSeconds=1",
		},
		{
			name:           "conflict on injection returns error without second injection",
			installer:      defaultInstaller(),
			pod:            newInstallerRunningPod(),
			injectionError: apierrors.NewConflict(corev1.Resource("pods"), "test-sandbox", fmt.Errorf("object was modified")),
			expectErr:      true,
			expectPatches:  1,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name:               "transient injection error stays retryable",
			pod:                newInstallerRunningPod(),
			injectionError:     apierrors.NewInternalError(fmt.Errorf("temporary API failure")),
			expectErr:          true,
			expectPatches:      1,
			expectReason:       agentsv1alpha1.SandboxUpgradingReasonInstalling,
			expectEventContain: "will retry",
		},
		{
			name:             "forbidden injection fails permanently",
			pod:              newInstallerRunningPod(),
			injectionError:   apierrors.NewForbidden(corev1.Resource("pods/ephemeralcontainers"), "test-sandbox", fmt.Errorf("permission denied")),
			expectPatches:    1,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "permission denied",
		},
		{
			name: "invalid injection fails permanently",
			pod:  newInstallerRunningPod(),
			injectionError: apierrors.NewInvalid(corev1.SchemeGroupVersion.WithKind("Pod").GroupKind(), "test-sandbox", field.ErrorList{
				field.Invalid(field.NewPath("spec", "ephemeralContainers"), "installer", "invalid installer configuration"),
			}),
			expectPatches:    1,
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "invalid installer configuration",
		},
		{
			name: "pod readiness wait cannot exceed the deadline",
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Status.Phase = corev1.PodPending
				return p
			}(),
			lastTransition:   metav1.NewTime(time.Now().Add(-2 * time.Hour)),
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "timeoutSeconds",
		},
		{
			name: "target readiness wait cannot exceed the deadline",
			pod: func() *corev1.Pod {
				p := newInstallerRunningPod()
				p.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
				return p
			}(),
			lastTransition:   metav1.NewTime(time.Now().Add(-2 * time.Hour)),
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "timeoutSeconds",
		},
		{
			name:             "expired attempt never tries another injection",
			pod:              newInstallerRunningPod(),
			injectionError:   apierrors.NewConflict(corev1.Resource("pods"), "test-sandbox", fmt.Errorf("object was modified")),
			lastTransition:   metav1.NewTime(time.Now().Add(-2 * time.Hour)),
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "timeoutSeconds",
		},
		{
			name: "timely completion is accepted on a delayed reconcile",
			pod: func() *corev1.Pod {
				s := terminatedStatus(0, "")
				s.State.Terminated.FinishedAt = metav1.NewTime(now.Add(-115 * time.Minute))
				return podWithEphemeral(
					&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}}, s)
			}(),
			lastTransition: metav1.NewTime(now.Add(-2 * time.Hour)),
			expectDone:     true,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
		{
			name: "exit zero after the deadline fails",
			pod: podWithEphemeral(
				&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
				terminatedStatus(0, "")),
			lastTransition:   metav1.NewTime(now.Add(-2 * time.Hour)),
			expectReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectMsgContain: "timeoutSeconds",
		},
		{
			name: "existing installer is evaluated even if the target stopped",
			pod: func() *corev1.Pod {
				p := podWithEphemeral(
					&corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: existingECName}},
					terminatedStatus(0, ""))
				p.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}
				return p
			}(),
			expectDone:   true,
			expectReason: agentsv1alpha1.SandboxUpgradingReasonInstalling,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installer := tt.installer
			if installer == nil {
				installer = defaultInstaller()
			}
			box := newInstallerTestSandbox(installer, "ops-uid-1")
			if tt.omitTemplate {
				box.Spec.Template = nil
			} else if tt.template != nil {
				box.Spec.Template = tt.template.DeepCopy()
			}
			objects := []client.Object{box.DeepCopy()}
			if tt.pod != nil {
				objects = append(objects, tt.pod.DeepCopy())
			}
			control, patchCalls := newInstallerTestControl(t, tt.injectionError, objects...)
			lastTransition := tt.lastTransition
			if lastTransition.IsZero() {
				lastTransition = now
			}
			newStatus, upgradeCond := installingStatus(lastTransition)

			done, err := control.performInstallerUpgrade(context.Background(),
				EnsureFuncArgs{Pod: tt.pod, Box: box, NewStatus: newStatus}, upgradeCond)

			if (err != nil) != tt.expectErr {
				t.Fatalf("performInstallerUpgrade() error = %v, wantErr %v", err, tt.expectErr)
			}
			assert.Equal(t, tt.expectDone, done)
			assert.Equal(t, tt.expectPatches, *patchCalls)
			if tt.expectTarget != "" {
				var updated corev1.Pod
				require.NoError(t, control.Get(t.Context(), client.ObjectKeyFromObject(tt.pod), &updated))
				wantEphemerals := tt.expectEphemerals
				if wantEphemerals == 0 {
					wantEphemerals = 1
				}
				require.Len(t, updated.Spec.EphemeralContainers, wantEphemerals)
				// The append must preserve the existing entries unchanged.
				if existing := len(tt.pod.Spec.EphemeralContainers); existing > 0 {
					assert.Equal(t, tt.pod.Spec.EphemeralContainers, updated.Spec.EphemeralContainers[:existing])
				}
				ec := updated.Spec.EphemeralContainers[wantEphemerals-1]
				wantName := tt.expectECName
				if wantName == "" {
					wantName = installerContainerName("ops-uid-1")
				}
				assert.Equal(t, wantName, ec.Name)
				assert.Equal(t, installer.Image, ec.Image)
				assert.Equal(t, tt.expectTarget, ec.TargetContainerName)
				require.NotNil(t, ec.SecurityContext)
				require.NotNil(t, ec.SecurityContext.Capabilities)
				assert.Equal(t, []corev1.Capability{"SYS_PTRACE"}, ec.SecurityContext.Capabilities.Add)
				envNames := map[string]string{}
				for _, env := range ec.Env {
					envNames[env.Name] = env.Value
				}
				assert.Equal(t, "/proc/1/root", envNames["SANDBOX_INSTALLER_TARGET_ROOT"])
				assert.Equal(t, "ops-uid-1", envNames["SANDBOX_INSTALLER_PATCH_VERSION"])
			}
			if tt.expectReason != "" {
				assert.Equal(t, tt.expectReason, upgradeCond.Reason)
			}
			if tt.expectMsgContain != "" {
				assert.Contains(t, upgradeCond.Message, tt.expectMsgContain)
			}
			if tt.expectEventContain != "" {
				events := control.recorder.(*record.FakeRecorder).Events
				found := false
				for len(events) > 0 {
					if strings.Contains(<-events, tt.expectEventContain) {
						found = true
					}
				}
				assert.True(t, found, "expected an event containing %q", tt.expectEventContain)
			}
			assert.Equal(t, lastTransition, upgradeCond.LastTransitionTime)
			if tt.expectErr {
				_, retryErr := control.performInstallerUpgrade(t.Context(),
					EnsureFuncArgs{Pod: tt.pod, Box: box, NewStatus: newStatus}, upgradeCond)
				require.Error(t, retryErr)
				assert.Equal(t, lastTransition, upgradeCond.LastTransitionTime)
				assert.Equal(t, 2*tt.expectPatches, *patchCalls)

				upgradeCond.LastTransitionTime = metav1.NewTime(time.Now().Add(-2 * time.Hour))
				done, err := control.performInstallerUpgrade(t.Context(),
					EnsureFuncArgs{Pod: tt.pod, Box: box, NewStatus: newStatus}, upgradeCond)
				require.NoError(t, err)
				assert.False(t, done)
				assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonInstallingFailed, upgradeCond.Reason)
				assert.Equal(t, 2*tt.expectPatches, *patchCalls)
			}
		})
	}
}

func TestPerformInstallerUpgrade_StaleCacheConflict(t *testing.T) {
	box := newInstallerTestSandbox(&agentsv1alpha1.InstallerSpec{Image: "installer:1.4.0"}, "ops-uid-1")
	stale := newInstallerRunningPod()
	control, patchCalls := newInstallerTestControl(t, nil, stale.DeepCopy(), box.DeepCopy())
	// Pin the observed snapshot to the stored resourceVersion so the injection
	// carries a real optimistic-lock precondition.
	var stored corev1.Pod
	require.NoError(t, control.Get(context.Background(), client.ObjectKeyFromObject(stale), &stored))
	stale.ResourceVersion = stored.ResourceVersion
	newStatus := &agentsv1alpha1.SandboxStatus{
		Phase: agentsv1alpha1.SandboxUpgrading,
		Conditions: []metav1.Condition{{
			Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
			Status:             metav1.ConditionFalse,
			Reason:             agentsv1alpha1.SandboxUpgradingReasonInstalling,
			LastTransitionTime: metav1.Now(),
		}},
	}

	done, err := control.performInstallerUpgrade(context.Background(),
		EnsureFuncArgs{Pod: stale, Box: box, NewStatus: newStatus}, &newStatus.Conditions[0])
	require.NoError(t, err)
	assert.False(t, done)
	assert.Equal(t, 1, *patchCalls)

	// A second reconcile may still read the pre-injection snapshot; the
	// resourceVersion precondition must reject the stale write.
	followupStatus := newStatus.DeepCopy()
	done, err = control.performInstallerUpgrade(context.Background(),
		EnsureFuncArgs{Pod: stale, Box: box, NewStatus: followupStatus}, &followupStatus.Conditions[0])
	require.Error(t, err)
	assert.True(t, apierrors.IsConflict(err))
	assert.False(t, done)
	assert.Equal(t, 2, *patchCalls)

	require.NoError(t, control.Get(context.Background(), client.ObjectKeyFromObject(stale), &stored))
	require.Len(t, stored.Spec.EphemeralContainers, 1, "stale pod must not trigger a duplicate injection")
	assert.Equal(t, installerContainerName("ops-uid-1"), stored.Spec.EphemeralContainers[0].Name)
}

func TestEnsureSandboxUpgraded_InstallerUpdate(t *testing.T) {
	now := metav1.Now()
	installer := &agentsv1alpha1.InstallerSpec{Image: "installer:1.4.0"}

	newStatusWithReason := func(reason string) *agentsv1alpha1.SandboxStatus {
		return &agentsv1alpha1.SandboxStatus{
			Phase:                 agentsv1alpha1.SandboxUpgrading,
			UpgradingPatchVersion: "ops-uid-1",
			Conditions: []metav1.Condition{{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             reason,
				LastTransitionTime: now,
			}},
		}
	}

	t.Run("ResumeSucceed waits for phase 2 before PreUpgrade", func(t *testing.T) {
		for _, tt := range []struct {
			name       string
			firstEntry bool
		}{
			{name: "resumed through upgrade flow"},
			{name: "user unpaused before upgrade flow", firstEntry: true},
		} {
			t.Run(tt.name, func(t *testing.T) {
				box := newInstallerTestSandbox(installer, "ops-uid-1")
				box.Annotations[agentsv1alpha1.AnnotationUpgradeResumeTrigger] = agentsv1alpha1.True
				control, patchCalls := newInstallerTestControl(t, nil, newInstallerRunningPod().DeepCopy(), box.DeepCopy())
				newStatus := newStatusWithReason(agentsv1alpha1.SandboxUpgradingReasonResumeSucceed)
				if tt.firstEntry {
					newStatus.Conditions = nil
				}
				args := EnsureFuncArgs{Pod: newInstallerRunningPod(), Box: box, NewStatus: newStatus}
				require.NoError(t, control.EnsureSandboxUpgraded(t.Context(), args))
				cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				require.NotNil(t, cond)
				assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonResumeSucceed, cond.Reason)
				assert.Zero(t, *patchCalls)

				delete(box.Annotations, agentsv1alpha1.AnnotationUpgradeResumeTrigger)
				require.NoError(t, control.EnsureSandboxUpgraded(t.Context(), args))
				cond = sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				require.NotNil(t, cond)
				assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonPreUpgrade, cond.Reason)
				assert.Zero(t, *patchCalls)
			})
		}
	})

	t.Run("ResumeSucceed abandons when the patch version is already installed", func(t *testing.T) {
		box := newInstallerTestSandbox(installer, "ops-uid-1")
		box.Status.InstalledPatchVersion = "ops-uid-1"
		control, _ := newInstallerTestControl(t, nil, newInstallerRunningPod().DeepCopy(), box.DeepCopy())
		newStatus := newStatusWithReason(agentsv1alpha1.SandboxUpgradingReasonResumeSucceed)
		newStatus.InstalledPatchVersion = "ops-uid-1"

		err := control.EnsureSandboxUpgraded(context.Background(), EnsureFuncArgs{
			Pod: newInstallerRunningPod(), Box: box, NewStatus: newStatus,
		})
		assert.NoError(t, err)
		assert.Nil(t, sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading)))
		assert.Equal(t, agentsv1alpha1.SandboxRunning, newStatus.Phase)
	})

	t.Run("PreUpgrade transitions to Installing, skipping Checkpointing", func(t *testing.T) {
		box := newInstallerTestSandbox(installer, "ops-uid-1")
		control, _ := newInstallerTestControl(t, nil, newInstallerRunningPod().DeepCopy(), box.DeepCopy())
		newStatus := newStatusWithReason(agentsv1alpha1.SandboxUpgradingReasonPreUpgrade)

		err := control.EnsureSandboxUpgraded(context.Background(), EnsureFuncArgs{
			Pod: newInstallerRunningPod(), Box: box, NewStatus: newStatus,
		})
		assert.NoError(t, err)
		cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
		require.NotNil(t, cond)
		assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonInstalling, cond.Reason)
	})

	t.Run("first entry starts the install clock after PreUpgrade finishes", func(t *testing.T) {
		box := newInstallerTestSandbox(installer, "ops-uid-1")
		box.Spec.Lifecycle = &agentsv1alpha1.SandboxLifecycle{
			PreUpgrade: &agentsv1alpha1.UpgradeAction{Exec: &corev1.ExecAction{Command: []string{"backup"}}},
		}
		control, _ := newInstallerTestControl(t, nil, newInstallerRunningPod(), box.DeepCopy())
		var hookFinishedAt time.Time
		control.lifecycleHookFunc = func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.UpgradeAction) (int32, string, string, error) {
			hookFinishedAt = time.Now()
			return 0, "", "", nil
		}
		newStatus := box.Status.DeepCopy()
		require.NoError(t, control.EnsureSandboxUpgraded(t.Context(), EnsureFuncArgs{
			Pod: newInstallerRunningPod(), Box: box, NewStatus: newStatus,
		}))
		cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
		require.NotNil(t, cond)
		assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonInstalling, cond.Reason)
		assert.False(t, hookFinishedAt.IsZero())
		assert.False(t, cond.LastTransitionTime.Time.Before(hookFinishedAt))
		assert.Equal(t, cond.LastTransitionTime.Add(600*time.Second), InstallerUpgradeDeadline(box, newStatus))
	})

	t.Run("Installing exit 0 records completion and moves to PostUpgrade", func(t *testing.T) {
		box := newInstallerTestSandbox(installer, "ops-uid-1")
		ecName := installerContainerName("ops-uid-1")
		pod := newInstallerRunningPod()
		pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name: ecName,
				Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-1"}},
			},
			TargetContainerName: "sandbox",
		}}
		pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
			Name:  ecName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
		}}
		control, patchCalls := newInstallerTestControl(t, nil, pod.DeepCopy(), box.DeepCopy())
		newStatus := newStatusWithReason(agentsv1alpha1.SandboxUpgradingReasonInstalling)

		err := control.EnsureSandboxUpgraded(context.Background(), EnsureFuncArgs{
			Pod: pod, Box: box, NewStatus: newStatus,
		})
		assert.NoError(t, err)
		cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
		require.NotNil(t, cond)
		assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonPostUpgrade, cond.Reason)
		assert.Equal(t, "ops-uid-1", newStatus.UpgradingPatchVersion)
		assert.Equal(t, "ops-uid-1", newStatus.InstalledPatchVersion)
		assert.Equal(t, 0, *patchCalls)
	})

	t.Run("Installing non-zero exit fails terminally", func(t *testing.T) {
		box := newInstallerTestSandbox(installer, "ops-uid-1")
		ecName := installerContainerName("ops-uid-1")
		pod := newInstallerRunningPod()
		pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{
				Name: ecName,
				Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-1"}},
			},
			TargetContainerName: "sandbox",
		}}
		pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
			Name:  ecName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 2, Message: "boom"}},
		}}
		control, _ := newInstallerTestControl(t, nil, pod.DeepCopy(), box.DeepCopy())
		newStatus := newStatusWithReason(agentsv1alpha1.SandboxUpgradingReasonInstalling)

		err := control.EnsureSandboxUpgraded(context.Background(), EnsureFuncArgs{
			Pod: pod, Box: box, NewStatus: newStatus,
		})
		assert.NoError(t, err)
		cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
		require.NotNil(t, cond)
		assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonInstallingFailed, cond.Reason)
		assert.Contains(t, cond.Message, "boom")
		assert.Equal(t, agentsv1alpha1.SandboxUpgrading, newStatus.Phase)
	})

	t.Run("PostUpgrade without a hook completes the upgrade", func(t *testing.T) {
		box := newInstallerTestSandbox(installer, "ops-uid-1")
		control, _ := newInstallerTestControl(t, nil, newInstallerRunningPod().DeepCopy(), box.DeepCopy())
		newStatus := newStatusWithReason(agentsv1alpha1.SandboxUpgradingReasonPostUpgrade)
		newStatus.InstalledPatchVersion = "ops-uid-1"

		err := control.EnsureSandboxUpgraded(context.Background(), EnsureFuncArgs{
			Pod: newInstallerRunningPod(), Box: box, NewStatus: newStatus,
		})
		assert.NoError(t, err)
		cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionTrue, cond.Status)
		assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonSucceeded, cond.Reason)
		assert.Equal(t, agentsv1alpha1.SandboxRunning, newStatus.Phase)
		assert.Equal(t, "ops-uid-1", newStatus.UpgradingPatchVersion)
		assert.Equal(t, "ops-uid-1", newStatus.InstalledPatchVersion)
	})

	t.Run("failed attempts remain terminal", func(t *testing.T) {
		tests := []struct {
			name             string
			reason           string
			installedVersion string
			lateExitZero     bool
		}{
			{
				name:   "PreUpgradeFailed does not replay hooks",
				reason: agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed,
			},
			{
				name:   "InstallingFailed does not inject another container",
				reason: agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			},
			{
				name:         "timeout followed by exit zero does not revive the attempt",
				reason:       agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
				lateExitZero: true,
			},
			{
				name:             "PostUpgradeFailed does not replay hooks",
				reason:           agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed,
				installedVersion: "ops-uid-1",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				box := newInstallerTestSandbox(installer, "ops-uid-1")
				box.Spec.Lifecycle = &agentsv1alpha1.SandboxLifecycle{
					PreUpgrade:  &agentsv1alpha1.UpgradeAction{Exec: &corev1.ExecAction{Command: []string{"backup"}}},
					PostUpgrade: &agentsv1alpha1.UpgradeAction{Exec: &corev1.ExecAction{Command: []string{"restart"}}},
				}
				pod := newInstallerRunningPod()
				if tt.lateExitZero {
					ecName := installerContainerName("ops-uid-1")
					pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
						EphemeralContainerCommon: corev1.EphemeralContainerCommon{
							Name: ecName,
							Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-1"}},
						},
						TargetContainerName: "sandbox",
					}}
					pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
						Name:  ecName,
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
					}}
				}
				control, patchCalls := newInstallerTestControl(t, nil, pod.DeepCopy(), box.DeepCopy())
				hookCalls := 0
				control.lifecycleHookFunc = func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.UpgradeAction) (int32, string, string, error) {
					hookCalls++
					return 0, "", "", nil
				}

				status := newStatusWithReason(tt.reason)
				status.InstalledPatchVersion = tt.installedVersion
				status.Conditions[0].Message = "attempt failed"
				status.Conditions[0].LastTransitionTime = metav1.NewTime(time.Now().Add(-2 * time.Hour))
				utils.SetSandboxCondition(status, metav1.Condition{
					Type:               string(agentsv1alpha1.SandboxConditionReady),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxReadyReasonUpgrading,
					Message:            "sandbox is upgrading",
					LastTransitionTime: now,
				})
				box.Status = *status.DeepCopy()
				for i := 0; i < 3; i++ {
					newStatus := box.Status.DeepCopy()
					require.NoError(t, control.EnsureSandboxUpgraded(t.Context(), EnsureFuncArgs{
						Pod: pod, Box: box, NewStatus: newStatus,
					}))
					assert.Equal(t, status, newStatus)
					box.Status = *newStatus.DeepCopy()
				}
				assert.Zero(t, hookCalls)
				assert.Zero(t, *patchCalls)
			})
		}
	})
}
