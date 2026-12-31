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

package sessionservice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	agents "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/discovery"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils/expectations"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

var controllerKind = agents.GroupVersion.WithKind("SessionService")

const (
	fastObservationDelay     = 100 * time.Millisecond
	writeObservationBackstop = 30 * time.Second
	maxErrorBackoff          = 30 * time.Second
	stateDraining            = "draining"
	strictAffinity           = "Strict"
	bestEffortAffinity       = "BestEffort"
)

const drainAction expectations.ScaleAction = "drain"

const revisionUIDIndex = "sessionServiceUID"

// revisionHistoryLimit bounds the unused ControllerRevisions kept per SessionService.
const revisionHistoryLimit = 10

// Add registers the SessionService controller when its API is available.
func Add(mgr manager.Manager) error {
	if !discovery.DiscoverGVK(controllerKind) {
		return nil
	}
	return NewReconciler(mgr.GetClient()).SetupWithManager(mgr)
}

// Reconciler keeps cache-observation expectations local to this controller.
type Reconciler struct {
	client.Client
	Expectations expectations.ScaleExpectations
	recorder     record.EventRecorder
	// An unknown drain pins the member independently of normal write
	// expectations, so refilling a missing replica retains its own timeout.
	uncertainDrains expectations.ScaleExpectations
}

func NewReconciler(c client.Client) *Reconciler {
	return &Reconciler{
		Client:          c,
		Expectations:    expectations.NewScaleExpectations(),
		uncertainDrains: expectations.NewScaleExpectations(),
	}
}

func revisionUID(obj client.Object) []string {
	uid := obj.GetLabels()[sessionbinding.SessionServiceUIDLabel]
	if uid == "" {
		return nil
	}
	return []string{uid}
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.recorder = mgr.GetEventRecorderFor("sessionservice")
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &appsv1.ControllerRevision{}, revisionUIDIndex, revisionUID); err != nil {
		return fmt.Errorf("index SessionService revisions: %w", err)
	}
	return ctrl.NewControllerManagedBy(mgr).Named("sessionservice").
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 3,
			RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](5*time.Millisecond, maxErrorBackoff),
		}).
		For(&agents.SessionService{}, builder.WithPredicates(r.parentExpectationCleanup())).Owns(&agents.Sandbox{}).
		Owns(&appsv1.ControllerRevision{}).Complete(r)
}

// parentExpectationCleanup observes old identities directly from informer events.
// It does not filter events; normal reconciliation still handles every change.
func (r *Reconciler) parentExpectationCleanup() predicate.Funcs {
	return predicate.Funcs{
		DeleteFunc: func(e event.DeleteEvent) bool {
			r.clearExpectations(client.ObjectKeyFromObject(e.Object).String())
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld.GetUID() != e.ObjectNew.GetUID() {
				r.clearExpectations(client.ObjectKeyFromObject(e.ObjectOld).String())
			}
			return true
		},
	}
}

