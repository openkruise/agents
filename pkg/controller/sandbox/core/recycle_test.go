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
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	agentsruntime "github.com/openkruise/agents/pkg/utils/runtime"
)

type mockSandboxRecycler struct {
	recycleErr    error
	completeVal   bool
	completeErr   error
	recycleCalled bool
	completeCalls int
}

func (m *mockSandboxRecycler) Recycle(_ context.Context, _ *agentsv1alpha1.Sandbox, _ *corev1.Pod) error {
	m.recycleCalled = true
	return m.recycleErr
}

func (m *mockSandboxRecycler) IsRecycleComplete(_ context.Context, _ *agentsv1alpha1.Sandbox, _ *corev1.Pod) (bool, error) {
	m.completeCalls++
	return m.completeVal, m.completeErr
}

func newTestRecycleControl(t *testing.T, objs []client.Object, recycler SandboxRecycler, recycleTimeout, gracePeriod time.Duration) (*SandboxRecycleControl, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
		Build()
	control := NewSandboxRecycleControl(fakeClient, record.NewFakeRecorder(10), SandboxRecycleConfig{
		Recycler:    recycler,
		Timeout:     recycleTimeout,
		GracePeriod: gracePeriod,
	})
	return control, fakeClient
}

func TestEnsureSandboxRecycled(t *testing.T) {
	fixedShutdownTime := metav1.NewTime(time.Now().Add(3 * time.Minute).Truncate(time.Second))
	laterClaimShutdownTime := metav1.NewTime(time.Now().Add(2 * time.Hour).Truncate(time.Second))
	readyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}

	tests := []struct {
		name                string
		recycler            *mockSandboxRecycler
		recycleTimeout      time.Duration
		recycleGracePeriod  time.Duration
		box                 *agentsv1alpha1.Sandbox
		pod                 *corev1.Pod
		newStatus           *agentsv1alpha1.SandboxStatus
		sbs                 *agentsv1alpha1.SandboxSet
		csiResetSignalDir   string
		csiWriteErr         error
		expectError         string
		expectPhase         agentsv1alpha1.SandboxPhase
		expectRequeue       bool
		expectRecycledCount int32
		expectCondReason    string
		expectShutdownTime  bool
		expectDeleted       bool
		expectCSIWrite      bool
		expectNoEvent       bool
		// expectShutdownWithin bounds the stored ShutdownTime from now.
		expectShutdownWithin time.Duration
		// expectUntouched asserts no requeue, no event, no deletion and an
		// unchanged ShutdownTime.
		expectUntouched bool
	}{
		{
			name:               "missing sandbox-pool label - recycle failed",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
			},
			newStatus:        &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name:               "sandboxset not found - recycle failed",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "nonexistent-pool",
					},
				},
			},
			newStatus:        &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name:               "first entry - recycle started with noop recycler",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:        "true",
						agentsv1alpha1.AnnotationCleanupEnabled: "true",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus:        &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonStarted,
		},
		{
			name:               "first entry - csi mounts with reset-signal-dir configured - signal written, recycle started",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:         "true",
						agentsv1alpha1.AnnotationCleanupEnabled:  "true",
						agentsv1alpha1.AnnotationCSIVolumeConfig: `[{"mountPath":"/data"}]`,
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus:         &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
			csiResetSignalDir: "/var/run/csi-reset",
			expectCSIWrite:    true,
			expectCondReason:  agentsv1alpha1.SandboxRecyclingReasonStarted,
		},
		{
			name:               "first entry - csi mounts but reset-signal-dir not configured - recycle failed and deleted",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:         "true",
						agentsv1alpha1.AnnotationCleanupEnabled:  "true",
						agentsv1alpha1.AnnotationCSIVolumeConfig: `[{"mountPath":"/data"}]`,
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus:         &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
			csiResetSignalDir: "",
			expectCondReason:  agentsv1alpha1.SandboxRecyclingReasonFailed,
			expectDeleted:     true,
		},
		{
			name: "recycle in progress - not complete, requeues for polling",
			recycler: &mockSandboxRecycler{
				completeVal: false,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectRequeue:    true,
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonStarted,
		},
		{
			name: "recycle in progress - complete, pod ready, enters grace period",
			recycler: &mockSandboxRecycler{
				completeVal: true,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup: "true",
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue},
					},
				},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Replicas: 1,
				},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectRequeue:    true,
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonCompleted,
		},
		{
			name: "recycle in progress - complete but pod not ready, requeues for polling",
			recycler: &mockSandboxRecycler{
				completeVal: true,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionFalse},
					},
				},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectRequeue:    true,
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonStarted,
		},
		{
			name: "pod is nil - recycle failed",
			recycler: &mockSandboxRecycler{
				completeVal: true,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name: "pod in Succeeded phase - recycle failed immediately",
			recycler: &mockSandboxRecycler{
				completeVal: true,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
				Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name: "pod in Failed phase - recycle failed immediately",
			recycler: &mockSandboxRecycler{
				completeVal: true,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name:               "grace period elapsed - returns to pool",
			recycler:           &mockSandboxRecycler{},
			recycleGracePeriod: 1 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Replicas: 1,
				},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonCompleted,
						LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * time.Second)),
					},
				},
			},
			expectPhase:         agentsv1alpha1.SandboxRunning,
			expectRecycledCount: 1,
			expectCondReason:    agentsv1alpha1.SandboxRecyclingReasonSucceeded,
		},
		{
			name: "recycle timeout - condition reason Timeout",
			recycler: &mockSandboxRecycler{
				completeVal: false,
			},
			recycleTimeout:     1 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * time.Second)),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonTimeout,
		},
		{
			name: "recycle failed - IsRecycleComplete returns error",
			recycler: &mockSandboxRecycler{
				completeErr: assert.AnError,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name: "recycle in progress - IsRecycleComplete returns retriable error - retried",
			recycler: &mockSandboxRecycler{
				completeErr: &RetriableError{Err: assert.AnError},
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectError:      "assert.AnError general error for testing",
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonStarted,
		},
		{
			name: "recycle failed with valid retain-on-failure duration - ShutdownTime set",
			recycler: &mockSandboxRecycler{
				completeErr: assert.AnError,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "5m",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectRequeue:      true,
			expectCondReason:   agentsv1alpha1.SandboxRecyclingReasonFailed,
			expectShutdownTime: true,
		},
		{
			name: "recycle failed with invalid retain-on-failure value - sandbox deleted",
			recycler: &mockSandboxRecycler{
				completeErr: assert.AnError,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "not-a-duration",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
			expectDeleted:    true,
		},
		{
			name: "recycle failed with negative retain-on-failure duration - sandbox deleted",
			recycler: &mockSandboxRecycler{
				completeErr: assert.AnError,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "-5m",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
			expectDeleted:    true,
		},
		{
			name: "fallthrough with GracePeriod == 0 - immediately succeeds",
			recycler: &mockSandboxRecycler{
				completeVal: true,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 0,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonStarted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectPhase:         agentsv1alpha1.SandboxRunning,
			expectRecycledCount: 1,
			expectCondReason:    agentsv1alpha1.SandboxRecyclingReasonSucceeded,
		},
		{
			name: "first entry - Recycle returns non-retriable error - recycle failed",
			recycler: &mockSandboxRecycler{
				recycleErr: assert.AnError,
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:        "true",
						agentsv1alpha1.AnnotationCleanupEnabled: "true",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus:        &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
			expectDeleted:    true,
		},
		{
			name: "first entry - Recycle returns retriable error - retried",
			recycler: &mockSandboxRecycler{
				recycleErr: &RetriableError{Err: assert.AnError},
			},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:        "true",
						agentsv1alpha1.AnnotationCleanupEnabled: "true",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus:        &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
			expectError:      "assert.AnError general error for testing",
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonStarted,
		},
		{
			name:               "already failed with retain-on-failure - pod Failed - no-op",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "5m",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{ShutdownTime: &fixedShutdownTime},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
				Status:     corev1.PodStatus{Phase: corev1.PodFailed},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pool", Namespace: "default"},
				Spec:       agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonFailed,
						Message:            "pod entered terminal phase Failed during recycle",
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
			expectUntouched:  true,
		},
		{
			name:               "already timed out with retain-on-failure - sandboxset gone - no-op",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "5m",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{ShutdownTime: &fixedShutdownTime},
			},
			pod: readyPod,
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonTimeout,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonTimeout,
			expectUntouched:  true,
		},
		{
			name:               "already succeeded - sandboxset gone - no-op",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{ShutdownTime: &fixedShutdownTime},
			},
			pod: readyPod,
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionTrue,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonSucceeded,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonSucceeded,
			expectUntouched:  true,
		},
		{
			name:               "already failed - earlier delete failed - delete retried without event",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
			},
			pod: readyPod,
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonFailed,
						Message:            "sandbox test-sandbox has no sandbox-pool label",
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
			expectDeleted:    true,
			expectNoEvent:    true,
		},
		{
			name:               "already timed out - earlier shutdown patch failed - ShutdownTime set without event",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "5m",
					},
				},
			},
			pod: readyPod,
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonTimeout,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason:   agentsv1alpha1.SandboxRecyclingReasonTimeout,
			expectRequeue:      true,
			expectShutdownTime: true,
			expectNoEvent:      true,
		},
		{
			name:               "already failed - earlier shutdown patch failed, later claim deadline left - deadline brought forward",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "5m",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{ShutdownTime: &laterClaimShutdownTime},
			},
			pod: readyPod,
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonFailed,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectCondReason:     agentsv1alpha1.SandboxRecyclingReasonFailed,
			expectRequeue:        true,
			expectShutdownWithin: 5 * time.Minute,
			expectNoEvent:        true,
		},
		{
			name:               "unknown condition reason - no-op",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             "UnknownReason",
						LastTransitionTime: metav1.Now(),
					},
				},
			},
		},
		{
			name:               "grace period not yet elapsed - returns remaining time",
			recycler:           &mockSandboxRecycler{},
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			newStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonCompleted,
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectRequeue:    true,
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonCompleted,
		},
		{
			name:               "template-hash mismatch - recycle failed immediately",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool:  "test-pool",
						agentsv1alpha1.LabelTemplateHash: "old-hash",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:        "true",
						agentsv1alpha1.AnnotationCleanupEnabled: "true",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
				Status: agentsv1alpha1.SandboxSetStatus{
					UpdateRevision: "new-hash",
				},
			},
			newStatus:        &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
			expectDeleted:    true,
		},
		{
			name:               "template-hash match - recycle proceeds normally",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool:  "test-pool",
						agentsv1alpha1.LabelTemplateHash: "matching-hash",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:        "true",
						agentsv1alpha1.AnnotationCleanupEnabled: "true",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
				Status: agentsv1alpha1.SandboxSetStatus{
					UpdateRevision: "matching-hash",
				},
			},
			newStatus:        &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonStarted,
		},
		{
			name:               "updateRevision empty - hash check skipped, recycle proceeds",
			recycler:           &mockSandboxRecycler{},
			recycleTimeout:     60 * time.Second,
			recycleGracePeriod: 10 * time.Second,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool:  "test-pool",
						agentsv1alpha1.LabelTemplateHash: "some-hash",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:        "true",
						agentsv1alpha1.AnnotationCleanupEnabled: "true",
					},
				},
			},
			pod: readyPod,
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
				Status: agentsv1alpha1.SandboxSetStatus{
					UpdateRevision: "",
				},
			},
			newStatus:        &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonStarted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origWrite := writeRuntimeFileFunc
			origInterval := csiResetSignalRetryInterval
			t.Cleanup(func() {
				writeRuntimeFileFunc = origWrite
				csiResetSignalRetryInterval = origInterval
			})
			csiResetSignalRetryInterval = time.Millisecond
			var csiWriteCalls int
			writeRuntimeFileFunc = func(_ context.Context, _ agentsruntime.WriteFileArgs,
				_ ...agentsruntime.Option) (agentsruntime.WriteFileResult, error) {
				csiWriteCalls++
				if tt.csiWriteErr != nil {
					return agentsruntime.WriteFileResult{}, tt.csiWriteErr
				}
				return agentsruntime.WriteFileResult{StatusCode: 200}, nil
			}

			objs := []client.Object{tt.box}
			if tt.sbs != nil {
				objs = append(objs, tt.sbs)
			}
			control, fakeClient := newTestRecycleControl(t, objs, tt.recycler, tt.recycleTimeout, tt.recycleGracePeriod)
			control.config.CSIResetSignalDir = tt.csiResetSignalDir

			origShutdownTime := tt.box.Spec.ShutdownTime.DeepCopy()
			args := EnsureFuncArgs{Pod: tt.pod, Box: tt.box, NewStatus: tt.newStatus}
			requeue, err := control.ensureSandboxRecycled(context.TODO(), args)

			if tt.expectNoEvent || tt.expectUntouched {
				assert.Empty(t, control.recorder.(*record.FakeRecorder).Events, "expected no event")
			}
			if tt.expectShutdownWithin > 0 {
				stored := &agentsv1alpha1.Sandbox{}
				require.NoError(t, fakeClient.Get(context.TODO(), types.NamespacedName{Name: tt.box.Name, Namespace: tt.box.Namespace}, stored))
				require.NotNil(t, stored.Spec.ShutdownTime)
				assert.False(t, stored.Spec.ShutdownTime.After(time.Now().Add(tt.expectShutdownWithin)), "ShutdownTime %v is later than %v from now", stored.Spec.ShutdownTime, tt.expectShutdownWithin)
			}
			if tt.expectUntouched {
				assert.Zero(t, requeue)
				stored := &agentsv1alpha1.Sandbox{}
				require.NoError(t, fakeClient.Get(context.TODO(), types.NamespacedName{Name: tt.box.Name, Namespace: tt.box.Namespace}, stored))
				require.NotNil(t, stored.Spec.ShutdownTime)
				assert.True(t, origShutdownTime.Equal(stored.Spec.ShutdownTime), "ShutdownTime changed: %v -> %v", origShutdownTime, stored.Spec.ShutdownTime)
			}

			if tt.expectCSIWrite {
				assert.Positive(t, csiWriteCalls, "expected CSI reset signal to be written")
			}

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				require.NoError(t, err)
			}

			if tt.expectRequeue {
				assert.Greater(t, requeue, time.Duration(0))
			}

			cond := sandboxobservation.Condition(tt.newStatus, string(agentsv1alpha1.SandboxConditionRecycling))
			if tt.expectCondReason != "" {
				require.NotNil(t, cond)
				assert.Equal(t, tt.expectCondReason, cond.Reason)
			}

			if tt.expectPhase != "" {
				assert.Equal(t, tt.expectPhase, tt.newStatus.Phase)
			}

			if tt.expectRecycledCount > 0 {
				assert.Equal(t, tt.expectRecycledCount, tt.newStatus.RecycledCount)
			}

			if tt.expectShutdownTime {
				assert.NotNil(t, tt.box.Spec.ShutdownTime)
			}

			if tt.expectDeleted {
				err := fakeClient.Get(context.TODO(), types.NamespacedName{Name: tt.box.Name, Namespace: tt.box.Namespace}, &agentsv1alpha1.Sandbox{})
				assert.True(t, apierrors.IsNotFound(err), "expected sandbox to be deleted")
			}
		})
	}
}

