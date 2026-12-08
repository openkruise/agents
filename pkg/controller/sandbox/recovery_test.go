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

package sandbox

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
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/utils"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
)

func TestReconcilePodRestart(t *testing.T) {
	tests := []struct {
		name            string
		mutate          func(*agentsv1alpha1.Sandbox, **corev1.Pod)
		gateDisabled    bool
		failStatusWrite bool
		wantPhase       agentsv1alpha1.SandboxPhase
		wantDeleted     bool
	}{
		{name: "opted in eviction records intent", wantPhase: agentsv1alpha1.SandboxRecovering},
		{name: "cold restart clears unfinished resume hook", wantPhase: agentsv1alpha1.SandboxRecovering, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			utils.SetSandboxCondition(&b.Status, metav1.Condition{
				Type: string(agentsv1alpha1.SandboxConditionPostResumeHook), Status: metav1.ConditionFalse,
				Reason: agentsv1alpha1.SandboxLifecycleHookReasonPending, LastTransitionTime: metav1.Now(),
			})
		}},
		{name: "feature disabled keeps terminal semantics", gateDisabled: true, wantPhase: agentsv1alpha1.SandboxFailed},
		{name: "omitted policy keeps terminal semantics", wantPhase: agentsv1alpha1.SandboxFailed, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) { b.Spec.RestartPolicy = "" }},
		{name: "Never keeps terminal semantics", wantPhase: agentsv1alpha1.SandboxFailed, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			b.Spec.RestartPolicy = agentsv1alpha1.SandboxRestartPolicyNever
		}},
		{name: "ordinary application failure", wantPhase: agentsv1alpha1.SandboxRecovering, mutate: func(_ *agentsv1alpha1.Sandbox, p **corev1.Pod) { (*p).Status.Reason = "Error" }},
		{name: "completed workload", wantPhase: agentsv1alpha1.SandboxRecovering, mutate: func(_ *agentsv1alpha1.Sandbox, p **corev1.Pod) { (*p).Status.Phase = corev1.PodSucceeded }},
		{name: "Never preserves successful completion", wantPhase: agentsv1alpha1.SandboxSucceeded, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) {
			b.Spec.RestartPolicy = agentsv1alpha1.SandboxRestartPolicyNever
			(*p).Status.Phase = corev1.PodSucceeded
		}},
		{name: "Pod missing is not eviction", wantPhase: agentsv1alpha1.SandboxFailed, mutate: func(_ *agentsv1alpha1.Sandbox, p **corev1.Pod) { *p = nil }},
		{name: "first startup failure without healthy baseline", wantPhase: agentsv1alpha1.SandboxRecovering, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) {
			b.Status.Phase = agentsv1alpha1.SandboxPending
			b.Status.Recovery = nil
			(*p).Spec.NodeName = ""
			(*p).Status.Reason = "UnexpectedAdmissionError"
		}},
		{name: "first startup completion without healthy baseline", wantPhase: agentsv1alpha1.SandboxRecovering, mutate: func(b *agentsv1alpha1.Sandbox, p **corev1.Pod) {
			b.Status.Phase = ""
			b.Status.Recovery = nil
			(*p).Status.Phase = corev1.PodSucceeded
		}},
		{name: "Always restarts existing Failed instance", wantPhase: agentsv1alpha1.SandboxRecovering, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) { b.Status.Phase = agentsv1alpha1.SandboxFailed }},
		{name: "paused instance does not restart", wantPhase: agentsv1alpha1.SandboxFailed, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) { b.Spec.Paused = true }},
		{name: "unclaimed pool startup failure restarts", wantPhase: agentsv1alpha1.SandboxRecovering, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			b.OwnerReferences = []metav1.OwnerReference{{APIVersion: agentsv1alpha1.SandboxSetControllerKind.GroupVersion().String(), Kind: "SandboxSet", Name: "pool", UID: "pool-uid", Controller: ptr.To(true)}}
		}},
		{name: "Failed with due pause retains terminal state", wantPhase: agentsv1alpha1.SandboxFailed, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			b.Status.Phase = agentsv1alpha1.SandboxFailed
			past := metav1.NewTime(time.Now().Add(-time.Minute))
			b.Spec.PauseTime = &past
		}},
		{name: "Failed with recovery policy still expires", wantDeleted: true, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			b.Status.Phase = agentsv1alpha1.SandboxFailed
			past := metav1.NewTime(time.Now().Add(-time.Minute))
			b.Spec.ShutdownTime = &past
		}},
		{name: "foreign Pod owner", wantPhase: agentsv1alpha1.SandboxFailed, mutate: func(_ *agentsv1alpha1.Sandbox, p **corev1.Pod) { (*p).OwnerReferences[0].UID = "other" }},
		{name: "current desired template is used", wantPhase: agentsv1alpha1.SandboxRecovering, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) { b.Spec.Template.Spec.Containers[0].Image = "test:v2" }},
		{name: "failed intent write never deletes the Pod", failStatusWrite: true, wantPhase: agentsv1alpha1.SandboxRunning},
		{name: "shutdown wins over eviction", wantDeleted: true, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			past := metav1.NewTime(time.Now().Add(-time.Minute))
			b.Spec.ShutdownTime = &past
		}},
		{name: "shutdown interrupts persisted restart backoff", wantDeleted: true, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			b.Status.Phase = agentsv1alpha1.SandboxRecovering
			past, future := metav1.NewTime(time.Now().Add(-time.Minute)), metav1.NewTime(time.Now().Add(time.Hour))
			b.Spec.ShutdownTime = &past
			b.Status.Recovery.StartedAt, b.Status.Recovery.RetryAfter = &past, &future
		}},
		{name: "recycle of released instance wins over eviction", wantDeleted: true, mutate: func(b *agentsv1alpha1.Sandbox, _ **corev1.Pod) {
			b.Annotations = map[string]string{
				agentsv1alpha1.AnnotationCleanup:        agentsv1alpha1.True,
				agentsv1alpha1.AnnotationCleanupEnabled: agentsv1alpha1.True,
			}
			b.Labels = map[string]string{agentsv1alpha1.LabelSandboxPool: "pool"}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.SandboxRestartPolicyGate, !tt.gateDisabled)
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "recover", Namespace: "default", UID: "sandbox-uid"},
				Spec:       agentsv1alpha1.SandboxSpec{RestartPolicy: agentsv1alpha1.SandboxRestartPolicyAlways, EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test:v1"}}}}}},
				Status:     agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning, PodInfo: agentsv1alpha1.PodInfo{PodIP: "10.0.0.1", PodUID: "old-pod"}, Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: "PodReady", LastTransitionTime: metav1.Now()}}},
			}
			box.Status.Recovery = &agentsv1alpha1.SandboxRecoveryStatus{PodUID: "old-pod", VolumesRecorded: true}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: "old-pod", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}}, Spec: corev1.PodSpec{NodeName: "node"}, Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "Evicted"}}
			if tt.mutate != nil {
				tt.mutate(box, &pod)
			}
			t.Cleanup(func() {
				core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
				core.ResourceVersionExpectations.Delete(box)
			})
			objects := []client.Object{box}
			if isRecycleTriggered(box) {
				objects = append(objects, &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool", Namespace: box.Namespace}})
			}
			if pod != nil {
				objects = append(objects, pod)
			}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if tt.failStatusWrite {
						return fmt.Errorf("status unavailable")
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			recorder := record.NewFakeRecorder(20)
			r := &SandboxReconciler{Client: cli, Scheme: scheme, recorder: recorder,
				lifecycleHooks: core.NewLifecycleHookManager(1, nil, recorder),
				controls:       core.NewSandboxControl(core.SandboxControlArgs{Client: cli, Recorder: recorder})}
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)})
			if tt.failStatusWrite {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			got := &agentsv1alpha1.Sandbox{}
			err = cli.Get(t.Context(), client.ObjectKeyFromObject(box), got)
			if tt.wantDeleted {
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantPhase, got.Status.Phase)
			if !tt.failStatusWrite {
				assert.False(t, utils.IsSandboxReady(got))
				assert.Empty(t, got.Status.PodInfo.PodIP)
			}
			if pod != nil {
				require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(pod), &corev1.Pod{}), "intent write must precede deletion")
			}
			if got.Status.Phase == agentsv1alpha1.SandboxRecovering {
				require.NotNil(t, got.Status.Recovery.StartedAt)
				assert.Zero(t, got.Status.Recovery.Attempts)
				assert.Nil(t, utils.GetSandboxCondition(&got.Status, string(agentsv1alpha1.SandboxConditionPostResumeHook)))
			}
		})
	}
}

