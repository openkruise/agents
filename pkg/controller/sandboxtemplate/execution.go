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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	api "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/revision"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	template "github.com/openkruise/agents/pkg/sandboxtemplate"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/inplaceupdate"
	runtimeclient "github.com/openkruise/agents/pkg/utils/runtime"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
	"github.com/openkruise/agents/proto/envd/process"
)

const (
	buildReadyCondition = api.SandboxTemplateConditionBuildReady
	buildContainerName  = template.BuildContainerName
	buildRootUser       = "root"
)

var (
	errExecutionInterrupted = errors.New("build execution identity changed or is being deleted")
	errBuildSandboxFailed   = errors.New("build sandbox startup failed")
)

const executionIdentityAnnotation = template.ExecutionIdentityAnnotation

// eventBuildImageUpgrading is the Normal event reason for binding the
// submitted image onto the build Sandbox, which starts the in-place image
// transition the gate then waits for.
const eventBuildImageUpgrading = "BuildImageUpgrading"

type executionIdentity struct {
	SandboxUID  types.UID `json:"sandboxUID,omitempty"`
	PodUID      types.UID `json:"podUID,omitempty"`
	ContainerID string    `json:"containerID,omitempty"`
}

func parseExecutionIdentity(value string) (executionIdentity, error) {
	identity := &executionIdentity{}
	if value != "" {
		if err := json.Unmarshal([]byte(value), &identity); err != nil {
			return executionIdentity{}, fmt.Errorf("decode template execution identity: %w", err)
		}
		if identity == nil {
			return executionIdentity{}, fmt.Errorf("template execution identity must be an object")
		}
	}
	return *identity, nil
}

type executionSession struct {
	versionName string
	namespace   string
	sandboxUID  types.UID
	podUID      types.UID
	containerID string
}

func (r *Reconciler) reconcileBuild(ctx context.Context, version *api.SandboxTemplate) (ctrl.Result, error) {
	condition := meta.FindStatusCondition(version.Status.Conditions, buildReadyCondition)
	if condition != nil && condition.Reason == buildReasonProvisioned {
		return r.runCapture(ctx, version)
	}
	if condition != nil && !time.Now().Before(r.buildDeadline(condition)) {
		return ctrl.Result{}, r.failBuild(ctx, version, buildReasonTimeout, "The total build execution budget expired.")
	}
	if template.BusinessContainer(version.Spec.Template) == nil {
		return ctrl.Result{}, r.failBuild(ctx, version, buildReasonInvalidDefinition, "The business runtime container is missing.")
	}
	// The pre-execution waits — sandbox binding, image binding, and image
	// convergence — are reentrant: every reconcile re-derives them from the
	// durable identity annotation and the live Sandbox and Pod, releasing
	// the worker while they are unmet and resuming on owned Sandbox events.
	// The Version lifetime bounds them.
	session, box, err := r.executionReady(ctx, version)
	if err != nil {
		if errors.Is(err, errBuildSandboxFailed) {
			return ctrl.Result{}, r.failBuild(ctx, version, buildReasonExecutionFailed, err.Error())
		}
		// Confirmed failures write the terminal result; transient errors —
		// a failed self-heal create, a failed read — retry with backoff,
		// bounded by the same Version lifetime as the waiting gate.
		if !errors.Is(err, errExecutionInterrupted) {
			remaining := time.Until(version.CreationTimestamp.Add(r.Options.Timeout))
			if remaining > 0 {
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, r.failBuild(ctx, version, buildReasonTimeout, "The build sandbox was not provisioned and converged within the Version lifetime.")
		}
		reason, message := buildFailure(err)
		return ctrl.Result{}, r.failBuild(ctx, version, reason, message)
	}
	if session == nil {
		remaining := time.Until(version.CreationTimestamp.Add(r.Options.Timeout))
		if remaining <= 0 {
			return ctrl.Result{}, r.failBuild(ctx, version, buildReasonTimeout, "The build sandbox was not provisioned and converged within the Version lifetime.")
		}
		// Owned Sandbox events drive the wait; this single scheduled wake is
		// the only timer, firing the gate timeout if no event ever arrives.
		return requeueAfter(remaining, nil)
	}
	// The reconcile worker runs the build synchronously; the queue serializes
	// reconciles per Version key, and the first Running write refuses a
	// replayed start, so a restart fails the build as Interrupted.
	return r.runBuild(ctx, version, session, box)
}

func (r *Reconciler) buildDeadline(started *metav1.Condition) time.Time {
	budget := r.Options.Timeout
	if budget <= 0 {
		budget = DefaultBuildTimeout
	}
	return started.LastTransitionTime.Add(budget)
}

// failBuild writes the terminal Failed result for a build. The
// first-Running-write guard inside publishBuildCondition refuses to overwrite a
// terminal result or a build started under a previous execution.
func (r *Reconciler) failBuild(ctx context.Context, version *api.SandboxTemplate, reason, message string) error {
	err := r.publishBuildCondition(ctx, version, api.SandboxTemplatePhaseFailed, metav1.ConditionFalse, reason, message)
	return errors.Join(fmt.Errorf("build failed (%s): %s", reason, message), err)
}

// buildFailure classifies an execution error into the condition reason and
// message that every Failed write shares.
func buildFailure(err error) (reason, message string) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return buildReasonTimeout, "The total build execution budget expired."
	case errors.Is(err, context.Canceled), errors.Is(err, errExecutionInterrupted):
		return buildReasonInterrupted, "Build execution was interrupted; steps will not be replayed."
	}
	var stepError *buildStepError
	if errors.As(err, &stepError) {
		message := fmt.Sprintf("Build step %d failed.", stepError.index+1)
		if stepError.exitCode != 0 {
			message = fmt.Sprintf("Build step %d failed with exit code %d.", stepError.index+1, stepError.exitCode)
		}
		return buildReasonExecutionFailed, message
	}
	return buildReasonExecutionFailed, "A build operation failed."
}

