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
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/externalhook"
	"github.com/openkruise/agents/pkg/revision"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
	"github.com/openkruise/agents/pkg/utils/logs"
)

// ErrNoReclaimCandidate reports that the pool held no sandbox whose Pod could be
// adopted. The controller retries until the pool wait expires. API failures
// must stay distinguishable from that no-stock path.
var ErrNoReclaimCandidate = errors.New("no reclaim candidate available in pool")

// Reclaim rejection reasons. They are stable because they are logged and
// exported as the reason a donor was skipped.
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
	ReclaimRejectImmutableMismatch   = "immutable_template_mismatch"
	ReclaimRejectResizeIncompatible  = "resize_incompatible"
	ReclaimRejectResizeQoS           = "resize_changes_qos"
)

// ReclaimPickOptions describes one pool acquisition performed when a sandbox
// paused with the Reclaim strategy resumes.
type ReclaimPickOptions struct {
	Receiver *v1alpha1.Sandbox
	// TargetRevision includes template changes made together with the resume request.
	TargetRevision string
	// InPlaceImmutableHash permits revision drift only for compatible templates.
	// An empty value requires an exact revision match.
	InPlaceImmutableHash string
	// ProbeUpdatesEnabled allows changing probes on eligible real nodes.
	ProbeUpdatesEnabled bool
	// BeforeLock durably records the selected identities before the donor is locked.
	BeforeLock func(context.Context, *ReclaimPickResult) error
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

// PickForReclaim uses the ordinary claim pick cache and optimistic donor lock.
// The caller supplies a receiver with a pool label and handles cold-start fallback.
func PickForReclaim(
	ctx context.Context,
	opts ReclaimPickOptions,
	pickCache *sync.Map,
	cli client.Client,
) (*ReclaimPickResult, error) {
	receiver := opts.Receiver
	pool := receiver.Labels[v1alpha1.LabelSandboxPool]
	donors := &v1alpha1.SandboxList{}
	if err := cli.List(ctx, donors, client.InNamespace(receiver.Namespace),
		client.MatchingLabels{v1alpha1.LabelSandboxPool: pool}); err != nil {
		return nil, fmt.Errorf("failed to list sandboxes in pool %s: %w", pool, err)
	}

	log := klog.FromContext(ctx).V(logs.DebugLogLevel)

	// pickFromCandidates owns the pickCache slot and the random start offset, so
	// the eligible list is all it needs. The winner's Pod is re-read below.
	var eligible []*v1alpha1.Sandbox
	for i := range donors.Items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		donor := &donors.Items[i]
		if donor.Name == receiver.Name {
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
		if canceled := ctx.Err(); canceled != nil {
			return nil, canceled
		}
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
	if opts.PodRejection(picked, pod) != "" {
		return nil, fmt.Errorf("%w: donor pod %s changed", ErrNoReclaimCandidate, podKey)
	}
	result := &ReclaimPickResult{Donor: picked, Pod: pod}
	if opts.BeforeLock != nil {
		if err := opts.BeforeLock(ctx, result); err != nil {
			return nil, err
		}
	}

	if err := LockReclaimDonor(ctx, cli, picked, string(receiver.UID), receiver.Name); err != nil {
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

// checkReclaimCandidate returns a non-empty rejection reason when the donor cannot
// be adopted. API failures stop the scan and are retried by the caller.
func checkReclaimCandidate(
	ctx context.Context,
	cli client.Client,
	opts ReclaimPickOptions,
	donor *v1alpha1.Sandbox,
) (string, error) {
	// The ordinary pre-check filters locked donors and incomplete cache entries.
	if err := preCheckCandidate(donor, nil); err != nil {
		if donor.Annotations[v1alpha1.AnnotationLock] != "" {
			return ReclaimRejectLocked, nil
		}
		return ReclaimRejectPrecheckFailed, nil
	}
	if reason, err := opts.CheckDonor(ctx, cli, donor); err != nil || reason != "" {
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
	return opts.PodRejection(donor, pod), nil
}

// CheckDonor checks initial selection and saved transfers. The caller checks
// the lock since a retry may already hold it.
func (opts ReclaimPickOptions) CheckDonor(ctx context.Context, cli client.Client, donor *v1alpha1.Sandbox) (string, error) {
	receiver := opts.Receiver
	if donor.Labels[v1alpha1.LabelSandboxIsClaimed] == v1alpha1.True {
		return ReclaimRejectClaimed, nil
	}
	if state, _ := utils.GetSandboxState(donor); state != sandboxstate.Available {
		return ReclaimRejectNotAvailable, nil
	}
	pool := receiver.Labels[v1alpha1.LabelSandboxPool]
	owner := metav1.GetControllerOfNoCopy(donor)
	if donor.Labels[v1alpha1.LabelSandboxPool] != pool || owner == nil || owner.Name != pool {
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
		if err := checkCandidateProbeUpdates(ctx, donor, opts.ProbeUpdatesEnabled, cli); err != nil {
			// A missing node disqualifies the donor. Other read failures must
			// keep any saved transfer intact for retry.
			var skip *probeUpdateSkipError
			if !errors.As(err, &skip) || client.IgnoreNotFound(skip.cause) != nil {
				return "", err
			}
			return ReclaimRejectProbesMismatch, nil
		}
	}
	return "", nil
}

// PodRejection is shared by selection, the final read and transfer recovery.
func (opts ReclaimPickOptions) PodRejection(donor *v1alpha1.Sandbox, pod *corev1.Pod) string {
	if !utils.IsPodOwnedBySandbox(pod, donor) || !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning {
		return ReclaimRejectNotRunning
	}
	// A Pod may have acquired a PVC during admission, independently of the donor template.
	if utils.PodVolumesHavePVC(pod.Spec.Volumes) {
		return ReclaimRejectPVCVolumes
	}
	// The in-place engine requires a template hash even when no update is needed.
	hash := pod.Labels[v1alpha1.PodLabelTemplateHash]
	if hash == "" {
		return ReclaimRejectMissingTemplateHash
	}
	if hash == opts.TargetRevision {
		return ""
	}
	if opts.InPlaceImmutableHash == "" {
		return ReclaimRejectRevisionMismatch
	}

	// Compare templates, excluding injected sidecars. The immutable hash also
	// excludes init images and resources, which the engine cannot update.
	receiver := opts.Receiver
	immutable := donor.Annotations[v1alpha1.SandboxHashImmutablePart]
	if immutable == "" {
		_, immutable = revision.HashPodTemplate(donor.Spec.Template)
	}
	if immutable != opts.InPlaceImmutableHash || donor.Spec.Template == nil || receiver.Spec.Template == nil ||
		!apiequality.Semantic.DeepEqual(donor.Spec.Template.Spec.InitContainers, receiver.Spec.Template.Spec.InitContainers) {
		return ReclaimRejectImmutableMismatch
	}
	// The engine patches only existing regular containers and CPU/memory.
	for i := range receiver.Spec.Template.Spec.Containers {
		target := &receiver.Spec.Template.Spec.Containers[i]
		source := utils.FindContainer(target.Name, donor.Spec.Template.Spec.Containers)
		live := utils.FindContainer(target.Name, pod.Spec.Containers)
		if source == nil || live == nil || !apiequality.Semantic.DeepEqual(fixedResources(source), fixedResources(target)) {
			return ReclaimRejectImmutableMismatch
		}
	}
	return reclaimResizeRejection(receiver, pod)
}

func reclaimResizeRejection(receiver *v1alpha1.Sandbox, pod *corev1.Pod) string {
	if err := inplaceupdate.CheckMemoryDownscale(receiver, pod); err != nil {
		return ReclaimRejectResizeIncompatible
	}
	changes := inplaceupdate.DefaultBuildResizeContainers(inplaceupdate.InPlaceUpdateOptions{Box: receiver, Pod: pod})
	if len(changes) == 0 {
		return ""
	}
	// Check both the engine's target and the effective strategic merge. The
	// latter retains requests and limits omitted from the receiver template.
	if _, _, changed := inplaceupdate.CheckResizeQoSChange(receiver, pod); changed {
		return ReclaimRejectResizeQoS
	}
	for i := range changes {
		c := &changes[i]
		live := utils.FindContainer(c.Name, pod.Spec.Containers)
		c.Resources.Requests = mergedResizeResources(live.Resources.Requests, c.Resources.Requests)
		c.Resources.Limits = mergedResizeResources(live.Resources.Limits, c.Resources.Limits)
		if err := ValidateResizeResources(c.Resources.Requests, c.Resources.Limits); err != nil {
			return ReclaimRejectResizeIncompatible
		}
	}
	merged := &v1alpha1.Sandbox{}
	merged.Spec.Template = &corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: changes}}
	if _, _, changed := inplaceupdate.CheckResizeQoSChange(merged, pod); changed {
		return ReclaimRejectResizeQoS
	}
	return ""
}

func mergedResizeResources(current, patch corev1.ResourceList) corev1.ResourceList {
	merged := corev1.ResourceList{}
	for name := range supportedResizeResources {
		if value, ok := patch[name]; ok {
			merged[name] = value
		} else if value, ok := current[name]; ok {
			merged[name] = value
		}
	}
	return merged
}

// The immutable hash excludes all resources, including storage and resource claims.
func fixedResources(container *corev1.Container) *corev1.ResourceRequirements {
	fixed := container.Resources.DeepCopy()
	for name := range supportedResizeResources {
		delete(fixed.Requests, name)
		delete(fixed.Limits, name)
	}
	return fixed
}

// Runtimes are identified by name. A donor must provide the same sidecars
// for runtime initialization and CSI mounts, regardless of their order.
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
