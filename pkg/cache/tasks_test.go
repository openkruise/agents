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

package cache_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/cachetest"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
)

func makePausedSandbox(name string, paused corev1.ConditionStatus) *agentsv1alpha1.Sandbox {
	return &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxPaused,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionPaused),
					Status: metav1.ConditionStatus(paused),
				},
			},
		},
	}
}

func TestNewSandboxPauseTask_BoundAction(t *testing.T) {
	sbx := makePausedSandbox("sbx-pause-1", corev1.ConditionTrue)
	c, _, err := cachetest.NewTestCache(t, sbx)
	require.NoError(t, err)
	task, err := c.NewSandboxPauseTask(context.Background(), sbx)
	require.NoError(t, err)
	defer task.Release()

	assert.Equal(t, cacheutils.WaitActionPause, task.Action())

	key := cacheutils.WaitHookKey[*agentsv1alpha1.Sandbox](sbx)
	_, ok := c.GetWaitHooks().Load(key)
	assert.True(t, ok)

	// Already paused means Wait returns nil immediately and releases the hook.
	assert.NoError(t, task.Wait(100*time.Millisecond))
	_, ok = c.GetWaitHooks().Load(key)
	assert.False(t, ok)
}

func TestNewSandboxResumeTask_BoundAction(t *testing.T) {
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "sbx-resume-1"},
		Status: agentsv1alpha1.SandboxStatus{
			Phase: agentsv1alpha1.SandboxRunning,
			Conditions: []metav1.Condition{
				{
					Type:   string(agentsv1alpha1.SandboxConditionReady),
					Status: metav1.ConditionTrue,
					Reason: agentsv1alpha1.SandboxReadyReasonPodReady,
				},
			},
		},
	}
	c, _, err := cachetest.NewTestCache(t, sbx)
	require.NoError(t, err)
	task, err := c.NewSandboxResumeTask(context.Background(), sbx)
	require.NoError(t, err)
	defer task.Release()

	assert.Equal(t, cacheutils.WaitActionResume, task.Action())

	key := cacheutils.WaitHookKey[*agentsv1alpha1.Sandbox](sbx)
	_, ok := c.GetWaitHooks().Load(key)
	assert.True(t, ok)

	// Running state means Wait returns nil immediately and releases the hook.
	assert.NoError(t, task.Wait(100*time.Millisecond))
	_, ok = c.GetWaitHooks().Load(key)
	assert.False(t, ok)
}

func TestNewSandboxResumeTask_Installer(t *testing.T) {
	for _, tc := range []struct {
		resume, upgrade, wantErr string
	}{
		{agentsv1alpha1.SandboxResumeReasonReclaimAdopt, agentsv1alpha1.SandboxUpgradingReasonInstalling, ""},
		{agentsv1alpha1.SandboxResumeReasonReclaimDrift, agentsv1alpha1.SandboxUpgradingReasonPostUpgrade, ""},
		{agentsv1alpha1.SandboxResumeReasonReclaimAdopt, agentsv1alpha1.SandboxUpgradingReasonInstallingFailed, "InstallingFailed"},
		{agentsv1alpha1.SandboxResumeReasonResumePod, agentsv1alpha1.SandboxUpgradingReasonInstalling, "not resumable"},
	} {
		t.Run(tc.resume+"/"+tc.upgrade, func(t *testing.T) {
			c, cli, err := cachetest.NewTestCacheWithSandboxStatusNotifications(t)
			require.NoError(t, err)
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				sbx := makePausedSandbox("installer", corev1.ConditionTrue)
				sbx.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate, PatchVersion: "v2"}
				require.NoError(t, cli.Create(ctx, sbx))
				task, err := c.NewSandboxResumeTask(ctx, sbx.DeepCopy())
				require.NoError(t, err)
				done := make(chan error, 1)
				go func() { done <- task.Wait(time.Second) }()
				synctest.Wait()

				sbx.Status.Phase = agentsv1alpha1.SandboxUpgrading
				sbx.Status.Conditions = []metav1.Condition{
					{Type: string(agentsv1alpha1.SandboxConditionResumed), Status: metav1.ConditionTrue, Reason: tc.resume},
					{Type: string(agentsv1alpha1.SandboxConditionUpgrading), Status: metav1.ConditionFalse, Reason: tc.upgrade},
				}
				require.NoError(t, cli.Status().Update(ctx, sbx))
				synctest.Wait()
				if tc.wantErr != "" {
					require.ErrorContains(t, <-done, tc.wantErr)
					return
				}
				require.Empty(t, done, "resume must wait for the installer")
				sbx.Status.Phase = agentsv1alpha1.SandboxRunning
				sbx.Status.InstalledPatchVersion = "v2"
				sbx.Status.Conditions = []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue}}
				require.NoError(t, cli.Status().Update(ctx, sbx))
				require.NoError(t, <-done)
			})
		})
	}
}