// captureFailureMessage surfaces the backend's capture failure on the
// condition, bounded so a runaway backend message cannot bloat the message
// the SDK exposes.
func captureFailureMessage(backend string) string {
	const bound = 256
	if backend == "" {
		return "The backend could not capture build artifacts."
	}
	if runes := []rune(backend); len(runes) > bound {
		backend = string(runes[:bound])
	}
	return fmt.Sprintf("The backend could not capture build artifacts: %s.", backend)
}

// buildRevision hashes the Sandbox's embedded template into the revision
// the readiness gate, the execution, and the capture all compare against.
func buildRevision(box *api.Sandbox) (string, error) {
	revisionData, err := json.Marshal(*box.Spec.Template)
	if err != nil {
		return "", fmt.Errorf("compute build runtime revision: %w", err)
	}
	return revision.HashData(revisionData), nil
}

// executionReady is the reentrant readiness gate: it reports whether the
// build sandbox has converged on the submitted business image — bound,
// patched, with the in-place update complete and the execution container
// identity recorded. A waiting gate returns a nil session and no error:
// the reconcile releases the worker and resumes on owned Sandbox events.
// A ready gate returns the loaded session and the converged Sandbox that
// runBuild executes against; the per-step refresh re-reads remain the
// mid-execution fence.
func (r *Reconciler) executionReady(ctx context.Context, version *api.SandboxTemplate) (*executionSession, *api.Sandbox, error) {
	identity, err := parseExecutionIdentity(version.Annotations[executionIdentityAnnotation])
	if err != nil {
		return nil, nil, err
	}
	session := &executionSession{
		versionName: version.Name,
		namespace:   version.Namespace,
		sandboxUID:  identity.SandboxUID,
		podUID:      identity.PodUID,
		containerID: identity.ContainerID,
	}
	box := &api.Sandbox{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(version), box); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, nil, err
		}
		// A recorded Pod means the sandbox held build state; it is never
		// recreated. Without a record the gate self-heal materializes it.
		if identity.PodUID != "" {
			return nil, nil, errExecutionInterrupted
		}
		_, err = r.ensureBuildSandbox(ctx, version)
		if err == nil {
			logf.FromContext(ctx).Info("waiting for build sandbox", "stage", "binding")
		}
		return nil, nil, err
	}
	if box.Status.Phase == api.SandboxFailed || box.Status.Phase == api.SandboxSucceeded || box.Spec.Paused {
		return nil, nil, errExecutionInterrupted
	}
	if session.podUID != "" && box.Status.PodInfo.PodUID != "" && box.Status.PodInfo.PodUID != session.podUID {
		return nil, nil, errExecutionInterrupted
	}
	session.sandboxUID = box.UID
	container, definition := template.BusinessContainer(box.Spec.Template), template.BusinessContainer(version.Spec.Template)
	if container == nil || definition == nil {
		return nil, nil, errExecutionInterrupted
	}
	if container.Image != definition.Image {
		// Bind the submitted image and runtime token; the write wakes the
		// next reconcile through the owned Sandbox watch. The event makes
		// the transition window visible on the Version while the gate waits.
		r.Recorder.Eventf(version, corev1.EventTypeNormal, eventBuildImageUpgrading, "Applying the submitted image %s to the build sandbox", definition.Image)
		_, _, err = r.bindBuildRuntime(ctx, session, version, runtimeconfig.NewDefaultAccessToken())
		return nil, nil, err
	}
	revision, err := buildRevision(box)
	if err != nil {
		return nil, nil, err
	}
	current, ready, err := r.probeExecutionSandbox(ctx, session, definition.Image, revision)
	if err == nil && !ready {
		// The revision and generation gap names the in-place update the
		// sandbox controller has not propagated yet.
		logf.FromContext(ctx).Info("waiting for build sandbox readiness", "stage", "submittedImage",
			"revision", revision, "updateRevision", box.Status.UpdateRevision,
			"generation", box.Generation, "observedGeneration", box.Status.ObservedGeneration)
	}
	if err != nil || !ready {
		return nil, nil, err
	}
	if session.containerID != identity.ContainerID {
		if err := r.recordExecutionIdentity(ctx, session); err != nil {
			return nil, nil, err
		}
	}
	return session, current, nil
}

