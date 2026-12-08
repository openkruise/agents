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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/utils"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
)

func recoveryTestSandbox(t *testing.T) *agentsv1alpha1.Sandbox {
	t.Helper()
	now := metav1.Now()
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "recover", Namespace: "default", UID: "sandbox-uid"},
		Spec: agentsv1alpha1.SandboxSpec{
			RestartPolicy: agentsv1alpha1.SandboxRestartPolicyAlways,
			EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test:v1"}}},
			}},
		},
		Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecovering,
			Recovery: &agentsv1alpha1.SandboxRecoveryStatus{PodUID: "old-pod", StartedAt: &now, VolumesRecorded: true}},
	}
	t.Cleanup(func() { ScaleExpectation.DeleteExpectations(GetControllerKey(box)) })
	return box
}

func recoveryTestPod(box *agentsv1alpha1.Sandbox, replacement bool) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: "old-pod",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test:v1"}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"},
	}
	if replacement {
		pod.UID = "new-pod"
		pod.Annotations = map[string]string{recoveryAttemptAnnotation: recoveryAttemptID(&box.Status)}
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	}
	return pod
}

func reserveRecoveryAttempt(box *agentsv1alpha1.Sandbox) {
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	box.Status.Recovery.Attempts, box.Status.Recovery.AttemptReserved = 1, true
	box.Status.Recovery.RetryAfter = &past
}

func TestRecoveryDisabledDuringInitialization(t *testing.T) {
	for _, gateDisabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "Never", true: "gate disabled"}[gateDisabled], func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.SandboxRestartPolicyGate, !gateDisabled)
			box := recoveryTestSandbox(t)
			if !gateDisabled {
				box.Spec.RestartPolicy = agentsv1alpha1.SandboxRestartPolicyNever
			}
			pod := recoveryTestPod(box, true)
			box.Status.Recovery.ReplacementPodUID = pod.UID
			utils.SetSandboxCondition(&box.Status, metav1.Condition{
				Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionFalse,
				Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonPending, LastTransitionTime: metav1.Now(),
			})
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
			initializer := &mockSandboxInitializer{err: fmt.Errorf("runtime unavailable")}
			control := &commonControl{Client: cli, initializer: initializer, syncStatusFromPod: defaultCommonSyncStatusFromPod}
			status := box.Status.DeepCopy()
			args := EnsureFuncArgs{Pod: pod, Box: box, NewStatus: status}
			_, err := control.EnsureSandboxRecovered(t.Context(), args)
			require.NoError(t, err)
			assert.Equal(t, agentsv1alpha1.SandboxRecovering, status.Phase)
			assert.Empty(t, status.PodInfo.PodIP)
			assert.False(t, utils.IsSandboxReady(&agentsv1alpha1.Sandbox{Status: *status}))
			require.NotNil(t, status.Recovery.RetryAfter)
			assert.Equal(t, 1, initializer.called)
			box.Status = *status.DeepCopy()
			_, err = control.EnsureSandboxRecovered(t.Context(), args)
			require.NoError(t, err)
			assert.Equal(t, 1, initializer.called, "disabled policy still respects initialization backoff")
			past := metav1.NewTime(time.Now().Add(-time.Second))
			status.Recovery.RetryAfter = &past
			initializer.err = nil
			_, err = control.EnsureSandboxRecovered(t.Context(), args)
			require.NoError(t, err)
			assert.Equal(t, 2, initializer.called)
			assert.Equal(t, agentsv1alpha1.SandboxRunning, status.Phase)
			assert.True(t, utils.IsSandboxReady(&agentsv1alpha1.Sandbox{Status: *status}))
			assert.Equal(t, pod.Status.PodIP, status.PodInfo.PodIP)
		})
	}
}

