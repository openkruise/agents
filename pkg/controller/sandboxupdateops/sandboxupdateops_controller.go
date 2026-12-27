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

package sandboxupdateops

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"reflect"
	"sort"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	intstrutil "k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/discovery"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

const finalizerName = "agents.kruise.io/sandboxupdateops-protection"

var (
	concurrentReconciles        = 1
	controllerKind              = agentsv1alpha1.GroupVersion.WithKind("SandboxUpdateOps")
	ResourceVersionExpectations = expectations.NewResourceVersionExpectation()
)

const (
	eventReasonSandboxUpdateOpsPhaseChanged = "SandboxUpdateOpsPhaseChanged"
)

func init() {
	flag.IntVar(&concurrentReconciles, "sandboxupdateops-workers", concurrentReconciles, "Max concurrent workers for SandboxUpdateOps controller.")
}

// Reconciler reconciles a SandboxUpdateOps object
type Reconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

// Add creates a new SandboxUpdateOps controller and adds it to the Manager.
func Add(mgr manager.Manager) error {
	if !discovery.DiscoverGVK(controllerKind) {
		return nil
	}
	err := (&Reconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
	}).SetupWithManager(mgr)
	if err != nil {
		return err
	}
	klog.Infof("Started SandboxUpdateOpsReconciler successfully")
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.Recorder = mgr.GetEventRecorderFor("sandboxupdateops")
	return ctrl.NewControllerManagedBy(mgr).
		Named("sandboxupdateops-controller").
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrentReconciles}).
		For(&agentsv1alpha1.SandboxUpdateOps{}).
		Watches(&agentsv1alpha1.Sandbox{}, &SandboxEventHandler{}).
		Complete(r)
}

// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxupdateops,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxupdateops/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxes,verbs=get;list;watch;patch;update

// Reconcile handles SandboxUpdateOps reconciliation.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	klog.InfoS("Reconciling SandboxUpdateOps", "namespacedName", req.NamespacedName)

	// 1. Get SandboxUpdateOps
	ops := &agentsv1alpha1.SandboxUpdateOps{}
	if err := r.Get(ctx, req.NamespacedName, ops); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// 2. Check if another SandboxUpdateOps in the same namespace is already Updating
	if active, err := r.anotherOpsUpdating(ctx, ops); err != nil {
		return ctrl.Result{}, err
	} else if active {
		return ctrl.Result{}, nil
	}

	// 3. Handle deletion: clean up sandbox labels
	if !ops.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, ops)
	}

	// 3. Ensure finalizer is present
	if !controllerutil.ContainsFinalizer(ops, finalizerName) {
		controllerutil.AddFinalizer(ops, finalizerName)
		if err := r.Update(ctx, ops); err != nil {
			return ctrl.Result{}, err
		}
	}

	// 4. Terminal state, return directly
	if ops.Status.Phase == agentsv1alpha1.SandboxUpdateOpsCompleted ||
		ops.Status.Phase == agentsv1alpha1.SandboxUpdateOpsFailed {
		return ctrl.Result{}, nil
	}

	// Admission cannot protect already stored operations. An empty selector
	// would match every Sandbox in the namespace and cannot be narrowed.
	if emptyUpdateSelector(ops.Spec.Selector) {
		return r.failEmptySelector(ctx, ops)
	}
	selector, err := metav1.LabelSelectorAsSelector(ops.Spec.Selector)
	if err != nil {
		return ctrl.Result{}, err
	}

	// 4. List matching sandboxes in the same namespace (exclude sandboxes controlled by SandboxSet)
	sandboxList := &agentsv1alpha1.SandboxList{}
	if err := r.List(ctx, sandboxList,
		client.InNamespace(ops.Namespace),
		client.MatchingLabelsSelector{Selector: selector},
		client.UnsafeDisableDeepCopy); err != nil {
		return ctrl.Result{}, err
	}

	// 5. Classify sandbox states
	updated, failed, updating, candidates, resumeSucceedCandidates, requeueResult := r.classifySandboxes(ctx, sandboxList, ops)
	if requeueResult != nil {
		return *requeueResult, nil
	}

	total := updated + failed + updating + int32(len(candidates)) // #nosec G115 -- K8s object count
	newStatus := ops.Status.DeepCopy()
	newStatus.ObservedGeneration = ops.Generation
	newStatus.Replicas = total
	newStatus.UpdatedReplicas = updated
	newStatus.FailedReplicas = failed
	newStatus.UpdatingReplicas = updating

	// sort candidates by name for deterministic upgrade order
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Name < candidates[j].Name
	})

	// 6. Phase state machine
	switch {
	case ops.Status.Phase == "" || ops.Status.Phase == agentsv1alpha1.SandboxUpdateOpsPending:
		newStatus.Phase = agentsv1alpha1.SandboxUpdateOpsUpdating

	case updated+failed == total && len(candidates) == 0:
		if failed > 0 {
			newStatus.Phase = agentsv1alpha1.SandboxUpdateOpsFailed
		} else {
			newStatus.Phase = agentsv1alpha1.SandboxUpdateOpsCompleted
		}
	}

	// Process phase 2: patch template for ResumeSucceed sandboxes (no concurrency
	// limit). These sandboxes already resumed with the OLD template and just need
	// the template patch + annotation removal to proceed with the actual upgrade.
	// New upgrades start only in Updating phase, not paused, with candidates left.
	var patchErr error
	var requeueConfiguration bool
	if newStatus.Phase == agentsv1alpha1.SandboxUpdateOpsUpdating && !ops.Spec.Paused {
		patchErr = r.patchResumeSucceedSandboxes(ctx, resumeSucceedCandidates, ops)
		if len(candidates) > 0 {
			var upgradeErr error
			requeueConfiguration, upgradeErr = r.startCandidateUpgrades(ctx, ops, candidates, updating, failed, total)
			if patchErr == nil {
				patchErr = upgradeErr
			}
		}
	}

	// 7. Update status first, then return patch error for requeue
	if err := r.updateStatus(ctx, ops, newStatus); err != nil {
		return ctrl.Result{}, err
	}
	if patchErr != nil {
		return ctrl.Result{}, patchErr
	}
	if requeueConfiguration {
		// Unclaimed configuration updates do not enqueue this ops through sandbox events.
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	return ctrl.Result{}, nil
}

