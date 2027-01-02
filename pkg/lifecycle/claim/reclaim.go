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
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalhook"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/logs"
)

// ErrNoReclaimCandidate triggers immediate cold creation. API errors and
// cancellation must remain distinguishable so the controller can retry.
var ErrNoReclaimCandidate = errors.New("no reclaim candidate available in pool")

// Reclaim rejection reasons. They are stable because they are logged and
// exported as the reason a donor was skipped.
// Eligibility helpers return "" when the candidate passes or a reason when
// a check rejects it. A non-nil error takes precedence and signals a retry.
const (
	ReclaimRejectPrecheckFailed      = "precheck_failed"
	ReclaimRejectPVCVolumes          = "pvc_volumes"
	ReclaimRejectLocked              = "locked"
	ReclaimRejectClaimed             = "claimed"
	ReclaimRejectNotAvailable        = "not_available"
	ReclaimRejectRuntimesMismatch    = "runtimes_mismatch"
	ReclaimRejectProbesMismatch      = "probes_mismatch"
	ReclaimRejectNotRunning          = "not_running"
	ReclaimRejectApprovalRequired    = "approval_required"
	ReclaimRejectMissingTemplateHash = "missing_template_hash"
	ReclaimRejectRevisionMismatch    = "revision_mismatch"
)

// ReclaimPickOptions describes a direct wake from a pool.
type ReclaimPickOptions struct {
	Receiver *v1alpha1.Sandbox
	// ProbeUpdatesEnabled allows changing probes on eligible real nodes.
	ProbeUpdatesEnabled bool
	// BeforeLock durably records the selected identities before the donor is locked.
	BeforeLock func(context.Context, *ReclaimPickResult) error
}

// ReclaimPickResult pairs the donor with the Pod version used for the
// ownership patch. The controller orphan-deletes the donor after binding.
type ReclaimPickResult struct {
	Donor *v1alpha1.Sandbox
	Pod   *corev1.Pod
}

// PickForReclaim uses the ordinary claim pick cache and optimistic donor lock.
// The caller supplies a receiver with a pool label and handles cold-start fallback.
func PickForReclaim(ctx context.Context, opts ReclaimPickOptions, pickCache *sync.Map, cli client.Client) (*ReclaimPickResult, error) {
	receiver := opts.Receiver
	pool := receiver.Labels[v1alpha1.LabelSandboxPool]
	donors := &v1alpha1.SandboxList{}
	if err := cli.List(ctx, donors, client.InNamespace(receiver.Namespace),
		client.MatchingLabels{v1alpha1.LabelSandboxPool: pool}); err != nil {
		return nil, fmt.Errorf("failed to list sandboxes in pool %s: %w", pool, err)
	}

	log := klog.FromContext(ctx).WithValues("pool", pool, "receiver", klog.KObj(receiver))

	var eligible []*v1alpha1.Sandbox
	for i := range donors.Items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		donor := &donors.Items[i]
		if donor.Name == receiver.Name {
			continue
		}
		reason, err := opts.candidateRejectReason(ctx, cli, donor)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			log.V(logs.DebugLogLevel).Info("reclaim candidate rejected", "donor", klog.KObj(donor), "reason", reason)
			continue
		}
		eligible = append(eligible, donor)
	}

	const maxLockAttempts = 3
	var lastConflict error
	var lastPick *ReclaimPickResult
	for attempt := 1; attempt <= maxLockAttempts; attempt++ {
		picked, err := pickFromCandidates(ctx, eligible, pickCache)
		if err != nil {
			// After a conflict the receiver has a marker to recover. Do not cold-start.
			canceled := ctx.Err()
			if lastConflict != nil && canceled == nil {
				log.Info("No remaining Reclaim candidate after donor lock conflict",
					"donor", klog.KObj(lastPick.Donor), "pod", klog.KObj(lastPick.Pod), "podUID", lastPick.Pod.UID,
					"attempts", attempt-1, "maxAttempts", maxLockAttempts)
			}
			return nil, cmp.Or(canceled, lastConflict, fmt.Errorf("%w: %v", ErrNoReclaimCandidate, err))
		}
		// Hold each slot until this round ends so we never retry the same donor.
		defer pickCache.Delete(getPickKey(picked))

		pod := &corev1.Pod{}
		podKey := types.NamespacedName{Namespace: picked.Namespace, Name: v1alpha1.PodNameFor(picked)}
		if err := cli.Get(ctx, podKey, pod); err != nil {
			return nil, fmt.Errorf("failed to read selected donor pod %s: %w", podKey, err)
		}
		if opts.PodRejectReason(picked, pod) != "" {
			return nil, cmp.Or(lastConflict, fmt.Errorf("%w: donor pod %s changed", ErrNoReclaimCandidate, podKey))
		}
		result := &ReclaimPickResult{Donor: picked, Pod: pod}
		if opts.BeforeLock != nil {
			if err := opts.BeforeLock(ctx, result); err != nil {
				return nil, err
			}
		}

		if lastPick != nil {
			log.Info("Retrying Reclaim with another donor after lock conflict",
				"previousDonor", klog.KObj(lastPick.Donor), "previousPod", klog.KObj(lastPick.Pod), "previousPodUID", lastPick.Pod.UID,
				"donor", klog.KObj(picked), "pod", klog.KObj(pod), "podUID", pod.UID,
				"attempt", attempt, "maxAttempts", maxLockAttempts)
		}
		err = LockReclaimDonor(ctx, cli, picked, receiver)
		switch {
		case err == nil:
			return result, nil
		case apierrors.IsConflict(err):
			lastConflict, lastPick = err, result
		default:
			return nil, err
		}
	}
	log.Info("Reclaim donor lock attempts exhausted after consecutive conflicts",
		"donor", klog.KObj(lastPick.Donor), "pod", klog.KObj(lastPick.Pod), "podUID", lastPick.Pod.UID,
		"attempts", maxLockAttempts, "maxAttempts", maxLockAttempts)
	return nil, lastConflict
}