func TestEnsureSandboxRecovered(t *testing.T) {
	tests := []struct {
		name                                                                                 string
		mutate                                                                               func(*agentsv1alpha1.Sandbox, **corev1.Pod)
		gateDisabled, initError, createError, wantCreate, wantDelete, wantBlocked, wantRetry bool
		wantPhase                                                                            agentsv1alpha1.SandboxPhase
		wantInit                                                                             int
	}{
		{name: "delete evicted source with UID precondition", wantDelete: true},
		{name: "delete ordinary startup failure", wantDelete: true, mutate: func(_ *agentsv1alpha1.Sandbox, p **corev1.Pod) { (*p).Status.Reason = "Error" }},
		{name: "delete successfully completed source", wantDelete: true, mutate: func(_ *agentsv1alpha1.Sandbox, p **corev1.Pod) { (*p).Status.Phase = corev1.PodSucceeded }},
		{name: "wait for actual deletion", mutate: func(_ *agentsv1alpha1.Sandbox, p **corev1.Pod) {
			now := metav1.Now()
			(*p).DeletionTimestamp = &now
			(*p).Finalizers = []string{"test/hold"}
		}},
		{name: "record initial storage before deletion", mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) { b.Status.Recovery.VolumesRecorded = false }},
		{name: "missing inline template retries without panic", wantRetry: true, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) { b.Spec.Template = nil }},
		{name: "unavailable template reference retries", wantRetry: true, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			b.Spec.Template = nil
			b.Spec.TemplateRef = &agentsv1alpha1.SandboxTemplateRef{Name: "missing"}
		}},
		{name: "reserve attempt without creating", wantRetry: true, mutate: func(_ *agentsv1alpha1.Sandbox, p **corev1.Pod) { *p = nil }},
		{name: "create reserved attempt without source node dependency", wantCreate: true, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) { *p = nil; reserveRecoveryAttempt(b) }},
		{name: "create failure backs off same reservation", createError: true, wantRetry: true, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) { *p = nil; reserveRecoveryAttempt(b) }},
		{name: "restart reload respects persisted backoff", mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) {
			*p = nil
			reserveRecoveryAttempt(b)
			future := metav1.NewTime(time.Now().Add(time.Minute))
			b.Status.Recovery.RetryAfter = &future
		}},
		{name: "record replacement UID before initialization", mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) { *p = recoveryTestPod(b, true) }},
		{name: "publish only after initialization", wantPhase: agentsv1alpha1.SandboxRunning, wantInit: 1, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) {
			*p = recoveryTestPod(b, true)
			b.Status.Recovery.ReplacementPodUID = (*p).UID
		}},
		{name: "initialization failure retries without endpoint", wantInit: 1, initError: true, wantRetry: true, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) {
			*p = recoveryTestPod(b, true)
			b.Status.Recovery.ReplacementPodUID = (*p).UID
		}},
		{name: "failed replacement records next source", mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) {
			*p = recoveryTestPod(b, true)
			(*p).Status.Phase = corev1.PodFailed
			b.Status.Recovery.ReplacementPodUID = (*p).UID
		}},
		{name: "successful replacement records next source", mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) {
			*p = recoveryTestPod(b, true)
			(*p).Status.Phase = corev1.PodSucceeded
		}},
		{name: "unknown replacement blocks", wantBlocked: true, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) { *p = recoveryTestPod(b, true); (*p).Annotations = nil }},
		{name: "foreign owner cannot be deleted", wantBlocked: true, mutate: func(_ *agentsv1alpha1.Sandbox, p **corev1.Pod) { (*p).OwnerReferences[0].UID = "other" }},
		{name: "missing replacement allows another attempt", mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) {
			*p = nil
			b.Status.Recovery.ReplacementPodUID = "lost"
		}},
		{name: "no replacement attempt budget", wantRetry: true, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) { *p = nil; b.Status.Recovery.Attempts = 1000 }},
		{name: "no recovery deadline", wantDelete: true, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			past := metav1.NewTime(time.Now().Add(-24 * time.Hour))
			b.Status.Recovery.StartedAt = &past
		}},
		{name: "feature disabled", gateDisabled: true, wantPhase: agentsv1alpha1.SandboxFailed},
		{name: "feature disabled does not create", gateDisabled: true, wantPhase: agentsv1alpha1.SandboxFailed, mutate: func(_ *agentsv1alpha1.Sandbox, p **corev1.Pod) { *p = nil }},
		{name: "Never disables replacement", wantPhase: agentsv1alpha1.SandboxFailed, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			b.Spec.RestartPolicy = agentsv1alpha1.SandboxRestartPolicyNever
		}},
		{name: "pause deletes terminal source", wantDelete: true, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) { b.Spec.Paused = true }},
		{name: "pause completes without recreating", wantPhase: agentsv1alpha1.SandboxPaused, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) { b.Spec.Paused = true; *p = nil }},
		{name: "live replacement uses regular pause handler", wantPhase: agentsv1alpha1.SandboxPaused, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) { b.Spec.Paused = true; *p = recoveryTestPod(b, true) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.SandboxRestartPolicyGate, !tt.gateDisabled)
			box := recoveryTestSandbox(t)
			pod := recoveryTestPod(box, false)
			if tt.mutate != nil {
				tt.mutate(box, &pod)
			}
			var objects []client.Object
			if pod != nil {
				objects = append(objects, pod)
			}
			deletes := 0
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if tt.createError {
						return fmt.Errorf("apiserver unavailable")
					}
					return c.Create(ctx, obj, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					options := &client.DeleteOptions{}
					options.ApplyOptions(opts)
					require.NotNil(t, options.Preconditions)
					require.NotNil(t, options.Preconditions.UID)
					assert.Equal(t, pod.UID, *options.Preconditions.UID)
					assert.Nil(t, options.GracePeriodSeconds, "must not force delete")
					deletes++
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			initializer := &mockSandboxInitializer{}
			if tt.initError {
				initializer.err = fmt.Errorf("runtime unavailable")
			}
			control := &commonControl{Client: cli, podControl: NewPodControl(cli, record.NewFakeRecorder(20), GeneratePodFromSandbox), initializer: initializer, syncStatusFromPod: defaultCommonSyncStatusFromPod}
			status := box.Status.DeepCopy()
			status.PodInfo.PodIP, status.SandboxIp = "10.0.0.1", "10.0.0.1"
			_, err := control.EnsureSandboxRecovered(t.Context(), EnsureFuncArgs{Pod: pod, Box: box, NewStatus: status})
			require.NoError(t, err)
			wantPhase := tt.wantPhase
			if wantPhase == "" {
				wantPhase = agentsv1alpha1.SandboxRecovering
			}
			assert.Equal(t, wantPhase, status.Phase)
			assert.Equal(t, tt.wantDelete, deletes > 0)
			assert.Equal(t, tt.wantInit, initializer.called)
			if wantPhase == agentsv1alpha1.SandboxRunning {
				assert.Equal(t, "10.0.0.2", status.PodInfo.PodIP)
				assert.Equal(t, "10.0.0.2", initializer.initializedStatus.PodInfo.PodIP)
			} else {
				assert.Empty(t, status.PodInfo.PodIP)
				assert.Empty(t, status.SandboxIp)
				assert.False(t, utils.IsSandboxReady(&agentsv1alpha1.Sandbox{Status: *status}))
			}
			blocked := utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionRestartBlocked))
			assert.Equal(t, tt.wantBlocked, blocked != nil && blocked.Status == metav1.ConditionTrue)
			if tt.wantRetry {
				require.NotNil(t, status.Recovery.RetryAfter)
				assert.True(t, status.Recovery.RetryAfter.After(time.Now()))
			}
			if tt.wantCreate {
				created := &corev1.Pod{}
				require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), created))
				assert.Equal(t, recoveryAttemptID(status), created.Annotations[recoveryAttemptAnnotation])
				// Replaying a persisted reservation against a delayed cache must not consume another generation.
				_, err = control.EnsureSandboxRecovered(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status})
				require.NoError(t, err)
				assert.EqualValues(t, 1, status.Recovery.Attempts)
			} else if pod == nil {
				assert.True(t, apierrors.IsNotFound(cli.Get(t.Context(), client.ObjectKeyFromObject(box), &corev1.Pod{})))
			}
			if tt.createError {
				assert.EqualValues(t, 1, status.Recovery.Attempts)
			}
		})
	}
}

