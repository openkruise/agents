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

Set `spec.pauseStrategy.type: Reclaim` to wake a Sandbox with an existing
Pod from its SandboxSet. Pause runs PrePause and deletes the Pod as Stop
does. Once the Pod disappears, the controller reports `ReclaimPauseSucceed`.
There is no extra CSI unmount signal.

The paused Sandbox (receiver) keeps its identity, policies and CSI configuration.
The pool member (donor) supplies its running Pod, memory, writable filesystem
and IP. **The donor's template replaces the receiver's template overrides**,
including image, resources, container environment and command. Stop and
Hibernate retain their existing behavior.

Claim labels and non-reserved Pod annotations take precedence over donor
defaults. The controller uses the keys in `agents.kruise.io/updated-metadata-in-claim`
to copy the receiver's template values before computing the revision. The
ownership patch applies the same overrides to the Pod. The receiver keeps
its owner and internet-access labels. E2B extension labels also survive the
transfer. Ordinary E2B metadata stays on the Sandbox.

With runtime initialization enabled, the receiver's `init-runtime-request`
annotation supplies the original `envVars` to envd via `/init` before PostResume.
These variables apply to new processes started through envd. The existing
container process keeps its startup environment.

## Proposal

### Admission and selection

SandboxSet, SandboxTemplate and SessionService webhooks reject PVCs, memory or
IP persistence and hibernation options with Reclaim. CEL enforces the state and
hibernation rules but cannot inspect the untyped `volumeClaimTemplates` field.
SandboxSet admission checks referenced templates for PVCs on create, reference
change or enabling Reclaim. Rollout and creation recheck the resolved template
and report incompatibilities on the pool. Claim also checks before cold creation.

Direct and ingress wakes use the existing Claim lock. Reclaim selects donors
in the receiver's namespace using its `agents.kruise.io/sandbox-pool` label.
Quota, autoscaling and recycle behavior stay unchanged. During rollout either
revision is eligible under any upgrade policy. SandboxUpdateOps still wakes the
previous template first and applies the requested patch through the upgrade lifecycle.

Reclaim skips donors with `status.phase=Recycling` or `status.recycledCount > 0`
during selection and recovery. Both checks matter because Recycle restores
pool ownership before incrementing the count. Recycle clears user metadata
on the Sandbox but can leave it on the Pod and its template. Recycled donors
can become eligible again once Recycle clears the previous claim's labels and
annotations from both. If the initial selection finds no eligible donor, cold
creation starts immediately.

An eligible donor must be available, unclaimed and own a running, Ready Pod.
The Pod must have no deletion timestamp and match the donor's observed revision.
Check both templates and the Pod for PVCs. Runtimes and TLS ports must match.
Preserve approval requirements and verify probe targets.
Probe changes require Claim's dynamic update support. Virtual nodes read probes
at creation.

### Transfer and delivery

```mermaid
flowchart TD
    A[Resume] -->|Saved marker| B[Recover by UID and owner]
    A -->|No marker| C[Select from eligible donors]
    C -->|Eligible| D[Lock donor and transfer Pod]
    C -->|No initial candidate, no pool or receiver PVCs| E[Create Pod from receiver template]
    B -->|Another claimant won| E
    D -->|Initial lock conflict with another candidate and attempts left| C
    D -->|Lock retries exhausted, next reconcile| B
    B -->|Transferred| F[Refresh receiver template and persist binding]
    D -->|First transfer and immediately resumable| N[Start eligible /init alongside template refresh]
    N --> K
    D -->|Otherwise| F
    F --> I[Check the bound Pod]
    I -->|Ready| K[Save binding, confirm resume and increment reclaimCount]
    K --> M[Retire donor, clear marker and finish initialization]
    M --> H
    I -->|Awaiting readiness| L[Wait for a Pod event]
    L --> I
    I -->|Binding changed or incompatible Pod| J[Persist cold fallback and remove the adopted Pod]
    J --> E
    E --> G[Initialize and restore mounts]
    G --> H[Run PostResume and any pending installer before Ready]
```

A direct wake can complete in one reconcile using the API server's write responses.

1. Use Claim's pick cache and recheck the selected Pod. Save the donor and Pod
   names and UIDs plus the receiver generation in `agents.kruise.io/reclaim-adopted-from`.
2. Lock the donor with the receiver UID and record its name in
   `agents.kruise.io/reclaim-donor-of`. Transfer Pod ownership, identity labels,
   access settings and template hash in one metadata patch. Keep the Pod spec intact.
3. Check the transferred Pod against the target template, PVCs, probes and
   init containers. On a first transfer with an immediately resumable Pod,
   start the runtime handshake using its actual address and a snapshot of the
   receiver metadata. Approval, PostResume, installer and cleanup hooks keep
   initialization serialized. Token issuance and CSI mounts always wait.
4. In order, refresh the receiver template and immutable hash if needed, then
   save the binding. An immediately resumable first transfer, including a
   revision change, records `Running`, `Resumed=True` and one `reclaimCount`
   increment in the same version-checked status write. Keep Ready false.
   Waiting and recovery paths persist `Resuming` first. Cold fallback never
   increments the count.