// anotherOpsUpdating reports whether a different SandboxUpdateOps in the same
// namespace is already Updating.
// TODO: This is a short-term solution to prevent concurrent ops in the same namespace.
//
//	A more robust approach would be using a webhook to reject creation when an active ops exists,
//	or implementing a queue/priority-based scheduling mechanism.
func (r *Reconciler) anotherOpsUpdating(ctx context.Context, ops *agentsv1alpha1.SandboxUpdateOps) (bool, error) {
	opsList := &agentsv1alpha1.SandboxUpdateOpsList{}
	if err := r.List(ctx, opsList, client.InNamespace(ops.Namespace), client.UnsafeDisableDeepCopy); err != nil {
		return false, err
	}
	for i := range opsList.Items {
		other := &opsList.Items[i]
		if other.Name != ops.Name && other.Status.Phase == agentsv1alpha1.SandboxUpdateOpsUpdating {
			klog.InfoS("Another SandboxUpdateOps is already updating, skipping this one",
				"current", klog.KObj(ops), "active", klog.KObj(other))
			return true, nil
		}
	}
	return false, nil
}

// startCandidateUpgrades patches up to maxUnavailable-minus-in-progress
// candidates, accounting for in-progress and failed updates. It returns
// whether an unclaimed configuration update needs a timed requeue and the
// first patch error.
func (r *Reconciler) startCandidateUpgrades(ctx context.Context, ops *agentsv1alpha1.SandboxUpdateOps, candidates []*agentsv1alpha1.Sandbox, updating, failed, total int32) (bool, error) {
	maxConcurrent := calculateMaxUnavailable(ops.Spec.UpdateStrategy.MaxUnavailable, total)
	toUpgrade := int(maxConcurrent) - int(updating) - int(failed)
	if toUpgrade > len(candidates) {
		toUpgrade = len(candidates)
	}
	var patchErr error
	var requeueConfiguration bool
	for i := 0; i < toUpgrade; i++ {
		klog.InfoS("Applying patch to sandbox", "sandbox", klog.KObj(candidates[i]), "ops", klog.KObj(ops))

		unclaimedConfig, err := r.applySandboxPatch(ctx, candidates[i], ops)
		if err != nil {
			klog.ErrorS(err, "Failed to apply patch to sandbox",
				"sandbox", klog.KObj(candidates[i]), "ops", klog.KObj(ops))
			r.Recorder.Eventf(ops, v1.EventTypeWarning, "PatchFailed",
				"Failed to patch sandbox %s: %v", candidates[i].Name, err)
			if patchErr == nil {
				patchErr = err
			}
		} else {
			r.Recorder.Eventf(ops, v1.EventTypeNormal, "SandboxUpgrading",
				"Upgrading sandbox %s", candidates[i].Name)
			if unclaimedConfig {
				requeueConfiguration = true
			}
		}
	}
	return requeueConfiguration, patchErr
}

