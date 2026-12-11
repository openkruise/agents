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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
)

func reclaimTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := agentsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add agents scheme: %v", err)
	}
	return scheme
}

func controllerRef(kind schema.GroupVersionKind, name string, uid types.UID) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: kind.GroupVersion().String(),
		Kind:       kind.Kind,
		Name:       name,
		UID:        uid,
		Controller: func() *bool { b := true; return &b }(),
	}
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
	donor.OwnerReferences = []metav1.OwnerReference{
		controllerRef(agentsv1alpha1.SandboxSetControllerKind, "pool-a", "sbs-uid"),
	}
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
			OwnerReferences: []metav1.OwnerReference{controllerRef(agentsv1alpha1.SandboxControllerKind, "donor", "donor-uid")},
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
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(box, donor, pod).
			WithStatusSubresource(box, donor).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(context.Background(), EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err != nil {
			t.Fatalf("AdoptPooledPod() error = %v", err)
		}
		if !adopted {
			t.Fatal("AdoptPooledPod() adopted = false, want true")
		}

		// The Pod keeps its donor-side name and now answers to the resuming sandbox.
		adoptedPod := &corev1.Pod{}
		if err := cli.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "donor-pod"}, adoptedPod); err != nil {
			t.Fatalf("get adopted pod: %v", err)
		}
		if ref := metav1.GetControllerOf(adoptedPod); ref == nil || ref.UID != box.UID {
			t.Errorf("pod controller ref = %+v, want uid %s", ref, box.UID)
		}
		if got := adoptedPod.Labels[agentsv1alpha1.LabelSandboxName]; got != "my-box" {
			t.Errorf("pod sandbox-name label = %q, want my-box", got)
		}
		if got := adoptedPod.Labels[agentsv1alpha1.LabelSandboxUID]; got != string(box.UID) {
			t.Errorf("pod sandbox-uid label = %q, want %s", got, box.UID)
		}

		// status.podInfo.name is the authoritative Pod identity from here on.
		if newStatus.PodInfo.Name != "donor-pod" {
			t.Errorf("podInfo.name = %q, want donor-pod", newStatus.PodInfo.Name)
		}
		if newStatus.PodInfo.PodIP != "10.0.0.9" {
			t.Errorf("podInfo.podIP = %q, want 10.0.0.9", newStatus.PodInfo.PodIP)
		}
		if newStatus.ReclaimCount != 1 {
			t.Errorf("reclaimCount = %d, want 1", newStatus.ReclaimCount)
		}
		cond := &metav1.Condition{}
		for i := range newStatus.Conditions {
			if newStatus.Conditions[i].Type == string(agentsv1alpha1.SandboxConditionResumed) {
				cond = &newStatus.Conditions[i]
			}
		}
		if cond.Status != metav1.ConditionFalse || cond.Reason != agentsv1alpha1.SandboxResumeReasonReclaimAdopt {
			t.Errorf("resumed condition = %s/%s, want False/%s",
				cond.Status, cond.Reason, agentsv1alpha1.SandboxResumeReasonReclaimAdopt)
		}

		// Simulate the owner change succeeding but status persistence failing.
		ctx := t.Context()
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), &agentsv1alpha1.Sandbox{}))
		stored := &agentsv1alpha1.Sandbox{}
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), stored))
		require.Empty(t, stored.Status.PodInfo.Name)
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

	t.Run("reports drift instead of hiding it", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		pod.Labels[agentsv1alpha1.PodLabelTemplateHash] = "rev-2"
		box := reclaimBox(runtimes, true)
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(box, donor, pod).WithStatusSubresource(box, donor).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(context.Background(), EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err != nil {
			t.Fatalf("AdoptPooledPod() error = %v", err)
		}
		if !adopted {
			t.Fatal("AdoptPooledPod() adopted = false, want true")
		}
		var reason string
		for i := range newStatus.Conditions {
			if newStatus.Conditions[i].Type == string(agentsv1alpha1.SandboxConditionResumed) {
				reason = newStatus.Conditions[i].Reason
			}
		}
		if reason != agentsv1alpha1.SandboxResumeReasonReclaimDrift {
			t.Errorf("resumed reason = %q, want %q", reason, agentsv1alpha1.SandboxResumeReasonReclaimDrift)
		}
	})

	t.Run("no pool configured falls back without error", func(t *testing.T) {
		box := reclaimBox(runtimes, false)
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box).WithStatusSubresource(box).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(context.Background(), EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err != nil {
			t.Fatalf("AdoptPooledPod() error = %v", err)
		}
		if adopted {
			t.Error("AdoptPooledPod() adopted = true without a pool, want false")
		}
		if newStatus.ReclaimCount != 0 {
			t.Errorf("reclaimCount = %d, want 0", newStatus.ReclaimCount)
		}
	})

	t.Run("an incompatible donor leaves the resume waiting", func(t *testing.T) {
		// The donor lacks the CSI runtime, so it cannot serve the original sandbox's
		// on-demand mounts and must not be adopted.
		donor, pod := reclaimDonor([]agentsv1alpha1.RuntimeConfig{{Name: "agent-runtime"}})
		box := reclaimBox(runtimes, true)
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(box, donor, pod).WithStatusSubresource(box, donor).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		handled, err := control.AdoptPooledPod(context.Background(), EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err != nil {
			t.Fatalf("AdoptPooledPod() error = %v", err)
		}
		require.True(t, handled)
		require.Equal(t, agentsv1alpha1.SandboxResumeReasonReclaimNoStock,
			utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionResumed)).Reason)
		require.Zero(t, newStatus.ReclaimCount)
		// The donor stays in the pool untouched.
		kept := &agentsv1alpha1.Sandbox{}
		if err := cli.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "donor"}, kept); err != nil {
			t.Fatalf("get donor: %v", err)
		}
		if kept.Annotations[agentsv1alpha1.AnnotationLock] != "" {
			t.Errorf("donor lock = %q, want empty", kept.Annotations[agentsv1alpha1.AnnotationLock])
		}
	})

	t.Run("a non-reclaim sandbox is never adopted", func(t *testing.T) {
		box := reclaimBox(runtimes, true)
		box.Spec.PauseStrategy.Type = agentsv1alpha1.PauseStrategyStop
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(box).WithStatusSubresource(box).Build()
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

	t.Run("a sandbox carrying PVC templates is never adopted", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		// pod.spec.volumes is immutable, so an adopted Pod could never mount these.
		// The SandboxSet webhook rejects the combination; this covers a sandbox
		// created directly, which must degrade to a cold start instead.
		box.Spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{
			ObjectMeta: metav1.ObjectMeta{Name: "data"},
		}}
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(box, donor, pod).WithStatusSubresource(box, donor).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(context.Background(), EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err != nil {
			t.Fatalf("AdoptPooledPod() error = %v", err)
		}
		if adopted {
			t.Error("AdoptPooledPod() adopted a donor for a sandbox with volumeClaimTemplates")
		}
		if newStatus.ReclaimCount != 0 {
			t.Errorf("reclaimCount = %d, want 0", newStatus.ReclaimCount)
		}
		// The donor stays in the pool, untouched and unlocked.
		kept := &agentsv1alpha1.Sandbox{}
		if err := cli.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "donor"}, kept); err != nil {
			t.Fatalf("get donor: %v", err)
		}
		if kept.Annotations[agentsv1alpha1.AnnotationLock] != "" {
			t.Errorf("donor lock = %q, want empty", kept.Annotations[agentsv1alpha1.AnnotationLock])
		}
	})

	t.Run("continues when interrupted before the donor lock", func(t *testing.T) {
		ctx := t.Context()
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		seedReclaimAdoption(t, box, donor, pod)
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).
			WithObjects(box, donor, pod).WithStatusSubresource(box, donor).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))
		status := box.Status.DeepCopy()
		handled, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: status})
		require.NoError(t, err)
		require.True(t, handled)
		require.Equal(t, pod.UID, status.PodInfo.PodUID)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), donor))
		require.True(t, holdsReclaimLock(donor, box))
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(pod), pod))
		require.True(t, metav1.IsControlledBy(pod, box))
	})

	t.Run("unlocks the donor if its Pod disappeared before transfer", func(t *testing.T) {
		ctx := t.Context()
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		seedReclaimAdoption(t, box, donor, pod)
		lockReclaimDonor(box, donor)
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).
			WithObjects(box, donor).WithStatusSubresource(box, donor).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))
		handled, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
		require.NoError(t, err)
		require.False(t, handled)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
		require.Empty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), donor))
		require.Empty(t, donor.Annotations[agentsv1alpha1.AnnotationLock])
	})

	t.Run("keeps a new donor with a reused name", func(t *testing.T) {
		ctx := t.Context()
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		seedReclaimAdoption(t, box, donor, pod)
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}
		box.Status.PodInfo = agentsv1alpha1.PodInfo{Name: pod.Name, PodUID: pod.UID}
		donor.UID = "recreated-donor-uid"
		lockReclaimDonor(box, donor)
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).WithObjects(box, donor, pod).Build()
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

