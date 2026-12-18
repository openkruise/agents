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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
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
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/utils"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
	utilruntime "github.com/openkruise/agents/pkg/utils/runtime"
	"github.com/openkruise/agents/pkg/utils/sidecarutils"
	testutils "github.com/openkruise/agents/test/utils"
)

func defaultCommonSyncStatusFromPod(pod *corev1.Pod, newStatus *agentsv1alpha1.SandboxStatus, syncReadyCondition bool) {
	defaultSyncStatusFromPod(pod, newStatus, syncReadyCondition, classifyStartupFailure)
}

func TestDefaultSyncStatusFromPodReadyTransitionTime(t *testing.T) {
	previousTime := metav1.NewTime(time.Unix(1700000000, 0))
	podTime := metav1.NewTime(time.Unix(1600000000, 0))
	tests := []struct {
		name              string
		previousStatus    metav1.ConditionStatus
		podStatus         corev1.ConditionStatus
		podTransitionTime metav1.Time
		normalizerFailure bool
		wantStatus        metav1.ConditionStatus
		wantMessage       string
		wantTime          metav1.Time // A zero value means the reconciliation time is expected.
	}{
		{
			name:           "zero timestamp on transition to ready",
			previousStatus: metav1.ConditionFalse, podStatus: corev1.ConditionTrue,
			wantStatus: metav1.ConditionTrue,
		},
		{
			name:           "zero timestamp on transition to not ready",
			previousStatus: metav1.ConditionTrue, podStatus: corev1.ConditionFalse,
			wantStatus: metav1.ConditionFalse, wantMessage: "pod not ready",
		},
		{
			name:           "nonzero timestamp on transition to ready is preserved",
			previousStatus: metav1.ConditionFalse, podStatus: corev1.ConditionTrue,
			podTransitionTime: podTime, wantStatus: metav1.ConditionTrue, wantTime: podTime,
		},
		{
			name:           "nonzero timestamp on transition to not ready is preserved",
			previousStatus: metav1.ConditionTrue, podStatus: corev1.ConditionFalse,
			podTransitionTime: podTime, wantStatus: metav1.ConditionFalse,
			wantMessage: "pod not ready", wantTime: podTime,
		},
		{
			name:      "new ready condition with zero pod timestamp",
			podStatus: corev1.ConditionTrue, wantStatus: metav1.ConditionTrue,
		},
		{
			name:      "new ready condition with nonzero pod timestamp",
			podStatus: corev1.ConditionTrue, podTransitionTime: podTime,
			wantStatus: metav1.ConditionTrue, wantTime: podTime,
		},
		{
			name:      "new not ready condition with zero pod timestamp",
			podStatus: corev1.ConditionFalse, wantStatus: metav1.ConditionFalse,
		},
		{
			name:           "unchanged ready status retains original timestamp",
			previousStatus: metav1.ConditionTrue, podStatus: corev1.ConditionTrue,
			wantStatus: metav1.ConditionTrue, wantMessage: "previous message", wantTime: previousTime,
		},
		{
			name:           "unchanged not ready status retains original timestamp",
			previousStatus: metav1.ConditionFalse, podStatus: corev1.ConditionFalse,
			wantStatus: metav1.ConditionFalse, wantMessage: "previous message", wantTime: previousTime,
		},
		{
			name:           "normalizer transition uses reconciliation time",
			previousStatus: metav1.ConditionTrue, podStatus: corev1.ConditionTrue,
			podTransitionTime: podTime, normalizerFailure: true,
			wantStatus: metav1.ConditionFalse, wantMessage: "startup failure",
		},
		{
			name:           "normalizer overrides transition to ready with zero timestamp",
			previousStatus: metav1.ConditionFalse, podStatus: corev1.ConditionTrue,
			normalizerFailure: true, wantStatus: metav1.ConditionFalse, wantMessage: "startup failure",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{Status: corev1.PodStatus{
				Conditions: []corev1.PodCondition{{
					Type: corev1.PodReady, Status: tt.podStatus,
					LastTransitionTime: tt.podTransitionTime, Message: "pod not ready",
				}},
			}}
			status := &agentsv1alpha1.SandboxStatus{}
			if tt.previousStatus != "" {
				status.Conditions = []metav1.Condition{{
					Type: string(agentsv1alpha1.SandboxConditionReady), Status: tt.previousStatus,
					LastTransitionTime: previousTime, Reason: agentsv1alpha1.SandboxReadyReasonPodReady,
					Message: "previous message",
				}}
			}
			var normalize func(*corev1.Pod) (string, string, bool)
			wantReason := agentsv1alpha1.SandboxReadyReasonPodReady
			if tt.normalizerFailure {
				wantReason = agentsv1alpha1.SandboxReadyReasonStartContainerFailed
				normalize = func(*corev1.Pod) (string, string, bool) {
					return agentsv1alpha1.SandboxReadyReasonStartContainerFailed, "startup failure", true
				}
			}

			before := time.Now()
			defaultSyncStatusFromPod(pod, status, true, normalize)
			after := time.Now()

			condition := utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionReady))
			require.NotNil(t, condition)
			assert.Equal(t, tt.wantStatus, condition.Status)
			assert.Equal(t, wantReason, condition.Reason)
			assert.Equal(t, tt.wantMessage, condition.Message)
			if !tt.wantTime.IsZero() {
				assert.Equal(t, tt.wantTime, condition.LastTransitionTime)
			} else {
				require.False(t, condition.LastTransitionTime.IsZero(), "Ready transition timestamp must not be zero")
				assert.False(t, condition.LastTransitionTime.Time.Before(before), "fallback timestamp must be from this reconciliation")
				assert.False(t, condition.LastTransitionTime.Time.After(after), "fallback timestamp must not be in the future")
			}
		})
	}
}

func TestEnsureSandboxRunningDeferredFirstReady(t *testing.T) {
	for _, claimed := range []bool{false, true} {
		t.Run(fmt.Sprintf("claimed=%t", claimed), func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{Spec: agentsv1alpha1.SandboxSpec{StartupMode: agentsv1alpha1.StartupModeDeferred}}
			if claimed {
				box.Labels = map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True}
				box.Annotations = map[string]string{agentsv1alpha1.AnnotationInitRuntimeRequest: `{"skipInit":true}`}
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod-uid"}, Status: corev1.PodStatus{
				Phase: corev1.PodRunning, PodIP: "127.0.0.1",
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			}}
			status := &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxPending}
			control := &commonControl{syncStatusFromPod: defaultCommonSyncStatusFromPod}
			_, err := control.EnsureSandboxRunning(t.Context(), EnsureFuncArgs{Box: box, Pod: pod, NewStatus: status})
			require.NoError(t, err)
			assert.Equal(t, agentsv1alpha1.SandboxRunning, status.Phase)
			assert.Equal(t, pod.UID, status.PodInfo.PodUID)
			assert.Equal(t, pod.Status.PodIP, status.PodInfo.PodIP)
			assert.Equal(t, !claimed, utils.IsSandboxReady(&agentsv1alpha1.Sandbox{Status: *status}))
		})
	}
}

func TestCommonControl_EnsureSandboxRunning(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name        string
		args        EnsureFuncArgs
		podExist    bool
		wantErr     bool
		wantRequeue time.Duration
		setupRL     func(rl *RateLimiter) // optional: pre-populate rate limiter
		featureGate bool
	}{
		{
			name: "pod does not exist, should create",
			args: EnsureFuncArgs{
				Pod: nil,
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Spec: agentsv1alpha1.SandboxSpec{
						EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
							Template: &corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{
										{
											Name:  "test-container",
											Image: "nginx:latest",
										},
									},
								},
							},
						},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			podExist: false,
			wantErr:  false,
		},
		{
			name: "pod exists but not running",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodPending,
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			podExist: true,
			wantErr:  false,
		},
		{
			name: "pod is running",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:               corev1.PodReady,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: metav1.Now(),
							},
						},
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			podExist: true,
			wantErr:  false,
		},
		{
			name: "pod is running and owned by current sandbox",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: agentsv1alpha1.SchemeGroupVersion.String(),
								Kind:       "Sandbox",
								Name:       "test-sandbox",
								UID:        "current-uid",
							},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
						UID:       "current-uid",
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			podExist: true,
			wantErr:  false,
		},
		{
			name: "pod is running but owned by previous sandbox generation, should stay pending",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
						OwnerReferences: []metav1.OwnerReference{
							{
								APIVersion: agentsv1alpha1.SchemeGroupVersion.String(),
								Kind:       "Sandbox",
								Name:       "test-sandbox",
								UID:        "old-uid",
							},
						},
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
						UID:       "current-uid",
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPending,
				},
			},
			podExist: true,
			wantErr:  false,
		},
		{
			name:        "feature gate enabled, threshold exceeded, normal sandbox rate-limited",
			featureGate: true,
			setupRL: func(rl *RateLimiter) {
				// pre-fill track to exceed threshold
				oldThreshold := prioritySandboxThreshold
				prioritySandboxThreshold = 0
				t.Cleanup(func() { prioritySandboxThreshold = oldThreshold })
				rl.highPrioritySandboxTrack["ns/hp1"] = &SandboxTrack{Namespace: "ns", Name: "hp1"}
			},
			args: EnsureFuncArgs{
				Pod: nil,
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "normal-sandbox",
						Namespace:         "default",
						CreationTimestamp: metav1.Now(), // within maxCreateSandboxDelay
					},
					Spec: agentsv1alpha1.SandboxSpec{
						EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
							Template: &corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{{Name: "c", Image: "nginx"}},
								},
							},
						},
					},
					Status: agentsv1alpha1.SandboxStatus{
						Phase: agentsv1alpha1.SandboxPending,
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			podExist:    false,
			wantErr:     false,
			wantRequeue: 3 * time.Second,
		},
		{
			name:        "feature gate enabled, high-priority sandbox bypasses rate limit",
			featureGate: true,
			setupRL: func(rl *RateLimiter) {
				oldThreshold := prioritySandboxThreshold
				prioritySandboxThreshold = 0
				t.Cleanup(func() { prioritySandboxThreshold = oldThreshold })
				rl.highPrioritySandboxTrack["ns/hp1"] = &SandboxTrack{Namespace: "ns", Name: "hp1"}
			},
			args: EnsureFuncArgs{
				Pod: nil,
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "high-sandbox",
						Namespace: "default",
						Annotations: map[string]string{
							agentsv1alpha1.SandboxAnnotationPriority: "1",
						},
					},
					Spec: agentsv1alpha1.SandboxSpec{
						EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
							Template: &corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{{Name: "c", Image: "nginx"}},
								},
							},
						},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			podExist:    false,
			wantErr:     false,
			wantRequeue: 0,
		},
		{
			name:        "feature gate disabled, no rate limiting even when threshold exceeded",
			featureGate: false,
			setupRL: func(rl *RateLimiter) {
				oldThreshold := prioritySandboxThreshold
				prioritySandboxThreshold = 0
				t.Cleanup(func() { prioritySandboxThreshold = oldThreshold })
				rl.highPrioritySandboxTrack["ns/hp1"] = &SandboxTrack{Namespace: "ns", Name: "hp1"}
			},
			args: EnsureFuncArgs{
				Pod: nil,
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "normal-sandbox",
						Namespace: "default",
					},
					Spec: agentsv1alpha1.SandboxSpec{
						EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
							Template: &corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{{Name: "c", Image: "nginx"}},
								},
							},
						},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			podExist:    false,
			wantErr:     false,
			wantRequeue: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// feature gate setup
			if tt.featureGate {
				_ = utilfeature.DefaultMutableFeatureGate.Set("SandboxCreatePodRateLimitGate=true")
				t.Cleanup(func() {
					_ = utilfeature.DefaultMutableFeatureGate.Set("SandboxCreatePodRateLimitGate=false")
				})
			}

			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			rl := NewRateLimiter()
			if tt.setupRL != nil {
				tt.setupRL(rl)
			}
			control := &commonControl{
				Client:               fakeClient,
				recorder:             record.NewFakeRecorder(10),
				inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
				rateLimiter:          rl,
				podControl:           NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox),
				syncStatusFromPod:    defaultCommonSyncStatusFromPod,
			}

			requeue, err := control.EnsureSandboxRunning(context.TODO(), tt.args)
			if (err != nil) != tt.wantErr {
				t.Errorf("EnsureSandboxRunning() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if requeue != tt.wantRequeue {
				t.Errorf("EnsureSandboxRunning() requeue = %v, want %v", requeue, tt.wantRequeue)
			}

			// Verify that pod was created if it didn't exist and not rate-limited
			if !tt.podExist && tt.args.Pod == nil && tt.wantRequeue == 0 {
				pod := &corev1.Pod{}
				err := fakeClient.Get(context.TODO(), types.NamespacedName{Name: tt.args.Box.Name, Namespace: tt.args.Box.Namespace}, pod)
				if err != nil {
					t.Errorf("Expected pod to be created, but it wasn't: %v", err)
				}
			}

			// If pod is running, verify status was updated
			if tt.args.Pod != nil && tt.args.Pod.Status.Phase == corev1.PodRunning {
				if _, stale := StaleSandboxPodOwner(tt.args.Pod, tt.args.Box); stale {
					// A stale pod must not be adopted: phase stays Pending.
					if tt.args.NewStatus.Phase != agentsv1alpha1.SandboxPending {
						t.Errorf("Expected sandbox phase to stay Pending for stale pod, got %v", tt.args.NewStatus.Phase)
					}
					return
				}
				if tt.args.NewStatus.Phase != agentsv1alpha1.SandboxRunning {
					t.Errorf("Expected sandbox phase to be Running, got %v", tt.args.NewStatus.Phase)
				}
			}
		})
	}
}