func TestRecoveryDoesNotReprovisionMissingPVC(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.SandboxRestartPolicyGate, true)
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
	now := metav1.Now()
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-volume", Namespace: "default", UID: "sandbox-uid"},
		Spec:       agentsv1alpha1.SandboxSpec{RestartPolicy: agentsv1alpha1.SandboxRestartPolicyAlways, EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{}, VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}}},
		Status:     agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRecovering, Recovery: &agentsv1alpha1.SandboxRecoveryStatus{PodUID: "old", VolumesRecorded: true, StartedAt: &now, Volumes: []agentsv1alpha1.SandboxRecoveryVolume{{Name: "data-missing-volume", UID: "original", VolumeName: "pv", VolumeUID: "pv-uid"}}}},
	}
	t.Cleanup(func() {
		core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
		core.ResourceVersionExpectations.Delete(box)
	})
	cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(box).Build()
	recorder := record.NewFakeRecorder(20)
	r := &SandboxReconciler{Client: cli, Scheme: scheme, recorder: recorder, controls: core.NewSandboxControl(core.SandboxControlArgs{Client: cli, Recorder: recorder})}
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)})
	require.NoError(t, err)
	assert.Positive(t, result.RequeueAfter)
	require.True(t, apierrors.IsNotFound(cli.Get(t.Context(), client.ObjectKey{Namespace: box.Namespace, Name: "data-missing-volume"}, &corev1.PersistentVolumeClaim{})))
	require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), box))
	assert.Equal(t, agentsv1alpha1.SandboxRecovering, box.Status.Phase)
	assert.Contains(t, box.Status.Message, "original PVC")
	condition := utils.GetSandboxCondition(&box.Status, string(agentsv1alpha1.SandboxConditionRestartBlocked))
	require.NotNil(t, condition)
	assert.Equal(t, metav1.ConditionTrue, condition.Status)
	// The informer can later observe the original objects without adopting new identities.
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data-missing-volume", Namespace: box.Namespace, UID: "original",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv"}}
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv", UID: "pv-uid"}, Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Name: pvc.Name, Namespace: pvc.Namespace, UID: pvc.UID}}}
	require.NoError(t, cli.Create(t.Context(), pvc))
	require.NoError(t, cli.Create(t.Context(), pv))
	_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)})
	require.NoError(t, err)
	require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), box))
	assert.Nil(t, utils.GetSandboxCondition(&box.Status, string(agentsv1alpha1.SandboxConditionRestartBlocked)))
	assert.EqualValues(t, 1, box.Status.Recovery.Attempts)
	assert.Equal(t, pvc.UID, box.Status.Recovery.Volumes[0].UID)
}