// LockReclaimDonor uses the observed resource version to exclude competing
// claimers. The donor remains owned by its pool until adoption deletes it.
func LockReclaimDonor(ctx context.Context, cli client.Client, donor, receiver *v1alpha1.Sandbox) error {
	utils.LockSandbox(donor, string(receiver.UID), receiver.Name)
	metav1.SetMetaDataAnnotation(&donor.ObjectMeta, v1alpha1.AnnotationReclaimDonorOf, receiver.Name)
	if err := cli.Update(ctx, donor); err != nil {
		return fmt.Errorf("failed to lock reclaim donor %s: %w", klog.KObj(donor), err)
	}
	return nil
}

// UnlockReclaimDonor reverses LockReclaimDonor after the caller verifies Pod ownership.
// It returns false without an error if the donor was already deleted.
func UnlockReclaimDonor(ctx context.Context, cli client.Client, donor *v1alpha1.Sandbox) (bool, error) {
	delete(donor.Annotations, v1alpha1.AnnotationLock)
	delete(donor.Annotations, v1alpha1.AnnotationOwner)
	delete(donor.Annotations, v1alpha1.AnnotationReclaimDonorOf)
	err := cli.Update(ctx, donor)
	if client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("release reclaim donor %s: %w", klog.KObj(donor), err)
	}
	return err == nil, nil
}

// candidateRejectReason checks a pool member and its Pod before selection.
func (opts ReclaimPickOptions) candidateRejectReason(ctx context.Context, cli client.Client, donor *v1alpha1.Sandbox) (string, error) {
	// The ordinary pre-check filters locked donors and incomplete cache entries.
	if err := preCheckCandidate(donor, nil); err != nil {
		if donor.Annotations[v1alpha1.AnnotationLock] != "" {
			return ReclaimRejectLocked, nil
		}
		return ReclaimRejectPrecheckFailed, nil
	}
	if reason, err := opts.DonorRejectReason(ctx, cli, donor); err != nil || reason != "" {
		return reason, err
	}

	pod := &corev1.Pod{}
	podKey := types.NamespacedName{Namespace: donor.Namespace, Name: v1alpha1.PodNameFor(donor)}
	if err := cli.Get(ctx, podKey, pod); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return ReclaimRejectNotRunning, nil
		}
		return "", fmt.Errorf("failed to read donor pod %s: %w", podKey, err)
	}
	return opts.PodRejectReason(donor, pod), nil
}

