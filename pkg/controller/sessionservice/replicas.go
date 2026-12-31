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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	agents "github.com/openkruise/agents/api/v1alpha1"
	sessionbinding "github.com/openkruise/agents/pkg/sessionservice/binding"
	"github.com/openkruise/agents/pkg/utils"
	"github.com/openkruise/agents/pkg/utils/expectations"
	runtimeconfig "github.com/openkruise/agents/pkg/utils/runtime/config"
)

// reconcileReplicas owns revisions, creation and retirement intent. It never
// migrates bindings or deletes a member; the Session stage completes retirement.
func (r *Reconciler) reconcileReplicas(ctx context.Context, parent *agents.SessionService, snapshot []agents.Sandbox, status *agents.SessionServiceStatus) (time.Duration, error) {
	key := expectationKey(parent)
	if satisfied, elapsed, _ := r.Expectations.SatisfiedExpectations(key); !satisfied {
		if elapsed >= expectations.ExpectationTimeout && len(r.Expectations.GetExpectations(key)[drainAction]) == 0 {
			r.Expectations.DeleteExpectations(key)
		}
		return fastObservationDelay, nil
	}
	revision, err := r.ensureRevision(ctx, parent)
	if err != nil {
		return 0, err
	}
	if status.CurrentRevision == "" && status.Replicas == 0 {
		status.CurrentRevision = revision
	}
	status.UpdateRevision = revision
	desired := desiredReplicas(parent)
	surge, err := utils.SessionServiceMaxSurge(parent)
	if err != nil {
		return 0, fmt.Errorf("resolve SessionService maxSurge: %w", err)
	}
	members := observeMemberRevisions(parent, revision, snapshot)
	updated := int64(len(members.updated))
	capacityLimit := int64(desired) + int64(surge)

	// Restore desired replicas independently of the rollout budget. NotReady
	// members count; draining sources must not block creation of their targets.
	replicas := int64(len(members.old)) + updated
	if replicas < int64(desired) {
		return 0, r.scaleUp(ctx, parent, revision, min(int64(desired)-replicas, 16))
	}

	if updated == int64(desired) && members.updatedReady == desired && members.occupied == desired {
		status.CurrentRevision = revision
		return 0, nil
	}
	space := capacityLimit - int64(members.occupied)
	// Extra rollout members consume surge capacity; draining members keep their slots.
	// Never create and start a drain in this stage.
	// Expectations and subsequent member observations gate the next decision.
	if updated < int64(desired) && space > 0 {
		return 0, r.scaleUp(ctx, parent, revision, min(int64(desired)-updated, space, 16))
	}

	// Pin only the retirement candidate. Creation above remains independent,
	// and a retry must pass the same current budgets as the original drain.
	uncertainDrainUIDs := r.uncertainDrains.GetExpectations(key)[drainAction]
	changed, err := r.scaleDown(ctx, parent, revision, members, desired, space, uncertainDrainUIDs)
	if len(uncertainDrainUIDs) > 0 && err != nil {
		// A rejected retry cannot resolve the earlier write. Let the queue
		// back off persistent rejections while retaining the original UID.
		if drainWriteRejected(err) && !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			return 0, err
		}
		return fastObservationDelay, err
	}
	if err == nil && changed {
		return writeObservationBackstop, nil
	}
	return 0, err
}

