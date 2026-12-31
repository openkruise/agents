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

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validate/content"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/autopause"
	"github.com/openkruise/agents/pkg/cache"
	"github.com/openkruise/agents/pkg/externalhook"
	"github.com/openkruise/agents/pkg/features"
	claimengine "github.com/openkruise/agents/pkg/lifecycle/claim"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
	annotationutils "github.com/openkruise/agents/pkg/utils/annotations"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

const checkpointClaimCleanupExpectationTimeout = 5 * time.Minute

// Do not create more randomly named replicas until the ownership index observes the creation results.
var checkpointClaimCreateExpectations = expectations.NewScaleExpectations()

func (c *commonControl) ensureCheckpointClaim(ctx context.Context, args ClaimArgs) (RequeueStrategy, error) {
	claim := args.Claim
	claimKey := string(claim.UID)
	defer func() {
		if !claim.DeletionTimestamp.IsZero() {
			checkpointClaimCreateExpectations.DeleteExpectations(claimKey)
		}
	}()
	if !claim.DeletionTimestamp.IsZero() {
		return NoRequeue(), nil
	}
	desired := getDesiredReplicas(claim)
	if err := validateCheckpointClaimSpec(claim, desired); err != nil {
		TransitionToCompleted(args.NewStatus, "InvalidClaimSpec", err.Error())
		if c.recorder != nil {
			c.recorder.Event(claim, corev1.EventTypeWarning, "InvalidClaimSpec", err.Error())
		}
		return RequeueImmediately(), nil
	}
	list := &agentsv1alpha1.SandboxList{}
	if err := c.List(ctx, list, client.InNamespace(claim.Namespace), client.MatchingFields{
		cache.IndexUser: string(claim.UID),
	}); err != nil {
		return NoRequeue(), fmt.Errorf("list checkpoint claim replicas: %w", err)
	}
	failed, err := c.observeCheckpointClaimReplicas(ctx, args, list.Items, desired)
	if err != nil {
		return c.completeCheckpointWebhookFailure(args, err)
	}
	if args.NewStatus.ClaimedReplicas == desired {
		transitionToCompletedWithSuccess(args.NewStatus, claim)
		return RequeueImmediately(), nil
	}
	if isClaimTimeout(claim, args.NewStatus) {
		transitionToCompletedWithTimeout(args.NewStatus, time.Since(args.NewStatus.ClaimStartTime.Time), claim)
		return RequeueImmediately(), nil
	}
	if failed != "" {
		TransitionToCompleted(args.NewStatus, "CheckpointRestoreFailed", failed)
		if c.recorder != nil {
			c.recorder.Event(claim, corev1.EventTypeWarning, "CheckpointRestoreFailed", failed)
		}
		return RequeueImmediately(), nil
	}
	if satisfied, elapsed, _ := checkpointClaimCreateExpectations.SatisfiedExpectations(claimKey); !satisfied {
		if elapsed >= expectations.ExpectationTimeout {
			message := "created restore replicas were not observed in the cache"
			TransitionToCompleted(args.NewStatus, "CheckpointRestoreFailed", message)
			if c.recorder != nil {
				c.recorder.Event(claim, corev1.EventTypeWarning, "CheckpointRestoreFailed", message)
			}
			return RequeueImmediately(), nil
		}
		return RequeueAfter(ClaimRetryInterval), nil
	}

	batchSize := min(int(desired)-len(list.Items), MaxClaimBatchSize)
	if batchSize <= 0 {
		args.NewStatus.Message = fmt.Sprintf("Restoring checkpoint: %d/%d delivered; waiting for readiness, initialization and mounts", args.NewStatus.ClaimedReplicas, desired)
		return RequeueAfter(ClaimRetryInterval), nil
	}
	return c.createCheckpointClaimReplicas(ctx, args, desired, batchSize)
}

