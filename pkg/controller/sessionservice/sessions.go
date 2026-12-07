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
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agents "github.com/openkruise/agents/api/v1alpha1"
	"github.com/openkruise/agents/pkg/sandboxstate"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
)

// reconcileSessions owns binding maintenance and retirement completion. It runs
// independently of replica expectations so retained deleting members can progress
// while replacements are being created or observed.
func (r *Reconciler) reconcileSessions(ctx context.Context, parent *agents.SessionService, members []agents.Sandbox, status *agents.SessionServiceStatus) (after time.Duration, err error) {
	after, err = r.expireBindings(ctx, parent, members, time.Now())
	duplicatesPending, duplicateErr := r.reconcileDuplicateBindings(ctx, parent, members)
	err = errors.Join(err, duplicateErr)
	// Duplicate repair uses private views: observe them before migrating, while
	// independent empty members can still finish retirement with UID/RV guards.
	if !duplicatesPending && parent.Spec.SessionPolicy.Affinity == bestEffortAffinity {
		marked, markErr := r.markRetiringMemberSessionsMoving(ctx, parent, members)
		migrationChanged, hasMovingBindings, migrationErr := r.reconcileRebindings(ctx, parent, members)
		err = errors.Join(err, markErr, migrationErr)
		if marked || migrationChanged {
			after = minRequeueAfter(after, fastObservationDelay)
		} else if hasMovingBindings {
			after = minRequeueAfter(after, slowObservationDelay)
		}
	}
	finished, finishErr := r.finishRetiringMembers(ctx, parent, members, status)
	err = errors.Join(err, finishErr)
	if err != nil {
		setDrainBlocked(status, parent, "DrainFailed", err.Error())
	}
	if finished || duplicatesPending {
		after = minRequeueAfter(after, fastObservationDelay)
	}
	// Strict waits for its exact expiry deadline or an explicit binding release;
	// it does not poll simply because a member is draining.
	return after, err
}

// expireBindings cleans each owned member and returns the next future expiry.
// The caller supplies a private snapshot, advanced with successful API responses.
func (r *Reconciler) expireBindings(ctx context.Context, parent *agents.SessionService, snapshot []agents.Sandbox, now time.Time) (next time.Duration, err error) {
	lifetime := parent.Spec.SessionPolicy.ExpireAfterCreation
	if lifetime == "" {
		return 0, nil
	}
	for i := range snapshot {
		if ctx.Err() != nil {
			return next, errors.Join(err, ctx.Err())
		}
		box := &snapshot[i]
		if !owned(parent, box) {
			continue
		}
		records, decodeErr := sessionbinding.Decode(box.Annotations)
		if decodeErr != nil {
			logf.FromContext(ctx).Info("Skipping member with invalid Session bindings", "sandbox", client.ObjectKeyFromObject(box), "error", decodeErr)
			continue
		}
		remaining := maps.Clone(records)
		for id, record := range records {
			deadline, expiryErr := sessionbinding.ExpiresAt(record, lifetime)
			if expiryErr != nil {
				return next, errors.Join(err, expiryErr)
			}
			if !now.Before(deadline) {
				delete(remaining, id)
				continue
			}
			if wait := deadline.Sub(now); next == 0 || wait < next {
				next = wait
			}
		}
		if len(remaining) == len(records) {
			continue
		}
		updated, patchErr := r.patchBindings(ctx, box, remaining)
		if patchErr != nil {
			err = errors.Join(err, patchErr)
			continue
		}
		*box = *updated
	}
	return next, err
}