func TestReclaimPoolFor(t *testing.T) {
	override := "pool-b"
	tests := []struct {
		name     string
		labels   map[string]string
		strategy *agentsv1alpha1.ReclaimStrategy
		want     string
	}{
		{"explicit override wins", map[string]string{agentsv1alpha1.LabelSandboxPool: "pool-a"},
			&agentsv1alpha1.ReclaimStrategy{PoolName: &override}, "pool-b"},
		{"falls back to the pool label", map[string]string{agentsv1alpha1.LabelSandboxPool: "pool-a"},
			&agentsv1alpha1.ReclaimStrategy{}, "pool-a"},
		{"empty without either", nil, &agentsv1alpha1.ReclaimStrategy{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := &agentsv1alpha1.Sandbox{ObjectMeta: metav1.ObjectMeta{Labels: tt.labels}}
			if got := reclaimPoolFor(box, tt.strategy); got != tt.want {
				t.Errorf("reclaimPoolFor() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReclaimResumeRequeueAfter(t *testing.T) {
	now := time.Unix(1_000, 0)
	tests := []struct {
		name     string
		elapsed  time.Duration
		fallback bool
		upgrade  bool
		want     time.Duration
	}{
		{name: "checks periodically", fallback: true, want: time.Second},
		{name: "checks at the remaining deadline", elapsed: 29*time.Second + 500*time.Millisecond, fallback: true, want: 500 * time.Millisecond},
		{name: "checks promptly if the deadline passed during reconcile", elapsed: time.Minute, fallback: true, want: time.Millisecond},
		{name: "keeps checking after the deadline without fallback", elapsed: time.Minute, want: time.Second},
		{name: "also schedules retries when an upgrade first resumes the Sandbox", fallback: true, upgrade: true, want: time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			box := reclaimBox(nil, true)
			box.Spec.PauseStrategy.ReclaimStrategy = &agentsv1alpha1.ReclaimStrategy{CreateOnNoStock: &tt.fallback}
			status := box.Status.DeepCopy()
			cond := utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionResumed))
			cond.Reason = agentsv1alpha1.SandboxResumeReasonReclaimNoStock
			cond.LastTransitionTime = metav1.NewTime(now.Add(-tt.elapsed))
			if tt.upgrade {
				status.Phase = agentsv1alpha1.SandboxUpgrading
				status.Conditions = append(status.Conditions, metav1.Condition{
					Type:   string(agentsv1alpha1.SandboxConditionUpgrading),
					Reason: agentsv1alpha1.SandboxUpgradingReasonResuming,
				})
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

// TestReclaimControl_AdoptPooledPod_APIFailures drives every client failure the adopt
// sequence can hit. Each has to surface as an error so the reconcile retries: a
// swallowed failure leaves either a locked donor or a half-parented Pod behind. The
// assertions also pin the ordering — what is already persisted when a step fails is
// exactly what makes the crash-recovery paths above sufficient.
func TestReclaimControl_AdoptPooledPod_APIFailures(t *testing.T) {
	runtimes := []agentsv1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}
	ctx := context.Background()
	errBoom := errors.New("boom")

	build := func(t *testing.T, funcs *interceptor.Funcs, objs ...client.Object) client.Client {
		t.Helper()
		b := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).WithObjects(objs...)
		if funcs != nil {
			b = b.WithInterceptorFuncs(*funcs)
		}
		return b.Build()
	}
	failPatch := func(kind func(client.Object) bool) *interceptor.Funcs {
		return &interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object,
				patch client.Patch, opts ...client.PatchOption) error {
				if kind(obj) {
					return errBoom
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		}
	}
	isPod := func(obj client.Object) bool { _, ok := obj.(*corev1.Pod); return ok }
	isSandbox := func(obj client.Object) bool { _, ok := obj.(*agentsv1alpha1.Sandbox); return ok }

	t.Run("a failed adoption marker aborts before the pod is touched", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		cli := build(t, failPatch(isSandbox), box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err == nil || !strings.Contains(err.Error(), "failed to mark reclaim adoption") {
			t.Fatalf("AdoptPooledPod() error = %v, want the marker write failure", err)
		}
		if adopted {
			t.Error("AdoptPooledPod() adopted = true, want false")
		}
		untouched := &corev1.Pod{}
		if err := cli.Get(ctx, client.ObjectKeyFromObject(pod), untouched); err != nil {
			t.Fatalf("get pod: %v", err)
		}
		if ref := metav1.GetControllerOf(untouched); ref == nil || ref.Name != "donor" {
			t.Errorf("pod controller = %+v, want the donor still owning it", ref)
		}
	})

	t.Run("a failed pod reparent leaves the marker behind for recovery", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		cli := build(t, failPatch(isPod), box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		_, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err == nil || !strings.Contains(err.Error(), "failed to reparent adopted pod") {
			t.Fatalf("AdoptPooledPod() error = %v, want the reparent failure", err)
		}
		marked := &agentsv1alpha1.Sandbox{}
		if err := cli.Get(ctx, client.ObjectKeyFromObject(box), marked); err != nil {
			t.Fatalf("get sandbox: %v", err)
		}
		var marker reclaimAdoption
		require.NoError(t, json.Unmarshal([]byte(marked.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]), &marker))
		require.Equal(t, donor.UID, marker.DonorUID)
		require.Equal(t, pod.UID, marker.PodUID)
		if newStatus.PodInfo.Name != "" {
			t.Errorf("podInfo.name = %q, want it untouched", newStatus.PodInfo.Name)
		}
	})

	t.Run("a failed marker clear after donor cleanup is recoverable", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		seedReclaimAdoption(t, box, donor, pod)
		lockReclaimDonor(box, donor)
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}
		box.Status.PodInfo = agentsv1alpha1.PodInfo{Name: pod.Name, PodUID: pod.UID}
		cli := build(t, failPatch(isSandbox), box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		_, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
		require.ErrorIs(t, err, errBoom)
		require.Contains(t, err.Error(), "failed to clear reclaim marker")
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
		require.NotEmpty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
		require.True(t, apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(donor), &agentsv1alpha1.Sandbox{})))
	})

	t.Run("a failing pool listing is reported", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		cli := build(t, &interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList,
				opts ...client.ListOption) error {
				if _, ok := list.(*agentsv1alpha1.SandboxList); ok {
					return errBoom
				}
				return c.List(ctx, list, opts...)
			},
		}, box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		adopted, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
		if err == nil {
			t.Fatal("AdoptPooledPod() error = nil, want the listing failure")
		}
		if adopted {
			t.Error("AdoptPooledPod() adopted = true, want false")
		}
	})

	t.Run("a lost donor lock is reported rather than treated as no stock", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		cli := build(t, &interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object,
				opts ...client.UpdateOption) error {
				if isSandbox(obj) {
					return errBoom
				}
				return c.Update(ctx, obj, opts...)
			},
		}, box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		adopted, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
		if err == nil {
			t.Fatal("AdoptPooledPod() error = nil, want the lock failure")
		}
		if adopted || IsReclaimNoStock(err) {
			t.Errorf("AdoptPooledPod() = (%v, %v), want a retryable failure", adopted, err)
		}
	})

	t.Run("an elapsed reclaim timeout falls back without consulting the pool", func(t *testing.T) {
		box := reclaimBox(runtimes, true)
		for i := range box.Status.Conditions {
			if box.Status.Conditions[i].Type == string(agentsv1alpha1.SandboxConditionResumed) {
				box.Status.Conditions[i].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
			}
		}
		rec := record.NewFakeRecorder(20)
		cli := build(t, nil, box)
		control := NewReclaimControl(cli, rec)

		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err != nil {
			t.Fatalf("AdoptPooledPod() unexpected error = %v", err)
		}
		if adopted {
			t.Error("AdoptPooledPod() adopted = true, want the cold-start fallback")
		}
		if !eventsContain(drainEvents(rec), agentsv1alpha1.SandboxResumeReasonReclaimTimeout) {
			t.Error("expected a ReclaimTimeout warning event")
		}
	})

	t.Run("recovery reports a failed donor read", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		seedReclaimAdoption(t, box, donor, pod)
		cli := build(t, &interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
				obj client.Object, opts ...client.GetOption) error {
				if isSandbox(obj) && key.Name == donor.Name {
					return errBoom
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}, box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		adopted, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
		if err == nil || !strings.Contains(err.Error(), "read reclaim donor") {
			t.Fatalf("AdoptPooledPod() error = %v, want the donor read failure", err)
		}
		if adopted {
			t.Error("AdoptPooledPod() adopted = true, want false")
		}
	})

	t.Run("recovery retains the marker when unlocking the donor fails", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		seedReclaimAdoption(t, box, donor, pod)
		lockReclaimDonor(box, donor)
		cli := build(t, &interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if isSandbox(obj) {
					return errBoom
				}
				return c.Update(ctx, obj, opts...)
			},
		}, box, donor)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		_, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
		require.ErrorIs(t, err, errBoom)
		require.Contains(t, err.Error(), "release reclaim donor")
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
		require.NotEmpty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
	})

	t.Run("recovery retries donor deletion after the binding is published", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		seedReclaimAdoption(t, box, donor, pod)
		lockReclaimDonor(box, donor)
		pod.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)}
		box.Status.PodInfo = agentsv1alpha1.PodInfo{Name: pod.Name, PodUID: pod.UID}
		box.Status.ReclaimCount = 1
		cli := build(t, &interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if isSandbox(obj) {
					return errBoom
				}
				return c.Delete(ctx, obj, opts...)
			},
		}, box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))
		status := box.Status.DeepCopy()

		_, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: status})
		require.ErrorIs(t, err, errBoom)
		require.Contains(t, err.Error(), "failed to orphan-delete reclaim donor")
		require.EqualValues(t, 1, status.ReclaimCount)
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(box), box))
		require.NotEmpty(t, box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom])
	})

	t.Run("a donor pod without labels is still adopted and stamped", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		pod.Labels = nil
		box := reclaimBox(runtimes, true)
		cli := build(t, nil, box, donor, pod)
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(ctx, EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err != nil {
			t.Fatalf("AdoptPooledPod() unexpected error = %v", err)
		}
		if !adopted {
			t.Fatal("AdoptPooledPod() adopted = false, want true")
		}
		adoptedPod := &corev1.Pod{}
		if err := cli.Get(ctx, client.ObjectKeyFromObject(pod), adoptedPod); err != nil {
			t.Fatalf("get pod: %v", err)
		}
		if adoptedPod.Labels[agentsv1alpha1.LabelSandboxName] != box.Name {
			t.Errorf("sandbox-name label = %q, want %q",
				adoptedPod.Labels[agentsv1alpha1.LabelSandboxName], box.Name)
		}
		// No pod-template-hash survived, so there is nothing to compare and no drift
		// may be invented.
		if cond := utils.GetSandboxCondition(newStatus, string(agentsv1alpha1.SandboxConditionResumed)); cond == nil ||
			cond.Reason != agentsv1alpha1.SandboxResumeReasonReclaimAdopt {
			t.Errorf("Resumed reason = %+v, want %q", cond, agentsv1alpha1.SandboxResumeReasonReclaimAdopt)
		}
	})
}

