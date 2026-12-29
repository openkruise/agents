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

package sandboxclaim

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"reflect"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	infracache "github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/controller/sandboxclaim/core"
	"github.com/openkruise/agents/pkg/discovery"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
)

func init() {
	flag.IntVar(&concurrentReconciles, "sandboxclaim-workers", concurrentReconciles, "Max concurrent workers for SandboxClaim controller.")
	flag.IntVar(&core.MaxClaimBatchSize, "sandboxclaim-max-batch-size", core.MaxClaimBatchSize, "Maximum batch size for claiming sandboxes in a single reconcile cycle")
	flag.IntVar(&core.InitialClaimBatchSize, "sandboxclaim-initial-batch-size", core.InitialClaimBatchSize, "Initial batch size for concurrent claim operations")
}

var (
	concurrentReconciles = 500
	controllerKind       = agentsv1alpha1.GroupVersion.WithKind("SandboxClaim")
)

// Add registers the SandboxClaim controller. runtimeTLSBundle is the client TLS
// bundle for reaching TLS-capable agent-runtimes during claim post-processing;
// nil disables runtime TLS, so claiming a sandbox that already advertises the
// capability fails rather than downgrading to plaintext.
func Add(mgr manager.Manager, runtimeTLSBundle *runtimeclient.TLSBundle) error {
	if !utilfeature.DefaultFeatureGate.Enabled(features.SandboxClaimGate) || !discovery.DiscoverGVK(controllerKind) {
		return nil
	}

	// Initialize cache
	cache, err := infracache.NewCache(mgr, false)
	if err != nil {
		return fmt.Errorf("failed to create cache: %w", err)
	}

	recorder := mgr.GetEventRecorderFor("sandboxclaim")
	err = (&Reconciler{
		Client:   mgr.GetClient(),
		Scheme:   mgr.GetScheme(),
		recorder: recorder,
		controls: core.NewClaimControl(mgr.GetClient(), recorder, cache, runtimeTLSBundle),
	}).SetupWithManager(mgr)
	if err != nil {
		return err
	}
	klog.Infof("start SandboxClaimReconciler success")
	return nil
}

// Reconciler reconciles a SandboxClaim object
type Reconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	controls map[string]core.ClaimControl
	recorder record.EventRecorder
}

// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxclaims,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxclaims/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxes,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=checkpoints;sandboxtemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxsets,verbs=get
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;update;patch
// +kubebuilder:rbac:groups=core,resources=pods/resize,verbs=get;update;patch
// +kubebuilder:rbac:groups=core,resources=persistentvolumes,verbs=get;list;watch

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Fetch the SandboxClaim instance
	claim := &agentsv1alpha1.SandboxClaim{}
	if err := r.Get(ctx, req.NamespacedName, claim); err != nil {
		if errors.IsNotFound(err) {
			deleteSandboxClaimMetrics(req.Namespace, req.Name)
		}
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	logger := logf.FromContext(ctx).WithValues("sandboxclaim", klog.KObj(claim))
	logger.Info("Began to process SandboxClaim for reconcile")

	// Record sandbox claim lifecycle metrics on every reconcile
	recordSandboxClaimMetrics(claim)

	// Only the snapshot used by this reconcile may satisfy the expectation.
	if isSatisfied, unsatisfiedDuration := core.ResourceVersionExpectations.IsSatisfied(claim); !isSatisfied {
		if unsatisfiedDuration < expectations.ExpectationTimeout {
			logger.Info("Not satisfied resourceVersion for SandboxClaim, wait for cache event")
			return reconcile.Result{RequeueAfter: expectations.ExpectationTimeout - unsatisfiedDuration}, nil
		}
		logger.Info("Expectation unsatisfied overtime for SandboxClaim, wait for cache event timeout", "timeout", unsatisfiedDuration)
		core.ResourceVersionExpectations.Delete(claim)
	}

	// Initialize new status
	newStatus := claim.Status.DeepCopy()

	// Fetch SandboxSet
	var sandboxSet *agentsv1alpha1.SandboxSet
	if claim.Spec.TemplateName != "" {
		sandboxSet = &agentsv1alpha1.SandboxSet{}
		sandboxSetKey := client.ObjectKey{Namespace: claim.Namespace, Name: claim.Spec.TemplateName}
		if err := r.Get(ctx, sandboxSetKey, sandboxSet); err != nil {
			if errors.IsNotFound(err) {
				// A Completed claim must keep its terminal status; completing it again would
				// refresh CompletionTime and patch status on every reconcile. TTL cleanup
				// does not depend on the SandboxSet, so it still applies here.
				if claim.Status.Phase == agentsv1alpha1.SandboxClaimPhaseCompleted {
					strategy, err := r.getControl().EnsureClaimCompleted(ctx, core.ClaimArgs{
						Claim:     claim,
						NewStatus: newStatus,
					})
					if err != nil {
						logger.Error(err, "Failed to ensure completed claim, will retry with backoff")
						return reconcile.Result{}, err
					}
					return requeueResult(logger, strategy), nil
				}
				logger.Info("SandboxSet not found, marking claim as completed")
				core.TransitionToCompleted(newStatus, "SandboxSetNotFound",
					fmt.Sprintf("SandboxSet %s not found", claim.Spec.TemplateName))
				_, err := r.updateClaimStatus(ctx, *newStatus, claim)
				return ctrl.Result{}, err
			}
			return reconcile.Result{}, err
		}
	}

	// Construct args
	args := core.ClaimArgs{
		Claim:      claim,
		SandboxSet: sandboxSet,
		NewStatus:  newStatus,
	}

	// Calculate status
	newStatus, shouldRequeue := core.CalculateClaimStatus(args)
	if shouldRequeue {
		written, err := r.updateClaimStatus(ctx, *newStatus, claim)
		if err != nil {
			return reconcile.Result{}, err
		}
		// Report success only once Completed is written, so a failed write or a deleted claim
		// that is still in the cache is not counted twice.
		// Successful checkpoint claims complete in EnsureClaimClaiming and do not get here.
		cond := core.GetClaimCondition(newStatus, string(agentsv1alpha1.SandboxClaimConditionCompleted))
		if written && cond != nil && cond.Reason == core.ReasonAllReplicasClaimed {
			r.recorder.Event(claim, "Normal", "ClaimCompleted", newStatus.Message)
			core.RecordClaimSuccess(claim.Namespace)
		}
		return reconcile.Result{}, nil
	}

	if claim.Spec.CheckpointName != "" && claim.Status.Phase == "" {
		// Persist the start time first; restarts and external read failures must not reset the clone timeout.
		_, err := r.updateClaimStatus(ctx, *newStatus, claim)
		return ctrl.Result{Requeue: true}, err
	}

	// Execute business logic and get requeue strategy
	var strategy core.RequeueStrategy
	var err error

	// State-driven execution - each Ensure method returns its own requeue strategy
	switch newStatus.Phase {
	case agentsv1alpha1.SandboxClaimPhaseClaiming:
		strategy, err = r.getControl().EnsureClaimClaiming(ctx, args)

	case agentsv1alpha1.SandboxClaimPhaseCompleted:
		strategy, err = r.getControl().EnsureClaimCompleted(ctx, args)

	default:
		logger.Info("Unknown phase encountered", "phase", newStatus.Phase)
		r.recorder.Event(claim, "Warning", "UnknownPhase",
			fmt.Sprintf("Unknown phase: %s", newStatus.Phase))
		return ctrl.Result{}, nil
	}

	if err != nil {
		// Return error to controller-runtime for exponential backoff retry
		logger.Error(err, "Failed to ensure claim, will retry with backoff")
		return reconcile.Result{}, err
	}

	// Update status after successful execution
	// If update fails, return error to trigger retry (but lose calculated strategy)
	if _, err := r.updateClaimStatus(ctx, *newStatus, claim); err != nil {
		logger.Error(err, "Failed to update status, will retry")
		return ctrl.Result{}, err
	}

	return requeueResult(logger, strategy), nil
}