func TestCommonControl_EnsureSandboxUpdated(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name    string
		args    EnsureFuncArgs
		wantErr bool
	}{
		{
			name: "pod does not exist, should set failed phase",
			args: EnsureFuncArgs{
				Pod: nil,
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			wantErr: false,
		},
		{
			name: "pod exists, should update status fields",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Spec: corev1.PodSpec{
						NodeName: "node-1",
					},
					Status: corev1.PodStatus{
						PodIP: "10.0.0.1",
						Conditions: []corev1.PodCondition{
							{
								Type:               corev1.PodReady,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: metav1.Now(),
							},
						},
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Spec: agentsv1alpha1.SandboxSpec{
						EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
							Template: &corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									NodeName: "node-1",
								},
							},
						},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "pod exists and start failed, should update status fields",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Spec: corev1.PodSpec{
						NodeName: "node-1",
					},
					Status: corev1.PodStatus{
						PodIP: "10.0.0.1",
						Conditions: []corev1.PodCondition{
							{
								Type:               corev1.PodReady,
								Status:             corev1.ConditionFalse,
								LastTransitionTime: metav1.Now(),
							},
						},
						ContainerStatuses: []corev1.ContainerStatus{
							{
								Name: "test-container",
								State: corev1.ContainerState{
									Waiting: &corev1.ContainerStateWaiting{
										Reason:  "CrashLoopBackOff",
										Message: "back-off 5m0s restarting failed",
									},
								},
								Ready:        false,
								RestartCount: 0,
								Image:        "nginx:latest",
								ImageID:      "docker-pullable://nginx@sha256:...",
								ContainerID:  "docker://abc123",
							},
						},
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Spec: agentsv1alpha1.SandboxSpec{
						EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
							Template: &corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									NodeName: "node-1",
								},
							},
						},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
							Reason:             agentsv1alpha1.SandboxReadyReasonStartContainerFailed,
							Message:            "back-off 5m0s restarting failed",
						},
					},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := fake.NewClientBuilder().WithScheme(scheme).Build()
			// EnsureProbe resolves the pod's node to pick the probe delivery
			// mechanism, so the node the table places the pod on must exist.
			require.NoError(t, fc.Create(context.TODO(), realNode("node-1")))
			if tt.args.Pod != nil {
				err := fc.Create(context.TODO(), tt.args.Pod)
				if err != nil {
					t.Fatalf("create pod failed: %s", err.Error())
				}
			}
			control := &commonControl{
				Client:               fc,
				recorder:             record.NewFakeRecorder(10),
				inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fc, inplaceupdate.DefaultGeneratePatchBodyFunc),
				podControl:           NewPodControl(fc, record.NewFakeRecorder(10), GeneratePodFromSandbox),
				probeManager:         NewPodProbeManager(fc, record.NewFakeRecorder(10)),
				syncStatusFromPod:    defaultCommonSyncStatusFromPod,
			}

			_, err := control.EnsureSandboxUpdated(context.TODO(), tt.args)
			if (err != nil) != tt.wantErr {
				t.Errorf("EnsureSandboxUpdated() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if tt.args.Pod == nil {
				if tt.args.NewStatus.Phase != agentsv1alpha1.SandboxFailed {
					t.Errorf("Expected sandbox phase to be Failed, got %v", tt.args.NewStatus.Phase)
				}
				if tt.args.NewStatus.Message != "Sandbox Pod Not Found" {
					t.Errorf("Expected message 'Sandbox Pod Not Found', got %v", tt.args.NewStatus.Message)
				}
			} else {
				if tt.args.NewStatus.NodeName != tt.args.Pod.Spec.NodeName {
					t.Errorf("Expected NodeName to be %s, got %s", tt.args.Pod.Spec.NodeName, tt.args.NewStatus.NodeName)
				}
				if tt.args.NewStatus.SandboxIp != tt.args.Pod.Status.PodIP {
					t.Errorf("Expected SandboxIp to be %s, got %s", tt.args.Pod.Status.PodIP, tt.args.NewStatus.SandboxIp)
				}
				if tt.args.NewStatus.PodInfo.PodIP != tt.args.Pod.Status.PodIP {
					t.Errorf("Expected PodInfo.PodIP to be %s, got %s", tt.args.Pod.Status.PodIP, tt.args.NewStatus.PodInfo.PodIP)
				}
				if tt.args.NewStatus.PodInfo.NodeName != tt.args.Pod.Spec.NodeName {
					t.Errorf("Expected PodInfo.NodeName to be %s, got %s", tt.args.Pod.Spec.NodeName, tt.args.NewStatus.PodInfo.NodeName)
				}
			}
		})
	}
}

func TestCommonControl_EnsureSandboxUpdated_InitializePath(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()

	readyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			UID:       "pod-uid-1",
		},
		Spec: corev1.PodSpec{NodeName: "node-1"},
		Status: corev1.PodStatus{
			PodIP: "10.0.0.1",
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: now},
			},
		},
	}

	notReadyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			UID:       "pod-uid-1",
		},
		Spec: corev1.PodSpec{NodeName: "node-1"},
		Status: corev1.PodStatus{
			PodIP: "10.0.0.1",
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: now},
			},
		},
	}

	baseSandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
	}

	pendingInitConditions := []metav1.Condition{
		{
			Type:               string(agentsv1alpha1.SandboxConditionReady),
			Status:             metav1.ConditionFalse,
			LastTransitionTime: now,
			Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
		},
		{
			Type:               string(agentsv1alpha1.RuntimeInitialized),
			Status:             metav1.ConditionFalse,
			LastTransitionTime: now,
			Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
			Message:            "Waiting for pod ready before initialization",
		},
	}

	tests := []struct {
		name           string
		pod            *corev1.Pod
		initializer    SandboxInitializer
		conditions     []metav1.Condition
		expectError    string
		expectReady    metav1.ConditionStatus
		expectInitDone bool
	}{
		{
			name:           "pod not ready, init pending, returns nil and waits",
			pod:            notReadyPod,
			initializer:    &mockSandboxInitializer{},
			conditions:     pendingInitConditions,
			expectReady:    metav1.ConditionFalse,
			expectInitDone: false,
		},
		{
			name:           "pod ready, init pending, initialize succeeds, sets Ready=True",
			pod:            readyPod,
			initializer:    &mockSandboxInitializer{},
			conditions:     pendingInitConditions,
			expectReady:    metav1.ConditionTrue,
			expectInitDone: true,
		},
		{
			name:        "pod ready, init pending, initialize fails, returns error",
			pod:         readyPod,
			initializer: &mockSandboxInitializer{err: fmt.Errorf("runtime init failed")},
			conditions:  pendingInitConditions,
			expectError: "runtime init failed",
		},
		{
			name:        "pod ready, init failed, retries initialize and succeeds",
			pod:         readyPod,
			initializer: &mockSandboxInitializer{},
			conditions: []metav1.Condition{
				{
					Type:               string(agentsv1alpha1.SandboxConditionReady),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: now,
					Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
				},
				{
					Type:               string(agentsv1alpha1.RuntimeInitialized),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: now,
					Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonFailed,
					Message:            "Runtime initialization failed: previous error",
				},
			},
			expectReady:    metav1.ConditionTrue,
			expectInitDone: true,
		},
		{
			name:        "no RuntimeInitialized condition, skips init block entirely",
			pod:         readyPod,
			initializer: &mockSandboxInitializer{},
			conditions: []metav1.Condition{
				{
					Type:               string(agentsv1alpha1.SandboxConditionReady),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: now,
					Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
				},
			},
			expectReady:    metav1.ConditionTrue,
			expectInitDone: false,
		},
		{
			name:        "RuntimeInitialized already True, skips init block",
			pod:         readyPod,
			initializer: &mockSandboxInitializer{},
			conditions: []metav1.Condition{
				{
					Type:               string(agentsv1alpha1.SandboxConditionReady),
					Status:             metav1.ConditionFalse,
					LastTransitionTime: now,
					Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
				},
				{
					Type:               string(agentsv1alpha1.RuntimeInitialized),
					Status:             metav1.ConditionTrue,
					LastTransitionTime: now,
					Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded,
				},
			},
			expectReady:    metav1.ConditionTrue,
			expectInitDone: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := fake.NewClientBuilder().WithScheme(scheme).Build()
			// EnsureProbe resolves the pod's node to pick the probe delivery
			// mechanism, so the node the table places the pod on must exist.
			require.NoError(t, fc.Create(context.TODO(), realNode("node-1")))
			control := &commonControl{
				Client:               fc,
				recorder:             record.NewFakeRecorder(10),
				inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fc, inplaceupdate.DefaultGeneratePatchBodyFunc),
				initializer:          tt.initializer,
				podControl:           NewPodControl(fc, record.NewFakeRecorder(10), GeneratePodFromSandbox),
				probeManager:         NewPodProbeManager(fc, record.NewFakeRecorder(10)),
				syncStatusFromPod:    defaultCommonSyncStatusFromPod,
			}

			newStatus := &agentsv1alpha1.SandboxStatus{
				Phase:      agentsv1alpha1.SandboxRunning,
				Conditions: append([]metav1.Condition{}, tt.conditions...),
			}

			_, err := control.EnsureSandboxUpdated(context.TODO(), EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       baseSandbox.DeepCopy(),
				NewStatus: newStatus,
			})

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}
			require.NoError(t, err)

			readyCond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionReady))
			require.NotNil(t, readyCond, "expected Ready condition to exist")
			if readyCond.Status != tt.expectReady {
				t.Errorf("expected Ready=%s, got %s", tt.expectReady, readyCond.Status)
			}

			if tt.expectInitDone {
				initCond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
				require.NotNil(t, initCond, "expected RuntimeInitialized condition to exist")
			}

			// Verify Initialize was called exactly when expected
			mock := tt.initializer.(*mockSandboxInitializer)
			if tt.expectInitDone {
				assert.Equal(t, 1, mock.called, "Initialize should have been called once")
			} else {
				assert.Equal(t, 0, mock.called, "Initialize should not have been called")
			}
		})
	}
}

func TestCommonControl_EnsureSandboxPaused(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name      string
		args      EnsureFuncArgs
		podExists bool
		wantErr   bool
	}{
		{
			name: "pod does not exist, should mark paused",
			args: EnsureFuncArgs{
				Pod: nil,
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-sandbox",
						Namespace:  "default",
						Finalizers: []string{SandboxFinalizer},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					// preparePausedPhase initializes Paused condition with Pending
					// and sets Ready to False before EnsureSandboxPaused is called.
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
						{
							Type:               string(agentsv1alpha1.SandboxConditionPaused),
							Status:             metav1.ConditionFalse,
							Reason:             agentsv1alpha1.SandboxPausedReasonPending,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			},
			podExists: false,
			wantErr:   false,
		},
		{
			name: "pod exists but being deleted, should wait",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "test-sandbox",
						Namespace:         "default",
						UID:               types.UID("pod-uid"),
						DeletionTimestamp: &metav1.Time{Time: metav1.Now().Time},
						Finalizers:        []string{"fake"},
						OwnerReferences: []metav1.OwnerReference{{
							APIVersion:         agentsv1alpha1.SchemeGroupVersion.String(),
							Kind:               agentsv1alpha1.SandboxControllerKind.Kind,
							Name:               "test-sandbox",
							UID:                types.UID("sandbox-uid"),
							Controller:         ptr.To(true),
							BlockOwnerDeletion: ptr.To(true),
						}},
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-sandbox",
						Namespace:  "default",
						UID:        types.UID("sandbox-uid"),
						Finalizers: []string{SandboxFinalizer},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
						{
							Type:               string(agentsv1alpha1.SandboxConditionPaused),
							Status:             metav1.ConditionFalse,
							Reason:             agentsv1alpha1.SandboxPausedReasonPending,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			},
			podExists: true,
			wantErr:   false,
		},
		{
			name: "pod exists, should delete it",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
						UID:       types.UID("pod-uid"),
						OwnerReferences: []metav1.OwnerReference{{
							APIVersion:         agentsv1alpha1.SchemeGroupVersion.String(),
							Kind:               agentsv1alpha1.SandboxControllerKind.Kind,
							Name:               "test-sandbox",
							UID:                types.UID("sandbox-uid"),
							Controller:         ptr.To(true),
							BlockOwnerDeletion: ptr.To(true),
						}},
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-sandbox",
						Namespace:  "default",
						UID:        types.UID("sandbox-uid"),
						Finalizers: []string{SandboxFinalizer},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
						{
							Type:               string(agentsv1alpha1.SandboxConditionPaused),
							Status:             metav1.ConditionFalse,
							Reason:             agentsv1alpha1.SandboxPausedReasonPending,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			},
			podExists: true,
			wantErr:   false,
		},
		{
			name: "re-pause after resume, finalizer already present, no Paused condition",
			args: EnsureFuncArgs{
				Pod: nil,
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-sandbox",
						Namespace:  "default",
						Finalizers: []string{SandboxFinalizer},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					// preparePausedPhase initializes Paused condition with Pending
					// and sets Ready to False before EnsureSandboxPaused is called.
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: metav1.Now(),
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
						{
							Type:               string(agentsv1alpha1.SandboxConditionPaused),
							Status:             metav1.ConditionFalse,
							Reason:             agentsv1alpha1.SandboxPausedReasonPending,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			},
			podExists: false,
			wantErr:   false,
		},
		{
			name: "re-reconcile during pausing, finalizer already present, Paused condition exists",
			args: EnsureFuncArgs{
				Pod: nil,
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-sandbox",
						Namespace:  "default",
						Finalizers: []string{SandboxFinalizer},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					// Paused condition exists with Status=False — pausing in progress.
					// The cond != nil branch should NOT attempt to add the finalizer.
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionPaused),
							Status:             metav1.ConditionFalse,
							Reason:             agentsv1alpha1.SandboxPausedReasonPending,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			},
			podExists: false,
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{tt.args.Box}
			if tt.args.Pod != nil {
				objects = append(objects, tt.args.Pod)
			}

			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			control := &commonControl{
				Client:               fc,
				recorder:             record.NewFakeRecorder(10),
				inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fc, inplaceupdate.DefaultGeneratePatchBodyFunc),
				podControl:           NewPodControl(fc, record.NewFakeRecorder(10), GeneratePodFromSandbox),
				syncStatusFromPod:    defaultCommonSyncStatusFromPod,
				checkpointControl:    NewCheckpointControl(fc, record.NewFakeRecorder(10)),
			}

			err := control.EnsureSandboxPaused(context.TODO(), tt.args)
			if (err != nil) != tt.wantErr {
				t.Errorf("EnsureSandboxPaused() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			// Verify finalizer is present (added by preparePausedPhase before EnsureSandboxPaused)
			if !tt.wantErr {
				updatedBox := &agentsv1alpha1.Sandbox{}
				if getErr := fc.Get(context.TODO(), types.NamespacedName{Name: tt.args.Box.Name, Namespace: tt.args.Box.Namespace}, updatedBox); getErr != nil {
					t.Fatalf("Failed to get updated sandbox: %v", getErr)
				}
				if !controllerutil.ContainsFinalizer(updatedBox, SandboxFinalizer) {
					t.Errorf("Expected finalizer %q to be added to sandbox", SandboxFinalizer)
				}
			}

			// Verify pod was deleted if it existed initially
			if tt.podExists && tt.args.Pod != nil && tt.args.Pod.DeletionTimestamp == nil {
				pod := &corev1.Pod{}
				err := fc.Get(context.TODO(), types.NamespacedName{Name: tt.args.Pod.Name, Namespace: tt.args.Pod.Namespace}, pod)
				if err == nil && pod.DeletionTimestamp.IsZero() {
					t.Errorf("Expected pod to be deleted, but it still exists")
				}
			}
		})
	}
}

