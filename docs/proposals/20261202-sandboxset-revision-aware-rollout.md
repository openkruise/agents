---
title: Revision-aware replenishment and rolling updates for SandboxSet
authors: []
reviewers: []
creation-date: 2026-12-02
last-updated: 2026-12-02
status: provisional
see-also:
  - "/docs/proposals/20260123-sandbox-template.md"
  - "/docs/proposals/20260827-sandboxset-scale-up-execution-coordination.md"
replaces: []
superseded-by: []
---

# Revision-aware replenishment and rolling updates for SandboxSet

## Summary

A SandboxSet maintains a pool of prewarmed sandboxes that users can claim. During a rolling update, claims change how many sandboxes of each revision remain in the pool, but they should not advance the rollout. This proposal separates the two: `currentRevision` and `updateRevision` identify which revisions the controller can use to replenish the pool, while `rolloutUpdatedReplicas` tracks how many pool slots the controller has authorized to switch to the target revision. `updateStrategy.maxUnavailable` governs the pace of that switch. Replenishment fills claim-driven gaps according to the inventory target for each revision.

Inline templates and `templateRef` follow the same rollout rules. For an inline template, the controller creates an immutable SandboxTemplate. With `templateRef`, the controller uses an existing immutable SandboxTemplate directly, without copying it.

## Background and scope

Today, the controller computes `status.updateRevision` from the latest template and writes the template object's name to `status.currentRevision`. The latter does not identify the previous stable revision, and the two fields are not directly comparable. The rolling update budget limits how many available sandboxes of the old revision the controller proactively deletes. However, [`scaleUp`](../../pkg/controller/sandboxset/sandboxset_controller.go#L179-L190) always creates sandboxes from `updateRevision`, whether it is replacing a sandbox as part of the rollout or filling a gap left by a claim.

For example, with `replicas=100` and `updateStrategy.maxUnavailable=1`, the controller stops proactively deleting sandboxes of revision A if the first sandbox of revision B fails to start. But if users then claim the remaining 99 A sandboxes, the controller still tries to fill the gaps with B, potentially leaving no available inventory of A.

This proposal changes revision selection and controller-initiated rollout behavior only for **unclaimed sandboxes in a SandboxSet pool**. Claimed sandboxes do not participate. The proposal does not introduce a user-managed `partition` or `maxSurge`, or change the behavior of `scaleStrategy.maxUnavailable`, PoolAutoscaler, or the cold-start path.

## Revision model

The proposal borrows `currentRevision` and `updateRevision` from CloneSet, but uses a different completion criterion. Seeing the new revision label on every sandbox does not prove that the new revision is available.

| Field | Proposed semantics |
| --- | --- |
| `status.currentRevision` | Identifies the baseline revision. It retains its value throughout the rollout and advances only after the controller confirms completion. When a pool is first created and has no previous revision, this field is initialized to the target revision. |
| `status.updateRevision` | Identifies the desired target revision. It uses the same identifier format as `currentRevision`, so the two fields can be compared directly. |
| `status.rolloutUpdatedReplicas` | The number of pool slots authorized to switch to the target revision in the current rollout. It applies only during a rollout and starts at `0`. At steady state it returns to `0` and may be omitted. It is not a cumulative count of creations, deletions, or successes. |
| `status.updatedReplicas` / `status.updatedAvailableReplicas` | Observed counts of target-revision sandboxes in the pool and of those that are available, respectively. These counts change as sandboxes are claimed or replaced, or as their `Ready` state changes. They are not used to reconstruct the number of authorized slots. |

Revision identifiers remain hash-based. In inline mode, the hash covers the effective configuration used to replenish the pool. In `templateRef` mode, the hash also includes the referenced template's name and unique identifier (UID), so switching to a different template is recognized as a revision change. Neither mode includes `replicas` or the rollout strategy in the hash. The controller records both revisions' template references in `status` as a name and UID within the same namespace. Replenishment must use the matching object; a replacement object with the same name is not the recorded revision. Because `currentRevision` currently stores a template name, changing it to a revision identifier requires an explicit API migration. Do not compare legacy values directly with the new identifiers. Callers that use `currentRevision` to look up the template should use the template reference instead. The reference field names will be decided during API review.

### Inline mode