func (r *Reconciler) runBuild(ctx context.Context, version *api.SandboxTemplate, session *executionSession, box *api.Sandbox) (ctrl.Result, error) {
	if err := r.publishBuildCondition(ctx, version, api.SandboxTemplatePhaseBuilding, metav1.ConditionFalse, buildReasonRunning, "Build execution started."); err != nil {
		if errors.Is(err, errExecutionInterrupted) {
			// publishBuildCondition copied the live state into *version when the
			// guard fired. A build that already started (or completed) under
			// a previous execution keeps its result; only an actively
			// Running build gets marked Interrupted.
			if condition := meta.FindStatusCondition(version.Status.Conditions, buildReadyCondition); condition == nil || condition.Reason != buildReasonRunning {
				// The live Version may already be terminal while this
				// reconcile started from a stale view; its status writes do
				// not wake the controller, so release the build resources now.
				if buildTerminal(version) {
					return r.cleanupBuild(ctx, version)
				}
				return ctrl.Result{}, nil
			}
			finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			return ctrl.Result{}, errors.Join(err, r.failBuild(finishCtx, version, buildReasonInterrupted, "The build execution holder changed; steps will not be replayed."))
		}
		return ctrl.Result{}, err
	}
	started := meta.FindStatusCondition(version.Status.Conditions, buildReadyCondition)
	executionCtx, cancel := context.WithDeadline(ctx, r.buildDeadline(started))
	defer cancel()
	err := r.executeSteps(executionCtx, session, version, box)
	if ctxErr := executionCtx.Err(); ctxErr != nil {
		err = errors.Join(err, ctxErr)
	}
	// Persist the terminal outcome even after execution cancellation.
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finishCancel()
	if err != nil {
		reason, message := buildFailure(err)
		return ctrl.Result{}, errors.Join(err, r.failBuild(finishCtx, version, reason, message))
	}
	// Pending stages stay False so capture retains the original build deadline.
	if err := r.publishBuildCondition(finishCtx, version, api.SandboxTemplatePhaseBuilding, metav1.ConditionFalse, buildReasonProvisioned, "All build steps completed; artifact capture is pending."); err != nil {
		return ctrl.Result{}, err
	}
	// Capture continues in the reconcile that finished the build; the
	// Provisioned dispatch re-enters it after a restart between the write
	// and this call.
	return r.runCapture(ctx, version)
}

// publishBuildCondition publishes one step of the build condition protocol and
// retries on conflict:
//
//	Pending -- Running (first write only) --> Building
//	Building -- Provisioned --> capture pending
//	any -- Interrupted | Timeout | CaptureConflict | CaptureFailed --> Failed (terminal)
//	capture done -- Captured --> Ready (terminal)
//
// A terminal phase at the observed generation is immutable: another write
// reports it back as done, except Running, which means the build already
// started under a previous execution and fails as Interrupted.
func (r *Reconciler) publishBuildCondition(ctx context.Context, version *api.SandboxTemplate, phase api.SandboxTemplateBuildPhase, status metav1.ConditionStatus, reason, message string) error {
	var lastConflict error
	err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		current := &api.SandboxTemplate{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(version), current); err != nil {
			return false, err
		}
		if current.UID != version.UID || current.Generation != version.Generation {
			return false, errExecutionInterrupted
		}
		if buildTerminal(current) {
			*version = *current
			if reason == buildReasonRunning {
				return false, errExecutionInterrupted
			}
			return true, nil
		}
		condition := meta.FindStatusCondition(current.Status.Conditions, buildReadyCondition)
		// Running is the first write only: an existing condition or a
		// deleting Version means this build already started under a previous
		// execution — after a restart or from a stale cache view — so a
		// replayed start is refused.
		if reason == buildReasonRunning && (condition != nil || current.DeletionTimestamp != nil) {
			*version = *current
			return false, errExecutionInterrupted
		}
		before := current.DeepCopy()
		current.Status.Phase = phase
		current.Status.ObservedGeneration = current.Generation
		meta.SetStatusCondition(&current.Status.Conditions, metav1.Condition{Type: buildReadyCondition, Status: status, Reason: reason, Message: message, ObservedGeneration: current.Generation})
		if err := r.Status().Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				lastConflict = err
				return false, nil
			}
			return false, err
		}
		*version = *current
		logf.FromContext(ctx).Info("build phase changed", "phase", phase, "reason", reason)
		r.recordBuildResultEvent(current, phase, reason, message)
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("publish build condition %s: %w", reason, errors.Join(err, lastConflict))
	}
	return nil
}

// recordBuildResultEvent mirrors the terminal build result onto the Version
// as an event, so kubectl describe surfaces the outcome without decoding
// conditions. Nonterminal phase changes stay condition-only.
func (r *Reconciler) recordBuildResultEvent(version *api.SandboxTemplate, phase api.SandboxTemplateBuildPhase, reason, message string) {
	switch phase {
	case api.SandboxTemplatePhaseFailed:
		r.Recorder.Eventf(version, corev1.EventTypeWarning, reason, "%s", message)
	case api.SandboxTemplatePhaseReady:
		r.Recorder.Eventf(version, corev1.EventTypeNormal, reason, "%s", message)
	}
}