func TestCommonControl_EnsureSandboxResumed(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()
	tests := []struct {
		name           string
		args           EnsureFuncArgs
		podExist       bool
		wantErr        bool
		expectError    string
		initializer    SandboxInitializer // nil defaults to &defaultSandboxInitializer{}
		expectedStatus *agentsv1alpha1.SandboxStatus
	}{
		{
			name: "pod does not exist, should create",
			args: EnsureFuncArgs{
				Pod: nil,
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Spec: agentsv1alpha1.SandboxSpec{
						EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
							Template: &corev1.PodTemplateSpec{
								Spec: corev1.PodSpec{
									Containers: []corev1.Container{
										{
											Name:  "test-container",
											Image: "nginx:latest",
										},
									},
								},
							},
						},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxResuming,
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: now,
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
					},
				},
			},
			podExist: false,
			wantErr:  false,
			expectedStatus: &agentsv1alpha1.SandboxStatus{
				Phase:   agentsv1alpha1.SandboxResuming,
				PodInfo: agentsv1alpha1.PodInfo{Name: "test-sandbox"},
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionReady),
						Status:             metav1.ConditionFalse,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
					},
				},
			},
		},
		{
			name: "pod exists but not running",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodPending,
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxResuming,
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: now,
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
					},
				},
			},
			podExist: true,
			wantErr:  false,
			expectedStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxResuming,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionReady),
						Status:             metav1.ConditionFalse,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
					},
				},
			},
		},
		{
			name: "pod is running and ready, transitions to Running with RuntimeInitialized=Pending",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:               corev1.PodReady,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: now,
							},
						},
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxResuming,
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: now,
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
						{
							Type:               string(agentsv1alpha1.SandboxConditionResumed),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: now,
							Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
						},
					},
				},
			},
			podExist: true,
			wantErr:  false,
			expectedStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				PodInfo: agentsv1alpha1.PodInfo{
					// Recorded from the Pod. For a controller-created Pod this is the
					// Sandbox name, which is why PodNameFor falls back to it.
					Name: "test-sandbox",
				},
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionReady),
						Status:             metav1.ConditionFalse,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
					},
					{
						Type:               string(agentsv1alpha1.SandboxConditionResumed),
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxResumeReasonResumePod,
					},
					{
						Type:               string(agentsv1alpha1.RuntimeInitialized),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
						Message:            "Waiting for pod ready before initialization",
						LastTransitionTime: now,
					},
				},
			},
		},
		{
			name: "pod is running and ready, initializer not called during resume",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
						UID:       "pod-uid-123",
					},
					Spec: corev1.PodSpec{
						NodeName: "node-1",
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						PodIP: "10.0.0.5",
						Conditions: []corev1.PodCondition{
							{
								Type:               corev1.PodReady,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: now,
							},
						},
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxResuming,
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: now,
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
						{
							Type:               string(agentsv1alpha1.SandboxConditionResumed),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: now,
							Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
						},
					},
				},
			},
			podExist:    true,
			wantErr:     false,
			initializer: &mockSandboxInitializer{err: fmt.Errorf("runtime re-init failed")},
			expectedStatus: &agentsv1alpha1.SandboxStatus{
				Phase:     agentsv1alpha1.SandboxRunning,
				NodeName:  "node-1",
				SandboxIp: "10.0.0.5",
				PodInfo: agentsv1alpha1.PodInfo{
					Name:     "test-sandbox",
					PodIP:    "10.0.0.5",
					NodeName: "node-1",
					PodUID:   "pod-uid-123",
				},
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionReady),
						Status:             metav1.ConditionFalse,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
					},
					{
						Type:               string(agentsv1alpha1.SandboxConditionResumed),
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxResumeReasonResumePod,
					},
					{
						Type:               string(agentsv1alpha1.RuntimeInitialized),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
						Message:            "Waiting for pod ready before initialization",
						LastTransitionTime: now,
					},
				},
			},
		},
		{
			name: "pod is running but not ready, transitions to Running",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{
							{
								Type:               corev1.PodReady,
								Status:             corev1.ConditionFalse,
								LastTransitionTime: now,
							},
						},
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxResuming,
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: now,
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
						{
							Type:               string(agentsv1alpha1.SandboxConditionResumed),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: now,
							Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
						},
					},
				},
			},
			podExist: true,
			wantErr:  false,
			expectedStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				PodInfo: agentsv1alpha1.PodInfo{
					// Recorded from the Pod. For a controller-created Pod this is the
					// Sandbox name, which is why PodNameFor falls back to it.
					Name: "test-sandbox",
				},
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionReady),
						Status:             metav1.ConditionFalse,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
					},
					{
						Type:               string(agentsv1alpha1.SandboxConditionResumed),
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxResumeReasonResumePod,
					},
					{
						Type:               string(agentsv1alpha1.RuntimeInitialized),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
						Message:            "Waiting for pod ready before initialization",
						LastTransitionTime: now,
					},
				},
			},
		},
		{
			name: "pod is running with resumed condition, sets Resumed=True",
			args: EnsureFuncArgs{
				Pod: &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
						UID:       "pod-uid-456",
					},
					Spec: corev1.PodSpec{
						NodeName: "node-2",
					},
					Status: corev1.PodStatus{
						Phase: corev1.PodRunning,
						PodIP: "10.0.0.10",
						Conditions: []corev1.PodCondition{
							{
								Type:               corev1.PodReady,
								Status:             corev1.ConditionTrue,
								LastTransitionTime: now,
							},
						},
					},
				},
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxResuming,
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionReady),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: now,
							Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
						},
						{
							Type:               string(agentsv1alpha1.SandboxConditionResumed),
							Status:             metav1.ConditionFalse,
							LastTransitionTime: now,
							Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
						},
					},
				},
			},
			podExist: true,
			wantErr:  false,
			expectedStatus: &agentsv1alpha1.SandboxStatus{
				Phase:     agentsv1alpha1.SandboxRunning,
				NodeName:  "node-2",
				SandboxIp: "10.0.0.10",
				PodInfo: agentsv1alpha1.PodInfo{
					Name:     "test-sandbox",
					PodIP:    "10.0.0.10",
					NodeName: "node-2",
					PodUID:   "pod-uid-456",
				},
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionReady),
						Status:             metav1.ConditionFalse,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
					},
					{
						Type:               string(agentsv1alpha1.SandboxConditionResumed),
						Status:             metav1.ConditionTrue,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxResumeReasonResumePod,
					},
					{
						Type:               string(agentsv1alpha1.RuntimeInitialized),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonPending,
						Message:            "Waiting for pod ready before initialization",
						LastTransitionTime: now,
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := fake.NewClientBuilder().WithScheme(scheme).Build()
			init := tt.initializer
			if init == nil {
				init = &defaultSandboxInitializer{recorder: record.NewFakeRecorder(10)}
			}
			control := &commonControl{
				Client:               fc,
				recorder:             record.NewFakeRecorder(10),
				inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fc, inplaceupdate.DefaultGeneratePatchBodyFunc),
				initializer:          init,
				checkpointControl:    NewCheckpointControl(fc, record.NewFakeRecorder(10)),
				podControl:           NewPodControl(fc, record.NewFakeRecorder(10), GeneratePodFromSandbox),
				syncStatusFromPod:    defaultCommonSyncStatusFromPod,
			}

			err := control.EnsureSandboxResumed(context.TODO(), tt.args)
			if (err != nil) != tt.wantErr {
				t.Errorf("EnsureSandboxResumed() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			}

			// Verify that pod was created if it didn't exist
			if !tt.podExist && tt.args.Pod == nil {
				pod := &corev1.Pod{}
				err := fc.Get(context.TODO(), types.NamespacedName{Name: tt.args.Box.Name, Namespace: tt.args.Box.Namespace}, pod)
				if err != nil {
					t.Errorf("Expected pod to be created, but it wasn't: %v", err)
				}
			}

			if !reflect.DeepEqual(tt.args.NewStatus, tt.expectedStatus) {
				// Normalize LastTransitionTime for conditions set via metav1.Now() inside the function
				// (e.g., PostResumeInit) to avoid nanosecond-level mismatch with test's `now`.
				for i := range tt.args.NewStatus.Conditions {
					for j := range tt.expectedStatus.Conditions {
						if tt.args.NewStatus.Conditions[i].Type == tt.expectedStatus.Conditions[j].Type {
							tt.expectedStatus.Conditions[j].LastTransitionTime = tt.args.NewStatus.Conditions[i].LastTransitionTime
						}
					}
				}
				if !reflect.DeepEqual(tt.args.NewStatus, tt.expectedStatus) {
					t.Errorf("Expected sandbox(%s), got(%s)", utils.DumpJson(tt.expectedStatus), utils.DumpJson(tt.args.NewStatus))
				}
			}
		})
	}
}

func TestCommonControl_EnsureSandboxTerminated(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	const (
		sandboxUID = types.UID("sandbox-uid")
		podUID     = types.UID("pod-uid")
	)
	ownedPod := func() *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-sandbox",
				Namespace: "default",
				UID:       podUID,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion:         agentsv1alpha1.SchemeGroupVersion.String(),
					Kind:               agentsv1alpha1.SandboxControllerKind.Kind,
					Name:               "test-sandbox",
					UID:                sandboxUID,
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				}},
			},
		}
	}

	tests := []struct {
		name            string
		args            EnsureFuncArgs
		podExists       bool
		wantErr         bool
		wantDeleteCalls int
		wantDeleteUID   types.UID
		wantFinalizer   bool
	}{
		{
			name: "pod does not exist, should remove finalizer",
			args: EnsureFuncArgs{
				Pod: nil,
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-sandbox",
						Namespace:  "default",
						Finalizers: []string{SandboxFinalizer},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			podExists: false,
			wantErr:   false,
		},
		{
			name: "pod exists but being deleted, should wait",
			args: EnsureFuncArgs{
				Pod: func() *corev1.Pod {
					p := ownedPod()
					p.DeletionTimestamp = &metav1.Time{Time: metav1.Now().Time}
					p.Finalizers = []string{"fake"}
					return p
				}(),
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-sandbox",
						Namespace: "default",
						UID:       sandboxUID,
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			podExists: true,
			wantErr:   false,
		},
		{
			name: "pod exists, should delete it with pod UID precondition",
			args: EnsureFuncArgs{
				Pod: ownedPod(),
				Box: &agentsv1alpha1.Sandbox{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "test-sandbox",
						Namespace:  "default",
						UID:        sandboxUID,
						Finalizers: []string{SandboxFinalizer},
					},
				},
				NewStatus: &agentsv1alpha1.SandboxStatus{},
			},
			podExists:       true,
			wantErr:         false,
			wantDeleteCalls: 1,
			wantDeleteUID:   podUID,
			wantFinalizer:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deleteCalls := 0
			var deleteUID *types.UID
			objects := []client.Object{}
			if tt.args.Box != nil {
				objects = append(objects, tt.args.Box)
			}
			if tt.args.Pod != nil {
				objects = append(objects, tt.args.Pod)
			}

			fc := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deleteCalls++
						var deleteOpts client.DeleteOptions
						for _, opt := range opts {
							opt.ApplyToDelete(&deleteOpts)
						}
						deleteUID = nil
						if deleteOpts.Preconditions != nil {
							deleteUID = deleteOpts.Preconditions.UID
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
			control := &commonControl{
				Client:               fc,
				recorder:             record.NewFakeRecorder(10),
				inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fc, inplaceupdate.DefaultGeneratePatchBodyFunc),
				podControl:           NewPodControl(fc, record.NewFakeRecorder(10), GeneratePodFromSandbox),
				syncStatusFromPod:    defaultCommonSyncStatusFromPod,
			}

			err := control.EnsureSandboxTerminated(context.TODO(), tt.args)
			if (err != nil) != tt.wantErr {
				t.Errorf("EnsureSandboxTerminated() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if deleteCalls != tt.wantDeleteCalls {
				t.Errorf("Delete calls = %d, want %d", deleteCalls, tt.wantDeleteCalls)
			}
			if tt.wantDeleteUID != "" && (deleteUID == nil || *deleteUID != tt.wantDeleteUID) {
				t.Errorf("Delete precondition UID = %v, want %s", deleteUID, tt.wantDeleteUID)
			}

			// Verify pod was deleted if it existed initially and wasn't already being deleted
			if tt.podExists && tt.args.Pod != nil && tt.args.Pod.DeletionTimestamp == nil {
				pod := &corev1.Pod{}
				err := fc.Get(context.TODO(), types.NamespacedName{Name: tt.args.Pod.Name, Namespace: tt.args.Pod.Namespace}, pod)
				if err == nil && pod.DeletionTimestamp.IsZero() {
					t.Errorf("Expected pod to be deleted, but it still exists")
				}
			}

			if tt.args.Box != nil {
				updated := &agentsv1alpha1.Sandbox{}
				if getErr := fc.Get(context.TODO(), types.NamespacedName{Name: tt.args.Box.Name, Namespace: tt.args.Box.Namespace}, updated); getErr != nil {
					t.Fatalf("Failed to get sandbox: %v", getErr)
				}
				if got := controllerutil.ContainsFinalizer(updated, SandboxFinalizer); got != tt.wantFinalizer {
					t.Errorf("ContainsFinalizer = %v, want %v", got, tt.wantFinalizer)
				}
			}
		})
	}
}

func TestPodControl_CreatePod(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	cli := fake.NewClientBuilder().WithScheme(scheme).Build()
	control := NewPodControl(cli, record.NewFakeRecorder(10), GeneratePodFromSandbox)

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels:      map[string]string{"app": "test"},
						Annotations: map[string]string{"annotation": "value"},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test-container",
								Image: "nginx:latest",
							},
						},
					},
				},
			},
		},
	}

	status := &agentsv1alpha1.SandboxStatus{
		UpdateRevision: "rev1",
	}

	pod, err := control.CreatePod(context.TODO(), CreatePodArgs{Box: sandbox, NewStatus: status})
	if err != nil {
		t.Fatalf("CreatePod() error = %v", err)
	}

	if pod.Name != sandbox.Name {
		t.Errorf("Expected pod name %s, got %s", sandbox.Name, pod.Name)
	}
	if pod.Namespace != sandbox.Namespace {
		t.Errorf("Expected pod namespace %s, got %s", sandbox.Namespace, pod.Namespace)
	}
	if pod.Labels[agentsv1alpha1.PodLabelTemplateHash] != status.UpdateRevision {
		t.Errorf("Expected pod label %s to be %s, got %s", agentsv1alpha1.PodLabelTemplateHash, status.UpdateRevision, pod.Labels[agentsv1alpha1.PodLabelTemplateHash])
	}
	if pod.Annotations[utils.PodAnnotationCreatedBy] != utils.CreatedBySandbox {
		t.Errorf("Expected pod annotation %s to be %s, got %s", utils.PodAnnotationCreatedBy, utils.CreatedBySandbox, pod.Annotations[utils.PodAnnotationCreatedBy])
	}
	if pod.Labels[utils.PodLabelCreatedBy] != utils.CreatedBySandbox {
		t.Errorf("Expected pod label %s to be %s, got %s", utils.PodLabelCreatedBy, utils.CreatedBySandbox, pod.Labels[utils.PodLabelCreatedBy])
	}

	sandboxWithPVC := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox-with-pvc",
			Namespace: "default",
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Labels:      map[string]string{"app": "test"},
						Annotations: map[string]string{"annotation": "value"},
					},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test-container",
								Image: "nginx:latest",
								VolumeMounts: []corev1.VolumeMount{
									{
										Name:      "www",
										MountPath: "/var/www",
									},
								},
							},
						},
					},
				},
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "www",
						},
						Spec: corev1.PersistentVolumeClaimSpec{
							AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
							Resources: corev1.VolumeResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceStorage: resource.MustParse("1Gi"),
								},
							},
						},
					},
				},
			},
		},
	}

	podWithPVC, err := control.CreatePod(context.TODO(), CreatePodArgs{Box: sandboxWithPVC, NewStatus: status})
	if err != nil {
		t.Fatalf("CreatePod() with PVC error = %v", err)
	}

	expectedPVCName, err := GeneratePVCName("www", "test-sandbox-with-pvc")
	if err != nil {
		t.Fatalf("GeneratePVCName() error = %v", err)
	}

	if len(podWithPVC.Spec.Volumes) != 1 {
		t.Errorf("Expected 1 volume, got %d", len(podWithPVC.Spec.Volumes))
	} else {
		volume := podWithPVC.Spec.Volumes[0]
		if volume.Name != "www" {
			t.Errorf("Expected volume name to be 'www', got %s", volume.Name)
		}
		if volume.VolumeSource.PersistentVolumeClaim == nil {
			t.Error("Expected volume source to be PersistentVolumeClaim")
		} else if volume.VolumeSource.PersistentVolumeClaim.ClaimName != expectedPVCName {
			t.Errorf("Expected PVC claim name to be %s, got %s", expectedPVCName, volume.VolumeSource.PersistentVolumeClaim.ClaimName)
		}
	}

	if len(podWithPVC.Spec.Containers) != 1 {
		t.Errorf("Expected 1 container, got %d", len(podWithPVC.Spec.Containers))
	} else {
		container := podWithPVC.Spec.Containers[0]
		if len(container.VolumeMounts) != 1 {
			t.Errorf("Expected 1 volume mount, got %d", len(container.VolumeMounts))
		} else {
			volumeMount := container.VolumeMounts[0]
			if volumeMount.Name != "www" {
				t.Errorf("Expected volume mount name to be 'www', got %s", volumeMount.Name)
			}
			if volumeMount.MountPath != "/var/www" {
				t.Errorf("Expected volume mount path to be '/var/www', got %s", volumeMount.MountPath)
			}
		}
	}
}

