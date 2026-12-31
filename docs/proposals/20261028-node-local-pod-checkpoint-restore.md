---
title: Node-Local Pod Checkpoint and Restore
authors:
  - "@zmberg"
reviewers:
  - "@TBD"
creation-date: 2026-10-28
last-updated: 2026-12-01
status: experimental
see-also:
  - "/docs/proposals/20260915-checkpoint-api-extension.md"
---

# Node-Local Pod Checkpoint and Restore

## Summary

A Sandbox that pauses today loses everything the agent had in memory: the pod is
deleted and the next resume starts a fresh process tree. This proposal keeps
that state by dumping the paused pod to the local disk of the node it ran on,
and by scheduling the resumed pod back to the same node so the dump can be read
again.

The dump itself is performed by the container runtime through the Kubernetes
v1.37 CRI `CheckpointPod` RPC. The Sandbox controller stays declarative: it
records the intent in a `Checkpoint` CR, and a new per-node DaemonSet, the
sandbox daemon, is the only component that talks to the CRI.

The restore path is not implemented in this repository. The controller hands the
checkpoint identifier to the runtime through a pod annotation; the containerd
and Kata side that consumes it is out of scope.

## Motivation

`PauseStrategy: Stop` is the only strategy the common Sandbox control implements.
It trades all in-memory state for the ability to release the pod's resources,
which is the wrong trade for a long-running coding agent: the model context,
the warmed language server, and the open shell sessions are exactly what makes
a resumed sandbox useful.

Kubernetes v1.37 ships the `CheckpointPod` CRI RPC, which lets a runtime dump a
whole pod sandbox. For a Kata pod this is a VM-level dump, so the restored
sandbox resumes the guest rather than restarting it. The declarative
`PodCheckpoint` API of KEP-5823 that would normally drive this RPC is targeted
at v1.38 and is not merged, so the orchestration has to live in this project
for now.

## Goals

- Persist the full state of a hibernating Sandbox, memory included, without
  requiring remote storage.
- Keep CRI access confined to a node-local component with a node-scoped cache
  and node-scoped permissions.
- Make the node that holds the artifacts an explicit part of the Checkpoint
  status, so the resume path can honour it.
- Pin the resumed pod back to that node through the scheduler, not around it.
- Leave the existing `Stop` pause strategy and the remote checkpoint source
  untouched.

## Non-Goals

