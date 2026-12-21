---
title: "Reclaim: Pool-Backed Pause/Resume for Sandbox"
authors:
  - "@furykerry-bot"
reviewers:
  - "@TBD"
creation-date: 2026-12-09
last-updated: 2026-12-19
status: implementable
see-also:
  - "/docs/proposals/20260626-sandbox-auto-pause.md"
  - "/docs/proposals/20251229-sandbox-claim-crd.md"
  - "/docs/proposals/20261021-neutral-sandbox-contract.md"
  - "/docs/proposals/20261018-csi-mount-attributes-passthrough.md"
---

# Reclaim: Pool-Backed Pause/Resume for Sandbox

## Table of Contents

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals](#non-goals)
- [What Already Exists to Build On](#what-already-exists-to-build-on)
  - [The name binding](#the-name-binding)
- [Proposal](#proposal)
  - [Architecture at a glance](#architecture-at-a-glance)
  - [API surface](#api-surface)
  - [Pause flow](#pause-flow)
  - [Resume flow: pick, lock, adopt](#resume-flow-pick-lock-adopt)
  - [Storage re-mount](#storage-re-mount)
  - [Pool accounting](#pool-accounting)
  - [Crash safety](#crash-safety)
  - [Admission rules](#admission-rules)
- [Hard Constraints](#hard-constraints)
- [Decision Points](#decision-points)
- [Security](#security)
- [Observability](#observability)
- [Compatibility and Rollback](#compatibility-and-rollback)
- [Test Plan](#test-plan)

## Summary

`Reclaim` is a third value of `PauseStrategy.Type`, alongside `Stop` and `Hibernate`.

- **Pause** deletes only the Pod. The `Sandbox` CR survives with its labels, its
  annotations — including the on-demand mount intent in `AnnotationCSIVolumeConfig` —
  and its status history.
- **Resume** tries to adopt a warm Pod from the original SandboxSet. If the pool
  cannot supply one within five seconds, the controller creates a Pod from the
  Sandbox template. Both paths run the existing runtime initialization and restore
  CSI mounts at their original paths.

Adoption skips scheduling, image pull and container startup. The new Pod has its own
root filesystem, memory and IP. The donor and receiver must have matching runtimes.
A different template revision is accepted and reported as `ReclaimDrift` ([D3](#decision-points)).

## Motivation

`Stop` already deletes the Pod, so `Reclaim` is not about saving memory during the idle
window. It is about **wake latency**.

A `Stop`-paused sandbox resumes through a full cold start:

```
schedule → pull image → create sandbox → init containers → main container
        → agent-runtime up → /init handshake → security token → CSI mount
```

For agent sandboxes, idle-then-burst is the normal shape, and
`AutoPausePolicy.Resume.OnIngressTraffic` exists precisely to wake a paused sandbox on
an inbound request. On that path the cold start is directly user-visible: the request
that woke the sandbox is blocked for its whole duration, and image pull dominates it
with an unbounded tail.

`Hibernate` attacks the same latency by keeping state in a snapshot. That costs snapshot
storage, and restore time scales with the persisted memory. It is the right answer when
the sandbox's working state matters.

`Reclaim` is the third point in the design space, for the case where **the durable state
does not live in the Pod at all** — it lives in remote on-demand storage (NAS / OSS)
mounted through `spec.ondemandVolumesMount`. The SandboxSet is *already* keeping a pool
of warm, Running, fully-injected Pods for claim traffic. `Reclaim` simply lets a waking
sandbox borrow one instead of building its own:

```
pick + lock donor (1 list + 1 optimistic update)
→ adopt Pod (1 patch) + delete donor CR (1 delete)
→ Initialize: /init handshake → security token → CSI mount
```

Latency is then dominated by the CSI mount — the same cost a `Stop` resume already pays.

### Goals

- `PauseStrategy.Type = Reclaim`, settable on a `Sandbox` and inherited from a
  `SandboxSet` exactly like the existing strategies.
- A wake that excludes scheduling, image pull and container start.
- `spec.ondemandVolumesMount` restored at **identical `mountPath` values**, by reusing
  the existing `Initialize` path rather than adding a second mount implementation.
- Pool contention through the existing claim engine's pick-and-lock, so `Reclaim`
  competes with `SandboxClaim` under the same optimistic-concurrency rules and needs no
  new locking primitive.
- Pool replenishment through the existing ownerReference mechanism, so the SandboxSet
  restores its own depth with no new accounting.
- Keep the Sandbox name as the default for newly created Pods. Handle name reuse
  when another Sandbox has adopted the original Pod.
- Fail safe: if the pool has no stock, the wake must still succeed.

### Non-Goals

- **Preserving Pod-local state.** Use `Hibernate` for rootfs, memory or IP.
- **Supporting `volumeClaimTemplates`.** Impossible under adoption — see
  [Hard Constraints](#hard-constraints).
- **Cross-SandboxSet or cross-namespace reclaim.** The donor always comes from the
  Sandbox's own origin pool.
- **Replacing recycle.** Recycle returns a *sandbox* to the pool; reclaim takes a *Pod*
  out of it. They are inverse operations and stay separate.
- **Pool sizing.** `PoolAutoscaler` is unaffected and out of scope.

## What Already Exists to Build On

Most of `Reclaim` is reuse. Four existing mechanisms carry it, and each is the reason a
piece of the design is nearly free:

| Mechanism | Where | Why it matters here |
| --- | --- | --- |
| `ensureStopPaused` | `core/util.go` | Pause under `Reclaim` is this function verbatim with a different success reason. No new pause machinery, and it inherits `Stop`'s edge cases and test coverage. |
| `Initialize` | `core/sandbox_initializer.go` | Already runs after every Pod recreation (resume, recreate-upgrade) and already does `/init` handshake → security token → `ProcessCSIMounts`, in that order. |
| Claim pick-and-lock | `pkg/lifecycle/claim/engine.go` | `preCheckCandidate` rejects locked candidates; `pickFromCandidates` owns the pick-cache slot; the lock is an optimistic `Update` whose conflict is retriable. Concurrent claimers converge instead of double-booking. |
| Pool replenishment | SandboxSet replica accounting | The SandboxSet keeps its depth by counting live owned Sandboxes, so *removing* one — whether by clearing its ownerReference (`modifyPickedSandbox`, the claim path) or by deleting it outright (this proposal) — makes it create a replacement. |

The single most important reuse is `Initialize`. Because `MountPath` is carried inside
`AnnotationCSIVolumeConfig` **on the Sandbox**, and adoption never touches that
annotation, re-mounting onto an adopted Pod reproduces the same in-container paths *by
construction* rather than by best effort. The requirement "same mount paths after wake"
was already implemented; it only needed to be pointed at a Pod the Sandbox does not own
by name.

Two ordering facts inside `Initialize` are load-bearing and must not be changed:
`reinitSecurityToken` runs before `ProcessCSIMounts`, because a long idle window may
have expired the original STS credential; and mounts land on a staging directory that is
then symlinked to the user-visible path, which is what makes the in-container path
reproducible on a different Pod and a different node.

### The name binding

[PR #1356](https://github.com/openkruise/agents/pull/1356) introduced `PodNameFor`,
which reads `status.podInfo.name` and falls back to the Sandbox name for older objects.
Pod events follow the controller owner reference. Reclaim updates that reference and
the identity labels in one version-checked patch.

A newly created Sandbox can reuse the name of a donor whose Pod is still serving
another Sandbox. After verifying the live owner's UID, the controller records
`sbx-<sandbox UID>` before creating the replacement. Retries reuse this name even
if the default name becomes available. A Pod from an older generation of the same
Sandbox follows the existing garbage-collection path.

## Proposal

### Architecture at a glance

```mermaid
flowchart TB
    subgraph P["Pause (Reclaim)"]
        P1["spec.paused = true"] --> P2["PrePause hook (existing)"]
        P2 --> P3["Delete Pod, grace 5s<br/>== ensureStopPaused, no CSI unmount"]
        P3 --> P4["pod == nil →<br/>Paused=True reason=ReclaimPauseSucceed"]
    end

    subgraph R["Resume (Reclaim)"]
        R1["spec.paused = false<br/>Phase = Resuming"] --> R2["Read the sandbox-pool label"]
        R2 --> R3["Find an eligible donor in the original pool"]
        R3 --> R4["select donor"]
        R4 --> R5["ADOPT donor Pod"]
        R5 --> R6["PodRunning + containers consistent<br/>→ markResumeSucceeded → Running"]
        R6 --> R7["Initialize (existing)<br/>/init → token → ProcessCSIMounts"]
        R7 --> R8["PostResume hook and Ready"]
        R2 -.->|"no pool label"| R9["Cold start via CreatePod"]
        R3 -.->|"no stock at timeout"| R9
    end

    subgraph A["Adopt (ordered, crash-safe)"]
        A0["A1 record donor and Pod identities<br/>then lock the donor"] --> A1["A2 transfer Pod ownership<br/>and re-stamp identity"]
        A1 --> A2["A3 persist status.podInfo<br/>and reclaimCount"]
        A2 --> A3["A4 orphan-delete donor Sandbox<br/>then clear the marker"]
    end

    R5 -.-> A0
    A3 --> SBS["SandboxSet observes one fewer<br/>owned Sandbox → scales up"]

    P4 -.->|"idle window: Sandbox CR survives,<br/>Pod gone, zero compute"| R1
```

### API surface

Users opt in through `pauseStrategy.type` ([D8](#decision-points)). The existing
`Paused → Resuming → Running` phases are unchanged.

```yaml
spec:
  pauseStrategy:
    type: Reclaim
```

The controller selects the original pool, handles revision differences and bounds
the wait for stock. These decisions apply to every Reclaim resume.

`SandboxSetSpec.PauseStrategy` is copied verbatim onto each Sandbox it creates and is
already part of the update-revision hash, so setting `Reclaim` on a pool propagates to
every sandbox in it with no `SandboxSet` API change.

`status.reclaimCount` counts successful adoptions. The controller publishes the new
Pod binding and the count in the same status update.

| Reason | Meaning |
| --- | --- |
| `ReclaimPauseSucceed` | Pause completed. The only observable difference from `StopPauseSucceed`. |
| `ReclaimAdopt` | Adopted a donor Pod with matching or unknown revision. |
| `ReclaimDrift` | Adopted a donor Pod whose template hash differs from the expected revision. |
| `ReclaimNoStock` | Waiting for a usable donor, or falling back immediately if the pool label is missing. |
| `ReclaimTimeout` | The pool wait expired and the controller started cold creation. |
| `ReclaimFailed` | The controller detected incompatible storage, a missing required approver, or a terminal Pod during resume. |

### Pause flow

`Reclaim` pause is `ensureStopPaused` with a different reason string, and nothing else.
Two consequences are worth stating because they shape the rest of the design:

- **There is no active CSI unmount** ([D5](#decision-points)). On-demand mounts are
  published by the agent-runtime sidecar rather than by kubelet, so deleting the Pod does
  not by itself unpublish them; that teardown is owned by a separate patch in flight,
  which will cover all pause strategies. Emitting a reset signal here as well would
  duplicate that work and race with it.
- Because the path is byte-identical to `Stop`, everything that distinguishes `Reclaim`
  from `Stop` lives on the resume side. The pause needs no tests of its own beyond the
  condition reason.

### Resume flow: pick, lock, adopt

`handleResume` first finishes a recorded transfer. If there is no Pod or
pending transfer, it tries adoption and uses the existing `CreatePod` path
for cold starts.

**1. Resolve the pool.** The controller reads the Sandbox's `sandbox-pool`
label and looks for donors in the same namespace. If the label is missing,
it emits a warning and immediately creates a Pod from the Sandbox template.

**2. Filter candidates.** A donor must be an available, unclaimed, unlocked
member of the original SandboxSet. Its Pod must be running, controlled by
the donor and free of a deletion timestamp. The runtime sets and advertised
runtime TLS ports must match.
Selection and recovery skip donors whose Sandbox or actual Pod uses PVCs.
The Pod must carry a template hash. A different revision is allowed and
recorded on adoption. For automatic in-place updates, skip donors that
would need a QoS class change or an image replacement. Replacing the image
after initialization and PostResume would restart the initialized container.

Initialization evaluates external approval on the receiver. A donor that
requires approval is eligible only if the receiver also requires it. A
receiver with no registered approver for a required check fails before
taking a donor. Approval runs after runtime initialization and before
token delivery and CSI mounts.

Selection then goes through the existing claim machinery — pick-cache slot plus the
optimistic lock — so a donor can never be handed to a resume and to an ordinary claim at
the same time. It deliberately skips the readiness wait, quota and admission checks,
speculation and cold-start creation that `TryClaimSandbox` performs: the resuming
sandbox already exists, already passed admission, and owns its own fallback.

**3. Adopt** in the order shown above. Persist the marker before locking the donor so a
retry can find either object. Use one version-checked patch to update Pod ownership and
identity labels, including the receiver's user owner label. After the
transfer, write the binding and reclaim count in the same
status update. A later reconcile verifies the persisted binding before deleting the donor
with `PropagationPolicy: Orphan` and clearing the marker.

**4. Do not initialize in the same reconcile.** Return and let the next reconcile observe
the Pod through the normal path, which already calls `Initialize` after a Pod
recreation. For idle probes, count time on the adopted Pod from the successful
resume at the earliest, excluding idle time accumulated in the pool.

### Storage re-mount

No new mount code, and no per-volume bookkeeping. `Initialize` reads the mount intent
from the *Sandbox's* annotation, resolves PV and credentials, and dispatches
concurrently; the donor Pod's own mount annotation (usually empty for a pool sandbox) is
irrelevant. Two conditions make this correct on an adopted Pod:

1. The donor must carry the CSI sidecar — hence the hard `spec.runtimes` predicate.
2. Credentials must be fresh — hence the fixed `reinitSecurityToken` →
   `ProcessCSIMounts` ordering.

PVC-backed volumes cannot be restored at all; see
[Hard Constraints](#hard-constraints).

### Pool accounting

Free, and worth stating because it is the operating cost of the feature. A4 deletes the
donor CR, so the SandboxSet sees one fewer live owned Sandbox and creates one
replacement; the Pod survives the delete because its controller reference has already
been re-pointed at the original Sandbox and because the delete is issued with
`PropagationPolicy: Orphan`. The paused Sandbox was never counted in the pool and still
is not.

Deleting the donor rather than clearing its ownerReference, as the claim path does, is a
deliberate difference: the claim path keeps the donor CR because it *is* the object the
claimant will use, whereas here the original Sandbox is already that object. Leaving the
donor behind would leak a second Sandbox CR naming the same Pod.

**Every reclaim consumes one unit of pool stock.** A SandboxSet serving `N` concurrent
wakes must be sized for that, or wakes degrade into cold starts. This is the same
pressure claim traffic already applies, and `PoolAutoscaler` reacts to it the same way.

### Crash safety

The receiving Sandbox's `agents.kruise.io/reclaim-adopted-from` annotation stores the names
and UIDs of the donor Sandbox and Pod, along with the receiver's generation. The donor's
`agents.kruise.io/reclaim-donor-of` annotation identifies the transfer while the lock
records the receiver's UID. A retry checks the Pod's actual controller reference and the
binding in persisted Sandbox status.

| Observed state on reconcile | Action |
| --- | --- |
| Pod still belongs to the recorded donor | Take or resume the lock and transfer the Pod. Release the lock if the recorded attempt can no longer proceed. |
| Pod belongs to the receiver, binding is absent | Write the binding and count. Keep the donor and the marker until the status is durable. |
| Pod belongs to the receiver, binding is present | Delete the recorded donor and clear the marker. The ordinary resume path initializes the bound Pod. |
| Donor or Pod name now resolves to an object with a different UID | Leave the replacement alone. |

If the receiver is deleted or paused again before the binding is saved, use
the marker to release the donor or remove the transferred Pod. Keep the marker
until the transferred Pod disappears. The donor rechecks an active lock after one minute
because receiver events do not enqueue the donor. If the receiver disappears
or its marker no longer identifies this donor, the donor cleans up the stale lock.

Both cleanup paths verify the Pod resource version before returning the donor
to the pool. A conflict preserves the lock for retry. If the Pod is gone,
terminating or no longer owned by the donor, the controller orphan-deletes
the donor so the pool can replenish it.

### Admission rules

The SandboxSet and SandboxTemplate webhooks validate the strategy before pool
creation. The controller also checks PVC bindings at resume because a Sandbox
can be created or updated directly. The generated schema preserves unknown fields
in `volumeClaimTemplates`, so CEL cannot type-check a rule that reads that field.

| Configuration with `Reclaim` | Enforcement |
| --- | --- |
| Volume claim templates or PVCs in the inline Pod template | Rejected by both webhooks. A receiver with PVC volumes falls back to cold creation. |
| PVCs in a referenced Pod template | Checked when the pool binds the template or enables Reclaim. Later template changes are covered by the controller checks. |
| `persistentContents` includes `memory` or `ip` | Rejected by both webhooks and the CEL rule on `SandboxSpec`. |
| `hibernateStrategy` is present | Rejected by both webhooks and the CEL rule on `PauseStrategy`. |
| No pool label | The controller emits a warning and immediately starts cold creation. |

## Hard Constraints

Kubernetes-level facts, not design choices. They bound what `Reclaim` can promise.

**1. `pod.spec.volumes` is immutable.** The cold-start path injects
`volumeClaimTemplates` PVCs into `pod.Spec.Volumes` at creation time. An adopted donor
Pod therefore **can never carry the original Sandbox's PVCs**. The PVCs themselves
survive pause — they are named from the Sandbox name and are not deleted — but nothing
can attach them to a Pod that is already Running, and attaching them would mean deleting
the donor Pod and creating a new one, which is exactly the cold start `Reclaim` exists to
avoid. Hence: **`Reclaim` requires `volumeClaimTemplates` to be empty**, and all durable
state must live in `spec.ondemandVolumesMount`, which the agent-runtime sidecar mounts at
runtime and which is therefore not subject to Pod spec immutability. This is why the
design centers on on-demand CSI mounts rather than treating them as one option among
several.

**2. Pod IP is not preserved.** The adopted Pod keeps its own IP on its own node, so
`persistentContents: [ip]` cannot be honored. `status.podInfo.podIP` is refreshed from
the adopted Pod, and consumers that cached the old IP — gateway routing, memberlist —
must re-resolve. `nodeName` changes too, so node-local caches, image warmth and any
node-scoped probe state (PodProbeMarker) are re-established from scratch.

**3. Pod names are immutable.** An adopted Pod keeps its original name.
Consumers resolve the [current binding](#the-name-binding) on each operation.

**4. A donor may have a different Pod spec.** During a pool rollout, or after
an in-place update of a claimed Sandbox, the adopted Pod may run a different
image or have different resource limits. Use `Stop` when the Sandbox must
resume from its own template.

## Decision Points

All eight are settled. The alternatives are retained so the reasoning stays reviewable.

| # | Decision | Resolution |
| --- | --- | --- |
| D1 | Where the pool pick runs | **Inside the sandbox controller**, calling the claim engine directly |
| D2 | Disposition of the donor Sandbox CR | **Delete with `PropagationPolicy: Orphan`** |
| D3 | Revision and compatibility | Require matching runtimes and report revision drift |
| D4 | Behavior when the pool has no stock | Fall back to cold creation after a bounded wait |
| D5 | CSI unmount on pause | **Neither**: no unmount here, a separate patch owns it |
| D6 | Scope of the name-decoupling refactor | **Standalone PR first**, then `Reclaim` on top |
| D7 | Feature gate | **None** |
| D8 | Own strategy value, or a wake path derived under `Stop` | **Own value**: `Reclaim` stays a `PauseStrategy.Type` |

**D1. Where does the pool pick run?** — *A*

- **A. Inside the sandbox controller**, calling `pkg/lifecycle/claim` directly. One hop,
  lowest wake latency, uniform for the SandboxClaim and E2B paths, and it follows the
  `recycle.go` precedent of the controller resolving the origin SandboxSet from the pool
  label. Cost: the controller gains a dependency on the claim engine, and on Sandbox
  list/update RBAC it may not previously have held.
- **B. Emit a `SandboxClaim`** with a `reclaimFor` field and let that controller do the
  pick. Cleaner separation, no new RBAC — but it adds a CR round-trip plus a second
  controller's requeue interval to *every wake*, directly against the latency goal.

Landed as A. The claim package lists the named pool through the Sandbox controller's
existing informer-backed client and owns candidate selection and optimistic locking.
Reusing that client avoids registering the manager's Sandbox indexes a second time.

**D2. Disposition of the donor Sandbox CR.** — *A*

- **A. Delete it with `PropagationPolicy: Orphan`** after the Pod's ownerReference has
  been re-pointed. Simple, and the SandboxSet replenishes the pool through the existing
  ownerReference mechanism.
- **B. Recycle it back to the pool.** Its Pod is gone, so recycle would have to create a
  new one — a cold start spent on the pool instead of on the user, and double the API
  traffic. Only worth it if the donor's identity had to be preserved, which it does not.

**D3. Revision and compatibility.** A strict hash check would reject warm
Pods even in an unchanged pool. Claim writes an owner label into the receiver's
Pod template, and the template hash includes labels. When both hashes are known
and differ, the controller reports `ReclaimDrift` through the `Resumed` condition
and an event. This signal alone cannot distinguish metadata changes from image
or resource changes. Matching runtimes remain mandatory.

**D4. Behavior when the pool has no stock.** The controller checks the pool
once per second for up to five seconds, measured from the last transition of
`Resumed` to false. This preserves the deadline across controller restarts.
After the deadline the controller emits `ReclaimTimeout` and creates a Pod
from the Sandbox template. A short wait leaves time for a cold start when
an ingress request triggers the wake. An adoption already in progress uses
its saved marker to finish safely.

**D5. CSI unmount on pause.** — *C, neither original option*

- **A. Best-effort reset signal with a short timeout**, mirroring the existing
  `ensureCSIResetSignal`. Clean `NodeUnpublishVolume`, no leaked staging directories or
  open OSS connections, and a hung runtime cannot block pause.
- **B. Just delete the Pod** and rely on kubelet/CSI cleanup. Fastest pause, but
  on-demand mounts are published by the sidecar rather than by kubelet, so nothing may
  actually unpublish them.
- **C. Do nothing here.** *(chosen)* The concern B raises is real but is not this
  feature's to solve: on-demand mount teardown is being fixed in its own patch, which
  applies to `Stop` and `Hibernate` and to Pod deletion generally. Emitting a reset
  signal from the `Reclaim` pause path as well would duplicate that logic, race with it,
  and leave `Reclaim` the only strategy with a special-case unmount. Revisit if that
  patch does not land; until then `Reclaim` inherits whatever cleanup `Stop` has.

**D6. Pod name resolution.** The controller, webhook and clients share the
[existing binding contract](#the-name-binding). Reclaim manages the transfer and
recovery of that binding.

**D7. Feature gate.** — *no gate*

The argument for one was consistency with the existing gates plus a cluster-wide kill
switch that does not require a CRD rollback. The argument against won:
`pauseStrategy.type` is *already* opt-in per Sandbox and per SandboxSet, so a cluster
that never sets `Reclaim` is untouched and has nothing to disable. A gate would be a
second, coarser switch over a knob that is already fine-grained, and would put the new
path behind a flag production clusters must remember to flip — which tends to mean the
path ships untested rather than safely.

The cost is that the rollback hazard below is mitigated procedurally rather than in
code. That is accepted.

**D8. An own strategy value, or a wake path derived under `Stop`?** — *A*

- **A. Keep `Reclaim` as its own `PauseStrategy.Type`.** *(chosen)* The wake path is
  declared, so it is selectable per Sandbox and per pool, visible in conditions and
  events, and stable across pauses.
- **B. Reuse `Stop` and derive the path at wake time** — adopt a pool Pod when the
  Sandbox has no `volumeClaimTemplates` and does use `spec.ondemandVolumesMount`,
  otherwise cold start. It saves one enum value and nothing else: pause under `Reclaim`
  is already `ensureStopPaused` verbatim, and the feature lives entirely in the single
  `pod == nil` branch of `handleResume`, which B keeps intact behind a different guard.

B fails on three counts:

- *The predicate is neither sufficient nor necessary, and one part of it is not
  derivable.* Adoption discards the whole Pod spec, not just PVCs: `spec.template`
  customizations, an inplace-updated revision, Pod name, IP and node all move to the
  donor's, so a Sandbox with no PVC and no ondemand mount can still be customized and
  would silently come back on the pool's spec. "Has ondemand mounts" also points the
  wrong way — a Sandbox without them has *less* to restore, so it is the easier case,
  not the excluded one. And donor `spec.runtimes` equality cannot be evaluated from the
  Sandbox at all: it is a candidate-side property, knowable only after the pool is
  listed.
- *It is a breaking change with no gate.* `Stop` today rebuilds the Pod byte-exactly
  from the Sandbox's own template. Deriving the path would change wake semantics for
  every existing pooled Sandbox without PVCs the moment the controller is upgraded, and
  D7 removed the switch that could have held it back.
- *The decision becomes invisible and unstable.* It can flip between two pauses of the
  same object — a PVC added later, a pool label removed — so wake latency and Pod
  identity vary with nothing declared in the spec, and "which Sandboxes wake from the
  pool" stops being answerable with a selector. This is the undebuggability objection
  from D3, one level up.

A future Sandbox admission check could reject incompatible PVCs on direct
updates. The controller already handles this case at resume.

## Security

**Tenant isolation.** The donor is a *fresh pool sandbox*, so it holds no previous
tenant's data — structurally safer than recycle, which has to scrub a used sandbox.
Adoption must apply the same discipline in the opposite direction: the donor's own
claim-time metadata must not survive onto the original Sandbox. Because adoption moves
the **Pod** and leaves every Sandbox annotation on the original CR, the risk is confined
to Pod-level metadata inherited from the pool template, which A2 re-stamps rather than
merges into.

**Credentials.** No new credential path. The token is re-minted before the mounts are
published, and STS credentials stay short-lived by construction.

**Namespace boundary.** Donor and original must share a namespace; the CSI mount handler
already requires its publish secret to live in the system namespace, and cross-namespace
reclaim would break that.

**DoS via pool drain.** A tenant that pauses and wakes at high frequency consumes pool
stock each cycle and can starve claim traffic for other tenants. Mitigations: the
existing priority ordering in the pick path, plus a per-SandboxSet reclaim rate limit if
this shows up in practice. Flagged as a follow-up rather than solved here.

## Observability

Use `status.reclaimCount`, the bound Pod UID and the `Resumed` condition to
verify adoption. The `ReclaimTimeout` event records fallback even after the
Sandbox becomes ready and the condition changes.

Deferred to a follow-up so the implementation diff stays reviewable: the four metric
series this design calls for —
`sandbox_reclaim_total{result}`, `sandbox_reclaim_duration_seconds{phase}`,
`sandbox_reclaim_drift_total{kind}` and
`sandbox_reclaim_donor_rejected_total{reason}`. The fallback ratio is the headline
health signal for D4, and `donor_rejected{reason="runtimes_mismatch"}` is what turns a
pool misconfiguration from unexplained latency into a visible configuration error, so
these are the first thing to add next. `sandboxset_pool_stock` already exists via
`status.availableReplicas` and should be alerted on approaching zero for
reclaim-enabled pools.

Also worth doing: `kubectl get sandbox` already prints `Status`, `Claimed` and
`RecycledCount`; adding `RECLAIMS` keeps the common debugging case in one command.

## Compatibility and Rollback

- **Upgrade.** Install the CRDs, controller and webhooks before enabling
  `Reclaim`. An older CRD rejects the new enum value. Existing Sandboxes with
  no recorded Pod name continue to resolve their Pod by Sandbox name.
- **Preview installations.** Remove nested pool, revision, fallback and wait
  settings from draft manifests. Use `Stop` for workloads that must resume
  from their own template.
- **Rollback.** Before reverting to a controller that assumes identical names,
  stop new Reclaim resumes and let pending transfers finish. Check for active
  markers and Sandbox bindings that point to a differently named Pod.

  ```sh
  kubectl get sandbox -A -o json \
    | jq -r '.items[] | select(
        (.status.podInfo.name // .metadata.name) as $pod |
        ($pod != "" and $pod != .metadata.name) or
        .metadata.annotations["agents.kruise.io/reclaim-adopted-from"] or
        .metadata.annotations["agents.kruise.io/reclaim-donor-of"])
        | "\(.metadata.namespace)/\(.metadata.name)"'
  ```

  Resolve these bindings under the new controller before downgrading.
  A controller that looks up only the Sandbox name could create a second Pod.

## Test Plan

**Unit and admission coverage.**

- Strategy resolution, including the historical `Stop` default.
- Every candidate rejection reason, and every pool/client failure during acquisition —
  asserting outcomes, not just absence of panics: a lost donor lock must release its
  pick-cache slot, and a broken read must be reported rather than collapsing into "no
  donor available".
- The full adopt sequence, drift reporting, missing and empty pools, a non-`Reclaim`
  sandbox never adopting, a sandbox carrying PVC templates never adopting, and both
  crash-recovery rows. Failure injection asserts the ordering property that makes
  recovery sufficient — e.g. a failed A2 leaves the A1 marker behind, and a failed A4
  happens *after* `podInfo` and `reclaimCount` are recorded.
- Recovery after a temporary shortage, a cold start when the deadline expires,
  and release of a locked donor if the origin pool changes before transfer.
- The admission rules, positive and negative.
- CRD installation into a real API server via envtest, which is what caught the
  uncompilable CEL rule.

**E2E coverage.** Claim a Sandbox from a SandboxSet configured with `Reclaim`.
Verify adoption and pool replenishment, the post-resume hook on the bound Pod,
an empty pool timing out, a temporarily locked donor becoming available,
Pod protection and upgrade after adoption.

**Still to add.** Two Sandboxes resuming concurrently against a one-donor pool
with exactly one winner, reclaim during a pool rollout, and a NAS-backed test that writes
a marker file, pauses, resumes via reclaim and asserts the file is present **at the same
path**. The number that justifies the feature is end-to-end wake latency against `Stop`
on the same template, under `AutoPausePolicy.Resume.OnIngressTraffic`.
