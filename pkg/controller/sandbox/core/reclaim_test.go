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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalhook"
	claimengine "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/revision"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	testutils "github.com/openkruise/agents/test/utils"
)

func reclaimTestClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(objects...).Build()
}

func reclaimIdleProbe(cmd string) []agentsv1alpha1.Probe {
	return []agentsv1alpha1.Probe{{Name: "idle", Probe: corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{cmd}}},
	}}}
}

func seedReclaimAdoption(t *testing.T, box, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
	t.Helper()
	marker, err := json.Marshal(reclaimAdoption{DonorName: donor.Name, DonorUID: donor.UID, PodName: pod.Name, PodUID: pod.UID})
	require.NoError(t, err)
	metav1.SetMetaDataAnnotation(&box.ObjectMeta, agentsv1alpha1.AnnotationReclaimAdoptedFrom, string(marker))
}

func lockReclaimDonor(box, donor *agentsv1alpha1.Sandbox) {
	utils.LockSandbox(donor, string(box.UID), box.Name)
	metav1.SetMetaDataAnnotation(&donor.ObjectMeta, agentsv1alpha1.AnnotationReclaimDonorOf, box.Name)
}

func TestReclaimControl_AdoptPooledPod(t *testing.T) {
	t.Run("recovers the transferred pod before deleting the donor", func(t *testing.T) {
		ctx := t.Context()
		box, donor, pod := testutils.NewReclaimHandoff()
		otherOwner := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "profile", UID: "profile-uid"}
		pod.OwnerReferences = append(pod.OwnerReferences, otherOwner)
		box.Generation = 1
		box.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate}
		box.Spec.Template.Labels = map[string]string{
			agentsv1alpha1.AnnotationOwner: "user-a", agentsv1alpha1.LabelAllowInternetAccess: "false",
			"team": "alpha", "release": "old", "empty": "", agentsv1alpha1.LabelSandboxUID: "stale",
		}
		box.Spec.Template.Annotations = map[string]string{"note": "from-claim", "old-only": "old", agentsv1alpha1.AnnotationStorageAuth: "private"}
		keys, err := json.Marshal(claimengine.BuildUserMetadataKeys(
			map[string]string{"team": "alpha", "empty": "", agentsv1alpha1.LabelSandboxUID: "stale"},
			map[string]string{"note": "from-claim", agentsv1alpha1.AnnotationStorageAuth: "private"}))
		require.NoError(t, err)
		box.Annotations = map[string]string{agentsv1alpha1.AnnotationUpdatedMetadataInClaim: string(keys)}
		donor.Spec.Template.Labels = map[string]string{"team": "pool", "release": "new"}
		donor.Spec.Template.Annotations = map[string]string{"note": "pool", "pool-only": "new"}
		donor.Status.UpdateRevision, _ = revision.HashPodTemplate(donor.Spec.Template)
		pod.Labels = map[string]string{"team": "pool", "release": "new", agentsv1alpha1.PodLabelTemplateHash: donor.Status.UpdateRevision}
		pod.Annotations = map[string]string{"note": "pool", "pool-only": "new", "injected": "live"}
		box.Spec.Template.Spec.Containers[0].Image = "app:v1"
		box.Status.UpdateRevision, _ = revision.HashPodTemplate(box.Spec.Template)
		cli := reclaimTestClient(t, box, donor, pod)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), pod))
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		// Fail the receiver write after the Pod has moved. The saved transfer
		// must let the next reconcile refresh the template without a second pick.
		fail := interceptor.NewClient(cli, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if sb, ok := obj.(*agentsv1alpha1.Sandbox); ok && sb.Spec.Template.Spec.Containers[0].Image == "busybox" {
					return errors.New("template patch failed")
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})
		_, err = NewReclaimControl(fail, control.recorder).AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
		require.ErrorContains(t, err, "template patch failed")
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
		require.Equal(t, "app:v1", box.Spec.Template.Spec.Containers[0].Image)
		require.NotEmpty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: newStatus})
		require.NoError(t, err)
		require.True(t, adopted)

		adoptedPod := &corev1.Pod{}
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), adoptedPod))
		require.ElementsMatch(t, []metav1.OwnerReference{otherOwner, *metav1.NewControllerRef(box, sandboxControllerKind)}, adoptedPod.OwnerReferences)
		require.Equal(t, box.Name, adoptedPod.Labels[agentsv1alpha1.LabelSandboxName])
		require.Equal(t, "user-a", adoptedPod.Labels[agentsv1alpha1.AnnotationOwner])
		require.Equal(t, "false", adoptedPod.Labels[agentsv1alpha1.LabelAllowInternetAccess])
		require.Equal(t, newStatus.UpdateRevision, adoptedPod.Labels[agentsv1alpha1.PodLabelTemplateHash])
		require.Equal(t, pod.Spec, adoptedPod.Spec)
		require.Equal(t, string(box.UID), adoptedPod.Labels[agentsv1alpha1.LabelSandboxUID])
		require.Equal(t, pod.Name, newStatus.PodInfo.Name)
		require.Equal(t, pod.Status.PodIP, newStatus.PodInfo.PodIP)
		require.Zero(t, newStatus.ReclaimCount)
		cond := sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionResumed))
		require.NotNil(t, cond)
		require.Equal(t, metav1.ConditionFalse, cond.Status)
		require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimDrift, cond.Reason)

		// Simulate the owner change succeeding but status persistence failing.
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), &agentsv1alpha1.Sandbox{}))
		stored := &agentsv1alpha1.Sandbox{}
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), stored))
		require.Empty(t, stored.Status.PodInfo.Name)
		require.NotEmpty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])

		require.Equal(t, donor.Spec.Template.Spec, stored.Spec.Template.Spec)
		require.Equal(t, "user-a", stored.Spec.Template.Labels[agentsv1alpha1.AnnotationOwner])
		require.Equal(t, "false", stored.Spec.Template.Labels[agentsv1alpha1.LabelAllowInternetAccess])
		for _, meta := range []*metav1.ObjectMeta{&stored.Spec.Template.ObjectMeta, &adoptedPod.ObjectMeta} {
			require.Equal(t, "alpha", meta.Labels["team"])
			require.Contains(t, meta.Labels, "empty")
			require.Equal(t, "new", meta.Labels["release"])
			require.Equal(t, "from-claim", meta.Annotations["note"])
			require.Equal(t, "new", meta.Annotations["pool-only"])
			require.NotContains(t, meta.Annotations, "old-only")
			require.NotContains(t, meta.Annotations, agentsv1alpha1.AnnotationStorageAuth)
		}
		require.Equal(t, "live", adoptedPod.Annotations["injected"])
		require.NotContains(t, stored.Spec.Template.Annotations, "injected")
		require.NotContains(t, stored.Spec.Template.Labels, agentsv1alpha1.LabelSandboxUID)
		hash, _ := revision.HashPodTemplate(stored.Spec.Template)
		require.Equal(t, hash, newStatus.UpdateRevision)
		// Fake clients do not bump generation on spec writes. Simulate the
		// apiserver and lose the binding write after the template patch.
		stored.Generation++
		require.NoError(t, cli.Update(ctx, stored))
		resynced := stored.Status.DeepCopy()
		resynced.UpdateRevision, _ = revision.HashPodTemplate(stored.Spec.Template)
		_, err = control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: stored, NewStatus: resynced})
		require.NoError(t, err)
		require.Equal(t, newStatus.PodInfo, resynced.PodInfo)
		require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimDrift, resynced.Conditions[0].Reason)
		require.Zero(t, resynced.ReclaimCount)

		// Neither PVC templates nor probes participate in the Pod template hash.
		for _, tc := range []struct {
			name, node string
			pvc        bool
			want       string
		}{
			{"new PVC", "worker", true, agentsv1alpha1.SandboxResumeReasonReclaimColdStart},
			{"new probe on virtual node", "vk", false, agentsv1alpha1.SandboxResumeReasonReclaimColdStart},
			{"new probe on real node", "worker", false, agentsv1alpha1.SandboxResumeReasonReclaimDrift},
		} {
			t.Run(tc.name, func(t *testing.T) {
				enableProbeGate(t)
				enableKruiseGate(t)
				receiver, live := stored.DeepCopy(), adoptedPod.DeepCopy()
				receiver.Generation++
				live.Spec.NodeName = tc.node
				if tc.pvc {
					receiver.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
				} else {
					receiver.Spec.Probes = reclaimIdleProbe("check-idle")
				}
				c := reclaimTestClient(t, receiver, live, virtualNode("vk"), realNode("worker"))
				status := receiver.Status.DeepCopy()
				status.UpdateRevision, _ = revision.HashPodTemplate(receiver.Spec.Template)
				rc := NewReclaimControl(c, record.NewFakeRecorder(10))
				handled, err := rc.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: receiver, NewStatus: status})
				require.NoError(t, err)
				require.True(t, handled)
				require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimDrift, status.Conditions[0].Reason)
				require.Equal(t, metav1.ConditionFalse, status.Conditions[0].Status)
				require.Zero(t, status.ReclaimCount)
				require.Equal(t, live.UID, status.PodInfo.PodUID)
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), live), "preserve Pod until status is saved")

				// Confirm the recovered binding against the current receiver and Pod.
				receiver.Status = *status
				require.NoError(t, c.Status().Update(t.Context(), receiver))
				status = receiver.Status.DeepCopy()
				status.ObservedGeneration = receiver.Generation
				ctrl := NewCommonControl(SandboxControlArgs{Client: c, Recorder: rc.recorder})
				require.NoError(t, ctrl.EnsureSandboxResumed(t.Context(), EnsureFuncArgs{Box: receiver, Pod: live, NewStatus: status}))
				require.Equal(t, tc.want, status.Conditions[0].Reason)
				if tc.want == agentsv1alpha1.SandboxResumeReasonReclaimColdStart {
					require.Equal(t, metav1.ConditionFalse, status.Conditions[0].Status)
					require.Equal(t, live.UID, status.PodInfo.PodUID)
					require.Zero(t, status.ReclaimCount)
				} else {
					require.EqualValues(t, 1, status.ReclaimCount)
				}
				require.NoError(t, c.Get(t.Context(), client.ObjectKeyFromObject(live), live))
			})
		}

		// A concurrent user edit must not be overwritten during recovery.
		stored.Spec.Template.Spec.Containers[0].Image = "user:changed"
		stored.Generation++
		require.NoError(t, cli.Update(ctx, stored))
		for _, state := range []string{"locked", "terminating", "gone"} {
			t.Run("stale Pod owner and donor "+state, func(t *testing.T) {
				stale := interceptor.NewClient(cli, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if cached, ok := obj.(*corev1.Pod); ok {
							pod.DeepCopyInto(cached)
							return nil
						}
						if state == "gone" {
							return apierrors.NewNotFound(agentsv1alpha1.GroupVersion.WithResource("sandboxes").GroupResource(), key.Name)
						}
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						if state == "terminating" {
							now := metav1.Now()
							obj.SetDeletionTimestamp(&now)
						}
						return nil
					},
				})
				rc := NewReclaimControl(stale, control.recorder)
				_, err := rc.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: stored, NewStatus: stored.Status.DeepCopy()})
				require.True(t, apierrors.IsConflict(err), "expected stale Pod conflict, got %v", err)
				require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), stored))
				require.NotEmpty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
			})
		}
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), donor))
		require.True(t, holdsReclaimLock(donor, stored))

		recovered := stored.Status.DeepCopy()
		recovered.UpdateRevision, _ = revision.HashPodTemplate(stored.Spec.Template)
		rec := record.NewFakeRecorder(10)
		handled, err := NewReclaimControl(cli, rec).AdoptPooledPod(ctx, EnsureFuncArgs{Box: stored, NewStatus: recovered})
		require.NoError(t, err)
		require.True(t, handled)
		require.Equal(t, newStatus.PodInfo, recovered.PodInfo)
		require.Zero(t, recovered.ReclaimCount)
		require.Equal(t, adoptedPod.Labels[agentsv1alpha1.PodLabelTemplateHash], recovered.UpdateRevision)
		require.Equal(t, "user:changed", stored.Spec.Template.Spec.Containers[0].Image)
		require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimDrift, recovered.Conditions[0].Reason)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), &agentsv1alpha1.Sandbox{}))

		stored.Status = *recovered
		require.NoError(t, cli.Status().Update(ctx, stored))
		handled, err = control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: stored, NewStatus: stored.Status.DeepCopy(), Pod: adoptedPod})
		require.NoError(t, err)
		require.False(t, handled, "the recovered binding can now proceed")
		require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(donor), &agentsv1alpha1.Sandbox{})))
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), stored))
		require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		require.Zero(t, stored.Status.ReclaimCount, "binding recovery alone must not count a resume")
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), adoptedPod))
	})

	t.Run("invalid claim metadata fails before locking a donor", func(t *testing.T) {
		box, donor, pod := testutils.NewReclaimHandoff()
		box.Annotations = map[string]string{agentsv1alpha1.AnnotationUpdatedMetadataInClaim: "{"}
		cli := reclaimTestClient(t, box, donor, pod)
		status := box.Status.DeepCopy()
		_, err := NewReclaimControl(cli, record.NewFakeRecorder(1)).AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status})
		require.ErrorContains(t, err, "decode claim metadata keys")
		requireNoAdoption(t, cli, box, donor, pod, status)
	})

	malformed := func(marker string) func(*agentsv1alpha1.Sandbox) {
		return func(box *agentsv1alpha1.Sandbox) {
			metav1.SetMetaDataAnnotation(&box.ObjectMeta, agentsv1alpha1.AnnotationReclaimAdoptedFrom, marker)
		}
	}
	removePool := func(box *agentsv1alpha1.Sandbox) {
		delete(box.Labels, agentsv1alpha1.LabelSandboxPool)
	}
	requireApprover := func(box *agentsv1alpha1.Sandbox) {
		box.Labels[agentsv1alpha1.AnnotationExternalSandboxWebhook] = "true"
	}
	for _, tt := range []struct {
		name      string
		setup     func(*agentsv1alpha1.Sandbox)
		retry     bool
		wantErr   error
		wantEvent string
	}{
		{name: "malformed marker", setup: malformed(`{"donorName":`), wantEvent: agentsv1alpha1.SandboxResumeReasonReclaimFailed},
		{name: "missing donor name", setup: malformed(`{"donorUID":"donor-uid","podName":"warm-pod","podUID":"pod-uid"}`), wantEvent: agentsv1alpha1.SandboxResumeReasonReclaimFailed},
		{name: "no origin pool falls back immediately", setup: removePool, wantEvent: agentsv1alpha1.SandboxResumeReasonReclaimNoStock},
		{name: "releases the saved donor when the pool label is removed", setup: removePool, retry: true},
		{name: "missing approver leaves the donor available", setup: requireApprover, wantErr: externalhook.ErrMisconfigured},
		{name: "a non-reclaim sandbox is never adopted", setup: func(box *agentsv1alpha1.Sandbox) {
			box.Spec.PauseStrategy.Type = agentsv1alpha1.PauseStrategyStop
		}},
		{name: "PVC template falls back without locking the donor",
			wantEvent: agentsv1alpha1.SandboxResumeReasonReclaimFailed,
			setup: func(box *agentsv1alpha1.Sandbox) {
				box.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
			}},
		{name: "direct PVC falls back without locking the donor",
			wantEvent: agentsv1alpha1.SandboxResumeReasonReclaimFailed,
			setup: func(box *agentsv1alpha1.Sandbox) {
				box.Spec.Template.Spec.Volumes = reclaimPVCVolumes()
			}},
		{name: "releases the saved donor when origin pool changed", retry: true, setup: func(box *agentsv1alpha1.Sandbox) {
			box.Labels[agentsv1alpha1.LabelSandboxPool] = "pool-b"
		}},
		{name: "releases the saved donor when receiver now requires an unavailable approver", retry: true, setup: requireApprover},
		{name: "releases the saved donor when runtime changed", retry: true, setup: func(box *agentsv1alpha1.Sandbox) {
			box.Spec.Runtimes = nil
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			box, donor, pod := testutils.NewReclaimHandoff()
			if tt.retry {
				seedReclaimAdoption(t, box, donor, pod)
				lockReclaimDonor(box, donor)
			}
			tt.setup(box)
			cli := reclaimTestClient(t, box, donor, pod)
			rec := record.NewFakeRecorder(10)
			status := box.Status.DeepCopy()
			handled, err := NewReclaimControl(cli, rec).AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status})
			require.ErrorIs(t, err, tt.wantErr)
			require.False(t, handled)
			if tt.wantEvent != "" {
				require.Contains(t, recordedReclaimEvents(rec), tt.wantEvent)
			}
			requireNoAdoption(t, cli, box, donor, pod, status)
		})
	}

	conflict := apierrors.NewConflict(agentsv1alpha1.Resource("sandboxes"), "donor", errors.New("already claimed"))
	timeout := apierrors.NewTimeoutError("lock result unknown", 1)
	for _, tt := range []struct {
		name   string
		donors int
		locks  []error
	}{
		{"repick after a lock conflict", 2, []error{conflict, nil}},
		{"lock the third donor", 3, []error{conflict, conflict, nil}},
		{"stop after three conflicts", 4, []error{conflict, conflict, conflict}},
		{"keep the conflict when donors run out", 2, []error{conflict, conflict}},
		{"stop on an ambiguous lock result", 3, []error{conflict, timeout}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			box, _, _ := testutils.NewReclaimHandoff()
			objects := []client.Object{box}
			for i := range tt.donors {
				_, donor, pod := testutils.NewReclaimHandoff()
				donor.Name, pod.Name = fmt.Sprintf("donor-%d", i), fmt.Sprintf("pod-%d", i)
				donor.UID, pod.UID = types.UID(donor.Name), types.UID(pod.Name)
				donor.Status.PodInfo = podInfoFor(pod)
				pod.OwnerReferences[0] = *metav1.NewControllerRef(donor, sandboxControllerKind)
				objects = append(objects, donor, pod)
			}
			var attempts []string
			lists := 0
			cli := interceptor.NewClient(reclaimTestClient(t, objects...), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					lists++
					return c.List(ctx, list, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					marker, ok := decodeAdoptionMarker(box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
					require.True(t, ok)
					require.Equal(t, obj.GetUID(), marker.DonorUID)
					require.NotContains(t, attempts, obj.GetName())
					require.Less(t, len(attempts), len(tt.locks))
					attempts = append(attempts, obj.GetName())
					if err := tt.locks[len(attempts)-1]; err != nil {
						return err
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			control := NewReclaimControl(cli, record.NewFakeRecorder(10))
			status := box.Status.DeepCopy()
			handled, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: status})
			require.Equal(t, 1, lists)
			require.Len(t, attempts, len(tt.locks))
			require.ErrorIs(t, err, tt.locks[len(tt.locks)-1])
			require.Equal(t, err == nil, handled)
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
			marker, ok := decodeAdoptionMarker(box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
			require.True(t, ok)
			require.Equal(t, attempts[len(attempts)-1], marker.DonorName)
			if handled {
				require.Equal(t, marker.PodUID, status.PodInfo.PodUID)
			}
			for _, name := range attempts {
				_, reserved := control.pickCache.Load(box.Namespace + "/" + name)
				require.False(t, reserved)
			}
		})
	}

	t.Run("a competing donor lock wins over a saved marker", func(t *testing.T) {
		ctx := t.Context()
		box, donor, pod := testutils.NewReclaimHandoff()
		seedReclaimAdoption(t, box, donor, pod)
		utils.LockSandbox(donor, "competing-lock", "competing-owner")
		cli := reclaimTestClient(t, box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(10))
		status := box.Status.DeepCopy()
		handled, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: status})
		require.NoError(t, err)
		require.False(t, handled)
		require.Empty(t, status.PodInfo.Name)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
		require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), donor))
		require.Equal(t, "competing-lock", donor.Annotations[agentsv1alpha1.AnnotationLock])
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), pod))
		require.True(t, metav1.IsControlledBy(pod, donor))
	})

	t.Run("releases the saved donor when Pod disappeared", func(t *testing.T) {
		box, donor, pod := testutils.NewReclaimHandoff()
		seedReclaimAdoption(t, box, donor, pod)
		lockReclaimDonor(box, donor)
		cli := reclaimTestClient(t, box, donor)
		control := NewReclaimControl(cli, record.NewFakeRecorder(10))
		handled, err := control.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
		require.NoError(t, err)
		require.False(t, handled)
		require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), box))
		require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		require.True(t, apierrors.IsNotFound(cli.Get(t.Context(), client.ObjectKeyFromObject(donor), donor)))
	})

	t.Run("keeps a new donor with a reused name", func(t *testing.T) {
		ctx := t.Context()
		box, donor, pod := testutils.NewReclaimHandoff()
		seedReclaimAdoption(t, box, donor, pod)
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}
		box.Status.PodInfo = agentsv1alpha1.PodInfo{Name: pod.Name, PodUID: pod.UID}
		donor.UID = "recreated-donor-uid"
		lockReclaimDonor(box, donor)
		cli := reclaimTestClient(t, box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		handled, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy(), Pod: pod})
		require.NoError(t, err)
		require.False(t, handled)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), donor))
		require.Equal(t, types.UID("recreated-donor-uid"), donor.UID)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
		require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
	})
}