// patchResumeSucceedSandboxes applies template patches (phase 2) to sandboxes
// that have already resumed with the old template. Returns the first error
// encountered, if any.
func (r *Reconciler) patchResumeSucceedSandboxes(ctx context.Context, candidates []*agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps) error {
	var patchErr error
	for _, sbx := range candidates {
		klog.InfoS("Applying template patch (phase 2)", "sandbox", klog.KObj(sbx), "ops", klog.KObj(ops))
		if err := r.applyTemplatePatch(ctx, sbx, ops); err != nil {
			klog.ErrorS(err, "Failed to apply template patch (phase 2)",
				"sandbox", klog.KObj(sbx), "ops", klog.KObj(ops))
			r.Recorder.Eventf(ops, v1.EventTypeWarning, "PatchFailed",
				"Failed to patch sandbox %s: %v", sbx.Name, err)
			if patchErr == nil {
				patchErr = err
			}
		} else {
			r.Recorder.Eventf(ops, v1.EventTypeNormal, "SandboxUpgrading",
				"Patching sandbox %s after resuming", sbx.Name)
		}
	}
	return patchErr
}

// isStateIncluded checks whether the given sandbox phase is among the states
// eligible as upgrade candidates. Upgrading is always implicitly included,
// because sandboxes already being upgraded by this ops must be tracked
// regardless of the StateFilter configuration. When StateFilter is nil or
// has no States, only Running is eligible by default — Paused sandboxes
// require an explicit StateFilter to avoid breaking existing installations.
func isStateIncluded(ops *agentsv1alpha1.SandboxUpdateOps, phase agentsv1alpha1.SandboxPhase) bool {
	if phase == agentsv1alpha1.SandboxUpgrading {
		return true
	}
	var states []agentsv1alpha1.SandboxPhase
	if ops.Spec.StateFilter != nil {
		states = ops.Spec.StateFilter.States
	}
	if len(states) == 0 {
		return phase == agentsv1alpha1.SandboxRunning
	}
	for _, s := range states {
		if s == phase {
			return true
		}
	}
	return false
}

func (r *Reconciler) classifySandboxes(ctx context.Context, sandboxList *agentsv1alpha1.SandboxList, ops *agentsv1alpha1.SandboxUpdateOps) (updated, failed, updating int32, candidates, resumeSucceedCandidates []*agentsv1alpha1.Sandbox, requeueResult *ctrl.Result) {
	logger := klog.FromContext(ctx).WithValues("ops", klog.KObj(ops))
	for i := range sandboxList.Items {
		sbx := &sandboxList.Items[i]
		if !sbx.DeletionTimestamp.IsZero() {
			continue
		}
		// Terminal phases (Succeeded/Failed) are always excluded — these
		// sandboxes have completed their lifecycle and cannot be upgraded.
		if sbx.Status.Phase == agentsv1alpha1.SandboxSucceeded ||
			sbx.Status.Phase == agentsv1alpha1.SandboxFailed {
			continue
		}
		// The state filter only gates new candidates. A sandbox already claimed by
		// this ops must stay tracked regardless of its phase (e.g. Resuming after
		// a user un-pause mid two-phase upgrade), otherwise the ops could complete
		// while the sandbox is still pending its template patch.
		if sbx.Labels[agentsv1alpha1.LabelSandboxUpdateOps] != ops.Name &&
			!isStateIncluded(ops, sbx.Status.Phase) {
			continue
		}

		// Skip sandboxes controlled by SandboxSet (pool sandboxes, not intended for update)
		if sandboxobservation.ControlledBySandboxSet(sbx) {
			continue
		}

		// Check ResourceVersionExpectations: skip sandbox if cache is stale
		ResourceVersionExpectations.Observe(sbx)
		if isSatisfied, unsatisfiedDuration := ResourceVersionExpectations.IsSatisfied(sbx); !isSatisfied {
			if unsatisfiedDuration < expectations.ExpectationTimeout {
				logger.Info("Not satisfied resourceVersion for Sandbox in SandboxUpdateOps, wait for cache event",
					"sandbox", klog.KObj(sbx))
				requeueResult = &ctrl.Result{RequeueAfter: expectations.ExpectationTimeout - unsatisfiedDuration}
				return
			}
			logger.Info("ResourceVersionExpectations unsatisfied overtime for Sandbox in SandboxUpdateOps, wait for cache event timeout",
				"sandbox", klog.KObj(sbx), "timeout", unsatisfiedDuration)
			ResourceVersionExpectations.Delete(sbx)
		}

		category := r.classifySandbox(ctx, sbx, ops)
		logger.Info("Classified sandbox", "sandbox", klog.KObj(sbx), "category", category)

		switch category {
		case sandboxUpdated:
			r.syncSandboxUpgradeState(ctx, sbx, ops, sandboxUpdated)
			updated++
		case sandboxFailed:
			r.syncSandboxUpgradeState(ctx, sbx, ops, sandboxFailed)
			failed++
		case sandboxUpdating:
			r.syncSandboxUpgradeState(ctx, sbx, ops, sandboxUpdating)
			updating++
		case sandboxNoNeedUpdate:
			continue
		case sandboxCandidate:
			// upgrade-failed label is cleared during applySandboxPatch
			candidates = append(candidates, sbx)
		case sandboxResumeSucceed:
			r.syncSandboxUpgradeState(ctx, sbx, ops, sandboxResumeSucceed)
			updating++
			resumeSucceedCandidates = append(resumeSucceedCandidates, sbx)
		}
	}
	return
}