func (r *Reconciler) ensureRevision(ctx context.Context, parent *agents.SessionService) (string, error) {
	name, data, err := templateRevision(parent)
	if err != nil {
		return "", fmt.Errorf("encode SessionService creation input: %w", err)
	}
	var revisions appsv1.ControllerRevisionList
	if err := r.List(ctx, &revisions, client.InNamespace(parent.Namespace), client.MatchingFields{revisionUIDIndex: string(parent.UID)}); err != nil {
		return "", fmt.Errorf("list SessionService revisions: %w", err)
	}
	found := false
	nextRevision := int64(1)
	for i := range revisions.Items {
		revision := &revisions.Items[i]
		if !owned(parent, revision) {
			if revision.Name == name {
				return "", fmt.Errorf("ControllerRevision %s is owned by a different object", name)
			}
			continue
		}
		if revision.Revision >= nextRevision {
			nextRevision = revision.Revision + 1
		}
		if revision.Name == name {
			if !bytes.Equal(revision.Data.Raw, data) {
				return "", fmt.Errorf("ControllerRevision %s contains different creation input", name)
			}
			found = true
		}
	}
	if found {
		return name, nil
	}
	revision := &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: parent.Namespace,
			Labels: map[string]string{
				sessionbinding.SessionServiceUIDLabel: string(parent.UID),
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, controllerKind)},
		},
		Revision: nextRevision,
		Data:     runtime.RawExtension{Raw: data},
	}
	if err := r.Create(ctx, revision); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return "", fmt.Errorf("create SessionService revision: %w", err)
		}
		var existing appsv1.ControllerRevision
		if err := r.Get(ctx, client.ObjectKeyFromObject(revision), &existing); err != nil {
			return "", err
		}
		if !owned(parent, &existing) || !bytes.Equal(existing.Data.Raw, data) {
			return "", fmt.Errorf("ControllerRevision %s has conflicting ownership or creation input", name)
		}
	}
	return name, nil
}

func templateRevision(parent *agents.SessionService) (string, []byte, error) {
	data, err := json.Marshal(parent.Spec.SandboxTemplateSpec)
	if err != nil {
		return "", nil, err
	}
	return provisionRevisionName(parent, data), data, nil
}

// pruneRevisions deletes the oldest unused revisions beyond revisionHistoryLimit.
// Revisions in status or on any observed member, including deleting ones, are kept.
// Age follows creation order: a rollback reuses its revision without renumbering it.
// Pruning a revision that was rolled back to is safe because ensureRevision recreates it.
func (r *Reconciler) pruneRevisions(ctx context.Context, parent *agents.SessionService, snapshot []agents.Sandbox, status *agents.SessionServiceStatus) error {
	if satisfied, _, _ := r.Expectations.SatisfiedExpectations(expectationKey(parent)); !satisfied {
		return nil
	}
	var revisions appsv1.ControllerRevisionList
	if err := r.List(ctx, &revisions, client.InNamespace(parent.Namespace), client.MatchingFields{revisionUIDIndex: string(parent.UID)}); err != nil {
		return fmt.Errorf("list SessionService revisions: %w", err)
	}
	inUse := sets.NewString(status.CurrentRevision, status.UpdateRevision)
	for i := range snapshot {
		inUse.Insert(snapshot[i].Labels[sessionbinding.SessionServiceRevisionLabel])
	}
	var unused []*appsv1.ControllerRevision
	for i := range revisions.Items {
		revision := &revisions.Items[i]
		if owned(parent, revision) && revision.DeletionTimestamp.IsZero() && !inUse.Has(revision.Name) {
			unused = append(unused, revision)
		}
	}
	if len(unused) <= revisionHistoryLimit {
		return nil
	}
	sort.Slice(unused, func(i, j int) bool {
		if unused[i].Revision != unused[j].Revision {
			return unused[i].Revision > unused[j].Revision
		}
		return unused[i].Name < unused[j].Name
	})
	var err error
	for _, revision := range unused[revisionHistoryLimit:] {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(err, ctxErr)
		}
		if deleteErr := r.Delete(ctx, revision, client.Preconditions{UID: &revision.UID}); client.IgnoreNotFound(deleteErr) != nil {
			err = errors.Join(err, fmt.Errorf("delete SessionService revision %s: %w", revision.Name, deleteErr))
			continue
		}
		logf.FromContext(ctx).V(1).Info("Pruned SessionService revision", "revision", revision.Name)
	}
	return err
}

func provisionRevisionName(parent *agents.SessionService, data []byte) string {
	hash := sha256.Sum256(append([]byte(string(parent.UID)+"\x00"), data...))
	return revisionPrefix(parent) + fmt.Sprintf("%x", hash[:6])
}

func revisionPrefix(parent *agents.SessionService) string {
	name := parent.Name
	if len(name) > 40 {
		name = name[:40]
	}
	hash := sha256.Sum256([]byte(parent.UID))
	return strings.TrimRight(name, "-.") + fmt.Sprintf("-%x-", hash[:4])
}

