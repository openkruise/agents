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

package sandbox

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/controller/sandbox/core"
	"github.com/openkruise/agents/pkg/utils"
)

func shouldRestartPod(args core.EnsureFuncArgs) bool {
	box := args.Box
	if !core.RecoveryEnabled(box) || box.Spec.Paused || !core.IsTerminalPod(args.Pod) {
		return false
	}
	if box.Spec.PauseTime != nil && !box.Spec.PauseTime.After(time.Now()) {
		return false
	}
	// Explicit recycle and upgrade operations keep ownership of their Pod lifecycle.
	if isRecycleTriggered(box) && !hasPVCVolumes(box) {
		return false
	}
	switch box.Status.Phase {
	case agentsv1alpha1.SandboxRecovering, agentsv1alpha1.SandboxRecycling,
		agentsv1alpha1.SandboxUpgrading, agentsv1alpha1.SandboxTerminating:
		return false
	}
	return metav1.IsControlledBy(args.Pod, box) && args.Pod.UID != ""
}

// beginPodRestart persists intent before deletion, including before the first
// successful startup. An existing terminal Sandbox can explicitly opt into Always.
func (r *SandboxReconciler) beginPodRestart(args core.EnsureFuncArgs) bool {
	if !shouldRestartPod(args) {
		return false
	}
	status := args.NewStatus
	if status.Recovery == nil {
		status.Recovery = &agentsv1alpha1.SandboxRecoveryStatus{}
	}
	recovery := status.Recovery
	now := metav1.Now()
	recovery.StartedAt, recovery.PodUID = &now, args.Pod.UID
	recovery.HealthySince, recovery.RetryAfter, recovery.ReplacementPodUID = nil, nil, ""
	recovery.AttemptReserved = false
	status.Phase, status.Message = agentsv1alpha1.SandboxRecovering, "Replacing a terminal Pod"
	core.SetRecoveryNotReady(status, "Recovering", status.Message)
	// A cold replacement must not inherit an unfinished resume hook.
	r.lifecycleHooks.ClearActivePostResume(args.Box, status)
	utils.SetSandboxCondition(status, metav1.Condition{
		Type: string(agentsv1alpha1.RuntimeInitialized), Status: metav1.ConditionFalse,
		Reason: agentsv1alpha1.SandboxConditionRuntimeInitReasonPending, LastTransitionTime: now,
	})
	return true
}

// prepareRecoveryStorage commits PVC identities before the first Pod is created.
// Once a baseline write has been attempted, missing storage is never reprovisioned.
func (r *SandboxReconciler) prepareRecoveryStorage(ctx context.Context, args core.EnsureFuncArgs) (time.Duration, bool, error) {
	box, status := args.Box, args.NewStatus
	if !core.RecoveryEnabled(box) || box.Spec.Paused || box.Status.Phase == agentsv1alpha1.SandboxRecovering ||
		(status.Recovery != nil && status.Recovery.VolumesRecorded) {
		return 0, false, nil
	}
	if status.Recovery == nil {
		if args.Pod == nil && (box.Status.Phase == "" || box.Status.Phase == agentsv1alpha1.SandboxPending) {
			if err := r.ensureVolumeClaimTemplates(ctx, box); err != nil {
				return 0, true, err
			}
		}
		status.Recovery = &agentsv1alpha1.SandboxRecoveryStatus{}
	}
	if retry := status.Recovery.RetryAfter; retry != nil && retry.After(time.Now()) {
		return time.Until(retry.Time), true, nil
	}
	volumes, err := core.RecoveryVolumes(ctx, r.Client, box)
	if err != nil {
		return core.RecoveryError(status, err), true, nil
	}
	status.Recovery.Volumes, status.Recovery.VolumesRecorded = volumes, true
	status.Recovery.RetryAfter = nil
	utils.RemoveSandboxCondition(status, string(agentsv1alpha1.SandboxConditionRestartBlocked))
	if args.Pod != nil {
		status.Recovery.PodUID = args.Pod.UID
	}
	return time.Second, true, nil
}

// recordRecoveryBaseline observes binding changes and sustained health before
// publishing Ready. It never changes a previously recorded PVC or PV identity.
func (r *SandboxReconciler) recordRecoveryBaseline(ctx context.Context, args core.EnsureFuncArgs) (time.Duration, error) {
	box, pod, status := args.Box, args.Pod, args.NewStatus
	if !core.RecoveryEnabled(box) || status.Phase != agentsv1alpha1.SandboxRunning || pod == nil {
		return 0, nil
	}
	if status.Recovery == nil {
		status.Recovery = &agentsv1alpha1.SandboxRecoveryStatus{}
	}
	recovery := status.Recovery
	ready := utils.GetSandboxCondition(status, string(agentsv1alpha1.SandboxConditionReady))
	if ready == nil || ready.Status != metav1.ConditionTrue {
		recovery.HealthySince = nil
		return 0, nil
	}
	if retry := recovery.RetryAfter; retry != nil && retry.After(time.Now()) {
		core.SetRecoveryNotReady(status, "RestartRetrying", status.Message)
		return time.Until(retry.Time), nil
	}
	volumes, err := core.RecoveryVolumes(ctx, r.Client, box)
	if err != nil {
		recovery.HealthySince = nil
		return core.RecoveryError(status, err), nil
	}
	utils.RemoveSandboxCondition(status, string(agentsv1alpha1.SandboxConditionRestartBlocked))
	recovery.Volumes, recovery.VolumesRecorded, recovery.RetryAfter = volumes, true, nil
	if recovery.PodUID != pod.UID {
		recovery.HealthySince = nil
	}
	recovery.PodUID = pod.UID
	if recovery.HealthySince == nil {
		now := metav1.Now()
		recovery.HealthySince = &now
	}
	if recovery.RetryCount == 0 {
		return 0, nil
	}
	wait := time.Until(recovery.HealthySince.Add(core.RecoveryHealthyReset))
	if wait <= 0 {
		recovery.RetryCount = 0
		return 0, nil
	}
	return wait, nil
}
