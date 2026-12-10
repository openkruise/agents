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
	"testing"
	"time"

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

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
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
	donor.Status.PodInfo = agentsv1alpha1.PodInfo{Name: "donor-pod", PodIP: "10.0.0.9"}
	donor.Status.Conditions = []metav1.Condition{{
		Type:               string(agentsv1alpha1.SandboxConditionReady),
		Status:             metav1.ConditionTrue,
		Reason:             "Ready",
		LastTransitionTime: metav1.Now(),
	}}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            "donor-pod",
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

func TestReclaimControl_AdoptPooledPod(t *testing.T) {
	runtimes := []agentsv1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}

	t.Run("adopts the donor pod and deletes the donor object", func(t *testing.T) {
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
		if cond.Status != metav1.ConditionTrue || cond.Reason != agentsv1alpha1.SandboxResumeReasonReclaimAdopt {
			t.Errorf("resumed condition = %s/%s, want True/%s",
				cond.Status, cond.Reason, agentsv1alpha1.SandboxResumeReasonReclaimAdopt)
		}

		// The donor object is gone, which is what lets the pool scale back up, and
		// the crash marker is cleared.
		if err := cli.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "donor"},
			&agentsv1alpha1.Sandbox{}); !apierrors.IsNotFound(err) {
			t.Errorf("donor get error = %v, want NotFound", err)
		}
		if _, ok := box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]; ok {
			t.Error("reclaim marker still present after a completed adoption")
		}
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

	t.Run("no usable donor falls back without error", func(t *testing.T) {
		// The donor lacks the CSI runtime, so it cannot serve the original sandbox's
		// on-demand mounts and must not be adopted.
		donor, pod := reclaimDonor([]agentsv1alpha1.RuntimeConfig{{Name: "agent-runtime"}})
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
		if adopted {
			t.Error("AdoptPooledPod() adopted a runtime-incompatible donor")
		}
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

	t.Run("finishes an adoption interrupted before the donor delete", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		// Steps A1 to A3 landed: the marker is set, the Pod is already parented to
		// box, and the status points at the donor-side Pod name. Only A4 is missing.
		box.Annotations = map[string]string{agentsv1alpha1.AnnotationReclaimAdoptedFrom: "donor"}
		donor.Annotations = map[string]string{agentsv1alpha1.AnnotationOwner: "my-box"}
		pod.OwnerReferences = []metav1.OwnerReference{
			controllerRef(agentsv1alpha1.SandboxControllerKind, "my-box", box.UID),
		}
		pod.Labels[agentsv1alpha1.LabelSandboxName] = "my-box"
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(box, donor, pod).WithStatusSubresource(box, donor).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		newStatus.PodInfo = agentsv1alpha1.PodInfo{Name: "donor-pod"}
		adopted, err := control.AdoptPooledPod(context.Background(), EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err != nil {
			t.Fatalf("AdoptPooledPod() error = %v", err)
		}
		if !adopted {
			t.Fatal("AdoptPooledPod() adopted = false, want true")
		}
		if err := cli.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "donor"},
			&agentsv1alpha1.Sandbox{}); !apierrors.IsNotFound(err) {
			t.Errorf("donor get error = %v, want NotFound", err)
		}
		// The Pod survived the orphan delete.
		if err := cli.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "donor-pod"},
			&corev1.Pod{}); err != nil {
			t.Errorf("adopted pod get error = %v, want nil", err)
		}
	})

	t.Run("unwinds an adoption interrupted before the pod patch", func(t *testing.T) {
		donor, pod := reclaimDonor(runtimes)
		box := reclaimBox(runtimes, true)
		// Only A1 landed: the marker is set but the Pod still belongs to the donor.
		box.Annotations = map[string]string{agentsv1alpha1.AnnotationReclaimAdoptedFrom: "donor"}
		donor.Annotations = map[string]string{agentsv1alpha1.AnnotationOwner: "my-box"}
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(box, donor, pod).WithStatusSubresource(box, donor).Build()
		control := NewReclaimControl(cli, record.NewFakeRecorder(20))

		newStatus := box.Status.DeepCopy()
		adopted, err := control.AdoptPooledPod(context.Background(), EnsureFuncArgs{Box: box, NewStatus: newStatus})
		if err != nil {
			t.Fatalf("AdoptPooledPod() error = %v", err)
		}
		// The unwind releases the stale donor and then re-picks from the pool, which
		// is now empty, so the resume falls back to creating a Pod.
		if adopted {
			t.Error("AdoptPooledPod() adopted = true after an unwind, want false")
		}
		if _, ok := box.Annotations[agentsv1alpha1.AnnotationReclaimAdoptedFrom]; ok {
			t.Error("reclaim marker still present after the unwind")
		}
		if err := cli.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "donor"},
			&agentsv1alpha1.Sandbox{}); !apierrors.IsNotFound(err) {
			t.Errorf("stale donor get error = %v, want NotFound", err)
		}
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

func TestReclaimTimedOut(t *testing.T) {
	status := func(transition metav1.Time, status metav1.ConditionStatus) *agentsv1alpha1.SandboxStatus {
		return &agentsv1alpha1.SandboxStatus{Conditions: []metav1.Condition{{
			Type:               string(agentsv1alpha1.SandboxConditionResumed),
			Status:             status,
			Reason:             agentsv1alpha1.SandboxResumeReasonCreatePod,
			LastTransitionTime: transition,
		}}}
	}
	tests := []struct {
		name    string
		status  *agentsv1alpha1.SandboxStatus
		timeout metav1.Duration
		want    bool
	}{
		{"no condition never times out", &agentsv1alpha1.SandboxStatus{},
			metav1.Duration{Duration: 0}, false},
		{"already resumed never times out",
			status(metav1.NewTime(metav1.Now().Add(-time.Hour)), metav1.ConditionTrue),
			metav1.Duration{Duration: time.Second}, false},
		{"recent transition is within the window", status(metav1.Now(),
			metav1.ConditionFalse), metav1.Duration{Duration: time.Minute}, false},
		{"old transition exceeds the window",
			status(metav1.NewTime(metav1.Now().Add(-time.Hour)), metav1.ConditionFalse),
			metav1.Duration{Duration: time.Second}, true},
		{"zero timeout disables the check",
			status(metav1.NewTime(metav1.Now().Add(-time.Hour)), metav1.ConditionFalse),
			metav1.Duration{Duration: 0}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := reclaimTimedOut(tt.status, tt.timeout.Duration); got != tt.want {
				t.Errorf("reclaimTimedOut() = %v, want %v", got, tt.want)
			}
		})
	}
}