type sandboxUpdateState int

const (
	sandboxCandidate     sandboxUpdateState = iota // not yet started
	sandboxUpdating                                // upgrading in progress
	sandboxUpdated                                 // upgrade completed
	sandboxFailed                                  // upgrade failed
	sandboxNoNeedUpdate                            // template already matches patch, skip entirely
	sandboxResumeSucceed                           // resume succeeded, ready for template patch (phase 2)
)

func (s sandboxUpdateState) String() string {
	switch s {
	case sandboxCandidate:
		return "Candidate"
	case sandboxUpdating:
		return "Updating"
	case sandboxUpdated:
		return "Updated"
	case sandboxFailed:
		return "Failed"
	case sandboxNoNeedUpdate:
		return "NoNeedUpdate"
	case sandboxResumeSucceed:
		return "ResumeSucceed"
	default:
		return "Unknown"
	}
}

func (r *Reconciler) classifySandbox(ctx context.Context, sbx *agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps) sandboxUpdateState {
	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(sbx), "ops", klog.KObj(ops))
	otherOpsName := sbx.Labels[agentsv1alpha1.LabelSandboxUpdateOps]
	// If the sandbox has a label from another ops, check whether that ops
	// is still active. An active ops (Pending/Updating) owns the sandbox.
	if otherOpsName != "" && otherOpsName != ops.Name {
		otherOps := &agentsv1alpha1.SandboxUpdateOps{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: sbx.Namespace, Name: otherOpsName}, otherOps); err == nil &&
			(otherOps.Status.Phase == agentsv1alpha1.SandboxUpdateOpsPending ||
				otherOps.Status.Phase == agentsv1alpha1.SandboxUpdateOpsUpdating) {
			logger.Info("Sandbox is being updated by another active ops, skipping", "otherOps", otherOpsName)
			return sandboxNoNeedUpdate
		}
	}
	// Sandbox has no ops label, or the previous ops is no longer active.
	// Treat it as a fresh candidate for the current ops.
	if otherOpsName != ops.Name {
		if isSandboxOpsApplied(sbx, ops) && sbx.Status.Phase != agentsv1alpha1.SandboxUpgrading &&
			(len(ops.Spec.Patch.Raw) > 0 || sbx.Generation == sbx.Status.ObservedGeneration) {
			return sandboxNoNeedUpdate
		}
		// Only Running, Upgrading, and explicitly included states are eligible
		// as new upgrade candidates.
		if !isStateIncluded(ops, sbx.Status.Phase) {
			return sandboxNoNeedUpdate
		}
		// Only a fully paused sandbox (Paused condition=True with
		// spec.Paused=true) can enter the two-phase upgrade. Transient
		// states — pause still in progress, or an un-pause already
		// requested — are skipped here; the sandbox will be picked up by a
		// later reconcile once it stabilizes.
		if sbx.Status.Phase == agentsv1alpha1.SandboxPaused {
			pausedCond := findCondition(sbx.Status.Conditions, string(agentsv1alpha1.SandboxConditionPaused))
			if pausedCond == nil || pausedCond.Status != metav1.ConditionTrue {
				return sandboxNoNeedUpdate
			}
			if !sbx.Spec.Paused {
				return sandboxNoNeedUpdate
			}
		}
		// An orphaned installer attempt (its ops was deleted mid-install)
		// owns the sandbox until it reaches a terminal state. Overwriting
		// the policy mid-attempt would skip the new version's PreUpgrade,
		// inherit the old install deadline, and risk two installers writing
		// the target filesystem concurrently.
		if sbx.Status.Phase == agentsv1alpha1.SandboxUpgrading &&
			sbx.Spec.UpgradePolicy != nil &&
			sbx.Spec.UpgradePolicy.Type == agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate &&
			sbx.Status.UpgradingPatchVersion != ops.Spec.UpdateStrategy.PatchVersion {
			cond := findCondition(sbx.Status.Conditions, string(agentsv1alpha1.SandboxConditionUpgrading))
			if cond != nil && cond.Status == metav1.ConditionFalse &&
				(cond.Reason == agentsv1alpha1.SandboxUpgradingReasonPreUpgrade ||
					cond.Reason == agentsv1alpha1.SandboxUpgradingReasonInstalling ||
					cond.Reason == agentsv1alpha1.SandboxUpgradingReasonPostUpgrade) {
				logger.Info("Installer attempt for another patch version is in progress, waiting for it to finish",
					"upgradingPatchVersion", sbx.Status.UpgradingPatchVersion)
				return sandboxUpdating
			}
		}

		// Pre-validate InplaceUpdate feasibility before patching. An infeasible patch
		// (changing the hash-immutable-part) would otherwise be detected by the
		// sandbox controller only after the sandbox was patched; failing here keeps
		// the sandbox untouched and, since the patch is identical for all sandboxes,
		// drives the ops to Failed within a single reconcile cycle.
		if ops.Spec.UpdateStrategy.Type == agentsv1alpha1.SandboxUpdateOpsStrategyInplaceUpdate {
			if msg := validateInplaceUpdateFeasible(sbx, ops); msg != "" {
				logger.Info("Sandbox cannot be updated in place", "reason", msg)
				r.Recorder.Eventf(ops, v1.EventTypeWarning, "ValidationFailed",
					"Sandbox %s cannot be updated in place: %s", sbx.Name, msg)
				return sandboxFailed
			}
		}
		return sandboxCandidate
	}

	if sbx.Generation != sbx.Status.ObservedGeneration {
		return sandboxUpdating
	}

	// Configuration-only requests must not inherit an earlier upgrade's verdict.
	if isPauseResumeOnly(ops) {
		if isSandboxOpsApplied(sbx, ops) {
			return sandboxUpdated
		}
		return sandboxCandidate
	}

	// Terminal: upgrade completed. All strategies, including InplaceUpdate,
	// report their outcome through the Upgrading condition because they all
	// run through the sandbox controller's upgrade lifecycle.
	if isUpgradeSucceeded(sbx, ops) {
		return sandboxUpdated
	}

	cond := findCondition(sbx.Status.Conditions, string(agentsv1alpha1.SandboxConditionUpgrading))
	if cond != nil {
		// Terminal: upgrade failed
		if cond.Status == metav1.ConditionFalse &&
			(cond.Reason == agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed ||
				cond.Reason == agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed ||
				cond.Reason == agentsv1alpha1.SandboxUpgradingReasonUpgradePodFailed ||
				cond.Reason == agentsv1alpha1.SandboxUpgradingReasonCheckpointFailed ||
				cond.Reason == agentsv1alpha1.SandboxUpgradingReasonInstallingFailed) {
			return sandboxFailed
		}
		// Phase 2 applies the template patch and consumes the resume trigger before either upgrade strategy proceeds.
		if cond.Reason == agentsv1alpha1.SandboxUpgradingReasonResumeSucceed {
			return sandboxResumeSucceed
		}
	}

	// Patched by this ops but never entered the upgrade flow — every declared
	// change is already on the sandbox spec. This covers template patches
	// whose SMP result equals the current template (the change was applied
	// without the upgrade flow). Counted as updated so the ops reports the
	// applied sandboxes instead of completing with replicas=0.
	if cond == nil && isSandboxOpsApplied(sbx, ops) {
		return sandboxUpdated
	}

	// The sandbox is labeled by this updateops and Running, yet it never entered
	// the upgrade flow (no Upgrading condition) and its template still
	// differs from the patch target. This happens when phase 1 set only the
	// resume trigger and the sandbox was un-paused (spec.Paused=false)
	// before it reached ResumeSucceed, so the template patch was never
	// applied. Treat it as resume-succeeded so Reconcile applies the
	// pending template patch. InstallerUpdate starts its own upgrade flow,
	// but still needs phase 2 when the resume trigger has not been consumed.
	if cond == nil && sbx.Status.Phase == agentsv1alpha1.SandboxRunning &&
		(!isInstallerUpdateOps(ops) || sbx.Annotations[agentsv1alpha1.AnnotationUpgradeResumeTrigger] == agentsv1alpha1.True) {
		return sandboxResumeSucceed
	}

	// All other states with ops label (Running / Upgrading / Pending etc.)
	// are considered upgrading-in-progress, occupying maxUnavailable quota
	return sandboxUpdating
}