func TestPodControl_CreatePod_WithCheckpointDelta(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name             string
		delta            *runtime.RawExtension
		expectLabels     map[string]string
		claimClone       bool
		ensureRunning    bool
		pending          bool
		isResume         bool
		checkpointID     string
		sourceDelta      string
		wantWarning      bool
		phase            agentsv1alpha1.SandboxPhase
		missingSource    bool
		noCheckpointName bool
		noClaimMethod    bool
		mutateSource     func(*agentsv1alpha1.Checkpoint)
		wantErr          bool
		wantError        string
	}{
		{name: "nil delta - no patch applied"},
		{
			name:         "valid delta - patches pod",
			delta:        &runtime.RawExtension{Raw: []byte(`{"metadata":{"labels":{"checkpoint":"restored"}}}`)},
			expectLabels: map[string]string{"checkpoint": "restored"},
		},
		{
			name:        "invalid delta - logs warning but continues",
			delta:       &runtime.RawExtension{Raw: []byte(`{invalid json`)},
			wantWarning: true,
		},
		{name: "initial clone allows both deltas to be empty", claimClone: true, ensureRunning: true, checkpointID: "claim-snapshot"},
		{name: "Pod creation does not revalidate the template name or configuration differences", claimClone: true, ensureRunning: true, checkpointID: "claim-snapshot", mutateSource: func(cp *agentsv1alpha1.Checkpoint) {
			cp.Status.SandboxTemplateName = "different-baseline"
			cp.Status.SandboxTemplateDelta.Raw = []byte(`{"templatePatch":[],"configurationPatch":{}}`)
		}},
		{name: "do not create Pod when the source has not succeeded", claimClone: true, ensureRunning: true, wantErr: true, wantError: "has not succeeded", mutateSource: func(cp *agentsv1alpha1.Checkpoint) {
			cp.Status.Phase = agentsv1alpha1.CheckpointPending
		}},
		{name: "do not create Pod when the source is deleting", claimClone: true, ensureRunning: true, wantErr: true, wantError: "is deleting", mutateSource: func(cp *agentsv1alpha1.Checkpoint) {
			cp.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			cp.Finalizers = []string{"test/finalizer"}
		}},
		{name: "do not create Pod when the source has no snapshot ID", claimClone: true, ensureRunning: true, wantErr: true, wantError: "no remote snapshot data", mutateSource: func(cp *agentsv1alpha1.Checkpoint) {
			cp.Status.CheckpointId = ""
		}},
		{name: "do not create Pod when the source contains only podInfo", claimClone: true, ensureRunning: true, wantErr: true, wantError: "no remote snapshot data", mutateSource: func(cp *agentsv1alpha1.Checkpoint) {
			cp.Spec.PersistentContents = []string{agentsv1alpha1.CheckpointPersistentContentPodInfo}
			cp.Status.CheckpointId = ""
		}},
		{
			name:       "EnsureSandboxRunning reads and passes the source Pod patch",
			claimClone: true, ensureRunning: true, checkpointID: "claim-snapshot",
			sourceDelta:  `{"metadata":{"labels":{"checkpoint":"claim-source"}}}`,
			expectLabels: map[string]string{"checkpoint": "claim-source"},
		},
		{
			name:       "initial clone still allows creation with an invalid Pod patch",
			claimClone: true, ensureRunning: true, checkpointID: "claim-snapshot", sourceDelta: `{"spec":{"containers":"invalid"}}`, wantWarning: true,
		},
		{
			name:       "subsequent resume uses its own Pod patch and preserves the current image and env",
			claimClone: true, isResume: true, checkpointID: "own-snapshot",
			delta:        &runtime.RawExtension{Raw: []byte(`{"metadata":{"labels":{"checkpoint":"own"}},"spec":{"containers":[{"name":"main","resources":{"requests":{"cpu":"500m"}}}]}}`)},
			expectLabels: map[string]string{"checkpoint": "own"},
		},
		{name: "subsequent rebuild without a patch does not read the Claim source", claimClone: true},
		{name: "CreatePod does not read the Claim source even in Pending phase", claimClone: true, pending: true},
		{name: "EnsureSandboxRunning still reads the source outside Pending phase", claimClone: true, ensureRunning: true, phase: agentsv1alpha1.SandboxRunning, checkpointID: "claim-snapshot", sourceDelta: `{"metadata":{"labels":{"checkpoint":"claim-source"}}}`, expectLabels: map[string]string{"checkpoint": "claim-source"}},
		{name: "EnsureSandboxRunning without checkpoint-name does not read the source", claimClone: true, ensureRunning: true, noCheckpointName: true, missingSource: true},
		{name: "EnsureSandboxRunning does not read the source for a non-checkpoint Claim", claimClone: true, ensureRunning: true, noClaimMethod: true, missingSource: true},
		{name: "EnsureSandboxRunning returns an error when the source is missing", claimClone: true, ensureRunning: true, missingSource: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := record.NewFakeRecorder(10)
			builder := fake.NewClientBuilder().WithScheme(scheme)
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "new-sandbox-uid"},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "main", Image: "nginx:latest", Env: []corev1.EnvVar{{Name: "CURRENT", Value: "value"}}}},
						}},
					},
				},
			}
			status := &agentsv1alpha1.SandboxStatus{UpdateRevision: "rev1"}
			if tt.claimClone {
				sandbox.Annotations = map[string]string{
					agentsv1alpha1.AnnotationSandboxTemplate: "baseline",
					agentsv1alpha1.AnnotationCheckpointName:  "source-checkpoint",
				}
				sandbox.Labels = map[string]string{
					agentsv1alpha1.LabelSandboxClaimName:   "claim",
					agentsv1alpha1.LabelSandboxClaimMethod: agentsv1alpha1.ClaimMethodCheckpoint,
				}
				if tt.ensureRunning {
					status.Phase = agentsv1alpha1.SandboxPending
					if !tt.missingSource {
						cp := &agentsv1alpha1.Checkpoint{
							ObjectMeta: metav1.ObjectMeta{Name: "source-checkpoint", Namespace: sandbox.Namespace},
							Status:     agentsv1alpha1.CheckpointStatus{Phase: agentsv1alpha1.CheckpointSucceeded, CheckpointId: "claim-snapshot"},
						}
						if tt.sourceDelta != "" {
							cp.Status.PodTemplateDelta.Raw = []byte(tt.sourceDelta)
						}
						if tt.mutateSource != nil {
							tt.mutateSource(cp)
						}
						builder = builder.WithObjects(cp)
					}
				} else {
					status.Phase = agentsv1alpha1.SandboxRunning
				}
			}
			if tt.pending {
				status.Phase = agentsv1alpha1.SandboxPending
			}
			if tt.phase != "" {
				status.Phase = tt.phase
			}
			if tt.noCheckpointName {
				delete(sandbox.Annotations, agentsv1alpha1.AnnotationCheckpointName)
			}
			if tt.noClaimMethod {
				delete(sandbox.Labels, agentsv1alpha1.LabelSandboxClaimMethod)
			}
			if tt.ensureRunning {
				sandbox.Status.Phase = agentsv1alpha1.SandboxRunning
			}
			t.Cleanup(func() { ScaleExpectation.DeleteExpectations(GetControllerKey(sandbox)) })
			cli := builder.WithObjects(sandbox).Build()
			control := NewPodControl(cli, recorder, GeneratePodFromSandbox)
			control.SetCheckpointIDAnnotationKey("test/checkpoint-id")
			before := sandbox.Spec.DeepCopy()
			var pod *corev1.Pod
			var err error
			if tt.ensureRunning {
				common := &commonControl{Client: cli, recorder: recorder, rateLimiter: NewRateLimiter(), podControl: control}
				_, err = common.EnsureSandboxRunning(t.Context(), EnsureFuncArgs{Box: sandbox, NewStatus: status})
				if tt.wantErr {
					if tt.missingSource {
						require.ErrorContains(t, err, "get clone checkpoint source-checkpoint")
						assert.True(t, apierrors.IsNotFound(err))
					} else {
						require.ErrorContains(t, err, tt.wantError)
					}
					assert.True(t, apierrors.IsNotFound(cli.Get(t.Context(), client.ObjectKeyFromObject(sandbox), &corev1.Pod{})))
					assert.Equal(t, *before, sandbox.Spec)
					return
				}
				require.NoError(t, err)
				pod = &corev1.Pod{}
				require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(sandbox), pod))
			} else {
				pod, err = control.CreatePod(t.Context(), CreatePodArgs{
					Box: sandbox, NewStatus: status, PodTemplateDelta: tt.delta,
					IsResume: tt.isResume, CheckpointID: tt.checkpointID,
				})
				require.NoError(t, err)
			}
			assert.Nil(t, utils.GetSandboxCondition(status, string(agentsv1alpha1.RuntimeInitialized)))
			for k, v := range tt.expectLabels {
				assert.Equal(t, v, pod.Labels[k])
			}
			assert.Equal(t, "nginx:latest", pod.Spec.Containers[0].Image)
			assert.Equal(t, before.Template.Spec.Containers[0].Env, pod.Spec.Containers[0].Env)
			assert.Equal(t, tt.checkpointID, pod.Annotations["test/checkpoint-id"])
			assert.NotContains(t, pod.Annotations, agentsv1alpha1.AnnotationRestoreFrom)
			assert.NotContains(t, pod.Annotations, agentsv1alpha1.AnnotationCheckpointName)
			assert.Equal(t, *before, sandbox.Spec, "Pod creation must not overwrite the current Sandbox configuration")
			stored := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(context.Background(), client.ObjectKeyFromObject(sandbox), stored))
			assert.Equal(t, *before, stored.Spec)
			if tt.wantWarning {
				select {
				case event := <-recorder.Events:
					assert.Contains(t, event, "CheckpointApplyFailed")
				default:
					t.Fatal("an invalid Pod patch must emit a Warning event")
				}
			}
		})
	}
}

func TestPodControl_CreatePod_GenerateError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	generateErr := func(_ context.Context, _ PodGenerateArgs) (*corev1.Pod, error) {
		return nil, fmt.Errorf("generate failed")
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).Build()
	control := NewPodControl(cli, record.NewFakeRecorder(10), generateErr)

	_, err := control.CreatePod(context.TODO(), CreatePodArgs{
		Box: &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
		},
		NewStatus: &agentsv1alpha1.SandboxStatus{UpdateRevision: "rev1"},
	})
	if err == nil || err.Error() != "generate failed" {
		t.Fatalf("expected generate failed error, got %v", err)
	}
}

func TestPodControl_CreatePod_AlreadyExists(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: types.UID("sandbox-uid-001")},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "main", Image: "nginx:latest"}},
					},
				},
			},
		},
	}
	existingPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "test-sandbox",
			Namespace:       "default",
			UID:             types.UID("existing-pod-uid"),
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sandbox, sandboxControllerKind)},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Image: "nginx:latest"}},
		},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(existingPod).Build()
	control := NewPodControl(cli, record.NewFakeRecorder(10), GeneratePodFromSandbox)

	newStatus := &agentsv1alpha1.SandboxStatus{UpdateRevision: "rev1"}
	pod, err := control.CreatePod(context.TODO(), CreatePodArgs{
		Box:       sandbox,
		NewStatus: newStatus,
	})
	if err != nil {
		t.Fatalf("CreatePod() should succeed on AlreadyExists, got error = %v", err)
	}
	if pod == nil {
		t.Fatal("expected non-nil pod")
	}
	assert.Equal(t, existingPod.Name, pod.Name)
	assert.Equal(t, existingPod.Name, newStatus.PodInfo.Name)
}

func TestCommonControl_handleInplaceUpdateSandbox(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	control := &commonControl{
		Client:   fake.NewClientBuilder().WithScheme(scheme).Build(),
		recorder: record.NewFakeRecorder(10),
	}
	control.inplaceUpdateControl = inplaceupdate.NewInPlaceUpdateControl(control.Client, inplaceupdate.DefaultGeneratePatchBodyFunc)
	control.podControl = NewPodControl(control.Client, record.NewFakeRecorder(10), GeneratePodFromSandbox)

	// Test case 1: Pod doesn't have template hash label
	sandbox1 := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test-container",
								Image: "nginx:latest",
							},
						},
					},
				},
			},
		},
	}

	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels:    map[string]string{}, // No template hash label
		},
	}

	args1 := EnsureFuncArgs{
		Pod:       pod1,
		Box:       sandbox1,
		NewStatus: &agentsv1alpha1.SandboxStatus{},
	}

	done, err := control.handleInplaceUpdateSandbox(context.TODO(), args1)
	if err != nil {
		t.Fatalf("handleInplaceUpdateSandbox() error = %v", err)
	}
	if !done {
		t.Errorf("Expected done to be true when pod doesn't have template hash label")
	}

	// Test case 2: Hash mismatch
	sandbox2 := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Annotations: map[string]string{
				agentsv1alpha1.SandboxHashImmutablePart: "different-hash",
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test-container",
								Image: "nginx:latest",
							},
						},
					},
				},
			},
		},
	}

	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels:    map[string]string{agentsv1alpha1.PodLabelTemplateHash: "old-revision"},
		},
	}

	args2 := EnsureFuncArgs{
		Pod:       pod2,
		Box:       sandbox2,
		NewStatus: &agentsv1alpha1.SandboxStatus{UpdateRevision: "new-revision"},
	}

	done, err = control.handleInplaceUpdateSandbox(context.TODO(), args2)
	if err != nil {
		t.Fatalf("handleInplaceUpdateSandbox() error = %v", err)
	}
	if !done {
		t.Errorf("Expected done to be true when hash mismatch occurs")
	}

	// Test case 3: Revision consistent and inplace update completed
	sandbox3 := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Annotations: map[string]string{
				agentsv1alpha1.SandboxHashImmutablePart: "same-hash",
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "test-container",
								Image: "nginx:latest",
							},
						},
					},
				},
			},
		},
	}

	pod3 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels:    map[string]string{agentsv1alpha1.PodLabelTemplateHash: "same-revision"},
		},
	}

	args3 := EnsureFuncArgs{
		Pod:       pod3,
		Box:       sandbox3,
		NewStatus: &agentsv1alpha1.SandboxStatus{UpdateRevision: "same-revision"},
	}

	done, err = control.handleInplaceUpdateSandbox(context.TODO(), args3)
	if err != nil {
		t.Fatalf("handleInplaceUpdateSandbox() error = %v", err)
	}
	if !done {
		t.Errorf("Expected done to be true when revision is consistent and inplace update is completed")
	}
}

