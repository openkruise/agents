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

package sandboxtemplate

import (
	"context"
	"flag"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/discovery"
	"github.com/openkruise/agents/pkg/features"
	template "github.com/openkruise/agents/pkg/sandboxtemplate"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	"github.com/openkruise/agents/pkg/utils/fieldindex"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
)

const (
	DefaultBuildTimeout = 30 * time.Minute
	retryInterval       = 2 * time.Second

	buildReasonRunning           = "Running"
	buildReasonProvisioned       = "Provisioned"
	buildReasonCaptured          = "Captured"
	buildReasonInterrupted       = "Interrupted"
	buildReasonTimeout           = "Timeout"
	buildReasonExecutionFailed   = "ExecutionFailed"
	buildReasonInvalidDefinition = "InvalidDefinition"
	buildReasonCaptureConflict   = "CaptureConflict"
	buildReasonCaptureFailed     = "CaptureFailed"

	// eventDraftExpired is the Normal event reason when an unsubmitted Draft
	// reaches the Version lifetime and is deleted.
	eventDraftExpired    = "DraftExpired"
	eventDraftSuperseded = "DraftSuperseded"
)

func init() {
	flag.IntVar(&concurrentReconciles, "sandboxtemplate-workers", concurrentReconciles, "Max concurrent reconcile workers for the SandboxTemplate build controller.")
}

// concurrentReconciles bounds the builds that progress at once: one reconcile
// per Version key runs a build synchronously, so this is the build fan-out.
var concurrentReconciles = 10

// Downstream builds may replace this factory in init. An accelerator
// supplied in Options always takes precedence.
var newArtifactsAccelerator = defaultArtifactsAccelerator

func defaultArtifactsAccelerator(c client.Client) ArtifactsAccelerator {
	if !utilfeature.DefaultFeatureGate.Enabled(features.KruiseIntegrationGate) {
		return nil
	}
	return imagePullJobAccelerator{client: c}
}

type Options struct {
	Timeout              time.Duration
	RuntimeTLSBundle     *runtimeclient.TLSBundle
	ArtifactsAccelerator ArtifactsAccelerator
}

type Reconciler struct {
	client.Client
	Options Options
	// Recorder reports build-sandbox materialization failures on the
	// Version, where kubectl describe shows them; reconcile errors alone
	// only reach the controller log.
	Recorder record.EventRecorder
}

// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxtemplates,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxtemplates/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxtemplates/finalizers,verbs=update
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=agents.kruise.io,resources=checkpoints,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=agents.kruise.io,resources=sandboxsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch

func Add(m manager.Manager, options Options) error {
	if !discovery.DiscoverGVK(api.SandboxTemplateControllerKind) {
		return nil
	}
	if options.Timeout <= 0 {
		options.Timeout = DefaultBuildTimeout
	}
	if err := validateBuildSandboxImage(buildSandboxImage); err != nil {
		return err
	}
	r := &Reconciler{Client: m.GetClient(), Options: options, Recorder: m.GetEventRecorderFor("sandbox-template-version")}
	if r.Options.ArtifactsAccelerator == nil {
		r.Options.ArtifactsAccelerator = newArtifactsAccelerator(r.Client)
	}
	return ctrl.NewControllerManagedBy(m).Named("sandbox-template-version").
		For(&api.SandboxTemplate{}, builder.WithPredicates(managedVersionEvents())).
		Watches(&api.SandboxTemplate{}, handler.Funcs{CreateFunc: r.enqueueOlderDrafts}).
		Owns(&api.Sandbox{}, builder.WithPredicates(managedSandboxEvents())).
		Owns(&api.Checkpoint{}, builder.WithPredicates(managedCheckpointEvents())).
		WithOptions(controller.Options{MaxConcurrentReconciles: concurrentReconciles}).
		Complete(reconcile.Func(r.ReconcileVersion))
}

