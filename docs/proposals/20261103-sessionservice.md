---
title: "SessionService: Replica Management and Session Affinity"
authors:
  - "@wqlparallel"
reviewers: []
creation-date: 2026-11-03
last-updated: 2026-12-24
status: provisional
---

# SessionService: Replica Management and Session Affinity

## Table of Contents

- [SessionService: Replica Management and Session Affinity](#sessionservice-replica-management-and-session-affinity)
  - [Table of Contents](#table-of-contents)
  - [Summary](#summary)
  - [Motivation](#motivation)
    - [Goals](#goals)
    - [Non-Goals](#non-goals)
  - [Proposal](#proposal)
    - [Architecture](#architecture)
    - [API and Data Model](#api-and-data-model)
      - [Session Protocol](#session-protocol)
      - [Gateway access tokens](#gateway-access-tokens)
      - [Persistence](#persistence)
    - [Flow 1: Routing and Rebinding](#flow-1-routing-and-rebinding)
    - [Flow 2: Activity, Pause, and Expiry](#flow-2-activity-pause-and-expiry)
    - [Flow 3: Autoscaling](#flow-3-autoscaling)
    - [Flow 4: Rolling Updates](#flow-4-rolling-updates)
    - [Flow 5: Binding Synchronization](#flow-5-binding-synchronization)
  - [Compatibility and Tests](#compatibility-and-tests)
  - [Implementation History](#implementation-history)

## Summary

SessionService provides stable ingress and persistent Session bindings. Ordinary Sandbox unavailability retains existing bindings and returns errors under both `BestEffort` and `Strict`. Replicas are fixed or HPA-managed.

This document proposes new APIs and behavior; it does not describe an implemented feature. The test coverage below is planned validation for the implementation.

## Motivation

Session affinity must survive scaling and updates.

### Goals

- **Stable data-plane endpoint**: Keep the UID-based data-plane domain name stable for the lifetime of a SessionService while backend Sandbox instances scale and update. Recreating the SessionService gives it a new UID and endpoint. The platform maintains mappings between SessionService, Sessions, and Sandboxes; applications only need to retain the association between their business sessions and platform Sessions.
- **Session affinity**: Route requests by the Session ID in the request header. Support `BestEffort` affinity, which prefers the bound Sandbox, and `Strict` affinity, which requires it. Setting `maxSessionsPerSandbox: 1` limits each Sandbox to one bound Session at a time.
- **Autoscaling**: When HPA is configured, use its `minReplicas` and `maxReplicas`, together with per-instance Session capacity `maxSessionsPerSandbox`, to adjust the replica target according to Session capacity demand. Normal scale-down preserves valid bindings and reclaims only instances without valid bindings.
- **Idle lifecycle management**: Expire Session bindings after a configured idle threshold and release instances without valid bindings during scale-down. Alternatively, pause instances to retain their state and resume them when subsequent requests arrive.

### Non-Goals

- **Isolation between Sessions**: Sessions sharing a Sandbox do not receive separate filesystems, processes, or networks. `maxSessionsPerSandbox: 1` only limits the number of concurrent bindings; it does not define an additional execution environment model within the Sandbox.
- **Environment continuity across rebinding**: Switching a Session ID to another Sandbox does not automatically migrate files, memory, processes, or background tasks. `BestEffort` permits selecting another instance but does not guarantee execution environment continuity. Applications are responsible for any required state migration and recovery.
- **Automatic Session environment cleanup**: The platform manages Session bindings and releases binding capacity; it does not automatically clean up all application-created state within a Sandbox. SessionService is not recommended for applications that require environment resets after Sessions end or strong isolation between Sessions.

## Proposal

### Architecture

Each Manager replica contains API, Session logic and Infra.

```mermaid
flowchart TB
    Client[Client / SDK] -->|Business requests| Gateway[sandbox-gateway]
    Gateway -->|Proxy| Sandbox[Sandbox]
    subgraph Manager[sandbox-manager]
        direction LR
        A["Replica A<br/>API → Session logic → Infra"]
        B["Replica B<br/>API → Session logic → Infra"]
        A <-->|Peer binding sync| B
    end
    subgraph Controller[sandbox-controller]
        direction LR
        SC[SessionService Controller]
        BC[Sandbox Controller]
    end
    subgraph Scaling[Autoscaling]
        direction LR
        Prom[Prometheus] --> Adapter[Prometheus Adapter]
        Adapter -->|External Metrics API| HPA
    end
    Client -->|Session API| Manager
    Gateway -->|Allocate / SyncSession| Manager
    Manager -.->|Async route updates| Gateway
    Manager <-->|Bindings / watch| Kube[Kubernetes API]
    Controller <-->|Reconcile / watch| Kube
    Kube -.->|Lifecycle| Sandbox
    Manager -->|All replicas: local Q + capacity| Scaling
    Scaling -->|HPA updates /scale| Kube
    style Manager fill:#f0fdf4,stroke:#16a34a,stroke-width:2px,stroke-dasharray:6 4
    style Controller fill:#fff7ed,stroke:#ea580c,stroke-width:2px,stroke-dasharray:6 4
```

| Component | Responsibilities |
| --- | --- |
| `sandbox-gateway` | Check identity/port/Session header; proxy and report activity after forwarding. |
| `sandbox-manager` | API: HTTP/JWT, errors and Session endpoints; Session logic: allocation, lifecycle, peer sync and wait/capacity metrics; Infra: `BindingStore`, with annotation codecs, capacity checks and conditional writes in `infra/sandboxcr`. Any replica handles Sessions. |
| `sandbox-controller` | SessionService Controller: replicas/Revisions/pause/updates; Sandbox Controller: instance lifecycle. Creates/deletes instances to match the target. |

Controller is independent; shared annotation codecs are neutral.

### API and Data Model

`SessionService` is namespaced. A binding is `(SessionService UID, session_ID) → Sandbox UID`; one slot per Session, regardless of request count.

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: SessionService
metadata:
  name: code-agent
  namespace: demo
spec:
  replicas: 5
  template:
    spec:
      containers:
        - name: agent
          image: registry.example.com/code-agent:v2
          ports: [{containerPort: 8080}]
  ports: [8080]
  updateStrategy:
    maxSurge: 25%
  sessionPolicy:
    affinity: BestEffort
    maxSessionsPerSandbox: 4
    pauseAfterIdle: 30m
    expireAfterIdle: 6h
```

Following `SandboxSetSpec.EmbeddedSandboxTemplate`, `template` and `volumeClaimTemplates` are embedded directly under `spec`. A future `embedSandboxSet` field may support SandboxSet plus Claim provisioning as a mutually exclusive alternative. The complete supported embedded creation input is recorded in each `ControllerRevision`; rollouts freeze capacity/affinity/provision type and queue later templates.

Fixed mode sets `spec.replicas`, returning `SessionCapacityExhausted` when full. Valid HPA owns `/scale`, enables capacity waits, and requires explicit `maxSessionsPerSandbox` in 1–512. Lowering it retains bindings; fixed mode may omit it but still obeys platform limits.

#### Session Protocol

| Item | Definition |
| --- | --- |
| Endpoint | `https://svc-{port}-{sessionServiceUID}.{baseDomain}`, using the complete Kubernetes `metadata.uid` UUID, without a Short ID allocator or namespace in the hostname. The previous name-based format is not supported. |
| Header | Missing or one empty `X-Kruise-Agent-Session-ID` creates and allocates a new Session; one nonempty value reuses an existing Session. |
| ID | Generated by the allocating component after authentication: cryptographically random 128-bit IDs encoded as 22-character unpadded base64url. ASCII `^[A-Za-z0-9_-]{22}$`, case-sensitive, without trimming or normalization; scoped to the SessionService. IDs are published only after binding confirmation. |
| Authentication | With Gateway `enable-auth`, send the SessionService UUID token in exactly one `X-Access-Token` header on every request, including Session reuse. A Session ID or cookie provides affinity only. |
| Proposed JWT support | A separate `e2b-traffic-access-token` JWT would carry `sessionService.sessionServiceId` and `sessionService.sessionServiceUid`. The proposed verifier checks signature, validity, UID and port before allocation or resume. |

Gateway SessionService support is disabled by default. Set `ENABLE_SESSION_SERVICE=true` in the Gateway Deployment and restart it to enable routing and the dedicated SessionService watch. When disabled, requests retain the existing E2B handling.

The endpoint has one label before `{baseDomain}`, so the existing wildcard certificate for `*.{baseDomain}` covers it. Recreating the same namespace/name produces a different UID and hostname. Requests to the deleted UID return `401 Unauthorized` with `enable-auth` and `404 SessionServiceNotFound` otherwise.

Native APIs use an independent Manager HTTP server on a different port from E2B (proposed default `:8081`, configurable with `--kruise-api-bind-address`). All paths require SessionService authorization:

```text
POST /v1/sessionservice/{sessionServiceID}/traffic-access-token
GET  /v1/sessionservice/{sessionServiceID}/sessions/{session_ID}
GET  /v1/sessionservice/{sessionServiceID}/sessions?limit=50
POST /v1/sessionservice/{sessionServiceID}/sessions/{session_ID}:close
```

Get returns `sessionId, sessionServiceID, sandboxID, lastRequestAt`; List uses `nextToken`. Close idempotently deletes bindings with 200 and stores no terminal state. Unknown nonempty IDs return `404 SessionNotFound` in both management and traffic APIs; clients clear the header to create a new Session. Absence requires a complete, usable scoped observation; unavailable or incomplete observations return 503. A verified in-flight rebind retains its ID, but a later request cannot recreate an ID whose binding is gone.

Responses echo the confirmed ID even on upstream errors; creation responses set `Cache-Control: no-store`. Unknown-result empty-header requests must not be automatically retried, including GET or an allocation RPC: a retry creates another Session. A lost creation response can leave an orphan binding until configured expiry or authorized List/Close cleanup; without expiry configured, there is no automatic cleanup guarantee.

After admission, an invalid Session header returns `400 InvalidSessionID`. An unavailable bound Sandbox or mismatched route returns `502 BoundSandboxUnavailable`. A new Session with no eligible target receives `502 NoHealthySandbox`. Healthy targets at binding capacity return `503 SessionCapacityExhausted`. Business responses pass through. Allocation and resume deadlines exclude forwarded execution.

#### Gateway access tokens

The creation webhook removes any copied service token. The controller issues a random UUID in the SessionService annotation `agents.kruise.io/access-token` when the value is absent or empty. Scaling and member replacement preserve the token. Restrict read access to the resources and distribute the service token to authorized clients. Anyone who can read the annotations can read the credentials.

To rotate a service token, set a new random hyphenated UUID or remove the annotation and let the controller issue one. The controller preserves nonempty values. A malformed value raises an `InvalidAccessToken` Warning Event until an administrator corrects or removes it. Check the controller's issuance log and the Gateway rejection logs without printing tokens.

With `enable-auth` on, the Gateway authenticates before checking `spec.ports` or touching Session bindings.

| Condition | Gateway response |
| --- | --- |
| Missing, repeated or wrong client token, unknown or deleting service, or missing or malformed service credential | `401 Unauthorized` |
| Valid service token but port absent from `spec.ports` | `403 PortNotAllowed` |
| Cache or backend unavailable | `503 SessionManagerUnavailable` |

The controller assigns each new Sandbox its own `agents.kruise.io/runtime-access-token`, even without an injected runtime. On every exposed port, the Gateway replaces the service token with the selected member's token. New allocations skip members with a missing token or one equal to the service token. An existing binding to such a member returns `502 BoundSandboxUnavailable`.

**Upgrade all members before enabling authentication.** Upgrade the webhook and controller first. Roll out replacements for legacy members that lack credentials, allow Strict sessions to drain, and verify every member has a distinct token. A BestEffort migration can still select a legacy member during a mixed rollout. If the Gateway already uses `enable-auth` for direct Sandbox access, complete these steps and distribute the service token before upgrading the Gateway.

With `enable-auth` off, business ports keep the caller's headers. For runtime port 49983, the Gateway removes the caller's token and supplies the member credential when available. Forwarding a token does not initialize the runtime. SessionService preserves Pod template annotations. Avoid putting instance-specific credentials, runtime addresses or `init-runtime-request` in a shared template because a later resume can replay that request.

#### Persistence

Labels `agents.kruise.io/session-service-uid` and `agents.kruise.io/session-service-revision` support member selection/versioning. Members are selected by the SessionService UID label within its namespace, then verified against their controller owner reference. The following is a Sandbox resource example:

```yaml
apiVersion: agents.kruise.io/v1alpha1
kind: Sandbox
metadata:
  name: code-agent-member
  namespace: demo
  annotations:
    agents.kruise.io/session-bindings: >-
      {"AAAAAAAAAAAAAAAAAAAAAA":{"lastRequestAt":"2026-11-03T10:00:00Z"}}
```

Records hold only `lastRequestAt`; Close/expiry deletes them. UID comes from the Sandbox, SessionService UID from membership. Bind/rebind share the format. Manager receipt time is monotonic UTC RFC3339, second precision; initialize on binding, retain on rebind, update after forwarding.

Writes enforce 512 records, 128 KiB Session annotations, and 256 KiB total. 512 records with 22-character IDs use about 33 KiB. All writers cap other annotations at 128 KiB; reject oversized writes without deleting annotations.

`BindingStore` loads bindings, conditionally binds/rebinds, releases idempotently, and updates activity; it reports incomplete snapshots. Rebind checks the expected old Sandbox UID. Storage handles preconditions and writes, returning Conflict, NotFound, CapacityExhausted, Unavailable, or unknown outcomes. Manager selects candidates; cross-Sandbox writes commit separately.

### Flow 1: Routing and Rebinding

Any Manager allocates, synchronizes bindings with peers, and publishes routes. Gateway queries any Manager on cache misses. Dead/missing routes do not remove bindings. A nonempty ID with no CR/record returns 404 under both policies; only an empty-header request creates a new Session. Strict retains existing records through its finalizer.

| Sandbox state | BestEffort | Strict | New binding |
| --- | --- | --- | --- |
| Running, Ready, initialized | Reuse | Reuse | Allocate if capacity exists |
| Paused / normal Resuming | Resume original | Resume original | Commit after a resumable Paused candidate wakes |
| Creating / incomplete Claim | Wait for selected preparation | Wait for selected preparation | Do not commit |
| Ordinary NotReady, Failed or Succeeded, before retirement | 502 while unavailable, retain binding | 502 while unavailable, retain binding | Do not allocate |
| Draining or deleting | Migrate the binding and preserve the Session ID | Retain the binding until release or expiry | Do not allocate |

```mermaid
sequenceDiagram
    autonumber
    participant G as Gateway
    participant M as Manager
    participant P as Peer Managers
    participant K as Kubernetes API
    participant S as Sandbox
    K-->>M: Sandbox state event
    M-->>G: Publish route and binding projection
    G->>G: Authenticate, check route
    alt Empty header or cache miss
        G->>M: Allocate via any Manager
        M->>M: Empty header: generate ID<br/>Nonempty: require known binding
        M->>K: For creation: CAS new binding on an eligible target
        M-->>P: Publish binding update
        M-->>G: Committed route and confirmed session_ID
    else Existing bound Sandbox unavailable
        G->>G: Return 502 BoundSandboxUnavailable
    else Paused / Resuming
        G->>M: Resume original target
    end
    opt Usable route
        G->>S: Forward request once
        G-->>M: SyncSession(sessionServiceUID, session_ID, sandboxUID)
        S-->>G: Business response
    end
```

`Allocate(sessionServiceUID, session_ID, port)` generates an ID for empty-header creation or reuses known bindings. Unknown nonempty IDs return 404. Selection uses `least_session`, then Sandbox UID. Concurrent empty-header requests create independent Sessions; same-ID requests may race during recovery. Serialize per Session locally; waits hold no locks/slots. Recheck identity/state/capacity/binding afterward.

Routing never initiates migration because a bound Sandbox becomes unavailable. It returns `502 BoundSandboxUnavailable` without changing bindings, even if another Ready Sandbox has capacity. Recovery reuses the original binding. Already persisted `Moving` records still wait for Controller reconciliation within the request budget. Slow responses, connection errors, and 5xx never trigger rebinding; forwarded requests are not replayed.

### Flow 2: Activity, Pause, and Expiry

```mermaid
sequenceDiagram
    autonumber
    participant G as Gateway
    participant M as Manager
    participant C as SessionService Controller
    participant S as Sandbox
    G->>S: Forward request
    G-->>M: SyncSession after forwarding starts
    M->>S: CAS matching binding activity
    alt All bindings exceed pauseAfterIdle
        C->>S: CAS spec.paused=true, retain bindings
    end
    alt Session exceeds expireAfterIdle
        M->>S: CAS remove binding
        M-->>G: Invalidate binding projection
    end
```

`SyncSession` updates existing `session_ID + sandboxUID` bindings, ignoring late reports for other targets. Pause uses the latest activity across all bindings and retains slots; expiry evaluates Sessions individually. Replica control handles empty instances.

Idle time uses request arrivals, subject to reporting delay. Pause may interrupt execution; expiry may release bindings before completion. Close/expiry does not directly delete shared instances. Close confirms record removal; Gateway invalidation is asynchronous, and applications manage background tasks.

### Flow 3: Autoscaling

Normally, `M=maxSessionsPerSandbox`; `P` counts bound, nonterminal, nondeleting Sandboxes (including Paused/ordinary NotReady), and `A` their allocatable slots. Each Manager reports locally deduplicated waiting IDs as `localQ_i`; include BestEffort rebinding, exclude Strict failures and original-instance waits.

```text
Q = sum(localQ_i)
requiredReplicas = P + ceil(max(0, Q - A) / M)
```

A counts Ready/resumable Paused slots as `max(0, M-used)`; storage shortages contribute zero. P=5, A=15, Q=1 requires 5 replicas; A=0 requires 6, using empty instances first. Q excludes peer copies. Remove IDs after success, reusable binding, or all-waiter cancellation/timeout; retries rebuild Q after restart. Export zero for each empty request type. Duplicate IDs may temporarily overprovision; no global waiting-set sync is required.

```mermaid
sequenceDiagram
    autonumber
    participant G as Gateway
    participant M as Manager
    participant P as Prometheus / Adapter
    participant H as HPA
    participant C as SessionService Controller
    G->>M: Allocate, no capacity available
    M->>M: Register locally unique waiting ID
    P->>M: Scrape local Q and capacity
    P->>P: Sum Q, merge capacity, calculate once
    H->>P: Query demand by SessionService UID
    P-->>H: One requiredReplicas value
    H->>C: Update SessionService /scale
    C-->>M: Instance Ready and initialized
    M->>M: Commit binding, remove local wait
    M-->>G: Return route
```

After cache initialization with M, each Manager publishes gauges labeled `namespace,session_service,session_service_uid`; retain scrape identity and avoid double scraping. The waiting-session metric also carries `request_type`, for example `sandbox_waiting_sessions{request_type="new"}`:

| Metric name | Manager observation | Aggregation |
| --- | --- | --- |
| `sandbox_waiting_sessions` | `request_type="new"` for creation or `request_type="rebind"` for an existing Session, retained through the unbound interval | Sum both as Q; sum new as Q_new |
| `sandbox_bound_replicas` | P | max |
| `sandbox_available_slots` | A | min |
| `sandbox_max_sessions_per_sandbox` | M | min |
| `sandbox_bound_sessions` | B: distinct bound IDs across Revisions | max |
| `sandbox_desired_replicas` | D: spec.replicas | max |
| `sandbox_updating` | 0 or 1 | max; any fresh 1 selects rollout calculation |

Prometheus rules or Adapter queries aggregate inputs while retaining `namespace,session_service,session_service_uid` in grouping and join keys, then compute `sandbox_required_replicas`. Managers export inputs only; shared capacity uses max/min. Q:

```promql
sum by (namespace, session_service, session_service_uid) (
  sandbox_waiting_sessions
  and (timestamp(sandbox_waiting_sessions) > time() - 60)
)
```

Filter inputs by age (e.g. 60 seconds); missing capacity means unavailable metrics, not zero. Use Prometheus/Adapter; Adapter serves one value per SessionService selector through `external.metrics.k8s.io`, not Manager.

| HPA configuration | Requirement |
| --- | --- |
| Target and range | `scaleTargetRef` identifies the SessionService; users set `minReplicas`/`maxReplicas`. |
| Metric | Only the External metric above, with a `session_service_uid` selector, `target.type: AverageValue`, and `averageValue: "1"`. |
| Behavior | `behavior.scaleUp.tolerance: "0"` and `behavior.scaleDown.tolerance: "0"`; scale-down stabilization may be 300 seconds. |

Controller permits one HPA and validates capacity, metric/selector, target, zero tolerance, and cluster support without requiring samples. Failure sets `AutoscalingReady=False`, disabling waits and Updating. Admission rejects incompatible edits; runtime drift pauses metrics and rollout batches. Fixed replicas work without HPA.

Zero tolerance requires cluster support (default beta in Kubernetes 1.35), handles small gaps, and prevents surge entering the target through tolerance. `/scale` reports actual members, including surge, in `status.replicas`; propagate selector `agents.kruise.io/session-service-uid=<UID>` to Pods. Other status fields are `readyReplicas`, `currentRevision`, `updateRevision`, `replicasByRevision`, and `conditions`. See [HPA tolerance](https://v1-35.docs.kubernetes.io/docs/concepts/workloads/autoscaling/horizontal-pod-autoscale/#tolerance).

Creating, Ready, Paused, Resuming and ordinary NotReady count as replicas; replace terminal/Deleting within target. Terminal Strict records stay outside P/Q. For planned scale-down the controller first marks the selected member draining, then waits for its bindings to clear before issuing a UID/RV-guarded DELETE. While waiting it reports `DrainBlocked`. Schedulers can change HPA `minReplicas` for timed capacity.

### Flow 4: Rolling Updates

Controller tracks Revisions: `D=spec.replicas`, `S=max(1, ceil(D×25%))`, create Ready replacements before deleting old members. Batch deletions cannot exceed replacements or leave fewer than D replicas. Nondeleting members stay within D+S; terminating instances may consume extra resources.

During updates, B deduplicates bound IDs across Revisions; exclude already-bound rebind waiters from added demand:

```text
Q_new = sum(local waiting IDs with request_type="new")
U_est = B + Q_new
requiredReplicas = max(D, ceil(U_est / M))
```

B excludes unrecoverable terminal Strict records; Q_new may overcount across Managers. Rollouts only scale up: reject reductions, including `/scale`; lowering maxReplicas or scheduled scale-down waits. Persist `Updating` before surge and omit metrics until views match.

```mermaid
sequenceDiagram
    autonumber
    participant C as SessionService Controller
    participant M as Manager
    participant G as Gateway
    participant O as Old Sandbox
    participant N as New Sandbox
    C->>C: Persist revision and Updating
    C->>N: Create replacement within surge
    N-->>C: Ready
    C->>O: Mark draining
    O-->>M: Exclude from new allocations
    alt BestEffort
        C->>N: Migrate bindings and confirm Active copies
        C->>O: Remove confirmed source records
    else Strict
        G->>O: Route existing Sessions while available
        C->>C: Wait for Close or expiry to clear bindings
    end
    C->>O: Delete after observing empty bindings
    C->>C: Repeat until only new members, Ready count meets D
    C-->>M: Resume normal demand
```

Ordinary NotReady retains bindings under both policies. During planned rollout or scale-down, draining excludes the old member from new allocations. BestEffort migrates existing Sessions with their original IDs as destination capacity becomes available.

Strict bindings stay on the old member and existing Sessions can still route to it while it can serve traffic. The controller reports `DrainBlocked` with reason `SessionExpiryPending` until Close or expiry clears the bindings, then deletes the member. A released Session ID returns 404. If an external actor deletes a Sandbox first, the retention finalizer preserves its CR and bindings for cleanup. Its Pod can already be terminating.

### Flow 5: Binding Synchronization

Managers rebuild indexes after persistent cache sync; unready instances return `SessionManagerUnavailable`. Peers propagate binding updates/removals, and periodic annotation scans compensate for missed messages. Peer acknowledgments do not prove uniqueness. Any Manager handles Get/List, Close, and expiry.

```mermaid
flowchart TD
    Start[Sync cache; scan annotations] --> Ready[Any Manager handles Sessions]
    Ready --> Write[Conditional binding write]
    Write --> Peer[Broadcast binding upsert/removal]
    Peer --> Route[Refresh routes and capacity]
    Scan[Periodic annotation scan] --> Route
```

Conditional writes check Sandbox UID, membership, Sandbox state, capacity and snapshot `resourceVersion`; success updates the view and rejects stale overwrites. Conflicts use bounded backoff/rechecks; confirm unknown writes from persisted state. Corrupt records block allocation and scale-down.

Before adding a Strict session binding, the Sandbox CR must have `agents.kruise.io/session-service-session-retention` in `metadata.finalizers`. This finalizer preserves the Sandbox CR and its session binding records, but does not prevent the underlying Pod from being deleted. The Controller removes the finalizer once all session bindings have been cleared. On observed SessionService deletion, Managers reject allocation/rebinding and clear bindings through `BindingStore` idempotently; the Controller then releases the finalizers without draining business requests.

## Compatibility and Tests

Preserve SandboxSet/SandboxClaim/SandboxService compatibility. Deploy CRD/RBAC → Controller → Manager → Gateway; use Session-capable Gateways. Codecs retain unknown fields and reject corrupt records. Before rollback, stop new Sessions, close bindings and disable autoscaling.

| Scope | Coverage |
| --- | --- |
| Protocol and binding | ID/auth boundaries, concurrent empty-header creation and same-ID rebinding, Get/List/Close, conflicts/unknown outcomes, 512 generated IDs and annotation budgets. |
| Routing and lifecycle | Strict/BestEffort states, slow responses, Pause/expiry during execution, late activity, 404 for released IDs and continued routing for migrated IDs. |
| Scaling and updates | Local Q lifecycle/zeroes for both request types, sums/overcounts, missing metrics, small gaps, drain before deletion, rollout dedup without double-counting rebind waiters, Strict routing until expiry or release. |
| Binding synchronization | Multi-entry allocation, reordered/missed events, restart scans, preserving other Sessions/Sandboxes. |

## Implementation History

- 2026-11-03: Created the SessionService proposal.
