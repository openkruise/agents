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

package claim

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/revision"
	"github.com/openkruise/agents/pkg/utils"
)

func reclaimTestClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.Sandbox{}).Build()
}

func reclaimCandidate(receiver *v1alpha1.Sandbox) (*v1alpha1.Sandbox, *corev1.Pod) {
	pool := &v1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: receiver.Labels[v1alpha1.LabelSandboxPool], UID: "sbs-uid"}}
	donor := &v1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name: "donor", Namespace: receiver.Namespace, UID: "donor-uid", CreationTimestamp: metav1.Now(),
		Labels:          map[string]string{v1alpha1.LabelSandboxPool: pool.Name},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, v1alpha1.SandboxSetControllerKind)},
	}}
	donor.Spec.Runtimes = slices.Clone(receiver.Spec.Runtimes)
	donor.Spec.Template = receiver.Spec.Template.DeepCopy()
	donor.Status.Phase = v1alpha1.SandboxRunning
	donor.Status.UpdateRevision, _ = revision.HashPodTemplate(donor.Spec.Template)
	donor.Status.PodInfo = v1alpha1.PodInfo{Name: "donor-pod", PodIP: "10.0.0.1"}
	donor.Status.Conditions = []metav1.Condition{{
		Type: string(v1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue,
		Reason: "Ready", LastTransitionTime: metav1.Now(),
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: donor.Status.PodInfo.Name, Namespace: donor.Namespace,
		Labels:          map[string]string{v1alpha1.PodLabelTemplateHash: donor.Status.UpdateRevision},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(donor, v1alpha1.SandboxControllerKind)},
	}}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	return donor, pod
}

func reclaimReceiver() *v1alpha1.Sandbox {
	return &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name: "my-box", Namespace: "default", UID: "my-box-uid",
			Labels: map[string]string{v1alpha1.LabelSandboxPool: "pool-a"},
		},
		Spec: v1alpha1.SandboxSpec{
			Runtimes: []v1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}},
			EmbeddedSandboxTemplate: v1alpha1.EmbeddedSandboxTemplate{Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}}},
			}},
		},
	}
}

func TestPickForReclaim(t *testing.T) {
	t.Run("locks the donor and returns its pod", func(t *testing.T) {
		receiver := reclaimReceiver()
		donor, pod := reclaimCandidate(receiver)
		donor.Annotations = map[string]string{"example.com/keep": "original"}
		cli := reclaimTestClient(t, donor, pod)
		pickCache := &sync.Map{}
		prepared := false
		request := ReclaimPickOptions{Receiver: receiver}
		request.BeforeLock = func(ctx context.Context, picked *ReclaimPickResult) error {
			current := &v1alpha1.Sandbox{}
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(picked.Donor), current))
			require.Empty(t, current.Annotations[v1alpha1.AnnotationLock])
			require.Equal(t, pod.Name, picked.Pod.Name)
			prepared = true
			return nil
		}
		res, err := PickForReclaim(t.Context(), request, pickCache, cli)
		require.NoError(t, err)
		require.True(t, prepared)
		require.Equal(t, pod.Name, res.Pod.Name)
		_, loaded := pickCache.Load(getPickKey(donor))
		require.False(t, loaded)

		locked := &v1alpha1.Sandbox{}
		require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(donor), locked))
		require.Equal(t, string(receiver.UID), locked.Annotations[v1alpha1.AnnotationLock])
		require.Equal(t, receiver.Name, locked.Annotations[v1alpha1.AnnotationOwner])
		require.Equal(t, receiver.Name, locked.Annotations[v1alpha1.AnnotationReclaimDonorOf])

		released, err := UnlockReclaimDonor(t.Context(), cli, locked)
		require.NoError(t, err)
		require.True(t, released)
		unlocked := &v1alpha1.Sandbox{}
		require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(donor), unlocked))
		require.Equal(t, donor.Annotations, unlocked.Annotations)
	})

	t.Run("cancellation during selection is not a stock shortage", func(t *testing.T) {
		receiver := reclaimReceiver()
		donor, pod := reclaimCandidate(receiver)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		cli := interceptor.NewClient(reclaimTestClient(t, donor, pod), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				defer cancel()
				return c.Get(ctx, key, obj, opts...)
			},
		})
		_, err := PickForReclaim(ctx, ReclaimPickOptions{Receiver: receiver}, &sync.Map{}, cli)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, ErrNoReclaimCandidate)
	})
}