// managedVersionEvents keeps only the SandboxTemplate changes the build
// controller acts on out of the watch. Versions are identified by the
// template-name label, and an Update enqueues only when the spec
// (generation), deletion, or that label changed. The controller is the
// only status writer and every phase transition continues synchronously
// within the reconcile that made it, so its own status writes never wake
// it; metadata-only edits — tags, other labels, the recorded execution
// identity, finalizers — leave the queue alone, and crash recovery rides
// the informer's initial List instead.
func managedVersionEvents() predicate.Funcs {
	managed := func(obj client.Object) bool {
		return template.IsBuildVersion(obj.(*api.SandboxTemplate))
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return managed(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return managed(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return managed(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			old, current := e.ObjectOld.(*api.SandboxTemplate), e.ObjectNew.(*api.SandboxTemplate)
			if !template.IsBuildVersion(old) && !template.IsBuildVersion(current) {
				return false
			}
			return old.Generation != current.Generation ||
				old.DeletionTimestamp == nil && current.DeletionTimestamp != nil ||
				old.Labels[api.LabelTemplateName] != current.Labels[api.LabelTemplateName]
		},
	}
}

// managedSandboxEvents keeps only the Sandbox changes the build controller
// acts on out of the watch: the spec (generation), deletion, the
// annotations carrying the runtime endpoint and tokens, and the status
// fields the readiness gate derives from — phase, pod info, revisions, and
// the Ready and InplaceUpdate conditions. The Sandbox controller publishes
// completion with InplaceUpdate=True and reason Succeeded.
func managedSandboxEvents() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			old, current := e.ObjectOld.(*api.Sandbox), e.ObjectNew.(*api.Sandbox)
			if old.Generation != current.Generation ||
				old.DeletionTimestamp == nil && current.DeletionTimestamp != nil ||
				!equality.Semantic.DeepEqual(old.Annotations, current.Annotations) {
				return true
			}
			if old.Status.Phase != current.Status.Phase ||
				old.Status.UpdateRevision != current.Status.UpdateRevision ||
				old.Status.ObservedGeneration != current.Status.ObservedGeneration ||
				!equality.Semantic.DeepEqual(old.Status.PodInfo, current.Status.PodInfo) {
				return true
			}
			// A rejected update can change only the reason while Ready stays false.
			oldReady, oldFailure := buildSandboxReadiness(old)
			ready, failure := buildSandboxReadiness(current)
			return oldReady != ready || oldFailure != failure ||
				inplaceUpdateSucceeded(old) != inplaceUpdateSucceeded(current)
		},
	}
}

// managedCheckpointEvents keeps only the Checkpoint changes the build
// controller acts on out of the watch: the spec (generation), deletion,
// the initialization annotations, and the status fields capture derives
// its result from — phase, message, backend ID, and the observed
// generation. Location, pod-template delta, and completion-time writes
// are restore-path data consumed by other controllers and never wake
// this one.
func managedCheckpointEvents() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			old, current := e.ObjectOld.(*api.Checkpoint), e.ObjectNew.(*api.Checkpoint)
			return old.Generation != current.Generation ||
				old.DeletionTimestamp == nil && current.DeletionTimestamp != nil ||
				!equality.Semantic.DeepEqual(old.Annotations, current.Annotations) ||
				old.Status.ObservedGeneration != current.Status.ObservedGeneration ||
				old.Status.Phase != current.Status.Phase ||
				old.Status.Message != current.Status.Message ||
				old.Status.CheckpointId != current.Status.CheckpointId
		},
	}
}

func (r *Reconciler) ReconcileVersion(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	v := &api.SandboxTemplate{}
	if err := r.Get(ctx, req.NamespacedName, v); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !template.IsBuildVersion(v) {
		return ctrl.Result{}, nil
	}
	ctx = logf.IntoContext(ctx, logf.FromContext(ctx).WithValues("version", client.ObjectKeyFromObject(v), "templateName", v.Labels[api.LabelTemplateName]))
	// Owned build resources are released by ownerReference garbage collection
	// once the Version goes away; a mid-build deletion is noticed at the next
	// step boundary, where the execution re-read refuses a deleting Version.
	if v.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	// A terminal build can still need cleanup or an acceleration update.
	// Never send a failed Draft back through reservation or expiry.
	if buildTerminal(v) {
		return r.finishBuild(ctx, v)
	}
	if !template.IsSubmitted(v) {
		return r.reconcileDraft(ctx, v)
	}
	if (v.Spec.BuildOptions != nil && len(v.Spec.BuildOptions.Steps) > 0) || (v.Spec.Checkpoint != nil && v.Spec.Checkpoint.Enable) {
		return r.reconcileBuild(ctx, v)
	}
	if err := r.setPhase(ctx, v, api.SandboxTemplatePhaseReady); err != nil {
		return ctrl.Result{}, err
	}
	return r.finishBuild(ctx, v)
}