func TestPodControl_CreatePod_WithSidecarInjection(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name                    string
		sandbox                 *agentsv1alpha1.Sandbox
		configMap               *corev1.ConfigMap
		featureGateEnabled      bool
		expectInitContainers    int
		expectContainers        int
		expectMainContainerEnvs int
		expectMainVolumeMounts  int
		expectVolumes           int
		expectRuntimeSidecar    bool // expect runtime-sidecar in InitContainers
		expectCSISidecar        bool // expect csi-sidecar in InitContainers
	}{
		{
			name: "no injection - no annotations",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "main", Image: "nginx"},
								},
							},
						},
					},
				},
			},
			configMap:               nil,
			featureGateEnabled:      true,
			expectInitContainers:    0,
			expectContainers:        1,
			expectMainContainerEnvs: 0,
			expectMainVolumeMounts:  0,
			expectVolumes:           0,
			expectRuntimeSidecar:    false,
			expectCSISidecar:        false,
		},
		{
			name: "runtime injection only",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
					},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "main", Image: "nginx"},
								},
							},
						},
					},
				},
			},
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sidecarutils.SandboxInjectionConfigName,
					Namespace: utils.DefaultSandboxDeployNamespace,
				},
				Data: map[string]string{
					sidecarutils.KEY_RUNTIME_INJECTION_CONFIG: `{
						"mainContainer": {
							"name": "",
							"env": [
								{"name": "RUNTIME_ENV", "value": "test"},
								{"name": "DEBUG", "value": "true"}
							],
							"volumeMounts": []
						},
						"csiSidecar": [{
							"name": "runtime-sidecar",
							"image": "runtime:v1"
						}],
						"volume": []
					}`,
				},
			},
			featureGateEnabled:      true,
			expectInitContainers:    1,
			expectContainers:        1,
			expectMainContainerEnvs: 2,
			expectMainVolumeMounts:  0,
			expectVolumes:           0,
			expectRuntimeSidecar:    true,
			expectCSISidecar:        false,
		},
		{
			name: "csi injection only",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "main", Image: "nginx"},
								},
							},
						},
					},
				},
			},
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sidecarutils.SandboxInjectionConfigName,
					Namespace: utils.DefaultSandboxDeployNamespace,
				},
				Data: map[string]string{
					sidecarutils.KEY_CSI_INJECTION_CONFIG: `{
						"mainContainer": {
							"name": "",
							"env": [],
							"volumeMounts": [
								{"name": "csi-volume", "mountPath": "/mnt/csi"},
								{"name": "data-volume", "mountPath": "/data"}
							]
						},
						"csiSidecar": [{
							"name": "csi-sidecar",
							"image": "csi:v1"
						}],
						"volume": [
							{"name": "csi-volume", "emptyDir": {}},
							{"name": "data-volume", "emptyDir": {}}
						]
					}`,
				},
			},
			featureGateEnabled:      true,
			expectInitContainers:    1, // CSI sidecar is injected to InitContainers
			expectContainers:        1, // only main container
			expectMainContainerEnvs: 0,
			expectMainVolumeMounts:  2,
			expectVolumes:           2,
			expectRuntimeSidecar:    false,
			expectCSISidecar:        true,
		},
		{
			name: "both runtime and csi injection",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Runtimes: []agentsv1alpha1.RuntimeConfig{
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectAgentRuntime,
						},
						{
							Name: agentsv1alpha1.RuntimeConfigForInjectCsiMount,
						},
					},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "main", Image: "nginx"},
								},
							},
						},
					},
				},
			},
			configMap: &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      sidecarutils.SandboxInjectionConfigName,
					Namespace: utils.DefaultSandboxDeployNamespace,
				},
				Data: map[string]string{
					sidecarutils.KEY_RUNTIME_INJECTION_CONFIG: `{
						"mainContainer": {
							"name": "",
							"env": [{"name": "RUNTIME", "value": "enabled"}],
							"volumeMounts": []
						},
						"csiSidecar": [{
							"name": "runtime-sidecar",
							"image": "runtime:v1"
						}],
						"volume": []
					}`,
					sidecarutils.KEY_CSI_INJECTION_CONFIG: `{
						"mainContainer": {
							"name": "",
							"env": [],
							"volumeMounts": [{"name": "csi-vol", "mountPath": "/csi"}]
						},
						"csiSidecar": [{
							"name": "csi-sidecar",
							"image": "csi:v1"
						}],
						"volume": [{"name": "csi-vol", "emptyDir": {}}]
					}`,
				},
			},
			featureGateEnabled:      true,
			expectInitContainers:    2, // runtime-sidecar + csi-sidecar both injected to InitContainers
			expectContainers:        1, // only main container
			expectMainContainerEnvs: 1,
			expectMainVolumeMounts:  1,
			expectVolumes:           1,
			expectRuntimeSidecar:    true,
			expectCSISidecar:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Feature gate setup
			if tt.featureGateEnabled {
				_ = utilfeature.DefaultMutableFeatureGate.Set("SandboxCreatePodInjectConfigGate=true")
				t.Cleanup(func() {
					_ = utilfeature.DefaultMutableFeatureGate.Set("SandboxCreatePodInjectConfigGate=false")
				})
			} else {
				_ = utilfeature.DefaultMutableFeatureGate.Set("SandboxCreatePodInjectConfigGate=false")
			}

			// Build client with configmap if needed
			objs := []client.Object{tt.sandbox}
			if tt.configMap != nil {
				objs = append(objs, tt.configMap)
			}

			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
			control := NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox)

			newStatus := &agentsv1alpha1.SandboxStatus{
				UpdateRevision: "test-revision",
			}

			// Call CreatePod
			pod, err := control.CreatePod(context.TODO(), CreatePodArgs{Box: tt.sandbox, NewStatus: newStatus})
			if err != nil {
				t.Fatalf("CreatePod() unexpected error: %v", err)
			}

			// Verify InitContainers
			if len(pod.Spec.InitContainers) != tt.expectInitContainers {
				t.Errorf("expected %d InitContainers, got %d", tt.expectInitContainers, len(pod.Spec.InitContainers))
			}

			// Verify Containers
			if len(pod.Spec.Containers) != tt.expectContainers {
				t.Errorf("expected %d Containers, got %d", tt.expectContainers, len(pod.Spec.Containers))
			}

			// Find main container
			var mainContainer *corev1.Container
			for i := range pod.Spec.Containers {
				if pod.Spec.Containers[i].Name == "main" {
					mainContainer = &pod.Spec.Containers[i]
					break
				}
			}

			if mainContainer == nil {
				t.Fatal("main container not found")
			}

			// Verify main container envs
			if len(mainContainer.Env) != tt.expectMainContainerEnvs {
				t.Errorf("expected %d envs in main container, got %d", tt.expectMainContainerEnvs, len(mainContainer.Env))
			}

			// Verify main container volume mounts
			if len(mainContainer.VolumeMounts) != tt.expectMainVolumeMounts {
				t.Errorf("expected %d volume mounts in main container, got %d", tt.expectMainVolumeMounts, len(mainContainer.VolumeMounts))
			}

			// Verify volumes
			if len(pod.Spec.Volumes) != tt.expectVolumes {
				t.Errorf("expected %d volumes, got %d", tt.expectVolumes, len(pod.Spec.Volumes))
			}

			// Verify runtime sidecar in InitContainers
			if tt.expectRuntimeSidecar {
				runtimeFound := false
				for _, ic := range pod.Spec.InitContainers {
					if ic.Name == "runtime-sidecar" {
						runtimeFound = true
						break
					}
				}
				if !runtimeFound {
					t.Error("runtime sidecar not found in InitContainers")
				}
			}

			// Verify csi sidecar in InitContainers
			if tt.expectCSISidecar {
				csiFound := false
				for _, ic := range pod.Spec.InitContainers {
					if ic.Name == "csi-sidecar" {
						csiFound = true
						break
					}
				}
				if !csiFound {
					t.Error("csi sidecar not found in InitContainers")
				}
			}
		})
	}
}

func TestNewCommonControl(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	recorder := record.NewFakeRecorder(10)
	rl := NewRateLimiter()
	hooks := NewLifecycleHookManager(2, nil, recorder)

	control := NewCommonControl(SandboxControlArgs{
		Client:         fakeClient,
		Recorder:       recorder,
		RateLimiter:    rl,
		LifecycleHooks: hooks,
	})
	if control == nil {
		t.Fatal("NewCommonControl returned nil")
	}

	// Verify it implements SandboxControl interface
	var _ SandboxControl = control
	assert.Same(t, hooks, control.(*commonControl).lifecycleHooks)

	// Verify internal fields by calling methods (smoke test)
	args := EnsureFuncArgs{
		Pod: nil,
		Box: &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-sandbox",
				Namespace: "default",
			},
			Spec: agentsv1alpha1.SandboxSpec{
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{
								{Name: "test", Image: "nginx"},
							},
						},
					},
				},
			},
		},
		NewStatus: &agentsv1alpha1.SandboxStatus{},
	}

	// EnsureSandboxUpdated with nil pod should set Failed phase
	_, err := control.EnsureSandboxUpdated(context.TODO(), args)
	if err != nil {
		t.Errorf("EnsureSandboxUpdated() unexpected error: %v", err)
	}
	if args.NewStatus.Phase != agentsv1alpha1.SandboxFailed {
		t.Errorf("Expected phase Failed, got %s", args.NewStatus.Phase)
	}
}

func TestDeferredStartupStartsInplaceUpdateBeforeDelivery(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default",
		Labels:      map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True},
		Annotations: map[string]string{agentsv1alpha1.AnnotationInitRuntimeRequest: `{"skipInit":true}`}},
		Spec: agentsv1alpha1.SandboxSpec{StartupMode: agentsv1alpha1.StartupModeDeferred, EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
			Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v2"}}}},
		}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: "pod-uid",
		Labels: map[string]string{agentsv1alpha1.PodLabelTemplateHash: "old-revision"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2",
			Conditions:        []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "main", Image: "app:v1", ImageID: "old-image-id"}},
		}}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	control := &commonControl{Client: cli, recorder: record.NewFakeRecorder(10), syncStatusFromPod: defaultCommonSyncStatusFromPod,
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(cli, inplaceupdate.DefaultGeneratePatchBodyFunc)}
	newStatus := &agentsv1alpha1.SandboxStatus{UpdateRevision: "target-revision"}
	_, err := control.EnsureSandboxUpdated(t.Context(), EnsureFuncArgs{Box: box, Pod: pod, NewStatus: newStatus})
	require.NoError(t, err)
	updated := &corev1.Pod{}
	require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(pod), updated))
	assert.Equal(t, "app:v2", updated.Spec.Containers[0].Image)
	assert.Equal(t, "target-revision", updated.Labels[agentsv1alpha1.PodLabelTemplateHash])
	assert.Equal(t, agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdating,
		utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionInplaceUpdate)).Reason)
	assert.False(t, utils.IsSandboxReady(&agentsv1alpha1.Sandbox{Status: *newStatus}))
}

func TestCommonControl_EnsureSandboxUpdated_InplaceNotDone(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Annotations: map[string]string{
				agentsv1alpha1.SandboxHashImmutablePart: "hash-a",
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test", Image: "nginx:v2"}},
					},
				},
			},
		},
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.PodLabelTemplateHash: "old-rev",
			},
		},
		Status: corev1.PodStatus{
			PodIP: "10.0.0.2",
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		podControl:           NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox),
		syncStatusFromPod:    defaultCommonSyncStatusFromPod,
	}

	newStatus := &agentsv1alpha1.SandboxStatus{
		UpdateRevision: "new-rev",
	}

	_, err := control.EnsureSandboxUpdated(context.TODO(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	if err != nil {
		t.Fatalf("EnsureSandboxUpdated() unexpected error: %v", err)
	}
	// handleInplaceUpdateSandbox with hash mismatch returns (done=true, nil), so status gets synced
	if newStatus.SandboxIp != "10.0.0.2" {
		t.Errorf("Expected SandboxIp '10.0.0.2', got %s", newStatus.SandboxIp)
	}
}

func TestCommonControl_EnsureSandboxResumed_TerminatingPod(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-sandbox",
			Namespace:         "default",
			DeletionTimestamp: &metav1.Time{Time: now.Time},
			Finalizers:        []string{"fake-finalizer"},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		podControl:           NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox),
		syncStatusFromPod:    defaultCommonSyncStatusFromPod,
	}

	newStatus := &agentsv1alpha1.SandboxStatus{
		Phase: agentsv1alpha1.SandboxResuming,
	}

	err := control.EnsureSandboxResumed(context.TODO(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	if err == nil {
		t.Error("Expected error for terminating pod, got nil")
	}
}

func TestCommonControl_EnsureSandboxResumed_SetResumedCondition(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
		},
	}

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		podControl:           NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox),
		syncStatusFromPod:    defaultCommonSyncStatusFromPod,
	}

	newStatus := &agentsv1alpha1.SandboxStatus{
		Phase: agentsv1alpha1.SandboxResuming,
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionResumed),
				Status:             metav1.ConditionFalse,
				LastTransitionTime: now,
				Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
			},
			{
				Type:               string(agentsv1alpha1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				LastTransitionTime: now,
				Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
			},
		},
	}

	err := control.EnsureSandboxResumed(context.TODO(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	if err != nil {
		t.Fatalf("EnsureSandboxResumed() unexpected error: %v", err)
	}

	// Pod is Pending, so resumed condition stays False and phase stays Resuming
	resumedCond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionResumed))
	if resumedCond == nil {
		t.Fatal("Expected Resumed condition to exist")
	}
	if resumedCond.Status != metav1.ConditionFalse {
		t.Errorf("Expected Resumed condition to be False (pod not running yet), got %s", resumedCond.Status)
	}

	if newStatus.Phase != agentsv1alpha1.SandboxResuming {
		t.Errorf("Expected phase Resuming, got %s", newStatus.Phase)
	}
}

func TestCommonControl_EnsureSandboxResumed_LegacyBackfill(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		podControl:           NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox),
		checkpointControl:    NewCheckpointControl(fakeClient, record.NewFakeRecorder(10)),
		syncStatusFromPod:    defaultCommonSyncStatusFromPod,
	}

	tests := []struct {
		name       string
		conditions []metav1.Condition
	}{
		{
			name:       "legacy Resuming without RuntimeInitialized should set Pending",
			conditions: []metav1.Condition{},
		},
		{
			name: "stale Succeeded from prior resume should be reset to Pending",
			conditions: []metav1.Condition{
				{
					Type:               string(agentsv1alpha1.RuntimeInitialized),
					Status:             metav1.ConditionTrue,
					Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded,
					LastTransitionTime: metav1.Now(),
				},
			},
		},
		{
			name: "Failed from prior attempt should be reset to Pending",
			conditions: []metav1.Condition{
				{
					Type:               string(agentsv1alpha1.RuntimeInitialized),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxConditionRuntimeInitReasonFailed,
					LastTransitionTime: metav1.Now(),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
				Spec:       corev1.PodSpec{NodeName: "node1"},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
				},
			}
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default"},
			}
			// Ensure Resumed condition is present so handleResume can flip it to True
			conditions := append([]metav1.Condition{}, tt.conditions...)
			conditions = append(conditions, metav1.Condition{
				Type:               string(agentsv1alpha1.SandboxConditionResumed),
				Status:             metav1.ConditionFalse,
				LastTransitionTime: metav1.Now(),
				Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
			})
			newStatus := &agentsv1alpha1.SandboxStatus{
				Phase:      agentsv1alpha1.SandboxResuming,
				Conditions: conditions,
			}

			err := control.EnsureSandboxResumed(context.TODO(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if newStatus.Phase != agentsv1alpha1.SandboxRunning {
				t.Fatalf("expected phase Running, got %s", newStatus.Phase)
			}

			initCond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
			if initCond == nil {
				t.Fatal("expected RuntimeInitialized condition to exist")
			}
			if initCond.Reason != agentsv1alpha1.SandboxConditionRuntimeInitReasonPending {
				t.Errorf("expected reason Pending, got %s", initCond.Reason)
			}
			if initCond.Status != metav1.ConditionFalse {
				t.Errorf("expected status False, got %s", initCond.Status)
			}
		})
	}
}