func findCondition(conditions []metav1.Condition, condType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}

func isUpgradeSucceeded(sbx *agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps) bool {
	cond := findCondition(sbx.Status.Conditions, string(agentsv1alpha1.SandboxConditionUpgrading))
	return cond != nil &&
		cond.Reason == agentsv1alpha1.SandboxUpgradingReasonSucceeded &&
		cond.Status == metav1.ConditionTrue &&
		(!isInstallerUpdateOps(ops) || sbx.Status.InstalledPatchVersion == ops.Spec.UpdateStrategy.PatchVersion)
}

// syncSandboxUpgradeState aligns the sandbox's upgrade-failed label and
// spec.upgradePolicy with its classification in a single merge patch:
//   - sandboxFailed adds the upgrade-failed label;
//   - sandboxUpdated removes the label and clears spec.upgradePolicy, so
//     later template changes fall back to the default behavior instead of
//     silently re-entering the pod-replacement upgrade lifecycle;
//   - any other state only removes a stale upgrade-failed label, keeping
//     the policy so the sandbox controller can finish the upgrade.
//
// It is best-effort: patch errors are logged but never block reconciliation;
// handleDeletion provides a second cleanup chance when the ops is deleted.
func (r *Reconciler) syncSandboxUpgradeState(ctx context.Context, sbx *agentsv1alpha1.Sandbox, ops *agentsv1alpha1.SandboxUpdateOps, state sandboxUpdateState) {
	if isPauseResumeOnly(ops) || sbx.Labels[agentsv1alpha1.LabelSandboxUpdateOps] != ops.Name {
		return
	}
	hasFailedLabel := sbx.Labels[agentsv1alpha1.LabelSandboxUpgradeFailed] == agentsv1alpha1.True
	wantFailedLabel := state == sandboxFailed
	clearPolicy := state == sandboxUpdated && sbx.Spec.UpgradePolicy != nil

	if hasFailedLabel == wantFailedLabel && !clearPolicy {
		return // already in desired state
	}

	logger := klog.FromContext(ctx).WithValues("sandbox", klog.KObj(sbx), "ops", klog.KObj(ops), "state", state)
	payload := map[string]any{}
	if hasFailedLabel != wantFailedLabel {
		var labelValue any
		if wantFailedLabel {
			labelValue = agentsv1alpha1.True
		}
		payload["metadata"] = map[string]any{
			"labels": map[string]any{
				agentsv1alpha1.LabelSandboxUpgradeFailed: labelValue,
			},
		}
	}
	if clearPolicy {
		payload["spec"] = map[string]any{"upgradePolicy": nil}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		logger.Error(err, "Failed to encode sandbox cleanup patch")
		return
	}

	rcvObject := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: sbx.Namespace, Name: sbx.Name},
	}
	if err := r.Patch(ctx, rcvObject, client.RawPatch(types.MergePatchType, data)); err != nil {
		logger.Error(err, "Failed to sync sandbox upgrade state")
		return
	}
	logger.Info("Synced sandbox upgrade state")
	ResourceVersionExpectations.Expect(rcvObject)
}