func validateCheckpointClaimSpec(claim *agentsv1alpha1.SandboxClaim, desired int32) error {
	if claim.UID == "" || claim.Spec.TemplateName != "" || claim.Spec.InplaceUpdate != nil || len(claim.Spec.Command) > 0 {
		return errors.New("checkpoint claims require a UID, exactly one source, and cannot use inplaceUpdate or command")
	}
	if err := validateClaimReservedKeys(claim); err != nil {
		return err
	}
	if errs := content.IsLabelValue(claim.Name); len(errs) > 0 {
		return fmt.Errorf("claim name cannot be used as a delivery label: %v", errs)
	}
	if desired < 1 || MaxClaimBatchSize < 1 {
		return errors.New("replicas and claim batch size must be positive")
	}
	return nil
}

func (c *commonControl) observeCheckpointClaimReplicas(ctx context.Context, args ClaimArgs, boxes []agentsv1alpha1.Sandbox, desired int32) (string, error) {
	claim := args.Claim
	claimKey := string(claim.UID)
	// Count only delivered replicas; instances created but not yet ready still occupy replica slots.
	args.NewStatus.ClaimedReplicas = 0
	var failed string
	for i := range boxes {
		box := &boxes[i]
		ResourceVersionExpectations.Observe(box)
		checkpointClaimCreateExpectations.ObserveScale(claimKey, expectations.Create, box.Name)
		deferred := box.Spec.StartupMode == agentsv1alpha1.StartupModeDeferred
		ready := sandboxobservation.Ready(box)
		if box.DeletionTimestamp.IsZero() && !box.Spec.Paused && box.Status.Phase == agentsv1alpha1.SandboxRunning && (ready || deferred && box.Status.PodInfo.PodUID != "") {
			if box.Annotations[agentsv1alpha1.AnnotationClaimTime] == "" {
				if isClaimTimeout(claim, args.NewStatus) {
					continue
				}
				deadline := time.Now().Add(claimengine.DefaultClaimTimeout)
				if claim.Spec.ClaimTimeout != nil && args.NewStatus.ClaimStartTime != nil {
					deadline = args.NewStatus.ClaimStartTime.Add(claim.Spec.ClaimTimeout.Duration)
				}
				if claim.Spec.WaitReadyTimeout != nil && !box.CreationTimestamp.IsZero() {
					readyDeadline := box.CreationTimestamp.Add(claim.Spec.WaitReadyTimeout.Duration)
					if !time.Now().Before(readyDeadline) {
						failed = fmt.Sprintf("restore replica %s did not complete readiness, initialization and mounts within %v", box.Name, claim.Spec.WaitReadyTimeout.Duration)
						continue
					}
					if readyDeadline.Before(deadline) {
						deadline = readyDeadline
					}
				}
				initCtx, cancel := context.WithDeadline(ctx, deadline)
				err := c.initCheckpointClaimSandbox(initCtx, box)
				cancel()
				if err != nil {
					return "", fmt.Errorf("initialize checkpoint claim replica %s: %w", box.Name, err)
				}
			}
			if deferred && !ready {
				// The attempt can release the Ready gate, but only a subsequent
				// observation can count the restored replica as delivered.
				continue
			}
			if args.NewStatus.ClaimedReplicas < desired {
				args.NewStatus.ClaimedReplicas++
			}
			continue
		}
		if !box.DeletionTimestamp.IsZero() || box.Status.Phase == agentsv1alpha1.SandboxFailed || box.Status.Phase == agentsv1alpha1.SandboxSucceeded {
			failed = fmt.Sprintf("restore replica %s is deleting or terminal: %s", box.Name, box.Status.Message)
		} else if claim.Spec.WaitReadyTimeout != nil && !box.CreationTimestamp.IsZero() && time.Since(box.CreationTimestamp.Time) >= claim.Spec.WaitReadyTimeout.Duration {
			failed = fmt.Sprintf("restore replica %s did not complete readiness, initialization and mounts within %v", box.Name, claim.Spec.WaitReadyTimeout.Duration)
		}
	}
	return failed, nil
}

