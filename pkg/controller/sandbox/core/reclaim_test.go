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
)

func reclaimTestClient(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).
		WithStatusSubresource(&agentsv1alpha1.Sandbox{}).WithObjects(objects...).Build()
}

// reclaimDonor builds a warm pool sandbox together with the Pod serving it. The Pod
// is deliberately named independently of its sandbox so the tests exercise the
// decoupled name path rather than the historical coincidence.
func reclaimDonor(runtimes []agentsv1alpha1.RuntimeConfig) (*agentsv1alpha1.Sandbox, *corev1.Pod) {
	donor := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "donor",
			Namespace:         "default",
			UID:               "donor-uid",
			CreationTimestamp: metav1.Now(),
			Labels:            map[string]string{agentsv1alpha1.LabelSandboxPool: "pool-a"},
		},
		Spec: agentsv1alpha1.SandboxSpec{Runtimes: runtimes},
	}
	pool := &agentsv1alpha1.SandboxSet{ObjectMeta: metav1.ObjectMeta{Name: "pool-a", UID: "sbs-uid"}}
	donor.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(pool, agentsv1alpha1.SandboxSetControllerKind)}
	donor.Status.Phase = agentsv1alpha1.SandboxRunning
	donor.Status.PodInfo = agentsv1alpha1.PodInfo{Name: "donor-pod", PodIP: "10.0.0.9", PodUID: "donor-pod-uid"}
	donor.Status.Conditions = []metav1.Condition{{
		Type:               string(agentsv1alpha1.SandboxConditionReady),
		Status:             metav1.ConditionTrue,
		Reason:             "Ready",
		LastTransitionTime: metav1.Now(),
	}}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "donor-pod",
			UID:             "donor-pod-uid",
			Namespace:       "default",
			Labels:          map[string]string{agentsv1alpha1.PodLabelTemplateHash: "rev-1"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(donor, sandboxControllerKind)},
		},
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.PodIP = "10.0.0.9"
	return donor, pod
}

