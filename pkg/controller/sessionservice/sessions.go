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
func (r *Reconciler) reconcileSessions(ctx context.Context, parent *agents.SessionService, members []agents.Sandbox, status *agents.SessionServiceStatus) (expiry time.Time, progress bool, err error) {
	expiry, err = r.expireBindings(ctx, parent, members, time.Now())
	bindings := collectOwnedBindings(ctx, parent, members)
	duplicatesPending, duplicateErr := r.reconcileDuplicateBindings(ctx, parent, bindings)
	err = errors.Join(err, duplicateErr)
	// Duplicate repair uses private views: observe them before migrating, while
	// independent empty members can still finish retirement with UID/RV guards.
	if !duplicatesPending && parent.Spec.SessionPolicy.Affinity == bestEffortAffinity {
		var migrationErr error
		progress, migrationErr = r.reconcileRebindings(ctx, parent, bindings)
		err = errors.Join(err, migrationErr)
	}
	finished, finishErr := r.finishRetiringMembers(ctx, parent, members, status)
	err = errors.Join(err, finishErr)
	if err != nil {
		setDrainBlocked(status, parent, agents.SessionServiceDrainReasonFailed, err.Error())
	}
	progress = progress || finished || duplicatesPending
	// Strict waits for its exact expiry deadline or an explicit binding release;
	// it does not poll simply because a member is draining.
	return expiry, progress, err
}