func TestEnsureSandboxRecycledContainersMatchPool(t *testing.T) {
	newTemplate := func(image, cpu string) *corev1.PodTemplateSpec {
		return &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:  "main",
			Image: image,
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)},
			},
		}}}}
	}
	claimLabels := newTemplate("pool:v1", "1")
	claimLabels.Labels = map[string]string{agentsv1alpha1.AnnotationOwner: "user"}

	tests := []struct {
		name            string
		sandboxTemplate *corev1.PodTemplateSpec
		templateRef     string
		getTemplateErr  error
		expectError     string
		expectMessage   string
		expectDeleted   bool
	}{
		{name: "unchanged containers", sandboxTemplate: newTemplate("pool:v1", "1")},
		{name: "equal quantity in another format", sandboxTemplate: newTemplate("pool:v1", "1000m")},
		{name: "claim labels on the pod template", sandboxTemplate: claimLabels},
		{name: "image changed by claim", sandboxTemplate: newTemplate("claim:v1", "1"), expectMessage: "differ from the template", expectDeleted: true},
		{name: "cpu changed by claim", sandboxTemplate: newTemplate("pool:v1", "4"), expectMessage: "differ from the template", expectDeleted: true},
		{name: "templateRef with unchanged containers", templateRef: "pool-template", sandboxTemplate: newTemplate("pool:v1", "1")},
		{name: "templateRef with image changed by claim", templateRef: "pool-template", sandboxTemplate: newTemplate("claim:v1", "1"), expectMessage: "differ from the template", expectDeleted: true},
		{name: "templateRef not found", templateRef: "missing", sandboxTemplate: newTemplate("pool:v1", "1"), expectMessage: "failed to resolve the template", expectDeleted: true},
		{name: "templateRef read error is retried", templateRef: "pool-template", getTemplateErr: errors.New("server unavailable"), sandboxTemplate: newTemplate("pool:v1", "1"), expectError: "server unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool:  "test-pool",
						agentsv1alpha1.LabelTemplateHash: "hash",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: tt.sandboxTemplate},
				},
			}
			sbs := &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pool", Namespace: "default"},
				Status:     agentsv1alpha1.SandboxSetStatus{UpdateRevision: "hash"},
			}
			objs := []client.Object{box, sbs}
			if tt.templateRef == "" {
				sbs.Spec.Template = newTemplate("pool:v1", "1")
			} else {
				sbs.Spec.TemplateRef = &agentsv1alpha1.SandboxTemplateRef{Name: tt.templateRef}
				objs = append(objs, &agentsv1alpha1.SandboxTemplate{
					ObjectMeta: metav1.ObjectMeta{Name: "pool-template", Namespace: "default"},
					Spec:       agentsv1alpha1.SandboxTemplateSpec{Template: newTemplate("pool:v1", "1")},
				})
			}
			recycler := &mockSandboxRecycler{}
			control, fakeClient := newTestRecycleControl(t, objs, recycler, time.Minute, 0)
			if tt.getTemplateErr != nil {
				control.client = interceptor.NewClient(fakeClient.(client.WithWatch), interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*agentsv1alpha1.SandboxTemplate); ok {
							return tt.getTemplateErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
			}
			status := &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling}
			pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}

			_, err := control.ensureSandboxRecycled(t.Context(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: status})
			cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionRecycling))
			getErr := fakeClient.Get(t.Context(), client.ObjectKeyFromObject(box), &agentsv1alpha1.Sandbox{})
			if tt.expectError != "" {
				require.ErrorContains(t, err, tt.expectError)
				assert.Nil(t, cond)
				assert.False(t, recycler.recycleCalled)
				assert.NoError(t, getErr)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, cond)
			assert.Equal(t, !tt.expectDeleted, recycler.recycleCalled)
			if tt.expectDeleted {
				assert.Equal(t, agentsv1alpha1.SandboxRecyclingReasonFailed, cond.Reason)
				assert.Contains(t, cond.Message, tt.expectMessage)
				assert.True(t, apierrors.IsNotFound(getErr))
				return
			}
			assert.Equal(t, agentsv1alpha1.SandboxRecyclingReasonStarted, cond.Reason)
			assert.NoError(t, getErr)
		})
	}
}