// reconcileDuplicateBindings also repairs late target writes after the Moving
// source is gone. Prefer effective members, then Ready members, then the lowest
// UID. Even when every copy is unavailable, retain one binding without migrating.
func (r *Reconciler) reconcileDuplicateBindings(ctx context.Context, parent *agents.SessionService, snapshot []agents.Sandbox) (pending bool, err error) {
	observed, _ := collectBindingMigrations(ctx, parent, snapshot)
	active := make(map[string][]*agents.Sandbox)
	for box, records := range observed {
		for id, record := range records {
			if record.Phase == "" {
				active[id] = append(active[id], box)
			}
		}
	}
	var ids []string
	for id, members := range active {
		if len(members) > 1 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return false, nil
	}
	// Keep the normal path read-only. Only duplicate participants need Sandbox
	// copies; Decode already produced private binding maps. Reuse each copy
	// across Session IDs so successive repairs share the updated resourceVersion.
	copies := make(map[*agents.Sandbox]*agents.Sandbox)
	view := make(map[*agents.Sandbox]sessionbinding.Bindings)
	for _, id := range ids {
		for i, box := range active[id] {
			copy := copies[box]
			if copy == nil {
				copy = box.DeepCopy()
				copies[box] = copy
				view[copy] = observed[box]
			}
			active[id][i] = copy
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		members := active[id]
		if parent.Spec.SessionPolicy.Affinity == strictAffinity && slices.ContainsFunc(members, func(box *agents.Sandbox) bool {
			return isRetiring(box) && hasSessionRetention(box)
		}) {
			// Strict retirement keeps its binding until expiry or invalidation.
			continue
		}
		sort.Slice(members, func(i, j int) bool {
			iEffective, jEffective := effectiveMember(parent, members[i]), effectiveMember(parent, members[j])
			if iEffective != jEffective {
				return iEffective
			}
			iReady, jReady := readyMember(members[i]), readyMember(members[j])
			if iReady != jReady {
				return iReady
			}
			return members[i].UID < members[j].UID
		})
		winner := members[0]
		wasEffective, wasReady := effectiveMember(parent, winner), readyMember(winner)
		pending = true
		if _, err := r.patchBindingView(ctx, view, winner, view[winner]); err != nil {
			return true, err
		}
		// If confirmation exposes a lower priority, reselect from a fresh snapshot.
		if wasEffective && !effectiveMember(parent, winner) || wasReady && !readyMember(winner) {
			continue
		}
		for _, loser := range members[1:] {
			remaining := maps.Clone(view[loser])
			delete(remaining, id)
			if _, err := r.patchBindingView(ctx, view, loser, remaining); err != nil {
				return true, err
			}
		}
	}
	return pending, nil
}

// markRetiringMemberSessionsMoving handles draining and already-deleting sources.
// Strict never enters Moving; it keeps the original binding until expiry/release.
// CreatedAt and any recorded target survive this phase transition.
func (r *Reconciler) markRetiringMemberSessionsMoving(ctx context.Context, parent *agents.SessionService, members []agents.Sandbox) (changed bool, err error) {
	for i := range members {
		box := &members[i]
		if !owned(parent, box) || !isRetiring(box) {
			continue
		}
		records, decodeErr := sessionbinding.Decode(box.Annotations)
		if decodeErr != nil {
			// Invalid bindings are reported by finishRetiringMembers.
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
			updated, patchErr := r.patchBindings(ctx, box, records)
			if patchErr == nil {
				*box = *updated
			}
			changed = changed || patchErr == nil
			err = errors.Join(err, patchErr)
		}
	}
	return changed, err
}

// reconcileRebindings makes the source Moving record a durable migration journal.
// Draining BestEffort members and existing Moving records use the same journal.
// The elected controller persists its target before writing that target, then
// removes the source only after confirming the target.
// Each source advances its tasks as far as successful API responses allow;
// leader handoff resumes from CRs, not local state. UID/RV patches make retries
// conditional and idempotent, but are not a cross-object transaction or fencing
// against arbitrary old-leader work.
// Recorded targets are preferred recovery hints; duplicate Active copies from
// late writes are repaired on subsequent observations.
// hasMovingBindings describes the input snapshot, even if this pass completes migration.
func (r *Reconciler) reconcileRebindings(ctx context.Context, parent *agents.SessionService, snapshot []agents.Sandbox) (changed, hasMovingBindings bool, err error) {
	bindings, sources := collectBindingMigrations(ctx, parent, snapshot)
	if len(sources) == 0 {
		return false, false, nil
	}
	// Each source owns a private view. Successful API responses advance that view;
	// concurrent workers sharing a target instead conflict on its captured RV.
	const concurrency = 10
	workers := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, original := range sources {
		select {
		case workers <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return changed, true, errors.Join(err, ctx.Err())
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-workers }()
			taskChanged, taskErr := r.reconcileSourceBindings(ctx, parent, original, bindings)
			mu.Lock()
			changed = changed || taskChanged
			err = errors.Join(err, taskErr)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return changed, true, err
}

// finishRetiringMembers is the sole owner of planned DELETE and retention
// release: draining + empty bindings -> conditional DELETE; deleting + empty
// bindings -> release finalizer. A manual DELETE may already have removed the
// Pod; its finalizer preserves the CR and binding journal, not the workload.
func (r *Reconciler) finishRetiringMembers(ctx context.Context, parent *agents.SessionService, members []agents.Sandbox, status *agents.SessionServiceStatus) (changed bool, err error) {
	blockedReason, blockedMessage := "", ""
	for i := range members {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return changed, errors.Join(err, ctxErr)
		}
		box := &members[i]
		if !owned(parent, box) || !isRetiring(box) {
			continue
		}
		records, decodeErr := sessionbinding.Decode(box.Annotations)
		if decodeErr != nil {
			err = errors.Join(err, fmt.Errorf("decode retiring member %s bindings: %w", box.Name, decodeErr))
			continue
		}
		if len(records) != 0 {
			if parent.Spec.SessionPolicy.Affinity == strictAffinity {
				blockedReason = "SessionExpiryPending"
				blockedMessage = fmt.Sprintf("Sandbox %s is waiting for bound Sessions to expire or be released", box.Name)
			} else if blockedReason == "" {
				blockedReason = "SessionMigrationPending"
				blockedMessage = fmt.Sprintf("Sandbox %s is waiting for Session migration", box.Name)
			}
			continue
		}
		var memberErr error
		if box.DeletionTimestamp.IsZero() {
			memberErr = r.deleteMember(ctx, parent, box)
		} else if hasSessionRetention(box) {
			memberErr = r.releaseMemberRetention(ctx, box)
		} else {
			continue
		}
		changed = changed || memberErr == nil
		err = errors.Join(err, client.IgnoreNotFound(memberErr))
	}
	if blockedReason != "" {
		setDrainBlocked(status, parent, blockedReason, blockedMessage)
	} else if err == nil {
		meta.RemoveStatusCondition(&status.Conditions, "DrainBlocked")
	}
	return changed, err
}

// isRetiring unifies the Session cleanup entrances, not update capacity: an
// undeleted draining member still occupies a slot; deletionTimestamp releases it.
func isRetiring(box *agents.Sandbox) bool {
	return !box.DeletionTimestamp.IsZero() || box.Annotations[sessionbinding.StateAnnotation] == stateDraining
}

func hasSessionRetention(box *agents.Sandbox) bool {
	return slices.Contains(box.Finalizers, sessionbinding.SessionRetentionFinalizer)
}

func setDrainBlocked(status *agents.SessionServiceStatus, parent *agents.SessionService, reason, message string) {
	next := metav1.Condition{
		Type:               "DrainBlocked",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: parent.Generation,
		Reason:             reason,
		Message:            message,
	}
	meta.SetStatusCondition(&status.Conditions, next)
}

// deleteMember is called only after observing empty bindings. UID/RV conditions
// prevent a concurrent binding change or object replacement from being deleted.
// Pod request draining belongs to preStop/terminationGracePeriodSeconds.
func (r *Reconciler) deleteMember(ctx context.Context, parent *agents.SessionService, sbx *agents.Sandbox) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	uid, rv := sbx.UID, sbx.ResourceVersion
	key := expectationKey(parent)
	r.Expectations.ExpectScale(key, expectations.Delete, sbx.Name)
	if err := r.Delete(ctx, sbx, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
		r.Expectations.ObserveScale(key, expectations.Delete, sbx.Name)
		return fmt.Errorf("delete SessionService member %s: %w", sbx.Name, err)
	}
	return nil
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

func collectBindingMigrations(ctx context.Context, parent *agents.SessionService, snapshot []agents.Sandbox) (map[*agents.Sandbox]sessionbinding.Bindings, []*agents.Sandbox) {
	bindings := make(map[*agents.Sandbox]sessionbinding.Bindings)
	var sources []*agents.Sandbox
	for i := range snapshot {
		box := &snapshot[i]
		if !owned(parent, box) {
			continue
		}
		records, e := sessionbinding.Decode(box.Annotations)
		if e != nil {
			logf.FromContext(ctx).Info("Skipping member with invalid Session bindings", "sandbox", client.ObjectKeyFromObject(box), "error", e)
			continue
		}
		bindings[box] = records
		for _, record := range records {
			if record.Phase == sessionbinding.Moving {
				sources = append(sources, box)
				break
			}
		}
	}
	return bindings, sources
}

// reconcileSourceBindings advances sessions in order using a private member view.
func (r *Reconciler) reconcileSourceBindings(ctx context.Context, parent *agents.SessionService, original *agents.Sandbox, bindings map[*agents.Sandbox]sessionbinding.Bindings) (changed bool, err error) {
	view := make(map[*agents.Sandbox]sessionbinding.Bindings, len(bindings))
	var source *agents.Sandbox
	for box, records := range bindings {
		copy := box.DeepCopy()
		view[copy] = maps.Clone(records)
		if box == original {
			source = copy
		}
	}
	ids := make([]string, 0, len(view[source]))
	for id, record := range view[source] {
		if record.Phase == sessionbinding.Moving {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		migration := bindingMigration{
			reconciler: r, parent: parent, source: source,
			id: id, record: view[source][id], bindings: view,
		}
		taskErr := migration.reconcile(ctx)
		changed = changed || migration.changed
		// A failed decision needs a new informer snapshot for this source.
		// Independent source workers continue, including on RV conflicts.
		if taskErr != nil {
			return changed, taskErr
		}
		if migration.sourceGone {
			// Remaining sessions cannot be recovered from a deleted source.
			return changed, nil
		}
	}
	return changed, nil
}

// bindingMigration owns one session's progress within its source worker's view.
type bindingMigration struct {
	reconciler      *Reconciler
	parent          *agents.SessionService
	source, target  *agents.Sandbox
	id              string
	record          sessionbinding.Record
	bindings        map[*agents.Sandbox]sessionbinding.Bindings
	changed         bool
	sourceConfirmed bool
	sourceGone      bool
}

func (m *bindingMigration) reconcile(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, err := sessionbinding.ExpiresAt(m.record, m.parent.Spec.SessionPolicy.ExpireAfterCreation)
	if err != nil {
		return err
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		return nil
	}
	if err := m.ensureTargetRecorded(ctx); err != nil {
		return err
	}
	// No eligible destination is visible; retain the current hint and wait.
	if m.target == nil {
		return nil
	}
	active, err := m.ensureTargetActive(ctx)
	if err != nil || !active {
		return err
	}
	return m.cleanupSource(ctx)
}

func (m *bindingMigration) ensureTargetRecorded(ctx context.Context) error {
	var preferred, active *agents.Sandbox
	canonical := m.source
	for box, records := range m.bindings {
		if box == m.source {
			continue
		}
		if string(box.UID) == m.record.TargetSandboxUID {
			preferred = box
		}
		if other, exists := records[m.id]; exists {
			if other.Phase == sessionbinding.Moving {
				// Duplicate Active copies can independently become Moving through
				// partial Gateway observations. Only the lowest-UID source advances
				// while no Active destination exists; retain the other journals.
				if box.UID < canonical.UID {
					canonical = box
				}
				continue
			}
			if !effectiveMember(m.parent, box) {
				continue
			}
			if active != nil {
				return fmt.Errorf("SessionBindingConflict: session %s has conflicting bindings", m.id)
			}
			active = box
		}
	}
	if active == nil && canonical != m.source {
		return nil
	}
	if active != nil {
		// Adopt an observed Active copy before creating another, even if a
		// previous target hint points elsewhere or this member is no longer Ready.
		m.target = active
	} else if preferred != nil && m.canAcceptBinding(preferred) {
		m.target = preferred
	} else {
		var candidates []*agents.Sandbox
		for box := range m.bindings {
			if box != m.source && m.canAcceptBinding(box) {
				candidates = append(candidates, box)
			}
		}
		sort.Slice(candidates, func(i, j int) bool {
			if len(m.bindings[candidates[i]]) != len(m.bindings[candidates[j]]) {
				return len(m.bindings[candidates[i]]) < len(m.bindings[candidates[j]])
			}
			return candidates[i].UID < candidates[j].UID
		})
		if len(candidates) == 0 {
			return nil
		}
		m.target = candidates[0]
	}
	if string(m.target.UID) == m.record.TargetSandboxUID {
		return nil
	}
	// This is a recovery preference, not an exclusive reservation. A late old
	// target write can temporarily duplicate Active bindings; repair converges it.
	m.record.TargetSandboxUID = string(m.target.UID)
	next := maps.Clone(m.bindings[m.source])
	next[m.id] = m.record
	return m.patchAndObserve(ctx, m.source, next)
}

func (m *bindingMigration) ensureTargetActive(ctx context.Context) (bool, error) {
	// Selection already checked this private target snapshot. The UID/RV PATCH
	// confirms it against concurrent changes before source cleanup.
	if _, exists := m.bindings[m.target][m.id]; exists {
		// Confirm the observed target against the API with the same UID/RV before
		// removing its source, regardless of the target's current readiness.
		// A durable Active binding completes migration even if traffic is unavailable.
		// No APIReader or uncached business Get is used.
		if err := m.patchAndObserve(ctx, m.target, m.bindings[m.target]); err != nil {
			return false, err
		}
		return effectiveMember(m.parent, m.target), nil
	}
	next := maps.Clone(m.bindings[m.target])
	next[m.id] = sessionbinding.Record{CreatedAt: m.record.CreatedAt}
	// Resume the persisted destination after restart or leader handoff.
	// Success changes the target RV, rejecting older writes to that snapshot.
	// Conflict may mean a previous write succeeded; observe again rather than
	// selecting another target. Unknown outcomes likewise retain the intent.
	if !m.sourceConfirmed {
		if err := m.patchAndObserve(ctx, m.source, m.bindings[m.source]); err != nil {
			return false, err
		}
	}
	if err := m.patchAndObserve(ctx, m.target, next); err != nil {
		return false, err
	}
	return effectiveMember(m.parent, m.target), nil
}

func (m *bindingMigration) cleanupSource(ctx context.Context) error {
	remaining := maps.Clone(m.bindings[m.source])
	delete(remaining, m.id)
	err := m.patchAndObserve(ctx, m.source, remaining)
	if apierrors.IsNotFound(err) {
		// The target is already confirmed Active. A vanished source needs no
		// further cleanup, and its worker must not process stale source records.
		m.sourceGone = true
		return nil
	}
	return err
}

func (m *bindingMigration) canAcceptBinding(box *agents.Sandbox) bool {
	// A Moving copy is another source journal, never a destination to overwrite.
	if _, exists := m.bindings[box][m.id]; exists {
		return false
	}
	if !bindingTargetReady(m.parent, box) {
		return false
	}
	limit := sessionbinding.MaxRecords
	if m.parent.Spec.SessionPolicy.MaxSessionsPerSandbox != nil {
		limit = int(*m.parent.Spec.SessionPolicy.MaxSessionsPerSandbox)
	}
	// Capacity is checked locally, not by the API server. Rejection does not
	// prove an earlier write failed; a later observation may reuse its binding.
	if len(m.bindings[box]) >= limit {
		return false
	}
	next := maps.Clone(m.bindings[box])
	next[m.id] = sessionbinding.Record{CreatedAt: m.record.CreatedAt}
	_, err := sessionbinding.Encode(box.Annotations, next)
	return err == nil
}

// patchAndObserve advances only this worker's private view from the complete API
// response. Partial success remains progress even if a later migration stage fails.
func (m *bindingMigration) patchAndObserve(ctx context.Context, box *agents.Sandbox, records sessionbinding.Bindings) error {
	patched, err := m.reconciler.patchBindingView(ctx, m.bindings, box, records)
	m.changed = m.changed || patched
	if patched && box == m.source {
		m.sourceConfirmed = true
	}
	return err
}

// patchBindingView advances a private view from the API response. The boolean
// preserves write progress even if decoding the returned annotation fails.
func (r *Reconciler) patchBindingView(ctx context.Context, view map[*agents.Sandbox]sessionbinding.Bindings, box *agents.Sandbox, records sessionbinding.Bindings) (bool, error) {
	updated, err := r.patchBindings(ctx, box, records)
	if err != nil {
		return false, err
	}
	*box = *updated
	view[box], err = sessionbinding.Decode(box.Annotations)
	return true, err
}

func bindingTargetReady(parent *agents.SessionService, box *agents.Sandbox) bool {
	if box.Annotations[sessionbinding.StateAnnotation] != "" || !effectiveMember(parent, box) || !readyMember(box) || box.Status.PodInfo.PodIP == "" {
		return false
	}
	state, _ := utils.GetSandboxState(box)
	return state == sandboxstate.Running
}

// patchBindings changes only the binding annotation and uses the decision's
// captured UID/RV. The returned API response confirms this particular snapshot;
// later reconciliation still rereads rather than replaying a captured patch.
func (r *Reconciler) patchBindings(ctx context.Context, box *agents.Sandbox, records sessionbinding.Bindings) (*agents.Sandbox, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := sessionbinding.MergePatch(box, records)
	if err != nil {
		return nil, fmt.Errorf("build member %s binding patch: %w", box.Name, err)
	}
	updated := box.DeepCopy()
	if err := r.Patch(ctx, updated, client.RawPatch(types.MergePatchType, raw)); err != nil {
		return nil, fmt.Errorf("patch member %s bindings: %w", box.Name, err)
	}
	return updated, nil
}
