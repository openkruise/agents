---
title: Configurable Grace Period for the Pause Pod Deletion
authors:
  - "@PekingSpades"
reviewers:
  - "@furykerry"
creation-date: 2026-12-06
last-updated: 2026-12-06
status: provisional
see-also:
  - "/docs/proposals/20261021-sandbox-lifecycle-hooks.md"
  - "/docs/proposals/20260626-sandbox-auto-pause.md"
---

# Configurable Grace Period for the Pause Pod Deletion

## Table of Contents

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-Goals/Future Work](#non-goalsfuture-work)
- [Proposal](#proposal)
  - [User Stories](#user-stories)
  - [API](#api)
  - [Behavior](#behavior)
  - [Interaction with PrePause Hooks and Pause Deadlines](#interaction-with-prepause-hooks-and-pause-deadlines)
  - [Implementation Details](#implementation-details)
  - [Risks and Mitigations](#risks-and-mitigations)
- [Alternatives](#alternatives)
- [Upgrade Strategy](#upgrade-strategy)
- [Additional Details](#additional-details)
  - [Test Plan](#test-plan)
- [Implementation History](#implementation-history)

## Summary

Every Sandbox pause ends by deleting the Sandbox Pod, and the Sandbox controller issues that deletion with a fixed
5 second grace period. This proposal adds the optional field `pauseStrategy.stopStrategy.gracePeriodSeconds` to the
shared `PauseStrategy` type, so a Sandbox, SandboxSet, SandboxTemplate or SessionService can give its containers
more time to shut down when it is paused. When the field is unset, the controller keeps using 5 seconds, and
existing objects keep their revision hashes. Deleting a Sandbox is unchanged and still uses the Pod's own
`spec.terminationGracePeriodSeconds`.

## Motivation

`ensureStopPaused` in `pkg/controller/sandbox/core/util.go` deletes the Pod with `GracePeriodSeconds: 5`. Every
pause reaches that function, whatever triggered it: the sandbox-manager pause API, `spec.pauseTime`, probe-driven
pauses from `autoPausePolicy`, a direct `spec.paused` patch, and pauses that first wait for an external Checkpoint.
The kubelet sends SIGTERM (after any `preStop` hook) and kills the containers when the 5 seconds expire.

That is too short for some workloads:

- [#743](https://github.com/openkruise/agents/issues/743) points out that the hard-coded five-second grace period
  makes `preStop` unsuitable for state preparation, and the
  [lifecycle hooks proposal](./20261021-sandbox-lifecycle-hooks.md) calls it "unsuitable for a longer flush
  operation".
- VM-backed sandboxes run a VMM as the main process and keep the guest disk on a PVC from `volumeClaimTemplates`,
  so it survives a Stop pause. On SIGTERM the main process shuts the guest down so that the guest can flush its
  file systems and record a clean shutdown. Desktop guests need longer than 5 seconds for that; when they are
  killed halfway, the next resume starts from an unclean disk.

A `prePause` hook does not solve this. It runs a command inside the still-running sandbox before the Pod is deleted,
but the main process only learns that it must stop when it receives SIGTERM, and the 5 seconds start then.

The Pod's `spec.terminationGracePeriodSeconds` is not a good substitute either. Kill already uses it (deleting a
Sandbox deletes its Pod without options), and the main process receives the same SIGTERM for a kill and for a pause.
A single value would force a choice between a fast kill and a clean pause. Using it for pause would also change
every existing pool at once; see [Alternatives](#alternatives).

### Goals

- Make the grace period of the pause Pod deletion configurable per Sandbox and per pool.
- Apply it the same way for every pause trigger.
- Keep today's behavior for objects that do not set the field: the same 5 seconds, the same revision hashes and no
  rolling update when the controller is upgraded.
- Leave Sandbox deletion, recreate upgrades and recycle unchanged.

### Non-Goals/Future Work

- Changing how `pauseStrategy.type` is dispatched or implementing the Hibernate strategy.
- Changing the sandbox-manager pause wait or exposing the field through the E2B API.
- Following the Pod's `terminationGracePeriodSeconds` for pause.

## Proposal

### User Stories

#### Story 1: VM-backed pool

A pool of VM-backed sandboxes sets `gracePeriodSeconds: 60` under `pauseStrategy.stopStrategy` so the guest can shut
down cleanly when the sandbox is paused. Its Pod template keeps `terminationGracePeriodSeconds: 1`, so a kill, which
discards the sandbox anyway, stays fast.

#### Story 2: Flushing state on SIGTERM

An application flushes in-memory state to a PVC from its SIGTERM handler or a `preStop` hook and needs about
20 seconds. The pool sets `gracePeriodSeconds: 30`.

#### Story 3: Existing pools

A pool that does not set the field keeps pausing with 5 seconds. Upgrading the controller and the CRDs does not roll
its Sandboxes.

### API

`PauseStrategy` is shared by `SandboxSpec`, `SandboxSetSpec` and `SandboxTemplateSpec` (and through it
`SessionServiceSpec`), so one new field reaches all of them, as `api/v1alpha1/AGENTS.md` requires for fields that
drive the SandboxSet revision hash. It sits next to `hibernateStrategy` but, unlike it, applies to every `type`
(see [Behavior](#behavior)):

```go
type PauseStrategy struct {
	Type              PauseStrategyType  `json:"type,omitempty"`
	HibernateStrategy *HibernateStrategy `json:"hibernateStrategy,omitempty"`

	// StopStrategy configures how the Pod is stopped when it is deleted to
	// pause the sandbox. Every pause ends with that deletion, so it applies
	// regardless of Type.
	// +optional
	StopStrategy *StopStrategy `json:"stopStrategy,omitempty"`
}

type StopStrategy struct {
	// GracePeriodSeconds is the grace period of the Pod deletion that pauses
	// the sandbox. Must be between 1 and 600 when set. If unset, 5 seconds
	// is used.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=600
	// +optional
	GracePeriodSeconds *int64 `json:"gracePeriodSeconds,omitempty"`
}
```

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SandboxSet
metadata:
  name: vm-desktop
spec:
  replicas: 2
  pauseStrategy:
    type: Stop
    stopStrategy:
      gracePeriodSeconds: 60
  template:
    spec:
      terminationGracePeriodSeconds: 1
      containers:
        - name: vmm
          image: <YOUR_IMAGE>
```

- The type is `*int64`, like `DeleteOptions.GracePeriodSeconds` and `PodSpec.TerminationGracePeriodSeconds`.
- `Minimum=1`: a grace period of 0 force-deletes the Pod. The API server removes it without waiting for the kubelet,
  so the resumed Pod, which has the same name, could start while the old containers still run against the same
  volumes. Negative values have no meaning here.
- `Maximum=600` is the sandbox-manager's defensive pause wait bound (`pauseWaitMaxTimeout`, 10 minutes).
- There is no schema default. The 5 second fallback lives in the controller, so objects that do not set the field
  are stored, copied and hashed exactly as before.

### Behavior

- `ensureStopPaused` deletes the Pod with `spec.pauseStrategy.stopStrategy.gracePeriodSeconds` of the Sandbox
  being paused, or 5 seconds when it is unset. No other code path changes.
- The value comes from the Sandbox's own spec. Pool-created Sandboxes get it from their SandboxSet through
  `NewSandboxFromSandboxSet`; with `templateRef`, the SandboxSet's `pauseStrategy` takes precedence over the
  SandboxTemplate's, as for the rest of `pauseStrategy`. SessionService members and clones copy `pauseStrategy` the
  same way they do today.
- It applies regardless of `type`: the controller ends every pause with this deletion. `ensureCheckpointPaused`,
  which has no production caller, also deletes the Pod through `ensureStopPaused`.
- The first delete fixes the grace period. While the Pod is terminating, the controller only waits, so editing the
  field during a pause affects the next pause. A Sandbox deleted while its pause is in progress waits for that
  deletion to finish, because the termination path does not delete a terminating Pod again.
- The grace period is an upper bound. The pause completes as soon as the Pod is gone, so a main process that exits
  promptly on SIGTERM is not delayed.

### Interaction with PrePause Hooks and Pause Deadlines

- The controller runs the `prePause` hook (and waits for any external Checkpoint) before it deletes the Pod. The
  grace period starts only after the hook has reached a terminal result and does not shorten the hook. A pause can
  therefore take up to the `prePause` time (up to `timeoutSeconds`, 1–60 seconds, default 60, plus any wait for an
  execution slot) plus `gracePeriodSeconds`.
- A `preStop` hook in the Pod template runs inside the grace period, as with any Pod deletion.
- The sandbox-manager pause call waits until the request context ends, or at most 10 minutes. A wait timeout only
  ends the caller's wait; the pause still completes. Clients with short timeouts must allow for the `prePause` time
  plus the grace period. `Maximum=600` keeps the grace period alone within the defensive bound.
- Until the Pod is gone, resume is rejected with `SandboxIsPausing` and the Pod keeps its node resources. A longer
  grace period lengthens that window for every trigger, including `pauseTime` and auto pause, where no caller waits.

### Implementation Details

- `api/v1alpha1`: the two types above; regenerated DeepCopy and the four affected CRDs (`sandboxes`,
  `sandboxsets`, `sandboxtemplates`, `sessionservices`). The generated clientset, listers and informers do not
  change.
- No changes to sandbox-manager, the gateway or the webhooks. The existing rule that a Draft SandboxTemplate cannot
  carry a `pauseStrategy` already covers the new field.

### Risks and Mitigations

- **Longer pauses.** A long grace period holds node resources and blocks resume for longer. The field is opt-in and
  bounded by `Maximum=600`.
- **Rolling update on adoption.** Setting the field on a SandboxSet changes its revision hash and rolls the
  unclaimed pool members, like any other `pauseStrategy` change. Claimed Sandboxes keep their copied value; update
  their `spec.pauseStrategy` to change it. Setting an empty `stopStrategy: {}` also changes the hash while behaving
  like an unset field.

## Alternatives

1. **Follow the Pod's `terminationGracePeriodSeconds`.** It changes every existing pool at once. Pools copied from
   the examples set it to 1 and would pause with 1 second instead of 5. Pools that leave it unset get the default
   30 seconds; where PID 1 ignores SIGTERM (for example `sleep infinity`, as in the lifecycle hook e2e test), every
   pause would take the full 30 seconds while resume is rejected. It also ties kill and pause to one value.
2. **An opt-in to follow the Pod's value** (a `pauseStrategy` flag or a Pod template annotation). It keeps the
   default but still ties kill and pause together, and an annotation would be an API outside the typed spec.
3. **A controller flag.** It is global, while the right value depends on the workload of each pool.
4. **Rely on `prePause` hooks.** A hook is best-effort and limited to 60 seconds. If it stops the main process
   before the Pod is deleted, the kubelet restarts the container under the default `restartPolicy: Always`. It also
   cannot give the main process more time after SIGTERM.
5. **A flat `pauseStrategy.gracePeriodSeconds`, or a `stopStrategy` that is effective only for `type: Stop`.** Every
   pause ends with the same Pod deletion, whatever its `type` and whether it first waits for a Checkpoint, so the
   value applies to all types. It sits under `stopStrategy`, next to `hibernateStrategy`, to group the settings of
   that stop step.

## Upgrade Strategy

- Without the field, upgrading changes nothing: the grace period stays 5 seconds and revision hashes stay the same,
  so no pool rolls.
- Install the new CRDs before setting the field; an older CRD schema prunes it.
- To adopt the field, set it on the SandboxSet (which rolls unclaimed pool members), the SessionService, or a single
  Sandbox.
- After a downgrade, the older controller ignores the field.

## Additional Details

### Test Plan

- `TestEnsureStopPaused`: the delete options carry 5 seconds when `pauseStrategy`, `stopStrategy` or
  `gracePeriodSeconds` is unset, even if the Pod's `terminationGracePeriodSeconds` differs; they carry the
  configured value when it is set; a terminating Pod is not deleted again.
- `TestCommonControl_EnsureSandboxTerminated`: deleting a Sandbox that sets the field still deletes its Pod without a
  grace period, so the Pod's `terminationGracePeriodSeconds` applies.
- `TestComputeRevisionHashWithoutStopStrategy`: revision hashes captured before the field existed stay the same for
  no `pauseStrategy`, an empty `pauseStrategy` and `type: Stop`, in both inline and `templateRef` modes; setting the
  field changes them. `TestComputeRevisionHash` covers a change of the value.
- `TestNewSandboxFromSandboxSet`: `stopStrategy` reaches pool-created Sandboxes.
- `TestPauseStrategyStopStrategySchema`: on all four CRDs, 1 and 600 are accepted, 0, -1 and 601 are rejected, and
  neither `stopStrategy` nor `gracePeriodSeconds` gains a default.
- No e2e test is added. A possible e2e test pauses a Sandbox whose PID 1 ignores SIGTERM and checks that its Pod
  stays terminating for about the configured period.

## Implementation History

- [x] 2026-08-06: [#743](https://github.com/openkruise/agents/issues/743) requests lifecycle hooks and notes that the
  fixed 5 second pause grace period limits `preStop`
- [x] 2026-12-06: A maintainer welcomed a patch; this design was proposed in reply
  ([comment](https://github.com/openkruise/agents/issues/743#issuecomment-7454109608))
- [x] 2026-12-06: Proposal submitted together with the implementation