// TestEnsureSandboxRecycledStaleRetryKeepsDeadline checks that a cleanup retry
// reconciled from a stale cached Sandbox cannot postpone a ShutdownTime that an
// earlier retry already wrote.
func TestEnsureSandboxRecycledStaleRetryKeepsDeadline(t *testing.T) {
	laterClaimShutdownTime := metav1.NewTime(time.Now().Add(2 * time.Hour).Truncate(time.Second))
	tests := []struct {
		name         string
		shutdownTime *metav1.Time
	}{
		{name: "shutdown time missing"},
		{name: "later claim deadline", shutdownTime: &laterClaimShutdownTime},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					UID:       types.UID("test-sandbox-uid"),
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "5m",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{ShutdownTime: tt.shutdownTime},
			}
			control, fakeClient := newTestRecycleControl(t, []client.Object{box}, &mockSandboxRecycler{}, 0, 0)
			t.Cleanup(func() { ResourceVersionExpectations.Delete(box) })
			newFailedStatus := func() *agentsv1alpha1.SandboxStatus {
				return &agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRecycling,
					Conditions: []metav1.Condition{{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxRecyclingReasonFailed,
						LastTransitionTime: metav1.Now(),
					}},
				}
			}
			key := types.NamespacedName{Name: box.Name, Namespace: box.Namespace}
			cached := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fakeClient.Get(context.TODO(), key, cached))
			stale := cached.DeepCopy()

			requeue, err := control.ensureSandboxRecycled(context.TODO(), EnsureFuncArgs{Box: cached, NewStatus: newFailedStatus()})
			require.NoError(t, err)
			assert.Positive(t, requeue)
			written := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fakeClient.Get(context.TODO(), key, written))
			require.NotNil(t, written.Spec.ShutdownTime)
			isSatisfied, _ := ResourceVersionExpectations.IsSatisfied(stale)
			assert.False(t, isSatisfied, "the stale Sandbox must wait for the written resource version")

			// A second retry from the stale view must not move the deadline.
			_, err = control.ensureSandboxRecycled(context.TODO(), EnsureFuncArgs{Box: stale, NewStatus: newFailedStatus()})
			require.Error(t, err)
			assert.True(t, apierrors.IsConflict(errors.Unwrap(err)), "expected a conflict, got %v", err)
			stored := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fakeClient.Get(context.TODO(), key, stored))
			assert.True(t, written.Spec.ShutdownTime.Equal(stored.Spec.ShutdownTime), "ShutdownTime moved: %v -> %v", written.Spec.ShutdownTime, stored.Spec.ShutdownTime)
		})
	}
}