// buildTerminal reports whether the Version reached Ready or Failed at the
// observed generation, after which the build result is immutable.
func buildTerminal(version *api.SandboxTemplate) bool {
	return version.Status.ObservedGeneration == version.Generation &&
		(version.Status.Phase == api.SandboxTemplatePhaseReady || version.Status.Phase == api.SandboxTemplatePhaseFailed)
}

func (r *Reconciler) readExecutionSandbox(ctx context.Context, session *executionSession) (*api.Sandbox, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	version := &api.SandboxTemplate{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: session.namespace, Name: session.versionName}, version); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errors.Join(errExecutionInterrupted, err)
		}
		return nil, err
	}
	if version.DeletionTimestamp != nil || !template.IsBuildVersion(version) {
		return nil, errExecutionInterrupted
	}
	box := &api.Sandbox{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: session.namespace, Name: session.versionName}, box); err != nil {
		return nil, err
	}
	// The Sandbox stays the same CR while the sandbox controller replaces
	// its Pod; a changed PodInfo is the replacement signal.
	if session.podUID != "" && box.Status.PodInfo.PodUID != "" && box.Status.PodInfo.PodUID != session.podUID {
		return nil, errExecutionInterrupted
	}
	if box.Status.Phase == api.SandboxFailed || box.Status.Phase == api.SandboxSucceeded || box.Spec.Paused {
		return nil, errExecutionInterrupted
	}
	return box, nil
}

// probeExecutionSandbox waits for the Sandbox controller to confirm the image
// revision. Once bound, detect container loss even while Ready is false.
func (r *Reconciler) probeExecutionSandbox(ctx context.Context, session *executionSession, image, revision string) (*api.Sandbox, bool, error) {
	box, err := r.readExecutionSandbox(ctx, session)
	if err != nil {
		return nil, false, err
	}
	revisionMatches := matchesBuildRevision(box, image, revision)
	readyStatus, failure := buildSandboxReadiness(box)
	converged := revisionMatches && box.Status.Phase == api.SandboxRunning &&
		readyStatus == metav1.ConditionTrue && inplaceUpdateSucceeded(box)
	if !converged && session.containerID == "" {
		if revisionMatches && failure != "" {
			return nil, false, fmt.Errorf("%w: %s", errBuildSandboxFailed, failure)
		}
		return nil, false, nil
	}
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: session.namespace, Name: api.PodNameFor(box)}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			if session.podUID != "" {
				return nil, false, errExecutionInterrupted
			}
			return nil, false, nil
		}
		return nil, false, err
	}
	if !metav1.IsControlledBy(pod, box) {
		if session.podUID != "" {
			return nil, false, errExecutionInterrupted
		}
		return nil, false, nil
	}
	// A recorded Pod identity that no longer matches means the sandbox
	// controller replaced the Pod; a deleting or terminal Pod ends the
	// execution the same way.
	if (session.podUID != "" && session.podUID != pod.UID) || pod.DeletionTimestamp != nil ||
		pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return nil, false, errExecutionInterrupted
	}
	for _, container := range pod.Status.ContainerStatuses {
		if container.Name != buildContainerName {
			continue
		}
		ready, err := executionContainerReady(session, pod, box, &container, converged)
		if err != nil || !ready {
			return nil, false, err
		}
		return box, true, nil
	}
	return nil, false, nil
}

// executionContainerReady binds the first execution container and detects later restarts.
func executionContainerReady(session *executionSession, pod *corev1.Pod, box *api.Sandbox, container *corev1.ContainerStatus, converged bool) (bool, error) {
	if container.State.Terminated != nil {
		// A pending in-place update that still records this container's
		// image means the old container is being replaced; any other
		// terminated container is the workload dying without a restart.
		if session.containerID == "" && terminatedOldContainer(pod, container) {
			return false, nil
		}
		return false, errExecutionInterrupted
	}
	if session.containerID != "" && container.ContainerID != "" && session.containerID != container.ContainerID {
		return false, errExecutionInterrupted
	}
	// Bind only the Ready container in the Pod observed by the Sandbox controller.
	if !converged || !container.Ready || box.Status.PodInfo.PodUID != pod.UID {
		return false, nil
	}
	if session.containerID == "" {
		// Check the observed Pod state once before binding the execution container.
		if _, err := inplaceupdate.GetPodInPlaceUpdateState(pod); err != nil {
			return false, fmt.Errorf("decode execution pod in-place update state: %w", errors.Join(errExecutionInterrupted, err))
		}
		session.containerID = container.ContainerID
	}
	session.podUID = pod.UID
	return true, nil
}