// +kubebuilder:rbac:groups=agents.kruise.io,resources=sessionservices,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sessionservices/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sessionservices/finalizers,verbs=update
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sessionservices/scale,verbs=get;update;patch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxes,verbs=get;list;watch;create;delete;patch
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;update;patch
// +kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;watch;create;delete

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	parent := &agents.SessionService{}
	if err := r.Get(ctx, req.NamespacedName, parent); err != nil {
		if apierrors.IsNotFound(err) {
			r.clearExpectations(req.NamespacedName.String())
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !parent.DeletionTimestamp.IsZero() {
		// Owner references delegate member deletion to Kubernetes garbage collection.
		r.clearExpectations(req.NamespacedName.String())
		return ctrl.Result{}, nil
	}
	log := logf.FromContext(ctx).WithValues("sessionService", req.NamespacedName, "sessionServiceUID", parent.UID)
	ctx = logf.IntoContext(ctx, log)
	// Only absence requests issuance. Replacing a nonempty value during
	// reconciliation would silently rotate a credential distributed to clients.
	// The Gateway rejects malformed values until an administrator corrects
	// the annotation or removes it to request a new token.
	if token := parent.Annotations[sessionbinding.AccessTokenAnnotation]; token == "" {
		// Fence competing issuers and stale observations of a recreated service.
		// The patch response also supplies the resource version for status updates.
		base := parent.DeepCopy()
		if parent.Annotations == nil {
			parent.Annotations = make(map[string]string)
		}
		parent.Annotations[sessionbinding.AccessTokenAnnotation] = runtimeconfig.NewDefaultAccessToken()
		if err := r.Patch(ctx, parent, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, fmt.Errorf("issue SessionService access token: %w", err)
		}
		log.Info("Issued SessionService access token")
	} else if r.recorder != nil && !sessionbinding.ValidAccessToken(token) {
		r.recorder.Eventf(parent, corev1.EventTypeWarning, "InvalidAccessToken",
			"Invalid access token format. Correct the %s annotation or remove it to issue a new token.", sessionbinding.AccessTokenAnnotation)
	}
	var snapshot agents.SandboxList
	if err := r.List(ctx, &snapshot, client.InNamespace(parent.Namespace),
		client.MatchingFields{fieldindex.IndexNameForOwnerRefUID: string(parent.UID)},
		client.MatchingLabels{sessionbinding.SessionServiceUIDLabel: string(parent.UID)}, client.UnsafeDisableDeepCopy); err != nil {
		return ctrl.Result{}, fmt.Errorf("list SessionService members: %w", err)
	}
	// Successful writes advance this private view without mutating the informer cache.
	members := snapshot.DeepCopy().Items

	r.observeExpectations(ctx, parent, members)

	status := calculateStatus(parent, members)

	// Shared protocol (draining, binding writes and DELETE use UID/RV conditions):
	//   replicas: Ready replacement / excess member -> draining
	//   sessions: draining -> Moving (BestEffort) or expiry/release (Strict)
	//             -> empty bindings -> DELETE -> release retention finalizer
	//             terminal + empty bindings -> DELETE, without draining
	// A manual DELETE starts Session cleanup directly from deletionTimestamp;
	// it cannot provide the pre-delete traffic protection of draining.
	expiry, progress, sessionErr := r.reconcileSessions(ctx, parent, members, status)
	// Session failures are member-local: always allow independent capacity recovery.
	replicaAfter, replicaErr := r.reconcileReplicas(ctx, parent, members, status)
	var untilExpiry time.Duration
	if !expiry.IsZero() {
		untilExpiry = max(time.Nanosecond, time.Until(expiry))
	}
	statusErr := r.updateStatus(ctx, parent, status)
	var pruneErr error
	// Prune only after the revisions to keep are committed to status.
	if replicaErr == nil && statusErr == nil {
		pruneErr = r.pruneRevisions(ctx, parent, members, status)
	}
	if err := errors.Join(sessionErr, replicaErr, statusErr, pruneErr); err != nil {
		if ctx.Err() != nil {
			return ctrl.Result{}, err
		}
		// The workqueue retries by maxErrorBackoff. Only a nearer expiry or
		// an uncertain drain retry needs a timer that preempts that backoff.
		var after time.Duration
		if !expiry.IsZero() && untilExpiry <= maxErrorBackoff {
			after = untilExpiry
		}
		if replicaErr != nil && replicaAfter == fastObservationDelay {
			after = minRequeueAfter(after, replicaAfter)
		}
		if after == 0 {
			return ctrl.Result{}, err
		}
		log.Error(err, "SessionService reconciliation will retry on schedule", "after", after)
		return ctrl.Result{RequeueAfter: after}, nil
	}
	after := minRequeueAfter(untilExpiry, replicaAfter)
	if progress {
		after = minRequeueAfter(after, writeObservationBackstop)
	}
	return ctrl.Result{RequeueAfter: after}, nil
}

// minRequeueAfter preserves exact expiry deadlines alongside observation retries.
func minRequeueAfter(a, b time.Duration) time.Duration {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	return min(a, b)
}

func owned(parent *agents.SessionService, obj metav1.Object) bool {
	owner := metav1.GetControllerOf(obj)
	return obj.GetNamespace() == parent.Namespace &&
		owner != nil &&
		owner.UID == parent.UID &&
		owner.Name == parent.Name &&
		owner.Kind == controllerKind.Kind &&
		owner.APIVersion == controllerKind.GroupVersion().String() &&
		obj.GetLabels()[sessionbinding.SessionServiceUIDLabel] == string(parent.UID)
}

func expectationKey(parent *agents.SessionService) string {
	return client.ObjectKeyFromObject(parent).String()
}

func (r *Reconciler) clearExpectations(key string) {
	r.Expectations.DeleteExpectations(key)
	r.uncertainDrains.DeleteExpectations(key)
}

func (r *Reconciler) observeExpectations(ctx context.Context, parent *agents.SessionService, snapshot []agents.Sandbox) {
	key := expectationKey(parent)
	seen := map[string]*agents.Sandbox{}
	retiring := make(map[string]bool, len(snapshot))
	for i := range snapshot {
		box := &snapshot[i]
		seen[box.Name] = box
		r.Expectations.ObserveScale(key, expectations.Create, box.Name)
		uid := string(box.UID)
		retiring[uid] = retiring[uid] || isRetiring(box) || !owned(parent, box)
	}
	for _, tracker := range []expectations.ScaleExpectations{r.Expectations, r.uncertainDrains} {
		for uid := range tracker.GetExpectations(key)[drainAction] {
			if drained, present := retiring[uid]; !present || drained {
				tracker.ObserveScale(key, drainAction, uid)
			}
		}
	}
	for name := range r.Expectations.GetExpectations(key)[expectations.Delete] {
		if sbx := seen[name]; sbx == nil || !sbx.DeletionTimestamp.IsZero() || !owned(parent, sbx) {
			logf.FromContext(ctx).Info("observed completed SessionService deletion", "sandbox", name)
			r.Expectations.ObserveScale(key, expectations.Delete, name)
		}
	}
}

func (r *Reconciler) updateStatus(ctx context.Context, parent *agents.SessionService, status *agents.SessionServiceStatus) error {
	if apiequality.Semantic.DeepEqual(parent.Status, *status) {
		return nil
	}
	updated := parent.DeepCopy()
	updated.Status = *status.DeepCopy()
	if err := r.Status().Update(ctx, updated); err != nil {
		return fmt.Errorf("update SessionService status: %w", err)
	}
	// Publish only committed transitions. A status conflict or a change to
	// the sampled member names must not produce another warning.
	next := meta.FindStatusCondition(updated.Status.Conditions, agents.SessionServiceConditionDrainBlocked)
	old := meta.FindStatusCondition(parent.Status.Conditions, agents.SessionServiceConditionDrainBlocked)
	if newDrainWarning(old, next) {
		if r.recorder != nil {
			r.recorder.Eventf(updated, corev1.EventTypeWarning, agents.SessionServiceConditionDrainBlocked, "%s: %s", next.Reason, next.Message)
		}
		logf.FromContext(ctx).Info("SessionService drain blocked", "reason", next.Reason, "detail", next.Message)
	}
	return nil
}

// The migration message ends with the observed wait cause after "; ". Ignore
// changes in the preceding count and member sample when publishing Events.
func newDrainWarning(old, next *metav1.Condition) bool {
	if next == nil || next.Status != metav1.ConditionTrue {
		return false
	}
	if old == nil || old.Status != next.Status || old.Reason != next.Reason {
		return true
	}
	if next.Reason == agents.SessionServiceDrainReasonMigrationPending {
		_, before, _ := strings.Cut(old.Message, "; ")
		_, after, _ := strings.Cut(next.Message, "; ")
		return before != after
	}
	return false
}
