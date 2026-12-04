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
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	agents "github.com/openkruise/agents/api/v1alpha1"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
)

func hasSessionRetention(box *agents.Sandbox) bool {
	return slices.Contains(box.Finalizers, sessionbinding.SessionRetentionFinalizer)
}

// reconcileMemberFinalizers releases empty deleting members and reports why
// bound members must retain their finalizer, regardless of affinity.
func (r *Reconciler) reconcileMemberFinalizers(ctx context.Context, parent *agents.SessionService, members []agents.Sandbox, status *agents.SessionServiceStatus) (membersUpdated, deletionsPending bool, err error) {
	blockedReason, blockedMessage := "", ""
	for i := range members {
		box := &members[i]
		if !owned(parent, box) || box.DeletionTimestamp.IsZero() || !hasSessionRetention(box) {
			continue
		}

		deletionsPending = true
		records, decodeErr := sessionbinding.Decode(box.Annotations)
		if decodeErr != nil {
			blockedReason = "InvalidSessionBindings"
			blockedMessage = fmt.Sprintf("Sandbox %s has invalid Session bindings", box.Name)
			continue
		}
		if len(records) == 0 {
			patchErr := r.releaseMemberRetention(ctx, box)
			membersUpdated = membersUpdated || patchErr == nil
			err = errors.Join(err, patchErr)
			continue
		}
		if parent.Spec.SessionPolicy.Affinity == strictAffinity {
			blockedReason = "SessionExpiryPending"
			blockedMessage = fmt.Sprintf("Sandbox %s is waiting for bound Sessions to expire", box.Name)
			continue
		}

		if blockedReason == "" {
			blockedReason = "SessionMigrationPending"
			blockedMessage = fmt.Sprintf("Sandbox %s is waiting for Session migration", box.Name)
		}
	}
	if blockedReason != "" {
		setCondition(status, parent, "ScaleDownBlocked", true, blockedReason, blockedMessage)
	}
	return membersUpdated, deletionsPending, err
}

// markDeletingMemberSessionsMoving starts migration for BestEffort members.
// Reconcile owns the affinity decision; this function only marks their records.
func (r *Reconciler) markDeletingMemberSessionsMoving(ctx context.Context, parent *agents.SessionService, members []agents.Sandbox) (changed bool, err error) {
	for i := range members {
		box := &members[i]
		if !owned(parent, box) || box.DeletionTimestamp.IsZero() || !hasSessionRetention(box) {
			continue
		}
		records, decodeErr := sessionbinding.Decode(box.Annotations)
		if decodeErr != nil {
			// Invalid bindings are reported by reconcileMemberFinalizers.
			continue
		}
		markMoving := false
		for id, record := range records {
			if record.Phase != sessionbinding.Moving {
				record.Phase = sessionbinding.Moving
				records[id] = record
				markMoving = true
			}
		}
		if markMoving {
			_, patchErr := r.patchBindings(ctx, box, records)
			changed = changed || patchErr == nil
			err = errors.Join(err, patchErr)
		}
	}
	return changed, err
}

// releaseMemberRetention removes an empty member's barrier using its observed
// resourceVersion, so a concurrent binding write wins or conflicts.
func (r *Reconciler) releaseMemberRetention(ctx context.Context, box *agents.Sandbox) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	updated := box.DeepCopy()
	controllerutil.RemoveFinalizer(updated, sessionbinding.SessionRetentionFinalizer)
	if err := r.Patch(ctx, updated, client.MergeFromWithOptions(box, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("patch member %s retention: %w", box.Name, err)
	}
	return nil
}