func TestReclaimControl_ReleaseStaleReclaimDonorLock(t *testing.T) {
	runtimes := []agentsv1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}
	ctx := context.Background()

	lockedDonor := func() *agentsv1alpha1.Sandbox {
		donor, _ := reclaimDonor(runtimes)
		utils.LockSandbox(donor, "box-uid", "my-box")
		metav1.SetMetaDataAnnotation(&donor.ObjectMeta, agentsv1alpha1.AnnotationReclaimDonorOf, "my-box")
		return donor
	}
	receiverWithMarker := func() *agentsv1alpha1.Sandbox {
		box := reclaimBox(runtimes, true)
		metav1.SetMetaDataAnnotation(&box.ObjectMeta, agentsv1alpha1.AnnotationReclaimAdoptedFrom, `{"donorName":"donor"}`)
		return box
	}
	fetchDonor := func(t *testing.T, cli client.Client, donor *agentsv1alpha1.Sandbox) *agentsv1alpha1.Sandbox {
		t.Helper()
		stored := &agentsv1alpha1.Sandbox{}
		require.NoError(t, cli.Get(ctx, client.ObjectKeyFromObject(donor), stored))
		return stored
	}
	assertReleased := func(t *testing.T, stored *agentsv1alpha1.Sandbox) {
		t.Helper()
		assert.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationLock])
		assert.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationOwner])
		assert.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf])
	}
	assertKept := func(t *testing.T, stored *agentsv1alpha1.Sandbox) {
		t.Helper()
		assert.Equal(t, "box-uid", stored.Annotations[agentsv1alpha1.AnnotationLock])
		assert.Equal(t, "my-box", stored.Annotations[agentsv1alpha1.AnnotationOwner])
		assert.Equal(t, "my-box", stored.Annotations[agentsv1alpha1.AnnotationReclaimDonorOf])
	}

	t.Run("a gone receiver releases the lock", func(t *testing.T) {
		donor := lockedDonor()
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).WithObjects(donor).Build()
		rec := record.NewFakeRecorder(10)
		control := NewReclaimControl(cli, rec)

		require.NoError(t, control.ReleaseStaleReclaimDonorLock(ctx, donor))
		assertReleased(t, fetchDonor(t, cli, donor))
		select {
		case ev := <-rec.Events:
			assert.Contains(t, ev, "released reclaim lock")
		default:
			t.Fatal("expected a warning event for the released lock")
		}
	})

	t.Run("a receiver recreated under the same name releases the lock", func(t *testing.T) {
		donor := lockedDonor()
		receiver := reclaimBox(runtimes, true)
		receiver.UID = "replacement-uid"
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).
			WithObjects(donor, receiver).WithStatusSubresource(receiver).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(10))

		require.NoError(t, control.ReleaseStaleReclaimDonorLock(ctx, donor))
		assertReleased(t, fetchDonor(t, cli, donor))
	})

	t.Run("an adoption still in flight keeps the lock", func(t *testing.T) {
		donor := lockedDonor()
		receiver := receiverWithMarker()
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).
			WithObjects(donor, receiver).WithStatusSubresource(receiver).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(10))

		require.NoError(t, control.ReleaseStaleReclaimDonorLock(ctx, donor))
		assertKept(t, fetchDonor(t, cli, donor))
	})

	t.Run("a deleting receiver still owning the adoption keeps the lock", func(t *testing.T) {
		donor := lockedDonor()
		receiver := receiverWithMarker()
		now := metav1.Now()
		receiver.DeletionTimestamp = &now
		receiver.Finalizers = []string{SandboxFinalizer}
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).
			WithObjects(donor, receiver).WithStatusSubresource(receiver).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(10))

		require.NoError(t, control.ReleaseStaleReclaimDonorLock(ctx, donor))
		assertKept(t, fetchDonor(t, cli, donor))
	})

	t.Run("a receiver without a marker releases the lock", func(t *testing.T) {
		donor := lockedDonor()
		receiver := reclaimBox(runtimes, true)
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).
			WithObjects(donor, receiver).WithStatusSubresource(receiver).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(10))

		require.NoError(t, control.ReleaseStaleReclaimDonorLock(ctx, donor))
		assertReleased(t, fetchDonor(t, cli, donor))
	})

	t.Run("a receiver read failure propagates", func(t *testing.T) {
		donor := lockedDonor()
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).
			WithObjects(donor).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*agentsv1alpha1.Sandbox); ok && key.Name == "my-box" {
						return errors.New("cache unavailable")
					}
					return c.Get(ctx, key, obj, opts...)
				},
			}).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(10))

		err := control.ReleaseStaleReclaimDonorLock(ctx, donor)
		require.ErrorContains(t, err, "read reclaim receiver")
		assertKept(t, fetchDonor(t, cli, donor))
	})

	t.Run("a donor deleted mid-release records nothing", func(t *testing.T) {
		donor := lockedDonor()
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).
			WithObjects(donor).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					if _, ok := obj.(*agentsv1alpha1.Sandbox); ok {
						return apierrors.NewNotFound(schema.GroupResource{Resource: "sandboxes"}, obj.GetName())
					}
					return c.Update(ctx, obj, opts...)
				},
			}).Build()
		rec := record.NewFakeRecorder(10)
		control := NewReclaimControl(cli, rec)

		require.NoError(t, control.ReleaseStaleReclaimDonorLock(ctx, donor))
		select {
		case ev := <-rec.Events:
			t.Fatalf("unexpected event for a donor deleted mid-release: %s", ev)
		default:
		}
	})
}

