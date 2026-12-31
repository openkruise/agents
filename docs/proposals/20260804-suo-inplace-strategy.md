---
title: SandboxUpdateOps InplaceUpdate Update Strategy
authors:
  - "@mahe"
reviewers:
  - "@zhaomingshan"
  - "@AiRanthem"
  - "@furykerry"
creation-date: 2026-08-04
status: provisional
see-also:
  - "/docs/proposals/20251218-sandbox-inplace-update.md"
  - "/docs/proposals/20260616-create-suo-command.md"
---

# SandboxUpdateOps InplaceUpdate Update Strategy

## Table of Contents

- [Summary](#summary)
- [Motivation](#motivation)
- [Shared In-Place Update Engine](#shared-in-place-update-engine)
- [Claim-Time In-Place Update](#claim-time-in-place-update)
- [Explicit In-Place Upgrade](#explicit-in-place-upgrade)
- [SandboxUpdateOps Orchestration](#sandboxupdateops-orchestration)
- [Compatibility and Recovery](#compatibility-and-recovery)
- [Test Plan](#test-plan)
- [Implementation History](#implementation-history)

## Summary

`SandboxUpdateOps` (SUO) supports an `InplaceUpdate` strategy for changing
regular container images and resources, or Pod template labels and annotations,
without replacing an existing Pod. SUO sets the Sandbox's
`spec.upgradePolicy.type` to `InplaceUpdate` when it submits an upgrade. The
Sandbox then runs the explicit upgrade lifecycle, including any configured
`PreUpgrade` and `PostUpgrade` hooks.

Claim-time updates and explicit upgrades share the Pod update engine, but they
have different completion rules. The Claim path stays in `Running` and uses
`InplaceUpdate` and `Ready` to report the result and control delivery. The
explicit path enters `Upgrading` and reports its lifecycle result through the
`Upgrading` condition. The engine does not decide either outcome on its own.

## Motivation

`SandboxClaim.spec.inplaceUpdate` lets a Claim customize a pooled Sandbox before
delivery. This path must stay in `Running`: sandbox-manager does not treat an
`Upgrading` Sandbox as available for normal delivery. An operator-driven batch
upgrade instead needs lifecycle hooks, a visible upgrade phase, and progress
that SUO can aggregate from Sandbox objects without reading Pods.

| | Claim-time update | Explicit in-place upgrade |
|---|---|---|
| Selection | No explicit upgrade policy | `spec.upgradePolicy.type: InplaceUpdate` |
| Typical trigger | `SandboxClaim.spec.inplaceUpdate` | An SUO with `spec.updateStrategy.type: InplaceUpdate` |
| Phase during update | `Running` | `Upgrading` |
| Controller entry point | `EnsureSandboxUpdated` | `EnsureSandboxUpgraded` |
| Upgrade hooks | No | `PreUpgrade` and `PostUpgrade`, if configured |
| Result consumed by | Claim delivery via `Ready` and `InplaceUpdate` | SUO aggregation via `Upgrading` |

The Sandbox spec, not the SUO tracking label, selects the lifecycle. Reusing
only the `Running` path for SUO would lose the explicit upgrade phase and hook
sequencing. Moving Claims into `Upgrading` would change the delivery contract.

## Shared In-Place Update Engine

### Validation and Writes

`handleInPlaceUpdateCommon` checks for the Pod's template-hash label, compares
the target's immutable hash with the Sandbox's recorded baseline when present,
and parses the Pod's update state. These checks run before the engine decides
whether the Pod revision already matches the target. A matching revision alone
therefore does not bypass validation or establish completion.

The immutable hash excludes template labels and annotations and the image and
resource fields of regular and init containers. Fields such as commands,
arguments, environment variables, volumes, and container probes are part of
the immutable baseline. The hash is not a field support list: the Pod updater
only updates regular containers, and SUO separately checks for init container
changes. An immutable hash mismatch rejects the entire target before any Pod
write, including otherwise supported changes in the same target.

When the target needs a resource update, the engine checks that the resize
would not change the Pod's QoS class. It does not resize just to make the Pod
spec match exactly when that spec already covers the target resources. The
shared engine emits `MemoryDownscaleSkipped` when it skips a memory downscale;
this does not mean that the Claim API accepts memory downscales.

When both writes are needed, the updater resizes the Pod first, then patches
images, template metadata, the target revision, and any update state needed for
completion checks. Only `NotFound` from `pods/resize` triggers the compatibility
path that patches resources directly. Admission rejections such as
`NodeCapacity` or `UnsupportedPlatform` do not trigger that fallback. If the
direct resource patch returns `Invalid`, `Forbidden`, `BadRequest`, or
`MethodNotSupported`, the updater wraps the error as `ResizeNotSupportedError`.
A conflict or transient failure on the fallback path remains retryable.

### Runtime Observation

A successful API write is not proof that the new configuration is running. The
engine applies the same completion check to the Pod returned by the write and
to a Pod observed later at the target revision:

- **Images:** For new update records, the container must be running the target
  image recorded in `targetImage`. This allows correction back to the image
  already running without requiring a new `ImageID`. The runtime may report the
  target under another name. A target digest is therefore also compared with the
  digest in `ImageID`. For a target tag, a new container with a changed
  `ImageID` and a name other than the previous image completes the update. That
  is not enough once an image update was replaced on this Pod while its target
  was not reported as running, because the kubelet may still report that image.
  Older records that only store the previous `ImageID` still use the legacy
  comparison.
- **Resources:** When resize observation is pending, the actual container
  resources must cover the requirements in the Pod spec. If the resize is
  incomplete and the kubelet reports `Infeasible`, `Deferred`, or `Error`, the
  engine fails the current attempt rather than waiting for that resize state
  to recover.
- **Metadata:** A metadata-only write preserves existing update state. It can
  complete immediately when no image or resource observation is pending, but
  it cannot turn an unfinished update into a success. A metadata-only write
  does not register a new Pod resource-version expectation; other successful
  writes register the final Pod resource version.

A newer target can supersede an unfinished target on the same Pod. The updater
can carry forward unfinished image or resource observations that the new target
does not replace. For example, if a resize succeeds but the following patch
fails, a retry can recover the need to observe that resize from an existing
update record, a visible resize condition, legacy `status.resize`, or a
mismatch between actual and requested resources. If actual resource status is
absent and there is no other evidence of a resize, the missing status alone
does not establish that a resize is pending.

### Step Results and Error Classes

The step result describes progress in the current reconcile. The error class
applies only when there is an error. Neither defines the Sandbox phase.

| Step result | Error class | Meaning |
|---|---|---|
| `Succeeded` | None | The engine has no remaining configuration change to observe. The caller still applies its own readiness and lifecycle checks. |
| `InProgress` | None | The update has not taken effect yet. For example, the container is still pulling the target image. |
| `InProgress` | `InplaceUpdateRetryable` | Retry a transient or otherwise unclassified error, such as a conflict, API throttling, a timeout, or a network error. |
| `Failed` | `InplaceUpdateRejected` | Reject the current attempt. Examples include a missing Pod template-hash label, an immutable hash mismatch, invalid update state, a QoS change, a permanent API rejection, or a kubelet resize failure as described above. |
| `Failed` | `InplaceUpdateUnsupportedResize` | The updater returned `ResizeNotSupportedError`. |

`ClassifyError` honors an existing classification. Classified errors preserve
the underlying cause. A `Failed` result stops the current attempt. It does not set
`Phase=Failed` or prevent a later target from being reconciled. Callers report
the original terminal error context in their condition messages, subject to
message length limits. `ImmutableTemplateMismatch` is a Claim condition reason
for a specific `InplaceUpdateRejected` error, not another error class.

## Claim-Time In-Place Update

The Sandbox remains in `Running`. While the engine is waiting or retrying a
write, the controller sets both `InplaceUpdate` and `Ready` to
`False/InplaceUpdating`. Once the engine succeeds, the controller records
`InplaceUpdate=True/Succeeded`; delivery still requires the Sandbox to be ready.

### Claim Delivery After an In-Place Failure

| Failure | `InplaceUpdate` condition | Effect on delivery |
|---|---|---|
| Immutable hash mismatch | `False/ImmutableTemplateMismatch` | The controller rejects the entire target, but readiness still comes from the existing Pod. A ready Pod may be delivered with its existing configuration; an unready Pod still waits. |
| Other rejection, including missing template hash, invalid update state, QoS change, or resize failure | `False/InplaceUpdateRejected` | The controller sets `Ready=False/InplaceUpdateRejected` and skips Pod status synchronization and probe reconciliation. |
| Unsupported resize | `False/UnsupportedResize` | The controller sets `Ready=False/UnsupportedResize` and skips Pod status synchronization and probe reconciliation. |

For a newly detected immutable mismatch, the controller resets `Ready` to
`False/PodReady` with an empty message to clear a stale in-place failure reason.
Normal Pod synchronization then reflects the existing Pod's readiness in the
same reconcile. `InplaceUpdate`, not `Ready`, reports the mismatch, and the
controller also emits an `InplaceUpdateFailed` warning Event.

On the normal synchronization path, the controller updates Pod readiness and
identity before reconciling Sandbox probe configuration. A probe reconciliation
error triggers a retry without preventing the preceding Pod status update.
Sandbox probe configuration is separate from probes in the Pod template, which
are subject to the immutable hash check.

The Claim readiness wait first checks `ObservedGeneration`. It then fails fast
on a blocking `Ready` reason such as `InplaceUpdateRejected` or
`UnsupportedResize`, returning the condition message. Otherwise, it waits while
`InplaceUpdating` is active, and checks Sandbox availability and Pod IP before
delivery. It does not fail fast on `ImmutableTemplateMismatch` or on an
`UnsupportedResize` reason found only on `InplaceUpdate`.

When the Pod revision matches the target and the controller already has a
terminal `InplaceUpdate` result, the Claim path reuses that result without
calling the engine or rewriting `Ready`. A reused `InplaceUpdateRejected` or
`UnsupportedResize` result still skips Pod status and probe reconciliation.
In particular, it does not backfill `Ready=False` on historical objects that
have `InplaceUpdate=False/UnsupportedResize` together with `Ready=True`. The
legacy `Failed` reason remains recognized for reuse but does not block normal
Pod status synchronization. A new policy-less template revision clears the
old `InplaceUpdate` condition, not `Ready` itself.

## Explicit In-Place Upgrade

A template revision change on a `Running` Sandbox with an explicit
`InplaceUpdate` policy enters `Upgrading`. The controller resets the old
`Upgrading` condition on entry. The explicit lifecycle does not use a prior
Claim-path `InplaceUpdate` result to decide whether the upgrade succeeded.

```text
Enter Upgrading
  -> PreUpgrade (if configured)
  -> UpgradePod: apply and observe the target, wait for Pod Ready,
                 synchronize Pod identity, and initialize the runtime
  -> PostUpgrade (if configured)
  -> Upgrading=True/Succeeded; Phase=Running; Ready=True
```

The `UpgradePod` step calls the shared engine when an existing Pod is present.
With no Pod, it uses the create path instead. An in-place failure on an existing
Pod does not trigger that create path or automatically replace the Pod. After
the engine reports success, the controller waits for the Pod to be ready and
completes runtime initialization before starting `PostUpgrade`. The Pod step
emits `UpgradePodInplaceUpdate` on success; the upgrade itself ends only after
`PostUpgrade` completes.

A terminal engine failure, including an immutable hash mismatch, sets
`Upgrading=False/UpgradePodFailed` with the error message and emits an
`UpgradePodFailed` warning Event. The Sandbox stays in `Upgrading`, and the
failed step does not proceed to runtime initialization or `PostUpgrade`. The
Claim delivery exception does not apply. A direct Sandbox edit can reach
`PreUpgrade` before the engine rejects an invalid target at `UpgradePod`; SUO's
preflight check is a separate safeguard.

## SandboxUpdateOps Orchestration

- **Selection:** SUO matches Sandboxes in its namespace. `Running` is the
  default state filter; selecting a paused candidate requires explicitly
  including `Paused`. `Upgrading` is implicitly included. SUO skips deleting
  Sandboxes, terminal Sandbox phases, SandboxSet-owned pool members, and
  targets owned by another active SUO. It keeps tracking its own targets
  across transient phases.
- **Candidate validation:** Before patching a candidate with an inline template
  and a nonempty patch, SUO applies the strategic merge patch in memory. It
  rejects changes to init containers and, if a baseline is recorded, changes
  to the immutable hash. It counts a rejected candidate as failed and emits
  `ValidationFailed` without patching that Sandbox or its Pod. This is a
  per-candidate controller check, not an admission-time field allowlist. The
  update webhook rejects changes to or from the `InplaceUpdate` strategy type
  on an existing SUO.
- **Dispatch:** SUO submits the template and the explicit upgrade policy for
  an upgrade. A target that already matches the requested configuration may
  be skipped without running an upgrade. To start new targets, SUO subtracts
  both updating and failed counts from `maxUnavailable`. The default budget
  is one Sandbox. Pausing the SUO stops new submissions and the second-stage
  template patch, but does not roll back work already submitted.
- **Paused Sandboxes:** A fully paused Sandbox first receives a resume trigger
  and resumes with its old template. Once the controller reports
  `ResumeSucceed`, SUO applies the target template and removes the trigger.
  This second-stage patch does not take another concurrency slot. After a
  successful upgrade, a Sandbox that still has `spec.paused: true` returns to
  pause through its normal lifecycle.
- **Aggregation:** SUO reads Sandbox objects, not Pods. For a tracked Sandbox,
  it waits for the current generation to be observed, counts
  `Upgrading=True/Succeeded` as updated, and counts known failure reasons such
  as `UpgradePodFailed` or `PostUpgradeFailed` as failed. There is separate
  handling for changes already applied without an upgrade. The Claim-path
  `InplaceUpdate` condition does not determine SUO progress.

```text
Pending -> Updating -> Completed  when all counted targets are updated
                    -> Failed     when all counted targets are terminal
                                  and at least one failed
```

The operation can remain `Updating` if failures consume the entire
`maxUnavailable` budget while candidates remain. `Completed` and `Failed` are
terminal SUO phases; the SUO stops dispatching work in either phase.

SUO marks tracked failures and tries to remove the failure marker and clear
`spec.upgradePolicy` for successful targets during reconciliation. Deletion
removes the tracking label and, for an upgrade operation, the resume trigger.
It can also clear a successful upgrade's remaining policy, but preserves the
policy of an unfinished upgrade. Neither completion nor deletion restores the
old template or removes lifecycle hooks from the Sandbox spec.

## Compatibility and Recovery

- **API compatibility:** `InplaceUpdate` is an additive value in the SUO strategy
  and Sandbox upgrade policy enums. The Claim path still runs without an
  explicit policy and uses the existing readiness contract. The controller
  continues to recognize legacy `Failed` conditions and image tracking records
  that store only an `ImageID`.
- **Correcting an unfinished upgrade:** An unpullable image can keep the Pod
  update in progress. Correct the target to let the engine reconcile a new
  revision on the existing Pod. If a prior SUO still owns the target, remove
  that operation before submitting a replacement SUO. An operator can choose
  `Recreate` instead when Pod replacement is acceptable. Deleting an SUO alone
  is not a rollback, and a new SUO does not guarantee a fresh hook lifecycle.
  When the target Pod template changes during an upgrade, the controller can
  resume from the failed step if the `SandboxUpgradeResumeFromFailedStep`
  feature gate is enabled (Alpha, enabled by default). If the gate is disabled,
  the controller starts again at `PreUpgrade`.
- **Observation limits:** An accepted patch does not guarantee that the kubelet
  or runtime will converge. Recovery from a partial write depends on the
  update state or resize evidence visible to the controller. Pod identity
  preservation also does not imply uninterrupted container execution.
- **Out of scope:** There is no general per-Sandbox in-place upgrade deadline
  from an SUO `timeoutSeconds` field, no operation-UID-based `status.upgradeProgress`
  protocol, and no exactly-once hook execution guarantee. Hook-specific and
  installer-specific timeouts are separate mechanisms.

## Test Plan

- [Claim controller tests](../../pkg/controller/sandbox/core/common_control_test.go):
  cover delivery on an immutable mismatch, other terminal failures, reuse of
  historical outcomes, and correction in a later round.
- [Shared engine tests](../../pkg/controller/sandbox/core/common_inplace_update_handler_test.go)
  and [Pod updater tests](../../pkg/utils/inplaceupdate/inplace_update_test.go):
  cover error classification, a newer target replacing an unfinished one, and
  retry after a successful resize followed by a failed metadata patch.
- [Upgrade controller tests](../../pkg/controller/sandbox/core/upgrade_control_test.go):
  cover the `UpgradePod` branches, including not advancing when an immutable
  hash mismatch fails an explicit upgrade.
- [SUO controller tests](../../pkg/controller/sandboxupdateops/sandboxupdateops_controller_test.go)
  and [SUO patch tests](../../pkg/controller/sandboxupdateops/patch_test.go):
  cover candidate validation, upgrade policy assignment, result aggregation,
  concurrency limits, and policy cleanup.
- [Claim E2E scenarios](../../test/e2e/inplaceupdate_claim_test.go): exercise
  combined updates, metadata changes, the immutable mismatch exception, and
  rejection of a QoS change without delivering the old Pod as an updated one.
- [Upgrade E2E scenarios](../../test/e2e/inplaceupdate_upgrade_test.go):
  exercise same-Pod upgrades with hooks, waiting on an unpullable image, and
  recovery through a corrected target or a replacement strategy. Cluster
  testing remains necessary to verify image and resize observation across
  Kubernetes versions and container runtimes.

## Implementation History

- 2026-08-04: The initial implementation reused the policy-less `Running` path.
- 2026-08-07: A dedicated `InplaceUpdate` policy moved SUO upgrades into the
  explicit upgrade lifecycle and enabled upgrade hooks.
- The subsequent refactor unified Pod writes and completion checks, allowed
  newer targets to supersede unfinished ones, and clarified which Claim-time
  failures block delivery.

Related proposals: [Sandbox In-Place Update](20251218-sandbox-inplace-update.md)
and [Create SUO Command](20260616-create-suo-command.md).