func (c *commonControl) createCheckpointClaimReplicas(ctx context.Context, args ClaimArgs, desired int32, batchSize int) (RequeueStrategy, error) {
	claim := args.Claim
	claimKey := string(claim.UID)
	cp := &agentsv1alpha1.Checkpoint{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: claim.Namespace, Name: claim.Spec.CheckpointName}, cp); err != nil {
		if apierrors.IsNotFound(err) {
			message := fmt.Sprintf("checkpoint %s not found", claim.Spec.CheckpointName)
			TransitionToCompleted(args.NewStatus, "CheckpointNotFound", message)
			if c.recorder != nil {
				c.recorder.Event(claim, corev1.EventTypeWarning, "CheckpointNotFound", message)
			}
			return RequeueImmediately(), nil
		}
		return NoRequeue(), fmt.Errorf("get clone checkpoint: %w", err)
	}
	spec, err := sandboxtemplate.BuildSandboxSpecFromCheckpoint(ctx, c.Client, cp)
	if err != nil {
		if apierrors.IsNotFound(err) || errors.Is(err, sandboxtemplate.ErrCheckpointNotRestorable) {
			TransitionToCompleted(args.NewStatus, "CheckpointNotRestorable", err.Error())
			if c.recorder != nil {
				c.recorder.Event(claim, corev1.EventTypeWarning, "CheckpointNotRestorable", err.Error())
			}
			return RequeueImmediately(), nil
		}
		return NoRequeue(), err
	}
	if err := validateCheckpointWebhookMetadata(claim, spec); err != nil {
		return c.completeCheckpointWebhookFailure(args, err)
	}

	for created := 0; created < batchSize; created++ {
		if err := ctx.Err(); err != nil {
			return NoRequeue(), err
		}
		box, err := c.buildCheckpointClaimSandbox(ctx, claim, cp, spec)
		if err != nil {
			if errors.Is(err, ErrInvalidClaimSpec) {
				TransitionToCompleted(args.NewStatus, "InvalidClaimSpec", err.Error())
				if c.recorder != nil {
					c.recorder.Event(claim, corev1.EventTypeWarning, "InvalidClaimSpec", err.Error())
				}
				return RequeueImmediately(), nil
			}
			return NoRequeue(), err
		}
		if _, err := claimengine.CreateSandbox(ctx, box, c.Client); err != nil {
			// A failed Create may have an uncertain outcome; do not retry with a different random name.
			message := claimengine.ClassifyCreateError(err, "create restore replica").Error()
			TransitionToCompleted(args.NewStatus, "CheckpointRestoreFailed", message)
			if c.recorder != nil {
				c.recorder.Event(claim, corev1.EventTypeWarning, "CheckpointRestoreFailed", message)
			}
			return RequeueImmediately(), nil
		}
		checkpointClaimCreateExpectations.ExpectScale(claimKey, expectations.Create, box.Name)
		ResourceVersionExpectations.Expect(box)
	}
	args.NewStatus.Message = fmt.Sprintf("Restoring checkpoint: %d/%d delivered; waiting for readiness, initialization and mounts", args.NewStatus.ClaimedReplicas, desired)
	return RequeueAfter(ClaimRetryInterval), nil
}

