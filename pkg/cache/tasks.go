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

package cache

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/cache/controllers"
	cacheutils "github.com/openkruise/agents/pkg/cache/utils"
	"github.com/openkruise/agents/pkg/sandboxobservation"
	"github.com/openkruise/agents/pkg/sandboxstate"
	"github.com/openkruise/agents/pkg/utils"
)

func (c *Cache) SandboxUpdateFunc(ctx context.Context, sbx *agentsv1alpha1.Sandbox) (*agentsv1alpha1.Sandbox, error) {
	key := types.NamespacedName{Namespace: sbx.Namespace, Name: sbx.Name}
	got := &agentsv1alpha1.Sandbox{}
	if err := utils.GetFromInformerOrApiServer(ctx, got, key, c.client, c.reader); err != nil {
		return nil, err
	}
	return got, nil
}

func (c *Cache) CheckpointUpdateFunc(ctx context.Context, cp *agentsv1alpha1.Checkpoint) (*agentsv1alpha1.Checkpoint, error) {
	key := types.NamespacedName{Namespace: cp.Namespace, Name: cp.Name}
	got := &agentsv1alpha1.Checkpoint{}
	if err := utils.GetFromInformerOrApiServer(ctx, got, key, c.client, c.reader); err != nil {
		return nil, err
	}
	return got, nil
}

func (c *Cache) PVCUpdateFunc(ctx context.Context, pvc *corev1.PersistentVolumeClaim) (*corev1.PersistentVolumeClaim, error) {
	key := types.NamespacedName{Namespace: pvc.Namespace, Name: pvc.Name}
	got := &corev1.PersistentVolumeClaim{}
	if err := utils.GetFromInformerOrApiServer(ctx, got, key, c.client, c.reader); err != nil {
		return nil, err
	}
	return got, nil
}

// --- Factories --------------------------------------------------------------

// NewSandboxPauseTask builds a pre-acquired WaitTask that succeeds when the
// sandbox reports status.conditions[type=Paused].status == True.
//
// Pause is pre-acquired because it protects the caller-side spec.paused
// mutation from racing with an opposite Resume wait. WaitReady and Checkpoint
// stay lazy because they do not protect caller-side target-state mutation.
func (c *Cache) NewSandboxPauseTask(ctx context.Context, sbx *agentsv1alpha1.Sandbox) (*cacheutils.WaitTask[*agentsv1alpha1.Sandbox], error) {
	check := func(s *agentsv1alpha1.Sandbox) (bool, error) {
		if pausable, reason := utils.IsSandboxPausable(s); !pausable {
			return false, &SandboxPauseConflictError{
				Sandbox: types.NamespacedName{Namespace: s.Namespace, Name: s.Name},
				Reason:  reason,
			}
		}
		cond := sandboxobservation.Condition(&s.Status, string(agentsv1alpha1.SandboxConditionPaused))
		if cond == nil {
			return false, nil
		}
		return cond.Status == metav1.ConditionTrue, nil
	}
	return cacheutils.NewAcquiredWaitTask[*agentsv1alpha1.Sandbox](
		ctx, c.waitHooks, cacheutils.WaitActionPause, sbx, c.SandboxUpdateFunc, check,
	)
}

// A direct Reclaim can finish runtime initialization before an outstanding
// installer patch. Only an existing resume wait may follow that upgrade.
func reclaimInstallerRunning(s *agentsv1alpha1.Sandbox) bool {
	policy := s.Spec.UpgradePolicy
	if s.Status.Phase != agentsv1alpha1.SandboxUpgrading || s.Spec.Paused ||
		policy == nil || policy.Type != agentsv1alpha1.SandboxUpgradePolicyInstallerUpdate {
		return false
	}
	resumed := sandboxobservation.Condition(&s.Status, string(agentsv1alpha1.SandboxConditionResumed))
	if resumed == nil || resumed.Status != metav1.ConditionTrue ||
		(resumed.Reason != agentsv1alpha1.SandboxResumeReasonReclaimAdopt && resumed.Reason != agentsv1alpha1.SandboxResumeReasonReclaimDrift) {
		return false
	}
	state, _ := utils.GetSandboxState(s)
	return state != sandboxstate.Dead && state != sandboxstate.Expired
}

