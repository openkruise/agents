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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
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
	bindings := collectOwnedBindings(ctx, parent, members)
	expiry, err = r.expireBindings(ctx, parent, members, bindings, time.Now())
	duplicatesPending, duplicateErr := r.reconcileDuplicateBindings(ctx, parent, bindings)
	err = errors.Join(err, duplicateErr)
	// Duplicate repair uses private views: observe them before migrating, while
	// independent empty members can still finish retirement with UID/RV guards.
	waits := make(map[string]string)
	if !duplicatesPending && parent.Spec.SessionPolicy.Affinity == bestEffortAffinity {
		var migrationErr error
		progress, migrationErr = r.reconcileRebindings(ctx, parent, bindings, waits)
		err = errors.Join(err, migrationErr)
	}
	blocked, finished, finishErr := r.finishRetiringMembers(ctx, parent, members, waits)
	err = errors.Join(err, finishErr)
	if duplicatesPending && parent.Spec.SessionPolicy.Affinity == bestEffortAffinity {
		for _, name := range blocked {
			waits[name] = "waiting for duplicate binding repair"
		}
	}
	updateDrainCondition(parent, status, blocked, waits, err)
	progress = progress || finished || duplicatesPending
	// Strict waits for its exact expiry deadline or an explicit binding release;
	// it does not poll simply because a member is draining.
	return expiry, progress, err
}