// cleanupCheckpointClaimSandboxes removes undelivered replicas before Claim TTL cleanup without affecting delivered replicas.
func (c *commonControl) cleanupCheckpointClaimSandboxes(ctx context.Context, claim *agentsv1alpha1.SandboxClaim) (RequeueStrategy, error) {
	claimKey := string(claim.UID)
	list := &agentsv1alpha1.SandboxList{}
	if err := c.List(ctx, list, client.InNamespace(claim.Namespace), client.MatchingFields{
		cache.IndexUser: claimKey,
	}, client.MatchingLabels{
		agentsv1alpha1.LabelSandboxClaimName:   claim.Name,
		agentsv1alpha1.LabelSandboxClaimMethod: agentsv1alpha1.ClaimMethodCheckpoint,
	}); err != nil {
		return NoRequeue(), fmt.Errorf("list completed checkpoint claim replicas: %w", err)
	}
	log := logf.FromContext(ctx)
	for i := range list.Items {
		if err := ctx.Err(); err != nil {
			return NoRequeue(), err
		}
		box := &list.Items[i]
		checkpointClaimCreateExpectations.ObserveScale(claimKey, expectations.Create, box.Name)
		if box.Annotations[agentsv1alpha1.AnnotationOwner] != claimKey || !box.DeletionTimestamp.IsZero() || box.Annotations[agentsv1alpha1.AnnotationClaimTime] != "" {
			continue
		}
		if box.Spec.StartupMode == agentsv1alpha1.StartupModeDeferred {
			req, err := runtimeclient.GetInitRuntimeRequest(box)
			if err != nil {
				return NoRequeue(), err
			}
			if req != nil && (req.StartupDelivered || req.StartupAttempt == nil || req.StartupAttempt.PodUID != "") {
				continue
			}
		}
		if claim.Spec.ReserveFailedSandbox {
			if box.Labels[agentsv1alpha1.LabelSandboxReservedFailed] == agentsv1alpha1.True {
				continue
			}
			before := box.DeepCopy()
			box.Labels[agentsv1alpha1.LabelSandboxReservedFailed] = agentsv1alpha1.True
			if err := c.Patch(ctx, box, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return NoRequeue(), fmt.Errorf("reserve undelivered checkpoint claim replica %s: %w", box.Name, err)
			}
			ResourceVersionExpectations.Expect(box)
			log.Info("Reserved undelivered checkpoint claim replica", "sandbox", client.ObjectKeyFromObject(box))
			continue
		}
		// The resourceVersion precondition prevents stale cache data from deleting a replica whose delivery marker was just written.
		if err := c.Delete(ctx, box, client.Preconditions{UID: ptr.To(box.UID), ResourceVersion: ptr.To(box.ResourceVersion)}); err != nil && !apierrors.IsNotFound(err) {
			return NoRequeue(), fmt.Errorf("delete undelivered checkpoint claim replica %s: %w", box.Name, err)
		}
		ResourceVersionExpectations.Delete(box)
		log.Info("Deleted undelivered checkpoint claim replica", "sandbox", client.ObjectKeyFromObject(box))
	}
	// Retain the Claim while created replicas remain unobserved so cache lag cannot let TTL deletion bypass replica cleanup.
	if satisfied, elapsed, pending := checkpointClaimCreateExpectations.SatisfiedExpectations(claimKey); !satisfied {
		if elapsed >= checkpointClaimCleanupExpectationTimeout {
			checkpointClaimCreateExpectations.DeleteExpectations(claimKey)
			log.Info("Checkpoint claim cleanup expectations timed out, clearing pending creations", "claim", client.ObjectKeyFromObject(claim), "elapsed", elapsed, "pending", pending)
			// Reconcile once more to clean up any replicas that become visible before checking the Claim TTL.
		}
		return RequeueAfter(ClaimRetryInterval), nil
	}
	checkpointClaimCreateExpectations.DeleteExpectations(claimKey)
	return NoRequeue(), nil
}

