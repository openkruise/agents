---
title: Decouple SandboxSet scale-up concurrency from PoolAutoscaler startup-failure protection
authors: []
reviewers: []
creation-date: 2026-12-02
last-updated: 2026-12-02
status: provisional
see-also:
  - "/docs/proposals/20260106-sandboxset-autoscaler.md"
  - "/docs/proposals/20260827-sandboxset-scale-up-execution-coordination.md"
replaces: []
superseded-by: []
---

# Decouple SandboxSet scale-up concurrency from PoolAutoscaler startup-failure protection

## Summary

`SandboxSet.spec.scaleStrategy.maxUnavailable` currently represents a startup-failure budget, not a limit on concurrent creations. It provides failure protection for PoolAutoscaler through the `ScalingLimited` condition, but does not cap the number of healthy Pending sandboxes. A scale-up burst can therefore overload the image registry.

This proposal separates the two responsibilities:

- SandboxSet controls **how to execute the target**: `maxUnavailable` limits concurrent Pending sandboxes in the pool, including `DirtyCreates` that the informer has not yet observed.
- PoolAutoscaler decides **whether to raise the target**: it reads `status.startupBlockedReplicas` and applies its own threshold before increasing the SandboxSet's `spec.replicas`.
- SandboxSet retains `ScalingLimited`, redefined to report when stuck Pending sandboxes occupy the entire creation quota. The condition is for diagnosis only; PoolAutoscaler no longer consumes it.

## Background

### Current calculation

The startup-failure budget was introduced by #910 (commit `7e3f61317`, *narrow maxUnavailable to startup-failure budget*). See the [original execution-coordination proposal](./20260827-sandboxset-scale-up-execution-coordination.md). The following describes the current implementation, distinct from the proposed semantics.

SandboxSet's [`calculateScaleDelta`](../../pkg/controller/sandboxset/sandboxset_controller.go) computes the number of creations for one reconcile:

```text
gap = spec.replicas - status.replicas
limit = resolve(maxUnavailable, base=spec.replicas, default=100%, roundUp=true)
headroom = max(limit - Failed - TimedOut - DirtyCreates, 0)
create = min(gap, headroom)  // Only for gap > 0; this limit does not affect scale-down.
```

- `Failed`: sandboxes in the SandboxSet's internal `Creating` group with `Ready=False` and reason `StartContainerFailed`, `PodCreateFailed`, or `Unschedulable`.
- `TimedOut`: sandboxes still Pending at or after `creationTimestamp + --max-pending-timeout`, currently 50 seconds by default.
- Failure is checked before timeout, so each sandbox counts only once.
- `DirtyCreates`: successful creations not yet observed by the informer. Creation expectations temporarily reserve their slots.
- A healthy Pending sandbox releases its slot as soon as the informer observes it, even if it is still pulling the image.

Here, `Failed` does not mean `status.phase=Failed`, and `Creating` is not a Sandbox phase. A Running but not Ready sandbox in a crash loop can belong to the `Creating` group and count as `Failed`.

SandboxSet's [`calculateScalingLimited`](../../pkg/controller/sandboxset/scaling_limited.go) publishes the condition:

```text
budget = max(resolve(maxUnavailable, base=max(status.replicas, 1), default=100%, roundUp=true), 1)
Failed + TimedOut >= budget -> ScalingLimited=True / StartupBudgetExhausted
otherwise                  -> ScalingLimited=False / StartupBudgetAvailable
```

SandboxSet does not read this condition itself. PoolAutoscaler's [`sandboxSetAllowsScaleUp`](../../pkg/controller/poolautoscaler/poolautoscaler_controller.go) stops further increases to `spec.replicas` when `ScalingLimited=True` is reported for the current generation. Both Capacity and Cron scale-up use this check; scale-down is unaffected. Missing, stale, or `Unknown` conditions fail open.

### Why the existing design uses a startup-failure budget

