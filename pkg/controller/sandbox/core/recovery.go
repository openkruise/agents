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
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/features"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	utilfeature "github.com/openkruise/agents/pkg/utils/feature"
)

const (
	recoveryAttemptAnnotation = agentsv1alpha1.InternalPrefix + "recovery-attempt"
	recoveryPollInterval      = 5 * time.Second
	// RecoveryHealthyReset is the sustained Ready interval before retry backoff resets.
	RecoveryHealthyReset = 10 * time.Minute
)

// RecoveryEnabled requires both operator and per-Sandbox opt-in.
func RecoveryEnabled(box *agentsv1alpha1.Sandbox) bool {
	return utilfeature.DefaultFeatureGate.Enabled(features.SandboxRestartPolicyGate) &&
		box.Spec.RestartPolicy == agentsv1alpha1.SandboxRestartPolicyAlways
}

// IsTerminalPod includes startup failures and successful application completion.
func IsTerminalPod(pod *corev1.Pod) bool {
	return pod != nil && (pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded)
}

// recoveryStorageError distinguishes unsafe identity changes from retryable API failures.
type recoveryStorageError struct{ err error }

func (e *recoveryStorageError) Error() string { return e.err.Error() }
func (e *recoveryStorageError) Unwrap() error { return e.err }

// RecoveryVolumes records PVC identities before the first Pod is created. An
// unbound PVC is valid: WaitForFirstConsumer needs the Pod before PV binding.
// Once observed, each PVC/PV identity is immutable for this Sandbox's restarts.
func RecoveryVolumes(ctx context.Context, cli client.Client, box *agentsv1alpha1.Sandbox) ([]agentsv1alpha1.SandboxRecoveryVolume, error) {
	template, err := utils.GetTemplateSpec(ctx, cli, box.Namespace, &box.Spec.EmbeddedSandboxTemplate)
	if err != nil {
		return nil, fmt.Errorf("resolve restart template: %w", err)
	}
	if template == nil {
		return nil, fmt.Errorf("restart Pod template is unavailable")
	}
	claims := map[string]bool{}
	for _, tmpl := range box.Spec.VolumeClaimTemplates {
		name, err := GeneratePVCName(tmpl.Name, box.Name)
		if err != nil {
			return nil, err
		}
		claims[name] = true
	}
	for _, vol := range template.Spec.Volumes {
		if vol.PersistentVolumeClaim != nil {
			if _, exists := claims[vol.PersistentVolumeClaim.ClaimName]; !exists {
				claims[vol.PersistentVolumeClaim.ClaimName] = false
			}
		}
	}
	names := make([]string, 0, len(claims))
	for name := range claims {
		names = append(names, name)
	}
	slices.Sort(names)
	var volumes []agentsv1alpha1.SandboxRecoveryVolume
	for _, name := range names {
		volume, err := recoveryVolume(ctx, cli, box, name, claims[name])
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, volume)
	}
	if baseline := box.Status.Recovery; baseline != nil && baseline.VolumesRecorded {
		if len(volumes) != len(baseline.Volumes) {
			return nil, &recoveryStorageError{fmt.Errorf("original PVC set changed; refusing replacement storage")}
		}
		for i, old := range baseline.Volumes {
			current := volumes[i]
			if old.Name != current.Name || old.UID != current.UID ||
				(old.VolumeName != "" && old.VolumeName != current.VolumeName) ||
				(old.VolumeUID != "" && old.VolumeUID != current.VolumeUID) {
				return nil, &recoveryStorageError{fmt.Errorf("original PVC/PV identity changed for %s", old.Name)}
			}
		}
	}
	return volumes, nil
}