func TestRecoveryStatusPatch(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale=%t", stale), func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			now := metav1.Now()
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "patch", Namespace: "default", UID: "sandbox-uid"},
				Status: agentsv1alpha1.SandboxStatus{
					Phase: agentsv1alpha1.SandboxRecovering, SandboxIp: "10.0.0.1",
					PodInfo:  agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
					Recovery: &agentsv1alpha1.SandboxRecoveryStatus{StartedAt: &now, RetryAfter: &now, ReplacementPodUID: "replacement", Attempts: 1},
				},
			}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(box).WithObjects(box).Build()
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), box))
			t.Cleanup(func() { core.ResourceVersionExpectations.Delete(box) })
			if stale {
				concurrent := box.DeepCopy()
				concurrent.Spec.Paused = true
				require.NoError(t, cli.Update(t.Context(), concurrent))
			}
			status := box.Status.DeepCopy()
			status.Phase = agentsv1alpha1.SandboxRunning
			status.SandboxIp, status.PodInfo.PodIP = "", ""
			status.Recovery.StartedAt, status.Recovery.RetryAfter = nil, nil
			status.Recovery.ReplacementPodUID = ""
			r := &SandboxReconciler{Client: cli}
			err := r.updateSandboxStatus(t.Context(), *status, box)
			got := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), got))
			if stale {
				require.True(t, apierrors.IsConflict(err), "stale recovery must not publish readiness")
				assert.Equal(t, agentsv1alpha1.SandboxRecovering, got.Status.Phase)
				assert.NotNil(t, got.Status.Recovery.StartedAt)
				assert.True(t, got.Spec.Paused)
			} else {
				require.NoError(t, err)
				assert.Equal(t, agentsv1alpha1.SandboxRunning, got.Status.Phase)
				assert.Empty(t, got.Status.SandboxIp)
				assert.Empty(t, got.Status.PodInfo.PodIP)
				assert.Nil(t, got.Status.Recovery.StartedAt)
				assert.Nil(t, got.Status.Recovery.RetryAfter)
				assert.Empty(t, got.Status.Recovery.ReplacementPodUID)
				assert.EqualValues(t, 1, got.Status.Recovery.Attempts)
			}
		})
	}
}