- The SandboxSet's inline template and associated instance configuration are the inputs. For each distinct effective configuration, the controller creates a SandboxTemplate named `{sandboxSetName}-{revision}` and sets the SandboxSet as its owner. It reuses an existing object for the same revision without overwriting `spec`.
- A validating webhook makes `spec` immutable after the controller creates the SandboxTemplate. Normal metadata and status updates remain allowed. Before reusing a historical template, the controller verifies its ownership and configuration. A matching name alone does not establish that it is the correct snapshot.
- On an A → B rollout, the controller creates the SandboxTemplate for B and retains both the object and reference for A. Each sandbox uses the configuration for its selected revision, including when the controller replenishes the pool. The controller must not create a sandbox from the latest inline configuration and label it as A.

### `templateRef` mode

- `spec.templateRef` points to the **complete instance template**. The referenced SandboxTemplate's `spec` is immutable once the template is eligible for use. The existing Build Version transition from Draft to Submitted remains subject to its own lifecycle validation.
- The SandboxSet does not copy the referenced object. When `templateRef` switches from A to B, the stable revision still references A and the target revision references B directly. The controller reads revision-specific instance settings, including `probes`, from the corresponding SandboxTemplate. The SandboxSet's replica count and update strategy are not part of the template revision.
- When a SandboxSet is created in `templateRef` mode or migrates to it, the validating webhook rejects a nonempty `spec.probes` alongside `templateRef` and directs users to move the probes to the referenced template. Other instance settings supplied by SandboxTemplate must also have a single source. The implementation must define how each setting is read and defaulted, and which fields are mutually exclusive, without silently ignoring existing configuration. Revision calculation and sandbox creation must use the same resolved configuration.

### Deletion protection for in-use templates

Both modes follow the same rule: **the validating webhook rejects a `DELETE` request for a SandboxTemplate that still has a SandboxSet protection finalizer.** The webhook checks `metadata.finalizers` on the object being deleted and does not look up SandboxSets by `spec.templateRef`. During an A → B rollout, `spec.templateRef` already points to B, but A still backs `currentRevision` and cannot be deleted.

- **Protect before binding.** The SandboxSet controller adds a protection finalizer keyed by the SandboxSet's UID to the template. It records the corresponding revision reference in `status` only after the finalizer is in place. The controller cannot establish a new binding to a template that is already being deleted. Ownership of external templates does not change.
- **Unbind before removing protection.** When the rollout completes, the controller first switches `currentRevision` to B in `status`, then removes this pool's protection from A. When a SandboxSet is deleted, the controller removes that pool's protection from its templates. A shared template cannot be deleted until all pools have released their protection. Inline history cleanup skips templates that are still protected.
- **Handle concurrent binding and deletion.** The webhook blocks normal deletion requests, and the finalizer prevents direct removal of a protected template. Before replenishing the pool, the controller verifies the template UID and the presence of this pool's protection. If the template is missing, its UID does not match, or a required build artifact is unavailable, the controller stops replenishment for that revision and pauses the rollout. It must not substitute another revision.

## Rolling updates and replenishment

### Rollout state and inventory targets

Let `R = spec.replicas` and `U = status.rolloutUpdatedReplicas`, where `0 ≤ U ≤ R`.

| Stage | `currentRevision` | `updateRevision` | `U` | Inventory target |
| --- | --- | --- | --- | --- |
| A at steady state | A | A | `0` | All A |
| B detected, no slots authorized to switch | A | B | `0` | All A |
| Rollout in progress | A | B | `U` | `R - U` of A, `U` of B |
| Rollout to B complete | B | B | `0` | All B |

The controller uses `U` only when the two revisions differ. A temporary absence of A sandboxes, or the fact that every remaining sandbox is labeled B, is not enough to declare the rollout complete.

### Rolling update budget

`updateStrategy.maxUnavailable` limits the additional unavailability that the rollout may cause. It is separate from the budget for creating sandboxes to replenish the pool. Claims also reduce the pool's `Available` inventory, so the rolling update budget cannot prevent the inventory from falling below `R - maxUnavailable` due to claims. The controller applies these rules:

1. Convert `updateStrategy.maxUnavailable` to an integer budget `M` using the existing rules. Count unclaimed, `Available` sandboxes in the pool and compute `poolUnavailable = max(R - availableReplicas, 0)`. Slots not yet filled, sandboxes not yet `Available`, and claimed sandboxes do not count toward available inventory.
2. Authorize the next batch only after the target-revision inventory authorized so far is `Available`. The number of new slots authorized cannot exceed `min(R - U, max(M - poolUnavailable, 0))`. If the previous batch is incomplete, fails to start, or has not yet become `Available`, maintain the existing inventory targets without increasing B's target.
3. Persist the new `U` together with the rollout's target revision before carrying out the replacements implied by the new targets. If the write fails or the controller observes a different target revision, do not execute that batch. On restart, resume reconciliation from the persisted targets and observed inventory rather than inferring progress from the number of delete requests.
4. If space is needed for the target revision, remove only unclaimed old-revision sandboxes above their current target. Before deleting an `Available` sandbox, check the remaining unavailability budget. If a claim has already freed capacity for a slot, do not delete another sandbox for that slot. Keep the existing ownership checks when deletion races with a claim, and leave claimed sandboxes untouched.