func TestResetSandboxForPool(t *testing.T) {
	now := metav1.Now()
	tests := []struct {
		name                  string
		box                   *agentsv1alpha1.Sandbox
		sbs                   *agentsv1alpha1.SandboxSet
		expectError           string
		expectLabels          map[string]string
		expectAnnotations     map[string]string
		expectAutoPausePolicy *agentsv1alpha1.AutoPausePolicy
		expectProbes          []agentsv1alpha1.Probe
	}{
		{
			name: "no updated metadata - clears spec times, restores ownerRef, removes recycle annotation",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup: "true",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					ShutdownTime:       &now,
					PauseTime:          &now,
					PersistentContents: []string{agentsv1alpha1.PersistentContentFilesystem},
				},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Replicas:           1,
					PersistentContents: []string{agentsv1alpha1.PersistentContentIp, agentsv1alpha1.PersistentContentMemory},
				},
			},
		},
		{
			name: "deletes user-specified metadata and fixed claim fields but preserves claim method history",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool:        "test-pool",
						agentsv1alpha1.LabelSandboxIsClaimed:   "true",
						agentsv1alpha1.LabelSandboxClaimName:   "my-claim",
						agentsv1alpha1.LabelSandboxClaimMethod: agentsv1alpha1.ClaimMethodColdStart,
						"user-label":                           "user-value",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:                "true",
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "true",
						agentsv1alpha1.AnnotationLock:                   "some-lock",
						agentsv1alpha1.AnnotationOwner:                  "some-user",
						agentsv1alpha1.AnnotationClaimTime:              "2026-06-17T00:00:00Z",
						agentsv1alpha1.AnnotationInitRuntimeRequest:     "{}",
						agentsv1alpha1.AnnotationRuntimeAccessToken:     "token",
						agentsv1alpha1.AnnotationCSIVolumeConfig:        `{"mountOptionList":[]}`,
						agentsv1alpha1.SandboxAnnotationPriority:        "100",
						identity.AgentKeyTokenRefreshStatus:             `{"accessTokenExpiration":"2026-06-18T00:00:00Z"}`,
						agentsv1alpha1.AnnotationEnvdAccessToken:        "legacy-envd-token",
						agentsv1alpha1.AnnotationEnvdURL:                "http://legacy-envd.example.com",
						agentsv1alpha1.AnnotationRuntimeURL:             "http://runtime.example.com",
						agentsv1alpha1.AnnotationSecurityRules:          `[{"name":"leaked","match":[{"domains":["api.example.com"]}],"actions":{"block":{"statusCode":403}}}]`,
						agentsv1alpha1.AnnotationSecurityProfile:        `{"tcpRules":[{"name":"previous","match":[{"ports":[443]}],"action":"Deny"}]}`,
						agentsv1alpha1.AnnotationE2BNetwork:             `{"network":{"allowOut":["192.0.2.10"]}}`,
						"user-anno":                                     "user-value",
						agentsv1alpha1.AnnotationUpdatedMetadataInClaim: mustMarshal(agentsv1alpha1.UpdatedMetadataInClaim{
							Labels:      []string{"user-label"},
							Annotations: []string{"user-anno"},
						}),
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					ShutdownTime:       &now,
					PauseTime:          &now,
					PersistentContents: []string{agentsv1alpha1.PersistentContentMemory},
					AutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{
						Resume: &agentsv1alpha1.ResumePolicy{
							OnIngressTraffic: &agentsv1alpha1.IngressTrafficRule{
								PauseTimeout: &metav1.Duration{Duration: 300 * time.Second},
							},
						},
					},
				},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			expectLabels: map[string]string{
				agentsv1alpha1.LabelSandboxPool:        "test-pool",
				agentsv1alpha1.LabelSandboxIsClaimed:   agentsv1alpha1.False,
				agentsv1alpha1.LabelSandboxClaimMethod: agentsv1alpha1.ClaimMethodColdStart,
			},
		},
		{
			name: "wake rule combined with probed rule - restores sbs auto-pause policy, drops wake rule",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup: "true",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					ShutdownTime: &now,
					PauseTime:    &now,
					AutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{
						Resume: &agentsv1alpha1.ResumePolicy{
							WhenProbedScheduleTime: &agentsv1alpha1.ProbedScheduleTimeRule{},
							OnIngressTraffic:       &agentsv1alpha1.IngressTrafficRule{},
						},
					},
				},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Replicas: 1,
					AutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{
						Resume: &agentsv1alpha1.ResumePolicy{
							WhenProbedScheduleTime: &agentsv1alpha1.ProbedScheduleTimeRule{},
						},
					},
				},
			},
			expectLabels: map[string]string{
				agentsv1alpha1.LabelSandboxPool:      "test-pool",
				agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.False,
			},
			expectAutoPausePolicy: &agentsv1alpha1.AutoPausePolicy{
				Resume: &agentsv1alpha1.ResumePolicy{
					WhenProbedScheduleTime: &agentsv1alpha1.ProbedScheduleTimeRule{},
				},
			},
		},
		{
			name: "sbs declares probes - overwrites tenant-added probe",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup: "true",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Probes: []agentsv1alpha1.Probe{
						{Name: "tenant-probe"},
					},
				},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{
					Replicas: 1,
					Probes: []agentsv1alpha1.Probe{
						{Name: "template-probe"},
					},
				},
			},
			expectLabels: map[string]string{
				agentsv1alpha1.LabelSandboxPool:      "test-pool",
				agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.False,
			},
			expectProbes: []agentsv1alpha1.Probe{{Name: "template-probe"}},
		},
		{
			name: "sbs has no probes - clears tenant-added probe",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup: "true",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Probes: []agentsv1alpha1.Probe{
						{Name: "tenant-probe"},
					},
				},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			expectLabels: map[string]string{
				agentsv1alpha1.LabelSandboxPool:      "test-pool",
				agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.False,
			},
		},
		{
			name: "invalid updated-metadata-in-claim JSON - returns error",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationUpdatedMetadataInClaim: "invalid-json",
					},
				},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			expectError: "failed to unmarshal updated-metadata-in-claim",
		},
		{
			name: "recycle retires prior delivery ID with crafted cleanup metadata",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxPool: "test-pool",
						agentsv1alpha1.LabelSandboxID:   "short-id",
						"user-label":                    "user-value",
					},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationUpdatedMetadataInClaim: mustMarshal(agentsv1alpha1.UpdatedMetadataInClaim{
							Labels: []string{agentsv1alpha1.LabelSandboxID, "user-label"},
						}),
					},
				},
			},
			sbs: &agentsv1alpha1.SandboxSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pool",
					Namespace: "default",
					UID:       types.UID("test-uid"),
				},
				Spec: agentsv1alpha1.SandboxSetSpec{Replicas: 1},
			},
			expectLabels: map[string]string{
				agentsv1alpha1.LabelSandboxPool:      "test-pool",
				agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.False,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []client.Object{tt.box}
			if tt.sbs != nil {
				objs = append(objs, tt.sbs)
			}
			control, fakeClient := newTestRecycleControl(t, objs, nil, 0, 0)

			err := control.resetSandboxForPool(context.TODO(), tt.box, tt.sbs)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}
			require.NoError(t, err)

			updated := &agentsv1alpha1.Sandbox{}
			err = fakeClient.Get(context.TODO(), types.NamespacedName{Name: tt.box.Name, Namespace: tt.box.Namespace}, updated)
			require.NoError(t, err)

			assert.Nil(t, updated.Spec.ShutdownTime)
			assert.Nil(t, updated.Spec.PauseTime)
			assert.Equal(t, tt.sbs.Spec.PersistentContents, updated.Spec.PersistentContents)
			if len(tt.box.Spec.PersistentContents) > 0 {
				// A later delivery must not mutate the cached pool configuration.
				tt.box.Spec.PersistentContents[0] = "changed-after-recycle"
				assert.Equal(t, updated.Spec.PersistentContents, tt.sbs.Spec.PersistentContents)
			}
			assert.Len(t, updated.OwnerReferences, 1)
			assert.Equal(t, tt.sbs.Name, updated.OwnerReferences[0].Name)
			assert.Equal(t, agentsv1alpha1.False, updated.Labels[agentsv1alpha1.LabelSandboxIsClaimed])
			assert.Empty(t, updated.Labels[agentsv1alpha1.LabelSandboxClaimName])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationCleanup])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationCleanupRetainOnFailure])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationLock])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationOwner])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationClaimTime])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationRuntimeAccessToken])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.SandboxAnnotationPriority])
			assert.Empty(t, updated.Annotations[identity.AgentKeyTokenRefreshStatus])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationEnvdAccessToken])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationEnvdURL])
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationRuntimeURL])
			// Strip the previous tenant's egress policy before returning to the pool.
			assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationSecurityRules)
			assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationSecurityProfile)
			assert.NotContains(t, updated.Annotations, agentsv1alpha1.AnnotationE2BNetwork)
			// The wake rule of the previous delivery must not leak into
			// the pool: the next claim may serve a delivery that never
			// enabled autoResume. Probe-driven rules are template/operator
			// declared and survive; empty parents are pruned.
			assert.False(t, sandboxobservation.WakeOnIngressTrafficEnabled(updated))
			if tt.expectAutoPausePolicy != nil {
				assert.Equal(t, tt.expectAutoPausePolicy, updated.Spec.AutoPausePolicy)
			} else {
				assert.Nil(t, updated.Spec.AutoPausePolicy)
			}
			if tt.expectProbes != nil {
				assert.Equal(t, tt.expectProbes, updated.Spec.Probes)
			} else {
				assert.Nil(t, updated.Spec.Probes)
			}
			assert.Empty(t, updated.Annotations[agentsv1alpha1.AnnotationUpdatedMetadataInClaim])
			if tt.expectLabels != nil {
				assert.Equal(t, tt.expectLabels, updated.Labels)
			}
			if tt.expectAnnotations != nil {
				assert.Equal(t, tt.expectAnnotations, updated.Annotations)
			}
		})
	}
}