func calculateMaxUnavailable(maxUnavailable *intstrutil.IntOrString, total int32) int32 {
	if maxUnavailable == nil {
		return 1 // default: one at a time
	}
	val, err := intstrutil.GetScaledValueFromIntOrPercent(
		intstrutil.ValueOrDefault(maxUnavailable, intstrutil.FromInt32(1)),
		int(total), true)
	if err != nil || val <= 0 {
		return 1
	}
	return int32(val) // #nosec G115 -- val derived from int32 total
}

func emptyUpdateSelector(selector *metav1.LabelSelector) bool {
	return selector == nil || len(selector.MatchLabels)+len(selector.MatchExpressions) == 0
}

func (r *Reconciler) failEmptySelector(ctx context.Context, ops *agentsv1alpha1.SandboxUpdateOps) (ctrl.Result, error) {
	// Release only previously tracked Sandboxes. In particular, a resumed
	// Sandbox must not wait forever for a template patch we will never apply.
	if result, err := r.cleanupTrackedSandboxes(ctx, ops); err != nil || !result.IsZero() {
		return result, err
	}
	status := ops.Status.DeepCopy()
	status.ObservedGeneration = ops.Generation
	status.Phase = agentsv1alpha1.SandboxUpdateOpsFailed
	status.UpdatingReplicas = 0
	if err := r.updateStatus(ctx, ops, status); err != nil {
		return ctrl.Result{}, err
	}
	if r.Recorder != nil {
		r.Recorder.Event(ops, v1.EventTypeWarning, "InvalidSelector",
			"spec.selector must not be empty. Create a new operation with an explicit selector.")
	}
	return ctrl.Result{}, nil
}