func TestNewSandboxWaitReadyTask_BoundAction(t *testing.T) {
	tests := []struct {
		name           string
		cachedUID      types.UID
		initiallyReady bool
		wantErr        bool
	}{
		{name: "Ready fast path", cachedUID: "initial-uid", initiallyReady: true},
		{name: "Ready observed from cache for the same UID", cachedUID: "initial-uid"},
		{name: "same-name successor UID does not satisfy the wait", cachedUID: "replacement-uid", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cached := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "sbx-wait-1", UID: tt.cachedUID, Generation: 1},
				Status:     agentsv1alpha1.SandboxStatus{ObservedGeneration: 1, Phase: agentsv1alpha1.SandboxRunning, PodInfo: agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"}, Conditions: []metav1.Condition{{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxReadyReasonPodReady}}},
			}
			initial := cached.DeepCopy()
			initial.UID = "initial-uid"
			if !tt.initiallyReady {
				initial.Status = agentsv1alpha1.SandboxStatus{}
			}
			c, _, err := cachetest.NewTestCache(t, cached)
			require.NoError(t, err)
			task := c.NewSandboxWaitReadyTask(context.Background(), initial)
			assert.Equal(t, cacheutils.WaitActionWaitReady, task.Action())
			err = task.Wait(100 * time.Millisecond)
			if tt.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "UID changed")
			} else {
				require.NoError(t, err)
			}
			_, ok := c.GetWaitHooks().Load(cacheutils.WaitHookKey(initial))
			assert.False(t, ok, "the hook must be released after the wait returns")
		})
	}
}

func TestNewSandboxWaitReadyTask_StartContainerFailed_ReturnsError(t *testing.T) {
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "sbx-wait-2", Generation: 1},
		Status: agentsv1alpha1.SandboxStatus{
			ObservedGeneration: 1,
			Conditions: []metav1.Condition{
				{
					Type:    string(agentsv1alpha1.SandboxConditionReady),
					Status:  metav1.ConditionFalse,
					Reason:  agentsv1alpha1.SandboxReadyReasonStartContainerFailed,
					Message: "OCI create failed",
				},
			},
		},
	}
	c, _, err := cachetest.NewTestCache(t, sbx)
	require.NoError(t, err)
	task := c.NewSandboxWaitReadyTask(context.Background(), sbx)
	err = task.Wait(100 * time.Millisecond)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), agentsv1alpha1.SandboxReadyReasonStartContainerFailed)
}

func TestNewSandboxWaitReadyTask_Unschedulable_WaitsForTimeout(t *testing.T) {
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "sbx-wait-unschedulable", Generation: 1},
		Status: agentsv1alpha1.SandboxStatus{
			ObservedGeneration: 1,
			Conditions: []metav1.Condition{
				{
					Type:    string(agentsv1alpha1.SandboxConditionReady),
					Status:  metav1.ConditionFalse,
					Reason:  agentsv1alpha1.SandboxReadyReasonUnschedulable,
					Message: "insufficient CPU",
				},
			},
		},
	}
	c, _, err := cachetest.NewTestCache(t, sbx)
	require.NoError(t, err)
	task := c.NewSandboxWaitReadyTask(context.Background(), sbx)
	err = task.Wait(100 * time.Millisecond)
	require.Error(t, err)
	var waitErr *cacheutils.WaitNotSatisfiedError
	require.ErrorAs(t, err, &waitErr)
}

func TestNewSandboxWaitReadyTask_PodCreateFailed_ReturnsError(t *testing.T) {
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "sbx-wait-3", Generation: 1},
		Status: agentsv1alpha1.SandboxStatus{
			ObservedGeneration: 1,
			Conditions: []metav1.Condition{
				{
					Type:    string(agentsv1alpha1.SandboxConditionReady),
					Status:  metav1.ConditionFalse,
					Reason:  agentsv1alpha1.SandboxReadyReasonPodCreateFailed,
					Message: "ResourceQuotaExceeded: quota exhausted",
				},
			},
		},
	}
	c, _, err := cachetest.NewTestCache(t, sbx)
	require.NoError(t, err)
	task := c.NewSandboxWaitReadyTask(context.Background(), sbx)
	err = task.Wait(100 * time.Millisecond)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), agentsv1alpha1.SandboxReadyReasonPodCreateFailed)
	assert.Contains(t, err.Error(), "ResourceQuotaExceeded: quota exhausted")
}