func TestResetSandboxForPool_PatchError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxPool: "test-pool",
			},
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationCleanup: "true",
			},
		},
	}
	sbs := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pool",
			Namespace: "default",
			UID:       types.UID("test-uid"),
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(box, sbs).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				return fmt.Errorf("patch denied")
			},
		}).Build()

	control := NewSandboxRecycleControl(fakeClient, record.NewFakeRecorder(10), SandboxRecycleConfig{})

	err := control.resetSandboxForPool(context.TODO(), box, sbs)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to reset sandbox for pool")
	assert.Contains(t, err.Error(), "patch denied")
}

func TestNoopSandboxRecycler(t *testing.T) {
	recycler := &noopSandboxRecycler{}

	err := recycler.Recycle(context.TODO(), &agentsv1alpha1.Sandbox{}, &corev1.Pod{})
	assert.NoError(t, err)

	complete, err := recycler.IsRecycleComplete(context.TODO(), &agentsv1alpha1.Sandbox{}, &corev1.Pod{})
	assert.NoError(t, err)
	assert.True(t, complete)
}

// annotationResetRequest is the annotation key used by MockSandboxRecycler to
// write reset requests on Pods.
const annotationResetRequest = "agents.kruise.io/reset-request"

// ResetRequest is the JSON payload written to the Pod's reset-request annotation.
type ResetRequest struct {
	ResetID     string `json:"resetID"`
	RequestTime string `json:"requestTime"`
}

// ResetResult is the JSON payload in the ResetComplete Pod condition message.
type ResetResult struct {
	ResetID    string `json:"resetID"`
	StartTime  string `json:"startTime"`
	FinishTime string `json:"finishTime"`
	Error      string `json:"error,omitempty"`
}

// MockSandboxRecycler is a mock SandboxRecycler implementation that writes a
// reset-request annotation on the sandbox's Pod and polls a PodCondition for
// completion. It is intended for testing and E2E scenarios where a real
// agent-runtime is not available.
type MockSandboxRecycler struct {
	client client.Client
}

func NewMockSandboxRecycler(c client.Client) SandboxRecycler {
	return &MockSandboxRecycler{client: c}
}

func (r *MockSandboxRecycler) Recycle(ctx context.Context, sandbox *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	request := ResetRequest{
		ResetID:     fmt.Sprintf("%d", sandbox.Status.RecycledCount+1),
		RequestTime: time.Now().UTC().Format(time.RFC3339),
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("failed to marshal reset request: %w", err)
	}

	patch := client.MergeFrom(pod.DeepCopy())
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations[annotationResetRequest] = string(raw)
	if err := r.client.Patch(ctx, pod, patch); err != nil {
		return &RetriableError{Err: fmt.Errorf("failed to patch pod with reset request: %w", err)}
	}
	return nil
}