// NewSandboxResumeTask builds a pre-acquired WaitTask that succeeds when the
// sandbox Ready condition is True.
//
// Resume is pre-acquired because it protects the caller-side spec.paused
// mutation from racing with an opposite Pause wait. WaitReady and Checkpoint
// stay lazy because they do not protect caller-side target-state mutation.
func (c *Cache) NewSandboxResumeTask(ctx context.Context, sbx *agentsv1alpha1.Sandbox) (*cacheutils.WaitTask[*agentsv1alpha1.Sandbox], error) {
	check := func(s *agentsv1alpha1.Sandbox) (bool, error) {
		if reclaimInstallerRunning(s) {
			upgrade := sandboxobservation.Condition(&s.Status, string(agentsv1alpha1.SandboxConditionUpgrading))
			if upgrade != nil {
				switch upgrade.Reason {
				case agentsv1alpha1.SandboxUpgradingReasonPreUpgradeFailed,
					agentsv1alpha1.SandboxUpgradingReasonInstallingFailed,
					agentsv1alpha1.SandboxUpgradingReasonPostUpgradeFailed:
					return false, fmt.Errorf("sandbox %s/%s installer upgrade failed: %s", s.Namespace, s.Name, upgrade.Reason)
				}
			}
			return false, nil
		}
		if resumable, reason := utils.IsSandboxResumable(s); !resumable {
			return false, fmt.Errorf("sandbox %s/%s is not resumable, reason: %s", s.Namespace, s.Name, reason)
		}
		return sandboxobservation.Ready(s), nil
	}
	return cacheutils.NewAcquiredWaitTask[*agentsv1alpha1.Sandbox](
		ctx, c.waitHooks, cacheutils.WaitActionResume, sbx, c.SandboxUpdateFunc, check,
	)
}

// readFromCache permits a miss only while waiting for the first observation.
func readFromCache[T client.Object](c *Cache, newObject func() T) cacheutils.UpdateFunc[T] {
	return func(ctx context.Context, target T) (T, error) {
		obj := newObject()
		err := c.client.Get(ctx, client.ObjectKeyFromObject(target), obj)
		if apierrors.IsNotFound(err) && target.GetUID() == "" {
			return target, nil
		}
		return obj, err
	}
}

// getVisible closes the informer registration race with WaitTask's first read.
// A final cache Get preserves NotFound when the short visibility window expires.
func getVisible[T client.Object](ctx context.Context, c *Cache, key client.ObjectKey, action cacheutils.WaitAction, newObject func() T) (T, error) {
	obj := newObject()
	if err := c.client.Get(ctx, key, obj); !apierrors.IsNotFound(err) {
		return obj, cmp.Or(ctx.Err(), err)
	}
	obj.SetNamespace(key.Namespace)
	obj.SetName(key.Name)
	task := cacheutils.NewWaitTask(ctx, c.waitHooks, action, obj, readFromCache(c, newObject),
		func(observed T) (bool, error) { return observed.GetResourceVersion() != "", nil })
	got, err := task.WaitForObject(obj, 750*time.Millisecond)
	if errors.Is(err, cacheutils.ErrWaitNotSatisfied) && ctx.Err() == nil {
		got = obj
		err = c.client.Get(ctx, key, got)
	}
	return got, cmp.Or(ctx.Err(), err)
}

func (c *Cache) GetVisibleSandboxTemplate(ctx context.Context, key client.ObjectKey) (*agentsv1alpha1.SandboxTemplate, error) {
	return getVisible(ctx, c, key, cacheutils.WaitActionTemplate, controllers.NewSandboxTemplate)
}

func (c *Cache) GetVisibleCheckpoint(ctx context.Context, key client.ObjectKey) (*agentsv1alpha1.Checkpoint, error) {
	return getVisible(ctx, c, key, cacheutils.WaitActionCheckpoint, controllers.NewCheckpoint)
}

func (c *Cache) NewSandboxWaitReadyTask(ctx context.Context, sbx *agentsv1alpha1.Sandbox) *cacheutils.WaitTask[*agentsv1alpha1.Sandbox] {
	return cacheutils.NewWaitTask(ctx, c.waitHooks, cacheutils.WaitActionWaitReady, sbx, c.SandboxUpdateFunc, sandboxReady)
}

