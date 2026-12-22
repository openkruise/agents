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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalhook"
	claimengine "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
)

func reclaimTestClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(objects...).Build()
}

func reclaimBox() *agentsv1alpha1.Sandbox {
	box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name: "my-box", Namespace: "default", UID: "box-uid",
		Labels: map[string]string{agentsv1alpha1.LabelSandboxPool: "pool-a"},
	}}
	box.Spec.PauseStrategy = &agentsv1alpha1.PauseStrategy{Type: agentsv1alpha1.PauseStrategyReclaim}
	box.Spec.Template = &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
		Containers: []corev1.Container{{Name: "main", Image: "busybox"}},
	}}
	box.Status.Phase = agentsv1alpha1.SandboxResuming
	box.Status.UpdateRevision = "rev-1"
	box.Status.Conditions = []metav1.Condition{{
		Type: string(agentsv1alpha1.SandboxConditionResumed), Status: metav1.ConditionFalse,
		Reason: agentsv1alpha1.SandboxResumeReasonCreatePod, LastTransitionTime: metav1.Now(),
	}}
	return box
}

// Keep all three names distinct so every test exercises the recorded Pod binding.
func reclaimObjects() (box, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
	box = reclaimBox()
	box.Spec.Runtimes = []agentsv1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}
	pool := &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool-a", UID: "sbs-uid"}}
	donor = &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{
		Name: "donor", Namespace: box.Namespace, UID: "donor-uid", CreationTimestamp: metav1.Now(),
		Labels:          map[string]string{agentsv1alpha1.LabelSandboxPool: pool.Name},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pool, agentsv1alpha1.SandboxSetControllerKind)},
	}}
	donor.Spec.Runtimes = slices.Clone(box.Spec.Runtimes)
	donor.Spec.Template = box.Spec.Template.DeepCopy()
	donor.Status.Phase = agentsv1alpha1.SandboxRunning
	donor.Status.Conditions = []metav1.Condition{{
		Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue,
		Reason: "Ready", LastTransitionTime: metav1.Now(),
	}}
	pod = &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "donor-pod", Namespace: box.Namespace, UID: "donor-pod-uid",
			Labels:          map[string]string{agentsv1alpha1.PodLabelTemplateHash: box.Status.UpdateRevision},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(donor, sandboxControllerKind)},
		},
		Spec:   *box.Spec.Template.Spec.DeepCopy(),
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.9"},
	}
	donor.Status.PodInfo = agentsv1alpha1.PodInfo{Name: pod.Name, PodIP: pod.Status.PodIP, PodUID: pod.UID}
	return box, donor, pod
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
		box, donor, pod := reclaimObjects()
		box.Generation = 1
		box.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate}
		// The receiver's owner label must be present even before the image update.
		box.Spec.Template.Labels = map[string]string{agentsv1alpha1.AnnotationOwner: "user-a"}
		box.Spec.Template.Spec.Containers[0].Image = "app:v1"
		pod.Spec.Containers[0].Image = "app:v2"
		pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = "rev-2"
		cli := reclaimTestClient(t, box, donor, pod)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), pod))
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: newStatus})
		require.NoError(t, err)
		require.True(t, adopted)

		adoptedPod := &corev1.Pod{}
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), adoptedPod))
		require.True(t, metav1.IsControlledBy(adoptedPod, box))
		require.Equal(t, box.Name, adoptedPod.Labels[agentsv1alpha1.LabelSandboxName])
		require.Equal(t, "user-a", adoptedPod.Labels[agentsv1alpha1.AnnotationOwner])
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

		// A spec update can arrive before the Pod cache observes the new owner.
		stored.Generation++
		require.NoError(t, cli.Update(ctx, stored))
		stale := interceptor.NewClient(cli, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if cached, ok := obj.(*corev1.Pod); ok {
					pod.DeepCopyInto(cached)
					return nil
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		_, err = NewReclaimControl(stale, control.recorder).AdoptPooledPod(ctx, EnsureFuncArgs{Box: stored, NewStatus: stored.Status.DeepCopy()})
		require.True(t, apierrors.IsConflict(err), "expected stale Pod conflict, got %v", err)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), donor))
		require.True(t, holdsReclaimLock(donor, stored))
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), stored))
		require.NotEmpty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])

		recovered := stored.Status.DeepCopy()
		handled, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: stored, NewStatus: recovered})
		require.NoError(t, err)
		require.True(t, handled)
		require.Equal(t, newStatus.PodInfo, recovered.PodInfo)
		require.Equal(t, newStatus.ReclaimCount, recovered.ReclaimCount)
		require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimColdStart, recovered.Conditions[0].Reason,
			"the receiver changed before its binding was persisted")
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), &agentsv1alpha1.Sandbox{}))

		stored.Status = *recovered
		require.NoError(t, cli.Status().Update(ctx, stored))
		handled, err = control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: stored, NewStatus: stored.Status.DeepCopy(), Pod: adoptedPod})
		require.NoError(t, err)
		require.False(t, handled, "the recorded fallback can now proceed")
		require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(donor), &agentsv1alpha1.Sandbox{})))
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), stored))
		require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		require.Zero(t, stored.Status.ReclaimCount, "binding recovery alone must not count a resume")
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), adoptedPod))
	})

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
			box, donor, pod := reclaimObjects()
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
			require.Zero(t, ReclaimResumeRequeueAfter(box, status, time.Now()))
			if tt.wantEvent != "" {
				require.Contains(t, recordedReclaimEvents(rec), tt.wantEvent)
			}
			requireNoAdoption(t, cli, box, donor, pod, status)
		})
	}

	t.Run("an incompatible donor leaves the resume waiting", func(t *testing.T) {
		box, donor, pod := reclaimObjects()
		donor.Spec.Runtimes = []agentsv1alpha1.RuntimeConfig{{Name: "agent-runtime"}}
		cli := reclaimTestClient(t, box, donor, pod)
		status := box.Status.DeepCopy()
		status.Conditions[0].LastTransitionTime = metav1.Time{}
		handled, err := NewReclaimControl(cli, record.NewFakeRecorder(10)).AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status})
		require.NoError(t, err)
		require.True(t, handled)
		require.False(t, status.Conditions[0].LastTransitionTime.IsZero())
		require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimNoStock, status.Conditions[0].Reason)
		requireNoAdoption(t, cli, box, donor, pod, status)
	})

	for _, tt := range []struct {
		name   string
		fresh  bool
		locked bool
	}{
		{name: "adopts a different revision and reports drift", fresh: true},
		{name: "recovers before donor lock"},
		{name: "recovers after donor lock", locked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			box, donor, pod := reclaimObjects()
			pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = "rev-2"
			pod.Labels[agentsv1alpha1.AnnotationOwner] = "pool-owner"
			if !tt.fresh {
				seedReclaimAdoption(t, box, donor, pod)
			}
			if tt.locked {
				lockReclaimDonor(box, donor)
			}
			cli := reclaimTestClient(t, box, donor, pod)
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), donor))
			lockVersion := donor.ResourceVersion
			control := NewReclaimControl(cli, record.NewFakeRecorder(20))
			status := box.Status.DeepCopy()
			handled, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: status})
			require.NoError(t, err)
			require.True(t, handled)
			require.Equal(t, pod.UID, status.PodInfo.PodUID)
			cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionResumed))
			require.NotNil(t, cond)
			require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimDrift, cond.Reason)
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), donor))
			require.True(t, holdsReclaimLock(donor, box))
			if tt.locked {
				require.Equal(t, lockVersion, donor.ResourceVersion)
			}
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), pod))
			require.True(t, metav1.IsControlledBy(pod, box))
			require.NotContains(t, pod.Labels, agentsv1alpha1.AnnotationOwner)
		})
	}

	idleProbe := func(cmd string) []agentsv1alpha1.Probe {
		return []agentsv1alpha1.Probe{{Name: "idle", Probe: corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{cmd}}},
		}}}
	}
	for _, tt := range []struct {
		name   string
		node   string
		probes []agentsv1alpha1.Probe
		adopt  bool
	}{
		{"identical probes on virtual node", "vk", idleProbe("check-idle"), true},
		{"missing probe on virtual node", "vk", nil, false},
		{"different command on virtual node", "vk", idleProbe("pool-idle"), false},
		{"missing node cannot confirm probe update support", "gone", nil, false},
		{"different command on real node", "worker", idleProbe("pool-idle"), true},
	} {
		for _, retry := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/retry=%t", tt.name, retry), func(t *testing.T) {
				enableProbeGate(t)
				enableKruiseGate(t)
				box, donor, pod := reclaimObjects()
				// Probes may differ even with identical Pod template hashes.
				box.Spec.Probes, donor.Spec.Probes = idleProbe("check-idle"), tt.probes
				donor.Status.NodeName, pod.Spec.NodeName = tt.node, tt.node
				if retry {
					seedReclaimAdoption(t, box, donor, pod)
					lockReclaimDonor(box, donor)
				}
				cli := reclaimTestClient(t, box, donor, pod, virtualNode("vk"), realNode("worker"))
				status := box.Status.DeepCopy()
				control := NewReclaimControl(cli, record.NewFakeRecorder(10))
				handled, err := control.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status})
				require.NoError(t, err)
				require.Equal(t, !retry || tt.adopt, handled)
				if !tt.adopt {
					requireNoAdoption(t, cli, box, donor, pod, status)
					return
				}
				require.Equal(t, pod.UID, status.PodInfo.PodUID)
				require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(pod), pod))
				require.True(t, utils.IsPodOwnedBySandbox(pod, box))
			})
		}
	}

	t.Run("a competing donor lock wins over a saved marker", func(t *testing.T) {
		ctx := t.Context()
		box, donor, pod := reclaimObjects()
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
		box, donor, pod := reclaimObjects()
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
		box, donor, pod := reclaimObjects()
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

func TestReclaimResumeRequeueAfter(t *testing.T) {
	now := time.Unix(1_000, 0)
	tests := []struct {
		name          string
		elapsed       time.Duration
		upgradeReason string
		resumed       bool
		noTimestamp   bool
		want          time.Duration
	}{
		{name: "checks periodically", want: time.Second},
		{name: "checks at the remaining deadline", elapsed: reclaimPoolWait - 500*time.Millisecond, want: 500 * time.Millisecond},
		{name: "checks promptly if the deadline passed during reconcile", elapsed: reclaimPoolWait, want: time.Millisecond},
		{name: "also schedules retries when an upgrade first resumes the Sandbox", upgradeReason: agentsv1alpha1.SandboxUpgradingReasonResuming, want: time.Second},
		{name: "does not poll once the upgrade is past resuming", upgradeReason: agentsv1alpha1.SandboxUpgradingReasonUpgradePod},
		{name: "does not poll after successful resume", resumed: true},
		{name: "waits when the transition timestamp is missing", noTimestamp: true, want: time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := reclaimBox()
			cond := &box.Status.Conditions[0]
			cond.Reason = agentsv1alpha1.SandboxResumeReasonReclaimNoStock
			cond.LastTransitionTime = metav1.NewTime(now.Add(-tt.elapsed))
			if tt.noTimestamp {
				cond.LastTransitionTime = metav1.Time{}
			}
			if tt.resumed {
				cond.Status = metav1.ConditionTrue
			}
			if tt.upgradeReason != "" {
				box.Status.Phase = agentsv1alpha1.SandboxUpgrading
				box.Status.Conditions = append(box.Status.Conditions, metav1.Condition{
					Type: string(agentsv1alpha1.SandboxConditionUpgrading), Reason: tt.upgradeReason,
				})
			}
			require.Equal(t, tt.want, ReclaimResumeRequeueAfter(box, &box.Status, now))
		})
	}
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
			box, donor, pod := reclaimObjects()
			if tt.stage != "" {
				seedReclaimAdoption(t, box, donor, pod)
			}
			switch tt.stage {
			case "terminating", "bound":
				lockReclaimDonor(box, donor)
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}
				if tt.stage == "terminating" {
					now := metav1.Now()
					box.DeletionTimestamp = &now
					box.Finalizers = []string{SandboxFinalizer}
				} else {
					box.Status.PodInfo = agentsv1alpha1.PodInfo{Name: pod.Name, PodUID: pod.UID}
					box.Status.ReclaimCount = 2 // Prior successful resumes.
				}
			case "locked":
				enableProbeGate(t)
				enableKruiseGate(t)
				box.Spec.Probes = []agentsv1alpha1.Probe{{Name: "idle"}}
				donor.Status.NodeName = "worker"
				lockReclaimDonor(box, donor)
			case "cancelled":
				lockReclaimDonor(box, donor)
				box.Spec.PauseStrategy.Type = agentsv1alpha1.PauseStrategyStop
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
			control := NewReclaimControl(cli, record.NewFakeRecorder(20))
			status := box.Status.DeepCopy()
			handled, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: status})
			require.ErrorIs(t, err, errBoom)
			require.ErrorContains(t, err, tt.message)
			require.NotErrorIs(t, err, claimengine.ErrNoReclaimCandidate)
			require.False(t, handled)

			stored := &agentsv1alpha1.Sandbox{}
			require.NoError(t, base.Get(ctx, client.ObjectKeyFromObject(box), stored))
			require.Equal(t, stored.Status.PodInfo, status.PodInfo)
			require.Equal(t, stored.Status.ReclaimCount, status.ReclaimCount)
			raw := stored.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]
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