// terminatedOldContainer reports whether the terminated container is the
// pre-transition one whose replacement the pending in-place update will
// create: an image update is in flight and the container still runs the
// image recorded before it.
func terminatedOldContainer(pod *corev1.Pod, container *corev1.ContainerStatus) bool {
	state, err := inplaceupdate.GetPodInPlaceUpdateState(pod)
	if err != nil || state == nil || !state.UpdateImages {
		return false
	}
	last, ok := state.LastContainerStatuses[container.Name]
	return ok && container.ImageID != "" && container.ImageID == last.ImageID
}

func matchesBuildRevision(box *api.Sandbox, image, revision string) bool {
	container := template.BusinessContainer(box.Spec.Template)
	return container != nil && container.Image == image &&
		box.Status.ObservedGeneration == box.Generation && box.Status.UpdateRevision == revision
}

// Only definitive startup failures end the wait for the submitted image.
func buildSandboxReadiness(box *api.Sandbox) (status metav1.ConditionStatus, failureReason string) {
	ready := meta.FindStatusCondition(box.Status.Conditions, string(api.SandboxConditionReady))
	if ready == nil {
		return "", ""
	}
	if ready.Status == metav1.ConditionFalse && utils.IsSandboxDefinitiveStartupFailureReason(ready.Reason) {
		return ready.Status, ready.Reason
	}
	return ready.Status, ""
}

func inplaceUpdateSucceeded(box *api.Sandbox) bool {
	update := meta.FindStatusCondition(box.Status.Conditions, string(api.SandboxConditionInplaceUpdate))
	return update != nil && update.Status == metav1.ConditionTrue && update.Reason == api.SandboxInplaceUpdateReasonSucceeded
}

func (r *Reconciler) waitExecutionSandboxReady(ctx context.Context, session *executionSession, image, revision string) (*api.Sandbox, error) {
	var box *api.Sandbox
	err := wait.PollUntilContextCancel(ctx, 100*time.Millisecond, true, func(ctx context.Context) (bool, error) {
		current, ready, err := r.probeExecutionSandbox(ctx, session, image, revision)
		if ready {
			box = current
		}
		return ready, err
	})
	return box, err
}

func (r *Reconciler) recordExecutionIdentity(ctx context.Context, session *executionSession) error {
	var lastConflict error
	err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		version := &api.SandboxTemplate{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: session.namespace, Name: session.versionName}, version); err != nil {
			return false, err
		}
		if version.DeletionTimestamp != nil || !template.IsBuildVersion(version) {
			return false, errExecutionInterrupted
		}
		identity, err := parseExecutionIdentity(version.Annotations[executionIdentityAnnotation])
		if err != nil {
			return false, err
		}
		desired := executionIdentity{SandboxUID: session.sandboxUID, PodUID: session.podUID, ContainerID: session.containerID}
		if identity == desired {
			return true, nil
		}
		before := version.DeepCopy()
		data, err := json.Marshal(desired)
		if err != nil {
			return false, err
		}
		if version.Annotations == nil {
			version.Annotations = map[string]string{}
		}
		version.Annotations[executionIdentityAnnotation] = string(data)
		if err := r.Patch(ctx, version, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				lastConflict = err
				return false, nil
			}
			return false, err
		}
		logf.FromContext(ctx).Info("build execution identity recorded", "podUID", session.podUID, "containerID", session.containerID)
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("record build execution identity: %w", errors.Join(err, lastConflict))
	}
	return nil
}

// bindBuildRuntime persists the runtime access token and the submitted
// business image on the build Sandbox, reusing an existing token and
// retrying on conflict. It returns the bound Sandbox and the effective
// token.
func (r *Reconciler) bindBuildRuntime(ctx context.Context, session *executionSession, version *api.SandboxTemplate, token string) (*api.Sandbox, string, error) {
	var box *api.Sandbox
	var lastConflict error
	err := wait.ExponentialBackoffWithContext(ctx, retry.DefaultBackoff, func(ctx context.Context) (bool, error) {
		current, err := r.readExecutionSandbox(ctx, session)
		if err != nil {
			return false, err
		}
		container, definition := template.BusinessContainer(current.Spec.Template), template.BusinessContainer(version.Spec.Template)
		if container == nil || definition == nil {
			return false, errExecutionInterrupted
		}
		before := current.DeepCopy()
		if current.Annotations == nil {
			current.Annotations = map[string]string{}
		}
		if existing := sandboxobservation.AccessToken(current); existing != "" {
			token = existing
		}
		initData, err := json.Marshal(runtimeconfig.InitRuntimeOptions{AccessToken: token}) //nolint:gosec // the token must reach the build sandbox runtime
		if err != nil {
			return false, err
		}
		current.Annotations[api.AnnotationRuntimeAccessToken] = token
		current.Annotations[api.AnnotationInitRuntimeRequest] = string(initData)
		container.Image = definition.Image
		current.Spec.PersistentContents = append([]string(nil), version.Spec.PersistentContents...)
		if err := r.Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				lastConflict = err
				return false, nil
			}
			return false, err
		}
		box = current
		logf.FromContext(ctx).Info("build runtime bound", "sandbox", client.ObjectKeyFromObject(current), "image", definition.Image)
		return true, nil
	})
	if err != nil {
		return nil, token, fmt.Errorf("bind build runtime: %w", errors.Join(err, lastConflict))
	}
	return box, token, nil
}

