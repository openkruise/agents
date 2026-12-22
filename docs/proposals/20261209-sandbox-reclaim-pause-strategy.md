---
title: "Reclaim: Pool-Backed Pause/Resume for Sandbox"
authors:
  - "@furykerry-bot"
reviewers:
  - "@TBD"
creation-date: 2026-12-09
last-updated: 2026-12-22
status: implementable
see-also:
  - "/docs/proposals/20260626-sandbox-auto-pause.md"
  - "/docs/proposals/20251229-sandbox-claim-crd.md"
  - "/docs/proposals/20261021-neutral-sandbox-contract.md"
  - "/docs/proposals/20261018-csi-mount-attributes-passthrough.md"
---

# Reclaim: Pool-Backed Pause/Resume for Sandbox

## Summary

Use `spec.pauseStrategy.type: Reclaim` on a Sandbox or SandboxSet to reduce
wake latency. Pausing deletes the Pod. A direct wake can reuse a running Pod
from the same pool, avoiding scheduling, image pulls and container startup.

The paused Sandbox (receiver) keeps its identity, policies and CSI mounts.
The selected pool member (donor) supplies the Pod and its template, including
the image, resources, environment and command. **Warm adoption replaces
previous Pod template overrides**, except for the receiver's owner and
internet-access labels. It also uses the donor's writable filesystem, memory
and IP. Use `Stop` to keep the original template or `Hibernate` for checkpoint
restore. Existing strategies remain unchanged.

## Proposal

### Admission rules

SandboxSet and SandboxTemplate webhooks reject Reclaim with PVCs,
`persistentContents` containing `memory` or `ip`, or a `hibernateStrategy`.
SandboxSpec and PauseStrategy CEL rules also reject incompatible state and
hibernation settings. CEL cannot inspect the untyped `volumeClaimTemplates`.
For a template reference, check PVCs on creation, reference changes and
when enabling Reclaim. Recheck storage on resume to cover direct Sandbox edits.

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
    B -->|Transferred| F[Refresh receiver template and persist binding]
    D --> F
    F --> I[Clean up donor and wait for Pod Ready]
    I -->|Ready| G[Initialize and restore mounts]
    I -->|Binding or template changed| J[Persist cold fallback and remove the adopted Pod]
    J --> E
    E --> G
    G --> H[Run PostResume and publish readiness]
```

The `agents.kruise.io/sandbox-pool` label names the original SandboxSet in
the same namespace. Select an available, unclaimed, unlocked member. During
a rollout, old and new versions can coexist. Initial selection and recovery
both check the following conditions.

- A running, non-terminating Pod owned by the donor. Its hash must match
  the donor's observed template revision. Reject PVCs on either the donor
  template or the live Pod.
- Matching runtimes and TLS ports. If the donor requires external approval,
  the receiver must also require it. A missing approver blocks adoption.
- Valid probe targets. Changing probes requires the same dynamic update
  support as Claim. Virtual nodes read probes only at Pod creation.

A missing pool label or receiver PVC triggers immediate cold creation.
For empty pools, retry every second for up to five seconds from the
`Resumed=False` transition. Saved transfers can finish after this deadline.
API errors and cancellation propagate to the caller.

Direct wakes use the same rules for all upgrade policies. SandboxUpdateOps
first creates a Pod from the previous template so its upgrade hooks can run.
It applies the requested patch in phase two.

### Transfer and recovery

1. Select a candidate through the claim engine's pick cache and recheck the
   selected Pod. On the receiver, write `agents.kruise.io/reclaim-adopted-from`
   with donor and Pod names, UIDs and the receiver generation.
2. Lock the donor with the receiver UID and record the receiver name in
   `agents.kruise.io/reclaim-donor-of`. The version-checked update arbitrates
   concurrent claims and resumes.
3. Copy the donor's `spec.template` and retain the receiver's owner and
   internet-access labels. In one optimistic metadata patch, transfer the
   Pod controller reference and stamp the receiver identity, access labels
   and resulting Pod template hash. The Pod spec stays unchanged.
4. Patch the receiver's `spec.template` and immutable hash with a resource
   version check. Publish `status.updateRevision` and `status.podInfo` together.
   A later reconcile deletes the locked donor with orphan propagation and
   UID/version preconditions, then clears the marker.

| State observed after interruption | Recovery |
| --- | --- |
| Pod still belongs to the recorded donor | Revalidate eligibility and acquire or resume the lock. Cancel if the receiver changed or another claimant won. |
| Receiver owns the Pod but the template write failed | Recover the template from the locked donor. If the receiver changed or the template cannot be verified, preserve the binding for cold fallback. |
| Template was refreshed but the status write failed | The Pod hash matches the new template. Publish the binding without repeating the transfer. |
| Receiver already recorded the binding | Finish cleanup and resume delivery on that Pod. If the template changed again, cold-start from the new template. |
| A name resolves to a different UID | Leave the replacement untouched. |
| Receiver pauses again or starts deleting | Release an untransferred donor or remove the transferred Pod. Keep an outstanding marker until that Pod disappears. |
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

Reclaim leaves the container running. Later upgrades use the refreshed
template as their baseline. When the bound Pod is Ready, one status write
sets `Resumed=True` and increments `status.reclaimCount` once. A cold start
never increments the count.

Both paths restore runtime settings, wait for any required approval, issue
credentials and remount storage from the receiver's
`e2b.agents.kruise.io/csi-volume-config` annotation. PostResume runs before
Sandbox Ready. Time idle in the pool does not count toward auto-pause.

| Condition or event reason | Meaning |
| --- | --- |
| `ReclaimAdopt` / `ReclaimDrift` | Adopted the same / a different template revision. |
| `ReclaimNoStock` / `ReclaimTimeout` | No usable stock or the wait expired. |
| `ReclaimColdStart` | Binding or template changed. Persist the decision before deleting the adopted Pod by UID and skip further picks. |
| `ReclaimFailed` | Incompatible storage, missing approval configuration or a terminal Pod. |

Direct and ingress wakes compete with ordinary claims for available replicas.
The controller uses the same claim lock for both triggers. It does not repeat
claim quota checks or change pool autoscaling and recycle behavior.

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
- E2E cases cover pool rollouts, first adoption, marker recovery, PostResume
  on the same container, replenishment, inventory shortages, Pod protection
  and later upgrades.
- Follow up with concurrent wakes against one donor and a
  NAS-backed mount restored at the same path. Compare ingress wake latency
  against `Stop` on the same template.
