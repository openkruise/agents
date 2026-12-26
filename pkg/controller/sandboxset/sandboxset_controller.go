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

package sandboxset

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/discovery"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/lifecycle/pool"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	"github.com/openkruise/agents/pkg/utils/logs"
)

// ownerManagerScaleDown is the AnnotationOwner value this controller stamps on a
// Sandbox it locks during scale-down, distinguishing that lock from a claim lock.
const ownerManagerScaleDown = "__manager_scale_down"

func init() {
	flag.IntVar(&concurrentReconciles, "sandboxset-workers", concurrentReconciles, "Max concurrent workers for SandboxSet controller.")
	flag.IntVar(&initialBatchSize, "sandboxset-initial-batch-size", initialBatchSize, "The initial batch size to use for the api-server operation")
}

var (
	concurrentReconciles = 3
	initialBatchSize     = 16
	controllerKind       = agentsv1alpha1.GroupVersion.WithKind("SandboxSet")
)

func Add(mgr manager.Manager, sbxMaxPendingTimeout time.Duration) error {
	if !utilfeature.DefaultFeatureGate.Enabled(features.SandboxSetGate) || !discovery.DiscoverGVK(controllerKind) {
		return nil
	}
	if err := mgr.GetFieldIndexer().IndexField(context.TODO(), &agentsv1alpha1.SandboxSet{},
		fieldindex.IndexNameForSandboxSetTemplateRef, fieldindex.SandboxSetTemplateRefIndexFunc); err != nil {
		return err
	}
	err := (&Reconciler{
		Client:               mgr.GetClient(),
		Scheme:               mgr.GetScheme(),
		sbxMaxPendingTimeout: sbxMaxPendingTimeout,
	}).SetupWithManager(mgr)
	if err != nil {
		return err
	}
	klog.Infof("Started SandboxSetReconciler successfully")
	return nil
}

// Reconciler reconciles a Sandbox object
type Reconciler struct {
	client.Client
	Scheme               *runtime.Scheme
	Recorder             record.EventRecorder
	Codec                runtime.Codec
	sbxMaxPendingTimeout time.Duration
}

const (
	EventSandboxCreated       = "SandboxCreated"
	EventCreateSandboxFailed  = "CreateSandboxFailed"
	EventSandboxScaledDown    = "SandboxScaledDown"
	EventFailedSandboxDeleted = "FailedSandboxDeleted"
)

// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxsets/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxsets/finalizers,verbs=update
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxtemplates,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;watch

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	totalStart := time.Now()
	log := logf.FromContext(ctx).WithValues("sandboxset", req.NamespacedName)
	ctx = logf.IntoContext(ctx, log)
	sbs := &agentsv1alpha1.SandboxSet{}
	if err := r.Get(ctx, req.NamespacedName, sbs); err != nil {
		if apierrors.IsNotFound(err) {
			scaleUpExpectation.DeleteExpectations(req.String())
			scaleDownExpectation.DeleteExpectations(req.String())
			// Remove metrics when sandboxset is deleted
			deleteSandboxSetMetrics(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Owner-ref GC handles dependents; do not scale, update, or rewrite status
	// while the SandboxSet is terminating.
	if !sbs.DeletionTimestamp.IsZero() {
		log.Info("sandboxset is deleting, skip reconcile")
		return ctrl.Result{}, nil
	}

	recordSandboxSetMetrics(sbs)

	// Preparation
	result, err := r.initNewStatus(ctx, sbs)
	if err != nil {
		log.Error(err, "failed to init new status")
		r.Recorder.Eventf(sbs, corev1.EventTypeWarning, EventCreateSandboxFailed, "Failed to prepare sandbox template: %s", err)
		return ctrl.Result{}, err
	}
	newStatus := result.status
	legacyRevision := result.legacyRevision

	controllerKey := GetControllerKey(sbs)
	// Snapshot the unobserved creates before listing. The event handler can observe
	// one of them after the list, and it would then be neither listed nor dirty.
	pendingCreates := scaleUpExpectation.GetExpectations(controllerKey)[expectations.Create]
	groups, err := r.groupAllSandboxes(ctx, sbs)
	if err != nil {
		log.Error(err, "failed to group sandboxes")
		return ctrl.Result{}, err
	}
	var requeueAfter time.Duration
	scaleUpSatisfied, dirtyScaleUp, scaleUpTimeoutAfter := scaleExpectationSatisfied(ctx, scaleUpExpectation, controllerKey)
	scaleDownSatisfied, _, scaleDownTimeoutAfter := scaleExpectationSatisfied(ctx, scaleDownExpectation, controllerKey)
	dirtyScaleUp, missedCreates := addUnlistedCreates(dirtyScaleUp, pendingCreates, groups)
	if len(missedCreates) > 0 {
		// The groups miss a sandbox the event handler has already observed and
		// enqueued, so do not scale down or roll out from them in this round.
		log.V(logs.DebugLogLevel).Info("creates observed after listing, treat scale up as unsatisfied", "sandboxes", missedCreates)
		scaleUpSatisfied = false
	}

	calculateSandboxSetStatusFromGroup(ctx, newStatus, groups, dirtyScaleUp)
	now := time.Now()
	blockers, scalingLimitedTimeoutAfter := r.calculateScalingLimited(ctx, sbs, newStatus, groups, now)
	blockers.DirtyCreates = len(dirtyScaleUp[expectations.Create])
	requeueAfter = minimumPositiveDuration(scaleUpTimeoutAfter, scaleDownTimeoutAfter, scalingLimitedTimeoutAfter)
	// Set selector in status for scale subresource
	if newStatus.Selector == "" {
		selector, err := metav1.LabelSelectorAsSelector(&metav1.LabelSelector{
			MatchLabels: map[string]string{
				agentsv1alpha1.LabelSandboxPool:      sbs.Name,
				agentsv1alpha1.LabelSandboxIsClaimed: "false",
			},
		})
		if err != nil {
			log.Error(err, "failed to generate selector")
		} else {
			newStatus.Selector = selector.String()
		}
	}

	var allErrors error
	// Step 1: perform scale
	start := time.Now()
	delta := calculateScaleDelta(ctx, sbs, newStatus, blockers)
	log.Info("performing scale", "expect", sbs.Spec.Replicas, "actual", newStatus.Replicas,
		"available", newStatus.AvailableReplicas, "failed", blockers.Failed, "timedOut", blockers.TimedOut,
		"dirtyCreates", blockers.DirtyCreates, "delta", delta)
	if delta > 0 {
		err = r.scaleUp(ctx, delta, sbs, newStatus.UpdateRevision)
	} else if delta < 0 {
		if !scaleUpSatisfied || !scaleDownSatisfied {
			log.Info("skip scale down for scaleUpExpectation or scaleDownExpectation is not satisfied")
		} else {
			err = r.scaleDown(ctx, -delta, sbs, groups, newStatus.UpdateRevision, legacyRevision)
		}
	}
	if err != nil {
		log.Error(err, "failed to perform scale", "cost", time.Since(start))
		allErrors = errors.Join(allErrors, err)
	} else {
		log.Info("scale finished", "cost", time.Since(start))
	}

	// Step 2: delete dead sandboxes
	start = time.Now()
	if err = r.deleteDeadSandboxes(ctx, groups.Dead); err != nil {
		log.Error(err, "failed to perform garbage collection")
		allErrors = errors.Join(allErrors, err)
	} else {
		log.Info("all dead sandboxes deleted", "cost", time.Since(start))
	}

	// Step 3: perform rolling update if needed
	// update groups because status may change after scale
	if delta == 0 && scaleUpSatisfied && scaleDownSatisfied {
		updateGroups := buildUpdateGroups(groups, newStatus.UpdateRevision, legacyRevision)
		if updateGroups == nil {
			log.Info("skip rolling update: scale expectations not satisfied, waiting for pending operations")
		} else if needsUpdate(updateGroups) {
			start = time.Now()
			updateInfo := calculateUpdateInfo(sbs, updateGroups)
			// Update status with update progress
			newStatus.UpdatedReplicas = int32(updateInfo.CurrentUpdated)                   // #nosec G115 -- K8s object count
			newStatus.UpdatedAvailableReplicas = int32(len(updateGroups.UpdatedAvailable)) // #nosec G115 -- K8s object count

			if !isUpdateComplete(updateInfo) {
				log.Info("performing rolling update", "toUpdate", updateInfo.ToUpdate)
				deleted, err := r.performRollingUpdate(ctx, sbs, updateGroups, updateInfo)
				if err != nil {
					log.Error(err, "failed to perform rolling update")
					allErrors = errors.Join(allErrors, err)
				} else {
					log.Info("rolling update step finished", "deleted", deleted, "cost", time.Since(start))
				}
			}
		} else {
			// All sandboxes are up to date
			newStatus.UpdatedReplicas = newStatus.Replicas
			newStatus.UpdatedAvailableReplicas = newStatus.AvailableReplicas
		}
	}

	log.Info("reconcile done", "totalCost", time.Since(totalStart))
	if err = r.updateSandboxSetStatus(ctx, *newStatus, sbs); err != nil {
		log.Error(err, "failed to update sandboxset status")
		allErrors = errors.Join(allErrors, err)
	}
	// TODO: Revisit SandboxTemplate history cleanup as part of the SandboxSet
	// rolling-update optimization. Templates are independent resources and must
	// not be reclaimed while referenced by any Sandbox or Checkpoint.
	return ctrl.Result{RequeueAfter: requeueAfter}, allErrors
}

// scaleUp is allowed when scaleUpExpectation is satisfied
func (r *Reconciler) scaleUp(ctx context.Context, count int, sbs *agentsv1alpha1.SandboxSet, revision string) error {
	log := logf.FromContext(ctx)
	log.Info("scale up", "count", count)
	successes, err := utils.DoItSlowly(count, initialBatchSize, func() error {
		created, err := r.createSandbox(ctx, sbs, revision)
		if err != nil {
			log.Error(err, "failed to create sandbox")
			return err
		}
		log.V(logs.DebugLogLevel).Info("sandbox created", "sandbox", klog.KObj(created))
		return nil
	})
	log.Info("scale up finished", "successes", successes, "fails", count-successes)
	return err
}

// scaleDown is allowed when both scaleUpExpectation and scaleDownExpectation are satisfied.
// It prioritizes deleting old revision sandboxes first, then updated ones.
func (r *Reconciler) scaleDown(ctx context.Context, count int, sbs *agentsv1alpha1.SandboxSet, groups GroupedSandboxes, updateRevision, legacyRevision string) error {
	log := logf.FromContext(ctx)
	controllerKey := GetControllerKey(sbs)
	lock := uuid.New().String()
	log.Info("scale down", "count", count)

	// Separate candidates into old revision and updated revision.
	// Allocate a new slice to avoid aliasing the backing arrays of Creating
	// and Available. Using append(Creating, Available...) would mutate
	// Creating's backing array when it has spare capacity.
	candidates := make([]*agentsv1alpha1.Sandbox, 0, len(groups.Creating)+len(groups.Available))
	candidates = append(candidates, groups.Creating...)
	candidates = append(candidates, groups.Available...)
	var oldCandidates, updatedCandidates []*agentsv1alpha1.Sandbox
	for _, sbx := range candidates {
		if isRevisionUpdated(sbx.Labels[agentsv1alpha1.LabelTemplateHash], updateRevision, legacyRevision) {
			updatedCandidates = append(updatedCandidates, sbx)
		} else {
			oldCandidates = append(oldCandidates, sbx)
		}
	}

	deleteFunc := func(sbx *agentsv1alpha1.Sandbox) error {
		key := client.ObjectKeyFromObject(sbx)
		scaleDownExpectation.ExpectScale(controllerKey, expectations.Delete, key.Name)
		err := r.scaleDownSandbox(ctx, sbx, lock)
		if err != nil {
			log.Error(err, "failed to scale down sandbox")
			scaleDownExpectation.ObserveScale(controllerKey, expectations.Delete, key.Name)
		}
		return err
	}

	lessByScaleDownPriority := func(i, j *agentsv1alpha1.Sandbox) bool {
		return compareScaleDownPriority(i, j) < 0
	}

	// Phase 1: Delete old revision sandboxes first
	oldToDelete := findOldestSandboxes(oldCandidates, count, lessByScaleDownPriority)
	var totalSuccesses int
	successes, err := utils.DoItSlowlyWithInputs(oldToDelete, initialBatchSize, deleteFunc)
	totalSuccesses += successes
	if err != nil {
		log.Info("scale down finished", "success", totalSuccesses, "fails", len(oldToDelete)-successes)
		return err
	}

	remaining := count - len(oldToDelete)
	if remaining <= 0 {
		return nil
	}

	// Phase 2: Delete updated revision sandboxes if more needed.
	// Priority: Pending > Recycled (recycledCount desc) > Running-NotReady > Available fresh.
	updatedToDelete := findOldestSandboxes(updatedCandidates, remaining, lessByScaleDownPriority)
	successes, err = utils.DoItSlowlyWithInputs(updatedToDelete, initialBatchSize, deleteFunc)
	totalSuccesses += successes
	if err != nil {
		log.Info("scale down finished", "success", totalSuccesses, "fails", len(updatedToDelete)-successes)
		return err
	}

	log.Info("scale down finished", "success", totalSuccesses)
	return nil
}

// scaleDownPriority returns a numeric tier for scale-down ordering.
// Lower value = deleted first. Candidates are only Pending or Running phase.
func scaleDownPriority(sbx *agentsv1alpha1.Sandbox) int {
	if sbx.Status.Phase == agentsv1alpha1.SandboxPending {
		return 0
	}
	ready := sandboxobservation.Ready(sbx)
	if !ready {
		return 2 // Running but not Ready
	}
	if sbx.Status.RecycledCount > 0 {
		return 1 // Recycled
	}
	return 3 // Available fresh
}

func compareScaleDownPriority(a, b *agentsv1alpha1.Sandbox) int {
	pa, pb := scaleDownPriority(a), scaleDownPriority(b)
	if pa != pb {
		return pa - pb
	}
	if pa == 1 && a.Status.RecycledCount != b.Status.RecycledCount {
		return int(b.Status.RecycledCount) - int(a.Status.RecycledCount)
	}
	// Within the same category (and same recycledCount for Recycled),
	// prefer to delete older sandboxes first.
	return a.CreationTimestamp.Time.Compare(b.CreationTimestamp.Time)
}

// calculateScaleDelta calculates the delta for scaling, considering the
// MaxUnavailable limit. Returns a positive value for scale up, negative for
// scale down, 0 for no scaling needed.
//
// The scale-up budget is charged by startup blockers: failed sandboxes,
// Creating/ResourcePending sandboxes past the pending timeout, and dirty
// creates issued but not yet observed by the cache. Healthy observed Creating
// sandboxes do not consume the budget.
func calculateScaleDelta(ctx context.Context, sbs *agentsv1alpha1.SandboxSet, newStatus *agentsv1alpha1.SandboxSetStatus, blockers startupBlockers) int {
	delta := int(sbs.Spec.Replicas - newStatus.Replicas)
	// scale down
	if delta <= 0 {
		return delta
	}

	// Apply maxUnavailable only to physical scale-up execution. The percentage
	// base is Spec.Replicas so an empty pool can still ramp up at the configured
	// rate; the startup-budget condition in scaling_limited.go uses observed
	// replicas separately for its own accounting.
	scaleMaxUnavailable := resolveMaxUnavailable(ctx, sbs.Spec.ScaleStrategy.MaxUnavailable, sbs.Spec.Replicas)
	// Subtract sandboxes blocking startup plus unobserved dirty creates. Dirty
	// creates keep the budget conservative until the cache confirms them as
	// healthy Creating sandboxes, which release their slot.
	scaleMaxUnavailable -= blockers.total()
	// Ignore negative values.
	scaleMaxUnavailable = max(scaleMaxUnavailable, 0)
	// Delta cannot exceed maxUnavailable headroom.
	delta = min(delta, scaleMaxUnavailable)

	return delta
}

func (r *Reconciler) createSandbox(ctx context.Context, sbs *agentsv1alpha1.SandboxSet, revision string) (*agentsv1alpha1.Sandbox, error) {
	var refTemplate *agentsv1alpha1.SandboxTemplate
	if sbs.Spec.Template == nil && sbs.Spec.TemplateRef != nil {
		refTemplate = &agentsv1alpha1.SandboxTemplate{}
		if err := r.Get(ctx, client.ObjectKey{
			Namespace: sbs.Namespace,
			Name:      sbs.Spec.TemplateRef.Name,
		}, refTemplate); err != nil {
			r.Recorder.Eventf(sbs, corev1.EventTypeWarning, EventCreateSandboxFailed, "Failed to resolve sandbox template: %s", err)
			return nil, fmt.Errorf("failed to resolve sandbox template %s/%s: %w",
				sbs.Namespace, sbs.Spec.TemplateRef.Name, err)
		}
		if err := r.validateTemplateRef(ctx, refTemplate); err != nil {
			r.Recorder.Eventf(sbs, corev1.EventTypeWarning, EventCreateSandboxFailed, "Failed to validate template ref: %s", err)
			return nil, err
		}
		if refTemplate.Spec.Template == nil {
			err := fmt.Errorf("sandbox template %s/%s has no pod template", sbs.Namespace, sbs.Spec.TemplateRef.Name)
			r.Recorder.Eventf(sbs, corev1.EventTypeWarning, EventCreateSandboxFailed, "Failed to build sandbox: %s", err)
			return nil, err
		}
	}
	sbx := pool.NewSandboxFromSandboxSet(sbs, refTemplate)
	if sbs.Spec.Template != nil {
		sbx.Annotations[agentsv1alpha1.AnnotationSandboxTemplate] = fmt.Sprintf("%s-%s", sbs.Name, revision)
	}
	sbx.Labels[agentsv1alpha1.LabelTemplateHash] = revision
	if err := ctrl.SetControllerReference(sbs, sbx, r.Scheme); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, sbx); err != nil {
		r.Recorder.Eventf(sbs, corev1.EventTypeWarning, EventCreateSandboxFailed, "Failed to create sandbox: %s", err)
		return nil, err
	}
	sandboxSetSandboxesCreatedTotal.WithLabelValues(sbs.Namespace, sbs.Name).Inc()
	scaleUpExpectation.ExpectScale(GetControllerKey(sbs), expectations.Create, sbx.Name)
	r.Recorder.Eventf(sbs, corev1.EventTypeNormal, EventSandboxCreated, "Sandbox %s created", klog.KObj(sbx))
	return sbx, nil
}

func (r *Reconciler) scaleDownSandbox(ctx context.Context, sbx *agentsv1alpha1.Sandbox, lock string) (err error) {
	log := logf.FromContext(ctx).WithValues("sandbox", client.ObjectKeyFromObject(sbx)).V(logs.DebugLogLevel)
	log.Info("try to scale down sandbox")
	if sbx.Annotations[agentsv1alpha1.AnnotationLock] != "" && sbx.Annotations[agentsv1alpha1.AnnotationOwner] != ownerManagerScaleDown {
		log.Info("sandbox to be scaled down claimed before performed, skip")
		return errors.New("sandbox to be scaled down claimed before performed, skip")
	}
	// Deep copy the sandbox before mutating it to avoid corrupting the informer cache.
	sbx = sbx.DeepCopy()
	utils.LockSandbox(sbx, lock, ownerManagerScaleDown)
	if err = r.Update(ctx, sbx); err != nil {
		return fmt.Errorf("failed to lock sandbox when scaling down: %s", err)
	}
	if err = r.Delete(ctx, sbx); err != nil {
		log.Error(err, "failed to delete sandbox")
		return err
	}
	log.Info("sandbox locked and deleted")
	r.Recorder.Eventf(sbx, corev1.EventTypeNormal, EventSandboxScaledDown, "Sandbox %s locked and deleted", klog.KObj(sbx))
	return nil
}

// deleteDeadSandboxes does not need to use ScaleExpectation, because this is a garbage collection logic that does not
// require maintaining replica counts (or rather, only needs to maintain the dead group's replica count at 0), so just
// delete all dead sandboxes.
func (r *Reconciler) deleteDeadSandboxes(ctx context.Context, dead []*agentsv1alpha1.Sandbox) error {
	log := logf.FromContext(ctx).V(logs.DebugLogLevel)
	failNum := 0
	for _, sbx := range dead {
		if sbx.DeletionTimestamp != nil {
			continue
		}
		if err := r.Delete(ctx, sbx); err != nil {
			log.Error(err, "failed to delete sandbox")
			failNum++
		}
		log.Info("sandbox deleted", "sandbox", klog.KObj(sbx))
		r.Recorder.Eventf(sbx, corev1.EventTypeNormal, EventFailedSandboxDeleted, "Sandbox %s deleted", klog.KObj(sbx))
	}
	if failNum > 0 {
		return fmt.Errorf("failed to delete %d sandboxes", failNum)
	}
	return nil
}

func (r *Reconciler) updateSandboxSetStatus(ctx context.Context, newStatus agentsv1alpha1.SandboxSetStatus, sbs *agentsv1alpha1.SandboxSet) error {
	log := logf.FromContext(ctx).V(logs.DebugLogLevel)
	clone := sbs.DeepCopy()
	if err := r.Get(ctx, client.ObjectKey{Namespace: sbs.Namespace, Name: sbs.Name}, clone); err != nil {
		log.Error(err, "failed to get updated sandboxset from client")
		return client.IgnoreNotFound(err)
	}
	if reflect.DeepEqual(clone.Status, newStatus) {
		return nil
	}
	clone.Status = newStatus
	err := r.Status().Update(ctx, clone)
	if err == nil {
		log.Info("update sandboxset status success", "status", utils.DumpJson(newStatus))
		// Update metrics for availableReplicas and replicas
		sandboxSetReplicas.WithLabelValues(sbs.Namespace, sbs.Name).Set(float64(newStatus.Replicas))
		sandboxSetAvailableReplicas.WithLabelValues(sbs.Namespace, sbs.Name).Set(float64(newStatus.AvailableReplicas))
		sandboxSetDesiredReplicas.WithLabelValues(sbs.Namespace, sbs.Name).Set(float64(sbs.Spec.Replicas))
		sandboxSetUpdatedReplicas.WithLabelValues(sbs.Namespace, sbs.Name).Set(float64(newStatus.UpdatedReplicas))
		sandboxSetUpdatedAvailableReplicas.WithLabelValues(sbs.Namespace, sbs.Name).Set(float64(newStatus.UpdatedAvailableReplicas))
	} else {
		log.Error(err, "update sandboxset status failed")
	}
	return err
}

func (r *Reconciler) groupAllSandboxes(ctx context.Context, sbs *agentsv1alpha1.SandboxSet) (GroupedSandboxes, error) {
	log := logf.FromContext(ctx)
	sandboxList := &agentsv1alpha1.SandboxList{}
	if err := r.List(ctx, sandboxList,
		client.InNamespace(sbs.Namespace),
		client.MatchingFields{fieldindex.IndexNameForOwnerRefUID: string(sbs.UID)},
		client.UnsafeDisableDeepCopy,
	); err != nil {
		return GroupedSandboxes{}, err
	}
	groups := GroupedSandboxes{}
	controllerKey := GetControllerKey(sbs)
	observed := make(map[string]struct{}, len(sandboxList.Items))
	for i := range sandboxList.Items {
		sbx := &sandboxList.Items[i]
		observed[sbx.Name] = struct{}{}
		scaleUpExpectation.ObserveScale(controllerKey, expectations.Create, sbx.Name)
		debugLog := log.V(logs.DebugLogLevel).WithValues("sandbox", sbx.Name)
		state, reason := utils.GetSandboxState(sbx)
		switch state {
		case sandboxstate.Creating:
			groups.Creating = append(groups.Creating, sbx)
		case sandboxstate.Available:
			groups.Available = append(groups.Available, sbx)
		case sandboxstate.Running,
			sandboxstate.Paused,
			sandboxstate.Provisioning:
			// Claimed observations, ready or not, are never garbage collected
			// by the pool.
			groups.Used = append(groups.Used, sbx)
		case sandboxstate.Expired,
			sandboxstate.Dead:
			// Past the shutdown deadline or terminal: the pool reclaims them.
			groups.Dead = append(groups.Dead, sbx)
		default: // unknown, impossible, just in case
			return GroupedSandboxes{}, fmt.Errorf("cannot find state for sandbox %s", sbx.Name)
		}
		debugLog.Info("sandbox is grouped", "state", state, "reason", reason)
	}
	// A fast claim can remove ownership before the List observes a successful create.
	for _, name := range scaleUpExpectation.GetExpectations(controllerKey)[expectations.Create].List() {
		if _, exists := observed[name]; exists {
			continue
		}
		var sbx agentsv1alpha1.Sandbox
		if err := r.Get(ctx, client.ObjectKey{Namespace: sbs.Namespace, Name: name}, &sbx); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return GroupedSandboxes{}, fmt.Errorf("get expected Sandbox %s/%s: %w", sbs.Namespace, name, err)
		}
		if owner := metav1.GetControllerOfNoCopy(&sbx); owner == nil || owner.UID != sbs.UID {
			scaleUpExpectation.ObserveScale(controllerKey, expectations.Create, name)
		}
	}
	for _, name := range scaleDownExpectation.GetExpectations(controllerKey)[expectations.Delete].List() {
		if _, exists := observed[name]; !exists {
			scaleDownExpectation.ObserveScale(controllerKey, expectations.Delete, name)
		}
	}
	log.Info("sandbox group done", "total", len(sandboxList.Items), "creating", len(groups.Creating),
		"available", len(groups.Available), "used", len(groups.Used), "failed", len(groups.Dead))
	return groups, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	controllerName := "sandboxset-controller"
	r.Recorder = mgr.GetEventRecorderFor(controllerName)
	r.Codec = serializer.NewCodecFactory(mgr.GetScheme()).LegacyCodec(agentsv1alpha1.SchemeGroupVersion)
	return ctrl.NewControllerManagedBy(mgr).
		Named(controllerName).
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrentReconciles}).
		Watches(&agentsv1alpha1.SandboxSet{}, &handler.EnqueueRequestForObject{}).
		Watches(&agentsv1alpha1.Sandbox{}, &SandboxEventHandler{}).
		Watches(&agentsv1alpha1.SandboxTemplate{},
			handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(),
				&agentsv1alpha1.SandboxSet{}, handler.OnlyControllerOwner())).
		// User-managed SandboxTemplates have no owner reference, so map them
		// to the SandboxSets that reference them through spec.templateRef.
		Watches(&agentsv1alpha1.SandboxTemplate{},
			handler.EnqueueRequestsFromMapFunc(r.sandboxTemplateToSandboxSets)).
		Complete(r)
}

// sandboxTemplateToSandboxSets maps a SandboxTemplate change to the SandboxSets
// in the same namespace that reference it through spec.templateRef.
func (r *Reconciler) sandboxTemplateToSandboxSets(ctx context.Context, obj client.Object) []reconcile.Request {
	sbsList := &agentsv1alpha1.SandboxSetList{}
	if err := r.List(ctx, sbsList, client.InNamespace(obj.GetNamespace()),
		client.MatchingFields{fieldindex.IndexNameForSandboxSetTemplateRef: obj.GetName()}); err != nil {
		klog.FromContext(ctx).Error(err, "Failed to list SandboxSets for SandboxTemplate",
			"sandboxtemplate", klog.KObj(obj))
		return nil
	}
	requests := make([]reconcile.Request, 0, len(sbsList.Items))
	for i := range sbsList.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&sbsList.Items[i])})
	}
	return requests
}