// expireBindings cleans each owned member and returns the next future expiry.
// The caller supplies a private snapshot, advanced with successful API responses.
func (r *Reconciler) expireBindings(ctx context.Context, parent *agents.SessionService, snapshot []agents.Sandbox, now time.Time) (next time.Time, err error) {
	lifetime := parent.Spec.SessionPolicy.ExpireAfterCreation
	if lifetime == "" {
		return next, nil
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
			if next.IsZero() || deadline.Before(next) {
				next = deadline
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
func (r *Reconciler) reconcileDuplicateBindings(ctx context.Context, parent *agents.SessionService, observed map[*agents.Sandbox]sessionbinding.Bindings) (pending bool, err error) {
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
			boxCopy := copies[box]
			if boxCopy == nil {
				boxCopy = box.DeepCopy()
				copies[box] = boxCopy
				view[boxCopy] = observed[box]
			}
			active[id][i] = boxCopy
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
func (r *Reconciler) reconcileRebindings(ctx context.Context, parent *agents.SessionService, bindings map[*agents.Sandbox]sessionbinding.Bindings) (changed bool, err error) {
	sources := movingSources(bindings)
	if len(sources) == 0 {
		return false, nil
	}
	// One private view per service serializes migration writes to shared targets.
	// Successful responses advance capacity and RV before the next source plans.
	view := make(map[*agents.Sandbox]sessionbinding.Bindings, len(bindings))
	copies := make(map[*agents.Sandbox]*agents.Sandbox, len(bindings))
	for box, records := range bindings {
		boxCopy := box.DeepCopy()
		copies[box] = boxCopy
		view[boxCopy] = records
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].UID < sources[j].UID })
	staleMembers := make(map[*agents.Sandbox]bool)
	for _, original := range sources {
		if ctx.Err() != nil {
			return changed, errors.Join(err, ctx.Err())
		}
		source := copies[original]
		if staleMembers[source] {
			continue
		}
		taskChanged, taskErr := r.reconcileSourceBindings(ctx, parent, source, view, staleMembers)
		changed = changed || taskChanged
		err = errors.Join(err, taskErr)
	}
	return changed, err
}

// finishRetiringMembers is the sole owner of planned DELETE and retention
// release: draining + empty bindings -> conditional DELETE; deleting + empty
// bindings -> release finalizer. A manual DELETE may already have removed the
// Pod; its finalizer preserves the CR and binding journal, not the workload.
func (r *Reconciler) finishRetiringMembers(ctx context.Context, parent *agents.SessionService, members []agents.Sandbox, status *agents.SessionServiceStatus) (changed bool, err error) {
	blocked := 0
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
			blocked++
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
	if blocked > 0 {
		reason, action := agents.SessionServiceDrainReasonMigrationPending, "Session migration"
		if parent.Spec.SessionPolicy.Affinity == strictAffinity {
			reason, action = agents.SessionServiceDrainReasonExpiryPending, "Session expiry or release"
		}
		setDrainBlocked(status, parent, reason, fmt.Sprintf("Sandboxes waiting for %s: %d", action, blocked))
	} else if err == nil {
		meta.RemoveStatusCondition(&status.Conditions, agents.SessionServiceConditionDrainBlocked)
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
		Type:               agents.SessionServiceConditionDrainBlocked,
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

func collectOwnedBindings(ctx context.Context, parent *agents.SessionService, snapshot []agents.Sandbox) map[*agents.Sandbox]sessionbinding.Bindings {
	bindings := make(map[*agents.Sandbox]sessionbinding.Bindings)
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
	}
	return bindings
}

func movingSources(bindings map[*agents.Sandbox]sessionbinding.Bindings) []*agents.Sandbox {
	var sources []*agents.Sandbox
	for box, records := range bindings {
		for _, record := range records {
			if isRetiring(box) || record.Phase == sessionbinding.Moving {
				sources = append(sources, box)
				break
			}
		}
	}
	return sources
}

// reconcileSourceBindings drains batches using the service's shared private view.
func (r *Reconciler) reconcileSourceBindings(ctx context.Context, parent *agents.SessionService, source *agents.Sandbox, bindings map[*agents.Sandbox]sessionbinding.Bindings, staleMembers map[*agents.Sandbox]bool) (changed bool, err error) {
	ids := make([]string, 0, len(bindings[source]))
	for id, record := range bindings[source] {
		if isRetiring(source) || record.Phase == sessionbinding.Moving {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for len(ids) > 0 {
		migration := bindingMigration{
			reconciler: r, parent: parent, source: source,
			bindings: bindings, staleMembers: staleMembers,
		}
		if err := migration.planBatch(ctx, ids); err != nil {
			return changed, err
		}
		if len(migration.records) == 0 {
			// No target is eligible yet. Persist waiting phases without
			// consuming the space needed to journal the first future target.
			err := migration.markWaiting(ctx, ids)
			return changed || migration.changed, err
		}
		taskErr := migration.reconcile(ctx)
		changed = changed || migration.changed
		// Failed writes require a new observation. Other sources can still use
		// independent members, but never a member whose write outcome is stale.
		if taskErr != nil || migration.sourceGone {
			return changed, taskErr
		}
		ids = slices.DeleteFunc(ids, func(id string) bool {
			_, processed := migration.records[id]
			return processed
		})
	}
	return changed, nil
}

// bindingMigration journals all records that fit from one source to one target.
type bindingMigration struct {
	reconciler     *Reconciler
	parent         *agents.SessionService
	source, target *agents.Sandbox
	records        sessionbinding.Bindings
	sourceJournal  sessionbinding.Bindings
	bindings       map[*agents.Sandbox]sessionbinding.Bindings
	staleMembers   map[*agents.Sandbox]bool
	changed        bool
	sourceGone     bool
}

func (m *bindingMigration) planBatch(ctx context.Context, ids []string) error {
	m.records = make(sessionbinding.Bindings)
	sourceRecords := maps.Clone(m.bindings[m.source])
	var targetRecords sessionbinding.Bindings
	var journalErr error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		record := m.bindings[m.source][id]
		deadline, err := sessionbinding.ExpiresAt(record, m.parent.Spec.SessionPolicy.ExpireAfterCreation)
		if err != nil {
			return err
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			continue
		}
		target, err := m.selectTarget(id, record)
		if err != nil {
			return err
		}
		if target == nil || m.target != nil && target != m.target {
			continue
		}
		if m.target == nil {
			targetRecords = maps.Clone(m.bindings[target])
		}
		if _, alreadyActive := targetRecords[id]; alreadyActive {
			// The target already holds the durable Active copy. Adding its UID to
			// the source can exhaust the annotation budget and block cleanup forever.
			// reconcile still confirms the target at its UID/RV before removing this record.
			m.target = target
			m.records[id] = record
			continue
		}
		if !m.canAcceptBinding(target, targetRecords, id, record) {
			continue
		}
		intent := record
		intent.Phase = sessionbinding.Moving
		intent.TargetSandboxUID = string(target.UID)
		sourceRecords[id] = intent
		if _, err := sessionbinding.Encode(m.source.Annotations, sourceRecords); err != nil {
			sourceRecords[id] = record
			journalErr = fmt.Errorf("record migration target on member %s: %w", m.source.Name, err)
			// A later Active copy can still be cleaned up and free source space.
			continue
		}
		m.sourceJournal = sourceRecords
		m.target = target
		targetRecords[id] = sessionbinding.Record{CreatedAt: record.CreatedAt}
		m.records[id] = record
	}
	if len(m.records) == 0 {
		return journalErr
	}
	return nil
}

// markWaiting preserves Moving semantics while waiting for target capacity.
// Under storage pressure one waiting record is enough to resume the batch.
// Never spend the last bytes on more phase markers while that record waits.
func (m *bindingMigration) markWaiting(ctx context.Context, ids []string) error {
	records := m.bindings[m.source]
	var next sessionbinding.Bindings
	var first string
	for _, id := range ids {
		record := records[id]
		if record.Phase == sessionbinding.Moving {
			continue
		}
		if next == nil {
			next = maps.Clone(records)
			first = id
		}
		record.Phase = sessionbinding.Moving
		next[id] = record
	}
	if next == nil {
		return nil
	}
	// Kubernetes assigns UUIDs to Sandboxes. Use the source UID to size a
	// future target hint without persisting a destination before selection.
	probe := next[first]
	probe.TargetSandboxUID = string(m.source.UID)
	next[first] = probe
	_, err := sessionbinding.Encode(m.source.Annotations, next)
	probe.TargetSandboxUID = ""
	if err != nil {
		for _, record := range records {
			if record.Phase == sessionbinding.Moving {
				return nil
			}
		}
		next = maps.Clone(records)
	}
	next[first] = probe
	return m.patchAndObserve(ctx, m.source, next)
}

func (m *bindingMigration) selectTarget(id string, record sessionbinding.Record) (*agents.Sandbox, error) {
	var preferred, active *agents.Sandbox
	canonical := m.source
	for box, records := range m.bindings {
		if box == m.source {
			continue
		}
		if string(box.UID) == record.TargetSandboxUID {
			preferred = box
		}
		if other, exists := records[id]; exists {
			if other.Phase == sessionbinding.Moving || isRetiring(box) {
				// Only the lowest-UID journal creates a target when duplicate
				// Moving copies exist. An Active copy lets every source finish.
				if box.UID < canonical.UID {
					canonical = box
				}
				continue
			}
			if !effectiveMember(m.parent, box) {
				continue
			}
			if active != nil {
				return nil, fmt.Errorf("SessionBindingConflict: session %s has conflicting bindings", id)
			}
			active = box
		}
	}
	if active != nil {
		// Adopt durable Active copies even after NotReady. A failed confirmation
		// must wait for observation instead of creating another destination.
		if m.staleMembers[active] {
			return nil, nil
		}
		return active, nil
	}
	if canonical != m.source || preferred != nil && m.staleMembers[preferred] {
		return nil, nil
	}
	if preferred != nil && m.canAcceptBinding(preferred, m.bindings[preferred], id, record) {
		return preferred, nil
	}
	var candidates []*agents.Sandbox
	for box, records := range m.bindings {
		if box != m.source && box != preferred && m.targetEligible(box, records, id) {
			candidates = append(candidates, box)
		}
	}
	sortMigrationTargets(candidates, m.bindings)
	// Encoding checks the whole journal. Try candidates in preference order
	// and stop as soon as one has enough annotation space.
	for _, box := range candidates {
		if targetFits(box, m.bindings[box], id, record) {
			return box, nil
		}
	}
	return nil, nil
}

func (m *bindingMigration) reconcile(ctx context.Context) error {
	if m.sourceJournal != nil {
		// Fence new target writes with the source UID/RV even when retrying an existing hint.
		if err := m.patchAndObserve(ctx, m.source, m.sourceJournal); err != nil {
			return err
		}
		if !owned(m.parent, m.source) {
			m.sourceGone = true
			return nil
		}
	}
	active, err := m.ensureTargetActive(ctx)
	if err != nil || !active {
		return err
	}
	return m.cleanupSource(ctx)
}

func (m *bindingMigration) ensureTargetActive(ctx context.Context) (bool, error) {
	next := maps.Clone(m.bindings[m.target])
	for id, record := range m.records {
		if _, exists := next[id]; !exists {
			next[id] = sessionbinding.Record{CreatedAt: record.CreatedAt}
		}
	}
	// One UID/RV PATCH confirms all Active records in the batch. Unknown write
	// outcomes retain the source and target hints until a fresh observation.
	if err := m.patchAndObserve(ctx, m.target, next); err != nil {
		return false, err
	}
	return effectiveMember(m.parent, m.target), nil
}

func (m *bindingMigration) cleanupSource(ctx context.Context) error {
	remaining := maps.Clone(m.bindings[m.source])
	for id := range m.records {
		delete(remaining, id)
	}
	err := m.patchAndObserve(ctx, m.source, remaining)
	if apierrors.IsNotFound(err) {
		// All targets are confirmed Active. Stop using a vanished source journal.
		m.sourceGone = true
		return nil
	}
	return err
}

func (m *bindingMigration) canAcceptBinding(box *agents.Sandbox, records sessionbinding.Bindings, id string, record sessionbinding.Record) bool {
	return m.targetEligible(box, records, id) && targetFits(box, records, id, record)
}

func (m *bindingMigration) targetEligible(box *agents.Sandbox, records sessionbinding.Bindings, id string) bool {
	// A Moving copy is another source journal, never a destination to overwrite.
	if _, exists := records[id]; exists {
		return false
	}
	if m.staleMembers[box] || !bindingTargetReady(m.parent, box) {
		return false
	}
	limit := sessionbinding.MaxRecords
	if m.parent.Spec.SessionPolicy.MaxSessionsPerSandbox != nil {
		limit = int(*m.parent.Spec.SessionPolicy.MaxSessionsPerSandbox)
	}
	return len(records) < limit
}

func targetFits(box *agents.Sandbox, records sessionbinding.Bindings, id string, record sessionbinding.Record) bool {
	next := maps.Clone(records)
	next[id] = sessionbinding.Record{CreatedAt: record.CreatedAt}
	_, err := sessionbinding.Encode(box.Annotations, next)
	return err == nil
}

// sortMigrationTargets prefers more free slots, then the lowest UID for ties.
// All targets share the service's session limit, so fewer bindings means more free slots.
func sortMigrationTargets(candidates []*agents.Sandbox, bindings map[*agents.Sandbox]sessionbinding.Bindings) {
	sort.Slice(candidates, func(i, j int) bool {
		if len(bindings[candidates[i]]) != len(bindings[candidates[j]]) {
			return len(bindings[candidates[i]]) < len(bindings[candidates[j]])
		}
		return candidates[i].UID < candidates[j].UID
	})
}

// patchAndObserve shares successful responses and invalidates failed snapshots
// across sources. Retain observed records so unknown writes cannot hide journals.
func (m *bindingMigration) patchAndObserve(ctx context.Context, box *agents.Sandbox, records sessionbinding.Bindings) error {
	patched, err := m.reconciler.patchBindingView(ctx, m.bindings, box, records)
	m.changed = m.changed || patched
	if err != nil {
		m.staleMembers[box] = true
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
	decoded, err := sessionbinding.Decode(box.Annotations)
	if err == nil {
		view[box] = decoded
	}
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
	updated := &agents.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: box.Namespace, Name: box.Name}}
	if err := r.Patch(ctx, updated, client.RawPatch(types.MergePatchType, raw)); err != nil {
		return nil, fmt.Errorf("patch member %s bindings: %w", box.Name, err)
	}
	return updated, nil
}