func TestRecoveryVolumes(t *testing.T) {
	tests := []struct {
		name                                string
		mutate                              func(*corev1.PersistentVolumeClaim, *corev1.PersistentVolume)
		missing, wantError, unboundBaseline bool
	}{
		{name: "original binding"},
		{name: "missing original PVC", missing: true, wantError: true},
		{name: "same name replacement PVC", wantError: true, mutate: func(p *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) {
			p.UID = "replacement"
			v.Spec.ClaimRef.UID = p.UID
		}},
		{name: "same name replacement PV", wantError: true, mutate: func(_ *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) { v.UID = "replacement" }},
		{name: "wrong PVC owner", wantError: true, mutate: func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) { p.OwnerReferences[0].UID = "other" }},
		{name: "binding observed before phase update", mutate: func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
			p.Status.Phase = corev1.ClaimPending
		}},
		{name: "WaitForFirstConsumer before binding", unboundBaseline: true, mutate: func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
			p.Spec.VolumeName = ""
			p.Status.Phase = corev1.ClaimPending
		}},
		{name: "WaitForFirstConsumer binding pins PV", unboundBaseline: true},
		{name: "previously bound PVC loses binding", wantError: true, mutate: func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) { p.Spec.VolumeName = "" }},
		{name: "PV rebound", wantError: true, mutate: func(_ *corev1.PersistentVolumeClaim, v *corev1.PersistentVolume) { v.Spec.ClaimRef.UID = "other" }},
		{name: "PVC deleting", wantError: true, mutate: func(p *corev1.PersistentVolumeClaim, _ *corev1.PersistentVolume) {
			now := metav1.Now()
			p.DeletionTimestamp = &now
			p.Finalizers = []string{"test/hold"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := recoveryTestSandbox(t)
			box.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
			box.Status.Recovery.Volumes = []agentsv1alpha1.SandboxRecoveryVolume{{Name: "data-recover", UID: "pvc-uid", VolumeName: "pv", VolumeUID: "pv-uid"}}
			if tt.unboundBaseline {
				box.Status.Recovery.Volumes[0].VolumeName, box.Status.Recovery.Volumes[0].VolumeUID = "", ""
			}
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-recover", Namespace: box.Namespace, UID: "pvc-uid", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv"}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
			pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv", UID: "pv-uid"}, Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Name: pvc.Name, Namespace: pvc.Namespace, UID: pvc.UID}}}
			if tt.mutate != nil {
				tt.mutate(pvc, pv)
			}
			objects := []client.Object{pv}
			if !tt.missing {
				objects = append(objects, pvc)
			}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			volumes, err := RecoveryVolumes(t.Context(), cli, box)
			if tt.wantError {
				require.Error(t, err)
				RecoveryError(&box.Status, err)
				condition := utils.GetSandboxCondition(&box.Status, string(agentsv1alpha1.SandboxConditionRestartBlocked))
				require.NotNil(t, condition)
				assert.Equal(t, metav1.ConditionTrue, condition.Status)
				assert.Equal(t, agentsv1alpha1.SandboxRecovering, box.Status.Phase)
			} else {
				require.NoError(t, err)
				require.Len(t, volumes, 1)
				assert.Equal(t, pvc.UID, volumes[0].UID)
				assert.Equal(t, pvc.Spec.VolumeName, volumes[0].VolumeName)
			}
		})
	}
}

func TestRecoveryBackoffPersistsAndCaps(t *testing.T) {
	status := recoveryTestSandbox(t).Status
	for i := 0; i < 20; i++ {
		delay := RetryRecovery(&status, "retryable failure")
		assert.Equal(t, min(10*time.Second*time.Duration(1<<min(i, 5)), 5*time.Minute), delay)
		require.NotNil(t, status.Recovery.RetryAfter)
		assert.Equal(t, agentsv1alpha1.SandboxRecovering, status.Phase)
		// A fresh reconciliation resumes from the persisted status rather than process memory.
		status = *status.DeepCopy()
	}
	assert.EqualValues(t, 6, status.Recovery.RetryCount)
}