func TestNewSandboxWaitReadyTask_UnsupportedResize_ReturnsError(t *testing.T) {
	sbx := &agentsv1alpha1.Sandbox{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "sbx-wait-3", Generation: 1},
		Status: agentsv1alpha1.SandboxStatus{
			ObservedGeneration: 1,
			Phase:              agentsv1alpha1.SandboxRunning,
			PodInfo:            agentsv1alpha1.PodInfo{PodIP: "10.0.0.3"},
			Conditions: []metav1.Condition{
				{
					Type:    string(agentsv1alpha1.SandboxConditionReady),
					Status:  metav1.ConditionFalse,
					Reason:  agentsv1alpha1.SandboxReadyReasonUnsupportedResize,
					Message: "in-place pod resize not supported",
				},
				{
					Type:    string(agentsv1alpha1.SandboxConditionInplaceUpdate),
					Status:  metav1.ConditionFalse,
					Reason:  agentsv1alpha1.SandboxInplaceUpdateReasonUnsupportedResize,
					Message: "in-place pod resize not supported",
					// Claim delivery ignores the condition's observed generation
					// but still checks the Sandbox status's observed generation.
					ObservedGeneration: 1,
				},
			},
		},
	}
	c, _, err := cachetest.NewTestCache(t, sbx)
	require.NoError(t, err)
	task := c.NewSandboxWaitReadyTask(context.Background(), sbx)
	require.ErrorContains(t, task.Wait(100*time.Millisecond), "sandbox startup failed (reason=UnsupportedResize): in-place pod resize not supported")
}

func TestNewSandboxWaitReadyTask_InplaceGeneration(t *testing.T) {
	for _, tt := range []struct {
		name            string
		generation      int64
		conditionStatus metav1.ConditionStatus
		reason          string
		upgrade         bool
		staleStatus     bool
		notReady        bool
		wantError       string
	}{
		// The claim path pairs a rejected in-place update with a Ready reason of the
		// same value, so the wait ends immediately with the real cause instead of timing out.
		{name: "current rejected fails fast", generation: 2, conditionStatus: metav1.ConditionFalse, reason: agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdateRejected, notReady: true, wantError: "sandbox startup failed (reason=InplaceUpdateRejected): QoS rejected"},
		{name: "previous rejected fails fast", generation: 1, conditionStatus: metav1.ConditionFalse, reason: agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdateRejected, notReady: true, wantError: "sandbox startup failed (reason=InplaceUpdateRejected): QoS rejected"},
		// A legacy Failed reason does not gate Ready, so a ready Pod stays deliverable.
		{name: "legacy failed with ready pod is deliverable", generation: 2, conditionStatus: metav1.ConditionFalse, reason: agentsv1alpha1.SandboxInplaceUpdateReasonFailed},
		{name: "previous success is deliverable", generation: 1, conditionStatus: metav1.ConditionTrue, reason: agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded},
		{name: "current update still waiting", generation: 2, conditionStatus: metav1.ConditionFalse, reason: agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdating, wantError: "timed out after"},
		{name: "current success is deliverable", generation: 2, conditionStatus: metav1.ConditionTrue, reason: agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded},
		// Both InplaceUpdateRejected and the legacy UnsupportedResize reason
		// set Ready=False, so the wait fails immediately.
		{name: "current unsupported resize fails fast", generation: 2, conditionStatus: metav1.ConditionFalse, reason: agentsv1alpha1.SandboxInplaceUpdateReasonUnsupportedResize, notReady: true, wantError: "sandbox startup failed (reason=UnsupportedResize): QoS rejected"},
		{name: "previous unsupported resize fails fast", generation: 1, conditionStatus: metav1.ConditionFalse, reason: agentsv1alpha1.SandboxInplaceUpdateReasonUnsupportedResize, notReady: true, wantError: "sandbox startup failed (reason=UnsupportedResize): QoS rejected"},
		{name: "unobserved sandbox still waits", generation: 2, conditionStatus: metav1.ConditionTrue, reason: agentsv1alpha1.SandboxInplaceUpdateReasonSucceeded, staleStatus: true, wantError: "timed out after"},
		{name: "upgrade does not bypass inplace updating", generation: 1, conditionStatus: metav1.ConditionFalse, reason: agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdating, upgrade: true, wantError: "timed out after"},
		{name: "explicit upgrade ignores old claim failure", generation: 1, conditionStatus: metav1.ConditionFalse, reason: agentsv1alpha1.SandboxInplaceUpdateReasonFailed, upgrade: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The wait gates on Sandbox readiness; the InplaceUpdate condition only
			// holds the wait while its reason is InplaceUpdating.
			sbx := &agentsv1alpha1.Sandbox{
				ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "claim-generation", Generation: 2},
				Status: agentsv1alpha1.SandboxStatus{
					ObservedGeneration: 2, Phase: agentsv1alpha1.SandboxRunning,
					PodInfo: agentsv1alpha1.PodInfo{PodIP: "10.0.0.1"},
					Conditions: []metav1.Condition{
						{Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionTrue, Reason: agentsv1alpha1.SandboxReadyReasonPodReady},
						{Type: string(agentsv1alpha1.SandboxConditionInplaceUpdate), Status: tt.conditionStatus, Reason: tt.reason, Message: "QoS rejected", ObservedGeneration: tt.generation},
					},
				},
			}
			if tt.staleStatus {
				sbx.Status.ObservedGeneration--
			}
			if tt.notReady {
				// Mirror the claim adapter, which writes Ready=False with the same
				// reason and message as the rejected in-place update.
				sbx.Status.Conditions[0] = metav1.Condition{
					Type: string(agentsv1alpha1.SandboxConditionReady), Status: metav1.ConditionFalse,
					Reason: tt.reason, Message: "QoS rejected",
				}
			}
			if tt.upgrade {
				sbx.Spec.UpgradePolicy = &agentsv1alpha1.SandboxUpgradePolicy{Type: agentsv1alpha1.SandboxUpgradePolicyInplaceUpdate}
			}
			c, _, err := cachetest.NewTestCache(t, sbx)
			require.NoError(t, err)
			task := c.NewSandboxWaitReadyTask(t.Context(), sbx)
			err = task.Wait(100 * time.Millisecond)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestNewCheckpointTask_Succeeded(t *testing.T) {
	cp := &agentsv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "cp-1"},
		Status: agentsv1alpha1.CheckpointStatus{
			Phase:        agentsv1alpha1.CheckpointSucceeded,
			CheckpointId: "ckpt-abc",
		},
	}
	c, _, err := cachetest.NewTestCache(t, cp)
	require.NoError(t, err)
	task := c.NewCheckpointTask(context.Background(), cp)
	assert.Equal(t, cacheutils.WaitActionCheckpoint, task.Action())
	assert.NoError(t, task.Wait(100*time.Millisecond))
}

