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

package claim

import (
	"context"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/openkruise/agents/api/v1alpha1"
)

// stubPool serves a fixed donor list and the fake client used for Pod reads and
// for the lock write.
type stubPool struct {
	cli    client.Client
	donors []*v1alpha1.Sandbox
}

func (p *stubPool) ListPoolSandboxes(_ context.Context, _, _ string) ([]*v1alpha1.Sandbox, error) {
	return p.donors, nil
}

func (p *stubPool) GetClient() client.Client { return p.cli }

func reclaimTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("add agents scheme: %v", err)
	}
	return scheme
}

func availableDonor(name, podName string, runtimes []v1alpha1.RuntimeConfig) (*v1alpha1.Sandbox, *corev1.Pod) {
	donor := &v1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "default",
			UID:               types.UID(name + "-uid"),
			CreationTimestamp: metav1.Now(),
			Labels: map[string]string{
				v1alpha1.LabelSandboxPool: "pool-a",
			},
		},
		Spec: v1alpha1.SandboxSpec{Runtimes: runtimes},
	}
	donor.Status.Phase = v1alpha1.SandboxRunning
	donor.Status.PodInfo = v1alpha1.PodInfo{Name: podName, PodIP: "10.0.0.1"}
	// Owned by a SandboxSet and Ready, which is what makes the neutral state
	// Available rather than Running or Creating.
	donor.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: v1alpha1.SandboxSetControllerKind.GroupVersion().String(),
		Kind:       v1alpha1.SandboxSetControllerKind.Kind,
		Name:       "pool-a",
		UID:        "sbs-uid",
		Controller: func() *bool { b := true; return &b }(),
	}}
	donor.Status.Conditions = []metav1.Condition{{
		Type:               string(v1alpha1.SandboxConditionReady),
		Status:             metav1.ConditionTrue,
		Reason:             "Ready",
		LastTransitionTime: metav1.Now(),
	}}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: "default",
			Labels:    map[string]string{v1alpha1.PodLabelTemplateHash: "rev-1"},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: v1alpha1.GroupVersion.String(),
				Kind:       v1alpha1.SandboxControllerKind.Kind,
				Name:       name,
				UID:        donor.UID,
				Controller: func() *bool { b := true; return &b }(),
			}},
		},
	}
	pod.Status.Phase = corev1.PodRunning
	return donor, pod
}

func TestPickForReclaim(t *testing.T) {
	runtimes := []v1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}

	t.Run("locks the donor and returns its pod", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", runtimes)
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(donor, pod).
			WithStatusSubresource(donor).Build()

		res, err := PickForReclaim(context.Background(), ReclaimPickOptions{
			Namespace:  "default",
			Pool:       "pool-a",
			User:       "my-box",
			LockString: "my-box-uid",
			Runtimes:   runtimes,
		}, &sync.Map{}, &stubPool{cli: cli, donors: []*v1alpha1.Sandbox{donor}})
		if err != nil {
			t.Fatalf("PickForReclaim() error = %v", err)
		}
		if res.Pod.Name != "donor-pod" {
			t.Errorf("pod name = %q, want donor-pod", res.Pod.Name)
		}

		locked := &v1alpha1.Sandbox{}
		if err := cli.Get(context.Background(), client.ObjectKeyFromObject(donor), locked); err != nil {
			t.Fatalf("get locked donor: %v", err)
		}
		if locked.Annotations[v1alpha1.AnnotationLock] != "my-box-uid" {
			t.Errorf("lock annotation = %q, want my-box-uid", locked.Annotations[v1alpha1.AnnotationLock])
		}
		if locked.Annotations[v1alpha1.AnnotationOwner] != "my-box" {
			t.Errorf("owner annotation = %q, want my-box", locked.Annotations[v1alpha1.AnnotationOwner])
		}
	})

	t.Run("rejects a donor whose runtimes differ", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", []v1alpha1.RuntimeConfig{{Name: "agent-runtime"}})
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(donor, pod).Build()

		_, err := PickForReclaim(context.Background(), ReclaimPickOptions{
			Namespace: "default", Pool: "pool-a", Runtimes: runtimes,
		}, &sync.Map{}, &stubPool{cli: cli, donors: []*v1alpha1.Sandbox{donor}})
		if !IsNoReclaimCandidate(err) {
			t.Fatalf("error = %v, want ErrNoReclaimCandidate", err)
		}
	})

	t.Run("revision mismatch is a rejection only when required", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", runtimes)
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(donor, pod).Build()
		pool := &stubPool{cli: cli, donors: []*v1alpha1.Sandbox{donor}}

		// A different revision is accepted by default: any warm Pod is usable.
		res, err := PickForReclaim(context.Background(), ReclaimPickOptions{
			Namespace: "default", Pool: "pool-a", Runtimes: runtimes, UpdateRevision: "rev-2",
		}, &sync.Map{}, pool)
		if err != nil {
			t.Fatalf("PickForReclaim() without RequireSameRevision error = %v", err)
		}
		if res.Pod.Name != "donor-pod" {
			t.Errorf("pod name = %q, want donor-pod", res.Pod.Name)
		}

		// The same donor is rejected once the caller asks for the same revision.
		_, err = PickForReclaim(context.Background(), ReclaimPickOptions{
			Namespace: "default", Pool: "pool-a", Runtimes: runtimes, UpdateRevision: "rev-2",
			RequireSameRevision: true,
		}, &sync.Map{}, pool)
		if !IsNoReclaimCandidate(err) {
			t.Fatalf("error = %v, want ErrNoReclaimCandidate", err)
		}
	})

	t.Run("empty pool name is rejected up front", func(t *testing.T) {
		scheme := reclaimTestScheme(t)
		cli := fake.NewClientBuilder().WithScheme(scheme).Build()
		if _, err := PickForReclaim(context.Background(), ReclaimPickOptions{Namespace: "default"},
			&sync.Map{}, &stubPool{cli: cli}); err == nil {
			t.Fatal("PickForReclaim() with an empty pool = nil error, want error")
		}
	})
}

func TestRuntimeConfigsEqual(t *testing.T) {
	tests := []struct {
		name string
		a, b []v1alpha1.RuntimeConfig
		want bool
	}{
		{"both empty", nil, nil, true},
		{"same order", []v1alpha1.RuntimeConfig{{Name: "csi"}}, []v1alpha1.RuntimeConfig{{Name: "csi"}}, true},
		{"different order", []v1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}},
			[]v1alpha1.RuntimeConfig{{Name: "agent-runtime"}, {Name: "csi"}}, true},
		{"missing sidecar", []v1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}},
			[]v1alpha1.RuntimeConfig{{Name: "agent-runtime"}}, false},
		{"extra sidecar", []v1alpha1.RuntimeConfig{{Name: "csi"}},
			[]v1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "traffic-proxy"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runtimeConfigsEqual(tt.a, tt.b); got != tt.want {
				t.Errorf("runtimeConfigsEqual() = %v, want %v", got, tt.want)
			}
		})
	}
}
