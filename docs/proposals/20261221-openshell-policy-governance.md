---
title: Control agent HTTP egress with the OpenShell proxy
authors:
  - "@DahuK"
reviewers: []
creation-date: 2026-12-21
last-updated: 2026-12-22
status: provisional
see-also:
  - "/docs/proposals/20260521-traffic-policy-and-security-profile.md"
---

# Control agent HTTP egress with the OpenShell proxy

## Summary

A weekly reporting agent follows a link to the monthly report. Can it
finish the weekly digest even if the monthly request is denied?

The [example](../../examples/openshell/README.md) runs an OpenShell HTTP
proxy next to the client in an OpenKruise Agents (OKA) sandbox. The proxy
checks each request sent to it against the task policy. In one running
sandbox, the weekly read succeeds, a monthly read and a write fail, and
the weekly read still succeeds. The reports service logs just two reads.

The example uses curl to stand in for the agent. It requires an HTTP
client that uses the proxy. Phase 2 describes how a trusted runtime could
mediate connections from untrusted programs.

## Motivation

The team can read both reports. A weekly task only needs one. A document
may also ask the agent to post a correction. All three operations use the
same host and port. A destination allowlist cannot distinguish them.

| Agent action | Task decision | Effect |
| --- | --- | --- |
| Read the weekly report with `GET /reports/weekly` | Forward | Keep the intended task working |
| Follow the link with `GET /reports/monthly` | Deny | Avoid retrieving data outside the task |
| Submit a correction with `POST /reports/weekly` | Deny | Prevent a read task from sending a write request |

The operator selects the weekly policy. The agent can change its plan
during the task, but the proxy still uses that policy for each request.
The same pattern applies to a triage agent that can read issues but
cannot post comments.

### Goals

- Apply an existing OpenShell policy to HTTP requests in a running sandbox.
- Trace the policy to the Pod serving the claim and inspect the reporter's
  process restrictions.
- Verify each decision at the destination, including a successful read
  after the denials.

### Non-goals

The default example uses a cooperative HTTP client. It adds no API, controller,
admission hook or policy translation. It does not intercept direct traffic,
inspect TLS, infer team identity or require Landlock. It uses the
container runtime's built-in process controls. A separate, optional
[seccomp experiment](../../examples/openshell/process/README.md) adds a
filter to the reporter process tree.

## Proposal

### Phase 1: evaluate HTTP requests in the running sandbox