func recoveryVolume(ctx context.Context, cli client.Client, box *agentsv1alpha1.Sandbox, name string, owned bool) (agentsv1alpha1.SandboxRecoveryVolume, error) {
	volume := agentsv1alpha1.SandboxRecoveryVolume{Name: name}
	pvc := &corev1.PersistentVolumeClaim{}
	if err := cli.Get(ctx, client.ObjectKey{Namespace: box.Namespace, Name: name}, pvc); err != nil {
		err = fmt.Errorf("read original PVC %s: %w", name, err)
		if apierrors.IsNotFound(err) {
			return volume, &recoveryStorageError{err}
		}
		return volume, err
	}
	if pvc.UID == "" || !pvc.DeletionTimestamp.IsZero() || pvc.Status.Phase == corev1.ClaimLost || (owned && !metav1.IsControlledBy(pvc, box)) {
		return volume, &recoveryStorageError{fmt.Errorf("original PVC %s is lost, deleting, or has an unexpected owner", name)}
	}
	volume.UID, volume.VolumeName = pvc.UID, pvc.Spec.VolumeName
	if volume.VolumeName == "" {
		return volume, nil
	}
	pv := &corev1.PersistentVolume{}
	if err := cli.Get(ctx, client.ObjectKey{Name: volume.VolumeName}, pv); err != nil {
		err = fmt.Errorf("read original PV %s: %w", volume.VolumeName, err)
		if apierrors.IsNotFound(err) {
			return volume, &recoveryStorageError{err}
		}
		return volume, err
	}
	ref := pv.Spec.ClaimRef
	if pv.UID == "" || !pv.DeletionTimestamp.IsZero() || ref == nil || ref.UID != pvc.UID || ref.Name != pvc.Name || ref.Namespace != pvc.Namespace {
		return volume, &recoveryStorageError{fmt.Errorf("PV %s no longer binds original PVC %s", pv.Name, name)}
	}
	volume.VolumeUID = pv.UID
	return volume, nil
}

// SetRecoveryNotReady revokes stale service addresses and readiness together.
func SetRecoveryNotReady(status *agentsv1alpha1.SandboxStatus, reason, message string) {
	status.PodInfo.PodIP, status.SandboxIp = "", ""
	utils.SetSandboxCondition(status, metav1.Condition{
		Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse,
		Reason: reason, Message: utils.TruncateConditionMessage(message), LastTransitionTime: metav1.Now(),
	})
}

// BlockRestart keeps the Sandbox recoverable without deleting Pods or adopting replacement storage.
func BlockRestart(status *agentsv1alpha1.SandboxStatus, reason, message string) time.Duration {
	status.Message = message
	SetRecoveryNotReady(status, "RestartBlocked", message)
	utils.SetSandboxCondition(status, metav1.Condition{
		Type: string(agentsv1alpha1.SandboxConditionRestartBlocked), Status: metav1.ConditionTrue,
		Reason: reason, Message: utils.TruncateConditionMessage(message), LastTransitionTime: metav1.Now(),
	})
	return 30 * time.Second
}

// RetryRecovery persists exponential backoff (10s to 300s), without a retry budget.
func RetryRecovery(status *agentsv1alpha1.SandboxStatus, message string) time.Duration {
	recovery := status.Recovery
	recovery.RetryCount = min(max(recovery.RetryCount, 0), 5) + 1
	delay := min(10*time.Second*time.Duration(1<<max(0, recovery.RetryCount-1)), 5*time.Minute)
	retry := metav1.NewTime(time.Now().Add(delay))
	recovery.RetryAfter = &retry
	status.Message = message
	SetRecoveryNotReady(status, "RestartRetrying", message)
	return delay
}

// RecoveryError reports identity violations as blocked and backs off retryable failures.
func RecoveryError(status *agentsv1alpha1.SandboxStatus, err error) time.Duration {
	var storageErr *recoveryStorageError
	if errors.As(err, &storageErr) {
		return BlockRestart(status, "StorageIdentityViolation", err.Error())
	}
	return RetryRecovery(status, err.Error())
}

func recoveryAttemptID(status *agentsv1alpha1.SandboxStatus) string {
	return fmt.Sprintf("%s/%d", status.Recovery.PodUID, status.Recovery.Attempts)
}