func TestReclaimControl_AdoptPooledPod_DiscardsMalformedMarker(t *testing.T) {
	runtimes := []agentsv1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}

	t.Run("unparsable json", func(t *testing.T) {
		box := reclaimBox(runtimes, true)
		metav1.SetMetaDataAnnotation(&box.ObjectMeta, agentsv1alpha1.AnnotationReclaimAdoptedFrom, `{"donorName":`)
		assertDiscarded(t, box)
	})

	t.Run("incomplete identities", func(t *testing.T) {
		box := reclaimBox(runtimes, true)
		metav1.SetMetaDataAnnotation(&box.ObjectMeta, agentsv1alpha1.AnnotationReclaimAdoptedFrom, `{"donorName":"donor"}`)
		assertDiscarded(t, box)
	})
}

func assertDiscarded(t *testing.T, box *agentsv1alpha1.Sandbox) {
	t.Helper()
	scheme := reclaimTestScheme(t)
	cli := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(box).WithStatusSubresource(box).Build()
	rec := record.NewFakeRecorder(10)
	control := NewReclaimControl(cli, rec)

	handled, err := control.AdoptPooledPod(context.Background(), EnsureFuncArgs{Box: box, NewStatus: box.Status.DeepCopy()})
	require.NoError(t, err)
	require.False(t, handled)

	stored := &agentsv1alpha1.Sandbox{}
	require.NoError(t, cli.Get(context.Background(), client.ObjectKeyFromObject(box), stored))
	require.Empty(t, stored.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom], "marker must be discarded")
	select {
	case ev := <-rec.Events:
		assert.Contains(t, ev, agentsv1alpha1.SandboxResumeReasonReclaimFailed)
	default:
		t.Fatal("expected a warning event for the discarded marker")
	}
}
