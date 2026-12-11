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
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils"
)

// errBoom stands in for a non-NotFound API failure, which the acquisition path has
// to report instead of mistaking it for "this donor is not eligible".
var errBoom = errors.New("boom")

// stubPool serves a fixed donor list and the fake client used for Pod reads and
// for the lock write.
type stubPool struct {
	cli     client.Client
	donors  []*v1alpha1.Sandbox
	listErr error
}

func (p *stubPool) ListPoolSandboxes(_ context.Context, _, _ string) ([]*v1alpha1.Sandbox, error) {
	return p.donors, p.listErr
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

		pickCache := &sync.Map{}
		prepared := false
		res, err := PickForReclaim(context.Background(), ReclaimPickOptions{
			Namespace:  "default",
			Pool:       "pool-a",
			User:       "my-box",
			LockString: "my-box-uid",
			Runtimes:   runtimes,
			Prepare: func(ctx context.Context, picked *ReclaimPickResult) error {
				current := &v1alpha1.Sandbox{}
				if err := cli.Get(ctx, client.ObjectKeyFromObject(picked.Donor), current); err != nil {
					return err
				}
				if current.Annotations[v1alpha1.AnnotationLock] != "" || picked.Pod.Name != pod.Name {
					t.Fatal("prepare must see the selected Pod before the donor is locked")
				}
				prepared = true
				return nil
			},
		}, pickCache, &stubPool{cli: cli, donors: []*v1alpha1.Sandbox{donor}})
		if err != nil {
			t.Fatalf("PickForReclaim() error = %v", err)
		}
		if res.Pod.Name != "donor-pod" {
			t.Errorf("pod name = %q, want donor-pod", res.Pod.Name)
		}
		if _, loaded := pickCache.Load(getPickKey(donor)); !prepared || loaded {
			t.Errorf("pick slot must be released after a prepared lock, prepared=%v loaded=%v", prepared, loaded)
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
		{"same size different name", []v1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}},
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

// TestCheckReclaimCandidate pins down which predicate rejects a donor. PickForReclaim
// collapses every rejection into "no candidate", so without this the reason constants
// could drift without anything noticing.
func TestCheckReclaimCandidate(t *testing.T) {
	runtimes := []v1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}
	opts := ReclaimPickOptions{
		Namespace:      "default",
		Pool:           "pool-a",
		Runtimes:       runtimes,
		UpdateRevision: "rev-1",
	}
	ctx := context.Background()

	build := func(t *testing.T, objs ...client.Object) client.Client {
		t.Helper()
		return fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).WithObjects(objs...).Build()
	}
	assertReason := func(t *testing.T, got string, err error, want string) {
		t.Helper()
		if err != nil {
			t.Fatalf("checkReclaimCandidate() unexpected error = %v", err)
		}
		if got != want {
			t.Errorf("checkReclaimCandidate() reason = %q, want %q", got, want)
		}
	}

	t.Run("a donor locked by another claimer is rejected", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", runtimes)
		utils.LockSandbox(donor, "other-lock", "other-user")
		reason, err := checkReclaimCandidate(ctx, build(t, donor, pod), opts, donor)
		assertReason(t, reason, err, ReclaimRejectLocked)
	})

	t.Run("an already claimed donor is rejected", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", runtimes)
		donor.Labels[v1alpha1.LabelSandboxIsClaimed] = "true"
		reason, err := checkReclaimCandidate(ctx, build(t, donor, pod), opts, donor)
		assertReason(t, reason, err, ReclaimRejectClaimed)
	})

	t.Run("a donor that is not in the neutral available state is rejected", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", runtimes)
		donor.Status.Conditions = nil
		reason, err := checkReclaimCandidate(ctx, build(t, donor, pod), opts, donor)
		assertReason(t, reason, err, ReclaimRejectNotAvailable)
	})

	t.Run("a donor asking for different sidecars is rejected", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", []v1alpha1.RuntimeConfig{{Name: "csi"}})
		reason, err := checkReclaimCandidate(ctx, build(t, donor, pod), opts, donor)
		assertReason(t, reason, err, ReclaimRejectRuntimesMismatch)
	})

	t.Run("a donor whose pod is gone is rejected rather than failing", func(t *testing.T) {
		donor, _ := availableDonor("donor", "donor-pod", runtimes)
		reason, err := checkReclaimCandidate(ctx, build(t, donor), opts, donor)
		assertReason(t, reason, err, ReclaimRejectNotRunning)
	})

	t.Run("a donor whose pod is not running yet is rejected", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", runtimes)
		pod.Status.Phase = corev1.PodPending
		reason, err := checkReclaimCandidate(ctx, build(t, donor, pod), opts, donor)
		assertReason(t, reason, err, ReclaimRejectNotRunning)
	})

	t.Run("a broken pod read is reported, not swallowed as a rejection", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", runtimes)
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).WithObjects(donor, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, getOpts ...client.GetOption) error {
					if _, isPod := obj.(*corev1.Pod); isPod {
						return errBoom
					}
					return c.Get(ctx, key, obj, getOpts...)
				},
			}).Build()
		reason, err := checkReclaimCandidate(ctx, cli, opts, donor)
		if err == nil {
			t.Fatal("checkReclaimCandidate() error = nil, want the pod read failure")
		}
		if reason != "" {
			t.Errorf("checkReclaimCandidate() reason = %q, want empty alongside an error", reason)
		}
	})
}

