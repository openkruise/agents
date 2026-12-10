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
- [Current State](#current-state)
  - [The six hard bindings](#the-six-hard-bindings)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
  - [Architecture Overview](#architecture-overview)
  - [API Design](#api-design)
  - [Implementation Details](#implementation-details)
    - [1. Pause path](#1-pause-path)
    - [2. Resume path: pick, lock, adopt](#2-resume-path-pick-lock-adopt)
    - [3. Breaking the name binding](#3-breaking-the-name-binding)
    - [4. Storage re-mount](#4-storage-re-mount)
    - [5. Pool accounting](#5-pool-accounting)
    - [6. Crash safety](#6-crash-safety)
    - [7. Admission rules](#7-admission-rules)
- [Hard Constraints](#hard-constraints)
- [Decision Points](#decision-points)
- [Security](#security)
- [Observability](#observability)
- [Compatibility and Upgrade Strategy](#compatibility-and-upgrade-strategy)
- [Test Plan](#test-plan)
- [Implementation History](#implementation-history)

## Summary

This proposal adds **`Reclaim`** as a third value of `PauseStrategy.Type`, alongside
the existing `Stop` and `Hibernate`.

Under `Reclaim`:

- **Pause** deletes only the Pod. The `Sandbox` CR, its annotations (including the
  on-demand mount intent in `AnnotationCSIVolumeConfig`), its labels, and its status
  history all survive.
- **Resume** does *not* create a Pod from the Sandbox's own template. Instead it
  **claims a warm Pod out of the SandboxSet pool** and **re-homes ("adopts") that Pod
  onto the paused Sandbox**, then re-runs the existing `Initialize` path to restore
  runtime, identity and CSI on-demand mounts at byte-identical mount paths.

Making this work requires **decoupling the Pod name from the Sandbox name**, which is
today a hard, load-bearing invariant in six separate places. That decoupling is the
central engineering cost of this proposal, is described in
[Breaking the name binding](#3-breaking-the-name-binding), and has already landed as a
standalone refactor in [PR #1356](https://github.com/openkruise/agents/pull/1356) —
five of the six sites are fixed there and the sixth is deliberately kept.

The trade is explicit: `Reclaim` gives up *all* Pod-local state (rootfs, memory, IP)
in exchange for a wake latency that no longer includes scheduling, image pull, or
container start. By default it also gives up spec exactness — a waking sandbox adopts
whatever warm Pod the pool has, so it may resume on a different template revision,
image, or resource spec, and that drift is recorded rather than prevented (see
[D3](#decision-points)). The one non-negotiable is sidecar composition: a donor whose
`spec.runtimes` differ cannot be re-mounted or re-initialized at all, and is never
adopted.

## Motivation

Today's `Stop` pause already deletes the Pod, so `Reclaim` is not about saving memory
during the idle window — `Stop` does that. It is about **wake latency**.

A `Stop`-paused sandbox resumes through `handleResume` → `podControl.CreatePod`, which
is a full cold start:

```
schedule → (pull image) → create sandbox → start init containers → start main
container → agent-runtime up → /init handshake → security token → CSI mount
```

For agent sandboxes the idle-then-burst pattern is the norm, and
`AutoPausePolicy.Resume.OnIngressTraffic` exists precisely to wake a paused sandbox on
an inbound request. On that path the cold start is directly user-visible: the request
that woke the sandbox is blocked for its whole duration. Image pull dominates and is
unbounded.

`Hibernate` attacks the same latency but keeps state in a snapshot
(`HibernateStrategy.Type = Snapshot`). That costs snapshot storage, and restore time
scales with the persisted memory. It is the right answer when the sandbox's working
state matters.

`Reclaim` is the third point in the design space, for the case where **the sandbox's
durable state does not live in the Pod at all** — it lives in remote on-demand storage
(NAS / OSS) mounted via `spec.ondemandVolumesMount`. The SandboxSet is *already*
keeping a pool of warm, Running, fully-injected Pods for cold-start claim traffic.
`Reclaim` simply lets a waking sandbox borrow one of those instead of building its own.

Wake becomes:

```
pick + lock donor (1 API read + 1 optimistic update)
→ adopt Pod (1 patch) + delete donor CR (1 delete)
→ Initialize: /init handshake → security token → CSI mount
```

No scheduling, no image pull, no container start. Latency is dominated by the CSI
mount, which is the same cost `Stop`-resume already pays.

## Goals

- Add `PauseStrategy.Type = Reclaim`, configurable on `Sandbox` and inherited from
  `SandboxSet` exactly like the existing strategies.
- Wake latency that excludes scheduling, image pull, and container start.
- Restore `spec.ondemandVolumesMount` at **identical `mountPath`** values, reusing the
  existing `Initialize` / `ProcessCSIMounts` path rather than adding a second mount
  implementation.
- Reuse the existing claim engine's pick-and-lock (`pickAnAvailableSandbox`,
  `preCheckCandidate`, `performLockSandbox`) so `Reclaim` contends for pool stock
  through the same optimistic-concurrency path as `SandboxClaim`, with no new locking
  primitive.
- Reuse the existing pool-replenishment mechanism (ownerReference removal) so the
  SandboxSet restores pool depth without new accounting.
- Preserve `pod.Name == sandbox.Name` as the default for `Stop` and `Hibernate`, and
  for every sandbox that has never been reclaimed. No behavior change for existing
  users.
- Fail safe: if the pool has no stock, wake must still succeed.

## Non-Goals

- **Preserving Pod-local state.** `Reclaim` does not preserve rootfs, memory, or IP.
  Use `Hibernate` for that.
- **Supporting `volumeClaimTemplates`.** Impossible under adoption — see
  [Hard Constraints](#hard-constraints).
- **Cross-SandboxSet or cross-namespace reclaim.** The donor always comes from the
  Sandbox's own origin pool.
- **Replacing recycle.** Recycle returns a *sandbox* to the pool; reclaim takes a
  *Pod* out of it. They are inverse operations and stay separate.
- **Pool sizing / autoscaling.** `PoolAutoscaler` is unaffected and out of scope.

## Current State

Established against upstream `master`. (Note: the local checkout at
`~/Documents/workspace/agents` is at `8e0b894`, dated 2026-09-17, roughly three
months behind `master`. This proposal targets `master`.)

**Pause** — `pkg/controller/sandbox/core/util.go`, `ensureStopPaused`:

```go
// Delete the pod
err := client.IgnoreNotFound(cli.Delete(ctx, pod, &client.DeleteOptions{GracePeriodSeconds: ptr.To(int64(5))}))
```

then, once `pod == nil`, sets `SandboxConditionPaused=True` with reason
`StopPauseSucceed`. `ensureCheckpointPaused` creates the Checkpoint first and then
delegates to `ensureStopPaused`. So **`Reclaim`'s pause path is `ensureStopPaused`
verbatim, with a different success reason.** No new pause machinery is needed.

**Resume** — `pkg/controller/sandbox/core/common_control.go`, `handleResume`:

```go
// first create pod
if pod == nil {
    _, err := r.podControl.CreatePod(ctx, CreatePodArgs{Box: box, NewStatus: newStatus, IsResume: true})
    return err
}
// when pod is running, transition sandbox from resuming to running
if pod.Status.Phase == corev1.PodRunning && isContainersConsistent(ctx, pod, box) {
    markResumeSucceeded(box, newStatus)
}
```

`Reclaim` replaces only the `CreatePod` branch with "adopt a donor Pod". The
Running/consistency check and `markResumeSucceeded` are reused unchanged.

**Storage re-mount** — `pkg/controller/sandbox/core/sandbox_initializer.go`,
`Initialize`, already runs after every Pod recreation (resume, recreate-upgrade):

```
reinitRuntime (/init handshake)  →  reinitSecurityToken  →  ProcessCSIMounts
```

It reads the mount intent from `AnnotationCSIVolumeConfig`
(`e2b.agents.kruise.io/csi-volume-config`), resolves PV and credentials through
`CSIMountHandler.GenerateNodePublishVolumeRequest`, and dispatches concurrently.
**Because `MountPath` is carried inside that annotation, re-mounting onto an adopted
Pod reproduces the same in-container paths by construction.** This is the single most
important reuse in the proposal: requirement 4 of the original ask is already
implemented, it just needs to be pointed at a Pod the Sandbox does not own by name.

**Claim pick-and-lock** — `pkg/lifecycle/claim/engine.go`:

- `preCheckCandidate` rejects any candidate whose `AnnotationLock` is non-empty.
- `performLockSandbox` locks via optimistic `client.Update`; a conflict becomes a
  `RetriableError`, so concurrent claimers converge instead of double-booking.
- `modifyPickedSandbox` contains the pool-accounting trick:

```go
sbx.SetOwnerReferences([]metav1.OwnerReference{}) // make SandboxSet scale up
```

Removing the ownerReference makes the SandboxSet observe one fewer owned Sandbox and
create a replacement. `Reclaim` inherits pool replenishment for free.

**Recycle** — `pkg/controller/sandbox/core/recycle.go` establishes two precedents this
proposal follows: the Sandbox controller already resolves the origin SandboxSet from
`LabelSandboxPool`, and it already refuses to recycle across a template-hash mismatch:

```go
return nil, fmt.Errorf("sandbox template-hash %q does not match SandboxSet %s updateRevision %q, ...")
```

### The six hard bindings

`pod.Name == sandbox.Name` is not a convention, it is load-bearing in six places. All
six were found while implementing the decoupling refactor
([PR #1356](https://github.com/openkruise/agents/pull/1356)); five are fixed there and
the sixth is kept on purpose. The first audit of this proposal listed only three — the
two scale-expectation sites and the webhook site are easy to miss because they read as
ordinary bookkeeping rather than as name resolution.

**Binding 1 — Pod creation.** *(kept, by design)*
`pkg/controller/sandbox/core/pod_control.go`, `generateBasePodFromSandbox`:

```go
pod := &corev1.Pod{
    ObjectMeta: metav1.ObjectMeta{
        Namespace:       box.Namespace,
        Name:            box.Name,
        OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(box, sandboxControllerKind)},
        ...
```

The controller still names the Pod after the Sandbox, because that is the only source
of a name today and changing it would not be a refactor. Adoption never creates a Pod
under a different name; it points `status.podInfo.name` at a Pod that already exists.

**Binding 2 — Pod lookup.** *(fixed)*
`pkg/controller/sandbox/sandbox_controller.go`, `Reconcile`, used to resolve the Pod
with the Sandbox's own key, *before* loading the Sandbox:

```go
// fetch pod
pod := &corev1.Pod{}
err = r.Get(ctx, req.NamespacedName, pod)
```

It now loads the Sandbox first and resolves the Pod through the status pointer. The
inversion is unavoidable — the Pod's name is only knowable from the Sandbox — and it
has one observable consequence: a non-NotFound Pod `Get` error used to short-circuit
before the Sandbox lookup, so the Sandbox-NotFound cleanup branch can now run where it
previously would not.

**Binding 3 — Pod event mapping.** *(fixed)*
`pkg/controller/sandbox/pod_event_handler.go` enqueued the Pod's own key as the Sandbox
reconcile key:

```go
w.Add(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(evt.Object)})
```

and fed `utils.GetControllerKey(pod)` into `ScaleExpectation.ObserveScale`. Both now go
through a `sandboxKeyForPod` helper that reads the **controller ownerReference**. Every
non-Sandbox owner shape — non-controller ref, different API group, different Kind, no
ref at all — falls back to the Pod's own name, so no event is silently dropped.

**Binding 4 — create scale expectations.** *(fixed)*
`pod_control.go` keyed `ExpectScale`/`ObserveScale` on `box.Name` *as if it were the
Pod name*, and the adjacent comment asserted the invariant outright: "the pod name
always equals the sandbox name". Both calls now use `pod.Name` and the comment is gone.

**Binding 5 — delete scale expectation on upgrade.** *(fixed)*
`upgrade_control.go` had the same defect for the Pod it deletes before recreating. A
mismatched expectation key here is worse than a missing one: the controller waits for a
delete observation that is recorded against a key no reconcile ever consumes.

**Binding 6 — pod-delete webhook.** *(fixed)*
`pkg/webhook/pod/validating/pod_delete.go` extracted the Sandbox UID from the
ownerReference and then looked the Sandbox up by `pod.Name`. It now uses the name from
that same ownerReference. The pre-existing UID check is kept; its meaning shifts from
"Pod belongs to a previous generation with the same name" to "the ownerReference points
at a Sandbox that has since been recreated".

All six must be understood before adoption can land. Note that a Pod's name is
**immutable**, so once a Sandbox adopts a donor Pod, `pod.Name != sandbox.Name`
permanently for that Sandbox, and the name changes again on every subsequent reclaim.
There is no way to preserve binding 1 while adopting; the pointer has to move into
status — which is exactly what `status.podInfo.name` and `agentsv1alpha1.PodNameFor`
now provide, with `PodNameFor` as the single fallback site.

## Proposal

### User Stories

1. *As an agent platform operator*, I run thousands of long-idle sandboxes whose
   workspace lives on NAS. I want them paused to zero compute, but I want
   wake-on-traffic to feel instant. I set `pauseStrategy.type: Reclaim` on the
   SandboxSet and size the pool for my expected wake concurrency.

2. *As a sandbox user*, my session was idle for six hours. I send a request; the
   gateway wakes the sandbox. My `/workspace` is there at the same path with the same
   files, and my session resumes in a couple of seconds instead of half a minute.

3. *As a platform operator*, my pool is momentarily empty during a traffic spike.
   Waking sandboxes fall back to cold start instead of failing; I see the fallback
   rate on a dashboard and raise `spec.replicas`.

### Architecture Overview

```mermaid
flowchart TB
    subgraph P["Pause (Reclaim)"]
        P1["spec.paused = true"] --> P2["PrePause hook (existing)"]
        P2 --> P3["Delete Pod, grace 5s<br/>(== ensureStopPaused, no CSI unmount)"]
        P3 --> P4["pod == nil →<br/>Paused=True reason=ReclaimPauseSucceed<br/>clear status.podInfo"]
    end

    subgraph R["Resume (Reclaim)"]
        R1["spec.paused = false<br/>Phase = Resuming"] --> R2["resolve pool:<br/>reclaimStrategy.poolName<br/>or labels[sandbox-pool]"]
        R2 --> R3["pickAnAvailableSandbox<br/>+ compat filter"]
        R3 --> R4["performLockSandbox<br/>(optimistic Update)"]
        R4 --> R5["ADOPT donor Pod"]
        R5 --> R6["Initialize (existing):<br/>/init → token → ProcessCSIMounts"]
        R6 --> R7["PostResume hook"]
        R7 --> R8["PodRunning + isContainersConsistent<br/>→ markResumeSucceeded → Running"]
    end

    subgraph A["Adopt (ordered, crash-safe)"]
        A1["patch Pod ownerReferences →<br/>controller-ref to ORIGINAL Sandbox"] --> A2["re-stamp Pod labels:<br/>sandbox-uid, sandbox-name, owner"]
        A2 --> A3["write status.podInfo.name = donorPod.Name<br/>on ORIGINAL Sandbox"]
        A3 --> A4["delete DONOR Sandbox CR<br/>PropagationPolicy=Orphan"]
    end

    R5 -.-> A1
    A4 --> SBS["SandboxSet observes<br/>one fewer owned Sandbox<br/>→ scales up replacement"]

    P4 -.->|"idle window: Sandbox CR survives,<br/>Pod gone, zero compute"| R1
```

### API Design

#### 1. `PauseStrategyType`

`api/v1alpha1/sandbox_types.go`:

```go
// +kubebuilder:validation:Enum=Stop;Hibernate;Reclaim
type PauseStrategyType string

const (
    PauseStrategyStop      PauseStrategyType = "Stop"
    PauseStrategyHibernate PauseStrategyType = "Hibernate"
    // PauseStrategyReclaim deletes the Pod on pause, and on resume adopts a warm
    // Pod claimed from the SandboxSet pool instead of creating one from the
    // Sandbox's own template. No Pod-local state (rootfs, memory, IP) survives;
    // durable state must live in spec.ondemandVolumesMount.
    PauseStrategyReclaim   PauseStrategyType = "Reclaim"
)
```

#### 2. `ReclaimStrategy`

```go
type PauseStrategy struct {
    // +optional
    Type PauseStrategyType `json:"type,omitempty"`

    // HibernateStrategy is only effective when Type is Hibernate.
    // +optional
    HibernateStrategy *HibernateStrategy `json:"hibernateStrategy,omitempty"`

    // ReclaimStrategy is only effective when Type is Reclaim.
    // +optional
    ReclaimStrategy *ReclaimStrategy `json:"reclaimStrategy,omitempty"`
}

// ReclaimStrategy configures how a paused sandbox acquires a Pod on resume.
type ReclaimStrategy struct {
    // PoolName selects the SandboxSet to claim a donor from. When omitted the
    // controller falls back to labels[agents.kruise.io/sandbox-pool], the same
    // origin-pool resolution the recycle flow uses. Cross-namespace pools are
    // not supported.
    // +optional
    PoolName *string `json:"poolName,omitempty"`

    // RequireSameRevision additionally rejects donors whose pod-template-hash,
    // container image, or resource requests differ from this Sandbox's own.
    //
    // Defaults to false: Reclaim deliberately prefers a warm Pod over a
    // revision-exact one, because wake latency is the whole point of the
    // strategy. A false value therefore permits a waking sandbox to come back on
    // a different template revision, image, or resource spec. That drift is not
    // silent — the controller records the adopted revision and image in
    // status.podInfo and emits a ReclaimDrift event (see Observability).
    //
    // Set to true for pools where a workload must resume byte-identically, at the
    // cost of falling back to cold start whenever the pool holds no matching
    // revision (notably during a SandboxSet rollout).
    // +optional
    // +kubebuilder:default=false
    RequireSameRevision *bool `json:"requireSameRevision,omitempty"`

    // CreateOnNoStock falls back to the existing cold-start CreatePod path when
    // no compatible donor is available within ReclaimTimeout. Defaults to true
    // so that a wake never fails merely because the pool is drained.
    // +optional
    // +kubebuilder:default=true
    CreateOnNoStock *bool `json:"createOnNoStock,omitempty"`

    // ReclaimTimeout bounds the pick-and-lock attempts before the
    // CreateOnNoStock fallback engages. Mirrors SandboxClaim.Spec.WaitReadyTimeout.
    // +optional
    // +kubebuilder:default="30s"
    ReclaimTimeout *metav1.Duration `json:"reclaimTimeout,omitempty"`
}
```

`SandboxSetSpec.PauseStrategy` is copied verbatim onto each created Sandbox and is
already part of the update-revision hash, so no `SandboxSet` API change is needed —
setting `reclaim` on the pool propagates to every sandbox in it.

#### 3. `PodInfo.Name` — the new authoritative pointer

```go
type PodInfo struct {
    // Name is the name of the Pod currently serving this Sandbox. It differs
    // from the Sandbox's own name once the Sandbox has adopted a reclaimed Pod,
    // because Pod names are immutable. Empty means the legacy convention holds
    // and the Pod is named after the Sandbox.
    // +optional
    Name string `json:"name,omitempty"`

    Annotations map[string]string `json:"annotations,omitempty"`
    Labels      map[string]string `json:"labels,omitempty"`
    NodeName    string            `json:"nodeName,omitempty"`
    PodIP       string            `json:"podIP,omitempty"`
    PodUID      types.UID         `json:"podUID,omitempty"`
}
```

A single accessor hides the fallback so call sites cannot get it wrong:

```go
// PodNameFor returns the name of the Pod currently bound to box. It prefers the
// recorded pointer and falls back to the legacy name-equality convention for
// sandboxes that have never been reclaimed.
func PodNameFor(box *Sandbox) string {
    if n := box.Status.PodInfo.Name; n != "" {
        return n
    }
    return box.Name
}
```

#### 4. Conditions and reasons

```go
const (
    // Pause
    SandboxPausedReasonReclaimPauseSucceed = "ReclaimPauseSucceed"

    // Resume
    SandboxResumeReasonReclaimAdopt   = "ReclaimAdopt"
    SandboxResumeReasonReclaimNoStock = "ReclaimNoStock"   // fell back to cold start
    SandboxResumeReasonReclaimFailed  = "ReclaimFailed"
    SandboxResumeReasonReclaimTimeout = "ReclaimTimeout"

    // Drift: the adopted Pod's template-hash or image differs from this Sandbox's
    // own. Emitted as an Event alongside a successful adopt; it is informational,
    // not a failure, and never blocks the resume.
    SandboxResumeReasonReclaimDrift   = "ReclaimDrift"
)
```

No new `SandboxPhase` is introduced. `Reclaim` uses the existing
`Paused → Resuming → Running` progression, which keeps every external consumer
(gateway, SDK, dashboard) working unchanged.

#### 5. Status counter

```go
// ReclaimCount records how many times this sandbox resumed by adopting a pooled Pod.
// +optional
ReclaimCount int32 `json:"reclaimCount,omitempty"`
```

Parallel to the existing `RecycledCount`, and the cheapest way to spot a sandbox
thrashing through the pool.

### Implementation Details

#### 1. Pause path

`Reclaim` reuses `ensureStopPaused` with a different success reason, and nothing else:

```go
func (r *commonControl) EnsureSandboxPaused(ctx context.Context, args EnsureFuncArgs) error {
    switch strategyType(args.Box) {
    case agentsv1alpha1.PauseStrategyReclaim:
        return ensureStopPaused(ctx, r.Client, args,
            agentsv1alpha1.SandboxPausedReasonReclaimPauseSucceed)
    default:
        return ensureStopPaused(ctx, r.Client, args,
            agentsv1alpha1.SandboxPausedReasonStopPauseSucceed)
    }
}
```

**No active CSI unmount happens on pause** (D5). On-demand mounts are published by the
agent-runtime sidecar rather than by kubelet, so deleting the Pod does not by itself
unpublish them; cleaning that up is owned by a separate patch already in flight. Writing
a reset signal here as well would duplicate that work and race with it.

The consequence is worth stating explicitly: `Reclaim` pause is byte-identical to `Stop`
pause apart from the reason string. It therefore inherits `Stop`'s existing behaviour,
edge cases and test coverage wholesale, and needs no pause-specific tests of its own.
Everything that distinguishes `Reclaim` from `Stop` lives on the resume side.

On reaching `Paused`, **clear `status.podInfo`** (name, uid, ip, nodeName). A stale
pointer is the failure mode that would make the controller reconcile against a Pod
that now belongs to somebody else.

#### 2. Resume path: pick, lock, adopt

`handleResume` gains a strategy branch. Only the `pod == nil` case differs:

```go
if pod == nil {
    if strategyType(box) == agentsv1alpha1.PauseStrategyReclaim {
        adopted, err := r.reclaimControl.AdoptPooledPod(ctx, box, newStatus)
        if err == nil && adopted {
            return nil          // wait for the next reconcile to observe the Pod
        }
        if err != nil && !isNoStock(err) {
            return err
        }
        // no stock (or reclaim disabled for this failure): fall through to cold start
        r.recorder.Event(box, corev1.EventTypeWarning,
            string(agentsv1alpha1.SandboxConditionResumed),
            agentsv1alpha1.SandboxResumeReasonReclaimNoStock)
    }
    _, err := r.podControl.CreatePod(ctx, CreatePodArgs{Box: box, NewStatus: newStatus, IsResume: true})
    return err
}
```

`AdoptPooledPod` composes existing claim-engine pieces:

1. **Resolve pool.** `spec.pauseStrategy.reclaimStrategy.poolName`, else
   `labels[LabelSandboxPool]`. If neither is present the Sandbox did not come from a
   pool and cannot be reclaimed — return a terminal error and fall back to cold start.
2. **Pick.** Call `pickAnAvailableSandbox` with a candidate filter that layers on top
   of `preCheckCandidate`. The filter is deliberately split into **hard** predicates
   (a donor that fails these cannot function, so it must never be picked) and
   **soft** predicates (policy, off by default so wake latency wins):

   *Hard — always enforced:*
   - `AnnotationLock` empty (already enforced by `preCheckCandidate`);
   - `LabelSandboxIsClaimed != true` (not already somebody's sandbox);
   - Pod exists, is `Running`, and is not being deleted;
   - `spec.runtimes` equal, so the injected sidecar set matches. **This is a physical
     prerequisite, not a preference**: a donor Pod without the CSI sidecar
     (`RuntimeConfigForInjectCsiMount`) has no endpoint for `ProcessCSIMounts` to talk
     to and therefore cannot be re-mounted at all, and one without `agent-runtime`
     leaves the `/init` handshake in `Initialize` with nowhere to go. Adopting either
     would produce a sandbox that is `Running` but broken, which is worse than a cold
     start.

   *Soft — only when `RequireSameRevision: true`:*
   - `pod-template-hash == box.Status.UpdateRevision`;
   - image and container resources equal the original Sandbox's, reusing
     `checkCandidateResize` semantics.

   With the default (`RequireSameRevision: false`) any donor passing the hard
   predicates is adoptable, and the resulting drift is recorded rather than prevented
   — see step 5.
3. **Lock.** `performLockSandbox` with `LockTypeUpdate`. Conflict → `RetriableError` →
   requeue and retry until `ReclaimTimeout`.
4. **Adopt.** The ordered patch sequence in [Adopt](#architecture-overview). Steps
   must be in this order because the donor Sandbox CR carries a *controller*
   ownerReference from the Pod; deleting the donor before re-pointing the Pod would
   cascade-delete the very Pod we are trying to keep.
5. **Record, including drift.** Set `status.podInfo` from the adopted Pod, bump
   `status.reclaimCount`, set `SandboxConditionResumed` reason `ReclaimAdopt`. Then
   compare the donor's `pod-template-hash` and container image against
   `box.Status.UpdateRevision` and the Sandbox's own template; on any difference,
   emit a `ReclaimDrift` Event naming both values and increment
   `sandbox_reclaim_drift_total`.

   This step is what makes the permissive default safe to operate. Accepting a
   mismatched donor is a deliberate latency/consistency trade; letting the sandbox
   come back on a different image with *nothing* recording that fact is not, because
   it turns a platform-level decision into an undebuggable per-incident mystery. With
   drift recorded, "the sandbox behaved differently after waking" is answerable from
   `kubectl describe sandbox` alone.
6. **Return.** Do not attempt `Initialize` in the same reconcile. Let the next
   reconcile observe the Pod through the normal path, which already calls
   `Initialize` after Pod recreation.

The donor Sandbox CR is deleted with `PropagationPolicy: Orphan`:

```go
orphan := metav1.DeletePropagationOrphan
err := cli.Delete(ctx, donor, &client.DeleteOptions{PropagationPolicy: &orphan})
```

Orphan is belt-and-braces — the Pod's ownerReference has already been re-pointed, so
there is nothing left for the GC to cascade to — but it makes the delete safe even if
step 4a silently failed.

#### 3. Breaking the name binding

This is the invasive part. Every site that assumes `pod.Name == sandbox.Name` must go
through `PodNameFor`.

**3a. Pod lookup — `sandbox_controller.go Reconcile`.** *(landed in PR #1356)*

```go
box := &agentsv1alpha1.Sandbox{}
if err := r.Get(ctx, req.NamespacedName, box); err != nil {
    return reconcile.Result{}, client.IgnoreNotFound(err)
}

pod := &corev1.Pod{}
podKey := types.NamespacedName{Namespace: box.Namespace, Name: agentsv1alpha1.PodNameFor(box)}
if err := r.Get(ctx, podKey, pod); client.IgnoreNotFound(err) != nil {
    return reconcile.Result{}, err
} else if errors.IsNotFound(err) {
    pod = nil
}
```

This requires the Sandbox to be fetched **before** the Pod, which inverts the current
order. That inversion is unavoidable: the Pod's name is only knowable from the
Sandbox's status.

**3b. Pod event mapping — `pod_event_handler.go`.** *(landed in PR #1356)*

The handler must derive the *Sandbox* key from the Pod, not use the Pod's own key.
Reading the **controller ownerReference** is strictly better than reading a label: it is
authoritative, needs no lookup, and adoption keeps it correct because step 4a re-points
the ownerReference in the same patch that re-stamps the labels, so there is no window in
which the ownerReference names the donor while the labels name the original.

(`LabelSandboxUID` would also serve as a join key — it is stamped on every Pod and is
always a valid label value, unlike `LabelSandboxName`, which is dropped for names longer
than 63 characters — but it is the second-best option here.)

The landed helper resolves a `types.NamespacedName` and matches the API *group* rather
than the whole `apiVersion` string, so a Pod created under a different served version of
`agents.kruise.io` still resolves:

```go
func sandboxKeyForPod(obj client.Object) types.NamespacedName {
    key := types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}
    if ref := metav1.GetControllerOf(obj); ref != nil && isSandboxControllerRef(ref) {
        key.Name = ref.Name
    }
    return key
}
```

One deliberate difference from the earlier draft above: a Pod with **no** resolvable
Sandbox owner falls back to its own name instead of being dropped. Dropping would turn a
malformed or partially-written Pod into a silently lost reconcile; the fallback costs
nothing and keeps the event flowing.

`ScaleExpectation.ObserveScale` calls switched from `utils.GetControllerKey(pod)` to the
same derived key, otherwise scale expectations are recorded against a key no reconcile
will ever consume and the controller stalls waiting for a delete it already observed. The
*observed* name stays `pod.GetName()` — the key tracks the Sandbox, the observed item is
still the Pod.

**3c. Pod creation — `pod_control.go`.** *(not landed — still needed for this proposal)*

`generateBasePodFromSandbox` keeps `Name: box.Name` for the cold-start path. Add an
override so a future caller can name a Pod independently, but do not use it for
adoption — an adopted Pod keeps the donor's immutable name:

```go
type PodGenerateArgs struct {
    ...
    // PodName overrides the generated Pod name. Empty means box.Name (legacy).
    PodName string
}
```

**3d. Audit list.** Every remaining consumer of the equality assumption must be
found and fixed. Known candidates:

| Consumer | Risk |
| --- | --- |
| `pkg/webhook/sandbox/**` | validating webhook may reject a Pod whose name does not match its Sandbox |
| TrafficPolicy controller / `GlobalTrafficPolicy` | selects Pods by `LabelSandboxUID` — already correct, verify no name fallback |
| sandbox-gateway (wake-on-traffic) | routes by sandbox identity; must read `status.podInfo`, not construct a name |
| `pkg/sandbox-manager/**` (E2B path) | `sandboxcr` claim/recovery code derives Pod names |
| Checkpoint controller | `spec.podName` must be populated from `status.podInfo.name`, never derived |
| `agent-recovery-cli` | cross-node recovery reconstructs mounts against a named Pod |
| e2e / integration helpers | many will assert `pod.Name == sandbox.Name` |

#### 4. Storage re-mount

No new mount code. `Initialize` already does exactly what is required, and the
mount-path guarantee is structural: `CSIMountConfig.MountPath` is persisted inside
`AnnotationCSIVolumeConfig` on the *Sandbox*, which adoption does not touch. The
donor Pod's own mount annotation (usually empty for a pool sandbox) is irrelevant —
`Initialize` reads the original Sandbox's annotation.

Two things must hold for this to work on an adopted Pod:

1. **The CSI sidecar must be present in the donor Pod.** It is injected by
   `InjectSandboxRuntimes` from `spec.runtimes` containing
   `RuntimeConfigForInjectCsiMount`. Hence the candidate filter requires equal
   `spec.runtimes`. A donor without the sidecar cannot be mounted and must not be
   picked.
2. **Credentials must be fresh.** `reinitSecurityToken` runs before
   `ProcessCSIMounts` in `Initialize`, and STS-mode credentials are re-read from the
   Secret at `GenerateNodePublishVolumeRequest` time. A long idle window may have
   expired the original token; the existing ordering already handles this, and it is
   the reason `Initialize` must not be reordered.

The mount lands on a staging directory and is symlinked to the user target path
(`pkg/agent-runtime/storage-cli/link/symlink.go`), so the in-container path is
reproduced exactly.

**PVC-backed volumes cannot be restored** — see
[Hard Constraints](#hard-constraints).

#### 5. Pool accounting

Free. `modifyPickedSandbox` already clears the donor's ownerReferences "to make
SandboxSet scale up", and adoption then deletes the donor CR. Net effect on the
SandboxSet: one owned Sandbox disappears, so it creates one replacement. The paused
Sandbox was never counted in the pool (claiming removed its ownerReference), and it
still is not.

Worth stating explicitly because it is the cost of the feature: **every reclaim
consumes one unit of pool stock.** A SandboxSet serving `N` concurrent wakes must be
sized for that, or wakes degrade into cold starts. This is the same pressure
cold-start claim traffic already applies, and `PoolAutoscaler` reacts to it the same
way.

#### 6. Crash safety

Adoption is a multi-object mutation and the controller can die in the middle. Two
annotations make every intermediate state recoverable:

- On the **original** Sandbox: `agents.kruise.io/reclaim-adopted-from: <donor-uid>`,
  written *before* the Pod patch and removed after the donor delete succeeds.
- On the **donor** Sandbox: `agents.kruise.io/reclaim-donor-of: <original-uid>`,
  written as part of the lock.

Recovery rules on reconcile:

| Observed state | Action |
| --- | --- |
| original has `reclaim-adopted-from`, no `status.podInfo.name` | donor Pod not yet patched → release the donor lock, delete marker, retry |
| `status.podInfo.name` set, donor CR still exists | finish: delete donor CR (Orphan) |
| donor CR gone, marker still present | remove marker, done |
| donor has `reclaim-donor-of`, but original is gone (deleted mid-flight) | donor Pod is orphaned → delete donor Pod, delete donor CR |

The last row is the one that leaks resources if unhandled: the original Sandbox was
deleted after the Pod was re-homed but before `status.podInfo` was written, leaving a
Running Pod owned by nothing. A finalizer on the original Sandbox (`SandboxFinalizer`
already exists) held until the marker is cleared closes this.

#### 7. Admission rules

Six rules bound what a `Reclaim` sandbox may ask for. They ended up split across three
enforcement points rather than one webhook, because neither CEL nor the webhook tree as
it stands can carry all of them; the 2026-12-10 entry in
[Implementation History](#implementation-history) records why.

- `pauseStrategy.type: Reclaim` + non-empty `spec.volumeClaimTemplates` → **reject**.
  Silently losing PVC data on wake is not an acceptable degradation. *Enforced by
  `ValidateReclaimPauseStrategy` in the SandboxSet validating webhook, and re-checked
  in `AdoptPooledPod`, which degrades to a cold start instead of adopting. CEL cannot
  express it: controller-gen emits the field with
  `x-kubernetes-preserve-unknown-fields` and no declared type, so a rule referencing it
  fails to compile and takes the whole CRD down with it.*
- `pauseStrategy.type: Reclaim` + `spec.persistentContents` containing `memory` or
  `ip` → **reject**. Neither can be honored by adoption; `filesystem` is tolerated
  only in the sense that the on-demand mounts carry it. *CEL on `SandboxSpec`,
  `has()`-guarded.*
- `pauseStrategy.type: Reclaim` + `hibernateStrategy` set → **reject** as
  contradictory configuration. *Both directions are CEL on `PauseStrategy`:
  `hibernateStrategy` only under `Hibernate`, `reclaimStrategy` only under `Reclaim`.*
- `reclaimStrategy` set with a `type` other than `Reclaim` → **reject**, mirroring how
  `hibernateStrategy` is only meaningful under `Hibernate`. *CEL on `PauseStrategy`, as
  above.*
- `pauseStrategy.type: Reclaim` on a Sandbox with no `LabelSandboxPool` and no
  explicit `reclaimStrategy.poolName` → **not enforced at admission**. There is nowhere
  to reclaim from, but the controller already handles it: `AdoptPooledPod` emits a
  `ReclaimNoStock` warning event and the resume falls back to a cold start, so a
  misconfigured sandbox degrades instead of being unusable. Rejecting it at admission
  would also make the pool label mandatory for a field that is optional today.
- Changing `pauseStrategy.type` **to** `Reclaim` on a Sandbox that currently has a
  running Pod with PVC volumes → **not implemented**. This one needs the *Sandbox*
  validating webhook, and the tree only has webhooks for `sandboxset`,
  `sandboxtemplate`, `sandboxupdateops` and `pod`. Until it exists the
  `AdoptPooledPod` guard above is what keeps such a sandbox safe: it never adopts, so
  the Pod is recreated by the cold-start path exactly as `Stop` would.

## Hard Constraints

These are Kubernetes-level facts, not design choices. They bound what `Reclaim` can
promise and must be stated up front.

**1. `pod.spec.volumes` is immutable.**
A Pod's volumes cannot be changed after creation. `generateBasePodFromSandbox`
injects `VolumeClaimTemplates` PVCs into `pod.Spec.Volumes` at creation time:

```go
pvcName, err := GeneratePVCName(template.Name, box.Name)
...
volumes = append(volumes, corev1.Volume{
    Name: template.Name,
    VolumeSource: corev1.VolumeSource{
        PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvcName, ...},
    },
})
```

An adopted donor Pod therefore **can never carry the original Sandbox's PVCs**. The
PVCs themselves survive pause (they are named from the Sandbox name and are not
deleted), but nothing can attach them to a Pod that is already Running. Attaching them
would require deleting the donor Pod and creating a new one — which is exactly the
cold start `Reclaim` exists to avoid, so the benefit would be zero.

Consequence: **`Reclaim` requires `volumeClaimTemplates` to be empty.** All durable
state must live in `spec.ondemandVolumesMount`, which is mounted at runtime by the
agent-runtime sidecar and is therefore not subject to Pod spec immutability. This is
the reason the design centers on on-demand CSI mounts rather than treating them as one
option among several.

**2. Pod IP is not preserved.**
The adopted Pod keeps its own IP, on its own node. `persistentContents: [ip]` cannot
be honored. `status.sandboxIp` and `status.podInfo.podIP` must be refreshed from the
adopted Pod, and consumers that cached the old IP (gateway routing, memberlist) must
re-resolve. `status.nodeName` changes too, which also means node-local caches, image
warmth and any node-scoped probe state (PodProbeMarker) are re-established from
scratch.

**3. Pod name is immutable.**
Hence `status.podInfo.name` becomes a permanent, mutating pointer rather than a
derivable value. Every name-derived shortcut in the codebase becomes a bug.

**4. Pod spec resources and image are the donor's — by design.**
If the original Sandbox was inplace-updated (image or CPU/memory) after it left the
pool, the adopted Pod will not match. Under the default
(`RequireSameRevision: false`) this is **accepted, not filtered**: the sandbox resumes
on the donor's image and resource spec, and the difference is recorded via
`ReclaimDrift` events and `sandbox_reclaim_drift_total`.

This is a conscious trade — wake latency and pool utilization are worth more than
spec exactness for workloads whose real state lives in remote on-demand storage. The
boundary of the trade is the hard `spec.runtimes` predicate: sidecar composition is
not drift, it is a functional prerequisite, so a donor that cannot be re-mounted is
never adopted regardless of policy.

Two consequences operators must plan for:

- A sandbox that inplace-updated to an image the pool does not carry will keep
  waking on the *pool's* image. If that is unacceptable for a given workload, that
  workload should set `RequireSameRevision: true` and accept cold-start fallback
  during rollouts, or should not use `Reclaim`.
- Resource drift can move a sandbox off the spec its owner requested, including
  downward. Workloads with hard resource floors should pin via
  `RequireSameRevision: true`.

## Decision Points

Resolution status as of 2026-12-09:

| # | Decision | Status |
| --- | --- | --- |
| D1 | Pool pick runs inside the sandbox controller, calling the claim engine directly | **Decided** |
| D2 | Donor Sandbox CR deleted with `PropagationPolicy: Orphan` | **Decided** |
| D3 | Adopt any warm Pod (`RequireSameRevision` defaults to `false`) | **Decided**, with two amendments |
| D4 | Fall back to cold start after `ReclaimTimeout` | **Decided** |
| D5 | No active unmount on pause; a separate patch owns CSI cleanup | **Decided** |
| D6 | Name-decoupling refactor lands as a standalone PR first | **Decided** |
| D7 | No feature gate; `pauseStrategy.type` is itself the opt-in | **Decided** |

All seven decision points are settled. The full rationale for each option is retained
below so the alternatives stay reviewable.

**D1. Where does the pool pick run?** *(DECIDED: A)*
- **A. Inside the sandbox controller**, calling `pkg/lifecycle/claim` directly.
  One hop, lowest wake latency, works uniformly for the SandboxClaim and E2B paths,
  and follows the `recycle.go` precedent of the controller resolving the origin
  SandboxSet from `LabelSandboxPool`. Cost: the controller gains a dependency on the
  claim engine and on Sandbox list/update RBAC it may not currently hold.
- **B. Emit a `SandboxClaim`** with a new `spec.reclaimFor: <sandbox-name>` and let
  the sandboxclaim controller do the pick, then hand the Pod over. Cleaner separation
  and no new RBAC on the sandbox controller, but adds a CR round-trip plus a second
  controller's requeue interval to every wake — directly against the latency goal.

**D2. Disposition of the donor Sandbox CR.** *(DECIDED: A)*
- **A. Delete with `PropagationPolicy: Orphan`** after the Pod's ownerReference has
  been re-pointed. Simple, and the SandboxSet replenishes the pool via the existing
  ownerReference-removal mechanism.
- **B. Recycle it back to the pool.** Its Pod is gone, so recycle would have to create
  a new one — that is a cold start spent on the pool instead of on the user, and it
  doubles API traffic. Rejected unless there is a reason to keep the donor's identity.

**D3. Revision and compatibility strictness.** *(DECIDED: B, with two amendments)*

Adopt any warm Pod. Best wake latency and best pool utilization;
`RequireSameRevision` defaults to `false` and remains available as an opt-in for
workloads that must resume byte-identically.

Two amendments make the permissive default operable:

- **`spec.runtimes` equality is promoted to a hard predicate** and is deliberately
  *not* governed by `RequireSameRevision`. A donor Pod without the CSI sidecar has no
  endpoint for `ProcessCSIMounts`, and one without `agent-runtime` leaves the `/init`
  handshake nowhere to go; adopting either yields a sandbox that reports `Running` but
  cannot serve work, which is strictly worse than a cold start. This is a functional
  prerequisite rather than a consistency preference, so it is not a policy knob.
- **Drift is recorded, not silent.** `ReclaimDrift` events carry both the expected and
  the actual revision/image, backed by `sandbox_reclaim_drift_total` and
  `sandbox_reclaim_donor_rejected_total`. The substantive objection to B was
  undebuggability — a sandbox resuming on a different image with nothing recording the
  fact — and recording the drift removes that objection while keeping all of B's
  latency benefit.

Rejected alternative: requiring matching `pod-template-hash`, image and resources by
default. A waking sandbox would come back exactly as it left, but during a SandboxSet
rollout the pool can hold no matching revision, so wakes would degrade to cold start
precisely when the platform is under the most pressure.

**D4. Behavior when the pool has no stock.** *(DECIDED: A)*
- **A. Fall back to cold-start `CreatePod`** after `ReclaimTimeout`
  (`CreateOnNoStock: true`). A wake always succeeds; latency becomes bimodal. Requires
  a `reclaim_fallback_total` metric so the fallback rate is visible, because
  otherwise "reclaim got slow" is indistinguishable from "reclaim broke".
- **B. Keep retrying and leave the sandbox Paused.** Predictable latency when it does
  wake, but an inbound request that triggered the wake now fails or hangs. For
  wake-on-traffic this is a user-visible outage, so it should not be the default.

**D5. CSI unmount on pause.** *(DECIDED: C — neither)*
- **A. Best-effort reset signal with a short timeout**, mirroring
  `ensureCSIResetSignal`. Clean `NodeUnpublishVolume`, no leaked staging dirs or open
  OSS connections, and a hung runtime cannot block pause.
- **B. Just delete the Pod** and rely on kubelet/CSI cleanup. Fastest pause, but
  on-demand mounts are published by the agent-runtime sidecar rather than by kubelet,
  so nothing may actually unpublish them.
- **C. Do nothing here; a separate patch owns CSI cleanup.** *(chosen)* The concern B
  raises is real, but it is not this feature's to solve: on-demand mount teardown is
  being fixed in its own patch, which will apply to `Stop` and `Hibernate` pauses and to
  Pod deletion generally. Emitting a reset signal from the `Reclaim` pause path as well
  would duplicate that logic and race with it, and would leave `Reclaim` the only
  strategy with a special-case unmount. Revisit if that patch does not land before
  `Reclaim` does — until then `Reclaim` inherits whatever cleanup `Stop` already has.

**D6. Scope of the name-decoupling refactor.** *(DECIDED: A)*
- **A. Land `PodInfo.Name` + `PodNameFor` + the three binding fixes as a standalone
  PR first**, with no behavior change (the field is simply never set yet), then land
  `Reclaim` on top. The refactor is mechanical but touches webhooks, gateway,
  checkpoint, recovery-cli and e2e; merging it separately means a bisectable
  regression boundary and the risky part ships without a feature flag attached.
- **B. One PR.** Faster to review as a whole, but any post-merge Pod-resolution bug is
  entangled with the new feature.

**D7. Feature gate.** *(DECIDED: no gate)*
`Reclaim` ships without a `features.DefaultFeatureGate` entry.

The argument for one was consistency with `RuntimeAIOGate` and
`CachePodLabelSelectorGate`, plus a cluster-wide kill switch that does not require a CRD
rollback. The argument against, which won: `pauseStrategy.type` is *already* opt-in per
Sandbox/SandboxSet, so a cluster that never sets `Reclaim` is untouched by the feature
and has nothing to disable. A gate would add a second, coarser switch over a knob that
is already fine-grained, and would put the new code path behind a flag that production
clusters must remember to flip — which tends to mean the path ships untested rather than
safely.

The name-decoupling refactor (D6-A, PR #1356) is separately safe to roll back without a
gate, because nothing writes `status.podInfo.name` until `Reclaim` lands.

The cost is that the rollback hazard below is mitigated procedurally rather than in
code. That is accepted.

## Security

**Tenant isolation on the adopted Pod.** The donor is a *fresh pool sandbox*, so it
holds no previous tenant's data — this is structurally safer than recycle, which has
to scrub a used sandbox. `AnnotationsClearedOnRecycle` documents exactly which keys
must not leak (`AnnotationSecurityRules` carries a tenant's L7 egress rules and
possibly credentials; `AnnotationEnvdAccessToken`, `AnnotationRuntimeAccessToken`).
Adoption must apply the same discipline in the opposite direction: the donor's own
claim-time annotations must not survive onto the original Sandbox. Since adoption
moves the **Pod** and leaves all Sandbox annotations on the original CR, the risk is
confined to Pod-level metadata — Pod labels/annotations inherited from the pool
template. These must be reviewed and re-stamped in step 4b, not merely added to.

**Credentials.** No new credential path. `reinitSecurityToken` re-mints before
`ProcessCSIMounts`, and STS credentials stay short-lived by construction.

**Namespace boundary.** Donor and original must be in the same namespace. The
`CSIMountHandler` already requires `NodePublishSecretRef.Namespace` to equal the
system namespace, and cross-namespace reclaim would break that invariant.

**DoS via pool drain.** A tenant that can pause and wake at high frequency consumes
pool stock each cycle and can starve cold-start claim traffic for other tenants.
Mitigations: the existing `SandboxAnnotationPriority` ordering in the pick path, plus
a per-SandboxSet reclaim rate limit if this shows up in practice. Flagged as a
follow-up rather than solved here.

## Observability

Metrics:

- `sandbox_reclaim_total{result="adopted|no_stock|failed|timeout"}` — the fallback
  ratio is the headline health signal.
- `sandbox_reclaim_duration_seconds{phase="pick|lock|adopt|initialize"}` — a
  histogram per phase, because "reclaim is slow" is otherwise undiagnosable. Compare
  against `sandbox_resume_duration_seconds` for the cold-start path.
- `sandbox_reclaim_drift_total{kind="revision|image|resources"}` — how often an
  adopted donor differed from the Sandbox's own spec. Under the permissive default
  this is expected to be non-zero; what matters is that it is *visible* and that a
  sudden step change correlates with a SandboxSet rollout rather than with a bug.
- `sandbox_reclaim_donor_rejected_total{reason="locked|claimed|runtimes_mismatch|not_running|revision_mismatch"}`
  — why usable-looking donors were skipped. `runtimes_mismatch` in particular means
  the pool and the reclaiming sandboxes have divergent sidecar composition, which is a
  pool configuration error rather than a transient condition.
- `sandboxset_pool_stock` already exists via `status.availableReplicas`; alert on it
  approaching zero for reclaim-enabled pools.

Events: `ReclaimAdopt`, `ReclaimDrift`, `ReclaimNoStock`, `ReclaimFailed`,
`ReclaimTimeout` on the Sandbox, each naming the donor. `ReclaimDrift` carries both
the Sandbox's expected revision/image and the donor's actual values, so the common
"it woke up different" question is answerable without reading controller logs.

Logs: every adopt logs original Sandbox, donor Sandbox, donor Pod, and the revision
comparison result. Adoption is surprising enough when reading logs that it must be
self-explanatory.

`kubectl get sandbox` already prints `Status`, `Claimed`, `RecycledCount`; adding
`RECLAIMS` from `status.reclaimCount` and making `Message` carry the adopted Pod name
keeps the common debugging case in one command.

## Compatibility and Upgrade Strategy

- **CRD.** `PauseStrategyType` gains an enum value; `PodInfo` and `SandboxStatus` gain
  optional fields. All additive. Old controllers ignore them.
- **Old controller + new CRD.** A pre-existing controller seeing
  `pauseStrategy.type: Reclaim` would fail enum validation on the *old* CRD, so the
  CRD must be upgraded before any Sandbox sets `Reclaim`. Standard ordering.
- **New controller + old Sandboxes.** `status.podInfo.name` is empty, `PodNameFor`
  falls back to `box.Name`, behavior is byte-identical to today. The refactor in
  D6-A is a no-op for every existing sandbox.
- **Rollback.** If the controller is rolled back after a Sandbox has adopted a Pod,
  the old controller will look for `pod.Name == sandbox.Name`, not find it, and
  conclude the Pod is missing — then create a second Pod. This is the one genuinely
  dangerous rollback, and with no feature gate (D7) it is mitigated **procedurally
  only**. The downgrade runbook must require that no Sandbox carries a non-empty
  `status.podInfo.name`, which is checkable before rolling back:

  ```sh
  kubectl get sandbox -A -o json \
    | jq -r '.items[] | select((.status.podInfo.name // "") != "")
             | "\(.metadata.namespace)/\(.metadata.name)"'
  ```

  Any output means a reclaim-adopted Sandbox exists and the controller must not be
  downgraded until those Sandboxes are deleted or re-paused under a strategy that
  recreates their Pod by name. Rolling back D6-A *alone* is always safe, because
  nothing sets the field until `Reclaim` lands — which is precisely why D6-A ships
  first.
- **Webhook.** The validating webhook must be deployed with the new admission rules;
  otherwise an invalid combination (Reclaim + PVC) is accepted and fails at wake time,
  which is the worst possible place to discover it.

## Test Plan

**Unit**

- `PodNameFor` fallback matrix: empty status, set status, set-then-cleared.
- Candidate filter, hard predicates: donor with mismatched `spec.runtimes` (missing
  CSI sidecar; missing agent-runtime) must **never** be adopted regardless of
  `RequireSameRevision`; locked donor; already-claimed donor; donor whose Pod is
  missing, not Running, or being deleted.
- Candidate filter, soft predicates with `RequireSameRevision=false` (default):
  revision mismatch, image mismatch and resource mismatch are all **adoptable**, and
  each must produce a `ReclaimDrift` event plus the matching
  `sandbox_reclaim_drift_total{kind}` increment.
- Candidate filter, soft predicates with `RequireSameRevision=true`: the same three
  mismatches must instead reject the donor and fall through to the next candidate.
- Adopt ordering: assert the Pod patch precedes the donor delete in the fake client's
  action log.
- Crash recovery: one test per row of the recovery table in §6, each starting from the
  persisted state and asserting convergence.
- Webhook: each rejection rule in §7, positive and negative.

**Integration (envtest)**

- Pause → Pod deleted, Sandbox survives, `status.podInfo` cleared,
  `Paused=True/ReclaimPauseSucceed`.
- Resume with a warm pool → donor Pod adopted, ownerReference re-pointed, labels
  re-stamped, donor CR gone, SandboxSet scales up by one, `Initialize` runs,
  `Phase=Running`, `reclaimCount=1`.
- Resume with an empty pool and `CreateOnNoStock=true` → cold-start Pod named after
  the Sandbox, `ReclaimNoStock` event, `status.podInfo.name` empty again.
- Resume with an empty pool and `CreateOnNoStock=false` → stays `Resuming`, retries,
  `ReclaimTimeout` after `ReclaimTimeout` elapses.
- Two Sandboxes resume concurrently against a one-donor pool → exactly one adopts,
  the other falls back; no double-booking (assert via `AnnotationLock` conflict count).
- Reclaim during a SandboxSet rollout, default (`RequireSameRevision=false`) → a
  donor on the *new* revision is adopted, `ReclaimDrift` is emitted, and the sandbox
  resumes without waiting for the rollout.
- Reclaim during a SandboxSet rollout with `RequireSameRevision=true` → no donor
  matches until the rollout completes; wakes fall back to cold start in the interim.
- Pool whose template drops the CSI sidecar while reclaimed sandboxes still declare
  `runtimes: [csi]` → every donor is rejected on the hard predicate, wakes fall back
  to cold start, and `sandbox_reclaim_donor_rejected_total{reason="runtimes_mismatch"}`
  makes the misconfiguration visible rather than presenting as unexplained latency.
- Original Sandbox deleted mid-adopt → donor Pod cleaned up, no orphan.

**E2E**

- NAS-backed sandbox: write a marker file to `/workspace`, pause, resume via reclaim,
  assert the marker is present **at the same path** and that `mount` inside the
  container reports the expected source.
- OSS STS-mode mount with an idle window longer than the token lifetime → resume must
  re-mint and re-mount successfully.
- Wake-on-traffic (`AutoPausePolicy.Resume.OnIngressTraffic`) against a
  reclaim-paused sandbox: measure end-to-end wake latency and compare with `Stop` on
  the same template. This is the number that justifies the feature.
- Reclaim a sandbox twice in a row; assert the Pod name changes each time and the
  controller never reconciles against a stale pointer.

## Implementation History

- 2026-12-09: initial proposal, based on upstream `master`
  (`api/v1alpha1/sandbox_types.go`, `pkg/controller/sandbox/core/{util,common_control,pod_control,sandbox_initializer,recycle}.go`,
  `pkg/controller/sandbox/{sandbox_controller,pod_event_handler}.go`,
  `pkg/lifecycle/claim/engine.go`).
- 2026-12-10: the name-decoupling refactor (§3a, §3b) landed as a standalone PR,
  [openkruise/agents#1356](https://github.com/openkruise/agents/pull/1356), based on
  `master@1ffae80`. Implementing it found three further bindings the initial audit had
  missed — the two scale-expectation sites in `core/pod_control.go` and
  `core/upgrade_control.go`, and the Sandbox lookup in
  `pkg/webhook/pod/validating/pod_delete.go` — so "the three hard bindings" is now "the
  six hard bindings". §3c (naming a Pod independently of its Sandbox) is still open and
  still required by this proposal.
- 2026-12-10: D2, D5 and D7 settled; all seven decision points are now decided.
  **D2** confirmed as proposed — donor Sandbox CR deleted with
  `PropagationPolicy: Orphan`. **D5** resolved as *neither* original option: no active
  CSI unmount on pause, because on-demand mount teardown is owned by a separate patch in
  flight that will cover all pause strategies; the pause path is now byte-identical to
  `Stop` apart from the reason string. **D7** resolved as *no feature gate* —
  `pauseStrategy.type` is already a per-Sandbox opt-in, so a cluster-wide switch would
  be a coarser duplicate of a knob that is already fine-grained. The rollback hazard
  consequently loses its code-level mitigation and gains a runbook check instead.
- 2026-12-10: the `Reclaim` strategy itself landed as **PR #1366**, stacked on #1356.
  Two deviations from this document are worth recording. **Pool acquisition does not
  take `infracache.Provider`**: the sandbox controller's manager already registered its
  Sandbox informer and field indexes, and building a second `pkg/cache.Cache` on that
  manager re-registers the same indexes and fails to start, so `claim.PickForReclaim`
  takes a two-method `ReclaimPool` interface served by a plain client-backed list. D1 is
  still honored — the controller calls into the claim package, which still owns
  `preCheckCandidate`, `pickFromCandidates` and the optimistic lock. **The crash marker
  stores the donor name, not its UID**: recovery has to look the donor up, and Sandbox
  objects carry no UID label to list by; identity is still verified before the delete
  because the donor was locked with the resuming sandbox as its `AnnotationOwner`.
  §3c was dropped as unnecessary: an adopted Pod keeps the donor's immutable name, so no
  code path ever needs to *choose* a Pod name independent of its Sandbox.
- 2026-12-10: CI on #1366 rejected the §7 admission rules as written. The
  `volumeClaimTemplates` rule cannot be compiled by the API server at all: controller-gen
  emits that field with `x-kubernetes-preserve-unknown-fields` and no declared type, so
  CEL has nothing to resolve `self.volumeClaimTemplates` against, and every CRD carrying
  the rule failed to install — which took down `unit-tests` and all six e2e suites rather
  than just the validation. So §7 is **not** CEL-on-CRD as first implemented. The
  `volumeClaimTemplates` check moved to `ValidateReclaimPauseStrategy` in the SandboxSet
  validating webhook, with a second guard in `AdoptPooledPod` that degrades to a cold
  start instead of adopting, so a Sandbox that predates the webhook still cannot be
  corrupted. The three rules CEL *can* compile stayed on the CRD (`persistentContents`
  with `memory`/`ip`, `hibernateStrategy` under `Reclaim`, `reclaimStrategy` under another
  type), each `has()`-guarded on `type` — reading an absent optional field is a CEL
  evaluation error, not `false`, so an empty `pauseStrategy: {}` would have been rejected
  by the API server. The remaining unimplementable rule is unchanged: switching an
  *existing* sandbox to `Reclaim` while its running Pod already has PVC volumes needs a
  Sandbox validating webhook, and none exists in the tree. The four metric series from
  §Observability are still deferred.