func (c *commonControl) initCheckpointClaimSandbox(ctx context.Context, box *agentsv1alpha1.Sandbox) error {
	if box.Spec.StartupMode == agentsv1alpha1.StartupModeDeferred {
		// Do not wait for Sandbox Ready, which is gated by this delivery.
		key := client.ObjectKeyFromObject(box)
		if err := claimengine.ResumeDeferredClaim(ctx, box, claimengine.Options{RuntimeTLSBundle: c.runtimeTLSBundle}, c.cache,
			func(ctx context.Context, current *agentsv1alpha1.Sandbox) (*runtimeconfig.CSIMountOptions, error) {
				return runtimeclient.ResolveCSIMountFromAnnotation(ctx, current, c.Client, c.cache, c.storageRegistry)
			}); err != nil {
			return err
		}
		// Resume may have changed the annotation and its resourceVersion.
		current := &agentsv1alpha1.Sandbox{}
		if err := c.Get(ctx, key, current); err != nil {
			return err
		}
		if current.UID != box.UID {
			return fmt.Errorf("checkpoint claim Sandbox changed during Deferred startup")
		}
		request, err := runtimeclient.GetInitRuntimeRequest(current)
		if err != nil {
			return err
		}
		if request == nil || !request.StartupDelivered || request.StartupHealthPending {
			return fmt.Errorf("checkpoint claim Deferred startup is not yet observed as delivered")
		}
		return c.recordCheckpointClaimTime(ctx, current)
	}
	initRuntime, err := runtimeclient.GetInitRuntimeRequest(box)
	if err != nil {
		return err
	}
	if initRuntime != nil {
		initRuntime.SkipRefresh = true
	}
	mounts, err := runtimeclient.ResolveCSIMountFromAnnotation(ctx, box, c.Client, c.cache, c.storageRegistry)
	if err != nil {
		return err
	}
	sbx := claimengine.NewSandbox(box.DeepCopy(), c.cache)
	opts := claimengine.Options{InitRuntime: initRuntime, CSIMount: mounts, RuntimeTLSBundle: c.runtimeTLSBundle}
	if err := claimengine.RunClaimPostProcesses(ctx, sbx, claimengine.LockTypeUpdate, opts, c.cache, &claimengine.Metrics{}); err != nil {
		return err
	}
	return c.recordCheckpointClaimTime(ctx, sbx.Sandbox)
}

