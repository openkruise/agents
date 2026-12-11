---
title: "Reclaim: Pool-Backed Pause/Resume for Sandbox"
authors:
  - "@furykerry-bot"
reviewers:
  - "@TBD"
creation-date: 2026-12-09
last-updated: 2026-12-10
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
- [Implementation History](#implementation-history)

## Summary

`Reclaim` is a third value of `PauseStrategy.Type`, alongside `Stop` and `Hibernate`.

- **Pause** deletes only the Pod. The `Sandbox` CR survives with its labels, its
  annotations — including the on-demand mount intent in `AnnotationCSIVolumeConfig` —
  and its status history.
- **Resume** does not build a Pod from the Sandbox's own template. It **takes a warm
  Pod out of the SandboxSet pool and re-homes it onto the paused Sandbox**, then lets
  the existing `Initialize` path restore the runtime, the security token and the CSI
  on-demand mounts at their original paths.

The trade is explicit. `Reclaim` gives up *all* Pod-local state — rootfs, memory, IP —
in exchange for a wake that contains no scheduling, no image pull and no container
start. By default it also gives up spec exactness: a waking sandbox adopts whatever
warm Pod the pool holds, so it may come back on a different template revision, and that
drift is **recorded rather than prevented** ([D3](#decision-points)). The one
non-negotiable is sidecar composition — a donor whose `spec.runtimes` differ cannot be
re-mounted or re-initialized at all, and is never adopted.

Making this work requires decoupling the Pod name from the Sandbox name, which is today
a load-bearing invariant in six places. That decoupling is the real engineering cost of
the proposal, and it shipped first as a standalone refactor in
[PR #1356](https://github.com/openkruise/agents/pull/1356); this proposal is
[PR #1366](https://github.com/openkruise/agents/pull/1366), stacked on top of it.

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
- `pod.Name == sandbox.Name` preserved as the default for `Stop`, for `Hibernate`, and
  for every sandbox that has never been reclaimed. No behavior change for existing users.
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

`pod.Name == sandbox.Name` is not a convention in this codebase, it is load-bearing.
Implementing the decoupling found six sites; the first audit of this proposal had found
only three, because the scale-expectation and webhook sites read as ordinary
bookkeeping rather than as name resolution.

| # | Site | Assumption | Disposition |
| --- | --- | --- | --- |
| 1 | `pod_control.go` — Pod creation | names the Pod after the Sandbox | **Kept by design.** It is the only source of a name for the cold-start path, and adoption never creates a Pod — it points `status.podInfo.name` at one that already exists. |
| 2 | `sandbox_controller.go` — Pod lookup | fetched the Pod with the Sandbox's own key, *before* loading the Sandbox | **Fixed (#1356).** Now loads the Sandbox first and resolves the Pod through the status pointer. The inversion is unavoidable: the Pod's name is only knowable from the Sandbox. |
| 3 | `pod_event_handler.go` — event mapping | enqueued the Pod's key as the Sandbox reconcile key | **Fixed (#1356).** Derives the Sandbox key from the Pod's *controller* ownerReference; every non-Sandbox owner shape falls back to the Pod's own name, so no event is silently dropped. |
| 4 | `pod_control.go` — create scale expectations | keyed `ExpectScale`/`ObserveScale` on `box.Name` as if it were the Pod name | **Fixed (#1356).** Now keyed on `pod.Name`. |
| 5 | `upgrade_control.go` — delete scale expectation | same defect for the Pod deleted before recreate | **Fixed (#1356).** A mismatched expectation key is worse than a missing one: the controller waits for a delete observation recorded against a key no reconcile ever consumes. |
| 6 | `webhook/pod/validating/pod_delete.go` | extracted the Sandbox UID from the ownerReference, then looked the Sandbox up by `pod.Name` | **Fixed (#1356).** Uses the name from that same ownerReference. |

Reading the ownerReference rather than a label is what makes site 3 safe: it is
authoritative, needs no lookup, and adoption re-points the ownerReference in the *same*
patch that re-stamps the labels — so there is no window in which the ownerReference
names the donor while the labels name the original.

A Pod's name is **immutable**, so once a Sandbox adopts a donor Pod,
`pod.Name != sandbox.Name` permanently for that Sandbox, and the name changes again on
every subsequent reclaim. There is no way to keep site 1's behaviour and adopt; the
pointer has to move into status. That is what `status.podInfo.name` plus the single
accessor `agentsv1alpha1.PodNameFor(box)` provide — recorded pointer first, legacy
name-equality as the fallback, so a sandbox that has never been reclaimed behaves
exactly as before.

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
        R1["spec.paused = false<br/>Phase = Resuming"] --> R2["resolve pool:<br/>reclaimStrategy.poolName<br/>or labels[sandbox-pool]"]
        R2 --> R3["list pool + candidate filter<br/>(hard and soft predicates)"]
        R3 --> R4["select donor"]
        R4 --> R5["ADOPT donor Pod"]
        R5 --> R6["PodRunning + containers consistent<br/>→ markResumeSucceeded → Running"]
        R6 --> R7["Initialize (existing)<br/>/init → token → ProcessCSIMounts"]
        R7 --> R8["PostResume hook and Ready"]
        R3 -.->|"no stock at timeout"| R9["cold start: CreatePod<br/>(unless createOnNoStock=false)"]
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

One new enum value, one new optional strategy struct, one new status counter. No new
`SandboxPhase`: `Reclaim` uses the existing `Paused → Resuming → Running` progression,
which keeps the gateway, the SDK and dashboards working unchanged. Why this is a third
value rather than a wake path derived under `Stop` from the Sandbox's volume shape is
[D8](#decision-points).

```yaml
spec:
  pauseStrategy:
    type: Reclaim
    reclaimStrategy:            # optional; every field has a default
      poolName: agent-pool      # default: labels[agents.kruise.io/sandbox-pool]
      requireSameRevision: false
      createOnNoStock: true
      reclaimTimeout: 30s
```

| Field | Default | Meaning |
| --- | --- | --- |
| `poolName` | the sandbox's own `sandbox-pool` label | Which SandboxSet to take a donor from. Cross-namespace pools are not supported. |
| `requireSameRevision` | `false` | When `true`, additionally reject donors whose `pod-template-hash` differs from this Sandbox's `status.updateRevision`. `false` prefers a warm Pod over an exact one — wake latency is the whole point — and reports the difference as drift instead. |
| `createOnNoStock` | `true` | Fall back to `CreatePod` when no usable donor becomes available by `reclaimTimeout`. With `false`, the Sandbox remains `Resuming` and keeps checking the pool after the deadline. |
| `reclaimTimeout` | `30s` | Bounds the wait before the fallback engages. Measured from the `Resumed` condition's last transition, so it survives controller restarts. |

`SandboxSetSpec.PauseStrategy` is copied verbatim onto each Sandbox it creates and is
already part of the update-revision hash, so setting `Reclaim` on a pool propagates to
every sandbox in it with no `SandboxSet` API change.

Status gains `reclaimCount`, parallel to the existing `recycledCount` and the cheapest
way to spot a sandbox thrashing through the pool, plus `podInfo.name` as the
authoritative Pod pointer. Condition reasons make every outcome nameable:

| Reason | Meaning |
| --- | --- |
| `ReclaimPauseSucceed` | Pause completed. The only observable difference from `StopPauseSucceed`. |
| `ReclaimAdopt` | Resumed onto a donor Pod whose revision matches. |
| `ReclaimDrift` | Resumed onto a donor Pod from a different template revision. Informational — it never blocks the resume. |
| `ReclaimNoStock` | No usable donor. Either the wake fell back to a cold start, or `createOnNoStock: false` left it waiting. |
| `ReclaimTimeout` | `reclaimTimeout` elapsed; falling back. |
| `ReclaimFailed` | Adoption was refused for a reason that will not fix itself, e.g. the Sandbox still carries `volumeClaimTemplates`. |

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

Only the `pod == nil` branch of `handleResume` changes. It tries adoption first and
falls through to the existing `CreatePod` when adoption reports "the pool cannot serve
this", which keeps the fallback in one place and makes a wake never fail merely because
the pool is drained.

**1. Resolve the pool.** `reclaimStrategy.poolName` wins; otherwise the Sandbox's own
`sandbox-pool` label — the same origin-pool resolution the recycle flow already uses.
Neither present means the Sandbox did not come from a pool: warn and fall back.

**2. Filter candidates.** The filter splits into predicates that are *physical* and
predicates that are *policy*, and the split is the heart of [D3](#decision-points):

- **Hard — always enforced.** Not locked by anybody else; not already claimed; in the
  neutral `available` state; its Pod exists, is `Running` and is not being deleted; and
  `spec.runtimes` is equal. The last one is a prerequisite, not a preference: a donor
  without the CSI sidecar has no endpoint for `ProcessCSIMounts` to talk to, and one
  without `agent-runtime` leaves the `/init` handshake nowhere to go. Adopting either
  yields a sandbox that reports `Running` but cannot serve work — strictly worse than a
  cold start.
- **Soft — only under `requireSameRevision: true`.** The donor Pod's
  `pod-template-hash` must equal the Sandbox's `status.updateRevision`. Under the default
  a mismatching donor is still adopted, and the mismatch surfaces as the `ReclaimDrift`
  condition reason plus an event naming it.

Selection then goes through the existing claim machinery — pick-cache slot plus the
optimistic lock — so a donor can never be handed to a resume and to an ordinary claim at
the same time. It deliberately skips the readiness wait, quota and admission checks,
speculation and cold-start creation that `TryClaimSandbox` performs: the resuming
sandbox already exists, already passed admission, and owns its own fallback.

**3. Adopt** in the order shown above. Persist the marker before locking the donor so a
retry can find either object. Use one version-checked patch to update Pod ownership and
identity labels. After the transfer, write the binding and reclaim count in the same
status update. A later reconcile verifies the persisted binding before deleting the donor
with `PropagationPolicy: Orphan` and clearing the marker.

**4. Do not initialize in the same reconcile.** Return and let the next reconcile observe
the Pod through the normal path, which already calls `Initialize` after a Pod
recreation. Adoption stays a pure ownership transfer.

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

If the receiver starts deleting, release a lock for a Pod still owned by the donor. If the
Pod already belongs to the receiver, finish donor cleanup and let receiver deletion
handle its Pod. If the receiver object itself is gone — a force delete can bypass its
finalizers mid-adoption — or it no longer carries a marker, the donor's own reconcile
releases the lock and emits a warning event, so a lost receiver cannot wedge a donor out
of the pool. A malformed marker on the receiver is discarded with a warning event instead
of erroring forever; the donor-side release then converges on the same unlocked state.

### Admission rules

Six rules bound what a `Reclaim` sandbox may ask for. They are split across three
enforcement points rather than one webhook, because neither CEL nor the webhook tree as
it stands can carry all of them; the 2026-12-10 entry in
[Implementation History](#implementation-history) records why.

| Rule | Enforcement | Status |
| --- | --- | --- |
| `Reclaim` + non-empty `volumeClaimTemplates` | `ValidateReclaimPauseStrategy` in the SandboxSet validating webhook, re-checked in `AdoptPooledPod` which degrades to a cold start instead of adopting | **Implemented.** CEL cannot express it: controller-gen emits the field with `x-kubernetes-preserve-unknown-fields` and no declared type, so a rule referencing it fails to compile and takes the whole CRD down with it. |
| `Reclaim` + `persistentContents` containing `memory` or `ip` | CEL on `SandboxSpec`, `has()`-guarded | **Implemented** |
| `hibernateStrategy` set under `Reclaim` | CEL on `PauseStrategy` | **Implemented** |
| `reclaimStrategy` set under any other type | CEL on `PauseStrategy` | **Implemented** |
| `Reclaim` with no pool label and no `poolName` | — | **Not enforced at admission, by choice.** `AdoptPooledPod` warns and the resume falls back to a cold start, so a misconfigured sandbox degrades instead of being unusable; rejecting it would make an optional label mandatory. |
| Switching an *existing* sandbox to `Reclaim` while its running Pod already has PVC volumes | needs a *Sandbox* validating webhook | **Not implemented** — the tree only has webhooks for `sandboxset`, `sandboxtemplate`, `sandboxupdateops` and `pod`. The `AdoptPooledPod` guard above is what keeps such a sandbox safe meanwhile: it never adopts, so the Pod is recreated by the cold-start path exactly as `Stop` would. |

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

**3. Pod name is immutable.** Hence `status.podInfo.name` is a permanent, mutating
pointer rather than a derivable value, and every name-derived shortcut in the codebase
becomes a bug. This is the constraint that produced
[the six bindings](#the-name-binding).

**4. The donor's spec is the donor's — by design.** If the original Sandbox was
inplace-updated after it left the pool, the adopted Pod will not match. Under the default
this is accepted, not filtered, and recorded as drift. Two consequences operators must
plan for: a sandbox that inplace-updated to an image the pool does not carry will keep
waking on the *pool's* image; and resource drift can move a sandbox off the spec its
owner requested, including downward. Workloads that cannot tolerate either should set
`requireSameRevision: true` and accept cold-start fallback during rollouts — or should
not use `Reclaim`.

## Decision Points

All eight are settled. The alternatives are retained so the reasoning stays reviewable.

| # | Decision | Resolution |
| --- | --- | --- |
| D1 | Where the pool pick runs | **Inside the sandbox controller**, calling the claim engine directly |
| D2 | Disposition of the donor Sandbox CR | **Delete with `PropagationPolicy: Orphan`** |
| D3 | Revision and compatibility strictness | **Adopt any warm Pod**, with two amendments |
| D4 | Behavior when the pool has no stock | **Fall back to cold start** after `reclaimTimeout` |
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

Landed as A, with one implementation detail the proposal did not anticipate: the
controller does **not** take the shared cache `Provider`. Its manager already registered
a Sandbox informer and field indexes, and building a second `pkg/cache.Cache` on that
manager re-registers the same indexes and fails to start. Pool acquisition therefore
takes a two-method `ReclaimPool` interface served by a plain client-backed list. D1 is
still honored — the claim package still owns the pre-check, the candidate selection and
the optimistic lock.

**D2. Disposition of the donor Sandbox CR.** — *A*

- **A. Delete it with `PropagationPolicy: Orphan`** after the Pod's ownerReference has
  been re-pointed. Simple, and the SandboxSet replenishes the pool through the existing
  ownerReference mechanism.
- **B. Recycle it back to the pool.** Its Pod is gone, so recycle would have to create a
  new one — a cold start spent on the pool instead of on the user, and double the API
  traffic. Only worth it if the donor's identity had to be preserved, which it does not.

**D3. Revision and compatibility strictness.** — *B, with two amendments*

Adopt any warm Pod: best wake latency and best pool utilization, with
`requireSameRevision` available as an opt-in for workloads that must resume identically.

The substantive objection to a permissive default is undebuggability — a sandbox
resuming on a different image with nothing recording the fact, which turns a
platform-level decision into a per-incident mystery. Two amendments remove the objection
while keeping all of the latency benefit:

- **`spec.runtimes` equality is a hard predicate**, deliberately *not* governed by
  `requireSameRevision`. Sidecar composition is a functional prerequisite, not a
  consistency preference, so it is not a policy knob.
- **Drift is recorded, never silent.** The `ReclaimDrift` condition reason and event
  carry the adopted revision, so "the sandbox behaved differently after waking" is
  answerable from `kubectl describe sandbox` alone.

Rejected alternative: require a matching `pod-template-hash` by default. A waking sandbox
would come back exactly as it left, but during a SandboxSet rollout the pool can hold no
matching revision, so wakes would degrade to cold start precisely when the platform is
under the most pressure.

**D4. Behavior when the pool has no stock.** — *A*

- **A. Fall back to cold-start `CreatePod`** after `reclaimTimeout`. A wake always
  succeeds; latency becomes bimodal, which is why the fallback must be *visible* —
  otherwise "reclaim got slow" is indistinguishable from "reclaim broke".
- **B. Keep retrying and leave the sandbox Paused.** Predictable latency when it does
  wake, but the inbound request that triggered the wake now fails or hangs. For
  wake-on-traffic that is a user-visible outage, so it is available as
  `createOnNoStock: false` rather than being the default.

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

**D6. Scope of the name-decoupling refactor.** — *A*

- **A. Land the status pointer, the accessor and the binding fixes as a standalone PR
  first** with no behavior change — nothing writes `status.podInfo.name` yet — then land
  `Reclaim` on top. The refactor is mechanical but touches webhooks, the gateway,
  checkpoint, recovery-cli and e2e; merging it separately gives a bisectable regression
  boundary and ships the risky part with no feature flag attached.
- **B. One PR.** Faster to review as a whole, but any post-merge Pod-resolution bug is
  entangled with the new feature.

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

What B gets right is that capability should be checked early instead of discovered at
wake time. That belongs at admission, and is the unimplemented row in
[Admission rules](#admission-rules) — not in the wake path. B also has nowhere to put
`requireSameRevision`, `createOnNoStock`, `reclaimTimeout` and `poolName`, so it needs
an opt-in field after all. A middle form, `stopStrategy.resumeFrom: Template|Pool`, is
isomorphic to A while leaving `pauseStrategy.type` no longer naming the mechanism, and
costs existing users a migration.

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

Implemented in PR #1366: the six condition reasons above, an event per outcome naming
the donor, `status.reclaimCount`, and a log line per adoption carrying the original
Sandbox, the donor Sandbox, the donor Pod and the revision comparison. Adoption is
surprising enough when reading logs that it has to be self-explanatory.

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

- **CRD.** One new enum value plus optional status fields. All additive; old controllers
  ignore them. The CRD must be upgraded *before* any Sandbox sets `Reclaim`, since an old
  CRD rejects the new enum value.
- **New controller, existing sandboxes.** `status.podInfo.name` is empty, the accessor
  falls back to the Sandbox name, behavior is byte-identical to today. The #1356 refactor
  is a no-op for every sandbox that has never been reclaimed.
- **Webhook.** The SandboxSet validating webhook carries the `volumeClaimTemplates`
  rejection. Without it that combination is accepted and only fails at wake time — the
  worst place to discover it — which is why the controller re-checks it and degrades to a
  cold start instead of adopting.
- **Rollback is the one genuinely dangerous direction.** A downgraded controller looks
  for `pod.Name == sandbox.Name`, does not find it, concludes the Pod is missing, and
  creates a second Pod. With no feature gate (D7) this is mitigated procedurally: before
  downgrading, verify that no Sandbox carries a non-empty Pod pointer.

  ```sh
  kubectl get sandbox -A -o json \
    | jq -r '.items[] | select((.status.podInfo.name // "") != "")
             | "\(.metadata.namespace)/\(.metadata.name)"'
  ```

  Any output means a reclaim-adopted Sandbox exists and the controller must not be
  downgraded until those Sandboxes are deleted, or re-paused under a strategy that
  recreates their Pod by name. Rolling back #1356 *alone* is always safe, because nothing
  writes the pointer until `Reclaim` lands — which is precisely why D6-A ships first.

## Test Plan

**Landed with PR #1366 (unit).**

- Strategy resolution and every default, including that a defaulted strategy does not
  alias the caller's object or leak between calls.
- Every candidate rejection reason, and every pool/client failure during acquisition —
  asserting outcomes, not just absence of panics: a lost donor lock must release its
  pick-cache slot, and a broken read must be reported rather than collapsing into "no
  donor available".
- The full adopt sequence, drift reporting, both no-stock fallbacks, a non-`Reclaim`
  sandbox never adopting, a sandbox carrying PVC templates never adopting, and both
  crash-recovery rows. Failure injection asserts the ordering property that makes
  recovery sufficient — e.g. a failed A2 leaves the A1 marker behind, and a failed A4
  happens *after* `podInfo` and `reclaimCount` are recorded.
- The resume-side wiring: adoption instead of creation, `createOnNoStock: false` leaving
  the resume waiting with no Pod created, and the cold-start fallback with its warning.
- The admission rules, positive and negative.
- CRD installation into a real API server via envtest, which is what caught the
  uncompilable CEL rule.

**Still to add.** envtest coverage of the end-to-end pause → resume cycle against a real
pool, including that the SandboxSet scales a replacement; two Sandboxes resuming
concurrently against a one-donor pool with exactly one winner; reclaim during a SandboxSet
rollout under both `requireSameRevision` settings; and an e2e NAS-backed case that writes
a marker file, pauses, resumes via reclaim and asserts the file is present **at the same
path**. The number that justifies the feature is end-to-end wake latency against `Stop`
on the same template, under `AutoPausePolicy.Resume.OnIngressTraffic`.

## Implementation History

- 2026-12-09: initial proposal, based on upstream `master`
  (`api/v1alpha1/sandbox_types.go`, `pkg/controller/sandbox/core/{util,common_control,pod_control,sandbox_initializer,recycle}.go`,
  `pkg/controller/sandbox/{sandbox_controller,pod_event_handler}.go`,
  `pkg/lifecycle/claim/engine.go`).
- 2026-12-10: the name-decoupling refactor landed as a standalone PR,
  [openkruise/agents#1356](https://github.com/openkruise/agents/pull/1356), based on
  `master@1ffae80`. Implementing it found three further bindings the initial audit had
  missed — the two scale-expectation sites in `core/pod_control.go` and
  `core/upgrade_control.go`, and the Sandbox lookup in
  `pkg/webhook/pod/validating/pod_delete.go` — so "the three hard bindings" became "the
  six hard bindings".
- 2026-12-10: D2, D5 and D7 settled; all seven decision points are now decided. **D2**
  confirmed as proposed. **D5** resolved as *neither* original option: no active CSI
  unmount on pause, because on-demand mount teardown is owned by a separate patch in
  flight that will cover all pause strategies; the pause path is byte-identical to `Stop`
  apart from the reason string. **D7** resolved as *no feature gate* —
  `pauseStrategy.type` is already a per-Sandbox opt-in, so a cluster-wide switch would be
  a coarser duplicate of a knob that is already fine-grained. The rollback hazard
  consequently loses its code-level mitigation and gains a runbook check instead.
- 2026-12-10: the `Reclaim` strategy itself landed as
  [openkruise/agents#1366](https://github.com/openkruise/agents/pull/1366), stacked on
  #1356. Three deviations from this document are worth recording. **Pool acquisition does
  not take the shared cache `Provider`**: the sandbox controller's manager already
  registered its Sandbox informer and field indexes, and building a second
  `pkg/cache.Cache` on that manager re-registers the same indexes and fails to start, so
  `claim.PickForReclaim` takes a two-method `ReclaimPool` interface served by a plain
  client-backed list. D1 is still honored. **The crash marker stores the donor name, not
  its UID**: recovery has to look the donor up, and Sandbox objects carry no UID label to
  list by; identity is still verified before the delete because the donor was locked with
  the resuming sandbox as its owner. **The soft predicate compares only
  `pod-template-hash`**, not image and resources as first drafted: those live in the Pod
  spec, and the revision hash already captures them, so comparing them separately would
  only add a second source of truth. The originally planned Pod-name override (naming a
  Pod independently of its Sandbox) was dropped as unnecessary: an adopted Pod keeps the
  donor's immutable name, so no code path ever needs to choose one.
- 2026-12-10: CI on #1366 rejected the admission rules as written. The
  `volumeClaimTemplates` rule cannot be compiled by the API server at all: controller-gen
  emits that field with `x-kubernetes-preserve-unknown-fields` and no declared type, so
  CEL has nothing to resolve `self.volumeClaimTemplates` against, and every CRD carrying
  the rule failed to install — which took down `unit-tests` and all six e2e suites rather
  than just the validation. The check moved to `ValidateReclaimPauseStrategy` in the
  SandboxSet validating webhook, with a second guard in `AdoptPooledPod` that degrades to
  a cold start instead of adopting, so a Sandbox that predates the webhook still cannot be
  corrupted. The three rules CEL *can* compile stayed on the CRD, each `has()`-guarded on
  `type` — reading an absent optional field is a CEL evaluation error, not `false`, so an
  empty `pauseStrategy: {}` would otherwise have been rejected by the API server. The
  remaining unimplementable rule is unchanged: switching an *existing* sandbox to
  `Reclaim` while its running Pod already has PVC volumes needs a Sandbox validating
  webhook, and none exists in the tree.
- 2026-12-10: `codecov/patch` measured 73.7% on #1366 against a ~77.3% gate. The gap was
  almost entirely the failure side of reclaim — every candidate rejection reason, every
  client error the adopt sequence can hit, and the resume-side branch that chooses
  between adopting and falling back — so those are now tested directly. Writing them
  surfaced two properties worth stating here: the marker-clear patch is unreachable on a
  successful adoption (the marker is already dropped in memory before A4), so it is only
  exercised through recovery; and recovery deletes a donor **only** when the donor's
  owner annotation still names the resuming sandbox, which is what makes a reused name
  safe.
- 2026-12-11: the receiver now records donor and Pod names and UIDs before locking.
  Recovery uses the Pod's owner reference and persisted binding. Donor cleanup precedes
  marker removal, and the pick-cache slot is released after the lock attempt. Cold
  creation can use `sbx-<uid>` when the Sandbox name is occupied by another live Sandbox's
  Pod. Snapshot, build, network policy, and CLI diagnosis resolve the recorded Pod name.
- 2026-12-11: after a rebase onto master gained the session-retention terminating flow,
  the terminating ownership guard was narrowed to Pods controlled by *another* controller
  — ownerless leftover Pods keep the historical delete-by-name cleanup. The donor's
  reconcile now self-heals a lock whose receiver is gone, recreated under the same name,
  or markerless, and a malformed receiver marker is discarded with a warning event. The
  SandboxTemplate validating webhook gained the same `ValidateReclaimPauseStrategy`
  rejection the SandboxSet webhook applies.
- 2026-12-10: **D8** added after review asked whether `Reclaim` needs its own
  `PauseStrategy.Type` at all, or whether `Stop` could pick the wake path from the
  Sandbox's volume shape — no `volumeClaimTemplates` plus ondemand mounts meaning adopt,
  everything else meaning cold start. Recorded as rejected: pause already *is* `Stop`, so
  the derivation saves no code, and the predicate is neither sufficient (adoption discards
  the whole Pod spec, and donor `spec.runtimes` equality is not derivable from the
  Sandbox) nor stable (it can flip between two pauses of the same object), while changing
  wake semantics for existing `Stop` users with no gate to hold it back. The part of the
  objection that does hold — check capability early rather than at wake time — stays open
  as the unimplemented admission row, not as a change to the wake path.