func (r *Reconciler) reconcileDraft(ctx context.Context, v *api.SandboxTemplate) (ctrl.Result, error) {
	// Check expiry first so a Draft still expires if its Sandbox cannot be created.
	remaining := time.Until(v.CreationTimestamp.Add(r.Options.Timeout))
	if remaining <= 0 {
		return ctrl.Result{}, r.deleteDraft(ctx, v, eventDraftExpired, "The draft was not submitted within the Version lifetime and is being deleted.")
	}
	if superseded, err := r.cleanupSupersededDraft(ctx, v); err != nil || superseded {
		return ctrl.Result{}, err
	}

	// The upload address targets the same-named Build Sandbox.
	sandboxPresent, err := r.ensureBuildSandbox(ctx, v)
	if err != nil {
		return ctrl.Result{}, err
	}
	phase := api.SandboxTemplatePhasePending
	if sandboxPresent {
		phase = api.SandboxTemplatePhaseInitializing
	}
	return requeueAfter(remaining, r.setPhase(ctx, v, phase))
}

// The returned Versions share data with the informer cache and must stay read-only.
func (r *Reconciler) listTemplateVersions(ctx context.Context, v *api.SandboxTemplate) ([]api.SandboxTemplate, error) {
	name := v.Labels[api.LabelTemplateName]
	group := &api.SandboxTemplateList{}
	if err := r.List(ctx, group, client.InNamespace(v.Namespace),
		client.MatchingFields{fieldindex.IndexNameForTemplateName: name}, client.UnsafeDisableDeepCopy); err != nil {
		return nil, fmt.Errorf("list builds of template %s: %w", name, err)
	}
	return group.Items, nil
}

// Queue each older Draft under its own key so a failed deletion retries
// independently of the new Build. The primary watch covers the initial list.
func (r *Reconciler) enqueueOlderDrafts(ctx context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	v := e.Object.(*api.SandboxTemplate)
	if e.IsInInitialList || !template.IsBuildVersion(v) {
		return
	}
	versions, err := r.listTemplateVersions(ctx, v)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Could not enqueue older drafts", "version", client.ObjectKeyFromObject(v))
		return
	}
	for i := range versions {
		draft := &versions[i]
		if draft.CreationTimestamp.Before(&v.CreationTimestamp) && draft.DeletionTimestamp == nil &&
			template.IsActiveDraftPhase(draft.Status.Phase) && !template.IsSubmitted(draft) {
			q.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(draft)})
		}
	}
}

// Recheck the group before creating a worker, including on restart.
// Equal timestamps cannot establish which reservation came first.
func (r *Reconciler) cleanupSupersededDraft(ctx context.Context, v *api.SandboxTemplate) (bool, error) {
	versions, err := r.listTemplateVersions(ctx, v)
	if err != nil || !v.CreationTimestamp.Time.Before(template.LatestReservationTime(versions)) {
		return false, err
	}
	return true, r.deleteDraft(ctx, v, eventDraftSuperseded, "A newer reservation for the same template superseded this draft.")
}

func (r *Reconciler) deleteDraft(ctx context.Context, v *api.SandboxTemplate, reason, message string) error {
	accepted, err := r.requestDeletion(ctx, v, metav1.DeletePropagationForeground)
	if accepted {
		r.Recorder.Event(v, corev1.EventTypeNormal, reason, message)
	}
	return err
}

func (r *Reconciler) setPhase(ctx context.Context, v *api.SandboxTemplate, phase api.SandboxTemplateBuildPhase) error {
	before := v.DeepCopy()
	v.Status.Phase = phase
	v.Status.ObservedGeneration = v.Generation
	if equality.Semantic.DeepEqual(before.Status, v.Status) {
		return nil
	}
	if err := r.Status().Patch(ctx, v, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("publish template phase %s: %w", phase, err)
	}
	logf.FromContext(ctx).Info("template phase changed", "phase", phase)
	return nil
}

// requeueAfter returns the waiting result for normal waiting and drops the
// requeue on error so controller-runtime retries with its own backoff
// instead of discarding a set requeue interval.
func requeueAfter(interval time.Duration, err error) (ctrl.Result, error) {
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}
