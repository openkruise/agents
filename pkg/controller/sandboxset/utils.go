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

package sandboxset

import (
	"context"
	"maps"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agentsv1alpha1 "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

var (
	scaleUpExpectation               = expectations.NewScaleExpectations()
	scaleDownExpectation             = expectations.NewScaleExpectations()
	retryAfterForceDeleteExpectation = 3 * time.Second
)

// GetControllerKey return key of CloneSet.
func GetControllerKey(sbs *agentsv1alpha1.SandboxSet) string {
	return types.NamespacedName{Namespace: sbs.Namespace, Name: sbs.Name}.String()
}

type GroupedSandboxes struct {
	Creating  []*agentsv1alpha1.Sandbox // Sandboxes being created or initialized
	Available []*agentsv1alpha1.Sandbox // Initialized but not yet claimed Sandboxes
	Used      []*agentsv1alpha1.Sandbox // Sandboxes claimed by client agents
	Dead      []*agentsv1alpha1.Sandbox // Sandboxes should be deleted
}

// initStatusResult bundles the output of initNewStatus to avoid excessive return values.
type initStatusResult struct {
	status         *agentsv1alpha1.SandboxSetStatus
	legacyRevision string
}

func (r *Reconciler) initNewStatus(ctx context.Context, ss *agentsv1alpha1.SandboxSet) (*initStatusResult, error) {
	newStatus := ss.Status.DeepCopy()
	hash, name, err := r.ensureTemplateRevision(ctx, ss)
	if err != nil {
		return nil, err
	}
	newStatus.UpdateRevision = hash
	newStatus.ObservedGeneration = ss.Generation
	newStatus.CurrentRevision = name

	// Compute legacy hash for backward compatibility with sandboxes created
	// before the hash algorithm was changed. Errors are non-fatal: if legacy
	// hash cannot be computed, we simply skip the fallback comparison.
	legacyHash, err := r.computeLegacyRevisionHash(ctx, ss)
	if err != nil {
		klog.ErrorS(err, "Failed to compute legacy revision hash")
	}

	return &initStatusResult{
		status:         newStatus,
		legacyRevision: legacyHash,
	}, nil
}

func calculateSandboxSetStatusFromGroup(ctx context.Context, newStatus *agentsv1alpha1.SandboxSetStatus, groups GroupedSandboxes, dirtyScaleUp map[expectations.ScaleAction][]string) {
	log := logf.FromContext(ctx)
	newStatus.AvailableReplicas = int32(len(groups.Available))                                                                      // #nosec G115 -- K8s object count
	newStatus.Replicas = int32(len(groups.Creating)) + int32(len(groups.Available)) + int32(len(dirtyScaleUp[expectations.Create])) // #nosec G115 -- K8s object count
	log.Info("new status calculated", "replicas", newStatus.Replicas, "available", newStatus.AvailableReplicas,
		"creating", len(groups.Creating), "dirtyCreating", len(dirtyScaleUp[expectations.Create]))
}

// addUnlistedCreates adds to the dirty creates every create that was pending
// before the list but is neither listed nor still dirty, so the replicas count
// each sandbox exactly once. Such a create was observed by the event handler
// after the list, so it also returns the added names: when there are any, the
// listed groups are incomplete.
func addUnlistedCreates(dirty map[expectations.ScaleAction][]string, pending sets.String, groups GroupedSandboxes) (map[expectations.ScaleAction][]string, []string) {
	if pending.Len() == 0 {
		return dirty, nil
	}
	known := sets.New(dirty[expectations.Create]...)
	for _, group := range [][]*agentsv1alpha1.Sandbox{groups.Creating, groups.Available, groups.Used, groups.Dead} {
		for _, sbx := range group {
			known.Insert(sbx.Name)
		}
	}
	var missed []string
	for _, name := range pending.List() {
		if !known.Has(name) {
			missed = append(missed, name)
		}
	}
	if len(missed) == 0 {
		return dirty, nil
	}
	out := maps.Clone(dirty)
	if out == nil {
		out = map[expectations.ScaleAction][]string{}
	}
	out[expectations.Create] = append(slices.Clone(dirty[expectations.Create]), missed...)
	return out, missed
}

// scaleExpectationSatisfied logic:
// 1. if scaleUpExpectation is not satisfied, both scaling up and scaling down are forbidden
// 2. if scaleDownExpectation is not satisfied, scaling up is allowed and scaling down is forbidden
func scaleExpectationSatisfied(ctx context.Context, scaleExpectation expectations.ScaleExpectations, key string) (
	ok bool, dirty map[expectations.ScaleAction][]string, requeueAfter time.Duration) {
	log := logf.FromContext(ctx)
	satisfied, unsatisfiedDuration, dirty := scaleExpectation.SatisfiedExpectations(key)
	if satisfied {
		return true, dirty, 0
	}

	if unsatisfiedDuration > expectations.ExpectationTimeout {
		scaleExpectation.DeleteExpectations(key)
		log.Error(nil, "expectation unsatisfied overtime, force delete the timeout expectation", "requeueAfter", retryAfterForceDeleteExpectation)
		return false, dirty, retryAfterForceDeleteExpectation
	}

	requeueAfter = expectations.ExpectationTimeout - unsatisfiedDuration
	log.Info("expectations not satisfied",
		"createDirty", len(dirty[expectations.Create]), "deleteDirty", len(dirty[expectations.Delete]), "requeueAfter", requeueAfter)
	return false, dirty, requeueAfter
}