func TestCommonControl_EnsureSandboxPaused_FinalizerPatchError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-sandbox",
			Namespace:  "default",
			Finalizers: []string{SandboxFinalizer},
		},
	}
	// preparePausedPhase initializes Paused condition with Pending and sets
	// Ready to False before EnsureSandboxPaused is called.
	newStatus := &agentsv1alpha1.SandboxStatus{
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionReady),
				Status:             metav1.ConditionFalse,
				LastTransitionTime: metav1.Now(),
				Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
			},
			{
				Type:               string(agentsv1alpha1.SandboxConditionPaused),
				Status:             metav1.ConditionFalse,
				Reason:             agentsv1alpha1.SandboxPausedReasonPending,
				LastTransitionTime: metav1.Now(),
			},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(box).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				return fmt.Errorf("simulated patch error")
			},
		}).
		Build()

	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		podControl:           NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox),
		checkpointControl:    NewCheckpointControl(fakeClient, record.NewFakeRecorder(10)),
	}

	// With Pod=nil and cond.Status=False, EnsureSandboxPaused marks the sandbox
	// as paused without any patch operations, so no error is expected.
	err := control.EnsureSandboxPaused(context.TODO(), EnsureFuncArgs{Pod: nil, Box: box, NewStatus: newStatus})
	assert.NoError(t, err)

	// Paused condition should be True with StopPauseSucceed reason
	pausedCond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
	assert.NotNil(t, pausedCond)
	assert.Equal(t, metav1.ConditionTrue, pausedCond.Status)
	assert.Equal(t, agentsv1alpha1.SandboxPausedReasonStopPauseSucceed, pausedCond.Reason)
}

func TestCommonControl_EnsureSandboxTerminated_PodNotExist_NoFinalizer(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box).Build()
	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		podControl:           NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox),
		syncStatusFromPod:    defaultCommonSyncStatusFromPod,
	}

	err := control.EnsureSandboxTerminated(context.TODO(), EnsureFuncArgs{Pod: nil, Box: box, NewStatus: &agentsv1alpha1.SandboxStatus{}})
	if err != nil {
		t.Errorf("EnsureSandboxTerminated() unexpected error: %v", err)
	}
}

func TestCommonControl_EnsureSandboxPaused_AlreadyPaused(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		podControl:           NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox),
		syncStatusFromPod:    defaultCommonSyncStatusFromPod,
	}

	newStatus := &agentsv1alpha1.SandboxStatus{
		Phase: agentsv1alpha1.SandboxPaused,
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionPaused),
				Status:             metav1.ConditionTrue,
				Reason:             agentsv1alpha1.SandboxPausedReasonStopPauseSucceed,
				LastTransitionTime: now,
			},
		},
	}

	err := control.EnsureSandboxPaused(context.TODO(), EnsureFuncArgs{Pod: nil, Box: box, NewStatus: newStatus})
	if err != nil {
		t.Errorf("EnsureSandboxPaused() unexpected error: %v", err)
	}

	cond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
	if cond == nil || cond.Status != metav1.ConditionTrue {
		t.Error("Expected Paused condition to remain True")
	}
}

func TestCommonControl_performRecreateUpgrade_PodTerminating(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "test-sandbox",
			Namespace:         "default",
			DeletionTimestamp: &metav1.Time{Time: now.Time},
			Finalizers:        []string{"fake"},
			Labels: map[string]string{
				agentsv1alpha1.PodLabelTemplateHash: "old-rev",
			},
		},
	}

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
					},
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	podCtrl := NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox)
	checkpointCtrl := NewCheckpointControl(fakeClient, record.NewFakeRecorder(10))
	initializer := &defaultSandboxInitializer{recorder: record.NewFakeRecorder(10)}
	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		podControl:           podCtrl,
		checkpointControl:    checkpointCtrl,
		initializer:          initializer,
		upgradeControl:       NewUpgradeControl(fakeClient, checkpointCtrl, podCtrl, record.NewFakeRecorder(10), NewLifecycleHookFunc(nil), initializer, defaultCommonSyncStatusFromPod, nil),
	}

	newStatus := &agentsv1alpha1.SandboxStatus{
		UpdateRevision: "new-rev",
	}

	done, err := control.upgradeControl.performRecreateUpgrade(context.TODO(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	if err != nil {
		t.Fatalf("performRecreateUpgrade() unexpected error: %v", err)
	}
	if done {
		t.Error("Expected done=false for terminating pod")
	}
}

func TestCommonControl_performRecreateUpgrade_NewPodNotReady(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.PodLabelTemplateHash: "new-rev",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
					},
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	podCtrl := NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox)
	checkpointCtrl := NewCheckpointControl(fakeClient, record.NewFakeRecorder(10))
	initializer := &defaultSandboxInitializer{recorder: record.NewFakeRecorder(10)}
	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		podControl:           podCtrl,
		checkpointControl:    checkpointCtrl,
		initializer:          initializer,
		upgradeControl:       NewUpgradeControl(fakeClient, checkpointCtrl, podCtrl, record.NewFakeRecorder(10), NewLifecycleHookFunc(nil), initializer, defaultCommonSyncStatusFromPod, nil),
	}

	newStatus := &agentsv1alpha1.SandboxStatus{
		UpdateRevision: "new-rev",
	}

	done, err := control.upgradeControl.performRecreateUpgrade(context.TODO(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	if err != nil {
		t.Fatalf("performRecreateUpgrade() unexpected error: %v", err)
	}
	if done {
		t.Error("Expected done=false for pod not ready")
	}
}

// ---------------------------------------------------------------------------
// CA Certificate Injection Tests (driven by identity.CABundleSpec registry)
// ---------------------------------------------------------------------------

func TestPodControl_CreatePod_WithCAInjection(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name                    string
		featureGateEnabled      bool
		seedSourceSecret        bool
		withTrafficProxyRuntime bool
		expectCAVolume          bool
		expectCAMount           bool
		expectError             string
	}{
		{
			name:                    "feature gate enabled, traffic-proxy runtime, source secret present - CA injected",
			featureGateEnabled:      true,
			withTrafficProxyRuntime: true,
			seedSourceSecret:        true,
			expectCAVolume:          true,
			expectCAMount:           true,
		},
		{
			name:                    "feature gate disabled - no CA injection regardless of source",
			featureGateEnabled:      false,
			withTrafficProxyRuntime: true,
			seedSourceSecret:        false,
			expectCAVolume:          false,
			expectCAMount:           false,
		},
		{
			name:                    "feature gate enabled but no traffic-proxy runtime - no CA injection",
			featureGateEnabled:      true,
			withTrafficProxyRuntime: false,
			seedSourceSecret:        false,
			expectCAVolume:          false,
			expectCAMount:           false,
		},
		{
			name:                    "feature gate enabled, traffic-proxy runtime, source secret missing - block creation",
			featureGateEnabled:      true,
			withTrafficProxyRuntime: true,
			seedSourceSecret:        false,
			expectError:             "source CA secret",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.featureGateEnabled {
				_ = utilfeature.DefaultMutableFeatureGate.Set("SecurityIdentityProvider=true")
				// Mirror the production binding in cmd/agent-sandbox-controller/ca_binding.go
				// so the gateway CA spec only applies to sandboxes that declare the
				// traffic-proxy runtime. This is the single place where runtime-level
				// gating lives now (callers no longer pre-check IsRuntimeEnabled).
				identity.BindCAEnabledFor(identity.GatewayCABundleName, func(sbx *agentsv1alpha1.Sandbox) bool {
					return sidecarutils.IsRuntimeEnabled(sbx, agentsv1alpha1.RuntimeConfigForInjectTrafficProxy)
				})
				t.Cleanup(func() {
					_ = utilfeature.DefaultMutableFeatureGate.Set("SecurityIdentityProvider=false")
					identity.BindCAEnabledFor(identity.GatewayCABundleName, nil)
				})
			}

			objs := []client.Object{}
			if tt.seedSourceSecret {
				objs = append(objs, &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      identity.GatewayCASecretName,
						Namespace: utils.DefaultSandboxDeployNamespace,
					},
					Type: corev1.SecretTypeOpaque,
					Data: map[string][]byte{
						identity.GatewayCAKey: []byte("test-ca-bundle-content"),
					},
				})
			}
			// When the sandbox declares the traffic-proxy runtime, InjectSandboxRuntimes
			// will look up the corresponding template in the sandbox-injection ConfigMap.
			// Seed a minimal valid template so createPod's sidecar-injection step does
			// not fail and we can isolate CA injection behaviour under test.
			if tt.withTrafficProxyRuntime {
				objs = append(objs, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      sidecarutils.SandboxInjectionConfigName,
						Namespace: utils.DefaultSandboxDeployNamespace,
					},
					Data: map[string]string{
						sidecarutils.KEY_TRAFFIC_PROXY_INJECTION_CONFIG: `{"mainContainer":{},"csiSidecar":[],"volume":[]}`,
					},
				})
			}

			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
			control := NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox)

			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{Name: "main", Image: "nginx:latest"},
								},
							},
						},
					},
				},
			}
			if tt.withTrafficProxyRuntime {
				sandbox.Spec.Runtimes = []agentsv1alpha1.RuntimeConfig{
					{Name: agentsv1alpha1.RuntimeConfigForInjectTrafficProxy},
				}
			}

			status := &agentsv1alpha1.SandboxStatus{UpdateRevision: "rev1"}
			pod, err := control.CreatePod(context.TODO(), CreatePodArgs{Box: sandbox, NewStatus: status})

			if tt.expectError != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
				return
			}
			require.NoError(t, err)

			foundCAVolume := false
			for _, v := range pod.Spec.Volumes {
				if v.Name == "sandbox-gateway-ca" {
					foundCAVolume = true
					if v.Secret == nil || v.Secret.SecretName != identity.GatewayCASecretName {
						t.Errorf("CA volume has wrong secret source")
					}
					break
				}
			}
			if foundCAVolume != tt.expectCAVolume {
				t.Errorf("expected CA volume present=%v, got %v", tt.expectCAVolume, foundCAVolume)
			}

			foundCAMount := false
			if len(pod.Spec.Containers) > 0 {
				for _, vm := range pod.Spec.Containers[0].VolumeMounts {
					if vm.Name == "sandbox-gateway-ca" {
						foundCAMount = true
						if vm.MountPath != "/etc/ssl/certs/agent-identity/gateway-ca.crt" {
							t.Errorf("expected mount path '/etc/ssl/certs/agent-identity/gateway-ca.crt', got %q", vm.MountPath)
						}
						break
					}
				}
			}
			if foundCAMount != tt.expectCAMount {
				t.Errorf("expected CA mount present=%v, got %v", tt.expectCAMount, foundCAMount)
			}

			if tt.featureGateEnabled && tt.seedSourceSecret && tt.withTrafficProxyRuntime {
				var replicated corev1.Secret
				err = control.Get(context.TODO(), types.NamespacedName{
					Name:      identity.GatewayCASecretName,
					Namespace: "default",
				}, &replicated)
				if err != nil {
					t.Fatalf("expected gateway CA secret to be replicated to target ns, got error: %v", err)
				}
				if string(replicated.Data[identity.GatewayCAKey]) != "test-ca-bundle-content" {
					t.Errorf("expected replicated secret data to match source, got %q",
						string(replicated.Data[identity.GatewayCAKey]))
				}
			}
		})
	}
}

func TestCommonControl_performRecreateUpgrade_PodReadyFalse(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.PodLabelTemplateHash: "new-rev",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionFalse},
			},
		},
	}

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
					},
				},
			},
		},
	}

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	podCtrl := NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox)
	checkpointCtrl := NewCheckpointControl(fakeClient, record.NewFakeRecorder(10))
	initializer := &defaultSandboxInitializer{recorder: record.NewFakeRecorder(10)}
	control := &commonControl{
		Client:               fakeClient,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
		podControl:           podCtrl,
		checkpointControl:    checkpointCtrl,
		initializer:          initializer,
		upgradeControl:       NewUpgradeControl(fakeClient, checkpointCtrl, podCtrl, record.NewFakeRecorder(10), NewLifecycleHookFunc(nil), initializer, defaultCommonSyncStatusFromPod, nil),
	}

	newStatus := &agentsv1alpha1.SandboxStatus{
		UpdateRevision: "new-rev",
	}

	done, err := control.upgradeControl.performRecreateUpgrade(context.TODO(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: newStatus})
	if err != nil {
		t.Fatalf("performRecreateUpgrade() unexpected error: %v", err)
	}
	if done {
		t.Error("Expected done=false for pod with Ready=False")
	}
}

func Test_isContainersConsistent(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
	}

	tests := []struct {
		name     string
		pod      *corev1.Pod
		expected bool
	}{
		{
			name: "no init containers - consistent",
			pod: &corev1.Pod{
				Spec:   corev1.PodSpec{},
				Status: corev1.PodStatus{},
			},
			expected: true,
		},
		{
			name: "single init container - images match",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
			},
			expected: true,
		},
		{
			name: "single init container - status not found",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{},
				},
			},
			expected: false,
		},
		{
			name: "single init container - image mismatch",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "init-a", Image: "busybox:2.0"},
					},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
			},
			expected: false,
		},
		{
			name: "multiple init containers - all match",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "init-a", Image: "busybox:1.0"},
						{Name: "init-b", Image: "alpine:3.18"},
					},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0"},
						{Name: "init-b", Image: "alpine:3.18"},
					},
				},
			},
			expected: true,
		},
		{
			name: "multiple init containers - second mismatches",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "init-a", Image: "busybox:1.0"},
						{Name: "init-b", Image: "alpine:3.19"},
					},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0"},
						{Name: "init-b", Image: "alpine:3.18"},
					},
				},
			},
			expected: false,
		},
		{
			name: "multiple init containers - one status missing",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "init-a", Image: "busybox:1.0"},
						{Name: "init-b", Image: "alpine:3.18"},
					},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
			},
			expected: false,
		},
		{
			name: "short name in spec vs normalized name in status - should match",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "runtime", Image: "agent-runtime:latest"},
					},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "runtime", Image: "docker.io/library/agent-runtime:latest"},
					},
				},
			},
			expected: true,
		},
		{
			name: "implicit latest tag in spec vs explicit in status - should match",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "runtime", Image: "agent-runtime"},
					},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "runtime", Image: "docker.io/library/agent-runtime:latest"},
					},
				},
			},
			expected: true,
		},
		{
			name: "fully qualified registry image - different tags still mismatch",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{Name: "runtime", Image: "registry.example.com/org/runtime:v1"},
					},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "runtime", Image: "registry.example.com/org/runtime:v2"},
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isContainersConsistent(context.Background(), tt.pod, box)
			if result != tt.expected {
				t.Errorf("isContainersConsistent() = %v, expected %v", result, tt.expected)
			}
		})
	}
}