func (c *commonControl) recordCheckpointClaimTime(ctx context.Context, box *agentsv1alpha1.Sandbox) error {
	before := box.DeepCopy()
	box = box.DeepCopy()
	box.Annotations[agentsv1alpha1.AnnotationClaimTime] = time.Now().Format(time.RFC3339)
	if err := c.Patch(ctx, box, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	ResourceVersionExpectations.Expect(box)
	return nil
}

func (c *commonControl) buildCheckpointClaimSandbox(ctx context.Context, claim *agentsv1alpha1.SandboxClaim, cp *agentsv1alpha1.Checkpoint, restoredSpec *agentsv1alpha1.SandboxSpec) (*agentsv1alpha1.Sandbox, error) {
	spec := restoredSpec.DeepCopy()
	templateName := cp.Status.SandboxTemplateName
	if errs := content.IsLabelValue(templateName); len(errs) > 0 {
		return nil, fmt.Errorf("%w: recovery template name cannot be used as a delivery label: %v", ErrInvalidClaimSpec, errs)
	}
	request := claim.Spec.DeepCopy()
	webhookAnnotations, webhookLabels := checkpointWebhookMetadata(claim, spec)
	mounts := request.DynamicVolumesMount
	if len(request.Runtimes) > 0 && !reflect.DeepEqual(request.Runtimes, spec.Runtimes) {
		return nil, fmt.Errorf("%w: runtime overrides incompatible with the fixed injection delta are not supported", ErrInvalidClaimSpec)
	}
	if len(request.Probes) > 0 || request.AutoPausePolicy != nil {
		if !utilfeature.DefaultFeatureGate.Enabled(features.AutoPauseControllerGate) || !utilfeature.DefaultFeatureGate.Enabled(features.KruiseIntegrationGate) {
			return nil, fmt.Errorf("%w: probe and auto-pause overrides are disabled", ErrInvalidClaimSpec)
		}
		if errs := autopause.ValidateProbes(request.Probes, field.NewPath("spec", "probes")); len(errs) > 0 {
			return nil, fmt.Errorf("%w: %v", ErrInvalidClaimSpec, errs.ToAggregate())
		}
		spec.Probes = autopause.MergeProbes(spec.Probes, request.Probes)
		if len(spec.Probes) > autopause.MaxSandboxProbes {
			return nil, fmt.Errorf("%w: merged probes exceed the Sandbox limit", ErrInvalidClaimSpec)
		}
		if request.AutoPausePolicy != nil {
			spec.AutoPausePolicy = request.AutoPausePolicy
		}
		if errs := autopause.ValidateAutoPausePolicy(spec.AutoPausePolicy, spec.Probes, field.NewPath("spec", "autoPausePolicy")); len(errs) > 0 {
			return nil, fmt.Errorf("%w: %v", ErrInvalidClaimSpec, errs.ToAggregate())
		}
	}
	spec.PauseTime, spec.ShutdownTime = request.PauseTime, request.ShutdownTime
	spec.OndemandVolumesMount = nil
	if spec.Template.Labels == nil {
		spec.Template.Labels = map[string]string{}
	}
	maps.Copy(spec.Template.Labels, request.Labels)
	spec.Template.Labels[agentsv1alpha1.AnnotationOwner] = string(claim.UID)
	if spec.Template.Annotations == nil {
		spec.Template.Annotations = map[string]string{}
	}
	maps.Copy(spec.Template.Annotations, annotationutils.FilterBlackListed(request.Annotations))

	annotations := map[string]string{agentsv1alpha1.SandboxAnnotationPriority: "100"}
	maps.Copy(annotations, webhookAnnotations)
	annotations[agentsv1alpha1.AnnotationCheckpointName] = cp.Name
	delete(annotations, agentsv1alpha1.AnnotationClaimTime)
	annotations[agentsv1alpha1.AnnotationSandboxTemplate] = templateName
	token := runtimeconfig.NewDefaultAccessToken()
	annotations[agentsv1alpha1.AnnotationRuntimeAccessToken] = token
	hasRuntime := checkpointHasAgentRuntime(spec)
	if hasRuntime && request.SkipInitRuntime {
		return nil, fmt.Errorf("%w: checkpoint clones with a runtime cannot skip new identity initialization", ErrInvalidClaimSpec)
	}
	if spec.StartupMode == agentsv1alpha1.StartupModeDeferred {
		if err := runtimeclient.ValidateStartupData(runtimeconfig.StartupData{EnvVars: request.EnvVars, Command: request.Command}); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidClaimSpec, err)
		}
	}
	if hasRuntime {
		init := runtimeconfig.InitRuntimeOptions{EnvVars: request.EnvVars, AccessToken: token}
		if spec.StartupMode == agentsv1alpha1.StartupModeDeferred {
			init.StartupAttempt = &runtimeconfig.StartupAttempt{}
		}
		raw, err := json.Marshal(init) // #nosec G117 -- the init annotation is the designated persistence for the runtime access token
		if err != nil {
			return nil, fmt.Errorf("encode clone init request: %w", err)
		}
		annotations[agentsv1alpha1.AnnotationInitRuntimeRequest] = string(raw)
	} else if len(mounts) > 0 || len(request.EnvVars) > 0 {
		return nil, fmt.Errorf("%w: dynamic mounts and envVars require runtime initialization", ErrInvalidClaimSpec)
	}
	if len(mounts) > 0 {
		options, authKey, authValue, err := c.buildCSIMountOptions(ctx, mounts, request.Annotations)
		if err != nil {
			return nil, fmt.Errorf("resolve clone mounts: %w", err)
		}
		if err := claimengine.EnforceCSIMountLimit(options); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidClaimSpec, err)
		}
		annotations[agentsv1alpha1.AnnotationCSIVolumeConfig] = options.MountOptionListRaw
		if authKey != "" && authValue != "" {
			annotations[authKey] = authValue
		}
	}
	if metadataKeys := claimengine.BuildUserMetadataKeys(request.Labels, request.Annotations); metadataKeys != nil {
		raw, err := json.Marshal(metadataKeys)
		if err != nil {
			return nil, fmt.Errorf("marshal claim metadata keys: %w", err)
		}
		annotations[agentsv1alpha1.AnnotationUpdatedMetadataInClaim] = string(raw)
	}
	labels := webhookLabels
	labels[agentsv1alpha1.LabelSandboxClaimName] = claim.Name
	labels[agentsv1alpha1.LabelSandboxIsClaimed] = agentsv1alpha1.True
	labels[agentsv1alpha1.LabelSandboxClaimMethod] = agentsv1alpha1.ClaimMethodCheckpoint
	labels[agentsv1alpha1.LabelSandboxSource] = agentsv1alpha1.SandboxSourceK8s
	labels[agentsv1alpha1.LabelSandboxTemplate] = templateName
	box := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: claim.Namespace, GenerateName: claim.Name + "-", Labels: labels, Annotations: annotations},
		Spec:       *spec,
	}
	utils.LockSandbox(box, utils.NewLockString(), string(claim.UID))
	return box, nil
}

