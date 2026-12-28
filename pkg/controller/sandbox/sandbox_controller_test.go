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

package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/identity"
	"github.com/openkruise/agents/pkg/revision"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxroute"
	crroute "github.com/openkruise/agents/pkg/sandboxroute/projection"
	"github.com/openkruise/agents/pkg/sandboxstate"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/tracing"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
	"github.com/openkruise/agents/pkg/utils/timeout"
	testutils "github.com/openkruise/agents/test/utils"
)

type sandboxPatchBody struct {
	Spec *struct {
		Paused *bool `json:"paused"`
	} `json:"spec"`
}

func sandboxPatchSetsPaused(t *testing.T, patch client.Patch, obj client.Object) ([]byte, bool) {
	t.Helper()

	patchData, err := patch.Data(obj)
	require.NoError(t, err, "failed to render sandbox patch")

	var body sandboxPatchBody
	require.NoError(t, json.Unmarshal(patchData, &body), "failed to parse sandbox patch")
	return patchData, body.Spec != nil && body.Spec.Paused != nil && *body.Spec.Paused
}

func TestMaxPendingTimeout(t *testing.T) {
	tests := []struct {
		name       string
		configured time.Duration
		expected   time.Duration
	}{
		{name: "negative is normalized to minimum", configured: -time.Second, expected: 15 * time.Second},
		{name: "zero is normalized to minimum", configured: 0, expected: 15 * time.Second},
		{name: "below minimum is normalized", configured: 10 * time.Second, expected: 15 * time.Second},
		{name: "minimum is unchanged", configured: 15 * time.Second, expected: 15 * time.Second},
		{name: "default is unchanged", configured: 50 * time.Second, expected: 50 * time.Second},
		{name: "configured value is unchanged", configured: 120 * time.Second, expected: 120 * time.Second},
		{name: "maximum is unchanged", configured: 3590 * time.Second, expected: 3590 * time.Second},
		{name: "above maximum is capped", configured: 3600 * time.Second, expected: 3590 * time.Second},
	}

	original := maxPendingTimeout
	defer func() { maxPendingTimeout = original }()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			maxPendingTimeout = tt.configured
			assert.Equal(t, tt.expected, MaxPendingTimeout())
		})
	}
}

func TestAdd_FeatureGateDisabled(t *testing.T) {
	// When SandboxGate feature gate is disabled, Add should return nil immediately
	// without touching the manager.
	_ = utilfeature.DefaultMutableFeatureGate.Set("Sandbox=false")
	defer func() {
		_ = utilfeature.DefaultMutableFeatureGate.Set("Sandbox=true")
	}()

	err := Add(nil, nil, nil, nil) // manager and enqueuer are nil, but should never be accessed
	if err != nil {
		t.Errorf("Add() error = %v, expected nil when feature gate is disabled", err)
	}
}

func TestAdd_GVKNotDiscovered(t *testing.T) {
	// When SandboxGate feature gate is enabled but DiscoverGVK returns false
	// (generic client is nil in test environment), Add should return nil.
	_ = utilfeature.DefaultMutableFeatureGate.Set("Sandbox=true")
	defer func() {
		_ = utilfeature.DefaultMutableFeatureGate.Set("Sandbox=false")
	}()

	// client.GetGenericClient() returns nil in test, so DiscoverGVK returns false
	err := Add(nil, nil, nil, nil) // manager and enqueuer are nil, but should never be accessed
	if err != nil {
		t.Errorf("Add() error = %v, expected nil when GVK is not discovered", err)
	}
}

func TestSandboxReconciler_Reconcile(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name               string
		sandbox            *agentsv1alpha1.Sandbox
		pod                *corev1.Pod
		expectedPhase      agentsv1alpha1.SandboxPhase
		expectRequeue      bool
		expectRequeueAfter time.Duration
		wantErr            bool
	}{
		{
			name: "sandbox not found - should return nil",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "nonexistent-sandbox",
					Namespace: "default",
				},
			},
			pod:           nil,
			expectedPhase: "", // No update expected
			wantErr:       false,
		},
		{
			name: "sandbox template is nil - should return nil",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "nil-template-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: nil,
					},
				},
			},
			pod:           nil,
			expectedPhase: "", // No update expected
			wantErr:       false,
		},
		{
			name: "sandbox in failed state - should return nil",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "failed-sandbox",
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxFailed,
				},
			},
			pod:           nil,
			expectedPhase: agentsv1alpha1.SandboxFailed,
			wantErr:       false,
		},
		{
			name: "sandbox in succeeded state - should return nil",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "succeeded-sandbox",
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxSucceeded,
				},
			},
			pod:           nil,
			expectedPhase: agentsv1alpha1.SandboxSucceeded,
			wantErr:       false,
		},
		{
			name: "new sandbox - should set to pending",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "new-sandbox",
					Namespace:  "default",
					Generation: 1,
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
			pod:           nil,
			expectedPhase: "",
			wantErr:       false,
		},
		{
			name: "sandbox with deletion timestamp - should set to terminating",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "terminating-sandbox",
					Namespace:         "default",
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
					Finalizers:        []string{core.SandboxFinalizer},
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "terminating-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			expectedPhase: agentsv1alpha1.SandboxRunning,
			wantErr:       false,
		},
		{
			name: "pod succeeded - should set sandbox to succeeded",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "succeeded-sandbox",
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "succeeded-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodSucceeded,
				},
			},
			expectedPhase: agentsv1alpha1.SandboxSucceeded,
			wantErr:       false,
		},
		{
			name: "pod failed - should set sandbox to failed",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "failed-sandbox",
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "failed-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
				},
			},
			expectedPhase: agentsv1alpha1.SandboxFailed,
			wantErr:       false,
		},
		{
			name: "sandbox paused - should set to paused",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "paused-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: true,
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "paused-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			expectedPhase: agentsv1alpha1.SandboxPaused,
			wantErr:       false,
		},
		{
			name: "sandbox resuming - pod running transitions to running",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "resuming-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: false,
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPaused,
					Conditions: []metav1.Condition{
						{
							Type:               string(agentsv1alpha1.SandboxConditionPaused),
							Status:             metav1.ConditionTrue,
							Reason:             agentsv1alpha1.SandboxPausedReasonStopPauseSucceed,
							LastTransitionTime: metav1.Now(),
						},
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "resuming-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			expectedPhase: agentsv1alpha1.SandboxRunning,
			wantErr:       false,
		},
		{
			name: "sandbox with shutdownTime in past - should be deleted",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "shutdown-sandbox",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					ShutdownTime: &metav1.Time{Time: time.Now().Add(-1 * time.Hour)},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
				},
			},
			pod:           nil,
			expectedPhase: agentsv1alpha1.SandboxRunning,
			wantErr:       false,
		},
		{
			name: "sandbox with pauseTime in past - should be paused",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "pause-time-sandbox",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					PauseTime: &metav1.Time{Time: time.Now().Add(-1 * time.Hour)},
					Paused:    false,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pause-time-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			expectedPhase: agentsv1alpha1.SandboxRunning,
			wantErr:       false,
		},
		{
			name: "sandbox with shutdownTime in future - should requeue",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "future-shutdown-sandbox",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					ShutdownTime: &metav1.Time{Time: time.Now().Add(10 * time.Minute)},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPending,
				},
			},
			pod:                nil,
			expectedPhase:      agentsv1alpha1.SandboxPending,
			wantErr:            false,
			expectRequeue:      false,
			expectRequeueAfter: 0,
		},
		{
			name: "pod not found but sandbox running - should set to failed",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "pod-missing-sandbox",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
				},
			},
			pod:           nil,
			expectedPhase: agentsv1alpha1.SandboxFailed,
			wantErr:       false,
		},
		{
			name: "sandbox with volumeClaimTemplates - should create PVCs",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "pvc-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
						VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
							{
								ObjectMeta: metav1.ObjectMeta{
									Name: "data",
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
			},
			pod:           nil,
			expectedPhase: "",
			wantErr:       false,
		},
		{
			name: "sandbox with invalid phase - should log and return",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "invalid-phase-sandbox",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPhase("InvalidPhase"),
				},
			},
			pod:           nil,
			expectedPhase: agentsv1alpha1.SandboxPhase("InvalidPhase"),
			wantErr:       false,
		},
		{
			name: "sandbox with both shutdownTime and pauseTime - should use minimum requeue time",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "both-times-sandbox",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					ShutdownTime: &metav1.Time{Time: time.Now().Add(10 * time.Minute)},
					PauseTime:    &metav1.Time{Time: time.Now().Add(5 * time.Minute)},
					Paused:       false,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPending,
				},
			},
			pod:                nil,
			expectedPhase:      agentsv1alpha1.SandboxPending,
			wantErr:            false,
			expectRequeueAfter: 0,
		},
		{
			name: "sandbox with annotations is nil - should create empty map",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "no-annotations-sandbox",
					Namespace:   "default",
					Annotations: nil,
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
			},
			pod:           nil,
			expectedPhase: "",
			wantErr:       false,
		},
		{
			name: "sandbox with volumeClaimTemplates error - should return error",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "error-pvc-sandbox",
					Namespace: "default",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
						VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
							{
								ObjectMeta: metav1.ObjectMeta{
									Name: "", // Empty name will cause error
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
			},
			pod:           nil,
			expectedPhase: "",
			wantErr:       true,
		},
		{
			name: "sandbox pending with pod completed - shouldRequeue true",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "completed-pod-sandbox",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPending,
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "completed-pod-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodSucceeded,
				},
			},
			expectedPhase: agentsv1alpha1.SandboxSucceeded,
			wantErr:       false,
		},
		{
			name: "high priority sandbox - should trigger updateHighCreatingSandbox",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "high-priority-sandbox",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
					Annotations: map[string]string{
						agentsv1alpha1.SandboxAnnotationPriority: "1",
					},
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPending,
				},
			},
			pod:           nil,
			expectedPhase: agentsv1alpha1.SandboxPending,
			wantErr:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := []client.Object{}
			if tt.sandbox != nil {
				objects = append(objects, tt.sandbox)
			}
			if tt.pod != nil {
				if len(tt.pod.OwnerReferences) == 0 {
					tt.pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(tt.sandbox, agentsv1alpha1.SandboxControllerKind)}
				}
				objects = append(objects, tt.pod)
			}
			fakeRecorder := record.NewFakeRecorder(100)
			client := fake.NewClientBuilder().WithScheme(scheme).
				WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(objects...).Build()
			rl := core.NewRateLimiter()
			reconciler := &SandboxReconciler{
				Client: client,
				Scheme: scheme,
				controls: core.NewSandboxControl(core.SandboxControlArgs{
					Client:      client,
					Recorder:    fakeRecorder,
					RateLimiter: rl,
					PodControl:  core.NewPodControl(client, fakeRecorder, core.GeneratePodFromSandbox),
				}),
				checkpointControl: core.NewCheckpointControl(client, fakeRecorder),
				rateLimiter:       rl,
			}
			req := ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      tt.sandbox.Name,
					Namespace: tt.sandbox.Namespace,
				},
			}
			if tt.sandbox != nil {
				key := utils.GetControllerKey(tt.sandbox)
				core.ScaleExpectation.DeleteExpectations(key)
				t.Cleanup(func() { core.ScaleExpectation.DeleteExpectations(key) })
			}

			result, err := reconciler.Reconcile(context.Background(), req)
			if (err != nil) != tt.wantErr {
				t.Errorf("SandboxReconciler.Reconcile() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			// Check if error expectations match
			if tt.wantErr && err == nil {
				t.Errorf("Expected error but got none")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("Unexpected error: %v", err)
			}

			// If no error and sandbox exists, verify status was updated
			if !tt.wantErr && tt.sandbox != nil {
				updatedSandbox := &agentsv1alpha1.Sandbox{}
				err = client.Get(context.TODO(), req.NamespacedName, updatedSandbox)
				if err != nil {
					t.Errorf("Failed to get updated sandbox: %v", err)
				} else if tt.expectedPhase != "" && updatedSandbox.Status.Phase != tt.expectedPhase {
					t.Errorf("Expected sandbox phase %v, got %v", tt.expectedPhase, updatedSandbox.Status.Phase)
				}
			}

			// Verify requeue expectations if applicable
			if tt.expectRequeue && result.Requeue == false {
				t.Errorf("Expected requeue but got no requeue")
			}
			if tt.expectRequeueAfter > 0 && result.RequeueAfter <= 0 {
				t.Errorf("Expected requeue after %v, but got %v", tt.expectRequeueAfter, result.RequeueAfter)
			}
		})
	}
}

func newReclaimReconciler(t *testing.T, box *agentsv1alpha1.Sandbox, funcs interceptor.Funcs, others ...client.Object) *SandboxReconciler {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(box).
		WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
		WithObjects(box).WithObjects(others...).WithInterceptorFuncs(funcs).Build()
	recorder := record.NewFakeRecorder(20)
	rateLimiter := core.NewRateLimiter()
	t.Cleanup(func() {
		core.ResourceVersionExpectations.Delete(box)
		core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
	})
	return &SandboxReconciler{
		Client: cli, Scheme: scheme, recorder: recorder, rateLimiter: rateLimiter,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client: cli, APIReader: cli, Recorder: recorder, RateLimiter: rateLimiter,
			PodControl: core.NewPodControl(cli, recorder, core.GeneratePodFromSandbox),
		}),
	}
}

func reclaimTestSandbox(name string) *agentsv1alpha1.Sandbox {
	return &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: "default", UID: types.UID(name + "-uid"),
	}}
}

func reclaimTestPod(owner *agentsv1alpha1.Sandbox, name string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: owner.Namespace, UID: "pod-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, agentsv1alpha1.SandboxControllerKind)},
	}}
}

func reclaimTestTemplate() *corev1.PodTemplateSpec {
	return &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}}}
}

func reconcileAndRead(t *testing.T, ctx context.Context, r *SandboxReconciler, box *agentsv1alpha1.Sandbox) ctrl.Result {
	t.Helper()
	key := client.ObjectKeyFromObject(box)
	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, r.Get(ctx, key, box))
	return result
}

func TestReconcile_ColdStartPodNameConflict(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		prefix                 string
		cacheMiss, failBinding bool
	}{
		{name: "use Sandbox prefix", prefix: "cold-pool-"},
		{name: "default conflict not yet in cache", cacheMiss: true},
		{name: "recover generated Pod after binding write fails", prefix: "cold-pool-", failBinding: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			box := reclaimTestSandbox("cold-start")
			box.GenerateName, box.Spec.Template = tt.prefix, reclaimTestTemplate()
			recipient := reclaimTestSandbox("recipient")
			other := reclaimTestPod(recipient, box.Name)
			// The controller reference can follow a non-controller owner.
			other.OwnerReferences = append([]metav1.OwnerReference{
				{APIVersion: "v1", Kind: "Node", Name: "worker", UID: "node-uid"},
			}, other.OwnerReferences...)
			key := client.ObjectKeyFromObject(box)
			req := ctrl.Request{NamespacedName: key}
			funcs := interceptor.Funcs{}
			if tt.failBinding {
				funcs = failStatusWrite(1, 2)
			}
			miss := tt.cacheMiss
			var created string
			funcs.Get = func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				require.NotEqual(t, recipient.Name, k.Name, "the Pod controller reference is sufficient")
				if _, ok := obj.(*corev1.Pod); ok && miss && (k == key || k.Name == created) {
					return apierrors.NewNotFound(corev1.Resource("pods"), k.Name)
				}
				return c.Get(ctx, k, obj, opts...)
			}
			funcs.Create = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				pod, ok := obj.(*corev1.Pod)
				if !ok || pod.Name != "" {
					return c.Create(ctx, obj, opts...)
				}
				require.Empty(t, created, "retry must reuse the generated Pod")
				require.Equal(t, cmp.Or(tt.prefix, utils.GenerateSandboxName(box.Name)), pod.GenerateName)
				pod.UID = "generated-uid"
				if err := c.Create(ctx, obj, opts...); err != nil {
					return err
				}
				created = pod.Name
				return nil
			}
			r := newReclaimReconciler(t, box, funcs, other)
			if miss {
				_, err := r.Reconcile(ctx, req)
				require.ErrorContains(t, err, "read existing Pod")
				miss = false
			}
			_, err := r.Reconcile(ctx, req)
			if tt.failBinding {
				require.ErrorContains(t, err, "status write failed")
				require.NoError(t, r.Get(ctx, key, box))
				require.Empty(t, box.Status.PodInfo.Name)
				require.NoError(t, r.Delete(ctx, other))
				miss = true
				require.Positive(t, reconcileAndRead(t, ctx, r, box).RequeueAfter)
				miss = false
				_, err = r.Reconcile(ctx, req)
				require.ErrorContains(t, err, "status write failed")
				require.Zero(t, reconcileAndRead(t, ctx, r, box).RequeueAfter)
			} else {
				require.NoError(t, err)
				require.NoError(t, r.Get(ctx, key, box))
				require.NoError(t, r.Get(ctx, key, other))
				require.Equal(t, recipient.UID, metav1.GetControllerOf(other).UID)
			}
			require.NotEmpty(t, created)
			require.Equal(t, created, box.Status.PodInfo.Name)
			require.Zero(t, reconcileAndRead(t, ctx, r, box).RequeueAfter)
			require.EqualValues(t, "generated-uid", box.Status.PodInfo.PodUID)
			require.Empty(t, core.ScaleExpectation.GetExpectations(utils.GetControllerKey(box)))
		})
	}

	recipient := reclaimTestSandbox("recipient")
	previous := metav1.NewControllerRef(reclaimTestSandbox("cold-start"), agentsv1alpha1.SandboxControllerKind)
	for _, tt := range []struct {
		name  string
		owner *metav1.OwnerReference
		phase corev1.PodPhase
	}{
		{name: "previous generation", owner: previous},
		{name: "terminal Pod from previous generation", owner: previous, phase: corev1.PodFailed},
		{name: "ownerless Pod"},
		{name: "another API group", owner: metav1.NewControllerRef(recipient, schema.GroupVersionKind{Group: "other.io", Version: "v1", Kind: "Sandbox"})},
		{name: "another controller", owner: metav1.NewControllerRef(recipient, schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "ReplicaSet"})},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			box := reclaimTestSandbox("cold-start")
			box.UID, box.Spec.Template = "current-uid", reclaimTestTemplate()
			box.Spec.ShutdownTime = ptr.To(metav1.NewTime(time.Now().Add(2 * time.Minute)))
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: box.Namespace, Name: box.Name, UID: "occupied"}}
			pod.Status.Phase = cmp.Or(tt.phase, corev1.PodRunning)
			if tt.owner != nil {
				pod.OwnerReferences = []metav1.OwnerReference{*tt.owner}
			}
			r := newReclaimReconciler(t, box, interceptor.Funcs{}, pod, recipient.DeepCopy())
			before := time.Now()
			result := reconcileAndRead(t, ctx, r, box)
			require.Equal(t, agentsv1alpha1.SandboxPending, box.Status.Phase)
			require.Empty(t, box.Status.PodInfo.Name)
			if tt.owner == previous {
				require.LessOrEqual(t, result.RequeueAfter, box.Spec.ShutdownTime.Sub(before))
				require.GreaterOrEqual(t, result.RequeueAfter, time.Until(box.Spec.ShutdownTime.Time))
			} else {
				require.Equal(t, time.Second, result.RequeueAfter)
			}

			// Both timers must still fire while the name is occupied.
			box.Spec.PauseTime = ptr.To(metav1.NewTime(time.Now().Add(-time.Minute)))
			require.NoError(t, r.Update(ctx, box))
			reconcileAndRead(t, ctx, r, box)
			require.True(t, box.Spec.Paused)
			box.Spec.ShutdownTime = box.Spec.PauseTime
			require.NoError(t, r.Update(ctx, box))
			key := client.ObjectKeyFromObject(box)
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
			require.NoError(t, err)
			require.True(t, apierrors.IsNotFound(r.Get(ctx, key, box)))
			require.NoError(t, r.Get(ctx, key, pod))
			require.EqualValues(t, "occupied", pod.UID)
		})
	}

	t.Run("external Pod policies respect Sandbox ownership", func(t *testing.T) {
		accept, ignore := acceptExternalSandboxPod, ignoreSandboxPodCompletion
		t.Cleanup(func() { acceptExternalSandboxPod, ignoreSandboxPodCompletion = accept, ignore })
		acceptExternalSandboxPod = func(*agentsv1alpha1.Sandbox, *corev1.Pod) bool { return true }
		ignoreSandboxPodCompletion = func(*corev1.Pod) bool { return true }

		box := reclaimTestSandbox("cold-start")
		box.Spec.Template = reclaimTestTemplate()
		pod := reclaimTestPod(recipient, box.Name)
		pod.Status.Phase = corev1.PodFailed
		r := newReclaimReconciler(t, box, interceptor.Funcs{}, pod)
		args := core.EnsureFuncArgs{Box: box}
		_, _, err := r.resolveSandboxPod(t.Context(), &args)
		require.NoError(t, err)
		require.Nil(t, args.Pod, "another Sandbox owns the Pod")

		require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(pod), pod))
		pod.OwnerReferences = nil
		require.NoError(t, r.Update(t.Context(), pod))
		args = core.EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()}
		_, blocked, err := r.resolveSandboxPod(t.Context(), &args)
		require.NoError(t, err)
		require.Nil(t, blocked)
		require.NotNil(t, args.Pod)
		require.Equal(t, pod.UID, args.Pod.UID)
		status, _ := r.calculateStatus(t.Context(), args)
		require.Equal(t, agentsv1alpha1.SandboxPending, status.Phase)
		status.Phase = agentsv1alpha1.SandboxRunning
		status, _ = r.calculateStatus(t.Context(), args)
		require.Equal(t, agentsv1alpha1.SandboxRunning, status.Phase)

		args.Pod = reclaimTestPod(box, box.Name)
		args.Pod.Status.Phase = corev1.PodFailed
		status, _ = r.calculateStatus(t.Context(), args)
		require.Equal(t, agentsv1alpha1.SandboxFailed, status.Phase)
	})
}

func TestReconcile_ReclaimDonorLock(t *testing.T) {
	for _, tt := range []struct {
		name                        string
		active, claimed, standalone bool
	}{
		{name: "receiver gone"},
		{name: "receiver still adopting", active: true},
		{name: "ordinary claim", claimed: true},
		{name: "standalone sandbox", standalone: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			donor := reclaimTestSandbox("donor")
			utils.LockSandbox(donor, "receiver-uid", "receiver")
			donor.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf] = "receiver"
			if !tt.standalone {
				pool := &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", UID: "pool-uid"}}
				donor.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(pool, agentsv1alpha1.SandboxSetControllerKind)}
			}
			if tt.claimed {
				donor.Labels = map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True}
				utils.LockSandbox(donor, "claim-lock", "user-a")
			}
			reconciler := newReclaimReconciler(t, donor, interceptor.Funcs{}, reclaimTestPod(donor, donor.Name))
			if tt.active {
				receiver := reclaimTestSandbox("receiver")
				receiver.Annotations = map[string]string{agentsv1alpha1.AnnotationReclaimAdoptedFrom: `{"donorName":"donor","donorUID":"donor-uid","podName":"donor","podUID":"pod-uid"}`}
				require.NoError(t, reconciler.Create(t.Context(), receiver))
			}

			stored := donor.DeepCopy()
			result := reconcileAndRead(t, t.Context(), reconciler, stored)
			if tt.active {
				require.Equal(t, time.Minute, result.RequeueAfter)
			} else {
				require.Zero(t, result)
			}
			if tt.active || tt.claimed || tt.standalone {
				require.Equal(t, donor.Annotations, stored.Annotations)
			} else {
				require.Empty(t, stored.Annotations)
			}
		})
	}
}

func TestReclaimPausedSandboxPreservesForeignPod(t *testing.T) {
	receiver := pausedReclaimSandbox()
	receiver.Spec.Paused = true
	receiver.Annotations = map[string]string{agentsv1alpha1.SandboxHashImmutablePart: "existing"}
	receiver.Status.PodInfo = agentsv1alpha1.PodInfo{Name: "donor", PodUID: "old-pod"}
	newOwner := reclaimTestSandbox("donor")
	newOwner.UID = "new-owner-uid"
	newPod := reclaimTestPod(newOwner, newOwner.Name)
	reconciler := newReclaimReconciler(t, receiver, interceptor.Funcs{}, newOwner, newPod)
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(receiver)})
	require.NoError(t, err)
	require.NoError(t, reconciler.Get(t.Context(), client.ObjectKeyFromObject(newPod), &corev1.Pod{}))
}

func TestReclaimTerminationDeletesTransferredPodBeforeStatusWrite(t *testing.T) {
	service := &agentsv1alpha1.SessionService{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "service", UID: "service-uid"},
	}
	now := metav1.Now()
	receiver := reclaimTestSandbox("receiver")
	receiver.DeletionTimestamp = &now
	receiver.Finalizers = []string{core.SandboxFinalizer, sessionbinding.SessionRetentionFinalizer}
	receiver.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(service, agentsv1alpha1.GroupVersion.WithKind("SessionService"))}
	receiver.Labels = map[string]string{sessionbinding.SessionServiceUIDLabel: string(service.UID)}
	receiver.Annotations = map[string]string{
		agentsv1alpha1.AnnotationReclaimAdoptedFrom: `{"donorName":"donor","donorUID":"donor-uid","podName":"adopted","podUID":"pod-uid"}`,
	}
	receiver.Spec.Template = reclaimTestTemplate()
	receiver.Status.Phase = agentsv1alpha1.SandboxResuming
	donor := reclaimTestSandbox("donor")
	utils.LockSandbox(donor, string(receiver.UID), receiver.Name)
	donor.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf] = receiver.Name
	pod := reclaimTestPod(receiver, "adopted")
	pod.ResourceVersion = "2"
	deleteErr := fmt.Errorf("injected Pod deletion failure")
	failDelete := true
	staleOwner := true
	reconciler := newReclaimReconciler(t, receiver, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if observed, ok := obj.(*corev1.Pod); ok && staleOwner && observed.UID == pod.UID {
				observed.ResourceVersion = "1"
				observed.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(donor, agentsv1alpha1.SandboxControllerKind)}
			}
			return nil
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*corev1.Pod); ok && failDelete {
				return deleteErr
			}
			return c.Delete(ctx, obj, opts...)
		},
	}, service, donor, pod)
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(receiver)}
	_, err := reconciler.Reconcile(t.Context(), req)
	require.True(t, apierrors.IsConflict(err), "expected conflict while Pod ownership was stale, got %v", err)
	staleOwner = false

	_, err = reconciler.Reconcile(t.Context(), req)
	require.ErrorIs(t, err, deleteErr)
	recorder := reconciler.recorder.(*record.FakeRecorder)
	assertNoSandboxRecorderEvent(t, recorder)
	var retained agentsv1alpha1.Sandbox
	require.NoError(t, reconciler.Get(t.Context(), req.NamespacedName, &retained))
	require.NotEmpty(t, retained.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
	require.Contains(t, retained.Finalizers, core.SandboxFinalizer)
	// Clearing the template must not bypass cleanup of an interrupted transfer.
	retained.Spec.Template = nil
	require.NoError(t, reconciler.Update(t.Context(), &retained))
	failDelete = false

	for range 2 {
		_, err := reconciler.Reconcile(t.Context(), req)
		require.NoError(t, err)
	}
	require.NoError(t, reconciler.Get(t.Context(), req.NamespacedName, &retained))
	assertSandboxRecorderEvent(t, recorder, corev1.EventTypeNormal+" "+eventReasonSandboxTerminating, "from phase Resuming")
	assertNoSandboxRecorderEvent(t, recorder)
	require.NotContains(t, retained.Finalizers, core.SandboxFinalizer)
	require.Contains(t, retained.Finalizers, sessionbinding.SessionRetentionFinalizer)
	require.Empty(t, retained.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
	var remaining corev1.Pod
	err = reconciler.Get(t.Context(), client.ObjectKeyFromObject(pod), &remaining)
	require.True(t, apierrors.IsNotFound(err), "expected the adopted pod to be deleted, got %v", err)
}

func pausedReclaimSandbox() *agentsv1alpha1.Sandbox {
	box := reclaimTestSandbox("receiver")
	box.Labels = map[string]string{agentsv1alpha1.LabelSandboxPool: "pool-a"}
	box.Spec.PauseStrategy = &agentsv1alpha1.PauseStrategy{Type: agentsv1alpha1.PauseStrategyReclaim}
	box.Spec.Template = reclaimTestTemplate()
	box.Status.Phase = agentsv1alpha1.SandboxPaused
	box.Status.Conditions = []metav1.Condition{{
		Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue,
	}}
	return box
}

func failStatusWrite(at ...int) interceptor.Funcs {
	n := 0
	return interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if sub == "status" {
				n++
				if slices.Contains(at, n) {
					return fmt.Errorf("status write failed")
				}
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	}
}

func TestReconcile_ReclaimHandoff(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		marked                bool
		failAt                int
		failRetirement        bool
		cancelAfterBinding    bool
		pauseDuringBinding    bool
		pvcDuringConfirmation bool
	}{
		{name: "ready in one reconcile"},
		{name: "pause during binding", marked: true, pauseDuringBinding: true},
		{name: "cancel after binding", cancelAfterBinding: true},
		{name: "add PVC before resume confirmation", marked: true, pvcDuringConfirmation: true},
		{name: "retry binding", failAt: 1},
		{name: "retry binding after saved marker", marked: true, failAt: 1},
		{name: "retry donor cleanup after binding", failRetirement: true},
		{name: "retry resume confirmation", marked: true, failAt: 2},
		{name: "retry ready", marked: true, failAt: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			box := pausedReclaimSandbox()
			box.Generation = 1
			box.Finalizers = []string{core.SandboxFinalizer}
			box.Spec.ShutdownTime = ptr.To(metav1.NewTime(time.Now().Add(time.Hour)))
			_, donor, pod := testutils.NewReclaimHandoff()
			donor.Spec.Runtimes = nil
			box.Spec.Template.Spec.Containers[0].Image = "busybox:old"
			box.Labels["team"] = "alpha"
			box.Spec.Template.Labels = map[string]string{"team": "alpha"}
			box.Spec.Template.Annotations = map[string]string{"note": "from-claim"}
			_, immutable := revision.HashPodTemplate(box.Spec.Template)
			runtimeURL, inits := testutils.NewInitRecorder(t, nil)
			box.Annotations = map[string]string{
				agentsv1alpha1.SandboxHashImmutablePart:         immutable,
				agentsv1alpha1.AnnotationRuntimeURL:             runtimeURL,
				agentsv1alpha1.AnnotationInitRuntimeRequest:     `{"envVars":{"CLAIM_ENV":"from-claim"}}`,
				agentsv1alpha1.AnnotationUpdatedMetadataInClaim: `{"labels":["team"],"annotations":["note"]}`,
				"note": "from-claim",
			}
			t.Cleanup(func() { core.ResourceVersionExpectations.Delete(pod) })
			if tt.marked {
				box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] = `{"donorName":"donor","donorUID":"donor-uid","podName":"warm-pod","podUID":"pod-uid"}`
			}

			var steps []string
			ctx := logf.IntoContext(t.Context(), funcr.NewJSON(func(line string) {
				var entry map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &entry))
				if entry["podUID"] != string(pod.UID) {
					return
				}
				for key, name := range map[string]string{"receiver": box.Name, "donor": donor.Name, "pod": pod.Name} {
					require.Equal(t, map[string]any{"name": name, "namespace": box.Namespace}, entry[key])
				}
				require.Equal(t, box.Labels[agentsv1alpha1.LabelSandboxPool], entry["pool"])
				steps = append(steps, entry["msg"].(string))
			}, funcr.Options{}))
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			var writes []*agentsv1alpha1.Sandbox
			first := true
			var funcs interceptor.Funcs
			if tt.failAt > 0 {
				funcs = failStatusWrite(tt.failAt)
			} else {
				funcs.SubResourcePatch = func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if (tt.pauseDuringBinding && len(writes) == 0) || (tt.pvcDuringConfirmation && first && len(writes) == 1) {
						require.NoError(t, c.Get(ctx, req.NamespacedName, box))
						if tt.pauseDuringBinding {
							box.Spec.Paused = true
						} else {
							box.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
						}
						box.Generation++
						require.NoError(t, c.Update(ctx, box))
					}
					if err := c.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
						return err
					}
					writes = append(writes, obj.(*agentsv1alpha1.Sandbox).DeepCopy())
					if tt.cancelAfterBinding {
						cancel()
					}
					return nil
				}
			}
			if tt.failRetirement {
				funcs.Delete = func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if first && obj.GetUID() == donor.UID {
						return fmt.Errorf("donor cleanup failed")
					}
					return c.Delete(ctx, obj, opts...)
				}
			}
			// The two informers can observe the transfer in either order.
			var stale client.Object
			podReads := 0
			funcs.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == pod.Name {
					podReads++
				}
				if sb, ok := obj.(*agentsv1alpha1.Sandbox); ok && stale == box && key == req.NamespacedName {
					box.DeepCopyInto(sb)
					return nil
				}
				if cached, ok := obj.(*corev1.Pod); ok && stale == pod && key.Name == pod.Name {
					pod.DeepCopyInto(cached)
					return nil
				}
				if first && len(writes) > 0 && (key.Name == donor.Name || key.Name == pod.Name) {
					return fmt.Errorf("cache has not observed transfer of %s", key)
				}
				return c.Get(ctx, key, obj, opts...)
			}
			r := newReclaimReconciler(t, box, funcs, donor, pod)
			waitForCache := func(lagging client.Object) {
				t.Helper()
				stale = lagging
				result, err := r.Reconcile(ctx, req)
				stale = nil
				require.NoError(t, err)
				require.Positive(t, result.RequeueAfter)
				require.LessOrEqual(t, result.RequeueAfter, expectations.ExpectationTimeout)
			}
			result, err := r.Reconcile(ctx, req)
			first = false
			if tt.marked {
				require.Equal(t, 1, podReads, "reuse the Pod read for the saved selection")
			} else {
				require.Equal(t, 2, podReads, "only the candidate scan and final check read the Pod")
			}
			if tt.failAt == 0 {
				require.NotEmpty(t, writes)
				require.Equal(t, pod.UID, writes[0].Status.PodInfo.PodUID)
				if tt.marked {
					require.Equal(t, agentsv1alpha1.SandboxResuming, writes[0].Status.Phase)
					require.Zero(t, writes[0].Status.ReclaimCount)
					require.Empty(t, inits())
				}
			}
			switch {
			case tt.pvcDuringConfirmation:
				require.True(t, apierrors.IsConflict(err), "expected a conflict on resume confirmation, got %v", err)
				require.NoError(t, r.Get(ctx, req.NamespacedName, box))
				require.Equal(t, agentsv1alpha1.SandboxResuming, box.Status.Phase)
				require.Contains(t, box.Finalizers, core.SandboxFinalizer)
				reconcileAndRead(t, ctx, r, box)
				require.Zero(t, box.Status.ReclaimCount)
				require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimColdStart, sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionResumed)).Reason)
				require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), pod))
				return
			case tt.cancelAfterBinding, tt.pauseDuringBinding:
				require.Len(t, writes, 1)
				if tt.cancelAfterBinding {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.NoError(t, err)
					require.True(t, writes[0].Spec.Paused)
				}
				require.NoError(t, r.Get(t.Context(), req.NamespacedName, box))
				require.NotEmpty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
				if tt.pauseDuringBinding {
					reconcileAndRead(t, ctx, r, box)
					require.Equal(t, agentsv1alpha1.SandboxResuming, box.Status.Phase)
					require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(pod), pod)))
					reconcileAndRead(t, ctx, r, box)
					require.Equal(t, agentsv1alpha1.SandboxPaused, box.Status.Phase)
					require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
					require.Zero(t, box.Status.ReclaimCount)
				}
				return
			case tt.failAt > 0, tt.failRetirement:
				if tt.failRetirement {
					require.ErrorContains(t, err, "donor cleanup failed")
					require.NotEmpty(t, writes[0].Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
				} else {
					require.ErrorContains(t, err, "status write failed")
				}
				if tt.failAt == 1 {
					require.Equal(t, []string{"Locked Reclaim donor", "Transferred Reclaim Pod ownership"}, steps)
					require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(donor), donor))
					waitForCache(box)

					// The receiver cache has caught up, but only the marker names the Pod.
					require.NoError(t, r.Get(ctx, req.NamespacedName, box))
					require.Empty(t, box.Status.PodInfo.Name)
					require.NotEmpty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
					if !tt.marked {
						// Model the generation bump from the receiver template patch.
						box.Generation++
						require.NoError(t, r.Update(ctx, box))
					}
				}
				waitForCache(pod)
				// A retry can need separate passes for binding, resume and initialization.
				for step := range 3 {
					podReads = 0
					reconcileAndRead(t, ctx, r, box)
					if (tt.failAt == 1 || tt.failRetirement) && step == 0 {
						require.Equal(t, 1, podReads, "reuse the Pod checked at the gate")
					}
					if sandboxobservation.Ready(box) {
						break
					}
				}
			default:
				require.NoError(t, err)
				require.Len(t, writes, 2)
				require.Greater(t, result.RequeueAfter, time.Minute, "a successful handoff should keep only the shutdown timer")
				satisfied, _ := core.ResourceVersionExpectations.IsSatisfied(writes[0])
				require.False(t, satisfied, "a cached intermediate status must still wait for the last write")
				require.EqualValues(t, 1, writes[0].Status.ReclaimCount)
				require.Equal(t, metav1.ConditionFalse, sandboxobservation.Condition(&writes[0].Status, string(agentsv1alpha1.RuntimeInitialized)).Status)
			}
			require.Equal(t, []string{"Locked Reclaim donor", "Transferred Reclaim Pod ownership", "Saved Reclaim Pod binding"}, steps)
			require.NoError(t, r.Get(ctx, req.NamespacedName, box))
			require.True(t, sandboxobservation.Ready(box))
			requests := inits()
			require.NotEmpty(t, requests)
			for _, request := range requests {
				require.Equal(t, "from-claim", request.EnvVars["CLAIM_ENV"])
			}
			require.EqualValues(t, 1, box.Status.ReclaimCount)
			require.Equal(t, donor.Spec.Template.Spec, box.Spec.Template.Spec)
			hash, _ := revision.HashPodTemplate(box.Spec.Template)
			require.Equal(t, hash, box.Status.UpdateRevision)
			require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
			require.Empty(t, box.Finalizers)
			require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(donor), donor)))
			pods := &corev1.PodList{}
			require.NoError(t, r.List(ctx, pods))
			require.Len(t, pods.Items, 1)
			require.Equal(t, pod.UID, pods.Items[0].UID)
			require.Equal(t, hash, pods.Items[0].Labels[agentsv1alpha1.PodLabelTemplateHash])
			for _, meta := range []*metav1.ObjectMeta{&box.ObjectMeta, &box.Spec.Template.ObjectMeta, &pods.Items[0].ObjectMeta} {
				require.Equal(t, "alpha", meta.Labels["team"])
				require.Equal(t, "from-claim", meta.Annotations["note"])
			}
			if tt.failAt == 0 && !tt.failRetirement {
				// A pause can arrive as soon as Ready is published, before the owner change is visible.
				box.Spec.Paused = true
				require.NoError(t, r.Update(ctx, box))
				waitForCache(pod)
				reconcileAndRead(t, ctx, r, box)
				require.Equal(t, agentsv1alpha1.SandboxPaused, box.Status.Phase)
				require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(pod), pod)))
			}
		})
	}
}

func TestReconcile_RecoversColdPodAfterFailedBindingWrite(t *testing.T) {
	ctx := t.Context()
	box := pausedReclaimSandbox()
	box.Status.PodInfo.Name = "old-donor-pod"
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
	reconciler := newReclaimReconciler(t, box, failStatusWrite(1))
	_, err := reconciler.Reconcile(ctx, req)
	require.ErrorContains(t, err, "status write failed")
	pod := &corev1.Pod{}
	require.NoError(t, reconciler.Get(ctx, req.NamespacedName, pod))
	require.True(t, utils.IsPodOwnedBySandbox(pod, box))
	pod.Status.Phase = corev1.PodRunning
	require.NoError(t, reconciler.Status().Update(ctx, pod))

	// The retry must find the replacement before waiting for its creation event.
	require.Zero(t, reconcileAndRead(t, ctx, reconciler, box).RequeueAfter)
	require.Equal(t, pod.Name, box.Status.PodInfo.Name)
	require.Equal(t, agentsv1alpha1.SandboxRunning, box.Status.Phase)
}

func pendingReclaimDelivery() (*agentsv1alpha1.Sandbox, *corev1.Pod) {
	box := pausedReclaimSandbox()
	box.Status.Phase = agentsv1alpha1.SandboxResuming
	hash, immutable := revision.HashPodTemplate(box.Spec.Template)
	box.Status.UpdateRevision = hash
	box.Annotations = map[string]string{agentsv1alpha1.SandboxHashImmutablePart: immutable}
	box.Status.Conditions = append(box.Status.Conditions, metav1.Condition{
		Type: string(agentsv1alpha1.SandboxConditionResumed), Status: metav1.ConditionFalse,
		Reason: agentsv1alpha1.SandboxResumeReasonReclaimDrift, LastTransitionTime: metav1.Now(),
	})
	_, donor, warm := testutils.NewReclaimHandoff()
	warm.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, agentsv1alpha1.SandboxControllerKind)}
	box.Status.PodInfo = donor.Status.PodInfo
	return box, warm
}

type reclaimCleanupCase struct {
	name                             string
	path                             string // Empty for a ready Pod on the same revision.
	conflictAt                       string
	editInit, pause, inPlace         bool
	overlap                          bool
	failDelete, failInit, rejectEdit bool
	wantInits                        int
}

func TestReclaimHandoffCleanup(t *testing.T) {
	for _, tc := range []reclaimCleanupCase{
		{name: "ordinary same revision wake", wantInits: 1},
		{name: "refresh template and bind during init", path: "drift", overlap: true, wantInits: 1},
		{name: "bind and clean up during init with CSI", path: "CSI", overlap: true, wantInits: 1},
		{name: "missing CSI volume blocks Ready after token refresh", path: "missingPV", overlap: true, wantInits: 1},
		{name: "delete during init before binding", conflictAt: "delete", overlap: true, wantInits: 1},
		{name: "delete during init after binding", path: "CSI", conflictAt: "deleteAfterBinding", overlap: true, wantInits: 1},
		{name: "delete before recording token expiration", path: "CSI", conflictAt: "deleteAfterCleanup", overlap: true, wantInits: 1},
		{name: "pause after token refresh", path: "CSI", conflictAt: "ready", pause: true, wantInits: 1},
		{name: "configuration change after token refresh on retry", path: "CSI", failInit: true, conflictAt: "ready", editInit: true, wantInits: 3},
		{name: "donor deletion failure blocks Ready", failDelete: true, wantInits: 2},
		{name: "retry failed runtime init", failInit: true, wantInits: 2},
		{name: "retry rejected handshake before CSI credentials", path: "CSI", failInit: true, wantInits: 2},
		{name: "retry token refresh during in-place upgrade", path: "CSI", failInit: true, inPlace: true, wantInits: 2},
		{name: "retry interrupted template refresh", path: "drift", conflictAt: "template", wantInits: 2},
		{name: "configuration change during init retry", failInit: true, conflictAt: "ready", editInit: true, wantInits: 3},
		{name: "pause during init retry", failInit: true, conflictAt: "ready", pause: true, wantInits: 2},
		{name: "CSI retries after cleanup conflict", path: "CSI", conflictAt: "cleanup", wantInits: 2},
		{name: "cleanup before installer upgrade takes over", path: "installer", wantInits: 1},
		{name: "Pod loses readiness during transfer", path: "waitForPodReady", wantInits: 1},
		{name: "retry cleanup while waiting for Pod readiness", path: "waitForPodReady", conflictAt: "cleanup", wantInits: 1},
		{name: "init container status still pending", path: "waitForInitContainer", wantInits: 1},
		{name: "concurrent metadata write", conflictAt: "cleanup", wantInits: 2},
		{name: "initialization request changes during cleanup", conflictAt: "cleanup", editInit: true, wantInits: 2},
		{name: "runtime rejects updated init request", conflictAt: "cleanup", editInit: true, rejectEdit: true, wantInits: 2},
		{name: "initialization request changes after cleanup", conflictAt: "ready", editInit: true, wantInits: 2},
		{name: "pause after cleanup", conflictAt: "ready", pause: true, wantInits: 1},
		{name: "retry cleanup after revision change", path: "drift", conflictAt: "cleanup", wantInits: 2},
		{name: "retry combined status write", conflictAt: "binding", wantInits: 2},
		{name: "pause after confirmation before cleanup", conflictAt: "cleanup", pause: true, wantInits: 1},
	} {
		t.Run(tc.name, tc.run)
	}
}

func (tc reclaimCleanupCase) waitsForPod() bool {
	return tc.path == "waitForPodReady" || tc.path == "waitForInitContainer"
}

func (tc reclaimCleanupCase) confirmed() bool {
	return !tc.waitsForPod() && tc.conflictAt != "binding" && tc.conflictAt != "template"
}

func (tc reclaimCleanupCase) run(t *testing.T) {
	run, r := tc.setup(t)
	ctx, box := t.Context(), run.box
	before := histogramSampleCount(t, sandboxResumeDuration, box.Namespace)
	reconcile := func() error {
		key := client.ObjectKeyFromObject(box)
		_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		require.NoError(t, r.Get(ctx, key, box))
		return err
	}
	err := reconcile()
	if strings.HasPrefix(tc.conflictAt, "delete") {
		require.True(t, apierrors.IsConflict(err))
		require.NotNil(t, box.DeletionTimestamp)
		markerCleared := box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] == ""
		require.Equal(t, tc.conflictAt == "deleteAfterCleanup", markerCleared)
		require.Empty(t, box.Annotations[identity.AgentKeyTokenRefreshStatus])
		if tc.conflictAt == "delete" {
			require.Empty(t, run.phases)
		} else {
			require.Equal(t, []agentsv1alpha1.SandboxPhase{agentsv1alpha1.SandboxRunning}, run.phases)
		}
		for range 2 {
			require.NoError(t, reconcile())
		}
		require.True(t, run.retired)
		require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(run.pod), run.pod)))
		require.NotContains(t, box.Finalizers, core.SandboxFinalizer)
		require.False(t, sandboxobservation.Ready(box))
		require.EqualValues(t, len(run.phases), box.Status.ReclaimCount)
		require.Len(t, run.inits(), tc.wantInits)
		return
	}
	if tc.failInit || tc.path == "missingPV" {
		require.False(t, sandboxobservation.Ready(box))
		initialized := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.RuntimeInitialized))
		require.NotNil(t, initialized)
		require.Equal(t, metav1.ConditionFalse, initialized.Status)
		require.Equal(t, agentsv1alpha1.SandboxConditionRuntimeInitReasonFailed, initialized.Reason)
		switch tc.path {
		case "missingPV":
			require.ErrorContains(t, err, "failed to generate csi mount options config")
			require.NotEmpty(t, box.Annotations[identity.AgentKeyTokenRefreshStatus])
			require.Len(t, run.inits(), tc.wantInits)
			return
		case "CSI":
			require.ErrorContains(t, err, "/init returned status 401")
			require.Empty(t, box.Annotations[identity.AgentKeyTokenRefreshStatus])
		default:
			require.ErrorContains(t, err, "/init returned status 400")
		}
		if tc.inPlace {
			// The transferred Pod has reached its target revision while /init is pending.
			box.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate}
			require.NoError(t, r.Update(ctx, box))
			box.Status.Phase = agentsv1alpha1.SandboxUpgrading
			utils.SetSandboxCondition(&box.Status, metav1.Condition{
				Type: string(agentsv1alpha1.SandboxConditionUpgrading), Status: metav1.ConditionFalse,
				Reason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
			})
			require.NoError(t, r.Status().Update(ctx, box))
		}
		err = reconcile()
	}
	if tc.conflictAt != "" || tc.failDelete {
		run.checkInterruption(t, err, before)
		if tc.rejectEdit {
			require.ErrorContains(t, reconcile(), "/init returned status 401")
			require.False(t, sandboxobservation.Ready(box))
			require.Len(t, run.inits(), tc.wantInits)
			require.Equal(t, "updated", run.inits()[1].EnvVars["REV"])
			return
		}
		if !tc.waitsForPod() {
			require.NoError(t, reconcile())
		}
		if !tc.failDelete {
			require.Equal(t, "keep", box.Labels["concurrent"])
		}
	} else {
		require.NoError(t, err)
		require.Equal(t, 1, run.writes)
	}

	if tc.pause {
		require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		require.Equal(t, agentsv1alpha1.SandboxPaused, box.Status.Phase)
		require.Contains(t, box.Finalizers, core.SandboxFinalizer)
		require.Len(t, run.inits(), tc.wantInits)
		return
	}
	if tc.confirmed() {
		expected := []agentsv1alpha1.SandboxPhase{agentsv1alpha1.SandboxRunning, agentsv1alpha1.SandboxRunning}
		if tc.failInit {
			expected = append(expected, agentsv1alpha1.SandboxRunning)
		}
		require.Equal(t, expected, run.phases)
		require.Equal(t, before, histogramSampleCount(t, sandboxResumeDuration, box.Namespace))
	} else {
		run.finishResuming(t, r)
	}
	require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
	require.Equal(t, tc.path != "installer", sandboxobservation.Ready(box))
	require.Equal(t, []string{"example.com/keep"}, box.Finalizers)
	require.EqualValues(t, 1, box.Status.ReclaimCount)
	require.Len(t, run.inits(), tc.wantInits)
	if tc.editInit {
		require.Equal(t, "updated", run.inits()[tc.wantInits-1].EnvVars["REV"])
	}
	if tc.path == "CSI" {
		require.NotEmpty(t, box.Annotations[identity.AgentKeyTokenRefreshStatus])
	}
	if tc.path == "installer" {
		require.True(t, meta.IsStatusConditionTrue(box.Status.Conditions, string(agentsv1alpha1.RuntimeInitialized)))
		reconcileAndRead(t, ctx, r, box)
		require.Equal(t, agentsv1alpha1.SandboxUpgrading, box.Status.Phase)
		require.Equal(t, "v2", box.Status.UpgradingPatchVersion)
		require.False(t, sandboxobservation.Ready(box))
	}
}

type reclaimCleanupRun struct {
	reclaimCleanupCase
	box                      *agentsv1alpha1.Sandbox
	pod                      *corev1.Pod
	inits                    func() []runtimeconfig.InitRuntimeOptions
	phases                   []agentsv1alpha1.SandboxPhase
	writes                   int
	initStarted, cleanupDone chan struct{}
	retired                  bool
}

func (tc reclaimCleanupCase) setup(t *testing.T) (*reclaimCleanupRun, *SandboxReconciler) {
	t.Helper()
	box := pausedReclaimSandbox()
	box.Finalizers = []string{core.SandboxFinalizer, "example.com/keep"}
	_, donor, pod := testutils.NewReclaimHandoff()
	t.Cleanup(func() { core.ResourceVersionExpectations.Delete(pod) })
	donor.Spec.Runtimes = nil
	box.Status.UpdateRevision = donor.Status.UpdateRevision
	box.Annotations = map[string]string{agentsv1alpha1.AnnotationInitRuntimeRequest: "{}"}
	switch tc.path {
	case "CSI", "missingPV":
		box.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig] = "[]"
		if tc.path == "missingPV" {
			box.Annotations[agentsv1alpha1.AnnotationCSIVolumeConfig] = `[{"pvName":"missing","mountPath":"/data"}]`
		}
		box.Annotations[identity.AnnotationAgentName] = "reclaim-test"
	case "installer":
		box.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{
			Type: agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate, PatchVersion: "v2",
			Installer: &agentsv1alpha1.InstallerSpec{Image: "installer:v2"},
		}
	case "drift":
		box.Spec.Template.Spec.Containers[0].Image = "busybox:old"
		box.Status.UpdateRevision, _ = revision.HashPodTemplate(box.Spec.Template)
	case "waitForInitContainer":
		pod.Spec.InitContainers = []corev1.Container{{Name: "setup", Image: "busybox"}}
	case "", "waitForPodReady": // Readiness can change during the Pod patch.
	default:
		t.Fatalf("unrecognized handoff path %q", tc.path)
	}

	run := &reclaimCleanupRun{
		reclaimCleanupCase: tc, box: box, pod: pod,
		initStarted: make(chan struct{}), cleanupDone: make(chan struct{}),
	}
	box.Annotations[agentsv1alpha1.AnnotationRuntimeURL], run.inits = testutils.NewInitRecorder(t, run.onInit)
	failDelete := tc.failDelete
	r := newReclaimReconciler(t, box, interceptor.Funcs{
		Patch: run.patch,
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetUID() != donor.UID {
				return c.Delete(ctx, obj, opts...)
			}
			if failDelete {
				failDelete = false
				return errors.New("donor delete failed")
			}
			if err := c.Delete(ctx, obj, opts...); err != nil {
				return err
			}
			run.retired = true
			return nil
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if len(run.phases) == 0 && !tc.waitsForPod() && tc.path != "installer" {
				if err := run.waitForInit(); err != nil {
					return err
				}
				if tc.conflictAt == "delete" {
					if err := c.Delete(ctx, box); err != nil {
						return err
					}
				}
			}
			beforeBinding := tc.conflictAt == "binding" && len(run.phases) == 0
			beforeReady := tc.conflictAt == "ready" && len(run.phases) == run.initAttempt()
			if (beforeBinding || beforeReady) && box.Labels["concurrent"] == "" {
				if err := run.interfere(ctx, c); err != nil {
					return err
				}
			}
			if err := c.SubResource(sub).Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			run.recordStatus(t, obj.(*agentsv1alpha1.Sandbox))
			if tc.conflictAt == "deleteAfterBinding" && len(run.phases) == 1 {
				return c.Delete(ctx, box)
			}
			return nil
		},
	}, donor, pod)
	return run, r
}

func (run *reclaimCleanupRun) checkInterruption(t *testing.T, err error, before uint64) {
	t.Helper()
	box := run.box
	if run.failDelete {
		require.ErrorContains(t, err, "donor delete failed")
		require.Zero(t, run.writes)
	} else {
		require.True(t, apierrors.IsConflict(err), "expected conflict, got %v", err)
	}
	cleaned := run.conflictAt == "ready"
	require.Equal(t, cleaned, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom] == "")
	require.Equal(t, !cleaned, slices.Contains(box.Finalizers, core.SandboxFinalizer))
	require.False(t, sandboxobservation.Ready(box))
	if !run.waitsForPod() {
		require.Len(t, run.inits(), run.initAttempt())
		require.False(t, meta.IsStatusConditionTrue(box.Status.Conditions, string(agentsv1alpha1.RuntimeInitialized)))
	} else {
		require.Empty(t, run.inits())
	}
	if run.conflictAt == "binding" || run.conflictAt == "template" {
		require.Zero(t, run.writes)
		require.Zero(t, box.Status.ReclaimCount)
		require.Empty(t, box.Status.PodInfo.PodUID)
		require.Equal(t, before, histogramSampleCount(t, sandboxResumeDuration, box.Namespace))
	} else if run.confirmed() {
		require.EqualValues(t, 1, box.Status.ReclaimCount)
	}
}

func (run *reclaimCleanupRun) finishResuming(t *testing.T, r *SandboxReconciler) {
	t.Helper()
	ctx, box, pod := t.Context(), run.box, run.pod
	require.Equal(t, agentsv1alpha1.SandboxResuming, box.Status.Phase)
	require.Contains(t, box.Finalizers, core.SandboxFinalizer)
	require.Zero(t, box.Status.ReclaimCount)
	if run.waitsForPod() {
		require.Empty(t, run.inits())
		require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(pod), pod))
		pod.Status.Conditions[0].Status = corev1.ConditionTrue
		if run.path == "waitForInitContainer" {
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "setup", Image: "busybox"}}
		}
		require.NoError(t, r.Status().Update(ctx, pod))
	}
	reconcileAndRead(t, ctx, r, box)
	reconcileAndRead(t, ctx, r, box)
}

func (run *reclaimCleanupRun) initAttempt() int {
	if run.failInit {
		return 2
	}
	return 1
}

func (run *reclaimCleanupRun) waitForInit() error {
	select {
	case <-run.initStarted:
		return nil
	case <-time.After(2 * time.Second):
		return errors.New("handoff write did not overlap /init")
	}
}

func (run *reclaimCleanupRun) onInit(ctx context.Context) int {
	first := len(run.inits()) == 1
	if first {
		close(run.initStarted)
	}
	if first && run.overlap {
		select {
		case <-run.cleanupDone:
		case <-ctx.Done():
			return http.StatusRequestTimeout
		}
	}
	switch {
	case run.rejectEdit && !first, run.failInit && first && run.path == "CSI":
		return http.StatusUnauthorized
	case run.failInit && first:
		return http.StatusBadRequest
	default:
		return http.StatusNoContent
	}
}

func (run *reclaimCleanupRun) interfere(ctx context.Context, c client.Client) error {
	box := run.box
	if err := c.Get(ctx, client.ObjectKeyFromObject(box), box); err != nil {
		return err
	}
	box.Labels["concurrent"] = "keep"
	box.Spec.Paused = run.pause
	if run.editInit {
		box.Annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] = `{"envVars":{"REV":"updated"}}`
	}
	return c.Update(ctx, box)
}

func (run *reclaimCleanupRun) patch(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	sb, ok := obj.(*agentsv1alpha1.Sandbox)
	receiver := ok && sb.UID == run.box.UID
	switch {
	case receiver && run.conflictAt == "deleteAfterCleanup" && sb.Annotations[identity.AgentKeyTokenRefreshStatus] != "":
		if err := c.Delete(ctx, run.box); err != nil {
			return err
		}
	case receiver && run.path == "drift" && run.box.Labels["concurrent"] == "" &&
		sb.Spec.Template.Spec.Containers[0].Image == run.pod.Spec.Containers[0].Image && sb.Status.PodInfo.PodUID == "":
		if err := run.waitForInit(); err != nil {
			return err
		}
		if run.conflictAt == "template" {
			if err := run.interfere(ctx, c); err != nil {
				return err
			}
		}
	case receiver && sb.Status.PodInfo.PodUID == run.pod.UID && sb.Annotations[identity.AgentKeyTokenRefreshStatus] == "":
		if !run.retired {
			return errors.New("receiver cleanup preceded donor deletion")
		}
		run.writes++
		switch {
		case run.writes > 1:
			return c.Patch(ctx, obj, patch, opts...)
		case run.overlap && run.conflictAt != "deleteAfterBinding":
			defer close(run.cleanupDone)
		case run.conflictAt == "cleanup":
			if err := run.interfere(ctx, c); err != nil {
				return err
			}
		}
	}
	if err := c.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	if p, ok := obj.(*corev1.Pod); ok && run.path == "waitForPodReady" && p.UID == run.pod.UID {
		p.Status.Conditions[0].Status = corev1.ConditionFalse
		return c.Status().Update(ctx, p)
	}
	return nil
}

func (run *reclaimCleanupRun) recordStatus(t *testing.T, saved *agentsv1alpha1.Sandbox) {
	t.Helper()
	run.phases = append(run.phases, saved.Status.Phase)
	if sandboxobservation.Ready(saved) {
		require.NotEqual(t, "installer", run.path, "must not deliver a Pod before installing v2")
		require.Empty(t, saved.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		require.NotContains(t, saved.Finalizers, core.SandboxFinalizer)
		require.True(t, meta.IsStatusConditionTrue(saved.Status.Conditions, string(agentsv1alpha1.RuntimeInitialized)))
	}
	if len(run.phases) == 1 && run.confirmed() {
		require.Equal(t, agentsv1alpha1.SandboxRunning, saved.Status.Phase)
		require.True(t, meta.IsStatusConditionTrue(saved.Status.Conditions, string(agentsv1alpha1.SandboxConditionResumed)))
		require.Nil(t, sandboxobservation.Condition(&saved.Status, string(agentsv1alpha1.SandboxConditionPaused)))
		require.True(t, meta.IsStatusConditionFalse(saved.Status.Conditions, string(agentsv1alpha1.RuntimeInitialized)))
		require.Equal(t, run.pod.UID, saved.Status.PodInfo.PodUID)
		require.EqualValues(t, 1, saved.Status.ReclaimCount)
		require.False(t, sandboxobservation.Ready(saved))
		require.Contains(t, saved.Finalizers, core.SandboxFinalizer)
		require.NotEmpty(t, saved.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		if run.path == "installer" {
			require.Empty(t, run.inits())
		}
	}
}

// A failed delete leaves a confirmed binding and a locked donor. The
// replacement blocks Pod actions, but must not block transfer cleanup.
func TestReclaimHandoffCleanupWithForeignPod(t *testing.T) {
	run, r := (reclaimCleanupCase{failDelete: true}).setup(t)
	ctx, box := t.Context(), run.box
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)})
	require.ErrorContains(t, err, "donor delete failed")
	require.NoError(t, r.Delete(ctx, run.pod))
	other := reclaimTestPod(reclaimTestSandbox("other"), run.pod.Name)
	other.UID = "replacement"
	require.NoError(t, r.Create(ctx, other))

	reconcileAndRead(t, ctx, r, box)
	require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
	require.Equal(t, []string{"example.com/keep"}, box.Finalizers)
	require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: "donor"}, &agentsv1alpha1.Sandbox{})))
	require.False(t, sandboxobservation.Ready(box))
	require.Len(t, run.inits(), 1)
	got := &corev1.Pod{}
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(other), got))
	require.Equal(t, other, got)
}

func TestReconcile_ReclaimInterruptedDelivery(t *testing.T) {
	t.Run("paused again", func(t *testing.T) {
		ctx := t.Context()
		box, warm := pendingReclaimDelivery()
		box.Spec.Paused = true
		r := newReclaimReconciler(t, box, interceptor.Funcs{}, warm)
		reconcileAndRead(t, ctx, r, box)
		require.Zero(t, box.Status.ReclaimCount)
		require.Equal(t, agentsv1alpha1.SandboxPaused, box.Status.Phase)
		require.Nil(t, sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionResumed)))
		require.Equal(t, metav1.ConditionFalse, sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionPaused)).Status)
		// An immediate wake must still finish deleting the interrupted Pod.
		box.Spec.Paused = false
		require.NoError(t, r.Update(ctx, box))
		reconcileAndRead(t, ctx, r, box)
		require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(warm), warm)))
	})

	t.Run("template edit follows normal upgrade after resume", func(t *testing.T) {
		ctx := t.Context()
		box, warm := pendingReclaimDelivery()
		box.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate}
		box.Spec.Template.Spec.Containers[0].Image = "new-image:2"
		r := newReclaimReconciler(t, box, interceptor.Funcs{}, warm)
		reconcileAndRead(t, ctx, r, box)
		require.Equal(t, agentsv1alpha1.SandboxRunning, box.Status.Phase)
		require.EqualValues(t, 1, box.Status.ReclaimCount)
		require.Equal(t, warm.Labels[agentsv1alpha1.PodLabelTemplateHash], box.Status.UpdateRevision)
		reconcileAndRead(t, ctx, r, box)
		require.Equal(t, agentsv1alpha1.SandboxUpgrading, box.Status.Phase)
	})

	for _, transferred := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused again before binding was persisted/transferred=%t", transferred), func(t *testing.T) {
			ctx := t.Context()
			box := pausedReclaimSandbox()
			donor := reclaimTestSandbox("donor")
			pod := reclaimTestPod(donor, "warm-pod")
			box.Spec.Paused = true
			box.Annotations = map[string]string{agentsv1alpha1.AnnotationReclaimAdoptedFrom: `{"donorName":"donor","donorUID":"donor-uid","podName":"warm-pod","podUID":"pod-uid"}`}
			utils.LockSandbox(donor, string(box.UID), box.Name)
			donor.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf] = box.Name
			if transferred {
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, agentsv1alpha1.SandboxControllerKind)}
			}
			cli := newReclaimReconciler(t, box, interceptor.Funcs{}, donor, pod)
			reconcileAndRead(t, ctx, cli, box)
			err := cli.Get(ctx, client.ObjectKeyFromObject(donor), donor)
			if transferred {
				require.True(t, apierrors.IsNotFound(err))
				require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(pod), pod)))
				reconcileAndRead(t, ctx, cli, box)
			} else {
				require.NoError(t, err)
				require.Empty(t, donor.Annotations[agentsv1alpha1.AnnotationLock])
				require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), pod))
				require.True(t, utils.IsPodOwnedBySandbox(pod, donor))
			}
			require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
			require.Zero(t, box.Status.ReclaimCount)
		})
	}
}

func TestReconcile_ReclaimWaitsForPodReady(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*corev1.Pod)
	}{
		{"not ready", func(p *corev1.Pod) { p.Status.Conditions[0].Status = corev1.ConditionFalse }},
		{"readiness missing", func(p *corev1.Pod) { p.Status.Conditions = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			box, warm := pendingReclaimDelivery()
			resumed := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionResumed))
			resumed.LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Minute))
			ready := warm.Status.Conditions[0]
			tc.change(warm)
			r := newReclaimReconciler(t, box, interceptor.Funcs{}, warm)

			require.Equal(t, ctrl.Result{}, reconcileAndRead(t, ctx, r, box))
			require.Equal(t, agentsv1alpha1.SandboxResuming, box.Status.Phase)
			require.Zero(t, box.Status.ReclaimCount)
			require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimDrift,
				sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionResumed)).Reason)

			require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(warm), warm))
			warm.Status.Conditions = []corev1.PodCondition{ready}
			require.NoError(t, r.Status().Update(ctx, warm))
			require.Zero(t, reconcileAndRead(t, ctx, r, box).RequeueAfter)
			require.Equal(t, agentsv1alpha1.SandboxRunning, box.Status.Phase)
			require.Equal(t, warm.UID, box.Status.PodInfo.PodUID)
			require.EqualValues(t, 1, box.Status.ReclaimCount)
		})
	}
}

func TestReconcile_ReclaimColdFallback(t *testing.T) {
	ctx := t.Context()
	box, warm := pendingReclaimDelivery()
	box.Status.ReclaimCount = 1
	warm.Labels[agentsv1alpha1.PodLabelTemplateHash] = "unexpected-revision"
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
	funcs := failStatusWrite(1)
	funcs.List = func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
		return fmt.Errorf("cold fallback must not pick another donor")
	}
	r := newReclaimReconciler(t, box, funcs, warm)
	_, err := r.Reconcile(ctx, req)
	require.ErrorContains(t, err, "status write failed")

	// Neither a failed status write nor the reconcile persisting the decision may delete the Pod.
	reconcileAndRead(t, ctx, r, box)
	require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimColdStart, sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionResumed)).Reason)
	require.NoError(t, r.Get(ctx, client.ObjectKeyFromObject(warm), warm))
	for range 2 {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.True(t, apierrors.IsNotFound(r.Get(ctx, client.ObjectKeyFromObject(warm), warm)))
	cold := &corev1.Pod{}
	require.NoError(t, r.Get(ctx, req.NamespacedName, cold))
	require.True(t, utils.IsPodOwnedBySandbox(cold, box))
	cold.Status.Phase = corev1.PodRunning
	require.NoError(t, r.Status().Update(ctx, cold))
	reconcileAndRead(t, ctx, r, box)
	require.Equal(t, agentsv1alpha1.SandboxRunning, box.Status.Phase)
	require.Equal(t, cold.Name, box.Status.PodInfo.Name)
	require.EqualValues(t, 1, box.Status.ReclaimCount)
}

func TestReconcile_ReclaimColdStartsWithoutPolling(t *testing.T) {
	ctx := t.Context()
	box := pausedReclaimSandbox()
	box.Status.PodInfo.Name = "previous-donor-pod"
	key := client.ObjectKeyFromObject(box)
	r := newReclaimReconciler(t, box, interceptor.Funcs{})
	require.Zero(t, reconcileAndRead(t, ctx, r, box).RequeueAfter)
	require.Equal(t, agentsv1alpha1.SandboxResuming, box.Status.Phase)
	cond := sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionResumed))
	require.NotNil(t, cond)
	require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimNoStock, cond.Reason)
	pod := &corev1.Pod{}
	require.NoError(t, r.Get(ctx, key, pod))
	require.True(t, utils.IsPodOwnedBySandbox(pod, box))
	require.Equal(t, pod.Name, box.Status.PodInfo.Name)
	require.Zero(t, box.Status.ReclaimCount)
	assertSandboxRecorderEvent(t, r.recorder.(*record.FakeRecorder), corev1.EventTypeNormal, cond.Reason)
}

func TestSandboxReconciler_updateSandboxStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	status := func(phase agentsv1alpha1.SandboxPhase, ip string, ready bool) agentsv1alpha1.SandboxStatus {
		result := agentsv1alpha1.SandboxStatus{Phase: phase, PodInfo: agentsv1alpha1.PodInfo{PodIP: ip}}
		if ready {
			result.Conditions = []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}
		}
		return result
	}
	running := status(agentsv1alpha1.SandboxRunning, "10.0.0.1", true)
	pending := status(agentsv1alpha1.SandboxPending, "10.0.0.1", false)
	messageChanged := *running.DeepCopy()
	messageChanged.Message = "still running"
	withPodMetadata := *running.DeepCopy()
	withPodMetadata.PodInfo.NodeName = "worker-1"
	withPodMetadata.PodInfo.PodUID = "pod-uid"
	withPodMetadata.PodInfo.Labels = map[string]string{"app": "sandbox"}
	withPodMetadata.PodInfo.Annotations = map[string]string{"example.com/key": "value"}
	clearedIPWithMetadata := *withPodMetadata.DeepCopy()
	clearedIPWithMetadata.PodInfo.PodIP = ""
	pauseTime := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	pauseStarted := *running.DeepCopy()
	pauseStarted.Conditions = append(pauseStarted.Conditions, metav1.Condition{
		Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionFalse,
		LastTransitionTime: metav1.NewTime(pauseTime),
	})
	pauseCompleted := status(agentsv1alpha1.SandboxPaused, "10.0.0.1", true)
	pauseCompleted.Conditions = append(pauseCompleted.Conditions, metav1.Condition{
		Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue,
		LastTransitionTime: metav1.NewTime(pauseTime.Add(time.Second)),
	})
	tests := []struct {
		name               string
		oldStatus          agentsv1alpha1.SandboxStatus
		newStatus          agentsv1alpha1.SandboxStatus
		wantSync           bool
		disabled           bool
		paused             bool
		pool               bool
		unlabeled          bool
		templateBuild      bool
		invalidUID         bool
		patchErr           error
		syncErr            error
		waitForDeadline    bool
		verifyCompletion   bool
		reservedFailed     bool
		reserveDuringPatch bool
	}{
		{name: "addressless status update", oldStatus: status(agentsv1alpha1.SandboxPending, "", false), newStatus: status(agentsv1alpha1.SandboxRunning, "", false)},
		{name: "routable after startup", oldStatus: pending, newStatus: running, wantSync: true},
		{name: "Ready becomes true", oldStatus: status(agentsv1alpha1.SandboxRunning, "10.0.0.1", false), newStatus: running, wantSync: true},
		{name: "Ready becomes false", oldStatus: running, newStatus: status(agentsv1alpha1.SandboxRunning, "10.0.0.1", false), wantSync: true},
		{name: "first traffic address", oldStatus: status(agentsv1alpha1.SandboxRunning, "", true), newStatus: running, wantSync: true},
		{name: "traffic address removed", oldStatus: running, newStatus: status(agentsv1alpha1.SandboxRunning, "", true), wantSync: true},
		{name: "clearing address preserves Pod metadata", oldStatus: withPodMetadata, newStatus: clearedIPWithMetadata, wantSync: true},
		{name: "clearing address with sync disabled", oldStatus: withPodMetadata, newStatus: clearedIPWithMetadata, disabled: true},
		{name: "nonempty address changes", oldStatus: running, newStatus: status(agentsv1alpha1.SandboxRunning, "10.0.0.2", true), wantSync: true},
		{name: "address changes while unroutable", oldStatus: pending, newStatus: status(agentsv1alpha1.SandboxPending, "10.0.0.2", false), wantSync: true},
		{name: "entering pause", oldStatus: running, newStatus: status(agentsv1alpha1.SandboxPaused, "10.0.0.1", true), wantSync: true},
		{name: "resume completes", oldStatus: status(agentsv1alpha1.SandboxResuming, "10.0.0.1", true), newStatus: running, wantSync: true},
		{name: "upgrade starts", oldStatus: running, newStatus: status(agentsv1alpha1.SandboxUpgrading, "10.0.0.1", true), wantSync: true},
		{name: "failed CR is not sent as a deletion", oldStatus: running, newStatus: status(agentsv1alpha1.SandboxFailed, "10.0.0.1", false)},
		{name: "succeeded CR is not sent as a deletion", oldStatus: running, newStatus: status(agentsv1alpha1.SandboxSucceeded, "10.0.0.1", false)},
		{name: "retained failure status update sends deletion", oldStatus: pending, newStatus: running, reservedFailed: true, wantSync: true},
		{name: "retained failure message-only change sends deletion", oldStatus: running, newStatus: messageChanged, reservedFailed: true, wantSync: true},
		{name: "failure retained during status patch sends deletion", oldStatus: pending, newStatus: running, reserveDuringPatch: true, wantSync: true},
		{name: "undelivered retained failure sends only a deletion", oldStatus: pending, newStatus: running, unlabeled: true, reserveDuringPatch: true, wantSync: true},
		{name: "unroutable transitions do not sync", oldStatus: pending, newStatus: status(agentsv1alpha1.SandboxPaused, "10.0.0.1", false)},
		{name: "message-only change does not sync", oldStatus: running, newStatus: messageChanged},
		{name: "identical status does not patch", oldStatus: running, newStatus: running},
		{name: "already paused spec does not sync", oldStatus: running, newStatus: status(agentsv1alpha1.SandboxPaused, "10.0.0.1", true), paused: true},
		{name: "undelivered pool instance does not sync", oldStatus: pending, newStatus: running, pool: true},
		{name: "standalone instance syncs", oldStatus: pending, newStatus: running, unlabeled: true, wantSync: true},
		{name: "build worker syncs its upload route", oldStatus: pending, newStatus: running, unlabeled: true, templateBuild: true, wantSync: true},
		{name: "active sync disabled", oldStatus: pending, newStatus: running, disabled: true},
		{name: "invalid projection preserves status write", oldStatus: pending, newStatus: running, invalidUID: true},
		{name: "send failure preserves status write", oldStatus: pending, newStatus: running, wantSync: true, syncErr: fmt.Errorf("peer unavailable")},
		{name: "send deadline preserves status write", oldStatus: pending, newStatus: running, wantSync: true, waitForDeadline: true},
		{name: "sync precedes completion accounting", oldStatus: pauseStarted, newStatus: pauseCompleted, wantSync: true, verifyCompletion: true},
		{name: "Patch NotFound does not send", oldStatus: pending, newStatus: running, patchErr: apierrors.NewNotFound(agentsv1alpha1.Resource("sandboxes"), "test-sandbox")},
		{name: "Patch failure does not send", oldStatus: pending, newStatus: running, patchErr: apierrors.NewForbidden(agentsv1alpha1.Resource("sandboxes"), "test-sandbox", fmt.Errorf("denied"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sandbox", Namespace: "default", UID: "uid-sandbox", ResourceVersion: "10",
					Labels: map[string]string{
						agentsv1alpha1.LabelSandboxID:        "opaque-sandbox-id",
						agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True,
					},
					Annotations: map[string]string{agentsv1alpha1.AnnotationRuntimeAccessToken: "test-token"},
				},
				Status: tt.oldStatus,
			}
			box.Spec.Paused = tt.paused
			if tt.templateBuild {
				version := &agentsv1alpha1.SandboxTemplate{ObjectMeta: metav1.ObjectMeta{Name: "version", UID: "version-uid"}}
				box.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(version, agentsv1alpha1.SandboxTemplateControllerKind)}
			}
			if tt.reservedFailed {
				box.Labels[agentsv1alpha1.LabelSandboxReservedFailed] = agentsv1alpha1.True
			}
			if tt.verifyCompletion {
				box.Namespace = "route-sync-completion"
				t.Cleanup(func() {
					forgetSandboxCreationResult(box.Namespace, box.Name)
					DeleteSandboxMetrics(box.Namespace, box.Name)
					sandboxPauseTotal.DeleteLabelValues(box.Namespace, metricResultSuccess)
					sandboxPauseDuration.DeleteLabelValues(box.Namespace)
				})
			}
			if tt.pool {
				box.Labels[agentsv1alpha1.LabelSandboxIsClaimed] = agentsv1alpha1.False
				box.OwnerReferences = []metav1.OwnerReference{{APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "SandboxSet", Name: "pool", UID: "pool-uid", Controller: ptr.To(true)}}
			}
			if tt.unlabeled {
				delete(box.Labels, agentsv1alpha1.LabelSandboxIsClaimed)
			}
			if tt.invalidUID {
				box.UID = ""
			}
			core.ResourceVersionExpectations.Delete(box)
			t.Cleanup(func() { core.ResourceVersionExpectations.Delete(box) })
			patches := 0
			fc := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(box).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						patches++
						if tt.patchErr != nil {
							return tt.patchErr
						}
						if tt.reserveDuringPatch {
							retained := &agentsv1alpha1.Sandbox{}
							require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), retained))
							base := retained.DeepCopy()
							retained.Labels[agentsv1alpha1.LabelSandboxReservedFailed] = agentsv1alpha1.True
							require.NoError(t, c.Patch(ctx, retained, client.MergeFrom(base)))
						}
						return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
					},
				}).Build()
			r := &SandboxReconciler{Client: fc, Scheme: scheme}
			var sent []sandboxroute.Route
			if !tt.disabled {
				r.syncRouteWithPeers = func(ctx context.Context, route sandboxroute.Route) error {
					persisted := &agentsv1alpha1.Sandbox{}
					require.NoError(t, fc.Get(ctx, client.ObjectKeyFromObject(box), persisted))
					if tt.reservedFailed || tt.reserveDuringPatch {
						assert.Equal(t, sandboxroute.Route{
							Namespace: persisted.Namespace, Name: persisted.Name,
							ResourceVersion: persisted.ResourceVersion, State: sandboxstate.Dead,
						}, route, "withdrawal carries only the persisted resource key and version")
					} else {
						expected, err := crroute.FromSandbox(persisted)
						require.NoError(t, err)
						assert.Equal(t, expected, route, "must send the full route persisted by the API server")
						assert.Equal(t, tt.templateBuild, route.TemplateBuild)
					}
					assert.NotEqual(t, "10", route.ResourceVersion)
					if tt.verifyCompletion {
						assert.Zero(t, counterValue(t, sandboxPauseTotal, box.Namespace, metricResultSuccess), "completion must be counted after route sync")
					}
					deadline, ok := ctx.Deadline()
					assert.True(t, ok, "active sync must have a deadline")
					assert.LessOrEqual(t, time.Until(deadline), controllerRouteSyncTimeout)
					sent = append(sent, route)
					if tt.waitForDeadline {
						<-ctx.Done()
						assert.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
						return ctx.Err()
					}
					return tt.syncErr
				}
			}
			err := r.updateSandboxStatus(t.Context(), tt.newStatus, box)
			if tt.patchErr != nil && !apierrors.IsNotFound(tt.patchErr) {
				require.ErrorIs(t, err, tt.patchErr)
			} else {
				require.NoError(t, err)
			}
			wantCount := 0
			if tt.wantSync {
				wantCount = 1
			}
			assert.Len(t, sent, wantCount)
			if tt.verifyCompletion {
				assert.Equal(t, float64(1), counterValue(t, sandboxPauseTotal, box.Namespace, metricResultSuccess), "old status must remain available for completion accounting")
			}
			if tt.oldStatus.Phase == tt.newStatus.Phase && tt.name == "identical status does not patch" {
				assert.Zero(t, patches)
			} else {
				assert.Equal(t, 1, patches)
			}
			persisted := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fc.Get(t.Context(), client.ObjectKeyFromObject(box), persisted))
			if tt.patchErr != nil {
				assert.Equal(t, tt.oldStatus, box.Status)
				assert.Equal(t, "10", box.ResourceVersion)
				assert.True(t, apiequality.Semantic.DeepEqual(tt.oldStatus, persisted.Status), "persisted status differs: want=%#v got=%#v", tt.oldStatus, persisted.Status)
			} else {
				assert.True(t, apiequality.Semantic.DeepEqual(tt.newStatus, persisted.Status), "persisted status differs: want=%#v got=%#v", tt.newStatus, persisted.Status)
			}
		})
	}
}

func TestSandboxReconciler_updateSandboxStatusRecordsPhaseEvent(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name           string
		oldStatus      agentsv1alpha1.SandboxStatus
		newStatus      agentsv1alpha1.SandboxStatus
		expectEvent    bool
		expectPrefix   string
		expectContains string
	}{
		{
			name:      "records start message for initial pending phase",
			oldStatus: agentsv1alpha1.SandboxStatus{},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPending,
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxPending",
			expectContains: "Start sandbox",
		},
		{
			name: "records started message when pending sandbox becomes running",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPending,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxRunning",
			expectContains: "Sandbox started",
		},
		{
			name: "records resume message when paused sandbox becomes resuming",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPaused,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxResuming,
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxResuming",
			expectContains: "Resume sandbox",
		},
		{
			name: "records resume message when paused sandbox becomes running",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPaused,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxRunning",
			expectContains: "Resume sandbox",
		},
		{
			name: "records resume message when resuming sandbox becomes running",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxResuming,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxRunning",
			expectContains: "Sandbox resumed",
		},
		{
			name: "records pause message when running sandbox becomes paused",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPaused,
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxPaused",
			expectContains: "Pause sandbox",
		},
		{
			name: "records upgrade message when running sandbox becomes upgrading",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxUpgrading",
			expectContains: "Upgrade sandbox",
		},
		{
			name: "records upgraded message when upgrading sandbox becomes running",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxRunning",
			expectContains: "Sandbox upgraded",
		},
		{
			name: "records recycle message when running sandbox becomes recycling",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxRecycling",
			expectContains: "Recycle sandbox",
		},
		{
			name: "records recycled message when recycling sandbox becomes running",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRecycling,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxRunning",
			expectContains: "Sandbox recycled",
		},
		{
			name: "records warning event when phase changes to failed",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase:   agentsv1alpha1.SandboxFailed,
				Message: "Pod status phase is Failed",
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeWarning + " SandboxFailed",
			expectContains: "Sandbox failed: Pod status phase is Failed",
		},
		{
			name: "records succeeded message when phase changes to succeeded",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase:   agentsv1alpha1.SandboxSucceeded,
				Message: "Pod status phase is Succeeded",
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxSucceeded",
			expectContains: "Sandbox succeeded: Pod status phase is Succeeded",
		},
		{
			name: "records generic message for unknown transition",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPhase("CustomOldPhase"),
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPhase("CustomNewPhase"),
			},
			expectEvent:    true,
			expectPrefix:   corev1.EventTypeNormal + " SandboxCustomNewPhase",
			expectContains: "Sandbox phase changed from CustomOldPhase to CustomNewPhase",
		},
		{
			name: "does not record event when only message changes",
			oldStatus: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			newStatus: agentsv1alpha1.SandboxStatus{
				Phase:   agentsv1alpha1.SandboxRunning,
				Message: "still running",
			},
			expectEvent: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder := record.NewFakeRecorder(10)
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: tt.oldStatus,
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
				WithObjects(sandbox).
				Build()
			reconciler := &SandboxReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				recorder: recorder,
			}

			err := reconciler.updateSandboxStatus(context.Background(), tt.newStatus, sandbox)
			assert.NoError(t, err)
			if tt.expectEvent {
				assertSandboxRecorderEvent(t, recorder, tt.expectPrefix, tt.expectContains)
			} else {
				assertNoSandboxRecorderEvent(t, recorder)
			}
		})
	}
}

func TestSandboxReconciler_recordSandboxTerminatingEvent(t *testing.T) {
	tests := []struct {
		name           string
		recorder       *record.FakeRecorder
		deleting       bool
		expectEvent    bool
		expectContains string
	}{
		{
			name:           "records terminating event for deleting sandbox",
			recorder:       record.NewFakeRecorder(10),
			deleting:       true,
			expectEvent:    true,
			expectContains: "Sandbox deletion is in progress from phase Running",
		},
		{
			name:        "does not record event without deletion timestamp",
			recorder:    record.NewFakeRecorder(10),
			deleting:    false,
			expectEvent: false,
		},
		{
			name:        "nil recorder is ignored",
			recorder:    nil,
			deleting:    true,
			expectEvent: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
				},
			}
			if tt.deleting {
				now := metav1.Now()
				sandbox.DeletionTimestamp = &now
			}
			var eventRecorder record.EventRecorder
			if tt.recorder != nil {
				eventRecorder = tt.recorder
			}
			reconciler := &SandboxReconciler{recorder: eventRecorder}

			reconciler.recordSandboxTerminatingEvent(sandbox)

			if tt.expectEvent {
				assertSandboxRecorderEvent(t, tt.recorder, corev1.EventTypeNormal+" "+eventReasonSandboxTerminating, tt.expectContains)
			} else if tt.recorder != nil {
				assertNoSandboxRecorderEvent(t, tt.recorder)
			}
		})
	}
}

func TestSandboxReconciler_handleTerminatingRecordsEventOnlyWhenDeletingPod(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()
	tests := []struct {
		name                   string
		pod                    *corev1.Pod
		expectEvent            bool
		expectFinalizerRemoved bool
		disabled               bool
		unlabeled              bool
		syncErr                error
		terminationErr         error
	}{
		{
			name: "records event when active pod is deleted",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
			},
			expectEvent: true,
		},
		{
			name: "does not record event when pod is already deleting",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-sandbox",
					Namespace:         "default",
					DeletionTimestamp: &now,
					Finalizers:        []string{"fake-finalizer"},
				},
			},
			expectEvent: false,
		},
		{
			name:                   "does not record event when removing finalizer after pod is gone",
			pod:                    nil,
			expectEvent:            false,
			expectFinalizerRemoved: true,
		},
		{name: "sync failure does not roll back finalizer removal", expectFinalizerRemoved: true, syncErr: fmt.Errorf("peer unavailable")},
		{name: "deletion is synced even when finalizer removal fails", terminationErr: fmt.Errorf("finalizer patch failed")},
		{name: "disabled sync still removes finalizer", expectFinalizerRemoved: true, disabled: true},
		{name: "standalone route is withdrawn before removing the finalizer", expectFinalizerRemoved: true, unlabeled: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deletionTime := metav1.Now()
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-sandbox",
					Namespace:         "default",
					DeletionTimestamp: &deletionTime,
					UID:               "sandbox-uid", ResourceVersion: "10",
					Finalizers: []string{core.SandboxFinalizer},
					Labels:     map[string]string{agentsv1alpha1.LabelSandboxIsClaimed: agentsv1alpha1.True},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
				},
			}
			if tt.unlabeled {
				delete(sandbox.Labels, agentsv1alpha1.LabelSandboxIsClaimed)
			}

			objects := []client.Object{sandbox}
			if tt.pod != nil {
				tt.pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(sandbox, agentsv1alpha1.SandboxControllerKind)}
				objects = append(objects, tt.pod)
			}
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if tt.terminationErr != nil {
							return tt.terminationErr
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			recorder := record.NewFakeRecorder(10)
			reconciler := &SandboxReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				recorder: recorder,
				controls: core.NewSandboxControl(core.SandboxControlArgs{
					Client:   fakeClient,
					Recorder: recorder,
				}),
			}

			sent := 0
			if !tt.disabled {
				reconciler.syncRouteWithPeers = func(ctx context.Context, route sandboxroute.Route) error {
					sent++
					observed := &agentsv1alpha1.Sandbox{}
					require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(sandbox), observed))
					assert.Contains(t, observed.Finalizers, core.SandboxFinalizer, "sync must precede finalizer removal")
					if tt.pod != nil {
						require.NoError(t, fakeClient.Get(ctx, client.ObjectKeyFromObject(tt.pod), &corev1.Pod{}), "sync must precede Pod deletion")
					}
					assert.Equal(t, sandbox.ResourceVersion, route.ResourceVersion)
					assert.Equal(t, sandbox.UID, route.UID)
					assert.NotEmpty(t, route.ResourceVersion)
					assert.Equal(t, sandboxstate.Dead, route.State)
					deadline, ok := ctx.Deadline()
					assert.True(t, ok)
					assert.LessOrEqual(t, time.Until(deadline), controllerRouteSyncTimeout)
					return tt.syncErr
				}
			}
			_, err := reconciler.handleTerminating(t.Context(), core.EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       sandbox,
				NewStatus: sandbox.Status.DeepCopy(),
			})
			if tt.terminationErr != nil {
				assert.ErrorIs(t, err, tt.terminationErr)
			} else {
				assert.NoError(t, err)
			}
			if tt.disabled {
				assert.Zero(t, sent)
			} else {
				assert.Equal(t, 1, sent)
			}

			if tt.expectEvent {
				assertSandboxRecorderEvent(t, recorder, corev1.EventTypeNormal+" "+eventReasonSandboxTerminating, "Sandbox deletion is in progress from phase Running")
			} else {
				assertNoSandboxRecorderEvent(t, recorder)
			}

			if tt.expectFinalizerRemoved {
				updatedSandbox := &agentsv1alpha1.Sandbox{}
				err := fakeClient.Get(context.Background(), types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace}, updatedSandbox)
				if apierrors.IsNotFound(err) {
					return
				}
				assert.NoError(t, err)
				assert.NotContains(t, updatedSandbox.Finalizers, core.SandboxFinalizer)
			}
		})
	}
}

func TestSandboxReconciler_handleTerminatingDeletesPodWithRetainedSessions(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		withPod, repairLabel bool
		delivered            bool
		reservedFailed       bool
	}{
		{name: "Pod present", withPod: true, delivered: true},
		{name: "Pod present during label repair", withPod: true, repairLabel: true, delivered: true},
		{name: "Pod gone", delivered: true},
		{name: "SessionService member without a public route", withPod: true},
		{name: "undelivered retained failure withdraws its old route", withPod: true, reservedFailed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			parent := &agentsv1alpha1.SessionService{ObjectMeta: metav1.ObjectMeta{
				Name: "test-service", Namespace: "default", UID: "service-uid",
			}}
			deletionTime := metav1.Now()
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-sandbox", Namespace: "default", UID: "sandbox-uid", ResourceVersion: "10",
					DeletionTimestamp: &deletionTime,
					Labels:            map[string]string{sessionbinding.SessionServiceUIDLabel: string(parent.UID)},
					Finalizers:        []string{core.SandboxFinalizer, sessionbinding.SessionRetentionFinalizer},
					OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(parent, agentsv1alpha1.GroupVersion.WithKind("SessionService"))},
					Annotations:       map[string]string{sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-29T00:00:00Z"}}`},
				},
			}
			if tc.repairLabel {
				delete(sandbox.Labels, sessionbinding.SessionServiceUIDLabel)
			}
			if tc.delivered {
				sandbox.Labels[agentsv1alpha1.LabelSandboxIsClaimed] = agentsv1alpha1.True
			}
			if tc.reservedFailed {
				sandbox.Labels[agentsv1alpha1.LabelSandboxReservedFailed] = agentsv1alpha1.True
			}
			wantSyncs := 0
			if tc.delivered || tc.reservedFailed {
				wantSyncs = 1
			}
			sandbox.Spec.Template = &corev1.PodTemplateSpec{}
			sandbox.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
			var pod *corev1.Pod
			objects := []client.Object{parent, sandbox}
			if tc.withPod {
				pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sandbox.Name, Namespace: sandbox.Namespace}}
				objects = append(objects, pod)
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			syncedRoutes := 0
			reconciler := &SandboxReconciler{
				Client: fakeClient, Scheme: scheme, recorder: record.NewFakeRecorder(10),
				controls: core.NewSandboxControl(core.SandboxControlArgs{Client: fakeClient}),
				syncRouteWithPeers: func(_ context.Context, route sandboxroute.Route) error {
					syncedRoutes++
					assert.Equal(t, sandboxstate.Dead, route.State)
					return nil
				},
			}
			args := core.EnsureFuncArgs{Pod: pod, Box: sandbox, NewStatus: sandbox.Status.DeepCopy()}
			result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sandbox)})
			var claims corev1.PersistentVolumeClaimList
			require.NoError(t, fakeClient.List(t.Context(), &claims))
			require.Empty(t, claims.Items, "deletion must not recreate a missing PVC")
			require.NoError(t, err)
			if tc.repairLabel {
				require.Equal(t, time.Second, result.RequeueAfter)
			} else {
				require.Zero(t, result)
			}
			assert.Equal(t, wantSyncs, syncedRoutes, "withdraw any public route before runtime cleanup")
			current := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(sandbox), current))
			assert.Contains(t, current.Finalizers, sessionbinding.SessionRetentionFinalizer)
			assert.Equal(t, sandbox.Annotations[sessionbinding.BindingsAnnotation], current.Annotations[sessionbinding.BindingsAnnotation])
			if tc.withPod {
				err = fakeClient.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})
				require.True(t, apierrors.IsNotFound(err), "retained sessions must not delay Pod deletion: %v", err)
			}

			args.Pod = nil
			args.Box, args.NewStatus = current, current.Status.DeepCopy()
			result, err = reconciler.handleTerminating(t.Context(), args)
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, result)
			assert.Equal(t, 2*wantSyncs, syncedRoutes)
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(sandbox), current))
			assert.NotContains(t, current.Finalizers, core.SandboxFinalizer)
			assert.Contains(t, current.Finalizers, sessionbinding.SessionRetentionFinalizer)
			assert.Equal(t, sandbox.Annotations[sessionbinding.BindingsAnnotation], current.Annotations[sessionbinding.BindingsAnnotation])

			// SessionService releases the retained CR after migration or invalidation.
			current.Annotations[sessionbinding.BindingsAnnotation] = "{}"
			controllerutil.RemoveFinalizer(current, sessionbinding.SessionRetentionFinalizer)
			require.NoError(t, fakeClient.Update(t.Context(), current))
			err = fakeClient.Get(t.Context(), client.ObjectKeyFromObject(sandbox), &agentsv1alpha1.Sandbox{})
			assert.True(t, apierrors.IsNotFound(err), "release must finish Sandbox cleanup: %v", err)
		})
	}
}

func TestSandboxReconciler_releaseOrphanedSessionRetentionOwnership(t *testing.T) {
	controller := true
	serviceOwner := metav1.OwnerReference{
		APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "SessionService",
		Name: "test-service", UID: "service-uid", Controller: &controller, BlockOwnerDeletion: &controller,
	}
	deletingParent := func() *agentsv1alpha1.SessionService {
		parent := &agentsv1alpha1.SessionService{ObjectMeta: metav1.ObjectMeta{
			Name: "test-service", Namespace: "default", UID: "service-uid",
			Finalizers: []string{metav1.FinalizerDeleteDependents},
		}}
		now := metav1.Now()
		parent.DeletionTimestamp = &now
		return parent
	}
	liveParent := &agentsv1alpha1.SessionService{ObjectMeta: metav1.ObjectMeta{
		Name: serviceOwner.Name, Namespace: "default", UID: serviceOwner.UID,
	}}
	tests := []struct {
		name     string
		owner    *metav1.OwnerReference
		parent   *agentsv1alpha1.SessionService
		released bool
		label    string
		repair   bool
	}{
		{name: "missing owner releases", released: true},
		{name: "missing parent releases", owner: &serviceOwner, released: true},
		{
			name:  "replaced parent UID releases",
			owner: &serviceOwner,
			parent: &agentsv1alpha1.SessionService{ObjectMeta: metav1.ObjectMeta{
				Name: "test-service", Namespace: "default", UID: "replacement-uid",
			}},
			released: true,
		},
		{name: "live parent retains", owner: &serviceOwner, parent: liveParent, label: string(serviceOwner.UID)},
		{name: "live parent with a missing label repairs", owner: &serviceOwner, parent: liveParent, repair: true},
		{name: "live parent with a mismatched label repairs", owner: &serviceOwner, parent: liveParent, label: "other-uid", repair: true},
		{name: "foreground deleting parent releases", owner: &serviceOwner, parent: deletingParent(), released: true},
		{
			name: "foreign owner kind retains",
			owner: &metav1.OwnerReference{
				APIVersion: agentsv1alpha1.GroupVersion.String(), Kind: "SandboxSet",
				Name: "test-service", UID: "service-uid", Controller: &controller,
			},
		},
		{
			name: "foreign owner API retains",
			owner: &metav1.OwnerReference{
				APIVersion: "example.com/v1", Kind: "SessionService",
				Name: "test-service", UID: "service-uid", Controller: &controller,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			sandbox := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
				Name: "test-sandbox", Namespace: "default", UID: "sandbox-uid",
				Finalizers:  []string{"test/keep", sessionbinding.SessionRetentionFinalizer},
				Labels:      map[string]string{"test/keep": "label"},
				Annotations: map[string]string{"test/keep": "annotation", sessionbinding.BindingsAnnotation: `{"000000000000000000000s":{"createdAt":"2026-11-29T00:00:00Z"}}`},
			}}
			if tt.label != "" {
				sandbox.Labels[sessionbinding.SessionServiceUIDLabel] = tt.label
			}
			now := metav1.Now()
			sandbox.DeletionTimestamp = &now
			if tt.owner != nil {
				sandbox.OwnerReferences = []metav1.OwnerReference{*tt.owner}
			}
			objects := []client.Object{sandbox}
			if tt.parent != nil {
				objects = append(objects, tt.parent)
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			reconciler := &SandboxReconciler{
				Client: fakeClient, controls: core.NewSandboxControl(core.SandboxControlArgs{Client: fakeClient}),
			}
			observed := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(sandbox), observed))

			result, err := reconciler.handleTerminating(t.Context(), core.EnsureFuncArgs{Box: observed, NewStatus: observed.Status.DeepCopy()})
			require.NoError(t, err)
			if tt.released || tt.repair {
				assert.Equal(t, time.Second, result.RequeueAfter)
			} else {
				assert.Equal(t, ctrl.Result{}, result)
			}
			current := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(sandbox), current))
			if tt.repair {
				require.Equal(t, string(serviceOwner.UID), current.Labels[sessionbinding.SessionServiceUIDLabel])
				require.Equal(t, sandbox.Annotations[sessionbinding.BindingsAnnotation], current.Annotations[sessionbinding.BindingsAnnotation])
			}
			assert.Contains(t, current.Finalizers, "test/keep")
			assert.Equal(t, "label", current.Labels["test/keep"])
			assert.Equal(t, "annotation", current.Annotations["test/keep"])
			if tt.released {
				assert.NotContains(t, current.Finalizers, sessionbinding.SessionRetentionFinalizer)
				assert.Equal(t, "{}", current.Annotations[sessionbinding.BindingsAnnotation])
			} else {
				assert.Contains(t, current.Finalizers, sessionbinding.SessionRetentionFinalizer)
				assert.NotEqual(t, "{}", current.Annotations[sessionbinding.BindingsAnnotation])
			}
		})
	}
}

func TestSandboxReconciler_releaseOrphanedSessionRetentionErrors(t *testing.T) {
	t.Run("concurrent binding write conflicts", func(t *testing.T) {
		scheme := runtime.NewScheme()
		require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
		require.NoError(t, clientgoscheme.AddToScheme(scheme))
		sandbox := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
			Name: "test-sandbox", Namespace: "default", UID: "sandbox-uid",
			Finalizers:  []string{sessionbinding.SessionRetentionFinalizer},
			Annotations: map[string]string{sessionbinding.BindingsAnnotation: "{}"},
		}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sandbox.Name, Namespace: sandbox.Namespace}}
		base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sandbox, pod).Build()
		patched := false
		intercepted := interceptor.NewClient(base, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if !patched {
					patched = true
					current := &agentsv1alpha1.Sandbox{}
					require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(sandbox), current))
					current.Annotations[sessionbinding.BindingsAnnotation] = `{"000000000000000000000s":{"createdAt":"2026-11-29T00:00:00Z"}}`
					require.NoError(t, c.Update(ctx, current))
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		reconciler := &SandboxReconciler{Client: intercepted, controls: core.NewSandboxControl(core.SandboxControlArgs{Client: intercepted}), recorder: record.NewFakeRecorder(1)}
		observed := &agentsv1alpha1.Sandbox{}
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(sandbox), observed))

		_, err := reconciler.handleTerminating(t.Context(), core.EnsureFuncArgs{Box: observed, Pod: pod})
		require.True(t, apierrors.IsNotFound(base.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})))
		assert.True(t, apierrors.IsConflict(err), "concurrent binding write must win: %v", err)
		current := &agentsv1alpha1.Sandbox{}
		require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(sandbox), current))
		assert.Contains(t, current.Finalizers, sessionbinding.SessionRetentionFinalizer)
		assert.NotEqual(t, "{}", current.Annotations[sessionbinding.BindingsAnnotation])
	})

	t.Run("parent read failure propagates", func(t *testing.T) {
		scheme := runtime.NewScheme()
		require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
		require.NoError(t, clientgoscheme.AddToScheme(scheme))
		parent := &agentsv1alpha1.SessionService{ObjectMeta: metav1.ObjectMeta{
			Name: "test-service", Namespace: "default", UID: "service-uid",
		}}
		sandbox := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
			Name: "test-sandbox", Namespace: "default", UID: "sandbox-uid",
			Finalizers:      []string{sessionbinding.SessionRetentionFinalizer},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, agentsv1alpha1.GroupVersion.WithKind("SessionService"))},
		}}
		readErr := fmt.Errorf("parent cache unavailable")
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: sandbox.Name, Namespace: sandbox.Namespace}}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sandbox, pod).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*agentsv1alpha1.SessionService); ok {
					return readErr
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		reconciler := &SandboxReconciler{Client: fakeClient, controls: core.NewSandboxControl(core.SandboxControlArgs{Client: fakeClient}), recorder: record.NewFakeRecorder(1)}
		observed := &agentsv1alpha1.Sandbox{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(sandbox), observed))

		_, err := reconciler.handleTerminating(t.Context(), core.EnsureFuncArgs{Box: observed, Pod: pod})
		require.True(t, apierrors.IsNotFound(fakeClient.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{})))
		assert.ErrorIs(t, err, readErr)
		current := &agentsv1alpha1.Sandbox{}
		require.NoError(t, fakeClient.Get(t.Context(), client.ObjectKeyFromObject(sandbox), current))
		assert.Contains(t, current.Finalizers, sessionbinding.SessionRetentionFinalizer)
	})
}

func assertSandboxRecorderEvent(t *testing.T, recorder *record.FakeRecorder, expectPrefix, expectContains string) {
	t.Helper()
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, expectPrefix)
		assert.Contains(t, event, expectContains)
	default:
		t.Fatalf("expected event %q, got none", expectPrefix)
	}
}

func assertNoSandboxRecorderEvent(t *testing.T, recorder *record.FakeRecorder) {
	t.Helper()
	select {
	case event := <-recorder.Events:
		t.Fatalf("unexpected event: %s", event)
	default:
	}
}

func TestSandboxReconciler_updateSandboxStatusNoChange(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &SandboxReconciler{
		Client: client,
		Scheme: scheme,
	}

	originalSandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxPending,
		},
	}

	// Add the sandbox to the client
	err := client.Create(context.TODO(), originalSandbox)
	if err != nil {
		t.Fatalf("Failed to create sandbox: %v", err)
	}

	// Try to update with the same status (should not update)
	sameStatus := agentsv1alpha1.SandboxStatus{
		Phase: agentsv1alpha1.SandboxPending,
	}

	err = reconciler.updateSandboxStatus(context.Background(), sameStatus, originalSandbox)
	if err != nil {
		t.Errorf("updateSandboxStatus() error = %v", err)
		return
	}

	// Status should remain the same
	updatedSandbox := &agentsv1alpha1.Sandbox{}
	err = client.Get(context.TODO(), types.NamespacedName{Name: originalSandbox.Name, Namespace: originalSandbox.Namespace}, updatedSandbox)
	if err != nil {
		t.Errorf("Failed to get updated sandbox: %v", err)
	} else if updatedSandbox.Status.Phase != agentsv1alpha1.SandboxPending {
		t.Errorf("Expected sandbox phase %v, got %v", agentsv1alpha1.SandboxPending, updatedSandbox.Status.Phase)
	}
}

func TestSandboxReconciler_updateSandboxStatusWithPendingPhase(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	client := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).Build()
	reconciler := &SandboxReconciler{
		Client: client,
		Scheme: scheme,
	}

	originalSandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
	}

	err := client.Create(context.TODO(), originalSandbox)
	if err != nil {
		t.Fatalf("Failed to create sandbox: %v", err)
	}

	pendingStatus := agentsv1alpha1.SandboxStatus{
		Phase:              agentsv1alpha1.SandboxPending,
		ObservedGeneration: 1,
		UpdateRevision:     "abc123",
	}

	err = reconciler.updateSandboxStatus(context.Background(), pendingStatus, originalSandbox)
	if err != nil {
		t.Errorf("updateSandboxStatus() error = %v, want nil", err)
		return
	}

	updatedSandbox := &agentsv1alpha1.Sandbox{}
	err = client.Get(context.TODO(), types.NamespacedName{Name: originalSandbox.Name, Namespace: originalSandbox.Namespace}, updatedSandbox)
	if err != nil {
		t.Fatalf("Failed to get updated sandbox: %v", err)
	}
	if updatedSandbox.Status.Phase != agentsv1alpha1.SandboxPending {
		t.Errorf("Expected sandbox phase %v, got %v", agentsv1alpha1.SandboxPending, updatedSandbox.Status.Phase)
	}
	if updatedSandbox.Status.ObservedGeneration != 1 {
		t.Errorf("Expected ObservedGeneration 1, got %v", updatedSandbox.Status.ObservedGeneration)
	}
	if updatedSandbox.Status.UpdateRevision != "abc123" {
		t.Errorf("Expected UpdateRevision abc123, got %v", updatedSandbox.Status.UpdateRevision)
	}
}

func TestSandboxReconciler_preparePausedPhase(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	newCondition := func(condType string, status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{
			Type:               condType,
			Status:             status,
			Reason:             reason,
			LastTransitionTime: metav1.Now(),
		}
	}
	pausedPending := metav1.Condition{
		Type:   string(agentsv1alpha1.SandboxConditionPaused),
		Status: metav1.ConditionFalse,
		Reason: agentsv1alpha1.SandboxPausedReasonPending,
	}
	pausedWaitingForExistingCheckpoint := metav1.Condition{
		Type:   string(agentsv1alpha1.SandboxConditionPaused),
		Status: metav1.ConditionFalse,
		Reason: agentsv1alpha1.SandboxPausedReasonWaitingForExistingCheckpoint,
	}
	pausedCompleted := metav1.Condition{
		Type:   string(agentsv1alpha1.SandboxConditionPaused),
		Status: metav1.ConditionTrue,
		Reason: agentsv1alpha1.SandboxPausedReasonStopPauseSucceed,
	}
	type additionalCheckpoint struct {
		name  string
		phase agentsv1alpha1.CheckpointPhase
		age   time.Duration
	}

	type pauseCase struct {
		name                            string
		finalizers                      []string
		conditions                      []metav1.Condition
		checkpointPhase                 *agentsv1alpha1.CheckpointPhase
		checkpointAge                   time.Duration
		boundPod                        string
		checkpointPodName               string
		checkpointSandboxName           string
		checkpointUID                   string
		checkpointDeleting              bool
		checkpointZeroCreationTimestamp bool
		additionalCheckpoints           []additionalCheckpoint
		disableRecorder                 bool
		injectPatchErr                  bool
		injectListErr                   bool
		wantErr                         bool
		wantWait                        bool
		wantEvent                       bool
		wantFinalizer                   bool
		wantPaused                      metav1.Condition
		wantMessage                     string
		wantReady                       *metav1.Condition
	}
	tests := []pauseCase{
		{
			name:          "initializes paused condition and adds finalizer",
			wantFinalizer: true,
			wantPaused:    pausedPending,
		},
		{
			name:              "waits for recent pending checkpoint by pod name",
			finalizers:        []string{core.SandboxFinalizer},
			checkpointPhase:   ptr.To(agentsv1alpha1.CheckpointPending),
			checkpointAge:     time.Minute,
			checkpointPodName: "paused-sandbox",
			wantWait:          true,
			wantEvent:         true,
			wantFinalizer:     true,
			wantPaused:        pausedWaitingForExistingCheckpoint,
			wantMessage:       "Pause is waiting for existing checkpoint existing-checkpoint to complete (phase: Pending)",
		},
		{
			name:            "waits for recent creating checkpoint by sandbox name",
			boundPod:        "warm-pod",
			finalizers:      []string{core.SandboxFinalizer},
			checkpointPhase: ptr.To(agentsv1alpha1.CheckpointCreating),
			checkpointAge:   time.Minute,
			wantWait:        true,
			wantEvent:       true,
			wantFinalizer:   true,
			wantPaused:      pausedWaitingForExistingCheckpoint,
			wantMessage:     "Pause is waiting for existing checkpoint existing-checkpoint to complete (phase: Creating)",
		},
		{
			name:            "waits for checkpoint with empty phase",
			finalizers:      []string{core.SandboxFinalizer},
			checkpointPhase: ptr.To(agentsv1alpha1.CheckpointPhase("")),
			checkpointAge:   time.Minute,
			wantWait:        true,
			wantEvent:       true,
			wantFinalizer:   true,
			wantPaused:      pausedWaitingForExistingCheckpoint,
			wantMessage:     "Pause is waiting for existing checkpoint existing-checkpoint to complete (phase: <empty>)",
		},
		{
			name:                            "waits when checkpoint creation timestamp is absent",
			finalizers:                      []string{core.SandboxFinalizer},
			checkpointPhase:                 ptr.To(agentsv1alpha1.CheckpointCreating),
			checkpointZeroCreationTimestamp: true,
			wantWait:                        true,
			wantEvent:                       true,
			wantFinalizer:                   true,
			wantPaused:                      pausedWaitingForExistingCheckpoint,
			wantMessage:                     "Pause is waiting for existing checkpoint existing-checkpoint to complete (phase: Creating)",
		},
		{
			name:            "waits without event recorder",
			finalizers:      []string{core.SandboxFinalizer},
			checkpointPhase: ptr.To(agentsv1alpha1.CheckpointPending),
			checkpointAge:   time.Minute,
			disableRecorder: true,
			wantWait:        true,
			wantFinalizer:   true,
			wantPaused:      pausedWaitingForExistingCheckpoint,
			wantMessage:     "Pause is waiting for existing checkpoint existing-checkpoint to complete (phase: Pending)",
		},
		{
			name:            "selects newest active checkpoint deterministically",
			finalizers:      []string{core.SandboxFinalizer},
			checkpointPhase: ptr.To(agentsv1alpha1.CheckpointCreating),
			checkpointAge:   2 * time.Minute,
			additionalCheckpoints: []additionalCheckpoint{
				{name: "newer-checkpoint", phase: agentsv1alpha1.CheckpointPending, age: time.Minute},
			},
			wantWait:      true,
			wantEvent:     true,
			wantFinalizer: true,
			wantPaused:    pausedWaitingForExistingCheckpoint,
			wantMessage:   "Pause is waiting for existing checkpoint newer-checkpoint to complete (phase: Pending)",
		},
		{
			name:            "uses checkpoint name to break creation timestamp ties",
			finalizers:      []string{core.SandboxFinalizer},
			checkpointPhase: ptr.To(agentsv1alpha1.CheckpointCreating),
			checkpointAge:   time.Minute,
			additionalCheckpoints: []additionalCheckpoint{
				{name: "a-checkpoint", phase: agentsv1alpha1.CheckpointPending, age: time.Minute},
			},
			wantWait:      true,
			wantEvent:     true,
			wantFinalizer: true,
			wantPaused:    pausedWaitingForExistingCheckpoint,
			wantMessage:   "Pause is waiting for existing checkpoint a-checkpoint to complete (phase: Pending)",
		},
		{
			name:            "ignores creating checkpoint older than timeout",
			finalizers:      []string{core.SandboxFinalizer},
			checkpointPhase: ptr.To(agentsv1alpha1.CheckpointCreating),
			checkpointAge:   checkpointCreationWaitTimeout + time.Second,
			wantFinalizer:   true,
			wantPaused:      pausedPending,
		},
		{
			name:               "ignores deleting checkpoint",
			finalizers:         []string{core.SandboxFinalizer},
			checkpointPhase:    ptr.To(agentsv1alpha1.CheckpointCreating),
			checkpointAge:      time.Minute,
			checkpointDeleting: true,
			wantFinalizer:      true,
			wantPaused:         pausedPending,
		},
		{
			name:            "ignores succeeded checkpoint",
			finalizers:      []string{core.SandboxFinalizer},
			checkpointPhase: ptr.To(agentsv1alpha1.CheckpointSucceeded),
			checkpointAge:   time.Minute,
			wantFinalizer:   true,
			wantPaused:      pausedPending,
		},
		{
			name:            "ignores failed checkpoint",
			finalizers:      []string{core.SandboxFinalizer},
			checkpointPhase: ptr.To(agentsv1alpha1.CheckpointFailed),
			checkpointAge:   time.Minute,
			wantFinalizer:   true,
			wantPaused:      pausedPending,
		},
		{
			name:            "ignores terminating checkpoint",
			finalizers:      []string{core.SandboxFinalizer},
			checkpointPhase: ptr.To(agentsv1alpha1.CheckpointTerminating),
			checkpointAge:   time.Minute,
			wantFinalizer:   true,
			wantPaused:      pausedPending,
		},
		{
			name:       "clears temporary checkpoint wait message when gate clears",
			finalizers: []string{core.SandboxFinalizer},
			conditions: []metav1.Condition{{
				Type:    string(agentsv1alpha1.SandboxConditionPaused),
				Status:  metav1.ConditionFalse,
				Reason:  agentsv1alpha1.SandboxPausedReasonWaitingForExistingCheckpoint,
				Message: "Pause is waiting for existing checkpoint old-checkpoint to complete (phase: Creating)",
			}},
			wantFinalizer: true,
			wantPaused:    pausedPending,
		},
		{
			name:       "does not gate checkpoint already managed by pause control",
			finalizers: []string{core.SandboxFinalizer},
			conditions: []metav1.Condition{{
				Type:   string(agentsv1alpha1.SandboxConditionPaused),
				Status: metav1.ConditionFalse,
				Reason: agentsv1alpha1.SandboxPausedReasonCheckpointCreating,
			}},
			checkpointPhase: ptr.To(agentsv1alpha1.CheckpointCreating),
			checkpointAge:   time.Minute,
			wantFinalizer:   true,
			wantPaused: metav1.Condition{
				Status: metav1.ConditionFalse,
				Reason: agentsv1alpha1.SandboxPausedReasonCheckpointCreating,
			},
		},
		{
			name:          "checkpoint list error propagates with sandbox context",
			finalizers:    []string{core.SandboxFinalizer},
			injectListErr: true,
			wantErr:       true,
		},
		{
			name:     "bound Pod checkpoint list error propagates with Pod context",
			boundPod: "warm-pod", injectListErr: true, wantErr: true,
		},
		{
			name:       "existing finalizer skips patch and flips ready to false",
			finalizers: []string{core.SandboxFinalizer},
			conditions: []metav1.Condition{
				newCondition(string(agentsv1alpha1.SandboxConditionReady), metav1.ConditionTrue, "SandboxReady"),
			},
			wantFinalizer: true,
			wantPaused:    pausedPending,
			wantReady: &metav1.Condition{
				Type:   string(agentsv1alpha1.SandboxConditionReady),
				Status: metav1.ConditionFalse,
				Reason: "SandboxReady",
			},
		},
		{
			name: "keeps existing paused condition and flips ready to false",
			conditions: []metav1.Condition{
				pausedCompleted,
				newCondition(string(agentsv1alpha1.SandboxConditionReady), metav1.ConditionTrue, "SandboxReady"),
			},
			wantPaused: pausedCompleted,
			wantReady: &metav1.Condition{
				Type:   string(agentsv1alpha1.SandboxConditionReady),
				Status: metav1.ConditionFalse,
				Reason: "SandboxReady",
			},
		},
		{
			name: "ready false stays unchanged",
			conditions: []metav1.Condition{
				pausedCompleted,
				newCondition(string(agentsv1alpha1.SandboxConditionReady), metav1.ConditionFalse, "SandboxNotReady"),
			},
			wantPaused: pausedCompleted,
			wantReady: &metav1.Condition{
				Type:   string(agentsv1alpha1.SandboxConditionReady),
				Status: metav1.ConditionFalse,
				Reason: "SandboxNotReady",
			},
		},
		{
			name:           "patch finalizer error propagates",
			injectPatchErr: true,
			wantErr:        true,
		},
	}

	// Same checkpoint phase, different identities after a Pod transfer.
	for _, tc := range []pauseCase{
		{name: "waits for a Pod-only checkpoint of the bound Pod", checkpointPodName: "warm-pod", wantWait: true},
		{name: "waits when both checkpoint names match", checkpointPodName: "warm-pod", checkpointSandboxName: "paused-sandbox", wantWait: true},
		{name: "ignores a Pod-only checkpoint from the previous owner", checkpointPodName: "warm-pod", checkpointUID: "donor-uid"},
		{name: "ignores a checkpoint for the previous Pod", checkpointPodName: "paused-sandbox"},
		{name: "ignores another Sandbox named like the bound Pod", checkpointSandboxName: "warm-pod"},
		{name: "ignores a previous Sandbox with the same name", checkpointUID: "previous-uid"},
	} {
		tc.boundPod = "warm-pod"
		tc.checkpointPhase = ptr.To(agentsv1alpha1.CheckpointCreating)
		tc.wantFinalizer = true
		tc.wantPaused = pausedPending
		if tc.wantWait {
			tc.wantEvent = true
			tc.wantPaused = pausedWaitingForExistingCheckpoint
			tc.wantMessage = "Pause is waiting for existing checkpoint existing-checkpoint to complete (phase: Creating)"
		}
		tests = append(tests, tc)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "paused-sandbox",
					Namespace:  "default",
					UID:        "current-uid",
					Finalizers: tt.finalizers,
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase:      agentsv1alpha1.SandboxRunning,
					Conditions: tt.conditions,
					PodInfo:    agentsv1alpha1.PodInfo{Name: tt.boundPod},
				},
			}
			testObjects := []client.Object{box}
			if tt.checkpointPhase != nil {
				checkpointCreationTimestamp := metav1.NewTime(time.Now().Add(-tt.checkpointAge))
				checkpoint := &agentsv1alpha1.Checkpoint{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "existing-checkpoint",
						Namespace: box.Namespace,
					},
					Status: agentsv1alpha1.CheckpointStatus{Phase: *tt.checkpointPhase},
				}
				if !tt.checkpointZeroCreationTimestamp {
					checkpoint.CreationTimestamp = checkpointCreationTimestamp
				}
				if tt.checkpointDeleting {
					checkpoint.DeletionTimestamp = ptr.To(metav1.Now())
					checkpoint.Finalizers = []string{"test-finalizer"}
				}
				if tt.checkpointUID != "" {
					checkpoint.Labels = map[string]string{agentsv1alpha1.CheckpointLabelSandboxUID: tt.checkpointUID}
				}
				if tt.checkpointPodName != "" {
					checkpoint.Spec.PodName = &tt.checkpointPodName
				}
				if tt.checkpointPodName == "" || tt.checkpointSandboxName != "" {
					checkpoint.Spec.SandboxName = ptr.To(cmp.Or(tt.checkpointSandboxName, box.Name))
				}
				testObjects = append(testObjects, checkpoint)
				for _, additional := range tt.additionalCheckpoints {
					creationTimestamp := metav1.NewTime(time.Now().Add(-additional.age))
					if additional.age == tt.checkpointAge {
						creationTimestamp = checkpointCreationTimestamp
					}
					testObjects = append(testObjects, &agentsv1alpha1.Checkpoint{
						ObjectMeta: metav1.ObjectMeta{
							Name:              additional.name,
							Namespace:         box.Namespace,
							CreationTimestamp: creationTimestamp,
						},
						Spec:   agentsv1alpha1.CheckpointSpec{SandboxName: &box.Name},
						Status: agentsv1alpha1.CheckpointStatus{Phase: additional.phase},
					})
				}
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).
				WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
				WithObjects(testObjects...)
			interceptorFuncs := interceptor.Funcs{}
			if tt.injectPatchErr {
				interceptorFuncs.Patch = func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					return fmt.Errorf("injected patch failure")
				}
			}
			if tt.injectListErr {
				interceptorFuncs.List = func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if tt.boundPod != "" {
						selector := (&client.ListOptions{}).ApplyOptions(opts).FieldSelector
						if key, _ := selector.RequiresExactMatch(fieldindex.IndexNameForCheckpointSandboxName); key != tt.boundPod {
							return c.List(ctx, list, opts...)
						}
					}
					return fmt.Errorf("injected list failure")
				}
			}
			if tt.injectPatchErr || tt.injectListErr {
				builder = builder.WithInterceptorFuncs(interceptorFuncs)
			}
			fakeClient := builder.Build()
			recorder := record.NewFakeRecorder(10)
			reconciler := &SandboxReconciler{Client: fakeClient, recorder: recorder}
			if tt.disableRecorder {
				reconciler.recorder = nil
			}

			newStatus := box.Status.DeepCopy()
			requeue, err := reconciler.preparePausedPhase(context.Background(), core.EnsureFuncArgs{Box: box, NewStatus: newStatus})
			if tt.wantErr {
				require.Error(t, err)
				if tt.injectListErr {
					if tt.boundPod == "" {
						assert.ErrorContains(t, err, "failed to list checkpoints for sandbox default/paused-sandbox")
					} else {
						assert.ErrorContains(t, err, "failed to list checkpoints for pod default/"+tt.boundPod)
					}
					assert.ErrorContains(t, err, "injected list failure")
				}
				return
			}
			require.NoError(t, err)
			// These cases exercise checkpoints with no prePause hook
			// configured, so a non-zero requeue mirrors the old wait boolean.
			assert.Equal(t, tt.wantWait, requeue > 0)

			paused := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
			require.NotNil(t, paused)
			assert.Equal(t, tt.wantPaused.Status, paused.Status)
			assert.Equal(t, tt.wantPaused.Reason, paused.Reason)
			assert.Equal(t, tt.wantMessage, paused.Message)
			if tt.wantEvent {
				assertSandboxRecorderEvent(t, recorder, corev1.EventTypeNormal+" "+agentsv1alpha1.SandboxPausedReasonWaitingForExistingCheckpoint, paused.Message)
				requeue, err = reconciler.preparePausedPhase(context.Background(), core.EnsureFuncArgs{Box: box, NewStatus: newStatus})
				require.NoError(t, err)
				assert.Greater(t, requeue, time.Duration(0))
				assertNoSandboxRecorderEvent(t, recorder)
			} else {
				assertNoSandboxRecorderEvent(t, recorder)
			}

			if tt.wantReady != nil {
				ready := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionReady))
				require.NotNil(t, ready)
				assert.Equal(t, tt.wantReady.Status, ready.Status)
				assert.Equal(t, tt.wantReady.Reason, ready.Reason)
			}

			if tt.wantFinalizer {
				updated := &agentsv1alpha1.Sandbox{}
				require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "paused-sandbox"}, updated))
				assert.Contains(t, updated.Finalizers, core.SandboxFinalizer)
			}
		})
	}
}

func TestSandboxReconciler_ReconcileWaitsForInProgressCheckpoint(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	tests := []struct {
		name          string
		shutdownAfter *time.Duration
	}{
		{
			name: "requeues after checkpoint polling interval without another timer",
		},
		{
			name:          "checkpoint polling interval wins over later timer",
			shutdownAfter: ptr.To(time.Minute),
		},
		{
			name:          "earlier timer wins over checkpoint polling interval",
			shutdownAfter: ptr.To(2 * time.Second),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "paused-sandbox",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: true,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
						},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPaused,
					Conditions: []metav1.Condition{
						{
							Type:   string(agentsv1alpha1.SandboxConditionPaused),
							Status: metav1.ConditionFalse,
							Reason: agentsv1alpha1.SandboxPausedReasonPending,
						},
						{
							Type:   string(agentsv1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
							Reason: "SandboxReady",
						},
					},
				},
			}
			if tt.shutdownAfter != nil {
				box.Spec.ShutdownTime = ptr.To(metav1.NewTime(time.Now().Add(*tt.shutdownAfter)))
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}
			checkpoint := &agentsv1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "existing-checkpoint",
					Namespace:         box.Namespace,
					CreationTimestamp: metav1.NewTime(time.Now().Add(-time.Minute)),
				},
				Spec: agentsv1alpha1.CheckpointSpec{PodName: &box.Name},
				Status: agentsv1alpha1.CheckpointStatus{
					Phase: agentsv1alpha1.CheckpointCreating,
				},
			}
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
				WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
				WithObjects(box, pod, checkpoint).
				Build()
			recorder := record.NewFakeRecorder(10)
			reconciler := &SandboxReconciler{
				Client:   fakeClient,
				Scheme:   scheme,
				recorder: recorder,
				// A nil control map makes this test fail immediately if the checkpoint
				// gate accidentally delegates to EnsureSandboxPaused.
				controls: nil,
			}

			startedAt := time.Now()
			result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: box.Namespace, Name: box.Name},
			})
			require.NoError(t, err)
			if tt.shutdownAfter == nil || *tt.shutdownAfter > checkpointWaitRequeueInterval {
				assert.Equal(t, checkpointWaitRequeueInterval, result.RequeueAfter)
			} else {
				assert.Positive(t, result.RequeueAfter)
				assert.LessOrEqual(t, result.RequeueAfter, *tt.shutdownAfter)
				assert.GreaterOrEqual(t, result.RequeueAfter, *tt.shutdownAfter-time.Since(startedAt)-time.Second)
			}

			updatedBox := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(box), updatedBox))
			paused := sandboxobservation.Condition(&updatedBox.Status, string(agentsv1alpha1.SandboxConditionPaused))
			require.NotNil(t, paused)
			assert.Equal(t, metav1.ConditionFalse, paused.Status)
			assert.Equal(t, agentsv1alpha1.SandboxPausedReasonWaitingForExistingCheckpoint, paused.Reason)
			assert.Equal(t, "Pause is waiting for existing checkpoint existing-checkpoint to complete (phase: Creating)", paused.Message)
			ready := sandboxobservation.Condition(&updatedBox.Status, string(agentsv1alpha1.SandboxConditionReady))
			require.NotNil(t, ready)
			assert.Equal(t, metav1.ConditionFalse, ready.Status)

			remainingPod := &corev1.Pod{}
			require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(pod), remainingPod))
			assertSandboxRecorderEvent(t, recorder, corev1.EventTypeNormal+" "+agentsv1alpha1.SandboxPausedReasonWaitingForExistingCheckpoint, paused.Message)
			assertNoSandboxRecorderEvent(t, recorder)
		})
	}
}

// TestSandboxReconciler_finalizeResumePhase verifies the common resume
// finalization: the Paused condition and the stale probe state left by the
// deleted pod are dropped from the status while other conditions are
// preserved, and the pause finalizer is removed from the sandbox when present.
// Finalizer removal is best-effort: a patch failure neither blocks nor undoes
// the status finalization.
func TestSandboxReconciler_finalizeResumePhase(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	tests := []struct {
		name           string
		finalizers     []string
		injectPatchErr bool
		wantFinalizers []string
	}{
		{
			name:       "removes Paused condition and finalizer",
			finalizers: []string{core.SandboxFinalizer},
		},
		{
			name:       "removes Paused condition when finalizer is absent",
			finalizers: nil,
		},
		{
			name:           "finalizer removal failure is best effort",
			finalizers:     []string{core.SandboxFinalizer},
			injectPatchErr: true,
			wantFinalizers: []string{core.SandboxFinalizer},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "resumed-sandbox",
					Namespace:  "default",
					Finalizers: tt.finalizers,
				},
			}
			builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box)
			if tt.injectPatchErr {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						return fmt.Errorf("injected patch failure")
					},
				})
			}
			fakeClient := builder.Build()
			reconciler := &SandboxReconciler{Client: fakeClient}

			// The probe conditions and schedules carry pre-pause values: the
			// idle message and the elapsed timestamps would re-pause the sandbox
			// immediately unless the resume clears them.
			stale := metav1.NewTime(time.Now().Add(-time.Hour))
			newStatus := &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxResuming,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionPaused),
						Status:             metav1.ConditionTrue,
						Reason:             agentsv1alpha1.SandboxPausedReasonStopPauseSucceed,
						LastTransitionTime: metav1.Now(),
					},
					{
						Type:               string(agentsv1alpha1.SandboxConditionResumed),
						Status:             metav1.ConditionTrue,
						Reason:             agentsv1alpha1.SandboxResumeReasonResumePod,
						LastTransitionTime: metav1.Now(),
					},
					{
						Type:               agentsv1alpha1.ProbeConditionPrefix + "Active",
						Status:             metav1.ConditionTrue,
						Reason:             agentsv1alpha1.ProbeReasonSucceeded,
						Message:            "inactive",
						LastTransitionTime: stale,
					},
					{
						Type:               agentsv1alpha1.ProbeConditionPrefix + "Cron",
						Status:             metav1.ConditionTrue,
						Reason:             agentsv1alpha1.ProbeReasonSucceeded,
						Message:            "1787926485",
						LastTransitionTime: stale,
					},
				},
				Schedules: []agentsv1alpha1.Schedule{
					{Reason: agentsv1alpha1.ScheduleReasonProbedIdle, NextPauseTime: &stale},
					{Reason: agentsv1alpha1.ScheduleReasonProbedSchedule, NextResumeTime: &stale},
				},
			}

			reconciler.finalizeResumePhase(context.Background(), core.EnsureFuncArgs{Box: box, NewStatus: newStatus})

			assert.Nil(t, sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused)), "expected Paused condition to be removed")
			assert.NotNil(t, sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionResumed)), "expected Resumed condition to be preserved")
			assert.Nil(t, sandboxobservation.Condition(newStatus, agentsv1alpha1.ProbeConditionPrefix+"Active"), "expected stale Active probe condition to be removed")
			assert.Nil(t, sandboxobservation.Condition(newStatus, agentsv1alpha1.ProbeConditionPrefix+"Cron"), "expected stale Cron probe condition to be removed")
			// The entries have to survive so the status patch still carries the
			// schedules field: an emptied slice is omitted by omitempty and JSON
			// Merge Patch would leave the stale times in etcd.
			require.Len(t, newStatus.Schedules, 2, "expected probe-driven schedule entries to be preserved")
			for _, sched := range newStatus.Schedules {
				assert.Nil(t, sched.NextPauseTime, "expected stale pause time to be cleared for %q", sched.Reason)
				assert.Nil(t, sched.NextResumeTime, "expected stale resume time to be cleared for %q", sched.Reason)
			}

			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, fakeClient.Get(context.Background(), types.NamespacedName{Namespace: box.Namespace, Name: box.Name}, updated))
			assert.Equal(t, tt.wantFinalizers, updated.Finalizers)
		})
	}
}

func TestSandboxReconciler_ShutdownTime(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	fakeRecorder := record.NewFakeRecorder(100)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: client,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      client,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(client, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(client, fakeRecorder),
		rateLimiter:       rl,
	}

	// Create a sandbox with a shutdown time in the past
	pastTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shutdown-sandbox",
			Namespace: "default",
		},
		Spec: agentsv1alpha1.SandboxSpec{
			ShutdownTime: &pastTime,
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
	// Add the sandbox to the client
	err := client.Create(context.TODO(), sandbox)
	if err != nil {
		t.Fatalf("Failed to create sandbox: %v", err)
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      sandbox.Name,
			Namespace: sandbox.Namespace,
		},
	}

	// This should delete the sandbox since shutdown time has passed
	_, err = reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Errorf("Reconcile() error = %v", err)
	}
	// Verify the sandbox was deleted
	updatedSandbox := &agentsv1alpha1.Sandbox{}
	err = client.Get(context.TODO(), req.NamespacedName, updatedSandbox)
	if err == nil && updatedSandbox.DeletionTimestamp.IsZero() {
		t.Errorf("Expected sandbox to be deleted, but it still exists")
	}
}

func TestSandboxReconciler_CompletedSandboxShutdownTime(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	tests := []struct {
		name          string
		phase         agentsv1alpha1.SandboxPhase
		shutdownAfter *time.Duration
		pauseAfter    *time.Duration
		annotations   map[string]string
		expectDeleted bool
		expectRequeue bool
	}{
		{name: "succeeded without shutdown time is kept", phase: agentsv1alpha1.SandboxSucceeded},
		{name: "succeeded with expired shutdown time is deleted", phase: agentsv1alpha1.SandboxSucceeded, shutdownAfter: ptr.To(-time.Hour), expectDeleted: true},
		{name: "failed with expired shutdown time is deleted", phase: agentsv1alpha1.SandboxFailed, shutdownAfter: ptr.To(-time.Hour), expectDeleted: true},
		{name: "succeeded with future shutdown time requeues", phase: agentsv1alpha1.SandboxSucceeded, shutdownAfter: ptr.To(10 * time.Minute), expectRequeue: true},
		{name: "failed with future shutdown time requeues", phase: agentsv1alpha1.SandboxFailed, shutdownAfter: ptr.To(10 * time.Minute), expectRequeue: true},
		{
			// A terminal sandbox never pauses, so the paused-retention deferral of
			// the active path cannot apply: a Failed sandbox whose PauseTime is
			// already due still goes straight to deletion.
			name:          "failed with retention annotation and due pause time is deleted",
			phase:         agentsv1alpha1.SandboxFailed,
			shutdownAfter: ptr.To(-time.Hour),
			pauseAfter:    ptr.To(-time.Minute),
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			expectDeleted: true,
		},
		{
			name:          "succeeded with retention annotation and due pause time is deleted",
			phase:         agentsv1alpha1.SandboxSucceeded,
			shutdownAfter: ptr.To(-time.Hour),
			pauseAfter:    ptr.To(-time.Minute),
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			expectDeleted: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "completed-sandbox",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test-container", Image: "nginx:latest"}},
							},
						},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{Phase: tt.phase},
			}
			if tt.shutdownAfter != nil {
				box.Spec.ShutdownTime = ptr.To(metav1.NewTime(time.Now().Add(*tt.shutdownAfter)))
			}
			if tt.pauseAfter != nil {
				box.Spec.PauseTime = ptr.To(metav1.NewTime(time.Now().Add(*tt.pauseAfter)))
			}
			box.Annotations = tt.annotations
			fakeRecorder := record.NewFakeRecorder(100)
			cli := fake.NewClientBuilder().WithScheme(scheme).
				WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(box).Build()
			rl := core.NewRateLimiter()
			reconciler := &SandboxReconciler{
				Client: cli,
				Scheme: scheme,
				controls: core.NewSandboxControl(core.SandboxControlArgs{
					Client:      cli,
					Recorder:    fakeRecorder,
					RateLimiter: rl,
					PodControl:  core.NewPodControl(cli, fakeRecorder, core.GeneratePodFromSandbox),
				}),
				checkpointControl: core.NewCheckpointControl(cli, fakeRecorder),
				rateLimiter:       rl,
			}

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
			result, err := reconciler.Reconcile(context.Background(), req)
			require.NoError(t, err)
			if tt.expectRequeue {
				assert.Greater(t, result.RequeueAfter, time.Duration(0))
				assert.LessOrEqual(t, result.RequeueAfter, *tt.shutdownAfter)
			} else {
				assert.Zero(t, result.RequeueAfter)
			}

			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, updated))
			assert.Equal(t, tt.expectDeleted, !updated.DeletionTimestamp.IsZero())
			assert.Equal(t, tt.phase, updated.Status.Phase)
		})
	}
}

// TestSandboxReconciler_PendingSandboxTimerRequeue checks that a Pending
// sandbox whose Pod exists but is not Running keeps the ShutdownTime/PauseTime
// requeue. An unschedulable Pod sends no further events, so without that
// requeue the sandbox outlives its deadline.
func TestSandboxReconciler_PendingSandboxTimerRequeue(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	tests := []struct {
		name          string
		shutdownAfter *time.Duration
		pauseAfter    *time.Duration
		// highPriority enables SandboxCreatePodRateLimitGate and marks the
		// sandbox high priority, so the create rate limiter also requeues it.
		highPriority bool
		wantAfter    time.Duration
	}{
		{name: "no timers"},
		{name: "shutdown time", shutdownAfter: ptr.To(10 * time.Minute), wantAfter: 10 * time.Minute},
		{name: "pause time", pauseAfter: ptr.To(5 * time.Minute), wantAfter: 5 * time.Minute},
		{name: "pause before shutdown", shutdownAfter: ptr.To(10 * time.Minute), pauseAfter: ptr.To(5 * time.Minute), wantAfter: 5 * time.Minute},
		{name: "shutdown before pause", shutdownAfter: ptr.To(5 * time.Minute), pauseAfter: ptr.To(10 * time.Minute), wantAfter: 5 * time.Minute},
		{name: "high priority: shutdown time earlier than create rate limit", shutdownAfter: ptr.To(10 * time.Second), highPriority: true, wantAfter: 10 * time.Second},
		{name: "high priority: pause time earlier than create rate limit", pauseAfter: ptr.To(10 * time.Second), highPriority: true, wantAfter: 10 * time.Second},
		{name: "high priority: create rate limit before shutdown", shutdownAfter: ptr.To(10 * time.Minute), highPriority: true, wantAfter: time.Duration(core.MaxSandboxCreateDelay()) * time.Second},
		{name: "high priority: create rate limit before pause", pauseAfter: ptr.To(10 * time.Minute), highPriority: true, wantAfter: time.Duration(core.MaxSandboxCreateDelay()) * time.Second},
		{name: "high priority: create rate limit without timers", highPriority: true, wantAfter: time.Duration(core.MaxSandboxCreateDelay()) * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.SandboxCreatePodRateLimitGate, tt.highPriority)
			// Match the second precision of Kubernetes timestamps so the bounds
			// below use the exact deadline seen by Reconcile.
			now := time.Now().Truncate(time.Second)
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "pending-sandbox",
					Namespace:         "default",
					UID:               types.UID("pending-sandbox-uid"),
					CreationTimestamp: metav1.NewTime(now),
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test-container", Image: "nginx:latest"}},
							},
						},
					},
				},
			}
			if tt.shutdownAfter != nil {
				box.Spec.ShutdownTime = ptr.To(metav1.NewTime(now.Add(*tt.shutdownAfter)))
			}
			if tt.pauseAfter != nil {
				box.Spec.PauseTime = ptr.To(metav1.NewTime(now.Add(*tt.pauseAfter)))
			}
			if tt.highPriority {
				box.Annotations = map[string]string{agentsv1alpha1.SandboxAnnotationPriority: "1"}
			}
			core.ResourceVersionExpectations.Delete(box)
			core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
			t.Cleanup(func() {
				core.ResourceVersionExpectations.Delete(box)
				core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
			})
			fakeRecorder := record.NewFakeRecorder(100)
			cli := fake.NewClientBuilder().WithScheme(scheme).
				WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(box).Build()
			rl := core.NewRateLimiter()
			reconciler := &SandboxReconciler{
				Client: cli,
				Scheme: scheme,
				controls: core.NewSandboxControl(core.SandboxControlArgs{
					Client:      cli,
					Recorder:    fakeRecorder,
					RateLimiter: rl,
					PodControl:  core.NewPodControl(cli, fakeRecorder, core.GeneratePodFromSandbox),
				}),
				checkpointControl: core.NewCheckpointControl(cli, fakeRecorder),
				rateLimiter:       rl,
			}

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
			// Reconcile until the controller has added its finalizer, recorded
			// the Pending phase and created the Pod, before it becomes
			// unschedulable.
			pod := &corev1.Pod{}
			podCreated := false
			for i := 0; i < 10 && !podCreated; i++ {
				_, err := reconciler.Reconcile(context.Background(), req)
				require.NoError(t, err)
				err = cli.Get(context.Background(), req.NamespacedName, pod)
				if err == nil {
					podCreated = true
				} else {
					require.True(t, apierrors.IsNotFound(err), "unexpected error waiting for Pod creation: %v", err)
				}
			}
			require.True(t, podCreated, "controller did not create the Pod within 10 reconciles")
			pod.Status.Phase = corev1.PodPending
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable}}
			require.NoError(t, cli.Status().Update(context.Background(), pod))

			before := time.Now()
			result, err := reconciler.Reconcile(context.Background(), req)
			after := time.Now()
			require.NoError(t, err)
			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, updated))
			require.Equal(t, agentsv1alpha1.SandboxPending, updated.Status.Phase)
			if tt.wantAfter == 0 {
				assert.Zero(t, result.RequeueAfter)
			} else {
				deadline := now.Add(tt.wantAfter)
				require.True(t, deadline.After(after), "deadline expired during test")
				assert.GreaterOrEqual(t, result.RequeueAfter, deadline.Sub(after))
				assert.LessOrEqual(t, result.RequeueAfter, deadline.Sub(before))
			}
		})
	}
}

// TestSandboxReconciler_RetainedRecycleFailureShutdownRequeue checks that a
// sandbox kept after a failed recycle (cleanup-retain-on-failure) is requeued
// for its ShutdownTime, and that the deadline and condition stay as published.
func TestSandboxReconciler_RetainedRecycleFailureShutdownRequeue(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	tests := []struct {
		name     string
		reason   string
		podPhase corev1.PodPhase
	}{
		{name: "failed, pod Failed", reason: agentsv1alpha1.SandboxRecyclingReasonFailed, podPhase: corev1.PodFailed},
		{name: "timed out, pod Running", reason: agentsv1alpha1.SandboxRecyclingReasonTimeout, podPhase: corev1.PodRunning},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Match the second precision of Kubernetes timestamps.
			now := time.Now().Truncate(time.Second)
			shutdownTime := metav1.NewTime(now.Add(3 * time.Minute))
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "recycle-sandbox",
					Namespace:  "default",
					UID:        types.UID("recycle-sandbox-uid"),
					Finalizers: []string{core.SandboxFinalizer},
					Labels:     map[string]string{agentsv1alpha1.LabelSandboxPool: "test-pool"},
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanupRetainOnFailure: "5m",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					ShutdownTime: &shutdownTime,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test-container", Image: "nginx:latest"}},
							},
						},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRecycling,
					Conditions: []metav1.Condition{{
						Type:               string(agentsv1alpha1.SandboxConditionRecycling),
						Status:             metav1.ConditionFalse,
						Reason:             tt.reason,
						Message:            "recycle failed earlier",
						LastTransitionTime: metav1.NewTime(now.Add(-time.Minute)),
					}},
				},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "test-container", Image: "nginx:latest"}}},
				Status:     corev1.PodStatus{Phase: tt.podPhase},
			}
			core.ResourceVersionExpectations.Delete(box)
			core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
			t.Cleanup(func() {
				core.ResourceVersionExpectations.Delete(box)
				core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
			})
			fakeRecorder := record.NewFakeRecorder(100)
			cli := fake.NewClientBuilder().WithScheme(scheme).
				WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}, &corev1.Pod{}).WithObjects(box, pod).Build()
			rl := core.NewRateLimiter()
			reconciler := &SandboxReconciler{
				Client: cli,
				Scheme: scheme,
				controls: core.NewSandboxControl(core.SandboxControlArgs{
					Client:      cli,
					Recorder:    fakeRecorder,
					RateLimiter: rl,
					PodControl:  core.NewPodControl(cli, fakeRecorder, core.GeneratePodFromSandbox),
				}),
				checkpointControl: core.NewCheckpointControl(cli, fakeRecorder),
				rateLimiter:       rl,
			}

			originalCondition := *sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionRecycling))
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
			for attempt := 1; attempt <= 2; attempt++ {
				before := time.Now()
				result, err := reconciler.Reconcile(context.Background(), req)
				after := time.Now()
				require.NoError(t, err, "reconcile %d", attempt)

				deadline := shutdownTime.Time
				require.True(t, deadline.After(after), "deadline expired during test")
				assert.GreaterOrEqual(t, result.RequeueAfter, deadline.Sub(after))
				assert.LessOrEqual(t, result.RequeueAfter, deadline.Sub(before))

				updated := &agentsv1alpha1.Sandbox{}
				require.NoError(t, cli.Get(context.Background(), req.NamespacedName, updated))
				require.NotNil(t, updated.Spec.ShutdownTime)
				assert.True(t, shutdownTime.Equal(updated.Spec.ShutdownTime), "ShutdownTime moved: %v -> %v", shutdownTime, updated.Spec.ShutdownTime)
				cond := sandboxobservation.Condition(&updated.Status, string(agentsv1alpha1.SandboxConditionRecycling))
				require.NotNil(t, cond)
				assert.Equal(t, originalCondition, *cond, "reconcile %d changed the recycle condition", attempt)
				assert.Empty(t, fakeRecorder.Events, "reconcile %d emitted an event", attempt)
			}
		})
	}
}

// TestSandboxReconciler_CompletedSandboxShutdownBoundary pins the boundaries of
// the terminal-phase shutdown path that a full Reconcile cannot reach
// deterministically, because Reconcile reads its own clock: a deadline that has
// arrived exactly (delta == 0) must delete, and the paused-retention deferral of
// the active path must not apply to a terminal sandbox whose PauseTime is due.
func TestSandboxReconciler_CompletedSandboxShutdownBoundary(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	now := metav1.NewTime(time.Date(2026, 6, 17, 9, 0, 0, 0, time.UTC))
	exact := metav1.NewTime(now.Time)
	past := metav1.NewTime(now.Add(-time.Second))
	future := metav1.NewTime(now.Add(time.Second))

	tests := []struct {
		name          string
		phase         agentsv1alpha1.SandboxPhase
		shutdownTime  *metav1.Time
		pauseTime     *metav1.Time
		annotations   map[string]string
		expectDeleted bool
		expectRequeue time.Duration
	}{
		{
			name:          "succeeded with shutdown time exactly now is deleted",
			phase:         agentsv1alpha1.SandboxSucceeded,
			shutdownTime:  &exact,
			expectDeleted: true,
		},
		{
			name:          "failed with shutdown time exactly now is deleted",
			phase:         agentsv1alpha1.SandboxFailed,
			shutdownTime:  &exact,
			expectDeleted: true,
		},
		{
			// delta == 0 is a deadline that has arrived, not one still pending, and
			// the retention deferral cannot protect a pause on a terminal sandbox.
			name:         "failed with retention annotation and due pause time at exactly now is deleted",
			phase:        agentsv1alpha1.SandboxFailed,
			shutdownTime: &exact,
			pauseTime:    &exact,
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			expectDeleted: true,
		},
		{
			name:          "succeeded with shutdown time just past is deleted",
			phase:         agentsv1alpha1.SandboxSucceeded,
			shutdownTime:  &past,
			expectDeleted: true,
		},
		{
			name:          "failed with shutdown time one second ahead requeues until the deadline",
			phase:         agentsv1alpha1.SandboxFailed,
			shutdownTime:  &future,
			expectRequeue: time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandboxDeletes := 0
			cli := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, ok := obj.(*agentsv1alpha1.Sandbox); ok {
						sandboxDeletes++
					}
					return nil
				},
			}).Build()
			reconciler := &SandboxReconciler{Client: cli}
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "completed-boundary-sandbox",
					Namespace:   "default",
					Annotations: tt.annotations,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					ShutdownTime: tt.shutdownTime,
					PauseTime:    tt.pauseTime,
				},
				Status: agentsv1alpha1.SandboxStatus{Phase: tt.phase},
			}

			result, err := reconciler.handleCompletedSandboxShutdown(context.Background(), box, now)
			require.NoError(t, err)
			if tt.expectDeleted {
				assert.Equal(t, 1, sandboxDeletes, "expected the expired terminal sandbox to be deleted once")
			} else {
				assert.Zero(t, sandboxDeletes, "expected no delete before the deadline")
			}
			if tt.expectRequeue > 0 {
				assert.Equal(t, tt.expectRequeue, result.RequeueAfter)
			} else {
				assert.Zero(t, result.RequeueAfter)
			}
		})
	}
}

// TestSandboxReconciler_CompletedSandboxShutdownSkipsTerminatingSandbox pins the
// branch order in Reconcile: a terminal sandbox whose deletion already started is
// handed to the terminating flow, which removes the finalizer and lets the object
// go, instead of issuing a second Delete for a deadline it has already passed.
func TestSandboxReconciler_CompletedSandboxShutdownSkipsTerminatingSandbox(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	deletionTime := metav1.NewTime(time.Now().Add(-time.Minute))
	expired := metav1.NewTime(time.Now().Add(-time.Hour))
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "completed-terminating-sandbox",
			Namespace:         "default",
			Finalizers:        []string{core.SandboxFinalizer},
			DeletionTimestamp: &deletionTime,
		},
		Spec: agentsv1alpha1.SandboxSpec{
			ShutdownTime: &expired,
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test-container", Image: "nginx:latest"}},
					},
				},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxSucceeded},
	}

	sandboxDeletes := 0
	fakeRecorder := record.NewFakeRecorder(100)
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
		WithObjects(box).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if _, ok := obj.(*agentsv1alpha1.Sandbox); ok {
					sandboxDeletes++
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: cli,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      cli,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(cli, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(cli, fakeRecorder),
		rateLimiter:       rl,
	}

	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
	result, err := reconciler.Reconcile(context.Background(), req)
	require.NoError(t, err)
	assert.Zero(t, result.RequeueAfter)
	assert.Zero(t, sandboxDeletes, "a terminal sandbox whose deletion already started must not be deleted again")

	updated := &agentsv1alpha1.Sandbox{}
	err = cli.Get(context.Background(), req.NamespacedName, updated)
	assert.True(t, apierrors.IsNotFound(err), "expected the terminating flow to remove the finalizer and let the object go, got err=%v", err)
}

func TestSandboxReconciler_CheckTimers(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	now := metav1.NewTime(time.Date(2026, 6, 17, 9, 0, 0, 0, time.UTC))
	past := metav1.NewTime(now.Add(-time.Second))

	tests := []struct {
		name          string
		reuseReason   string
		phase         agentsv1alpha1.SandboxPhase
		shutdownTime  *metav1.Time
		autoPause     bool
		resumeOnly    bool
		gateEnabled   bool
		expectDone    bool
		expectDeleted bool
		expectPatch   int
	}{
		{
			name:         "reuse in progress skips expired pause and shutdown timers",
			reuseReason:  agentsv1alpha1.SandboxRecyclingReasonStarted,
			phase:        agentsv1alpha1.SandboxRecycling,
			shutdownTime: &past,
		},
		{
			name:          "reuse failed allows expired shutdown deletion",
			reuseReason:   agentsv1alpha1.SandboxRecyclingReasonFailed,
			phase:         agentsv1alpha1.SandboxRecycling,
			shutdownTime:  &past,
			expectDone:    true,
			expectDeleted: true,
		},
		{
			name:          "reuse timeout allows expired shutdown deletion",
			reuseReason:   agentsv1alpha1.SandboxRecyclingReasonTimeout,
			phase:         agentsv1alpha1.SandboxRecycling,
			shutdownTime:  &past,
			expectDone:    true,
			expectDeleted: true,
		},
		{
			// PauseTime and an AutoPausePolicy pause rule both stay in force, so the
			// one-shot deadline its owner asked for is still honoured. Whichever comes
			// due first pauses the sandbox.
			name:        "active auto-pause policy keeps the expired PauseTime timer",
			phase:       agentsv1alpha1.SandboxRunning,
			autoPause:   true,
			gateEnabled: true,
			expectDone:  true,
			expectPatch: 1,
		},
		{
			// With the gate off handleAutoPause never runs at all, so PauseTime is
			// the only thing left that can pause the sandbox.
			name:        "auto-pause gate disabled keeps the PauseTime timer",
			phase:       agentsv1alpha1.SandboxRunning,
			autoPause:   true,
			expectDone:  true,
			expectPatch: 1,
		},
		{
			// Nothing in a resume-only policy ever pauses, so PauseTime carries the
			// pause decision on its own here.
			name:        "resume-only auto-pause policy keeps the PauseTime timer",
			phase:       agentsv1alpha1.SandboxRunning,
			resumeOnly:  true,
			gateEnabled: true,
			expectDone:  true,
			expectPatch: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.AutoPauseControllerGate, tt.gateEnabled)
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "reuse-timer-sandbox",
					Namespace:       "default",
					ResourceVersion: "42",
				},
				Spec: agentsv1alpha1.SandboxSpec{
					PauseTime:    &past,
					ShutdownTime: tt.shutdownTime,
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: tt.phase,
				},
			}
			if tt.reuseReason != "" {
				box.Status.Conditions = []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionRecycling),
						Status: metav1.ConditionFalse,
						Reason: tt.reuseReason,
					},
				}
			}
			if tt.autoPause {
				box.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{
					Pause: &agentsv1alpha1.PausePolicy{
						WhenProbedIdleState: &agentsv1alpha1.ProbedIdleStateRule{Probe: "activity"},
					},
				}
			}
			if tt.resumeOnly {
				box.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{
					Resume: &agentsv1alpha1.ResumePolicy{
						WhenProbedScheduleTime: &agentsv1alpha1.ProbedScheduleTimeRule{Probe: "resume"},
					},
				}
			}

			deleteCalls := 0
			patchCalls := 0
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleteCalls++
					return nil
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*agentsv1alpha1.Sandbox); ok {
						_, setsPaused := sandboxPatchSetsPaused(t, patch, obj)
						if setsPaused {
							patchCalls++
						}
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			reconciler := &SandboxReconciler{Client: cli}

			result, done, err := reconciler.checkTimers(context.Background(), box, now)
			require.NoError(t, err)
			assert.Equal(t, ctrl.Result{}, result)
			assert.Equal(t, tt.expectDone, done)
			if tt.expectDeleted {
				assert.Equal(t, 1, deleteCalls)
			} else {
				assert.Equal(t, 0, deleteCalls)
			}
			assert.Equal(t, tt.expectPatch, patchCalls)
		})
	}
}

func TestSandboxReconciler_HandleShutdownTimeout(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	now := metav1.NewTime(time.Date(2026, 6, 17, 9, 0, 0, 0, time.UTC))
	past := metav1.NewTime(now.Add(-time.Second))
	exact := metav1.NewTime(now.Time)
	future := metav1.NewTime(now.Add(time.Second))
	deletingAt := metav1.NewTime(now.Add(-time.Minute))

	tests := []struct {
		name          string
		shutdownTime  *metav1.Time
		pauseTime     *metav1.Time
		paused        bool
		autoPause     bool
		gateEnabled   bool
		annotations   map[string]string
		deletingAt    *metav1.Time
		expectDone    bool
		expectDeleted bool
	}{
		{
			name: "nil shutdown time skips handling",
		},
		{
			name:         "future shutdown time skips handling",
			shutdownTime: &future,
		},
		{
			name:          "exact shutdown time deletes",
			shutdownTime:  &exact,
			expectDone:    true,
			expectDeleted: true,
		},
		{
			name:          "past shutdown time without annotation deletes",
			shutdownTime:  &past,
			expectDone:    true,
			expectDeleted: true,
		},
		{
			name:         "past shutdown time with deletion timestamp skips handling",
			shutdownTime: &past,
			deletingAt:   &deletingAt,
		},
		{
			name:         "past shutdown time with annotation and nil pause time deletes",
			shutdownTime: &past,
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			expectDone:    true,
			expectDeleted: true,
		},
		{
			name:         "past shutdown time with annotation and future pause time deletes",
			shutdownTime: &past,
			pauseTime:    &future,
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			expectDone:    true,
			expectDeleted: true,
		},
		{
			name:         "past shutdown time with annotation and due pause time lets pause run",
			shutdownTime: &past,
			pauseTime:    &exact,
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
		},
		{
			name:         "past shutdown time with annotation and paused sandbox deletes",
			shutdownTime: &past,
			pauseTime:    &past,
			paused:       true,
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			expectDone:    true,
			expectDeleted: true,
		},
		{
			// The deferral opens only for a pause that is already due. An active
			// auto-pause policy does not change that: PauseTime is still enforced
			// alongside it, and this one is not due yet.
			name:         "past shutdown time with annotation and active auto-pause policy deletes",
			shutdownTime: &past,
			pauseTime:    &future,
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			autoPause:     true,
			gateEnabled:   true,
			expectDone:    true,
			expectDeleted: true,
		},
		{
			// A due PauseTime runs in this same reconcile even with an active policy,
			// so the deferral stays bounded and the pause gets its chance to extend
			// ShutdownTime by the retention window.
			name:         "past shutdown time with annotation, active auto-pause policy and due pause time lets pause run",
			shutdownTime: &past,
			pauseTime:    &exact,
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			autoPause:   true,
			gateEnabled: true,
		},
		{
			// A nil PauseTime means ShutdownTime is the caller's own hard lifetime
			// bound rather than a value derived from an upcoming pause. Deferring to
			// the idle probe here would be unbounded: a sandbox the probe never
			// reports idle would outlive the timeout its owner asked for.
			name:         "past shutdown time with annotation, auto-pause policy and nil pause time deletes",
			shutdownTime: &past,
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			autoPause:     true,
			gateEnabled:   true,
			expectDone:    true,
			expectDeleted: true,
		},
		{
			// With the gate off handleAutoPause never runs, so there is no probe
			// decision to wait for and no future pause to extend ShutdownTime.
			name:         "past shutdown time with auto-pause policy but gate disabled deletes",
			shutdownTime: &past,
			pauseTime:    &future,
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			autoPause:     true,
			expectDone:    true,
			expectDeleted: true,
		},
		{
			// The deferral is bounded by the annotation: without it there is no
			// retention window to protect, so an expired ShutdownTime still deletes.
			name:          "past shutdown time with active auto-pause policy but no annotation deletes",
			shutdownTime:  &past,
			pauseTime:     &future,
			autoPause:     true,
			gateEnabled:   true,
			expectDone:    true,
			expectDeleted: true,
		},
		{
			// Once paused, auto-pause has already extended ShutdownTime by the
			// retention duration, so an expired one means the window really elapsed.
			name:         "past shutdown time with annotation, auto-pause policy and paused sandbox deletes",
			shutdownTime: &past,
			pauseTime:    &future,
			paused:       true,
			autoPause:    true,
			gateEnabled:  true,
			annotations: map[string]string{
				agentsv1alpha1.AnnotationReservePausedSandboxDuration: timeout.ReservePausedSandboxDurationForeverValue,
			},
			expectDone:    true,
			expectDeleted: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.AutoPauseControllerGate, tt.gateEnabled)
			deleteCalls := 0
			cli := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					deleteCalls++
					return nil
				},
			}).Build()
			reconciler := &SandboxReconciler{Client: cli}
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "timeout-sandbox",
					Namespace:         "default",
					Annotations:       tt.annotations,
					DeletionTimestamp: tt.deletingAt,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused:       tt.paused,
					PauseTime:    tt.pauseTime,
					ShutdownTime: tt.shutdownTime,
				},
			}
			if tt.autoPause {
				box.Spec.AutoPausePolicy = &agentsv1alpha1.AutoPausePolicy{
					Pause: &agentsv1alpha1.PausePolicy{
						WhenProbedIdleState: &agentsv1alpha1.ProbedIdleStateRule{Probe: "activity"},
					},
				}
			}

			done, err := reconciler.handleShutdownTimeout(context.Background(), box, now)
			require.NoError(t, err)
			assert.Equal(t, tt.expectDone, done)
			if tt.expectDeleted {
				assert.Equal(t, 1, deleteCalls)
			} else {
				assert.Equal(t, 0, deleteCalls)
			}
		})
	}
}

func TestSandboxReconciler_HandlePauseTimeout(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	now := metav1.NewTime(time.Date(2026, 6, 17, 9, 0, 0, 0, time.UTC))
	past := metav1.NewTime(now.Add(-time.Second))
	exact := metav1.NewTime(now.Time)
	future := metav1.NewTime(now.Add(time.Second))
	shutdown := metav1.NewTime(now.Add(time.Hour))

	tests := []struct {
		name                 string
		pauseTime            *metav1.Time
		shutdownTime         *metav1.Time
		paused               bool
		annotationValue      *string
		injectPatchConflict  bool
		expectDone           bool
		expectRequeue        bool
		expectPatch          bool
		expectPaused         bool
		expectPauseUnchanged bool
		expectShutdown       string
		expectRetention      time.Duration
	}{
		{
			name:                 "nil pause time skips handling",
			shutdownTime:         &shutdown,
			expectPauseUnchanged: true,
			expectShutdown:       "unchanged",
		},
		{
			name:                 "future pause time skips handling",
			pauseTime:            &future,
			shutdownTime:         &shutdown,
			expectPauseUnchanged: true,
			expectShutdown:       "unchanged",
		},
		{
			name:                 "due pause time on already paused sandbox skips handling",
			pauseTime:            &exact,
			shutdownTime:         &shutdown,
			paused:               true,
			expectPaused:         true,
			expectPauseUnchanged: true,
			expectShutdown:       "unchanged",
		},
		{
			name:                 "exact pause time without annotation patches paused only",
			pauseTime:            &exact,
			shutdownTime:         &shutdown,
			expectDone:           true,
			expectPatch:          true,
			expectPaused:         true,
			expectPauseUnchanged: true,
			expectShutdown:       "unchanged",
		},
		{
			name:                 "past pause time without annotation patches paused only",
			pauseTime:            &past,
			shutdownTime:         &shutdown,
			expectDone:           true,
			expectPatch:          true,
			expectPaused:         true,
			expectPauseUnchanged: true,
			expectShutdown:       "unchanged",
		},
		{
			name:            "default annotation recalculates shutdown and pause time",
			pauseTime:       &exact,
			shutdownTime:    &shutdown,
			annotationValue: ptr.To(timeout.ReservePausedSandboxDurationForeverValue),
			expectDone:      true,
			expectPatch:     true,
			expectPaused:    true,
			expectShutdown:  "retention",
			expectRetention: timeout.ForeverReservePausedSandboxDuration,
		},
		{
			name:            "custom annotation recalculates shutdown and pause time",
			pauseTime:       &exact,
			shutdownTime:    &shutdown,
			annotationValue: ptr.To("30m"),
			expectDone:      true,
			expectPatch:     true,
			expectPaused:    true,
			expectShutdown:  "retention",
			expectRetention: 30 * time.Minute,
		},
		{
			name:                 "annotation with nil shutdown does not create shutdown",
			pauseTime:            &exact,
			annotationValue:      ptr.To(timeout.ReservePausedSandboxDurationForeverValue),
			expectDone:           true,
			expectPatch:          true,
			expectPaused:         true,
			expectPauseUnchanged: true,
			expectShutdown:       "nil",
		},
		{
			name:            "invalid annotation uses default retention without backfilling",
			pauseTime:       &exact,
			shutdownTime:    &shutdown,
			annotationValue: ptr.To("invalid"),
			expectDone:      true,
			expectPatch:     true,
			expectPaused:    true,
			expectShutdown:  "retention",
			expectRetention: timeout.ForeverReservePausedSandboxDuration,
		},
		{
			name:                 "patch conflict requeues and leaves spec unchanged",
			pauseTime:            &exact,
			shutdownTime:         &shutdown,
			injectPatchConflict:  true,
			expectDone:           true,
			expectRequeue:        true,
			expectPatch:          true,
			expectPauseUnchanged: true,
			expectShutdown:       "unchanged",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			annotations := map[string]string{}
			if tt.annotationValue != nil {
				annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration] = *tt.annotationValue
			}
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "pause-timeout-sandbox",
					Namespace:       "default",
					ResourceVersion: "42",
					Annotations:     annotations,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused:       tt.paused,
					PauseTime:    tt.pauseTime,
					ShutdownTime: tt.shutdownTime,
				},
			}

			patchCalls := 0
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box).WithInterceptorFuncs(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*agentsv1alpha1.Sandbox); ok {
						_, setsPaused := sandboxPatchSetsPaused(t, patch, obj)
						if setsPaused {
							patchCalls++
							if tt.injectPatchConflict {
								return apierrors.NewConflict(schema.GroupResource{Group: agentsv1alpha1.GroupVersion.Group, Resource: "sandboxes"}, box.Name, fmt.Errorf("simulated conflict"))
							}
						}
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			reconciler := &SandboxReconciler{Client: cli}

			result, done, err := reconciler.handlePauseTimeout(context.Background(), box, now)
			require.NoError(t, err)
			assert.Equal(t, tt.expectDone, done)
			assert.Equal(t, tt.expectRequeue, result.Requeue)
			if tt.expectPatch {
				assert.Equal(t, 1, patchCalls)
			} else {
				assert.Equal(t, 0, patchCalls)
			}

			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(context.TODO(), types.NamespacedName{Name: box.Name, Namespace: box.Namespace}, updated))
			assert.Equal(t, tt.expectPaused, updated.Spec.Paused)
			if tt.expectPauseUnchanged {
				if tt.pauseTime == nil {
					assert.Nil(t, updated.Spec.PauseTime)
				} else {
					require.NotNil(t, updated.Spec.PauseTime)
					assert.True(t, updated.Spec.PauseTime.Time.Equal(tt.pauseTime.Time))
				}
			}

			switch tt.expectShutdown {
			case "nil":
				assert.Nil(t, updated.Spec.ShutdownTime)
			case "unchanged":
				require.NotNil(t, updated.Spec.ShutdownTime)
				assert.True(t, updated.Spec.ShutdownTime.Time.Equal(tt.shutdownTime.Time))
			case "retention":
				require.NotNil(t, updated.Spec.ShutdownTime)
				require.NotNil(t, updated.Spec.PauseTime)
				expectedShutdown := timeout.NormalizeTime(now.Add(tt.expectRetention))
				assert.True(t, updated.Spec.ShutdownTime.Time.Equal(expectedShutdown))
				assert.True(t, updated.Spec.PauseTime.Time.Equal(expectedShutdown))
			default:
				t.Fatalf("unexpected expectShutdown value %q", tt.expectShutdown)
			}

			if tt.annotationValue == nil {
				_, hasAnnotation := updated.Annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration]
				assert.False(t, hasAnnotation)
			} else {
				assert.Equal(t, *tt.annotationValue, updated.Annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration])
			}
		})
	}
}

func TestSandboxReconciler_AutoPauseBranch(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	pastPauseTime := metav1.NewTime(time.Now().Add(-1 * time.Minute).Truncate(time.Second))
	shutdownTime := metav1.NewTime(time.Now().Add(1 * time.Hour).Truncate(time.Second))
	futurePauseDelta := 10 * time.Second
	futurePauseTime := metav1.NewTime(time.Now().Add(futurePauseDelta))

	runningSandbox := func(name string, pauseTime metav1.Time) *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:            name,
				Namespace:       "default",
				Finalizers:      []string{core.SandboxFinalizer},
				ResourceVersion: "42",
			},
			Spec: agentsv1alpha1.SandboxSpec{
				Paused:       false,
				PauseTime:    &pauseTime,
				ShutdownTime: &shutdownTime,
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
						},
					},
				},
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionReady),
						Status:             metav1.ConditionTrue,
						LastTransitionTime: metav1.NewTime(time.Now().Add(-1 * time.Minute)),
						Reason:             "Test",
					},
				},
			},
		}
	}

	noControlSandbox := func(name string, pauseTime metav1.Time) *agentsv1alpha1.Sandbox {
		return &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:       name,
				Namespace:  "default",
				Finalizers: []string{core.SandboxFinalizer},
			},
			Spec: agentsv1alpha1.SandboxSpec{
				Paused:    false,
				PauseTime: &pauseTime,
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
						},
					},
				},
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPhase("NoControlAction"),
			},
		}
	}

	cases := []struct {
		name                     string
		sandbox                  *agentsv1alpha1.Sandbox
		injectPatchErr           error
		expectAutoPausePatch     bool
		expectRequeue            bool
		expectRequeueAfter       time.Duration
		expectPausedAfter        bool
		expectPauseTimeUnchanged bool
	}{
		{
			name:                     "past pause time with patch conflict requeues and leaves spec unchanged",
			sandbox:                  runningSandbox("auto-pause-conflict", pastPauseTime),
			injectPatchErr:           apierrors.NewConflict(schema.GroupResource{Group: agentsv1alpha1.GroupVersion.Group, Resource: "sandboxes"}, "auto-pause-conflict", fmt.Errorf("simulated conflict")),
			expectAutoPausePatch:     true,
			expectRequeue:            true,
			expectPausedAfter:        false,
			expectPauseTimeUnchanged: true,
		},
		{
			name:                 "past pause time with successful patch persists paused=true",
			sandbox:              runningSandbox("auto-pause-success", pastPauseTime),
			expectAutoPausePatch: true,
			expectPausedAfter:    true,
		},
		{
			name:                 "future pause time skips patch and schedules requeue",
			sandbox:              noControlSandbox("future-pause-sandbox", futurePauseTime),
			expectAutoPausePatch: false,
			expectRequeueAfter:   futurePauseDelta,
			expectPausedAfter:    false,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			autoPausePatches := 0
			optimisticLockSeen := false
			fakeRecorder := record.NewFakeRecorder(100)
			cli := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
				WithObjects(tt.sandbox).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*agentsv1alpha1.Sandbox); ok {
							patchData, setsPaused := sandboxPatchSetsPaused(t, patch, obj)
							if setsPaused {
								if bytes.Contains(patchData, []byte(`"resourceVersion"`)) {
									optimisticLockSeen = true
								}
								autoPausePatches++
								if tt.injectPatchErr != nil {
									return tt.injectPatchErr
								}
							}
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			rl := core.NewRateLimiter()
			reconciler := &SandboxReconciler{
				Client: cli,
				Scheme: scheme,
				controls: core.NewSandboxControl(core.SandboxControlArgs{
					Client:      cli,
					Recorder:    fakeRecorder,
					RateLimiter: rl,
					PodControl:  core.NewPodControl(cli, fakeRecorder, core.GeneratePodFromSandbox),
				}),
				checkpointControl: core.NewCheckpointControl(cli, fakeRecorder),
				rateLimiter:       rl,
			}

			req := ctrl.Request{
				NamespacedName: types.NamespacedName{Name: tt.sandbox.Name, Namespace: tt.sandbox.Namespace},
			}
			result, err := reconciler.Reconcile(context.Background(), req)
			if err != nil {
				t.Fatalf("unexpected reconcile error: %v", err)
			}

			if tt.expectAutoPausePatch {
				if autoPausePatches == 0 {
					t.Fatalf("expected auto-pause patch to be issued")
				}
				if !optimisticLockSeen {
					t.Fatalf("expected auto-pause patch to include optimistic-lock resourceVersion")
				}
			} else if autoPausePatches > 0 {
				t.Fatalf("did not expect auto-pause patch, got %d", autoPausePatches)
			}

			if tt.expectRequeue != result.Requeue {
				t.Fatalf("expected Requeue=%v, got result=%+v", tt.expectRequeue, result)
			}
			if tt.expectRequeueAfter != 0 {
				if delta := result.RequeueAfter - tt.expectRequeueAfter; delta < -2*time.Second || delta > 2*time.Second {
					t.Fatalf("expected RequeueAfter within 2s of %v, got %v", tt.expectRequeueAfter, result.RequeueAfter)
				}
			}

			updated := &agentsv1alpha1.Sandbox{}
			if err := cli.Get(context.TODO(), req.NamespacedName, updated); err != nil {
				t.Fatalf("failed to get sandbox after reconcile: %v", err)
			}
			if updated.Spec.Paused != tt.expectPausedAfter {
				t.Fatalf("expected Spec.Paused=%v, got %v", tt.expectPausedAfter, updated.Spec.Paused)
			}
			if tt.expectPauseTimeUnchanged {
				if updated.Spec.PauseTime == nil || !updated.Spec.PauseTime.Time.Equal(tt.sandbox.Spec.PauseTime.Time) {
					t.Fatalf("expected Spec.PauseTime unchanged at %v, got %v", tt.sandbox.Spec.PauseTime, updated.Spec.PauseTime)
				}
				if tt.sandbox.Spec.ShutdownTime != nil &&
					(updated.Spec.ShutdownTime == nil || !updated.Spec.ShutdownTime.Time.Equal(tt.sandbox.Spec.ShutdownTime.Time)) {
					t.Fatalf("expected Spec.ShutdownTime unchanged at %v, got %v", tt.sandbox.Spec.ShutdownTime, updated.Spec.ShutdownTime)
				}
			}
		})
	}
}

func TestSandboxReconciler_AutoPauseReservePausedRetention(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := time.Now().Add(-time.Minute)
	tests := []struct {
		name                 string
		annotationValue      *string
		expectAnnotation     string
		initialShutdown      *metav1.Time
		nilPauseTime         bool
		futurePauseTime      bool
		injectPatchConflict  bool
		expectPaused         bool
		expectRequeue        bool
		expectDeleted        bool
		expectShutdownChange bool
	}{
		{
			name:                 "default annotation recalculates shutdown",
			annotationValue:      ptr.To(timeout.ReservePausedSandboxDurationForeverValue),
			initialShutdown:      ptr.To(metav1.NewTime(time.Now().Add(time.Hour))),
			expectPaused:         true,
			expectShutdownChange: true,
		},
		{
			name:                 "custom annotation recalculates shutdown",
			annotationValue:      ptr.To("30m"),
			initialShutdown:      ptr.To(metav1.NewTime(time.Now().Add(time.Hour))),
			expectPaused:         true,
			expectShutdownChange: true,
		},
		{
			name:                 "expired shutdown still auto-pauses before deletion",
			annotationValue:      ptr.To("30m"),
			initialShutdown:      ptr.To(metav1.NewTime(time.Now().Add(-time.Second))),
			expectPaused:         true,
			expectShutdownChange: true,
		},
		{
			name:                 "no annotation keeps existing CRD behavior",
			initialShutdown:      ptr.To(metav1.NewTime(time.Now().Add(time.Hour))),
			expectPaused:         true,
			expectShutdownChange: false,
		},
		{
			name:            "no annotation with expired pause and shutdown deletes",
			initialShutdown: ptr.To(metav1.NewTime(time.Now().Add(-time.Second))),
			expectDeleted:   true,
		},
		{
			name:                 "annotation with nil shutdown preserves never-timeout",
			annotationValue:      ptr.To(timeout.ReservePausedSandboxDurationForeverValue),
			initialShutdown:      nil,
			expectPaused:         true,
			expectShutdownChange: false,
		},
		{
			name:                 "invalid annotation patches paused without backfilling default",
			annotationValue:      ptr.To("invalid"),
			initialShutdown:      ptr.To(metav1.NewTime(time.Now().Add(time.Hour))),
			expectPaused:         true,
			expectShutdownChange: true,
		},
		{
			name:                "patch conflict requeues and leaves spec unchanged",
			initialShutdown:     ptr.To(metav1.NewTime(time.Now().Add(time.Hour))),
			injectPatchConflict: true,
			expectPaused:        false,
			expectRequeue:       true,
		},
		{
			name:            "annotation present but nil pause time with expired shutdown deletes",
			annotationValue: ptr.To(timeout.ReservePausedSandboxDurationForeverValue),
			initialShutdown: ptr.To(metav1.NewTime(time.Now().Add(-time.Second))),
			nilPauseTime:    true,
			expectDeleted:   true,
		},
		{
			name:            "annotation present with future pause time and expired shutdown deletes",
			annotationValue: ptr.To(timeout.ReservePausedSandboxDurationForeverValue),
			initialShutdown: ptr.To(metav1.NewTime(time.Now().Add(-time.Second))),
			futurePauseTime: true,
			expectDeleted:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			annotations := map[string]string{}
			if tt.annotationValue != nil {
				annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration] = *tt.annotationValue
			}
			var pauseTime *metav1.Time
			if tt.futurePauseTime {
				pauseTime = &metav1.Time{Time: time.Now().Add(10 * time.Minute)}
			} else if !tt.nilPauseTime {
				pauseTime = &metav1.Time{Time: now}
			}
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "auto-pause-retention",
					Namespace:       "default",
					Finalizers:      []string{core.SandboxFinalizer},
					ResourceVersion: "42",
					Annotations:     annotations,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused:       false,
					PauseTime:    pauseTime,
					ShutdownTime: tt.initialShutdown,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test", Image: "nginx"}}},
						},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
					Conditions: []metav1.Condition{
						{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue},
					},
				},
			}

			autoPausePatches := 0
			optimisticLockSeen := false
			var autoPausePatchData []byte
			fakeRecorder := record.NewFakeRecorder(100)
			cli := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
				WithObjects(sandbox).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*agentsv1alpha1.Sandbox); ok {
							patchData, setsPaused := sandboxPatchSetsPaused(t, patch, obj)
							if setsPaused {
								if bytes.Contains(patchData, []byte(`"resourceVersion"`)) {
									optimisticLockSeen = true
								}
								autoPausePatchData = append([]byte(nil), patchData...)
								autoPausePatches++
								if tt.injectPatchConflict {
									return apierrors.NewConflict(schema.GroupResource{Group: agentsv1alpha1.GroupVersion.Group, Resource: "sandboxes"}, sandbox.Name, fmt.Errorf("simulated conflict"))
								}
							}
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}).
				Build()
			rl := core.NewRateLimiter()
			reconciler := &SandboxReconciler{
				Client: cli,
				Scheme: scheme,
				controls: core.NewSandboxControl(core.SandboxControlArgs{
					Client:      cli,
					Recorder:    fakeRecorder,
					RateLimiter: rl,
					PodControl:  core.NewPodControl(cli, fakeRecorder, core.GeneratePodFromSandbox),
				}),
				checkpointControl: core.NewCheckpointControl(cli, fakeRecorder),
				rateLimiter:       rl,
				recorder:          fakeRecorder,
			}

			req := ctrl.Request{
				NamespacedName: types.NamespacedName{Name: sandbox.Name, Namespace: sandbox.Namespace},
			}
			result, err := reconciler.Reconcile(context.Background(), req)
			require.NoError(t, err)

			assert.Equal(t, tt.expectRequeue, result.Requeue)
			if tt.expectDeleted {
				assert.Equal(t, 0, autoPausePatches, "did not expect auto-pause patch before delete")
				updated := &agentsv1alpha1.Sandbox{}
				getErr := cli.Get(context.TODO(), req.NamespacedName, updated)
				if getErr == nil {
					assert.False(t, updated.DeletionTimestamp.IsZero(), "expected sandbox to be deleting")
				} else {
					assert.True(t, apierrors.IsNotFound(getErr), "expected not found or deleting sandbox, got %v", getErr)
				}
				return
			}
			if !tt.expectShutdownChange {
				require.Equal(t, 1, autoPausePatches, "expected one auto-pause patch")
				assert.True(t, optimisticLockSeen, "expected auto-pause patch to include optimistic-lock resourceVersion")
			}
			if !tt.expectShutdownChange && !tt.injectPatchConflict {
				assert.NotContains(t, string(autoPausePatchData), "shutdownTime")
			}

			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(context.TODO(), req.NamespacedName, updated))
			assert.Equal(t, tt.expectPaused, updated.Spec.Paused)
			if tt.expectAnnotation != "" {
				assert.Equal(t, tt.expectAnnotation, updated.Annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration])
			} else if tt.annotationValue != nil {
				assert.Equal(t, *tt.annotationValue, updated.Annotations[agentsv1alpha1.AnnotationReservePausedSandboxDuration])
			}

			if tt.injectPatchConflict {
				assert.False(t, updated.Spec.Paused)
				if tt.initialShutdown == nil {
					assert.Nil(t, updated.Spec.ShutdownTime)
				} else {
					require.NotNil(t, updated.Spec.ShutdownTime)
					assert.True(t, timeout.NormalizeTime(updated.Spec.ShutdownTime.Time).Equal(timeout.NormalizeTime(tt.initialShutdown.Time)))
				}
				return
			}

			if tt.expectShutdownChange {
				require.NotNil(t, updated.Spec.ShutdownTime)
				require.NotNil(t, updated.Spec.PauseTime)
				retention := timeout.ForeverReservePausedSandboxDuration
				if tt.annotationValue != nil && *tt.annotationValue == "30m" {
					retention = 30 * time.Minute
				}
				assert.WithinDuration(t, time.Now().Add(retention), updated.Spec.ShutdownTime.Time, 5*time.Second)
				assert.WithinDuration(t, updated.Spec.ShutdownTime.Time, updated.Spec.PauseTime.Time, time.Second)
			} else if tt.initialShutdown == nil {
				assert.Nil(t, updated.Spec.ShutdownTime)
			} else {
				require.NotNil(t, updated.Spec.ShutdownTime)
				assert.True(t, timeout.NormalizeTime(updated.Spec.ShutdownTime.Time).Equal(timeout.NormalizeTime(tt.initialShutdown.Time)))
			}
		})
	}
}

func TestSandboxReconciler_CalcTimeoutRequeue(t *testing.T) {
	now := metav1.NewTime(time.Date(2026, 6, 17, 9, 0, 0, 0, time.UTC))
	past := metav1.NewTime(now.Add(-time.Second))
	exact := metav1.NewTime(now.Time)
	pauseSoon := metav1.NewTime(now.Add(5 * time.Second))
	pauseLater := metav1.NewTime(now.Add(10 * time.Second))
	shutdownSoon := metav1.NewTime(now.Add(3 * time.Second))
	shutdownLater := metav1.NewTime(now.Add(10 * time.Second))
	deletingAt := metav1.NewTime(now.Add(-time.Minute))

	tests := []struct {
		name         string
		pauseTime    *metav1.Time
		shutdownTime *metav1.Time
		paused       bool
		deletingAt   *metav1.Time
		expect       time.Duration
	}{
		{
			name: "no timeout returns zero",
		},
		{
			name:      "future pause time returns pause delta",
			pauseTime: &pauseSoon,
			expect:    5 * time.Second,
		},
		{
			name:         "future shutdown time returns shutdown delta",
			shutdownTime: &shutdownSoon,
			expect:       3 * time.Second,
		},
		{
			name:         "both future times uses pause when earlier",
			pauseTime:    &pauseSoon,
			shutdownTime: &shutdownLater,
			expect:       5 * time.Second,
		},
		{
			name:         "both future times uses shutdown when earlier",
			pauseTime:    &pauseLater,
			shutdownTime: &shutdownSoon,
			expect:       3 * time.Second,
		},
		{
			name:      "past pause time returns zero",
			pauseTime: &past,
		},
		{
			name:      "exact pause time returns zero",
			pauseTime: &exact,
		},
		{
			name:         "past shutdown time returns zero",
			shutdownTime: &past,
		},
		{
			name:         "exact shutdown time returns zero",
			shutdownTime: &exact,
		},
		{
			name:      "paused sandbox ignores future pause time",
			pauseTime: &pauseSoon,
			paused:    true,
		},
		{
			name:         "paused sandbox still requeues future shutdown time",
			pauseTime:    &pauseSoon,
			shutdownTime: &shutdownLater,
			paused:       true,
			expect:       10 * time.Second,
		},
		{
			name:         "deleting sandbox ignores future shutdown time",
			shutdownTime: &shutdownSoon,
			deletingAt:   &deletingAt,
		},
	}

	reconciler := &SandboxReconciler{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: tt.deletingAt,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused:       tt.paused,
					PauseTime:    tt.pauseTime,
					ShutdownTime: tt.shutdownTime,
				},
			}

			assert.Equal(t, tt.expect, reconciler.calcTimeoutRequeue(box, now))
		})
	}
}

func TestPauseTimeReached(t *testing.T) {
	now := metav1.NewTime(time.Now().Truncate(time.Second))
	cases := []struct {
		name      string
		pauseTime metav1.Time
		now       metav1.Time
		expectDue bool
	}{
		{
			name:      "past pause time is due",
			pauseTime: metav1.NewTime(now.Add(-time.Second)),
			now:       now,
			expectDue: true,
		},
		{
			name:      "exact pause time is due",
			pauseTime: now,
			now:       now,
			expectDue: true,
		},
		{
			name:      "future pause time is not due",
			pauseTime: metav1.NewTime(now.Add(time.Second)),
			now:       now,
			expectDue: false,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if got := pauseTimeReached(&tt.pauseTime, tt.now); got != tt.expectDue {
				t.Fatalf("pauseTimeReached() = %v, want %v", got, tt.expectDue)
			}
		})
	}
}

func TestSandboxReconcile_WithVolumeClaimTemplates(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name           string
		sandbox        *agentsv1alpha1.Sandbox
		existingPVCs   []client.Object
		expectPVCCount int
		expectPVCNames []string
		wantErr        bool
	}{
		{
			name: "no volume claim templates - should not create any PVCs",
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
			expectPVCCount: 0,
			expectPVCNames: []string{},
			wantErr:        false,
		},
		{
			name: "single volume claim template - should create one PVC",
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
									{
										Name:  "test-container",
										Image: "nginx:latest",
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
			},
			expectPVCCount: 1,
			expectPVCNames: []string{"www-test-sandbox"},
			wantErr:        false,
		},
		{
			name: "multiple volume claim templates - should create multiple PVCs",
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
									{
										Name:  "test-container",
										Image: "nginx:latest",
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
							{
								ObjectMeta: metav1.ObjectMeta{
									Name: "data",
								},
								Spec: corev1.PersistentVolumeClaimSpec{
									AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
									Resources: corev1.VolumeResourceRequirements{
										Requests: corev1.ResourceList{
											corev1.ResourceStorage: resource.MustParse("5Gi"),
										},
									},
								},
							},
						},
					},
				},
			},
			expectPVCCount: 2,
			expectPVCNames: []string{"www-test-sandbox", "data-test-sandbox"},
			wantErr:        false,
		},
		{
			name: "PVC already exists - should not create duplicate",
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
									{
										Name:  "test-container",
										Image: "nginx:latest",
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
			},
			existingPVCs: []client.Object{
				&corev1.PersistentVolumeClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "www-test-sandbox",
						Namespace: "default",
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
			expectPVCCount: 1,
			expectPVCNames: []string{"www-test-sandbox"},
			wantErr:        false,
		},
		{
			name: "PVC with empty template name - should return error",
			sandbox: &agentsv1alpha1.Sandbox{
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
						VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
							{
								ObjectMeta: metav1.ObjectMeta{
									Name: "",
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
			},
			existingPVCs:   []client.Object{},
			expectPVCCount: 0,
			expectPVCNames: []string{},
			wantErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup client with existing PVCs if any
			objects := []client.Object{}
			if tt.sandbox != nil {
				objects = append(objects, tt.sandbox)
			}
			objects = append(objects, tt.existingPVCs...)

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			reconciler := &SandboxReconciler{
				Client: fakeClient,
				Scheme: scheme,
			}

			ctx := context.Background()
			err := reconciler.ensureVolumeClaimTemplates(ctx, tt.sandbox)

			if (err != nil) != tt.wantErr {
				t.Errorf("ensureVolumeClaimTemplates() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if !tt.wantErr {
				// List PVCs to verify they were created
				pvcList := &corev1.PersistentVolumeClaimList{}
				err = fakeClient.List(ctx, pvcList, client.InNamespace(tt.sandbox.Namespace))
				if err != nil {
					t.Errorf("Failed to list PVCs: %v", err)
					return
				}

				if len(pvcList.Items) != tt.expectPVCCount {
					t.Errorf("Expected %d PVCs, got %d", tt.expectPVCCount, len(pvcList.Items))
				}

				// Verify expected PVC names exist
				createdPVCNames := make([]string, len(pvcList.Items))
				for i, pvc := range pvcList.Items {
					createdPVCNames[i] = pvc.Name
				}

				for _, expectedName := range tt.expectPVCNames {
					found := false
					for _, actualName := range createdPVCNames {
						if actualName == expectedName {
							found = true
							break
						}
					}
					if !found {
						t.Errorf("Expected PVC %s not found in created PVCs: %v", expectedName, createdPVCNames)
					}
				}

				// Verify PVC ownership for newly created PVCs
				for _, pvc := range pvcList.Items {
					// Skip checking ownership for existing PVCs that were in the initial objects
					isExistingPVC := false
					for _, existingPVC := range tt.existingPVCs {
						if existingPVC.GetName() == pvc.Name {
							isExistingPVC = true
							break
						}
					}

					if !isExistingPVC {
						if len(pvc.OwnerReferences) == 0 {
							t.Errorf("PVC %s does not have owner reference", pvc.Name)
							continue
						}
						ownerRef := pvc.OwnerReferences[0]
						if ownerRef.Name != tt.sandbox.Name {
							t.Errorf("PVC %s owner reference name is %s, expected %s", pvc.Name, ownerRef.Name, tt.sandbox.Name)
						}
					}
				}
			}
		})
	}
}

func TestCalculateStatus(t *testing.T) {
	claimBox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-sandbox", Namespace: "default", Generation: 2},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "test", Image: "nginx:v2"}},
				}},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{UpdateRevision: "old-revision", ObservedGeneration: 1},
	}
	claimRevision, _ := revision.HashPodTemplate(claimBox.Spec.Template)
	claimPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{agentsv1alpha1.PodLabelTemplateHash: claimRevision}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	priorClaimStatus := func(reason string) *agentsv1alpha1.SandboxStatus {
		conditionStatus := metav1.ConditionFalse
		if reason == agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded {
			conditionStatus = metav1.ConditionTrue
		}
		return &agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning, UpdateRevision: "old-revision", ObservedGeneration: 1,
			Conditions: []metav1.Condition{
				{Type: string(agentsv1alpha1.SandboxConditionInplaceUpdate), Status: conditionStatus, Reason: reason, ObservedGeneration: 1},
				{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxReadyReasonPodReady},
			},
		}
	}
	expectClaimReset := func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
		require.Equal(t, claimRevision, status.UpdateRevision)
		require.Nil(t, sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionInplaceUpdate)))
	}
	unchangedClaimBox := claimBox.DeepCopy()
	unchangedClaimBox.Status.UpdateRevision = claimRevision
	unchangedClaimStatus := priorClaimStatus(agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded)
	unchangedClaimStatus.UpdateRevision = claimRevision
	pausingClaimBox := claimBox.DeepCopy()
	pausingClaimBox.Spec.Paused = true
	pausingClaimStatus := priorClaimStatus(agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded)
	pausingClaimStatus.Phase = agentsv1alpha1.SandboxPaused

	tests := []struct {
		name              string
		pod               *corev1.Pod
		box               *agentsv1alpha1.Sandbox
		initStatus        *agentsv1alpha1.SandboxStatus
		expectedPhase     agentsv1alpha1.SandboxPhase
		expectedMessage   string
		expectedShouldReq bool
		checkConditions   func(t *testing.T, status *agentsv1alpha1.SandboxStatus)
	}{
		{
			name: "new claim revision clears previous success even when pod hash already matches",
			pod:  claimPod, box: claimBox, initStatus: priorClaimStatus(agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded),
			expectedPhase: agentsv1alpha1.SandboxRunning, checkConditions: expectClaimReset,
		},
		{
			name: "new claim revision clears previous failure",
			pod:  claimPod, box: claimBox, initStatus: priorClaimStatus(agentsv1alpha1.SandboxInplaceUpdateReasonFailed),
			expectedPhase: agentsv1alpha1.SandboxRunning, checkConditions: expectClaimReset,
		},
		{
			name: "new claim revision clears previous unsupported resize",
			pod:  claimPod, box: claimBox, initStatus: priorClaimStatus(agentsv1alpha1.SandboxInplaceUpdateReasonUnsupportedResize),
			expectedPhase: agentsv1alpha1.SandboxRunning, checkConditions: expectClaimReset,
		},
		{
			name: "generation change without a new revision preserves claim terminal state",
			pod:  claimPod, box: unchangedClaimBox, initStatus: unchangedClaimStatus,
			expectedPhase: agentsv1alpha1.SandboxRunning,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
				require.NotNil(t, cond)
				require.Equal(t, agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded, cond.Reason)
				ready := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionReady))
				require.NotNil(t, ready)
				require.Equal(t, metav1.ConditionTrue, ready.Status)
			},
		},
		{
			name: "pausing claim retains terminal state while retaining old revision",
			pod:  claimPod, box: pausingClaimBox, initStatus: pausingClaimStatus,
			expectedPhase: agentsv1alpha1.SandboxPaused,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				require.Equal(t, "old-revision", status.UpdateRevision)
				cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
				require.NotNil(t, cond)
				require.Equal(t, agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded, cond.Reason)
			},
		},
		{
			name: "empty phase should set to pending",
			pod:  nil,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:  "test",
										Image: "nginx:latest",
									},
								},
							},
						},
					},
				},
			},
			initStatus:        &agentsv1alpha1.SandboxStatus{},
			expectedPhase:     agentsv1alpha1.SandboxPending,
			expectedShouldReq: false,
		},
		{
			name: "running phase with nil pod should set to failed",
			pod:  nil,
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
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
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectedPhase:     agentsv1alpha1.SandboxFailed,
			expectedMessage:   "Pod Not Found",
			expectedShouldReq: true,
		},
		{
			name: "running phase with pod deletion timestamp should set to failed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-sandbox",
					Namespace:         "default",
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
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
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectedPhase:     agentsv1alpha1.SandboxFailed,
			expectedMessage:   "Pod Not Found",
			expectedShouldReq: true,
		},
		{
			name: "running phase with pod succeeded should set to succeeded",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodSucceeded,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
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
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectedPhase:     agentsv1alpha1.SandboxSucceeded,
			expectedMessage:   "Pod status phase is Succeeded",
			expectedShouldReq: true,
		},
		{
			name: "running phase with pod failed should set to failed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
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
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectedPhase:     agentsv1alpha1.SandboxFailed,
			expectedMessage:   "Pod status phase is Failed",
			expectedShouldReq: true,
		},
		{
			name: "running phase with paused spec should set to paused",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: true,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionResumed),
						Status: metav1.ConditionTrue,
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxPaused,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				// Should remove resumed condition
				for _, cond := range status.Conditions {
					if cond.Type == string(agentsv1alpha1.SandboxConditionResumed) {
						t.Errorf("Resumed condition should be removed")
					}
				}
			},
		},
		{
			name: "post-upgrade with spec.paused=true should re-pause",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue},
					},
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: true,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionUpgrading),
						Status: metav1.ConditionTrue,
						Reason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
					},
					{
						Type:   string(agentsv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
						Reason: agentsv1alpha1.SandboxReadyReasonPodReady,
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxPaused,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				// Should remove Resumed condition (exclusive with Paused)
				for _, cond := range status.Conditions {
					if cond.Type == string(agentsv1alpha1.SandboxConditionResumed) {
						t.Errorf("Resumed condition should be removed when re-pausing")
					}
				}
			},
		},
		{
			name: "post-upgrade with spec.paused=false should stay running",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
					Conditions: []corev1.PodCondition{
						{Type: corev1.PodReady, Status: corev1.ConditionTrue},
					},
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: false,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionUpgrading),
						Status: metav1.ConditionTrue,
						Reason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
					},
					{
						Type:   string(agentsv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
						Reason: agentsv1alpha1.SandboxReadyReasonPodReady,
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxRunning,
			expectedShouldReq: false,
		},
		{
			name: "paused phase with paused condition true and not paused spec should set to resuming",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: false,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPaused,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionTrue,
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxResuming,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				// Paused condition must be preserved — the Resuming stage reads
				// its reason to dispatch the matching resume strategy. It is
				// removed only after resume succeeds.
				pausedCond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionPaused))
				require.NotNil(t, pausedCond, "Paused condition should be preserved when entering Resuming")
				// Should add resumed condition with false status
				found := false
				for _, cond := range status.Conditions {
					if cond.Type == string(agentsv1alpha1.SandboxConditionResumed) {
						found = true
						if cond.Status != metav1.ConditionFalse {
							t.Errorf("Resumed condition status should be false, got %s", cond.Status)
						}
						if cond.Reason != agentsv1alpha1.SandboxResumeReasonCreatePod {
							t.Errorf("Resumed condition reason should be CreatePod, got %s", cond.Reason)
						}
					}
				}
				if !found {
					t.Errorf("Resumed condition should be added")
				}
			},
		},
		{
			name: "paused phase with paused condition false and not paused spec should stay paused",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: false,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					UpdateRevision: "old-hash",
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPaused,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionFalse,
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxPaused,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				// While pausing, UpdateRevision must be preserved so that
				// template changes can be detected once the pause completes.
				assert.Equal(t, "old-hash", status.UpdateRevision,
					"UpdateRevision should be preserved while pausing")
			},
		},
		{
			name: "paused still pausing with template change should preserve old UpdateRevision for later detection",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 2,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: true,
					UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{
						Type: agentsv1alpha1.SandboxUpgradePolicyRecreate,
					},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx:v2"}},
							},
						},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					UpdateRevision: "old-hash",
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPaused,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionFalse,
						Reason: agentsv1alpha1.SandboxPausedReasonPending,
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxPaused,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				// UpdateRevision must be the OLD value, not the new hash,
				// so that when pause completes the template change is detected.
				assert.Equal(t, "old-hash", status.UpdateRevision,
					"UpdateRevision should be preserved as old-hash while pausing, "+
						"got %s which would prevent upgrade detection after pause", status.UpdateRevision)
			},
		},
		{
			name: "paused with resume trigger annotation should transition to upgrading",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationUpgradeResumeTrigger: agentsv1alpha1.True,
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: true,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPaused,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionTrue,
					},
					{
						Type:   string(agentsv1alpha1.SandboxConditionUpgrading),
						Status: metav1.ConditionTrue,
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxUpgrading,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				// Upgrading condition should be removed so the upgrade flow
				// starts fresh from the Resuming stage.
				upgradingCond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionUpgrading))
				assert.Nil(t, upgradingCond, "Upgrading condition should be removed when resume trigger fires")
				// Paused condition must be preserved — the upgrade Resuming stage
				// relies on it to decide whether to wake the sandbox first.
				pausedCond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionPaused))
				require.NotNil(t, pausedCond, "Paused condition should be preserved")
				assert.Equal(t, metav1.ConditionTrue, pausedCond.Status)
			},
		},
		{
			name: "paused with spec.Paused=false (un-pause) should transition to resuming, not trigger upgrade",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationUpgradeResumeTrigger: agentsv1alpha1.True,
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: false,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPaused,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionTrue,
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxResuming,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				// Un-pause takes priority over the resume trigger annotation.
				// The Paused condition is preserved so the Resuming stage can
				// dispatch the matching resume strategy from its reason.
				pausedCond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionPaused))
				require.NotNil(t, pausedCond, "Paused condition should be preserved when un-pausing")
				resumedCond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionResumed))
				require.NotNil(t, resumedCond, "Resumed condition should be added")
				assert.Equal(t, metav1.ConditionFalse, resumedCond.Status)
			},
		},
		{
			name: "running phase with running pod should stay running",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: false,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectedPhase:     agentsv1alpha1.SandboxRunning,
			expectedShouldReq: false,
		},
		{
			name: "pending phase with pod failed should set to failed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodFailed,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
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
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPending,
			},
			expectedPhase:     agentsv1alpha1.SandboxFailed,
			expectedMessage:   "Pod status phase is Failed",
			expectedShouldReq: true,
		},
		{
			name: "running phase with hash mismatch and recreate policy should transition to upgrading and remove upgrading condition",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.PodLabelTemplateHash: "old-hash",
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: false,
					UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{
						Type: agentsv1alpha1.SandboxUpgradePolicyRecreate,
					},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx:v2"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionTrue,
						Reason:             "PreviousUpgrade",
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxUpgrading,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				// Upgrading condition should be removed when entering upgrading phase
				for _, cond := range status.Conditions {
					if cond.Type == string(agentsv1alpha1.SandboxConditionUpgrading) {
						t.Errorf("Upgrading condition should be removed, but still exists")
					}
				}
			},
		},
		{
			// inplace still runs the upgrade lifecycle on a template change, so it
			// must transition into Upgrading. The InplaceUpdate condition belongs to
			// the claim path only: the upgrade path neither reads nor clears it, so a
			// leftover from a previous claim round stays as is.
			name: "running phase with hash mismatch and inplace policy should transition to upgrading",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.PodLabelTemplateHash: "old-hash",
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: false,
					UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{
						Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate,
					},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx:v2"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionInplaceUpdate),
						Status:             metav1.ConditionFalse,
						Reason:             agentsv1alpha1.SandboxInplaceUpdateReasonFailed,
						Message:            "previous round failed",
						LastTransitionTime: metav1.Now(),
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxUpgrading,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				// The upgrade path does not touch the claim's InplaceUpdate condition,
				// so a leftover condition should remain as is.
				require.NotNil(t, sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionInplaceUpdate)))
			},
		},
		{
			// Without an upgrade policy the sandbox stays Running and applies the
			// change in place: this is the SandboxClaim delivery path, which breaks
			// if the sandbox leaves Running.
			name: "running phase with hash mismatch and no policy should stay running",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.PodLabelTemplateHash: "old-hash",
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: false,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx:v2"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectedPhase:     agentsv1alpha1.SandboxRunning,
			expectedShouldReq: false,
		},
		{
			name: "pending phase with pod succeed should set to succeed",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodSucceeded,
				},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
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
			},
			initStatus:        &agentsv1alpha1.SandboxStatus{},
			expectedPhase:     agentsv1alpha1.SandboxSucceeded,
			expectedMessage:   "Pod status phase is Succeeded",
			expectedShouldReq: true,
		},
		{
			name: "running phase with cleanup annotations should transition to cleaning",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:        "true",
						agentsv1alpha1.AnnotationCleanupEnabled: "true",
					},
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
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectedPhase:     agentsv1alpha1.SandboxRecycling,
			expectedShouldReq: false,
		},
		{
			name: "running phase with only cleanup annotation (no cleanup-enabled) should not transition",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup: "true",
					},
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
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectedPhase:     agentsv1alpha1.SandboxRunning,
			expectedShouldReq: false,
		},
		{
			name: "running phase with cleanup annotations and VolumeClaimTemplates should reject and stay running",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:        "true",
						agentsv1alpha1.AnnotationCleanupEnabled: "true",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
						VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
							{ObjectMeta: metav1.ObjectMeta{Name: "data"}},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectedPhase:     agentsv1alpha1.SandboxRunning,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionRecycling))
				require.NotNil(t, cond, "Cleaning condition should be set")
				assert.Equal(t, metav1.ConditionFalse, cond.Status)
				assert.Equal(t, agentsv1alpha1.SandboxRecyclingReasonRejected, cond.Reason)
				assert.Contains(t, cond.Message, "persistent volume claims")
			},
		},
		{
			name: "running phase with cleanup annotations and PVC in pod template volumes should reject and stay running",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:        "true",
						agentsv1alpha1.AnnotationCleanupEnabled: "true",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
								Volumes: []corev1.Volume{
									{
										Name: "data",
										VolumeSource: corev1.VolumeSource{
											PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
												ClaimName: "my-pvc",
											},
										},
									},
								},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxRunning,
			},
			expectedPhase:     agentsv1alpha1.SandboxRunning,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionRecycling))
				require.NotNil(t, cond, "Cleaning condition should be set")
				assert.Equal(t, metav1.ConditionFalse, cond.Status)
				assert.Equal(t, agentsv1alpha1.SandboxRecyclingReasonRejected, cond.Reason)
			},
		},
		{
			name: "paused phase with cleanup annotations should reject and stay paused",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			},
			box: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
					Annotations: map[string]string{
						agentsv1alpha1.AnnotationCleanup:        "true",
						agentsv1alpha1.AnnotationCleanupEnabled: "true",
					},
				},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: true,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
			},
			initStatus: &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxPaused,
				Conditions: []metav1.Condition{
					{
						Type:   string(agentsv1alpha1.SandboxConditionPaused),
						Status: metav1.ConditionTrue,
					},
				},
			},
			expectedPhase:     agentsv1alpha1.SandboxPaused,
			expectedShouldReq: false,
			checkConditions: func(t *testing.T, status *agentsv1alpha1.SandboxStatus) {
				cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionRecycling))
				require.NotNil(t, cond, "Cleaning condition should be set")
				assert.Equal(t, metav1.ConditionFalse, cond.Status)
				assert.Equal(t, agentsv1alpha1.SandboxRecyclingReasonRejected, cond.Reason)
				assert.Contains(t, cond.Message, "Paused state")
			},
		},
	}

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	fakeRecorder := record.NewFakeRecorder(100)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &SandboxReconciler{
		checkpointControl: core.NewCheckpointControl(fakeClient, record.NewFakeRecorder(10)),
		recorder:          fakeRecorder,
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Ensure pod has matching template hash to avoid false upgrade trigger
			if tt.pod != nil && tt.initStatus != nil && tt.initStatus.Phase == agentsv1alpha1.SandboxRunning {
				hash, _ := revision.HashPodTemplate(tt.box.Spec.Template)
				if tt.pod.Labels == nil {
					tt.pod.Labels = map[string]string{}
				}
				if _, exists := tt.pod.Labels[agentsv1alpha1.PodLabelTemplateHash]; !exists {
					tt.pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = hash
				}
			}

			args := core.EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       tt.box,
				NewStatus: tt.initStatus,
			}

			newStatus, shouldRequeue := reconciler.calculateStatus(context.Background(), args)

			if newStatus.Phase != tt.expectedPhase {
				t.Errorf("Expected phase %s, got %s", tt.expectedPhase, newStatus.Phase)
			}

			if tt.expectedMessage != "" && newStatus.Message != tt.expectedMessage {
				t.Errorf("Expected message %s, got %s", tt.expectedMessage, newStatus.Message)
			}

			if shouldRequeue != tt.expectedShouldReq {
				t.Errorf("Expected shouldRequeue %v, got %v", tt.expectedShouldReq, shouldRequeue)
			}

			if newStatus.ObservedGeneration != tt.box.Generation {
				t.Errorf("Expected observedGeneration %d, got %d", tt.box.Generation, newStatus.ObservedGeneration)
			}

			if newStatus.UpdateRevision == "" {
				t.Errorf("Expected updateRevision to be set")
			}

			if tt.checkConditions != nil {
				tt.checkConditions(t, newStatus)
			}
		})
	}
}

func TestCalculateStatus_InstallerUpdateTrigger(t *testing.T) {
	newInstallerBox := func(patchVersion, installedVersion string) *agentsv1alpha1.Sandbox {
		box := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-sandbox",
				Namespace:  "default",
				Generation: 1,
			},
			Spec: agentsv1alpha1.SandboxSpec{
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
						},
					},
				},
				UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{
					Type:         agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate,
					PatchVersion: patchVersion,
					Installer:    &agentsv1alpha1.InstallerSpec{Image: "installer:1.4.0"},
				},
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase:                 agentsv1alpha1.SandboxRunning,
				UpgradingPatchVersion: installedVersion,
				InstalledPatchVersion: installedVersion,
			},
		}
		hash, _ := revision.HashPodTemplate(box.Spec.Template)
		box.Status.UpdateRevision = hash
		return box
	}

	newRunningPodFor := func(box *agentsv1alpha1.Sandbox) *corev1.Pod {
		hash, _ := revision.HashPodTemplate(box.Spec.Template)
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-sandbox",
				Namespace: "default",
				Labels: map[string]string{
					agentsv1alpha1.PodLabelTemplateHash: hash,
				},
			},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}

	postResume := newInstallerBox("v2", "v1")
	postResume.Status.Conditions = []metav1.Condition{
		{Type: string(agentsv1alpha1.SandboxConditionResumed), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxResumeReasonReclaimAdopt},
		{Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionTrue},
		{Type: string(agentsv1alpha1.SandboxConditionPostResumeHook), Status: metav1.ConditionFalse, Reason: agentsv1alpha1.SandboxLifecycleHookReasonPending},
	}

	pausedBox := newInstallerBox("v1", "")
	pausedBox.Spec.Paused = true
	pausedBox.Annotations = map[string]string{agentsv1alpha1.AnnotationUpgradeResumeTrigger: agentsv1alpha1.True}
	pausedBox.Status.Phase = agentsv1alpha1.SandboxPaused
	pausedBox.Status.Conditions = []metav1.Condition{{
		Type:   string(agentsv1alpha1.SandboxConditionPaused),
		Status: metav1.ConditionTrue,
	}}

	completedBox := newInstallerBox("v1", "v1")
	completedBox.Spec.Paused = true
	completedBox.Spec.Template.Labels = map[string]string{"harness-version": "v1"}
	completedBox.Status.Conditions = []metav1.Condition{{
		Type: string(agentsv1alpha1.SandboxConditionUpgrading), Status: metav1.ConditionTrue,
		Reason: agentsv1alpha1.SandboxUpgradingReasonSucceeded,
	}}
	cleanedUpBox := completedBox.DeepCopy()
	cleanedUpBox.Spec.UpgradePolicy = nil

	tests := []struct {
		name                     string
		box                      *agentsv1alpha1.Sandbox
		expectedPhase            agentsv1alpha1.SandboxPhase
		expectCondGone           bool
		expectedUpgradingVersion string
		expectedShouldRequeue    bool
		expectPauseStable        bool
	}{
		{
			name: "completed metadata upgrade pauses without restarting upgrade",
			box:  completedBox, expectedPhase: agentsv1alpha1.SandboxPaused,
			expectedUpgradingVersion: "v1", expectPauseStable: true,
		},
		{
			name: "completed metadata upgrade remains paused after policy cleanup",
			box:  cleanedUpBox, expectedPhase: agentsv1alpha1.SandboxPaused,
			expectedUpgradingVersion: "v1", expectPauseStable: true,
		},
		{
			name: "Reclaim waits for the pending PostResume hook before installing",
			box:  postResume, expectedPhase: agentsv1alpha1.SandboxRunning, expectedUpgradingVersion: "v1",
		},
		{
			name:                     "pending patch version triggers Upgrading",
			box:                      newInstallerBox("v1", ""),
			expectedPhase:            agentsv1alpha1.SandboxUpgrading,
			expectCondGone:           true,
			expectedUpgradingVersion: "v1",
			expectedShouldRequeue:    true,
		},
		{
			name:                     "new patch version replaces the completed attempt token",
			box:                      newInstallerBox("v2", "v1"),
			expectedPhase:            agentsv1alpha1.SandboxUpgrading,
			expectCondGone:           true,
			expectedUpgradingVersion: "v2",
			expectedShouldRequeue:    true,
		},
		{
			name:                     "paused upgrade records the attempt before resume",
			box:                      pausedBox,
			expectedPhase:            agentsv1alpha1.SandboxUpgrading,
			expectCondGone:           true,
			expectedUpgradingVersion: "v1",
			expectedShouldRequeue:    true,
		},
		{
			name:                     "installed patch version stays Running",
			box:                      newInstallerBox("v1", "v1"),
			expectedPhase:            agentsv1alpha1.SandboxRunning,
			expectedUpgradingVersion: "v1",
		},
		{
			name:          "empty patch version stays Running",
			box:           newInstallerBox("", ""),
			expectedPhase: agentsv1alpha1.SandboxRunning,
		},
	}

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			initStatus := tt.box.Status.DeepCopy()
			if tt.expectCondGone {
				initStatus.Conditions = append(initStatus.Conditions, metav1.Condition{
					Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
					Message:            "stale failure",
					LastTransitionTime: metav1.Now(),
				})
			}

			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			reconciler := &SandboxReconciler{
				checkpointControl: core.NewCheckpointControl(fakeClient, record.NewFakeRecorder(10)),
			}
			args := core.EnsureFuncArgs{
				Pod:       newRunningPodFor(tt.box),
				Box:       tt.box,
				NewStatus: initStatus,
			}
			newStatus, shouldRequeue := reconciler.calculateStatus(context.Background(), args)

			assert.Equal(t, tt.expectedPhase, newStatus.Phase)
			assert.Equal(t, tt.expectedShouldRequeue, shouldRequeue)
			assert.Equal(t, tt.expectedUpgradingVersion, newStatus.UpgradingPatchVersion)
			assert.Equal(t, tt.box.Status.InstalledPatchVersion, newStatus.InstalledPatchVersion)
			upgradeCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
			if tt.expectCondGone {
				assert.Nil(t, upgradeCond, "Upgrading condition must be removed on a fresh installer trigger")
			} else if tt.expectPauseStable {
				require.NotNil(t, upgradeCond)
				assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonSucceeded, upgradeCond.Reason)
				utils.SetSandboxCondition(newStatus, metav1.Condition{
					Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue,
				})
				args.NewStatus = newStatus
				newStatus, shouldRequeue = reconciler.calculateStatus(t.Context(), args)
				assert.Equal(t, agentsv1alpha1.SandboxPaused, newStatus.Phase)
				assert.False(t, shouldRequeue)
				upgradeCond = sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
				require.NotNil(t, upgradeCond)
				assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonSucceeded, upgradeCond.Reason)
			} else if upgradeCond != nil {
				assert.Equal(t, agentsv1alpha1.SandboxUpgradingReasonInstallingFailed, upgradeCond.Reason)
			}
			if tt.box.Status.Phase == agentsv1alpha1.SandboxPaused {
				pausedCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionPaused))
				require.NotNil(t, pausedCond)
				assert.Equal(t, metav1.ConditionTrue, pausedCond.Status)
			}
		})
	}
}

func TestCalculateStatus_InstallerUpdateResetFailedCondition(t *testing.T) {
	transitionTime := metav1.NewTime(time.Now().Add(-time.Hour))

	newUpgradingBox := func(patchVersion, upgradingVersion, installedVersion, reason string) *agentsv1alpha1.Sandbox {
		box := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "test-sandbox",
				Namespace:  "default",
				Generation: 1,
			},
			Spec: agentsv1alpha1.SandboxSpec{
				EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
						},
					},
				},
				UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{
					Type:         agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate,
					PatchVersion: patchVersion,
					Installer:    &agentsv1alpha1.InstallerSpec{Image: "installer:1.4.0"},
				},
			},
			Status: agentsv1alpha1.SandboxStatus{
				Phase:                 agentsv1alpha1.SandboxUpgrading,
				UpgradingPatchVersion: upgradingVersion,
				InstalledPatchVersion: installedVersion,
			},
		}
		if reason != "" {
			box.Status.Conditions = []metav1.Condition{{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             reason,
				Message:            "previous failure",
				LastTransitionTime: transitionTime,
			}}
		}
		hash, _ := revision.HashPodTemplate(box.Spec.Template)
		box.Status.UpdateRevision = hash
		return box
	}

	tests := []struct {
		name                     string
		box                      *agentsv1alpha1.Sandbox
		expectedReason           string
		expectedUpgradingVersion string
		expectedShouldRequeue    bool
	}{
		{
			name:                     "new version resets a failed first install",
			box:                      newUpgradingBox("v2", "v1", "", agentsv1alpha1.SandboxUpgradingReasonInstallingFailed),
			expectedReason:           agentsv1alpha1.SandboxUpgradingReasonPreUpgrade,
			expectedUpgradingVersion: "v2",
			expectedShouldRequeue:    true,
		},
		{
			name:                     "new version resets PreUpgradeFailed",
			box:                      newUpgradingBox("v2", "v1", "", agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed),
			expectedReason:           agentsv1alpha1.SandboxUpgradingReasonPreUpgrade,
			expectedUpgradingVersion: "v2",
			expectedShouldRequeue:    true,
		},
		{
			name:                     "new version resets PostUpgradeFailed",
			box:                      newUpgradingBox("v2", "v1", "v1", agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed),
			expectedReason:           agentsv1alpha1.SandboxUpgradingReasonPreUpgrade,
			expectedUpgradingVersion: "v2",
			expectedShouldRequeue:    true,
		},
		{
			name:                     "unchanged failed first install is not reset",
			box:                      newUpgradingBox("v1", "v1", "", agentsv1alpha1.SandboxUpgradingReasonInstallingFailed),
			expectedReason:           agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectedUpgradingVersion: "v1",
		},
		{
			name:                     "unchanged failed install after a previous success is not reset",
			box:                      newUpgradingBox("v2", "v2", "v1", agentsv1alpha1.SandboxUpgradingReasonInstallingFailed),
			expectedReason:           agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			expectedUpgradingVersion: "v2",
		},
		{
			name:                     "unchanged PreUpgradeFailed is not reset",
			box:                      newUpgradingBox("v1", "v1", "", agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed),
			expectedReason:           agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed,
			expectedUpgradingVersion: "v1",
		},
		{
			name:                     "unchanged PostUpgradeFailed is not reset",
			box:                      newUpgradingBox("v1", "v1", "v1", agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed),
			expectedReason:           agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed,
			expectedUpgradingVersion: "v1",
		},
		{
			name:                     "unchanged Installing is not reset",
			box:                      newUpgradingBox("v2", "v2", "v1", agentsv1alpha1.SandboxUpgradingReasonInstalling),
			expectedReason:           agentsv1alpha1.SandboxUpgradingReasonInstalling,
			expectedUpgradingVersion: "v2",
		},
		{
			name:                     "initial upgrade records its attempt before any action",
			box:                      newUpgradingBox("v1", "", "", ""),
			expectedUpgradingVersion: "v1",
			expectedShouldRequeue:    true,
		},
		{
			name:                     "recorded initial attempt proceeds without another status-only cycle",
			box:                      newUpgradingBox("v1", "v1", "", ""),
			expectedUpgradingVersion: "v1",
		},
	}

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			reconciler := &SandboxReconciler{
				checkpointControl: core.NewCheckpointControl(fakeClient, record.NewFakeRecorder(10)),
			}
			newStatus, shouldRequeue := reconciler.calculateStatus(t.Context(), core.EnsureFuncArgs{
				Box:       tt.box,
				NewStatus: tt.box.Status.DeepCopy(),
			})
			assert.Equal(t, tt.expectedShouldRequeue, shouldRequeue)
			assert.Equal(t, tt.expectedUpgradingVersion, newStatus.UpgradingPatchVersion)
			assert.Equal(t, tt.box.Status.InstalledPatchVersion, newStatus.InstalledPatchVersion)

			upgradeCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
			if tt.expectedReason == "" {
				assert.Nil(t, upgradeCond)
			} else {
				require.NotNil(t, upgradeCond)
				assert.Equal(t, tt.expectedReason, upgradeCond.Reason)
				assert.Equal(t, transitionTime, upgradeCond.LastTransitionTime)
				if tt.expectedReason == agentsv1alpha1.SandboxUpgradingReasonPreUpgrade {
					assert.Empty(t, upgradeCond.Message)
				} else {
					assert.Equal(t, "previous failure", upgradeCond.Message)
				}
			}

			persisted := tt.box.DeepCopy()
			persisted.Status = *newStatus.DeepCopy()
			nextStatus, shouldRequeue := reconciler.calculateStatus(t.Context(), core.EnsureFuncArgs{
				Box:       persisted,
				NewStatus: persisted.Status.DeepCopy(),
			})
			assert.False(t, shouldRequeue)
			assert.Equal(t, newStatus, nextStatus)
		})
	}
}

func TestSandboxReconciler_AddSandboxHashAnnotation(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	tests := []struct {
		name                 string
		sandbox              *agentsv1alpha1.Sandbox
		expectErr            bool
		expectHashAnnotation bool
		expectPatchCalled    bool
		checkResult          func(t *testing.T, result *agentsv1alpha1.Sandbox, original *agentsv1alpha1.Sandbox)
	}{
		{
			name: "sandbox without hash annotation - should add hash annotation",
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
									{
										Name:  "test",
										Image: "nginx:latest",
									},
								},
							},
						},
					},
				},
			},
			expectErr:            false,
			expectHashAnnotation: true,
			expectPatchCalled:    true,
			checkResult: func(t *testing.T, result *agentsv1alpha1.Sandbox, original *agentsv1alpha1.Sandbox) {
				if result == nil {
					t.Fatalf("Result sandbox should not be nil")
				}
				// Check hash annotation
				if result.Annotations == nil {
					t.Fatalf("Annotations should not be nil")
				}
				if result.Annotations[agentsv1alpha1.SandboxHashImmutablePart] == "" {
					t.Errorf("Hash annotation should be set")
				}
			},
		},
		{
			name: "sandbox with existing hash annotation - should return without patching",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox-with-hash",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.SandboxHashImmutablePart: "existing-hash",
					},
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
			},
			expectErr:            false,
			expectHashAnnotation: false,
			expectPatchCalled:    false,
			checkResult: func(t *testing.T, result *agentsv1alpha1.Sandbox, original *agentsv1alpha1.Sandbox) {
				if result == nil {
					t.Fatalf("Result sandbox should not be nil")
				}
				// Result should be the same as original
				if result.Name != original.Name {
					t.Errorf("Result should be the original sandbox")
				}
			},
		},
		{
			name: "sandbox with deletion timestamp - should return without patching",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "test-sandbox-deleting",
					Namespace:         "default",
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
					Finalizers:        []string{"some-finalizer"}, // Need a finalizer for fake client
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
			},
			expectErr:            false,
			expectHashAnnotation: false,
			expectPatchCalled:    false,
			checkResult: func(t *testing.T, result *agentsv1alpha1.Sandbox, original *agentsv1alpha1.Sandbox) {
				if result == nil {
					t.Fatalf("Result sandbox should not be nil")
				}
				// Result should be the same as original
				if result.Name != original.Name {
					t.Errorf("Result should be the original sandbox")
				}
			},
		},
		{
			name: "sandbox without annotations - should create annotations map",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-sandbox-no-annotations",
					Namespace:   "default",
					Annotations: nil,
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
			},
			expectErr:            false,
			expectHashAnnotation: true,
			expectPatchCalled:    true,
			checkResult: func(t *testing.T, result *agentsv1alpha1.Sandbox, original *agentsv1alpha1.Sandbox) {
				if result == nil {
					t.Fatalf("Result sandbox should not be nil")
				}
				// Check annotations map was created
				if result.Annotations == nil {
					t.Errorf("Annotations map should be created")
				}
				// Check hash annotation
				if result.Annotations[agentsv1alpha1.SandboxHashImmutablePart] == "" {
					t.Errorf("Hash annotation should be set")
				}
			},
		},
		{
			name: "sandbox with existing annotations - should preserve existing annotations",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox-with-annotations",
					Namespace: "default",
					Annotations: map[string]string{
						"existing-key": "existing-value",
					},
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
			},
			expectErr:            false,
			expectHashAnnotation: true,
			expectPatchCalled:    true,
			checkResult: func(t *testing.T, result *agentsv1alpha1.Sandbox, original *agentsv1alpha1.Sandbox) {
				if result == nil {
					t.Fatalf("Result sandbox should not be nil")
				}
				// Check existing annotation is preserved
				if result.Annotations["existing-key"] != "existing-value" {
					t.Errorf("Existing annotation should be preserved")
				}
				// Check hash annotation is added
				if result.Annotations[agentsv1alpha1.SandboxHashImmutablePart] == "" {
					t.Errorf("Hash annotation should be added")
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create fake client with initial objects
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.sandbox).Build()

			reconciler := &SandboxReconciler{
				Client: fakeClient,
				Scheme: scheme,
			}

			originalSandbox := tt.sandbox.DeepCopy()
			ctx := context.Background()

			// Call the method
			result, err := reconciler.addSandboxHashAnnotation(ctx, tt.sandbox)

			// Check error expectation
			if tt.expectErr && err == nil {
				t.Errorf("Expected error but got none")
			}
			if !tt.expectErr && err != nil {
				t.Errorf("Expected no error but got: %v", err)
			}

			// Run custom check if provided
			if tt.checkResult != nil {
				tt.checkResult(t, result, originalSandbox)
			}

			// If patch was expected, verify the sandbox in the fake client
			if tt.expectPatchCalled && !tt.expectErr {
				updatedSandbox := &agentsv1alpha1.Sandbox{}
				err := fakeClient.Get(ctx, types.NamespacedName{
					Name:      tt.sandbox.Name,
					Namespace: tt.sandbox.Namespace,
				}, updatedSandbox)
				if err != nil {
					t.Fatalf("Failed to get updated sandbox: %v", err)
				}

				// Verify hash annotation in persisted object
				if tt.expectHashAnnotation {
					if updatedSandbox.Annotations == nil {
						t.Errorf("Annotations should not be nil in persisted sandbox")
					} else if updatedSandbox.Annotations[agentsv1alpha1.SandboxHashImmutablePart] == "" {
						t.Errorf("Hash annotation should be set in persisted sandbox")
					}
				}
			}
		})
	}
}

func TestIsHighPrioritySandbox(t *testing.T) {
	tests := []struct {
		name     string
		sandbox  *agentsv1alpha1.Sandbox
		expected bool
	}{
		{
			name: "no priority annotation - should return false",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
				},
			},
			expected: false,
		},
		{
			name: "empty priority annotation - should return false",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.SandboxAnnotationPriority: "",
					},
				},
			},
			expected: false,
		},
		{
			name: "priority is 0 - should return false",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.SandboxAnnotationPriority: "0",
					},
				},
			},
			expected: false,
		},
		{
			name: "priority is negative - should return false",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.SandboxAnnotationPriority: "-1",
					},
				},
			},
			expected: false,
		},
		{
			name: "priority is 1 - should return true",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.SandboxAnnotationPriority: "1",
					},
				},
			},
			expected: true,
		},
		{
			name: "priority is positive - should return true",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.SandboxAnnotationPriority: "100",
					},
				},
			},
			expected: true,
		},
		{
			name: "invalid priority format - should return false",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-sandbox",
					Namespace: "default",
					Annotations: map[string]string{
						agentsv1alpha1.SandboxAnnotationPriority: "abc",
					},
				},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := core.IsHighPrioritySandbox(context.Background(), tt.sandbox)
			if result != tt.expected {
				t.Errorf("isHighPrioritySandbox() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestReconcile_SandboxLifecycle_ClearSpecThenDelete(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	ctx := context.Background()
	ns := "default"
	sbxName := "lifecycle-sandbox"

	// Setup fake client and reconciler
	fakeRecorder := record.NewFakeRecorder(100)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
		Build()
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      fakeClient,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(fakeClient, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(fakeClient, fakeRecorder),
		rateLimiter:       rl,
		metricsCleanup:    &fakeEnqueuer{},
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      sbxName,
			Namespace: ns,
		},
	}

	// Step 1: Create a Sandbox with Template, trigger reconcile, verify hash annotation is added
	t.Run("step1_create_sandbox_and_add_hash_annotation", func(t *testing.T) {
		sandbox := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:       sbxName,
				Namespace:  ns,
				UID:        "clear-template-uid",
				Generation: 1,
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

		if err := fakeClient.Create(ctx, sandbox); err != nil {
			t.Fatalf("Failed to create sandbox: %v", err)
		}

		result, err := reconciler.Reconcile(ctx, req)
		if err != nil {
			t.Errorf("Reconcile() error = %v", err)
		}
		if result.Requeue {
			t.Errorf("Expected no requeue, got requeue = %v", result.Requeue)
		}

		// Verify hash annotation was added (finalizer is no longer added by default)
		updatedSandbox := &agentsv1alpha1.Sandbox{}
		if err := fakeClient.Get(ctx, req.NamespacedName, updatedSandbox); err != nil {
			t.Fatalf("Failed to get sandbox: %v", err)
		}
		if updatedSandbox.Annotations[agentsv1alpha1.SandboxHashImmutablePart] == "" {
			t.Errorf("Expected hash annotation %s to be added", agentsv1alpha1.SandboxHashImmutablePart)
		}
	})

	// Step 2: Update Sandbox to clear Spec.Template (set to nil)
	t.Run("step2_clear_spec_template", func(t *testing.T) {
		sandbox := &agentsv1alpha1.Sandbox{}
		if err := fakeClient.Get(ctx, req.NamespacedName, sandbox); err != nil {
			t.Fatalf("Failed to get sandbox: %v", err)
		}

		sandbox.Spec.Template = nil
		sandbox.Finalizers = []string{core.SandboxFinalizer}
		if err := fakeClient.Update(ctx, sandbox); err != nil {
			t.Fatalf("Failed to update sandbox: %v", err)
		}

		// Verify Template is nil
		updatedSandbox := &agentsv1alpha1.Sandbox{}
		if err := fakeClient.Get(ctx, req.NamespacedName, updatedSandbox); err != nil {
			t.Fatalf("Failed to get sandbox: %v", err)
		}
		if updatedSandbox.Spec.Template != nil {
			t.Errorf("Expected Template to be nil, got non-nil")
		}
	})

	// Step 3: Delete Sandbox, verify it is successfully deleted
	t.Run("step3_delete_sandbox", func(t *testing.T) {
		sandbox := &agentsv1alpha1.Sandbox{}
		if err := fakeClient.Get(ctx, req.NamespacedName, sandbox); err != nil {
			t.Fatalf("Failed to get sandbox: %v", err)
		}

		// Check if a pod was created during step1 reconcile
		pod := &corev1.Pod{}
		err := fakeClient.Get(ctx, req.NamespacedName, pod)
		if err == nil {
			// Pod exists, need to delete it first (simulating real cluster behavior)
			// When sandbox is deleted with nil template, pod should be deleted first
			if err := fakeClient.Delete(ctx, pod); err != nil {
				t.Fatalf("Failed to delete pod: %v", err)
			}
		}

		// Delete the sandbox using fake client Delete
		if err := fakeClient.Delete(ctx, sandbox); err != nil {
			t.Fatalf("Failed to delete sandbox: %v", err)
		}

		// Cleanup without a template or a pending transfer must not wait for a stale cache.
		newer := sandbox.DeepCopy()
		newer.ResourceVersion = "999999"
		core.ResourceVersionExpectations.Expect(newer)
		t.Cleanup(func() {
			core.ResourceVersionExpectations.Delete(newer)
			core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(newer))
		})
		result, err := reconciler.Reconcile(ctx, req)
		require.Zero(t, result.RequeueAfter)
		if err != nil {
			t.Errorf("Reconcile() error = %v", err)
		}
		if result.Requeue {
			t.Errorf("Expected no requeue, got requeue = %v", result.Requeue)
		}

		// Verify sandbox is deleted (finalizer removed triggers garbage collection)
		updatedSandbox := &agentsv1alpha1.Sandbox{}
		err = fakeClient.Get(ctx, req.NamespacedName, updatedSandbox)
		if err == nil {
			// Sandbox still exists, check if finalizer was removed
			if updatedSandbox.DeletionTimestamp.IsZero() {
				t.Errorf("Expected DeletionTimestamp to be set")
			}
			assert.NotContains(t, updatedSandbox.Finalizers, core.SandboxFinalizer)
		} else {
			// If sandbox is not found, it means finalizer was removed and sandbox was garbage collected - this is expected behavior
			if !apierrors.IsNotFound(err) {
				t.Fatalf("Failed to get sandbox: %v", err)
			}
		}
	})
}

func TestSandboxReconciler_Reconcile_RateLimitFeatureGate(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	now := metav1.Now()

	rateLimitedSandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "normal-sandbox",
			Namespace:         "default",
			Finalizers:        []string{core.SandboxFinalizer},
			CreationTimestamp: now,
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
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxPending,
		},
	}
	exceedPriorityThreshold := func(rl *core.RateLimiter) {
		// exceed threshold by adding real high-priority sandboxes to track
		for i := 0; i <= core.PrioritySandboxThreshold(); i++ {
			hpBox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              fmt.Sprintf("hp-%d", i),
					Namespace:         "ns",
					CreationTimestamp: metav1.Now(),
					Annotations: map[string]string{
						agentsv1alpha1.SandboxAnnotationPriority: "1",
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPending,
				},
			}
			rl.UpdateRateLimiter(hpBox)
		}
	}

	tests := []struct {
		name    string
		sandbox *agentsv1alpha1.Sandbox
		pod     *corev1.Pod
		setupRL func(rl *core.RateLimiter)
		// deletedSandboxes are reconciled before sandbox; they are absent from the client.
		deletedSandboxes      []types.NamespacedName
		remainingPod          *corev1.Pod
		deletedSandboxReadErr error
		wantPodCreated        bool
		expectRequeueAfter    bool
		timerAfter            time.Duration
		pauseTimer            bool
		wantRequeueAfter      time.Duration
		wantErr               bool
	}{
		{
			name:               "normal pending sandbox with count exceeding threshold - should requeue",
			sandbox:            rateLimitedSandbox.DeepCopy(),
			setupRL:            exceedPriorityThreshold,
			wantRequeueAfter:   3 * time.Second,
			expectRequeueAfter: true,
			wantErr:            false,
		},
		{
			name:               "shutdown before startup retry",
			sandbox:            rateLimitedSandbox.DeepCopy(),
			setupRL:            exceedPriorityThreshold,
			expectRequeueAfter: true,
			timerAfter:         2 * time.Second,
			wantRequeueAfter:   2 * time.Second,
		},
		{
			name:               "shutdown after startup retry",
			sandbox:            rateLimitedSandbox.DeepCopy(),
			setupRL:            exceedPriorityThreshold,
			expectRequeueAfter: true,
			timerAfter:         600 * time.Second,
			wantRequeueAfter:   3 * time.Second,
		},
		{
			name:               "pause before startup retry",
			sandbox:            rateLimitedSandbox.DeepCopy(),
			setupRL:            exceedPriorityThreshold,
			expectRequeueAfter: true,
			timerAfter:         2 * time.Second,
			pauseTimer:         true,
			wantRequeueAfter:   2 * time.Second,
		},
		{
			name:               "pause after startup retry",
			sandbox:            rateLimitedSandbox.DeepCopy(),
			setupRL:            exceedPriorityThreshold,
			expectRequeueAfter: true,
			timerAfter:         600 * time.Second,
			pauseTimer:         true,
			wantRequeueAfter:   3 * time.Second,
		},
		{
			name: "normal pending sandbox proceeds once tracked high-priority sandboxes are deleted",
			sandbox: func() *agentsv1alpha1.Sandbox {
				box := rateLimitedSandbox.DeepCopy()
				box.Name = "normal-sandbox-after-delete"
				return box
			}(),
			setupRL: exceedPriorityThreshold,
			deletedSandboxes: func() []types.NamespacedName {
				var names []types.NamespacedName
				for i := 0; i <= core.PrioritySandboxThreshold(); i++ {
					names = append(names, types.NamespacedName{Namespace: "ns", Name: fmt.Sprintf("hp-%d", i)})
				}
				return names
			}(),
			expectRequeueAfter: false,
			wantPodCreated:     true,
			wantErr:            false,
		},
		{
			name:             "deleted high-priority sandbox is forgotten while its Pod remains",
			sandbox:          rateLimitedSandbox.DeepCopy(),
			setupRL:          exceedPriorityThreshold,
			deletedSandboxes: []types.NamespacedName{{Namespace: "ns", Name: "hp-0"}},
			remainingPod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "hp-0"},
			},
			wantPodCreated: true,
		},
		{
			name:                  "Sandbox read error retains high-priority tracking",
			sandbox:               rateLimitedSandbox.DeepCopy(),
			setupRL:               exceedPriorityThreshold,
			deletedSandboxes:      []types.NamespacedName{{Namespace: "ns", Name: "hp-0"}},
			deletedSandboxReadErr: apierrors.NewServiceUnavailable("Sandbox read temporarily unavailable"),
			expectRequeueAfter:    true,
			wantRequeueAfter:      3 * time.Second,
		},
		{
			// The high-priority hp-0 was deleted and a normal sandbox reused its
			// name before the NotFound reconcile could forget it.
			name: "normal pending sandbox reusing a tracked high-priority name proceeds",
			sandbox: func() *agentsv1alpha1.Sandbox {
				box := rateLimitedSandbox.DeepCopy()
				box.Namespace = "ns"
				box.Name = "hp-0"
				return box
			}(),
			setupRL:            exceedPriorityThreshold,
			expectRequeueAfter: false,
			wantPodCreated:     true,
		},
		{
			name: "normal pending sandbox with count below threshold - should proceed",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "normal-sandbox-low",
					Namespace:  "default",
					Finalizers: []string{core.SandboxFinalizer},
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPending,
				},
			},
			pod:                nil,
			expectRequeueAfter: false,
			wantErr:            false,
		},
		{
			name: "high priority pending sandbox - should add to track and defer triggers requeue",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "high-priority-sandbox",
					Namespace:         "default",
					Finalizers:        []string{core.SandboxFinalizer},
					CreationTimestamp: now,
					Annotations: map[string]string{
						agentsv1alpha1.SandboxAnnotationPriority: "1",
					},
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxPending,
				},
			},
			pod:                nil,
			expectRequeueAfter: true,
			wantErr:            false,
		},
		{
			name: "high priority sandbox already ready - should remove from track, defer no requeue",
			sandbox: &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:              "high-priority-ready",
					Namespace:         "default",
					Finalizers:        []string{core.SandboxFinalizer},
					CreationTimestamp: now,
					Annotations: map[string]string{
						agentsv1alpha1.SandboxAnnotationPriority: "1",
					},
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
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRunning,
					Conditions: []metav1.Condition{
						{
							Type:   string(agentsv1alpha1.SandboxConditionReady),
							Status: metav1.ConditionTrue,
						},
					},
				},
			},
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "high-priority-ready",
					Namespace: "default",
					Labels: map[string]string{
						agentsv1alpha1.PodLabelTemplateHash: "d568cdw42",
					},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "test", Image: "nginx"}}},
				// A ready scenario must provide a real Pod Ready, not rely only on the
				// old Sandbox Condition.
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			},
			// Note: high-priority sandbox will be added to track during Reconcile,
			// and removed automatically when it becomes Ready
			expectRequeueAfter: false,
			wantErr:            false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_ = utilfeature.DefaultMutableFeatureGate.Set("SandboxCreatePodRateLimitGate=true")
			defer func() {
				_ = utilfeature.DefaultMutableFeatureGate.Set("SandboxCreatePodRateLimitGate=false")
			}()

			var deadline *metav1.Time
			if tt.timerAfter > 0 {
				// Kubernetes timestamps have second precision. Use the same deadline
				// in the stored object and the requeue bounds below.
				deadline = ptr.To(metav1.NewTime(time.Now().Truncate(time.Second).Add(tt.timerAfter)))
				if tt.pauseTimer {
					tt.sandbox.Spec.PauseTime = deadline
				} else {
					tt.sandbox.Spec.ShutdownTime = deadline
				}
			}

			core.ResourceVersionExpectations.Delete(tt.sandbox)
			core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(tt.sandbox))

			objects := []client.Object{tt.sandbox}
			if tt.pod != nil {
				objects = append(objects, tt.pod)
			}
			if tt.remainingPod != nil {
				objects = append(objects, tt.remainingPod)
			}

			fakeRecorder := record.NewFakeRecorder(100)
			builder := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
				WithObjects(objects...)
			if tt.deletedSandboxReadErr != nil {
				builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*agentsv1alpha1.Sandbox); ok {
							for _, name := range tt.deletedSandboxes {
								if key == name {
									return tt.deletedSandboxReadErr
								}
							}
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})
			}
			fakeClient := builder.Build()
			rl := core.NewRateLimiter()
			if tt.setupRL != nil {
				tt.setupRL(rl)
			}
			reconciler := &SandboxReconciler{
				Client: fakeClient,
				Scheme: scheme,
				controls: core.NewSandboxControl(core.SandboxControlArgs{
					Client:      fakeClient,
					Recorder:    fakeRecorder,
					RateLimiter: rl,
					PodControl:  core.NewPodControl(fakeClient, fakeRecorder, core.GeneratePodFromSandbox),
				}),
				checkpointControl: core.NewCheckpointControl(fakeClient, fakeRecorder),
				rateLimiter:       rl,
				metricsCleanup:    &fakeEnqueuer{},
			}

			for _, name := range tt.deletedSandboxes {
				_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: name})
				require.ErrorIs(t, err, tt.deletedSandboxReadErr)
			}
			if tt.remainingPod != nil {
				require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKeyFromObject(tt.remainingPod), &corev1.Pod{}),
					"forgetting a missing Sandbox must not require its Pod to be deleted")
			}

			req := ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      tt.sandbox.Name,
					Namespace: tt.sandbox.Namespace,
				},
			}

			before := time.Now()
			result, err := reconciler.Reconcile(context.Background(), req)
			after := time.Now()

			if (err != nil) != tt.wantErr {
				t.Errorf("Reconcile() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.expectRequeueAfter && result.RequeueAfter == 0 {
				t.Errorf("expected RequeueAfter > 0, got 0")
			}
			if !tt.expectRequeueAfter && result.RequeueAfter > 0 {
				t.Errorf("expected RequeueAfter == 0, got %v", result.RequeueAfter)
			}
			if tt.wantRequeueAfter > 0 {
				if tt.timerAfter == tt.wantRequeueAfter {
					require.True(t, deadline.After(after), "deadline expired during test")
					assert.GreaterOrEqual(t, result.RequeueAfter, deadline.Sub(after))
					assert.LessOrEqual(t, result.RequeueAfter, deadline.Sub(before))
				} else {
					assert.Equal(t, tt.wantRequeueAfter, result.RequeueAfter)
				}
				// The retry must come from rate limiting, before Pod creation.
				assert.True(t, apierrors.IsNotFound(fakeClient.Get(context.Background(), req.NamespacedName, &corev1.Pod{})))
			}
			if tt.wantPodCreated {
				pod := &corev1.Pod{}
				require.NoError(t, fakeClient.Get(context.Background(), req.NamespacedName, pod),
					"normal sandbox Pod must be created after stale high-priority entries are forgotten")
				require.True(t, metav1.IsControlledBy(pod, tt.sandbox))
			}
		})
	}
}

// TestReconcile_SandboxNotFoundCleanup tests the path where sandbox does not exist (L109-117).
func TestReconcile_SandboxNotFoundCleanup(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	fakeRecorder := record.NewFakeRecorder(100)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).Build()
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      fakeClient,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(fakeClient, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(fakeClient, fakeRecorder),
		rateLimiter:       rl,
		metricsCleanup:    &fakeEnqueuer{},
	}

	// Set up expectations for a sandbox that will not be found
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gone-sandbox",
			Namespace: "default",
		},
	}
	core.ScaleExpectation.ExpectScale(utils.GetControllerKey(box), expectations.Create, "some-pod")

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      "gone-sandbox",
			Namespace: "default",
		},
	}

	// Sandbox does not exist in the fake client
	result, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Errorf("Reconcile() unexpected error: %v", err)
	}
	if result.Requeue || result.RequeueAfter > 0 {
		t.Errorf("Expected no requeue, got requeue=%v, requeueAfter=%v", result.Requeue, result.RequeueAfter)
	}

	// Verify expectations were cleaned up
	isSatisfied, _, _ := core.ScaleExpectation.SatisfiedExpectations(utils.GetControllerKey(box))
	if !isSatisfied {
		t.Errorf("Expected ScaleExpectation to be cleaned up after sandbox not found")
	}
}

func TestReconcile_StatusBoundPodOwnershipMismatch(t *testing.T) {
	const (
		namespace = "default"
		boxName   = "test-sandbox"
		podName   = "bound-pod"
	)
	ownerRefs := []struct {
		name   string
		owners []metav1.OwnerReference
	}{
		{
			name: "foreign sandbox owner",
			owners: []metav1.OwnerReference{{
				APIVersion: agentsv1alpha1.SchemeGroupVersion.String(),
				Kind:       agentsv1alpha1.SandboxControllerKind.Kind,
				Name:       "other-sandbox",
				UID:        types.UID("other-sandbox-uid"),
				Controller: ptr.To(true),
			}},
		},
		{
			name: "previous sandbox generation",
			owners: []metav1.OwnerReference{{
				APIVersion: agentsv1alpha1.SchemeGroupVersion.String(),
				Kind:       agentsv1alpha1.SandboxControllerKind.Kind,
				Name:       boxName,
				UID:        types.UID("old-sandbox-uid"),
				Controller: ptr.To(true),
			}},
		},
		{
			name: "no controller owner",
		},
	}

	for _, tt := range ownerRefs {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

			ctx := context.Background()
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       boxName,
					Namespace:  namespace,
					UID:        types.UID("sandbox-uid"),
					Finalizers: []string{core.SandboxFinalizer},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase:   agentsv1alpha1.SandboxRunning,
					PodInfo: agentsv1alpha1.PodInfo{Name: podName},
				},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            podName,
					Namespace:       namespace,
					UID:             types.UID("pod-uid"),
					OwnerReferences: tt.owners,
				},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			recorder := record.NewFakeRecorder(10)
			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}, &corev1.Pod{}).
				WithObjects(box, pod).
				Build()
			require.NoError(t, fakeClient.Delete(ctx, box))

			rl := core.NewRateLimiter()
			reconciler := &SandboxReconciler{
				Client: fakeClient,
				Scheme: scheme,
				controls: core.NewSandboxControl(core.SandboxControlArgs{
					Client:      fakeClient,
					Recorder:    recorder,
					RateLimiter: rl,
					PodControl:  core.NewPodControl(fakeClient, recorder, core.GeneratePodFromSandbox),
				}),
				checkpointControl: core.NewCheckpointControl(fakeClient, recorder),
				recorder:          recorder,
				rateLimiter:       rl,
				metricsCleanup:    &fakeEnqueuer{},
			}

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{Namespace: namespace, Name: boxName},
			})
			require.NoError(t, err)
			assert.Zero(t, result)

			survivingPod := &corev1.Pod{}
			require.NoError(t, fakeClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: podName}, survivingPod))
			assert.Equal(t, pod.UID, survivingPod.UID)
			assert.Nil(t, survivingPod.DeletionTimestamp)

			updatedBox := &agentsv1alpha1.Sandbox{}
			err = fakeClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: boxName}, updatedBox)
			assert.True(t, apierrors.IsNotFound(err), "Sandbox deletion should finish: %v", err)
		})
	}
}

// TestReconcile_ScaleExpectationUnsatisfied tests the path where ScaleExpectation is not satisfied (L136-142).
func TestReconcile_ScaleExpectationUnsatisfied(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scale-exp-sandbox",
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

	fakeRecorder := record.NewFakeRecorder(100)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(sandbox).Build()
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      fakeClient,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(fakeClient, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(fakeClient, fakeRecorder),
		rateLimiter:       rl,
	}

	// Set up unsatisfied ScaleExpectation (expect a pod that won't be observed)
	core.ScaleExpectation.ExpectScale(utils.GetControllerKey(sandbox), expectations.Create, "expected-pod-never-seen")

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      sandbox.Name,
			Namespace: sandbox.Namespace,
		},
	}

	result, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Errorf("Reconcile() unexpected error: %v", err)
	}
	// Should requeue with a duration because expectation is not satisfied
	if result.RequeueAfter <= 0 {
		t.Errorf("Expected RequeueAfter > 0 for unsatisfied ScaleExpectation, got %v", result.RequeueAfter)
	}

	// Clean up
	core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(sandbox))
}

func TestReconcile_ResourceVersionExpectations(t *testing.T) {
	tests := []struct {
		name          string
		target        string
		podVersion    string
		boundPodName  string
		phase         agentsv1alpha1.SandboxPhase
		metadataOnly  bool
		recreated     bool
		timeout       bool
		expectBlocked bool
	}{
		{name: "Sandbox cache stale", target: "sandbox", expectBlocked: true},
		{name: "Claim Pod cache stale", target: "pod", podVersion: "10", phase: agentsv1alpha1.SandboxRunning, expectBlocked: true},
		{name: "SUO Pod cache stale", target: "pod", podVersion: "10", phase: agentsv1alpha1.SandboxUpgrading, expectBlocked: true},
		{name: "SUO adopted Pod cache stale", target: "pod", podVersion: "10", boundPodName: "adopted-pod", phase: agentsv1alpha1.SandboxUpgrading, expectBlocked: true},
		{name: "metadata-only still respects pending Pod version", target: "pod", podVersion: "10", metadataOnly: true, expectBlocked: true},
		{name: "Pod cache reaches written version", target: "pod", podVersion: "20"},
		{name: "Pod cache exceeds written version", target: "pod", podVersion: "21"},
		{name: "absent Pod does not block", target: "pod"},
		{name: "new Pod UID does not inherit old expectation", target: "pod", podVersion: "10", recreated: true},
		{name: "Pod without expectation does not block", podVersion: "10"},
		{name: "Pod timeout stops current reconcile", target: "pod", podVersion: "10", timeout: true, expectBlocked: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "rv-exp-sandbox", Namespace: "default", UID: "rv-exp-box-uid", ResourceVersion: "10"},
				Spec: agentsv1alpha1.SandboxSpec{EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
					Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
						Name: "main", Image: "nginx:2", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")}},
					}}}},
				}},
				Status: agentsv1alpha1.SandboxStatus{Phase: tt.phase},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: "rv-exp-pod-uid", ResourceVersion: tt.podVersion,
					Labels: map[string]string{agentsv1alpha1.PodLabelTemplateHash: "old"}},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "nginx:1",
					Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}}}}},
			}
			if tt.boundPodName != "" {
				pod.Name = tt.boundPodName
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, agentsv1alpha1.SandboxControllerKind)}
				box.Status.PodInfo = agentsv1alpha1.PodInfo{Name: pod.Name, PodUID: pod.UID}
			}
			if tt.metadataOnly {
				box.Spec.Template.Spec = *pod.Spec.DeepCopy()
			}
			var expected metav1.Object = pod.DeepCopy()
			if tt.target == "sandbox" {
				expected = box.DeepCopy()
			}
			expected.SetResourceVersion("20")
			core.ResourceVersionExpectations.Delete(box)
			core.ResourceVersionExpectations.Delete(pod)
			core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
			if tt.target != "" {
				core.ResourceVersionExpectations.Expect(expected)
			}
			t.Cleanup(func() {
				core.ResourceVersionExpectations.Delete(expected)
				core.ResourceVersionExpectations.Delete(pod)
				core.ResourceVersionExpectations.Delete(box)
				core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
			})
			if tt.recreated {
				pod.UID = "rv-exp-recreated-pod-uid"
			}
			if tt.timeout {
				originalTimeout := expectations.ExpectationTimeout
				expectations.ExpectationTimeout = 0
				t.Cleanup(func() { expectations.ExpectationTimeout = originalTimeout })
			}
			writes := 0
			writeReached := fmt.Errorf("reached business write after cache barrier")
			builder := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(box).
				WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
						writes++
						return writeReached
					},
				})
			if tt.podVersion != "" {
				builder.WithObjects(pod)
			}
			cli := builder.Build()
			reconciler := &SandboxReconciler{Client: cli, Scheme: scheme, rateLimiter: core.NewRateLimiter()}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
			result, err := reconciler.Reconcile(t.Context(), req)
			if !tt.expectBlocked {
				require.ErrorIs(t, err, writeReached)
				require.Equal(t, 1, writes)
				return
			}
			require.NoError(t, err)
			require.Zero(t, writes, "do not write the Pod or Sandbox status while the cache is stale")
			require.Positive(t, result.RequeueAfter)
			if tt.timeout {
				require.Equal(t, staleCacheRequeueInterval, result.RequeueAfter)
				isSatisfied, _ := core.ResourceVersionExpectations.IsSatisfied(pod)
				require.True(t, isSatisfied)
				return
			}
			// Re-entering with the same stale cache must wait without delivering the same target again.
			result, err = reconciler.Reconcile(t.Context(), req)
			require.NoError(t, err)
			require.Positive(t, result.RequeueAfter)
			require.Zero(t, writes)
		})
	}
}

// TestReconcile_ScaleExpectationTimeout tests the path where ScaleExpectation is unsatisfied overtime (L146-147).
func TestReconcile_ScaleExpectationTimeout(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "scale-timeout-sandbox",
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

	fakeRecorder := record.NewFakeRecorder(100)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(sandbox).Build()
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      fakeClient,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(fakeClient, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(fakeClient, fakeRecorder),
		rateLimiter:       rl,
	}

	// Set up unsatisfied ScaleExpectation
	core.ScaleExpectation.ExpectScale(utils.GetControllerKey(sandbox), expectations.Create, "never-observed-pod")

	// Temporarily set ExpectationTimeout to 0 so any unsatisfied expectation appears timed out
	origTimeout := expectations.ExpectationTimeout
	expectations.ExpectationTimeout = 0
	defer func() {
		expectations.ExpectationTimeout = origTimeout
		core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(sandbox))
	}()

	// First call sets firstUnsatisfiedTimestamp to now, but since timeout=0, it immediately times out
	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      sandbox.Name,
			Namespace: sandbox.Namespace,
		},
	}

	_, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Errorf("Reconcile() unexpected error: %v", err)
	}
}

// TestReconcile_ResourceVersionExpectationTimeout tests the path where ResourceVersionExpectation
// is unsatisfied overtime (L156-157).
func TestReconcile_ResourceVersionExpectationTimeout(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandboxUID := types.UID("rv-timeout-uid-12345")
	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rv-timeout-sandbox",
			Namespace: "default",
			UID:       sandboxUID,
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

	fakeRecorder := record.NewFakeRecorder(100)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(sandbox).Build()
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      fakeClient,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(fakeClient, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(fakeClient, fakeRecorder),
		rateLimiter:       rl,
	}

	// Create expectation with very high resource version
	fakeObj := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "rv-timeout-sandbox",
			Namespace:       "default",
			UID:             sandboxUID,
			ResourceVersion: "999999",
		},
	}
	core.ResourceVersionExpectations.Expect(fakeObj)

	// Temporarily set ExpectationTimeout to 0 so the expectation immediately times out
	origTimeout := expectations.ExpectationTimeout
	expectations.ExpectationTimeout = 0
	defer func() {
		expectations.ExpectationTimeout = origTimeout
		core.ResourceVersionExpectations.Delete(fakeObj)
	}()

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      sandbox.Name,
			Namespace: sandbox.Namespace,
		},
	}

	_, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Errorf("Reconcile() unexpected error: %v", err)
	}
}

// TestReconcile_GetPodNonNotFoundError tests the error path where Get pod returns a non-NotFound error (L105-107).
func TestReconcile_GetPodNonNotFoundError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "get-pod-err-sandbox",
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

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
		WithObjects(sandbox).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				// Fail Get for Pod with a non-NotFound error
				if _, ok := obj.(*corev1.Pod); ok {
					return fmt.Errorf("simulated internal server error")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	fakeRecorder := record.NewFakeRecorder(100)
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      fakeClient,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(fakeClient, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(fakeClient, fakeRecorder),
		rateLimiter:       rl,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      sandbox.Name,
			Namespace: sandbox.Namespace,
		},
	}

	_, err := reconciler.Reconcile(context.Background(), req)
	if err == nil {
		t.Fatal("Expected error from Reconcile when Get pod fails, got nil")
	}
}

// TestReconcile_UpgradingPhase tests the Upgrading phase switch case (L233-234).
func TestReconcile_UpgradingPhase(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "upgrading-sandbox",
			Namespace:  "default",
			Finalizers: []string{core.SandboxFinalizer},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{
				Type: agentsv1alpha1.SandboxUpgradePolicyRecreate,
			},
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test", Image: "nginx:v2"}},
					},
				},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
		},
	}

	// Pod with mismatched hash to trigger upgrade
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "upgrading-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.PodLabelTemplateHash: "old-hash",
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}

	fakeRecorder := record.NewFakeRecorder(100)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(sandbox, pod).Build()
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      fakeClient,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(fakeClient, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(fakeClient, fakeRecorder),
		rateLimiter:       rl,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      sandbox.Name,
			Namespace: sandbox.Namespace,
		},
	}

	_, err := reconciler.Reconcile(context.Background(), req)
	if err != nil {
		t.Errorf("Reconcile() unexpected error: %v", err)
	}

	// Verify the sandbox transitioned to Upgrading
	updatedSandbox := &agentsv1alpha1.Sandbox{}
	err = fakeClient.Get(context.Background(), req.NamespacedName, updatedSandbox)
	if err != nil {
		t.Fatalf("Failed to get updated sandbox: %v", err)
	}
	if updatedSandbox.Status.Phase != agentsv1alpha1.SandboxUpgrading {
		t.Errorf("Expected phase Upgrading, got %v", updatedSandbox.Status.Phase)
	}
}

func TestReconcile_InstallerUpdateDeadline(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	tests := []struct {
		name           string
		age            time.Duration
		timeoutSeconds *int32
		installerState *corev1.ContainerState
		targetWaiting  bool
		injectionError error
		statusError    error
		pauseAfter     time.Duration
		firstEntry     bool
		wantReason     string
		wantDelay      time.Duration
		wantPatches    int
	}{
		{
			name:           "quiet running installer gets the default deadline wakeup",
			age:            time.Minute,
			installerState: &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			wantReason:     agentsv1alpha1.SandboxUpgradingReasonInstalling,
			wantDelay:      9 * time.Minute,
		},
		{
			name:        "successful injection schedules its deadline",
			wantReason:  agentsv1alpha1.SandboxUpgradingReasonInstalling,
			wantDelay:   10 * time.Minute,
			wantPatches: 1,
		},
		{
			name:          "target readiness wait gets a fixed deadline",
			age:           time.Minute,
			targetWaiting: true,
			wantReason:    agentsv1alpha1.SandboxUpgradingReasonInstalling,
			wantDelay:     9 * time.Minute,
		},
		{
			name:           "operator timeout controls the wakeup",
			age:            time.Second,
			timeoutSeconds: ptr.To[int32](30),
			installerState: &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			wantReason:     agentsv1alpha1.SandboxUpgradingReasonInstalling,
			wantDelay:      29 * time.Second,
		},
		{
			name:           "conflicting injection returns an explicit retry",
			age:            time.Minute,
			injectionError: apierrors.NewConflict(corev1.Resource("pods"), "sandbox", fmt.Errorf("object was modified")),
			wantReason:     agentsv1alpha1.SandboxUpgradingReasonInstalling,
			wantDelay:      time.Second,
			wantPatches:    1,
		},
		{
			name:           "temporary API failure returns an explicit retry",
			age:            time.Minute,
			injectionError: apierrors.NewInternalError(fmt.Errorf("temporary API failure")),
			wantReason:     agentsv1alpha1.SandboxUpgradingReasonInstalling,
			wantDelay:      time.Second,
			wantPatches:    1,
		},
		{
			name:           "forbidden injection fails without another retry",
			injectionError: apierrors.NewForbidden(corev1.Resource("pods/ephemeralcontainers"), "sandbox", fmt.Errorf("permission denied")),
			wantReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
			wantPatches:    1,
		},
		{
			name:          "expired target wait fails without injection or requeue",
			age:           11 * time.Minute,
			targetWaiting: true,
			wantReason:    agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
		},
		{
			name:           "expired injection attempts are not retried",
			age:            11 * time.Minute,
			injectionError: apierrors.NewConflict(corev1.Resource("pods"), "sandbox", fmt.Errorf("object was modified")),
			wantReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
		},
		{
			name:           "quiet installer times out without further pod events",
			age:            11 * time.Minute,
			installerState: &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			wantReason:     agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
		},
		{
			name:           "completed installer advances without a deadline requeue",
			age:            time.Minute,
			installerState: &corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			wantReason:     agentsv1alpha1.SandboxUpgradingReasonPostUpgrade,
		},
		{
			name:           "earlier lifecycle timer is preserved",
			age:            time.Minute,
			installerState: &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			pauseAfter:     30 * time.Second,
			wantReason:     agentsv1alpha1.SandboxUpgradingReasonInstalling,
			wantDelay:      30 * time.Second,
		},
		{
			name:       "PreUpgrade transition schedules the newly started deadline",
			firstEntry: true,
			wantReason: agentsv1alpha1.SandboxUpgradingReasonInstalling,
			wantDelay:  10 * time.Minute,
		},
		{
			name:           "status persistence errors are not swallowed",
			injectionError: apierrors.NewConflict(corev1.Resource("pods"), "sandbox", fmt.Errorf("object was modified")),
			statusError:    apierrors.NewInternalError(fmt.Errorf("status write failed")),
			wantDelay:      time.Second,
			wantPatches:    1,
		},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := time.Now().Truncate(time.Second)
			startedAt := metav1.NewTime(start.Add(-tt.age))
			sandbox := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("installer-deadline-%d", i), Namespace: "default"},
				Spec: agentsv1alpha1.SandboxSpec{
					UpgradePolicy: &agentsv1alpha1.SandboxUpgradePolicy{
						Type:         agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate,
						PatchVersion: "ops-uid-1",
						Installer:    &agentsv1alpha1.InstallerSpec{Image: "installer:v1", TimeoutSeconds: tt.timeoutSeconds},
					},
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "sandbox", Image: "test:v1"}}}},
					},
				},
				Status: agentsv1alpha1.SandboxStatus{
					Phase:                 agentsv1alpha1.SandboxUpgrading,
					UpgradingPatchVersion: "ops-uid-1",
				},
			}
			if !tt.firstEntry {
				sandbox.Status.Conditions = []metav1.Condition{{
					Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
					Status:             metav1.ConditionFalse,
					Reason:             agentsv1alpha1.SandboxUpgradingReasonInstalling,
					LastTransitionTime: startedAt,
				}}
			}
			if tt.pauseAfter > 0 {
				sandbox.Spec.PauseTime = &metav1.Time{Time: start.Add(tt.pauseAfter)}
			}
			sandbox.UID = types.UID(sandbox.Name)
			hash, _ := revision.HashPodTemplate(sandbox.Spec.Template)
			sandbox.Status.UpdateRevision = hash
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:            sandbox.Name + "-pod",
					Namespace:       sandbox.Namespace,
					UID:             types.UID(sandbox.Name + "-pod"),
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sandbox, agentsv1alpha1.SandboxControllerKind)},
					Labels:          map[string]string{agentsv1alpha1.PodLabelTemplateHash: hash},
				},
				Spec: sandbox.Spec.Template.Spec,
				Status: corev1.PodStatus{
					Phase:      corev1.PodRunning,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
					ContainerStatuses: []corev1.ContainerStatus{{
						Name: "sandbox", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				},
			}
			sandbox.Status.PodInfo.Name = pod.Name
			sandbox.Status.PodInfo.PodUID = pod.UID
			if tt.targetWaiting {
				pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
			}
			if tt.installerState != nil {
				sum := sha256.Sum256([]byte("ops-uid-1"))
				name := fmt.Sprintf("installer-%x", sum[:4])
				pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{
					Name: name,
					Env:  []corev1.EnvVar{{Name: "SANDBOX_INSTALLER_PATCH_VERSION", Value: "ops-uid-1"}},
				}}}
				state := tt.installerState.DeepCopy()
				if state.Terminated != nil {
					state.Terminated.FinishedAt = metav1.NewTime(start)
				}
				pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{Name: name, State: *state}}
			}
			patchCalls := 0
			cli := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(sandbox, pod).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						if sub == "ephemeralcontainers" {
							patchCalls++
							return tt.injectionError
						}
						if sub == "status" && tt.statusError != nil {
							return tt.statusError
						}
						return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
					},
				}).Build()
			recorder := record.NewFakeRecorder(100)
			rateLimiter := core.NewRateLimiter()
			reconciler := &SandboxReconciler{
				Client: cli, Scheme: scheme, recorder: recorder, rateLimiter: rateLimiter,
				checkpointControl: core.NewCheckpointControl(cli, recorder),
				controls: core.NewSandboxControl(core.SandboxControlArgs{
					Client: cli, Recorder: recorder, RateLimiter: rateLimiter,
					PodControl: core.NewPodControl(cli, recorder, core.GeneratePodFromSandbox),
				}),
			}
			t.Cleanup(func() { core.ResourceVersionExpectations.Delete(sandbox) })
			result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(sandbox)})
			assert.Equal(t, tt.wantPatches, patchCalls)
			if tt.statusError != nil {
				require.ErrorIs(t, err, tt.statusError)
				assert.Equal(t, tt.wantDelay, result.RequeueAfter)
				return
			}
			require.NoError(t, err)
			if tt.wantDelay == 0 || tt.wantDelay == time.Second {
				assert.Equal(t, tt.wantDelay, result.RequeueAfter)
			} else {
				assert.LessOrEqual(t, result.RequeueAfter, tt.wantDelay)
				assert.Greater(t, result.RequeueAfter, tt.wantDelay-5*time.Second)
			}
			updated := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(sandbox), updated))
			cond := sandboxobservation.Condition(&updated.Status, string(agentsv1alpha1.SandboxConditionUpgrading))
			require.NotNil(t, cond)
			assert.Equal(t, tt.wantReason, cond.Reason)
			if tt.firstEntry {
				assert.False(t, cond.LastTransitionTime.Time.Before(start))
			} else {
				assert.True(t, startedAt.Equal(&cond.LastTransitionTime))
			}
			if tt.wantReason == agentsv1alpha1.SandboxUpgradingReasonInstallingFailed {
				assert.Contains(t, cond.Message, "installer")
			}
			if tt.wantReason == agentsv1alpha1.SandboxUpgradingReasonPostUpgrade {
				assert.Equal(t, "ops-uid-1", updated.Status.InstalledPatchVersion)
			}
			readyCond := sandboxobservation.Condition(&updated.Status, string(agentsv1alpha1.SandboxConditionReady))
			require.NotNil(t, readyCond)
			assert.Equal(t, metav1.ConditionFalse, readyCond.Status)
		})
	}
}

// TestReconcile_ErrorPath_UpdatesSandboxStatus tests that when EnsureSandboxUpdated returns an error,
// the error path persists sandbox status via updateSandboxStatus before returning the error.
func TestReconcile_ErrorPath_UpdatesSandboxStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "error-path-sandbox",
			Namespace:   "default",
			Finalizers:  []string{core.SandboxFinalizer},
			Annotations: map[string]string{
				// Will be filled with the computed hashImmutablePart below
			},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "c", Image: "nginx:v2"}},
					},
				},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
		},
	}

	// Pre-compute hashImmutablePart and set it in the sandbox annotation so inplace update is permitted
	_, hashImmutablePart := revision.HashPodTemplate(sandbox.Spec.Template)
	sandbox.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = hashImmutablePart

	// Pod with old hash label (different from computed) and old image to trigger inplace update patch
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "error-path-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.PodLabelTemplateHash: "old-hash",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c", Image: "nginx:v1"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}

	patchCallCount := 0
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
		WithObjects(sandbox, pod).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				// Allow Sandbox status patches, but fail Pod patches (inplace update)
				if _, ok := obj.(*corev1.Pod); ok {
					patchCallCount++
					return fmt.Errorf("simulated pod patch failure")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()

	fakeRecorder := record.NewFakeRecorder(100)
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      fakeClient,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(fakeClient, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(fakeClient, fakeRecorder),
		rateLimiter:       rl,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      sandbox.Name,
			Namespace: sandbox.Namespace,
		},
	}

	_, err := reconciler.Reconcile(context.Background(), req)
	if err == nil {
		t.Fatal("Expected error from Reconcile, got nil")
	}
	if patchCallCount == 0 {
		t.Error("Expected at least one Pod patch attempt")
	}
	// The error branch must persist the update state, not just return the
	// error: the claim adapter keeps the write failure non-terminal
	// (InplaceUpdating with a stable message) and keeps Ready closed until the
	// retried write succeeds.
	stored := &agentsv1alpha1.Sandbox{}
	require.NoError(t, fakeClient.Get(t.Context(), req.NamespacedName, stored))
	cond := sandboxobservation.Condition(&stored.Status, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
	require.NotNil(t, cond)
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Equal(t, agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdating, cond.Reason)
	require.Equal(t, "cannot deliver in-place update: unexpected error (see controller logs for details)", cond.Message)
	ready := sandboxobservation.Condition(&stored.Status, string(agentsv1alpha1.SandboxConditionReady))
	require.NotNil(t, ready)
	require.Equal(t, metav1.ConditionFalse, ready.Status)
	require.Equal(t, agentsv1alpha1.SandboxReadyReasonInplaceUpdating, ready.Reason)
	require.Equal(t, agentsv1alpha1.SandboxRunning, stored.Status.Phase)
}

// TestReconcile_ErrorPath_StatusUpdateAlsoFails tests the error path where both the Ensure*
// function fails AND the subsequent updateSandboxStatus also fails.
func TestReconcile_ErrorPath_StatusUpdateAlsoFails(t *testing.T) {
	podPatchErr := fmt.Errorf("simulated pod patch failure")
	statusPatchCalls := 0
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "error-both-sandbox",
			Namespace:   "default",
			Finalizers:  []string{core.SandboxFinalizer},
			Annotations: map[string]string{},
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "c", Image: "nginx:v2"}},
					},
				},
			},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
		},
	}

	_, hashImmutablePart := revision.HashPodTemplate(sandbox.Spec.Template)
	sandbox.Annotations[agentsv1alpha1.SandboxHashImmutablePart] = hashImmutablePart

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "error-both-sandbox",
			Namespace: "default",
			Labels: map[string]string{
				agentsv1alpha1.PodLabelTemplateHash: "old-hash",
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "c", Image: "nginx:v1"}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).
		WithObjects(sandbox, pod).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				// Inject a fixed Pod write error to verify the outer wrapper still
				// preserves the original cause.
				if _, ok := obj.(*corev1.Pod); ok {
					return podPatchErr
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				// When the status save also fails, the original Pod write error should
				// still be returned.
				statusPatchCalls++
				return fmt.Errorf("simulated status patch failure")
			},
		}).
		Build()

	fakeRecorder := record.NewFakeRecorder(100)
	rl := core.NewRateLimiter()
	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client:      fakeClient,
			Recorder:    fakeRecorder,
			RateLimiter: rl,
			PodControl:  core.NewPodControl(fakeClient, fakeRecorder, core.GeneratePodFromSandbox),
		}),
		checkpointControl: core.NewCheckpointControl(fakeClient, fakeRecorder),
		rateLimiter:       rl,
	}

	req := ctrl.Request{
		NamespacedName: types.NamespacedName{
			Name:      sandbox.Name,
			Namespace: sandbox.Namespace,
		},
	}

	_, err := reconciler.Reconcile(context.Background(), req)
	if err == nil {
		t.Fatal("Expected error from Reconcile, got nil")
	}
	// Check the cause rather than the full text, so the error may keep the added
	// execution context.
	require.ErrorIs(t, err, podPatchErr)
	require.Positive(t, statusPatchCalls)
}

// TestEnsureVolumeClaimTemplates_SetControllerReferenceError tests the SetControllerReference error path.
func TestEnsureVolumeClaimTemplates_SetControllerReferenceError(t *testing.T) {
	// Use a scheme that does NOT include agentsv1alpha1 so SetControllerReference fails
	incompleteScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(incompleteScheme)

	// We need to use a full scheme for the fake client to accept the sandbox
	fullScheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(fullScheme)
	_ = agentsv1alpha1.AddToScheme(fullScheme)

	sandbox := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ctrl-ref-sandbox",
			Namespace: "default",
		},
		Spec: agentsv1alpha1.SandboxSpec{
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
					},
				},
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name: "data",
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

	// Use full scheme for the fake client but incomplete scheme for the reconciler
	fakeClient := fake.NewClientBuilder().WithScheme(fullScheme).WithObjects(sandbox).Build()

	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: incompleteScheme, // This will cause SetControllerReference to fail
	}

	err := reconciler.ensureVolumeClaimTemplates(context.Background(), sandbox)
	if err == nil {
		t.Errorf("Expected error from SetControllerReference, got nil")
	}
}

func TestEnsureVolumeClaimTemplates_GetPVCError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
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
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "data"},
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

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(sandbox).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return fmt.Errorf("simulated get error")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()

	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
	}

	err := reconciler.ensureVolumeClaimTemplates(context.Background(), sandbox)
	if err == nil {
		t.Error("Expected error from Get PVC, got nil")
	}
}

func TestEnsureVolumeClaimTemplates_CreatePVCError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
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
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "data"},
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

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(sandbox).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return fmt.Errorf("simulated create error")
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
	}

	err := reconciler.ensureVolumeClaimTemplates(context.Background(), sandbox)
	if err == nil {
		t.Error("Expected error from Create PVC, got nil")
	}
}

func TestEnsureVolumeClaimTemplates_CreateAlreadyExists(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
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
				VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
					{
						ObjectMeta: metav1.ObjectMeta{Name: "data"},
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

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(sandbox).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "persistentvolumeclaims"}, obj.GetName())
				}
				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
	}

	err := reconciler.ensureVolumeClaimTemplates(context.Background(), sandbox)
	if err != nil {
		t.Errorf("Expected no error for AlreadyExists on Create, got: %v", err)
	}
}

func TestAddSandboxHashAnnotation_PatchError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)

	sandbox := &agentsv1alpha1.Sandbox{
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

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(sandbox).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				return fmt.Errorf("simulated patch error")
			},
		}).
		Build()

	reconciler := &SandboxReconciler{
		Client: fakeClient,
		Scheme: scheme,
	}

	result, err := reconciler.addSandboxHashAnnotation(context.Background(), sandbox)
	if err == nil {
		t.Error("Expected error from Patch, got nil")
	}
	if result != nil {
		t.Error("Expected nil result on error")
	}
}

func TestReconcile_StopPauseResumeFinalizer(t *testing.T) {
	for _, tt := range []struct {
		name                                                                         string
		failFinalizerAdd, failPauseCompletion, failFinalizerRemove, failResumeStatus bool
	}{
		{name: "first Stop pause and resume"},
		{name: "pause finalizer add failure", failFinalizerAdd: true},
		{name: "pause completion status failure", failPauseCompletion: true},
		{name: "resume finalizer removal failure is best effort", failFinalizerRemove: true},
		{name: "resume completion status failure", failResumeStatus: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Namespace: "finalizer-" + tt.name, Name: "sandbox", UID: "instance"},
				Spec: agentsv1alpha1.SandboxSpec{
					Paused: true,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
					}},
				},
				Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning},
			}
			hash, immutable := revision.HashPodTemplate(box.Spec.Template)
			box.Status.UpdateRevision = hash
			box.Annotations = map[string]string{agentsv1alpha1.SandboxHashImmutablePart: immutable}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: box.Namespace, Name: box.Name}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
			addFailure, pauseFailure, removeFailure, resumeFailure := tt.failFinalizerAdd, tt.failPauseCompletion, tt.failFinalizerRemove, tt.failResumeStatus
			statusWrites, finalizerWrites := 0, 0
			cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(box, pod).WithObjects(box, pod).
				WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						data, err := patch.Data(obj)
						require.NoError(t, err)
						var body struct {
							Status agentsv1alpha1.SandboxStatus `json:"status"`
						}
						require.NoError(t, json.Unmarshal(data, &body))
						paused := sandboxobservation.Condition(&body.Status, string(agentsv1alpha1.SandboxConditionPaused))
						if pauseFailure && paused != nil && paused.Status == metav1.ConditionTrue {
							pauseFailure = false
							return fmt.Errorf("pause status unavailable")
						}
						resumed := sandboxobservation.Condition(&body.Status, string(agentsv1alpha1.SandboxConditionResumed))
						if resumeFailure && resumed != nil && resumed.Status == metav1.ConditionTrue {
							resumeFailure = false
							return fmt.Errorf("resume status unavailable")
						}
						err = c.SubResource(sub).Patch(ctx, obj, patch, opts...)
						if err == nil {
							statusWrites++
						}
						return err
					},
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if len(obj.GetFinalizers()) > 0 && addFailure {
							addFailure = false
							return fmt.Errorf("finalizer add unavailable")
						}
						if len(obj.GetFinalizers()) == 0 && removeFailure {
							removeFailure = false
							return fmt.Errorf("finalizer removal unavailable")
						}
						err := c.Patch(ctx, obj, patch, opts...)
						if err == nil {
							finalizerWrites++
						}
						return err
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						persisted := &agentsv1alpha1.Sandbox{}
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(box), persisted))
						require.Contains(t, persisted.Finalizers, core.SandboxFinalizer, "Pod deletion must follow the pause finalizer")
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
			recorder := record.NewFakeRecorder(100)
			rl := core.NewRateLimiter()
			r := &SandboxReconciler{Client: cli, Scheme: scheme, recorder: recorder, rateLimiter: rl,
				controls: core.NewSandboxControl(core.SandboxControlArgs{Client: cli, Recorder: recorder, RateLimiter: rl, PodControl: core.NewPodControl(cli, recorder, core.GeneratePodFromSandbox)}),
			}
			t.Cleanup(func() {
				core.ResourceVersionExpectations.Delete(box)
				core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
				forgetSandboxCreationResult(box.Namespace, box.Name)
				DeleteSandboxMetrics(box.Namespace, box.Name)
				sandboxPauseTotal.DeleteLabelValues(box.Namespace, metricResultSuccess)
				sandboxResumeTotal.DeleteLabelValues(box.Namespace, metricResultSuccess)
				sandboxPauseDuration.DeleteLabelValues(box.Namespace)
				sandboxResumeDuration.DeleteLabelValues(box.Namespace)
			})
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)}
			step := func(wantError bool) {
				_, err := r.Reconcile(ctx, req)
				if wantError {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				require.NoError(t, cli.Get(ctx, req.NamespacedName, box))
				require.NotEqual(t, agentsv1alpha1.SandboxFailed, box.Status.Phase)
				if apierrors.IsNotFound(cli.Get(ctx, req.NamespacedName, &corev1.Pod{})) {
					core.ScaleExpectation.ObserveScale(utils.GetControllerKey(box), expectations.Delete, box.Name)
				}
			}

			if tt.failFinalizerAdd {
				step(true)
				require.Empty(t, box.Finalizers)
				require.Equal(t, agentsv1alpha1.SandboxRunning, box.Status.Phase)
				require.Zero(t, statusWrites)
				require.NoError(t, cli.Get(ctx, req.NamespacedName, &corev1.Pod{}))
			}
			// The finalizer patch advances the persisted resourceVersion past the
			// box this reconcile holds; its status patch must still succeed.
			step(false)
			require.Equal(t, 1, finalizerWrites)
			require.Equal(t, 1, statusWrites)
			require.Contains(t, box.Finalizers, core.SandboxFinalizer)
			require.Equal(t, agentsv1alpha1.SandboxPaused, box.Status.Phase)
			require.Equal(t, metav1.ConditionFalse, sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionPaused)).Status)
			require.True(t, apierrors.IsNotFound(cli.Get(ctx, req.NamespacedName, &corev1.Pod{})))
			require.Equal(t, float64(0), counterValue(t, sandboxPauseTotal, box.Namespace, metricResultSuccess))
			if tt.failPauseCompletion {
				step(true)
				require.Equal(t, metav1.ConditionFalse, sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionPaused)).Status)
				require.Equal(t, float64(0), counterValue(t, sandboxPauseTotal, box.Namespace, metricResultSuccess))
			}
			step(false) // observes the deleted Pod and commits pause completion
			require.Equal(t, metav1.ConditionTrue, sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionPaused)).Status)
			require.Equal(t, float64(1), counterValue(t, sandboxPauseTotal, box.Namespace, metricResultSuccess))
			require.Equal(t, uint64(1), histogramSampleCount(t, sandboxPauseDuration, box.Namespace))
			step(false) // a settled Paused sandbox must not count pause again
			require.Equal(t, float64(1), counterValue(t, sandboxPauseTotal, box.Namespace, metricResultSuccess))

			box.Spec.Paused = false
			require.NoError(t, cli.Update(ctx, box))
			step(false) // creates replacement Pod and persists Resuming
			require.Equal(t, agentsv1alpha1.SandboxResuming, box.Status.Phase)
			require.Contains(t, box.Finalizers, core.SandboxFinalizer)
			resumedPod := &corev1.Pod{}
			require.NoError(t, cli.Get(ctx, req.NamespacedName, resumedPod))
			resumedPod.Status.Phase = corev1.PodRunning
			require.NoError(t, cli.Status().Update(ctx, resumedPod))
			if tt.failResumeStatus {
				step(true)
				require.Equal(t, agentsv1alpha1.SandboxResuming, box.Status.Phase)
				require.Empty(t, box.Finalizers)
				require.Equal(t, float64(0), counterValue(t, sandboxResumeTotal, box.Namespace, metricResultSuccess))
			}
			// Finalizer removal and the completion status patch share this reconcile.
			statusWritesBefore := statusWrites
			step(false)
			require.Equal(t, statusWritesBefore+1, statusWrites)
			require.Equal(t, agentsv1alpha1.SandboxRunning, box.Status.Phase)
			require.Nil(t, sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionPaused)))
			require.Equal(t, float64(1), counterValue(t, sandboxResumeTotal, box.Namespace, metricResultSuccess))
			require.Equal(t, uint64(1), histogramSampleCount(t, sandboxResumeDuration, box.Namespace))
			if tt.failFinalizerRemove {
				require.Equal(t, 1, finalizerWrites)
				require.Contains(t, box.Finalizers, core.SandboxFinalizer)
			} else {
				require.Equal(t, 2, finalizerWrites)
				require.Empty(t, box.Finalizers)
			}
			step(false) // a settled Running sandbox must not count resume again
			require.Equal(t, float64(1), counterValue(t, sandboxResumeTotal, box.Namespace, metricResultSuccess))
		})
	}
}

func TestUpdateSandboxStatus_Lifecycle(t *testing.T) {
	base := time.Date(2026, time.October, 14, 12, 0, 0, 0, time.UTC)
	for _, source := range []struct{ source, method string }{
		{},
		{source: agentsv1alpha1.SandboxSourceK8s},
		{source: agentsv1alpha1.SandboxSourceE2B},
		{source: agentsv1alpha1.SandboxSourceE2B, method: agentsv1alpha1.ClaimMethodHotStart},
		{source: agentsv1alpha1.SandboxSourceE2B, method: agentsv1alpha1.ClaimMethodColdStart},
	} {
		for _, operation := range []agentsv1alpha1.SandboxConditionType{
			agentsv1alpha1.SandboxConditionPaused, agentsv1alpha1.SandboxConditionResumed,
		} {
			t.Run(source.source+"/"+source.method+"/"+string(operation), func(t *testing.T) {
				for _, tt := range []struct {
					name                                            string
					old                                             metav1.ConditionStatus
					start, end                                      time.Time
					snapshot, missing, fail, noop, remove, replaced bool
					wantCounter                                     float64
					wantSamples                                     uint64
					wantSum                                         float64
				}{
					{name: "successful completion", old: metav1.ConditionFalse, start: base, end: base.Add(time.Second), snapshot: true, wantCounter: 1, wantSamples: 1, wantSum: 1},
					{name: "persisted start fallback after restart", old: metav1.ConditionFalse, start: base, end: base.Add(2 * time.Second), wantCounter: 1, wantSamples: 1, wantSum: 2},
					{name: "absent to True including upgrade resume", end: base, wantCounter: 1},
					{name: "False without start counts only", old: metav1.ConditionFalse, end: base, wantCounter: 1},
					{name: "same second zero duration", old: metav1.ConditionFalse, start: base, end: base, wantCounter: 1, wantSamples: 1},
					{name: "precise in memory start survives cache", old: metav1.ConditionFalse, start: base.Add(200 * time.Millisecond), end: base.Add(800 * time.Millisecond), snapshot: true, wantCounter: 1, wantSamples: 1, wantSum: 0.6},
					{name: "negative duration omitted but completion counted", old: metav1.ConditionFalse, start: base.Add(time.Second), end: base, wantCounter: 1},
					{name: "repeated True on unrelated status patch", old: metav1.ConditionTrue, start: base, end: base},
					{name: "completed object no op", old: metav1.ConditionTrue, start: base, end: base, noop: true},
					{name: "Unknown is not a completion start", old: metav1.ConditionUnknown, start: base, end: base.Add(time.Second)},
					{name: "patch failure", old: metav1.ConditionFalse, start: base, end: base.Add(time.Second), snapshot: true, fail: true},
					{name: "NotFound is not a successful write", old: metav1.ConditionFalse, start: base, end: base.Add(time.Second), snapshot: true, missing: true},
					{name: "removed condition clears abandoned start", old: metav1.ConditionFalse, start: base, snapshot: true, remove: true},
					{name: "same name replacement cannot receive stale completion", old: metav1.ConditionFalse, start: base, end: base.Add(time.Second), snapshot: true, replaced: true},
				} {
					t.Run(tt.name, func(t *testing.T) {
						ctx := context.Background()
						scheme := runtime.NewScheme()
						require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
						ns := fmt.Sprintf("lifecycle-%s-%s", operation, tt.name)
						box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
							Namespace: ns, Name: "sandbox", UID: types.UID(ns),
							Labels: map[string]string{agentsv1alpha1.LabelSandboxSource: source.source, agentsv1alpha1.LabelSandboxClaimMethod: source.method},
						}}
						if tt.old != "" {
							box.Status.Conditions = []metav1.Condition{{Type: string(operation), Status: tt.old, LastTransitionTime: metav1.NewTime(tt.start)}}
						}
						key := sandboxLifecycleKey(ns, box.Name, string(box.UID))
						t.Cleanup(func() {
							core.ResourceVersionExpectations.Delete(box)
							forgetSandboxCreationResult(ns, box.Name)
							DeleteSandboxMetrics(ns, box.Name)
							sandboxPauseTotal.DeleteLabelValues(ns, metricResultSuccess)
							sandboxResumeTotal.DeleteLabelValues(ns, metricResultSuccess)
							sandboxPauseDuration.DeleteLabelValues(ns)
							sandboxResumeDuration.DeleteLabelValues(ns)
						})
						if tt.snapshot {
							recordSandboxMetrics(box, nil)
						}
						patches := 0
						cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(box).WithObjects(box).
							WithInterceptorFuncs(interceptor.Funcs{
								SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
									patches++
									data, err := patch.Data(obj)
									require.NoError(t, err)
									var body struct {
										Metadata map[string]any `json:"metadata"`
									}
									require.NoError(t, json.Unmarshal(data, &body))
									require.Equal(t, string(box.UID), body.Metadata["uid"])
									require.NotContains(t, body.Metadata, "resourceVersion")
									if tt.fail {
										return fmt.Errorf("simulated status patch error")
									}
									if tt.replaced {
										// The fake client ignores metadata.uid in a patch body; mirror
										// the API server rejecting a UID that differs from the object.
										current := &agentsv1alpha1.Sandbox{}
										require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(obj), current))
										require.NotEqual(t, string(current.UID), body.Metadata["uid"])
										return apierrors.NewConflict(schema.GroupResource{Resource: "sandboxes"}, obj.GetName(), fmt.Errorf("uid mismatch"))
									}
									return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
								},
							}).Build()
						require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
						before := box.DeepCopy()
						newStatus := *box.Status.DeepCopy()
						newStatus.Message = "updated"
						newStatus.Conditions = []metav1.Condition{{Type: string(operation), Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(tt.end)}}
						if tt.remove {
							newStatus.Conditions = nil
						}
						if tt.noop {
							newStatus = *box.Status.DeepCopy()
						}
						if tt.missing {
							require.NoError(t, cli.Delete(ctx, box.DeepCopy()))
						}
						if tt.replaced {
							require.NoError(t, cli.Delete(ctx, box.DeepCopy()))
							winner := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: box.Name, UID: "replacement"}}
							require.NoError(t, cli.Create(ctx, winner))
						}
						r := &SandboxReconciler{Client: cli}
						err := r.updateSandboxStatus(ctx, newStatus, box)
						if tt.fail || tt.replaced {
							require.Error(t, err)
						} else {
							require.NoError(t, err)
						}
						if tt.replaced {
							require.True(t, apierrors.IsConflict(err))
							winner := &agentsv1alpha1.Sandbox{}
							require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), winner))
							require.Equal(t, types.UID("replacement"), winner.UID)
							require.Empty(t, winner.Status.Conditions)
						}
						if tt.fail || tt.replaced || tt.missing || tt.noop {
							require.Equal(t, before, box, "no actual write must not mutate box")
							fresh := before.DeepCopy()
							fresh.ResourceVersion = "0"
							satisfied, _ := core.ResourceVersionExpectations.IsSatisfied(fresh)
							require.True(t, satisfied, "no write must not register an expectation")
						}
						if tt.noop {
							require.Zero(t, patches)
						}
						counter, histogram, starts := sandboxPauseTotal, sandboxPauseDuration, &pauseStartTimes
						if operation == agentsv1alpha1.SandboxConditionResumed {
							counter, histogram, starts = sandboxResumeTotal, sandboxResumeDuration, &resumeStartTimes
						}
						require.Equal(t, tt.wantCounter, counterValue(t, counter, ns, metricResultSuccess))
						require.Equal(t, tt.wantSamples, histogramSampleCount(t, histogram, ns))
						require.InDelta(t, tt.wantSum, histogramSampleSum(t, histogram, ns), 0.000001)
						if tt.remove {
							persisted := &agentsv1alpha1.Sandbox{}
							require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), persisted))
							require.Empty(t, persisted.Status.Conditions)
							_, tracked := starts.Load(key)
							require.False(t, tracked)
						}
						// Snapshot replay cannot emit completions, with or without process state.
						recordSandboxMetrics(box, nil)
						forgetSandboxCreationResult(ns, box.Name)
						recordSandboxMetrics(box, nil)
						require.Equal(t, tt.wantCounter, counterValue(t, counter, ns, metricResultSuccess))
						require.Equal(t, tt.wantSamples, histogramSampleCount(t, histogram, ns))
					})
				}
			})
		}
	}

}

func TestUpdateSandboxStatus_Upgrading_RevisionChanged_ResetsToPreUpgrade(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-sandbox",
			Namespace:  "default",
			Generation: 1,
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
		Status: agentsv1alpha1.SandboxStatus{
			UpdateRevision: "old-revision",
		},
	}

	initStatus := &agentsv1alpha1.SandboxStatus{
		Phase: agentsv1alpha1.SandboxUpgrading,
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
				Message:            "upgrading pod",
				LastTransitionTime: metav1.Now(),
			},
		},
	}

	args := core.EnsureFuncArgs{
		Pod:       nil,
		Box:       box,
		NewStatus: initStatus,
	}

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &SandboxReconciler{
		checkpointControl: core.NewCheckpointControl(fakeClient, record.NewFakeRecorder(10)),
	}
	newStatus, _ := reconciler.calculateStatus(context.Background(), args)

	// The computed hash from box.Spec should differ from "old-revision",
	// so the upgrade lifecycle should be reset to PreUpgrade.
	upgradeCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
	if upgradeCond == nil {
		t.Fatal("Expected Upgrading condition to exist")
	}
	if upgradeCond.Reason != agentsv1alpha1.SandboxUpgradingReasonPreUpgrade {
		t.Errorf("Expected Reason %s, got %s", agentsv1alpha1.SandboxUpgradingReasonPreUpgrade, upgradeCond.Reason)
	}
	if upgradeCond.Message != "" {
		t.Errorf("Expected Message to be empty, got %q", upgradeCond.Message)
	}
}

func TestUpdateSandboxStatus_Upgrading_RevisionUnchanged_NoReset(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-sandbox",
			Namespace:  "default",
			Generation: 1,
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

	// Set box.Status.UpdateRevision to the same hash that calculateStatus will compute
	hash, _ := revision.HashPodTemplate(box.Spec.Template)
	box.Status.UpdateRevision = hash

	initStatus := &agentsv1alpha1.SandboxStatus{
		Phase: agentsv1alpha1.SandboxUpgrading,
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
				Message:            "upgrading pod",
				LastTransitionTime: metav1.Now(),
			},
		},
	}

	args := core.EnsureFuncArgs{
		Pod:       nil,
		Box:       box,
		NewStatus: initStatus,
	}

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &SandboxReconciler{
		checkpointControl: core.NewCheckpointControl(fakeClient, record.NewFakeRecorder(10)),
	}
	newStatus, _ := reconciler.calculateStatus(context.Background(), args)

	// Revision unchanged, so the condition should NOT be reset
	upgradeCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
	if upgradeCond == nil {
		t.Fatal("Expected Upgrading condition to exist")
	}
	if upgradeCond.Reason != agentsv1alpha1.SandboxUpgradingReasonUpgradePod {
		t.Errorf("Expected Reason %s, got %s", agentsv1alpha1.SandboxUpgradingReasonUpgradePod, upgradeCond.Reason)
	}
	if upgradeCond.Message != "upgrading pod" {
		t.Errorf("Expected Message %q, got %q", "upgrading pod", upgradeCond.Message)
	}
}

func TestUpdateSandboxStatus_Upgrading_RevisionChanged_ResumeFromFailedStep(t *testing.T) {
	_ = utilfeature.DefaultMutableFeatureGate.Set(string(features.SandboxUpgradeResumeFromFailedStepGate) + "=true")
	defer func() {
		_ = utilfeature.DefaultMutableFeatureGate.Set(string(features.SandboxUpgradeResumeFromFailedStepGate) + "=true")
	}()

	tests := []struct {
		name           string
		pod            *corev1.Pod
		reason         string
		expectReason   string
		updateRevision string
	}{
		{
			name:           "pre upgrade failed resumes from preUpgrade",
			reason:         agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonPreUpgrade,
			updateRevision: "old-revision",
		},
		{
			name:           "upgrade pod failed resumes from upgradePod",
			reason:         agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
			updateRevision: "old-revision",
		},
		{
			name: "post upgrade failed with matching pod revision resumes from postUpgrade",
			pod: func() *corev1.Pod {
				p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}}}
				return p
			}(),
			reason:         agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonPostUpgrade,
			updateRevision: "old-revision",
		},
		{
			name:           "post upgrade failed with mismatched pod revision resumes from upgradePod",
			reason:         agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
			updateRevision: "old-revision",
		},
		{
			name:           "non failed reason still resets to preUpgrade",
			reason:         agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
			expectReason:   agentsv1alpha1.SandboxUpgradingReasonPreUpgrade,
			updateRevision: "old-revision",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-sandbox",
					Namespace:  "default",
					Generation: 1,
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
				Status: agentsv1alpha1.SandboxStatus{
					UpdateRevision: tt.updateRevision,
				},
			}

			hash, _ := revision.HashPodTemplate(box.Spec.Template)
			if tt.pod != nil {
				tt.pod = tt.pod.DeepCopy()
				tt.pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = hash
			}

			initStatus := &agentsv1alpha1.SandboxStatus{
				Phase: agentsv1alpha1.SandboxUpgrading,
				Conditions: []metav1.Condition{
					{
						Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
						Status:             metav1.ConditionFalse,
						Reason:             tt.reason,
						Message:            "needs reset",
						LastTransitionTime: metav1.Now(),
					},
				},
			}

			args := core.EnsureFuncArgs{
				Pod:       tt.pod,
				Box:       box,
				NewStatus: initStatus,
			}

			scheme := runtime.NewScheme()
			_ = clientgoscheme.AddToScheme(scheme)
			_ = agentsv1alpha1.AddToScheme(scheme)
			fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
			reconciler := &SandboxReconciler{
				checkpointControl: core.NewCheckpointControl(fakeClient, record.NewFakeRecorder(10)),
			}
			newStatus, _ := reconciler.calculateStatus(context.Background(), args)
			upgradeCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
			if upgradeCond == nil {
				t.Fatal("Expected Upgrading condition to exist")
			}
			if upgradeCond.Reason != tt.expectReason {
				t.Errorf("Expected Reason %s, got %s", tt.expectReason, upgradeCond.Reason)
			}
			if upgradeCond.Message != "" {
				t.Errorf("Expected Message to be empty, got %q", upgradeCond.Message)
			}
		})
	}
}

func TestUpdateSandboxStatus_Upgrading_RevisionChanged_FeatureGateDisabled_ResetsToPreUpgrade(t *testing.T) {
	_ = utilfeature.DefaultMutableFeatureGate.Set(string(features.SandboxUpgradeResumeFromFailedStepGate) + "=false")
	defer func() {
		_ = utilfeature.DefaultMutableFeatureGate.Set(string(features.SandboxUpgradeResumeFromFailedStepGate) + "=true")
	}()

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "test-sandbox",
			Namespace:  "default",
			Generation: 1,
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
		Status: agentsv1alpha1.SandboxStatus{
			UpdateRevision: "old-revision",
		},
	}

	initStatus := &agentsv1alpha1.SandboxStatus{
		Phase: agentsv1alpha1.SandboxUpgrading,
		Conditions: []metav1.Condition{
			{
				Type:               string(agentsv1alpha1.SandboxConditionUpgrading),
				Status:             metav1.ConditionFalse,
				Reason:             agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed,
				Message:            "post failed",
				LastTransitionTime: metav1.Now(),
			},
		},
	}

	args := core.EnsureFuncArgs{
		Pod: &corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		},
		Box:       box,
		NewStatus: initStatus,
	}

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = agentsv1alpha1.AddToScheme(scheme)
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	reconciler := &SandboxReconciler{
		checkpointControl: core.NewCheckpointControl(fakeClient, record.NewFakeRecorder(10)),
	}
	newStatus, _ := reconciler.calculateStatus(context.Background(), args)
	upgradeCond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionUpgrading))
	if upgradeCond == nil {
		t.Fatal("Expected Upgrading condition to exist")
	}
	if upgradeCond.Reason != agentsv1alpha1.SandboxUpgradingReasonPreUpgrade {
		t.Errorf("Expected Reason %s, got %s", agentsv1alpha1.SandboxUpgradingReasonPreUpgrade, upgradeCond.Reason)
	}
	if upgradeCond.Message != "" {
		t.Errorf("Expected Message to be empty, got %q", upgradeCond.Message)
	}
}

// fakeEnqueuer captures Enqueue invocations for assertion.
type fakeEnqueuer struct {
	mu    sync.Mutex
	calls []struct{ Namespace, Name string }
}

func (f *fakeEnqueuer) Enqueue(namespace, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, struct{ Namespace, Name string }{namespace, name})
}

func (f *fakeEnqueuer) snapshot() []struct{ Namespace, Name string } {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]struct{ Namespace, Name string }, len(f.calls))
	copy(out, f.calls)
	return out
}

func TestReconcile_NotFoundEnqueuesAsyncCleanup(t *testing.T) {
	scheme := runtime.NewScheme()
	assert.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	assert.NoError(t, corev1.AddToScheme(scheme))

	cli := fake.NewClientBuilder().WithScheme(scheme).Build()
	enq := &fakeEnqueuer{}
	r := &SandboxReconciler{
		Client:         cli,
		Scheme:         scheme,
		rateLimiter:    core.NewRateLimiter(),
		metricsCleanup: enq,
	}

	beforeCount := counterValue(t, sandboxDeleteTotal, "ns", "success")
	deleted := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "missing", UID: "deleted-uid"}}
	recordSandboxCreationResult(deleted, "success")
	creationBefore := counterValue(t, sandboxCreateTotal, "ns", "success")

	res, err := r.Reconcile(context.Background(), reconcile.Request{
		NamespacedName: types.NamespacedName{Namespace: "ns", Name: "missing"},
	})
	assert.NoError(t, err)
	assert.Equal(t, reconcile.Result{}, res)

	calls := enq.snapshot()
	assert.Len(t, calls, 1)
	assert.Equal(t, "ns", calls[0].Namespace)
	assert.Equal(t, "missing", calls[0].Name)
	_, hasUID := observedCreationResults.Load("deleted-uid")
	assert.False(t, hasUID, "NotFound synchronously cleans up UID outcomes")
	_, hasName := creationResultUIDs.Load("ns/missing")
	assert.False(t, hasName)
	assert.Equal(t, creationBefore, counterValue(t, sandboxCreateTotal, "ns", "success"), "deletion does not reset the namespace-level counter")

	// The NotFound branch also runs for Pod/Checkpoint events and leftover-pod
	// creates, so it must not count deletions; counting is done by the Delete
	// event handler, which sees each Sandbox deletion exactly once.
	assert.Equal(t, beforeCount, counterValue(t, sandboxDeleteTotal, "ns", "success"),
		"detecting a deleted Sandbox CR must not increment sandbox_delete_total")
}

func TestSandboxHasPVCVolumes(t *testing.T) {
	tests := []struct {
		name     string
		box      *agentsv1alpha1.Sandbox
		expected bool
	}{
		{
			name:     "nil template",
			box:      &agentsv1alpha1.Sandbox{},
			expected: false,
		},
		{
			name: "no volumes",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{{Name: "test", Image: "nginx"}},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "only emptyDir volumes",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Volumes: []corev1.Volume{
									{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
								},
							},
						},
					},
				},
			},
			expected: false,
		},
		{
			name: "has VolumeClaimTemplates",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
							{ObjectMeta: metav1.ObjectMeta{Name: "data"}},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "has PVC in pod template volumes",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Volumes: []corev1.Volume{
									{
										Name: "data",
										VolumeSource: corev1.VolumeSource{
											PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pvc1"},
										},
									},
								},
							},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "has both VolumeClaimTemplates and PVC volume",
			box: &agentsv1alpha1.Sandbox{
				Spec: agentsv1alpha1.SandboxSpec{
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{
						Template: &corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Volumes: []corev1.Volume{
									{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pvc1"}}},
								},
							},
						},
						VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
							{ObjectMeta: metav1.ObjectMeta{Name: "data"}},
						},
					},
				},
			},
			expected: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, utils.SandboxHasPVCVolumes(tt.box))
		})
	}
}

func TestRejectCleanup(t *testing.T) {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-sandbox",
			Namespace: "default",
		},
	}

	t.Run("sets condition and records event", func(t *testing.T) {
		recorder := record.NewFakeRecorder(10)
		r := &SandboxReconciler{recorder: recorder}
		status := &agentsv1alpha1.SandboxStatus{}

		r.rejectRecycle(context.Background(), box, status, "test reason")

		cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionRecycling))
		require.NotNil(t, cond)
		assert.Equal(t, metav1.ConditionFalse, cond.Status)
		assert.Equal(t, agentsv1alpha1.SandboxRecyclingReasonRejected, cond.Reason)
		assert.Equal(t, "test reason", cond.Message)

		// Verify event was recorded
		select {
		case event := <-recorder.Events:
			assert.Contains(t, event, agentsv1alpha1.SandboxRecyclingReasonRejected)
			assert.Contains(t, event, "test reason")
		default:
			t.Error("expected event to be recorded")
		}
	})

	t.Run("nil recorder does not panic", func(t *testing.T) {
		r := &SandboxReconciler{}
		status := &agentsv1alpha1.SandboxStatus{}

		assert.NotPanics(t, func() {
			r.rejectRecycle(context.Background(), box, status, "test reason")
		})

		cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionRecycling))
		require.NotNil(t, cond)
		assert.Equal(t, agentsv1alpha1.SandboxRecyclingReasonRejected, cond.Reason)
	})

	t.Run("deduplication - same reason and message skips update", func(t *testing.T) {
		recorder := record.NewFakeRecorder(10)
		r := &SandboxReconciler{recorder: recorder}
		status := &agentsv1alpha1.SandboxStatus{}

		// First call sets the condition and records an event
		r.rejectRecycle(context.Background(), box, status, "test reason")

		// Second call with same reason+message should be a no-op
		r.rejectRecycle(context.Background(), box, status, "test reason")

		// Only one event should have been recorded
		select {
		case <-recorder.Events:
			// First event consumed
		default:
			t.Error("expected first event to be recorded")
		}
		select {
		case <-recorder.Events:
			t.Error("second event should not have been recorded")
		default:
			// Expected - no second event
		}
	})

	t.Run("different message triggers new update", func(t *testing.T) {
		recorder := record.NewFakeRecorder(10)
		r := &SandboxReconciler{recorder: recorder}
		status := &agentsv1alpha1.SandboxStatus{}

		r.rejectRecycle(context.Background(), box, status, "reason A")
		r.rejectRecycle(context.Background(), box, status, "reason B")

		cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionRecycling))
		require.NotNil(t, cond)
		assert.Equal(t, "reason B", cond.Message)

		// Both events should have been recorded
		select {
		case <-recorder.Events:
		default:
			t.Error("expected first event")
		}
		select {
		case <-recorder.Events:
		default:
			t.Error("expected second event")
		}
	})
}

func TestDetermineUpgradeResumeReason(t *testing.T) {
	// Enable the feature gate so the switch statement is exercised.
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.SandboxUpgradeResumeFromFailedStepGate, true)

	newStatus := &agentsv1alpha1.SandboxStatus{UpdateRevision: "new-hash"}
	podWithHash := func(hash string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
			agentsv1alpha1.PodLabelTemplateHash: hash,
		}}}
	}

	tests := []struct {
		name        string
		upgradeCond *metav1.Condition
		pod         *corev1.Pod
		expected    string
	}{
		{
			name:        "nil condition returns PreUpgrade",
			upgradeCond: nil,
			pod:         nil,
			expected:    agentsv1alpha1.SandboxUpgradingReasonPreUpgrade,
		},
		{
			name: "Resuming returns Resuming",
			upgradeCond: &metav1.Condition{
				Reason: agentsv1alpha1.SandboxUpgradingReasonResuming,
			},
			pod:      nil,
			expected: agentsv1alpha1.SandboxUpgradingReasonResuming,
		},
		{
			name: "ResumeSucceed returns PreUpgrade",
			upgradeCond: &metav1.Condition{
				Reason: agentsv1alpha1.SandboxUpgradingReasonResumeSucceed,
			},
			pod:      nil,
			expected: agentsv1alpha1.SandboxUpgradingReasonPreUpgrade,
		},
		{
			name: "PreUpgradeFailed returns PreUpgrade",
			upgradeCond: &metav1.Condition{
				Reason: agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed,
			},
			pod:      nil,
			expected: agentsv1alpha1.SandboxUpgradingReasonPreUpgrade,
		},
		{
			name: "UpgradePodFailed returns UpgradePod",
			upgradeCond: &metav1.Condition{
				Reason: agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed,
			},
			pod:      nil,
			expected: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "PostUpgradeFailed with matching pod hash returns PostUpgrade",
			upgradeCond: &metav1.Condition{
				Reason: agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed,
			},
			pod:      podWithHash("new-hash"),
			expected: agentsv1alpha1.SandboxUpgradingReasonPostUpgrade,
		},
		{
			name: "PostUpgradeFailed with mismatched pod hash returns UpgradePod",
			upgradeCond: &metav1.Condition{
				Reason: agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed,
			},
			pod:      podWithHash("old-hash"),
			expected: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "PostUpgradeFailed with nil pod returns UpgradePod",
			upgradeCond: &metav1.Condition{
				Reason: agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed,
			},
			pod:      nil,
			expected: agentsv1alpha1.SandboxUpgradingReasonUpgradePod,
		},
		{
			name: "unknown reason returns PreUpgrade (default)",
			upgradeCond: &metav1.Condition{
				Reason: "SomeUnknownReason",
			},
			pod:      nil,
			expected: agentsv1alpha1.SandboxUpgradingReasonPreUpgrade,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := determineUpgradeResumeReason(tt.pod, newStatus, tt.upgradeCond)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestSandboxPhaseEventReason_EmptyPhase(t *testing.T) {
	assert.Equal(t, "SandboxPhaseChanged", sandboxPhaseEventReason(""))
	assert.Equal(t, "SandboxRunning", sandboxPhaseEventReason(agentsv1alpha1.SandboxRunning))
}

func TestPhaseForEvent_EmptyPhase(t *testing.T) {
	assert.Equal(t, "<empty>", phaseForEvent(""))
	assert.Equal(t, string(agentsv1alpha1.SandboxRunning), phaseForEvent(agentsv1alpha1.SandboxRunning))
}

func TestSandboxReconcilerPrePauseCompletesBeforePodDeletion(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "hook-sandbox", Namespace: "default", UID: types.UID("hook-sandbox-uid")},
		Spec: agentsv1alpha1.SandboxSpec{
			Paused:    true,
			Lifecycle: &agentsv1alpha1.SandboxLifecycle{PrePause: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"flush"}}}},
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
			}},
		},
		Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning, Conditions: []metav1.Condition{{
			Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxReadyReasonPodReady,
		}}},
	}
	core.ResourceVersionExpectations.Delete(box)
	core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
	t.Cleanup(func() {
		core.ResourceVersionExpectations.Delete(box)
		core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
	})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: types.UID("pod-uid")},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(box, pod).Build()
	recorder := record.NewFakeRecorder(20)
	calls := 0
	hooks := core.NewLifecycleHookManager(1, func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.LifecycleAction) (int32, string, string, error) {
		calls++
		return 0, "", "", nil
	}, recorder)
	rateLimiter := core.NewRateLimiter()
	checkpointControl := core.NewCheckpointControl(cli, recorder)
	reconciler := &SandboxReconciler{
		Client:            cli,
		Scheme:            scheme,
		checkpointControl: checkpointControl,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client: cli, Recorder: recorder, RateLimiter: rateLimiter, LifecycleHooks: hooks,
			CheckpointControl: checkpointControl,
			PodControl:        core.NewPodControl(cli, recorder, core.GeneratePodFromSandbox),
		}),
		rateLimiter:    rateLimiter,
		lifecycleHooks: hooks,
		metricsCleanup: &fakeEnqueuer{},
		recorder:       recorder,
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: box.Name, Namespace: box.Namespace}}

	for i := 0; i < 8; i++ {
		_, err := reconciler.Reconcile(t.Context(), req)
		require.NoError(t, err)
		if cli.Get(t.Context(), req.NamespacedName, &corev1.Pod{}) != nil {
			core.ScaleExpectation.ObserveScale(utils.GetControllerKey(box), expectations.Delete, box.Name)
		}
		latest := &agentsv1alpha1.Sandbox{}
		require.NoError(t, cli.Get(t.Context(), req.NamespacedName, latest))
		paused := sandboxobservation.Condition(&latest.Status, string(agentsv1alpha1.SandboxConditionPaused))
		if paused != nil && paused.Status == metav1.ConditionTrue {
			assert.Equal(t, 1, calls)
			assert.Equal(t, agentsv1alpha1.SandboxLifecycleHookReasonSucceeded,
				sandboxobservation.Condition(&latest.Status, string(agentsv1alpha1.SandboxConditionPrePauseHook)).Reason)
			assert.Error(t, cli.Get(t.Context(), req.NamespacedName, &corev1.Pod{}))
			return
		}
	}
	t.Fatal("sandbox did not complete pause")
}

func TestSandboxReconcilerPrePauseFailurePassesThroughAndStaysObservable(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "hook-fail-sandbox", Namespace: "default", UID: types.UID("hook-fail-sandbox-uid")},
		Spec: agentsv1alpha1.SandboxSpec{
			Paused:    true,
			Lifecycle: &agentsv1alpha1.SandboxLifecycle{PrePause: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"flush"}}}},
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
			}},
		},
		Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning, Conditions: []metav1.Condition{{
			Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxReadyReasonPodReady,
		}}},
	}
	core.ResourceVersionExpectations.Delete(box)
	core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
	t.Cleanup(func() {
		core.ResourceVersionExpectations.Delete(box)
		core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
	})
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: types.UID("pod-uid")},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(box, pod).Build()
	recorder := record.NewFakeRecorder(20)
	calls := 0
	hooks := core.NewLifecycleHookManager(1, func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.LifecycleAction) (int32, string, string, error) {
		calls++
		return 1, "", "", nil
	}, recorder)
	rateLimiter := core.NewRateLimiter()
	checkpointControl := core.NewCheckpointControl(cli, recorder)
	reconciler := &SandboxReconciler{
		Client:            cli,
		Scheme:            scheme,
		checkpointControl: checkpointControl,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client: cli, Recorder: recorder, RateLimiter: rateLimiter, LifecycleHooks: hooks,
			CheckpointControl: checkpointControl,
			PodControl:        core.NewPodControl(cli, recorder, core.GeneratePodFromSandbox),
		}),
		rateLimiter:    rateLimiter,
		lifecycleHooks: hooks,
		metricsCleanup: &fakeEnqueuer{},
		recorder:       recorder,
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: box.Name, Namespace: box.Namespace}}

	for i := 0; i < 8; i++ {
		_, err := reconciler.Reconcile(t.Context(), req)
		require.NoError(t, err)
		if cli.Get(t.Context(), req.NamespacedName, &corev1.Pod{}) != nil {
			core.ScaleExpectation.ObserveScale(utils.GetControllerKey(box), expectations.Delete, box.Name)
		}
		latest := &agentsv1alpha1.Sandbox{}
		require.NoError(t, cli.Get(t.Context(), req.NamespacedName, latest))
		paused := sandboxobservation.Condition(&latest.Status, string(agentsv1alpha1.SandboxConditionPaused))
		if paused != nil && paused.Status == metav1.ConditionTrue {
			// Single attempt: the failing hook executed exactly once and its
			// terminal Failed result stays observable after pause completion.
			assert.Equal(t, 1, calls)
			hookCond := sandboxobservation.Condition(&latest.Status, string(agentsv1alpha1.SandboxConditionPrePauseHook))
			require.NotNil(t, hookCond)
			assert.Equal(t, agentsv1alpha1.SandboxLifecycleHookReasonFailed, hookCond.Reason)
			assert.Contains(t, hookCond.Message, "lifecycle transition continues")
			assert.Error(t, cli.Get(t.Context(), req.NamespacedName, &corev1.Pod{}))
			// The failure Warning event was recorded exactly once.
			warnings := 0
			for {
				select {
				case evt := <-recorder.Events:
					if strings.Contains(evt, "PrePauseHookFailed") {
						warnings++
					}
				default:
					if warnings != 1 {
						t.Fatalf("expected exactly one PrePauseHookFailed warning, got %d", warnings)
					}
					return
				}
			}
		}
	}
	t.Fatal("sandbox did not complete pause")
}

func TestSandboxReconcilerDoesNotRunPrePauseForCompletedPause(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "paused-sandbox", Namespace: "default", UID: types.UID("paused-sandbox-uid")},
		Spec: agentsv1alpha1.SandboxSpec{
			Paused:    true,
			Lifecycle: &agentsv1alpha1.SandboxLifecycle{PrePause: &agentsv1alpha1.LifecycleAction{Exec: &corev1.ExecAction{Command: []string{"flush"}}}},
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "busybox"}}},
			}},
		},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxPaused,
			Conditions: []metav1.Condition{
				{Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxPausedReasonStopPauseSucceed},
				{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse, Reason: agentsv1alpha1.SandboxReadyReasonPodReady},
			},
		},
	}
	core.ResourceVersionExpectations.Delete(box)
	core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
	t.Cleanup(func() {
		core.ResourceVersionExpectations.Delete(box)
		core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
	})
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithIndex(&agentsv1alpha1.Checkpoint{}, fieldindex.IndexNameForCheckpointSandboxName, fieldindex.CheckpointSandboxNameIndexFunc).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(box).Build()
	recorder := record.NewFakeRecorder(10)
	calls := 0
	hooks := core.NewLifecycleHookManager(1, func(context.Context, *agentsv1alpha1.Sandbox, *agentsv1alpha1.LifecycleAction) (int32, string, string, error) {
		calls++
		return 0, "", "", nil
	}, recorder)
	rateLimiter := core.NewRateLimiter()
	checkpointControl := core.NewCheckpointControl(cli, recorder)
	reconciler := &SandboxReconciler{
		Client:            cli,
		Scheme:            scheme,
		checkpointControl: checkpointControl,
		controls: core.NewSandboxControl(core.SandboxControlArgs{
			Client: cli, Recorder: recorder, RateLimiter: rateLimiter, LifecycleHooks: hooks,
			CheckpointControl: checkpointControl,
			PodControl:        core.NewPodControl(cli, recorder, core.GeneratePodFromSandbox),
		}),
		rateLimiter:    rateLimiter,
		lifecycleHooks: hooks,
		metricsCleanup: &fakeEnqueuer{},
		recorder:       recorder,
	}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: box.Name, Namespace: box.Namespace}}

	_, err := reconciler.Reconcile(t.Context(), req)
	require.NoError(t, err)
	latest := &agentsv1alpha1.Sandbox{}
	require.NoError(t, cli.Get(t.Context(), req.NamespacedName, latest))
	assert.Zero(t, calls)
	assert.Nil(t, sandboxobservation.Condition(&latest.Status, string(agentsv1alpha1.SandboxConditionPrePauseHook)))
}

// A sandbox that another actor already removed must not turn the shutdown
// reconcile into an error: the desired state (object gone) is already met.
func TestDeleteExpiredSandboxIgnoresNotFound(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))

	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "already-gone", Namespace: "default"},
		Spec: agentsv1alpha1.SandboxSpec{
			ShutdownTime: &metav1.Time{Time: time.Now().Add(-time.Minute)},
		},
	}
	cli := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxes"}, obj.GetName())
		},
	}).Build()
	r := &SandboxReconciler{Client: cli, Scheme: scheme}

	require.NoError(t, r.deleteExpiredSandbox(context.Background(), box))
}

func TestAnnotateReconcileSpan(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(recorder),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	tests := []struct {
		name      string
		traced    bool
		operation string
	}{
		{name: "no trace keeps logger and context unchanged"},
		{name: "trace appends traceID once and keeps sandbox key", traced: true},
		{name: "trace appends operation and keeps sandbox key", traced: true, operation: "pause"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "test-sandbox", Namespace: "default", UID: "test-uid"},
				Status: agentsv1alpha1.SandboxStatus{
					Conditions: []metav1.Condition{{
						Type:   string(agentsv1alpha1.SandboxConditionReady),
						Status: metav1.ConditionTrue,
						Reason: "AllReady",
					}},
				},
			}
			ctx := t.Context()
			if tt.traced {
				parentCtx, parentSpan := tp.Tracer("test").Start(ctx, "manager.CreateSandbox")
				if tt.operation != "" {
					parentCtx = tracing.WithTraceOperation(parentCtx, tt.operation)
				}
				box.Annotations = tracing.InjectTraceContext(parentCtx, map[string]string{})
				parentSpan.End()
			}
			spanCtx, span := tracing.StartReconcileSpan(ctx, box)

			var lines []string
			logger := funcr.New(func(_, line string) { lines = append(lines, line) }, funcr.Options{}).
				WithValues("sandbox", klog.KObj(box))
			returnedCtx, returnedLogger := annotateReconcileSpan(spanCtx, logger, box, span)

			returnedLogger.Info("probe")
			line := lines[len(lines)-1]
			assert.Contains(t, line, `"sandbox"=`)
			assert.Contains(t, line, `"name"="test-sandbox"`)
			assert.Contains(t, line, `"namespace"="default"`)

			traceID := tracing.TraceIDFromContext(spanCtx)
			if !tt.traced {
				assert.Empty(t, traceID)
				assert.NotContains(t, line, tracing.TraceIDLogKey)
				assert.Equal(t, spanCtx, returnedCtx)
			} else {
				require.NotEmpty(t, traceID)
				// The sandbox-scoped logger keeps its sandbox key and gains the
				// trace key exactly once.
				assert.Equal(t, 1, strings.Count(line, tracing.TraceIDLogKey))
				assert.Contains(t, line, traceID)
				if tt.operation != "" {
					assert.Contains(t, line, tracing.TraceOperationLogKey)
					assert.Contains(t, line, tt.operation)
				}
				// The returned context carries the same enriched logger for
				// downstream klog.FromContext callers.
				klog.FromContext(returnedCtx).Info("ctx-probe")
				ctxLine := lines[len(lines)-1]
				assert.Contains(t, ctxLine, traceID)
				assert.Contains(t, ctxLine, `"name"="test-sandbox"`)
				assert.Equal(t, 1, strings.Count(ctxLine, tracing.TraceIDLogKey))
			}

			span.End()
			if tt.traced {
				ended := recorder.Ended()
				require.NotEmpty(t, ended)
				var condAttr *attribute.KeyValue
				for i := range ended[len(ended)-1].Attributes() {
					kv := ended[len(ended)-1].Attributes()[i]
					if string(kv.Key) == tracing.AttrConditionPrefix+string(agentsv1alpha1.SandboxConditionReady) {
						condAttr = &kv
						break
					}
				}
				require.NotNil(t, condAttr, "condition attribute must be recorded on the span")
				assert.Equal(t, "True:AllReady", condAttr.Value.AsString())
			}
		})
	}
}