func TestRecoveryBackoffHealthyInterval(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.SandboxRestartPolicyGate, true)
	for _, tt := range []struct {
		name           string
		healthyFor     time.Duration
		ready          bool
		wantRetryCount int32
	}{
		{name: "brief readiness retains backoff", healthyFor: time.Second, ready: true, wantRetryCount: 2},
		{name: "sustained readiness resets backoff", healthyFor: 11 * time.Minute, ready: true},
		{name: "unready breaks healthy interval", healthyFor: 11 * time.Minute, wantRetryCount: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "budget", Namespace: "default", UID: "sandbox-uid"},
				Spec: agentsv1alpha1.SandboxSpec{
					PauseStrategy:           &agentsv1alpha1.PauseStrategy{Type: agentsv1alpha1.PauseStrategyStop},
					RestartPolicy:           agentsv1alpha1.SandboxRestartPolicyAlways,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{}},
				},
				Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxRunning},
			}
			since := metav1.NewTime(time.Now().Add(-tt.healthyFor))
			box.Status.Recovery = &agentsv1alpha1.SandboxRecoveryStatus{PodUID: "pod", RetryCount: 2, VolumesRecorded: true, HealthySince: &since}
			ready := metav1.ConditionFalse
			if tt.ready {
				ready = metav1.ConditionTrue
			}
			utils.SetSandboxCondition(&box.Status, metav1.Condition{Type: string(agentsv1alpha1.SandboxConditionReady), Status: ready, Reason: "Test", LastTransitionTime: metav1.Now()})
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{UID: "pod", OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "test:v1"}}},
				Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "main", ImageID: "test@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}},
			}
			r := &SandboxReconciler{Client: fake.NewClientBuilder().Build()}
			status := box.Status.DeepCopy()
			wait, err := r.recordRecoveryBaseline(t.Context(), core.EnsureFuncArgs{Box: box, Pod: pod, NewStatus: status})
			require.NoError(t, err)
			assert.Equal(t, tt.wantRetryCount, status.Recovery.RetryCount)
			if !tt.ready {
				assert.Nil(t, status.Recovery.HealthySince)
			} else if tt.wantRetryCount > 0 {
				assert.Positive(t, wait)
			}
		})
	}
}