// calculateStatus reports live members, including draining members. Retirement
// intent does not change the public meaning of Replicas or ReadyReplicas.
func calculateStatus(parent *agents.SessionService, snapshot []agents.Sandbox) *agents.SessionServiceStatus {
	status := parent.Status.DeepCopy()
	status.ObservedGeneration = parent.Generation
	status.Replicas = 0
	status.ReadyReplicas = 0
	status.Selector = labels.SelectorFromSet(map[string]string{sessionbinding.SessionServiceUIDLabel: string(parent.UID)}).String()
	for i := range snapshot {
		sbx := &snapshot[i]
		if !effectiveMember(parent, sbx) {
			continue
		}
		status.Replicas++
		if readyMember(sbx) {
			status.ReadyReplicas++
		}
	}
	return status
}

// memberRevisions separates rollout candidates from occupied capacity.
// Candidates exclude deleting, terminal and draining members.
type memberRevisions struct {
	// old contains candidates from other revisions.
	old []*agents.Sandbox
	// updated contains candidates from the target revision.
	updated []*agents.Sandbox
	// updatedReady counts Ready members in updated.
	updatedReady int32
	// occupied counts effective or draining members. Draining members keep
	// their slot until deletionTimestamp is observed.
	occupied int32
	// ready counts Ready candidates used to budget retirements.
	ready int32
}

func observeMemberRevisions(parent *agents.SessionService, revision string, snapshot []agents.Sandbox) memberRevisions {
	var members memberRevisions
	for i := range snapshot {
		sbx := &snapshot[i]
		if !owned(parent, sbx) || !sbx.DeletionTimestamp.IsZero() {
			continue
		}
		effective := effectiveMember(parent, sbx)
		draining := sbx.Annotations[sessionbinding.StateAnnotation] == stateDraining
		if effective || draining {
			members.occupied++
		}
		if !effective || draining {
			continue
		}
		if readyMember(sbx) {
			members.ready++
		}
		if sbx.Labels[sessionbinding.SessionServiceRevisionLabel] != revision {
			members.old = append(members.old, sbx)
			continue
		}
		members.updated = append(members.updated, sbx)
		if readyMember(sbx) {
			members.updatedReady++
		}
	}
	return members
}

func desiredReplicas(parent *agents.SessionService) int32 {
	if parent.Spec.Replicas == nil {
		return 1
	}
	return *parent.Spec.Replicas
}

func effectiveMember(parent *agents.SessionService, sbx *agents.Sandbox) bool {
	if !owned(parent, sbx) || !sbx.DeletionTimestamp.IsZero() {
		return false
	}
	switch sbx.Status.Phase {
	case agents.SandboxSucceeded, agents.SandboxFailed:
		return false
	}
	return true
}

func readyMember(sbx *agents.Sandbox) bool {
	return sbx.Status.Phase == agents.SandboxRunning && meta.IsStatusConditionTrue(sbx.Status.Conditions, string(agents.SandboxConditionReady))
}

// scaleUp creates from the current template and Revision. GenerateName deliberately
// provides no create idempotency: an unknown result can leave an extra member.
func (r *Reconciler) scaleUp(ctx context.Context, parent *agents.SessionService, revision string, count int64) error {
	for i := int64(0); i < count; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		sbx := newMember(parent, revision)
		if err := r.Create(ctx, sbx); err != nil {
			return fmt.Errorf("create SessionService member with prefix %s: %w", sbx.GenerateName, err)
		}
		// Observation runs in Reconcile, serialized for this parent, so the
		// returned generated name is registered before the next observation.
		r.Expectations.ExpectScale(expectationKey(parent), expectations.Create, sbx.Name)
		logf.FromContext(ctx).Info("created SessionService member", "sandbox", sbx.Name, "sandboxUID", sbx.UID, "revision", revision)
	}
	return nil
}