func recordedReclaimEvents(rec *record.FakeRecorder) string {
	var events []string
	for len(rec.Events) > 0 {
		events = append(events, <-rec.Events)
	}
	return strings.Join(events, "\n")
}

func reclaimPVCVolumes() []corev1.Volume {
	return []corev1.Volume{{
		Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pool-data"}},
	}}
}

// Verify persisted state as well as the receiver's pending status.
func requireNoAdoption(t *testing.T, cli client.Reader, box, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod, status *agentsv1alpha1.SandboxStatus) {
	t.Helper()
	require.Zero(t, status.ReclaimCount)
	require.Empty(t, status.PodInfo.Name)
	require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), box))
	require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
	require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(donor), donor))
	require.Empty(t, donor.Annotations[agentsv1alpha1.AnnotationLock])
	require.Empty(t, donor.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf])
	require.Empty(t, donor.Annotations[agentsv1alpha1.AnnotationOwner])
	stored := &corev1.Pod{}
	require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(pod), stored))
	require.Equal(t, pod.UID, stored.UID)
	require.True(t, utils.IsPodOwnedBySandbox(stored, donor))
}

func TestReclaimControl_AdoptPooledPod_APIFailures(t *testing.T) {
	errBoom := errors.New("boom")
	tests := []struct {
		name, stage, fail, message string
		marker, locked, donorGone  bool
	}{
		{name: "marker write", fail: "sandbox patch", message: "failed to mark reclaim adoption"},
		{name: "pod transfer", fail: "pod patch", message: "failed to reparent adopted pod", marker: true, locked: true},
		{name: "marker cleanup", stage: "bound", fail: "sandbox patch", message: "failed to clear reclaim marker", marker: true, donorGone: true},
		{name: "pool listing", fail: "list", message: "failed to list sandboxes in pool"},
		{name: "initial lock", fail: "update", message: "failed to lock reclaim donor", marker: true},
		{name: "recovery lock", stage: "marked", fail: "update", message: "failed to lock reclaim donor", marker: true},
		{name: "bound Pod probe node read", stage: "bound", fail: "get node", message: "cannot determine probe update support", donorGone: true},
		{name: "recovery probe node read", stage: "locked", fail: "get node", message: "cannot determine probe update support", marker: true, locked: true},
		{name: "recovery donor read", stage: "marked", fail: "get donor", message: "read reclaim donor", marker: true},
		{name: "recovery Pod read", stage: "marked", fail: "get pod", message: "read reclaim pod", marker: true},
		{name: "donor unlock", stage: "cancelled", fail: "update", message: "release reclaim donor", marker: true, locked: true},
		{name: "donor deletion", stage: "bound", fail: "delete", message: "failed to orphan-delete reclaim donor", marker: true, locked: true},
		{name: "donor deletion during receiver termination", stage: "terminating", fail: "delete", message: "failed to orphan-delete reclaim donor", marker: true, locked: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			box, donor, pod := testutils.NewReclaimHandoff()
			if tt.stage != "" {
				seedReclaimAdoption(t, box, donor, pod)
			}
			args := EnsureFuncArgs{Box: box}
			switch tt.stage {
			case "terminating", "bound":
				lockReclaimDonor(box, donor)
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}
				if tt.stage == "terminating" {
					now := metav1.Now()
					box.DeletionTimestamp = &now
					box.Finalizers = []string{SandboxFinalizer}
				} else {
					args.Pod = pod
					box.Status.PodInfo = podInfoFor(pod)
					box.Status.ReclaimCount = 2 // Prior successful resumes.
					setReclaimResumeCondition(&box.Status, agentsv1alpha1.SandboxResumeReasonReclaimAdopt, "")
				}
			case "locked":
				lockReclaimDonor(box, donor)
			case "cancelled":
				lockReclaimDonor(box, donor)
				box.Spec.PauseStrategy.Type = agentsv1alpha1.PauseStrategyStop
			}
			if tt.fail == "get node" {
				enableProbeGate(t)
				enableKruiseGate(t)
				box.Spec.Probes = []agentsv1alpha1.Probe{{Name: "idle"}}
				donor.Status.NodeName, pod.Spec.NodeName = "worker", "worker"
			}

			var fail interceptor.Funcs
			switch tt.fail {
			case "sandbox patch", "pod patch":
				fail.Patch = func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					_, isPod := obj.(*corev1.Pod)
					if (tt.fail == "pod patch" && isPod) || (tt.fail == "sandbox patch" && !isPod) {
						return errBoom
					}
					return c.Patch(ctx, obj, patch, opts...)
				}
			case "get donor", "get pod", "get node":
				fail.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if (tt.fail == "get donor" && key.Name == donor.Name) || (tt.fail == "get pod" && key.Name == pod.Name) ||
						(tt.fail == "get node" && key.Name == donor.Status.NodeName) {
						return errBoom
					}
					return c.Get(ctx, key, obj, opts...)
				}
			case "list":
				fail.List = func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return errBoom }
			case "update":
				fail.Update = func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error { return errBoom }
			case "delete":
				fail.Delete = func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return errBoom }
			}
			base := reclaimTestClient(t, box, donor, pod)
			cli := interceptor.NewClient(base, fail)
			control := NewCommonControl(SandboxControlArgs{Client: cli, Recorder: record.NewFakeRecorder(20)})
			args.NewStatus = box.Status.DeepCopy()
			err := control.EnsureSandboxResumed(ctx, args)
			require.ErrorIs(t, err, errBoom)
			require.ErrorContains(t, err, tt.message)
			require.NotErrorIs(t, err, claimengine.ErrNoReclaimCandidate)
			require.Equal(t, metav1.ConditionFalse, args.NewStatus.Conditions[0].Status)

			stored := &agentsv1alpha1.Sandbox{}
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(box), stored))
			require.Equal(t, stored.Status.PodInfo, args.NewStatus.PodInfo)
			require.Equal(t, stored.Status.ReclaimCount, args.NewStatus.ReclaimCount)
			raw := stored.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]
			require.Equal(t, raw, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
			if tt.marker {
				var marker reclaimAdoption
				require.NoError(t, json.Unmarshal([]byte(raw), &marker))
				require.Equal(t, donor.UID, marker.DonorUID)
				require.Equal(t, pod.UID, marker.PodUID)
			} else {
				require.Empty(t, raw)
			}

			currentDonor := &agentsv1alpha1.Sandbox{}
			err = base.Get(ctx, client.ObjectKeyFromObject(donor), currentDonor)
			if tt.donorGone {
				require.True(t, apierrors.IsNotFound(err), "expected the donor to be gone, got %v", err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.locked, holdsReclaimLock(currentDonor, box))
			}
			currentPod := &corev1.Pod{}
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(pod), currentPod))
			require.Equal(t, metav1.GetControllerOf(pod), metav1.GetControllerOf(currentPod))
		})
	}
}

