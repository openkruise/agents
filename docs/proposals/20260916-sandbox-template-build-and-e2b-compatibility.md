---
title: Sandbox Template Build and E2B Compatibility
authors:
  - "@ywExcellent"
reviewers:
  - "@zmberg"
  - "@furykerry"
creation-date: 2026-09-16
last-updated: 2026-12-21
status: provisional
see-also:
  - "/docs/proposals/20260123-sandbox-template.md"
---

# Sandbox Template Build and E2B Compatibility

This document is long because it is complete, not because it is
complicated. Read [What a User Does](#what-a-user-does) first. It tells
the whole story in plain words. Keep [Words Used in This
Document](#words-used-in-this-document) beside you: every hard word is
defined there once. After the story, every section starts with two plain
sentences that say what it is about, and only then gives the exact rules.
Every rule is one short sentence.

## Table of Contents

- [What a User Does](#what-a-user-does)
- [Words Used in This Document](#words-used-in-this-document)
- [Summary](#summary)
- [Motivation and Scope](#motivation-and-scope)
- [Architecture](#architecture)
- [Resource Model](#resource-model)
- [E2B Protocol](#e2b-protocol)
- [Build Execution](#build-execution)
- [Capture and Consumption](#capture-and-consumption)
- [Cleanup](#cleanup)
- [Security and Deployment](#security-and-deployment)
- [Upgrade Strategy](#upgrade-strategy)
- [Test Plan](#test-plan)

## What a User Does

Alice writes agent code. She wants every one of her sandboxes to start
with numpy already installed and her files already in place. She does not
want to build, push, or publish a container image. Here is everything she
does:

1. **Reserve.** Alice asks for a new build of a template named
   `python-agent`. The system creates a fresh record for the build and a
   fresh work sandbox for it. Alice gets two IDs back: the templateID
   `python-agent` (the name she chose) and a random buildID such as
   `30580833-2078-4042-80f2-438d452c183d`. If she wants, she can also give this
   attempt a tag, for example `v1.1`.
2. **Upload.** Alice packs her project files into one `tar.gz` and uploads
   it. The files land in a scratch folder inside the work sandbox. The
   upload goes through the gateway directly to the sandbox. It never
   passes through sandbox-manager.
3. **Submit.** Alice submits the recipe: one base image plus a short list
   of steps (`WORKDIR`, `ENV`, `COPY`, `RUN`).
4. **Build.** A controller swaps the placeholder image for Alice's image
   in that same sandbox, runs each step exactly once, then saves a
   checkpoint of the resulting filesystem. Alice polls a status endpoint
   until it says `ready`. For an image-only build, Alice can also request
   a background image pull on the nodes selected by the template, or on all
   nodes by default. The controller publishes `ready` before it requests the pull.
5. **Use.** Alice creates sandboxes from the template. Each sandbox is
   restored from the checkpoint, so it starts with everything the steps
   produced. For a recipe without steps, she can use a warm Sandbox
   from a matching Build or start one from the image. No step runs
   again. She can ask by name (the newest successful attempt), by tag
   (`python-agent:v1.1`), or by exact Build (`python-agent:<buildID>`).

One way to picture it: the template name is the name of a dish, and each
build is one attempt to cook that dish. Many attempts can run at the same
time. A new attempt blocks uploads and submission for strictly older
drafts of the same name. Submitted attempts remain independent.
When someone orders the dish, the kitchen serves the newest attempt that
finished successfully.

## Words Used in This Document

Every term below is used many times. Each has exactly one meaning here.

| Word | Meaning |
| --- | --- |
| Template name, **T** | The name the user chose, for example `python-agent`. This is the public templateID. |
| **buildID**, **B** | The SDK uses a UUID for a Build. Kubernetes uses the corresponding Version name B, such as `st-30580833-2078-4042-80f2-438d452c183d`. |
| **Version** | One `SandboxTemplate` custom resource. It stores one build: the definition and the result. Its `metadata.name` is B. |
| **Build Sandbox** | The private work sandbox of one Version. Uploads land here and steps run here. Users never see it in their sandbox lists. |
| **Draft** | A reserved Version that has not been submitted yet. Nonterminal Drafts expire after the build timeout, 30 minutes by default; failed Drafts are retained as failure records. |
| **Superseded** | A strictly older active Draft that a newer same-name reservation blocks from upload or submission. The template controller reclaims it. |
| **Steps** | The build instructions: `RUN`, `COPY`, `ENV`, `USER`, `WORKDIR`. |
| **Checkpoint** | A saved copy of the Build Sandbox's filesystem, taken after the steps finish. |
| **Ready** | The build succeeded and can be used to create sandboxes. |
| **Placeholder image** | A small, controlled, never-exiting image that starts the Build Sandbox before the real image is known. |
| **`/blobs`** | The scratch folder (an emptyDir) inside the Build Sandbox where uploads are stored. |
| **Group** | All Versions in one namespace that carry the same template-name label. There is no group object; the label is the group. |
| **Tag** | A movable pointer to one Build, addressed as `name:tag`. It resolves to the most recent assignment to a Ready Build. `default` is the reserved tag meaning "no tag". |
| **ImagePullJob** | An optional OpenKruise job that pre-pulls a business image on selected nodes. |

## Summary

1. The public templateID is the template name T. T is not a Kubernetes
   resource name, and no binding object exists. Versions of T are found
   by the immutable label `LabelTemplateName`
   (`e2b.agents.kruise.io/template-name`) within one namespace.
2. Manager generates one UUIDv4 per Build. The SDK uses this UUID as
   `buildID`. The Kubernetes backend names the Version `st-<buildID>`.
   The E2B templateID is T. Kubernetes UIDs stay internal.
3. One reservation creates one fresh Version B carrying label T. The build
   controller materializes its Version-owned placeholder Build Sandbox.
   Concurrent reservations for the same namespace and T create independent
   Versions. A reservation supersedes strictly older active Drafts.
4. A reservation may declare [tags](#tags). `name:tag` addresses them
   later. File uploads land in the active Build's `/blobs` emptyDir
   through the gateway. Submission completes the reserved Version in
   place.
5. The build controller swaps only the business-container image, keeping
   the Pod and the emptyDir, runs each step exactly once, then captures a
   Checkpoint. An interruption with an unknown result fails the build.
   Steps are never replayed.
6. Ready builds are consumed through existing delivery flows: Checkpoint
   restoration for captured builds, warm pool reuse or cold start for static
   definitions. Provisioning is never repeated when instances are
   created.

## Motivation and Scope

SandboxTemplate already serves two existing jobs: SandboxSet revision
materialization and Checkpoint restoration. Templates doing those jobs
keep their existing owners; they are not build Versions. The build
controller recognizes a managed Version by its template-name label alone.
It does not own, read, or create any name-level resource.

### Goals

1. Support the community E2B Template flow end to end: reserve, upload,
   submit, status, existence, list, details, delete, and instance
   creation.
2. Persist, per namespace: the template label, the frozen submitted
   definition, the original resource identities, and verified artifact
   references.
3. Accept one single-container image plus folded `RUN`, `USER`, `WORKDIR`,
   `ENV`, and `COPY` instructions. No OCI image is built or published.
4. Keep upload payloads off the sandbox-manager data path. No separate
   blob-storage service is required.
5. Run the accepted provisioning before Ready, and restore its effects
   later without executing anything again.

### Not in This Proposal (Deferred)

1. `from_template`, private image-registry credentials, `minFreeDiskMb`,
   start and ready commands, and team-qualified names.
2. Durable build logs and log history. The status endpoint reports only
   the current Build condition.
3. Custom Template APIs, automatic pool provisioning, pool selection
   policies and explicit rebuild APIs.
4. Deployment-specific accelerators and checkpoint pre-warming. This
   proposal covers image pre-pulling through OpenKruise.
5. Other build backends. This build entry speaks the `k8s` vocabulary
   only. Existing backend identifiers are unchanged.
6. Upload sealing, upload-completion callbacks, and submit/upload mutual
   exclusion. Misusing uploads inside your own Build adds no new
   coordination subsystem.
7. E2B Build memory and process-state capture. Independent Checkpoints
   keep their existing explicit capture scopes.

## Architecture

How to read the picture: the user's SDK talks only to HTTP endpoints on
the left. Everything below Manager is Kubernetes. The controller at the
bottom does the cooking and writes the result back onto the Version.

```text
Community E2B SDK
  reserve -> file probes and uploads -> submit -> status -> Sandbox.create
       |            |                    |         |          |
       v            v                    v         v          v
 E2B API       sandbox-gateway        E2B API    E2B API     E2B API
       |       authed PUT -> POST         |         |          |
       v          multipart              v         v          v
 Manager: reservation / submission / catalog / delivery orchestration
       |
       v
 Infra: Version storage / delivery
       |
       v
 Namespace + template-name label T groups independent Versions
       |
       v
 Version B -> Build Sandbox B -> Pod + /blobs emptyDir
       |
       v
 Independent SandboxTemplate controller
   Build Sandbox materialization -> one reconcile per Version -> image convergence -> serial provisioning
       |
       v
 Version-owned Checkpoint (accepted workload remains in Version)
       |
       v
 Version status: Ready + verified artifact
```

The same flow over time, with the actual protocol responses. The reservation
returns as soon as the Draft Version is stored; the Build Sandbox is
materialized by the build controller, and the upload probe is the first
place that waits for it. A failed materialization retries with backoff and
surfaces as a Warning event on the Version, so `kubectl describe` shows the
cause while the client's own symptom is an upload-probe timeout. Binding
the submitted image surfaces as a Normal event, so the in-place transition
window is visible on the Version too. Terminal results mirror onto events
the same way: Failed as a Warning, Ready as a Normal, and an unsubmitted
Draft that reaches the Version lifetime emits a Normal `DraftExpired` event
with the deletion.

```mermaid
sequenceDiagram
    autonumber
    participant SDK as E2B SDK
    participant M as sandbox-manager
    participant K as kube-apiserver
    participant C as build controller

    SDK->>M: POST /v3/templates (name T, cpuCount, memoryMB)
    M->>K: create Draft Version B (label T, resource envelope)
    M-->>SDK: templateID T, public UUID for B, default and requested tags
    Note over C: Draft B events enqueue
    C->>K: materialize Build Sandbox B (same name, ownerRef to B, placeholder image, /blobs emptyDir)
    SDK->>M: GET /templates/{T}/files/{filesHash}
    M->>K: wait for Sandbox B readiness, bind the Pod UID from its status and initialize the runtime
    M->>M: publish the verified upload route with the runtime token
    M-->>SDK: present false, upload URL, X-Access-Token header
    SDK->>SDK: PUT the archive to the upload URL with X-Access-Token
    Note over M: the gateway verifies the current Build route token and streams POST multipart to the runtime, landing at /blobs/{filesHash}.tar.gz
    SDK->>M: POST /v2/templates/{T}/builds/{buildID} (fromImage, steps)
    M->>K: complete Draft B in place (image, folded steps)
    M-->>SDK: accepted
    C->>C: reconcile B, in-place image swap, each step exactly once, capture Checkpoint
    C->>K: Version B status Ready with verified artifact
    SDK->>M: GET build status
    M-->>SDK: waiting / building / ready
```

| Component | Responsibility |
| --- | --- |
| E2B API | Authentication, namespace derivation, HTTP models and errors, request validation, DSL folding, upload URL formatting and API Key verification. |
| Manager | Backend-neutral reservation, submission, catalog, and delivery orchestration; existing quota and delivery policy. |
| Infra | Kubernetes-backed Sandbox and Template capabilities: informer reads, conditional writes, runtime initialization, and existing claim/clone operations. |
| sandbox-gateway | Validates Build upload tokens locally and streams admitted PUT archives to the unmodified runtime's POST multipart endpoint. |
| SandboxTemplate controller | The independent build lifecycle: execution, capture, status, and cleanup. It must not import Manager or API packages. |
| Sandbox controller | Pod creation, runtime injection, in-place updates, and normal Sandbox lifecycle. |
| Checkpoint provider | Captures and restores the declared business-container contents through the Checkpoint resource contract. |

Template Builds are optional on each backend. Manager uses the selected
backend for ordinary templates and checkpoints even when it does not
implement `infra.TemplateBuildProvider`. In that case, Build-specific
requests (reserve, submit, upload preparation and status) return 400 with
an explicit unsupported message. If the backend implements the capability,
lookup errors propagate to the caller.

The shared `templatebuild` package defines progress states and steps.
`sandboxcr` translates between these values and Kubernetes resources and
returns the verified upload route. Manager publishes that route and E2B
formats the upload URL and headers.

The build controller orchestrates Checkpoint resources without implementing
the capture backend. A captured build therefore requires a
separately installed Checkpoint provider. If the provider is missing, the
build cannot publish Ready, and it still burns no more than its total
build budget.

## Resource Model

This section defines what objects exist, what names they carry, and who
owns what.

### Identity and Ownership

| Identity or resource | What it is |
| --- | --- |
| Template name T | The public templateID, grouped by caller namespace and the immutable Version label. Not a `metadata.name`. |
| Version name B | The Kubernetes resource name, `st-` followed by the Build UUID. |
| Version UID | Internal only. A fence against deletion and same-name replacement. |
| Build Sandbox name B | One private execution sandbox, controlled by the Version UID. |
| Build Sandbox routing ID | Manager uses the Build UUID by default to keep the upload hostname within DNS limits. When short IDs are enabled, it allocates a short ID instead. The worker inherits the Version's `agents.kruise.io/sandbox-id` label. Each user delivery gets its own ID. |
| Build Sandbox UID | Saved on the Version after creation. Never replaced on a cache miss. |
| Pod UID | Saved when upload or runtime readiness is observed. If it changes, the build is interrupted. |
| Execution container ID | Saved before provisioning and checked again at capture. A restarted container cannot produce a valid build artifact. |
| Checkpoint name | The Kubernetes resource that anchors the capture for validation and cleanup. |
| Delivered Sandbox name | Instances default to `sbx-{first 20 hex digits of the Build UUID}-{5-character apiserver suffix}`. Explicit clone names or prefixes win. |
| Checkpoint backend ID | The restore lookup key, resolved from a successful Checkpoint status. |

- **Name collisions.** Use distinct names for template groups, SandboxSets,
  and Checkpoints. Build admission rejects a name occupied by a SandboxSet
  or Checkpoint in the same namespace. SandboxSet admission checks the
  template-name label on existing Versions.
- **Reserved names.** The names `tags` and `aliases` are reserved: the
  former answers the tag routes, and the latter keeps
  `/templates/{T}/tags` addressable beside `/templates/aliases/{alias}`.
  The first colon separates a template name from its tag or Build ID. T and B are not
  Kubernetes UIDs.
- **Every Version is independent.** It owns its Build Sandbox and its
  Checkpoint through its UID. Group membership comes only from the
  immutable template-name label. There is no group resource, no
  allocation record, and no historical name ledger.
- **Neighbors stay untouched.** Subordinate SandboxSet and ordinary
  Snapshot templates keep their existing owners and are never reclaimed
  as Draft builds. The template-name label is not copied onto Checkpoints
  or ordinary recovery templates. A template build creates no separate
  Checkpoint-owned recovery template.
- **T exists through its Versions.** An empty Version set leaves no
  independent name binding. An old B never resolves to a later Version in
  the same group.
- **Build identity.** Reservation, submission, status, template details,
  history, tag assignment and pinned delivery use the same UUIDv4.
  Only the Kubernetes backend adds or removes the `st-` prefix when
  mapping a Build ID to a Version name. Ordinary SandboxSets expose a
  stable UUID derived from the namespace and pool name for their single
  projected build.

### Version Types

The Version is a normal Kubernetes resource. These are its fields:

```go
const LabelTemplateName = "e2b.agents.kruise.io/template-name"

type SandboxTemplateSpec struct {
    Backend              string
    BuildOptions         *SandboxTemplateBuildOptions
    Template             *corev1.PodTemplateSpec
    VolumeClaimTemplates []corev1.PersistentVolumeClaim
    PersistentContents   []string
    Checkpoint           *CheckpointStrategy
    ArtifactsAcceleration *ArtifactsAccelerationStrategy
    Runtimes             []RuntimeConfig
    PauseStrategy        *PauseStrategy
    Probes               []Probe
    AutoPausePolicy      *AutoPausePolicy
    StartupMode          StartupMode
    Lifecycle            *SandboxLifecycle
}

type SandboxTemplateBuildOptions struct {
    Steps                []TemplateBuildStep
    StartCommand         *TemplateBuildCommand
    ReadyCommand         *TemplateBuildCommand
}

type CheckpointStrategy struct {
    Enable bool
}

type ArtifactsAccelerationStrategy struct {
    Enable bool
}

type TemplateBuildStep struct {
    Command *TemplateBuildCommand
    Copy    *TemplateBuildCopy
}

type TemplateBuildCommand struct {
    Command string
    User    string
    Cwd     string
    Env     map[string]string
}

type TemplateBuildCopy struct {
    Src         string
    Dest        string
    User        string
    Mode        *int32
    FilesHash   string
    ForceUpload bool
}

type SandboxTemplateStatus struct {
    ObservedGeneration int64
    Phase              SandboxTemplateBuildPhase
    Artifacts          []SandboxTemplateArtifact
    Conditions         []metav1.Condition
}

type SandboxTemplateArtifact struct {
    Type  string
    Name  string
    Value string
}
```

1. Existing workload, runtime, pause, probe, startup, and lifecycle fields
   keep serving their existing materialization flows. The E2B DSL produces
   one business-container definition. Admission adds no container-count
   restriction.
2. Each step sets exactly one of `command` or `copy`. A command `cwd` is
   empty or absolute. A COPY `src` is context-relative; a COPY `dest` is
   absolute.
3. `Mode` tells "unset" apart from "explicit zero". The wire format uses
   octal strings; the CR stores the integer value: `"0755"` becomes 493
   and `"0000"` becomes 0.
4. Deferred fields remain in the model but authorize nothing. Build
   admission rejects `fromTemplate`, start, and ready requests.
5. `Checkpoint` and `ArtifactsAcceleration` use strategy structs with an
   `enable` field. Future options (for example capture scope or provider
   hints) extend the structs without another type change.
6. `Backend` defaults to `k8s` and is immutable. `LabelTemplateName` must
   be nonempty at reservation and is immutable from creation. After
   submission, the definition and any published artifact reference are
   immutable.

### Reservation Metadata

A Draft is just a Version with reserved resources and no image yet. All
of this state lives on the Version itself; nothing is kept elsewhere.

| Metadata | What it holds |
| --- | --- |
| Version name and Spec | The Version name, reserved CPU/memory envelope and runtime declarations. |
| Version `LabelTemplateName` label | The immutable T, used with the namespace for grouping and for recognizing managed Versions. |
| Version `e2b.agents.kruise.io/template-tags` annotation | The tags this Build holds, as a JSON object mapping each tag to its assignment time. Written at reservation; lives outside the frozen Spec. |
| Build Sandbox Spec | Derived by the build controller from the Version envelope and the configured placeholder image reference, without tag resolution. |
| Version `e2b.agents.kruise.io/template-execution-identity` annotation | Only this Build's Sandbox UID, Pod UID, and container ID. The Version UID comes from its metadata. |

- **Draft vs. submitted.** A Version with no container image is a Draft. A
  Version with an image has been submitted, and its Pod template must pass
  normal Kubernetes validation. Neither detection nor admission imposes a
  single-container limit. A Draft stores its reserved resources and
  runtimes directly.
- **What submission does.** Admission validates the immutable
  template-name label, preserves each named container's resources and the
  runtime envelope, and freezes the Spec. The image is written together
  with the accepted definition in one patch. No separate submission
  annotation exists.
- **Who writes status.** Only the controller, as the asynchronous
  execution result.
- **Who owns the annotations.** The owning use cases and the controller.
  They are not public protocol parameters. Submission and execution
  identity updates use optimistic locking. Explicit deletion targets the
  selected UID. Draft expiry and supersession also check the resource
  version. Execution identities live on each Version.

### Draft and Build States

| State | Plain meaning |
| --- | --- |
| Unsubmitted Draft | Positive and equal CPU/memory requests and limits, reserved runtimes, no business image, immutable label set. While nonterminal, expires after `--template-build-timeout` counted from `metadata.creationTimestamp`, 30 minutes by default. Expiry cleans only this Version and its owned resources, and keeps sibling Versions. Failed Drafts follow terminal cleanup and retention instead. |
| Pending | The Build Sandbox is not materialized yet and no execution has started. Draft and submitted are told apart by the business image, never by this phase. |
| Initializing | The build controller observed the same-named Build Sandbox, whatever side created it. The Draft is waiting for upload and submission. |
| Building | Accepted work is executing, or capture is pending. |
| Ready | Every declared operation completed, and the required artifact and the accepted Version definition were verified. |
| Failed | Terminal. A confirmed nonzero exit, a timeout, identity loss, or an unknown in-flight execution result. Commands are never replayed. The Version remains an immutable failure record after owned-resource cleanup, including when it has no submitted image. |
| Cleanup marked | Not a new phase. The Kubernetes deletion timestamp marks the Version: owned resources are released by ownerReference garbage collection while any in-flight execution stops at its next step boundary. Blocking of uploads, submissions, queries, and consumption for that Version is protocol-layer behavior; the label never gates the group. |

1. A failed reservation returns an error; no successful Build response is
   returned. Every reservation creates a fresh B. Requests are not
   deduplicated by namespace and T. A missing Version is not recovered.
2. **Supersession.** Upload and first submission compare creation
   timestamps across all observed Versions of the same namespace and
   template name. A strictly newer Version blocks an older Draft even
   after the newer Version is submitted, fails, or starts deleting.
   Ties permit submission by Build ID. Submitted Builds retain their
   idempotent retries and Ready Builds remain deliverable.
   On creation, the controller uses the namespace and template-name index
   to queue older Drafts, even if the new Version is already submitted.
   Each Draft in the empty, Pending or Initializing phase checks for a newer
   reservation before creating its worker. A superseded Draft requests its
   own deletion and retries independently of the newer Build.
3. Submission preserves the caller's image tag or digest without registry
   access and finalizes the same Version once. A retry whose normalized
   definition equals the accepted Spec succeeds. A different input returns
   409. Callers who need immutable image content supply a digest
   themselves.
4. A build with nonempty steps must capture, with `persistentContents:
   [filesystem]`. Files produced by the steps are restored later without
   rerunning them. In-memory state and background processes started by
   RUN are not restored. A caller cannot publish provisioning effects as
   a static image-only definition. The submitting Manager writes the
   `checkpoint` strategy and `persistentContents: [filesystem]` itself;
   admission validates the invariant and performs no defaulting.
5. A build with no steps may become Ready as a static definition without a
   checkpoint. It supports both prewarmed instances and cold starts.

## E2B Protocol

This section lists every HTTP route and the exact contract of each.

### Route Inventory

Native and customized E2B entries use the same handlers and models. The
customized entry keeps its existing `/kruise/api` prefix and
Sandbox-address adaptation. Build IDs in E2B responses are UUIDs.

A bare reference always identifies a logical template by name, including
UUID-shaped names. Use `name:buildID` to select a specific Ready Build.
UUIDs are reserved for Build references in the tag position.

Sandbox creation, V1 details, alias checks and tag assignment reject an
explicit Build that is missing, belongs to another template or is not Ready.
They never substitute another Build. Submission and status keep their
explicit `buildID` path parameter.
[Tags](#tags) describes resolution of `name:tag`.

| Operation | HTTP route | Successful response |
| --- | --- | --- |
| Reserve | POST `/v3/templates` | 202 with T, the public Build UUID and metadata. |
| Probe COPY input | GET `/templates/{T}/files/{hash}` | 201 with `present: false`, the upload `url`, and the Build Sandbox runtime token in `headers.X-Access-Token`. |
| Submit | POST `/v2/templates/{T}/builds/{buildID}` | Empty 202. |
| Build status | GET `/templates/{T}/builds/{buildID}/status` | 200 with status, the requested templateID, Build UUID, the current progress entry when available, and a sanitized failure reason when applicable. |
| Alias/existence | GET `/templates/aliases/{alias}` | 200 for a nonempty group when checking `name` or `name:default`. Other tags and Build IDs require a matching Ready Build. A miss returns 404. |
| Assign tags | POST `/templates/tags` | 201 with only the tags assigned by this request and the target Build UUID. |
| Remove tags | DELETE `/templates/tags` | 204 after removing the named tags from every holder. |
| List tags | GET `/templates/{T}/tags` | 200 with the latest assignment of each tag, including `default`, regardless of Build status. |
| Tag groups | GET `/templates/{T}/tags/groups` | 200 with per-tag ready assignments, latest first, paginated. |
| Tag count | GET `/templates/{T}/tags/count` | 200 with the number of distinct ready tags. |
| Tag existence | GET `/templates/{T}/tags/exists` | 200 with `exists` (at least one ready assignment) and the normalized tag. |
| Tag assignments | GET `/templates/{T}/tags/{tag}/assignments` | 200 with that tag's ready assignments, latest first, keyset-paginated. |
| List | GET `/v2/templates` | SandboxSets and template groups ordered by creation time, newest first, as in V1. Rebuilding a group does not reset its creation time. The default Ready Version supplies the delivery fields when available; buildStatus follows the newest Build. Supports limit (1–100, default 100) and nextToken, with X-Next-Token when more results exist. Scope is derived from the authenticated team, not a teamID query. |
| Details (v1) | GET `/templates/{T}` | Template summary and visible Builds, newest first. Supports limit, nextToken and X-Next-Token. Pinned or tagged references return one matching Build. |
| Details (v2) | GET `/v2/templates/{T}` | Template identity and latest buildStatus, plus defaultBuild only when a Ready Version exists. Use the template name without a tag. |
| Build history | GET `/templates/{T}/builds` | Visible Builds newest first, including pending and failed Builds; supports statuses, tags, limit and nextToken. Explicit tags follow the most recent assignment to a Ready Build. The implicit default follows Build creation time. |
| Delete | DELETE `/templates/{T}` | 204 after accepting deletion of the Versions found under that name at request time. Delivered Sandboxes and referencing SandboxSets do not block deletion or get deleted. New Builds after the selection are unaffected. Non-default tag references use the full legacy Checkpoint ID and leave the Build group untouched. A missing Checkpoint also returns 204. |
| Create instance | POST `/sandboxes` | 201 after existing delivery, runtime initialization, and request-level configuration. |

### Tags

A tag is a movable pointer to one Build of a template name. It is not
part of the immutable build definition. The E2B SDK passes `name:tag`
as the templateID. The API trims surrounding whitespace and lowercases both
the name and the tag. It validates the template name as a label value.

| Question | Answer |
| --- | --- |
| Storage | The Version annotation `e2b.agents.kruise.io/template-tags`, a JSON object mapping each tag to its RFC3339 assignment time. |
| Charset | After normalization, tags contain only lowercase letters, digits, dots, underscores and hyphens. Empty tags are rejected. A UUID after `:` pins a Build. Reserving, assigning or removing a UUID as a tag returns 400. |
| Size | Kubernetes limits all annotation keys and values on each Version to 256 KiB in total. There is no separate limit on tag length or the number of tags written. |
| Search | The tag group search trims surrounding whitespace and lowercases the query before matching a substring. The normalized query can be up to 64 characters and uses the same character set as tags. |
| Indexing | Use the existing template-name index and check tag membership within that group. |
| Resolution | The Ready holder with the latest assignment time. Build ID breaks ties. When writes land on replicas with different clocks, close assignments can sort differently from their request order. |
| `default` | Every Build implicitly receives `default` at creation. It is included in reads and never stored in the tag annotation. `name:default` is identical to `name`. Deletion requests containing `default` are rejected in full. |

1. Reserve writes the requested tags into the annotation when the Version
   is created. Tags live outside the frozen Spec, so moving a tag later
   never touches the submitted definition.
2. **Why not a label:** label values cap at 63 characters with a
   restricted charset. The template-name index already narrows tag lookups to one group.
   **Why not status:** status is the controller's asynchronous result,
   while tags change through user and Manager actions. **Why not a new
   resource:** it would reintroduce the name-level binding this model
   deliberately avoids.
3. Supersession and deletion need no tag-specific rules. A superseded
   Build was never Ready, so it never wins a tag resolution. Deleting a
   Build removes its tags with it.
4. Assign (`POST /templates/tags`) accepts a name, `name:tag`, or
   `name:buildID`. Each assignment refreshes its timestamp, so a tag can
   move from A to B and back to A. Remove
   (`DELETE /templates/tags`) deletes the named tags from every holder in
   the group. Both are Manager-side annotation patches; neither touches
   the frozen Spec.
5. Assignment listings are derived, not stored. Each entry carries a
   deterministic `assignmentId` (a UUID derived from the Build ID and
   the tag), the Build ID, the assignment time, the Build's creation time,
   and its finish time when known. Only READY holders appear, newest
   first, then by descending assignment ID. Removal leaves no tombstone.
   Use `tagsLimit` and `tagsCursor` for groups, `assignmentLimit` for the
   entries in each group, and `limit` and `cursor` for a single tag's history.
6. Count and existence are ready-scoped, matching the E2B definitions.
   Count returns the number of distinct ready tags. Existence asks
   whether the tag has at least one ready assignment and echoes the
   normalized tag. The count includes `default` whenever a Ready Build exists.
   The list route includes pending and failed Builds.
   Groups and assignments include only Ready Builds. Reads can briefly lag writes.

### Reserve

```http
POST /v3/templates
X-API-Key: <api-key>
Content-Type: application/json

{"name":"python-agent","cpuCount":1,"memoryMB":1024}
```

```json
{
  "templateID": "python-agent",
  "buildID": "30580833-2078-4042-80f2-438d452c183d",
  "public": false,
  "names": ["python-agent"],
  "tags": ["default"],
  "aliases": []
}
```

| Input | Contract |
| --- | --- |
| name | Trimmed and lowercased. Use 1–63 lowercase letters or digits with optional internal hyphens and underscores (for example `python_dev`). The names `tags` and `aliases` are reserved. |
| cpuCount | Defaults to 1. An explicit value must be a positive whole CPU count. |
| memoryMB | Defaults to 1024. An explicit value must be an integer of at least 128 MiB. |
| tags | The [tag rules](#tags) apply. The API removes duplicates and supplies `default` automatically. |
| teamID | No caller-selected namespace and no cross-team addressing. |
| minFreeDiskMb | Unsupported. |

1. Manager generates a fresh Build UUID and reserves an independent Draft in
   the caller's namespace with `LabelTemplateName: T`, the requested
   resources, runtimes, and tags. The build controller creates the Version-owned
   Build Sandbox. Concurrent requests for the same namespace and T create
   distinct Versions with no shared reservation record. Reservation
   returns without scanning or deleting older Versions.
   Reconciliation never creates or recreates a Version.
2. Reservation returns 202 with T and the Build UUID after storing the Draft. The upload
   probe waits for the controller to materialize the Build Sandbox. A lost
   response may leave a Draft behind for expiry cleanup. A new request does
   not resume that reservation.
3. The Build Sandbox runs the configured placeholder image reference
   without resolving tags. It mounts the `/blobs` emptyDir, gets the
   declared runtime injection, and disables service-account-token
   automount. It never enters claim, user-delivery, CSI, quota-projection,
   or recycle flows. It is never a user Sandbox list entry.

### COPY Upload

Python SDK 2.24.0 and 2.37.1 omit the required upload token and cannot
use COPY. Python 2.51.0 and 2.68.0 and JavaScript 2.68.0 forward it.

```json
{"present":false,"url":"<build-sandbox-files-address>","headers":{"X-Access-Token":"<build-sandbox-runtime-token>"}}
```

1. `filesHash` is exactly 64 lowercase hexadecimal characters. It is an
   opaque SDK key. It is not recomputed from the body, and it is not
   compared with an ETag, MD5, or content digest.
2. Each archive is stored at `/blobs/{filesHash}.tar.gz` in the active
   Build's emptyDir. A probe requires exactly one active Draft at the
   latest creation timestamp for T in the caller's namespace. If the
   group exists but has no such Draft or several are tied, the probe
   returns 409. No cross-Build cache hit is
   claimed. A partial upload can leave a file, so every successful probe
   returns `present: false`. After runtime
   initialization, the probe rechecks the active Draft and execution
   identity in the cache. While the informer catches up, the probe uses
   the bound UIDs and the newer of the persisted and cached worker
   observations. The route carries the token and resource version from
   the same observation. A concurrent change can still race with URL issuance.
3. The URL identifies the Build route and the blob key. The probe uses
   the same authentication as reservation and submission. When API Key
   authentication is disabled, the anonymous administrator can request
   the URL. The response returns the Build Sandbox's existing
   runtime `X-Access-Token` in the SDK-compatible `headers` field, with
   `Cache-Control: no-store`. The client must include this header on the PUT.
   The response does not echo the API Key or put credentials in the URL.
4. The standalone gateway handles only PUT on the Build runtime files
   endpoint, with exactly one valid blob key. It verifies the token against
   the current Running Sandbox route and streams a multipart POST with the
   same runtime token to unmodified envd. Neither API Key validation nor the
   Manager is in the PUT path. The token is scoped to the Sandbox, not to an
   individual file key.
5. Multipart prefix and suffix handling covers headers-only bodies,
   chunks, and trailers without buffering the complete archive.
   Non-identity HTTP Content-Encoding is rejected; caller credentials and
   framing-related headers are stripped from request trailers. Ordinary
   requests keep their existing behavior.
6. The SDK completes its PUTs before submitting. Submission or
   supersession prevents a new probe for that Build, but does not revoke
   the runtime token or add a separate PUT cutoff. An already issued token
   works while the Build route is Running and its token still matches.
7. `force` and `forceUpload` are accepted no-ops. They create no separate
   blob-publication state machine.

### Submit and DSL Folding

```http
POST /v2/templates/python-agent/builds/30580833-2078-4042-80f2-438d452c183d
X-API-Key: <api-key>
Content-Type: application/json

{
  "fromImage": "example.com/runtime@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
  "steps": [
    {"type":"WORKDIR","args":["/app"]},
    {"type":"ENV","args":["APP_MODE","build"]},
    {"type":"COPY","args":["src/","./","root","0755"],"filesHash":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
    {"type":"RUN","args":["python -m pip install numpy"]}
  ]
}
```

| Input or instruction | Behavior |
| --- | --- |
| fromImage | Required and nonempty as a valid image reference. The caller's tag or digest is preserved without registry access. Only public, unauthenticated references are supported in this period. The business image must keep running. |
| fromTemplate | Planned future work. Requests are rejected until it is implemented. |
| fromImageRegistry | Unsupported. Private registries are not addressed through the submit request; the deferred extension path is `imagePullSecrets` on the Version Pod template. |
| WORKDIR | Sets the working directory for subsequent steps. The path must be absolute. A missing directory and its missing parents are created and owned by the user in effect at that instruction. A WORKDIR other than `/` is a build step, so the build requires a snapshot. Like COPY, this requires a build container that runs as root, even if the directory already exists. |
| USER | Updates the execution user cursor. |
| ENV | Updates the environment cursor. Expansion counts against the total recipe budget. |
| RUN | Appends one command with the current user/cwd/env. |
| COPY | Appends the context-relative source, resolved absolute destination, effective user, optional octal mode, and filesHash. Destination trailing-slash semantics are preserved. |
| Unknown instructions / startCmd / readyCmd | Rejected. We never accept work that will not run. |

1. Requests and expanded recipes are bounded by the existing one-MiB
   template-input limit. Invalid names, keys, argument shapes, path
   escapes, or unsupported private headers return 400.
2. `x-e2b-kruise-runtime` names one additional runtime. The reservation
   always includes `agent-runtime`. Submission may reorder runtime names
   but must preserve each name and its count. The stored order stays unchanged.
3. `x-e2b-kruise-artifacts-acceleration` accepts `true` or `false`.
   Set it to `true` on submission to request [image pre-pulling](#optional-artifacts-acceleration)
   for a static Build. The default is `false`.
4. `force` requests no replay and bypasses no submitted-input
   immutability.

### Query and Error Behavior

| Situation | Behavior |
| --- | --- |
| Empty T group, missing or deleting B, or a T/B label mismatch | Template query returns 404. Lookup checks B in the caller's namespace and its immutable label against T. A deleted Version is not recreated, and an old B never resolves to another Version. |
| Draft / Building | Build status reports waiting or building, never Ready. |
| Ready | Status reports ready. Details use the existing required E2B fields and resource projection. |
| Failed | Status reports error with a sanitized reason and, where available, the confirmed failed-step index. |
| Superseded Draft | Status remains waiting and submission returns 409 until deletion starts. Then both return 404. Upload probes never fall back past a newer observed Version. |
| No Ready Version during creation | The same create-path not-found response as a missing template. |
| Name conflict during admission, V2 detail lookup or deletion, or a changed submission | 409. |
| Malformed Build ID | Submission returns 400. Status returns 404. Neither operation waits for the cache. |
| Other bad protocol input | 400. |
| Temporary resource-creation, cache, or runtime failure | An unavailable response, never a fabricated success. |

Which build does a plain name point to? The eligible Ready Version with
the latest `metadata.creationTimestamp` — not the latest submission, not
the latest completion. Deleting Versions are ineligible.
A newer Pending or Failed build never replaces an older Ready Version.
For `name:tag`, the most recent assignment to a Ready Build wins, even
when the target Build was created earlier.

The deprecated `logs` field stays `[]`. For a non-failed Build, `logEntries`
can contain one info entry with the current Build condition message and
its transition time. A nonzero `logsOffset`, a zero `limit`, or a `warn` or
`error` level suppresses it. Read offset zero to refresh the snapshot.
Failed Builds keep their diagnostic in `reason.message`. BuildInfo carries T, the Build UUID, name/alias, and
default tags — never CR status, artifact identifiers, or runtime
credentials. Pool and legacy Checkpoint responses keep their existing
`envdVersion` of `0.1.1`. Build groups advertise `0.2.10`. Spawn counters are not introduced.

Manager describes both pools and selected Builds as Templates with independently
sized resource units. OpenKruise reports one unit per business container, with
optional requests and limits. Each amount is rounded up to an integer number
of millicores for CPU or bytes for memory and disk. Zero means unspecified.
For each resource, E2B uses the unit's limit when set, falling back to its
request and then zero. Lists and details sum the units before rounding up
to whole cores and MiB. Values fit the signed 32-bit
response fields, with minima of 1 CPU, 128 MiB of memory and 0 MiB of disk.
Resource declarations never hide a template or cause a detail request to fail.
This conversion affects only template display.

## Build Execution

This section is about the controller: who runs the steps, what happens
when a replica dies, and what is allowed to be retried.

### Worker and Interruption Contract

1. **Who runs the work.** Version reconciliation runs on every controller
   replica; build execution runs inside the reconcile, on the
   controller's reconcile workers. The work queue serializes reconciles
   per Version key, so one build executes at a time per Version, and
   `--sandboxtemplate-workers` (default 10) bounds how many builds
   progress at once. Multi-replica deployments must keep the Manager's
   `--leader-elect` enabled, or concurrent replicas would fail each
   other's builds; the binary logs a startup warning when the flag is
   disabled.
2. **Authorization before side effects.** The reconcile must win the
   UID/resource-version compare-and-swap that first writes
   `BuildReady=False` with reason `Running` — before any remote workload
   side effect. The first-write guard also refuses a replayed start from
   a stale cache view or after a restart. Execution authorization is
   never reset for command replay.
3. **Reentrant pre-execution waits.** Before the first `Running` write,
   sandbox binding, business-image binding, and image convergence are
   reentrant: each reconcile re-derives them from the durable execution
   identity annotation and Sandbox status. The controller reads the Pod
   to bind the execution container once the Sandbox reports completion.
   Each pending reconcile releases its worker. Owned Sandbox events requeue
   the reconcile on the fast path, and a single scheduled wake at the
   Version-lifetime deadline (`--template-build-timeout` from
   `metadata.creationTimestamp`) fires the gate timeout if no event ever
   arrives — a sandbox that does not converge in time fails with reason
   `Timeout`. Transient gate errors, such as a failed self-heal create or
   a failed read, return as reconcile errors and retry with backoff under
   the same Version-lifetime bound. Identity loss, a terminal Sandbox, or a
   missing business container ends the Build. If the Sandbox reports a
   definitive startup failure for the submitted image revision, the Build
   fails immediately with `ExecutionFailed`. The message includes the
   failure reason from the Sandbox Ready condition.
   A terminated container is the old one being replaced only while a
   pending in-place update still records its image; any other terminated
   container is the workload dying. The execution budget still starts at
   the first `Running` write, so only real execution consumes it.
4. **Interruption.** A process restart or a leadership change cancels the
   reconcile context without writing a terminal result. The next
   reconcile refuses the replayed start and marks the build Failed with
   reason `Interrupted`; RUN commands are never replayed. A known
   Provisioned result proceeds to capture against its recorded identities.
5. **Scheduling.** Sandbox and Checkpoint status changes requeue the
   reconcile. During execution, only the build deadline schedules a wake.
   After Ready, an image pull in progress schedules a status check. A
   reconcile holds its worker for the build it runs, and internal phase
   transitions continue synchronously within the reconcile that wrote
   them: the finished build chains straight into capture, a terminal
   Ready chains into cleanup, and the condition dispatch re-enters both
   after a restart or requeue. Watch events are filtered at enqueue:
   only build Versions enqueue, and a Version Update enqueues only when
   the spec, deletion, or template-name label changed — the controller
   is the only status writer, so its own status writes never wake it. A
   Sandbox Update enqueues only when the fields the readiness gate
   consumes changed (spec, deletion, runtime annotations, phase, pod
   info, revisions, Ready status, definitive startup failure reason, and
   whether InplaceUpdate succeeded). A Checkpoint Update enqueues only
   when the capture result changed (spec, deletion, initialization annotations, phase,
   message, backend ID, observed generation).
6. **Cancellation.** Target Version deletion, expiry, or replacement,
   and process shutdown cancel the in-flight execution. The next step
   boundary re-reads the Version and refuses a deleting or replaced one,
   so deletion gates stop subsequent remote commands. Normal Sandbox/Pod
   deletion terminates in-flight guest execution. Deleting or expiring
   one Version never cancels sibling executions or cleans their
   resources.
7. **The budget.** The total execution-and-capture budget uses
   `--template-build-timeout`, default 30 minutes. It covers
   runtime initialization, commands, and capture; the reentrant
   pre-execution waits are bounded by the Version lifetime instead.
   Renewal,
   restart, or requeue never refreshes it. Its start is separate from the
   Draft creation-based expiry deadline.
7. **Retries.** Only idempotent identity, resource, and status operations
   retry on optimistic conflicts, using client-go's DefaultBackoff with
   jitter through context-aware waits; cancellation stops retries. Result
   publication reloads the same Version UID and generation, so metadata
   edits never discard a known outcome, and a stale failure decision can
   never overwrite known success. Process Start runs exactly once per
   step. A missing terminal event or an uncertain transport result is
   Interrupted. A confirmed nonzero exit or terminal process error is
   ExecutionFailed, even when the process error is also returned through
   the RPC error value; the condition message names the failing step and
   its exit code, and the step's captured output tail lands in the
   controller log.

`BuildReady` is the only build-progress condition. Draft and static
definitions use Phase and ObservedGeneration and never create it. Its
first Running write fixes the execution-and-capture budget through
LastTransitionTime. Later pending stages change only the Reason, never
the Status, and never restart the timer.

| Build progress | BuildReady Status | Reason |
| --- | --- | --- |
| Execution authorized | False | Running |
| RUN completed, capture pending | False | Provisioned |
| All declared work completed | True | Provisioned or Captured |
| Terminal failure | False | InvalidDefinition, Interrupted, Timeout, ExecutionFailed, CaptureConflict, or CaptureFailed |

### Optional Artifacts Acceleration

For a static Build with `spec.artifactsAcceleration.enable: true`, the
template controller calls `Ensure` after publishing Ready. Submission
has a five-second timeout. The controller releases the Build Sandbox
without waiting for the pull. Captured Builds skip image pre-pulling.

```go
type ArtifactsAccelerator interface {
    Ensure(ctx context.Context, version *api.SandboxTemplate) error
    GetStatus(ctx context.Context, version *api.SandboxTemplate) (*AccelerationStatus, error)
}
```

Check `ArtifactsAccelerationSucceeded` in the Version's `status.conditions`.
The result is independent of Build readiness.

| Status | Reason | Meaning |
| --- | --- | --- |
| False | InProgress | The controller schedules another status check in 30 seconds. |
| True | Succeeded | At least one node matched and all targets succeeded. |
| False | Failed | No nodes matched or some pulls failed. |
| False | SubmissionFailed | Submission failed. |
| False | Unavailable | No accelerator is configured or the job disappeared before completion was observed. |

The controller logs the ImagePullJob name when it creates or reuses a job.
After recording Failed, SubmissionFailed, or Unavailable, it emits an
`ArtifactsAccelerationFailed` Warning on the Version.

After a restart the controller resumes pending checks. Each Version
keeps its final result even after the job expires.

The community provider creates an OpenKruise
[ImagePullJob](https://openkruise.io/docs/user-manuals/imagepulljob)
in the Version's namespace. The Pod template's `nodeSelector` becomes
`spec.selector.matchLabels`. An empty selector targets all nodes.
Builds with the same image and selector share a job. `AlreadyExists`
counts as a successful submission. The job has no Version owner and
OpenKruise removes it one hour after completion.

The controller uses `create` to submit ImagePullJobs. Its informer uses
`list` and `watch` to keep the cached job status up to date.

### Same-Pod Image Transition

The build happens in the same Pod the uploads landed in — that is the
whole trick that keeps the uploaded files.

```text
Version definition finalized
  -> observe original Sandbox and Pod identities
  -> persist original Pod UID
  -> patch business image + capture scope on the same Sandbox
  -> wait for the Sandbox controller to confirm the submitted revision
  -> verify the Pod UID and bind the execution container ID
  -> initialize runtime
  -> execute steps serially
  -> persist provisioned result
  -> capture
```

1. The placeholder is a controlled, non-exiting, runtime-capable image.
   The business image must also keep running. No deferred-start wrapper
   and no Pod-recreation strategy is added.
2. Only the business image changes. The Pod UID and the `/blobs` emptyDir
   must stay unchanged. A replacement Pod invalidates uploads and
   interrupts execution.
3. The Sandbox controller verifies the Pod revision and in-place update.
   The build controller waits for the requested business image, the current
   observed generation, the expected update revision, phase `Running`,
   `Ready=True`, and `InplaceUpdate=True` with reason `Succeeded`.
4. The build controller then reads the Pod and binds the ready business
   container. Before every step and capture it checks the Pod UID and
   container ID, detecting restarts even while Sandbox Ready is false.

### RUN and COPY

1. RUN uses the existing agent-runtime process service with explicit
   user/cwd/env. The server and client timeouts are bounded by the
   remaining budget. Steps execute serially and are never retried.
2. Captured stdout and stderr are capped at 8192 bytes per operation. Raw
   command results are never written into CR conditions or debug result
   logs.
3. COPY runs inside the Build Sandbox as root. It extracts the archive
   into a unique temporary directory, applies the effective ownership and
   mode, and materializes the contents at the resolved destination. No
   archive is ever unpacked on a controller host.
4. The source prefix for SDK globs is the static context path before the
   first glob segment. The SDK archive has already selected the uploaded
   members.
5. Files and symlink targets follow trailing-slash semantics. Symlinks
   get `chown -h` and no chmod. Directories merge through tar with
   destination-directory-symlink preservation and existing-directory
   metadata retention.
6. Shell values are quoted as data. Explicit mode 0000 is preserved.
   Temporary extraction data is cleaned up on success and on failure,
   including read-only source modes.

## Capture and Consumption

This section is what happens after the steps finish: taking the photo and
serving dishes from it.

### Checkpoint Publication

1. Capture creates a deterministic Version-owned Checkpoint named
   `{B}-checkpoint`, with Sandbox B, its Pod, business container `business`,
   `keepRunning: true`, and the declared persistent contents. Its
   controller OwnerReference targets the Version UID with
   `BlockOwnerDeletion: true`. The Checkpoint does not inherit
   `LabelTemplateName`.
2. The accepted Version is the restore-definition record. Template
   capture creates no additional SandboxTemplate, and template
   consumption reads the validated Version directly.
3. The Version supplies the business workload and runtime declarations.
   Build-only `/blobs` staging and `RestartPolicyNever` are not copied
   into delivered instances. Checkpoint initialization metadata and
   existing delta/resume records remain intact.
4. Ready requires the original execution Pod and container, matching
   capture scope and initialization metadata, the accepted Version, the
   current observed generation, Checkpoint Succeeded, and a nonempty
   backend ID. A failed or invalid capture is terminally Failed; a failed
   capture's condition message carries the backend's failure message,
   bounded to keep the SDK-exposed condition readable.

```yaml
status:
  phase: Ready
  observedGeneration: 2
  artifacts:
    - type: checkpoint
      name: st-30580833-2078-4042-80f2-438d452c183d-checkpoint
      value: backend-checkpoint-id
```

`name` locates the Version-owned Checkpoint for validation and cleanup.
`value` must match its `status.checkpointId` and identifies the capture
to restore. Neither identifier is an OCI image.

### Instance Creation

For creation, E2B treats a single `:default` qualifier as an untagged
source, including for legacy pools and snapshots. Manager forwards one
source to the backend. Templates and snapshots retain their separate
management operations.

Sandbox creation and V1 template details share the same Build lookup.
For a name or tag, they consult legacy sources only if the template group
is absent. An exact Build reference never falls back. A group without a
Ready Build returns 400 on creation and 404 on V1 detail lookup.

| Resolved input | Delivery |
| --- | --- |
| Existing SandboxSet | The existing pool claim or on-demand creation policy. |
| Group with a default Ready captured Version | Checkpoint clone using the artifact value and the accepted Version workload. The namespace/label, Version identity, and artifact ownership are validated before materialization. |
| Group with a default Ready static Version | Claim a warm Sandbox with the same template name and workload revision, or cold-start from the selected Version. |
| `name:buildID` | Static or captured delivery pinned to the specified Ready Build of that template. |
| Existing legacy checkpoint ID | Restore the Checkpoint-owned recovery template. After a Build miss, the first matching pool or snapshot lookup wins. |
| Group without an eligible Ready Version | Rejected. A cleanup-marked Version is never consumed, and a captured Build never falls back to its original image. |

OpenKruise uses the same ordering for the catalog and named delivery.
The newest deliverable Build wins, with larger Build IDs breaking ties.
The catalog also reports the newest Build's progress independently.
Name lookups use the template-name index, including for UUID-shaped names.
For `name:buildID`, one cached Version lookup checks ownership and readiness.
Tagged lookups use assignment time and verify that the selected Version
still holds the tag.

The backend pins the selected Version across retries and rechecks its
readiness, template name, UID and checkpoint ID during preparation.
For a static Build, `sandboxcr` supplies the pinned Version and its workload
revision. The shared claim engine reads the current pool inventory after a
claim worker becomes available. It prepares a new Sandbox from that Version
only if no candidate can be claimed and `CreateOnNoStock` allows it.
For captured Builds, `sandboxcr` fetches the Checkpoint
by its published name and verifies ownership, ID and successful completion
before restoring it. If deletion races with creation after these checks,
the in-flight request may still deliver its Sandbox.

To prewarm a static Build, set `SandboxSet.spec.templateRef.name` to
`st-<buildID>` in the same namespace. Match the Build's startup mode,
runtimes, storage, probes, pause policy and lifecycle. The pool's own
settings apply. The pool controller records `agents.kruise.io/template-name`
on each prewarmed Sandbox. The index adds `<template-name>/<revision>/<startupMode>`
alongside the original key. An empty mode means `Immediate`.

A Ready instance can serve another Build of the same template and workload
revision if the startup modes match. Infra checks pool ownership and
the template name. Switching templates stops reuse even if the revision
matches. Use image digests for immutable content. If no instance is available,
the claim cold-starts from the pinned Build by default. With
`e2b.agents.kruise.io/create-on-no-stock=false`, the claim waits for
available stock until its deadline.

1. Request-level initialization, environment variables, identity, dynamic
   mounts, resource overrides, and quota/admission stay in their existing
   delivery flows.
2. A restored build never inherits the Build Sandbox's runtime token.
   It receives request initialization and a fresh runtime token when
   initialization is enabled. With `skip-init-runtime=true`, the response
   still carries a fresh `envdAccessToken` for [gateway authentication](20261120-skip-init-runtime-gateway-token.md).
   Skipping `/init` leaves envd's own credentials unchanged. The frozen
   recipe never reruns.
3. Delivered Sandboxes are not controlled by the Build Version and carry
   no live TemplateRef. They contain the frozen inline workload or the
   checkpoint restore identifier.
4. An existing SandboxSet `templateRef` consumes a managed Version as
   static when Status is Ready at the current observed generation and has
   no artifacts. Readiness and capture completeness belong to the
   controller's publication contract; consumers do not recheck submission
   or provisioning. Deleting and captured Versions cannot be cold-started
   as static images.
5. Static Build and SandboxSet cold starts apply the same Pod metadata
   filters and check the merged probe limit and required probes.
6. For Build delivery, the Sandbox label `agents.kruise.io/sandbox-template`
   and annotation `agents.kruise.io/template-name` identify the template.
   The `agents.kruise.io/sandbox-template` annotation records the selected
   Version. When B reuses A's warm instance, the Sandbox records `st-B`,
   the Pod template label keeps `st-A`, and both UIDs stay unchanged.
   Only warm instances have a pool label. Reclaim can use that pool on
   resume. Direct Build deliveries have no pool, so Reclaim starts a new Pod.
7. New instances default to
   `sbx-{first 20 hex digits of the Build UUID}-{5-character suffix}`, with the suffix
   generated by the apiserver. Ordinary Snapshot clone naming and
   explicit clone naming extensions are unchanged.

## Cleanup

Cleanup removes one Version's kitchen — its Build Sandbox, its
Checkpoint — without touching sibling Versions. Deletion of a whole
name is a batch of per-Version cleanups over a snapshot of the group.

1. For each Version selected for deletion, the Kubernetes deletion
   timestamp is the marker before any destructive work. DELETE
   acceptance does not mean all Kubernetes resources are already gone.
2. Cleanup intent blocks new uploads, submissions, queries, and
   consumption for that Version only. For expired and superseded Drafts,
   the controller requests foreground deletion with UID/resource-version
   preconditions; owned resources are then released by ownerReference
   garbage collection. If submission wins the conflict, resources remain
   untouched. If deletion wins, the deletion timestamp prevents reuse.
   Only the target Version and its children are cleaned; sibling
   Versions are retained.
3. DELETE T selects the existing Version UID set from the informer and
   requests foreground deletion of each selected UID directly. Concurrent
   status or annotation updates do not invalidate the request. A same-name
   replacement is protected by the UID precondition. There is no reverse-reference scan,
   pre-delete annotation, or deletion rollback. Delivered Sandboxes and
   external SandboxSets have independent lifecycles: their references do
   not prevent deletion, and they are not deleted with the Version.
   SandboxSet consumption of a missing or deleting Template fails through
   its existing controller validation. This deliberately differs from
   E2B's running/paused Sandbox deletion restriction. The Checkpoint
   provider owns the safety of physical artifact removal, including any
   storage dependencies of already delivered instances.
4. Cleanup relies on the step-boundary deletion gates to stop a remote
   execution already in flight. It requests deletion of the owned Build
   Sandbox, Checkpoint, and any
   existing owned recovery records. OwnerReferences and each target's
   UID/resource-version preconditions govern deletion; historical
   Sandbox UID values in the execution-identity annotation never block
   cleanup. OwnerReference garbage collection, not an empty informer
   List, provides the remaining deletion barrier.
5. Successful builds release their temporary Build Sandbox and keep the
   Ready Version and Checkpoint. Failed builds release the execution
   Sandbox and unreferenced partial captures and keep their failure
   record.
6. Execution identities and deletion intent stay on their owning Version
   through cleanup retries. A missing Version is never recreated, and a
   missing cached Sandbox is never replaced under the old Build handle.
   Orphaned resources are not repaired from historical records. When
   the group's Version set becomes empty, no independent name binding
   remains.
7. Normal route discovery observes execution-sandbox deletion. Uploads
   require the current Build Sandbox route and its runtime token. The
   recorded execution identity prevents a Build from silently recreating
   its upload Sandbox. No separate upload-revocation callback exists.

What DELETE T covers: only the selected Version UIDs, including Draft and
Building Versions. A confirmed deletion interrupts their execution without
replay. New same-name Builds reserved after the selection remain usable.
Repeated deletion is idempotent. If an individual delete fails after
other deletes were accepted, completed deletions are not rolled back, and
undeleted Versions remain eligible for a later deletion request. A new
request selects the current UIDs under the same name, including any Builds
reserved since the previous request. The API has no per-Build delete
operation or group-wide deletion lock.
Existing SandboxSet and ordinary Checkpoint deletion behavior is unchanged.

## Security and Deployment

### Isolation

1. With authentication enabled, the API Key identifies the caller's
   team and namespace. Administrators, including the anonymous caller
   when authentication is disabled, use the configured template namespace.
2. Build Sandboxes never enter user Sandbox list or quota projections and
   receive no control-plane service-account token. The independent
   controller keeps its deployment's ordinary isolation and runtime
   transport.
3. The standalone gateway requires a matching runtime token for Build
   uploads even when ordinary traffic authentication is disabled. Do not
   log request credentials or the credential-bearing probe response.
4. Runtime TLS declarations must be honored by configured client
   material. A declared TLS runtime is never silently downgraded to
   plaintext.
5. Archive processing stays inside the guest and inside its execution
   budget. The deployment must provide the normal Sandbox
   filesystem/ephemeral-storage boundaries and the capture backend. Linux
   bash/GNU tar COPY behavior is a deployment prerequisite.

### Required Configuration

| Component | Configuration or prerequisite |
| --- | --- |
| agent-sandbox-controller | Set `--sandboxtemplate-placeholder-image` to a runtime-capable image that stays running. The repository's deployment patch uses `code-interpreter:latest`. |
| agent-sandbox-controller | Build Versions reconcile on every replica and run builds inline on the controller's reconcile workers (`--sandboxtemplate-workers`, default 10); multi-replica deployments must keep the Manager's `--leader-elect` enabled. |
| agent-sandbox-controller | `--template-build-timeout`, default 30m. Draft expiry starts at Version creation; execution and capture share a separate budget starting at the first `BuildReady=False`, reason `Running` transition. |
| Runtime clients | Configure client TLS material when the deployed runtime advertises TLS. |
| COPY upload ingress | Production configures `--e2b-domain` and uses the existing trusted HTTPS ingress through the standalone `sandbox-gateway`. The upload endpoint must not redirect credentials out of that ingress. Legacy proxy paths are not COPY upload endpoints. |
| Runtime | Existing agent-runtime injection, envd initialization, process service, and multipart file upload. No envd fork is required. |
| Checkpoint provider | A working filesystem capture/restore implementation for E2B builds. Independent memory Checkpoints keep their existing backend requirements. A missing backend cannot produce a Ready build. |

Manager updates Version definitions and tags with optimistic patches on the
`sandboxtemplates` resource. It needs no access to the `status` or
`finalizers` subresources for these updates.

The controller needs informer-backed Template/Sandbox/Pod/Checkpoint
reads, conditional Version and Sandbox writes, Version status
writes, `sandboxtemplates/finalizers` update so owned resources can carry
blocking Version owner references, and owned-resource create/delete
permissions. Source RBAC markers
and generated RBAC must match these resources and operations. No
APIReader List and no new unapproved APIReader Get path is added.

## Upgrade Strategy

1. Install the Version schema and the immutable `LabelTemplateName`
   validation before enabling reservation. Existing SandboxSet and
   Checkpoint-owned templates keep their owners and behavior without this
   label.
2. The previous draft Build contract was never exposed to users. Install
   the command/COPY union schema and the required artifact backend value
   before exposing Build operations. No old Build-data migration and no
   compatibility branch is introduced.
3. Deploy Manager, gateway, runtime configuration, and controller as one
   compatible build flow. A protocol-only controller must never mark
   unexecuted provisioning Ready.
4. After a restart or a leader change, an in-flight build with an
   unknown execution result fails rather than replaying: the replayed
   start is refused by the first Running write. A known
   provisioned result may continue idempotent Checkpoint-resource
   reconciliation against its recorded identities.
5. Rollback never reinterprets a public B as a UID and never reuses a
   replaced Sandbox or Pod. Deferred capabilities need no compatibility
   shims in the build execution path.
6. Image pre-pulling is optional. Enable `ImagePullJobGate` in OpenKruise
   with kruise-daemon running on the target nodes. On the Agents controller,
   enable `KruiseIntegration`.

## Test Plan

Local process and HTTP tests validate orchestration and transport
behavior, not backend snapshot contents. Linux filesystem COPY tests and
a real SDK build/upload/capture/restore run must demonstrate the guest
behavior and the retained provisioning effects. Component and workload
images are approved before the actual-environment run.

### Identity and reservation

- T and B shape; envelope defaults and bounds.
- Namespace and name conflicts, both directions.
- Concurrent independent Versions under the same namespace and label.
- Supersession reclaims strictly older Drafts and their owned Sandboxes.
  Tied reservations, submitted Builds and terminal records survive.
- Label immutability and managed-Version recognition.
- No label propagation to Checkpoints or ordinary recovery templates.
- Failed or ambiguous reservation without replay.
- Version and owned-resource UID checks.
- Draft-only expiry; empty-group existence; no missing-Version recreation;
  finalization.

### Protocol

- Actual route registration; empty 202 submission; required response
  fields; native and customized entries.
- Namespace/label grouping and T/B matching.
- Submit and status require a Build belonging to the named template.
- Use the reservation UUID for submission and status, and `name:buildID` for pinned delivery. Verify that template details, tag queries and history return the same ID.
- Create a template named after another template's Build UUID. Check that creation, detail, alias, tag assignment and deletion target the named group.
- Reject UUID tags on reservation, assignment and removal.
- Exercise A → B → A tag rollback, pinned creation and cross-template rejection.
- Check V1 required summary fields and Build history pagination.
- Assign and remove tag routes patching the annotation.
- Ready-scoped count and existence.
- Keyset-paginated assignments with deterministic assignment IDs and no
  tombstones.
- Existence without Ready; unsupported inputs; folded-size budget.

### Upload

- Build uploads require a valid blob key and an `X-Access-Token` matching
  the running Build Sandbox route, even when ordinary traffic authentication is disabled.
- Verify native upload URLs in long namespaces and routing with short IDs enabled.
- Runtime and TLS initialization; no credential leakage.
- Headers, chunks, and trailers; first-byte streaming.
- Ordinary-request regression.

### Worker lifecycle

- Reconcile on every replica; builds run inline on the reconcile
  workers, one reconcile per Version key, bounded by
  `--sandboxtemplate-workers`.
- CAS of the first Running condition before remote side effects.
- One build per Version key at a time; serial RUN.
- Shutdown and target-Version deletion cancellation without sibling
  cancellation; deletion gates the next step boundary.
- Unknown-result failure and no replay.

### Image convergence

- Same Pod and emptyDir; actual in-place completion.
- The first Pod read follows confirmation of the requested Sandbox revision.
- Stale Ready/spec combinations; terminal containers; new container IDs;
  identity loss.

### COPY

- File rename and directory merge; trailing slash; symlink ownership.
- Explicit zero mode; quoting; glob prefixes.
- Missing or invalid input; cleanup on failure.

### Capture

- Business-container scope; no extra Template-build recovery object.
- Version integrity; initialization metadata; original execution
  container.
- Failed capture; missing backend ID.
- Checkpoint blocking owner references.
- BuildReady reason/status transitions.
- Stable first-Running LastTransitionTime budget, separate from the
  Draft creation-based expiry.

### Consumption and cleanup

- Static Build delivery by name, tag, and ID can reuse a sibling Build's
  warm Pod. Namespace, template name, revision and startup mode must match.
  Verify the selected Version on the Sandbox and the source on the Pod template.
  Switching a pool to another template with the same revision prevents reuse.
  Missing, busy or incompatible pools fall back to the pinned Build.
- Captured Builds restore the published Checkpoint using the Version workload.
- Latest-created Ready selection despite newer Pending/Failed builds or a
  different completion order.
- Public UUIDs, internal `st-` Version names and build-derived `sbx-` instance names.
- Fresh delivery environment and token.
- Per-Version Ready/deletion gates and UID/resource-version safety.
- Submission races with Draft expiry and supersession.
- Deleting a referenced Version succeeds and preserves delivered Sandboxes
  and external SandboxSets that reference it.
- Cleanup by owner and target identity rather than historical
  SandboxUID.
- Confirmed foreground DELETE with the selected UID, including after a status or annotation change.
- Empty informer List not proving deletion.
- Retained artifacts and temporary-Sandbox cleanup.

### Artifacts acceleration

- Only opted-in static Builds submit a job after the Ready write.
- Builds in one namespace share a job for the same image and selector.
  Reconciliation after job expiry leaves a Ready Version alone.
- Each terminal failure emits one Warning. Build Sandbox cleanup continues.
- Verify `False/InProgress`, partial failures, zero matching nodes and unavailable providers.
- In [KruiseIntegration](../../test/e2e/template_acceleration_test.go), check
  the worker's image list before and after the pull and verify `True/Succeeded`
  on the Ready Version.

### Regression and deployment

- Narrow unit and race runs.
- Generated-file and dependency-closure checks.
- The [E2B SDK suite](../../test/e2b/test_template.py) covers tag rollback,
  warm reuse and Draft cleanup. COPY uses Python 2.51.0 with mocked Checkpoint status.
- A real gateway/runtime/backend SDK flow before declaring the build
  feature verified.

Group deletion tests must prove snapshot UID scope, consumer independence,
partial-delete retry, and survival of subsequently reserved same-name
Builds.