func (r *Reconciler) handleDeletion(ctx context.Context, ops *agentsv1alpha1.SandboxUpdateOps) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(ops, finalizerName) {
		return ctrl.Result{}, nil
	}
	if result, err := r.cleanupTrackedSandboxes(ctx, ops); err != nil || !result.IsZero() {
		return result, err
	}
	controllerutil.RemoveFinalizer(ops, finalizerName)
	if err := r.Update(ctx, ops); err != nil {
		return ctrl.Result{}, err
	}
	logf.FromContext(ctx).Info("Finalizer removed, SandboxUpdateOps can be deleted", "ops", klog.KObj(ops))
	return ctrl.Result{}, nil
}

func (r *Reconciler) cleanupTrackedSandboxes(ctx context.Context, ops *agentsv1alpha1.SandboxUpdateOps) (ctrl.Result, error) {
	logger := logf.FromContext(ctx).WithValues("ops", klog.KObj(ops))
	pauseResumeOnly := isPauseResumeOnly(ops)
	emptySelector := emptyUpdateSelector(ops.Spec.Selector)

	// List sandboxes with ops label
	sandboxList := &agentsv1alpha1.SandboxList{}
	if err := r.List(ctx, sandboxList,
		client.InNamespace(ops.Namespace),
		client.MatchingLabels{agentsv1alpha1.LabelSandboxUpdateOps: ops.Name},
		client.UnsafeDisableDeepCopy,
	); err != nil {
		return ctrl.Result{}, err
	}

	// Only upgrade operations own the resume trigger; configuration-only requests preserve it.
	var result ctrl.Result
	for i := range sandboxList.Items {
		sbx := &sandboxList.Items[i]
		if sbx.Labels[agentsv1alpha1.LabelSandboxUpdateOps] != ops.Name {
			continue
		}
		metadata := map[string]any{
			"labels": map[string]any{
				agentsv1alpha1.LabelSandboxUpdateOps: nil,
			},
		}
		removeTrigger := !pauseResumeOnly
		policy := sbx.Spec.UpgradePolicy
		clearPolicy := removeTrigger && policy != nil && isUpgradeSucceeded(sbx, ops)
		if emptySelector {
			// A concurrent phase transition or policy change invalidates the cleanup decision.
			metadata["resourceVersion"] = sbx.ResourceVersion
			if policy != nil && policy.Type == agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate {
				if !isInstallerUpdateOps(ops) || policy.PatchVersion != ops.Spec.UpdateStrategy.PatchVersion {
					removeTrigger, clearPolicy = false, false
				} else if sbx.Annotations[agentsv1alpha1.AnnotationUpgradeResumeTrigger] == agentsv1alpha1.True {
					// Removing the trigger alone authorizes installation. Cancel the pending
					// policy in the same patch, but never interrupt an installer in progress.
					cond := findCondition(sbx.Status.Conditions, string(agentsv1alpha1.SandboxConditionUpgrading))
					if sbx.Status.Phase == agentsv1alpha1.SandboxUpgrading && cond == nil {
						// Without either the policy or an upgrade condition, the Sandbox
						// controller can enter PreUpgrade instead of waiting for phase two.
						result.RequeueAfter = time.Second
						continue
					}
					clearPolicy = sbx.Status.Phase != agentsv1alpha1.SandboxUpgrading ||
						cond.Reason == agentsv1alpha1.SandboxUpgradingReasonResuming ||
						cond.Reason == agentsv1alpha1.SandboxUpgradingReasonResumeSucceed
				}
			}
		}
		if removeTrigger {
			metadata["annotations"] = map[string]any{
				agentsv1alpha1.AnnotationUpgradeResumeTrigger: nil,
			}
		}
		payload := map[string]any{"metadata": metadata}
		if clearPolicy {
			payload["spec"] = map[string]any{"upgradePolicy": nil}
		}
		data, err := json.Marshal(payload)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to encode cleanup patch for sandbox %s/%s: %w", sbx.Namespace, sbx.Name, err)
		}
		rcvObject := &agentsv1alpha1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Namespace: sbx.Namespace, Name: sbx.Name},
		}
		if err := r.Patch(ctx, rcvObject, client.RawPatch(types.MergePatchType, data)); err != nil {
			logger.Error(err, "Failed to remove ops label and annotation from sandbox", "sandbox", klog.KObj(sbx))
			return ctrl.Result{}, err
		}
		logger.Info("Removed ops label and annotation from sandbox", "sandbox", klog.KObj(sbx))
	}

	return result, nil
}