// reclaimBox builds the paused sandbox that is resuming with the Reclaim strategy.
func reclaimBox(runtimes []agentsv1alpha1.RuntimeConfig, poolLabel bool) *agentsv1alpha1.Sandbox {
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "my-box",
			Namespace: "default",
			UID:       "box-uid",
		},
		Spec: agentsv1alpha1.SandboxSpec{
			Runtimes: runtimes,
			PauseStrategy: &agentsv1alpha1.PauseStrategy{
				Type: agentsv1alpha1.PauseStrategyReclaim,
			},
		},
	}
	if poolLabel {
		box.Labels = map[string]string{agentsv1alpha1.LabelSandboxPool: "pool-a"}
	}
	box.Status.Phase = agentsv1alpha1.SandboxResuming
	box.Status.UpdateRevision = "rev-1"
	box.Status.Conditions = []metav1.Condition{{
		Type:               string(agentsv1alpha1.SandboxConditionResumed),
		Status:             metav1.ConditionFalse,
		Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
		LastTransitionTime: metav1.Now(),
	}}
	return box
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
	runtimes := []agentsv1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}

	t.Run("recovers the transferred pod before deleting the donor", func(t *testing.T) {
		ctx := t.Context()
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		box.Generation = 1
		box.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyRecreate}
		// An explicit upgrade policy skips automatic image and label updates.
		box.Spec.Template = &corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{agentsv1alpha1.AnnotationOwner: "user-a"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Image: "app:v1"}}},
		}
		pod.Spec.Containers = []corev1.Container{{Name: "main", Image: "app:v2"}}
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
		require.EqualValues(t, 1, newStatus.ReclaimCount)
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
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), &agentsv1alpha1.Sandbox{}))

		stored.Status = *recovered
		require.NoError(t, cli.Status().Update(ctx, stored))
		handled, err = control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: stored, NewStatus: stored.Status.DeepCopy(), Pod: adoptedPod})
		require.NoError(t, err)
		require.False(t, handled, "ordinary resume can now finish")
		require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(donor), &agentsv1alpha1.Sandbox{})))
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), stored))
		require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		require.EqualValues(t, 1, stored.Status.ReclaimCount)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), adoptedPod))
	})

	t.Run("no origin pool falls back immediately", func(t *testing.T) {
		box := reclaimBox(runtimes, false)
		donor, pod := reclaimDonor(runtimes)
		recorder := record.NewFakeRecorder(10)
		control := NewReclaimControl(reclaimTestClient(t, box, donor, pod), recorder)
		status := box.Status.DeepCopy()
		handled, err := control.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status})
		require.NoError(t, err)
		require.False(t, handled)
		require.Zero(t, status.ReclaimCount)
		require.Zero(t, ReclaimResumeRequeueAfter(box, status, time.Now()))
		require.True(t, eventsContain(drainEvents(recorder), agentsv1alpha1.SandboxResumeReasonReclaimNoStock))
	})

	t.Run("missing approver leaves the donor available", func(t *testing.T) {
		box := reclaimBox(runtimes, true)
		box.Labels[agentsv1alpha1.AnnotationExternalSandboxWebhook] = "true"
		donor, pod := reclaimDonor(runtimes)
		cli := reclaimTestClient(t, box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(10))
		status := box.Status.DeepCopy()
		_, err := control.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status})
		require.ErrorIs(t, err, externalhook.ErrMisconfigured)
		require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(donor), donor))
		require.Empty(t, donor.Annotations[agentsv1alpha1.AnnotationLock])
		require.Zero(t, status.ReclaimCount)
	})

	t.Run("an incompatible donor leaves the resume waiting", func(t *testing.T) {
		// The donor lacks the CSI runtime, so it cannot serve the original sandbox's
		// on-demand mounts and must not be adopted.
		donor, pod := reclaimDonor([]agentsv1alpha1.RuntimeConfig{{Name: "agent-runtime"}})
		box := reclaimBox(runtimes, true)
		cli := reclaimTestClient(t, box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		newStatus.Conditions[0].LastTransitionTime = metav1.Time{}
		handled, err := control.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: newStatus})
		require.NoError(t, err)
		require.False(t, newStatus.Conditions[0].LastTransitionTime.IsZero())
		require.True(t, handled)
		require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
			sandboxobservation.Condition(newStatus, string(agentsv1alpha1.SandboxConditionResumed)).Reason)
		require.Zero(t, newStatus.ReclaimCount)
		require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(donor), donor))
		require.Empty(t, donor.Annotations[agentsv1alpha1.AnnotationLock])
	})

	t.Run("a non-reclaim sandbox is never adopted", func(t *testing.T) {
		box := reclaimBox(runtimes, true)
		box.Spec.PauseStrategy.Type = agentsv1alpha1.PauseStrategyStop
		cli := reclaimTestClient(t, box)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(context.Background(), EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err != nil {
			t.Fatalf("AdoptPooledPod() error = %v", err)
		}
		if adopted {
			t.Error("AdoptPooledPod() adopted for a Stop strategy sandbox")
		}
	})

	for _, tt := range []struct {
		name  string
		setup func(*agentsv1alpha1.Sandbox)
	}{
		{"PVC template", func(box *agentsv1alpha1.Sandbox) {
			box.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{ObjectMeta: metav1.ObjectMeta{Name: "data"}}}
		}},
		{"direct PVC", func(box *agentsv1alpha1.Sandbox) {
			box.Spec.Template = &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
				Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "existing-data"}},
			}}}}
		}},
	} {
		t.Run(tt.name+" falls back without locking the donor", func(t *testing.T) {
			box := reclaimBox(runtimes, true)
			tt.setup(box)
			donor, pod := reclaimDonor(runtimes)
			cli := reclaimTestClient(t, box, donor, pod)
			control := NewReclaimControl(cli, record.NewFakeRecorder(10))
			status := box.Status.DeepCopy()
			handled, err := control.AdoptPooledPod(t.Context(), EnsureFuncArgs{Box: box, NewStatus: status})
			require.NoError(t, err)
			require.False(t, handled)
			require.Zero(t, status.ReclaimCount)
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(donor), donor))
			require.Empty(t, donor.Annotations[agentsv1alpha1.AnnotationLock])
			require.NoError(t, cli.Get(t.Context(), client.ObjectKeyFromObject(pod), pod))
			require.True(t, metav1.IsControlledBy(pod, donor))
		})
	}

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
			donor, pod := reclaimDonor(runtimes)
			box := reclaimBox(runtimes, true)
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

	t.Run("a competing donor lock wins over a saved marker", func(t *testing.T) {
		ctx := t.Context()
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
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

	for _, tt := range []struct {
		name   string
		mutate func(*agentsv1alpha1.Sandbox)
	}{
		{"Pod disappeared", nil},
		{"origin pool changed", func(box *agentsv1alpha1.Sandbox) {
			box.Labels[agentsv1alpha1.LabelSandboxPool] = "pool-b"
		}},
		{"receiver now requires an unavailable approver", func(box *agentsv1alpha1.Sandbox) {
			box.Labels[agentsv1alpha1.AnnotationExternalSandboxWebhook] = "true"
		}},
		{"runtime changed", func(box *agentsv1alpha1.Sandbox) { box.Spec.Runtimes = nil }},
	} {
		t.Run("releases the saved donor when "+tt.name, func(t *testing.T) {
			ctx := t.Context()
			donor, pod := reclaimDonor(runtimes)
			box := reclaimBox(runtimes, true)
			seedReclaimAdoption(t, box, donor, pod)
			lockReclaimDonor(box, donor)
			objects := []client.Object{box, donor}
			if tt.mutate != nil {
				tt.mutate(box)
				objects = append(objects, pod)
			}
			cli := reclaimTestClient(t, objects...)
			control := NewReclaimControl(cli, record.NewFakeRecorder(10))
			handled, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
			require.NoError(t, err)
			require.False(t, handled)
			require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
			require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
			err = cli.Get(ctx, client.ObjectKeyFromObject(donor), donor)
			if tt.mutate == nil {
				require.True(t, apierrors.IsNotFound(err), "a donor without a Pod cannot return to the pool")
				return
			}
			require.NoError(t, err)
			require.Empty(t, donor.Annotations[agentsv1alpha1.AnnotationLock])
		})
	}

	t.Run("keeps a new donor with a reused name", func(t *testing.T) {
		ctx := t.Context()
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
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
		name    string
		elapsed time.Duration
		upgrade bool
		mutate  func(*agentsv1alpha1.SandboxStatus, *metav1.Condition)
		want    time.Duration
	}{
		{name: "checks periodically", want: time.Second},
		{name: "checks at the remaining deadline", elapsed: reclaimPoolWait - 500*time.Millisecond, want: 500 * time.Millisecond},
		{name: "checks promptly if the deadline passed during reconcile", elapsed: reclaimPoolWait, want: time.Millisecond},
		{name: "also schedules retries when an upgrade first resumes the Sandbox", upgrade: true, want: time.Second},
		{name: "does not poll once the upgrade is past resuming", upgrade: true, mutate: func(status *agentsv1alpha1.SandboxStatus, _ *metav1.Condition) {
			sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionUpgrading)).Reason = agentsv1alpha1.SandboxUpgradingReasonUpgradePod
		}},
		{name: "does not poll after successful resume", mutate: func(_ *agentsv1alpha1.SandboxStatus, cond *metav1.Condition) {
			cond.Status = metav1.ConditionTrue
		}},
		{name: "waits when the transition timestamp is missing", want: time.Second, mutate: func(_ *agentsv1alpha1.SandboxStatus, cond *metav1.Condition) {
			cond.LastTransitionTime = metav1.Time{}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := reclaimBox(nil, true)
			status := box.Status.DeepCopy()
			cond := sandboxobservation.Condition(status, string(agentsv1alpha1.SandboxConditionResumed))
			cond.Reason = agentsv1alpha1.SandboxResumeReasonReclaimNoStock
			cond.LastTransitionTime = metav1.NewTime(now.Add(-tt.elapsed))
			if tt.upgrade {
				status.Phase = agentsv1alpha1.SandboxUpgrading
				status.Conditions = append(status.Conditions, metav1.Condition{
					Type:   string(agentsv1alpha1.SandboxConditionUpgrading),
					Reason: agentsv1alpha1.SandboxUpgradingReasonResuming,
				})
			}
			if tt.mutate != nil {
				tt.mutate(status, cond)
			}
			require.Equal(t, tt.want, ReclaimResumeRequeueAfter(box, status, now))
		})
	}
}

