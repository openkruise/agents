# Sandbox Pod restart policy

## Problem and API

A terminal Pod currently ends its Sandbox even when the Sandbox is still
intended to run and its PVC-backed data survives. This includes kubelet
evictions, application failures, successful exits, and failures before the
first successful startup. Pod-level `restartPolicy` controls containers in
one Pod; it cannot recreate a terminal Pod.

Add a separate Sandbox-level policy:

```yaml
spec:
  restartPolicy: Always
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: main
          image: example/workload:v1
```

`spec.restartPolicy` accepts `Never` and `Always`, and defaults to `Never`.
`Never` preserves existing terminal behavior. `Always` replaces owned Pods
whose phase is `Failed` or `Succeeded`, regardless of their reason or whether
they were ever Ready. The alpha controller gate `SandboxRestartPolicy` is
disabled by default and must also be enabled.

The field propagates through SandboxSet, SandboxTemplate, SessionService,
pool materialization and clone/checkpoint construction. Both inline and
referenced SandboxSet revisions include it. Omitted and explicit `Never` use
the same SandboxSet and SessionService revision input, so installing the new
CRDs does not trigger replacement without a policy change. Unclaimed pool
members can also restart; they count as non-ready pool capacity. Claimed
recovering members retain their claim slots. Pool scale-down and rolling
replacement still control membership.

This replaces the unmerged `recoveryPolicy: OnEvicted` proposal and its
`SandboxEvictionRecovery` gate. Those prototype APIs are not released
compatibility contracts. Prototype users must drain active recovery, update
the CRDs and components, and explicitly select the new policy and gate. An
existing terminal Sandbox with an owned terminal Pod can opt into `Always`.

## Lifecycle contract

Restart is a cold Pod replacement. It preserves the Sandbox UID, name,
claimed identity and retained PVCs. It does not preserve process memory,
connections, active commands, a Pod UID, or a Pod IP. Root filesystem
persistence still requires a storage integration such as RootPV.

The controller uses the normal Pod generator and the current desired template,
including template references and runtime injection. Restart does not impose
the prototype's Stop/Immediate-only restriction. It does not pin image tags:
users who require immutable images should specify digests in the template.
Kubernetes scheduling and CSI attachment rules determine placement. There is
no source-node health gate and no forced Pod deletion or node fencing.

Deletion, expiration and pause take precedence over restart. A due shutdown
deadline cannot be extended by a restart. A terminal Pod can be removed when
pausing; a live replacement follows the normal pause handler, including its
configured pause strategy. Supported explicit recycle requests and active
upgrade operations retain their existing Pod lifecycle ownership.

Disabling `Always` or its gate stops creating replacement Pods. A remaining
terminal Pod retains Failed/Succeeded behavior. An existing live replacement
completes guarded runtime initialization before becoming Ready, even if
initialization needs further retries. Rollback still requires draining
Recovering instances before installing a controller that does not understand
the new phase.

## Original storage and blocked conditions

For a newly created `Always` Sandbox, the controller records original PVC
names and UIDs before creating the first Pod. A PVC can be Pending and unbound:
this permits `WaitForFirstConsumer`. When binding is observed, the controller
also pins its PV name and UID. For an existing Sandbox opting in, the baseline
is the storage observed when the controller first processes that policy.

After recording this baseline, restart never provisions a replacement PVC or
adopts another PVC/PV with the same name. It validates owner references for
controller-created claims, PV claim references, deletion state and all recorded
identities. It checks the generated Pod's PVC names as well, so a mutable
template reference cannot introduce unrecorded storage between reads.

Missing, deleting, lost or replaced storage is reported as
`RestartBlocked=True`, with reason `StorageIdentityViolation`, and `Ready=False`.
The original baseline is retained. The controller periodically rechecks the
same identities without deleting the source Pod or creating a replacement.
A transient stale observation can clear naturally; a truly replaced volume
requires operator intervention rather than automatic adoption. Unsafe Pod
ownership or replacement identity is also blocked. API failures and unavailable
templates remain retryable and include their underlying diagnostic message.