- Copying artifacts off the node that wrote them. Restoring on another node is
  only possible when the artifact root itself is shared, see
  [Shared Storage Mode](#shared-storage-mode).
- The containerd annotation adapter and the Kata `RestoreSandbox` work that
  consume the restore annotation.
- Checkpointing a pod with more than one checkpointable container, or a pod
  carrying probes. The first stage targets a single-container Kata sandbox.
- Garbage collecting artifacts left behind by a node that never comes back.
- Adopting the community `PodCheckpoint` CRD. The `Checkpoint` CR remains the
  transitional API until KEP-5823 stabilizes.

## API Contract

`CheckpointSource` is a discriminated union keyed by `type`. A new `NodeLocal`
member locates artifacts on one node's disk:

```go
const CheckpointSourceTypeNodeLocal CheckpointSourceType = "NodeLocal"

// NodeLocalCheckpointSource locates checkpoint artifacts on a node's local disk.
// The node is named by status.nodeName, not here.
type NodeLocalCheckpointSource struct {
    // Path locates the artifacts relative to the checkpoint root the node
    // daemon is configured with; it is not an absolute host path.
    Path string `json:"path"`
}
```

Both members are now mutually exclusive and mandatory for their discriminator,
enforced by CEL on the union: `nodeLocal` must be set when `type` is `NodeLocal`
and must be absent otherwise, and symmetrically for `remote`. The previous schema
only required `remote` to be present for type `Remote`, so a `NodeLocal` location
is the first one the API server can fully validate.

`status.checkpointLocation` is written by the component that owns the artifacts.
For a node-local checkpoint that is the sandbox daemon, and the value is the
daemon's claim on the work:

```yaml
status:
  phase: Creating
  nodeName: node-a
  checkpointId: cp-7f3a1c2e-...
  checkpointLocation:
    type: NodeLocal
    nodeLocal:
      path: cp-7f3a1c2e-...
```

No new field is added to `CheckpointSpec`. Which node runs the dump is a
consequence of where the target pod is, not a user input.

The union follows KEP-5823 in shape as well as name: the member is `NodeLocal`,
its type `NodeLocalCheckpointSource` carries only `path`, the node is named by
`status.nodeName`, and `path` is relative to the checkpoint root rather than an
absolute host path. The WG's reasoning applies here too — the status should not
expose host filesystem paths, and the node that ran a dump is worth recording for
every backend, not only the node-local one.

One difference is unavoidable and worth stating: KEP-5823 has the kubelet resolve
`path` against its own checkpoint root, while here the node daemon owns that root
and resolves it. The daemon still hands an absolute directory to the runtime over
the CRI; only what it records in the status is relative.

Recording the node at the top level also fixes a gap the earlier shape had: a
shared-storage checkpoint republishes its location as `Remote`, which carries no
node name, so "which node produced this dump" used to disappear once the dump
succeeded. `status.nodeName` keeps it, which is what cross-node debugging needs.

## Pause Flow

`PauseStrategy: Hibernate` becomes functional in the common Sandbox control. It
reuses the checkpoint pause path the Sandbox-level control already had:

1. The Sandbox controller creates a `Checkpoint` CR owned by the Sandbox, with
   `persistentContents` derived from `sandbox.spec.persistentContents`. The
   Paused condition moves to `CheckpointCreating`.
2. The pod is kept alive. Deleting it first would leave nothing to dump.
3. The sandbox daemon on the node running the target pod claims the
   Checkpoint by publishing a `NodeLocal` location, then performs the dump.
4. Once the Checkpoint reaches `Succeeded`, the pause resumes its normal course
   and deletes the pod.

A cluster without the sandbox daemon deployed keeps the pause waiting in
`CheckpointCreating`. This is deliberate: silently degrading to `Stop` would
discard the state the user explicitly asked to preserve, and the stuck
condition names the missing component. There is no feature gate — a Sandbox only
reaches this path by asking for `Hibernate`.

## Sandbox Daemon

The daemon is a DaemonSet with no leader election: each instance owns the pods of
its own node, so the instances partition the work by construction.

Ownership is derived from the pod cache rather than from a separate assignment
protocol. The manager restricts the pod cache to `spec.nodeName == $NODE_NAME`,
which both bounds the daemon's memory and answers the ownership question: a
Checkpoint whose target pod is not in this cache belongs to another node's
daemon. On top of that, a pod is only eligible when its `RuntimeClass` is in the
configured allow-list, because the dump only works on a runtime that implements
`CheckpointPod`.

A reconcile proceeds as follows:

- **Claim.** A Checkpoint with no location and an eligible local pod gets a
  `NodeLocal` location and a checkpoint ID derived from its UID. Publishing the
  destination before writing anything means a crash mid-dump still leaves an
  owner for the artifacts.
- **Execute.** The claiming daemon takes the Checkpoint finalizer, creates the
  artifact directory, resolves the ready pod sandbox and its running containers
  over the CRI, and calls `CheckpointPod` with that directory as `outputPath`.
  A pod-info-only checkpoint skips the dump entirely.
- **Record.** On success the daemon computes the pod template delta against the
  owning Sandbox and writes the terminal phase. On failure it reclaims the
  directory it created and records `Failed` with the reason, rather than leaving
  a partial dump behind.
- **Release.** On deletion the owning daemon removes the directory and drops the
  finalizer. An daemon that does not own the location leaves both alone, so the
  node that holds the artifacts is the only one that can delete them.

`CheckpointPod` requires the output directory to exist, to be empty, and to be
owned by the caller, and requires the container ID list to be exactly the
containers being dumped. The daemon therefore resets the directory before each
attempt and fails the whole selection when a requested container is not
running, instead of dumping a subset.

The checkpoint ID is used as a single path element under the configured root and
is rejected if it is not, which keeps a malformed status field from escaping the
root. The response carries no digest, so none is recorded.

The daemon mounts the CRI socket and the artifact root from the host. The root
must be mounted at the same path inside the container as on the host, because
that path is handed to the runtime and resolved in the host's mount namespace.
The artifacts contain guest memory, so the directory is created without
world-readable permissions and the daemon runs as root to be able to read it
back.

## Resume Flow

When a Hibernate-paused Sandbox resumes and its pod is gone, the controller
reads the resume data from the Sandbox's checkpoints in one list: the pod
template delta that rebuilds the spec drift, the checkpoint ID, and — only for a
`NodeLocal` location — the node name. The same data feeds the `CheckpointRestore`
recreate upgrade.

The checkpoint ID reaches the runtime as a pod annotation whose key is
configured by the controller's `--checkpoint-id-annotation-key` flag. Without
that flag no annotation is written, so the restore path stays inert until a
cluster opts in.

A node-local checkpoint constrains where the pod may run. The pod is pinned with
a required node affinity term on the `metadata.name` field rather than by
setting `spec.NodeName`:

```go
req := corev1.NodeSelectorRequirement{
    Key:      "metadata.name",
    Operator: corev1.NodeSelectorOpIn,
    Values:   []string{nodeName},
}
```

Keeping the pod in the scheduler matters for failure behavior. A cordoned,
drained, or exhausted node leaves the pod `Pending` with the usual scheduling
events, whereas a direct node binding hands the kubelet a pod it can only
reject. The requirement is ANDed into every existing node selector term, since
terms are ORed against each other; preferred terms are left untouched.

## Shared Storage Mode

A node-local dump can only be restored where it was written. When the artifact
root is a shared filesystem (e.g. NAS) mounted at the same path on every
checkpoint node, the same daemon and the same pause flow produce a dump any of
those nodes can restore, without an upload step or a separate storage client.

The mode is enabled per daemon with `--shared-storage=<id>`. The value
identifies the shared filesystem and must be identical on every node mounting
it. With the flag set the daemon refuses to start unless `--checkpoint-root`
already exists: the root is the mount point, and creating it would turn a
missing mount into a local directory that collects dumps nobody else can read.
Mounting the filesystem is a node provisioning step and is not done by the
daemon.

**Publishing.** The claim and the dump are unchanged: the daemon on the pod's
node publishes a `NodeLocal` location, so the work still has exactly one owner
while the dump runs. On success the owner rewrites the location as `Remote`:

```yaml
status:
  phase: Succeeded
  checkpointId: cp-7f3a1c2e-...
  checkpointLocation:
    type: Remote
    remote:
      endpoint: nas-1          # the --shared-storage value
      path: cp-7f3a1c2e-...    # relative to --checkpoint-root
```

A failed dump never becomes `Remote`; its directory is reclaimed by the owner
as before.

**Restoring.** `GetCheckpointResumeData` reports a `Remote` checkpoint as
shared instead of reporting a node. Pod creation then:

1. Fails if `--checkpoint-id-annotation-key` is not set, because the pod would
   cold start while the checkpoint is held for nothing.
2. ANDs `agents.kruise.io/checkpoint In [true]` into every required node
   selector term, so the pod only lands on a node that runs the daemon and,
   by the deployment contract, mounts the shared filesystem.
3. Records the restored pod's name in the
   `agents.kruise.io/checkpoint-restore-pod` annotation on the checkpoint before
   creating the pod.

**The in-use claim.** A Kata VM restored from a dump maps the guest memory
file for its whole life. On a network filesystem a file unlinked from another
node does not survive through that mapping, so the artifacts must outlive the
pod restored from them, not just the Checkpoint object. A Checkpoint carries a
single finalizer, `agents.kruise.io/checkpoint`, held by the node daemon that
owns the artifacts; the controller's claim is the
`agents.kruise.io/checkpoint-restore-pod` annotation, whose value is the
restored pod's name:

- It is written with an optimistic-lock patch, even when the cached checkpoint
  already shows it. **That patch is the only ordering point between artifact
  reclamation and pod creation, and it must not be removed.** The checkpoint
  handed to pod creation comes from a list that filters out deleting objects,
  and the resource version pins that exact snapshot: a successful patch proves
  the live object is still that non-deleting snapshot. A checkpoint already
  deleted makes the patch fail with NotFound, and any concurrent write —
  including the one that sets `deletionTimestamp` — bumps the resource version
  and makes it conflict. Either way the pod is not created, so a pod can never
  reference artifacts that a daemon has already reclaimed. The release
  described below precedes every pod creation in the same reconcile, so the
  cache may also still show a claim that has just been removed; the resource
  version is the only reliable signal, and a conflict simply retries the
  reconcile.
- It is deleted by the Sandbox controller whenever the Sandbox has no pod and
  no pending pod expectations, including after the Sandbox itself is gone. The
  release lists the Sandbox's checkpoints through the sandbox-name index, so a
  checkpoint already being deleted is released as well. Only this annotation's
  key is removed; the rest of the annotation map is left untouched.
- While it is set, the daemons leave the artifacts and the
  `agents.kruise.io/checkpoint` finalizer alone. Once it is gone, whichever
  daemon sharing the same `--shared-storage` value sees the deletion first
  removes the directory and drops the finalizer. Agents with another value, or
  without the flag, ignore the checkpoint. The daemon trusts this claim: it does
  not enumerate restored pods itself, because its pod cache is node-scoped and a
  shared-storage restore can land on any checkpoint node.
- A deleting Checkpoint can stay around for as long as its restored pod runs.
  The Sandbox controller therefore settles a checkpoint delete expectation as
  soon as the deletion starts, rather than when the object disappears.

The release only runs on a controller started with
`--checkpoint-id-annotation-key`, since only such a controller can have recorded
a restore claim. Removing that flag while restored pods exist leaks their
`checkpoint-restore-pod` annotations, and the checkpoints have to be released by
hand.

**Known issue.** Kata currently writes its restore working directory,
`.kata-restore`, next to the dump, so it ends up on the shared filesystem. This
is left to a follow-up Kata change that moves it to node-local storage.

## Opt-in Kata Resource Overrides

Automatic resource overrides are disabled unless the cluster administrator sets
`agents.kruise.io/kata-vm-sizing: runtime-rs-dragonball` on the selected
`RuntimeClass`. The handler name is not used to infer the runtime implementation.
A custom handler can opt in through the same annotation:

```yaml
apiVersion: node.k8s.io/v1
kind: RuntimeClass
metadata:
  name: kata-checkpoint
  annotations:
    agents.kruise.io/kata-vm-sizing: runtime-rs-dragonball
handler: kata-dragonball
```

This is the only supported profile. It declares a runtime-rs Dragonball
configuration whose operator has enabled and validated the two native Kata
hypervisor overrides, `io.katacontainers.config.hypervisor.default_memory` and
`io.katacontainers.config.hypervisor.default_vcpus`. containerd must forward them,
and Kata's `enable_annotations` must permit them. The profile does not change
runtime configuration, enable checkpoint support, or verify the node binaries.
Go-Kata and other runtime/hypervisor combinations must use explicit native
annotations instead of this profile.

After controller-side sidecar injection, the controller sums regular-container
memory and CPU limits, falling back to requests per resource when a limit is
absent. Memory is rounded up to MiB and CPU to whole cores. A non-zero generated
memory override is at least 64 MiB, the Dragonball annotation minimum in Kata
source revision `747cfab88db5af62579a23951ed82b23c8e916ec`; zero or absent resources
do not produce an override. Init containers and sidecars injected later by
admission webhooks are not counted.

Each explicit native annotation wins, including an empty or below-minimum value;
the runtime remains responsible for validating user-supplied values. If both keys
are explicit, the controller bypasses automatic sizing and the RuntimeClass
lookup entirely. Otherwise, an absent or empty profile disables automatic
sizing, an unknown non-empty profile fails Pod generation, and RuntimeClass read
errors other than NotFound are returned for reconciliation to retry. NotFound
leaves the overrides untouched; the Pod still needs a valid RuntimeClass.

These are configuration overrides, not a guarantee of the final guest size or
freedom from OOM. In the referenced runtime-rs source, static sandbox resource
management can replace these defaults with CRI workload sizing plus runtime
overhead. Validate the deployed runtime's sizing behavior, including cases with
and without CRI sizing metadata, before opting in. Explicitly size workloads with
additional guest overhead or resources not covered by the regular-container sum.
Changing resources while paused and changing the RuntimeClass profile between
checkpoint and restore are outside the identical-configuration guarantee.

The NAS mounter example must establish the host mount before the sandbox-daemon
starts. A later rebind also requires checking that the agent sees the same mount;
its default `None` mount propagation does not follow new host mounts. Neither
matching device numbers nor a Ready Pod proves NAS I/O health. Pod Ready is also
distinct from the Sandbox controller's initialization/Ready state.

## Risks and Mitigations

**The artifacts are tied to one node.** If that node never returns, the
restored pod stays `Pending` indefinitely and the state is unrecoverable. This
is inherent to node-local storage and is the main reason the union is
extensible: the shared storage mode removes the constraint without changing
the Checkpoint contract. Operators who can use neither should keep using
`Stop`.

**No artifact garbage collection across node loss.** Artifacts are reclaimed
through the Checkpoint finalizer, which requires the owning daemon to run. A
Checkpoint whose node is permanently gone keeps its finalizer, and the disk
space is only reclaimed when the node is. Cleaning this up needs a node-liveness
signal the daemon does not currently have.

**No dump integrity check.** `CheckpointPodResponse` is empty, so there is no
digest to record or verify. A corrupted dump is only discovered at restore time.

**Daemon cache footprint.** The pod cache is node-scoped, but the Checkpoint and
Sandbox caches are cluster-wide, so every daemon holds every Checkpoint and
Sandbox in the cluster. This is acceptable at current object counts and is the
first thing to narrow if it is not.

**The runtime side does not exist yet.** The CRI RPC is defined in v1.37, but
the containerd implementation tracked in containerd/containerd#13979 has not
merged, and Kata has no `RestoreSandbox`. Until both land, a cluster can create
checkpoints only against a runtime that has been patched, which is why the daemon
is gated on an explicit `RuntimeClass` allow-list and an explicit node label.

**Dump duration.** A VM-level dump takes minutes and holds the pause open for
that long. A single RPC is bounded by `--checkpoint-timeout`, and the dump runs
at most once per Checkpoint: the terminal status write has to survive the
resource version bumped by the finalizer patch, otherwise the reconcile requeues
and pays for a second dump.

## Alternatives

**Drive the dump from the Sandbox controller.** It would avoid a new component,
but it would give a cluster-wide controller a CRI socket on every node and would
make the controller's blast radius the whole cluster. A DaemonSet keeps the
privileged surface per-node and its failure domain with it.

**Bind the restored pod with `spec.NodeName`.** Simpler, and it guarantees the
node, but it bypasses scheduler admission: an unschedulable node yields a pod
the kubelet rejects instead of a `Pending` pod with a diagnosable reason.

**Wait for the community `PodCheckpoint` API.** It is the long-term target, but
it is not merged and its fields are still moving. The existing `Checkpoint` CR
already carries the pause and upgrade flows, so extending its status union is
the smaller step and keeps the migration additive.

**Add a feature gate for Hibernate.** Rejected because `PauseStrategy` is
already the user's explicit opt-in, and a gate would turn a missing daemon into a
silent fallback to `Stop`.

## Upgrade Strategy

The API change is additive: `NodeLocal` is a new union member and a new enum value,
so existing `Remote` locations and clusters that never set a location are
unaffected. The new CEL rules only constrain objects that set a union member
inconsistent with their discriminator, which no existing writer does.

Running the sandbox daemon requires Go 1.26, which the repository already
targets, and adds a `k8s.io/cri-api` v0.37.2 dependency. No existing component
changed behavior as a result.

Enabling the feature in a cluster is three independent steps: label the nodes
whose runtime implements `CheckpointPod`, deploy the DaemonSet from
`config/sandbox-daemon`, and set `--checkpoint-id-annotation-key` on the
controller once a runtime can consume the annotation. A Sandbox only uses any of
it by selecting `PauseStrategy: Hibernate`. The shipped DaemonSet does not select
on that label: which nodes run the daemon is a deployment decision, so labelling
a node does not by itself place a daemon there, and the operator ensures the two
agree.

The shared storage mode additionally requires mounting the shared filesystem on
every labelled node, setting `--shared-storage` on the daemon, switching the
artifact root's `hostPath` type to `Directory`, and granting the controller
`patch` on Checkpoints for the `checkpoint-restore-pod` annotation. Turning the mode off again
leaves the existing `Remote` checkpoints of that filesystem without an daemon to
reclaim them, so they should be deleted while the mode is still on.

## Test Plan

Unit tests cover the daemon reconcile table — claim, dump, terminal recording,
deletion, and the rejection paths for a foreign node, an ineligible
`RuntimeClass`, a missing ready sandbox, a failing `CheckpointPod`, a
path-escaping checkpoint ID, and a misconfigured artifact root — plus the CRI
helpers that resolve the sandbox and container IDs and build the filters.

Controller-side tests cover the pause strategy dispatch, the node name reported
by `GetCheckpointResumeData` for a local versus a remote location, and the node
pinning applied at pod creation, including the merge into pre-existing affinity
terms and the absence of `spec.NodeName`.

The shared storage mode adds daemon tests for the `Remote` publication, the
artifacts guard on deletion, the endpoint match, and the shared root check, and
controller tests for the artifacts mark and release (including the stale-cache
conflict), the node label requirement at pod creation, the release points in
the Sandbox reconcile, and the early settling of the delete expectation.

End-to-end validation requires a runtime that implements `CheckpointPod` and is
therefore out of scope for CI.