func (r *Reconciler) updateStatus(ctx context.Context, ops *agentsv1alpha1.SandboxUpdateOps, newStatus *agentsv1alpha1.SandboxUpdateOpsStatus) error {
	if reflect.DeepEqual(ops.Status, *newStatus) {
		return nil
	}
	oldPhase := ops.Status.Phase

	by, _ := json.Marshal(newStatus)
	patchStatus := fmt.Sprintf(`{"status":%s}`, string(by))
	rcvObject := &agentsv1alpha1.SandboxUpdateOps{
		ObjectMeta: metav1.ObjectMeta{Namespace: ops.Namespace, Name: ops.Name},
	}
	err := client.IgnoreNotFound(
		r.Status().Patch(ctx, rcvObject, client.RawPatch(types.MergePatchType, []byte(patchStatus))))
	if err != nil {
		klog.ErrorS(err, "Failed to update SandboxUpdateOps status", "ops", klog.KObj(ops), "patch", patchStatus)
	} else {
		klog.InfoS("Successfully updated SandboxUpdateOps status", "ops", klog.KObj(ops), "patch", patchStatus)
		r.recordPhaseEvent(ops, oldPhase, newStatus)
	}
	return err
}

func (r *Reconciler) recordPhaseEvent(ops *agentsv1alpha1.SandboxUpdateOps, oldPhase agentsv1alpha1.SandboxUpdateOpsPhase, newStatus *agentsv1alpha1.SandboxUpdateOpsStatus) {
	if r.Recorder == nil || oldPhase == newStatus.Phase || newStatus.Phase == "" {
		return
	}

	eventType := v1.EventTypeNormal
	if newStatus.Phase == agentsv1alpha1.SandboxUpdateOpsFailed {
		eventType = v1.EventTypeWarning
	}
	r.Recorder.Eventf(ops, eventType, eventReasonSandboxUpdateOpsPhaseChanged,
		"SandboxUpdateOps phase changed from %s to %s: total=%d, updated=%d, updating=%d, failed=%d",
		updateOpsPhaseForEvent(oldPhase), newStatus.Phase, newStatus.Replicas,
		newStatus.UpdatedReplicas, newStatus.UpdatingReplicas, newStatus.FailedReplicas)
}

func updateOpsPhaseForEvent(phase agentsv1alpha1.SandboxUpdateOpsPhase) string {
	if phase == "" {
		return "<empty>"
	}
	return string(phase)
}
