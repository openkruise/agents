---
title: Rolling limits for PoolAutoscaler capacity scaling
creation-date: 2027-01-01
last-updated: 2027-01-01
status: provisional
see-also:
  - "https://github.com/openkruise/agents/issues/975"
  - "/docs/proposals/20260106-sandboxset-autoscaler.md"
  - "/docs/proposals/20260827-sandboxset-scale-up-execution-coordination.md"
---

# Rolling limits for PoolAutoscaler capacity scaling

## Summary

Operators can limit how many replicas a `PoolAutoscaler` adds or removes
over a rolling period. Each direction can use a replica count, a percentage,
or both. The limits apply to capacity-driven changes to `SandboxSet.spec.replicas`.
Existing configurations keep their current behavior.

## Motivation

A cooldown controls how soon the autoscaler can act again. The first
recommendation after a burst can still shrink an idle pool from 500 to 20
replicas in one write. [Issue #975](https://github.com/openkruise/agents/issues/975)
asks for a way to spread that change over time.

### Goals

- Control growth and shrinkage independently across successive decisions.
- Keep the existing watermark calculation, cooldowns and
  [SandboxSet startup budget](./20260827-sandboxset-scale-up-execution-coordination.md).

### Non-Goals

Coordinating external writers, persisting history across controller restarts
and pacing individual Sandbox creations or deletions are outside this proposal.

## Proposal

### User Stories

In the [training pool example](./20260106-sandboxset-autoscaler.md#rolling-limits-for-capacity-scaling),
an operator can replenish a small pool quickly by allowing the larger of
100 replicas and 100% growth over five minutes. After a burst, the operator
can retain spare capacity by limiting removals to both 50 replicas and 20%
over five minutes.

### API

Add two optional fields to each of `spec.capacityPolicy.scaleUp` and
`spec.capacityPolicy.scaleDown`.

| Field | Behavior |
| --- | --- |
| `selectPolicy` | `Min` chooses the smallest remaining allowance and `Max` the largest. The controller uses `Max` when omitted. `Disabled` blocks capacity scaling in this direction, with or without rules. |
| `policies` | Atomic list of up to 10 rules per direction. An absent or empty list imposes no limit unless `Disabled` is set. |
| `policies[].type` | Required. Either `Replicas` or `Percent`. |
| `policies[].value` | Required positive `int32`. Percentages may exceed 100 in either direction. |
| `policies[].periodSeconds` | Required integer from 1 through 1800. Each rule has its own window. |

The CRD and validating webhook check both directions on create and update,
including rules retained under `Disabled`. Before limiting a capacity change,
the controller validates the selected direction. Invalid settings produce a
field error and prevent the write without consuming allowance or starting a cooldown.

### Rolling windows

For each rule, consider successful changes in `(now - periodSeconds, now]`.
Count all replicas added for scale-up and all replicas removed for scale-down.
A change in the opposite direction never restores spent allowance.

- For `Replicas`, subtract the sum charged in the window from `value`.
- For `Percent`, the allowance is `ceil(base × value / 100)`. A zero base
  permits one replica for scale-up before subtracting usage.

As older changes expire, the percentage base can shrink. Check every suffix
of the window that can remain while the proposed change still counts.
Start with the proposed change alone, using the current spec as the base.
Then scan from newest to oldest, grouping equal timestamps because they
expire together. For each group, use the replica count before its first
write as the base and subtract all same-direction usage from that group
onward. Take the smallest remainder across these cases.

For example, suppose a pool goes from 100 to 50 at second 0. At second 120
a 50% scale-up rule over 300 seconds would allow adding 50 using the original
base. At second 300 the decrease expires, leaving a base of 50 and an
allowance of 25. Limiting the new target to 75 at second 120 keeps the
window valid even if the controller makes no further writes.

Clamp each remainder to zero if exhausted. Apply `Min` or `Max` to the
remainders without adding them. Move toward the bounded recommendation
by at most that amount.

### Reconciliation and status

1. Keep the warm-up, replica bounds and cooldown checks. For an eligible
   capacity change, limit the delta from the current spec, then reapply
   the bounds. Even `Disabled` permits a necessary correction to
   `minReplicas` or `maxReplicas`. A triggered Cron policy takes precedence
   and bypasses capacity limits and cooldowns. The existing startup budget
   can still block any increase.
2. Report the final target in `status.desiredReplicas`. Keep
   `status.currentReplicas` from the observed SandboxSet status. When the
   limit changes the bounded target, report `ScalingLimited=True` with
   `ScaleUpRateLimited`, `ScaleDownRateLimited` or `ScalingDisabled`.
   Keep the original reason if the bounded target stays the same.
   If the startup budget blocks an increase, keep the current replica
   count and report `ScalingLimited=False` with reason `DesiredWithinRange`.
   The existing `ScaleBlocked` event explains the block.
3. Skip the patch if the request equals the current spec. With any rules
   or an explicit `Disabled`, compare the saved pre-write spec with the
   successful API response. Use the actual change for cooldowns,
   `lastScaleTime` and success events. A request from 500 to 450 that
   returns 475 consumes 25 removals. A response of 500 consumes nothing
   and starts no cooldown. Without rules or an explicit `Disabled`, a
   successful request still starts the cooldown and updates `lastScaleTime`.
4. While tracking history, record each nonzero change, including Cron and
   bound corrections, at response time before updating status. A status
   failure leaves the entry intact. A failed patch or missing response adds
   no entry. The next reconciliation checks expiry on the existing schedule.

When accounting uses the API response, admission can leave the count unchanged
or move it in the opposite direction. Either result can trigger another
Watch event if the object changed. For a capacity request, wait for the next
sample before retrying that direction. Continue reporting the computed
target in `status.desiredReplicas`. Count any actual change in its own
direction. This wait does not block Cron or the opposite direction. Removing
all rules and explicit `Disabled` settings restores the original behavior.
If admission keeps reversing a request, each new sample can still lead to
another attempt.

### History lifecycle

The capacity monitor keeps one ordered list of timestamps and before/after
counts for both directions. While either list of rules is nonempty, even
under `Disabled`, retain the last 1800 seconds. This lets a longer period
take effect independently of when the controller last pruned history.
Each rule still charges only its own period. External edits to the replica
count change the starting point for the next request without clearing history.

Suspension alone preserves unexpired changes. On observing both lists
empty, a different autoscaler UID or a different target name, clear only
the rate history before any early return, including suspension, a missing
target or a conflict. Normal reconciliation replaces the monitor if the
autoscaler UID, target name or target UID differs. Deletion removes it.
First use, controller restarts and leader changes start with empty history.
The persisted `lastScaleTime` can still delay scale-up.

### Risks and Mitigations

With fixed rules and identities, serialized decisions, accurate pre-write
counts and complete history, a single rule or `Min` protects every rolling
window if all writes are capacity requests applied as sent within bounds.
`Max` requires only one rule to allow each change. Cron actions, forced
corrections, external edits, rewritten responses and ambiguous timeouts can
exceed these limits. The monitor records only confirmed controller writes.

## Alternatives

A per-write cap would allow repeated changes during a single period.
Checking only the current percentage base would miss violations as older
changes expire.

## Upgrade Strategy

Update the CRD, webhook and controller before enabling the fields. Older
controllers can ignore them. Before downgrading, confirm the pool can
tolerate the original scaling behavior and remove both fields from each
direction. No status migration is needed.

## Test Plan

Test admission boundaries, mixed periods, simultaneous expiry and direction
changes. Reconcile the same pool across cooldown and window expiry. Cover
retargeting, suspension, Cron, failed and rewritten patches, status retries
and unchanged behavior for existing manifests. Replay Watch events after
unchanged and reversed responses. Verify that new samples allow retries.