func TestReclaimUpdateFailure(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "pod", errors.New("denied"))
	for _, tt := range []struct {
		name     string
		err      error
		fallback bool
	}{
		{"transient write", apierrors.NewTooManyRequests("try again", 1), false},
		{"permission denied", forbidden, false},
		{"malformed patch", apierrors.NewBadRequest("invalid patch"), false},
		{"resize denied", &inplaceupdate.ResizeNotSupportedError{Err: forbidden}, false},
		{"resize unsupported", &inplaceupdate.ResizeNotSupportedError{Err: apierrors.NewBadRequest("resize disabled")}, true},
		{"resize infeasible", &inplaceupdate.ResizeInfeasibleError{Err: forbidden}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			box, _, pod := reclaimObjects()
			pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}
			box.Status.Conditions[0].Reason = agentsv1alpha1.SandboxResumeReasonReclaimDrift
			box.Status.PodInfo = agentsv1alpha1.PodInfo{Name: pod.Name, PodUID: pod.UID}
			pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = "old"
			cli := interceptor.NewClient(reclaimTestClient(t, box, pod), interceptor.Funcs{
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return tt.err
				},
			})
			control := NewCommonControl(SandboxControlArgs{Client: cli, Recorder: record.NewFakeRecorder(10)})
			status := box.Status.DeepCopy()
			err := control.EnsureSandboxResumed(t.Context(), EnsureFuncArgs{Box: box, Pod: pod, NewStatus: status})
			if tt.fallback {
				require.NoError(t, err)
				require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimColdStart, status.Conditions[0].Reason)
			} else {
				require.ErrorIs(t, err, tt.err)
				require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimDrift, status.Conditions[0].Reason)
			}
			require.Equal(t, agentsv1alpha1.SandboxResuming, status.Phase)
			require.Zero(t, status.ReclaimCount)
		})
	}
}