The next batch depends on the `Available` inventory that the controller observes. If a B sandbox is claimed before the controller confirms availability, its disappearance is not proof that it was `Ready`. The controller first replenishes B to its target, which may delay the next batch. Allowing the rollout to advance when a sandbox briefly becomes `Available` and is immediately claimed would require reliably retaining evidence of confirmed availability. Neither the current inventory nor the number of claims is sufficient evidence.

### Replenishment by revision

- Calculate the shortfall for each revision from the persisted inventory targets. Then create sandboxes subject to the existing `scaleStrategy.maxUnavailable` and total pool capacity. Count sandboxes being created and create requests not yet observed by the informer against their respective revisions so that the same gap is not filled twice.
- Claiming an A sandbox does not increase `U` or B's inventory target. Retries and replacements for B fill only the slots already authorized for B. If startup failures in B exhaust the shared scale-up budget, replenishment of A may also be blocked temporarily. This proposal determines **which revision to create** without bypassing existing scale-up limits.
- For example, with `R=100` and `M=1`, authorizing the first B sandbox sets `U=1`. While B fails to start, the inventory target stays at `99 A + 1 B`. If users claim the 99 A sandboxes, those gaps must be filled with A; they do not become new slots for B.

### Completion and changes during rollout

- Complete the rollout only when `U=R`, the pool contains `R` available sandboxes of the target revision, and no other revisions remain to be replaced. In a single status write, advance `currentRevision` and its template reference and reset `U` to `0`. When `R=0`, do not promote a target revision whose availability has not been verified.
- If the target changes to C before A → B completes, keep A as the baseline, set C as the target, and reset `U` in the same status write. Stop replenishing B. Treat the remaining B sandboxes as excess inventory of a superseded revision, and continue to enforce the budget when proactively removing available sandboxes. If the target changes back to A, cancel the rollout and replenish from A again. Remove remaining B sandboxes within the same budget.
- If `replicas` changes during a rollout, scaling up does not automatically increase `U`; the new slots initially go to the baseline revision. On scale-down, cap `U` at the new `R`. Normal replenishment, scale-up, and scale-down do not count as controller-initiated rollout progress.

## Compatibility and validation

- For existing SandboxSets whose new revision state has not been initialized, do not infer the stable revision from the legacy `currentRevision` or from `updatedReplicas`. Initialize the new state only after confirming that the pool is at steady state and the corresponding template can be resolved and validated. For pools already rolling out or lacking a trustworthy previous configuration, do not guess or fabricate a historical template. Adopt the new model only after the legacy rollout completes or the pool is explicitly migrated.
- Existing SandboxSets with both `templateRef` and nonempty `spec.probes` retain their existing probe behavior until migration and can still update unrelated fields. To migrate, create a new template with the probes, then change the reference and clear `spec.probes` in one SandboxSet update. Admission allows this migration but rejects new conflicts. Adding validation must not cause the controller to immediately ignore legacy settings.
- Compare the effective instance configurations produced by the old and new resolution rules, not just whether fields are set together. For example, if an existing pool leaves `spec.probes` unset but its referenced template defines probes, switching to the complete-template model enables probes that were previously unused. If the effective configurations differ, require an explicit migration so that a controller upgrade alone does not change replenishment behavior.
- Test A → B in both modes: inline mode creates two immutable SandboxTemplates, `templateRef` mode creates no additional template, and both modes can replenish the pool from the stable revision.
- Verify that deletion of A is rejected after `spec.templateRef` switches to B while A is still protected. For shared templates, verify that deletion is still rejected after one pool releases its protection and is allowed after the last pool releases it. Cover races between binding and deletion, and deletion followed by recreation with the same name.
- With `R=100` and `M=1`, test failure of the first B sandbox followed by claims on all 99 A sandboxes. Also cover claims on both revisions, rapid claims before and after `Ready`, and controller restarts after the authorization is persisted, including cases where the cache has not yet observed create results. Verify that sandboxes are not created from the wrong revision and that slots are not authorized twice.
- Verify that the baseline advances and `U` resets only after B reaches its available inventory target. Also cover A → B → C, rollback to A, scaling during the rollout, and admission during migration of existing conflicting configurations.