func drainEvents(rec *record.FakeRecorder) []string {
	var out []string
	for {
		select {
		case e := <-rec.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func eventsContain(events []string, substr string) bool {
	for _, e := range events {
		if strings.Contains(e, substr) {
			return true
		}
	}
	return false
}

func TestReclaimControl_AdoptPooledPod_APIFailures(t *testing.T) {
	runtimes := []agentsv1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}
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
		{name: "recovery donor read", stage: "marked", fail: "get donor", message: "read reclaim donor", marker: true},
		{name: "recovery Pod read", stage: "marked", fail: "get pod", message: "read reclaim pod", marker: true},
		{name: "donor unlock", stage: "cancelled", fail: "update", message: "release reclaim donor", marker: true, locked: true},
		{name: "donor deletion", stage: "bound", fail: "delete", message: "failed to orphan-delete reclaim donor", marker: true, locked: true},
		{name: "donor deletion during receiver termination", stage: "terminating", fail: "delete", message: "failed to orphan-delete reclaim donor", marker: true, locked: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			box := reclaimBox(runtimes, true)
			donor, pod := reclaimDonor(runtimes)
			if tt.stage != "" {
				seedReclaimAdoption(t, box, donor, pod)
			}
			switch tt.stage {
			case "terminating":
				lockReclaimDonor(box, donor)
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}
				now := metav1.Now()
				box.DeletionTimestamp = &now
				box.Finalizers = []string{SandboxFinalizer}
			case "bound":
				lockReclaimDonor(box, donor)
				pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}
				box.Status.PodInfo = agentsv1alpha1.PodInfo{Name: pod.Name, PodUID: pod.UID}
				box.Status.ReclaimCount = 1
			case "cancelled":
				lockReclaimDonor(box, donor)
				box.Spec.PauseStrategy.Type = agentsv1alpha1.PauseStrategyStop
			}

			base := reclaimTestClient(t, box, donor, pod)
			cli := interceptor.NewClient(base, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					_, isPod := obj.(*corev1.Pod)
					if (tt.fail == "pod patch" && isPod) || (tt.fail == "sandbox patch" && !isPod) {
						return errBoom
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if tt.fail == "list" {
						return errBoom
					}
					return c.List(ctx, list, opts...)
				},
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if (tt.fail == "get donor" && key == client.ObjectKeyFromObject(donor)) ||
						(tt.fail == "get pod" && key == client.ObjectKeyFromObject(pod)) {
						return errBoom
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if tt.fail == "update" {
						return errBoom
					}
					return c.Update(ctx, obj, opts...)
				},
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if tt.fail == "delete" {
						return errBoom
					}
					return c.Delete(ctx, obj, opts...)
				},
			})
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