func TestCommonControl_EnsureSandboxResumed_InitContainerInconsistent(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()

	tests := []struct {
		name          string
		pod           *corev1.Pod
		expectPhase   agentsv1alpha1.SandboxPhase
		expectInitCon bool // expect RuntimeInitialized condition to be set
	}{
		{
			name: "init container image mismatch - should wait and not transition",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					UID:       "pod-uid",
				},
				Spec: corev1.PodSpec{
					NodeName: "node-1",
					InitContainers: []corev1.Container{
						{Name: "init-a", Image: "busybox:2.0"},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: now},
					},
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
			},
			expectPhase:   agentsv1alpha1.SandboxResuming,
			expectInitCon: false,
		},
		{
			name: "init container status missing - should wait and not transition",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					UID:       "pod-uid",
				},
				Spec: corev1.PodSpec{
					NodeName: "node-1",
					InitContainers: []corev1.Container{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: now},
					},
					InitContainerStatuses: []corev1.ContainerStatus{},
				},
			},
			expectPhase:   agentsv1alpha1.SandboxResuming,
			expectInitCon: false,
		},
		{
			name: "init containers consistent - should proceed to initialize",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					UID:       "pod-uid",
				},
				Spec: corev1.PodSpec{
					NodeName: "node-1",
					InitContainers: []corev1.Container{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					PodIP: "10.0.0.1",
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: now},
					},
					InitContainerStatuses: []corev1.ContainerStatus{
						{Name: "init-a", Image: "busybox:1.0"},
					},
				},
			},
			expectPhase:   agentsv1alpha1.SandboxRunning,
			expectInitCon: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fc := fake.NewClientBuilder().WithScheme(scheme).Build()
			control := &commonControl{
				Client:               fc,
				recorder:             record.NewFakeRecorder(10),
				inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fc, inplaceupdate.DefaultGeneratePatchBodyFunc),
				initializer:          &mockSandboxInitializer{err: nil},
				podControl:           NewPodControl(fc, record.NewFakeRecorder(10), GeneratePodFromSandbox),
				checkpointControl:    NewCheckpointControl(fc, record.NewFakeRecorder(10)),
				syncStatusFromPod:    defaultCommonSyncStatusFromPod,
			}

			newStatus := &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxResuming,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionReady),
						Status:             metav1.ConditionFalse,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxReadyReasonPodReady,
					},
					{
						Type:               string(agentsv1alpha1.SandboxConditionResumed),
						Status:             metav1.ConditionFalse,
						LastTransitionTime: now,
						Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
					},
				},
			}

			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
			}

			err := control.EnsureSandboxResumed(context.TODO(), EnsureFuncArgs{Pod: tt.pod, Box: box, NewStatus: newStatus})
			if err != nil {
				t.Fatalf("EnsureSandboxResumed() unexpected error: %v", err)
			}

			if newStatus.Phase != tt.expectPhase {
				t.Errorf("expected phase %s, got %s", tt.expectPhase, newStatus.Phase)
			}

			// When containers are inconsistent, no side effects should occur
			if tt.expectPhase == agentsv1alpha1.SandboxResuming {
				assert.Empty(t, newStatus.NodeName, "NodeName should not be set when containers are inconsistent")
				assert.Empty(t, newStatus.SandboxIp, "SandboxIp should not be set when containers are inconsistent")
				assert.Equal(t, agentsv1alpha1.PodInfo{}, newStatus.PodInfo, "PodInfo should not be set when containers are inconsistent")
			}

			initCond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.RuntimeInitialized))
			if tt.expectInitCon {
				if initCond == nil {
					t.Error("expected RuntimeInitialized condition to be set, but it was not")
				}
			} else {
				if initCond != nil {
					t.Error("expected RuntimeInitialized condition to NOT be set, but it was")
				}
			}
		})
	}
}

// mockSandboxInitializer is a test double for SandboxInitializer.
type mockSandboxInitializer struct {
	err               error
	called            int
	initializedStatus *agentsv1alpha1.SandboxStatus
}

func (m *mockSandboxInitializer) Initialize(_ context.Context, _ *agentsv1alpha1.Sandbox, newStatus *agentsv1alpha1.SandboxStatus) error {
	m.called++
	m.initializedStatus = newStatus.DeepCopy()
	if m.err == nil {
		utils.SetSandboxCondition(newStatus, metav1.Condition{
			Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionTrue,
			Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded,
		})
	}
	return m.err
}

func TestCommonControl_performRecreateUpgrade_InitializerPath(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	// readyPod returns a pod that matches the target revision and has PodReady=True.
	readyPod := func() *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-sandbox",
				Namespace: "default",
				UID:       types.UID("pod-uid"),
				Labels: map[string]string{
					agentsv1alpha1.PodLabelTemplateHash: "new-rev",
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion:         agentsv1alpha1.SchemeGroupVersion.String(),
					Kind:               agentsv1alpha1.SandboxControllerKind.Kind,
					Name:               "test-sandbox",
					UID:                types.UID("sandbox-uid"),
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				}},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				PodIP: "10.0.0.1",
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			},
			Spec: corev1.PodSpec{
				NodeName: "node-1",
			},
		}
	}

	baseSandbox := func() *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-sandbox",
				Namespace: "default",
				UID:       types.UID("sandbox-uid"),
			},
			Spec: agentsv1alpha1.SandboxSpec{
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
						},
					},
				},
			},
		}
	}

	tests := []struct {
		name        string
		initErr     error
		expectError string
		expectDone  bool
	}{
		{
			name:        "initializer succeeds, upgrade completes",
			initErr:     nil,
			expectError: "",
			expectDone:  true,
		},
		{
			name:        "initializer fails, returns error",
			initErr:     fmt.Errorf("failed to perform ReCSIMount after resume"),
			expectError: "failed to perform ReCSIMount after resume",
			expectDone:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			podCtrl := NewPodControl(fakeClient, record.NewFakeRecorder(10), GeneratePodFromSandbox)
			checkpointCtrl := NewCheckpointControl(fakeClient, record.NewFakeRecorder(10))
			initializer := &mockSandboxInitializer{err: tt.initErr}
			control := &commonControl{
				Client:               fakeClient,
				recorder:             record.NewFakeRecorder(10),
				inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fakeClient, inplaceupdate.DefaultGeneratePatchBodyFunc),
				podControl:           podCtrl,
				checkpointControl:    checkpointCtrl,
				initializer:          initializer,
				upgradeControl:       NewUpgradeControl(fakeClient, checkpointCtrl, podCtrl, record.NewFakeRecorder(10), NewLifecycleHookFunc(nil), initializer, defaultCommonSyncStatusFromPod, nil),
			}

			newStatus := &agentsv1alpha1.SandboxStatus{
				UpdateRevision: "new-rev",
			}

			done, err := control.upgradeControl.performRecreateUpgrade(context.TODO(), EnsureFuncArgs{
				Pod:       readyPod(),
				Box:       baseSandbox(),
				NewStatus: newStatus,
			})

			if tt.expectError == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.expectError)
			}

			if done != tt.expectDone {
				t.Errorf("expected done=%v, got done=%v", tt.expectDone, done)
			}
		})
	}
}

func TestCommonControlEnsureSandboxUpdatedDeferredStartupReadiness(t *testing.T) {
	for _, tt := range []struct {
		name        string
		mode        agentsv1alpha1.StartupMode
		claimed     bool
		cold        bool
		signal      string
		record      string
		missing     bool
		initDone    bool
		readFailure bool
		expectError string
		stopResume  bool
		replay      bool
	}{
		{name: "cold Immediate", cold: true},
		{name: "unclaimed Deferred warm stock", mode: agentsv1alpha1.StartupModeDeferred},
		{name: "claimed Deferred recovery", mode: agentsv1alpha1.StartupModeDeferred, claimed: true},
		{name: "initial claim without publication", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true},
		{name: "initial clone without publication", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true},
		{name: "initial claim already published", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, signal: "sandbox-uid"},
		{name: "initial clone already published", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, signal: "sandbox-uid"},
		{name: "initial claim stale publication", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, signal: "source-sandbox-uid"},
		{name: "completed current pod with stale status", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, record: `{"startupDelivered":true,"startupPodUID":"current-pod"}`},
		{name: "completed old pod replays without init condition", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, replay: true,
			record: `{"accessToken":"test-token","startupDelivered":true,"startupPodUID":"old-pod"}`},
		{name: "true init condition cannot bypass replacement delivery", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, initDone: true, replay: true,
			record: `{"accessToken":"test-token","startupDelivered":true,"startupPodUID":"old-pod"}`},
		{name: "true init condition cannot bypass unfinished delivery", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, initDone: true},
		{name: "missing record fails closed", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, missing: true, expectError: "no recorded startup data"},
		{name: "invalid record fails closed", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, record: "invalid", expectError: "failed to unmarshal"},
		{name: "publication read failure preserves pending and blocks Ready", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, readFailure: true},
		{name: "failed original completion recovers before Stop and resume", mode: agentsv1alpha1.StartupModeDeferred, claimed: true, cold: true, signal: "sandbox-uid", stopResume: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const stage = utils.SandboxEnvClaimDir + "/.startup-TEST000000"
			runtimeServer := testutils.NewTestRuntimeServer(testutils.TestRuntimeServerOptions{
				RunCommandImmediately: true,
				RunCommandResult:      utilruntime.RunCommandResult{Exited: true, Stdout: []string{stage + "\n"}},
			})
			defer runtimeServer.Close()
			var mu sync.Mutex
			var paths []string
			files := map[string]string{}
			signal := tt.signal
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				paths = append(paths, r.URL.Path)
				if r.URL.Path != "/files" {
					runtimeServer.Config.Handler.ServeHTTP(w, r)
					return
				}
				if r.Method == http.MethodGet {
					assert.Equal(t, utils.SandboxEnvClaimDir+"/.env_ready", r.URL.Query().Get("path"))
					if tt.readFailure {
						http.Error(w, "publication unavailable", http.StatusForbidden)
						return
					}
					if signal == "" {
						http.NotFound(w, r)
						return
					}
					_, err := io.WriteString(w, signal)
					assert.NoError(t, err)
					return
				}
				file, _, err := r.FormFile("file")
				if !assert.NoError(t, err) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer file.Close()
				data, err := io.ReadAll(file)
				assert.NoError(t, err)
				files[r.URL.Query().Get("path")] = string(data)
				w.WriteHeader(http.StatusNoContent)
			}))
			defer server.Close()
			raw := tt.record
			if raw == "" {
				raw = `{"skipInit":true}`
				if tt.claimed {
					raw = `{"accessToken":"test-token","envVars":{"VALUE":"claim"},"command":["echo","claim"]}`
				}
			}
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default", UID: "sandbox-uid", Generation: 2,
					Annotations: map[string]string{agentsv1alpha1.AnnotationInitRuntimeRequest: raw, agentsv1alpha1.AnnotationRuntimeURL: server.URL,
						agentsv1alpha1.AnnotationRuntimeAccessToken: "test-token"}},
				Spec: agentsv1alpha1.SandboxSpec{StartupMode: tt.mode,
					UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate},
					Lifecycle:     &agentsv1alpha1.SandboxLifecycle{PostResume: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"restore"}}}}},
				Status: agentsv1alpha1.SandboxStatus{PodInfo: agentsv1alpha1.PodInfo{PodUID: "old-pod", PodIP: "10.0.0.1"}},
			}
			if tt.missing {
				delete(box.Annotations, agentsv1alpha1.AnnotationInitRuntimeRequest)
			}
			if tt.claimed {
				box.Labels = map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True}
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: "current-pod",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, agentsv1alpha1.GroupVersion.WithKind("Sandbox"))}},
				Spec: corev1.PodSpec{NodeName: "node"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2",
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
			failCompletion := tt.stopResume
			fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(realNode("node"), box, pod).
				WithInterceptorFuncs(interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if failCompletion {
						return apierrors.NewForbidden(agentsv1alpha1.GroupVersion.WithResource("sandboxes").GroupResource(), obj.GetName(), fmt.Errorf("completion patch failed"))
					}
					return c.Patch(ctx, obj, patch, opts...)
				}}).Build()
			if tt.stopResume {
				originalDelivery := box.DeepCopy()
				originalDelivery.Status.PodInfo.PodUID = pod.UID
				require.ErrorContains(t, utilruntime.RecordStartupDelivered(t.Context(), originalDelivery, fc), "completion patch failed")
				failCompletion = false
			}
			recorder := record.NewFakeRecorder(30)
			calls := 0
			identitySyncs := 0
			status := box.Status.DeepCopy()
			status.Phase = agentsv1alpha1.SandboxRunning
			// calculateStatus stamps these before any control runs.
			status.ObservedGeneration = box.Generation
			utils.SetSandboxCondition(status, metav1.Condition{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxReadyReasonPodReady})
			if !tt.cold {
				markResumeSucceeded(box, status)
			} else {
				require.Nil(t, utils.GetSandboxCondition(status, string(agentsv1alpha1.RuntimeInitialized)))
			}
			if tt.initDone {
				utils.SetSandboxCondition(status, metav1.Condition{Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded})
			}
			control := &commonControl{Client: fc, recorder: recorder,
				initializer:  &defaultSandboxInitializer{client: fc, apiReader: fc, recorder: recorder},
				probeManager: NewPodProbeManager(fc, recorder),
				syncStatusFromPod: func(pod *corev1.Pod, status *agentsv1alpha1.SandboxStatus, syncReady bool) {
					if !syncReady {
						identitySyncs++
					}
					defaultCommonSyncStatusFromPod(pod, status, syncReady)
				},
				lifecycleHooks: NewLifecycleHookManager(1, func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.LifecycleAction) (int32, string, string, error) {
					calls++
					return 0, "", "", nil
				}, recorder),
			}
			args := EnsureFuncArgs{Pod: pod, Box: box, NewStatus: status}
			requeue, err := control.EnsureSandboxUpdated(t.Context(), args)
			if tt.expectError != "" {
				require.ErrorContains(t, err, tt.expectError)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, pod.UID, status.PodInfo.PodUID)
			assert.Equal(t, pod.Status.PodIP, status.PodInfo.PodIP)
			mu.Lock()
			if tt.replay {
				assert.Contains(t, paths, "/init")
				assert.Equal(t, string(box.UID), files[stage+"/.env_ready"])
			} else {
				assert.NotContains(t, paths, "/init", "initial post-processing must never be repeated")
				assert.Empty(t, files)
			}
			mu.Unlock()
			if tt.expectError != "" {
				require.ErrorContains(t, err, tt.expectError)
				assert.Zero(t, calls)
				init := hookCondition(t, status, agentsv1alpha1.RuntimeInitialized)
				assert.Equal(t, metav1.ConditionFalse, init.Status)
				assert.Equal(t, agentsv1alpha1.SandboxConditionRuntimeInitReasonFailed, init.Reason)
				ready := hookCondition(t, status, agentsv1alpha1.SandboxConditionReady)
				assert.Equal(t, metav1.ConditionFalse, ready.Status)
				assert.Equal(t, init.Message, ready.Message)
				return
			}
			require.NoError(t, err)
			if tt.claimed && tt.signal != "sandbox-uid" && tt.record == "" {
				assert.Equal(t, 1, identitySyncs, "sync the current Pod once before initialization waits")
				assert.Equal(t, time.Second, requeue)
				assert.Zero(t, calls)
				init := hookCondition(t, status, agentsv1alpha1.RuntimeInitialized)
				assert.Equal(t, metav1.ConditionFalse, init.Status)
				assert.Equal(t, "StartupDeliveryPending", init.Reason)
				if tt.readFailure {
					assert.Contains(t, init.Message, utilruntime.ErrStartupDeliveryPending.Error())
					assert.Contains(t, init.Message, "403")
				}
				ready := hookCondition(t, status, agentsv1alpha1.SandboxConditionReady)
				assert.Equal(t, metav1.ConditionFalse, ready.Status)
				assert.Equal(t, init.Reason, ready.Reason)
				assert.Equal(t, init.Message, ready.Message)
				if !tt.cold {
					assert.Equal(t, agentsv1alpha1.SandboxLifecycleHookReasonPending, hookCondition(t, status, agentsv1alpha1.SandboxConditionPostResumeHook).Reason)
				}
				assert.Empty(t, recorder.Events, "waiting must not emit warning events")
				// Model the manager completing its original post-processing.
				box.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] = `{"startupDelivered":true,"startupPodUID":"current-pod"}`
				requeue, err = control.EnsureSandboxUpdated(t.Context(), args)
				require.NoError(t, err)
				assert.Zero(t, requeue)
				assert.Equal(t, metav1.ConditionTrue, hookCondition(t, status, agentsv1alpha1.RuntimeInitialized).Status)
			}
			assert.Equal(t, metav1.ConditionTrue, hookCondition(t, status, agentsv1alpha1.SandboxConditionReady).Status)
			if tt.cold {
				assert.Zero(t, calls, "initial delivery must not run postResume")
			} else {
				assert.Equal(t, 1, calls)
			}
			if tt.signal == "sandbox-uid" || tt.replay {
				require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(box), box))
				request, err := utilruntime.GetInitRuntimeRequest(box)
				require.NoError(t, err)
				require.NotNil(t, request)
				assert.True(t, request.StartupDelivered)
				assert.Equal(t, string(pod.UID), request.StartupPodUID)
			}
			if !tt.stopResume {
				return
			}
			// Stop removes the only native signal; the persisted completion must
			// permit re-init and replay on the next Pod, rather than stranding it.
			require.NoError(t, control.EnsureSandboxPaused(t.Context(), args))
			mu.Lock()
			signal = ""
			paths = nil
			mu.Unlock()
			pod = pod.DeepCopy()
			pod.UID = "resumed-pod"
			pod.ResourceVersion = ""
			require.NoError(t, fc.Create(t.Context(), pod))
			args.Pod = pod
			require.NoError(t, control.EnsureSandboxResumed(t.Context(), args))
			requeue, err = control.EnsureSandboxUpdated(t.Context(), args)
			require.NoError(t, err)
			assert.Zero(t, requeue)
			assert.Equal(t, 1, calls)
			assert.Equal(t, metav1.ConditionTrue, hookCondition(t, status, agentsv1alpha1.RuntimeInitialized).Status)
			assert.Equal(t, metav1.ConditionTrue, hookCondition(t, status, agentsv1alpha1.SandboxConditionReady).Status)
			mu.Lock()
			assert.Contains(t, paths, "/init")
			assert.Equal(t, string(box.UID), files[stage+"/.env_ready"])
			assert.Contains(t, files[stage+"/env.sh"], "export VALUE='claim'")
			assert.Contains(t, files[stage+"/cmd.sh"], "exec -- 'echo' 'claim'")
			mu.Unlock()
			require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(box), box))
			request, err := utilruntime.GetInitRuntimeRequest(box)
			require.NoError(t, err)
			require.NotNil(t, request)
			assert.True(t, request.StartupDelivered)
			assert.Equal(t, "resumed-pod", request.StartupPodUID)
		})
	}
}