func (r *Reconciler) executeSteps(ctx context.Context, session *executionSession, version *api.SandboxTemplate, box *api.Sandbox) error {
	logger := logf.FromContext(ctx).WithValues("sandbox", client.ObjectKey{Namespace: session.namespace, Name: session.versionName})
	image := template.BusinessContainer(box.Spec.Template).Image
	revision, err := buildRevision(box)
	if err != nil {
		return err
	}
	logger.Info("build sandbox provisioned", "podUID", session.podUID, "containerID", session.containerID)
	rtOpts, err := runtimeclient.TransportOptionsFor(box, r.Options.RuntimeTLSBundle)
	if err != nil {
		return fmt.Errorf("configure build runtime transport: %w", err)
	}
	refresh := func(ctx context.Context) (*api.Sandbox, error) {
		return r.waitExecutionSandboxReady(ctx, session, image, revision)
	}
	logger.Info("build runtime initializing")
	if _, err := runtimeclient.InitRuntime(ctx, box, runtimeconfig.InitRuntimeOptions{AccessToken: sandboxobservation.AccessToken(box)}, refresh, rtOpts...); err != nil {
		return fmt.Errorf("initialize build runtime: %w", err)
	}
	var steps []api.TemplateBuildStep
	if version.Spec.BuildOptions != nil {
		steps = version.Spec.BuildOptions.Steps
	}
	for index, step := range steps {
		box, err = refresh(ctx)
		if err != nil {
			return fmt.Errorf("refresh sandbox before build step %d: %w", index+1, err)
		}
		command, stepType := step.Command, "RUN"
		if step.Copy != nil {
			command, stepType = materializeCommand(step.Copy), "COPY"
		}
		if command == nil {
			return &buildStepError{index: index, cause: errors.New("build step is empty")}
		}
		user := command.User
		if user == "" {
			user = buildRootUser
		}
		// The execution context always carries the persisted build deadline.
		deadline, _ := ctx.Deadline()
		remaining := time.Until(deadline)
		config := &process.ProcessConfig{Cmd: "/bin/bash", Args: []string{"-l", "-c", command.Command}, Envs: maps.Clone(command.Env)}
		if command.Cwd != "" {
			config.Cwd = ptr.To(command.Cwd)
		}
		logger.Info("build step started", "step", index+1, "type", stepType, "remaining", remaining)
		started := time.Now()
		args := runtimeclient.RunCmdFuncArgs{
			Sbx:            box,
			ProcessConfig:  config,
			Timeout:        remaining,
			ProcessTimeout: remaining,
			AuthUser:       user,
			OutputOptions:  runtimeclient.ProcessOutputOptions{MaxBytes: 8192, SuppressResultLog: true},
		}
		result, err := runtimeclient.RunCommandWithRuntime(ctx, args, rtOpts...)
		// Terminal process errors can also be present in the RPC error.
		if result.Error != nil || result.Exited && result.ExitCode != 0 {
			cause := err
			if result.Exited && result.ExitCode != 0 {
				cause = errors.Join(fmt.Errorf("process exited with exit code %d", result.ExitCode), cause)
			}
			// The output tail lands in the log, not an event: the event line
			// is size-capped, while the 8192-byte output bound already caps
			// what is retained here.
			logger.Info("build step failed", "step", index+1, "exitCode", result.ExitCode, "stdout", result.Stdout, "stderr", result.Stderr)
			step := &buildStepError{index: index, cause: cause}
			if result.Exited {
				step.exitCode = result.ExitCode
			}
			return errors.Join(step, ctx.Err())
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("execute build step %d: %w", index+1, errors.Join(ctxErr, err))
		}
		if err != nil {
			// A transport failure can follow execution, so command completion is unknown.
			switch connect.CodeOf(err) {
			case connect.CodeCanceled, connect.CodeDeadlineExceeded, connect.CodeUnavailable, connect.CodeInternal, connect.CodeDataLoss, connect.CodeUnknown:
				return fmt.Errorf("execute build step %d: %w", index+1, errors.Join(errExecutionInterrupted, err))
			}
			return &buildStepError{index: index, cause: err}
		}
		if !result.Exited {
			return fmt.Errorf("%w: build step %d ended without a terminal process event", errExecutionInterrupted, index+1)
		}
		logger.Info("build step completed", "step", index+1, "type", stepType, "exitCode", result.ExitCode, "cost", time.Since(started))
	}
	_, err = refresh(ctx)
	if err != nil {
		return fmt.Errorf("verify build sandbox after execution: %w", err)
	}
	return nil
}

type buildStepError struct {
	index    int
	exitCode int32
	cause    error
}

func (e *buildStepError) Error() string {
	return fmt.Sprintf("build step %d failed: %v", e.index+1, e.cause)
}
func (e *buildStepError) Unwrap() error { return e.cause }

