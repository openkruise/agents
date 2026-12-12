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
	"fmt"
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/logs"
)

// ErrNoReclaimCandidate reports that the pool held no sandbox whose Pod could be
// adopted. Callers treat it as "no stock" and fall back to a cold start when the
// reclaim strategy allows it, so it must stay distinguishable from a transient
// API failure.
var ErrNoReclaimCandidate = errors.New("no reclaim candidate available in pool")

// Reclaim rejection reasons. They are stable because they are logged and
// exported as the reason a donor was skipped.
const (
	ReclaimRejectLocked           = "locked"
	ReclaimRejectClaimed          = "claimed"
	ReclaimRejectNotAvailable     = "not_available"
	ReclaimRejectRuntimesMismatch = "runtimes_mismatch"
	ReclaimRejectRevisionMismatch = "revision_mismatch"
	ReclaimRejectNotRunning       = "not_running"
)

// ReclaimPickOptions describes one pool acquisition performed when a sandbox
// paused with the Reclaim strategy resumes.
type ReclaimPickOptions struct {
	// Namespace of the resuming sandbox; donors are picked from the same one.
	Namespace string
	// Pool is the SandboxSet name the donor must belong to.
	Pool string
	// User and LockString stamp the donor through utils.LockSandbox so no other
	// claimer can pick it between selection and adoption.
	User       string
	LockString string
	// Prepare durably records the selected identities before the donor is locked.
	Prepare func(context.Context, *ReclaimPickResult) error
	// Runtimes is the resuming sandbox's spec.runtimes. Equality is a hard
	// predicate: a donor without the CSI sidecar offers no endpoint for the
	// volume re-mount, and a donor without agent-runtime leaves the /init
	// handshake nowhere to go.
	Runtimes []v1alpha1.RuntimeConfig
	// UpdateRevision is the resuming sandbox's status.updateRevision, compared
	// against the donor Pod's pod-template-hash label.
	UpdateRevision string
	// RequireSameRevision turns a revision mismatch from an accepted difference
	// into a rejection.
	RequireSameRevision bool
}

// ReclaimPickResult is the outcome of a successful acquisition.
type ReclaimPickResult struct {
	// Donor is the locked pool sandbox whose Pod will be adopted. Its object is
	// deleted with the Orphan propagation policy once the Pod has been
	// re-parented, so the Pod survives and the pool scales back up.
	Donor *v1alpha1.Sandbox
	// Pod is the donor's Pod. Its resource version fences the later ownership
	// change against updates after selection.
	Pod *corev1.Pod
}

// PickForReclaim selects and locks a pool sandbox whose Pod can be adopted by a
// resuming Reclaim sandbox.
//
// It is deliberately narrower than TryClaimSandbox: no readiness wait, no quota or
// admission check, no speculation and no cold-start creation. The resuming sandbox
// already exists, already passed admission when it was created, and owns its own
// fallback, so the only work left here is to find a donor and win the lock on it.
// Selection still goes through the claim machinery — pickCache plus the optimistic
// lock on the Kubernetes update API — so a donor can never be handed to a resume
// and to an ordinary claim at the same time.
func PickForReclaim(
	ctx context.Context,
	opts ReclaimPickOptions,
	pickCache *sync.Map,
	cli client.Client,
) (*ReclaimPickResult, error) {
	if opts.Pool == "" {
		return nil, fmt.Errorf("reclaim pool is empty")
	}
	donors := &v1alpha1.SandboxList{}
	if err := cli.List(ctx, donors, client.InNamespace(opts.Namespace),
		client.MatchingLabels{v1alpha1.LabelSandboxPool: opts.Pool}); err != nil {
		return nil, fmt.Errorf("failed to list sandboxes in pool %s: %w", opts.Pool, err)
	}

	log := klog.FromContext(ctx).V(logs.DebugLogLevel)

	// pickFromCandidates owns the pickCache slot and the random start offset, so
	// the eligible list is all it needs. The winner's Pod is re-read below.
	var eligible []*v1alpha1.Sandbox
	for i := range donors.Items {
		donor := &donors.Items[i]
		if donor.Name == opts.User {
			continue
		}
		reason, err := checkReclaimCandidate(ctx, cli, opts, donor)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			log.Info("reclaim candidate rejected", "donor", klog.KObj(donor), "reason", reason)
			continue
		}
		eligible = append(eligible, donor)
	}

	picked, err := pickFromCandidates(ctx, eligible, pickCache)
	if err != nil {
		// Either every candidate was filtered out or all of them are being taken by
		// concurrent pickers. Both mean the pool cannot serve this resume right now.
		return nil, fmt.Errorf("%w: %v", ErrNoReclaimCandidate, err)
	}
	defer pickCache.Delete(getPickKey(picked))

	pod := &corev1.Pod{}
	podKey := types.NamespacedName{Namespace: picked.Namespace, Name: v1alpha1.PodNameFor(picked)}
	if err := cli.Get(ctx, podKey, pod); err != nil {
		return nil, fmt.Errorf("failed to read selected donor pod %s: %w", podKey, err)
	}
	if reason := ReclaimPodRejection(picked, pod, opts.UpdateRevision, opts.RequireSameRevision); reason != "" {
		return nil, fmt.Errorf("%w: donor pod %s changed (%s)", ErrNoReclaimCandidate, podKey, reason)
	}
	result := &ReclaimPickResult{Donor: picked, Pod: pod}
	if opts.Prepare != nil {
		if err := opts.Prepare(ctx, result); err != nil {
			return nil, err
		}
	}

	if err := LockReclaimDonor(ctx, cli, picked, opts.LockString, opts.User); err != nil {
		return nil, err
	}
	return result, nil
}

