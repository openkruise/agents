---
title: "Reclaim: Pool-Backed Pause/Resume for Sandbox"
authors:
  - "@furykerry-bot"
reviewers:
  - "@TBD"
creation-date: 2026-12-09
last-updated: 2026-12-21
status: implementable
see-also:
  - "/docs/proposals/20260626-sandbox-auto-pause.md"
  - "/docs/proposals/20251229-sandbox-claim-crd.md"
  - "/docs/proposals/20261021-neutral-sandbox-contract.md"
  - "/docs/proposals/20261018-csi-mount-attributes-passthrough.md"
---

# Reclaim: Pool-Backed Pause/Resume for Sandbox

## Summary

`Reclaim` keeps the Sandbox and deletes its Pod on pause. On resume, the
controller tries to adopt a running Pod from the original SandboxSet. If no
suitable Pod becomes available within five seconds, it creates one from the
Sandbox template.

```yaml
spec:
  pauseStrategy:
    type: Reclaim
```

Set this on a Sandbox or on a SandboxSet for its new members.
Existing `Stop` and `Hibernate` configurations keep their behavior.

## Motivation

An ingress wake under `Stop` waits for scheduling, image pulls and startup.
Workloads using on-demand CSI mounts can avoid that delay with a warm Pod.

The **receiver** keeps its identity, metadata and mount configuration. The
**donor** is an unclaimed Sandbox whose Pod brings its own writable filesystem,
memory, IP and node. Use `Stop` to require the receiver's own template or
`Hibernate` for supported checkpoint and restore requirements.

## Proposal

### Admission rules

Pod volume bindings are immutable. The SandboxSet and SandboxTemplate webhooks
validate the strategy. The controller checks storage again at resume to cover
direct Sandbox updates and template drift.

| Configuration with `Reclaim` | Behavior |
| --- | --- |
| `volumeClaimTemplates` or a PVC in the inline Pod template | Reject at admission. A receiver with PVCs falls back to cold creation. |
| PVC in a referenced template | Check the resolved template when creating a pool, changing the reference or enabling Reclaim. |
| `persistentContents` includes `memory` or `ip` | Reject in the webhooks and the SandboxSpec CEL rule. |
| `hibernateStrategy` is set | Reject in the webhooks and the PauseStrategy CEL rule. |

The generated schema preserves unknown fields in `volumeClaimTemplates`.
CEL cannot type-check this field, so its validation stays in the webhooks.

### Pause and resume

Pause runs the usual PrePause hook and the `Stop` deletion path. Once the
Pod is gone, the controller reports `Paused=True` with `ReclaimPauseSucceed`.
Reclaim sends no additional CSI unmount signal.

```mermaid
flowchart TD
    A[Resume] -->|Saved marker| B[Recover by UID and owner]
    A -->|No marker| C[Select a donor]
    B -->|Cancelled| C
    C -->|Eligible| D[Lock donor and transfer Pod]
    C -->|No pool, receiver PVCs or timeout| E[Create Pod from receiver template]
    B -->|Transferred| F[Persist binding and clean up donor]
    D --> F
    F --> G[Initialize and restore mounts]
    E --> G
    G --> H[Run PostResume and publish readiness]
```

Without a saved transfer, the controller looks for an available, unclaimed,
unlocked Sandbox controlled by the original SandboxSet in the same namespace.
The `agents.kruise.io/sandbox-pool` label selects the pool. A missing label
or a PVC on the receiver triggers immediate cold creation. Both initial
selection and recovery check donor compatibility.

- The donor must own a running Pod with a template hash and no deletion
  timestamp. Neither the donor template nor the actual Pod may use PVCs.
- Runtime names and advertised TLS ports must match. If the donor requires
  external approval, the receiver must also require it. A missing required
  approver blocks resume before the controller takes a donor.
- Compare the Pod hash with the **current** target revision. Drift is allowed.
  For automatic in-place updates, skip candidates that would change QoS or
  restart a container by replacing its image after initialization and PostResume.

The controller retries once per second for up to five seconds after
`Resumed` transitions to false. This deadline survives restarts.
A saved transfer can finish after the deadline. API failures and cancellation
propagate to the caller.

### Transfer and recovery

1. Select a candidate through the claim engine's pick cache and recheck the
   selected Pod. On the receiver, write `agents.kruise.io/reclaim-adopted-from`
   with donor and Pod names, UIDs and the receiver generation.
2. Lock the donor with the receiver UID and record the receiver name in
   `agents.kruise.io/reclaim-donor-of`. The version-checked update arbitrates
   concurrent claims and resumes.
3. In one optimistic patch, transfer the Pod controller reference, stamp the
   receiver identity and copy the user's owner label from its template.