// DonorRejectReason checks donor eligibility. The caller checks the lock
// because a resumed transfer may already hold it.
func (opts ReclaimPickOptions) DonorRejectReason(ctx context.Context, cli client.Client, donor *v1alpha1.Sandbox) (string, error) {
	receiver := opts.Receiver
	if donor.Labels[v1alpha1.LabelSandboxIsClaimed] == v1alpha1.True {
		return ReclaimRejectClaimed, nil
	}
	// Recycle restores pool ownership before it increments RecycledCount.
	// TODO: Allow recycled donors once Recycle clears the previous claim's
	// labels and annotations from both the Pod and its template.
	if donor.Status.Phase == v1alpha1.SandboxRecycling || donor.Status.RecycledCount > 0 {
		return ReclaimRejectNotAvailable, nil
	}
	if state, _ := utils.GetSandboxState(donor); state != sandboxstate.Available {
		return ReclaimRejectNotAvailable, nil
	}
	pool := receiver.Labels[v1alpha1.LabelSandboxPool]
	// Available implies a SandboxSet controller reference.
	if donor.Labels[v1alpha1.LabelSandboxPool] != pool || metav1.GetControllerOfNoCopy(donor).Name != pool {
		return ReclaimRejectNotAvailable, nil
	}
	if utils.SandboxHasPVCVolumes(donor) {
		return ReclaimRejectPVCVolumes, nil
	}
	// Initialization checks the receiver's metadata. A pool rollout must
	// not let an unarmed receiver consume a Pod that requires approval.
	if externalhook.Enabled(donor.Annotations, donor.Labels) && !externalhook.Enabled(receiver.Annotations, receiver.Labels) {
		return ReclaimRejectApprovalRequired, nil
	}
	// Initialization uses the receiver's transport to reach the donor's runtime.
	if donor.Annotations[v1alpha1.AnnotationRuntimeTLSPort] != receiver.Annotations[v1alpha1.AnnotationRuntimeTLSPort] ||
		!runtimeConfigsEqual(donor.Spec.Runtimes, receiver.Spec.Runtimes) {
		return ReclaimRejectRuntimesMismatch, nil
	}
	// Probes are outside the Pod template hash. Only changes need a node
	// that can apply the receiver's probes to an existing Pod.
	if !apiequality.Semantic.DeepEqual(donor.Spec.Probes, receiver.Spec.Probes) {
		return opts.probeUpdatesRejectReason(ctx, cli, donor.Status.NodeName)
	}
	return "", nil
}

func (opts ReclaimPickOptions) probeUpdatesRejectReason(ctx context.Context, cli client.Client, nodeName string) (string, error) {
	if skip := checkCandidateProbeUpdates(ctx, nodeName, opts.ProbeUpdatesEnabled, cli); skip != nil {
		// A missing node disqualifies the donor. Other read failures must
		// keep any saved transfer intact for retry.
		if client.IgnoreNotFound(skip.cause) != nil {
			return "", skip
		}
		return ReclaimRejectProbesMismatch, nil
	}
	return "", nil
}

// TransferredPodRejectReason checks compatibility after Pod ownership transfer.
// A rejection reason triggers a cold start. Resume handles Pod readiness.
func (opts ReclaimPickOptions) TransferredPodRejectReason(ctx context.Context, cli client.Client, pod *corev1.Pod, probesMatch bool) (string, error) {
	if utils.SandboxHasPVCVolumes(opts.Receiver) {
		return ReclaimRejectPVCVolumes, nil
	}
	if reason := opts.podSpecRejectReason(pod); reason != "" || probesMatch {
		return reason, nil
	}
	return opts.probeUpdatesRejectReason(ctx, cli, pod.Spec.NodeName)
}

// PodRejectReason checks the donor Pod during selection, the final read, and recovery.
func (opts ReclaimPickOptions) PodRejectReason(donor *v1alpha1.Sandbox, pod *corev1.Pod) string {
	if !utils.IsPodOwnedBySandbox(pod, donor) || !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning {
		return ReclaimRejectNotRunning
	}
	if ready := utils.GetPodCondition(&pod.Status, corev1.PodReady); ready == nil || ready.Status != corev1.ConditionTrue {
		return ReclaimRejectNotAvailable
	}
	// Copy only a template the donor has already applied to this Pod.
	// The receiver's previous revision and upgrade policy do not constrain it.
	hash := pod.Labels[v1alpha1.PodLabelTemplateHash]
	if hash == "" {
		return ReclaimRejectMissingTemplateHash
	}
	if donor.Spec.Template == nil || donor.Status.ObservedGeneration != donor.Generation || hash != donor.Status.UpdateRevision {
		return ReclaimRejectRevisionMismatch
	}
	return opts.podSpecRejectReason(pod)
}

func (opts ReclaimPickOptions) podSpecRejectReason(pod *corev1.Pod) string {
	// A Pod may have acquired a PVC during admission, independently of the donor template.
	if utils.PodVolumesHavePVC(pod.Spec.Volumes) {
		return ReclaimRejectPVCVolumes
	}
	// A pool rollout can rename the container targeted by a retained probe.
	for _, probe := range opts.Receiver.Spec.Probes {
		if probe.ContainerName != "" && utils.FindContainer(probe.ContainerName, pod.Spec.Containers) == nil {
			return ReclaimRejectProbesMismatch
		}
	}
	return ""
}

// The runtime order in a template does not affect compatibility.
func runtimeConfigsEqual(a, b []v1alpha1.RuntimeConfig) bool {
	if slices.Equal(a, b) {
		return true
	}
	byName := func(x, y v1alpha1.RuntimeConfig) int { return cmp.Compare(x.Name, y.Name) }
	a, b = slices.Clone(a), slices.Clone(b)
	slices.SortFunc(a, byName)
	slices.SortFunc(b, byName)
	return slices.Equal(a, b)
}