// expireBindings cleans each owned member and returns the next future expiry.
// The caller supplies a private snapshot, advanced with successful API responses.
func (r *Reconciler) expireBindings(ctx context.Context, parent *agents.SessionService, snapshot []agents.Sandbox, bindings map[*agents.Sandbox]sessionbinding.Bindings, now time.Time) (next time.Time, err error) {
	lifetime := parent.Spec.SessionPolicy.ExpireAfterCreation
	if lifetime == "" {
		return next, nil
	}
	for i := range snapshot {
		if ctx.Err() != nil {
			return next, errors.Join(err, ctx.Err())
		}
		box := &snapshot[i]
		records, ok := bindings[box]
		if !ok {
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
		patched, patchErr := r.patchBindingView(ctx, bindings, box, remaining)
		if patched && (patchErr != nil || !owned(parent, box)) {
			// The API response is authoritative, including changes made by admission.
			delete(bindings, box)
		}
		if patchErr != nil {
			err = errors.Join(err, patchErr)
		}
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
func (r *Reconciler) reconcileRebindings(ctx context.Context, parent *agents.SessionService, bindings map[*agents.Sandbox]sessionbinding.Bindings, waits map[string]string) (changed bool, err error) {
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
	preferredRevision := migrationTargetRevision(ctx, parent)
	for _, original := range sources {
		if ctx.Err() != nil {
			return changed, errors.Join(err, ctx.Err())
		}
		source := copies[original]
		if staleMembers[source] {
			waits[source.Name] = "waiting for a fresh source observation"
			continue
		}
		taskChanged, taskErr := r.reconcileSourceBindings(ctx, parent, source, view, staleMembers, waits, preferredRevision)
		if taskErr == nil && len(view[source]) == 0 {
			waits[source.Name] = ""
		}
		changed = changed || taskChanged
		if taskErr != nil {
			err = errors.Join(err, fmt.Errorf("migrate bindings from %s: %w", source.Name, taskErr))
		}
	}
	return changed, err
}

// finishRetiringMembers is the sole owner of planned DELETE and retention
// release: draining or terminal + empty bindings -> conditional DELETE; deleting +
// empty bindings -> release finalizer. A manual DELETE may already have removed the
// Pod; its finalizer preserves the CR and binding journal, not the workload.
func (r *Reconciler) finishRetiringMembers(ctx context.Context, parent *agents.SessionService, members []agents.Sandbox, waits map[string]string) (blocked []string, changed bool, err error) {
	for i := range members {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return blocked, changed, errors.Join(err, ctxErr)
		}
		box := &members[i]
		if !owned(parent, box) || !isRetiring(box) && !isUnboundTerminal(box) {
			continue
		}
		records, decodeErr := sessionbinding.Decode(box.Annotations)
		if decodeErr != nil {
			err = errors.Join(err, fmt.Errorf("decode retiring member %s bindings: %w", box.Name, decodeErr))
			continue
		}
		if len(records) != 0 {
			cause, observed := waits[box.Name]
			if observed && cause == "" {
				// Migration completed in the private view. Await cache observation
				// before deleting, without reporting an already-finished migration.
				continue
			}
			blocked = append(blocked, box.Name)
			continue
		}
		var memberErr error
		var action, reason string
		if box.DeletionTimestamp.IsZero() {
			action, reason = "Requested deletion of drained Sandbox", "MemberRetired"
			if !isRetiring(box) {
				action = "Requested deletion of terminal Sandbox"
			}
			memberErr = r.deleteMember(ctx, parent, box)
		} else if hasSessionRetention(box) {
			action, reason = "Released session retention for Sandbox", "RetentionReleased"
			memberErr = r.releaseMemberRetention(ctx, box)
		} else {
			continue
		}
		if memberErr == nil {
			changed = true
			logf.FromContext(ctx).V(1).Info(action, "sandbox", box.Name, "sandboxUID", box.UID)
			if r.recorder != nil {
				r.recorder.Eventf(parent, corev1.EventTypeNormal, reason, "%s %s (UID %s)", action, box.Name, box.UID)
			}
		}
		err = errors.Join(err, client.IgnoreNotFound(memberErr))
	}
	return blocked, changed, err
}

func updateDrainCondition(parent *agents.SessionService, status *agents.SessionServiceStatus, blocked []string, waits map[string]string, err error) {
	if err != nil {
		setDrainBlocked(status, parent, agents.SessionServiceDrainReasonFailed, drainFailureSummary(err))
	} else if len(blocked) > 0 {
		causes := make(map[string]int)
		for _, name := range blocked {
			if cause := waits[name]; cause != "" {
				causes[cause]++
			}
		}
		sort.Strings(blocked)
		reason, action := agents.SessionServiceDrainReasonMigrationPending, "Session migration"
		if parent.Spec.SessionPolicy.Affinity == strictAffinity {
			reason, action = agents.SessionServiceDrainReasonExpiryPending, "Session expiry or release"
		}
		message := fmt.Sprintf("Sandboxes waiting for %s: %d (%s)", action, len(blocked), strings.Join(blocked[:min(3, len(blocked))], ", "))
		if cause := mostCommonWait(causes); cause != "" {
			message += "; " + cause
		}
		setDrainBlocked(status, parent, reason, message)
	} else {
		meta.RemoveStatusCondition(&status.Conditions, agents.SessionServiceConditionDrainBlocked)
	}
}

// isRetiring unifies the Session cleanup entrances, not update capacity: an
// undeleted draining member still occupies a slot; deletionTimestamp releases it.
func isRetiring(box *agents.Sandbox) bool {
	return !box.DeletionTimestamp.IsZero() || box.Annotations[sessionbinding.StateAnnotation] == stateDraining
}

// isUnboundTerminal selects Failed or Succeeded members that hold no Session.
// Bound terminal members keep their bindings until expiry or retirement.
func isUnboundTerminal(box *agents.Sandbox) bool {
	if box.Status.Phase != agents.SandboxFailed && box.Status.Phase != agents.SandboxSucceeded {
		return false
	}
	records, err := sessionbinding.Decode(box.Annotations)
	return err == nil && len(records) == 0
}

func hasSessionRetention(box *agents.Sandbox) bool {
	return slices.Contains(box.Finalizers, sessionbinding.SessionRetentionFinalizer)
}

func setDrainBlocked(status *agents.SessionServiceStatus, parent *agents.SessionService, reason, message string) {
	// Bound both the persisted message and the Event that includes its reason.
	if len(message) > 960 {
		message = strings.ToValidUTF8(message[:957], "") + "..."
	}
	next := metav1.Condition{
		Type:               agents.SessionServiceConditionDrainBlocked,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: parent.Generation,
		Reason:             reason,
		Message:            message,
	}
	meta.SetStatusCondition(&status.Conditions, next)
}

// Keep all causes on the returned error; show a deterministic representative
// in status even when independent Sandbox failures arrive in a different order.
func drainFailureSummary(err error) string {
	var first string
	count := 0
	var collect func(error)
	collect = func(e error) {
		if joined, ok := e.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				collect(child)
			}
		} else {
			message := e.Error()
			if count == 0 || message < first {
				first = message
			}
			count++
		}
	}
	collect(err)
	if count > 1 {
		return fmt.Sprintf("%s (%d failures total)", first, count)
	}
	return first
}