func (r *MockSandboxRecycler) IsRecycleComplete(_ context.Context, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) (bool, error) {
	cond := utils.GetPodCondition(&pod.Status, PodConditionResetComplete)
	if cond == nil {
		return false, nil
	}

	var result ResetResult
	if err := json.Unmarshal([]byte(cond.Message), &result); err != nil {
		return false, nil
	}

	requestJSON := pod.Annotations[annotationResetRequest]
	if requestJSON == "" {
		return false, nil
	}
	var request ResetRequest
	if err := json.Unmarshal([]byte(requestJSON), &request); err != nil {
		return false, nil
	}

	if result.ResetID != request.ResetID {
		return false, nil
	}

	if cond.Status == corev1.ConditionTrue {
		return true, nil
	}
	return false, fmt.Errorf("reset %s: %s", cond.Reason, result.Error)
}

func newFakeClient(objs ...client.Object) client.Client {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		Build()
}

func TestMockSandboxRecycler_Recycle(t *testing.T) {
	tests := []struct {
		name        string
		sandbox     *agentsv1alpha1.Sandbox
		pod         *corev1.Pod
		expectError string
	}{
		{
			name: "patches pod with reset-request annotation",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sbx-1", Namespace: "default"},
				Status:     agentsv1alpha1.SandboxStatus{RecycledCount: 2},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "sbx-1", Namespace: "default"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []client.Object{tt.pod}
			recycler := NewMockSandboxRecycler(newFakeClient(objs...))

			err := recycler.Recycle(context.TODO(), tt.sandbox, tt.pod)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}
			require.NoError(t, err)

			updated := &corev1.Pod{}
			recyclerImpl := recycler.(*MockSandboxRecycler)
			err = recyclerImpl.client.Get(context.TODO(), client.ObjectKeyFromObject(tt.sandbox), updated)
			require.NoError(t, err)

			raw := updated.Annotations[annotationResetRequest]
			require.NotEmpty(t, raw)

			var req ResetRequest
			require.NoError(t, json.Unmarshal([]byte(raw), &req))
			assert.Equal(t, "3", req.ResetID)
			assert.NotEmpty(t, req.RequestTime)
		})
	}
}

func TestMockSandboxRecycler_IsRecycleComplete(t *testing.T) {
	resetRequest := mustMarshal(ResetRequest{ResetID: "5", RequestTime: "2026-06-11T10:00:00Z"})

	tests := []struct {
		name           string
		pod            *corev1.Pod
		expectComplete bool
		expectError    string
	}{
		{
			name: "no condition - not complete",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sbx-1", Namespace: "default",
					Annotations: map[string]string{annotationResetRequest: resetRequest},
				},
			},
		},
		{
			name: "stale condition with different resetID - not complete",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sbx-1", Namespace: "default",
					Annotations: map[string]string{annotationResetRequest: resetRequest},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   PodConditionResetComplete,
							Status: corev1.ConditionTrue,
							Reason: PodConditionResetReasonSucceeded,
							Message: mustMarshal(ResetResult{
								ResetID: "4", StartTime: "t1", FinishTime: "t2",
							}),
						},
					},
				},
			},
		},
		{
			name: "condition status True with matching resetID - complete",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sbx-1", Namespace: "default",
					Annotations: map[string]string{annotationResetRequest: resetRequest},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   PodConditionResetComplete,
							Status: corev1.ConditionTrue,
							Reason: PodConditionResetReasonSucceeded,
							Message: mustMarshal(ResetResult{
								ResetID: "5", StartTime: "t1", FinishTime: "t2",
							}),
						},
					},
				},
			},
			expectComplete: true,
		},
		{
			name: "condition status False with ResetFailed - returns error",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sbx-1", Namespace: "default",
					Annotations: map[string]string{annotationResetRequest: resetRequest},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   PodConditionResetComplete,
							Status: corev1.ConditionFalse,
							Reason: PodConditionResetReasonFailed,
							Message: mustMarshal(ResetResult{
								ResetID: "5", StartTime: "t1", FinishTime: "t2", Error: "disk full",
							}),
						},
					},
				},
			},
			expectError: "disk full",
		},
		{
			name: "condition status False with ResetTimeout - returns error",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sbx-1", Namespace: "default",
					Annotations: map[string]string{annotationResetRequest: resetRequest},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   PodConditionResetComplete,
							Status: corev1.ConditionFalse,
							Reason: PodConditionResetReasonTimeout,
							Message: mustMarshal(ResetResult{
								ResetID: "5", StartTime: "t1", FinishTime: "t2", Error: "timed out after 30s",
							}),
						},
					},
				},
			},
			expectError: "timed out after 30s",
		},
		{
			name: "invalid condition message JSON - not complete",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sbx-1", Namespace: "default",
					Annotations: map[string]string{annotationResetRequest: resetRequest},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:    PodConditionResetComplete,
							Status:  corev1.ConditionTrue,
							Reason:  PodConditionResetReasonSucceeded,
							Message: "not-valid-json",
						},
					},
				},
			},
		},
		{
			name: "missing reset-request annotation - not complete",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sbx-1", Namespace: "default",
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   PodConditionResetComplete,
							Status: corev1.ConditionTrue,
							Reason: PodConditionResetReasonSucceeded,
							Message: mustMarshal(ResetResult{
								ResetID: "5", StartTime: "t1", FinishTime: "t2",
							}),
						},
					},
				},
			},
		},
		{
			name: "invalid annotation JSON - not complete",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "sbx-1", Namespace: "default",
					Annotations: map[string]string{annotationResetRequest: "bad-json"},
				},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{
						{
							Type:   PodConditionResetComplete,
							Status: corev1.ConditionTrue,
							Reason: PodConditionResetReasonSucceeded,
							Message: mustMarshal(ResetResult{
								ResetID: "5", StartTime: "t1", FinishTime: "t2",
							}),
						},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sbx-1", Namespace: "default"},
			}
			recycler := NewMockSandboxRecycler(newFakeClient())

			complete, err := recycler.IsRecycleComplete(context.TODO(), sandbox, tt.pod)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				assert.False(t, complete)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expectComplete, complete)
		})
	}
}