func TestReclaimAdoptAfterTimeoutSkipsPoolLookup(t *testing.T) {
	box := reclaimBox(nil, true)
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
	require.True(t, eventsContain(drainEvents(recorder), agentsv1alpha1.SandboxResumeReasonReclaimTimeout))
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
			pod.Spec.Volumes = []corev1.Volume{{
				Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pool-data"}},
			}}
		}},
		{"missing template hash", func(_, _ *agentsv1alpha1.Sandbox, pod *corev1.Pod) {
			delete(pod.Labels, agentsv1alpha1.PodLabelTemplateHash)
		}},
		{"runtime TLS port differs", func(_, donor *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			metav1.SetMetaDataAnnotation(&donor.ObjectMeta, agentsv1alpha1.AnnotationRuntimeTLSPort, "49984")
		}},
		{"automatic image replacement", func(box, _ *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			box.Spec.Template.Spec.Containers[0].Image = "busybox:stable"
		}},
		{"resize changes QoS", func(box, _ *agentsv1alpha1.Sandbox, _ *corev1.Pod) {
			box.Spec.Template.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m")}
		}},
	} {
		for _, retry := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/retry=%t", tt.name, retry), func(t *testing.T) {
				box := reclaimBox(nil, true)
				donor, pod := reclaimDonor(nil)
				pod.Spec.Containers = []corev1.Container{{Name: "main", Image: "busybox"}}
				box.Spec.Template = &corev1.PodTemplateSpec{Spec: *pod.Spec.DeepCopy()}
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
				require.Zero(t, status.ReclaimCount)
				require.Empty(t, status.PodInfo.Name)
				require.Equal(t, !retry, handled)
				if !retry {
					require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimNoStock, status.Conditions[0].Reason)
				}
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
			})
		}
	}
}

func TestReleaseStaleReclaimDonorLock(t *testing.T) {
	for _, tt := range []struct {
		name                string
		state               string
		keepLock, wantEvent bool
	}{
		{name: "receiver gone", state: "gone", wantEvent: true},
		{name: "receiver recreated", state: "replaced"},
		{name: "receiver moved on to a different donor", state: "another donor"},
		{name: "Pod already transferred", state: "transferred"},
		{name: "adoption in flight", keepLock: true},
		{name: "receiver deleting", state: "deleting", keepLock: true},
		{name: "receiver without marker", state: "unmarked"},
		{name: "receiver read failure", state: "read error", keepLock: true},
		{name: "donor deleted mid-release", state: "donor gone"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			receiver := reclaimBox(nil, true)
			donor, pod := reclaimDonor(nil)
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
			case "donor gone":
				funcs.Update = func(ctx context.Context, cli client.WithWatch, obj client.Object, _ ...client.UpdateOption) error {
					require.NoError(t, cli.Delete(ctx, obj))
					return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxes"}, obj.GetName())
				}
			}
			objects := []client.Object{donor, pod}
			if tt.state != "gone" && tt.state != "donor gone" && tt.state != "transferred" {
				objects = append(objects, receiver)
			}
			cli := reclaimTestClient(t, objects...)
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
			case tt.state == "donor gone":
				require.True(t, apierrors.IsNotFound(err))
				require.Empty(t, drainEvents(rec))
			case tt.keepLock:
				require.NoError(t, err)
				require.Equal(t, originalAnnotations, stored.Annotations)
			default:
				require.NoError(t, err)
				require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationLock])
				require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationOwner])
				require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf])
				if tt.wantEvent {
					require.True(t, eventsContain(drainEvents(rec), "released reclaim lock"))
				}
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
			box := reclaimBox(nil, true)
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
			require.True(t, eventsContain(drainEvents(rec), agentsv1alpha1.SandboxResumeReasonReclaimFailed))
		})
	}
}