func TestReclaimAdoptAfterTimeoutSkipsPoolLookup(t *testing.T) {
	box := reclaimBox()
	sandboxobservation.Condition(&box.Status, string(agentsv1alpha1.SandboxConditionResumed)).LastTransitionTime =
		metav1.NewTime(time.Now().Add(-time.Hour))
	cli := interceptor.NewClient(reclaimTestClient(t, box), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			t.Fatal("timeout fallback must not read the pool")
			return nil
		},
	})
	recorder := record.NewFakeRecorder(20)
	control := NewReclaimControl(cli, recorder)
	status := box.Status.DeepCopy()
	handled, err := control.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status})
	require.NoError(t, err)
	require.False(t, handled)
	require.Contains(t, recordedReclaimEvents(recorder), agentsv1alpha1.SandboxResumeReasonReclaimTimeout)
}

func TestReclaimSkipsUndeliverablePod(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(box, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod)
	}{
		{"donor declares a claim template", func(_, donor *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
		}},
		{"Pod carries a PVC", func(_, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Spec.Volumes = reclaimPVCVolumes()
		}},
		{"missing template hash", func(_, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			delete(pod.Labels, agentsv1alpha1.PodLabelTemplateHash)
		}},
		{"runtime TLS port differs", func(_, donor *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			metav1.SetMetaDataAnnotation(&donor.ObjectMeta, agentsv1alpha1.AnnotationRuntimeTLSPort, "49984")
		}},
		{"Recreate revision drift", func(box, _ *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			box.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate}
		}},
		{"CheckpointRestore revision drift", func(box, _ *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			box.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyCheckpointRestore}
		}},
		{"immutable environment", func(box, _ *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			box.Spec.Template.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "STAGE", Value: "prod"}}
		}},
		{"init image changes", func(box, donor *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			donor.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "init:v1"}}
			box.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "init:v2"}}
		}},
		{"non-resizable storage", func(box, donor *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")}
			donor.Spec.Template.Spec.Containers[0].Resources = pod.Spec.Containers[0].Resources
			box.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceEphemeralStorage: resource.MustParse("2Gi")}
		}},
		{"CPU request exceeds retained donor limit", func(box, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}
			pod.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("300m")}
			box.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("400m")}
		}},
		{"retained limit would make the merged Pod Guaranteed", func(box, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
			}
			box.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")}
		}},
		{"memory downscale", func(box, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			box.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")}
			pod.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")}
		}},
		{"resize changes QoS", func(box, _ *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			box.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")}
		}},
	} {
		for _, retry := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/retry=%t", tt.name, retry), func(t *testing.T) {
				box, donor, pod := reclaimObjects()
				tt.setup(box, donor, pod)
				if retry {
					seedReclaimAdoption(t, box, donor, pod)
					lockReclaimDonor(box, donor)
				}
				cli := reclaimTestClient(t, box, donor, pod)
				control := NewReclaimControl(cli, record.NewFakeRecorder(20))
				// A template update can coincide with resume. The old revision still matches the donor.
				status := box.Status.DeepCopy()
				status.UpdateRevision = "rev-2"
				handled, err := control.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status})
				require.NoError(t, err)
				require.Equal(t, !retry, handled)
				if !retry {
					require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimNoStock, status.Conditions[0].Reason)
				}
				requireNoAdoption(t, cli, box, donor, pod, status)
			})
		}
	}
}

func TestReleaseStaleReclaimDonorLock(t *testing.T) {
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
			receiver, donor, pod := reclaimObjects()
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
			_, err := ReleaseStaleReclaimDonorLock(ctx, interceptor.NewClient(cli, funcs), rec, donor)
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

func TestReclaimControl_AdoptPooledPod_DiscardsMalformedMarker(t *testing.T) {
	for _, marker := range []string{
		"donor", `{"donorName":`, `{"donorName":"donor"}`,
		`{"donorUID":"donor-uid","podName":"donor-pod","podUID":"pod-uid"}`,
	} {
		t.Run(marker, func(t *testing.T) {
			box := reclaimBox()
			metav1.SetMetaDataAnnotation(&box.ObjectMeta, agentsv1alpha1.AnnotationReclaimAdoptedFrom, marker)
			cli := reclaimTestClient(t, box)
			rec := record.NewFakeRecorder(10)
			control := NewReclaimControl(cli, rec)
			handled, err := control.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
			require.NoError(t, err)
			require.False(t, handled)
			stored := &agentsv1alpha1.Sandbox{}
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(box), stored))
			require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
			require.Contains(t, recordedReclaimEvents(rec), agentsv1alpha1.SandboxResumeReasonReclaimFailed)
		})
	}
}