func TestCommonControlEnsureSandboxUpdatedPostResumeGatesReadyUntilTerminalResult(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
	calls := 0
	hooks := NewLifecycleHookManager(1, func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.LifecycleAction) (int32, string, string, error) {
		calls++
		return 0, "", "", nil
	}, record.NewFakeRecorder(10))
	control := &commonControl{
		Client:               fc,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fc, inplaceupdate.DefaultGeneratePatchBodyFunc),
		probeManager:         NewPodProbeManager(fc, record.NewFakeRecorder(10)),
		lifecycleHooks:       hooks,
		syncStatusFromPod:    defaultCommonSyncStatusFromPod,
	}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default", UID: types.UID("sandbox-uid"), Generation: 2},
		Spec: agentsv1alpha1.SandboxSpec{
			Lifecycle:     &agentsv1alpha1.SandboxLifecycle{PostResume: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"restore"}}}},
			UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: types.UID("pod-uid")},
		Spec:       corev1.PodSpec{NodeName: "node"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1", Conditions: []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now(),
		}}},
	}
	status := &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning, Conditions: []metav1.Condition{
		{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse, Reason: agentsv1alpha1.SandboxReadyReasonPodReady},
		{Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded},
	}}
	markResumeSucceeded(box, status)
	// Runtime initialization already completed before this test exercises the
	// hook gating; markResumeSucceeded resets it to Pending, so restore the
	// completed state the gating path expects.
	utils.SetSandboxCondition(status, metav1.Condition{
		Type:   string(agentsv1alpha1.RuntimeInitialized),
		Status: metav1.ConditionTrue,
		Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded,
	})

	// One reconcile end to end: the hook executes, reaches its terminal
	// result, and Ready publishes in the same pass — the fastest resume path.
	_, err := control.EnsureSandboxUpdated(t.Context(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: status})
	require.NoError(t, err)
	assert.Equal(t, agentsv1alpha1.SandboxLifecycleHookReasonSucceeded,
		hookCondition(t, status, agentsv1alpha1.SandboxConditionPostResumeHook).Reason)
	assert.Equal(t, metav1.ConditionTrue, hookCondition(t, status, agentsv1alpha1.SandboxConditionReady).Status)
	assert.Equal(t, 1, calls)

	// A later reconcile observes the terminal condition and runs nothing.
	_, err = control.EnsureSandboxUpdated(t.Context(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: status})
	require.NoError(t, err)
	assert.Equal(t, metav1.ConditionTrue, hookCondition(t, status, agentsv1alpha1.SandboxConditionReady).Status)
	assert.Equal(t, 1, calls)
}

func TestCommonControlEnsureSandboxUpdatedDoesNotRunPostResumeOnInitialCreate(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node"},
	}).Build()
	calls := 0
	hooks := NewLifecycleHookManager(1, func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.LifecycleAction) (int32, string, string, error) {
		calls++
		return 0, "", "", nil
	}, nil)
	control := &commonControl{
		Client:               fc,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fc, inplaceupdate.DefaultGeneratePatchBodyFunc),
		probeManager:         NewPodProbeManager(fc, record.NewFakeRecorder(10)),
		lifecycleHooks:       hooks,
		syncStatusFromPod:    defaultCommonSyncStatusFromPod,
	}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default", UID: types.UID("sandbox-uid")},
		Spec: agentsv1alpha1.SandboxSpec{
			Lifecycle:     &agentsv1alpha1.SandboxLifecycle{PostResume: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"restore"}}}},
			UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: types.UID("pod-uid")},
		Spec:       corev1.PodSpec{NodeName: "node"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionTrue,
		}}},
	}
	status := &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning, Conditions: []metav1.Condition{
		{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse},
		{Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded},
	}}

	_, err := control.EnsureSandboxUpdated(t.Context(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: status})
	require.NoError(t, err)
	assert.Zero(t, calls)
	assert.Nil(t, utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionPostResumeHook)))
	assert.Equal(t, metav1.ConditionTrue, hookCondition(t, status, agentsv1alpha1.SandboxConditionReady).Status)
}

func TestCommonControlEnsureSandboxUpdatedPostResumeFailurePassesThrough(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	fc := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node"},
	}).Build()
	hooks := NewLifecycleHookManager(1, func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.LifecycleAction) (int32, string, string, error) {
		return 9, "sensitive stdout", "sensitive stderr", nil
	}, nil)
	control := &commonControl{
		Client:               fc,
		recorder:             record.NewFakeRecorder(10),
		inplaceUpdateControl: inplaceupdate.NewInPlaceUpdateControl(fc, inplaceupdate.DefaultGeneratePatchBodyFunc),
		probeManager:         NewPodProbeManager(fc, record.NewFakeRecorder(10)),
		lifecycleHooks:       hooks,
		syncStatusFromPod:    defaultCommonSyncStatusFromPod,
	}
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default", UID: types.UID("sandbox-uid")},
		Spec: agentsv1alpha1.SandboxSpec{
			Lifecycle:     &agentsv1alpha1.SandboxLifecycle{PostResume: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"restore"}}}},
			UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: types.UID("pod-uid")},
		Spec:       corev1.PodSpec{NodeName: "node"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{
			Type: corev1.PodReady, Status: corev1.ConditionTrue,
		}}},
	}
	status := &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning, Conditions: []metav1.Condition{
		{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse},
		{Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded},
	}}
	markResumeSucceeded(box, status)
	// Runtime initialization already completed before this test exercises the
	// hook gating; markResumeSucceeded resets it to Pending, so restore the
	// completed state the gating path expects.
	utils.SetSandboxCondition(status, metav1.Condition{
		Type:   string(agentsv1alpha1.RuntimeInitialized),
		Status: metav1.ConditionTrue,
		Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonSucceeded,
	})
	args := EnsureFuncArgs{Pod: pod, Box: box, NewStatus: status}

	// One reconcile end to end: the hook fails terminally (no retries) and
	// Ready still publishes in the same pass — failure passes through.
	_, err := control.EnsureSandboxUpdated(t.Context(), args)
	require.NoError(t, err)
	assert.Equal(t, metav1.ConditionTrue,
		hookCondition(t, status, agentsv1alpha1.SandboxConditionReady).Status)
	cond := hookCondition(t, status, agentsv1alpha1.SandboxConditionPostResumeHook)
	assert.Equal(t, agentsv1alpha1.SandboxLifecycleHookReasonFailed, cond.Reason)
	assert.NotContains(t, cond.Message, "sensitive")

	// A later reconcile observes the terminal condition and runs nothing.
	_, err2 := control.EnsureSandboxUpdated(t.Context(), args)
	require.NoError(t, err2)
	assert.Equal(t, metav1.ConditionTrue,
		hookCondition(t, status, agentsv1alpha1.SandboxConditionReady).Status)
	assert.Equal(t, agentsv1alpha1.SandboxLifecycleHookReasonFailed,
		hookCondition(t, status, agentsv1alpha1.SandboxConditionPostResumeHook).Reason)
}

func TestMarkResumeSucceededSeedsPostResumeMarker(t *testing.T) {
	tests := []struct {
		name         string
		postResume   bool
		priorReason  string
		expectReason string
		expectAbsent bool
	}{
		{
			name:         "configured hook seeds pending marker",
			postResume:   true,
			expectReason: agentsv1alpha1.SandboxLifecycleHookReasonPending,
		},
		{
			name:         "not configured leaves no marker",
			expectAbsent: true,
		},
		{
			name:         "prior terminal result is replaced on the new cycle",
			postResume:   true,
			priorReason:  agentsv1alpha1.SandboxLifecycleHookReasonSucceeded,
			expectReason: agentsv1alpha1.SandboxLifecycleHookReasonPending,
		},
		{
			name:         "stale marker from a removed hook is cleared",
			priorReason:  agentsv1alpha1.SandboxLifecycleHookReasonFailed,
			expectAbsent: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default", Generation: 3},
			}
			if tt.postResume {
				box.Spec.Lifecycle = &agentsv1alpha1.SandboxLifecycle{
					PostResume: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"restore"}}},
				}
			}
			status := &agentsv1alpha1.SandboxStatus{}
			if tt.priorReason != "" {
				conditionStatus := metav1.ConditionFalse
				if tt.priorReason == agentsv1alpha1.SandboxLifecycleHookReasonSucceeded {
					conditionStatus = metav1.ConditionTrue
				}
				utils.SetSandboxCondition(status, metav1.Condition{
					Type:   string(agentsv1alpha1.SandboxConditionPostResumeHook),
					Status: conditionStatus,
					Reason: tt.priorReason,
				})
			}

			markResumeSucceeded(box, status)

			assert.Equal(t, metav1.ConditionTrue,
				utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionResumed)).Status)
			assert.Equal(t, metav1.ConditionFalse,
				utils.GetSandboxCondition(status, string(agentsv1alpha1.RuntimeInitialized)).Status)
			marker := utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionPostResumeHook))
			if tt.expectAbsent {
				assert.Nil(t, marker)
			} else {
				require.NotNil(t, marker)
				assert.Equal(t, tt.expectReason, marker.Reason)
				assert.Equal(t, metav1.ConditionFalse, marker.Status)
				assert.Equal(t, box.Generation, marker.ObservedGeneration)
			}
		})
	}
}

func TestCommonControlEnsureSandboxUpgradedClearsPostResumeMarkerOnSuccess(t *testing.T) {
	// The Succeeded reason falls through the upgrade control's dispatch
	// without touching its dependencies, so a bare UpgradeControl suffices.
	control := &commonControl{
		lifecycleHooks: NewLifecycleHookManager(1, nil, nil),
		upgradeControl: &UpgradeControl{},
	}

	tests := []struct {
		name         string
		upgradeState string
		markerReason string
		expectAbsent bool
	}{
		{
			name:         "successful upgrade clears active marker",
			upgradeState: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
			markerReason: agentsv1alpha1.SandboxLifecycleHookReasonPending,
			expectAbsent: true,
		},
		{
			name:         "successful upgrade retains terminal marker",
			upgradeState: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
			markerReason: agentsv1alpha1.SandboxLifecycleHookReasonSucceeded,
		},
		{
			// ResumeSucceed with the trigger annotation removed abandons the
			// upgrade back to Running: the marker must survive so the normal
			// Running path executes the hook.
			name:         "abandoned upgrade keeps active marker",
			upgradeState: agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
			markerReason: agentsv1alpha1.SandboxLifecycleHookReasonPending,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "sandbox", Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{Lifecycle: &agentsv1alpha1.SandboxLifecycle{
					PostResume: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"restore"}}},
				}},
			}
			status := &agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxUpgrading}
			utils.SetSandboxCondition(status, metav1.Condition{
				Type:   string(agentsv1alpha1.SandboxConditionUpgrading),
				Status: metav1.ConditionTrue,
				Reason: tt.upgradeState,
			})
			markerStatus := metav1.ConditionFalse
			if tt.markerReason == agentsv1alpha1.SandboxLifecycleHookReasonSucceeded {
				markerStatus = metav1.ConditionTrue
			}
			utils.SetSandboxCondition(status, metav1.Condition{
				Type:   string(agentsv1alpha1.SandboxConditionPostResumeHook),
				Status: markerStatus,
				Reason: tt.markerReason,
			})

			// The final upgrade reconcile is the one that sets Succeeded and
			// phase=Running; replay that terminal state through the wrapper.
			if tt.upgradeState == agentsv1alpha1.SandboxUpgradingReasonSucceeded {
				status.Phase = agentsv1alpha1.SandboxRunning
			}
			require.NoError(t, control.EnsureSandboxUpgraded(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status}))

			marker := utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionPostResumeHook))
			if tt.expectAbsent {
				assert.Nil(t, marker)
			} else {
				require.NotNil(t, marker)
				assert.Equal(t, tt.markerReason, marker.Reason)
			}
		})
	}
}