func mustMarshal(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func TestNewSandboxRecycleControl(t *testing.T) {
	t.Run("nil recycler defaults to noopSandboxRecycler", func(t *testing.T) {
		control := NewSandboxRecycleControl(newFakeClient(), record.NewFakeRecorder(10), SandboxRecycleConfig{})
		require.NotNil(t, control.config.Recycler)
		complete, err := control.config.Recycler.IsRecycleComplete(context.TODO(), nil, nil)
		assert.NoError(t, err)
		assert.True(t, complete)
	})

	t.Run("zero FailureShutdownGrace defaults to 5m", func(t *testing.T) {
		control := NewSandboxRecycleControl(newFakeClient(), record.NewFakeRecorder(10), SandboxRecycleConfig{})
		assert.Equal(t, defaultFailureShutdownGrace, control.config.FailureShutdownGrace)
	})

	t.Run("explicit values are preserved", func(t *testing.T) {
		recycler := &mockSandboxRecycler{}
		control := NewSandboxRecycleControl(newFakeClient(), record.NewFakeRecorder(10), SandboxRecycleConfig{
			Recycler:             recycler,
			Timeout:              30 * time.Second,
			GracePeriod:          5 * time.Second,
			FailureShutdownGrace: 10 * time.Second,
		})
		assert.Equal(t, recycler, control.config.Recycler)
		assert.Equal(t, 30*time.Second, control.config.Timeout)
		assert.Equal(t, 5*time.Second, control.config.GracePeriod)
		assert.Equal(t, 10*time.Second, control.config.FailureShutdownGrace)
	})
}

func TestHandleRecycleFailed(t *testing.T) {
	tests := []struct {
		name               string
		box                *agentsv1alpha1.Sandbox
		err                error
		patchFails         bool
		expectError        string
		expectRequeue      time.Duration
		expectDeleted      bool
		expectShutdownTime bool
		expectCondReason   string
	}{
		{
			name: "annotation not set - delete immediately",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
			},
			err:              fmt.Errorf("some failure"),
			expectDeleted:    true,
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name: "annotation valid duration - ShutdownTime set",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "5m",
					},
				},
			},
			err:                fmt.Errorf("some failure"),
			expectRequeue:      5 * time.Minute,
			expectShutdownTime: true,
			expectCondReason:   agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name: "annotation invalid string - delete immediately",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "not-a-duration",
					},
				},
			},
			err:              fmt.Errorf("some failure"),
			expectDeleted:    true,
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name: "annotation negative duration - delete immediately",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "-5m",
					},
				},
			},
			err:              fmt.Errorf("some failure"),
			expectDeleted:    true,
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name: "annotation zero duration - delete immediately",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "0s",
					},
				},
			},
			err:              fmt.Errorf("some failure"),
			expectDeleted:    true,
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
		{
			name: "timeout error - reason Timeout, sandbox deleted",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
			},
			err:              &recycleTimeoutError{timeout: 30 * time.Second},
			expectDeleted:    true,
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonTimeout,
		},
		{
			name: "patch fails - error returned",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "5m",
					},
				},
			},
			err:              fmt.Errorf("some failure"),
			patchFails:       true,
			expectError:      "failed to set shutdownTime on recycle failure",
			expectCondReason: agentsv1alpha1.SandboxRecyclingReasonFailed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := []client.Object{tt.box}
			var fakeClient client.Client
			if tt.patchFails {
				scheme := runtime.NewScheme()
				_ = clientgoscheme.AddToScheme(scheme)
				_ = agentsv1alpha1.AddToScheme(scheme)
				fakeClient = fake.NewClientBuilder().
					WithScheme(scheme).
					WithObjects(objs...).
					WithInterceptorFuncs(interceptor.Funcs{
						Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
							return fmt.Errorf("patch denied")
						},
					}).Build()
			} else {
				fakeClient = newFakeClient(objs...)
			}

			control := NewSandboxRecycleControl(fakeClient, record.NewFakeRecorder(10), SandboxRecycleConfig{
				Recycler: &noopSandboxRecycler{},
			})

			newStatus := &agentsv1alpha1.SandboxStatus{}
			requeue, err := control.handleRecycleFailed(context.TODO(), tt.box, newStatus, tt.err)

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.expectRequeue, requeue)

			cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionRecycling))
			require.NotNil(t, cond)
			assert.Equal(t, tt.expectCondReason, cond.Reason)

			if tt.expectDeleted {
				getErr := fakeClient.Get(context.TODO(), types.NamespacedName{Name: tt.box.Name, Namespace: tt.box.Namespace}, &agentsv1alpha1.Sandbox{})
				assert.True(t, apierrors.IsNotFound(getErr), "expected sandbox to be deleted")
			}

			if tt.expectShutdownTime {
				assert.NotNil(t, tt.box.Spec.ShutdownTime)
			}
		})
	}
}

func TestHandleRecycleGracePeriod_ResetError(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxPool: "test-pool",
			},
			Annotations: map[string]string{
				agentsv1alpha1.AnnotationUpdatedMetadataInClaim: "invalid-json",
			},
		},
	}
	sbs := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pool",
			Namespace: "default",
			UID:       types.UID("test-uid"),
		},
	}

	control, _ := newTestRecycleControl(t, []client.Object{box, sbs}, nil, 0, 1*time.Second)

	recycleCond := &metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionRecycling),
		Status:             metav1.ConditionFalse,
		Reason:             agentsv1alpha1.SandboxRecyclingReasonCompleted,
		LastTransitionTime: metav1.NewTime(time.Now().Add(-2 * time.Second)),
	}
	newStatus := &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling}
	utils.SetSandboxCondition(newStatus, *recycleCond)

	args := EnsureFuncArgs{Box: box, NewStatus: newStatus}
	requeue, err := control.handleRecycleGracePeriod(context.TODO(), args, recycleCond, sbs)

	require.Error(t, err)
	assert.True(t, IsRetriable(err))
	assert.Contains(t, err.Error(), "failed to unmarshal updated-metadata-in-claim")
	assert.Equal(t, time.Duration(0), requeue)
}

func TestHandleRecycleGracePeriodClearsLifecycleHookState(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxPool: "test-pool",
			},
			Annotations: map[string]string{},
		},
		Spec: agentsv1alpha1.SandboxSpec{Lifecycle: &agentsv1alpha1.SandboxLifecycle{
			PreUpgrade: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"tenant-upgrade"}}},
		}},
	}
	sbs := &agentsv1alpha1.SandboxSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pool",
			Namespace: "default",
			UID:       types.UID("test-uid"),
		},
		Spec: agentsv1alpha1.SandboxSetSpec{
			Lifecycle: &agentsv1alpha1.SandboxLifecycle{
				PrePause: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"pool-pause"}}},
			},
		},
	}

	control, fakeClient := newTestRecycleControl(t, []client.Object{box, sbs}, nil, 0, 0)
	recycleCond := metav1.Condition{
		Type:               string(agentsv1alpha1.SandboxConditionRecycling),
		Status:             metav1.ConditionFalse,
		Reason:             agentsv1alpha1.SandboxRecyclingReasonCompleted,
		LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Second)),
	}
	newStatus := &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling}
	utils.SetSandboxCondition(newStatus, recycleCond)
	utils.SetSandboxCondition(newStatus, metav1.Condition{
		Type:   string(agentsv1alpha1.SandboxConditionPrePauseHook),
		Status: metav1.ConditionTrue,
		Reason: agentsv1alpha1.SandboxLifecycleHookReasonSucceeded,
	})
	utils.SetSandboxCondition(newStatus, metav1.Condition{
		Type:   string(agentsv1alpha1.SandboxConditionPostResumeHook),
		Status: metav1.ConditionFalse,
		Reason: agentsv1alpha1.SandboxLifecycleHookReasonFailed,
	})

	requeue, err := control.handleRecycleGracePeriod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: newStatus}, &recycleCond, sbs)
	require.NoError(t, err)
	assert.Zero(t, requeue)
	assert.Equal(t, agentsv1alpha1.SandboxRunning, newStatus.Phase)
	assert.Nil(t, sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPrePauseHook)))
	assert.Nil(t, sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPostResumeHook)))

	updated := &agentsv1alpha1.Sandbox{}
	require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(box), updated))
	require.NotNil(t, updated.Spec.Lifecycle)
	assert.Equal(t, []string{"pool-pause"}, updated.Spec.Lifecycle.PrePause.Exec.Command)
	assert.Nil(t, updated.Spec.Lifecycle.PreUpgrade)

	updated.Spec.Lifecycle.PrePause.Exec.Command[0] = "mutated"
	assert.Equal(t, []string{"pool-pause"}, sbs.Spec.Lifecycle.PrePause.Exec.Command,
		"recycle must not retain pointers into the SandboxSet cache object")
}