// TestPickForReclaim_APIFailures covers the paths where the pool itself misbehaves.
// None of them may be reported as "no candidate": the caller falls back to a cold
// start on that, so a transient API failure would silently skip a usable donor.
func TestPickForReclaim_APIFailures(t *testing.T) {
	runtimes := []v1alpha1.RuntimeConfig{{Name: "csi"}, {Name: "agent-runtime"}}
	opts := ReclaimPickOptions{
		Namespace:      "default",
		Pool:           "pool-a",
		User:           "my-box",
		LockString:     "box-uid",
		Runtimes:       runtimes,
		UpdateRevision: "rev-1",
	}
	ctx := context.Background()

	t.Run("a failing pool listing is wrapped and reported", func(t *testing.T) {
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).Build()
		_, err := PickForReclaim(ctx, opts, &sync.Map{},
			&stubPool{cli: cli, donors: nil, listErr: errBoom})
		if err == nil || !strings.Contains(err.Error(), "failed to list sandboxes in pool") {
			t.Fatalf("PickForReclaim() error = %v, want the wrapped listing failure", err)
		}
	})

	t.Run("a failing candidate read aborts the pick", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", runtimes)
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).WithObjects(donor, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, getOpts ...client.GetOption) error {
					if _, isPod := obj.(*corev1.Pod); isPod {
						return errBoom
					}
					return c.Get(ctx, key, obj, getOpts...)
				},
			}).Build()
		_, err := PickForReclaim(ctx, opts, &sync.Map{},
			&stubPool{cli: cli, donors: []*v1alpha1.Sandbox{donor}})
		if err == nil {
			t.Fatal("PickForReclaim() error = nil, want the candidate read failure")
		}
		if errors.Is(err, ErrNoReclaimCandidate) {
			t.Errorf("PickForReclaim() error = %v, must not look like an empty pool", err)
		}
	})

	t.Run("a lost lock write releases the pick cache slot", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", runtimes)
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).WithObjects(donor, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				Update: func(ctx context.Context, c client.WithWatch, obj client.Object,
					updateOpts ...client.UpdateOption) error {
					if _, isSandbox := obj.(*v1alpha1.Sandbox); isSandbox {
						return errBoom
					}
					return c.Update(ctx, obj, updateOpts...)
				},
			}).Build()
		pickCache := &sync.Map{}
		_, err := PickForReclaim(ctx, opts, pickCache,
			&stubPool{cli: cli, donors: []*v1alpha1.Sandbox{donor}})
		if err == nil || !strings.Contains(err.Error(), "failed to lock reclaim donor") {
			t.Fatalf("PickForReclaim() error = %v, want the lock failure", err)
		}
		// Holding the slot would exclude this donor from every retry until the
		// cache expired, which is how a single lost write becomes a stuck resume.
		if _, loaded := pickCache.Load(getPickKey(donor)); loaded {
			t.Error("pick cache still holds the donor after the lock write failed")
		}
	})

	t.Run("a failed second Pod read leaves the donor unlocked", func(t *testing.T) {
		donor, pod := availableDonor("donor", "donor-pod", runtimes)
		podGets := 0
		cli := fake.NewClientBuilder().WithScheme(reclaimTestScheme(t)).WithObjects(donor, pod).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, getOpts ...client.GetOption) error {
					if _, isPod := obj.(*corev1.Pod); isPod {
						podGets++
						if podGets > 1 {
							return errBoom
						}
					}
					return c.Get(ctx, key, obj, getOpts...)
				},
			}).Build()
		_, err := PickForReclaim(ctx, opts, &sync.Map{},
			&stubPool{cli: cli, donors: []*v1alpha1.Sandbox{donor}})
		if err == nil || !strings.Contains(err.Error(), "failed to read selected donor pod") {
			t.Fatalf("PickForReclaim() error = %v, want the selected Pod read failure", err)
		}
		current := &v1alpha1.Sandbox{}
		if err := cli.Get(ctx, client.ObjectKeyFromObject(donor), current); err != nil || current.Annotations[v1alpha1.AnnotationLock] != "" {
			t.Fatalf("donor locked after a failed Pod read: %v, %v", current.Annotations, err)
		}
	})
}