func TestNewCheckpointTask_Failed_ReturnsError(t *testing.T) {
	cp := &agentsv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "cp-2"},
		Status: agentsv1alpha1.CheckpointStatus{
			Phase:   agentsv1alpha1.CheckpointFailed,
			Message: "disk full",
		},
	}
	c, _, err := cachetest.NewTestCache(t, cp)
	require.NoError(t, err)
	task := c.NewCheckpointTask(context.Background(), cp)
	err = task.Wait(100 * time.Millisecond)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "checkpoint default/cp-2 failed")
	assert.Contains(t, err.Error(), "disk full")
}

// --- PVC Task tests ---
func TestPVCUpdateFunc_MissingClaim(t *testing.T) {
	c, _, err := cachetest.NewTestCache(t)
	require.NoError(t, err)
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pvc-missing"},
	}

	got, err := c.PVCUpdateFunc(t.Context(), pvc)
	assert.True(t, apierrors.IsNotFound(err), "expected NotFound, got %v", err)
	assert.Nil(t, got)
}

func TestNewPVCTask_BoundAction(t *testing.T) {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pvc-1"},
		Spec: corev1.PersistentVolumeClaimSpec{
			VolumeName: "pv-1",
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase: corev1.ClaimBound,
		},
	}
	c, _, err := cachetest.NewTestCache(t, pvc)
	require.NoError(t, err)
	task := c.NewPVCTask(context.Background(), pvc)
	assert.Equal(t, cacheutils.WaitActionPVCBind, task.Action())
	// Already bound → satisfied fast path.
	assert.NoError(t, task.Wait(100*time.Millisecond))
}

func TestNewPVCTask_PendingTimeout(t *testing.T) {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pvc-pending"},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase: corev1.ClaimPending,
		},
	}
	c, _, err := cachetest.NewTestCache(t, pvc)
	require.NoError(t, err)
	task := c.NewPVCTask(context.Background(), pvc)
	err = task.Wait(100 * time.Millisecond)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "timed out after 100ms")
}

func TestNewPVCTask_LostPhase_ReturnsError(t *testing.T) {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pvc-lost"},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase: corev1.ClaimLost,
		},
	}
	c, _, err := cachetest.NewTestCache(t, pvc)
	require.NoError(t, err)
	task := c.NewPVCTask(context.Background(), pvc)
	err = task.Wait(100 * time.Millisecond)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "is in Lost phase")
}

func TestNewPVCTask_BoundWithoutVolumeName_NotSatisfied(t *testing.T) {
	// Bound phase but no VolumeName — should not be considered satisfied
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pvc-bound-no-vol"},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase: corev1.ClaimBound,
		},
	}
	c, _, err := cachetest.NewTestCache(t, pvc)
	require.NoError(t, err)
	task := c.NewPVCTask(context.Background(), pvc)
	err = task.Wait(100 * time.Millisecond)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "timed out after 100ms")
}