func (c *Cache) NewBuildSandboxReadyTask(ctx context.Context, sbx *agentsv1alpha1.Sandbox) *cacheutils.WaitTask[*agentsv1alpha1.Sandbox] {
	return cacheutils.NewWaitTask(ctx, c.waitHooks, cacheutils.WaitActionWaitReady, sbx, readFromCache(c, controllers.NewSandbox), sandboxReady)
}

func sandboxReady(s *agentsv1alpha1.Sandbox) (bool, error) {
	if s.Status.ObservedGeneration != s.Generation {
		return false, nil
	}
	// Only definitive failures end the wait, including a terminal claim-time
	// in-place update failure. An Unschedulable reason is transient for this
	// wait: the scheduler retries the same pod, so it can clear (e.g. once an
	// unbound PVC binds) and the wait should observe recovery instead of
	// aborting and forcing a full sandbox recreation.
	readyCond := sandboxobservation.Condition(&s.Status, string(agentsv1alpha1.SandboxConditionReady))
	if readyCond != nil && utils.IsSandboxDefinitiveStartupFailureReason(readyCond.Reason) {
		return false, fmt.Errorf("sandbox startup failed (reason=%s): %s", readyCond.Reason, readyCond.Message)
	}
	inplaceCond := sandboxobservation.Condition(&s.Status, string(agentsv1alpha1.SandboxConditionInplaceUpdate))
	if inplaceCond != nil && inplaceCond.Reason == agentsv1alpha1.SandboxInplaceUpdateReasonInplaceUpdating {
		return false, nil
	}
	state, _ := utils.GetSandboxState(s)
	return state == sandboxstate.Running && s.Status.PodInfo.PodIP != "", nil
}

// NewCheckpointTask builds a WaitTask that succeeds when the checkpoint's
// Status.Phase transitions to CheckpointSucceeded; returns error on Terminating / Failed.
func (c *Cache) NewCheckpointTask(ctx context.Context, cp *agentsv1alpha1.Checkpoint) *cacheutils.WaitTask[*agentsv1alpha1.Checkpoint] {
	check := func(cp *agentsv1alpha1.Checkpoint) (bool, error) {
		switch cp.Status.Phase {
		case agentsv1alpha1.CheckpointTerminating, agentsv1alpha1.CheckpointFailed:
			return false, fmt.Errorf("checkpoint %s/%s failed: %s", cp.Namespace, cp.Name, cp.Status.Message)
		case agentsv1alpha1.CheckpointSucceeded:
			if cp.Status.CheckpointId == "" {
				return false, fmt.Errorf("checkpoint %s/%s has no checkpoint id", cp.Namespace, cp.Name)
			}
			return true, nil
		default:
			return false, nil
		}
	}
	return cacheutils.NewWaitTask[*agentsv1alpha1.Checkpoint](
		ctx, c.waitHooks, cacheutils.WaitActionCheckpoint, cp, c.CheckpointUpdateFunc, check,
	)
}

// NewPVCTask builds a WaitTask that succeeds when the PVC's Status.Phase transitions to Bound.
// If the PVC fails to bind, it checks PVC Conditions for common failure reasons.
// When no explicit failure condition is found, it relies on timeout to determine failure.
func (c *Cache) NewPVCTask(ctx context.Context, pvc *corev1.PersistentVolumeClaim) *cacheutils.WaitTask[*corev1.PersistentVolumeClaim] {
	check := func(pvc *corev1.PersistentVolumeClaim) (bool, error) {
		// PVC must be bound AND have a VolumeName (PV name) assigned
		if pvc.Status.Phase == corev1.ClaimBound && pvc.Spec.VolumeName != "" {
			return true, nil
		}

		// PVC is lost — fail fast with a meaningful error
		if pvc.Status.Phase == corev1.ClaimLost {
			return false, fmt.Errorf("PVC %s is in Lost phase", pvc.Name)
		}
		return false, nil
	}
	return cacheutils.NewWaitTask[*corev1.PersistentVolumeClaim](
		ctx, c.waitHooks, cacheutils.WaitActionPVCBind, pvc, c.PVCUpdateFunc, check,
	)
}