The [SandboxSet template](../../examples/openshell/sandbox.yaml.tmpl)
runs the [OpenShell proxy](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/crates/openshell-supervisor/src/lib.rs#L677)
as a restartable init container with `--role=network-proxy`. It checks
the destination, HTTP method and path. A denial returns `403 policy_denied`
locally. No request goes to OpenShell Prover.

```mermaid
flowchart TB
    subgraph pod["Running sandbox Pod"]
        Agent["Reporter · curl"] -->|HTTP via 127.0.0.1:3128| Proxy["OpenShell proxy"]
        Proxy -->|Denied| Stop["403 policy_denied"]
    end
    Files["Immutable ConfigMap<br/>Weekly policy + Rego"] -.->|Read-only mount| Proxy
    Proxy -->|Allowed| Service["Reports service · port 8080<br/>Origin access log"]
    classDef check fill:#e4f3ff,stroke:#276090,color:#102d48
    classDef deny fill:#ffe8e7,stroke:#a23635,color:#661717
    class Proxy check
    class Stop deny
    style pod fill:#f4f8fc,stroke:#6784a3,color:#102d48
```

The proxy reads two files. [weekly.yaml](../../examples/openshell/weekly.yaml)
specifies the reports host, port and `GET /reports/weekly`. OpenShell's
[sandbox-policy.rego](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/crates/openshell-supervisor-network/data/sandbox-policy.rego#L560-L570)
defines how to match each REST request against that data. The [policy engine](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/crates/openshell-supervisor-network/src/opa.rs#L260-L289)
evaluates `data.openshell.sandbox.allow_request`. A monthly read fails
the path check. A weekly write fails the method check. OpenShell also
[matches HEAD to GET](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/crates/openshell-supervisor-network/data/sandbox-policy.rego#L806-L817).

The [verifier](../../examples/openshell/verify.sh) runs curl through
`kubectl exec` in the same reporter container for all four requests.
It checks the response body and the reports service's access log after
each request. The final read confirms the task can still make progress.

```mermaid
sequenceDiagram
    participant A as Reporter (curl)
    participant P as OpenShell proxy
    participant R as Reports service
    A->>P: GET /reports/weekly
    P->>R: GET /reports/weekly
    R-->>P: 200 weekly
    P-->>A: 200 weekly
    A->>P: GET /reports/monthly
    P-->>A: 403 policy_denied
    A->>P: POST /reports/weekly
    P-->>A: 403 policy_denied
    Note over P,R: Both denials stay local
    A->>P: GET /reports/weekly again
    P->>R: GET /reports/weekly
    R-->>P: 200 weekly
    P-->>A: 200 weekly
```

### How the policy reaches the sandbox

The [renderer](../../examples/openshell/render.sh) copies the Rego rules
from the operator's OpenShell checkout and verifies their SHA-256 digest.
It packages `weekly.yaml` and the rules in an immutable ConfigMap. Its
content-derived name also identifies the SandboxSet. Only the proxy mounts
the files. The team boundary stays outside the sandbox.

**SandboxClaim (tested).** The example sets `spec.templateName` to the
SandboxSet name. The set has zero warm replicas. The claim requests one
sandbox with `createOnNoStock: true`. The [claim controller](../../pkg/controller/sandboxclaim/core/common_control.go)
uses the existing allocation path. The verifier waits for one claimed
replica, matches the Sandbox's `status.podInfo.podUID` to the Pod UID,
checks the mount and compares the stored files with the staged bytes.

**E2B (not tested here).** For an ordinary template, the [E2B create handler](../../pkg/servers/e2b/create.go)
calls `SandboxManager.ClaimSandbox`. The [Sandbox CR backend](../../pkg/sandbox-manager/infra/sandboxcr/infra.go)
and the claim controller both use `TryClaimSandbox`. The handler does
not create a SandboxClaim object. Creation from a checkpoint follows the
clone path. Neither entry point calls OpenShell Prover or selects an
OpenShell policy for the caller.

The reporter image runs `sleep` and has no E2B command server. To validate
E2B separately, add the proxy and policy mount to an E2B-capable template.
Use `Sandbox.create()` and `commands.run()` to send the four requests
through the proxy in one sandbox. Check the same responses and origin
counts. A successful create alone says nothing about HTTP enforcement.

### Process restrictions

The Pod specifies a non-root UID and GID of 65534, disables service
account token automounting and requests
[RuntimeDefault seccomp](https://kubernetes.io/docs/tutorials/security/seccomp/).
Both containers drop all Linux capabilities and disallow privilege
escalation. The reporter also has a read-only root filesystem.

Before the first request, the verifier checks PID 1 and an exec process
in the running reporter. It requires the expected IDs, all five capability
sets empty, `NoNewPrivs: 1`, `Seccomp: 2` and a read-only root mount.
A mismatch stops the test. Kubernetes and the container runtime apply
the restrictions. The verifier only observes them in the trusted image.
It does not gate arbitrary workloads at launch.

### Trust boundaries and failure modes

- **Policy selection.** Keep boundary selection and publishing credentials
  outside the agent's control. Restrict writes to the policy and template.
  Immutability prevents edits to ConfigMap data. A writer with delete and
  create permissions could still replace the object.
- **Client identity.** The standalone proxy has no trusted executable
  identity. Both policies use `/**` for all clients of this proxy. Use a
  separate sandbox for tasks that need different grants.
- **Traffic coverage.** A client can ignore the proxy. Keep platform egress
  controls for untrusted workloads. This example cannot prevent a client
  from sending sensitive data through an otherwise allowed request.
- **Evidence.** A passing proof compares policy files. A matching mount
  verifies configuration. Only the request and origin checks exercise the
  running proxy. An arbitrary 403 or a connection failure is insufficient.

## Alternatives

[SecurityProfile](./20260521-traffic-policy-and-security-profile.md) already
supports HTTP method and path rules. Operators who maintain their rules
there can use native enforcement. Teams that already use OpenShell can
reuse the same rules and policy format without translating each grant.

For traffic already routed through AgentIO, a `SecurityProfile` can use
[HTTPCallout](./20261020-securityprofile-http-callout.md) to consult an
external service. In the [AgentIO example](https://github.com/openkruise/agentio/pull/368),
the profile selects workloads and destinations. The adapter selects a
policy by workload namespace and sandbox UID. It uses the same OpenShell
Rego rules to evaluate a different HTTPS endpoint. A `continue` decision
resumes AgentIO evaluation. A later native rule can still block the request.
The profile sets `failStrategy: Block` for provider failures.

The two examples run independently. One checks explicit HTTP proxy
traffic in a Pod. The other checks selected HTTPS requests in a local
gateway test with synthetic identities. Neither can identify the calling
executable. A deployed gateway needs a trusted sandbox-to-policy binding.

## Validation

### HTTP results

The local comparison used the example's pinned container images on an
isolated Podman network. Two proxy instances used the same Rego rules
and reports service. Only the policy file changed. A curl client sent
the same four requests to each proxy. The origin served both report
paths. Each cell shows the HTTP status and the number of new origin
log entries for that request.

| Request in order | Team policy | Weekly policy |
| --- | --- | --- |
| `GET /reports/weekly` | 200 · 1 hit | 200 · 1 hit |
| `GET /reports/monthly` | 200 · 1 hit | 403 · 0 hits |
| `POST /reports/weekly` | 403 · 0 hits | 403 · 0 hits |
| `GET /reports/weekly` again | 200 · 1 hit | 200 · 1 hit |

Narrowing the grant removed the monthly read and preserved both weekly
reads. Both policies already denied writes. Of eight requests, five
reached the origin. All three denials returned `policy_denied` and
produced zero origin entries.

### Kubernetes checks and live allocation

A local Kubernetes 1.36.2 API server accepted the Service, origin Pod,
ConfigMap, SandboxSet and SandboxClaim with strict field validation. The
stored policy and rules matched the input files. The API server rejected
an attempted update to the immutable data. The OKA SandboxSet defaulting
and validation handlers also accepted the template.

A separate run on a managed Kubernetes 1.37.2 cluster used the example
in a fresh namespace on Linux 5.10 x86-64. One claim yielded one sandbox.
Its Pod UID, immutable files and proxy mount matched. The reporter's PID 1
and exec process passed the process checks. The root mount was read-only.
The optional `unshare(0)` probe reported permission denied. In a local
Podman comparison the same image also showed filter mode but allowed the
zero-flag call. The optional check correctly failed there.

On the claimed Pod the weekly read returned 200, the monthly read and
write both returned 403 with `policy_denied`, and the origin logged only
the weekly read. Repeating the weekly read returned 200 and added exactly
one origin entry. This run exercised the explicit HTTP proxy and the
container's process baseline. It did not exercise the phase 2 launcher.

### Additional experiments and their limits

**Process restrictions.** A separate Linux amd64 experiment used a
trusted launcher to install 21 extra syscall denials before the reporting
task. The container kept `RuntimeDefault` and no capabilities. An empty
`memfd_create` succeeded before installation and returned `EPERM` in
both the restricted process and its child. The filter count rose from
one to two. The task returned 200, 403, 403 and 200 with exactly two
weekly reads at the origin. An offline BPF interpreter checked all 21
deny entries and four permitted operations. Only the empty file probe
measured the extra filter's effect on a live syscall.

An independently launched Kubernetes exec process still had one filter.
A task launcher can protect its descendants only. Use this technique
only when the platform controls every entry point. The default template
keeps the Kubernetes baseline. Run the [launcher](../../examples/openshell/process/README.md)
separately to test filter inheritance.

**AgentIO callout.** A separate local test of the
[HTTPCallout API](https://github.com/openkruise/agentio/blob/278fadfccfbd37c7c4ac755f45fed9b435daf400/docs/reference/httpcallout-api.md)
used Envoy, AgentIO's gRPC external processor, an OpenShell REST adapter
and a TLS origin. Of 13 requests, six reached the origin. Four policy
denials, one native block (451 after `continue`) and two failure cases produced
no origin hits. A nonmatching workload retained access during provider
failure. The test injected synthetic workload attributes and used an
in-memory profile store. Deployed gateway routing, OAuth delegation and
trusted identity propagation require separate validation.

## Optional policy review with OpenShell Prover

An operator or CI job can compare a candidate policy with a trusted
boundary before publishing it. [OpenShell Prover](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/crates/openshell-prover-cli/README.md)
compares files offline. It does not validate a Kubernetes object, decide
which task a user may run or handle traffic.

| Candidate | Boundary | Observed result |
| --- | --- | --- |
| `weekly.yaml` | `reports.yaml` | Exit 0, `within_boundary` |
| `reports.yaml` | `reports.yaml` | Exit 0, `within_boundary` |
| `reports.yaml` | `weekly.yaml` | Exit 1, `exceeds_boundary` for `GET /reports/monthly` |

Both grants fit the team boundary. If the agent proposes its own policy,
compare it against a trusted weekly limit as well. The [renderer](../../examples/openshell/render.sh)
requires a successful result and coverage of `network_l4` and `network_rest`
in this mode. Failure stops rendering. The `--runtime-only` walkthrough
accepts only the pinned weekly policy and Rego rules and produces the
same proxy inputs without a proof.

## Phase 2 design — launch agents under the OpenShell runtime

**Status** — Proposed follow-up. Phase 1 remains independently deployable.
A workload that requires runtime enforcement must never fall back to an
explicit proxy. No new OKA resource or default is proposed here.

Consider two programs in the same sandbox. The reporter may fetch the
weekly report and write a draft under `/work/out`. A helper that parses
the report needs neither outbound access nor the ability to change the
reporter's files. A shared endpoint policy cannot tell the two clients
apart. The next phase would launch workloads under a trusted runtime,
identify the calling executable for network decisions and restrict file
access before execution. Give a helper its own sandbox when it requires
a different filesystem grant. Treat scripts sharing an interpreter as
the same principal unless the runtime can establish a stronger identity.

### What changes at the enforcement boundary

| Control | Phase 1 example | Phase 2 target |
| --- | --- | --- |
| Launch | OKA starts the reporter container. The operator runs curl through exec. | OKA prepares a restricted Pod. The supervisor confirms the boundary before the runtime launches any agent or later exec. |
| Network | The standalone proxy checks HTTP requests that the client sends to it. | The runtime mediates sockets and DNS. The supervisor applies executable, destination and visible application rules. A platform fence closes direct egress. |
| Process | Kubernetes sets UID, GID, capability, escalation and default seccomp controls. | The runtime also hardens the launcher and children, restricts syscall arguments and mediates selected operations with seccomp notifications. |
| Files | The reporter root and proxy policy mount are read-only. | Landlock applies an allowlist of readable and writable paths to the workload before exec. |
| Identity and secrets | The operator picks one policy. This example has no user delegation or provider credentials. | A verified grant binds one tenant and task to one sandbox generation. The supervisor supplies approved upstream credentials only after authorization. |
| Changes and audit | A new policy snapshot requires a new set. Inspect the proxy and origin logs. | Track policy generations, credential expiry and per-request decisions. Replace the sandbox for static process or filesystem changes. |

### Component ownership

```mermaid
flowchart TB
    subgraph control["Trusted control plane · proposed"]
        ID["OAuth issuer"] -->|Verified subject and scope| P["Task publisher<br/>Boundary check + binding"]
        P -->|Task policy and expiry| G["OpenShell Gateway<br/>Policy and provider assignments"]
        G -->|Allocation request| D["Proposed OKA compute driver"]
        D -->|Claim and watch| O["OKA controllers<br/>Sandbox and Pod lifecycle"]
    end
    O -->|Prepare restricted Pod| R
    D -.->|Sandbox UID + Pod UID| G
    G -->|Session and policy generation| S["Trusted OpenShell supervisor<br/>Network policy + credential injection"]
    subgraph pod["Claimed workload · direct egress fenced"]
        R["openshell-sandbox<br/>Kernel checks and launch"]
        R -->|After confirmation| A["Agent and children<br/>Seccomp + Landlock"]
        A -->|Mediated sockets| R
    end
    R <-->|Authenticated Sandbox Protocol| S
    S -->|Permitted requests| E["Platform egress controls<br/>Optional AgentIO gateway"]
    E -->|Permitted by both| API["Reports service"]
    classDef trusted fill:#e4f3ff,stroke:#276090,color:#102d48
    classDef restricted fill:#ffe8e7,stroke:#a23635,color:#661717
    class G,S,P,D trusted
    class A restricted
    style pod fill:#f1f8f5,stroke:#567c70,color:#163d30
    style control fill:#f4f8fc,stroke:#6784a3,color:#102d48
```

- **Task publisher.** The platform owner sets the maximum grant. A tenant
  administrator narrows it to the team's resources. The publisher validates
  the delegated OAuth grant with the issuer, checks audience and expiry,
  resolves team membership from a trusted directory and selects a reviewed
  task policy. It rejects missing bindings or grants outside any applicable
  limit. OpenShell Prover can check policy files offline for supported
  domains. It cannot authenticate the caller or identify the report owner.
- **OpenShell Gateway and a proposed OKA compute driver.** Use the
  [extension driver interface](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/docs/how-it-works/sandboxes/runtimes.mdx#extension-drivers)
  to translate an allocation into an OKA claim. OKA alone manages the
  Sandbox and Pod. The driver watches their UIDs and returns the trusted
  runtime endpoint. Use a dedicated template and pool for this mode.
  Disable direct workload exec, attach and unrestricted egress through
  platform access controls. Only the trusted launcher may start tasks.
- **[Supervisor](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/crates/openshell-supervisor/README.md).**
  Keep the supervisor and real provider credentials outside the workload.
  The supervisor confirms the isolation boundary, applies policy to
  mediated traffic and injects credentials only for an approved endpoint.
  HTTPS operation checks require trusted TLS inspection. Enable protocol
  rules such as MCP tool selection only where the interceptor can decode
  the operation. Reject opaque traffic when the grant requires inspection.
- **[Sandbox runtime](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/crates/openshell-sandbox/README.md).**
  Start `openshell-sandbox` in the workload boundary. It qualifies the
  kernel, prepares the restricted child, observes process identity and
  hands network operations to the supervisor over the authenticated
  Sandbox Protocol. An outer network policy must independently restrict
  the Pod to its designated control and mediation paths.
- **AgentIO, when deployed.** Keep the platform's egress restrictions.
  With a trusted upstream identity binding, an existing `HTTPCallout` can
  consult an external decision service. Select a single owner for TLS
  inspection and for each credential. Never infer the original tenant
  from a shared supervisor's source IP. A denial at either layer wins.

### Allocation, execution and revocation

```mermaid
sequenceDiagram
    participant P as Task publisher
    participant G as Gateway + proposed driver
    participant O as OKA
    participant S as Supervisor
    participant R as Sandbox runtime
    P->>P: Validate delegated grant and select task policy
    P->>G: Create task with expiry and approved policy
    G->>O: Claim restricted sandbox
    O-->>G: Sandbox UID and Pod UID
    G->>G: Bind tenant, task, UIDs and generation
    G->>S: Assign policy and trusted runtime endpoint
    S->>R: Attach and request boundary evidence
    R-->>S: Process, Landlock and socket probe results
    break Missing evidence or stale binding
        S-->>G: Reject launch
        G->>O: Release allocation
    end
    S->>R: Confirm boundary and start agent
    R->>S: Request connection with process identity
    S->>S: Check destination and visible operation
    S-->>R: Return response or deny
    P->>G: Revoke task or expire lease
    G->>S: Stop new requests and withdraw credentials
    G->>O: Terminate sandbox and invalidate binding
```

1. Validate the user or service grant. Bind issuer, subject, tenant,
   approved task ID, expiry and policy digest to the assigned Sandbox
   UID, Pod UID and runtime generation. Resolve this mapping in trusted
   control-plane state. Ignore caller-supplied team headers and request
   IDs for authorization. Keep bearer tokens out of labels and logs.
2. Require the supervisor to confirm the runtime's
   [native Linux evidence](https://github.com/ai-openshell/openshell/blob/cc422a58be8d32c3909c9ac1679cb73506bd102e/crates/openshell-sandbox-backend/src/boundary_protocol.rs#L100-L161).
   The pinned backend requires Landlock ABI 3 or later and a real allow
   and deny check. It also tests seccomp listener creation, notification
   round trips, ID validation, file descriptor injection with `ADDFD_SEND`,
   process observation, DNS, TCP and loopback confinement. Test the exact
   outer runtime profile. `Seccomp: 2` alone cannot establish those results.
   Leave an unqualified allocation unavailable to the agent and release it.
3. After confirmation, start the agent. Log the binding ID, policy
   generation, verified executable, decision and reason without secrets
   or query strings. Require an acknowledged policy revision before
   exposing new permissions. A replacement Pod requires a new binding.
4. On expiry or revocation, deny new operations, withdraw credentials,
   terminate existing streams and stop the sandbox. Reconcile interrupted
   cleanup by UID. Invalidate the old assignment even if a new Pod uses
   the same name. Enforce a local lease deadline during disconnection.

### Acceptance criteria for the follow-up

- On an unqualified kernel, a missing Landlock or notification result
  prevents launch. Test with the actual container runtime and its outer
  seccomp profile. A Pod reaching Ready cannot substitute for confirmation.
- The approved reporter can read weekly data and write in its output
  directory. An unapproved executable, a direct connection, an off-policy
  path, a forbidden syscall and a write outside that directory all fail.
  Repeat from a child process and through the supported exec path.
- Run the same request as two tenants and under two tasks. Check that
  forged headers, expired delegation, a replaced Pod and a stale policy
  generation cannot reuse the first grant. Neither denied requests nor
  their credentials reach the origin.
- Revoke a task with a live connection, then interrupt the supervisor.
  Verify that the old session cannot continue, logs identify the deciding
  generation, and unrelated tasks retain their grants. Roll back by
  stopping new runtime allocations and draining the dedicated pool.

## Upgrade and cleanup

The example requires no migration. Create a new snapshot and set for
each revision. Existing Pods keep their current policy. To clean up,
delete only the disposable namespace created for the test. Deleting a
claim alone leaves its allocated sandbox running.

## Implementation history

- 2026-12-22 — Added a runtime-only walkthrough and checked the origin
  after every request, including the weekly retry.
- 2026-12-21 — Compared team and weekly policies locally, verified a
  claimed sandbox's process controls and HTTP results on Kubernetes,
  and documented the proposed runtime integration.