// validateRecoveryPodVolumes also checks the generated Pod, since a referenced
// template could have changed after the baseline read.
func validateRecoveryPodVolumes(pod *corev1.Pod, recovery *agentsv1alpha1.SandboxRecoveryStatus) error {
	for _, vol := range pod.Spec.Volumes {
		if vol.PersistentVolumeClaim == nil {
			continue
		}
		found := slices.ContainsFunc(recovery.Volumes, func(v agentsv1alpha1.SandboxRecoveryVolume) bool {
			return v.Name == vol.PersistentVolumeClaim.ClaimName
		})
		if !found {
			return &recoveryStorageError{fmt.Errorf("generated Pod references unrecorded PVC %s", vol.PersistentVolumeClaim.ClaimName)}
		}
	}
	return nil
}

// EnsureSandboxRecovered never deletes a Pod before restart intent is persisted.
// Terminal replacements are retried indefinitely while Always remains enabled.
func (r *commonControl) EnsureSandboxRecovered(ctx context.Context, args EnsureFuncArgs) (time.Duration, error) {
	pod, box, status := args.Pod, args.Box, args.NewStatus
	recovery := status.Recovery
	SetRecoveryNotReady(status, "Recovering", "Waiting for a replacement Pod and runtime initialization")
	if recovery == nil || recovery.StartedAt == nil {
		return BlockRestart(status, "RestartStateMissing", "Restart has no persisted intent"), nil
	}
	if pod != nil && (!metav1.IsControlledBy(pod, box) || pod.UID == "") {
		return BlockRestart(status, "PodIdentityViolation", "Restart Pod is not owned by this Sandbox"), nil
	}
	if box.Spec.Paused {
		return r.pauseRecovery(ctx, args)
	}
	// Disabling restart stops new replacements, but an existing live replacement
	// must still complete initialization before publishing Ready or an endpoint.
	if !RecoveryEnabled(box) && (pod == nil || IsTerminalPod(pod)) {
		status.Phase = agentsv1alpha1.SandboxFailed
		if pod != nil && pod.Status.Phase == corev1.PodSucceeded {
			status.Phase = agentsv1alpha1.SandboxSucceeded
		}
		status.Message = "Automatic Pod restart is disabled"
		recovery.StartedAt, recovery.RetryAfter = nil, nil
		return 0, nil
	}
	if recovery.RetryAfter != nil && recovery.RetryAfter.After(time.Now()) {
		return time.Until(recovery.RetryAfter.Time), nil
	}
	volumes, err := RecoveryVolumes(ctx, r.Client, box)
	if err != nil {
		return RecoveryError(status, err), nil
	}
	utils.RemoveSandboxCondition(status, string(agentsv1alpha1.SandboxConditionRestartBlocked))
	if !recovery.VolumesRecorded || !reflect.DeepEqual(recovery.Volumes, volumes) {
		recovery.Volumes, recovery.VolumesRecorded = volumes, true
		return recoveryPollInterval, nil
	}
	if pod == nil {
		return r.createRecoveryPod(ctx, args)
	}
	if pod.UID == recovery.PodUID {
		if !IsTerminalPod(pod) {
			return BlockRestart(status, "PodIdentityViolation", "Recorded source Pod is not terminal"), nil
		}
		if err := r.deleteRecoveryPod(ctx, box, pod); err != nil {
			return RetryRecovery(status, err.Error()), nil
		}
		return recoveryPollInterval, nil
	}
	if pod.Annotations[recoveryAttemptAnnotation] != recoveryAttemptID(status) ||
		(recovery.ReplacementPodUID != "" && recovery.ReplacementPodUID != pod.UID) {
		return BlockRestart(status, "PodIdentityViolation", "Unexpected replacement Pod identity"), nil
	}
	if IsTerminalPod(pod) {
		// Commit the new source UID before deleting a failed or completed replacement.
		recovery.PodUID, recovery.ReplacementPodUID, recovery.RetryAfter = pod.UID, "", nil
		recovery.AttemptReserved = false
		return recoveryPollInterval, nil
	}
	if recovery.ReplacementPodUID == "" {
		recovery.ReplacementPodUID = pod.UID
		return recoveryPollInterval, nil
	}
	ready := utils.GetPodCondition(&pod.Status, corev1.PodReady)
	if !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning || ready == nil || ready.Status != corev1.ConditionTrue {
		return recoveryPollInterval, nil
	}
	return r.initializeRecovery(ctx, args)
}