func newMember(parent *agents.SessionService, revision string) *agents.Sandbox {
	creation := parent.Spec.SandboxTemplateSpec.DeepCopy()
	template := creation.Template
	if template.Labels == nil {
		template.Labels = map[string]string{}
	}
	template.Labels[sessionbinding.SessionServiceUIDLabel] = string(parent.UID)
	template.Labels[sessionbinding.SessionServiceRevisionLabel] = revision
	annotations := maps.Clone(template.Annotations)
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[sessionbinding.BindingsAnnotation] = "{}"
	delete(annotations, sessionbinding.StateAnnotation)
	// The Gateway needs a per-member token even when no runtime is injected.
	annotations[agents.AnnotationRuntimeAccessToken] = runtimeconfig.NewDefaultAccessToken()
	return &agents.Sandbox{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName:    memberPrefix(parent),
			Namespace:       parent.Namespace,
			Labels:          maps.Clone(template.Labels),
			Annotations:     annotations,
			Finalizers:      []string{sessionbinding.SessionRetentionFinalizer},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(parent, controllerKind)},
		},
		Spec: agents.SandboxSpec{
			PauseStrategy:      creation.PauseStrategy,
			PersistentContents: creation.PersistentContents,
			Runtimes:           creation.Runtimes,
			Probes:             creation.Probes,
			AutoPausePolicy:    creation.AutoPausePolicy,
			Lifecycle:          creation.Lifecycle,
			StartupMode:        creation.StartupMode,
			EmbeddedSandboxTemplate: agents.EmbeddedSandboxTemplate{
				Template:             template,
				VolumeClaimTemplates: creation.VolumeClaimTemplates,
			},
		},
	}
}

// memberPrefix is only a readable prefix; owner UID and labels establish identity.
func memberPrefix(parent *agents.SessionService) string {
	name := parent.Name[:min(len(parent.Name), 40)]
	return strings.TrimRight(name, "-.") + "-"
}

// scaleDown marks excess members draining within replica and Ready budgets.
// Rollouts and ordinary scale-down use the same intent-only protocol.
// Reconcile reaches this function only when it cannot first create target members.
func (r *Reconciler) scaleDown(ctx context.Context, parent *agents.SessionService, updateRevision string, members memberRevisions, desired int32, availableSlots int64, uncertainDrainUIDs sets.String) (changed bool, err error) {
	// Calculate this reconcile's removal limit and availability budgets.
	removalBudget := int64(len(members.old)+len(members.updated)) - int64(desired)
	if removalBudget <= 0 {
		return false, nil
	}
	updatedCount := int64(len(members.updated))
	if updatedCount < int64(desired) {
		// Reclaim excess capacity, or one full slot, before creating next round.
		reclaim := max(int64(1), -availableSlots)
		removalBudget = min(removalBudget, reclaim)
	}
	updatedSurplus := max(updatedCount-int64(desired), int64(0))
	overCapacityReclaim := max(-availableSlots, int64(0))
	readyBudget := members.ready - desired

	// Prepare candidates from the same observation used for conditional writes.
	candidates := make([]*agents.Sandbox, 0, len(members.old)+len(members.updated))
	candidates = append(candidates, members.old...)
	candidates = append(candidates, members.updated...)
	// Binding emptiness only affects priority, never whether retirement can start.
	emptyBindings := make(map[*agents.Sandbox]bool, len(candidates))
	for _, sbx := range candidates {
		records, err := sessionbinding.Decode(sbx.Annotations)
		emptyBindings[sbx] = err == nil && len(records) == 0
	}
	sortScaleDownCandidates(candidates, updateRevision, emptyBindings)

	key := expectationKey(parent)
	for _, sbx := range candidates {
		if removalBudget <= 0 {
			break
		}
		uid := string(sbx.UID)
		if len(uncertainDrainUIDs) > 0 && !uncertainDrainUIDs.Has(uid) {
			continue
		}
		ready := readyMember(sbx)
		isUpdated := sbx.Labels[sessionbinding.SessionServiceRevisionLabel] == updateRevision
		if isUpdated {
			// Preserve desired new-version members. Reclaim an unready one only
			// when over capacity, without sacrificing a Ready old member.
			surplus := updatedSurplus > 0
			reclaimUnready := overCapacityReclaim > 0 && !ready
			if !surplus && !reclaimUnready {
				continue
			}
		} else {
			// An unready replacement cannot authorize retirement of desired old members.
			// Excess old members can still be removed when replicas are reduced.
			replacementUnready := updatedCount > 0 && members.updatedReady == 0
			oldWithinDesired := len(members.old) <= int(desired)
			if desired > 0 && replacementUnready && oldWithinDesired {
				continue
			}
		}
		if ready && readyBudget <= 0 {
			continue
		}
		// The Session stage diagnoses malformed bindings and blocks deletion;
		// quantity decisions only publish intent and consume retirement budgets.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return changed, errors.Join(err, ctxErr)
		}
		memberErr := r.startDrain(ctx, sbx)
		if memberErr != nil {
			err = errors.Join(err, memberErr)
		}
		switch {
		case memberErr == nil:
			logf.FromContext(ctx).V(1).Info("Started draining member", "sandbox", sbx.Name, "sandboxUID", uid)
			if r.recorder != nil {
				r.recorder.Eventf(parent, corev1.EventTypeNormal, "DrainStarted", "Started draining Sandbox %s (UID %s)", sbx.Name, uid)
			}
		case apierrors.IsNotFound(memberErr):
			// The member is already gone. Account for it against this snapshot below.
		default:
			if !drainWriteRejected(memberErr) {
				r.uncertainDrains.ExpectScale(key, drainAction, uid)
			}
			// A rejected retry does not resolve the original unknown write.
			// A conflict invalidates the shared snapshot for other candidates.
			return changed, err
		}
		// Count success and NotFound against the budget until observed:
		// the current snapshot may still count this member as Ready.
		r.Expectations.ExpectScale(key, drainAction, uid)
		r.uncertainDrains.ObserveScale(key, drainAction, uid)
		changed = true
		removalBudget--
		if ready {
			readyBudget--
		}
		if isUpdated && updatedSurplus > 0 {
			updatedSurplus--
		}
		if overCapacityReclaim > 0 {
			overCapacityReclaim--
		}
	}
	return changed, err
}