The existing logic addresses [Failure Scenario: Scale-up Throttling Trigger and Recovery](https://openkruise.io/kruiseagents/user-manuals/poolautoscaler#failure-scenario-scale-up-throttling-trigger-and-recovery) in the user manual.

An incorrect image, invalid configuration, insufficient schedulable resources, or exhausted quota can prevent many sandboxes from starting. The pool's available ratio stays low, so PoolAutoscaler's Capacity policy interprets the shortage as insufficient capacity and raises the target after each scale-up cooldown, potentially reaching `maxReplicas`.

More replicas do not resolve these failures. Further target increases create more sandboxes that cannot start. After recovery, the pool may be oversized and must shrink over successive scale-down cooldowns. With the current default Pending timeout of 50 seconds, the effective default scale-up cooldown is 60 seconds and the default scale-down cooldown is 300 seconds.

The current implementation therefore uses `maxUnavailable` as a startup-failure budget and exposes it through `ScalingLimited` to stop PoolAutoscaler from raising the target. It provides failure protection rather than concurrency control for healthy scale-up.

### Problem 1: Limited image-registry capacity requires scale-up concurrency control

Suppose the pool has 20 available sandboxes, `spec.replicas` increases from 20 to 50, and `maxUnavailable=5`:

1. The first reconcile creates five sandboxes.
2. Once the informer observes those five healthy Pending sandboxes, their slots are released and the next reconcile can create five more.
3. If earlier creations have not finished starting, successive reconciles can leave all 30 new sandboxes Pending and pulling images concurrently.

The field limits one reconcile's headroom but does not bound concurrency across the entire startup process. This burst can overwhelm a registry with limited capacity.

`scaleStrategy.maxUnavailable` should control concurrency in SandboxSet's scale-up execution: a sandbox holds its slot while Pending and releases it only when it leaves Pending.

### Problem 2: Replenishment concurrency and failure tolerance cannot share one field

| Scenario | Requirement |
| --- | --- |
| Limited image-registry capacity | Limit concurrent Pending sandboxes and replenish in batches. |
| ImageCache configured; image pull is not the main bottleneck | Fill the gap quickly, but stop PoolAutoscaler from raising the target when too many sandboxes cannot start. |

After restoring the concurrency semantics of `maxUnavailable`, continuing to use it as PoolAutoscaler's failure threshold would force users to set a small concurrency limit to obtain failure protection. This also slows replenishment in the ImageCache scenario. Conversely, when no concurrency limit is configured, the current failure budget is close to the entire observed pool size, so almost all sandboxes must be blocked before PoolAutoscaler stops.

Concurrency answers "how many sandboxes may start at once?" Failure tolerance answers "how many startup failures should stop further target increases?" These settings must be independent.

## Goals and non-goals

Goals:

- Make `maxUnavailable` bound Pending concurrency to protect the image registry and startup infrastructure.
- Let PoolAutoscaler consume the startup-blocked count through an independent setting, without depending on SandboxSet's concurrency configuration.
- Retain a diagnostic signal on SandboxSet showing whether stuck Pending sandboxes occupy the creation quota.

Non-goals:

- Automatically delete, replace, or restart sandboxes with startup failures, or add Sandbox failure reasons.
- Change the rolling update responsibilities of `updateStrategy.maxUnavailable`.
- Replace the Pending concurrency limit with CloneSet's accounting of all unavailable replicas.
- Change Capacity target calculation, Cron scheduling, cooldown-check ordering, or PoolAutoscaler's timeout and cooldown defaults.

## Proposal

### Responsibilities and data flow

```text
PoolAutoscaler computes the target
  -> Check startupBlockedReplicas against the independent failure threshold
  -> Update SandboxSet.spec.replicas
  -> SandboxSet creates within maxUnavailable, charging Pending + DirtyCreates
  -> SandboxSet updates startupBlockedReplicas for the next PoolAutoscaler decision

SandboxSet.ScalingLimited -> Diagnosis only; no controller consumes it
```

SandboxSet does not read PoolAutoscaler. PoolAutoscaler does not read SandboxSet's `maxUnavailable` or `ScalingLimited`, and does not scan Sandboxes or Pods to count failures itself.

### 1. Make maxUnavailable a Pending concurrency quota

```text
limit = resolve(maxUnavailable, base=spec.replicas, default=100%, roundUp=true)
inFlight = count(sandboxes in the Creating group with phase == Pending) + DirtyCreates
headroom = max(limit - inFlight, 0)
create = min(spec.replicas - status.replicas, headroom)  // Only for a positive gap.
```

- Every Pending sandbox holds a slot, whether healthy, failed, or timed out. A healthy sandbox releases its slot when it enters Running; it need not be Ready.
- Pending defines this proposal's startup-concurrency accounting boundary, covering scheduling, image pulls, and underlying instance startup. It does not promise a fixed QPM or imply that Running instances never access the registry.
- `DirtyCreates` retain their slots so informer lag does not permit additional creations prematurely. Once observed, a sandbox is accounted for by its Pending state without double-counting.
- Running but not Ready sandboxes, including crash loops, do not hold concurrency slots. They still belong to the `Creating` group and count toward `status.replicas`. They are not automatically deleted for being unready and do not create new gaps; with a fixed target, new creations remain bounded by `spec.replicas - status.replicas`.
- An unset `maxUnavailable` retains the 100% default and adds no limit to filling the gap. Scale-down is unaffected.
- Lowering the quota does not cancel existing creations. If observed Pending sandboxes exceed the new quota, replenishment stops until occupancy falls.

In the 20-to-50 example with `maxUnavailable=5`, existing Pending sandboxes must release slots before more can be created. Field comments and documentation must describe this as "the maximum number of concurrent Pending creations in the pool," not CloneSet's accounting of all unavailable replicas.

### 2. Add status.startupBlockedReplicas

Add `status.startupBlockedReplicas` (`int32`) as the current, deduplicated count of startup-blocked sandboxes:

```text
startupBlockedReplicas = count(sandboxes in the Creating group satisfying either condition)
  1. Ready=False with reason StartContainerFailed / PodCreateFailed / Unschedulable
  2. phase == Pending and now >= creationTimestamp + startupBlockedTimeout
```

- Check failure before timeout and count each sandbox once, preserving the current meaning of `Failed + TimedOut`.
- Failure accounting is not limited to Pending and includes Running but not Ready sandboxes in crash loops. Timeout accounting applies only to Pending. `startupBlockedTimeout` remains 50 seconds by default for PoolAutoscaler's failure protection.
- Exclude `DirtyCreates` and sandboxes outside the pool's accounting scope. This is not a cumulative counter.
- The count is independent of `maxUnavailable` and is published even when no concurrency limit is configured.
- Do not split failures and timeouts into two status fields. Breakdowns remain in logs, Events, and the condition message's Pending-only scope; that message does not describe all startup-blocked sandboxes.
- Publish the count with `status.replicas` and `status.observedGeneration` from the same observation. Compute deadlines separately for the count and condition, and use the earliest future deadline for `RequeueAfter`. After the count's 50-second deadline, the condition's 180-second check must still be scheduled. Reconstruct both deadlines from `creationTimestamp` after restart.

### 3. Retain ScalingLimited for diagnosis only

Retain the `ScalingLimited` condition type to report when startup-blocked Pending sandboxes occupy the entire creation quota:

```text
stuckPending = count(sandboxes in the Creating group with phase == Pending and either
                     a Ready startup-failure reason or
                     now >= creationTimestamp + scalingLimitedTimeout; deduplicated)
limit = resolve(maxUnavailable, base=spec.replicas, default=100%, roundUp=true)
ScalingLimited = True when stuckPending > 0 and stuckPending >= limit
otherwise False
```

- Configure `scalingLimitedTimeout` separately, with a default of 180 seconds. It does not share PoolAutoscaler's 50-second timeout setting.
- Compare against the total quota `limit`, not the remaining headroom after occupancy is subtracted.
- Exclude `DirtyCreates`. Healthy Pending sandboxes filling the quota represent normal concurrency control and do not make the condition True. Running sandboxes in crash loops are also excluded.
- No controller consumes the condition. It explains why SandboxSet cannot fill a gap when stuck Pending sandboxes hold its creation slots.
- Do not delete the type or remove existing conditions. The next reconcile overwrites them using the new definition, preserving standard condition transition-time semantics.
- Proposed reasons are `ScaleUpQuotaExhausted` and `ScaleUpQuotaAvailable`; their final names remain open for review.
- The message contains the stuck Pending count, total quota, and Pending failure/timeout breakdown. Retain the `ScalingLimited` Warning Event on transition to True, without emitting it every reconcile.

### 4. Give PoolAutoscaler an independent failure threshold

Add an optional field, provisionally named `spec.startupBlockedThreshold`, with proposed type `*intstr.IntOrString`. Place it at the spec's top level because both Capacity and Cron scale-up need this check.

The proposed integer form denotes a count; percentages resolve against SandboxSet's `status.replicas`, rounded up, with a minimum result of one. When unset, the gate is disabled and does not fall back to `maxUnavailable`. The field name and percentage semantics remain open for review.

```text
if the threshold is unset: allow scale-up
if status.observedGeneration != metadata.generation: fail open for stale status
threshold = max(resolve(startupBlockedThreshold,
                        base=max(status.replicas, 1), roundUp=true), 1)
if startupBlockedReplicas >= threshold and desiredReplicas > spec.replicas:
    desiredReplicas = spec.replicas
```

- Retain the current-generation status check and fail-open behavior for stale observations. No condition-generation check remains because the condition is no longer read.
- Gate both Capacity and Cron scale-up, never scale-down. Preserve the existing initial `minReplicas` bootstrap exception.
- Continue checking cooldown before the failure threshold. A blocked action neither updates the target nor records a successful scale-up.
- Deduplicate `ScaleBlocked` Events using PoolAutoscaler's own blocking decision, without reading a condition reason. Emit no repeated event while continuously blocked; reset the deduplication state after recovery.
- The condition and count intentionally cover different scopes. Running sandboxes in crash loops can reach the threshold and stop PoolAutoscaler from raising the target, while SandboxSet can still use Pending slots to fill the existing gap.

### 5. Configure the two timeouts independently

`startupBlockedReplicas` is a failure count for PoolAutoscaler decisions. `ScalingLimited` reports Pending quota occupancy for diagnosis. They use independent timeout settings:

| Purpose | Proposed parameter | Default | Effect |
| --- | --- | --- | --- |
| PoolAutoscaler startup-failure protection | Retain `--max-pending-timeout`, called `startupBlockedTimeout` here | 50 seconds, unchanged | SandboxSet uses it for `startupBlockedReplicas`; PoolAutoscaler continues using it for the Capacity cooldown lower bound. |
| SandboxSet condition | Add `--sandboxset-scaling-limited-timeout`, called `scalingLimitedTimeout` here | 180 seconds | Affects only Pending timeout classification for `ScalingLimited`; it is not passed to PoolAutoscaler. |

The new parameter name is provisional. Both deadlines start from the Sandbox's `creationTimestamp`, but they are configured independently. A single setting must not control both. Retain the existing `[15s, 3590s]` normalization range for `--max-pending-timeout`.

Explicit startup failures still count immediately. By default, a Pending sandbox without an explicit failure reason enters `startupBlockedReplicas` at 50 seconds and the condition's `stuckPending` count at 180 seconds. Neither timeout releases concurrency slots: a sandbox holds its slot as long as it remains Pending.

Keep [`resolveScaleUpCooldown`](../../pkg/controller/poolautoscaler/capacity.go) unchanged, using the PoolAutoscaler-side timeout:

```text
effectiveScaleUpCooldown = max(configuredOrDefault60s, startupBlockedTimeout + 10s)
```

The effective default Capacity scale-up cooldown therefore remains 60 seconds, independent of the SandboxSet condition's 180-second setting.

### Scenarios

The following values illustrate configuration responsibilities; they are not production recommendations:

| Scenario | Configuration | Behavior |
| --- | --- | --- |
| Limited image-registry capacity | `maxUnavailable=5` | Replenish from 20 to 50 in batches; existing Pending sandboxes must release slots before further creations. |
| ImageCache; prioritize fast replenishment | `maxUnavailable` unset; PoolAutoscaler failure threshold of 3 | Fill the existing gap without an additional concurrency limit; stop raising the target when the current-generation startup-blocked count reaches three. |
| Both controls needed | `maxUnavailable=5`; failure threshold of 3 | Concurrency is five. PoolAutoscaler stops target increases at three blockers; when stuck Pending sandboxes occupy all five slots, SandboxSet also stops creating and reports `ScalingLimited=True`. |

### Recovery and boundaries

SandboxSet does not automatically delete stuck Pending sandboxes. When the underlying failure is resolved and instances recover or are deleted, the next observation updates the counts accordingly. Concurrency slots are released, and PoolAutoscaler resumes its normal decision policy when the failure count falls below its threshold.

Increasing `maxUnavailable` adds creation headroom without changing PoolAutoscaler's failure threshold. Increasing or removing that threshold affects target decisions without releasing Pending occupancy. Neither setting substitutes for the other.

Existing scale-down prioritizes Pending sandboxes within revision priorities, releasing slots early. This concurrency limit is neither a fixed creation-request rate nor a limit on all underlying instances still terminating. Frequent scale-down/scale-up cycles can still cause repeated creation and deletion; document this boundary.

## API and implementation scope

| Object | Change |
| --- | --- |
| `SandboxSet.spec.scaleStrategy.maxUnavailable` | Change to a Pending concurrency quota and update the field comments. |
| `SandboxSet.status.startupBlockedReplicas` | Add one current-count field of type `int32`. |
| `SandboxSet.status.conditions[type=ScalingLimited]` | Retain the type; redefine it around stuck Pending sandboxes filling the quota. Reasons are provisional. |
| `PoolAutoscaler.spec.startupBlockedThreshold` | Add an independent optional threshold. Its name and percentage semantics remain open. |
| `--max-pending-timeout` | Retain the 50-second default and normalization rules for `startupBlockedReplicas` and the PoolAutoscaler cooldown lower bound. |
| `--sandboxset-scaling-limited-timeout` | Add a condition-only timeout with a 180-second default. The parameter name is provisional. |

Implementation will affect `api/v1alpha1/sandboxset_types.go`, `poolautoscaler_types.go`, and counting, scaling, events, and tests under `pkg/controller/sandboxset/` and `pkg/controller/poolautoscaler/`. Parameter registration and controller assembly must pass the two timeouts separately. For integer/percentage thresholds, the proposed validation accepts positive integers or percentages in `(0%, 100%]` and rejects invalid values explicitly.

Run `make generate manifests` when implementing API changes. This PR adds proposals only: no controller, API, generated-file, or metrics changes.

## Upgrade and compatibility

SandboxSet and PoolAutoscaler are registered in the same controller binary in `pkg/controller/controllers.go`. Implementation requires coordinated controller and CRD releases. Retain the original proposal as background rather than rewriting historical design material in this documentation change.

Release notes and the user manual must explain:

- `maxUnavailable` changes from a startup-failure budget to a Pending concurrency quota. Healthy replenishment becomes slower for users with small values; they must reassess their configuration.
- PoolAutoscaler no longer receives failure protection through `ScalingLimited` or `maxUnavailable`. Users relying on the current protection must configure the new independent threshold; an unset threshold does not block.
- `ScalingLimited` semantics and reasons change. Alerts depending on old reasons need adjustment. PoolAutoscaler's own condition with the same name, used for replica bounds, is unaffected.
- PoolAutoscaler's timeout remains 50 seconds by default and its effective default Capacity scale-up cooldown remains 60 seconds. Only the SandboxSet condition receives an independent 180-second default timeout.
- A missing new status field reads as zero. Stale counts do not block before a current-generation observation is available.

Rewrite the user manual's failure-scenario section to explain the independent threshold, fast replenishment settings, diagnostic entry points, and recovery without automatic deletion of stuck Pending sandboxes.

## Open questions

1. Should the PoolAutoscaler field be named `spec.startupBlockedThreshold`, with percentages resolved against `status.replicas`, rounded up, and a minimum result of one?
2. Should SandboxSet condition reasons be `ScaleUpQuotaExhausted` and `ScaleUpQuotaAvailable`?
3. Should the condition-only timeout parameter be named `--sandboxset-scaling-limited-timeout`? Its default is 180 seconds and it does not change PoolAutoscaler's 50-second setting.

## Test plan

The following defines the minimum validation scope for implementation. No code tests are run for this proposal-only change.

### SandboxSet

- Extend the existing `calculateScaleDelta` table: healthy Pending sandboxes hold slots; Running sandboxes release them; Running but not Ready instances consume no concurrency slot but create no additional gap; `DirtyCreates` hold slots without double-counting; creations never exceed the gap.
- Cover integer and percentage limits, rounding up, unset defaults, zero quotas, and stopped replenishment after a quota reduction.
- Cover Pending startup failures, Running crash loops, Pending timeouts, failure/timeout deduplication, exclusion of `DirtyCreates`, and independence from `maxUnavailable` in the startup-blocked count.
- Cover the condition when stuck Pending sandboxes fill the total quota, healthy Pending sandboxes fill it but the condition stays False, Running crash loops are excluded, zero blockers do not produce True, old reasons are overwritten, and transition Events are deduplicated.
- Cover requeue scheduling for both Pending deadlines and reconstruction after restart. A Pending sandbox without an explicit failure enters `startupBlockedReplicas` at 50 seconds but not the condition's timeout count; update the condition at 180 seconds.

### PoolAutoscaler and parameters

- An unset failure threshold allows scale-up. Integer and percentage thresholds block at the threshold; cover a zero observed-replica base and invalid configuration validation.
- Gate Capacity and Cron scale-up but never scale-down; preserve initial bootstrap exceptions and cooldown priority.
- Use current-generation counts and fail open for stale status. `ScalingLimited=True` alone does not block; Running crash loops reaching the count threshold can block.
- Deduplicate `ScaleBlocked` during continuous blocking and emit it again for a new blocking episode after recovery, without reading the condition.
- Keep the PoolAutoscaler-side 50-second default and existing normalization range; use a 180-second default for the condition. Changing either timeout does not change the other count. Changing the condition timeout does not affect the Capacity cooldown lower bound; the effective default scale-up cooldown remains 60 seconds.