func mostCommonWait(counts map[string]int) string {
	var cause string
	for reason, n := range counts {
		if n > counts[cause] || n == counts[cause] && reason < cause {
			cause = reason
		}
	}
	return cause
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

// Sessions run before replica reconciliation. A second template change can leave
// status pointing at a superseded rollout, so verify the target without waiting
// for a ControllerRevision read or write.
func migrationTargetRevision(ctx context.Context, parent *agents.SessionService) string {
	current, update := parent.Status.CurrentRevision, parent.Status.UpdateRevision
	if current == "" || update == "" || current == update {
		return ""
	}
	name, _, err := templateRevision(parent)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Cannot verify rollout revision, using load-based migration order")
		return ""
	}
	if name != update {
		return ""
	}
	return update
}

// reconcileSourceBindings drains batches using the service's shared private view.
func (r *Reconciler) reconcileSourceBindings(
	ctx context.Context, parent *agents.SessionService, source *agents.Sandbox,
	bindings map[*agents.Sandbox]sessionbinding.Bindings, staleMembers map[*agents.Sandbox]bool,
	waits map[string]string, preferredRevision string,
) (changed bool, err error) {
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
			preferredRevision: preferredRevision,
		}
		if err := migration.planBatch(ctx, ids); err != nil {
			return changed, err
		}
		if len(migration.records) == 0 {
			// No target is eligible yet. Persist waiting phases without
			// consuming the space needed to journal the first future target.
			cause := mostCommonWait(migration.waitCounts)
			if cause != "" {
				waits[source.Name] = cause
				logf.FromContext(ctx).V(1).Info("Session migration waiting", "source", source.Name, "sourceUID", source.UID, "bindings", len(ids), "waitCounts", migration.waitCounts)
			}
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
	reconciler        *Reconciler
	parent            *agents.SessionService
	source, target    *agents.Sandbox
	preferredRevision string
	records           sessionbinding.Bindings
	sourceJournal     sessionbinding.Bindings
	bindings          map[*agents.Sandbox]sessionbinding.Bindings
	staleMembers      map[*agents.Sandbox]bool
	changed           bool
	sourceGone        bool
	waitCounts        map[string]int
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
		target, reason, err := m.selectTarget(id, record)
		if err != nil {
			return err
		}
		if target == nil {
			if m.waitCounts == nil {
				m.waitCounts = make(map[string]int)
			}
			m.waitCounts[reason]++
			continue
		}
		if m.target != nil && target != m.target {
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
	if journalErr != nil {
		logf.FromContext(ctx).V(1).Info("Source annotation budget limits migration batch", "source", m.source.Name, "sourceUID", m.source.UID, "plannedBindings", len(m.records), "error", journalErr)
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

func (m *bindingMigration) selectTarget(id string, record sessionbinding.Record) (*agents.Sandbox, string, error) {
	var preferred, active *agents.Sandbox
	canonical := m.source
	var conflicts []string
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
				if len(conflicts) == 0 {
					conflicts = append(conflicts, fmt.Sprintf("%s (UID %s)", client.ObjectKeyFromObject(active), active.UID))
				}
				conflicts = append(conflicts, fmt.Sprintf("%s (UID %s)", client.ObjectKeyFromObject(box), box.UID))
				continue
			}
			active = box
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return nil, "", fmt.Errorf("SessionBindingConflict: session %s has conflicting Active bindings on %s and %s", id, conflicts[0], conflicts[1])
	}
	if active != nil {
		// Adopt durable Active copies even after NotReady. A failed confirmation
		// must wait for observation instead of creating another destination.
		if m.staleMembers[active] {
			return nil, "waiting for a fresh observation of the Active target", nil
		}
		return active, "", nil
	}
	if canonical != m.source {
		return nil, "waiting for the canonical migration source", nil
	}
	if preferred != nil && m.staleMembers[preferred] {
		return nil, "waiting for a fresh observation of the recorded target", nil
	}
	if preferred != nil && m.canAcceptBinding(preferred, m.bindings[preferred], id, record) {
		return preferred, "", nil
	}
	target, reason := m.selectNewTarget(id, record, preferred)
	return target, reason, nil
}

// selectNewTarget chooses among remaining candidates after the preferred target
// has been checked. Preserve the wait reason if no member can accept the binding.
func (m *bindingMigration) selectNewTarget(id string, record sessionbinding.Record, preferred *agents.Sandbox) (*agents.Sandbox, string) {
	var candidates []*agents.Sandbox
	var ready, fresh, unbound, triedPreferred bool
	for box, records := range m.bindings {
		if box == m.source || !bindingTargetReady(m.parent, box) {
			continue
		}
		ready = true
		if m.staleMembers[box] {
			continue
		}
		fresh = true
		if _, exists := records[id]; exists {
			continue
		}
		unbound = true
		if !m.targetHasSlot(records) {
			continue
		}
		if box == preferred {
			// This preferred target passed every check except the byte budget above.
			triedPreferred = true
			continue
		}
		candidates = append(candidates, box)
	}
	sortMigrationTargets(candidates, m.bindings, m.preferredRevision)
	// Encoding checks the whole journal. Try candidates in preference order
	// and stop as soon as one has enough annotation space.
	for _, box := range candidates {
		if targetFits(box, m.bindings[box], id, record) {
			return box, ""
		}
	}
	// Report the last eligibility check reached by any member in this snapshot.
	switch {
	case triedPreferred || len(candidates) > 0:
		return nil, "target annotation budget exhausted"
	case unbound:
		return nil, "Ready migration targets have no free session slots"
	case fresh:
		return nil, "waiting for another source journal for this binding"
	case ready:
		return nil, "waiting for a fresh target observation"
	default:
		return nil, "no Ready migration target"
	}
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
	err = m.cleanupSource(ctx)
	if err == nil {
		logf.FromContext(ctx).V(1).Info("Completed session migration batch", "source", m.source.Name, "sourceUID", m.source.UID, "target", m.target.Name, "targetUID", m.target.UID, "bindings", len(m.records))
	}
	return err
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
	_, exists := records[id]
	return !exists && !m.staleMembers[box] && bindingTargetReady(m.parent, box) && m.targetHasSlot(records) && targetFits(box, records, id, record)
}

func (m *bindingMigration) targetHasSlot(records sessionbinding.Bindings) bool {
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

// Before ranking new targets, selectTarget keeps an existing Active binding
// or a usable Moving target, even if it was chosen before the rollout.
// Preferring updated members reduces repeat migrations, but a concurrent
// scale-down can still drain an updated member.
// Within each group, prefer more free slots, then the lowest UID for ties.
// All targets share the service's session limit, so fewer bindings means more free slots.
func sortMigrationTargets(candidates []*agents.Sandbox, bindings map[*agents.Sandbox]sessionbinding.Bindings, preferredRevision string) {
	sort.Slice(candidates, func(i, j int) bool {
		if preferredRevision != "" {
			iUpdated := candidates[i].Labels[sessionbinding.SessionServiceRevisionLabel] == preferredRevision
			jUpdated := candidates[j].Labels[sessionbinding.SessionServiceRevisionLabel] == preferredRevision
			if iUpdated != jUpdated {
				return iUpdated
			}
		}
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
		logf.FromContext(ctx).V(1).Info("Waiting for a fresh member observation after binding write failure", "sandbox", box.Name, "sandboxUID", box.UID, "source", m.source.Name, "error", err)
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