// Exercise the same selection rules before and after a donor lock is saved.
func TestReclaimDonorEligibility(t *testing.T) {
	enableProbeGate(t)
	enableKruiseGate(t)
	probes := func(node, container, command string) func(*agentsv1alpha1.Sandbox, *agentsv1alpha1.Sandbox, *corev1.Pod) {
		return func(box, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			box.Spec.Probes = reclaimIdleProbe("check-idle")
			box.Spec.Probes[0].ContainerName = container
			if command != "" {
				donor.Spec.Probes = reclaimIdleProbe(command)
			}
			donor.Status.NodeName, pod.Spec.NodeName = node, node
		}
	}
	for _, injected := range []bool{false, true} {
		t.Run(fmt.Sprintf("inline delivery with virtual Pod probe injected=%t", injected), func(t *testing.T) {
			ctx := t.Context()
			receiver, donor, pod := testutils.NewReclaimHandoff()
			probes("vk", "", "check-idle")(receiver, donor, pod)
			if injected {
				pod.Annotations = map[string]string{agentsv1alpha1.AnnotationPodProbe: buildPodProbeAnnotation(donor, pod)}
			}
			cli := reclaimTestClient(t, receiver, donor, pod, virtualNode("vk"))
			control := NewCommonControl(SandboxControlArgs{Client: cli, Recorder: record.NewFakeRecorder(10)})
			args := EnsureFuncArgs{Box: receiver, NewStatus: receiver.Status.DeepCopy(), reclaim: &reclaimState{}}
			require.NoError(t, control.EnsureSandboxResumed(ctx, args))
			receiver.Status = *args.NewStatus
			require.NoError(t, cli.Status().Update(ctx, receiver))
			advance, err := args.AdvanceReclaim(ctx, receiver)
			require.NoError(t, err)
			require.True(t, advance)
			require.NoError(t, control.EnsureSandboxResumed(ctx, args))
			if injected {
				require.EqualValues(t, 1, args.NewStatus.ReclaimCount)
			} else {
				require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimColdStart, args.NewStatus.Conditions[0].Reason)
				require.Zero(t, args.NewStatus.ReclaimCount)
			}
		})
	}
	for _, tt := range []struct {
		name  string
		adopt bool
		setup func(box, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod)
	}{
		{"different receiver version", true, func(box, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			box.Spec.Template.Spec.Containers[0].Image = "receiver:v1"
			box.Status.UpdateRevision, _ = revision.HashPodTemplate(box.Spec.Template)
			pod.Labels[agentsv1alpha1.AnnotationOwner] = "pool-owner"
		}},
		{"identical probes on virtual node", true, probes("vk", "", "check-idle")},
		{"missing probe on virtual node", false, probes("vk", "", "")},
		{"different command on virtual node", false, probes("vk", "", "pool-idle")},
		{"missing node", false, probes("gone", "", "")},
		{"different command on real node", true, probes("worker", "main", "pool-idle")},
		{"missing probe target on real node", false, probes("worker", "old-main", "pool-idle")},
		{"recycled donor retains previous claim metadata", false, func(_, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			donor.Status.RecycledCount = 1
			donor.Spec.Template.Annotations = map[string]string{"note": "previous-claim"}
			donor.Status.UpdateRevision, _ = revision.HashPodTemplate(donor.Spec.Template)
			pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = donor.Status.UpdateRevision
			pod.Annotations = map[string]string{"note": "previous-claim"}
		}},
		{"pool ownership restored before recycle status", false, func(_, donor *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Status.Phase = agentsv1alpha1.SandboxRecycling
		}},
		{"donor declares a claim template", false, func(_, donor *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
		}},
		{"Pod carries a PVC", false, func(_, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Spec.Volumes = reclaimPVCVolumes()
		}},
		{"Pod not ready despite ready donor", false, func(_, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Status.Conditions[0].Status = corev1.ConditionFalse
		}},
		{"missing template hash", false, func(_, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			delete(pod.Labels, agentsv1alpha1.PodLabelTemplateHash)
		}},
		{"runtime TLS port differs", false, func(_, donor *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			metav1.SetMetaDataAnnotation(&donor.ObjectMeta, agentsv1alpha1.AnnotationRuntimeTLSPort, "49984")
		}},
		{"missing runtime", false, func(_, donor *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Spec.Runtimes = donor.Spec.Runtimes[1:]
		}},
		{"stale donor Pod revision", false, func(_, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = "stale"
		}},
	} {
		for _, stage := range []string{"fresh", "marked", "locked"} {
			t.Run(tt.name+"/"+stage, func(t *testing.T) {
				ctx := t.Context()
				box, donor, pod := testutils.NewReclaimHandoff()
				tt.setup(box, donor, pod)
				if stage != "fresh" {
					seedReclaimAdoption(t, box, donor, pod)
				}
				if stage == "locked" {
					lockReclaimDonor(box, donor)
				}
				cli := reclaimTestClient(t, box, donor, pod, virtualNode("vk"), realNode("worker"))
				if stage != "fresh" {
					cli = interceptor.NewClient(cli, interceptor.Funcs{
						List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
							return errors.New("a saved transfer must not reselect a donor")
						},
					})
				}
				require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), donor))
				lockVersion := donor.ResourceVersion
				status := box.Status.DeepCopy()
				status.Conditions[0].LastTransitionTime = metav1.Time{}
				control := NewReclaimControl(cli, record.NewFakeRecorder(10))
				handled, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: status})
				require.NoError(t, err)
				require.Equal(t, tt.adopt, handled)
				if !tt.adopt {
					if stage == "fresh" {
						require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimNoStock, status.Conditions[0].Reason)
						require.False(t, status.Conditions[0].LastTransitionTime.IsZero())
					}
					requireNoAdoption(t, cli, box, donor, pod, status)
					return
				}
				require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), donor))
				require.True(t, holdsReclaimLock(donor, box))
				if stage == "locked" {
					require.Equal(t, lockVersion, donor.ResourceVersion)
				}
				require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), pod))
				require.True(t, utils.IsPodOwnedBySandbox(pod, box))
				require.NotContains(t, pod.Labels, agentsv1alpha1.AnnotationOwner)
				require.Equal(t, pod.UID, status.PodInfo.PodUID)
				require.Equal(t, donor.Status.UpdateRevision, status.UpdateRevision)
				if box.Status.UpdateRevision != donor.Status.UpdateRevision {
					require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimDrift, status.Conditions[0].Reason)
				}
				require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
				require.Equal(t, donor.Spec.Template, box.Spec.Template)
			})
		}
	}
}