// buildCheckpointKey is the deterministic key of the Version's capture
// Checkpoint: runCapture creates it and the failed-build cleanup removes it.
func buildCheckpointKey(version *api.SandboxTemplate) client.ObjectKey {
	return client.ObjectKey{Namespace: version.Namespace, Name: version.Name + "-checkpoint"}
}

// runCapture runs the artifact-capture tail of the build: it verifies the
// execution identity, snapshots the provisioned Sandbox, and either marks
// the Version Ready directly or creates and tracks the Version-owned
// Checkpoint that publishes the artifact. It is chained after the build
// in the reconcile that finished it; the Provisioned dispatch re-enters
// it after a restart or requeue.
func (r *Reconciler) runCapture(ctx context.Context, version *api.SandboxTemplate) (ctrl.Result, error) {
	// Terminal writes outlive a canceled reconcile, mirroring runBuild's
	// finish context.
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finishCancel()
	started := meta.FindStatusCondition(version.Status.Conditions, buildReadyCondition)
	if started == nil {
		return ctrl.Result{}, r.failBuild(finishCtx, version, buildReasonInterrupted, "Build execution progress is missing.")
	}
	deadline := r.buildDeadline(started)
	if !time.Now().Before(deadline) {
		return ctrl.Result{}, r.failBuild(finishCtx, version, buildReasonTimeout, "The total build and capture budget expired.")
	}
	captureCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	identity, err := parseExecutionIdentity(version.Annotations[executionIdentityAnnotation])
	if err != nil {
		return ctrl.Result{}, err
	}
	if identity.SandboxUID == "" || identity.PodUID == "" || identity.ContainerID == "" {
		logf.FromContext(ctx).Info("waiting for recorded build execution identity")
		return ctrl.Result{RequeueAfter: retryInterval}, nil
	}
	definition := template.BusinessContainer(version.Spec.Template)
	if definition == nil {
		return ctrl.Result{}, r.failBuild(finishCtx, version, buildReasonCaptureConflict, "The business runtime definition is missing.")
	}
	session := &executionSession{namespace: version.Namespace, versionName: version.Name, sandboxUID: identity.SandboxUID, podUID: identity.PodUID, containerID: identity.ContainerID}
	box, err := r.readExecutionSandbox(captureCtx, session)
	if err != nil {
		if errors.Is(err, errExecutionInterrupted) || apierrors.IsNotFound(err) {
			return ctrl.Result{}, errors.Join(err, r.failBuild(finishCtx, version, buildReasonInterrupted, "The provisioned Sandbox was lost before capture."))
		}
		return ctrl.Result{}, err
	}
	if template.BusinessContainer(box.Spec.Template) == nil {
		return ctrl.Result{}, r.failBuild(finishCtx, version, buildReasonCaptureConflict, "The provisioned business runtime is missing.")
	}
	revision, err := buildRevision(box)
	if err != nil {
		return ctrl.Result{}, err
	}
	box, ready, err := r.probeExecutionSandbox(captureCtx, session, definition.Image, revision)
	if err != nil {
		if errors.Is(err, errExecutionInterrupted) {
			return ctrl.Result{}, errors.Join(err, r.failBuild(finishCtx, version, buildReasonInterrupted, "The execution Pod or container was replaced before capture."))
		}
		return ctrl.Result{}, err
	}
	if !ready {
		// Sandbox and Checkpoint status changes requeue the reconcile; the
		// budget deadline is the only scheduled wake.
		logf.FromContext(ctx).Info("waiting for build sandbox readiness", "stage", "capture")
		return ctrl.Result{RequeueAfter: time.Until(deadline)}, nil
	}
	if version.Spec.Checkpoint == nil || !version.Spec.Checkpoint.Enable {
		if err := r.publishBuildCondition(finishCtx, version, api.SandboxTemplatePhaseReady, metav1.ConditionTrue, buildReasonProvisioned, "All declared build work completed."); err != nil {
			return ctrl.Result{}, err
		}
		logf.FromContext(ctx).Info("build ready", "captureEnabled", false)
		return r.cleanupBuild(ctx, version)
	}
	key := buildCheckpointKey(version)
	expected := buildCheckpoint(version, box, key)
	checkpoint, requeue, err := r.ensureBuildCheckpoint(captureCtx, expected, key)
	if err != nil {
		return ctrl.Result{}, err
	}
	if requeue != nil {
		return *requeue, nil
	}
	// A deleting Checkpoint is not a conflict: once it is gone the next
	// reconcile recreates it and capture retries within the budget.
	if checkpoint.DeletionTimestamp != nil {
		return ctrl.Result{RequeueAfter: retryInterval}, nil
	}
	if !ownedByVersion(checkpoint, version) || !equality.Semantic.DeepEqual(checkpoint.Spec, expected.Spec) || checkpoint.Annotations[api.AnnotationInitRuntimeRequest] != expected.Annotations[api.AnnotationInitRuntimeRequest] {
		return ctrl.Result{}, r.failBuild(finishCtx, version, buildReasonCaptureConflict, "The capture resource identity or scope changed.")
	}
	if checkpoint.Status.ObservedGeneration != checkpoint.Generation {
		// Checkpoint status changes requeue the reconcile; the budget
		// deadline is the only scheduled wake.
		logf.FromContext(ctx).Info("waiting for checkpoint capture", "checkpoint", key, "phase", checkpoint.Status.Phase)
		return ctrl.Result{RequeueAfter: time.Until(deadline)}, nil
	}
	switch checkpoint.Status.Phase {
	case api.CheckpointFailed:
		captureErr := fmt.Errorf("checkpoint %s failed: %s", key, checkpoint.Status.Message)
		return ctrl.Result{}, errors.Join(captureErr, r.failBuild(finishCtx, version, buildReasonCaptureFailed, captureFailureMessage(checkpoint.Status.Message)))
	case api.CheckpointSucceeded:
		return r.publishCapturedBuild(ctx, finishCtx, version, checkpoint, key)
	default:
		logf.FromContext(ctx).Info("waiting for checkpoint capture", "checkpoint", key, "phase", checkpoint.Status.Phase)
		return ctrl.Result{RequeueAfter: time.Until(deadline)}, nil
	}
}