// checkpointWebhookMetadata returns the effective top-level gate metadata a
// restore Sandbox will carry: claim metadata plus the recovery template's
// external webhook trigger only when the claim does not override it. Other
// template metadata stays in spec.Template and is never read by the gate.
// spec must come from BuildSandboxSpecFromCheckpoint, which guarantees a
// non-nil Template.
func checkpointWebhookMetadata(claim *agentsv1alpha1.SandboxClaim, spec *agentsv1alpha1.SandboxSpec) (map[string]string, map[string]string) {
	annotations := maps.Clone(claim.Spec.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	labels := maps.Clone(claim.Spec.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	if trigger, ok := spec.Template.Annotations[agentsv1alpha1.AnnotationExternalSandboxWebhook]; ok {
		if _, overridden := annotations[agentsv1alpha1.AnnotationExternalSandboxWebhook]; !overridden {
			annotations[agentsv1alpha1.AnnotationExternalSandboxWebhook] = trigger
		}
	}
	if trigger, ok := spec.Template.Labels[agentsv1alpha1.AnnotationExternalSandboxWebhook]; ok {
		if _, overridden := labels[agentsv1alpha1.AnnotationExternalSandboxWebhook]; !overridden {
			labels[agentsv1alpha1.AnnotationExternalSandboxWebhook] = trigger
		}
	}
	return annotations, labels
}

// validateCheckpointWebhookMetadata mirrors the claim pre-lock gate checks
// for checkpoint restores before any restore Sandbox is created, using the
// same effective metadata helper as buildCheckpointClaimSandbox.
func validateCheckpointWebhookMetadata(claim *agentsv1alpha1.SandboxClaim, spec *agentsv1alpha1.SandboxSpec) error {
	annotations, labels := checkpointWebhookMetadata(claim, spec)
	if !externalhook.Enabled(annotations, labels) {
		return nil
	}
	if !externalhook.HasApprover() {
		return fmt.Errorf("%w: checkpoint claim %s/%s arms the external webhook", externalhook.ErrMisconfigured, claim.Namespace, claim.Name)
	}
	if err := externalhook.ValidateMetadata(annotations, labels); err != nil {
		return fmt.Errorf("%w: checkpoint claim %s/%s has invalid external webhook metadata: %v",
			externalhook.ErrInvalidMetadata, claim.Namespace, claim.Name, err)
	}
	return nil
}

// completeCheckpointWebhookFailure converts external-webhook terminal errors
// into completed Claim status/events instead of retrying until ClaimTimeout.
func (c *commonControl) completeCheckpointWebhookFailure(args ClaimArgs, err error) (RequeueStrategy, error) {
	reason := externalWebhookTerminalReason(err)
	if reason == "" {
		return NoRequeue(), err
	}
	message := err.Error()
	TransitionToCompleted(args.NewStatus, reason, message)
	if c.recorder != nil {
		c.recorder.Event(args.Claim, corev1.EventTypeWarning, reason, message)
	}
	return RequeueImmediately(), nil
}

func checkpointHasAgentRuntime(spec *agentsv1alpha1.SandboxSpec) bool {
	for _, rt := range spec.Runtimes {
		if rt.Name == agentsv1alpha1.RuntimeConfigForInjectAgentRuntime {
			return true
		}
	}
	return false
}