func (r *commonControl) initializeRecovery(ctx context.Context, args EnsureFuncArgs) (time.Duration, error) {
	pod, box, status := args.Pod, args.Box, args.NewStatus
	// Supply the new IP only to the initializer until initialization succeeds.
	initStatus := status.DeepCopy()
	r.syncStatusFromPod(pod, initStatus, false)
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := r.initializer.Initialize(initCtx, box, initStatus); err != nil {
		status.Conditions = initStatus.Conditions
		return RetryRecovery(status, fmt.Sprintf("Replacement runtime initialization failed: %v", err)), nil
	}
	*status = *initStatus
	r.syncStatusFromPod(pod, status, true)
	status.Phase, status.Message = agentsv1alpha1.SandboxRunning, ""
	status.Recovery.PodUID, status.Recovery.ReplacementPodUID = pod.UID, ""
	status.Recovery.StartedAt, status.Recovery.RetryAfter = nil, nil
	status.Recovery.AttemptReserved = false
	now := metav1.Now()
	status.Recovery.HealthySince = &now
	return RecoveryHealthyReset, nil
}

func (r *commonControl) pauseRecovery(ctx context.Context, args EnsureFuncArgs) (time.Duration, error) {
	pod, box, status := args.Pod, args.Box, args.NewStatus
	if IsTerminalPod(pod) {
		return recoveryPollInterval, r.deleteRecoveryPod(ctx, box, pod)
	}
	status.Phase = agentsv1alpha1.SandboxPaused
	status.Recovery.StartedAt, status.Recovery.RetryAfter, status.Recovery.HealthySince = nil, nil, nil
	if pod == nil {
		utils.SetSandboxCondition(status, metav1.Condition{
			Type: string(agentsv1alpha1.SandboxConditionPaused), Status: metav1.ConditionTrue,
			Reason: agentsv1alpha1.SandboxPausedReasonStopPauseSucceed, LastTransitionTime: metav1.Now(),
		})
	}
	// A live replacement uses the normal pause handler, including Hibernate.
	return recoveryPollInterval, nil
}

func (r *commonControl) createRecoveryPod(ctx context.Context, args EnsureFuncArgs) (time.Duration, error) {
	recovery := args.NewStatus.Recovery
	if recovery.ReplacementPodUID != "" {
		recovery.ReplacementPodUID, recovery.RetryAfter = "", nil
		recovery.AttemptReserved = false
		return recoveryPollInterval, nil
	}
	if !recovery.AttemptReserved {
		recovery.Attempts++
		recovery.AttemptReserved = true
		return RetryRecovery(args.NewStatus, "Waiting to replace the terminal Pod"), nil
	}
	_, err := r.podControl.CreatePod(ctx, CreatePodArgs{Box: args.Box, NewStatus: args.NewStatus, AdvertiseRuntimeTLS: true})
	if err != nil {
		return RecoveryError(args.NewStatus, err), nil
	}
	return recoveryPollInterval, nil
}

func (r *commonControl) deleteRecoveryPod(ctx context.Context, box *agentsv1alpha1.Sandbox, pod *corev1.Pod) error {
	if !pod.DeletionTimestamp.IsZero() {
		return nil
	}
	ScaleExpectation.ExpectScale(GetControllerKey(box), expectations.Delete, pod.Name)
	err := r.Delete(ctx, pod, &client.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}})
	if err != nil {
		ScaleExpectation.ObserveScale(GetControllerKey(box), expectations.Delete, pod.Name)
	}
	return client.IgnoreNotFound(err)
}