// ensureBuildCheckpoint fetches the Version-owned capture Checkpoint, creating
// it from expected when absent. A non-nil result means the caller must requeue:
// a concurrent create won the race and the next reconcile reads the winner.
func (r *Reconciler) ensureBuildCheckpoint(ctx context.Context, expected *api.Checkpoint, key client.ObjectKey) (*api.Checkpoint, *ctrl.Result, error) {
	checkpoint := &api.Checkpoint{}
	if err := r.Get(ctx, key, checkpoint); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, nil, err
		}
		checkpoint = expected.DeepCopy()
		if err := r.Create(ctx, checkpoint); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return nil, &ctrl.Result{RequeueAfter: retryInterval}, nil
			}
			return nil, nil, fmt.Errorf("create build checkpoint: %w", err)
		}
		logf.FromContext(ctx).Info("build checkpoint created", "checkpoint", key)
	}
	return checkpoint, nil, nil
}

// publishCapturedBuild records the checkpoint artifact on the Version, marks it
// Ready, and cleans up the build resources. Terminal writes use finishCtx so
// they outlive a canceled reconcile.
func (r *Reconciler) publishCapturedBuild(ctx, finishCtx context.Context, version *api.SandboxTemplate, checkpoint *api.Checkpoint, key client.ObjectKey) (ctrl.Result, error) {
	if checkpoint.Status.CheckpointId == "" {
		return ctrl.Result{}, r.failBuild(finishCtx, version, buildReasonCaptureFailed, "The completed checkpoint has no backend identity.")
	}
	before := version.DeepCopy()
	version.Status.Artifacts = []api.SandboxTemplateArtifact{{Type: api.SandboxTemplateArtifactCheckpoint, Name: checkpoint.Name, Value: checkpoint.Status.CheckpointId}}
	version.Status.Phase = api.SandboxTemplatePhaseReady
	version.Status.ObservedGeneration = version.Generation
	meta.SetStatusCondition(&version.Status.Conditions, metav1.Condition{Type: buildReadyCondition, Status: metav1.ConditionTrue, Reason: buildReasonCaptured, Message: "Build execution and artifact capture completed.", ObservedGeneration: version.Generation})
	if err := r.Status().Patch(finishCtx, version, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return ctrl.Result{}, fmt.Errorf("publish captured build result: %w", err)
	}
	r.recordBuildResultEvent(version, api.SandboxTemplatePhaseReady, buildReasonCaptured, "Build execution and artifact capture completed.")
	logf.FromContext(ctx).Info("build ready", "checkpoint", key, "captureEnabled", true)
	return r.cleanupBuild(ctx, version)
}

// buildCheckpoint derives the capture Checkpoint the Version owns: the
// same-named resource carries the runtime init request and the declared
// persistent scope, and drops the template-name label the Checkpoint does
// not select on.
func buildCheckpoint(version *api.SandboxTemplate, box *api.Sandbox, key client.ObjectKey) *api.Checkpoint {
	labels := maps.Clone(version.Labels)
	delete(labels, api.LabelTemplateName)
	return &api.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: version.Namespace,
			Name:      key.Name,
			Labels:    labels,
			Annotations: map[string]string{
				api.AnnotationInitRuntimeRequest: box.Annotations[api.AnnotationInitRuntimeRequest],
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         api.GroupVersion.String(),
				Kind:               "SandboxTemplate",
				Name:               version.Name,
				UID:                version.UID,
				Controller:         ptr.To(true),
				BlockOwnerDeletion: ptr.To(true),
			}},
		},
		Spec: api.CheckpointSpec{
			SandboxName:        ptr.To(box.Name),
			PodName:            ptr.To(api.PodNameFor(box)),
			Containers:         []string{buildContainerName},
			KeepRunning:        ptr.To(true),
			PersistentContents: slices.Clone(version.Spec.PersistentContents),
		},
	}
}