4. Persist `status.podInfo` and increment `status.reclaimCount` in one status
   write. A later reconcile verifies the binding, deletes the locked donor
   with orphan propagation and UID/version preconditions, then clears the marker.

| State observed after interruption | Recovery |
| --- | --- |
| Pod still belongs to the recorded donor | Revalidate eligibility and acquire or resume the lock. Cancel if the receiver changed or another claimant won. |
| Receiver owns the Pod but the binding is missing | Publish the binding and count before deleting the donor. |
| Receiver already recorded the binding | Finish cleanup without incrementing the count again. |
| A name resolves to a different UID | Leave the replacement untouched. |
| Receiver pauses again or starts deleting | Release an untransferred donor. For a transferred Pod, remove it and keep the marker until it disappears. |
| Malformed marker | Emit a warning and discard the marker. |

Receiver events do not enqueue the donor. A donor with a matching marker
rechecks the lock after one minute. If the receiver disappears or
moves on, the donor cleans up its own lock. Both cleanup paths verify the
Pod resource version before unlocking. A conflict preserves the lock for
retry. A missing, terminating or transferred Pod causes the controller to
retire the donor so a stale Ready condition cannot allow another claim.

### The name binding

An adopted Pod keeps its name. Consumers use [`PodNameFor`](https://github.com/openkruise/agents/pull/1356)
to resolve `status.podInfo.name`, defaulting to the Sandbox name. Pod events
follow the controller owner reference. If another live Sandbox owns the
default Pod name, the controller verifies its UID and records
`sbx-<sandbox UID>` before creating a Pod. Retries keep that name. A previous
generation of the same Sandbox still waits for garbage collection.

### Delivery and observability

After the runtime handshake and required approval, both paths deliver fresh
credentials and restore the mounts recorded in the receiver's
`e2b.agents.kruise.io/csi-volume-config` annotation at their original paths.
PostResume runs before Ready. Time spent idle in the pool does not count
toward the receiver's auto-pause threshold.

Check the Pod UID, `status.reclaimCount`, the `Resumed` condition and events.
`ReclaimAdopt` records adoption. `ReclaimDrift` reports a different revision.
`ReclaimNoStock` reports a shortage or missing pool. The `ReclaimTimeout`
event survives the transition to a successful cold start. `ReclaimFailed`
reports incompatible storage, missing approval configuration or a terminal Pod.

## Decision points

| Decision | Rationale |
| --- | --- |
| D1. Select in the controller | CR updates and ingress wakes share the claim engine's lock without repeating quota or admission checks. |
| D2. Orphan-delete the donor | The receiver already exists. The SandboxSet replenishes the slot and the transferred Pod survives. |
| D3. Allow revision drift | The owner's label alone can change the template hash. |
| D4. Bound the wait | Allow brief replenishment while leaving time for cold creation on traffic-driven wakes. |
| D5. Share mount cleanup | A separate CSI reset could race normal Pod teardown. |
| D6. Resolve names centrally | Upgrades and deletion must target the bound Pod even after name reuse. |
| D7. Omit a feature gate | The strategy already controls rollout per Sandbox or pool. |
| D8. Make Reclaim explicit | Inferring intent from storage would silently change Stop behavior and cannot establish runtime compatibility. |

Bursts of resumes compete with ordinary claims. Size the pool for both and
monitor available replicas. Recycle and pool autoscaling stay unchanged.

## Compatibility and rollback

Install the new CRDs, controller and webhooks before enabling Reclaim.
Older schemas reject the enum. Remove any draft pool, revision, fallback or
wait settings from preview manifests.

Before downgrading, stop new Reclaim resumes and finish pending transfers.
Use the current controller to resolve any bindings below before deploying
a version that assumes identical names. Otherwise it may create a second Pod.

```sh
kubectl get sandbox -A -o json \
  | jq -r '.items[] | select(
      (.status.podInfo.name // .metadata.name) as $pod |
      ($pod != "" and $pod != .metadata.name) or
      .metadata.annotations["agents.kruise.io/reclaim-adopted-from"] or
      .metadata.annotations["agents.kruise.io/reclaim-donor-of"])
      | "\(.metadata.namespace)/\(.metadata.name)"'
```

## Test plan

- Unit and admission tests cover strategy defaults, PVC restrictions,
  compatibility, selection errors, competing locks, interrupted transfers,
  name reuse, idle timing and timeout fallback. Verify CRD installation with envtest.
- E2E cases cover warm adoption, replenishment, PostResume on the bound Pod,
  temporary and persistent shortages, Pod protection and upgrades.
- Follow up with concurrent wakes against one donor, pool rollouts and a
  NAS-backed mount restored at the same path. Compare ingress wake latency
  against `Stop` on the same template.