// LockReclaimDonor uses the observed resource version to exclude competing
// claimers. The donor remains owned by its pool until adoption deletes it.
func LockReclaimDonor(ctx context.Context, cli client.Client, donor *v1alpha1.Sandbox, lock, receiver string) error {
	utils.LockSandbox(donor, lock, receiver)
	metav1.SetMetaDataAnnotation(&donor.ObjectMeta, v1alpha1.AnnotationReclaimDonorOf, receiver)
	if err := cli.Update(ctx, donor); err != nil {
		return fmt.Errorf("failed to lock reclaim donor %s: %w", klog.KObj(donor), err)
	}
	return nil
}

// checkReclaimCandidate returns a non-empty rejection reason when the donor cannot
// be adopted. A returned error is always a real API failure, never a rejection, so
// the caller keeps scanning candidates only for the former.
func checkReclaimCandidate(
	ctx context.Context,
	cli client.Client,
	opts ReclaimPickOptions,
	donor *v1alpha1.Sandbox,
) (string, error) {
	// Reuse the ordinary claim pre-check: it rejects a donor already locked by
	// somebody else, one with a missing creation timestamp (a stale cache entry)
	// and one that cannot be resized in place.
	if err := preCheckCandidate(donor, nil); err != nil {
		return ReclaimRejectLocked, nil
	}
	if donor.Labels[v1alpha1.LabelSandboxIsClaimed] == "true" {
		return ReclaimRejectClaimed, nil
	}
	if state, _ := utils.GetSandboxState(donor); state != sandboxstate.Available {
		return ReclaimRejectNotAvailable, nil
	}
	// Physical prerequisite for re-initialization and for the volume re-mount.
	if !runtimeConfigsEqual(donor.Spec.Runtimes, opts.Runtimes) {
		return ReclaimRejectRuntimesMismatch, nil
	}

	pod := &corev1.Pod{}
	podKey := types.NamespacedName{Namespace: donor.Namespace, Name: v1alpha1.PodNameFor(donor)}
	if err := cli.Get(ctx, podKey, pod); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return ReclaimRejectNotRunning, nil
		}
		return "", fmt.Errorf("failed to read donor pod %s: %w", podKey, err)
	}
	return ReclaimPodRejection(donor, pod, opts.UpdateRevision, opts.RequireSameRevision), nil
}

// ReclaimPodRejection checks whether the observed Pod can still be transferred
// from the donor. An empty reason means the Pod passed these checks.
func ReclaimPodRejection(donor *v1alpha1.Sandbox, pod *corev1.Pod, revision string, requireSameRevision bool) string {
	if !metav1.IsControlledBy(pod, donor) || !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning {
		return ReclaimRejectNotRunning
	}
	if requireSameRevision && revision != "" && pod.Labels[v1alpha1.PodLabelTemplateHash] != revision {
		return ReclaimRejectRevisionMismatch
	}
	return ""
}

// runtimeConfigsEqual reports whether two runtime configuration slices request the
// same set of sidecars. Order is irrelevant: the slice is materialized into the Pod
// spec, so two sandboxes requesting the same runtimes in a different order produce
// the same sidecar set. A RuntimeConfig carries only its name, which makes the name
// set the whole comparison — and the decisive one, because a missing CSI sidecar
// means no endpoint for the volume re-mount and a missing agent-runtime means
// nowhere to send the /init handshake.
func runtimeConfigsEqual(a, b []v1alpha1.RuntimeConfig) bool {
	if len(a) != len(b) {
		return false
	}
	names := func(in []v1alpha1.RuntimeConfig) []string {
		out := make([]string, 0, len(in))
		for _, r := range in {
			out = append(out, r.Name)
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(names(a), names(b))
}