func TestRuntimeConfigsEqual(t *testing.T) {
	csi := []v1alpha1.RuntimeConfig{{Name: "csi"}}
	both := []v1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}
	proxy := []v1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "traffic-proxy"}}
	for _, tt := range []struct {
		name string
		a, b []v1alpha1.RuntimeConfig
		want bool
	}{
		{"both empty", nil, nil, true},
		{"same order", csi, csi, true},
		{"different order", both, []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "csi"}}, true},
		{"missing sidecar", both, both[1:], false},
		{"extra sidecar", csi, proxy, false},
		{"same size different name", both, proxy, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, runtimeConfigsEqual(tt.a, tt.b))
		})
	}
}

// Exercise both the candidate reason and the result visible to the caller.
func TestCheckReclaimCandidate(t *testing.T) {
	receiver := reclaimReceiver()
	receiver.Status.UpdateRevision, _ = revision.HashPodTemplate(receiver.Spec.Template)
	opts := ReclaimPickOptions{Receiver: receiver}
	for _, tt := range []struct {
		name   string
		reason string
		change func(*v1alpha1.Sandbox, *corev1.Pod)
	}{
		{"different receiver revision", "", func(donor *v1alpha1.Sandbox, pod *corev1.Pod) {
			donor.Spec.Template.Spec.Containers[0].Image = "app:v2"
			donor.Status.UpdateRevision, _ = revision.HashPodTemplate(donor.Spec.Template)
			pod.Labels[v1alpha1.PodLabelTemplateHash] = donor.Status.UpdateRevision
		}},
		{"missing donor template", ReclaimRejectRevisionMismatch, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Spec.Template = nil
		}},
		{"donor update pending", ReclaimRejectRevisionMismatch, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Generation++
		}},
		{"probe updates disabled", ReclaimRejectProbesMismatch, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Spec.Probes = []v1alpha1.Probe{{Name: "idle"}}
			donor.Status.NodeName = "worker"
		}},
		{"runtime TLS mismatch", ReclaimRejectRuntimesMismatch, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			metav1.SetMetaDataAnnotation(&donor.ObjectMeta, v1alpha1.AnnotationRuntimeTLSPort, "49984")
		}},
		{"Pod does not match its own donor", ReclaimRejectRevisionMismatch, func(_ *v1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Labels[v1alpha1.PodLabelTemplateHash] = "stale"
		}},
		{"missing template hash", ReclaimRejectMissingTemplateHash, func(_ *v1alpha1.Sandbox, pod *corev1.Pod) {
			delete(pod.Labels, v1alpha1.PodLabelTemplateHash)
		}},
		{"missing creation timestamp", ReclaimRejectPrecheckFailed, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.CreationTimestamp = metav1.Time{}
		}},
		{"donor generates a PVC", ReclaimRejectPVCVolumes, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
		}},
		{"Pod has a PVC", ReclaimRejectPVCVolumes, func(_ *v1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Spec.Volumes = []corev1.Volume{{
				Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}},
			}}
		}},
		{"locked by another claimer", ReclaimRejectLocked, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			utils.LockSandbox(donor, "other-lock", "other-user")
		}},
		{"already claimed", ReclaimRejectClaimed, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Labels[v1alpha1.LabelSandboxIsClaimed] = v1alpha1.True
		}},
		{"not available", ReclaimRejectNotAvailable, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Status.Conditions = nil
		}},
		{"mislabeled member of another pool", ReclaimRejectNotAvailable, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.OwnerReferences[0].Name = "pool-b"
		}},
		{"different sidecars", ReclaimRejectRuntimesMismatch, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Spec.Runtimes = []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}}
		}},
		{"pool now requires approval", ReclaimRejectApprovalRequired, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Labels[v1alpha1.AnnotationExternalSandboxWebhook] = "true"
		}},
		{"bound Pod is missing", ReclaimRejectNotRunning, func(donor *v1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Status.PodInfo.Name = "missing"
		}},
		{"no PodReady observation", ReclaimRejectNotAvailable, func(_ *v1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Status.Conditions = nil
		}},
		{"PodReady unknown", ReclaimRejectNotAvailable, func(_ *v1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Status.Conditions[0].Status = corev1.ConditionUnknown
		}},
		{"Pod still starting", ReclaimRejectNotRunning, func(_ *v1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Status.Phase = corev1.PodPending
		}},
		{"Pod transferred to another Sandbox", ReclaimRejectNotRunning, func(_ *v1alpha1.Sandbox, pod *corev1.Pod) {
			pod.OwnerReferences[0].UID = "other-uid"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			donor, pod := reclaimCandidate(opts.Receiver)
			tt.change(donor, pod)
			cli := reclaimTestClient(t, donor, pod)
			reason, err := checkReclaimCandidate(t.Context(), cli, opts, donor)
			require.NoError(t, err)
			require.Equal(t, tt.reason, reason)
			picked, err := PickForReclaim(t.Context(), opts, &sync.Map{}, cli)
			if tt.reason == "" {
				require.NoError(t, err)
				require.Equal(t, pod.Name, picked.Pod.Name)
				return
			}
			require.ErrorIs(t, err, ErrNoReclaimCandidate)
		})
	}
}