// Only an explicit API rejection proves that the drain write did not commit.
func drainWriteRejected(err error) bool {
	var status apierrors.APIStatus
	if !errors.As(err, &status) {
		return false
	}
	code := status.Status().Code
	return code >= http.StatusBadRequest && code < http.StatusInternalServerError
}

// sortScaleDownCandidates prefers empty bindings, then NotReady members, then
// old revisions, with names providing a deterministic final order.
func sortScaleDownCandidates(candidates []*agents.Sandbox, updateRevision string, emptyBindings map[*agents.Sandbox]bool) {
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if emptyBindings[a] != emptyBindings[b] {
			return emptyBindings[a]
		}
		if readyMember(a) != readyMember(b) {
			return !readyMember(a)
		}
		aUpdated := a.Labels[sessionbinding.SessionServiceRevisionLabel] == updateRevision
		bUpdated := b.Labels[sessionbinding.SessionServiceRevisionLabel] == updateRevision
		if aUpdated != bUpdated {
			return !aUpdated
		}
		return a.Name < b.Name
	})
}

// startDrain publishes retirement intent only; the Session stage owns bindings.
// Drain wins -> stale allocation conflicts on RV. Allocation wins -> this PATCH
// conflicts, so the next observation includes the newly allocated binding.
func (r *Reconciler) startDrain(ctx context.Context, box *agents.Sandbox) error {
	data, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid":             box.UID,
		"resourceVersion": box.ResourceVersion,
		"annotations":     map[string]string{sessionbinding.StateAnnotation: stateDraining},
	}})
	if err != nil {
		return fmt.Errorf("encode member %s drain patch: %w", box.Name, err)
	}
	next := &agents.Sandbox{ObjectMeta: metav1.ObjectMeta{Namespace: box.Namespace, Name: box.Name}}
	if err := r.Patch(ctx, next, client.RawPatch(types.MergePatchType, data)); err != nil {
		return fmt.Errorf("start draining member %s: %w", box.Name, err)
	}
	*box = *next
	return nil
}