func TestReconcileReclaimDonorLock(t *testing.T) {
	for _, tt := range []struct {
		name, state                    string
		keepLock, donorGone, wantEvent bool
	}{
		{name: "receiver gone", state: "gone", wantEvent: true},
		{name: "receiver recreated", state: "replaced"},
		{name: "receiver moved on to a different donor", state: "another donor"},
		{name: "Pod already transferred", state: "transferred"},
		{name: "adoption in flight", keepLock: true},
		{name: "receiver deleting", state: "deleting", keepLock: true},
		{name: "receiver without marker", state: "unmarked"},
		{name: "receiver read failure", state: "read error", keepLock: true},
		{name: "donor deleted mid-release", state: "gone", donorGone: true},
		{name: "donor already deleted before retirement", state: "transferred", donorGone: true},
		{name: "Pod disappears during ownership verification", state: "pod gone", wantEvent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			receiver, donor, pod := testutils.NewReclaimHandoff()
			lockReclaimDonor(receiver, donor)
			seedReclaimAdoption(t, receiver, donor, pod)
			originalAnnotations := donor.DeepCopy().Annotations
			var funcs interceptor.Funcs
			switch tt.state {
			case "replaced":
				receiver.UID = "replacement-uid"
			case "deleting":
				now := metav1.Now()
				receiver.DeletionTimestamp = &now
				receiver.Finalizers = []string{SandboxFinalizer}
			case "another donor":
				other := donor.DeepCopy()
				other.UID = "other-uid"
				seedReclaimAdoption(t, receiver, other, pod)
			case "transferred":
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(receiver, sandboxControllerKind)}
			case "unmarked":
				delete(receiver.Annotations, agentsv1alpha1.AnnotationReclaimAdoptedFrom)
			case "read error":
				funcs.Get = func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return errors.New("cache unavailable")
				}
			case "pod gone":
				funcs.Patch = func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					require.NoError(t, c.Delete(ctx, obj))
					return c.Patch(ctx, obj, patch, opts...)
				}
			}
			objects := []client.Object{donor, pod}
			if tt.state != "gone" && tt.state != "pod gone" && tt.state != "transferred" {
				objects = append(objects, receiver)
			}
			cli := reclaimTestClient(t, objects...)
			if tt.donorGone {
				// The receiver deleted the donor after the controller observed it.
				require.NoError(t, cli.Delete(ctx, donor))
			}
			rec := record.NewFakeRecorder(10)
			_, err := ReconcileReclaimDonorLock(ctx, interceptor.NewClient(cli, funcs), rec, donor)
			if tt.state == "read error" {
				require.ErrorContains(t, err, "read reclaim receiver")
			} else {
				require.NoError(t, err)
			}

			stored := &agentsv1alpha1.Sandbox{}
			err = cli.Get(ctx, client.ObjectKeyFromObject(donor), stored)
			switch {
			case tt.state == "transferred":
				require.True(t, apierrors.IsNotFound(err))
				require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), pod))
				require.True(t, utils.IsPodOwnedBySandbox(pod, receiver))
			case tt.donorGone || tt.state == "pod gone":
				require.True(t, apierrors.IsNotFound(err))
			case tt.keepLock:
				require.NoError(t, err)
				require.Equal(t, originalAnnotations, stored.Annotations)
			default:
				require.NoError(t, err)
				require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationLock])
				require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationOwner])
				require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf])
			}
			if tt.donorGone {
				require.Empty(t, recordedReclaimEvents(rec))
			} else if tt.wantEvent {
				require.Contains(t, recordedReclaimEvents(rec), "released reclaim lock")
			}
		})
	}
}