## Durable restart and retry behavior

`status.recovery` stores the volume baseline, source Pod UID, replacement UID,
attempt reservation, retry count and next retry time. It is status, not desired
policy. The controller performs these steps:

1. Persist `Recovering`, `Ready=False`, and a pending runtime initialization
   condition. Clear both published IP fields before any Pod deletion.
2. Record or validate original storage. Wait for blocked identities to become
   valid without adopting replacement storage.
3. Delete only the recorded terminal Pod with a UID precondition and normal
   graceful deletion. Wait for actual absence and use create/delete expectations.
4. Persist a new attempt reservation and retry deadline before creating a Pod.
   API retries, AlreadyExists responses, and controller restarts reuse that
   reservation instead of allocating another generation.
5. Create through PodControl, stamp the source/attempt identity and record the
   observed replacement Pod UID. A replacement that fails or completes becomes
   the next source Pod and repeats the cycle. A disappearing replacement can
   also be retried within the existing restart episode.
6. When the replacement is Running/Ready, run the existing runtime, security
   token and CSI initializer against its new address. Publish the new endpoint
   and Ready together only after initialization succeeds. This is not a resume
   operation and does not invoke PostResume.

Retries continue while `Always` is enabled and the Sandbox is intended to run.
There is no total recovery timeout or maximum attempt count. Replacement
reservations and retryable API/initialization failures use persisted exponential
backoff: 10, 20, 40, 80, 160, then 300 seconds. Further retries stay at 300
seconds. Ten continuous minutes of Ready reset the backoff; brief readiness
does not. Initialization calls have a 30-second per-call context deadline and
retry on the same Pod. A Pending or unready Pod is observed rather than killed
on a timer. Container failures that never make the Pod terminal remain governed
by Kubernetes' container restart policy.

Status patches explicitly remove cleared fields and use UID/resourceVersion
guards for restart state, plus resource-version expectations. The security
token annotation write uses an optimistic lock and propagates its resulting
resourceVersion into initialization. Thus initialization can commit its own
status without masking a concurrent pause, deletion or spec change.

## Routing and E2B

The internal phase/state are `Recovering`/`recovering`. Route projection retains
the Sandbox identity and removes its old endpoint, even if a stale object still
contains an IP. Recovering routes cannot serve traffic or trigger paused wakeup.
Quota remains allocated until actual deletion.

E2B GET/List project recovery as running intent, keeping the public running/paused
enum. Both connect endpoints check authentication and ownership, then return
503 without changing deadlines or pause state while recovery is in progress.
Clients retry connect after recovery. No transparent replay of user operations
is promised. Authorized kill requests delete owned terminal Sandboxes rather
than returning success solely because the instance is no longer listed.
Reserved failed objects and cross-owner lookups retain their protections.

## Rollout and validation

Install generated CRDs and update Manager/Gateway consumers before enabling
the controller gate. Start with selected test templates. No RootPV code changes
or new Prometheus collectors are required.

Regression tests cover default/Never behavior, Failed and Succeeded Pods,
failures before first Ready, initial PVC snapshots, delayed binding, storage
identity violations, UID-guarded deletion, durable reservations, controller
restart during backoff, repeated failures, capped retries, initialization
failure, disabling the policy during initialization, stale resume hooks,
pool scaling, interrupted claim accounting, revision compatibility,
pause/expiry precedence, route withdrawal and E2B behavior. Generation,
focused package tests, race checks, lint and a Linux controller build are part
of validation.

An earlier eviction-only prototype was smoke-tested with a real kubelet
emptyDir eviction and a local-path PVC in an isolated Kubernetes 1.37 cluster.
It retained Sandbox/PVC/PV identities and PVC contents across a controller
restart during backoff. That historical run is not validation of this revised
Always state machine. The new design still needs integration-specific runtime
and storage testing before rollout, including RootPV, gVisor/Kata and actual
SDK/runtime network round trips.