func TestRestartBeforeFirstSuccessfulStartup(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodFailed, corev1.PodSucceeded} {
		t.Run(string(phase), func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.SandboxRestartPolicyGate, true)
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			box := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Name: "startup", Namespace: "default", UID: "same-sandbox"},
				Spec: agentsv1alpha1.SandboxSpec{RestartPolicy: agentsv1alpha1.SandboxRestartPolicyAlways,
					EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "main", Image: "test:v1"}},
						Volumes:    []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "original"}}}},
					}}}},
				Status: agentsv1alpha1.SandboxStatus{Phase: agentsv1alpha1.SandboxPending},
			}
			oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: box.Name, Namespace: box.Namespace, UID: "first-pod",
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}},
				Status: corev1.PodStatus{Phase: phase, Reason: "StartupFailure"}}
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "original", Namespace: box.Namespace, UID: "same-pvc"}, Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending}}
			created := 0
			cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(box).WithObjects(box, oldPod, pvc).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if pod, ok := obj.(*corev1.Pod); ok {
						persisted := &agentsv1alpha1.Sandbox{}
						require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(box), persisted))
						require.True(t, persisted.Status.Recovery.AttemptReserved, "create must follow durable reservation")
						require.Equal(t, pvc.UID, persisted.Status.Recovery.Volumes[0].UID)
						created++
						pod.UID = "replacement-pod"
					}
					return c.Create(ctx, obj, opts...)
				},
			}).Build()
			step := func() {
				// Simulate a restarted controller reading persisted objects each time.
				core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
				core.ResourceVersionExpectations.Delete(box)
				recorder := record.NewFakeRecorder(20)
				r := &SandboxReconciler{Client: cli, Scheme: scheme, recorder: recorder,
					controls: core.NewSandboxControl(core.SandboxControlArgs{Client: cli, APIReader: cli, Recorder: recorder,
						PodControl: core.NewPodControl(cli, recorder, core.GeneratePodFromSandbox)})}
				_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)})
				require.NoError(t, err)
				require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), box))
			}
			t.Cleanup(func() {
				core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
				core.ResourceVersionExpectations.Delete(box)
			})
			step() // Persist restart intent.
			require.Equal(t, agentsv1alpha1.SandboxRecovering, box.Status.Phase)
			step() // Pin the still-unbound PVC before deleting the first Pod.
			require.True(t, box.Status.Recovery.VolumesRecorded)
			require.Empty(t, box.Status.Recovery.Volumes[0].VolumeUID)
			step() // Delete the terminal Pod.
			require.True(t, apierrors.IsNotFound(cli.Get(t.Context(), client.ObjectKeyFromObject(oldPod), &corev1.Pod{})))
			step() // Reserve and back off.
			require.EqualValues(t, 1, box.Status.Recovery.Attempts)
			step() // Another controller restart must preserve the wait and reservation.
			require.Zero(t, created)
			require.EqualValues(t, 1, box.Status.Recovery.Attempts)
			past := metav1.NewTime(time.Now().Add(-time.Minute))
			box.Status.Recovery.RetryAfter = &past
			require.NoError(t, cli.Status().Update(t.Context(), box))
			step()
			require.Equal(t, 1, created)
			require.False(t, utils.IsSandboxReady(box))
			pod := &corev1.Pod{}
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(oldPod), pod))
			require.Equal(t, "replacement-pod", string(pod.UID))
			pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.2", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
			require.NoError(t, cli.Status().Update(t.Context(), pod))
			// Binding can happen after scheduling with WaitForFirstConsumer.
			pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "original-pv", UID: "same-pv"}, Spec: corev1.PersistentVolumeSpec{ClaimRef: &corev1.ObjectReference{Name: pvc.Name, Namespace: pvc.Namespace, UID: pvc.UID}}}
			require.NoError(t, cli.Create(t.Context(), pv))
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(pvc), pvc))
			pvc.Spec.VolumeName = pv.Name
			require.NoError(t, cli.Update(t.Context(), pvc))
			for i := 0; i < 4 && !utils.IsSandboxReady(box); i++ {
				step()
			}
			require.True(t, utils.IsSandboxReady(box))
			assert.Equal(t, agentsv1alpha1.SandboxRunning, box.Status.Phase)
			assert.Equal(t, "same-sandbox", string(box.UID))
			assert.Equal(t, "10.0.0.2", box.Status.PodInfo.PodIP)
			assert.Equal(t, pvc.UID, box.Status.Recovery.Volumes[0].UID)
			assert.Equal(t, pv.UID, box.Status.Recovery.Volumes[0].VolumeUID)
			assert.Nil(t, box.Status.Recovery.RetryAfter)
			assert.Nil(t, box.Status.Recovery.StartedAt)
			assert.EqualValues(t, 1, box.Status.Recovery.Attempts)
		})
	}
}

func TestRestartStorageRecordedBeforeInitialPod(t *testing.T) {
	for _, failWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("failBaselineWrite=%t", failWrite), func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.SandboxRestartPolicyGate, true)
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, agentsv1alpha1.AddToScheme(scheme))
			box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Name: "initial", Namespace: "default", UID: "sandbox"},
				Spec: agentsv1alpha1.SandboxSpec{RestartPolicy: agentsv1alpha1.SandboxRestartPolicyAlways, EmbeddedSandboxTemplate: agentsv1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "main", Image: "test:v1"}},
					Volumes:    []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "existing"}}}},
				}}}}}
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "existing", Namespace: box.Namespace, UID: "original-pvc"}}
			cli := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(box).WithObjects(box, pvc).WithInterceptorFuncs(interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if failWrite {
						return fmt.Errorf("baseline write failed")
					}
					return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			}).Build()
			recorder := record.NewFakeRecorder(20)
			r := &SandboxReconciler{Client: cli, Scheme: scheme, recorder: recorder,
				controls: core.NewSandboxControl(core.SandboxControlArgs{Client: cli, Recorder: recorder, PodControl: core.NewPodControl(cli, recorder, core.GeneratePodFromSandbox)})}
			t.Cleanup(func() {
				core.ScaleExpectation.DeleteExpectations(utils.GetControllerKey(box))
				core.ResourceVersionExpectations.Delete(box)
			})
			_, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)})
			assert.Equal(t, failWrite, err != nil)
			require.True(t, apierrors.IsNotFound(cli.Get(t.Context(), client.ObjectKeyFromObject(box), &corev1.Pod{})))
			if failWrite {
				return
			}
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), box))
			require.True(t, box.Status.Recovery.VolumesRecorded)
			require.Equal(t, pvc.UID, box.Status.Recovery.Volumes[0].UID)
			_, err = r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(box)})
			require.NoError(t, err)
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), &corev1.Pod{}))
		})
	}
}