5. After saving the binding, delete the locked donor with orphan propagation
   and UID/version preconditions. Clear the marker and, on success, the pause
   finalizer in one patch. Join the handshake before issuing credentials or
   restoring mounts. On this path and its retries, check the Sandbox version
   when recording token expiration and use the returned version for Ready.
   Publish Ready only after all required work succeeds.

On initial selection, only a donor lock conflict (HTTP 409) triggers an immediate
retry. Try up to three distinct donors from the same pool snapshot, updating
the receiver marker before each lock. If candidates run out or all three locks
conflict, return the last conflict and keep the marker for normal recovery.

If the bound Pod loses readiness, keep the binding and wait for a Pod event.
Resume on the same Pod when it becomes Ready.

Both paths wait for required approval, initialize the runtime, issue
credentials, restore mounts from `e2b.agents.kruise.io/csi-volume-config` and run
PostResume before publishing Ready. A transferred Pod may hold an older token.
An HTTP 401 from `/init` therefore leaves it unready. If an installer patch is
pending on the transferred Pod, finish initialization and PostResume before
starting the installer. Keep Ready false through PostUpgrade. The original
resume request waits for Ready or a terminal installer failure. Idle time
in the pool does not count toward auto-pause.

### Recovery

A failed write, new generation, pause or deletion interrupts inline progress.
Cancel and join any outstanding handshake before leaving the reconcile. The
runtime may already have accepted the request. Recovery rechecks ownership
and binding before retrying initialization on the same Pod. A transferred Pod
is never returned to inventory, even if the binding write failed.
Retries wait for cached receiver and Pod versions to catch up and resolve saved
identities before selecting again. API errors and cancellation propagate.

| State observed after interruption | Recovery |
| --- | --- |
| Pod still belongs to the recorded donor | Revalidate eligibility and acquire or resume the lock. Cancel if the receiver changed or another claimant won. |
| Receiver owns the Pod but the template write failed | Recover the template from the locked donor if the receiver is unchanged. Preserve a newer receiver spec and record the actual Pod revision. |
| Template was refreshed but the status write failed | Restore the binding with `Resumed=False`. The next reconcile uses the same compatibility check as a fresh transfer. |
| Donor disappeared but the Pod cache still shows its old owner | Verify the Pod resource version before clearing an unbound transfer marker. On conflict, keep the marker and retry. |
| Receiver already recorded the binding | Confirm resume on the bound Pod. The regular upgrade flow handles later template edits after resume. |
| A name resolves to a different UID | Leave the replacement untouched. |
| Receiver pauses again or starts deleting | Release the donor lock or delete the transferred Pod before completing cancellation. Keep the marker until cleanup finishes. |
| Malformed marker | Emit a warning and discard the marker. |
| Resume confirmed but marker still present | Retry donor deletion and marker cleanup without incrementing the count again. Leave any foreign replacement Pod untouched. A new pause or deletion runs its usual lifecycle. |

The donor rechecks a matching lock after one minute because receiver events
do not enqueue it. If the receiver disappears or moves on, verify the Pod's
resource version before unlocking. Retry conflicts with the lock intact.
Retire donors whose Pod is missing, terminating or transferred.

### Pod identity and observability

An adopted Pod keeps its name. [PodNameFor](https://github.com/openkruise/agents/pull/1356)
uses `status.podInfo.name` with the Sandbox name as the default. Owner changes
enqueue the receiver even if the template hash stays the same.

If the default Pod name is taken by a non-terminating Pod whose controller
reference names a different Sandbox, use `generateName` with the Sandbox prefix
or a prefix derived from its name. Record the API server's assigned name in
the create expectation and Sandbox binding. Normal Pod status sync fills in the UID.
If the binding write fails, the next reconcile uses the expectation to find the
Pod and verifies its owner. This recovery relies on the in-memory expectation
and a successful Create response. A previous generation of the same Sandbox
still waits for GC.

| Condition or event reason | Meaning |
| --- | --- |
| `ReclaimAdopt` / `ReclaimDrift` | Adopted the same / a different template revision. |
| `ReclaimNoStock` | No pool or eligible donor. Start cold creation in the same reconcile. |
| `ReclaimColdStart` | Binding changed or the Pod is incompatible. Skip further pool picks. |
| `ReclaimFailed` | Receiver PVCs cause immediate cold creation. Missing approval configuration blocks adoption. A terminal Pod ends resume. |

The controller logs each successful donor lock, Pod ownership transfer and
receiver binding write with `pool`, `receiver`, `donor`, `pod` and `podUID`.
The binding log follows the successful status patch.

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
  donor exclusion during and after recycle, selection errors, bounded lock retries,
  single-reconcile delivery with a stale cache, interrupted transfers, name conflicts and binding retries,
  probe compatibility, idle timing, readiness recovery and immediate
  cold fallback. Verify CRD installation with envtest.
- E2E cases cover pool rollouts, first adoption, marker recovery, PostResume
  on the same container with restored claim variables, metadata across
  adoption and upgrades, replenishment, inventory shortages and Pod protection.
- Follow up with concurrent wakes against one donor and a
  NAS-backed mount restored at the same path. Compare ingress wake latency
  against `Stop` on the same template.