// requeueResult converts a RequeueStrategy to ctrl.Result.
func requeueResult(logger logr.Logger, strategy core.RequeueStrategy) ctrl.Result {
	if strategy.Immediate {
		logger.V(1).Info("Immediate requeue requested")
		return ctrl.Result{Requeue: true}
	}
	if strategy.After > 0 {
		logger.V(1).Info("Delayed requeue requested", "after", strategy.After)
		return ctrl.Result{RequeueAfter: strategy.After}
	}
	// No requeue, wait for Watch events
	return ctrl.Result{}
}

func (r *Reconciler) getControl() core.ClaimControl {
	return r.controls[core.CommonControlName]
}

// updateClaimStatus reports whether the status was written. It is not written if it is unchanged
// or if the claim no longer exists.
func (r *Reconciler) updateClaimStatus(ctx context.Context, newStatus agentsv1alpha1.SandboxClaimStatus, claim *agentsv1alpha1.SandboxClaim) (bool, error) {
	logger := logf.FromContext(ctx).WithValues("sandboxclaim", klog.KObj(claim))

	if reflect.DeepEqual(claim.Status, newStatus) {
		return false, nil
	}

	// Reject stale writes, including writes to a claim recreated under the same name.
	patchStatus, err := json.Marshal(map[string]any{
		"metadata": map[string]string{"resourceVersion": claim.ResourceVersion},
		"status":   newStatus,
	})
	if err != nil {
		return false, fmt.Errorf("marshal SandboxClaim status patch: %w", err)
	}
	rcvObject := &agentsv1alpha1.SandboxClaim{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: claim.Namespace,
			Name:      claim.Name,
		},
	}

	if err := r.Status().Patch(ctx, rcvObject, client.RawPatch(types.MergePatchType, patchStatus)); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		logger.Error(err, "update sandboxclaim status failed", "patchStatus", string(patchStatus))
		return false, err
	}

	// Set expectation for resource version
	core.ResourceVersionExpectations.Expect(rcvObject)

	logger.Info("update sandboxclaim status success", "status", utils.DumpJson(newStatus))
	return true, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Note: We don't watch Sandbox resources because:
	// 1. SandboxClaim is a one-time claim operation, not continuous management
	// 2. After Completed phase, the controller no longer manages claimed sandboxes (by design)
	// 3. This reduces unnecessary reconcile triggers and improves performance
	return ctrl.NewControllerManagedBy(mgr).
		Named("sandboxclaim-controller").
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrentReconciles}).
		For(&agentsv1alpha1.SandboxClaim{}, builder.WithPredicates(sandboxClaimEventPredicate())).
		Complete(r)
}

func sandboxClaimEventPredicate() predicate.Funcs {
	// Updates only enqueue: an in-flight reconcile may already hold an older snapshot.
	return predicate.Funcs{
		DeleteFunc: func(e event.DeleteEvent) bool {
			core.ResourceVersionExpectations.Delete(e.Object)
			return true
		},
	}
}