// Transient failures must release the pick slot and stay distinguishable from an empty pool.
func TestPickForReclaim_APIFailures(t *testing.T) {
	opts := ReclaimPickOptions{Receiver: reclaimReceiver()}
	failure := errors.New("API unavailable")
	onPodRead := func(n int, action func(*corev1.Pod) error) interceptor.Funcs {
		reads := 0
		return interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, options ...client.GetOption) error {
				if err := c.Get(ctx, key, obj, options...); err != nil {
					return err
				}
				if pod, ok := obj.(*corev1.Pod); ok {
					reads++
					if reads == n {
						return action(pod)
					}
				}
				return nil
			},
		}
	}
	failRead := func(*corev1.Pod) error { return failure }
	for _, tt := range []struct {
		name    string
		message string
		wantErr error
		fail    interceptor.Funcs
	}{
		{"list", "failed to list sandboxes in pool", failure, interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return failure
			},
		}},
		{"candidate read", "failed to read donor pod", failure, onPodRead(1, failRead)},
		{"selected Pod read", "failed to read selected donor pod", failure, onPodRead(2, failRead)},
		{"Pod loses readiness before the final read", "changed", ErrNoReclaimCandidate, onPodRead(2, func(pod *corev1.Pod) error {
			pod.Status.Conditions[0].Status = corev1.ConditionFalse
			return nil
		})},
		{"lock", "failed to lock reclaim donor", failure, interceptor.Funcs{
			Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
				return failure
			},
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			donor, pod := reclaimCandidate(opts.Receiver)
			base := reclaimTestClient(t, donor, pod)
			pickCache := &sync.Map{}
			_, err := PickForReclaim(t.Context(), opts, pickCache, interceptor.NewClient(base, tt.fail))
			require.ErrorIs(t, err, tt.wantErr)
			require.ErrorContains(t, err, tt.message)
			if tt.wantErr == failure {
				require.NotErrorIs(t, err, ErrNoReclaimCandidate)
			}
			_, loaded := pickCache.Load(getPickKey(donor))
			require.False(t, loaded)
			current := &v1alpha1.Sandbox{}
			require.NoError(t, base.Get(t.Context(), client.ObjectKeyFromObject(donor), current))
			require.Empty(t, current.Annotations[v1alpha1.AnnotationLock])
		})
	}
}