func TestDoRecycle_SandboxSetGetError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.LabelSandboxPool: "test-pool",
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(box).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(_ context.Context, _ client.WithWatch, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
				if _, ok := obj.(*agentsv1alpha1.SandboxSet); ok {
					return fmt.Errorf("get unavailable")
				}
				return nil
			},
		}).Build()

	control := NewSandboxRecycleControl(fakeClient, record.NewFakeRecorder(10), SandboxRecycleConfig{
		Recycler: &noopSandboxRecycler{},
	})

	args := EnsureFuncArgs{
		Box:       box,
		Pod:       &corev1.Pod{},
		NewStatus: &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecycling},
	}

	requeue, err := control.doRecycle(context.TODO(), args)

	require.Error(t, err)
	assert.True(t, IsRetriable(err))
	assert.Contains(t, err.Error(), "failed to get SandboxSet")
	assert.Equal(t, time.Duration(0), requeue)
}

func TestMockSandboxRecycler_Recycle_PatchError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx-1", Namespace: "default"},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(pod).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(_ context.Context, _ client.WithWatch, _ client.Object, _ client.Patch, _ ...client.PatchOption) error {
				return fmt.Errorf("patch denied")
			},
		}).Build()

	recycler := NewMockSandboxRecycler(fakeClient)
	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sbx-1", Namespace: "default"},
	}

	err := recycler.Recycle(context.TODO(), sandbox, pod)

	require.Error(t, err)
	assert.True(t, IsRetriable(err))
	assert.Contains(t, err.Error(), "failed to patch pod with reset request")
}

func TestRecycleTimeoutError(t *testing.T) {
	e := &recycleTimeoutError{timeout: 30 * time.Second}
	assert.Contains(t, e.Error(), "30s")
	assert.Equal(t, agentsv1alpha1.SandboxRecyclingReasonTimeout, e.Reason())
}

func TestRecyclePollingInterval(t *testing.T) {
	control := &SandboxRecycleControl{}

	tests := []struct {
		name      string
		remaining time.Duration
		expected  time.Duration
	}{
		{
			name:      "remaining greater than default interval returns default",
			remaining: 60 * time.Second,
			expected:  defaultRecyclePollingInterval,
		},
		{
			name:      "remaining less than default interval returns remaining",
			remaining: 2 * time.Second,
			expected:  2 * time.Second,
		},
		{
			name:      "remaining zero returns default (no timeout configured)",
			remaining: 0,
			expected:  defaultRecyclePollingInterval,
		},
		{
			name:      "remaining negative returns default (no timeout configured)",
			remaining: -1 * time.Second,
			expected:  defaultRecyclePollingInterval,
		},
		{
			name:      "remaining exactly default interval returns default",
			remaining: defaultRecyclePollingInterval,
			expected:  defaultRecyclePollingInterval,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, control.recyclePollingInterval(tt.remaining))
		})
	}
}

func TestEnsureCSIResetSignal(t *testing.T) {
	origWrite := writeRuntimeFileFunc
	origInterval := csiResetSignalRetryInterval
	t.Cleanup(func() {
		writeRuntimeFileFunc = origWrite
		csiResetSignalRetryInterval = origInterval
	})
	csiResetSignalRetryInterval = time.Millisecond

	sandboxWithCSI := func() *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-sandbox",
				Namespace: "default",
				Annotations: map[string]string{
					agentsv1alpha1.AnnotationCSIVolumeConfig: `[{"mountPath":"/data"}]`,
				},
			},
		}
	}

	tests := []struct {
		name         string
		dir          string
		fileName     string
		box          *agentsv1alpha1.Sandbox
		cancelCtx    bool
		failTimes    int // number of leading write attempts that fail before succeeding
		writeErr     error
		wantCalls    int
		wantFilePath string
		expectError  string
	}{
		{
			name:        "csi mounts but no reset dir configured fails",
			dir:         "",
			box:         sandboxWithCSI(),
			wantCalls:   0,
			expectError: "csi-reset-signal-dir is not configured",
		},
		{
			name: "no csi annotation skips write",
			dir:  "/var/run/csi-reset",
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
			},
			wantCalls: 0,
		},
		{
			name:         "success on first attempt",
			dir:          "/var/run/csi-reset",
			fileName:     "reset",
			box:          sandboxWithCSI(),
			wantCalls:    1,
			wantFilePath: "/var/run/csi-reset/reset",
		},
		{
			name:         "custom file name is used",
			dir:          "/var/run/csi-reset",
			fileName:     "unmount",
			box:          sandboxWithCSI(),
			wantCalls:    1,
			wantFilePath: "/var/run/csi-reset/unmount",
		},
		{
			name:         "success after retries",
			dir:          "/var/run/csi-reset",
			fileName:     "reset",
			box:          sandboxWithCSI(),
			failTimes:    2,
			writeErr:     fmt.Errorf("runtime unavailable"),
			wantCalls:    3,
			wantFilePath: "/var/run/csi-reset/reset",
		},
		{
			name:        "failure after exhausting retries",
			dir:         "/var/run/csi-reset",
			box:         sandboxWithCSI(),
			failTimes:   csiResetSignalMaxRetries,
			writeErr:    fmt.Errorf("runtime unavailable"),
			wantCalls:   csiResetSignalMaxRetries,
			expectError: "runtime unavailable",
		},
		{
			name:        "canceled context returns before writing",
			dir:         "/var/run/csi-reset",
			box:         sandboxWithCSI(),
			cancelCtx:   true,
			wantCalls:   0,
			expectError: "context canceled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int
			var gotPath string
			var gotContent []byte
			writeRuntimeFileFunc = func(_ context.Context, args agentsruntime.WriteFileArgs,
				_ ...agentsruntime.Option) (agentsruntime.WriteFileResult, error) {
				calls++
				gotPath = args.FilePath
				gotContent = args.Content
				if calls <= tt.failTimes {
					return agentsruntime.WriteFileResult{}, tt.writeErr
				}
				return agentsruntime.WriteFileResult{StatusCode: 200}, nil
			}

			ctx := context.Background()
			if tt.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			control := &SandboxRecycleControl{config: SandboxRecycleConfig{CSIResetSignalDir: tt.dir, CSIResetSignalFileName: tt.fileName}}
			err := control.ensureCSIResetSignal(ctx, tt.box)

			assert.Equal(t, tt.wantCalls, calls)
			if tt.wantFilePath != "" {
				assert.Equal(t, tt.wantFilePath, gotPath)
				assert.Empty(t, gotContent, "reset signal file must be an empty marker")
			}
			if tt.expectError == "" {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			}
		})
	}
}
